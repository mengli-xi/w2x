package query

import (
	"context"
	"errors"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/status"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/proc"
)

// 健康探测只读 control API 与 Starting metadata，不发送任何 mutation。
//
// 探测结果永远是数据事实：unreachable/timeout/identity-mismatch/drifted 都不让命令失败，也不触发
// 修复、重启或 state 写入。这正是“只读命令不隐式修复”（DESIGN §3.2）在 query 上的落点。

// probeScope 是探测范围。summary 供 list 使用，full 供 status 使用。
type probeScope string

const (
	// probeSummary 读取 server-info/status/identity，验证身份并比较版本/bind host。
	probeSummary probeScope = "summary"
	// probeFull 在 summary 之后追加 capability 与 LAN 地址重算。
	probeFull probeScope = "full"
)

// 查询命令种类，决定注解里的 hint 形状。
const (
	// statusCommand 表示 `session status`。
	statusCommand = "status"
	// listCommand 表示 `session list`。
	listCommand = "list"
)

// probeOutcome 是一次“探测 + generation 复核”的结论。
//
// 用它替代多返回值：健康事实、最新 state、是否跨代、是否被取消、state 是否已消失，都是调用方必须
// 分别处理的独立事实；混进一个 error 会诱导调用方把“state 被删除”当成普通失败。
type probeOutcome struct {
	// Health 是本次可发布的健康投影。
	Health any
	// State 是复核后的最新 state；Missing 为 true 时为 nil。
	State session.State
	// StateChanged 表示探测期间 generation 变化过。
	StateChanged bool
	// Missing 表示探测结束后 state 已不存在。
	Missing bool
	// Cancelled 表示父 context 被取消。
	Cancelled bool
	// Err 是重读 state 时的稳定错误。
	Err error
}

// probeWithGeneration 完成一次探测，并在探测后复核 durable generation。
//
// 复核是必须的：探测期间 Session 可能已被 stop/start，把旧 incarnation 的 health 拼到新 state 上会让
// Agent 得到互相矛盾的结论。generation 变化时最多在剩余预算内重试一次；第二次仍变化就只发布最新
// durable state + not-probed + SESSION_STATE_CHANGED_DURING_QUERY，不再申请新预算。
func (u *UseCase) probeWithGeneration(
	ctx context.Context,
	state *session.RunningState,
	scope probeScope,
	budget time.Duration,
) probeOutcome {
	deadline := time.Now().Add(budget)
	out := probeOutcome{State: state}
	out.Health, out.Cancelled = u.probeRunning(ctx, state, scope, remaining(deadline))
	if out.Cancelled {
		return out
	}
	if !u.rereadInto(ctx, &out, state) {
		return out
	}
	if out.Missing {
		out.Health = status.NotProbed()
		return out
	}
	fresh, isRunning := out.State.(*session.RunningState)
	if !isRunning {
		// lifecycle 已不再是 running：旧 health 描述的是另一个 lifecycle，必须丢弃。
		out.Health = status.NotProbed()
		return out
	}
	if !out.StateChanged {
		// 同一 generation：本次 health（包括 timeout/unreachable）描述的就是当前实例。
		return out
	}
	if remaining(deadline) <= 0 {
		// 跨代但预算不允许重试：只发布最新 durable 结论，不把旧 incarnation 的 health 拼上去。
		out.Health = status.NotProbed()
		return out
	}
	out.Health, out.Cancelled = u.probeRunning(ctx, fresh, scope, remaining(deadline))
	if out.Cancelled {
		return out
	}
	if !u.rereadInto(ctx, &out, fresh) {
		return out
	}
	if out.Missing {
		out.Health = status.NotProbed()
		return out
	}
	if latest, latestRunning := out.State.(*session.RunningState); !latestRunning || !sameRunningGeneration(fresh, latest) {
		out.Health = status.NotProbed()
	}
	return out
}

// rereadInto 重读 state 并写入 out。
//
// 返回 false 表示最新 state 无法证明（取消或读取失败），调用方不得发布本次 health。state 被删除时
// 只标记 Missing 与 StateChanged：status 据此报 SESSION_NOT_FOUND，list 保留原投影并提示 state 变化。
func (u *UseCase) rereadInto(ctx context.Context, out *probeOutcome, previous *session.RunningState) bool {
	if ctx.Err() != nil {
		out.Cancelled = true
		return false
	}
	fresh, err := u.deps.Repository.ReadState(previous.ID)
	if err != nil {
		out.Err = protocol.FromError(err)
		return false
	}
	if fresh == nil {
		out.Missing = true
		out.StateChanged = true
		return true
	}
	if !sameRunningGeneration(previous, fresh) {
		out.StateChanged = true
	}
	out.State = fresh
	return true
}

// sameRunningGeneration 判断 next 是否仍是 previous 的同一次 running incarnation。
//
// 判据固定为 sessionId + revision + incarnationId（契约 §7）：revision 变化可能来自无关写入，但
// 在查询语义下仍意味着“探测期间 state 变了”，不能把旧观察当成当前事实。
func sameRunningGeneration(previous *session.RunningState, next session.State) bool {
	running, ok := next.(*session.RunningState)
	if !ok {
		return false
	}
	return running.ID == previous.ID &&
		running.Identity().Revision == previous.Identity().Revision &&
		running.CurrentRun.IncarnationID == previous.CurrentRun.IncarnationID
}

// probeRunning 做一次有界的只读健康探测。
//
// 顺序固定：计划重建 → control 客户端 → 所有权证明 → （full）capability → （full）LAN 重算。
// 所有权证明已覆盖 control API 可达性、API PID、端口、storage、version 与 identity nonce，因此这里
// 不重复发单独的握手请求，避免同一事实出现两套判定。
func (u *UseCase) probeRunning(
	ctx context.Context,
	running *session.RunningState,
	scope probeScope,
	budget time.Duration,
) (any, bool) {
	observedAt := u.now()
	if budget <= 0 {
		return timeoutHealth(scope, observedAt), false
	}
	probeCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	plan, err := u.deps.Provision.PlanFromRun(running.ID, running.LaunchIntent, running.CurrentRun)
	if err != nil {
		// durable 路径/身份不能重建计划说明本 state 已不可信：这是 drift（metadata 证据不可用），
		// 而不是“Whistle 坏了”。查询不因此改写 state。
		return driftedMetadata(scope, observedAt, running, "unsafe"), false
	}
	client, clientErr := u.deps.Provision.ControlClient(plan.Port)
	if clientErr != nil {
		return status.UnreachableHealth{
			Status: "unreachable", ProbeScope: string(scope), ObservedAt: observedAt,
		}, false
	}
	ownership, failure := u.deps.Prover.ProveOwnership(probeCtx, plan, client)
	if failure != nil {
		return u.proofFailureHealth(probeCtx, scope, running, failure, observedAt)
	}

	server := ownership.Server
	version := server.Version
	bindHost := server.BindHost
	port := server.Port
	lanURLs := status.NonNilStrings(running.CurrentRun.Proxy.LanURLs)
	var drifts []status.Drift
	if bindHost != session.BindHost {
		drifts = append(drifts, status.Drift{Code: status.DriftBindHostChanged})
	}
	if version != running.CurrentRun.WhistleVersion {
		drifts = append(drifts, status.Drift{Code: status.DriftWhistleVersionChanged})
	}
	if scope == probeFull {
		capabilities, capabilityFailure := client.Capabilities(probeCtx)
		if capabilityFailure != nil {
			return u.controlFailureHealth(ctx, probeCtx, scope, capabilityFailure, observedAt)
		}
		drifts = append(drifts, capabilityDrifts(proc.CapabilityGaps(capabilities, plan))...)
		lanURLs = capLanURLs(u.deps.LanURLs(port))
		if !status.LanURLsEqualSet(lanURLs, running.CurrentRun.Proxy.LanURLs) {
			drifts = append(drifts, status.Drift{Code: status.DriftLanURLsChanged})
		}
	}
	drifts = status.NormalizeDrifts(drifts)
	if len(drifts) == 0 {
		return status.HealthyRunningProbe(string(scope), observedAt, version, bindHost, port, lanURLs), false
	}
	return status.DriftedHealth{
		Status:     "drifted",
		ProbeScope: string(scope),
		ObservedAt: observedAt,
		Version:    version,
		BindHost:   bindHost,
		Port:       port,
		LanURLs:    status.NonNilStrings(lanURLs),
		Drifts:     drifts,
	}, false
}

// proofFailureHealth 把所有权证明失败映射成健康投影。
//
// 只有“已解析字段的正面不匹配”才算 identity-mismatch；传输失败、PID/birth 不可读都属于
// unreachable，metadata 证据不符属于 drifted。任何分支都不回显 nonce 或内部路径。
func (u *UseCase) proofFailureHealth(
	probeCtx context.Context,
	scope probeScope,
	running *session.RunningState,
	failure *proc.ProofFailure,
	observedAt string,
) (any, bool) {
	if probeCtx.Err() != nil {
		if errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
			return timeoutHealth(scope, observedAt), false
		}
		return nil, true
	}
	switch failure.Reason {
	case "API_SERVER_INFO_UNAVAILABLE", "API_STATUS_UNAVAILABLE", "API_IDENTITY_UNAVAILABLE",
		"API_PID_NOT_LIVE", "API_PID_IDENTITY_UNKNOWN", "METADATA_PID_IDENTITY_UNKNOWN":
		return status.UnreachableHealth{
			Status: "unreachable", ProbeScope: string(scope), ObservedAt: observedAt,
		}, false
	case "METADATA_MISSING":
		return driftedMetadata(scope, observedAt, running, "missing"), false
	case "METADATA_UNSAFE", "LEGACY_METADATA_PRESENT", "LEGACY_METADATA_UNREADABLE":
		return driftedMetadata(scope, observedAt, running, "unsafe"), false
	case "METADATA_MAIN_MISMATCH":
		return driftedMetadata(scope, observedAt, running, "options"), false
	case "METADATA_STORAGE_MISMATCH":
		return driftedMetadata(scope, observedAt, running, "storage"), false
	case "METADATA_PID_NOT_API_PID":
		return driftedMetadata(scope, observedAt, running, "pid"), false
	case "API_IDENTITY_MISMATCH":
		return identityMismatch(scope, observedAt, "nonce-mismatch"), false
	case "API_PORT_MISMATCH":
		return identityMismatch(scope, observedAt, "port"), false
	case "API_STORAGE_MISMATCH":
		return identityMismatch(scope, observedAt, "storage"), false
	case "API_PID_IDENTITY_CHANGED":
		return identityMismatch(scope, observedAt, "api-pid"), false
	case "API_VERSION_MISMATCH":
		// 版本变化是 runtime drift，不是身份冒充；durable 身份仍然成立。
		return status.DriftedHealth{
			Status:     "drifted",
			ProbeScope: string(scope),
			ObservedAt: observedAt,
			Version:    running.CurrentRun.WhistleVersion,
			BindHost:   session.BindHost,
			Port:       running.CurrentRun.Proxy.Port,
			LanURLs:    status.NonNilStrings(running.CurrentRun.Proxy.LanURLs),
			Drifts:     []status.Drift{{Code: status.DriftWhistleVersionChanged}},
		}, false
	default:
		// 未分类的证明失败不能当作 healthy，也不能猜成身份冒充。
		return status.UnreachableHealth{
			Status: "unreachable", ProbeScope: string(scope), ObservedAt: observedAt,
		}, false
	}
}

// controlFailureHealth 把 control 读取失败映射成健康投影。
func (u *UseCase) controlFailureHealth(
	parent context.Context,
	probeCtx context.Context,
	scope probeScope,
	failure *control.Failure,
	observedAt string,
) (any, bool) {
	if parent.Err() != nil {
		return nil, true
	}
	if failure == nil {
		return status.UnreachableHealth{
			Status: "unreachable", ProbeScope: string(scope), ObservedAt: observedAt,
		}, false
	}
	switch failure.Kind {
	case control.FailureTimeout:
		return timeoutHealth(scope, observedAt), false
	case control.FailureCancelled:
		if probeCtx.Err() != nil && errors.Is(probeCtx.Err(), context.DeadlineExceeded) {
			return timeoutHealth(scope, observedAt), false
		}
		return status.UnreachableHealth{
			Status: "unreachable", ProbeScope: string(scope), ObservedAt: observedAt,
		}, false
	case control.FailureHTTP, control.FailureIncompatible:
		return status.DriftedHealth{
			Status:     "drifted",
			ProbeScope: string(scope),
			ObservedAt: observedAt,
			Drifts: []status.Drift{{
				Code: status.DriftControlAPIIncompatible, ReasonCode: failure.Reason,
			}},
		}, false
	default:
		return status.UnreachableHealth{
			Status: "unreachable", ProbeScope: string(scope), ObservedAt: observedAt,
		}, false
	}
}

// driftedMetadata 构造 Starting metadata 漂移健康投影。
func driftedMetadata(scope probeScope, observedAt string, running *session.RunningState, reason string) status.DriftedHealth {
	return status.DriftedHealth{
		Status:     "drifted",
		ProbeScope: string(scope),
		ObservedAt: observedAt,
		Version:    running.CurrentRun.WhistleVersion,
		BindHost:   session.BindHost,
		Port:       running.CurrentRun.Proxy.Port,
		LanURLs:    status.NonNilStrings(running.CurrentRun.Proxy.LanURLs),
		Drifts: []status.Drift{{
			Code: status.DriftStartingMetadataMismatch, Reason: reason,
		}},
	}
}

// identityMismatch 构造身份不匹配健康投影。
func identityMismatch(scope probeScope, observedAt, reason string) status.IdentityMismatchHealth {
	return status.IdentityMismatchHealth{
		Status:     "identity-mismatch",
		ProbeScope: string(scope),
		ObservedAt: observedAt,
		Reason:     reason,
	}
}

// timeoutHealth 构造探测超时健康投影。
func timeoutHealth(scope probeScope, observedAt string) status.TimeoutHealth {
	return status.TimeoutHealth{Status: "timeout", ProbeScope: string(scope), ObservedAt: observedAt}
}

// capabilityDrifts 把 preflight 共用的 capability gap code 映射成公开 drift。
//
// 复用 proc.CapabilityGaps（与启动握手同一份判定），只改变公开形状：启动握手关心“要发哪些修复
// 请求”，查询关心“哪些能力事实漂移了”。plugin 相关 gap 统一收敛到一个
// PLUGIN_POLICY_MISMATCH，并用 reason 表达具体原因。
func capabilityDrifts(gaps []string) []status.Drift {
	drifts := make([]status.Drift, 0, len(gaps))
	for _, gap := range gaps {
		switch gap {
		case status.DriftHTTPSCaptureDisabled, status.DriftMultipleChoiceDisabled,
			status.DriftRulesDisabled, status.DriftMultiEnvEnabled:
			drifts = append(drifts, status.Drift{Code: gap})
		case "GLOBAL_PLUGINS_DISABLED":
			drifts = append(drifts, status.Drift{
				Code: status.DriftPluginPolicyMismatch, Reason: "global-disabled",
			})
		case "GLOBAL_PLUGIN_DISCOVERED":
			drifts = append(drifts, status.Drift{
				Code: status.DriftPluginPolicyMismatch, Reason: "unexpected",
			})
		case "PLUGIN_NOT_DISCOVERED":
			drifts = append(drifts, status.Drift{
				Code: status.DriftPluginPolicyMismatch, Reason: "missing",
			})
		case "PLUGIN_DISABLED":
			drifts = append(drifts, status.Drift{
				Code: status.DriftPluginPolicyMismatch, Reason: "disabled",
			})
		case "PLUGIN_PACKAGE_MISMATCH":
			drifts = append(drifts, status.Drift{
				Code: status.DriftPluginPolicyMismatch, Reason: "package-mismatch",
			})
		default:
			// 未识别的 capability gap 也是漂移；用 CONTROL_API_INCOMPATIBLE 保留稳定原因码，
			// 避免把“未知能力不满足”静默当作 healthy。
			drifts = append(drifts, status.Drift{
				Code: status.DriftControlAPIIncompatible, ReasonCode: gap,
			})
		}
	}
	return drifts
}

// capLanURLs 把重算的 LAN 地址限制在公开上限内。
func capLanURLs(urls []string) []string {
	if len(urls) > session.MaxLanURLs {
		return urls[:session.MaxLanURLs]
	}
	if urls == nil {
		return []string{}
	}
	return urls
}

// remaining 返回距离 deadline 的剩余时间；过期返回 0。
func remaining(deadline time.Time) time.Duration {
	left := time.Until(deadline)
	if left <= 0 {
		return 0
	}
	return left
}
