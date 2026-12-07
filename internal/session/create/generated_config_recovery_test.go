package create

import (
	"os"
	"testing"

	"w2x/internal/session"
)

// TestRunRecoversLostGeneratedConfig 验证 spawn-started 后 config 缺失/半写不授权重放同一 candidate。
func TestRunRecoversLostGeneratedConfig(t *testing.T) {
	for _, body := range []string{"absent", "partial"} {
		t.Run(body, func(t *testing.T) {
			h := newHarness(t, 18080)
			digest := seededDigest(t, "config-loss")
			id, _ := seedCreatingRecord(t, h, "config-loss", digest)
			old := seedCandidate(t, h, id, "config-loss", digest, session.CandidateStageSpawnStarted, true)
			h.identity.missing[seedMetadataPID] = true
			if body == "absent" {
				if err := os.Remove(old.ConfigPath); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(old.ConfigPath, []byte(`{"identity`), 0o600); err != nil {
				t.Fatal(err)
			}
			result, err := h.run(Input{Name: "config-loss", GlobalPlugins: true})
			if err != nil {
				t.Fatal(err)
			}
			if !result.Recovered {
				t.Fatal("not recovered")
			}
			if len(h.process.spawns) != 1 {
				t.Fatalf("spawns=%d", len(h.process.spawns))
			}
			if h.process.spawns[0].CandidateID == old.CandidateID {
				t.Fatal("replayed fenced candidate")
			}
			if _, err := os.Lstat(old.ConfigPath); !os.IsNotExist(err) {
				t.Fatalf("old config survived: %v", err)
			}
		})
	}
}
