//go:build integration && unix

// Package getdata_test 的集成契约测试只在显式 `go test -tags integration` 且目标平台
// 为 Unix-like（macOS/Linux）时编译：子进程组清理依赖 syscall.Kill/Setpgid。
// 其他平台需要另行实现等价的所有权与清理机制，不能跳过清理直接运行。
//
// 这些测试用隔离 HOME/WHISTLE_PATH 启动真实 Whistle 2.10.9，验证适配器依赖的私有
// get-data 行为。它们不触碰用户已有的 Whistle 实例、~/.WhistleAppData 或 ~/.w2x，
// 也不通过 w2 start 后台模式运行；Whistle 是本测试进程的直接子进程，测试结束必须
// 停止、Wait 并删除临时目录。
package getdata_test

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"w2x/internal/whistle/getdata"
)

const (
	whistleVersion       = "2.10.9"
	readyMarker          = "W2X_WHISTLE_READY"
	startReadyTimeout    = 45 * time.Second
	stopTimeout          = 10 * time.Second
	contractQueryTimeout = 10 * time.Second
)

// whistleInstance 是测试拥有的 Whistle 直接子进程。
type whistleInstance struct {
	controlURL string
	proxyURL   *url.URL
	root       string
	cmd        *exec.Cmd
	output     *processOutput
	exited     chan struct{}
	waitErr    error
}

// processOutput 收集子进程 stdout/stderr，失败时贴出以便诊断启动问题。
type processOutput struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (o *processOutput) append(line string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.buf.WriteString(line)
	o.buf.WriteByte('\n')
}

func (o *processOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

// whistleOptions 是探针需要覆盖的启动参数；零值等于检查点 1 契约测试使用的配置。
type whistleOptions struct {
	// requestCacheSize 是 Whistle 的 reqCacheSize；0 表示用 600。
	//
	// 600 就是 2.10.9 能用的最小值：lib/util/data-server.js 在模块加载时把小于 600 的值钳成 600，
	// 而 lib/index.js 是在 config.extend(options) 之后才 require 它。所以触发缓存清理必须真的灌
	// 3×600=1800 条以上，不能靠调小容量省时间。
	requestCacheSize int
	// allowMultipleChoice 打开“多份 named list 可同时 selected”。
	//
	// 探针要同时观测 Session list 与 Record list 的规则命中，两个 list 必须同时生效；
	// 生产装配也是这么配置的（plan.ConfigPayload 固定 true），所以这里不是放宽条件。
	allowMultipleChoice bool
	// rulesEnabled 让规则真正参与解析（对应 disableAllRules=false）。
	//
	// 检查点 1 的契约测试不写规则，因此默认仍是 disableAllRules=true（启动更快、不受外部
	// 规则状态影响）；需要观测 rules 字段/规则效果的探针必须显式打开。生产装配固定为
	// disableAllRules=false（plan.ConfigPayload），所以这不是放宽条件。
	rulesEnabled bool
	// port 非 0 时复用指定 loopback 端口，0 表示临时取一个空闲端口。
	//
	// 检查点 4 的“换实例”探针要验证同一端口上停旧实例、起新实例时 get-data 的表现，
	// 复用端口才能区分“端口变了”和“实例变了”。
	port int
	// storage 非空时复用指定 storage 名，空表示按时间戳生成唯一名字。
	//
	// 重启探针用同一个 storage 模拟同一 Session 的重启，这样身份字段里只有进程相关信息变化。
	storage string
}

// startWhistle 从 PATH 上的 w2 找到 Whistle 2.10.9，并用直接子进程方式启动它。
//
// 版本或布局不符合支持矩阵时 skip，并说明原因；启动失败则是测试失败，不伪装成 skip。
func startWhistle(t *testing.T) *whistleInstance {
	t.Helper()
	return startWhistleWithOptions(t, whistleOptions{})
}

// startWhistleWithOptions 按给定启动参数启动测试实例。
func startWhistleWithOptions(t *testing.T, options whistleOptions) *whistleInstance {
	t.Helper()
	cacheSize := options.requestCacheSize
	if cacheSize <= 0 {
		cacheSize = 600
	}
	w2Path, err := exec.LookPath("w2")
	if err != nil {
		t.Skipf("integration: PATH 上没有 w2，跳过真实 Whistle 契约测试: %v", err)
	}
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("integration: 找不到 node，无法启动 w2 脚本: %v", err)
	}
	root, err := os.MkdirTemp("", "w2x-getdata-")
	if err != nil {
		t.Fatalf("create temp root: %v", err)
	}
	// 先注册目录清理，保证即使版本检查/启动失败也不留临时目录。
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Errorf("remove temp dir %s: %v", root, err)
			return
		}
		if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("temp dir still exists after cleanup: %s (%v)", root, err)
		}
	})
	homeDir := filepath.Join(root, "home")
	whistleDir := filepath.Join(root, "whistle")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatalf("create isolated HOME: %v", err)
	}
	if err := os.MkdirAll(whistleDir, 0o700); err != nil {
		t.Fatalf("create isolated WHISTLE_PATH: %v", err)
	}
	// 版本检查也使用隔离环境，避免 w2 在调用方 HOME 下创建 starting 数据。
	version := commandOutput(t, root, w2Path, "--version")
	if version != whistleVersion {
		t.Skipf("integration: w2 版本是 %q，支持矩阵只有 %s，跳过", version, whistleVersion)
	}
	packageRoot := whistlePackageRoot(t, w2Path)

	port := options.port
	if port <= 0 {
		port = freePort(t)
	}
	storage := options.storage
	if storage == "" {
		storage = "w2x-getdata-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	runnerPath := filepath.Join(root, "whistle-runner.js")
	if err := os.WriteFile(runnerPath, []byte(whistleRunner), 0o600); err != nil {
		t.Fatalf("write whistle runner: %v", err)
	}
	cmd := exec.Command(
		nodePath, runnerPath, packageRoot, root, strconv.Itoa(port), storage,
		strconv.Itoa(cacheSize), strconv.FormatBool(options.allowMultipleChoice),
		strconv.FormatBool(options.rulesEnabled),
	)
	cmd.Env = isolatedEnv(root)
	// 独立进程组：Whistle 会通过 pfork 启动 service 子进程，停止时必须连同后代一起
	// 结束，否则残留进程会在临时目录删除后重新创建文件。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	output := &processOutput{}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatalf("stderr pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start whistle: %v", err)
	}
	instance := &whistleInstance{
		controlURL: "http://127.0.0.1:" + strconv.Itoa(port),
		root:       root,
		cmd:        cmd,
		output:     output,
		exited:     make(chan struct{}),
	}
	go func() {
		instance.waitErr = cmd.Wait()
		close(instance.exited)
	}()
	// 进程清理必须在目录删除之前执行：t.Cleanup 是 LIFO，先注册目录、后注册进程。
	t.Cleanup(func() { instance.stop(t) })

	ready := make(chan struct{})
	var once sync.Once
	go scanLines(stdout, output, func(line string) {
		if strings.Contains(line, readyMarker) {
			once.Do(func() { close(ready) })
		}
	})
	go scanLines(stderr, output, nil)

	select {
	case <-ready:
	case <-instance.exited:
		t.Fatalf("Whistle 在 ready 前退出: %v\n%s", instance.waitErr, output.String())
	case <-time.After(startReadyTimeout):
		instance.stop(t)
		t.Fatalf("Whistle 在 %s 内未 ready\n%s", startReadyTimeout, output.String())
	}
	proxyURL, err := url.Parse(instance.controlURL)
	if err != nil {
		t.Fatalf("parse proxy url: %v", err)
	}
	instance.proxyURL = proxyURL
	return instance
}

// stop 停止整个进程组并确认已经 Wait；超时先 SIGTERM 再 SIGKILL。
//
// 只看父进程退出不够：Whistle 的 pfork service 子进程可能比父进程活得久。
// 必须等待进程组消失后才能删除临时目录，否则子进程会重新创建文件。
func (w *whistleInstance) stop(t *testing.T) {
	t.Helper()
	pgid := w.cmd.Process.Pid
	groupAlive := func() bool {
		err := syscall.Kill(-pgid, 0)
		return err == nil || errors.Is(err, syscall.EPERM)
	}
	signalGroup := func(signal syscall.Signal) {
		if err := syscall.Kill(-pgid, signal); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("signal whistle process group %d: %v", pgid, err)
		}
	}
	waitGroupGone := func(timeout time.Duration) bool {
		deadline := time.Now().Add(timeout)
		for groupAlive() && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		return !groupAlive()
	}

	if groupAlive() {
		signalGroup(syscall.SIGTERM)
	}
	select {
	case <-w.exited:
	case <-time.After(stopTimeout):
		signalGroup(syscall.SIGKILL)
		<-w.exited
	}
	if !waitGroupGone(stopTimeout) {
		signalGroup(syscall.SIGKILL)
		if !waitGroupGone(2 * time.Second) {
			t.Errorf("Whistle process group %d still alive after SIGKILL", pgid)
		}
	}
	if w.cmd.ProcessState == nil {
		t.Errorf("Whistle process state missing after Wait")
		return
	}
	if err := syscall.Kill(w.cmd.Process.Pid, 0); err == nil {
		t.Errorf("Whistle process %d still alive after Wait", w.cmd.Process.Pid)
	} else if !errors.Is(err, syscall.ESRCH) {
		t.Errorf("check whistle process %d: %v", w.cmd.Process.Pid, err)
	}
}

// whistleRunner 是子进程入口：直接调用 whistle 模块并打印 ready 标记。
//
// 不使用 `w2 run`，因为该命令可能写入系统代理/安装根 CA；这里只启动代理监听。
const whistleRunner = `
const http = require('http');
const fs = require('fs');
const path = require('path');
const packageRoot = process.argv[2];
const root = process.argv[3];
const port = Number(process.argv[4]);
const storage = process.argv[5];
const reqCacheSize = Number(process.argv[6]) || 600;
const allowMultipleChoice = process.argv[7] === 'true';
const rulesEnabled = process.argv[8] === 'true';
process.env.HOME = path.join(root, 'home');
process.env.WHISTLE_PATH = path.join(root, 'whistle');
fs.mkdirSync(process.env.HOME, { recursive: true });
fs.mkdirSync(process.env.WHISTLE_PATH, { recursive: true });
const whistle = require(packageRoot);
const server = http.createServer();
server.listen(port, '127.0.0.1', () => {
  whistle({
    server,
    port,
    host: '127.0.0.1',
    storage,
    reqCacheSize,
    allowMultipleChoice,
    noGlobalPlugins: true,
    disableAllPlugins: true,
    disableAllRules: !rulesEnabled
  }, () => {
    process.stdout.write('` + readyMarker + `\n');
  });
});
`

// whistlePackageRoot 从 w2 可执行文件反推 whistle 包根目录，并复核 package.json 版本。
func whistlePackageRoot(t *testing.T, w2Path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(w2Path)
	if err != nil {
		t.Skipf("integration: 无法解析 w2 符号链接 %s: %v", w2Path, err)
	}
	if filepath.Base(resolved) != "whistle.js" {
		t.Skipf("integration: 未识别的 w2 布局: %s", resolved)
	}
	packageRoot := filepath.Dir(filepath.Dir(resolved))
	raw, err := os.ReadFile(filepath.Join(packageRoot, "package.json"))
	if err != nil {
		t.Skipf("integration: 读取 whistle package.json 失败: %v", err)
	}
	var pkg struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		t.Skipf("integration: whistle package.json 非法: %v", err)
	}
	if pkg.Name != "whistle" || pkg.Version != whistleVersion {
		t.Skipf("integration: w2 指向 %s@%s，不是 whistle@%s", pkg.Name, pkg.Version, whistleVersion)
	}
	return packageRoot
}

// commandOutput 执行一次短命令并返回去空白的 stdout；失败用 skip 说明环境问题。
func commandOutput(t *testing.T, root, name string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, name, args...)
	command.Env = isolatedEnv(root)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Skipf("integration: %s %s 执行失败: %v (%s)", name, strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return strings.TrimSpace(string(output))
}

// isolatedEnv 去掉调用方的 HOME/WHISTLE_PATH，再指向本次临时目录。
func isolatedEnv(root string) []string {
	env := make([]string, 0, len(os.Environ())+3)
	for _, entry := range os.Environ() {
		key := entry
		if index := strings.IndexByte(entry, '='); index >= 0 {
			key = entry[:index]
		}
		switch key {
		case "HOME", "WHISTLE_PATH", "WHISTLE_DISABLE_UPDATE", "PFORK_MODE":
			continue
		}
		env = append(env, entry)
	}
	env = append(env,
		"HOME="+filepath.Join(root, "home"),
		"WHISTLE_PATH="+filepath.Join(root, "whistle"),
		"WHISTLE_DISABLE_UPDATE=1",
		// pfork 默认把 service 子进程 detached 到新会话，父进程退出后仍会存活。
		// bind 模式让子进程留在本测试的进程组里，清理时可以整组停止。
		"PFORK_MODE=bind",
	)
	return env
}

// freePort 取一个当前空闲的 loopback 端口；Whistle 启动失败会在 ready 阶段暴露。
func freePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatalf("release port: %v", err)
	}
	return port
}

func scanLines(reader io.Reader, output *processOutput, onLine func(string)) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	for scanner.Scan() {
		line := scanner.Text()
		output.append(line)
		if onLine != nil {
			onLine(line)
		}
	}
}

// contractClient 构造使用默认时限的真实 Whistle 客户端。
func contractClient(t *testing.T, instance *whistleInstance) *getdata.Client {
	t.Helper()
	client, err := getdata.New(getdata.Options{ControlURL: instance.controlURL})
	if err != nil {
		t.Fatalf("construct getdata client: %v", err)
	}
	return client
}

// proxyClient 返回走 Whistle 代理的 HTTP 客户端，目标只能是本地 fixture。
func proxyClient(t *testing.T, instance *whistleInstance) *http.Client {
	t.Helper()
	transport := &http.Transport{Proxy: http.ProxyURL(instance.proxyURL)}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: contractQueryTimeout}
}

// fixtureServer 是本地目标服务，测试不访问外网。
func fixtureServer(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.HasPrefix(r.URL.Path, "/chunked"):
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("chunk-1:"))
			w.(http.Flusher).Flush()
			time.Sleep(30 * time.Millisecond)
			_, _ = w.Write([]byte("chunk-2:" + r.URL.RawQuery))
		case strings.HasPrefix(r.URL.Path, "/gzip"):
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Encoding", "gzip")
			writer := gzip.NewWriter(w)
			_, _ = writer.Write([]byte("gzip-body:" + r.URL.RawQuery))
			_ = writer.Close()
		default:
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("resp:" + r.Method + ":" + r.URL.RequestURI() + ":" + string(body)))
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// fetchViaProxy 发一个请求并返回响应体，确保状态码正常。
func fetchViaProxy(t *testing.T, client *http.Client, method, target string, body []byte, headers map[string]string) []byte {
	t.Helper()
	request, err := http.NewRequest(method, target, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build proxied request: %v", err)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("proxied request %s: %v", target, err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read proxied response: %v", err)
	}
	if response.StatusCode >= 400 {
		t.Fatalf("proxied request %s returned %d", target, response.StatusCode)
	}
	return payload
}

// discover 执行一次真实发现请求。
func discover(t *testing.T, client *getdata.Client, cursor string, count int, filter *getdata.Filter) *getdata.Response {
	t.Helper()
	request, err := getdata.NewDiscoverRequest(cursor, count, filter)
	if err != nil {
		t.Fatalf("construct discover: %v", err)
	}
	response, err := client.Do(context.Background(), request)
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	return response
}

// refresh 执行一次已知 ID 刷新。
func refresh(t *testing.T, client *getdata.Client, ids []string, statuses []string) *getdata.Response {
	t.Helper()
	request, err := getdata.NewRefreshRequest(ids, statuses)
	if err != nil {
		t.Fatalf("construct refresh: %v", err)
	}
	response, err := client.Do(context.Background(), request)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	return response
}

// composerProbe 执行一次终态时间探针。
func composerProbe(t *testing.T, client *getdata.Client, id string) *getdata.Response {
	t.Helper()
	request, err := getdata.NewComposerTimeRequest(id)
	if err != nil {
		t.Fatalf("construct composer probe: %v", err)
	}
	response, err := client.Do(context.Background(), request)
	if err != nil {
		t.Fatalf("composer probe: %v", err)
	}
	return response
}

// rawGetData 直接请求 get-data，用于验证适配器拒绝的危险组合在上游的真实行为。
func rawGetData(t *testing.T, controlURL, rawQuery string) map[string]any {
	t.Helper()
	httpClient := &http.Client{Timeout: contractQueryTimeout}
	response, err := httpClient.Get(controlURL + "/cgi-bin/get-data?" + rawQuery)
	if err != nil {
		t.Fatalf("raw get-data: %v", err)
	}
	defer response.Body.Close()
	decoder := json.NewDecoder(response.Body)
	decoder.UseNumber()
	var body map[string]any
	if err := decoder.Decode(&body); err != nil {
		t.Fatalf("decode raw get-data: %v", err)
	}
	data, ok := body["data"].(map[string]any)
	if !ok {
		t.Fatalf("raw get-data missing data object: %v", body)
	}
	return data
}

// recordIDsByPath 用一次全量读取把 fixture 路径映射到 Whistle ID。
func recordIDsByPath(t *testing.T, client *getdata.Client) map[string]string {
	t.Helper()
	response := discover(t, client, "0", 100, nil)
	result := make(map[string]string, len(response.Records))
	for id, record := range response.Records {
		recordedURL, ok := record.URL.Text()
		if !ok {
			t.Fatalf("full discovery record %s has no url: %+v", id, record.URL)
		}
		parsed, err := url.Parse(recordedURL)
		if err != nil {
			t.Fatalf("parse recorded url: %v", err)
		}
		result[parsed.Path] = id
	}
	return result
}

// mustString 断言字段是字符串并返回它。
func mustString(t *testing.T, value getdata.Field) string {
	t.Helper()
	text, ok := value.Text()
	if !ok {
		t.Fatalf("expected string field, got %+v", value)
	}
	return text
}

// mustNumber 断言字段是数字并返回它。
func mustNumber(t *testing.T, value getdata.Field) float64 {
	t.Helper()
	number, ok := value.Number()
	if !ok {
		t.Fatalf("expected number field, got %+v", value)
	}
	return number
}

// haveField 表示字段在响应里出现过（值可能是 null 或类型不符）。
func haveField(value getdata.Field) bool { return value.Present() }

// TestContractPaginationAndEmptyCache 验证事实 1：无过滤分页、endId 与空缓存字段缺失。
func TestContractPaginationAndEmptyCache(t *testing.T) {
	instance := startWhistle(t)
	client := contractClient(t, instance)
	fixture := fixtureServer(t)
	proxy := proxyClient(t, instance)

	empty := discover(t, client, "0", 5, nil)
	if len(empty.NewIDs) != 0 || empty.LastID != nil || empty.EndID != nil {
		t.Fatalf("empty cache response = %+v", empty)
	}
	emptyProbe, err := client.Do(context.Background(), getdata.NewEndProbeRequest())
	if err != nil {
		t.Fatalf("empty end probe: %v", err)
	}
	if emptyProbe.LastID != nil || emptyProbe.EndID != nil {
		t.Fatalf("empty end probe = %+v", emptyProbe)
	}
	t.Logf("空缓存: newIds/ids/data 存在，endId/lastId/hasNew 缺失")

	const total = 7
	for index := 0; index < total; index++ {
		fetchViaProxy(t, proxy, http.MethodGet, fmt.Sprintf("%s/plain/%02d", fixture.URL, index), nil, nil)
	}
	all := discover(t, client, "0", getdata.MaxDiscoverCount, nil)
	if len(all.NewIDs) != total {
		t.Fatalf("all ids = %d, want %d", len(all.NewIDs), total)
	}
	allIDs := all.NewIDs

	cursor := "0"
	seen := make([]string, 0, total)
	for pageIndex := 0; pageIndex < 2; pageIndex++ {
		page := discover(t, client, cursor, 3, nil)
		if len(page.NewIDs) != 3 {
			t.Fatalf("page %d ids = %v", pageIndex, page.NewIDs)
		}
		seen = append(seen, page.NewIDs...)
		if page.LastID == nil || *page.LastID != page.NewIDs[len(page.NewIDs)-1] {
			t.Fatalf("page %d lastId = %v, newIds = %v", pageIndex, page.LastID, page.NewIDs)
		}
		if page.EndID == nil || *page.EndID != allIDs[total-1] {
			t.Fatalf("page %d endId = %v, want %s", pageIndex, page.EndID, allIDs[total-1])
		}
		if page.HasNew == nil || !*page.HasNew {
			t.Fatalf("page %d hasNew = %v, want true (endId != lastId)", pageIndex, page.HasNew)
		}
		next, advanced, cursorErr := getdata.NextDiscoveryCursor(getdata.DiscoveryCursorInput{
			CurrentCursor:  cursor,
			RequestedCount: 3,
			Response:       page,
		})
		if cursorErr != nil {
			t.Fatalf("next cursor: %v", cursorErr)
		}
		if !advanced {
			t.Fatalf("page %d cursor did not advance", pageIndex)
		}
		cursor = next
	}
	tail := discover(t, client, cursor, 3, nil)
	if len(tail.NewIDs) != 1 {
		t.Fatalf("tail ids = %v", tail.NewIDs)
	}
	seen = append(seen, tail.NewIDs...)
	if tail.LastID == nil || *tail.LastID != tail.NewIDs[0] {
		t.Fatalf("tail lastId = %v", tail.LastID)
	}
	if tail.EndID == nil || *tail.EndID != tail.NewIDs[0] {
		t.Fatalf("tail endId = %v", tail.EndID)
	}
	if tail.HasNew != nil {
		t.Fatalf("tail hasNew = %v, want absent when lastId == endId", *tail.HasNew)
	}
	next, advanced, cursorErr := getdata.NextDiscoveryCursor(getdata.DiscoveryCursorInput{
		CurrentCursor:  cursor,
		RequestedCount: 3,
		Response:       tail,
	})
	if cursorErr != nil {
		t.Fatalf("tail cursor: %v", cursorErr)
	}
	if next != tail.NewIDs[0] || !advanced {
		t.Fatalf("tail cursor = %q advanced=%v, want %q", next, advanced, tail.NewIDs[0])
	}
	if strings.Join(seen, ",") != strings.Join(allIDs, ",") {
		t.Fatalf("paged ids = %v, want %v", seen, allIDs)
	}
	atEnd := discover(t, client, next, 3, nil)
	if len(atEnd.NewIDs) != 0 || atEnd.LastID != nil || atEnd.EndID == nil {
		t.Fatalf("at-tail response = %+v", atEnd)
	}
	next, advanced, cursorErr = getdata.NextDiscoveryCursor(getdata.DiscoveryCursorInput{
		CurrentCursor:  next,
		RequestedCount: 3,
		Response:       atEnd,
	})
	if cursorErr != nil {
		t.Fatalf("at-tail cursor: %v", cursorErr)
	}
	if next != allIDs[len(allIDs)-1] || advanced {
		t.Fatalf("at-tail cursor = %q advanced=%v, want unchanged", next, advanced)
	}
}

// TestContractUnknownCursorFallback 验证事实 2：游标不存在时 Whistle 的静默回退。
func TestContractUnknownCursorFallback(t *testing.T) {
	instance := startWhistle(t)
	client := contractClient(t, instance)
	fixture := fixtureServer(t)
	proxy := proxyClient(t, instance)

	for index := 0; index < 8; index++ {
		fetchViaProxy(t, proxy, http.MethodGet, fmt.Sprintf("%s/plain/%02d", fixture.URL, index), nil, nil)
	}
	full := discover(t, client, "0", getdata.MaxDiscoverCount, nil)
	ids := full.NewIDs
	if len(ids) < 6 {
		t.Fatalf("not enough ids: %v", ids)
	}
	// 使用与真实 ID 等长的未知游标，确保命中 getIds 的 length > 6 二分回退分支。
	between := ids[2] + "0"
	for _, id := range ids {
		if id == between {
			t.Fatalf("fabricated cursor unexpectedly exists: %s", between)
		}
	}
	betweenPage := discover(t, client, between, 3, nil)
	if len(betweenPage.NewIDs) != 3 || betweenPage.NewIDs[0] != ids[3] {
		t.Fatalf("between fallback = %v, want starting at %s", betweenPage.NewIDs, ids[3])
	}
	older := "1000000000000-000"
	olderPage := discover(t, client, older, 3, nil)
	if len(olderPage.NewIDs) != 3 || olderPage.NewIDs[0] != ids[0] {
		t.Fatalf("older fallback = %v, want starting at %s", olderPage.NewIDs, ids[0])
	}
	newer := "9999999999999-000"
	newerPage := discover(t, client, newer, 3, nil)
	if len(newerPage.NewIDs) != 0 || newerPage.LastID != nil || newerPage.EndID == nil {
		t.Fatalf("newer fallback = %+v, want no ids with endId", newerPage)
	}
	shortUnknown := discover(t, client, "zzz", 3, nil)
	if len(shortUnknown.NewIDs) != 3 || shortUnknown.NewIDs[0] != ids[0] {
		t.Fatalf("short unknown fallback = %v, want restart from %s", shortUnknown.NewIDs, ids[0])
	}
	t.Logf("未知游标: between→%s, older→%s, newer→无新 ID，短游标→%s；响应没有缺口字段",
		betweenPage.NewIDs[0], olderPage.NewIDs[0], shortUnknown.NewIDs[0])
}

// TestContractURLFilterAndCursorNoLeak 验证事实 3：URL 过滤、无命中形状与分页不漏请求。
func TestContractURLFilterAndCursorNoLeak(t *testing.T) {
	instance := startWhistle(t)
	client := contractClient(t, instance)
	fixture := fixtureServer(t)
	proxy := proxyClient(t, instance)

	send := func(path string) {
		fetchViaProxy(t, proxy, http.MethodGet, fixture.URL+path, nil, nil)
	}
	send("/hit/1")
	send("/miss/1")
	send("/hit/2")
	send("/miss/2")
	send("/hit/3")
	send("/miss/3")

	filter := &getdata.Filter{URL: "/hit/"}
	page1 := discover(t, client, "0", 2, filter)
	if len(page1.NewIDs) != 2 {
		t.Fatalf("page1 ids = %v", page1.NewIDs)
	}
	if page1.LastID == nil || *page1.LastID != page1.NewIDs[1] {
		t.Fatalf("page1 lastId = %v", page1.LastID)
	}
	if page1.EndID == nil || *page1.EndID == *page1.LastID {
		t.Fatalf("page1 endId = %v, want different from lastId", page1.EndID)
	}
	if page1.HasNew == nil || !*page1.HasNew {
		t.Fatalf("page1 hasNew = %v", page1.HasNew)
	}

	// 扫描过程中插入新请求：下一页必须从 lastId 继续，不能跳过后面的命中。
	send("/miss/4")
	send("/hit/4")

	cursor, advanced, err := getdata.NextDiscoveryCursor(getdata.DiscoveryCursorInput{
		CurrentCursor:  "0",
		RequestedCount: 2,
		Filtered:       true,
		Response:       page1,
	})
	if err != nil || !advanced {
		t.Fatalf("page1 cursor: %v advanced=%v", err, advanced)
	}
	page2 := discover(t, client, cursor, 2, filter)
	if len(page2.NewIDs) != 2 {
		t.Fatalf("page2 ids = %v, want hit3+hit4", page2.NewIDs)
	}
	if page2.LastID == nil || *page2.LastID != page2.NewIDs[1] {
		t.Fatalf("page2 lastId = %v", page2.LastID)
	}
	cursor, advanced, err = getdata.NextDiscoveryCursor(getdata.DiscoveryCursorInput{
		CurrentCursor:  cursor,
		RequestedCount: 2,
		Filtered:       true,
		Response:       page2,
	})
	if err != nil || !advanced {
		t.Fatalf("page2 cursor: %v advanced=%v", err, advanced)
	}
	page3 := discover(t, client, cursor, 2, filter)
	if len(page3.NewIDs) != 0 || page3.LastID != nil || page3.EndID == nil {
		t.Fatalf("page3 = %+v, want no hits with endId only", page3)
	}

	// 全量映射用于核对过滤结果没有漏项。
	full := discover(t, client, "0", getdata.MaxDiscoverCount, nil)
	expected := make(map[string]struct{})
	for id, record := range full.Records {
		if recordedURL, ok := record.URL.Text(); ok && strings.Contains(recordedURL, "/hit/") {
			expected[id] = struct{}{}
		}
	}
	seen := make(map[string]struct{})
	for _, page := range []*getdata.Response{page1, page2, page3} {
		for _, id := range page.NewIDs {
			if _, duplicate := seen[id]; duplicate {
				t.Fatalf("duplicate hit across pages: %s", id)
			}
			seen[id] = struct{}{}
			if _, ok := expected[id]; !ok {
				t.Fatalf("filtered page returned non-matching id: %s", id)
			}
		}
	}
	if len(seen) != len(expected) || len(expected) != 4 {
		t.Fatalf("seen hits = %v, expected = %v", seen, expected)
	}

	noMatch := discover(t, client, "0", 5, &getdata.Filter{URL: "/never-matches"})
	if len(noMatch.NewIDs) != 0 || noMatch.LastID != nil || noMatch.EndID == nil {
		t.Fatalf("no-match response = %+v", noMatch)
	}

	// 请求头 name/value 同样是 Whistle 侧小写子串过滤。
	fetchViaProxy(t, proxy, http.MethodGet, fixture.URL+"/header", nil, map[string]string{"x-token": "HelloWorld"})
	headerHit := discover(t, client, "0", 5, &getdata.Filter{HeaderName: "X-TOKEN", HeaderValue: "helloworld"})
	if len(headerHit.NewIDs) == 0 {
		t.Fatalf("header filter returned no hits")
	}
	headerMiss := discover(t, client, "0", 5, &getdata.Filter{HeaderName: "X-TOKEN", HeaderValue: "not-present"})
	if len(headerMiss.NewIDs) != 0 || headerMiss.LastID != nil || headerMiss.EndID == nil {
		t.Fatalf("header miss response = %+v", headerMiss)
	}
}

// TestContractSingleLiteralIPFilterIsNoOp 验证 ip 参数在 2.10.9 单个字面 IP 下不生效。
func TestContractSingleLiteralIPFilterIsNoOp(t *testing.T) {
	instance := startWhistle(t)
	client := contractClient(t, instance)
	fixture := fixtureServer(t)
	proxy := proxyClient(t, instance)

	fetchViaProxy(t, proxy, http.MethodGet, fixture.URL+"/ip", nil, nil)
	full := discover(t, client, "0", 5, nil)
	if len(full.NewIDs) != 1 {
		t.Fatalf("unexpected records: %v", full.NewIDs)
	}
	matching := discover(t, client, "0", 5, &getdata.Filter{IP: "127.0.0.1"})
	if len(matching.NewIDs) != 1 {
		t.Fatalf("matching ip filter = %v", matching.NewIDs)
	}
	nonMatching := discover(t, client, "0", 5, &getdata.Filter{IP: "10.9.9.9"})
	if len(nonMatching.NewIDs) != 1 {
		t.Fatalf("single literal ip filter unexpectedly filtered: %v", nonMatching.NewIDs)
	}
	t.Logf("单个字面 ip 过滤不生效：ip=10.9.9.9 仍返回 %v；调用方必须在 Go 侧完整求值", nonMatching.NewIDs)
}

// TestContractStatusRefresh 验证事实 4：ids+status 省正文、删 headers 与 preLen 语义。
func TestContractStatusRefresh(t *testing.T) {
	instance := startWhistle(t)
	client := contractClient(t, instance)
	fixture := fixtureServer(t)
	proxy := proxyClient(t, instance)

	requestBody := []byte("REQBODY-abcdefghijklmnopqrstuvwxyz-0123456789")
	fetchViaProxy(t, proxy, http.MethodPost, fixture.URL+"/post", requestBody, map[string]string{"content-type": "text/plain", "x-token": "Hello"})
	full := discover(t, client, "0", 5, nil)
	if len(full.NewIDs) != 1 {
		t.Fatalf("records = %v", full.NewIDs)
	}
	id := full.NewIDs[0]
	original := full.Records[id]
	if !haveField(original.URL) || !original.Req.Headers.Present || !original.Res.Headers.Present {
		t.Fatalf("full record missing url/headers: %+v", original)
	}
	fullReqBody := mustString(t, original.Req.Body.Base64)
	fullResBody := mustString(t, original.Res.Body.Base64)

	plain := refresh(t, client, []string{id}, nil).Records[id]
	if !haveField(plain.URL) || !plain.Req.Headers.Present || !plain.Res.Headers.Present {
		t.Fatalf("status-less refresh lost fields: %+v", plain)
	}
	if mustString(t, plain.Req.Body.Base64) != fullReqBody || mustString(t, plain.Res.Body.Base64) != fullResBody {
		t.Fatalf("status-less refresh changed bodies")
	}

	bothZero := refresh(t, client, []string{id}, []string{"0-0"}).Records[id]
	if haveField(bothZero.URL) {
		t.Fatalf("status refresh kept url: %+v", bothZero.URL)
	}
	if !bothZero.Req.Headers.Present || !bothZero.Res.Headers.Present {
		t.Fatalf("status 0-0 unexpectedly removed headers")
	}
	if mustString(t, bothZero.Req.Body.Base64) != fullReqBody || mustString(t, bothZero.Res.Body.Base64) != fullResBody {
		t.Fatalf("status 0-0 unexpectedly changed bodies")
	}

	reqRemoved := refresh(t, client, []string{id}, []string{"-0"}).Records[id]
	if reqRemoved.Req.Headers.Present || reqRemoved.Req.Body.Base64.Present() {
		t.Fatalf("empty req segment should remove request headers/body: %+v", reqRemoved.Req)
	}
	if !reqRemoved.Res.Headers.Present || mustString(t, reqRemoved.Res.Body.Base64) != fullResBody {
		t.Fatalf("empty req segment changed response side: %+v", reqRemoved.Res)
	}

	suffix := refresh(t, client, []string{id}, []string{"0-4"}).Records[id]
	if haveField(suffix.URL) {
		t.Fatalf("status refresh kept url: %+v", suffix.URL)
	}
	if !suffix.Req.Headers.Present {
		t.Fatalf("0-4 should keep request side unchanged")
	}
	if suffix.Res.Headers.Present {
		t.Fatalf("partial response read should remove res headers")
	}
	if preLen := mustNumber(t, suffix.Res.Body.PreLen); preLen != 4 {
		t.Fatalf("preLen = %v, want 4", preLen)
	}
	if got := mustString(t, suffix.Res.Body.Base64); got != fullResBody[4:] {
		t.Fatalf("suffix body mismatch: got %q, want %q", got, fullResBody[4:])
	}
	if len(mustString(t, suffix.Res.Body.Base64)) != len(fullResBody)-4 {
		t.Fatalf("preLen is not a base64-character prefix length")
	}

	dropped := refresh(t, client, []string{id}, []string{"0-1000"}).Records[id]
	if dropped.Res.Headers.Present || dropped.Res.Body.Base64.Present() || dropped.Res.Body.PreLen.Present() {
		t.Fatalf("offset beyond body should remove response body without preLen: %+v", dropped.Res)
	}

	allDropped := refresh(t, client, []string{id}, []string{"1000-1000"}).Records[id]
	if allDropped.Req.Headers.Present || allDropped.Req.Body.Base64.Present() ||
		allDropped.Res.Headers.Present || allDropped.Res.Body.Base64.Present() {
		t.Fatalf("both sides should be empty: %+v", allDropped)
	}

	withMissing := refresh(t, client, []string{id, "9999999999999-000"}, []string{"0-0", "0-0"})
	if len(withMissing.MissingRefreshIDs) != 1 || withMissing.MissingRefreshIDs[0] != "9999999999999-000" {
		t.Fatalf("missing refresh ids = %v", withMissing.MissingRefreshIDs)
	}
	t.Logf("status: 0 保留该侧；空段删除 req body+headers；数字段删除该侧 headers 并返回 preLen 个 base64 字符之后的后缀；超过长度则删 body")
}

// TestContractComposerTime 验证事实 5：时间探针形状与 startTime=-1 的必要性。
func TestContractComposerTime(t *testing.T) {
	instance := startWhistle(t)
	client := contractClient(t, instance)
	proxy := proxyClient(t, instance)

	// 空缓存：目标不存在与 endId 一起缺失。
	emptyProbe := composerProbe(t, client, "9999999999999-000")
	if emptyProbe.ComposerTime != nil || emptyProbe.EndID != nil {
		t.Fatalf("empty composer probe = %+v", emptyProbe)
	}

	holdStarted := make(chan struct{})
	holdRelease := make(chan struct{})
	var startedOnce sync.Once
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(holdRelease) }) }
	holdFixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startedOnce.Do(func() { close(holdStarted) })
		<-holdRelease
		_, _ = w.Write([]byte("held-response"))
	}))
	// 先释放 handler 再 Close，避免测试提前失败时 httptest.Close 永久等待在途请求。
	t.Cleanup(func() {
		release()
		holdFixture.Close()
	})

	done := make(chan error, 1)
	go func() {
		request, err := http.NewRequest(http.MethodGet, holdFixture.URL+"/hold", nil)
		if err != nil {
			done <- err
			return
		}
		response, err := proxy.Do(request)
		if err != nil {
			done <- err
			return
		}
		_, _ = io.Copy(io.Discard, response.Body)
		done <- response.Body.Close()
	}()
	select {
	case <-holdStarted:
	case <-time.After(contractQueryTimeout):
		t.Fatalf("fixture never received in-flight request")
	}

	inflight := discover(t, client, "0", 5, nil)
	if len(inflight.NewIDs) != 1 {
		t.Fatalf("in-flight records = %v", inflight.NewIDs)
	}
	id := inflight.NewIDs[0]
	inflightRecord := inflight.Records[id]
	if inflightRecord.EndTime.Present() || inflightRecord.Res.StatusCode.Present() {
		t.Fatalf("in-flight record already terminal: %+v", inflightRecord)
	}
	inflightProbe := composerProbe(t, client, id)
	if inflightProbe.ComposerTime == nil || inflightProbe.ComposerTime.StartTime <= 0 {
		t.Fatalf("in-flight composerTime = %+v", inflightProbe.ComposerTime)
	}
	if inflightProbe.ComposerTime.EndTime != nil {
		t.Fatalf("in-flight composerTime unexpectedly has endTime: %v", *inflightProbe.ComposerTime.EndTime)
	}

	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("held request failed: %v", err)
		}
	case <-time.After(contractQueryTimeout):
		t.Fatalf("held request did not finish")
	}

	deadline := time.Now().Add(5 * time.Second)
	var terminal *getdata.ComposerTime
	for time.Now().Before(deadline) {
		probe := composerProbe(t, client, id)
		if probe.ComposerTime != nil && probe.ComposerTime.EndTime != nil {
			terminal = probe.ComposerTime
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if terminal == nil {
		t.Fatalf("composer probe never reported endTime after completion")
	}
	if terminal.RequestTime == nil || terminal.ResponseTime == nil {
		t.Fatalf("terminal composerTime missing times: %+v", terminal)
	}

	missing := composerProbe(t, client, "9999999999999-000")
	if missing.ComposerTime != nil || missing.EndID == nil {
		t.Fatalf("missing target probe = %+v, want nil composerTime with endId", missing)
	}

	// 仅传 composerReqId 时 Whistle 会按最近请求分页；这正是适配器拒绝该组合的原因。
	dangerous := rawGetData(t, instance.controlURL, "composerReqId="+url.QueryEscape(id)+"&count=5")
	dangerousNewIDs, ok := dangerous["newIds"].([]any)
	if !ok || len(dangerousNewIDs) == 0 {
		t.Fatalf("composerReqId without startTime-1 did not return recent requests: %v", dangerous)
	}
	dangerousData, ok := dangerous["data"].(map[string]any)
	if !ok {
		t.Fatalf("dangerous response missing data map")
	}
	if _, ok := dangerousData[id]; !ok {
		t.Fatalf("dangerous response did not include target record: %v", dangerousData)
	}
	safe := rawGetData(t, instance.controlURL, "startTime=-1&composerReqId="+url.QueryEscape(id))
	if safeNewIDs, ok := safe["newIds"].([]any); !ok || len(safeNewIDs) != 0 {
		t.Fatalf("startTime=-1 still returned new requests: %v", safe["newIds"])
	}
	if _, ok := safe["composerTime"].(map[string]any); !ok {
		t.Fatalf("safe composer response missing composerTime")
	}
	t.Logf("composerTime: 存在含 startTime/dns/request/response/endTime；在途无 endTime；缺失时字段省略；不带 startTime=-1 会带回最近请求与正文")
}

// TestContractResponseBodyAfterEndTime 尝试复现事实 6：endTime 已出现但正文尚未可见。
func TestContractResponseBodyAfterEndTime(t *testing.T) {
	instance := startWhistle(t)
	client := contractClient(t, instance)
	fixture := fixtureServer(t)
	proxy := proxyClient(t, instance)

	variants := []string{"/plain", "/chunked", "/gzip"}
	attempts := 0
	reproduced := 0
	for round := 0; round < 8; round++ {
		for _, variant := range variants {
			attempts++
			path := fmt.Sprintf("%s-%d-%d", variant, round, attempts)
			fetchViaProxy(t, proxy, http.MethodGet, fixture.URL+path, nil, nil)
			page := discover(t, client, "0", 100, &getdata.Filter{URL: path})
			if len(page.NewIDs) != 1 {
				t.Fatalf("%s discovery ids = %v", path, page.NewIDs)
			}
			record := page.Records[page.NewIDs[0]]
			if record.EndTime.Present() && !record.Res.Body.Base64.Present() {
				reproduced++
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) && !record.Res.Body.Base64.Present() {
					time.Sleep(10 * time.Millisecond)
					again := refresh(t, client, []string{record.ID}, nil)
					if refreshed, ok := again.Records[record.ID]; ok {
						record = refreshed
					}
				}
				t.Logf("%s: 复现 endTime=%v 时正文缺失，等待后 base64 是否出现=%v", path, record.EndTime, record.Res.Body.Base64.Present())
			}
		}
	}
	if reproduced == 0 {
		t.Skipf("未复现：本地 fixture 上 %d 次（plain/chunked/gzip）在首次读取时正文均已随 endTime 可见；"+
			"尝试方法是响应结束后立即按唯一 URL 过滤读取并检查 endTime 与 res.base64，随后 10ms 轮询 2s", attempts)
	}
	t.Logf("复现 %d/%d 次 endTime 先于正文可见", reproduced, attempts)
}
