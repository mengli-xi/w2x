package attach

import (
	"sort"
	"time"

	"w2x/internal/session"
	"w2x/internal/session/workspace"
	"w2x/internal/storage/lock"
)

// KillBindingStatus 是 kill 证明里一条绑定的分类。
type KillBindingStatus string

const (
	// KillBindingExisting 表示 reverse 与 forward 完全一致且 workspace 路径仍存在。
	KillBindingExisting KillBindingStatus = "existing"
	// KillBindingUnindexed 表示 forward 安全指向目标 Session，但没有进入 reverse index。
	KillBindingUnindexed KillBindingStatus = "unindexed"
	// KillBindingAbsent 表示 reverse 存在但 forward 文件明确不存在。
	KillBindingAbsent KillBindingStatus = "absent"
)

// KillBindingEvidence 是 kill 长证明对一个 workspace 的结论。
type KillBindingEvidence struct {
	// Status 是分类结果。
	Status KillBindingStatus
	// Binding 是 forward 记录；Status 为 absent 时为 nil。
	Binding *workspace.Binding
	// Attachment 是该条目的 workspace 身份（来自 reverse 或 forward）。
	Attachment session.Attachment
}

// KillProof 是 kill 在 destructive commit 之前冻结的 workspace 事实。
type KillProof struct {
	// State 是长证明读到的目标 state。
	State session.State
	// Bindings 是 reverse + bounded scan 合并后的稳定证据。
	Bindings []KillBindingEvidence
	// ActivePaths 是路径仍存在的 workspace（参与 shared guard）。
	ActivePaths []string
	// OrphanPaths 是路径已明确不存在的 workspace（不参与 shared guard）。
	OrphanPaths []string
	// Recovered 表示本次证明前收敛了 pending attachment journal。
	Recovered bool
	// ScanRecovered 表示索引不一致时使用了 bounded flat scan。
	ScanRecovered bool
}

// InspectForKill 收敛 pending journal 后证明目标 Session 的 workspace 绑定。
//
// 该方法是 kill 的“长证明”入口：不持任何 mutation 锁，先按事务协议 reconcile，再只读验证。
func (s *Service) InspectForKill(state session.State) (KillProof, error) {
	operationID, err := s.newOperationID()
	if err != nil {
		return KillProof{}, err
	}
	recovered, err := s.coordinator.Reconcile(operationID)
	if err != nil {
		return KillProof{}, err
	}
	proof, err := s.InspectForKillStable(state)
	if err != nil {
		return KillProof{}, err
	}
	proof.Recovered = recovered
	return proof, nil
}

// InspectForKillStable 在调用方已持有 session 锁且已完成 reconcile 时证明绑定。
//
// 正常路径只按 reverse index 直接读取对应 hash 目录；只有索引不一致（forward absent 或
// forward 与 reverse 字段不同）才进入 2 秒 bounded flat scan。它不做任何 mutation。
func (s *Service) InspectForKillStable(state session.State) (KillProof, error) {
	current, err := s.readRequired(state.Identity().ID)
	if err != nil {
		return KillProof{}, err
	}
	if err := withinRecoveryCap(current); err != nil {
		return KillProof{}, err
	}
	meta := current.Identity()
	evidence := make([]KillBindingEvidence, 0, len(meta.Attachments))
	requiresFallback := false
	for _, attachment := range meta.Attachments {
		canonical := workspace.Canonical{Path: attachment.WorkspacePath, Hash: attachment.WorkspaceHash}
		binding, err := s.deps.Bindings.Read(canonical)
		if err != nil {
			return KillProof{}, err
		}
		if binding == nil {
			requiresFallback = true
			evidence = append(evidence, KillBindingEvidence{Status: KillBindingAbsent, Attachment: attachment})
			continue
		}
		if binding.SessionID != meta.ID || binding.SessionName != meta.Name {
			return KillProof{}, bindingCorrupt("kill-binding-target")
		}
		exact := attachment.BindingID == binding.BindingID && attachment.AttachedAt == binding.AttachedAt
		if !exact {
			requiresFallback = true
		}
		status := KillBindingExisting
		if !exact {
			status = KillBindingUnindexed
		}
		stored := *binding
		evidence = append(evidence, KillBindingEvidence{
			Status: status, Binding: &stored, Attachment: attachment,
		})
	}
	scanRecovered := false
	if requiresFallback {
		scanned, err := s.deps.Bindings.ScanBySession(meta.ID, workspace.MaxScanResults, s.scanExpiry())
		if err != nil {
			return KillProof{}, err
		}
		scanRecovered = true
		seen := make(map[string]struct{}, len(scanned))
		for _, raw := range scanned {
			binding := raw
			if _, duplicate := seen[binding.WorkspaceHash]; duplicate {
				return KillProof{}, bindingCorrupt("scan-duplicate-workspace")
			}
			seen[binding.WorkspaceHash] = struct{}{}
			matched := -1
			for index, item := range evidence {
				if item.Attachment.WorkspaceHash == binding.WorkspaceHash {
					matched = index
					break
				}
			}
			if matched >= 0 {
				item := evidence[matched]
				if item.Status == KillBindingAbsent || item.Binding == nil ||
					!workspace.SameBinding(item.Binding, &binding) {
					return KillProof{}, bindingCorrupt("scan-binding-mismatch")
				}
				continue
			}
			for _, item := range evidence {
				if item.Attachment.BindingID == binding.BindingID {
					return KillProof{}, bindingCorrupt("scan-binding-id-duplicate")
				}
			}
			evidence = append(evidence, KillBindingEvidence{
				Status:     KillBindingUnindexed,
				Binding:    &binding,
				Attachment: workspace.ProjectAttachment(binding),
			})
			if len(evidence) > workspace.MaxScanResults {
				return KillProof{}, workspace.RecoveryLimitError()
			}
		}
	}
	if len(evidence) > workspace.MaxScanResults {
		return KillProof{}, workspace.RecoveryLimitError()
	}
	// 每条 reverse 都必须有稳定证据，否则不能判断它是 active 还是 orphan。
	for _, attachment := range meta.Attachments {
		found := false
		for _, item := range evidence {
			if item.Attachment.WorkspaceHash == attachment.WorkspaceHash {
				found = true
				break
			}
		}
		if !found {
			return KillProof{}, bindingCorrupt("kill-evidence-missing")
		}
	}
	proof := KillProof{State: current, Bindings: evidence, ScanRecovered: scanRecovered}
	seenIDs := make(map[string]struct{}, len(evidence))
	seenHashes := make(map[string]struct{}, len(evidence))
	for _, item := range evidence {
		if _, duplicate := seenIDs[item.Attachment.BindingID]; duplicate {
			return KillProof{}, bindingCorrupt("kill-binding-id-duplicate")
		}
		if _, duplicate := seenHashes[item.Attachment.WorkspaceHash]; duplicate {
			return KillProof{}, bindingCorrupt("kill-workspace-duplicate")
		}
		seenIDs[item.Attachment.BindingID] = struct{}{}
		seenHashes[item.Attachment.WorkspaceHash] = struct{}{}
		canonical := workspace.Canonical{
			Path: item.Attachment.WorkspacePath,
			Hash: item.Attachment.WorkspaceHash,
		}
		if item.Status == KillBindingAbsent {
			proof.OrphanPaths = append(proof.OrphanPaths, canonical.Path)
			continue
		}
		status, err := s.deps.Bindings.Observe(canonical)
		if err != nil {
			// uncertain（permission/timeout/identity mismatch）在 commit 前必须安全失败。
			return KillProof{}, err
		}
		if status == workspace.PathMissing {
			proof.OrphanPaths = append(proof.OrphanPaths, canonical.Path)
			continue
		}
		proof.ActivePaths = append(proof.ActivePaths, canonical.Path)
	}
	sort.Strings(proof.ActivePaths)
	sort.Strings(proof.OrphanPaths)
	return proof, nil
}

// DetachAllResult 是 kill detach-all 批次的结论。
type DetachAllResult struct {
	// Workspaces 是被移除的 workspace 路径（按 hash 排序）。
	Workspaces []string
	// AnyPresent 表示至少有一条 forward binding 实际存在（用于资源状态 deleted/absent）。
	AnyPresent bool
	// Skipped 表示没有 reverse 条目可处理。
	Skipped bool
}

// CommitKillDetachAll 在 kill 的 state 批次之前删除全部 workspace 绑定。
//
// 它走普通 attachment 事务协议（attachments → session 锁、exact-final journal），因此 crash 后
// 由同一条 killing state 的重试幂等收敛。调用方不能持有该 Session 的锁。
func (s *Service) CommitKillDetachAll(killing *session.KillingState) (DetachAllResult, error) {
	if killing == nil {
		return DetachAllResult{}, bindingCorrupt("kill-state-missing")
	}
	meta := killing.Identity()
	if len(meta.Attachments) == 0 {
		return DetachAllResult{Skipped: true, Workspaces: []string{}}, nil
	}
	if len(meta.Attachments) > session.MaxRecoveryAttachments {
		return DetachAllResult{}, workspace.RecoveryLimitError()
	}
	removals := make([]workspace.JournalBinding, 0, len(meta.Attachments))
	paths := make([]string, 0, len(meta.Attachments))
	anyPresent := false
	for _, attachment := range meta.Attachments {
		canonical := workspace.Canonical{Path: attachment.WorkspacePath, Hash: attachment.WorkspaceHash}
		binding, err := s.deps.Bindings.Read(canonical)
		if err != nil {
			return DetachAllResult{}, err
		}
		if binding != nil {
			if binding.SessionID != meta.ID || binding.SessionName != meta.Name {
				return DetachAllResult{}, bindingCorrupt("kill-detach-target")
			}
			anyPresent = true
			if attachment.BindingID == binding.BindingID && attachment.AttachedAt != binding.AttachedAt {
				// 同一 bindingId 的 attachedAt 不同只可能来自损坏，不能按“重建一次”处理。
				return DetachAllResult{}, bindingCorrupt("kill-detach-attached-at")
			}
		}
		digest, err := workspace.BindingDigest(binding)
		if err != nil {
			return DetachAllResult{}, err
		}
		removals = append(removals, workspace.JournalBinding{
			BindingID:             attachment.BindingID,
			WorkspacePath:         attachment.WorkspacePath,
			WorkspaceHash:         attachment.WorkspaceHash,
			ExpectedBindingDigest: digest,
			FinalBindingDigest:    nil,
			FinalBinding:          nil,
		})
		paths = append(paths, attachment.WorkspacePath)
	}
	finalState, err := cloneWithAttachments(killing, []session.Attachment{}, s.now())
	if err != nil {
		return DetachAllResult{}, err
	}
	sessionEntry, err := s.journalSession(killing, finalState)
	if err != nil {
		return DetachAllResult{}, err
	}
	sort.SliceStable(removals, func(left, right int) bool {
		return removals[left].WorkspaceHash < removals[right].WorkspaceHash
	})
	journal := workspace.Journal{
		SchemaVersion: workspace.JournalSchemaVersion,
		OperationID:   killing.Operation.OperationID,
		Kind:          workspace.KindKillCommit,
		CreatedAt:     s.now(),
		Sessions:      []workspace.JournalSession{sessionEntry},
		Bindings:      removals,
	}
	if err := workspace.ValidateJournal(journal); err != nil {
		return DetachAllResult{}, err
	}
	plannedJournal := journal
	planned, err := s.coordinator.ExecutePlanned(killing.Operation.OperationID, lock.OperationSessionKill,
		func() (*workspace.Journal, error) { return &plannedJournal, nil },
		func(planned *workspace.Journal) error {
			current, err := s.readRequired(meta.ID)
			if err != nil {
				return err
			}
			if current.Lifecycle() != session.StatusKilling {
				return bindingCorrupt("kill-detach-lifecycle")
			}
			if current.Identity().Revision != killing.Revision {
				return bindingCorrupt("kill-detach-revision")
			}
			return nil
		})
	if err != nil {
		return DetachAllResult{}, err
	}
	durable, err := s.readRequired(meta.ID)
	if err != nil {
		return DetachAllResult{}, err
	}
	if !planned.Executed {
		// 事务在锁内确认无需 mutation：说明另一个 writer 已经清空 attachments。
		if len(durable.Identity().Attachments) != 0 {
			return DetachAllResult{}, workspace.RecoveryFailedError("kill-detach-not-executed")
		}
	} else if err := assertDigestMatches(durable, finalState); err != nil {
		return DetachAllResult{}, err
	}
	sort.Strings(paths)
	return DetachAllResult{Workspaces: paths, AnyPresent: anyPresent}, nil
}

// scanExpiry 返回 kill flat scan 的 2 秒单调预算。
func (s *Service) scanExpiry() workspace.Expiry {
	deadline := s.deps.Clock.Now().Add(2 * time.Second)
	return func() bool { return !s.deps.Clock.Now().Before(deadline) }
}
