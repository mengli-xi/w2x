package kill

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/killstore"
)

// TestDeleteStorageRejectsSymlink 覆盖 storage 目标被换成符号链接时拒绝删除。
func TestDeleteStorageRejectsSymlink(t *testing.T) {
	h := newHarness(t)
	stopped, p := h.seedStopped("symlink-storage")
	// 把真实 storage 目录换成指向“别人的”目录的符号链接。
	elsewhere := filepath.Join(h.home, "someone-else")
	if err := os.MkdirAll(elsewhere, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.RemoveAll(p.StorageDir); err != nil {
		t.Fatalf("remove storage: %v", err)
	}
	if err := os.Symlink(elsewhere, p.StorageDir); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	verdict := deleteStorage(stopped.ID, stopped.Storage)
	if verdict.Kind != removalUnsafe {
		t.Fatalf("kind = %v (%s), want unsafe", verdict.Kind, verdict.Reason)
	}
	if _, err := os.Stat(elsewhere); err != nil {
		t.Fatalf("symlink target must be untouched: %v", err)
	}
	if _, err := os.Lstat(p.StorageDir); err != nil {
		t.Fatalf("symlink must be left in place: %v", err)
	}
}

// TestDeleteStorageRejectsEscape 覆盖 storage 路径派生不匹配时拒绝删除。
func TestDeleteStorageRejectsEscape(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("escape-storage")
	cases := []struct {
		name  string
		mutad func(value *session.ManagedStorage)
	}{
		{"basename-mismatch", func(value *session.ManagedStorage) {
			value.StorageDir = filepath.Join(value.CustomDirsRoot, "another-session")
		}},
		{"parent-mismatch", func(value *session.ManagedStorage) {
			value.StorageDir = filepath.Join(h.home, filepath.Base(value.StorageDir))
		}},
		{"logical-storage-identity", func(value *session.ManagedStorage) {
			value.LogicalStorage = "w2x-go1-00000000-0000-4000-8000-000000000000-0123456789abcdef0123456789abcdef"
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			value := stopped.Storage
			testCase.mutad(&value)
			verdict := deleteStorage(stopped.ID, value)
			if verdict.Kind != removalUnsafe {
				t.Fatalf("kind = %v (%s), want unsafe", verdict.Kind, verdict.Reason)
			}
		})
	}
}

// TestDeleteRuntimeRejectsOutsideRoot 覆盖 runtime artifact 路径越界。
func TestDeleteRuntimeRejectsOutsideRoot(t *testing.T) {
	h := newHarness(t)
	outside := filepath.Join(h.home, "outside.json")
	if err := os.WriteFile(outside, []byte("{}"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	status, reason := deleteRuntime(h.paths, []string{outside})
	if reason != "RUNTIME_PATH_OUTSIDE_ROOT" {
		t.Fatalf("reason = %q, want RUNTIME_PATH_OUTSIDE_ROOT", reason)
	}
	if status != "pending" {
		t.Fatalf("status = %q", status)
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatalf("outside file must be untouched: %v", err)
	}
}

// TestDeleteRuntimeRejectsSymlink 覆盖 runtime artifact 是符号链接。
func TestDeleteRuntimeRejectsSymlink(t *testing.T) {
	h := newHarness(t)
	runtimeRoot := h.paths.RuntimeRoot()
	if err := os.MkdirAll(filepath.Join(runtimeRoot, "configs"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	victim := filepath.Join(h.home, "victim.json")
	if err := os.WriteFile(victim, []byte("{}"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	link := filepath.Join(runtimeRoot, "configs", "cand-link.json")
	if err := os.Symlink(victim, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, reason := deleteRuntime(h.paths, []string{link}); reason == "" {
		t.Fatalf("symlinked runtime artifact must be rejected")
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("symlink target must be untouched: %v", err)
	}
}

// TestDeleteStateRejectsUnexpectedContent 覆盖 state 目录出现未知内容时 fail closed。
//
// `rules`/`values`/`records` 是 config 批次已知的配置目录（由该批次删除），`diagnostics` 是诊断目录
// （由本批次单独删除），因此这里用一个**未登记**的名字来代表“本包之外的写者”：它必须阻止删除整个
// state 目录。
func TestDeleteStateRejectsUnexpectedContent(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("state-content")
	statePath, err := h.repo.StatePath(stopped.ID)
	if err != nil {
		t.Fatalf("StatePath: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(filepath.Dir(statePath), "scratch"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	verdict := deleteStateDirectory(statePath)
	if verdict.Kind != removalUnsafe {
		t.Fatalf("kind = %v (%s), want unsafe", verdict.Kind, verdict.Reason)
	}
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("state file must be kept: %v", err)
	}
}

// TestDeleteStateRejectsSymlinkFile 覆盖 session.json 被换成符号链接。
func TestDeleteStateRejectsSymlinkFile(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("state-symlink")
	statePath, err := h.repo.StatePath(stopped.ID)
	if err != nil {
		t.Fatalf("StatePath: %v", err)
	}
	content, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	victim := filepath.Join(h.home, "victim-state.json")
	if err := os.WriteFile(victim, content, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Remove(statePath); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := os.Symlink(victim, statePath); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	verdict := deleteStateDirectory(statePath)
	if verdict.Kind != removalUnsafe {
		t.Fatalf("kind = %v (%s), want unsafe", verdict.Kind, verdict.Reason)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("symlink target must be untouched: %v", err)
	}
}

// TestDeleteOperationsRejectsSymlink 覆盖 operations 目录是符号链接。
func TestDeleteOperationsRejectsSymlink(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("ops-symlink")
	if err := os.MkdirAll(h.paths.OperationsRoot(), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	elsewhere := filepath.Join(h.home, "ops-elsewhere")
	if err := os.MkdirAll(elsewhere, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(h.paths.OperationsRoot(), stopped.ID)); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	verdict := deleteOperations(h.paths, stopped.ID)
	if verdict.Kind != removalUnsafe {
		t.Fatalf("kind = %v (%s), want unsafe", verdict.Kind, verdict.Reason)
	}
	if _, err := os.Stat(elsewhere); err != nil {
		t.Fatalf("symlink target must be untouched: %v", err)
	}
}

// TestKillPreservesOutOfScopeResources 覆盖删除范围之外的文件仍然存在。
//
// 这是本工作包最关键的负向断言：Whistle 全局 CA、另一个 storage、另一个 Session 的数据、锁目录与
// `~/.w2x` 下 `go-v1/` namespace 之外的数据都不属于本次 kill。
func TestKillPreservesOutOfScopeResources(t *testing.T) {
	h := newHarness(t)
	target, targetPlan := h.seedStopped("in-scope")
	other, otherPlan := h.seedStopped("other-session")

	// 模拟 Whistle 全局 CA 与用户自己的 plugin 安装。
	globalCA := filepath.Join(h.installation.WhistleDataRoot, "certs", "rootCA.crt")
	if err := os.MkdirAll(filepath.Dir(globalCA), 0o700); err != nil {
		t.Fatalf("mkdir CA: %v", err)
	}
	if err := os.WriteFile(globalCA, []byte("ca"), 0o600); err != nil {
		t.Fatalf("write CA: %v", err)
	}
	globalPlugin := filepath.Join(h.home, "whistle-data", "plugins", "user-plugin.js")
	if err := os.MkdirAll(filepath.Dir(globalPlugin), 0o700); err != nil {
		t.Fatalf("mkdir plugin: %v", err)
	}
	if err := os.WriteFile(globalPlugin, []byte("plugin"), 0o600); err != nil {
		t.Fatalf("write plugin: %v", err)
	}
	// 模拟状态 namespace 之外的既有数据。
	outsideFile := filepath.Join(h.home, ".w2x", "sessions", target.ID, "session.json")
	if err := os.MkdirAll(filepath.Dir(outsideFile), 0o700); err != nil {
		t.Fatalf("mkdir outside namespace: %v", err)
	}
	if err := os.WriteFile(outsideFile, []byte("{}"), 0o600); err != nil {
		t.Fatalf("write outside namespace: %v", err)
	}
	// 另一个 Session 的 storage 目录也必须保留。
	if _, err := os.Stat(otherPlan.StorageDir); err != nil {
		t.Fatalf("other storage must exist before kill: %v", err)
	}

	if _, err := h.kill(target.ID, false); err != nil {
		t.Fatalf("kill: %v", err)
	}

	for name, path := range map[string]string{
		"global CA":         globalCA,
		"global plugin":     globalPlugin,
		"outside namespace": outsideFile,
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s must survive kill: %v", name, err)
		}
	}
	if _, err := os.Stat(targetPlan.StorageDir); !os.IsNotExist(err) {
		t.Fatalf("target storage must be deleted: %v", err)
	}
	if _, err := os.Stat(otherPlan.StorageDir); err != nil {
		t.Fatalf("other session storage must survive kill: %v", err)
	}
	if h.state(other.ID) == nil {
		t.Fatalf("other session state must survive kill")
	}
	otherRecord, err := h.repo.ReadNameRecord("other-session")
	if err != nil || otherRecord == nil {
		t.Fatalf("other session name mapping must survive: %+v (%v)", otherRecord, err)
	}
	if h.state(target.ID) != nil {
		t.Fatalf("target state must be deleted")
	}
}

// TestDeleteStateRemovesEmptyDirectory 覆盖崩溃在 unlink 与 rmdir 之间留下的空目录。
func TestDeleteStateRemovesEmptyDirectory(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("empty-state-dir")
	statePath, err := h.repo.StatePath(stopped.ID)
	if err != nil {
		t.Fatalf("StatePath: %v", err)
	}
	if err := os.Remove(statePath); err != nil {
		t.Fatalf("remove: %v", err)
	}
	verdict := deleteStateDirectory(statePath)
	if verdict.Kind != removalAbsent && verdict.Kind != removalDeleted {
		t.Fatalf("kind = %v (%s)", verdict.Kind, verdict.Reason)
	}
	if _, err := os.Stat(filepath.Dir(statePath)); !os.IsNotExist(err) {
		t.Fatalf("empty state directory must be removed: %v", err)
	}
}

// TestKillDeletesSessionConfig 覆盖检查点 2 新增的配置删除批次。
//
// rules/values/records 是 `internal/config/store` 的布局；kill 必须在 state 批次之前把它们删掉，
// 否则 `sessions/<uuid>` 会因非空而无法删除。回执把结果记在独立的 `config` 资源类别里（R22）。
func TestKillDeletesSessionConfig(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("with-config")
	statePath, err := h.repo.StatePath(stopped.ID)
	if err != nil {
		t.Fatalf("StatePath: %v", err)
	}
	sessionDirectory := filepath.Dir(statePath)
	for _, relative := range []string{
		filepath.Join("rules", "revisions", "0.json"),
		filepath.Join("values", "snapshots", "0.json"),
		filepath.Join("records", "login", "record.json"),
	} {
		path := filepath.Join(sessionDirectory, relative)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	result, err := h.kill(stopped.ID, false)
	if err != nil {
		t.Fatalf("kill: %v", err)
	}
	if result.Receipt.Resources.Config != killstore.StatusDeleted {
		t.Fatalf("config resource = %s", result.Receipt.Resources.Config)
	}
	if _, err := os.Stat(sessionDirectory); !os.IsNotExist(err) {
		t.Fatalf("session directory must be gone: %v", err)
	}
}

// TestKillRejectsUnknownStateContent 覆盖未知内容仍然 fail closed。
func TestKillRejectsUnknownStateContent(t *testing.T) {
	h := newHarness(t)
	stopped, _ := h.seedStopped("unknown-content")
	statePath, err := h.repo.StatePath(stopped.ID)
	if err != nil {
		t.Fatalf("StatePath: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(filepath.Dir(statePath), "scratch"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	_, killErr := h.kill(stopped.ID, false)
	if killErr == nil {
		t.Fatal("kill deleted a state directory with unknown content")
	}
	pe := protocol.FromError(killErr)
	if pe.Code != CodeKillIncomplete {
		t.Fatalf("code = %s", pe.Code)
	}
	if _, err := os.Stat(statePath); err != nil {
		t.Fatalf("state file must be kept: %v", err)
	}
}

// observersTestSession 是观察者删除用例使用的 Session UUID。
const observersTestSession = "70000000-0000-4000-8000-0000000000d1"

// TestDeleteObserversRemovesDirectory 覆盖观察者状态目录被整批删除。
func TestDeleteObserversRemovesDirectory(t *testing.T) {
	h := newHarness(t)
	directory, err := h.paths.ObserversDirectory(observersTestSession)
	if err != nil {
		t.Fatalf("ObserversDirectory: %v", err)
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	file := filepath.Join(directory, "70000000-0000-4000-8000-0000000000a1.json")
	if err := os.WriteFile(file, []byte(`{"schemaVersion":1}`), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	status, reason := deleteObservers(h.paths, observersTestSession)
	if reason != "" || status != killstore.StatusDeleted {
		t.Fatalf("status/reason = %s/%s", status, reason)
	}
	if _, err := os.Lstat(directory); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("observer directory must be removed, err = %v", err)
	}
	// 只删本 Session 的目录：observers 根留下，供其它 Session 使用。
	if _, err := os.Lstat(h.paths.ObserversRoot()); err != nil {
		t.Fatalf("observers root must stay: %v", err)
	}
}

// TestDeleteObserversAbsent 覆盖目录本来不存在。
func TestDeleteObserversAbsent(t *testing.T) {
	h := newHarness(t)
	status, reason := deleteObservers(h.paths, observersTestSession)
	if reason != "" || status != killstore.StatusAbsent {
		t.Fatalf("status/reason = %s/%s", status, reason)
	}
}

// TestDeleteObserversRejectsSymlinkDirectory 覆盖 Session 目录被换成符号链接时 fail closed。
func TestDeleteObserversRejectsSymlinkDirectory(t *testing.T) {
	h := newHarness(t)
	root := h.paths.ObserversRoot()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	elsewhere := filepath.Join(h.home, "someone-else-observers")
	if err := os.MkdirAll(elsewhere, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	victim := filepath.Join(elsewhere, "keep.json")
	if err := os.WriteFile(victim, []byte("{}"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	directory, err := h.paths.ObserversDirectory(observersTestSession)
	if err != nil {
		t.Fatalf("ObserversDirectory: %v", err)
	}
	if err := os.Symlink(elsewhere, directory); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	status, reason := deleteObservers(h.paths, observersTestSession)
	if status != killstore.StatusPending || reason != "RUNTIME_OBSERVERS_NOT_DIRECTORY" {
		t.Fatalf("status/reason = %s/%s", status, reason)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("symlink target must be untouched: %v", err)
	}
	if _, err := os.Lstat(directory); err != nil {
		t.Fatalf("symlink must be left in place: %v", err)
	}
}

// TestDeleteObserversRejectsSymlinkedFile 覆盖目录里出现符号链接时整批 fail closed。
func TestDeleteObserversRejectsSymlinkedFile(t *testing.T) {
	h := newHarness(t)
	directory, err := h.paths.ObserversDirectory(observersTestSession)
	if err != nil {
		t.Fatalf("ObserversDirectory: %v", err)
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	victim := filepath.Join(h.home, "victim-state.json")
	if err := os.WriteFile(victim, []byte("{}"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Symlink(victim, filepath.Join(directory, "70000000-0000-4000-8000-0000000000a2.json")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	status, reason := deleteObservers(h.paths, observersTestSession)
	if status != killstore.StatusPending || reason == "" {
		t.Fatalf("status/reason = %s/%s", status, reason)
	}
	if _, err := os.Stat(victim); err != nil {
		t.Fatalf("symlink target must be untouched: %v", err)
	}
}
