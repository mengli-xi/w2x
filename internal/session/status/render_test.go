package status

import (
	"strings"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/session"
)

// testMeta 构造最小身份；投影不需要通过完整 schema 校验，但字段要能渲染。
func testMeta(name string) *session.Meta {
	return &session.Meta{
		SchemaVersion:       session.StateSchemaVersion,
		Revision:            3,
		ID:                  "550e8400-e29b-41d4-a716-446655440000",
		Name:                name,
		Kind:                session.KindManaged,
		CreationOperationID: "650e8400-e29b-41d4-a716-446655440000",
		LaunchIntent: session.LaunchIntent{
			RequestCache: session.RequestCacheSetting{Size: 3000, Source: session.SourceDefault},
			Plugins:      session.PluginPlan{Mode: session.PluginModeDefault, Requested: []session.RequestedPlugin{}},
		},
		Attachments: []session.Attachment{},
		CreatedAt:   "2026-11-20T10:00:00.000Z",
		UpdatedAt:   "2026-11-20T10:00:00.000Z",
	}
}

// TestRenderItemCoversEveryLifecycle 校验每个 lifecycle 都能渲染身份行与注解。
func TestRenderItemCoversEveryLifecycle(t *testing.T) {
	meta := testMeta("demo")
	warnings := []protocol.Warning{{Code: "DEMO_WARNING", Message: "watch out"}}
	hints := []protocol.Hint{{Code: "DEMO_HINT", Kind: protocol.HintNextStep, Message: "do next"}}
	items := map[string]Item{
		"creating": FromCreating(&session.CreatingState{
			Meta: *meta, Status: session.StatusCreating, Stage: session.StageReserved,
		}, "/tmp/state.json", warnings, hints),
		"starting": FromStarting(&session.StartingState{
			Meta: *meta, Status: session.StatusStarting,
			Storage:   session.ManagedStorage{LogicalStorage: "w2x-go1-x"},
			Operation: session.StartOperation{Kind: "start", OperationID: "op", Stage: session.StageCandidatePlanned},
			Candidate: session.CandidateAttempt{Plan: session.CandidatePlan{Port: 8899}},
		}, "/tmp/state.json", warnings, hints),
		"stopping": FromStopping(&session.StoppingState{
			Meta: *meta, Status: session.StatusStopping,
			Storage: session.ManagedStorage{LogicalStorage: "w2x-go1-x"},
			Operation: session.StopOperation{
				Kind: "stop", OperationID: "op", Stage: session.StopProofVerified,
				TargetRun: session.CurrentRun{Proxy: session.ProxyAddress{Port: 8899}},
			},
		}, "/tmp/state.json", warnings, hints),
		"killing": FromKilling(&session.KillingState{
			Meta: *meta, Status: session.StatusKilling,
			Operation: session.KillOperation{
				Kind: "kill", OperationID: "op", Stage: session.KillCommitted,
				Target: session.KillingTarget{Kind: session.KillTargetUnallocated},
			},
		}, "/tmp/state.json", warnings, hints),
		"needs-recovery": FromRecovering(&session.RecoveringNewState{
			Meta: *meta, Status: session.StatusNeedsRecovery, Origin: session.RecoveryOriginNew,
			Stage: session.StageReserved,
		}, "/tmp/state.json", warnings, hints),
	}
	for lifecycle, item := range items {
		text := RenderItem(item)
		if !strings.Contains(text, "Lifecycle: "+lifecycle) {
			t.Fatalf("%s text missing lifecycle:\n%s", lifecycle, text)
		}
		if !strings.Contains(text, "Warning [DEMO_WARNING]: watch out") ||
			!strings.Contains(text, "Hint [DEMO_HINT]: do next") {
			t.Fatalf("%s text missing annotations:\n%s", lifecycle, text)
		}
	}
}

// TestRenderRunningHealthVariants 校验 running 的健康变体各有可读输出。
func TestRenderRunningHealthVariants(t *testing.T) {
	meta := testMeta("demo")
	run := session.CurrentRun{
		Storage:        session.ManagedStorage{LogicalStorage: "w2x-go1-x"},
		WhistleVersion: "2.10.9",
		Proxy: session.ProxyAddress{
			BindHost: session.BindHost, Port: 8899,
			LanURLs: []string{"http://192.0.2.10:8899"}, ObservedAt: "2026-11-20T10:00:00.000Z",
		},
	}
	state := &session.RunningState{Meta: *meta, Status: session.StatusRunning, Storage: run.Storage, CurrentRun: run}
	cases := map[string]any{
		"healthy": HealthyRunning("2026-11-20T10:00:01.000Z", "2.10.9", session.BindHost, 8899,
			[]string{"http://192.0.2.10:8899"}),
		"drifted": DriftedHealth{
			Status: "drifted", ProbeScope: "full", ObservedAt: "2026-11-20T10:00:01.000Z",
			Version: "2.10.9", BindHost: session.BindHost, Port: 8899,
			LanURLs: []string{"http://192.0.2.10:8899"},
			Drifts:  []Drift{{Code: DriftPluginPolicyMismatch, Reason: "missing", Plugin: "script"}},
		},
		"unreachable": UnreachableHealth{Status: "unreachable", ProbeScope: "summary", ObservedAt: "t"},
		"timeout":     TimeoutHealth{Status: "timeout", ProbeScope: "summary", ObservedAt: "t"},
		"identity-mismatch": IdentityMismatchHealth{
			Status: "identity-mismatch", ProbeScope: "full", ObservedAt: "t", Reason: "nonce-mismatch",
		},
	}
	for want, health := range cases {
		text := RenderItem(FromRunningHealth(state, "/tmp/state.json", health, nil, nil))
		if !strings.Contains(text, "Health: "+want) {
			t.Fatalf("%s render:\n%s", want, text)
		}
	}
	drifted := RenderItem(FromRunningHealth(state, "/tmp/state.json", cases["drifted"], nil, nil))
	if !strings.Contains(drifted, "Drift: PLUGIN_POLICY_MISMATCH missing script") {
		t.Fatalf("drift render:\n%s", drifted)
	}
}

// TestRenderErrorItem 校验错误条目不猜 lifecycle。
func TestRenderErrorItem(t *testing.T) {
	item := NewErrorItem("id-1", "broken", protocol.NewError(protocol.CategoryOperational,
		session.CodeStateSchemaInvalid, "Session state schema is invalid", nil))
	text := RenderErrorItem(item)
	if !strings.Contains(text, "Unreadable: SESSION_STATE_SCHEMA_INVALID") {
		t.Fatalf("render:\n%s", text)
	}
	listItem := ListItem{Failure: &item}
	if listItem.Data() == nil || listItem.Text() == "" {
		t.Fatal("list item must expose data and text")
	}
	if lifecycle := listItem.LifecycleOf(); lifecycle != "" {
		t.Fatalf("unreadable item must not report lifecycle %q", lifecycle)
	}
}

// TestAttachmentsProjectionCaps 校验 attachment 数量超限时只返回数量。
func TestAttachmentsProjectionCaps(t *testing.T) {
	meta := testMeta("demo")
	for index := 0; index < session.MaxAttachments; index++ {
		meta.Attachments = append(meta.Attachments, session.Attachment{
			BindingID:     "750e8400-e29b-41d4-a716-44665544000" + string(rune('0'+index%10)),
			WorkspacePath: "/tmp/workspace-" + string(rune('a'+index)),
			WorkspaceHash: "a1946ac92492d2347c6235b4d2611184b1946ac92492d2347c6235b4d2611184",
			AttachedAt:    "2026-11-20T10:00:00.000Z",
		})
	}
	verified, ok := AttachmentsFromMeta(meta).(Attachments)
	if !ok || verified.Count != session.MaxAttachments || len(verified.Workspaces) != session.MaxAttachments {
		t.Fatalf("verified projection = %#v", AttachmentsFromMeta(meta))
	}
	meta.Attachments = append(meta.Attachments, session.Attachment{
		BindingID: "850e8400-e29b-41d4-a716-446655440000", WorkspacePath: "/tmp/workspace-z",
		WorkspaceHash: "b1946ac92492d2347c6235b4d2611184b1946ac92492d2347c6235b4d2611184",
		AttachedAt:    "2026-11-20T10:00:00.000Z",
	})
	limited, ok := AttachmentsFromMeta(meta).(AttachmentsLimitExceeded)
	if !ok || limited.Status != "limit-exceeded" || limited.Count != session.MaxAttachments+1 {
		t.Fatalf("limit projection = %#v", AttachmentsFromMeta(meta))
	}
}

// TestNormalizeDriftsOrdersAndDeduplicates 校验 drift 输出顺序稳定且去重。
func TestNormalizeDriftsOrdersAndDeduplicates(t *testing.T) {
	drifts := NormalizeDrifts([]Drift{
		{Code: DriftLanURLsChanged},
		{Code: DriftHTTPSCaptureDisabled},
		{Code: DriftHTTPSCaptureDisabled},
		{Code: DriftBindHostChanged},
		{Code: DriftPluginPolicyMismatch, Reason: "missing"},
		{Code: DriftPluginPolicyMismatch, Reason: "disabled"},
	})
	want := []string{
		DriftBindHostChanged,
		DriftHTTPSCaptureDisabled,
		DriftPluginPolicyMismatch,
		DriftPluginPolicyMismatch,
		DriftLanURLsChanged,
	}
	if len(drifts) != len(want) {
		t.Fatalf("drifts = %+v", drifts)
	}
	for index, code := range want {
		if drifts[index].Code != code {
			t.Fatalf("drifts[%d] = %s, want %s", index, drifts[index].Code, code)
		}
	}
}

// TestLanURLsEqualSet 校验 LAN 比较忽略顺序。
func TestLanURLsEqualSet(t *testing.T) {
	if !LanURLsEqualSet([]string{"a", "b"}, []string{"b", "a"}) {
		t.Fatal("order must not matter")
	}
	if LanURLsEqualSet([]string{"a"}, []string{"a", "b"}) {
		t.Fatal("extra address must be a difference")
	}
}
