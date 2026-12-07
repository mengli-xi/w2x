//go:build integration

package traffic

// 本文件在真实 Whistle 2.10.9 上验证 `traffic wait` 的 R31 主场景：缓存超过 reqCacheSize 后设备
// 空闲超过老化窗口，wait 的起点记录被 Whistle 整体清理，wait 不报错、用老化事实重新锚定，并继续
// 交付之后的新请求。
//
// 用例放在命令层而不是 `internal/traffic/wait`：前置状态必须由真实入口建立（`session new
// --req-cache-size 600`），动作与收尾也走真实 `traffic wait` 与 `session kill`。命令层已有这套
// 装配、隔离与清理助手；wait 包只有源层入口，用它无法覆盖“Session 参数 → 观察 reanchor → 命令层
// summary/coverage 投影”这条完整链路。
//
// 断言依据：
//   - docs/adr/0019-checkpoint4-traffic-wait.md R31 与“实现说明”（老化可解释最新见过记录
//     消失时从保留窗口开头续读，coverage 记 anchor-evicted-reanchored）；
//   - docs/traffic-observe.md §5.5（R31 四处判定与跳过起点之前旧请求的规则）；
//   - docs/contracts/whistle-2.10.9-get-data.md §15.5 C5（reqCacheSize=600 时灌入超过
//     600 条、等 2m5s 后缓存整体清空，包括最新一条）与 §15.6 C6（超 N 但未到 3N 时只删 endTime
//     超过 2 分钟的记录，在途记录没有 endTime 不会被删）；
//   - docs/COMMANDS.md §1.3/§3.1（timeout 从 ready 起算、matched summary 与 coverage）。
//
// 本用例单次约 3 分钟（125s 老化窗口 + 清理 tick + 轮询），默认跳过；设置 W2X_TEST_SLOW=1 才运行，
// 运行方式见 docs/traffic-commands.md §11。

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"w2x/internal/storage"
	"w2x/internal/whistle/getdata"
)

// slowIntegrationEnv 是慢速真实环境用例的显式开关。
//
// 默认不跑不是为了让失败静默：老化窗口由 Whistle 的固定 2 分钟清理事实决定（契约 §15.5），无法用
// 测试参数缩短，只能让调用方明确选择承担约 3 分钟耗时。
const slowIntegrationEnv = "W2X_TEST_SLOW"

// requireSlowIntegration 在未显式开启慢用例时跳过。
func requireSlowIntegration(t *testing.T) {
	t.Helper()
	if os.Getenv(slowIntegrationEnv) != "1" {
		t.Skipf("需要约 3 分钟真实缓存老化窗口；设置 %s=1 运行（docs/traffic-commands.md §11）",
			slowIntegrationEnv)
	}
}

// cachedTrafficIDs 用真实 get-data 分页读出当前缓存里的全部 ID。
//
// 只用于建立/证明前置状态：R31 场景要求灌入后缓存确实超过 reqCacheSize，且空闲后整个缓存（含最新
// 一条）被老化清空。分页按无过滤发现语义推进游标（getdata.NextDiscoveryCursor），不伪造 ID 顺序。
func cachedTrafficIDs(t *testing.T, ctx context.Context, client *getdata.Client) []string {
	t.Helper()
	ids := make([]string, 0, 700)
	cursor := getdata.InitialCursor
	for page := 0; page < 50; page++ {
		request, err := getdata.NewDiscoverRequest(cursor, getdata.MaxDiscoverCount, nil)
		if err != nil {
			t.Fatalf("construct cache discovery request: %v", err)
		}
		response, err := client.Do(ctx, request)
		if err != nil {
			t.Fatalf("discover cache page %d: %v", page, err)
		}
		if len(response.NewIDs) == 0 {
			return ids
		}
		ids = append(ids, response.NewIDs...)
		next, advanced, cursorErr := getdata.NextDiscoveryCursor(getdata.DiscoveryCursorInput{
			CurrentCursor:  cursor,
			RequestedCount: getdata.MaxDiscoverCount,
			Response:       response,
		})
		if cursorErr != nil {
			t.Fatalf("advance cache discovery cursor: %v", cursorErr)
		}
		if !advanced {
			return ids
		}
		cursor = next
	}
	t.Fatalf("cache discovery did not converge within 50 pages")
	return nil
}

// waitProxyPortClosed 等 Session 的代理端口停止接受连接。
//
// `session kill` 退出 0 只证明清理流程完成；端口不再可连是“实例进程已退出”的外部可观测证据。
func waitProxyPortClosed(t *testing.T, port int) {
	t.Helper()
	address := fmt.Sprintf("127.0.0.1:%d", port)
	deadline := time.Now().Add(30 * time.Second)
	for {
		connection, err := net.DialTimeout("tcp", address, 200*time.Millisecond)
		if err != nil {
			return
		}
		_ = connection.Close()
		if time.Now().After(deadline) {
			t.Fatalf("proxy port %d still accepts connections after session kill", port)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestIntegrationTrafficWaitReanchorsAfterCacheAgeing 验证 R31 的真实主场景。
//
// 步骤与契约依据：
//  1. `session new --req-cache-size 600`（Whistle 最小值，契约 §15.5），经代理灌入 700 条：超过 600
//     但远低于 3×600=1800，因此不会触发前缀截断，只可能被老化清理（§15.5/§15.6）。
//  2. 启动 wait 并读到 ready：此时起点是缓存里最新一条（boundaryKind=whistle-end-id）。
//  3. 保持空闲直到 get-data 看到缓存为空：ready 已晚于所有填充记录的 endTime，从 ready 起等满 125s
//     （C5 实测 2m5s），再轮询最多 90s（多个 6s 清理 tick 的余量）。缓存为空即证明 ready 时的起点
//     记录已被老化删除，也覆盖“最新一条也会被删”（§15.5）。
//  4. 发一条过滤式唯一命中的目标请求：wait 必须从老化事实重新锚定并交付它，summary.matched=true，
//     source.coverage.reasonCodes 含 anchor-evicted-reanchored（ADR 0019 R31；traffic-observe.md §5.5）。
//  5. `session kill` 后 state 目录与代理端口都消失，证明没有残留实例。
func TestIntegrationTrafficWaitReanchorsAfterCacheAgeing(t *testing.T) {
	requireSlowIntegration(t)
	requireProcessTable(t)
	requireWhistleInstallation(t)
	home, _ := integrationEnv(t)

	backend := waitBackend(t, func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("content-type", "text/plain")
		_, _ = io.WriteString(writer, "r31:"+request.URL.Path)
	})
	sessionID, proxyPort := startWaitSession(t, home, "--req-cache-size", "600")

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	controlClient, err := getdata.New(getdata.Options{
		ControlURL: fmt.Sprintf("http://127.0.0.1:%d", proxyPort),
	})
	if err != nil {
		t.Fatalf("getdata.New: %v", err)
	}

	// 1. 灌入 700 条：超过 reqCacheSize=600，但未到 3N，场景只依赖老化清理。
	client := proxyClient(t, proxyPort)
	for index := 0; index < 700; index++ {
		target := fmt.Sprintf("%s/fill/%04d", backend.URL, index)
		response, err := client.Get(target)
		if err != nil {
			t.Fatalf("proxy fill request %04d: %v", index, err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("proxy fill request %04d status = %d", index, response.StatusCode)
		}
	}
	fillEnded := time.Now()

	cached := cachedTrafficIDs(t, ctx, controlClient)
	if len(cached) <= 600 {
		t.Fatalf("填充后缓存只有 %d 条（要求 >600，契约 §15.5 C5）；R31 场景不成立", len(cached))
	}
	probe, err := controlClient.Do(ctx, getdata.NewEndProbeRequest())
	if err != nil {
		t.Fatalf("end probe after filling: %v", err)
	}
	if probe.EndID == nil {
		t.Fatalf("填充后 endId 缺失，无法确定 ready 时的起点记录")
	}
	anchor := *probe.EndID
	t.Logf("缓存已超过 reqCacheSize：可见 %d 条，最新 ID=%q", len(cached), anchor)

	// 2. 启动 wait。过滤式同时带 host 与目标路径，只命中之后那条请求。
	filterValue := strings.TrimPrefix(backend.URL, "http://") + "/r31-target"
	stream := startWaitCommand(t, ctx, sessionID, filterValue,
		"--count", "1", "--timeout", "4m")
	ready := stream.awaitReady(t)
	if ready["mode"] != "traffic" || ready["sessionId"] != sessionID {
		t.Fatalf("ready = %v", ready)
	}
	if ready["boundaryKind"] != "whistle-end-id" {
		t.Fatalf("ready boundaryKind = %v，期望 whistle-end-id（填充后缓存非空）", ready["boundaryKind"])
	}
	t.Logf("wait ready：boundaryKind=%v readyAt=%v", ready["boundaryKind"], ready["readyAt"])

	// 3. 保持空闲。C5 的 2m5s 从最后一条记录的 endTime 起算；ready 晚于所有填充记录的 endTime，
	// 因此从 ready 起等满 125s 一定覆盖整个老化窗口，并让后面的 waitedMs 断言有稳定下界。
	time.Sleep(125 * time.Second)
	emptyDeadline := time.Now().Add(90 * time.Second)
	var observed []string
	for {
		observed = cachedTrafficIDs(t, ctx, controlClient)
		if len(observed) == 0 {
			break
		}
		if time.Now().After(emptyDeadline) {
			t.Fatalf("空闲 %s 后缓存仍有 %d 条（最新 ID=%q），老化没有清空缓存",
				time.Since(fillEnded), len(observed), probeMaybeLatest(observed))
		}
		time.Sleep(2 * time.Second)
	}
	t.Logf("空闲 %s 后缓存被老化清空，ready 时的起点记录 %q 已不存在", time.Since(fillEnded), anchor)

	// 起点记录（最新一条）必须真的不在缓存里；空缓存已经蕴含它，这个刷新是对 anchor 的直接证据。
	refreshRequest, err := getdata.NewRefreshRequest([]string{anchor}, []string{"-0"})
	if err != nil {
		t.Fatalf("construct anchor refresh: %v", err)
	}
	refreshResponse, err := controlClient.Do(ctx, refreshRequest)
	if err != nil {
		t.Fatalf("refresh anchor: %v", err)
	}
	if _, present := refreshResponse.Records[anchor]; present {
		t.Fatalf("起点记录 %q 仍在缓存里，老化场景不成立", anchor)
	}

	// 4. 老化后发目标请求。wait 仍应保持运行，并在下一轮发现里交付它。
	response, err := client.Get(backend.URL + "/r31-target")
	if err != nil {
		t.Fatalf("proxy target request: %v", err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("proxy target status = %d", response.StatusCode)
	}

	end := stream.awaitEnd(t)
	if end["ok"] != true {
		t.Fatalf("wait failed after the anchor was aged out: %v, stderr=%s", end, stream.stderr.String())
	}
	if code := stream.exitCode(t); code != 0 {
		t.Fatalf("exit code = %d, stderr=%s", code, stream.stderr.String())
	}
	items := waitItems(t, stream.framesOfType("item"), "traffic")
	if len(items) != 1 {
		t.Fatalf("traffic items = %d (%v)", len(items), stream.frames)
	}
	url := waitTrafficURL(t, items[0])
	if !strings.HasSuffix(url, "/r31-target") {
		t.Fatalf("delivered traffic url = %q, want the post-idle target", url)
	}
	summaries := waitItems(t, stream.framesOfType("item"), "summary")
	if len(summaries) != 1 {
		t.Fatalf("summary items = %d", len(summaries))
	}
	summary := summaries[0]["summary"].(map[string]any)
	if summary["matched"] != true || summary["reason"] != "matched" ||
		summary["matchedCount"] != float64(1) {
		t.Fatalf("summary = %v", summary)
	}
	// waitedMs 从 ready 起算（COMMANDS §1.3）：必须覆盖老化窗口，证明交付发生在缓存清空之后，而不是
	// 在起始锚点还有效时恰好命中。
	if waited := summary["waitedMs"].(float64); waited < 125000 {
		t.Fatalf("summary.waitedMs = %v, want at least the 125s aging window", waited)
	}
	origin, ok := summary["source"].(map[string]any)
	if !ok {
		t.Fatalf("summary.source = %v", summary["source"])
	}
	coverage, ok := origin["coverage"].(map[string]any)
	if !ok {
		t.Fatalf("summary.source.coverage = %v", origin["coverage"])
	}
	reasonCodes, _ := coverage["reasonCodes"].([]any)
	found := false
	for _, code := range reasonCodes {
		if code == "anchor-evicted-reanchored" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("summary.source.coverage.reasonCodes = %v, want anchor-evicted-reanchored (ADR 0019 R31)", reasonCodes)
	}

	// 5. 真实 kill，并断言 state 目录与代理端口都没有残留。
	killCtx, killCancel := context.WithTimeout(context.Background(), 2*time.Minute)
	code, stdout, stderr := runIntegration(killCtx, t, integrationSpec(), func() string { return sessionID },
		"session", "kill", sessionID)
	killCancel()
	if code != 0 {
		t.Fatalf("session kill exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	sessionDir := filepath.Join(paths.SessionsRoot(), sessionID)
	if _, err := os.Stat(sessionDir); !os.IsNotExist(err) {
		t.Fatalf("session directory still exists after kill: %v", err)
	}
	waitProxyPortClosed(t, proxyPort)
}

// probeMaybeLatest 返回分页结果最后一条，仅用于失败日志。
func probeMaybeLatest(ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	return ids[len(ids)-1]
}
