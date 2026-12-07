//go:build integration

package rules

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

	"w2x/internal/cli"
	recordcmd "w2x/internal/commands/record"
	sessioncmd "w2x/internal/commands/session"
	valuescmd "w2x/internal/commands/values"
	"w2x/internal/config/materialize"
	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/lifecycle"
	"w2x/internal/session/provision"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/testutil/processenv"
	"w2x/internal/whistle/control"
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

// integrationEnv 准备一次真实环境：临时 HOME、临时 WHISTLE_PATH，并让 PATH 能找到工具链。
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
// `session` 与定义命令组共用同一份 Modules 定义，因此这里不会漏注册某个 leaf；`W2X_SESSION` 通过
// CLI 的 EnvLookup 注入，定义命令没有 session positional selector。
func integrationSpec(t *testing.T) cli.Spec {
	t.Helper()
	return integrationSpecWith(t, recordcmd.DefaultDeps())
}

// integrationSpecWith 用指定的 record 命令依赖组装同一棵命令树。
//
// 需要替换物化器的用例（例如复现“HEAD fence 已发布、Whistle 读回超时”的崩溃窗口）只替换 record
// 命令组，其余命令组仍走生产装配，隔离边界不变。
func integrationSpecWith(t *testing.T, recordDeps recordcmd.Deps) cli.Spec {
	t.Helper()
	return cli.Spec{
		Modules: append(
			append(
				append(
					sessioncmd.Modules(sessioncmd.DefaultDeps()),
					Modules(DefaultDeps())...,
				),
				valuescmd.Modules(valuescmd.DefaultDeps())...,
			),
			recordcmd.Modules(recordDeps)...,
		),
		Groups: []cli.Group{sessioncmd.Group(), Group(), valuescmd.Group(), recordcmd.Group()},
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

// decode 解析 envelope。
func decode(t *testing.T, stdout string) envelope {
	t.Helper()
	var value envelope
	if err := json.Unmarshal([]byte(stdout), &value); err != nil {
		t.Fatalf("decode envelope: %v (%s)", err, stdout)
	}
	return value
}

// sessionData 是 session new/start/stop 的 data 投影。
type sessionData struct {
	Changed bool `json:"changed"`
	Session struct {
		Session struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			Lifecycle string `json:"lifecycle"`
		} `json:"session"`
		Durable struct {
			StatePath  string `json:"statePath"`
			CurrentRun struct {
				Port int `json:"port"`
			} `json:"currentRun"`
			LastRun struct {
				Port int `json:"port"`
			} `json:"lastRun"`
		} `json:"durable"`
	} `json:"session"`
}

// must 执行一次 CLI 并要求成功，返回解析后的 envelope。
func must(t *testing.T, ctx context.Context, spec cli.Spec, sessionID func() string, args ...string) envelope {
	t.Helper()
	code, stdout, stderr := runIntegration(ctx, t, spec, sessionID, args...)
	if code != 0 {
		t.Fatalf("%v exit=%d stderr=%s stdout=%s", args, code, stderr, stdout)
	}
	return decode(t, stdout)
}

// rulesMutation 是 Rules mutation 的 data 投影。
type rulesMutation struct {
	Operation string `json:"operation"`
	Scope     string `json:"scope"`
	Changed   bool   `json:"changed"`
	Revision  int    `json:"revision"`
	RuleCount int    `json:"ruleCount"`
	Changes   struct {
		Added   int `json:"added"`
		Updated int `json:"updated"`
		Removed int `json:"removed"`
	} `json:"changes"`
}

// rulesList 是 `rules list` 的 JSON 数据集。
func rulesList(t *testing.T, ctx context.Context, spec cli.Spec, sessionID func() string) map[string]string {
	t.Helper()
	result := must(t, ctx, spec, sessionID, "rules", "list")
	var items []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(result.Data, &items); err != nil {
		t.Fatalf("decode rules list: %v (%s)", err, result.Data)
	}
	byName := make(map[string]string, len(items))
	for _, item := range items {
		byName[item.Name] = item.Value
	}
	return byName
}

// proxyStatus 走代理请求一次，返回 HTTP 状态码。
func proxyStatus(t *testing.T, port int, backendURL string) int {
	t.Helper()
	output := curlViaProxy(t, port, "-o", os.DevNull, "-w", "%{http_code}", backendURL)
	code, err := strconv.Atoi(strings.TrimSpace(output))
	if err != nil {
		t.Fatalf("curl status output = %q", output)
	}
	return code
}

// proxyBody 走代理请求一次，返回响应正文。
func proxyBody(t *testing.T, port int, backendURL string) string {
	t.Helper()
	return curlViaProxy(t, port, backendURL)
}

// curlViaProxy 走代理请求 backend，返回 curl 的 stdout。
func curlViaProxy(t *testing.T, port int, args ...string) string {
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

// TestIntegrationRulesValuesLifecycle 在真实 Whistle 2.10.9 上验证定义命令的完整闭环：
// rules add/update/apply/apply --merge/remove 每步 curl 生效、同内容 apply 不改 revision、
// values 两条输入路径与规则引用、离线修改经 start 收敛、外部篡改报 MANAGED_RULES_DIRTY 并由
// `rules rebuild` 修复。
func TestIntegrationRulesValuesLifecycle(t *testing.T) {
	requireProcessTable(t)
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is required for the proxy round trip")
	}
	home, whistlePath := integrationEnv(t)
	_ = whistlePath

	backend := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		// 回显 Value 注入的请求头；文件 Value 由 resAppend 追加在响应末尾。
		_, _ = response.Write([]byte("w2x-rules-ok|" + request.Header.Get("X-W2x-Value") + "|"))
	}))
	t.Cleanup(backend.Close)

	name := fmt.Sprintf("it-rules-%x", time.Now().UnixNano()&0xffffff)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	sessionID := ""
	spec := integrationSpec(t)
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
	registerSessionCleanup(t, home, sessionID)
	port := createdData.Session.Durable.CurrentRun.Port
	if port <= 0 {
		t.Fatalf("control port = %d", port)
	}

	// 1. rules add：一条 mock 规则立即生效。
	added := must(t, ctx, spec, lookup, "rules", "add", "mock-rule", "* statusCode://418")
	var addedData rulesMutation
	if err := json.Unmarshal(added.Data, &addedData); err != nil {
		t.Fatalf("decode add: %v", err)
	}
	if !addedData.Changed || addedData.Revision != 1 || addedData.RuleCount != 1 || addedData.Scope != "session" {
		t.Fatalf("add data = %+v", addedData)
	}
	if got := proxyStatus(t, port, backend.URL); got != 418 {
		t.Fatalf("proxied status after add = %d", got)
	}

	// 全局禁用规则时拒绝在线 update；不能把只写入但不生效报告成成功。
	response, err := http.PostForm(fmt.Sprintf("http://127.0.0.1:%d/cgi-bin/rules/disable-all-rules", port),
		url.Values{"disabledAllRules": {"1"}})
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("disable rules status=%d", response.StatusCode)
	}
	code, _, stderr := runIntegration(ctx, t, spec, lookup, "rules", "update", "mock-rule", "* statusCode://419")
	admissionFailure := decode(t, stderr)
	if code != 1 || admissionFailure.Error == nil || admissionFailure.Error.Code != "SESSION_RUNNING_UNHEALTHY" ||
		!strings.Contains(stderr, "RULES_DISABLED") {
		t.Fatalf("disabled update exit=%d stderr=%s", code, stderr)
	}
	unchanged := must(t, ctx, spec, lookup, "rules", "show", "mock-rule")
	var rule struct {
		Revision int    `json:"revision"`
		Value    string `json:"value"`
	}
	if err := json.Unmarshal(unchanged.Data, &rule); err != nil {
		t.Fatal(err)
	}
	if rule.Revision != 1 || rule.Value != "* statusCode://418" {
		t.Fatalf("disabled update changed canonical: %+v", rule)
	}
	response, err = http.PostForm(fmt.Sprintf("http://127.0.0.1:%d/cgi-bin/rules/disable-all-rules", port),
		url.Values{"disabledAllRules": {"0"}})
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if got := proxyStatus(t, port, backend.URL); got != 418 {
		t.Fatalf("disabled update wrote Whistle: %d", got)
	}

	// 2. rules update：整块替换后生效。
	updated := must(t, ctx, spec, lookup, "rules", "update", "mock-rule", "* statusCode://503")
	var updatedData rulesMutation
	if err := json.Unmarshal(updated.Data, &updatedData); err != nil {
		t.Fatalf("decode update: %v", err)
	}
	if !updatedData.Changed || updatedData.Revision != 2 || updatedData.Changes.Updated != 1 {
		t.Fatalf("update data = %+v", updatedData)
	}
	if got := proxyStatus(t, port, backend.URL); got != 503 {
		t.Fatalf("proxied status after update = %d", got)
	}

	// 3. rules apply（replace）：输入是完整 desired state。
	applyFile := filepath.Join(t.TempDir(), "apply.json")
	replaceBody := `{"mock-rule":"* statusCode://418"}`
	if err := os.WriteFile(applyFile, []byte(replaceBody), 0o600); err != nil {
		t.Fatalf("write apply file: %v", err)
	}
	applied := must(t, ctx, spec, lookup, "rules", "apply", applyFile)
	var appliedData rulesMutation
	if err := json.Unmarshal(applied.Data, &appliedData); err != nil {
		t.Fatalf("decode apply: %v", err)
	}
	if !appliedData.Changed || appliedData.Revision != 3 || appliedData.RuleCount != 1 {
		t.Fatalf("apply data = %+v", appliedData)
	}
	if got := proxyStatus(t, port, backend.URL); got != 418 {
		t.Fatalf("proxied status after apply = %d", got)
	}

	// 4. 同内容 apply：changed=false，revision 不变。
	repeated := must(t, ctx, spec, lookup, "rules", "apply", applyFile)
	var repeatedData rulesMutation
	if err := json.Unmarshal(repeated.Data, &repeatedData); err != nil {
		t.Fatalf("decode repeated apply: %v", err)
	}
	if repeatedData.Changed || repeatedData.Revision != 3 {
		t.Fatalf("repeated apply data = %+v", repeatedData)
	}

	// 5. rules apply --merge：保留未出现的既有规则。
	mergeFile := filepath.Join(t.TempDir(), "merge.json")
	if err := os.WriteFile(mergeFile, []byte(`{"extra":"w2x-no-such-host.invalid statusCode://429"}`), 0o600); err != nil {
		t.Fatalf("write merge file: %v", err)
	}
	merged := must(t, ctx, spec, lookup, "rules", "apply", mergeFile, "--merge")
	var mergedData rulesMutation
	if err := json.Unmarshal(merged.Data, &mergedData); err != nil {
		t.Fatalf("decode merge: %v", err)
	}
	if !mergedData.Changed || mergedData.RuleCount != 2 || mergedData.Changes.Added != 1 {
		t.Fatalf("merge data = %+v", mergedData)
	}
	if got := proxyStatus(t, port, backend.URL); got != 418 {
		t.Fatalf("proxied status after merge = %d", got)
	}

	// 6. rules remove：删除后只剩 mock-rule。
	removed := must(t, ctx, spec, lookup, "rules", "remove", "extra")
	var removedData rulesMutation
	if err := json.Unmarshal(removed.Data, &removedData); err != nil {
		t.Fatalf("decode remove: %v", err)
	}
	if !removedData.Changed || removedData.RuleCount != 1 || removedData.Changes.Removed != 1 {
		t.Fatalf("remove data = %+v", removedData)
	}

	// 7. values add：位置参数与 --file 各一条，规则用 {name} 引用。
	positions := must(t, ctx, spec, lookup, "values", "add", "flags", "X-W2x-Value: from-positional")
	var positionalData struct {
		Reference string `json:"reference"`
		Changed   bool   `json:"changed"`
	}
	if err := json.Unmarshal(positions.Data, &positionalData); err != nil {
		t.Fatalf("decode values add: %v", err)
	}
	if !positionalData.Changed || positionalData.Reference != "{w2x:session:flags}" {
		t.Fatalf("values add data = %+v", positionalData)
	}
	valueFile := filepath.Join(t.TempDir(), "flags.json")
	if err := os.WriteFile(valueFile, []byte("file-value"), 0o600); err != nil {
		t.Fatalf("write value file: %v", err)
	}
	fileAdded := must(t, ctx, spec, lookup, "values", "add", "from-file.json", "--file", valueFile)
	var fileData struct {
		Reference string `json:"reference"`
		Bytes     int    `json:"bytes"`
	}
	if err := json.Unmarshal(fileAdded.Data, &fileData); err != nil {
		t.Fatalf("decode values add --file: %v", err)
	}
	if fileData.Reference != "{w2x:session:from-file.json}" || fileData.Bytes != len("file-value") {
		t.Fatalf("values add --file data = %+v", fileData)
	}
	// 移除 mock-rule，让请求真的到达 backend；再用引用 Value 的规则注入请求头、追加响应体。
	// Whistle 只在整个操作值是 `{key}` 时读取 Value，因此规则里写公开的完整 reference。
	must(t, ctx, spec, lookup, "rules", "remove", "mock-rule")
	valueRule := "* reqHeaders://" + positionalData.Reference + " resAppend://" + fileData.Reference
	must(t, ctx, spec, lookup, "rules", "add", "value-rule", valueRule)
	if body := proxyBody(t, port, backend.URL); body != "w2x-rules-ok|from-positional|file-value" {
		t.Fatalf("proxied body with values = %q", body)
	}
	// 同一份规则在 show 里保持用户原文（相对引用不会被改写）。
	shown := must(t, ctx, spec, lookup, "rules", "show", "value-rule")
	var shownData struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(shown.Data, &shownData); err != nil {
		t.Fatalf("decode show: %v", err)
	}
	if shownData.Value != valueRule {
		t.Fatalf("show value = %q", shownData.Value)
	}
	must(t, ctx, spec, lookup, "rules", "remove", "value-rule")

	// 8. 离线修改：stop 后 update 只推进 desired，start 后收敛。
	must(t, ctx, spec, lookup, "rules", "add", "offline-rule", "* statusCode://418")
	if got := proxyStatus(t, port, backend.URL); got != 418 {
		t.Fatalf("proxied status before stop = %d", got)
	}
	stopped := must(t, ctx, spec, lookup, "session", "stop", sessionID)
	var stoppedData sessionData
	if err := json.Unmarshal(stopped.Data, &stoppedData); err != nil {
		t.Fatalf("decode stop: %v", err)
	}
	if stoppedData.Session.Session.Lifecycle != "stopped" {
		t.Fatalf("stop data = %+v", stoppedData)
	}
	offline := must(t, ctx, spec, lookup, "rules", "update", "offline-rule", "* statusCode://503")
	var offlineData rulesMutation
	if err := json.Unmarshal(offline.Data, &offlineData); err != nil {
		t.Fatalf("decode offline update: %v", err)
	}
	if !offlineData.Changed {
		t.Fatalf("offline update data = %+v", offlineData)
	}
	restarted := must(t, ctx, spec, lookup, "session", "start", sessionID)
	var restartedData sessionData
	if err := json.Unmarshal(restarted.Data, &restartedData); err != nil {
		t.Fatalf("decode start: %v", err)
	}
	if restartedData.Session.Session.Lifecycle != "running" {
		t.Fatalf("start data = %+v", restartedData)
	}
	port = restartedData.Session.Durable.CurrentRun.Port
	if got := proxyStatus(t, port, backend.URL); got != 503 {
		t.Fatalf("proxied status after restart = %d", got)
	}

	// 9. 外部篡改 Session 列表：下一次修改报 MANAGED_RULES_DIRTY，rebuild 修复。
	client, err := control.New(port)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	if _, failure := client.WriteManagedList(ctx, control.ManagedSessionListName,
		control.HTTPSInterceptBaseline+"# tampered\n", true); failure != nil {
		t.Fatalf("tamper WriteManagedList: %v", failure)
	}
	dirtyCode, _, dirtyStderr := runIntegration(ctx, t, spec, lookup, "rules", "add", "tamper-check", "* statusCode://204")
	if dirtyCode != 1 {
		t.Fatalf("drifted mutation exit=%d stderr=%s", dirtyCode, dirtyStderr)
	}
	if errCode := decode(t, dirtyStderr).Error; errCode == nil || errCode.Code != materialize.CodeManagedRulesDirty {
		t.Fatalf("drifted mutation error = %+v", errCode)
	}
	if _, stillDirty := rulesList(t, ctx, spec, lookup)["tamper-check"]; stillDirty {
		t.Fatal("a drifted mutation still committed a revision")
	}
	rebuilt := must(t, ctx, spec, lookup, "rules", "rebuild")
	var rebuildData struct {
		Changed       bool `json:"changed"`
		CheckedCount  int  `json:"checkedCount"`
		RepairedCount int  `json:"repairedCount"`
		Verified      bool `json:"verified"`
	}
	if err := json.Unmarshal(rebuilt.Data, &rebuildData); err != nil {
		t.Fatalf("decode rebuild: %v", err)
	}
	if !rebuildData.Changed || !rebuildData.Verified || rebuildData.RepairedCount < 1 {
		t.Fatalf("rebuild data = %+v", rebuildData)
	}
	if got := proxyStatus(t, port, backend.URL); got != 503 {
		t.Fatalf("proxied status after rebuild = %d", got)
	}
	lists, failure := client.ReadManagedLists(ctx)
	if failure != nil {
		t.Fatalf("ReadManagedLists: %v", failure)
	}
	list := lists.List(control.ManagedSessionListName)
	if !list.Selected || strings.Contains(list.Value, "tampered") {
		t.Fatalf("session list after rebuild = %+v", list)
	}

	// 10. 同层按 priority / 写入顺序匹配，不再按规则名匹配。
	must(t, ctx, spec, lookup, "rules", "clear")
	must(t, ctx, spec, lookup, "rules", "add", "z-first", "* statusCode://418")
	must(t, ctx, spec, lookup, "rules", "add", "a-later", "* statusCode://503")
	if got := proxyStatus(t, port, backend.URL); got != 418 {
		t.Fatalf("write-order status=%d", got)
	}
	must(t, ctx, spec, lookup, "rules", "update", "a-later", "* statusCode://503", "--priority", "999")
	if got := proxyStatus(t, port, backend.URL); got != 503 {
		t.Fatalf("priority status=%d", got)
	}
	must(t, ctx, spec, lookup, "rules", "update", "z-first", "* statusCode://429")
	must(t, ctx, spec, lookup, "rules", "update", "a-later", "* statusCode://503", "--priority", "0")
	if got := proxyStatus(t, port, backend.URL); got != 429 {
		t.Fatalf("preserved priority status=%d", got)
	}
	priorityFile := filepath.Join(t.TempDir(), "priority.json")
	if err := os.WriteFile(priorityFile, []byte(`{"z":"* statusCode://418","a":"* statusCode://503"}`), 0600); err != nil {
		t.Fatal(err)
	}
	must(t, ctx, spec, lookup, "rules", "apply", priorityFile)
	if got := proxyStatus(t, port, backend.URL); got != 418 {
		t.Fatalf("apply key-order status=%d", got)
	}
	if err := os.WriteFile(priorityFile, []byte(`{"a":"* statusCode://503","z":"* statusCode://418"}`), 0600); err != nil {
		t.Fatal(err)
	}
	must(t, ctx, spec, lookup, "rules", "apply", priorityFile)
	if got := proxyStatus(t, port, backend.URL); got != 503 {
		t.Fatalf("order-only replacement status=%d", got)
	}
	must(t, ctx, spec, lookup, "rules", "remove", "a")
	must(t, ctx, spec, lookup, "rules", "add", "a", "* statusCode://503")
	if got := proxyStatus(t, port, backend.URL); got != 418 {
		t.Fatalf("re-add status=%d", got)
	}

	// Record 独立排序，整个列表仍高于 Session（即使 Record priority=0，Session priority=999）。
	must(t, ctx, spec, lookup, "rules", "clear")
	must(t, ctx, spec, lookup, "rules", "add", "session-high", "* statusCode://401", "--priority", "999")
	must(t, ctx, spec, lookup, "record", "create", "priority-order")
	must(t, ctx, spec, lookup, "rules", "add", "z-record", "* statusCode://418", "--priority", "0", "--record", "priority-order")
	must(t, ctx, spec, lookup, "record", "start", "priority-order")
	if got := proxyStatus(t, port, backend.URL); got != 418 {
		t.Fatalf("record layer status=%d", got)
	}
	must(t, ctx, spec, lookup, "rules", "add", "a-record", "* statusCode://503", "--priority", "999", "--record", "priority-order")
	if got := proxyStatus(t, port, backend.URL); got != 503 {
		t.Fatalf("record priority status=%d", got)
	}
	must(t, ctx, spec, lookup, "rules", "update", "a-record", "* statusCode://503", "--priority", "0", "--record", "priority-order")
	if got := proxyStatus(t, port, backend.URL); got != 418 {
		t.Fatalf("record tie status=%d", got)
	}
	if err := os.WriteFile(priorityFile, []byte(`{"z-record":"* statusCode://429","new":"* statusCode://500"}`), 0600); err != nil {
		t.Fatal(err)
	}
	must(t, ctx, spec, lookup, "rules", "apply", priorityFile, "--merge", "--record", "priority-order")
	// 新规则默认 500；merge 没有把已有 z-record 的 0 改成默认值。
	if got := proxyStatus(t, port, backend.URL); got != 500 {
		t.Fatalf("record merge priority status=%d", got)
	}
	must(t, ctx, spec, lookup, "rules", "reset", "--record", "priority-order")
	if got := proxyStatus(t, port, backend.URL); got != 418 {
		t.Fatalf("record reset status=%d", got)
	}
	must(t, ctx, spec, lookup, "record", "stop", "priority-order")
	if got := proxyStatus(t, port, backend.URL); got != 401 {
		t.Fatalf("session restored status=%d", got)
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
		spec := integrationSpec(t)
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
