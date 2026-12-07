package getdata

import (
	"strings"
	"testing"
)

// fullRecordJSON 是 2.10.9 完整记录的真实形状（含探针观察到的可选字段）；测试只改变
// 单个字段来观察校验或保留行为。
const fullRecordJSON = `{
	"id":"100-001",
	"url":"http://127.0.0.1:1/api?q=1",
	"startTime":100,
	"dnsTime":101,
	"httpsTime":101,
	"requestTime":102,
	"responseTime":103,
	"endTime":104,
	"ttfb":3,
	"errMsg":"upstream said no",
	"req":{
		"method":"POST",
		"ip":"203.0.113.8",
		"port":63861,
		"httpVersion":"1.1",
		"headers":{"content-type":"text/plain","set-cookie":["a=1","b=2"]},
		"rawHeaderNames":{"content-type":"Content-Type","set-cookie":"Set-Cookie"},
		"trailers":{"x-trailer":"t"},
		"rawTrailerNames":{"x-trailer":"X-Trailer"},
		"base64":"cmVx",
		"size":3
	},
	"res":{
		"statusCode":201,
		"headers":{"content-type":"application/json"},
		"rawHeaderNames":{"content-type":"Content-Type"},
		"base64":"cmVz",
		"unzipSize":9,
		"size":3
	},
	"rules":{
		"reqHeaders":{
			"raw":"127.0.0.1:1 reqHeaders://x-w2x-session=1",
			"rawPattern":"127.0.0.1:1",
			"file":"File: w2x-session-managed"
		}
	},
	"reqError":false,
	"resError":true
}`

// interruptedRecordJSON 是上游在响应头之后断开时的真实记录形状：statusCode 仍是数字 200，
// 中断只体现在 reqError 与 body="aborted" 上。
const interruptedRecordJSON = `{
	"id":"100-002",
	"url":"http://127.0.0.1:63817/abort",
	"startTime":200,
	"dnsTime":201,
	"requestTime":202,
	"responseTime":203,
	"endTime":204,
	"ttfb":3,
	"req":{"method":"GET","ip":"127.0.0.1","headers":{"host":"127.0.0.1:63817"},"body":"aborted","size":0},
	"res":{"statusCode":200,"headers":{"content-type":"text/plain"},"size":16},
	"reqError":true,
	"rules":{},
	"rulesHeaders":{}
}`

// connectTunnelJSON 是 IP host HTTPS 隧道（不 MITM）的 CONNECT 记录形状：url 是 host:port，
// 没有 scheme，也没有 req.size/body。
const connectTunnelJSON = `{
	"id":"100-003",
	"url":"127.0.0.1:59494",
	"startTime":300,
	"isHttps":true,
	"req":{"method":"CONNECT","headers":{"host":"127.0.0.1:59494"},"port":"59494"},
	"res":{"statusCode":200,"headers":{"proxy-agent":"Whistle"}}
}`

// captureErrorJSON 是 MITM 握手失败留下的隧道记录：statusCode 是字符串 sentinel，
// res 没有 ip/port，rules 里能看到命中的规则。
const captureErrorJSON = `{
	"id":"100-004",
	"url":"w2x-probe-tls.invalid:443",
	"startTime":400,
	"isHttps":true,
	"captureError":true,
	"reqError":true,
	"req":{"method":"CONNECT","headers":{},"body":"aborted"},
	"res":{"statusCode":"captureError","headers":{}},
	"rules":{
		"enable":{"raw":"w2x-probe-tls.invalid enable://capture","rawPattern":"w2x-probe-tls.invalid","file":"File: w2x-session-managed"},
		"host":{"raw":"w2x-probe-tls.invalid host://127.0.0.1:59494","rawPattern":"w2x-probe-tls.invalid","file":"File: w2x-session-managed"}
	}
}`

func TestParseDiscoverResponse(t *testing.T) {
	request := mustDiscover(t, "0", 5, nil)
	response := mustParse(t, `{"ec":0,"data":{
		"newIds":["100-001"],
		"ids":[],
		"data":{"100-001":`+fullRecordJSON+`},
		"lastId":"100-001",
		"endId":"100-001",
		"hasNew":false
	}}`, request)

	if response.Kind != KindDiscover || len(response.NewIDs) != 1 || response.NewIDs[0] != "100-001" {
		t.Fatalf("unexpected new ids: %+v", response)
	}
	if response.PageSize != 5 {
		t.Fatalf("page size = %d, want 5", response.PageSize)
	}
	if response.LastID == nil || *response.LastID != "100-001" {
		t.Fatalf("lastId = %v", response.LastID)
	}
	if response.EndID == nil || *response.EndID != "100-001" {
		t.Fatalf("endId = %v", response.EndID)
	}
	if response.HasNew == nil || *response.HasNew {
		t.Fatalf("hasNew = %v", response.HasNew)
	}
	record := response.Records["100-001"]
	if text, ok := record.URL.Text(); !ok || text != "http://127.0.0.1:1/api?q=1" {
		t.Fatalf("url = %+v", record.URL)
	}
	if record.IsHTTPS {
		t.Fatalf("isHttps should default to false when absent")
	}
	wantNumber(t, record.StartTime, 100)
	wantNumber(t, record.EndTime, 104)
	wantNumber(t, record.DNSTime, 101)
	wantNumber(t, record.HTTPSTime, 101)
	wantNumber(t, record.RequestTime, 102)
	wantNumber(t, record.ResponseTime, 103)
	wantNumber(t, record.TTFB, 3)
	wantText(t, record.ErrMsg, "upstream said no")
	if record.ReqError || !record.ResError {
		t.Fatalf("error flags = req:%v res:%v", record.ReqError, record.ResError)
	}

	requestSide := record.Req
	if requestSide == nil {
		t.Fatalf("req missing")
	}
	wantText(t, requestSide.Method, "POST")
	wantText(t, requestSide.IP, "203.0.113.8")
	wantText(t, requestSide.HTTPVersion, "1.1")
	wantNumber(t, requestSide.Body.Size, 3)
	wantText(t, requestSide.Body.Base64, "cmVx")
	if got := headerValues(requestSide.Headers, "set-cookie"); len(got) != 2 || got[0] != "a=1" || got[1] != "b=2" {
		t.Fatalf("req headers = %+v", requestSide.Headers.Fields)
	}
	if requestSide.Headers.RawNames["content-type"] != "Content-Type" {
		t.Fatalf("req rawHeaderNames = %v", requestSide.Headers.RawNames)
	}
	if got := headerValues(requestSide.Trailers, "x-trailer"); len(got) != 1 || got[0] != "t" {
		t.Fatalf("req trailers = %+v", requestSide.Trailers.Fields)
	}
	if requestSide.Trailers.RawNames["x-trailer"] != "X-Trailer" {
		t.Fatalf("req rawTrailerNames = %v", requestSide.Trailers.RawNames)
	}

	responseSide := record.Res
	if responseSide == nil {
		t.Fatalf("res missing")
	}
	wantNumber(t, responseSide.StatusCode, 201)
	wantText(t, responseSide.Body.Base64, "cmVz")
	wantNumber(t, responseSide.Body.UnzipSize, 9)

	if !record.Rules.Present || len(record.Rules.Groups) != 1 {
		t.Fatalf("rules = %+v", record.Rules)
	}
	group := record.Rules.Groups[0]
	if group.Operator != "reqHeaders" || group.Top.Invalid {
		t.Fatalf("rule group = %+v", group)
	}
	wantText(t, group.Top.File, "File: w2x-session-managed")
	wantText(t, group.Top.RawPattern, "127.0.0.1:1")
	wantText(t, group.Top.Raw, "127.0.0.1:1 reqHeaders://x-w2x-session=1")
}

func TestParseDiscoverOptionalFieldsAbsent(t *testing.T) {
	request := mustDiscover(t, "0", 5, nil)
	response := mustParse(t, `{"ec":0,"data":{
		"newIds":[],
		"ids":[],
		"data":{}
	}}`, request)
	if response.LastID != nil || response.EndID != nil || response.HasNew != nil || response.ComposerTime != nil {
		t.Fatalf("absent optionals should stay nil: %+v", response)
	}
	if len(response.Records) != 0 || len(response.MissingRefreshIDs) != 0 {
		t.Fatalf("unexpected records: %+v", response)
	}
}

func TestParseResponseShapeErrors(t *testing.T) {
	request := mustDiscover(t, "0", 5, nil)
	cases := []struct {
		name string
		json string
		path string
	}{
		{name: "top not object", json: `[]`, path: "$"},
		{name: "empty body", json: ``, path: "$"},
		{name: "trailing garbage", json: `{"ec":0,"data":{"newIds":[],"ids":[],"data":{}}}x`, path: "$"},
		{name: "ec missing", json: `{"data":{}}`, path: "$.ec"},
		{name: "ec nonzero", json: `{"ec":1,"data":{}}`, path: "$.ec"},
		{name: "ec string", json: `{"ec":"0","data":{}}`, path: "$.ec"},
		{name: "data missing", json: `{"ec":0}`, path: "$.data"},
		{name: "data null", json: `{"ec":0,"data":null}`, path: "$.data"},
		{name: "newIds missing", json: `{"ec":0,"data":{"ids":[],"data":{}}}`, path: "$.data.newIds"},
		{name: "newIds null", json: `{"ec":0,"data":{"newIds":null,"ids":[],"data":{}}}`, path: "$.data.newIds"},
		{name: "newIds wrong element", json: `{"ec":0,"data":{"newIds":[1],"ids":[],"data":{}}}`, path: "$.data.newIds"},
		{name: "newIds duplicate", json: `{"ec":0,"data":{"newIds":["100-001","100-001"],"ids":[],"data":{"100-001":` + fullRecordJSON + `}}}`, path: "$.data.newIds"},
		{name: "newIds exceeds count", json: `{"ec":0,"data":{"newIds":["1-a","1-b","1-c","1-d","1-e","1-f"],"ids":[],"data":{}}}`, path: "$.data.newIds"},
		{name: "ids missing", json: `{"ec":0,"data":{"newIds":[],"data":{}}}`, path: "$.data.ids"},
		{name: "ids null", json: `{"ec":0,"data":{"newIds":[],"ids":null,"data":{}}}`, path: "$.data.ids"},
		{name: "ids echo mismatch", json: `{"ec":0,"data":{"newIds":[],"ids":["100-009"],"data":{}}}`, path: "$.data.ids"},
		{name: "data map missing", json: `{"ec":0,"data":{"newIds":[],"ids":[]}}`, path: "$.data.data"},
		{name: "data map null", json: `{"ec":0,"data":{"newIds":[],"ids":[],"data":null}}`, path: "$.data.data"},
		{name: "lastId null", json: `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"lastId":null}}`, path: "$.data.lastId"},
		{name: "lastId mismatch", json: `{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":` + fullRecordJSON + `},"lastId":"100-002"}}`, path: "$.data.lastId"},
		{name: "lastId without newIds", json: `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"lastId":"100-001"}}`, path: "$.data.lastId"},
		{name: "endId null", json: `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":null}}`, path: "$.data.endId"},
		{name: "endId empty", json: `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":""}}`, path: "$.data.endId"},
		{name: "endId wrong type", json: `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":7}}`, path: "$.data.endId"},
		{name: "hasNew null", json: `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"hasNew":null}}`, path: "$.data.hasNew"},
		{name: "hasNew wrong type", json: `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"hasNew":"true"}}`, path: "$.data.hasNew"},
		{name: "composerTime in discover", json: `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"composerTime":{"startTime":1}}}`, path: "$.data.composerTime"},
		{name: "missing new record", json: `{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{},"lastId":"100-001"}}`, path: "$.data.data"},
		{name: "record not requested", json: `{"ec":0,"data":{"newIds":[],"ids":[],"data":{"100-001":` + fullRecordJSON + `}}}`, path: "$.data.data"},
		// 记录表里的重复 ID 不能让后一个静默覆盖前一个：否则调用方无法判断读到的是哪一条。
		{name: "duplicate record key", json: `{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":` + fullRecordJSON + `,"100-001":` + fullRecordJSON + `},"lastId":"100-001"}}`, path: "$.data.data"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, parseErr := parseResponse([]byte(testCase.json), request)
			assertError(t, parseErr, ReasonResponseInvalid, testCase.path)
		})
	}
}

// TestParseRecordIdentityErrors 覆盖仍然让整页失败的记录级形状：记录不是对象，或记录表的
// key 与 id 不一致。这两者是记录身份，适配器没有单条错误通道能表达。
func TestParseRecordIdentityErrors(t *testing.T) {
	request := mustDiscover(t, "0", 5, nil)
	cases := []struct {
		name   string
		record string
		path   string
	}{
		{name: "record not object", record: `null`, path: "$.data.data[id]"},
		{name: "record array", record: `[]`, path: "$.data.data[id]"},
		{name: "id missing", record: `{"url":"http://x","startTime":100,"req":{"method":"GET"},"res":{}}`, path: "$.data.data[id].id"},
		{name: "id null", record: `{"id":null,"url":"http://x","startTime":100,"req":{"method":"GET"},"res":{}}`, path: "$.data.data[id].id"},
		{name: "id empty", record: `{"id":"","url":"http://x","startTime":100,"req":{"method":"GET"},"res":{}}`, path: "$.data.data[id].id"},
		{name: "id mismatch", record: `{"id":"100-002","url":"http://x","startTime":100,"req":{"method":"GET"},"res":{}}`, path: "$.data.data[id].id"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			body := `{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":` + testCase.record + `},"lastId":"100-001"}}`
			_, parseErr := parseResponse([]byte(body), request)
			assertError(t, parseErr, ReasonResponseInvalid, testCase.path)
		})
	}
}

// TestParseRecordLooseFields 证明单条记录里的缺失、null 与类型不符不再让整页失败：
// 三种事实分别保留为不同的 Field，交给规范化层判定。
func TestParseRecordLooseFields(t *testing.T) {
	cases := []struct {
		name   string
		record string
		check  func(t *testing.T, record Record)
	}{
		{
			name:   "url missing",
			record: `{"id":"100-001","startTime":1,"req":{"method":"GET"},"res":{}}`,
			check:  func(t *testing.T, record Record) { wantMissing(t, record.URL) },
		},
		{
			name:   "url null",
			record: `{"id":"100-001","url":null,"startTime":1,"req":{"method":"GET"},"res":{}}`,
			check:  func(t *testing.T, record Record) { wantKind(t, record.URL, FieldNull) },
		},
		{
			name:   "url wrong type",
			record: `{"id":"100-001","url":42,"startTime":1,"req":{"method":"GET"},"res":{}}`,
			check:  func(t *testing.T, record Record) { wantKind(t, record.URL, FieldNumber) },
		},
		{
			name:   "startTime missing",
			record: `{"id":"100-001","url":"http://x","req":{"method":"GET"},"res":{}}`,
			check:  func(t *testing.T, record Record) { wantMissing(t, record.StartTime) },
		},
		{
			name:   "startTime null",
			record: `{"id":"100-001","url":"http://x","startTime":null,"req":{"method":"GET"},"res":{}}`,
			check:  func(t *testing.T, record Record) { wantKind(t, record.StartTime, FieldNull) },
		},
		{
			name:   "startTime string",
			record: `{"id":"100-001","url":"http://x","startTime":"100","req":{"method":"GET"},"res":{}}`,
			check:  func(t *testing.T, record Record) { wantText(t, record.StartTime, "100") },
		},
		{
			name:   "endTime null stays distinguishable",
			record: `{"id":"100-001","url":"http://x","startTime":1,"endTime":null,"req":{"method":"GET"},"res":{}}`,
			check:  func(t *testing.T, record Record) { wantKind(t, record.EndTime, FieldNull) },
		},
		{
			name:   "timing wrong types",
			record: `{"id":"100-001","url":"http://x","startTime":1,"dnsTime":"x","ttfb":null,"req":{"method":"GET"},"res":{}}`,
			check: func(t *testing.T, record Record) {
				wantText(t, record.DNSTime, "x")
				wantKind(t, record.TTFB, FieldNull)
			},
		},
		{
			name:   "isHttps wrong type is not fatal",
			record: `{"id":"100-001","url":"http://x","startTime":1,"isHttps":"yes","req":{"method":"GET"},"res":{}}`,
			check: func(t *testing.T, record Record) {
				if record.IsHTTPS {
					t.Fatalf("isHttps string must not become true")
				}
			},
		},
		{
			name:   "req missing",
			record: `{"id":"100-001","url":"http://x","startTime":1,"res":{}}`,
			check: func(t *testing.T, record Record) {
				if record.Req != nil {
					t.Fatalf("req = %+v", record.Req)
				}
			},
		},
		{
			name:   "req not object",
			record: `{"id":"100-001","url":"http://x","startTime":1,"req":"nope","res":{}}`,
			check: func(t *testing.T, record Record) {
				if record.Req != nil {
					t.Fatalf("req = %+v", record.Req)
				}
			},
		},
		{
			name:   "method missing and headers null",
			record: `{"id":"100-001","url":"http://x","startTime":1,"req":{"headers":null},"res":{}}`,
			check: func(t *testing.T, record Record) {
				wantMissing(t, record.Req.Method)
				if record.Req.Headers.Present {
					t.Fatalf("null headers must not be present: %+v", record.Req.Headers)
				}
			},
		},
		{
			name:   "header value wrong type",
			record: `{"id":"100-001","url":"http://x","startTime":1,"req":{"method":"GET","headers":{"x":1,"y":["a",2],"z":null}},"res":{}}`,
			check: func(t *testing.T, record Record) {
				for _, name := range []string{"x", "y", "z"} {
					field := headerField(t, record.Req.Headers, name)
					if !field.Invalid {
						t.Fatalf("header %q should be invalid: %+v", name, field)
					}
				}
			},
		},
		{
			name:   "base64 null and body false",
			record: `{"id":"100-001","url":"http://x","startTime":1,"req":{"method":"GET","base64":null,"body":false,"size":10},"res":{}}`,
			check: func(t *testing.T, record Record) {
				wantKind(t, record.Req.Body.Base64, FieldNull)
				wantKind(t, record.Req.Body.Text, FieldBool)
				wantNumber(t, record.Req.Body.Size, 10)
			},
		},
		{
			name:   "res missing",
			record: `{"id":"100-001","url":"http://x","startTime":1,"req":{"method":"GET"}}`,
			check: func(t *testing.T, record Record) {
				if record.Res != nil {
					t.Fatalf("res = %+v", record.Res)
				}
			},
		},
		{
			name:   "statusCode is not validated by the adapter",
			record: `{"id":"100-001","url":"http://x","startTime":1,"req":{"method":"GET"},"res":{"statusCode":"abc"}}`,
			check:  func(t *testing.T, record Record) { wantText(t, record.Res.StatusCode, "abc") },
		},
		{
			name:   "statusCode null",
			record: `{"id":"100-001","url":"http://x","startTime":1,"req":{"method":"GET"},"res":{"statusCode":null}}`,
			check:  func(t *testing.T, record Record) { wantKind(t, record.Res.StatusCode, FieldNull) },
		},
		{
			name:   "statusCode numeric string",
			record: `{"id":"100-001","url":"http://x","startTime":1,"req":{"method":"GET"},"res":{"statusCode":"404"}}`,
			check:  func(t *testing.T, record Record) { wantText(t, record.Res.StatusCode, "404") },
		},
		{
			name:   "statusCode fractional number",
			record: `{"id":"100-001","url":"http://x","startTime":1,"req":{"method":"GET"},"res":{"statusCode":200.5}}`,
			check:  func(t *testing.T, record Record) { wantNumber(t, record.Res.StatusCode, 200.5) },
		},
		{
			name:   "error flags wrong type are not fatal",
			record: `{"id":"100-001","url":"http://x","startTime":1,"req":{"method":"GET"},"res":{},"reqError":"true","captureError":1}`,
			check: func(t *testing.T, record Record) {
				if record.ReqError || record.CaptureError {
					t.Fatalf("non-boolean flags must stay false: %+v", record)
				}
			},
		},
		{
			name:   "rules not object",
			record: `{"id":"100-001","url":"http://x","startTime":1,"req":{"method":"GET"},"res":{},"rules":[]}`,
			check: func(t *testing.T, record Record) {
				if record.Rules.Present {
					t.Fatalf("rules array must not be present: %+v", record.Rules)
				}
			},
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			body := `{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":` + testCase.record + `},"lastId":"100-001"}}`
			response := mustParse(t, body, mustDiscover(t, "0", 5, nil))
			record, ok := response.Records["100-001"]
			if !ok {
				t.Fatalf("record not parsed")
			}
			testCase.check(t, record)
		})
	}
}

// TestParseInterruptionAndTunnelRecords 用 WP0 探针日志里的真实形状验证单条记录宽松解析：
// 中断、CONNECT 隧道、MITM captureError 与 abortRes 的字符串 statusCode 都不会让整页失败。
func TestParseInterruptionAndTunnelRecords(t *testing.T) {
	response := mustParse(t, `{"ec":0,"data":{
		"newIds":["100-002","100-003","100-004","100-005"],
		"ids":[],
		"data":{
			"100-002":`+interruptedRecordJSON+`,
			"100-003":`+connectTunnelJSON+`,
			"100-004":`+captureErrorJSON+`,
			"100-005":{"id":"100-005","url":"http://127.0.0.1:1/abortres","startTime":500,
				"req":{"method":"GET","body":"aborted","headers":{}},
				"res":{"statusCode":"aborted (200)","headers":{"content-type":"text/plain"}},
				"reqError":true}
		},
		"lastId":"100-005"
	}}`, mustDiscover(t, "0", 5, nil))

	interrupted := response.Records["100-002"]
	if !interrupted.ReqError || interrupted.ResError {
		t.Fatalf("interrupted flags = %+v", interrupted)
	}
	wantText(t, interrupted.Req.Body.Text, "aborted")
	wantNumber(t, interrupted.Req.Body.Size, 0)
	// 中断但响应头已到：statusCode 仍是真实数字，不能靠它判断中断。
	wantNumber(t, interrupted.Res.StatusCode, 200)
	wantNumber(t, interrupted.Res.Body.Size, 16)
	wantMissing(t, interrupted.Res.Body.Base64)
	if !interrupted.Rules.Present || len(interrupted.Rules.Groups) != 0 {
		t.Fatalf("interrupted rules = %+v", interrupted.Rules)
	}

	tunnel := response.Records["100-003"]
	if !tunnel.IsHTTPS {
		t.Fatalf("tunnel record lost isHttps: %+v", tunnel)
	}
	wantText(t, tunnel.URL, "127.0.0.1:59494")
	wantText(t, tunnel.Req.Method, "CONNECT")
	wantNumber(t, tunnel.Res.StatusCode, 200)
	if values := headerValues(tunnel.Res.Headers, "proxy-agent"); len(values) != 1 || values[0] != "Whistle" {
		t.Fatalf("tunnel res headers = %+v", tunnel.Res.Headers.Fields)
	}
	wantMissing(t, tunnel.Req.Body.Text)
	if tunnel.ReqError || tunnel.ResError || tunnel.CaptureError {
		t.Fatalf("healthy tunnel must not look aborted: %+v", tunnel)
	}

	captured := response.Records["100-004"]
	if !captured.CaptureError || !captured.IsHTTPS || !captured.ReqError {
		t.Fatalf("captureError flags = %+v", captured)
	}
	wantText(t, captured.Res.StatusCode, "captureError")
	wantText(t, captured.Req.Body.Text, "aborted")
	if len(captured.Rules.Groups) != 2 ||
		captured.Rules.Groups[0].Operator != "enable" ||
		captured.Rules.Groups[1].Operator != "host" {
		t.Fatalf("captureError rules = %+v", captured.Rules)
	}

	aborted := response.Records["100-005"]
	wantText(t, aborted.Res.StatusCode, "aborted (200)")
	if !aborted.ReqError {
		t.Fatalf("abortRes record lost reqError: %+v", aborted)
	}
	wantMissing(t, aborted.Res.Body.Size)
}

// TestParseDroppedBodyAndErrorStack 覆盖正文整段丢弃与解压失败的错误栈字符串：
// 两者都没有 base64，必须靠 body/size 的形状区分。
func TestParseDroppedBodyAndErrorStack(t *testing.T) {
	response := mustParse(t, `{"ec":0,"data":{
		"newIds":["100-006","100-007"],
		"ids":[],
		"data":{
			"100-006":{"id":"100-006","url":"http://127.0.0.1:1/big-response","startTime":600,
				"req":{"method":"GET","headers":{},"body":false,"size":0},
				"res":{"statusCode":200,"headers":{"content-type":"application/octet-stream"},"body":false,"size":3145728}},
			"100-007":{"id":"100-007","url":"http://127.0.0.1:1/corrupt-gzip","startTime":700,
				"req":{"method":"POST","headers":{"content-encoding":"gzip"},
					"body":"Error: incorrect header check\n    at Zlib.zlibOnError (node:zlib:183:17)","size":12},
				"res":{"statusCode":200,"headers":{}}}
		},
		"lastId":"100-007"
	}}`, mustDiscover(t, "0", 5, nil))

	dropped := response.Records["100-006"]
	body := dropped.Res.Body
	wantKind(t, body.Text, FieldBool)
	wantKind(t, body.Base64, FieldMissing)
	wantMissing(t, body.PreLen)
	wantNumber(t, body.Size, 3145728)

	failed := response.Records["100-007"]
	if text, ok := failed.Req.Body.Text.Text(); !ok || !strings.Contains(text, "Error:") {
		t.Fatalf("gzip error stack lost: %+v", failed.Req.Body.Text)
	}
	wantMissing(t, failed.Req.Body.Base64)
}

// TestParseRuleGroupsPreserveOrder 覆盖 rules 的 operator 顺序与 list 扁平化前提。
func TestParseRuleGroupsPreserveOrder(t *testing.T) {
	recordJSON := `{"id":"100-008","url":"http://x","startTime":1,"req":{"method":"GET"},"res":{},
		"rules":{
			"enable":{"raw":"a enable://capture","rawPattern":"a","file":"File: w2x-session-managed","list":[]},
			"reqHeaders":{"raw":"a reqHeaders://x=1","rawPattern":"a","file":"File: w2x-record-active-managed"},
			"host":{"raw":"a host://127.0.0.1","rawPattern":"a","file":"Default","list":[
				{"raw":"a host://127.0.0.1","rawPattern":"a","file":"Default"},
				"not-an-object",
				{"raw":"b host://127.0.0.2","rawPattern":"b"}
			]}
		}}`
	response := mustParse(t, `{"ec":0,"data":{"newIds":["100-008"],"ids":[],"data":{"100-008":`+recordJSON+`},"lastId":"100-008"}}`,
		mustDiscover(t, "0", 5, nil))
	rules := response.Records["100-008"].Rules
	if !rules.Present || len(rules.Groups) != 3 {
		t.Fatalf("rules = %+v", rules)
	}
	operators := []string{rules.Groups[0].Operator, rules.Groups[1].Operator, rules.Groups[2].Operator}
	if operators[0] != "enable" || operators[1] != "reqHeaders" || operators[2] != "host" {
		t.Fatalf("operator order = %v", operators)
	}
	// 空 list 回退到顶层条目，非空 list 取 list 且保留坏项占位。
	if len(rules.Groups[0].List) != 0 {
		t.Fatalf("empty list should fall back to top: %+v", rules.Groups[0])
	}
	if rules.Groups[1].Top.Invalid || rules.Groups[1].List != nil {
		t.Fatalf("single-value rule = %+v", rules.Groups[1])
	}
	if len(rules.Groups[2].List) != 3 || !rules.Groups[2].List[1].Invalid {
		t.Fatalf("list rules = %+v", rules.Groups[2])
	}
	wantText(t, rules.Groups[2].List[2].RawPattern, "b")
}

// TestParseHeadersPreserveOrder 证明 headers 保留 JSON 成员顺序：规范化依赖这个顺序做
// “完整条目前缀”截断。
func TestParseHeadersPreserveOrder(t *testing.T) {
	recordJSON := `{"id":"100-009","url":"http://x","startTime":1,
		"req":{"method":"GET","headers":{"z-last":"1","a-first":"2","m-middle":["3","4"]}},
		"res":{"statusCode":200,"headers":{}}}`
	response := mustParse(t, `{"ec":0,"data":{"newIds":["100-009"],"ids":[],"data":{"100-009":`+recordJSON+`},"lastId":"100-009"}}`,
		mustDiscover(t, "0", 5, nil))
	fields := response.Records["100-009"].Req.Headers.Fields
	if len(fields) != 3 {
		t.Fatalf("fields = %+v", fields)
	}
	if fields[0].Name != "z-last" || fields[1].Name != "a-first" || fields[2].Name != "m-middle" {
		t.Fatalf("header order = %v", []string{fields[0].Name, fields[1].Name, fields[2].Name})
	}
	if len(fields[2].Values) != 2 || fields[2].Values[0] != "3" || fields[2].Values[1] != "4" {
		t.Fatalf("repeated header values = %+v", fields[2])
	}
}

// TestParseRawNamesFiltersNonStrings 证明 rawHeaderNames 只收录字符串值。
func TestParseRawNamesFiltersNonStrings(t *testing.T) {
	recordJSON := `{"id":"100-010","url":"http://x","startTime":1,
		"req":{"method":"GET","headers":{"x":"1"},"rawHeaderNames":{"x":"X","y":null,"z":3}},
		"res":{"statusCode":200,"headers":{}}}`
	response := mustParse(t, `{"ec":0,"data":{"newIds":["100-010"],"ids":[],"data":{"100-010":`+recordJSON+`},"lastId":"100-010"}}`,
		mustDiscover(t, "0", 5, nil))
	rawNames := response.Records["100-010"].Req.Headers.RawNames
	if len(rawNames) != 1 || rawNames["x"] != "X" {
		t.Fatalf("rawHeaderNames = %v", rawNames)
	}
}

func TestParseRefreshResponse(t *testing.T) {
	request := mustRefresh(t, []string{"100-001", "100-002"}, nil)
	response := mustParse(t, `{"ec":0,"data":{
		"newIds":[],
		"ids":["100-001","100-002"],
		"data":{"100-001":`+fullRecordJSON+`},
		"endId":"100-001"
	}}`, request)
	if len(response.Records) != 1 {
		t.Fatalf("records = %+v", response.Records)
	}
	if len(response.MissingRefreshIDs) != 1 || response.MissingRefreshIDs[0] != "100-002" {
		t.Fatalf("missing = %v", response.MissingRefreshIDs)
	}
	if response.LastID != nil {
		t.Fatalf("refresh lastId should be absent: %v", response.LastID)
	}
	if response.PageSize != 0 {
		t.Fatalf("non-discover page size = %d, want 0", response.PageSize)
	}
}

func TestParseRefreshWithStatus(t *testing.T) {
	request := mustRefresh(t, []string{"100-001"}, []string{"0-4"})
	response := mustParse(t, `{"ec":0,"data":{
		"newIds":[],
		"ids":["100-001"],
		"data":{"100-001":{
			"id":"100-001",
			"startTime":100,
			"req":{"method":"GET","headers":{"x":"1"}},
			"res":{"statusCode":200,"base64":"c3VmZml4","preLen":4}
		}},
		"endId":"100-001"
	}}`, request)
	record := response.Records["100-001"]
	if record.URL.Present() {
		t.Fatalf("url should stay absent after status refresh: %+v", record.URL)
	}
	if !record.Req.Headers.Present || headerValues(record.Req.Headers, "x")[0] != "1" {
		t.Fatalf("req headers = %+v", record.Req.Headers)
	}
	if record.Res.Headers.Present {
		t.Fatalf("res headers should be absent after partial body: %+v", record.Res.Headers)
	}
	wantNumber(t, record.Res.Body.PreLen, 4)
	wantText(t, record.Res.Body.Base64, "c3VmZml4")
}

func TestParseRefreshStatusShapeErrors(t *testing.T) {
	cases := []struct {
		name string
		json string
		path string
	}{
		{name: "newIds in refresh", json: `{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":` + fullRecordJSON + `}}}`, path: "$.data.newIds"},
		{name: "lastId in refresh", json: `{"ec":0,"data":{"newIds":[],"ids":["100-001"],"data":{},"lastId":"100-001"}}`, path: "$.data.lastId"},
		{name: "hasNew in refresh", json: `{"ec":0,"data":{"newIds":[],"ids":["100-001"],"data":{},"hasNew":false}}`, path: "$.data.hasNew"},
		{name: "composerTime in refresh", json: `{"ec":0,"data":{"newIds":[],"ids":["100-001"],"data":{},"composerTime":{"startTime":1}}}`, path: "$.data.composerTime"},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, parseErr := parseResponse([]byte(testCase.json), mustRefresh(t, []string{"100-001"}, nil))
			assertError(t, parseErr, ReasonResponseInvalid, testCase.path)
		})
	}
}

// TestParseFullRecordRejectsPreLen 证明完整读取仍然拒绝 preLen：它是 status 刷新特有的
// “正文只是后缀”事实，混进完整读取会把后缀当成完整正文。
func TestParseFullRecordRejectsPreLen(t *testing.T) {
	for name, record := range map[string]string{
		"with base64":    `{"id":"100-001","url":"http://x","startTime":1,"req":{"method":"GET","base64":"abc","preLen":1},"res":{}}`,
		"without base64": `{"id":"100-001","url":"http://x","startTime":1,"req":{"method":"GET","preLen":1},"res":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseResponse([]byte(`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":`+record+`},"lastId":"100-001"}}`),
				mustDiscover(t, "0", 5, nil))
			assertError(t, err, ReasonResponseInvalid, "$.data.data[id].req.preLen")
		})
	}
}

// TestParseRefreshKeepsPreLenWithoutBase64 证明刷新模式下“只有 preLen、没有 base64”也是
// 原样保留的事实：适配器不判断这种状态是否合理，也绝不把后缀当完整正文。
func TestParseRefreshKeepsPreLenWithoutBase64(t *testing.T) {
	request := mustRefresh(t, []string{"100-001"}, []string{"4-"})
	response := mustParse(t, `{"ec":0,"data":{
		"newIds":[],
		"ids":["100-001"],
		"data":{"100-001":{"id":"100-001","startTime":1,"req":{"method":"POST","preLen":4},"res":{}}},
		"endId":"100-001"
	}}`, request)
	record := response.Records["100-001"]
	wantNumber(t, record.Req.Body.PreLen, 4)
	wantMissing(t, record.Req.Body.Base64)
}

func TestParseEndProbe(t *testing.T) {
	request := NewEndProbeRequest()
	response := mustParse(t, `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"lastId":"100-004","endId":"100-004"}}`, request)
	if response.LastID == nil || *response.LastID != "100-004" || response.EndID == nil || *response.EndID != "100-004" {
		t.Fatalf("probe ids = %+v", response)
	}
	empty := mustParse(t, `{"ec":0,"data":{"newIds":[],"ids":[],"data":{}}}`, request)
	if empty.LastID != nil || empty.EndID != nil {
		t.Fatalf("empty probe should omit ids: %+v", empty)
	}
	for name, bodyJSON := range map[string]string{
		"lastId only":  `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"lastId":"100-004"}}`,
		"endId only":   `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":"100-004"}}`,
		"mismatched":   `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"lastId":"100-004","endId":"100-005"}}`,
		"newIds":       `{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":` + fullRecordJSON + `}}}`,
		"with records": `{"ec":0,"data":{"newIds":[],"ids":[],"data":{"100-001":` + fullRecordJSON + `}}}`,
	} {
		t.Run("invalid "+name, func(t *testing.T) {
			_, parseErr := parseResponse([]byte(bodyJSON), request)
			if parseErr == nil {
				t.Fatalf("expected invalid response")
			}
		})
	}
}

func TestParseComposerTime(t *testing.T) {
	request := mustComposer(t, "100-001")
	response := mustParse(t, `{"ec":0,"data":{
		"newIds":[],"ids":[],"data":{},
		"endId":"100-001",
		"composerTime":{"startTime":100,"dnsTime":101,"requestTime":102,"responseTime":103,"endTime":104}
	}}`, request)
	if response.ComposerTime == nil || response.ComposerTime.StartTime != 100 {
		t.Fatalf("composerTime = %+v", response.ComposerTime)
	}
	if response.ComposerTime.EndTime == nil || *response.ComposerTime.EndTime != 104 {
		t.Fatalf("endTime = %v", response.ComposerTime.EndTime)
	}
	missing := mustParse(t, `{"ec":0,"data":{"newIds":[],"ids":[],"data":{}}}`, request)
	if missing.ComposerTime != nil || missing.EndID != nil {
		t.Fatalf("missing target should omit composerTime: %+v", missing)
	}
	inFlight := mustParse(t, `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":"100-001","composerTime":{"startTime":100}}}`, request)
	if inFlight.ComposerTime == nil || inFlight.ComposerTime.EndTime != nil {
		t.Fatalf("in-flight composerTime = %+v", inFlight.ComposerTime)
	}
	for name, bodyJSON := range map[string]string{
		"null":          `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"composerTime":null}}`,
		"missing start": `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"composerTime":{"endTime":1}}}`,
		"unknown key":   `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"composerTime":{"startTime":1,"statusCode":200}}}`,
		"wrong type":    `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"composerTime":{"startTime":"1"}}}`,
		"endTime null":  `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"composerTime":{"startTime":1,"endTime":null}}}`,
	} {
		t.Run("invalid "+name, func(t *testing.T) {
			_, parseErr := parseResponse([]byte(bodyJSON), request)
			if parseErr == nil {
				t.Fatalf("expected invalid response")
			}
		})
	}
}

func mustDiscover(t *testing.T, cursor string, count int, filter *Filter) Request {
	t.Helper()
	request, err := NewDiscoverRequest(cursor, count, filter)
	if err != nil {
		t.Fatalf("construct discover: %v", err)
	}
	return request
}

func mustRefresh(t *testing.T, ids, statuses []string) Request {
	t.Helper()
	request, err := NewRefreshRequest(ids, statuses)
	if err != nil {
		t.Fatalf("construct refresh: %v", err)
	}
	return request
}

func mustComposer(t *testing.T, id string) Request {
	t.Helper()
	request, err := NewComposerTimeRequest(id)
	if err != nil {
		t.Fatalf("construct composer: %v", err)
	}
	return request
}

func mustParse(t *testing.T, jsonBody string, request Request) *Response {
	t.Helper()
	response, parseErr := parseResponse([]byte(jsonBody), request)
	if parseErr != nil {
		t.Fatalf("parse: %v", parseErr)
	}
	return response
}

// wantKind 断言字段的观测类型。
func wantKind(t *testing.T, field Field, want FieldKind) {
	t.Helper()
	if field.Kind() != want {
		t.Fatalf("field kind = %v, want %v", field.Kind(), want)
	}
}

// wantMissing 断言字段在 JSON 中缺失。
func wantMissing(t *testing.T, field Field) {
	t.Helper()
	if field.Present() {
		t.Fatalf("field should be missing, got %+v", field)
	}
}

// wantText 断言字段是字符串事实。
func wantText(t *testing.T, field Field, want string) {
	t.Helper()
	got, ok := field.Text()
	if !ok || got != want {
		t.Fatalf("field text = %q (ok=%t), want %q", got, ok, want)
	}
}

// wantNumber 断言字段是数字事实。
func wantNumber(t *testing.T, field Field, want float64) {
	t.Helper()
	got, ok := field.Number()
	if !ok || got != want {
		t.Fatalf("field number = %v (ok=%t), want %v", got, ok, want)
	}
}

// headerField 返回指定名字的 header 条目。
func headerField(t *testing.T, block HeaderBlock, name string) HeaderField {
	t.Helper()
	for _, field := range block.Fields {
		if field.Name == name {
			return field
		}
	}
	t.Fatalf("header %q not found in %+v", name, block.Fields)
	return HeaderField{}
}

// headerValues 返回指定名字的 header 值。
func headerValues(block HeaderBlock, name string) []string {
	for _, field := range block.Fields {
		if field.Name == name {
			return field.Values
		}
	}
	return nil
}

// TestParseAnchoredDiscoverResponse 验证 C1（契约 §15.1）：发现响应里的锚点存在性来自
// data.composerTime，与 newIds 无关。夹具形状照抄探针 TestProbeWaitDiscoveryAnchor 的
// “满页 + 锚点”响应：newIds 满页、lastId 是最后一条命中、endId 更靠后、composerTime 存在。
func TestParseAnchoredDiscoverResponse(t *testing.T) {
	request := mustAnchoredDiscover(t, "100-001", 2, &Filter{URL: "/hit/"}, "100-001")
	response := mustParse(t, `{"ec":0,"data":{
		"newIds":["100-002","100-003"],
		"ids":[],
		"data":{
			"100-002":{"id":"100-002","url":"http://127.0.0.1:1/hit/1","startTime":101,"req":{"method":"GET"},"res":{"statusCode":200}},
			"100-003":{"id":"100-003","url":"http://127.0.0.1:1/hit/2","startTime":102,"req":{"method":"GET"},"res":{"statusCode":200}}
		},
		"lastId":"100-003",
		"endId":"100-004",
		"hasNew":true,
		"composerTime":{"startTime":100,"dnsTime":101,"requestTime":102,"responseTime":103,"endTime":104}
	}}`, request)
	if response.Anchor == nil {
		t.Fatalf("anchored discover must expose an anchor check: %+v", response)
	}
	if response.Anchor.ID != "100-001" || !response.Anchor.Present {
		t.Fatalf("anchor = %+v, want present 100-001", response.Anchor)
	}
	if response.Anchor.Time == nil || response.Anchor.Time.StartTime != 100 || response.Anchor.Time.EndTime == nil {
		t.Fatalf("anchor time = %+v", response.Anchor.Time)
	}
	if response.PageSize != 2 || len(response.NewIDs) != 2 {
		t.Fatalf("page = %+v", response)
	}

	// 普通发现（不带锚点）不产生锚点结论：nil 表示“没核对”，不是“锚点已淘汰”。
	plain := mustParse(t, `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":"100-004"}}`,
		mustDiscover(t, "100-003", 2, nil))
	if plain.Anchor != nil {
		t.Fatalf("plain discover must not report an anchor: %+v", plain.Anchor)
	}
}

// TestParseAnchoredDiscoverAnchorAbsent 验证锚点缺失与“没有新请求”是两个独立事实：
// 上游对未知/已淘汰锚点仍会按静默回退翻出记录（契约 §15.1），这里断言 newIds 非空时
// Anchor.Present 仍为 false。
func TestParseAnchoredDiscoverAnchorAbsent(t *testing.T) {
	request := mustAnchoredDiscover(t, "100-999", 5, nil, "100-999")
	response := mustParse(t, `{"ec":0,"data":{
		"newIds":["100-002","100-003"],
		"ids":[],
		"data":{
			"100-002":{"id":"100-002","url":"http://127.0.0.1:1/a","startTime":101,"req":{"method":"GET"},"res":{}},
			"100-003":{"id":"100-003","url":"http://127.0.0.1:1/b","startTime":102,"req":{"method":"GET"},"res":{}}
		},
		"lastId":"100-003",
		"endId":"100-003"
	}}`, request)
	if response.Anchor == nil || response.Anchor.Present || response.Anchor.Time != nil {
		t.Fatalf("anchor = %+v, want absent", response.Anchor)
	}
	if len(response.NewIDs) != 2 {
		t.Fatalf("newIds = %v, want the silent-fallback page", response.NewIDs)
	}

	// 无命中或已在尾部时 composerTime 仍然出现：锚点核对不依赖发现结果。
	tail := mustParse(t, `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":"100-003",
		"composerTime":{"startTime":100,"endTime":104}}}`, mustAnchoredDiscover(t, "100-003", 5, nil, "100-003"))
	if tail.Anchor == nil || !tail.Anchor.Present || len(tail.NewIDs) != 0 {
		t.Fatalf("tail anchor = %+v, newIds = %v", tail.Anchor, tail.NewIDs)
	}
}

// TestParseAnchoredDiscoverShapeErrors 证明“预期外的 composerTime”仍然是信封错误：
// 没带锚点的请求出现 composerTime 说明响应与请求不一致，不能当成额外收获。
func TestParseAnchoredDiscoverShapeErrors(t *testing.T) {
	anchorRecord := `"data":{"100-002":{"id":"100-002","url":"http://x","startTime":101,"req":{"method":"GET"},"res":{}}}`
	cases := []struct {
		name    string
		request Request
		json    string
		path    string
	}{
		{
			name:    "plain discover returns composerTime",
			request: mustDiscover(t, "100-001", 5, nil),
			json:    `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":"100-001","composerTime":{"startTime":1}}}`,
			path:    "$.data.composerTime",
		},
		{
			name:    "anchored composerTime without startTime",
			request: mustAnchoredDiscover(t, "100-001", 5, nil, "100-001"),
			json:    `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":"100-001","composerTime":{"endTime":4}}}`,
			path:    "$.data.composerTime.startTime",
		},
		{
			name:    "anchored composerTime null",
			request: mustAnchoredDiscover(t, "100-001", 5, nil, "100-001"),
			json:    `{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":"100-001","composerTime":null}}`,
			path:    "$.data.composerTime",
		},
		{
			// 锚点核对不能放松发现页的信封校验：lastId 必须等于最后一条命中。
			name:    "anchored page still checks lastId",
			request: mustAnchoredDiscover(t, "100-001", 5, nil, "100-001"),
			json:    `{"ec":0,"data":{"newIds":["100-002"],"ids":[],` + anchorRecord + `,"lastId":"100-003","composerTime":{"startTime":1}}}`,
			path:    "$.data.lastId",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			_, err := parseResponse([]byte(testCase.json), testCase.request)
			assertError(t, err, ReasonResponseInvalid, testCase.path)
		})
	}
}

// TestParseStatusRefreshPartialRecord 验证 C3（契约 §15.3）：`-0` 刷新后的记录缺 url、
// rulesHeaders 与该侧 headers/base64 是上游的既定行为，不能整页失败，必须标成 status 刷新的
// 部分记录；请求侧 `body:""` 且没有 base64 是“正文不可用”，不是空正文。
func TestParseStatusRefreshPartialRecord(t *testing.T) {
	request := mustRefresh(t, []string{"100-001"}, []string{"-0"})
	response := mustParse(t, `{"ec":0,"data":{
		"newIds":[],
		"ids":["100-001"],
		"data":{"100-001":{
			"id":"100-001",
			"startTime":100,
			"endTime":104,
			"req":{"method":"POST","ip":"127.0.0.1","httpVersion":"1.1","size":12,"body":""},
			"res":{"statusCode":200,"headers":{"content-type":"text/plain"},"base64":"cmVz","size":3},
			"rules":{"enable":{"raw":"x enable://intercept"}}
		}},
		"endId":"100-001"
	}}`, request)
	if !response.StatusRefresh {
		t.Fatalf("status refresh must be marked on the response")
	}
	record := response.Records["100-001"]
	// url 与 rulesHeaders 被上游无条件删除：适配器从不要求它们，也不能因此整页失败。
	wantMissing(t, record.URL)
	if record.Rules.Present != true {
		t.Fatalf("response segment 0 keeps rules: %+v", record.Rules)
	}
	if record.Req == nil || record.Res == nil {
		t.Fatalf("record sides = %+v / %+v", record.Req, record.Res)
	}
	if record.Req.Headers.Present {
		t.Fatalf("request headers must be removed by -0: %+v", record.Req.Headers)
	}
	if got := record.Req.Body.State(); got != BodyStripped {
		t.Fatalf("request body state = %v, want BodyStripped（body:'' 且无 base64 不是空正文）", got)
	}
	if record.Req.Body.Size.Present() != true {
		t.Fatalf("request size must survive -0: %+v", record.Req.Body.Size)
	}
	if got := record.Res.Body.State(); got != BodyCaptured {
		t.Fatalf("response body state = %v, want BodyCaptured", got)
	}
	if !record.Res.Headers.Present {
		t.Fatalf("response headers must survive -0: %+v", record.Res.Headers)
	}

	// 不带 status 的刷新是完整读取，不能标成部分记录。
	full := mustParse(t, `{"ec":0,"data":{"newIds":[],"ids":["100-001"],"data":{"100-001":`+fullRecordJSON+`},"endId":"100-001"}}`,
		mustRefresh(t, []string{"100-001"}, nil))
	if full.StatusRefresh {
		t.Fatalf("plain refresh must not be marked as status refresh")
	}
	if full.Records["100-001"].URL.Present() != true {
		t.Fatalf("plain refresh keeps url: %+v", full.Records["100-001"].URL)
	}
}

// TestBodyState 覆盖 §10 与 §15.3 里正文键的每种观察形态。
func TestBodyState(t *testing.T) {
	cases := []struct {
		name string
		body Body
		want BodyState
	}{
		{name: "no facts", body: Body{}, want: BodyNotObserved},
		{name: "captured", body: Body{Text: StringField(""), Base64: StringField("cmVz")}, want: BodyCaptured},
		{name: "zero length captured", body: Body{Text: StringField(""), Base64: StringField("")}, want: BodyCaptured},
		{name: "stripped by status refresh", body: Body{Text: StringField("")}, want: BodyStripped},
		{name: "dropped", body: Body{Text: BoolField(false), Size: NumberField(3145728)}, want: BodyDropped},
		{name: "interrupted", body: Body{Text: StringField("aborted")}, want: BodyInterrupted},
		{name: "error stack", body: Body{Text: StringField("From: Whistle\nError: brotli")}, want: BodySyntheticText},
		{name: "null body", body: Body{Text: NullField()}, want: BodyOther},
		{name: "non string base64", body: Body{Base64: NumberField(1)}, want: BodyOther},
		{name: "boolean true body", body: Body{Text: BoolField(true)}, want: BodyOther},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := testCase.body.State(); got != testCase.want {
				t.Fatalf("state = %v, want %v", got, testCase.want)
			}
		})
	}
}

// TestParseServerIdentity 验证 C7（契约 §15.7）：每轮响应里的 server.pid 是观察层绑定实例的
// 唯一依据。适配器对身份字段宽松（历史查询不需要它），缺身份时 Known() 必须为 false。
func TestParseServerIdentity(t *testing.T) {
	response := mustParse(t, `{"ec":0,"version":"2.10.9","server":{"pid":66417,"port":63817,"version":"2.10.9","nodeVersion":"v24.18.0"},
		"data":{"newIds":[],"ids":[],"data":{},"endId":"100-001"}}`, mustDiscover(t, "0", 1, nil))
	if !response.Server.Known() {
		t.Fatalf("server identity = %+v, want known", response.Server)
	}
	if response.Server.PID != 66417 || response.Server.Port != 63817 || response.Server.Version != "2.10.9" {
		t.Fatalf("server identity = %+v", response.Server)
	}

	// 顶层 version 缺失时回退 server.version；server 整个缺失时身份为 nil。
	fallback := mustParse(t, `{"ec":0,"server":{"pid":1,"version":"2.10.9"},"data":{"newIds":[],"ids":[],"data":{}}}`,
		mustDiscover(t, "0", 1, nil))
	if fallback.Server == nil || fallback.Server.Version != "2.10.9" || fallback.Server.Port != 0 {
		t.Fatalf("fallback identity = %+v", fallback.Server)
	}
	absent := mustParse(t, `{"ec":0,"data":{"newIds":[],"ids":[],"data":{}}}`, mustDiscover(t, "0", 1, nil))
	if absent.Server != nil || absent.Server.Known() {
		t.Fatalf("absent server identity = %+v", absent.Server)
	}

	// pid 必须是正整数：类型不符、null、零、负数、超出 int32 都按未知处理，不猜一个 pid。
	for name, pid := range map[string]string{
		"string":        `"66417"`,
		"null":          `null`,
		"zero":          `0`,
		"negative":      `-1`,
		"fraction":      `1.5`,
		"beyond int32":  `4294967296`,
		"server object": `{}`,
	} {
		t.Run("pid "+name, func(t *testing.T) {
			body := `{"ec":0,"server":{"pid":` + pid + `},"data":{"newIds":[],"ids":[],"data":{}}}`
			parsed := mustParse(t, body, mustDiscover(t, "0", 1, nil))
			if parsed.Server == nil || parsed.Server.Known() {
				t.Fatalf("pid %s must stay unknown: %+v", pid, parsed.Server)
			}
		})
	}
}

// mustAnchoredDiscover 构造锚点核对请求。
func mustAnchoredDiscover(t *testing.T, cursor string, count int, filter *Filter, anchor string) Request {
	t.Helper()
	request, err := NewAnchoredDiscoverRequest(cursor, count, filter, anchor)
	if err != nil {
		t.Fatalf("construct anchored discover: %v", err)
	}
	return request
}
