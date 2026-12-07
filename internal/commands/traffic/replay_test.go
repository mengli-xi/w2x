package traffic

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/projection"
	"w2x/internal/traffic/source"
	"w2x/internal/whistle/composer"
)

// 本文件是 `traffic replay` 命令层的离线用例。
//
// 假 Reader 与假 Composer 只实现命令层声明的窄接口；生产装配是否真的接上由 wiring_test.go 与
// trafficdeps 的装配用例证明，真实 Whistle 链路由 integration_test.go 证明。

// fakeComposer 记录每次重放请求并返回可编程结果。
type fakeComposer struct {
	calls  []composer.Request
	result composer.Result
	err    error
}

// Replay 实现 Composer 端口。
func (f *fakeComposer) Replay(_ context.Context, request composer.Request) (composer.Result, error) {
	f.calls = append(f.calls, request)
	return f.result, f.err
}

// replayDeps 用假源与假 Composer 组装依赖，并记录依赖解析次数。
func replayDeps(reader Reader, replayer Composer, limits Limits, resolves *int) Deps {
	return Deps{
		Resolve: func(context.Context) (Reader, error) {
			if resolves != nil {
				*resolves++
			}
			return reader, nil
		},
		Composer: func(port int) (Composer, error) {
			if port != sampleRun().Port {
				return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
					"replay test composer got an unexpected port", protocol.Object{"port": port})
			}
			return replayer, nil
		},
		Limits: limits,
	}
}

// runReplay 执行一次 `traffic replay`。
func runReplay(t *testing.T, ctx context.Context, deps Deps, args ...string) result {
	t.Helper()
	return run(t, ctx, specFor(deps), append([]string{"traffic", "replay"}, args...)...)
}

// replayEnvelope 是 replay 的 JSON envelope 投影。
type replayEnvelope struct {
	OK       bool                `json:"ok"`
	Command  protocol.Descriptor `json:"command"`
	Data     replayDataDTO       `json:"data"`
	Error    *protocol.Error     `json:"error"`
	Warnings []protocol.Warning  `json:"warnings"`
	Hints    []protocol.Hint     `json:"hints"`
}

// replayDataDTO 是 replay data 的可断言字段集合。
type replayDataDTO struct {
	Mode            string              `json:"mode"`
	Dispatched      bool                `json:"dispatched"`
	SourceTrafficID string              `json:"sourceTrafficId"`
	Source          source.Source       `json:"source"`
	Request         *replayRequestFacts `json:"request"`
	StatusCode      *int                `json:"statusCode"`
	Response        *projection.Message `json:"response"`
}

// decodeReplay 解析成功 envelope。
func decodeReplay(t *testing.T, stdout string) replayEnvelope {
	t.Helper()
	var value replayEnvelope
	if err := json.Unmarshal([]byte(stdout), &value); err != nil {
		t.Fatalf("decode replay envelope: %v (%s)", err, stdout)
	}
	return value
}

// sampleReplayResult 返回一次 wait 重放的成功回包事实。
func sampleReplayResult() composer.Result {
	return composer.Result{
		Mode:       composer.ModeWait,
		StatusCode: 202,
		Response:   availableMessage(`{"ok":true}`),
	}
}

// replayReader 返回一条完整 capture 与同代运行快照。
func replayReader(t *testing.T) *fakeReader {
	t.Helper()
	return &fakeReader{result: source.ReadResult{Capture: completeCapture(), Source: sampleSource()}}
}

// TestReplayModuleShape 固定命令身份与注册面。
func TestReplayModuleShape(t *testing.T) {
	module := ReplayModule(Deps{Resolve: func(context.Context) (Reader, error) { return nil, nil }})
	if strings.Join(module.Path, " ") != "traffic replay" {
		t.Fatalf("path = %v", module.Path)
	}
	if module.Descriptor.ID != "traffic.replay" || module.Descriptor.DataVersion != 2 {
		t.Fatalf("descriptor = %+v", module.Descriptor)
	}
	if module.MaxItemBytes != replayJSONBytes || replayJSONBytes <= projection.DefaultItemBytes {
		t.Fatalf("maxItemBytes = %d", module.MaxItemBytes)
	}
}

// TestReplayWaitDefaultProjection 覆盖默认投影、请求重建与输出形状。
func TestReplayWaitDefaultProjection(t *testing.T) {
	reader := replayReader(t)
	replayer := &fakeComposer{result: sampleReplayResult()}
	r := runReplay(t, context.Background(), replayDeps(reader, replayer, Limits{}, nil), "abc123")
	if r.code != protocol.ExitOK {
		t.Fatalf("replay: %+v", r)
	}
	if len(replayer.calls) != 1 {
		t.Fatalf("composer calls = %d", len(replayer.calls))
	}
	sent := replayer.calls[0]
	if sent.Method != "POST" || sent.URL != "https://example.test/login" {
		t.Fatalf("request = %+v", sent)
	}
	if sent.Headers != "Content-Type: application/json" {
		t.Fatalf("headers = %q", sent.Headers)
	}
	if sent.Body.State != composer.BodyBytes || string(sent.Body.Bytes) != `{"user":"a"}` {
		t.Fatalf("body = %+v", sent.Body)
	}
	if !sent.Wait {
		t.Fatal("default replay must wait for the response")
	}
	if reader.admits != 1 {
		t.Fatalf("admissions = %d", reader.admits)
	}

	envelope := decodeReplay(t, r.stdout)
	if envelope.Command.ID != "traffic.replay" || envelope.Command.DataVersion != 2 {
		t.Fatalf("command = %+v", envelope.Command)
	}
	data := envelope.Data
	if data.Mode != "wait" || !data.Dispatched || data.SourceTrafficID != "abc123" {
		t.Fatalf("data = %+v", data)
	}
	if data.Source.SessionID != sampleSource().SessionID || data.Source.SourceEpoch != sampleSource().SourceEpoch {
		t.Fatalf("source = %+v", data.Source)
	}
	if data.Request == nil || data.Request.Method != "POST" || data.Request.URL != "https://example.test/login" {
		t.Fatalf("request = %+v", data.Request)
	}
	if data.StatusCode == nil || *data.StatusCode != 202 {
		t.Fatalf("statusCode = %v", data.StatusCode)
	}
	if data.Response == nil || data.Response.Headers == nil || data.Response.Body == nil {
		t.Fatalf("response = %+v", data.Response)
	}
	if data.Response.Headers.Headers.State != capture.HeaderAvailable ||
		len(data.Response.Headers.Headers.Entries) != 1 {
		t.Fatalf("headers = %+v", data.Response.Headers)
	}
	if data.Response.Body.State != capture.BodyAvailable || data.Response.Body.Data == nil ||
		*data.Response.Body.Data != `{"ok":true}` || data.Response.Body.TotalBytes == nil ||
		*data.Response.Body.TotalBytes != 11 {
		t.Fatalf("body = %+v", data.Response.Body)
	}
	if len(envelope.Warnings) != 0 {
		t.Fatalf("warnings = %+v", envelope.Warnings)
	}
}

// TestReplayNoWaitReturnsDispatchAck 覆盖 no-wait 只返回 ack。
func TestReplayNoWaitReturnsDispatchAck(t *testing.T) {
	reader := replayReader(t)
	replayer := &fakeComposer{result: composer.Result{Mode: composer.ModeNoWait}}
	r := runReplay(t, context.Background(), replayDeps(reader, replayer, Limits{}, nil), "abc123", "--no-wait")
	if r.code != protocol.ExitOK {
		t.Fatalf("replay: %+v", r)
	}
	if len(replayer.calls) != 1 || replayer.calls[0].Wait {
		t.Fatalf("composer calls = %+v", replayer.calls)
	}
	envelope := decodeReplay(t, r.stdout)
	data := envelope.Data
	if data.Mode != "no-wait" || !data.Dispatched || data.SourceTrafficID != "abc123" {
		t.Fatalf("data = %+v", data)
	}
	if data.Request != nil || data.StatusCode != nil || data.Response != nil {
		t.Fatalf("no-wait leaked response facts: %+v", data)
	}
}

// TestReplaySelectReplacesDefaultProjection 覆盖显式 --select 的替代与保序去重。
func TestReplaySelectReplacesDefaultProjection(t *testing.T) {
	cases := []struct {
		name            string
		args            []string
		wantHeaders     bool
		wantBody        bool
		wantResponseKey bool
	}{
		{name: "default", wantHeaders: true, wantBody: true, wantResponseKey: true},
		{name: "summary only", args: []string{"--select", "summary"}},
		{name: "headers only", args: []string{"--select", "res.headers"}, wantHeaders: true, wantResponseKey: true},
		{name: "body deduped", args: []string{"--select", "res.body", "--select", "res.body"}, wantBody: true, wantResponseKey: true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			reader := replayReader(t)
			replayer := &fakeComposer{result: sampleReplayResult()}
			args := append([]string{"abc123"}, testCase.args...)
			r := runReplay(t, context.Background(), replayDeps(reader, replayer, Limits{}, nil), args...)
			if r.code != protocol.ExitOK {
				t.Fatalf("replay: %+v", r)
			}
			data := decodeReplay(t, r.stdout).Data
			if (data.Response != nil) != testCase.wantResponseKey {
				t.Fatalf("response = %+v", data.Response)
			}
			if data.Response != nil {
				if (data.Response.Headers != nil) != testCase.wantHeaders {
					t.Fatalf("headers selected = %v", data.Response.Headers != nil)
				}
				if (data.Response.Body != nil) != testCase.wantBody {
					t.Fatalf("body selected = %v", data.Response.Body != nil)
				}
			}
			// 最小 source identity 与 statusCode 始终保留，不受 --select 影响。
			if data.SourceTrafficID != "abc123" || data.StatusCode == nil || *data.StatusCode != 202 {
				t.Fatalf("mandatory facts missing: %+v", data)
			}
		})
	}
}

// TestReplayUsageErrorsBeforeAdmission 覆盖 select 校验与 no-wait 冲突都先于依赖解析。
func TestReplayUsageErrorsBeforeAdmission(t *testing.T) {
	cases := []struct {
		name string
		args []string
		code string
	}{
		{name: "no-wait with select", args: []string{"abc123", "--no-wait", "--select", "summary"}, code: CodeReplaySelectRequiresWait},
		{name: "unknown select", args: []string{"abc123", "--select", "req.body"}, code: projection.CodeProjectionFieldUnknown},
		{name: "invalid id", args: []string{"a,b"}, code: protocol.CodeArgumentInvalid},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			reader := replayReader(t)
			replayer := &fakeComposer{result: sampleReplayResult()}
			resolves := 0
			r := runReplay(t, context.Background(), replayDeps(reader, replayer, Limits{}, &resolves), testCase.args...)
			if r.code != protocol.ExitUsage {
				t.Fatalf("exit = %d (%s)", r.code, r.stderr)
			}
			failure := decodeErrorEnvelope(t, r.stderr)
			if failure.Error == nil || failure.Error.Code != testCase.code {
				t.Fatalf("error = %+v", failure.Error)
			}
			if resolves != 0 || len(reader.ids) != 0 || len(replayer.calls) != 0 {
				t.Fatalf("usage error touched dependencies: resolves=%d reads=%d posts=%d",
					resolves, len(reader.ids), len(replayer.calls))
			}
		})
	}
}

// TestReplayHelpListsSupportedFields help 的允许值与校验共用 projection 的 replay 字段表。
//
// 允许值只有一份定义：help 从字段表渲染，校验也从同一张表判断。两边分叉时 Agent 会按 help
// 传入一个被拒绝的字段（或者反过来以为一个可用字段不可用）。
func TestReplayHelpListsSupportedFields(t *testing.T) {
	r := runReplay(t, context.Background(), replayDeps(replayReader(t), &fakeComposer{}, Limits{}, nil), "--help")
	if r.code != 0 {
		t.Fatalf("exit = %d (%s)", r.code, r.stderr)
	}
	want := fieldList(projection.ReplaySupportedFields())
	if !strings.Contains(r.stdout, want) {
		t.Fatalf("help is missing allowed fields %q: %s", want, r.stdout)
	}
	if !strings.Contains(r.stdout, "--no-wait") || !strings.Contains(r.stdout, "--round") {
		t.Fatalf("help is missing options: %s", r.stdout)
	}
}

// TestReplayRoundTakesPriority 证明 --round 先于 ID/select/no-wait 校验。
func TestReplayRoundTakesPriority(t *testing.T) {
	reader := replayReader(t)
	replayer := &fakeComposer{result: sampleReplayResult()}
	resolves := 0
	r := runReplay(t, context.Background(), replayDeps(reader, replayer, Limits{}, &resolves),
		"a,b", "--round", "r1", "--no-wait", "--select", "summary")
	if r.code != protocol.ExitUsage {
		t.Fatalf("exit = %d (%s)", r.code, r.stderr)
	}
	failure := decodeErrorEnvelope(t, r.stderr)
	if failure.Error == nil || failure.Error.Code != CodeRoundUnsupported {
		t.Fatalf("error = %+v", failure.Error)
	}
	if resolves != 0 || len(reader.ids) != 0 || len(replayer.calls) != 0 {
		t.Fatal("--round touched dependencies")
	}

	// 即使没有 traffic-id 或位置参数过多，--round 仍然是第一个错误。
	for _, args := range [][]string{
		{"--round", "r1"},
		{"abc123", "extra", "--round", "r1"},
	} {
		r := runReplay(t, context.Background(), replayDeps(replayReader(t),
			&fakeComposer{result: sampleReplayResult()}, Limits{}, &resolves), args...)
		if r.code != protocol.ExitUsage {
			t.Fatalf("%v exit = %d (%s)", args, r.code, r.stderr)
		}
		failure := decodeErrorEnvelope(t, r.stderr)
		if failure.Error == nil || failure.Error.Code != CodeRoundUnsupported {
			t.Fatalf("%v error = %+v", args, failure.Error)
		}
	}
}

// TestReplayIntegrityRejections 覆盖每个完整性拒绝原因，并证明没有发出 POST。
func TestReplayIntegrityRejections(t *testing.T) {
	cases := []struct {
		name   string
		reason string
		mutate func(*capture.Capture)
	}{
		{name: "missing method", reason: replayReasonMethod, mutate: func(c *capture.Capture) { c.Method = nil }},
		{name: "invalid method", reason: replayReasonMethod, mutate: func(c *capture.Capture) { c.Method = stringPtr("GE T") }},
		{name: "missing url", reason: replayReasonURL, mutate: func(c *capture.Capture) { c.URL = nil }},
		{name: "non http url", reason: replayReasonURL, mutate: func(c *capture.Capture) { c.URL = stringPtr("ftp://example.test/a") }},
		{name: "relative url", reason: replayReasonURL, mutate: func(c *capture.Capture) { c.URL = stringPtr("/a") }},
		{
			name: "headers unavailable", reason: replayReasonHeaders,
			mutate: func(c *capture.Capture) {
				c.Request.Headers = capture.HeaderBlock{State: capture.HeaderUnavailable, Entries: []capture.HeaderEntry{}}
			},
		},
		{
			name: "headers truncated", reason: replayReasonHeaders,
			mutate: func(c *capture.Capture) { c.Request.Headers.Truncated = true },
		},
		{
			name: "header value injection", reason: replayReasonHeaders,
			mutate: func(c *capture.Capture) { c.Request.Headers.Entries[0].Value = "a\r\nX-Injected: 1" },
		},
		{
			name: "header name invalid", reason: replayReasonHeaders,
			mutate: func(c *capture.Capture) { c.Request.Headers.Entries[0].OriginalName = "bad name" },
		},
		{
			name: "content encoding", reason: replayReasonContentEncoded,
			mutate: func(c *capture.Capture) {
				c.Request.Headers.Entries = append(c.Request.Headers.Entries, capture.HeaderEntry{
					Name: "content-encoding", OriginalName: "Content-Encoding", Value: "gzip",
				})
			},
		},
		{
			name: "body truncated", reason: replayReasonBody,
			mutate: func(c *capture.Capture) {
				c.Request.Body = capture.Body{
					State: capture.BodyTruncated, Payload: &capture.BodyPayload{Bytes: []byte("a"), UTF8: true},
					StoredBytes: 1, TotalBytes: intPtr(2),
				}
			},
		},
		{
			name: "body invalid base64", reason: replayReasonBody,
			mutate: func(c *capture.Capture) {
				c.Request.Body = capture.Body{State: capture.BodyInvalidBase64}
			},
		},
		{
			name: "body unavailable", reason: replayReasonBody,
			mutate: func(c *capture.Capture) {
				c.Request.Body = capture.Body{State: capture.BodyUnavailable}
			},
		},
		{
			name: "available body length mismatch", reason: replayReasonBody,
			mutate: func(c *capture.Capture) {
				c.Request.Body.StoredBytes = 99
			},
		},
		{
			name: "available body missing total", reason: replayReasonBody,
			mutate: func(c *capture.Capture) {
				c.Request.Body.TotalBytes = nil
			},
		},
		{
			name: "absent body declares size", reason: replayReasonBody,
			mutate: func(c *capture.Capture) {
				c.Request.Body = capture.Body{State: capture.BodyAbsent, TotalBytes: intPtr(1)}
			},
		},
		{
			name: "empty body declares bytes", reason: replayReasonBody,
			mutate: func(c *capture.Capture) {
				c.Request.Body = capture.Body{
					State: capture.BodyEmpty, Payload: &capture.BodyPayload{Bytes: []byte{}, UTF8: true},
					StoredBytes: 1, TotalBytes: intPtr(1),
				}
			},
		},
		{
			name: "get with body", reason: replayReasonMethodBodyUnsupported,
			mutate: func(c *capture.Capture) { c.Method = stringPtr("GET") },
		},
		{
			name: "head with body", reason: replayReasonMethodBodyUnsupported,
			mutate: func(c *capture.Capture) { c.Method = stringPtr("HEAD") },
		},
		{
			name: "options with body", reason: replayReasonMethodBodyUnsupported,
			mutate: func(c *capture.Capture) { c.Method = stringPtr("OPTIONS") },
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			reader := replayReader(t)
			testCase.mutate(&reader.result.Capture)
			replayer := &fakeComposer{result: sampleReplayResult()}
			r := runReplay(t, context.Background(), replayDeps(reader, replayer, Limits{}, nil), "abc123")
			if r.code != protocol.ExitFailure {
				t.Fatalf("exit = %d (%s)", r.code, r.stderr)
			}
			failure := decodeErrorEnvelope(t, r.stderr)
			if failure.Error == nil || failure.Error.Code != source.CodeSourceIncomplete {
				t.Fatalf("error = %+v", failure.Error)
			}
			if failure.Error.Details["reason"] != testCase.reason {
				t.Fatalf("reason = %v, want %s", failure.Error.Details["reason"], testCase.reason)
			}
			if len(replayer.calls) != 0 {
				t.Fatalf("composer was called for an incomplete request: %+v", replayer.calls)
			}
			if reader.admits != 0 {
				t.Fatalf("integrity rejection still probed the session: admits=%d", reader.admits)
			}
		})
	}
}

// TestReplayReconstructsBodyStates 覆盖 available/empty/absent 三种可重放正文。
func TestReplayReconstructsBodyStates(t *testing.T) {
	cases := []struct {
		name      string
		mutate    func(*capture.Capture)
		wantState composer.BodyState
		wantBody  string
	}{
		{name: "available", wantState: composer.BodyBytes, wantBody: `{"user":"a"}`},
		{
			name: "empty",
			mutate: func(c *capture.Capture) {
				c.Request.Body = capture.Body{
					State: capture.BodyEmpty, Payload: &capture.BodyPayload{Bytes: []byte{}, UTF8: true},
					StoredBytes: 0, TotalBytes: intPtr(0),
				}
			},
			wantState: composer.BodyBytes,
		},
		{
			name: "absent",
			mutate: func(c *capture.Capture) {
				c.Request.Body = capture.Body{State: capture.BodyAbsent}
			},
			wantState: composer.BodyAbsent,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			reader := replayReader(t)
			if testCase.mutate != nil {
				testCase.mutate(&reader.result.Capture)
			}
			replayer := &fakeComposer{result: sampleReplayResult()}
			r := runReplay(t, context.Background(), replayDeps(reader, replayer, Limits{}, nil), "abc123")
			if r.code != protocol.ExitOK {
				t.Fatalf("replay: %+v", r)
			}
			if len(replayer.calls) != 1 {
				t.Fatalf("composer calls = %d", len(replayer.calls))
			}
			body := replayer.calls[0].Body
			if body.State != testCase.wantState || string(body.Bytes) != testCase.wantBody {
				t.Fatalf("body = %+v", body)
			}
		})
	}
}

// TestReplaySessionIdentityIsRechecked 覆盖发送前的同代复核。
func TestReplaySessionIdentityIsRechecked(t *testing.T) {
	cases := []struct {
		name string
		run  source.Run
	}{
		{name: "session changed", run: source.Run{SessionID: "33333333-3333-4333-8333-333333333333", Incarnation: "incarnation-1", Port: 8899}},
		{name: "incarnation changed", run: source.Run{SessionID: fixtureSessionID, Incarnation: "incarnation-2", Port: 8899}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			reader := replayReader(t)
			reader.admitRun = testCase.run
			replayer := &fakeComposer{result: sampleReplayResult()}
			r := runReplay(t, context.Background(), replayDeps(reader, replayer, Limits{}, nil), "abc123")
			if r.code != protocol.ExitFailure {
				t.Fatalf("exit = %d (%s)", r.code, r.stderr)
			}
			failure := decodeErrorEnvelope(t, r.stderr)
			if failure.Error == nil || failure.Error.Code != source.CodeSessionChanged {
				t.Fatalf("error = %+v", failure.Error)
			}
			if len(replayer.calls) != 0 {
				t.Fatal("replay was dispatched after the source changed")
			}
		})
	}
}

// TestReplayPropagatesReadAndAdmissionFailures 覆盖读取与发送前准入的既有错误码透传。
func TestReplayPropagatesReadAndAdmissionFailures(t *testing.T) {
	notRunning := protocol.NewError(protocol.CategoryOperational, source.CodeSessionNotRunning,
		"Traffic replay requires a running Session", nil)
	notFound := protocol.NewError(protocol.CategoryOperational, source.CodeTrafficNotFound,
		"Traffic record was not found", nil)
	unhealthy := protocol.NewError(protocol.CategoryOperational, "SESSION_RUNNING_UNHEALTHY",
		"Session identity is not healthy", nil)
	cases := []struct {
		name     string
		readErr  error
		admitErr error
		wantCode string
	}{
		{name: "not running", readErr: notRunning, wantCode: source.CodeSessionNotRunning},
		{name: "not found", readErr: notFound, wantCode: source.CodeTrafficNotFound},
		{name: "unhealthy admission", admitErr: unhealthy, wantCode: "SESSION_RUNNING_UNHEALTHY"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			reader := replayReader(t)
			reader.readErr = testCase.readErr
			reader.admitErr = testCase.admitErr
			replayer := &fakeComposer{result: sampleReplayResult()}
			r := runReplay(t, context.Background(), replayDeps(reader, replayer, Limits{}, nil), "abc123")
			if r.code != protocol.ExitFailure {
				t.Fatalf("exit = %d (%s)", r.code, r.stderr)
			}
			failure := decodeErrorEnvelope(t, r.stderr)
			if failure.Error == nil || failure.Error.Code != testCase.wantCode {
				t.Fatalf("error = %+v", failure.Error)
			}
			if len(replayer.calls) != 0 {
				t.Fatal("replay was dispatched despite the failure")
			}
		})
	}
}

// TestReplayCancelBeforeDispatch 证明 POST 之前的取消是 CLI_COMMAND_CANCELLED 且没有 POST。
func TestReplayCancelBeforeDispatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	reader := replayReader(t)
	reader.afterRead = cancel
	replayer := &fakeComposer{result: sampleReplayResult()}
	r := runReplay(t, ctx, replayDeps(reader, replayer, Limits{}, nil), "abc123")
	if r.code != protocol.ExitFailure {
		t.Fatalf("exit = %d (%s)", r.code, r.stderr)
	}
	failure := decodeErrorEnvelope(t, r.stderr)
	if failure.Error == nil || failure.Error.Code != protocol.CodeCancelled {
		t.Fatalf("error = %+v", failure.Error)
	}
	if len(replayer.calls) != 0 || reader.admits != 0 {
		t.Fatalf("cancel before dispatch still reached the network: posts=%d admits=%d",
			len(replayer.calls), reader.admits)
	}
}

// TestReplayCancelDuringAdmissionMapsToCancelled 证明发送前准入期间的取消仍是 CLI_COMMAND_CANCELLED。
func TestReplayCancelDuringAdmissionMapsToCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	reader := replayReader(t)
	reader.onAdmit = cancel
	reader.admitErr = protocol.NewError(protocol.CategoryOperational, "SESSION_RUNNING_UNHEALTHY",
		"health probe lost its context", nil)
	replayer := &fakeComposer{result: sampleReplayResult()}
	r := runReplay(t, ctx, replayDeps(reader, replayer, Limits{}, nil), "abc123")
	if r.code != protocol.ExitFailure {
		t.Fatalf("exit = %d (%s)", r.code, r.stderr)
	}
	failure := decodeErrorEnvelope(t, r.stderr)
	if failure.Error == nil || failure.Error.Code != protocol.CodeCancelled {
		t.Fatalf("error = %+v", failure.Error)
	}
	if len(replayer.calls) != 0 {
		t.Fatal("cancel during admission still dispatched the replay")
	}
}

// TestReplayEffectUnknownAfterDispatch 证明 POST 之后的失败不会被写成成功或取消。
func TestReplayEffectUnknownAfterDispatch(t *testing.T) {
	cases := []struct {
		name   string
		reason composer.Reason
	}{
		{name: "timeout", reason: composer.ReasonRequestTimeout},
		{name: "transport", reason: composer.ReasonRequestFailed},
		{name: "http error", reason: composer.ReasonHTTPError},
		{name: "unparsable response", reason: composer.ReasonResponseInvalid},
		{name: "cancelled after dispatch", reason: composer.ReasonCancelled},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			reader := replayReader(t)
			replayer := &fakeComposer{err: composer.NewError(testCase.reason, "$")}
			r := runReplay(t, context.Background(), replayDeps(reader, replayer, Limits{}, nil), "abc123")
			if r.code != protocol.ExitFailure {
				t.Fatalf("exit = %d (%s)", r.code, r.stderr)
			}
			failure := decodeErrorEnvelope(t, r.stderr)
			if failure.Error == nil || failure.Error.Code != CodeReplayEffectUnknown {
				t.Fatalf("error = %+v", failure.Error)
			}
			if failure.Error.Details["recoveryRequired"] != true {
				t.Fatalf("details = %+v", failure.Error.Details)
			}
			if failure.Error.Details["reason"] != string(testCase.reason) {
				t.Fatalf("reason = %v", failure.Error.Details["reason"])
			}
			if len(failure.Hints) != 1 || failure.Hints[0].Code != CodeReplayEffectUnknown {
				t.Fatalf("hints = %+v", failure.Hints)
			}
			if strings.Contains(r.stdout, `"ok":true`) {
				t.Fatalf("effect-unknown reported success: %s", r.stdout)
			}
			if len(replayer.calls) != 1 {
				t.Fatalf("composer calls = %d (no automatic retry expected)", len(replayer.calls))
			}
		})
	}
}

// TestReplayAdapterLimitAndInternalFailures 覆盖适配器限制与内部拒绝对应的错误码。
func TestReplayAdapterLimitAndInternalFailures(t *testing.T) {
	cases := []struct {
		name         string
		reason       composer.Reason
		code         string
		category     protocol.Category
		recoverySeen bool
	}{
		{
			name: "adapter limit", reason: composer.ReasonAdapterLimitExceeded,
			code: CodeAdapterLimitExceeded, category: protocol.CategoryOperational,
		},
		{
			name: "request invalid", reason: composer.ReasonRequestInvalid,
			code: protocol.CodeInternal, category: protocol.CategoryInternal,
		},
		{
			name: "configuration invalid", reason: composer.ReasonConfigurationInvalid,
			code: protocol.CodeInternal, category: protocol.CategoryInternal,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			reader := replayReader(t)
			replayer := &fakeComposer{err: composer.NewError(testCase.reason, "$.res")}
			r := runReplay(t, context.Background(), replayDeps(reader, replayer, Limits{}, nil), "abc123")
			if r.code != protocol.ExitFailure {
				t.Fatalf("exit = %d (%s)", r.code, r.stderr)
			}
			failure := decodeErrorEnvelope(t, r.stderr)
			if failure.Error == nil || failure.Error.Code != testCase.code {
				t.Fatalf("error = %+v", failure.Error)
			}
			if failure.Error.Category != testCase.category {
				t.Fatalf("category = %s", failure.Error.Category)
			}
			if failure.Error.Details["reason"] != string(testCase.reason) ||
				failure.Error.Details["path"] != "$.res" {
				t.Fatalf("details = %+v", failure.Error.Details)
			}
			if _, present := failure.Error.Details["recoveryRequired"]; present {
				t.Fatalf("non-effect failure required recovery: %+v", failure.Error.Details)
			}
		})
	}
}

// TestReplayResponseWarnings 覆盖响应 headers/body 与投影的截断 warning。
func TestReplayResponseWarnings(t *testing.T) {
	reader := replayReader(t)
	truncated := availableMessage("prefix")
	truncated.Headers.Truncated = true
	truncated.Body = capture.Body{
		State: capture.BodyTruncated, Payload: &capture.BodyPayload{Bytes: []byte("prefix"), UTF8: true},
		StoredBytes: 6,
	}
	replayer := &fakeComposer{result: composer.Result{
		Mode: composer.ModeWait, StatusCode: 200, Response: truncated,
	}}
	r := runReplay(t, context.Background(), replayDeps(reader, replayer, Limits{}, nil), "abc123")
	if r.code != protocol.ExitOK {
		t.Fatalf("replay: %+v", r)
	}
	envelope := decodeReplay(t, r.stdout)
	codes := make([]string, 0, len(envelope.Warnings))
	for _, warning := range envelope.Warnings {
		codes = append(codes, warning.Code)
		if warning.Details["countScope"] != replayCountScope {
			t.Fatalf("warning scope = %+v", warning)
		}
	}
	if !containsString(codes, "TRAFFIC_HEADERS_TRUNCATED") || !containsString(codes, "TRAFFIC_BODY_TRUNCATED") {
		t.Fatalf("warnings = %v", codes)
	}
}

// TestReplayProjectionLimitOmitsResponse 覆盖单 item 超预算时只省略 response。
func TestReplayProjectionLimitOmitsResponse(t *testing.T) {
	reader := replayReader(t)
	big := availableMessage(strings.Repeat("x", 4096))
	replayer := &fakeComposer{result: composer.Result{Mode: composer.ModeWait, StatusCode: 200, Response: big}}
	limits := Limits{ReplayItemBytes: 200}
	r := runReplay(t, context.Background(), replayDeps(reader, replayer, limits, nil), "abc123")
	if r.code != protocol.ExitOK {
		t.Fatalf("replay: %+v", r)
	}
	envelope := decodeReplay(t, r.stdout)
	data := envelope.Data
	if data.Response != nil {
		t.Fatalf("response was not omitted: %+v", data.Response)
	}
	if data.Mode != "wait" || !data.Dispatched || data.Request == nil || data.StatusCode == nil {
		t.Fatalf("effect facts were lost: %+v", data)
	}
	found := false
	for _, warning := range envelope.Warnings {
		if warning.Code == "TRAFFIC_PROJECTION_TRUNCATED" {
			found = true
			if warning.Details["affectedCount"] != float64(1) && warning.Details["affectedCount"] != 1 {
				t.Fatalf("warning = %+v", warning)
			}
		}
	}
	if !found {
		t.Fatalf("warnings = %+v", envelope.Warnings)
	}
}

// TestReplayTextOutput 覆盖 text 渲染的稳定行顺序。
func TestReplayTextOutput(t *testing.T) {
	reader := replayReader(t)
	replayer := &fakeComposer{result: sampleReplayResult()}
	r := runReplay(t, context.Background(), replayDeps(reader, replayer, Limits{}, nil),
		"abc123", "--format", "text")
	if r.code != protocol.ExitOK {
		t.Fatalf("replay: %+v", r)
	}
	for _, want := range []string{
		"Replay: wait",
		"Dispatched: true",
		"Source traffic: abc123",
		"Source: whistle-cache " + sampleSource().SessionID + " " + sampleSource().SourceEpoch,
		"Request: POST https://example.test/login",
		"Status: 202",
		"response:",
	} {
		if !strings.Contains(r.stdout, want) {
			t.Fatalf("text output missing %q:\n%s", want, r.stdout)
		}
	}

	noWait := runReplay(t, context.Background(), replayDeps(replayReader(t),
		&fakeComposer{result: composer.Result{Mode: composer.ModeNoWait}}, Limits{}, nil),
		"abc123", "--no-wait", "--format", "text")
	if noWait.code != protocol.ExitOK {
		t.Fatalf("no-wait replay: %+v", noWait)
	}
	for _, want := range []string{"Replay: no-wait", "Dispatched: true", "Source traffic: abc123"} {
		if !strings.Contains(noWait.stdout, want) {
			t.Fatalf("text output missing %q:\n%s", want, noWait.stdout)
		}
	}
	if strings.Contains(noWait.stdout, "Status:") {
		t.Fatalf("no-wait text leaked a status:\n%s", noWait.stdout)
	}
}

// containsString 判断切片是否包含某值。
func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
