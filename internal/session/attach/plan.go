package attach

import (
	"w2x/internal/session"
	"w2x/internal/session/workspace"
)

// AutoAttachPlanFor 计算 `session new` 首次 durable 写入要冻结的 canonical workspace 计划。
//
// 它先按事务协议收敛 pending journal（`new` 是 mutation，不能让规划踩在半个事务上），再用稳定
// 窗口发现最近 binding：命中祖先时把 bindingRoot 定为该祖先，并冻结其 forward digest 作为
// expected precondition；没有绑定时为精确 cwd 新建。
//
// 失败时 `new` 还没有任何外部副作用，因此可以直接返回错误让调用方放弃本次创建。
func (s *Service) AutoAttachPlanFor(operationID, bindingID string) (session.AutoAttachPlan, error) {
	if _, err := s.coordinator.Reconcile(operationID); err != nil {
		return session.AutoAttachPlan{}, err
	}
	located, err := s.discovery.Nearest()
	if err != nil {
		return session.AutoAttachPlan{}, err
	}
	cwd, err := s.deps.Identity.Current()
	if err != nil {
		return session.AutoAttachPlan{}, err
	}
	plan := session.AutoAttachPlan{
		OperationID:   operationID,
		BindingID:     bindingID,
		Cwd:           cwd.Path,
		BindingRoot:   cwd.Path,
		WorkspaceHash: cwd.Hash,
	}
	if located == nil {
		return plan, nil
	}
	binding := located.Binding
	digest, err := workspace.BindingDigest(&binding)
	if err != nil {
		return session.AutoAttachPlan{}, err
	}
	plan.BindingRoot = located.Workspace.Path
	plan.WorkspaceHash = located.Workspace.Hash
	plan.ExpectedBindingDigest = digest
	return plan, nil
}
