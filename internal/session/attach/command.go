package attach

import (
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/workspace"
)

// SelectorInput 是 attach/detach 的原始输入。
type SelectorInput struct {
	// Session 是 attach 的显式 positional selector；detach 不使用它。
	Session string
}

// Outcome 是 attach/detach 的公开结论（data + 诊断，不含终端渲染）。
type Outcome struct {
	// Data 是命令的 data 投影。
	Data any
	// Warnings 是成功但非致命的诊断。
	Warnings []protocol.Warning
	// Hints 是给 Agent 的下一步建议。
	Hints []protocol.Hint
}

// UseCase 是 `session attach` / `session detach` 的唯一编排入口。
//
// 它只解析显式 selector、检查 durable lifecycle/name authority 并调用 attachment service；
// 不执行 Whistle live probe，也不读环境变量（attach/detach 不使用 ambient resolver）。
type UseCase struct {
	deps     Deps
	service  *Service
	resolver *session.Resolver
}

// NewUseCase 校验必填依赖并补齐默认实现。
//
// 默认值只补一次：UseCase 与 Service 必须共用同一份已补齐的 Deps。历史上这里保存了调用方传入的
// 原始 deps，导致 Identity/Clock/NewUUID 仍是 nil，attach 在第一次生成 binding UUID 时就 panic。
// 任何新增依赖都只能通过 Service 的 Deps 补齐，不能在两处各补一遍。
func NewUseCase(deps Deps) (*UseCase, error) {
	service, err := NewService(deps)
	if err != nil {
		return nil, err
	}
	resolved := service.deps
	resolver, err := session.NewResolver(session.ResolverOptions{Repository: resolved.Repository})
	if err != nil {
		return nil, err
	}
	return &UseCase{deps: resolved, service: service, resolver: resolver}, nil
}

// Service 返回底层 attachment service，供 new/kill/lifecycle 复用同一个事务实现。
func (u *UseCase) Service() *Service { return u.service }

// Attach 执行一次 `session attach <session>`。
//
// 目标 lifecycle 准入在锁外先判一次（给出精确错误），事务内部会以 durable state 再判一次。
// running + creationCommit 的 exact-plan finalize 是唯一允许的 marker 特例。
func (u *UseCase) Attach(input SelectorInput) (Outcome, error) {
	selector := input.Session
	target, err := u.resolver.Resolve(&selector)
	if err != nil {
		return Outcome{}, err
	}
	if err := assertAttachLifecycle(target.State); err != nil {
		return Outcome{}, err
	}
	cwd, err := u.deps.Identity.Current()
	if err != nil {
		return Outcome{}, err
	}
	if running, ok := target.State.(*session.RunningState); ok && running.CreationCommit != nil {
		return u.finalizeCreation(running, cwd)
	}
	operationID, err := u.service.newOperationID()
	if err != nil {
		return Outcome{}, err
	}
	bindingID, err := u.deps.NewUUID()
	if err != nil {
		return Outcome{}, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Workspace binding ID could not be generated", nil)
	}
	result, err := u.service.Attach(AttachInput{Target: target.State, OperationID: operationID, BindingID: bindingID})
	if err != nil {
		return attachFailure(result, err, selector)
	}
	warnings := attachmentRecoveryWarnings(result.RecoveredPrevious, result.RecoveredCurrent)
	if result.RemovedOrphans > 0 {
		warnings = append(warnings, orphanWarning(result.RemovedOrphans))
	}
	if result.Changed && result.BindingRoot.Path != result.Cwd.Path {
		warnings = append(warnings, ancestorWarning(result.BindingRoot.Path))
	}
	data := AttachData{
		Changed:         result.Changed,
		Workspace:       WorkspaceRef{Cwd: result.Cwd.Path, BindingRoot: result.BindingRoot.Path},
		PreviousSession: SessionLifecycleOf(result.PreviousState),
		Session:         SessionLifecycleOf(result.State),
		AttachedAt:      result.AttachedAt,
	}
	return Outcome{Data: data, Warnings: warnings, Hints: []protocol.Hint{}}, nil
}

// finalizeCreation 完成 initial `session new` 的 exact-plan finalize。
//
// 只有当前 cwd 与持久化 plan 完全一致才允许；其它 workspace 得到 SESSION_CREATION_COMMIT_PENDING。
// 失败保留 running 实例与 marker，并返回 SESSION_AUTO_ATTACH_FAILED。
func (u *UseCase) finalizeCreation(running *session.RunningState, cwd workspace.Canonical) (Outcome, error) {
	allowed, err := u.service.AttachFromCreationPlan(running, cwd)
	if err != nil || !allowed {
		return Outcome{}, err
	}
	operationID, err := u.service.newOperationID()
	if err != nil {
		return Outcome{}, err
	}
	location, locationErr := workspace.NewDiscovery(u.deps.Identity, u.deps.Bindings, u.deps.Registry)
	var previousState session.State
	if locationErr == nil {
		if located, findErr := location.FindNearest(cwd); findErr == nil && located != nil &&
			located.Binding.SessionID != running.ID {
			previousState, _ = u.deps.Repository.ReadState(located.Binding.SessionID)
		}
	}
	plan := running.CreationCommit.AutoAttachPlan
	finalized, warnings, finalizeErr := u.service.FinalizePendingCreation(running.ID)
	if finalizeErr != nil {
		return Outcome{}, autoAttachFailure(running, operationID, finalizeErr)
	}
	if finalized == nil || finalized.CreationCommit != nil {
		return Outcome{}, protocol.NewError(protocol.CategoryOperational, CodeAutoAttachFailed,
			"Session creation finalization returned an invalid state",
			protocol.Object{"sessionId": running.ID, "lifecycle": string(running.Lifecycle())})
	}
	if plan.BindingRoot != cwd.Path {
		warnings = append(warnings, ancestorWarning(plan.BindingRoot))
	}
	attachedAt := ""
	bindingRoot := workspace.Canonical{Path: plan.BindingRoot, Hash: plan.WorkspaceHash}
	if binding, readErr := u.deps.Bindings.Read(bindingRoot); readErr == nil && binding != nil {
		attachedAt = binding.AttachedAt
	}
	data := AttachData{
		Changed:         true,
		Workspace:       WorkspaceRef{Cwd: cwd.Path, BindingRoot: plan.BindingRoot},
		PreviousSession: SessionLifecycleOf(previousState),
		Session:         SessionLifecycleOf(finalized),
		AttachedAt:      attachedAt,
	}
	return Outcome{Data: data, Warnings: warnings, Hints: []protocol.Hint{}}, nil
}

// Detach 执行一次 `session detach`。
//
// 无 positional：detach 的目标只来自当前 workspace 的最近绑定。找不到绑定是幂等成功 + warning。
func (u *UseCase) Detach() (Outcome, error) {
	operationID, err := u.service.newOperationID()
	if err != nil {
		return Outcome{}, err
	}
	result, err := u.service.Detach(operationID)
	if err != nil {
		return detachFailure(result, err)
	}
	warnings := attachmentRecoveryWarnings(result.RecoveredPrevious, result.RecoveredCurrent)
	hints := []protocol.Hint{}
	var bindingRoot *string
	if result.BindingRoot != nil {
		path := result.BindingRoot.Path
		bindingRoot = &path
	}
	if !result.Changed {
		warnings = append(warnings, warning(WarningNotAttached,
			"No workspace attachment was found for the current directory.", nil))
	}
	if result.EffectiveStateAfter != nil {
		warnings = append(warnings, warning(WarningParentAttachmentActive,
			"A parent workspace attachment is now effective.",
			protocol.Object{"sessionId": result.EffectiveStateAfter.Identity().ID}))
		hints = append(hints, protocol.Hint{
			Code:    "SESSION_DETACH_PARENT",
			Kind:    protocol.HintNextStep,
			Message: "Run `session detach` again from this directory to remove the inherited ancestor binding.",
			Command: protocol.HintCommandOrNil([]string{"session", "detach"}),
		})
	}
	data := DetachData{
		Changed:               result.Changed,
		Workspace:             DetachWorkspaceRef{Cwd: result.Cwd.Path, BindingRoot: bindingRoot},
		DetachedSession:       SessionLifecycleOf(result.DetachedState),
		EffectiveSessionAfter: SessionLifecycleOf(result.EffectiveStateAfter),
	}
	return Outcome{Data: data, Warnings: warnings, Hints: hints}, nil
}

// attachFailure 把 attach 失败折算成稳定错误，并保留可公开的诊断。
func attachFailure(result AttachResult, err error, selector string) (Outcome, error) {
	pe := protocol.FromError(err)
	if pe == nil {
		return Outcome{}, err
	}
	if result.RemovedOrphans > 0 {
		pe.Details["removedOrphans"] = result.RemovedOrphans
	}
	if shouldRetryAttachment(pe.Code) {
		pe.WithHints(attachRetryHint([]string{"session", "attach"}, selector))
	}
	if pe.Code == CodeCreationCommitPending {
		pe.WithHints(newSessionHintFromDetails(pe))
	}
	return Outcome{}, pe
}

// detachFailure 把 detach 失败折算成稳定错误。
func detachFailure(result DetachResult, err error) (Outcome, error) {
	pe := protocol.FromError(err)
	if pe == nil {
		return Outcome{}, err
	}
	if shouldRetryAttachment(pe.Code) {
		pe.WithHints(attachRetryHint([]string{"session", "detach"}))
	}
	if pe.Code == CodeCreationCommitPending {
		pe.WithHints(newSessionHintFromDetails(pe))
	}
	return Outcome{}, pe
}

// autoAttachFailure 把 initial attachment 失败包装成 SESSION_AUTO_ATTACH_FAILED。
//
// 它不停止或删除已经健康的 Whistle 实例：Session 仍是 running，只是 marker 还没清。
func autoAttachFailure(state *session.RunningState, operationID string, cause error) error {
	pe := protocol.FromError(cause)
	details := protocol.Object{
		"sessionCreated": true,
		"sessionId":      state.ID,
		"lifecycle":      string(state.Lifecycle()),
		"proxyReady":     true,
		"attached":       false,
		"operationId":    operationID,
	}
	if pe != nil {
		details["reasonCode"] = pe.Code
	}
	return protocol.Wrap(cause, protocol.CategoryOperational, CodeAutoAttachFailed,
		"Session is running, but its workspace attachment could not be finalized", details).
		WithHints(newSessionHint(state.Name))
}

// shouldRetryAttachment 判断是否需要给出“重试同一命令”的 hint。
func shouldRetryAttachment(code string) bool {
	return code == CodeTransactionIncomplete || code == CodeRecoveryFailed || code == CodeRecoveryRequired
}

// newSessionHintFromDetails 从错误 details 里尽力给出同名 new 的 recovery hint。
func newSessionHintFromDetails(pe *protocol.Error) protocol.Hint {
	name, _ := pe.Details["name"].(string)
	if name == "" {
		return newSessionHint("")
	}
	return newSessionHint(name)
}

// attachmentRecoveryWarnings 把恢复事实投影成 warning。
func attachmentRecoveryWarnings(previous, current bool) []protocol.Warning {
	warnings := []protocol.Warning{}
	if previous {
		warnings = append(warnings, warning(WarningAttachmentRecovered,
			"Recovered a previous workspace attachment transaction before applying this change.", nil))
	}
	if current {
		warnings = append(warnings, warning(WarningTransactionRecovered,
			"Recovered this workspace attachment transaction after an interrupted write.", nil))
	}
	return warnings
}

// orphanWarning 构造容量回收 warning。
func orphanWarning(count int) protocol.Warning {
	return warning(WarningOrphansRemoved,
		"Removed workspace attachments whose canonical paths no longer exist.",
		protocol.Object{"count": count})
}

// ancestorWarning 构造“更新的是祖先绑定”的 warning。
func ancestorWarning(bindingRoot string) protocol.Warning {
	return warning(WarningAncestorAttachment,
		"Updated an ancestor workspace attachment that may affect descendant directories.",
		protocol.Object{"bindingRoot": bindingRoot})
}
