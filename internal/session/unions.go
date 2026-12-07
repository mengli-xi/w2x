package session

import (
	"encoding/json"
	"errors"
	"fmt"

	"w2x/internal/storage"
)

// CandidateAttempt 是启动 candidate 的 durable 证据。
//
// 字段随 stage 单调追加：candidate-planned 只有计划；spawn-started 追加 spawn 时刻；spawn-observed
// 追加 metadata 与 API PID 身份；preflight 追加已验证证据。用“每个 stage 一个精确 wire 形状”而不是
// 一堆可选字段，可以保证不会出现“计划阶段却带着 PID”这种自相矛盾的持久状态。
type CandidateAttempt struct {
	// Stage 是候选阶段。
	Stage CandidateStage
	// Plan 是完整 ownership 与路径计划。
	Plan CandidatePlan
	// PreparedAt 是计划落盘时间。
	PreparedAt string
	// SpawnedAt 从 spawn-started 起存在。
	SpawnedAt *string
	// Metadata、APIPID、ProcessStartID 从 spawn-observed 起存在。
	Metadata       *StartingMetadata
	APIPID         *int
	ProcessStartID *string
	// Preflight 从 preflight stage 起存在。
	Preflight *VerifiedPreflight
	// Repair 是可选的启动期能力修复 checkpoint。
	Repair *ControlRepair
	// Cleanup 只在回滚路径上出现，且只允许追加。
	Cleanup []CandidateCleanupStep
}

// candidatePlannedWire 是 candidate-planned 的精确 wire 形状。
type candidatePlannedWire struct {
	Stage      CandidateStage         `json:"stage"`
	Plan       CandidatePlan          `json:"plan"`
	PreparedAt string                 `json:"preparedAt"`
	Repair     *ControlRepair         `json:"repair"`
	Cleanup    []CandidateCleanupStep `json:"cleanup,omitempty"`
}

// candidateSpawnStartedWire 是 spawn-started 的精确 wire 形状。
type candidateSpawnStartedWire struct {
	Stage      CandidateStage         `json:"stage"`
	Plan       CandidatePlan          `json:"plan"`
	PreparedAt string                 `json:"preparedAt"`
	SpawnedAt  string                 `json:"spawnedAt"`
	Repair     *ControlRepair         `json:"repair"`
	Cleanup    []CandidateCleanupStep `json:"cleanup,omitempty"`
}

// candidateSpawnObservedWire 是 spawn-observed 的精确 wire 形状。
type candidateSpawnObservedWire struct {
	Stage          CandidateStage         `json:"stage"`
	Plan           CandidatePlan          `json:"plan"`
	PreparedAt     string                 `json:"preparedAt"`
	SpawnedAt      string                 `json:"spawnedAt"`
	Metadata       StartingMetadata       `json:"metadata"`
	APIPID         int                    `json:"apiPid"`
	ProcessStartID string                 `json:"processStartId"`
	Repair         *ControlRepair         `json:"repair"`
	Cleanup        []CandidateCleanupStep `json:"cleanup,omitempty"`
}

// candidatePreflightWire 是 preflight 的精确 wire 形状。
type candidatePreflightWire struct {
	Stage      CandidateStage         `json:"stage"`
	Plan       CandidatePlan          `json:"plan"`
	PreparedAt string                 `json:"preparedAt"`
	SpawnedAt  string                 `json:"spawnedAt"`
	Preflight  VerifiedPreflight      `json:"preflight"`
	Repair     *ControlRepair         `json:"repair"`
	Cleanup    []CandidateCleanupStep `json:"cleanup,omitempty"`
}

// MarshalJSON 输出字段顺序固定的 candidate 文档。
//
// 顺序固定为 stage、plan、preparedAt、spawnedAt、metadata/apiPid/processStartId、preflight、
// repair、cleanup；不同 stage 只出现自己该有的字段。
func (c CandidateAttempt) MarshalJSON() ([]byte, error) {
	switch c.Stage {
	case CandidateStagePlanned:
		return json.Marshal(candidatePlannedWire{Stage: c.Stage, Plan: c.Plan, PreparedAt: c.PreparedAt, Repair: c.Repair, Cleanup: c.Cleanup})
	case CandidateStageSpawnStarted:
		if c.SpawnedAt == nil {
			return nil, errors.New("session: spawn-started candidate without spawnedAt")
		}
		return json.Marshal(candidateSpawnStartedWire{
			Stage: c.Stage, Plan: c.Plan, PreparedAt: c.PreparedAt, SpawnedAt: *c.SpawnedAt, Repair: c.Repair, Cleanup: c.Cleanup,
		})
	case CandidateStageSpawnObserved:
		if c.SpawnedAt == nil || c.Metadata == nil || c.APIPID == nil || c.ProcessStartID == nil {
			return nil, errors.New("session: spawn-observed candidate is missing observed evidence")
		}
		return json.Marshal(candidateSpawnObservedWire{
			Stage: c.Stage, Plan: c.Plan, PreparedAt: c.PreparedAt, SpawnedAt: *c.SpawnedAt,
			Metadata: *c.Metadata, APIPID: *c.APIPID, ProcessStartID: *c.ProcessStartID,
			Repair: c.Repair, Cleanup: c.Cleanup,
		})
	case CandidateStagePreflight:
		if c.SpawnedAt == nil || c.Preflight == nil {
			return nil, errors.New("session: preflight candidate is missing verified evidence")
		}
		return json.Marshal(candidatePreflightWire{
			Stage: c.Stage, Plan: c.Plan, PreparedAt: c.PreparedAt, SpawnedAt: *c.SpawnedAt,
			Preflight: *c.Preflight, Repair: c.Repair, Cleanup: c.Cleanup,
		})
	default:
		return nil, fmt.Errorf("session: unknown candidate stage %q", c.Stage)
	}
}

// UnmarshalJSON 按 stage 严格解析，拒绝该 stage 不该出现的字段。
func (c *CandidateAttempt) UnmarshalJSON(data []byte) error {
	var probe struct {
		Stage CandidateStage `json:"stage"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return err
	}
	switch probe.Stage {
	case CandidateStagePlanned:
		var wire candidatePlannedWire
		if err := storage.DecodeStrictJSON(data, &wire); err != nil {
			return err
		}
		*c = CandidateAttempt{Stage: wire.Stage, Plan: wire.Plan, PreparedAt: wire.PreparedAt, Repair: wire.Repair, Cleanup: wire.Cleanup}
		return nil
	case CandidateStageSpawnStarted:
		var wire candidateSpawnStartedWire
		if err := storage.DecodeStrictJSON(data, &wire); err != nil {
			return err
		}
		spawnedAt := wire.SpawnedAt
		*c = CandidateAttempt{
			Stage: wire.Stage, Plan: wire.Plan, PreparedAt: wire.PreparedAt, SpawnedAt: &spawnedAt, Repair: wire.Repair, Cleanup: wire.Cleanup,
		}
		return nil
	case CandidateStageSpawnObserved:
		var wire candidateSpawnObservedWire
		if err := storage.DecodeStrictJSON(data, &wire); err != nil {
			return err
		}
		spawnedAt := wire.SpawnedAt
		metadata := wire.Metadata
		apiPID := wire.APIPID
		processStartID := wire.ProcessStartID
		*c = CandidateAttempt{
			Stage: wire.Stage, Plan: wire.Plan, PreparedAt: wire.PreparedAt, SpawnedAt: &spawnedAt,
			Metadata: &metadata, APIPID: &apiPID, ProcessStartID: &processStartID,
			Repair: wire.Repair, Cleanup: wire.Cleanup,
		}
		return nil
	case CandidateStagePreflight:
		var wire candidatePreflightWire
		if err := storage.DecodeStrictJSON(data, &wire); err != nil {
			return err
		}
		spawnedAt := wire.SpawnedAt
		preflight := wire.Preflight
		*c = CandidateAttempt{
			Stage: wire.Stage, Plan: wire.Plan, PreparedAt: wire.PreparedAt, SpawnedAt: &spawnedAt,
			Preflight: &preflight, Repair: wire.Repair, Cleanup: wire.Cleanup,
		}
		return nil
	default:
		return fmt.Errorf("session: unknown candidate stage %q", probe.Stage)
	}
}

// repairKeyPluginWire 是 plugin-enabled 的 key 形状。
type repairKeyPluginWire struct {
	Kind     RepairKeyKind `json:"kind"`
	Protocol string        `json:"protocol"`
}

// repairKeyPlainWire 是其余 key 的形状。
type repairKeyPlainWire struct {
	Kind RepairKeyKind `json:"kind"`
}

// MarshalJSON 输出封闭的修复 key。
func (k RepairKey) MarshalJSON() ([]byte, error) {
	if k.Kind == RepairPluginEnabled {
		return json.Marshal(repairKeyPluginWire{Kind: k.Kind, Protocol: k.Protocol})
	}
	if k.Protocol != "" {
		return nil, errors.New("session: repair key carries protocol for a non-plugin kind")
	}
	return json.Marshal(repairKeyPlainWire{Kind: k.Kind})
}

// UnmarshalJSON 严格解析修复 key，拒绝混合字段。
func (k *RepairKey) UnmarshalJSON(data []byte) error {
	var probe struct {
		Kind RepairKeyKind `json:"kind"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return err
	}
	if probe.Kind == RepairPluginEnabled {
		var wire repairKeyPluginWire
		if err := storage.DecodeStrictJSON(data, &wire); err != nil {
			return err
		}
		*k = RepairKey{Kind: wire.Kind, Protocol: wire.Protocol}
		return nil
	}
	var wire repairKeyPlainWire
	if err := storage.DecodeStrictJSON(data, &wire); err != nil {
		return err
	}
	*k = RepairKey{Kind: wire.Kind}
	return nil
}

// killTargetUnallocatedWire 是“尚未分配 storage”的 kill 目标。
type killTargetUnallocatedWire struct {
	Kind KillTargetKind `json:"kind"`
}

// killTargetCandidateWire 是“目标仍是启动 candidate”的 kill 目标。
type killTargetCandidateWire struct {
	Kind      KillTargetKind   `json:"kind"`
	Candidate CandidateAttempt `json:"candidate"`
}

// killTargetAllocatedWire 是“已分配 storage”的 kill 目标；run 与 stoppedResources 必须一真一 null。
type killTargetAllocatedWire struct {
	Kind             KillTargetKind    `json:"kind"`
	Storage          ManagedStorage    `json:"storage"`
	Run              *CurrentRun       `json:"run"`
	StoppedResources *StoppedResources `json:"stoppedResources"`
}

// KillingTarget 是 killing 的来源证据。
//
// 它按来源保留唯一可证明的目标，不允许用一堆可选字段同时表示 candidate 与 live run；resource 已
// deleted/absent 后不得继续把旧字段当作 live ownership。
type KillingTarget struct {
	// Kind 决定其余字段是否有效。
	Kind KillTargetKind
	// Candidate 只在 Kind 为 candidate 时存在。
	Candidate *CandidateAttempt
	// Storage 只在 Kind 为 allocated 时存在。
	Storage *ManagedStorage
	// Run 是 allocated 且仍在运行时的目标；与 StoppedResources 互斥。
	Run *CurrentRun
	// StoppedResources 是 allocated 且已停止时的目标；与 Run 互斥。
	StoppedResources *StoppedResources
}

// MarshalJSON 输出字段顺序固定的 kill 目标。
func (t KillingTarget) MarshalJSON() ([]byte, error) {
	switch t.Kind {
	case KillTargetUnallocated:
		if t.Candidate != nil || t.Storage != nil || t.Run != nil || t.StoppedResources != nil {
			return nil, errors.New("session: unallocated kill target carries evidence")
		}
		return json.Marshal(killTargetUnallocatedWire{Kind: t.Kind})
	case KillTargetCandidate:
		if t.Candidate == nil || t.Storage != nil || t.Run != nil || t.StoppedResources != nil {
			return nil, errors.New("session: candidate kill target is inconsistent")
		}
		return json.Marshal(killTargetCandidateWire{Kind: t.Kind, Candidate: *t.Candidate})
	case KillTargetAllocated:
		if t.Storage == nil || t.Candidate != nil {
			return nil, errors.New("session: allocated kill target is inconsistent")
		}
		if (t.Run == nil) == (t.StoppedResources == nil) {
			return nil, errors.New("session: allocated kill target must carry exactly one of run or stoppedResources")
		}
		return json.Marshal(killTargetAllocatedWire{
			Kind: t.Kind, Storage: *t.Storage, Run: t.Run, StoppedResources: t.StoppedResources,
		})
	default:
		return nil, fmt.Errorf("session: unknown kill target kind %q", t.Kind)
	}
}

// UnmarshalJSON 严格解析 kill 目标，拒绝与 kind 不符的字段组合。
func (t *KillingTarget) UnmarshalJSON(data []byte) error {
	var probe struct {
		Kind KillTargetKind `json:"kind"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return err
	}
	switch probe.Kind {
	case KillTargetUnallocated:
		var wire killTargetUnallocatedWire
		if err := storage.DecodeStrictJSON(data, &wire); err != nil {
			return err
		}
		*t = KillingTarget{Kind: wire.Kind}
		return nil
	case KillTargetCandidate:
		var wire killTargetCandidateWire
		if err := storage.DecodeStrictJSON(data, &wire); err != nil {
			return err
		}
		candidate := wire.Candidate
		*t = KillingTarget{Kind: wire.Kind, Candidate: &candidate}
		return nil
	case KillTargetAllocated:
		var wire killTargetAllocatedWire
		if err := storage.DecodeStrictJSON(data, &wire); err != nil {
			return err
		}
		storageCopy := wire.Storage
		*t = KillingTarget{Kind: wire.Kind, Storage: &storageCopy, Run: wire.Run, StoppedResources: wire.StoppedResources}
		if (wire.Run == nil) == (wire.StoppedResources == nil) {
			return errors.New("session: allocated kill target must carry exactly one of run or stoppedResources")
		}
		return nil
	default:
		return fmt.Errorf("session: unknown kill target kind %q", probe.Kind)
	}
}
