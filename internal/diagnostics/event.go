// Package diagnostics 实现两种构建共有的 Session 命令诊断日志（ADR 0020 R36）。
//
// 它只做两件事：按只读规则解析一条命令的目标 Session，和把命令的脱敏终态追加到该 Session 的
// `diagnostics/events.ndjson`。它不读取 argv、过滤式、规则正文、流量内容、错误 message/details，
// 因此调用方没有办法通过这个端口把业务数据写进诊断文件；它也不修复任何状态、不取 Session 锁、
// 不改 attachment，诊断的存在不能改变被诊断命令的结果。
//
// personal 专属的正则专项统计与 feedback 不在本包：它们属于各自的个人数据布局与 sink。
package diagnostics

import (
	"encoding/json"
	"fmt"
	"regexp"

	"w2x/internal/protocol"
	"w2x/internal/session"
)

// SchemaVersion 是诊断事件的 wire 版本。
//
// 字段集合是封闭的：v2 在 v1 基础上新增 `self`（w2x 进程自身 CPU 与峰值 RSS）以及可选的
// `waitReason`（仅 `traffic.wait` 成功结束时出现）。旧文件里的 v1 行仍保留在原处。
const SchemaVersion = 2

// waitCommandID 是唯一允许携带 waitReason 的命令 ID 白名单。
const waitCommandID = "traffic.wait"

// flavor 取值与 buildinfo.FlavorName 的字面量保持一致。
//
// 这里不 import buildinfo：Event 是纯数据 schema，校验只认两个编译期可能出现的字面量；由调用方
// 负责把 buildinfo.Flavor 传进来。
const (
	flavorDistribution = "distribution"
	flavorPersonal     = "personal"
)

// 事件字段的固定语法。
//
// 这些不是多余的防御：诊断文件是长期留在用户磁盘上的数据，写入它的值必须能被稳定解析。命令 ID 与
// 错误码来自代码常量，版本号来自构建注入，一旦不匹配说明装配错了，宁可丢一行诊断也不要写进一个
// 形状不可信的文件。
var (
	commandIDPattern = regexp.MustCompile(`^[a-z][a-z0-9]*(?:\.[a-z][a-z0-9]*)+$`)
	errorCodePattern = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,127}$`)
	versionPattern   = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+-]{0,127}$`)
)

// OutcomeStatus 是命令终态的封闭种类。
type OutcomeStatus string

const (
	// OutcomeSuccess 表示命令以成功结束。
	OutcomeSuccess OutcomeStatus = "success"
	// OutcomeError 表示命令以稳定错误码失败。
	OutcomeError OutcomeStatus = "error"
)

// Command 是事件里记录的稳定命令描述符。
//
// 只放 id 与 dataVersion：它们是 Agent 手里 descriptor 的同名字段，足以定位“哪条命令、哪个输出
// 形状”，而不需要 argv 或 flag 值。
type Command struct {
	// ID 是稳定命令 ID，例如 traffic.search。
	ID string `json:"id"`
	// DataVersion 是该命令输出的数据版本。
	DataVersion int `json:"dataVersion"`
}

// Outcome 是命令终态。
//
// 成功时只有 status；失败时带稳定 category/code。message/details 永不写入：它们可能含路径、URL、
// 规则名或错误正文。
type Outcome struct {
	// Status 是 success 或 error。
	Status OutcomeStatus `json:"status"`
	// Category 是失败分类，只在 error 时出现。
	Category string `json:"category,omitempty"`
	// Code 是稳定错误码，只在 error 时出现。
	Code string `json:"code,omitempty"`
}

// WaitReason 是 `traffic.wait` 成功结束的封闭原因。
type WaitReason string

const (
	// WaitReasonMatched 表示 wait 在超时前收齐了目标请求。
	WaitReasonMatched WaitReason = "matched"
	// WaitReasonTimeout 表示 wait 因到达超时正常结束。
	WaitReasonTimeout WaitReason = "timeout"
)

// SelfMetrics 记录本条 w2x 命令进程自身的资源开销（写入诊断前由 getrusage 采样）。
//
// 两项独立可空：非 unix 平台或系统调用失败时写 null，不写 0 冒充真实测量值。
// 不记录磁盘块读写：getrusage 的块计数不含页缓存命中，对短命 CLI 只有噪音。
type SelfMetrics struct {
	// CPUMs 是进程启动以来的 user+sys 累计 CPU 时间（毫秒）。
	CPUMs *int64 `json:"cpuMs"`
	// MaxRSSBytes 是进程启动以来的常驻内存峰值（字节）。
	MaxRSSBytes *int64 `json:"maxRssBytes"`
}

// Event 是一条诊断事件的固定 schema。
//
// 字段顺序即 JSON 输出顺序：v2 保留 v1 的前缀顺序，末尾追加 `self` 与可选 `waitReason`。
type Event struct {
	// SchemaVersion 恒为 SchemaVersion。
	SchemaVersion int `json:"schemaVersion"`
	// Timestamp 是写入时刻（UTC、毫秒、Z 结尾）。
	Timestamp string `json:"timestamp"`
	// W2xVersion 是构建注入的版本号（不含 personal 后缀）。
	W2xVersion string `json:"w2xVersion"`
	// Flavor 是 distribution 或 personal，便于区分两版产物写下的日志。
	Flavor string `json:"flavor"`
	// Command 是被执行命令的描述符投影。
	Command Command `json:"command"`
	// Outcome 是命令终态。
	Outcome Outcome `json:"outcome"`
	// DurationMs 是命令执行耗时（毫秒，非负）。
	DurationMs int64 `json:"durationMs"`
	// Lifecycle 是写入时读到的 Session lifecycle。
	Lifecycle string `json:"lifecycle"`
	// SourceEpoch 是当前运行实例的 incarnation；没有运行实例时为 null。
	//
	// w2x 没有 Collector，运行代次由 state 的 currentRun
	// 承载，用来判断两行日志是否属于同一次运行。
	SourceEpoch *string `json:"sourceEpoch"`
	// Self 是本条 w2x 命令进程自身的资源事实。
	Self SelfMetrics `json:"self"`
	// WaitReason 只在 `traffic.wait` 成功结束时出现，取值封闭为 matched/timeout。
	WaitReason WaitReason `json:"waitReason,omitempty"`
}

// Encode 校验并序列化一条事件，返回带换行的一行 NDJSON。
//
// 校验失败返回错误，调用方必须丢弃这条诊断而不是写一个形状可疑的文件。
func (e Event) Encode() ([]byte, error) {
	if err := e.validate(); err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(e)
	if err != nil {
		return nil, fmt.Errorf("diagnostics: event is not encodable")
	}
	return append(encoded, '\n'), nil
}

// validate 校验事件的封闭字段。
func (e Event) validate() error {
	if e.SchemaVersion != SchemaVersion {
		return fmt.Errorf("diagnostics: unsupported schema version")
	}
	if !session.ValidTimestamp(e.Timestamp) {
		return fmt.Errorf("diagnostics: invalid timestamp")
	}
	if !versionPattern.MatchString(e.W2xVersion) {
		return fmt.Errorf("diagnostics: invalid version")
	}
	if e.Flavor != flavorDistribution && e.Flavor != flavorPersonal {
		return fmt.Errorf("diagnostics: invalid flavor")
	}
	if !commandIDPattern.MatchString(e.Command.ID) || e.Command.DataVersion <= 0 {
		return fmt.Errorf("diagnostics: invalid command descriptor")
	}
	if e.DurationMs < 0 {
		return fmt.Errorf("diagnostics: invalid duration")
	}
	if !validLifecycle(e.Lifecycle) {
		return fmt.Errorf("diagnostics: invalid lifecycle")
	}
	if e.SourceEpoch != nil && !session.ValidSessionID(*e.SourceEpoch) {
		return fmt.Errorf("diagnostics: invalid source epoch")
	}
	if e.Self.CPUMs != nil && *e.Self.CPUMs < 0 {
		return fmt.Errorf("diagnostics: invalid self cpuMs")
	}
	if e.Self.MaxRSSBytes != nil && *e.Self.MaxRSSBytes < 0 {
		return fmt.Errorf("diagnostics: invalid self maxRssBytes")
	}
	switch e.Outcome.Status {
	case OutcomeSuccess:
		if e.Outcome.Category != "" || e.Outcome.Code != "" {
			return fmt.Errorf("diagnostics: success outcome must not carry an error")
		}
	case OutcomeError:
		if !validCategory(e.Outcome.Category) || !errorCodePattern.MatchString(e.Outcome.Code) {
			return fmt.Errorf("diagnostics: invalid error outcome")
		}
	default:
		return fmt.Errorf("diagnostics: invalid outcome status")
	}
	if e.Command.ID == waitCommandID && e.Outcome.Status == OutcomeSuccess {
		if e.WaitReason != WaitReasonMatched && e.WaitReason != WaitReasonTimeout {
			return fmt.Errorf("diagnostics: invalid waitReason for successful traffic.wait")
		}
	} else if e.WaitReason != "" {
		return fmt.Errorf("diagnostics: waitReason is only allowed on successful traffic.wait")
	}
	return nil
}

// validLifecycle 判断 lifecycle 是否属于 state schema 的封闭集合。
func validLifecycle(value string) bool {
	for _, candidate := range []session.Status{
		session.StatusCreating, session.StatusStarting, session.StatusRunning, session.StatusStopping,
		session.StatusStopped, session.StatusKilling, session.StatusNeedsRecovery,
	} {
		if value == string(candidate) {
			return true
		}
	}
	return false
}

// validCategory 判断 category 是否属于公开错误分类。
func validCategory(value string) bool {
	for _, candidate := range []protocol.Category{
		protocol.CategoryUsage, protocol.CategoryOperational, protocol.CategoryInternal, protocol.CategoryOutput,
	} {
		if value == string(candidate) {
			return true
		}
	}
	return false
}
