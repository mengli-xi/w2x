package session

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// decodeTopLevelKeys 按文档顺序返回顶层 key，用于断言字段顺序。
func decodeTopLevelKeys(t *testing.T, document []byte) []string {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(string(document)))
	token, err := decoder.Token()
	if err != nil {
		t.Fatalf("read object start: %v", err)
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		t.Fatalf("document is not a JSON object")
	}
	keys := []string{}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			t.Fatalf("read key: %v", err)
		}
		key, ok := keyToken.(string)
		if !ok {
			t.Fatalf("object key is not a string")
		}
		keys = append(keys, key)
		var discard json.RawMessage
		if err := decoder.Decode(&discard); err != nil {
			t.Fatalf("read value for %q: %v", key, err)
		}
	}
	return keys
}

// mutateDocument 对合法文档做一次结构编辑，用于构造损坏用例。
func mutateDocument(t *testing.T, state State, mutate func(map[string]any)) []byte {
	t.Helper()
	document, err := EncodeState(state)
	if err != nil {
		t.Fatalf("EncodeState: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(document, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	mutate(decoded)
	edited, err := json.Marshal(decoded)
	if err != nil {
		t.Fatalf("marshal edited: %v", err)
	}
	return append(edited, '\n')
}

// TestNewCreatingState 校验初始 creating state 的构造与时钟注入。
func TestNewCreatingState(t *testing.T) {
	input := NewCreatingInput{
		ID:           fixtureSessionID,
		Name:         fixtureSessionName,
		Operation:    fixtureCreatingOperation(),
		LaunchIntent: fixtureMeta(1).LaunchIntent,
		Clock:        fixtureFixedClock{now: fixtureTime},
	}
	state, err := NewCreatingState(input)
	if err != nil {
		t.Fatalf("NewCreatingState: %v", err)
	}
	if state.Revision != 1 || state.Stage != StageReserved || state.Candidate != nil {
		t.Fatalf("state = %#v", state)
	}
	if state.CreatedAt != fixtureNow || state.UpdatedAt != fixtureNow {
		t.Fatalf("timestamps = %s/%s", state.CreatedAt, state.UpdatedAt)
	}
	if state.Attachments == nil || len(state.Attachments) != 0 {
		t.Fatalf("attachments = %v, want empty non-nil", state.Attachments)
	}
	requireStateRoundTrip(t, state)

	missingClock := input
	missingClock.Clock = nil
	requireProtocolError(t, mustCreatingError(missingClock), CodeStateSchemaInvalid)

	badName := input
	badName.Name = "IOS-Login"
	requireProtocolError(t, mustCreatingError(badName), CodeStateSchemaInvalid)

	mismatchedOperation := input
	mismatchedOperation.Operation.AutoAttachPlan.OperationID = fixtureStopOperationID
	requireProtocolError(t, mustCreatingError(mismatchedOperation), CodeStateSchemaInvalid)
}

// mustCreatingError 把 NewCreatingState 的错误转成 error。
func mustCreatingError(input NewCreatingInput) error {
	_, err := NewCreatingState(input)
	return err
}

// TestStateRoundTrip 覆盖每个 variant 的编解码往返。
func TestStateRoundTrip(t *testing.T) {
	for name, state := range fixtureAllStates() {
		t.Run(name, func(t *testing.T) {
			requireStateRoundTrip(t, state)
		})
	}
}

// TestEncodeStateFieldOrder 固定每个 variant 的输出字段顺序。
func TestEncodeStateFieldOrder(t *testing.T) {
	common := []string{
		"schemaVersion", "revision", "id", "name", "kind", "creationOperationId", "launchIntent",
		"attachments", "createdAt", "updatedAt", "status",
	}
	tests := []struct {
		name  string
		state State
		want  []string
	}{
		{
			name:  "creating",
			state: fixtureCreatingState(nil),
			want: append(append([]string{}, common...),
				"stage", "operation", "candidate", "retiredCandidates", "failureAudit"),
		},
		{
			name:  "starting",
			state: fixtureStartingState(CandidateStagePreflight),
			want: append(append([]string{}, common...),
				"storage", "lastRun", "operation", "candidate", "retiredCandidates", "failureAudit"),
		},
		{
			name:  "running",
			state: fixtureRunningState(),
			want: append(append([]string{}, common...),
				"storage", "currentRun", "creationCommit", "activeRound", "failureAudit"),
		},
		{
			name:  "stopping",
			state: fixtureStoppingState(),
			want: append(append([]string{}, common...),
				"storage", "operation", "residuals", "failureAudit"),
		},
		{
			name:  "stopped",
			state: fixtureStoppedState(),
			want: append(append([]string{}, common...),
				"storage", "lastRun", "resources", "activeRound", "failureAudit"),
		},
		{
			name:  "killing",
			state: fixtureKillingState(),
			want: append(append([]string{}, common...),
				"operation", "residuals", "failureAudit"),
		},
		{
			name:  "recovering-new",
			state: fixtureRecoveringNewState(nil),
			want: append(append([]string{}, common...),
				"origin", "operation", "stage", "candidate", "retiredCandidates", "priorError", "residuals", "failureAudit"),
		},
		{
			name:  "recovering-start",
			state: fixtureRecoveringStartState(),
			want: append(append([]string{}, common...),
				"origin", "storage", "lastRun", "operation", "candidate", "retiredCandidates", "priorError", "residuals", "failureAudit"),
		},
		{
			name:  "recovering-stop",
			state: fixtureRecoveringStopState(),
			want: append(append([]string{}, common...),
				"origin", "storage", "operation", "priorError", "residuals", "failureAudit"),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			document, err := EncodeState(test.state)
			if err != nil {
				t.Fatalf("EncodeState: %v", err)
			}
			got := decodeTopLevelKeys(t, document)
			if strings.Join(got, ",") != strings.Join(test.want, ",") {
				t.Fatalf("field order = %v, want %v", got, test.want)
			}
		})
	}
}

// TestEncodeStateNestedFieldOrder 固定候选与运行身份这类嵌套文档的字段顺序。
func TestEncodeStateNestedFieldOrder(t *testing.T) {
	running := fixtureRunningState()
	document, err := EncodeState(running)
	if err != nil {
		t.Fatalf("EncodeState: %v", err)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(document, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	runKeys := decodeTopLevelKeys(t, decoded["currentRun"])
	wantRunKeys := []string{
		"incarnationId", "attemptId", "candidateId", "requestedPort", "storage", "installation",
		"childEnvironment", "expectedMain", "metadataFile", "errorFile", "identityKey", "identityNonce",
		"metadata", "apiPid", "processStartId", "whistleVersion", "proxy", "startedAt",
	}
	if strings.Join(runKeys, ",") != strings.Join(wantRunKeys, ",") {
		t.Fatalf("currentRun field order = %v, want %v", runKeys, wantRunKeys)
	}

	creating := fixtureCreatingState(ptr(fixtureCandidate(CandidateStageSpawnObserved)))
	document, err = EncodeState(creating)
	if err != nil {
		t.Fatalf("EncodeState: %v", err)
	}
	if err := json.Unmarshal(document, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	candidateKeys := decodeTopLevelKeys(t, decoded["candidate"])
	wantCandidateKeys := []string{
		"stage", "plan", "preparedAt", "spawnedAt", "metadata", "apiPid", "processStartId", "repair",
	}
	if strings.Join(candidateKeys, ",") != strings.Join(wantCandidateKeys, ",") {
		t.Fatalf("candidate field order = %v, want %v", candidateKeys, wantCandidateKeys)
	}
}

// TestDecodeStateRejectsUnknownField 拒绝任何未声明字段。
func TestDecodeStateRejectsUnknownField(t *testing.T) {
	document := mutateDocument(t, fixtureRunningState(), func(m map[string]any) {
		m["collectorGeneration"] = 3
	})
	err := requireProtocolError(t, decodeOnly(document), CodeStateSchemaInvalid)
	if got, _ := err.Details["reason"].(string); got != "unknown-field" {
		t.Fatalf("reason = %q, want unknown-field", got)
	}
}

// TestDecodeStateRejectsMissingField 拒绝缺失的必需字段。
func TestDecodeStateRejectsMissingField(t *testing.T) {
	for _, key := range []string{"failureAudit", "activeRound", "currentRun", "attachments"} {
		t.Run(key, func(t *testing.T) {
			document := mutateDocument(t, fixtureRunningState(), func(m map[string]any) {
				delete(m, key)
			})
			requireProtocolError(t, decodeOnly(document), CodeStateSchemaInvalid)
		})
	}
}

// TestDecodeStateRejectsMissingNestedField 拒绝嵌套对象里缺失的必需字段。
func TestDecodeStateRejectsMissingNestedField(t *testing.T) {
	document := mutateDocument(t, fixtureRunningState(), func(m map[string]any) {
		run := m["currentRun"].(map[string]any)
		proxy := run["proxy"].(map[string]any)
		delete(proxy, "port")
	})
	requireProtocolError(t, decodeOnly(document), CodeStateSchemaInvalid)
}

// TestDecodeStateRejectsVariantMismatch 拒绝 status 与字段集合不符的文档。
func TestDecodeStateRejectsVariantMismatch(t *testing.T) {
	t.Run("creating-fields-under-running", func(t *testing.T) {
		document := mutateDocument(t, fixtureCreatingState(nil), func(m map[string]any) {
			m["status"] = string(StatusRunning)
		})
		requireProtocolError(t, decodeOnly(document), CodeStateSchemaInvalid)
	})
	t.Run("running-fields-under-stopped", func(t *testing.T) {
		document := mutateDocument(t, fixtureRunningState(), func(m map[string]any) {
			m["status"] = string(StatusStopped)
		})
		requireProtocolError(t, decodeOnly(document), CodeStateSchemaInvalid)
	})
	t.Run("unknown-origin", func(t *testing.T) {
		document := mutateDocument(t, fixtureRecoveringStopState(), func(m map[string]any) {
			m["origin"] = "restart"
		})
		requireProtocolError(t, decodeOnly(document), CodeStateSchemaInvalid)
	})
	t.Run("unknown-status", func(t *testing.T) {
		document := mutateDocument(t, fixtureRunningState(), func(m map[string]any) {
			m["status"] = "ready"
		})
		requireProtocolError(t, decodeOnly(document), CodeStateSchemaInvalid)
	})
}

// TestActiveRoundPhaseRoundTrip 覆盖每个 phase 的严格编解码。
//
// 每个 phase 的 wire 形状不同：编解码必须逐字段往返，且输出里只出现该 phase 的附加字段。
func TestActiveRoundPhaseRoundTrip(t *testing.T) {
	wantKeys := map[RoundPhase][]string{
		RoundPhaseRegistering: {"roundId", "recordName", "generation", "phase", "startOperationId"},
		RoundPhaseActive:      {"roundId", "recordName", "generation", "phase"},
		RoundPhaseCompleting:  {"roundId", "recordName", "generation", "phase", "completionCheckpoint"},
		RoundPhaseAborting:    {"roundId", "recordName", "generation", "phase", "abortOwner"},
	}
	for phase, keys := range wantKeys {
		t.Run(string(phase), func(t *testing.T) {
			round := fixtureActiveRound(phase)
			document, err := json.Marshal(round)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			if got := decodeTopLevelKeys(t, document); strings.Join(got, ",") != strings.Join(keys, ",") {
				t.Fatalf("field order = %v, want %v", got, keys)
			}
			var decoded ActiveRound
			if err := json.Unmarshal(document, &decoded); err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}
			if !reflect.DeepEqual(&decoded, round) {
				t.Fatalf("round trip mismatch:\n got %#v\nwant %#v", decoded, *round)
			}
			// running 与 killing 两种承载位置的往返都必须保持同一指针内容。
			requireStateRoundTrip(t, fixtureRunningStateWithRound(phase))
		})
	}
}

// TestActiveRoundRejectsIllegalCombination 拒绝 phase 与附加字段不匹配的指针。
func TestActiveRoundRejectsIllegalCombination(t *testing.T) {
	cases := map[string]map[string]any{
		"unknown-phase": {
			"roundId": fixtureRoundID, "recordName": fixtureRecordName, "generation": 1, "phase": "finalizing",
		},
		"registering-without-operation": {
			"roundId": fixtureRoundID, "recordName": fixtureRecordName, "generation": 1, "phase": "registering",
		},
		"registering-with-owner": {
			"roundId": fixtureRoundID, "recordName": fixtureRecordName, "generation": 1,
			"phase": "registering", "startOperationId": fixtureStartOperationID, "abortOwner": fixtureKillOperationID,
		},
		"active-with-checkpoint": {
			"roundId": fixtureRoundID, "recordName": fixtureRecordName, "generation": 1,
			"phase": "active", "completionCheckpoint": "completion-ready",
		},
		"completing-without-checkpoint": {
			"roundId": fixtureRoundID, "recordName": fixtureRecordName, "generation": 1, "phase": "completing",
		},
		"aborting-without-owner": {
			"roundId": fixtureRoundID, "recordName": fixtureRecordName, "generation": 1, "phase": "aborting",
		},
		"generation-zero": {
			"roundId": fixtureRoundID, "recordName": fixtureRecordName, "generation": 0, "phase": "active",
		},
		"round-id-invalid": {
			"roundId": "round-1", "recordName": fixtureRecordName, "generation": 1, "phase": "active",
		},
		"record-name-uuid": {
			"roundId": fixtureRoundID, "recordName": fixtureOtherSessionID, "generation": 1, "phase": "active",
		},
		"abort-owner-invalid": {
			"roundId": fixtureRoundID, "recordName": fixtureRecordName, "generation": 1,
			"phase": "aborting", "abortOwner": "kill-1",
		},
	}
	for name, round := range cases {
		t.Run(name, func(t *testing.T) {
			document := mutateDocument(t, fixtureRunningState(), func(m map[string]any) {
				m["activeRound"] = round
			})
			err := requireProtocolError(t, decodeOnly(document), CodeStateSchemaInvalid)
			if err.Details["field"] == "" {
				t.Fatalf("expected a field path in details, got %v", err.Details)
			}
		})
	}
}

// TestDecodeStateRejectsActiveRoundOutsideAllowedPlacement 拒绝出现在错误承载位置的指针。
func TestDecodeStateRejectsActiveRoundOutsideAllowedPlacement(t *testing.T) {
	t.Run("stopped", func(t *testing.T) {
		document := mutateDocument(t, fixtureStoppedState(), func(m map[string]any) {
			m["activeRound"] = map[string]any{
				"roundId": fixtureRoundID, "recordName": fixtureRecordName, "generation": 1, "phase": "active",
			}
		})
		err := requireProtocolError(t, decodeOnly(document), CodeStateSchemaInvalid)
		if err.Details["field"] != "$.activeRound" {
			t.Fatalf("field = %v, want $.activeRound", err.Details["field"])
		}
	})
	for _, phase := range []RoundPhase{RoundPhaseRegistering, RoundPhaseActive, RoundPhaseCompleting} {
		t.Run("killing-"+string(phase), func(t *testing.T) {
			document := mutateDocument(t, fixtureKillingState(), func(m map[string]any) {
				operation := m["operation"].(map[string]any)
				round := fixtureActiveRound(phase)
				encoded, err := json.Marshal(round)
				if err != nil {
					t.Fatalf("Marshal: %v", err)
				}
				var value map[string]any
				if err := json.Unmarshal(encoded, &value); err != nil {
					t.Fatalf("Unmarshal: %v", err)
				}
				operation["activeRound"] = value
			})
			requireProtocolError(t, decodeOnly(document), CodeStateSchemaInvalid)
		})
	}
}

// TestDecodeStateRejectsCollectionCapOverflow 拒绝超过 domain cap 的集合。
func TestDecodeStateRejectsCollectionCapOverflow(t *testing.T) {
	t.Run("attachments", func(t *testing.T) {
		document := mutateDocument(t, fixtureRunningState(), func(m map[string]any) {
			entries := make([]any, MaxRecoveryAttachments+1)
			for index := range entries {
				entries[index] = map[string]any{
					"bindingId":     fixtureBindingID,
					"workspacePath": "/Users/tester/project",
					"workspaceHash": fixtureDigestAt(index + 1),
					"attachedAt":    fixtureNow,
				}
			}
			m["attachments"] = entries
		})
		requireProtocolError(t, decodeOnly(document), CodeStateSchemaInvalid)
	})
	t.Run("retired-candidates", func(t *testing.T) {
		document := mutateDocument(t, fixtureCreatingState(nil), func(m map[string]any) {
			entries := make([]any, MaxRetiredCandidates+1)
			for index := range entries {
				entries[index] = map[string]any{
					"candidateId": fixtureCandidateID,
					"index":       index % MaxCandidateCount,
					"port":        8899,
					"storage":     fixtureStorage().LogicalStorage,
					"reasonCode":  "RECOVERED_STALE_CANDIDATE",
					"retiredAt":   fixtureNow,
				}
			}
			m["retiredCandidates"] = entries
		})
		requireProtocolError(t, decodeOnly(document), CodeStateSchemaInvalid)
	})
	t.Run("residuals", func(t *testing.T) {
		document := mutateDocument(t, fixtureStoppingState(), func(m map[string]any) {
			entries := make([]any, MaxResiduals+1)
			for index := range entries {
				entries[index] = map[string]any{"kind": "process", "reasonCode": "WHISTLE_STILL_RUNNING"}
			}
			m["residuals"] = entries
		})
		requireProtocolError(t, decodeOnly(document), CodeStateSchemaInvalid)
	})
	t.Run("failure-audit", func(t *testing.T) {
		document := mutateDocument(t, fixtureRunningState(), func(m map[string]any) {
			entries := make([]any, MaxFailureAuditEntries+1)
			for index := range entries {
				entries[index] = map[string]any{"code": "SESSION_START_FAILED", "stage": "preflight", "occurredAt": fixtureNow}
			}
			m["failureAudit"] = entries
		})
		requireProtocolError(t, decodeOnly(document), CodeStateSchemaInvalid)
	})
}

// TestDecodeStateRejectsOversizeDocument 拒绝超过总字节上限的文档。
func TestDecodeStateRejectsOversizeDocument(t *testing.T) {
	document := make([]byte, MaxStateBytes+16)
	for index := range document {
		document[index] = ' '
	}
	copy(document, "{")
	err := requireProtocolError(t, decodeOnly(document), CodeStateSchemaInvalid)
	if got, _ := err.Details["reason"].(string); got != "state-over-limit" {
		t.Fatalf("reason = %q, want state-over-limit", got)
	}
}

// TestEncodeStateRejectsOversizeState 拒绝序列化后超过总大小上限的状态。
func TestEncodeStateRejectsOversizeState(t *testing.T) {
	state := fixtureRunningState()
	nav := make([]string, MaxEnvPolicyEntries)
	for index := range nav {
		nav[index] = "/" + strconv.Itoa(index) + strings.Repeat("a", MaxPathBytes-8)
	}
	state.CurrentRun.ChildEnvironment.ClearedKeys = nav
	err := requireProtocolError(t, encodeOnly(state), CodeStateSchemaInvalid)
	if got, _ := err.Details["reason"].(string); got != "state-over-limit" {
		t.Fatalf("reason = %q, want state-over-limit", got)
	}
}

// TestEncodeStateRejectsMalformedState 拒绝调用方构造出的非法状态。
func TestEncodeStateRejectsMalformedState(t *testing.T) {
	cases := map[string]func() State{
		"nil-attachments": func() State {
			state := fixtureRunningState()
			state.Attachments = nil
			return state
		},
		"active-round-phase-evidence": func() State {
			state := fixtureRunningStateWithRound(RoundPhaseActive)
			state.ActiveRound.AbortOwner = ptr(fixtureKillOperationID)
			return state
		},
		"stopped-with-active-round": func() State {
			state := fixtureStoppedState()
			state.ActiveRound = fixtureActiveRound(RoundPhaseActive)
			return state
		},
		"revision-zero": func() State {
			state := fixtureRunningState()
			state.Revision = 0
			return state
		},
		"bad-nonce-key": func() State {
			state := fixtureRunningState()
			state.CurrentRun.IdentityKey = "identity"
			return state
		},
		"non-canonical-timestamp": func() State {
			state := fixtureRunningState()
			state.UpdatedAt = "2026-11-20T10:00:00Z"
			return state
		},
		"stage-mismatch": func() State {
			state := fixtureCreatingState(ptr(fixtureCandidate(CandidateStageSpawnObserved)))
			state.Stage = StagePreflight
			return state
		},
		"uuid-shaped-name": func() State {
			state := fixtureRunningState()
			state.Name = fixtureSessionID
			return state
		},
		"duplicate-attachment": func() State {
			state := fixtureRunningState()
			state.Attachments = []Attachment{
				{BindingID: fixtureBindingID, WorkspacePath: "/Users/tester/project", WorkspaceHash: fixtureDigest(), AttachedAt: fixtureNow},
				{BindingID: fixtureBindingID, WorkspacePath: "/Users/tester/other", WorkspaceHash: fixtureDigestAt(2), AttachedAt: fixtureNow},
			}
			return state
		},
		"stop-checkpoint-without-proof": func() State {
			state := fixtureStoppingState()
			state.Operation.Checkpoints = []StoppingStage{StopSidecarsStopped}
			state.Operation.Stage = StopSidecarsStopped
			return state
		},
		"stop-stage-not-last-checkpoint": func() State {
			state := fixtureStoppingState()
			state.Operation.Checkpoints = []StoppingStage{StopProofVerified, StopProcessGone}
			state.Operation.Stage = StopProofVerified
			return state
		},
	}
	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			requireProtocolError(t, encodeOnly(build()), CodeStateSchemaInvalid)
		})
	}
}

// TestDecodeStateRejectsMalformedNestedValues 拒绝嵌套字段的语法错误。
func TestDecodeStateRejectsMalformedNestedValues(t *testing.T) {
	cases := map[string]func(map[string]any){
		"bad-uuid":      func(m map[string]any) { m["id"] = "not-a-uuid" },
		"bad-timestamp": func(m map[string]any) { m["createdAt"] = "yesterday" },
		"bad-process-start-id": func(m map[string]any) {
			run := m["currentRun"].(map[string]any)
			run["processStartId"] = "linux-proc-v1:NOT-A-UUID:5"
		},
		"relative-path": func(m map[string]any) {
			run := m["currentRun"].(map[string]any)
			run["metadataFile"] = "runtime/starting.json"
		},
		"port-out-of-range": func(m map[string]any) {
			proxy := m["currentRun"].(map[string]any)["proxy"].(map[string]any)
			proxy["port"] = 70000
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			document := mutateDocument(t, fixtureRunningState(), mutate)
			requireProtocolError(t, decodeOnly(document), CodeStateSchemaInvalid)
		})
	}
}

// TestDecodeStateRejectsNonCanonicalWorkspacePlan 拒绝未 clean 或越界的 workspace 计划。
func TestDecodeStateRejectsNonCanonicalWorkspacePlan(t *testing.T) {
	cases := map[string]func(map[string]any){
		"trailing-slash": func(m map[string]any) {
			plan := m["operation"].(map[string]any)["autoAttachPlan"].(map[string]any)
			plan["bindingRoot"] = "/Users/tester/project/"
		},
		"cwd-outside-root": func(m map[string]any) {
			plan := m["operation"].(map[string]any)["autoAttachPlan"].(map[string]any)
			plan["cwd"] = "/Users/tester/other/app"
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			document := mutateDocument(t, fixtureCreatingState(nil), mutate)
			requireProtocolError(t, decodeOnly(document), CodeStateSchemaInvalid)
		})
	}
}

// TestDecodeStateRejectsInvalidDocuments 拒绝文档级非法输入。
func TestDecodeStateRejectsInvalidDocuments(t *testing.T) {
	cases := map[string]string{
		"empty":           "\n",
		"not-object":      "[]\n",
		"duplicate-key":   `{"schemaVersion":1,"schemaVersion":1}`,
		"trailing":        "{} {}",
		"wrong-version":   `{"schemaVersion":2,"status":"running"}`,
		"missing-version": `{"status":"running"}`,
		"missing-status":  `{"schemaVersion":1}`,
	}
	for name, document := range cases {
		t.Run(name, func(t *testing.T) {
			requireProtocolError(t, decodeOnly([]byte(document)), CodeStateSchemaInvalid)
		})
	}
}

// TestStateSchemaErrorHint 提示删除旧开发数据并重新创建。
func TestStateSchemaErrorHint(t *testing.T) {
	err := requireProtocolError(t, decodeOnly([]byte("{}\n")), CodeStateSchemaInvalid)
	if len(err.Hints) != 1 || err.Hints[0].Code != "SESSION_STATE_RECREATE" {
		t.Fatalf("hints = %v, want SESSION_STATE_RECREATE", err.Hints)
	}
}

// TestStateCapConstants 固定与契约一致的 cap 数值。
func TestStateCapConstants(t *testing.T) {
	if MaxStateBytes != 256*1024 {
		t.Fatalf("MaxStateBytes = %d", MaxStateBytes)
	}
	if MaxNameRecordBytes != 16*1024 {
		t.Fatalf("MaxNameRecordBytes = %d", MaxNameRecordBytes)
	}
	if MaxAttachments != 16 || MaxRecoveryAttachments != 32 {
		t.Fatalf("attachment caps = %d/%d", MaxAttachments, MaxRecoveryAttachments)
	}
	if MaxRetiredCandidates != 3 || MaxResiduals != 32 || MaxFailureAuditEntries != 32 {
		t.Fatalf("collection caps = %d/%d/%d", MaxRetiredCandidates, MaxResiduals, MaxFailureAuditEntries)
	}
}

// decodeOnly 只做解码，便于在断言里直接拿到错误。
func decodeOnly(document []byte) error {
	_, err := DecodeState(document)
	return err
}

// encodeOnly 只做编码，便于在断言里直接拿到错误。
func encodeOnly(state State) error {
	_, err := EncodeState(state)
	return err
}
