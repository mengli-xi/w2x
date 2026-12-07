package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage"
)

// testPaths 构造临时 HOME 下的 go-v1 布局。
func testPaths(t *testing.T) storage.Paths {
	t.Helper()
	paths, err := storage.NewPaths(t.TempDir())
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	return paths
}

// canonicalFor 解析一个真实目录的 canonical workspace。
func canonicalFor(t *testing.T, dir string) Canonical {
	t.Helper()
	canonical, err := OSIdentity{Cwd: func() (string, error) { return dir, nil }}.Current()
	if err != nil {
		t.Fatalf("identity: %v", err)
	}
	return canonical
}

// TestCanonicalizeKeepsIdentity 覆盖 hash/canonical path 的固定语义。
func TestCanonicalizeKeepsIdentity(t *testing.T) {
	canonical, err := Canonicalize("/repo/app/")
	if err != nil {
		t.Fatalf("Canonicalize: %v", err)
	}
	if canonical.Path != "/repo/app" {
		t.Fatalf("path = %q", canonical.Path)
	}
	hash, err := Hash("/repo/app")
	if err != nil {
		t.Fatalf("Hash: %v", err)
	}
	if canonical.Hash != hash || len(hash) != 64 {
		t.Fatalf("hash = %q", canonical.Hash)
	}
	if _, err := Canonicalize("relative/path"); err == nil {
		t.Fatalf("relative path must be rejected")
	}
	long := "/" + strings.Repeat("a", MaxPathBytes)
	if _, err := Canonicalize(long); err == nil {
		t.Fatalf("over-long path must be rejected")
	} else if protocol.FromError(err).Code != CodePathTooLong {
		t.Fatalf("code = %s", protocol.FromError(err).Code)
	}
}

// TestBindingRoundTripAndDigest 覆盖 binding 编解码与 digest。
func TestBindingRoundTripAndDigest(t *testing.T) {
	canonical, err := Canonicalize("/repo/app")
	if err != nil {
		t.Fatalf("Canonicalize: %v", err)
	}
	binding := Binding{
		SchemaVersion: BindingSchemaVersion,
		BindingID:     "60000000-0000-4000-8000-000000000001",
		WorkspacePath: canonical.Path,
		WorkspaceHash: canonical.Hash,
		SessionID:     "70000000-0000-4000-8000-000000000001",
		SessionName:   "ios-login",
		AttachedAt:    "2026-11-20T10:00:00.000Z",
	}
	document, err := EncodeBinding(binding)
	if err != nil {
		t.Fatalf("EncodeBinding: %v", err)
	}
	decoded, err := DecodeBinding(document, canonical)
	if err != nil {
		t.Fatalf("DecodeBinding: %v", err)
	}
	if !SameBinding(&decoded, &binding) {
		t.Fatalf("decoded = %+v", decoded)
	}
	digest, err := BindingDigest(&binding)
	if err != nil || digest == nil || len(*digest) != 64 {
		t.Fatalf("digest = %v err=%v", digest, err)
	}
	absent, err := BindingDigest(nil)
	if err != nil || absent != nil {
		t.Fatalf("nil digest = %v err=%v", absent, err)
	}
	// 目录 hash 与记录不一致：不能把它当成“另一层没有绑定”。
	other, err := Canonicalize("/repo/other")
	if err != nil {
		t.Fatalf("Canonicalize: %v", err)
	}
	if _, err := DecodeBinding(document, other); err == nil {
		t.Fatalf("path mismatch must be rejected")
	}
	// 未知字段必须拒绝。
	mutated := strings.Replace(string(document), `"schemaVersion":1`, `"schemaVersion":1,"extra":1`, 1)
	if _, err := DecodeBinding([]byte(mutated), canonical); err == nil {
		t.Fatalf("unknown field must be rejected")
	}
}

// TestRepositoryReadRejectsUnsafeEntries 覆盖 symlink / 权限 / 超限等不安全条目。
func TestRepositoryReadRejectsUnsafeEntries(t *testing.T) {
	paths := testPaths(t)
	repository, err := NewRepository(paths)
	if err != nil {
		t.Fatalf("NewRepository: %v", err)
	}
	dir := t.TempDir()
	canonical := canonicalFor(t, dir)
	// 没有目录时读取是“没有绑定”，而不是错误。
	binding, err := repository.Read(canonical)
	if err != nil || binding != nil {
		t.Fatalf("absent binding = %+v err=%v", binding, err)
	}
	if err := repository.Write(Binding{
		SchemaVersion: BindingSchemaVersion,
		BindingID:     "60000000-0000-4000-8000-000000000002",
		WorkspacePath: canonical.Path, WorkspaceHash: canonical.Hash,
		SessionID: "70000000-0000-4000-8000-000000000002", SessionName: "alpha",
		AttachedAt: "2026-11-20T10:00:00.000Z",
	}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if read, err := repository.Read(canonical); err != nil || read == nil {
		t.Fatalf("Read = %+v err=%v", read, err)
	}
	file, err := paths.WorkspaceBindingFile(canonical.Hash)
	if err != nil {
		t.Fatalf("BindingFile: %v", err)
	}
	if err := os.Chmod(file, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if _, err := repository.Read(canonical); err == nil {
		t.Fatalf("wide file mode must be rejected")
	}
	if err := os.Chmod(file, 0o600); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatalf("remove binding: %v", err)
	}
	target := filepath.Join(t.TempDir(), "elsewhere.json")
	if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	if err := os.Symlink(target, file); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := repository.Read(canonical); err == nil {
		t.Fatalf("symlink binding must be rejected")
	}
}

// TestJournalValidation 覆盖 journal cap、graph 闭合与 canonical 要求。
func TestJournalValidation(t *testing.T) {
	paths := testPaths(t)
	repository, err := NewRepository(paths)
	if err != nil {
		t.Fatalf("NewRepository: %v", err)
	}
	registry, err := NewRegistry(paths)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	_ = repository
	// fresh registry：Observe 视为 stable epoch 0，不创建文件。
	observation, err := registry.Observe()
	if err != nil || observation.HasPending() || observation.StableValue() != 0 {
		t.Fatalf("observation = %+v err=%v", observation, err)
	}
	if _, err := os.Lstat(paths.AttachmentEpochFile()); !os.IsNotExist(err) {
		t.Fatalf("read-only observe must not create the epoch file: %v", err)
	}
	// journal 存在但 epoch 缺失违反写序。
	dir, err := Canonicalize("/repo/app")
	if err != nil {
		t.Fatalf("Canonicalize: %v", err)
	}
	binding := Binding{
		SchemaVersion: BindingSchemaVersion,
		BindingID:     "60000000-0000-4000-8000-000000000003",
		WorkspacePath: dir.Path, WorkspaceHash: dir.Hash,
		SessionID: "70000000-0000-4000-8000-000000000003", SessionName: "alpha",
		AttachedAt: "2026-11-20T10:00:00.000Z",
	}
	if err := registry.CreateJournal(Journal{
		SchemaVersion: JournalSchemaVersion,
		OperationID:   "70000000-0000-4000-8000-000000000004",
		Kind:          KindAttach, CreatedAt: "2026-11-20T10:00:00.000Z",
		Sessions: []JournalSession{}, Bindings: []JournalBinding{},
	}); err == nil {
		t.Fatalf("journal without sessions must be rejected")
	}
	if _, err := registry.Observe(); err != nil {
		// CreateJournal 失败后没有留下文件。
		t.Fatalf("Observe: %v", err)
	}
	// epoch 奇偶与 operationId 组合必须自洽。
	if err := MutatingEpoch(2, "70000000-0000-4000-8000-000000000004").Validate(); err == nil {
		t.Fatalf("even mutating epoch must be rejected")
	}
	if err := StableEpoch(1).Validate(); err == nil {
		t.Fatalf("odd stable epoch must be rejected")
	}
	// forward/reverse 图必须闭合：只有 forward 没有 reverse 的 journal 不可 replay。
	state := seededStoppedState(t)
	sessionEntry, err := journalSessionForTest(state)
	if err != nil {
		t.Fatalf("journalSessionForTest: %v", err)
	}
	digest, err := BindingDigest(&binding)
	if err != nil {
		t.Fatalf("BindingDigest: %v", err)
	}
	journal := Journal{
		SchemaVersion: JournalSchemaVersion,
		OperationID:   "70000000-0000-4000-8000-000000000004",
		Kind:          KindAttach, CreatedAt: "2026-11-20T10:00:00.000Z",
		Sessions: []JournalSession{sessionEntry},
		Bindings: []JournalBinding{{
			BindingID: binding.BindingID, WorkspacePath: binding.WorkspacePath,
			WorkspaceHash: binding.WorkspaceHash, ExpectedBindingDigest: nil,
			FinalBindingDigest: digest, FinalBinding: &binding,
		}},
	}
	if err := ValidateJournal(journal); err == nil {
		t.Fatalf("journal without reverse entry must be rejected")
	}
}

// seededStoppedState 构造一个合法的 stopped state（journal 校验只需要 schema 与身份）。
func seededStoppedState(t *testing.T) session.State {
	t.Helper()
	// 直接构造 stopped 需要完整 storage/run 证据；这里复用 session 包的严格校验构造一个
	// 只有创建阶段的 state 也能覆盖 journal 的 graph 规则，因此改用 creating。
	state, err := session.NewCreatingState(session.NewCreatingInput{
		ID:   "70000000-0000-4000-8000-000000000010",
		Name: "alpha",
		Operation: session.CreatingOperation{
			Kind: "new", OperationID: "70000000-0000-4000-8000-000000000011",
			IncarnationID:           "70000000-0000-4000-8000-000000000012",
			NormalizedOptionsDigest: strings.Repeat("b", 64),
			AutoAttachPlan: session.AutoAttachPlan{
				OperationID:   "70000000-0000-4000-8000-000000000011",
				BindingID:     "70000000-0000-4000-8000-000000000013",
				Cwd:           "/repo/app",
				BindingRoot:   "/repo/app",
				WorkspaceHash: strings.Repeat("c", 64),
			},
		},
		LaunchIntent: session.LaunchIntent{
			RequestCache: session.RequestCacheSetting{Size: 3000, Source: session.SourceDefault},
			Plugins:      session.PluginPlan{Mode: session.PluginModeDefault, Requested: []session.RequestedPlugin{}},
		},
		Clock: session.SystemClock{},
	})
	if err != nil {
		t.Fatalf("NewCreatingState: %v", err)
	}
	return state
}

// journalSessionForTest 构造 journal 的 expected/final 对（final 只改 updatedAt/revision，
// 以保持 schema 合法；它不参与本测试要验证的图闭合规则）。
func journalSessionForTest(state session.State) (JournalSession, error) {
	expectedDigest, err := DigestOfState(state)
	if err != nil {
		return JournalSession{}, err
	}
	creating := state.(*session.CreatingState)
	meta := creating.Meta
	meta.Revision = creating.Revision + 1
	meta.UpdatedAt = session.FormatTimestamp(session.SystemClock{}.Now())
	next := &session.CreatingState{
		Meta: meta, Status: session.StatusCreating, Stage: creating.Stage,
		Operation: creating.Operation, Candidate: creating.Candidate,
		RetiredCandidates: creating.RetiredCandidates, FailureAudit: creating.FailureAudit,
	}
	finalDigest, err := DigestOfState(next)
	if err != nil {
		return JournalSession{}, err
	}
	document, err := session.EncodeState(next)
	if err != nil {
		return JournalSession{}, err
	}
	return JournalSession{
		SessionID: creating.ID,
		Expected:  JournalStateRef{Revision: creating.Revision, StateDigest: expectedDigest},
		Final:     JournalStateFinal{Revision: meta.Revision, StateDigest: finalDigest, State: document},
	}, nil
}

// TestDiscoveryFindsAncestorFromSubdirectory 覆盖从子目录向上找到祖先 binding。
func TestDiscoveryFindsAncestorFromSubdirectory(t *testing.T) {
	paths := testPaths(t)
	repository, err := NewRepository(paths)
	if err != nil {
		t.Fatalf("NewRepository: %v", err)
	}
	registry, err := NewRegistry(paths)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	root := t.TempDir()
	nested := filepath.Join(root, "app", "src")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	rootCanonical := canonicalFor(t, root)
	if err := repository.Write(Binding{
		SchemaVersion: BindingSchemaVersion,
		BindingID:     "60000000-0000-4000-8000-000000000004",
		WorkspacePath: rootCanonical.Path, WorkspaceHash: rootCanonical.Hash,
		SessionID: "70000000-0000-4000-8000-000000000005", SessionName: "alpha",
		AttachedAt: "2026-11-20T10:00:00.000Z",
	}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	discovery, err := NewDiscovery(OSIdentity{Cwd: func() (string, error) { return nested, nil }}, repository, registry)
	if err != nil {
		t.Fatalf("NewDiscovery: %v", err)
	}
	located, err := discovery.Nearest()
	if err != nil || located == nil || located.Workspace.Path != rootCanonical.Path {
		t.Fatalf("located = %+v err=%v", located, err)
	}
	attachment, err := discovery.NearestAttachment()
	if err != nil || attachment == nil || attachment.SessionID != located.Binding.SessionID {
		t.Fatalf("attachment = %+v err=%v", attachment, err)
	}
}

// TestAttachmentSnapshotReportsPendingTransaction 覆盖只读 attachment 快照的三种事实。
func TestAttachmentSnapshotReportsPendingTransaction(t *testing.T) {
	paths := testPaths(t)
	repository, err := NewRepository(paths)
	if err != nil {
		t.Fatalf("NewRepository: %v", err)
	}
	registry, err := NewRegistry(paths)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	discovery, err := NewDiscovery(OSIdentity{Cwd: func() (string, error) { return t.TempDir(), nil }},
		repository, registry)
	if err != nil {
		t.Fatalf("NewDiscovery: %v", err)
	}
	// fresh registry：全部 stable，且不创建任何文件。
	snapshot, err := discovery.AttachmentSnapshot([]string{"70000000-0000-4000-8000-000000000001"})
	if err != nil || snapshot.AnyPending() {
		t.Fatalf("fresh snapshot = %+v err=%v", snapshot, err)
	}
	if _, err := os.Lstat(paths.AttachmentEpochFile()); !os.IsNotExist(err) {
		t.Fatalf("read-only snapshot must not create the epoch file: %v", err)
	}
	// odd epoch、无 journal：commit 前崩溃窗口，无法判断涉及谁，conservative 标记全部请求。
	if err := registry.WriteEpoch(MutatingEpoch(1, "70000000-0000-4000-8000-000000000009"), true); err != nil {
		t.Fatalf("WriteEpoch: %v", err)
	}
	snapshot, err = discovery.AttachmentSnapshot([]string{
		"70000000-0000-4000-8000-000000000001", "70000000-0000-4000-8000-000000000002",
	})
	if err != nil {
		t.Fatalf("AttachmentSnapshot: %v", err)
	}
	if len(snapshot.PendingIDs) != 2 || snapshot.Reason != "pending-transaction" {
		t.Fatalf("snapshot = %+v", snapshot)
	}
}

// TestAttachmentSnapshotIgnoresUnrelatedJournal 覆盖无关事务不污染其他 Session。
func TestAttachmentSnapshotIgnoresUnrelatedJournal(t *testing.T) {
	paths := testPaths(t)
	repository, err := NewRepository(paths)
	if err != nil {
		t.Fatalf("NewRepository: %v", err)
	}
	registry, err := NewRegistry(paths)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	discovery, err := NewDiscovery(OSIdentity{Cwd: func() (string, error) { return t.TempDir(), nil }},
		repository, registry)
	if err != nil {
		t.Fatalf("NewDiscovery: %v", err)
	}
	state := seededStoppedState(t)
	sessionEntry, err := journalSessionForTest(state)
	if err != nil {
		t.Fatalf("journalSessionForTest: %v", err)
	}
	operationID := "70000000-0000-4000-8000-000000000021"
	journal := Journal{
		SchemaVersion: JournalSchemaVersion,
		OperationID:   operationID,
		Kind:          KindAttach,
		CreatedAt:     "2026-11-20T10:00:00.000Z",
		Sessions:      []JournalSession{sessionEntry},
		Bindings:      []JournalBinding{},
	}
	if err := registry.WriteEpoch(MutatingEpoch(1, operationID), true); err != nil {
		t.Fatalf("WriteEpoch: %v", err)
	}
	if err := registry.CreateJournal(journal); err != nil {
		t.Fatalf("CreateJournal: %v", err)
	}
	// 事务涉及 state.ID，另一个 UUID 因此保持 stable。
	snapshot, err := discovery.AttachmentSnapshot([]string{"70000000-0000-4000-8000-0000000000ff"})
	if err != nil || snapshot.AnyPending() {
		t.Fatalf("unrelated snapshot = %+v err=%v", snapshot, err)
	}
	snapshot, err = discovery.AttachmentSnapshot([]string{state.Identity().ID})
	if err != nil || !snapshot.Pending(state.Identity().ID) || snapshot.Reason != "pending-transaction" {
		t.Fatalf("related snapshot = %+v err=%v", snapshot, err)
	}
}
