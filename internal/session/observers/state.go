// Package observers 实现观察命令的运行期状态文件（`runtime/observers/<sessionUUID>/<observationId>.json`）。
//
// 职责边界：
//   - 落盘 schema 与严格编解码（`State`），单文件上限 4 KiB；
//   - 写入侧（`Writer`）：注册后按 5 s 与阶段变化原子写一次，写前复核 Session 仍是同一运行实例且
//     running，正常结束/取消/失败都删除文件；
//   - 读取侧（`Reader`）：枚举某 Session 的全部状态文件并按 alive/gone/corrupt 分类，供 `session stats`；
//   - 观察者自身的 CPU/RSS/goroutine/FD 采集（`SelfMetrics`）；当前平台取不到的项写 null，不伪造 0。
//
// 不负责：观察状态机本身（候选/目标/过滤求值）、Session 生命周期、Whistle 访问、`session kill`
// 的删除批次（kill 只按路径删除这一级目录）。本包不获取 mutation 锁，也不写 durable Session state。
package observers

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"w2x/internal/process"
	"w2x/internal/session"
	"w2x/internal/storage"
)

const (
	// SchemaVersion 是状态文件当前写出的 schema 版本。
	//
	// 检查点 4 是第一次发布这些文件；读取方必须按版本分发，未知版本一律按“损坏”报告而不是按当前
	// schema 解析后覆盖。
	SchemaVersion = 1
	// MaxStateBytes 是单个状态文件的字节上限。
	//
	// 观察命令自己写的固定字段远小于该值；超过即说明写入方拼进了不该有的数据（例如过滤器原文或
	// 请求正文），属于编程错误：写入直接失败，reader 也把超限文件报成 corrupt。
	MaxStateBytes = 4 * 1024
	// DefaultWriteInterval 是定期写入间隔（ADR 0019 R33：每 5 s 一次）。
	DefaultWriteInterval = 5 * time.Second
	// MaxDirectoryEntries 是单次枚举允许看到的观察者文件数上限。
	//
	// 同一 Session 的并发观察者是有限个（个位数到十几个），枚举必须有界：超过上限说明目录里有本包
	// 之外的写者，此时报错而不是继续扫描。
	MaxDirectoryEntries = 64
)

// Phase 是观察命令的封闭阶段集合。
//
// 只表达“这个进程现在在做什么”，不表达结束原因：结束前文件会被删除，因此没有 finished/failed 阶段。
type Phase string

const (
	// PhasePreparing 表示已完成参数校验、正在准备观察边界。
	PhasePreparing Phase = "preparing"
	// PhaseObserving 表示正在轮询源并评估候选/目标。
	PhaseObserving Phase = "observing"
	// PhaseDelivering 表示已收齐目标、正在输出结果。
	PhaseDelivering Phase = "delivering"
)

// Valid 判断阶段是否是封闭集合内的值。
func (p Phase) Valid() bool {
	switch p {
	case PhasePreparing, PhaseObserving, PhaseDelivering:
		return true
	}
	return false
}

// Command 是写状态文件的命令种类（封闭集合）。
//
// 现在只有 `traffic wait`；`session status --wait` 按 ADR 0016 仍未实现，因此不出现在这里。新增命令
// 必须显式加入本集合，避免 stats 把未知命令种类当成正常数据。
type Command string

// CommandTrafficWait 是 `w2x traffic wait`。
const CommandTrafficWait Command = "traffic.wait"

// Valid 判断命令种类是否是封闭集合内的值。
func (c Command) Valid() bool { return c == CommandTrafficWait }

// ProcessIdentity 是观察者进程的身份证据。
//
// PID 单独不足以识别一个进程（PID 会被复用），必须同时带 `internal/process` 的 birth token；
// stats 与 kill 都按 token 比较，不按 PID 存活猜测。
type ProcessIdentity struct {
	// PID 是观察者进程 ID。
	PID int `json:"pid"`
	// ProcessStartID 是 versioned birth token，例如 darwin-ps-v1:<boot>:<epoch>。
	ProcessStartID string `json:"processStartId"`
}

// Counters 是观察命令自己累计的计数。
//
// 全部是单调累计值（Candidates/Targets 是当前集合大小，其余是累计量），由调用方维护并通过
// `Writer.Update` 整体替换；本包不解释它们的业务含义，也不做跨进程汇总。
type Counters struct {
	// Polls 是已完成轮询次数。
	Polls int64 `json:"polls"`
	// BytesRead 是从源读取的原始响应字节数。
	BytesRead int64 `json:"bytesRead"`
	// DecodeMs 是解码耗时的累计毫秒。
	DecodeMs int64 `json:"decodeMs"`
	// EvalMs 是过滤求值耗时的累计毫秒。
	EvalMs int64 `json:"evalMs"`
	// Candidates 是当前仍可能匹配的候选数。
	Candidates int `json:"candidates"`
	// Targets 是当前已锁定但尚未交付的目标数。
	Targets int `json:"targets"`
	// Delivered 是已交付的最终结果数。
	Delivered int `json:"delivered"`
}

// Self 是观察者自身的资源事实。
//
// 指针字段为 null 表示“当前平台或当前环境取不到”，不允许填 0 冒充真实测量值；每个字段的采集方式
// 见 metrics.go 的注释。
type Self struct {
	// CPUMs 是进程启动以来的累计 CPU 时间（user+sys，毫秒）。
	CPUMs *int64 `json:"cpuMs"`
	// RSSBytes 是常驻内存字节数。
	//
	// linux 读 `/proc/self/statm` 得到当前 RSS；darwin 没有无依赖的瞬时 RSS 来源，退化为
	// `getrusage` 的 ru_maxrss（进程启动以来的峰值）。两者的差异见 session-stats.md。
	RSSBytes *int64 `json:"rssBytes"`
	// Goroutines 是当前 goroutine 数（runtime.NumGoroutine，恒可得）。
	Goroutines *int `json:"goroutines"`
	// FDs 是当前打开的文件描述符数；列目录自身占用的句柄也计入。
	FDs *int `json:"fds"`
}

// State 是观察者状态文件的 wire schema。
//
// 字段顺序固定；reader 用 storage.DecodeVersionedJSON 精确校验，未知字段、重复 key、未知
// schemaVersion 都按损坏处理。
type State struct {
	// SchemaVersion 固定为 SchemaVersion。
	SchemaVersion int `json:"schemaVersion"`
	// ObservationID 是本观察的不透明 ID（UUID v4），也是文件名。
	ObservationID string `json:"observationId"`
	// SessionID 是目标 Session UUID。
	SessionID string `json:"sessionId"`
	// Incarnation 是观察开始时的 Session 运行代次，用于区分同一 Session 的两次运行。
	Incarnation string `json:"incarnation"`
	// Command 是命令种类。
	Command Command `json:"command"`
	// Phase 是当前阶段。
	Phase Phase `json:"phase"`
	// Process 是观察者自己的进程身份。
	Process ProcessIdentity `json:"process"`
	// StartedAt 是注册时间（canonical UTC 毫秒）。
	StartedAt string `json:"startedAt"`
	// UpdatedAt 是最近一次写入时间（canonical UTC 毫秒）。
	UpdatedAt string `json:"updatedAt"`
	// Counters 是观察计数。
	Counters Counters `json:"counters"`
	// Self 是自身资源事实。
	Self Self `json:"self"`
}

// 状态文件的稳定错误。
var (
	// ErrStateTooLarge 表示编码后的文档超过 MaxStateBytes。
	//
	// 它是编程错误，不是运行时条件：写入方必须让文档保持小而有界，不能靠截断“成功”落盘。
	ErrStateTooLarge = errors.New("observers: state document exceeds the 4 KiB limit")
	// ErrDirectoryInvalid 表示观察者目录不是真实目录（符号链接或非目录）。
	ErrDirectoryInvalid = errors.New("observers: observer directory is not a real directory")
	// ErrDirectoryLimitExceeded 表示目录条目数超过 MaxDirectoryEntries。
	ErrDirectoryLimitExceeded = errors.New("observers: observer directory has too many entries")
)

// encodeState 校验并编码一份状态文档。
//
// 编码前先做完整校验：不合法的文档不能被写出去让 reader 报 corrupt，也无法在大小超限时才失败——
// 那样磁盘上会短暂出现一份“将来一定读不回来”的文件。
func encodeState(state State) ([]byte, error) {
	return encodeStateWithLimit(state, MaxStateBytes)
}

// encodeStateWithLimit 是带可注入上限的编码实现。
//
// 上限单独注入只为让单测能证明超限分支真的会让写入失败：合法文档的固定字段远小于 4 KiB，用真实上限
// 无法构造出超限输入。
func encodeStateWithLimit(state State, limit int) ([]byte, error) {
	if err := validateState(state); err != nil {
		return nil, err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, ErrStateTooLarge
	}
	return data, nil
}

// validateState 校验文档的全部身份与形状不变量。
func validateState(state State) error {
	if state.SchemaVersion != SchemaVersion {
		return errors.New("observers: state schema version is not supported")
	}
	if !storage.IsUUIDv4(state.ObservationID) {
		return errors.New("observers: observation id is not a UUID v4")
	}
	if !session.ValidSessionID(state.SessionID) {
		return errors.New("observers: session id is not a UUID v4")
	}
	if !storage.IsUUIDv4(state.Incarnation) {
		return errors.New("observers: incarnation is not a UUID v4")
	}
	if !state.Command.Valid() {
		return errors.New("observers: command kind is not in the closed set")
	}
	if !state.Phase.Valid() {
		return errors.New("observers: phase is not in the closed set")
	}
	if state.Process.PID <= 0 {
		return errors.New("observers: process pid must be positive")
	}
	if !session.ValidProcessStartID(state.Process.ProcessStartID) {
		return errors.New("observers: process start id is not a known token")
	}
	if !session.ValidTimestamp(state.StartedAt) || !session.ValidTimestamp(state.UpdatedAt) {
		return errors.New("observers: timestamps must be canonical UTC milliseconds")
	}
	if state.Counters.Polls < 0 || state.Counters.BytesRead < 0 || state.Counters.DecodeMs < 0 ||
		state.Counters.EvalMs < 0 || state.Counters.Candidates < 0 || state.Counters.Targets < 0 ||
		state.Counters.Delivered < 0 {
		return errors.New("observers: counters must not be negative")
	}
	return nil
}

// decodeState 严格解码一份状态文档。
//
// 它只负责 wire 层的严格性；身份交叉校验（文件名与文档里的 observationId/sessionId、进程身份是否
// 可用）属于 reader，因为“写这份文件的进程”与“读它的进程”看到的路径与身份证据不同。
func decodeState(data []byte) (State, error) {
	var state State
	if err := storage.DecodeVersionedJSON(data, &state, SchemaVersion); err != nil {
		return State{}, err
	}
	return state, nil
}

// selfIdentity 采集本进程的身份证据。
//
// 身份不可得时注册直接失败：状态文件存在的意义之一就是让 stats 判断观察者是否还活着，缺少 birth
// token 的文件只会被读成 gone 的假象。
func selfIdentity(ctx context.Context, identity process.Identity, pid int, retry process.RetryOptions) (ProcessIdentity, error) {
	observation := process.ObserveWithRetry(ctx, identity, pid, retry).Observation
	if ctx.Err() != nil {
		return ProcessIdentity{}, ctx.Err()
	}
	if observation.Status != process.StatusLive {
		return ProcessIdentity{}, errors.New("observers: own process identity is unavailable")
	}
	if !session.ValidProcessStartID(observation.ProcessStartID) {
		return ProcessIdentity{}, errors.New("observers: own process start id is not a known token")
	}
	return ProcessIdentity{PID: pid, ProcessStartID: observation.ProcessStartID}, nil
}
