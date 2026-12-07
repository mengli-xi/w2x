package session

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

// 本文件验证“已交付检查点写出的落盘文件，后续检查点必须能读”（state-foundation.md §2）。
//
// session.json 的当前版本是 3；schemaVersion 1 有两个已交付形状：检查点 1（提交 1054aac）与检查点 2
// （提交 e7ecb43）。本文件覆盖检查点 1 的形状，检查点 2 的形状见 checkpoint2_compat_test.go。reader
// 在内存里升级，写出一律是新版本。

// TestCheckpoint1FilesStillDecode 验证检查点 1 的 session.json 与 name 索引 wire 形状仍然可读。
// running/stopped/name 的运行身份已整体合成，字段集合与顺序不变；killing 夹具见下方说明。
func TestCheckpoint1FilesStillDecode(t *testing.T) {
	for _, tc := range []struct {
		file   string
		status Status
	}{
		{"testdata/session-stopped-from-checkpoint-1.json", StatusStopped},
		{"testdata/session-running-from-checkpoint-1.json", StatusRunning},
		{"testdata/session-killing-from-checkpoint-1.json", StatusKilling},
	} {
		data, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatalf("read %s: %v", tc.file, err)
		}
		state, err := DecodeState(data)
		if err != nil {
			t.Fatalf("DecodeState(%s): %v", tc.file, err)
		}
		if state.Lifecycle() != tc.status {
			t.Fatalf("%s status = %s, want %s", tc.file, state.Lifecycle(), tc.status)
		}
		if state.Identity().SchemaVersion != StateSchemaVersion {
			t.Fatalf("%s schemaVersion = %d, want %d", tc.file,
				state.Identity().SchemaVersion, StateSchemaVersion)
		}
	}

	data, err := os.ReadFile("testdata/name-from-checkpoint-1.json")
	if err != nil {
		t.Fatalf("read name fixture: %v", err)
	}
	if _, err := DecodeNameRecord("cp1-stopped", data); err != nil {
		t.Fatalf("DecodeNameRecord: %v", err)
	}
}

// TestCheckpoint1KillingStateUpgradesInMemory 覆盖检查点 1 的 killing state。
//
// 夹具 `testdata/session-killing-from-checkpoint-1.json` 是照提交 1054aac 的编码器生成的（不是某个
// 二进制实际写出的字节）：用它把“检查点 1 的 kill 中断在 operations 批次之后”这一份 v1 现场固定下来。
// 升级规则只有一条：v1 的 killing resources 没有 config，补成 pending；其余字段原样保留。
func TestCheckpoint1KillingStateUpgradesInMemory(t *testing.T) {
	data, err := os.ReadFile("testdata/session-killing-from-checkpoint-1.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	state, err := DecodeState(data)
	if err != nil {
		t.Fatalf("DecodeState: %v", err)
	}
	killing, ok := state.(*KillingState)
	if !ok {
		t.Fatalf("state = %T, want killing", state)
	}
	resources := killing.Operation.Resources
	if resources.Config != KillResourcePending {
		t.Fatalf("resources.config = %s, want pending", resources.Config)
	}
	// 其余类别保留检查点 1 的事实：已完成的批次仍是终态，未完成的仍是 pending。
	if resources.Process != KillResourceDeleted || resources.Storage != KillResourceDeleted ||
		resources.Operations != KillResourceDeleted || resources.State != KillResourcePending ||
		resources.WorkspaceBindings != KillResourcePending {
		t.Fatalf("resources = %+v", resources)
	}
	if killing.Operation.ActiveRound != nil {
		t.Fatalf("v1 killing snapshot cannot carry a Round: %+v", killing.Operation.ActiveRound)
	}
	if killing.Revision != 8 || killing.ID != "550e8400-e29b-41d4-a716-446655440000" {
		t.Fatalf("identity = %+v", killing.Meta)
	}

	// 写出一律是新版本：重新编码后 schemaVersion 为 3，并带上补出的 config。
	encoded, err := EncodeState(killing)
	if err != nil {
		t.Fatalf("EncodeState: %v", err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &document); err != nil {
		t.Fatalf("decode encoded: %v", err)
	}
	if string(document["schemaVersion"]) != "4" {
		t.Fatalf("written schemaVersion = %s, want 4", document["schemaVersion"])
	}
	if !bytes.Contains(encoded, []byte(`"config":"pending"`)) {
		t.Fatalf("written state is missing the upgraded config slot: %s", encoded)
	}
}

// TestCheckpoint1KillingStateReadDoesNotRewrite 验证读到 v1 不就地改写文件，下一次正常写入才落成 v2。
func TestCheckpoint1KillingStateReadDoesNotRewrite(t *testing.T) {
	paths := fixturePaths(t)
	data, err := os.ReadFile("testdata/session-killing-from-checkpoint-1.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	sessionID := "550e8400-e29b-41d4-a716-446655440000"
	statePath := writeRawState(t, paths, sessionID, data)
	repository := fixtureRepository(t, paths, nil)
	state, err := repository.ReadState(sessionID)
	if err != nil {
		t.Fatalf("ReadState: %v", err)
	}
	if state == nil || state.Lifecycle() != StatusKilling {
		t.Fatalf("state = %+v, want killing", state)
	}
	after, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	if !bytes.Equal(data, after) {
		t.Fatalf("reading a v1 state must not rewrite it")
	}
}

// TestCheckpoint1KillingStateRejectsV2Fields 覆盖 v1 仍然 fail closed 的写法。
//
// 检查点 1 的形状没有 config，因此 `activeRound` 只能是 null；把它写成 Round 对象属于混用两个检查点
// 的形状。未知/缺失版本同样拒绝，那是“无法证明这是哪个 schema”。
func TestCheckpoint1KillingStateRejectsV2Fields(t *testing.T) {
	fixture, err := os.ReadFile("testdata/session-killing-from-checkpoint-1.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	original := string(fixture)
	cases := map[string]string{
		"checkpoint 1 shape with activeRound": bytes.NewBufferString(string(bytes.Replace(fixture,
			[]byte(`"activeRound":null`), []byte(`"activeRound":{"roundId":"60000000-0000-4000-8000-000000000001",`+
				`"recordName":"login","generation":1,"phase":"aborting",`+
				`"abortOwner":"10000000-0000-4000-8000-000000000003"}`), 1))).String(),
		"unknown state version": string(bytes.Replace(fixture,
			[]byte(`{"schemaVersion":1,`), []byte(`{"schemaVersion":5,`), 1)),
		"missing state version": string(bytes.Replace(fixture,
			[]byte(`{"schemaVersion":1,`), []byte(`{`), 1)),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if body == original {
				t.Fatalf("case did not change the fixture")
			}
			if _, err := DecodeState([]byte(body)); err == nil {
				t.Fatal("document was accepted")
			}
		})
	}
}
