// Package status 定义 session 命令共用的公开状态投影（`session.new/start/stop/status/list`）。
//
// 它只把已校验的 durable state 投影成稳定的 JSON/text 形状：字段顺序、null 与空数组的表示、
// 各 lifecycle 只公开哪些 durable 字段。它不读取状态文件、不探测 Whistle，也不决定 changed/
// recovered 语义——那些属于各个用例。
//
// 为什么单独成包：`session new/start/stop` 返回的 `data.session` 与 `session status` 的
// `data`、`session list` 的每个 item 必须是同一个 `SessionStatusItem` 形状，否则 Agent 要为同一个
// 概念处理多套字段。把投影集中在这里，新增 lifecycle 只要补一个 FromX 构造函数。
package status

import (
	"w2x/internal/protocol"
	"w2x/internal/session"
)

// Data 是 `session new/start/stop` 共用的成功 data。
//
// 四个字段就是契约里统一的 lifecycle outcome：发生 lifecycle/recovery write 时 Changed 为 true，
// 收敛了前一次中断操作时 Recovered 为 true，PreviousLifecycle 是收敛前的 lifecycle。
type Data struct {
	// Changed 表示本次调用是否写入了新的 lifecycle 事实。
	Changed bool `json:"changed"`
	// Recovered 表示本次调用收敛了上一次中断的操作。
	Recovered bool `json:"recovered"`
	// PreviousLifecycle 是收敛/操作前的 lifecycle；没有旧状态时为 null。
	PreviousLifecycle *string `json:"previousLifecycle"`
	// Session 是本次结果的状态投影。
	Session Item `json:"session"`
}

// Item 是 `SessionStatusItem`：身份 + lifecycle 专属 durable 投影 + health + 注解。
//
// Durable 与 Health 是判别 union：running 用 RunningDurable/RunningHealth，stopped 用
// StoppedDurable/NotProbedHealth。用具体类型而不是一个堆满可选字段的大对象，避免 Agent 从缺失
// 字段猜 lifecycle。
type Item struct {
	// Session 是不可变身份与 lifecycle。
	Session Header `json:"session"`
	// Durable 是 lifecycle 专属的持久化状态投影。
	Durable any `json:"durable"`
	// Health 是本次观察到的健康事实。
	Health any `json:"health"`
	// Warnings 是该 Session 的非致命诊断。
	Warnings []protocol.Warning `json:"warnings"`
	// Hints 是给 Agent 的下一步建议。
	Hints []protocol.Hint `json:"hints"`
}

// Header 是不可变的 Session 身份。
type Header struct {
	// ID 是不可变 UUID。
	ID string `json:"id"`
	// Name 是 user-facing alias。
	Name string `json:"name"`
	// Kind 固定为 managed。
	Kind string `json:"kind"`
	// Lifecycle 是 durable lifecycle status。
	Lifecycle string `json:"lifecycle"`
	// CreatedAt 是首次落盘时间。
	CreatedAt string `json:"createdAt"`
}

// Attachments 是 workspace 绑定投影的 verified 分支。
//
// 绑定数量超过正常上限时改用 AttachmentsLimitExceeded；存在未收敛的 attachment 事务时改用
// AttachmentsRecoveryRequired。因此 Durable 里对应字段是 any。
type Attachments struct {
	// Status 固定为 verified。
	Status string `json:"status"`
	// Count 是绑定数量。
	Count int `json:"count"`
	// Workspaces 是绑定的 workspace 投影。
	Workspaces []Workspace `json:"workspaces"`
}

// AttachmentsRecoveryRequired 是 attachment 事务尚未收敛时的投影分支。
//
// 只读查询不 reconcile：它如实报告“当前无法证明绑定的一致状态”，不返回 count/path，避免 Agent
// 把半个事务当成已验证事实。
type AttachmentsRecoveryRequired struct {
	// Status 固定为 recovery-required。
	Status string `json:"status"`
	// Reason 是稳定原因：pending-transaction 或 snapshot-unstable。
	Reason string `json:"reason"`
}

// Workspace 是一个 workspace 绑定的公开字段。
type Workspace struct {
	// Path 是绝对 workspace 路径。
	Path string `json:"path"`
	// AttachedAt 是绑定时间。
	AttachedAt string `json:"attachedAt"`
}

// RunningDurable 是 running 状态的 durable 投影。
//
// 不包含 nonce、API PID、birth token、candidate/config 路径或插件安装路径。
type RunningDurable struct {
	// Revision 是已发布的 durable revision。
	Revision int `json:"revision"`
	// StatePath 是 state 文件绝对路径。
	StatePath string `json:"statePath"`
	// LaunchIntent 是冻结的启动意图。
	LaunchIntent session.LaunchIntent `json:"launchIntent"`
	// Attachments 是 workspace 绑定投影（Attachments 或 AttachmentsLimitExceeded）。
	Attachments any `json:"attachments"`
	// Profiles 是创建快照的文件身份，不读取当前文件；无注入时省略。
	Profiles []session.ProfileInfo `json:"profiles,omitempty"`
	// Storage 是逻辑存储名。
	Storage string `json:"storage"`
	// CurrentRun 是已验证的运行快照。
	CurrentRun RunSnapshot `json:"currentRun"`
	// Recording 是 open Round 的安全投影；没有进行中的 Round 时为 null。
	Recording *Recording `json:"recording"`
	// CreationCommit 是 initial `session new` 收尾阶段的 marker；完成时为 null。
	CreationCommit *CreationCommit `json:"creationCommit"`
}

// Recording 是 open Round 的公开投影。
//
// 只公开 safe Round ID、Record name 与 phase：routing generation、Collector identity、checkpoint 与
// 所有权证据都是内部事实，公开它们只会让 Agent 误以为可以据此推断采集进度。
type Recording struct {
	// RoundID 是 Round 的不可变 UUID。
	RoundID string `json:"roundId"`
	// RecordName 是所属 Record name。
	RecordName string `json:"recordName"`
	// Phase 是当前 open phase：registering/active/completing/aborting。
	Phase string `json:"phase"`
}

// RecordingOf 把 durable Round 指针投影成公开形状；nil 时返回 nil。
func RecordingOf(round *session.ActiveRound) *Recording {
	if round == nil {
		return nil
	}
	return &Recording{RoundID: round.RoundID, RecordName: round.RecordName, Phase: string(round.Phase)}
}

// CreationCommit 是 initial `session new` 收尾 marker 的公开投影。
//
// 它只公开所需的最小事实：哪个 operation、处于哪个 phase、绑定落在哪个 workspace 根。不暴露
// bindingId、workspaceHash 或内部事务细节。
type CreationCommit struct {
	// OperationID 是本次创建 operation。
	OperationID string `json:"operationId"`
	// Phase 是 auto-attach-pending 或 attachment-verified-name-pending。
	Phase string `json:"phase"`
	// Workspace 是冻结的绑定根。
	Workspace CreationCommitWorkspace `json:"workspace"`
}

// CreationCommitWorkspace 是 marker 指向的 workspace 根。
type CreationCommitWorkspace struct {
	// Path 是 canonical binding root。
	Path string `json:"path"`
}

// CreationCommitOf 把 durable marker 投影成公开形状；nil 时返回 nil。
func CreationCommitOf(commit *session.CreationCommit) *CreationCommit {
	if commit == nil {
		return nil
	}
	return &CreationCommit{
		OperationID: commit.OperationID,
		Phase:       commit.Phase,
		Workspace:   CreationCommitWorkspace{Path: commit.AutoAttachPlan.BindingRoot},
	}
}

// StoppedDurable 是 stopped 状态的 durable 投影。
//
// stopped 不保留 live nonce/PID，因此这里只有不可变 storage 意图、冻结的启动意图与上次运行摘要。
type StoppedDurable struct {
	// Revision 是已发布的 durable revision。
	Revision int `json:"revision"`
	// StatePath 是 state 文件绝对路径。
	StatePath string `json:"statePath"`
	// LaunchIntent 是冻结的启动意图；下一次 start 继续使用。
	LaunchIntent session.LaunchIntent `json:"launchIntent"`
	// Attachments 是 workspace 绑定投影（Attachments 或 AttachmentsLimitExceeded）。
	Attachments any `json:"attachments"`
	// Profiles 是创建快照的文件身份，不读取当前文件；无注入时省略。
	Profiles []session.ProfileInfo `json:"profiles,omitempty"`
	// Storage 是 Whistle logical storage（storage 目录不被 stop 删除）。
	Storage string `json:"storage"`
	// LastRun 是上一次运行的摘要。
	LastRun LastRunSnapshot `json:"lastRun"`
}

// RunSnapshot 是已验证的运行快照。
type RunSnapshot struct {
	// Storage 是 logical storage。
	Storage string `json:"storage"`
	// BindHost 固定为 0.0.0.0。
	BindHost string `json:"bindHost"`
	// Port 是实际监听端口。
	Port int `json:"port"`
	// WhistleVersion 是已验证版本。
	WhistleVersion string `json:"whistleVersion"`
	// LanURLs 是当时的局域网代理地址。
	LanURLs []string `json:"lanUrls"`
	// StartedAt 是 preflight 通过时间。
	StartedAt string `json:"startedAt"`
}

// LastRunSnapshot 是 stopped 状态公开的上次运行摘要。
//
// 它刻意不含 incarnationId：那是内部运行代次，Agent 只需要端口、版本与地址来重新配置设备代理。
type LastRunSnapshot struct {
	// Storage 是 logical storage。
	Storage string `json:"storage"`
	// WhistleVersion 是上次运行版本。
	WhistleVersion string `json:"whistleVersion"`
	// BindHost 是上次监听地址。
	BindHost string `json:"bindHost"`
	// Port 是上次监听端口。
	Port int `json:"port"`
	// LanURLs 是上次观察到的局域网代理地址。
	LanURLs []string `json:"lanUrls"`
	// StartedAt 是上次启动时间。
	StartedAt string `json:"startedAt"`
	// StoppedAt 是本次停止时间。
	StoppedAt string `json:"stoppedAt"`
}

// RunningHealth 是 running Session 的 healthy 健康投影。
//
// `session new/start/stop` 发布 healthy/full（刚完成 preflight 或 ensure-running 探测），
// `session list` 发布 healthy/summary；它是本次观察结果，不是永久网络事实，也不承诺设备链路已连通。
type RunningHealth struct {
	// Status 固定为 healthy。
	Status string `json:"status"`
	// ProbeScope 是本次探测范围：summary 或 full。
	ProbeScope string `json:"probeScope"`
	// ObservedAt 是本次观察时间。
	ObservedAt string `json:"observedAt"`
	// Version 是观察到的 Whistle 版本。
	Version string `json:"version"`
	// BindHost 是观察到的监听地址。
	BindHost string `json:"bindHost"`
	// Port 是观察到的监听端口。
	Port int `json:"port"`
	// LanURLs 是观察到的局域网地址。
	LanURLs []string `json:"lanUrls"`
}

// NotProbedHealth 是非 running lifecycle 的固定健康投影。
type NotProbedHealth struct {
	// Status 固定为 not-probed。
	Status string `json:"status"`
	// ProbeScope 固定为 none。
	ProbeScope string `json:"probeScope"`
}

// HealthyRunning 构造“本次刚完成 full probe”的 health。
func HealthyRunning(observedAt, version, bindHost string, port int, lanURLs []string) RunningHealth {
	return RunningHealth{
		Status:     "healthy",
		ProbeScope: "full",
		ObservedAt: observedAt,
		Version:    version,
		BindHost:   bindHost,
		Port:       port,
		LanURLs:    NonNilStrings(lanURLs),
	}
}

// NotProbed 构造非 running 的固定 health。
func NotProbed() NotProbedHealth {
	return NotProbedHealth{Status: "not-probed", ProbeScope: "none"}
}

// Previous 把可空 lifecycle 投影成 JSON 可用的可空字符串。
func Previous(lifecycle *session.Status) *string {
	if lifecycle == nil {
		return nil
	}
	value := string(*lifecycle)
	return &value
}

// FromRunning 构造 running 状态的 Item。
func FromRunning(
	state *session.RunningState,
	statePath string,
	health RunningHealth,
	warnings []protocol.Warning,
	hints []protocol.Hint,
) Item {
	meta := state.Identity()
	run := state.CurrentRun
	return Item{
		Session: Header{
			ID:        meta.ID,
			Name:      meta.Name,
			Kind:      meta.Kind,
			Lifecycle: string(state.Lifecycle()),
			CreatedAt: meta.CreatedAt,
		},
		Durable: RunningDurable{
			Revision:       meta.Revision,
			StatePath:      statePath,
			LaunchIntent:   meta.LaunchIntent,
			Profiles:       append([]session.ProfileInfo(nil), meta.Profiles...),
			Attachments:    AttachmentsFromMeta(meta),
			Storage:        state.Storage.LogicalStorage,
			CurrentRun:     runSnapshotOf(run),
			Recording:      RecordingOf(state.ActiveRound),
			CreationCommit: CreationCommitOf(state.CreationCommit),
		},
		Health:   health,
		Warnings: NonNilWarnings(warnings),
		Hints:    NonNilHints(hints),
	}
}

// FromStopped 构造 stopped 状态的 Item。
func FromStopped(
	state *session.StoppedState,
	statePath string,
	warnings []protocol.Warning,
	hints []protocol.Hint,
) Item {
	meta := state.Identity()
	last := state.LastRun
	return Item{
		Session: Header{
			ID:        meta.ID,
			Name:      meta.Name,
			Kind:      meta.Kind,
			Lifecycle: string(state.Lifecycle()),
			CreatedAt: meta.CreatedAt,
		},
		Durable: StoppedDurable{
			Revision:     meta.Revision,
			StatePath:    statePath,
			LaunchIntent: meta.LaunchIntent,
			Profiles:     append([]session.ProfileInfo(nil), meta.Profiles...),
			Attachments:  AttachmentsFromMeta(meta),
			Storage:      state.Storage.LogicalStorage,
			LastRun:      lastRunSnapshotOf(last),
		},
		Health:   NotProbed(),
		Warnings: NonNilWarnings(warnings),
		Hints:    NonNilHints(hints),
	}
}

// WithAttachments 返回把 durable 的 attachment 字段替换为给定投影的副本。
//
// 它让只读查询能在“本轮观察到 pending 事务”时把已经构造好的 item 降级为 recovery-required，
// 而不复制每个 lifecycle variant 的投影逻辑。未知 variant 原样返回。
func WithAttachments(item Item, attachments any) Item {
	switch durable := item.Durable.(type) {
	case RunningDurable:
		durable.Attachments = attachments
		item.Durable = durable
	case StoppedDurable:
		durable.Attachments = attachments
		item.Durable = durable
	case CreatingDurable:
		durable.Attachments = attachments
		item.Durable = durable
	case StartingDurable:
		durable.Attachments = attachments
		item.Durable = durable
	case StoppingDurable:
		durable.Attachments = attachments
		item.Durable = durable
	case KillingDurable:
		durable.Attachments = attachments
		item.Durable = durable
	case RecoveryDurable:
		durable.Attachments = attachments
		item.Durable = durable
	}
	return item
}

// AttachmentsFromMeta 把 durable attachment 反向索引投影成公开形状。
//
// 超过正常上限（session.MaxAttachments）时只返回精确数量：返回被截断的路径列表会让 Agent 以为
// 那就是全部绑定。超过硬上限的 state 在解码阶段就已被拒绝，因此这里不会看到那种输入。
func AttachmentsFromMeta(meta *session.Meta) any {
	if len(meta.Attachments) > session.MaxAttachments {
		return AttachmentsLimitExceeded{Status: "limit-exceeded", Count: len(meta.Attachments)}
	}
	workspaces := make([]Workspace, 0, len(meta.Attachments))
	for _, attachment := range meta.Attachments {
		workspaces = append(workspaces, Workspace{
			Path:       attachment.WorkspacePath,
			AttachedAt: attachment.AttachedAt,
		})
	}
	return Attachments{Status: "verified", Count: len(meta.Attachments), Workspaces: workspaces}
}

// NonNilStrings 把 nil 切片投影成空数组，保证 JSON 形状稳定。
func NonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// NonNilWarnings 把 nil 切片投影成空数组。
func NonNilWarnings(warnings []protocol.Warning) []protocol.Warning {
	if warnings == nil {
		return []protocol.Warning{}
	}
	return warnings
}

// NonNilHints 把 nil 切片投影成空数组。
func NonNilHints(hints []protocol.Hint) []protocol.Hint {
	if hints == nil {
		return []protocol.Hint{}
	}
	return hints
}
