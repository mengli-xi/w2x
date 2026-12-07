package source

import (
	"context"
	"testing"

	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/filter"
	"w2x/internal/traffic/whistlesource"
	"w2x/internal/whistle/getdata"
)

// normalizeRecord 把一条记录规范化成 capture，供字段接线测试使用。
func normalizeRecord(t *testing.T, record getdata.Record, limits capture.Limits) capture.Capture {
	t.Helper()
	normalized, err := capture.Normalize(whistlesource.FromRecord(record), limits)
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	return normalized
}

// TestFieldNamesCoverEveryFilterField 覆盖两套字段集合的一致性。
//
// filter 的字段集合与 capture 的读取面都是闭合集合；漏一个映射不会让命令失败，只会让那个字段永远
// unknown，因此必须用测试把“新增字段必须同时接线”钉死。
func TestFieldNamesCoverEveryFilterField(t *testing.T) {
	if len(fieldNames) != len(filter.AllFields) {
		t.Fatalf("mapped fields = %d, filter fields = %d", len(fieldNames), len(filter.AllFields))
	}
	for _, field := range filter.AllFields {
		if _, ok := fieldNames[field]; !ok {
			t.Fatalf("filter field %s has no capture mapping", field)
		}
	}
}

// TestFieldsThreeStateMapping 覆盖可用 / 截断 / 不可用三态的逐字段对照。
func TestFieldsThreeStateMapping(t *testing.T) {
	// 默认上限：所有字段都完整。
	full := normalizeRecord(t, record("1780000000000-1", "https://api.example.test/login", 1000),
		capture.DefaultLimits())
	fields := Fields(full)
	available := map[filter.Field]string{
		filter.FieldURL:        "https://api.example.test/login",
		filter.FieldDomain:     "api.example.test",
		filter.FieldMethod:     "GET",
		filter.FieldStatus:     "200",
		filter.FieldReqHeaders: "",
	}
	for field, want := range available {
		value := fields.FieldValue(field)
		if value.State != filter.FieldAvailable || value.Text != want {
			t.Fatalf("%s = %+v, want available %q", field, value, want)
		}
	}

	// 收紧 header 上限：请求头只剩前缀 → truncated，未命中不能断言 false。
	tightLimits := capture.DefaultLimits()
	tightLimits.Headers.ValueBytes = 4
	withHeaders := record("1780000000000-2", "https://api.example.test/login", 1000)
	withHeaders.Req.Headers = getdata.HeaderBlock{
		Present: true,
		Fields:  []getdata.HeaderField{{Name: "x-token", Values: []string{"secret-token"}}},
	}
	truncated := Fields(normalizeRecord(t, withHeaders, tightLimits)).FieldValue(filter.FieldReqHeaders)
	// 截断只保留“完整条目前缀”，装不下的条目整条丢掉，因此这里可能是空前缀 + truncated。
	if truncated.State != filter.FieldTruncated {
		t.Fatalf("req.headers = %+v, want truncated", truncated)
	}

	// 没有响应对象，也没有请求正文：这些字段不可用，而不是“查过且为空”。
	withoutResponse := record("1780000000000-3", "https://api.example.test/login", 1000)
	withoutResponse.Res = nil
	empty := Fields(normalizeRecord(t, withoutResponse, capture.DefaultLimits()))
	for _, field := range []filter.Field{filter.FieldResHeaders, filter.FieldResBody, filter.FieldReqBody} {
		if value := empty.FieldValue(field); value.State != filter.FieldUnavailable || value.Text != "" {
			t.Fatalf("%s = %+v, want unavailable", field, value)
		}
	}
}

// TestStatusSentinelsRemainUnknown 确认非数字状态在规范化后仍不可用，不能从 aborted (502) 提取数字。
func TestStatusSentinelsRemainUnknown(t *testing.T) {
	for _, status := range []string{"aborted", "aborted (502)", "captureError"} {
		t.Run(status, func(t *testing.T) {
			raw := record("1780000000000-8", "https://api.example.test/login", 1000)
			raw.Res.StatusCode = getdata.StringField(status)
			fields := Fields(normalizeRecord(t, raw, capture.DefaultLimits()))
			if got := fields.FieldValue(filter.FieldStatus); got.State != filter.FieldUnavailable {
				t.Fatalf("status field = %+v, want unavailable", got)
			}
			for _, expression := range []string{"s:502", "s:5xx", "s:/502/"} {
				compiled, err := filter.Compile(expression, filter.Options{})
				if err != nil {
					t.Fatal(err)
				}
				got, err := compiled.Evaluate(context.Background(), fields)
				if err != nil || got.Value != filter.TruthUnknown || len(got.UnknownFields) != 1 || got.UnknownFields[0] != filter.FieldStatus {
					t.Fatalf("%s: evaluation = %+v, %v", expression, got, err)
				}
			}
		})
	}
}

// TestFieldsRejectsUnknownField 覆盖未知字段：保守回落成不可用，不伪造空文本。
func TestFieldsRejectsUnknownField(t *testing.T) {
	full := normalizeRecord(t, record("1780000000000-4", "https://api.example.test/login", 1000),
		capture.DefaultLimits())
	if value := Fields(full).FieldValue(filter.Field("ip")); value.State != filter.FieldUnavailable {
		t.Fatalf("unknown field = %+v", value)
	}
}

// TestFieldsDriveFilterEvaluation 覆盖与 filter 的真实接线：三值求值走规范化后的字段。
func TestFieldsDriveFilterEvaluation(t *testing.T) {
	compiled, err := filter.Compile("d:api.example.test && m:get && s:200", filter.Options{})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	matching := normalizeRecord(t, record("1780000000000-5", "https://api.example.test/login", 1000),
		capture.DefaultLimits())
	evaluation, err := compiled.Evaluate(context.Background(), Fields(matching))
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if evaluation.Value != filter.TruthTrue {
		t.Fatalf("evaluation = %+v", evaluation)
	}

	other := normalizeRecord(t, record("1780000000000-6", "https://other.example.test/login", 1000),
		capture.DefaultLimits())
	evaluation, err = compiled.Evaluate(context.Background(), Fields(other))
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if evaluation.Value != filter.TruthFalse || len(evaluation.UnknownFields) != 0 {
		t.Fatalf("evaluation = %+v", evaluation)
	}

	// 截断字段上的“没找到”只能是 unknown；把前缀当完整会让 search 静默丢掉候选。
	tightLimits := capture.DefaultLimits()
	tightLimits.Headers.ValueBytes = 4
	withHeaders := record("1780000000000-7", "https://api.example.test/login", 1000)
	withHeaders.Req.Headers = getdata.HeaderBlock{
		Present: true,
		Fields:  []getdata.HeaderField{{Name: "x-token", Values: []string{"secret-token"}}},
	}
	truncated := normalizeRecord(t, withHeaders, tightLimits)
	headerFilter, err := filter.Compile(`reqH:"x-token: secret-token"`, filter.Options{})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	evaluation, err = headerFilter.Evaluate(context.Background(), Fields(truncated))
	if err != nil {
		t.Fatalf("Evaluate: %v", err)
	}
	if evaluation.Value == filter.TruthFalse {
		t.Fatalf("truncated header produced a closed false: %+v", evaluation)
	}
}
