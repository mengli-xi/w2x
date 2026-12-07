package query

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/status"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/plan"
	"w2x/internal/whistle/proc"
)

// fakeProver 是可控的只读所有权证明端口。
//
// list 会并发调用它，因此 calls 用互斥锁保护（生产实现也必须可并发调用）。
type fakeProver struct {
	// prove 返回本次证明结论；nil 时返回一个与计划一致的健康实例。
	prove func(ctx context.Context, p plan.Plan, client *control.Client) (proc.Ownership, *proc.ProofFailure)
	mu    sync.Mutex
	// calls 记录证明次数。
	calls int
}

// callCount 返回已发生的证明次数。
func (f *fakeProver) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// ProveOwnership 实现查询端口。
func (f *fakeProver) ProveOwnership(
	ctx context.Context,
	p plan.Plan,
	client *control.Client,
) (proc.Ownership, *proc.ProofFailure) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if f.prove != nil {
		return f.prove(ctx, p, client)
	}
	return healthyOwnership(p), nil
}

// healthyOwnership 返回与计划一致的所有权快照。
func healthyOwnership(p plan.Plan) proc.Ownership {
	return proc.Ownership{
		MainPID: seedPID,
		Server: control.ServerInfo{
			Version: seedVersion, PID: seedPID, Port: p.Port, BindHost: session.BindHost,
		},
		Status: control.Status{Version: seedVersion, Storage: p.EncodedStorage},
	}
}

// stringPtr 返回字符串指针。
func stringPtr(value string) *string { return &value }

// TestStatusProjectsEveryLifecycle 校验 6 个非 running lifecycle 的投影与固定 not-probed。
func TestStatusProjectsEveryLifecycle(t *testing.T) {
	cases := []struct {
		lifecycle string
		seed      func(h *harness, name string) string
	}{
		{"creating", func(h *harness, name string) string { return h.creating(name).ID }},
		{"starting", func(h *harness, name string) string { return h.starting(name).ID }},
		{"stopping", func(h *harness, name string) string { return h.stopping(name).ID }},
		{"stopped", func(h *harness, name string) string { return h.stopped(name).ID }},
		{"killing", func(h *harness, name string) string { return h.killing(name).ID }},
		{"needs-recovery", func(h *harness, name string) string { return h.recovering(name).ID }},
	}
	for _, testCase := range cases {
		t.Run(testCase.lifecycle, func(t *testing.T) {
			h := newHarness(t)
			name := h.sessionName("life")
			sessionID := testCase.seed(h, name)
			prover := &fakeProver{}
			useCase := h.useCase(prover)
			result, err := useCase.Status(context.Background(), StatusInput{Session: stringPtr(name)})
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			item := result.Data
			if item.Session.ID != sessionID || item.Session.Name != name {
				t.Fatalf("header = %+v", item.Session)
			}
			if item.Session.Lifecycle != testCase.lifecycle {
				t.Fatalf("lifecycle = %q", item.Session.Lifecycle)
			}
			if status.HealthStatus(item.Health) != "not-probed" {
				t.Fatalf("health = %#v", item.Health)
			}
			// 非 running lifecycle 不应触发任何探测。
			if prover.callCount() != 0 {
				t.Fatalf("probe must not run for %s", testCase.lifecycle)
			}
			if item.Session.Kind != session.KindManaged || item.Session.CreatedAt != seedNow {
				t.Fatalf("header = %+v", item.Session)
			}
		})
	}
}

// TestStatusKillingUsesGoResourceCategories 校验 killing 投影只有实际受管资源类别。
//
// 资源类别必须与 `session kill` 的 durable `KillResources` 一致：多一个（例如已删除的
// collector/rounds）会让 Agent 以为存在一个从未被清理的维度。`config` 是检查点 2 新增的真实类别
// （Session 自己的 rules/values/records 子树）。
func TestStatusKillingUsesGoResourceCategories(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("killing")
	h.killing(name)
	item := mustStatus(t, h, &fakeProver{}, StatusInput{Session: stringPtr(name)})
	encoded, err := json.Marshal(item)
	if err != nil {
		t.Fatalf("marshal item: %v", err)
	}
	var decoded struct {
		Durable struct {
			Operation struct {
				Resources map[string]string `json:"resources"`
			} `json:"operation"`
		} `json:"durable"`
	}
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("unmarshal item: %v", err)
	}
	resources := decoded.Durable.Operation.Resources
	want := []string{"process", "sidecars", "storage", "runtime", "operations", "config", "state", "workspaceBindings"}
	if len(resources) != len(want) {
		t.Fatalf("resources = %v", resources)
	}
	for _, key := range want {
		if _, ok := resources[key]; !ok {
			t.Fatalf("resources is missing %q: %v", key, resources)
		}
	}
	if !strings.Contains(status.RenderItem(item), "workspaceBindings=") {
		t.Fatalf("text must render the same categories:\n%s", status.RenderItem(item))
	}
}

// TestStatusStoppedProjectsStartHint 校验 stopped 的目标与 start 建议。
func TestStatusStoppedProjectsStartHint(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("stopped")
	state := h.stopped(name)
	item := mustStatus(t, h, &fakeProver{}, StatusInput{Session: stringPtr(name)})
	durable, ok := item.Durable.(status.StoppedDurable)
	if !ok {
		t.Fatalf("durable = %T", item.Durable)
	}
	if durable.Storage != state.Storage.LogicalStorage || durable.LastRun.Port != h.port {
		t.Fatalf("durable = %+v", durable)
	}
	if len(item.Warnings) != 0 {
		t.Fatalf("warnings = %+v", item.Warnings)
	}
	if len(item.Hints) != 1 || item.Hints[0].Code != CodeStart {
		t.Fatalf("hints = %+v", item.Hints)
	}
	assertArgv(t, item.Hints[0], []string{"session", "start", state.ID})
}

// TestStatusTransitionalWarnings 校验过渡态与 needs-recovery 的 warning/hint 形状。
func TestStatusTransitionalWarnings(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("transition")
	h.starting(name)
	item := mustStatus(t, h, &fakeProver{}, StatusInput{Session: stringPtr(name)})
	if len(item.Warnings) != 1 || item.Warnings[0].Code != CodeOperationInProgress {
		t.Fatalf("warnings = %+v", item.Warnings)
	}
	if len(item.Hints) != 1 || item.Hints[0].Command != nil {
		t.Fatalf("transitional hints must not carry argv: %+v", item.Hints)
	}

	recoveryName := h.sessionName("recovery")
	h.recovering(recoveryName)
	item = mustStatus(t, h, &fakeProver{}, StatusInput{Session: stringPtr(recoveryName)})
	if len(item.Warnings) != 1 || item.Warnings[0].Code != CodeNeedsRecovery {
		t.Fatalf("warnings = %+v", item.Warnings)
	}
	if len(item.Hints) != 1 || item.Hints[0].Command != nil {
		t.Fatalf("needs-recovery hints must not carry argv: %+v", item.Hints)
	}
}

// TestStatusHealthyRunning 校验 full 探测的健康投影字段。
func TestStatusHealthyRunning(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("healthy")
	state, _ := h.running(name)
	item := mustStatus(t, h, &fakeProver{}, StatusInput{Session: stringPtr(name)})
	health, ok := item.Health.(status.RunningHealth)
	if !ok {
		t.Fatalf("health = %#v", item.Health)
	}
	if health.Status != "healthy" || health.ProbeScope != "full" {
		t.Fatalf("health = %+v", health)
	}
	if health.Version != seedVersion || health.Port != h.port || health.BindHost != session.BindHost {
		t.Fatalf("health = %+v", health)
	}
	if health.ObservedAt != seedNow || len(health.LanURLs) != 1 {
		t.Fatalf("health = %+v", health)
	}
	if len(item.Warnings) != 0 || len(item.Hints) != 0 {
		t.Fatalf("healthy running must not carry annotations: %+v %+v", item.Warnings, item.Hints)
	}
	durable, ok := item.Durable.(status.RunningDurable)
	if !ok || durable.Storage != state.Storage.LogicalStorage || durable.CurrentRun.Port != h.port {
		t.Fatalf("durable = %+v", item.Durable)
	}
}

// TestStatusProjectsActiveRound 覆盖 open Round 的 recording 投影与 warning/hint。
//
// `record stop` 尚未注册，因此 hint 只能是说明文字：给出不可执行的 argv 会让 Agent 反复调用一个
// 不存在的命令。
func TestStatusProjectsActiveRound(t *testing.T) {
	for _, phase := range []session.RoundPhase{
		session.RoundPhaseRegistering, session.RoundPhaseActive,
		session.RoundPhaseCompleting, session.RoundPhaseAborting,
	} {
		t.Run(string(phase), func(t *testing.T) {
			h := newHarness(t)
			name := h.sessionName("round")
			state := h.runningWithRound(name, phase)
			item := mustStatus(t, h, &fakeProver{}, StatusInput{Session: stringPtr(name)})
			durable, ok := item.Durable.(status.RunningDurable)
			if !ok {
				t.Fatalf("durable = %T", item.Durable)
			}
			if durable.Recording == nil {
				t.Fatalf("recording must not be null while a round is open")
			}
			if durable.Recording.RoundID != state.ActiveRound.RoundID ||
				durable.Recording.RecordName != state.ActiveRound.RecordName ||
				durable.Recording.Phase != string(phase) {
				t.Fatalf("recording = %+v", durable.Recording)
			}
			var warning *protocol.Warning
			for index := range item.Warnings {
				if item.Warnings[index].Code == CodeActiveRound {
					warning = &item.Warnings[index]
				}
			}
			if warning == nil {
				t.Fatalf("warnings = %+v, want %s", item.Warnings, CodeActiveRound)
			}
			if warning.Details["roundId"] != state.ActiveRound.RoundID ||
				warning.Details["recordName"] != state.ActiveRound.RecordName ||
				warning.Details["phase"] != string(phase) {
				t.Fatalf("warning details = %+v", warning.Details)
			}
			var hint *protocol.Hint
			for index := range item.Hints {
				if item.Hints[index].Code == CodeFinishRound {
					hint = &item.Hints[index]
				}
			}
			if hint == nil {
				t.Fatalf("hints = %+v, want %s", item.Hints, CodeFinishRound)
			}
			if hint.Command == nil || len(hint.Command.Argv) != 4 ||
				hint.Command.Argv[1] != "record" || hint.Command.Argv[2] != "stop" ||
				hint.Command.Argv[3] != state.ActiveRound.RecordName {
				t.Fatalf("hint command = %+v, want w2x record stop %s",
					hint.Command, state.ActiveRound.RecordName)
			}
			// text 与 JSON 描述同一批事实。
			rendered := status.RenderItem(item)
			if !strings.Contains(rendered, "Recording: "+state.ActiveRound.RecordName) {
				t.Fatalf("text must render the recording line:\n%s", rendered)
			}
			// JSON 形状：durable.recording 是对象，且只含三个 safe 字段。
			encoded, err := json.Marshal(item)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			var document map[string]any
			if err := json.Unmarshal(encoded, &document); err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}
			durableJSON := document["durable"].(map[string]any)
			recording, ok := durableJSON["recording"].(map[string]any)
			if !ok {
				t.Fatalf("durable.recording = %v", durableJSON["recording"])
			}
			if len(recording) != 3 || recording["roundId"] != state.ActiveRound.RoundID ||
				recording["recordName"] != state.ActiveRound.RecordName || recording["phase"] != string(phase) {
				t.Fatalf("recording json = %v", recording)
			}
		})
	}
}

// TestStatusWithoutActiveRoundKeepsRecordingNull 校验没有 open Round 时 `recording` 是 null。
func TestStatusWithoutActiveRoundKeepsRecordingNull(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("idle")
	h.running(name)
	item := mustStatus(t, h, &fakeProver{}, StatusInput{Session: stringPtr(name)})
	durable, ok := item.Durable.(status.RunningDurable)
	if !ok || durable.Recording != nil {
		t.Fatalf("durable = %+v", item.Durable)
	}
	encoded, err := json.Marshal(item)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(encoded), `"recording":null`) {
		t.Fatalf("recording must serialize as null: %s", encoded)
	}
	for _, warning := range item.Warnings {
		if warning.Code == CodeActiveRound {
			t.Fatalf("idle session must not carry %s: %+v", CodeActiveRound, warning)
		}
	}
}

// TestStatusDisabledPluginModeIsHealthy 校验 managed 私有 storage 的 disabled plugin 策略不误报漂移。
//
// `--no-global-plugins` 的会话在 plan 里带 sentinel，探测必须能重建这份计划（否则会 panic 或报 drift）。
func TestStatusDisabledPluginModeIsHealthy(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("disabled-plugins")
	state, _ := h.running(name)
	rewritten := *state
	rewritten.LaunchIntent.Plugins = session.PluginPlan{
		Mode: session.PluginModeDisabled, Requested: []session.RequestedPlugin{},
	}
	h.writeState(&rewritten)
	item := mustStatus(t, h, &fakeProver{}, StatusInput{Session: stringPtr(name)})
	if status.HealthStatus(item.Health) != "healthy" {
		t.Fatalf("health = %#v", item.Health)
	}
}

// TestStatusUnreachable 校验 control 不可达的投影与重查建议。
func TestStatusUnreachable(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("unreachable")
	state, _ := h.running(name)
	prover := &fakeProver{prove: func(context.Context, plan.Plan, *control.Client) (proc.Ownership, *proc.ProofFailure) {
		return proc.Ownership{}, &proc.ProofFailure{Reason: "API_SERVER_INFO_UNAVAILABLE"}
	}}
	item := mustStatus(t, h, prover, StatusInput{Session: stringPtr(name)})
	if status.HealthStatus(item.Health) != "unreachable" {
		t.Fatalf("health = %#v", item.Health)
	}
	if len(item.Warnings) != 1 || item.Warnings[0].Code != CodeControlUnreachable {
		t.Fatalf("warnings = %+v", item.Warnings)
	}
	if len(item.Hints) != 1 || item.Hints[0].Code != CodeRetryStatus {
		t.Fatalf("hints = %+v", item.Hints)
	}
	assertArgv(t, item.Hints[0], []string{"session", "status", state.ID})
}

// TestStatusProbeTimeout 校验探测预算到期的投影。
func TestStatusProbeTimeout(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("timeout")
	h.running(name)
	prover := &fakeProver{prove: func(ctx context.Context, _ plan.Plan, _ *control.Client) (proc.Ownership, *proc.ProofFailure) {
		<-ctx.Done()
		return proc.Ownership{}, &proc.ProofFailure{Reason: "API_SERVER_INFO_UNAVAILABLE"}
	}}
	useCase := h.useCaseWithLimits(prover, Limits{
		StatusProbe:          20 * time.Millisecond,
		ListItemProbe:        20 * time.Millisecond,
		ListTotalProbe:       50 * time.Millisecond,
		ListProbeConcurrency: 2,
	})
	result, err := useCase.Status(context.Background(), StatusInput{Session: stringPtr(name)})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if status.HealthStatus(result.Data.Health) != "timeout" {
		t.Fatalf("health = %#v", result.Data.Health)
	}
	if len(result.Data.Warnings) != 1 || result.Data.Warnings[0].Code != CodeProbeTimeout {
		t.Fatalf("warnings = %+v", result.Data.Warnings)
	}
}

// TestStatusIdentityMismatch 校验身份不匹配的分类与无 argv。
func TestStatusIdentityMismatch(t *testing.T) {
	cases := []struct {
		reason string
		want   string
	}{
		{"API_IDENTITY_MISMATCH", "nonce-mismatch"},
		{"API_PORT_MISMATCH", "port"},
		{"API_STORAGE_MISMATCH", "storage"},
		{"API_PID_IDENTITY_CHANGED", "api-pid"},
	}
	for _, testCase := range cases {
		t.Run(testCase.reason, func(t *testing.T) {
			h := newHarness(t)
			name := h.sessionName("identity")
			h.running(name)
			prover := &fakeProver{prove: func(context.Context, plan.Plan, *control.Client) (proc.Ownership, *proc.ProofFailure) {
				return proc.Ownership{}, &proc.ProofFailure{Reason: testCase.reason}
			}}
			item := mustStatus(t, h, prover, StatusInput{Session: stringPtr(name)})
			health, ok := item.Health.(status.IdentityMismatchHealth)
			if !ok || health.Reason != testCase.want {
				t.Fatalf("health = %#v", item.Health)
			}
			if len(item.Warnings) != 1 || item.Warnings[0].Code != CodeIdentityMismatch {
				t.Fatalf("warnings = %+v", item.Warnings)
			}
			if len(item.Hints) != 0 {
				t.Fatalf("identity mismatch must not suggest argv: %+v", item.Hints)
			}
		})
	}
}

// TestStatusMetadataDrift 校验 Starting metadata 漂移的 reason 映射。
func TestStatusMetadataDrift(t *testing.T) {
	cases := map[string]string{
		"METADATA_MISSING":          "missing",
		"METADATA_UNSAFE":           "unsafe",
		"METADATA_MAIN_MISMATCH":    "options",
		"METADATA_STORAGE_MISMATCH": "storage",
		"METADATA_PID_NOT_API_PID":  "pid",
	}
	for reason, want := range cases {
		t.Run(reason, func(t *testing.T) {
			h := newHarness(t)
			name := h.sessionName("metadata")
			h.running(name)
			prover := &fakeProver{prove: func(context.Context, plan.Plan, *control.Client) (proc.Ownership, *proc.ProofFailure) {
				return proc.Ownership{}, &proc.ProofFailure{Reason: reason}
			}}
			item := mustStatus(t, h, prover, StatusInput{Session: stringPtr(name)})
			drifts := status.DriftsOf(item.Health)
			if len(drifts) != 1 || drifts[0].Code != status.DriftStartingMetadataMismatch || drifts[0].Reason != want {
				t.Fatalf("drifts = %+v", drifts)
			}
			if len(item.Warnings) != 1 || item.Warnings[0].Code != CodeDriftDetected {
				t.Fatalf("warnings = %+v", item.Warnings)
			}
			// metadata 漂移不是“重启就能重建”的能力事实，因此不给可执行恢复命令。
			if len(item.Hints) != 0 {
				t.Fatalf("metadata drift must not suggest argv: %+v", item.Hints)
			}
		})
	}
}

// TestStatusCapabilityDriftOffersRestart 校验能力漂移提供 stop/start 两条 argv。
func TestStatusCapabilityDriftOffersRestart(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("drift")
	state, _ := h.running(name)
	h.facts.setCapabilities(map[string]any{"interceptHttpsConnects": false})
	item := mustStatus(t, h, &fakeProver{}, StatusInput{Session: stringPtr(name)})
	drifts := status.DriftsOf(item.Health)
	if len(drifts) != 1 || drifts[0].Code != status.DriftHTTPSCaptureDisabled {
		t.Fatalf("drifts = %+v", drifts)
	}
	if len(item.Warnings) != 1 || item.Warnings[0].Code != CodeDriftDetected {
		t.Fatalf("warnings = %+v", item.Warnings)
	}
	if len(item.Hints) != 2 {
		t.Fatalf("hints = %+v", item.Hints)
	}
	assertArgv(t, item.Hints[0], []string{"session", "stop", state.ID})
	assertArgv(t, item.Hints[1], []string{"session", "start", state.ID})
}

// TestStatusLanDrift 校验 LAN 地址变化只报漂移，不给重启建议。
func TestStatusLanDrift(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("lan")
	h.running(name)
	h.setLanURLs([]string{"http://192.0.2.99:1"})
	item := mustStatus(t, h, &fakeProver{}, StatusInput{Session: stringPtr(name)})
	drifts := status.DriftsOf(item.Health)
	if len(drifts) != 1 || drifts[0].Code != status.DriftLanURLsChanged {
		t.Fatalf("drifts = %+v", drifts)
	}
	if len(item.Hints) != 0 {
		t.Fatalf("LAN drift must not suggest restart: %+v", item.Hints)
	}
}

// TestStatusControlAPIIncompatible 校验非 2xx capability 响应。
func TestStatusControlAPIIncompatible(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("incompatible")
	h.running(name)
	h.facts.setFailGetData(true)
	item := mustStatus(t, h, &fakeProver{}, StatusInput{Session: stringPtr(name)})
	drifts := status.DriftsOf(item.Health)
	if len(drifts) != 1 || drifts[0].Code != status.DriftControlAPIIncompatible || drifts[0].ReasonCode == "" {
		t.Fatalf("drifts = %+v", drifts)
	}
}

// TestStatusPlanRebuildFailureIsDrift 校验不可信 durable 路径不猜测实例状态。
func TestStatusPlanRebuildFailureIsDrift(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("tampered")
	state, _ := h.running(name)
	// 把 metadataFile 改成与 plan 派生结果不一致的路径：schema 合法但无法重建同一实例的计划。
	broken := *state
	broken.CurrentRun.MetadataFile = "/tmp/not-the-plan/metadata.json"
	h.writeState(&broken)
	item := mustStatus(t, h, &fakeProver{}, StatusInput{Session: stringPtr(name)})
	drifts := status.DriftsOf(item.Health)
	if len(drifts) != 1 || drifts[0].Code != status.DriftStartingMetadataMismatch || drifts[0].Reason != "unsafe" {
		t.Fatalf("drifts = %+v", drifts)
	}
}

// TestStatusTargetResolution 校验 positional > W2X_SESSION > attachment 与不回退语义。
func TestStatusTargetResolution(t *testing.T) {
	h := newHarness(t)
	positionalName := h.sessionName("positional")
	positionalState, _ := h.running(positionalName)
	envName := h.sessionName("environment")
	envState, _ := h.running(envName)

	// 环境变量单独可用。
	useCase := h.useCaseWithEnv(&fakeProver{}, func(name string) (string, bool) {
		if name == session.EnvSession {
			return envName, true
		}
		return "", false
	})
	result, err := useCase.Status(context.Background(), StatusInput{})
	if err != nil || result.Data.Session.ID != envState.ID {
		t.Fatalf("env target: %+v %v", result, err)
	}
	// 显式 positional 优先于环境变量。
	result, err = useCase.Status(context.Background(), StatusInput{Session: stringPtr(positionalName)})
	if err != nil || result.Data.Session.ID != positionalState.ID {
		t.Fatalf("positional target: %+v %v", result, err)
	}
	// 非法环境变量不回退到 attachment，也不忽略。
	badEnv := h.useCaseWithEnv(&fakeProver{}, func(name string) (string, bool) {
		if name == session.EnvSession {
			return "Not A Selector", true
		}
		return "", false
	})
	_, err = badEnv.Status(context.Background(), StatusInput{})
	if code := requireCode(t, err); code != session.CodeSelectorInvalid {
		t.Fatalf("code = %s", code)
	}
	// 没有目标来源。
	plain := h.useCase(&fakeProver{})
	_, err = plain.Status(context.Background(), StatusInput{})
	if code := requireCode(t, err); code != session.CodeTargetRequired {
		t.Fatalf("code = %s", code)
	}
}

// TestStatusWorkspaceAttachmentResolution 校验最近绑定可以解析目标，且不一致时报损坏。
func TestStatusWorkspaceAttachmentResolution(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("attached")
	bindingID := h.newUUID()
	workspace := "/tmp/w2x-workspace"
	state, _ := h.running(name, session.Attachment{
		BindingID:     bindingID,
		WorkspacePath: workspace,
		WorkspaceHash: "d1946ac92492d2347c6235b4d2611184b1946ac92492d2347c6235b4d2611184",
		AttachedAt:    seedNow,
	})
	binding := &session.WorkspaceAttachment{
		BindingID:     bindingID,
		SessionID:     state.ID,
		SessionName:   name,
		WorkspacePath: workspace,
		WorkspaceHash: "d1946ac92492d2347c6235b4d2611184b1946ac92492d2347c6235b4d2611184",
		AttachedAt:    seedNow,
	}
	useCase := h.useCaseWithWorkspaces(&fakeProver{}, fakeWorkspaces{attachment: binding})
	result, err := useCase.Status(context.Background(), StatusInput{})
	if err != nil || result.Data.Session.ID != state.ID {
		t.Fatalf("workspace target: %+v %v", result, err)
	}
	broken := *binding
	broken.WorkspacePath = "/tmp/other"
	useCase = h.useCaseWithWorkspaces(&fakeProver{}, fakeWorkspaces{attachment: &broken})
	_, err = useCase.Status(context.Background(), StatusInput{})
	if code := requireCode(t, err); code != session.CodeWorkspaceBindingCorrupt {
		t.Fatalf("code = %s", code)
	}
}

// TestStatusKillReceiptBranches 校验 UUID 命中 kill 回执时的稳定错误。
func TestStatusKillReceiptBranches(t *testing.T) {
	h := newHarness(t)
	missing := "70000000-0000-4000-8000-000000000999"
	cases := []struct {
		receipt *session.KillReceipt
		code    string
	}{
		{&session.KillReceipt{Phase: session.KillReceiptCompleted, NameMappingFinalized: true}, session.CodeAlreadyKilled},
		{&session.KillReceipt{Phase: session.KillReceiptCommittedKilling}, session.CodeKillInProgress},
		{nil, session.CodeNotFound},
	}
	for _, testCase := range cases {
		useCase := h.useCaseWithReceipts(&fakeProver{}, fakeReceipts{receipt: testCase.receipt})
		_, err := useCase.Status(context.Background(), StatusInput{Session: stringPtr(missing)})
		if code := requireCode(t, err); code != testCase.code {
			t.Fatalf("receipt %+v: code = %s", testCase.receipt, code)
		}
	}
}

// TestStatusStateChangedDuringQuery 校验探测期间 generation 变化时重试一次并保留 warning。
func TestStatusStateChangedDuringQuery(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("changed")
	state, _ := h.running(name)
	rewritten := *state
	rewritten.Revision++
	prover := &fakeProver{prove: func(_ context.Context, p plan.Plan, _ *control.Client) (proc.Ownership, *proc.ProofFailure) {
		// 第一次探测后把 state 推进一个 revision：重试一次即可重新绑定到新 generation。
		if state.Revision == rewritten.Revision-1 {
			h.writeState(&rewritten)
		}
		return healthyOwnership(p), nil
	}}
	item := mustStatus(t, h, prover, StatusInput{Session: stringPtr(name)})
	if status.HealthStatus(item.Health) != "healthy" {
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
	if prover.callCount() != 2 {
		t.Fatalf("probe calls = %d, want one retry", prover.callCount())
	}
}

// TestStatusStateDeletedDuringQuery 校验探测期间 state 消失时报 SESSION_NOT_FOUND。
func TestStatusStateDeletedDuringQuery(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("deleted")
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
	_, err = h.useCase(prover).Status(context.Background(), StatusInput{Session: stringPtr(name)})
	if code := requireCode(t, err); code != session.CodeNotFound {
		t.Fatalf("code = %s", code)
	}
}

// TestStatusIsReadOnly 校验查询前后 state 字节不变且没有创建锁目录。
func TestStatusIsReadOnly(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("readonly")
	state, _ := h.running(name)
	statePath, err := h.repo.StatePath(state.ID)
	if err != nil {
		t.Fatalf("StatePath: %v", err)
	}
	before := fileBytes(t, statePath)
	namePath := h.paths.NamesRoot() + "/" + name + ".json"
	nameBefore := fileBytes(t, namePath)

	mustStatus(t, h, &fakeProver{}, StatusInput{Session: stringPtr(name)})

	if after := fileBytes(t, statePath); string(after) != string(before) {
		t.Fatalf("state file changed during status")
	}
	if after := fileBytes(t, namePath); string(after) != string(nameBefore) {
		t.Fatalf("name record changed during status")
	}
	if _, err := h.repo.ListStates(); err != nil {
		t.Fatalf("ListStates: %v", err)
	}
	if present := lockArtifactsPresent(t, h.paths.LocksRoot()); present {
		t.Fatalf("status must not create lock directories")
	}
}

// TestStatusCancelledProbe 校验父 context 取消时命令取消，而不是发布过期 health。
func TestStatusCancelledProbe(t *testing.T) {
	h := newHarness(t)
	name := h.sessionName("cancelled")
	h.running(name)
	prover := &fakeProver{prove: func(ctx context.Context, _ plan.Plan, _ *control.Client) (proc.Ownership, *proc.ProofFailure) {
		<-ctx.Done()
		return proc.Ownership{}, &proc.ProofFailure{Reason: "API_SERVER_INFO_UNAVAILABLE"}
	}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	useCase := h.useCaseWithLimits(prover, Limits{StatusProbe: time.Second})
	_, err := useCase.Status(ctx, StatusInput{Session: stringPtr(name)})
	if code := requireCode(t, err); code != protocol.CodeCancelled {
		t.Fatalf("code = %s", code)
	}
}

// mustStatus 执行一次 status 并要求成功。
func mustStatus(t *testing.T, h *harness, prover OwnershipProver, input StatusInput) status.Item {
	t.Helper()
	useCase := h.useCase(prover)
	result, err := useCase.Status(context.Background(), input)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	return result.Data
}

// requireCode 断言错误码并返回它。
func requireCode(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		t.Fatalf("expected an error")
	}
	return protocol.FromError(err).Code
}

// assertArgv 断言 hint 的可执行 argv。
func assertArgv(t *testing.T, hint protocol.Hint, rest []string) {
	t.Helper()
	if hint.Command == nil {
		t.Fatalf("hint %s has no argv", hint.Code)
	}
	want := append([]string{"w2x"}, rest...)
	got := hint.Command.Argv
	if len(got) != len(want) {
		t.Fatalf("argv = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("argv = %v, want %v", got, want)
		}
	}
}

// fakeWorkspaces 是固定的最近 attachment 端口。
type fakeWorkspaces struct{ attachment *session.WorkspaceAttachment }

// NearestAttachment 返回配置的绑定。
func (f fakeWorkspaces) NearestAttachment() (*session.WorkspaceAttachment, error) {
	return f.attachment, nil
}

// fakeReceipts 是固定的 kill 回执端口。
type fakeReceipts struct{ receipt *session.KillReceipt }

// ReadReceipt 返回配置的回执。
func (f fakeReceipts) ReadReceipt(string) (*session.KillReceipt, error) { return f.receipt, nil }
