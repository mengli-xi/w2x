// Package provision 实现托管 Whistle 实例（candidate）的公共装配：启动计划重建、spawn 前的
// write-ahead 检查、candidate 阶段推进、启动握手/能力 preflight，以及失败时的有界清理。
//
// 它被 `session new`（创建）与 `session start`（重启）共用：两者必须用同一套 checkpoint 顺序、
// 同一条所有权证明链和同一份清理语义，否则同一个 candidate 在创建失败与重启失败时会得到两种
// 不可区分的结果。它不定义 lifecycle status、不写 session.json（持久化通过注入的 Persist/
// PersistStep 回调完成），也不决定“谁该重试、谁该进入 needs-recovery”——那是用例层的策略。
//
// 本包不读环境变量、不读系统时间、不直接执行平台命令：时钟、进程身份、控制客户端、随机源与
// 子进程环境都由调用方注入，因此单测不需要真实 Whistle、网络或进程身份。
package provision

import (
	"context"
	"errors"
	"net"
	"regexp"
	"sort"
	"strconv"
	"time"

	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/install"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// 稳定错误码。
//
// 它们与 `session new` 对外发布的 code 完全一致：同一个失败（例如握手 nonce 不符）不应因为来自
// 创建还是重启而换一个机器可读码。session 级 code（SESSION_STATE_IO_FAILED 等）直接引用
// internal/session 的常量。
const (
	// CodePortInUse 表示用户显式指定的端口已被占用。
	CodePortInUse = "SESSION_PORT_IN_USE"
	// CodePortAllocationFailed 表示自动端口的全部 candidate 都在 ownership 前碰撞。
	CodePortAllocationFailed = "SESSION_PORT_ALLOCATION_FAILED"
	// CodePortProbeFailed 表示端口探测本身失败（不是“被占用”）。
	CodePortProbeFailed = "SESSION_PORT_PROBE_FAILED"
	// CodeStartFailed 表示 w2 start 调用失败或非零退出，或托管进程在端口归属证明之后自行退出。
	CodeStartFailed = "WHISTLE_START_FAILED"
	// CodeStartTimeout 表示共享启动 deadline 内没有完成 ready。
	CodeStartTimeout = "WHISTLE_START_TIMEOUT"
	// CodeIdentityMismatch 表示 identity nonce 无法精确读回，或 Starting metadata 与计划不符。
	CodeIdentityMismatch = "WHISTLE_IDENTITY_MISMATCH"
	// CodeAPIIncompatible 表示 control API 或最小响应结构不兼容。
	CodeAPIIncompatible = "WHISTLE_API_INCOMPATIBLE"
	// CodeCapabilityUnavailable 表示 capture/multiple-choice/rules/baseline 效果不满足。
	CodeCapabilityUnavailable = "WHISTLE_CAPABILITY_UNAVAILABLE"
	// CodePluginUnavailable 表示请求的 allowlist plugin 未发现或被禁用。
	CodePluginUnavailable = "WHISTLE_PLUGIN_UNAVAILABLE"
	// CodeVersionUnsupported 表示已建立 port ownership，但 Whistle 版本与冻结安装不符。
	CodeVersionUnsupported = "WHISTLE_VERSION_UNSUPPORTED"
	// CodeProcessIdentityUnavailable 表示拿不到进程 birth identity。
	CodeProcessIdentityUnavailable = lock.CodeProcessIdentityUnavailable
	// CodeCancelled 与框架的取消错误码一致；取消不等于停止 Session。
	CodeCancelled = protocol.CodeCancelled
	// CodeLockReleaseFailed 与 lock 包的释放失败码一致。
	CodeLockReleaseFailed = lock.CodeReleaseFailed
)

// 启动/回滚阶段名，进入 error details 的 `stage` 字段。
const (
	// StagePrepareState 表示构造或重建 candidate 计划。
	StagePrepareState = "prepare-state"
	// StageSpawn 表示写配置与 spawn。
	StageSpawn = "spawn"
	// StageIdentity 表示读取 Starting metadata 与进程身份。
	StageIdentity = "identity"
	// StagePreflight 表示 identity/capability/baseline 校验。
	StagePreflight = "preflight"
	// StageRollback 表示失败清理。
	StageRollback = "rollback"
)

// ProcessAlreadyGoneMessage 是 stop/kill 共用的告警文案：主进程消失不证明子孙已经退出。
const ProcessAlreadyGoneMessage = "The recorded Whistle process was already gone; no signal was sent. " +
	"Whistle child processes may still be running and will exit after the heartbeat timeout (about 40 seconds)."

// Limits 是 candidate 装配的时间预算。
//
// 默认值与契约一致：启动与 preflight 共用 30 秒单调 deadline，回滚使用独立的 15 秒。
// 单测注入很小的值来覆盖超时/取消路径，不依赖真实等待。
type Limits struct {
	// StartDeadline 是所有 candidate、spawn、preflight 共用的总预算。
	StartDeadline time.Duration
	// RollbackDeadline 是失败清理的独立预算。
	RollbackDeadline time.Duration
	// MetadataPollInterval 是等待 Starting metadata 的初始轮询间隔。
	MetadataPollInterval time.Duration
	// ProbeTimeout 是单次只读 control 探测的硬上限。
	ProbeTimeout time.Duration
}

// DefaultLimits 返回生产时间预算。
func DefaultLimits() Limits {
	return Limits{
		StartDeadline:        30 * time.Second,
		RollbackDeadline:     15 * time.Second,
		MetadataPollInterval: 100 * time.Millisecond,
		ProbeTimeout:         2 * time.Second,
	}
}

// WithDefaults 补齐零值，避免调用方漏设预算导致立即超时。
func (l Limits) WithDefaults() Limits {
	defaults := DefaultLimits()
	if l.StartDeadline <= 0 {
		l.StartDeadline = defaults.StartDeadline
	}
	if l.RollbackDeadline <= 0 {
		l.RollbackDeadline = defaults.RollbackDeadline
	}
	if l.MetadataPollInterval <= 0 {
		l.MetadataPollInterval = defaults.MetadataPollInterval
	}
	if l.ProbeTimeout <= 0 {
		l.ProbeTimeout = defaults.ProbeTimeout
	}
	return l
}

// Deps 是 candidate 装配的全部外部依赖。
//
// 必填：Paths、Process、Identity。其余字段为零值时由 New 补生产默认实现；测试只覆盖自己关心的
// 部分（注入 fake 进程/身份/时钟，不启动真实 Whistle）。
type Deps struct {
	// Paths 是 <HOME>/.w2x/go-v1 布局。
	Paths storage.Paths
	// Process 是 Whistle 进程与控制端口。
	Process WhistleProcess
	// Identity 观察 PID 的 birth token。
	Identity process.Identity
	// IdentityWait 注入身份重读退避；nil 使用可取消 timer。
	IdentityWait func(context.Context, time.Duration) bool
	// Clock 提供状态时间戳；默认系统时钟。
	Clock session.Clock
	// Installation 解析冻结的 Whistle/Node 安装；默认 install.Resolve(install.DefaultDeps())。
	Installation func(ctx context.Context) (install.Installation, error)
	// AllocatePort 分配自动端口；默认 proc.AllocatePort。
	AllocatePort func() (int, error)
	// IsPortAvailable 探测显式端口；默认 proc.IsPortAvailable。
	IsPortAvailable func(port int) (bool, error)
	// ControlClient 构造本地 control 客户端；默认 control.New。
	ControlClient func(port int) (*control.Client, error)
	// Environment 返回调用方环境副本；默认 os.Environ。
	Environment func() []string
	// NewCandidateID 生成安全 candidate 标识；默认随机 hex。
	NewCandidateID func() (string, error)
	// NewStorageSuffix 生成 16-byte random 的 32 位 hex；默认 crypto/rand。
	NewStorageSuffix func() (string, error)
	// NewIdentityNonce 生成 32-byte random base64url；默认 crypto/rand。
	NewIdentityNonce func() (string, error)
	// NewPluginSentinel 生成 disabled 模式使用的不可命中 sentinel；默认 crypto/rand。
	NewPluginSentinel func() (string, error)
	// Limits 是启动/回滚时间预算。
	Limits Limits
}

// New 校验必填依赖并补齐默认实现。
func New(deps Deps) (Deps, error) {
	if deps.Paths.Root() == "" {
		return Deps{}, errors.New("provision: storage paths are required")
	}
	if deps.Process == nil {
		return Deps{}, errors.New("provision: Whistle process port is required")
	}
	if deps.Identity == nil {
		return Deps{}, errors.New("provision: process identity is required")
	}
	if deps.Clock == nil {
		deps.Clock = session.SystemClock{}
	}
	if deps.Installation == nil {
		deps.Installation = func(ctx context.Context) (install.Installation, error) {
			return install.Resolve(ctx, install.DefaultDeps())
		}
	}
	if deps.AllocatePort == nil {
		deps.AllocatePort = proc.AllocatePort
	}
	if deps.IsPortAvailable == nil {
		deps.IsPortAvailable = proc.IsPortAvailable
	}
	if deps.ControlClient == nil {
		deps.ControlClient = control.New
	}
	if deps.Environment == nil {
		deps.Environment = defaultEnvironment
	}
	if deps.NewCandidateID == nil {
		deps.NewCandidateID = randomCandidateID
	}
	if deps.NewStorageSuffix == nil {
		deps.NewStorageSuffix = randomStorageSuffix
	}
	if deps.NewIdentityNonce == nil {
		deps.NewIdentityNonce = randomIdentityNonce
	}
	if deps.NewPluginSentinel == nil {
		deps.NewPluginSentinel = randomPluginSentinel
	}
	deps.Limits = deps.Limits.WithDefaults()
	return deps, nil
}

// LocalError 表示失败发生在本地状态边界（CAS/IO/锁）。
//
// 调用方不得在这种情况下继续删除 artifact 或重写状态：本地写入失败意味着 durable 现场已经
// 与内存不一致，继续清理会把“状态未推进”误当成“外部副作用未发生”。
type LocalError struct {
	// Err 是原始的稳定错误。
	Err error
}

// Error 返回内部错误文本。
func (e *LocalError) Error() string { return e.Err.Error() }

// Unwrap 保留 errors.Is/As 语义。
func (e *LocalError) Unwrap() error { return e.Err }

// IsLocal 判断错误是否来自本地状态边界。
func IsLocal(err error) bool {
	var local *LocalError
	return errors.As(err, &local)
}

// CollisionError 表示 port ownership milestone 之前发现端口上的 listener 不是本次候选。
//
// 只有自动端口路径会用换端口继续；显式端口必须把同一个事实报成 SESSION_PORT_IN_USE。
type CollisionError struct {
	// Reason 是握手给出的稳定原因码。
	Reason string
}

// Error 返回稳定原因码。
func (e *CollisionError) Error() string { return "port collision: " + e.Reason }

// AsCollision 判断错误是否是 milestone 之前的端口碰撞。
func AsCollision(err error) (*CollisionError, bool) {
	var collision *CollisionError
	if errors.As(err, &collision) {
		return collision, true
	}
	return nil, false
}

// Now 返回注入时钟的 canonical UTC 时间串。
func (d Deps) Now() string { return session.FormatTimestamp(d.Clock.Now()) }

// Remaining 返回距离 deadline 的剩余时间；负值表示已超时。
func (d Deps) Remaining(deadline time.Time) time.Duration {
	return deadline.Sub(d.Clock.Now())
}

// Sleep 是可被取消的定时等待；返回 false 表示 ctx 已结束。
func Sleep(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// ContextError 把已结束的 context 映射成 timeout/cancelled。
func ContextError(ctx context.Context) error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return CancelledError()
	}
	return OperationalError(CodeStartTimeout,
		"Whistle did not become ready before the startup deadline", nil)
}

// CancelledError 构造 CLI_COMMAND_CANCELLED；取消不等于停止 Session。
func CancelledError() *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeCancelled, "Command was cancelled", nil)
}

// OperationalError 构造带安全 details 的 operational 错误。
func OperationalError(code, message string, details protocol.Object) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, code, message, details)
}

// HandshakeError 把 proc 的 typed 握手失败映射成稳定错误码。
func HandshakeError(failure *proc.HandshakeFailure) error {
	if failure == nil {
		return nil
	}
	details := protocol.Object{"reasonCode": failure.Reason}
	if failure.Stage != "" {
		details["handshakeStage"] = string(failure.Stage)
	}
	if failure.Detail != "" {
		details["detail"] = failure.Detail
	}
	switch failure.Kind {
	case proc.HandshakeTimeout:
		return OperationalError(CodeStartTimeout, "Whistle did not become ready before the startup deadline", details)
	case proc.HandshakeCancelled:
		return CancelledError()
	case proc.HandshakeVersionUnsupported:
		return OperationalError(CodeVersionUnsupported, "Whistle version does not match the frozen installation", details)
	case proc.HandshakeIdentityMismatch:
		return OperationalError(CodeIdentityMismatch, "Whistle identity could not be verified", details)
	case proc.HandshakeCapabilityUnavailable:
		return OperationalError(CodeCapabilityUnavailable, "Whistle capability preflight failed", details)
	case proc.HandshakePluginUnavailable:
		return OperationalError(CodePluginUnavailable, "Requested Whistle plugin is unavailable", details)
	case proc.HandshakePortOccupied:
		return OperationalError(CodePortInUse, "The requested port is served by another instance", details)
	default:
		return OperationalError(CodeAPIIncompatible, "Whistle control API is incompatible", details)
	}
}

// StateSchemaInvalidError 构造“持久化 candidate 证据不可信”的错误。
//
// 与 session 包同一语义：不尝试就地修复，也不按猜测的路径继续清理。
func StateSchemaInvalidError(field, reason string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, session.CodeStateSchemaInvalid,
		"Session state schema is invalid", protocol.Object{"field": field, "reason": reason}).
		WithHints(protocol.Hint{
			Code:    "SESSION_STATE_RECREATE",
			Kind:    protocol.HintRecovery,
			Message: "Delete that session's data under .w2x/go-v1 and run `w2x session new <name>` again.",
		})
}

// CapResiduals 把 residual 列表限制在 schema 上限内。
func CapResiduals(residuals []session.Residual) []session.Residual {
	if residuals == nil {
		return []session.Residual{}
	}
	if len(residuals) > session.MaxResiduals {
		return residuals[:session.MaxResiduals]
	}
	return residuals
}

// PriorErrorFrom 把稳定错误转换成持久化 priorError。
func PriorErrorFrom(err *protocol.Error) session.PriorError {
	details := map[string]any{}
	for key, value := range err.Details {
		details[key] = value
	}
	return session.PriorError{
		Category: string(err.Category),
		Code:     err.Code,
		Message:  err.Message,
		Details:  details,
	}
}

// ResidualDetails 生成公开的 residual 摘要。
func ResidualDetails(residuals []session.Residual) []protocol.Object {
	out := make([]protocol.Object, 0, len(residuals))
	for _, residual := range residuals {
		item := protocol.Object{"kind": string(residual.Kind), "reasonCode": residual.ReasonCode}
		if residual.Path != nil {
			item["path"] = *residual.Path
		}
		if residual.PID != nil {
			item["pid"] = *residual.PID
		}
		out = append(out, item)
	}
	return out
}

// MapProcResiduals 把 proc 的 residual 列表映射成持久化 residual。
func MapProcResiduals(residuals []proc.Residual) []session.Residual {
	mapped := make([]session.Residual, 0, len(residuals))
	for _, residual := range residuals {
		mapped = append(mapped, mapProcResidual(residual))
	}
	return CapResiduals(mapped)
}

// mapProcResidual 按稳定标签把一个 proc residual 映射成 session residual。
func mapProcResidual(residual proc.Residual) session.Residual {
	switch residual.Kind {
	case proc.ResidualProcess:
		if pid, ok := parsePIDTarget(residual.Target); ok {
			return ProcessResidual(pid, residual.Reason)
		}
		return session.Residual{Kind: session.ResidualProcess, ReasonCode: residual.Reason}
	default:
		kind := session.ResidualConfig
		switch residual.Target {
		case "starting-metadata", "legacy-metadata":
			kind = session.ResidualStartingMetadata
		case "starting-error":
			kind = session.ResidualStartingError
		case "whistle-storage":
			kind = session.ResidualWhistleStorage
		}
		return session.Residual{Kind: kind, ReasonCode: residual.Reason}
	}
}

// parsePIDTarget 解析 proc 的 `pid:<n>` 标签。
func parsePIDTarget(target string) (int, bool) {
	value, ok := cutPrefix(target, "pid:")
	if !ok {
		return 0, false
	}
	pid, err := strconv.Atoi(value)
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// ProcessResidual 构造进程类 residual。
func ProcessResidual(pid int, reason string) session.Residual {
	value := pid
	return session.Residual{Kind: session.ResidualProcess, ReasonCode: reason, PID: &value}
}

// ArtifactResidual 构造 artifact 类 residual。
func ArtifactResidual(kind session.ResidualKind, reason string, path *string) session.Residual {
	return session.Residual{Kind: kind, ReasonCode: reason, Path: path}
}

// MetadataPIDs 返回 metadata 中记录、需要核实是否仍存活的 PID（去重）。
func MetadataPIDs(metadata plan.StartingMetadata) []int {
	pids := make([]int, 0, 2)
	if metadata.HasPID {
		pids = append(pids, metadata.PID)
	}
	if metadata.HasBootstrapPID && (!metadata.HasPID || metadata.BootstrapPID != metadata.PID) {
		pids = append(pids, metadata.BootstrapPID)
	}
	return pids
}

// LocalProxyURLs 返回本机非 loopback IPv4 地址上的代理 URL 快照。
//
// 结果按地址排序并去重，最多 16 个；它是创建时的快照，不承诺后续网络环境不变。没有可用地址时
// 返回空数组（不是 null），让 public DTO 形状稳定。
func LocalProxyURLs(port int) []string {
	interfaces, err := net.Interfaces()
	if err != nil {
		return []string{}
	}
	seen := map[string]struct{}{}
	urls := []string{}
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, addressErr := iface.Addrs()
		if addressErr != nil {
			continue
		}
		for _, address := range addresses {
			ipNet, ok := address.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipNet.IP.To4()
			if ip == nil || ip.IsLoopback() {
				continue
			}
			url := "http://" + ip.String() + ":" + strconv.Itoa(port)
			if _, duplicate := seen[url]; duplicate {
				continue
			}
			seen[url] = struct{}{}
			urls = append(urls, url)
		}
	}
	sort.Strings(urls)
	if len(urls) > session.MaxLanURLs {
		urls = urls[:session.MaxLanURLs]
	}
	return urls
}

// decimalIntegerPattern 是 canonical 十进制整数语法：不允许前导零、符号、空白。
//
// `080`、`+80`、` 80` 都不被接受，避免同一数值出现多种写法，让 Agent 看到的值与实际资源一致。
var decimalIntegerPattern = regexp.MustCompile(`^(?:0|[1-9][0-9]*)$`)

// ParseDecimal 解析可选的 canonical 十进制整数并校验闭区间。
//
// 空串表示未指定（返回 nil, nil）；其它任何非 canonical 形式都直接报稳定 usage 错误，不做 trim、
// 不做进制猜测，也不把非法值交给下游静默修正。
func ParseDecimal(raw string, minimum, maximum int, code, message string) (*int, *protocol.Error) {
	if raw == "" {
		return nil, nil
	}
	if !decimalIntegerPattern.MatchString(raw) {
		return nil, DecimalUsageError(code, message, raw, minimum, maximum)
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < minimum || value > maximum {
		return nil, DecimalUsageError(code, message, raw, minimum, maximum)
	}
	return &value, nil
}

// DecimalUsageError 构造数值型 usage 错误。
func DecimalUsageError(code, message, value string, minimum, maximum int) *protocol.Error {
	return protocol.NewError(protocol.CategoryUsage, code, message, protocol.Object{
		"value":   value,
		"minimum": minimum,
		"maximum": maximum,
	})
}
