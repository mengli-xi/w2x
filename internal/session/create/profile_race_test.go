package create

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"w2x/internal/session"
)

// TestSkippedProfilePreflightCannotCreate 覆盖预检看到 running、持锁时原状态已消失的交错。
func TestSkippedProfilePreflightCannotCreate(t *testing.T) {
	for _, change := range []string{"record-gone", "reserved-without-state", "unchanged"} {
		t.Run(change, func(t *testing.T) {
			h := newHarness(t)
			id := seedRunningWithReservedName(t, h, "profile-race")
			forbidProfileReads(t, h)
			input := Input{Name: "profile-race", GlobalPlugins: true}
			validated, err := validateInput(input)
			if err != nil {
				t.Fatal(err)
			}
			if err := h.useCase.loadProfiles(context.Background(), input, &validated); err != nil {
				t.Fatal(err)
			}
			// 只删除本测试的临时状态，模拟另一个持锁 kill 在两次读取之间完成。
			if change == "record-gone" {
				if err := os.Remove(filepath.Join(h.paths.NamesRoot(), input.Name+".json")); err != nil {
					t.Fatal(err)
				}
			} else if change == "reserved-without-state" {
				path, err := h.repo.StatePath(id)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.RemoveAll(filepath.Dir(path)); err != nil {
					t.Fatal(err)
				}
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
			_, err = r.reserve(held)
			want := session.CodeStateConflict
			if change == "unchanged" {
				want = CodeAlreadyExists
			}
			h.requireCode(err, want)
			if len(h.process.spawns) != 0 {
				t.Fatal("spawned with unloaded profile plan")
			}
		})
	}
}
