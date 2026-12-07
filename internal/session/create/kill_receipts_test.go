package create

import (
	"testing"

	"w2x/internal/session"
)

// fakeKillReceipts 是只实现“同名未完成回执”查询的端口。
type fakeKillReceipts struct {
	receipts []session.KillReceipt
}

// UnfinishedReceiptsByName 返回预设的未完成回执。
func (f fakeKillReceipts) UnfinishedReceiptsByName(string) ([]session.KillReceipt, error) {
	return f.receipts, nil
}

// TestNewRefusesNameWithUnfinishedKill 覆盖 name 映射缺失但存在同名未完成 kill 回执。
func TestNewRefusesNameWithUnfinishedKill(t *testing.T) {
	h := newHarness(t)
	// 伪造一个 unfinished 回执：name 映射缺失时也不能生成新 UUID。
	h.deps.KillReceipts = fakeKillReceipts{receipts: []session.KillReceipt{{
		SessionID:   "70000000-0000-4000-8000-000000000001",
		SessionName: "ios-login",
		Phase:       session.KillReceiptPhase("committed-killing"),
	}}}
	useCase, err := New(h.deps)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	h.useCase = useCase
	_, runErr := h.run(Input{Name: "ios-login", GlobalPlugins: true})
	pe := h.requireCode(runErr, CodeKillInProgress)
	if pe.Details["sessionId"] != "70000000-0000-4000-8000-000000000001" {
		t.Fatalf("details = %+v", pe.Details)
	}
	if len(pe.Hints) != 1 || len(pe.Hints[0].Command.Argv) != 4 ||
		pe.Hints[0].Command.Argv[3] != "70000000-0000-4000-8000-000000000001" {
		t.Fatalf("hints = %+v", pe.Hints)
	}
	// 没有发生任何创建副作用：既没有 name 记录也没有 state。
	record, err := h.repo.ReadNameRecord("ios-login")
	if err != nil || record != nil {
		t.Fatalf("name record = %+v (%v)", record, err)
	}
	items, err := h.repo.ListStates()
	if err != nil {
		t.Fatalf("ListStates: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("states = %d, want 0", len(items))
	}
	if len(h.process.spawns) != 0 {
		t.Fatalf("no spawn may happen")
	}
}
