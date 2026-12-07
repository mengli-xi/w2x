package kill

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/session"
	"w2x/internal/session/killstore"
)

// TestKillRecovers733a070Wire 使用改前二进制写出的 state/receipt 对，不在测试里拼装旧进度。
func TestKillRecovers733a070Wire(t *testing.T) {
	fixtures, err := filepath.Glob("testdata/sync-733a070/*")
	if err != nil || len(fixtures) != 18 {
		t.Fatalf("fixtures = %d: %v", len(fixtures), err)
	}
	for _, dir := range fixtures {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			h := newHarness(t)
			running, p := h.seedRunning("legacy")
			read := func(name string) []byte {
				data, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				// 原始 state/receipt 夹具不改；测试在新根构造相同 wire 进度，保留摘要和恢复断言。
				text := strings.ReplaceAll(string(data), "@HOME@/.w2x/go-v1", h.paths.Root())
				text = strings.ReplaceAll(text, "@ENCODED_HOME@", url.QueryEscape(h.home))
				return []byte(strings.ReplaceAll(text, "@HOME@", h.home))
			}
			statePath, _ := h.repo.StatePath(running.ID)
			data := read("state.json")
			if len(data) == 0 {
				if err := os.RemoveAll(filepath.Dir(statePath)); err != nil {
					t.Fatal(err)
				}
			} else {
				state, err := session.DecodeState(data)
				if err != nil {
					t.Fatal(err)
				}
				if killing, ok := state.(*session.KillingState); ok {
					// 还原旧快照时的磁盘事实：已 checkpoint 的删除不能在 fixture 中凭空复活。
					if killing.Operation.Resources.Storage != session.KillResourcePending {
						if err := os.RemoveAll(p.StorageDir); err != nil {
							t.Fatal(err)
						}
					}
					if killing.Operation.Resources.Runtime != session.KillResourcePending {
						for _, path := range []string{p.ConfigPath, p.MetadataFile, p.ErrorFile} {
							if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
								t.Fatal(err)
							}
						}
					}
				}
				if err := os.WriteFile(statePath, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			receiptPath, _ := h.store.FilePath()
			if err := os.MkdirAll(filepath.Dir(receiptPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(receiptPath, read("receipt.json"), 0o600); err != nil {
				t.Fatal(err)
			}
			receipt := h.receipt(running.ID)
			if receipt.NameMappingFinalized {
				if err := os.Remove(filepath.Join(h.paths.NamesRoot(), "legacy.json")); err != nil {
					t.Fatal(err)
				}
			}
			h.identity.setLive(claimantPID, 1000)
			h.useCase = h.newUseCase()
			result, err := h.kill(running.ID, false)
			if err != nil {
				t.Fatalf("recover: %v", err)
			}
			if result.Receipt.Phase != killstore.PhaseCompleted || !result.Receipt.NameMappingFinalized {
				t.Fatalf("receipt: %+v", result.Receipt)
			}
			if h.state(running.ID) != nil {
				t.Fatal("state survived")
			}
		})
	}
}
