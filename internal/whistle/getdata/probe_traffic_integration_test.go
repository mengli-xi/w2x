//go:build integration && unix

package getdata_test

// 本文件是 WP0 探针 1（中断与失败记录）、探针 2（rules 字段）、探针 3（正文保留信号）和
// 探针 6（其他字段）的实现。
//
// 断言只覆盖能从 Whistle 2.10.9 源码直接确定的行为；其余观察值用 t.Logf 原样打印，
// 由契约文档按宿主机的实际输出回填。这样探针本身不会因为“还没证实的行为与猜测不一致”而
// 直接失败，也不会把猜测写成断言。

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"w2x/internal/whistle/control"
)

// TestProbeInterruptionRecords 观察上游/客户端中断与 HTTPS 隧道 TLS 失败时记录的字段。
func TestProbeInterruptionRecords(t *testing.T) {
	// 两个子用例要写 managed list 规则，必须让规则真正参与解析（disableAllRules=false）。
	instance := startWhistleWithOptions(t, whistleOptions{rulesEnabled: true})
	proxy := &http.Client{Transport: probeTransport(t, instance), Timeout: 30 * time.Second}

	// 上游中途断开：先写完整响应头与一小段正文（声明 Content-Length 8192），随后直接关连接。
	upstreamAbort := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, buffered, err := hijacker.Hijack()
		if err != nil {
			return
		}
		_, _ = buffered.WriteString(
			"HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 8192\r\n\r\nupstream-partial",
		)
		_ = buffered.Flush()
		_ = conn.Close()
	}))
	t.Cleanup(upstreamAbort.Close)

	// 客户端中途断开：写出第一段后等到客户端真正关闭连接（r.Context().Done()）。
	clientGone := make(chan struct{})
	var goneOnce sync.Once
	holdFixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/plain")
		_, _ = w.Write([]byte("first-chunk:"))
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
		goneOnce.Do(func() { close(clientGone) })
	}))
	t.Cleanup(holdFixture.Close)

	t.Run("upstream aborts mid response", func(t *testing.T) {
		marker := probeMarker("upstream-abort")
		target := upstreamAbort.URL + "/abort?" + marker
		status, payload, err := probeSend(t, proxy, http.MethodGet, target, nil, nil)
		t.Logf("客户端观察: status=%d bodyLen=%d err=%v", status, len(payload), err)
		if err == nil {
			t.Logf("上游中断未被客户端感知，未复现该场景；记录仍会被打印以便比较")
		}
		records := probeWaitRecords(t, instance.controlURL, marker, probeRecordTimeout, nil)
		primer := records[0]
		probeLog(t, "上游中断记录", primer)
		probeLog(t, "上游中断记录字段", probeRecordKeys(primer))
		// 源码（lib/inspectors/data.js:437-479）：handleError 对 Aborted/aborted 走
		// reqError 分支，把 statusCode 写成 'aborted'；其他错误走 resError=502。
		// 实测：上游在响应头之后断开，request/response 时间已写入，因此 setResStatus 不会覆盖
		// statusCode（仍是 200），错误只体现在 reqError + req.body='aborted' 上。
		if reqError, ok := primer["reqError"].(bool); !ok || !reqError {
			t.Fatalf("上游中断记录没有 reqError: %v", primer["reqError"])
		}
		if body, ok := probeSideField(primer, "req", "body"); !ok || body != "aborted" {
			t.Fatalf("上游中断记录的 req.body=%v，源码写 'aborted'", body)
		}
		status2, _ := probeSideField(primer, "res", "statusCode")
		if text, ok := status2.(string); ok {
			if text != "aborted" && !strings.HasPrefix(text, "aborted (") && text != "captureError" {
				t.Fatalf("中断记录的 statusCode 不在源码允许的取值里: %q", text)
			}
			t.Logf("中断记录的 statusCode 是字符串 %q（适配器必须宽松解析）", text)
		} else {
			t.Logf("中断记录的 statusCode=%v（数字：响应头已到达，Whistle 不覆盖真实状态码）", status2)
		}
		if _, ok := probeSideField(primer, "res", "base64"); ok {
			t.Fatalf("中断记录的 res 不应该有完整正文")
		}
	})

	t.Run("client aborts mid response", func(t *testing.T) {
		marker := probeMarker("client-abort")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, holdFixture.URL+"/hold?"+marker, nil)
		if err != nil {
			t.Fatalf("build hold request: %v", err)
		}
		response, err := proxy.Do(request)
		if err != nil {
			t.Fatalf("client abort request never started: %v", err)
		}
		chunk := make([]byte, 4)
		if _, err := io.ReadFull(response.Body, chunk); err != nil {
			t.Fatalf("read first chunk: %v", err)
		}
		cancel()
		_ = response.Body.Close()
		select {
		case <-clientGone:
		case <-time.After(10 * time.Second):
			t.Fatalf("fixture 没有观察到客户端断开")
		}
		records := probeWaitRecords(t, instance.controlURL, marker, probeRecordTimeout, nil)
		probeLog(t, "客户端断开后的即时记录", records[0])
		// 记录字段可能是分阶段写入的：再等一段有界时间观察是否补上终态字段。
		deadline := time.Now().Add(3 * time.Second)
		settled := records[0]
		for time.Now().Before(deadline) {
			current := probeWaitRecords(t, instance.controlURL, marker, probeRecordTimeout, nil)
			if len(current) > 0 {
				settled = current[0]
			}
			if _, ok := probeNumber(settled, "endTime"); ok {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		probeLog(t, "客户端断开后的稳定记录", settled)
		if reqError, ok := settled["reqError"].(bool); !ok || !reqError {
			t.Fatalf("客户端断开记录没有 reqError: %v", settled["reqError"])
		}
		if body, ok := probeSideField(settled, "req", "body"); !ok || body != "aborted" {
			t.Fatalf("客户端断开记录的 req.body=%v，源码写 'aborted'", body)
		}
	})

	// HTTPS 隧道：本地自签证书的 TLS fixture；客户端不信任任何 CA（包括 Whistle 的根证书）。
	tlsFixture := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("tls-ok"))
	}))
	t.Cleanup(tlsFixture.Close)
	parsedTLS, err := url.Parse(tlsFixture.URL)
	if err != nil {
		t.Fatalf("parse tls fixture url: %v", err)
	}
	tlsPort := parsedTLS.Port()

	t.Run("ip tunnel tls failure keeps a connect record", func(t *testing.T) {
		marker := probeMarker("tls-ip")
		target := "https://127.0.0.1:" + tlsPort + "/tls?" + marker
		status, payload, err := probeSend(t, proxy, http.MethodGet, target, nil, nil)
		t.Logf("客户端 HTTPS 请求: status=%d bodyLen=%d err=%v", status, len(payload), err)
		if err == nil {
			t.Fatalf("客户端居然信任了自签证书，场景不成立: %d", status)
		}
		time.Sleep(200 * time.Millisecond)
		all := probeDiscover(t, instance.controlURL, "")
		tunnelRecords := make([]map[string]any, 0, 2)
		for _, record := range all {
			if isHTTPS, ok := record["isHttps"].(bool); ok && isHTTPS {
				tunnelRecords = append(tunnelRecords, record)
			}
		}
		t.Logf("isHttps 记录数=%d", len(tunnelRecords))
		for index, record := range tunnelRecords {
			probeLog(t, fmt.Sprintf("isHttps 记录#%d", index), record)
		}
		if len(tunnelRecords) == 0 {
			t.Logf("没有出现 isHttps 记录：SSE 隧道记录的形状需要另找场景")
			return
		}
		record := tunnelRecords[len(tunnelRecords)-1]
		recordURL, _ := probeString(record, "url")
		if want := "127.0.0.1:" + tlsPort; recordURL != want {
			t.Fatalf("隧道记录 url=%q，源码 lib/tunnel.js:329 写的是 host:port（期望 %q）", recordURL, want)
		}
		if method, ok := probeSideField(record, "req", "method"); !ok || method != "CONNECT" {
			t.Fatalf("隧道记录 req.method=%v，期望 CONNECT", method)
		}
		// 源码 lib/tunnel.js:807：上游 socket 建立后就把 statusCode 写成 code||200，
		// 客户端随后的证书校验失败不会改变这条记录。
		tunnelStatus, ok := probeSideField(record, "res", "statusCode")
		if !ok {
			t.Fatalf("隧道记录没有 res.statusCode")
		}
		if number, isNumber := tunnelStatus.(json.Number); !isNumber || number.String() != "200" {
			t.Fatalf("隧道记录 res.statusCode=%v，期望数字 200", tunnelStatus)
		}
		if _, ok := record["reqError"]; ok {
			t.Logf("隧道记录带 reqError 字段：%v", record["reqError"])
		}
		if _, ok := record["resError"]; ok {
			t.Logf("隧道记录带 resError 字段：%v", record["resError"])
		}
		// URL 过滤：checkItem 对 isHttps 记录拼 'tunnel://' 前缀后再做小写子串匹配
		// （lib/util/data-server.js:585），所以 url=tunnel:// 必须能命中隧道记录。
		tunnelFiltered := probeDiscover(t, instance.controlURL, "tunnel://")
		t.Logf("url=tunnel:// 命中 %d 条，url=127.0.0.1:%s 命中 %d 条",
			len(tunnelFiltered), tlsPort, len(probeDiscover(t, instance.controlURL, "127.0.0.1:"+tlsPort)))
		if len(tunnelFiltered) == 0 {
			t.Fatalf("url=tunnel:// 没有命中隧道记录，与 lib/util/data-server.js:585 不符")
		}
	})

	t.Run("mitm tls failure leaves no record", func(t *testing.T) {
		// 用 Session 规则把域名映射到本地 TLS fixture：Whistle 会对非 IP host 做 MITM
		// （lib/tunnel.js:196-201），客户端不信任 Whistle 根证书时握手失败。
		client := probeControlClient(t, instance)
		probeWriteList(t, client, control.ManagedSessionListName,
			control.HTTPSInterceptBaseline+"w2x-probe-tls.invalid 127.0.0.1:"+tlsPort+"\n", true)
		marker := probeMarker("tls-mitm")
		status, payload, err := probeSend(t, proxy, http.MethodGet,
			"https://w2x-probe-tls.invalid/mitm?"+marker, nil, nil)
		t.Logf("MITM HTTPS 请求: status=%d bodyLen=%d err=%v", status, len(payload), err)
		if err == nil {
			t.Fatalf("客户端居然信任了 Whistle 的 MITM 证书，场景不成立: %d", status)
		}
		time.Sleep(200 * time.Millisecond)
		records := probeDiscover(t, instance.controlURL, marker)
		t.Logf("带标记的内层记录数=%d（源码：MITM 路径不写 CONNECT 记录，握手失败也没有 HTTP 请求记录）",
			len(records))
		if len(records) != 0 {
			probeLog(t, "意外出现的内层记录", records)
			t.Fatalf("握手失败却出现了完整请求记录")
		}
		// 有界轮询 captureError 记录：它由 CONNECT 的 socket 结束事件异步写入。
		deadline := time.Now().Add(10 * time.Second)
		var captured map[string]any
		for time.Now().Before(deadline) {
			for _, record := range probeDiscover(t, instance.controlURL, "w2x-probe-tls.invalid") {
				if flag, ok := record["captureError"].(bool); ok && flag {
					captured = record
					break
				}
			}
			if captured != nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if captured == nil {
			t.Logf("10s 内没有出现 captureError 隧道记录；客户端证书校验失败可能只留下客户端错误")
			return
		}
		probeLog(t, "captureError 隧道记录", captured)
		captureStatus, _ := probeSideField(captured, "res", "statusCode")
		if text, ok := captureStatus.(string); !ok || text != "captureError" {
			t.Fatalf("captureError 记录的 statusCode=%v，期望字符串 'captureError'", captureStatus)
		}
		if body, ok := probeSideField(captured, "req", "body"); !ok || body != "aborted" {
			t.Fatalf("captureError 记录的 req.body=%v，期望 'aborted'", body)
		}
		if url, ok := probeString(captured, "url"); !ok || url != "w2x-probe-tls.invalid:443" {
			t.Fatalf("captureError 记录 url=%q，期望 CONNECT 的 host:port", url)
		}
		if headers, ok := probeSideField(captured, "res", "headers"); !ok {
			t.Fatalf("captureError 记录没有 res.headers")
		} else if empty, ok := headers.(map[string]any); !ok || len(empty) != 0 {
			t.Logf("captureError 记录 res.headers=%v", headers)
		}
	})

	t.Run("abortRes rule writes aborted status", func(t *testing.T) {
		echo := newProbeEcho(t)
		host, port := probeRootURL(t, echo.server.URL)
		client := probeControlClient(t, instance)
		probeWriteList(t, client, control.ManagedSessionListName,
			control.HTTPSInterceptBaseline+host+":"+port+" enable://abortRes\n", true)
		marker := probeMarker("abortres")
		status, payload, err := probeSend(t, proxy, http.MethodGet, echo.server.URL+"/abort?"+marker, nil, nil)
		t.Logf("abortRes 请求: status=%d bodyLen=%d err=%v", status, len(payload), err)
		records := probeWaitRecords(t, instance.controlURL, marker, probeRecordTimeout, nil)
		probeLog(t, "abortRes 记录", records[0])
		statusValue, _ := probeSideField(records[0], "res", "statusCode")
		text, ok := statusValue.(string)
		if !ok {
			t.Fatalf("abortRes 记录的 statusCode 不是字符串: %v", statusValue)
		}
		if !strings.HasPrefix(text, "aborted") {
			t.Fatalf("abortRes 记录的 statusCode=%q，源码写的是 'aborted (NNN)'", text)
		}
		if reqError, ok := records[0]["reqError"].(bool); !ok || !reqError {
			t.Fatalf("abortRes 记录没有 reqError: %v", records[0]["reqError"])
		}
	})
}

// TestProbeRuleFields 观察 Session list 与 Record list 各自命中一条时记录里的 rules 结构。
func TestProbeRuleFields(t *testing.T) {
	instance := startWhistleWithOptions(t, whistleOptions{allowMultipleChoice: true, rulesEnabled: true})
	proxy := &http.Client{Transport: probeTransport(t, instance), Timeout: 30 * time.Second}
	echo := newProbeEcho(t)
	host, port := probeRootURL(t, echo.server.URL)
	client := probeControlClient(t, instance)

	// 两份 list 都写同一个 host 的不同单值算子：Session 侧 resHeaders，Record 侧 reqHeaders。
	// ADR 0017 R21 要求 Record list 排在 Session list 之前，这里显式把 Record 移到最前。
	recordRule := host + ":" + port + " reqHeaders://x-w2x-record=1\n"
	sessionRule := control.HTTPSInterceptBaseline + host + ":" + port + " resHeaders://x-w2x-session=1\n"
	probeWriteList(t, client, control.ManagedSessionListName, sessionRule, true)
	probeWriteList(t, client, control.ManagedRecordActiveListName, recordRule, true)
	probeMoveRecordFirst(t, client)

	marker := probeMarker("rules")
	status, payload, err := probeSend(t, proxy, http.MethodGet, echo.server.URL+"/rules?"+marker, nil, nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("规则命中的请求失败: status=%d err=%v", status, err)
	}
	t.Logf("响应体=%s", string(payload))
	records := probeWaitRecords(t, instance.controlURL, marker, probeRecordTimeout, nil)
	record := records[0]
	probeLog(t, "rules 字段", record["rules"])
	probeLog(t, "rulesHeaders 字段", record["rulesHeaders"])

	rules, ok := record["rules"].(map[string]any)
	if !ok {
		t.Fatalf("rules 不是对象: %v", record["rules"])
	}
	files := map[string]bool{}
	var walk func(value any)
	walk = func(value any) {
		switch typed := value.(type) {
		case map[string]any:
			if file, ok := typed["file"].(string); ok {
				files[file] = true
			}
			if raw, ok := typed["raw"].(string); ok && raw != "" {
				t.Logf("规则原始行=%q", raw)
			}
			for _, nested := range typed {
				walk(nested)
			}
		case []any:
			for _, item := range typed {
				walk(item)
			}
		}
	}
	walk(rules)
	probeLog(t, "rules 里出现的 file 名字", sortedKeys(files))
	// lib/rules/util.js:76 把 named list 的 file 拼成 "File: " + list 名字，
	// 所以记录里的 file 不是裸 list 名，而是带这个前缀的字符串。
	sessionFile := "File: " + control.ManagedSessionListName
	recordFile := "File: " + control.ManagedRecordActiveListName
	if !files[sessionFile] {
		t.Fatalf("rules 里没有 Session list 的 file 名字 %q: %v", sessionFile, sortedKeys(files))
	}
	if !files[recordFile] {
		t.Fatalf("rules 里没有 Record list 的 file 名字 %q: %v", recordFile, sortedKeys(files))
	}
	// 规则确实生效：上游收到的请求带上 Record 的 header，客户端收到 Session 的 header。
	echoRecord := echo.last(t)
	if echoRecord == nil {
		t.Fatalf("fixture 没有收到请求")
	}
	probeLog(t, "上游收到的请求事实 header", echoRecord.Headers)
	if got := echoRecord.Headers.Get("x-w2x-record"); got != "1" {
		t.Fatalf("Record list 的 reqHeaders 没有到达上游: %q", got)
	}
	respHeaders, _ := probeSideField(record, "res", "headers")
	probeLog(t, "记录里的 res.headers", respHeaders)
	if headers, ok := respHeaders.(map[string]any); ok {
		if _, applied := headers["x-w2x-session"]; !applied {
			t.Fatalf("Session list 的 resHeaders 没有作用到响应: %v", headers)
		}
	} else {
		t.Fatalf("记录里的 res.headers 不是对象: %v", respHeaders)
	}
}

// probeMoveRecordFirst 把 Record list 移到最前，满足 ADR 0017 R21 的局部优先前提。
func probeMoveRecordFirst(t *testing.T, client *control.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, failure := client.MoveManagedListToTop(ctx, control.ManagedRecordActiveListName); failure != nil {
		t.Fatalf("MoveManagedListToTop: %v", failure)
	}
}

// sortedKeys 返回集合的排序切片。
func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// TestProbeBodyRetention 观察正文超过 Whistle 上限时的取值与“正文还会来/没了”的可区分信号。
func TestProbeBodyRetention(t *testing.T) {
	instance := startWhistle(t)
	proxy := &http.Client{Transport: probeTransport(t, instance), Timeout: 60 * time.Second}
	fixture := startBodyFixture(t)
	base := fixture.URL

	// 小正文作为对照：证明记录里 body 存在时的形状。
	small := probeFill(64*1024, 7)
	smallMarker := probeMarker("body-small")
	status, _, err := probeSend(t, proxy, http.MethodPost,
		formURL(base, "/body/small", smallMarker), small, map[string]string{"content-type": "application/octet-stream"})
	if err != nil || status != http.StatusOK {
		t.Fatalf("小正文请求失败: status=%d err=%v", status, err)
	}

	// 请求正文 3 MiB：无论 captureStream 打开与否都超过上限（1 MiB / 2 MiB）。
	bigRequest := probeFill(3*1024*1024, 11)
	bigRequestMarker := probeMarker("body-big-request")
	if status, _, err := probeSend(t, proxy, http.MethodPost,
		formURL(base, "/body/big-request", bigRequestMarker), bigRequest,
		map[string]string{"content-type": "application/octet-stream"}); err != nil || status != http.StatusOK {
		t.Fatalf("大请求正文失败: status=%d err=%v", status, err)
	}

	// 响应正文 3 MiB：content-length 已超过上限，Whistle 直接不看正文。
	bigResponseMarker := probeMarker("body-big-response")
	if status, _, err := probeSend(t, proxy, http.MethodGet,
		formURL(base, "/body/big-response", bigResponseMarker), nil, nil); err != nil || status != http.StatusOK {
		t.Fatalf("大响应正文失败: status=%d err=%v", status, err)
	}

	// chunked 大响应：没有 content-length，靠累计 size 触发丢弃。
	bigChunkedMarker := probeMarker("body-big-chunked")
	if status, _, err := probeSend(t, proxy, http.MethodGet,
		formURL(base, "/body/big-chunked", bigChunkedMarker), nil, nil); err != nil || status != http.StatusOK {
		t.Fatalf("chunked 大响应失败: status=%d err=%v", status, err)
	}

	t.Run("small body is kept", func(t *testing.T) {
		records := probeWaitRecords(t, instance.controlURL, smallMarker, probeRecordTimeout, nil)
		record := records[0]
		// 只打印字段名与长度：64KiB 正文的 base64 会把日志撑到上百 KB。
		probeLog(t, "小正文记录 req 字段", probeKeys(mustObject(t, record, "req")))
		if size, ok := probeSideNumber(record, "req", "size"); ok {
			t.Logf("小正文 req.size=%d", size)
		}
		decoded, ok := probeDecodeBase64(t, record, "req", "base64")
		if !ok || len(decoded) != len(small) {
			t.Fatalf("小请求正文没有完整保留: ok=%t len=%d", ok, len(decoded))
		}
	})

	t.Run("request over limit is dropped whole", func(t *testing.T) {
		records := probeWaitRecords(t, instance.controlURL, bigRequestMarker, probeRecordTimeout, nil)
		record := records[0]
		probeLog(t, "3MiB 请求记录 req 字段", probeKeys(mustObject(t, record, "req")))
		if body, ok := probeSideField(record, "req", "body"); ok {
			t.Logf("3MiB 请求记录的 req.body 原始值=%v（false 表示整段丢弃）", body)
		}
		// 源码（lib/inspectors/data.js:275-296）：累计 size 超过 maxReqSize 时 reqBody=false，
		// 结束时不保留任何前缀，因此不可能出现 preLen 或正文片段。
		if _, ok := probeSideField(record, "req", "preLen"); ok {
			t.Fatalf("超限请求正文出现了 preLen，与源码不符")
		}
		if size, ok := probeSideNumber(record, "req", "size"); !ok || size < int64(len(bigRequest)) {
			t.Fatalf("req.size=%d，期望至少 %d", size, len(bigRequest))
		}
		if base64Value, ok := probeSideField(record, "req", "base64"); ok && base64Value != nil {
			t.Fatalf("超限请求正文仍然保留了 base64: %v", base64Value)
		}
	})

	t.Run("response over limit is dropped whole", func(t *testing.T) {
		records := probeWaitRecords(t, instance.controlURL, bigResponseMarker, probeRecordTimeout, nil)
		record := records[0]
		probeLog(t, "3MiB 响应记录 res", record["res"])
		if _, ok := probeSideField(record, "res", "preLen"); ok {
			t.Fatalf("超限响应正文出现了 preLen，与源码不符")
		}
		if size, ok := probeSideNumber(record, "res", "size"); !ok || size < 3*1024*1024 {
			t.Fatalf("res.size=%d，期望至少 3 MiB", size)
		}
	})

	t.Run("chunked response over limit is dropped whole", func(t *testing.T) {
		records := probeWaitRecords(t, instance.controlURL, bigChunkedMarker, probeRecordTimeout, nil)
		probeLog(t, "chunked 3MiB 响应记录 res", records[0]["res"])
	})

	t.Run("gzip response body arrives after endTime", func(t *testing.T) {
		// 事实：gzip 响应的 endTime 由 res 'finish' 先写，正文要等异步解压回调；
		// 探针记录该窗口里同时存在的字段，判断能否区分“正文还会来”和“正文没了”。
		for round := 0; round < 6; round++ {
			marker := probeMarker(fmt.Sprintf("body-gzip-%d", round))
			if status, _, err := probeSend(t, proxy, http.MethodGet,
				formURL(base, "/body/gzip", marker), nil, nil); err != nil || status != http.StatusOK {
				t.Fatalf("gzip 响应失败: status=%d err=%v", status, err)
			}
			page := probeGetData(t, instance.controlURL,
				"count=100&startTime=0&url="+url.QueryEscape(marker))
			records := probeDataRecords(t, page)
			if len(records) != 1 {
				t.Fatalf("gzip 记录数=%d", len(records))
			}
			record := records[0]
			_, hasEnd := probeNumber(record, "endTime")
			body, hasBody := probeSideField(record, "res", "base64")
			if _, ok := body.(string); !ok {
				hasBody = false
			}
			if hasEnd && !hasBody {
				probeLog(t, "endTime 已出现、正文未就绪时的 res", record["res"])
				// 有界重读：正文应随即出现，证明这里只是延迟而不是丢弃。
				deadline := time.Now().Add(2 * time.Second)
				appeared := false
				for time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
					again := probeDiscover(t, instance.controlURL, marker)
					if len(again) == 0 {
						continue
					}
					if value, ok := probeSideField(again[0], "res", "base64"); ok {
						if _, isString := value.(string); isString {
							appeared = true
							break
						}
					}
				}
				t.Logf("第 %d 轮复现正文延迟；2s 内正文出现=%t", round, appeared)
				return
			}
		}
		t.Logf("6 轮 gzip 响应均未复现 endTime 早于正文可见的窗口")
	})
}

// formURL 拼一个带唯一标记的 fixture URL。
func formURL(base, path, marker string) string {
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	return base + path + separator + marker
}

// startBodyFixture 启动 body 探针需要的响应形态：普通小正文、大正文、chunked 大正文、gzip。
func startBodyFixture(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 必须先读完请求体：否则对大请求正文，fixture 提前回包会让 Whistle 断开上传，
		// 客户端看到 broken pipe，探针就测不到“超限正文被丢弃”的记录。
		_, _ = io.Copy(io.Discard, r.Body)
		switch {
		case strings.HasPrefix(r.URL.Path, "/body/big-response"):
			body := probeFill(3*1024*1024, 3)
			w.Header().Set("content-type", "application/octet-stream")
			w.Header().Set("content-length", fmt.Sprint(len(body)))
			_, _ = w.Write(body)
		case strings.HasPrefix(r.URL.Path, "/body/big-chunked"):
			w.Header().Set("content-type", "application/octet-stream")
			chunk := probeFill(256*1024, 5)
			for index := 0; index < 12; index++ {
				_, _ = w.Write(chunk)
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
			}
		case strings.HasPrefix(r.URL.Path, "/body/gzip"):
			w.Header().Set("content-type", "text/plain")
			w.Header().Set("content-encoding", "gzip")
			_, _ = w.Write(gzipEncode([]byte("gzip-body:" + r.URL.RawQuery)))
		default:
			w.Header().Set("content-type", "application/octet-stream")
			_, _ = w.Write([]byte("resp:" + r.Method + ":" + r.URL.RequestURI()))
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// TestProbeMiscFields 观察 req.ip、timing 字段、trailers 与 httpVersion。
func TestProbeMiscFields(t *testing.T) {
	instance := startWhistle(t)
	proxy := &http.Client{Transport: probeTransport(t, instance), Timeout: 30 * time.Second}
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/trailers") {
			w.Header().Set("content-type", "text/plain")
			w.Header().Set("trailer", "x-probe-trailer")
			_, _ = w.Write([]byte("trailer-body"))
			w.Header().Set("x-probe-trailer", "trailer-value")
			return
		}
		w.Header().Set("content-type", "text/plain")
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(fixture.Close)

	marker := probeMarker("misc")
	status, _, err := probeSend(t, proxy, http.MethodGet, fixture.URL+"/misc?"+marker, nil, nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("misc 请求失败: status=%d err=%v", status, err)
	}
	records := probeWaitRecords(t, instance.controlURL, marker, probeRecordTimeout, nil)
	record := records[0]
	probeLog(t, "普通记录（完整）", record)
	probeLog(t, "普通记录字段", probeRecordKeys(record))
	ip, hasIP := probeSideField(record, "req", "ip")
	t.Logf("req.ip=%v（是否出现=%t）", ip, hasIP)
	if hasIP {
		if text, ok := ip.(string); !ok || text == "" {
			t.Fatalf("req.ip 不是非空字符串: %v", ip)
		}
	}
	for _, key := range []string{"startTime", "requestTime", "responseTime", "endTime"} {
		if _, ok := probeNumber(record, key); !ok {
			t.Fatalf("普通记录缺少 timing 字段 %s（实测应存在）", key)
		}
	}
	for _, key := range []string{"dnsTime", "connectTime", "ttfb"} {
		value, ok := probeNumber(record, key)
		t.Logf("timing %s=%d(出现=%t)", key, value, ok)
	}
	if version, ok := probeSideField(record, "req", "httpVersion"); ok {
		if version != "1.1" {
			t.Logf("req.httpVersion=%v", version)
		}
	}

	trailerMarker := probeMarker("trailers")
	status, _, err = probeSend(t, proxy, http.MethodGet, fixture.URL+"/trailers?"+trailerMarker, nil, nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("trailers 请求失败: status=%d err=%v", status, err)
	}
	trailerRecords := probeWaitRecords(t, instance.controlURL, trailerMarker, probeRecordTimeout, nil)
	trailerRecord := trailerRecords[0]
	if trailers, ok := probeSideField(trailerRecord, "res", "trailers"); ok {
		probeLog(t, "res.trailers", trailers)
	} else {
		t.Logf("res.trailers 缺失")
	}
	probeLog(t, "res.rawTrailerNames", mustField(trailerRecord, "res", "rawTrailerNames"))
	probeLog(t, "res.rawHeaderNames", mustField(trailerRecord, "res", "rawHeaderNames"))
}

// mustField 返回 req/res 子对象里的字段值（缺失时为 nil），只用于日志。
func mustField(record map[string]any, side, key string) any {
	value, _ := probeSideField(record, side, key)
	return value
}

// TestProbeGzipRequestBodies 观察带 Content-Encoding 的请求体在 get-data 里存的是什么。
//
// ADR 0018 的 replay 默认「带 Content-Encoding 的请求不能 replay」直接依赖这组事实：
// 只有确认缓存里存的是解压后的字节、且没有可靠字段区分“解压成功/失败/未解压”，
// 才能说明重放发出去的内容会与原请求不同。
func TestProbeGzipRequestBodies(t *testing.T) {
	instance := startWhistle(t)
	proxy := &http.Client{Transport: probeTransport(t, instance), Timeout: 30 * time.Second}
	echo := newProbeEcho(t)

	plain := []byte("gzip-request-plain-body-0123456789")
	compressed := gzipBytes(t, plain)

	t.Run("gzip request body is stored decompressed", func(t *testing.T) {
		marker := probeMarker("gzip-request")
		status, _, err := probeSend(t, proxy, http.MethodPost,
			echo.server.URL+"/gzip-request?"+marker, compressed,
			map[string]string{"content-encoding": "gzip", "content-type": "text/plain"})
		if err != nil || status != http.StatusOK {
			t.Fatalf("gzip 请求失败: status=%d err=%v", status, err)
		}
		records := probeWaitRecords(t, instance.controlURL, marker, probeRecordTimeout, nil)
		record := records[0]
		probeLog(t, "gzip 请求记录 req", record["req"])
		body, ok := probeDecodeBase64(t, record, "req", "base64")
		if !ok {
			t.Fatalf("gzip 请求正文缺失")
		}
		if !bytes.Equal(body, plain) {
			t.Fatalf("请求正文不是解压后的字节: %q", string(body))
		}
		size, hasSize := probeSideNumber(record, "req", "size")
		unzipSize, hasUnzip := probeSideNumber(record, "req", "unzipSize")
		t.Logf("req.size=%d(出现=%t) req.unzipSize=%d(出现=%t) 原始=%d 解压后=%d",
			size, hasSize, unzipSize, hasUnzip, len(compressed), len(plain))
		if !hasUnzip || unzipSize != int64(len(plain)) {
			t.Fatalf("unzipSize 没有记录解压后长度: %d", unzipSize)
		}
		if hasSize && size != int64(len(compressed)) {
			t.Fatalf("req.size=%d，期望压缩后的线上字节数 %d", size, len(compressed))
		}
	})

	t.Run("declared gzip but plain body is stored as is", func(t *testing.T) {
		marker := probeMarker("fake-gzip-request")
		status, _, err := probeSend(t, proxy, http.MethodPost,
			echo.server.URL+"/fake-gzip?"+marker, plain,
			map[string]string{"content-encoding": "gzip", "content-type": "text/plain"})
		if err != nil || status != http.StatusOK {
			t.Fatalf("伪 gzip 请求失败: status=%d err=%v", status, err)
		}
		records := probeWaitRecords(t, instance.controlURL, marker, probeRecordTimeout, nil)
		record := records[0]
		probeLog(t, "伪 gzip 请求记录 req", record["req"])
		body, ok := probeDecodeBase64(t, record, "req", "base64")
		if !ok || !bytes.Equal(body, plain) {
			t.Fatalf("伪 gzip 正文被改写: %q", string(body))
		}
		if _, ok := probeSideNumber(record, "req", "unzipSize"); ok {
			t.Fatalf("未解压的正文不应有 unzipSize")
		}
		if _, ok := probeSideField(record, "req", "hasGzipError"); ok {
			t.Logf("请求侧出现了 hasGzipError 字段")
		} else {
			t.Logf("请求侧没有 hasGzipError 字段：无法用字段区分“声明 gzip 但原样保存”")
		}
	})

	t.Run("corrupt gzip body is replaced by error stack", func(t *testing.T) {
		corrupt := []byte{0x1f, 0x8b, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x03, 0xff, 0xff}
		marker := probeMarker("corrupt-gzip-request")
		status, _, err := probeSend(t, proxy, http.MethodPost,
			echo.server.URL+"/corrupt-gzip?"+marker, corrupt,
			map[string]string{"content-encoding": "gzip", "content-type": "text/plain"})
		t.Logf("损坏 gzip 请求: status=%d err=%v", status, err)
		records := probeWaitRecords(t, instance.controlURL, marker, probeRecordTimeout, nil)
		record := records[0]
		probeLog(t, "损坏 gzip 请求记录 req 字段", probeKeys(mustObject(t, record, "req")))
		// 源码：解压失败时 reqBody = util.getErrorStack(err)，是**字符串**而不是 Buffer，
		// 因此记录里没有 base64，正文直接放在 req.body（还带 Whistle 的 From/Node 头）。
		if _, hasBase64 := probeSideField(record, "req", "base64"); hasBase64 {
			t.Fatalf("解压失败的正文不应该有 base64 字段")
		}
		body, ok := probeSideField(record, "req", "body")
		text, isString := body.(string)
		if !ok || !isString {
			t.Fatalf("解压失败的 body 不是字符串: %v", body)
		}
		if !strings.Contains(text, "Error:") {
			t.Fatalf("解压失败的 body 里没有错误栈: %q", firstLine(text))
		}
		if _, ok := probeSideNumber(record, "req", "unzipSize"); ok {
			t.Fatalf("解压失败的正文不应有 unzipSize")
		}
	})

	t.Run("composer isGzip replay is also stored decompressed", func(t *testing.T) {
		marker := probeMarker("composer-gzip")
		before := echo.count()
		status, body, raw := probeComposerPost(t, instance.controlURL, map[string]any{
			"url":          echo.server.URL + "/composer-gzip?" + marker,
			"method":       http.MethodPost,
			"headers":      "content-type: text/plain\r\n",
			"base64":       base64.StdEncoding.EncodeToString(plain),
			"isGzip":       true,
			"needResponse": true,
		})
		if status != http.StatusOK {
			t.Fatalf("composer gzip 状态码=%d raw=%s", status, raw[:probeMin(len(raw), 256)])
		}
		probeLog(t, "composer gzip 回包", body)
		if !echo.waitCount(before+1, 10*time.Second) {
			t.Fatalf("composer gzip 重放没有到达 fixture（before=%d now=%d raw=%s）",
				before, echo.count(), raw[:probeMin(len(raw), 256)])
		}
		upstream := echo.last(t)
		t.Logf("上游收到 content-encoding=%q bodyLength=%d", upstream.ContentEnc, upstream.BodyLength)
		if upstream.ContentEnc != "gzip" {
			t.Fatalf("composer 没有真正 gzip 压缩请求体: %q", upstream.ContentEnc)
		}
		records := probeWaitRecords(t, instance.controlURL, marker, probeRecordTimeout, nil)
		record := records[0]
		probeLog(t, "composer gzip 重放记录 req", record["req"])
		stored, ok := probeDecodeBase64(t, record, "req", "base64")
		if !ok || !bytes.Equal(stored, plain) {
			t.Fatalf("重放记录的请求正文不是解压后的字节: %q", string(stored))
		}
	})
}
