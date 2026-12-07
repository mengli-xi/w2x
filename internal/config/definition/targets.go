package definition

import (
	"w2x/internal/session"
)

// Attachments 是 attachment 事务观察端口（生产实现是 internal/session/attach.Service）。
type Attachments interface {
	// Reconcile 收敛既有 pending journal；返回是否真的收敛了一条。
	Reconcile(operationID string) (bool, error)
	// PendingInvolves 判断 pending journal 是否涉及该 Session。
	PendingInvolves(sessionID string) (bool, error)
}

// AmbientTargets 是 Targets 的生产实现。
//
// 它把 session.Resolver 的优先级（`W2X_SESSION` > 最近 workspace attachment）与 attachment 事务的
// reconcile 组合在一起：mutation 在 ambient 解析前必须先收敛 pending journal，否则可能读到事务中间
// 状态的绑定。
type AmbientTargets struct {
	resolver    *session.Resolver
	attachments Attachments
}

// NewAmbientTargets 构造生产目标解析器。
func NewAmbientTargets(resolver *session.Resolver, attachments Attachments) *AmbientTargets {
	return &AmbientTargets{resolver: resolver, attachments: attachments}
}

// Resolve 见 Targets。
func (t *AmbientTargets) Resolve() (*session.Target, error) {
	// 这些命令没有 session positional selector：显式目标只能通过 `W2X_SESSION` 提供。
	return t.resolver.Resolve(nil)
}

// Reconcile 见 Targets。
func (t *AmbientTargets) Reconcile(operationID string) (bool, error) {
	if t.attachments == nil {
		return false, nil
	}
	return t.attachments.Reconcile(operationID)
}

// PendingInvolves 见 Targets。
func (t *AmbientTargets) PendingInvolves(sessionID string) (bool, error) {
	if t.attachments == nil {
		return false, nil
	}
	return t.attachments.PendingInvolves(sessionID)
}
