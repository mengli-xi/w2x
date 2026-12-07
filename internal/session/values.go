package session

// Attachment 是 workspace 反向索引条目。
//
// 所有 durable variant 都携带它：只放在 running 里会让 lifecycle 迁移丢失 workspace ownership 证据。
// attachment transaction 是唯一允许修改该集合的写路径，本包只定义形状并保证新建时为空的非 nil 数组。
type Attachment struct {
	// BindingID 是一次 workspace 绑定的不可变 UUID。
	BindingID string `json:"bindingId"`
	// WorkspacePath 是绑定时的绝对 workspace 路径。
	WorkspacePath string `json:"workspacePath"`
	// WorkspaceHash 是 workspace 路径的 SHA-256，用于稳定比较同一目录。
	WorkspaceHash string `json:"workspaceHash"`
	// AttachedAt 是 attachment 提交时间。
	AttachedAt string `json:"attachedAt"`
}

// LaunchIntent 是用户输入的长期启动意图，随 state 冻结，start 不重新取默认值。
//
// 流量历史仅来自 Whistle 缓存，不持久化第二份流量缓存的保留预算。
type LaunchIntent struct {
	// RequestCache 是 Whistle 请求缓存清理阈值。
	RequestCache RequestCacheSetting `json:"requestCache"`
	// Plugins 是 plugin 启动策略。
	Plugins PluginPlan `json:"plugins"`
}

// RequestCacheSetting 是 `--req-cache-size` 的落盘形式。
type RequestCacheSetting struct {
	// Size 是请求数量阈值。
	Size int `json:"size"`
	// Source 表示该值来自默认还是命令行。
	Source SettingSource `json:"source"`
}

// PluginPlan 是 plugin 启动策略的封闭 union。
type PluginPlan struct {
	// Mode 决定 Requested 是否有效。
	Mode PluginMode `json:"mode"`
	// Requested 只在 allowlist 模式下非空。
	Requested []RequestedPlugin `json:"requested"`
}

// RequestedPlugin 是 allowlist 条目；packageName 存在时还要求 registry moduleName 精确匹配。
type RequestedPlugin struct {
	// Protocol 是 plugin 协议名。
	Protocol string `json:"protocol"`
	// PackageName 是可选的 npm 包名。
	PackageName *string `json:"packageName,omitempty"`
}

// AutoAttachPlan 是 `session.new` 首次 durable 写入就冻结的 canonical workspace 计划。
//
// 实际 attachment 写入与 journal 属于后续包；这里只保存“打算挂到哪个 workspace”的不可变证据，
// 让 crash 后的 `new` 重试能判断输入是否一致。
type AutoAttachPlan struct {
	// OperationID 必须等于创建 operation 与 state 的 creationOperationId。
	OperationID string `json:"operationId"`
	// BindingID 是本次计划将要使用的绑定 UUID。
	BindingID string `json:"bindingId"`
	// Cwd 是发起命令的绝对工作目录。
	Cwd string `json:"cwd"`
	// BindingRoot 是 workspace 绑定根，必须包含 Cwd。
	BindingRoot string `json:"bindingRoot"`
	// WorkspaceHash 是 BindingRoot 的 SHA-256。
	WorkspaceHash string `json:"workspaceHash"`
	// ExpectedBindingDigest 是计划覆盖既有绑定时的期望摘要；首次绑定为 null。
	ExpectedBindingDigest *string `json:"expectedBindingDigest"`
}

// ManagedStorage 是 Session 独占的 Whistle logical storage 与 data root 快照。
type ManagedStorage struct {
	// LogicalStorage 是 `w2x-go1-<uuid>-<hex>` 形式的 Whistle logical storage。
	LogicalStorage string `json:"logicalStorage"`
	// StorageDir 是 w2x 自己的 storage 派生目录。
	StorageDir string `json:"storageDir"`
	// WhistleDataBase 是 Whistle data 根。
	WhistleDataBase string `json:"whistleDataBase"`
	// WhistleDataRoot 是本次 Whistle 使用的 data root。
	WhistleDataRoot string `json:"whistleDataRoot"`
	// CustomDirsRoot 是 Whistle customDirs 根。
	CustomDirsRoot string `json:"customDirsRoot"`
}

// Installation 是每次运行冻结的 Node/Whistle 可执行与版本证据。
//
// 每次运行选择的 executable 可以变化，但 durable Whistle data roots 不能变；destructive 命令必须用
// 这里的精确路径调用，不能重新按 ambient PATH 选另一个安装。
type Installation struct {
	// Version 是 Whistle 版本。
	Version string `json:"version"`
	// StartingVersion 是 starting 模块版本。
	StartingVersion string `json:"startingVersion"`
	// PackageRoot 是 Whistle 包目录。
	PackageRoot string `json:"packageRoot"`
	// CliEntry 是 `w2` CLI 入口。
	CliEntry string `json:"cliEntry"`
	// MainEntry 是 Whistle 主模块入口。
	MainEntry string `json:"mainEntry"`
	// NodeExecutable 是冻结的 node 可执行路径。
	NodeExecutable string `json:"nodeExecutable"`
	// WhistleDataBase 是 data 根。
	WhistleDataBase string `json:"whistleDataBase"`
	// WhistleDataRoot 是本次运行的 data root。
	WhistleDataRoot string `json:"whistleDataRoot"`
	// CustomDirsRoot 是 customDirs 根。
	CustomDirsRoot string `json:"customDirsRoot"`
}

// ChildEnvironment 是 spawn 时使用的子进程环境策略快照。
//
// 它只记录“如何构造环境”的规则（清掉哪些 key/前缀），不记录完整 env，避免把凭据写进状态文件。
type ChildEnvironment struct {
	// Version 是策略版本，当前固定为 1。
	Version int `json:"version"`
	// NodeExecutable 是 node 绝对路径。
	NodeExecutable string `json:"nodeExecutable"`
	// WhistleCliEntry 是 `w2` CLI 入口绝对路径。
	WhistleCliEntry string `json:"whistleCliEntry"`
	// StartingDataDirEnv 是 Starting 数据目录环境变量的绝对路径。
	StartingDataDirEnv string `json:"startingDataDirEnv"`
	// StartingExecPath 是 Starting 可执行路径。
	StartingExecPath string `json:"startingExecPath"`
	// WhistleDataBase 是 data 根。
	WhistleDataBase string `json:"whistleDataBase"`
	// ClearedKeys 是需要从子进程环境里删除的精确 key。
	ClearedKeys []string `json:"clearedKeys"`
	// ClearedPrefixes 是需要从子进程环境里删除的前缀。
	ClearedPrefixes []string `json:"clearedPrefixes"`
}

// StartingMetadata 是 Whistle starting 模块写出的 canonical metadata 摘要。
type StartingMetadata struct {
	// Main 是 metadata 里的主入口路径。
	Main string `json:"main"`
	// Storage 是 metadata 里的 logical storage。
	Storage string `json:"storage"`
	// PID 是 metadata 记录的 PID；可选，只有与 API PID 组合才有意义。
	PID *int `json:"pid,omitempty"`
	// BootstrapPID 是 bootstrap 阶段 PID；可选。
	BootstrapPID *int `json:"bootstrapPid,omitempty"`
}

// ProxyAddress 是 proxy/listener 地址快照。
type ProxyAddress struct {
	// BindHost 固定为 0.0.0.0。
	BindHost string `json:"bindHost"`
	// Port 是实际监听端口。
	Port int `json:"port"`
	// ControlURL 是控制 API 的 URL。
	ControlURL string `json:"controlUrl"`
	// LanURLs 是当时观察到的局域网地址。
	LanURLs []string `json:"lanUrls"`
	// ObservedAt 是观察时间。
	ObservedAt string `json:"observedAt"`
}

// DiscoveredPlugin 是 preflight 期间观察到的 plugin 事实。
type DiscoveredPlugin struct {
	// Name 是 plugin 协议名。
	Name string `json:"name"`
	// ModuleName 是 registry module 名。
	ModuleName string `json:"moduleName"`
	// Version 是 plugin 版本。
	Version string `json:"version"`
	// Path 是 plugin 绝对路径。
	Path string `json:"path"`
	// Disabled 表示当前是否被禁用。
	Disabled bool `json:"disabled"`
}

// VerifiedPreflight 是 HTTP、metadata、identity 都验证后的归一化证据。
type VerifiedPreflight struct {
	// Version 是应答里报告的 Whistle 版本。
	Version string `json:"version"`
	// APIPID 是控制 API 报告的 PID。
	APIPID int `json:"apiPid"`
	// ProcessStartID 是 API PID 的 birth token。
	ProcessStartID string `json:"processStartId"`
	// Metadata 是 canonical Starting metadata 摘要。
	Metadata StartingMetadata `json:"metadata"`
	// Discovered 是观察到的 plugin 清单。
	Discovered []DiscoveredPlugin `json:"discovered"`
	// DisabledPlugins 是 plugin 禁用状态映射。
	DisabledPlugins map[string]bool `json:"disabledPlugins"`
	// ObservedAt 是观察时间。
	ObservedAt string `json:"observedAt"`
}

// RepairKey 是封闭的修复能力 key。
type RepairKey struct {
	// Kind 决定 Protocol 是否有效。
	Kind RepairKeyKind
	// Protocol 只在 Kind 为 plugin-enabled 时存在。
	Protocol string
}

// RepairPredicate 是修复后必须成立的谓词；当前只支持 boolean=true。
type RepairPredicate struct {
	// Kind 固定为 boolean。
	Kind string `json:"kind"`
	// Value 固定为 true。
	Value bool `json:"value"`
}

// ControlRepair 是启动期能力修复的 durable checkpoint。
//
// 它的存在是为了 crash 后不重复外部 effect：started 之后只能读回验证，不能重新发一次设置请求。
type ControlRepair struct {
	// Key 是修复目标。
	Key RepairKey `json:"key"`
	// Expected 是期望谓词。
	Expected RepairPredicate `json:"expected"`
	// OperationID 是发起修复的操作 ID。
	OperationID string `json:"operationId"`
	// Stage 是修复进度。
	Stage RepairStage `json:"stage"`
}

// CandidatePlan 是 candidate 在写配置/spawn 之前必须完整持久化的 ownership 与路径证据。
type CandidatePlan struct {
	// CandidateID 是候选标识（不含 UUID 语义）。
	CandidateID string `json:"candidateId"`
	// Index 是候选在本轮创建调用内的尝试序号（0..MaxCandidateCount-1）。
	//
	// 同一 operation 跨崩溃重试时序号可以重复：它是诊断与简历证据，不是全局唯一键，也不是
	// retiredCandidates 的下标。
	Index int `json:"index"`
	// Port 是计划使用的端口（尚不表示已监听）。
	Port int `json:"port"`
	// Storage 是 logical storage。
	Storage string `json:"storage"`
	// IdentityKey 固定为 w2x.identity。
	IdentityKey string `json:"identityKey"`
	// IdentityNonce 是写入 Whistle 配置的 identity nonce。
	IdentityNonce string `json:"identityNonce"`
	// ConfigPath 是本次运行生成的 Whistle 配置路径。
	ConfigPath string `json:"configPath"`
	// ExpectedMain 是期望的 Whistle 主模块入口。
	ExpectedMain string `json:"expectedMain"`
	// MetadataFile 是 Starting metadata 路径。
	MetadataFile string `json:"metadataFile"`
	// ErrorFile 是 Starting 错误输出路径。
	ErrorFile string `json:"errorFile"`
	// StorageDir 是 storage 派生目录。
	StorageDir string `json:"storageDir"`
	// Installation 是冻结的安装证据。
	Installation Installation `json:"installation"`
	// ChildEnvironment 是冻结的子进程环境策略。
	ChildEnvironment ChildEnvironment `json:"childEnvironment"`
}

// RetiredCandidate 是已安全清理的 candidate 摘要。
//
// 完整 ownership plan 只属于当前 active candidate；退休后保留有界摘要，避免把旧 PID/token 继续
// 当作 live ownership。
type RetiredCandidate struct {
	// CandidateID 是被退休的候选标识。
	CandidateID string `json:"candidateId"`
	// Index 是该候选在产生它的那轮创建调用内的尝试序号；跨调用可重复。
	Index int `json:"index"`
	// Port 是它占用过的端口。
	Port int `json:"port"`
	// Storage 是它的 logical storage。
	Storage string `json:"storage"`
	// ReasonCode 是退休原因码。
	ReasonCode string `json:"reasonCode"`
	// RetiredAt 是退休时间。
	RetiredAt string `json:"retiredAt"`
}

// FailureAuditEntry 是一次失败审计事实。
type FailureAuditEntry struct {
	// Code 是稳定错误码。
	Code string `json:"code"`
	// Stage 是发生失败的生命周期阶段。
	Stage string `json:"stage"`
	// OccurredAt 是发生时间。
	OccurredAt string `json:"occurredAt"`
}

// Residual 是一条无法自动收敛的残留。
type Residual struct {
	// Kind 是封闭的残留类别。
	Kind ResidualKind `json:"kind"`
	// ReasonCode 是保留原因。
	ReasonCode string `json:"reasonCode"`
	// Path 是相关绝对路径；可选。
	Path *string `json:"path,omitempty"`
	// PID 是相关进程号；可选，单独不构成所有权证明。
	PID *int `json:"pid,omitempty"`
}

// ResidualKind 是残留类别封闭集合。
type ResidualKind string

const (
	// ResidualProcess 表示残留进程。
	ResidualProcess ResidualKind = "process"
	// ResidualSidecar 表示残留 sidecar。
	ResidualSidecar ResidualKind = "sidecar"
	// ResidualConfig 表示残留配置。
	ResidualConfig ResidualKind = "config"
	// ResidualStartingError 表示残留 starting 错误输出。
	ResidualStartingError ResidualKind = "starting-error"
	// ResidualStartingMetadata 表示残留 Starting metadata。
	ResidualStartingMetadata ResidualKind = "starting-metadata"
	// ResidualWhistleStorage 表示残留 Whistle storage。
	ResidualWhistleStorage ResidualKind = "whistle-storage"
	// ResidualState 表示残留 w2x 状态。
	ResidualState ResidualKind = "state"
	// ResidualWorkspaceBinding 表示残留 workspace 绑定。
	ResidualWorkspaceBinding ResidualKind = "workspace-binding"
)

// CandidateCleanupStep 是启动回滚 cleanup 的追加式证据。
type CandidateCleanupStep string

const (
	// CleanupSidecarsStopped 表示 sidecar 已停止。
	CleanupSidecarsStopped CandidateCleanupStep = "sidecars-stopped"
	// CleanupProcessStopInvoked 表示已调用停止命令。
	CleanupProcessStopInvoked CandidateCleanupStep = "process-stop-invoked"
	// CleanupWhistleGone 表示 Whistle 进程已消失。
	CleanupWhistleGone CandidateCleanupStep = "whistle-gone"
	// CleanupConfigRemoved 表示配置已删除。
	CleanupConfigRemoved CandidateCleanupStep = "config-removed"
	// CleanupErrorRemoved 表示错误输出已删除。
	CleanupErrorRemoved CandidateCleanupStep = "error-removed"
	// CleanupMetadataRemoved 表示 metadata 已删除。
	CleanupMetadataRemoved CandidateCleanupStep = "metadata-removed"
	// CleanupStorageRemoved 表示 Whistle storage 已删除。
	CleanupStorageRemoved CandidateCleanupStep = "storage-removed"
)

// CandidateCleanupSteps 是 cleanup 证据的封闭有序集合，顺序即允许出现的最小前置顺序。
var CandidateCleanupSteps = []CandidateCleanupStep{
	CleanupSidecarsStopped,
	CleanupProcessStopInvoked,
	CleanupWhistleGone,
	CleanupConfigRemoved,
	CleanupErrorRemoved,
	CleanupMetadataRemoved,
	CleanupStorageRemoved,
}

// CreatingOperation 是 `session.new` 的 durable operation 证据。
type CreatingOperation struct {
	// ProfileSnapshot 引用初始 state 发布前持久化的完整恢复快照；旧无注入创建不带。
	ProfileSnapshot *CreationSnapshotRef `json:"profileSnapshot,omitempty"`
	// Profiles 是创建输入中冻结的 profile 选择及摘要；旧 operation 不带此字段。
	Profiles *ProfileSelection `json:"profiles,omitempty"`
	// Kind 固定为 new。
	Kind string `json:"kind"`
	// OperationID 必须等于 state 的 creationOperationId 与 autoAttachPlan.operationId。
	OperationID string `json:"operationId"`
	// IncarnationID 是本次启动前冻结的 Session incarnation。
	IncarnationID string `json:"incarnationId"`
	// NormalizedOptionsDigest 是规范化输入的 SHA-256，用于识别 retry 冲突。
	NormalizedOptionsDigest string `json:"normalizedOptionsDigest"`
	// RequestedPort 是用户显式要求的端口；未指定为 null。
	RequestedPort *int `json:"requestedPort"`
	// AutoAttachPlan 是冻结的 workspace 计划。
	AutoAttachPlan AutoAttachPlan `json:"autoAttachPlan"`
}

// StartOperation 是 stopped→running 的 durable operation 证据。
type StartOperation struct {
	// Kind 固定为 start。
	Kind string `json:"kind"`
	// OperationID 是本次启动操作 ID。
	OperationID string `json:"operationId"`
	// IncarnationID 是本次启动的 Session incarnation。
	IncarnationID string `json:"incarnationId"`
	// Stage 是启动阶段。
	Stage CreationStage `json:"stage"`
}

// StopOperation 是 stop 的 durable operation 证据。
type StopOperation struct {
	// Kind 固定为 stop。
	Kind string `json:"kind"`
	// OperationID 是本次停止操作 ID。
	OperationID string `json:"operationId"`
	// Stage 是最后一个已完成的检查点。
	Stage StoppingStage `json:"stage"`
	// TargetRun 是停止前已落盘的完整运行身份；只有它授权的进程可以被 signal。
	TargetRun CurrentRun `json:"targetRun"`
	// Checkpoints 是已完成动作的追加式证据。
	Checkpoints []StoppingStage `json:"checkpoints"`
}

// CreationCommit 是 `session.new` 收尾阶段的弱提交证据。
type CreationCommit struct {
	// OperationID 必须等于 state 的 creationOperationId。
	OperationID string `json:"operationId"`
	// Phase 是收尾阶段。
	Phase string `json:"phase"`
	// AutoAttachPlan 是同一份冻结计划。
	AutoAttachPlan AutoAttachPlan `json:"autoAttachPlan"`
}

// CurrentRun 是一个 already-verified 的 Whistle 运行身份。
//
// 它是 stop/kill 的唯一 signal 授权来源：nonce 保存方式、API PID、birth token、冻结可执行路径、
// Starting metadata 路径与 data root 必须同时匹配。支持矩阵只有 Whistle 2.10.9，
// 不提供旧 metadata 布局回退。
type CurrentRun struct {
	// IncarnationID 是本次运行代次。
	IncarnationID string `json:"incarnationId"`
	// AttemptID 是启动 attempt 的 durable basename，用于重建 stop proof 路径。
	AttemptID string `json:"attemptId"`
	// CandidateID 是产生本次运行的候选标识。
	CandidateID string `json:"candidateId"`
	// RequestedPort 是用户显式要求的端口；未指定为 null。
	RequestedPort *int `json:"requestedPort"`
	// Storage 是本次运行的 storage 快照。
	Storage ManagedStorage `json:"storage"`
	// Installation 是冻结的安装证据。
	Installation Installation `json:"installation"`
	// ChildEnvironment 是冻结的子进程环境策略。
	ChildEnvironment ChildEnvironment `json:"childEnvironment"`
	// ExpectedMain 是期望的 Whistle 主模块入口。
	ExpectedMain string `json:"expectedMain"`
	// MetadataFile 是 Starting metadata 路径。
	MetadataFile string `json:"metadataFile"`
	// ErrorFile 是 Starting 错误输出路径。
	ErrorFile string `json:"errorFile"`
	// IdentityKey 固定为 w2x.identity。
	IdentityKey string `json:"identityKey"`
	// IdentityNonce 是写入 Whistle 配置的 identity nonce。
	IdentityNonce string `json:"identityNonce"`
	// Metadata 是验证过的 Starting metadata 摘要。
	Metadata StartingMetadata `json:"metadata"`
	// APIPID 是控制 API 报告的 PID。
	APIPID int `json:"apiPid"`
	// ProcessStartID 是 API PID 的 birth token。
	ProcessStartID string `json:"processStartId"`
	// WhistleVersion 是验证过的 Whistle 版本。
	WhistleVersion string `json:"whistleVersion"`
	// Proxy 是 listener 地址快照。
	Proxy ProxyAddress `json:"proxy"`
	// StartedAt 是 preflight 通过时间。
	StartedAt string `json:"startedAt"`
}

// LastRun 是 stopped 状态保留的上次运行摘要。
//
// stopped 不保留 live nonce/PID，只留下再次 start 与安全清理 storage 所需的不可变事实。
type LastRun struct {
	// IncarnationID 是上次运行代次；下一次 start 必须使用不同值。
	IncarnationID string `json:"incarnationId"`
	// Storage 是上次运行的 logical storage。
	Storage string `json:"storage"`
	// WhistleVersion 是上次运行的 Whistle 版本。
	WhistleVersion string `json:"whistleVersion"`
	// BindHost 固定为 0.0.0.0。
	BindHost string `json:"bindHost"`
	// Port 是上次监听端口。
	Port int `json:"port"`
	// LanURLs 是上次观察到的局域网地址。
	LanURLs []string `json:"lanUrls"`
	// StartedAt 是上次启动时间。
	StartedAt string `json:"startedAt"`
	// StoppedAt 是本次停止时间。
	StoppedAt string `json:"stoppedAt"`
}

// StoppedResources 是 stopped 状态保留的路径模板，用于后续 start 与 kill 的安全删除。
type StoppedResources struct {
	// AttemptID 是上次 attempt 的 basename。
	AttemptID string `json:"attemptId"`
	// CandidateID 是上次候选标识。
	CandidateID string `json:"candidateId"`
	// Installation 是冻结的安装证据。
	Installation Installation `json:"installation"`
	// ChildEnvironment 是冻结的子进程环境策略。
	ChildEnvironment ChildEnvironment `json:"childEnvironment"`
	// ExpectedMain 是期望的 Whistle 主模块入口。
	ExpectedMain string `json:"expectedMain"`
	// MetadataFile 是 Starting metadata 路径。
	MetadataFile string `json:"metadataFile"`
	// ErrorFile 是 Starting 错误输出路径。
	ErrorFile string `json:"errorFile"`
}

// KillResources 是 kill 期间每个固定资源类别的单调状态。
//
// resource 已 deleted/absent 后不得继续公开为 live 字段。类别与实际受管资源一一对应：
// 没有 Collector、Live Store 与 Round 流量/账本，因此不保留 collector/captures/rounds 槽位（空壳槽位
// 会让“已验证删除”变成一句没有对应资源的声明）。receipt 使用同一组类别，状态与回执不会各说一套。
type KillResources struct {
	// Process 是 Whistle 主进程。
	Process KillResourceStatus `json:"process"`
	// Sidecars 是 owned sidecar 进程。
	Sidecars KillResourceStatus `json:"sidecars"`
	// Storage 是 Whistle storage 目录（custom_dirs 下的 w2x-go1-<uuid>-<hex>）。
	Storage KillResourceStatus `json:"storage"`
	// Runtime 是 generated config、Starting metadata 与 error file。
	Runtime KillResourceStatus `json:"runtime"`
	// Operations 是本 Session 的 operations 记账目录。
	Operations KillResourceStatus `json:"operations"`
	// Config 是 sessions/<uuid> 下的 Rules/Values/Record 配置子树。
	Config KillResourceStatus `json:"config"`
	// State 是 sessions/<uuid> 下的 durable state。
	State KillResourceStatus `json:"state"`
	// WorkspaceBindings 是 workspace attachment 绑定。
	WorkspaceBindings KillResourceStatus `json:"workspaceBindings"`
}

// KillOperation 是 killing variant 的 operation 证据。
type KillOperation struct {
	// Kind 固定为 kill。
	Kind string `json:"kind"`
	// OperationID 是本次 kill 操作 ID。
	OperationID string `json:"operationId"`
	// ReceiptID 是 kill 回执 ID。
	ReceiptID string `json:"receiptId"`
	// Stage 是 kill 阶段。
	Stage KillStage `json:"stage"`
	// Target 是 kill 目标证据。
	Target KillingTarget `json:"target"`
	// ActiveRound 是 kill commit 时冻结的 Round 快照。
	//
	// kill 只会在两种情况下提交：Round 已按 normal terminal 收敛并清指针（null），或本轮在 commit
	// 里被 fence 成 aborting（带 abortOwner = 本次 kill operation）。
	ActiveRound *ActiveRound `json:"activeRound"`
	// Resources 是各资源类别的清理进度。
	Resources KillResources `json:"resources"`
}

// PriorError 是进入 needs-recovery 时保留下来的稳定错误。
//
// 它只保存可以对 Agent 公开的四项事实；不保存 stack、原始底层错误或路径猜测。
type PriorError struct {
	// Category 与 protocol.Category 对应。
	Category string `json:"category"`
	// Code 是稳定错误码。
	Code string `json:"code"`
	// Message 是可公开的说明。
	Message string `json:"message"`
	// Details 是可公开的上下文。
	//
	// 它以 JSON 值保存并在读取时按 canonical 形状校验：超过 2^53 的整数与非规范数字写法会被拒绝，
	// 因此写入方应当用同一套 JSON 编码生成 details，不要手工拼浮点文本。
	Details map[string]any `json:"details"`
}

// StoppedResourcesFromRun 用运行身份构造 stopped 状态的路径模板。
func StoppedResourcesFromRun(run CurrentRun) StoppedResources {
	return StoppedResources{
		AttemptID:        run.AttemptID,
		CandidateID:      run.CandidateID,
		Installation:     run.Installation,
		ChildEnvironment: run.ChildEnvironment,
		ExpectedMain:     run.ExpectedMain,
		MetadataFile:     run.MetadataFile,
		ErrorFile:        run.ErrorFile,
	}
}

// StoppedResourcesFromPlan 用 candidate 计划构造 stopped 状态的路径模板。
//
// attemptID 是产生该 candidate 的 lifecycle operation ID：它标识“哪次尝试”，candidateId 标识同一
// operation 内的候选端口，两者不能互相替代。
func StoppedResourcesFromPlan(attemptID string, plan CandidatePlan) StoppedResources {
	return StoppedResources{
		AttemptID:        attemptID,
		CandidateID:      plan.CandidateID,
		Installation:     plan.Installation,
		ChildEnvironment: plan.ChildEnvironment,
		ExpectedMain:     plan.ExpectedMain,
		MetadataFile:     plan.MetadataFile,
		ErrorFile:        plan.ErrorFile,
	}
}

// ManagedStorageFromPlan 用 candidate 计划构造 storage 快照。
func ManagedStorageFromPlan(plan CandidatePlan) ManagedStorage {
	return ManagedStorage{
		LogicalStorage:  plan.Storage,
		StorageDir:      plan.StorageDir,
		WhistleDataBase: plan.Installation.WhistleDataBase,
		WhistleDataRoot: plan.Installation.WhistleDataRoot,
		CustomDirsRoot:  plan.Installation.CustomDirsRoot,
	}
}
