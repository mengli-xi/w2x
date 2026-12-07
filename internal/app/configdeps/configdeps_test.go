package configdeps

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"w2x/internal/config/definition"
	"w2x/internal/config/materialize"
	"w2x/internal/protocol"
	"w2x/internal/session"
)

// TestNewWiresEveryDependency 用真实构造函数装配并走到每个关键依赖的第一次调用。
//
// 这里不注入任何假依赖：漏装配过去多次表现为“默认值只补在内部副本上”，只有在真实装配上执行一次
// 才能发现。状态/物化路径依赖真实 Session，分别由 definition 用例测试与 integration 用例覆盖。
func TestNewWiresEveryDependency(t *testing.T) {
	home := t.TempDir()
	deps, err := New(context.Background(), home, func(string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if deps.States == nil || deps.Locks == nil || deps.Store == nil || deps.Materializer == nil ||
		deps.Runtime == nil || deps.Targets == nil || deps.Clock == nil || deps.NewUUID == nil ||
		deps.Files == nil {
		t.Fatalf("deps = %+v", deps)
	}
	// Runtime 的第一次调用（EnsureHealthy）：在没有任何 Session 的临时 HOME 上必须稳定报不存在，
	// 而不是 nil 或 internal 错误。它同时证明 runtimeFacts 背后的 lifecycle 用例（及其 provision
	// 依赖）确实被构造出来并可用。
	if err := deps.Runtime.EnsureHealthy(context.Background(), "11111111-1111-4111-8111-111111111111"); err == nil {
		t.Fatal("EnsureHealthy on a missing session was accepted")
	} else if typed := protocol.FromError(err); typed == nil || typed.Code != session.CodeNotFound {
		t.Fatalf("EnsureHealthy error = %v", err)
	}
	// Runtime 的第二次调用：当前活 PID 配未知 scheme，不能证明是旧进程或已退出。
	// 不使用不存在的 PID：sysctl 可读后它会被 signal 0 的 ESRCH 正确证明为 missing，
	// 那不能验证这里所需的 unknown fail-closed 分支。
	gone, err := deps.Runtime.ProvenGone(context.Background(), session.CurrentRun{
		APIPID: os.Getpid(), ProcessStartID: "unknown-scheme:0", IdentityKey: "w2x.identity",
		IdentityNonce: "nonce", Proxy: session.ProxyAddress{Port: 1},
	})
	if err != nil || gone {
		t.Fatalf("ProvenGone = %t, %v; want false, nil", gone, err)
	}
	if _, ok := deps.Materializer.(*materialize.Materializer); !ok {
		t.Fatalf("materializer = %T, want the production implementation", deps.Materializer)
	}
	if deps.Limits.RecordsPerSession != definition.DefaultLimits().RecordsPerSession {
		t.Fatalf("limits = %+v", deps.Limits)
	}
	if id, err := deps.NewUUID(); err != nil || id == "" {
		t.Fatalf("NewUUID = %q, %v", id, err)
	}
	// Files 的第一次调用：真实读取一个临时文件。
	input := filepath.Join(home, "rules.json")
	if err := os.WriteFile(input, []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write input: %v", err)
	}
	if _, err := deps.Files.Read(input, 1024); err != nil {
		t.Fatalf("Files.Read: %v", err)
	}
	// Targets 的第一次调用：没有 W2X_SESSION 也没有 attachment 时必须稳定报 SESSION_TARGET_REQUIRED。
	useCase, err := definition.New(deps)
	if err != nil {
		t.Fatalf("definition.New: %v", err)
	}
	if _, _, err := useCase.ListRules(context.Background(), definition.ListRulesInput{}); err == nil {
		t.Fatal("missing target was not reported")
	} else if typed := protocol.FromError(err); typed == nil || typed.Code != session.CodeTargetRequired {
		t.Fatalf("error = %v", err)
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
	useCase, err := definition.New(deps)
	if err != nil {
		t.Fatalf("definition.New: %v", err)
	}
	if _, _, err := useCase.ListRules(context.Background(), definition.ListRulesInput{}); err == nil {
		t.Fatal("unknown session was accepted")
	} else if typed := protocol.FromError(err); typed == nil || typed.Code != session.CodeNotFound {
		t.Fatalf("error = %v", err)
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
	useCase, err := definition.New(deps)
	if err != nil {
		t.Fatalf("definition.New: %v", err)
	}
	// 真实 cwd 下没有 attachment，也没有 W2X_SESSION：必须是稳定的 target-required。
	if _, _, err := useCase.ListRecords(context.Background()); err == nil {
		t.Fatal("missing target was not reported")
	} else if typed := protocol.FromError(err); typed == nil || typed.Code != session.CodeTargetRequired {
		t.Fatalf("error = %v", err)
	}
}
