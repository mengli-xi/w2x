//go:build darwin

package process

import "golang.org/x/sys/unix"

// readDarwinBootSession 读取内核 boot session；不缓存失败或进程存在性事实。
func readDarwinBootSession() (string, error) {
	return unix.Sysctl("kern.bootsessionuuid")
}

// readDarwinProcess 仅投影 birth 字段，保留 x/sys 的 errno 给统一失败分类。
func readDarwinProcess(pid int) (darwinBirth, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return darwinBirth{}, err
	}
	return darwinBirth{pid: int(info.Proc.P_pid), seconds: info.Proc.P_starttime.Sec,
		microseconds: int64(info.Proc.P_starttime.Usec)}, nil
}
