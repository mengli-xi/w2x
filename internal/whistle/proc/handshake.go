package proc

import (
	"context"
	"time"

	"w2x/internal/whistle/control"
	"w2x/internal/whistle/plan"
)

const (
	// initialBackoff 是握手轮询的首次间隔。
	initialBackoff = 100 * time.Millisecond
	// maxBackoff 是握手轮询的最长间隔。
	maxBackoff = time.Second
)

// HandshakeStage 是握手阶段的固定 enum。
type HandshakeStage string

const (
	// HandshakeStageSpawn 表示尚未完成 storage 匹配（port ownership milestone 之前）。
	HandshakeStageSpawn HandshakeStage = "spawn"
	// HandshakeStageIdentity 表示已确认 storage，正在读回 identity nonce。
	HandshakeStageIdentity HandshakeStage = "identity"
	// HandshakeStageCapability 表示正在读取/修正 capability。
	HandshakeStageCapability HandshakeStage = "capability"
	// HandshakeStageManagedLists 表示正在做 managed list 的只读 capability 检查。
	HandshakeStageManagedLists HandshakeStage = "managed-lists"
)

// HandshakeFailureKind 是握手失败的封闭分类。
type HandshakeFailureKind string

const (
	// HandshakePortOccupied 表示 milestone 之前端口上的 listener 不是本次候选。
	HandshakePortOccupied HandshakeFailureKind = "port-occupied"
	// HandshakeVersionUnsupported 表示已确认 storage，但 Whistle 版本与冻结安装不符。
	HandshakeVersionUnsupported HandshakeFailureKind = "version-unsupported"
	// HandshakeIdentityMismatch 表示 identity nonce 无法精确读回。
	HandshakeIdentityMismatch HandshakeFailureKind = "identity-mismatch"
	// HandshakeAPIIncompatible 表示 endpoint 或最小响应结构不兼容。
	HandshakeAPIIncompatible HandshakeFailureKind = "api-incompatible"
	// HandshakeCapabilityUnavailable 表示 capture/multiple-choice/rules 等效果不满足。
	HandshakeCapabilityUnavailable HandshakeFailureKind = "capability-unavailable"
	// HandshakePluginUnavailable 表示 allowlist plugin 未发现/被禁用，或 disabled 模式出现全局 plugin。
	HandshakePluginUnavailable HandshakeFailureKind = "plugin-unavailable"
	// HandshakeTimeout 表示 caller deadline 到期仍未 ready。
	HandshakeTimeout HandshakeFailureKind = "timeout"
	// HandshakeCancelled 表示 caller 主动取消。
	HandshakeCancelled HandshakeFailureKind = "cancelled"
)

// HandshakeFailure 是 typed 握手失败。
type HandshakeFailure struct {
	// Kind 是失败分类。
	Kind HandshakeFailureKind
	// Stage 是失败发生的握手阶段；与 HandshakeResult.Stage 一致。
	Stage HandshakeStage
	// Reason 是稳定原因码。
	Reason string
	// Detail 是可公开的短诊断，不含 nonce/config 内容。
	Detail string
}

// OwnershipProbe 是 port ownership milestone 之后的只读证据。
//
// Server 与 Status 是同一轮已确认 storage 匹配的响应；调用方据此记录 spawn-observed
// checkpoint，再继续做 identity/capability preflight。它不证明 nonce 或 capability。
type OwnershipProbe struct {
	// Server 是 server-info 的已验证字段。
	Server control.ServerInfo
	// Status 是 status 的已验证字段（storage 等于计划的 encoded storage）。
	Status control.Status
}

// HandshakeObservation 是成功后调用方可以持久化的只读事实。
type HandshakeObservation struct {
	Server       control.ServerInfo
	Status       control.Status
	Capabilities control.Capabilities
	// ManagedLists 是握手时读到的 managed list 事实。
	//
	// 握手只读不写：HTTPS intercept 基线与 Session Rules 的物化属于 internal/config/materialize。
	// 这里保留读回的正文/selected/顺序/优先级，是为了证明 Whistle 的优先级设置（backRulesFirst 必须
	// 关闭）并让诊断能区分“能力不满足”和“物化 drift”。
	ManagedLists control.ManagedLists
	// Repaired 记录本次实际发送过的 capability mutation，顺序稳定。
	Repaired []control.Repair
}

// HandshakeResult 是启动握手结果。
//
// PortOwned 在 status.storage 匹配后为 true；之后任何失败都不再按端口碰撞处理。
type HandshakeResult struct {
	Ready       bool
	PortOwned   bool
	Stage       HandshakeStage
	Failure     *HandshakeFailure
	Observation *HandshakeObservation
}

// Handshake 按 §6.1 的顺序完成启动握手。
//
// 它是 AwaitPortOwnership + Preflight 的组合入口，行为与拆分前一致：在 storage 匹配之前只发 GET，
// 且任何“有人在监听但不是本次候选”的响应都判为 port-occupied；storage 匹配后失败才返回具体
// identity/capability/plugin 错误。总 deadline 由 ctx 决定，本函数不会自行延长或重置它。
func (a *Adapter) Handshake(ctx context.Context, p plan.Plan, client *control.Client) HandshakeResult {
	owned, failure := a.AwaitPortOwnership(ctx, p, client)
	if failure != nil {
		return HandshakeResult{Stage: failure.Stage, Failure: failure}
	}
	observation, failure := a.Preflight(ctx, p, client, owned)
	if failure != nil {
		return HandshakeResult{PortOwned: true, Stage: failure.Stage, Failure: failure}
	}
	return HandshakeResult{
		Ready:       true,
		PortOwned:   true,
		Stage:       HandshakeStageManagedLists,
		Observation: &observation,
	}
}

// AwaitPortOwnership 轮询到 status.storage 与计划一致为止（port ownership milestone）。
//
// 成功返回同一轮的 server-info/status 证据，之后任何失败都不再按端口碰撞处理。milestone 之前
// connection refused、网络错误、5xx 与 timeout 在 deadline 内重试；4xx、非法响应与 storage/端口
// 不匹配立即返回 HandshakePortOccupied，调用方据此决定是否换端口。
func (a *Adapter) AwaitPortOwnership(ctx context.Context, p plan.Plan, client *control.Client) (OwnershipProbe, *HandshakeFailure) {
	if err := p.Validate(); err != nil {
		return OwnershipProbe{}, &HandshakeFailure{
			Kind:   HandshakeAPIIncompatible,
			Stage:  HandshakeStageSpawn,
			Reason: "PLAN_INVALID",
		}
	}
	backoff := initialBackoff
	for {
		if failure := contextFailure(ctx, HandshakeStageSpawn); failure != nil {
			return OwnershipProbe{}, failure
		}
		server, failure := client.ServerInfo(ctx)
		if failure != nil {
			result, retry := a.handlePollFailure(ctx, failure, HandshakeStageSpawn, "NON_WHISTLE_LISTENER")
			if result != nil {
				return OwnershipProbe{}, result.Failure
			}
			if retry {
				backoff = a.nextBackoff(ctx, backoff)
				continue
			}
		}
		if server.Port != p.Port {
			// 端口上的 listener 报告的端口与计划不符：在 milestone 之前一律按碰撞处理。
			return OwnershipProbe{}, &HandshakeFailure{
				Kind:   HandshakePortOccupied,
				Stage:  HandshakeStageSpawn,
				Reason: "SERVER_PORT_MISMATCH",
			}
		}
		status, failure := client.Status(ctx)
		if failure != nil {
			result, retry := a.handlePollFailure(ctx, failure, HandshakeStageSpawn, "STATUS_UNVERIFIED")
			if result != nil {
				return OwnershipProbe{}, result.Failure
			}
			if retry {
				backoff = a.nextBackoff(ctx, backoff)
				continue
			}
		}
		if status.Storage != p.EncodedStorage {
			// 只有 storage 精确匹配才是本次候选；此前收到的任何响应都不能证明归属。
			return OwnershipProbe{}, &HandshakeFailure{
				Kind:   HandshakePortOccupied,
				Stage:  HandshakeStageSpawn,
				Reason: "STORAGE_MISMATCH",
			}
		}
		return OwnershipProbe{Server: server, Status: status}, nil
	}
}

// Preflight 在 port ownership milestone 之后完成 bind/version/identity/capability/baseline 验证。
//
// owned 必须来自同一候选的 AwaitPortOwnership；本函数不再判定端口碰撞，任何失败都是该实例的具体
// 问题（绑定地址、版本、nonce、capability、plugin 或 baseline）。deadline 同样由 ctx 决定。
func (a *Adapter) Preflight(
	ctx context.Context,
	p plan.Plan,
	client *control.Client,
	owned OwnershipProbe,
) (HandshakeObservation, *HandshakeFailure) {
	if err := p.Validate(); err != nil {
		return HandshakeObservation{}, &HandshakeFailure{
			Kind:   HandshakeAPIIncompatible,
			Stage:  HandshakeStageSpawn,
			Reason: "PLAN_INVALID",
		}
	}
	if owned.Status.Storage != p.EncodedStorage {
		return HandshakeObservation{}, &HandshakeFailure{
			Kind:   HandshakePortOccupied,
			Stage:  HandshakeStageSpawn,
			Reason: "STORAGE_MISMATCH",
		}
	}
	if owned.Server.BindHost != plan.BindHost {
		return HandshakeObservation{}, &HandshakeFailure{
			Kind:   HandshakeAPIIncompatible,
			Stage:  HandshakeStageSpawn,
			Reason: "BIND_HOST_MISMATCH",
			Detail: plan.BindHost,
		}
	}
	if owned.Server.Version != p.Installation.Version || owned.Status.Version != p.Installation.Version {
		return HandshakeObservation{}, &HandshakeFailure{
			Kind:   HandshakeVersionUnsupported,
			Stage:  HandshakeStageIdentity,
			Reason: "WHISTLE_VERSION_UNSUPPORTED",
			Detail: p.Installation.Version,
		}
	}
	if failure := a.awaitIdentity(ctx, p, client); failure != nil {
		return HandshakeObservation{}, failure
	}
	capabilities, repaired, failure := a.awaitCapabilities(ctx, p, client)
	if failure != nil {
		return HandshakeObservation{}, failure
	}
	managedLists, failure := a.awaitManagedLists(ctx, client)
	if failure != nil {
		return HandshakeObservation{}, failure
	}
	return HandshakeObservation{
		Server:       owned.Server,
		Status:       owned.Status,
		Capabilities: capabilities,
		ManagedLists: managedLists,
		Repaired:     repaired,
	}, nil
}

// awaitIdentity 轮询 identity Value，直到读回 nonce 或 context 结束。
//
// 值存在但不等于 nonce 立即失败（已确认 storage 后不能再换端口）；值缺失则持续重试，deadline
// 到期按 timeout 处理，避免把“配置尚未生效”误报成 identity mismatch。
func (a *Adapter) awaitIdentity(ctx context.Context, p plan.Plan, client *control.Client) *HandshakeFailure {
	backoff := initialBackoff
	for {
		if failure := contextFailure(ctx, HandshakeStageIdentity); failure != nil {
			return failure
		}
		value, present, failure := client.IdentityValue(ctx, p.IdentityKey)
		if failure != nil {
			result, retry := a.handlePollFailure(ctx, failure, HandshakeStageIdentity, "IDENTITY_UNREADABLE")
			if result != nil {
				return result.Failure
			}
			if retry {
				backoff = a.nextBackoff(ctx, backoff)
				continue
			}
		}
		if present && value == p.IdentityNonce {
			return nil
		}
		if present {
			return &HandshakeFailure{Kind: HandshakeIdentityMismatch, Stage: HandshakeStageIdentity, Reason: "WHISTLE_IDENTITY_MISMATCH"}
		}
		backoff = a.nextBackoff(ctx, backoff)
	}
}

// awaitCapabilities 读取并（必要时）一次性修正 capability，然后重新读取。
//
// 修正顺序固定：capture → multiple-choice → rules → global plugins → 单个 plugin。每个动作
// 最多发送一次，之后只信任 read-back；仍不满足则返回 typed capability/plugin failure。
func (a *Adapter) awaitCapabilities(
	ctx context.Context,
	p plan.Plan,
	client *control.Client,
) (control.Capabilities, []control.Repair, *HandshakeFailure) {
	capabilities, failure := a.readCapabilities(ctx, client)
	if failure != nil {
		return control.Capabilities{}, nil, failure
	}
	repairs, failure := capabilityRepairs(capabilities, p)
	if failure != nil {
		return control.Capabilities{}, nil, failure
	}
	for _, repair := range repairs {
		if repairFailure := client.RepairCapability(ctx, repair); repairFailure != nil {
			return control.Capabilities{}, repairs, mapControlFailure(repairFailure, HandshakeStageCapability)
		}
	}
	if len(repairs) > 0 {
		capabilities, failure = a.readCapabilities(ctx, client)
		if failure != nil {
			return control.Capabilities{}, repairs, failure
		}
	}
	remaining, failure := capabilityRepairs(capabilities, p)
	if failure != nil {
		return control.Capabilities{}, repairs, failure
	}
	if len(remaining) > 0 {
		kind := HandshakeCapabilityUnavailable
		reason := "WHISTLE_CAPABILITY_UNAVAILABLE"
		for _, repair := range remaining {
			if repair.Kind == control.RepairEnabledPlugin {
				kind = HandshakePluginUnavailable
				reason = "WHISTLE_PLUGIN_UNAVAILABLE"
				break
			}
		}
		return control.Capabilities{}, repairs, &HandshakeFailure{Kind: kind, Stage: HandshakeStageCapability, Reason: reason}
	}
	return capabilities, repairs, nil
}

// readCapabilities 重试 transient 失败，直到 deadline 或拿到合法响应。
func (a *Adapter) readCapabilities(ctx context.Context, client *control.Client) (control.Capabilities, *HandshakeFailure) {
	backoff := initialBackoff
	for {
		if failure := contextFailure(ctx, HandshakeStageCapability); failure != nil {
			return control.Capabilities{}, failure
		}
		capabilities, failure := client.Capabilities(ctx)
		if failure == nil {
			return capabilities, nil
		}
		result, retry := a.handlePollFailure(ctx, failure, HandshakeStageCapability, "CAPABILITIES_UNREADABLE")
		if result != nil {
			return control.Capabilities{}, result.Failure
		}
		if !retry {
			return control.Capabilities{}, mapControlFailure(failure, HandshakeStageCapability)
		}
		backoff = a.nextBackoff(ctx, backoff)
	}
}

// capabilityRepairs 计算还需要的修正动作；同时返回无法修正的 typed failure。
func capabilityRepairs(capabilities control.Capabilities, p plan.Plan) ([]control.Repair, *HandshakeFailure) {
	repairs, _, failure := analyzeCapabilities(capabilities, p)
	if failure != nil {
		return repairs, failure
	}
	return repairs, nil
}

// CapabilityGaps 返回当前 capability 与启动计划之间的只读差异。
//
// 它与启动握手使用同一份判定（analyzeCapabilities），只是把“需要发什么修复请求”换成稳定的
// reason code 列表：running Session 的 ensure-running 探针必须能报告 drift，但不能为了探针发送任何
// mutation。顺序固定，便于比较与测试。
func CapabilityGaps(capabilities control.Capabilities, p plan.Plan) []string {
	_, gaps, failure := analyzeCapabilities(capabilities, p)
	if failure != nil {
		return append(gaps, failure.Reason)
	}
	return gaps
}

// analyzeCapabilities 同时产出修复动作与只读 drift code。
//
// 两者必须来自同一判定：如果探针与握手各写一套，就可能出现“探针说 healthy、start 说需要修复”的
// 自相矛盾。gaps 的顺序固定为 capture → multiple-choice → rules → global plugins → plugin，
// 与修复顺序一致。
func analyzeCapabilities(capabilities control.Capabilities, p plan.Plan) ([]control.Repair, []string, *HandshakeFailure) {
	if capabilities.MultiEnv != nil && *capabilities.MultiEnv {
		// multiEnv 下 HTTPS capture 恒为 false，无法通过单项修复解决。
		return nil, []string{"MULTI_ENV_ENABLED"},
			&HandshakeFailure{Kind: HandshakeCapabilityUnavailable, Stage: HandshakeStageCapability, Reason: "MULTI_ENV_ENABLED"}
	}
	var repairs []control.Repair
	var gaps []string
	if !capabilities.InterceptHttpsConnects {
		repairs = append(repairs, control.Repair{Kind: control.RepairHTTPSIntercept})
		gaps = append(gaps, "HTTPS_CAPTURE_DISABLED")
	}
	if !capabilities.AllowMultipleChoice {
		repairs = append(repairs, control.Repair{Kind: control.RepairMultipleChoice})
		gaps = append(gaps, "MULTIPLE_CHOICE_DISABLED")
	}
	if capabilities.DisabledAllRules {
		repairs = append(repairs, control.Repair{Kind: control.RepairRules})
		gaps = append(gaps, "RULES_DISABLED")
	}
	if capabilities.DisabledAllPlugins {
		repairs = append(repairs, control.Repair{Kind: control.RepairGlobalPlugins})
		gaps = append(gaps, "GLOBAL_PLUGINS_DISABLED")
	}

	discovered := make(map[string]control.PluginEntry, len(capabilities.Plugins))
	for _, entry := range capabilities.Plugins {
		discovered[entry.Protocol] = entry
	}
	switch p.Plugins.Mode {
	case plan.PluginModeAllowlist:
		for _, requested := range p.Plugins.Requested {
			entry, found := discovered[requested.Protocol]
			if !found {
				gaps = append(gaps, "PLUGIN_NOT_DISCOVERED")
				return repairs, gaps, &HandshakeFailure{
					Kind:   HandshakePluginUnavailable,
					Stage:  HandshakeStageCapability,
					Reason: "PLUGIN_NOT_DISCOVERED",
					Detail: requested.Protocol,
				}
			}
			if requested.PackageName != "" && entry.ModuleName != requested.PackageName {
				gaps = append(gaps, "PLUGIN_PACKAGE_MISMATCH")
				return repairs, gaps, &HandshakeFailure{
					Kind:   HandshakePluginUnavailable,
					Stage:  HandshakeStageCapability,
					Reason: "PLUGIN_PACKAGE_MISMATCH",
					Detail: requested.Protocol,
				}
			}
			if capabilities.DisabledPlugins[requested.Protocol] && !capabilities.DisabledAllPlugins {
				repairs = append(repairs, control.Repair{Kind: control.RepairEnabledPlugin, Protocol: requested.Protocol})
				gaps = append(gaps, "PLUGIN_DISABLED")
			}
		}
	case plan.PluginModeDisabled:
		if len(capabilities.Plugins) != 0 {
			gaps = append(gaps, "GLOBAL_PLUGIN_DISCOVERED")
			return repairs, gaps, &HandshakeFailure{
				Kind:   HandshakePluginUnavailable,
				Stage:  HandshakeStageCapability,
				Reason: "GLOBAL_PLUGIN_DISCOVERED",
			}
		}
	}
	return repairs, gaps, nil
}

// awaitManagedLists 只读校验 managed list 的优先级能力。
//
// 它不写任何 list：检查点 1 的握手每次都用 EnsureManagedList 把 Session list 写回只含 HTTPS 基线的
// 正文，导致 `session start` 清掉已物化的 Session 规则。基线与 Rules 的物化现在由
// internal/config/materialize 负责（new 时 bootstrap，start 时按 desired/materialized 收敛）。
//
// backRulesFirst 打开时 Whistle 反转 list 优先级，w2x 无法表达“Record 局部高于 Session 基线”；
// ADR 0017 R21 要求把它当作 capability drift 直接失败，而不是适配反转后的顺序。
func (a *Adapter) awaitManagedLists(ctx context.Context, client *control.Client) (control.ManagedLists, *HandshakeFailure) {
	backoff := initialBackoff
	for {
		if failure := contextFailure(ctx, HandshakeStageManagedLists); failure != nil {
			return control.ManagedLists{}, failure
		}
		lists, failure := client.ReadManagedLists(ctx)
		if failure == nil {
			if lists.BackRulesFirst {
				return control.ManagedLists{}, &HandshakeFailure{
					Kind:   HandshakeCapabilityUnavailable,
					Stage:  HandshakeStageManagedLists,
					Reason: "BACK_RULES_FIRST_ENABLED",
				}
			}
			return lists, nil
		}
		result, retry := a.handlePollFailure(ctx, failure, HandshakeStageManagedLists, "MANAGED_LISTS_UNVERIFIED")
		if result != nil {
			return control.ManagedLists{}, result.Failure
		}
		if !retry {
			return control.ManagedLists{}, mapControlFailure(failure, HandshakeStageManagedLists)
		}
		backoff = a.nextBackoff(ctx, backoff)
	}
}

// handlePollFailure 决定一次 control 失败是重试、碰撞还是具体失败。
//
// 返回非 nil result 表示应立即结束握手；否则 retry 表示继续轮询。milestone 之前 HTTP 4xx、
// malformed 与无法解析的响应都按 port-occupied 处理；5xx/网络失败按 transient 重试。
func (a *Adapter) handlePollFailure(
	ctx context.Context,
	failure *control.Failure,
	stage HandshakeStage,
	collisionReason string,
) (*HandshakeResult, bool) {
	if ctx.Err() != nil {
		result := HandshakeResult{Stage: stage, Failure: contextFailure(ctx, stage)}
		if stage != HandshakeStageSpawn {
			result.PortOwned = true
		}
		return &result, false
	}
	switch failure.Kind {
	case control.FailureUnreachable, control.FailureTimeout:
		return nil, true
	case control.FailureHTTP:
		if failure.StatusCode >= 500 {
			return nil, true
		}
		if stage == HandshakeStageSpawn {
			return &HandshakeResult{
				Stage:   stage,
				Failure: &HandshakeFailure{Kind: HandshakePortOccupied, Stage: stage, Reason: collisionReason},
			}, false
		}
		return &HandshakeResult{
			Stage:   stage,
			Failure: mapControlFailure(failure, stage),
		}, false
	case control.FailureIncompatible:
		if stage == HandshakeStageSpawn {
			return &HandshakeResult{
				Stage:   stage,
				Failure: &HandshakeFailure{Kind: HandshakePortOccupied, Stage: stage, Reason: collisionReason},
			}, false
		}
		return &HandshakeResult{
			Stage:   stage,
			Failure: mapControlFailure(failure, stage),
		}, false
	default:
		return &HandshakeResult{Stage: stage, Failure: mapControlFailure(failure, stage)}, false
	}
}

// mapControlFailure 把 control 失败映射成握手 failure。
func mapControlFailure(failure *control.Failure, stage HandshakeStage) *HandshakeFailure {
	if failure == nil {
		return nil
	}
	if failure.Kind == control.FailureCancelled {
		return &HandshakeFailure{Kind: HandshakeCancelled, Stage: stage, Reason: "CLI_COMMAND_CANCELLED"}
	}
	return &HandshakeFailure{Kind: HandshakeAPIIncompatible, Stage: stage, Reason: failure.Reason}
}

// contextFailure 把已结束的 context 映射成 timeout/cancelled。
func contextFailure(ctx context.Context, stage HandshakeStage) *HandshakeFailure {
	if ctx.Err() == nil {
		return nil
	}
	if ctx.Err() == context.Canceled {
		return &HandshakeFailure{Kind: HandshakeCancelled, Stage: stage, Reason: "CLI_COMMAND_CANCELLED"}
	}
	return &HandshakeFailure{Kind: HandshakeTimeout, Stage: stage, Reason: "WHISTLE_START_TIMEOUT"}
}

// nextBackoff 指数退避到 maxBackoff；ctx 结束返回 false 并由下一轮循环收尾。
func (a *Adapter) nextBackoff(ctx context.Context, current time.Duration) time.Duration {
	next := current * 2
	if next > maxBackoff {
		next = maxBackoff
	}
	// sleep 返回 false 表示 context 已结束；下一轮会立即返回 typed timeout/cancelled。
	_ = a.sleep(ctx, current)
	return next
}
