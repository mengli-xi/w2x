//go:build integration

package session

// 本文件验证 new 后立即 stop/kill；只断言停止前已采集的 PID，不承诺快照外 pfork 已退出。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"w2x/internal/process"
	"w2x/internal/session"
	"w2x/internal/session/create"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/proc"
)

// immediateRounds 是立即 stop/kill 的重复轮数：机器负载高时 pfork 出现时刻会漂移，
// 单轮无法覆盖“快照之后才 fork”的时序。
const immediateRounds = 10

// procTree 是停止前采集的主 PID 与以它为根的全部子孙 birth token。
type procTree struct {
	mainPID int
	tokens  map[int]string
}

// captureRootTree 记录停止前主 PID 与以它为根的子孙 birth token。
//
// 主 PID 来自 control API 的 server-info（进程契约 §2：它就是 Whistle 主进程）；子孙来自
// 平台进程表的 PPID 树与 `internal/process` 的 birth identity，不解析命令行文本。
func captureRootTree(t *testing.T, port int) procTree {
	t.Helper()
	client, err := control.New(port)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	server, failure := client.ServerInfo(ctx)
	if failure != nil {
		t.Fatalf("server-info before stop: %v", failure)
	}
	identity := process.New(process.Options{})
	topology := proc.NewTopology()
	rows, err := topology.Snapshot(ctx)
	if err != nil {
		t.Fatalf("topology snapshot: %v", err)
	}
	tokens := make(map[int]string, 4)
	mainObservation := process.ObserveWithRetry(ctx, identity, server.PID, process.RetryOptions{}).Observation
	if mainObservation.Status != process.StatusLive {
		t.Fatalf("main pid %d observation = %+v", server.PID, mainObservation)
	}
	tokens[server.PID] = mainObservation.ProcessStartID
	for _, pid := range proc.CollectDescendants(rows, server.PID) {
		observation := process.ObserveWithRetry(ctx, identity, pid, process.RetryOptions{}).Observation
		if observation.Status == process.StatusMissing {
			// 快照与 observe 之间自行退出的子孙没有可断言的 birth token；它已经不在了。
			continue
		}
		if observation.Status != process.StatusLive {
			t.Fatalf("descendant %d observation = %+v", pid, observation)
		}
		tokens[pid] = observation.ProcessStartID
	}
	t.Logf("captured pid tree before stop: main=%d pids=%d", server.PID, len(tokens))
	return procTree{mainPID: server.PID, tokens: tokens}
}

// assertRootTreeGone 用停止前采集的 birth token 复核主进程与子孙都已退出或 PID 已复用。
//
// 断言边界：停止之后才出现、且停止前从未进入过快照的 PID 没有可比较的 birth token，无法用
// 归属证据点名（契约禁止命令行模式匹配）。迟到的 pfork 留给心跳超时自行退出；storage
// 删除成功只证明本次删除成功，不证明没有外部写者或所有孤儿已退出。
func assertRootTreeGone(t *testing.T, tree procTree) {
	t.Helper()
	identity := process.New(process.Options{})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for pid, token := range tree.tokens {
		comparison := identity.Compare(token, process.ObserveWithRetry(ctx, identity, pid, process.RetryOptions{}).Observation)
		if comparison.Status != process.ComparisonMissing && comparison.Status != process.ComparisonReused {
			t.Errorf("pid %d is still the stopped Whistle process: %+v", pid, comparison)
		}
	}
}

// TestIntegrationImmediateSessionStopAndKill 在真实 Whistle 2.10.9 上重复“new 后立即停止”。
//
// 每轮先做一次立即 `session stop`（断言以主 PID 为根的进程树全部消失、storage 保留），
// 再做一次立即 `session kill`（断言已采集的进程消失且 storage 批次成功删除）。
// 两种路径都只检查已采集的进程收尾，不承诺快照外子孙已退出。
func TestIntegrationImmediateSessionStopAndKill(t *testing.T) {
	requireProcessTable(t)
	home := t.TempDir()
	whistlePath := filepath.Join(t.TempDir(), "whistle-data")
	if err := os.MkdirAll(whistlePath, 0o700); err != nil {
		t.Fatalf("mkdir whistle data: %v", err)
	}
	if node := os.Getenv("W2X_TEST_NODE"); node != "" {
		t.Setenv("PATH", filepath.Dir(node)+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	t.Setenv("HOME", home)
	t.Setenv("WHISTLE_PATH", whistlePath)
	installation := integrationInstallation(t, home, whistlePath)

	adapter := proc.New(proc.Options{})
	assembly := newIntegrationAssembly(t, installation, adapter, create.ProcAdapter{Adapter: adapter})
	deps := assembly.deps
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	for round := 0; round < immediateRounds; round++ {
		round := round
		t.Run(fmt.Sprintf("round-%02d-immediate-stop", round), func(t *testing.T) {
			name := fmt.Sprintf("it-stop-%02d-%x", round, time.Now().UnixNano()&0xffffff)
			// 立即 stop：session new 一返回就停，不轮询等待 pfork 出现（契约 §5）。
			created := newRunningSessionForRace(t, ctx, deps, assembly, adapter, name)
			port := created.port
			tree := captureRootTree(t, port)
			storageDir := runningStorageDir(t, assembly.repository, created.sessionID)

			code, stdout, stderr := runCLIWith(ctx, deps, "session", "stop", created.sessionID)
			if code != 0 {
				t.Fatalf("session stop exit=%d stderr=%s stdout=%s", code, stderr, stdout)
			}
			stopped := decodeSessionEnvelope(t, stdout)
			if stopped.Data.Session.Session.Lifecycle != "stopped" {
				t.Fatalf("lifecycle = %q", stopped.Data.Session.Session.Lifecycle)
			}
			// 端口不再应答 control API，并且停止前采集的主 PID/子孙 birth token 都不再相同。
			waitForPortClosed(t, port, 30*time.Second)
			assertRootTreeGone(t, tree)
			// stop 只删 runtime artifacts，保留 Whistle storage（session-stop-start.md §2.4）。
			if info, statErr := os.Stat(storageDir); statErr != nil || !info.IsDir() {
				t.Fatalf("storage must survive session stop: info=%v err=%v", info, statErr)
			}
		})

		t.Run(fmt.Sprintf("round-%02d-immediate-kill", round), func(t *testing.T) {
			name := fmt.Sprintf("it-kill-%02d-%x", round, time.Now().UnixNano()&0xffffff)
			created := newRunningSessionForRace(t, ctx, deps, assembly, adapter, name)
			port := created.port
			tree := captureRootTree(t, port)
			storageDir := runningStorageDir(t, assembly.repository, created.sessionID)

			code, stdout, stderr := runCLIWith(ctx, deps, "session", "kill", created.sessionID)
			if code != 0 {
				// 孤儿写 storage 时这里会是 STORAGE_DELETE_FAILED + SESSION_KILL_INCOMPLETE。
				t.Fatalf("session kill exit=%d stderr=%s stdout=%s", code, stderr, stdout)
			}
			var killed killEnvelope
			if err := json.Unmarshal([]byte(stdout), &killed); err != nil {
				t.Fatalf("decode kill envelope: %v (%s)", err, stdout)
			}
			if killed.Error != nil || !killed.Data.Changed {
				t.Fatalf("kill data = %+v error=%+v", killed.Data, killed.Error)
			}
			if killed.Data.Resources.Process != "deleted" || killed.Data.Resources.Storage != "deleted" {
				t.Fatalf("resources = %+v, want process/storage deleted", killed.Data.Resources)
			}
			// storage 批次真的删除了目录：孤儿仍在写 storage 时该断言（以及上面的 exit 0）会失败。
			if _, statErr := os.Stat(storageDir); !os.IsNotExist(statErr) {
				t.Fatalf("Whistle storage must be deleted by kill: %v", statErr)
			}
			waitForPortClosed(t, port, 30*time.Second)
			assertRootTreeGone(t, tree)
		})
	}
}

// runningStorageDir 从 durable state 读取本 Session 的 Whistle storage 目录。
//
// kill 的 storage 批次删除的就是这个目录；立即 kill 时它仍被孤儿进程写入会直接导致批次失败。
func runningStorageDir(t *testing.T, repository *session.Repository, sessionID string) string {
	t.Helper()
	state, err := repository.ReadState(sessionID)
	if err != nil {
		t.Fatalf("ReadState(%s): %v", sessionID, err)
	}
	running, ok := state.(*session.RunningState)
	if !ok {
		t.Fatalf("state = %T, want *session.RunningState", state)
	}
	return running.Storage.StorageDir
}

// raceSession 是一次即将被立即停止的 running Session。
type raceSession struct {
	sessionID string
	port      int
}

// newRunningSessionForRace 用真实 `session new` 建立前置状态，并注册失败时的安全清理。
//
// 不用夹具伪造 state：立即停止的缺陷只会在真实 spawn/handshake 之后出现。
func newRunningSessionForRace(
	t *testing.T,
	ctx context.Context,
	deps Deps,
	assembly integrationAssembly,
	adapter *proc.Adapter,
	name string,
) raceSession {
	t.Helper()
	code, stdout, stderr := runCLIWith(ctx, deps, "session", "new", name, "--no-global-plugins", "--no-default-profile")
	if code != 0 {
		t.Fatalf("session new exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	created := decodeSessionEnvelope(t, stdout)
	sessionID := created.Data.Session.Session.ID
	if sessionID == "" || created.Data.Session.Session.Lifecycle != "running" {
		t.Fatalf("created session = %+v", created.Data.Session)
	}
	// new 一成功就注册清理：后续断言失败时仍通过生产 kill/stop 路径收敛，不使用 pkill。
	registerSessionCleanup(t, deps, assembly, adapter, sessionID)
	port := created.Data.Session.Durable.CurrentRun.Port
	if port < 1 {
		t.Fatalf("current run port = %d", port)
	}
	return raceSession{sessionID: sessionID, port: port}
}
