package attach

import (
	"sort"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/workspace"
)

// mutationInput 描述一次“forward binding + 至多两个 reverse index”的 exact-final 变更。
type mutationInput struct {
	// target 是获得/失去绑定的 Session（总是第一个 journal session）。
	target session.State
	// bindingRoot 是目标 workspace 绑定的 ancestors 层级。
	bindingRoot workspace.Canonical
	// currentBinding 是 bindingRoot 上已存在的绑定（rebind/new-commit 时非 nil）。
	currentBinding *workspace.Binding
	// bindingID 是本次绑定的 UUID（removeOnly 时忽略）。
	bindingID string
	// operationID 是事务 operation。
	operationID string
	// kind 是 journal 种类。
	kind workspace.JournalKind
	// orphans 是容量回收要删除的 orphan 绑定。
	orphans []orphan
	// removeOnly 表示这次变更不新增绑定，只删除 currentBinding/orphans。
	removeOnly bool
	// advanceMarker 非 nil 时把 running.creationCommit 推进到 attachment-verified-name-pending。
	advanceMarker *session.CreationCommit
}

// mutation 是一次 exact-final 变更的构建结果。
type mutation struct {
	// journal 是待发布的 journal。
	journal workspace.Journal
	// finalState 是 target 的 final state。
	finalState session.State
	// previousState 是被 rebind 的旧 Session 的 final state（没有时为 nil）。
	previousState session.State
	// attachedAt 是本次绑定的时间；removeOnly 时为空。
	attachedAt string
}

// buildMutation 组装 bounded exact-final journal。
//
// 它同时收集“未变更的 reverse 条目”：journal 图必须闭合，因此这些条目的 forward binding 必须
// 以 expected == final 的形式出现在同一批次里。任何缺失/不匹配都按 corruption fail closed，
// 不做静默修复。
func (s *Service) buildMutation(input mutationInput) (mutation, error) {
	target := input.target
	meta := target.Identity()
	if err := withinRecoveryCap(target); err != nil {
		return mutation{}, err
	}
	orphanIDs := make(map[string]struct{}, len(input.orphans))
	orphanHashes := make(map[string]struct{}, len(input.orphans))
	for _, item := range input.orphans {
		orphanIDs[item.attachment.BindingID] = struct{}{}
		orphanHashes[item.attachment.WorkspaceHash] = struct{}{}
	}
	// target 会失去当前绑定（detach 删除它；rebind 把它从旧 Session 移除），因此先剔除它。
	if input.currentBinding != nil && input.currentBinding.SessionID == meta.ID {
		orphanIDs[input.currentBinding.BindingID] = struct{}{}
	}
	retained := make([]session.Attachment, 0, len(meta.Attachments))
	for _, attachment := range meta.Attachments {
		if _, removed := orphanIDs[attachment.BindingID]; removed {
			continue
		}
		retained = append(retained, attachment)
	}
	if !input.removeOnly && len(retained) >= session.MaxAttachments {
		// 16 条是正常上限：必须在写 journal 之前拒绝，原绑定保持不变。
		return mutation{}, attachmentLimitError(0)
	}
	network := workspace.JournalBinding{}
	var finalBinding *workspace.Binding
	var attachedAt string
	if !input.removeOnly {
		now := s.now()
		attachedAt = now
		finalBinding = &workspace.Binding{
			SchemaVersion: workspace.BindingSchemaVersion,
			BindingID:     input.bindingID,
			WorkspacePath: input.bindingRoot.Path,
			WorkspaceHash: input.bindingRoot.Hash,
			SessionID:     meta.ID,
			SessionName:   meta.Name,
			AttachedAt:    now,
		}
		if _, duplicate := orphanHashes[input.bindingRoot.Hash]; duplicate {
			return mutation{}, bindingCorrupt("target-workspace-orphan")
		}
		for _, attachment := range retained {
			if attachment.WorkspaceHash == input.bindingRoot.Hash {
				return mutation{}, bindingCorrupt("target-workspace-duplicate")
			}
		}
		retained = append(retained, workspace.ProjectAttachment(*finalBinding))
	}
	targetAttachments := sortedAttachments(retained)
	finalTarget, err := cloneWithAttachments(target, targetAttachments, s.now())
	if err != nil {
		return mutation{}, err
	}
	if input.advanceMarker != nil {
		running, ok := finalTarget.(*session.RunningState)
		if !ok {
			return mutation{}, bindingCorrupt("new-commit-state")
		}
		advanced := *input.advanceMarker
		advanced.Phase = "attachment-verified-name-pending"
		running.CreationCommit = &advanced
	}
	targetSession, err := s.journalSession(target, finalTarget)
	if err != nil {
		return mutation{}, err
	}
	sessions := []workspace.JournalSession{targetSession}
	// 被改绑的旧 Session 必须在同一批次里移除自己的 reverse 条目。
	var previousState session.State
	if input.currentBinding != nil && input.currentBinding.SessionID != meta.ID {
		previous, err := s.readRequired(input.currentBinding.SessionID)
		if err != nil {
			return mutation{}, err
		}
		if err := withinRecoveryCap(previous); err != nil {
			return mutation{}, err
		}
		if err := assertExactReverse(previous, input.currentBinding); err != nil {
			return mutation{}, err
		}
		remaining := make([]session.Attachment, 0, len(previous.Identity().Attachments))
		for _, attachment := range previous.Identity().Attachments {
			if attachment.BindingID == input.currentBinding.BindingID {
				continue
			}
			remaining = append(remaining, attachment)
		}
		finalPrevious, err := cloneWithAttachments(previous, sortedAttachments(remaining), s.now())
		if err != nil {
			return mutation{}, err
		}
		previousState = finalPrevious
		previousSession, err := s.journalSession(previous, finalPrevious)
		if err != nil {
			return mutation{}, err
		}
		sessions = append(sessions, previousSession)
	}
	if len(sessions) > workspace.MaxJournalSessions {
		return mutation{}, bindingCorrupt("journal-session-cap")
	}
	if !input.removeOnly {
		expectedDigest, err := workspace.BindingDigest(input.currentBinding)
		if err != nil {
			return mutation{}, err
		}
		finalDigest, err := workspace.BindingDigest(finalBinding)
		if err != nil {
			return mutation{}, err
		}
		network = workspace.JournalBinding{
			BindingID:             finalBinding.BindingID,
			WorkspacePath:         finalBinding.WorkspacePath,
			WorkspaceHash:         finalBinding.WorkspaceHash,
			ExpectedBindingDigest: expectedDigest,
			FinalBindingDigest:    finalDigest,
			FinalBinding:          finalBinding,
		}
	} else if input.currentBinding != nil {
		expectedDigest, err := workspace.BindingDigest(input.currentBinding)
		if err != nil {
			return mutation{}, err
		}
		network = workspace.JournalBinding{
			BindingID:             input.currentBinding.BindingID,
			WorkspacePath:         input.currentBinding.WorkspacePath,
			WorkspaceHash:         input.currentBinding.WorkspaceHash,
			ExpectedBindingDigest: expectedDigest,
			FinalBindingDigest:    nil,
			FinalBinding:          nil,
		}
	}
	mutations := make([]workspace.JournalBinding, 0, 1+len(input.orphans))
	if network.WorkspaceHash != "" {
		mutations = append(mutations, network)
	}
	for _, item := range input.orphans {
		expectedDigest, err := workspace.BindingDigest(item.binding)
		if err != nil {
			return mutation{}, err
		}
		mutations = append(mutations, workspace.JournalBinding{
			BindingID:             item.attachment.BindingID,
			WorkspacePath:         item.attachment.WorkspacePath,
			WorkspaceHash:         item.attachment.WorkspaceHash,
			ExpectedBindingDigest: expectedDigest,
			FinalBindingDigest:    nil,
			FinalBinding:          nil,
		})
	}
	finalStates := make([]session.State, 0, len(sessions))
	for _, entry := range sessions {
		state := finalTarget
		if entry.SessionID != meta.ID {
			if previousState == nil {
				return mutation{}, bindingCorrupt("journal-session-missing")
			}
			state = previousState
		}
		finalStates = append(finalStates, state)
	}
	bindings, err := s.buildExactFinalBindings(finalStates, mutations)
	if err != nil {
		return mutation{}, err
	}
	journal := workspace.Journal{
		SchemaVersion: workspace.JournalSchemaVersion,
		OperationID:   input.operationID,
		Kind:          input.kind,
		CreatedAt:     s.now(),
		Sessions:      sessions,
		Bindings:      bindings,
	}
	if err := workspace.ValidateJournal(journal); err != nil {
		return mutation{}, err
	}
	return mutation{
		journal:       journal,
		finalState:    finalTarget,
		previousState: previousState,
		attachedAt:    attachedAt,
	}, nil
}

// buildExactFinalBindings 为所有未被显式变更的 reverse 条目补上 expected == final 的 binding。
//
// journal 图闭合要求每条 final reverse 都有一条对应 forward；未变更的绑定必须仍然 exact，
// 否则不能把这份 journal 当作可重放的 exact-final 目标。
func (s *Service) buildExactFinalBindings(
	finalStates []session.State,
	mutations []workspace.JournalBinding,
) ([]workspace.JournalBinding, error) {
	entries := append([]workspace.JournalBinding(nil), mutations...)
	mutated := make(map[string]struct{}, len(mutations))
	for _, entry := range mutations {
		mutated[entry.WorkspaceHash] = struct{}{}
	}
	for _, state := range finalStates {
		meta := state.Identity()
		for _, attachment := range meta.Attachments {
			if _, skip := mutated[attachment.WorkspaceHash]; skip {
				continue
			}
			canonical := workspace.Canonical{
				Path: attachment.WorkspacePath,
				Hash: attachment.WorkspaceHash,
			}
			binding, err := s.deps.Bindings.Read(canonical)
			if err != nil {
				return nil, err
			}
			if binding == nil || binding.SessionID != meta.ID {
				return nil, bindingCorrupt("untouched-binding-absent")
			}
			if err := assertExactReverse(state, binding); err != nil {
				return nil, err
			}
			digest, err := workspace.BindingDigest(binding)
			if err != nil {
				return nil, err
			}
			entries = append(entries, workspace.JournalBinding{
				BindingID:             binding.BindingID,
				WorkspacePath:         binding.WorkspacePath,
				WorkspaceHash:         binding.WorkspaceHash,
				ExpectedBindingDigest: digest,
				FinalBindingDigest:    digest,
				FinalBinding:          binding,
			})
		}
	}
	if len(entries) > workspace.MaxJournalBindings {
		return nil, workspace.RecoveryLimitError()
	}
	sort.SliceStable(entries, func(left, right int) bool {
		return entries[left].WorkspaceHash < entries[right].WorkspaceHash
	})
	return entries, nil
}

// journalSession 构造 journal 的 expected/final 对。
//
// 摘要与 final state 字节必须出自同一份 canonical 编码；任何编码失败都让整次规划失败，不能
// 用空 digest 或 "null" state 掩盖（那会让 journal 无法被 ValidateJournal 接受）。
func (s *Service) journalSession(expected, final session.State) (workspace.JournalSession, error) {
	expectedDigest, err := workspace.DigestOfState(expected)
	if err != nil {
		return workspace.JournalSession{}, err
	}
	finalDigest, err := workspace.DigestOfState(final)
	if err != nil {
		return workspace.JournalSession{}, err
	}
	document, err := session.EncodeState(final)
	if err != nil {
		return workspace.JournalSession{}, err
	}
	return workspace.JournalSession{
		SessionID: expected.Identity().ID,
		Expected: workspace.JournalStateRef{
			Revision:    expected.Identity().Revision,
			StateDigest: expectedDigest,
		},
		Final: workspace.JournalStateFinal{
			Revision:    final.Identity().Revision,
			StateDigest: finalDigest,
			State:       document,
		},
	}, nil
}

// admitMutation 在 journal 与会话锁都取得后复核准入。
//
// attach/rebind 要求目标仍可 attach、且所有受影响 Session 都没有 pending creation marker；
// new-commit 只豁免“本次 operation 自己的目标 running marker”。
func (s *Service) admitMutation(journal *workspace.Journal, targetID string) error {
	for _, entry := range journal.Sessions {
		current, err := s.readRequired(entry.SessionID)
		if err != nil {
			return err
		}
		if current.Identity().ID == targetID {
			if err := assertAttachLifecycle(current); err != nil {
				return err
			}
		}
		if journal.Kind == workspace.KindNewCommit && current.Identity().ID == targetID {
			running, ok := current.(*session.RunningState)
			if ok && running.CreationCommit != nil &&
				running.CreationCommit.OperationID == journal.OperationID {
				continue
			}
		}
		if err := assertCreationCommitClear(current); err != nil {
			return err
		}
	}
	return nil
}

// capacityOrphans 找出可以安全删除的 orphan binding。
//
// 只有在目标 Session 已达到 16 条正常上限时才调用；每条候选必须 forward/reverse 完全一致，
// 且 path lookup 明确返回 ENOENT。permission/timeout/identity mismatch 都不算 orphan。
func (s *Service) capacityOrphans(state session.State) ([]orphan, error) {
	attachments := sortedAttachments(state.Identity().Attachments)
	if len(attachments) < session.MaxAttachments {
		return nil, nil
	}
	candidates := attachments
	if len(candidates) > session.MaxAttachments {
		candidates = candidates[:session.MaxAttachments]
	}
	orphans := make([]orphan, 0, len(candidates))
	for _, attachment := range candidates {
		canonical := workspace.Canonical{Path: attachment.WorkspacePath, Hash: attachment.WorkspaceHash}
		binding, err := s.deps.Bindings.Read(canonical)
		if err != nil {
			return nil, err
		}
		if binding == nil || binding.SessionID != state.Identity().ID {
			return nil, bindingCorrupt("capacity-binding-absent")
		}
		if err := assertExactReverse(state, binding); err != nil {
			return nil, err
		}
		status, err := s.deps.Bindings.Observe(canonical)
		if err != nil {
			return nil, err
		}
		if status == workspace.PathMissing {
			orphans = append(orphans, orphan{attachment: attachment, binding: binding})
		}
	}
	return orphans, nil
}

// cloneWithAttachments 返回只替换 attachments/revision/updatedAt 的 state 副本。
//
// 只支持会携带 workspace 绑定的 variant（running/stopped/killing）；其它 variant 没有合法
// attachment 变更路径，出现即为实现错误而不是“顺手兼容”。
func cloneWithAttachments(
	state session.State,
	attachments []session.Attachment,
	now string,
) (session.State, error) {
	if attachments == nil {
		attachments = []session.Attachment{}
	}
	meta := *state.Identity()
	meta.Revision++
	if now < meta.UpdatedAt {
		now = meta.UpdatedAt
	}
	meta.UpdatedAt = now
	meta.Attachments = attachments
	switch typed := state.(type) {
	case *session.RunningState:
		return &session.RunningState{
			Meta:           meta,
			Status:         session.StatusRunning,
			Storage:        typed.Storage,
			CurrentRun:     typed.CurrentRun,
			CreationCommit: typed.CreationCommit,
			ActiveRound:    typed.ActiveRound,
			FailureAudit:   typed.FailureAudit,
		}, nil
	case *session.StoppedState:
		return &session.StoppedState{
			Meta:         meta,
			Status:       session.StatusStopped,
			Storage:      typed.Storage,
			LastRun:      typed.LastRun,
			Resources:    typed.Resources,
			ActiveRound:  typed.ActiveRound,
			FailureAudit: typed.FailureAudit,
		}, nil
	case *session.KillingState:
		return &session.KillingState{
			Meta:         meta,
			Status:       session.StatusKilling,
			Operation:    typed.Operation,
			Residuals:    typed.Residuals,
			FailureAudit: typed.FailureAudit,
		}, nil
	default:
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Session lifecycle does not carry workspace attachments", nil)
	}
}

// orphan 是一条“reverse 存在、forward 一致、但 workspace 路径已不存在”的绑定。
type orphan struct {
	// attachment 是 reverse 条目。
	attachment session.Attachment
	// binding 是 forward 记录。
	binding *workspace.Binding
}

// sortedAttachments 返回按 workspaceHash 排序的副本（稳定顺序，不依赖 map 迭代）。
func sortedAttachments(items []session.Attachment) []session.Attachment {
	sorted := append([]session.Attachment(nil), items...)
	sort.SliceStable(sorted, func(left, right int) bool {
		return sorted[left].WorkspaceHash < sorted[right].WorkspaceHash
	})
	return sorted
}
