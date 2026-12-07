package process

import (
	"context"
	"testing"
	"time"
)

// retryIdentity 只提供脚本结果；重读必须同步完成，不能遗留采集 goroutine。
type retryIdentity struct {
	Identity
	observations []Observation
	calls        int
	onObserve    func()
}

func (f *retryIdentity) Observe(int) Observation {
	f.calls++
	if f.onObserve != nil {
		f.onObserve()
	}
	index := f.calls - 1
	if index >= len(f.observations) {
		index = len(f.observations) - 1
	}
	return f.observations[index]
}

func TestObserveWithRetryResults(t *testing.T) {
	live := Live("linux-proc-v1:11111111-1111-1111-1111-111111111111:1", PrecisionTick)
	for _, tc := range []struct {
		name         string
		observations []Observation
		want         Observation
		attempts     int
	}{
		{"third-live", []Observation{Unknown(ReasonTimeout), Unknown(ReasonIOFailed), live}, live, 3},
		{"exhausted", []Observation{Unknown(ReasonTimeout)}, Unknown(ReasonTimeout), 3},
		{"io-exhausted", []Observation{Unknown(ReasonIOFailed)}, Unknown(ReasonIOFailed), 3},
		{"missing-after-timeout", []Observation{Unknown(ReasonTimeout), Missing()}, Missing(), 2},
		{"invalid-pid", []Observation{Unknown(ReasonMalformedPlatformData)}, Unknown(ReasonMalformedPlatformData), 1},
		{"permission", []Observation{Unknown(ReasonPermissionDenied)}, Unknown(ReasonPermissionDenied), 1},
		{"malformed", []Observation{Unknown(ReasonMalformedPlatformData)}, Unknown(ReasonMalformedPlatformData), 1},
		{"platform", []Observation{Unknown(ReasonUnsupportedPlatform)}, Unknown(ReasonUnsupportedPlatform), 1},
		{"scheme", []Observation{Unknown(ReasonCrossOrUnknownScheme)}, Unknown(ReasonCrossOrUnknownScheme), 1},
		{"live-unknown-scheme", []Observation{Live("future:1", PrecisionTick)}, Live("future:1", PrecisionTick), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			identity := &retryIdentity{observations: tc.observations}
			now := time.Now()
			waits := 0
			result := ObserveWithRetry(context.Background(), identity, 42, RetryOptions{
				Now: func() time.Time { return now },
				Wait: func(_ context.Context, d time.Duration) bool {
					if d != 200*time.Millisecond {
						t.Fatalf("backoff=%s", d)
					}
					waits++
					now = now.Add(d)
					return true
				},
			})
			if result.Observation != tc.want || result.Attempts != tc.attempts || identity.calls != tc.attempts || waits != tc.attempts-1 {
				t.Fatalf("result=%+v calls=%d waits=%d", result, identity.calls, waits)
			}
		})
	}
}

func TestObserveWithRetryDeadline(t *testing.T) {
	for _, tc := range []struct {
		name     string
		budget   time.Duration
		advance  time.Duration
		attempts int
	}{
		{"expired", 0, 0, 0},
		{"shorter-than-backoff", 100 * time.Millisecond, 0, 1},
		{"caller-deadline", time.Second, time.Second, 1},
		{"internal-cap", time.Hour, IdentityReadBudget, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			identity := &retryIdentity{observations: []Observation{Unknown(ReasonTimeout)}, onObserve: func() { now = now.Add(tc.advance) }}
			result := ObserveWithRetry(context.Background(), identity, 42, RetryOptions{Now: func() time.Time { return now }, Deadline: now.Add(tc.budget), Wait: func(context.Context, time.Duration) bool { t.Fatal("unexpected wait"); return false }})
			if result.Status != StatusUnknown || result.Attempts != tc.attempts {
				t.Fatalf("result=%+v", result)
			}
		})
	}
}

func TestObserveWithRetryCancellation(t *testing.T) {
	for _, phase := range []string{"before", "read", "backoff"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			identity := &retryIdentity{observations: []Observation{Unknown(ReasonTimeout)}}
			if phase == "before" {
				cancel()
			}
			if phase == "read" {
				identity.onObserve = cancel
			}
			waits := 0
			result := ObserveWithRetry(ctx, identity, 42, RetryOptions{Wait: func(ctx context.Context, _ time.Duration) bool {
				waits++
				cancel()
				return waitIdentity(ctx, time.Hour)
			}})
			want := 1
			if phase == "before" {
				want = 0
			}
			if result.Status != StatusUnknown || result.Attempts != want || identity.calls != want || (phase != "backoff" && waits != 0) {
				t.Fatalf("result=%+v calls=%d waits=%d", result, identity.calls, waits)
			}
		})
	}
}

// TestObserveWithRetryPassesContext 验证身份读取看到父取消与共享总预算；sysctl 不再有子命令超时。
func TestObserveWithRetryPassesContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	identity := retryContextIdentity{Identity: darwinFixture(), observe: func(observeCtx context.Context, pid int) Observation {
		calls++
		deadline, ok := observeCtx.Deadline()
		if !ok || time.Until(deadline) > IdentityReadBudget {
			t.Fatal("missing total bound")
		}
		o := darwinFixture()
		o.darwinBootSession = func() (string, error) {
			cancel()
			if observeCtx.Err() != context.Canceled {
				t.Fatal("cancellation not propagated")
			}
			return testBootID, nil
		}
		return o.ObserveContext(observeCtx, pid)
	}}
	result := ObserveWithRetry(ctx, identity, 42, RetryOptions{})
	if calls != 1 || result.Attempts != 1 || result.Observation != Unknown(ReasonTimeout) {
		t.Fatalf("calls=%d result=%+v", calls, result)
	}
}

type retryContextIdentity struct {
	Identity
	observe func(context.Context, int) Observation
}

func (i retryContextIdentity) ObserveContext(ctx context.Context, pid int) Observation {
	return i.observe(ctx, pid)
}
