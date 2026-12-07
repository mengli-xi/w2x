//go:build personal

// Package feedback 实现 personal 产物独占的本地 Agent feedback：严格输入校验、按预算原子保存、
// 回执与稳定错误码。
//
// 它不读 Session、不连 Whistle、不联网，也不提供列表/导出/清空：每次提交只新增一个文件，历史
// 条目只能由用户按需处置。反馈与自动诊断是两件事，本包不产生任何自动统计。所有 feedback 错误码
// 都定义在本包内，不进入共享 protocol 包。
package feedback

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"time"

	"w2x/internal/buildinfo"
	"w2x/internal/protocol"
)

// descriptor 与存储相关的固定值。
const (
	// DescriptorID 是命令的稳定身份，也是诊断里区分反馈提交的标识。
	DescriptorID = "feedback.submit"
	// DataVersion 是 feedback.submit 回执 data 形状的版本。
	DataVersion = 1
	// MaxInputBytes 是单条输入的字节上限（16 KiB）。
	//
	// 上限在读取与解析两处都检查：命令层最多读 MaxInputBytes+1 字节，本包再按实际长度拒绝，
	// 避免为一个超大输入在内存里保留完整内容。
	MaxInputBytes = 16 * 1024
	// MaxStoreBytes 是 feedback 目录累计字节的默认预算（16 MiB）。
	//
	// 达到预算后明确报 FEEDBACK_STORE_FULL，不轮转删除已有反馈：主动反馈不能被静默丢弃。
	MaxStoreBytes = 16 * 1024 * 1024
	// recordSchemaVersion 是落盘记录里由 CLI 补充的 schemaVersion。
	recordSchemaVersion = 1
	// createdAtLayout 是 createdAt 的 canonical 形式：UTC、毫秒、Z 结尾。
	//
	// 固定一种写法，避免同一时刻出现多种字符串，后续汇总时不必再猜时区或精度。
	createdAtLayout = "2006-01-02T15:04:05.000Z"
)

// 反馈类型是封闭枚举；未知类型必须报错，不能静默归类成 problem。
const (
	TypeMissingFeature = "missing-feature"
	TypeProblem        = "problem"
	TypeWorkflow       = "workflow"
)

// 反馈错误与 warning 码。
const (
	// CodeInputInvalid 表示输入不是合法 feedback（usage，exit 2）。
	CodeInputInvalid = "FEEDBACK_INPUT_INVALID"
	// CodeStoreFull 表示累计预算不足以写入本次反馈（operational，exit 1）。
	CodeStoreFull = "FEEDBACK_STORE_FULL"
	// CodeWriteFailed 表示存储不可用或写入失败（operational，exit 1）。
	CodeWriteFailed = "FEEDBACK_WRITE_FAILED"
	// CodeLockReleaseFailed 是“反馈已保存、但预算锁释放未被确认”的 warning code。
	//
	// 它不改变成功回执：文件已经落盘，锁残留会在下一次提交时按进程身份回收。把这种情况伪装成
	// 写入失败反而会让 Agent 重复提交同一份反馈。
	CodeLockReleaseFailed = "FEEDBACK_LOCK_RELEASE_FAILED"
)

// 各字符串字段的字符数（Unicode code point）上限。
//
// 这些是内部默认值，不作为 CLI 参数暴露；文档 docs/feedback.md 与这里保持同步。
const (
	maxSummaryRunes      = 200
	maxExpectedRunes     = 1000
	maxActualRunes       = 1000
	maxReproductionRunes = 4000
	maxErrorCodeRunes    = 100
	maxCommandRunes      = 4096
	maxImpactRunes       = 1000
)

// Input 是 Agent 提供的反馈内容。
//
// 字段集合就是严格 schema：未知字段在解析阶段被拒绝，不会进入这里。可选字段用空串表示“未提供”，
// 因为“提供了但为空”同样会在解析阶段被拒绝。
type Input struct {
	Type         string
	Summary      string
	Expected     string
	Actual       string
	Reproduction string
	ErrorCode    string
	SessionID    string
	Command      string
	Impact       string
}

// Entry 是落盘 feedback 记录的精确 wire schema。
//
// 内容字段来自 Agent，schemaVersion/feedbackId/version/flavor/createdAt 由 CLI 补充。字段顺序
// 即 JSON 输出顺序，便于人工查看；读取方应按字段名解析，不能依赖顺序。
type Entry struct {
	SchemaVersion int    `json:"schemaVersion"`
	FeedbackID    string `json:"feedbackId"`
	Type          string `json:"type"`
	Summary       string `json:"summary"`
	Expected      string `json:"expected"`
	Actual        string `json:"actual"`
	Reproduction  string `json:"reproduction,omitempty"`
	ErrorCode     string `json:"errorCode,omitempty"`
	SessionID     string `json:"sessionId,omitempty"`
	Command       string `json:"command,omitempty"`
	Impact        string `json:"impact,omitempty"`
	Version       string `json:"version"`
	Flavor        string `json:"flavor"`
	CreatedAt     string `json:"createdAt"`
}

// Meta 是 CLI 附加到记录上的元数据。
type Meta struct {
	// FeedbackID 是本次提交生成的 UUID v4，同时是文件名。
	FeedbackID string
	// Version 是当前 CLI 版本（buildinfo.Version）。
	Version string
	// Flavor 是构建 flavor；feedback 只会出现在 personal 产物里。
	Flavor string
	// CreatedAt 是 canonical UTC 时间字符串。
	CreatedAt string
}

// NewEntry 把已校验的输入与 CLI 元数据组合成落盘记录。
//
// 调用方必须先用 ParseInput 校验 input；本函数不重复做字段校验，避免两套规则分叉。
func NewEntry(input Input, meta Meta) Entry {
	return Entry{
		SchemaVersion: recordSchemaVersion,
		FeedbackID:    meta.FeedbackID,
		Type:          input.Type,
		Summary:       input.Summary,
		Expected:      input.Expected,
		Actual:        input.Actual,
		Reproduction:  input.Reproduction,
		ErrorCode:     input.ErrorCode,
		SessionID:     input.SessionID,
		Command:       input.Command,
		Impact:        input.Impact,
		Version:       meta.Version,
		Flavor:        meta.Flavor,
		CreatedAt:     meta.CreatedAt,
	}
}

// Marshal 生成落盘的 canonical JSON（关闭 HTML 转义、末尾一个换行）。
//
// 关闭 HTML 转义是为了让 `</script>`、`<redacted>` 这类文本保持可读；JSON 本身仍然合法。末尾换行
// 让记录在终端里可直接阅读，不影响严格 JSON 读取（行尾空白允许）。
func (e Entry) Marshal() ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(e); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

// buildInfoMeta 返回当前构建的版本与 flavor。
func buildInfoMeta() (string, string) {
	return buildinfo.Version, string(buildinfo.Flavor)
}

// newUUIDv4 生成 lowercase UUID v4。
//
// feedbackId 必须独立且不可预测，用 crypto/rand 生成并按 RFC 4122 设置版本位与 variant 位；
// 不用时间或计数器拼 ID，避免并发提交或时钟回退时产生重复文件名。
func newUUIDv4() (string, error) {
	var buffer [16]byte
	if _, err := rand.Read(buffer[:]); err != nil {
		return "", err
	}
	buffer[6] = (buffer[6] & 0x0f) | 0x40
	buffer[8] = (buffer[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", buffer[0:4], buffer[4:6], buffer[6:8], buffer[8:10], buffer[10:16]), nil
}

// Clock 提供可注入的当前时间；生产使用系统时钟。
//
// 注入只影响记录里的 createdAt，不参与预算锁的重试超时（后者必须随真实时间推进）。
type Clock interface {
	Now() time.Time
}

// systemClock 是生产时钟。
type systemClock struct{}

// Now 返回系统当前时间。
func (systemClock) Now() time.Time { return time.Now() }

// NewInputError 构造 FEEDBACK_INPUT_INVALID（usage，exit 2）。
//
// field 只放字段名，reason 放稳定的原因码；extra 只允许放上限等非内容信息。调用方绝不能把字段
// 取值、文件路径或文件内容拼进 details，否则会经错误输出泄漏到日志。
func NewInputError(field, reason string, extra protocol.Object) *protocol.Error {
	details := protocol.Object{"reason": reason}
	if field != "" {
		details["field"] = field
	}
	for key, value := range extra {
		details[key] = value
	}
	return protocol.NewError(protocol.CategoryUsage, CodeInputInvalid, "Feedback input is invalid", details)
}
