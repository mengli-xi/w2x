//go:build integration

package traffic

// 本文件在真实 Whistle 2.10.9 上验证 `traffic search` 与 `traffic detail` 的完整链路。
//
// 两个用例都**必须**用真实 `session new` 起 Session：目标解析、running 准入、健康探测、get-data
// 客户端与规范化都由生产装配提供，用夹具伪造 Session state 会跳过被验证的整条链路。隔离边界仍是临时
// HOME / 临时 WHISTLE_PATH / 本地 fixture，不写真实 `~/.w2x` 或 `~/.WhistleAppData`，不改设备代理或
// 证书；结束通过 `session kill`（proc 的 stop 路径）清理，从不按命令行模式杀进程。

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"w2x/internal/cli"
	recordcmd "w2x/internal/commands/record"
	rulescmd "w2x/internal/commands/rules"
	sessioncmd "w2x/internal/commands/session"
	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/lifecycle"
	"w2x/internal/session/provision"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/testutil/processenv"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/source"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/getdata"
	"w2x/internal/whistle/install"
	"w2x/internal/whistle/proc"
)

// requireProcessTable 在真实平台身份数据不可读时跳过；darwin 不再要求能执行 ps。
// 独立预检通过后，生产身份或 topology 的失败仍按缺陷报错，不能据此 skip。
func requireProcessTable(t *testing.T) {
	t.Helper()
	if err := processenv.IdentityError(); err != nil {
		t.Skipf("platform process identity unavailable: %v", err)
	}
}

// requireWhistleInstallation 在 PATH 上找不到 w2/node 时跳过。
//
// 集成用例只用本机已有的 Whistle，不下载或安装任何运行时。
func requireWhistleInstallation(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("w2"); err != nil {
		t.Skipf("integration: PATH 上没有 w2，跳过真实 Whistle 集成用例: %v", err)
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skipf("integration: 找不到 node，无法启动 w2: %v", err)
	}
}

// integrationEnv 准备一次真实环境：临时 HOME、临时 WHISTLE_PATH。
func integrationEnv(t *testing.T) (home, whistlePath string) {
	t.Helper()
	home = t.TempDir()
	whistlePath = filepath.Join(t.TempDir(), "whistle-data")
	if err := os.MkdirAll(whistlePath, 0o700); err != nil {
		t.Fatalf("mkdir whistle data: %v", err)
	}
	if node := os.Getenv("W2X_TEST_NODE"); node != "" {
		t.Setenv("PATH", filepath.Dir(node)+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	t.Setenv("HOME", home)
	t.Setenv("WHISTLE_PATH", whistlePath)
	return home, whistlePath
}

// integrationSpec 用生产装配组装命令树。
//
// session/rules/record/traffic 共用同一份 Modules 定义，因此这里不会漏注册某个 leaf，也不会用测试专用的
// 依赖替换 traffic 的准入链。
func integrationSpec() cli.Spec {
	return cli.Spec{
		Modules: append(
			append(
				append(
					sessioncmd.Modules(sessioncmd.DefaultDeps()),
					rulescmd.Modules(rulescmd.DefaultDeps())...,
				),
				recordcmd.Modules(recordcmd.DefaultDeps())...,
			),
			Modules(DefaultDeps())...,
		),
		Groups: []cli.Group{sessioncmd.Group(), rulescmd.Group(), recordcmd.Group(), Group()},
	}
}

// runIntegration 执行一次 CLI 调用，`W2X_SESSION` 由闭包提供。
func runIntegration(
	ctx context.Context,
	t *testing.T,
	spec cli.Spec,
	sessionID func() string,
	args ...string,
) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	lookup := func(key string) (string, bool) {
		if key == session.EnvSession {
			if id := sessionID(); id != "" {
				return id, true
			}
			return "", false
		}
		return os.LookupEnv(key)
	}
	code := cli.Run(ctx, cli.Env{
		Stdin: strings.NewReader(""), Stdout: &stdout, Stderr: &stderr, LookupEnv: lookup,
	}, args, spec)
	return code, stdout.String(), stderr.String()
}

// envelope 是普通命令的 JSON envelope。
type envelope struct {
	OK       bool                `json:"ok"`
	Command  protocol.Descriptor `json:"command"`
	Data     json.RawMessage     `json:"data"`
	Error    *protocol.Error     `json:"error"`
	Warnings []protocol.Warning  `json:"warnings"`
	Hints    []protocol.Hint     `json:"hints"`
}

// decodeEnvelope 解析 envelope。
func decodeEnvelope(t *testing.T, raw string) envelope {
	t.Helper()
	var value envelope
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatalf("decode envelope: %v (%s)", err, raw)
	}
	return value
}

// must 执行一次 CLI 并要求成功。
func must(t *testing.T, ctx context.Context, spec cli.Spec, sessionID func() string, args ...string) envelope {
	t.Helper()
	code, stdout, stderr := runIntegration(ctx, t, spec, sessionID, args...)
	if code != 0 {
		t.Fatalf("%v exit=%d stderr=%s stdout=%s", args, code, stderr, stdout)
	}
	return decodeEnvelope(t, stdout)
}

// sessionData 是 `session new` 的 data 投影。
type sessionData struct {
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
}

// searchItem 是 search 的 traffic stream item 投影。
type searchItem struct {
	ItemType string `json:"itemType"`
	Traffic  struct {
		TrafficID    string `json:"trafficId"`
		State        string `json:"state"`
		Completeness struct {
			Complete bool     `json:"complete"`
			Reasons  []string `json:"reasons"`
		} `json:"completeness"`
		Selected struct {
			Summary *struct {
				Method    *string `json:"method"`
				URL       *string `json:"url"`
				Status    *int    `json:"status"`
				StartedAt string  `json:"startedAt"`
			} `json:"summary"`
		} `json:"selected"`
	} `json:"traffic"`
}

// searchSummaryDTO 是 search 的 summary item 投影。
type searchSummaryDTO struct {
	ScannedCount  int  `json:"scannedCount"`
	MatchedCount  int  `json:"matchedCount"`
	ReturnedCount int  `json:"returnedCount"`
	Truncated     bool `json:"truncated"`
	Pushdown      struct {
		Applied bool    `json:"applied"`
		Field   *string `json:"field"`
		URL     *string `json:"url"`
		Reason  *string `json:"reason"`
	} `json:"pushdown"`
	ReadBytes int64 `json:"readBytes"`
	Source    struct {
		Kind          string `json:"kind"`
		SessionID     string `json:"sessionId"`
		SourceEpoch   string `json:"sourceEpoch"`
		ReadStartedAt string `json:"readStartedAt"`
		ReadEndedAt   string `json:"readEndedAt"`
		Coverage      struct {
			Scope       string   `json:"scope"`
			Continuity  string   `json:"continuity"`
			ReasonCodes []string `json:"reasonCodes"`
		} `json:"coverage"`
	} `json:"source"`
	Completeness struct {
		Complete bool     `json:"complete"`
		Reasons  []string `json:"reasons"`
	} `json:"completeness"`
}

// searchOutput 是 search 的一次输出。
type searchOutput struct {
	traffic []searchItem
	summary searchSummaryDTO
}

// search 执行一次 `traffic search` 并要求成功，返回解析后的 items 与 summary。
func search(t *testing.T, ctx context.Context, spec cli.Spec, sessionID func() string, args ...string) searchOutput {
	t.Helper()
	result := must(t, ctx, spec, sessionID, append([]string{"traffic", "search"}, args...)...)
	if result.Command.ID != "traffic.search" || result.Command.DataVersion != 2 {
		t.Fatalf("envelope = %+v", result)
	}
	var raw []json.RawMessage
	if err := json.Unmarshal(result.Data, &raw); err != nil {
		t.Fatalf("decode data: %v (%s)", err, result.Data)
	}
	if len(raw) == 0 {
		t.Fatalf("search returned no items: %s", result.Data)
	}
	var items searchOutput
	for index, entry := range raw {
		var probe struct {
			ItemType string `json:"itemType"`
		}
		if err := json.Unmarshal(entry, &probe); err != nil {
			t.Fatalf("decode item %d: %v", index, err)
		}
		switch probe.ItemType {
		case "traffic":
			var item searchItem
			if err := json.Unmarshal(entry, &item); err != nil {
				t.Fatalf("decode traffic item: %v", err)
			}
			items.traffic = append(items.traffic, item)
		case "summary":
			if index != len(raw)-1 {
				t.Fatalf("summary item is not last: index %d of %d", index, len(raw))
			}
			var wrapper struct {
				Summary searchSummaryDTO `json:"summary"`
			}
			if err := json.Unmarshal(entry, &wrapper); err != nil {
				t.Fatalf("decode summary: %v", err)
			}
			items.summary = wrapper.Summary
		default:
			t.Fatalf("unexpected item type %q", probe.ItemType)
		}
	}
	return items
}

// urls 返回 traffic items 的 URL。
func (s searchOutput) urls(t *testing.T) []string {
	t.Helper()
	out := make([]string, 0, len(s.traffic))
	for _, item := range s.traffic {
		if item.Traffic.Selected.Summary == nil || item.Traffic.Selected.Summary.URL == nil {
			t.Fatalf("traffic item %s has no url projection", item.Traffic.TrafficID)
		}
		out = append(out, *item.Traffic.Selected.Summary.URL)
	}
	return out
}

// ids 返回 traffic items 的 trafficId。
func (s searchOutput) ids() []string {
	out := make([]string, 0, len(s.traffic))
	for _, item := range s.traffic {
		out = append(out, item.Traffic.TrafficID)
	}
	return out
}

// find 返回 URL 包含 needle 的第一条 item。
func (s searchOutput) find(needle string) *searchItem {
	for index := range s.traffic {
		summary := s.traffic[index].Traffic.Selected.Summary
		if summary != nil && summary.URL != nil && strings.Contains(*summary.URL, needle) {
			return &s.traffic[index]
		}
	}
	return nil
}

// detailItem 是 detail data 的可断言字段集合。
type detailItem struct {
	TrafficID    string `json:"trafficId"`
	State        string `json:"state"`
	Completeness struct {
		Complete bool     `json:"complete"`
		Reasons  []string `json:"reasons"`
	} `json:"completeness"`
	Selected struct {
		Summary *struct {
			Method *string `json:"method"`
			URL    *string `json:"url"`
			Status *int    `json:"status"`
		} `json:"summary"`
		Timing  json.RawMessage `json:"timing"`
		Request *struct {
			Headers json.RawMessage `json:"headers"`
			Body    json.RawMessage `json:"body"`
		} `json:"request"`
		Response *struct {
			Headers json.RawMessage `json:"headers"`
			Body    json.RawMessage `json:"body"`
		} `json:"response"`
		MatchedRules []matchedRule `json:"matchedRules"`
	} `json:"selected"`
}

// bodyProjection 是正文投影的可断言字段集合。
type bodyProjection struct {
	State       string  `json:"state"`
	Encoding    *string `json:"encoding"`
	Data        *string `json:"data"`
	StoredBytes int     `json:"storedBytes"`
	TotalBytes  *int    `json:"totalBytes"`
}

// detail 执行一次 detail 并要求成功。
func detail(t *testing.T, ctx context.Context, spec cli.Spec, sessionID func() string,
	args ...string,
) detailItem {
	t.Helper()
	result := must(t, ctx, spec, sessionID, append([]string{"traffic", "detail"}, args...)...)
	var item detailItem
	if err := json.Unmarshal(result.Data, &item); err != nil {
		t.Fatalf("decode detail: %v (%s)", err, result.Data)
	}
	return item
}

// matchedRule 是 matchedRules 的可断言投影。
type matchedRule struct {
	Operator string  `json:"operator"`
	Scope    string  `json:"scope"`
	Pattern  *string `json:"pattern"`
	Raw      *string `json:"raw"`
}

// findMatchedRule 返回第一条指定作用域与 operator 的命中规则。
//
// Whistle 会把 `* enable://intercept` 这类全局基线也放进 rules，所以不能假设命中集合只有一条。
func findMatchedRule(rules []matchedRule, scope, operator string) *matchedRule {
	for i := range rules {
		if rules[i].Scope == scope && rules[i].Operator == operator {
			return &rules[i]
		}
	}
	return nil
}

// proxyClient 返回走 Session 代理的 Go 客户端。
//
// 需要读取响应正文或容忍连接中断时用它；只需要表现代理状态码的用例用 curl（proxyRequest），因为
// curl 更接近设备侧真实客户端的行为。
func proxyClient(t *testing.T, port int) *http.Client {
	t.Helper()
	proxyURL, err := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("parse proxy url: %v", err)
	}
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: 30 * time.Second}
}

// proxyRequest 走代理请求一次，返回 curl 的 stdout。
func proxyRequest(t *testing.T, port int, args ...string) string {
	t.Helper()
	proxyURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	commandArgs := append([]string{"-sS", "--max-time", "20", "-x", proxyURL, "--noproxy", ""}, args...)
	command := exec.CommandContext(ctx, "curl", commandArgs...)
	command.Env = append(os.Environ(), "NO_PROXY=", "no_proxy=")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("curl via proxy failed: %v (%s)", err, output)
	}
	return string(output)
}

// discoverTrafficID 用真实 get-data 发现某次请求的 traffic-id。
//
// detail 需要 opaque ID，而 `traffic search` 的集成断言用的是另一条路径。这里只做“取得 ID”这一步：
// 仍通过真实控制 API 与真实 Whistle 缓存，不伪造任何 Session state 或 capture 文件。Whistle 异步写入
// 记录，因此有界重试。
func discoverTrafficID(t *testing.T, ctx context.Context, client *getdata.Client, wantURL string) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		request, err := getdata.NewDiscoverRequest(getdata.InitialCursor, getdata.MaxDiscoverCount,
			&getdata.Filter{URL: wantURL})
		if err != nil {
			t.Fatalf("NewDiscoverRequest: %v", err)
		}
		response, err := client.Do(ctx, request)
		if err != nil {
			t.Fatalf("discover %s: %v", wantURL, err)
		}
		for _, id := range response.NewIDs {
			record, ok := response.Records[id]
			if !ok {
				continue
			}
			if url, ok := record.URL.Text(); ok && url == wantURL {
				return id
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("traffic %s was not discovered", wantURL)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestIntegrationTrafficSearch 在真实 Whistle 2.10.9 上验证 search 的完整闭环：
// 无过滤全量扫描的倒序输出、下推后 scannedCount 变小但结果相同、`resB:` 正则命中、
// 中断请求不导致失败，以及 Session 停止后的准入错误。
func TestIntegrationTrafficSearch(t *testing.T) {
	requireProcessTable(t)
	requireWhistleInstallation(t)
	home, _ := integrationEnv(t)

	backend := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if strings.HasSuffix(request.URL.Path, "/w2x-t-aborted") {
			// 上游中途断开：先写响应头和一小段正文（声明 8192 字节），随后直接关连接。Whistle 2.10.9
			// 对这种中断写 reqError:true 与 req.body:"aborted"（契约 §8）；连接被拒则不会，Whistle 只记一条
			// 它自己回的 502，规范化后是 complete。
			hijacker, ok := response.(http.Hijacker)
			if !ok {
				return
			}
			conn, buffered, err := hijacker.Hijack()
			if err != nil {
				return
			}
			_, _ = buffered.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 8192\r\n\r\nupstream-partial")
			_ = buffered.Flush()
			_ = conn.Close()
			return
		}
		status := http.StatusOK
		if strings.HasSuffix(request.URL.Path, "/three") {
			status = http.StatusServiceUnavailable
		}
		response.Header().Set("content-type", "text/plain")
		response.WriteHeader(status)
		// 正文回显路径与方法，让 `resB:` 正则有稳定的匹配对象（同时验证不同方法）。
		_, _ = io.WriteString(response, "path="+request.URL.Path+" method="+request.Method)
	}))
	defer backend.Close()

	name := fmt.Sprintf("it-search-%x", time.Now().UnixNano()&0xffffff)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	sessionID := ""
	spec := integrationSpec()
	lookup := func() string { return sessionID }

	created := must(t, ctx, spec, lookup, "session", "new", name, "--no-global-plugins", "--no-default-profile")
	var createdData sessionData
	if err := json.Unmarshal(created.Data, &createdData); err != nil {
		t.Fatalf("decode session new: %v", err)
	}
	sessionID = createdData.Session.Session.ID
	port := createdData.Session.Durable.CurrentRun.Port
	if sessionID == "" || port <= 0 {
		t.Fatalf("session new data = %+v", createdData)
	}
	registerSessionCleanup(t, home, sessionID)

	// 经代理发三条正常请求（不同路径/方法/状态码）与一条必然失败的中断请求。
	client := proxyClient(t, port)
	send := func(method, target string) {
		t.Helper()
		request, err := http.NewRequest(method, target, nil)
		if err != nil {
			t.Fatalf("new request %s %s: %v", method, target, err)
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("proxy request %s %s: %v", method, target, err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	send(http.MethodGet, backend.URL+"/w2x-t-alpha/one")
	send(http.MethodPost, backend.URL+"/w2x-t-beta/two")
	send(http.MethodGet, backend.URL+"/w2x-t-alpha/three")
	// 上游中途断开：Whistle 记录一条 reqError 的中断请求，客户端侧读失败是预期事实。
	if response, err := client.Get(backend.URL + "/w2x-t-aborted"); err == nil {
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}

	// 全量扫描：Whistle 的写入是同步的，但仍以“四条都在”为可见条件做有界轮询，避免把写入竞态
	// 当成断言失败。轮询只检查同一个可观察事实，不是固定 sleep。
	expected := []string{"/w2x-t-alpha/one", "/w2x-t-beta/two", "/w2x-t-alpha/three", "/w2x-t-aborted"}
	deadline := time.Now().Add(30 * time.Second)
	var plain searchOutput
	for {
		plain = search(t, ctx, spec, lookup, "--limit", "10")
		missing := false
		for _, needle := range expected {
			if plain.find(needle) == nil {
				missing = true
				break
			}
		}
		if !missing || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	for _, needle := range expected {
		if plain.find(needle) == nil {
			t.Fatalf("missing %s in %v", needle, plain.urls(t))
		}
	}
	if plain.summary.MatchedCount != plain.summary.ScannedCount ||
		plain.summary.ReturnedCount != len(plain.traffic) {
		t.Fatalf("plain summary = %+v (items %d)", plain.summary, len(plain.traffic))
	}
	if plain.summary.ScannedCount < len(expected) {
		t.Fatalf("scannedCount = %d", plain.summary.ScannedCount)
	}
	if plain.summary.Truncated {
		t.Fatalf("plain summary truncated = %v", plain.summary)
	}
	if plain.summary.Pushdown.Applied {
		t.Fatalf("plain summary pushdown = %+v", plain.summary.Pushdown)
	}
	if plain.summary.ReadBytes <= 0 {
		t.Fatalf("readBytes = %d", plain.summary.ReadBytes)
	}
	if plain.summary.Source.Kind != "whistle-cache" || plain.summary.Source.SessionID != sessionID ||
		plain.summary.Source.SourceEpoch == "" {
		t.Fatalf("source = %+v", plain.summary.Source)
	}
	if plain.summary.Source.Coverage.Scope != "retained-cache" ||
		plain.summary.Source.Coverage.Continuity == "" {
		t.Fatalf("coverage = %+v", plain.summary.Source.Coverage)
	}
	// 排序：startedAt DESC，时间相同按 trafficId 字典序降序。
	for index := 1; index < len(plain.traffic); index++ {
		previous := plain.traffic[index-1].Traffic
		current := plain.traffic[index].Traffic
		previousStarted := previous.Selected.Summary.StartedAt
		currentStarted := current.Selected.Summary.StartedAt
		if previousStarted < currentStarted {
			t.Fatalf("items are not ordered by startedAt DESC: %v", plain.urls(t))
		}
		if previousStarted == currentStarted && previous.TrafficID < current.TrafficID {
			t.Fatalf("items with equal startedAt are not ordered by trafficId DESC: %v", plain.ids())
		}
	}
	if item := plain.find("/w2x-t-alpha/one"); item.Traffic.Selected.Summary.Method == nil ||
		*item.Traffic.Selected.Summary.Method != "GET" ||
		item.Traffic.Selected.Summary.Status == nil || *item.Traffic.Selected.Summary.Status != 200 {
		t.Fatalf("alpha/one item = %+v", item.Traffic.Selected.Summary)
	}
	if item := plain.find("/w2x-t-beta/two"); item.Traffic.Selected.Summary.Method == nil ||
		*item.Traffic.Selected.Summary.Method != "POST" {
		t.Fatalf("beta/two item = %+v", item.Traffic.Selected.Summary)
	}
	if item := plain.find("/w2x-t-alpha/three"); item.Traffic.Selected.Summary.Status == nil ||
		*item.Traffic.Selected.Summary.Status != 503 {
		t.Fatalf("alpha/three item = %+v", item.Traffic.Selected.Summary)
	}
	// 中断请求不导致查询失败：它作为 aborted 事实被正常返回。
	aborted := plain.find("/w2x-t-aborted")
	if aborted == nil || aborted.Traffic.State != "aborted" {
		t.Fatalf("aborted item = %+v", aborted)
	}

	// ADR 0021：method/status 列表完全相等，不参与下推；正则子串语义保留。
	for _, tc := range []struct {
		filter string
		want   int
	}{
		{"m:po", 0}, {"m:post", 1}, {`m:"put,post" && s:2xx,503`, 1},
		{"s:5XX", 1}, {"s:500,503", 1}, {"m:/po/i", 1},
	} {
		got := search(t, ctx, spec, lookup, tc.filter, "--limit", "10")
		if got.summary.MatchedCount != tc.want || got.summary.Pushdown.Applied {
			t.Fatalf("%s: summary = %+v, want %d matches without pushdown", tc.filter, got.summary, tc.want)
		}
	}

	// URL 下推：只把命中的两条交给 w2x 求值，scannedCount 因此变小。
	pushed := search(t, ctx, spec, lookup, "w2x-t-alpha", "--limit", "10")
	if !pushed.summary.Pushdown.Applied {
		t.Fatalf("pushdown = %+v", pushed.summary.Pushdown)
	}
	if pushed.summary.Pushdown.URL == nil || *pushed.summary.Pushdown.URL == "" {
		t.Fatalf("pushdown url = %+v", pushed.summary.Pushdown)
	}
	if pushed.summary.ScannedCount >= plain.summary.ScannedCount {
		t.Fatalf("scannedCount with pushdown = %d, plain = %d",
			pushed.summary.ScannedCount, plain.summary.ScannedCount)
	}
	if pushed.summary.MatchedCount != 2 || pushed.summary.ReturnedCount != 2 {
		t.Fatalf("pushdown summary = %+v", pushed.summary)
	}
	for _, item := range pushed.traffic {
		if !strings.Contains(*item.Traffic.Selected.Summary.URL, "w2x-t-alpha") {
			t.Fatalf("pushdown returned a non-matching item: %v", pushed.urls(t))
		}
	}

	// `resB:` 正则命中同一组请求：正则不能下推，结果必须与全量求值一致。
	regex := search(t, ctx, spec, lookup, "resB:/w2x-t-alpha/", "--limit", "10")
	if regex.summary.Pushdown.Applied {
		t.Fatalf("body regex must not be pushed down: %+v", regex.summary.Pushdown)
	}
	if strings.Join(regex.ids(), ",") != strings.Join(pushed.ids(), ",") {
		t.Fatalf("regex ids = %v, pushdown ids = %v", regex.ids(), pushed.ids())
	}
	if regex.summary.MatchedCount != 2 {
		t.Fatalf("regex summary = %+v", regex.summary)
	}

	// Session 停止后是准入错误，不回退到上一次读到的缓存。
	must(t, ctx, spec, lookup, "session", "stop", sessionID)
	code, stdout, stderr := runIntegration(ctx, t, spec, lookup, "traffic", "search")
	if code != protocol.ExitFailure {
		t.Fatalf("search after stop: exit=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "SESSION_NOT_RUNNING") {
		t.Fatalf("search after stop stderr = %s stdout = %s", stderr, stdout)
	}
}

// TestIntegrationTrafficDetail 覆盖真实 Session + 真实 Whistle 的 detail 闭环。
func TestIntegrationTrafficDetail(t *testing.T) {
	requireProcessTable(t)
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is required for the proxy round trip")
	}
	home, _ := integrationEnv(t)

	gzipBody := "w2x-gzip-detail-body"
	backend := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/gzip":
			response.Header().Set("Content-Encoding", "gzip")
			writer := gzip.NewWriter(response)
			_, _ = writer.Write([]byte(gzipBody))
			_ = writer.Close()
		case "/session":
			_, _ = response.Write([]byte("w2x-session-body"))
		case "/record":
			_, _ = response.Write([]byte("w2x-record-body"))
		default:
			response.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(backend.Close)

	name := fmt.Sprintf("it-detail-%x", time.Now().UnixNano()&0xffffff)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	sessionID := ""
	spec := integrationSpec()
	// 生产装配的 traffic 依赖按 os.LookupEnv 解析 W2X_SESSION；显式写入避免开发者自己的环境变量干扰。
	lookup := func() string { return sessionID }

	created := must(t, ctx, spec, lookup, "session", "new", name, "--no-global-plugins", "--no-default-profile")
	var createdData sessionData
	if err := json.Unmarshal(created.Data, &createdData); err != nil {
		t.Fatalf("decode session new: %v", err)
	}
	sessionID = createdData.Session.Session.ID
	if sessionID == "" || createdData.Session.Session.Lifecycle != "running" {
		t.Fatalf("session new data = %+v", createdData)
	}
	t.Setenv(session.EnvSession, sessionID)
	registerSessionCleanup(t, home, sessionID)
	port := createdData.Session.Durable.CurrentRun.Port
	if port <= 0 {
		t.Fatalf("control port = %d", port)
	}
	controlClient, err := getdata.New(getdata.Options{ControlURL: fmt.Sprintf("http://127.0.0.1:%d", port)})
	if err != nil {
		t.Fatalf("getdata.New: %v", err)
	}

	nonce := fmt.Sprintf("%x", time.Now().UnixNano())
	sessionURL := backend.URL + "/session?token=" + nonce
	gzipURL := backend.URL + "/gzip?token=" + nonce

	// 1. Session 规则只命中 /session：状态码与 matchedRules.scope 都是可验证事实。
	must(t, ctx, spec, lookup, "rules", "add", "session-only",
		strings.TrimPrefix(backend.URL, "http://")+"/session statusCode://418")
	if got := proxyRequest(t, port, "-o", os.DevNull, "-w", "%{http_code}", sessionURL); strings.TrimSpace(got) != "418" {
		t.Fatalf("proxied session status = %q", got)
	}
	// 2. gzip 响应：detail 默认不读正文，显式 --select res.body 才读取解压后的文本。
	proxyRequest(t, port, "-o", os.DevNull, gzipURL)

	sessionTrafficID := discoverTrafficID(t, ctx, controlClient, sessionURL)
	gzipTrafficID := discoverTrafficID(t, ctx, controlClient, gzipURL)
	if sessionTrafficID == "" || gzipTrafficID == "" {
		t.Fatalf("ids = %q, %q", sessionTrafficID, gzipTrafficID)
	}

	// 3. 默认投影：有 summary/timing/headers/matchedRules，但没有正文。
	sessionDetail := detail(t, ctx, spec, lookup, sessionTrafficID)
	// mock 规则生成的 418 响应可能没有正文，state 可能是 incomplete；这不是业务失败，也不是本用例
	// 要断言的事实（默认投影不读正文、matchedRules 作用域才是）。
	if sessionDetail.TrafficID != sessionTrafficID || sessionDetail.State == "" {
		t.Fatalf("session detail = %+v", sessionDetail)
	}
	if sessionDetail.Selected.Summary == nil || sessionDetail.Selected.Summary.Status == nil ||
		*sessionDetail.Selected.Summary.Status != 418 {
		t.Fatalf("summary = %+v", sessionDetail.Selected.Summary)
	}
	if len(sessionDetail.Selected.Timing) == 0 || sessionDetail.Selected.Request == nil ||
		sessionDetail.Selected.Response == nil {
		t.Fatalf("default projection = %+v", sessionDetail.Selected)
	}
	if len(sessionDetail.Selected.Request.Headers) == 0 || len(sessionDetail.Selected.Response.Headers) == 0 {
		t.Fatalf("headers = %+v", sessionDetail.Selected)
	}
	if len(sessionDetail.Selected.Request.Body) != 0 || len(sessionDetail.Selected.Response.Body) != 0 {
		t.Fatalf("default projection leaked a body: %+v", sessionDetail.Selected)
	}
	// Session managed list 还包含 `* enable://intercept` 基线，因此这里按“存在命中的 statusCode 规则”
	// 断言，而不是要求匹配集合只有一条。Whistle 把 statusCode/file/host 等转发类规则归在 `rule` 协议键下，
	// operator 使用该键，具体动作只能从 raw 看出。
	sessionRule := findMatchedRule(sessionDetail.Selected.MatchedRules, "session", "rule")
	if sessionRule == nil || sessionRule.Raw == nil || !strings.Contains(*sessionRule.Raw, "statusCode://418") {
		t.Fatalf("matchedRules = %+v", sessionDetail.Selected.MatchedRules)
	}

	// 4. --select res.body 返回解压后的正文。Whistle 对 gzip 响应可能先写 endTime 再补正文
	//    （契约 §6），detail 自己不重读；测试在有限时间内重新发起 detail 读取，直到正文可见。
	body := waitForResponseBody(t, ctx, spec, lookup, gzipTrafficID)
	if body.State != "available" || body.Encoding == nil || *body.Encoding != "utf8" ||
		body.Data == nil || *body.Data != gzipBody {
		t.Fatalf("gzip body = %+v", body)
	}

	// 5. active Round 内的 Record 规则：matchedRules.scope 是 record。
	must(t, ctx, spec, lookup, "record", "create", "login")
	must(t, ctx, spec, lookup, "rules", "add", "local",
		strings.TrimPrefix(backend.URL, "http://")+"/record statusCode://419", "--record", "login")
	must(t, ctx, spec, lookup, "record", "start", "login")
	recordURL := backend.URL + "/record?token=" + nonce
	if got := proxyRequest(t, port, "-o", os.DevNull, "-w", "%{http_code}", recordURL); strings.TrimSpace(got) != "419" {
		t.Fatalf("proxied record status = %q", got)
	}
	recordTrafficID := discoverTrafficID(t, ctx, controlClient, recordURL)
	recordDetail := detail(t, ctx, spec, lookup, recordTrafficID, "--select", "rules")
	recordRule := findMatchedRule(recordDetail.Selected.MatchedRules, "record", "rule")
	if recordRule == nil || recordRule.Raw == nil || !strings.Contains(*recordRule.Raw, "statusCode://419") {
		t.Fatalf("record matchedRules = %+v", recordDetail.Selected.MatchedRules)
	}
	must(t, ctx, spec, lookup, "record", "stop", "login")

	// 6. 形状合法但不在保留缓存里的 ID：TRAFFIC_NOT_FOUND，不回退到同 URL 的其他记录。
	code, _, stderr := runIntegration(ctx, t, spec, lookup, "traffic", "detail", "w2x-does-not-exist")
	if code != protocol.ExitFailure {
		t.Fatalf("missing id exit=%d stderr=%s", code, stderr)
	}
	failure := decodeEnvelope(t, stderr)
	if failure.Error == nil || failure.Error.Code != "TRAFFIC_NOT_FOUND" {
		t.Fatalf("missing id error = %+v", failure.Error)
	}

	// 7. usage 错误在准入之前：非法 ID 与 --round 都不需要 Session 可用。
	code, _, stderr = runIntegration(ctx, t, spec, lookup, "traffic", "detail", "a,b")
	if code != protocol.ExitUsage {
		t.Fatalf("invalid id exit=%d stderr=%s", code, stderr)
	}
	if failure := decodeEnvelope(t, stderr); failure.Error == nil ||
		failure.Error.Code != protocol.CodeArgumentInvalid {
		t.Fatalf("invalid id error = %+v", failure.Error)
	}
	code, _, stderr = runIntegration(ctx, t, spec, lookup, "traffic", "detail", sessionTrafficID,
		"--round", "11111111-1111-4111-8111-111111111111")
	if code != protocol.ExitUsage {
		t.Fatalf("--round exit=%d stderr=%s", code, stderr)
	}
	if failure := decodeEnvelope(t, stderr); failure.Error == nil ||
		failure.Error.Code != CodeRoundUnsupported {
		t.Fatalf("--round error = %+v", failure.Error)
	}
}

// waitForResponseBody 在有限时间内重复发起 detail 读取，直到响应正文可见。
//
// detail 自己的契约是“不重读、不等待”；重试属于测试对 Whistle gzip 写入时序的容忍，不改变产品行为。
func waitForResponseBody(
	t *testing.T,
	ctx context.Context,
	spec cli.Spec,
	sessionID func() string,
	trafficID string,
) bodyProjection {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var last bodyProjection
	for {
		result := must(t, ctx, spec, sessionID, "traffic", "detail", trafficID, "--select", "res.body")
		var decoded struct {
			Selected struct {
				Response *struct {
					Body bodyProjection `json:"body"`
				} `json:"response"`
			} `json:"selected"`
		}
		if err := json.Unmarshal(result.Data, &decoded); err != nil {
			t.Fatalf("decode res.body: %v (%s)", err, result.Data)
		}
		if decoded.Selected.Response == nil {
			t.Fatalf("res.body projection is missing: %s", result.Data)
		}
		last = decoded.Selected.Response.Body
		if last.State == "available" {
			return last
		}
		if time.Now().After(deadline) {
			t.Fatalf("gzip response body never became available: %+v", last)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// registerSessionCleanup 注册 session kill；失败时用 durable state 重建计划并 stop 仍运行的实例。
//
// 它只处理明确处于 running 的 Session，绝不按命令行模式匹配杀进程。
func registerSessionCleanup(t *testing.T, home, sessionID string) {
	t.Helper()
	t.Cleanup(func() {
		paths, err := storage.NewPaths(home)
		if err != nil {
			t.Errorf("cleanup: storage.NewPaths: %v", err)
			return
		}
		locker, err := lock.New(lock.Options{Paths: paths})
		if err != nil {
			t.Errorf("cleanup: lock.New: %v", err)
			return
		}
		repository, err := session.NewRepository(session.RepositoryOptions{Paths: paths, Locks: locker})
		if err != nil {
			t.Errorf("cleanup: NewRepository: %v", err)
			return
		}
		spec := integrationSpec()
		killCtx, killCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		code, stdout, stderr := runIntegration(killCtx, t, spec, func() string { return sessionID },
			"session", "kill", sessionID, "--force")
		killCancel()
		if code == 0 {
			return
		}
		t.Logf("cleanup: session kill %s failed (exit=%d): %s %s", sessionID, code, stderr, stdout)
		state, readErr := repository.ReadState(sessionID)
		if readErr != nil || state == nil {
			return
		}
		running, ok := state.(*session.RunningState)
		if !ok {
			return
		}
		adapter := proc.New(proc.Options{})
		provisionDeps, provErr := provision.New(provision.Deps{
			Paths:    paths,
			Process:  lifecycle.ProcAdapter{Adapter: adapter},
			Identity: process.New(process.Options{}),
			Clock:    session.SystemClock{},
			Installation: func(ctx context.Context) (install.Installation, error) {
				return install.Resolve(ctx, install.DefaultDeps())
			},
		})
		if provErr != nil {
			t.Errorf("cleanup: provision.New: %v", provErr)
			return
		}
		plan, planErr := provisionDeps.PlanFromRun(running.ID, running.LaunchIntent, running.CurrentRun)
		if planErr != nil {
			t.Errorf("cleanup: PlanFromRun: %v", planErr)
			return
		}
		client, clientErr := control.New(running.CurrentRun.Proxy.Port)
		if clientErr != nil {
			t.Errorf("cleanup: control.New: %v", clientErr)
			return
		}
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 60*time.Second)
		result, stopErr := adapter.Stop(stopCtx, plan, client)
		stopCancel()
		if stopErr != nil || !result.Complete {
			t.Errorf("cleanup stop incomplete: err=%v result=%+v", stopErr, result)
		}
	})
}

// replayCounter 记录后端收到的请求数，用来证明“未发出”的重放没有产生副作用。
type replayCounter struct {
	mu     sync.Mutex
	counts map[string]int
	bodies map[string]string
}

// inc 增加一次计数并记录最近一次请求正文（用于断言 POST 正文保真）。
func (c *replayCounter) inc(path, body string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.counts == nil {
		c.counts = map[string]int{}
		c.bodies = map[string]string{}
	}
	c.counts[path]++
	if body != "" {
		c.bodies[path] = body
	}
}

// lastBody 返回路径最近一次请求正文。
func (c *replayCounter) lastBody(path string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bodies[path]
}

// count 返回路径的计数。
func (c *replayCounter) count(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.counts[path]
}

// composerHistoryEntries 读取 Whistle 内存里的 composer 历史条数。
//
// 契约 §3：`noStore: true` 且 url/method/headers 都是字符串时不写历史。w2x 的 payload 因此永远
// 带 headers 字符串并设置 noStore。
func composerHistoryEntries(t *testing.T, ctx context.Context, port int) int {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("http://127.0.0.1:%d/cgi-bin/history", port), nil)
	if err != nil {
		t.Fatalf("build history request: %v", err)
	}
	// 控制请求不能经过环境代理：只连 loopback。
	client := &http.Client{Transport: &http.Transport{}, Timeout: 10 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("composer history: %v", err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read composer history: %v", err)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatalf("decode composer history: %v (%s)", err, raw)
	}
	return len(items)
}

// TestIntegrationTrafficReplay 在真实 Whistle 2.10.9 上验证 `traffic replay` 的完整闭环。
//
// 每条断言后都标注依据的契约条目；补充断言（正文 >3 MiB、Session 停止）来自 Go 侧自己的规则：
//   - 重放经 Session 代理、Session/Record 规则生效：contracts/whistle-2.10.9-composer.md §3
//     （探针 replay_record_has_fc_and_applies_session_rules）；
//   - wait 回包的 statusCode/headers/base64：同上 §2.1；
//   - no-wait 仍真实发出请求：同上 §2.2（探针 no-wait_returns_dispatch_ack_only）；
//   - 带 Content-Encoding 的请求不能重放：同上 §4 + ADR 0018 工程默认；
//   - noStore 不写 composer 历史：同上 §3（探针 noStore_skips_composer_history）；
//   - 正文 >3 MiB 被 capture 截断后拒绝重放：traffic-model.md §3.6 / ADR 0018；
//   - Session 停止后拒绝：traffic-source.md §2.2（running 准入）。
func TestIntegrationTrafficReplay(t *testing.T) {
	requireProcessTable(t)
	requireWhistleInstallation(t)
	home, _ := integrationEnv(t)

	counter := &replayCounter{}
	backend := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/gzip-request":
			// 请求声明 gzip；Whistle 记录请求体前会先解压（契约 §4），这里只关心是否被再次发送。
			body, _ := io.ReadAll(request.Body)
			counter.inc(request.URL.Path, string(body))
			_, _ = response.Write([]byte("gzip-request-ok"))
		case "/big-request":
			body, _ := io.ReadAll(request.Body)
			counter.inc(request.URL.Path, string(body))
			_, _ = response.Write([]byte("big-request-ok"))
		default:
			body, _ := io.ReadAll(request.Body)
			counter.inc(request.URL.Path, string(body))
			_, _ = response.Write([]byte("w2x-replay-body"))
		}
	}))
	t.Cleanup(backend.Close)

	name := fmt.Sprintf("it-replay-%x", time.Now().UnixNano()&0xffffff)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	sessionID := ""
	spec := integrationSpec()
	lookup := func() string { return sessionID }

	created := must(t, ctx, spec, lookup, "session", "new", name, "--no-global-plugins", "--no-default-profile")
	var createdData sessionData
	if err := json.Unmarshal(created.Data, &createdData); err != nil {
		t.Fatalf("decode session new: %v", err)
	}
	sessionID = createdData.Session.Session.ID
	if sessionID == "" || createdData.Session.Session.Lifecycle != "running" {
		t.Fatalf("session new data = %+v", createdData)
	}
	t.Setenv(session.EnvSession, sessionID)
	registerSessionCleanup(t, home, sessionID)
	port := createdData.Session.Durable.CurrentRun.Port
	if port <= 0 {
		t.Fatalf("control port = %d", port)
	}
	controlClient, err := getdata.New(getdata.Options{ControlURL: fmt.Sprintf("http://127.0.0.1:%d", port)})
	if err != nil {
		t.Fatalf("getdata.New: %v", err)
	}
	proxy := proxyClient(t, port)
	nonce := fmt.Sprintf("%x", time.Now().UnixNano())

	// decodeReplayData 解析一次 replay 成功 envelope 的 data。
	decodeReplayData := func(raw json.RawMessage) replayDataDTO {
		t.Helper()
		var data replayDataDTO
		if err := json.Unmarshal(raw, &data); err != nil {
			t.Fatalf("decode replay data: %v (%s)", err, raw)
		}
		return data
	}
	// replayFailure 执行一次 replay 并返回失败 envelope 的错误码与 details。
	replayFailure := func(args ...string) *protocol.Error {
		t.Helper()
		code, stdout, stderr := runIntegration(ctx, t, spec, lookup,
			append([]string{"traffic", "replay"}, args...)...)
		if code != protocol.ExitFailure {
			t.Fatalf("replay %v: exit=%d stdout=%s stderr=%s", args, code, stdout, stderr)
		}
		failure := decodeEnvelope(t, stderr)
		if failure.Error == nil {
			t.Fatalf("replay %v had no error: %s", args, stderr)
		}
		return failure.Error
	}

	// 1. 经代理发一个 POST；原始请求与重放各计一次，状态码与正文一致。
	//    依据：契约 §2.1（wait 回包）+ §3（重放经 Session 代理）。
	replayURL := backend.URL + "/replay?token=" + nonce
	request, err := http.NewRequest(http.MethodPost, replayURL, strings.NewReader("w2x-original-body"))
	if err != nil {
		t.Fatalf("build original request: %v", err)
	}
	request.Header.Set("content-type", "text/plain")
	response, err := proxy.Do(request)
	if err != nil {
		t.Fatalf("original POST via proxy: %v", err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if got := counter.count("/replay"); got != 1 {
		t.Fatalf("backend /replay count after original request = %d", got)
	}
	replayID := discoverTrafficID(t, ctx, controlClient, replayURL)
	historyBefore := composerHistoryEntries(t, ctx, port)

	replayed := must(t, ctx, spec, lookup, "traffic", "replay", replayID)
	data := decodeReplayData(replayed.Data)
	if data.Mode != "wait" || !data.Dispatched || data.SourceTrafficID != replayID {
		t.Fatalf("replay data = %+v", data)
	}
	// source 必填字段：COMMANDS §4（kind/sessionId/sourceEpoch/coverage）。
	if data.Source.Kind != source.KindWhistleCache ||
		data.Source.SessionID != sessionID || data.Source.SourceEpoch == "" {
		t.Fatalf("replay source = %+v", data.Source)
	}
	// 重建请求的 method/url：契约 §3（方法和正文保真；composer 收到同样的请求行）。
	if data.Request == nil || data.Request.Method != http.MethodPost || data.Request.URL != replayURL {
		t.Fatalf("reconstructed request = %+v", data.Request)
	}
	if data.StatusCode == nil || *data.StatusCode != http.StatusOK {
		t.Fatalf("replay status = %v", data.StatusCode)
	}
	// 契约 §2.1 只保证 res.statusCode/headers/base64，不保证跳过头存在；按正文与计数断言。
	if data.Response == nil || data.Response.Body == nil ||
		data.Response.Body.State != capture.BodyAvailable ||
		data.Response.Body.Data == nil || *data.Response.Body.Data != "w2x-replay-body" {
		t.Fatalf("replay body = %+v", data.Response)
	}
	if got := counter.count("/replay"); got != 2 {
		t.Fatalf("backend /replay count after replay = %d, want 2", got)
	}
	// POST 正文保真：契约 §3（methods_decide_whether_body_is_sent）。
	if got := counter.lastBody("/replay"); got != "w2x-original-body" {
		t.Fatalf("replayed POST body = %q", got)
	}

	// 2. no-wait 只返回 ack，但请求真实发出：契约 §2.2 探针 no-wait_returns_dispatch_ack_only。
	noWait := must(t, ctx, spec, lookup, "traffic", "replay", replayID, "--no-wait")
	noWaitData := decodeReplayData(noWait.Data)
	if noWaitData.Mode != "no-wait" || !noWaitData.Dispatched ||
		noWaitData.Request != nil || noWaitData.StatusCode != nil || noWaitData.Response != nil {
		t.Fatalf("no-wait data = %+v", noWaitData)
	}
	deadline := time.Now().Add(10 * time.Second)
	for counter.count("/replay") < 3 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if got := counter.count("/replay"); got != 3 {
		t.Fatalf("backend /replay count after --no-wait = %d, want 3", got)
	}

	// 3. Session mock 规则：resHeaders 规则进入重放回包，且重放仍然到达后端。
	//    依据：契约 §3 探针 replay_record_has_fc_and_applies_session_rules。
	mockURL := backend.URL + "/mock?token=" + nonce
	must(t, ctx, spec, lookup, "rules", "add", "replay-mock",
		strings.TrimPrefix(backend.URL, "http://")+"/mock resHeaders://x-w2x-replay=1")
	mockRequest, err := http.NewRequest(http.MethodPost, mockURL, strings.NewReader("w2x-mock-body"))
	if err != nil {
		t.Fatalf("build mock request: %v", err)
	}
	mockResponse, err := proxy.Do(mockRequest)
	if err != nil {
		t.Fatalf("original mock POST via proxy: %v", err)
	}
	_, _ = io.Copy(io.Discard, mockResponse.Body)
	_ = mockResponse.Body.Close()
	mockID := discoverTrafficID(t, ctx, controlClient, mockURL)
	mockCountBefore := counter.count("/mock")
	mockReplay := must(t, ctx, spec, lookup, "traffic", "replay", mockID)
	mockData := decodeReplayData(mockReplay.Data)
	if mockData.Response == nil || mockData.Response.Headers == nil {
		t.Fatalf("mock replay response = %+v", mockData.Response)
	}
	applied := false
	for _, entry := range mockData.Response.Headers.Headers.Entries {
		if entry.Name == "x-w2x-replay" && entry.Value == "1" {
			applied = true
		}
	}
	if !applied {
		t.Fatalf("Session rule did not apply to replay: %+v", mockData.Response.Headers.Headers)
	}
	if got := counter.count("/mock"); got != mockCountBefore+1 {
		t.Fatalf("backend /mock count after mock replay = %d, want %d", got, mockCountBefore+1)
	}

	// 4. 带 Content-Encoding 的请求被拒绝，且没有再次发出。
	//    依据：契约 §4（缓存里只有解压后的字节）+ ADR 0018 工程默认。
	gzipURL := backend.URL + "/gzip-request?token=" + nonce
	var compressed bytes.Buffer
	gzipWriter := gzip.NewWriter(&compressed)
	_, _ = gzipWriter.Write([]byte("w2x-gzip-request-body"))
	_ = gzipWriter.Close()
	gzipRequest, err := http.NewRequest(http.MethodPost, gzipURL, bytes.NewReader(compressed.Bytes()))
	if err != nil {
		t.Fatalf("build gzip request: %v", err)
	}
	gzipRequest.Header.Set("content-type", "text/plain")
	gzipRequest.Header.Set("content-encoding", "gzip")
	gzipResponse, err := proxy.Do(gzipRequest)
	if err != nil {
		t.Fatalf("original gzip POST via proxy: %v", err)
	}
	_, _ = io.Copy(io.Discard, gzipResponse.Body)
	_ = gzipResponse.Body.Close()
	// 契约 §4 只覆盖“缓存里存了什么”，不保证压缩请求一定到达后端；这里只记录基线。
	gzipCountBefore := counter.count("/gzip-request")
	gzipID := discoverTrafficID(t, ctx, controlClient, gzipURL)
	encodedFailure := replayFailure(gzipID)
	if encodedFailure.Code != source.CodeSourceIncomplete ||
		encodedFailure.Details["reason"] != "request-content-encoded" {
		t.Fatalf("content-encoding replay error = %+v", encodedFailure)
	}
	if got := counter.count("/gzip-request"); got != gzipCountBefore {
		t.Fatalf("rejected content-encoded replay reached the backend: %d -> %d", gzipCountBefore, got)
	}

	// 5. 正文达到 3 MiB 时 Whistle 整段丢弃（contracts/whistle-2.10.9-get-data.md §8），规范化后是
	//    unavailable/truncated 而非可重放正文；重放拒绝且计数不变。
	//    依据：traffic-model.md §3.6（3 MiB 上限与六态）+ ADR 0018（不伪造完整正文）。
	bigURL := backend.URL + "/big-request?token=" + nonce
	bigBody := bytes.Repeat([]byte("a"), capture.DefaultLimits().BodyBytesPerSide+1024)
	bigRequest, err := http.NewRequest(http.MethodPost, bigURL, bytes.NewReader(bigBody))
	if err != nil {
		t.Fatalf("build big request: %v", err)
	}
	bigRequest.Header.Set("content-type", "application/octet-stream")
	bigResponse, err := proxy.Do(bigRequest)
	if err != nil {
		t.Fatalf("original big POST via proxy: %v", err)
	}
	_, _ = io.Copy(io.Discard, bigResponse.Body)
	_ = bigResponse.Body.Close()
	// 原始大正文是否完整到达后端不是本命令的契约；记录基线后只断言重放没有新增。
	bigCountBefore := counter.count("/big-request")
	bigID := discoverTrafficID(t, ctx, controlClient, bigURL)
	bigFailure := replayFailure(bigID)
	if bigFailure.Code != source.CodeSourceIncomplete || bigFailure.Details["reason"] != "request.body" {
		t.Fatalf("big body replay error = %+v", bigFailure)
	}
	if got := counter.count("/big-request"); got != bigCountBefore {
		t.Fatalf("rejected big-body replay reached the backend: %d -> %d", bigCountBefore, got)
	}

	// 6. noStore 生效：所有重放都没有写 Whistle composer 历史。
	//    依据：契约 §3（探针 noStore_skips_composer_history；且 headers 必须是字符串）。
	if after := composerHistoryEntries(t, ctx, port); after != historyBefore {
		t.Fatalf("composer history grew from %d to %d despite noStore", historyBefore, after)
	}

	// 7. Session 停止后拒绝重放，且没有发出请求。
	//    依据：traffic-source.md §2.2（running 准入）。
	stopCount := counter.count("/replay")
	must(t, ctx, spec, lookup, "session", "stop", sessionID)
	stoppedFailure := replayFailure(replayID)
	if stoppedFailure.Code != source.CodeSessionNotRunning {
		t.Fatalf("replay after stop error = %+v", stoppedFailure)
	}
	if got := counter.count("/replay"); got != stopCount {
		t.Fatalf("replay after stop reached the backend: %d -> %d", stopCount, got)
	}
}
