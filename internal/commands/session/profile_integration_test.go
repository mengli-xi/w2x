//go:build integration

package session

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"w2x/internal/config/materialize"
	"w2x/internal/config/rules"
	configstore "w2x/internal/config/store"
	"w2x/internal/profile"
	"w2x/internal/session"
	"w2x/internal/session/create"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/proc"
)

// TestIntegrationSessionProfiles 在临时 HOME/WHISTLE_PATH/workspace 验证真实规则顺序、快照和 status。
// 宿主机执行；沙箱不能取证时沿既有 requireProcessTable 边界跳过，不改写进程所有权检查。
func TestIntegrationSessionProfiles(t *testing.T) {
	requireProcessTable(t)
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is required")
	}
	home, workspace := t.TempDir(), t.TempDir()
	whistlePath := filepath.Join(t.TempDir(), "whistle-data")
	if err := os.MkdirAll(whistlePath, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("WHISTLE_PATH", whistlePath)
	t.Chdir(workspace)
	if node := os.Getenv("W2X_TEST_NODE"); node != "" {
		t.Setenv("PATH", filepath.Dir(node)+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	installation := integrationInstallation(t, home, whistlePath)
	adapter := proc.New(proc.Options{})
	processPort := &recordingProcess{inner: create.ProcAdapter{Adapter: adapter}}
	assembly := newIntegrationAssembly(t, installation, adapter, processPort)
	write := func(level, name, body string, priority int) (string, string) {
		t.Helper()
		root := home
		if level == "project" {
			root = workspace
		}
		dir := filepath.Join(root, ".w2x", "profiles")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		c := profile.Empty()
		c.Rules = []profile.Rule{{Name: "r", Value: body, Priority: priority}}
		if name == "first" {
			c.Values["reply"] = "profile-snapshot"
		}
		data, digest, err := profile.Encode(c)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name+".json")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path, digest
	}
	path, digest := write("project", "first", "* statusCode://418", 500)
	write("global", "second", "* statusCode://421", 999)
	write("project", "default", "* statusCode://419", 999)
	write("global", "default", "* statusCode://420", 999)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	name := fmt.Sprintf("it-profile-%x", time.Now().UnixNano()&0xffffff)
	out := mustStdout(t, assembly.deps, "session", "new", name, "--no-global-plugins", "--profile", "first", "--profile", "global/second")
	created := decodeEnvelope(t, out)
	id := created.Data.Session.Session.ID
	registerSessionCleanup(t, assembly.deps, assembly, adapter, id)
	port := created.Data.Session.Durable.CurrentRun.Port
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("backend")) }))
	defer backend.Close()
	if got := proxyStatusCode(t, port, backend.URL); got != 421 {
		t.Fatalf("named priority: %d", got)
	}
	client, err := control.New(port)
	if err != nil {
		t.Fatal(err)
	}
	lists, failure := client.ReadManagedLists(ctx)
	if failure != nil {
		t.Fatal(failure)
	}
	body := lists.List(control.ManagedSessionListName).Value
	previous := -1
	for _, n := range []string{"global.second.r", "project.first.r", "project.default.r", "global.default.r"} {
		at := strings.Index(body, "# @w2x:rule name="+n+"\n")
		if at <= previous {
			t.Fatalf("managed order: %s", body)
		}
		previous = at
	}
	if !strings.Contains(body, "w2x:session:reply") || !strings.Contains(body, "profile-snapshot") {
		t.Fatalf("missing injected Value: %s", body)
	}
	var status struct {
		Data struct {
			Durable struct {
				Profiles []session.ProfileInfo `json:"profiles"`
			} `json:"durable"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(mustStdout(t, assembly.deps, "session", "status", id)), &status); err != nil {
		t.Fatal(err)
	}
	if len(status.Data.Durable.Profiles) != 4 || status.Data.Durable.Profiles[0].Digest != digest {
		t.Fatalf("status profiles %+v", status.Data.Durable.Profiles)
	}
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil || status.Data.Durable.Profiles[0].Path != realPath {
		t.Fatalf("status path %+v %v", status.Data.Durable.Profiles, err)
	}
	// 修改源文件后 restart 仍物化创建时内容，不重新读取 profile。
	write("global", "second", "* statusCode://503", 999)
	mustStdout(t, assembly.deps, "session", "stop", id)
	restarted := decodeEnvelope(t, mustStdout(t, assembly.deps, "session", "start", id))
	port = restarted.Data.Session.Durable.CurrentRun.Port
	if got := proxyStatusCode(t, port, backend.URL); got != 421 {
		t.Fatalf("snapshot changed: %d", got)
	}
	canonical, err := configstore.New(configstore.Options{Paths: assembly.paths, Locks: assembly.locker})
	if err != nil {
		t.Fatal(err)
	}
	materializer, err := materialize.New(materialize.Deps{Store: canonical, Client: control.New, Clock: session.SystemClock{}})
	if err != nil {
		t.Fatal(err)
	}
	mutate := func(operation configstore.RuleOperation, transform func(rules.Set) (rules.Mutation, error)) {
		t.Helper()
		op, err := session.NewUUIDv4()
		if err != nil {
			t.Fatal(err)
		}
		h, err := assembly.locker.Acquire(storage.SessionLockResource(id), lock.OperationRulesMutate, op)
		if err != nil {
			t.Fatal(err)
		}
		defer assembly.locker.Release(h)
		current, err := canonical.ReadSessionCurrent(id)
		if err != nil {
			t.Fatal(err)
		}
		next, err := transform(current.Desired.Rules)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := canonical.AppendSessionRules(id, next.Set, configstore.RevisionMeta{Operation: operation, OperationID: op, CreatedAt: session.FormatTimestamp(time.Now())}, h); err != nil {
			t.Fatal(err)
		}
		if err := materializer.ReconcileStart(ctx, materialize.Input{SessionID: id, Port: port, OperationID: op, Lock: h}); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct {
		name string
		want int
	}{{"global.second.r", 418}, {"project.first.r", 419}, {"project.default.r", 420}} {
		mutate(configstore.OperationRemove, func(set rules.Set) (rules.Mutation, error) { return rules.Remove(set, step.name) })
		if got := proxyStatusCode(t, port, backend.URL); got != step.want {
			t.Fatalf("after remove %s: %d want %d", step.name, got, step.want)
		}
	}
	mutate(configstore.OperationAdd, func(set rules.Set) (rules.Mutation, error) {
		return rules.AddWithPriority(set, rules.Rule{Name: "own", Value: "* statusCode://422"}, 0)
	})
	if got := proxyStatusCode(t, port, backend.URL); got != 422 {
		t.Fatalf("Session layer did not win: %d", got)
	}
}
