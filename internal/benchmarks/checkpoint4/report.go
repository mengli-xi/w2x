package checkpoint4

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// ReportSchemaVersion 是报告 JSON 的 schema 版本。
//
// 报告是给人复核的原始聚合数据，不是产品输出契约；但 schema 一旦发布就只增不改语义，避免同一
// 文件名下的历史结果无法比较。
const ReportSchemaVersion = 1

// ReportKind 是报告文件的固定种类标识。
const ReportKind = "checkpoint4-traffic-wait-benchmark"

// 报告状态。
const (
	// StatusTemplate 表示只输出了场景骨架，没有任何测量值。
	StatusTemplate = "template"
	// StatusSmoke 表示缩短时长的冒烟运行，不能用于性能结论。
	StatusSmoke = "smoke"
	// StatusFull 表示按默认时长跑完的正式运行。
	StatusFull = "full"
)

// Report 是一次 harness 运行的完整聚合结果。
//
// 它只保存场景配置、计数与聚合指标，不保存流量正文、headers、token 或完整状态文件内容；场景里
// 的标记串是 harness 自己生成的随机前缀，不是用户数据。
type Report struct {
	// SchemaVersion 固定为 ReportSchemaVersion。
	SchemaVersion int `json:"schemaVersion"`
	// Kind 固定为 ReportKind，便于区分同目录下的其它实验。
	Kind string `json:"kind"`
	// Status 是 template/smoke/full。
	Status string `json:"status"`
	// StartedAt 与 FinishedAt 是本次 harness 的起止时刻（canonical UTC 毫秒）。
	StartedAt  string `json:"startedAt"`
	FinishedAt string `json:"finishedAt"`
	// Environment 是运行环境与口径说明。
	Environment Environment `json:"environment"`
	// Parameters 是本次实际生效的参数（含环境变量覆盖后的值）。
	Parameters Parameters `json:"parameters"`
	// Scenarios 是各场景的测量结果；template 模式下指标为 null。
	Scenarios []ScenarioReport `json:"scenarios"`
	// Invariants 是硬门槛的判定与证据。
	Invariants []Invariant `json:"invariants"`
	// Findings 是性能缺陷或与契约不符的事实，只记录不自动优化。
	Findings []Finding `json:"findings"`
	// Limitations 是本次运行的边界说明。
	Limitations []string `json:"limitations"`
	// Error 是 harness 自身失败的原因；非空时退出码非零。
	Error string `json:"error,omitempty"`
}

// Environment 是运行环境与指标口径。
type Environment struct {
	// Platform 是 runtime.GOOS/runtime.GOARCH。
	Platform string `json:"platform"`
	// GoVersion 是构建 harness 的 Go 版本。
	GoVersion string `json:"goVersion"`
	// NodeVersion 是 `node --version` 的输出（取不到为空串）。
	NodeVersion string `json:"nodeVersion"`
	// WhistleVersion 是 Session 冻结的 Whistle 版本。
	WhistleVersion string `json:"whistleVersion"`
	// W2XVersion 是 `w2x --version` 的首行（取不到为空串）。
	W2XVersion string `json:"w2xVersion"`
	// Binary 是本次使用的 w2x 二进制路径。
	Binary string `json:"binary"`
	// WhistlePackage 是本次复制并插桩的 Whistle 包目录（真实路径）。
	WhistlePackage string `json:"whistlePackage"`
	// WhistleInstrumentation 说明 get-data 计数的来源与补丁内容。
	WhistleInstrumentation string `json:"whistleInstrumentation"`
	// LoadAverage 是机器负载；报告用它说明测量时的宿主状态。
	LoadAverage LoadAverage `json:"loadAverage"`
	// Notes 是 CPU/RSS 口径的补充说明。
	Notes []string `json:"notes"`
}

// LoadAverage 是 1/5/15 分钟负载的起止值与采样最大值。
type LoadAverage struct {
	// Start 是测量开始时的负载；取不到为 null。
	Start *[3]float64 `json:"start"`
	// End 是测量结束时的负载；取不到为 null。
	End *[3]float64 `json:"end"`
	// Samples 是按时间升序的采样值（最多保留 128 条）。
	Samples []LoadSample `json:"samples"`
}

// LoadSample 是一次负载采样。
type LoadSample struct {
	// At 是采样时刻。
	At string `json:"at"`
	// Load 是 1/5/15 分钟负载。
	Load [3]float64 `json:"load"`
}

// Parameters 是实际生效的运行参数。
type Parameters struct {
	// DurationSeconds 是每个场景的测量时长。
	DurationSeconds float64 `json:"durationSeconds"`
	// NoiseRatePerSecond 是噪声请求速率；0 表示没有噪声。
	NoiseRatePerSecond float64 `json:"noiseRatePerSecond"`
	// SampleIntervalMs 是进程表采样间隔。
	SampleIntervalMs int64 `json:"sampleIntervalMs"`
	// StatsIntervalMs 是 `session stats` 采样间隔。
	StatsIntervalMs int64 `json:"statsIntervalMs"`
	// ScenarioFilter 是本次选择的场景 ID；空表示全部。
	ScenarioFilter []string `json:"scenarioFilter"`
	// Smoke 表示是否冒烟模式。
	Smoke bool `json:"smoke"`
	// KeepRoot 表示是否保留临时目录（失败时总是保留以便排查）。
	KeepRoot bool `json:"keepRoot"`
	// Root 是本次临时目录（仅在保留时记录；正常情况下运行结束即删除）。
	Root string `json:"root,omitempty"`
}

// ScenarioReport 是一个场景的测量结果。
type ScenarioReport struct {
	// ID 是稳定场景标识。
	ID string `json:"id"`
	// Title 是简短标题。
	Title string `json:"title"`
	// Description 是场景配置说明。
	Description string `json:"description"`
	// Expected 是本场景要观察的行为（例如 R31 重新锚定）。
	Expected string `json:"expected"`
	// Status 是 ok/failed/skipped。
	Status string `json:"status"`
	// Measured 表示本场景真的进入了测量窗口；template 或启动前失败为 false，指标的 null 与
	// “测到 0”必须能区分。
	Measured bool `json:"measured"`
	// Reason 是 failed/skipped 的原因。
	Reason string `json:"reason,omitempty"`
	// StartedAt 与 FinishedAt 是场景起止时刻。
	StartedAt  string `json:"startedAt"`
	FinishedAt string `json:"finishedAt"`
	// DurationMs 是实际测量窗口长度。
	DurationMs int64 `json:"durationMs"`
	// RequestCacheSize 是 Session 的 reqCacheSize。
	RequestCacheSize int `json:"requestCacheSize"`
	// Noise 是噪声负载事实。
	Noise NoiseReport `json:"noise"`
	// Whistle 是 Whistle 主进程的资源采样。
	Whistle ProcessCost `json:"whistle"`
	// SessionStats 是 `session stats` 样本的聚合。
	SessionStats StatsAggregate `json:"sessionStats"`
	// Waits 是各观察进程的事实。
	Waits []WaitReport `json:"waits"`
	// GetData 是 Whistle 侧与观察侧的 get-data 计数。
	GetData GetDataReport `json:"getData"`
	// Coverage 是观察边界与 R31 行为。
	Coverage CoverageReport `json:"coverage"`
	// LoadAverage 是场景窗口的负载采样。
	LoadAverage LoadAverage `json:"loadAverage"`
	// Errors 是场景内的功能错误（准备失败、目标未收齐、清理失败等）。
	Errors []string `json:"errors"`
	// Cleanup 是 `session kill` 与残留检查。
	Cleanup CleanupReport `json:"cleanup"`
	// Findings 是本场景发现的事实。
	Findings []Finding `json:"findings"`
}

// NoiseReport 是噪声负载的事实。
type NoiseReport struct {
	// RatePerSecond 是配置的目标速率。
	RatePerSecond float64 `json:"ratePerSecond"`
	// Requests 是实际发出的请求数。
	Requests int64 `json:"requests"`
	// Errors 是客户端错误数（连接失败、超时、非 2xx）。
	Errors int64 `json:"errors"`
	// BodyBytes 是每个请求的正文大小（GET 为 0）。
	BodyBytes int `json:"bodyBytes"`
	// BackendRequests 是 fixture 后端实际收到的请求数。
	BackendRequests int64 `json:"backendRequests"`
	// BackendSawNeedle 是后端收到的、正文包含 body filter 标记的请求数。
	BackendSawNeedle int64 `json:"backendSawNeedle"`
}

// StatsAggregate 是 `session stats` 多次采样的聚合。
//
// 它只汇总样本里出现过的值；null 表示一次都没取到，不是 0。失败与“被场景结束取消”分开计数：
// 检查点 4 报告里每个场景都出现过 1 次采样失败，复核时无法区分是命令缺陷还是 harness 自己在窗口
// 结束时取消了在途采样；Canceled 让这个事实可读，FailureReasons 让真正的失败能直接定位。
type StatsAggregate struct {
	// Samples 是成功解码的采样次数。
	Samples int `json:"samples"`
	// Failures 是调用失败且不是场景结束取消的次数。
	Failures int `json:"failures"`
	// Canceled 是因场景/采样循环结束而在途取消的次数；既不算成功也不算失败。
	Canceled int `json:"canceled"`
	// FailureReasons 是失败原因的去重样本（最多 3 条），不含被取消的那一类。
	FailureReasons []string `json:"failureReasons"`
	// MaxProcessCount 是 Whistle 进程树的最大值。
	MaxProcessCount *int `json:"maxProcessCount"`
	// MaxCPUCumulativeMs 是主进程累计 CPU 的最大值。
	MaxCPUCumulativeMs *int64 `json:"maxCpuCumulativeMs"`
	// MaxCPUPercentOneCore 是 stats 窗口内单核 CPU 百分比的最大值。
	MaxCPUPercentOneCore *float64 `json:"maxCpuPercentOneCore"`
	// MaxRSSBytes 是主进程 RSS 的最大值。
	MaxRSSBytes *int64 `json:"maxRssBytes"`
	// LastSampledAt 是最后一次成功采样的时间。
	LastSampledAt string `json:"lastSampledAt,omitempty"`
	// ObserverTotals 是最后一次采样里 alive 观察者的汇总。
	ObserverTotals *ObserverTotals `json:"observerTotals"`
}

// ObserverTotals 是 stats 的 observers totals 子集。
type ObserverTotals struct {
	// AliveObservers 是 alive 观察者数。
	AliveObservers int `json:"aliveObservers"`
	// Polls 是观察者累计轮询数。
	Polls int64 `json:"polls"`
	// BytesRead 是观察者累计读取字节数。
	BytesRead int64 `json:"bytesRead"`
	// DecodeMs 是累计解码耗时。
	DecodeMs int64 `json:"decodeMs"`
	// EvalMs 是累计求值耗时。
	EvalMs int64 `json:"evalMs"`
	// Candidates 是当前候选数。
	Candidates int `json:"candidates"`
	// Targets 是当前未交付目标数。
	Targets int `json:"targets"`
	// Delivered 是已交付数。
	Delivered int `json:"delivered"`
}

// WaitReport 是一个 `traffic wait` 进程的事实。
type WaitReport struct {
	// Label 是场景内的稳定标签。
	Label string `json:"label"`
	// Filter 是传给 wait 的过滤表达式（harness 自己生成，不含用户数据）。
	Filter string `json:"filter"`
	// PID 是进程 ID。
	PID int `json:"pid"`
	// ObservationID 来自 ready 帧。
	ObservationID string `json:"observationId"`
	// StartedAt 是进程启动时刻。
	StartedAt string `json:"startedAt"`
	// ReadyAt 是 ready 帧时间；没有 ready 为空串。
	ReadyAt string `json:"readyAt,omitempty"`
	// ExitedAt 是进程退出时刻。
	ExitedAt string `json:"exitedAt,omitempty"`
	// ExitCode 是进程退出码；没退出为 null。
	ExitCode *int `json:"exitCode"`
	// Reaped 表示 Wait 已回收子进程。
	Reaped bool `json:"reaped"`
	// TerminatedByHarness 表示超时后由 harness 发送 SIGTERM。
	TerminatedByHarness bool `json:"terminatedByHarness"`
	// Ready 表示收到 ready 帧。
	Ready bool `json:"ready"`
	// Items 是 traffic item 数。
	Items int `json:"items"`
	// ExpectedItems 是 --count。
	ExpectedItems int `json:"expectedItems"`
	// Latency 是目标请求到 item 的延迟。
	Latency LatencyReport `json:"latency"`
	// Summary 是 summary item 的关键字段。
	Summary *SummaryReport `json:"summary"`
	// Error 是 failed end 的错误码。
	Error *ErrorReport `json:"error"`
	// Process 是该 wait 进程自身的资源采样。
	Process ProcessCost `json:"process"`
	// Counters 是观察者状态文件/stats 报告的计数。
	Counters *ObserverCounters `json:"counters"`
	// StateFileDeleted 表示观察结束后状态文件被删除。
	StateFileDeleted bool `json:"stateFileDeleted"`
	// Notes 是额外事实。
	Notes []string `json:"notes"`
}

// ObserverCounters 是单个观察者的计数快照。
type ObserverCounters struct {
	// Polls 是 get-data 请求次数。
	Polls int64 `json:"polls"`
	// BytesRead 是读取的 JSON 实体字节数。
	BytesRead int64 `json:"bytesRead"`
	// DecodeMs 是累计解码耗时。
	DecodeMs int64 `json:"decodeMs"`
	// EvalMs 是累计求值耗时。
	EvalMs int64 `json:"evalMs"`
	// Candidates 是当前候选数。
	Candidates int `json:"candidates"`
	// Targets 是当前未交付目标数。
	Targets int `json:"targets"`
	// Delivered 是已交付数。
	Delivered int `json:"delivered"`
}

// SummaryReport 是 wait summary 的关键事实。
type SummaryReport struct {
	// Matched 是 summary.matched。
	Matched bool `json:"matched"`
	// Reason 是 summary.reason。
	Reason string `json:"reason"`
	// RequestedCount 是 --count。
	RequestedCount int `json:"requestedCount"`
	// MatchedCount 是已交付数。
	MatchedCount int `json:"matchedCount"`
	// WaitedMs 是观察时长。
	WaitedMs int64 `json:"waitedMs"`
	// PendingCandidateCount 是 timeout 时仍可能匹配的候选数。
	PendingCandidateCount int `json:"pendingCandidateCount"`
	// PushedDown 表示本次观察向下推过 URL 条件。
	PushedDown bool `json:"pushedDown"`
}

// ErrorReport 是失败 end 的错误码与阶段。
type ErrorReport struct {
	// Code 是机器可读错误码。
	Code string `json:"code"`
	// Message 是人类可读消息（来自 end 帧）。
	Message string `json:"message,omitempty"`
}

// GetDataReport 是 get-data 请求计数。
type GetDataReport struct {
	// WhistleSideDelta 是测量窗口内 Whistle 侧 get-data 请求数（插桩计数差值）。
	WhistleSideDelta int64 `json:"whistleSideDelta"`
	// CounterAvailable 表示插桩计数文件是否可读。
	CounterAvailable bool `json:"counterAvailable"`
	// CounterPIDs 是写出计数的 Whistle 进程 PID。
	CounterPIDs []int `json:"counterPids"`
	// ObserverPolls 是观察者自报的 get-data 请求数之和。
	ObserverPolls int64 `json:"observerPolls"`
	// Unattributed 是 Whistle 侧计数减去观察者自报数；非零说明还有别的 get-data 调用方，
	// 或计数快照跨了刷新边界。计数不可用时为 null。
	Unattributed *int64 `json:"unattributed"`
	// Note 说明计数来源与误差。
	Note string `json:"note"`
}

// CoverageReport 是观察边界与 R31 行为。
type CoverageReport struct {
	// BoundaryKind 是 ready 帧的 boundaryKind。
	BoundaryKind string `json:"boundaryKind,omitempty"`
	// ReasonCodes 是 summary/failed end 的 coverage.reasonCodes。
	ReasonCodes []string `json:"reasonCodes"`
	// R31 是 none/reanchored/boundary-lost/unknown。
	R31 string `json:"r31"`
	// Note 是判断依据。
	Note string `json:"note,omitempty"`
}

// CleanupReport 是场景收尾事实。
type CleanupReport struct {
	// SessionKillOK 表示 `session kill` 退出码为 0 且回执没有 pending。
	SessionKillOK bool `json:"sessionKillOk"`
	// ReceiptResources 是 kill 回执的 resources 投影。
	ReceiptResources map[string]string `json:"receiptResources"`
	// IdentityChecks 是 kill 前后 Whistle 进程身份对比。
	IdentityChecks []IdentityCheck `json:"identityChecks"`
	// IdentityVerified 表示 kill 前为全部 owned PID 采集到了 birth token。
	//
	// false 时“没有残留”无法用身份证明，不变量必须失败而不是跳过。
	IdentityVerified bool `json:"identityVerified"`
	// ResidualArtifacts 是 kill 后仍存在的本次临时路径（非空即失败）。
	ResidualArtifacts []string `json:"residualArtifacts"`
	// Notes 是清理说明。
	Notes []string `json:"notes"`
}

// IdentityCheck 是一个进程的 birth identity 对比。
type IdentityCheck struct {
	// PID 是 kill 前记录的进程 ID。
	PID int `json:"pid"`
	// Before 是 kill 前的 birth token。
	Before string `json:"before"`
	// AfterStatus 是 kill 后的观察状态（live/missing/unknown）。
	AfterStatus string `json:"afterStatus"`
	// After 是 kill 后的 birth token（live 时有值）。
	After string `json:"after"`
	// Residual 表示同一个 token 仍然存活。
	Residual bool `json:"residual"`
}

// Invariant 是一条硬门槛的判定。
type Invariant struct {
	// ID 是稳定标识。
	ID string `json:"id"`
	// Description 是人类可读描述。
	Description string `json:"description"`
	// Status 是 pass/fail/not-run。
	Status string `json:"status"`
	// Evidence 是判定依据。
	Evidence string `json:"evidence"`
}

// Finding 是一条只记录、不自动修复的发现。
type Finding struct {
	// Title 是简短标题。
	Title string `json:"title"`
	// Detail 是事实与影响。
	Detail string `json:"detail"`
	// Evidence 是可复核的依据（场景 ID、指标字段或契约章节）。
	Evidence string `json:"evidence"`
}

// 不变量状态与 ID 的封闭集合。
const (
	// InvariantStatusPass 表示本条不变量通过。
	InvariantStatusPass = "pass"
	// InvariantStatusFail 表示本条不变量失败；harness 退出码非零。
	InvariantStatusFail = "fail"
	// InvariantStatusNotRun 表示本条不变量没有在本轮运行中判定。
	InvariantStatusNotRun = "not-run"

	// InvariantNoGetDataWithoutWaits 是场景 1 的 get-data 计数为 0。
	InvariantNoGetDataWithoutWaits = "no-get-data-without-waits"
	// InvariantWaitExitsAndStateFileRemoved 是 wait 退出且观察者文件删除。
	InvariantWaitExitsAndStateFileRemoved = "wait-exits-and-state-file-removed"
	// InvariantNoResidualProcessOrTempFile 是 kill 后无残留进程/临时文件。
	InvariantNoResidualProcessOrTempFile = "no-residual-process-or-temp-file"
	// InvariantObserverResourcesReturnToBaseline 是进程内 goroutine/FD 回基线。
	InvariantObserverResourcesReturnToBaseline = "observer-resources-return-to-baseline"
)

// FormatTime 把时刻格式化成 w2x 使用的 canonical UTC 毫秒形状。
//
// 报告与命令行输出使用同一形状，复核者可以直接比较字段；零值时刻返回空串，避免写出
// 0001-01-01 这种看似数据的时间。
func FormatTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format("2006-01-02T15:04:05.000Z")
}

// WriteReport 原子地把报告写到 path。
//
// 与产品状态写入同样的约束：先写同目录临时文件、fsync、rename，再 fsync 目录；失败时磁盘上保留
// 上一份完整报告，不会出现半个 JSON。
func WriteReport(path string, report Report) error {
	if path == "" {
		return errors.New("checkpoint4: report path is required")
	}
	data, err := MarshalReport(report)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data)
}

// writeFileAtomic 用同目录临时文件 + fsync + rename 写入任意报告文件。
//
// 它只做“整份替换”，不做局部更新；失败时旧文件保持完整。权限固定 0644：报告不含用户数据，
// 需要能被复核者直接打开。
func writeFileAtomic(path string, data []byte) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(directory, ".checkpoint4-*")
	if err != nil {
		return err
	}
	temporaryName := temporary.Name()
	defer func() { _ = os.Remove(temporaryName) }()
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Chmod(temporaryName, 0o644); err != nil {
		return err
	}
	if err := os.Rename(temporaryName, path); err != nil {
		return err
	}
	if handle, err := os.Open(directory); err == nil {
		_ = handle.Sync()
		_ = handle.Close()
	}
	return nil
}

// MarshalReport 规范化并序列化报告（缩进两格、末尾换行）。
//
// 所有写报告的路径都走这里，测试也用它断言形状；直接 json.Marshal 会保留 nil 切片的 null，
// 与文件里的形状不一致。
func MarshalReport(report Report) ([]byte, error) {
	normalizeReport(&report)
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// normalizeReport 把 nil 切片/映射补齐成空集合，保证 JSON 形状稳定。
//
// 消费方不应该为“没有 wait”和“waits 字段是 null”写两条分支；template 与真实运行必须给出同一种
// 空集合形状。这里只补空值，不伪造任何测量。
func normalizeReport(report *Report) {
	if report.Scenarios == nil {
		report.Scenarios = []ScenarioReport{}
	}
	if report.Invariants == nil {
		report.Invariants = []Invariant{}
	}
	if report.Findings == nil {
		report.Findings = []Finding{}
	}
	if report.Limitations == nil {
		report.Limitations = []string{}
	}
	if report.Environment.Notes == nil {
		report.Environment.Notes = []string{}
	}
	if report.Environment.LoadAverage.Samples == nil {
		report.Environment.LoadAverage.Samples = []LoadSample{}
	}
	if report.Parameters.ScenarioFilter == nil {
		report.Parameters.ScenarioFilter = []string{}
	}
	for index := range report.Scenarios {
		scenario := &report.Scenarios[index]
		if scenario.Waits == nil {
			scenario.Waits = []WaitReport{}
		}
		if scenario.Errors == nil {
			scenario.Errors = []string{}
		}
		if scenario.Findings == nil {
			scenario.Findings = []Finding{}
		}
		if scenario.Coverage.ReasonCodes == nil {
			scenario.Coverage.ReasonCodes = []string{}
		}
		if scenario.GetData.CounterPIDs == nil {
			scenario.GetData.CounterPIDs = []int{}
		}
		if scenario.Cleanup.IdentityChecks == nil {
			scenario.Cleanup.IdentityChecks = []IdentityCheck{}
		}
		if scenario.Cleanup.ResidualArtifacts == nil {
			scenario.Cleanup.ResidualArtifacts = []string{}
		}
		if scenario.Cleanup.ReceiptResources == nil {
			scenario.Cleanup.ReceiptResources = map[string]string{}
		}
		if scenario.Cleanup.Notes == nil {
			scenario.Cleanup.Notes = []string{}
		}
		if scenario.SessionStats.FailureReasons == nil {
			scenario.SessionStats.FailureReasons = []string{}
		}
		if scenario.LoadAverage.Samples == nil {
			scenario.LoadAverage.Samples = []LoadSample{}
		}
		for waitIndex := range scenario.Waits {
			wait := &scenario.Waits[waitIndex]
			if wait.Notes == nil {
				wait.Notes = []string{}
			}
		}
	}
}
