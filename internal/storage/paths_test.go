package storage

import (
	"path/filepath"
	"strings"
	"testing"
)

func mustPaths(t *testing.T, home string) Paths {
	t.Helper()
	paths, err := NewPaths(home)
	if err != nil {
		t.Fatalf("NewPaths: %v", err)
	}
	return paths
}

func TestNewPathsRejectsInvalidHome(t *testing.T) {
	for _, home := range []string{"", "relative/home", "/"} {
		if _, err := NewPaths(home); err == nil {
			t.Fatalf("NewPaths(%q) accepted invalid home", home)
		}
	}
}

func TestPathsLayout(t *testing.T) {
	home := t.TempDir()
	paths := mustPaths(t, home)
	if want := filepath.Join(home, ".w2x", "go-v1"); paths.Root() != want {
		t.Fatalf("root = %q, want %q", paths.Root(), want)
	}
	if want := filepath.Join(paths.Root(), "sessions"); paths.SessionsRoot() != want {
		t.Fatalf("sessions root = %q", paths.SessionsRoot())
	}
	for name, got := range map[string]string{
		"names":      paths.NamesRoot(),
		"workspaces": paths.WorkspacesRoot(),
		"locks":      paths.LocksRoot(),
		"operations": paths.OperationsRoot(),
		"receipts":   paths.ReceiptsRoot(),
		"runtime":    paths.RuntimeRoot(),
	} {
		if filepath.Dir(got) != paths.Root() {
			t.Fatalf("%s root = %q is not a direct child of %q", name, got, paths.Root())
		}
	}
}

const (
	// v4SessionID 是满足 UUID v4 grammar 的测试 session ID。
	v4SessionID = "550e8400-e29b-41d4-a716-446655440000"
	// testSessionName 是满足 session name grammar 的测试名字。
	testSessionName = "ios-login"
)

func TestLockDirectoryLayout(t *testing.T) {
	paths := mustPaths(t, t.TempDir())
	tests := []struct {
		resource LockResource
		want     string
	}{
		{SessionLockResource(v4SessionID), "session-" + v4SessionID + ".lock"},
		{SessionNameLockResource(testSessionName), "session-name-" + testSessionName + ".lock"},
		{AttachmentsLockResource(), "attachments.lock"},
		{KillAuditLockResource(), "kill-audit.lock"},
		{FeedbackBudgetLockResource(), "feedback-budget.lock"},
	}
	for _, test := range tests {
		dir, err := paths.LockDirectory(test.resource)
		if err != nil {
			t.Fatalf("LockDirectory(%v): %v", test.resource, err)
		}
		if filepath.Dir(dir) != paths.LocksRoot() || filepath.Base(dir) != test.want {
			t.Fatalf("lock dir = %q", dir)
		}
		parsed, ok := ParseLockDirectoryName(filepath.Base(dir))
		if !ok || !parsed.Equal(test.resource) {
			t.Fatalf("ParseLockDirectoryName(%q) = %+v, %v", filepath.Base(dir), parsed, ok)
		}
		ownerFile, err := paths.LockOwnerFile(test.resource)
		if err != nil || filepath.Dir(ownerFile) != dir || filepath.Base(ownerFile) != "owner.json" {
			t.Fatalf("owner file = %q, %v", ownerFile, err)
		}
	}
}

// TestLockGateFileLayout 固定跨进程排队闸门的路径与命名。
//
// 闸门文件名是 canonical resource 的 SHA-256：同一 resource 的进程必须永远指向同一个 inode（否则
// flock 失去互斥意义），不同 resource 必须互不排队；文件是 locks/.gates 的直接子文件，不能落进
// `.artifacts/`（那里只接受 `<uuid>.(pending|quarantine)`）。
func TestLockGateFileLayout(t *testing.T) {
	paths := mustPaths(t, t.TempDir())
	seen := map[string]bool{}
	for _, resource := range []LockResource{
		SessionLockResource(v4SessionID),
		SessionLockResource("550e8400-e29b-41d4-a716-446655440001"),
		SessionNameLockResource(testSessionName),
		AttachmentsLockResource(),
		KillAuditLockResource(),
		FeedbackBudgetLockResource(),
	} {
		first, err := paths.LockGateFile(resource)
		if err != nil {
			t.Fatalf("LockGateFile(%v): %v", resource, err)
		}
		second, err := paths.LockGateFile(resource)
		if err != nil || second != first {
			t.Fatalf("LockGateFile is not stable for %v: %q vs %q (%v)", resource, first, second, err)
		}
		if filepath.Dir(first) != paths.LockGatesRoot() {
			t.Fatalf("gate %q is not inside %q", first, paths.LockGatesRoot())
		}
		if filepath.Dir(paths.LockGatesRoot()) != paths.LocksRoot() {
			t.Fatalf("gates root %q is not a direct child of the locks root", paths.LockGatesRoot())
		}
		base := filepath.Base(first)
		if len(base) != 64+len(".gate") || !strings.HasSuffix(base, ".gate") {
			t.Fatalf("gate basename = %q, want <64 hex>.gate", base)
		}
		if seen[first] {
			t.Fatalf("two resources share the gate file %q", first)
		}
		seen[first] = true
	}
}

// TestPersonalPaths 固定 personal 产物的本地数据布局。
//
// 这些路径是 personal 专属数据（feedback、正则统计）的唯一落点：distribution 产物只解析路径，
// 不创建也不读取；布局变了要同时改 docs/flavor.md 和后续实现。
func TestPersonalPaths(t *testing.T) {
	paths := mustPaths(t, t.TempDir())
	if want := filepath.Join(paths.Root(), "personal"); paths.PersonalRoot() != want {
		t.Fatalf("personal root = %q, want %q", paths.PersonalRoot(), want)
	}
	for name, got := range map[string]string{
		"feedback": filepath.Join(paths.Root(), "personal", "feedback"),
		"regex":    filepath.Join(paths.Root(), "personal", "regex"),
		"whistle":  filepath.Join(paths.Root(), "personal", "whistle"),
	} {
		if filepath.Dir(got) != paths.PersonalRoot() {
			t.Fatalf("%s dir = %q is not a direct child of %q", name, got, paths.PersonalRoot())
		}
	}
	if paths.PersonalFeedbackDir() != filepath.Join(paths.PersonalRoot(), "feedback") {
		t.Fatalf("feedback dir = %q", paths.PersonalFeedbackDir())
	}
	if paths.PersonalRegexDir() != filepath.Join(paths.PersonalRoot(), "regex") {
		t.Fatalf("regex dir = %q", paths.PersonalRegexDir())
	}
	if paths.PersonalWhistleDir() != filepath.Join(paths.PersonalRoot(), "whistle") {
		t.Fatalf("whistle dir = %q", paths.PersonalWhistleDir())
	}
	// PersonalRoot 位于 go-v1 之内，因此 `session kill` 的 runtime 批次与根目录搬迁不会漏掉它。
	if filepath.Dir(paths.PersonalRoot()) != paths.Root() {
		t.Fatalf("personal root = %q is not a direct child of %q", paths.PersonalRoot(), paths.Root())
	}
}

func TestLockDirectoryRejectsInvalidResource(t *testing.T) {
	paths := mustPaths(t, t.TempDir())
	invalid := []LockResource{
		{Kind: LockResourceSession, SessionID: "not-a-uuid"},
		{Kind: LockResourceSessionName, Name: "Invalid_Name"},
		{Kind: LockResourceAttachments, SessionID: v4SessionID},
		{Kind: LockResourceKind("unknown")},
		{},
	}
	for _, resource := range invalid {
		if _, err := paths.LockDirectory(resource); err == nil {
			t.Fatalf("LockDirectory(%+v) accepted invalid resource", resource)
		}
	}
}

func TestParseLockDirectoryNameRejectsInvalidNames(t *testing.T) {
	for _, name := range []string{
		"", "attachments", "attachments.lock.bak", "session-.lock", "session-name-.lock",
		"session-name-UPPER.lock", "../attachments.lock", "kill-audit.LOCK", "session-not-a-uuid.lock",
		"feedback-budget.LOCK", "feedback-budget", "feedback-budget.lock.bak",
	} {
		if _, ok := ParseLockDirectoryName(name); ok {
			t.Fatalf("ParseLockDirectoryName(%q) accepted invalid name", name)
		}
	}
}

func TestLockArtifactPath(t *testing.T) {
	paths := mustPaths(t, t.TempDir())
	resource := SessionLockResource(v4SessionID)
	token := "00000000-0000-4000-8000-000000000001"
	path, err := paths.LockArtifactPath(resource, token+".pending")
	if err != nil {
		t.Fatalf("LockArtifactPath: %v", err)
	}
	dir, err := paths.LockArtifactDirectory(resource)
	if err != nil {
		t.Fatalf("LockArtifactDirectory: %v", err)
	}
	if filepath.Dir(path) != dir || filepath.Base(path) != token+".pending" {
		t.Fatalf("artifact path = %q", path)
	}
	// artifact 目录名是 canonical resource JSON 的 SHA-256，不同 resource 不能共用一个目录。
	other, err := paths.LockArtifactDirectory(SessionLockResource("550e8400-e29b-41d4-a716-446655440001"))
	if err != nil {
		t.Fatalf("LockArtifactDirectory: %v", err)
	}
	if other == dir {
		t.Fatal("different resources shared one artifact directory")
	}
	for _, name := range []string{
		"owner.json",
		token + ".tmp",
		"../x.pending",
		token + ".pending.bak",
		// 36 个连字符曾被宽松正则放行：artifact 名必须与文档一致，token 段是 UUID v4。
		strings.Repeat("-", 36) + ".pending",
	} {
		if _, err := paths.LockArtifactPath(resource, name); err == nil {
			t.Fatalf("LockArtifactPath(%q) accepted invalid name", name)
		}
	}
}
