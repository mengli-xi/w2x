//go:build integration

package proc

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"w2x/internal/process"
	"w2x/internal/storage"
	"w2x/internal/testutil/processenv"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/install"
	"w2x/internal/whistle/plan"
)

// requireProcessTable 在真实平台身份数据不可读时跳过；darwin 不再要求能执行 ps。
// 独立预检通过后，生产身份或 topology 的失败仍按缺陷报错，不能据此 skip。
func requireProcessTable(t *testing.T) {
	t.Helper()
	if err := processenv.IdentityError(); err != nil {
		t.Skipf("platform process identity unavailable: %v", err)
	}
}

// integrationInstallation 在临时 HOME/WHISTLE_PATH 下解析真实 Whistle 安装。
//
// PATH 可用 W2X_TEST_WHISTLE_CLI 指向任意 Whistle CLI entry（测试会在临时目录建 w2 symlink），
// 用 W2X_TEST_NODE 指向任意 Node 可执行文件，方便没有全局 w2/node 的宿主机运行；仍要求 Node
// 版本满足安装要求。
func integrationInstallation(t *testing.T, home, whistlePath string) install.Installation {
	t.Helper()
	pathValue := os.Getenv("PATH")
	if node := os.Getenv("W2X_TEST_NODE"); node != "" {
		pathValue = filepath.Dir(node) + string(os.PathListSeparator) + pathValue
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Logf("node not on current PATH, using test PATH %q", pathValue)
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

// integrationPlan 构造临时环境下的真实启动计划。
func integrationPlan(t *testing.T, installation install.Installation, home string, port int) plan.Plan {
	t.Helper()
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	suffixBytes := make([]byte, 16)
	if _, err := rand.Read(suffixBytes); err != nil {
		t.Fatalf("rand suffix: %v", err)
	}
	nonceBytes := make([]byte, 32)
	if _, err := rand.Read(nonceBytes); err != nil {
		t.Fatalf("rand nonce: %v", err)
	}
	candidateBytes := make([]byte, 6)
	if _, err := rand.Read(candidateBytes); err != nil {
		t.Fatalf("rand candidate: %v", err)
	}
	sessionBytes := make([]byte, 16)
	if _, err := rand.Read(sessionBytes); err != nil {
		t.Fatalf("rand session: %v", err)
	}
	// 强制 version 4 / variant 10xx，满足 canonical UUID v4 语法。
	sessionBytes[6] = (sessionBytes[6] & 0x0f) | 0x40
	sessionBytes[8] = (sessionBytes[8] & 0x3f) | 0x80
	sessionID := hex.EncodeToString(sessionBytes[0:4]) + "-" +
		hex.EncodeToString(sessionBytes[4:6]) + "-" +
		hex.EncodeToString(sessionBytes[6:8]) + "-" +
		hex.EncodeToString(sessionBytes[8:10]) + "-" +
		hex.EncodeToString(sessionBytes[10:16])

	result, err := plan.Build(plan.Options{
		Paths:                  paths,
		Installation:           installation,
		SessionID:              sessionID,
		StorageSuffix:          hex.EncodeToString(suffixBytes),
		CandidateID:            "it-" + hex.EncodeToString(candidateBytes),
		Port:                   port,
		RequestCacheSize:       3000,
		IdentityNonce:          base64.RawURLEncoding.EncodeToString(nonceBytes),
		Plugins:                plan.PluginInput{AllowGlobal: false},
		DisabledPluginSentinel: "w2xsentinel-" + hex.EncodeToString(candidateBytes[0:3]),
		SourceEnv:              os.Environ(),
	})
	if err != nil {
		t.Fatalf("plan.Build: %v", err)
	}
	return result
}

// assertInside 断言 target 实际解析后位于 root 目录内。
func assertInside(t *testing.T, root, target string) {
	t.Helper()
	relative, err := filepath.Rel(root, target)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		t.Fatalf("%s is outside %s (relative=%q err=%v)", target, root, relative, err)
	}
}

// integrationEnvironment 建立临时 HOME/WHISTLE_PATH 并解析安装。
func integrationEnvironment(t *testing.T) (string, string, install.Installation) {
	t.Helper()
	home := t.TempDir()
	whistlePath := filepath.Join(t.TempDir(), "whistle-data")
	if err := os.MkdirAll(whistlePath, 0o700); err != nil {
		t.Fatalf("mkdir whistle data: %v", err)
	}
	// pfork worker 用 PATH 上的 `node` 启动；测试显式指定 Node 时也把它放进子进程 PATH，
	// 与生产“node 本来就在 PATH 上”的前提一致。
	if node := os.Getenv("W2X_TEST_NODE"); node != "" {
		t.Setenv("PATH", filepath.Dir(node)+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	t.Setenv("HOME", home)
	t.Setenv("WHISTLE_PATH", whistlePath)
	installation := integrationInstallation(t, home, whistlePath)
	return home, whistlePath, installation
}

// allocateAvailablePort 取一个当前可绑定的候选端口；冲突时最多重试三次。
func allocateAvailablePort(t *testing.T) int {
	t.Helper()
	for attempt := 0; attempt < 3; attempt++ {
		port, err := AllocatePort()
		if err != nil {
			t.Fatalf("AllocatePort: %v", err)
		}
		available, err := IsPortAvailable(port)
		if err != nil {
			t.Fatalf("IsPortAvailable: %v", err)
		}
		if available {
			return port
		}
	}
	t.Fatalf("could not allocate an available port")
	return 0
}

func TestIntegrationManagedWhistleLifecycle(t *testing.T) {
	requireProcessTable(t)
	home, whistlePath, installation := integrationEnvironment(t)
	port := allocateAvailablePort(t)
	p := integrationPlan(t, installation, home, port)

	// spawn 前断言实际解析出的 data/storage/starting/config 路径都在本次临时环境内。
	assertInside(t, home, p.Paths.Root())
	assertInside(t, home, p.StartingDataDir)
	assertInside(t, home, p.ConfigsRoot)
	assertInside(t, home, p.ConfigPath)
	if installation.WhistleDataBase != whistlePath {
		t.Fatalf("resolved WHISTLE_PATH = %q, want %q", installation.WhistleDataBase, whistlePath)
	}
	assertInside(t, whistlePath, installation.WhistleDataBase)
	assertInside(t, whistlePath, p.StorageDir)
	assertInside(t, home, p.MetadataFile)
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
	var mainPID int
	var mainToken string
	var descendantTokens map[int]string
	t.Cleanup(func() {
		if !started {
			return
		}
		if !stopped {
			stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			result, stopErr := adapter.Stop(stopCtx, p, client)
			if stopErr != nil || !result.Complete {
				t.Errorf("cleanup stop incomplete: err=%v result=%+v", stopErr, result)
				return
			}
			t.Logf("cleanup stop removed=%v signaled=%v", result.Removed, result.Signaled)
		}
		// 无论测试正文是否已经 stop，都按 spawn 时记下的 PID/token 复核没有残留。
		if mainToken != "" {
			assertPIDsGone(t, adapter, map[int]string{mainPID: mainToken})
		}
		if len(descendantTokens) != 0 {
			assertPIDsGone(t, adapter, descendantTokens)
		}
	})

	spawnCtx, cancelSpawn := context.WithTimeout(context.Background(), 30*time.Second)
	spawnResult, err := adapter.Start(spawnCtx, p)
	cancelSpawn()
	started = true
	if err != nil {
		t.Fatalf("Start: %v (stderr=%s)", err, spawnResult.Stderr)
	}
	if spawnResult.TimedOut {
		t.Fatalf("w2 start timed out; stderr=%s", spawnResult.Stderr)
	}
	if spawnResult.ExitCode != 0 {
		t.Fatalf("w2 start exit=%d stderr=%s", spawnResult.ExitCode, spawnResult.Stderr)
	}

	handshakeCtx, cancelHandshake := context.WithTimeout(context.Background(), 30*time.Second)
	handshake := adapter.Handshake(handshakeCtx, p, client)
	cancelHandshake()
	if !handshake.Ready {
		t.Fatalf("handshake failed: %+v", handshake.Failure)
	}
	if !handshake.PortOwned || handshake.Observation == nil {
		t.Fatalf("handshake = %+v", handshake)
	}
	observation := handshake.Observation
	mainPID = observation.Server.PID
	if observation.Server.Version != installation.Version || observation.Server.Version != "2.10.9" {
		t.Fatalf("server version = %q", observation.Server.Version)
	}
	if observation.Server.Port != p.Port || observation.Server.BindHost != "0.0.0.0" {
		t.Fatalf("server = %+v", observation.Server)
	}
	if observation.Status.Storage != p.EncodedStorage {
		t.Fatalf("status storage = %q, want %q", observation.Status.Storage, p.EncodedStorage)
	}

	nonce, present, failure := client.IdentityValue(context.Background(), p.IdentityKey)
	if failure != nil || !present || nonce != p.IdentityNonce {
		t.Fatalf("identity readback: value=%q present=%t failure=%v", nonce, present, failure)
	}

	capabilities := observation.Capabilities
	if !capabilities.InterceptHttpsConnects || !capabilities.AllowMultipleChoice ||
		capabilities.DisabledAllRules || capabilities.DisabledAllPlugins {
		t.Fatalf("capabilities = %+v", capabilities)
	}
	if capabilities.MultiEnv != nil && *capabilities.MultiEnv {
		t.Fatalf("multiEnv must not be enabled")
	}
	if capabilities.DisabledPlugins == nil {
		t.Fatalf("disabledPlugins must be a readable map")
	}

	// 握手只做 capability 检查，不再写 managed list：HTTPS 基线与 Session Rules 的物化属于
	// internal/config/materialize（`session new` bootstrap / `session start` 收敛）。这条用例验证的是
	// “托管实例可以写入并读回基线”，因此在这里显式写入一次，而不是让握手承担物化职责。
	writeCtx, cancelWrite := context.WithTimeout(context.Background(), 30*time.Second)
	if _, failure := client.WriteManagedList(writeCtx, control.ManagedSessionListName,
		control.HTTPSInterceptBaseline, true); failure != nil {
		cancelWrite()
		t.Fatalf("write baseline: %v", failure)
	}
	cancelWrite()
	baseline, failure := client.ReadManagedList(context.Background(), control.ManagedSessionListName)
	if failure != nil || !baseline.Present || baseline.Value != control.HTTPSInterceptBaseline || !baseline.Selected {
		t.Fatalf("baseline readback = %+v failure=%v", baseline, failure)
	}

	metadata, metadataPresent, err := ReadStartingMetadata(p)
	if err != nil || !metadataPresent {
		t.Fatalf("metadata present=%t err=%v", metadataPresent, err)
	}
	if metadata.Main != p.ExpectedMain || metadata.Storage != p.Storage {
		t.Fatalf("metadata = %+v", metadata)
	}
	if !metadata.HasPID && !metadata.HasBootstrapPID {
		t.Fatalf("metadata has no pid: %+v", metadata)
	}
	if metadata.HasPID && metadata.PID != mainPID {
		t.Fatalf("metadata pid = %d, API pid = %d", metadata.PID, mainPID)
	}
	legacyPresent, err := LegacyMetadataPresent(p)
	if err != nil || legacyPresent {
		t.Fatalf("legacy metadata present=%t err=%v", legacyPresent, err)
	}
	storageInfo, err := os.Lstat(p.StorageDir)
	if err != nil || !storageInfo.IsDir() {
		t.Fatalf("storage dir %s: info=%v err=%v", p.StorageDir, storageInfo, err)
	}

	// pfork service 在主进程启动后 detached fork；等待它出现，证明 stop 覆盖了子孙进程。
	var descendants []int
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		rows, snapshotErr := adapter.topology.Snapshot(context.Background())
		if snapshotErr != nil {
			t.Fatalf("topology snapshot: %v", snapshotErr)
		}
		descendants = CollectDescendants(rows, mainPID)
		if len(descendants) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(descendants) == 0 {
		t.Fatalf("expected at least one pfork descendant of pid %d", mainPID)
	}
	mainObservation := adapter.identity.Observe(mainPID)
	if mainObservation.Status != process.StatusLive {
		t.Fatalf("main pid observation = %+v", mainObservation)
	}
	mainToken = mainObservation.ProcessStartID
	descendantTokens = make(map[int]string, len(descendants))
	for _, pid := range descendants {
		observation := adapter.identity.Observe(pid)
		if observation.Status != process.StatusLive {
			t.Fatalf("descendant %d observation = %+v", pid, observation)
		}
		descendantTokens[pid] = observation.ProcessStartID
	}

	stopCtx, cancelStop := context.WithTimeout(context.Background(), 20*time.Second)
	stopResult, stopErr := adapter.Stop(stopCtx, p, client)
	cancelStop()
	if stopErr != nil {
		t.Fatalf("Stop: %v", stopErr)
	}
	if !stopResult.Complete || !stopResult.Proven {
		t.Fatalf("stop result = %+v", stopResult)
	}
	stopped = true
	if len(stopResult.Residuals) != 0 {
		t.Fatalf("stop residuals = %+v", stopResult.Residuals)
	}

	comparison := adapter.identity.Compare(mainToken, adapter.identity.Observe(mainPID))
	if comparison.Status != process.ComparisonMissing && comparison.Status != process.ComparisonReused {
		t.Fatalf("main pid %d still present: %+v", mainPID, comparison)
	}
	assertPIDsGone(t, adapter, descendantTokens)
	for _, path := range []string{p.ConfigPath, p.MetadataFile, p.ErrorFile} {
		if info, err := os.Lstat(path); err == nil {
			t.Fatalf("artifact must be removed: %s (%v)", path, info)
		}
	}
	identityAfter, present, failure := client.IdentityValue(context.Background(), p.IdentityKey)
	if failure == nil && present && identityAfter == p.IdentityNonce {
		t.Fatalf("identity nonce is still served after stop")
	}
}

// assertPIDsGone 用 spawn/handshake 时记下的 birth token 复核 PID 已退出或复用。
func assertPIDsGone(t *testing.T, adapter *Adapter, tokens map[int]string) {
	t.Helper()
	for pid, token := range tokens {
		comparison := adapter.identity.Compare(token, adapter.identity.Observe(pid))
		if comparison.Status != process.ComparisonMissing && comparison.Status != process.ComparisonReused {
			t.Errorf("pid %d is still present after stop: %+v", pid, comparison)
		}
	}
}

func TestIntegrationHandshakeReportsPortOccupiedWithoutWriting(t *testing.T) {
	home, whistlePath, installation := integrationEnvironment(t)
	listener, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	var methods []string
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		methods = append(methods, request.Method+" "+request.URL.Path)
		response.Header().Set("Content-Type", "application/json")
		_, _ = response.Write([]byte(`{"ec":0,"not":"whistle"}`))
	}))
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)

	p := integrationPlan(t, installation, home, port)
	assertInside(t, home, p.StartingDataDir)
	assertInside(t, whistlePath, p.StorageDir)
	client, err := control.New(p.Port)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result := New(Options{}).Handshake(ctx, p, client)
	if result.PortOwned || result.Failure == nil || result.Failure.Kind != HandshakePortOccupied {
		t.Fatalf("result = %+v", result)
	}
	for _, method := range methods {
		if !strings.HasPrefix(method, "GET ") {
			t.Fatalf("handshake wrote to occupied port: %v", methods)
		}
	}
}

func TestIntegrationStopRejectsForgedMetadata(t *testing.T) {
	requireProcessTable(t)
	home, whistlePath, installation := integrationEnvironment(t)
	port := allocateAvailablePort(t)
	p := integrationPlan(t, installation, home, port)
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
	var mainPID int
	var mainToken string
	t.Cleanup(func() {
		if !started {
			return
		}
		if !stopped {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			result, stopErr := adapter.Stop(ctx, p, client)
			if stopErr != nil || !result.Complete {
				t.Errorf("cleanup stop incomplete: err=%v result=%+v", stopErr, result)
				return
			}
		}
		if mainToken != "" {
			assertPIDsGone(t, adapter, map[int]string{mainPID: mainToken})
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
	mainPID = handshake.Observation.Server.PID
	mainObservation := adapter.identity.Observe(mainPID)
	if mainObservation.Status != process.StatusLive {
		t.Fatalf("main pid observation = %+v", mainObservation)
	}
	mainToken = mainObservation.ProcessStartID

	// 另一份临时 HOME 下的伪造 metadata：main 不符，但 storage/pid/API 都指向真实实例。
	altHome := t.TempDir()
	altPaths, err := storage.NewPaths(altHome)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	altPlan, err := plan.Build(plan.Options{
		Paths:                  altPaths,
		Installation:           installation,
		SessionID:              p.SessionID,
		StorageSuffix:          p.StorageSuffix,
		CandidateID:            p.CandidateID,
		Port:                   p.Port,
		RequestCacheSize:       p.RequestCache,
		IdentityNonce:          p.IdentityNonce,
		Plugins:                plan.PluginInput{AllowGlobal: false},
		DisabledPluginSentinel: p.DisabledPluginSentinel,
		SourceEnv:              os.Environ(),
	})
	if err != nil {
		t.Fatalf("alt plan: %v", err)
	}
	if err := EnsureRuntimeDirs(altPlan); err != nil {
		t.Fatalf("alt EnsureRuntimeDirs: %v", err)
	}
	writeMetadata(t, altPlan, p.ExpectedMain+"-forged", p.Storage, handshake.Observation.Server.PID, 0)

	var signaled []int
	forgedAdapter := New(Options{
		Signals: func(pid int, signal syscall.Signal) error {
			signaled = append(signaled, pid)
			return nil
		},
	})
	stopCtx, cancelStop := context.WithTimeout(context.Background(), 10*time.Second)
	result, stopErr := forgedAdapter.Stop(stopCtx, altPlan, client)
	cancelStop()
	if stopErr != nil {
		t.Fatalf("forged stop: %v", stopErr)
	}
	if result.Proven || result.Complete || result.Reason != "METADATA_MAIN_MISMATCH" {
		t.Fatalf("forged stop result = %+v", result)
	}
	if len(signaled) != 0 {
		t.Fatalf("forged metadata must not signal any pid: %v", signaled)
	}

	realCtx, cancelReal := context.WithTimeout(context.Background(), 20*time.Second)
	realResult, realErr := adapter.Stop(realCtx, p, client)
	cancelReal()
	if realErr != nil || !realResult.Complete {
		t.Fatalf("real stop failed: err=%v result=%+v", realErr, realResult)
	}
	stopped = true
	assertPIDsGone(t, adapter, map[int]string{mainPID: mainToken})
	assertInside(t, whistlePath, p.StorageDir)
}

// TestIntegrationStopRefusesSignalWhenIdentityUnknown 覆盖身份不可得时的 fail-closed 路径。
//
// 它不启动 Whistle：用本测试进程 PID、真实 metadata 文件和最小 control API 构造“看起来归属
// 正确”的目标；只有 internal/process 明确返回 unknown 时才继续，避免在有 ps 权限的宿主机上
// 误 signal 测试进程。沙箱恰好会走进这条路径。
func TestIntegrationStopRefusesSignalWhenIdentityUnknown(t *testing.T) {
	identity := process.New(process.Options{})
	if identity.Observe(os.Getpid()).Status != process.StatusUnknown {
		t.Skip("real process identity is available; fail-closed path requires unknown identity")
	}
	p := newUnitPlan(t, 18899, nil)
	active := true
	port, client := testServer(t, func(response http.ResponseWriter, request *http.Request) {
		identityHandler(p, os.Getpid(), &active)(response, request)
	})
	p = newUnitPlan(t, port, nil)
	if err := EnsureRuntimeDirs(p); err != nil {
		t.Fatalf("EnsureRuntimeDirs: %v", err)
	}
	writeMetadata(t, p, p.ExpectedMain, p.Storage, os.Getpid(), 0)
	content, err := p.ConfigJSON()
	if err != nil {
		t.Fatalf("ConfigJSON: %v", err)
	}
	if err := os.WriteFile(p.ConfigPath, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	var signaled []int
	adapter := New(Options{
		Signals: func(pid int, signal syscall.Signal) error {
			signaled = append(signaled, pid)
			return nil
		},
	})
	result, stopErr := adapter.Stop(context.Background(), p, client)
	if stopErr != nil {
		t.Fatalf("Stop: %v", stopErr)
	}
	if result.Proven || result.Complete {
		t.Fatalf("result = %+v", result)
	}
	if result.Reason != "METADATA_PID_IDENTITY_UNKNOWN" {
		t.Fatalf("reason = %q", result.Reason)
	}
	if len(signaled) != 0 {
		t.Fatalf("identity unknown must not signal: %v", signaled)
	}
	if info, err := os.Lstat(p.ConfigPath); err != nil || info == nil {
		t.Fatalf("config must remain on refused stop: %v", err)
	}
}
