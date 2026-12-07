package process

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// darwinFixture 在 sysctl 边界注入内核字段，测试可在非 darwin 上验证相同的 token 与错误语义。
func darwinFixture() *observer {
	o := New(Options{Platform: "darwin", Probe: func(int) error { return nil }}).(*observer)
	o.darwinBootSession = func() (string, error) { return testBootID, nil }
	o.darwinProcess = func(pid int) (darwinBirth, error) {
		return darwinBirth{pid: pid, seconds: 1783728000, microseconds: 471808}, nil
	}
	return o
}

func TestDarwinObserveLiveMatchesLegacyLstart(t *testing.T) {
	// 同一 PID 的 kinfo 秒值与旧 C/UTC lstart 夹具逐字对拍；微秒必须被舍弃而非四舍五入。
	for _, fixture := range []struct {
		name, lstart string
		seconds      int64
	}{
		{"running", "Sat Jul 11 00:00:00 2026\n", 1783728000},
		{"zombie", "Sat Nov 14 12:39:20 2026    \n", 1794659960}, // 宿主机 SZOMB 对拍输入。
		{"epoch", "Thu Jan  1 00:00:00 1970\n", 0},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			o := darwinFixture()
			o.darwinProcess = func(pid int) (darwinBirth, error) {
				return darwinBirth{pid: pid, seconds: fixture.seconds, microseconds: 999999}, nil
			}
			epoch, ok := parseDarwinLstartEpochSeconds([]byte(fixture.lstart))
			if !ok || epoch != strconv.FormatInt(fixture.seconds, 10) {
				t.Fatalf("legacy fixture %q: %q %t", fixture.lstart, epoch, ok)
			}
			got := o.Observe(4242)
			if got != Live("darwin-ps-v1:"+testBootID+":"+epoch, PrecisionSecond) {
				t.Fatalf("observation = %+v", got)
			}
		})
	}
}

func TestDarwinObserveBootSessionFailures(t *testing.T) {
	for _, test := range []struct {
		name, boot string
		err        error
		reason     UnknownReason
	}{
		{"permission", "", syscall.EPERM, ReasonPermissionDenied},
		{"access", "", syscall.EACCES, ReasonPermissionDenied},
		{"io", "", syscall.EIO, ReasonIOFailed},
		{"crlf", testBootID + "\r\n", nil, ReasonMalformedPlatformData},
		{"extra newline", testBootID + "\n\n", nil, ReasonMalformedPlatformData},
		{"not uuid", "nope", nil, ReasonMalformedPlatformData},
		{"leading space", " " + testBootID, nil, ReasonMalformedPlatformData},
		{"second line", testBootID + "\nextra\n", nil, ReasonMalformedPlatformData},
	} {
		t.Run(test.name, func(t *testing.T) {
			o := darwinFixture()
			o.darwinBootSession = func() (string, error) { return test.boot, test.err }
			o.darwinProcess = func(int) (darwinBirth, error) {
				t.Fatal("invalid boot must stop collection")
				return darwinBirth{}, nil
			}
			if got := o.Observe(4242); got != Unknown(test.reason) {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

func TestDarwinObserveNormalisesUppercaseBootSession(t *testing.T) {
	o := darwinFixture()
	o.darwinBootSession = func() (string, error) { return strings.ToUpper(testBootID), nil }
	if got := o.Observe(4242); got.ProcessStartID != "darwin-ps-v1:"+testBootID+":1783728000" {
		t.Fatalf("got %+v", got)
	}
}

func TestDarwinObserveProcessFailures(t *testing.T) {
	for _, test := range []struct {
		name   string
		birth  darwinBirth
		err    error
		reason UnknownReason
	}{
		{"permission", darwinBirth{}, syscall.EPERM, ReasonPermissionDenied},
		{"access", darwinBirth{}, syscall.EACCES, ReasonPermissionDenied},
		{"other io", darwinBirth{}, errors.New("unavailable"), ReasonIOFailed},
		{"wrong pid", darwinBirth{pid: 4243}, nil, ReasonMalformedPlatformData},
		{"empty data", darwinBirth{}, nil, ReasonMalformedPlatformData},
		{"negative seconds", darwinBirth{pid: 4242, seconds: -1}, nil, ReasonMalformedPlatformData},
		{"negative usec", darwinBirth{pid: 4242, microseconds: -1}, nil, ReasonMalformedPlatformData},
		{"usec overflow", darwinBirth{pid: 4242, microseconds: 1000000}, nil, ReasonMalformedPlatformData},
	} {
		t.Run(test.name, func(t *testing.T) {
			o := darwinFixture()
			o.darwinProcess = func(int) (darwinBirth, error) { return test.birth, test.err }
			o.probe = func(int) error { t.Fatal("not a no-row error"); return nil }
			if got := o.Observe(4242); got != Unknown(test.reason) {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

func TestDarwinNoRowUsesExistenceProbe(t *testing.T) {
	for _, noRow := range []error{syscall.EIO, syscall.ESRCH} {
		for _, test := range []struct {
			name  string
			probe error
			want  Observation
		}{
			{"reaped", syscall.ESRCH, Missing()},
			{"permission", syscall.EPERM, Unknown(ReasonPermissionDenied)},
			{"access", syscall.EACCES, Unknown(ReasonPermissionDenied)},
			{"still alive", nil, Unknown(ReasonIOFailed)},
			{"other", errors.New("boom"), Unknown(ReasonIOFailed)},
		} {
			t.Run(noRow.Error()+"/"+test.name, func(t *testing.T) {
				o := darwinFixture()
				calls := 0
				o.darwinProcess = func(int) (darwinBirth, error) { return darwinBirth{}, noRow }
				o.probe = func(pid int) error {
					calls++
					if pid != 4242 {
						t.Fatalf("pid %d", pid)
					}
					return test.probe
				}
				if got := o.Observe(4242); got != test.want || calls != 1 {
					t.Fatalf("got %+v calls %d", got, calls)
				}
			})
		}
	}
}

func TestDarwinObserveContextCancellation(t *testing.T) {
	for _, phase := range []string{"before", "boot", "process", "probe"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			o := darwinFixture()
			calls := 0
			o.darwinBootSession = func() (string, error) {
				calls++
				if phase == "boot" {
					cancel()
				}
				return testBootID, nil
			}
			o.darwinProcess = func(pid int) (darwinBirth, error) {
				calls++
				if phase == "process" {
					cancel()
				}
				if phase == "probe" {
					return darwinBirth{}, syscall.EIO
				}
				return darwinBirth{pid: pid}, nil
			}
			o.probe = func(int) error { cancel(); return syscall.ESRCH }
			if phase == "before" {
				cancel()
			}
			if got := o.ObserveContext(ctx, 4242); got != Unknown(ReasonTimeout) {
				t.Fatalf("got %+v", got)
			}
			if phase == "before" && calls != 0 || phase == "boot" && calls != 1 {
				t.Fatalf("calls %d", calls)
			}
		})
	}
}
