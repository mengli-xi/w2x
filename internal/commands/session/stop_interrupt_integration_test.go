//go:build integration

package session

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"w2x/internal/session/create"
	"w2x/internal/session/lifecycle"
	"w2x/internal/whistle/proc"
)

// stopCheckpointRunner 在真实 proc.Stop 发完子孙信号、调用 w2 stop 前通知父测试。
// 只替换命令边界，不替换所有权证明、进程表或 signal；生产代码没有测试旁路。
type stopCheckpointRunner struct{}

func (stopCheckpointRunner) Run(ctx context.Context, _ proc.Command) (proc.ProcessResult, error) {
	checkpoint := os.NewFile(3, "stop-checkpoint")
	if _, err := checkpoint.Write([]byte{1}); err != nil {
		return proc.ProcessResult{}, err
	}
	_ = checkpoint.Close()
	<-ctx.Done()
	return proc.ProcessResult{}, ctx.Err()
}

// TestIntegrationStopKilledHelper 是独立 CLI 调用进程；父测试在 stop 中途对它发 SIGKILL。
func TestIntegrationStopKilledHelper(t *testing.T) {
	id := os.Getenv("W2X_STOP_INTERRUPT_ID")
	if id == "" {
		return
	}
	deps := DefaultDeps()
	deps.ResolveLifecycle = func(ctx context.Context) (lifecycle.Deps, error) {
		resolved, err := defaultResolveLifecycle(ctx)
		if err == nil {
			resolved.Process = lifecycle.ProcAdapter{Adapter: proc.New(proc.Options{Runner: stopCheckpointRunner{}})}
		}
		return resolved, err
	}
	code, stdout, stderr := runCLIWith(context.Background(), deps, "session", "stop", id)
	t.Fatalf("helper returned before SIGKILL: code=%d stdout=%s stderr=%s", code, stdout, stderr)
}

// TestIntegrationStopCLISIGKILLDoesNotFreezeWhistle 覆盖 stop 中途被杀后 stop/kill 都能重取 HTTP 证明并收尾。
func TestIntegrationStopCLISIGKILLDoesNotFreezeWhistle(t *testing.T) {
	requireProcessTable(t)
	for _, retry := range []string{"stop", "kill"} {
		t.Run(retry, func(t *testing.T) {
			home, whistlePath, workspace := t.TempDir(), t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("WHISTLE_PATH", whistlePath)
			if node := os.Getenv("W2X_TEST_NODE"); node != "" {
				t.Setenv("PATH", filepath.Dir(node)+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			t.Chdir(workspace)
			installation := integrationInstallation(t, home, whistlePath)
			adapter := proc.New(proc.Options{})
			assembly := newIntegrationAssembly(t, installation, adapter, create.ProcAdapter{Adapter: adapter})
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			created := newRunningSessionForRace(t, ctx, assembly.deps, assembly, adapter,
				fmt.Sprintf("interrupt-%s", retry))
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			log, err := os.Create(filepath.Join(t.TempDir(), "stop.log"))
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			helper := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestIntegrationStopKilledHelper$", "-test.v")
			helper.Env = append(os.Environ(), "W2X_STOP_INTERRUPT_ID="+created.sessionID)
			helper.ExtraFiles = []*os.File{writer}
			helper.Stdout, helper.Stderr = log, log
			if err := helper.Start(); err != nil {
				_ = writer.Close()
				t.Fatal(err)
			}
			_ = writer.Close()
			helperWaited := false
			defer func() {
				if !helperWaited {
					_ = helper.Process.Kill()
					_ = helper.Wait()
				}
			}()
			ready := make(chan error, 1)
			go func() { _, err := io.ReadFull(reader, make([]byte, 1)); ready <- err }()
			select {
			case err := <-ready:
				if err != nil {
					t.Fatalf("stop checkpoint: %v (log %s)", err, log.Name())
				}
			case <-ctx.Done():
				t.Fatalf("stop checkpoint: %v (log %s)", ctx.Err(), log.Name())
			}
			// 仅杀刚启动的 helper；旧实现此时主进程仍被冻结，后续 HTTP proof 会失败。
			if err := helper.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			_ = helper.Wait()
			helperWaited = true
			code, stdout, stderr := runCLIWith(ctx, assembly.deps, "session", retry, created.sessionID)
			if code != 0 {
				t.Fatalf("retry %s: exit=%d stdout=%s stderr=%s", retry, code, stdout, stderr)
			}
			waitForPortClosed(t, created.port, 15*time.Second)
		})
	}
}
