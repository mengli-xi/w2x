package create

import (
	"strings"
	"testing"

	"w2x/internal/config/materialize"
	"w2x/internal/protocol"
)

// TestRunInitializesRulesBeforeSpawnAndBootstrapsBeforeRunning 锁定初始 canonical 状态与物化的顺序。
//
// 顺序是行为合同的一部分：desired 组合必须在第一次 Whistle effect 之前 durable（否则物化出来的正文
// 没有 HEAD 可解释），而 bootstrap 必须在 running 发布之前完成（否则 Agent 会先拿到一个规则未生效的
// healthy Session）。
func TestRunInitializesRulesBeforeSpawnAndBootstrapsBeforeRunning(t *testing.T) {
	h := newHarness(t)
	if _, err := h.run(Input{Name: "ios-login", GlobalPlugins: true}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	calls := h.rules.callLog()
	if len(calls) != 2 || !strings.HasPrefix(calls[0], "ensure:") || !strings.HasPrefix(calls[1], "bootstrap:") {
		t.Fatalf("rules calls = %v", calls)
	}
	if h.process.started != 1 {
		t.Fatalf("spawn count = %d", h.process.started)
	}
	if h.rules.bootstrap != 1 {
		t.Fatalf("bootstrap count = %d", h.rules.bootstrap)
	}
	// 初始 HEAD 必须在 spawn 之前写入：这里直接读 durable 侧证据（fake 记录顺序 + 一次真实 store 读）。
	state := h.runningStates()
	if len(state) != 1 {
		t.Fatalf("running states = %d", len(state))
	}
}

// TestRunRollsBackWhenBootstrapFails 覆盖物化失败时走同一回滚路径。
func TestRunRollsBackWhenBootstrapFails(t *testing.T) {
	h := newHarness(t)
	h.rules.bootstrapErr = protocol.NewError(protocol.CategoryOperational, "RULE_EFFECT_UNKNOWN",
		"managed rules could not be verified", protocol.Object{"sessionId": "x"})
	_, err := h.run(Input{Name: "ios-login", GlobalPlugins: true})
	if err == nil {
		t.Fatal("bootstrap failure did not fail the creation")
	}
	if len(h.runningStates()) != 0 {
		t.Fatal("a running session was published despite the failed materialization")
	}
	// 创建失败必须清理 candidate 并删除 creating state（name 预留随后释放）。
	if h.process.stopped != 1 {
		t.Fatalf("stop count = %d, want one candidate rollback", h.process.stopped)
	}
}

// TestRunFailsWhenInitialCanonicalStateFails 覆盖初始 HEAD 写入失败。
func TestRunFailsWhenInitialCanonicalStateFails(t *testing.T) {
	h := newHarness(t)
	h.rules.ensureErr = protocol.NewError(protocol.CategoryOperational, "RULES_STATE_IO_FAILED",
		"config state could not be written", protocol.Object{"reasonCode": "IO"})
	_, err := h.run(Input{Name: "ios-login", GlobalPlugins: true})
	if err == nil {
		t.Fatal("EnsureSessionInitialized failure was ignored")
	}
	if h.process.started != 0 {
		t.Fatal("spawn happened before the initial canonical state was durable")
	}
}

// TestCreateDefaultsProductionRulesPort 覆盖生产装配：不注入 Rules 时 New 必须补齐真实实现。
func TestCreateDefaultsProductionRulesPort(t *testing.T) {
	h := newHarness(t)
	deps := h.deps
	deps.Rules = nil
	useCase, err := New(deps)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if useCase.deps.Rules == nil {
		t.Fatal("production Rules materializer was not constructed")
	}
	if _, ok := useCase.deps.Rules.(materialize.Port); !ok {
		t.Fatal("Rules port does not implement materialize.Port")
	}
	if err := useCase.deps.Rules.EnsureSessionInitialized(nil, "", "", "", nil); err == nil {
		t.Fatal("real store accepted an invalid session id")
	}
}

// TestCreateRulesMaterializationUsesCreatingState 覆盖 bootstrap 的输入来自 durable creating state。
func TestCreateRulesMaterializationUsesCreatingState(t *testing.T) {
	h := newHarness(t)
	result, err := h.run(Input{Name: "ios-login", GlobalPlugins: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, call := range h.rules.callLog() {
		if !strings.HasSuffix(call, result.State.ID) {
			t.Fatalf("rules call %q does not target the created session", call)
		}
	}
}
