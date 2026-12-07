package create

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"w2x/internal/config/store"
	"w2x/internal/profile"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/status"
	"w2x/internal/session/workspace"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// reserveFrozenCreation 走真实 name 预留/快照/state 发布流程，在 initial canonical 写入前模拟崩溃。
func reserveFrozenCreation(t *testing.T, h *harness, input Input) (string, *session.CreatingState) {
	t.Helper()
	validated, err := validateInput(input)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.useCase.loadProfiles(context.Background(), input, &validated); err != nil {
		t.Fatal(err)
	}
	op, err := h.newUUID()
	if err != nil {
		t.Fatal(err)
	}
	binding, err := h.newUUID()
	if err != nil {
		t.Fatal(err)
	}
	plan, err := h.archive.AutoAttachPlanFor(op, binding)
	if err != nil {
		t.Fatal(err)
	}
	r := runner{deps: h.useCase.deps, input: validated, operationID: op, bindingID: binding, autoPlan: &plan}
	held, err := r.acquireNameLock()
	if err != nil {
		t.Fatal(err)
	}
	defer h.locks.Release(held)
	reserved, err := r.reserve(held)
	if err != nil {
		t.Fatal(err)
	}
	if reserved.state == nil {
		t.Fatal("no creating state")
	}
	return reserved.state.ID, reserved.state
}

func forbidProfileReads(t *testing.T, h *harness) {
	t.Helper()
	h.deps.Profiles = func(context.Context, []string, bool) (*session.ProfileSelection, store.InitialContent, error) {
		t.Fatal("retry accessed source profile files")
		return nil, store.InitialContent{}, nil
	}
	var err error
	h.useCase, err = New(h.deps)
	if err != nil {
		t.Fatal(err)
	}
}

func TestFrozenProfileRetryIgnoresSourceFiles(t *testing.T) {
	for _, initialized := range []bool{false, true} {
		for _, change := range []string{"edit", "delete", "corrupt"} {
			t.Run(change+map[bool]string{false: "-before-canonical", true: "-after-canonical"}[initialized], func(t *testing.T) {
				h := newHarness(t)
				c := profileContent(profile.Rule{Name: "r", Value: "* statusCode://418", Priority: 600})
				c.Values["v"] = "old"
				path := writeProfile(t, h.home, h.workdir, "global/p", c)
				input := Input{Name: "snapshot", GlobalPlugins: true, Profiles: []string{"global/p"}}
				id, state := reserveFrozenCreation(t, h, input)
				frozen, err := h.repo.ReadCreationSnapshot(id)
				if err != nil || frozen == nil {
					t.Fatalf("snapshot %v", err)
				}
				if state.Operation.ProfileSnapshot == nil {
					t.Fatal("state has no snapshot reference")
				}
				canonical, err := store.New(store.Options{Paths: h.paths, Locks: h.locks})
				if err != nil {
					t.Fatal(err)
				}
				var originalRevision []byte
				if initialized {
					held, err := h.locks.Acquire(storage.SessionLockResource(id), lock.OperationSessionNew, state.Operation.OperationID)
					if err != nil {
						t.Fatal(err)
					}
					if err := canonical.EnsureSessionInitialized(id, state.Operation.OperationID, state.CreatedAt, held, store.InitialContent{Rules: frozen.Rules, Values: frozen.Values}); err != nil {
						t.Fatal(err)
					}
					h.locks.Release(held)
					originalRevision, err = os.ReadFile(filepath.Join(h.paths.SessionsRoot(), id, "rules", "revisions", "0.json"))
					if err != nil {
						t.Fatal(err)
					}
				}
				switch change {
				case "edit":
					c.Rules[0].Value = "* statusCode://503"
					writeProfile(t, h.home, h.workdir, "global/p", c)
				case "delete":
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				case "corrupt":
					if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				h.deps.Rules = durableProfileRules{h.rules, canonical}
				forbidProfileReads(t, h)
				result, err := h.run(input)
				if err != nil {
					t.Fatal(err)
				}
				current, err := canonical.ReadSessionCurrent(id)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(current.Desired.Rules, frozen.Rules) || !reflect.DeepEqual(current.Desired.Values, frozen.Values) {
					t.Fatalf("not frozen: %+v", current.Desired)
				}
				if initialized {
					after, err := os.ReadFile(filepath.Join(h.paths.SessionsRoot(), id, "rules", "revisions", "0.json"))
					if err != nil || string(after) != string(originalRevision) {
						t.Fatal("retry rewrote immutable initial revision")
					}
				}
				d := Project(result).Session.Durable.(status.RunningDurable)
				if len(d.Profiles) != 1 || d.Profiles[0].Digest != frozen.Profiles.Profiles[0].Digest || !strings.Contains(status.RenderItem(Project(result).Session), "global/p") {
					t.Fatalf("status %+v", d.Profiles)
				}
			})
		}
	}
}

func TestFrozenProfileRetryRejectsChangedSelectorsWithoutReadingFiles(t *testing.T) {
	h := newHarness(t)
	writeProfile(t, h.home, h.workdir, "global/p", profile.Empty())
	input := Input{Name: "conflict", GlobalPlugins: true, Profiles: []string{"global/p"}}
	_, state := reserveFrozenCreation(t, h, input)
	forbidProfileReads(t, h)
	for _, changed := range []Input{{Name: input.Name, GlobalPlugins: true}, {Name: input.Name, GlobalPlugins: true, Profiles: input.Profiles, NoDefaultProfile: true}, {Name: input.Name, GlobalPlugins: true, Profiles: []string{"p"}}} {
		_, err := h.run(changed)
		h.requireCode(err, CodeNewRetryConflict)
	}
	current, err := h.repo.ReadState(state.ID)
	if err != nil || current.Identity().Revision != state.Revision || len(h.process.spawns) != 0 {
		t.Fatal("conflict mutated creation")
	}
}

func TestMissingOrInvalidFrozenSnapshotRetainsCreating(t *testing.T) {
	for _, failure := range []string{"reference", "file", "content", "permissions", "hash", "symlink"} {
		t.Run(failure, func(t *testing.T) {
			h := newHarness(t)
			writeProfile(t, h.home, h.workdir, "global/p", profile.Empty())
			input := Input{Name: "missing", GlobalPlugins: true, Profiles: []string{"global/p"}}
			id, _ := reserveFrozenCreation(t, h, input)
			path := filepath.Join(h.paths.SessionsRoot(), id, "rules", session.CreationSnapshotFileName)
			statePath, _ := h.repo.StatePath(id)
			switch failure {
			case "file":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "content":
				if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				elsewhere := filepath.Join(h.home, "external.json")
				if err := os.WriteFile(elsewhere, []byte("do not follow"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(elsewhere, path); err != nil {
					t.Fatal(err)
				}
			case "permissions":
				if err := os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
			case "hash":
				raw, err := os.ReadFile(statePath)
				if err != nil {
					t.Fatal(err)
				}
				var state session.CreatingState
				if err := json.Unmarshal(raw, &state); err != nil {
					t.Fatal(err)
				}
				state.Operation.ProfileSnapshot.Digest = strings.Repeat("0", 64)
				encoded, err := session.EncodeState(&state)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(statePath, encoded, 0600); err != nil {
					t.Fatal(err)
				}
			case "reference":
				raw, err := os.ReadFile(statePath)
				if err != nil {
					t.Fatal(err)
				}
				var doc map[string]json.RawMessage
				if err := json.Unmarshal(raw, &doc); err != nil {
					t.Fatal(err)
				}
				var op map[string]json.RawMessage
				if err := json.Unmarshal(doc["operation"], &op); err != nil {
					t.Fatal(err)
				}
				delete(op, "profileSnapshot")
				doc["operation"], _ = json.Marshal(op)
				doc["schemaVersion"] = json.RawMessage("3")
				raw, _ = json.Marshal(doc)
				if err := os.WriteFile(statePath, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			before, err := os.ReadFile(statePath)
			if err != nil {
				t.Fatal(err)
			}
			forbidProfileReads(t, h)
			_, err = h.run(input)
			pe := h.requireCode(err, CodeNeedsRecovery)
			if pe.Details["stateRetained"] != true || pe.Details["recoveryRequired"] != true {
				t.Fatalf("recovery error %+v", pe)
			}
			after, err := os.ReadFile(statePath)
			if err != nil || string(after) != string(before) || len(h.process.spawns) != 0 {
				t.Fatal("missing snapshot changed or removed state")
			}
		})
	}
}

// snapshotFence 在真实原子写 fence 上模拟写盘前失败，不增加生产测试旁路。
type snapshotFence struct{ check func(*lock.Handle) error }

func (f snapshotFence) AssertOwned(h *lock.Handle) error { return f.check(h) }

func TestCreationSnapshotPublicationOrderAndFailure(t *testing.T) {
	for _, failAt := range []string{"snapshot", "state"} {
		t.Run(failAt, func(t *testing.T) {
			h := newHarness(t)
			writeProfile(t, h.home, h.workdir, "global/p", profileContent(profile.Rule{Name: "r", Value: "original", Priority: 500}))
			input := Input{Name: "publish", GlobalPlugins: true, Profiles: []string{"global/p"}}
			intercepted := false
			wrapped, err := session.NewRepository(session.RepositoryOptions{Paths: h.paths, Locks: snapshotFence{check: func(held *lock.Handle) error {
				if err := h.locks.AssertOwned(held); err != nil {
					return err
				}
				record, err := h.repo.ReadNameRecord(input.Name)
				if err != nil || record == nil {
					return err
				}
				dir := filepath.Join(h.paths.SessionsRoot(), record.SessionID, "rules")
				_, dirErr := os.Stat(dir)
				_, snapshotErr := os.Stat(filepath.Join(dir, session.CreationSnapshotFileName))
				if dirErr == nil && ((failAt == "snapshot" && os.IsNotExist(snapshotErr)) || (failAt == "state" && snapshotErr == nil)) {
					intercepted = true
					return protocol.NewError(protocol.CategoryOperational, lock.CodeLockLost, "injected write fence failure", nil)
				}
				return nil
			}}})
			if err != nil {
				t.Fatal(err)
			}
			h.deps.Repository = wrapped
			h.useCase, err = New(h.deps)
			if err != nil {
				t.Fatal(err)
			}
			_, err = h.run(input)
			if err == nil || !intercepted || len(h.process.spawns) != 0 {
				t.Fatalf("did not stop publication: %v", err)
			}
			record, err := h.repo.ReadNameRecord(input.Name)
			if err != nil || record == nil {
				t.Fatalf("reservation lost %v", err)
			}
			state, err := h.repo.ReadState(record.SessionID)
			if err != nil || state != nil {
				t.Fatalf("published creating without durable snapshot: %+v %v", state, err)
			}
			frozen, err := h.repo.ReadCreationSnapshot(record.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			if failAt == "snapshot" && frozen != nil {
				t.Fatal("snapshot failure published content")
			}
			h.deps.Repository = h.repo
			if failAt == "state" {
				if frozen == nil {
					t.Fatal("snapshot did not precede state")
				}
				if err := os.Remove(filepath.Join(h.home, ".w2x", "profiles", "p.json")); err != nil {
					t.Fatal(err)
				}
				forbidProfileReads(t, h)
			} else {
				h.useCase, err = New(h.deps)
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := h.run(input); err != nil {
				t.Fatalf("reserved-only retry: %v", err)
			}
		})
	}
}

func TestLargeProfileSnapshotStaysOutsideStateLimit(t *testing.T) {
	h := newHarness(t)
	c := profile.Empty()
	c.Values["large"] = strings.Repeat("x", 300*1024)
	writeProfile(t, h.home, h.workdir, "global/p", c)
	id, state := reserveFrozenCreation(t, h, Input{Name: "large", GlobalPlugins: true, Profiles: []string{"global/p"}})
	encoded, err := session.EncodeState(state)
	if err != nil || len(encoded) > session.MaxStateBytes {
		t.Fatalf("state %d %v", len(encoded), err)
	}
	info, err := os.Stat(filepath.Join(h.paths.SessionsRoot(), id, "rules", session.CreationSnapshotFileName))
	if err != nil || info.Size() <= session.MaxStateBytes || info.Mode().Perm() != 0600 {
		t.Fatalf("snapshot file %+v %v", info, err)
	}
}

func TestDeliveredCreatingFixtureRetriesWithoutProfiles(t *testing.T) {
	h := newHarness(t)
	raw, err := os.ReadFile("testdata/creating-from-wp2.json")
	if err != nil {
		t.Fatal(err)
	}
	w, err := workspace.OSIdentity{Cwd: func() (string, error) { return h.workdir, nil }}.Current()
	if err != nil {
		t.Fatal(err)
	}
	encodedPath, _ := json.Marshal(w.Path)
	raw = []byte(strings.ReplaceAll(string(raw), `"$WORKSPACE"`, string(encodedPath)))
	raw = []byte(strings.ReplaceAll(string(raw), "$WORKSPACE_HASH", w.Hash))
	state, err := session.DecodeState(raw)
	if err != nil {
		t.Fatal(err)
	}
	initial := state.(*session.CreatingState)
	op := initial.Operation.OperationID
	held, err := h.locks.Acquire(storage.SessionNameLockResource(initial.Name), lock.OperationSessionNew, op)
	if err != nil {
		t.Fatal(err)
	}
	record := session.NewNameRecord(initial.Name, initial.ID, op, h.clock)
	if err := h.repo.CreateNameRecord(held, record); err != nil {
		t.Fatal(err)
	}
	if err := h.repo.CreateState(held, initial); err != nil {
		t.Fatal(err)
	}
	h.locks.Release(held)
	// 真正落盘旧 v2 wire，而不是仅用当前结构体模拟旧状态。
	statePath, _ := h.repo.StatePath(initial.ID)
	if err := os.WriteFile(statePath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	path := writeProfile(t, h.home, h.workdir, "global/default", profile.Empty())
	if err := os.WriteFile(path, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	forbidProfileReads(t, h)
	result, err := h.run(Input{Name: initial.Name, GlobalPlugins: true})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Recovered || len(result.State.Profiles) != 0 || len(h.process.spawns) != 1 {
		t.Fatalf("legacy retry %+v", result)
	}
}

func TestDefaultProfileRetryUsesFrozenSelection(t *testing.T) {
	h := newHarness(t)
	path := writeProfile(t, h.home, h.workdir, "global/default", profileContent(profile.Rule{Name: "pass", Value: "cdn.test disable://intercept", Priority: 500}))
	input := Input{Name: "default-retry", GlobalPlugins: true}
	_, state := reserveFrozenCreation(t, h, input)
	if state.Operation.Profiles == nil || len(state.Profiles) != 1 {
		t.Fatal("did not freeze automatic default")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	forbidProfileReads(t, h)
	result, err := h.run(input)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.State.Profiles) != 1 || result.State.Profiles[0].Layer != "global-default" {
		t.Fatalf("lost automatic selection %+v", result.State.Profiles)
	}
}
