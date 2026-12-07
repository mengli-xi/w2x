package checkpoint4

import "fmt"

// WaitCleanupFact 是一个 wait 进程的收尾事实（不变量判定只依赖这些字段）。
type WaitCleanupFact struct {
	// Label 是场景内标签。
	Label string
	// Exited 表示进程已经退出。
	Exited bool
	// Reaped 表示 Wait 已回收子进程。
	Reaped bool
	// ExitCode 是退出码；nil 表示没有正常退出。
	ExitCode *int
	// RemainingStateFiles 是观察结束后仍存在的状态文件。
	RemainingStateFiles []string
}

// ScenarioFacts 是一次场景运行的、可离线判定的事实集合。
//
// 它刻意不包含样本、延迟等指标：不变量只看“有没有发生”，与性能数值无关，这样单测可以在不启动
// 任何进程的情况下覆盖每个门槛的通过与失败分支。
type ScenarioFacts struct {
	// ID 是场景 ID。
	ID string
	// HasWaits 表示本场景配置了 wait。
	HasWaits bool
	// Waits 是 wait 收尾事实。
	Waits []WaitCleanupFact
	// GetDataCounterAvailable 表示 Whistle 侧 get-data 计数可读。
	GetDataCounterAvailable bool
	// GetDataDelta 是测量窗口内 Whistle 侧 get-data 请求数。
	GetDataDelta int64
	// Cleanup 是 kill 与残留检查事实。
	Cleanup CleanupReport
}

// EvaluateScenarioInvariants 把场景事实折算成不变量判定。
//
// 只有场景 1 判定“没有 wait 时 get-data 为 0”；只有带 wait 的场景判定“退出且状态文件删除”；
// “无残留进程/临时文件”每个场景都判定。计数或身份不可读时按 fail 处理：不能证明通过的门槛不
// 能记为通过。
func EvaluateScenarioInvariants(facts ScenarioFacts) []Invariant {
	invariants := make([]Invariant, 0, 3)
	if !facts.HasWaits {
		if facts.ID == ScenarioIdleBaseline {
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
					Evidence: fmt.Sprintf(
						"Whistle-side counter increased by %d during the idle window (%s)",
						facts.GetDataDelta, "patched get-data handler count"),
				})
			default:
				invariants = append(invariants, Invariant{
					ID:          InvariantNoGetDataWithoutWaits,
					Description: "With no traffic wait running, Whistle must receive zero get-data requests.",
					Status:      InvariantStatusPass,
					Evidence:    "Whistle-side get-data counter delta is 0 over the idle window",
				})
			}
		}
	}

	if facts.HasWaits {
		invariants = append(invariants, evaluateWaitCleanup(facts.Waits))
	}

	invariants = append(invariants, evaluateCleanup(facts.Cleanup))
	return invariants
}

// evaluateWaitCleanup 判定每个 wait 都退出、被回收并删除了观察者状态文件。
//
// 检查点 4（单次场景）与检查点 5（soak 的每一轮）共用同一段判定：两处对“收尾干净”的定义必须一致，
// 否则同一事实会在两份报告里得到不同结论。waits 为空表示计划了 wait 却一个都没启动，按 fail 处理。
func evaluateWaitCleanup(waits []WaitCleanupFact) Invariant {
	status := InvariantStatusPass
	evidence := "every wait exited, was reaped, and removed its observer state file"
	if len(waits) == 0 {
		status = InvariantStatusFail
		evidence = "the scenario planned at least one wait but no wait process was started"
	}
	for _, wait := range waits {
		if !wait.Exited || !wait.Reaped {
			status = InvariantStatusFail
			evidence = fmt.Sprintf("wait %q did not exit and get reaped", wait.Label)
			break
		}
		if len(wait.RemainingStateFiles) > 0 {
			status = InvariantStatusFail
			evidence = fmt.Sprintf("wait %q left %d observer state file(s): %v",
				wait.Label, len(wait.RemainingStateFiles), wait.RemainingStateFiles)
			break
		}
	}
	return Invariant{
		ID:          InvariantWaitExitsAndStateFileRemoved,
		Description: "After success, timeout or SIGTERM, every wait process exits and its observer state file is removed.",
		Status:      status,
		Evidence:    evidence,
	}
}

// evaluateCleanup 判定 kill 之后没有残留进程或临时文件。
func evaluateCleanup(cleanup CleanupReport) Invariant {
	status := InvariantStatusPass
	evidence := "session kill deleted the owned resources; every recorded birth identity is gone and no benchmark artifact remains"
	switch {
	case !cleanup.SessionKillOK:
		status = InvariantStatusFail
		evidence = "session kill did not complete successfully: " + resourcesSummary(cleanup.ReceiptResources)
	case !cleanup.IdentityVerified:
		status = InvariantStatusFail
		evidence = "birth identities were not captured for every owned process; absence cannot be proven"
	case len(cleanup.ResidualArtifacts) > 0:
		status = InvariantStatusFail
		evidence = fmt.Sprintf("benchmark artifacts still exist after kill: %v", cleanup.ResidualArtifacts)
	default:
		for _, check := range cleanup.IdentityChecks {
			// Residual 由 harness 在构造时给出；这里再做一次 token 相等推导，避免调用方只填了
			// AfterStatus/After 就漏判“同一个 birth token 仍然存活”。
			residual := check.Residual ||
				(check.AfterStatus == "live" && check.After != "" && check.After == check.Before)
			if residual {
				status = InvariantStatusFail
				evidence = fmt.Sprintf("PID %d still has the recorded birth identity %q after kill",
					check.PID, check.Before)
				break
			}
			if check.AfterStatus != "missing" && check.AfterStatus != "live" {
				status = InvariantStatusFail
				evidence = fmt.Sprintf("cannot prove PID %d is gone: identity observation is %q",
					check.PID, check.AfterStatus)
				break
			}
		}
	}
	return Invariant{
		ID:          InvariantNoResidualProcessOrTempFile,
		Description: "After session kill, no owned Whistle process (by birth identity) and no benchmark temp file remains.",
		Status:      status,
		Evidence:    evidence,
	}
}

// resourcesSummary 把 kill 回执的 resources 渲染成一行诊断。
func resourcesSummary(resources map[string]string) string {
	if len(resources) == 0 {
		return "no receipt resources"
	}
	// 顺序固定，便于报告逐字比较。
	keys := []string{"process", "sidecars", "storage", "runtime", "operations", "config", "state", "workspaceBindings"}
	out := ""
	for _, key := range keys {
		value, ok := resources[key]
		if !ok {
			continue
		}
		if out != "" {
			out += " "
		}
		out += key + "=" + value
	}
	return out
}

// ResourceBaselineInvariant 返回进程内 goroutine/FD 回基线这条不变量的外部证据声明。
//
// 它必须在一个真实观察的进程内测量（`internal/traffic/wait` 的用例），不能由跨进程 harness 伪造
// pass；harness 报告只记录这条门槛由 `make check` 覆盖。
func ResourceBaselineInvariant() Invariant {
	return Invariant{
		ID:          InvariantObserverResourcesReturnToBaseline,
		Description: "After one observation ends, goroutines and file descriptors return to the pre-observation baseline (small fixed tolerance).",
		Status:      InvariantStatusNotRun,
		Evidence:    "verified in-process by go test ./internal/traffic/wait -run TestObservationReleasesGoroutinesAndFDs (runs in make check, no real Whistle)",
	}
}
