package traffic

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/projection"
	"w2x/internal/traffic/source"
)

// fakeReader 记录 detail/replay 的读取输入并返回可编程结果。
type fakeReader struct {
	readErr error
	result  source.ReadResult
	ids     []string
	// admitRun/admitErr 是 replay 发送前准入的返回值；零值 Run 表示用 sampleRun()。
	admitRun  source.Run
	admitErr  error
	admits    int
	afterRead func()
	onAdmit   func()
}

// Read 实现 Reader。
func (f *fakeReader) Read(_ context.Context, trafficID string) (source.ReadResult, error) {
	f.ids = append(f.ids, trafficID)
	if f.afterRead != nil {
		f.afterRead()
	}
	return f.result, f.readErr
}

// Admit 实现 Reader：replay 在发送前调用它复核 Session 身份。
func (f *fakeReader) Admit(context.Context) (source.Run, error) {
	f.admits++
	if f.onAdmit != nil {
		f.onAdmit()
	}
	if f.admitErr != nil {
		return source.Run{}, f.admitErr
	}
	if f.admitRun.SessionID == "" {
		return sampleRun(), nil
	}
	return f.admitRun, nil
}

// sampleRun 返回与 sampleSource 同一代的运行快照。
func sampleRun() source.Run {
	return source.Run{
		SessionID:   "11111111-1111-4111-8111-111111111111",
		Incarnation: "incarnation-1",
		Port:        8899,
	}
}

// Scan 实现 Reader；detail 用例不会走扫描路径，被调用说明装配接错了。
func (f *fakeReader) Scan(context.Context, source.ScanOptions) (source.ScanResult, error) {
	return source.ScanResult{}, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
		"detail test reader does not support scanning", nil)
}

// detailDeps 返回注入固定 reader 的命令依赖；resolves 记录依赖解析次数。
func detailDeps(reader Reader, resolves *int) Deps {
	return Deps{Resolve: func(context.Context) (Reader, error) {
		*resolves++
		return reader, nil
	}}
}

// runDetail 执行一次 `traffic detail` 调用（复用 traffic_test.go 的 CLI 运行与注册面 helper）。
func runDetail(t *testing.T, deps Deps, args ...string) (int, string, string) {
	t.Helper()
	result := run(t, context.Background(), specFor(deps), args...)
	return result.code, result.stdout, result.stderr
}

// detailEnvelope 是 detail 的 JSON envelope 投影。
type detailEnvelope struct {
	OK       bool                `json:"ok"`
	Data     detailData          `json:"data"`
	Error    *protocol.Error     `json:"error"`
	Warnings []protocol.Warning  `json:"warnings"`
	Hints    []protocol.Hint     `json:"hints"`
	Command  protocol.Descriptor `json:"command"`
}

// detailData 是 detail data 的可断言字段集合。
type detailData struct {
	TrafficID string `json:"trafficId"`
	Source    struct {
		Kind        string `json:"kind"`
		SessionID   string `json:"sessionId"`
		SourceEpoch string `json:"sourceEpoch"`
	} `json:"source"`
	State        string          `json:"state"`
	Completeness completenessDTO `json:"completeness"`
	Metadata     []struct {
		Field  string `json:"field"`
		Reason string `json:"reason"`
	} `json:"metadataIssues"`
	Selected map[string]json.RawMessage `json:"selected"`
}

// completenessDTO 是完整性事实的 JSON 形状。
type completenessDTO struct {
	Complete bool     `json:"complete"`
	Reasons  []string `json:"reasons"`
}

// decodeDetail 解析成功 envelope。
func decodeDetail(t *testing.T, stdout string) detailEnvelope {
	t.Helper()
	var value detailEnvelope
	if err := json.Unmarshal([]byte(stdout), &value); err != nil {
		t.Fatalf("decode detail envelope: %v (%s)", err, stdout)
	}
	return value
}

// decodeErrorEnvelope 解析失败 envelope。
func decodeErrorEnvelope(t *testing.T, stderr string) detailEnvelope {
	t.Helper()
	var value detailEnvelope
	if err := json.Unmarshal([]byte(stderr), &value); err != nil {
		t.Fatalf("decode error envelope: %v (%s)", err, stderr)
	}
	return value
}

// stringPtr 返回字符串指针。
func stringPtr(value string) *string { return &value }

// intPtr 返回整数指针。
func intPtr(value int) *int { return &value }

// sampleSource 返回一次读取的 source DTO。
func sampleSource() source.Source {
	return source.Source{
		Kind:          source.KindWhistleCache,
		SessionID:     "11111111-1111-4111-8111-111111111111",
		SourceEpoch:   "incarnation-1",
		ReadStartedAt: "2026-11-04T00:00:02.000Z",
		ReadEndedAt:   "2026-11-04T00:00:02.100Z",
		Coverage: source.Coverage{
			Scope:       source.ScopeRetainedCache,
			Continuity:  source.ContinuityUnknown,
			ReasonCodes: []string{source.ReasonNoEvictionLedger},
		},
	}
}

// availableMessage 构造一侧完整可用的 headers 与正文。
func availableMessage(body string) capture.Message {
	return capture.Message{
		Headers: capture.HeaderBlock{
			State: capture.HeaderAvailable,
			Entries: []capture.HeaderEntry{
				{Name: "content-type", OriginalName: "Content-Type", Value: "application/json"},
			},
		},
		Trailers:    capture.HeaderBlock{State: capture.HeaderAvailable, Entries: []capture.HeaderEntry{}},
		Body:        capture.Body{State: capture.BodyAvailable, Payload: &capture.BodyPayload{Bytes: []byte(body), UTF8: true}, StoredBytes: len(body), TotalBytes: intPtr(len(body))},
		ContentType: stringPtr("application/json"),
	}
}

// completeCapture 构造一条完整、已结束的 capture。
func completeCapture() capture.Capture {
	response := availableMessage(`{"ok":true}`)
	return capture.Capture{
		TrafficID: "abc123",
		URL:       stringPtr("https://example.test/login"),
		Domain:    stringPtr("example.test"),
		ClientIP:  stringPtr("192.0.2.10"),
		Method:    stringPtr("POST"),
		Status:    intPtr(200),
		Protocol:  stringPtr("HTTP/1.1"),
		StartedAt: "2026-11-04T00:00:01.000Z",
		EndedAt:   stringPtr("2026-11-04T00:00:01.100Z"),
		Timing:    []capture.TimingEntry{{Name: "request", DurationMs: 12}},
		State:     capture.StateComplete,
		Request:   availableMessage(`{"user":"a"}`),
		Response:  &response,
		MatchedRules: []capture.MatchedRule{{
			Operator: "statusCode", Scope: capture.ScopeSession,
			Pattern: stringPtr("statusCode://418"), Raw: stringPtr("* statusCode://418"),
		}},
		Completeness: capture.FreezeCompleteness(true, nil),
	}
}

// TestDetailModuleShape 固定命令身份与注册面。
func TestDetailModuleShape(t *testing.T) {
	module := DetailModule(Deps{Resolve: func(context.Context) (Reader, error) { return nil, nil }})
	if strings.Join(module.Path, " ") != "traffic detail" {
		t.Fatalf("path = %v", module.Path)
	}
	if module.Descriptor.ID != "traffic.detail" || module.Descriptor.DataVersion != 2 {
		t.Fatalf("descriptor = %+v", module.Descriptor)
	}
	if module.MaxItemBytes != detailJSONBytes || detailJSONBytes <= projection.DefaultItemBytes {
		t.Fatalf("maxItemBytes = %d", module.MaxItemBytes)
	}
}

// TestDetailDefaultProjection 默认投影包含 summary/timing/req.headers/res.headers/rules，且不含正文。
func TestDetailDefaultProjection(t *testing.T) {
	reader := &fakeReader{result: source.ReadResult{Capture: completeCapture(), Source: sampleSource()}}
	resolves := 0
	code, stdout, stderr := runDetail(t, detailDeps(reader, &resolves), "traffic", "detail", "abc123")
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr)
	}
	value := decodeDetail(t, stdout)
	if !value.OK || value.Command.ID != "traffic.detail" || value.Command.DataVersion != 2 {
		t.Fatalf("envelope = %+v", value)
	}
	if value.Data.TrafficID != "abc123" || value.Data.State != "complete" ||
		!value.Data.Completeness.Complete || len(value.Data.Completeness.Reasons) != 0 {
		t.Fatalf("data = %+v", value.Data)
	}
	if value.Data.Source.Kind != "whistle-cache" || value.Data.Source.SourceEpoch != "incarnation-1" {
		t.Fatalf("source = %+v", value.Data.Source)
	}
	if len(reader.ids) != 1 || reader.ids[0] != "abc123" {
		t.Fatalf("read ids = %v", reader.ids)
	}
	for _, field := range []string{"summary", "timing", "request", "response", "matchedRules"} {
		if _, ok := value.Data.Selected[field]; !ok {
			t.Fatalf("selected is missing %q: %s", field, stdout)
		}
	}
	for _, field := range []string{"url"} {
		if _, ok := value.Data.Selected[field]; ok {
			t.Fatalf("default projection unexpectedly selected %q", field)
		}
	}
	var request map[string]json.RawMessage
	if err := json.Unmarshal(value.Data.Selected["request"], &request); err != nil {
		t.Fatalf("decode request projection: %v", err)
	}
	if _, ok := request["headers"]; !ok {
		t.Fatalf("request projection = %v", request)
	}
	if _, ok := request["body"]; ok {
		t.Fatalf("default projection leaked the request body: %s", stdout)
	}
	var response map[string]json.RawMessage
	if err := json.Unmarshal(value.Data.Selected["response"], &response); err != nil {
		t.Fatalf("decode response projection: %v", err)
	}
	if _, ok := response["body"]; ok {
		t.Fatalf("default projection leaked the response body: %s", stdout)
	}
	var rules []capture.MatchedRule
	if err := json.Unmarshal(value.Data.Selected["matchedRules"], &rules); err != nil {
		t.Fatalf("decode matchedRules: %v", err)
	}
	if len(rules) != 1 || rules[0].Scope != capture.ScopeSession {
		t.Fatalf("matchedRules = %+v", rules)
	}
}

// TestDetailSelectReplacesDefault 显式 --select 完全替换默认预设并保持顺序去重。
func TestDetailSelectReplacesDefault(t *testing.T) {
	reader := &fakeReader{result: source.ReadResult{Capture: completeCapture(), Source: sampleSource()}}
	resolves := 0
	code, stdout, stderr := runDetail(t, detailDeps(reader, &resolves), "traffic", "detail", "abc123",
		"--select", "res.body", "--select", "summary", "--select", "res.body")
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr)
	}
	value := decodeDetail(t, stdout)
	if len(value.Data.Selected) != 2 {
		t.Fatalf("selected = %v", value.Data.Selected)
	}
	if _, ok := value.Data.Selected["summary"]; !ok {
		t.Fatalf("selected is missing summary: %s", stdout)
	}
	response, ok := value.Data.Selected["response"]
	if !ok {
		t.Fatalf("selected is missing response: %s", stdout)
	}
	var responseFields map[string]json.RawMessage
	if err := json.Unmarshal(response, &responseFields); err != nil {
		t.Fatalf("decode response projection: %v", err)
	}
	if _, ok := responseFields["body"]; !ok {
		t.Fatalf("response projection = %v", responseFields)
	}
	if _, ok := responseFields["headers"]; ok {
		t.Fatalf("selecting res.body must not return headers: %v", responseFields)
	}
	var body projection.Body
	if err := json.Unmarshal(responseFields["body"], &body); err != nil {
		t.Fatalf("decode body projection: %v", err)
	}
	if body.State != capture.BodyAvailable || body.Encoding == nil || *body.Encoding != projection.EncodingUTF8 ||
		body.Data == nil || *body.Data != `{"ok":true}` {
		t.Fatalf("body = %+v", body)
	}
}

// TestDetailInvalidID 校验 traffic-id 形状，且不触碰依赖解析。
func TestDetailInvalidID(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{name: "empty", args: []string{"traffic", "detail", ""}},
		{name: "leading-dash", args: []string{"traffic", "detail", "--", "-1"}},
		{name: "comma", args: []string{"traffic", "detail", "a,b"}},
		{name: "control", args: []string{"traffic", "detail", "a\x01b"}},
		{name: "size-limit", args: []string{"traffic", "detail", strings.Repeat("a", source.MaxTrafficIDBytes+1)}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			reader := &fakeReader{result: source.ReadResult{Capture: completeCapture(), Source: sampleSource()}}
			resolves := 0
			code, _, stderr := runDetail(t, detailDeps(reader, &resolves), testCase.args...)
			if code != protocol.ExitUsage {
				t.Fatalf("exit=%d stderr=%s", code, stderr)
			}
			value := decodeErrorEnvelope(t, stderr)
			if value.Error == nil || value.Error.Code != protocol.CodeArgumentInvalid ||
				value.Error.Category != protocol.CategoryUsage {
				t.Fatalf("error = %+v", value.Error)
			}
			if resolves != 0 || len(reader.ids) != 0 {
				t.Fatalf("resolves=%d reads=%v", resolves, reader.ids)
			}
		})
	}
}

// TestDetailSelectValidatedBeforeRead 未知投影字段在准入之前报 usage 错误。
func TestDetailSelectValidatedBeforeRead(t *testing.T) {
	reader := &fakeReader{result: source.ReadResult{Capture: completeCapture(), Source: sampleSource()}}
	resolves := 0
	code, _, stderr := runDetail(t, detailDeps(reader, &resolves), "traffic", "detail", "abc123",
		"--select", "req.raw")
	if code != protocol.ExitUsage {
		t.Fatalf("exit=%d stderr=%s", code, stderr)
	}
	value := decodeErrorEnvelope(t, stderr)
	if value.Error == nil || value.Error.Code != projection.CodeProjectionFieldUnknown ||
		value.Error.Category != protocol.CategoryUsage {
		t.Fatalf("error = %+v", value.Error)
	}
	if resolves != 0 || len(reader.ids) != 0 {
		t.Fatalf("resolves=%d reads=%v", resolves, reader.ids)
	}
}

// TestDetailRoundRejectedFirst --round 一出现就报 TRAFFIC_ROUND_UNSUPPORTED，且先于 ID/select 校验。
func TestDetailRoundRejectedFirst(t *testing.T) {
	cases := [][]string{
		{"traffic", "detail", "abc123", "--round", "11111111-1111-4111-8111-111111111111"},
		// 非法 ID 与非法 select 都不能盖过 --round 的优先级。
		{"traffic", "detail", "a,b", "--select", "req.raw", "--round", ""},
		// 位置参数个数错误同样不能盖过 --round：否则 envelope 会退化成没有命令身份的
		// CLI_ARGUMENT_INVALID。
		{"traffic", "detail", "--round", "r1"},
		{"traffic", "detail", "abc123", "extra", "--round", "r1"},
	}
	for _, args := range cases {
		reader := &fakeReader{result: source.ReadResult{Capture: completeCapture(), Source: sampleSource()}}
		resolves := 0
		code, _, stderr := runDetail(t, detailDeps(reader, &resolves), args...)
		if code != protocol.ExitUsage {
			t.Fatalf("%v exit=%d stderr=%s", args, code, stderr)
		}
		value := decodeErrorEnvelope(t, stderr)
		if value.Error == nil || value.Error.Code != CodeRoundUnsupported ||
			value.Error.Category != protocol.CategoryUsage || value.Error.Details["option"] != "--round" {
			t.Fatalf("%v error = %+v", args, value.Error)
		}
		if value.Command.ID != "traffic.detail" {
			t.Fatalf("%v command = %+v", args, value.Command)
		}
		if len(value.Hints) != 1 || value.Hints[0].Kind != protocol.HintDiagnostic {
			t.Fatalf("%v hints = %+v", args, value.Hints)
		}
		if resolves != 0 || len(reader.ids) != 0 {
			t.Fatalf("%v resolves=%d reads=%v", args, resolves, reader.ids)
		}
	}
}

// TestDetailReadFailures 直接透传源层的稳定错误码与退出码。
func TestDetailReadFailures(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantExit   int
		wantCode   string
		wantDetail string
	}{
		{
			name: "not-found", wantExit: protocol.ExitFailure, wantCode: source.CodeTrafficNotFound,
			err: protocol.NewError(protocol.CategoryOperational, source.CodeTrafficNotFound,
				"Traffic record was not found in the Whistle cache",
				protocol.Object{"trafficId": "abc123"}), wantDetail: "abc123",
		},
		{
			name: "source-changed", wantExit: protocol.ExitFailure, wantCode: source.CodeSessionChanged,
			err: protocol.NewError(protocol.CategoryOperational, source.CodeSessionChanged,
				"Session was restarted while traffic was being read",
				protocol.Object{"sessionId": "s", "sourceEpoch": "e"}),
		},
		{
			name: "not-running", wantExit: protocol.ExitFailure, wantCode: source.CodeSessionNotRunning,
			err: protocol.NewError(protocol.CategoryOperational, source.CodeSessionNotRunning,
				"Traffic queries require a running Session", protocol.Object{"sessionId": "s"}),
		},
		{
			name: "incomplete-record", wantExit: protocol.ExitFailure, wantCode: source.CodeSourceIncomplete,
			err: protocol.NewError(protocol.CategoryOperational, source.CodeSourceIncomplete,
				"Traffic record does not carry enough facts to be used",
				protocol.Object{"trafficId": "abc123", "reason": "record-unusable", "path": "$.startTime"}),
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			reader := &fakeReader{readErr: testCase.err}
			resolves := 0
			code, _, stderr := runDetail(t, detailDeps(reader, &resolves), "traffic", "detail", "abc123")
			if code != testCase.wantExit {
				t.Fatalf("exit=%d stderr=%s", code, stderr)
			}
			value := decodeErrorEnvelope(t, stderr)
			if value.Error == nil || value.Error.Code != testCase.wantCode {
				t.Fatalf("error = %+v", value.Error)
			}
			if testCase.wantDetail != "" && value.Error.Details["trafficId"] != testCase.wantDetail {
				t.Fatalf("details = %+v", value.Error.Details)
			}
		})
	}
}

// TestDetailDependencyFailureInsideHandler 依赖解析失败也要保持稳定错误。
func TestDetailDependencyFailureInsideHandler(t *testing.T) {
	deps := Deps{Resolve: func(context.Context) (Reader, error) {
		return nil, protocol.NewError(protocol.CategoryOperational, session.CodeTargetRequired,
			"Session target is required", nil)
	}}
	code, _, stderr := runDetail(t, deps, "traffic", "detail", "abc123")
	if code != protocol.ExitFailure {
		t.Fatalf("exit=%d stderr=%s", code, stderr)
	}
	value := decodeErrorEnvelope(t, stderr)
	if value.Error == nil || value.Error.Code != session.CodeTargetRequired {
		t.Fatalf("error = %+v", value.Error)
	}
}

// TestDetailInFlightReturnsFacts 在途请求返回已有事实与 completeness，不伪造业务失败。
func TestDetailInFlightReturnsFacts(t *testing.T) {
	inFlight := completeCapture()
	inFlight.EndedAt = nil
	inFlight.State = capture.StateInFlight
	inFlight.Completeness = capture.FreezeCompleteness(false, nil)
	inFlight.Response = nil
	reader := &fakeReader{result: source.ReadResult{Capture: inFlight, Source: sampleSource()}}
	resolves := 0
	code, stdout, stderr := runDetail(t, detailDeps(reader, &resolves), "traffic", "detail", "abc123",
		"--select", "summary", "--select", "res.headers")
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr)
	}
	value := decodeDetail(t, stdout)
	if value.Data.State != "in-flight" || value.Data.Completeness.Complete ||
		value.Data.Completeness.Reasons == nil || len(value.Data.Completeness.Reasons) != 0 {
		t.Fatalf("data = %+v", value.Data)
	}
	// 用户显式要求 res.headers 时返回 unavailable 事实，而不是省略字段。
	var response map[string]json.RawMessage
	if err := json.Unmarshal(value.Data.Selected["response"], &response); err != nil {
		t.Fatalf("decode response projection: %v", err)
	}
	var headers projection.Headers
	if err := json.Unmarshal(response["headers"], &headers); err != nil {
		t.Fatalf("decode headers projection: %v", err)
	}
	if headers.Headers.State != capture.HeaderUnavailable || headers.Trailers.State != capture.HeaderUnavailable {
		t.Fatalf("headers = %+v", headers)
	}
}

// TestDetailMetadataIssuesAndWarning metadata 归因不受 --select 影响，并聚合为 warning。
func TestDetailMetadataIssuesAndWarning(t *testing.T) {
	record := completeCapture()
	record.State = capture.StateIncomplete
	record.MetadataIssues = []capture.MetadataIssue{{Field: capture.IssueFieldEndTime, Reason: capture.IssueInvalidValue}}
	record.Completeness = capture.FreezeCompleteness(false, []capture.Reason{capture.ReasonMetadataMissing})
	reader := &fakeReader{result: source.ReadResult{Capture: record, Source: sampleSource()}}
	resolves := 0
	code, stdout, stderr := runDetail(t, detailDeps(reader, &resolves), "traffic", "detail", "abc123",
		"--select", "summary")
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr)
	}
	value := decodeDetail(t, stdout)
	if len(value.Data.Metadata) != 1 || value.Data.Metadata[0].Field != string(capture.IssueFieldEndTime) {
		t.Fatalf("metadataIssues = %+v", value.Data.Metadata)
	}
	found := false
	for _, warning := range value.Warnings {
		if warning.Code == "TRAFFIC_METADATA_TRUNCATED" {
			found = true
			if warning.Details["countScope"] != "detail-item" || warning.Details["affectedCount"] != float64(1) {
				t.Fatalf("warning = %+v", warning)
			}
		}
	}
	if !found {
		t.Fatalf("warnings = %+v", value.Warnings)
	}
}

// TestDetailProjectionLimit 单 item 超过 16 MiB 时降级为最小身份项并报告 warning。
func TestDetailProjectionLimit(t *testing.T) {
	record := completeCapture()
	large := strings.Repeat("a", 10*1024*1024)
	record.Request = availableMessage(large)
	record.Response = nil
	response := availableMessage(large)
	record.Response = &response
	reader := &fakeReader{result: source.ReadResult{Capture: record, Source: sampleSource()}}
	resolves := 0
	code, stdout, stderr := runDetail(t, detailDeps(reader, &resolves), "traffic", "detail", "abc123",
		"--select", "req.body", "--select", "res.body")
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr)
	}
	value := decodeDetail(t, stdout)
	if len(value.Data.Selected) != 0 {
		t.Fatalf("degraded selected = %v", value.Data.Selected)
	}
	if value.Data.TrafficID != "abc123" || value.Data.Source.Kind != "whistle-cache" {
		t.Fatalf("degraded data = %+v", value.Data)
	}
	if !containsReason(value.Data.Completeness.Reasons, string(capture.ReasonProjectionLimit)) {
		t.Fatalf("reasons = %v", value.Data.Completeness.Reasons)
	}
	found := false
	for _, warning := range value.Warnings {
		if warning.Code == "TRAFFIC_PROJECTION_TRUNCATED" {
			found = true
			if warning.Details["countScope"] != "detail-item" || warning.Details["affectedCount"] != float64(1) {
				t.Fatalf("warning = %+v", warning)
			}
		}
	}
	if !found {
		t.Fatalf("warnings = %+v", value.Warnings)
	}
}

// containsReason 判断完整性 reason 是否存在。
func containsReason(reasons []string, want string) bool {
	for _, reason := range reasons {
		if reason == want {
			return true
		}
	}
	return false
}

// TestDetailFormats 覆盖 JSON（默认）、text 与 unary 拒绝 NDJSON。
func TestDetailFormats(t *testing.T) {
	reader := &fakeReader{result: source.ReadResult{Capture: completeCapture(), Source: sampleSource()}}
	resolves := 0
	deps := detailDeps(reader, &resolves)

	code, stdout, stderr := runDetail(t, deps, "traffic", "detail", "abc123", "--format", "text")
	if code != 0 {
		t.Fatalf("text exit=%d stderr=%s", code, stderr)
	}
	for _, want := range []string{
		"Traffic: abc123",
		"State: complete",
		"summary:",
		"matchedRules:",
		"Source: whistle-cache",
		"Completeness: complete",
	} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("text output is missing %q: %s", want, stdout)
		}
	}
	if strings.Contains(stdout, `"body"`) {
		t.Fatalf("default text projection leaked a body: %s", stdout)
	}

	code, stdout, stderr = runDetail(t, deps, "traffic", "detail", "abc123", "--format", "ndjson")
	if code != protocol.ExitUsage {
		t.Fatalf("ndjson exit=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	value := decodeErrorEnvelope(t, stderr)
	if value.Error == nil || value.Error.Code != protocol.CodeFormatUnsupported {
		t.Fatalf("ndjson error = %+v", value.Error)
	}
}

// TestDetailHelpDoesNotResolve help 不构造依赖、不读取 Session。
func TestDetailHelpDoesNotResolve(t *testing.T) {
	resolves := 0
	code, stdout, stderr := runDetail(t, detailDeps(nil, &resolves), "traffic", "detail", "--help")
	if code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr)
	}
	if !strings.Contains(stdout, "--select") || !strings.Contains(stdout, "--round") {
		t.Fatalf("help = %s", stdout)
	}
	// 默认不输出正文，但读取时正文会随完整记录一起传回；帮助不能再说“从不读取”。
	if !strings.Contains(stdout, "not output by default") || !strings.Contains(stdout, "Whistle returns both bodies") {
		t.Fatalf("help does not describe body transfer: %s", stdout)
	}
	if strings.Contains(stdout, "never read") {
		t.Fatalf("help still claims bodies are never read: %s", stdout)
	}
	if resolves != 0 {
		t.Fatalf("help resolved dependencies %d times", resolves)
	}
}

// TestDetailProductionWiring 用真实构造函数装配 detail 并走到目标解析的第一次调用。
//
// 不注入假依赖：过去多次出现“默认值只补在内部副本上、生产装配为 nil”。临时 HOME 里没有
// attachment，也没有 W2X_SESSION，因此 Admit 的第一个依赖（AmbientTargets）必须给出
// SESSION_TARGET_REQUIRED，而不是 nil panic 或内部错误。
func TestDetailProductionWiring(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	unsetEnvironment(t, session.EnvSession)

	deps := DefaultDeps()
	if deps.Resolve == nil {
		t.Fatal("DefaultDeps has no resolver")
	}
	ctx := context.Background()
	reader, err := deps.Resolve(ctx)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if reader == nil {
		t.Fatal("Resolve returned a nil reader")
	}
	code, stdout, stderr := runDetail(t, deps, "traffic", "detail", "abc123")
	if code != protocol.ExitFailure {
		t.Fatalf("exit=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	value := decodeErrorEnvelope(t, stderr)
	if value.Error == nil || value.Error.Code != session.CodeTargetRequired {
		t.Fatalf("error = %+v", value.Error)
	}
}

// unsetEnvironment 在测试期间移除环境变量，并在结束时恢复原值。
func unsetEnvironment(t *testing.T, key string) {
	t.Helper()
	value, present := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unset %s: %v", key, err)
	}
	t.Cleanup(func() {
		var restore error
		if present {
			restore = os.Setenv(key, value)
		} else {
			restore = os.Unsetenv(key)
		}
		if restore != nil {
			t.Errorf("restore %s: %v", key, restore)
		}
	})
}

// TestDetailModuleResolveNil 读取入口为 nil 时给出稳定内部错误，而不是 panic。
func TestDetailModuleResolveNil(t *testing.T) {
	deps := Deps{Resolve: func(context.Context) (Reader, error) { return nil, nil }}
	code, _, stderr := runDetail(t, deps, "traffic", "detail", "abc123")
	if code != protocol.ExitFailure {
		t.Fatalf("exit=%d stderr=%s", code, stderr)
	}
	value := decodeErrorEnvelope(t, stderr)
	if value.Error == nil || value.Error.Code != protocol.CodeInternal {
		t.Fatalf("error = %+v", value.Error)
	}
}

// TestDetailDependencyResolveError 依赖解析错误原样透传。
func TestDetailDependencyResolveError(t *testing.T) {
	deps := Deps{Resolve: func(context.Context) (Reader, error) {
		return nil, protocol.NewError(protocol.CategoryOperational, "SESSION_STATE_UNAVAILABLE",
			"Session state is unavailable", nil)
	}}
	code, _, stderr := runDetail(t, deps, "traffic", "detail", "abc123")
	if code != protocol.ExitFailure {
		t.Fatalf("exit=%d stderr=%s", code, stderr)
	}
	value := decodeErrorEnvelope(t, stderr)
	if value.Error == nil || value.Error.Code != "SESSION_STATE_UNAVAILABLE" {
		t.Fatalf("error = %+v", value.Error)
	}
}
