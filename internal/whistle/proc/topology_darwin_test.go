//go:build darwin

package proc

import (
	"context"
	"errors"
	"os"
	"reflect"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func kinfoRow(pid, ppid int32) unix.KinfoProc {
	var info unix.KinfoProc
	info.Proc.P_pid = pid
	info.Eproc.Ppid = ppid
	return info
}

func TestSysctlTopologySnapshot(t *testing.T) {
	infos := []unix.KinfoProc{kinfoRow(4242, 1), kinfoRow(0, 0), kinfoRow(5000, 4242)}
	// command/资源字段即使存在也不参与投影，更不参与所有权证明。
	infos[0].Proc.P_comm[0] = 'x'
	calls := 0
	topology := SysctlTopology{read: func() ([]unix.KinfoProc, error) { calls++; return infos, nil }}
	rows, err := topology.Snapshot(context.Background())
	if err != nil || calls != 1 || !reflect.DeepEqual(rows, []ProcessRow{{PID: 4242, PPID: 1}, {PID: 5000, PPID: 4242}}) {
		t.Fatalf("rows=%+v calls=%d err=%v", rows, calls, err)
	}
}

func TestSysctlTopologyEmptyAndFailures(t *testing.T) {
	for _, test := range []struct {
		name  string
		infos []unix.KinfoProc
		err   error
		fail  bool
	}{
		{"empty", nil, nil, false},
		{"io", nil, syscall.EIO, true},
		{"permission", nil, syscall.EPERM, true},
		{"zero pid", []unix.KinfoProc{kinfoRow(0, 1)}, nil, true},
		{"negative pid", []unix.KinfoProc{kinfoRow(-1, 1)}, nil, true},
		{"negative parent", []unix.KinfoProc{kinfoRow(1, -1)}, nil, true},
		{"invalid later row", []unix.KinfoProc{kinfoRow(1, 0), kinfoRow(-1, 1)}, nil, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			topology := SysctlTopology{read: func() ([]unix.KinfoProc, error) { return test.infos, test.err }}
			rows, err := topology.Snapshot(context.Background())
			if (err != nil) != test.fail || test.fail && rows != nil || !test.fail && len(rows) != 0 {
				t.Fatalf("rows=%+v err=%v", rows, err)
			}
		})
	}
}

func TestSysctlTopologyContext(t *testing.T) {
	for _, before := range []bool{true, false} {
		ctx, cancel := context.WithCancel(context.Background())
		calls := 0
		topology := SysctlTopology{read: func() ([]unix.KinfoProc, error) { calls++; cancel(); return []unix.KinfoProc{kinfoRow(1, 0)}, nil }}
		if before {
			cancel()
		}
		rows, err := topology.Snapshot(ctx)
		cancel()
		if !errors.Is(err, context.Canceled) || rows != nil || before && calls != 0 || !before && calls != 1 {
			t.Fatalf("rows=%+v calls=%d err=%v", rows, calls, err)
		}
	}
}

func TestSysctlTopologyOwnProcess(t *testing.T) {
	// 独立系统调用只用于判定环境权限；通过后产品快照失败不能 skip。
	legacy, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		t.Skipf("kernel process table unavailable: %v", err)
	}
	var legacyOwn ProcessRow
	for _, info := range legacy {
		if int(info.Proc.P_pid) == os.Getpid() {
			legacyOwn = ProcessRow{PID: int(info.Proc.P_pid), PPID: int(info.Eproc.Ppid)}
		}
	}
	rows, err := NewTopology().Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if row.PID == os.Getpid() {
			if row != legacyOwn {
				t.Fatalf("new row=%+v legacy row=%+v", row, legacyOwn)
			}
			if row.PPID != os.Getppid() {
				t.Fatalf("own row=%+v parent=%d", row, os.Getppid())
			}
			return
		}
	}
	t.Fatal("own process missing from kernel snapshot")
}
