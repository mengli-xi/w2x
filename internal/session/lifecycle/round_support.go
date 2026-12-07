package lifecycle

import (
	"context"

	"w2x/internal/process"
	"w2x/internal/session"
)

// 本文件提供 Round 生命周期需要的两个运行实例事实。
//
// 它们与 `session start/stop` 共用同一套探测与身份判据：Round 命令不能自己发明第二份“健康”或
// “进程已消失”的定义，否则同一个实例在 `session status` 与 `record stop` 里会得到两种结论。

// EnsureHealthy 对 running Session 做一次只读完整健康探测。
//
// 它复用 ensure-running 的所有权证明链与能力基线；任何不满足都返回 SESSION_RUNNING_UNHEALTHY。
// 它不写 state、不重启、不修复 Whistle：调用方只能据此拒绝操作。control 传输失败的有界重试在
// probeRunning 内完成，因此对调用方仍是“一次探测”，不改变错误语义。
func (u *UseCase) EnsureHealthy(ctx context.Context, sessionID string) error {
	state, err := u.requireState(sessionID)
	if err != nil {
		return err
	}
	running, ok := state.(*session.RunningState)
	if !ok {
		return operational(CodeBusy, "Session is not running",
			map[string]any{"sessionId": sessionID, "lifecycle": string(state.Lifecycle())})
	}
	plan, err := u.prov.PlanFromRun(running.ID, running.LaunchIntent, running.CurrentRun)
	if err != nil {
		return withLifecycle(err, session.StatusRunning, false)
	}
	if _, err := u.probeRunning(ctx, running, plan); err != nil {
		return err
	}
	return nil
}

// ProvenGone 判断一次运行实例的 Whistle 进程是否被证明已经消失。
//
// 只有 birth identity 明确 missing/reused **且**旧 identity nonce 不再被该端口服务时才返回 true。
// live、unknown 或旧 nonce 仍在应答都返回 false：unknown 不授权离线收敛，仍在应答的实例必须由正常
// 的 control 路径处理。
func (u *UseCase) ProvenGone(ctx context.Context, run session.CurrentRun) (bool, error) {
	switch u.deps.Identity.Compare(run.ProcessStartID, process.ObserveWithRetry(ctx, u.deps.Identity, run.APIPID, process.RetryOptions{Now: u.deps.Clock.Now, Wait: u.deps.IdentityWait}).Observation).Status {
	case process.ComparisonMissing, process.ComparisonReused:
	default:
		return false, nil
	}
	client, err := u.deps.ControlClient(run.Proxy.Port)
	if err != nil {
		// 构造不出客户端说明这个端口已经不可用，旧实例不可能还在应答。
		return true, nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, u.deps.Limits.ProbeTimeout)
	defer cancel()
	value, present, failure := client.IdentityValue(probeCtx, run.IdentityKey)
	if failure != nil || !present {
		return true, nil
	}
	return value != run.IdentityNonce, nil
}
