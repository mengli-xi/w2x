package process

import (
	"context"
	"errors"
	"strconv"
	"syscall"
)

// darwinBirth 是 kern.proc.pid 的身份字段投影；不把 darwin ABI 类型泄露给其他平台。
type darwinBirth struct {
	pid          int
	seconds      int64
	microseconds int64
}

// observeDarwin 用进程内 sysctl 读取 boot session 与启动时间，不执行外部命令。
//
// scheme 仍叫 darwin-ps-v1：秒级值与旧 ps lstart 相同，改名会使已持久化的 Session、锁和回执
// 变成 cross-scheme。故意不把微秒加入 token，也不按 P_stat 排除 zombie；宿主机对拍确认 ps
// 对 SZOMB 同样输出原启动时间、signal 0 仍成功，回收前不能把它视为 missing。
func (o *observer) observeDarwin(ctx context.Context, pid int) Observation {
	boot, err := o.darwinBootSession()
	if ctx.Err() != nil {
		return Unknown(ReasonTimeout)
	}
	if err != nil {
		return Unknown(ioReason(err))
	}
	bootSession, ok := parseExactUUIDOutput([]byte(boot))
	if !ok {
		return Unknown(ReasonMalformedPlatformData)
	}
	if ctx.Err() != nil {
		return Unknown(ReasonTimeout)
	}
	birth, err := o.darwinProcess(pid)
	// sysctl 没有 context 中断接口；在每次同步调用后检查取消，不启动会遗留的采集 goroutine。
	if ctx.Err() != nil {
		return Unknown(ReasonTimeout)
	}
	if err != nil {
		// x/sys v0.49.0 在内核返回零字节（PID 已回收）时报告 EIO；它本身不能证明 missing。
		// ESRCH 同样经 signal 0 复核，保持原 narrow no-row 的保守语义。
		if errors.Is(err, syscall.EIO) || errors.Is(err, syscall.ESRCH) {
			result := o.probeMissing(pid)
			if ctx.Err() != nil {
				return Unknown(ReasonTimeout)
			}
			return result
		}
		return Unknown(ioReason(err))
	}
	if birth.pid != pid || birth.seconds < 0 || birth.microseconds < 0 || birth.microseconds >= 1_000_000 {
		return Unknown(ReasonMalformedPlatformData)
	}
	return Live("darwin-ps-v1:"+bootSession+":"+strconv.FormatInt(birth.seconds, 10), PrecisionSecond)
}
