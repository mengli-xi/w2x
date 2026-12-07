//go:build darwin

package proc

import (
	"context"
	"errors"
	"unsafe"

	"golang.org/x/sys/unix"
)

// SysctlTopology 用 kern.proc.all 读取 PID/PPID snapshot，不执行 ps，也不采集命令行。
// 所有权证明仍只使用 PPID 树与独立采集的 birth token，不在这里扩大证明范围。
type SysctlTopology struct {
	read func() ([]unix.KinfoProc, error)
	// sysctl 注入单次原始系统调用；nil buffer 只查询大小，不在边界内重试。
	sysctl func([]byte, *uintptr) error
}

// NewTopology 返回当前平台的进程表读取器。
func NewTopology() Topology { return SysctlTopology{} }

// Snapshot 投影一次内核快照；读取失败或任一行非法时整体失败，不能冒充没有子孙。
// sysctl 同步执行，调用前后检查 context；不另起无法取消的 goroutine 或子进程。
func (t SysctlTopology) Snapshot(ctx context.Context) ([]ProcessRow, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	read := t.read
	if read == nil {
		read = func() ([]unix.KinfoProc, error) { return readKernelTopology(ctx, t.sysctl) }
	}
	infos, err := read()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, errors.New("proc: process topology snapshot failed")
	}
	rows := make([]ProcessRow, 0, len(infos))
	for _, info := range infos {
		pid, ppid := int(info.Proc.P_pid), int(info.Eproc.Ppid)
		// kern.proc.all 包含 (0,0) 的 kernel_task，旧 ps -ax 不列出它；只在边界排除这一行，
		// 保持下游正 PID 不变量及与旧快照相同的用户进程集合，其余非法行仍整体失败。
		if pid == 0 && ppid == 0 {
			continue
		}
		if pid <= 0 || ppid < 0 {
			return nil, errors.New("proc: process topology row is malformed")
		}
		rows = append(rows, ProcessRow{PID: pid, PPID: ppid})
	}
	return rows, nil
}

// kernelProcSysctl 是 Darwin sys/sysctl.h 的 CTL_KERN/KERN_PROC/KERN_PROC_ALL 读取边界。
// 不用 x/sys 的 slice helper：其 ENOMEM 重试没有上限，也不检查 context。
func kernelProcSysctl(buffer []byte, size *uintptr) error {
	mib := [4]int32{unix.CTL_KERN, 14, 0, 0}
	var output *byte
	if len(buffer) != 0 {
		output = &buffer[0]
	}
	_, _, errno := unix.Syscall6(unix.SYS___SYSCTL, uintptr(unsafe.Pointer(&mib[0])), uintptr(len(mib)), uintptr(unsafe.Pointer(output)), uintptr(unsafe.Pointer(size)), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// readKernelTopology 每轮重新查询大小，并预留 1/8 加 16 条进程的增长空间。
// 直接写入对齐的 KinfoProc 数组，只接受完整 ABI 行，不启动无法取消的 goroutine。
func readKernelTopology(ctx context.Context, read func([]byte, *uintptr) error) ([]unix.KinfoProc, error) {
	if read == nil {
		read = kernelProcSysctl
	}
	// 最多读取 3 轮（首次加 2 次 ENOMEM 重试）；进程表持续增长也必须有界返回，不让 Stop 卡在取表阶段。
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		size := uintptr(0)
		if err := read(nil, &size); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if size == 0 {
			return nil, nil
		}
		if size%unix.SizeofKinfoProc != 0 {
			return nil, unix.EIO
		}
		count := size / unix.SizeofKinfoProc
		capacity := count + count/8 + 16
		if capacity > uintptr(int(^uint(0)>>1))/unix.SizeofKinfoProc {
			return nil, unix.ENOMEM
		}
		infos := make([]unix.KinfoProc, int(capacity))
		buffer := unsafe.Slice((*byte)(unsafe.Pointer(&infos[0])), len(infos)*unix.SizeofKinfoProc)
		size = uintptr(len(buffer))
		err := read(buffer, &size)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, unix.ENOMEM) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if size > uintptr(len(buffer)) || size%unix.SizeofKinfoProc != 0 {
			return nil, unix.EIO
		}
		return infos[:size/unix.SizeofKinfoProc], nil
	}
	return nil, unix.ENOMEM
}
