package lock

import (
	"errors"
	"sort"

	"w2x/internal/protocol"
	"w2x/internal/storage"
)

// ErrDuplicateResource 表示调用方在同一组锁里重复请求了同一个 resource。
var ErrDuplicateResource = errors.New("lock: duplicate lock resource")

// ErrNameLockNesting 表示调用方在同一组锁里把 session-name 锁与 session/attachments 锁混用。
//
// 契约 §3.1.2 只允许 `name lock → kill-audit lock` 的嵌套：`session new` / `kill` 必须先释放
// name 锁再做 session/attachment work。AcquireSet 会同时持有整组锁，因此 name 锁与
// session/attachments 锁同批获取必然构成禁止的嵌套；必须在取得任何一把锁之前拒绝，否则会破坏
// 固定锁序并让两个命令互相卡住。
var ErrNameLockNesting = errors.New("lock: session-name lock cannot be held together with session or attachments locks")

// CanonicalOrder 返回固定的多锁获取顺序。
//
// 规则固定为 attachments → 按 session UUID 升序的 session 锁 → session-name → kill-audit。所有命令
// 都用同一顺序，才不会因为两个命令以相反顺序获取同一组锁而死锁。name 锁只允许与 kill-audit 同批，
// 与 session/attachments 混用返回 ErrNameLockNesting。
func CanonicalOrder(resources []storage.LockResource) ([]storage.LockResource, error) {
	ordered := append([]storage.LockResource(nil), resources...)
	for _, resource := range ordered {
		if err := resource.Validate(); err != nil {
			return nil, err
		}
	}
	sort.SliceStable(ordered, func(left, right int) bool {
		return lockRank(ordered[left]) < lockRank(ordered[right])
	})
	for index := 1; index < len(ordered); index++ {
		if ordered[index].Equal(ordered[index-1]) {
			return nil, ErrDuplicateResource
		}
	}
	hasName := false
	hasSessionOrAttachments := false
	for _, resource := range ordered {
		switch resource.Kind {
		case storage.LockResourceSessionName:
			hasName = true
		case storage.LockResourceSession, storage.LockResourceAttachments:
			hasSessionOrAttachments = true
		}
	}
	if hasName && hasSessionOrAttachments {
		return nil, ErrNameLockNesting
	}
	return ordered, nil
}

// lockRank 生成可比较的稳定排序键：kind 在前，动态段在后。
func lockRank(resource storage.LockResource) string {
	switch resource.Kind {
	case storage.LockResourceAttachments:
		return "0"
	case storage.LockResourceSession:
		return "1:" + resource.SessionID
	case storage.LockResourceSessionName:
		return "2:" + resource.Name
	case storage.LockResourceKillAudit:
		return "3"
	case storage.LockResourceProfile:
		return "5:" + resource.Name
	case storage.LockResourceFeedbackBudget:
		// feedback-budget 是 personal 本地存储锁，不参与 Session 事务；排在所有 Session 资源之后，
		// 让它永远不会与 session/attachments 的固定锁序互相颠倒。
		return "4"
	default:
		return "6"
	}
}

// Set 是一组按固定顺序获取的锁。
type Set struct {
	locker  *Locker
	handles []*Handle
}

// Handles 返回按获取顺序排列的 handle，供 effect 边界逐把复核。
func (s *Set) Handles() []*Handle {
	if s == nil {
		return nil
	}
	return append([]*Handle(nil), s.handles...)
}

// Release 按获取的逆序释放全部锁，并返回每一把锁的结果。
//
// 调用方必须检查结果：Release 不会把失败吞掉，ready 之后的释放失败应降级为 warning/residual。
func (s *Set) Release() []ReleaseResult {
	if s == nil {
		return nil
	}
	results := make([]ReleaseResult, 0, len(s.handles))
	for index := len(s.handles) - 1; index >= 0; index-- {
		results = append(results, s.locker.Release(s.handles[index]))
	}
	return results
}

// AcquireSet 按 CanonicalOrder 依次获取一组锁，每把锁都是“先拿闸门再拿锁”。
//
// 闸门层面的死锁由同一个固定顺序排除：所有调用方都按 attachments → session UUID 升序 → session-name
// → kill-audit 的顺序同时持有闸门与锁，任何进程都不可能持有后面的闸门再去要前面的（反向顺序不存在）。
// 因此可以安全地在整组获取期间一直持有已取得的闸门，与已取得的锁同生命周期。
//
// 任一锁失败时逆序释放已取得的锁（Release 同时释放各自的闸门）后返回该错误，不在半途重试；若回滚
// 释放本身失败，返回 SESSION_LOCK_RELEASE_FAILED 并在 details 里带上原始获取错误码，避免把残留锁
// 隐藏成普通 busy。等待预算与取消源来自 Locker 的 Options，整组获取共享同一次命令预算。
func (l *Locker) AcquireSet(resources []storage.LockResource, operation Operation, operationID string) (*Set, error) {
	ordered, err := CanonicalOrder(resources)
	if err != nil {
		return nil, stateIOError(storage.LockResource{}, operation, "LOCK_ARGUMENT_INVALID")
	}
	handles := make([]*Handle, 0, len(ordered))
	for _, resource := range ordered {
		handle, acquireErr := l.Acquire(resource, operation, operationID)
		if acquireErr != nil {
			if rollbackErr := l.releaseReverse(handles, acquireErr); rollbackErr != nil {
				return nil, rollbackErr
			}
			return nil, acquireErr
		}
		handles = append(handles, handle)
	}
	return &Set{locker: l, handles: handles}, nil
}

// releaseReverse 逆序释放已取得的 handle；全部成功时返回 nil。
func (l *Locker) releaseReverse(handles []*Handle, acquireErr error) error {
	failed := make([]protocol.Object, 0)
	for index := len(handles) - 1; index >= 0; index-- {
		result := l.Release(handles[index])
		if result.Released {
			continue
		}
		failed = append(failed, protocol.Object{
			"resourceKind": string(handles[index].Resource.Kind),
			"operation":    string(handles[index].Operation),
			"reasonCode":   string(result.Reason),
		})
	}
	if len(failed) == 0 {
		return nil
	}
	return releaseFailedError(failed, acquireErr)
}
