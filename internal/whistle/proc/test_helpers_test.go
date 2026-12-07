package proc

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"

	"w2x/internal/process"
	"w2x/internal/storage"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/install"
	"w2x/internal/whistle/plan"
)

const (
	testSessionID = "3f0f2c3a-1b2c-4d5e-8f90-112233445566"
	testSuffix    = "0123456789abcdef0123456789abcdef"
	testNonce     = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	testBootID    = "11111111-1111-1111-1111-111111111111"
)

// fakeIdentity 是内存 PID 身份表；token 使用 internal/process 已知 scheme。
type fakeIdentity struct {
	mu      sync.Mutex
	live    map[int]string
	unknown map[int]process.UnknownReason
}

// newFakeIdentity 构造空身份表。
func newFakeIdentity() *fakeIdentity {
	return &fakeIdentity{live: map[int]string{}, unknown: map[int]process.UnknownReason{}}
}

// setLive 设置一个 live PID 与 birth token。
func (f *fakeIdentity) setLive(pid int, token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.live[pid] = token
}

// setUnknown 设置一个无法判定的 PID。
func (f *fakeIdentity) setUnknown(pid int, reason process.UnknownReason) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unknown[pid] = reason
}

// remove 标记 PID 已消失。
func (f *fakeIdentity) remove(pid int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.live, pid)
	delete(f.unknown, pid)
}

// Observe 实现 process.Identity。
func (f *fakeIdentity) Observe(pid int) process.Observation {
	f.mu.Lock()
	defer f.mu.Unlock()
	if reason, ok := f.unknown[pid]; ok {
		return process.Unknown(reason)
	}
	if token, ok := f.live[pid]; ok {
		return process.Live(token, process.PrecisionTick)
	}
	return process.Missing()
}

// Compare 实现 process.Identity；与生产比较器语义一致。
func (f *fakeIdentity) Compare(expected string, observation process.Observation) process.Comparison {
	if observation.Status == process.StatusMissing {
		return process.Comparison{Status: process.ComparisonMissing}
	}
	if observation.Status != process.StatusLive {
		return process.Comparison{Status: process.ComparisonUnknown, Reason: observation.Reason}
	}
	parsedExpected := process.ParseProcessStartID(expected)
	parsedCurrent := process.ParseProcessStartID(observation.ProcessStartID)
	if parsedExpected.Status != process.TokenKnown || parsedCurrent.Status != process.TokenKnown ||
		parsedExpected.Scheme != parsedCurrent.Scheme {
		return process.Comparison{Status: process.ComparisonUnknown, Reason: process.ReasonCrossOrUnknownScheme}
	}
	if parsedExpected.Token == parsedCurrent.Token {
		return process.Comparison{Status: process.ComparisonSame}
	}
	return process.Comparison{Status: process.ComparisonReused}
}

// fakeTopology 返回固定行。
type fakeTopology struct {
	rows []ProcessRow
	err  error
}

// Snapshot 实现 Topology。
func (f fakeTopology) Snapshot(context.Context) ([]ProcessRow, error) {
	if f.err != nil {
		return nil, f.err
	}
	copied := make([]ProcessRow, len(f.rows))
	copy(copied, f.rows)
	return copied, nil
}

// fakeRunner 记录命令并返回预置结果。
type fakeRunner struct {
	mu     sync.Mutex
	calls  []Command
	result ProcessResult
	err    error
	onRun  func(Command)
}

// Run 实现 CommandRunner。
func (f *fakeRunner) Run(_ context.Context, command Command) (ProcessResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, command)
	onRun := f.onRun
	result := f.result
	err := f.err
	f.mu.Unlock()
	if onRun != nil {
		onRun(command)
	}
	return result, err
}

// callsSnapshot 返回已记录命令副本。
func (f *fakeRunner) callsSnapshot() []Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	copied := make([]Command, len(f.calls))
	copy(copied, f.calls)
	return copied
}

// newUnitPlan 构造临时环境下的计划，端口由调用方指定。
func newUnitPlan(t *testing.T, port int, mutate func(*plan.Options)) plan.Plan {
	t.Helper()
	paths, err := storage.NewPaths(t.TempDir())
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	root := shortTempDir(t)
	installation := install.Installation{
		Version:         "2.10.9",
		StartingVersion: "8.0.3",
		PackageRoot:     filepath.Join(root, "node_modules", "whistle"),
		CliEntry:        filepath.Join(root, "node_modules", "whistle", "bin", "whistle.js"),
		MainEntry:       filepath.Join(root, "node_modules", "whistle", "index.js"),
		NodeExecutable:  filepath.Join(root, "bin", "node"),
		NodeVersion:     "24.0.0",
		WhistleDataBase: filepath.Join(root, "whistle-data"),
		WhistleDataRoot: filepath.Join(root, "whistle-data", ".whistle"),
		CustomDirsRoot:  filepath.Join(root, "whistle-data", ".whistle", "custom_dirs"),
		Source:          install.SourceManaged,
	}
	options := plan.Options{
		Paths:            paths,
		Installation:     installation,
		SessionID:        testSessionID,
		StorageSuffix:    testSuffix,
		CandidateID:      "candidate-1",
		Port:             port,
		RequestCacheSize: 3000,
		IdentityNonce:    testNonce,
		Plugins:          plan.PluginInput{AllowGlobal: true},
		SourceEnv:        []string{"PATH=/usr/bin", "HOME=/tmp/example"},
	}
	if mutate != nil {
		mutate(&options)
	}
	result, err := plan.Build(options)
	if err != nil {
		t.Fatalf("plan.Build: %v", err)
	}
	return result
}

// shortTempDir 返回短路径的临时目录。
//
// starting 会把 expectedMain（绝对路径 + storage）编码成 metadata 文件名；真实安装路径较短，
// 但 t.TempDir 在评审环境里可能很长，编码后超过文件名上限。单元测试用 /tmp 下的短根，
// 与生产公式保持一致。
func shortTempDir(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("/tmp", "w2x-proc-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	return directory
}

// testServer 在 127.0.0.1 的临时端口上启动 handler，并返回端口与 client。
func testServer(t *testing.T, handler http.HandlerFunc) (int, *control.Client) {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	port := listener.Addr().(*net.TCPAddr).Port
	client, err := control.New(port)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	return port, client
}

// writeMetadata 写入 canonical starting metadata。
func writeMetadata(t *testing.T, p plan.Plan, main, logicalStorage string, pid int, bootstrapPID int) {
	t.Helper()
	if err := EnsureRuntimeDirs(p); err != nil {
		t.Fatalf("EnsureRuntimeDirs: %v", err)
	}
	payload := map[string]any{
		"main":    main,
		"version": "8.0.3",
		"options": map[string]any{"storage": logicalStorage, "port": p.Port},
	}
	if pid > 0 {
		payload["pid"] = pid
	}
	if bootstrapPID > 0 {
		payload["_pid"] = bootstrapPID
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal metadata: %v", err)
	}
	if err := os.WriteFile(p.MetadataFile, encoded, 0o644); err != nil {
		t.Fatalf("write metadata: %v", err)
	}
}

// identityToken 生成 fake identity token。
func identityToken(tick int) string {
	return fmt.Sprintf("linux-proc-v1:%s:%d", testBootID, tick)
}

// identityHandler 构造一个与 plan 匹配的 control API handler。
//
// active 为 false 时所有 endpoint 返回 404，用来模拟主进程退出后 control API 消失。
func identityHandler(p plan.Plan, mainPID int, active *bool) http.HandlerFunc {
	return func(response http.ResponseWriter, request *http.Request) {
		if active != nil && !*active {
			response.WriteHeader(http.StatusNotFound)
			return
		}
		response.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/cgi-bin/server-info":
			_ = json.NewEncoder(response).Encode(map[string]any{
				"ec": 0,
				"server": map[string]any{
					"pid": mainPID, "port": p.Port, "version": p.Installation.Version, "bip": "0.0.0.0",
				},
			})
		case "/cgi-bin/status":
			_ = json.NewEncoder(response).Encode(map[string]any{
				"storage": p.EncodedStorage, "version": p.Installation.Version, "name": "whistle",
			})
		case "/cgi-bin/values/value":
			_ = json.NewEncoder(response).Encode(map[string]any{"value": p.IdentityNonce})
		default:
			response.WriteHeader(http.StatusNotFound)
		}
	}
}

// recordSignals 返回记录 signal 的注入函数。
func recordSignals(signaled *[]int) func(int, syscall.Signal) error {
	return func(pid int, _ syscall.Signal) error {
		*signaled = append(*signaled, pid)
		return nil
	}
}

// signalEvent 是一次注入的 signal 调用。
//
// 测试不能只看“发生过 signal”，必须区分
// 信号种类：只有 SIGTERM 才是对已证明子孙的清理动作。
type signalEvent struct {
	pid    int
	signal syscall.Signal
}

// termedPIDs 返回收到 SIGTERM 的 PID，顺序与注入顺序一致。
func termedPIDs(events []signalEvent) []int {
	pids := make([]int, 0, len(events))
	for _, event := range events {
		if event.signal == syscall.SIGTERM {
			pids = append(pids, event.pid)
		}
	}
	return pids
}
