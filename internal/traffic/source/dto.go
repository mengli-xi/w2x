package source

import (
	"time"

	"w2x/internal/session"
)

// source DTO 的闭合常量。
//
// 形状来自 COMMANDS §4：kind 固定 whistle-cache，coverage.scope 固定 retained-cache。历史查询
// （search/detail/replay）不带 observationId；观察类命令（`traffic wait`，检查点 4）在自己那一层
// 追加该字段，本包不提前填。
const (
	// KindWhistleCache 表示来源是 Whistle 当前保留的请求缓存。
	KindWhistleCache = "whistle-cache"
	// ScopeRetainedCache 表示覆盖范围只是 Whistle 当前仍保留的缓存。
	ScopeRetainedCache = "retained-cache"
)

// Continuity 是本次读取跨度的连续性结论。
type Continuity string

const (
	// ContinuityUnknown 表示没有淘汰账本，无法证明中间没有缺口（默认结论）。
	ContinuityUnknown Continuity = "unknown"
	// ContinuityKnownGap 表示已知存在缺口：扫描中 cursor 被清理，或扫描预算截断。
	ContinuityKnownGap Continuity = "known-gap"
)

// coverage.reasonCodes 的闭合集合（首版）。
//
// 只表达“为什么这次读取不是零缺口”，不新增无法证明的完整率或保留期字段。
const (
	// ReasonNoEvictionLedger 表示 Whistle 没有淘汰账本，覆盖只能是当前保留缓存。
	ReasonNoEvictionLedger = "no-eviction-ledger"
	// ReasonCursorMissingDuringScan 表示扫描中用作锚点的 cursor 已被清理。
	ReasonCursorMissingDuringScan = "cursor-missing-during-scan"
	// ReasonScanPageBudget 表示扫描触到发现预算提前停止，缓存尾段未被读取。
	//
	// 原因值沿用 `scan-page-budget`：预算现在按已扫描记录条数计（见 scan.go 的 recordBudget），
	// 但“发现预算用尽、尾段没读到”的含义和对外字段都没变，改枚举值只会让既有读取方失配。
	ReasonScanPageBudget = "scan-page-budget"
)

// Source 是 traffic 读取的源引用。
//
// 字段顺序即输出顺序；Coverage 永远存在（Scope/Continuity/ReasonCodes 都是必填事实）。
// ObservationID 只属于观察类命令（`traffic wait`）：历史查询留空，序列化时整字段省略，不补造。
type Source struct {
	// Kind 固定为 whistle-cache。
	Kind string `json:"kind"`
	// SessionID 是目标 Session UUID。
	SessionID string `json:"sessionId"`
	// SourceEpoch 是本次运行 incarnation，不是身份 nonce。
	SourceEpoch string `json:"sourceEpoch"`
	// ObservationID 是本次观察的标识；空串表示这是一次历史查询，该字段不出现。
	ObservationID string `json:"observationId,omitempty"`
	// ReadStartedAt 是本次读取开始时刻（UTC 毫秒）。
	ReadStartedAt string `json:"readStartedAt"`
	// ReadEndedAt 是本次读取结束时刻（UTC 毫秒）。
	ReadEndedAt string `json:"readEndedAt"`
	// Coverage 是本次读取的覆盖范围。
	Coverage Coverage `json:"coverage"`
}

// Coverage 是覆盖范围事实。
type Coverage struct {
	// Scope 固定为 retained-cache。
	Scope string `json:"scope"`
	// Continuity 是 unknown 或 known-gap。
	Continuity Continuity `json:"continuity"`
	// ReasonCodes 是固定顺序的闭合原因集合。
	ReasonCodes []string `json:"reasonCodes"`
}

// coverageInput 是构造 Coverage 的输入事实。
type coverageInput struct {
	// cursorMissing 表示扫描中发现锚点 cursor 已被清理。
	cursorMissing bool
	// budgetHit 表示扫描因发现预算（按记录条数）提前停止。
	budgetHit bool
}

// buildCoverage 按固定顺序构造 coverage。
//
// 顺序固定（no-eviction-ledger → cursor-missing-during-scan → scan-page-budget）让两个命令的输出
// 可比较，也不受 Go map 迭代顺序影响。连续性只在“已知存在缺口”时降级成 known-gap：没有淘汰账本
// 本身只是“无法证明连续”，不等于“证明有缺口”。
func buildCoverage(input coverageInput) Coverage {
	reasons := []string{ReasonNoEvictionLedger}
	if input.cursorMissing {
		reasons = append(reasons, ReasonCursorMissingDuringScan)
	}
	if input.budgetHit {
		reasons = append(reasons, ReasonScanPageBudget)
	}
	continuity := ContinuityUnknown
	if input.cursorMissing || input.budgetHit {
		continuity = ContinuityKnownGap
	}
	return Coverage{Scope: ScopeRetainedCache, Continuity: continuity, ReasonCodes: reasons}
}

// ObservationSource 构造观察类命令（`traffic wait`）的 source DTO。
//
// 与历史查询只有两处差别：带 observationId，读取区间由调用方按本次观察传入（观察入口在准备阶段
// 固定起点，并在每轮读取后推进 readEndedAt）。coverage 仍是同一份基础事实
// （`no-eviction-ledger`）；观察侧的 `anchor-evicted-reanchored` 由状态机并入 summary。
func ObservationSource(run Run, observationID string, started, ended time.Time) Source {
	dto := buildSource(run, session.FormatTimestamp(started), session.FormatTimestamp(ended),
		buildCoverage(coverageInput{}))
	dto.ObservationID = observationID
	return dto
}

// buildSource 用固定快照与读取区间构造 source DTO。
func buildSource(run Run, started, ended string, coverage Coverage) Source {
	return Source{
		Kind:          KindWhistleCache,
		SessionID:     run.SessionID,
		SourceEpoch:   run.Incarnation,
		ReadStartedAt: started,
		ReadEndedAt:   ended,
		Coverage:      coverage,
	}
}
