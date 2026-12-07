//go:build integration

package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"w2x/internal/cli"
	"w2x/internal/config/materialize"
	"w2x/internal/config/rules"
	configstore "w2x/internal/config/store"
	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/create"
	"w2x/internal/session/kill"
	"w2x/internal/session/killstore"
	"w2x/internal/session/lifecycle"
	"w2x/internal/session/observers"
	"w2x/internal/session/provision"
	"w2x/internal/session/query"
	"w2x/internal/session/workspace"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/testutil/processenv"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/install"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// recordingProcess 记录本次创建真正使用的 plan，供测试收尾时用 proc 的 stop 停实例。
//
// 它只包一层，不做任何行为改写：所有调用都原样交给真实适配器。
type recordingProcess struct {
	inner create.WhistleProcess

	mu   sync.Mutex
	plan plan.Plan
}

// remember 记住最近一次 candidate 计划。
func (r *recordingProcess) remember(p plan.Plan) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.plan = p
}

// lastPlan 返回最近一次 candidate 计划。
func (r *recordingProcess) lastPlan() (plan.Plan, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.plan.Storage == "" {
		return plan.Plan{}, false
	}
	return r.plan, true
}

// EnsureRuntimeDirs 记录计划并委托。
func (r *recordingProcess) EnsureRuntimeDirs(p plan.Plan) error {
	r.remember(p)
	return r.inner.EnsureRuntimeDirs(p)
}

// CheckCandidateArtifactsAbsent 委托。
func (r *recordingProcess) CheckCandidateArtifactsAbsent(p plan.Plan) error {
	return r.inner.CheckCandidateArtifactsAbsent(p)
}

// WriteConfig 委托。
func (r *recordingProcess) WriteConfig(p plan.Plan) error { return r.inner.WriteConfig(p) }

// ReadStartingMetadata 委托。
func (r *recordingProcess) ReadStartingMetadata(p plan.Plan) (plan.StartingMetadata, bool, error) {
	return r.inner.ReadStartingMetadata(p)
}

// LegacyMetadataPresent 委托。
func (r *recordingProcess) LegacyMetadataPresent(p plan.Plan) (bool, error) {
	return r.inner.LegacyMetadataPresent(p)
}

// Start 记录计划并委托。
func (r *recordingProcess) Start(ctx context.Context, p plan.Plan) (proc.ProcessResult, error) {
	r.remember(p)
	return r.inner.Start(ctx, p)
}

// AwaitPortOwnership 委托。
func (r *recordingProcess) AwaitPortOwnership(
	ctx context.Context,
	p plan.Plan,
	client *control.Client,
) (proc.OwnershipProbe, *proc.HandshakeFailure) {
	return r.inner.AwaitPortOwnership(ctx, p, client)
}

// Preflight 委托。
func (r *recordingProcess) Preflight(
	ctx context.Context,
	p plan.Plan,
	client *control.Client,
	owned proc.OwnershipProbe,
) (proc.HandshakeObservation, *proc.HandshakeFailure) {
	return r.inner.Preflight(ctx, p, client, owned)
}

// Stop 委托。
func (r *recordingProcess) Stop(ctx context.Context, p plan.Plan, client *control.Client) (proc.StopResult, error) {
	return r.inner.Stop(ctx, p, client)
}

// requireProcessTable 在真实平台身份数据不可读时跳过；darwin 不再要求能执行 ps。
// 独立预检通过后，生产身份或 topology 的失败仍按缺陷报错，不能据此 skip。
func requireProcessTable(t *testing.T) {
	t.Helper()
	if err := processenv.IdentityError(); err != nil {
		t.Skipf("platform process identity unavailable: %v", err)
	}
}

// integrationInstallation 在临时 HOME/WHISTLE_PATH 下解析真实 Whistle 安装。
func integrationInstallation(t *testing.T, home, whistlePath string) install.Installation {
	t.Helper()
	pathValue := os.Getenv("PATH")
	if node := os.Getenv("W2X_TEST_NODE"); node != "" {
		pathValue = filepath.Dir(node) + string(os.PathListSeparator) + pathValue
	}
	if cli := os.Getenv("W2X_TEST_WHISTLE_CLI"); cli != "" {
		binDir := t.TempDir()
		if err := os.Symlink(cli, filepath.Join(binDir, "w2")); err != nil {
			t.Fatalf("symlink w2: %v", err)
		}
		pathValue = binDir + string(os.PathListSeparator) + pathValue
	}
	deps := install.DefaultDeps()
	deps.Home = home
	deps.LookupEnv = func(key string) (string, bool) {
		switch key {
		case "PATH":
			return pathValue, true
		case "WHISTLE_PATH":
			return whistlePath, true
		default:
			return os.LookupEnv(key)
		}
	}
	installation, err := install.Resolve(context.Background(), deps)
	if err != nil {
		t.Skipf("no usable Whistle 2.10.9 installation: %v", err)
	}
	return installation
}

// integrationAssembly 是一次集成用例的生产同源装配。
//
// 它从 defaultResolve*/newProductionDeps 这条生产路径出发，只替换测试必须控制的两件事：安装解析
// （固定成用例已解析的 installation）与进程适配器（需要用 recordingProcess 记住 candidate 计划）。
// 这样新增依赖（例如 create.Deps.Attachments）不会因为每个用例手写一份 Deps 而漏装配。
type integrationAssembly struct {
	deps         Deps
	paths        storage.Paths
	repository   *session.Repository
	locker       *lock.Locker
	store        *killstore.Store
	adapter      *proc.Adapter
	installation install.Installation
}

// newIntegrationAssembly 构造生产同源的命令依赖。
func newIntegrationAssembly(
	t *testing.T,
	installation install.Installation,
	adapter *proc.Adapter,
	processPort create.WhistleProcess,
) integrationAssembly {
	t.Helper()
	base, err := newProductionDeps(context.Background())
	if err != nil {
		t.Fatalf("newProductionDeps: %v", err)
	}
	installFn := func(context.Context) (install.Installation, error) { return installation, nil }
	deps := DefaultDeps()
	deps.Resolve = func(ctx context.Context) (create.Deps, error) {
		resolved, err := defaultResolve(ctx)
		if err != nil {
			return create.Deps{}, err
		}
		resolved.Installation = installFn
		resolved.Process = processPort
		return resolved, nil
	}
	deps.ResolveLifecycle = func(ctx context.Context) (lifecycle.Deps, error) {
		resolved, err := defaultResolveLifecycle(ctx)
		if err != nil {
			return lifecycle.Deps{}, err
		}
		resolved.Installation = installFn
		resolved.Process = lifecycle.ProcAdapter{Adapter: adapter}
		return resolved, nil
	}
	deps.ResolveKill = func(ctx context.Context) (kill.Deps, error) {
		resolved, err := defaultResolveKill(ctx)
		if err != nil {
			return kill.Deps{}, err
		}
		resolved.Process = lifecycle.ProcAdapter{Adapter: adapter}
		return resolved, nil
	}
	deps.ResolveQuery = func(ctx context.Context) (query.Deps, error) {
		resolved, err := defaultResolveQuery(ctx)
		if err != nil {
			return query.Deps{}, err
		}
		resolved.Provision.Installation = installFn
		return resolved, nil
	}
	return integrationAssembly{
		deps: deps, paths: base.paths, repository: base.repository, locker: base.locker,
		store: base.store, adapter: adapter, installation: installation,
	}
}

// assertInside 断言 target 实际位于 root 目录内。
func assertInside(t *testing.T, root, target string) {
	t.Helper()
	relative, err := filepath.Rel(root, target)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		t.Fatalf("%s is outside %s (relative=%q err=%v)", target, root, relative, err)
	}
}

// TestIntegrationSessionNewLifecycle 在真实 Whistle 2.10.9 上跑通 `session new` 成功路径。
// 既有空配置用例显式跳过 profile，不能加载测试 cwd 祖先的用户配置；自动注入另有隔离用例。
func TestIntegrationSessionNewLifecycle(t *testing.T) {
	requireProcessTable(t)
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is required for the proxy round trip")
	}
	home := t.TempDir()
	whistlePath := filepath.Join(t.TempDir(), "whistle-data")
	if err := os.MkdirAll(whistlePath, 0o700); err != nil {
		t.Fatalf("mkdir whistle data: %v", err)
	}
	if node := os.Getenv("W2X_TEST_NODE"); node != "" {
		t.Setenv("PATH", filepath.Dir(node)+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	t.Setenv("HOME", home)
	t.Setenv("WHISTLE_PATH", whistlePath)
	installation := integrationInstallation(t, home, whistlePath)

	adapter := proc.New(proc.Options{})
	processPort := &recordingProcess{inner: create.ProcAdapter{Adapter: adapter}}
	assembly := newIntegrationAssembly(t, installation, adapter, processPort)
	deps := assembly.deps
	paths := assembly.paths

	name := fmt.Sprintf("it-%x", time.Now().UnixNano()&0xffffff)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	// 模块集合与生产一致（Modules 唯一维护），避免测试绕过某个 leaf 的注册。
	code, stdoutText, stderrText := runCLIWith(ctx, deps, "session", "new", name, "--no-global-plugins", "--no-default-profile")
	if code != 0 {
		t.Fatalf("session new exit=%d stderr=%s stdout=%s", code, stderrText, stdoutText)
	}

	var envelope struct {
		OK      bool                `json:"ok"`
		Command protocol.Descriptor `json:"command"`
		Data    struct {
			Changed bool `json:"changed"`
			Session struct {
				Session struct {
					ID        string `json:"id"`
					Name      string `json:"name"`
					Lifecycle string `json:"lifecycle"`
				} `json:"session"`
				Durable struct {
					StatePath  string `json:"statePath"`
					Storage    string `json:"storage"`
					CurrentRun struct {
						Port           int      `json:"port"`
						WhistleVersion string   `json:"whistleVersion"`
						LanURLs        []string `json:"lanUrls"`
					} `json:"currentRun"`
				} `json:"durable"`
			} `json:"session"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdoutText), &envelope); err != nil {
		t.Fatalf("decode envelope: %v (%s)", err, stdoutText)
	}
	if !envelope.OK || envelope.Command.ID != "session.new" || envelope.Command.DataVersion != 2 {
		t.Fatalf("envelope = %+v", envelope)
	}
	if !envelope.Data.Changed || envelope.Data.Session.Session.Lifecycle != "running" ||
		envelope.Data.Session.Session.Name != name {
		t.Fatalf("data = %+v", envelope.Data)
	}
	// new 一成功就注册清理：后续任何断言失败都不能留下托管实例。
	registerSessionCleanup(t, deps, assembly, adapter, envelope.Data.Session.Session.ID)
	port := envelope.Data.Session.Durable.CurrentRun.Port
	if port < 1 || envelope.Data.Session.Durable.CurrentRun.WhistleVersion != "2.10.9" {
		t.Fatalf("current run = %+v", envelope.Data.Session.Durable.CurrentRun)
	}

	// 实际解析出来的路径必须都在本次临时环境内。
	assertInside(t, home, paths.Root())
	assertInside(t, home, envelope.Data.Session.Durable.StatePath)
	p, ok := processPort.lastPlan()
	if !ok {
		t.Fatalf("candidate plan was not recorded")
	}
	assertInside(t, home, p.ConfigPath)
	assertInside(t, home, p.MetadataFile)
	assertInside(t, whistlePath, p.StorageDir)
	if installation.WhistleDataBase != whistlePath {
		t.Fatalf("resolved WHISTLE_PATH = %q", installation.WhistleDataBase)
	}

	// 收尾：用 proc 的 stop 停实例，并确认进程/artifact 没有残留。
	client, err := control.New(port)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	stopped := false
	t.Cleanup(func() {
		if stopped {
			return
		}
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer stopCancel()
		result, stopErr := adapter.Stop(stopCtx, p, client)
		if stopErr != nil || !result.Complete || len(result.Residuals) != 0 {
			t.Errorf("cleanup stop incomplete: err=%v result=%+v", stopErr, result)
		}
	})

	// 端口上的 Whistle 身份必须与持久化证据一致。
	server, failure := client.ServerInfo(ctx)
	if failure != nil {
		t.Fatalf("server-info: %v", failure)
	}
	status, failure := client.Status(ctx)
	if failure != nil {
		t.Fatalf("status: %v", failure)
	}
	if server.Port != port || server.Version != "2.10.9" || server.BindHost != "0.0.0.0" {
		t.Fatalf("server = %+v", server)
	}
	if status.Storage != p.EncodedStorage || status.Version != "2.10.9" {
		t.Fatalf("status = %+v, want storage %q", status, p.EncodedStorage)
	}
	nonce, present, failure := client.IdentityValue(ctx, p.IdentityKey)
	if failure != nil || !present || nonce != p.IdentityNonce {
		t.Fatalf("identity readback = %q present=%t failure=%v", nonce, present, failure)
	}
	if _, err := os.Stat(p.ConfigPath); !os.IsNotExist(err) {
		t.Fatalf("generated config must be removed: %v", err)
	}
	if _, err := os.Stat(p.MetadataFile); err != nil {
		t.Fatalf("canonical metadata must exist: %v", err)
	}

	// 走代理访问本地 httptest 服务，证明实例真的在转发流量。
	backend := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		_, _ = response.Write([]byte("w2x-integration-ok"))
	}))
	t.Cleanup(backend.Close)
	proxyURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	curlCtx, curlCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer curlCancel()
	command := exec.CommandContext(curlCtx, "curl", "-sS", "--max-time", "20",
		"-x", proxyURL, "--noproxy", "", backend.URL)
	command.Env = append(os.Environ(), "NO_PROXY=", "no_proxy=")
	output, curlErr := command.CombinedOutput()
	if curlErr != nil {
		t.Fatalf("curl via proxy failed: %v (%s)", curlErr, output)
	}
	if !strings.Contains(string(output), "w2x-integration-ok") {
		t.Fatalf("proxied body = %q", output)
	}

	// 显式停止，并确认身份消失、owned artifacts 清理完成。
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer stopCancel()
	result, stopErr := adapter.Stop(stopCtx, p, client)
	if stopErr != nil {
		t.Fatalf("Stop: %v", stopErr)
	}
	if !result.Complete || !result.Proven || len(result.Residuals) != 0 {
		t.Fatalf("stop result = %+v", result)
	}
	stopped = true
	for _, path := range []string{p.ConfigPath, p.MetadataFile, p.ErrorFile} {
		if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
			t.Fatalf("owned artifact must be removed after stop: %s (%v)", path, statErr)
		}
	}
	identityAfter, presentAfter, identityFailure := client.IdentityValue(context.Background(), p.IdentityKey)
	if identityFailure == nil && presentAfter && identityAfter == p.IdentityNonce {
		t.Fatalf("identity is still served after stop")
	}
}

// runCLIWith 通过 cli.Run 执行一次命令，返回退出码与完整输出。
func runCLIWith(ctx context.Context, deps Deps, args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := cli.Run(ctx, cli.Env{
		Stdin:     strings.NewReader(""),
		Stdout:    &stdout,
		Stderr:    &stderr,
		LookupEnv: os.LookupEnv,
	}, args, cli.Spec{
		Modules: Modules(deps),
		Groups:  []cli.Group{Group()},
	})
	return code, stdout.String(), stderr.String()
}

// curlViaProxy 走代理访问 backend，并返回响应正文。
func curlViaProxy(t *testing.T, port int, backendURL string) string {
	t.Helper()
	proxyURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "curl", "-sS", "--max-time", "20",
		"-x", proxyURL, "--noproxy", "", backendURL)
	command.Env = append(os.Environ(), "NO_PROXY=", "no_proxy=")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("curl via proxy failed: %v (%s)", err, output)
	}
	return string(output)
}

// waitForPortClosed 轮询到端口不再应答 Whistle control API。
func waitForPortClosed(t *testing.T, port int, timeout time.Duration) {
	t.Helper()
	client, err := control.New(port)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	deadline := time.Now().Add(timeout)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_, failure := client.ServerInfo(ctx)
		cancel()
		if failure != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("port %d still answers the Whistle control API", port)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// decodeEnvelope 解析普通命令的 JSON envelope。
type sessionEnvelope struct {
	OK      bool                `json:"ok"`
	Command protocol.Descriptor `json:"command"`
	Data    struct {
		Changed           bool    `json:"changed"`
		Recovered         bool    `json:"recovered"`
		PreviousLifecycle *string `json:"previousLifecycle"`
		Session           struct {
			Session struct {
				ID        string `json:"id"`
				Name      string `json:"name"`
				Lifecycle string `json:"lifecycle"`
			} `json:"session"`
			Durable struct {
				StatePath  string `json:"statePath"`
				Storage    string `json:"storage"`
				CurrentRun struct {
					Port int `json:"port"`
				} `json:"currentRun"`
				LastRun struct {
					Port int `json:"port"`
				} `json:"lastRun"`
			} `json:"durable"`
		} `json:"session"`
	} `json:"data"`
	Error *protocol.Error `json:"error"`
}

// TestIntegrationSessionStopStartLifecycle 在真实 Whistle 2.10.9 上跑通
// new → 代理请求 → stop → 确认进程退出且 storage 保留 → start → 再次代理请求 → stop。
func TestIntegrationSessionStopStartLifecycle(t *testing.T) {
	requireProcessTable(t)
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is required for the proxy round trip")
	}
	home := t.TempDir()
	whistlePath := filepath.Join(t.TempDir(), "whistle-data")
	if err := os.MkdirAll(whistlePath, 0o700); err != nil {
		t.Fatalf("mkdir whistle data: %v", err)
	}
	if node := os.Getenv("W2X_TEST_NODE"); node != "" {
		t.Setenv("PATH", filepath.Dir(node)+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	t.Setenv("HOME", home)
	t.Setenv("WHISTLE_PATH", whistlePath)
	installation := integrationInstallation(t, home, whistlePath)

	adapter := proc.New(proc.Options{})
	assembly := newIntegrationAssembly(t, installation, adapter, create.ProcAdapter{Adapter: adapter})
	deps := assembly.deps
	paths := assembly.paths
	repository := assembly.repository
	installFn := func(context.Context) (install.Installation, error) { return installation, nil }

	name := fmt.Sprintf("it-%x", time.Now().UnixNano()&0xffffff)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	// 收尾：若测试中途失败，用 proc 的 stop 停掉仍运行的实例；不使用 pkill/killall。
	t.Cleanup(func() {
		items, listErr := repository.ListStates()
		if listErr != nil {
			return
		}
		for _, item := range items {
			running, ok := item.State.(*session.RunningState)
			if !ok {
				continue
			}
			provisionDeps, provErr := provision.New(provision.Deps{
				Paths: paths, Process: lifecycle.ProcAdapter{Adapter: adapter},
				Identity: process.New(process.Options{}), Clock: session.SystemClock{},
				Installation: installFn,
			})
			if provErr != nil {
				t.Errorf("cleanup: provision.New: %v", provErr)
				continue
			}
			p, planErr := provisionDeps.PlanFromRun(running.ID, running.LaunchIntent, running.CurrentRun)
			if planErr != nil {
				t.Errorf("cleanup: PlanFromRun: %v", planErr)
				continue
			}
			client, clientErr := control.New(running.CurrentRun.Proxy.Port)
			if clientErr != nil {
				t.Errorf("cleanup: control.New: %v", clientErr)
				continue
			}
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 60*time.Second)
			result, stopErr := adapter.Stop(stopCtx, p, client)
			stopCancel()
			if stopErr != nil || !result.Complete {
				t.Errorf("cleanup stop incomplete: err=%v result=%+v", stopErr, result)
			}
		}
	})

	// 1. session new
	code, stdout, stderr := runCLIWith(ctx, deps, "session", "new", name, "--no-global-plugins", "--no-default-profile")
	if code != 0 {
		t.Fatalf("session new exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	created := decodeSessionEnvelope(t, stdout)
	if created.Command.ID != "session.new" || !created.Data.Changed ||
		created.Data.Session.Session.Lifecycle != "running" {
		t.Fatalf("new data = %+v", created)
	}
	sessionID := created.Data.Session.Session.ID
	registerSessionCleanup(t, deps, assembly, adapter, sessionID)
	firstPort := created.Data.Session.Durable.CurrentRun.Port
	assertInside(t, home, created.Data.Session.Durable.StatePath)
	storageName := created.Data.Session.Durable.Storage

	backendHits := 0
	backend := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		backendHits++
		_, _ = response.Write([]byte("w2x-stopstart-ok"))
	}))
	t.Cleanup(backend.Close)

	// 2. 经代理访问一次，证明实例真的在转发。
	if body := curlViaProxy(t, firstPort, backend.URL); !strings.Contains(body, "w2x-stopstart-ok") {
		t.Fatalf("first proxied body = %q", body)
	}

	// 3. session stop：进程全部退出、storage 目录保留。
	code, stdout, stderr = runCLIWith(ctx, deps, "session", "stop", sessionID)
	if code != 0 {
		t.Fatalf("session stop exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	stopped := decodeSessionEnvelope(t, stdout)
	if stopped.Command.ID != "session.stop" || !stopped.Data.Changed ||
		stopped.Data.Session.Session.Lifecycle != "stopped" {
		t.Fatalf("stop data = %+v", stopped)
	}
	if stopped.Data.Session.Durable.Storage != storageName {
		t.Fatalf("stop changed the logical storage: %s", stopped.Data.Session.Durable.Storage)
	}
	waitForPortClosed(t, firstPort, 30*time.Second)
	state, err := repository.ReadState(sessionID)
	if err != nil || state == nil {
		t.Fatalf("ReadState after stop: %v", err)
	}
	stoppedState, ok := state.(*session.StoppedState)
	if !ok {
		t.Fatalf("state after stop = %T", state)
	}
	if _, statErr := os.Stat(stoppedState.Storage.StorageDir); statErr != nil {
		t.Fatalf("Whistle storage must be preserved by stop: %v", statErr)
	}
	for _, path := range []string{stoppedState.Resources.MetadataFile, stoppedState.Resources.ErrorFile} {
		if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
			t.Fatalf("runtime artifact must be removed by stop: %s (%v)", path, statErr)
		}
	}

	// 4. session start：复用同一 storage，重新 preflight。
	code, stdout, stderr = runCLIWith(ctx, deps, "session", "start", sessionID)
	if code != 0 {
		t.Fatalf("session start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	restarted := decodeSessionEnvelope(t, stdout)
	if restarted.Command.ID != "session.start" || !restarted.Data.Changed ||
		restarted.Data.Session.Session.Lifecycle != "running" {
		t.Fatalf("start data = %+v", restarted)
	}
	if restarted.Data.PreviousLifecycle == nil || *restarted.Data.PreviousLifecycle != "stopped" {
		t.Fatalf("previousLifecycle = %v", restarted.Data.PreviousLifecycle)
	}
	if restarted.Data.Session.Durable.Storage != storageName {
		t.Fatalf("start must reuse the frozen storage: %s", restarted.Data.Session.Durable.Storage)
	}
	secondPort := restarted.Data.Session.Durable.CurrentRun.Port
	if body := curlViaProxy(t, secondPort, backend.URL); !strings.Contains(body, "w2x-stopstart-ok") {
		t.Fatalf("second proxied body = %q", body)
	}
	if backendHits < 2 {
		t.Fatalf("backend hits = %d", backendHits)
	}

	// 5. 再次 stop，确认可以重复收敛且没有残留。
	code, stdout, stderr = runCLIWith(ctx, deps, "session", "stop", sessionID)
	if code != 0 {
		t.Fatalf("second session stop exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	waitForPortClosed(t, secondPort, 30*time.Second)
	finalState, err := repository.ReadState(sessionID)
	if err != nil || finalState == nil {
		t.Fatalf("ReadState after second stop: %v", err)
	}
	if finalState.Lifecycle() != session.StatusStopped {
		t.Fatalf("final lifecycle = %s", finalState.Lifecycle())
	}
}

// decodeSessionEnvelope 解析并校验 JSON envelope。
func decodeSessionEnvelope(t *testing.T, raw string) sessionEnvelope {
	t.Helper()
	var envelope sessionEnvelope
	if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
		t.Fatalf("decode envelope: %v (%s)", err, raw)
	}
	if envelope.Error != nil {
		t.Fatalf("unexpected error envelope: %+v", envelope.Error)
	}
	return envelope
}

// runFullCLI 执行一次注册了全部已实现 leaf 的命令。
//
// 保留这个名字只是为了调用点可读：模块集合由 Modules 唯一维护，因此它与 runCLIWith 等价。
func runFullCLI(ctx context.Context, deps Deps, args ...string) (int, string, string) {
	return runCLIWith(ctx, deps, args...)
}

// registerSessionCleanup 注册“`session new` 成功之后绝不留进程”的收尾。
//
// 优先用该 Session 的 UUID 执行 `session kill`：它是生产的永久销毁路径，包含 ownership proof 与
// storage/state 清理，因此 mid-test `t.Fatalf` 也不会留下托管 Whistle。kill 失败时退回 proc 的 stop，
// 用 durable `currentRun` 重建计划而不是复用 new 阶段的 plan —— `session start` 会轮换 candidate 与
// identity nonce，旧 plan 的 ownership proof 必然失败，那正是之前泄漏进程的原因。
//
// 禁止使用 pkill/killall 或按命令行模式匹配：这里只操作本 Session 可证明归属的进程。
func registerSessionCleanup(
	t *testing.T,
	deps Deps,
	assembly integrationAssembly,
	adapter *proc.Adapter,
	sessionID string,
) {
	t.Helper()
	t.Cleanup(func() {
		killCtx, killCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		code, stdout, stderr := runCLIWith(killCtx, deps, "session", "kill", sessionID, "--force")
		killCancel()
		if code == 0 {
			return
		}
		t.Logf("cleanup: session kill %s failed (exit=%d): %s %s", sessionID, code, stderr, stdout)
		stopRunningSessionByState(t, assembly, adapter, sessionID)
	})
}

// stopRunningSessionByState 用 durable state 重建计划并 stop 仍运行的实例。
//
// 它只处理明确处于 running 的 Session：stopped/killing/needs-recovery 没有可 signal 的 owned root，
// 交给 kill 的恢复路径，不做猜测性清理。
func stopRunningSessionByState(
	t *testing.T,
	assembly integrationAssembly,
	adapter *proc.Adapter,
	sessionID string,
) {
	t.Helper()
	state, readErr := assembly.repository.ReadState(sessionID)
	if readErr != nil {
		t.Errorf("cleanup: ReadState(%s): %v", sessionID, readErr)
		return
	}
	if state == nil {
		return
	}
	running, ok := state.(*session.RunningState)
	if !ok {
		return
	}
	provisionDeps, provErr := provision.New(provision.Deps{
		Paths:    assembly.paths,
		Process:  lifecycle.ProcAdapter{Adapter: adapter},
		Identity: process.New(process.Options{}),
		Clock:    session.SystemClock{},
		Installation: func(context.Context) (install.Installation, error) {
			return assembly.installation, nil
		},
	})
	if provErr != nil {
		t.Errorf("cleanup: provision.New: %v", provErr)
		return
	}
	p, planErr := provisionDeps.PlanFromRun(running.ID, running.LaunchIntent, running.CurrentRun)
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
	defer stopCancel()
	result, stopErr := adapter.Stop(stopCtx, p, client)
	if stopErr != nil || !result.Complete {
		t.Errorf("cleanup stop incomplete: err=%v result=%+v", stopErr, result)
	}
}

// queryEnvelope 是 status 的 JSON envelope 形状。
type queryEnvelope struct {
	OK      bool                `json:"ok"`
	Command protocol.Descriptor `json:"command"`
	Data    struct {
		Session struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			Lifecycle string `json:"lifecycle"`
		} `json:"session"`
		Durable struct {
			Storage    string `json:"storage"`
			StatePath  string `json:"statePath"`
			CurrentRun struct {
				Port           int      `json:"port"`
				WhistleVersion string   `json:"whistleVersion"`
				LanURLs        []string `json:"lanUrls"`
			} `json:"currentRun"`
			LastRun struct {
				Port int `json:"port"`
			} `json:"lastRun"`
		} `json:"durable"`
		Health struct {
			Status     string   `json:"status"`
			ProbeScope string   `json:"probeScope"`
			Version    string   `json:"version"`
			Port       int      `json:"port"`
			LanURLs    []string `json:"lanUrls"`
			Drifts     []struct {
				Code string `json:"code"`
			} `json:"drifts"`
		} `json:"health"`
		Warnings []protocol.Warning `json:"warnings"`
		Hints    []protocol.Hint    `json:"hints"`
	} `json:"data"`
	Error *protocol.Error `json:"error"`
}

// listItem 是 list 的一个 item（正常投影）。
type listItem struct {
	Session struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Lifecycle string `json:"lifecycle"`
	} `json:"session"`
	Health struct {
		Status     string `json:"status"`
		ProbeScope string `json:"probeScope"`
	} `json:"health"`
}

// listEnvelope 是 list 的 JSON envelope 形状。
type listEnvelope struct {
	OK      bool                `json:"ok"`
	Command protocol.Descriptor `json:"command"`
	Data    []listItem          `json:"data"`
	Meta    struct {
		Count   int  `json:"count"`
		Partial bool `json:"partial"`
	} `json:"meta"`
	Error *protocol.Error `json:"error"`
}

// TestIntegrationSessionListStatus 在真实 Whistle 2.10.9 上验证两个只读查询命令。
func TestIntegrationSessionListStatus(t *testing.T) {
	requireProcessTable(t)
	home := t.TempDir()
	whistlePath := filepath.Join(t.TempDir(), "whistle-data")
	if err := os.MkdirAll(whistlePath, 0o700); err != nil {
		t.Fatalf("mkdir whistle data: %v", err)
	}
	if node := os.Getenv("W2X_TEST_NODE"); node != "" {
		t.Setenv("PATH", filepath.Dir(node)+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	t.Setenv("HOME", home)
	t.Setenv("WHISTLE_PATH", whistlePath)
	installation := integrationInstallation(t, home, whistlePath)

	adapter := proc.New(proc.Options{})
	assembly := newIntegrationAssembly(t, installation, adapter, create.ProcAdapter{Adapter: adapter})
	deps := assembly.deps
	paths := assembly.paths
	repository := assembly.repository
	provisionDeps, err := provision.New(provision.Deps{
		Paths: paths, Process: provision.ProcAdapter{Adapter: adapter},
		Identity: process.New(process.Options{}), Clock: session.SystemClock{},
		Installation: func(context.Context) (install.Installation, error) { return installation, nil },
	})
	if err != nil {
		t.Fatalf("provision.New: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	// 收尾：用 proc 的 stop 停掉仍运行的实例；不使用 pkill/killall。
	t.Cleanup(func() {
		items, listErr := repository.ListStates()
		if listErr != nil {
			return
		}
		for _, item := range items {
			running, ok := item.State.(*session.RunningState)
			if !ok {
				continue
			}
			p, planErr := provisionDeps.PlanFromRun(running.ID, running.LaunchIntent, running.CurrentRun)
			if planErr != nil {
				t.Errorf("cleanup: PlanFromRun: %v", planErr)
				continue
			}
			client, clientErr := control.New(running.CurrentRun.Proxy.Port)
			if clientErr != nil {
				t.Errorf("cleanup: control.New: %v", clientErr)
				continue
			}
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 60*time.Second)
			result, stopErr := adapter.Stop(stopCtx, p, client)
			stopCancel()
			if stopErr != nil || !result.Complete {
				t.Errorf("cleanup stop incomplete: err=%v result=%+v", stopErr, result)
			}
		}
	})

	firstName := fmt.Sprintf("qa-%x", time.Now().UnixNano()&0xffffff)
	secondName := fmt.Sprintf("qb-%x", time.Now().UnixNano()&0xffffff)

	code, stdout, stderr := runFullCLI(ctx, deps, "session", "new", firstName, "--no-global-plugins", "--no-default-profile")
	if code != 0 {
		t.Fatalf("session new %s exit=%d stderr=%s stdout=%s", firstName, code, stderr, stdout)
	}
	first := decodeSessionEnvelope(t, stdout)
	registerSessionCleanup(t, deps, assembly, adapter, first.Data.Session.Session.ID)
	firstPort := first.Data.Session.Durable.CurrentRun.Port

	code, stdout, stderr = runFullCLI(ctx, deps, "session", "new", secondName, "--no-global-plugins", "--no-default-profile")
	if code != 0 {
		t.Fatalf("session new %s exit=%d stderr=%s stdout=%s", secondName, code, stderr, stdout)
	}
	second := decodeSessionEnvelope(t, stdout)
	secondID := second.Data.Session.Session.ID
	registerSessionCleanup(t, deps, assembly, adapter, secondID)

	code, stdout, stderr = runFullCLI(ctx, deps, "session", "stop", secondID)
	if code != 0 {
		t.Fatalf("session stop exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}

	// 1. list JSON：按 name 升序，running 有 summary 健康，stopped 固定 not-probed。
	code, stdout, stderr = runFullCLI(ctx, deps, "session", "list")
	if code != 0 {
		t.Fatalf("session list exit=%d stderr=%s", code, stderr)
	}
	var listed listEnvelope
	if err := json.Unmarshal([]byte(stdout), &listed); err != nil {
		t.Fatalf("decode list: %v (%s)", err, stdout)
	}
	if listed.Command.ID != "session.list" || listed.Command.DataVersion != 2 || !listed.OK {
		t.Fatalf("list envelope = %+v", listed)
	}
	if listed.Meta.Count != len(listed.Data) || listed.Meta.Partial {
		t.Fatalf("list meta = %+v", listed.Meta)
	}
	byName := map[string]listItem{}
	names := []string{}
	for _, item := range listed.Data {
		byName[item.Session.Name] = item
		names = append(names, item.Session.Name)
	}
	if len(names) != 2 || names[0] != firstName || names[1] != secondName {
		t.Fatalf("list order = %v", names)
	}
	if got := byName[firstName]; got.Session.Lifecycle != "running" ||
		got.Health.Status != "healthy" || got.Health.ProbeScope != "summary" {
		t.Fatalf("running item = %+v", got)
	}
	if got := byName[secondName]; got.Session.Lifecycle != "stopped" || got.Health.Status != "not-probed" {
		t.Fatalf("stopped item = %+v", got)
	}

	// 2. list NDJSON：start/item/item/end，count 与实际条数一致。
	code, stdout, stderr = runFullCLI(ctx, deps, "session", "list", "--format", "ndjson")
	if code != 0 {
		t.Fatalf("session list ndjson exit=%d stderr=%s", code, stderr)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 4 {
		t.Fatalf("ndjson frames = %d (%s)", len(lines), stdout)
	}
	itemCount := 0
	for _, line := range lines {
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("decode ndjson line: %v (%s)", err, line)
		}
		switch event["type"] {
		case "item":
			itemCount++
		case "end":
			meta, _ := event["meta"].(map[string]any)
			if event["ok"] != true || meta["count"] != float64(itemCount) {
				t.Fatalf("end event = %v", event)
			}
		}
	}
	if itemCount != 2 {
		t.Fatalf("ndjson items = %d", itemCount)
	}

	// 3. status running：full 探测 healthy，版本/端口/LAN 与实施中的实例一致。
	code, stdout, stderr = runFullCLI(ctx, deps, "session", "status", firstName)
	if code != 0 {
		t.Fatalf("session status exit=%d stderr=%s", code, stderr)
	}
	var runningStatus queryEnvelope
	if err := json.Unmarshal([]byte(stdout), &runningStatus); err != nil {
		t.Fatalf("decode status: %v (%s)", err, stdout)
	}
	if runningStatus.Command.ID != "session.status" || runningStatus.Data.Session.Lifecycle != "running" {
		t.Fatalf("status envelope = %+v", runningStatus)
	}
	if runningStatus.Data.Health.Status != "healthy" || runningStatus.Data.Health.ProbeScope != "full" {
		t.Fatalf("health = %+v", runningStatus.Data.Health)
	}
	if runningStatus.Data.Health.Version != "2.10.9" || runningStatus.Data.Health.Port != firstPort {
		t.Fatalf("health = %+v", runningStatus.Data.Health)
	}
	if len(runningStatus.Data.Health.Drifts) != 0 || len(runningStatus.Data.Warnings) != 0 {
		t.Fatalf("unexpected drift/warnings = %+v %+v", runningStatus.Data.Health.Drifts, runningStatus.Data.Warnings)
	}
	if len(runningStatus.Data.Hints) != 0 {
		t.Fatalf("healthy status must not suggest next steps: %+v", runningStatus.Data.Hints)
	}

	// 4. status stopped：固定 not-probed，并带 session start 建议。
	code, stdout, stderr = runFullCLI(ctx, deps, "session", "status", secondName)
	if code != 0 {
		t.Fatalf("session status stopped exit=%d stderr=%s", code, stderr)
	}
	var stoppedStatus queryEnvelope
	if err := json.Unmarshal([]byte(stdout), &stoppedStatus); err != nil {
		t.Fatalf("decode stopped status: %v (%s)", err, stdout)
	}
	if stoppedStatus.Data.Session.Lifecycle != "stopped" || stoppedStatus.Data.Health.Status != "not-probed" {
		t.Fatalf("stopped status = %+v", stoppedStatus.Data)
	}
	if len(stoppedStatus.Data.Hints) != 1 || stoppedStatus.Data.Hints[0].Code != "SESSION_START" {
		t.Fatalf("stopped hints = %+v", stoppedStatus.Data.Hints)
	}

	// 5. 收尾：显式 stop 剩余实例，并确认端口不再应答。
	code, stdout, stderr = runFullCLI(ctx, deps, "session", "stop", firstName)
	if code != 0 {
		t.Fatalf("cleanup stop exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	waitForPortClosed(t, firstPort, 30*time.Second)
}

// killEnvelope 是 `session.kill` 的 JSON envelope。
type killEnvelope struct {
	OK      bool                `json:"ok"`
	Command protocol.Descriptor `json:"command"`
	Data    struct {
		Changed bool `json:"changed"`
		Session struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"session"`
		OperationID string `json:"operationId"`
		DeletedAt   string `json:"deletedAt"`
		Resources   struct {
			Process    string `json:"process"`
			Sidecars   string `json:"sidecars"`
			Storage    string `json:"storage"`
			Runtime    string `json:"runtime"`
			Operations string `json:"operations"`
			State      string `json:"state"`
		} `json:"resources"`
	} `json:"data"`
	Warnings []protocol.Warning `json:"warnings"`
	Error    *protocol.Error    `json:"error"`
}

// TestIntegrationSessionKillLifecycle 在真实 Whistle 2.10.9 上验证
// new → curl → kill → 再次 kill，以及 new → stop → kill 两条路径的永久删除。
func TestIntegrationSessionKillLifecycle(t *testing.T) {
	requireProcessTable(t)
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is required for the proxy round trip")
	}
	home := t.TempDir()
	whistlePath := filepath.Join(t.TempDir(), "whistle-data")
	if err := os.MkdirAll(whistlePath, 0o700); err != nil {
		t.Fatalf("mkdir whistle data: %v", err)
	}
	if node := os.Getenv("W2X_TEST_NODE"); node != "" {
		t.Setenv("PATH", filepath.Dir(node)+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	t.Setenv("HOME", home)
	t.Setenv("WHISTLE_PATH", whistlePath)
	installation := integrationInstallation(t, home, whistlePath)

	adapter := proc.New(proc.Options{})
	assembly := newIntegrationAssembly(t, installation, adapter, create.ProcAdapter{Adapter: adapter})
	deps := assembly.deps
	paths := assembly.paths
	repository := assembly.repository
	store := assembly.store
	installFn := func(context.Context) (install.Installation, error) { return installation, nil }
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	// 收尾：任何运行中的实例都用 proc 的 stop 收敛；不使用 pkill/killall。
	t.Cleanup(func() {
		items, listErr := repository.ListStates()
		if listErr != nil {
			return
		}
		for _, item := range items {
			running, ok := item.State.(*session.RunningState)
			if !ok {
				continue
			}
			provisionDeps, provErr := provision.New(provision.Deps{
				Paths: paths, Process: lifecycle.ProcAdapter{Adapter: adapter},
				Identity: process.New(process.Options{}), Clock: session.SystemClock{},
				Installation: installFn,
			})
			if provErr != nil {
				t.Errorf("cleanup: provision.New: %v", provErr)
				continue
			}
			p, planErr := provisionDeps.PlanFromRun(running.ID, running.LaunchIntent, running.CurrentRun)
			if planErr != nil {
				t.Errorf("cleanup: PlanFromRun: %v", planErr)
				continue
			}
			client, clientErr := control.New(running.CurrentRun.Proxy.Port)
			if clientErr != nil {
				t.Errorf("cleanup: control.New: %v", clientErr)
				continue
			}
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 60*time.Second)
			result, stopErr := adapter.Stop(stopCtx, p, client)
			stopCancel()
			if stopErr != nil || !result.Complete {
				t.Errorf("cleanup stop incomplete: err=%v result=%+v", stopErr, result)
			}
		}
	})

	backend := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		_, _ = response.Write([]byte("w2x-kill-ok"))
	}))
	t.Cleanup(backend.Close)

	// 1. new → curl → kill
	name := fmt.Sprintf("it-%x", time.Now().UnixNano()&0xffffff)
	code, stdout, stderr := runCLIWith(ctx, deps, "session", "new", name, "--no-global-plugins", "--no-default-profile")
	if code != 0 {
		t.Fatalf("session new exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	created := decodeSessionEnvelope(t, stdout)
	sessionID := created.Data.Session.Session.ID
	registerSessionCleanup(t, deps, assembly, adapter, sessionID)
	port := created.Data.Session.Durable.CurrentRun.Port
	state, err := repository.ReadState(sessionID)
	if err != nil || state == nil {
		t.Fatalf("ReadState: %v", err)
	}
	running, ok := state.(*session.RunningState)
	if !ok {
		t.Fatalf("state = %T", state)
	}
	nonce := running.CurrentRun.IdentityNonce
	storageDir := running.Storage.StorageDir
	metadataFile := running.CurrentRun.MetadataFile
	errorFile := running.CurrentRun.ErrorFile
	if body := curlViaProxy(t, port, backend.URL); !strings.Contains(body, "w2x-kill-ok") {
		t.Fatalf("proxied body = %q", body)
	}

	code, stdout, stderr = runCLIWith(ctx, deps, "session", "kill", sessionID)
	if code != 0 {
		t.Fatalf("session kill exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	if strings.Contains(stdout, nonce) {
		t.Fatalf("kill output must not expose the identity nonce")
	}
	var killed killEnvelope
	if err := json.Unmarshal([]byte(stdout), &killed); err != nil {
		t.Fatalf("decode kill envelope: %v (%s)", err, stdout)
	}
	if killed.Error != nil || killed.Command.ID != "session.kill" || !killed.Data.Changed ||
		killed.Data.Session.ID != sessionID || killed.Data.DeletedAt == "" {
		t.Fatalf("kill data = %+v", killed)
	}
	if killed.Data.Resources.Process != "deleted" || killed.Data.Resources.Storage != "deleted" ||
		killed.Data.Resources.State != "deleted" {
		t.Fatalf("resources = %+v", killed.Data.Resources)
	}
	// 进程全部退出、storage 与 runtime artifact 都被删除。
	waitForPortClosed(t, port, 30*time.Second)
	if _, statErr := os.Stat(storageDir); !os.IsNotExist(statErr) {
		t.Fatalf("Whistle storage must be deleted by kill: %v", statErr)
	}
	for _, path := range []string{metadataFile, errorFile} {
		if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
			t.Fatalf("runtime artifact must be deleted by kill: %s (%v)", path, statErr)
		}
	}
	if remaining, readErr := repository.ReadState(sessionID); readErr != nil || remaining != nil {
		t.Fatalf("state must be deleted: %+v (%v)", remaining, readErr)
	}
	record, recErr := repository.ReadNameRecord(name)
	if recErr != nil || record != nil {
		t.Fatalf("name mapping must be finalized: %+v (%v)", record, recErr)
	}
	receipt, receiptErr := store.Lookup(sessionID)
	if receiptErr != nil || receipt == nil {
		t.Fatalf("receipt = %+v (%v)", receipt, receiptErr)
	}
	if receipt.Phase != killstore.PhaseCompleted || !receipt.NameMappingFinalized || receipt.DeletedAt == nil {
		t.Fatalf("receipt = %+v", receipt)
	}
	ledgerPath, err := store.FilePath()
	if err != nil {
		t.Fatalf("store.FilePath: %v", err)
	}
	ledger, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	if strings.Contains(string(ledger), nonce) || strings.Contains(string(ledger), storageDir) {
		t.Fatalf("kill receipt must not contain nonce or internal storage path")
	}

	// 2. 再次 kill：exit 0、changed=false、SESSION_ALREADY_KILLED。
	code, stdout, stderr = runCLIWith(ctx, deps, "session", "kill", sessionID)
	if code != 0 {
		t.Fatalf("second kill exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	var repeated killEnvelope
	if err := json.Unmarshal([]byte(stdout), &repeated); err != nil {
		t.Fatalf("decode repeated kill: %v (%s)", err, stdout)
	}
	if repeated.Data.Changed {
		t.Fatalf("repeated kill must not report changed")
	}
	found := false
	for _, item := range repeated.Warnings {
		if item.Code == "SESSION_ALREADY_KILLED" {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings = %+v", repeated.Warnings)
	}

	// 3. new → stop → kill
	secondName := fmt.Sprintf("it-%x", (time.Now().UnixNano()+1)&0xffffff)
	code, stdout, stderr = runCLIWith(ctx, deps, "session", "new", secondName, "--no-global-plugins", "--no-default-profile")
	if code != 0 {
		t.Fatalf("second session new exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	second := decodeSessionEnvelope(t, stdout)
	secondID := second.Data.Session.Session.ID
	registerSessionCleanup(t, deps, assembly, adapter, secondID)
	code, stdout, stderr = runCLIWith(ctx, deps, "session", "stop", secondID)
	if code != 0 {
		t.Fatalf("session stop exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	stopped := decodeSessionEnvelope(t, stdout)
	secondPort := stopped.Data.Session.Durable.LastRun.Port
	waitForPortClosed(t, secondPort, 30*time.Second)
	code, stdout, stderr = runCLIWith(ctx, deps, "session", "kill", secondID)
	if code != 0 {
		t.Fatalf("kill stopped session exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	var stoppedKill killEnvelope
	if err := json.Unmarshal([]byte(stdout), &stoppedKill); err != nil {
		t.Fatalf("decode stopped kill: %v (%s)", err, stdout)
	}
	if !stoppedKill.Data.Changed {
		t.Fatalf("stopped kill must report changed")
	}
	if remaining, readErr := repository.ReadState(secondID); readErr != nil || remaining != nil {
		t.Fatalf("stopped session state must be deleted: %+v (%v)", remaining, readErr)
	}
	if record, recErr := repository.ReadNameRecord(secondName); recErr != nil || record != nil {
		t.Fatalf("second name mapping must be finalized: %+v (%v)", record, recErr)
	}
	if receipt, receiptErr := store.Lookup(secondID); receiptErr != nil || receipt == nil ||
		receipt.Phase != killstore.PhaseCompleted {
		t.Fatalf("second receipt = %+v (%v)", receipt, receiptErr)
	}
}

// TestIntegrationWorkspaceAttachmentLifecycle 在真实 Whistle 2.10.9 上跑通 workspace attachment 闭环：
// 子目录内 new（自动 attach）→ 无 positional 的 stop/start 命中同一 Session → detach → 无 positional
// 的 stop 返回 SESSION_TARGET_REQUIRED → attach → kill（binding 被移除、detachedWorkspaces 正确）。
func TestIntegrationWorkspaceAttachmentLifecycle(t *testing.T) {
	requireProcessTable(t)
	home := t.TempDir()
	whistlePath := filepath.Join(t.TempDir(), "whistle-data")
	if err := os.MkdirAll(whistlePath, 0o700); err != nil {
		t.Fatalf("mkdir whistle data: %v", err)
	}
	if node := os.Getenv("W2X_TEST_NODE"); node != "" {
		t.Setenv("PATH", filepath.Dir(node)+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	t.Setenv("HOME", home)
	t.Setenv("WHISTLE_PATH", whistlePath)
	installation := integrationInstallation(t, home, whistlePath)

	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	bindings, err := workspace.NewRepository(paths)
	if err != nil {
		t.Fatalf("workspace.NewRepository: %v", err)
	}

	// 测试 workspace 一律是临时目录：repo/app 作为命令 cwd，绝不在仓库目录里创建绑定。
	workspaceRoot := t.TempDir()
	childDir := filepath.Join(workspaceRoot, "app")
	if err := os.MkdirAll(childDir, 0o700); err != nil {
		t.Fatalf("mkdir workspace child: %v", err)
	}
	canonical, err := workspace.OSIdentity{Cwd: func() (string, error) { return childDir, nil }}.Current()
	if err != nil {
		t.Fatalf("workspace identity: %v", err)
	}
	previousCwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if err := os.Chdir(childDir); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chdir(previousCwd) })

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	adapter := proc.New(proc.Options{})
	assembly := newIntegrationAssembly(t, installation, adapter, create.ProcAdapter{Adapter: adapter})
	deps := assembly.deps
	repository := assembly.repository
	// 收尾：失败时用 proc 的 stop 停掉仍运行的实例；不使用 pkill/killall。
	t.Cleanup(func() {
		items, listErr := repository.ListStates()
		if listErr != nil {
			return
		}
		for _, item := range items {
			running, ok := item.State.(*session.RunningState)
			if !ok {
				continue
			}
			provDeps, provErr := provision.New(provision.Deps{
				Paths: paths, Process: lifecycle.ProcAdapter{Adapter: adapter},
				Identity: process.New(process.Options{}), Clock: session.SystemClock{},
			})
			if provErr != nil {
				continue
			}
			p, planErr := provDeps.PlanFromRun(running.ID, running.LaunchIntent, running.CurrentRun)
			if planErr != nil {
				continue
			}
			client, clientErr := control.New(running.CurrentRun.Proxy.Port)
			if clientErr != nil {
				continue
			}
			stopCtx, stopCancel := context.WithTimeout(context.Background(), 60*time.Second)
			result, stopErr := adapter.Stop(stopCtx, p, client)
			stopCancel()
			if stopErr != nil || !result.Complete {
				t.Errorf("cleanup stop incomplete: err=%v result=%+v", stopErr, result)
			}
		}
	})

	name := fmt.Sprintf("it-attach-%x", time.Now().UnixNano()&0xffffff)
	// 1. 在子目录里 new：成功后必须已经 auto-attach 当前 workspace。
	code, stdout, stderr := runCLIWith(ctx, deps, "session", "new", name, "--no-global-plugins", "--no-default-profile")
	if code != 0 {
		t.Fatalf("session new exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	created := decodeSessionEnvelope(t, stdout)
	sessionID := created.Data.Session.Session.ID
	registerSessionCleanup(t, deps, assembly, adapter, sessionID)
	binding, err := bindings.Read(canonical)
	if err != nil || binding == nil || binding.SessionID != sessionID {
		t.Fatalf("auto-attach binding = %+v err=%v", binding, err)
	}
	state, err := repository.ReadState(sessionID)
	if err != nil || state == nil || len(state.Identity().Attachments) != 1 {
		t.Fatalf("attachments after new = %+v err=%v", state, err)
	}

	// 2. 省略 positional 的 stop/start 必须命中同一 Session。
	code, stdout, stderr = runCLIWith(ctx, deps, "session", "stop")
	if code != 0 {
		t.Fatalf("session stop exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	if stopData := decodeSessionEnvelope(t, stdout); stopData.Data.Session.Session.ID != sessionID ||
		stopData.Data.Session.Session.Lifecycle != "stopped" {
		t.Fatalf("ambient stop data = %+v", stopData)
	}
	code, stdout, stderr = runCLIWith(ctx, deps, "session", "start")
	if code != 0 {
		t.Fatalf("session start exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	if startData := decodeSessionEnvelope(t, stdout); startData.Data.Session.Session.ID != sessionID ||
		startData.Data.Session.Session.Lifecycle != "running" {
		t.Fatalf("ambient start data = %+v", startData)
	}

	// 3. detach 之后当前目录不再有目标。
	code, stdout, stderr = runCLIWith(ctx, deps, "session", "detach")
	if code != 0 {
		t.Fatalf("session detach exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	if binding, readErr := bindings.Read(canonical); readErr != nil || binding != nil {
		t.Fatalf("binding must be removed by detach: %+v err=%v", binding, readErr)
	}
	code, _, stderr = runCLIWith(ctx, deps, "session", "stop")
	if code != 1 {
		t.Fatalf("stop without target: exit=%d stderr=%s", code, stderr)
	}
	if value := decodeJSON(t, stderr)["error"].(map[string]any)["code"]; value != session.CodeTargetRequired {
		t.Fatalf("stop without target code = %v", value)
	}

	// 4. attach 之后 kill：binding 被移除，receipt 的 detachedWorkspaces 是真实 workspace 路径。
	code, stdout, stderr = runCLIWith(ctx, deps, "session", "attach", name)
	if code != 0 {
		t.Fatalf("session attach exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	code, stdout, stderr = runCLIWith(ctx, deps, "session", "kill", name)
	if code != 0 {
		t.Fatalf("session kill exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	var killEnvelope struct {
		OK   bool `json:"ok"`
		Data struct {
			Changed            bool     `json:"changed"`
			DetachedWorkspaces []string `json:"detachedWorkspaces"`
			Resources          struct {
				Config            string `json:"config"`
				WorkspaceBindings string `json:"workspaceBindings"`
			} `json:"resources"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &killEnvelope); err != nil {
		t.Fatalf("decode kill envelope: %v (%s)", err, stdout)
	}
	if !killEnvelope.OK || !killEnvelope.Data.Changed {
		t.Fatalf("kill envelope = %+v", killEnvelope)
	}
	if len(killEnvelope.Data.DetachedWorkspaces) != 1 || killEnvelope.Data.DetachedWorkspaces[0] != canonical.Path {
		t.Fatalf("detachedWorkspaces = %v, want [%s]", killEnvelope.Data.DetachedWorkspaces, canonical.Path)
	}
	if killEnvelope.Data.Resources.WorkspaceBindings != "deleted" {
		t.Fatalf("workspaceBindings = %s", killEnvelope.Data.Resources.WorkspaceBindings)
	}
	if killEnvelope.Data.Resources.Config != "absent" && killEnvelope.Data.Resources.Config != "deleted" {
		t.Fatalf("config = %s", killEnvelope.Data.Resources.Config)
	}
	if binding, readErr := bindings.Read(canonical); readErr != nil || binding != nil {
		t.Fatalf("binding must be removed by kill: %+v err=%v", binding, readErr)
	}
	if state, readErr := repository.ReadState(sessionID); readErr != nil || state != nil {
		t.Fatalf("session state must be deleted: %+v err=%v", state, readErr)
	}
}

// proxyStatusCode 走代理访问 backend，返回 HTTP 状态码。
//
// 规则用例需要看状态码（`statusCode://` mock），而公共 helper 只看正文。
func proxyStatusCode(t *testing.T, port int, backendURL string) int {
	t.Helper()
	proxyURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "curl", "-sS", "--max-time", "20",
		"-o", os.DevNull, "-w", "%{http_code}",
		"-x", proxyURL, "--noproxy", "", backendURL)
	command.Env = append(os.Environ(), "NO_PROXY=", "no_proxy=")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("curl via proxy failed: %v (%s)", err, output)
	}
	code, convErr := strconv.Atoi(strings.TrimSpace(string(output)))
	if convErr != nil {
		t.Fatalf("curl status output = %q", output)
	}
	return code
}

// TestIntegrationSessionRulesMaterialization 在真实 Whistle 2.10.9 上验证检查点 2 的物化闭环：
// new → store+materializer 写入 Session 规则 → curl 命中 → stop/start 规则仍在 → 篡改后 drift →
// `--rebuild-rules` 恢复 → kill 删除配置且无残留。
//
// 这是本工作包里唯一同时覆盖 store、materializer、lifecycle 与 kill 的真实环境用例；沙箱禁止
// 平台进程数据不可读时整例跳过（mutation 锁与所有权证明依赖真实 birth identity）。
func TestIntegrationSessionRulesMaterialization(t *testing.T) {
	requireProcessTable(t)
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is required for the proxy round trip")
	}
	home := t.TempDir()
	whistlePath := filepath.Join(t.TempDir(), "whistle-data")
	if err := os.MkdirAll(whistlePath, 0o700); err != nil {
		t.Fatalf("mkdir whistle data: %v", err)
	}
	if node := os.Getenv("W2X_TEST_NODE"); node != "" {
		t.Setenv("PATH", filepath.Dir(node)+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	t.Setenv("HOME", home)
	t.Setenv("WHISTLE_PATH", whistlePath)
	installation := integrationInstallation(t, home, whistlePath)

	adapter := proc.New(proc.Options{})
	processPort := &recordingProcess{inner: create.ProcAdapter{Adapter: adapter}}
	assembly := newIntegrationAssembly(t, installation, adapter, processPort)
	deps := assembly.deps

	backend := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		_, _ = response.Write([]byte("w2x-rules-ok"))
	}))
	t.Cleanup(backend.Close)

	name := fmt.Sprintf("it-rules-%x", time.Now().UnixNano()&0xffffff)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	code, stdout, stderr := runCLIWith(ctx, deps, "session", "new", name, "--no-global-plugins", "--no-default-profile")
	if code != 0 {
		t.Fatalf("session new exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	created := decodeEnvelope(t, stdout)
	sessionID := created.Data.Session.Session.ID
	registerSessionCleanup(t, deps, assembly, adapter, sessionID)
	port := created.Data.Session.Durable.CurrentRun.Port
	client, err := control.New(port)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}

	// new 之后 baseline 必须已经物化：规则列表正文以 HTTPS intercept 基线开头且被选中。
	lists, failure := client.ReadManagedLists(ctx)
	if failure != nil {
		t.Fatalf("ReadManagedLists: %v", failure)
	}
	sessionList := lists.List(control.ManagedSessionListName)
	if !sessionList.Present || !sessionList.Selected || sessionList.Value != control.HTTPSInterceptBaseline {
		t.Fatalf("bootstrap session list = %+v", sessionList)
	}

	// 用 store + materializer 直接写入一条 Session 规则（rules 命令属于后续包）。
	paths := assembly.paths
	rulesStore, err := configstore.New(configstore.Options{Paths: paths, Locks: assembly.locker})
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	materializer, err := materialize.New(materialize.Deps{
		Store: rulesStore, Client: control.New, Clock: session.SystemClock{},
	})
	if err != nil {
		t.Fatalf("materialize.New: %v", err)
	}
	operationID, err := session.NewUUIDv4()
	if err != nil {
		t.Fatalf("NewUUIDv4: %v", err)
	}
	handle, err := assembly.locker.Acquire(storage.SessionLockResource(sessionID),
		lock.OperationRulesMutate, operationID)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	ruleSet, err := rules.NewSet([]rules.Rule{{Name: "mock-418", Value: "* statusCode://418"}})
	if err != nil {
		t.Fatalf("rules.NewSet: %v", err)
	}
	if _, err := rulesStore.AppendSessionRules(sessionID, ruleSet, configstore.RevisionMeta{
		Operation:   configstore.OperationAdd,
		OperationID: operationID,
		CreatedAt:   session.FormatTimestamp(time.Now()),
	}, handle); err != nil {
		t.Fatalf("AppendSessionRules: %v", err)
	}
	if err := materializer.ReconcileStart(ctx, materialize.Input{
		SessionID: sessionID, Port: port, OperationID: operationID, Lock: handle,
	}); err != nil {
		t.Fatalf("ReconcileStart: %v", err)
	}
	release := assembly.locker.Release(handle)
	if !release.Released {
		t.Fatalf("release session lock: %s", release.Reason)
	}
	if got := proxyStatusCode(t, port, backend.URL); got != 418 {
		t.Fatalf("proxied status = %d, want the mocked 418", got)
	}

	// stop/start 之后规则必须仍在（检查点 1 的握手曾经把 Session 列表写回只含基线的正文）。
	if code, out, errOut := runCLIWith(ctx, deps, "session", "stop", sessionID); code != 0 {
		t.Fatalf("session stop exit=%d stderr=%s stdout=%s", code, errOut, out)
	}
	if code, out, errOut := runCLIWith(ctx, deps, "session", "start", sessionID); code != 0 {
		t.Fatalf("session start exit=%d stderr=%s stdout=%s", code, errOut, out)
	}
	// status 的 data 直接就是 SessionStatusItem，形状与 new/start 的 {changed, session} 不同。
	var restarted queryEnvelope
	if err := json.Unmarshal([]byte(mustStdout(t, deps, "session", "status", sessionID)), &restarted); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	port = restarted.Data.Durable.CurrentRun.Port
	client, err = control.New(port)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	lists, failure = client.ReadManagedLists(ctx)
	if failure != nil {
		t.Fatalf("ReadManagedLists: %v", failure)
	}
	sessionList = lists.List(control.ManagedSessionListName)
	if !strings.HasPrefix(sessionList.Value, control.HTTPSInterceptBaseline) ||
		!strings.Contains(sessionList.Value, "* statusCode://418") || !sessionList.Selected {
		t.Fatalf("session list after restart = %+v", sessionList)
	}
	if got := proxyStatusCode(t, port, backend.URL); got != 418 {
		t.Fatalf("proxied status after restart = %d", got)
	}

	// 篡改 Session 列表：normal start 必须报 drift 并回到 stopped。
	if _, failure := client.WriteManagedList(ctx, control.ManagedSessionListName,
		control.HTTPSInterceptBaseline+"* statusCode://500\n", true); failure != nil {
		t.Fatalf("tamper WriteManagedList: %v", failure)
	}
	if code, out, errOut := runCLIWith(ctx, deps, "session", "stop", sessionID); code != 0 {
		t.Fatalf("session stop exit=%d stderr=%s stdout=%s", code, errOut, out)
	}
	code, _, driftStdout := runCLIWith(ctx, deps, "session", "start", sessionID)
	if code != 1 {
		t.Fatalf("drifted start exit=%d stdout=%s", code, driftStdout)
	}
	driftEnvelope := decodeEnvelope(t, driftStdout)
	if driftEnvelope.Error == nil || driftEnvelope.Error.Code != materialize.CodeArtifactDrift {
		t.Fatalf("drifted start error = %+v", driftEnvelope.Error)
	}
	var stoppedAfterDrift queryEnvelope
	if err := json.Unmarshal([]byte(mustStdout(t, deps, "session", "status", sessionID)), &stoppedAfterDrift); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if stoppedAfterDrift.Data.Session.Lifecycle != "stopped" {
		t.Fatalf("lifecycle after drift = %s", stoppedAfterDrift.Data.Session.Lifecycle)
	}

	// `--rebuild-rules` 用本地 canonical revision 恢复正文。
	if code, out, errOut := runCLIWith(ctx, deps, "session", "start", sessionID, "--rebuild-rules"); code != 0 {
		t.Fatalf("rebuild start exit=%d stderr=%s stdout=%s", code, errOut, out)
	}
	var recovered queryEnvelope
	if err := json.Unmarshal([]byte(mustStdout(t, deps, "session", "status", sessionID)), &recovered); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	port = recovered.Data.Durable.CurrentRun.Port
	client, err = control.New(port)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	if got := proxyStatusCode(t, port, backend.URL); got != 418 {
		t.Fatalf("proxied status after rebuild = %d", got)
	}

	// kill 删除配置与 state，不留残留。
	statePath := recovered.Data.Durable.StatePath
	sessionDirectory := filepath.Dir(statePath)
	if code, out, errOut := runCLIWith(ctx, deps, "session", "kill", sessionID); code != 0 {
		t.Fatalf("session kill exit=%d stderr=%s stdout=%s", code, errOut, out)
	}
	if _, err := os.Stat(sessionDirectory); !os.IsNotExist(err) {
		t.Fatalf("session directory must be gone after kill: %v", err)
	}
	remaining, err := assembly.store.Lookup(sessionID)
	if err != nil {
		t.Fatalf("Lookup receipt: %v", err)
	}
	if remaining == nil || remaining.Phase != killstore.PhaseCompleted {
		t.Fatalf("kill receipt = %+v", remaining)
	}
	if remaining.Resources.Config != killstore.StatusDeleted {
		t.Fatalf("config resource = %s", remaining.Resources.Config)
	}
	waitForPortClosed(t, port, 30*time.Second)
}

// mustStdout 执行一次 CLI 并返回 stdout，非零退出时直接失败。
func mustStdout(t *testing.T, deps Deps, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	code, stdout, stderr := runCLIWith(ctx, deps, args...)
	if code != 0 {
		t.Fatalf("%v exit=%d stderr=%s stdout=%s", args, code, stderr, stdout)
	}
	return stdout
}

// decodeEnvelope 解析普通命令 envelope（失败时返回零值 Error）。
func decodeEnvelope(t *testing.T, stdout string) sessionEnvelope {
	t.Helper()
	var envelope sessionEnvelope
	if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
		t.Fatalf("decode envelope: %v (%s)", err, stdout)
	}
	return envelope
}

// statsEnvelope 是 `session stats` 的 JSON 信封（集成用例只断言关键字段）。
type statsEnvelope struct {
	Command struct {
		ID          string `json:"id"`
		DataVersion int    `json:"dataVersion"`
	} `json:"command"`
	Data struct {
		Session struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			Incarnation string `json:"incarnation"`
		} `json:"session"`
		SampledAt string `json:"sampledAt"`
		Whistle   struct {
			PID          int    `json:"pid"`
			ProcessCount int    `json:"processCount"`
			RSSBytes     *int64 `json:"rssBytes"`
			CPU          struct {
				CumulativeMs *int64   `json:"cumulativeMs"`
				Percent      *float64 `json:"percent"`
				WindowMs     int64    `json:"windowMs"`
			} `json:"cpu"`
		} `json:"whistle"`
		Observers []struct {
			ObservationID string `json:"observationId"`
			Status        string `json:"status"`
			Reason        string `json:"reason"`
			Observation   *struct {
				Command  string `json:"command"`
				Phase    string `json:"phase"`
				Counters struct {
					Polls int64 `json:"polls"`
				} `json:"counters"`
			} `json:"observation"`
		} `json:"observers"`
		Totals struct {
			AliveObservers int   `json:"aliveObservers"`
			GoneObservers  int   `json:"goneObservers"`
			Polls          int64 `json:"polls"`
		} `json:"totals"`
	} `json:"data"`
	Warnings []protocol.Warning `json:"warnings"`
}

// TestIntegrationSessionStats 在真实 Whistle 上跑通 `session stats`（沙箱 skip）。
//
// 断言依据：
//   - whistle.pid 来自 durable run identity（`server-info.pid`，进程契约 §2），stats 直接复用；
//   - processCount 含 pfork 子孙（进程契约 §5：pfork 在 whistleStarted 之后以 detached 方式 fork，
//     父进程仍是 Whistle 主进程）。pfork 子进程可能出现得比握手晚，因此这里只要求 >= 1 且在主进程
//     出现后不早于它；"含子孙"的精确计数由 query 包的单测用固定进程表覆盖；
//   - CPU 窗口 1000 ms 与 percent 由累计 CPU 差计算（ADR 0019 R32，C7 基线见 get-data 契约 §15.7）。
func TestIntegrationSessionStats(t *testing.T) {
	requireProcessTable(t)
	home := t.TempDir()
	whistlePath := filepath.Join(t.TempDir(), "whistle-data")
	if err := os.MkdirAll(whistlePath, 0o700); err != nil {
		t.Fatalf("mkdir whistle data: %v", err)
	}
	if node := os.Getenv("W2X_TEST_NODE"); node != "" {
		t.Setenv("PATH", filepath.Dir(node)+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	t.Setenv("HOME", home)
	t.Setenv("WHISTLE_PATH", whistlePath)
	installation := integrationInstallation(t, home, whistlePath)

	adapter := proc.New(proc.Options{})
	assembly := newIntegrationAssembly(t, installation, adapter, create.ProcAdapter{Adapter: adapter})
	deps := assembly.deps
	paths := assembly.paths
	repository := assembly.repository
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()

	name := fmt.Sprintf("it-stats-%x", time.Now().UnixNano()&0xffffff)
	code, stdout, stderr := runCLIWith(ctx, deps, "session", "new", name, "--no-global-plugins", "--no-default-profile")
	if code != 0 {
		t.Fatalf("session new exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	created := decodeSessionEnvelope(t, stdout)
	sessionID := created.Data.Session.Session.ID
	registerSessionCleanup(t, deps, assembly, adapter, sessionID)

	state, err := repository.ReadState(sessionID)
	if err != nil || state == nil {
		t.Fatalf("ReadState: %v", err)
	}
	running, ok := state.(*session.RunningState)
	if !ok {
		t.Fatalf("state = %T", state)
	}

	// 用真实入口写一份观察者状态文件：生产 Writer + 生产进程身份，不是手写 JSON 夹具。
	writer, err := observers.Register(observers.Options{
		Paths:         paths,
		State:         repository,
		SessionID:     sessionID,
		Incarnation:   running.CurrentRun.IncarnationID,
		Command:       observers.CommandTrafficWait,
		WriteInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("observers.Register: %v", err)
	}
	writerClosed := false
	t.Cleanup(func() {
		if !writerClosed {
			_ = writer.Close()
		}
	})
	if err := writer.Update(observers.Counters{Polls: 5, BytesRead: 9000, Targets: 1}); err != nil {
		t.Fatalf("observers.Update: %v", err)
	}
	if err := writer.SetPhase(observers.PhaseObserving); err != nil {
		t.Fatalf("observers.SetPhase: %v", err)
	}

	code, stdout, stderr = runCLIWith(ctx, deps, "session", "stats", sessionID)
	if code != 0 {
		t.Fatalf("session stats exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	var stats statsEnvelope
	if err := json.Unmarshal([]byte(stdout), &stats); err != nil {
		t.Fatalf("decode stats: %v (%s)", err, stdout)
	}
	if stats.Command.ID != "session.stats" || stats.Command.DataVersion != 1 {
		t.Fatalf("command = %+v", stats.Command)
	}
	if stats.Data.Session.ID != sessionID || stats.Data.Session.Incarnation != running.CurrentRun.IncarnationID {
		t.Fatalf("session = %+v", stats.Data.Session)
	}
	if stats.Data.Whistle.PID != running.CurrentRun.APIPID {
		t.Fatalf("whistle pid = %d, want %d", stats.Data.Whistle.PID, running.CurrentRun.APIPID)
	}
	if stats.Data.Whistle.ProcessCount < 1 {
		t.Fatalf("processCount = %d (the Whistle main process must be present)", stats.Data.Whistle.ProcessCount)
	}
	if stats.Data.Whistle.CPU.WindowMs != 1000 {
		t.Fatalf("windowMs = %d", stats.Data.Whistle.CPU.WindowMs)
	}
	if stats.Data.Whistle.CPU.CumulativeMs == nil || stats.Data.Whistle.CPU.Percent == nil {
		t.Fatalf("cpu = %+v", stats.Data.Whistle.CPU)
	}
	if stats.Data.Whistle.RSSBytes == nil || *stats.Data.Whistle.RSSBytes <= 0 {
		t.Fatalf("rssBytes = %v", stats.Data.Whistle.RSSBytes)
	}
	if len(stats.Warnings) != 0 {
		t.Fatalf("unexpected warnings while Whistle main process is live: %+v", stats.Warnings)
	}
	if len(stats.Data.Observers) != 1 {
		t.Fatalf("observers = %+v", stats.Data.Observers)
	}
	observer := stats.Data.Observers[0]
	if observer.Status != string(observers.StatusAlive) || observer.Observation == nil ||
		observer.Observation.Command != string(observers.CommandTrafficWait) ||
		observer.Observation.Counters.Polls != 5 {
		t.Fatalf("observer = %+v", observer)
	}
	if stats.Data.Totals.AliveObservers != 1 || stats.Data.Totals.Polls != 5 {
		t.Fatalf("totals = %+v", stats.Data.Totals)
	}

	// 把状态文件里的进程身份改成一个已退出的 PID：stats 必须把它标成 gone，而不是继续算作 alive。
	observationFile, err := paths.ObserversFile(sessionID, writer.ObservationID())
	if err != nil {
		t.Fatalf("ObserversFile: %v", err)
	}
	document, err := storage.ReadPrivateFileLimited(observationFile, observers.MaxStateBytes)
	if err != nil {
		t.Fatalf("read observer state: %v", err)
	}
	var observerState observers.State
	if err := json.Unmarshal(document, &observerState); err != nil {
		t.Fatalf("decode observer state: %v", err)
	}
	deadPID := exitedProcessPID(t)
	observerState.Process.PID = deadPID
	document, err = json.Marshal(observerState)
	if err != nil {
		t.Fatalf("encode observer state: %v", err)
	}
	if err := storage.AtomicWritePrivateFile(observationFile, document); err != nil {
		t.Fatalf("rewrite observer state: %v", err)
	}

	code, stdout, stderr = runCLIWith(ctx, deps, "session", "stats", sessionID)
	if code != 0 {
		t.Fatalf("session stats (gone) exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	var goneStats statsEnvelope
	if err := json.Unmarshal([]byte(stdout), &goneStats); err != nil {
		t.Fatalf("decode stats: %v (%s)", err, stdout)
	}
	if len(goneStats.Data.Observers) != 1 {
		t.Fatalf("observers = %+v", goneStats.Data.Observers)
	}
	gone := goneStats.Data.Observers[0]
	if gone.Status != string(observers.StatusGone) || gone.Reason != string(observers.ReasonProcessMissing) {
		t.Fatalf("observer after pid change = %+v", gone)
	}
	if goneStats.Data.Totals.AliveObservers != 0 || goneStats.Data.Totals.GoneObservers != 1 {
		t.Fatalf("totals = %+v", goneStats.Data.Totals)
	}

	// 只向本次测试启动并记录在 durable state 里的 Whistle 主进程发 SIGKILL，验证主进程不在进程表时
	// stats 保持 processCount:0 / null CPU/RSS，同时给出 SESSION_WHISTLE_PID_NOT_FOUND warning。
	if err := syscall.Kill(running.CurrentRun.APIPID, syscall.SIGKILL); err != nil {
		t.Fatalf("kill test whistle pid %d: %v", running.CurrentRun.APIPID, err)
	}
	waitPIDGone(t, running.CurrentRun.APIPID, 10*time.Second)

	code, stdout, stderr = runCLIWith(ctx, deps, "session", "stats", sessionID)
	if code != 0 {
		t.Fatalf("session stats (whistle pid missing) exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	var missingStats statsEnvelope
	if err := json.Unmarshal([]byte(stdout), &missingStats); err != nil {
		t.Fatalf("decode missing-pid stats: %v (%s)", err, stdout)
	}
	if missingStats.Data.Whistle.ProcessCount != 0 || missingStats.Data.Whistle.RSSBytes != nil ||
		missingStats.Data.Whistle.CPU.CumulativeMs != nil || missingStats.Data.Whistle.CPU.Percent != nil {
		t.Fatalf("missing-pid whistle = %+v, want processCount=0 and null CPU/RSS", missingStats.Data.Whistle)
	}
	if len(missingStats.Warnings) != 1 || missingStats.Warnings[0].Code != query.CodeWhistlePIDNotFound {
		t.Fatalf("warnings = %+v, want [%s]", missingStats.Warnings, query.CodeWhistlePIDNotFound)
	}

	// kill 的 runtime 批次一起删除观察者目录。
	code, stdout, stderr = runCLIWith(ctx, deps, "session", "kill", sessionID)
	if code != 0 {
		t.Fatalf("session kill exit=%d stderr=%s stdout=%s", code, stderr, stdout)
	}
	writerClosed = true
	directory, err := paths.ObserversDirectory(sessionID)
	if err != nil {
		t.Fatalf("ObserversDirectory: %v", err)
	}
	if _, statErr := os.Lstat(directory); !os.IsNotExist(statErr) {
		t.Fatalf("observer directory must be deleted by kill: %v", statErr)
	}
}

// exitedProcessPID 返回一个已经退出的进程 PID。
func exitedProcessPID(t *testing.T) int {
	t.Helper()
	command := exec.Command("/usr/bin/true")
	if err := command.Start(); err != nil {
		t.Fatalf("start true: %v", err)
	}
	pid := command.Process.Pid
	if err := command.Wait(); err != nil {
		t.Fatalf("wait true: %v", err)
	}
	return pid
}

// waitPIDGone 等待指定 PID 退出（kill -0 返回 ESRCH）。
func waitPIDGone(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("pid %d did not exit within %v", pid, timeout)
}
