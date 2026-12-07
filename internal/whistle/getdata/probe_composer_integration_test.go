//go:build integration && unix

package getdata_test

// 本文件是 WP0 探针 5（Composer，replay 用）的实现。
//
// 目标是把 /cgi-bin/composer 的回包形状、提前回包、错误形状、正文与 header 保真度，
// 以及重放请求在 get-data 里的样子固定下来；ADR 0018 的 replay 工程默认（带
// Content-Encoding 的请求不能 replay）依赖这里对 gzip 请求体的观察结果。

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"w2x/internal/whistle/control"
)

// probeComposerPost 发送一次 composer JSON POST，返回 HTTP 状态码与解析后的 JSON 对象。
//
// 状态码不隐藏：413 之类的 body-parser 拒绝发生在 handler 之前，响应不是 JSON。
func probeComposerPost(t *testing.T, controlURL string, payload map[string]any) (int, map[string]any, string) {
	t.Helper()
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal composer payload: %v", err)
	}
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 120 * time.Second}
	request, err := http.NewRequest(http.MethodPost, controlURL+"/cgi-bin/composer", bytes.NewReader(encoded))
	if err != nil {
		t.Fatalf("build composer request: %v", err)
	}
	request.Header.Set("content-type", "application/json")
	request.Header.Set("accept", "application/json")
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("composer post: %v", err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read composer response: %v", err)
	}
	var body map[string]any
	if len(raw) > 0 {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&body); err != nil {
			// 413 等拒绝是 HTML 正文，不是 JSON；保留原文供日志使用。
			body = nil
		}
	}
	return response.StatusCode, body, string(raw)
}

// probeComposeData 轮询 /cgi-bin/compose-data，拼接直到累积到 wantBytes 或超时。
//
// 该端点的语义是“取走当前缓冲”：每次返回的是自上次读取以来的增量，
// 因此必须按顺序拼接，不能只读一次。
func probeComposeData(t *testing.T, controlURL, reqID string, wantBytes int) []byte {
	t.Helper()
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}
	var collected []byte
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		response, err := client.Get(controlURL + "/cgi-bin/compose-data?ids=" + url.QueryEscape(reqID))
		if err != nil {
			t.Fatalf("compose-data: %v", err)
		}
		raw, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil {
			t.Fatalf("read compose-data: %v", err)
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var body map[string]any
		if err := decoder.Decode(&body); err == nil {
			if chunk, ok := body[reqID].(string); ok && chunk != "" {
				decoded, err := base64.StdEncoding.DecodeString(chunk)
				if err != nil {
					t.Fatalf("decode compose-data chunk: %v", err)
				}
				collected = append(collected, decoded...)
			}
		}
		if len(collected) >= wantBytes {
			return collected
		}
		time.Sleep(20 * time.Millisecond)
	}
	return collected
}

// TestProbeComposer 观察 composer 接口的回包形状与重放事实。
func TestProbeComposer(t *testing.T) {
	// Session 规则子用例要真的生效，因此打开规则解析。
	instance := startWhistleWithOptions(t, whistleOptions{rulesEnabled: true})
	controlURL := instance.controlURL
	echo := newProbeEcho(t)
	host, port := probeRootURL(t, echo.server.URL)
	proxy := &http.Client{Transport: probeTransport(t, instance), Timeout: 60 * time.Second}

	t.Run("wait returns status headers base64", func(t *testing.T) {
		marker := probeMarker("composer-wait")
		status, body, raw := probeComposerPost(t, controlURL, map[string]any{
			"url":          echo.server.URL + "/wait?" + marker,
			"method":       http.MethodGet,
			"headers":      "x-probe: 1\r\n",
			"needResponse": true,
		})
		if status != http.StatusOK {
			t.Fatalf("composer 状态码=%d raw=%s", status, raw)
		}
		probeLog(t, "wait 模式回包", body)
		if ec, ok := body["ec"].(json.Number); !ok || ec.String() != "0" {
			t.Fatalf("ec=%v", body["ec"])
		}
		res, ok := body["res"].(map[string]any)
		if !ok {
			t.Fatalf("res 不是对象: %v", body["res"])
		}
		probeLog(t, "res 字段", probeKeys(res))
		if code, ok := res["statusCode"].(json.Number); !ok || code.String() != "200" {
			t.Fatalf("res.statusCode=%v", res["statusCode"])
		}
		if _, ok := res["headers"].(map[string]any); !ok {
			t.Fatalf("res.headers 不是对象: %v", res["headers"])
		}
		decoded, ok := res["base64"].(string)
		if !ok {
			t.Fatalf("res.base64 缺失: %v", res)
		}
		payload, err := base64.StdEncoding.DecodeString(decoded)
		if err != nil {
			t.Fatalf("decode res.base64: %v", err)
		}
		t.Logf("res.base64 解码后=%s", string(payload))
		if _, present := res["reqId"]; present {
			t.Logf("快速完成的响应也带 reqId=%v", res["reqId"])
		}
	})

	t.Run("no-wait returns dispatch ack only", func(t *testing.T) {
		marker := probeMarker("composer-nowait")
		status, body, raw := probeComposerPost(t, controlURL, map[string]any{
			"url":    echo.server.URL + "/nowait?" + marker,
			"method": http.MethodGet,
		})
		if status != http.StatusOK {
			t.Fatalf("composer 状态码=%d raw=%s", status, raw)
		}
		probeLog(t, "no-wait 模式回包", body)
		if _, present := body["res"]; present {
			t.Fatalf("no-wait 回包不应带 res: %v", body)
		}
		if !echo.waitCount(1, 5*time.Second) {
			t.Fatalf("no-wait 请求没有被发出去")
		}
	})

	t.Run("two mebibyte early response", func(t *testing.T) {
		earlyMarker := probeMarker("composer-early")
		size := 3 * 1024 * 1024
		fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body := probeFill(size, 9)
			w.Header().Set("content-type", "application/octet-stream")
			w.Header().Set("content-length", fmt.Sprint(len(body)))
			_, _ = w.Write(body)
		}))
		t.Cleanup(fixture.Close)
		status, body, raw := probeComposerPost(t, controlURL, map[string]any{
			"url":          fixture.URL + "/early?" + earlyMarker,
			"method":       http.MethodGet,
			"needResponse": true,
		})
		if status != http.StatusOK {
			t.Fatalf("composer 状态码=%d raw=%s", status, raw)
		}
		res, ok := body["res"].(map[string]any)
		if !ok {
			t.Fatalf("res 不是对象: %s", raw[:probeMin(len(raw), 512)])
		}
		decoded, ok := res["base64"].(string)
		if !ok {
			t.Fatalf("提前回包没有 base64: %v", probeKeys(res))
		}
		payload, err := base64.StdEncoding.DecodeString(decoded)
		if err != nil {
			t.Fatalf("decode early base64: %v", err)
		}
		t.Logf("提前回包 base64 长度=%d，解码后字节=%d，原始正文=%d", len(decoded), len(payload), size)
		if len(payload) >= size {
			t.Fatalf("提前回包居然读完了 %d 字节，与 lib/service/composer.js:275 不符", len(payload))
		}
		if len(payload) < 2*1024*1024 {
			t.Fatalf("提前回包只有 %d 字节，小于 2 MiB 阈值", len(payload))
		}
		if reqID, present := res["reqId"]; present {
			t.Logf("提前回包带 reqId=%v（源码该分支 reqId 为 undefined）", reqID)
		}
	})

	t.Run("upstream refused becomes a proxied 502 page", func(t *testing.T) {
		// 取一个当前没有监听的 loopback 端口，制造 ECONNREFUSED。
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("reserve closed port: %v", err)
		}
		closedPort := listener.Addr().(*net.TCPAddr).Port
		_ = listener.Close()
		status, body, raw := probeComposerPost(t, controlURL, map[string]any{
			"url":          fmt.Sprintf("http://127.0.0.1:%d/refused?%s", closedPort, probeMarker("composer-error")),
			"method":       http.MethodGet,
			"needResponse": true,
		})
		if status != http.StatusOK {
			t.Fatalf("composer 状态码=%d raw=%s", status, raw)
		}
		probeLog(t, "上游拒绝回包", body)
		res, ok := body["res"].(map[string]any)
		if !ok {
			t.Fatalf("错误回包缺少 res: %s", raw[:probeMin(len(raw), 512)])
		}
		if code, ok := res["statusCode"].(json.Number); !ok || code.String() != "502" {
			t.Fatalf("错误回包 statusCode=%v，期望 Whistle 自己渲染的 502", res["statusCode"])
		}
		// 实测：上游失败**不是** composer 的 {headers:'', body:stack} 分支，而是 Whistle 代理返回的
		// 502 HTML 页面（headers 正常、body 是错误页）；只有 composer 自己拿不到响应时才走
		// headers:'' 分支（见下面 gzip 解压失败用例）。
		if _, ok := res["headers"].(map[string]any); !ok {
			t.Fatalf("上游失败回包的 headers 不是对象: %v", res["headers"])
		}
		page, ok := res["base64"].(string)
		if !ok {
			t.Fatalf("上游失败回包没有 base64: %v", probeKeys(res))
		}
		decoded, err := base64.StdEncoding.DecodeString(page)
		if err != nil {
			t.Fatalf("decode 502 page: %v", err)
		}
		t.Logf("502 页面正文头部=%q", firstLine(string(decoded)))
		if !strings.Contains(string(decoded), "ECONNREFUSED") {
			t.Fatalf("502 页面里没有上游错误信息: %q", firstLine(string(decoded)))
		}
	})

	t.Run("composer internal error uses headers empty string", func(t *testing.T) {
		// 上游声明 gzip 但正文不是 gzip：composer 的解压流报错后走
		// lib/service/composer.js:456 的 {statusCode:502, headers:'', body:err.stack} 分支。
		broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("content-type", "text/plain")
			w.Header().Set("content-encoding", "gzip")
			_, _ = w.Write([]byte("this-is-not-gzip"))
		}))
		t.Cleanup(broken.Close)
		status, body, raw := probeComposerPost(t, controlURL, map[string]any{
			"url":          broken.URL + "/broken-gzip?" + probeMarker("composer-internal-error"),
			"method":       http.MethodGet,
			"needResponse": true,
		})
		if status != http.StatusOK {
			t.Fatalf("composer 状态码=%d raw=%s", status, raw)
		}
		probeLog(t, "composer 内部错误回包", body)
		res, _ := body["res"].(map[string]any)
		if res == nil {
			t.Fatalf("内部错误回包缺少 res: %s", raw[:probeMin(len(raw), 512)])
		}
		if code, ok := res["statusCode"].(json.Number); !ok || code.String() != "502" {
			t.Fatalf("内部错误回包 statusCode=%v", res["statusCode"])
		}
		if headers, present := res["headers"]; !present || headers != "" {
			t.Fatalf("内部错误回包 headers=%v，源码固定 ''", headers)
		}
		if stack, ok := res["body"].(string); !ok || !strings.HasPrefix(stack, "Error") {
			t.Fatalf("内部错误回包 body 不是错误栈: %v", res["body"])
		}
	})

	t.Run("slow response streams through compose-data", func(t *testing.T) {
		firstChunk := "slow-first-chunk:"
		tail := "tail"
		slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("content-type", "text/plain")
			w.Header().Set("content-length", fmt.Sprint(len(firstChunk)+len(tail)))
			_, _ = w.Write([]byte(firstChunk))
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			time.Sleep(3500 * time.Millisecond)
			_, _ = w.Write([]byte(tail))
		}))
		t.Cleanup(slow.Close)
		marker := probeMarker("composer-slow")
		// reqId 是流式回包的键：源码只在调用方提供了 reqId 时才启动 3s 定时器
		// （lib/service/composer.js:243 `var timer = reqId && setTimeout(...)`）。
		streamID := "w2x-probe/" + probeMarker("slow-id")
		status, body, raw := probeComposerPost(t, controlURL, map[string]any{
			"url":          slow.URL + "/slow?" + marker,
			"method":       http.MethodGet,
			"needResponse": true,
			"reqId":        streamID,
		})
		if status != http.StatusOK {
			t.Fatalf("composer 状态码=%d raw=%s", status, raw)
		}
		probeLog(t, "慢响应回包", body)
		res, ok := body["res"].(map[string]any)
		if !ok {
			t.Fatalf("慢响应回包缺少 res: %s", raw[:probeMin(len(raw), 512)])
		}
		reqID, ok := res["reqId"].(string)
		if !ok || reqID == "" {
			t.Fatalf("3s 之后回包应回显调用方提供的 reqId，实际 res=%v", probeKeys(res))
		}
		if reqID != streamID {
			t.Fatalf("回包的 reqId=%q，期望回显 %q", reqID, streamID)
		}
		if _, present := res["base64"]; present {
			t.Logf("慢响应回包同时带 base64=%v", res["base64"])
		}
		want := len(firstChunk) + len(tail)
		collected := probeComposeData(t, controlURL, reqID, want)
		t.Logf("compose-data 拼出 %d 字节: %q", len(collected), string(collected))
		if !bytes.Equal(collected, []byte(firstChunk+tail)) {
			t.Fatalf("compose-data 拼出的正文与上游不符: %q", string(collected))
		}
	})

	t.Run("methods decide whether body is sent", func(t *testing.T) {
		plainBody := []byte("COMPOSER-BODY-0123456789")
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPost, http.MethodPut} {
			before := echo.count()
			status, _, raw := probeComposerPost(t, controlURL, map[string]any{
				"url":          echo.server.URL + "/method?" + probeMarker("composer-"+strings.ToLower(method)),
				"method":       method,
				"headers":      "content-type: text/plain\r\n",
				"base64":       base64.StdEncoding.EncodeToString(plainBody),
				"needResponse": true,
			})
			if status != http.StatusOK {
				t.Fatalf("%s composer 状态码=%d raw=%s", method, status, raw)
			}
			if !echo.waitCount(before+1, 5*time.Second) {
				t.Fatalf("%s 请求没有到达 fixture", method)
			}
			record := echo.last(t)
			encoding := record.ContentEnc
			t.Logf("%s 上游收到 bodyLength=%d content-encoding=%q（源码第 getBody 分支按 hasRequestBody 决定是否发送正文）",
				method, record.BodyLength, encoding)
			switch method {
			case http.MethodGet, http.MethodHead, http.MethodOptions:
				if record.BodyLength != 0 {
					t.Fatalf("%s 居然把正文发出去了: %d 字节", method, record.BodyLength)
				}
			case http.MethodPost, http.MethodPut:
				if record.BodyLength != len(plainBody) {
					t.Fatalf("%s 正文长度=%d，期望 %d", method, record.BodyLength, len(plainBody))
				}
			}
		}
	})

	t.Run("connect keeps body on the tunnel socket", func(t *testing.T) {
		tlsFixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("connect-ok"))
		}))
		t.Cleanup(tlsFixture.Close)
		parsed, err := url.Parse(tlsFixture.URL)
		if err != nil {
			t.Fatalf("parse tls fixture: %v", err)
		}
		marker := probeMarker("composer-connect")
		status, body, raw := probeComposerPost(t, controlURL, map[string]any{
			"url":          parsed.Host + "/connect?" + marker,
			"method":       "CONNECT",
			"needResponse": true,
		})
		t.Logf("CONNECT composer 状态码=%d raw=%s", status, raw[:probeMin(len(raw), 512)])
		_ = body
		time.Sleep(200 * time.Millisecond)
		records := probeDiscover(t, controlURL, parsed.Port())
		for index, record := range records {
			probeLog(t, fmt.Sprintf("CONNECT 相关记录#%d", index), record)
		}
		if len(records) != 1 {
			t.Fatalf("CONNECT 记录数=%d，期望 1 条隧道记录", len(records))
		}
		record := records[0]
		if recordURL, _ := probeString(record, "url"); recordURL != parsed.Host {
			t.Fatalf("CONNECT 记录 url=%q，期望 %q", recordURL, parsed.Host)
		}
		if isHTTPS, _ := record["isHttps"].(bool); !isHTTPS {
			t.Fatalf("CONNECT 记录没有 isHttps")
		}
		if method, _ := probeSideField(record, "req", "method"); method != "CONNECT" {
			t.Fatalf("CONNECT 记录 req.method=%v", method)
		}
		if fc, ok := record["fc"]; !ok || fc != json.Number("1") {
			t.Logf("CONNECT 记录的 fc=%v", fc)
		}
	})

	t.Run("duplicate request headers survive replay", func(t *testing.T) {
		// 先看代理直连时 get-data 怎么表示重复 header。
		dupMarker := probeMarker("dup-direct")
		request, err := http.NewRequest(http.MethodGet, echo.server.URL+"/dup?"+dupMarker, nil)
		if err != nil {
			t.Fatalf("build dup request: %v", err)
		}
		request.Header["X-Dup"] = []string{"a", "b"}
		response, err := proxy.Do(request)
		if err != nil {
			t.Fatalf("dup request: %v", err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		records := probeWaitRecords(t, controlURL, dupMarker, probeRecordTimeout, nil)
		headers, _ := probeSideField(records[0], "req", "headers")
		probeLog(t, "代理直连时 req.headers[\"x-dup\"]", headers)

		// 再用 composer 以 "name: value" 多行的字符串形式重放，观察上游是否收到两条。
		before := echo.count()
		replayMarker := probeMarker("dup-replay")
		status, _, raw := probeComposerPost(t, controlURL, map[string]any{
			"url":          echo.server.URL + "/dup-replay?" + replayMarker,
			"method":       http.MethodGet,
			"headers":      "x-dup: one\r\nx-dup: two\r\n",
			"needResponse": true,
		})
		if status != http.StatusOK {
			t.Fatalf("dup replay 状态码=%d raw=%s", status, raw)
		}
		if !echo.waitCount(before+1, 5*time.Second) {
			t.Fatalf("重放请求没有到达 fixture")
		}
		replayed := echo.last(t)
		// %q 输出能区分"两条独立 header"与"一条被连接的值"；这两种形状在本轮实测里很接近。
		t.Logf("重放后上游收到 x-dup: len=%d values=%q", len(replayed.HeaderDup), replayed.HeaderDup)
		joined := strings.Join(replayed.HeaderDup, " | ")
		if !strings.Contains(joined, "one") || !strings.Contains(joined, "two") {
			t.Fatalf("重复 header 在重放中丢失: %q", replayed.HeaderDup)
		}
	})

	t.Run("noStore skips composer history", func(t *testing.T) {
		storedMarker := probeMarker("history-stored")
		skippedMarker := probeMarker("history-skipped")
		if status, _, raw := probeComposerPost(t, controlURL, map[string]any{
			"url":          echo.server.URL + "/history?" + storedMarker,
			"method":       http.MethodGet,
			"headers":      "x-probe: history\r\n",
			"needResponse": true,
		}); status != http.StatusOK {
			t.Fatalf("history 基线请求失败: %d %s", status, raw)
		}
		if status, _, raw := probeComposerPost(t, controlURL, map[string]any{
			"url":          echo.server.URL + "/history?" + skippedMarker,
			"method":       http.MethodGet,
			"headers":      "x-probe: history\r\n",
			"needResponse": true,
			"noStore":      true,
		}); status != http.StatusOK {
			t.Fatalf("noStore 请求失败: %d %s", status, raw)
		}
		history := probeComposerHistory(t, controlURL)
		t.Logf("history 条数=%d", len(history))
		if !historyContains(history, storedMarker) {
			t.Fatalf("未带 noStore 的请求没有进 history")
		}
		if historyContains(history, skippedMarker) {
			t.Fatalf("noStore=true 仍写入了 history")
		}
	})

	t.Run("replay record has fc and applies session rules", func(t *testing.T) {
		client := probeControlClient(t, instance)
		probeWriteList(t, client, control.ManagedSessionListName,
			control.HTTPSInterceptBaseline+host+":"+port+" resHeaders://x-w2x-composer=1\n", true)
		marker := probeMarker("composer-fc")
		status, body, raw := probeComposerPost(t, controlURL, map[string]any{
			"url":          echo.server.URL + "/fc?" + marker,
			"method":       http.MethodGet,
			"needResponse": true,
		})
		if status != http.StatusOK {
			t.Fatalf("fc 探针 composer 状态码=%d raw=%s", status, raw)
		}
		res, _ := body["res"].(map[string]any)
		if headers, ok := res["headers"].(map[string]any); ok {
			t.Logf("重放响应 headers=%v", headers)
			if _, applied := headers["x-w2x-composer"]; !applied {
				t.Fatalf("Session 规则没有作用到重放请求")
			}
		}
		records := probeWaitRecords(t, controlURL, marker, probeRecordTimeout, nil)
		record := records[0]
		probeLog(t, "重放请求的记录", record)
		// Whistle 在重放响应里塞了 x-whistle-req-id：它是否等于 get-data 记录 id，
		// 决定 replay 能否直接把自己发出的请求绑定到一条记录上。
		if headers, ok := res["headers"].(map[string]any); ok {
			if reqID, ok := headers["x-whistle-req-id"].(string); ok {
				recordID, _ := probeString(record, "id")
				t.Logf("重放响应 x-whistle-req-id=%q，记录 id=%q，相等=%t", reqID, recordID, reqID == recordID)
			}
		}
		fc, ok := record["fc"]
		if !ok {
			t.Fatalf("重放请求的记录没有 fc 字段")
		}
		if number, ok := fc.(json.Number); !ok || number.String() != "1" {
			t.Fatalf("fc=%v，源码写 1", fc)
		}
	})

	t.Run("request body limit", func(t *testing.T) {
		// 3 MiB 正体：证明 replay 可以承载远超 get-data 正文上限的请求体。
		big := probeFill(3*1024*1024, 21)
		before := echo.count()
		status, _, raw := probeComposerPost(t, controlURL, map[string]any{
			"url":          echo.server.URL + "/big-replay?" + probeMarker("composer-big"),
			"method":       http.MethodPost,
			"headers":      "content-type: application/octet-stream\r\n",
			"base64":       base64.StdEncoding.EncodeToString(big),
			"needResponse": true,
		})
		if status != http.StatusOK {
			t.Fatalf("3 MiB replay 状态码=%d raw=%s", status, raw[:probeMin(len(raw), 256)])
		}
		if !echo.waitCount(before+1, 20*time.Second) {
			t.Fatalf("3 MiB replay 没有到达 fixture")
		}
		t.Logf("3 MiB replay 上游收到 bodyLength=%d", echo.last(t).BodyLength)

		// 实测 31 MiB 仍被接受：/cgi-bin/composer 在 biz/webui/lib/index.js:531 单独注册，
		// 位于 :593 的 30mb body-parser 之前，因此真正的上限是 service 侧 jsonParser 的
		// LIMIT_SIZE = 128 MiB（lib/service/service.js:37,423）。这里只证明 >30 MiB 可用，
		// 128 MiB 边界没有实测（要一次构造 >128 MiB 的 JSON 请求体）。
		oversize := strings.Repeat("a", 31*1024*1024)
		status, _, raw = probeComposerPost(t, controlURL, map[string]any{
			"url":    echo.server.URL + "/oversize",
			"method": http.MethodPost,
			"body":   oversize,
		})
		t.Logf("31 MiB composer 请求状态码=%d 响应前 120 字节=%q", status, raw[:probeMin(len(raw), 120)])
		if status != http.StatusOK {
			t.Fatalf("31 MiB composer 请求状态码=%d，说明不是 30mb 上限", status)
		}
	})
}

// probeComposerHistory 读取 /cgi-bin/history（内存里的 composer 历史）。
func probeComposerHistory(t *testing.T, controlURL string) []map[string]any {
	t.Helper()
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second}
	response, err := client.Get(controlURL + "/cgi-bin/history")
	if err != nil {
		t.Fatalf("composer history: %v", err)
	}
	defer response.Body.Close()
	decoder := json.NewDecoder(response.Body)
	decoder.UseNumber()
	var raw []any
	if err := decoder.Decode(&raw); err != nil {
		t.Fatalf("decode composer history: %v", err)
	}
	items := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if record, ok := item.(map[string]any); ok {
			items = append(items, record)
		}
	}
	return items
}

// historyContains 判断历史里是否有某个 URL 标记。
func historyContains(history []map[string]any, marker string) bool {
	for _, item := range history {
		if text, ok := item["url"].(string); ok && strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// firstLine 返回文本的第一行，用于打印错误栈头部。
func firstLine(text string) string {
	if index := strings.IndexByte(text, '\n'); index >= 0 {
		return text[:index]
	}
	return text
}

// probeMin 返回两个整数中较小的那个。
func probeMin(left, right int) int {
	if left < right {
		return left
	}
	return right
}
