package session

import (
	"os"
	"path/filepath"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/storage"
)

// fakeWorkspaces 是注入的 workspace attachment 端口。
type fakeWorkspaces struct {
	attachment *WorkspaceAttachment
	err        error
}

// NearestAttachment 返回预设结果。
func (f fakeWorkspaces) NearestAttachment() (*WorkspaceAttachment, error) {
	return f.attachment, f.err
}

// fakeReceipts 是注入的 kill 回执端口。
type fakeReceipts struct {
	receipts map[string]*KillReceipt
	err      error
}

// ReadReceipt 返回预设回执。
func (f fakeReceipts) ReadReceipt(sessionID string) (*KillReceipt, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.receipts[sessionID], nil
}

// fakeEnvironment 是注入的环境变量 lookup。
type fakeEnvironment map[string]string

// lookup 返回预设值；不存在时 present=false。
func (e fakeEnvironment) lookup(name string) (string, bool) {
	value, ok := e[name]
	return value, ok
}

// fixtureAttachment 构造与 seedAttachedSession 写入 state 的 attachment 一致快照。
func fixtureAttachment() Attachment {
	return Attachment{
		BindingID:     fixtureBindingID,
		WorkspacePath: "/Users/tester/project",
		WorkspaceHash: fixtureDigest(),
		AttachedAt:    fixtureNow,
	}
}

// seedAttachedSession 发布一份带 attachment 的 Session，并返回仓库。
func seedAttachedSession(t *testing.T) *Repository {
	t.Helper()
	paths := fixturePaths(t)
	repository := fixtureRepository(t, paths, nil)
	if err := repository.CreateNameRecord(fixtureNameLockHandle(), fixtureNameRecord()); err != nil {
		t.Fatalf("CreateNameRecord: %v", err)
	}
	// 初始 state 必须是空 attachment；attachment 只能由后续事务以 CAS 追加。
	if err := repository.CreateState(fixtureNameLockHandle(), fixtureCreatingState(nil)); err != nil {
		t.Fatalf("CreateState: %v", err)
	}
	attached := fixtureCreatingState(nil)
	attached.Attachments = []Attachment{fixtureAttachment()}
	asNext(fixtureCreatingState(nil), attached)
	if err := repository.CompareAndSwapState(fixtureSessionLockHandle(), 1, attached); err != nil {
		t.Fatalf("CompareAndSwapState: %v", err)
	}
	return repository
}

// workspaceAttachmentOf 用 attachment 记录构造端口返回的快照。
func workspaceAttachmentOf(t *testing.T, repository *Repository) WorkspaceAttachment {
	t.Helper()
	state, err := repository.ReadState(fixtureSessionID)
	if err != nil || state == nil {
		t.Fatalf("ReadState: %v", err)
	}
	entry := state.Identity().Attachments[0]
	return WorkspaceAttachment{
		BindingID:     entry.BindingID,
		SessionID:     state.Identity().ID,
		SessionName:   state.Identity().Name,
		WorkspacePath: entry.WorkspacePath,
		WorkspaceHash: entry.WorkspaceHash,
		AttachedAt:    entry.AttachedAt,
	}
}

// newResolver 构造带注入端口的解析器。
func newResolver(t *testing.T, options ResolverOptions) *Resolver {
	t.Helper()
	resolver, err := NewResolver(options)
	if err != nil {
		t.Fatalf("NewResolver: %v", err)
	}
	return resolver
}

// TestValidateSessionName 校验 name 语法，且不做 trim/大小写折叠。
func TestValidateSessionName(t *testing.T) {
	for _, name := range []string{"a", "ios-login", "abc123", "a-" + generateName(60)} {
		if err := ValidateSessionName(name); err != nil {
			t.Fatalf("ValidateSessionName(%q) = %v", name, err)
		}
	}
	cases := map[string]string{
		"IOS-Login":      CodeNameInvalid,
		" ios-login":     CodeNameInvalid,
		"ios-login ":     CodeNameInvalid,
		"-ios":           CodeNameInvalid,
		"ios-":           CodeNameInvalid,
		"ios_login":      CodeNameInvalid,
		"":               CodeNameInvalid,
		fixtureSessionID: CodeNameReserved,
	}
	for name, code := range cases {
		requireProtocolError(t, ValidateSessionName(name), code)
	}
	if err := ValidateSessionName(generateName(65)); err == nil {
		t.Fatal("ValidateSessionName accepted a 65-character name")
	}
}

// generateName 返回长度为 n 的合法 name（全部 'a'）。
func generateName(n int) string {
	out := make([]byte, n)
	for index := range out {
		out[index] = 'a'
	}
	return string(out)
}

// TestValidateSelector 校验 selector 语法。
func TestValidateSelector(t *testing.T) {
	selector, err := ValidateSelector(fixtureSessionID)
	if err != nil || selector.Kind != SelectorUUID || selector.Value != fixtureSessionID {
		t.Fatalf("uuid selector = %#v, %v", selector, err)
	}
	selector, err = ValidateSelector(fixtureSessionName)
	if err != nil || selector.Kind != SelectorName {
		t.Fatalf("name selector = %#v, %v", selector, err)
	}
	for _, value := range []string{"", "   ", " ios-login", "IOS-Login", "550E8400-E29B-41D4-A716-446655440000"} {
		requireProtocolError(t, validateSelectorError(value), CodeSelectorInvalid)
	}
}

// validateSelectorError 把 ValidateSelector 的错误转成 error。
func validateSelectorError(value string) error {
	_, err := ValidateSelector(value)
	return err
}

// TestResolvePositionalWins 校验显式 positional 的优先级。
func TestResolvePositionalWins(t *testing.T) {
	repository := seedAttachedSession(t)
	resolver := newResolver(t, ResolverOptions{
		Repository:  repository,
		Environment: fakeEnvironment{EnvSession: "does-not-exist"}.lookup,
		Workspaces:  fakeWorkspaces{attachment: ptr(workspaceAttachmentOf(t, repository))},
	})

	explicit := fixtureSessionName
	target, err := resolver.Resolve(&explicit)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if target.Source != TargetSourcePositional || target.Selector != fixtureSessionName {
		t.Fatalf("target = %#v", target)
	}
	if target.State.Identity().ID != fixtureSessionID {
		t.Fatalf("state id = %s", target.State.Identity().ID)
	}

	uuidSelector := fixtureSessionID
	target, err = resolver.Resolve(&uuidSelector)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if target.Source != TargetSourcePositional || target.Selector != fixtureSessionID {
		t.Fatalf("target = %#v", target)
	}
}

// TestResolvePositionalInvalidDoesNotFallBack 非法显式 selector 不回退。
func TestResolvePositionalInvalidDoesNotFallBack(t *testing.T) {
	repository := seedAttachedSession(t)
	resolver := newResolver(t, ResolverOptions{
		Repository:  repository,
		Environment: fakeEnvironment{EnvSession: fixtureSessionName}.lookup,
		Workspaces:  fakeWorkspaces{attachment: ptr(workspaceAttachmentOf(t, repository))},
	})
	invalid := "  " + fixtureSessionName
	requireProtocolError(t, resolveError(resolver, &invalid), CodeSelectorInvalid)
}

// resolveError 把 Resolve 的错误转成 error。
func resolveError(resolver *Resolver, explicit *string) error {
	_, err := resolver.Resolve(explicit)
	return err
}

// TestResolveEnvironment 校验 W2X_SESSION 分支。
func TestResolveEnvironment(t *testing.T) {
	repository := seedAttachedSession(t)

	t.Run("uuid", func(t *testing.T) {
		resolver := newResolver(t, ResolverOptions{
			Repository:  repository,
			Environment: fakeEnvironment{EnvSession: fixtureSessionID}.lookup,
		})
		target, err := resolver.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if target.Source != TargetSourceEnvironment || target.Selector != fixtureSessionID {
			t.Fatalf("target = %#v", target)
		}
	})
	t.Run("name", func(t *testing.T) {
		resolver := newResolver(t, ResolverOptions{
			Repository:  repository,
			Environment: fakeEnvironment{EnvSession: fixtureSessionName}.lookup,
		})
		target, err := resolver.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if target.Source != TargetSourceEnvironment || target.Selector != fixtureSessionName {
			t.Fatalf("target = %#v", target)
		}
	})
	t.Run("blank-does-not-fall-back", func(t *testing.T) {
		for _, value := range []string{"", "   ", "\t"} {
			resolver := newResolver(t, ResolverOptions{
				Repository:  repository,
				Environment: fakeEnvironment{EnvSession: value}.lookup,
				Workspaces:  fakeWorkspaces{attachment: ptr(workspaceAttachmentOf(t, repository))},
			})
			requireProtocolError(t, resolveError(resolver, nil), CodeSelectorInvalid)
		}
	})
	t.Run("invalid-does-not-fall-back", func(t *testing.T) {
		resolver := newResolver(t, ResolverOptions{
			Repository:  repository,
			Environment: fakeEnvironment{EnvSession: "IOS-Login"}.lookup,
			Workspaces:  fakeWorkspaces{attachment: ptr(workspaceAttachmentOf(t, repository))},
		})
		requireProtocolError(t, resolveError(resolver, nil), CodeSelectorInvalid)
	})
}

// TestResolveWorkspace 校验最近 workspace attachment 分支与交叉校验。
func TestResolveWorkspace(t *testing.T) {
	repository := seedAttachedSession(t)
	attachment := workspaceAttachmentOf(t, repository)

	t.Run("resolved", func(t *testing.T) {
		resolver := newResolver(t, ResolverOptions{
			Repository: repository,
			Workspaces: fakeWorkspaces{attachment: &attachment},
		})
		target, err := resolver.Resolve(nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if target.Source != TargetSourceWorkspace || target.Selector != fixtureSessionID {
			t.Fatalf("target = %#v", target)
		}
	})
	t.Run("session-name-mismatch", func(t *testing.T) {
		broken := attachment
		broken.SessionName = "other-session"
		resolver := newResolver(t, ResolverOptions{
			Repository: repository,
			Workspaces: fakeWorkspaces{attachment: &broken},
		})
		requireProtocolError(t, resolveError(resolver, nil), CodeWorkspaceBindingCorrupt)
	})
	t.Run("attachment-entry-mismatch", func(t *testing.T) {
		broken := attachment
		broken.AttachedAt = fixtureLater
		resolver := newResolver(t, ResolverOptions{
			Repository: repository,
			Workspaces: fakeWorkspaces{attachment: &broken},
		})
		requireProtocolError(t, resolveError(resolver, nil), CodeWorkspaceBindingCorrupt)
	})
	t.Run("unknown-session", func(t *testing.T) {
		broken := attachment
		broken.SessionID = fixtureOtherSessionID
		resolver := newResolver(t, ResolverOptions{
			Repository: repository,
			Workspaces: fakeWorkspaces{attachment: &broken},
		})
		requireProtocolError(t, resolveError(resolver, nil), CodeWorkspaceBindingCorrupt)
	})
	t.Run("port-error", func(t *testing.T) {
		resolver := newResolver(t, ResolverOptions{
			Repository: repository,
			Workspaces: fakeWorkspaces{err: protocol.NewError(protocol.CategoryOperational, CodeWorkspaceBindingCorrupt, "boom", nil)},
		})
		requireProtocolError(t, resolveError(resolver, nil), CodeWorkspaceBindingCorrupt)
	})
}

// TestResolveWithoutAnySource 完全没有目标来源时要求显式选择。
func TestResolveWithoutAnySource(t *testing.T) {
	repository := seedAttachedSession(t)
	resolver := newResolver(t, ResolverOptions{Repository: repository})
	err := requireProtocolError(t, resolveError(resolver, nil), CodeTargetRequired)
	if len(err.Hints) == 0 {
		t.Fatal("SESSION_TARGET_REQUIRED has no hint")
	}
}

// TestResolveNameResolutionFailures 覆盖按 name 解析的失败分支。
func TestResolveNameResolutionFailures(t *testing.T) {
	t.Run("not-found", func(t *testing.T) {
		repository := fixtureRepository(t, fixturePaths(t), nil)
		resolver := newResolver(t, ResolverOptions{Repository: repository})
		requireProtocolError(t, resolveError(resolver, ptr(fixtureSessionName)), CodeNotFound)
	})
	t.Run("reserved-without-state", func(t *testing.T) {
		paths := fixturePaths(t)
		repository := fixtureRepository(t, paths, nil)
		if err := repository.CreateNameRecord(fixtureNameLockHandle(), fixtureNameRecord()); err != nil {
			t.Fatalf("CreateNameRecord: %v", err)
		}
		resolver := newResolver(t, ResolverOptions{Repository: repository})
		requireProtocolError(t, resolveError(resolver, ptr(fixtureSessionName)), CodeCreationInProgress)
	})
	t.Run("active-without-state", func(t *testing.T) {
		paths := fixturePaths(t)
		repository := fixtureRepository(t, paths, nil)
		record := fixtureNameRecord()
		record.Phase = NamePhaseActive
		document, err := EncodeNameRecord(record)
		if err != nil {
			t.Fatalf("EncodeNameRecord: %v", err)
		}
		writeRawNameRecord(t, paths, fixtureSessionName, document)
		resolver := newResolver(t, ResolverOptions{Repository: repository})
		requireProtocolError(t, resolveError(resolver, ptr(fixtureSessionName)), CodeNameIndexCorrupt)
	})
	t.Run("operation-mismatch", func(t *testing.T) {
		paths := fixturePaths(t)
		repository := fixtureRepository(t, paths, nil)
		other := NewNameRecord(fixtureSessionName, fixtureSessionID, fixtureStopOperationID, fixtureFixedClock{now: fixtureTime})
		document, err := EncodeNameRecord(other)
		if err != nil {
			t.Fatalf("EncodeNameRecord: %v", err)
		}
		writeRawNameRecord(t, paths, fixtureSessionName, document)
		stateDocument, err := EncodeState(fixtureCreatingState(nil))
		if err != nil {
			t.Fatalf("EncodeState: %v", err)
		}
		writeRawState(t, paths, fixtureSessionID, stateDocument)
		resolver := newResolver(t, ResolverOptions{Repository: repository})
		requireProtocolError(t, resolveError(resolver, ptr(fixtureSessionName)), CodeNameIndexCorrupt)
	})
}

// TestResolveUUIDFailures 覆盖按 UUID 解析的失败分支与 kill 回执投影。
func TestResolveUUIDFailures(t *testing.T) {
	t.Run("not-found", func(t *testing.T) {
		repository := fixtureRepository(t, fixturePaths(t), nil)
		resolver := newResolver(t, ResolverOptions{Repository: repository})
		requireProtocolError(t, resolveError(resolver, ptr(fixtureSessionID)), CodeNotFound)
	})
	t.Run("already-killed", func(t *testing.T) {
		repository := fixtureRepository(t, fixturePaths(t), nil)
		resolver := newResolver(t, ResolverOptions{
			Repository: repository,
			Receipts: fakeReceipts{receipts: map[string]*KillReceipt{
				fixtureSessionID: {Phase: KillReceiptCompleted, NameMappingFinalized: true},
			}},
		})
		requireProtocolError(t, resolveError(resolver, ptr(fixtureSessionID)), CodeAlreadyKilled)
	})
	t.Run("completed-but-not-finalized", func(t *testing.T) {
		repository := fixtureRepository(t, fixturePaths(t), nil)
		resolver := newResolver(t, ResolverOptions{
			Repository: repository,
			Receipts: fakeReceipts{receipts: map[string]*KillReceipt{
				fixtureSessionID: {Phase: KillReceiptCompleted, NameMappingFinalized: false},
			}},
		})
		requireProtocolError(t, resolveError(resolver, ptr(fixtureSessionID)), CodeKillInProgress)
	})
	t.Run("kill-in-progress", func(t *testing.T) {
		repository := fixtureRepository(t, fixturePaths(t), nil)
		resolver := newResolver(t, ResolverOptions{
			Repository: repository,
			Receipts: fakeReceipts{receipts: map[string]*KillReceipt{
				fixtureSessionID: {Phase: KillReceiptCommittedKilling},
			}},
		})
		requireProtocolError(t, resolveError(resolver, ptr(fixtureSessionID)), CodeKillInProgress)
	})
	t.Run("name-index-missing", func(t *testing.T) {
		paths := fixturePaths(t)
		repository := fixtureRepository(t, paths, nil)
		document, err := EncodeState(fixtureCreatingState(nil))
		if err != nil {
			t.Fatalf("EncodeState: %v", err)
		}
		writeRawState(t, paths, fixtureSessionID, document)
		resolver := newResolver(t, ResolverOptions{Repository: repository})
		requireProtocolError(t, resolveError(resolver, ptr(fixtureSessionID)), CodeNameIndexCorrupt)
	})
	t.Run("name-index-mismatch", func(t *testing.T) {
		paths := fixturePaths(t)
		repository := fixtureRepository(t, paths, nil)
		other := NewNameRecord(fixtureSessionName, fixtureOtherSessionID, fixtureOperationID, fixtureFixedClock{now: fixtureTime})
		document, err := EncodeNameRecord(other)
		if err != nil {
			t.Fatalf("EncodeNameRecord: %v", err)
		}
		writeRawNameRecord(t, paths, fixtureSessionName, document)
		stateDocument, err := EncodeState(fixtureCreatingState(nil))
		if err != nil {
			t.Fatalf("EncodeState: %v", err)
		}
		writeRawState(t, paths, fixtureSessionID, stateDocument)
		resolver := newResolver(t, ResolverOptions{Repository: repository})
		requireProtocolError(t, resolveError(resolver, ptr(fixtureSessionID)), CodeNameIndexCorrupt)
	})
	t.Run("receipt-port-error", func(t *testing.T) {
		repository := fixtureRepository(t, fixturePaths(t), nil)
		resolver := newResolver(t, ResolverOptions{
			Repository: repository,
			Receipts:   fakeReceipts{err: protocol.NewError(protocol.CategoryOperational, "KILL_RECEIPT_IO_FAILED", "boom", nil)},
		})
		requireProtocolError(t, resolveError(resolver, ptr(fixtureSessionID)), "KILL_RECEIPT_IO_FAILED")
	})
}

// TestResolveDefaults 校验默认端口实现。
func TestResolveDefaults(t *testing.T) {
	repository := fixtureRepository(t, fixturePaths(t), nil)
	resolver := newResolver(t, ResolverOptions{Repository: repository})
	if value, present := NoEnvironment(EnvSession); present || value != "" {
		t.Fatalf("NoEnvironment = (%q, %v)", value, present)
	}
	if attachment, err := (NoWorkspaceAttachments{}).NearestAttachment(); attachment != nil || err != nil {
		t.Fatalf("NoWorkspaceAttachments = (%v, %v)", attachment, err)
	}
	if receipt, err := (NoKillReceipts{}).ReadReceipt(fixtureSessionID); receipt != nil || err != nil {
		t.Fatalf("NoKillReceipts = (%v, %v)", receipt, err)
	}
	requireProtocolError(t, resolveError(resolver, nil), CodeTargetRequired)
	if _, err := NewResolver(ResolverOptions{}); err == nil {
		t.Fatal("NewResolver accepted a missing repository")
	}
}

// writeRawNameRecord 在临时 HOME 里写入原始 name 记录。
func writeRawNameRecord(t *testing.T, paths storage.Paths, name string, document []byte) {
	t.Helper()
	root := paths.NamesRoot()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("mkdir names: %v", err)
	}
	target := filepath.Join(root, name+".json")
	if err := os.WriteFile(target, document, 0o600); err != nil {
		t.Fatalf("write name record: %v", err)
	}
	if err := os.Chmod(target, 0o600); err != nil {
		t.Fatalf("chmod name record: %v", err)
	}
}
