package lock

import (
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"w2x/internal/process"
	"w2x/internal/storage"
)

// scriptedSelfIdentity 统计实际采集，既不执行 ps，也不把缓存逻辑复制进 fake。
type scriptedSelfIdentity struct {
	mu      sync.Mutex
	calls   int
	results []process.Observation
	before  func(int)
}

func (f *scriptedSelfIdentity) Observe(int) process.Observation {
	f.mu.Lock()
	index := f.calls
	f.calls++
	count := f.calls
	if index >= len(f.results) {
		index = len(f.results) - 1
	}
	observation := f.results[index]
	f.mu.Unlock()
	if f.before != nil {
		f.before(count)
	}
	return observation
}

func (f *scriptedSelfIdentity) Compare(expected string, observation process.Observation) process.Comparison {
	return compareIdentity.Compare(expected, observation)
}
func (f *scriptedSelfIdentity) count() int { f.mu.Lock(); defer f.mu.Unlock(); return f.calls }

func newSelfLocker(t *testing.T, identity process.Identity) *Locker {
	t.Helper()
	locker, _ := newTestLocker(t, testPaths(t), identity, func(options *Options) {
		options.PID = 0 // 必须是本进程；注入别的 PID 不具备生命周期不变的保证。
		options.IdentityWait = func(context.Context, time.Duration) bool { return true }
	})
	return locker
}

func TestAcquireCachesOnlySuccessfulSelfIdentity(t *testing.T) {
	live := process.Live(testToken(os.Getpid()), process.PrecisionTick)
	for _, tc := range []struct {
		name    string
		results []process.Observation
		failed  bool
		calls   int
	}{
		{"live", []process.Observation{live}, false, 1},
		{"timeout-then-live", []process.Observation{process.Unknown(process.ReasonTimeout), live}, false, 2},
		{"unknown-not-cached", []process.Observation{process.Unknown(process.ReasonPermissionDenied), live}, true, 2},
		{"exhausted-not-cached", []process.Observation{process.Unknown(process.ReasonIOFailed), process.Unknown(process.ReasonIOFailed), process.Unknown(process.ReasonIOFailed), live}, true, 4},
		{"unknown-scheme-not-cached", []process.Observation{process.Live("future:1", process.PrecisionTick), live}, true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			identity := &scriptedSelfIdentity{results: tc.results}
			locker := newSelfLocker(t, identity)
			resource := storage.SessionLockResource("10000000-0000-4000-8000-000000000001")
			acquire := func() (*Handle, error) {
				return locker.Acquire(resource, OperationSessionStop, "20000000-0000-4000-8000-000000000001")
			}
			if tc.failed {
				if handle, err := acquire(); err == nil || handle != nil {
					t.Fatalf("unexpected success: %v %v", handle, err)
				}
			}
			for i := 0; i < 2; i++ {
				handle, err := acquire()
				if err != nil {
					t.Fatal(err)
				}
				if result := locker.Release(handle); !result.Released {
					t.Fatalf("Release: %+v", result)
				}
			}
			if got := identity.count(); got != tc.calls {
				t.Fatalf("observations=%d want %d", got, tc.calls)
			}
		})
	}
}

func TestConcurrentAcquireReadsSelfIdentityOnce(t *testing.T) {
	identity := &scriptedSelfIdentity{results: []process.Observation{process.Live(testToken(os.Getpid()), process.PrecisionTick)}}
	locker := newSelfLocker(t, identity)
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// 不同资源避免把身份缓存的断言混入同一文件的 10 秒排队预算。
			resource := storage.SessionLockResource(fmt.Sprintf("10000000-0000-4000-8000-%012d", i+1))
			handle, err := locker.Acquire(resource, OperationSessionStop, "20000000-0000-4000-8000-000000000001")
			if err == nil {
				if result := locker.Release(handle); !result.Released {
					err = fmt.Errorf("release: %+v", result)
				}
			}
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := identity.count(); got != 1 {
		t.Fatalf("observations=%d want 1", got)
	}
}

func TestSelfIdentityCacheDoesNotCacheOtherOwners(t *testing.T) {
	self := os.Getpid()
	other := self + 100000
	identity := &scriptedSelfIdentity{results: []process.Observation{
		process.Live(testToken(self), process.PrecisionTick),
		process.Live(testToken(other), process.PrecisionTick),
		process.Live(testToken(other+1), process.PrecisionTick),
	}}
	locker := newSelfLocker(t, identity)
	if got := locker.observeOwner(context.Background(), self); got.Status != process.StatusLive {
		t.Fatalf("self=%+v", got)
	}
	if locker.ownerIsStale(&owner{PID: self, ProcessStartID: testToken(self)}) || identity.count() != 1 {
		t.Fatal("self artifact must reuse the cache")
	}
	if locker.ownerIsStale(&owner{PID: other, ProcessStartID: testToken(other)}) {
		t.Fatal("other owner should be live")
	}
	if !locker.ownerIsStale(&owner{PID: other, ProcessStartID: testToken(other)}) || identity.count() != 3 {
		t.Fatal("other owner reuse must be observed afresh")
	}
}

func TestSelfIdentityFirstReadWaitIsCancellable(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	identity := &scriptedSelfIdentity{results: []process.Observation{process.Live(testToken(os.Getpid()), process.PrecisionTick)}, before: func(count int) {
		if count == 1 {
			close(started)
			<-release
		}
	}}
	locker := newSelfLocker(t, identity)
	first := make(chan process.Observation, 1)
	go func() { first <- locker.observeOwner(context.Background(), os.Getpid()) }()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	second := make(chan process.Observation, 1)
	secondStarted := make(chan struct{})
	go func() { close(secondStarted); second <- locker.observeOwner(ctx, os.Getpid()) }()
	<-secondStarted
	cancel()
	// 仅作死锁 watchdog，不把真实时间用作成功条件；成功依赖取消信号，首次采集此时仍被阻塞。
	select {
	case observation := <-second:
		if observation.Status != process.StatusUnknown || identity.count() != 1 {
			t.Fatalf("observation=%+v calls=%d", observation, identity.count())
		}
	case <-time.After(time.Minute):
		close(release)
		t.Fatal("cancelled waiter remained blocked behind first identity read")
	}
	close(release)
	if observation := <-first; observation.Status != process.StatusLive {
		t.Fatalf("first observation=%+v", observation)
	}
	if observation := locker.observeOwner(context.Background(), os.Getpid()); observation.Status != process.StatusLive || identity.count() != 1 {
		t.Fatalf("cache=%+v calls=%d", observation, identity.count())
	}
}
