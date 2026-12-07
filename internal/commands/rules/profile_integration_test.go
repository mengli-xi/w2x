//go:build integration

package rules

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestIntegrationSessionClearKeepsProfiles 验证真实 CLI 清除试验规则不会撤掉默认放行/兜底规则。
func TestIntegrationSessionClearKeepsProfiles(t *testing.T) {
	requireProcessTable(t)
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is required")
	}
	home, _ := integrationEnv(t)
	workspace := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workspace, ".w2x", "profiles"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(workspace)
	global := filepath.Join(home, ".w2x", "profiles")
	if err := os.MkdirAll(global, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(global, "default.json"), []byte(`{"schemaVersion":1,"rules":[{"name":"pass","value":"* statusCode://418","priority":500}],"values":{"v":"injected"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("backend")) }))
	defer backend.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	spec := integrationSpec(t)
	id := ""
	lookup := func() string { return id }
	created := must(t, ctx, spec, lookup, "session", "new", fmt.Sprintf("it-preserve-%x", time.Now().UnixNano()&0xffffff), "--no-global-plugins")
	var data sessionData
	if err := json.Unmarshal(created.Data, &data); err != nil {
		t.Fatal(err)
	}
	id = data.Session.Session.ID
	registerSessionCleanup(t, home, id)
	port := data.Session.Durable.CurrentRun.Port
	assertStatus := func(want int) {
		t.Helper()
		if got := proxyStatus(t, port, backend.URL); got != want {
			t.Fatalf("status %d want %d", got, want)
		}
	}
	assertStatus(418)
	must(t, ctx, spec, lookup, "rules", "add", "experiment", "* statusCode://503")
	assertStatus(503)
	cleared := must(t, ctx, spec, lookup, "rules", "clear")
	var mutation rulesMutation
	if err := json.Unmarshal(cleared.Data, &mutation); err != nil {
		t.Fatal(err)
	}
	if !mutation.Changed || mutation.RuleCount != 1 || mutation.Changes.Removed != 1 {
		t.Fatalf("clear %+v", mutation)
	}
	assertStatus(418)
	if len(rulesList(t, ctx, spec, lookup)) != 1 {
		t.Fatal("clear hid injection from list")
	}
	again := must(t, ctx, spec, lookup, "rules", "clear")
	if err := json.Unmarshal(again.Data, &mutation); err != nil {
		t.Fatal(err)
	}
	if mutation.Changed || mutation.RuleCount != 1 {
		t.Fatalf("repeat clear %+v", mutation)
	}
	file := filepath.Join(workspace, "apply.json")
	if err := os.WriteFile(file, []byte(`{"experiment":"* statusCode://420"}`), 0600); err != nil {
		t.Fatal(err)
	}
	must(t, ctx, spec, lookup, "rules", "apply", file)
	assertStatus(420)
	if err := os.WriteFile(file, []byte(`{}`), 0600); err != nil {
		t.Fatal(err)
	}
	must(t, ctx, spec, lookup, "rules", "apply", file)
	assertStatus(418)
	if err := os.WriteFile(file, []byte(`{"global.default.pass":"* statusCode://419"}`), 0600); err != nil {
		t.Fatal(err)
	}
	must(t, ctx, spec, lookup, "rules", "apply", file, "--merge")
	assertStatus(419)
	for _, args := range [][]string{{"rules", "add", "global.new", "x"}, {"rules", "apply", file}} {
		code, _, stderr := runIntegration(ctx, t, spec, lookup, args...)
		if code != 2 {
			t.Fatalf("reserved prefix exit=%d: %s", code, stderr)
		}
	}
	listed := must(t, ctx, spec, lookup, "rules", "list")
	var items []struct {
		Name    string `json:"name"`
		Layer   string `json:"layer"`
		Profile string `json:"profile"`
	}
	if err := json.Unmarshal(listed.Data, &items); err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Layer != "global-default" || items[0].Profile != "global/default" {
		t.Fatalf("lost origin %+v", items)
	}
	values := must(t, ctx, spec, lookup, "values", "list")
	var retained []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(values.Data, &retained); err != nil {
		t.Fatal(err)
	}
	if len(retained) != 1 || retained[0].Name != "v" {
		t.Fatalf("clear/apply changed Values %+v", retained)
	}
	must(t, ctx, spec, lookup, "rules", "remove", "global.default.pass")
	assertStatus(200)
}
