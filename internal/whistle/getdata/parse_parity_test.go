package getdata

// 本文件是 CP5-SINGLEPASS（get-data 响应一遍解析）的新旧对拍证据。
//
// 对照实现见 legacy_parse_test.go：它是改动前的逐层解析器原样副本。这里用种子语料与 fuzz
// 断言两者对同一份响应体给出完全相同的 *Response（逐字段 DeepEqual）与完全相同的错误
// （reason code + path）。任何行为差异都必须先改这里，而不是放宽断言。

import (
	"reflect"
	"strings"
	"testing"
)

// parityScenario 是固定的一组请求参数：同一份响应体在不同请求下的合法/非法判定不同，对拍
// 必须覆盖这些分支。
type parityScenario struct {
	name    string
	request Request
}

// parityScenarios 构造对拍用的请求集合，顺序即 fuzz 输入里的下标。
func parityScenarios(tb testing.TB) []parityScenario {
	tb.Helper()
	discover, err := NewDiscoverRequest("0", 5, nil)
	if err != nil {
		tb.Fatalf("construct discover: %v", err)
	}
	anchored, err := NewAnchoredDiscoverRequest("100-001", 2, nil, "100-001")
	if err != nil {
		tb.Fatalf("construct anchored discover: %v", err)
	}
	refresh, err := NewRefreshRequest([]string{"100-001"}, nil)
	if err != nil {
		tb.Fatalf("construct refresh: %v", err)
	}
	refreshTwo, err := NewRefreshRequest([]string{"100-001", "100-002"}, nil)
	if err != nil {
		tb.Fatalf("construct two-id refresh: %v", err)
	}
	refreshStatus, err := NewRefreshRequest([]string{"100-001"}, []string{"0-4"})
	if err != nil {
		tb.Fatalf("construct status refresh: %v", err)
	}
	refreshRemoved, err := NewRefreshRequest([]string{"100-001"}, []string{"-0"})
	if err != nil {
		tb.Fatalf("construct removed-status refresh: %v", err)
	}
	composer, err := NewComposerTimeRequest("100-001")
	if err != nil {
		tb.Fatalf("construct composer probe: %v", err)
	}
	return []parityScenario{
		{name: "discover", request: discover},
		{name: "anchored-discover", request: anchored},
		{name: "refresh", request: refresh},
		{name: "refresh-two", request: refreshTwo},
		{name: "refresh-status", request: refreshStatus},
		{name: "refresh-status-removed", request: refreshRemoved},
		{name: "end-probe", request: NewEndProbeRequest()},
		{name: "composer-time", request: composer},
	}
}

// paritySeedBodies 是种子语料：既有测试里的响应夹具，加上手工写的边界输入。
func paritySeedBodies() []string {
	recordPage := func(record string) string {
		return `{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":` + record +
			`},"lastId":"100-001"}}`
	}
	bodies := []string{
		// 既有测试夹具：完整记录、中断、CONNECT 隧道、MITM captureError、abortRes。
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":` + fullRecordJSON + `},"lastId":"100-001","endId":"100-001","hasNew":false}}`,
		`{"ec":0,"data":{"newIds":["100-002","100-003","100-004","100-005"],"ids":[],"data":{
			"100-002":` + interruptedRecordJSON + `,
			"100-003":` + connectTunnelJSON + `,
			"100-004":` + captureErrorJSON + `,
			"100-005":{"id":"100-005","url":"http://127.0.0.1:1/abortres","startTime":500,
				"req":{"method":"GET","body":"aborted","headers":{}},
				"res":{"statusCode":"aborted (200)","headers":{"content-type":"text/plain"}},
				"reqError":true}
		},"lastId":"100-005"}}`,
		// 正文整段丢弃与解压失败的错误栈。
		`{"ec":0,"data":{"newIds":["100-006","100-007"],"ids":[],"data":{
			"100-006":{"id":"100-006","url":"http://127.0.0.1:1/big-response","startTime":600,
				"req":{"method":"GET","headers":{},"body":false,"size":0},
				"res":{"statusCode":200,"headers":{"content-type":"application/octet-stream"},"body":false,"size":3145728}},
			"100-007":{"id":"100-007","url":"http://127.0.0.1:1/corrupt-gzip","startTime":700,
				"req":{"method":"POST","headers":{"content-encoding":"gzip"},
					"body":"Error: incorrect header check\n    at Zlib.zlibOnError (node:zlib:183:17)","size":12},
				"res":{"statusCode":200,"headers":{}}}
		},"lastId":"100-007"}}`,
		// rules 的 operator 顺序、空 list 回退、list 里的坏项占位。
		recordPage(`{"id":"100-001","url":"http://x","startTime":1,"req":{"method":"GET"},"res":{},
			"rules":{
				"enable":{"raw":"a enable://capture","rawPattern":"a","file":"File: w2x-session-managed","list":[]},
				"reqHeaders":{"raw":"a reqHeaders://x=1","rawPattern":"a","file":"File: w2x-record-active-managed"},
				"host":{"raw":"a host://127.0.0.1","rawPattern":"a","file":"Default","list":[
					{"raw":"a host://127.0.0.1","rawPattern":"a","file":"Default"},
					"not-an-object",
					{"raw":"b host://127.0.0.2","rawPattern":"b"}
				]}
			}}`),
		// headers 成员顺序与重复 header 的数组值。
		recordPage(`{"id":"100-001","url":"http://x","startTime":1,
			"req":{"method":"GET","headers":{"z-last":"1","a-first":"2","m-middle":["3","4"]}},
			"res":{"statusCode":200,"headers":{}}}`),
		// rawHeaderNames 只收录字符串值。
		recordPage(`{"id":"100-001","url":"http://x","startTime":1,
			"req":{"method":"GET","headers":{"x":"1"},"rawHeaderNames":{"x":"X","y":null,"z":3}},
			"res":{"statusCode":200,"headers":{}}}`),

		// 空缓存、刷新、endId 探针、composerTime 探针、带锚点的发现。
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{}}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":"100-004"}}`,
		`{"ec":0,"data":{"newIds":["100-002"],"ids":[],"data":{"100-002":` + interruptedRecordJSON + `},"lastId":"100-002","endId":"100-002"}}`,
		`{"ec":0,"data":{"newIds":[],"ids":["100-001"],"data":{"100-001":` + fullRecordJSON + `},"endId":"100-001"}}`,
		`{"ec":0,"data":{"newIds":[],"ids":["100-001","100-002"],"data":{"100-001":` + fullRecordJSON + `},"endId":"100-001"}}`,
		`{"ec":0,"data":{"newIds":[],"ids":["100-001"],"data":{"100-001":{
			"id":"100-001","startTime":100,
			"req":{"method":"GET","headers":{"x":"1"}},
			"res":{"statusCode":200,"base64":"c3VmZml4","preLen":4}
		}},"endId":"100-001"}}`,
		`{"ec":0,"data":{"newIds":[],"ids":["100-001"],"data":{"100-001":{
			"id":"100-001","startTime":100,"endTime":104,
			"req":{"method":"POST","ip":"127.0.0.1","httpVersion":"1.1","size":12,"body":""},
			"res":{"statusCode":200,"headers":{"content-type":"text/plain"},"base64":"cmVz","size":3},
			"rules":{"enable":{"raw":"x enable://intercept"}}
		}},"endId":"100-001"}}`,
		`{"ec":0,"data":{"newIds":[],"ids":["100-001"],"data":{"100-001":{"id":"100-001","startTime":1,"req":{"method":"POST","preLen":4},"res":{}}},"endId":"100-001"}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"lastId":"100-004","endId":"100-004"}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":"100-001",
			"composerTime":{"startTime":100,"dnsTime":101,"requestTime":102,"responseTime":103,"endTime":104}}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":"100-001","composerTime":{"startTime":100}}}`,
		`{"ec":0,"data":{"newIds":["100-002","100-003"],"ids":[],"data":{
			"100-002":{"id":"100-002","url":"http://127.0.0.1:1/hit/1","startTime":101,"req":{"method":"GET"},"res":{"statusCode":200}},
			"100-003":{"id":"100-003","url":"http://127.0.0.1:1/hit/2","startTime":102,"req":{"method":"GET"},"res":{"statusCode":200}}
		},"lastId":"100-003","endId":"100-004","hasNew":true,
			"composerTime":{"startTime":100,"dnsTime":101,"requestTime":102,"responseTime":103,"endTime":104}}}`,
		`{"ec":0,"version":"2.10.9","server":{"pid":66417,"port":63817,"version":"2.10.9","nodeVersion":"v24.18.0"},
			"data":{"newIds":[],"ids":[],"data":{},"endId":"100-001"}}`,

		// 信封形状非法（与既有测试表同源）。
		`[]`,
		``,
		`null`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{}}}x`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{}}}{}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{}}} 123`,
		`{"data":{}}`,
		`{"ec":1,"data":{}}`,
		`{"ec":"0","data":{}}`,
		`{"ec":0.0,"data":{}}`,
		`{"ec":-0,"data":{"newIds":[],"ids":[],"data":{}}}`,
		`{"ec":0}`,
		`{"ec":0,"data":null}`,
		`{"ec":0,"data":[]}`,
		`{"ec":0,"data":{"ids":[],"data":{}}}`,
		`{"ec":0,"data":{"newIds":null,"ids":[],"data":{}}}`,
		`{"ec":0,"data":{"newIds":[1],"ids":[],"data":{}}}`,
		`{"ec":0,"data":{"newIds":["100-001","100-001"],"ids":[],"data":{}}}`,
		`{"ec":0,"data":{"newIds":["1-a","1-b","1-c","1-d","1-e","1-f"],"ids":[],"data":{}}}`,
		`{"ec":0,"data":{"newIds":[],"data":{}}}`,
		`{"ec":0,"data":{"newIds":[],"ids":null,"data":{}}}`,
		`{"ec":0,"data":{"newIds":[],"ids":["100-009"],"data":{}}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[]}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":null}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"lastId":null}}`,
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":` + fullRecordJSON + `},"lastId":"100-002"}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"lastId":"100-001"}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":null}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":""}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":7}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"hasNew":null}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"hasNew":"true"}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"composerTime":{"startTime":1}}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"composerTime":null}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"composerTime":{"endTime":1}}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"composerTime":{"startTime":1,"statusCode":200}}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"composerTime":{"startTime":"1"}}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"composerTime":{"startTime":1,"endTime":null}}}`,
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{},"lastId":"100-001"}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{"100-001":` + fullRecordJSON + `}}}`,
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":` + fullRecordJSON + `,"100-001":` + fullRecordJSON + `},"lastId":"100-001"}}`,

		// 记录身份与重复 key。
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":null},"lastId":"100-001"}}`,
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":[]},"lastId":"100-001"}}`,
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":{"url":"http://x","startTime":1,"req":{"method":"GET"},"res":{}}},"lastId":"100-001"}}`,
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":{"id":null,"startTime":1,"req":{},"res":{}}},"lastId":"100-001"}}`,
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":{"id":"","startTime":1,"req":{},"res":{}}},"lastId":"100-001"}}`,
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":{"id":"100-002","startTime":1,"req":{},"res":{}}},"lastId":"100-001"}}`,
		// 记录内重复 key：lookup 以最后一次为准。
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":{
			"id":"100-002","id":"100-001","url":"http://first","url":"http://second","startTime":1,"req":{"method":"GET"},"res":{}}},"lastId":"100-001"}}`,
		// 记录内 id 最后一个是错的：重复 key 的 last-wins 必须被观察到。
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":{"id":"100-001","id":"100-002","startTime":1,"req":{},"res":{}}},"lastId":"100-001"}}`,
		// headers 内重复 key：保留两个观察条目，lookup 侧以最后一次为准。
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":{"id":"100-001","startTime":1,
			"req":{"method":"GET","headers":{"x":"1","x":"2","X":"3"}},"res":{"statusCode":200}}},"lastId":"100-001"}}`,

		// key 大小写变体：契约要求按 Whistle 原样区分，不能大小写不敏感。
		`{"EC":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":` + fullRecordJSON + `},"lastId":"100-001"}}`,
		`{"ec":0,"DATA":{"newIds":[],"ids":[],"data":{}}}`,
		`{"ec":0,"data":{"newids":[],"ids":[],"data":{}}}`,
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":{"Id":"100-001","startTime":1,"req":{},"res":{}}}}}`,
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":{"id":"100-001","StartTime":1,"starttime":2,"req":{},"res":{}}},"lastId":"100-001"}}`,

		// 数字边界：大整数、1e400、-0、小数。
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":{
			"id":"100-001","startTime":9223372036854775807,"ttfb":1e400,"endTime":-0,"req":{},"res":{}}},"lastId":"100-001"}}`,
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":{
			"id":"100-001","startTime":9223372036854775808,"req":{"size":1e400},"res":{"statusCode":-0}}},"lastId":"100-001"}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":"100-001",
			"composerTime":{"startTime":9223372036854775808,"dnsTime":1e400}}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":"100-001",
			"composerTime":{"startTime":9223372036854775807,"dnsTime":-0,"endTime":200.5}}}`,
		`{"ec":0,"server":{"pid":2147483648,"port":-0},"data":{"newIds":[],"ids":[],"data":{}}}`,

		// 对象/数组出现在标量位置。
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":{
			"id":"100-001","url":{},"startTime":[1],"req":{"method":{},"ip":[],"headers":"x","base64":["a"],"body":{},"size":[]},"res":[]}},"lastId":"100-001"}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":{}}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"hasNew":[]}}`,
		`{"ec":0,"data":{"newIds":{{}},"ids":[],"data":{}}}`,
		`{"ec":0,"server":{"pid":{"nested":1}},"data":{"newIds":[],"ids":[],"data":{}}}`,

		// 字符串内容：非法 UTF-8、孤立代理对、合法代理对、转义与空串。
		"{\"ec\":0,\"data\":{\"newIds\":[\"100-001\"],\"ids\":[],\"data\":{\"100-001\":{\"id\":\"100-001\",\"url\":\"http://x/\xff\xfe\",\"startTime\":1,\"req\":{\"method\":\"GET\",\"headers\":{\"x\":\"\xed\xa0\x80\"}},\"res\":{}}},\"lastId\":\"100-001\"}}",
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":{
			"id":"100-001","url":"http://x/\ud800","startTime":1,
			"req":{"method":"GET","headers":{"\udc00":"\ud800\udc00","y":"a\u0000b\u001fc"}},"res":{}}},"lastId":"100-001"}}`,
		`{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":{
			"id":"100-001","url":"","startTime":1,"req":{"method":"GET","base64":""},"res":{"statusCode":"\u00e4\u00b8\u00ad"}}},"lastId":"100-001"}}`,
		// ec 是转义数字样式：必须仍按“不是数字”拒绝。
		`{"ec":"\u0030","data":{"newIds":[],"ids":[],"data":{}}}`,

		// 深层嵌套与整体不是合法 JSON 的输入。
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{},"endId":` + nestedJSON(50) + `}}`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{"100-001":` + nestedJSON(10001) + `}}}`,
		nestedJSON(10001),
		"\xff\xfe",
		"\ufeff{}",
		`{"ec":0,"data":{"newIds":[`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{"100-001":{"id":"100-001"`,
		`{"ec":0,"data":{"newIds":[],"ids":[],"data":{}}`,
		`}`,
		`{,}`,
		`{"ec":}`,
	}
	// 截断：从一份合法响应上取多个前缀，覆盖任意位置断开时的整页失败。
	valid := `{"ec":0,"data":{"newIds":["100-001"],"ids":[],"data":{"100-001":` + fullRecordJSON +
		`},"lastId":"100-001","endId":"100-001","hasNew":false}}`
	for _, cut := range []int{0, 1, 2, 7, 13, len(valid) / 3, len(valid) / 2, len(valid) - 2, len(valid) - 1} {
		if cut >= 0 && cut < len(valid) {
			bodies = append(bodies, valid[:cut])
		}
	}
	// 嵌套深度边界：钉住新旧解析器相同的上限（标准库 scanner 的 maxNestingDepth 语义）。
	for _, depth := range []int{9999, 10000, 10001, 10002} {
		bodies = append(bodies, `{"ec":0,"data":{"newIds":[],"ids":[],"data":{}},"server":`+nestedJSON(depth)+`}`)
	}
	return bodies
}

// nestedJSON 构造 depth 层嵌套的对象字符串。
func nestedJSON(depth int) string {
	return strings.Repeat(`{"a":`, depth) + "1" + strings.Repeat("}", depth)
}

// assertParseParity 断言新旧解析器对同一输入给出完全一致的结果。
//
// 比较的是完整 *Response（Records 里每个字段、Field 的 kind/text/number/flag 都在内），
// 不是抽样字段；错误比较 reason code 与 path，两者任一不同都算不一致。
func assertParseParity(t *testing.T, body []byte, request Request) {
	t.Helper()
	wantResponse, wantErr := legacyParseResponse(body, request)
	gotResponse, gotErr := parseResponse(body, request)
	if parseErrorSignature(wantErr) != parseErrorSignature(gotErr) {
		t.Fatalf("error mismatch for %d-byte body: legacy=%s new=%s\nbody: %s",
			len(body), parseErrorSignature(wantErr), parseErrorSignature(gotErr), quoteBody(body))
	}
	if wantErr != nil {
		return
	}
	if !reflect.DeepEqual(wantResponse, gotResponse) {
		t.Fatalf("response mismatch for %d-byte body\nlegacy: %+v\nnew:    %+v\nbody: %s",
			len(body), wantResponse, gotResponse, quoteBody(body))
	}
}

// parseErrorSignature 把解析错误压成可比较的稳定签名：code + path。
func parseErrorSignature(err error) string {
	if err == nil {
		return "<nil>"
	}
	typed, ok := err.(*Error)
	if !ok {
		return "non-adapter error: " + err.Error()
	}
	return typed.Code() + " " + typed.Path()
}

// quoteBody 截断响应体，避免失败信息里出现 MB 级正文。
func quoteBody(body []byte) string {
	const limit = 512
	if len(body) <= limit {
		return string(body)
	}
	return string(body[:limit]) + "...(truncated)"
}

// FuzzParseResponseMatchesLegacy 断言一遍解析与旧的逐层解析对任意响应体完全等价。
//
// scenarioIndex 用取模映射到固定请求集合：fuzz 变异出的任意下标都落在一个确定场景上，
// 从而同时探索“同一份响应在不同请求类别下的判定”。
func FuzzParseResponseMatchesLegacy(f *testing.F) {
	scenarios := parityScenarios(f)
	for _, body := range paritySeedBodies() {
		for index := range scenarios {
			f.Add(body, uint8(index))
		}
	}
	f.Fuzz(func(t *testing.T, body string, scenarioIndex uint8) {
		request := scenarios[int(scenarioIndex)%len(scenarios)].request
		assertParseParity(t, []byte(body), request)
	})
}
