package checkpoint4

import (
	"fmt"
	"time"
)

// 场景 ID（稳定标识，报告与命令行筛选都用它）。
const (
	// ScenarioIdleBaseline 是空闲基线：Session 运行、没有 wait、没有噪声。
	ScenarioIdleBaseline = "idle-baseline"
	// ScenarioURLPushdown 是单个 wait，过滤式带 URL（能下推），背景有噪声。
	ScenarioURLPushdown = "url-pushdown"
	// ScenarioNoPushdown 是单个 wait，过滤式不能下推（method），背景有噪声。
	ScenarioNoPushdown = "no-pushdown"
	// ScenarioParallel3 是 3 个 wait 并行，过滤式不同。
	ScenarioParallel3 = "parallel-3"
	// ScenarioBodyFilter 是 body filter，噪声带几十 KB 的 JSON 正文。
	ScenarioBodyFilter = "body-filter"
	// ScenarioCacheEviction 是 reqCacheSize=600，持续灌流量触发清理，wait 期间锚点被淘汰。
	ScenarioCacheEviction = "cache-eviction"
)

// NoiseSpec 是背景噪声流量配置。
type NoiseSpec struct {
	// Method 是请求方法。
	Method string
	// RatePerSecond 是目标速率。
	RatePerSecond float64
	// BodyBytes 是请求正文字节数（0 表示没有正文）。
	BodyBytes int
	// Status 是后端返回的状态码。
	Status int
	// PathPrefix 是噪声 URL 的路径前缀。
	PathPrefix string
}

// TargetSpec 是一个目标请求。
//
// URL 由 harness 在 `Path` 后追加随机 token，用来把 wait 输出与发送时刻一一对应；正文由 harness
// 生成（包含 `BodyMarker`），不从外部读取。
type TargetSpec struct {
	// Method 是请求方法。
	Method string
	// Path 是目标 URL 的路径（不含 token query）。
	Path string
	// BodyBytes 是请求正文字节数（0 表示没有正文）。
	BodyBytes int
	// BodyMarker 是正文里必须出现的标记（body filter 用）。
	BodyMarker string
	// Status 是后端返回的状态码。
	Status int
	// At 是相对 ready 的发送时刻。
	At time.Duration
}

// WaitSpec 是一个 `traffic wait` 进程的配置。
type WaitSpec struct {
	// Label 是场景内稳定标签。
	Label string
	// Filter 是过滤表达式。
	Filter string
	// Count 是 --count；必须等于 len(Targets)（场景 6 例外：timeout 结束，没有目标）。
	Count int
	// Timeout 是 --timeout；0 表示按场景时长 + 20s。
	Timeout time.Duration
	// Targets 是要发送的目标请求。
	Targets []TargetSpec
	// CleanupProbe 表示这条 wait 不在测量窗口内交付目标，只用来验证 SIGTERM 收尾与状态文件删除。
	CleanupProbe bool
}

// Scenario 是一个性能场景的静态定义。
type Scenario struct {
	// ID 是稳定标识。
	ID string
	// Title 是简短标题。
	Title string
	// Description 是配置说明。
	Description string
	// Expected 是本场景要观察的行为。
	Expected string
	// RequestCacheSize 是 Session 的 reqCacheSize；0 表示默认 3000。
	RequestCacheSize int
	// Duration 是默认测量时长。
	Duration time.Duration
	// Noise 是噪声配置；nil 表示没有噪声。
	Noise *NoiseSpec
	// Waits 是 wait 配置。
	Waits []WaitSpec
}

// DefaultScenarios 返回六个场景的默认定义（顺序固定）。
//
// 时长与目标数都可以被 Options.Duration 缩短：目标数按 `clamp(duration/10s, 1, 10)` 计算，发送时刻
// 均匀分布在测量窗口内，因此冒烟模式也能走完 ready → 目标 → 自然结束的完整路径。
func DefaultScenarios() []Scenario {
	return []Scenario{
		{
			ID:          ScenarioIdleBaseline,
			Title:       "idle baseline",
			Description: "Session running, no traffic wait and no background traffic.",
			Expected:    "Whistle idle cost with no observers; the Whistle-side get-data counter must not increase.",
			Duration:    60 * time.Second,
		},
		{
			ID:               ScenarioURLPushdown,
			Title:            "single wait with URL pushdown",
			Description:      "One traffic wait filtered by a URL substring (pushable), with 20 unrelated requests/s.",
			Expected:         "Discovery only reads matching records; wait delivers each target and exits naturally.",
			RequestCacheSize: 3000,
			Duration:         60 * time.Second,
			Noise:            &NoiseSpec{Method: "GET", RatePerSecond: 20, Status: 200, PathPrefix: "/bench/noise/url"},
			Waits: []WaitSpec{{
				Label:  "url",
				Filter: "bench/target/url-pushdown",
			}},
		},
		{
			ID:               ScenarioNoPushdown,
			Title:            "single wait without pushdown",
			Description:      "One traffic wait filtered by method (m:POST, not pushable), with 20 unrelated requests/s.",
			Expected:         "Every discovery page is scanned in full; wait still delivers each target exactly once.",
			RequestCacheSize: 3000,
			Duration:         60 * time.Second,
			Noise:            &NoiseSpec{Method: "GET", RatePerSecond: 20, Status: 200, PathPrefix: "/bench/noise/no-pushdown"},
			Waits: []WaitSpec{{
				Label:  "method",
				Filter: "m:POST",
			}},
		},
		{
			ID:               ScenarioParallel3,
			Title:            "three waits in parallel",
			Description:      "Three concurrent traffic waits with different URL filters under the same noise.",
			Expected:         "Observers do not block each other; each target is delivered by its own waiter.",
			RequestCacheSize: 3000,
			Duration:         60 * time.Second,
			Noise:            &NoiseSpec{Method: "GET", RatePerSecond: 20, Status: 200, PathPrefix: "/bench/noise/parallel"},
			Waits: []WaitSpec{
				{Label: "alpha", Filter: "bench/target/parallel/alpha"},
				{Label: "beta", Filter: "bench/target/parallel/beta"},
				{Label: "gamma", Filter: "bench/target/parallel/gamma"},
			},
		},
		{
			ID:               ScenarioBodyFilter,
			Title:            "body filter under large JSON noise",
			Description:      "One traffic wait with a body filter (b:), noise carries tens-of-KB JSON request bodies.",
			Expected:         "Body conditions force full-record reads; targets are matched only when the marker is present.",
			RequestCacheSize: 3000,
			Duration:         60 * time.Second,
			Noise:            &NoiseSpec{Method: "POST", RatePerSecond: 10, BodyBytes: 40 * 1024, Status: 200, PathPrefix: "/bench/noise/body"},
			Waits: []WaitSpec{{
				Label:  "body",
				Filter: "b:W2XBNEEDLE",
			}},
		},
		{
			ID:               ScenarioCacheEviction,
			Title:            "anchor eviction with reqCacheSize=600",
			Description:      "Session with --req-cache-size 600 under 50 requests/s; no matching target, the wait runs to its timeout. After the window, a second wait is cancelled with SIGTERM to cover the cancellation cleanup path.",
			Expected:         "Whistle evicts the starting anchor; the wait records anchor-evicted-reanchored (R31) or fails with OBSERVATION_BOUNDARY_LOST. Both outcomes are recorded, not judged as success/failure. The SIGTERM probe must exit with CLI_COMMAND_CANCELLED and remove its state file.",
			RequestCacheSize: 600,
			Duration:         120 * time.Second,
			Noise:            &NoiseSpec{Method: "GET", RatePerSecond: 50, Status: 200, PathPrefix: "/bench/noise/eviction"},
			Waits: []WaitSpec{
				{
					Label:  "eviction",
					Filter: "m:DELETE",
					Count:  1,
				},
				{
					Label:        "sigterm-probe",
					Filter:       "m:DELETE",
					Count:        1,
					CleanupProbe: true,
				},
			},
		},
	}
}

// scenarioByID 查找场景定义。
func scenarioByID(id string) (Scenario, bool) {
	for _, scenario := range DefaultScenarios() {
		if scenario.ID == id {
			return scenario, true
		}
	}
	return Scenario{}, false
}

// SelectScenarios 按筛选返回场景（保持 DefaultScenarios 的顺序）。
//
// 空筛选表示全部；未知 ID 已在 Options.withDefaults 里拒绝，这里不再静默跳过。
func SelectScenarios(ids []string) []Scenario {
	all := DefaultScenarios()
	if len(ids) == 0 {
		return all
	}
	wanted := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		wanted[id] = struct{}{}
	}
	selected := make([]Scenario, 0, len(ids))
	for _, scenario := range all {
		if _, ok := wanted[scenario.ID]; ok {
			selected = append(selected, scenario)
		}
	}
	return selected
}

// EffectiveDuration 返回场景实际测量时长。
func EffectiveDuration(scenario Scenario, options Options) time.Duration {
	if options.Duration > 0 {
		return options.Duration
	}
	return scenario.Duration
}

// TargetCount 返回一个 wait 的目标数。
//
// `duration/divisor` 取整并限制在 1..10：目标太少分位数没意义，太多会让最后一秒堆积。冒烟时长
// （8s）得到 1 条，仍然走完整交付路径。
func TargetCount(duration time.Duration, divisor time.Duration) int {
	if divisor <= 0 {
		divisor = 10 * time.Second
	}
	count := int(duration / divisor)
	if count < 1 {
		count = 1
	}
	if count > 10 {
		count = 10
	}
	return count
}

// BuildScenarioPlan 把静态场景展开成本次运行的具体 wait 与目标时间表。
//
// 三个并行 wait 使用更稀疏的目标（每 20s 一条），避免所有目标在同一毫秒到达而掩盖彼此阻塞；其它
// 场景每 10s 一条。目标时刻按 `(i+1) * duration / (count+1)` 均匀分布，最后一条一定早于窗口结束。
// 场景 6 没有目标：它靠 --timeout 自然结束。
func BuildScenarioPlan(scenario Scenario, options Options) Scenario {
	duration := EffectiveDuration(scenario, options)
	plan := scenario
	if scenario.ID == ScenarioCacheEviction {
		plan.Waits = make([]WaitSpec, len(scenario.Waits))
		copy(plan.Waits, scenario.Waits)
		for index := range plan.Waits {
			plan.Waits[index].Targets = nil
			if plan.Waits[index].CleanupProbe {
				// SIGTERM 探针在测量窗口之后运行，只需要一个足够长的 timeout 防止它自己先结束。
				plan.Waits[index].Timeout = 30 * time.Second
				continue
			}
			// timeout 与测量时长一致：观察在窗口结束时自然超时，harness 不会额外多测 5s。
			plan.Waits[index].Timeout = duration
			if plan.Waits[index].Timeout < time.Second {
				plan.Waits[index].Timeout = time.Second
			}
		}
		return plan
	}
	divisor := 10 * time.Second
	if scenario.ID == ScenarioParallel3 {
		divisor = 20 * time.Second
	}
	count := TargetCount(duration, divisor)
	plan.Waits = make([]WaitSpec, len(scenario.Waits))
	copy(plan.Waits, scenario.Waits)
	for waitIndex := range plan.Waits {
		wait := plan.Waits[waitIndex]
		wait.Count = count
		wait.Timeout = duration + 20*time.Second
		wait.Targets = make([]TargetSpec, 0, count)
		for index := 0; index < count; index++ {
			at := time.Duration((index + 1)) * duration / time.Duration(count+1)
			wait.Targets = append(wait.Targets, targetFor(scenario, wait, index, at))
		}
		plan.Waits[waitIndex] = wait
	}
	return plan
}

// targetFor 构造一条目标请求。
func targetFor(scenario Scenario, wait WaitSpec, index int, at time.Duration) TargetSpec {
	switch scenario.ID {
	case ScenarioURLPushdown:
		return TargetSpec{Method: "GET", Path: "/bench/target/url-pushdown", Status: 200, At: at}
	case ScenarioNoPushdown:
		return TargetSpec{Method: "POST", Path: "/bench/target/no-pushdown", Status: 200, BodyBytes: 512, At: at}
	case ScenarioParallel3:
		return TargetSpec{Method: "GET", Path: "/bench/target/parallel/" + wait.Label, Status: 200, At: at}
	case ScenarioBodyFilter:
		return TargetSpec{
			Method:     "POST",
			Path:       fmt.Sprintf("/bench/target/body/%d", index),
			BodyBytes:  16 * 1024,
			BodyMarker: "W2XBNEEDLE",
			Status:     200,
			At:         at,
		}
	default:
		return TargetSpec{Method: "GET", Path: "/bench/target/generic", Status: 200, At: at}
	}
}

// R31Outcome 把 coverage reason codes 折算成 R31 的观察结论。
//
// 只认状态机写出的两个闭合事实：`anchor-evicted-reanchored` 与 `OBSERVATION_BOUNDARY_LOST`。
// 两者都没有时是 `none`，不能因为“没有报错”就声称重新锚定发生过。
func R31Outcome(reasonCodes []string, errorCode string) (outcome, note string) {
	for _, code := range reasonCodes {
		if code == "anchor-evicted-reanchored" {
			return "reanchored", "coverage.reasonCodes contains anchor-evicted-reanchored"
		}
	}
	if errorCode == "OBSERVATION_BOUNDARY_LOST" {
		return "boundary-lost", "wait ended with OBSERVATION_BOUNDARY_LOST"
	}
	return "none", "no anchor eviction was observed in this window"
}
