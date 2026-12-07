package workspace

import (
	"w2x/internal/protocol"
	"w2x/internal/session"
)

// Located 是 nearest discovery 的稳定结果。
type Located struct {
	// Workspace 是实际命中的 canonical ancestor（可能不是 cwd 本身）。
	Workspace Canonical
	// Binding 是该祖先上的 forward binding。
	Binding Binding
}

// RegistryObserver 只观察 canonical epoch/journal；discovery 不持锁、不写入或清理文件。
type RegistryObserver interface {
	Observe() (Observation, error)
}

// Discovery 实现“从 cwd 向上找最近 binding”的只读发现。
//
// 它不做 reconcile：只读命令不修任何东西。为了保证不把“事务进行到一半”的 binding 当成事实，
// 它在读取前后各观察一次 epoch/journal，只有窗口内 epoch 未变、没有 pending journal 且仍是
// stable 时才接受结果；否则在有限次数内重试，仍不稳定就安全失败。
type Discovery struct {
	identity Identity
	bindings *Repository
	registry RegistryObserver
	// Retries 是稳定窗口的重试次数；<=0 时使用默认 2 次。
	Retries int
}

// NewDiscovery 构造只读发现器。
func NewDiscovery(identity Identity, bindings *Repository, registry RegistryObserver) (*Discovery, error) {
	if identity == nil || bindings == nil || registry == nil {
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Workspace discovery dependencies are incomplete", nil)
	}
	return &Discovery{identity: identity, bindings: bindings, registry: registry}, nil
}

// FindNearest 在给定 workspace 上执行 nearest-parent binding 查找。
//
// 它不做 epoch/journal 稳定性检查：调用方（attach/detach 事务）必须已经持有 attachments 锁，
// 此时没有并发 writer 能发布新 binding。
func (d *Discovery) FindNearest(base Canonical) (*Located, error) {
	ancestors, err := Ancestors(base)
	if err != nil {
		return nil, err
	}
	for _, candidate := range ancestors {
		binding, err := d.bindings.Read(candidate)
		if err != nil {
			return nil, err
		}
		if binding == nil {
			continue
		}
		return &Located{Workspace: candidate, Binding: *binding}, nil
	}
	return nil, nil
}

// Current 解析当前 cwd 的 canonical workspace。
func (d *Discovery) Current() (Canonical, error) { return d.identity.Current() }

// Nearest 返回稳定窗口内最近的 binding。
//
// 没有 binding 返回 (nil, nil)。pending journal、epoch 在窗口内变化或 epoch/journal 组合
// 无法解释时返回稳定错误，调用方必须安全失败而不是猜测一个目标。
func (d *Discovery) Nearest() (*Located, error) {
	base, err := d.identity.Current()
	if err != nil {
		return nil, err
	}
	attempts := d.Retries
	if attempts <= 0 {
		attempts = 2
	}
	var lastErr error
	for attempt := 0; attempt <= attempts; attempt++ {
		located, retry, err := d.attempt(base)
		if err == nil {
			return located, nil
		}
		lastErr = err
		if !retry {
			return nil, err
		}
	}
	return nil, lastErr
}

// attempt 执行一次 seqlock 窗口读取。
//
// retry=true 表示窗口不稳定（epoch 变了或 journal 在读取期间发布/删除），值得重试；
// false 表示结构性失败（pending journal、损坏记录、cwd 不可用），重试没有意义。
func (d *Discovery) attempt(base Canonical) (*Located, bool, error) {
	before, err := d.registry.Observe()
	if err != nil {
		return nil, false, err
	}
	if before.HasPending() {
		return nil, false, RecoveryRequiredError("pending-transaction")
	}
	located, err := d.FindNearest(base)
	if err != nil {
		return nil, false, err
	}
	after, err := d.registry.Observe()
	if err != nil {
		// 读取期间 epoch 与 journal 组合变得无法解释：可能是并发收尾，值得重试一次。
		return nil, true, err
	}
	if after.HasPending() || after.StableValue() != before.StableValue() {
		return nil, true, RecoveryRequiredError("snapshot-unstable")
	}
	return located, false, nil
}

// NearestAttachment 实现 session.WorkspaceAttachments 端口。
func (d *Discovery) NearestAttachment() (*session.WorkspaceAttachment, error) {
	located, err := d.Nearest()
	if err != nil {
		return nil, err
	}
	if located == nil {
		return nil, nil
	}
	attachment := ProjectWorkspaceAttachment(located.Binding)
	return &attachment, nil
}

// 编译期断言：Discovery 必须满足目标解析端口。
var _ session.WorkspaceAttachments = (*Discovery)(nil)

// Snapshot 是一次只读 attachment 注册表观察的结论。
//
// 它只描述“哪些 Session 的绑定此刻无法被证明”，不返回 count/path：只读查询不能 reconcile，也不能
// 把半个事务当成已验证事实。
type Snapshot struct {
	// PendingIDs 是处于 pending 事务中的 Session；空表示请求的 Session 都处于 stable 状态。
	PendingIDs []string
	// Reason 是稳定原因：pending-transaction 或 snapshot-unstable。
	Reason string
}

// Pending 判断某个 Session 是否处于 pending 事务中。
func (s Snapshot) Pending(sessionID string) bool {
	for _, candidate := range s.PendingIDs {
		if candidate == sessionID {
			return true
		}
	}
	return false
}

// AnyPending 判断快照中是否存在无法证明的 Session。
func (s Snapshot) AnyPending() bool { return len(s.PendingIDs) > 0 }

// AttachmentSnapshot 在稳定窗口内观察 attachment 注册表，供只读 status/list 使用。
//
// 它绝不 reconcile、不获取 mutation 锁、不写文件：
//   - pending journal 涉及请求的 Session 时，把这些 ID 标记为 pending-transaction；
//   - odd epoch 但没有 journal（commit 前的崩溃窗口）无法判断涉及谁，conservative 地标记全部请求 ID；
//   - 两次观察之间 epoch 变化或 journal 出现/消失，说明读取跨过了一次合法发布，重试至多 2 次，
//     仍不稳定则标记全部请求 ID 为 snapshot-unstable。
//
// 未在 journal 中出现的 Session 保持 stable：无关事务不应让一个只读查询整体失败。
func (d *Discovery) AttachmentSnapshot(sessionIDs []string) (Snapshot, error) {
	attempts := d.Retries
	if attempts <= 0 {
		attempts = 2
	}
	requested := make([]string, 0, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		if sessionID != "" {
			requested = append(requested, sessionID)
		}
	}
	var lastErr error
	for attempt := 0; attempt <= attempts; attempt++ {
		before, err := d.registry.Observe()
		if err != nil {
			lastErr = err
			continue
		}
		after, err := d.registry.Observe()
		if err != nil {
			lastErr = err
			continue
		}
		if before.StableValue() != after.StableValue() || before.HasPending() != after.HasPending() {
			continue
		}
		if !after.HasPending() {
			return Snapshot{}, nil
		}
		if after.Journal != nil {
			pending := make([]string, 0, len(requested))
			for _, sessionID := range requested {
				for _, entry := range after.Journal.Sessions {
					if entry.SessionID == sessionID {
						pending = append(pending, sessionID)
						break
					}
				}
			}
			if len(pending) == 0 {
				// pending journal 与请求的 Session 无关：它们仍是 stable 的。
				return Snapshot{}, nil
			}
			return Snapshot{PendingIDs: pending, Reason: "pending-transaction"}, nil
		}
		// odd epoch 且没有 journal：无法判断这次事务涉及谁。
		return Snapshot{PendingIDs: requested, Reason: "pending-transaction"}, nil
	}
	if lastErr != nil {
		return Snapshot{}, lastErr
	}
	return Snapshot{PendingIDs: requested, Reason: "snapshot-unstable"}, nil
}
