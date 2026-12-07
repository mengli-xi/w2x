package query

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"w2x/internal/session"
	"w2x/internal/session/status"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// TestListSortsByNameThenUUIDBeforeProbing 校验排序在探测前确定，且并发完成顺序不影响输出。
func TestListSortsByNameThenUUIDBeforeProbing(t *testing.T) {
	h := newHarness(t)
	// 逆序制造探测完成顺序：先创建的探测最慢，最后创建的立刻返回。
	slowest, _ := h.running("b-second")
	middle, _ := h.running("a-first")
	fastest, _ := h.running("c-third")
	delays := map[string]time.Duration{
		slowest.ID: 40 * time.Millisecond,
		middle.ID:  20 * time.Millisecond,
	}
	prover := &fakeProver{prove: func(ctx context.Context, p plan.Plan, _ *control.Client) (proc.Ownership, *proc.ProofFailure) {
		for id, delay := range delays {
			if p.SessionID == id {
				select {
				case <-time.After(delay):
				case <-ctx.Done():
				}
			}
		}
		return healthyOwnership(p), nil
	}}
	result, err := h.useCase(prover).List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(result.Items) != 3 {
		t.Fatalf("items = %d", len(result.Items))
	}
	names := []string{}
	for _, item := range result.Items {
		if item.Status == nil {
			t.Fatalf("unexpected failure item: %+v", item.Failure)
		}
		names = append(names, item.Status.Session.Name)
	}
	if names[0] != "a-first" || names[1] != "b-second" || names[2] != "c-third" {
		t.Fatalf("order = %v", names)
	}
	if fastest.ID != result.Items[2].Status.Session.ID {
		t.Fatalf("last item = %+v", result.Items[2].Status.Session)
	}
	// list 使用 summary 范围：不读取 capability，也不重算 LAN 地址。
	if health, ok := result.Items[0].Status.Health.(status.RunningHealth); !ok || health.ProbeScope != "summary" {
		t.Fatalf("health = %#v", result.Items[0].Status.Health)
	}
	if h.facts.requestCount() != 0 {
		t.Fatalf("summary probe must not read capabilities (requests=%d)", h.facts.requestCount())
	}
}

// TestListProjectsActiveRound 校验 list 与 status 使用同一份 recording 投影与 warning。
func TestListProjectsActiveRound(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("recording")
	state := h.runningWithRound(name, session.RoundPhaseActive)
	result, err := h.useCase(&fakeProver{}).List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(result.Items) != 1 || result.Items[0].Status == nil {
		t.Fatalf("items = %+v", result.Items)
	}
	item := *result.Items[0].Status
	durable, ok := item.Durable.(status.RunningDurable)
	if !ok || durable.Recording == nil {
		t.Fatalf("durable = %#v", item.Durable)
	}
	if durable.Recording.RoundID != state.ActiveRound.RoundID ||
		durable.Recording.Phase != string(session.RoundPhaseActive) {
		t.Fatalf("recording = %+v", durable.Recording)
	}
	found := false
	for _, warning := range item.Warnings {
		if warning.Code == CodeActiveRound {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings = %+v, want %s", item.Warnings, CodeActiveRound)
	}
}

// TestListDamagedItemDoesNotFailCommand 校验单个 Session 损坏只影响该 item。
func TestListDamagedItemDoesNotFailCommand(t *testing.T) {
	h := newHarness(t)
	healthyName := h.sessionName("healthy")
	h.running(healthyName)
	damagedID := h.newUUID()
	damagedDir := filepath.Join(h.paths.SessionsRoot(), damagedID)
	if err := os.MkdirAll(damagedDir, 0o700); err != nil {
		t.Fatalf("mkdir damaged session: %v", err)
	}
	if err := os.WriteFile(filepath.Join(damagedDir, "session.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write damaged state: %v", err)
	}

	result, err := h.useCase(&fakeProver{}).List(context.Background())
	if err != nil {
		t.Fatalf("List must not fail on a damaged item: %v", err)
	}
	if len(result.Items) != 2 {
		t.Fatalf("items = %d", len(result.Items))
	}
	failures := 0
	for _, item := range result.Items {
		if item.Failure == nil {
			continue
		}
		failures++
		if item.Failure.Session.ID != damagedID {
			t.Fatalf("failure id = %q", item.Failure.Session.ID)
		}
		if item.Failure.Error == nil || item.Failure.Error.Code != session.CodeStateSchemaInvalid {
			t.Fatalf("failure error = %+v", item.Failure.Error)
		}
	}
	if failures != 1 {
		t.Fatalf("failures = %d", failures)
	}
}

// TestListNameIndexMismatchIsItemError 校验 name 索引缺失时该 item 报损坏而不是静默通过。
func TestListNameIndexMismatchIsItemError(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("noindex")
	h.running(name)
	if err := os.Remove(filepath.Join(h.paths.NamesRoot(), name+".json")); err != nil {
		t.Fatalf("remove name record: %v", err)
	}
	result, err := h.useCase(&fakeProver{}).List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(result.Items) != 1 || result.Items[0].Failure == nil {
		t.Fatalf("items = %+v", result.Items)
	}
	if code := result.Items[0].Failure.Error.Code; code != session.CodeNameIndexCorrupt {
		t.Fatalf("code = %s", code)
	}
}

// TestListEmptyHint 校验空列表是成功结果并带无可执行 argv 的 next-step。
func TestListEmptyHint(t *testing.T) {
	h := newHarness(t)
	result, err := h.useCase(&fakeProver{}).List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(result.Items) != 0 {
		t.Fatalf("items = %d", len(result.Items))
	}
	if len(result.Warnings) != 0 {
		t.Fatalf("warnings = %+v", result.Warnings)
	}
	if len(result.Hints) != 1 {
		t.Fatalf("hints = %+v", result.Hints)
	}
	hint := result.Hints[0]
	if hint.Code != CodeCreateFirst || hint.Command != nil {
		t.Fatalf("hint = %+v", hint)
	}
}

// TestListProbeTimeoutKeepsEveryItem 校验总预算耗尽时条目仍全部输出。
func TestListProbeTimeoutKeepsEveryItem(t *testing.T) {
	h := newHarness(t)
	h.running("a-one")
	h.running("b-two")
	prover := &fakeProver{prove: func(ctx context.Context, p plan.Plan, _ *control.Client) (proc.Ownership, *proc.ProofFailure) {
		<-ctx.Done()
		return proc.Ownership{}, &proc.ProofFailure{Reason: "API_SERVER_INFO_UNAVAILABLE"}
	}}
	useCase := h.useCaseWithLimits(prover, Limits{
		StatusProbe:          time.Second,
		ListItemProbe:        15 * time.Millisecond,
		ListTotalProbe:       30 * time.Millisecond,
		ListProbeConcurrency: 1,
	})
	result, err := useCase.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(result.Items) != 2 {
		t.Fatalf("items = %d", len(result.Items))
	}
	for _, item := range result.Items {
		if item.Status == nil {
			t.Fatalf("unexpected failure: %+v", item.Failure)
		}
		if status.HealthStatus(item.Status.Health) != "timeout" {
			t.Fatalf("health = %#v", item.Status.Health)
		}
		if len(item.Status.Warnings) != 1 || item.Status.Warnings[0].Code != CodeProbeTimeout {
			t.Fatalf("warnings = %+v", item.Status.Warnings)
		}
		// list 的不健康条目用 SESSION_INSPECT 指向一次完整 status。
		if len(item.Status.Hints) != 1 || item.Status.Hints[0].Code != CodeInspect {
			t.Fatalf("hints = %+v", item.Status.Hints)
		}
	}
}

// TestListStateDeletedDuringProbe 校验探测期间被删除的 Session 仍是可解释的 item。
func TestListStateDeletedDuringProbe(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("deleted-during-probe")
	state, _ := h.running(name)
	statePath, err := h.repo.StatePath(state.ID)
	if err != nil {
		t.Fatalf("StatePath: %v", err)
	}
	prover := &fakeProver{prove: func(_ context.Context, p plan.Plan, _ *control.Client) (proc.Ownership, *proc.ProofFailure) {
		if err := os.Remove(statePath); err != nil {
			t.Fatalf("remove state: %v", err)
		}
		return healthyOwnership(p), nil
	}}
	result, err := h.useCase(prover).List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(result.Items) != 1 || result.Items[0].Status == nil {
		t.Fatalf("items = %+v", result.Items)
	}
	item := result.Items[0].Status
	if status.HealthStatus(item.Health) != "not-probed" {
		t.Fatalf("health = %#v", item.Health)
	}
	found := false
	for _, warning := range item.Warnings {
		if warning.Code == CodeStateChangedDuringQuery {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings = %+v", item.Warnings)
	}
}

// TestListIsReadOnly 校验 list 前后 state 字节不变且没有创建锁目录。
func TestListIsReadOnly(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("readonly")
	state, _ := h.running(name)
	statePath, err := h.repo.StatePath(state.ID)
	if err != nil {
		t.Fatalf("StatePath: %v", err)
	}
	before := fileBytes(t, statePath)
	namePath := filepath.Join(h.paths.NamesRoot(), name+".json")
	nameBefore := fileBytes(t, namePath)

	if _, err := h.useCase(&fakeProver{}).List(context.Background()); err != nil {
		t.Fatalf("List: %v", err)
	}

	if after := fileBytes(t, statePath); string(after) != string(before) {
		t.Fatalf("state file changed during list")
	}
	if after := fileBytes(t, namePath); string(after) != string(nameBefore) {
		t.Fatalf("name record changed during list")
	}
	if lockArtifactsPresent(t, h.paths.LocksRoot()) {
		t.Fatalf("list must not create lock directories")
	}
}

// TestListIgnoresEnvironmentTarget 校验 list 是全局枚举，不受 W2X_SESSION 影响。
func TestListIgnoresEnvironmentTarget(t *testing.T) {
	h := newHarness(t)
	h.running("a-one")
	h.running("b-two")
	useCase := h.useCaseWithEnv(&fakeProver{}, func(string) (string, bool) { return "not-a-session", true })
	result, err := useCase.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(result.Items) != 2 {
		t.Fatalf("items = %d", len(result.Items))
	}
}
