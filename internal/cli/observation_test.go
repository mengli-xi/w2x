package cli

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"w2x/internal/protocol"
)

// observationSpec 注册一个观察 stream 假命令。
//
// prepare 直接充当 Handler.Prepare：用它给准备阶段的成功/失败/取消路径写用例。真实观察 stream
// （`traffic wait`）的组合行为由 `internal/commands/traffic` 的用例覆盖；这里用同构假命令只验证框架
// 契约，不依赖一次真实的 Whistle 观察。
func observationSpec(prepare func(ctx context.Context, args []string) (*PreparedObservation, error), maxItemBytes int) Spec {
	return Spec{
		Groups: []Group{{Path: []string{"demo"}, Short: "Demo group"}},
		Modules: []Module{{
			Path:         []string{"demo", "watch"},
			Short:        "Watch",
			Descriptor:   protocol.Descriptor{ID: "demo.watch", DataVersion: 1},
			MaxItemBytes: maxItemBytes,
			Bind: func(*cobra.Command) Handler {
				return Handler{Prepare: prepare}
			},
		}},
	}
}

// readyPhase 构造一个“先发 ready，再执行 body”的等待阶段。
func readyPhase(body func(ctx context.Context, out ObservationSink) (StreamEnd, error)) ObservationPhase {
	return func(ctx context.Context, out ObservationSink) (StreamEnd, error) {
		if err := out.Ready(map[string]string{"itemType": "ready"}, "ready"); err != nil {
			return StreamEnd{}, err
		}
		return body(ctx, out)
	}
}

// okPrepare 是准备阶段直接成功的 prepare。
func okPrepare(phase ObservationPhase) func(context.Context, []string) (*PreparedObservation, error) {
	return func(context.Context, []string) (*PreparedObservation, error) {
		return &PreparedObservation{Run: phase}, nil
	}
}

// frames 把 NDJSON stdout 拆成解码后的事件，并校验每一行都是独立 JSON。
func frames(t *testing.T, stdout string) []map[string]any {
	t.Helper()
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	out := make([]map[string]any, len(lines))
	for i, line := range lines {
		out[i] = decode(t, line)
	}
	return out
}

// frameTypes 返回事件的 type 序列，便于断言帧顺序。
func frameTypes(fs []map[string]any) string {
	types := make([]string, len(fs))
	for i, f := range fs {
		types[i], _ = f["type"].(string)
	}
	return strings.Join(types, ",")
}

// endErrorCode 返回 failed end 携带的错误码。
func endErrorCode(t *testing.T, end map[string]any) string {
	t.Helper()
	errObject, ok := end["error"].(map[string]any)
	if !ok {
		t.Fatalf("end has no error object: %v", end)
	}
	code, _ := errObject["code"].(string)
	return code
}

// endMeta 返回最后一帧的 meta 并断言它是 end。
func endMeta(t *testing.T, fs []map[string]any) (map[string]any, map[string]any) {
	t.Helper()
	if len(fs) == 0 {
		t.Fatal("no frames")
	}
	last := fs[len(fs)-1]
	if last["type"] != "end" {
		t.Fatalf("last frame type = %v", last["type"])
	}
	meta, ok := last["meta"].(map[string]any)
	if !ok {
		t.Fatalf("end meta = %v", last["meta"])
	}
	return last, meta
}

// TestObservationPrepareFailureIsPreStartError 校验准备阶段失败按 start 前错误处理。
//
// 这是本轮扩展的核心约束：准入/建立起点这类失败不能先写 start 再报错，否则 Agent 会看到一次
// 已经开始却没有 ready 的观察。
func TestObservationPrepareFailureIsPreStartError(t *testing.T) {
	cases := []struct {
		name   string
		err    error
		want   string
		code   int
		hinted bool
	}{
		{
			name: "operational",
			err: protocol.NewError(protocol.CategoryOperational, "DEMO_ADMISSION", "not admitted", nil).
				WithHints(protocol.Hint{Code: "DEMO_NEXT", Kind: protocol.HintNextStep, Message: "retry"}),
			want: "DEMO_ADMISSION", code: protocol.ExitFailure, hinted: true,
		},
		{
			name: "usage",
			err:  protocol.NewError(protocol.CategoryUsage, "DEMO_BAD_FILTER", "bad filter", nil),
			want: "DEMO_BAD_FILTER", code: protocol.ExitUsage,
		},
		{
			name: "cancelled",
			err:  context.Canceled,
			want: protocol.CodeCancelled, code: protocol.ExitFailure,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			spec := observationSpec(func(context.Context, []string) (*PreparedObservation, error) {
				return nil, c.err
			}, 0)
			r := run(t, context.Background(), nil, spec, "demo", "watch")
			if r.code != c.code {
				t.Fatalf("code = %d, want %d (%+v)", r.code, c.code, r)
			}
			if r.stdout != "" {
				t.Fatalf("prepare failure must not write stdout: %q", r.stdout)
			}
			if got := errCode(t, r.stderr); got != c.want {
				t.Fatalf("stderr code = %s, want %s", got, c.want)
			}
			if c.hinted && !strings.Contains(r.stderr, "DEMO_NEXT") {
				t.Fatalf("prepare error hints must reach stderr: %q", r.stderr)
			}
		})
	}
}

// TestObservationPrepareCancelledContext 校验准备阶段收到的是可取消的 ctx。
func TestObservationPrepareCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	seen := false
	spec := observationSpec(func(gotCtx context.Context, _ []string) (*PreparedObservation, error) {
		seen = true
		if !errors.Is(gotCtx.Err(), context.Canceled) {
			return nil, errors.New("prepare did not see the cancelled context")
		}
		return nil, gotCtx.Err()
	}, 0)
	r := run(t, ctx, nil, spec, "demo", "watch")
	if !seen {
		t.Fatal("prepare must run with the command context")
	}
	if r.code != protocol.ExitFailure || r.stdout != "" || errCode(t, r.stderr) != protocol.CodeCancelled {
		t.Fatalf("start 前取消: %+v", r)
	}
}

// TestObservationSuccessFramesAndMeta 校验准备成功后的帧顺序与成功 end meta。
func TestObservationSuccessFramesAndMeta(t *testing.T) {
	spec := observationSpec(okPrepare(readyPhase(func(_ context.Context, out ObservationSink) (StreamEnd, error) {
		for _, name := range []string{"a", "b"} {
			if err := out.Emit(map[string]string{"itemType": "traffic", "name": name}, "traffic: "+name); err != nil {
				return StreamEnd{}, err
			}
		}
		return StreamEnd{}, nil
	})), 0)
	r := run(t, context.Background(), nil, spec, "demo", "watch")
	fs := frames(t, r.stdout)
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("success: %+v", r)
	}
	if got := frameTypes(fs); got != "start,item,item,item,end" {
		t.Fatalf("frames = %s", got)
	}
	if fs[0]["command"].(map[string]any)["id"] != "demo.watch" {
		t.Fatalf("start command = %v", fs[0]["command"])
	}
	// index 连续且包含 ready，count 因此是 ready + 数据 item。
	for i := 1; i <= 3; i++ {
		if fs[i]["index"] != float64(i-1) {
			t.Fatalf("item index %d = %v", i, fs[i]["index"])
		}
	}
	end, meta := endMeta(t, fs)
	if end["ok"] != true {
		t.Fatalf("end = %v", end)
	}
	if meta["count"] != float64(3) || meta["partial"] != false || meta["itemStreamComplete"] != true {
		t.Fatalf("meta = %v", meta)
	}
}

// TestObservationFailedEndIsUnique 校验 start 之后的失败只输出唯一 failed end。
func TestObservationFailedEndIsUnique(t *testing.T) {
	dataItem := func(out ObservationSink) error {
		return out.Emit(map[string]string{"itemType": "traffic"}, "traffic")
	}
	cases := []struct {
		name      string
		phase     ObservationPhase
		wantCode  string
		wantExit  int
		wantCount float64
		partial   bool
		frames    string
	}{
		{
			name: "failed-without-data-item",
			phase: readyPhase(func(context.Context, ObservationSink) (StreamEnd, error) {
				return StreamEnd{}, protocol.NewError(protocol.CategoryOperational, "DEMO_FAILED", "failed", nil)
			}),
			wantCode: "DEMO_FAILED", wantExit: protocol.ExitFailure, wantCount: 1, partial: false,
			frames: "start,item,end",
		},
		{
			name: "failed-with-data-item",
			phase: readyPhase(func(_ context.Context, out ObservationSink) (StreamEnd, error) {
				if err := dataItem(out); err != nil {
					return StreamEnd{}, err
				}
				return StreamEnd{}, protocol.NewError(protocol.CategoryOperational, "DEMO_FAILED", "failed", nil)
			}),
			wantCode: "DEMO_FAILED", wantExit: protocol.ExitFailure, wantCount: 2, partial: true,
			frames: "start,item,item,end",
		},
		{
			name: "cancelled-after-start",
			phase: readyPhase(func(_ context.Context, out ObservationSink) (StreamEnd, error) {
				if err := dataItem(out); err != nil {
					return StreamEnd{}, err
				}
				return StreamEnd{}, context.Canceled
			}),
			wantCode: protocol.CodeCancelled, wantExit: protocol.ExitFailure, wantCount: 2, partial: true,
			frames: "start,item,item,end",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			spec := observationSpec(okPrepare(c.phase), 0)
			r := run(t, context.Background(), nil, spec, "demo", "watch")
			if r.code != c.wantExit {
				t.Fatalf("code = %d, want %d", r.code, c.wantExit)
			}
			if r.stderr != "" {
				t.Fatalf("post-start failure must not repeat the terminal error on stderr: %q", r.stderr)
			}
			fs := frames(t, r.stdout)
			if got := frameTypes(fs); got != c.frames {
				t.Fatalf("frames = %s, want %s", got, c.frames)
			}
			end, meta := endMeta(t, fs)
			if got := endErrorCode(t, end); got != c.wantCode {
				t.Fatalf("failed end code = %s, want %s", got, c.wantCode)
			}
			if end["ok"] != false {
				t.Fatalf("end must be failed: %v", end)
			}
			if meta["count"] != c.wantCount || meta["partial"] != c.partial || meta["itemStreamComplete"] != false {
				t.Fatalf("meta = %v", meta)
			}
		})
	}
}

// TestObservationItemLimit 校验观察 stream 的单 item 上限。
//
// 观察 stream 的帧之前没有经过任何上限检查，一条超大 item 会直接写进管道。超限按 usage 处理，
// 已写出的帧保留，failed end 记 failurePhase=validation，被拒 item 不计数。
func TestObservationItemLimit(t *testing.T) {
	big := map[string]string{"itemType": "traffic", "payload": strings.Repeat("x", 64)}
	spec := observationSpec(okPrepare(readyPhase(func(_ context.Context, out ObservationSink) (StreamEnd, error) {
		if err := out.Emit(big, "big"); err != nil {
			return StreamEnd{}, err
		}
		return StreamEnd{}, nil
	})), 32)
	r := run(t, context.Background(), nil, spec, "demo", "watch")
	if r.code != protocol.ExitUsage || r.stderr != "" {
		t.Fatalf("item limit: %+v", r)
	}
	fs := frames(t, r.stdout)
	if got := frameTypes(fs); got != "start,item,end" {
		t.Fatalf("frames = %s", got)
	}
	end, meta := endMeta(t, fs)
	if endErrorCode(t, end) != protocol.CodeItemLimitExceeded {
		t.Fatalf("failed end = %v", end)
	}
	if meta["failurePhase"] != "validation" || meta["count"] != float64(1) || meta["partial"] != false {
		t.Fatalf("meta = %v", meta)
	}

	// ready 自己也是 item，同样受上限约束；此时一帧数据都没写出去。
	readyTooBig := observationSpec(okPrepare(readyPhase(func(context.Context, ObservationSink) (StreamEnd, error) {
		return StreamEnd{}, nil
	})), 8)
	r = run(t, context.Background(), nil, readyTooBig, "demo", "watch")
	fs = frames(t, r.stdout)
	if r.code != protocol.ExitUsage || frameTypes(fs) != "start,end" {
		t.Fatalf("ready limit: %+v", r)
	}
	if _, meta := endMeta(t, fs); meta["count"] != float64(0) {
		t.Fatalf("meta = %v", meta)
	}
}

// TestObservationTextReadyAndAnnotations 校验 text 格式的 ready 行与成功 end 的 warnings/hints。
//
// text 下没有 start 帧，协议层也不输出 end，因此 ready 行和尾部注解是命令唯一的可见输出；
// 丢掉注解就等于丢掉整个 end 帧的信息。
func TestObservationTextReadyAndAnnotations(t *testing.T) {
	spec := observationSpec(okPrepare(readyPhase(func(_ context.Context, out ObservationSink) (StreamEnd, error) {
		if err := out.Emit(map[string]string{"itemType": "traffic"}, "traffic: POST /login"); err != nil {
			return StreamEnd{}, err
		}
		return StreamEnd{
			Warnings: []protocol.Warning{{Code: "DEMO_WARNING", Message: "slow upstream"}},
			Hints:    []protocol.Hint{{Code: "DEMO_NEXT", Kind: protocol.HintNextStep, Message: "check detail"}},
		}, nil
	})), 0)
	r := run(t, context.Background(), nil, spec, "demo", "watch", "--format", "text")
	want := "ready\ntraffic: POST /login\n" +
		"Warning [DEMO_WARNING]: slow upstream\n" +
		"Hint [DEMO_NEXT]: check detail\n"
	if r.code != 0 || r.stdout != want || r.stderr != "" {
		t.Fatalf("text: %q (stderr %q)", r.stdout, r.stderr)
	}
}

// TestObservationReadyVisibleBeforePhaseReturns 校验 ready 在等待阶段返回前就到达消费者。
//
// 用 io.Pipe 当 stdout：只有框架真的逐帧直写（没有进程内缓冲），测试才能在这个阶段还阻塞时
// 读到 start 和 ready。这也是 Agent 依赖“看到 ready 再触发业务动作”的前提。
func TestObservationReadyVisibleBeforePhaseReturns(t *testing.T) {
	release := make(chan struct{})
	phase := func(ctx context.Context, out ObservationSink) (StreamEnd, error) {
		if err := out.Ready(map[string]string{"itemType": "ready"}, "ready"); err != nil {
			return StreamEnd{}, err
		}
		<-release
		if err := out.Emit(map[string]string{"itemType": "traffic"}, "traffic"); err != nil {
			return StreamEnd{}, err
		}
		return StreamEnd{}, nil
	}
	spec := observationSpec(okPrepare(phase), 0)
	pr, pw := io.Pipe()
	defer pr.Close()
	done := make(chan int, 1)
	go func() {
		done <- Run(context.Background(), Env{
			Stdin: strings.NewReader(""), Stdout: pw, Stderr: io.Discard,
			LookupEnv: func(string) (string, bool) { return "", false },
		}, []string{"demo", "watch"}, spec)
	}()

	reader := bufio.NewReader(pr)
	first := readFrameLine(t, reader)
	second := readFrameLine(t, reader)
	if first["type"] != "start" || second["type"] != "item" {
		t.Fatalf("first frames = %v / %v", first["type"], second["type"])
	}
	if second["data"].(map[string]any)["itemType"] != "ready" {
		t.Fatalf("second frame is not ready: %v", second["data"])
	}
	// 观察阶段还阻塞在 release 上：两帧必须在它返回之前就已经到达消费者。
	select {
	case code := <-done:
		t.Fatalf("command finished before the observation phase returned (code %d)", code)
	default:
	}

	close(release)
	for {
		if f := readFrameLine(t, reader); f["type"] == "end" {
			break
		}
	}
	if code := <-done; code != 0 {
		t.Fatalf("code = %d", code)
	}
}

// readFrameLine 从管道里读一行 NDJSON 帧。
func readFrameLine(t *testing.T, reader *bufio.Reader) map[string]any {
	t.Helper()
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	return decode(t, line)
}

// TestObservationDuplicateReadyIsInternal 校验重复 ready 是命令层 bug 而不是两条握手。
func TestObservationDuplicateReadyIsInternal(t *testing.T) {
	spec := observationSpec(okPrepare(func(_ context.Context, out ObservationSink) (StreamEnd, error) {
		for i := 0; i < 2; i++ {
			if err := out.Ready(map[string]string{"itemType": "ready"}, "ready"); err != nil {
				return StreamEnd{}, err
			}
		}
		return StreamEnd{}, nil
	}), 0)
	r := run(t, context.Background(), nil, spec, "demo", "watch")
	fs := frames(t, r.stdout)
	if r.code != protocol.ExitFailure || frameTypes(fs) != "start,item,end" {
		t.Fatalf("duplicate ready: %+v", r)
	}
	if _, meta := endMeta(t, fs); meta["itemStreamComplete"] != false {
		t.Fatalf("meta = %v", meta)
	}
	end, _ := endMeta(t, fs)
	if endErrorCode(t, end) != protocol.CodeInternal {
		t.Fatalf("failed end error = %v", end)
	}
}

// TestObservationRegistrationValidation 校验 Handler 三选一与 Collection 策略的交叉校验。
func TestObservationRegistrationValidation(t *testing.T) {
	unary := func(context.Context, []string) (UnaryResult, error) { return UnaryResult{}, nil }
	cases := map[string]Spec{
		"unary-and-prepare": {Modules: []Module{{
			Path: []string{"demo", "watch"}, Descriptor: echoDesc,
			Bind: func(*cobra.Command) Handler {
				return Handler{Unary: unary, Prepare: okPrepare(readyPhase(nil))}
			},
		}}},
		"stream-without-collection": {Modules: []Module{{
			Path: []string{"demo", "watch"}, Descriptor: echoDesc,
			Bind: func(*cobra.Command) Handler {
				return Handler{Stream: func(context.Context, []string, ItemSink) (StreamEnd, error) {
					return StreamEnd{}, nil
				}}
			},
		}}},
		"collection-with-prepare": {Modules: []Module{{
			Path: []string{"demo", "watch"}, Descriptor: echoDesc, Collection: defaultPolicy(),
			Bind: func(*cobra.Command) Handler {
				return Handler{Prepare: okPrepare(readyPhase(nil))}
			},
		}}},
	}
	for name, spec := range cases {
		t.Run(name, func(t *testing.T) {
			r := run(t, context.Background(), nil, spec, "demo", "watch")
			if r.code != protocol.ExitFailure || errCode(t, r.stderr) != protocol.CodeInternal {
				t.Fatalf("%s: %+v", name, r)
			}
		})
	}

	// Prepare 成功但没有返回等待阶段同样是 internal，而不是静默成功。
	empty := observationSpec(func(context.Context, []string) (*PreparedObservation, error) { return nil, nil }, 0)
	r := run(t, context.Background(), nil, empty, "demo", "watch")
	if r.code != protocol.ExitFailure || r.stdout != "" || errCode(t, r.stderr) != protocol.CodeInternal {
		t.Fatalf("nil phase: %+v", r)
	}
}

// TestPreparedObservationCloseCoversSkippedRun 验证 Run 未执行、失败或 panic 时仍恰好释放一次。
func TestPreparedObservationCloseCoversSkippedRun(t *testing.T) {
	for _, name := range []string{"start failure", "missing run", "prepare error", "success", "phase panic"} {
		t.Run(name, func(t *testing.T) {
			closed, ran := 0, false
			prepared := &PreparedObservation{
				Run: func(context.Context, ObservationSink) (StreamEnd, error) {
					ran = true
					if closed != 0 {
						t.Fatal("resources closed before Run")
					}
					if name == "phase panic" {
						panic("phase failed")
					}
					return StreamEnd{}, nil
				},
				Close: func() { closed++ },
			}
			var prepareErr error
			if name == "missing run" {
				prepared.Run = nil
			}
			if name == "prepare error" {
				prepareErr = errors.New("prepare failed")
			}
			spec := observationSpec(func(context.Context, []string) (*PreparedObservation, error) {
				return prepared, prepareErr
			}, 0)
			var code int
			if name == "start failure" {
				var stderr strings.Builder
				code = Run(context.Background(), Env{
					Stdout: brokenWriter{}, Stderr: &stderr, Stdin: strings.NewReader(""),
					LookupEnv: func(string) (string, bool) { return "", false },
				}, []string{"demo", "watch"}, spec)
				if stderr.Len() != 0 {
					t.Fatalf("start failure changed stderr: %q", stderr.String())
				}
			} else {
				code = run(t, context.Background(), nil, spec, "demo", "watch").code
			}
			wantCode := protocol.ExitFailure
			if name == "success" {
				wantCode = protocol.ExitOK
			}
			wantRun := name == "success" || name == "phase panic"
			if code != wantCode || ran != wantRun || closed != 1 {
				t.Fatalf("code=%d ran=%v closed=%d; want %d/%v/1", code, ran, closed, wantCode, wantRun)
			}
		})
	}
}

// TestObservationPreparePanicIsPreStartError 校验准备阶段的 panic 不会漏出进程内文本。
func TestObservationPreparePanicIsPreStartError(t *testing.T) {
	spec := observationSpec(func(context.Context, []string) (*PreparedObservation, error) {
		panic("secret /path/leak")
	}, 0)
	r := run(t, context.Background(), nil, spec, "demo", "watch")
	if r.code != protocol.ExitFailure || r.stdout != "" {
		t.Fatalf("panic in prepare: %+v", r)
	}
	if errCode(t, r.stderr) != protocol.CodeInternal || strings.Contains(r.stderr, "leak") {
		t.Fatalf("stderr = %q", r.stderr)
	}
}
