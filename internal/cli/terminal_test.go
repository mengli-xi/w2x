package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"w2x/internal/protocol"
)

// 本文件验证命令终态钩子（`Handler.Terminal`）的框架契约。
//
// 它是“每条执行过的命令恰好收尾一次”的机制：开始端点在写任何输出之前调用，结束端点在退出码确定之后
// 调用一次，并且覆盖准备失败、start 帧写失败、业务失败与正常结束。真实消费者是 personal 构建的正则
// 专项统计（`internal/commands/traffic` 的用例断言它写了几行、终态是什么）；这里用假命令只锁框架行为。

// terminalRecorder 记录终态钩子两端的调用事实。
type terminalRecorder struct {
	begins   int
	args     []string
	outcomes []DiagnosticOutcome
}

// hook 返回传给 Handler.Terminal 的实现。
func (r *terminalRecorder) hook() func([]string) func(DiagnosticOutcome) {
	return func(args []string) func(DiagnosticOutcome) {
		r.begins++
		r.args = args
		return func(outcome DiagnosticOutcome) {
			r.outcomes = append(r.outcomes, outcome)
		}
	}
}

// only 返回唯一一次结束调用的终态；没有或重复都说明“恰好一次”被破坏。
func (r *terminalRecorder) only(t *testing.T) DiagnosticOutcome {
	t.Helper()
	if r.begins != 1 {
		t.Fatalf("terminal begins = %d, want exactly 1", r.begins)
	}
	if len(r.outcomes) != 1 {
		t.Fatalf("terminal finishes = %d, want exactly 1", len(r.outcomes))
	}
	return r.outcomes[0]
}

// terminalSpec 用给定 handler 组装一个带终态钩子的假命令。
func terminalSpec(recorder *terminalRecorder, handler Handler) Spec {
	return Spec{
		Groups: []Group{{Path: []string{"demo"}, Short: "Demo group"}},
		Modules: []Module{{
			Path:       []string{"demo", "run"},
			Short:      "Run",
			Descriptor: protocol.Descriptor{ID: "demo.run", DataVersion: 1},
			Bind: func(*cobra.Command) Handler {
				handler.Terminal = recorder.hook()
				return handler
			},
		}},
	}
}

// TestTerminalHookCoversEveryExit 校验终态钩子在每条执行出口都恰好调用一次。
func TestTerminalHookCoversEveryExit(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		recorder := &terminalRecorder{}
		spec := terminalSpec(recorder, Handler{Prepare: okPrepare(readyPhase(func(context.Context, ObservationSink) (StreamEnd, error) {
			return StreamEnd{}, nil
		}))})
		r := run(t, context.Background(), nil, spec, "demo", "run")
		if r.code != protocol.ExitOK {
			t.Fatalf("run: %+v", r)
		}
		if outcome := recorder.only(t); !outcome.Success || outcome.Code != "" {
			t.Fatalf("outcome = %+v", outcome)
		}
	})

	t.Run("prepare failure", func(t *testing.T) {
		recorder := &terminalRecorder{}
		spec := terminalSpec(recorder, Handler{Prepare: func(context.Context, []string) (*PreparedObservation, error) {
			return nil, protocol.NewError(protocol.CategoryUsage, protocol.CodeArgumentInvalid, "bad argument", nil)
		}})
		r := run(t, context.Background(), nil, spec, "demo", "run")
		if r.code != protocol.ExitUsage {
			t.Fatalf("run: %+v", r)
		}
		outcome := recorder.only(t)
		if outcome.Success || outcome.Category != protocol.CategoryUsage ||
			outcome.Code != protocol.CodeArgumentInvalid {
			t.Fatalf("outcome = %+v", outcome)
		}
	})

	t.Run("start frame write failure", func(t *testing.T) {
		// start 帧写不出去时准备阶段已经执行、等待阶段没有执行：收尾必须仍然发生，并按退出语义记为
		// 输出失败（与命令诊断日志同一归类）。
		recorder := &terminalRecorder{}
		spec := terminalSpec(recorder, Handler{Prepare: okPrepare(readyPhase(func(context.Context, ObservationSink) (StreamEnd, error) {
			t.Fatal("start frame failed; the observation phase must not run")
			return StreamEnd{}, nil
		}))})
		code := Run(context.Background(), Env{
			Stdin: strings.NewReader(""), Stdout: brokenWriter{}, Stderr: &strings.Builder{},
			LookupEnv: func(string) (string, bool) { return "", false },
		}, []string{"demo", "run"}, spec)
		if code != protocol.ExitFailure {
			t.Fatalf("code = %d", code)
		}
		outcome := recorder.only(t)
		if outcome.Success || outcome.Category != protocol.CategoryOutput ||
			outcome.Code != protocol.CodeOutputFailed {
			t.Fatalf("outcome = %+v", outcome)
		}
	})

	t.Run("collect handler failure", func(t *testing.T) {
		recorder := &terminalRecorder{}
		spec := terminalSpec(recorder, Handler{Stream: func(context.Context, []string, ItemSink) (StreamEnd, error) {
			return StreamEnd{}, protocol.NewError(protocol.CategoryOperational, "DEMO_FAILED", "Demo failed", nil)
		}})
		// 可收集 stream 必须带聚合策略，否则注册期就失败。
		spec.Modules[0].Collection = &CollectionPolicy{MaxItems: 10, MaxBytes: 1 << 20, EmptyText: "none"}
		r := run(t, context.Background(), nil, spec, "demo", "run")
		if r.code != protocol.ExitFailure {
			t.Fatalf("run: %+v", r)
		}
		outcome := recorder.only(t)
		if outcome.Success || outcome.Category != protocol.CategoryOperational || outcome.Code != "DEMO_FAILED" {
			t.Fatalf("outcome = %+v", outcome)
		}
	})

	t.Run("format decision failure", func(t *testing.T) {
		// 格式决策失败时命令没有执行：不建立也不收尾。
		recorder := &terminalRecorder{}
		spec := terminalSpec(recorder, Handler{Prepare: okPrepare(readyPhase(func(context.Context, ObservationSink) (StreamEnd, error) {
			t.Fatal("command must not execute")
			return StreamEnd{}, nil
		}))})
		r := run(t, context.Background(), nil, spec, "demo", "run", "--format", "json")
		if r.code != protocol.ExitUsage {
			t.Fatalf("run: %+v", r)
		}
		if recorder.begins != 0 || len(recorder.outcomes) != 0 {
			t.Fatalf("terminal called for a command that never executed: %+v", recorder)
		}
	})

	t.Run("hook panic does not change the exit code", func(t *testing.T) {
		// 旁路产物坏了不能让命令失败：开始端点与结束端点的 panic 都必须被框架吞掉。
		spec := terminalSpec(&terminalRecorder{}, Handler{})
		spec.Modules[0].Bind = func(*cobra.Command) Handler {
			return Handler{
				Terminal: func([]string) func(DiagnosticOutcome) {
					panic("hook exploded")
				},
				Prepare: okPrepare(readyPhase(func(context.Context, ObservationSink) (StreamEnd, error) {
					return StreamEnd{}, nil
				})),
			}
		}
		r := run(t, context.Background(), nil, spec, "demo", "run")
		if r.code != protocol.ExitOK {
			t.Fatalf("run: %+v", r)
		}
	})

	t.Run("panicking finish does not change the exit code", func(t *testing.T) {
		spec := terminalSpec(&terminalRecorder{}, Handler{})
		spec.Modules[0].Bind = func(*cobra.Command) Handler {
			return Handler{
				Terminal: func([]string) func(DiagnosticOutcome) {
					return func(DiagnosticOutcome) { panic("finish exploded") }
				},
				Unary: func(context.Context, []string) (UnaryResult, error) {
					return UnaryResult{Data: map[string]string{"ok": "1"}}, nil
				},
			}
		}
		r := run(t, context.Background(), nil, spec, "demo", "run")
		if r.code != protocol.ExitOK {
			t.Fatalf("run: %+v", r)
		}
	})
}
