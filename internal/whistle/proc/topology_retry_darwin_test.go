//go:build darwin

package proc

import (
	"context"
	"errors"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// TestTopologyENOMEMBoundAndStopNoSignal 用有限 fixture 复现旧循环超过三轮仍在重读；Stop 不得发信号。
func TestTopologyENOMEMBoundAndStopNoSignal(t *testing.T) {
	f := newStopFixture(t)
	sizes, reads := 0, 0
	topology := SysctlTopology{sysctl: func(buffer []byte, size *uintptr) error {
		if buffer == nil {
			sizes++
			*size = unix.SizeofKinfoProc
			return nil
		}
		reads++
		if len(buffer) < 17*unix.SizeofKinfoProc {
			t.Fatal("no growth headroom")
		}
		// 第六轮哨兵避免有缺陷的实现挂住测试，前五轮始终 ENOMEM。
		if reads > 5 {
			return unix.EIO
		}
		return unix.ENOMEM
	}}
	result, err := f.adapterWithTopology(topology, f.signalRecorder(true), time.Second).Stop(context.Background(), f.plan, f.client)
	assertStopFailClosed(t, f, result, err, "topology-unavailable")
	if reads != 3 || sizes != 3 {
		t.Fatalf("size queries=%d reads=%d, want 3 bounded attempts", sizes, reads)
	}
	if len(f.events) != 0 {
		t.Fatalf("snapshot failure must not signal: %v", f.events)
	}
	if len(f.runner.callsSnapshot()) != 0 {
		t.Fatal("must not invoke w2 stop on incomplete snapshot")
	}
}

func TestKernelTopologyRetriesAndDecodes(t *testing.T) {
	reads := 0
	infos := []unix.KinfoProc{kinfoRow(4242, 1), kinfoRow(5000, 4242)}
	topology := SysctlTopology{sysctl: func(buffer []byte, size *uintptr) error {
		if buffer == nil {
			*size = 2 * unix.SizeofKinfoProc
			return nil
		}
		reads++
		if reads == 1 {
			return unix.ENOMEM
		}
		raw := unsafe.Slice((*byte)(unsafe.Pointer(&infos[0])), 2*unix.SizeofKinfoProc)
		copy(buffer, raw)
		*size = uintptr(len(raw))
		return nil
	}}
	rows, err := topology.Snapshot(context.Background())
	if err != nil || reads != 2 || len(rows) != 2 || rows[1] != (ProcessRow{PID: 5000, PPID: 4242}) {
		t.Fatalf("rows=%v reads=%d err=%v", rows, reads, err)
	}
}

func TestKernelTopologyCancellationBetweenReads(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reads := 0
	_, err := (SysctlTopology{sysctl: func(buffer []byte, size *uintptr) error {
		reads++
		if buffer == nil {
			*size = unix.SizeofKinfoProc
			return nil
		}
		cancel()
		return unix.ENOMEM
	}}).Snapshot(ctx)
	if !errors.Is(err, context.Canceled) || reads != 2 {
		t.Fatalf("reads=%d err=%v", reads, err)
	}
}

func TestKernelTopologyRejectsMalformedSizes(t *testing.T) {
	for _, phase := range []string{"query", "read", "overflow"} {
		t.Run(phase, func(t *testing.T) {
			rows, err := (SysctlTopology{sysctl: func(buffer []byte, size *uintptr) error {
				if buffer == nil {
					*size = unix.SizeofKinfoProc
					if phase == "query" {
						*size++
					}
					return nil
				}
				if phase == "overflow" {
					*size = uintptr(len(buffer)) + unix.SizeofKinfoProc
				} else {
					*size = 1
				}
				return nil
			}}).Snapshot(context.Background())
			if err == nil || rows != nil {
				t.Fatalf("rows=%v err=%v", rows, err)
			}
		})
	}
}
