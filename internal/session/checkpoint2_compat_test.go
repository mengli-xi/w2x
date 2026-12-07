package session

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

// 本文件覆盖检查点 2（提交 e7ecb43）写出的 schemaVersion 1 文件。
//
// 检查点 2 的 v1 已经是“Round 已接入”的形状：running 等 variant 的 `activeRound` 可以是 Round 对象，
// killing 的 `resources` 带 config、`operation.activeRound` 可以是 aborting 快照。当前 reader 必须能读
// 这两种已交付形状，并在内存里升级成 v2；写出一律是 v2，读到 v1 不就地改写文件。

// checkpoint2FixtureFiles 是检查点 2 形状的夹具文件名。
var checkpoint2FixtureFiles = []struct {
	file   string
	status Status
}{
	{"testdata/session-running-with-round-from-checkpoint-2.json", StatusRunning},
	{"testdata/session-killing-from-checkpoint-2.json", StatusKilling},
}

// TestCheckpoint2FilesStillDecode 用检查点 2 编码器（提交 e7ecb43）生成的字节验证：v1 的 Round 与
// config 槽位不能被当成损坏。
//
// 夹具是照 e7ecb43 的编码器生成的（不是某个二进制实际写出的字节），用来固定这两份 v1 形状。
func TestCheckpoint2FilesStillDecode(t *testing.T) {
	for _, tc := range checkpoint2FixtureFiles {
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
}

// TestCheckpoint2RunningRoundSurvivesUpgrade 覆盖 v1 running 上的 open Round 指针。
//
// 升级只改版本号：Round 的 phase 判别字段、identity 与 revision 原样保留；写出时落成 v2 并继续带
// `activeRound` 对象。
func TestCheckpoint2RunningRoundSurvivesUpgrade(t *testing.T) {
	data, err := os.ReadFile("testdata/session-running-with-round-from-checkpoint-2.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	state, err := DecodeState(data)
	if err != nil {
		t.Fatalf("DecodeState: %v", err)
	}
	running, ok := state.(*RunningState)
	if !ok {
		t.Fatalf("state = %T, want running", state)
	}
	round := running.ActiveRound
	if round == nil {
		t.Fatal("v1 running state lost its open Round pointer")
	}
	if round.RoundID != fixtureRoundID || round.RecordName != fixtureRecordName ||
		round.Phase != RoundPhaseRegistering || round.StartOperationID == nil ||
		*round.StartOperationID != fixtureStartOperationID {
		t.Fatalf("activeRound = %+v", round)
	}
	if running.Revision != 6 {
		t.Fatalf("revision = %d, want 6", running.Revision)
	}

	encoded, err := EncodeState(running)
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
	var active map[string]json.RawMessage
	if err := json.Unmarshal(document["activeRound"], &active); err != nil {
		t.Fatalf("decode activeRound: %v", err)
	}
	var phase string
	if err := json.Unmarshal(active["phase"], &phase); err != nil {
		t.Fatalf("decode activeRound.phase: %v", err)
	}
	if phase != string(RoundPhaseRegistering) {
		t.Fatalf("written activeRound.phase = %s", phase)
	}
}

// TestCheckpoint2KillingConfigAndRoundSurviveUpgrade 覆盖 v1 killing 上已写入的 config 进度与 aborting fence。
//
// 检查点 2 的 kill 已经有配置删除批次，因此 config 是真实进度，升级时原样保留（不覆盖成 pending）；
// `operation.activeRound` 的 aborting 快照同样保留，否则 kill 重试会丢掉被 fence 的那一轮。
func TestCheckpoint2KillingConfigAndRoundSurviveUpgrade(t *testing.T) {
	data, err := os.ReadFile("testdata/session-killing-from-checkpoint-2.json")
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
	if resources.Config != KillResourceDeleted {
		t.Fatalf("resources.config = %s, want the checkpoint 2 value deleted", resources.Config)
	}
	if resources.State != KillResourcePending || resources.WorkspaceBindings != KillResourcePending {
		t.Fatalf("resources = %+v", resources)
	}
	if killing.Operation.Stage != KillCleaning {
		t.Fatalf("stage = %s, want cleaning", killing.Operation.Stage)
	}
	round := killing.Operation.ActiveRound
	if round == nil || round.Phase != RoundPhaseAborting || round.AbortOwner == nil ||
		round.RoundID != fixtureRoundID {
		t.Fatalf("operation.activeRound = %+v", round)
	}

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
	if !bytes.Contains(encoded, []byte(`"config":"deleted"`)) {
		t.Fatalf("written state lost the config progress: %s", encoded)
	}
	if !bytes.Contains(encoded, []byte(`"phase":"aborting"`)) {
		t.Fatalf("written state lost the aborting fence: %s", encoded)
	}
}

// TestCheckpoint2FilesReadDoesNotRewrite 验证读到检查点 2 的 v1 不就地改写文件。
func TestCheckpoint2FilesReadDoesNotRewrite(t *testing.T) {
	for _, tc := range checkpoint2FixtureFiles {
		t.Run(string(tc.status), func(t *testing.T) {
			paths := fixturePaths(t)
			data, err := os.ReadFile(tc.file)
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}
			sessionID := fixtureSessionID
			statePath := writeRawState(t, paths, sessionID, data)
			repository := fixtureRepository(t, paths, nil)
			state, err := repository.ReadState(sessionID)
			if err != nil {
				t.Fatalf("ReadState: %v", err)
			}
			if state == nil || state.Lifecycle() != tc.status {
				t.Fatalf("state = %+v, want %s", state, tc.status)
			}
			after, err := os.ReadFile(statePath)
			if err != nil {
				t.Fatalf("read state: %v", err)
			}
			if !bytes.Equal(data, after) {
				t.Fatalf("reading a v1 state must not rewrite it")
			}
		})
	}
}

// TestCheckpoint2KillingMixedShapesRejected 覆盖检查点 2 形状里仍然 fail closed 的写法。
//
// 有 config 时 activeRound 必须满足当前 killing 的约束（只接受 null 或 aborting），资源字段也必须齐全；
// 把两个检查点的形状混着写不是任何已交付二进制能产生的内容。
func TestCheckpoint2KillingMixedShapesRejected(t *testing.T) {
	fixture, err := os.ReadFile("testdata/session-killing-from-checkpoint-2.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	original := string(fixture)
	cases := map[string]string{
		"config with a non-aborting round": bytes.NewBufferString(string(bytes.Replace(fixture,
			[]byte(`"phase":"aborting"`), []byte(`"phase":"active"`), 1))).String(),
		"config with a missing resources slot": bytes.NewBufferString(string(bytes.Replace(fixture,
			[]byte(`"state":"pending",`), []byte(``), 1))).String(),
		"config with config value unknown": bytes.NewBufferString(string(bytes.Replace(fixture,
			[]byte(`"config":"deleted"`), []byte(`"config":"half-done"`), 1))).String(),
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

	// 检查点 2 的 killing 也可以是 activeRound:null（kill commit 前 Round 已按 normal terminal 收敛）；
	// 有 config + null Round 是合法形状，不是混用。
	nullRound := bytes.NewBufferString(string(bytes.Replace(fixture,
		[]byte(`"activeRound":{"roundId":"`+fixtureRoundID+`","recordName":"`+fixtureRecordName+
			`","generation":2,"phase":"aborting","abortOwner":"10000000-0000-4000-8000-000000000003"}`),
		[]byte(`"activeRound":null`), 1))).String()
	state, err := DecodeState([]byte(nullRound))
	if err != nil {
		t.Fatalf("checkpoint 2 shape with a null round was rejected: %v", err)
	}
	killing, ok := state.(*KillingState)
	if !ok || killing.Operation.ActiveRound != nil || killing.Operation.Resources.Config != KillResourceDeleted {
		t.Fatalf("state = %+v", state)
	}
}
