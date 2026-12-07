//go:build unix

package wait

// 本文件是“一次观察结束后 goroutine 与 FD 回到基线”的进程内用例（ADR 0019 R34 的第 4 条硬门槛）。
//
// 它用真实 HTTP 连接（本机假 get-data 端口）跑完一次观察；单测其余用例用的是进程内假客户端，不会
// 覆盖连接与 transport goroutine，因此这条门槛单独用真实端口验证。
//
// 依据：
//   - ADR 0019 R34：观察结束后释放缓冲、goroutine、HTTP body 与锁；
//   - get-data 契约 §15.11：观察轮询的请求形状（count/startTime/ids+status）；
//   - DESIGN §9：观察完成/取消后释放 goroutine、FD 与连接。
//
// 边界：idle keep-alive 连接由 Observation.Close 显式释放，不能依赖进程退出或测试手动关闭 transport。
// 用例在观察结束后断言回到基线。允许 +2 的固定偏差（runtime 定时器
// 与测试服务器 accept 的瞬时 goroutine），偏差写死并在这里说明，不随用例宽松化。
//
// 沙箱限制：`/bin/ps` 不可用不影响本用例（不启动 Whistle），但部分沙箱会拒绝打开 FD 目录。
// 此时 FD 用例按项目规则 `t.Skip` 并写明原因；HTTP 观察路径仍由 TestObservationOverFakeGetDataHTTP
// 覆盖，不会因为跳过 FD 测量就失去对假端口的验证。

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"w2x/internal/session"
	"w2x/internal/traffic/observe"
	"w2x/internal/traffic/source"
	"w2x/internal/whistle/getdata"
)

// fakeGetDataHTTP 是一个运行在真实 loopback 端口上的假 get-data 服务。
type fakeGetDataHTTP struct {
	handler   *fakeGetDataServer
	listener  net.Listener
	server    *http.Server
	transport *http.Transport
	client    *getdata.Client
	http      *http.Client
	closed    chan struct{}
}

// startFakeGetDataHTTP 启动假端口；沙箱禁止绑定时跳过。
func startFakeGetDataHTTP(t *testing.T) *fakeGetDataHTTP {
	t.Helper()
	handler := &fakeGetDataServer{}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("sandbox forbids binding loopback: %v; real get-data port is required", err)
	}
	closed := make(chan struct{}, 16)
	server := &http.Server{Handler: handler, ConnState: func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}}
	go func() { _ = server.Serve(listener) }()
	transport := &http.Transport{
		MaxIdleConns:        8,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     30 * time.Second,
		DisableCompression:  true,
	}
	httpClient := &http.Client{Transport: transport}
	profile := getdata.ObservationTimeoutProfile()
	client, err := getdata.New(getdata.Options{
		ControlURL: "http://" + listener.Addr().String(),
		HTTPClient: httpClient,
		Timeouts:   &profile,
	})
	if err != nil {
		_ = server.Close()
		t.Fatalf("getdata.New: %v", err)
	}
	fake := &fakeGetDataHTTP{
		handler: handler, listener: listener, server: server,
		transport: transport, client: client, http: httpClient, closed: closed,
	}
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		_ = server.Close()
	})
	return fake
}

// warmUp 建立一个连接并关闭 idle，让基线不包含 keep-alive。
func (f *fakeGetDataHTTP) warmUp(t *testing.T) {
	t.Helper()
	probe, err := f.http.Get("http://" + f.listener.Addr().String() + "/cgi-bin/get-data?count=0&startTime=0")
	if err != nil {
		t.Fatalf("warm up: %v", err)
	}
	_ = probe.Body.Close()
	f.transport.CloseIdleConnections()
	time.Sleep(50 * time.Millisecond)
}

// runObservation 用真实 HTTP 客户端跑一轮观察，断言目标被交付。
func (f *fakeGetDataHTTP) runObservation(t *testing.T) *eventSink {
	t.Helper()
	h := newHarness(t, runningState(fixtureIncarnation))
	h.entry.deps.GetData = func(int) (source.GetData, error) { return f.client, nil }
	h.entry.deps.Clock = session.SystemClock{}
	h.entry.deps.Limits = Limits{
		PrepareBudget:          5 * time.Second,
		TransportRetryWindow:   time.Second,
		TransportRetryInterval: 10 * time.Millisecond,
		IdentityCheckInterval:  time.Second,
	}
	prepared, err := h.entry.Prepare(context.Background(), Options{
		Filter:  compileFilter(t, "bench/target"),
		Count:   1,
		Timeout: 5 * time.Second,
		Limits: observe.Limits{
			IdlePollInterval:       10 * time.Millisecond,
			CandidateCheckInterval: 10 * time.Millisecond,
			BodyRetryInterval:      10 * time.Millisecond,
			BodyRetryWindow:        100 * time.Millisecond,
			AnchorReanchorWindow:   time.Minute,
		},
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer prepared.Close()
	sink := &eventSink{}
	if err := prepared.Run(context.Background(), sink.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if summary := sink.summary(); summary == nil || !summary.Matched {
		t.Fatalf("observation did not deliver a matched summary: %+v", sink.kinds())
	}
	// 最少是准备探针 + 一次发现；记录在发现页已终态时状态机可以直接交付，不强制再刷新。
	if f.handler.requests.Load() < 2 {
		t.Fatalf("fake get-data server saw %d requests, want the real HTTP path", f.handler.requests.Load())
	}
	return sink
}

// TestObservationOverFakeGetDataHTTP 覆盖真实 HTTP 端口上的观察闭环。
//
// 它不测量 FD，因此在沙箱里也能跑（只要 loopback 绑定可用）；FD 基线由下面的用例单独断言。
func TestObservationOverFakeGetDataHTTP(t *testing.T) {
	fake := startFakeGetDataHTTP(t)
	fake.runObservation(t)
}

// TestPreparedObservationCloseReleasesProbeConnection 验证 Run 未调用时也释放起点探针的真实 HTTP 连接。
func TestPreparedObservationCloseReleasesProbeConnection(t *testing.T) {
	fake := startFakeGetDataHTTP(t)
	h := newHarness(t, runningState(fixtureIncarnation))
	h.entry.deps.GetData = func(int) (source.GetData, error) { return fake.client, nil }
	prepared, err := h.entry.Prepare(context.Background(), options(t, "bench/target", 1, time.Second))
	if err != nil {
		t.Fatal(err)
	}
	prepared.Close()
	select {
	case <-fake.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("probe connection was not closed before Run")
	}
	if calls := fake.handler.requests.Load(); calls != 1 {
		t.Fatalf("requests = %d, want only the preparation probe", calls)
	}
}

// countFDs 只读取 FD 目录名字并扣除枚举自身的 fd，不为每项 lstat。
// Darwin 的 /dev/fd 会包含目录句柄；os.ReadDir 在关掉句柄后补 lstat 会得到 EBADF。
func countFDs() (int, error) {
	var lastErr error
	for _, directory := range []string{"/proc/self/fd", "/dev/fd"} {
		dir, err := os.Open(directory)
		if err != nil {
			lastErr = err
			continue
		}
		names, readErr := dir.Readdirnames(-1)
		closeErr := dir.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if closeErr != nil {
			return 0, closeErr
		}
		return len(names) - 1, nil
	}
	return 0, lastErr
}

// TestObservationReleasesGoroutinesAndFDs 跑一轮真实 HTTP 观察并比较前后资源。
func TestObservationReleasesGoroutinesAndFDs(t *testing.T) {
	fake := startFakeGetDataHTTP(t)
	fake.warmUp(t)

	baselineGoroutines := runtime.NumGoroutine()
	baselineFDs, err := countFDs()
	if err != nil {
		t.Skipf("file descriptor directory is unavailable in this sandbox: %v", err)
	}

	fake.runObservation(t)
	deadline := time.Now().Add(3 * time.Second)
	var goroutines, fds int
	for time.Now().Before(deadline) {
		goroutines = runtime.NumGoroutine()
		fds, err = countFDs()
		if err != nil {
			t.Skipf("file descriptor count became unavailable: %v", err)
		}
		if goroutines <= baselineGoroutines+2 && fds <= baselineFDs+2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("resources did not return to baseline: goroutines %d -> %d, fds %d -> %d (tolerance +2)",
		baselineGoroutines, goroutines, baselineFDs, fds)
}

// fakeGetDataServer 是一个最小的 Whistle get-data HTTP 假实现。
//
// 响应形状按 get-data 契约 §15.11 / 适配器严格解析要求构造：endId 探针、带锚点的发现页、
// status 轻量刷新、完整读取。
type fakeGetDataServer struct {
	requests atomic.Int64
}

// ServeHTTP 按 query 形状返回对应页面。
func (f *fakeGetDataServer) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	f.requests.Add(1)
	query := request.URL.Query()
	writer.Header().Set("Content-Type", "application/json")
	var payload map[string]any
	switch {
	case query.Get("count") == "0":
		payload = envelope(map[string]any{
			"newIds": []string{}, "ids": []string{}, "data": map[string]any{},
			"endId": "1000", "lastId": "1000",
		})
	case query.Get("ids") != "":
		ids := strings.Split(query.Get("ids"), ",")
		records := map[string]any{}
		for _, id := range ids {
			if query.Get("status") != "" {
				// status 轻量刷新：url/headers/base64 都被上游删掉，只保留终态提示。
				started := time.Now().UnixMilli()
				records[id] = map[string]any{
					"id": id, "startTime": started, "endTime": started + 10,
					"res": map[string]any{"statusCode": 200},
				}
			} else {
				records[id] = targetRecord(id)
			}
		}
		inner := map[string]any{"newIds": []string{}, "ids": ids, "data": records}
		payload = envelope(inner)
	default:
		// 发现页：总是命中一条已终态的目标，并回填锚点存在性（composerTime）。
		records := map[string]any{"1000-1": targetRecord("1000-1")}
		inner := map[string]any{
			"newIds": []string{"1000-1"}, "ids": []string{}, "data": records,
			"lastId": "1000-1", "endId": "1000-1", "hasNew": true,
		}
		if query.Get("composerReqId") != "" {
			inner["composerTime"] = map[string]any{"startTime": time.Now().UnixMilli()}
		}
		payload = envelope(inner)
	}
	_ = json.NewEncoder(writer).Encode(payload)
}

// envelope 补上源实例身份。
func envelope(inner map[string]any) map[string]any {
	return map[string]any{
		"ec":      0,
		"data":    inner,
		"server":  map[string]any{"pid": fixtureServerPID, "port": fixturePort, "version": "2.10.9"},
		"version": "2.10.9",
	}
}

// targetRecord 返回一条可被规范化、且命中 "bench/target" URL 子串的完整记录。
//
// startTime 取当前时刻：观察只接受 ready 之后出现的记录（R31 的回退页会跳过起点之前的旧请求），
// 固定的 1970 时间戳会让这条记录永远不算“ready 之后”。
func targetRecord(id string) map[string]any {
	started := time.Now().UnixMilli()
	return map[string]any{
		"id":        id,
		"url":       "http://backend.test/bench/target",
		"startTime": started,
		"endTime":   started + 10,
		"req": map[string]any{
			"method":  "GET",
			"ip":      "127.0.0.1",
			"headers": map[string]any{},
		},
		"res": map[string]any{
			"statusCode": 200,
			"headers":    map[string]any{"content-type": "application/json"},
			"size":       11,
			"base64":     "eyJvayI6dHJ1ZX0=",
		},
	}
}

// TestCountFDsReadNames 先独立确认 FD 目录可读，再要求计数不因枚举 fd 的 lstat 竞态跳过。
func TestCountFDsReadNames(t *testing.T) {
	directory := "/dev/fd"
	if runtime.GOOS == "linux" {
		directory = "/proc/self/fd"
	}
	dir, err := os.Open(directory)
	if err != nil {
		t.Skipf("FD directory unavailable: %v", err)
	}
	names, readErr := dir.Readdirnames(-1)
	closeErr := dir.Close()
	if readErr != nil {
		t.Skipf("FD directory names unavailable: %v", readErr)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	want := len(names) - 1 // 独立探针自身的目录 fd 不属于基线。
	baseline, err := countFDs()
	if err != nil {
		t.Fatalf("readable FD directory must be countable: %v", err)
	}
	if baseline != want {
		t.Fatalf("FDs=%d want=%d excluding directory fd", baseline, want)
	}
	file, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for i := 0; i < 3; i++ {
		got, err := countFDs()
		if err != nil || got != baseline+1 {
			t.Fatalf("FDs=%d baseline=%d err=%v", got, baseline, err)
		}
	}
}
