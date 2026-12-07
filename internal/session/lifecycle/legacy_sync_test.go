package lifecycle

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/session"
)

// TestStopRecovers733a070Wire 恢复改前每个真实 checkpoint，含新写序不再单独发布的三份中间态。
func TestStopRecovers733a070Wire(t *testing.T) {
	fixtures, err := filepath.Glob("testdata/sync-733a070/*.json")
	if err != nil || len(fixtures) != 7 {
		t.Fatalf("fixtures = %d: %v", len(fixtures), err)
	}
	for _, path := range fixtures {
		t.Run(filepath.Base(path), func(t *testing.T) {
			h := newHarness(t)
			running, _ := h.seedRunning("legacy")
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			// 保留历史文件的 wire 形状；恢复测试在当前根构造同一组 checkpoint，不要求产品兼容旧路径。
			text := strings.ReplaceAll(string(data), "@HOME@/.w2x/go-v1", h.paths.Root())
			text = strings.ReplaceAll(text, "@ENCODED_HOME@", url.QueryEscape(h.home))
			data = []byte(strings.ReplaceAll(text, "@HOME@", h.home))
			state, err := session.DecodeState(data)
			if err != nil {
				t.Fatal(err)
			}
			stopping := state.(*session.StoppingState)
			if hasStopCheckpoint(stopping, session.StopProcessGone) {
				h.identity.remove(seedPID)
				h.control.setIdentity("", false)
			}
			statePath, _ := h.repo.StatePath(running.ID)
			if err := os.WriteFile(statePath, data, 0o600); err != nil {
				t.Fatal(err)
			}
			u, err := New(h.deps)
			if err != nil {
				t.Fatal(err)
			}
			h.useCase = u
			if _, err := h.stop(&running.ID); err != nil {
				t.Fatal(err)
			}
			if got := h.onlyState(); got.Lifecycle() != session.StatusStopped {
				t.Fatalf("state: %+v", got)
			}
			if hasStopCheckpoint(stopping, session.StopProcessGone) && len(h.process.stopCalls) != 0 {
				t.Fatal("replayed stop after process-gone")
			}
		})
	}
}
