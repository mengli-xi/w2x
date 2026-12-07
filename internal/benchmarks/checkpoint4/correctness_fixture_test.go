package checkpoint4

// 本文件覆盖 fixture handler 的离线行为：应答形状、账本收据、abort/chunked/HEAD 与噪声。
//
// 用假 ResponseWriter + httptest.NewRequest，不绑定端口：沙箱禁止 bind，但 handler 的语义仍能完整覆盖。

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newTestFixtureHandler 构造带一条账本的 handler。
func newTestFixtureHandler(t *testing.T, item CorrectnessCase) (http.Handler, *CorrectnessRecorder) {
	t.Helper()
	recorder := NewCorrectnessRecorder()
	plan, err := NewCorrectnessFixturePlan([]CorrectnessCase{item}, "http://127.0.0.1:9999", recorder)
	if err != nil {
		t.Fatalf("NewCorrectnessFixturePlan: %v", err)
	}
	return newCorrectnessFixtureHandler(plan), recorder
}

// TestFixtureWritesLedgerResponse 覆盖普通应答与收据。
func TestFixtureWritesLedgerResponse(t *testing.T) {
	item := findTestShape(t, string(shapeGetText))
	handler, recorder := newTestFixtureHandler(t, item)
	request := httptest.NewRequest(item.Method, item.Path+"?"+item.Query, nil)
	writer := newCorrectnessTestWriter()
	handler.ServeHTTP(writer, request)

	if writer.status != item.Response.Status {
		t.Fatalf("status = %d, want %d", writer.status, item.Response.Status)
	}
	if !bytes.Equal(writer.body.Bytes(), item.Response.WireBody) {
		t.Fatalf("body = %q, want ledger body", writer.body.Bytes())
	}
	// handler 直接写 header map 以保留大小写，Go 的 Values() 会规范化键名，因此按原键取值。
	values := writer.header["X-W2XC-Case"]
	if len(values) != 1 || values[0] != item.ID {
		t.Fatalf("X-W2XC-Case = %v, want %q", values, item.ID)
	}
	receipts := recorder.Receipts(item.ID)
	if len(receipts) != 1 {
		t.Fatalf("receipts = %d, want 1", len(receipts))
	}
	receipt := receipts[0]
	if receipt.Method != item.Method || receipt.Path != item.Path || receipt.Query != item.Query {
		t.Fatalf("receipt = %+v", receipt)
	}
	digest := sha256.Sum256(item.WireBody)
	if receipt.BodySHA256 != hex.EncodeToString(digest[:]) || receipt.BodyBytes != len(item.WireBody) {
		t.Fatalf("receipt body = %s/%d", receipt.BodySHA256, receipt.BodyBytes)
	}
}

// TestFixtureChunkedFlushes 覆盖 chunked 应答（无 Content-Length、多次 flush）。
func TestFixtureChunkedFlushes(t *testing.T) {
	item := findTestShape(t, string(shapePut64KiB))
	handler, _ := newTestFixtureHandler(t, item)
	request := httptest.NewRequest(item.Method, item.Path+"?"+item.Query, bytes.NewReader(item.WireBody))
	writer := newCorrectnessTestWriter()
	handler.ServeHTTP(writer, request)
	if writer.status != http.StatusOK {
		t.Fatalf("status = %d", writer.status)
	}
	if writer.flushes < 2 {
		t.Fatalf("chunked response flushed %d times, want >= 2", writer.flushes)
	}
	if got := writer.header.Get("Content-Length"); got != "" {
		t.Fatalf("chunked response must not set Content-Length, got %q", got)
	}
	if !bytes.Equal(writer.body.Bytes(), item.Response.WireBody) {
		t.Fatal("chunked body does not match the ledger")
	}
}

// TestFixtureHeadHasNoBody 覆盖 HEAD：写头不写正文。
func TestFixtureHeadHasNoBody(t *testing.T) {
	item := findTestShape(t, string(shapeHeadText))
	handler, _ := newTestFixtureHandler(t, item)
	request := httptest.NewRequest(http.MethodHead, item.Path+"?"+item.Query, nil)
	writer := newCorrectnessTestWriter()
	handler.ServeHTTP(writer, request)
	if writer.status != http.StatusOK {
		t.Fatalf("status = %d", writer.status)
	}
	if writer.body.Len() != 0 {
		t.Fatalf("HEAD wrote %d body bytes", writer.body.Len())
	}
	wantLength := ""
	for _, header := range item.Response.Headers {
		if header.Name == "Content-Length" {
			wantLength = header.Value
		}
	}
	if got := writer.header.Get("Content-Length"); got != wantLength || wantLength == "" {
		t.Fatalf("Content-Length = %q, want %q", got, wantLength)
	}
}

// TestFixtureAbortsMidResponse 覆盖上游中途断开：写头与前缀后关连接。
func TestFixtureAbortsMidResponse(t *testing.T) {
	item := findTestShape(t, string(shapeGetAborted))
	handler, recorder := newTestFixtureHandler(t, item)
	request := httptest.NewRequest(http.MethodGet, item.Path+"?"+item.Query, nil)
	writer := newCorrectnessTestWriter()
	handler.ServeHTTP(writer, request)
	if !writer.hijacked || writer.conn == nil {
		t.Fatal("abort response must hijack the connection")
	}
	if !writer.conn.closed {
		t.Fatal("abort response must close the connection")
	}
	written := writer.conn.String()
	for _, want := range []string{
		"HTTP/1.1 200 OK",
		"Content-Length: 8192",
		"Connection: close",
		string(item.Response.AbortPrefix),
	} {
		if !strings.Contains(written, want) {
			t.Fatalf("aborted response is missing %q: %q", want, written)
		}
	}
	if len(recorder.Receipts(item.ID)) != 1 {
		t.Fatal("aborted request must still be recorded in the fixture ledger")
	}
}

// TestFixtureUnknownPathIsNoise 覆盖背景噪声：不计入账本，返回固定 200。
func TestFixtureUnknownPathIsNoise(t *testing.T) {
	item := findTestShape(t, string(shapeGetText))
	handler, recorder := newTestFixtureHandler(t, item)
	noise, err := BuildCorrectnessNoiseCase("run01", 7, shapeGetText)
	if err != nil {
		t.Fatalf("BuildCorrectnessNoiseCase: %v", err)
	}
	request := httptest.NewRequest(noise.Method, noise.Path+"?"+noise.Query, nil)
	writer := newCorrectnessTestWriter()
	handler.ServeHTTP(writer, request)
	if writer.status != http.StatusOK {
		t.Fatalf("noise status = %d", writer.status)
	}
	if recorder.Unknown() != 1 {
		t.Fatalf("unknown receipts = %d, want 1", recorder.Unknown())
	}
	if ids := recorder.ReceiptIDs([]string{item.ID}); ids != 0 {
		t.Fatalf("ledger receipt count = %d, want 0", ids)
	}
}

// TestFixturePlanRejectsDuplicateID 覆盖账本 ID 唯一性。
func TestFixturePlanRejectsDuplicateID(t *testing.T) {
	item := findTestShape(t, string(shapeGetText))
	recorder := NewCorrectnessRecorder()
	if _, err := NewCorrectnessFixturePlan([]CorrectnessCase{item, item}, "", recorder); err == nil {
		t.Fatal("duplicate ledger id must be rejected")
	}
}

// TestFixtureRecordsWireBodyForGzipRequest 覆盖 gzip 请求：fixture 记录线上压缩字节。
func TestFixtureRecordsWireBodyForGzipRequest(t *testing.T) {
	item := findTestShape(t, string(shapePostGzipRequest))
	handler, recorder := newTestFixtureHandler(t, item)
	request := httptest.NewRequest(item.Method, item.Path+"?"+item.Query, bytes.NewReader(item.WireBody))
	for _, header := range item.RequestHeaders {
		request.Header[http.CanonicalHeaderKey(header.Name)] = append(
			request.Header[http.CanonicalHeaderKey(header.Name)], header.Value)
	}
	writer := newCorrectnessTestWriter()
	handler.ServeHTTP(writer, request)
	receipts := recorder.Receipts(item.ID)
	if len(receipts) != 1 {
		t.Fatalf("receipts = %d", len(receipts))
	}
	digest := sha256.Sum256(item.WireBody)
	if receipts[0].BodySHA256 != hex.EncodeToString(digest[:]) {
		t.Fatal("fixture must record the wire (compressed) bytes, not the decompressed ones")
	}
	if receipts[0].Header("Content-Encoding") == nil {
		t.Fatal("fixture receipt must preserve the Content-Encoding header")
	}
}
