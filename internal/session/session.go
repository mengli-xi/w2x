// Package session 定义 Session 的持久状态模型、状态仓库与目标解析。
//
// 职责边界：
//   - 定义 `<HOME>/.w2x/go-v1/sessions/<uuid>/session.json` 与 `names/<name>.json` 的精确 schema、
//     严格编解码、domain cap、允许的 lifecycle 迁移、revision CAS 写入、list 枚举；
//   - 定义“显式 positional > W2X_SESSION > 最近 workspace attachment”的目标解析，以及它需要的窄端口。
//
// 不负责：
//   - 任何 `w2x session ...` 命令与 CLI 装配（后续包实现）；
//   - Whistle 进程、控制 API、端口分配与启动/停止副作用；
//   - attachment journal、workspace 绑定写入、kill receipt 存储、Round 设计、Rules/Values。
//
// 包内不读取环境变量（目标解析通过注入的 lookup）、不读取系统时间（通过注入的 Clock）；
// 状态根只来自 internal/storage 的 go-v1 布局。
package session

import (
	"crypto/rand"
	"encoding/hex"
	"time"
)

const (
	// StateSchemaVersion 是 `sessions/<uuid>/session.json` 当前写出的 schema 版本。
	//
	// v4 增加完整创建快照引用；已交付 v1（两个检查点形状）/v2 与开发 v3 只在 reader 内存升级，
	// 不改写原文件。写出一律是当前版本，见 state_codec.go。
	StateSchemaVersion = 4

	// StateSchemaVersionV3 是仅记录 profile 摘要的开发版本，缺少完整快照时只能显式恢复。
	StateSchemaVersionV3 = 3

	// StateSchemaVersionV2 是增加 profile 来源之前的已交付状态。
	StateSchemaVersionV2 = 2

	// StateSchemaVersionV1 是检查点 1（提交 1054aac）交付的 state 版本。
	//
	// 它只作为 reader 的兼容入口存在：任何写入都使用 StateSchemaVersion，不做降级。
	StateSchemaVersionV1 = 1

	// NameIndexSchemaVersion 是 `names/<name>.json` 的 schema 版本。
	//
	// 它不随 Session state 升版：检查点 2 没有改变 name 记录的结构，跟着升会让“版本号相同”变成
	// 一次没有事实依据的声明。
	NameIndexSchemaVersion = 1

	// KindManaged 是所有 Session 固定的 kind；w2x 只管理 w2x 自己创建的 managed Whistle。
	KindManaged = "managed"

	// IdentityKey 是 Whistle 配置里保存 identity nonce 的固定 key。
	//
	// nonce 的“保存方式”随运行身份一起被冻结：stop/kill 之后要靠同一 key 从 Whistle 配置里读回 nonce，
	// 才能证明当前 listener 属于本次 run。
	IdentityKey = "w2x.identity"

	// BindHost 是 Whistle 代理监听的固定 host。
	BindHost = "0.0.0.0"

	// DefaultRequestCacheSize 是 `--req-cache-size` 的默认值。
	DefaultRequestCacheSize = 3000
	// MinRequestCacheSize 是 `--req-cache-size` 的下界。
	MinRequestCacheSize = 600
	// MaxRequestCacheSize 是 `--req-cache-size` 的上界。
	MaxRequestCacheSize = 10000
)

// Status 是公开且 durable 的 lifecycle status。
//
// `ready` 不是合法 status：live readiness 属于 health 投影，不能覆盖 durable lifecycle；`deleted`
// 也不持久化，kill 成功后 state 不再存在，终态证据只留在有界 receipt 里。
type Status string

const (
	// StatusCreating 只属于 initial `session.new`。
	StatusCreating Status = "creating"
	// StatusStarting 只属于 stopped→running 的 `session.start`。
	StatusStarting Status = "starting"
	// StatusRunning 表示已发布 ownership 的可运行 Session。
	StatusRunning Status = "running"
	// StatusStopping 表示已完成 stop 证明、正在推进停止检查点。
	StatusStopping Status = "stopping"
	// StatusStopped 表示进程已确认消失、清理已完成。
	StatusStopped Status = "stopped"
	// StatusKilling 表示显式永久销毁正在进行。
	StatusKilling Status = "killing"
	// StatusNeedsRecovery 表示存在无法自动声明的残留，需按 origin 继续收敛。
	StatusNeedsRecovery Status = "needs-recovery"
)

// CreationStage 是 `session.new` 的 durable 阶段。
//
// reserved 阶段还没有 storage/port；后续阶段必须携带一个精确 candidate，“计划”与“已观察”不能混写。
type CreationStage string

const (
	// StageReserved 表示只写入了 name reservation 与初始 state。
	StageReserved CreationStage = "reserved"
	// StageCandidatePlanned 表示 candidate 的完整 ownership/路径计划已落盘，尚未 spawn。
	StageCandidatePlanned CreationStage = "candidate-planned"
	// StageSpawnStarted 表示已调用 spawn，且已记录 spawn 时刻。
	StageSpawnStarted CreationStage = "spawn-started"
	// StageSpawnObserved 表示已观察到 metadata 与 API PID 身份。
	StageSpawnObserved CreationStage = "spawn-observed"
	// StagePreflight 表示 HTTP/metadata/identity 证据已验证。
	StagePreflight CreationStage = "preflight"
	// StagePublishingRunning 表示正在发布 running state。
	StagePublishingRunning CreationStage = "publishing-running"
)

// CandidateStage 是启动 candidate 的 durable 阶段。
type CandidateStage string

const (
	// CandidateStagePlanned 表示计划已落盘。
	CandidateStagePlanned CandidateStage = "candidate-planned"
	// CandidateStageSpawnStarted 表示已 spawn。
	CandidateStageSpawnStarted CandidateStage = "spawn-started"
	// CandidateStageSpawnObserved 表示已观察到 API PID 与 Starting metadata。
	CandidateStageSpawnObserved CandidateStage = "spawn-observed"
	// CandidateStagePreflight 表示 preflight 证据已验证。
	CandidateStagePreflight CandidateStage = "preflight"
)

// StoppingStage 是 stop 检查点。
//
// 它是“已完成动作”的追加式证据，不是固定顺序状态机。约束是 proof-verified 在最前、
// publishing-stopped 在最后，且 stage 恒等于最后一个 checkpoint。
type StoppingStage string

const (
	// StopProofVerified 表示本机所有权证明已通过。
	StopProofVerified StoppingStage = "proof-verified"
	// StopSidecarsStopped 表示 owned sidecar 已停止。
	StopSidecarsStopped StoppingStage = "sidecars-stopped"
	// StopProcessStopInvoked 是正式停止命令可能已调用的 write-ahead fence，不证明进程退出。
	StopProcessStopInvoked StoppingStage = "process-stop-invoked"
	// StopProcessGone 表示进程已消失。
	StopProcessGone StoppingStage = "process-gone"
	// StopIdentityGone 表示旧 nonce/端口身份已不再应答。
	StopIdentityGone StoppingStage = "identity-gone"
	// StopArtifactsCleaned 表示运行期 artifacts 已清理。
	StopArtifactsCleaned StoppingStage = "artifacts-cleaned"
	// StopPublishingStopped 是旧写序的 stopped 发布前标记；reader 继续接受，新写序不单独写入。
	StopPublishingStopped StoppingStage = "publishing-stopped"
)

// KillStage 是 kill 的 durable 阶段。
type KillStage string

const (
	// KillCommitted 表示 killing 已提交且 receipt 已引用。
	KillCommitted KillStage = "committed"
	// KillCleaning 表示正在删除 owned 资源。
	KillCleaning KillStage = "cleaning"
	// KillResourcesDeleted 表示资源已删除，等待 name mapping 收尾。
	KillResourcesDeleted KillStage = "resources-deleted"
)

// KillResourceStatus 是单个 kill 资源类别的单调状态。
type KillResourceStatus string

const (
	// KillResourcePending 表示尚未处理。
	KillResourcePending KillResourceStatus = "pending"
	// KillResourceVerifiedAbsent 表示已证明不存在。
	KillResourceVerifiedAbsent KillResourceStatus = "verified-absent"
	// KillResourceDeleted 表示已确认删除。
	KillResourceDeleted KillResourceStatus = "deleted"
)

// RecoveryOrigin 是 needs-recovery 的来源；不同 origin 只保存各自的证据。
type RecoveryOrigin string

const (
	// RecoveryOriginNew 表示创建流程中断。
	RecoveryOriginNew RecoveryOrigin = "new"
	// RecoveryOriginStart 表示启动流程中断。
	RecoveryOriginStart RecoveryOrigin = "start"
	// RecoveryOriginStop 表示停止流程中断。
	RecoveryOriginStop RecoveryOrigin = "stop"
)

// KillTargetKind 是 killing 目标证据的种类。
type KillTargetKind string

const (
	// KillTargetUnallocated 表示还没有分配 storage。
	KillTargetUnallocated KillTargetKind = "unallocated"
	// KillTargetCandidate 表示目标仍是启动 candidate。
	KillTargetCandidate KillTargetKind = "candidate"
	// KillTargetAllocated 表示已分配 storage；run 与 stoppedResources 二选一。
	KillTargetAllocated KillTargetKind = "allocated"
)

// PluginMode 是 plugin 启动意图的模式。
type PluginMode string

const (
	// PluginModeDefault 表示沿用 Whistle 全局 plugin 配置。
	PluginModeDefault PluginMode = "default"
	// PluginModeAllowlist 表示只允许列出的 plugin。
	PluginModeAllowlist PluginMode = "allowlist"
	// PluginModeDisabled 表示禁用 plugin 机制。
	PluginModeDisabled PluginMode = "disabled"
)

// SettingSource 表示某个启动意图字段来自默认值还是命令行。
type SettingSource string

const (
	// SourceDefault 表示使用内置默认值。
	SourceDefault SettingSource = "default"
	// SourceCLI 表示用户显式给出。
	SourceCLI SettingSource = "cli"
)

// NamePhase 是 name 索引记录所处的阶段。
type NamePhase string

const (
	// NamePhaseReserved 表示 `session.new` 已预留该 name，但初始 state 可能还未发布。
	NamePhaseReserved NamePhase = "reserved"
	// NamePhaseActive 表示 state、attachment 与 name 映射都已收敛。
	NamePhaseActive NamePhase = "active"
)

// RepairKeyKind 是启动期 Whistle 能力修复 key 的封闭集合。
type RepairKeyKind string

const (
	// RepairHTTPSCapture 对应 HTTPS 抓包开关。
	RepairHTTPSCapture RepairKeyKind = "https-capture"
	// RepairMultipleChoice 对应多选规则开关。
	RepairMultipleChoice RepairKeyKind = "multiple-choice"
	// RepairRulesEnabled 对应规则总开关。
	RepairRulesEnabled RepairKeyKind = "rules-enabled"
	// RepairGlobalPluginsEnabled 对应全局 plugin 开关。
	RepairGlobalPluginsEnabled RepairKeyKind = "global-plugins-enabled"
	// RepairPluginEnabled 对应单个 plugin 开关。
	RepairPluginEnabled RepairKeyKind = "plugin-enabled"
)

// RepairStage 是 repair checkpoint 的阶段。
//
// started 之后未读回验证前不得重复 effect；verified 之后不得再用同一 operation 回退到 started。
type RepairStage string

const (
	// RepairStarted 表示 effect 已开始。
	RepairStarted RepairStage = "started"
	// RepairVerified 表示读回验证已通过。
	RepairVerified RepairStage = "verified"
)

// Clock 提供可注入的当前时间。
//
// 生产使用系统时钟；测试注入固定时钟，让 createdAt/updatedAt 可预期，不依赖真实等待。
type Clock interface {
	// Now 返回当前时刻。
	Now() time.Time
}

// SystemClock 是生产时钟。
type SystemClock struct{}

// Now 返回系统当前时刻。
func (SystemClock) Now() time.Time { return time.Now() }

// NewUUIDv4 生成一个 lowercase UUID v4。
//
// Session id、operationId、bindingId 与 identity nonce 各自独立生成，不能从同一随机值派生；
// 失败只可能是系统随机源不可用，调用方应把它当作内部错误处理。
func NewUUIDv4() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	// RFC 4122：version 4 + variant 10xx。
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	encoded := hex.EncodeToString(raw[:])
	return encoded[0:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:32], nil
}
