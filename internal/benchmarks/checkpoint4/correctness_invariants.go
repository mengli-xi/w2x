package checkpoint4

// 本文件把采集正确性场景的事实折算成硬门槛不变量。
//
// 与性能 harness 的“不变量只看有没有发生”不同，这里的核心门槛是“所有对账都通过”：
//   - correctness-reconciliation：每个场景至少对账过一项，且没有任何未声明的差异；
//   - correctness-fixture-ledger：账本里的每条请求都恰好到达 fixture 一次（噪声单列）；
//   - no-residual-process-or-temp-file / wait-exits-and-state-file-removed 复用检查点 4 的判定。
//
// 判定输入全部是可离线构造的事实集合，因此 `make check` 不需要启动 Whistle 就能覆盖通过与失败分支。

import "fmt"

// 不变量 ID（与检查点 4 的 ID 不冲突）。
const (
	// InvariantCorrectnessReconciliation 是“所有对账通过”。
	InvariantCorrectnessReconciliation = "correctness-reconciliation"
	// InvariantCorrectnessFixtureLedger 是“账本请求都到达 fixture 一次”。
	InvariantCorrectnessFixtureLedger = "correctness-fixture-ledger"
)

// CorrectnessScenarioFacts 是一个场景的、可离线判定的事实。
type CorrectnessScenarioFacts struct {
	// ID 是场景 ID。
	ID string
	// Measured 表示进入了测量阶段。
	Measured bool
	// Sent 是账本内请求数。
	Sent int64
	// FixtureKnown 是 fixture 收到且能关联到账本的请求数。
	FixtureKnown int64
	// FixtureUnknown 是 fixture 收到但不在账本里的请求数（背景噪声）。
	FixtureUnknown int64
	// Compared 是对账项数量。
	Compared int
	// Diffs 是未声明的差异（硬门槛失败）。
	Diffs []CorrectnessDiff
	// Waits 是 wait 收尾事实（没有 wait 的场景为空）。
	Waits []WaitCleanupFact
	// Cleanup 是 kill 与残留检查。
	Cleanup CleanupReport
}

// EvaluateCorrectnessInvariants 把场景事实折算成不变量判定。
func EvaluateCorrectnessInvariants(facts CorrectnessScenarioFacts) []Invariant {
	invariants := make([]Invariant, 0, 4)
	invariants = append(invariants, evaluateCorrectnessReconciliation(facts))
	invariants = append(invariants, evaluateCorrectnessFixtureLedger(facts))
	if len(facts.Waits) > 0 {
		invariants = append(invariants, evaluateWaitCleanup(facts.Waits))
	}
	invariants = append(invariants, evaluateCleanup(facts.Cleanup))
	return invariants
}

// evaluateCorrectnessReconciliation 判定对账是否全部通过。
func evaluateCorrectnessReconciliation(facts CorrectnessScenarioFacts) Invariant {
	invariant := Invariant{
		ID: InvariantCorrectnessReconciliation,
		Description: "Every ledger request is found exactly once and every compared field matches the ledger " +
			"or a contract-declared expected difference.",
	}
	switch {
	case !facts.Measured:
		invariant.Status = InvariantStatusFail
		invariant.Evidence = "the scenario never reached the reconciliation phase"
	case len(facts.Diffs) > 0:
		invariant.Status = InvariantStatusFail
		invariant.Evidence = fmt.Sprintf("%d unexplained difference(s); first: %s %s expected %q actual %q",
			len(facts.Diffs), facts.Diffs[0].CaseID+facts.Diffs[0].Label, facts.Diffs[0].Field,
			facts.Diffs[0].Expected, facts.Diffs[0].Actual)
	case facts.Compared == 0:
		invariant.Status = InvariantStatusFail
		invariant.Evidence = "the scenario produced no reconciliation items; an empty run cannot prove correctness"
	default:
		invariant.Status = InvariantStatusPass
		invariant.Evidence = fmt.Sprintf("%d reconciliation item(s) matched the ledger; no unexplained difference",
			facts.Compared)
	}
	return invariant
}

// evaluateCorrectnessFixtureLedger 判定账本内请求都到达 fixture。
func evaluateCorrectnessFixtureLedger(facts CorrectnessScenarioFacts) Invariant {
	invariant := Invariant{
		ID: InvariantCorrectnessFixtureLedger,
		Description: "Every request in the truth ledger reached the fixture exactly once, so a missing w2x record " +
			"cannot be explained by a request that was never sent.",
	}
	if !facts.Measured {
		invariant.Status = InvariantStatusFail
		invariant.Evidence = "the scenario never reached the fixture phase"
		return invariant
	}
	switch {
	case facts.Sent == 0:
		invariant.Status = InvariantStatusFail
		invariant.Evidence = "the ledger is empty"
	case facts.FixtureKnown != facts.Sent:
		invariant.Status = InvariantStatusFail
		invariant.Evidence = fmt.Sprintf("ledger sends %d request(s) but the fixture recorded %d ledger receipt(s)",
			facts.Sent, facts.FixtureKnown)
	default:
		invariant.Status = InvariantStatusPass
		invariant.Evidence = fmt.Sprintf("%d ledger request(s) reached the fixture; %d unrelated noise receipt(s)",
			facts.FixtureKnown, facts.FixtureUnknown)
	}
	return invariant
}
