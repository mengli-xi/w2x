package session

import (
	"encoding/json"
	"errors"
	"fmt"

	"w2x/internal/storage"
)

// RoundPhase 是 Session `activeRound` 指针的封闭 phase 集合。
//
// 四个 phase 都表示“有一个 open Round”；终态不留在 Session 上——终态先写 Round 账本，最后才清除
// 指针。没有 `finalizing`（normal stop 由 `completing` fence 表达），也没有 Collector 相关的
// generation 字段。
type RoundPhase string

const (
	// RoundPhaseRegistering 表示 Round 身份已提交、规则物化/路由尚未确认。
	RoundPhaseRegistering RoundPhase = "registering"
	// RoundPhaseActive 表示 Round 已确认可以接收流量。
	RoundPhaseActive RoundPhase = "active"
	// RoundPhaseCompleting 表示 normal terminal 已取得 fence，正在按固定顺序写终态。
	RoundPhaseCompleting RoundPhase = "completing"
	// RoundPhaseAborting 表示 Round 被 abort/kill fence，只能收敛为 incomplete。
	RoundPhaseAborting RoundPhase = "aborting"
)

// ValidRoundPhase 判断 phase 是否属于封闭枚举。
func ValidRoundPhase(phase RoundPhase) bool {
	switch phase {
	case RoundPhaseRegistering, RoundPhaseActive, RoundPhaseCompleting, RoundPhaseAborting:
		return true
	default:
		return false
	}
}

// ActiveRound 是 Session 上唯一 open Round 的 durable 指针。
//
// 它是一个 phase 判别 union：公共字段是 Round 身份（不可变 UUID、Record name、routing generation），
// 其余字段按 phase 恰好出现一个。用具体字段而不是一堆可选值，才能让“registering 却带着 abortOwner”
// 这种自相矛盾的持久状态在解码阶段就被拒绝。
//
// 边界：本类型只表达指针本身，不包含 Round 流量、checkpoint 或终态；终态账本在
// `records/<recordName>/rounds/<roundId>/round.json`，由 Round 生命周期（后续包）负责写全。
type ActiveRound struct {
	// RoundID 是 Round 的不可变 UUID v4。
	RoundID string
	// RecordName 是所属 Record name（单段路径 identity）。
	RecordName string
	// Generation 是该 Round 的 routing generation。
	Generation int
	// Phase 是当前 open phase。
	Phase RoundPhase
	// StartOperationID 只在 registering 存在，固化发起本轮 `record start` 的操作。
	StartOperationID *string
	// CompletionCheckpoint 只在 completing 存在，是 normal terminal 的唯一 fence。
	CompletionCheckpoint *string
	// AbortOwner 只在 aborting 存在，是 fence 该 Round 的 abort/kill operation。
	AbortOwner *string
}

// activeRoundBaseWire 是四个 phase 共有的前四个字段；字段顺序即 JSON 输出顺序。
type activeRoundBaseWire struct {
	RoundID    string     `json:"roundId"`
	RecordName string     `json:"recordName"`
	Generation int        `json:"generation"`
	Phase      RoundPhase `json:"phase"`
}

// activeRoundRegisteringWire 是 registering 的精确 wire 形状。
type activeRoundRegisteringWire struct {
	RoundID          string     `json:"roundId"`
	RecordName       string     `json:"recordName"`
	Generation       int        `json:"generation"`
	Phase            RoundPhase `json:"phase"`
	StartOperationID string     `json:"startOperationId"`
}

// activeRoundCompletingWire 是 completing 的精确 wire 形状。
type activeRoundCompletingWire struct {
	RoundID              string     `json:"roundId"`
	RecordName           string     `json:"recordName"`
	Generation           int        `json:"generation"`
	Phase                RoundPhase `json:"phase"`
	CompletionCheckpoint string     `json:"completionCheckpoint"`
}

// activeRoundAbortingWire 是 aborting 的精确 wire 形状。
type activeRoundAbortingWire struct {
	RoundID    string     `json:"roundId"`
	RecordName string     `json:"recordName"`
	Generation int        `json:"generation"`
	Phase      RoundPhase `json:"phase"`
	AbortOwner string     `json:"abortOwner"`
}

// MarshalJSON 输出字段顺序固定的 activeRound 文档。
//
// 顺序固定为 roundId、recordName、generation、phase，随后是该 phase 唯一的附加字段；其他 phase 的
// 字段一律不出现，避免同一个指针被两种解释同时满足。
func (r ActiveRound) MarshalJSON() ([]byte, error) {
	if !ValidRoundPhase(r.Phase) {
		return nil, fmt.Errorf("session: unknown round phase %q", r.Phase)
	}
	switch r.Phase {
	case RoundPhaseRegistering:
		if r.StartOperationID == nil || r.CompletionCheckpoint != nil || r.AbortOwner != nil {
			return nil, errors.New("session: registering round carries evidence of another phase")
		}
		return json.Marshal(activeRoundRegisteringWire{
			RoundID: r.RoundID, RecordName: r.RecordName, Generation: r.Generation,
			Phase: r.Phase, StartOperationID: *r.StartOperationID,
		})
	case RoundPhaseCompleting:
		if r.CompletionCheckpoint == nil || r.StartOperationID != nil || r.AbortOwner != nil {
			return nil, errors.New("session: completing round carries evidence of another phase")
		}
		return json.Marshal(activeRoundCompletingWire{
			RoundID: r.RoundID, RecordName: r.RecordName, Generation: r.Generation,
			Phase: r.Phase, CompletionCheckpoint: *r.CompletionCheckpoint,
		})
	case RoundPhaseAborting:
		if r.AbortOwner == nil || r.StartOperationID != nil || r.CompletionCheckpoint != nil {
			return nil, errors.New("session: aborting round carries evidence of another phase")
		}
		return json.Marshal(activeRoundAbortingWire{
			RoundID: r.RoundID, RecordName: r.RecordName, Generation: r.Generation,
			Phase: r.Phase, AbortOwner: *r.AbortOwner,
		})
	default:
		// 走到这里只可能是 active：Phase 已在上面按封闭枚举校验过。
		if r.StartOperationID != nil || r.CompletionCheckpoint != nil || r.AbortOwner != nil {
			return nil, errors.New("session: active round carries phase-specific evidence")
		}
		return json.Marshal(activeRoundBaseWire{
			RoundID: r.RoundID, RecordName: r.RecordName, Generation: r.Generation, Phase: r.Phase,
		})
	}
}

// UnmarshalJSON 按 phase 严格解析，拒绝该 phase 不该出现的字段。
//
// 先用宽松 probe 读 phase 再走 `storage.DecodeStrictJSON`：未知字段、重复 key 与 phase 错配都在这里
// fail closed，不会把可疑指针交给后续 lifecycle 判断。
func (r *ActiveRound) UnmarshalJSON(data []byte) error {
	var probe struct {
		Phase RoundPhase `json:"phase"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return err
	}
	switch probe.Phase {
	case RoundPhaseRegistering:
		var wire activeRoundRegisteringWire
		if err := storage.DecodeStrictJSON(data, &wire); err != nil {
			return err
		}
		startOperationID := wire.StartOperationID
		*r = ActiveRound{
			RoundID: wire.RoundID, RecordName: wire.RecordName, Generation: wire.Generation,
			Phase: wire.Phase, StartOperationID: &startOperationID,
		}
		return nil
	case RoundPhaseCompleting:
		var wire activeRoundCompletingWire
		if err := storage.DecodeStrictJSON(data, &wire); err != nil {
			return err
		}
		checkpoint := wire.CompletionCheckpoint
		*r = ActiveRound{
			RoundID: wire.RoundID, RecordName: wire.RecordName, Generation: wire.Generation,
			Phase: wire.Phase, CompletionCheckpoint: &checkpoint,
		}
		return nil
	case RoundPhaseAborting:
		var wire activeRoundAbortingWire
		if err := storage.DecodeStrictJSON(data, &wire); err != nil {
			return err
		}
		abortOwner := wire.AbortOwner
		*r = ActiveRound{
			RoundID: wire.RoundID, RecordName: wire.RecordName, Generation: wire.Generation,
			Phase: wire.Phase, AbortOwner: &abortOwner,
		}
		return nil
	case RoundPhaseActive:
		var wire activeRoundBaseWire
		if err := storage.DecodeStrictJSON(data, &wire); err != nil {
			return err
		}
		*r = ActiveRound{
			RoundID: wire.RoundID, RecordName: wire.RecordName, Generation: wire.Generation, Phase: wire.Phase,
		}
		return nil
	default:
		return fmt.Errorf("session: unknown round phase %q", probe.Phase)
	}
}

// Aborting 返回把该 Round fence 成 aborting 的副本。
//
// abort/kill 只能以 operation ID 作为 owner 接管 open Round：重复 fence 会改写 owner，让“谁负责收敛
// 这条终态”出现两个答案，因此调用方必须先判断当前 phase。
func (r ActiveRound) Aborting(operationID string) ActiveRound {
	owner := operationID
	return ActiveRound{
		RoundID: r.RoundID, RecordName: r.RecordName, Generation: r.Generation,
		Phase: RoundPhaseAborting, AbortOwner: &owner,
	}
}

// AbortingRound 从可空指针投影 aborting fence；nil 保持 nil。
//
// kill 的 commit 用它一次性得到“没有 open Round 就没有 aborting 指针”的结果，避免两处各写一份
// nil 判断。
func AbortingRound(round *ActiveRound, operationID string) *ActiveRound {
	if round == nil {
		return nil
	}
	aborted := round.Aborting(operationID)
	return &aborted
}
