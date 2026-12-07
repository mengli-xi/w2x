//go:build integration && unix

package getdata_test

// 本文件是检查点 3 WP1 的端到端集成用例：真实 Whistle 产生一条正常请求与一条中断请求，
// 一页读出两条，再用 whistlesource → capture.Normalize 验证中断那条的状态。
//
// 它验证的是适配器与领域层之间的连接：适配器必须把中断记录原样读出（statusCode 数字 200、
// reqError、body="aborted"），映射后由规范化层判成 aborted 而不是 complete。

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/whistlesource"
	"w2x/internal/whistle/getdata"
)

// settled 表示这一页已经包含两条记录且各有本例需要的事实。
func settled(page *getdata.Response, marker string) bool {
	if len(page.NewIDs) != 2 {
		return false
	}
	var aborted, completed bool
	for _, id := range page.NewIDs {
		record, ok := page.Records[id]
		if !ok {
			return false
		}
		recordedURL, ok := record.URL.Text()
		if !ok || !strings.Contains(recordedURL, marker) {
			return false
		}
		if strings.Contains(recordedURL, "/checkpoint3/abort") {
			aborted = record.ReqError && record.Res != nil && record.Res.Body.Size.Present()
			continue
		}
		completed = record.Res != nil && record.Res.Body.Base64.Present()
	}
	return aborted && completed
}

// TestTrafficRecordsMapToCaptureState 用真实 Whistle 验证“适配器 → 映射 → 规范化”的整链。
//
// 中断用例与 WP0 探针一致：上游先写完整响应头（声明 Content-Length 8192）与一小段正文，
// 随后直接关闭连接。Whistle 在响应头已到达时不覆盖真实状态码，中断事实只体现在 reqError
// 与 req.body="aborted" 上，这正是单条记录必须宽松解析的原因。
func TestTrafficRecordsMapToCaptureState(t *testing.T) {
	instance := startWhistleWithOptions(t, whistleOptions{rulesEnabled: true})
	client := contractClient(t, instance)
	proxy := proxyClient(t, instance)

	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/checkpoint3/abort") {
			w.Header().Set("content-type", "text/plain")
			_, _ = w.Write([]byte("plain-body:" + r.URL.RawQuery))
			return
		}
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("fixture 无法接管连接")
			return
		}
		conn, buffered, err := hijacker.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		_, _ = buffered.WriteString(
			"HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 8192\r\n\r\nupstream-partial",
		)
		_ = buffered.Flush()
		_ = conn.Close()
	}))
	t.Cleanup(fixture.Close)

	marker := fmt.Sprintf("w2x-wp1-%d", time.Now().UnixNano())
	// 正常请求：客户端应拿到完整响应。
	if payload := fetchViaProxy(t, proxy, http.MethodGet,
		fixture.URL+"/checkpoint3/plain?"+marker, nil, nil); len(payload) == 0 {
		t.Fatalf("正常请求没有返回正文")
	}
	// 中断请求：客户端会看到 unexpected EOF，这是场景本身的一部分。
	abortRequest, err := http.NewRequest(http.MethodGet, fixture.URL+"/checkpoint3/abort?"+marker, nil)
	if err != nil {
		t.Fatalf("build abort request: %v", err)
	}
	if response, requestErr := proxy.Do(abortRequest); requestErr == nil {
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		t.Logf("中断请求没有在客户端暴露错误（Whistle 可能改写了响应），以记录事实为准")
	}

	// 一页读出两条：Whistle 的记录是分阶段写入的，这里做有界轮询，要求两条都达到本例
	// 需要的事实（正常记录有响应正文，中断记录有 reqError）。
	var page *getdata.Response
	deadline := time.Now().Add(15 * time.Second)
	for {
		page = discover(t, client, "0", getdata.MaxDiscoverCount, &getdata.Filter{URL: marker})
		if settled(page, marker) || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(page.NewIDs) != 2 {
		t.Fatalf("一页读出 %d 条记录，期望 2 条: %v", len(page.NewIDs), page.NewIDs)
	}
	if !settled(page, marker) {
		t.Fatalf("15s 内两条记录没有达到终态: %+v", page.Records)
	}
	if page.PageSize != getdata.MaxDiscoverCount {
		t.Fatalf("page size = %d, want %d", page.PageSize, getdata.MaxDiscoverCount)
	}

	var aborted, completed bool
	for _, id := range page.NewIDs {
		record, ok := page.Records[id]
		if !ok {
			t.Fatalf("响应里的记录 %s 没有解析结果", id)
		}
		recordedURL, ok := record.URL.Text()
		if !ok {
			t.Fatalf("记录 %s 没有 url", id)
		}
		result, normalizeErr := capture.Normalize(whistlesource.FromRecord(record), capture.DefaultLimits())
		if normalizeErr != nil {
			t.Fatalf("记录 %s 无法规范化: %v", id, normalizeErr)
		}
		if strings.Contains(recordedURL, "/checkpoint3/abort") {
			aborted = true
			if result.State != capture.StateAborted {
				t.Fatalf("中断记录 state = %v, want aborted（completeness=%+v）", result.State, result.Completeness)
			}
			// 响应头已到达，Whistle 保留真实状态码：中断不能靠状态码判断。
			if result.Status == nil || *result.Status != http.StatusOK {
				t.Fatalf("中断记录 status = %v, want 200", result.Status)
			}
			if result.Response == nil || result.Response.Body.State != capture.BodyUnavailable {
				t.Fatalf("中断记录响应正文 = %+v, want unavailable", result.Response)
			}
			continue
		}
		completed = true
		if result.State != capture.StateComplete {
			t.Fatalf("正常记录 state = %v, want complete（completeness=%+v, issues=%+v）",
				result.State, result.Completeness, result.MetadataIssues)
		}
	}
	if !aborted || !completed {
		t.Fatalf("没有同时读出中断与正常记录: aborted=%t completed=%t", aborted, completed)
	}
}
