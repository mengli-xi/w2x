package kill

import (
	"os"
	"path/filepath"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/session/killstore"
	"w2x/internal/storage"
)

// 本文件覆盖 `diagnostics/` 在 Session 生命周期里的删除规则（ADR 0020 R36）。
//
// 诊断日志是 Session 目录的已知内容：它随 Session 一起删除，但仍按 owned 目录规则校验类型，不能
// 变成对任意内容的递归删除授权。

// seedDiagnostics 在 Session 目录下写入诊断文件并返回诊断目录。
func seedDiagnostics(t *testing.T, paths storage.Paths, sessionID string) string {
	t.Helper()
	directory, err := paths.SessionDiagnosticsDirectory(sessionID)
	if err != nil {
		t.Fatalf("SessionDiagnosticsDirectory: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(directory); err != nil {
		t.Fatalf("ensure diagnostics dir: %v", err)
	}
	for name, content := range map[string]string{
		"events.ndjson":   `{"schemaVersion":1}` + "\n",
		"events.1.ndjson": `{"schemaVersion":1}` + "\n",
	} {
		if err := storage.CreatePrivateFileExclusive(filepath.Join(directory, name), []byte(content)); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return directory
}

// TestDeleteStateRemovesDiagnostics 覆盖 state 批次把 diagnostics 当作已知内容删掉。
func TestDeleteStateRemovesDiagnostics(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("with-diagnostics")
	statePath, err := h.repo.StatePath(stopped.ID)
	if err != nil {
		t.Fatalf("StatePath: %v", err)
	}
	diagnostics := seedDiagnostics(t, h.paths, stopped.ID)

	verdict := deleteStateDirectory(statePath)
	if verdict.Kind != removalDeleted {
		t.Fatalf("kind = %v (%s), want deleted", verdict.Kind, verdict.Reason)
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("state file must be deleted: %v", err)
	}
	if _, err := os.Stat(diagnostics); !os.IsNotExist(err) {
		t.Fatalf("diagnostics directory must be deleted: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(statePath)); !os.IsNotExist(err) {
		t.Fatalf("session directory must be deleted: %v", err)
	}
}

// TestDeleteStateRemovesDiagnosticsLeftAfterCrash 覆盖只有 diagnostics 残留时的重试。
//
// 崩溃可能停在“session.json 已删除、diagnostics 还在”：此时 state 目录通过校验（诊断是已知内容），
// 必须删掉 diagnostics、收尾空目录并返回成功，而不是永久卡在 fail closed。
func TestDeleteStateRemovesDiagnosticsLeftAfterCrash(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("diagnostics-only")
	statePath, err := h.repo.StatePath(stopped.ID)
	if err != nil {
		t.Fatalf("StatePath: %v", err)
	}
	diagnostics := seedDiagnostics(t, h.paths, stopped.ID)
	if err := os.Remove(statePath); err != nil {
		t.Fatalf("remove state: %v", err)
	}

	verdict := deleteStateDirectory(statePath)
	if verdict.Kind != removalDeleted {
		t.Fatalf("kind = %v (%s), want deleted", verdict.Kind, verdict.Reason)
	}
	if _, err := os.Stat(diagnostics); !os.IsNotExist(err) {
		t.Fatalf("diagnostics directory must be deleted: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(statePath)); !os.IsNotExist(err) {
		t.Fatalf("empty session directory must be removed: %v", err)
	}
}

// TestDeleteStateRejectsSymlinkedDiagnostics 覆盖 diagnostics 本身是符号链接时 fail closed。
func TestDeleteStateRejectsSymlinkedDiagnostics(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("diagnostics-symlink")
	statePath, err := h.repo.StatePath(stopped.ID)
	if err != nil {
		t.Fatalf("StatePath: %v", err)
	}
	elsewhere := filepath.Join(h.home, "elsewhere-diagnostics")
	if err := os.MkdirAll(elsewhere, 0o700); err != nil {
		t.Fatalf("mkdir elsewhere: %v", err)
	}
	victim := filepath.Join(elsewhere, "events.ndjson")
	if err := os.WriteFile(victim, []byte("keep\n"), 0o600); err != nil {
		t.Fatalf("write victim: %v", err)
	}
	diagnostics := filepath.Join(filepath.Dir(statePath), storage.SessionDiagnosticsDirectoryName())
	if err := os.Symlink(elsewhere, diagnostics); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	verdict := deleteStateDirectory(statePath)
	if verdict.Kind != removalUnsafe {
		t.Fatalf("kind = %v (%s), want unsafe", verdict.Kind, verdict.Reason)
	}
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("state file must be kept: %v", err)
	}
	data, err := os.ReadFile(victim)
	if err != nil {
		t.Fatalf("read victim: %v", err)
	}
	if string(data) != "keep\n" {
		t.Fatalf("symlink target must be untouched, got %q", data)
	}
}

// TestDeleteStateRejectsSymlinkInsideDiagnostics 覆盖诊断目录里的符号链接让整个批次 fail closed。
func TestDeleteStateRejectsSymlinkInsideDiagnostics(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("diagnostics-inner-symlink")
	statePath, err := h.repo.StatePath(stopped.ID)
	if err != nil {
		t.Fatalf("StatePath: %v", err)
	}
	diagnostics := seedDiagnostics(t, h.paths, stopped.ID)
	victim := filepath.Join(h.home, "victim.ndjson")
	if err := os.WriteFile(victim, []byte("keep\n"), 0o600); err != nil {
		t.Fatalf("write victim: %v", err)
	}
	if err := os.Symlink(victim, filepath.Join(diagnostics, "events.2.ndjson")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	verdict := deleteStateDirectory(statePath)
	if verdict.Kind != removalUnsafe {
		t.Fatalf("kind = %v (%s), want unsafe", verdict.Kind, verdict.Reason)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("symlink target must be untouched: %v", err)
	}
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("state file must be kept: %v", err)
	}
}

// TestKillDeletesDiagnosticsWithSession 覆盖完整 kill 把诊断日志随 Session 一起删除。
func TestKillDeletesDiagnosticsWithSession(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("kill-diagnostics")
	diagnostics := seedDiagnostics(t, h.paths, stopped.ID)

	result, err := h.kill(stopped.ID, false)
	if err != nil {
		t.Fatalf("kill: %v", err)
	}
	if result.Receipt.Resources.State != killstore.StatusDeleted {
		t.Fatalf("state resource = %s", result.Receipt.Resources.State)
	}
	if _, err := os.Stat(diagnostics); !os.IsNotExist(err) {
		t.Fatalf("diagnostics directory must be gone: %v", err)
	}
}

// TestKillStaysIncompleteWhenDiagnosticsCannotBeRemoved 覆盖诊断目录无法安全删除时 kill 不谎报成功。
func TestKillStaysIncompleteWhenDiagnosticsCannotBeRemoved(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("kill-diagnostics-unsafe")
	diagnostics := seedDiagnostics(t, h.paths, stopped.ID)
	// unreachable 目标：RemoveOwnedDirectory 遇到符号链接条目必须 fail closed。
	if err := os.Symlink(filepath.Join(h.home, "missing"), filepath.Join(diagnostics, "link.ndjson")); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	_, killErr := h.kill(stopped.ID, false)
	if killErr == nil {
		t.Fatal("kill must not report success when diagnostics cannot be removed safely")
	}
	pe := protocol.FromError(killErr)
	if pe.Code != CodeKillIncomplete {
		t.Fatalf("code = %s, want %s", pe.Code, CodeKillIncomplete)
	}
	statePath, err := h.repo.StatePath(stopped.ID)
	if err != nil {
		t.Fatalf("StatePath: %v", err)
	}
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("state must be kept for the retry: %v", err)
	}
}
