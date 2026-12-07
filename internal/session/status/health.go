package status

// 本文件补齐 `session status`/`session list` 需要的 running 健康变体。
//
// 为什么不用一个“大 health 对象 + 可选字段”：Agent 必须能从形状上区分“没探测”和“探测失败”。
// 每种结果都是独立类型，字段只在它成立时出现；`session new/start/stop` 继续只发布 healthy
// （RunningHealth），因此它们的既有输出形状不变。

// Drift 是一条 typed runtime 漂移。
//
// 每个字段都是稳定、可安全公开的机器可读值：不含 nonce、内部路径、完整 metadata 或 plugin 安装路径。
type Drift struct {
	// Code 是固定的细粒度 drift code。
	Code string `json:"code"`
	// Reason 是该 code 允许的稳定子原因，例如 missing/unsafe/pid。
	Reason string `json:"reason,omitempty"`
	// Plugin 是 allowlist 相关漂移涉及的安全 plugin protocol 名。
	Plugin string `json:"plugin,omitempty"`
	// ReasonCode 用于 CONTROL_API_INCOMPATIBLE 这类只公开稳定原因码的情况。
	ReasonCode string `json:"reasonCode,omitempty"`
}

// 首版固定的 drift code；顺序即公开输出顺序。
const (
	// DriftBindHostChanged 表示 listener bind host 不再是 0.0.0.0。
	DriftBindHostChanged = "BIND_HOST_CHANGED"
	// DriftWhistleVersionChanged 表示运行版本与冻结版本不一致。
	DriftWhistleVersionChanged = "WHISTLE_VERSION_CHANGED"
	// DriftStartingMetadataMismatch 表示 canonical Starting metadata 与 durable 身份不符。
	DriftStartingMetadataMismatch = "STARTING_METADATA_MISMATCH"
	// DriftHTTPSCaptureDisabled 表示 HTTPS 抓包被关闭。
	DriftHTTPSCaptureDisabled = "HTTPS_CAPTURE_DISABLED"
	// DriftMultipleChoiceDisabled 表示多选规则被关闭。
	DriftMultipleChoiceDisabled = "MULTIPLE_CHOICE_DISABLED"
	// DriftRulesDisabled 表示规则总开关被关闭。
	DriftRulesDisabled = "RULES_DISABLED"
	// DriftMultiEnvEnabled 表示 multiEnv 被启用。
	DriftMultiEnvEnabled = "MULTI_ENV_ENABLED"
	// DriftPluginPolicyMismatch 表示 plugin 策略与冻结启动意图不符。
	DriftPluginPolicyMismatch = "PLUGIN_POLICY_MISMATCH"
	// DriftLanURLsChanged 表示按当前网络接口重算的 LAN 地址与 durable 快照不同。
	DriftLanURLsChanged = "LAN_URLS_CHANGED"
	// DriftControlAPIIncompatible 表示 control API 返回了非 2xx 或不可解析的响应。
	DriftControlAPIIncompatible = "CONTROL_API_INCOMPATIBLE"
)

// driftOrder 是 drift 的固定输出顺序。
var driftOrder = []string{
	DriftBindHostChanged,
	DriftWhistleVersionChanged,
	DriftStartingMetadataMismatch,
	DriftHTTPSCaptureDisabled,
	DriftMultipleChoiceDisabled,
	DriftRulesDisabled,
	DriftMultiEnvEnabled,
	DriftPluginPolicyMismatch,
	DriftLanURLsChanged,
	DriftControlAPIIncompatible,
}

// DriftedHealth 是“探测成功但发现漂移”的 running 健康投影。
type DriftedHealth struct {
	// Status 固定为 drifted。
	Status string `json:"status"`
	// ProbeScope 是本次探测范围：summary（list）或 full（status）。
	ProbeScope string `json:"probeScope"`
	// ObservedAt 是本次观察时间。
	ObservedAt string `json:"observedAt"`
	// Version 是观察到的 Whistle 版本。
	Version string `json:"version"`
	// BindHost 是观察到的监听地址。
	BindHost string `json:"bindHost"`
	// Port 是观察到的监听端口。
	Port int `json:"port"`
	// LanURLs 是本次观察到的局域网地址（LAN 漂移时仍是实际观察值）。
	LanURLs []string `json:"lanUrls"`
	// Drifts 是按固定顺序去重后的漂移列表。
	Drifts []Drift `json:"drifts"`
}

// UnreachableHealth 表示 control API 不可达。
type UnreachableHealth struct {
	// Status 固定为 unreachable。
	Status string `json:"status"`
	// ProbeScope 是本次探测范围。
	ProbeScope string `json:"probeScope"`
	// ObservedAt 是本次观察时间。
	ObservedAt string `json:"observedAt"`
}

// TimeoutHealth 表示探测在预算内没有完成。
type TimeoutHealth struct {
	// Status 固定为 timeout。
	Status string `json:"status"`
	// ProbeScope 是本次探测范围。
	ProbeScope string `json:"probeScope"`
	// ObservedAt 是本次观察时间。
	ObservedAt string `json:"observedAt"`
}

// IdentityMismatchHealth 表示端口上的实例不是 durable state 记录的那个 incarnation。
//
// Reason 是固定的 api-pid | port | storage | nonce-missing | nonce-mismatch；不公开 nonce 的
// expected/actual 值。
type IdentityMismatchHealth struct {
	// Status 固定为 identity-mismatch。
	Status string `json:"status"`
	// ProbeScope 是本次探测范围。
	ProbeScope string `json:"probeScope"`
	// ObservedAt 是本次观察时间。
	ObservedAt string `json:"observedAt"`
	// Reason 是固定原因码。
	Reason string `json:"reason"`
}

// HealthStatus 返回健康投影的 status 值，供注解分类使用。
func HealthStatus(health any) string {
	switch typed := health.(type) {
	case RunningHealth:
		return typed.Status
	case DriftedHealth:
		return typed.Status
	case UnreachableHealth:
		return typed.Status
	case TimeoutHealth:
		return typed.Status
	case IdentityMismatchHealth:
		return typed.Status
	default:
		return "not-probed"
	}
}

// DriftsOf 返回漂移列表（仅 drifted 健康有）。
func DriftsOf(health any) []Drift {
	if typed, ok := health.(DriftedHealth); ok {
		return typed.Drifts
	}
	return nil
}

// HealthyRunningProbe 构造指定 probe scope 的 healthy 健康投影。
func HealthyRunningProbe(probeScope, observedAt, version, bindHost string, port int, lanURLs []string) RunningHealth {
	return RunningHealth{
		Status:     "healthy",
		ProbeScope: probeScope,
		ObservedAt: observedAt,
		Version:    version,
		BindHost:   bindHost,
		Port:       port,
		LanURLs:    NonNilStrings(lanURLs),
	}
}

// NormalizeDrifts 按固定顺序排序并去重。
//
// 顺序固定让同一个故障在不同调用中输出同样的列表；去重避免同一 code 因为多个 source 重复出现。
func NormalizeDrifts(drifts []Drift) []Drift {
	if len(drifts) == 0 {
		return nil
	}
	rank := make(map[string]int, len(driftOrder))
	for index, code := range driftOrder {
		rank[code] = index
	}
	seen := make(map[string]struct{}, len(drifts))
	out := make([]Drift, 0, len(drifts))
	for _, drift := range drifts {
		key := drift.Code + "|" + drift.Reason + "|" + drift.Plugin + "|" + drift.ReasonCode
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, drift)
	}
	// 未知 code 排在已知 code 之后，仍按出现顺序保持稳定。
	sortDrifts(out, rank)
	return out
}

// sortDrifts 按固定 code 顺序做稳定排序。
func sortDrifts(drifts []Drift, rank map[string]int) {
	for i := 1; i < len(drifts); i++ {
		for j := i; j > 0 && driftRank(drifts[j-1].Code, rank) > driftRank(drifts[j].Code, rank); j-- {
			drifts[j-1], drifts[j] = drifts[j], drifts[j-1]
		}
	}
}

// driftRank 返回 code 的排序权重。
func driftRank(code string, rank map[string]int) int {
	if value, ok := rank[code]; ok {
		return value
	}
	return len(rank)
}

// LanURLsEqualSet 比较两组 LAN URL 是否等价（忽略顺序与重复）。
//
// durable 快照与本次重算来自不同的采集时刻，顺序差异不构成漂移。
func LanURLsEqualSet(left, right []string) bool {
	leftSet := make(map[string]struct{}, len(left))
	for _, value := range left {
		leftSet[value] = struct{}{}
	}
	rightSet := make(map[string]struct{}, len(right))
	for _, value := range right {
		rightSet[value] = struct{}{}
	}
	if len(leftSet) != len(rightSet) {
		return false
	}
	for value := range leftSet {
		if _, ok := rightSet[value]; !ok {
			return false
		}
	}
	return true
}
