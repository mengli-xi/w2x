package whistlesource

import (
	"errors"
	"strings"
	"testing"

	"w2x/internal/traffic/capture"
	"w2x/internal/whistle/getdata"
)

// 本文件的夹具取自 WP0 探针日志（contracts/whistle-2.10.9-get-data.md §8–§13）里观察到的
// 真实记录形状，只做字段裁剪，不改取值事实。

// text/number/flag 构造 getdata 字段事实，减少夹具噪声。
func text(value string) getdata.Field { return getdata.StringField(value) }
func number(value float64) getdata.Field {
	return getdata.NumberField(value)
}
func flag(value bool) getdata.Field { return getdata.BoolField(value) }

// headerBlock 构造“Whistle 提供了该侧 headers”的观察，参数顺序即观察顺序。
func headerBlock(rawNames map[string]string, fields ...getdata.HeaderField) getdata.HeaderBlock {
	return getdata.HeaderBlock{Present: true, Fields: fields, RawNames: rawNames}
}

// hf 构造一个 header 条目。
func hf(name string, values ...string) getdata.HeaderField {
	return getdata.HeaderField{Name: name, Values: values}
}

// emptyRules 构造“Whistle 提供了 rules 但没有命中任何规则”的观察（空对象，不是缺失）。
func emptyRules() getdata.Rules { return getdata.Rules{Present: true} }

// plainRecord 返回一条普通 HTTP 记录（探针 §13 的普通记录形状，正文缩小到可读长度）。
func plainRecord() getdata.Record {
	return getdata.Record{
		ID:           "1720000000000-000",
		URL:          text("http://127.0.0.1:63817/plain?w2x-probe=misc"),
		StartTime:    number(1_720_000_000_000),
		DNSTime:      number(1_720_000_000_001),
		RequestTime:  number(1_720_000_000_002),
		ResponseTime: number(1_720_000_000_003),
		EndTime:      number(1_720_000_000_004),
		TTFB:         number(1),
		Req: &getdata.RequestSide{
			Method:      text("GET"),
			IP:          text("127.0.0.1"),
			HTTPVersion: text("1.1"),
			Headers: headerBlock(
				map[string]string{"host": "Host", "user-agent": "User-Agent"},
				hf("host", "127.0.0.1:63817"),
				hf("user-agent", "w2x-probe"),
			),
			Body: getdata.Body{Text: flag(false), Size: number(0)},
		},
		Res: &getdata.ResponseSide{
			StatusCode: number(200),
			Headers: headerBlock(
				map[string]string{"content-type": "Content-Type"},
				hf("content-type", "text/plain"),
			),
			Body: getdata.Body{Text: text(""), Base64: text("b2s="), Size: number(2)},
		},
		Rules: emptyRules(),
	}
}

// interruptedRecord 返回上游在响应头之后断开时的记录（探针 §8）。
func interruptedRecord() getdata.Record {
	return getdata.Record{
		ID:           "1720000000000-001",
		URL:          text("http://127.0.0.1:63817/abort?w2x-probe=upstream-abort"),
		StartTime:    number(1_720_000_000_100),
		RequestTime:  number(1_720_000_000_101),
		ResponseTime: number(1_720_000_000_102),
		EndTime:      number(1_720_000_000_103),
		TTFB:         number(3),
		Req: &getdata.RequestSide{
			Method:  text("GET"),
			Headers: headerBlock(nil, hf("host", "127.0.0.1:63817")),
			Body:    getdata.Body{Text: text("aborted"), Size: number(0)},
		},
		Res: &getdata.ResponseSide{
			StatusCode: number(200),
			Headers:    headerBlock(nil, hf("content-type", "text/plain")),
			Body:       getdata.Body{Size: number(16)},
		},
		ReqError: true,
		Rules:    emptyRules(),
	}
}

// captureErrorRecord 返回 MITM 握手失败留下的隧道记录（探针 §8）。
func captureErrorRecord() getdata.Record {
	return getdata.Record{
		ID:           "1720000000000-002",
		URL:          text("w2x-probe-tls.invalid:443"),
		StartTime:    number(1_720_000_000_200),
		IsHTTPS:      true,
		CaptureError: true,
		ReqError:     true,
		Req: &getdata.RequestSide{
			Method:  text("CONNECT"),
			Headers: headerBlock(nil),
			Body:    getdata.Body{Text: text("aborted")},
		},
		Res: &getdata.ResponseSide{
			StatusCode: text("captureError"),
			Headers:    headerBlock(nil),
		},
		Rules: getdata.Rules{Present: true, Groups: []getdata.RuleGroup{
			{Operator: "enable", Top: getdata.RuleEntry{
				File:       text("File: w2x-session-managed"),
				RawPattern: text("w2x-probe-tls.invalid"),
				Raw:        text("w2x-probe-tls.invalid enable://capture"),
			}},
			{Operator: "host", Top: getdata.RuleEntry{
				File:       text("File: w2x-session-managed"),
				RawPattern: text("w2x-probe-tls.invalid"),
				Raw:        text("w2x-probe-tls.invalid host://127.0.0.1:59494"),
			}},
		}},
	}
}

// mustNormalize 用生产默认上限规范化一条映射结果。
func mustNormalize(t *testing.T, record getdata.Record) capture.Capture {
	t.Helper()
	result, err := capture.Normalize(FromRecord(record), capture.DefaultLimits())
	if err != nil {
		t.Fatalf("Normalize() error = %v", err)
	}
	return result
}

// hasReason 判断完整性 reason 是否出现。
func hasReason(result capture.Capture, want capture.Reason) bool {
	for _, reason := range result.Completeness.Reasons {
		if reason == want {
			return true
		}
	}
	return false
}

// hasIssue 判断 metadata issue 是否出现。
func hasIssue(result capture.Capture, field capture.MetadataIssueField, reason capture.MetadataIssueReason) bool {
	for _, issue := range result.MetadataIssues {
		if issue.Field == field && issue.Reason == reason {
			return true
		}
	}
	return false
}

// TestFromRecordMapsEveryFact 逐字段核对映射：适配器保留的事实不能在映射里丢失或被改写。
func TestFromRecordMapsEveryFact(t *testing.T) {
	record := plainRecord()
	record.IsHTTPS = true
	record.FromComposer = true
	record.ResError = true
	record.ErrMsg = text("connect ECONNRESET")
	record.HTTPSTime = number(1_720_000_000_001)
	record.Req.Trailers = headerBlock(map[string]string{"x-req-trailer": "X-Req-Trailer"}, hf("x-req-trailer", "r"))
	record.Res.Trailers = headerBlock(map[string]string{"x-res-trailer": "X-Res-Trailer"}, hf("x-res-trailer", "s"))
	record.Res.Body.UnzipSize = number(9)
	record.Rules = getdata.Rules{Present: true, Groups: []getdata.RuleGroup{
		{
			Operator: "host",
			Top: getdata.RuleEntry{
				File:       text("Default"),
				RawPattern: text("127.0.0.1:63817"),
				Raw:        text("127.0.0.1:63817 host://127.0.0.1"),
			},
			List: []getdata.RuleEntry{
				{File: text("Default"), RawPattern: text("a"), Raw: text("a host://127.0.0.1")},
				{Invalid: true},
			},
		},
	}}

	source := FromRecord(record)

	if source.ID != record.ID {
		t.Fatalf("id = %q", source.ID)
	}
	if kind := source.URL.Kind(); kind != capture.KindString {
		t.Fatalf("url kind = %v", kind)
	}
	if url, _ := source.URL.Text(); url != "http://127.0.0.1:63817/plain?w2x-probe=misc" {
		t.Fatalf("url = %q", url)
	}
	for name, value := range map[string]capture.Value{
		"startTime":    source.StartTime,
		"endTime":      source.EndTime,
		"dnsTime":      source.DNSTime,
		"httpsTime":    source.HTTPSTime,
		"requestTime":  source.RequestTime,
		"responseTime": source.ResponseTime,
		"ttfb":         source.TTFB,
	} {
		if kind := value.Kind(); kind != capture.KindNumber {
			t.Fatalf("%s kind = %v", name, kind)
		}
	}
	if source.IsHTTPS != true || source.FromComposer != true || source.ResponseError != true || source.RequestError {
		t.Fatalf("record flags = %+v", source)
	}
	if message, _ := source.ErrMsg.Text(); message != "connect ECONNRESET" {
		t.Fatalf("errMsg = %q", message)
	}

	if source.Request == nil || source.Response == nil {
		t.Fatalf("request/response = %+v/%+v", source.Request, source.Response)
	}
	if method, _ := source.Request.Method.Text(); method != "GET" {
		t.Fatalf("method = %q", method)
	}
	if ip, _ := source.Request.IP.Text(); ip != "127.0.0.1" {
		t.Fatalf("ip = %q", ip)
	}
	if version, _ := source.Request.HTTPVersion.Text(); version != "1.1" {
		t.Fatalf("httpVersion = %q", version)
	}
	if !source.Request.Headers.Present || len(source.Request.Headers.Fields) != 2 {
		t.Fatalf("request headers = %+v", source.Request.Headers)
	}
	if names := source.Request.Headers.Fields[1]; names.Name != "user-agent" || names.Values[0] != "w2x-probe" {
		t.Fatalf("request header order = %+v", source.Request.Headers.Fields)
	}
	if source.Request.Headers.RawNames["host"] != "Host" {
		t.Fatalf("rawHeaderNames = %+v", source.Request.Headers.RawNames)
	}
	if len(source.Request.Trailers.Fields) != 1 || source.Request.Trailers.RawNames["x-req-trailer"] != "X-Req-Trailer" {
		t.Fatalf("request trailers = %+v", source.Request.Trailers)
	}
	if kind := source.Request.Body.Text.Kind(); kind != capture.KindBool {
		t.Fatalf("request body text kind = %v", kind)
	}
	if size, ok := source.Request.Body.Size.Number(); !ok || size != 0 {
		t.Fatalf("request size = %v", source.Request.Body.Size)
	}

	if status, ok := source.Response.StatusCode.Number(); !ok || status != 200 {
		t.Fatalf("status = %v", source.Response.StatusCode)
	}
	if base64, _ := source.Response.Body.Base64.Text(); base64 != "b2s=" {
		t.Fatalf("res base64 = %q", base64)
	}
	if unzip, ok := source.Response.Body.UnzipSize.Number(); !ok || unzip != 9 {
		t.Fatalf("res unzipSize = %v", source.Response.Body.UnzipSize)
	}

	if !source.Rules.Present || len(source.Rules.Groups) != 1 {
		t.Fatalf("rules = %+v", source.Rules)
	}
	group := source.Rules.Groups[0]
	if group.Operator != "host" || len(group.List) != 2 || !group.List[1].Invalid {
		t.Fatalf("rule group = %+v", group)
	}
	if raw, _ := group.List[0].Raw.Text(); raw != "a host://127.0.0.1" {
		t.Fatalf("rule raw = %q", raw)
	}
}

// TestFromRecordDistinguishesMissingNullOther 证明三种事实在映射后仍然可分：
// 规范化对它们的处理不同（缺失通常无归因，null 与类型不符会记 metadata issue）。
func TestFromRecordDistinguishesMissingNullOther(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*getdata.Record)
		check  func(t *testing.T, source capture.Source)
	}{
		{
			name:   "endTime missing stays missing",
			mutate: func(record *getdata.Record) { record.EndTime = getdata.Field{} },
			check: func(t *testing.T, source capture.Source) {
				if kind := source.EndTime.Kind(); kind != capture.KindMissing {
					t.Fatalf("endTime kind = %v", kind)
				}
			},
		},
		{
			name:   "endTime null stays null",
			mutate: func(record *getdata.Record) { record.EndTime = getdata.NullField() },
			check: func(t *testing.T, source capture.Source) {
				if kind := source.EndTime.Kind(); kind != capture.KindNull {
					t.Fatalf("endTime kind = %v", kind)
				}
			},
		},
		{
			name:   "url missing",
			mutate: func(record *getdata.Record) { record.URL = getdata.Field{} },
			check: func(t *testing.T, source capture.Source) {
				if kind := source.URL.Kind(); kind != capture.KindMissing {
					t.Fatalf("url kind = %v", kind)
				}
			},
		},
		{
			name:   "statusCode other",
			mutate: func(record *getdata.Record) { record.Res.StatusCode = getdata.OtherField() },
			check: func(t *testing.T, source capture.Source) {
				if kind := source.Response.StatusCode.Kind(); kind != capture.KindOther {
					t.Fatalf("status kind = %v", kind)
				}
			},
		},
		{
			name:   "base64 null",
			mutate: func(record *getdata.Record) { record.Res.Body.Base64 = getdata.NullField() },
			check: func(t *testing.T, source capture.Source) {
				if kind := source.Response.Body.Base64.Kind(); kind != capture.KindNull {
					t.Fatalf("base64 kind = %v", kind)
				}
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			record := plainRecord()
			testCase.mutate(&record)
			source := FromRecord(record)
			testCase.check(t, source)
			// 映射结果必须仍然能被规范化层接受，由它决定降级方式。
			if _, err := capture.Normalize(source, capture.DefaultLimits()); err != nil {
				t.Fatalf("Normalize() error = %v", err)
			}
		})
	}

	t.Run("missing fields produce no metadata issue", func(t *testing.T) {
		record := plainRecord()
		record.EndTime = getdata.Field{}
		record.URL = getdata.Field{}
		// url 缺失是类型不符：规范化记 url invalid-type。
		result := mustNormalize(t, record)
		if result.State != capture.StateInFlight {
			t.Fatalf("state = %v", result.State)
		}
		if !hasIssue(result, capture.IssueFieldURL, capture.IssueInvalidType) {
			t.Fatalf("missing url should be invalid-type: %+v", result.MetadataIssues)
		}
		if hasReason(result, capture.ReasonMetadataMissing) {
			t.Fatalf("missing endTime must not be metadata-missing: %+v", result.Completeness)
		}
	})

	t.Run("null endTime is metadata-missing", func(t *testing.T) {
		record := plainRecord()
		record.EndTime = getdata.NullField()
		result := mustNormalize(t, record)
		if result.EndedAt != nil {
			t.Fatalf("endedAt = %v", result.EndedAt)
		}
		if !hasIssue(result, capture.IssueFieldEndTime, capture.IssueInvalidType) {
			t.Fatalf("null endTime issue = %+v", result.MetadataIssues)
		}
		if !hasReason(result, capture.ReasonMetadataMissing) {
			t.Fatalf("null endTime should be metadata-missing: %+v", result.Completeness)
		}
	})
}

// TestNormalizePlainRecord 覆盖普通记录的规范化结果：完整、有正文、命中规则为空数组。
func TestNormalizePlainRecord(t *testing.T) {
	result := mustNormalize(t, plainRecord())
	if result.State != capture.StateComplete {
		t.Fatalf("state = %v, completeness = %+v", result.State, result.Completeness)
	}
	if result.Status == nil || *result.Status != 200 {
		t.Fatalf("status = %v", result.Status)
	}
	if result.Method == nil || *result.Method != "GET" {
		t.Fatalf("method = %v", result.Method)
	}
	if result.Request.Body.State != capture.BodyAbsent {
		t.Fatalf("request body = %+v", result.Request.Body)
	}
	if result.Response == nil || result.Response.Body.State != capture.BodyAvailable {
		t.Fatalf("response body = %+v", result.Response)
	}
	if string(result.Response.Body.Payload.Bytes) != "ok" {
		t.Fatalf("response bytes = %q", result.Response.Body.Payload.Bytes)
	}
	if result.Response.ContentType == nil || *result.Response.ContentType != "text/plain" {
		t.Fatalf("content-type = %v", result.Response.ContentType)
	}
	if len(result.MetadataIssues) != 0 {
		t.Fatalf("metadata issues = %+v", result.MetadataIssues)
	}
	if len(result.MatchedRules) != 0 {
		t.Fatalf("matched rules = %+v", result.MatchedRules)
	}
	if len(result.Completeness.Reasons) != 0 {
		t.Fatalf("completeness reasons = %+v", result.Completeness)
	}
}

// TestNormalizeInterruptedRecord 覆盖中断记录：状态码仍是 200，唯一的中断信号是 reqError，
// 正文被 Whistle 丢弃后必须报 body-missing 而不是“没有正文”。
func TestNormalizeInterruptedRecord(t *testing.T) {
	result := mustNormalize(t, interruptedRecord())
	if result.State != capture.StateAborted {
		t.Fatalf("state = %v, want aborted", result.State)
	}
	if result.Status == nil || *result.Status != 200 {
		t.Fatalf("status = %v（中断不能靠状态码判断）", result.Status)
	}
	if !hasReason(result, capture.ReasonBodyMissing) {
		t.Fatalf("interrupted body should be body-missing: %+v", result.Completeness)
	}
	if result.Response == nil || result.Response.Body.State != capture.BodyUnavailable {
		t.Fatalf("response body = %+v", result.Response)
	}
	if result.Request.Body.State != capture.BodyAbsent {
		t.Fatalf("request body = %+v", result.Request.Body)
	}
	if len(result.MetadataIssues) != 0 {
		t.Fatalf("metadata issues = %+v", result.MetadataIssues)
	}
}

// TestNormalizeCaptureErrorRecord 覆盖 MITM 握手失败：captureError 是 aborted sentinel，
// 不是 metadata 截断；隧道记录保留 host:port 原文且没有 domain。
func TestNormalizeCaptureErrorRecord(t *testing.T) {
	result := mustNormalize(t, captureErrorRecord())
	if result.State != capture.StateAborted {
		t.Fatalf("state = %v, want aborted", result.State)
	}
	if !result.Tunnel {
		t.Fatalf("tunnel = false")
	}
	if result.Status != nil {
		t.Fatalf("captureError status = %v, want nil", *result.Status)
	}
	if result.URL == nil || *result.URL != "w2x-probe-tls.invalid:443" {
		t.Fatalf("url = %v", result.URL)
	}
	if result.Domain != nil {
		t.Fatalf("domain = %v, want nil", *result.Domain)
	}
	if hasIssue(result, capture.IssueFieldStatusCode, capture.IssueInvalidValue) {
		t.Fatalf("captureError must not be reported as invalid status: %+v", result.MetadataIssues)
	}
	if len(result.MatchedRules) != 2 {
		t.Fatalf("matched rules = %+v", result.MatchedRules)
	}
	for _, rule := range result.MatchedRules {
		if rule.Scope != capture.ScopeSession {
			t.Fatalf("rule scope = %v", rule.Scope)
		}
	}
}

// TestNormalizeAbortedStatusString 覆盖 abortRes 规则写的字符串状态码：它是 invalid-value，
// 不是类型不符，也不能让规范化失败。
func TestNormalizeAbortedStatusString(t *testing.T) {
	record := interruptedRecord()
	record.Res.StatusCode = text("aborted (200)")
	result := mustNormalize(t, record)
	if result.Status != nil {
		t.Fatalf("status = %v, want nil", *result.Status)
	}
	if !hasIssue(result, capture.IssueFieldStatusCode, capture.IssueInvalidValue) {
		t.Fatalf("status issue = %+v", result.MetadataIssues)
	}
	if result.State != capture.StateAborted {
		t.Fatalf("state = %v", result.State)
	}
}

// TestNormalizeZeroLengthRecords 覆盖 harness 在宿主机上采到的零长正文记录形状。
//
// 依据契约 §10 的实测表：零长正文的 `body` 有 `false`、`null`、`""` 三种取值，该侧 `size` 为 0，
// 且没有 `base64`/`unzipSize` 键；`body:null` 来自 data.js 的 `formatBuffer(null)`。以前这些记录
// 落到 `unavailable` + `body-missing`，合法空正文被标成 incomplete；现在必须是 `empty` + complete。
// 唯一例外是 framing 已证明没有正文的一侧（GET 请求侧）：它保持 `absent`。
func TestNormalizeZeroLengthRecords(t *testing.T) {
	cases := []struct {
		name            string
		method          string
		status          float64
		requestHeaders  []getdata.HeaderField
		requestBody     getdata.Body
		responseBody    getdata.Body
		wantRequestBody capture.BodyState
	}{
		{
			// 宿主机实测第 1 行：GET（无正文）→ 200 Content-Length: 0，
			// req `size:0, body:false`、res `size:0, body:null`。
			name:   "GET without body",
			method: "GET",
			status: 200,
			requestHeaders: []getdata.HeaderField{
				hf("host", "127.0.0.1:63817"),
			},
			requestBody:     getdata.Body{Text: flag(false), Size: number(0)},
			responseBody:    getdata.Body{Text: getdata.NullField(), Size: number(0)},
			wantRequestBody: capture.BodyAbsent,
		},
		{
			// 宿主机实测第 2 行：POST 空正文（Content-Length: 0）→ 200 Content-Length: 0，
			// 两侧都是 `size:0, body:null`。
			name:   "POST with empty body",
			method: "POST",
			status: 200,
			requestHeaders: []getdata.HeaderField{
				hf("host", "127.0.0.1:63817"),
				hf("content-length", "0"),
			},
			requestBody:     getdata.Body{Text: getdata.NullField(), Size: number(0)},
			responseBody:    getdata.Body{Text: getdata.NullField(), Size: number(0)},
			wantRequestBody: capture.BodyEmpty,
		},
		{
			// 宿主机实测第 3 行：DELETE（无 Content-Length）→ 301 Content-Length: 0，
			// req `size:0, body:null`、res `size:0, body:false`。
			name:   "DELETE without content length with 301",
			method: "DELETE",
			status: 301,
			requestHeaders: []getdata.HeaderField{
				hf("host", "127.0.0.1:63817"),
			},
			requestBody:     getdata.Body{Text: getdata.NullField(), Size: number(0)},
			responseBody:    getdata.Body{Text: flag(false), Size: number(0)},
			wantRequestBody: capture.BodyEmpty,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			record := plainRecord()
			record.Req = &getdata.RequestSide{
				Method:  text(testCase.method),
				Headers: headerBlock(nil, testCase.requestHeaders...),
				Body:    testCase.requestBody,
			}
			record.Res = &getdata.ResponseSide{
				StatusCode: number(testCase.status),
				Headers:    headerBlock(nil, hf("content-length", "0")),
				Body:       testCase.responseBody,
			}
			result := mustNormalize(t, record)

			if result.State != capture.StateComplete {
				t.Fatalf("state = %v, completeness = %+v", result.State, result.Completeness)
			}
			if len(result.Completeness.Reasons) != 0 {
				t.Fatalf("completeness reasons = %+v", result.Completeness.Reasons)
			}
			if result.Request.Body.State != testCase.wantRequestBody {
				t.Fatalf("request body = %+v, want %q", result.Request.Body, testCase.wantRequestBody)
			}
			if testCase.wantRequestBody != capture.BodyEmpty {
				return
			}
			for side, body := range map[string]capture.Body{
				"request":  result.Request.Body,
				"response": result.Response.Body,
			} {
				if body.State != capture.BodyEmpty {
					t.Fatalf("%s body = %+v, want empty", side, body)
				}
				if body.TotalBytes == nil || *body.TotalBytes != 0 || body.StoredBytes != 0 {
					t.Fatalf("%s body = %+v, want zero bytes", side, body)
				}
			}
		})
	}
}

// TestNormalizeInterruptedNullBody 覆盖中断记录写成 `body:null` + `size:0`：契约 §8 的终局失败事实
// 不能被“0 字节正文”的形状升级成 empty。
func TestNormalizeInterruptedNullBody(t *testing.T) {
	record := interruptedRecord()
	// 用 POST 让 framing 不证明请求侧没有正文：这样中断记录只能靠 zeroLengthSafe 阻止升级，
	// 而不是被 GET 的 absent 分支提前决定。
	record.Req.Method = text("POST")
	record.Req.Headers = headerBlock(nil, hf("host", "127.0.0.1:63817"), hf("content-length", "0"))
	record.Req.Body = getdata.Body{Text: getdata.NullField(), Size: number(0)}
	result := mustNormalize(t, record)

	if result.State != capture.StateAborted {
		t.Fatalf("state = %v, want aborted", result.State)
	}
	if result.Request.Body.State == capture.BodyEmpty {
		t.Fatal("interrupted null body must not be classified as empty")
	}
	if result.Request.Body.State != capture.BodyUnavailable {
		t.Fatalf("request body = %+v, want unavailable", result.Request.Body)
	}
	if !hasReason(result, capture.ReasonBodyMissing) {
		t.Fatalf("completeness = %+v, want body-missing", result.Completeness)
	}
}

// TestNormalizeDroppedBodies 覆盖正文被整段丢弃：base64 缺失但 size 仍是完整字节数，
// 必须报 unavailable + body-missing，不能伪装成 absent/empty。
func TestNormalizeDroppedBodies(t *testing.T) {
	record := plainRecord()
	record.Req = &getdata.RequestSide{
		Method:  text("POST"),
		Headers: headerBlock(nil, hf("content-length", "3145728")),
		Body:    getdata.Body{Text: flag(false), Size: number(3145728)},
	}
	record.Res = &getdata.ResponseSide{
		StatusCode: number(200),
		Headers:    headerBlock(nil, hf("content-type", "application/octet-stream")),
		Body:       getdata.Body{Text: flag(false), Size: number(3145728)},
	}
	result := mustNormalize(t, record)
	if result.State != capture.StateIncomplete {
		t.Fatalf("state = %v", result.State)
	}
	if result.Request.Body.State != capture.BodyUnavailable {
		t.Fatalf("request body = %+v", result.Request.Body)
	}
	if result.Response.Body.State != capture.BodyUnavailable {
		t.Fatalf("response body = %+v", result.Response.Body)
	}
	if !hasReason(result, capture.ReasonBodyMissing) {
		t.Fatalf("dropped body should be body-missing: %+v", result.Completeness)
	}
}

// TestNormalizeGzipErrorStackBody 覆盖解压失败：body 是错误栈字符串，没有 base64。
func TestNormalizeGzipErrorStackBody(t *testing.T) {
	stack := "Error: incorrect header check\n    at Zlib.zlibOnError (node:zlib:183:17)"
	record := plainRecord()
	record.Req = &getdata.RequestSide{
		Method:  text("POST"),
		Headers: headerBlock(nil, hf("content-encoding", "gzip")),
		Body:    getdata.Body{Text: text(stack), Size: number(12)},
	}
	result := mustNormalize(t, record)
	if result.State != capture.StateComplete {
		t.Fatalf("state = %v, completeness = %+v", result.State, result.Completeness)
	}
	if result.Request.Body.State != capture.BodyAvailable {
		t.Fatalf("request body = %+v", result.Request.Body)
	}
	if string(result.Request.Body.Payload.Bytes) != stack {
		t.Fatalf("request bytes = %q", result.Request.Body.Payload.Bytes)
	}
}

// TestNormalizeLargeBodyOnlyChecksLength 覆盖 16 MiB 正文（Whistle BigData 上限，等于不丢）：
// 只断言长度与截断事实，不把 22 MB base64 写进日志。
func TestNormalizeLargeBodyOnlyChecksLength(t *testing.T) {
	const totalBytes = 16 << 20
	// "AAAA" 重复 5,592,405 次编码 3*5,592,405 = 16,777,215 字节，再加 "AA==" 编码 1 字节。
	encoded := strings.Repeat("AAAA", totalBytes/3) + "AA=="
	if len(encoded) != 22_369_624 {
		t.Fatalf("base64 length = %d", len(encoded))
	}
	record := plainRecord()
	record.Res.Body = getdata.Body{
		Text:   text(""),
		Base64: text(encoded),
		Size:   number(totalBytes),
	}
	result := mustNormalize(t, record)
	body := result.Response.Body
	if body.State != capture.BodyTruncated {
		t.Fatalf("body state = %v", body.State)
	}
	if body.TotalBytes == nil || *body.TotalBytes != totalBytes {
		t.Fatalf("totalBytes = %v", body.TotalBytes)
	}
	if body.StoredBytes != 3<<20 || len(body.Payload.Bytes) != 3<<20 {
		t.Fatalf("storedBytes = %d, payload = %d", body.StoredBytes, len(body.Payload.Bytes))
	}
	if !hasReason(result, capture.ReasonResponseBodyTruncated) {
		t.Fatalf("completeness = %+v", result.Completeness)
	}
}

// TestNormalizeMissingRequiredFacts 覆盖规范化层判定“单条记录不可用”的三个字段：
// 适配器把事实原样交给它，由它返回 NormalizationError。
func TestNormalizeMissingRequiredFacts(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*getdata.Record)
		path   string
	}{
		{name: "empty id", mutate: func(record *getdata.Record) { record.ID = "" }, path: "$.id"},
		{name: "missing startTime", mutate: func(record *getdata.Record) { record.StartTime = getdata.Field{} }, path: "$.startTime"},
		{name: "startTime wrong type", mutate: func(record *getdata.Record) { record.StartTime = text("100") }, path: "$.startTime"},
		{name: "missing req", mutate: func(record *getdata.Record) { record.Req = nil }, path: "$.req"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			record := plainRecord()
			testCase.mutate(&record)
			_, err := capture.Normalize(FromRecord(record), capture.DefaultLimits())
			var normalizationErr *capture.NormalizationError
			if !errors.As(err, &normalizationErr) {
				t.Fatalf("expected NormalizationError, got %v", err)
			}
			if normalizationErr.Path != testCase.path {
				t.Fatalf("path = %q, want %q", normalizationErr.Path, testCase.path)
			}
			if normalizationErr.Reason != capture.NormalizationRequiredFieldInvalid {
				t.Fatalf("reason = %q", normalizationErr.Reason)
			}
		})
	}
}

// TestHeadersKeepObservedOrder 覆盖 headers 顺序与原始拼写：映射不能重排或丢掉 rawHeaderNames。
func TestHeadersKeepObservedOrder(t *testing.T) {
	record := plainRecord()
	record.Req.Headers = headerBlock(
		map[string]string{"z-last": "Z-Last", "a-first": "A-First", "m-middle": "M-Middle"},
		hf("z-last", "1"),
		hf("a-first", "2"),
		hf("m-middle", "3", "4"),
	)
	result := mustNormalize(t, record)
	entries := result.Request.Headers.Entries
	if len(entries) != 4 {
		t.Fatalf("entries = %+v", entries)
	}
	if entries[0].Name != "z-last" || entries[1].Name != "a-first" || entries[2].Name != "m-middle" || entries[3].Name != "m-middle" {
		t.Fatalf("entry order = %+v", entries)
	}
	if entries[0].OriginalName != "Z-Last" || entries[2].OriginalName != "M-Middle" {
		t.Fatalf("original names = %+v", entries)
	}
}

// TestHeadersMissingAndInvalid 覆盖“headers 缺失”与“单个值类型不符”两种事实。
func TestHeadersMissingAndInvalid(t *testing.T) {
	record := plainRecord()
	record.Req.Headers = getdata.HeaderBlock{}
	result := mustNormalize(t, record)
	if result.Request.Headers.State != capture.HeaderUnavailable {
		t.Fatalf("request headers = %+v", result.Request.Headers)
	}
	if !hasReason(result, capture.ReasonHeadersMissing) {
		t.Fatalf("completeness = %+v", result.Completeness)
	}

	record = plainRecord()
	record.Res.Headers = headerBlock(nil,
		hf("content-type", "text/plain"),
		getdata.HeaderField{Name: "x-broken", Invalid: true},
		hf("x-after", "still-observed"),
	)
	result = mustNormalize(t, record)
	if !result.Response.Headers.Truncated {
		t.Fatalf("invalid header value should truncate the block: %+v", result.Response.Headers)
	}
	if len(result.Response.Headers.Entries) != 1 || result.Response.Headers.Entries[0].Name != "content-type" {
		t.Fatalf("entries = %+v", result.Response.Headers.Entries)
	}
	if !hasReason(result, capture.ReasonResponseHeadersTruncated) {
		t.Fatalf("completeness = %+v", result.Completeness)
	}
}

// TestRulesMissingAndTruncated 覆盖 rules 缺失与坏条目：缺失是“未知”，坏条目是截断。
func TestRulesMissingAndTruncated(t *testing.T) {
	record := plainRecord()
	record.Rules = getdata.Rules{}
	result := mustNormalize(t, record)
	if !hasReason(result, capture.ReasonRulesMissing) {
		t.Fatalf("completeness = %+v", result.Completeness)
	}
	if len(result.MatchedRules) != 0 {
		t.Fatalf("matched rules = %+v", result.MatchedRules)
	}

	record = plainRecord()
	record.Rules = getdata.Rules{Present: true, Groups: []getdata.RuleGroup{
		{Operator: "host", Top: getdata.RuleEntry{Invalid: true}},
		{Operator: "reqHeaders", Top: getdata.RuleEntry{
			File:       text("File: w2x-record-active-managed"),
			RawPattern: text("127.0.0.1:63817"),
			Raw:        text("127.0.0.1:63817 reqHeaders://x=1"),
		}},
	}}
	result = mustNormalize(t, record)
	if !hasReason(result, capture.ReasonRulesTruncated) {
		t.Fatalf("completeness = %+v", result.Completeness)
	}
	if len(result.MatchedRules) != 1 || result.MatchedRules[0].Operator != "reqHeaders" {
		t.Fatalf("matched rules = %+v", result.MatchedRules)
	}
	if result.MatchedRules[0].Scope != capture.ScopeRecord {
		t.Fatalf("scope = %v", result.MatchedRules[0].Scope)
	}
}

// TestHeadersCopyIsIndependent 证明映射复制了 headers 与 rawNames：之后修改适配器记录不能
// 改写已经映射出来的 Source。
func TestHeadersCopyIsIndependent(t *testing.T) {
	record := plainRecord()
	source := FromRecord(record)
	record.Req.Headers.Fields[0].Name = "mutated"
	record.Req.Headers.RawNames["host"] = "Mutated"
	if source.Request.Headers.Fields[0].Name != "host" {
		t.Fatalf("fields alias the record: %+v", source.Request.Headers.Fields)
	}
	if source.Request.Headers.RawNames["host"] != "Host" {
		t.Fatalf("raw names alias the record: %+v", source.Request.Headers.RawNames)
	}
}
