package status

import (
	"w2x/internal/protocol"
	"w2x/internal/session"
)

// 本文件把其余 lifecycle 投影进同一个 `SessionStatusItem`。
//
// `session new/start/stop` 只产出 running/stopped，但 `status`/`list` 必须能表达全部 7 个 lifecycle。
// 形状规则与已有两种一致：`durable` 只公开该 lifecycle 真实拥有的证据，凡是不成立的事实就不出现，
// 不用“大对象 + 可选字段”让 Agent 从缺失字段猜 lifecycle。

// 初始化与操作投影中公开的 operation kind，与 durable state 的 kind 值一致。
const (
	// OperationNew 表示 `session.new` 的创建操作。
	OperationNew = "new"
	// OperationStart 表示 stopped→running 的启动操作。
	OperationStart = "start"
	// OperationStop 表示停止操作。
	OperationStop = "stop"
	// OperationKill 表示永久删除操作。
	OperationKill = "kill"
)

// CreatingDurable 是 creating 状态的 durable 投影。
//
// reserved 阶段还没有 storage/candidate；进入 candidate 阶段后才公开 logical storage 与计划端口。
type CreatingDurable struct {
	// Revision 是已发布的 durable revision。
	Revision int `json:"revision"`
	// StatePath 是 state 文件绝对路径。
	StatePath string `json:"statePath"`
	// LaunchIntent 是冻结的启动意图。
	LaunchIntent session.LaunchIntent `json:"launchIntent"`
	// Attachments 是 workspace 绑定投影。
	Attachments any `json:"attachments"`
	// Profiles 是创建快照的文件身份，不读取当前文件；无注入时省略。
	Profiles []session.ProfileInfo `json:"profiles,omitempty"`
	// Initialization 是创建阶段投影。
	Initialization InitializationProjection `json:"initialization"`
}

// InitializationProjection 按 stage 判别：reserved 只有 stage。
type InitializationProjection struct {
	// Stage 是创建阶段。
	Stage string `json:"stage"`
	// Storage 是 candidate 已落盘后的 logical storage。
	Storage string `json:"storage,omitempty"`
	// Candidate 是已 durable planned 的候选投影。
	Candidate *CandidateProjection `json:"candidate,omitempty"`
}

// CandidateProjection 是启动候选的公开字段。
//
// 不含 nonce、PID、config/metadata/candidate 路径。
type CandidateProjection struct {
	// Storage 是 candidate 的 logical storage。
	Storage string `json:"storage"`
	// BindHost 固定为 0.0.0.0。
	BindHost string `json:"bindHost"`
	// Port 是计划使用的端口（尚不表示已监听）。
	Port int `json:"port"`
	// PreparedAt 是计划落盘时间。
	PreparedAt string `json:"preparedAt"`
}

// OperationProjection 是 lifecycle 操作的公开字段。
type OperationProjection struct {
	// Kind 是 new/start/stop/kill。
	Kind string `json:"kind"`
	// OperationID 是该操作的稳定 ID。
	OperationID string `json:"operationId"`
	// Stage 是该操作当前的 durable 阶段。
	Stage string `json:"stage"`
	// TargetRun 只在 stop 操作上出现，是停止目标快照。
	TargetRun *RunSnapshot `json:"targetRun,omitempty"`
	// Target 只在 kill 操作上出现，是目标证据种类。
	Target *KillTargetProjection `json:"target,omitempty"`
	// Resources 只在 kill 操作上出现，是各资源类别的清理进度。
	Resources *session.KillResources `json:"resources,omitempty"`
}

// KillTargetProjection 只公开 kill 目标的证据种类，不公开路径。
type KillTargetProjection struct {
	// Kind 是 unallocated/candidate/allocated。
	Kind string `json:"kind"`
}

// StartingDurable 是 starting 状态的 durable 投影。
type StartingDurable struct {
	// Revision 是已发布的 durable revision。
	Revision int `json:"revision"`
	// StatePath 是 state 文件绝对路径。
	StatePath string `json:"statePath"`
	// LaunchIntent 是冻结的启动意图。
	LaunchIntent session.LaunchIntent `json:"launchIntent"`
	// Attachments 是 workspace 绑定投影。
	Attachments any `json:"attachments"`
	// Profiles 是创建快照的文件身份，不读取当前文件；无注入时省略。
	Profiles []session.ProfileInfo `json:"profiles,omitempty"`
	// Storage 是本次无法变的 logical storage。
	Storage string `json:"storage"`
	// LastRun 是上一次运行摘要。
	LastRun LastRunSnapshot `json:"lastRun"`
	// Operation 是本次启动操作。
	Operation OperationProjection `json:"operation"`
	// Candidate 是本次启动候选。
	Candidate CandidateProjection `json:"candidate"`
}

// StoppingDurable 是 stopping 状态的 durable 投影。
type StoppingDurable struct {
	// Revision 是已发布的 durable revision。
	Revision int `json:"revision"`
	// StatePath 是 state 文件绝对路径。
	StatePath string `json:"statePath"`
	// LaunchIntent 是冻结的启动意图。
	LaunchIntent session.LaunchIntent `json:"launchIntent"`
	// Attachments 是 workspace 绑定投影。
	Attachments any `json:"attachments"`
	// Profiles 是创建快照的文件身份，不读取当前文件；无注入时省略。
	Profiles []session.ProfileInfo `json:"profiles,omitempty"`
	// Storage 是本次无法变的 logical storage。
	Storage string `json:"storage"`
	// Operation 是本次停止操作与目标快照。
	Operation OperationProjection `json:"operation"`
}

// KillingDurable 是 killing 状态的 durable 投影。
type KillingDurable struct {
	// Revision 是已发布的 durable revision。
	Revision int `json:"revision"`
	// StatePath 是 state 文件绝对路径。
	StatePath string `json:"statePath"`
	// LaunchIntent 是冻结的启动意图。
	LaunchIntent session.LaunchIntent `json:"launchIntent"`
	// Attachments 是 workspace 绑定投影。
	Attachments any `json:"attachments"`
	// Profiles 是创建快照的文件身份，不读取当前文件；无注入时省略。
	Profiles []session.ProfileInfo `json:"profiles,omitempty"`
	// Operation 是本次 kill 操作与资源进度。
	Operation OperationProjection `json:"operation"`
}

// RecoveryDurable 是 needs-recovery 状态的 durable 投影。
type RecoveryDurable struct {
	// Revision 是已发布的 durable revision。
	Revision int `json:"revision"`
	// StatePath 是 state 文件绝对路径。
	StatePath string `json:"statePath"`
	// LaunchIntent 是冻结的启动意图。
	LaunchIntent session.LaunchIntent `json:"launchIntent"`
	// Attachments 是 workspace 绑定投影。
	Attachments any `json:"attachments"`
	// Profiles 是创建快照的文件身份，不读取当前文件；无注入时省略。
	Profiles []session.ProfileInfo `json:"profiles,omitempty"`
	// Recovery 是恢复投影。
	Recovery RecoveryProjection `json:"recovery"`
}

// RecoveryProjection 只公开 safe stage、checkpoint code 与 residual 类别。
type RecoveryProjection struct {
	// Origin 是 new/start/stop。
	Origin string `json:"origin"`
	// Stage 是中断时的阶段。
	Stage string `json:"stage"`
	// Residuals 是有界残留类别。
	Residuals []ResidualProjection `json:"residuals"`
}

// ResidualProjection 是一条残留的公开字段。
type ResidualProjection struct {
	// Kind 是残留类别。
	Kind string `json:"kind"`
	// ReasonCode 是保留原因。
	ReasonCode string `json:"reasonCode"`
}

// AttachmentsLimitExceeded 是 attachment 数量超过正常上限时的投影。
//
// 只返回精确数量，不返回被截断的路径预览：截断的列表会让 Agent 以为那就是全部绑定。
type AttachmentsLimitExceeded struct {
	// Status 固定为 limit-exceeded。
	Status string `json:"status"`
	// Count 是实际绑定数量。
	Count int `json:"count"`
}

// FromCreating 构造 creating 状态的 Item。
func FromCreating(state *session.CreatingState, statePath string, warnings []protocol.Warning, hints []protocol.Hint) Item {
	meta := state.Identity()
	initialization := InitializationProjection{Stage: string(state.Stage)}
	if state.Stage != session.StageReserved && state.Candidate != nil {
		initialization.Storage = state.Candidate.Plan.Storage
		candidate := CandidateProjection{
			Storage:    state.Candidate.Plan.Storage,
			BindHost:   session.BindHost,
			Port:       state.Candidate.Plan.Port,
			PreparedAt: state.Candidate.PreparedAt,
		}
		initialization.Candidate = &candidate
	}
	return Item{
		Session: headerOf(meta, state.Lifecycle()),
		Durable: CreatingDurable{
			Revision:       meta.Revision,
			StatePath:      statePath,
			LaunchIntent:   meta.LaunchIntent,
			Profiles:       append([]session.ProfileInfo(nil), meta.Profiles...),
			Attachments:    AttachmentsFromMeta(meta),
			Initialization: initialization,
		},
		Health:   NotProbed(),
		Warnings: NonNilWarnings(warnings),
		Hints:    NonNilHints(hints),
	}
}

// FromStarting 构造 starting 状态的 Item。
func FromStarting(state *session.StartingState, statePath string, warnings []protocol.Warning, hints []protocol.Hint) Item {
	meta := state.Identity()
	return Item{
		Session: headerOf(meta, state.Lifecycle()),
		Durable: StartingDurable{
			Revision:     meta.Revision,
			StatePath:    statePath,
			LaunchIntent: meta.LaunchIntent,
			Profiles:     append([]session.ProfileInfo(nil), meta.Profiles...),
			Attachments:  AttachmentsFromMeta(meta),
			Storage:      state.Storage.LogicalStorage,
			LastRun:      lastRunSnapshotOf(state.LastRun),
			Operation: OperationProjection{
				Kind:        OperationStart,
				OperationID: state.Operation.OperationID,
				Stage:       string(state.Operation.Stage),
			},
			Candidate: CandidateProjection{
				Storage:    state.Candidate.Plan.Storage,
				BindHost:   session.BindHost,
				Port:       state.Candidate.Plan.Port,
				PreparedAt: state.Candidate.PreparedAt,
			},
		},
		Health:   NotProbed(),
		Warnings: NonNilWarnings(warnings),
		Hints:    NonNilHints(hints),
	}
}

// FromStopping 构造 stopping 状态的 Item。
func FromStopping(state *session.StoppingState, statePath string, warnings []protocol.Warning, hints []protocol.Hint) Item {
	meta := state.Identity()
	targetRun := runSnapshotOf(state.Operation.TargetRun)
	return Item{
		Session: headerOf(meta, state.Lifecycle()),
		Durable: StoppingDurable{
			Revision:     meta.Revision,
			StatePath:    statePath,
			LaunchIntent: meta.LaunchIntent,
			Profiles:     append([]session.ProfileInfo(nil), meta.Profiles...),
			Attachments:  AttachmentsFromMeta(meta),
			Storage:      state.Storage.LogicalStorage,
			Operation: OperationProjection{
				Kind:        OperationStop,
				OperationID: state.Operation.OperationID,
				Stage:       string(state.Operation.Stage),
				TargetRun:   &targetRun,
			},
		},
		Health:   NotProbed(),
		Warnings: NonNilWarnings(warnings),
		Hints:    NonNilHints(hints),
	}
}

// FromKilling 构造 killing 状态的 Item。
func FromKilling(state *session.KillingState, statePath string, warnings []protocol.Warning, hints []protocol.Hint) Item {
	meta := state.Identity()
	resources := state.Operation.Resources
	return Item{
		Session: headerOf(meta, state.Lifecycle()),
		Durable: KillingDurable{
			Revision:     meta.Revision,
			StatePath:    statePath,
			LaunchIntent: meta.LaunchIntent,
			Profiles:     append([]session.ProfileInfo(nil), meta.Profiles...),
			Attachments:  AttachmentsFromMeta(meta),
			Operation: OperationProjection{
				Kind:        OperationKill,
				OperationID: state.Operation.OperationID,
				Stage:       string(state.Operation.Stage),
				Target:      &KillTargetProjection{Kind: string(state.Operation.Target.Kind)},
				Resources:   &resources,
			},
		},
		Health:   NotProbed(),
		Warnings: NonNilWarnings(warnings),
		Hints:    NonNilHints(hints),
	}
}

// FromRecovering 构造 needs-recovery 状态的 Item。
//
// 三个 origin 各自只公开自己的 stage：new 用创建阶段，start/stop 用各自 operation 阶段。
func FromRecovering(state session.State, statePath string, warnings []protocol.Warning, hints []protocol.Hint) Item {
	meta := state.Identity()
	var recovery RecoveryProjection
	switch typed := state.(type) {
	case *session.RecoveringNewState:
		recovery = RecoveryProjection{
			Origin:    string(typed.Origin),
			Stage:     string(typed.Stage),
			Residuals: residualProjections(typed.Residuals),
		}
	case *session.RecoveringStartState:
		recovery = RecoveryProjection{
			Origin:    string(typed.Origin),
			Stage:     string(typed.Operation.Stage),
			Residuals: residualProjections(typed.Residuals),
		}
	case *session.RecoveringStopState:
		recovery = RecoveryProjection{
			Origin:    string(typed.Origin),
			Stage:     string(typed.Operation.Stage),
			Residuals: residualProjections(typed.Residuals),
		}
	}
	return Item{
		Session: headerOf(meta, state.Lifecycle()),
		Durable: RecoveryDurable{
			Revision:     meta.Revision,
			StatePath:    statePath,
			LaunchIntent: meta.LaunchIntent,
			Profiles:     append([]session.ProfileInfo(nil), meta.Profiles...),
			Attachments:  AttachmentsFromMeta(meta),
			Recovery:     recovery,
		},
		Health:   NotProbed(),
		Warnings: NonNilWarnings(warnings),
		Hints:    NonNilHints(hints),
	}
}

// FromRunningHealth 构造 running 的 Item，并使用调用方给出的健康投影。
//
// `session new/start/stop` 继续使用 FromRunning（healthy/full）；status/list 用本函数发布
// unreachable/timeout/identity-mismatch/drifted，不把查询失败伪装成 durable lifecycle 变化。
func FromRunningHealth(
	state *session.RunningState,
	statePath string,
	health any,
	warnings []protocol.Warning,
	hints []protocol.Hint,
) Item {
	item := FromRunning(state, statePath, HealthyRunning(
		state.CurrentRun.Proxy.ObservedAt,
		state.CurrentRun.WhistleVersion,
		state.CurrentRun.Proxy.BindHost,
		state.CurrentRun.Proxy.Port,
		state.CurrentRun.Proxy.LanURLs,
	), warnings, hints)
	item.Health = health
	return item
}

// FromStoppedQuery 构造 stopped 的 Item，并保留调用方给出的注解。
func FromStoppedQuery(
	state *session.StoppedState,
	statePath string,
	warnings []protocol.Warning,
	hints []protocol.Hint,
) Item {
	return FromStopped(state, statePath, warnings, hints)
}

// headerOf 构造不可变身份投影。
func headerOf(meta *session.Meta, lifecycle session.Status) Header {
	return Header{
		ID:        meta.ID,
		Name:      meta.Name,
		Kind:      meta.Kind,
		Lifecycle: string(lifecycle),
		CreatedAt: meta.CreatedAt,
	}
}

// runSnapshotOf 把 CurrentRun 投影成公开运行快照。
func runSnapshotOf(run session.CurrentRun) RunSnapshot {
	return RunSnapshot{
		Storage:        run.Storage.LogicalStorage,
		BindHost:       run.Proxy.BindHost,
		Port:           run.Proxy.Port,
		WhistleVersion: run.WhistleVersion,
		LanURLs:        NonNilStrings(run.Proxy.LanURLs),
		StartedAt:      run.StartedAt,
	}
}

// lastRunSnapshotOf 把 LastRun 投影成公开的上次运行摘要。
func lastRunSnapshotOf(last session.LastRun) LastRunSnapshot {
	return LastRunSnapshot{
		Storage:        last.Storage,
		WhistleVersion: last.WhistleVersion,
		BindHost:       last.BindHost,
		Port:           last.Port,
		LanURLs:        NonNilStrings(last.LanURLs),
		StartedAt:      last.StartedAt,
		StoppedAt:      last.StoppedAt,
	}
}

// residualProjections 把残留投影成只含 kind/reasonCode 的公开列表。
func residualProjections(residuals []session.Residual) []ResidualProjection {
	out := make([]ResidualProjection, 0, len(residuals))
	for _, residual := range residuals {
		out = append(out, ResidualProjection{Kind: string(residual.Kind), ReasonCode: residual.ReasonCode})
	}
	return out
}
