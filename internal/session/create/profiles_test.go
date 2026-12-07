package create

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"w2x/internal/config/managed"
	"w2x/internal/config/rules"
	"w2x/internal/config/store"
	"w2x/internal/profile"
	"w2x/internal/profile/discovery"
	"w2x/internal/protocol"
	"w2x/internal/storage/lock"
)

func writeProfile(t *testing.T, home, cwd, selector string, content profile.Content) string {
	t.Helper()
	ref, err := discovery.Parse(selector)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".w2x", "profiles")
	if ref.Level == "project" {
		dir = filepath.Join(cwd, ".w2x", "profiles")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	data, _, err := profile.Encode(content)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ref.Name+".json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return canonical
}

func profileContent(rules ...profile.Rule) profile.Content {
	c := profile.Empty()
	c.Rules = append(c.Rules, rules...)
	return c
}

func TestProfilesSelectionAndCrossLayerOrder(t *testing.T) {
	h := newHarness(t)
	writeProfile(t, h.home, h.workdir, "project/first", profileContent(profile.Rule{Name: "low", Value: "first-low", Priority: 0}, profile.Rule{Name: "tie1", Value: "first-tie1", Priority: 500}, profile.Rule{Name: "tie2", Value: "first-tie2", Priority: 500}))
	writeProfile(t, h.home, h.workdir, "global/second", profileContent(profile.Rule{Name: "high", Value: "second-high", Priority: 999}, profile.Rule{Name: "tie", Value: "second-tie", Priority: 500}))
	writeProfile(t, h.home, h.workdir, "project/default", profileContent(profile.Rule{Name: "p", Value: "project-default", Priority: 999}))
	writeProfile(t, h.home, h.workdir, "global/default", profileContent(profile.Rule{Name: "g", Value: "global-default", Priority: 999}))
	files, err := profile.New(context.Background(), h.home, h.workdir)
	if err != nil {
		t.Fatal(err)
	}
	selected, seed, err := readProfiles(files, []string{"first", "second"}, false)
	if err != nil {
		t.Fatal(err)
	}
	selectors := []string{}
	for _, p := range selected.Profiles {
		selectors = append(selectors, p.Selector())
	}
	if !reflect.DeepEqual(selectors, []string{"project/first", "global/second", "project/default", "global/default"}) {
		t.Fatal(selectors)
	}
	added, err := rules.AddWithPriority(seed.Rules, rules.Rule{Name: "session", Value: "session"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	body, err := managed.RenderSessionBody(added.Set, seed.Values)
	if err != nil {
		t.Fatal(err)
	}
	previous := -1
	for _, value := range []string{"session", "second-high", "first-tie1", "first-tie2", "second-tie", "first-low", "project-default", "global-default"} {
		pos := strings.Index(body, "\n"+value+"\n")
		if pos <= previous {
			t.Fatalf("order at %s: %s", value, body)
		}
		previous = pos
	}
	explicit, _, err := readProfiles(files, []string{"project/default"}, true)
	if err != nil || explicit.Profiles[0].Layer != "profile" {
		t.Fatalf("explicit default: %+v %v", explicit, err)
	}
}

func TestProfilePreflightFailureNeverSpawns(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*harness) Input
		code  string
	}{
		{"missing", func(h *harness) Input { return Input{Profiles: []string{"missing"}} }, protocol.CodeProfileNotFound},
		{"bad-selector", func(h *harness) Input { return Input{Profiles: []string{"bad/name/x"}} }, protocol.CodeProfileNameInvalid},
		{"ambiguous", func(h *harness) Input {
			for _, s := range []string{"project/p", "global/p"} {
				writeProfile(t, h.home, h.workdir, s, profile.Empty())
			}
			return Input{Profiles: []string{"p"}}
		}, "PROFILE_SELECTOR_AMBIGUOUS"},
		{"ambiguous-corrupt", func(h *harness) Input {
			writeProfile(t, h.home, h.workdir, "project/p", profile.Empty())
			path := writeProfile(t, h.home, h.workdir, "global/p", profile.Empty())
			if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
				t.Fatal(err)
			}
			return Input{Profiles: []string{"p"}}
		}, "PROFILE_SELECTOR_AMBIGUOUS"},
		{"default-duplicate", func(h *harness) Input {
			writeProfile(t, h.home, h.workdir, "global/default", profile.Empty())
			return Input{Profiles: []string{"global/default"}}
		}, "SESSION_PROFILE_OPTIONS_CONFLICT"},
		{"named-duplicate", func(h *harness) Input {
			writeProfile(t, h.home, h.workdir, "global/p", profile.Empty())
			return Input{Profiles: []string{"p", "global/p"}}
		}, "SESSION_PROFILE_OPTIONS_CONFLICT"},
		{"value-conflict", func(h *harness) Input {
			for _, s := range []string{"project/p", "global/g"} {
				c := profile.Empty()
				c.Values["v"] = "same"
				writeProfile(t, h.home, h.workdir, s, c)
			}
			return Input{Profiles: []string{"p", "g"}}
		}, "SESSION_PROFILE_VALUE_CONFLICT"},
		{"bad-file", func(h *harness) Input {
			path := writeProfile(t, h.home, h.workdir, "global/default", profile.Empty())
			if err := os.WriteFile(path, []byte(`{"schemaVersion":1,"rules":[],"values":{},"unknown":1}`), 0600); err != nil {
				t.Fatal(err)
			}
			return Input{}
		}, protocol.CodeProfileCorrupt},
		{"prefix-length", func(h *harness) Input {
			path := writeProfile(t, h.home, h.workdir, "global/default", profile.Empty())
			if err := os.WriteFile(path, []byte(`{"schemaVersion":1,"rules":[{"name":"`+strings.Repeat("a", 50)+`","value":"x"}],"values":{}}`), 0600); err != nil {
				t.Fatal(err)
			}
			return Input{}
		}, protocol.CodeProfileCorrupt},
		{"rendered-limit", func(h *harness) Input {
			c := profile.Empty()
			for i := 0; i < 9; i++ {
				c.Values[string(rune('a'+i))] = strings.Repeat("%", 60*1024)
			}
			for i := 0; i < 10; i++ {
				c.Rules = append(c.Rules, profile.Rule{Name: string(rune('a' + i)), Value: strings.Repeat("%", 60*1024), Priority: 500})
			}
			writeProfile(t, h.home, h.workdir, "global/default", c)
			return Input{}
		}, "RULE_LIMIT_EXCEEDED"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			input := tc.setup(h)
			input.Name = "preflight"
			input.GlobalPlugins = true
			_, err := h.run(input)
			pe := h.requireCode(err, tc.code)
			if tc.name == "value-conflict" {
				if pe.Category != protocol.CategoryUsage || pe.Details["name"] != "v" || !reflect.DeepEqual(pe.Details["profiles"], []string{"project/p", "global/g"}) {
					t.Fatalf("conflict classification/details: %+v", pe)
				}
			}
			if len(h.process.spawns) != 0 {
				t.Fatal("spawned on invalid profile")
			}
			record, err := h.repo.ReadNameRecord(input.Name)
			if err != nil || record != nil {
				t.Fatalf("reserved name: %+v %v", record, err)
			}
		})
	}
}

// durableProfileRules 使用真实 canonical store，但保留 fake Whistle，检验冻结内容而非镜像解析器。
type durableProfileRules struct {
	*fakeRules
	canonical *store.Store
}

func (f durableProfileRules) EnsureSessionInitialized(_ context.Context, id, op, stamp string, h *lock.Handle, seeds ...store.InitialContent) error {
	return f.canonical.EnsureSessionInitialized(id, op, stamp, h, seeds...)
}

func TestNoDefaultProfileDoesNotReadDefaultFiles(t *testing.T) {
	h := newHarness(t)
	path := writeProfile(t, h.home, h.workdir, "global/default", profile.Empty())
	if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	result, err := h.run(Input{Name: "no-default", GlobalPlugins: true, NoDefaultProfile: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.State.Profiles) != 0 {
		t.Fatal("loaded skipped default")
	}
}

func TestInjectedBootstrapFailureRollsBackCanonicalContent(t *testing.T) {
	h := newHarness(t)
	writeProfile(t, h.home, h.workdir, "global/default", profileContent(profile.Rule{Name: "r", Value: "* statusCode://418", Priority: 500}))
	canonical, err := store.New(store.Options{Paths: h.paths, Locks: h.locks})
	if err != nil {
		t.Fatal(err)
	}
	h.rules.bootstrapErr = protocol.NewError(protocol.CategoryOperational, "RULE_EFFECT_UNKNOWN", "read-back failed", nil)
	h.deps.Rules = durableProfileRules{h.rules, canonical}
	h.useCase, err = New(h.deps)
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.run(Input{Name: "rollback-profile", GlobalPlugins: true})
	h.requireCode(err, "RULE_EFFECT_UNKNOWN")
	if len(h.process.spawns) != 1 {
		t.Fatal("did not exercise bootstrap failure")
	}
	record, err := h.repo.ReadNameRecord("rollback-profile")
	if err != nil || record != nil {
		t.Fatalf("name leaked %+v %v", record, err)
	}
	entries, err := os.ReadDir(h.paths.SessionsRoot())
	if err != nil || len(entries) != 0 {
		t.Fatalf("canonical content leaked %+v %v", entries, err)
	}
}

func TestNoProfileSelectionSkipsDirectoryDiscovery(t *testing.T) {
	// 不需要任何文件时，即使 HOME/cwd 下不存在可发现目录也不应做无关 IO。
	selection, seed, err := resolveProfiles(context.Background(), filepath.Join(t.TempDir(), "missing"), nil, true)
	if err != nil || selection == nil || !selection.NoDefault || len(seed.Rules.Rules) != 0 || len(seed.Values.Values) != 0 {
		t.Fatalf("unexpected discovery: %+v %+v %v", selection, seed, err)
	}
}
