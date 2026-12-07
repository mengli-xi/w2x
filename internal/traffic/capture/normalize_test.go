package capture

import (
	"encoding/base64"
	"strings"
	"testing"
)

// completedSource 返回一条完整 HTTP 记录的 Whistle 事实。
func completedSource() Source {
	requestText := `{"item":"tea"}`
	responseText := `{"ok":true}`
	return Source{
		ID:        "1704067200000-opaque",
		URL:       Str("https://api.example.test/v1/orders?from=test"),
		StartTime: Num(1_704_067_200_000),
		EndTime:   Num(1_704_067_200_123),
		Request: &RequestSource{
			Method: Str("POST"),
			IP:     Str("203.0.113.8"),
			Headers: namedHeaderSource(
				map[string]string{"host": "Host", "content-type": "Content-Type"},
				hf("host", "api.example.test"),
				hf("content-type", "application/json"),
			),
			Body: bodySource(requestText),
		},
		Response: &ResponseSource{
			StatusCode: Num(201),
			Headers: namedHeaderSource(
				map[string]string{"content-type": "Content-Type"},
				hf("content-type", "application/json"),
			),
			Body: bodySource(responseText),
		},
		Rules: RulesSource{Present: true, Groups: []RuleGroup{
			{Operator: "reqHeaders", Top: RuleEntry{
				File:       Str("File: w2x-session-managed"),
				RawPattern: Str("api.example.test"),
				Raw:        Str("api.example.test reqHeaders://x-w2x-session=on"),
			}},
			{Operator: "resHeaders", Top: RuleEntry{
				File:       Str("File: w2x-record-active-managed"),
				RawPattern: Str("api.example.test"),
				Raw:        Str("api.example.test resHeaders://x-w2x-record=on"),
			}},
			{Operator: "host", Top: RuleEntry{
				File:       Str("Default"),
				RawPattern: Str("api.example.test"),
				Raw:        Str("api.example.test host://127.0.0.1"),
			}},
		}},
	}
}

// headerSource 构造一个“Whistle 提供了该侧 headers”的观察，参数顺序即观察顺序。
func headerSource(fields ...HeaderField) HeaderSource {
	return HeaderSource{Present: true, Fields: fields}
}

// namedHeaderSource 构造带 rawHeaderNames 的一侧 headers 观察。
func namedHeaderSource(rawNames map[string]string, fields ...HeaderField) HeaderSource {
	block := headerSource(fields...)
	block.RawNames = rawNames
	return block
}

func hf(name string, values ...string) HeaderField {
	return HeaderField{Name: name, Values: values}
}

// bodySource 构造 get-data 读出形状的正文：body 被清空，字节在 base64 里。
func bodySource(text string) BodySource {
	return BodySource{
		Text:   Str(""),
		Base64: Str(base64.StdEncoding.EncodeToString([]byte(text))),
	}
}

func mustNormalize(t *testing.T, src Source) Capture {
	t.Helper()
	capture, err := Normalize(src, DefaultLimits())
	if err != nil {
		t.Fatalf("Normalize() error = %v", err)
	}
	return capture
}

// TestNormalizeCompletedHTTP 覆盖一条普通 HTTP 请求的完整规范化结果。
func TestNormalizeCompletedHTTP(t *testing.T) {
	capture := mustNormalize(t, completedSource())

	if capture.TrafficID != "1704067200000-opaque" {
		t.Fatalf("TrafficID = %q", capture.TrafficID)
	}
	if capture.URL == nil || *capture.URL != "https://api.example.test/v1/orders?from=test" {
		t.Fatalf("URL = %v", capture.URL)
	}
	if capture.Domain == nil || *capture.Domain != "api.example.test" {
		t.Fatalf("Domain = %v", capture.Domain)
	}
	if capture.ClientIP == nil || *capture.ClientIP != "203.0.113.8" {
		t.Fatalf("ClientIP = %v", capture.ClientIP)
	}
	if capture.Method == nil || *capture.Method != "POST" {
		t.Fatalf("Method = %v", capture.Method)
	}
	if capture.Status == nil || *capture.Status != 201 {
		t.Fatalf("Status = %v", capture.Status)
	}
	if capture.StartedAt != "2024-01-01T00:00:00.000Z" {
		t.Fatalf("StartedAt = %q", capture.StartedAt)
	}
	if capture.EndedAt == nil || *capture.EndedAt != "2024-01-01T00:00:00.123Z" {
		t.Fatalf("EndedAt = %v", capture.EndedAt)
	}
	if capture.State != StateComplete {
		t.Fatalf("State = %q", capture.State)
	}
	if !capture.Completeness.Complete || len(capture.Completeness.Reasons) != 0 {
		t.Fatalf("Completeness = %+v", capture.Completeness)
	}
	if capture.Tunnel {
		t.Fatal("Tunnel = true, want false for a decrypted request")
	}
	if len(capture.MetadataIssues) != 0 {
		t.Fatalf("MetadataIssues = %+v", capture.MetadataIssues)
	}

	wantRequestHeaders := []HeaderEntry{
		{Name: "host", OriginalName: "Host", Value: "api.example.test"},
		{Name: "content-type", OriginalName: "Content-Type", Value: "application/json"},
	}
	assertHeaderEntries(t, "request", capture.Request.Headers, wantRequestHeaders)
	assertHeaderEntries(t, "response", capture.Response.Headers, []HeaderEntry{
		{Name: "content-type", OriginalName: "Content-Type", Value: "application/json"},
	})
	if capture.Request.ContentType == nil || *capture.Request.ContentType != "application/json" {
		t.Fatalf("request content type = %v", capture.Request.ContentType)
	}
	assertBody(t, "request", capture.Request.Body, BodyAvailable, []byte(`{"item":"tea"}`), true)
	assertBody(t, "response", capture.Response.Body, BodyAvailable, []byte(`{"ok":true}`), true)

	if len(capture.MatchedRules) != 3 {
		t.Fatalf("MatchedRules = %+v", capture.MatchedRules)
	}
	wantScopes := []RuleScope{ScopeSession, ScopeRecord, ScopeUnknown}
	for index, rule := range capture.MatchedRules {
		if rule.Scope != wantScopes[index] {
			t.Fatalf("MatchedRules[%d].Scope = %q, want %q", index, rule.Scope, wantScopes[index])
		}
	}
	if capture.MatchedRules[0].Pattern == nil || *capture.MatchedRules[0].Pattern != "api.example.test" {
		t.Fatalf("MatchedRules[0].Pattern = %v", capture.MatchedRules[0].Pattern)
	}
}

// TestNormalizeDecryptedHTTPS 覆盖已解密的 HTTPS 请求：它和普通 HTTP 走同一条路径，不是隧道。
func TestNormalizeDecryptedHTTPS(t *testing.T) {
	source := Source{
		ID:        "id-decrypted",
		URL:       Str("https://api.example.test/v1/ping"),
		StartTime: Num(1_704_067_200_000),
		EndTime:   Num(1_704_067_200_050),
		Request: &RequestSource{
			Method:  Str("GET"),
			IP:      Str("2001:DB8:0:0::1"),
			Headers: namedHeaderSource(map[string]string{"host": "Host"}, hf("host", "api.example.test")),
		},
		Response: &ResponseSource{
			StatusCode: Num(200),
			Headers:    headerSource(hf("content-type", "text/plain")),
			Body:       bodySource("pong"),
		},
		Rules: RulesSource{Present: true},
	}
	capture := mustNormalize(t, source)
	if capture.Tunnel {
		t.Fatal("Tunnel = true, want false")
	}
	if capture.State != StateComplete {
		t.Fatalf("State = %q (%+v)", capture.State, capture.Completeness)
	}
	if capture.ClientIP == nil || *capture.ClientIP != "2001:db8::1" {
		t.Fatalf("ClientIP = %v, want canonical IPv6", capture.ClientIP)
	}
	if capture.Request.Body.State != BodyAbsent {
		t.Fatalf("request body state = %q, want absent for bodyless GET", capture.Request.Body.State)
	}
}

// TestNormalizeConnectTunnel 覆盖未解密的 HTTPS CONNECT 隧道（设备没装 CA 的常见现场）。
func TestNormalizeConnectTunnel(t *testing.T) {
	source := Source{
		ID:           "id-tunnel",
		URL:          Str("example.test:443"),
		StartTime:    Num(1_704_067_200_000),
		EndTime:      Num(1_704_067_200_020),
		IsHTTPS:      true,
		RequestError: true,
		Request: &RequestSource{
			Method:  Str("CONNECT"),
			Headers: headerSource(hf("host", "example.test:443")),
			Body:    BodySource{Text: Str("aborted")},
		},
		Response: &ResponseSource{
			StatusCode: Str("aborted (502)"),
			Headers:    headerSource(),
		},
	}
	capture := mustNormalize(t, source)

	if !capture.Tunnel {
		t.Fatal("Tunnel = false, want true")
	}
	if capture.State != StateAborted {
		t.Fatalf("State = %q, want aborted", capture.State)
	}
	if capture.URL == nil || *capture.URL != "example.test:443" {
		t.Fatalf("URL = %v, want the raw tunnel target", capture.URL)
	}
	if capture.Domain != nil {
		t.Fatalf("Domain = %v, want nil for a tunnel target", capture.Domain)
	}
	if capture.Status != nil {
		t.Fatalf("Status = %v, want nil", capture.Status)
	}
	if capture.Request.Body.State != BodyAbsent {
		t.Fatalf("request body = %q, want absent (synthetic abort text is not body)", capture.Request.Body.State)
	}
	if capture.Response.Body.State != BodyUnavailable {
		t.Fatalf("response body = %q, want unavailable", capture.Response.Body.State)
	}
	if !hasReason(capture.Completeness, ReasonBodyMissing) {
		t.Fatalf("completeness = %+v, want body-missing", capture.Completeness)
	}
	if !hasIssue(capture.MetadataIssues, IssueFieldStatusCode, IssueInvalidValue) {
		t.Fatalf("metadata issues = %+v, want res.statusCode invalid-value", capture.MetadataIssues)
	}
}

// TestNormalizeAbortedStatusVariants 覆盖 Whistle 写出的三种中断 sentinel。
func TestNormalizeAbortedStatusVariants(t *testing.T) {
	cases := []struct {
		name      string
		status    Value
		tunnel    bool
		wantIssue bool
	}{
		{name: "aborted", status: Str("aborted"), tunnel: true, wantIssue: true},
		{name: "aborted with status", status: Str("aborted (502)"), tunnel: true, wantIssue: true},
		{name: "captureError", status: Str("captureError"), tunnel: false, wantIssue: false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			source := completedSource()
			source.RequestError = true
			source.IsHTTPS = testCase.tunnel
			source.Response.StatusCode = testCase.status
			capture := mustNormalize(t, source)

			if capture.Status != nil {
				t.Fatalf("Status = %v, want nil", capture.Status)
			}
			if capture.State != StateAborted {
				t.Fatalf("State = %q, want aborted", capture.State)
			}
			gotIssue := hasIssue(capture.MetadataIssues, IssueFieldStatusCode, IssueInvalidValue)
			if gotIssue != testCase.wantIssue {
				t.Fatalf("statusCode issue = %v, want %v (%+v)", gotIssue, testCase.wantIssue, capture.MetadataIssues)
			}
		})
	}
}

// TestNormalizeInFlight 覆盖仍在进行、还没有 endTime 的记录。
func TestNormalizeInFlight(t *testing.T) {
	source := Source{
		ID:        "id-flight",
		URL:       Str("https://api.example.test/slow"),
		StartTime: Num(1_704_067_200_000),
		Request: &RequestSource{
			Method:  Str("GET"),
			Headers: headerSource(hf("host", "api.example.test")),
		},
		Rules: RulesSource{Present: true},
	}
	capture := mustNormalize(t, source)

	if capture.State != StateInFlight {
		t.Fatalf("State = %q, want in-flight", capture.State)
	}
	if capture.Completeness.Complete {
		t.Fatal("Completeness.Complete = true, want false while in flight")
	}
	if len(capture.Completeness.Reasons) != 0 {
		t.Fatalf("Reasons = %v, want none for a healthy in-flight record", capture.Completeness.Reasons)
	}
	if capture.Response != nil {
		t.Fatalf("Response = %+v, want nil", capture.Response)
	}
	if capture.EndedAt != nil {
		t.Fatalf("EndedAt = %v, want nil", capture.EndedAt)
	}
}

// TestNormalizeEndedWithoutResponse 覆盖“已结束却没有 res 对象”：正文和 headers 都没有来源。
func TestNormalizeEndedWithoutResponse(t *testing.T) {
	source := completedSource()
	source.Response = nil
	capture := mustNormalize(t, source)

	if capture.State != StateIncomplete {
		t.Fatalf("State = %q, want incomplete", capture.State)
	}
	if !hasReason(capture.Completeness, ReasonHeadersMissing) || !hasReason(capture.Completeness, ReasonBodyMissing) {
		t.Fatalf("Reasons = %v, want headers-missing+body-missing", capture.Completeness.Reasons)
	}
}

// TestNormalizeBodyDroppedBySource 覆盖 Whistle 整段丢弃正文：base64 缺失但 size 仍有值。
func TestNormalizeBodyDroppedBySource(t *testing.T) {
	source := completedSource()
	source.Request.Body = BodySource{Text: Str(""), Size: Num(4096)}
	source.Request.Headers = headerSource(hf("content-length", "4096"))
	capture := mustNormalize(t, source)

	if capture.Request.Body.State != BodyUnavailable {
		t.Fatalf("request body = %q, want unavailable", capture.Request.Body.State)
	}
	if capture.Request.Body.StoredBytes != 0 || capture.Request.Body.Payload != nil {
		t.Fatalf("request body = %+v, want no payload", capture.Request.Body)
	}
	if !hasReason(capture.Completeness, ReasonBodyMissing) {
		t.Fatalf("Reasons = %v, want body-missing", capture.Completeness.Reasons)
	}
}

// TestNormalizeBodyLengthSignalBeatsFraming 覆盖“headers 看不出正文但 Whistle 统计到字节”的情况。
func TestNormalizeBodyLengthSignalBeatsFraming(t *testing.T) {
	source := completedSource()
	source.Request.Method = Str("GET")
	source.Request.Headers = headerSource(hf("host", "api.example.test"))
	source.Request.Body = BodySource{Text: Str(""), Size: Num(12)}
	capture := mustNormalize(t, source)

	if capture.Request.Body.State != BodyUnavailable {
		t.Fatalf("request body = %q, want unavailable when size proves a body existed", capture.Request.Body.State)
	}
	if !hasReason(capture.Completeness, ReasonBodyMissing) {
		t.Fatalf("Reasons = %v, want body-missing", capture.Completeness.Reasons)
	}
}

// TestNormalizeGzipBodyNotYetAvailable 覆盖 gzip 响应 endTime 已到、正文尚未生成。
func TestNormalizeGzipBodyNotYetAvailable(t *testing.T) {
	source := completedSource()
	source.Response.Body = BodySource{}
	capture := mustNormalize(t, source)

	if capture.Response.Body.State != BodyUnavailable {
		t.Fatalf("response body = %q, want unavailable", capture.Response.Body.State)
	}
	if capture.State != StateIncomplete {
		t.Fatalf("State = %q, want incomplete", capture.State)
	}
	if !hasReason(capture.Completeness, ReasonBodyMissing) {
		t.Fatalf("Reasons = %v, want body-missing", capture.Completeness.Reasons)
	}
}

// TestNormalizeRequestWithoutResponseBody 覆盖 RFC 定义的“无响应正文”。
func TestNormalizeRequestWithoutResponseBody(t *testing.T) {
	cases := []struct {
		name   string
		method string
		status int
	}{
		{name: "HEAD", method: "HEAD", status: 200},
		{name: "CONNECT 2xx", method: "CONNECT", status: 200},
		{name: "204", method: "GET", status: 204},
		{name: "304", method: "GET", status: 304},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			source := completedSource()
			source.Request.Method = Str(testCase.method)
			source.Response.StatusCode = Num(float64(testCase.status))
			source.Response.Body = BodySource{}
			capture := mustNormalize(t, source)

			if capture.Response.Body.State != BodyAbsent {
				t.Fatalf("response body = %q, want absent", capture.Response.Body.State)
			}
			if hasReason(capture.Completeness, ReasonBodyMissing) {
				t.Fatalf("Reasons = %v, want no body-missing", capture.Completeness.Reasons)
			}
		})
	}
}

// TestNormalizeBodyStates 覆盖空正文、非法 base64 和非 UTF-8 字节。
func TestNormalizeBodyStates(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		source := completedSource()
		source.Request.Body = BodySource{Text: Str("")}
		capture := mustNormalize(t, source)
		assertBody(t, "request", capture.Request.Body, BodyEmpty, []byte{}, true)
	})
	t.Run("invalid base64", func(t *testing.T) {
		source := completedSource()
		source.Request.Body = BodySource{Text: Str(""), Base64: Str("not/base64!")}
		capture := mustNormalize(t, source)
		if capture.Request.Body.State != BodyInvalidBase64 {
			t.Fatalf("state = %q, want invalid-base64", capture.Request.Body.State)
		}
		if capture.Request.Body.Payload != nil {
			t.Fatal("payload must stay nil for invalid base64")
		}
		if !hasReason(capture.Completeness, ReasonBodyMissing) {
			t.Fatalf("Reasons = %v, want body-missing", capture.Completeness.Reasons)
		}
	})
	t.Run("non utf8 bytes", func(t *testing.T) {
		source := completedSource()
		gbk := []byte{0xd6, 0xd0, 0xce, 0xc4}
		source.Request.Body = BodySource{Text: Str(""), Base64: Str(base64.StdEncoding.EncodeToString(gbk))}
		capture := mustNormalize(t, source)
		assertBody(t, "request", capture.Request.Body, BodyAvailable, gbk, false)
	})
	t.Run("literal replacement character stays byte exact", func(t *testing.T) {
		text := "{\"note\":\"\uFFFD replacement\"}"
		source := completedSource()
		source.Request.Body = bodySource(text)
		capture := mustNormalize(t, source)
		assertBody(t, "request", capture.Request.Body, BodyAvailable, []byte(text), true)
	})
}

// TestNormalizeZeroLengthBodies 覆盖 Whistle 对零长正文的真实记录形状。
//
// 依据契约 §10 的宿主机实测表：零长正文的 `body` 取值有 `false`、`null`、`""` 三种形态，且该侧
// `size` 为 0、没有 `base64`/`unzipSize` 键；正文被整段丢弃时 `body` 也是这些“没有内容”形态，
// 但 `size` 是完整字节数。§8 的中断记录是 `body:"aborted"` + `reqError:true` + `req.size:0`。
// 所以 `size === 0` 才是“0 字节正文”的证据，>0 必须继续报 unavailable。
func TestNormalizeZeroLengthBodies(t *testing.T) {
	// emptyRequest 构造零长请求：body:false + size:0（契约 §10）。
	emptyRequest := func(source Source) Source {
		source.Request.Method = Str("POST")
		source.Request.Headers = headerSource(hf("host", "api.example.test"), hf("content-length", "0"))
		source.Request.Body = BodySource{Text: Bool(false), Size: Num(0)}
		return source
	}
	// emptyResponse 构造零长响应：body:false + size:0（契约 §10）。
	emptyResponse := func(source Source) Source {
		source.Response.StatusCode = Num(200)
		source.Response.Headers = headerSource(hf("content-type", "text/plain"), hf("content-length", "0"))
		source.Response.Body = BodySource{Text: Bool(false), Size: Num(0)}
		return source
	}
	// assertZeroLength 断言该侧是完整可读的零长正文，且没有正文相关 reason。
	assertZeroLength := func(t *testing.T, side string, body Body) {
		t.Helper()
		assertBody(t, side, body, BodyEmpty, []byte{}, true)
		if body.TotalBytes == nil || *body.TotalBytes != 0 {
			t.Fatalf("%s totalBytes = %v, want 0", side, body.TotalBytes)
		}
	}

	t.Run("POST with empty request body", func(t *testing.T) {
		capture := mustNormalize(t, emptyRequest(completedSource()))
		assertZeroLength(t, "request", capture.Request.Body)
		if capture.State != StateComplete || !capture.Completeness.Complete {
			t.Fatalf("state = %q completeness = %+v, want complete", capture.State, capture.Completeness)
		}
		// 零长正文现在是可读的字段事实：search/wait 的过滤三态从 unavailable 变成 available，
		// 可以匹配空串（traffic-model.md §8）。
		field, ok := capture.Field(FieldRequestBody)
		if !ok || field.State != FieldAvailable || field.Text != "" {
			t.Fatalf("request body field = %+v ok = %v, want available empty text", field, ok)
		}
	})

	t.Run("DELETE with empty request body and 301 response", func(t *testing.T) {
		source := emptyRequest(completedSource())
		source.Request.Method = Str("DELETE")
		source.Response.StatusCode = Num(301)
		source.Response.Headers = headerSource(hf("content-type", "text/plain"), hf("content-length", "0"))
		source.Response.Body = BodySource{Text: Bool(false), Size: Num(0)}
		capture := mustNormalize(t, source)
		assertZeroLength(t, "request", capture.Request.Body)
		assertZeroLength(t, "response", capture.Response.Body)
		if capture.State != StateComplete {
			t.Fatalf("state = %q completeness = %+v, want complete", capture.State, capture.Completeness)
		}
	})

	// 下面三条沿用契约 §10 宿主机实测表的三行原始形状（Whistle 2.10.9）：零长正文的 `body`
	// 可能是 `false`、`null` 或 `""`，三条记录都没有 `base64`、`unzipSize` 键。
	t.Run("host measured GET without body", func(t *testing.T) {
		// GET（无正文）→ 200 Content-Length: 0：req `size:0, body:false`、res `size:0, body:null`。
		// 请求侧没有 Content-Length，framing 已证明没有正文，保持 absent。
		source := completedSource()
		source.Request.Method = Str("GET")
		source.Request.Headers = headerSource(hf("host", "api.example.test"))
		source.Request.Body = BodySource{Text: Bool(false), Size: Num(0)}
		source.Response.StatusCode = Num(200)
		source.Response.Headers = headerSource(hf("content-length", "0"))
		source.Response.Body = BodySource{Text: Null(), Size: Num(0)}
		capture := mustNormalize(t, source)

		if capture.Request.Body.State != BodyAbsent {
			t.Fatalf("request body = %q, want absent (framing 证明没有正文)", capture.Request.Body.State)
		}
		assertZeroLength(t, "response", capture.Response.Body)
		if capture.State != StateComplete || !capture.Completeness.Complete {
			t.Fatalf("state = %q completeness = %+v, want complete", capture.State, capture.Completeness)
		}
	})

	t.Run("host measured POST with empty body", func(t *testing.T) {
		// POST 空正文（Content-Length: 0）→ 200 Content-Length: 0：两侧都是 `size:0, body:null`。
		// `body:null` 来自 data.js 的 `formatBuffer(null)`：判定有正文但一个字节都没收到。
		source := completedSource()
		source.Request.Method = Str("POST")
		source.Request.Headers = headerSource(hf("host", "api.example.test"), hf("content-length", "0"))
		source.Request.Body = BodySource{Text: Null(), Size: Num(0)}
		source.Response.StatusCode = Num(200)
		source.Response.Headers = headerSource(hf("content-length", "0"))
		source.Response.Body = BodySource{Text: Null(), Size: Num(0)}
		capture := mustNormalize(t, source)

		assertZeroLength(t, "request", capture.Request.Body)
		assertZeroLength(t, "response", capture.Response.Body)
		if capture.State != StateComplete || !capture.Completeness.Complete {
			t.Fatalf("state = %q completeness = %+v, want complete", capture.State, capture.Completeness)
		}
		// 零长正文是可读的字段事实：过滤三态是 available，可匹配空串（traffic-model.md §8）。
		field, ok := capture.Field(FieldRequestBody)
		if !ok || field.State != FieldAvailable || field.Text != "" {
			t.Fatalf("request body field = %+v ok = %v, want available empty text", field, ok)
		}
	})

	t.Run("host measured DELETE without content length", func(t *testing.T) {
		// DELETE（无 Content-Length）→ 301 Content-Length: 0：req `size:0, body:null`、
		// res `size:0, body:false`。两侧都必须判成完整空正文。
		source := completedSource()
		source.Request.Method = Str("DELETE")
		source.Request.Headers = headerSource(hf("host", "api.example.test"))
		source.Request.Body = BodySource{Text: Null(), Size: Num(0)}
		source.Response.StatusCode = Num(301)
		source.Response.Headers = headerSource(hf("content-length", "0"))
		source.Response.Body = BodySource{Text: Bool(false), Size: Num(0)}
		capture := mustNormalize(t, source)

		assertZeroLength(t, "request", capture.Request.Body)
		assertZeroLength(t, "response", capture.Response.Body)
		if capture.State != StateComplete || !capture.Completeness.Complete {
			t.Fatalf("state = %q completeness = %+v, want complete", capture.State, capture.Completeness)
		}
	})

	t.Run("empty string body with zero size", func(t *testing.T) {
		// 契约 §10 也把 `body:""` + base64 当作“捕获到字节”；零字节时只剩空串与 size:0。
		source := emptyRequest(completedSource())
		source.Request.Body = BodySource{Text: Str(""), Size: Num(0)}
		capture := mustNormalize(t, source)
		assertZeroLength(t, "request", capture.Request.Body)
	})

	t.Run("null body with dropped bytes stays unavailable", func(t *testing.T) {
		// 契约 §10：正文被整段丢弃时 body 也可能是 null，而 size 仍是完整字节数，不能被判成 empty。
		source := emptyRequest(emptyResponse(completedSource()))
		source.Request.Headers = headerSource(hf("host", "api.example.test"), hf("content-length", "3145728"))
		source.Request.Body = BodySource{Text: Null(), Size: Num(3145728)}
		source.Response.Body = BodySource{Text: Null(), Size: Num(3145728)}
		capture := mustNormalize(t, source)
		if capture.Request.Body.State != BodyUnavailable || capture.Response.Body.State != BodyUnavailable {
			t.Fatalf("bodies = %q/%q, want unavailable", capture.Request.Body.State, capture.Response.Body.State)
		}
		if !hasReason(capture.Completeness, ReasonBodyMissing) {
			t.Fatalf("Reasons = %v, want body-missing", capture.Completeness.Reasons)
		}
	})

	t.Run("over limit dropped bodies stay unavailable", func(t *testing.T) {
		// 契约 §10：超限整段丢弃时 body 也是 false，但 size 是完整字节数。
		source := emptyRequest(emptyResponse(completedSource()))
		source.Request.Headers = headerSource(hf("host", "api.example.test"), hf("content-length", "3145728"))
		source.Request.Body = BodySource{Text: Bool(false), Size: Num(3145728)}
		source.Response.Body = BodySource{Text: Bool(false), Size: Num(3145728)}
		capture := mustNormalize(t, source)
		if capture.Request.Body.State != BodyUnavailable || capture.Response.Body.State != BodyUnavailable {
			t.Fatalf("bodies = %q/%q, want unavailable", capture.Request.Body.State, capture.Response.Body.State)
		}
		if capture.State != StateIncomplete {
			t.Fatalf("state = %q, want incomplete", capture.State)
		}
		if !hasReason(capture.Completeness, ReasonBodyMissing) {
			t.Fatalf("Reasons = %v, want body-missing", capture.Completeness.Reasons)
		}
	})

	t.Run("interrupted record is aborted not empty", func(t *testing.T) {
		// 契约 §8：上游在响应头之后断开 → reqError:true、req.body:"aborted"、req.size:0、
		// res.statusCode 仍是数字 200、res.size 是已写出的字节数、res 没有 body/base64。
		source := completedSource()
		source.Request.Method = Str("GET")
		source.RequestError = true
		source.Request.Headers = headerSource(hf("host", "127.0.0.1:63817"))
		source.Request.Body = BodySource{Text: Str("aborted"), Size: Num(0)}
		source.Response.StatusCode = Num(200)
		source.Response.Headers = headerSource(hf("content-type", "text/plain"))
		source.Response.Body = BodySource{Size: Num(16)}
		capture := mustNormalize(t, source)

		if capture.State != StateAborted {
			t.Fatalf("state = %q, want aborted", capture.State)
		}
		// size:0 不能被判成完整空正文：中断记录没有可证明的 0 字节正文。
		if capture.Request.Body.State == BodyEmpty {
			t.Fatal("interrupted request body must not be classified as empty")
		}
		if capture.Response.Body.State != BodyUnavailable {
			t.Fatalf("response body = %q, want unavailable (res.size=16 但正文已丢)", capture.Response.Body.State)
		}
		if !hasReason(capture.Completeness, ReasonBodyMissing) {
			t.Fatalf("Reasons = %v, want body-missing", capture.Completeness.Reasons)
		}
	})

	t.Run("aborted record never upgrades size 0 to empty", func(t *testing.T) {
		// 契约 §8：中断记录的 req.size 就是 0。即使这一侧写成 body:false，也不能因为 size=0
		// 就断言“正文确定为 0 字节”——中断是终局失败，不是可读的空正文。
		source := completedSource()
		source.Request.Method = Str("POST")
		source.RequestError = true
		source.Request.Body = BodySource{Text: Bool(false), Size: Num(0)}
		capture := mustNormalize(t, source)
		if capture.Request.Body.State == BodyEmpty {
			t.Fatal("aborted request body must not be classified as empty")
		}
		if capture.Request.Body.State != BodyUnavailable {
			t.Fatalf("request body = %q, want unavailable", capture.Request.Body.State)
		}
		if capture.State != StateAborted {
			t.Fatalf("state = %q, want aborted", capture.State)
		}
		if !hasReason(capture.Completeness, ReasonBodyMissing) {
			t.Fatalf("Reasons = %v, want body-missing", capture.Completeness.Reasons)
		}
	})

	t.Run("aborted record with null body never upgrades size 0 to empty", func(t *testing.T) {
		// 契约 §8：中断记录的 size 可能就是 0，同时这一侧也可能写成 body:null。中断是终局失败，
		// 不能用“收到 0 字节”的形态断言该侧正文为空。
		source := completedSource()
		source.Request.Method = Str("POST")
		source.ResponseError = true
		source.Request.Body = BodySource{Text: Null(), Size: Num(0)}
		source.Response.Body = BodySource{Text: Null(), Size: Num(0)}
		capture := mustNormalize(t, source)

		if capture.Request.Body.State == BodyEmpty || capture.Response.Body.State == BodyEmpty {
			t.Fatalf("aborted bodies = %q/%q, want no empty", capture.Request.Body.State, capture.Response.Body.State)
		}
		if capture.Request.Body.State != BodyUnavailable || capture.Response.Body.State != BodyUnavailable {
			t.Fatalf("bodies = %q/%q, want unavailable", capture.Request.Body.State, capture.Response.Body.State)
		}
		if capture.State != StateAborted {
			t.Fatalf("state = %q, want aborted", capture.State)
		}
		if !hasReason(capture.Completeness, ReasonBodyMissing) {
			t.Fatalf("Reasons = %v, want body-missing", capture.Completeness.Reasons)
		}
	})

	t.Run("missing body key is not empty", func(t *testing.T) {
		// 契约 §10：正文尚未产生时该键缺失；缺失不是“0 字节正文”。
		source := completedSource()
		source.Request.Method = Str("POST")
		source.Request.Body = BodySource{Size: Num(0)}
		capture := mustNormalize(t, source)
		if capture.Request.Body.State != BodyUnavailable {
			t.Fatalf("request body = %q, want unavailable", capture.Request.Body.State)
		}
		if !hasReason(capture.Completeness, ReasonBodyMissing) {
			t.Fatalf("Reasons = %v, want body-missing", capture.Completeness.Reasons)
		}
	})

	t.Run("contradictory unzipSize is not empty", func(t *testing.T) {
		// unzipSize 非零说明该侧曾有解压后字节：两个信号不一致时 fail closed。
		source := completedSource()
		source.Request.Method = Str("POST")
		source.Request.Body = BodySource{Text: Bool(false), Size: Num(0), UnzipSize: Num(9)}
		capture := mustNormalize(t, source)
		if capture.Request.Body.State != BodyUnavailable {
			t.Fatalf("request body = %q, want unavailable", capture.Request.Body.State)
		}
		if !hasReason(capture.Completeness, ReasonBodyMissing) {
			t.Fatalf("Reasons = %v, want body-missing", capture.Completeness.Reasons)
		}
	})
}

// TestNormalizeRequestOmittedBodyFraming 覆盖请求正文 absent/unavailable 的 framing 判据。
func TestNormalizeRequestOmittedBodyFraming(t *testing.T) {
	cases := []struct {
		name    string
		method  string
		headers HeaderSource
		body    BodySource
		want    BodyState
	}{
		{
			name:    "GET with only content-type",
			method:  "GET",
			headers: headerSource(hf("host", "api.example.test"), hf("content-type", "application/json; charset=utf-8")),
			want:    BodyAbsent,
		},
		{
			name:    "GET with zero content-length",
			method:  "GET",
			headers: headerSource(hf("host", "api.example.test"), hf("content-length", "0")),
			want:    BodyAbsent,
		},
		{
			name:    "GET with nonzero content-length",
			method:  "GET",
			headers: headerSource(hf("host", "api.example.test"), hf("content-length", "2")),
			want:    BodyUnavailable,
		},
		{
			name:    "GET with transfer-encoding",
			method:  "GET",
			headers: headerSource(hf("host", "api.example.test"), hf("transfer-encoding", "chunked")),
			want:    BodyUnavailable,
		},
		{
			name:    "POST without body",
			method:  "POST",
			headers: headerSource(hf("host", "api.example.test")),
			want:    BodyUnavailable,
		},
		{
			name:    "GET with false sentinel and framing",
			method:  "GET",
			headers: headerSource(hf("host", "api.example.test"), hf("content-length", "2")),
			body:    BodySource{Text: Bool(false)},
			want:    BodyUnavailable,
		},
		{
			name:    "GET with false sentinel and no framing",
			method:  "GET",
			headers: headerSource(hf("host", "api.example.test")),
			body:    BodySource{Text: Bool(false)},
			want:    BodyAbsent,
		},
		{
			// 契约 §10 实测的 GET 请求侧也可能是 body:null；framing 证明没有正文时它同样必须
			// 停在 absent，不能被零长判定改成 empty。
			name:    "GET with null sentinel and zero length",
			method:  "GET",
			headers: headerSource(hf("host", "api.example.test")),
			body:    BodySource{Text: Null(), Size: Num(0)},
			want:    BodyAbsent,
		},
		{
			name:    "GET with null sentinel and framing",
			method:  "GET",
			headers: headerSource(hf("host", "api.example.test"), hf("content-length", "2")),
			body:    BodySource{Text: Null()},
			want:    BodyUnavailable,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			source := completedSource()
			source.Request.Method = Str(testCase.method)
			source.Request.Headers = testCase.headers
			source.Request.Body = testCase.body
			capture := mustNormalize(t, source)
			if capture.Request.Body.State != testCase.want {
				t.Fatalf("request body = %q, want %q", capture.Request.Body.State, testCase.want)
			}
		})
	}
}

// TestNormalizeSyntheticAbortText 覆盖 Whistle 合成 body 与真实 base64 共存/互斥的两种时序。
func TestNormalizeSyntheticAbortText(t *testing.T) {
	t.Run("sentinel without base64", func(t *testing.T) {
		source := completedSource()
		source.RequestError = true
		source.Request.Body = BodySource{Text: Str("aborted")}
		capture := mustNormalize(t, source)
		if capture.Request.Body.State != BodyUnavailable {
			t.Fatalf("state = %q, want unavailable (POST body is required)", capture.Request.Body.State)
		}
	})
	t.Run("sentinel with base64", func(t *testing.T) {
		source := completedSource()
		source.RequestError = true
		source.Request.Body = BodySource{Text: Str("aborted"), Base64: Str(base64.StdEncoding.EncodeToString([]byte("real")))}
		capture := mustNormalize(t, source)
		assertBody(t, "request", capture.Request.Body, BodyAvailable, []byte("real"), true)
	})
}

// TestNormalizeTruncatesBodyPrefix 覆盖正文超限：只保留前缀，并按 UTF-8 边界回退。
func TestNormalizeTruncatesBodyPrefix(t *testing.T) {
	limits := DefaultLimits()
	limits.BodyBytesPerSide = 64 * 1024

	t.Run("ascii", func(t *testing.T) {
		body := strings.Repeat("a", limits.BodyBytesPerSide) + "tail"
		source := completedSource()
		source.Request.Body = bodySource(body)
		capture := mustNormalizeWith(t, source, limits)

		assertBodyState(t, capture.Request.Body, BodyTruncated, len(body))
		if capture.Request.Body.StoredBytes != limits.BodyBytesPerSide {
			t.Fatalf("StoredBytes = %d, want %d", capture.Request.Body.StoredBytes, limits.BodyBytesPerSide)
		}
		if !hasReason(capture.Completeness, ReasonRequestBodyTruncated) {
			t.Fatalf("Reasons = %v, want request-body-truncated", capture.Completeness.Reasons)
		}
	})

	t.Run("utf8 backoff", func(t *testing.T) {
		prefix := strings.Repeat("a", limits.BodyBytesPerSide-2)
		body := prefix + "好" + "tail"
		source := completedSource()
		source.Request.Body = bodySource(body)
		capture := mustNormalizeWith(t, source, limits)

		assertBodyState(t, capture.Request.Body, BodyTruncated, len(body))
		if capture.Request.Body.Payload == nil || !capture.Request.Body.Payload.UTF8 {
			t.Fatalf("payload = %+v, want valid UTF-8 prefix", capture.Request.Body.Payload)
		}
		if capture.Request.Body.StoredBytes != limits.BodyBytesPerSide-2 {
			t.Fatalf("StoredBytes = %d, want %d", capture.Request.Body.StoredBytes, limits.BodyBytesPerSide-2)
		}
	})

	t.Run("binary keeps byte cut", func(t *testing.T) {
		body := make([]byte, limits.BodyBytesPerSide+16)
		for index := range body {
			body[index] = 0xff
		}
		source := completedSource()
		source.Request.Body = BodySource{Text: Str(""), Base64: Str(base64.StdEncoding.EncodeToString(body))}
		capture := mustNormalizeWith(t, source, limits)

		assertBodyState(t, capture.Request.Body, BodyTruncated, len(body))
		if capture.Request.Body.Payload == nil || capture.Request.Body.Payload.UTF8 {
			t.Fatalf("payload = %+v, want non-UTF-8 prefix", capture.Request.Body.Payload)
		}
	})
}

// TestNormalizeRulesFlattenList 覆盖 operator 携带非空 list 时的扁平化与 scope 映射。
func TestNormalizeRulesFlattenList(t *testing.T) {
	source := completedSource()
	source.Rules = RulesSource{Present: true, Groups: []RuleGroup{{
		Operator: "host",
		Top: RuleEntry{
			File:       Str("File: w2x-session-managed"),
			RawPattern: Str("top-level"),
			Raw:        Str("top-level host://top-level"),
		},
		List: []RuleEntry{
			{File: Str("File: w2x-session-managed"), RawPattern: Str("api.example.test"), Raw: Str("a host://127.0.0.1")},
			{File: Str("File: w2x-session-managed-extra"), RawPattern: Str("api.example.test"), Raw: Str("b host://127.0.0.1")},
		},
	}}}
	capture := mustNormalize(t, source)

	if len(capture.MatchedRules) != 2 {
		t.Fatalf("MatchedRules = %+v, want the two list entries only", capture.MatchedRules)
	}
	if capture.MatchedRules[0].Scope != ScopeSession {
		t.Fatalf("scope = %q", capture.MatchedRules[0].Scope)
	}
	if capture.MatchedRules[1].Scope != ScopeUnknown {
		t.Fatalf("scope = %q, want unknown for a lookalike list name", capture.MatchedRules[1].Scope)
	}
}

// TestNormalizeMissingRules 覆盖 Whistle 没有提供 rules：这是未知，而不是“没有命中”。
func TestNormalizeMissingRules(t *testing.T) {
	source := completedSource()
	source.Rules = RulesSource{}
	capture := mustNormalize(t, source)

	if len(capture.MatchedRules) != 0 {
		t.Fatalf("MatchedRules = %+v, want empty", capture.MatchedRules)
	}
	if !hasReason(capture.Completeness, ReasonRulesMissing) {
		t.Fatalf("Reasons = %v, want rules-missing", capture.Completeness.Reasons)
	}
}

// TestNormalizeRequiresIdentityFacts 覆盖整条记录不可用的三个必需字段。
func TestNormalizeRequiresIdentityFacts(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Source)
		path   string
	}{
		{name: "empty id", mutate: func(source *Source) { source.ID = "" }, path: "$.id"},
		{name: "id too long", mutate: func(source *Source) {
			source.ID = strings.Repeat("x", DefaultLimits().Metadata.ShortStringBytes+1)
		}, path: "$.id"},
		{name: "missing start time", mutate: func(source *Source) { source.StartTime = Missing() }, path: "$.startTime"},
		{name: "invalid start time", mutate: func(source *Source) { source.StartTime = Str("now") }, path: "$.startTime"},
		{name: "missing request", mutate: func(source *Source) { source.Request = nil }, path: "$.req"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			source := completedSource()
			testCase.mutate(&source)
			_, err := Normalize(source, DefaultLimits())
			normalizationError, ok := err.(*NormalizationError)
			if !ok {
				t.Fatalf("err = %v, want *NormalizationError", err)
			}
			if normalizationError.Path != testCase.path {
				t.Fatalf("Path = %q, want %q", normalizationError.Path, testCase.path)
			}
			if normalizationError.Reason != NormalizationRequiredFieldInvalid {
				t.Fatalf("Reason = %q", normalizationError.Reason)
			}
		})
	}
}

func mustNormalizeWith(t *testing.T, src Source, limits Limits) Capture {
	t.Helper()
	capture, err := Normalize(src, limits)
	if err != nil {
		t.Fatalf("Normalize() error = %v", err)
	}
	return capture
}

func assertHeaderEntries(t *testing.T, side string, block HeaderBlock, want []HeaderEntry) {
	t.Helper()
	if block.State != HeaderAvailable {
		t.Fatalf("%s headers state = %q", side, block.State)
	}
	if block.Truncated {
		t.Fatalf("%s headers truncated = true", side)
	}
	if len(block.Entries) != len(want) {
		t.Fatalf("%s headers = %+v, want %+v", side, block.Entries, want)
	}
	for index, entry := range block.Entries {
		if entry != want[index] {
			t.Fatalf("%s headers[%d] = %+v, want %+v", side, index, entry, want[index])
		}
	}
}

func assertBody(t *testing.T, side string, body Body, state BodyState, want []byte, utf8 bool) {
	t.Helper()
	if body.State != state {
		t.Fatalf("%s body state = %q, want %q", side, body.State, state)
	}
	if body.Payload == nil {
		t.Fatalf("%s body payload = nil", side)
	}
	if string(body.Payload.Bytes) != string(want) {
		t.Fatalf("%s body bytes = %q, want %q", side, body.Payload.Bytes, want)
	}
	if body.Payload.UTF8 != utf8 {
		t.Fatalf("%s body utf8 = %v, want %v", side, body.Payload.UTF8, utf8)
	}
	if body.StoredBytes != len(want) {
		t.Fatalf("%s body storedBytes = %d, want %d", side, body.StoredBytes, len(want))
	}
}

func assertBodyState(t *testing.T, body Body, state BodyState, total int) {
	t.Helper()
	if body.State != state {
		t.Fatalf("body state = %q, want %q", body.State, state)
	}
	if body.TotalBytes == nil || *body.TotalBytes != total {
		t.Fatalf("totalBytes = %v, want %d", body.TotalBytes, total)
	}
	if body.StoredBytes != len(body.Payload.Bytes) {
		t.Fatalf("storedBytes = %d, payload = %d", body.StoredBytes, len(body.Payload.Bytes))
	}
}

func hasReason(completeness Completeness, reason Reason) bool {
	for _, candidate := range completeness.Reasons {
		if candidate == reason {
			return true
		}
	}
	return false
}

func hasIssue(issues []MetadataIssue, field MetadataIssueField, reason MetadataIssueReason) bool {
	for _, issue := range issues {
		if issue.Field == field && issue.Reason == reason {
			return true
		}
	}
	return false
}
