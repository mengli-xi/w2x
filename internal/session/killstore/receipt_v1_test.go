package killstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/session"
)

// loadLedgerFixture 把 testdata 下的账本夹具原样写到隔离环境的账本路径上。
//
// 夹具保留检查点 1 的 wire 形状，运行身份已整体合成；加载时不改写字节，避免掩盖 reader 的兼容错误。
func loadLedgerFixture(f *storeFixture, name string) {
	f.t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		f.t.Fatalf("read fixture %s: %v", name, err)
	}
	if err := os.MkdirAll(f.paths.ReceiptsRoot(), 0o700); err != nil {
		f.t.Fatalf("mkdir receipts: %v", err)
	}
	if err := os.WriteFile(mustPath(f), data, 0o600); err != nil {
		f.t.Fatalf("write ledger: %v", err)
	}
}

// TestLookupUpgradesCheckpoint1Ledger 用检查点 1 wire 形状的合成 v1 账本验证：
// reader 必须能读已交付的旧版本，并在内存里升级，而不是判 corrupt。
//
// 该账本里唯一的回执 phase=completed，因此升级规则是 resources.config=absent（检查点 1 的
// Session 没有配置子树）、abortedRounds=[]（检查点 1 没有 Round）。
func TestLookupUpgradesCheckpoint1Ledger(t *testing.T) {
	f := newStoreFixture(t, 0)
	loadLedgerFixture(f, "kill-receipts-v1-from-checkpoint-1.json")
	receipt, err := f.store.Lookup("a0000000-0000-4000-8000-000000000003")
	if err != nil {
		t.Fatalf("Lookup: %v details=%v", err, protocol.FromError(err).Details)
	}
	if receipt == nil {
		t.Fatalf("receipt from checkpoint 1 must be found")
	}
	if receipt.Resources.Config != StatusAbsent {
		t.Fatalf("upgraded resources.config = %s, want absent", receipt.Resources.Config)
	}
	if receipt.AbortedRounds == nil || len(receipt.AbortedRounds) != 0 {
		t.Fatalf("upgraded abortedRounds = %#v, want empty non-nil", receipt.AbortedRounds)
	}
}

// readCheckpoint1Ledger 解析 v1 夹具，供需要在其基础上构造变体的用例使用。
func readCheckpoint1Ledger(t *testing.T) v1Document {
	t.Helper()
	data, err := os.ReadFile("testdata/kill-receipts-v1-from-checkpoint-1.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var raw v1Document
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	return raw
}

// writeLedgerBytes 把任意字节写到隔离环境的账本路径上。
func writeLedgerBytes(f *storeFixture, data []byte) {
	f.t.Helper()
	if err := os.MkdirAll(f.paths.ReceiptsRoot(), 0o700); err != nil {
		f.t.Fatalf("mkdir receipts: %v", err)
	}
	if err := os.WriteFile(mustPath(f), data, 0o600); err != nil {
		f.t.Fatalf("write ledger: %v", err)
	}
}

// TestReserveRewritesCheckpoint1LedgerAsV2 验证读到 v1 不就地改写，下一次写账本时整份按 v2 落盘，
// 旧回执除版本号和补上的两项外保持原样。
func TestReserveRewritesCheckpoint1LedgerAsV2(t *testing.T) {
	f := newStoreFixture(t, 0)
	loadLedgerFixture(f, "kill-receipts-v1-from-checkpoint-1.json")
	before, err := os.ReadFile(mustPath(f))
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	if _, err := f.store.Lookup("a0000000-0000-4000-8000-000000000003"); err != nil {
		t.Fatalf("Lookup: %v details=%v", err, protocol.FromError(err).Details)
	}
	afterLookup, err := os.ReadFile(mustPath(f))
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	if !bytes.Equal(before, afterLookup) {
		t.Fatalf("reading a v1 ledger must not rewrite it")
	}

	sessionID, _ := testUUID()
	if _, err := f.store.Reserve(context.Background(), reserveInput(t, sessionID, "after-upgrade")); err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	written, err := os.ReadFile(mustPath(f))
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	var doc struct {
		SchemaVersion int                          `json:"schemaVersion"`
		Receipts      []map[string]json.RawMessage `json:"receipts"`
	}
	if err := json.Unmarshal(written, &doc); err != nil {
		t.Fatalf("decode written ledger: %v", err)
	}
	if doc.SchemaVersion != SchemaVersion || len(doc.Receipts) != 2 {
		t.Fatalf("written ledger = v%d with %d receipts, want v%d with 2", doc.SchemaVersion, len(doc.Receipts), SchemaVersion)
	}
	old := doc.Receipts[0]
	if string(old["schemaVersion"]) != "2" || string(old["abortedRounds"]) != "[]" {
		t.Fatalf("upgraded receipt schemaVersion=%s abortedRounds=%s", old["schemaVersion"], old["abortedRounds"])
	}
	var resources map[string]string
	if err := json.Unmarshal(old["resources"], &resources); err != nil {
		t.Fatalf("decode resources: %v", err)
	}
	if resources["config"] != string(StatusAbsent) {
		t.Fatalf("upgraded resources.config = %q, want absent", resources["config"])
	}
	original := readCheckpoint1Ledger(t).Receipts[0]
	for _, field := range []string{"receiptId", "sessionId", "sessionName", "operationId", "phase", "completedSteps", "attempts", "deletedAt", "detachedWorkspaces"} {
		want, err := json.Marshal(fieldOf(t, original, field))
		if err != nil {
			t.Fatalf("marshal %s: %v", field, err)
		}
		if !bytes.Equal(old[field], want) {
			t.Fatalf("field %s changed: %s -> %s", field, want, old[field])
		}
	}
}

// fieldOf 取 v1 回执的某个 JSON 字段，用于逐字段比较升级前后的内容。
func fieldOf(t *testing.T, receipt v1Receipt, field string) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(receipt)
	if err != nil {
		t.Fatalf("marshal receipt: %v", err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatalf("decode receipt: %v", err)
	}
	return fields[field]
}

// TestCheckpoint1UnfinishedReceiptUpgradesToPending 验证 kill 中断留下的 v1 回执把 config 记为 pending：
// completedSteps 里没有 config，重试 kill 会走 config 批次再走 state 批次。
func TestCheckpoint1UnfinishedReceiptUpgradesToPending(t *testing.T) {
	raw := readCheckpoint1Ledger(t)
	receipt := raw.Receipts[0]
	receipt.Phase = PhaseResourcesDeleted
	receipt.NameMappingFinalized = false
	receipt.DeletedAt = nil
	receipt.Resources.State = StatusPending
	receipt.Resources.WorkspaceBindings = StatusPending
	receipt.CompletedSteps = []Step{StepProcess, StepStorage, StepRuntime, StepOperations}
	state := StepState
	receipt.PendingStep = &state
	raw.Receipts[0] = receipt
	data, err := encodeV1Document(raw)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	f := newStoreFixture(t, 0)
	writeLedgerBytes(f, data)
	upgraded, err := f.store.Lookup(receipt.SessionID)
	if err != nil {
		t.Fatalf("Lookup: %v details=%v", err, protocol.FromError(err).Details)
	}
	if upgraded == nil {
		t.Fatalf("unfinished receipt must be found")
	}
	if upgraded.Resources.Config != StatusPending {
		t.Fatalf("resources.config = %s, want pending", upgraded.Resources.Config)
	}
	for _, step := range upgraded.CompletedSteps {
		if step == StepConfig {
			t.Fatalf("config must not be marked completed")
		}
	}
}

// TestLedgerVersionRulesFailClosed 覆盖兼容 v1 后仍然判 corrupt 的写法：v1 带 v2 才有的字段、
// v2 缺必填字段、文档与回执版本不一致。
func TestLedgerVersionRulesFailClosed(t *testing.T) {
	fixture, err := os.ReadFile("testdata/kill-receipts-v1-from-checkpoint-1.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	v1 := string(fixture)
	cases := map[string]string{
		"v1 receipt with config":                     strings.Replace(v1, `"operations":"absent",`, `"operations":"absent","config":"absent",`, 1),
		"v1 receipt with abortedRounds":              strings.Replace(v1, `"detachedWorkspaces":`, `"abortedRounds":[],"detachedWorkspaces":`, 1),
		"v1 document with v2 receipt version":        strings.Replace(v1, `[{"schemaVersion":1,`, `[{"schemaVersion":2,`, 1),
		"v2 document with v1-shaped receipt":         strings.Replace(v1, `{"schemaVersion":1,"receipts"`, `{"schemaVersion":2,"receipts"`, 1),
		"v2 document and receipt missing new fields": strings.Replace(strings.Replace(v1, `{"schemaVersion":1,"receipts"`, `{"schemaVersion":2,"receipts"`, 1), `[{"schemaVersion":1,`, `[{"schemaVersion":2,`, 1),
		"unknown document version":                   strings.Replace(v1, `{"schemaVersion":1,"receipts"`, `{"schemaVersion":3,"receipts"`, 1),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if body == v1 {
				t.Fatalf("case did not change the fixture")
			}
			f := newStoreFixture(t, 0)
			writeLedgerBytes(f, []byte(body))
			if _, err := f.store.Lookup("a0000000-0000-4000-8000-000000000003"); protocol.FromError(err).Code != CodeCorrupt {
				t.Fatalf("Lookup err = %v, want %s", err, CodeCorrupt)
			}
		})
	}
}

// TestCheckpoint1ClaimMatchesSyntheticState 防止脱敏时只替换回执 UUID 而留下旧摘要或不同目标。
// 状态按旧版本形状解码，摘要按检查点 1 canonical 字节计算；不访问任何真实运行环境。
func TestCheckpoint1ClaimMatchesSyntheticState(t *testing.T) {
	data, err := os.ReadFile("testdata/claim-state-v1-from-checkpoint-1.json")
	if err != nil {
		t.Fatal(err)
	}
	state, err := session.DecodeState(data)
	if err != nil {
		t.Fatal(err)
	}
	receipt := readCheckpoint1Ledger(t).Receipts[0]
	digest := sha256.Sum256(data)
	if receipt.SessionID != state.Identity().ID || receipt.SessionName != state.Identity().Name ||
		receipt.Claim.ExpectedStateDigest == nil || *receipt.Claim.ExpectedStateDigest != hex.EncodeToString(digest[:]) {
		t.Fatal("claim must reference the same synthetic state and canonical digest")
	}
}
