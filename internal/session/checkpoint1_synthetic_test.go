package session_test

import (
	"net/url"
	"os"
	"strings"
	"testing"

	"w2x/internal/session"
	"w2x/internal/session/provision"
	"w2x/internal/storage"
	"w2x/internal/whistle/plan"
)

// TestCheckpoint1SyntheticRuntimePaths 用生产计划派生验证合成夹具的完整路径链，
// 防止只改明文路径却留下旧 encodedMain、metadata、storage 或子进程环境；不访问进程和真实文件系统根。
func TestCheckpoint1SyntheticRuntimePaths(t *testing.T) {
	paths, err := storage.NewPaths("/fixture/home")
	if err != nil {
		t.Fatal(err)
	}
	deps := provision.Deps{Paths: paths, Environment: func() []string { return []string{} }}
	for _, name := range []string{"session-running-from-checkpoint-1.json", "session-stopped-from-checkpoint-1.json"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile("testdata/" + name)
			if err != nil {
				t.Fatal(err)
			}
			// 历史 wire 文件不改；实际计划断言使用与当前 Paths 一致的合成路径，连同 encodedMain 一起构造。
			text := strings.ReplaceAll(string(data), "/fixture/home/.w2x/go-v1", paths.Root())
			text = strings.ReplaceAll(text, url.QueryEscape("/fixture/home/.w2x/go-v1"), url.QueryEscape(paths.Root()))
			state, err := session.DecodeState([]byte(text))
			if err != nil {
				t.Fatal(err)
			}
			switch state := state.(type) {
			case *session.RunningState:
				if _, err := deps.PlanFromRun(state.ID, state.LaunchIntent, state.CurrentRun); err != nil {
					t.Fatalf("synthetic running plan: %v", err)
				}
			case *session.StoppedState:
				built, err := plan.Build(plan.Options{
					Paths: paths, Installation: provision.InstallFromSession(state.Resources.Installation),
					SessionID: state.ID, StorageSuffix: "02020202020202020202020202020202",
					CandidateID: state.Resources.CandidateID, Port: state.LastRun.Port,
					RequestCacheSize: state.LaunchIntent.RequestCache.Size,
					IdentityNonce:    "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8",
					Plugins:          provision.PluginInput(state.LaunchIntent.Plugins), SourceEnv: []string{},
				})
				if err != nil {
					t.Fatal(err)
				}
				if built.Storage != state.Storage.LogicalStorage || built.StorageDir != state.Storage.StorageDir ||
					built.ExpectedMain != state.Resources.ExpectedMain || built.MetadataFile != state.Resources.MetadataFile ||
					built.ErrorFile != state.Resources.ErrorFile {
					t.Fatal("synthetic stopped paths must match the production plan")
				}
				nameData, err := os.ReadFile("testdata/name-from-checkpoint-1.json")
				if err != nil {
					t.Fatal(err)
				}
				index, err := session.DecodeNameRecord(state.Name, nameData)
				if err != nil {
					t.Fatal(err)
				}
				if index.SessionID != state.ID || index.CreationOperationID != state.CreationOperationID {
					t.Fatal("synthetic name index must reference the same stopped state")
				}
			default:
				t.Fatalf("unexpected fixture state %T", state)
			}
		})
	}
}
