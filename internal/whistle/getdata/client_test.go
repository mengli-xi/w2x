package getdata

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDoQueryShapes(t *testing.T) {
	t.Run("discover", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assertQuery(t, r.URL.Query(), "startTime", "cursor-1")
			assertQuery(t, r.URL.Query(), "startSvrLogTime", "-3")
			assertQuery(t, r.URL.Query(), "count", "7")
			assertQuery(t, r.URL.Query(), "url", "/api")
			_, _ = w.Write([]byte(`{"ec":0,"data":{"newIds":[],"ids":[],"data":{}}}`))
		}))
		defer server.Close()
		client := mustClient(t, server.URL, Options{})
		request := mustDiscover(t, "cursor-1", 7, &Filter{URL: "/api"})
		if _, err := client.Do(context.Background(), request); err != nil {
			t.Fatalf("do: %v", err)
		}
	})

	t.Run("refresh", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assertQuery(t, r.URL.Query(), "startTime", "-1")
			assertQuery(t, r.URL.Query(), "ids", "a-1,b-2")
			assertQuery(t, r.URL.Query(), "status", "0-0,-4")
			_, _ = w.Write([]byte(`{"ec":0,"data":{"newIds":[],"ids":["a-1","b-2"],"data":{}}}`))
		}))
		defer server.Close()
		client := mustClient(t, server.URL, Options{})
		request := mustRefresh(t, []string{"a-1", "b-2"}, []string{"0-0", "-4"})
		response, err := client.Do(context.Background(), request)
		if err != nil {
			t.Fatalf("do: %v", err)
		}
		if len(response.MissingRefreshIDs) != 2 {
			t.Fatalf("missing = %v", response.MissingRefreshIDs)
		}
	})

	t.Run("end probe", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assertQuery(t, r.URL.Query(), "startTime", "0")
			assertQuery(t, r.URL.Query(), "count", "0")
			_, _ = w.Write([]byte(`{"ec":0,"data":{"newIds":[],"ids":[],"data":{}}}`))
		}))
		defer server.Close()
		client := mustClient(t, server.URL, Options{})
		if _, err := client.Do(context.Background(), NewEndProbeRequest()); err != nil {
			t.Fatalf("do: %v", err)
		}
	})

	t.Run("composer time", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assertQuery(t, r.URL.Query(), "startTime", "-1")
			assertQuery(t, r.URL.Query(), "composerReqId", "100-001")
			_, _ = w.Write([]byte(`{"ec":0,"data":{"newIds":[],"ids":[],"data":{}}}`))
		}))
		defer server.Close()
		client := mustClient(t, server.URL, Options{})
		if _, err := client.Do(context.Background(), mustComposer(t, "100-001")); err != nil {
			t.Fatalf("do: %v", err)
		}
	})
}

func TestDoHTTPError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("upstream broke"))
	}))
	defer server.Close()
	client := mustClient(t, server.URL, Options{})
	_, err := client.Do(context.Background(), mustDiscover(t, "0", 1, nil))
	var getDataErr *Error
	if !errors.As(err, &getDataErr) {
		t.Fatalf("expected *Error, got %T", err)
	}
	if getDataErr.Reason() != ReasonHTTPError || getDataErr.HTTPStatus() != http.StatusBadGateway {
		t.Fatalf("error = %+v", getDataErr)
	}
	if strings.Contains(getDataErr.Error(), "upstream broke") {
		t.Fatalf("error leaked response body: %v", getDataErr)
	}
}

func TestDoInvalidResponseBodies(t *testing.T) {
	cases := map[string]string{
		"empty":            "",
		"not json":         "not json",
		"trailing garbage": `{"ec":0,"data":{"newIds":[],"ids":[],"data":{}}}x`,
		"two documents":    `{"ec":0,"data":{"newIds":[],"ids":[],"data":{}}}{}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			defer server.Close()
			client := mustClient(t, server.URL, Options{})
			_, err := client.Do(context.Background(), mustDiscover(t, "0", 1, nil))
			assertError(t, err, ReasonResponseInvalid, "$")
		})
	}
}

func TestDoResponseTooLarge(t *testing.T) {
	t.Run("content length", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "4096")
			_, _ = w.Write([]byte("{}"))
		}))
		defer server.Close()
		client := mustClient(t, server.URL, Options{MaxResponseBytes: 128})
		_, err := client.Do(context.Background(), mustDiscover(t, "0", 1, nil))
		assertError(t, err, ReasonResponseTooLarge, "$")
	})

	t.Run("streamed body", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			// 先 flush 提交 headers，让 Go 使用 chunked 而不给 Content-Length。
			w.(http.Flusher).Flush()
			_, _ = w.Write([]byte(strings.Repeat("x", 4096)))
		}))
		defer server.Close()
		client := mustClient(t, server.URL, Options{MaxResponseBytes: 128})
		_, err := client.Do(context.Background(), mustDiscover(t, "0", 1, nil))
		assertError(t, err, ReasonResponseTooLarge, "$")
	})
}

func TestDoFirstByteTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
			_, _ = w.Write([]byte(`{"ec":0,"data":{"newIds":[],"ids":[],"data":{}}}`))
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	client := mustClient(t, server.URL, Options{Timeouts: &TimeoutProfile{FirstByte: 50 * time.Millisecond}})
	start := time.Now()
	_, err := client.Do(context.Background(), mustDiscover(t, "0", 1, nil))
	assertError(t, err, ReasonRequestTimeout, "$")
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("timeout took too long: %v", elapsed)
	}
}

func TestDoChunkIdleTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ec":0,"data":`))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	client := mustClient(t, server.URL, Options{Timeouts: &TimeoutProfile{
		FirstByte: 2 * time.Second,
		ChunkIdle: 50 * time.Millisecond,
	}})
	start := time.Now()
	_, err := client.Do(context.Background(), mustDiscover(t, "0", 1, nil))
	assertError(t, err, ReasonRequestTimeout, "$")
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("chunk idle timeout took too long: %v", elapsed)
	}
}

func TestDoTotalDeadline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				if _, err := w.Write([]byte(" ")); err != nil {
					return
				}
				w.(http.Flusher).Flush()
			}
		}
	}))
	defer server.Close()
	// 首字节与 chunk 空闲都远大于总时限：只有总 deadline 能结束这次涓流响应。
	client := mustClient(t, server.URL, Options{Timeouts: &TimeoutProfile{
		FirstByte: 5 * time.Second,
		ChunkIdle: 5 * time.Second,
		Deadline:  150 * time.Millisecond,
	}})
	start := time.Now()
	_, err := client.Do(context.Background(), mustDiscover(t, "0", 1, nil))
	assertError(t, err, ReasonRequestTimeout, "$")
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("total deadline took too long: %v", elapsed)
	}
}

func TestDoCallerCancellation(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()
	client := mustClient(t, server.URL, Options{Timeouts: &TimeoutProfile{Deadline: 5 * time.Second}})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()
	start := time.Now()
	_, err := client.Do(ctx, mustDiscover(t, "0", 1, nil))
	assertError(t, err, ReasonCancelled, "$")
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("cancellation took too long: %v", elapsed)
	}
}

func TestDoAlreadyCancelled(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ec":0,"data":{"newIds":[],"ids":[],"data":{}}}`))
	}))
	defer server.Close()
	client := mustClient(t, server.URL, Options{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := client.Do(ctx, mustDiscover(t, "0", 1, nil))
	assertError(t, err, ReasonCancelled, "$")
}

func TestDoNilContext(t *testing.T) {
	client := mustClient(t, "http://127.0.0.1:1", Options{})
	//nolint:staticcheck // 明确验证 nil context 会被拒绝而不是 panic。
	_, err := client.Do(nil, mustDiscover(t, "0", 1, nil))
	assertError(t, err, ReasonRequestInvalid, "$.context")
}

func TestDoDoesNotFollowRedirects(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ec":0,"data":{"newIds":[],"ids":[],"data":{}}}`))
	}))
	defer target.Close()
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer control.Close()
	injected := &http.Client{}
	client := mustClient(t, control.URL, Options{HTTPClient: injected})
	_, err := client.Do(context.Background(), mustDiscover(t, "0", 1, nil))
	var getDataErr *Error
	if !errors.As(err, &getDataErr) {
		t.Fatalf("expected *Error, got %T", err)
	}
	if getDataErr.Reason() != ReasonHTTPError || getDataErr.HTTPStatus() != http.StatusFound {
		t.Fatalf("redirect should stay a 302 http-error: %+v", getDataErr)
	}
}

func TestNewRejectsInvalidConfiguration(t *testing.T) {
	invalidControlURLs := []string{
		"",
		"http://localhost:8899",
		"https://127.0.0.1:8899",
		"http://0.0.0.0:8899",
		"http://127.0.0.1:0",
		"http://127.0.0.1:65536",
		"http://127.0.0.1:8899/",
		"http://127.0.0.1:8899?x=1",
		"http://127.0.0.1",
		"HTTP://127.0.0.1:8899",
	}
	for _, controlURL := range invalidControlURLs {
		t.Run("control "+controlURL, func(t *testing.T) {
			_, err := New(Options{ControlURL: controlURL})
			assertError(t, err, ReasonConfigurationInvalid, "$.controlUrl")
		})
	}

	valid := "http://127.0.0.1:8899"
	assertConfigError := func(t *testing.T, opts Options, path string) {
		t.Helper()
		_, err := New(opts)
		assertError(t, err, ReasonConfigurationInvalid, path)
	}
	assertConfigError(t, Options{ControlURL: valid, Timeouts: &TimeoutProfile{FirstByte: -time.Second}}, "$.timeouts.firstByte")
	assertConfigError(t, Options{ControlURL: valid, Timeouts: &TimeoutProfile{ChunkIdle: -time.Second}}, "$.timeouts.chunkIdle")
	assertConfigError(t, Options{ControlURL: valid, Timeouts: &TimeoutProfile{Deadline: -time.Second}}, "$.timeouts.deadline")
	assertConfigError(t, Options{ControlURL: valid, MaxResponseBytes: -1}, "$.maxResponseBytes")

	// 生产装配用真实构造函数：nil 档位必须落到历史查询默认值，观察档位必须原样生效。
	client, err := New(Options{ControlURL: valid})
	if err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	defaults := DefaultTimeoutProfile()
	if client.firstByte != defaults.FirstByte || client.chunkIdle != defaults.ChunkIdle ||
		client.deadline != defaults.Deadline || client.maxBytes != DefaultMaxResponseBytes {
		t.Fatalf("defaults not applied: %+v", client)
	}
	observation, err := New(Options{ControlURL: valid, Timeouts: durationPtr(ObservationTimeoutProfile())})
	if err != nil {
		t.Fatalf("observation profile rejected: %v", err)
	}
	if observation.firstByte != 5*time.Second || observation.chunkIdle != 2*time.Second ||
		observation.deadline != 10*time.Second {
		t.Fatalf("observation profile not applied: %+v", observation)
	}
}

// durationPtr 返回档位指针，避免在每个用例里写一遍取地址。
func durationPtr(profile TimeoutProfile) *TimeoutProfile { return &profile }

func TestDoErrorDetailsDoNotEchoRequestData(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"ec":0,"data":{"newIds":["secret-id-100-001"],"ids":[],"data":{}}}`))
	}))
	defer server.Close()
	client := mustClient(t, server.URL, Options{})
	_, err := client.Do(context.Background(), mustDiscover(t, "secret-cursor-1", 1, nil))
	var getDataErr *Error
	if !errors.As(err, &getDataErr) {
		t.Fatalf("expected *Error, got %T", err)
	}
	details := getDataErr.Details()
	if len(details) != 2 {
		t.Fatalf("details must only contain reason and path: %v", details)
	}
	for _, value := range details {
		if strings.Contains(value, "secret") || strings.Contains(value, "127.0.0.1") {
			t.Fatalf("details leak request data: %v", details)
		}
	}
	if strings.Contains(getDataErr.Error(), "secret") || strings.Contains(getDataErr.Error(), "127.0.0.1") {
		t.Fatalf("error text leaks request data: %v", getDataErr)
	}
}

// TestDoDiscoverPageSizeFallback 证明响应超过字节上限时按页大小减半重试。
//
// WP0 的大页探针显示一页 100 条 16 MiB 正文可达 2 GiB：这种情况下不能整页失败，也不能
// 丢掉记录，只能换成更小的页再读同一个游标窗口。
func TestDoDiscoverPageSizeFallback(t *testing.T) {
	t.Run("reduced page is returned with its real size", func(t *testing.T) {
		var mu sync.Mutex
		counts := make([]int, 0, 4)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assertQuery(t, r.URL.Query(), "startTime", "cursor-1")
			assertQuery(t, r.URL.Query(), "startSvrLogTime", "-3")
			count, err := strconv.Atoi(r.URL.Query().Get("count"))
			if err != nil {
				t.Errorf("count param: %v", err)
			}
			mu.Lock()
			counts = append(counts, count)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if count > 2 {
				// 声明超过上限的 Content-Length：适配器必须在读取正文前就按页大小回退。
				w.Header().Set("Content-Length", "4096")
				_, _ = w.Write([]byte(strings.Repeat("x", 4096)))
				return
			}
			ids := make([]string, 0, count)
			records := make([]string, 0, count)
			for index := 0; index < count; index++ {
				id := "1-" + strconv.Itoa(index)
				ids = append(ids, id)
				records = append(records, `"`+id+`":{"id":"`+id+`","url":"http://127.0.0.1:1/x","startTime":1,"req":{"method":"GET"},"res":{}}`)
			}
			_, _ = w.Write([]byte(`{"ec":0,"data":{"newIds":["` + strings.Join(ids, `","`) +
				`"],"ids":[],"data":{` + strings.Join(records, ",") + `},"lastId":"` + ids[len(ids)-1] + `"}}`))
		}))
		defer server.Close()
		client := mustClient(t, server.URL, Options{MaxResponseBytes: 2048})
		response, err := client.Do(context.Background(), mustDiscover(t, "cursor-1", 5, nil))
		if err != nil {
			t.Fatalf("do: %v", err)
		}
		if response.PageSize != 2 {
			t.Fatalf("page size = %d, want 2", response.PageSize)
		}
		if len(response.NewIDs) != 2 {
			t.Fatalf("new ids = %v", response.NewIDs)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(counts) != 2 || counts[0] != 5 || counts[1] != 2 {
			t.Fatalf("attempt counts = %v, want [5 2]", counts)
		}
	})

	t.Run("streamed oversized response is retried too", func(t *testing.T) {
		var mu sync.Mutex
		counts := make([]int, 0, 4)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			count, _ := strconv.Atoi(r.URL.Query().Get("count"))
			mu.Lock()
			counts = append(counts, count)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if count > 1 {
				// 先提交 headers 再写超限正文：走 readBody 的逐块上限，而不是 Content-Length 预检。
				w.(http.Flusher).Flush()
				_, _ = w.Write([]byte(strings.Repeat("x", 8192)))
				return
			}
			_, _ = w.Write([]byte(`{"ec":0,"data":{"newIds":[],"ids":[],"data":{}}}`))
		}))
		defer server.Close()
		client := mustClient(t, server.URL, Options{MaxResponseBytes: 1024})
		response, err := client.Do(context.Background(), mustDiscover(t, "0", 4, nil))
		if err != nil {
			t.Fatalf("do: %v", err)
		}
		if response.PageSize != 1 {
			t.Fatalf("page size = %d, want 1", response.PageSize)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(counts) != 3 || counts[0] != 4 || counts[1] != 2 || counts[2] != 1 {
			t.Fatalf("attempt counts = %v, want [4 2 1]", counts)
		}
	})

	t.Run("page size one still too large is an explicit error", func(t *testing.T) {
		var mu sync.Mutex
		counts := make([]int, 0, 4)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			count, _ := strconv.Atoi(r.URL.Query().Get("count"))
			mu.Lock()
			counts = append(counts, count)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", "4096")
			_, _ = w.Write([]byte(strings.Repeat("x", 4096)))
		}))
		defer server.Close()
		client := mustClient(t, server.URL, Options{MaxResponseBytes: 1024})
		_, err := client.Do(context.Background(), mustDiscover(t, "0", 5, nil))
		assertError(t, err, ReasonResponseTooLarge, "$")
		mu.Lock()
		defer mu.Unlock()
		if len(counts) != 3 || counts[0] != 5 || counts[1] != 2 || counts[2] != 1 {
			t.Fatalf("attempt counts = %v, want [5 2 1]", counts)
		}
	})

	t.Run("non discover queries never retry", func(t *testing.T) {
		attempts := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts++
			w.Header().Set("Content-Length", "4096")
			_, _ = w.Write([]byte(strings.Repeat("x", 4096)))
		}))
		defer server.Close()
		client := mustClient(t, server.URL, Options{MaxResponseBytes: 1024})
		_, err := client.Do(context.Background(), mustRefresh(t, []string{"1-a"}, nil))
		assertError(t, err, ReasonResponseTooLarge, "$")
		if attempts != 1 {
			t.Fatalf("refresh attempts = %d, want 1", attempts)
		}
	})
}

func mustClient(t *testing.T, controlURL string, opts Options) *Client {
	t.Helper()
	opts.ControlURL = controlURL
	client, err := New(opts)
	if err != nil {
		t.Fatalf("construct client: %v", err)
	}
	return client
}

// TestDoAnchoredDiscoverQueryShape 证明锚点核对参数真的发出去了，并且响应的锚点结论接到调用方。
//
// query 形状与探针 TestProbeWaitDiscoveryAnchor 一致（契约 §15.1）。
func TestDoAnchoredDiscoverQueryShape(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		assertQuery(t, r.URL.Query(), "startSvrLogTime", "-3")
		assertQuery(t, r.URL.Query(), "startTime", "100-001")
		assertQuery(t, r.URL.Query(), "count", "5")
		assertQuery(t, r.URL.Query(), "url", "/api")
		assertQuery(t, r.URL.Query(), "composerReqId", "100-001")
		_, _ = w.Write([]byte(`{"ec":0,"version":"2.10.9","server":{"pid":4242,"port":8899},
			"data":{"newIds":[],"ids":[],"data":{},"endId":"100-001",
			"composerTime":{"startTime":100,"endTime":104}}}`))
	})
	client := mustClient(t, server.URL, Options{})
	request, err := NewAnchoredDiscoverRequest("100-001", 5, &Filter{URL: "/api"}, "100-001")
	if err != nil {
		t.Fatalf("construct: %v", err)
	}
	response, err := client.Do(context.Background(), request)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	if response.Anchor == nil || !response.Anchor.Present || response.Anchor.ID != "100-001" {
		t.Fatalf("anchor = %+v", response.Anchor)
	}
	if !response.Server.Known() || response.Server.PID != 4242 || response.Server.Port != 8899 {
		t.Fatalf("server identity = %+v", response.Server)
	}
}

// TestObservationTimeoutProfileTakesEffect 证明观察档位真实生效，而不是只写在常量里。
//
// 首字节用阻塞的 handler 验证：观察档位的 5s 到点后必须报 request-timeout 并结束，不能
// 退回历史查询的 30s。整轮用 t.Parallel 与其他包的测试并行，避免给 make check 加满 5s。
func TestObservationTimeoutProfileTakesEffect(t *testing.T) {
	t.Parallel()
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(30 * time.Second):
		case <-r.Context().Done():
		}
	})
	profile := ObservationTimeoutProfile()
	client := mustClient(t, server.URL, Options{Timeouts: &profile})
	start := time.Now()
	_, err := client.Do(context.Background(), mustDiscover(t, "0", 1, nil))
	elapsed := time.Since(start)
	assertError(t, err, ReasonRequestTimeout, "$")
	if elapsed < 4500*time.Millisecond || elapsed > 8*time.Second {
		t.Fatalf("观察档位首字节超时用时 %v，期望约 5s（历史查询档位是 30s）", elapsed)
	}
}

// TestTimeoutProfilePlumbsAllThreeStages 用短档位分别验证 chunk 空闲与总时限也来自档位。
//
// 首字节用真实 5s 档位验证会太慢，所以这里只证明“档位里的每一档都被读到”。
func TestTimeoutProfilePlumbsAllThreeStages(t *testing.T) {
	t.Run("chunk idle", func(t *testing.T) {
		server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ec":0,"data":`))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
		client := mustClient(t, server.URL, Options{Timeouts: &TimeoutProfile{
			FirstByte: 5 * time.Second,
			ChunkIdle: 80 * time.Millisecond,
			Deadline:  5 * time.Second,
		}})
		start := time.Now()
		_, err := client.Do(context.Background(), mustDiscover(t, "0", 1, nil))
		assertError(t, err, ReasonRequestTimeout, "$")
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("chunk idle timeout took too long: %v", elapsed)
		}
	})

	t.Run("total deadline", func(t *testing.T) {
		server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-r.Context().Done():
					return
				case <-ticker.C:
					if _, err := w.Write([]byte(" ")); err != nil {
						return
					}
					w.(http.Flusher).Flush()
				}
			}
		})
		client := mustClient(t, server.URL, Options{Timeouts: &TimeoutProfile{
			FirstByte: 5 * time.Second,
			ChunkIdle: 5 * time.Second,
			Deadline:  150 * time.Millisecond,
		}})
		start := time.Now()
		_, err := client.Do(context.Background(), mustDiscover(t, "0", 1, nil))
		assertError(t, err, ReasonRequestTimeout, "$")
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("total deadline took too long: %v", elapsed)
		}
	})
}

// TestDoSourceUnreachable 验证 C9（契约 §15.9）：控制端口不再监听时报 source-unreachable。
//
// Session 被 stop/kill 后 get-data 是“连接被拒”，观察层必须把它和解析错误、超限、普通读取
// 失败分开：它是源故障，不是“这一轮没有新请求”。这里用端口 1（不会被监听）而不绑定端口，
// 所以沙箱里也能跑。
func TestDoSourceUnreachable(t *testing.T) {
	client := mustClient(t, "http://127.0.0.1:1", Options{
		Timeouts: &TimeoutProfile{FirstByte: 2 * time.Second, Deadline: 5 * time.Second},
	})
	_, err := client.Do(context.Background(), mustDiscover(t, "0", 1, nil))
	assertError(t, err, ReasonSourceUnreachable, "$")
	var getDataErr *Error
	if !errors.As(err, &getDataErr) {
		t.Fatalf("expected *Error, got %T", err)
	}
	if getDataErr.Code() != "WHISTLE_GET_DATA_SOURCE_UNREACHABLE" {
		t.Fatalf("code = %q", getDataErr.Code())
	}
	// 与其它原因互斥：源不可达既不是超时，也不是响应形状问题。
	for _, other := range []Reason{ReasonRequestTimeout, ReasonRequestFailed, ReasonResponseInvalid, ReasonResponseTooLarge} {
		if getDataErr.Reason() == other {
			t.Fatalf("source unreachable must not be reported as %q", other)
		}
	}
}

// TestDoReadInterruptionIsNotSourceUnreachable 证明响应体读取中断仍是 request-failed：
// 只有连接建立失败才是源不可达，混在一起会让观察层把“读到一半断了”当成实例消失。
func TestDoReadInterruptionIsNotSourceUnreachable(t *testing.T) {
	server := newTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, buffered, err := hijacker.Hijack()
		if err != nil {
			return
		}
		_, _ = buffered.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"ec\":0")
		_ = buffered.Flush()
		_ = conn.Close()
	})
	client := mustClient(t, server.URL, Options{})
	_, err := client.Do(context.Background(), mustDiscover(t, "0", 1, nil))
	assertError(t, err, ReasonRequestFailed, "$")
}

// newTestServer 启动 loopback 测试服务。
//
// 沙箱若禁止绑定端口，按约定 skip 并写明原因：网络边界（真实 HTTP 往返）不能被换成测试专用
// 的假实现，否则这些用例在宿主机上就没有证明力了。
func newTestServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("沙箱禁止绑定 loopback 端口，跳过需要真实 HTTP 响应的用例: %v", err)
	}
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	server.Start()
	t.Cleanup(server.Close)
	return server
}
