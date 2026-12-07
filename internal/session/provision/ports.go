package provision

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"os"
	"strings"

	"w2x/internal/process"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// Locks 是 session mutation 锁的窄端口。
//
// 生产实现是 internal/storage/lock.Locker；测试注入内存实现，因为真实锁获取要求采集自身
// processStartId，受限环境（禁止 /bin/ps）无法提供。本包不决定锁序，只把锁句柄透传给调用方。
type Locks interface {
	// Acquire 以非阻塞方式获取一把锁。
	Acquire(resource storage.LockResource, operation lock.Operation, operationID string) (*lock.Handle, error)
	// AssertOwned 在 effect 边界复核锁仍然属于该 handle。
	AssertOwned(handle *lock.Handle) error
	// Release 释放锁并返回可诊断结果，调用方不得忽略失败。
	Release(handle *lock.Handle) lock.ReleaseResult
}

// WhistleProcess 是 candidate 装配需要的 Whistle 进程与控制端口。
//
// 生产实现是 ProcAdapter（包装 internal/whistle/proc）；fake 实现让单测不启动任何进程。
// 这些方法都不写 session state：checkpoint 顺序由用例负责。
type WhistleProcess interface {
	// EnsureRuntimeDirs 创建 runtime/starting 与 runtime/configs。
	EnsureRuntimeDirs(p plan.Plan) error
	// CheckCandidateArtifactsAbsent 证明 spawn 前 config/metadata/error/storage 都不存在。
	CheckCandidateArtifactsAbsent(p plan.Plan) error
	// WriteConfig 以 0600 独占写入 generated config。
	WriteConfig(p plan.Plan) error
	// ReadStartingMetadata 读取 canonical Starting metadata 摘要。
	ReadStartingMetadata(p plan.Plan) (plan.StartingMetadata, bool, error)
	// LegacyMetadataPresent 报告 legacy metadata fallback 是否存在。
	LegacyMetadataPresent(p plan.Plan) (bool, error)
	// Start 用冻结的 Node 与 argv spawn 托管 Whistle。
	Start(ctx context.Context, p plan.Plan) (proc.ProcessResult, error)
	// AwaitPortOwnership 轮询到 storage 匹配（port ownership milestone）。
	AwaitPortOwnership(ctx context.Context, p plan.Plan, client *control.Client) (proc.OwnershipProbe, *proc.HandshakeFailure)
	// Preflight 在 milestone 之后完成 identity/capability/baseline 验证。
	Preflight(ctx context.Context, p plan.Plan, client *control.Client, owned proc.OwnershipProbe) (proc.HandshakeObservation, *proc.HandshakeFailure)
	// Stop 在所有权证明成立后安全停止实例。
	Stop(ctx context.Context, p plan.Plan, client *control.Client) (proc.StopResult, error)
}

// ProcAdapter 把 internal/whistle/proc 的适配器与 owned-artifact 包级函数组合成 WhistleProcess。
//
// 它不缓存任何状态：每次调用都重新校验计划并重新证明所有权。
type ProcAdapter struct {
	// Adapter 执行 spawn/握手/stop；nil 时使用生产默认依赖。
	Adapter *proc.Adapter
}

// adapter 返回可用的进程适配器。
func (p ProcAdapter) adapter() *proc.Adapter {
	if p.Adapter != nil {
		return p.Adapter
	}
	return proc.New(proc.Options{})
}

// EnsureRuntimeDirs 见 WhistleProcess。
func (ProcAdapter) EnsureRuntimeDirs(pl plan.Plan) error { return proc.EnsureRuntimeDirs(pl) }

// CheckCandidateArtifactsAbsent 见 WhistleProcess。
func (ProcAdapter) CheckCandidateArtifactsAbsent(pl plan.Plan) error {
	return proc.CheckCandidateArtifactsAbsent(pl)
}

// WriteConfig 见 WhistleProcess。
func (ProcAdapter) WriteConfig(pl plan.Plan) error { return proc.WriteConfig(pl) }

// ReadStartingMetadata 见 WhistleProcess。
func (ProcAdapter) ReadStartingMetadata(pl plan.Plan) (plan.StartingMetadata, bool, error) {
	return proc.ReadStartingMetadata(pl)
}

// LegacyMetadataPresent 见 WhistleProcess。
func (ProcAdapter) LegacyMetadataPresent(pl plan.Plan) (bool, error) {
	return proc.LegacyMetadataPresent(pl)
}

// Start 见 WhistleProcess。
func (p ProcAdapter) Start(ctx context.Context, pl plan.Plan) (proc.ProcessResult, error) {
	return p.adapter().Start(ctx, pl)
}

// AwaitPortOwnership 见 WhistleProcess。
func (p ProcAdapter) AwaitPortOwnership(
	ctx context.Context,
	pl plan.Plan,
	client *control.Client,
) (proc.OwnershipProbe, *proc.HandshakeFailure) {
	return p.adapter().AwaitPortOwnership(ctx, pl, client)
}

// Preflight 见 WhistleProcess。
func (p ProcAdapter) Preflight(
	ctx context.Context,
	pl plan.Plan,
	client *control.Client,
	owned proc.OwnershipProbe,
) (proc.HandshakeObservation, *proc.HandshakeFailure) {
	return p.adapter().Preflight(ctx, pl, client, owned)
}

// Stop 见 WhistleProcess。
func (p ProcAdapter) Stop(ctx context.Context, pl plan.Plan, client *control.Client) (proc.StopResult, error) {
	return p.adapter().Stop(ctx, pl, client)
}

// ProveOwnership 证明端口上的实例与计划属于同一 incarnation。
//
// 它不属于 candidate 装配本身，但生产适配器与 fake 共用同一对象更省事，因此放在这里；
// `session stop` 用它做 signal 之前的所有权证明。
func (p ProcAdapter) ProveOwnership(
	ctx context.Context,
	pl plan.Plan,
	client *control.Client,
) (proc.Ownership, *proc.ProofFailure) {
	return p.adapter().ProveOwnership(ctx, pl, client)
}

// defaultEnvironment 返回调用方环境的副本。
func defaultEnvironment() []string { return os.Environ() }

// randomStorageSuffix 生成 16-byte random 的 32 位 lowercase hex。
func randomStorageSuffix() (string, error) { return randomHex(16) }

// randomCandidateID 生成安全单段 candidate 标识。
func randomCandidateID() (string, error) {
	token, err := randomHex(6)
	if err != nil {
		return "", err
	}
	return "cand-" + token, nil
}

// randomIdentityNonce 生成 32-byte random 的 base64url-without-padding identity nonce。
func randomIdentityNonce() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

// randomPluginSentinel 生成 disabled 模式使用的不可命中 protocol sentinel。
//
// Whistle 把 `allowPluginList: []` 解析成 undefined，无法排除 dev plugins；只有随机、合法、不可
// 命中的 protocol 才能让最终 registry 为空。
func randomPluginSentinel() (string, error) {
	token, err := randomHex(8)
	if err != nil {
		return "", err
	}
	return "w2xsentinel-" + token, nil
}

// randomHex 生成 n 字节随机数的 lowercase hex。
func randomHex(n int) (string, error) {
	buffer := make([]byte, n)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

// cutPrefix 是 strings.CutPrefix 的本地包装，避免在多个小文件里重复导入 strings。
func cutPrefix(value, prefix string) (string, bool) { return strings.CutPrefix(value, prefix) }

// Identity 断言：ProcAdapter 必须实现本包全部端口（编译期检查，避免漏方法时才在调用点发现）。
var _ WhistleProcess = ProcAdapter{}

// Identity 断言：生产身份实现必须满足 Deps 的要求。
var _ process.Identity = process.New(process.Options{})
