package traffic

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"w2x/internal/cli"
	"w2x/internal/protocol"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/filter"
	"w2x/internal/traffic/observe"
)

// 本文件验证命令层对正则专项统计端口的接线（ADR 0020 R39）。
//
// 端口本身只做“转发分类 + 按命令 flush 一次”，因此用例用假记录器断言调用事实：每条带过滤式的
// search/wait 恰好新建一个记录器、恰好 flush 一次、终态与命令真实的 category/code 一致。真实文件的
// 记录格式、轮转、权限与并发追加由 `internal/personal/regexstats` 的用例证明；两处合起来才说明
// “统计既被正确触发，也被正确落盘”。

// fakeRegexStatsRecorder 记录命令层交给统计端口的调用。
type fakeRegexStatsRecorder struct {
	descriptor protocol.Descriptor
	events     []filter.RegexCompileEvent
	terminals  []RegexStatsTerminal
}

// ObserveRegexCompile 实现 RegexStatsRecorder。
func (f *fakeRegexStatsRecorder) ObserveRegexCompile(event filter.RegexCompileEvent) {
	f.events = append(f.events, event)
}

// Flush 实现 RegexStatsRecorder。
func (f *fakeRegexStatsRecorder) Flush(terminal RegexStatsTerminal) {
	f.terminals = append(f.terminals, terminal)
}

// fakeRegexStatsFactory 是生产工厂的假实现：每次调用新建记录器，并保留全部记录器。
type fakeRegexStatsFactory struct {
	recorders []*fakeRegexStatsRecorder
}

// factory 是传给 Deps.RegexStats 的工厂函数。
func (f *fakeRegexStatsFactory) factory(descriptor protocol.Descriptor) RegexStatsRecorder {
	recorder := &fakeRegexStatsRecorder{descriptor: descriptor}
	f.recorders = append(f.recorders, recorder)
	return recorder
}

// only 返回唯一记录器；没有或有多条都说明“一条命令一个记录器”被破坏。
func (f *fakeRegexStatsFactory) only(t *testing.T) *fakeRegexStatsRecorder {
	t.Helper()
	if len(f.recorders) != 1 {
		t.Fatalf("recorders = %d, want exactly 1 per command", len(f.recorders))
	}
	return f.recorders[0]
}

// onlyTerminal 返回唯一的 flush 终态；重复 flush 会让分母被重复计数。
func (f *fakeRegexStatsRecorder) onlyTerminal(t *testing.T) RegexStatsTerminal {
	t.Helper()
	if len(f.terminals) != 1 {
		t.Fatalf("flush count = %d, want exactly 1", len(f.terminals))
	}
	return f.terminals[0]
}

// TestSearchRegexStatsRecordsCompiledRegex 校验成功命令写一条带成功分母的记录。
//
// ADR 0014 要求保留成功使用量，否则“不支持占比”没有分母；因此 compiled 必须是一个独立 outcome，
// 而不是只在失败时才有记录。
func TestSearchRegexStatsRecordsCompiledRegex(t *testing.T) {
	scanner := &fakeScanner{captures: []capture.Capture{
		withResponseBody(newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/api"), "token-1"),
	}}
	stats := &fakeRegexStatsFactory{}
	r := run(t, context.Background(), specFor(Deps{
		Resolve:    func(context.Context) (Reader, error) { return scanner, nil },
		RegexStats: stats.factory,
	}), "traffic", "search", "resB:/tok.n/i")
	if r.code != protocol.ExitOK {
		t.Fatalf("search: %+v", r)
	}
	recorder := stats.only(t)
	if recorder.descriptor != searchDescriptor {
		t.Fatalf("descriptor = %+v", recorder.descriptor)
	}
	if len(recorder.events) != 1 {
		t.Fatalf("events = %+v", recorder.events)
	}
	event := recorder.events[0]
	if event.Field != filter.FieldResBody || event.Flags != "i" ||
		event.Outcome != filter.RegexOutcomeCompiled || event.Construct != "" {
		t.Fatalf("event = %+v", event)
	}
	terminal := recorder.onlyTerminal(t)
	if !terminal.OK || terminal.Category != "" || terminal.Code != "" {
		t.Fatalf("terminal = %+v", terminal)
	}
}

// TestSearchRegexStatsRecordsZeroRegex 校验没有正则的过滤式也写一行。
//
// “用到正则的命令占比”需要“带过滤式但没用正则”的命令作分母的另一半，所以 regexCount=0 的记录
// 不是噪声。
func TestSearchRegexStatsRecordsZeroRegex(t *testing.T) {
	scanner := &fakeScanner{captures: []capture.Capture{
		newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/api"),
	}}
	stats := &fakeRegexStatsFactory{}
	r := run(t, context.Background(), specFor(Deps{
		Resolve:    func(context.Context) (Reader, error) { return scanner, nil },
		RegexStats: stats.factory,
	}), "traffic", "search", "resB:token")
	if r.code != protocol.ExitOK {
		t.Fatalf("search: %+v", r)
	}
	recorder := stats.only(t)
	if len(recorder.events) != 0 {
		t.Fatalf("events = %+v", recorder.events)
	}
	if terminal := recorder.onlyTerminal(t); !terminal.OK {
		t.Fatalf("terminal = %+v", terminal)
	}
}

// TestSearchRegexStatsRecordsUsageErrors 校验 usage 错误也落在记录里。
//
// 过滤式语法错误与不支持的构造正是“不支持占比”的分子，命令在 Session 准入之前就失败，但统计必须
// 已经发生——所以记录器在 usage 校验之前建立。
func TestSearchRegexStatsRecordsUsageErrors(t *testing.T) {
	cases := []struct {
		name      string
		filter    string
		code      string
		construct string
		outcome   filter.RegexOutcome
		// compiled 为 false 表示错误在 DSL 解析阶段就报出：此时没有正则编译尝试，regexCount 是 0。
		compiled bool
	}{
		{name: "unsupported lookbehind", filter: `resB:/(?<=a)b/`,
			code: filter.CodeRegexUnsupported, construct: filter.ConstructLookbehind,
			outcome: filter.RegexOutcomeUnsupported, compiled: true},
		{name: "regex syntax invalid", filter: `resB:/a**/`, code: filter.CodeSyntaxInvalid,
			outcome: filter.RegexOutcomeSyntaxInvalid, compiled: true},
		{name: "dsl syntax invalid", filter: `resB:/post/g`, code: filter.CodeSyntaxInvalid},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			stats := &fakeRegexStatsFactory{}
			scanner := &fakeScanner{}
			r := run(t, context.Background(), specFor(Deps{
				Resolve:    func(context.Context) (Reader, error) { return scanner, nil },
				RegexStats: stats.factory,
			}), "traffic", "search", testCase.filter)
			if r.code != protocol.ExitUsage {
				t.Fatalf("search: %+v", r)
			}
			if code := errorCode(t, r); code != testCase.code {
				t.Fatalf("code = %s, want %s", code, testCase.code)
			}
			// usage 错误必须在 Session 准入之前报出：统计不能成为隐式的依赖解析触发点。
			if scanner.calls != 0 {
				t.Fatalf("scanner calls = %d", scanner.calls)
			}
			recorder := stats.only(t)
			terminal := recorder.onlyTerminal(t)
			if terminal.OK || terminal.Category != protocol.CategoryUsage || terminal.Code != testCase.code {
				t.Fatalf("terminal = %+v", terminal)
			}
			if !testCase.compiled {
				if len(recorder.events) != 0 {
					t.Fatalf("events = %+v", recorder.events)
				}
				return
			}
			// 每个可编译的失败用例只有一个正则：事件必须带该用例的固定类别，否则“不支持构造”的统计
			// 就没法归因到具体写法。
			if len(recorder.events) != 1 {
				t.Fatalf("events = %+v", recorder.events)
			}
			if got := recorder.events[0].Construct; got != testCase.construct {
				t.Fatalf("construct = %q, want %q", got, testCase.construct)
			}
			if got := recorder.events[0].Outcome; got != testCase.outcome {
				t.Fatalf("outcome = %s, want %s", got, testCase.outcome)
			}
			if got := recorder.events[0].Field; got != filter.FieldResBody {
				t.Fatalf("field = %s", got)
			}
		})
	}
}

// TestSearchRegexStatsRecordsUnrelatedUsageError 校验其他 usage 错误同样落一行。
//
// `--round` 在过滤式之前就被拒绝：此时没有编译事件，记录里 regexCount 必须是 0，而不是沿用上一次
// 命令的残留状态。
func TestSearchRegexStatsRecordsUnrelatedUsageError(t *testing.T) {
	stats := &fakeRegexStatsFactory{}
	r := run(t, context.Background(), specFor(Deps{
		Resolve: func(context.Context) (Reader, error) {
			t.Fatal("usage error must be reported before the source is resolved")
			return nil, nil
		},
		RegexStats: stats.factory,
	}), "traffic", "search", "resB:/tok.n/i", "--round", "r1")
	if r.code != protocol.ExitUsage {
		t.Fatalf("search: %+v", r)
	}
	recorder := stats.only(t)
	if len(recorder.events) != 0 {
		t.Fatalf("events = %+v", recorder.events)
	}
	terminal := recorder.onlyTerminal(t)
	if terminal.OK || terminal.Code != CodeRoundUnsupported || terminal.Category != protocol.CategoryUsage {
		t.Fatalf("terminal = %+v", terminal)
	}
}

// TestSearchRegexStatsRecordsFilterTimeout 校验求值超时如实进记录。
func TestSearchRegexStatsRecordsFilterTimeout(t *testing.T) {
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	scanner := &fakeScanner{captures: []capture.Capture{
		newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/api"),
	}}
	stats := &fakeRegexStatsFactory{}
	r := run(t, expired, specFor(Deps{
		Resolve:    func(context.Context) (Reader, error) { return scanner, nil },
		RegexStats: stats.factory,
	}), "traffic", "search", "resB:/token/")
	if r.code != protocol.ExitFailure {
		t.Fatalf("search: %+v", r)
	}
	recorder := stats.only(t)
	// 编译发生在求值之前：超时的命令仍然贡献了成功/失败的编译分母。
	if len(recorder.events) != 1 || recorder.events[0].Outcome != filter.RegexOutcomeCompiled {
		t.Fatalf("events = %+v", recorder.events)
	}
	terminal := recorder.onlyTerminal(t)
	if terminal.OK || terminal.Category != protocol.CategoryOperational ||
		terminal.Code != filter.CodeEvaluationTimeout {
		t.Fatalf("terminal = %+v", terminal)
	}
}

// TestSearchRegexStatsRecordsCancellation 校验取消的机器可读码与 Agent 看到的一致。
func TestSearchRegexStatsRecordsCancellation(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	scanner := &fakeScanner{captures: []capture.Capture{
		newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/api"),
	}}
	stats := &fakeRegexStatsFactory{}
	r := run(t, cancelled, specFor(Deps{
		Resolve:    func(context.Context) (Reader, error) { return scanner, nil },
		RegexStats: stats.factory,
	}), "traffic", "search", "resB:/token/")
	if r.code != protocol.ExitFailure {
		t.Fatalf("search: %+v", r)
	}
	terminal := stats.only(t).onlyTerminal(t)
	if terminal.OK || terminal.Category != protocol.CategoryOperational ||
		terminal.Code != protocol.CodeCancelled {
		t.Fatalf("terminal = %+v", terminal)
	}
}

// TestSearchWithoutFilterWritesNoStatsRecord 校验没有过滤式的 search 不进入统计分母。
func TestSearchWithoutFilterWritesNoStatsRecord(t *testing.T) {
	scanner := &fakeScanner{captures: []capture.Capture{
		newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/api"),
	}}
	stats := &fakeRegexStatsFactory{}
	r := run(t, context.Background(), specFor(Deps{
		Resolve:    func(context.Context) (Reader, error) { return scanner, nil },
		RegexStats: stats.factory,
	}), "traffic", "search")
	if r.code != protocol.ExitOK {
		t.Fatalf("search: %+v", r)
	}
	if len(stats.recorders) != 0 {
		t.Fatalf("recorders = %d, want 0 without a filter expression", len(stats.recorders))
	}
}

// TestWaitRegexStatsRecordsTerminalStates 校验 wait 的成功、usage 错误与清洗终态各写一行。
func TestWaitRegexStatsRecordsTerminalStates(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		stats := &fakeRegexStatsFactory{}
		observation := &fakeWaitObservation{
			ready:  fixtureWaitReady(),
			events: []observe.Event{waitSummaryEvent(observe.SummaryMatched)},
		}
		spec := specFor(Deps{
			Wait:       func(context.Context) (WaitEntry, error) { return &fakeWaitEntry{observation: observation}, nil },
			Observers:  func(context.Context, string, string, string) (Observer, error) { return &fakeWaitObserver{}, nil },
			RegexStats: stats.factory,
		})
		r := run(t, context.Background(), spec, "traffic", "wait", "resB:/token/i")
		if r.code != protocol.ExitOK {
			t.Fatalf("wait: %+v", r)
		}
		recorder := stats.only(t)
		if recorder.descriptor != waitDescriptor {
			t.Fatalf("descriptor = %+v", recorder.descriptor)
		}
		if len(recorder.events) != 1 || recorder.events[0].Outcome != filter.RegexOutcomeCompiled {
			t.Fatalf("events = %+v", recorder.events)
		}
		if terminal := recorder.onlyTerminal(t); !terminal.OK {
			t.Fatalf("terminal = %+v", terminal)
		}
	})

	t.Run("usage error", func(t *testing.T) {
		stats := &fakeRegexStatsFactory{}
		spec := specFor(Deps{
			Wait: func(context.Context) (WaitEntry, error) {
				t.Fatal("usage error must be reported before the observation entry is built")
				return nil, nil
			},
			Observers:  func(context.Context, string, string, string) (Observer, error) { return &fakeWaitObserver{}, nil },
			RegexStats: stats.factory,
		})
		r := run(t, context.Background(), spec, "traffic", "wait", "resB:/token/", "--count", "0")
		if r.code != protocol.ExitUsage {
			t.Fatalf("wait: %+v", r)
		}
		recorder := stats.only(t)
		// `--count` 在过滤式之前被拒绝：没有编译事件，但仍然要有一行说明这次命令被拒绝了。
		if len(recorder.events) != 0 {
			t.Fatalf("events = %+v", recorder.events)
		}
		terminal := recorder.onlyTerminal(t)
		if terminal.OK || terminal.Category != protocol.CategoryUsage ||
			terminal.Code != protocol.CodeArgumentInvalid {
			t.Fatalf("terminal = %+v", terminal)
		}
	})

	t.Run("observation failure", func(t *testing.T) {
		stats := &fakeRegexStatsFactory{}
		observation := &fakeWaitObservation{
			ready:  fixtureWaitReady(),
			events: []observe.Event{waitFailureEvent(filter.CodeEvaluationTimeout, observe.Stats{})},
		}
		spec := specFor(Deps{
			Wait:       func(context.Context) (WaitEntry, error) { return &fakeWaitEntry{observation: observation}, nil },
			Observers:  func(context.Context, string, string, string) (Observer, error) { return &fakeWaitObserver{}, nil },
			RegexStats: stats.factory,
		})
		r := run(t, context.Background(), spec, "traffic", "wait", "resB:/token/")
		if r.code != protocol.ExitFailure {
			t.Fatalf("wait: %+v", r)
		}
		terminal := stats.only(t).onlyTerminal(t)
		if terminal.OK || terminal.Category != protocol.CategoryOperational ||
			terminal.Code != filter.CodeEvaluationTimeout {
			t.Fatalf("terminal = %+v", terminal)
		}
	})

	t.Run("cancellation", func(t *testing.T) {
		stats := &fakeRegexStatsFactory{}
		observation := &fakeWaitObservation{
			ready:            fixtureWaitReady(),
			blockUntilCancel: true,
			started:          make(chan struct{}),
		}
		spec := specFor(Deps{
			Wait:       func(context.Context) (WaitEntry, error) { return &fakeWaitEntry{observation: observation}, nil },
			Observers:  func(context.Context, string, string, string) (Observer, error) { return &fakeWaitObserver{}, nil },
			RegexStats: stats.factory,
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			<-observation.started
			cancel()
		}()
		r := run(t, ctx, spec, "traffic", "wait", "resB:/token/i")
		if r.code != protocol.ExitFailure {
			t.Fatalf("wait: %+v", r)
		}
		recorder := stats.only(t)
		if len(recorder.events) != 1 || recorder.events[0].Outcome != filter.RegexOutcomeCompiled {
			t.Fatalf("events = %+v", recorder.events)
		}
		terminal := recorder.onlyTerminal(t)
		if terminal.OK || terminal.Category != protocol.CategoryOperational ||
			terminal.Code != protocol.CodeCancelled {
			t.Fatalf("terminal = %+v", terminal)
		}
	})
}

// failingWriter 让 stdout 的每次写入都失败，模拟管道关闭（EPIPE）。
type failingWriter struct{}

// Write 实现 io.Writer。
func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

// runFailingStdout 执行一次 CLI 调用，stdout 已坏（既读不到内容，也写不进去）。
func runFailingStdout(t *testing.T, ctx context.Context, spec cli.Spec, args ...string) result {
	t.Helper()
	var stderr bytes.Buffer
	code := cli.Run(ctx, cli.Env{
		Stdin:  strings.NewReader(""),
		Stdout: failingWriter{},
		Stderr: &stderr,
		LookupEnv: func(string) (string, bool) {
			return "", false
		},
	}, args, spec)
	return result{code: code, stderr: stderr.String()}
}

// assertOutputFailedTerminal 断言终态是“输出失败”。
//
// stdout 已经坏掉时框架没有任何业务错误可报，只能按退出语义记成 output/CLI_OUTPUT_FAILED——与命令
// 诊断日志对同一情形的归类一致（diagnostics.md §2）。
func assertOutputFailedTerminal(t *testing.T, terminal RegexStatsTerminal) {
	t.Helper()
	if terminal.OK || terminal.Category != protocol.CategoryOutput ||
		terminal.Code != protocol.CodeOutputFailed {
		t.Fatalf("terminal = %+v", terminal)
	}
}

// TestRegexStatsWrittenWhenStdoutFails 校验输出已经坏掉时统计仍按命令终态落一行。
//
// 记录写不出去的命令同样是“带过滤式的一次执行”：ADR 0020 R39 要求这类命令也出现在分母里，
// personal-regex-stats.md §5 只把 kill -9、崩溃、统计文件写失败列为漏记原因。这里的四种出口覆盖
// 两种命令在输出阶段就失败的情形——search 的 start 帧（ndjson）、search 的最终 envelope（json）
// 与 wait 的 start 帧，命令都不能为了补记录而继续扫描缓存或真的开始观察。
func TestRegexStatsWrittenWhenStdoutFails(t *testing.T) {
	oneCapture := func() *fakeScanner {
		return &fakeScanner{captures: []capture.Capture{
			withResponseBody(newCapture("a", "2026-11-04T00:00:01.000Z", "https://example.test/api"), "token-1"),
		}}
	}

	t.Run("search ndjson start frame", func(t *testing.T) {
		stats := &fakeRegexStatsFactory{}
		scanner := oneCapture()
		r := runFailingStdout(t, context.Background(), specFor(Deps{
			Resolve:    func(context.Context) (Reader, error) { return scanner, nil },
			RegexStats: stats.factory,
		}), "traffic", "search", "resB:/tok.n/i", "--format", "ndjson")
		if r.code != protocol.ExitFailure {
			t.Fatalf("search: %+v", r)
		}
		// start 帧写不出去：连缓存都不该读，否则统计会变成“为了写记录多扫一遍”的代价。
		if scanner.calls != 0 {
			t.Fatalf("scanner calls = %d", scanner.calls)
		}
		recorder := stats.only(t)
		// ndjson 的 start 帧先于过滤式校验：这条命令只进分母，没有编译事件（personal-regex-stats.md
		// §5）。记录本身仍然必须存在，否则分母会漏掉“带了过滤式但 stdout 已坏”的执行。
		if len(recorder.events) != 0 {
			t.Fatalf("events = %+v", recorder.events)
		}
		assertOutputFailedTerminal(t, recorder.onlyTerminal(t))
	})

	t.Run("search json envelope", func(t *testing.T) {
		stats := &fakeRegexStatsFactory{}
		r := runFailingStdout(t, context.Background(), specFor(Deps{
			Resolve:    func(context.Context) (Reader, error) { return oneCapture(), nil },
			RegexStats: stats.factory,
		}), "traffic", "search", "resB:/tok.n/i")
		if r.code != protocol.ExitFailure {
			t.Fatalf("search: %+v", r)
		}
		recorder := stats.only(t)
		if len(recorder.events) != 1 || recorder.events[0].Outcome != filter.RegexOutcomeCompiled {
			t.Fatalf("events = %+v", recorder.events)
		}
		assertOutputFailedTerminal(t, recorder.onlyTerminal(t))
	})

	t.Run("wait start frame", func(t *testing.T) {
		stats := &fakeRegexStatsFactory{}
		observation := &fakeWaitObservation{
			ready:  fixtureWaitReady(),
			events: []observe.Event{waitSummaryEvent(observe.SummaryMatched)},
			onRun:  func() { t.Fatal("start frame failed; the observation must not start") },
		}
		writer := &fakeWaitObserver{}
		spec := specFor(Deps{
			Wait:       func(context.Context) (WaitEntry, error) { return &fakeWaitEntry{observation: observation}, nil },
			Observers:  func(context.Context, string, string, string) (Observer, error) { return writer, nil },
			RegexStats: stats.factory,
		})
		r := runFailingStdout(t, context.Background(), spec, "traffic", "wait", "resB:/token/i")
		if r.code != protocol.ExitFailure {
			t.Fatalf("wait: %+v", r)
		}
		recorder := stats.only(t)
		if len(recorder.events) != 1 || recorder.events[0].Outcome != filter.RegexOutcomeCompiled {
			t.Fatalf("events = %+v", recorder.events)
		}
		// 观察阶段没有执行（由 onRun 断言）：ready 不会发出，也不能因为要写统计就真的开始等待。
		assertOutputFailedTerminal(t, recorder.onlyTerminal(t))
		if _, _, closed := writer.snapshot(); closed != 1 || observation.closed != 1 {
			t.Fatalf("close calls: observer=%d observation=%d", closed, observation.closed)
		}
	})
}

// TestRegexStatsSessionToleratesMissingDeps 校验没有统计端口时命令层不产生空指针。
//
// distribution 的 Deps.RegexStats 就是 nil：所有 nil 组合都必须在 search/wait 的每条路径上安全，
// 否则分发构建会在最普通的查询上 panic。
func TestRegexStatsSessionToleratesMissingDeps(t *testing.T) {
	if session := startRegexStats(nil, searchDescriptor); session != nil {
		t.Fatalf("session = %+v", session)
	}
	// 工厂返回 nil 表示“本次不记录”，同样要退化成无操作。
	factory := func(protocol.Descriptor) RegexStatsRecorder { return nil }
	session := startRegexStats(factory, searchDescriptor)
	if session != nil {
		t.Fatalf("session = %+v", session)
	}
	// nil 接收者上的 observer/finish 必须可用：命令层直接把它们交出去，不做判空。
	var nilSession *regexStatsSession
	if observer := nilSession.observer(); observer != nil {
		t.Fatalf("observer = %T", observer)
	}
	nilSession.finish(cli.DiagnosticOutcome{Success: true})
	nilSession.finish(cli.DiagnosticOutcome{Category: protocol.CategoryInternal, Code: protocol.CodeInternal})
}

// TestRegexStatsTerminalOfOutcome 校验终态折算与输出给 Agent 的错误分类一致。
func TestRegexStatsTerminalOfOutcome(t *testing.T) {
	if terminal := regexStatsTerminalOfOutcome(cli.DiagnosticOutcome{Success: true}); !terminal.OK ||
		terminal.Code != "" {
		t.Fatalf("success terminal = %+v", terminal)
	}
	failure := cli.DiagnosticOutcome{Category: protocol.CategoryUsage, Code: filter.CodeRegexUnsupported}
	if terminal := regexStatsTerminalOfOutcome(failure); terminal.OK ||
		terminal.Category != protocol.CategoryUsage || terminal.Code != filter.CodeRegexUnsupported {
		t.Fatalf("failure terminal = %+v", terminal)
	}
	// 退出码非 0 但没有稳定业务错误（stdout 已坏）由框架折成 output：统计照抄，不自己造码。
	output := cli.DiagnosticOutcome{Category: protocol.CategoryOutput, Code: protocol.CodeOutputFailed}
	if terminal := regexStatsTerminalOfOutcome(output); terminal.OK ||
		terminal.Category != protocol.CategoryOutput || terminal.Code != protocol.CodeOutputFailed {
		t.Fatalf("output terminal = %+v", terminal)
	}
}
