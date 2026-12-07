//go:build integration && unix

package getdata_test

// 本文件是「/cgi-bin/sessions 能否替代或补充 get-data 做 method/status 下推」的契约探针。
//
// 探针只记录观察到的事实（t.Logf），只有结果与 2.10.9 源码能直接确定的行为冲突时才 t.Errorf：
// 协调者在宿主机跑一次就能拿到全部事实，回填
// docs/contracts/whistle-2.10.9-sessions.md。
//
// 源码依据（只读核对，全部指向 whistle@2.10.9 包内）：
//
//	biz/webui/cgi-bin/sessions.js:1-6     入口：sendGzip(req, res, proxy.getSessionsForApi(req.body))
//	biz/webui/lib/index.js:441            /cgi-bin/sessions/*（含尾部斜杠）走 service，不是这个 API
//	biz/webui/lib/index.js:593-598        /cgi-bin/sessions 走 cgiHandler，前面挂 urlencoded+json body-parser
//	lib/util/data-server.js:34-52         MAX_COUNT=120；count/startId/startTime/latest 归一化
//	lib/util/data-server.js:58-88         getIdIndex：第一个 id > startId 的下标；没有则 -1（空结果）
//	lib/util/data-server.js:216-221       toBase64String：Buffer body → base64 并清空 body（原地修改）
//	lib/util/data-server.js:689-694       checkUrl：http 记录小写子串匹配；https 记录加 tunnel:// 且不小写
//	lib/util/data-server.js:768-800       formatHeaderFilter/filterHeader：name 当对象键精确匹配，subValue 小写子串
//	lib/util/data-server.js:802-811       checkMethod/checkStatus：完全相等比较（不是子串、没有通配）
//	lib/util/data-server.js:814-866       getSessionsForApi：过滤 → toBase64String → push，返回数组
//	lib/util/common.js:1424-1475          sendGzip：无 gzip 请求头或 JSON 串 < 512 字符时明文 res.json

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"w2x/internal/whistle/control"
)

// probeSessionsClient 返回不自动解压的控制面客户端。
//
// DisableCompression=true 才能观察 sendGzip 的真实分支：否则 Go 会自动加上
// Accept-Encoding: gzip 并透明解压，把“明文 / gzip”两种返回合成一种。
func probeSessionsClient(t *testing.T) *http.Client {
	t.Helper()
	transport := &http.Transport{DisableCompression: true}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 30 * time.Second}
}

// probeSessionsRaw 直接请求一次 /cgi-bin/sessions，返回状态码、响应头与原始实体。
//
// path 允许写成 /cgi-bin/sessions（API）、/cgi-bin/sessions/（走 service）等，
// 便于观察路由差异。默认 accept-encoding: identity，headers 里的同名键可以覆盖。
func probeSessionsRaw(
	t *testing.T,
	client *http.Client,
	controlURL, method, path string,
	headers map[string]string,
	body []byte,
) (int, http.Header, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequest(method, controlURL+path, reader)
	if err != nil {
		t.Fatalf("build %s %s: %v", method, path, err)
	}
	request.Header.Set("accept-encoding", "identity")
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, path, err)
	}
	return response.StatusCode, response.Header.Clone(), payload
}

// probeSessionsPostRaw 用 JSON body 请求一次 API，返回状态、头与原始实体。
func probeSessionsPostRaw(
	t *testing.T,
	client *http.Client,
	controlURL string,
	payload map[string]any,
) (int, http.Header, []byte) {
	t.Helper()
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal sessions payload: %v", err)
	}
	return probeSessionsRaw(t, client, controlURL, http.MethodPost, "/cgi-bin/sessions",
		map[string]string{"content-type": "application/json"}, encoded)
}

// probeSessionsPost 用 JSON body 调用一次 API 并解析记录数组；非 200 直接失败。
func probeSessionsPost(
	t *testing.T,
	client *http.Client,
	controlURL string,
	payload map[string]any,
) []map[string]any {
	t.Helper()
	status, header, body := probeSessionsPostRaw(t, client, controlURL, payload)
	if status != http.StatusOK {
		t.Fatalf("sessions %s 返回 %d: %s", probeJSON(t, payload), status, probePreview(body))
	}
	return probeSessionsRecords(t, header, body)
}

// probeSessionsBytes 是 probeSessionsPost 的字节数版本，用来测量一页响应的实体大小。
func probeSessionsBytes(
	t *testing.T,
	client *http.Client,
	controlURL string,
	payload map[string]any,
) (int64, []map[string]any) {
	t.Helper()
	status, header, body := probeSessionsPostRaw(t, client, controlURL, payload)
	if status != http.StatusOK {
		t.Fatalf("sessions %s 返回 %d: %s", probeJSON(t, payload), status, probePreview(body))
	}
	return int64(len(body)), probeSessionsRecords(t, header, body)
}

// probeSessionsRecords 把响应实体解成记录数组。
//
// 2.10.9 的 /cgi-bin/sessions 没有信封：顶层就是记录数组。这里显式断言数组形状，
// 因为一旦上游把返回值包成对象，所有按“数组”消费的调用方都会静默读不到记录。
func probeSessionsRecords(t *testing.T, header http.Header, payload []byte) []map[string]any {
	t.Helper()
	if strings.EqualFold(header.Get("content-encoding"), "gzip") {
		payload = probeGunzip(t, payload)
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	var decoded any
	if err := decoder.Decode(&decoded); err != nil {
		t.Fatalf("decode sessions body: %v (前 200 字节: %s)", err, probePreview(payload))
	}
	list, ok := decoded.([]any)
	if !ok {
		t.Fatalf("sessions 响应顶层不是数组，而是 %T: %s", decoded, probePreview(payload))
	}
	records := make([]map[string]any, 0, len(list))
	for _, item := range list {
		record, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("sessions 数组里有非对象元素: %T", item)
		}
		records = append(records, record)
	}
	return records
}

// probeGunzip 解压 gzip 实体。
func probeGunzip(t *testing.T, payload []byte) []byte {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	decompressed, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("gunzip sessions body: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("close gzip reader: %v", err)
	}
	return decompressed
}

// probePreview 截断响应实体用于失败信息，避免把大正文全部打进日志。
func probePreview(payload []byte) string {
	const limit = 200
	if len(payload) <= limit {
		return string(payload)
	}
	return string(payload[:limit]) + fmt.Sprintf("...(共 %d 字节)", len(payload))
}

// probeSessionsIDs 提取记录里的 id 序列。
func probeSessionsIDs(t *testing.T, records []map[string]any) []string {
	t.Helper()
	ids := make([]string, 0, len(records))
	for _, record := range records {
		id, ok := probeString(record, "id")
		if !ok || id == "" {
			t.Fatalf("记录缺少字符串 id: %s", probeJSON(t, record))
		}
		ids = append(ids, id)
	}
	return ids
}

// probeSessionsIDByURL 返回 url 里包含 marker 的第一条记录 id（找不到返回空串）。
func probeSessionsIDByURL(t *testing.T, records []map[string]any, marker string) string {
	t.Helper()
	for _, record := range records {
		if recordedURL, ok := probeString(record, "url"); ok && strings.Contains(recordedURL, marker) {
			id, _ := probeString(record, "id")
			return id
		}
	}
	return ""
}

// probeSessionsHas 判断 id 是否在 id 列表里。
func probeSessionsHas(ids []string, target string) bool {
	for _, id := range ids {
		if id == target {
			return true
		}
	}
	return false
}

// probeSessionsDiffKeys 返回两个 JSON 对象里取值不同（含只有一侧存在）的 key。
func probeSessionsDiffKeys(left, right map[string]any) []string {
	diff := make([]string, 0, 4)
	seen := make(map[string]struct{}, len(left)+len(right))
	for key := range left {
		seen[key] = struct{}{}
	}
	for key := range right {
		seen[key] = struct{}{}
	}
	for key := range seen {
		if !reflect.DeepEqual(left[key], right[key]) {
			diff = append(diff, key)
		}
	}
	sort.Strings(diff)
	return diff
}

// probeSessionsTimestamp 从 id（<startTime>-<counter>）取出数字时间戳。
func probeSessionsTimestamp(t *testing.T, id string) int64 {
	t.Helper()
	parts := strings.SplitN(id, "-", 2)
	if len(parts) != 2 {
		t.Fatalf("id 不是 <startTime>-<counter> 形状: %q", id)
	}
	value, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		t.Fatalf("解析 id 时间戳 %q: %v", id, err)
	}
	return value
}

// probeSessionsSendDup 发一个带同名多值请求头的请求，用于观察 filterHeader 对数组值的处理。
func probeSessionsSendDup(
	t *testing.T,
	client *http.Client,
	target, name string,
	values []string,
) {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		t.Fatalf("build dup request: %v", err)
	}
	for _, value := range values {
		request.Header.Add(name, value)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("dup request %s: %v", target, err)
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)
}

// probeFirstLine 返回文本的第一行，用于记录原始请求的响应状态行。
func probeFirstLine(text string) string {
	if index := strings.IndexByte(text, '\n'); index >= 0 {
		return strings.TrimRight(text[:index], "\r")
	}
	return text
}

// probeSessionsWaitID 有界轮询 sessions，返回 url 里包含 marker 的第一条记录 id。
//
// 用于“这条请求是否真的写进了缓存”这类无法从源码单方面确定的事实：找不到返回空串，
// 由调用方决定这是要记录的事实还是要失败的断言。
func probeSessionsWaitID(
	t *testing.T,
	client *http.Client,
	controlURL, marker string,
	timeout time.Duration,
) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		records := probeSessionsPost(t, client, controlURL, map[string]any{"count": 120})
		if id := probeSessionsIDByURL(t, records, marker); id != "" {
			return id
		}
		if time.Now().After(deadline) {
			return ""
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// probeSessionsRawRequest 用原始 TCP 写请求行，制造 Go 客户端不会发的 method 写法。
//
// 小写 method（如 "get"）必须绕过任何客户端规范化：Node 的 HTTP 解析器会把未知 method
// 按原始字节交给 req.method，这正是 checkMethod 完全相等比较要面对的输入。
func probeSessionsRawRequest(t *testing.T, instance *whistleInstance, method, target string) string {
	t.Helper()
	parsed, err := url.Parse(target)
	if err != nil {
		t.Fatalf("parse raw target %q: %v", target, err)
	}
	conn, err := net.DialTimeout("tcp", instance.proxyURL.Host, 5*time.Second)
	if err != nil {
		t.Fatalf("dial whistle proxy: %v", err)
	}
	defer conn.Close()
	if _, err := fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n",
		method, target, parsed.Host); err != nil {
		t.Fatalf("write raw request: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	payload, err := io.ReadAll(conn)
	if err != nil {
		t.Logf("原始请求读取失败（记录仍可能已写入）: %v", err)
	}
	return string(payload)
}

// TestProbeSessionsEndpointShape 观察 Q1：路由、方法、body 解析、鉴权与压缩。
func TestProbeSessionsEndpointShape(t *testing.T) {
	instance := startWhistleWithOptions(t, whistleOptions{})
	proxy := &http.Client{Transport: probeTransport(t, instance), Timeout: 30 * time.Second}
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/plain")
		_, _ = w.Write([]byte("endpoint:" + r.Method + ":" + r.URL.Path))
	}))
	t.Cleanup(fixture.Close)

	client := probeSessionsClient(t)
	for index, method := range []string{http.MethodGet, http.MethodPost, http.MethodGet} {
		path := fmt.Sprintf("/endpoint/%02d", index)
		status, _, err := probeSend(t, proxy, method, fixture.URL+path, nil, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("发送 %s %s 失败: status=%d err=%v", method, path, status, err)
		}
	}
	ids := probeAllIDs(t, instance.controlURL)
	t.Logf("缓存记录 ids=%v", ids)
	if len(ids) != 3 {
		t.Fatalf("缓存里有 %d 条记录，期望 3", len(ids))
	}

	t.Run("get query is ignored", func(t *testing.T) {
		status, header, body := probeSessionsRaw(t, client, instance.controlURL, http.MethodGet,
			"/cgi-bin/sessions?method=POST&count=1&subUrl=%2Fendpoint%2F01", nil, nil)
		t.Logf("GET 带 query：status=%d content-type=%q content-encoding=%q 实体=%s",
			status, header.Get("content-type"), header.Get("content-encoding"), probePreview(body))
		if status != http.StatusOK {
			t.Fatalf("GET 返回 %d", status)
		}
		records := probeSessionsRecords(t, header, body)
		t.Logf("GET 返回 %d 条（源码 body-parser 给 req.body={}，getSessionsForApi 只读 req.body）", len(records))
		if len(records) != 3 {
			t.Fatalf("GET 返回 %d 条，按源码 query 完全不参与过滤，应返回全部 3 条", len(records))
		}
	})

	t.Run("post json body is the only parsing path", func(t *testing.T) {
		records := probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 1, "method": "POST"})
		t.Logf("POST JSON {count:1,method:POST} 返回 %d 条: %v", len(records),
			probeSessionsIDs(t, records))
		if len(records) != 1 {
			t.Fatalf("method 过滤应只返回 POST 记录，实际 %d 条", len(records))
		}
	})

	t.Run("wrong content type silently returns unfiltered", func(t *testing.T) {
		payload, err := json.Marshal(map[string]any{"count": 1, "method": "POST"})
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		status, header, body := probeSessionsRaw(t, client, instance.controlURL, http.MethodPost,
			"/cgi-bin/sessions", map[string]string{"content-type": "text/plain"}, payload)
		t.Logf("POST JSON + text/plain：status=%d 实体=%s", status, probePreview(body))
		if status != http.StatusOK {
			t.Fatalf("POST text/plain 返回 %d", status)
		}
		records := probeSessionsRecords(t, header, body)
		if len(records) != 3 {
			t.Fatalf("content-type 不符时 body 不会被解析，应返回全部 3 条，实际 %d 条", len(records))
		}
		t.Logf("body 未解析时接口不报错、直接返回未过滤结果（静默失效）")
	})

	t.Run("urlencoded body and nested header filter", func(t *testing.T) {
		status, header, body := probeSessionsRaw(t, client, instance.controlURL, http.MethodPost,
			"/cgi-bin/sessions",
			map[string]string{"content-type": "application/x-www-form-urlencoded"},
			[]byte("count=1&method=POST"))
		t.Logf("urlencoded {count=1,method=POST}：status=%d", status)
		if status != http.StatusOK {
			t.Fatalf("urlencoded 调用返回 %d", status)
		}
		if records := probeSessionsRecords(t, header, body); len(records) != 1 {
			t.Fatalf("urlencoded 的 method 过滤返回 %d 条，期望 1 条", len(records))
		}

		// 同一份记录里带一个请求头，用于验证对象型参数 reqHeader 能否走 urlencoded 的 qs 展开。
		status, _, err := probeSend(t, proxy, http.MethodGet, fixture.URL+"/endpoint/header", nil,
			map[string]string{"x-w2x-probe": "yes"})
		if err != nil || status != http.StatusOK {
			t.Fatalf("发送带头请求失败: status=%d err=%v", status, err)
		}
		status, header, body = probeSessionsRaw(t, client, instance.controlURL, http.MethodPost,
			"/cgi-bin/sessions",
			map[string]string{"content-type": "application/x-www-form-urlencoded"},
			[]byte("count=5&reqHeader%5Bname%5D=x-w2x-probe&reqHeader%5BsubValue%5D=yes"))
		t.Logf("urlencoded reqHeader[name]/[subValue]：status=%d 实体=%s", status, probePreview(body))
		if status != http.StatusOK {
			t.Fatalf("urlencoded reqHeader 调用返回 %d", status)
		}
		records := probeSessionsRecords(t, header, body)
		t.Logf("对象型 reqHeader 经 urlencoded 展开后命中 %d 条", len(records))
		if len(records) != 1 {
			t.Fatalf("reqHeader 过滤应命中 1 条，实际 %d 条", len(records))
		}
	})

	t.Run("trailing slash is a different route", func(t *testing.T) {
		status, header, body := probeSessionsRaw(t, client, instance.controlURL, http.MethodPost,
			"/cgi-bin/sessions/", map[string]string{"content-type": "application/json"}, []byte(`{}`))
		t.Logf("POST /cgi-bin/sessions/：status=%d content-type=%q 实体=%s",
			status, header.Get("content-type"), probePreview(body))
		if status == http.StatusOK {
			t.Errorf("/cgi-bin/sessions/* 走 service 路由，不应返回 200")
		}
	})

	t.Run("gzip negotiation", func(t *testing.T) {
		identityRecords := probeSessionsPost(t, client, instance.controlURL, map[string]any{"count": 120})
		status, header, body := probeSessionsPostRaw(t, client, instance.controlURL,
			map[string]any{"count": 120})
		_ = status
		t.Logf("identity 请求：content-encoding=%q 实体 %d 字节，%d 条记录",
			header.Get("content-encoding"), len(body), len(identityRecords))
		if encoding := header.Get("content-encoding"); encoding != "" {
			t.Errorf("identity 请求不该被压缩，实际 content-encoding=%q", encoding)
		}

		status, header, body = probeSessionsRaw(t, client, instance.controlURL, http.MethodPost,
			"/cgi-bin/sessions",
			map[string]string{"content-type": "application/json", "accept-encoding": "gzip"},
			[]byte(`{"count":120}`))
		t.Logf("accept-encoding: gzip + 非空结果：status=%d content-encoding=%q 压缩实体 %d 字节",
			status, header.Get("content-encoding"), len(body))
		if strings.EqualFold(header.Get("content-encoding"), "gzip") {
			if records := probeSessionsRecords(t, header, body); len(records) != len(identityRecords) {
				t.Errorf("解压后记录数=%d，与 identity 请求的 %d 条不一致", len(records), len(identityRecords))
			}
		} else {
			t.Logf("未压缩返回，说明 JSON 串长度低于 sendGzip 的 512 字符阈值")
		}

		// 空结果只有 "[]" 两个字符，低于 GZIP_THRESHOLD（512），即使协商 gzip 也是明文。
		status, header, body = probeSessionsRaw(t, client, instance.controlURL, http.MethodPost,
			"/cgi-bin/sessions",
			map[string]string{"content-type": "application/json", "accept-encoding": "gzip"},
			[]byte(`{"startId":"9999999999999-000"}`))
		t.Logf("accept-encoding: gzip + 空结果：status=%d content-encoding=%q 实体=%s",
			status, header.Get("content-encoding"), probePreview(body))
		if encoding := header.Get("content-encoding"); encoding != "" {
			t.Errorf("空结果低于阈值，不该压缩，实际 content-encoding=%q", encoding)
		}
		t.Logf("调用不需要任何鉴权头（实例未配置 username/password；与 get-data 同一套鉴权中间件）")
	})
}

// TestProbeSessionsPagination 观察 Q2：startId 语义、未知/淘汰游标、count 之外的分页事实。
func TestProbeSessionsPagination(t *testing.T) {
	instance := startWhistleWithOptions(t, whistleOptions{})
	proxy := &http.Client{Transport: probeTransport(t, instance), Timeout: 30 * time.Second}
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/plain")
		_, _ = w.Write([]byte("page:" + r.URL.Path))
	}))
	t.Cleanup(fixture.Close)
	client := probeSessionsClient(t)

	send := func(path string) {
		t.Helper()
		status, _, err := probeSend(t, proxy, http.MethodGet, fixture.URL+path, nil, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("发送 %s 失败: status=%d err=%v", path, status, err)
		}
	}
	for index := 0; index < 7; index++ {
		send(fmt.Sprintf("/pg/%02d", index))
	}
	ids := probeAllIDs(t, instance.controlURL)
	t.Logf("7 条记录 ids=%v", ids)
	if len(ids) != 7 {
		t.Fatalf("记录数=%d，期望 7", len(ids))
	}

	t.Run("startId is exclusive", func(t *testing.T) {
		page := probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 2, "startId": ids[1]})
		pageIDs := probeSessionsIDs(t, page)
		t.Logf("startId=%q 返回 %v", ids[1], pageIDs)
		if len(pageIDs) != 2 || pageIDs[0] != ids[2] {
			t.Errorf("startId 应从其后一条开始（不含自身），实际 %v", pageIDs)
		}
	})

	t.Run("unknown startId between records", func(t *testing.T) {
		fabricated := ids[2] + "0"
		for _, id := range ids {
			if id == fabricated {
				t.Fatalf("构造的游标意外存在: %s", fabricated)
			}
		}
		pageIDs := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 2, "startId": fabricated}))
		t.Logf("未知 startId=%q 返回 %v", fabricated, pageIDs)
		if len(pageIDs) == 0 || pageIDs[0] != ids[3] {
			t.Errorf("未知游标应二分到第一个更大的 id（%q），实际 %v", ids[3], pageIDs)
		}
	})

	t.Run("startId outside the cache", func(t *testing.T) {
		newer := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 2, "startId": "9999999999999-000"}))
		t.Logf("晚于缓存的 startId 返回 %v（getIdIndex 返回 -1 → 空数组）", newer)
		if len(newer) != 0 {
			t.Errorf("晚于缓存的游标应返回空数组，实际 %v", newer)
		}
		older := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 2, "startId": "1000000000000-000"}))
		t.Logf("早于缓存的 startId 返回 %v", older)
		if len(older) != 2 || older[0] != ids[0] {
			t.Errorf("早于缓存的游标应从头返回，实际 %v", older)
		}
	})

	t.Run("numeric startId is ignored", func(t *testing.T) {
		pageIDs := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 2, "startId": 1}))
		t.Logf("JSON 数字 startId=1 返回 %v（util.isString 为假 → 当作未指定）", pageIDs)
		if len(pageIDs) != 2 || pageIDs[0] != ids[0] {
			t.Errorf("数字 startId 应被忽略并从缓存开头返回，实际 %v", pageIDs)
		}
	})

	t.Run("startTime cursor repeats the same millisecond", func(t *testing.T) {
		stamp := probeSessionsTimestamp(t, ids[0])
		pageIDs := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 2, "startTime": stamp}))
		t.Logf("startTime=%d（取自 %q）返回 %v", stamp, ids[0], pageIDs)
		if len(pageIDs) == 0 || pageIDs[0] != ids[0] {
			t.Errorf("startTime 是字符串前缀，\"<ts>-NNN\" > \"<ts>\"，应重复返回该毫秒的第一条 %q，实际 %v",
				ids[0], pageIDs)
		}
	})

	t.Run("startTime overrides an older startId", func(t *testing.T) {
		stamp := probeSessionsTimestamp(t, ids[6])
		if stamp == probeSessionsTimestamp(t, ids[0]) {
			t.Logf("ids[0] 与 ids[6] 落在同一毫秒，字符串比较下无法区分游标先后，跳过该子用例")
			return
		}
		pageIDs := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 2, "startId": ids[0], "startTime": stamp}))
		t.Logf("startId=%q + startTime=%d 返回 %v（源码取两者较大的那个）", ids[0], stamp, pageIDs)
		if len(pageIDs) == 0 {
			t.Fatalf("组合游标返回空结果")
		}
		if pageIDs[0] == ids[1] {
			t.Errorf("startId 应被更大的 startTime 取代，实际仍从 %q 之后开始", ids[0])
		}
	})

	t.Run("fewer than count means the scan reached the tail", func(t *testing.T) {
		pageIDs := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 5, "startId": ids[5]}))
		t.Logf("startId=%q&count=5 返回 %v（少于 count → 已扫到缓存末尾）", ids[5], pageIDs)
		if len(pageIDs) != 1 || pageIDs[0] != ids[6] {
			t.Errorf("尾部页应只有 1 条 %q，实际 %v", ids[6], pageIDs)
		}
		empty := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 5, "startId": ids[6]}))
		t.Logf("startId=%q&count=5 返回 %v（空结果与“已到末尾”不可区分）", ids[6], empty)
	})

	t.Run("insert during paging loses nothing", func(t *testing.T) {
		first := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 2}))
		if len(first) != 2 {
			t.Fatalf("第一页只有 %d 条", len(first))
		}
		send("/pg/insert-a")
		send("/pg/insert-b")
		seen := append([]string{}, first...)
		cursor := first[len(first)-1]
		pages := 0
		for {
			page := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
				map[string]any{"count": 2, "startId": cursor}))
			if len(page) == 0 {
				break
			}
			for _, id := range page {
				if probeSessionsHas(seen, id) {
					t.Fatalf("分页出现重复记录 %q: %v", id, seen)
				}
				seen = append(seen, id)
			}
			cursor = page[len(page)-1]
			pages++
			if pages > 10 {
				t.Fatalf("分页没有收敛")
			}
		}
		all := probeAllIDs(t, instance.controlURL)
		t.Logf("分页累计 %d 条，缓存当前 %d 条；扫描期间插入 2 条仍在末尾被读到", len(seen), len(all))
		if len(seen) != len(all) {
			t.Errorf("分页覆盖 %d 条，缓存有 %d 条（插入的记录不应造成漏项）", len(seen), len(all))
		}
	})
}

// TestProbeSessionsCountAndLatest 观察 Q2：count 上限/钳位与 latest 语义（需要 >120 条记录）。
func TestProbeSessionsCountAndLatest(t *testing.T) {
	instance := startWhistleWithOptions(t, whistleOptions{})
	proxy := &http.Client{Transport: probeTransport(t, instance), Timeout: 30 * time.Second}
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/plain")
		_, _ = w.Write([]byte("count:" + r.URL.Path))
	}))
	t.Cleanup(fixture.Close)
	client := probeSessionsClient(t)

	const total = 125
	for index := 0; index < total; index++ {
		status, _, err := probeSend(t, proxy, http.MethodGet, fmt.Sprintf("%s/cnt/%03d", fixture.URL, index), nil, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("发送 /cnt/%03d 失败: status=%d err=%v", index, status, err)
		}
	}
	ids := probeAllIDs(t, instance.controlURL)
	if len(ids) != total {
		t.Fatalf("缓存 %d 条，期望 %d 条", len(ids), total)
	}
	t.Logf("缓存 %d 条记录，id 头尾：%q ... %q", len(ids), ids[0], ids[len(ids)-1])

	counts := []struct {
		label string
		value any
		want  int
	}{
		{"count=119", 119, 119},
		{"count=120", 120, 120},
		{"count=121", 121, 120},
		{"count=130", 130, 120},
		{"count=200", 200, 120},
		{"count=0", 0, 120},
		{"count=-5", -5, 120},
		{"count=\"5\" 字符串", "5", 5},
	}
	for _, entry := range counts {
		records := probeSessionsPost(t, client, instance.controlURL, map[string]any{"count": entry.value})
		t.Logf("%s → 返回 %d 条", entry.label, len(records))
		if len(records) != entry.want {
			t.Errorf("%s 返回 %d 条，期望 %d 条（MAX_COUNT=120）", entry.label, len(records), entry.want)
		}
	}

	latest := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
		map[string]any{"count": 3, "latest": true}))
	t.Logf("count=3&latest=true 返回 %v，缓存尾部为 %v", latest, ids[len(ids)-3:])
	if len(latest) != 3 || latest[2] != ids[len(ids)-1] {
		t.Errorf("latest 应返回缓存最新的 3 条并保持升序，实际 %v", latest)
	}
	latestScoped := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
		map[string]any{"count": 3, "latest": true, "startId": ids[0]}))
	t.Logf("count=3&latest=true&startId=%q 返回 %v", ids[0], latestScoped)
	if len(latestScoped) != 3 || latestScoped[2] != ids[len(ids)-1] {
		t.Errorf("latest+startId 应在 (startId, 末尾] 区间里取最新 3 条，实际 %v", latestScoped)
	}
	// latest 是 truthy 判断：JSON 字符串 "false" 同样会打开 latest。
	latestStringFalse := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
		map[string]any{"count": 2, "latest": "false"}))
	t.Logf("latest=\"false\"（字符串）返回 %v：源码只做 truthy 判断，字符串也会打开 latest",
		latestStringFalse)
}

// TestProbeSessionsMethodStatusSemantics 观察 Q3：method/status 的完全相等语义与边缘记录。
func TestProbeSessionsMethodStatusSemantics(t *testing.T) {
	instance := startWhistleWithOptions(t, whistleOptions{})
	proxy := &http.Client{Transport: probeTransport(t, instance), Timeout: 30 * time.Second}
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ms/err500":
			http.Error(w, "boom", http.StatusInternalServerError)
		case "/ms/missing":
			http.Error(w, "gone", http.StatusNotFound)
		default:
			w.Header().Set("content-type", "text/plain")
			_, _ = w.Write([]byte("ms:" + r.Method + ":" + r.URL.Path))
		}
	}))
	t.Cleanup(fixture.Close)
	client := probeSessionsClient(t)

	for _, request := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/ms/get"},
		{http.MethodPost, "/ms/post"},
		{http.MethodGet, "/ms/err500"},
		{http.MethodGet, "/ms/missing"},
	} {
		status, _, err := probeSend(t, proxy, request.method, fixture.URL+request.path, nil, nil)
		if err != nil {
			t.Fatalf("发送 %s %s 失败: %v", request.method, request.path, err)
		}
		t.Logf("%s %s → %d", request.method, request.path, status)
	}

	// 非常规 method：PROPFIND 是 HTTP 解析器已知的方法；小写 get 可能被 Node 的解析器
	// 直接拒绝。两者都只做有界轮询，“没有产生记录”也是要回填的事实，不能当成测试失败。
	propfindResponse := probeSessionsRawRequest(t, instance, "PROPFIND", fixture.URL+"/ms/propfind")
	t.Logf("PROPFIND 原始请求的响应首行=%q", probeFirstLine(propfindResponse))
	lowerResponse := probeSessionsRawRequest(t, instance, "get", fixture.URL+"/ms/lower")
	t.Logf("小写 get 原始请求的响应首行=%q", probeFirstLine(lowerResponse))
	propfindID := probeSessionsWaitID(t, client, instance.controlURL, "/ms/propfind", 5*time.Second)
	lowerID := probeSessionsWaitID(t, client, instance.controlURL, "/ms/lower", 3*time.Second)
	if propfindID == "" {
		t.Logf("PROPFIND 没有写入记录（HttpServer 在解析阶段就拒绝了这个方法）")
	}
	if lowerID == "" {
		t.Logf("小写 get 没有写入记录：Node 的 HTTP 解析器不接受非规范大小写的方法名，" +
			"所以记录里的 req.method 实际上只会是大写形式")
	}

	all := probeSessionsPost(t, client, instance.controlURL, map[string]any{"count": 120})
	allIDs := probeSessionsIDs(t, all)
	t.Logf("全部 %d 条记录", len(allIDs))
	for _, record := range all {
		if recordedURL, ok := probeString(record, "url"); ok &&
			(strings.Contains(recordedURL, "/ms/lower") || strings.Contains(recordedURL, "/ms/propfind")) {
			method, _ := probeSideField(record, "req", "method")
			t.Logf("%s 的 req.method=%v", recordedURL, method)
		}
	}
	getID := probeSessionsIDByURL(t, all, "/ms/get")
	postID := probeSessionsIDByURL(t, all, "/ms/post")
	err500ID := probeSessionsIDByURL(t, all, "/ms/err500")
	missingID := probeSessionsIDByURL(t, all, "/ms/missing")
	if getID == "" || postID == "" || err500ID == "" || missingID == "" {
		t.Fatalf("基础记录不完整: get=%q post=%q err500=%q missing=%q", getID, postID, err500ID, missingID)
	}
	if lowerID != "" && lowerID == getID {
		t.Errorf("小写 get 与 GET 两条记录的 id 相同，无法区分")
	}

	methodCases := []struct {
		label  string
		filter any
		check  func(t *testing.T, ids []string)
	}{
		{"method=GET", "GET", func(t *testing.T, ids []string) {
			if !probeSessionsHas(ids, getID) {
				t.Errorf("method=GET 应命中 GET 记录")
			}
			if lowerID != "" && probeSessionsHas(ids, lowerID) {
				t.Errorf("method=GET 不应命中小写 get 记录（checkMethod 完全相等比较）")
			}
			if probeSessionsHas(ids, postID) {
				t.Errorf("method=GET 不应命中 POST 记录")
			}
		}},
		{"method=[get]", []string{"get"}, func(t *testing.T, ids []string) {
			t.Logf("数组形式先 join() 再 toUpperCase()，小写 get 记录仍不匹配")
			if lowerID != "" && probeSessionsHas(ids, lowerID) {
				t.Errorf("method=[get] 不应命中小写 get 记录")
			}
		}},
		{"method=post", "post", func(t *testing.T, ids []string) {
			if !probeSessionsHas(ids, postID) {
				t.Errorf("method=post 应命中 POST 记录（过滤器被大写）")
			}
		}},
		{"method=PROPFIND", "PROPFIND", func(t *testing.T, ids []string) {
			if propfindID == "" {
				t.Logf("没有 PROPFIND 记录可命中，跳过断言")
				return
			}
			if !probeSessionsHas(ids, propfindID) {
				t.Errorf("method=PROPFIND 应命中非标准方法记录")
			}
		}},
		{"method=GET,POST", "GET,POST", func(t *testing.T, ids []string) {
			if !probeSessionsHas(ids, getID) || !probeSessionsHas(ids, postID) {
				t.Errorf("逗号列表应同时命中 GET 与 POST")
			}
		}},
		{"method=\"GET, POST\"（逗号后带空格）", "GET, POST", func(t *testing.T, ids []string) {
			t.Logf("split(',') 后不 trim，第二项是 \" POST\"，与 req.method 不相等")
			if probeSessionsHas(ids, postID) {
				t.Errorf("带空格的逗号列表不应命中 POST 记录")
			}
		}},
	}
	for _, entry := range methodCases {
		ids := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 120, "method": entry.filter}))
		t.Logf("%s → %d 条 %v", entry.label, len(ids), ids)
		entry.check(t, ids)
	}

	statusCases := []struct {
		label  string
		filter any
		check  func(t *testing.T, ids []string)
	}{
		{"status=200", 200, func(t *testing.T, ids []string) {
			if !probeSessionsHas(ids, getID) || probeSessionsHas(ids, err500ID) {
				t.Errorf("status=200 命中集合异常")
			}
		}},
		{"status=500", 500, func(t *testing.T, ids []string) {
			if !probeSessionsHas(ids, err500ID) || len(ids) != 1 {
				t.Errorf("status=500 应只命中 500 记录，实际 %v", ids)
			}
		}},
		{"status=5xx", "5xx", func(t *testing.T, ids []string) {
			t.Logf("checkStatus 是 String(statusCode).toUpperCase() 的完全相等比较，5xx 不是通配")
			if len(ids) != 0 {
				t.Errorf("status=5xx 不应命中任何记录（没有通配语义），实际 %v", ids)
			}
		}},
		{"status=[500,404]", []string{"500", "404"}, func(t *testing.T, ids []string) {
			if !probeSessionsHas(ids, err500ID) || !probeSessionsHas(ids, missingID) || len(ids) != 2 {
				t.Errorf("数组形式多状态应命中 500 与 404，实际 %v", ids)
			}
		}},
		{"status=\"500,404\"", "500,404", func(t *testing.T, ids []string) {
			if !probeSessionsHas(ids, err500ID) || !probeSessionsHas(ids, missingID) {
				t.Errorf("逗号串应命中 500 与 404")
			}
		}},
		{"status=\"500, 404\"（逗号后带空格）", "500, 404", func(t *testing.T, ids []string) {
			if probeSessionsHas(ids, missingID) {
				t.Errorf("\" 404\" 带前导空格不应命中 404 记录")
			}
			if !probeSessionsHas(ids, err500ID) {
				t.Errorf("500 仍应命中")
			}
		}},
		{"statusCode=500（别名）", nil, func(t *testing.T, ids []string) {
			if len(ids) != 1 || !probeSessionsHas(ids, err500ID) {
				t.Errorf("statusCode 别名应等价于 status，实际 %v", ids)
			}
		}},
	}
	for _, entry := range statusCases {
		payload := map[string]any{"count": 120}
		if entry.label == "statusCode=500（别名）" {
			payload["statusCode"] = "500"
		} else {
			payload["status"] = entry.filter
		}
		ids := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL, payload))
		t.Logf("%s → %d 条 %v", entry.label, len(ids), ids)
		entry.check(t, ids)
	}

	t.Run("in flight record has UNDEFINED status", func(t *testing.T) {
		holdStarted := make(chan struct{})
		holdRelease := make(chan struct{})
		var startedOnce, releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(holdRelease) }) }
		hold := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			startedOnce.Do(func() { close(holdStarted) })
			<-holdRelease
			_, _ = w.Write([]byte("held"))
		}))
		t.Cleanup(func() {
			release()
			hold.Close()
		})
		marker := probeMarker("hold-status")
		// 结果用 channel 传回测试主体再打印：在测试结束后的 goroutine 里调 t.Logf 会 panic。
		type sendResult struct {
			status int
			err    error
		}
		done := make(chan sendResult, 1)
		go func() {
			status, _, err := probeSend(t, proxy, http.MethodGet, hold.URL+"/ms/hold?"+marker, nil, nil)
			done <- sendResult{status: status, err: err}
		}()
		select {
		case <-holdStarted:
		case <-time.After(10 * time.Second):
			t.Fatalf("fixture 没有收到在途请求")
		}
		inflight := probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 5, "subUrl": marker})
		inflightIDs := probeSessionsIDs(t, inflight)
		t.Logf("在途记录（按 subUrl 命中）%v", inflightIDs)
		if len(inflight) != 1 {
			t.Fatalf("在途记录数=%d，期望 1", len(inflight))
		}
		probeLog(t, "在途记录字段", probeRecordKeys(inflight[0]))
		status, ok := probeSideField(inflight[0], "res", "statusCode")
		t.Logf("在途记录 res.statusCode 存在=%t 值=%v（缺失时 String(undefined) 得到 \"UNDEFINED\"）", ok, status)
		if ok {
			t.Errorf("在途记录不应已有 statusCode")
		}
		undefined := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 5, "status": "undefined"}))
		t.Logf("status=undefined 命中 %v", undefined)
		if !probeSessionsHas(undefined, inflightIDs[0]) {
			t.Errorf("status=undefined 应命中在途记录（String(undefined).toUpperCase()==\"UNDEFINED\"）")
		}
		release()
		select {
		case result := <-done:
			t.Logf("在途请求完成: status=%d err=%v", result.status, result.err)
		case <-time.After(10 * time.Second):
			t.Errorf("释放后在途请求没有结束")
		}
	})

	t.Run("connect tunnel record", func(t *testing.T) {
		tlsFixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("tls-ok"))
		}))
		t.Cleanup(tlsFixture.Close)
		parsed, err := url.Parse(tlsFixture.URL)
		if err != nil {
			t.Fatalf("parse tls fixture: %v", err)
		}
		tunnelURL := "127.0.0.1:" + parsed.Port()
		status, _, err := probeSend(t, proxy, http.MethodGet,
			"https://"+tunnelURL+"/ms/tls?"+probeMarker("tls"), nil, nil)
		t.Logf("HTTPS 请求（自签证书，客户端不信任）: status=%d err=%v", status, err)
		if err == nil {
			t.Fatalf("客户端居然信任了自签证书，隧道场景不成立")
		}
		deadline := time.Now().Add(probeRecordTimeout)
		var tunnel map[string]any
		for time.Now().Before(deadline) && tunnel == nil {
			for _, record := range probeSessionsPost(t, client, instance.controlURL,
				map[string]any{"count": 120, "type": "TUNNEL"}) {
				if recordedURL, ok := probeString(record, "url"); ok && recordedURL == tunnelURL {
					tunnel = record
					break
				}
			}
			if tunnel == nil {
				time.Sleep(50 * time.Millisecond)
			}
		}
		if tunnel == nil {
			t.Fatalf("没有出现 isHttps 隧道记录")
		}
		probeLog(t, "隧道记录", tunnel)
		tunnelID, _ := probeString(tunnel, "id")
		connectIDs := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 120, "method": "CONNECT"}))
		t.Logf("method=CONNECT 命中 %d 条：%v", len(connectIDs), connectIDs)
		if !probeSessionsHas(connectIDs, tunnelID) {
			t.Errorf("method=CONNECT 应命中隧道记录")
		}
		// checkUrl 对 isHttps 记录拼 tunnel:// 前缀（且不小写）。
		subIDs := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 120, "subUrl": "tunnel://"}))
		t.Logf("subUrl=tunnel:// 命中 %d 条：%v", len(subIDs), subIDs)
		if !probeSessionsHas(subIDs, tunnelID) {
			t.Errorf("subUrl=tunnel:// 应命中隧道记录")
		}
		portIDs := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 120, "subUrl": "127.0.0.1:" + parsed.Port()}))
		t.Logf("subUrl=127.0.0.1:%s 命中 %d 条", parsed.Port(), len(portIDs))
	})
}

// TestProbeSessionsAbortedStatus 观察错误/中断记录的 status 匹配（字符串状态）。
func TestProbeSessionsAbortedStatus(t *testing.T) {
	instance := startWhistleWithOptions(t, whistleOptions{rulesEnabled: true})
	proxy := &http.Client{Transport: probeTransport(t, instance), Timeout: 30 * time.Second}
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/plain")
		_, _ = w.Write([]byte("abort-fixture"))
	}))
	t.Cleanup(fixture.Close)
	host, port := probeRootURL(t, fixture.URL)
	client := probeControlClient(t, instance)
	probeWriteList(t, client, control.ManagedSessionListName,
		control.HTTPSInterceptBaseline+host+":"+port+" enable://abortRes\n", true)

	marker := probeMarker("abort-status")
	status, _, err := probeSend(t, proxy, http.MethodGet, fixture.URL+"/abort?"+marker, nil, nil)
	t.Logf("abortRes 请求: status=%d err=%v", status, err)
	records := probeWaitRecords(t, instance.controlURL, marker, probeRecordTimeout, nil)
	statusValue, _ := probeSideField(records[0], "res", "statusCode")
	text, ok := statusValue.(string)
	if !ok || !strings.HasPrefix(text, "aborted") {
		t.Fatalf("abortRes 记录的 statusCode=%v，期望 'aborted (NNN)'", statusValue)
	}
	sessionsClient := probeSessionsClient(t)
	recordIDs := probeSessionsIDs(t, probeSessionsPost(t, sessionsClient, instance.controlURL,
		map[string]any{"count": 5, "subUrl": marker}))
	t.Logf("按 subUrl 命中中断记录 %v", recordIDs)
	if len(recordIDs) != 1 {
		t.Fatalf("中断记录数=%d，期望 1", len(recordIDs))
	}
	// checkStatus 比较的是完整的 String(statusCode).toUpperCase()，所以前缀不成立。
	prefix := probeSessionsIDs(t, probeSessionsPost(t, sessionsClient, instance.controlURL,
		map[string]any{"count": 5, "status": "aborted"}))
	t.Logf("status=aborted（前缀）命中 %v", prefix)
	if len(prefix) != 0 {
		t.Errorf("status=aborted 是前缀不是完全相等，不应命中 %q", text)
	}
	exact := probeSessionsIDs(t, probeSessionsPost(t, sessionsClient, instance.controlURL,
		map[string]any{"count": 5, "status": strings.ToLower(text)}))
	t.Logf("status=%q（完整字符串、小写）命中 %v", strings.ToLower(text), exact)
	if !probeSessionsHas(exact, recordIDs[0]) {
		t.Errorf("status 过滤大小写不敏感，完整字符串应命中")
	}
}

// TestProbeSessionsSubURLHeaderAndType 观察 Q3：subUrl、reqHeader/resHeader、type。
func TestProbeSessionsSubURLHeaderAndType(t *testing.T) {
	instance := startWhistleWithOptions(t, whistleOptions{})
	proxy := &http.Client{Transport: probeTransport(t, instance), Timeout: 30 * time.Second}
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/sub/html"):
			w.Header().Set("content-type", "text/html")
			w.Header().Add("set-cookie", "w2x=1; Path=/")
			w.Header().Add("set-cookie", "w2x=2; Path=/")
			_, _ = w.Write([]byte("<html>sub</html>"))
		case strings.HasPrefix(r.URL.Path, "/sub/json"):
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(`{"sub":true}`))
		case strings.HasPrefix(r.URL.Path, "/sub/err500"):
			http.Error(w, "sub-boom", http.StatusInternalServerError)
		default:
			w.Header().Set("content-type", "text/plain")
			_, _ = w.Write([]byte("sub:" + r.URL.Path))
		}
	}))
	t.Cleanup(fixture.Close)
	client := probeSessionsClient(t)

	status, _, err := probeSend(t, proxy, http.MethodGet, fixture.URL+"/sub/Alpha", nil, nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("发送 /sub/Alpha 失败: status=%d err=%v", status, err)
	}
	probeSessionsSendDup(t, proxy, fixture.URL+"/sub/html-dup", "x-dup", []string{"one", "two"})
	// 这条请求是 type=JSON、jsonID 的 fixture 来源：漏掉它会让后面按 URL 找不到记录，
	// 表现为“fixture 记录不完整”，而不是筛选语义出问题。
	status, _, err = probeSend(t, proxy, http.MethodGet, fixture.URL+"/sub/json", nil, nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("发送 /sub/json 失败: status=%d err=%v", status, err)
	}
	status, _, err = probeSend(t, proxy, http.MethodPost, fixture.URL+"/sub/post", []byte("body"),
		map[string]string{"x-token": "HelloWorld"})
	if err != nil {
		t.Fatalf("发送 /sub/post 失败: %v", err)
	}
	t.Logf("/sub/post 状态码=%d", status)
	status, _, err = probeSend(t, proxy, http.MethodGet, fixture.URL+"/sub/err500", nil, nil)
	if err != nil {
		t.Fatalf("发送 /sub/err500 失败: %v", err)
	}
	t.Logf("/sub/err500 状态码=%d", status)
	// 路径里带 encodeURIComponent 形式的空格，用于比较两套过滤器的编码兼容性。
	status, _, err = probeSend(t, proxy, http.MethodGet, fixture.URL+"/sub/enc%20space", nil, nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("发送 /sub/enc%%20space 失败: status=%d err=%v", status, err)
	}

	// 记录在请求到达时就写进缓存，正常不需要等待；这里仍按有界轮询取值，
	// 避免偶发的可见性延迟被误判成“fixture 记录不存在”（固定 sleep 既慢又不可靠）。
	const fixtureRecordWait = 5 * time.Second
	alphaID := probeSessionsWaitID(t, client, instance.controlURL, "/sub/Alpha", fixtureRecordWait)
	jsonID := probeSessionsWaitID(t, client, instance.controlURL, "/sub/json", fixtureRecordWait)
	postID := probeSessionsWaitID(t, client, instance.controlURL, "/sub/post", fixtureRecordWait)
	if alphaID == "" || jsonID == "" || postID == "" {
		t.Fatalf("fixture 记录在 %s 内没有全部出现: alpha=%q json=%q post=%q",
			fixtureRecordWait, alphaID, jsonID, postID)
	}

	subCases := []struct {
		label  string
		filter string
		want   string
	}{
		{"subUrl=/sub/alpha（小写）", "/sub/alpha", alphaID},
		{"subUrl=/SUB/ALPHA（大写）", "/SUB/ALPHA", alphaID},
		{"subUrl=alpha（片段）", "alpha", alphaID},
	}
	for _, entry := range subCases {
		ids := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 120, "subUrl": entry.filter}))
		t.Logf("%s → %d 条", entry.label, len(ids))
		if !probeSessionsHas(ids, entry.want) {
			t.Errorf("%s 未命中 %q", entry.label, entry.want)
		}
	}

	// encodeURIComponent 形式：get-data 的 checkHeader 额外比较编码后的关键字，
	// sessions 的 checkUrl 没有这一步。
	encoded := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
		map[string]any{"count": 120, "subUrl": "enc space"}))
	encodedViaGetData := probeEnvelopeIDs(t, probeGetData(t, instance.controlURL,
		"count=5&startTime=0&url="+url.QueryEscape("enc space")), "newIds")
	t.Logf("subUrl=\"enc space\" → sessions %d 条，get-data url=\"enc space\" → %d 条",
		len(encoded), len(encodedViaGetData))
	if len(encoded) != 0 {
		t.Errorf("checkUrl 不做 encodeURIComponent 比较，不应命中 %%%%20 形式的记录")
	}
	if len(encodedViaGetData) != 1 {
		t.Logf("get-data 也没有命中编码形式（%d 条），两套过滤器的编码差异需要重新核对", len(encodedViaGetData))
	}

	headerCases := []struct {
		label  string
		filter map[string]any
		expect bool
		wantID string
	}{
		{"reqHeader name=x-token", map[string]any{"name": "x-token"}, true, postID},
		{"reqHeader name=X-Token（大写名）", map[string]any{"name": "X-Token"}, false, ""},
		{"reqHeader name=x-token&subValue=hello", map[string]any{"name": "x-token", "subValue": "hello"}, true, postID},
		{"reqHeader name=x-token&subValue=zzz", map[string]any{"name": "x-token", "subValue": "zzz"}, false, ""},
		{"resHeader name=set-cookie&subValue=w2x=2", map[string]any{"name": "set-cookie", "subValue": "w2x=2"}, true, ""},
		{"reqHeader name=x-dup", map[string]any{"name": "x-dup"}, true, ""},
	}
	for _, entry := range headerCases {
		ids := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 120, "reqHeader": entry.filter}))
		// set-cookie 是响应头，必须换成 resHeader 才有意义。
		if strings.Contains(entry.label, "resHeader") {
			ids = probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
				map[string]any{"count": 120, "resHeader": entry.filter}))
		}
		t.Logf("%s → %d 条 %v", entry.label, len(ids), ids)
		if entry.expect && len(ids) == 0 {
			t.Errorf("%s 应有命中", entry.label)
		}
		if !entry.expect && len(ids) != 0 {
			t.Errorf("%s 不应命中，实际 %v", entry.label, ids)
		}
		if entry.wantID != "" && !probeSessionsHas(ids, entry.wantID) {
			t.Errorf("%s 未命中预期记录 %q", entry.label, entry.wantID)
		}
	}

	typeCases := []struct {
		label  string
		filter string
		expect bool
		wantID string
	}{
		{"type=JSON", "JSON", true, jsonID},
		{"type=HTML", "HTML", true, ""},
		{"type=ERROR", "ERROR", true, ""},
		{"type=NOPE（未知值）", "NOPE", false, ""},
	}
	for _, entry := range typeCases {
		ids := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 120, "type": entry.filter}))
		t.Logf("%s → %d 条 %v", entry.label, len(ids), ids)
		if entry.expect && len(ids) == 0 {
			t.Errorf("%s 应有命中", entry.label)
		}
		if !entry.expect && len(ids) != 0 {
			t.Errorf("%s 应返回空（checkType 对未知值返回 undefined），实际 %v", entry.label, ids)
		}
		if entry.wantID != "" && !probeSessionsHas(ids, entry.wantID) {
			t.Errorf("%s 未命中预期记录 %q", entry.label, entry.wantID)
		}
	}
}

// TestProbeSessionsRecordShape 观察 Q4：与 get-data 同一记录的字段形状对比。
func TestProbeSessionsRecordShape(t *testing.T) {
	instance := startWhistleWithOptions(t, whistleOptions{})
	proxy := &http.Client{Transport: probeTransport(t, instance), Timeout: 30 * time.Second}
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.Header().Add("set-cookie", "w2x=1; Path=/")
		w.Header().Add("set-cookie", "w2x=2; Path=/")
		w.Header().Set("x-probe-res", "res-value")
		_, _ = w.Write([]byte(`{"shape":true}`))
	}))
	t.Cleanup(fixture.Close)
	client := probeSessionsClient(t)

	marker := probeMarker("shape")
	status, _, err := probeSend(t, proxy, http.MethodPost, fixture.URL+"/shape?"+marker,
		[]byte("shape-request-body"), map[string]string{"x-token": "HelloWorld"})
	if err != nil || status != http.StatusOK {
		t.Fatalf("发送 /shape 失败: status=%d err=%v", status, err)
	}
	probeWaitRecords(t, instance.controlURL, marker, probeRecordTimeout, func(records []map[string]any) bool {
		_, ok := probeNumber(records[0], "endTime")
		return ok
	})

	viaGetData := probeDataRecords(t, probeGetData(t, instance.controlURL,
		"count=5&startTime=0&url="+url.QueryEscape(marker)))
	if len(viaGetData) != 1 {
		t.Fatalf("get-data 记录数=%d，期望 1", len(viaGetData))
	}
	viaSessions := probeSessionsPost(t, client, instance.controlURL,
		map[string]any{"count": 5, "subUrl": marker})
	if len(viaSessions) != 1 {
		t.Fatalf("sessions 记录数=%d，期望 1", len(viaSessions))
	}
	getDataRecord := viaGetData[0]
	sessionRecord := viaSessions[0]

	t.Logf("sessions 响应顶层类型=数组，单条记录顶层字段=%v", probeKeys(sessionRecord))
	t.Logf("get-data 记录顶层字段=%v", probeKeys(getDataRecord))
	t.Logf("sessions 记录 req 字段=%v res 字段=%v",
		probeKeys(mustObject(t, sessionRecord, "req")), probeKeys(mustObject(t, sessionRecord, "res")))
	t.Logf("sessions 记录字段清单=%v", probeRecordKeys(sessionRecord))

	for _, key := range []string{"id", "url", "startTime", "endTime", "isHttps", "captureError",
		"reqError", "resError", "rules", "rulesHeaders", "frames"} {
		t.Logf("字段 %s：sessions 存在=%t get-data 存在=%t", key,
			hasMapKey(sessionRecord, key), hasMapKey(getDataRecord, key))
	}
	if diff := probeSessionsDiffKeys(getDataRecord, sessionRecord); len(diff) != 0 {
		t.Logf("sessions 与 get-data 同一条记录的差异字段=%v", diff)
		for _, key := range diff {
			t.Logf("  差异 %s: sessions=%v get-data=%v", key,
				probeShortValue(sessionRecord[key]), probeShortValue(getDataRecord[key]))
		}
	} else {
		t.Logf("sessions 与 get-data 的同一条记录逐字段完全一致")
	}
	for _, side := range []string{"req", "res"} {
		left := mustObject(t, sessionRecord, side)
		right := mustObject(t, getDataRecord, side)
		if diff := probeSessionsDiffKeys(right, left); len(diff) != 0 {
			t.Logf("%s 差异字段=%v", side, diff)
		}
	}
	if _, ok := sessionRecord["id"].(string); !ok {
		t.Errorf("sessions 记录缺少 id")
	}
	if body, ok := probeSideField(sessionRecord, "res", "body"); !ok || body != "" {
		t.Logf("sessions 记录的 res.body=%v（toBase64String 会把 Buffer 换成 base64 并把 body 置空串）", body)
	}
	if _, ok := probeSideField(sessionRecord, "res", "base64"); !ok {
		t.Errorf("sessions 记录的响应正文没有 base64")
	}

	t.Run("in flight record shape", func(t *testing.T) {
		holdStarted := make(chan struct{})
		holdRelease := make(chan struct{})
		var startedOnce, releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(holdRelease) }) }
		hold := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			startedOnce.Do(func() { close(holdStarted) })
			<-holdRelease
			_, _ = w.Write([]byte("held-shape"))
		}))
		t.Cleanup(func() {
			release()
			hold.Close()
		})
		holdMarker := probeMarker("shape-hold")
		go func() {
			_, _, _ = probeSend(t, proxy, http.MethodGet, hold.URL+"/shape-hold?"+holdMarker, nil, nil)
		}()
		select {
		case <-holdStarted:
		case <-time.After(10 * time.Second):
			t.Fatalf("fixture 没有收到在途请求")
		}
		records := probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 5, "subUrl": holdMarker})
		if len(records) != 1 {
			t.Fatalf("在途记录数=%d，期望 1", len(records))
		}
		t.Logf("在途记录字段=%v", probeRecordKeys(records[0]))
		probeLog(t, "在途记录 res", records[0]["res"])
		probeLog(t, "在途记录 req", probeShortValue(records[0]["req"]))
		release()
	})
}

// hasMapKey 判断 map 里是否存在该键（值为 null 也算存在）。
func hasMapKey(record map[string]any, key string) bool {
	_, ok := record[key]
	return ok
}

// probeShortValue 把字段值压成日志友好的短字符串，避免把 base64 正文整段打出来。
func probeShortValue(value any) any {
	switch typed := value.(type) {
	case nil:
		return nil
	case string:
		if len(typed) > 64 {
			return fmt.Sprintf("<字符串 %d 字符>", len(typed))
		}
		return typed
	case map[string]any:
		return map[string]any{"__keys": probeKeys(typed)}
	default:
		return typed
	}
}

// TestProbeSessionsNoSideEffects 观察 Q5：调用 sessions 后 get-data 读到的记录是否逐字段不变。
func TestProbeSessionsNoSideEffects(t *testing.T) {
	instance := startWhistleWithOptions(t, whistleOptions{})
	proxy := &http.Client{Transport: probeTransport(t, instance), Timeout: 30 * time.Second}
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/plain")
		_, _ = w.Write([]byte("side-effect-response-body"))
	}))
	t.Cleanup(fixture.Close)
	client := probeSessionsClient(t)

	marker := probeMarker("side")
	status, _, err := probeSend(t, proxy, http.MethodPost, fixture.URL+"/side?"+marker,
		[]byte("side-effect-request-body"), nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("发送 /side 失败: status=%d err=%v", status, err)
	}
	probeWaitRecords(t, instance.controlURL, marker, probeRecordTimeout, func(records []map[string]any) bool {
		_, ok := probeNumber(records[0], "endTime")
		return ok
	})

	readViaGetData := func() map[string]any {
		t.Helper()
		records := probeDataRecords(t, probeGetData(t, instance.controlURL,
			"count=5&startTime=0&url="+url.QueryEscape(marker)))
		if len(records) != 1 {
			t.Fatalf("get-data 记录数=%d，期望 1", len(records))
		}
		return records[0]
	}
	baseline := readViaGetData()
	baselineReqBody, _ := probeDecodeBase64(t, baseline, "req", "base64")
	baselineResBody, _ := probeDecodeBase64(t, baseline, "res", "base64")
	baselineReqSize, _ := probeSideNumber(baseline, "req", "size")
	baselineResSize, _ := probeSideNumber(baseline, "res", "size")
	t.Logf("首次 get-data：req base64 %d 字符 / size=%d，res base64 %d 字符 / size=%d",
		len(baselineReqBody), baselineReqSize, len(baselineResBody), baselineResSize)

	viaSessions := func() map[string]any {
		t.Helper()
		records := probeSessionsPost(t, client, instance.controlURL,
			map[string]any{"count": 5, "subUrl": marker})
		if len(records) != 1 {
			t.Fatalf("sessions 记录数=%d，期望 1", len(records))
		}
		return records[0]
	}
	firstSessions := viaSessions()
	secondSessions := viaSessions()
	if diff := probeSessionsDiffKeys(firstSessions, secondSessions); len(diff) != 0 {
		t.Errorf("两次 sessions 调用读到的同一记录不一致: %v", diff)
	}

	after := readViaGetData()
	if diff := probeSessionsDiffKeys(baseline, after); len(diff) != 0 {
		t.Errorf("调用 sessions 后 get-data 读到的记录发生变化: %v", diff)
		for _, key := range diff {
			t.Logf("  差异 %s: 之前=%v 之后=%v", key,
				probeShortValue(baseline[key]), probeShortValue(after[key]))
		}
	}
	for _, side := range []string{"req", "res"} {
		left := mustObject(t, baseline, side)
		right := mustObject(t, after, side)
		if diff := probeSessionsDiffKeys(left, right); len(diff) != 0 {
			t.Errorf("%s 在 sessions 调用后发生变化: %v", side, diff)
		}
	}
	afterReqBody, _ := probeDecodeBase64(t, after, "req", "base64")
	afterResBody, _ := probeDecodeBase64(t, after, "res", "base64")
	t.Logf("调用 sessions 后：req base64 %d 字符，res base64 %d 字符，body 字段 req=%v res=%v",
		len(afterReqBody), len(afterResBody),
		probeShortValue(mustObject(t, after, "req")["body"]),
		probeShortValue(mustObject(t, after, "res")["body"]))
	if !bytes.Equal(baselineReqBody, afterReqBody) || !bytes.Equal(baselineResBody, afterResBody) {
		t.Errorf("正文（base64 解码后）在 sessions 调用后不再逐字节相同")
	}
	if reqSize, _ := probeSideNumber(after, "req", "size"); reqSize != baselineReqSize {
		t.Errorf("req.size 从 %d 变成 %d", baselineReqSize, reqSize)
	}
	if resSize, _ := probeSideNumber(after, "res", "size"); resSize != baselineResSize {
		t.Errorf("res.size 从 %d 变成 %d", baselineResSize, resSize)
	}
}

// TestProbeSessionsEvictedCursor 观察 Q2：startId 已被清理时 getIdIndex 的行为（较慢，需灌满 3× 容量）。
func TestProbeSessionsEvictedCursor(t *testing.T) {
	const cacheSize = 600
	instance := startWhistleWithOptions(t, whistleOptions{requestCacheSize: cacheSize})
	proxy := &http.Client{Transport: probeTransport(t, instance), Timeout: 30 * time.Second}
	client := probeSessionsClient(t)
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/plain")
		_, _ = w.Write([]byte("evict-ok"))
	}))
	t.Cleanup(fixture.Close)

	const fill = 3*cacheSize + 1
	for index := 0; index < fill; index++ {
		status, _, err := probeSend(t, proxy, http.MethodGet, fmt.Sprintf("%s/evict/%04d", fixture.URL, index), nil, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("发送 /evict/%04d 失败: status=%d err=%v", index, status, err)
		}
	}
	before := probeAllIDs(t, instance.controlURL)
	t.Logf("灌入 %d 条后可见 %d 条，anchor 取第 11 条 %q", fill, len(before), before[10])
	if len(before) < 3*cacheSize {
		t.Fatalf("可见记录只有 %d 条，未达到强制截断条件", len(before))
	}
	anchor := before[10]

	deadline := time.Now().Add(90 * time.Second)
	evicted := false
	for time.Now().Before(deadline) {
		probe := probeGetData(t, instance.controlURL, "startTime=-1&composerReqId="+url.QueryEscape(anchor))
		if _, present := probeDataObject(t, probe)["composerTime"].(map[string]any); !present {
			evicted = true
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if !evicted {
		t.Fatalf("90s 内缓存没有被清理（anchor=%q 仍可见）", anchor)
	}
	retained := probeAllIDs(t, instance.controlURL)
	t.Logf("清理后可见 %d 条，保留窗口起点 %q", len(retained), retained[0])

	lost := 0
	for _, id := range before {
		if id > anchor && id < retained[0] {
			lost++
		}
	}
	t.Logf("anchor 与保留窗口起点之间静默消失的已观察请求数=%d", lost)

	pageIDs := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
		map[string]any{"count": 2, "startId": anchor}))
	t.Logf("被淘汰 startId=%q 返回 %v", anchor, pageIDs)
	for _, id := range pageIDs {
		if id <= anchor {
			t.Errorf("返回了不晚于被淘汰游标的记录 %q（重复或回退）", id)
		}
	}
	if len(pageIDs) != 2 || pageIDs[0] != retained[0] {
		t.Logf("起点与保留窗口首条 %q 不同（getIdIndex 取第一个更大的 id）", retained[0])
	}

	aliveIDs := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
		map[string]any{"count": 2, "startId": retained[0]}))
	t.Logf("存活 startId=%q 返回 %v", retained[0], aliveIDs)
	if len(aliveIDs) != 2 || aliveIDs[0] != retained[1] {
		t.Errorf("存活游标应从 %q 之后开始，实际 %v", retained[0], aliveIDs)
	}

	tailIDs := probeSessionsIDs(t, probeSessionsPost(t, client, instance.controlURL,
		map[string]any{"count": 120, "startId": retained[len(retained)-3]}))
	t.Logf("保留窗口倒数第三条之后 &count=120 返回 %d 条（少于 count → 已到末尾）", len(tailIDs))
	if len(tailIDs) != 2 {
		t.Errorf("尾部应有 2 条记录，实际 %d 条", len(tailIDs))
	}
}

// TestProbeSessionsLargeBody 观察 Q6：大正文一次能返回多少、过滤掉的记录是否完全不出现在响应里。
func TestProbeSessionsLargeBody(t *testing.T) {
	instance := startWhistleWithOptions(t, whistleOptions{})
	proxy := &http.Client{Transport: probeTransport(t, instance), Timeout: 60 * time.Second}
	client := probeSessionsClient(t)

	const bigBody = 512 * 1024
	const padRecords = 8
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/big/pad") {
			body := probeFill(bigBody, 7)
			w.Header().Set("content-type", "application/octet-stream")
			w.Header().Set("content-length", strconv.Itoa(len(body)))
			_, _ = w.Write(body)
			return
		}
		w.Header().Set("content-type", "text/plain")
		_, _ = w.Write([]byte("small:" + r.URL.Path))
	}))
	t.Cleanup(fixture.Close)

	// 8 条 512 KiB 的 GET 记录 + 1 条小正文 POST 记录：过滤 method=POST 时，8 条大正文
	// 都不该出现在响应里，这才能区分“过滤在前、序列化在后”和“先序列化再过滤”。
	for index := 0; index < padRecords; index++ {
		status, payload, err := probeSend(t, proxy, http.MethodGet,
			fmt.Sprintf("%s/big/pad/%02d", fixture.URL, index), nil, nil)
		if err != nil || status != http.StatusOK || len(payload) != bigBody {
			t.Fatalf("发送 /big/pad/%02d 失败: status=%d len=%d err=%v", index, status, len(payload), err)
		}
	}
	status, _, err := probeSend(t, proxy, http.MethodPost, fixture.URL+"/big/special", []byte("req"), nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("发送 /big/special 失败: status=%d err=%v", status, err)
	}
	probeWaitRecords(t, instance.controlURL, "/big/special", probeRecordTimeout, func(records []map[string]any) bool {
		_, ok := probeSideNumber(records[0], "res", "size")
		return ok
	})

	allBytes, allRecords := probeSessionsBytes(t, client, instance.controlURL, map[string]any{"count": 120})
	t.Logf("%d 条记录（其中 %d 条 512 KiB 正文）一页响应：%d 字节，%d 条记录，每条约 %d 字节",
		padRecords+1, padRecords, allBytes, len(allRecords),
		allBytes/maxInt64(int64(len(allRecords)), 1))
	var totalBody int64
	for _, record := range allRecords {
		if size, ok := probeSideNumber(record, "res", "size"); ok {
			totalBody += size
		}
	}
	t.Logf("响应里 res.size 合计 %d 字节；base64 放大 4/3 后约 %d 字节，实测 %d 字节",
		totalBody, totalBody*4/3, allBytes)
	if len(allRecords) != padRecords+1 {
		t.Fatalf("未过滤一页记录数=%d，期望 %d", len(allRecords), padRecords+1)
	}

	filteredBytes, filteredRecords := probeSessionsBytes(t, client, instance.controlURL,
		map[string]any{"count": 120, "method": "POST"})
	t.Logf("method=POST 过滤后一页：%d 字节，%d 条记录", filteredBytes, len(filteredRecords))
	if len(filteredRecords) != 1 {
		t.Fatalf("method=POST 记录数=%d，期望 1", len(filteredRecords))
	}
	if filteredBytes*4 >= allBytes {
		t.Errorf("过滤后响应 %d 字节，未明显小于未过滤的 %d 字节：被过滤记录不应参与序列化",
			filteredBytes, allBytes)
	}

	// 命中一条大正文记录：既没有单页字节上限的证据，也没有单条正文截断。
	bigBytes, bigRecords := probeSessionsBytes(t, client, instance.controlURL,
		map[string]any{"count": 120, "subUrl": "/big/pad/00"})
	t.Logf("subUrl=/big/pad/00 一页：%d 字节，%d 条记录", bigBytes, len(bigRecords))
	if len(bigRecords) != 1 {
		t.Fatalf("subUrl 过滤记录数=%d，期望 1", len(bigRecords))
	}
	body, ok := probeDecodeBase64(t, bigRecords[0], "res", "base64")
	if !ok || len(body) != bigBody {
		t.Fatalf("大正文长度=%d，期望 %d（sessions 没有单条截断）", len(body), bigBody)
	}
	if bigBytes < int64(bigBody)*4/3 {
		t.Errorf("单条大正文一页只有 %d 字节，小于 base64 理论长度 %d，可能被截断",
			bigBytes, int64(bigBody)*4/3)
	}

	getDataBytes, getDataEnvelope := probeGetDataBytes(t, instance.controlURL, "count=100&startTime=0")
	t.Logf("同缓存 get-data 一页（count=100）%d 字节，%d 条记录",
		getDataBytes, len(probeDataRecords(t, getDataEnvelope)))
}
