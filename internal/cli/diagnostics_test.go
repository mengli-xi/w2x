package cli

import (
	"context"
	"testing"

	"github.com/spf13/cobra"

	"w2x/internal/protocol"
)

// 本文件覆盖命令结束钩子在框架里的接线：什么时候调用、拿到什么终态，以及钩子出问题时不能改变
// 命令结果。诊断内容本身由 internal/diagnostics 的测试覆盖。

// recordingDiagnostics 记录每次 Begin 的请求与最终终态。
type recordingDiagnostics struct {
	// requests 是 Begin 收到的请求。
	requests []DiagnosticRequest
	// outcomes 是结束回调收到的终态。
	outcomes []DiagnosticOutcome
	// ticket 为 false 时 Begin 返回 nil，模拟“本命令不写诊断”。
	ticket bool
	// panicAt 在指定阶段 panic，用来验证框架的兜底。
	panicAt string
}

// Begin 见 CommandDiagnostics。
func (r *recordingDiagnostics) Begin(req DiagnosticRequest) func(DiagnosticOutcome) {
	if r.panicAt == "begin" {
		panic("begin panic")
	}
	r.requests = append(r.requests, req)
	if !r.ticket {
		return nil
	}
	return func(outcome DiagnosticOutcome) {
		if r.panicAt == "finish" {
			panic("finish panic")
		}
		r.outcomes = append(r.outcomes, outcome)
	}
}

// diagnosticsSpec 在 demoSpec 的基础上接入诊断钩子。
func diagnosticsSpec(t *testing.T, hook CommandDiagnostics) Spec {
	t.Helper()
	spec := demoSpec(twoItems)
	spec.Diagnostics = hook
	return spec
}

// TestDiagnosticsHookSeesCommandOutcomes 覆盖成功/失败、unary/stream 两类命令的终态投影。
func TestDiagnosticsHookSeesCommandOutcomes(t *testing.T) {
	hook := &recordingDiagnostics{ticket: true}
	spec := diagnosticsSpec(t, hook)

	if r := run(t, context.Background(), nil, spec, "demo", "echo", "ok"); r.code != 0 {
		t.Fatalf("success command exited %d", r.code)
	}
	if r := run(t, context.Background(), nil, spec, "demo", "echo", "fail"); r.code != 1 {
		t.Fatalf("failing command exited %d", r.code)
	}
	if r := run(t, context.Background(), nil, spec, "demo", "watch"); r.code != 0 {
		t.Fatalf("stream command exited %d", r.code)
	}
	if len(hook.outcomes) != 3 {
		t.Fatalf("outcomes = %+v, want 3", hook.outcomes)
	}
	if !hook.outcomes[0].Success {
		t.Fatalf("first outcome = %+v, want success", hook.outcomes[0])
	}
	failed := hook.outcomes[1]
	if failed.Success || failed.Category != protocol.CategoryOperational || failed.Code != "DEMO_FAILED" {
		t.Fatalf("failure outcome = %+v", failed)
	}
	if !hook.outcomes[2].Success {
		t.Fatalf("stream outcome = %+v, want success", hook.outcomes[2])
	}
	if len(hook.requests) != 3 {
		t.Fatalf("requests = %d, want 3", len(hook.requests))
	}
	if hook.requests[0].Descriptor.ID != "demo.echo" || hook.requests[0].Descriptor.DataVersion != 1 {
		t.Fatalf("descriptor = %+v", hook.requests[0].Descriptor)
	}
}

// TestDiagnosticsHookSeesPanicAsInternalError 覆盖 handler panic 的终态仍然是稳定错误。
func TestDiagnosticsHookSeesPanicAsInternalError(t *testing.T) {
	hook := &recordingDiagnostics{ticket: true}
	spec := Spec{
		Groups: []Group{{Path: []string{"demo"}, Short: "Demo group"}},
		Modules: []Module{{
			Path: []string{"demo", "boom"}, Short: "Boom", Descriptor: protocol.Descriptor{ID: "demo.boom", DataVersion: 1},
			Bind: func(*cobra.Command) Handler {
				return Handler{Unary: func(context.Context, []string) (UnaryResult, error) {
					panic("handler exploded")
				}}
			},
		}},
		Diagnostics: hook,
	}
	if r := run(t, context.Background(), nil, spec, "demo", "boom"); r.code != 1 {
		t.Fatalf("panic command exited %d, want 1", r.code)
	}
	if len(hook.outcomes) != 1 {
		t.Fatalf("outcomes = %+v, want 1", hook.outcomes)
	}
	if hook.outcomes[0].Code != protocol.CodeInternal || hook.outcomes[0].Category != protocol.CategoryInternal {
		t.Fatalf("panic outcome = %+v", hook.outcomes[0])
	}
}

// TestDiagnosticsHookReceivesPositionalSelector 覆盖位置 selector 与 workspace-only 声明。
func TestDiagnosticsHookReceivesPositionalSelector(t *testing.T) {
	hook := &recordingDiagnostics{ticket: true}
	spec := Spec{
		Groups: []Group{{Path: []string{"demo"}, Short: "Demo group"}},
		Modules: []Module{
			{
				Path: []string{"demo", "select"}, Short: "Select",
				Descriptor:         protocol.Descriptor{ID: "demo.select", DataVersion: 1},
				DiagnosticSelector: func(args []string) (string, bool) { return args[0], true },
				Bind: func(cmd *cobra.Command) Handler {
					cmd.Args = cobra.ExactArgs(1)
					return Handler{Unary: func(_ context.Context, args []string) (UnaryResult, error) {
						return UnaryResult{Data: map[string]string{"value": args[0]}}, nil
					}}
				},
			},
			{
				Path: []string{"demo", "workspace-only"}, Short: "Workspace",
				Descriptor:              protocol.Descriptor{ID: "demo.workspace", DataVersion: 1},
				DiagnosticWorkspaceOnly: true,
				Bind: func(*cobra.Command) Handler {
					return Handler{Unary: func(context.Context, []string) (UnaryResult, error) {
						return UnaryResult{Data: map[string]string{"value": "ok"}}, nil
					}}
				},
			},
		},
		Diagnostics: hook,
	}
	env := map[string]string{"W2X_SESSION": "11111111-1111-4111-8111-111111111111"}

	if r := run(t, context.Background(), env, spec, "demo", "select", "demo-name"); r.code != 0 {
		t.Fatalf("select exited %d", r.code)
	}
	selectReq := hook.requests[0]
	if selectReq.Selector == nil {
		t.Fatal("positional selector must be exposed to the hook")
	}
	if value, ok := selectReq.Selector(); !ok || value != "demo-name" {
		t.Fatalf("selector = (%q, %v), want demo-name", value, ok)
	}
	if selectReq.WorkspaceOnly {
		t.Fatal("demo select must not be workspace-only")
	}
	if selectReq.LookupEnv == nil {
		t.Fatal("hook must receive the same env lookup as format decisions")
	}

	if r := run(t, context.Background(), env, spec, "demo", "workspace-only"); r.code != 0 {
		t.Fatalf("workspace-only exited %d", r.code)
	}
	workspaceReq := hook.requests[1]
	if !workspaceReq.WorkspaceOnly {
		t.Fatal("workspace-only module must be flagged")
	}
	if workspaceReq.Selector != nil {
		t.Fatal("module without DiagnosticSelector must not expose one")
	}
}

// TestDiagnosticsHookSkippedBeforeExecution 覆盖 help/version/参数与格式错误都不开始诊断。
func TestDiagnosticsHookSkippedBeforeExecution(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		env  map[string]string
	}{
		{"help", []string{"demo", "echo", "--help"}, nil},
		{"version", []string{"--version"}, nil},
		{"unknown command", []string{"demo", "nope"}, nil},
		{"unknown option", []string{"demo", "echo", "a", "--nope"}, nil},
		{"missing argument", []string{"demo", "echo"}, nil},
		{"invalid format", []string{"demo", "echo", "a", "--format", "bogus"}, nil},
		{"ndjson on unary", []string{"demo", "echo", "a", "--format", "ndjson"}, nil},
		{"pretty on ndjson", []string{"demo", "watch", "--pretty"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hook := &recordingDiagnostics{ticket: true}
			run(t, context.Background(), tc.env, diagnosticsSpec(t, hook), tc.args...)
			if len(hook.requests) != 0 {
				t.Fatalf("requests = %+v, want none", hook.requests)
			}
		})
	}
}

// TestDiagnosticsHookPanicDoesNotChangeCommand 覆盖钩子 panic 不影响输出与退出码。
func TestDiagnosticsHookPanicDoesNotChangeCommand(t *testing.T) {
	beginPanic := &recordingDiagnostics{ticket: true, panicAt: "begin"}
	r := run(t, context.Background(), nil, diagnosticsSpec(t, beginPanic), "demo", "echo", "ok")
	if r.code != 0 || r.stderr != "" {
		t.Fatalf("begin panic changed the command: %+v", r)
	}

	finishPanic := &recordingDiagnostics{ticket: true, panicAt: "finish"}
	r = run(t, context.Background(), nil, diagnosticsSpec(t, finishPanic), "demo", "echo", "fail")
	if r.code != 1 || errCode(t, r.stderr) != "DEMO_FAILED" {
		t.Fatalf("finish panic changed the command: %+v", r)
	}
}

// TestDiagnosticsHookAbsentTickets 覆盖 Begin 返回 nil 时不再调用结束回调。
func TestDiagnosticsHookAbsentTickets(t *testing.T) {
	hook := &recordingDiagnostics{ticket: false}
	r := run(t, context.Background(), nil, diagnosticsSpec(t, hook), "demo", "echo", "ok")
	if r.code != 0 {
		t.Fatalf("command exited %d", r.code)
	}
	if len(hook.requests) != 1 || len(hook.outcomes) != 0 {
		t.Fatalf("requests/outcomes = %d/%d, want 1/0", len(hook.requests), len(hook.outcomes))
	}
}

// TestDiagnosticsOutcomeFromExitCode 覆盖没有稳定错误时按 output 失败报告，而不是误记成功。
func TestDiagnosticsOutcomeFromExitCode(t *testing.T) {
	trace := &commandTrace{}
	if outcome := trace.outcome(protocol.ExitOK); !outcome.Success {
		t.Fatalf("exit 0 outcome = %+v, want success", outcome)
	}
	outcome := trace.outcome(protocol.ExitFailure)
	if outcome.Success || outcome.Category != protocol.CategoryOutput || outcome.Code != protocol.CodeOutputFailed {
		t.Fatalf("exit 1 without error = %+v", outcome)
	}
	trace.record(protocol.NewError(protocol.CategoryOperational, "DEMO_FAILED", "demo", nil))
	trace.record(protocol.NewError(protocol.CategoryInternal, "LATER", "later", nil))
	if outcome := trace.outcome(protocol.ExitFailure); outcome.Code != "DEMO_FAILED" {
		t.Fatalf("first recorded error must win, got %+v", outcome)
	}
	if trace.record(nil); trace.failure == nil || trace.failure.Code != "DEMO_FAILED" {
		t.Fatalf("recording a nil error must not clear the failure: %+v", trace.failure)
	}
	var nilTrace *commandTrace
	if outcome := nilTrace.outcome(protocol.ExitOK); !outcome.Success {
		t.Fatalf("nil trace outcome = %+v", outcome)
	}
}

// failingAfterWritesWriter 在写完指定次数后返回写入失败，用于模拟 summary 之后 end 帧写不出去。
type failingAfterWritesWriter struct {
	allow int
	calls int
}

func (w *failingAfterWritesWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.calls > w.allow {
		return 0, context.Canceled
	}
	return len(p), nil
}

// TestDiagnosticsHookWaitReasonAndOutputFailure 覆盖 WaitReason 封闭通道以及输出失败时清除 waitReason。
func TestDiagnosticsHookWaitReasonAndOutputFailure(t *testing.T) {
	makeSpec := func(reason WaitReason, hook CommandDiagnostics) Spec {
		return Spec{
			Groups: []Group{{Path: []string{"demo"}, Short: "Demo"}},
			Modules: []Module{{
				Path: []string{"demo", "wait"}, Short: "Wait",
				Descriptor: protocol.Descriptor{ID: "traffic.wait", DataVersion: 2},
				Bind: func(*cobra.Command) Handler {
					return Handler{
						Prepare: func(context.Context, []string) (*PreparedObservation, error) {
							return &PreparedObservation{
								Run: func(_ context.Context, out ObservationSink) (StreamEnd, error) {
									if err := out.Ready(map[string]any{"itemType": "ready"}, "ready\n"); err != nil {
										return StreamEnd{}, err
									}
									if err := out.Emit(map[string]any{"itemType": "summary"}, "summary\n"); err != nil {
										return StreamEnd{}, err
									}
									return StreamEnd{WaitReason: reason}, nil
								},
							}, nil
						},
					}
				},
			}},
			Diagnostics: hook,
		}
	}

	t.Run("valid matched reason propagates", func(t *testing.T) {
		hook := &recordingDiagnostics{ticket: true}
		r := run(t, context.Background(), nil, makeSpec(WaitReasonMatched, hook), "demo", "wait")
		if r.code != protocol.ExitOK {
			t.Fatalf("code = %d, want 0", r.code)
		}
		if len(hook.outcomes) != 1 || !hook.outcomes[0].Success || hook.outcomes[0].WaitReason != WaitReasonMatched {
			t.Fatalf("outcomes = %+v", hook.outcomes)
		}
	})

	t.Run("invalid reason is dropped", func(t *testing.T) {
		hook := &recordingDiagnostics{ticket: true}
		r := run(t, context.Background(), nil, makeSpec(WaitReason("bogus"), hook), "demo", "wait")
		if r.code != protocol.ExitOK {
			t.Fatalf("code = %d, want 0", r.code)
		}
		if len(hook.outcomes) != 1 || !hook.outcomes[0].Success || hook.outcomes[0].WaitReason != "" {
			t.Fatalf("outcomes = %+v, want empty waitReason", hook.outcomes)
		}
	})

	t.Run("output failure after summary omits waitReason", func(t *testing.T) {
		hook := &recordingDiagnostics{ticket: true}
		// start + ready + summary 共 3 次写成功，第 4 次（end 帧）失败。
		stdout := &failingAfterWritesWriter{allow: 3}
		stderr := &failingAfterWritesWriter{allow: 10}
		code := Run(context.Background(), Env{
			Stdout:    stdout,
			Stderr:    stderr,
			LookupEnv: func(string) (string, bool) { return "", false },
		}, []string{"demo", "wait"}, makeSpec(WaitReasonTimeout, hook))
		if code != protocol.ExitFailure {
			t.Fatalf("code = %d, want 1", code)
		}
		if len(hook.outcomes) != 1 {
			t.Fatalf("outcomes = %+v", hook.outcomes)
		}
		got := hook.outcomes[0]
		if got.Success || got.Category != protocol.CategoryOutput || got.Code != protocol.CodeOutputFailed || got.WaitReason != "" {
			t.Fatalf("outcome = %+v, want output CLI_OUTPUT_FAILED without waitReason", got)
		}
	})
}
