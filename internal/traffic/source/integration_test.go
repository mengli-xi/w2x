//go:build integration && unix

// 本文件是源层的真实 Whistle 集成用例，只在显式 `go test -tags integration` 且 Unix-like 平台编译：
// 子进程组清理依赖 syscall.Kill/Setpgid。
//
// 边界：
//   - Whistle 是本测试进程的直接子进程，使用临时 HOME / WHISTLE_PATH，不写 `~/.WhistleAppData` 或
//     `~/.w2x`，不安装根 CA，不访问外网；结束必须停止整个进程组、Wait 并删除临时目录。
//   - Session state 用本包的夹具代替：`session new` 的真实生命周期需要另一套进程/存储装配，
//     归属检查点 1 的集成用例。这里验证的是源层自己的行为（分页边界、下推、按 ID 读取、准入），
//     用的是真实 getdata 客户端 + 真实规范化，只有“目标从哪来”是夹具。
package source

import (
	"bufio"
	"context"
	"errors"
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

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/filter"
	"w2x/internal/whistle/getdata"
)

const (
	integrationWhistleVersion = "2.10.9"
	integrationReadyMarker    = "W2X_WHISTLE_READY"
	integrationStartTimeout   = 60 * time.Second
	integrationStopTimeout    = 10 * time.Second
	integrationQueryTimeout   = 20 * time.Second
)

// integrationWhistle 是测试拥有的 Whistle 直接子进程。
type integrationWhistle struct {
	controlURL string
	proxyURL   *url.URL
	root       string
	cmd        *exec.Cmd
	output     *integrationOutput
	exited     chan struct{}
	waitErr    error
}

// integrationOutput 收集子进程输出，失败时贴出来诊断启动问题。
type integrationOutput struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (o *integrationOutput) append(line string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.buf.WriteString(line)
	o.buf.WriteByte('\n')
}

func (o *integrationOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

// integrationRunner 是子进程入口：直接调用 whistle 模块并打印 ready 标记。
//
// 不使用 `w2 run`：该命令可能写入系统代理或安装根 CA。
const integrationRunner = `
const http = require('http');
const fs = require('fs');
const path = require('path');
const packageRoot = process.argv[2];
const root = process.argv[3];
const port = Number(process.argv[4]);
const storage = process.argv[5];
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
    reqCacheSize: 600,
    allowMultipleChoice: true,
    noGlobalPlugins: true,
    disableAllPlugins: true,
    disableAllRules: true
  }, () => {
    process.stdout.write('` + integrationReadyMarker + `\n');
  });
});
`

// startIntegrationWhistle 在隔离环境里启动真实 Whistle。
func startIntegrationWhistle(t *testing.T) *integrationWhistle {
	t.Helper()
	w2Path, err := exec.LookPath("w2")
	if err != nil {
		t.Skipf("integration: PATH 上没有 w2，跳过真实 Whistle 集成用例: %v", err)
	}
	nodePath, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("integration: 找不到 node，无法启动 w2 脚本: %v", err)
	}
	root, err := os.MkdirTemp("", "w2x-traffic-source-")
	if err != nil {
		t.Fatalf("create temp root: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Errorf("remove temp dir %s: %v", root, err)
		}
	})
	for _, dir := range []string{"home", "whistle"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatalf("create isolated %s: %v", dir, err)
		}
	}
	if version := integrationCommand(t, root, w2Path, "--version"); version != integrationWhistleVersion {
		t.Skipf("integration: w2 版本是 %q，支持矩阵只有 %s，跳过", version, integrationWhistleVersion)
	}
	packageRoot := integrationPackageRoot(t, w2Path)
	port := integrationFreePort(t)
	runnerPath := filepath.Join(root, "whistle-runner.js")
	if err := os.WriteFile(runnerPath, []byte(integrationRunner), 0o600); err != nil {
		t.Fatalf("write whistle runner: %v", err)
	}
	storage := "w2x-traffic-source-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	cmd := exec.Command(nodePath, runnerPath, packageRoot, root, strconv.Itoa(port), storage)
	cmd.Env = integrationEnv(root)
	// 独立进程组：Whistle 通过 pfork 启动 service 子进程，停止时必须连同后代一起结束。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	output := &integrationOutput{}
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
	instance := &integrationWhistle{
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
	t.Cleanup(func() { instance.stop(t) })

	ready := make(chan struct{})
	var once sync.Once
	go integrationScanLines(stdout, output, func(line string) {
		if strings.Contains(line, integrationReadyMarker) {
			once.Do(func() { close(ready) })
		}
	})
	go integrationScanLines(stderr, output, nil)
	select {
	case <-ready:
	case <-instance.exited:
		t.Fatalf("Whistle 在 ready 前退出: %v\n%s", instance.waitErr, output.String())
	case <-time.After(integrationStartTimeout):
		t.Fatalf("Whistle 在 %s 内未 ready\n%s", integrationStartTimeout, output.String())
	}
	proxyURL, err := url.Parse(instance.controlURL)
	if err != nil {
		t.Fatalf("parse proxy url: %v", err)
	}
	instance.proxyURL = proxyURL
	return instance
}

// stop 停止整个进程组并确认已经 Wait。
func (w *integrationWhistle) stop(t *testing.T) {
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
	case <-time.After(integrationStopTimeout):
		signalGroup(syscall.SIGKILL)
		<-w.exited
	}
	if !waitGroupGone(integrationStopTimeout) {
		signalGroup(syscall.SIGKILL)
		waitGroupGone(2 * time.Second)
	}
}

// integrationPackageRoot 从 w2 可执行文件反推 whistle 包根目录并复核版本。
func integrationPackageRoot(t *testing.T, w2Path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(w2Path)
	if err != nil {
		t.Skipf("integration: 无法解析 w2 符号链接 %s: %v", w2Path, err)
	}
	if filepath.Base(resolved) != "whistle.js" {
		t.Skipf("integration: 未识别的 w2 布局: %s", resolved)
	}
	packageRoot := filepath.Dir(filepath.Dir(resolved))
	if _, err := os.Stat(filepath.Join(packageRoot, "package.json")); err != nil {
		t.Skipf("integration: 读取 whistle package.json 失败: %v", err)
	}
	return packageRoot
}

// integrationCommand 执行一次短命令并返回去空白的 stdout。
func integrationCommand(t *testing.T, root, name string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, name, args...)
	command.Env = integrationEnv(root)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Skipf("integration: %s 执行失败: %v (%s)", name, err, strings.TrimSpace(string(output)))
	}
	return strings.TrimSpace(string(output))
}

// integrationEnv 去掉调用方的 HOME/WHISTLE_PATH，再指向本次临时目录。
func integrationEnv(root string) []string {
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
	return append(env,
		"HOME="+filepath.Join(root, "home"),
		"WHISTLE_PATH="+filepath.Join(root, "whistle"),
		"WHISTLE_DISABLE_UPDATE=1",
		// pfork 默认把 service 子进程 detach 到新会话；bind 让它留在本测试的进程组里。
		"PFORK_MODE=bind",
	)
}

// integrationFreePort 取一个当前空闲的 loopback 端口。
func integrationFreePort(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("integration: 沙箱不允许绑定 loopback 端口: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatalf("release port: %v", err)
	}
	return port
}

// integrationScanLines 逐行收集子进程输出。
func integrationScanLines(reader io.Reader, output *integrationOutput, onLine func(string)) {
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

// integrationProxyClient 返回走 Whistle 代理的客户端，目标只能是本地 fixture。
func integrationProxyClient(t *testing.T, instance *integrationWhistle) *http.Client {
	t.Helper()
	transport := &http.Transport{Proxy: http.ProxyURL(instance.proxyURL)}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport, Timeout: integrationQueryTimeout}
}

// integrationReader 用夹具 Session state + 真实 getdata 客户端构造 Reader。
//
// state 为 nil 时用 running 夹具，控制端口取真实 Whistle 的监听端口；否则用传入的 state（例如
// stopped），用来验证准入失败。
func integrationReader(t *testing.T, instance *integrationWhistle, state session.State) *Reader {
	t.Helper()
	return integrationReaderWith(t, instance, state, integrationGetData)
}

// integrationReaderWith 用调用方提供的 get-data 工厂构造 Reader，便于在扫描中途注入并发写入。
func integrationReaderWith(t *testing.T, instance *integrationWhistle, state session.State, factory ClientFactory) *Reader {
	t.Helper()
	target := state
	if target == nil {
		port, err := strconv.Atoi(strings.TrimPrefix(instance.controlURL, "http://127.0.0.1:"))
		if err != nil {
			t.Fatalf("parse control port from %q: %v", instance.controlURL, err)
		}
		running := runningFixture(fixtureIncarnation, 600)
		running.CurrentRun.Proxy = session.ProxyAddress{Port: port}
		target = running
	}
	reader, err := New(Deps{
		Targets: &fakeTargets{state: target},
		States:  &fakeStates{state: target},
		Runtime: &fakeRuntime{},
		GetData: factory,
		Clock:   session.SystemClock{},
		Limits:  DefaultLimits(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return reader
}

// integrationGetData 是集成用例的真实 get-data 工厂（与生产装配同一构造）。
func integrationGetData(port int) (GetData, error) {
	client, err := getdata.New(getdata.Options{ControlURL: "http://127.0.0.1:" + strconv.Itoa(port)})
	if err != nil {
		return nil, err
	}
	return client, nil
}

// TestIntegrationScanAndRead 覆盖真实 Whistle 上的扫描边界、下推、按 ID 读取与准入失败。
func TestIntegrationScanAndRead(t *testing.T) {
	instance := startIntegrationWhistle(t)
	// 本地 fixture 需要再绑一个 loopback 端口：startIntegrationWhistle 的 freePort 已经证明本环境允许
	// 绑定，因此这里不再单独做 skip 判定（沙箱会在更早的 freePort 处整体 skip）。
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/plain")
		_, _ = io.WriteString(w, "ok:"+r.URL.Path)
	}))
	defer fixture.Close()
	proxy := integrationProxyClient(t, instance)

	// 经代理发三条请求：两条命中下推条件，一条不命中。
	for _, path := range []string{"/alpha/test-1", "/beta/miss-1", "/alpha/test-2"} {
		request, err := http.NewRequest(http.MethodGet, fixture.URL+path, nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		response, err := proxy.Do(request)
		if err != nil {
			t.Fatalf("proxy request %s: %v", path, err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}

	reader := integrationReader(t, instance, nil)
	ctx, cancel := context.WithTimeout(context.Background(), integrationQueryTimeout)
	defer cancel()

	// 全量扫描必须读到全部三条，并停在扫描开始时固定的 endId。
	var (
		urls  []string
		ids   []string
		state []capture.State
	)
	result, err := reader.Scan(ctx, ScanOptions{Visit: func(record capture.Capture) error {
		ids = append(ids, record.TrafficID)
		urls = append(urls, *record.URL)
		state = append(state, record.State)
		return nil
	}})
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if result.Evaluated != 3 || len(ids) != 3 {
		t.Fatalf("evaluated = %d, ids = %v, urls = %v", result.Evaluated, ids, urls)
	}
	if result.StopReason != StopEndBoundary {
		t.Fatalf("stop reason = %s", result.StopReason)
	}
	if result.Source.SourceEpoch != fixtureIncarnation || result.Source.Kind != KindWhistleCache {
		t.Fatalf("source = %+v", result.Source)
	}
	if result.Source.Coverage.Continuity != ContinuityUnknown ||
		len(result.Source.Coverage.ReasonCodes) != 1 {
		t.Fatalf("coverage = %+v", result.Source.Coverage)
	}
	if result.ReadBytes <= 0 {
		t.Fatalf("readBytes = %d", result.ReadBytes)
	}
	for _, recorded := range urls {
		if !strings.Contains(recorded, "127.0.0.1") {
			t.Fatalf("unexpected url %q", recorded)
		}
	}

	// 下推：只请求命中条目；w2x 仍自行求值，因此读到的条数少于缓存条数。
	compiled, err := filter.Compile("/alpha/test-", filter.Options{})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	pushdown := compiled.Pushdown()
	if !pushdown.Applied {
		t.Fatalf("pushdown = %+v", pushdown)
	}
	pushedURLs := make([]string, 0, 3)
	pushed, err := reader.Scan(ctx, ScanOptions{
		Pushdown: pushdown,
		Visit: func(record capture.Capture) error {
			pushedURLs = append(pushedURLs, *record.URL)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("Scan with pushdown: %v", err)
	}
	if !pushed.PushedDown || pushed.StopReason != StopScannedTail {
		t.Fatalf("result = %+v", pushed)
	}
	if len(pushedURLs) != 2 {
		t.Fatalf("pushdown urls = %v", pushedURLs)
	}
	for _, recorded := range pushedURLs {
		if !strings.Contains(recorded, "/alpha/test-") {
			t.Fatalf("pushdown returned a non-matching record: %q", recorded)
		}
	}

	// 按 ID 读取：事实与扫描时一致。
	read, err := reader.Read(ctx, ids[0])
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if read.Capture.TrafficID != ids[0] || read.Capture.URL == nil || *read.Capture.URL != urls[0] {
		t.Fatalf("read = %+v, want %s / %s", read.Capture, ids[0], urls[0])
	}

	// Session 停止后准入失败：不隐式 start，也不返回上一次读到的缓存。
	stoppedReader := integrationReader(t, instance, stoppedFixture())
	_, err = stoppedReader.Scan(ctx, ScanOptions{Visit: func(capture.Capture) error { return nil }})
	if typed := protocol.FromError(err); typed == nil || typed.Code != CodeSessionNotRunning {
		t.Fatalf("stopped admission error = %v", err)
	}
}

// integrationMutatingGetData 在第一次发现请求真正发出之前执行一次并发写入。
//
// 写入放在发现请求之前、endId 探针之后，正好复现“边界已经固定、但本页响应还包含扫描开始后新增
// 记录”的窗口（traffic-source.md §3.1）。
type integrationMutatingGetData struct {
	inner GetData
	once  sync.Once
	hook  func()
}

func (m *integrationMutatingGetData) Do(ctx context.Context, request getdata.Request) (*getdata.Response, error) {
	if request.Kind() == getdata.KindDiscover {
		m.once.Do(m.hook)
	}
	return m.inner.Do(ctx, request)
}

// TestIntegrationScanIgnoresRecordsAddedDuringScan 锁住 traffic-source.md §3.1 的承诺：边界固定在扫描
// 开始时，扫描期间新增的记录不会被读到。
//
// 依据：traffic-source.md §3.1（先发 count=0 探针固定扫描开始时的缓存尾部，读到 endId 就停）、
// contracts/whistle-2.10.9-get-data.md §1/§3（发现页按 cursor 从旧到新返回，不知道调用方的 endId）。
// 断言只要求 evaluated 不超过开始扫描时的记录数：具体页数与 boundary 是否落在页中间取决于 Whistle
// 的分页时机，契约没有覆盖。
func TestIntegrationScanIgnoresRecordsAddedDuringScan(t *testing.T) {
	instance := startIntegrationWhistle(t)
	// 本地 fixture 需要再绑一个 loopback 端口：startIntegrationWhistle 的 freePort 已经证明本环境允许
	// 绑定，因此这里不再单独做 skip 判定（沙箱会在更早的 freePort 处整体 skip）。
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "text/plain")
		_, _ = io.WriteString(w, "ok:"+r.URL.Path)
	}))
	defer fixture.Close()
	proxy := integrationProxyClient(t, instance)
	send := func(path string) {
		t.Helper()
		request, err := http.NewRequest(http.MethodGet, fixture.URL+path, nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		response, err := proxy.Do(request)
		if err != nil {
			t.Fatalf("proxy request %s: %v", path, err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}

	for _, path := range []string{"/during/1", "/during/2", "/during/3"} {
		send(path)
	}

	ctx, cancel := context.WithTimeout(context.Background(), integrationQueryTimeout)
	defer cancel()
	baseline := make([]string, 0, 3)
	first, err := integrationReader(t, instance, nil).Scan(ctx, ScanOptions{Visit: func(record capture.Capture) error {
		baseline = append(baseline, record.TrafficID)
		return nil
	}})
	if err != nil {
		t.Fatalf("baseline Scan: %v", err)
	}
	if first.Evaluated != len(baseline) || len(baseline) != 3 {
		t.Fatalf("baseline evaluated = %d, ids = %v", first.Evaluated, baseline)
	}

	added := false
	factory := func(port int) (GetData, error) {
		inner, err := integrationGetData(port)
		if err != nil {
			return nil, err
		}
		return &integrationMutatingGetData{inner: inner, hook: func() {
			send("/during/4")
			added = true
		}}, nil
	}
	mutatingReader := integrationReaderWith(t, instance, nil, factory)
	visited := make([]string, 0, len(baseline))
	duringScan, err := mutatingReader.Scan(ctx, ScanOptions{Visit: func(record capture.Capture) error {
		visited = append(visited, record.TrafficID)
		return nil
	}})
	if err != nil {
		t.Fatalf("Scan with concurrent write: %v", err)
	}
	if !added {
		t.Fatal("concurrent request was not sent during the scan")
	}
	if duringScan.Evaluated != len(baseline) || len(visited) != len(baseline) {
		t.Fatalf("evaluated = %d, visited = %v, baseline = %v", duringScan.Evaluated, visited, baseline)
	}
	for index, id := range visited {
		if id != baseline[index] {
			t.Fatalf("visited[%d] = %s, want baseline %s", index, id, baseline[index])
		}
	}
	if duringScan.StopReason != StopEndBoundary {
		t.Fatalf("stop reason = %s", duringScan.StopReason)
	}

	// 再全量扫描一次确认并发请求确实进了缓存：上一轮没有读到它是因为边界，而不是请求没发出去。
	after := 0
	if _, err := integrationReader(t, instance, nil).Scan(ctx, ScanOptions{Visit: func(capture.Capture) error {
		after++
		return nil
	}}); err != nil {
		t.Fatalf("post-scan Scan: %v", err)
	}
	if after != len(baseline)+1 {
		t.Fatalf("post-scan evaluated = %d, want %d", after, len(baseline)+1)
	}
}
