package process

import (
	"context"
	"time"
)

const (
	// 身份重读沿用启动阶段的 3 次、固定 200 ms 退避；等待只用于暂时失败后的下一次取证。
	identityAttempts = 3
	identityInterval = 200 * time.Millisecond
	// IdentityReadBudget 是一次身份取证的总上限，也供等待共享自身采集的调用方使用。
	// 沿用旧 darwin 两条 2 s 命令计算出的 12.4 s 总预算，切换 sysctl 不改变重读合同。
	IdentityReadBudget = identityAttempts*2*defaultTimeout + (identityAttempts-1)*identityInterval
)

// RetryOptions 注入单调时钟与可取消等待；Deadline 与 Now 使用同一时钟域。
// 零值使用系统时钟、timer 和内部总预算；上限不随调用方长 deadline 扩大。
type RetryOptions struct {
	// Now 必须与 Deadline 在同一个单调时钟域。
	Now func() time.Time
	// Wait 返回 false 表示等待已取消，不能继续采集。
	Wait func(context.Context, time.Duration) bool
	// Deadline 为调用方额外的取证截止点；零值仅使用 context 与内部上限。
	Deadline time.Time
}

// ReadResult 保留最后一次观察与实际采集次数；取消或预算先到时不伪造 live/missing。
type ReadResult struct {
	Observation
	Attempts int
}

// ObserveWithRetry 有界重读 PID 身份，不执行 signal 或其他 mutation。
//
// 只重试 timeout（取证超时）和 io-failed（执行/读取失败）。权限、解析、平台或 scheme
// 不支持均为确定性结果，不重试。最终 unknown 仍是 unknown，不能授权 signal、删除或回收。
// 生产 observer 的 ObserveContext 在平台读取边界检查取消和剩余预算；同步 Identity fake 必须自行
// 保证 Observe 有界，本函数不启动可能遗留的采集 goroutine。
func ObserveWithRetry(ctx context.Context, identity Identity, pid int, options RetryOptions) ReadResult {
	now := options.Now
	if now == nil {
		now = time.Now
	}
	wait := options.Wait
	if wait == nil {
		wait = waitIdentity
	}
	deadline := now().Add(IdentityReadBudget)
	if !options.Deadline.IsZero() && options.Deadline.Before(deadline) {
		deadline = options.Deadline
	}
	budget := deadline.Sub(now())
	readCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	result := ReadResult{Observation: Unknown(ReasonTimeout)}
	for result.Attempts < identityAttempts {
		if readCtx.Err() != nil || !now().Before(deadline) {
			break
		}
		var observation Observation
		if contextual, ok := identity.(interface {
			ObserveContext(context.Context, int) Observation
		}); ok {
			observation = contextual.ObserveContext(readCtx, pid)
		} else {
			observation = identity.Observe(pid)
		}
		result.Attempts++
		// 取消/总预算到期后得到的结果不能继续授权后续操作。
		if readCtx.Err() != nil || !now().Before(deadline) {
			result.Observation = Unknown(ReasonTimeout)
			break
		}
		result.Observation = observation
		if observation.Status != StatusUnknown || (observation.Reason != ReasonTimeout && observation.Reason != ReasonIOFailed) {
			break
		}
		remaining := deadline.Sub(now())
		if result.Attempts == identityAttempts || remaining <= identityInterval {
			break
		}
		if !wait(readCtx, identityInterval) {
			break
		}
	}
	return result
}

// waitIdentity 的 timer 只负责重读退避，不代表进程 ready 或已退出。
func waitIdentity(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
