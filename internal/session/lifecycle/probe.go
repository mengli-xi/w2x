package lifecycle

import (
	"context"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// probeAttempts 是一次健康探测允许的尝试次数（含首次）。
//
// 只重试一次：control 客户端每个请求最多 2 秒（control.DefaultRequestTimeout），ProofDeadline 5 秒里
// 两次请求仍能返回原始失败（4 秒左右），不会把预算耗尽伪装成取消，也不会让真正不可达的实例把
// `traffic detail` 拖到 5 秒以上。依据是 handshake 已有的做法：`awaitIdentity`/`awaitCapabilities`
// 对 FailureTimeout/FailureUnreachable 按 transient 轮询重试，命中身份不符才立即失败。
const probeAttempts = 2

// probeRetryDelay 是两次探测之间的等待。
//
// 单次超时已经花掉 2 秒，排队压力通常在同一时刻缓解；这里只留一个很短的间隔，让被抢占的
// control 请求有机会排在新的连接之前，而不额外拉长命令时延。
const probeRetryDelay = 100 * time.Millisecond

// probeRunning 对 running Session 做一次只读 full 探测。
//
// 它复用 stop 的所有权证明链（metadata + API pid/port/version/storage + nonce + birth identity），
// 再只读检查能力基线（HTTPS capture、multiple-choice、rules、plugin 策略）。任何不满足都返回
// SESSION_RUNNING_UNHEALTHY：start 不修复、不重启、不旋转 nonce，由 Agent 决定先 stop 再 start。
//
// 传输失败（超时/连接失败）表示“这次探测没读到”，不等价于“实例不健康”，因此在 ProofDeadline
// 内有界重试一次；身份不一致、metadata 漂移、PID 不在属于确定性结论，立即失败，fail-closed 规则不变。
func (u *UseCase) probeRunning(
	ctx context.Context,
	running *session.RunningState,
	p plan.Plan,
) (*HealthProjection, error) {
	probeCtx, cancel := context.WithTimeout(ctx, u.deps.Limits.ProofDeadline)
	defer cancel()
	client, err := u.deps.ControlClient(p.Port)
	if err != nil {
		return nil, unhealthyError(running.ID, "unreachable", "CONTROL_CLIENT_UNAVAILABLE", nil)
	}
	var lastErr error
	for attempt := 1; ; attempt++ {
		health, probeErr, transient := u.attemptProbe(probeCtx, running, p, client)
		// 调用方取消优先于证明结果：不能把中断中的身份 unknown 报成服务不健康。
		if ctx.Err() != nil {
			return nil, cancelled(string(session.StatusRunning), false)
		}
		if probeErr == nil {
			return health, nil
		}
		lastErr = probeErr
		if !transient || attempt >= probeAttempts {
			return nil, lastErr
		}
		timer := time.NewTimer(probeRetryDelay)
		select {
		case <-timer.C:
		case <-probeCtx.Done():
			// 探测预算已用尽：保留最后一次失败（transient 分类），不要改写成“已取消”。
			timer.Stop()
			return nil, lastErr
		}
	}
}

// attemptProbe 执行一次完整的只读探测。
//
// 返回的 transient 表示失败只来自 control 传输（超时/连接失败），可以重试；其余失败是确定性结论。
func (u *UseCase) attemptProbe(
	probeCtx context.Context,
	running *session.RunningState,
	p plan.Plan,
	client *control.Client,
) (*HealthProjection, error, bool) {
	if _, failure := u.deps.Process.ProveOwnership(probeCtx, p, client); failure != nil {
		// 内部探测预算用尽仍是原证明失败，不伪装成用户取消；父取消由 probeRunning 优先处理。
		if probeCtx.Err() == context.Canceled {
			return nil, cancelled(string(session.StatusRunning), false), false
		}
		health, drifts := classifyProofFailure(failure)
		return nil, unhealthyError(running.ID, health, failure.Reason, drifts), failure.Transient
	}
	capabilities, failure := client.Capabilities(probeCtx)
	if failure != nil {
		if failure.Kind == control.FailureCancelled {
			return nil, cancelled(string(session.StatusRunning), false), false
		}
		transient := failure.Kind == control.FailureTimeout || failure.Kind == control.FailureUnreachable
		return nil, unhealthyError(running.ID, "unreachable", failure.Reason, nil), transient
	}
	if gaps := proc.CapabilityGaps(capabilities, p); len(gaps) > 0 {
		return nil, unhealthyError(running.ID, "drifted", "WHISTLE_CAPABILITY_DRIFT", gaps), false
	}
	return &HealthProjection{
		ObservedAt: u.now(),
		Version:    running.CurrentRun.WhistleVersion,
		BindHost:   session.BindHost,
		Port:       p.Port,
		LanURLs:    u.deps.LanURLs(p.Port),
	}, nil, false
}

// classifyProofFailure 把证明失败映射成 health 类别与 drift code。
//
// API 不可达/超时在 proc 的证明结果里都被折叠成 `API_*_UNAVAILABLE`（detail 只在 reasonCode），
// 因此这里统一报 unreachable 并保留原始 reasonCode；metadata 不符属于 drift，其余不符属于
// identity mismatch。任何分支都不回显 expected/actual nonce。
func classifyProofFailure(failure *proc.ProofFailure) (string, []string) {
	switch failure.Reason {
	case "API_SERVER_INFO_UNAVAILABLE", "API_STATUS_UNAVAILABLE", "API_IDENTITY_UNAVAILABLE",
		"API_PID_NOT_LIVE", "API_PID_IDENTITY_UNKNOWN", "METADATA_PID_IDENTITY_UNKNOWN":
		return "unreachable", nil
	case "METADATA_MISSING", "METADATA_UNSAFE", "METADATA_MAIN_MISMATCH",
		"METADATA_STORAGE_MISMATCH", "LEGACY_METADATA_PRESENT",
		"LEGACY_METADATA_UNREADABLE":
		return "drifted", []string{"STARTING_METADATA_MISMATCH"}
	default:
		return "identity-mismatch", nil
	}
}

// unhealthyError 构造 SESSION_RUNNING_UNHEALTHY，并带上安全的 health 分类。
func unhealthyError(sessionID, health, reasonCode string, drifts []string) *protocol.Error {
	details := protocol.Object{
		"sessionId":          sessionID,
		"health":             health,
		"reasonCode":         reasonCode,
		"resultingLifecycle": string(session.StatusRunning),
		"recoveryRequired":   false,
	}
	if len(drifts) > 0 {
		details["driftCodes"] = drifts
	}
	message := "Running session failed the full ensure-running probe"
	switch health {
	case "unreachable":
		message = "Running session control API is unreachable"
	case "drifted":
		message = "Running session drifted from the verified runtime baseline"
	}
	return operational(CodeRunningUnhealthy, message, details)
}
