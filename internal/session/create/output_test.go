package create

import (
	"encoding/json"
	"strings"
	"testing"

	"w2x/internal/session"
)

// TestProjectJSONShape 校验公开 DTO 的字段顺序与 null/空数组形状。
func TestProjectJSONShape(t *testing.T) {
	h := newHarness(t)
	result, err := h.run(Input{Name: "shape", GlobalPlugins: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	data := Project(result)
	encoded, err := json.Marshal(data)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	document := string(encoded)

	// 顶层字段顺序：changed、recovered、previousLifecycle、session。
	assertOrder(t, document, `"changed"`, `"recovered"`, `"previousLifecycle"`, `"session"`)
	// durable 字段顺序与 v2 形状一致：`recording` 在 `currentRun` 之后、`creationCommit` 之前
	// （ADR 0017 R22 在 dataVersion 2 内就地加入该字段）。
	assertOrder(t, document,
		`"revision"`, `"statePath"`, `"launchIntent"`, `"attachments"`, `"storage"`,
		`"currentRun"`, `"recording"`, `"creationCommit"`)
	// 刚创建的 Session 没有 open Round，因此 recording 必须是 null 而不是空对象。
	if !strings.Contains(document, `"recording":null`) {
		t.Fatalf("recording must be null on a fresh create: %s", document)
	}
	// currentRun 字段顺序。
	assertOrder(t, document, `"bindHost"`, `"port"`, `"whistleVersion"`, `"lanUrls"`, `"startedAt"`)
	// creationCommit 与 previousLifecycle 为 null；成功的 new 已经写入一条 attachment。
	if !strings.Contains(document, `"previousLifecycle":null`) {
		t.Fatalf("previousLifecycle must be null on a fresh create: %s", document)
	}
	if !strings.Contains(document, `"creationCommit":null`) {
		t.Fatalf("creationCommit must be null: %s", document)
	}
	if !strings.Contains(document, `"count":1`) || strings.Contains(document, `"workspaces":[]`) {
		t.Fatalf("workspaces must contain the auto-attached workspace: %s", document)
	}
	if !strings.Contains(document, `"status":"verified"`) {
		t.Fatalf("attachments status = %s", document)
	}
	if !strings.Contains(document, `"lifecycle":"running"`) {
		t.Fatalf("lifecycle = %s", document)
	}
}

// TestProjectPreviousLifecycle 校验收敛旧创建时 previousLifecycle 是字符串。
func TestProjectPreviousLifecycle(t *testing.T) {
	h := newHarness(t, 18080)
	digest := seededDigest(t, "prev")
	sessionID, _ := seedCreatingRecord(t, h, "prev", digest)
	seedCandidate(t, h, sessionID, "prev", digest, session.CandidateStagePlanned, false)
	result, err := h.run(Input{Name: "prev", GlobalPlugins: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	encoded, err := json.Marshal(Project(result))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(encoded), `"previousLifecycle":"creating"`) {
		t.Fatalf("previousLifecycle = %s", encoded)
	}
	if !strings.Contains(string(encoded), `"recovered":true`) {
		t.Fatalf("recovered = %s", encoded)
	}
}

// TestRenderTextIncludesRequiredFacts 校验 text 输出覆盖 §7.3 要求的事实。
func TestRenderTextIncludesRequiredFacts(t *testing.T) {
	h := newHarness(t)
	result, err := h.run(Input{Name: "text-mode", GlobalPlugins: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	data := Project(result)
	text := RenderText(data)
	for _, expected := range []string{
		"Session: text-mode (" + result.State.ID + ")",
		"Lifecycle: running",
		"Whistle: 2.10.9 (https capture: enabled)",
		"Storage: " + result.State.Storage.LogicalStorage,
		"Local control: http://127.0.0.1:",
		"Request cache: 3000 (default)",
		"Plugins: default (0 requested)",
		"State: " + result.StatePath,
		"LAN proxy URLs:",
		"  http://192.0.2.10:",
	} {
		if !strings.Contains(text, expected) {
			t.Fatalf("text is missing %q:\n%s", expected, text)
		}
	}
	if strings.Contains(text, "\t") {
		t.Fatalf("text must stay line oriented:\n%s", text)
	}
}

// TestHintsAvoidUnimplementedCommands 校验 hints 不带尚未注册的命令引用。
func TestHintsAvoidUnimplementedCommands(t *testing.T) {
	for _, hint := range Hints(Data{}) {
		if hint.Command != nil {
			t.Fatalf("hint %s must not carry an executable command yet: %+v", hint.Code, hint.Command)
		}
		if strings.Contains(hint.Message, "session status") || strings.Contains(hint.Message, "session attach") {
			t.Fatalf("hint %s references an unimplemented command: %s", hint.Code, hint.Message)
		}
	}
}

// assertOrder 断言若干子串按给定顺序出现。
func assertOrder(t *testing.T, document string, needles ...string) {
	t.Helper()
	offset := 0
	for _, needle := range needles {
		index := strings.Index(document[offset:], needle)
		if index < 0 {
			t.Fatalf("%q must appear after offset %d in %s", needle, offset, document)
		}
		offset += index + len(needle)
	}
}
