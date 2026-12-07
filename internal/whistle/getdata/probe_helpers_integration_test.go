//go:build integration && unix

package getdata_test

// 本文件是检查点 3 契约探针（WP0）的公共 helper。
//
// 探针只观察真实 Whistle 2.10.9 写了什么、返回了什么，不实现产品逻辑：它们直接读 get-data 的
// 完整 JSON 信封，绕过 internal/whistle/getdata 的严格解析，这样新增字段、字符串 statusCode、
// body=false 之类“适配器会拒绝或归一化”的原始事实才能被记录下来。
//
// 所有 helper 都复用 integration_test.go 里的 startWhistle / 临时 HOME / 直接子进程模型，
// 不另起启动方式；fixture 一律由探针自己创建并在测试清理时关闭。

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"w2x/internal/whistle/control"
)

// probeRecordTimeout 是轮询单条记录的默认上限：Whistle 的清理定时器 6s 一次，
// 记录出现/终态都远快于此，超时说明行为与预期不同，应显式失败而不是继续等待。
const probeRecordTimeout = 15 * time.Second

// probeMarker 生成唯一的 query 标记，用于在缓存里精确定位本次探针的记录。
func probeMarker(label string) string {
	return fmt.Sprintf("probe=%s-%d", label, time.Now().UnixNano())
}

// probeJSON 把任意观察值压缩成单行 JSON，供 t.Logf 原样输出。
func probeJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprintf("<marshal失败: %v>", err)
	}
	return string(encoded)
}

// probeLog 打印一条原始事实，供事后回填契约文档。
func probeLog(t *testing.T, label string, value any) {
	t.Helper()
	t.Logf("%s = %s", label, probeJSON(t, value))
}

// probeKeys 返回 map 的排序 key 列表，用来记录“实际有哪些字段”。
func probeKeys(value map[string]any) []string {
	keys := make([]string, 0, len(value))
	for key := range value {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// probeGetData 直接请求 get-data 并返回完整信封（含 data/newIds/endId/composerTime 等）。
func probeGetData(t *testing.T, controlURL, rawQuery string) map[string]any {
	t.Helper()
	client := &http.Client{Timeout: contractQueryTimeout}
	response, err := client.Get(controlURL + "/cgi-bin/get-data?" + rawQuery)
	if err != nil {
		t.Fatalf("raw get-data %q: %v", rawQuery, err)
	}
	defer response.Body.Close()
	decoder := json.NewDecoder(response.Body)
	decoder.UseNumber()
	var body map[string]any
	if err := decoder.Decode(&body); err != nil {
		t.Fatalf("decode get-data %q: %v", rawQuery, err)
	}
	return body
}

// probeGetDataBytes 用 identity 编码读取一次 get-data，返回响应实体字节数。
//
// 大页探针只关心“一页响应有多大”，因此显式禁用压缩：否则 gzip 后的字节数会被
// 误当成协议的固定开销。
func probeGetDataBytes(t *testing.T, controlURL, rawQuery string) (int64, map[string]any) {
	t.Helper()
	transport := &http.Transport{DisableCompression: true}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 120 * time.Second}
	request, err := http.NewRequest(http.MethodGet, controlURL+"/cgi-bin/get-data?"+rawQuery, nil)
	if err != nil {
		t.Fatalf("build get-data request: %v", err)
	}
	request.Header.Set("accept-encoding", "identity")
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("get-data bytes %q: %v", rawQuery, err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read get-data body %q: %v", rawQuery, err)
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var body map[string]any
	if err := decoder.Decode(&body); err != nil {
		t.Fatalf("decode get-data %q: %v", rawQuery, err)
	}
	return int64(len(payload)), body
}

// probeDataObject 返回信封里 proxy.getData 的结构对象。
//
// 2.10.9 的形状是三层：`{ec, data: {newIds, data: {<id>: record}, endId, ...}}`。
// 中间的 data 是分页结果，最内层的 data 才是 id → 记录。混淆这两层会让所有记录读不到。
func probeDataObject(t *testing.T, envelope map[string]any) map[string]any {
	t.Helper()
	inner, ok := envelope["data"].(map[string]any)
	if !ok {
		t.Fatalf("信封缺少 data 对象: %s", probeJSON(t, envelope))
	}
	return inner
}

// probeDataRecords 从信封里取出记录，按 newIds 顺序排列。
func probeDataRecords(t *testing.T, envelope map[string]any) []map[string]any {
	t.Helper()
	inner := probeDataObject(t, envelope)
	recordsMap, ok := inner["data"].(map[string]any)
	if !ok {
		t.Fatalf("分页结果缺少内层 data 对象: %s", probeJSON(t, inner))
	}
	ids := probeEnvelopeIDs(t, envelope, "newIds")
	records := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		if record, ok := recordsMap[id].(map[string]any); ok {
			records = append(records, record)
		}
	}
	if len(records) != len(ids) {
		// 内层 data 里可能还有 ids 刷新带来的额外 key；探针只按 newIds 取值，缺口说明形状变了。
		t.Fatalf("data 记录与 newIds 不一致: ids=%v records=%d", ids, len(records))
	}
	return records
}

// probeEnvelopeIDs 读取分页结果里指定 key 的 ID 数组。
func probeEnvelopeIDs(t *testing.T, envelope map[string]any, key string) []string {
	t.Helper()
	inner := probeDataObject(t, envelope)
	raw, ok := inner[key]
	if !ok {
		return nil
	}
	list, ok := raw.([]any)
	if !ok {
		t.Fatalf("%s 不是数组: %v", key, raw)
	}
	ids := make([]string, 0, len(list))
	for _, item := range list {
		text, ok := item.(string)
		if !ok {
			t.Fatalf("%s 里有非字符串项: %v", key, item)
		}
		ids = append(ids, text)
	}
	return ids
}

// probeEnvelopeString 读取分页结果里的字符串字段（缺失返回空串）。
func probeEnvelopeString(t *testing.T, envelope map[string]any, key string) string {
	t.Helper()
	text, _ := probeDataObject(t, envelope)[key].(string)
	return text
}

// probeDiscover 读取一次发现页（count=100，从缓存开头），可带 URL 子串过滤。
func probeDiscover(t *testing.T, controlURL, urlFilter string) []map[string]any {
	t.Helper()
	query := "count=100&startTime=0"
	if urlFilter != "" {
		query += "&url=" + url.QueryEscape(urlFilter)
	}
	return probeDataRecords(t, probeGetData(t, controlURL, query))
}

// probeWaitRecords 轮询一次发现页，直到出现记录并满足 ready（ready 为 nil 时只要求出现）。
//
// 用轮询明确条件而不是固定 sleep：Whistle 的字段是分阶段写入的（endTime、正文、解压结果），
// 固定等待既慢又不可靠。
func probeWaitRecords(
	t *testing.T,
	controlURL, urlFilter string,
	timeout time.Duration,
	ready func([]map[string]any) bool,
) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last []map[string]any
	for {
		records := probeDiscover(t, controlURL, urlFilter)
		if len(records) > 0 {
			last = records
			if ready == nil || ready(records) {
				return records
			}
		}
		if time.Now().After(deadline) {
			if last == nil {
				t.Fatalf("%q 在 %s 内没有出现任何记录", urlFilter, timeout)
			}
			t.Fatalf("%q 在 %s 内未达到期望状态，最后一次=%s", urlFilter, timeout, probeJSON(t, last))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// probeRecordKeys 返回记录（含 req/res 子对象）的字段清单，用于记录实际存在的 timing 字段。
func probeRecordKeys(record map[string]any) map[string][]string {
	result := map[string][]string{"$": probeKeys(record)}
	for _, side := range []string{"req", "res"} {
		if nested, ok := record[side].(map[string]any); ok {
			result[side] = probeKeys(nested)
		}
	}
	return result
}

// probeTransport 返回直接走测试 Whistle 代理的 transport。
//
// 与 integration_test.go 的 proxyClient 差别只有 DisableCompression：探针需要看到上游原始
// 响应（例如 gzip 响应体的原始字节），因此不启用 Go 的自动解压。
func probeTransport(t *testing.T, instance *whistleInstance) *http.Transport {
	t.Helper()
	transport := &http.Transport{
		Proxy:              http.ProxyURL(instance.proxyURL),
		DisableCompression: true,
	}
	t.Cleanup(transport.CloseIdleConnections)
	return transport
}

// probeSend 发送一个请求，错误不致命：中断类探针本来就期望传输失败。
func probeSend(
	t *testing.T,
	client *http.Client,
	method, target string,
	body []byte, headers map[string]string,
) (int, []byte, error) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequest(method, target, reader)
	if err != nil {
		t.Fatalf("build %s %s: %v", method, target, err)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	payload, readErr := io.ReadAll(response.Body)
	return response.StatusCode, payload, readErr
}

// probeControlClient 返回指向本次测试实例的 control 客户端（用于 managed list 写入）。
func probeControlClient(t *testing.T, instance *whistleInstance) *control.Client {
	t.Helper()
	parsed, err := url.Parse(instance.controlURL)
	if err != nil {
		t.Fatalf("parse control url: %v", err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatalf("parse control port: %v", err)
	}
	client, err := control.New(port)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	return client
}

// probeWriteList 用检查点 2 的 managed list 写入方式设置一份 named list 并读回。
func probeWriteList(
	t *testing.T,
	client *control.Client,
	name, value string,
	selected bool,
) control.ManagedLists {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	lists, failure := client.WriteManagedList(ctx, name, value, selected)
	if failure != nil {
		t.Fatalf("WriteManagedList(%s): %v", name, failure)
	}
	return lists
}

// probeEchoRecord 是 JSON echo fixture 记录的单次请求事实。
type probeEchoRecord struct {
	Method      string
	URI         string
	Proto       string
	BodyLength  int
	BodyBase64  string
	HeaderDup   []string
	Headers     http.Header
	ContentEnc  string
	ContentType string
}

// probeEcho 是本包里可查询的 JSON echo fixture：把收到的请求事实记录下来并原样回显。
type probeEcho struct {
	server  *httptest.Server
	mu      sync.Mutex
	records []probeEchoRecord
}

// newProbeEcho 启动 echo fixture；URL/PORT 供 composer 与被测代理使用。
func newProbeEcho(t *testing.T) *probeEcho {
	t.Helper()
	echo := &probeEcho{}
	echo.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		record := probeEchoRecord{
			Method:      r.Method,
			URI:         r.URL.RequestURI(),
			Proto:       r.Proto,
			BodyLength:  len(body),
			BodyBase64:  base64Std(body),
			HeaderDup:   r.Header.Values("x-dup"),
			Headers:     r.Header.Clone(),
			ContentEnc:  r.Header.Get("content-encoding"),
			ContentType: r.Header.Get("content-type"),
		}
		echo.mu.Lock()
		echo.records = append(echo.records, record)
		echo.mu.Unlock()
		w.Header().Set("content-type", "application/json")
		payload, err := json.Marshal(map[string]any{
			"method":     record.Method,
			"uri":        record.URI,
			"bodyLength": record.BodyLength,
			"xdup":       record.HeaderDup,
			"encoding":   record.ContentEnc,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(payload)
	}))
	t.Cleanup(echo.server.Close)
	return echo
}

// last 返回最近一次收到的请求事实；没有请求时返回 nil。
func (e *probeEcho) last(t *testing.T) *probeEchoRecord {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.records) == 0 {
		return nil
	}
	record := e.records[len(e.records)-1]
	return &record
}

// count 返回已收到的请求总数。
func (e *probeEcho) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.records)
}

// waitCount 轮询到至少 n 个请求被收到，返回是否达到。
func (e *probeEcho) waitCount(n int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if e.count() >= n {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return e.count() >= n
}

// base64Std 编码字节，和 Whistle 的 base64 字段同一字母表。
func base64Std(data []byte) string {
	return base64.StdEncoding.EncodeToString(data)
}

// gzipEncode 返回 gzip 压缩后的字节。
//
// 单独提供不带 *testing.T 的版本，因为 HTTP handler 在自己的 goroutine 里运行，
// 不能在那里调用 t.Fatalf；写入 bytes.Buffer 不会失败，忽略错误是安全的。
func gzipEncode(data []byte) []byte {
	var buffer bytes.Buffer
	writer := gzip.NewWriter(&buffer)
	_, _ = writer.Write(data)
	_ = writer.Close()
	return buffer.Bytes()
}

// gzipBytes 是在测试主体里构造 gzip 正文的便捷包装。
func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	return gzipEncode(data)
}

// probeDecodeBase64 解码记录里的 base64 字段；字段缺失时返回 nil,false。
func probeDecodeBase64(t *testing.T, record map[string]any, side, field string) ([]byte, bool) {
	t.Helper()
	nested, ok := record[side].(map[string]any)
	if !ok {
		return nil, false
	}
	value, ok := nested[field].(string)
	if !ok {
		return nil, false
	}
	decoded, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		t.Fatalf("decode %s.%s: %v", side, field, err)
	}
	return decoded, true
}

// mustObject 返回记录里的 req/res 子对象；缺失时返回空 map 供日志使用。
func mustObject(t *testing.T, record map[string]any, side string) map[string]any {
	t.Helper()
	nested, ok := record[side].(map[string]any)
	if !ok {
		return map[string]any{"<缺失>": side}
	}
	return nested
}

// probeNumber 读取 JSON Number 字段；缺失或类型不符时返回 nil,false。
func probeNumber(record map[string]any, key string) (int64, bool) {
	value, ok := record[key]
	if !ok {
		return 0, false
	}
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	parsed, err := number.Int64()
	if err != nil {
		return 0, false
	}
	return parsed, true
}

// probeSideNumber 读取 req/res 子对象里的数字字段。
func probeSideNumber(record map[string]any, side, key string) (int64, bool) {
	nested, ok := record[side].(map[string]any)
	if !ok {
		return 0, false
	}
	return probeNumber(nested, key)
}

// probeSideField 返回 req/res 子对象里字段的原始值。
func probeSideField(record map[string]any, side, key string) (any, bool) {
	nested, ok := record[side].(map[string]any)
	if !ok {
		return nil, false
	}
	value, ok := nested[key]
	return value, ok
}

// probeString 读取顶层字符串字段。
func probeString(record map[string]any, key string) (string, bool) {
	value, ok := record[key].(string)
	return value, ok
}

// probeRootURL 从 fixture 的 URL 里取出 host:port，用于规则里的 host 匹配。
func probeRootURL(t *testing.T, fixtureURL string) (host, port string) {
	t.Helper()
	parsed, err := url.Parse(fixtureURL)
	if err != nil {
		t.Fatalf("parse fixture url: %v", err)
	}
	return parsed.Hostname(), parsed.Port()
}

// probeFill 用 size 个递增字节填充正文，便于核对长度与是否被整段丢弃。
func probeFill(size int, seed byte) []byte {
	payload := make([]byte, size)
	for index := range payload {
		payload[index] = seed + byte(index%251)
	}
	return payload
}
