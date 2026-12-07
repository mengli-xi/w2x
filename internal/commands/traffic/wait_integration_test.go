//go:build integration

package traffic

// 本文件在真实 Whistle 2.10.9 上验证 `traffic wait` 的完整闭环。
//
// 边界与既有集成用例一致：Session 用真实 `session new` 建立，收尾走生产 `session kill`，HOME 与
// WHISTLE_PATH 都指向临时目录，只经 Whistle 代理访问本机临时 backend，不改系统代理与证书。
//
// 每条断言的依据都写在用例里，主要来源：
//   - docs/contracts/whistle-2.10.9-get-data.md §15.4（压缩正文晚于 endTime，R30）、
//     §15.7/§15.9（源实例身份）、§15.11（观察读取的直接约束）；
//   - docs/adr/0019-checkpoint4-traffic-wait.md R28/R29/R32/R33/R35；
//   - docs/COMMANDS.md §1.3（参数与 timeout 语义）、§2.2（观察 stream）、§3.1（ready/
//     traffic/summary/end 形状）。

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"w2x/internal/cli"
	"w2x/internal/protocol"
	"w2x/internal/session"
)

// waitStream 是一个后台运行的 `traffic wait` 进程。
//
// stdout 与 stderr 分开：stdout 按 NDJSON 帧逐行读取（ready 必须在观察结束前可见），stderr 收到
// 线程安全的缓冲里，用于失败时报告 start 前错误。
type waitStream struct {
	reader *io.PipeReader
	lines  *bufio.Reader
	done   chan int
	stderr *syncBuffer
	frames []map[string]any
}

// syncBuffer 是并发安全的字符串缓冲。
type syncBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

// Write 实现 io.Writer。
func (b *syncBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(data)
}

// String 返回当前内容。
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

// startWaitCommand 在后台启动真实命令树里的 `traffic wait`。
func startWaitCommand(
	t *testing.T,
	ctx context.Context,
	sessionID string,
	args ...string,
) *waitStream {
	t.Helper()
	reader, writer := io.Pipe()
	stream := &waitStream{
		reader: reader,
		lines:  bufio.NewReader(reader),
		done:   make(chan int, 1),
		stderr: &syncBuffer{},
	}
	lookup := func(key string) (string, bool) {
		if key == session.EnvSession {
			return sessionID, true
		}
		return os.LookupEnv(key)
	}
	go func() {
		code := cli.Run(ctx, cli.Env{
			Stdin: strings.NewReader(""), Stdout: writer, Stderr: stream.stderr, LookupEnv: lookup,
		}, append([]string{"traffic", "wait"}, args...), integrationSpec())
		_ = writer.Close()
		stream.done <- code
	}()
	t.Cleanup(func() { _ = reader.Close() })
	return stream
}

// next 读取下一帧；流结束时 ok 为 false。
func (s *waitStream) next(t *testing.T) (map[string]any, bool) {
	t.Helper()
	line, err := s.lines.ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return nil, false
	}
	if strings.TrimSpace(line) == "" {
		return nil, false
	}
	var frame map[string]any
	if err := json.Unmarshal([]byte(line), &frame); err != nil {
		t.Fatalf("decode wait frame: %v (%q), stderr=%s", err, line, s.stderr.String())
	}
	s.frames = append(s.frames, frame)
	return frame, true
}

// awaitReady 读到 ready 帧并返回它的 data。
//
// ready 是“可以触发动作了”的唯一证据：进程存在和固定 sleep 都不能替代（COMMANDS §3.1）。
func (s *waitStream) awaitReady(t *testing.T) map[string]any {
	t.Helper()
	for {
		frame, ok := s.next(t)
		if !ok {
			t.Fatalf("wait ended before ready, stderr=%s", s.stderr.String())
		}
		if frame["type"] != "item" {
			continue
		}
		data, _ := frame["data"].(map[string]any)
		if data["itemType"] == "ready" {
			return data
		}
	}
}

// awaitEnd 读到 end 帧并返回它；其余帧保存在 frames 里。
func (s *waitStream) awaitEnd(t *testing.T) map[string]any {
	t.Helper()
	for {
		frame, ok := s.next(t)
		if !ok {
			t.Fatalf("wait ended without an end frame, stderr=%s", s.stderr.String())
		}
		if frame["type"] == "end" {
			return frame
		}
	}
}

// exitCode 等待后台进程退出并返回退出码。
func (s *waitStream) exitCode(t *testing.T) int {
	t.Helper()
	select {
	case code := <-s.done:
		return code
	case <-time.After(30 * time.Second):
		t.Fatalf("wait process did not exit, stderr=%s", s.stderr.String())
		return 0
	}
}

// framesOfType 返回指定类型的帧。
func (s *waitStream) framesOfType(kind string) []map[string]any {
	out := make([]map[string]any, 0, len(s.frames))
	for _, frame := range s.frames {
		if frame["type"] == kind {
			out = append(out, frame)
		}
	}
	return out
}

// waitItems 返回 item 帧的 data，并断言至少有 itemType 为 want 的一条。
func waitItems(t *testing.T, frames []map[string]any, want string) []map[string]any {
	t.Helper()
	out := make([]map[string]any, 0, len(frames))
	for _, frame := range frames {
		if frame["type"] != "item" {
			continue
		}
		data, ok := frame["data"].(map[string]any)
		if !ok || data["itemType"] != want {
			continue
		}
		out = append(out, data)
	}
	return out
}

// waitTrafficURL 返回 traffic item 的 summary.url。
func waitTrafficURL(t *testing.T, data map[string]any) string {
	t.Helper()
	traffic, ok := data["traffic"].(map[string]any)
	if !ok {
		t.Fatalf("traffic data = %v", data)
	}
	selected, ok := traffic["selected"].(map[string]any)
	if !ok {
		t.Fatalf("traffic selected = %v", traffic["selected"])
	}
	summary, ok := selected["summary"].(map[string]any)
	if !ok {
		t.Fatalf("wait default projection must include summary: %v", selected)
	}
	url, _ := summary["url"].(string)
	if url == "" {
		t.Fatalf("traffic summary has no url: %v", summary)
	}
	return url
}

// startWaitSession 用真实 `session new` 建一个托管 Session 并注册清理。
//
// extraArgs 追加在 `--no-global-plugins` 之后，供需要固定 Whistle 参数的用例使用（R31 老化场景要
// `--req-cache-size 600`，这是 Whistle 2.10.9 允许的最小缓存）。
func startWaitSession(t *testing.T, home string, extraArgs ...string) (string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	name := fmt.Sprintf("it-wait-cmd-%x", time.Now().UnixNano()&0xffffff)
	args := append([]string{"session", "new", name, "--no-global-plugins", "--no-default-profile"}, extraArgs...)
	created := must(t, ctx, integrationSpec(), func() string { return "" }, args...)
	var data sessionData
	if err := json.Unmarshal(created.Data, &data); err != nil {
		t.Fatalf("decode session new: %v", err)
	}
	sessionID := data.Session.Session.ID
	port := data.Session.Durable.CurrentRun.Port
	if !session.ValidSessionID(sessionID) || port <= 0 {
		t.Fatalf("session new data = %+v", data)
	}
	registerSessionCleanup(t, home, sessionID)
	return sessionID, port
}

// waitBackend 启动一个经代理访问的本机 backend。
//
// 先自己绑定 loopback：沙箱禁止绑定时按规则跳过，而不是让 httptest panic 成无法解释的失败。
func waitBackend(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewUnstartedServer(handler)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("loopback bind is not permitted: %v", err)
	}
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	return server
}

// TestIntegrationTrafficWaitDeliversProxiedRequest 覆盖准备 → 观察者状态文件 → ready → 经代理发请求
// → 交付 traffic item 与 summary 的真实闭环。
//
// 断言依据：
//   - ready 六字段与 boundaryKind（COMMANDS §3.1；observe.Boundary* 是闭集合）；
//   - ready 之后才把请求当成候选（ADR 0019 R35）；
//   - `session stats` 在观察期间看到这个观察者 alive（ADR 0019 R32/R33、session-stats.md §3）；
//   - traffic item 的 `traffic` 与 search 同形状，`observation` 与 `traffic` 同级；summary 只统计已
//     交付终态（COMMANDS §3.1/§4）；
//   - 成功 end 的 partial/itemStreamComplete（cli-observation-stream.md §4）。
func TestIntegrationTrafficWaitDeliversProxiedRequest(t *testing.T) {
	requireProcessTable(t)
	requireWhistleInstallation(t)
	home, _ := integrationEnv(t)

	backend := waitBackend(t, func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("content-type", "application/json")
		_, _ = io.WriteString(writer, `{"ok":true,"path":"`+request.URL.Path+`"}`)
	})
	sessionID, proxyPort := startWaitSession(t, home)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	filterValue := strings.TrimPrefix(backend.URL, "http://")
	// 与 search 共用 method/status 列表语义；响应到达前 status 只能是 unknown。
	stream := startWaitCommand(t, ctx, sessionID, filterValue+" && m:post,get && s:2XX,500",
		"--count", "1", "--timeout", "60s", "--select", "summary", "--select", "res.body")

	ready := stream.awaitReady(t)
	if ready["mode"] != "traffic" || ready["sessionId"] != sessionID {
		t.Fatalf("ready = %v", ready)
	}
	observationID, _ := ready["observationId"].(string)
	if observationID == "" || ready["sourceEpoch"] == "" || ready["readyAt"] == "" {
		t.Fatalf("ready = %v", ready)
	}
	if kind := ready["boundaryKind"]; kind != "whistle-end-id" && kind != "empty" {
		t.Fatalf("boundaryKind = %v", kind)
	}

	// 观察期间 stats 必须看到这个观察者：状态文件按 R33 写在 runtime/observers/<uuid>/ 下，
	// stats 用同一份布局读取（session-stats.md §4）。CPU 采样会等约 1 s，不影响观察者。
	stats := must(t, ctx, integrationSpec(), func() string { return sessionID }, "session", "stats")
	var statsData struct {
		Observers []struct {
			ObservationID string `json:"observationId"`
			Status        string `json:"status"`
			Observation   struct {
				Command   string `json:"command"`
				Phase     string `json:"phase"`
				SessionID string `json:"sessionId"`
			} `json:"observation"`
		} `json:"observers"`
	}
	if err := json.Unmarshal(stats.Data, &statsData); err != nil {
		t.Fatalf("decode session stats: %v", err)
	}
	alive := false
	for _, observer := range statsData.Observers {
		if observer.ObservationID != observationID {
			continue
		}
		if observer.Status != "alive" {
			t.Fatalf("observer status = %q (%+v)", observer.Status, observer)
		}
		if observer.Observation.Command != "traffic.wait" ||
			observer.Observation.SessionID != sessionID ||
			observer.Observation.Phase != "observing" {
			t.Fatalf("observer = %+v", observer.Observation)
		}
		alive = true
	}
	if !alive {
		t.Fatalf("session stats did not report the wait observer: %+v", statsData.Observers)
	}

	// ready 之后才触发动作（ADR 0019 R35）：这条请求是观察的唯一候选。
	client := proxyClient(t, proxyPort)
	response, err := client.Get(backend.URL + "/deliver")
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()

	end := stream.awaitEnd(t)
	if end["ok"] != true {
		t.Fatalf("end = %v, stderr=%s", end, stream.stderr.String())
	}
	if code := stream.exitCode(t); code != 0 {
		t.Fatalf("exit code = %d, stderr=%s", code, stream.stderr.String())
	}
	items := waitItems(t, stream.framesOfType("item"), "traffic")
	if len(items) != 1 {
		t.Fatalf("traffic items = %d (%v)", len(items), stream.frames)
	}
	traffic := items[0]["traffic"].(map[string]any)
	url := waitTrafficURL(t, items[0])
	if !strings.Contains(url, filterValue) || !strings.HasSuffix(url, "/deliver") {
		t.Fatalf("traffic url = %q", url)
	}
	if traffic["state"] != "complete" {
		t.Fatalf("traffic state = %v", traffic["state"])
	}
	if origin, ok := traffic["source"].(map[string]any); !ok || origin["observationId"] != observationID {
		t.Fatalf("traffic source = %v", traffic["source"])
	}
	observation, ok := items[0]["observation"].(map[string]any)
	if !ok || observation["selectionIndex"] != float64(0) ||
		observation["selectedByFilter"] != true ||
		observation["finalFilterResult"] != "true" {
		t.Fatalf("data.observation = %v", items[0]["observation"])
	}
	if _, nested := traffic["observation"]; nested {
		t.Fatalf("observation must be next to traffic, not inside it: %v", traffic)
	}
	// 显式选择 res.body 时交付内容必须带正文（R30：压缩/异步写入的正文在交付前已重读到）。
	responseProjection := traffic["selected"].(map[string]any)["response"].(map[string]any)
	body := responseProjection["body"].(map[string]any)
	if body["state"] != "available" {
		t.Fatalf("response body = %v", body)
	}
	if data, _ := body["data"].(string); !strings.Contains(data, `"ok":true`) {
		t.Fatalf("response body data = %q", data)
	}

	summaries := waitItems(t, stream.framesOfType("item"), "summary")
	if len(summaries) != 1 {
		t.Fatalf("summary items = %d", len(summaries))
	}
	summary := summaries[0]["summary"].(map[string]any)
	if summary["matched"] != true || summary["reason"] != "matched" ||
		summary["requestedCount"] != float64(1) || summary["matchedCount"] != float64(1) {
		t.Fatalf("summary = %v", summary)
	}
	if summary["source"].(map[string]any)["observationId"] != observationID {
		t.Fatalf("summary source = %v", summary["source"])
	}
	meta := end["meta"].(map[string]any)
	if meta["partial"] != false || meta["itemStreamComplete"] != true {
		t.Fatalf("end meta = %v", meta)
	}
}

// TestIntegrationTrafficWaitCountTwo 校验 `--count 2` 收两个不同目标后结束。
//
// 断言依据：COMMANDS §1.3（count 是 distinct 目标数）、§3.1（matchedCount 只算已交付终态）。
func TestIntegrationTrafficWaitCountTwo(t *testing.T) {
	requireProcessTable(t)
	requireWhistleInstallation(t)
	home, _ := integrationEnv(t)

	backend := waitBackend(t, func(writer http.ResponseWriter, request *http.Request) {
		_, _ = io.WriteString(writer, "count-two")
	})
	sessionID, proxyPort := startWaitSession(t, home)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	filterValue := strings.TrimPrefix(backend.URL, "http://")
	stream := startWaitCommand(t, ctx, sessionID, filterValue,
		"--count", "2", "--timeout", "60s", "--select", "summary")
	stream.awaitReady(t)

	client := proxyClient(t, proxyPort)
	for _, path := range []string{"/first", "/second"} {
		response, err := client.Get(backend.URL + path)
		if err != nil {
			t.Fatalf("proxy request %s: %v", path, err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}

	end := stream.awaitEnd(t)
	if end["ok"] != true {
		t.Fatalf("end = %v, stderr=%s", end, stream.stderr.String())
	}
	if code := stream.exitCode(t); code != 0 {
		t.Fatalf("exit code = %d, stderr=%s", code, stream.stderr.String())
	}
	items := waitItems(t, stream.framesOfType("item"), "traffic")
	if len(items) != 2 {
		t.Fatalf("traffic items = %d", len(items))
	}
	ids := map[string]bool{}
	for _, item := range items {
		traffic := item["traffic"].(map[string]any)
		id, _ := traffic["trafficId"].(string)
		if id == "" || ids[id] {
			t.Fatalf("trafficId = %q (duplicate=%v)", id, ids[id])
		}
		ids[id] = true
	}
	summary := waitItems(t, stream.framesOfType("item"), "summary")[0]["summary"].(map[string]any)
	if summary["matchedCount"] != float64(2) || summary["requestedCount"] != float64(2) {
		t.Fatalf("summary = %v", summary)
	}
}

// TestIntegrationTrafficWaitGzipBody 校验 gzip 响应的正文在交付时可见（R30）。
//
// 依据：契约 §15.4（压缩正文在 endTime 之后 4–54ms 才写入记录）与 ADR 0019 R30（50ms/500ms 有界
// 重读）；记录终态时正文缺失不能被当成永久丢失。
func TestIntegrationTrafficWaitGzipBody(t *testing.T) {
	requireProcessTable(t)
	requireWhistleInstallation(t)
	home, _ := integrationEnv(t)

	backend := waitBackend(t, func(writer http.ResponseWriter, request *http.Request) {
		payload := []byte(`{"gzip":true,"needle":"w2x-wait-gzip"}`)
		writer.Header().Set("content-type", "application/json")
		writer.Header().Set("content-encoding", "gzip")
		compressed := gzip.NewWriter(writer)
		_, _ = compressed.Write(payload)
		_ = compressed.Close()
	})
	sessionID, proxyPort := startWaitSession(t, home)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	filterValue := strings.TrimPrefix(backend.URL, "http://")
	stream := startWaitCommand(t, ctx, sessionID, filterValue,
		"--count", "1", "--timeout", "60s", "--select", "summary", "--select", "res.body")
	stream.awaitReady(t)

	client := proxyClient(t, proxyPort)
	response, err := client.Get(backend.URL + "/gzip")
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()

	if end := stream.awaitEnd(t); end["ok"] != true {
		t.Fatalf("end = %v, stderr=%s", end, stream.stderr.String())
	}
	if code := stream.exitCode(t); code != 0 {
		t.Fatalf("exit code = %d, stderr=%s", code, stream.stderr.String())
	}
	items := waitItems(t, stream.framesOfType("item"), "traffic")
	if len(items) != 1 {
		t.Fatalf("traffic items = %d", len(items))
	}
	traffic := items[0]["traffic"].(map[string]any)
	body := traffic["selected"].(map[string]any)["response"].(map[string]any)["body"].(map[string]any)
	if body["state"] != "available" {
		t.Fatalf("gzip response body = %v", body)
	}
	data, _ := body["data"].(string)
	if !strings.Contains(data, "w2x-wait-gzip") {
		t.Fatalf("gzip response body data = %q", data)
	}
	if traffic["completeness"].(map[string]any)["complete"] != true {
		t.Fatalf("traffic completeness = %v", traffic["completeness"])
	}
}

// TestIntegrationTrafficWaitTimeout 校验 timeout 是成功结束（exit 0）并给出 timeout summary。
//
// 依据：COMMANDS §1.3/§3.1（timeout 从 ready 起计时；正常 timeout 是 exit 0，matched=false）。
func TestIntegrationTrafficWaitTimeout(t *testing.T) {
	requireProcessTable(t)
	requireWhistleInstallation(t)
	home, _ := integrationEnv(t)
	sessionID, _ := startWaitSession(t, home)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	stream := startWaitCommand(t, ctx, sessionID, "integration-no-such-host.test",
		"--count", "1", "--timeout", "2s", "--select", "summary")
	stream.awaitReady(t)

	end := stream.awaitEnd(t)
	if end["ok"] != true {
		t.Fatalf("timeout end = %v, stderr=%s", end, stream.stderr.String())
	}
	if code := stream.exitCode(t); code != 0 {
		t.Fatalf("exit code = %d, stderr=%s", code, stream.stderr.String())
	}
	summary := waitItems(t, stream.framesOfType("item"), "summary")[0]["summary"].(map[string]any)
	if summary["matched"] != false || summary["reason"] != "timeout" ||
		summary["matchedCount"] != float64(0) {
		t.Fatalf("summary = %v", summary)
	}
	if summary["waitedMs"].(float64) < 2000 {
		t.Fatalf("waitedMs = %v", summary["waitedMs"])
	}
}

// TestIntegrationTrafficWaitReportsSessionStop 校验观察期间 Session 被 stop 时以
// SESSION_NOT_RUNNING 失败（ADR 0019 R29），并清理观察者状态文件（R33）。
func TestIntegrationTrafficWaitReportsSessionStop(t *testing.T) {
	requireProcessTable(t)
	requireWhistleInstallation(t)
	home, _ := integrationEnv(t)
	sessionID, _ := startWaitSession(t, home)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	stream := startWaitCommand(t, ctx, sessionID, "integration-no-such-host.test",
		"--count", "1", "--timeout", "120s", "--select", "summary")
	ready := stream.awaitReady(t)
	observationID, _ := ready["observationId"].(string)
	if observationID == "" {
		t.Fatalf("ready = %v", ready)
	}

	if code, stdout, stderr := runIntegration(ctx, t, integrationSpec(), func() string { return sessionID },
		"session", "stop", sessionID); code != 0 {
		t.Fatalf("session stop exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}

	end := stream.awaitEnd(t)
	if end["ok"] != false {
		t.Fatalf("end = %v", end)
	}
	code, _ := end["error"].(map[string]any)["code"].(string)
	if code != session.CodeNotRunning {
		t.Fatalf("failed end code = %s", code)
	}
	if exitCode := stream.exitCode(t); exitCode != protocol.ExitFailure {
		t.Fatalf("exit code = %d", exitCode)
	}
	meta := end["meta"].(map[string]any)
	if meta["itemStreamComplete"] != false {
		t.Fatalf("end meta = %v", meta)
	}
	// R33：正常结束、取消、失败都删除状态文件；目录本身保留到 session kill。
	stateFile := filepath.Join(home, ".w2x", "go-v1", "runtime", "observers", sessionID, observationID+".json")
	if _, err := os.Stat(stateFile); !os.IsNotExist(err) {
		t.Fatalf("observer state file still exists after the failure: %v", err)
	}
}
