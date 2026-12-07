//go:build integration && unix

// 本文件是观察入口的真实 Whistle 集成用例，只在显式 `go test -tags integration` 且 Unix-like 平台
// 编译：托管 Whistle 的 ownership proof 与 stop 依赖平台进程数据与进程组。
//
// 边界：
//   - Session 用真实命令建立（`session new`），收尾走生产的 `session kill`/`session stop`；不写真实
//     `~/.w2x`/`~/.WhistleAppData`（HOME 与 WHISTLE_PATH 都指向临时目录），不改系统代理与证书。
//   - 只通过 Whistle 代理访问本机临时 backend，不访问外网。
//   - 断言依据：契约 docs/contracts/whistle-2.10.9-get-data.md §15.11（观察读取的请求形状与
//     终态/正文约束）、§15.7/§15.9（源实例身份与换代），以及 ADR 0019 R29（观察期间 Session 被
//     stop/kill/重启以失败结束）。
package wait_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"w2x/internal/app/configdeps"
	"w2x/internal/app/trafficdeps"
	"w2x/internal/cli"
	sessioncmd "w2x/internal/commands/session"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/testutil/processenv"
	"w2x/internal/traffic/filter"
	"w2x/internal/traffic/observe"
	"w2x/internal/traffic/wait"
)

// requireProcessTable 在真实平台身份数据不可读时跳过；darwin 不再要求能执行 ps。
// 独立预检通过后，生产身份或 topology 的失败仍按缺陷报错，不能据此 skip。
func requireProcessTable(t *testing.T) {
	t.Helper()
	if err := processenv.IdentityError(); err != nil {
		t.Skipf("platform process identity unavailable: %v", err)
	}
}

// requireWhistle 在临时 HOME/WHISTLE_PATH 下确认有可用 Whistle 2.10.9 安装。
func requireWhistle(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("w2"); err != nil {
		t.Skipf("integration: PATH 上没有 w2: %v", err)
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skipf("integration: 找不到 node: %v", err)
	}
}

// isolateEnv 把 HOME/WHISTLE_PATH 指向临时目录，并为安装解析准备 PATH。
func isolateEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	whistlePath := filepath.Join(t.TempDir(), "whistle-data")
	if err := os.MkdirAll(whistlePath, 0o700); err != nil {
		t.Fatalf("mkdir whistle data: %v", err)
	}
	t.Setenv("WHISTLE_PATH", whistlePath)
	if node := os.Getenv("W2X_TEST_NODE"); node != "" {
		t.Setenv("PATH", filepath.Dir(node)+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	if cli := os.Getenv("W2X_TEST_WHISTLE_CLI"); cli != "" {
		binDir := t.TempDir()
		if err := os.Symlink(cli, filepath.Join(binDir, "w2")); err != nil {
			t.Fatalf("symlink w2: %v", err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
}

// runCLI 在进程内跑真实命令树（只注册 session 命令组：本用例的观察入口是直接调用的）。
func runCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr strings.Builder
	code := cli.Run(context.Background(), cli.Env{
		Stdin:     strings.NewReader(""),
		Stdout:    &stdout,
		Stderr:    &stderr,
		LookupEnv: os.LookupEnv,
	}, args, cli.Spec{
		Modules: sessioncmd.Modules(sessioncmd.DefaultDeps()),
		Groups:  []cli.Group{sessioncmd.Group()},
	})
	return code, stdout.String(), stderr.String()
}

// sessionEnvelope 是 `session new` 的 JSON envelope 中本用例需要的字段。
type sessionEnvelope struct {
	OK   bool `json:"ok"`
	Data struct {
		Session struct {
			Session struct {
				ID        string `json:"id"`
				Name      string `json:"name"`
				Lifecycle string `json:"lifecycle"`
			} `json:"session"`
			Durable struct {
				CurrentRun struct {
					Port int `json:"port"`
				} `json:"currentRun"`
			} `json:"durable"`
		} `json:"session"`
	} `json:"data"`
}

// startSession 用真实 `session new` 建一个托管 Session，并注册不留进程的收尾。
func startSession(t *testing.T) (sessionID string, proxyPort int) {
	t.Helper()
	name := fmt.Sprintf("it-wait-%x", time.Now().UnixNano()&0xffffff)
	code, stdout, stderr := runCLI(t, "session", "new", name, "--no-global-plugins", "--no-default-profile")
	if code != 0 {
		t.Fatalf("session new exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	var envelope sessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
		t.Fatalf("decode session new output: %v (%s)", err, stdout)
	}
	sessionID = envelope.Data.Session.Session.ID
	proxyPort = envelope.Data.Session.Durable.CurrentRun.Port
	if !session.ValidSessionID(sessionID) || proxyPort <= 0 {
		t.Fatalf("unexpected session new output: %s", stdout)
	}
	t.Setenv(session.EnvSession, sessionID)
	registerCleanup(t, sessionID)
	return sessionID, proxyPort
}

// registerCleanup 保证用例失败也不会留下托管 Whistle。
//
// 只走生产的 `session kill`/`session stop`：它们包含 ownership proof 与 storage/state 清理。禁止
// pkill/killall 或按命令行匹配，以免误杀用户自己的 Whistle。
func registerCleanup(t *testing.T, sessionID string) {
	t.Helper()
	t.Cleanup(func() {
		// state 已经消失说明 Session 已被 kill 或从未提交：没有可证明归属的进程需要清理，不能为了
		// “再 kill 一次”而制造一条失败。
		shared, err := configdeps.NewShared(context.Background(), os.Getenv("HOME"))
		if err != nil {
			t.Errorf("cleanup: configdeps.NewShared: %v", err)
			return
		}
		state, readErr := shared.Repository.ReadState(sessionID)
		if readErr != nil {
			t.Errorf("cleanup: ReadState(%s): %v", sessionID, readErr)
			return
		}
		if state == nil {
			return
		}
		code, stdout, stderr := runCLI(t, "session", "kill", sessionID, "--force")
		if code == 0 {
			return
		}
		t.Logf("cleanup: session kill %s exit=%d: %s %s", sessionID, code, stderr, stdout)
		code, stdout, stderr = runCLI(t, "session", "stop", sessionID)
		if code != 0 {
			t.Errorf("cleanup: session stop %s exit=%d: %s %s", sessionID, code, stderr, stdout)
		}
	})
}

// newBackend 是经代理访问的本机 backend。
//
// 先自己绑定 loopback：沙箱禁止绑定时按规则跳过，而不是让 httptest panic 成一条无法解释的失败。
func newBackend(t *testing.T) *httptest.Server {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("loopback bind is not permitted: %v", err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("content-type", "application/json")
		_, _ = writer.Write([]byte(`{"ok":true}`))
	}))
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	return server
}

// proxyGet 经 Whistle 代理访问 backend（不使用环境里的代理设置）。
func proxyGet(t *testing.T, proxyPort int, target string) {
	t.Helper()
	transport := &http.Transport{
		Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: "127.0.0.1:" + strconv.Itoa(proxyPort)}),
	}
	client := &http.Client{Transport: transport, Timeout: 20 * time.Second}
	response, err := client.Get(target)
	if err != nil {
		t.Fatalf("GET %s via proxy %d: %v", target, proxyPort, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("backend status = %d", response.StatusCode)
	}
}

// waitEntry 用生产装配构造观察入口（HOME/W2X_SESSION 已在 isolateEnv/startSession 里准备好）。
func waitEntry(t *testing.T) *wait.Entry {
	t.Helper()
	entry, err := trafficdeps.WaitEntry(context.Background())
	if err != nil {
		t.Fatalf("trafficdeps.WaitEntry: %v", err)
	}
	return entry
}

// compileFilter 编译观察用的过滤式。
func compileFilter(t *testing.T, expression string) *filter.Filter {
	t.Helper()
	compiled, err := filter.Compile(expression, filter.Options{})
	if err != nil {
		t.Fatalf("filter.Compile(%q): %v", expression, err)
	}
	return compiled
}

// fastLimits 缩短轮询节奏，让集成用例在秒级收敛。
func fastLimits() observe.Limits {
	return observe.Limits{
		IdlePollInterval:       200 * time.Millisecond,
		CandidateCheckInterval: time.Second,
	}
}

// sink 收集观察事件。
type sink struct {
	events []observe.Event
}

// emit 实现 Run 的事件回调。
func (s *sink) emit(event observe.Event) error {
	s.events = append(s.events, event)
	return nil
}

// failure 返回失败事件的错误。
func (s *sink) failure() *protocol.Error {
	for _, event := range s.events {
		if event.Kind == observe.EventFailure {
			return event.Failure
		}
	}
	return nil
}

// summary 返回成功事件。
func (s *sink) summary() *observe.Summary {
	for _, event := range s.events {
		if event.Kind == observe.EventSummary {
			return event.Summary
		}
	}
	return nil
}

// items 返回已交付的 item。
func (s *sink) items() []*observe.Item {
	items := make([]*observe.Item, 0, len(s.events))
	for _, event := range s.events {
		if event.Kind == observe.EventItem && event.Item != nil {
			items = append(items, event.Item)
		}
	}
	return items
}

// TestIntegrationWaitDeliversProxiedRequest 覆盖准备 → 经代理发请求 → 循环交付的真实闭环。
func TestIntegrationWaitDeliversProxiedRequest(t *testing.T) {
	requireProcessTable(t)
	requireWhistle(t)
	isolateEnv(t)
	backend := newBackend(t)
	_, proxyPort := startSession(t)

	entry := waitEntry(t)
	// 过滤式用 backend 的 host:port：起点之后的其它流量（例如代理自身的探测）不会被误认成目标。
	filterValue := strings.TrimPrefix(backend.URL, "http://")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	observation, err := entry.Prepare(ctx, wait.Options{
		Filter:  compileFilter(t, filterValue),
		Count:   1,
		Timeout: 60 * time.Second,
		Limits:  fastLimits(),
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer observation.Close()
	ready := observation.Ready()
	if ready.Mode != wait.ModeTraffic || ready.ObservationID == "" {
		t.Fatalf("ready = %+v", ready)
	}
	if ready.BoundaryKind != observe.BoundaryEndID && ready.BoundaryKind != observe.BoundaryEmpty {
		t.Fatalf("boundaryKind = %s", ready.BoundaryKind)
	}
	if ready.SessionID == "" || ready.SourceEpoch == "" {
		t.Fatalf("ready = %+v", ready)
	}

	// ready 之后才触发业务请求：观察只看起点之后的新请求（ADR 0019 R35）。
	proxyGet(t, proxyPort, backend.URL+"/deliver")

	captured := &sink{}
	if err := observation.Run(ctx, captured.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	summary := captured.summary()
	if summary == nil {
		t.Fatalf("events = %+v, failure = %+v", captured.events, captured.failure())
	}
	if !summary.Matched || summary.MatchedCount != 1 {
		t.Fatalf("summary = %+v", summary)
	}
	items := captured.items()
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	if !strings.Contains(items[0].Capture.TrafficID, "-") {
		t.Fatalf("trafficId = %q", items[0].Capture.TrafficID)
	}
	if items[0].Capture.URL == nil || !strings.Contains(*items[0].Capture.URL, filterValue) {
		t.Fatalf("item url = %v, want %s", items[0].Capture.URL, filterValue)
	}
	if summary.Source.ObservationID != ready.ObservationID {
		t.Fatalf("summary source observationId = %q, want %q", summary.Source.ObservationID, ready.ObservationID)
	}
}

// TestIntegrationWaitReportsSessionStop 覆盖观察期间被 `session stop` 结束（ADR 0019 R29）。
//
// stop 的每个阶段（stopping/stopped）都按同一个 `SESSION_NOT_RUNNING` 收尾，因此不需要精确控制
// stop 与轮询的相对时序。
func TestIntegrationWaitReportsSessionStop(t *testing.T) {
	requireProcessTable(t)
	requireWhistle(t)
	isolateEnv(t)
	sessionID, _ := startSession(t)

	entry := waitEntry(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	observation, err := entry.Prepare(ctx, wait.Options{
		Filter:  compileFilter(t, "integration-no-such-host.test"),
		Count:   1,
		Timeout: 60 * time.Second,
		Limits:  fastLimits(),
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer observation.Close()

	captured := &sink{}
	done := make(chan error, 1)
	go func() { done <- observation.Run(ctx, captured.emit) }()
	// 让观察先真正进入轮询，再停 Session。
	time.Sleep(500 * time.Millisecond)
	if code, stdout, stderr := runCLI(t, "session", "stop", sessionID); code != 0 {
		cancel()
		t.Fatalf("session stop exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(60 * time.Second):
		cancel()
		t.Fatal("Run did not finish after the session was stopped")
	}
	failure := captured.failure()
	if failure == nil || failure.Code != session.CodeNotRunning {
		t.Fatalf("failure = %+v, want %s", failure, session.CodeNotRunning)
	}
}

// TestIntegrationWaitReportsSessionKilled 覆盖观察期间 Session 被永久删除（ADR 0019 R29）。
//
// kill 在准备完成之后、观察轮询之前完成，因此第一轮检测看到的必然是“state 已消失 + 已完成回执”，
// 结果是确定的 `SESSION_ALREADY_KILLED`；轮询与 kill 交错时的中间态（killing）由单测逐条固定。
func TestIntegrationWaitReportsSessionKilled(t *testing.T) {
	requireProcessTable(t)
	requireWhistle(t)
	isolateEnv(t)
	sessionID, _ := startSession(t)

	entry := waitEntry(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	observation, err := entry.Prepare(ctx, wait.Options{
		Filter:  compileFilter(t, "integration-no-such-host.test"),
		Count:   1,
		Timeout: 60 * time.Second,
		Limits:  fastLimits(),
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer observation.Close()
	if code, stdout, stderr := runCLI(t, "session", "kill", sessionID, "--force"); code != 0 {
		t.Fatalf("session kill exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	// kill 完成后 durable state 必须已经删除（否则后面的断言就不是“state 消失”这条路径）。
	shared, err := configdeps.NewShared(context.Background(), os.Getenv("HOME"))
	if err != nil {
		t.Fatalf("configdeps.NewShared: %v", err)
	}
	if state, readErr := shared.Repository.ReadState(sessionID); readErr != nil || state != nil {
		t.Fatalf("state after kill = %v, %v; want nil, nil", state, readErr)
	}

	captured := &sink{}
	if err := observation.Run(ctx, captured.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	failure := captured.failure()
	if failure == nil || failure.Code != session.CodeAlreadyKilled {
		t.Fatalf("failure = %+v, want %s", failure, session.CodeAlreadyKilled)
	}
	if failure.Details["sessionId"] != sessionID {
		t.Fatalf("failure details = %v", failure.Details)
	}
}
