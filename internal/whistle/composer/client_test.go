package composer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"w2x/internal/traffic/capture"
)

// 本文件覆盖适配器的三层行为：
//   - parseEnvelope 直接喂 JSON，覆盖契约 §2 的六种回包形状与严格解析（不需要绑定端口）；
//   - readBoundedBody 直接喂 reader，覆盖 wire/decoded 上限（不需要绑定端口）；
//   - 少量 httptest 用例证明 payload、no-wait 与超时链路；沙箱禁止 loopback 绑定时跳过。

// newLoopbackServer 在沙箱允许时启动一个 loopback httptest 服务。
//
// 不用 httptest.NewServer：它监听失败会 panic，而沙箱里 127.0.0.1 绑定被拒是预期环境限制。
func newLoopbackServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("sandbox forbids loopback binding: %v", err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	return server
}

// newClientFor 用测试服务构造客户端。
func newClientFor(t *testing.T, server *httptest.Server, options Options) *Client {
	t.Helper()
	options.ControlURL = "http://" + server.Listener.Addr().String()
	client, err := New(options)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return client
}

// envelopeJSON 把 map 序列化成 JSON 文本。
func envelopeJSON(t *testing.T, value map[string]any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	return encoded
}

// TestParseEnvelopeWaitResponse 覆盖契约 §2.1 的完整 wait 回包。
func TestParseEnvelopeWaitResponse(t *testing.T) {
	body := envelopeJSON(t, map[string]any{
		"ec": 0,
		"res": map[string]any{
			"statusCode":     201,
			"headers":        map[string]any{"content-type": "application/octet-stream"},
			"rawHeaderNames": map[string]any{"content-type": "Content-Type"},
			"trailers":       map[string]any{"x-trailer": "done"},
			"rawTrailerNames": map[string]any{
				"x-trailer": "X-Trailer",
			},
			"base64": base64.StdEncoding.EncodeToString([]byte("ok")),
		},
	})
	result, err := parseEnvelope(body, true, capture.DefaultLimits())
	if err != nil {
		t.Fatalf("parseEnvelope: %v", err)
	}
	if result.Mode != ModeWait || result.StatusCode != 201 {
		t.Fatalf("result = %+v", result)
	}
	response := result.Response
	if response.Headers.State != capture.HeaderAvailable || len(response.Headers.Entries) != 1 {
		t.Fatalf("headers = %+v", response.Headers)
	}
	entry := response.Headers.Entries[0]
	if entry.Name != "content-type" || entry.OriginalName != "Content-Type" || entry.Value != "application/octet-stream" {
		t.Fatalf("entry = %+v", entry)
	}
	if response.Trailers.State != capture.HeaderAvailable || len(response.Trailers.Entries) != 1 ||
		response.Trailers.Entries[0].OriginalName != "X-Trailer" {
		t.Fatalf("trailers = %+v", response.Trailers)
	}
	if response.Body.State != capture.BodyAvailable || response.Body.StoredBytes != 2 ||
		response.Body.TotalBytes == nil || *response.Body.TotalBytes != 2 ||
		string(response.Body.Payload.Bytes) != "ok" {
		t.Fatalf("body = %+v", response.Body)
	}
	if response.ContentType == nil || *response.ContentType != "application/octet-stream" {
		t.Fatalf("contentType = %v", response.ContentType)
	}
}

// TestParseEnvelopeNoWaitAck 覆盖契约 §2.2：no-wait 只有 ack，不解析也不返回 res。
func TestParseEnvelopeNoWaitAck(t *testing.T) {
	result, err := parseEnvelope([]byte(`{"ec":0,"res":{"statusCode":599}}`), false, capture.DefaultLimits())
	if err != nil {
		t.Fatalf("parseEnvelope: %v", err)
	}
	if result.Mode != ModeNoWait || result.StatusCode != 0 {
		t.Fatalf("result = %+v", result)
	}
}

// TestParseEnvelopeEarlyResponse 覆盖契约 §2.3：超过 2 MiB 的 base64 只能证明前缀。
func TestParseEnvelopeEarlyResponse(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), EarlyResponseBytes+17)
	body := envelopeJSON(t, map[string]any{
		"ec": 0,
		"res": map[string]any{
			"statusCode": 200,
			"headers":    map[string]any{},
			"base64":     base64.StdEncoding.EncodeToString(payload),
		},
	})
	result, err := parseEnvelope(body, true, capture.DefaultLimits())
	if err != nil {
		t.Fatalf("parseEnvelope: %v", err)
	}
	projected := result.Response.Body
	if projected.State != capture.BodyTruncated {
		t.Fatalf("state = %s", projected.State)
	}
	if projected.TotalBytes != nil {
		t.Fatalf("early response claimed a total: %v", *projected.TotalBytes)
	}
	if projected.StoredBytes != len(payload) || len(projected.Payload.Bytes) != len(payload) {
		t.Fatalf("stored = %d/%d", projected.StoredBytes, len(projected.Payload.Bytes))
	}
	if result.StatusCode != 200 {
		t.Fatalf("status = %d", result.StatusCode)
	}
}

// TestParseEnvelopeExactEarlyThreshold 证明正好 2 MiB 且已结束的正文是完整事实。
func TestParseEnvelopeExactEarlyThreshold(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), EarlyResponseBytes)
	body := envelopeJSON(t, map[string]any{
		"ec":  0,
		"res": map[string]any{"statusCode": 200, "headers": map[string]any{}, "base64": base64.StdEncoding.EncodeToString(payload)},
	})
	result, err := parseEnvelope(body, true, capture.DefaultLimits())
	if err != nil {
		t.Fatalf("parseEnvelope: %v", err)
	}
	if result.Response.Body.State != capture.BodyAvailable || result.Response.Body.TotalBytes == nil ||
		*result.Response.Body.TotalBytes != len(payload) {
		t.Fatalf("body = %+v", result.Response.Body)
	}
}

// TestParseEnvelopeProxy502Page 覆盖契约 §2.5 的 Whistle 渲染 502 页面：它是正常回包，不是错误分支。
func TestParseEnvelopeProxy502Page(t *testing.T) {
	page := "<pre>From: Whistle@2.10.9 ... Error: connect ECONNREFUSED ...</pre>"
	body := envelopeJSON(t, map[string]any{
		"ec": 0,
		"res": map[string]any{
			"statusCode": 502,
			"headers":    map[string]any{"content-type": "text/html; charset=utf8", "x-server": "Whistle"},
			"rawHeaderNames": map[string]any{
				"content-type": "Content-Type",
				"x-server":     "X-Server",
			},
			"base64": base64.StdEncoding.EncodeToString([]byte(page)),
		},
	})
	result, err := parseEnvelope(body, true, capture.DefaultLimits())
	if err != nil {
		t.Fatalf("parseEnvelope: %v", err)
	}
	if result.StatusCode != 502 {
		t.Fatalf("status = %d", result.StatusCode)
	}
	if result.Response.Headers.State != capture.HeaderAvailable {
		t.Fatalf("headers = %+v", result.Response.Headers)
	}
	if result.Response.Body.State != capture.BodyAvailable ||
		string(result.Response.Body.Payload.Bytes) != page {
		t.Fatalf("body = %+v", result.Response.Body)
	}
}

// TestParseEnvelopeInternalErrorStack 覆盖契约 §2.5 的 `headers:""` + 错误栈形状。
func TestParseEnvelopeInternalErrorStack(t *testing.T) {
	body := envelopeJSON(t, map[string]any{
		"ec": 0,
		"res": map[string]any{
			"statusCode": 502,
			"headers":    "",
			"body":       "Error: incorrect header check\n    at ...",
		},
	})
	result, err := parseEnvelope(body, true, capture.DefaultLimits())
	if err != nil {
		t.Fatalf("parseEnvelope: %v", err)
	}
	if result.StatusCode != 502 {
		t.Fatalf("status = %d", result.StatusCode)
	}
	if result.Response.Headers.State != capture.HeaderUnavailable || len(result.Response.Headers.Entries) != 0 {
		t.Fatalf("headers = %+v", result.Response.Headers)
	}
	if result.Response.Trailers.State != capture.HeaderUnavailable {
		t.Fatalf("trailers = %+v", result.Response.Trailers)
	}
	if result.Response.Body.State != capture.BodyAvailable ||
		!strings.HasPrefix(string(result.Response.Body.Payload.Bytes), "Error: incorrect header check") {
		t.Fatalf("body = %+v", result.Response.Body)
	}
}

// TestParseEnvelopeConnectResponse 覆盖契约 §2.6：CONNECT 只有 statusCode 与 headers。
func TestParseEnvelopeConnectResponse(t *testing.T) {
	body := envelopeJSON(t, map[string]any{
		"ec": 0,
		"res": map[string]any{
			"statusCode": 200,
			"headers":    map[string]any{"proxy-agent": "Whistle", "x-whistle-frames-mode": "1"},
		},
	})
	result, err := parseEnvelope(body, true, capture.DefaultLimits())
	if err != nil {
		t.Fatalf("parseEnvelope: %v", err)
	}
	if result.Response.Body.State != capture.BodyAbsent {
		t.Fatalf("body = %+v", result.Response.Body)
	}
	if result.Response.Trailers.State != capture.HeaderUnavailable {
		t.Fatalf("trailers = %+v", result.Response.Trailers)
	}
}

// TestParseEnvelopeTruncatesAboveCaptureLimit 证明超过 3 MiB 的正文只保留前缀且 totalBytes 可证明。
func TestParseEnvelopeTruncatesAboveCaptureLimit(t *testing.T) {
	limits := capture.DefaultLimits()
	payload := bytes.Repeat([]byte("a"), limits.BodyBytesPerSide+1024)
	body := envelopeJSON(t, map[string]any{
		"ec":  0,
		"res": map[string]any{"statusCode": 200, "headers": map[string]any{}, "base64": base64.StdEncoding.EncodeToString(payload)},
	})
	result, err := parseEnvelope(body, true, limits)
	if err != nil {
		t.Fatalf("parseEnvelope: %v", err)
	}
	projected := result.Response.Body
	// 提前回包阈值先于 3 MiB 上限触发，因此 totalBytes 为 null；前缀仍被裁到 3 MiB。
	if projected.State != capture.BodyTruncated || projected.StoredBytes != limits.BodyBytesPerSide {
		t.Fatalf("body = %+v", projected)
	}
	if projected.TotalBytes != nil {
		t.Fatalf("early response claimed a total: %v", *projected.TotalBytes)
	}
}

// TestParseEnvelopeStrictShapes 覆盖六种形状之外的非法回包。
func TestParseEnvelopeStrictShapes(t *testing.T) {
	cases := map[string]string{
		"missing ec":        `{"res":{"statusCode":200}}`,
		"null ec":           `{"ec":null,"res":{"statusCode":200}}`,
		"ec not zero":       `{"ec":1,"res":{"statusCode":200}}`,
		"not json":          `not-json`,
		"array envelope":    `[]`,
		"missing res":       `{"ec":0}`,
		"null res":          `{"ec":0,"res":null}`,
		"missing status":    `{"ec":0,"res":{"headers":{}}}`,
		"string status":     `{"ec":0,"res":{"statusCode":"200","headers":{}}}`,
		"status out range":  `{"ec":0,"res":{"statusCode":99,"headers":{}}}`,
		"headers number":    `{"ec":0,"res":{"statusCode":200,"headers":1}}`,
		"header name space": `{"ec":0,"res":{"statusCode":200,"headers":{"bad name":"v"}}}`,
		"header value type": `{"ec":0,"res":{"statusCode":200,"headers":{"x":1}}}`,
		"base64 type":       `{"ec":0,"res":{"statusCode":200,"headers":{},"base64":1}}`,
		"base64 invalid":    `{"ec":0,"res":{"statusCode":200,"headers":{},"base64":"not-base64"}}`,
		"base64 padding":    `{"ec":0,"res":{"statusCode":200,"headers":{},"base64":"AB=="}}`,
		"body type":         `{"ec":0,"res":{"statusCode":200,"headers":{},"body":1}}`,
		"raw names type":    `{"ec":0,"res":{"statusCode":200,"headers":{},"rawHeaderNames":1}}`,
	}
	for label, input := range cases {
		t.Run(label, func(t *testing.T) {
			if _, err := parseEnvelope([]byte(input), true, capture.DefaultLimits()); err == nil {
				t.Fatalf("malformed response %s was accepted", input)
			}
		})
	}
}

// TestHeaderBlockLimits 覆盖条目数与字段字节上限的截断语义。
func TestHeaderBlockLimits(t *testing.T) {
	limits := capture.DefaultLimits()
	limits.Headers = capture.HeaderLimits{EntriesPerSide: 2, NameBytes: 64, ValueBytes: 4, BlockBytesPerSide: 1024}
	body := envelopeJSON(t, map[string]any{
		"ec": 0,
		"res": map[string]any{
			"statusCode": 200,
			"headers":    map[string]any{"a": "1", "b": "2", "c": "3", "d": "toolong"},
		},
	})
	result, err := parseEnvelope(body, true, limits)
	if err != nil {
		t.Fatalf("parseEnvelope: %v", err)
	}
	block := result.Response.Headers
	if !block.Truncated || len(block.Entries) != 2 {
		t.Fatalf("block = %+v", block)
	}
	if block.Entries[0].Name != "a" || block.Entries[1].Name != "b" {
		t.Fatalf("entries lost observation order: %+v", block.Entries)
	}
}

// TestReadBoundedBodyLimits 覆盖 wire/decoded 上限（不依赖网络）。
func TestReadBoundedBodyLimits(t *testing.T) {
	cases := []struct {
		name          string
		body          string
		contentLength int64
		encoded       bool
		maxWire       int64
		maxDecoded    int64
		wantLimit     bool
	}{
		{name: "content length over wire", body: "{}", contentLength: 11, maxWire: 10, maxDecoded: 100, wantLimit: true},
		{name: "decoded over cap", body: strings.Repeat("a", 11), contentLength: -1, maxWire: 100, maxDecoded: 10, wantLimit: true},
		{name: "plain read over wire", body: strings.Repeat("a", 11), contentLength: -1, maxWire: 10, maxDecoded: 100, wantLimit: true},
		{name: "encoded wire not counted while reading", body: strings.Repeat("a", 11), contentLength: -1, encoded: true, maxWire: 10, maxDecoded: 100},
		{name: "within caps", body: "{}", contentLength: 2, maxWire: 10, maxDecoded: 10},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			body, err := readBoundedBody(context.Background(), strings.NewReader(testCase.body),
				testCase.contentLength, testCase.encoded, testCase.maxWire, testCase.maxDecoded)
			if testCase.wantLimit {
				if err == nil || err.Reason() != ReasonAdapterLimitExceeded {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if string(body) != testCase.body {
				t.Fatalf("body = %q", body)
			}
		})
	}
}

// TestReplaySendsComposerPayload 证明 payload 字段、noStore 与 headers 字符串满足契约 §1/§3。
func TestReplaySendsComposerPayload(t *testing.T) {
	var sent map[string]any
	server := newLoopbackServer(t, func(response http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.URL.Path != "/cgi-bin/composer" {
			t.Errorf("request = %s %s", request.Method, request.URL.Path)
		}
		if contentType := request.Header.Get("content-type"); contentType != "application/json" {
			t.Errorf("content-type = %q", contentType)
		}
		decoder := json.NewDecoder(request.Body)
		decoder.UseNumber()
		if err := decoder.Decode(&sent); err != nil {
			t.Errorf("decode payload: %v", err)
		}
		response.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(response, `{"ec":0,"res":{"statusCode":201,`+
			`"headers":{"content-type":"text/plain"},"base64":"b2s="}}`)
	})
	client := newClientFor(t, server, Options{})
	result, err := client.Replay(context.Background(), Request{
		Method:  "POST",
		URL:     "https://api.example.test/orders",
		Headers: "Accept: application/json",
		Body:    Body{State: BodyBytes, Bytes: []byte{0, 255}},
		Wait:    true,
	})
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if result.StatusCode != 201 || string(result.Response.Body.Payload.Bytes) != "ok" {
		t.Fatalf("result = %+v", result)
	}
	want := map[string]any{
		"url":              "https://api.example.test/orders",
		"method":           "POST",
		"headers":          "Accept: application/json",
		"body":             "",
		"base64":           "AP8=",
		"needResponse":     true,
		"noStore":          true,
		"enableProxyRules": true,
		"useH2":            false,
	}
	encoded, _ := json.Marshal(sent)
	expected, _ := json.Marshal(want)
	if string(encoded) != string(expected) {
		t.Fatalf("payload = %s, want %s", encoded, expected)
	}
}

// TestReplayNoWaitOmitsNeedResponse 证明 no-wait 不发 needResponse，且只返回 ack。
func TestReplayNoWaitOmitsNeedResponse(t *testing.T) {
	var sent map[string]any
	server := newLoopbackServer(t, func(response http.ResponseWriter, request *http.Request) {
		decoder := json.NewDecoder(request.Body)
		_ = decoder.Decode(&sent)
		_, _ = io.WriteString(response, `{"ec":0}`)
	})
	client := newClientFor(t, server, Options{})
	result, err := client.Replay(context.Background(), Request{
		Method: "POST", URL: "https://api.example.test/orders", Headers: "",
		Body: Body{State: BodyAbsent}, Wait: false,
	})
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if result.Mode != ModeNoWait {
		t.Fatalf("result = %+v", result)
	}
	if _, present := sent["needResponse"]; present {
		t.Fatalf("no-wait payload has needResponse: %v", sent)
	}
	if _, present := sent["body"]; present {
		t.Fatalf("absent body should be omitted: %v", sent)
	}
	if headers, ok := sent["headers"].(string); !ok || headers != "" {
		t.Fatalf("headers = %v, want string for noStore history check", sent["headers"])
	}
	if sent["noStore"] != true || sent["enableProxyRules"] != true {
		t.Fatalf("payload = %v", sent)
	}
}

// TestReplayEmptyBodyIsExplicitZeroLength 证明零长度正文发送空 body/base64。
func TestReplayEmptyBodyIsExplicitZeroLength(t *testing.T) {
	var sent map[string]any
	server := newLoopbackServer(t, func(response http.ResponseWriter, request *http.Request) {
		decoder := json.NewDecoder(request.Body)
		_ = decoder.Decode(&sent)
		_, _ = io.WriteString(response, `{"ec":0}`)
	})
	client := newClientFor(t, server, Options{})
	if _, err := client.Replay(context.Background(), Request{
		Method: "POST", URL: "https://api.example.test/orders",
		Body: Body{State: BodyBytes, Bytes: []byte{}}, Wait: false,
	}); err != nil {
		t.Fatalf("Replay: %v", err)
	}
	body, ok := sent["body"].(string)
	if !ok || body != "" {
		t.Fatalf("body = %v", sent["body"])
	}
	encoded, ok := sent["base64"].(string)
	if !ok || encoded != "" {
		t.Fatalf("base64 = %v", sent["base64"])
	}
}

// TestReplayTimeoutCoversResponseBody 证明总时限覆盖读完响应体，而不是只覆盖 headers。
func TestReplayTimeoutCoversResponseBody(t *testing.T) {
	release := make(chan struct{})
	server := newLoopbackServer(t, func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(response, `{"ec":0,"res":`)
		if flusher, ok := response.(http.Flusher); ok {
			flusher.Flush()
		}
		<-release
	})
	t.Cleanup(func() { close(release) })
	client := newClientFor(t, server, Options{RequestTimeout: 100 * time.Millisecond})
	_, err := client.Replay(context.Background(), Request{
		Method: "GET", URL: "https://api.example.test/orders", Body: Body{State: BodyAbsent}, Wait: true,
	})
	failure, ok := err.(*Error)
	if !ok || failure.Reason() != ReasonRequestTimeout {
		t.Fatalf("err = %v", err)
	}
}

// TestReplayHTTPError 证明非 2xx 是 http-error 并保留状态码（只用于进程内诊断）。
func TestReplayHTTPError(t *testing.T) {
	server := newLoopbackServer(t, func(response http.ResponseWriter, request *http.Request) {
		response.WriteHeader(http.StatusServiceUnavailable)
	})
	client := newClientFor(t, server, Options{})
	_, err := client.Replay(context.Background(), Request{
		Method: "GET", URL: "https://api.example.test/orders", Body: Body{State: BodyAbsent}, Wait: true,
	})
	failure, ok := err.(*Error)
	if !ok || failure.Reason() != ReasonHTTPError || failure.HTTPStatus() != http.StatusServiceUnavailable {
		t.Fatalf("err = %v", err)
	}
}

// TestNewRejectsInvalidOptions 覆盖配置校验且不发出请求。
func TestNewRejectsInvalidOptions(t *testing.T) {
	cases := []Options{
		{ControlURL: "http://example.test:8899"},
		{ControlURL: "http://127.0.0.1:0"},
		{ControlURL: "https://127.0.0.1:8899"},
		{ControlURL: "http://127.0.0.1:8899", RequestTimeout: -time.Second},
		{ControlURL: "http://127.0.0.1:8899", MaxWireBytes: -1},
	}
	for _, options := range cases {
		if _, err := New(options); err == nil {
			t.Fatalf("options %+v were accepted", options)
		} else if failure, ok := err.(*Error); !ok || failure.Reason() != ReasonConfigurationInvalid {
			t.Fatalf("err = %v", err)
		}
	}
}

// TestReplayRejectsInvalidRequestBeforeDispatch 证明本地参数错误不会发出 POST。
func TestReplayRejectsInvalidRequestBeforeDispatch(t *testing.T) {
	called := false
	client, err := New(Options{
		ControlURL: "http://127.0.0.1:1",
		HTTPClient: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			called = true
			return nil, fmt.Errorf("unexpected dispatch")
		})},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, request := range []Request{
		{Method: "", URL: "https://example.test", Body: Body{State: BodyAbsent}},
		{Method: "GET", URL: "", Body: Body{State: BodyAbsent}},
		{Method: "GET", URL: "https://example.test", Body: Body{State: "unknown"}},
	} {
		if _, err := client.Replay(context.Background(), request); err == nil {
			t.Fatalf("request %+v was accepted", request)
		} else if failure, ok := err.(*Error); !ok || failure.Reason() != ReasonRequestInvalid {
			t.Fatalf("err = %v", err)
		}
	}
	if called {
		t.Fatal("invalid request reached the transport")
	}
}

// roundTripFunc 是 http.RoundTripper 的函数适配器。
type roundTripFunc func(*http.Request) (*http.Response, error)

// RoundTrip 执行一次假的 HTTP 往返。
func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }
