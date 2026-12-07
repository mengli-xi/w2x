//go:build integration

package proc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	"w2x/internal/whistle/control"
)

// 本文件是 managed Rules list 适配器在真实 Whistle 2.10.9 上的契约测试。
//
// 它们放在 proc 包而不是 control 包，原因有两个：托管实例的起停、临时 HOME/WHISTLE_PATH 和
// 平台进程数据依赖都在本包既有 helper 里；control 的 in-package 测试若 import proc 会形成 import cycle
// （proc 依赖 control）。断言只使用 control 的公开 API 与真实代理请求，不触碰 control 内部实现。
//
// 一个实例内按顺序跑多个 subtest：spawn/stop 是最贵也最容易留残留的一步，每个 subtest 自己写入它需要的
// list 状态并在结束时恢复，因此单独运行某个 subtest 不会读到别的 subtest 的残留前提。

// priorityHost 是不解析的假 host：statusCode 规则会直接给出 mock 响应，不需要 DNS 或上游服务。
const priorityHost = "w2x-managed-list.test"

// TestIntegrationManagedListsContract 在真实 Whistle 2.10.9 上验证 managed list 契约。
func TestIntegrationManagedListsContract(t *testing.T) {
	requireProcessTable(t)
	home, whistlePath, installation := integrationEnvironment(t)
	port := allocateAvailablePort(t)
	p := integrationPlan(t, installation, home, port)
	assertInside(t, home, p.Paths.Root())
	assertInside(t, whistlePath, p.StorageDir)
	if err := EnsureRuntimeDirs(p); err != nil {
		t.Fatalf("EnsureRuntimeDirs: %v", err)
	}
	if err := CheckCandidateArtifactsAbsent(p); err != nil {
		t.Fatalf("CheckCandidateArtifactsAbsent: %v", err)
	}
	if err := WriteConfig(p); err != nil {
		t.Fatalf("WriteConfig: %v", err)
	}

	adapter := New(Options{})
	client, err := control.New(p.Port)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	started := false
	stopped := false
	t.Cleanup(func() {
		if !started || stopped {
			return
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		result, stopErr := adapter.Stop(stopCtx, p, client)
		if stopErr != nil || !result.Complete {
			t.Errorf("cleanup stop incomplete: err=%v result=%+v", stopErr, result)
		}
	})

	spawnCtx, cancelSpawn := context.WithTimeout(context.Background(), 30*time.Second)
	spawnResult, err := adapter.Start(spawnCtx, p)
	cancelSpawn()
	started = true
	if err != nil || spawnResult.TimedOut || spawnResult.ExitCode != 0 {
		t.Fatalf("start: err=%v result=%+v stderr=%s", err, spawnResult, spawnResult.Stderr)
	}
	handshakeCtx, cancelHandshake := context.WithTimeout(context.Background(), 30*time.Second)
	handshake := adapter.Handshake(handshakeCtx, p, client)
	cancelHandshake()
	if !handshake.Ready {
		t.Fatalf("handshake failed: %+v", handshake.Failure)
	}
	// 握手只做 capability 检查，不再写 managed list（检查点 2 起基线与 Session Rules 由
	// internal/config/materialize 物化）。下面的 subtest 需要“Session list 已写入基线并选中”这一
	// 前提，因此在这里显式写入并 read-back，而不是恢复握手写入。
	writeManagedList(t, client, control.ManagedSessionListName, control.HTTPSInterceptBaseline, true)
	stop := func() {
		stopCtx, cancelStop := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelStop()
		result, stopErr := adapter.Stop(stopCtx, p, client)
		if stopErr != nil || !result.Complete {
			t.Fatalf("stop: err=%v result=%+v", stopErr, result)
		}
		stopped = true
	}

	// 一次 HTTP 请求需要 curl；缺失时跳过而不是假装通过。
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skipf("curl is required to send real proxy requests: %v", err)
	}

	t.Run("read shapes for absent and empty unselected lists", func(t *testing.T) {
		assertManagedListReadShapes(t, client)
	})
	t.Run("list order decides priority", func(t *testing.T) {
		assertManagedListOrderPriority(t, client, p.Port)
	})
	t.Run("backRulesFirst is readable and reverses priority", func(t *testing.T) {
		assertBackRulesFirst(t, p.Port)
	})
	t.Run("reqHeaders merge across selected lists", func(t *testing.T) {
		assertManagedListHeaderMerge(t, p.Port)
	})
	t.Run("write limit near and over three mebibytes", func(t *testing.T) {
		assertManagedListWriteLimit(t, client, p.Port)
	})
	t.Run("default and foreign lists stay untouched", func(t *testing.T) {
		assertManagedListIsolation(t, client, p.Port)
	})

	stop()
}

// readManagedLists 读取一次 managed list 快照，失败即终止当前测试。
func readManagedLists(t *testing.T, client *control.Client) control.ManagedLists {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	lists, failure := client.ReadManagedLists(ctx)
	if failure != nil {
		t.Fatalf("ReadManagedLists: %v", failure)
	}
	return lists
}

// writeManagedList 写入一个 named list，失败即终止当前测试。
func writeManagedList(t *testing.T, client *control.Client, name, value string, selected bool) control.ManagedLists {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	lists, failure := client.WriteManagedList(ctx, name, value, selected)
	if failure != nil {
		t.Fatalf("WriteManagedList(%s): %v", name, failure)
	}
	return lists
}

// restoreSessionBaseline 把 Session list 恢复成握手基线并保持选中。
func restoreSessionBaseline(t *testing.T, client *control.Client) {
	t.Helper()
	writeManagedList(t, client, control.ManagedSessionListName, control.HTTPSInterceptBaseline, true)
}

// assertManagedListReadShapes 覆盖“不存在”与“存在但为空且未选中”两种读回形状。
func assertManagedListReadShapes(t *testing.T, client *control.Client) {
	lists := readManagedLists(t, client)
	if len(lists.Order) == 0 || lists.Order[0] != control.DefaultListName {
		t.Fatalf("order must start with Default: %v", lists.Order)
	}
	if got := lists.List(control.ManagedSessionListName); !got.Present ||
		got.Value != control.HTTPSInterceptBaseline || !got.Selected {
		t.Fatalf("session baseline = %+v", got)
	}
	// fresh storage 里 Record list 根本不存在：没有正文，也不在顺序里。
	if got := lists.List(control.ManagedRecordActiveListName); got.Present || got.Selected {
		t.Fatalf("absent record list = %+v", got)
	}
	if index := lists.Index(control.ManagedRecordActiveListName); index != -1 {
		t.Fatalf("absent record list index = %d", index)
	}
	if !lists.AllowMultipleChoice {
		t.Fatalf("handshake must enable multi-select before two lists can be selected")
	}
	if lists.BackRulesFirst || lists.DefaultRulesDisabled {
		t.Fatalf("fresh storage flags = back=%t defaultDisabled=%t", lists.BackRulesFirst, lists.DefaultRulesDisabled)
	}

	// 存在但正文为空、未选中：Present 为 true，正文为空串，selected 为 false，并且进入顺序。
	lists = writeManagedList(t, client, control.ManagedRecordActiveListName, "", false)
	got := lists.List(control.ManagedRecordActiveListName)
	if !got.Present || got.Value != "" || got.Selected {
		t.Fatalf("empty unselected record list = %+v", got)
	}
	if lists.Index(control.ManagedRecordActiveListName) < 0 {
		t.Fatalf("empty list must appear in order: %v", lists.Order)
	}
}

// priorityRule 生成一条只区分 mock statusCode 的规则。
func priorityRule(list, code string) string {
	return list + " " + priorityHost + "/priority statusCode://" + code + "\n"
}

// priorityStatus 通过真实代理请求 priority URL，返回 Whistle 实际给出的状态码。
func priorityStatus(t *testing.T, proxyPort int) int {
	t.Helper()
	output := runCurl(t, proxyPort, "-o", "/dev/null", "-w", "%{http_code}", "http://"+priorityHost+"/priority")
	var code int
	if _, err := fmt.Sscanf(strings.TrimSpace(output), "%d", &code); err != nil {
		t.Fatalf("unexpected curl output %q: %v", output, err)
	}
	return code
}

// assertManagedListOrderPriority 验证“排在前面的 list 对同一 URL 胜出”，以及换序后结果随之变化。
func assertManagedListOrderPriority(t *testing.T, client *control.Client, proxyPort int) {
	t.Cleanup(func() { restoreSessionBaseline(t, client) })

	writeManagedList(t, client, control.ManagedRecordActiveListName, priorityRule("", "418"), true)
	writeManagedList(t, client, control.ManagedSessionListName, control.HTTPSInterceptBaseline+priorityRule("", "419"), true)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	lists, failure := client.MoveManagedListBefore(ctx, control.ManagedRecordActiveListName, control.ManagedSessionListName)
	cancel()
	if failure != nil {
		t.Fatalf("MoveManagedListBefore: %v", failure)
	}
	if lists.Index(control.ManagedRecordActiveListName) >= lists.Index(control.ManagedSessionListName) {
		t.Fatalf("record list must be ordered first: %v", lists.Order)
	}
	if code := priorityStatus(t, proxyPort); code != 418 {
		t.Fatalf("record list must win when it is first: status=%d", code)
	}

	ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
	lists, failure = client.MoveManagedListToTop(ctx, control.ManagedSessionListName)
	cancel()
	if failure != nil {
		t.Fatalf("MoveManagedListToTop: %v", failure)
	}
	if lists.Index(control.ManagedSessionListName) != 1 {
		t.Fatalf("session list must be first after move-top: %v", lists.Order)
	}
	if code := priorityStatus(t, proxyPort); code != 419 {
		t.Fatalf("session list must win after reorder: status=%d", code)
	}
}

// assertBackRulesFirst 验证 backRulesFirst 的读回与它对优先级的影响。
//
// 产品不写入该设置（ADR 0017 R21 把它当作 capability drift），所以这里用原始 control 请求打开，再用
// 适配器读回；结束后一定复位，避免污染同一实例上的后续 subtest。
func assertBackRulesFirst(t *testing.T, proxyPort int) {
	client := controlClientFor(t, proxyPort)
	t.Cleanup(func() { setBackRulesFirst(t, proxyPort, false) })

	writeManagedList(t, client, control.ManagedRecordActiveListName, priorityRule("", "418"), true)
	writeManagedList(t, client, control.ManagedSessionListName, control.HTTPSInterceptBaseline+priorityRule("", "419"), true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	_, failure := client.MoveManagedListBefore(ctx, control.ManagedRecordActiveListName, control.ManagedSessionListName)
	cancel()
	if failure != nil {
		t.Fatalf("MoveManagedListBefore: %v", failure)
	}
	if lists := readManagedLists(t, client); lists.BackRulesFirst {
		t.Fatalf("backRulesFirst must default to false")
	}
	if code := priorityStatus(t, proxyPort); code != 418 {
		t.Fatalf("default priority: status=%d", code)
	}

	setBackRulesFirst(t, proxyPort, true)
	if lists := readManagedLists(t, client); !lists.BackRulesFirst {
		t.Fatalf("backRulesFirst must be read back as true")
	}
	if code := priorityStatus(t, proxyPort); code != 419 {
		t.Fatalf("backRulesFirst must reverse list priority: status=%d", code)
	}

	setBackRulesFirst(t, proxyPort, false)
	if lists := readManagedLists(t, client); lists.BackRulesFirst {
		t.Fatalf("backRulesFirst must be read back as false after reset")
	}
	if code := priorityStatus(t, proxyPort); code != 418 {
		t.Fatalf("priority must return to normal after reset: status=%d", code)
	}
}

// assertManagedListHeaderMerge 验证同一请求命中两份 list 的 reqHeaders 时的原生合并行为。
//
// 2.10.9 实测：不同 header name 全部合并（两份 list 的 header 都到上游）；同名 header 由排在前面的
// list 决定取值。这是 Whistle 原生行为，不是 w2x 的适配。
func assertManagedListHeaderMerge(t *testing.T, proxyPort int) {
	client := controlClientFor(t, proxyPort)
	t.Cleanup(func() { restoreSessionBaseline(t, client) })

	echo := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		response.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(response).Encode(map[string]string{
			"x-record":  request.Header.Get("X-Record"),
			"x-session": request.Header.Get("X-Session"),
			"x-shared":  request.Header.Get("X-Shared"),
		})
	}))
	t.Cleanup(echo.Close)
	target, ok := echo.Listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("unexpected echo listener %T", echo.Listener.Addr())
	}
	pattern := fmt.Sprintf("127.0.0.1:%d", target.Port)

	recordBody := pattern + " reqHeaders://x-record=1\n" +
		pattern + " reqHeaders://x-shared=record\n"
	sessionBody := control.HTTPSInterceptBaseline +
		pattern + " reqHeaders://x-session=1\n" +
		pattern + " reqHeaders://x-shared=session\n"
	writeManagedList(t, client, control.ManagedRecordActiveListName, recordBody, true)
	writeManagedList(t, client, control.ManagedSessionListName, sessionBody, true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	_, failure := client.MoveManagedListBefore(ctx, control.ManagedRecordActiveListName, control.ManagedSessionListName)
	cancel()
	if failure != nil {
		t.Fatalf("MoveManagedListBefore: %v", failure)
	}

	merged := echoedHeaders(t, proxyPort, fmt.Sprintf("http://127.0.0.1:%d/merge", target.Port))
	if merged["x-record"] != "1" || merged["x-session"] != "1" {
		t.Fatalf("distinct reqHeaders from both lists must all be applied: %+v", merged)
	}
	if merged["x-shared"] != "record" {
		t.Fatalf("same-name reqHeaders must come from the first list: %+v", merged)
	}

	ctx, cancel = context.WithTimeout(context.Background(), 10*time.Second)
	_, failure = client.MoveManagedListToTop(ctx, control.ManagedSessionListName)
	cancel()
	if failure != nil {
		t.Fatalf("MoveManagedListToTop: %v", failure)
	}
	merged = echoedHeaders(t, proxyPort, fmt.Sprintf("http://127.0.0.1:%d/merge", target.Port))
	if merged["x-shared"] != "session" {
		t.Fatalf("same-name reqHeaders must follow the new list order: %+v", merged)
	}
	if merged["x-record"] != "1" || merged["x-session"] != "1" {
		t.Fatalf("merge must still apply both lists after reorder: %+v", merged)
	}
}

// assertManagedListWriteLimit 验证写入正文在 3 MiB 边界上的行为。
//
// 三个事实：正好等于上限的 form 被 Whistle 接受；超过上限一个字节在本适配器预检处失败且不发请求；
// 绕过适配器直接发送时 Whistle 返回 413，说明本地预检与上游上限一致。
func assertManagedListWriteLimit(t *testing.T, client *control.Client, proxyPort int) {
	const name = control.ManagedRecordActiveListName
	prefix := len("name=") + len(name) + len("&value=")
	atLimit := strings.Repeat("a", control.MaxManagedListFormBytes-prefix)
	overLimit := atLimit + "a"
	t.Cleanup(func() { writeManagedList(t, client, name, "", false) })

	lists := writeManagedList(t, client, name, atLimit, false)
	if got := lists.List(name); !got.Present || len(got.Value) != len(atLimit) || got.Value != atLimit {
		t.Fatalf("write at limit did not round-trip: present=%t len=%d", got.Present, len(got.Value))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	_, failure := client.WriteManagedList(ctx, name, overLimit, false)
	cancel()
	if failure == nil || failure.Kind != control.FailureLimit || failure.Reason != control.ReasonManagedListFormTooLarge {
		t.Fatalf("over-limit write failure = %+v", failure)
	}
	if failure.Maximum != control.MaxManagedListFormBytes || failure.Actual != control.MaxManagedListFormBytes+1 {
		t.Fatalf("limit details = %+v", failure)
	}
	if got := readManagedLists(t, client).List(name); len(got.Value) != len(atLimit) {
		t.Fatalf("rejected write must not change the list: len=%d", len(got.Value))
	}

	// 绕过适配器证明 Whistle 自己的边界就是 3 MiB：body-parser 在进入 handler 之前返回 413。
	if status := postControlRaw(t, proxyPort, "/cgi-bin/rules/add",
		"name="+url.QueryEscape(name)+"&value="+url.QueryEscape(overLimit)); status != http.StatusRequestEntityTooLarge {
		t.Fatalf("whistle must reject over-limit form with 413, got %d", status)
	}
	if got := readManagedLists(t, client).List(name); len(got.Value) != len(atLimit) {
		t.Fatalf("413 must not change the list: len=%d", len(got.Value))
	}
}

// assertManagedListIsolation 验证写入与 select/unselect 不改动 Default 和别的非 w2x list。
func assertManagedListIsolation(t *testing.T, client *control.Client, proxyPort int) {
	t.Cleanup(func() { restoreSessionBaseline(t, client) })

	const foreignName = "w2x-it-foreign-list"
	const defaultBody = "default.managed-list.test/x statusCode://500\n"
	const foreignBody = "foreign.managed-list.test/x statusCode://501\n"
	postControlRaw(t, proxyPort, "/cgi-bin/rules/add", "name=Default&value="+url.QueryEscape(defaultBody))
	postControlRaw(t, proxyPort, "/cgi-bin/rules/add", "name="+foreignName+"&value="+url.QueryEscape(foreignBody))

	before := readManagedLists(t, client)
	if got := before.List(control.DefaultListName); got.Value != defaultBody || !got.Selected {
		t.Fatalf("default before = %+v", got)
	}
	if got := before.List(foreignName); !got.Present || got.Value != foreignBody || got.Selected {
		t.Fatalf("foreign before = %+v", got)
	}

	writeManagedList(t, client, control.ManagedRecordActiveListName, priorityRule("", "418"), true)
	writeManagedList(t, client, control.ManagedSessionListName, control.HTTPSInterceptBaseline+priorityRule("", "419"), true)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, failure := client.MoveManagedListToTop(ctx, control.ManagedRecordActiveListName); failure != nil {
		t.Fatalf("MoveManagedListToTop: %v", failure)
	}
	if _, failure := client.MoveManagedListBefore(ctx, control.ManagedRecordActiveListName, control.ManagedSessionListName); failure != nil {
		t.Fatalf("MoveManagedListBefore: %v", failure)
	}
	if _, failure := client.UnselectManagedList(ctx, control.ManagedRecordActiveListName, priorityRule("", "418")); failure != nil {
		t.Fatalf("UnselectManagedList: %v", failure)
	}
	writeManagedList(t, client, control.ManagedRecordActiveListName, "", false)

	after := readManagedLists(t, client)
	if got := after.List(control.DefaultListName); got.Value != defaultBody || !got.Selected || after.DefaultRulesDisabled {
		t.Fatalf("default after = %+v disabled=%t", got, after.DefaultRulesDisabled)
	}
	if got := after.List(foreignName); !got.Present || got.Value != foreignBody || got.Selected {
		t.Fatalf("foreign after = %+v", got)
	}
	if got := after.List(control.ManagedRecordActiveListName); !got.Present || got.Value != "" || got.Selected {
		t.Fatalf("record after = %+v", got)
	}
	if got := after.List(control.ManagedSessionListName); got.Value != control.HTTPSInterceptBaseline+priorityRule("", "419") {
		t.Fatalf("session after = %+v", got)
	}
}

// runCurl 通过托管实例的代理发一次真实请求，返回 stdout。
//
// `--noproxy ""` 必须显式给出：宿主机常把 127.0.0.1 放进 no_proxy，curl 会因此绕过代理直连上游，
// 让“规则是否生效”的断言变成假通过。
func runCurl(t *testing.T, proxyPort int, args ...string) string {
	t.Helper()
	base := []string{"-s", "--max-time", "15", "-x", fmt.Sprintf("127.0.0.1:%d", proxyPort), "--noproxy", ""}
	command := exec.Command("curl", append(base, args...)...)
	output, err := command.Output()
	if err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			t.Fatalf("curl failed: %v stderr=%s", err, exitError.Stderr)
		}
		t.Fatalf("curl failed: %v", err)
	}
	return string(output)
}

// echoedHeaders 取回上游 echo 服务看到的自定义 header。
func echoedHeaders(t *testing.T, proxyPort int, target string) map[string]string {
	t.Helper()
	output := runCurl(t, proxyPort, target)
	var merged map[string]string
	if err := json.Unmarshal([]byte(output), &merged); err != nil {
		t.Fatalf("echo body %q: %v", output, err)
	}
	return merged
}

// controlClientFor 建立指向已启动实例的 control 客户端。
func controlClientFor(t *testing.T, port int) *control.Client {
	t.Helper()
	client, err := control.New(port)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	return client
}

// setBackRulesFirst 用原始 control 请求开关 backRulesFirst。
//
// 产品不写入该设置，因此这里不经过适配器；body 固定为 `backRulesFirst=1|0`，与 2.10.9
// cgi-bin/rules/enable-back-rules-first.js 的判定 `req.body.backRulesFirst === '1'` 一致。
func setBackRulesFirst(t *testing.T, port int, enabled bool) {
	t.Helper()
	value := "0"
	if enabled {
		value = "1"
	}
	if status := postControlRaw(t, port, "/cgi-bin/rules/enable-back-rules-first", "backRulesFirst="+value); status != http.StatusOK {
		t.Fatalf("enable-back-rules-first status = %d", status)
	}
}

// postControlRaw 直接向 control API 发一次 urlencoded POST（绕过适配器的限额与校验），返回状态码。
func postControlRaw(t *testing.T, port int, path, body string) int {
	t.Helper()
	client := &http.Client{
		// 显式禁用代理：control API 必须直连 127.0.0.1，不能被宿主机的 HTTP_PROXY 带走。
		Transport: &http.Transport{Proxy: nil},
		Timeout:   30 * time.Second,
	}
	request, err := http.NewRequest("POST", fmt.Sprintf("http://127.0.0.1:%d%s", port, path), bytes.NewReader([]byte(body)))
	if err != nil {
		t.Fatalf("build raw request: %v", err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("raw control request: %v", err)
	}
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatalf("drain raw response: %v", err)
	}
	_ = response.Body.Close()
	return response.StatusCode
}
