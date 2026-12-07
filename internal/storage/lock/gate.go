package lock

import (
	"context"
	"errors"
	"os"
	"time"

	"w2x/internal/storage"
)

// errGateBusy 表示排队闸门仍被其他进程独占。
//
// 它不是产品错误：Acquire 会把它折算成 SESSION_LOCKED（reasonCode=QUEUE_GATE_BUSY）。闸门只负责
// 排队，真正的互斥权威仍是 canonical 锁目录与 owner 证据。
var errGateBusy = errors.New("lock: resource gate is busy")

// 闸门轮询间隔：flock 没有阻塞式等待的可取消版本，因此用短轮询 + ctx select 实现可取消等待。
// 起点 2ms 让低负载下的排队几乎立即成功；上限 25ms 保证高负载下不空转。
const (
	gatePollInitial = 2 * time.Millisecond
	gatePollMax     = 25 * time.Millisecond
)

// resourceGate 是一个已持有的跨进程排队闸门。
//
// 它持有一个打开了闸门文件的 fd；进程退出（包括被 kill -9）时内核自动释放 flock，因此不会留下
// stale 目录或需要回收的证据。零值 gate（file == nil）表示“平台不支持 flock，退化为无闸门”。
type resourceGate struct {
	file *os.File
}

// release 释放闸门。显式 LOCK_UN 失败也无妨：随后关闭 fd，内核仍会释放这把 flock。
func (g *resourceGate) release() {
	if g == nil || g.file == nil {
		return
	}
	unlockGate(g.file)
	_ = g.file.Close()
}

// acquireResourceGate 获取 resource 专属的排队闸门。
//
// why：`lock.Acquire` 的 artifact precheck/postcheck 要求竞争者在检查窗口内看不到其他 live
// pending。多个进程同时对同一把锁起步时会各自发布 pending，即使短暂拿到 canonical 也会在 postcheck
// 看到别人的 pending 而主动撤回；退避重试仍在同一相位碰撞，5 个进程可能一条都完不成。闸门把“进入
// artifact/canonical 竞争”串成一条队列，同一时刻只有一个进程发布 pending。
//
// wait 为 false 时只尝试一次（Options.WaitBudget 为负）；deadline 只在 wait 为 true 时有效。
// 返回 ctx 的取消错误时调用方负责折算成 CLI_COMMAND_CANCELLED。
func (l *Locker) acquireResourceGate(
	ctx context.Context,
	resource storage.LockResource,
	deadline time.Time,
	wait bool,
) (*resourceGate, error) {
	if !gateFileLockSupported {
		// 没有 flock 的平台退化为无闸门：只保留 acquire 里的有界重试与 canonical 证据检查。
		// 这样竞争仍可能同相位碰撞，但不会因为缺少平台能力而放行两个 writer 同时进入临界区。
		return &resourceGate{}, nil
	}
	path, err := l.paths.LockGateFile(resource)
	if err != nil {
		return nil, err
	}
	// O_NOFOLLOW：locks/ 是 0700 owned 目录，仍然拒绝跟随符号链接去锁别的文件。
	file, err := os.OpenFile(path, gateFileOpenFlags, storage.PrivateFileMode)
	if err != nil {
		return nil, err
	}
	// umask 可能收紧创建权限；已有文件的宽权限也要收敛到 0600。
	if err := file.Chmod(storage.PrivateFileMode); err != nil {
		_ = file.Close()
		return nil, err
	}
	delay := gatePollInitial
	for {
		lockErr := tryLockGate(file)
		if lockErr == nil {
			return &resourceGate{file: file}, nil
		}
		if !errors.Is(lockErr, errGateBusy) {
			_ = file.Close()
			return nil, lockErr
		}
		if !wait || !time.Now().Before(deadline) {
			_ = file.Close()
			return nil, errGateBusy
		}
		sleep := delay
		if remaining := time.Until(deadline); remaining < sleep {
			sleep = remaining
		}
		if err := sleepContext(ctx, sleep); err != nil {
			_ = file.Close()
			return nil, err
		}
		if delay < gatePollMax {
			delay *= 2
		}
	}
}

// sleepContext 等待指定时长，ctx 取消时立即返回取消原因。
func sleepContext(ctx context.Context, duration time.Duration) error {
	if duration <= 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
