package profile_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/cli"
	profilecmd "w2x/internal/commands/profile"
	rulescmd "w2x/internal/commands/rules"
	valuescmd "w2x/internal/commands/values"
	"w2x/internal/process"
	"w2x/internal/profile"
	"w2x/internal/profile/discovery"
	"w2x/internal/protocol"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

type identity struct{}

func (identity) Observe(int) process.Observation {
	return process.Live("linux-proc-v1:eae98c4a-4cbc-4f76-8b97-8a9fe41777d5:42", process.PrecisionTick)
}
func (identity) Compare(expected string, o process.Observation) process.Comparison {
	return process.New(process.Options{Platform: "linux"}).Compare(expected, o)
}

type exporter struct {
	content profile.Content
	calls   int
	err     error
}

func (e *exporter) ExportSessionProfile(context.Context) (profile.Content, []protocol.Warning, error) {
	e.calls++
	return e.content, nil, e.err
}

type diagnostics struct{ calls int }

func (d *diagnostics) Begin(cli.DiagnosticRequest) func(cli.DiagnosticOutcome) { d.calls++; return nil }

type harness struct {
	s               *profile.Store
	spec            cli.Spec
	source          *exporter
	diag            *diagnostics
	sessionResolves int
	sessionEnvReads int
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{source: &exporter{content: profile.Empty()}, diag: &diagnostics{}}
	s, err := profile.New(context.Background(), t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	paths, err := storage.NewPaths(s.Dirs.Home)
	if err != nil {
		t.Fatal(err)
	}
	s.Locks, err = lock.New(lock.Options{Paths: paths, Identity: identity{}})
	if err != nil {
		t.Fatal(err)
	}
	h.s = s
	resolve := func(context.Context) (*profile.Store, error) { return h.s, nil }
	rd := rulescmd.Deps{Profile: resolve, Resolve: func(context.Context) (rulescmd.Runner, error) {
		h.sessionResolves++
		return nil, protocol.NewError(protocol.CategoryInternal, "UNEXPECTED_SESSION", "Session resolved", nil)
	}}
	vd := valuescmd.Deps{Profile: resolve, Resolve: func(context.Context) (valuescmd.Runner, error) {
		h.sessionResolves++
		return nil, protocol.NewError(protocol.CategoryInternal, "UNEXPECTED_SESSION", "Session resolved", nil)
	}}
	pd := profilecmd.Deps{Store: resolve, Export: func(context.Context) (profilecmd.Exporter, error) { return h.source, nil }}
	modules := append(rulescmd.Modules(rd), valuescmd.Modules(vd)...)
	modules = append(modules, profilecmd.Modules(pd)...)
	h.spec = cli.Spec{Modules: modules, Groups: []cli.Group{rulescmd.Group(), valuescmd.Group(), profilecmd.Group()}, Diagnostics: h.diag}
	return h
}
func (h *harness) run(t *testing.T, want int, args ...string) map[string]any {
	t.Helper()
	var out, stderr bytes.Buffer
	exit := cli.Run(context.Background(), cli.Env{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &stderr, LookupEnv: func(key string) (string, bool) {
		if key == "W2X_SESSION" {
			h.sessionEnvReads++
			return "deliberately-invalid-session", true
		}
		return "", false
	}}, args, h.spec)
	if exit != want {
		t.Fatalf("%v exit=%d stdout=%s stderr=%s", args, exit, out.String(), stderr.String())
	}
	raw := out.Bytes()
	if want != 0 {
		raw = stderr.Bytes()
	}
	var envelope map[string]any
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("%v: %s %v", args, raw, err)
	}
	return envelope
}
func data(t *testing.T, e map[string]any) map[string]any {
	t.Helper()
	d, ok := e["data"].(map[string]any)
	if !ok {
		t.Fatalf("missing object data: %v", e)
	}
	return d
}
func errorCode(t *testing.T, e map[string]any, want string) {
	t.Helper()
	err, ok := e["error"].(map[string]any)
	if !ok || err["code"] != want {
		t.Fatalf("want %s: %v", want, e)
	}
}
func assertProfileScope(t *testing.T, d map[string]any) {
	t.Helper()
	if d["scope"] != "profile" || d["profile"] != "global/default" || d["path"] == "" || len(d["digest"].(string)) != 64 {
		t.Fatalf("profile scope: %v", d)
	}
	for _, key := range []string{"revision", "layer", "updatedAt"} {
		if _, ok := d[key]; ok {
			t.Fatalf("leaked %s: %v", key, d)
		}
	}
}

func TestProfileCommandsAndSessionFreeEditing(t *testing.T) {
	h := newHarness(t)
	h.run(t, 0, "profile", "create", "global/default")
	added := data(t, h.run(t, 0, "rules", "add", "z", "z", "--profile", "global/default", "--priority", "700"))
	assertProfileScope(t, added)
	h.run(t, 0, "rules", "add", "a", "a", "--profile", "global/default")
	updated := data(t, h.run(t, 0, "rules", "update", "z", "z", "--profile", "global/default"))
	if updated["changed"] != false {
		t.Fatal(updated)
	}
	shown := data(t, h.run(t, 0, "rules", "show", "z", "--profile", "global/default"))
	assertProfileScope(t, shown)
	if shown["priority"] != float64(700) {
		t.Fatal(shown)
	}
	listed := h.run(t, 0, "rules", "list", "--profile", "global/default")
	items := listed["data"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["name"] != "z" {
		t.Fatal(listed)
	}
	assertProfileScope(t, items[0].(map[string]any))
	h.run(t, 0, "values", "add", "flags", "a\r\nb", "--profile", "global/default")
	v := data(t, h.run(t, 0, "values", "show", "flags", "--profile", "global/default"))
	assertProfileScope(t, v)
	if v["value"] != "a\nb" || v["valueDigest"] == v["digest"] || v["reference"] != "{w2x:session:flags}" {
		t.Fatal(v)
	}
	vl := h.run(t, 0, "values", "list", "--profile", "global/default")
	summary := vl["data"].([]any)[0].(map[string]any)
	assertProfileScope(t, summary)
	if _, ok := summary["value"]; ok {
		t.Fatal("summary contains body")
	}
	h.run(t, 0, "values", "update", "flags", "a\nb", "--profile", "global/default")
	file := filepath.Join(t.TempDir(), "rules.json")
	if err := os.WriteFile(file, []byte(`{"new-z":"x","new-a":"y"}`), 0600); err != nil {
		t.Fatal(err)
	}
	h.run(t, 0, "rules", "apply", file, "--profile", "global/default")
	show := data(t, h.run(t, 0, "profile", "show", "global/default"))
	if show["rules"].([]any)[0].(map[string]any)["name"] != "new-z" {
		t.Fatal(show)
	}
	h.run(t, 0, "rules", "remove", "new-a", "--profile", "global/default")
	h.run(t, 0, "rules", "clear", "--profile", "global/default")
	h.run(t, 0, "values", "remove", "flags", "--profile", "global/default")
	list := h.run(t, 0, "profile", "list")
	if len(list["data"].([]any)) != 1 {
		t.Fatal(list)
	}
	h.run(t, 0, "profile", "remove", "global/default")
	if h.sessionResolves != 0 || h.sessionEnvReads != 0 || h.diag.calls != 0 {
		t.Fatalf("Session touched: resolve=%d env=%d diagnostics=%d", h.sessionResolves, h.sessionEnvReads, h.diag.calls)
	}
	// 非 profile 调用仍走原来 Session 入口，不被文件分流吞掉。
	h.run(t, 1, "rules", "list")
	if h.sessionResolves != 1 || h.diag.calls != 1 {
		t.Fatal("Session mode was changed")
	}
}
func TestProfileUsageAndMissingErrors(t *testing.T) {
	h := newHarness(t)
	for _, args := range [][]string{
		{"rules", "list", "--profile", "default"}, {"values", "list", "--profile="},
		{"rules", "list", "--profile", "global/default", "--record", "x"},
		{"values", "show", "x", "--record=x", "--profile=global/default"},
		{"rules", "reset", "--profile", "global/default"}, {"rules", "rebuild", "--profile", "global/default"},
		{"profile", "create", "default"}, {"profile", "create", "global/../x"},
	} {
		h.run(t, 2, args...)
	}
	for _, args := range [][]string{{"rules", "clear", "--profile", "global/nope"}, {"values", "list", "--profile", "global/nope"}, {"profile", "show", "project/nope"}, {"profile", "remove", "global/nope"}} {
		errorCode(t, h.run(t, 1, args...), protocol.CodeProfileNotFound)
	}
	h.run(t, 0, "profile", "create", "global/default")
	errorCode(t, h.run(t, 1, "profile", "create", "global/default"), protocol.CodeProfileExists)
	for _, priority := range []string{"", "-1", "1000", "1.0"} {
		h.run(t, 2, "rules", "add", "x", "x", "--profile", "global/default", "--priority="+priority)
	}
	h.run(t, 2, "values", "add", "x", "--profile", "global/default")
	if h.sessionResolves != 0 || h.diag.calls != 0 {
		t.Fatal("invalid/profile mode accessed Session")
	}
}
func TestSaveReplaceMergeAndExportFailure(t *testing.T) {
	h := newHarness(t)
	h.source.content = profile.Content{SchemaVersion: 1, Rules: []profile.Rule{{Name: "z", Value: "z", Priority: 999}, {Name: "a", Value: "a", Priority: 1}}, Values: map[string]string{"v": "first"}}
	h.run(t, 0, "profile", "save", "global/default")
	h.source.content.Rules = []profile.Rule{{Name: "a", Value: "A", Priority: 700}, {Name: "b", Value: "B", Priority: 500}}
	h.source.content.Values = map[string]string{"v": "second", "v2": "new"}
	h.run(t, 0, "profile", "save", "global/default", "--merge")
	ref := discovery.Ref{Level: "global", Name: "default"}
	snapshot, err := h.s.Read(ref)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Content.Rules) != 3 || snapshot.Content.Rules[0].Name != "z" || snapshot.Content.Rules[1] != (profile.Rule{Name: "a", Value: "A", Priority: 700}) || snapshot.Content.Values["v"] != "second" {
		t.Fatal(snapshot.Content)
	}
	h.run(t, 0, "profile", "save", "global/default")
	d := data(t, h.run(t, 0, "profile", "save", "global/default"))
	if d["changed"] != false {
		t.Fatal(d)
	}
	h.source.err = protocol.NewError(protocol.CategoryOperational, "SESSION_NOT_FOUND", "Session missing", nil)
	errorCode(t, h.run(t, 1, "profile", "save", "global/new"), "SESSION_NOT_FOUND")
	_, err = h.s.Read(discovery.Ref{Level: "global", Name: "new"})
	if err == nil {
		t.Fatal("failed export created profile")
	}
}

func TestForceRemoveRecoveryCLI(t *testing.T) {
	h := newHarness(t)
	created := data(t, h.run(t, 0, "profile", "create", "global/default"))
	path := created["path"].(string)
	if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	errorCode(t, h.run(t, 1, "profile", "create", "global/default"), protocol.CodeProfileExists)
	errorCode(t, h.run(t, 1, "profile", "remove", "global/default"), protocol.CodeProfileCorrupt)
	forced := data(t, h.run(t, 0, "profile", "remove", "global/default", "--force"))
	if forced["invalid"] != true || forced["changed"] != true {
		t.Fatal(forced)
	}
	if _, ok := forced["digest"]; ok {
		t.Fatal("forced invalid file has digest")
	}
	h.run(t, 2, "profile", "create", "global/default", "--force")
	if h.diag.calls != 0 || h.sessionResolves != 0 {
		t.Fatal("recovery touched Session")
	}
}

// TestProfileSaveHelpDescribesOriginFiltering 防止帮助把已交付注入过滤说成未来实现。
func TestProfileSaveHelpDescribesOriginFiltering(t *testing.T) {
	h := newHarness(t)
	var out, stderr bytes.Buffer
	exit := cli.Run(context.Background(), cli.Env{Stdout: &out, Stderr: &stderr}, []string{"profile", "save", "--help"}, h.spec)
	if exit != 0 {
		t.Fatalf("exit=%d stderr=%s", exit, stderr.String())
	}
	help := out.String()
	for _, phrase := range []string{"excludes injected Rules and Values by origin", "even after update", "not by name prefix", "not Records"} {
		if !strings.Contains(help, phrase) {
			t.Fatalf("missing %q: %s", phrase, help)
		}
	}
	if strings.Contains(help, "later Session injection") {
		t.Fatal("stale injection help")
	}
	if h.source.calls != 0 || h.sessionResolves != 0 {
		t.Fatal("help resolved Session")
	}
}
