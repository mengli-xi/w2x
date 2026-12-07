package trafficdeps

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/traffic/filter"
	"w2x/internal/traffic/source"
	"w2x/internal/traffic/wait"
	"w2x/internal/whistle/composer"
	"w2x/internal/whistle/getdata"
)

// TestNewWiresEveryDependency 用真实构造函数装配并走到每个关键依赖的第一次调用。
//
// 不注入任何假依赖：漏装配过去多次表现为“默认值只补在内部副本上、生产装配为 nil”。状态与进程相关
// 的路径（真实 Session、health 探测成功分支）需要真实 Whistle，由集成用例覆盖；这里覆盖能证明
// “依赖确实接上了”的第一次调用。
func TestNewWiresEveryDependency(t *testing.T) {
	home := t.TempDir()
	deps, err := New(context.Background(), home, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if deps.Targets == nil || deps.States == nil || deps.Runtime == nil || deps.GetData == nil ||
		deps.Clock == nil {
		t.Fatalf("deps = %+v", deps)
	}
	if deps.Limits.PageSize != source.DefaultLimits().PageSize ||
		deps.Limits.Capture.BodyBytesPerSide != source.DefaultLimits().Capture.BodyBytesPerSide {
		t.Fatalf("limits = %+v", deps.Limits)
	}
	if deps.Clock.Now().IsZero() {
		t.Fatal("clock returned the zero time")
	}
	reader, err := source.New(deps)
	if err != nil {
		t.Fatalf("source.New: %v", err)
	}
	// Targets 的第一次调用：没有 W2X_SESSION 也没有 attachment → SESSION_TARGET_REQUIRED。
	if _, err := reader.Admit(context.Background()); err == nil {
		t.Fatal("missing target was accepted")
	} else if typed := protocol.FromError(err); typed == nil || typed.Code != session.CodeTargetRequired {
		t.Fatalf("Admit error = %v", err)
	}
	// Runtime 的第一次调用：真实 lifecycle 探测链在没有任何 Session 的临时 HOME 上必须稳定报不存在。
	missing := "11111111-1111-4111-8111-111111111111"
	if err := deps.Runtime.EnsureHealthy(context.Background(), missing); err == nil {
		t.Fatal("EnsureHealthy on a missing session was accepted")
	} else if typed := protocol.FromError(err); typed == nil || typed.Code != session.CodeNotFound {
		t.Fatalf("EnsureHealthy error = %v", err)
	}
	// States 的第一次调用：不存在的 Session 返回 (nil, nil)。
	state, err := deps.States.ReadState(missing)
	if err != nil || state != nil {
		t.Fatalf("ReadState = %v, %v; want nil, nil", state, err)
	}
	// GetData 的第一次调用：真实客户端被构造出来，并且真的会去连 loopback 控制端口。
	// 端口 1 上没有 Whistle，所以必须报 get-data 的稳定失败码，而不是 nil 或 panic。
	client, err := deps.GetData(1)
	if err != nil {
		t.Fatalf("GetData: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := client.Do(ctx, getdata.NewEndProbeRequest()); err == nil {
		t.Fatal("get-data client reached a port with no Whistle")
	} else if !strings.Contains(err.Error(), "WHISTLE_GET_DATA_") {
		t.Fatalf("error = %v, want a get-data failure code", err)
	}
}

// TestNewResolvesExplicitEnvironmentTarget 覆盖 W2X_SESSION 进入 resolver 与 state 仓库。
func TestNewResolvesExplicitEnvironmentTarget(t *testing.T) {
	home := t.TempDir()
	missing := "11111111-1111-4111-8111-111111111111"
	deps, err := New(context.Background(), home, func(key string) (string, bool) {
		if key == session.EnvSession {
			return missing, true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	reader, err := source.New(deps)
	if err != nil {
		t.Fatalf("source.New: %v", err)
	}
	// 显式 selector 不回退：目标不存在时是 SESSION_NOT_FOUND，而不是 target-required。
	if _, err := reader.Admit(context.Background()); err == nil {
		t.Fatal("unknown session was accepted")
	} else if typed := protocol.FromError(err); typed == nil || typed.Code != session.CodeNotFound {
		t.Fatalf("Admit error = %v", err)
	}
}

// TestDefaultDerivesHomeFromEnvironment 覆盖生产入口从 HOME 派生布局。
func TestDefaultDerivesHomeFromEnvironment(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	deps, err := Default(context.Background())
	if err != nil {
		t.Fatalf("Default: %v", err)
	}
	reader, err := source.New(deps)
	if err != nil {
		t.Fatalf("source.New: %v", err)
	}
	// 真实 cwd 下没有 attachment，也没有 W2X_SESSION：必须是稳定的 target-required。
	if _, err := reader.Admit(context.Background()); err == nil {
		t.Fatal("missing target was not reported")
	} else if typed := protocol.FromError(err); typed == nil || typed.Code != session.CodeTargetRequired {
		t.Fatalf("Admit error = %v", err)
	}
}

// TestComposerWiresRealClient 证明 replay 的生产 Composer 工厂不是空壳。
//
// 不注入假 transport：用真实构造函数拿到客户端，并真的向 loopback 端口 1 发起一次重放。端口 1
// 上没有 Whistle，因此必须返回适配器的稳定失败码；这里不依赖 /bin/ps，也不依赖真实 Whistle。
func TestComposerWiresRealClient(t *testing.T) {
	client, err := Composer(1)
	if err != nil {
		t.Fatalf("Composer: %v", err)
	}
	if client == nil {
		t.Fatal("Composer returned a nil client")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = client.Replay(ctx, composer.Request{
		Method: http.MethodGet,
		URL:    "http://127.0.0.1:1/not-whistle",
		Body:   composer.Body{State: composer.BodyAbsent},
		Wait:   true,
	})
	if err == nil {
		t.Fatal("composer reached a port with no Whistle")
	}
	var failure *composer.Error
	if !errors.As(err, &failure) {
		t.Fatalf("error = %v, want a composer adapter error", err)
	}
	if !strings.HasPrefix(failure.Code(), "WHISTLE_COMPOSER_") {
		t.Fatalf("code = %s", failure.Code())
	}
	if _, err := Composer(0); err == nil {
		t.Fatal("Composer accepted port 0")
	}
}

// TestNewWaitEntryWiresEveryDependency 用真实构造函数装配观察入口，并走到每个关键依赖的第一次调用。
//
// 不注入任何假依赖：观察入口的漏装配过去会表现为“第一轮读取才 panic 或悄悄退回默认值”。状态与进程
// 相关的成功路径需要真实 Whistle，由集成用例覆盖；这里证明每个端口确实接上了，并且失败码来自真实实现。
func TestNewWaitEntryWiresEveryDependency(t *testing.T) {
	home := t.TempDir()
	entry, err := NewWaitEntry(context.Background(), home, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("NewWaitEntry: %v", err)
	}
	if entry == nil {
		t.Fatal("NewWaitEntry returned a nil entry")
	}
	compiled, err := filter.Compile("example.test", filter.Options{})
	if err != nil {
		t.Fatalf("filter.Compile: %v", err)
	}
	// Source 的第一次调用：临时 HOME 里既没有 attachment 也没有 W2X_SESSION。
	if _, err := entry.Prepare(context.Background(), wait.Options{
		Filter: compiled, Count: 1, Timeout: 30 * time.Second,
	}); err == nil {
		t.Fatal("Prepare accepted a missing target")
	} else if typed := protocol.FromError(err); typed == nil || typed.Code != session.CodeTargetRequired {
		t.Fatalf("Prepare error = %v", err)
	}

	deps, err := NewObservationDeps(context.Background(), home, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("NewObservationDeps: %v", err)
	}
	missing := "11111111-1111-4111-8111-111111111111"
	// States 的第一次调用：StatePath 必须在临时 HOME 下，且不创建任何目录。
	path, err := deps.States.StatePath(missing)
	if err != nil {
		t.Fatalf("StatePath: %v", err)
	}
	if !strings.HasPrefix(path, home) {
		t.Fatalf("state path %q is outside %q", path, home)
	}
	if state, err := deps.States.ReadState(missing); err != nil || state != nil {
		t.Fatalf("ReadState = %v, %v; want nil, nil", state, err)
	}
	// Receipts 的第一次调用：没有回执时返回 (nil, nil)。
	if receipt, err := deps.Receipts.ReadReceipt(missing); err != nil || receipt != nil {
		t.Fatalf("ReadReceipt = %v, %v; want nil, nil", receipt, err)
	}
	// Runtime 的第一次调用：真实 lifecycle 探测链在没有 Session 的临时 HOME 上必须稳定报不存在。
	if err := deps.Runtime.EnsureHealthy(context.Background(), missing); err == nil {
		t.Fatal("EnsureHealthy on a missing session was accepted")
	} else if typed := protocol.FromError(err); typed == nil || typed.Code != session.CodeNotFound {
		t.Fatalf("EnsureHealthy error = %v", err)
	}
	// Runtime 也是 Source 的准入探测：两条路径必须是同一个实例。
	if _, err := deps.Source.Admit(context.Background()); err == nil {
		t.Fatal("Admit accepted a missing target")
	}
	// GetData 的第一次调用：真实观察客户端会去连 loopback 控制端口，端口 1 上没有 Whistle。
	client, err := ObservationClient(1)
	if err != nil {
		t.Fatalf("ObservationClient: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := client.Do(ctx, getdata.NewEndProbeRequest()); err == nil {
		t.Fatal("observation client reached a port with no Whistle")
	} else if !strings.Contains(err.Error(), "WHISTLE_GET_DATA_") {
		t.Fatalf("error = %v, want a get-data failure code", err)
	}
	profile := getdata.ObservationTimeoutProfile()
	if got := *timeouts(); got != profile {
		t.Fatalf("timeouts = %+v, want the observation profile %+v", got, profile)
	}
	// Identity 的第一次调用：真实 control 客户端在端口 1 上必须报失败，而不是假成功。
	identity, err := IdentityProbe(1)
	if err != nil {
		t.Fatalf("IdentityProbe: %v", err)
	}
	if _, _, err := identity.IdentityValue(ctx, session.IdentityKey); err == nil {
		t.Fatal("identity probe reached a port with no Whistle")
	}
	if _, err := ObservationClient(0); err == nil {
		t.Fatal("ObservationClient accepted port 0")
	}
}

// TestWaitEntryUsesProcessHome 覆盖生产入口从 HOME 派生布局。
func TestWaitEntryUsesProcessHome(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	entry, err := WaitEntry(context.Background())
	if err != nil {
		t.Fatalf("WaitEntry: %v", err)
	}
	compiled, err := filter.Compile("example.test", filter.Options{})
	if err != nil {
		t.Fatalf("filter.Compile: %v", err)
	}
	if _, err := entry.Prepare(context.Background(), wait.Options{
		Filter: compiled, Count: 1, Timeout: 30 * time.Second,
	}); err == nil {
		t.Fatal("Prepare accepted a missing target")
	} else if typed := protocol.FromError(err); typed == nil || typed.Code != session.CodeTargetRequired {
		t.Fatalf("Prepare error = %v", err)
	}
}

// TestNewObserverRegistrarWiresRealWriter 用真实构造函数装配观察者状态文件写入端。
//
// 不注入假依赖：路径派生、写前 Session fence 与原子写都来自 observers 包。临时 HOME 里没有该
// Session 的 durable state，因此合法身份下的第一次调用被 fence 拒绝（或先被不可用的进程身份拒绝），
// 两种情况都必须返回错误且不留下状态文件；非法 UUID 在触碰路径与身份之前就被拒绝。
func TestNewObserverRegistrarWiresRealWriter(t *testing.T) {
	home := t.TempDir()
	register := NewObserverRegistrar(context.Background(), home)
	if register == nil {
		t.Fatal("NewObserverRegistrar returned nil")
	}
	sessionID := "11111111-1111-4111-8111-111111111111"
	incarnation := "22222222-2222-4222-8222-222222222222"
	observationID := "33333333-3333-4333-8333-333333333333"
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	target, err := paths.ObserversFile(sessionID, observationID)
	if err != nil {
		t.Fatalf("ObserversFile: %v", err)
	}
	// 非法 UUID：observers.Register 的第一层校验，发生在路径与进程身份之前。
	if writer, err := register("not-a-uuid", incarnation, observationID); err == nil {
		_ = writer.Close()
		t.Fatal("registrar accepted an invalid session id")
	}
	// 合法 UUID + 不存在的 Session：写前 fence 必须拒绝，或身份不可用时直接失败。
	writer, err := register(sessionID, incarnation, observationID)
	if err == nil {
		_ = writer.Close()
		t.Fatal("registrar accepted a session without durable state")
	}
	if _, statErr := os.Stat(target); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("rejected registration left a state file: %v", statErr)
	}
	// 生产入口从进程 HOME 派生布局：只断言构造函数可用，不写真实 HOME。
	t.Setenv("HOME", home)
	writer, err = RegisterObserver(context.Background(), sessionID, incarnation, observationID)
	if err == nil {
		_ = writer.Close()
		t.Fatal("RegisterObserver accepted a session without durable state")
	}
}
