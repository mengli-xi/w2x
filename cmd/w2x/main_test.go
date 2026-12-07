package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"w2x/internal/cli"
	"w2x/internal/protocol"
)

// cancelChildEnv 把测试二进制变成一条 w2x 进程：子进程用它调用真实的 run 入口。
const cancelChildEnv = "W2X_TEST_CANCEL_CHILD"

// TestCancelSignalsCoverInterruptAndTerminate 校验入口接管的信号集合。
//
// 后台进程会忽略 SIGINT，所以 SIGTERM 必须和 SIGINT 一样能被取消；少一个就会让脚本取消变成
// kill -9 之后才停，failed end 和清理都拿不到。
func TestCancelSignalsCoverInterruptAndTerminate(t *testing.T) {
	notified := map[os.Signal]bool{}
	for _, sig := range cancelSignals() {
		notified[sig] = true
	}
	for _, want := range []os.Signal{os.Interrupt, syscall.SIGTERM} {
		if !notified[want] {
			t.Fatalf("cancelSignals misses %v: %v", want, cancelSignals())
		}
	}
	if notified[syscall.SIGHUP] == signal.Ignored(syscall.SIGHUP) {
		t.Fatal("SIGHUP registration did not preserve inherited ignored state")
	}
}

// TestSpecRegistersAllCommands 用真实生产装配校验每个 leaf 都能通过注册期校验。
//
// 检查点 4 给 internal/cli 增加了 Handler 三选一与 Collection 交叉校验：只要有一个生产命令声明成
// 观察 stream 却没给 Prepare（或反过来），整个命令树都会退化成 CLI_INTERNAL_ERROR。这条用例不碰
// 进程、网络和 HOME，走的是 spec() + cli.Run 的真实装配路径。
func TestSpecRegistersAllCommands(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Env{
		Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr,
		LookupEnv: func(string) (string, bool) { return "", false },
	}, []string{"--help"}, spec())
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("help over the real spec: code=%d stderr=%q", code, stderr.String())
	}
	help := stdout.String()
	// 只断言两种 flavor 共有且 help 里可见的命令组与根命令；personal 的 feedback 通过
	// withFlavorModules 追加，不写进这里。
	for _, command := range []string{"session", "rules", "values", "record", "traffic", "setup"} {
		if !strings.Contains(help, command) {
			t.Fatalf("help is missing %q", command)
		}
	}
}

// TestCancelChild 是子进程入口，不是独立用例：父进程用 -test.run 选中它并注入 cancelChildEnv。
func TestCancelChild(t *testing.T) {
	if os.Getenv(cancelChildEnv) != "1" {
		t.Skip("child process for TestSignalCancelsObservationStream")
	}
	// 走真实的 run 入口（信号接管 + cli.Run），这样信号取消路径和线上完全一致。
	os.Exit(run([]string{"demo", "watch"}, cancelChildSpec()))
}

// cancelChildSpec 注册一条会阻塞到 ctx 取消的观察 stream。
//
// 它只需要 ready 和等待两步：测试要验证的是信号 → ctx → failed end 这条链路，不是观察逻辑。
func cancelChildSpec() cli.Spec {
	return cli.Spec{Modules: []cli.Module{{
		Path:       []string{"demo", "watch"},
		Short:      "Watch",
		Descriptor: protocol.Descriptor{ID: "demo.watch", DataVersion: 1},
		Bind: func(*cobra.Command) cli.Handler {
			return cli.Handler{Prepare: func(context.Context, []string) (*cli.PreparedObservation, error) {
				return &cli.PreparedObservation{Run: func(ctx context.Context, out cli.ObservationSink) (cli.StreamEnd, error) {
					if err := out.Ready(map[string]string{"itemType": "ready"}, "ready"); err != nil {
						return cli.StreamEnd{}, err
					}
					if os.Getenv("W2X_TEST_HUP_IGNORED") == "1" {
						// 父进程先发 HUP，再通过 stdin 请求回执；不用 sleep 猜测子进程仍在运行。
						if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
							return cli.StreamEnd{}, err
						}
						if err := ctx.Err(); err != nil {
							return cli.StreamEnd{}, err
						}
						if err := out.Emit(map[string]any{"itemType": "probe", "hupIgnored": signal.Ignored(syscall.SIGHUP)}, "probe"); err != nil {
							return cli.StreamEnd{}, err
						}
					}
					<-ctx.Done()
					return cli.StreamEnd{}, ctx.Err()
				}, Close: func() {
					if path := os.Getenv("W2X_TEST_CANCEL_CLEANUP"); path != "" {
						if err := os.WriteFile(path, []byte("closed"), 0600); err != nil {
							panic(err)
						}
					}
				}}, nil
			}}
		},
	}}}
}

// TestSignalCancelsObservationStream 校验 SIGINT、SIGTERM 和未忽略的 SIGHUP 都让观察 stream 以
// CLI_COMMAND_CANCELLED、exit 1 结束，并且 start 之后只有唯一 failed end、stderr 不再重复终态。
//
// 信号只发给这个子进程：在测试进程里给自己发信号会影响同进程内的其他用例。
func TestSignalCancelsObservationStream(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
		sig := sig
		t.Run(sig.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCancelChild$")
			cleanup := filepath.Join(t.TempDir(), "closed")
			cmd.Env = append(os.Environ(), cancelChildEnv+"=1", "W2X_TEST_CANCEL_CLEANUP="+cleanup)
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatalf("stdout pipe: %v", err)
			}
			var stderr strings.Builder
			cmd.Stderr = &stderr
			cmd.Stdin = strings.NewReader("")
			if err := cmd.Start(); err != nil {
				t.Fatalf("start child: %v", err)
			}
			// 断言失败提前返回时也要收掉子进程，避免留下一个阻塞在观察阶段的测试二进制。
			waited := false
			t.Cleanup(func() {
				if !waited {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			})

			reader := bufio.NewReader(stdout)
			frames := readUntilReady(t, reader)
			// ready 已经到达：子进程已进入观察阶段、信号处理也已装好，此时发信号才不会有竞态。
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatalf("signal child: %v", err)
			}
			rest, _ := io.ReadAll(reader)
			waitErr := cmd.Wait()
			waited = true
			if data, err := os.ReadFile(cleanup); err != nil || string(data) != "closed" {
				t.Fatalf("command cleanup did not run: %s %v", data, err)
			}

			if ctx.Err() != nil {
				t.Fatalf("child did not exit after %v within the test timeout", sig)
			}
			var exitErr *exec.ExitError
			if !errors.As(waitErr, &exitErr) || exitErr.ExitCode() != protocol.ExitFailure {
				t.Fatalf("child exit = %v (want exit %d); stderr=%q", waitErr, protocol.ExitFailure, stderr.String())
			}
			if stderr.String() != "" {
				t.Fatalf("start 后的取消不能往 stderr 重复终态: %q", stderr.String())
			}
			end := readEndFrame(t, string(rest))
			if end["ok"] != false {
				t.Fatalf("end = %v", end)
			}
			errObject, _ := end["error"].(map[string]any)
			if code, _ := errObject["code"].(string); code != protocol.CodeCancelled {
				t.Fatalf("end error code = %v, want %s", code, protocol.CodeCancelled)
			}
			meta, _ := end["meta"].(map[string]any)
			if meta["count"] != float64(1) || meta["partial"] != false || meta["itemStreamComplete"] != false {
				t.Fatalf("end meta = %v", meta)
			}
			if len(frames) != 2 || frames[0]["type"] != "start" || frames[1]["type"] != "item" {
				t.Fatalf("frames before the signal = %v", frames)
			}
		})
	}
}

// TestInheritedIgnoredHangupSurvives 验证 shell/nohup 式继承的忽略状态不被 Notify 撤销。
// HUP 后用管道握手证明命令仍执行，再用 TERM 取消并确认正常收尾，不用 sleep 或父进程自发信号。
func TestInheritedIgnoredHangupSurvives(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `trap '' HUP; exec "$@"`, "w2x-signal-test", os.Args[0], "-test.run=^TestCancelChild$")
	cleanup := filepath.Join(t.TempDir(), "closed")
	cmd.Env = append(os.Environ(), cancelChildEnv+"=1", "W2X_TEST_HUP_IGNORED=1", "W2X_TEST_CANCEL_CLEANUP="+cleanup)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
	reader := bufio.NewReader(stdout)
	readUntilReady(t, reader)
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(stdin, "probe\n"); err != nil {
		t.Fatal(err)
	}
	stdin.Close()
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("HUP killed ignored child: %v", err)
	}
	frame := decodeFrame(t, line)
	data, _ := frame["data"].(map[string]any)
	if data["itemType"] != "probe" || data["hupIgnored"] != true {
		t.Fatalf("HUP did not remain ignored: %s", line)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	rest, _ := io.ReadAll(reader)
	waitErr := cmd.Wait()
	waited = true
	var exitErr *exec.ExitError
	if ctx.Err() != nil || !errors.As(waitErr, &exitErr) || exitErr.ExitCode() != protocol.ExitFailure {
		t.Fatalf("exit=%v context=%v stderr=%s", waitErr, ctx.Err(), &stderr)
	}
	end := readEndFrame(t, string(rest))
	failure, _ := end["error"].(map[string]any)
	if end["ok"] != false || failure["code"] != protocol.CodeCancelled || stderr.Len() != 0 {
		t.Fatalf("end=%v stderr=%s", end, &stderr)
	}
	if data, err := os.ReadFile(cleanup); err != nil || string(data) != "closed" {
		t.Fatalf("cleanup=%s %v", data, err)
	}
}

// readUntilReady 读到 ready 帧为止，返回读到的帧。
func readUntilReady(t *testing.T, reader *bufio.Reader) []map[string]any {
	t.Helper()
	var frames []map[string]any
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read before ready: %v (frames %v)", err, frames)
		}
		frame := decodeFrame(t, line)
		frames = append(frames, frame)
		if frame["type"] == "item" && strings.Contains(line, `"ready"`) {
			return frames
		}
		if len(frames) > 4 {
			t.Fatalf("no ready frame: %v", frames)
		}
	}
}

// readEndFrame 从取消后的剩余输出里取出唯一的 end 帧。
func readEndFrame(t *testing.T, rest string) map[string]any {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(rest), "\n")
	if len(lines) != 1 || lines[0] == "" {
		t.Fatalf("取消后应只有一帧 failed end， got %q", rest)
	}
	frame := decodeFrame(t, lines[0])
	if frame["type"] != "end" {
		t.Fatalf("last frame = %v", frame)
	}
	return frame
}

// decodeFrame 解析一行 NDJSON 帧。
func decodeFrame(t *testing.T, line string) map[string]any {
	t.Helper()
	var frame map[string]any
	if err := json.Unmarshal([]byte(line), &frame); err != nil {
		t.Fatalf("not JSON: %q: %v", line, err)
	}
	return frame
}
