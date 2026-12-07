package projection

import (
	"strings"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/traffic/capture"
)

// sampleCapture 返回一条字段齐全的规范化 capture（投影只读 Capture，不需要 Whistle 事实）。
func sampleCapture() capture.Capture {
	requestBody := []byte(`{"request":true}`)
	requestTotal := len(requestBody)
	responseBody := []byte(`{"fallback":false}`)
	responseTotal := len(responseBody)
	endedAt := "2026-07-14T00:00:00.100Z"
	return capture.Capture{
		TrafficID: "traffic-1",
		URL:       strPtr("https://api.example.test/v1/orders"),
		Domain:    strPtr("api.example.test"),
		ClientIP:  strPtr("203.0.113.8"),
		Method:    strPtr("POST"),
		Status:    intPtr(201),
		Protocol:  strPtr("1.1"),
		StartedAt: "2026-07-14T00:00:00.000Z",
		EndedAt:   &endedAt,
		Timing:    []capture.TimingEntry{{Name: "request", DurationMs: 100}},
		State:     capture.StateComplete,
		Request: capture.Message{
			Headers: capture.HeaderBlock{State: capture.HeaderAvailable, Entries: []capture.HeaderEntry{
				{Name: "accept", OriginalName: "Accept", Value: "application/json"},
			}, Truncated: false},
			Trailers:    capture.HeaderBlock{State: capture.HeaderAvailable, Entries: []capture.HeaderEntry{}, Truncated: false},
			Body:        capture.Body{State: capture.BodyAvailable, Payload: &capture.BodyPayload{Bytes: requestBody, UTF8: true}, StoredBytes: len(requestBody), TotalBytes: &requestTotal},
			ContentType: strPtr("application/json"),
		},
		Response: &capture.Message{
			Headers: capture.HeaderBlock{State: capture.HeaderAvailable, Entries: []capture.HeaderEntry{
				{Name: "content-type", OriginalName: "Content-Type", Value: "application/json"},
			}, Truncated: false},
			Trailers:    capture.HeaderBlock{State: capture.HeaderAvailable, Entries: []capture.HeaderEntry{}, Truncated: false},
			Body:        capture.Body{State: capture.BodyAvailable, Payload: &capture.BodyPayload{Bytes: responseBody, UTF8: true}, StoredBytes: len(responseBody), TotalBytes: &responseTotal},
			ContentType: strPtr("application/json"),
		},
		MatchedRules: []capture.MatchedRule{{
			Operator: "host",
			Scope:    capture.ScopeSession,
			Pattern:  strPtr("api.example.test"),
			Raw:      strPtr("rule raw"),
		}},
		Completeness: capture.FreezeCompleteness(true, nil),
	}
}

func strPtr(value string) *string { return &value }
func intPtr(value int) *int       { return &value }

// TestSelectionKeepsClosedEnumOrder 固定闭合字段集合与顺序。
func TestSelectionKeepsClosedEnumOrder(t *testing.T) {
	want := []string{"summary", "url", "timing", "req.headers", "req.body", "res.headers", "res.body", "rules"}
	fields := SupportedFields()
	if len(fields) != len(want) {
		t.Fatalf("SupportedFields() = %v", fields)
	}
	for index, field := range fields {
		if string(field) != want[index] {
			t.Fatalf("SupportedFields()[%d] = %q, want %q", index, field, want[index])
		}
	}
	// 返回副本：调用方不能就地改写枚举。
	fields[0] = "mutated"
	if SupportedFields()[0] != FieldSummary {
		t.Fatal("SupportedFields() returned the shared slice")
	}
}

// TestResolveDedupesInFirstOccurrenceOrder 覆盖保序去重与别名。
func TestResolveDedupesInFirstOccurrenceOrder(t *testing.T) {
	selected, err := Resolve([]string{"res.body", "summary", "res.body", "req.headers"}, Default(UseCaseSearch))
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	want := []Field{FieldResBody, FieldSummary, FieldReqHeaders}
	if len(selected) != len(want) {
		t.Fatalf("selected = %v", selected)
	}
	for index, field := range selected {
		if field != want[index] {
			t.Fatalf("selected[%d] = %q, want %q", index, field, want[index])
		}
	}

	aliased, err := Resolve([]string{"matchedRules"}, nil)
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if len(aliased) != 1 || aliased[0] != FieldRules {
		t.Fatalf("aliased = %v", aliased)
	}
}

// TestResolveUsesDefaultsOnlyWhenNotSupplied 覆盖“显式 --select 完全替代默认”。
func TestResolveUsesDefaultsOnlyWhenNotSupplied(t *testing.T) {
	selected, err := Resolve(nil, Default(UseCaseDetail))
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if len(selected) != 5 || selected[0] != FieldSummary || selected[1] != FieldTiming ||
		selected[2] != FieldReqHeaders || selected[3] != FieldResHeaders || selected[4] != FieldRules {
		t.Fatalf("detail default = %v", selected)
	}

	empty, err := Resolve([]string{}, Default(UseCaseDetail))
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("empty selection = %v, want no fields", empty)
	}
}

// TestDefaultPresetsAreDistinct 覆盖三个读取用例的默认投影。
func TestDefaultPresetsAreDistinct(t *testing.T) {
	search := Default(UseCaseSearch)
	wait := Default(UseCaseWait)
	detail := Default(UseCaseDetail)
	if len(search) != 1 || search[0] != FieldSummary {
		t.Fatalf("search default = %v", search)
	}
	if len(wait) != 1 || wait[0] != FieldSummary {
		t.Fatalf("wait default = %v", wait)
	}
	if len(detail) != 5 {
		t.Fatalf("detail default = %v", detail)
	}
	for _, field := range detail {
		if field == FieldReqBody || field == FieldResBody {
			t.Fatalf("detail default must not include body: %v", detail)
		}
	}
	if Default("unknown") != nil {
		t.Fatal("unknown use case must not get a preset")
	}
	// 副本语义：修改返回值不能污染默认预设。
	search[0] = FieldRules
	if Default(UseCaseSearch)[0] != FieldSummary {
		t.Fatal("Default() returned the shared slice")
	}
}

// TestResolveRejectsUnknownFieldWithUsageError 覆盖未知字段的稳定错误。
func TestResolveRejectsUnknownFieldWithUsageError(t *testing.T) {
	_, err := Resolve([]string{"request.headers"}, Default(UseCaseSearch))
	stable := protocol.FromError(err)
	if stable.Category != protocol.CategoryUsage || stable.Code != CodeProjectionFieldUnknown {
		t.Fatalf("error = %+v", stable)
	}
	if stable.Details["field"] != "request.headers" {
		t.Fatalf("details.field = %v", stable.Details["field"])
	}
	supported, ok := stable.Details["supported"].([]string)
	if !ok || len(supported) != 8 {
		t.Fatalf("details.supported = %v", stable.Details["supported"])
	}
}

// TestReplaySelection 覆盖 replay 的独立字段子集与默认值。
func TestReplaySelection(t *testing.T) {
	defaults, err := ResolveReplay(nil)
	if err != nil {
		t.Fatalf("ResolveReplay(nil) error = %v", err)
	}
	if len(defaults) != 2 || defaults[0] != FieldResHeaders || defaults[1] != FieldResBody {
		t.Fatalf("replay default = %v", defaults)
	}
	selected, err := ResolveReplay([]string{"summary", "res.body", "summary"})
	if err != nil {
		t.Fatalf("ResolveReplay() error = %v", err)
	}
	if len(selected) != 2 || selected[0] != FieldSummary || selected[1] != FieldResBody {
		t.Fatalf("selected = %v", selected)
	}
	if _, err := ResolveReplay([]string{"req.body"}); err == nil {
		t.Fatal("req.body accepted by replay")
	} else if stable := protocol.FromError(err); stable.Code != CodeProjectionFieldUnknown {
		t.Fatalf("error = %+v", stable)
	}
}

// TestProjectOnlySelectedBranches 覆盖“只输出显式选择的字段”，可选 key 必须省略。
func TestProjectOnlySelectedBranches(t *testing.T) {
	selected := Project(sampleCapture(), []Field{FieldSummary, FieldReqBody, FieldReqHeaders})
	size, err := capture.CanonicalJSONBytes(selected)
	if err != nil {
		t.Fatalf("CanonicalJSONBytes() error = %v", err)
	}
	json := string(mustMarshal(t, selected))
	if size != len(json) {
		t.Fatalf("size mismatch: %d vs %d", size, len(json))
	}
	if strings.Contains(json, "\"response\"") || !strings.HasPrefix(json, `{"summary":`) ||
		strings.Contains(json, `"matchedRules"`) || strings.Contains(json, `"timing"`) {
		t.Fatalf("unselected keys present: %s", json)
	}
	if !strings.Contains(json, "\"request\":{\"headers\"") {
		t.Fatalf("request branches not merged: %s", json)
	}
	if selected.Response != nil || selected.URL != nil || selected.Timing != nil || selected.MatchedRules != nil {
		t.Fatalf("selected = %+v", selected)
	}
}

// TestProjectMapsEveryField 覆盖八个字段到固定 selected 形状。
func TestProjectMapsEveryField(t *testing.T) {
	source := sampleCapture()
	selected := Project(source, SupportedFields())

	if selected.Summary == nil || *selected.Summary.Status != 201 || *selected.Summary.DurationMs != 100 {
		t.Fatalf("summary = %+v", selected.Summary)
	}
	if selected.URL == nil || *selected.URL.Domain != "api.example.test" {
		t.Fatalf("url = %+v", selected.URL)
	}
	if selected.Timing == nil || len(selected.Timing.Phases) != 1 || selected.Timing.Phases[0].Name != "request" {
		t.Fatalf("timing = %+v", selected.Timing)
	}
	if selected.Request == nil || selected.Request.Headers == nil || selected.Request.Body == nil {
		t.Fatalf("request = %+v", selected.Request)
	}
	if selected.Response == nil || selected.Response.Headers == nil || selected.Response.Body == nil {
		t.Fatalf("response = %+v", selected.Response)
	}
	if selected.MatchedRules == nil || len(*selected.MatchedRules) != 1 {
		t.Fatalf("matchedRules = %+v", selected.MatchedRules)
	}
	if (*selected.MatchedRules)[0].Scope != capture.ScopeSession {
		t.Fatalf("scope = %q", (*selected.MatchedRules)[0].Scope)
	}
}

// TestProjectResponseUnavailable 覆盖显式选择 response 但响应尚不存在。
func TestProjectResponseUnavailable(t *testing.T) {
	source := sampleCapture()
	source.Response = nil
	selected := Project(source, []Field{FieldResHeaders, FieldResBody})

	if selected.Response == nil || selected.Response.Headers == nil || selected.Response.Body == nil {
		t.Fatalf("response = %+v, want explicit unavailable facts", selected.Response)
	}
	headers := selected.Response.Headers
	if headers.Headers.State != capture.HeaderUnavailable || headers.Headers.Entries == nil ||
		headers.Trailers.State != capture.HeaderUnavailable || headers.Trailers.Entries == nil {
		t.Fatalf("headers = %+v", headers)
	}
	body := selected.Response.Body
	if body.State != capture.BodyUnavailable || body.Encoding != nil || body.Data != nil ||
		body.ContentType != nil || body.StoredBytes != 0 || body.TotalBytes != nil {
		t.Fatalf("body = %+v", body)
	}
}

// TestProjectBodyEncodings 覆盖公开正文编码与字节忠实性。
func TestProjectBodyEncodings(t *testing.T) {
	t.Run("utf8 keeps a leading BOM", func(t *testing.T) {
		bytes := append([]byte{0xef, 0xbb, 0xbf}, []byte(`{"ok":true}`)...)
		total := len(bytes)
		body := ProjectBody(capture.Body{
			State:       capture.BodyAvailable,
			Payload:     &capture.BodyPayload{Bytes: bytes, UTF8: true},
			StoredBytes: len(bytes),
			TotalBytes:  &total,
		}, nil)
		if body.Encoding == nil || *body.Encoding != EncodingUTF8 || body.Data == nil {
			t.Fatalf("body = %+v", body)
		}
		if len(*body.Data) != len(bytes) || !strings.HasPrefix(*body.Data, "\ufeff") {
			t.Fatalf("data = %q, want the BOM preserved", *body.Data)
		}
		if body.StoredBytes != len(bytes) {
			t.Fatalf("storedBytes = %d", body.StoredBytes)
		}
	})

	t.Run("non utf8 falls back to canonical base64", func(t *testing.T) {
		bytes := []byte{0xff, 0x00, 0x80}
		total := 9
		body := ProjectBody(capture.Body{
			State:       capture.BodyTruncated,
			Payload:     &capture.BodyPayload{Bytes: bytes, UTF8: false},
			StoredBytes: len(bytes),
			TotalBytes:  &total,
		}, strPtr("application/json"))
		if body.Encoding == nil || *body.Encoding != EncodingBase64 {
			t.Fatalf("encoding = %v", body.Encoding)
		}
		if body.Data == nil || *body.Data != "/wCA" {
			t.Fatalf("data = %v", body.Data)
		}
		if *body.TotalBytes != 9 || body.StoredBytes != 3 {
			t.Fatalf("body = %+v", body)
		}
	})

	t.Run("empty body", func(t *testing.T) {
		total := 0
		body := ProjectBody(capture.Body{
			State:       capture.BodyEmpty,
			Payload:     &capture.BodyPayload{Bytes: []byte{}, UTF8: true},
			StoredBytes: 0,
			TotalBytes:  &total,
		}, strPtr("application/json"))
		if body.Encoding == nil || *body.Encoding != EncodingUTF8 || body.Data == nil || *body.Data != "" {
			t.Fatalf("body = %+v", body)
		}
	})

	t.Run("unavailable states keep null encoding", func(t *testing.T) {
		for _, state := range []capture.BodyState{capture.BodyAbsent, capture.BodyInvalidBase64, capture.BodyUnavailable} {
			body := ProjectBody(capture.Body{State: state}, strPtr("text/plain"))
			if body.Encoding != nil || body.Data != nil {
				t.Fatalf("state %q projected %+v", state, body)
			}
			if body.ContentType == nil || *body.ContentType != "text/plain" {
				t.Fatalf("state %q content type = %v", state, body.ContentType)
			}
		}
	})
}

// TestProjectDurationRequiresValidTimestamps 覆盖 duration 的可证明条件。
func TestProjectDurationRequiresValidTimestamps(t *testing.T) {
	source := sampleCapture()
	source.EndedAt = nil
	if selected := Project(source, []Field{FieldSummary, FieldTiming}); selected.Summary.DurationMs != nil || selected.Timing.DurationMs != nil {
		t.Fatalf("duration = %v / %v, want nil", selected.Summary.DurationMs, selected.Timing.DurationMs)
	}

	source = sampleCapture()
	source.StartedAt = "not-a-timestamp"
	if selected := Project(source, []Field{FieldSummary, FieldTiming}); selected.Summary.DurationMs != nil || selected.Timing.DurationMs != nil {
		t.Fatalf("invalid start duration = %v / %v", selected.Summary.DurationMs, selected.Timing.DurationMs)
	}

	source = sampleCapture()
	reversed := "2026-07-13T23:59:59.999Z"
	source.EndedAt = &reversed
	if selected := Project(source, []Field{FieldSummary, FieldTiming}); selected.Summary.DurationMs != nil || selected.Timing.DurationMs != nil {
		t.Fatalf("reversed duration = %v / %v", selected.Summary.DurationMs, selected.Timing.DurationMs)
	}
}

// TestProjectRulesAlwaysEmitsAnArray 覆盖“选择了 rules 但没有命中”输出空数组。
func TestProjectRulesAlwaysEmitsAnArray(t *testing.T) {
	source := sampleCapture()
	source.MatchedRules = nil
	selected := Project(source, []Field{FieldRules})
	if selected.MatchedRules == nil || len(*selected.MatchedRules) != 0 {
		t.Fatalf("matchedRules = %+v", selected.MatchedRules)
	}
	if json := string(mustMarshal(t, selected)); !strings.Contains(json, `"matchedRules":[]`) {
		t.Fatalf("json = %s", json)
	}
}

// TestItemMeasureIncludesStreamWrapper 覆盖单 item 计量包含 itemType wrapper。
func TestItemMeasureIncludesStreamWrapper(t *testing.T) {
	item := Item{
		TrafficID:    "traffic-1",
		Source:       map[string]any{"kind": "whistle-cache"},
		State:        capture.StateComplete,
		Completeness: capture.FreezeCompleteness(true, nil),
		Selected:     Project(sampleCapture(), []Field{FieldSummary}),
	}
	size, err := MeasureItem(item)
	if err != nil {
		t.Fatalf("MeasureItem() error = %v", err)
	}
	want := len(`{"itemType":"traffic","traffic":` + string(mustMarshal(t, item)) + `}`)
	if size != want {
		t.Fatalf("size = %d, want %d", size, want)
	}
}

// TestBoundItemDegradesOverBudgetItems 覆盖超过单 item 预算时的最小身份降级。
func TestBoundItemDegradesOverBudgetItems(t *testing.T) {
	item := Item{
		TrafficID:    "traffic-1",
		Source:       map[string]any{"kind": "whistle-cache"},
		State:        capture.StateComplete,
		Completeness: capture.FreezeCompleteness(true, nil),
		MetadataIssues: []capture.MetadataIssue{
			{Field: capture.IssueFieldURL, Reason: capture.IssueSizeLimit},
		},
		Selected: Project(sampleCapture(), SupportedFields()),
	}
	size, err := MeasureItem(item)
	if err != nil {
		t.Fatalf("MeasureItem() error = %v", err)
	}

	unchanged, degraded, err := BoundItem(item, size)
	if err != nil || degraded {
		t.Fatalf("exact-limit item degraded: %v %v", degraded, err)
	}
	if unchanged.TrafficID != item.TrafficID {
		t.Fatalf("unchanged item = %+v", unchanged)
	}

	bounded, degraded, err := BoundItem(item, size-1)
	if err != nil {
		t.Fatalf("BoundItem() error = %v", err)
	}
	if !degraded {
		t.Fatal("degraded = false for an over-budget item")
	}
	if bounded.Selected.String() != "" {
		t.Fatalf("selected = %+v, want empty", bounded.Selected)
	}
	if bounded.TrafficID != "traffic-1" || bounded.State != capture.StateComplete || bounded.Source == nil {
		t.Fatalf("identity facts lost: %+v", bounded)
	}
	if bounded.Completeness.Complete {
		t.Fatal("Complete = true after a projection limit")
	}
	if len(bounded.Completeness.Reasons) != 1 || bounded.Completeness.Reasons[0] != capture.ReasonProjectionLimit {
		t.Fatalf("reasons = %v", bounded.Completeness.Reasons)
	}
	if len(bounded.MetadataIssues) != 1 {
		t.Fatalf("metadata issues = %+v, want them preserved", bounded.MetadataIssues)
	}
	degradedSize, err := MeasureItem(bounded)
	if err != nil {
		t.Fatalf("MeasureItem() error = %v", err)
	}
	if degradedSize > size-1 {
		t.Fatalf("degraded item still over budget: %d", degradedSize)
	}
	if json := string(mustMarshal(t, bounded.Selected)); json != "{}" {
		t.Fatalf("degraded selected = %s", json)
	}
}

// mustMarshal 用协议 canonical 形状序列化，供断言使用。
func mustMarshal(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := protocol.MarshalValue(value)
	if err != nil {
		t.Fatalf("MarshalValue() error = %v", err)
	}
	return encoded
}

// TestProjectBodyAtDefaultThreeMiBLimit 覆盖默认 3 MiB 正文前缀在投影里的完整事实。
func TestProjectBodyAtDefaultThreeMiBLimit(t *testing.T) {
	limits := capture.DefaultLimits()
	body := make([]byte, limits.BodyBytesPerSide+1)
	for index := range body {
		body[index] = 'a'
	}
	source := capture.Source{
		ID:        "id-big-body",
		URL:       capture.Str("https://api.example.test/big"),
		StartTime: capture.Num(1_704_067_200_000),
		EndTime:   capture.Num(1_704_067_200_010),
		Request: &capture.RequestSource{
			Method:  capture.Str("GET"),
			Headers: capture.HeaderSource{Present: true, Fields: []capture.HeaderField{{Name: "host", Values: []string{"api.example.test"}}}},
		},
		Response: &capture.ResponseSource{
			StatusCode: capture.Num(200),
			Headers:    capture.HeaderSource{Present: true},
			Body: capture.BodySource{
				Text:   capture.Str(""),
				Base64: capture.Str(base64Encode(body)),
			},
		},
		Rules: capture.RulesSource{Present: true},
	}
	normalized, err := capture.Normalize(source, limits)
	if err != nil {
		t.Fatalf("Normalize() error = %v", err)
	}
	selected := Project(normalized, []Field{FieldResBody})

	projected := selected.Response.Body
	if projected.State != capture.BodyTruncated {
		t.Fatalf("state = %q", projected.State)
	}
	if projected.StoredBytes != limits.BodyBytesPerSide {
		t.Fatalf("storedBytes = %d, want %d", projected.StoredBytes, limits.BodyBytesPerSide)
	}
	if projected.TotalBytes == nil || *projected.TotalBytes != limits.BodyBytesPerSide+1 {
		t.Fatalf("totalBytes = %v", projected.TotalBytes)
	}
	if projected.Encoding == nil || *projected.Encoding != EncodingUTF8 || projected.Data == nil {
		t.Fatalf("body = %+v", projected)
	}
	if len(*projected.Data) != projected.StoredBytes {
		t.Fatalf("data length = %d, storedBytes = %d", len(*projected.Data), projected.StoredBytes)
	}
	if len(normalized.Completeness.Reasons) != 1 || normalized.Completeness.Reasons[0] != capture.ReasonResponseBodyTruncated {
		t.Fatalf("reasons = %v", normalized.Completeness.Reasons)
	}
}

// base64Encode 编码测试正文。
func base64Encode(value []byte) string {
	return encodeBase64(value)
}
