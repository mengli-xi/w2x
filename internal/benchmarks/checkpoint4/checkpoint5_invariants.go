package checkpoint4

// 本文件是检查点 5 的不变量判定（纯函数，进入 `make check`）。
//
// 检查点 5 的硬门槛与检查点 4 同源：
//   - 没有 wait 的场景，Whistle 侧 get-data 请求必须为 0（证明成本来自观察者，不是后台轮询）；
//   - 每个 wait（含 soak 的每一轮）都必须退出、被回收并删除观察者状态文件；
//   - `session kill` 之后没有残留进程（按 birth identity）或临时文件。
//
// 数值本身（CPU、延迟、RSS、读数）永远不是门槛（ADR 0019 R34 / ADR 0020 R43）。

import "fmt"

// Checkpoint5ScenarioFacts 是一次检查点 5 场景运行的、可离线判定的事实集合。
type Checkpoint5ScenarioFacts struct {
	// ID 是场景 ID。
	ID string
	// RequiresZeroGetData 表示本场景必须证明“没有 wait 时 Whistle 侧 get-data 为 0”。
	RequiresZeroGetData bool
	// GetDataCounterAvailable 表示插桩计数可读。
	GetDataCounterAvailable bool
	// GetDataDelta 是测量窗口内 Whistle 侧 get-data 请求数。
	GetDataDelta int64
	// HasWaits 表示本场景启动了 wait（soak 也算）。
	HasWaits bool
	// Waits 是 wait 收尾事实（soak 时为每一轮的聚合）。
	Waits []WaitCleanupFact
	// Cleanup 是 kill 与残留检查事实。
	Cleanup CleanupReport
}

// EvaluateCheckpoint5Invariants 把场景事实折算成不变量判定。
//
// 不能证明的门槛按 fail 处理：例如计数不可读时，“get-data 为 0”与“没有残留”都不能算通过。
func EvaluateCheckpoint5Invariants(facts Checkpoint5ScenarioFacts) []Invariant {
	invariants := make([]Invariant, 0, 3)
	if facts.RequiresZeroGetData {
		switch {
		case !facts.GetDataCounterAvailable:
			invariants = append(invariants, Invariant{
				ID:          InvariantNoGetDataWithoutWaits,
				Description: "With no traffic wait running, Whistle must receive zero get-data requests.",
				Status:      InvariantStatusFail,
				Evidence:    "the Whistle-side get-data counter was not readable; the zero-request claim cannot be proven",
			})
		case facts.GetDataDelta != 0:
			invariants = append(invariants, Invariant{
				ID:          InvariantNoGetDataWithoutWaits,
				Description: "With no traffic wait running, Whistle must receive zero get-data requests.",
				Status:      InvariantStatusFail,
				Evidence:    fmt.Sprintf("Whistle-side counter increased by %d in the background-only window", facts.GetDataDelta),
			})
		default:
			invariants = append(invariants, Invariant{
				ID:          InvariantNoGetDataWithoutWaits,
				Description: "With no traffic wait running, Whistle must receive zero get-data requests.",
				Status:      InvariantStatusPass,
				Evidence:    "Whistle-side get-data counter delta is 0 over the background-only window",
			})
		}
	}
	if facts.HasWaits {
		invariants = append(invariants, evaluateWaitCleanup(facts.Waits))
	}
	invariants = append(invariants, evaluateCleanup(facts.Cleanup))
	return invariants
}
