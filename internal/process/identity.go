// Package process 观察本机进程的 birth identity（进程身份）。
//
// 它只回答“某个 PID 现在是否还是当初那个进程”，用平台 boot 标识加进程启动时间生成 versioned token；
// 它不发送信号（signal 0 存活探测除外）、不启动或停止任何服务，也不把 PID 存活、命令行文本、
// wall clock 或 Starting metadata 伪装成进程身份。锁、claim 与进程所有权证明都必须复用这里的比较结果。
package process

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"runtime"
	"time"
)

// UnknownReason 是 unknown observation 的稳定原因码。
type UnknownReason string

const (
	// ReasonUnsupportedPlatform 表示当前平台没有实现 birth identity 采集。
	ReasonUnsupportedPlatform UnknownReason = "unsupported-platform"
	// ReasonPermissionDenied 表示缺少读取平台数据或探测进程的权限。
	ReasonPermissionDenied UnknownReason = "permission-denied"
	// ReasonTimeout 表示平台取证已取消或超过预算。
	ReasonTimeout UnknownReason = "timeout"
	// ReasonIOFailed 表示平台数据读取/命令执行失败，且无法进一步分类。
	ReasonIOFailed UnknownReason = "io-failed"
	// ReasonMalformedPlatformData 表示输出形状不符合契约（含非 ASCII、多余字节、非法日期或非法 stat）。
	ReasonMalformedPlatformData UnknownReason = "malformed-platform-data"
	// ReasonCrossOrUnknownScheme 表示持久化 token 与当前 observation 不属于同一个已知 scheme。
	ReasonCrossOrUnknownScheme UnknownReason = "cross-or-unknown-scheme"
)

// ObservationStatus 是 observation 的封闭状态集。
type ObservationStatus string

const (
	// StatusLive 表示进程存在且成功采集到 birth token。
	StatusLive ObservationStatus = "live"
	// StatusMissing 表示平台明确报告该 PID 不存在。
	StatusMissing ObservationStatus = "missing"
	// StatusUnknown 表示无法证明存在或不存在；调用方必须按 live/busy 保守处理。
	StatusUnknown ObservationStatus = "unknown"
)

// Precision 是 token 的时间精度；darwin 只有秒级，linux 是 tick 级。
type Precision string

const (
	// PrecisionTick 表示 token 来自 /proc stat 的 tick 计数。
	PrecisionTick Precision = "tick"
	// PrecisionSecond 表示 darwin token 兼容旧 ps lstart 的秒级精度。
	PrecisionSecond Precision = "second"
)

// Observation 是一次 PID 身份观察结果。
type Observation struct {
	// Status 是封闭状态；只有 live 的 ProcessStartID 有意义。
	Status ObservationStatus
	// ProcessStartID 是 versioned token，例如 linux-proc-v1:<boot-id>:<ticks>。
	ProcessStartID string
	// Precision 说明 token 的时间精度。
	Precision Precision
	// Reason 只在 Status 为 unknown 时有效。
	Reason UnknownReason
}

// Live 构造 live observation。
func Live(processStartID string, precision Precision) Observation {
	return Observation{Status: StatusLive, ProcessStartID: processStartID, Precision: precision}
}

// Missing 构造“PID 明确不存在”的 observation。
func Missing() Observation { return Observation{Status: StatusMissing} }

// Unknown 构造 fail-closed observation。
func Unknown(reason UnknownReason) Observation {
	return Observation{Status: StatusUnknown, Reason: reason}
}

// ComparisonStatus 是 compare 的封闭结果集。
type ComparisonStatus string

const (
	// ComparisonSame 表示持久化 token 与当前 observation 指向同一进程（或在精度内无法区分）。
	ComparisonSame ComparisonStatus = "same-or-indistinguishable"
	// ComparisonReused 表示同一已知 scheme 下 token 不同，PID 已被其他进程复用。
	ComparisonReused ComparisonStatus = "reused"
	// ComparisonMissing 表示进程已不存在。
	ComparisonMissing ComparisonStatus = "missing"
	// ComparisonUnknown 表示不能判定；任何 unknown 都不得授权 reclaim 或 signal。
	ComparisonUnknown ComparisonStatus = "unknown"
)

// Comparison 是持久化 token 与当前 observation 的比较结果。
type Comparison struct {
	// Status 是封闭结果。
	Status ComparisonStatus
	// Reason 只在 Status 为 unknown 时有效。
	Reason UnknownReason
}

// Identity 是进程身份读取接口；lock、claim 与进程所有权证明共用它。
type Identity interface {
	// Observe 采集当前 PID 的 birth marker；任何不确定都返回 unknown。
	Observe(pid int) Observation
	// Compare 精确比较持久化 token 与 observation，未知 scheme 永远不会折叠成 reused。
	Compare(expectedProcessStartID string, observation Observation) Comparison
}

// Command 是一次平台命令调用；Env 是完整环境，不继承当前进程环境。
type Command struct {
	// Context 是调用方取消与总预算；nil 保持一次独立的有界观察。
	Context context.Context
	// Path 是绝对可执行路径。
	Path string
	// Args 是参数列表（不含 argv[0]）。
	Args []string
	// Env 是完整的子进程环境。
	Env []string
	// Timeout 是本次调用的硬超时。
	Timeout time.Duration
}

// CommandResult 是一次平台命令的结构化结果。
//
// TimedOut 为 true 时 ExitCode 无意义；Stderr/Stdout 都已被有界截断，只用于诊断与 malformed 判定。
type CommandResult struct {
	// Stdout 是子进程标准输出的有界前缀。
	Stdout []byte
	// Stderr 是子进程标准错误的有界前缀。
	Stderr []byte
	// ExitCode 是退出码；被信号杀死时为 -1。
	ExitCode int
	// TimedOut 表示命令因超时被终止。
	TimedOut bool
}

// Runner 是命令执行端口；darwin 身份不再使用它，execRunner 的有界执行测试仍独立保留。
type Runner interface {
	Run(command Command) (CommandResult, error)
}

// ExistenceProbe 是 signal 0 存活探测。
//
// 它只能帮助区分 missing 与 permission/unknown，不能生成 token，也不能单独证明“仍是同一进程”。
type ExistenceProbe func(pid int) error

// Options 是 identity adapter 的依赖注入点。
type Options struct {
	// Platform 默认 runtime.GOOS。
	Platform string
	// ReadFile 默认 os.ReadFile。
	ReadFile func(path string) ([]byte, error)
	// Probe 默认用 signal 0 探测 PID。
	Probe ExistenceProbe
}

// New 构造 identity adapter。零值 Options 即生产配置。
func New(options Options) Identity {
	platform := options.Platform
	if platform == "" {
		platform = runtime.GOOS
	}
	readFile := options.ReadFile
	if readFile == nil {
		readFile = os.ReadFile
	}
	probe := options.Probe
	if probe == nil {
		probe = probeExistence
	}
	return &observer{platform: platform, readFile: readFile, probe: probe,
		darwinBootSession: readDarwinBootSession, darwinProcess: readDarwinProcess}
}

// defaultTimeout 是平台命令的默认硬超时。
const defaultTimeout = 2 * time.Second

type observer struct {
	platform string
	readFile func(path string) ([]byte, error)
	probe    ExistenceProbe
	// sysctl 读取端口仅用于 darwin 身份边界；单测注入固定内核字段，不依赖真实进程表。
	darwinBootSession func() (string, error)
	darwinProcess     func(int) (darwinBirth, error)
}

// Observe 采集 PID 的平台 birth marker。
//
// 非法 PID 直接返回 malformed-platform-data；平台差异只影响 token 来源，不影响结果分类。
func (o *observer) Observe(pid int) Observation {
	return o.ObserveContext(context.Background(), pid)
}

// ObserveContext 采集一次身份，在平台读取边界检查调用方取消/总预算，不在此处重试。
func (o *observer) ObserveContext(ctx context.Context, pid int) Observation {
	if ctx.Err() != nil {
		return Unknown(ReasonTimeout)
	}
	if pid <= 0 {
		return Unknown(ReasonMalformedPlatformData)
	}
	switch o.platform {
	case "linux":
		return o.observeLinux(pid)
	case "darwin":
		return o.observeDarwin(ctx, pid)
	default:
		return Unknown(ReasonUnsupportedPlatform)
	}
}

// Compare 比较持久化 token 与当前 observation。
//
// 非 live observation 原样返回；任一侧 malformed 返回 unknown/malformed-platform-data；未知 scheme 或
// 两侧 scheme 不同返回 unknown/cross-or-unknown-scheme，绝不当成 reused 授权回收。
func (o *observer) Compare(expectedProcessStartID string, observation Observation) Comparison {
	if observation.Status != StatusLive {
		if observation.Status == StatusMissing {
			return Comparison{Status: ComparisonMissing}
		}
		reason := observation.Reason
		if reason == "" {
			reason = ReasonIOFailed
		}
		return Comparison{Status: ComparisonUnknown, Reason: reason}
	}
	expected := ParseProcessStartID(expectedProcessStartID)
	current := ParseProcessStartID(observation.ProcessStartID)
	if expected.Status == TokenMalformed || current.Status == TokenMalformed {
		return Comparison{Status: ComparisonUnknown, Reason: ReasonMalformedPlatformData}
	}
	if expected.Status != TokenKnown || current.Status != TokenKnown || expected.Scheme != current.Scheme {
		return Comparison{Status: ComparisonUnknown, Reason: ReasonCrossOrUnknownScheme}
	}
	if expected.Token == current.Token {
		return Comparison{Status: ComparisonSame}
	}
	return Comparison{Status: ComparisonReused}
}

// probeMissing 用 signal 0 区分 missing 与 permission/unknown。
//
// 只有内核明确返回 ESRCH 才算 missing；EPERM/EACCES 是权限不足，其他失败一律 unknown。
func (o *observer) probeMissing(pid int) Observation {
	err := o.probe(pid)
	if err == nil {
		return Unknown(ReasonIOFailed)
	}
	if isMissingProcessError(err) {
		return Missing()
	}
	if isPermissionError(err) {
		return Unknown(ReasonPermissionDenied)
	}
	return Unknown(ReasonIOFailed)
}

// ioReason 把平台读取错误折算成稳定 unknown reason。
func ioReason(err error) UnknownReason {
	switch {
	case isPermissionError(err):
		return ReasonPermissionDenied
	case errors.Is(err, os.ErrDeadlineExceeded):
		return ReasonTimeout
	default:
		return ReasonIOFailed
	}
}

// isNotExist 判断读取错误是否表示目标不存在。
func isNotExist(err error) bool { return errors.Is(err, fs.ErrNotExist) }
