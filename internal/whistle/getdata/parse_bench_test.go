package getdata

// 本文件是 CP5-SINGLEPASS 的性能基线：一页 25 条、每条请求正文约 1.4 MB base64 的合成响应，
// 正文体积按宿主机实测的 Whistle 缓存形状取（checkpoint5 的 body-regex-budget 场景）。
//
// BenchmarkParseResponse 测一遍解析（当前实现），BenchmarkParseResponseLegacy 测改动前的逐层
// 解析（legacy_parse_test.go 的副本）。两个基准吃同一份输入，数字可以直接对比。

import (
	"strconv"
	"strings"
	"testing"
)

const (
	// benchmarkRecordCount 是一页记录数，取 Whistle 缓存刷新常见的满页量级。
	benchmarkRecordCount = 25
	// benchmarkBodyTextBytes 是单条请求正文的 base64 文本字节数（约 1.4 MB）。
	benchmarkBodyTextBytes = 1400 * 1024
)

// benchmarkParseInput 构造基准用的请求与响应体。
//
// 记录形状照抄 fullRecordJSON 的主要字段：完整信封（newIds/ids/data/lastId/endId/hasNew）、
// 每侧 headers 与 rules。正文用重复的合法 base64 文本填充，因为它就是这页响应的体积来源。
func benchmarkParseInput(b testing.TB) (Request, []byte) {
	b.Helper()
	request, err := NewDiscoverRequest("0", benchmarkRecordCount, nil)
	if err != nil {
		b.Fatalf("construct discover: %v", err)
	}
	body := strings.Repeat("QUJD", benchmarkBodyTextBytes/4)
	var builder strings.Builder
	builder.Grow(benchmarkRecordCount * (len(body) + 1024))
	builder.WriteString(`{"ec":0,"data":{"newIds":[`)
	for index := 0; index < benchmarkRecordCount; index++ {
		if index > 0 {
			builder.WriteString(",")
		}
		builder.WriteString(`"` + benchmarkRecordID(index) + `"`)
	}
	builder.WriteString(`],"ids":[],"data":{`)
	for index := 0; index < benchmarkRecordCount; index++ {
		if index > 0 {
			builder.WriteString(",")
		}
		id := benchmarkRecordID(index)
		builder.WriteString(`"` + id + `":{"id":"` + id + `","url":"http://127.0.0.1:1/api?i=`)
		builder.WriteString(strconv.Itoa(index))
		builder.WriteString(`","startTime":`)
		builder.WriteString(strconv.Itoa(1000 + index))
		builder.WriteString(`,"endTime":`)
		builder.WriteString(strconv.Itoa(2000 + index))
		builder.WriteString(`,"ttfb":3,"req":{"method":"POST","ip":"203.0.113.8","httpVersion":"1.1",` +
			`"headers":{"content-type":"application/json","content-length":"`)
		builder.WriteString(strconv.Itoa(len(body)))
		builder.WriteString(`"},"rawHeaderNames":{"content-type":"Content-Type"},` +
			`"body":"","base64":"`)
		builder.WriteString(body)
		builder.WriteString(`","size":`)
		builder.WriteString(strconv.Itoa(benchmarkBodyTextBytes))
		builder.WriteString(`},"res":{"statusCode":200,"headers":{"content-type":"application/json"},` +
			`"base64":"cmVz","size":3},"rules":{"enable":{"raw":"127.0.0.1:1 enable://capture",` +
			`"rawPattern":"127.0.0.1:1","file":"File: w2x-session-managed"}}}`)
	}
	builder.WriteString(`},"lastId":"`)
	builder.WriteString(benchmarkRecordID(benchmarkRecordCount - 1))
	builder.WriteString(`","endId":"`)
	builder.WriteString(benchmarkRecordID(benchmarkRecordCount - 1))
	builder.WriteString(`","hasNew":false}}`)
	return request, []byte(builder.String())
}

// benchmarkRecordID 返回第 index 条记录的裸 ID 文本（形如 100-001）。
func benchmarkRecordID(index int) string {
	digits := strconv.Itoa(index + 1)
	return "100-" + strings.Repeat("0", 3-len(digits)) + digits
}

// BenchmarkParseResponse 测量一遍解析的耗时与分配。
func BenchmarkParseResponse(b *testing.B) {
	request, body := benchmarkParseInput(b)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		response, err := parseResponse(body, request)
		if err != nil {
			b.Fatalf("parse: %v", err)
		}
		if len(response.Records) != benchmarkRecordCount {
			b.Fatalf("records = %d, want %d", len(response.Records), benchmarkRecordCount)
		}
	}
}

// BenchmarkParseResponseLegacy 测量改动前逐层解析的耗时与分配，作为改前基线。
func BenchmarkParseResponseLegacy(b *testing.B) {
	request, body := benchmarkParseInput(b)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		response, err := legacyParseResponse(body, request)
		if err != nil {
			b.Fatalf("parse: %v", err)
		}
		if len(response.Records) != benchmarkRecordCount {
			b.Fatalf("records = %d, want %d", len(response.Records), benchmarkRecordCount)
		}
	}
}
