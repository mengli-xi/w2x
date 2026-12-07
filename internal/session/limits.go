package session

// 持久状态的 domain cap。
//
// 这些上限必须在构造 JSON 之前生效：若先拼出无界文档再靠文件上限拒绝，进程已经为不可信状态付出了
// 内存代价，也无法给出“哪个集合超限”的诊断。每个可变集合单独设限，serialized 总大小另有一道上限。
const (
	// MaxStateBytes 是 canonical session.json 的字节上限（契约固定 256 KiB）。
	MaxStateBytes = 256 * 1024
	// MaxNameRecordBytes 是 canonical name 记录的字节上限。
	MaxNameRecordBytes = 16 * 1024
	// MaxAttachments 是正常 attachment mutation 的容量上限。
	MaxAttachments = 16
	// MaxRecoveryAttachments 是 attachment 损坏恢复的硬上限；超过后任何 mutation 都必须 fail closed。
	MaxRecoveryAttachments = 32
	// MaxRetiredCandidates 是同一 operation 允许保留的 terminal candidate 摘要数量。
	MaxRetiredCandidates = 3
	// MaxCandidateCount 是同一 lifecycle operation 允许尝试的候选端口数量。
	MaxCandidateCount = 3
	// MaxFailureAuditEntries 与 MaxFailureAuditBytes 是 failure audit 的双重上限。
	MaxFailureAuditEntries = 32
	// MaxFailureAuditBytes 是 failure audit 序列化后的字节上限（契约固定 64 KiB）。
	MaxFailureAuditBytes = 64 * 1024
	// MaxResiduals 是 needs-recovery/killing 的 fixed typed residual 槽位数量。
	MaxResiduals = 32
	// MaxEnumeration 是 list 枚举允许看到的最大 session 目录数量。
	MaxEnumeration = 4096
	// MaxRoundGeneration 是 activeRound routing generation 的上限。
	//
	// generation 单调递增但每轮只 +1，int32 已远超任何真实 Session 的轮数；设上限是为了让损坏文档
	// 里的大整数在 schema 层被拒绝，而不是流进 routing 比较。
	MaxRoundGeneration = 1<<31 - 1
)

// 字符串与路径的字节上限；持久化编解码按同一组上限校验。
const (
	// MaxStringBytes 是普通有界字符串的上限。
	MaxStringBytes = 1024
	// MaxPathBytes 是持久化绝对路径的上限。
	MaxPathBytes = 4096
	// MaxMessageBytes 是 priorError.message 的上限。
	MaxMessageBytes = 4096
	// MaxNonceBytes 是 identity nonce 的上限。
	MaxNonceBytes = 256
	// MaxPluginInventory 是 preflight 观察到的 plugin 数量上限。
	MaxPluginInventory = 32
	// MaxRequestedPlugins 是启动意图里允许列出的 plugin 数量上限。
	MaxRequestedPlugins = 32
	// MaxLanURLs 是 proxy LAN 地址快照的数量上限。
	MaxLanURLs = 16
	// MaxDisabledPlugins 是 disabled plugin 映射的条目上限。
	MaxDisabledPlugins = 32
	// MaxEnvPolicyEntries 是子进程环境清洗 key/前缀列表的长度上限。
	MaxEnvPolicyEntries = 64
)
