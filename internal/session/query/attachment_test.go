package query

import (
	"context"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/status"
	"w2x/internal/session/workspace"
)

// fakeSnapshotter 是可控的只读 attachment 注册表观察端口。
type fakeSnapshotter struct {
	// snapshot 返回本次观察结论；zero value 表示全部 stable。
	snapshot workspace.Snapshot
	err      error
	// calls 记录观察次数；查询必须只观察，不重复 reconcile。
	calls int
}

// AttachmentSnapshot 实现 AttachmentSnapshotter。
func (f *fakeSnapshotter) AttachmentSnapshot([]string) (workspace.Snapshot, error) {
	f.calls++
	return f.snapshot, f.err
}

// withSnapshotter 构造注入 attachment 快照端口的用例。
func (h *harness) withSnapshotter(prover OwnershipProver, snapshotter AttachmentSnapshotter) *UseCase {
	return h.useCaseWith(prover, useCaseOptions{Attachments: snapshotter})
}

// runningWithMarker 写入一个 running + creationCommit 的 state。
//
// 它只用于投影测试：state 本身仍然通过 EncodeState 的 marker 交叉校验。
func (h *harness) runningWithMarker(name string, phase string) *session.RunningState {
	h.t.Helper()
	state, _ := h.running(name)
	state.CreationCommit = &session.CreationCommit{
		OperationID: state.CreationOperationID,
		Phase:       phase,
		AutoAttachPlan: session.AutoAttachPlan{
			OperationID:   state.CreationOperationID,
			BindingID:     h.newUUID(),
			Cwd:           "/repo/app/src",
			BindingRoot:   "/repo/app",
			WorkspaceHash: "a1946ac92492d2347c6235b4d2611184b1946ac92492d2347c6235b4d2611184",
		},
	}
	h.writeState(state)
	return state
}

// TestStatusReportsPendingAttachmentTransaction 覆盖 pending journal 时 status 的安全失败。
//
// 只读查询不 reconcile：它必须返回 SESSION_ATTACHMENT_RECOVERY_REQUIRED，而不是把上一次的
// reverse index 当成 verified。
func TestStatusReportsPendingAttachmentTransaction(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("pending")
	state, _ := h.running(name)
	snapshotter := &fakeSnapshotter{snapshot: workspace.Snapshot{
		PendingIDs: []string{state.ID}, Reason: "pending-transaction",
	}}
	useCase := h.withSnapshotter(&fakeProver{}, snapshotter)
	_, err := useCase.Status(context.Background(), StatusInput{Session: stringPtr(name)})
	pe := protocol.FromError(err)
	if pe == nil || pe.Code != workspace.CodeRecoveryRequired {
		t.Fatalf("code = %v (%v), want %s", pe, err, workspace.CodeRecoveryRequired)
	}
	if pe.Details["sessionId"] != state.ID || pe.Details["reason"] != "pending-transaction" {
		t.Fatalf("details = %+v", pe.Details)
	}
	if snapshotter.calls != 1 {
		t.Fatalf("snapshot calls = %d, want 1", snapshotter.calls)
	}
}

// TestStatusIgnoresUnrelatedPendingTransaction 覆盖无关事务不影响本次查询。
func TestStatusIgnoresUnrelatedPendingTransaction(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("stable")
	h.running(name)
	snapshotter := &fakeSnapshotter{}
	item := mustStatusWith(t, h, &fakeProver{}, snapshotter, StatusInput{Session: stringPtr(name)})
	if item.Session.Name != name {
		t.Fatalf("item = %+v", item.Session)
	}
}

// TestStatusProjectsCreationCommitMarker 覆盖 creationCommit 的公开投影与 warning/hint。
func TestStatusProjectsCreationCommitMarker(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("marker")
	state := h.runningWithMarker(name, "auto-attach-pending")
	item := mustStatus(t, h, &fakeProver{}, StatusInput{Session: stringPtr(name)})
	durable, ok := item.Durable.(status.RunningDurable)
	if !ok {
		t.Fatalf("durable = %T", item.Durable)
	}
	if durable.CreationCommit == nil {
		t.Fatalf("creationCommit must not be null while the marker exists")
	}
	if durable.CreationCommit.Phase != "auto-attach-pending" ||
		durable.CreationCommit.OperationID != state.CreationOperationID ||
		durable.CreationCommit.Workspace.Path != "/repo/app" {
		t.Fatalf("creationCommit = %+v", durable.CreationCommit)
	}
	var warning *protocol.Warning
	for index := range item.Warnings {
		if item.Warnings[index].Code == CodeAutoAttachPending {
			warning = &item.Warnings[index]
		}
	}
	if warning == nil || warning.Details["phase"] != "auto-attach-pending" {
		t.Fatalf("warnings = %+v", item.Warnings)
	}
	var hint *protocol.Hint
	for index := range item.Hints {
		if item.Hints[index].Code == CodeRetryNew {
			hint = &item.Hints[index]
		}
	}
	if hint == nil || hint.Command == nil {
		t.Fatalf("hints = %+v", item.Hints)
	}
	argv := hint.Command.Argv
	if len(argv) != 4 || argv[0] != "w2x" || argv[1] != "session" || argv[2] != "new" || argv[3] != name {
		t.Fatalf("hint argv = %v", argv)
	}
}

// TestStatusWithoutMarkerKeepsCreationCommitNull 覆盖已收尾的 running 仍输出 null。
func TestStatusWithoutMarkerKeepsCreationCommitNull(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("done")
	h.running(name)
	item := mustStatus(t, h, &fakeProver{}, StatusInput{Session: stringPtr(name)})
	durable, ok := item.Durable.(status.RunningDurable)
	if !ok || durable.CreationCommit != nil {
		t.Fatalf("durable = %+v", item.Durable)
	}
}

// TestListMarksOnlyAffectedSessionRecoveryRequired 覆盖 list 的逐条 recovery-required 投影。
func TestListMarksOnlyAffectedSessionRecoveryRequired(t *testing.T) {
	h := newHarness(t)
	pending, _ := h.running("a-pending")
	stable, _ := h.running("b-stable")
	snapshotter := &fakeSnapshotter{snapshot: workspace.Snapshot{
		PendingIDs: []string{pending.ID}, Reason: "pending-transaction",
	}}
	result, err := h.withSnapshotter(&fakeProver{}, snapshotter).List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(result.Items) != 2 {
		t.Fatalf("items = %d", len(result.Items))
	}
	byID := map[string]status.Item{}
	for _, item := range result.Items {
		if item.Status == nil {
			t.Fatalf("unexpected failure item: %+v", item.Failure)
		}
		byID[item.Status.Session.ID] = *item.Status
	}
	pendingItem := byID[pending.ID]
	pendingDurable, ok := pendingItem.Durable.(status.RunningDurable)
	if !ok {
		t.Fatalf("pending durable = %T", pendingDurable)
	}
	recovery, ok := pendingDurable.Attachments.(status.AttachmentsRecoveryRequired)
	if !ok || recovery.Status != "recovery-required" || recovery.Reason != "pending-transaction" {
		t.Fatalf("pending attachments = %#v", pendingDurable.Attachments)
	}
	foundNested := false
	for _, warning := range pendingItem.Warnings {
		if warning.Code == CodeAttachmentRecoveryRequired {
			foundNested = true
		}
	}
	if !foundNested {
		t.Fatalf("pending warnings = %+v", pendingItem.Warnings)
	}
	stableDurable, ok := byID[stable.ID].Durable.(status.RunningDurable)
	if !ok {
		t.Fatalf("stable durable = %T", byID[stable.ID].Durable)
	}
	if attachments, ok := stableDurable.Attachments.(status.Attachments); !ok || attachments.Status != "verified" {
		t.Fatalf("stable attachments = %#v", stableDurable.Attachments)
	}
	if len(result.Warnings) != 1 || result.Warnings[0].Code != CodeAttachmentRecoveryRequired {
		t.Fatalf("outer warnings = %+v", result.Warnings)
	}
	if snapshotter.calls != 1 {
		t.Fatalf("snapshot calls = %d", snapshotter.calls)
	}
}

// TestListProjectsCreationCommitMarker 覆盖 list 也投影 marker。
func TestListProjectsCreationCommitMarker(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("list-marker")
	state := h.runningWithMarker(name, "attachment-verified-name-pending")
	result, err := h.useCase(&fakeProver{}).List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(result.Items) != 1 || result.Items[0].Status == nil {
		t.Fatalf("items = %+v", result.Items)
	}
	item := *result.Items[0].Status
	durable, ok := item.Durable.(status.RunningDurable)
	if !ok || durable.CreationCommit == nil ||
		durable.CreationCommit.Phase != "attachment-verified-name-pending" ||
		durable.CreationCommit.OperationID != state.CreationOperationID {
		t.Fatalf("durable = %+v", item.Durable)
	}
}

// mustStatusWith 用注入 snapshotter 的用例执行 status。
func mustStatusWith(
	t *testing.T,
	h *harness,
	prover OwnershipProver,
	snapshotter AttachmentSnapshotter,
	input StatusInput,
) status.Item {
	t.Helper()
	result, err := h.withSnapshotter(prover, snapshotter).Status(context.Background(), input)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	return result.Data
}
