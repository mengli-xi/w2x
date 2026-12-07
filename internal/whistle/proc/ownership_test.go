package proc

import (
	"context"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"syscall"
	"testing"
	"time"

	"w2x/internal/process"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/plan"
)

// newOwnershipFixture 构造匹配的 metadata、control API 与 fake identity。
func newOwnershipFixture(t *testing.T) (plan.Plan, *fakeIdentity, *bool, *control.Client) {
	t.Helper()
	active := true
	mainPID := 4242
	var p plan.Plan
	port, client := testServer(t, func(response http.ResponseWriter, request *http.Request) {
		identityHandler(p, mainPID, &active)(response, request)
	})
	p = newUnitPlan(t, port, nil)
	identity := newFakeIdentity()
	identity.setLive(mainPID, identityToken(100))
	writeMetadata(t, p, p.ExpectedMain, p.Storage, mainPID, 0)
	return p, identity, &active, client
}

// newProveAdapter 构造只注入 identity 的适配器。
func newProveAdapter(identity *fakeIdentity) *Adapter {
	return New(Options{
		Identity: identity,
		Topology: fakeTopology{},
		Runner:   &fakeRunner{},
		Sleep:    func(context.Context, time.Duration) bool { return true },
	})
}

func TestProveOwnershipSuccess(t *testing.T) {
	p, identity, _, client := newOwnershipFixture(t)
	adapter := newProveAdapter(identity)
	ownership, failure := adapter.ProveOwnership(context.Background(), p, client)
	if failure != nil {
		t.Fatalf("ProveOwnership: %+v", failure)
	}
	if ownership.MainPID != 4242 || ownership.MainStartID != identityToken(100) {
		t.Fatalf("ownership = %+v", ownership)
	}
	if ownership.Metadata.Main != p.ExpectedMain || ownership.Metadata.Storage != p.Storage {
		t.Fatalf("metadata = %+v", ownership.Metadata)
	}
	if ownership.Server.Version != p.Installation.Version || ownership.Status.Storage != p.EncodedStorage {
		t.Fatalf("server=%+v status=%+v", ownership.Server, ownership.Status)
	}
}

func TestProveOwnershipBootstrapPIDOnly(t *testing.T) {
	p, identity, _, client := newOwnershipFixture(t)
	writeMetadata(t, p, p.ExpectedMain, p.Storage, 0, 4242)
	ownership, failure := newProveAdapter(identity).ProveOwnership(context.Background(), p, client)
	if failure != nil {
		t.Fatalf("ProveOwnership: %+v", failure)
	}
	if ownership.MainPID != 4242 || !ownership.Metadata.HasBootstrapPID {
		t.Fatalf("ownership = %+v", ownership)
	}
}

func TestProveOwnershipFailureBranches(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, p *plan.Plan, identity *fakeIdentity, active *bool)
		reason string
	}{
		{
			name: "metadata missing",
			mutate: func(t *testing.T, p *plan.Plan, _ *fakeIdentity, _ *bool) {
				_ = os.Remove(p.MetadataFile)
			},
			reason: "METADATA_MISSING",
		},
		{
			name: "metadata main mismatch",
			mutate: func(t *testing.T, p *plan.Plan, _ *fakeIdentity, _ *bool) {
				writeMetadata(t, *p, p.ExpectedMain+"-other", p.Storage, 4242, 0)
			},
			reason: "METADATA_MAIN_MISMATCH",
		},
		{
			name: "metadata storage mismatch",
			mutate: func(t *testing.T, p *plan.Plan, _ *fakeIdentity, _ *bool) {
				writeMetadata(t, *p, p.ExpectedMain, "other-storage", 4242, 0)
			},
			reason: "METADATA_STORAGE_MISMATCH",
		},
		{
			name: "legacy metadata present",
			mutate: func(t *testing.T, p *plan.Plan, _ *fakeIdentity, _ *bool) {
				if err := os.WriteFile(p.LegacyMetadataFallbackFile, []byte(`{}`), 0o644); err != nil {
					t.Fatalf("write legacy: %v", err)
				}
			},
			reason: "LEGACY_METADATA_PRESENT",
		},
		{
			name: "metadata unsafe directory",
			mutate: func(t *testing.T, p *plan.Plan, _ *fakeIdentity, _ *bool) {
				_ = os.Remove(p.MetadataFile)
				if err := os.Mkdir(p.MetadataFile, 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
			},
			reason: "METADATA_UNSAFE",
		},
		{
			name: "metadata malformed",
			mutate: func(t *testing.T, p *plan.Plan, _ *fakeIdentity, _ *bool) {
				if err := os.WriteFile(p.MetadataFile, []byte("{"), 0o644); err != nil {
					t.Fatalf("write metadata: %v", err)
				}
			},
			reason: "METADATA_UNSAFE",
		},
		{
			name: "api identity mismatch",
			mutate: func(_ *testing.T, p *plan.Plan, _ *fakeIdentity, _ *bool) {
				p.IdentityNonce = "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
			},
			reason: "API_IDENTITY_MISMATCH",
		},
		{
			name: "api pid unknown",
			mutate: func(_ *testing.T, _ *plan.Plan, identity *fakeIdentity, _ *bool) {
				identity.setUnknown(4242, process.ReasonPermissionDenied)
			},
			reason: "METADATA_PID_IDENTITY_UNKNOWN",
		},
		{
			name: "metadata pid not api pid",
			mutate: func(t *testing.T, p *plan.Plan, identity *fakeIdentity, _ *bool) {
				identity.setLive(500, identityToken(200))
				writeMetadata(t, *p, p.ExpectedMain, p.Storage, 4242, 500)
			},
			reason: "METADATA_PID_NOT_API_PID",
		},
		{
			name: "metadata pid not live",
			mutate: func(t *testing.T, p *plan.Plan, identity *fakeIdentity, _ *bool) {
				identity.remove(4242)
			},
			reason: "METADATA_PID_NOT_LIVE",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			p, identity, active, client := newOwnershipFixture(t)
			testCase.mutate(t, &p, identity, active)
			_, failure := newProveAdapter(identity).ProveOwnership(context.Background(), p, client)
			if failure == nil || failure.Reason != testCase.reason {
				t.Fatalf("failure = %+v, want %s", failure, testCase.reason)
			}
		})
	}
}

func TestProveOwnershipAPIFailures(t *testing.T) {
	cases := []struct {
		name   string
		handle func(p plan.Plan, mainPID int, active *bool) http.HandlerFunc
		reason string
	}{
		{
			name: "server info unavailable",
			handle: func(plan.Plan, int, *bool) http.HandlerFunc {
				return func(response http.ResponseWriter, _ *http.Request) {
					response.WriteHeader(http.StatusInternalServerError)
				}
			},
			reason: "API_SERVER_INFO_UNAVAILABLE",
		},
		{
			name: "status unavailable",
			handle: func(p plan.Plan, mainPID int, active *bool) http.HandlerFunc {
				return func(response http.ResponseWriter, request *http.Request) {
					if request.URL.Path == "/cgi-bin/server-info" {
						identityHandler(p, mainPID, active)(response, request)
						return
					}
					response.WriteHeader(http.StatusNotFound)
				}
			},
			reason: "API_STATUS_UNAVAILABLE",
		},
		{
			name: "identity unavailable",
			handle: func(p plan.Plan, mainPID int, active *bool) http.HandlerFunc {
				return func(response http.ResponseWriter, request *http.Request) {
					if request.URL.Path == "/cgi-bin/values/value" {
						response.WriteHeader(http.StatusNotFound)
						return
					}
					identityHandler(p, mainPID, active)(response, request)
				}
			},
			reason: "API_IDENTITY_UNAVAILABLE",
		},
		{
			name: "port mismatch",
			handle: func(p plan.Plan, mainPID int, active *bool) http.HandlerFunc {
				return func(response http.ResponseWriter, request *http.Request) {
					if request.URL.Path == "/cgi-bin/server-info" {
						response.Header().Set("Content-Type", "application/json")
						_, _ = response.Write([]byte(`{"ec":0,"server":{"pid":` + strconv.Itoa(mainPID) + `,"port":` + strconv.Itoa(p.Port+1) + `,"version":"` + p.Installation.Version + `","bip":"0.0.0.0"}}`))
						return
					}
					identityHandler(p, mainPID, active)(response, request)
				}
			},
			reason: "API_PORT_MISMATCH",
		},
		{
			name: "status storage mismatch",
			handle: func(p plan.Plan, mainPID int, active *bool) http.HandlerFunc {
				base := identityHandler(p, mainPID, active)
				return func(response http.ResponseWriter, request *http.Request) {
					if request.URL.Path == "/cgi-bin/status" {
						_, _ = response.Write([]byte(`{"storage":"other","version":"2.10.9","name":"whistle"}`))
						return
					}
					base(response, request)
				}
			},
			reason: "API_STORAGE_MISMATCH",
		},
		{
			name: "version mismatch",
			handle: func(p plan.Plan, _ int, _ *bool) http.HandlerFunc {
				return func(response http.ResponseWriter, request *http.Request) {
					response.Header().Set("Content-Type", "application/json")
					switch request.URL.Path {
					case "/cgi-bin/server-info":
						_, _ = response.Write([]byte(`{"ec":0,"server":{"pid":4242,"port":` + strconv.Itoa(p.Port) + `,"version":"2.10.5","bip":"0.0.0.0"}}`))
					case "/cgi-bin/status":
						_, _ = response.Write([]byte(`{"storage":"` + p.EncodedStorage + `","version":"2.10.5","name":"whistle"}`))
					case "/cgi-bin/values/value":
						_, _ = response.Write([]byte(`{"value":"` + p.IdentityNonce + `"}`))
					}
				}
			},
			reason: "API_VERSION_MISMATCH",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			active := true
			mainPID := 4242
			var p plan.Plan
			port, client := testServer(t, func(response http.ResponseWriter, request *http.Request) {
				testCase.handle(p, mainPID, &active)(response, request)
			})
			p = newUnitPlan(t, port, nil)
			identity := newFakeIdentity()
			identity.setLive(mainPID, identityToken(100))
			writeMetadata(t, p, p.ExpectedMain, p.Storage, mainPID, 0)
			_, failure := newProveAdapter(identity).ProveOwnership(context.Background(), p, client)
			if failure == nil || failure.Reason != testCase.reason {
				t.Fatalf("failure = %+v, want %s", failure, testCase.reason)
			}
		})
	}
}

// TestProveOwnershipClassifiesTransientFailures 覆盖证明失败的传输/确定性分类。
//
// 分类决定上层能否重试一次：宿主机高负载下 Whistle 的 control 端点会偶发单次超过 per-request
// 超时（CP5 实测：load average 10–15 时 `traffic detail` 偶发 SESSION_RUNNING_UNHEALTHY），
// 进程与身份仍然正确。超时与连接失败是 transient；HTTP 错误、身份不符、metadata 漂移不是。
func TestProveOwnershipClassifiesTransientFailures(t *testing.T) {
	mainPID := 4242
	cases := []struct {
		name          string
		handler       func(p plan.Plan, active *bool) http.HandlerFunc
		timeout       time.Duration
		wantReason    string
		wantTransient bool
	}{
		{
			name: "slow server-info times out",
			handler: func(p plan.Plan, active *bool) http.HandlerFunc {
				return func(response http.ResponseWriter, request *http.Request) {
					// 慢过 per-request 超时：模拟负载下 control 端点排队。
					time.Sleep(300 * time.Millisecond)
					identityHandler(p, mainPID, active)(response, request)
				}
			},
			timeout:       50 * time.Millisecond,
			wantReason:    "API_SERVER_INFO_UNAVAILABLE",
			wantTransient: true,
		},
		{
			name: "http error is not transient",
			handler: func(plan.Plan, *bool) http.HandlerFunc {
				return func(response http.ResponseWriter, _ *http.Request) {
					response.WriteHeader(http.StatusInternalServerError)
				}
			},
			wantReason: "API_SERVER_INFO_UNAVAILABLE",
		},
		{
			name: "identity mismatch is not transient",
			handler: func(p plan.Plan, active *bool) http.HandlerFunc {
				base := identityHandler(p, mainPID, active)
				return func(response http.ResponseWriter, request *http.Request) {
					if request.URL.Path == "/cgi-bin/values/value" {
						response.Header().Set("Content-Type", "application/json")
						_, _ = response.Write([]byte(`{"value":"other-nonce"}`))
						return
					}
					base(response, request)
				}
			},
			wantReason: "API_IDENTITY_MISMATCH",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			active := true
			var p plan.Plan
			port, client := testServer(t, func(response http.ResponseWriter, request *http.Request) {
				testCase.handler(p, &active)(response, request)
			})
			p = newUnitPlan(t, port, nil)
			if testCase.timeout > 0 {
				client = client.WithRequestTimeout(testCase.timeout)
			}
			identity := newFakeIdentity()
			identity.setLive(mainPID, identityToken(100))
			writeMetadata(t, p, p.ExpectedMain, p.Storage, mainPID, 0)
			_, failure := newProveAdapter(identity).ProveOwnership(context.Background(), p, client)
			if failure == nil || failure.Reason != testCase.wantReason {
				t.Fatalf("failure = %+v, want %s", failure, testCase.wantReason)
			}
			if failure.Transient != testCase.wantTransient {
				t.Fatalf("Transient = %v, want %v", failure.Transient, testCase.wantTransient)
			}
		})
	}
}

func TestProveOwnershipRejectsInvalidPlan(t *testing.T) {
	p := newUnitPlan(t, 18899, nil)
	p.Argv = nil
	_, failure := newProveAdapter(newFakeIdentity()).ProveOwnership(context.Background(), p, nil)
	if failure == nil || failure.Reason != "PLAN_INVALID" {
		t.Fatalf("failure = %+v", failure)
	}
}

func TestStopRejectsEmptyStorage(t *testing.T) {
	p := newUnitPlan(t, 18899, nil)
	p.Storage = ""
	adapter := New(Options{Identity: newFakeIdentity(), Topology: fakeTopology{}, Runner: &fakeRunner{}})
	if _, err := adapter.Stop(context.Background(), p, nil); err == nil {
		t.Fatal("stop with empty storage must be rejected")
	}
}

func TestStopWithoutProofSendsNoSignalAndKeepsArtifacts(t *testing.T) {
	p := newUnitPlan(t, 18899, nil)
	if err := EnsureRuntimeDirs(p); err != nil {
		t.Fatalf("EnsureRuntimeDirs: %v", err)
	}
	content, err := p.ConfigJSON()
	if err != nil {
		t.Fatalf("ConfigJSON: %v", err)
	}
	if err := os.WriteFile(p.ConfigPath, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	runner := &fakeRunner{}
	var signaled []int
	adapter := New(Options{
		Identity: newFakeIdentity(),
		Topology: fakeTopology{},
		Runner:   runner,
		Signals:  recordSignals(&signaled),
	})
	result, err := adapter.Stop(context.Background(), p, nil)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if result.Proven || result.Complete {
		t.Fatalf("result = %+v", result)
	}
	if len(signaled) != 0 || len(runner.callsSnapshot()) != 0 {
		t.Fatalf("unproven stop must not signal or run w2 stop: signals=%v commands=%d", signaled, len(runner.callsSnapshot()))
	}
	if len(result.Residuals) == 0 || result.Reason != "METADATA_MISSING" {
		t.Fatalf("result = %+v", result)
	}
	if info, err := os.Lstat(p.ConfigPath); err != nil || info == nil {
		t.Fatalf("config must remain on unproven stop: %v", err)
	}
}

// stopFixture 是 stop 成功/失败测试的可控进程环境。
type stopFixture struct {
	plan     plan.Plan
	identity *fakeIdentity
	active   *bool
	runner   *fakeRunner
	client   *control.Client
	// signaled 只记录实际发送过 SIGTERM 的 PID。
	signaled []int
	// events 记录全部注入 signal，用于断言不存在冻结信号。
	events   []signalEvent
	childPID int
}

// newStopFixture 构造 main+child 的进程树、control API 与 metadata。
func newStopFixture(t *testing.T) *stopFixture {
	t.Helper()
	active := true
	mainPID := 4242
	childPID := 4242 + 1
	var p plan.Plan
	port, client := testServer(t, func(response http.ResponseWriter, request *http.Request) {
		identityHandler(p, mainPID, &active)(response, request)
	})
	p = newUnitPlan(t, port, nil)
	if err := EnsureRuntimeDirs(p); err != nil {
		t.Fatalf("EnsureRuntimeDirs: %v", err)
	}
	writeMetadata(t, p, p.ExpectedMain, p.Storage, mainPID, 0)
	content, err := p.ConfigJSON()
	if err != nil {
		t.Fatalf("ConfigJSON: %v", err)
	}
	if err := os.WriteFile(p.ConfigPath, content, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	if err := os.WriteFile(p.ErrorFile, nil, 0o644); err != nil {
		t.Fatalf("write error file: %v", err)
	}
	identity := newFakeIdentity()
	identity.setLive(mainPID, identityToken(100))
	identity.setLive(childPID, identityToken(200))
	fixture := &stopFixture{
		plan:     p,
		identity: identity,
		active:   &active,
		client:   client,
		childPID: childPID,
	}
	fixture.runner = &fakeRunner{onRun: func(command Command) {
		if len(command.Args) > 0 && command.Args[1] == "stop" {
			active = false
			identity.remove(mainPID)
			_ = os.Remove(p.MetadataFile)
		}
	}}
	return fixture
}

// newStopAdapter 构造带可控 topology 与 signal 记录的适配器。
//
// 只有 SIGTERM 会标记子孙退出并记入 signaled；其它信号仍记录在 events 中。
func (f *stopFixture) adapter(rows []ProcessRow, markChildDead bool, exitTime time.Duration) *Adapter {
	return f.adapterWithTopology(fakeTopology{rows: rows}, func(pid int, signal syscall.Signal) error {
		f.events = append(f.events, signalEvent{pid: pid, signal: signal})
		if signal != syscall.SIGTERM {
			return nil
		}
		f.signaled = append(f.signaled, pid)
		if markChildDead {
			f.identity.remove(pid)
		}
		return nil
	}, exitTime)
}

// adapterWithTopology 用调用方给出的 topology 与 signal 注入构造适配器。
//
// fail-closed residual 用例需要控制“证明用”和“signal 前复核用”的两份 snapshot，以及 signal 的
// 失败/副作用，因此把这两项从固定实现里拆出来。
func (f *stopFixture) adapterWithTopology(
	topology Topology,
	signals func(int, syscall.Signal) error,
	exitTime time.Duration,
) *Adapter {
	now := time.Now()
	return New(Options{
		Identity:           f.identity,
		Topology:           topology,
		Runner:             f.runner,
		Signals:            signals,
		ExitTimeout:        exitTime,
		PollInterval:       time.Millisecond,
		StopCommandTimeout: 200 * time.Millisecond,
		// 退出轮询与身份退避都由虚拟单调时钟推进，不依赖调度负载或真实 sleep。
		Now:   func() time.Time { return now },
		Sleep: func(_ context.Context, d time.Duration) bool { now = now.Add(d); return true },
	})
}

func TestStopSuccess(t *testing.T) {
	fixture := newStopFixture(t)
	rows := []ProcessRow{
		{PID: 4242, PPID: 1},
		{PID: fixture.childPID, PPID: 4242},
	}
	result, err := fixture.adapter(rows, true, time.Second).Stop(context.Background(), fixture.plan, fixture.client)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !result.Complete || !result.Proven {
		t.Fatalf("result = %+v", result)
	}
	if !reflect.DeepEqual(result.Signaled, []int{fixture.childPID}) {
		t.Fatalf("signaled = %v", result.Signaled)
	}
	if result.MainPID != 4242 {
		t.Fatalf("main pid = %d", result.MainPID)
	}
	calls := fixture.runner.callsSnapshot()
	if len(calls) != 1 {
		t.Fatalf("commands = %d", len(calls))
	}
	command := calls[0]
	if command.Path != fixture.plan.Installation.NodeExecutable || command.Dir != fixture.plan.Installation.PackageRoot {
		t.Fatalf("command = %+v", command)
	}
	wantArgs := []string{fixture.plan.Installation.CliEntry, "stop", "-S", fixture.plan.Storage}
	if !reflect.DeepEqual(command.Args, wantArgs) {
		t.Fatalf("args = %#v", command.Args)
	}
	if !reflect.DeepEqual(command.Env, fixture.plan.Env) {
		t.Fatalf("env mismatch")
	}
	for _, path := range []string{fixture.plan.ConfigPath, fixture.plan.MetadataFile, fixture.plan.ErrorFile} {
		if _, err := os.Lstat(path); err == nil {
			t.Fatalf("artifact must be removed: %s", path)
		}
	}
}

func TestStopAbortsWhenDescendantIdentityUnknown(t *testing.T) {
	fixture := newStopFixture(t)
	fixture.identity.setUnknown(fixture.childPID, process.ReasonPermissionDenied)
	rows := []ProcessRow{
		{PID: 4242, PPID: 1},
		{PID: fixture.childPID, PPID: 4242},
	}
	result, err := fixture.adapter(rows, true, time.Second).Stop(context.Background(), fixture.plan, fixture.client)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if result.Complete || len(result.Residuals) != 1 || result.Residuals[0].Reason != "target-identity-unknown" {
		t.Fatalf("result = %+v", result)
	}
	if len(fixture.signaled) != 0 || len(fixture.runner.callsSnapshot()) != 0 {
		t.Fatalf("must not signal or run w2 stop: signals=%v commands=%d", fixture.signaled, len(fixture.runner.callsSnapshot()))
	}
	if _, err := os.Lstat(fixture.plan.MetadataFile); err != nil {
		t.Fatalf("metadata must be retained on incomplete stop: %v", err)
	}
}

func TestStopKeepsArtifactsWhenMainStillAlive(t *testing.T) {
	fixture := newStopFixture(t)
	// stop command 不标记 main 退出，模拟进程顽固存活。
	fixture.runner.onRun = func(Command) {}
	rows := []ProcessRow{{PID: 4242, PPID: 1}}
	result, err := fixture.adapter(rows, true, 20*time.Millisecond).Stop(context.Background(), fixture.plan, fixture.client)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if result.Complete || result.Reason != "main-still-alive" {
		t.Fatalf("result = %+v", result)
	}
	for _, path := range []string{fixture.plan.ConfigPath, fixture.plan.MetadataFile, fixture.plan.ErrorFile} {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("artifact must be retained when main is alive: %s", path)
		}
	}
}

func TestStopReportsDescendantStillAlive(t *testing.T) {
	fixture := newStopFixture(t)
	rows := []ProcessRow{
		{PID: 4242, PPID: 1},
		{PID: fixture.childPID, PPID: 4242},
	}
	result, err := fixture.adapter(rows, false, time.Second).Stop(context.Background(), fixture.plan, fixture.client)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if result.Complete {
		t.Fatalf("result = %+v", result)
	}
	found := false
	for _, residual := range result.Residuals {
		if residual.Reason == "descendant-still-alive" {
			found = true
		}
	}
	if !found {
		t.Fatalf("residuals = %+v", result.Residuals)
	}
}

func TestStopTreatsMissingDescendantAsSkipped(t *testing.T) {
	fixture := newStopFixture(t)
	fixture.identity.remove(fixture.childPID)
	rows := []ProcessRow{
		{PID: 4242, PPID: 1},
		{PID: fixture.childPID, PPID: 4242},
	}
	result, err := fixture.adapter(rows, true, time.Second).Stop(context.Background(), fixture.plan, fixture.client)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !result.Complete || !reflect.DeepEqual(result.Skipped, []int{fixture.childPID}) {
		t.Fatalf("result = %+v", result)
	}
}

func TestStopReportsUnsafeConfigArtifact(t *testing.T) {
	fixture := newStopFixture(t)
	if err := os.Remove(fixture.plan.ConfigPath); err != nil {
		t.Fatalf("remove config: %v", err)
	}
	if err := os.Mkdir(fixture.plan.ConfigPath, 0o700); err != nil {
		t.Fatalf("mkdir config: %v", err)
	}
	rows := []ProcessRow{{PID: 4242, PPID: 1}}
	result, err := fixture.adapter(rows, true, time.Second).Stop(context.Background(), fixture.plan, fixture.client)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if result.Complete {
		t.Fatalf("result = %+v", result)
	}
	found := false
	for _, residual := range result.Residuals {
		if residual.Target == "config" && residual.Kind == ResidualArtifact {
			found = true
		}
	}
	if !found {
		t.Fatalf("residuals = %+v", result.Residuals)
	}
}

func TestStopReportsLegacyMetadataAppearingDuringStop(t *testing.T) {
	fixture := newStopFixture(t)
	fixture.runner.onRun = func(Command) {
		*fixture.active = false
		fixture.identity.remove(4242)
		_ = os.Remove(fixture.plan.MetadataFile)
		if err := os.WriteFile(fixture.plan.LegacyMetadataFallbackFile, []byte(`{}`), 0o644); err != nil {
			t.Fatalf("write legacy: %v", err)
		}
	}
	rows := []ProcessRow{{PID: 4242, PPID: 1}}
	result, err := fixture.adapter(rows, true, time.Second).Stop(context.Background(), fixture.plan, fixture.client)
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if result.Complete {
		t.Fatalf("result = %+v", result)
	}
	found := false
	for _, residual := range result.Residuals {
		if residual.Target == "legacy-metadata" && residual.Reason == "LEGACY_METADATA_PRESENT" {
			found = true
		}
	}
	if !found {
		t.Fatalf("residuals = %+v", result.Residuals)
	}
}

// TestStartPassesCliEntryBeforeArgv 锁住 start 的 argv 形状：Node 必须先拿到 Whistle CLI entry。
// 漏掉 entry 时 Node 会把 "start" 当成模块路径加载，真实环境里 Whistle 根本起不来，而假 runner 不会报错。
func TestStartPassesCliEntryBeforeArgv(t *testing.T) {
	p := newUnitPlan(t, 18899, nil)
	runner := &fakeRunner{}
	adapter := New(Options{Identity: newFakeIdentity(), Topology: fakeTopology{}, Runner: runner})
	if _, err := adapter.Start(context.Background(), p); err != nil {
		t.Fatalf("start: %v", err)
	}
	calls := runner.callsSnapshot()
	if len(calls) != 1 {
		t.Fatalf("commands = %d", len(calls))
	}
	want := append([]string{p.Installation.CliEntry}, p.Argv...)
	if calls[0].Path != p.Installation.NodeExecutable || !reflect.DeepEqual(calls[0].Args, want) {
		t.Fatalf("command = %+v, want path %q args %#v", calls[0], p.Installation.NodeExecutable, want)
	}
}
