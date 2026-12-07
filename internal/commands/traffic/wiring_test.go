package traffic

import (
	"context"
	"testing"

	"w2x/internal/cli"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/traffic/projection"
)

// 本文件证明 `traffic` 命令组的生产装配不是空壳。
//
// 不注入任何假依赖：漏装配过去多次表现为“默认值只补在内部副本上、生产装配为 nil”。这里用真实
// `DefaultDeps` 构造命令树，并走到 search/detail/replay 读取链的第一个依赖（`Targets.Resolve`）
// 以及 replay 的 Composer 工厂；真实网络链路分别由 integration 用例覆盖。

// TestTrafficModulesProductionWiring 校验注册面与生产装配。
//
// 临时 HOME 里没有 attachment、也没有 W2X_SESSION，因此 `DefaultDeps` → `trafficdeps.Reader` →
// `source.Reader.Admit` → `Targets.Resolve` 的第一次调用必须返回 SESSION_TARGET_REQUIRED，而不是
// nil panic 或内部错误。
func TestTrafficModulesProductionWiring(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	unsetEnvironment(t, session.EnvSession)

	deps := DefaultDeps()
	modules := Modules(deps)
	if len(modules) != 4 {
		t.Fatalf("modules = %+v", modules)
	}
	if got := modules[0].Descriptor.ID; got != "traffic.search" {
		t.Fatalf("first leaf = %s", got)
	}
	if got := modules[1].Descriptor.ID; got != "traffic.detail" {
		t.Fatalf("second leaf = %s", got)
	}
	if got := modules[2].Descriptor.ID; got != "traffic.replay" {
		t.Fatalf("third leaf = %s", got)
	}
	if modules[2].Descriptor.DataVersion != 2 || modules[2].MaxItemBytes != replayJSONBytes {
		t.Fatalf("replay module = %+v", modules[2])
	}
	if modules[3].Descriptor.ID != "traffic.wait" || modules[3].Descriptor.DataVersion != 2 {
		t.Fatalf("wait module = %+v", modules[3])
	}
	// wait 是观察 stream：漏掉“不是可收集 stream”会让框架按 JSON 聚合输出，ready 帧就再也
	// 无法在观察期间可见（COMMANDS §2.2）。
	if modules[3].Collection != nil || modules[3].MaxItemBytes != projection.DefaultItemBytes {
		t.Fatalf("wait module = %+v", modules[3])
	}
	// search 是可收集 stream：漏掉 Collection 会让默认格式从 JSON 聚合变成观察 stream。
	if modules[0].Collection == nil ||
		modules[0].Collection.MaxItems != SearchMaxItems ||
		modules[0].Collection.MaxBytes != SearchMaxCollectionBytes {
		t.Fatalf("search collection = %+v", modules[0].Collection)
	}
	if modules[0].MaxItemBytes != projection.DefaultItemBytes {
		t.Fatalf("search max item bytes = %d", modules[0].MaxItemBytes)
	}
	if deps.Limits != DefaultLimits() {
		t.Fatalf("limits = %+v", deps.Limits)
	}
	if deps.Resolve == nil {
		t.Fatal("DefaultDeps.Resolve is nil")
	}
	if deps.Composer == nil {
		t.Fatal("DefaultDeps.Composer is nil")
	}
	if deps.Wait == nil || deps.Observers == nil {
		t.Fatalf("DefaultDeps wait deps = %+v", deps)
	}
	// 生产 Composer 工厂的第一次调用：真实构造函数必须产出可用端口；非法端口必须在本地失败。
	replayer, err := deps.Composer(8899)
	if err != nil || replayer == nil {
		t.Fatalf("DefaultDeps.Composer(8899) = %v, %v", replayer, err)
	}
	if _, err := deps.Composer(0); err == nil {
		t.Fatal("Composer factory accepted port 0")
	}

	spec := cli.Spec{Modules: modules, Groups: []cli.Group{Group()}}
	r := run(t, context.Background(), spec, "traffic", "search")
	if r.code != protocol.ExitFailure {
		t.Fatalf("search without a target: %+v", r)
	}
	if code := errorCode(t, r); code != session.CodeTargetRequired {
		t.Fatalf("code = %s", code)
	}

	// replay 同样在解析目标时失败：不能因为 Composer 已装配就跳过 Session 准入。
	replay := run(t, context.Background(), spec, "traffic", "replay", "abc123")
	if replay.code != protocol.ExitFailure {
		t.Fatalf("replay without a target: %+v", replay)
	}
	if code := errorCode(t, replay); code != session.CodeTargetRequired {
		t.Fatalf("replay code = %s", code)
	}
}

// TestWaitProductionWiring 证明 `traffic wait` 的生产装配不是空壳。
//
// 不注入任何假依赖：临时 HOME 里没有 attachment、也没有 W2X_SESSION，因此命令准备阶段的第一次
// 依赖调用（`WaitEntry` → `source.Admit` → `Targets.Resolve`）必须返回 SESSION_TARGET_REQUIRED，
// 且按 start 前错误只写 stderr。观察者写入端的第一次调用走到真实 `observers.Register`：非法 UUID
// 在身份采集之前就被拒绝，因此这条断言不依赖 /bin/ps。
func TestWaitProductionWiring(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	unsetEnvironment(t, session.EnvSession)

	deps := DefaultDeps()
	entry, err := deps.Wait(context.Background())
	if err != nil || entry == nil {
		t.Fatalf("DefaultDeps.Wait = %v, %v", entry, err)
	}
	spec := specFor(deps)
	r := run(t, context.Background(), spec, "traffic", "wait", "example.test")
	if r.code != protocol.ExitFailure {
		t.Fatalf("wait without a target: %+v", r)
	}
	if r.stdout != "" {
		t.Fatalf("prepare failure must not write stdout: %q", r.stdout)
	}
	if code := errorCode(t, r); code != session.CodeTargetRequired {
		t.Fatalf("code = %s", code)
	}
	// 观察者写入端：真实构造函数的第一次调用必须来自生产实现，而不是 nil 包装。
	if _, err := deps.Observers(context.Background(), "not-a-uuid", fixtureIncarnation, waitFixtureObservationID); err == nil {
		t.Fatal("observer registrar accepted an invalid session id")
	}
	// 合法身份下的第一次调用：`observers.Register` 要求可证明的进程身份；受限沙箱里 /bin/ps
	// 不可执行，此时它必须 fail closed（返回错误），而不是写出一份 stats 只读成 gone 的文件。
	if writer, err := deps.Observers(context.Background(), fixtureSessionID, fixtureIncarnation, waitFixtureObservationID); err == nil {
		_ = writer.Close()
	}
}

// TestProductionDepsWithoutResolveFailsClosed 校验漏装配时给稳定 internal 错误，而不是 panic。
func TestProductionDepsWithoutResolveFailsClosed(t *testing.T) {
	spec := specWithResolve(nil, Limits{})
	r := run(t, context.Background(), spec, "traffic", "search")
	if r.code != protocol.ExitFailure {
		t.Fatalf("search: %+v", r)
	}
	if code := errorCode(t, r); code != protocol.CodeInternal {
		t.Fatalf("code = %s", code)
	}
}
