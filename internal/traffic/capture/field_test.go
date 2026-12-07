package capture

import "testing"

// TestFieldReadsNullableFacts 覆盖标量字段的三态读取。
func TestFieldReadsNullableFacts(t *testing.T) {
	capture := mustNormalize(t, completedSource())

	value, ok := capture.Field(FieldURL)
	if !ok || value.State != FieldAvailable || value.Text != "https://api.example.test/v1/orders?from=test" {
		t.Fatalf("url field = %+v ok = %v", value, ok)
	}
	value, ok = capture.Field(FieldDomain)
	if !ok || value.State != FieldAvailable || value.Text != "api.example.test" {
		t.Fatalf("domain field = %+v ok = %v", value, ok)
	}
	value, ok = capture.Field(FieldStatus)
	if !ok || value.State != FieldAvailable || value.Text != "201" {
		t.Fatalf("status field = %+v ok = %v", value, ok)
	}

	// 缺失的字段是 unavailable，不是空字符串：匹配空串会得到假 true。
	source := completedSource()
	source.Response.StatusCode = Missing()
	source.URL = Missing()
	withoutFacts := mustNormalize(t, source)
	if value, _ := withoutFacts.Field(FieldStatus); value.State != FieldUnavailable || value.Text != "" {
		t.Fatalf("status field = %+v", value)
	}
	if value, _ := withoutFacts.Field(FieldMethod); value.State != FieldAvailable {
		t.Fatalf("method field = %+v", value)
	}
}

// TestFieldReadsHeadersAndBodies 覆盖 header 行拼接与正文三态。
func TestFieldReadsHeadersAndBodies(t *testing.T) {
	capture := mustNormalize(t, completedSource())

	headers, ok := capture.Field(FieldRequestHeaders)
	if !ok || headers.State != FieldAvailable {
		t.Fatalf("request headers = %+v ok = %v", headers, ok)
	}
	if headers.Text != "host: api.example.test\ncontent-type: application/json" {
		t.Fatalf("request headers text = %q", headers.Text)
	}

	body, ok := capture.Field(FieldRequestBody)
	if !ok || body.State != FieldAvailable || body.Text != `{"item":"tea"}` {
		t.Fatalf("request body = %+v ok = %v", body, ok)
	}

	// 截断的正文是 truncated：匹配失败不能断言 false。
	limits := DefaultLimits()
	limits.BodyBytesPerSide = 4
	source := completedSource()
	source.Request.Body = bodySource("abcdefgh")
	truncated := mustNormalizeWith(t, source, limits)
	body, _ = truncated.Field(FieldRequestBody)
	if body.State != FieldTruncated || body.Text != "abcd" {
		t.Fatalf("truncated body = %+v", body)
	}

	// 非 UTF-8 字节用 replacement decoding，过滤只看“像不像”。
	source = completedSource()
	source.Request.Body = BodySource{Text: Str(""), Base64: Str("/wCA")}
	nonUTF8 := mustNormalize(t, source)
	body, _ = nonUTF8.Field(FieldRequestBody)
	if body.State != FieldAvailable || body.Text != "\uFFFD\x00\uFFFD" {
		t.Fatalf("non-utf8 body = %q state = %v", body.Text, body.State)
	}
}

// TestFieldUnavailableForAbsentBodiesAndMissingResponse 覆盖不可用字段。
func TestFieldUnavailableForAbsentBodiesAndMissingResponse(t *testing.T) {
	source := completedSource()
	source.Request.Method = Str("GET")
	source.Request.Headers = headerSource(hf("host", "api.example.test"))
	source.Request.Body = BodySource{}
	source.Response = nil
	capture := mustNormalize(t, source)

	if capture.Request.Body.State != BodyAbsent {
		t.Fatalf("request body = %q", capture.Request.Body.State)
	}
	if value, _ := capture.Field(FieldRequestBody); value.State != FieldUnavailable {
		t.Fatalf("absent body field = %+v, want unavailable", value)
	}
	if value, _ := capture.Field(FieldResponseHeaders); value.State != FieldUnavailable {
		t.Fatalf("response headers = %+v, want unavailable", value)
	}
	if value, _ := capture.Field(FieldResponseBody); value.State != FieldUnavailable {
		t.Fatalf("response body = %+v, want unavailable", value)
	}
}

// TestFieldUnavailableForUnavailableHeaders 覆盖 header 缺失时不能匹配空文本。
func TestFieldUnavailableForUnavailableHeaders(t *testing.T) {
	source := completedSource()
	source.Request.Headers = HeaderSource{}
	capture := mustNormalize(t, source)

	value, ok := capture.Field(FieldRequestHeaders)
	if !ok || value.State != FieldUnavailable {
		t.Fatalf("headers field = %+v ok = %v", value, ok)
	}
}

// TestFieldRejectsUnknownName 覆盖未知字段名必须让调用方报错，而不是静默不可用。
func TestFieldRejectsUnknownName(t *testing.T) {
	capture := mustNormalize(t, completedSource())
	if _, ok := capture.Field("req.ip"); ok {
		t.Fatal("unknown field accepted")
	}
	if _, ok := capture.Field(""); ok {
		t.Fatal("empty field accepted")
	}
}

// TestFieldTruncatedHeadersIsTruncatedState 覆盖 headers 截断时的三态。
func TestFieldTruncatedHeadersIsTruncatedState(t *testing.T) {
	limits := DefaultLimits()
	limits.Headers.EntriesPerSide = 1
	source := completedSource()
	source.Request.Headers = headerSource(hf("x-a", "1"), hf("x-b", "2"))
	capture := mustNormalizeWith(t, source, limits)

	value, _ := capture.Field(FieldRequestHeaders)
	if value.State != FieldTruncated || value.Text != "x-a: 1" {
		t.Fatalf("headers field = %+v", value)
	}
}
