package attach

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/workspace"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// TestAttachWritesForwardAndReverse 覆盖 attach 的正常路径与幂等 fast path。
func TestAttachWritesForwardAndReverse(t *testing.T) {
	h := newHarness(t)
	running := h.seedRunning("alpha")
	outcome, err := h.attach("alpha")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	data := ProjectAttach(outcome)
	if !data.Changed || data.Session == nil || data.Session.ID != running.ID {
		t.Fatalf("data = %+v", data)
	}
	cwd := canonicalOf(t, h.currentCwd())
	if data.Workspace.Cwd != cwd.Path || data.Workspace.BindingRoot != cwd.Path {
		t.Fatalf("workspace = %+v cwd=%s", data.Workspace, cwd.Path)
	}
	binding := h.binding(cwd)
	if binding == nil || binding.SessionID != running.ID || binding.SessionName != "alpha" {
		t.Fatalf("binding = %+v", binding)
	}
	state := h.state(running.ID).(*session.RunningState)
	if len(state.Attachments) != 1 || state.Attachments[0].BindingID != binding.BindingID {
		t.Fatalf("attachments = %+v", state.Attachments)
	}
	if state.Revision != running.Revision+1 {
		t.Fatalf("revision = %d, want %d", state.Revision, running.Revision+1)
	}
	// 幂等 fast path：changed=false，保留原 attachedAt，不增加 revision。
	again, err := h.attach("alpha")
	if err != nil {
		t.Fatalf("re-attach: %v", err)
	}
	fast := ProjectAttach(again)
	if fast.Changed || fast.AttachedAt != binding.AttachedAt || len(again.Warnings) != 0 {
		t.Fatalf("fast path = %+v warnings=%+v", fast, again.Warnings)
	}
	if after := h.state(running.ID).(*session.RunningState); after.Revision != state.Revision {
		t.Fatalf("fast path must not bump revision: %d -> %d", state.Revision, after.Revision)
	}
}

// TestAttachRebindsWorkspace 覆盖把 workspace 从 A 改绑到 B 的单个事务。
func TestAttachRebindsWorkspace(t *testing.T) {
	h := newHarness(t)
	alpha := h.seedRunning("alpha")
	beta := h.seedRunning("beta")
	if _, err := h.attach("alpha"); err != nil {
		t.Fatalf("attach alpha: %v", err)
	}
	outcome, err := h.attach("beta")
	if err != nil {
		t.Fatalf("attach beta: %v", err)
	}
	data := ProjectAttach(outcome)
	if !data.Changed || data.PreviousSession == nil || data.PreviousSession.ID != alpha.ID {
		t.Fatalf("data = %+v", data)
	}
	cwd := canonicalOf(t, h.currentCwd())
	binding := h.binding(cwd)
	if binding == nil || binding.SessionID != beta.ID {
		t.Fatalf("binding = %+v", binding)
	}
	if old := h.state(alpha.ID).(*session.RunningState); len(old.Attachments) != 0 {
		t.Fatalf("alpha attachments = %+v", old.Attachments)
	}
}

// TestAttachUsesNearestAncestor 覆盖从子目录 attach 时更新祖先绑定。
func TestAttachUsesNearestAncestor(t *testing.T) {
	h := newHarness(t)
	root := h.workspaceAt("repo")
	nested := filepath.Join(root.Path, "app", "src")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	alpha := h.seedRunning("alpha")
	beta := h.seedRunning("beta")
	// 先在祖先目录建立绑定，再从子目录把它改绑到另一个 Session：最近祖先优先。
	h.setCwd(root.Path)
	if _, err := h.attach("alpha"); err != nil {
		t.Fatalf("attach root: %v", err)
	}
	h.setCwd(nested)
	outcome, err := h.attach("beta")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	h.requireWarning(outcome, WarningAncestorAttachment)
	data := ProjectAttach(outcome)
	if data.Workspace.Cwd != canonicalOf(t, nested).Path || data.Workspace.BindingRoot != root.Path {
		t.Fatalf("workspace = %+v", data.Workspace)
	}
	// 祖先绑定生效：从更深的目录解析到改绑后的目标。
	located, err := h.service.discovery.FindNearest(canonicalOf(t, nested))
	if err != nil || located == nil || located.Binding.SessionID != beta.ID {
		t.Fatalf("nearest = %+v err=%v", located, err)
	}
	_ = alpha
	// detach 后当前目录不再继承任何绑定。
	detached, err := h.detach()
	if err != nil {
		t.Fatalf("detach: %v", err)
	}
	if !ProjectDetach(detached).Changed || ProjectDetach(detached).EffectiveSessionAfter != nil {
		t.Fatalf("detach = %+v", ProjectDetach(detached))
	}
}

// TestDetachKeepsAncestorAndReportsInheritance 覆盖“只删除最近一层 + 继承祖先”的结果形状。
func TestDetachKeepsAncestorAndReportsInheritance(t *testing.T) {
	h := newHarness(t)
	root := h.workspaceAt("repo")
	child := filepath.Join(root.Path, "app")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatalf("mkdir child: %v", err)
	}
	alpha := h.seedRunning("alpha")
	beta := h.seedRunning("beta")
	// 先在子目录建立自己的绑定，再在祖先目录建立另一层绑定：两层互不覆盖。
	h.setCwd(child)
	if _, err := h.attach("alpha"); err != nil {
		t.Fatalf("attach child: %v", err)
	}
	h.setCwd(root.Path)
	if _, err := h.attach("beta"); err != nil {
		t.Fatalf("attach root: %v", err)
	}
	h.setCwd(child)
	outcome, err := h.detach()
	if err != nil {
		t.Fatalf("detach: %v", err)
	}
	data := ProjectDetach(outcome)
	if !data.Changed || data.DetachedSession == nil || data.DetachedSession.ID != alpha.ID {
		t.Fatalf("data = %+v", data)
	}
	if data.EffectiveSessionAfter == nil || data.EffectiveSessionAfter.ID != beta.ID {
		t.Fatalf("effectiveSessionAfter = %+v", data.EffectiveSessionAfter)
	}
	if data.Workspace.BindingRoot == nil || *data.Workspace.BindingRoot != child {
		t.Fatalf("bindingRoot = %v, want %s", data.Workspace.BindingRoot, child)
	}
	h.requireWarning(outcome, WarningParentAttachmentActive)
	if len(outcome.Hints) == 0 {
		t.Fatalf("parent attachment must produce a detach-again hint")
	}
	// 祖先绑定没有被级联删除。
	if binding := h.binding(root); binding == nil || binding.SessionID != beta.ID {
		t.Fatalf("ancestor binding = %+v", binding)
	}
	if binding := h.binding(canonicalOf(t, child)); binding != nil {
		t.Fatalf("child binding must be removed: %+v", binding)
	}
	// 第二层 detach 删除祖先。
	h.setCwd(root.Path)
	second, err := h.detach()
	if err != nil {
		t.Fatalf("second detach: %v", err)
	}
	if !ProjectDetach(second).Changed || ProjectDetach(second).EffectiveSessionAfter != nil {
		t.Fatalf("second detach = %+v", ProjectDetach(second))
	}
}

// TestDetachWithoutBindingIsIdempotent 覆盖没有绑定时的幂等成功 + warning。
func TestDetachWithoutBindingIsIdempotent(t *testing.T) {
	h := newHarness(t)
	outcome, err := h.detach()
	if err != nil {
		t.Fatalf("detach: %v", err)
	}
	data := ProjectDetach(outcome)
	if data.Changed || data.Workspace.BindingRoot != nil || data.DetachedSession != nil {
		t.Fatalf("data = %+v", data)
	}
	h.requireWarning(outcome, WarningNotAttached)
}

// TestAttachRejectsUnsafeBinding 覆盖 symlink / hash / schema / 权限不安全时不上报“没有绑定”。
func TestAttachRejectsUnsafeBinding(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, h *harness, canonical workspace.Canonical)
	}{
		{
			name: "hash-mismatch",
			mutate: func(t *testing.T, h *harness, canonical workspace.Canonical) {
				writeRawBinding(t, h, canonical, `{"schemaVersion":1,"bindingId":"60000000-0000-4000-8000-000000000001",`+
					`"workspacePath":"`+canonical.Path+`","workspaceHash":"`+strings.Repeat("a", 64)+`",`+
					`"sessionId":"70000000-0000-4000-8000-000000000099","sessionName":"alpha",`+
					`"attachedAt":"2026-11-20T10:00:00.000Z"}`)
			},
		},
		{
			name: "symlink-file",
			mutate: func(t *testing.T, h *harness, canonical workspace.Canonical) {
				directory, err := h.paths.WorkspaceDirectory(canonical.Hash)
				if err != nil {
					t.Fatalf("WorkspaceDirectory: %v", err)
				}
				if err := os.MkdirAll(directory, 0o700); err != nil {
					t.Fatalf("mkdir binding dir: %v", err)
				}
				path, err := h.paths.WorkspaceBindingFile(canonical.Hash)
				if err != nil {
					t.Fatalf("BindingFile: %v", err)
				}
				target := filepath.Join(h.home, "elsewhere.json")
				if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
					t.Fatalf("write target: %v", err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			},
		},
		{
			name: "file-mode",
			mutate: func(t *testing.T, h *harness, canonical workspace.Canonical) {
				writeRawBinding(t, h, canonical, `{}`)
				path, err := h.paths.WorkspaceBindingFile(canonical.Hash)
				if err != nil {
					t.Fatalf("BindingFile: %v", err)
				}
				if err := os.Chmod(path, 0o644); err != nil {
					t.Fatalf("chmod: %v", err)
				}
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			h := newHarness(t)
			h.seedRunning("alpha")
			canonical := canonicalOf(t, h.currentCwd())
			testCase.mutate(t, h, canonical)
			_, err := h.attach("alpha")
			h.requireCode(err, CodeBindingCorrupt)
			// detach 同样不能把它当作“没有绑定”。
			_, detachErr := h.detach()
			h.requireCode(detachErr, CodeBindingCorrupt)
		})
	}
}

// writeRawBinding 直接写入 binding 文件内容（绕过 writer 校验，模拟外部损坏）。
func writeRawBinding(t *testing.T, h *harness, canonical workspace.Canonical, content string) {
	t.Helper()
	directory, err := h.paths.WorkspaceDirectory(canonical.Hash)
	if err != nil {
		t.Fatalf("WorkspaceDirectory: %v", err)
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatalf("mkdir binding dir: %v", err)
	}
	path, err := h.paths.WorkspaceBindingFile(canonical.Hash)
	if err != nil {
		t.Fatalf("BindingFile: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write binding: %v", err)
	}
}

// TestAttachTargetLifecycle 覆盖 busy / needs-recovery / 不存在三种目标状态。
func TestAttachTargetLifecycle(t *testing.T) {
	t.Run("busy", func(t *testing.T) {
		h := newHarness(t)
		h.seedCreating("alpha")
		_, err := h.attach("alpha")
		h.requireCode(err, CodeBusy)
	})
	t.Run("needs-recovery", func(t *testing.T) {
		h := newHarness(t)
		h.seedNeedsRecovery("alpha")
		_, err := h.attach("alpha")
		h.requireCode(err, CodeNeedsRecovery)
	})
	t.Run("not-found", func(t *testing.T) {
		h := newHarness(t)
		_, err := h.attach("missing")
		h.requireCode(err, session.CodeNotFound)
	})
}

// TestAttachStoppedSession 覆盖 stopped 目标可以被 attach（不探测进程）。
func TestAttachStoppedSession(t *testing.T) {
	h := newHarness(t)
	stopped := h.seedStopped("alpha")
	if _, err := h.attach("alpha"); err != nil {
		t.Fatalf("attach: %v", err)
	}
	state := h.state(stopped.ID).(*session.StoppedState)
	if len(state.Attachments) != 1 || state.Revision != stopped.Revision+1 {
		t.Fatalf("state = %+v", state)
	}
}

// TestAttachCapacityLimit 覆盖 16 条正常上限与 orphan 回收。
func TestAttachCapacityLimit(t *testing.T) {
	h := newHarness(t)
	running := h.seedRunning("alpha")
	attachments := make([]session.Attachment, 0, session.MaxAttachments)
	for index := 0; index < session.MaxAttachments; index++ {
		canonical := h.workspaceAt("full-" + string(rune('a'+index)))
		binding := workspace.Binding{
			SchemaVersion: workspace.BindingSchemaVersion,
			BindingID:     bindingIDFor(index),
			WorkspacePath: canonical.Path,
			WorkspaceHash: canonical.Hash,
			SessionID:     running.ID,
			SessionName:   running.Name,
			AttachedAt:    h.now(),
		}
		if err := h.bindings.Write(binding); err != nil {
			t.Fatalf("write binding: %v", err)
		}
		attachments = append(attachments, workspace.ProjectAttachment(binding))
	}
	h.updateAttachments(running.ID, attachments)
	_, err := h.attach("alpha")
	pe := h.requireCode(err, CodeAttachmentLimitReached)
	if pe.Details["removedOrphans"] != nil {
		t.Fatalf("no orphan should be removed: %+v", pe.Details)
	}
	// 删掉其中一个 workspace 路径：下一次 attach 可以回收它并成功。
	victim := workspace.Canonical{Path: attachments[0].WorkspacePath, Hash: attachments[0].WorkspaceHash}
	if err := os.RemoveAll(victim.Path); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	outcome, err := h.attach("alpha")
	if err != nil {
		t.Fatalf("attach after orphan removal: %v", err)
	}
	h.requireWarning(outcome, WarningOrphansRemoved)
	state := h.state(running.ID)
	if len(state.Identity().Attachments) != session.MaxAttachments {
		t.Fatalf("attachments = %d", len(state.Identity().Attachments))
	}
}

// bindingIDFor 生成确定性的 binding UUID。
func bindingIDFor(index int) string {
	return "61000000-0000-4000-8000-" + pad12(index+1)
}

// pad12 把整数补成 12 位十进制。
func pad12(value int) string {
	digits := "000000000000"
	text := ""
	for value > 0 {
		text = string(rune('0'+value%10)) + text
		value /= 10
	}
	if text == "" {
		text = "0"
	}
	return digits[:12-len(text)] + text
}

// updateAttachments 直接把 state 的 attachments 更新到给定集合（测试预置用）。
func (h *harness) updateAttachments(sessionID string, attachments []session.Attachment) {
	h.t.Helper()
	state := h.state(sessionID)
	next, err := cloneWithAttachments(state, attachments, h.now())
	if err != nil {
		h.t.Fatalf("cloneWithAttachments: %v", err)
	}
	handle, err := h.locks.Acquire(storage.SessionLockResource(sessionID), lock.OperationSessionAttach,
		"60000000-0000-4000-8000-0000000000bb")
	if err != nil {
		h.t.Fatalf("acquire session lock: %v", err)
	}
	defer func() { _ = h.locks.Release(handle) }()
	if err := h.repo.CompareAndSwapState(handle, state.Identity().Revision, next); err != nil {
		h.t.Fatalf("CompareAndSwapState: %v", err)
	}
}

// TestAttachBlocksWhenLocksBusy 覆盖并发争用：attachments 或目标 session 被占用时返回 SESSION_LOCKED。
func TestAttachBlocksWhenLocksBusy(t *testing.T) {
	t.Run("attachments", func(t *testing.T) {
		h := newHarness(t)
		h.seedRunning("alpha")
		h.locks.SeedHold(storage.AttachmentsLockResource())
		_, err := h.attach("alpha")
		h.requireCode(err, lock.CodeLocked)
	})
	t.Run("session", func(t *testing.T) {
		h := newHarness(t)
		running := h.seedRunning("alpha")
		h.locks.SeedHold(storage.SessionLockResource(running.ID))
		_, err := h.attach("alpha")
		h.requireCode(err, lock.CodeLocked)
	})
}

// TestReconcileFinishesPublishedJournal 覆盖 journal 发布后崩溃、下一次 mutation 幂等收敛。
func TestReconcileFinishesPublishedJournal(t *testing.T) {
	h := newHarness(t)
	running := h.seedRunning("alpha")
	cwd := canonicalOf(t, h.currentCwd())
	operationID, _ := h.newUUID()
	bindingID, _ := h.newUUID()
	target, err := h.repo.ReadState(running.ID)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	mutation, err := h.service.buildMutation(mutationInput{
		target:      target,
		bindingRoot: cwd,
		bindingID:   bindingID,
		operationID: operationID,
		kind:        workspace.KindAttach,
	})
	if err != nil {
		t.Fatalf("buildMutation: %v", err)
	}
	h.publishJournal(mutation, operationID)
	// 模拟事务在写完 journal、写完 final state 之后崩溃：forward binding 与 epoch 收尾都没做。
	if err := h.repo.CompareAndSwapState(h.mustLock(running.ID), target.Identity().Revision, mutation.finalState); err != nil {
		t.Fatalf("CompareAndSwapState(final): %v", err)
	}
	h.releaseLock(running.ID)
	if binding := h.binding(cwd); binding != nil {
		t.Fatalf("binding must not be published yet: %+v", binding)
	}
	// 下一次 attach（幂等 fast path）必须先收敛 journal：binding 写回、journal 删除、epoch 回到 even。
	outcome, err := h.attach("alpha")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	// 收敛后 workspace 已经指向目标，因此本次 attach 走幂等 fast path（changed=false）。
	if ProjectAttach(outcome).Changed {
		t.Fatalf("recovered transaction must be observed as already attached: %+v", ProjectAttach(outcome))
	}
	h.requireWarning(outcome, WarningAttachmentRecovered)
	if binding := h.binding(cwd); binding == nil || binding.SessionID != running.ID {
		t.Fatalf("binding = %+v", binding)
	}
	h.requireEvenEpoch()
	if journal, _, err := h.registry.ReadJournal(); err != nil || journal != nil {
		t.Fatalf("journal must be removed: %+v err=%v", journal, err)
	}
}

// TestDetachRecoversPublishedJournal 覆盖 detach 的 journal 在 publish 之后崩溃。
func TestDetachRecoversPublishedJournal(t *testing.T) {
	h := newHarness(t)
	running := h.seedRunning("alpha")
	if _, err := h.attach("alpha"); err != nil {
		t.Fatalf("attach: %v", err)
	}
	attached := h.state(running.ID)
	cwd := canonicalOf(t, h.currentCwd())
	binding := h.binding(cwd)
	operationID, _ := h.newUUID()
	mutation, err := h.service.buildMutation(mutationInput{
		target:         attached,
		bindingRoot:    cwd,
		currentBinding: binding,
		bindingID:      binding.BindingID,
		operationID:    operationID,
		kind:           workspace.KindDetach,
		removeOnly:     true,
	})
	if err != nil {
		t.Fatalf("buildMutation: %v", err)
	}
	h.publishJournal(mutation, operationID)
	// 崩溃现场：binding 已删除、state 已写 final，但 journal/epoch 未收尾。
	if err := h.bindings.Remove(cwd); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := h.repo.CompareAndSwapState(h.mustLock(running.ID), attached.Identity().Revision, mutation.finalState); err != nil {
		t.Fatalf("CompareAndSwapState(final): %v", err)
	}
	h.releaseLock(running.ID)
	// 重复 detach：reconcile 完成剩余步骤，然后如实返回“没有绑定”。
	outcome, err := h.detach()
	if err != nil {
		t.Fatalf("detach: %v", err)
	}
	h.requireWarning(outcome, WarningNotAttached)
	h.requireEvenEpoch()
	if state := h.state(running.ID); len(state.Identity().Attachments) != 0 {
		t.Fatalf("attachments = %+v", state.Identity().Attachments)
	}
}

// TestReconcileRejectsUnexpectedDigest 覆盖 journal replay 的 CAS 规则。
func TestReconcileRejectsUnexpectedDigest(t *testing.T) {
	h := newHarness(t)
	running := h.seedRunning("alpha")
	cwd := canonicalOf(t, h.currentCwd())
	operationID, _ := h.newUUID()
	bindingID, _ := h.newUUID()
	mutation, err := h.service.buildMutation(mutationInput{
		target:      running,
		bindingRoot: cwd,
		bindingID:   bindingID,
		operationID: operationID,
		kind:        workspace.KindAttach,
	})
	if err != nil {
		t.Fatalf("buildMutation: %v", err)
	}
	h.publishJournal(mutation, operationID)
	// 另一个合法 mutation 在 journal 发布后改写了同一 state：third digest 必须 fail closed。
	h.updateAttachments(running.ID, []session.Attachment{})
	_, err = h.attach("alpha")
	h.requireCode(err, CodeRecoveryFailed)
	if journal, _, readErr := h.registry.ReadJournal(); readErr != nil || journal == nil {
		t.Fatalf("journal must be preserved: %+v err=%v", journal, readErr)
	}
}

// mustLock 获取 session 锁（不会失败）。
func (h *harness) mustLock(sessionID string) *lock.Handle {
	h.t.Helper()
	handle, err := h.locks.Acquire(storage.SessionLockResource(sessionID), lock.OperationSessionAttach,
		"60000000-0000-4000-8000-0000000000bc")
	if err != nil {
		h.t.Fatalf("acquire session lock: %v", err)
	}
	return handle
}

// releaseLock 释放 session 锁。
func (h *harness) releaseLock(sessionID string) {
	h.t.Helper()
	result := h.locks.Release(&lock.Handle{
		Resource:   storage.SessionLockResource(sessionID),
		OwnerToken: "unused",
	})
	_ = result
}

// requireEvenEpoch 断言 seqlock 已回到 stable。
func (h *harness) requireEvenEpoch() {
	h.t.Helper()
	observation, err := h.registry.Observe()
	if err != nil {
		h.t.Fatalf("Observe: %v", err)
	}
	if observation.Epoch != nil && observation.Epoch.Phase != workspace.PhaseStable {
		h.t.Fatalf("epoch = %+v", observation.Epoch)
	}
	if observation.Journal != nil {
		h.t.Fatalf("journal still present")
	}
}

// TestFinalizePendingCreationFromOriginalWorkspace 覆盖 initial creation 的 exact finalize。
func TestFinalizePendingCreationFromOriginalWorkspace(t *testing.T) {
	h := newHarness(t)
	running := h.seedRunning("alpha")
	// 预置 running + auto-attach-pending（模拟 `session new` 在 marker 清除前崩溃）。
	cwd := canonicalOf(t, h.currentCwd())
	bindingID, _ := h.newUUID()
	marker := &session.CreationCommit{
		OperationID: running.CreationOperationID,
		Phase:       "auto-attach-pending",
		AutoAttachPlan: session.AutoAttachPlan{
			OperationID:   running.CreationOperationID,
			BindingID:     bindingID,
			Cwd:           cwd.Path,
			BindingRoot:   cwd.Path,
			WorkspaceHash: cwd.Hash,
		},
	}
	h.setMarker(running.ID, marker)
	// 其它 workspace 的 attach 被阻断。
	other := h.workspaceAt("other")
	h.setCwd(other.Path)
	_, err := h.attach("alpha")
	h.requireCode(err, CodeCreationCommitPending)
	// 原 workspace 的 attach 完成 marker。
	h.setCwd(cwd.Path)
	outcome, err := h.attach("alpha")
	if err != nil {
		t.Fatalf("attach from original workspace: %v", err)
	}
	data := ProjectAttach(outcome)
	if !data.Changed || data.Session == nil || data.Session.ID != running.ID {
		t.Fatalf("data = %+v", data)
	}
	finalized := h.state(running.ID).(*session.RunningState)
	if finalized.CreationCommit != nil || len(finalized.Attachments) != 1 {
		t.Fatalf("finalized = %+v marker=%+v", finalized.Attachments, finalized.CreationCommit)
	}
	record, err := h.repo.ReadNameRecord("alpha")
	if err != nil || record == nil || record.Phase != session.NamePhaseActive {
		t.Fatalf("name record = %+v err=%v", record, err)
	}
}

// TestFinalizeIsIdempotent 覆盖 attachment-verified + active name 只完成 marker clear。
func TestFinalizeIsIdempotent(t *testing.T) {
	h := newHarness(t)
	running := h.seedRunning("alpha")
	cwd := canonicalOf(t, h.currentCwd())
	bindingID, _ := h.newUUID()
	binding := workspace.Binding{
		SchemaVersion: workspace.BindingSchemaVersion,
		BindingID:     bindingID,
		WorkspacePath: cwd.Path,
		WorkspaceHash: cwd.Hash,
		SessionID:     running.ID,
		SessionName:   running.Name,
		AttachedAt:    h.now(),
	}
	if err := h.bindings.Write(binding); err != nil {
		t.Fatalf("write binding: %v", err)
	}
	h.updateAttachments(running.ID, []session.Attachment{workspace.ProjectAttachment(binding)})
	h.setMarker(running.ID, &session.CreationCommit{
		OperationID: running.CreationOperationID,
		Phase:       "attachment-verified-name-pending",
		AutoAttachPlan: session.AutoAttachPlan{
			OperationID: running.CreationOperationID, BindingID: bindingID,
			Cwd: cwd.Path, BindingRoot: cwd.Path, WorkspaceHash: cwd.Hash,
		},
	})
	finalized, warnings, err := h.service.FinalizePendingCreation(running.ID)
	if err != nil {
		t.Fatalf("FinalizePendingCreation: %v", err)
	}
	if finalized.CreationCommit != nil {
		t.Fatalf("marker = %+v", finalized.CreationCommit)
	}
	for _, item := range warnings {
		if item.Code == WarningAttachmentRecovered {
			t.Fatalf("idempotent finalize must not claim a recovery: %+v", warnings)
		}
	}
	if _, _, err := h.service.FinalizePendingCreation(running.ID); err != nil {
		t.Fatalf("second finalize: %v", err)
	}
}

// setMarker 把 running state 的 creationCommit 设为给定值（测试预置用）。
func (h *harness) setMarker(sessionID string, marker *session.CreationCommit) {
	h.t.Helper()
	state := h.state(sessionID).(*session.RunningState)
	meta := state.Meta
	meta.Revision = state.Revision + 1
	meta.UpdatedAt = h.now()
	next := &session.RunningState{
		Meta: meta, Status: session.StatusRunning, Storage: state.Storage,
		CurrentRun: state.CurrentRun, CreationCommit: marker,
		ActiveRound: state.ActiveRound, FailureAudit: state.FailureAudit,
	}
	handle := h.mustLock(sessionID)
	defer func() { _ = h.locks.Release(handle) }()
	if err := h.repo.CompareAndSwapState(handle, state.Revision, next); err != nil {
		h.t.Fatalf("CompareAndSwapState(marker): %v", err)
	}
}

// TestKillProofAndDetachAll 覆盖 kill 的 binding 证明、fallback 与 detach-all。
func TestKillProofAndDetachAll(t *testing.T) {
	h := newHarness(t)
	running := h.seedRunning("alpha")
	first := h.workspaceAt("w1")
	second := h.workspaceAt("w2")
	bindings := []workspace.Binding{
		{
			SchemaVersion: workspace.BindingSchemaVersion,
			BindingID:     "62000000-0000-4000-8000-000000000001",
			WorkspacePath: first.Path, WorkspaceHash: first.Hash,
			SessionID: running.ID, SessionName: running.Name, AttachedAt: h.now(),
		},
		{
			SchemaVersion: workspace.BindingSchemaVersion,
			BindingID:     "62000000-0000-4000-8000-000000000002",
			WorkspacePath: second.Path, WorkspaceHash: second.Hash,
			SessionID: running.ID, SessionName: running.Name, AttachedAt: h.now(),
		},
	}
	for _, binding := range bindings {
		if err := h.bindings.Write(binding); err != nil {
			t.Fatalf("write binding: %v", err)
		}
	}
	h.updateAttachments(running.ID, []session.Attachment{
		workspace.ProjectAttachment(bindings[0]),
		workspace.ProjectAttachment(bindings[1]),
	})
	state := h.state(running.ID)
	proof, err := h.service.InspectForKill(state)
	if err != nil {
		t.Fatalf("InspectForKill: %v", err)
	}
	if len(proof.ActivePaths) != 2 || len(proof.OrphanPaths) != 0 || len(proof.Bindings) != 2 {
		t.Fatalf("proof = %+v", proof)
	}
	// orphan 路径不再计入 active。
	if err := os.RemoveAll(second.Path); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}
	proof, err = h.service.InspectForKill(h.state(running.ID))
	if err != nil {
		t.Fatalf("InspectForKill: %v", err)
	}
	if len(proof.ActivePaths) != 1 || len(proof.OrphanPaths) != 1 {
		t.Fatalf("proof = %+v", proof)
	}
	// detach-all 走同一个事务：两处 forward binding 都被删除，attachments 清空。
	killing := h.toKilling(running.ID)
	detach, err := h.service.CommitKillDetachAll(killing)
	if err != nil {
		t.Fatalf("CommitKillDetachAll: %v", err)
	}
	if len(detach.Workspaces) != 2 || !detach.AnyPresent {
		t.Fatalf("detach = %+v", detach)
	}
	for _, binding := range bindings {
		if current := h.binding(workspace.Canonical{Path: binding.WorkspacePath, Hash: binding.WorkspaceHash}); current != nil {
			t.Fatalf("binding must be removed: %+v", current)
		}
	}
	if attachments := h.state(running.ID).Identity().Attachments; len(attachments) != 0 {
		t.Fatalf("attachments = %+v", attachments)
	}
}

// TestKillProofFallbackScan 覆盖 reverse 与 forward 不一致时的 bounded flat scan。
func TestKillProofFallbackScan(t *testing.T) {
	h := newHarness(t)
	running := h.seedRunning("alpha")
	indexed := h.workspaceAt("indexed")
	unindexed := h.workspaceAt("unindexed")
	indexedBinding := workspace.Binding{
		SchemaVersion: workspace.BindingSchemaVersion,
		BindingID:     "62000000-0000-4000-8000-000000000011",
		WorkspacePath: indexed.Path, WorkspaceHash: indexed.Hash,
		SessionID: running.ID, SessionName: running.Name, AttachedAt: h.now(),
	}
	unindexedBinding := workspace.Binding{
		SchemaVersion: workspace.BindingSchemaVersion,
		BindingID:     "62000000-0000-4000-8000-000000000012",
		WorkspacePath: unindexed.Path, WorkspaceHash: unindexed.Hash,
		SessionID: running.ID, SessionName: running.Name, AttachedAt: h.now(),
	}
	for _, binding := range []workspace.Binding{indexedBinding, unindexedBinding} {
		if err := h.bindings.Write(binding); err != nil {
			t.Fatalf("write binding: %v", err)
		}
	}
	// reverse 只有 indexed 一条且 attachedAt 与 forward 不同：索引不一致触发 flat scan，
	// unindexed 的第二个绑定只能由扫描发现。
	mismatched := workspace.ProjectAttachment(indexedBinding)
	mismatched.AttachedAt = "2026-11-20T09:00:00.000Z"
	h.updateAttachments(running.ID, []session.Attachment{mismatched})
	proof, err := h.service.InspectForKillStable(h.state(running.ID))
	if err != nil {
		t.Fatalf("InspectForKillStable: %v", err)
	}
	if !proof.ScanRecovered || len(proof.Bindings) != 2 {
		t.Fatalf("proof = %+v", proof)
	}
	// scan 预算耗尽时安全失败。
	h.expireScanDeadline()
	_, err = h.service.InspectForKillStable(h.state(running.ID))
	h.requireCode(err, workspace.CodeScanTimeout)
}

// TestKillProofRejectsUnsafeBinding 覆盖 unsafe forward binding 不被当成 orphan。
func TestKillProofRejectsUnsafeBinding(t *testing.T) {
	h := newHarness(t)
	running := h.seedRunning("alpha")
	canonical := h.workspaceAt("w1")
	writeRawBinding(t, h, canonical, `{"schemaVersion":1}`)
	h.updateAttachments(running.ID, []session.Attachment{{
		BindingID:     "62000000-0000-4000-8000-000000000021",
		WorkspacePath: canonical.Path,
		WorkspaceHash: canonical.Hash,
		AttachedAt:    h.now(),
	}})
	_, err := h.service.InspectForKillStable(h.state(running.ID))
	h.requireCode(err, CodeBindingCorrupt)
}

// toKilling 把 running state 推进到 killing（测试预置用）。
func (h *harness) toKilling(sessionID string) *session.KillingState {
	h.t.Helper()
	state := h.state(sessionID).(*session.RunningState)
	meta := h.nextMeta(state.Meta)
	storageValue := state.Storage
	killing := &session.KillingState{
		Meta:   meta,
		Status: session.StatusKilling,
		Operation: session.KillOperation{
			Kind: "kill", OperationID: "63000000-0000-4000-8000-000000000001",
			ReceiptID: "63000000-0000-4000-8000-000000000002", Stage: session.KillCommitted,
			Target: session.KillingTarget{
				Kind: session.KillTargetAllocated, Storage: &storageValue,
				StoppedResources: stoppedResourcesOf(state),
			},
			Resources: pendingResources(),
		},
		Residuals: []session.Residual{}, FailureAudit: []session.FailureAuditEntry{},
	}
	handle := h.mustLock(sessionID)
	defer func() { _ = h.locks.Release(handle) }()
	if err := h.repo.CompareAndSwapState(handle, state.Revision, killing); err != nil {
		h.t.Fatalf("CompareAndSwapState(killing): %v", err)
	}
	return killing
}

// stoppedResourcesOf 由 run 派生 stopped 路径模板。
func stoppedResourcesOf(running *session.RunningState) *session.StoppedResources {
	value := session.StoppedResourcesFromRun(running.CurrentRun)
	return &value
}

// pendingResources 返回全部 pending 的 killing 资源状态。
func pendingResources() session.KillResources {
	return session.KillResources{
		Process: session.KillResourcePending, Sidecars: session.KillResourcePending,
		Storage: session.KillResourcePending, Runtime: session.KillResourcePending,
		Operations: session.KillResourcePending, Config: session.KillResourcePending,
		State:             session.KillResourcePending,
		WorkspaceBindings: session.KillResourcePending,
	}
}

// TestDetachAllWithoutAttachments 覆盖没有 reverse 条目的 killing state。
func TestDetachAllWithoutAttachments(t *testing.T) {
	h := newHarness(t)
	running := h.seedRunning("alpha")
	detach, err := h.service.CommitKillDetachAll(h.toKilling(running.ID))
	if err != nil {
		t.Fatalf("CommitKillDetachAll: %v", err)
	}
	if !detach.Skipped || len(detach.Workspaces) != 0 {
		t.Fatalf("detach = %+v", detach)
	}
}

// TestPlanAutoAttachUsesAncestor 覆盖 `session new` 的 plan 使用最近祖先 binding。
func TestPlanAutoAttachUsesAncestor(t *testing.T) {
	h := newHarness(t)
	root := h.workspaceAt("repo")
	child := filepath.Join(root.Path, "app")
	if err := os.MkdirAll(child, 0o700); err != nil {
		t.Fatalf("mkdir child: %v", err)
	}
	running := h.seedRunning("alpha")
	binding := workspace.Binding{
		SchemaVersion: workspace.BindingSchemaVersion,
		BindingID:     "64000000-0000-4000-8000-000000000001",
		WorkspacePath: root.Path, WorkspaceHash: root.Hash,
		SessionID: running.ID, SessionName: running.Name, AttachedAt: h.now(),
	}
	if err := h.bindings.Write(binding); err != nil {
		t.Fatalf("write binding: %v", err)
	}
	h.updateAttachments(running.ID, []session.Attachment{workspace.ProjectAttachment(binding)})
	h.setCwd(child)
	operationID, _ := h.newUUID()
	bindingID, _ := h.newUUID()
	plan, err := h.service.AutoAttachPlanFor(operationID, bindingID)
	if err != nil {
		t.Fatalf("AutoAttachPlanFor: %v", err)
	}
	if plan.Cwd != canonicalOf(t, child).Path || plan.BindingRoot != root.Path {
		t.Fatalf("plan = %+v", plan)
	}
	if plan.ExpectedBindingDigest == nil || *plan.ExpectedBindingDigest == "" {
		t.Fatalf("expectedBindingDigest = %v", plan.ExpectedBindingDigest)
	}
}

// TestDiscoveryRejectsPendingJournal 覆盖只读 discovery 在 pending journal 时安全失败。
func TestDiscoveryRejectsPendingJournal(t *testing.T) {
	h := newHarness(t)
	h.seedRunning("alpha")
	cwd := canonicalOf(t, h.currentCwd())
	operationID, _ := h.newUUID()
	if err := h.registry.WriteEpoch(workspace.MutatingEpoch(1, operationID), true); err != nil {
		t.Fatalf("WriteEpoch: %v", err)
	}
	_, err := h.service.discovery.Nearest()
	h.requireCode(err, workspace.CodeRecoveryRequired)
	_, attachErr := h.attach("alpha")
	if attachErr != nil {
		// attach 会先 reconcile：odd epoch + 无 journal 只推进 even，然后正常 attach。
		t.Fatalf("attach should recover an odd epoch without journal: %v", attachErr)
	}
	if binding := h.binding(cwd); binding == nil {
		t.Fatalf("binding must exist after attach")
	}
	_ = protocol.Object{}
}

// TestConcurrentAttachOnSameWorkspace 覆盖两个 attach 并发争同一 workspace。
//
// 事务锁是 non-blocking：一个成功，另一个要么拿到锁后走幂等 fast path（changed=false），要么
// 直接得到 SESSION_LOCKED。两种结果都不能产生双写或多余 attachment。
func TestConcurrentAttachOnSameWorkspace(t *testing.T) {
	h := newHarness(t)
	running := h.seedRunning("alpha")
	var wait sync.WaitGroup
	outcomes := make([]Outcome, 2)
	errs := make([]error, 2)
	for index := 0; index < 2; index++ {
		wait.Add(1)
		go func(slot int) {
			defer wait.Done()
			outcomes[slot], errs[slot] = h.attach("alpha")
		}(index)
	}
	wait.Wait()
	succeeded := 0
	for index := range errs {
		if errs[index] == nil {
			succeeded++
			continue
		}
		if code := protocol.FromError(errs[index]).Code; code != lock.CodeLocked {
			t.Fatalf("unexpected error: %v", errs[index])
		}
	}
	if succeeded == 0 {
		t.Fatalf("at least one attach must succeed: %+v", errs)
	}
	state := h.state(running.ID)
	if len(state.Identity().Attachments) != 1 {
		t.Fatalf("attachments = %+v", state.Identity().Attachments)
	}
	canonical := canonicalOf(t, h.currentCwd())
	if binding := h.binding(canonical); binding == nil || binding.SessionID != running.ID {
		t.Fatalf("binding = %+v", binding)
	}
}

// TestUseCaseFillsDefaultDependencies 覆盖“默认值只补在内部副本上”的回归。
//
// 只给必填项的 Deps 构造 UseCase 后，Identity/Clock/NewUUID 必须与 Service 共用同一份默认实现；
// 随后走一次会调用 NewUUID 的 attach 路径，确保不是只在结构体里“看起来非 nil”。
func TestUseCaseFillsDefaultDependencies(t *testing.T) {
	h := newHarness(t)
	stopped := h.seedStopped("alpha")
	// 默认 Identity 走 OS cwd + realpath；切到临时目录，绝不在仓库目录写 binding。
	workspaceDir := t.TempDir()
	previous, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if err := os.Chdir(workspaceDir); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(previous) })

	useCase, err := NewUseCase(Deps{
		Paths: h.paths, Repository: h.repo, Locks: h.locks,
		Bindings: h.bindings, Registry: h.registry,
	})
	if err != nil {
		t.Fatalf("NewUseCase: %v", err)
	}
	if useCase.deps.Identity == nil || useCase.deps.Clock == nil || useCase.deps.NewUUID == nil {
		t.Fatalf("defaults were not applied to UseCase.deps: %+v", useCase.deps)
	}
	if useCase.service.deps.NewUUID == nil || useCase.service.deps.Identity == nil {
		t.Fatalf("defaults were not applied to Service.deps: %+v", useCase.service.deps)
	}
	outcome, err := useCase.Attach(SelectorInput{Session: "alpha"})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	data := ProjectAttach(outcome)
	if !data.Changed || data.Session == nil || data.Session.ID != stopped.ID {
		t.Fatalf("outcome = %+v", data)
	}
	canonical := canonicalOf(t, workspaceDir)
	binding := h.binding(canonical)
	if binding == nil || binding.SessionID != stopped.ID {
		t.Fatalf("binding = %+v", binding)
	}
}
