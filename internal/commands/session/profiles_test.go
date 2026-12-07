package session

import (
	"context"
	"reflect"
	"testing"

	"w2x/internal/config/store"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/create"
)

func TestSessionNewProfileFlags(t *testing.T) {
	deps := testDeps(t)
	resolve := deps.Resolve
	deps.Resolve = func(ctx context.Context) (create.Deps, error) {
		d, err := resolve(ctx)
		if err != nil {
			return d, err
		}
		d.Profiles = func(_ context.Context, selectors []string, noDefault bool) (*session.ProfileSelection, store.InitialContent, error) {
			if !reflect.DeepEqual(selectors, []string{"project/a", "b"}) || !noDefault {
				t.Fatalf("flags %v %v", selectors, noDefault)
			}
			return nil, store.InitialContent{}, protocol.NewError(protocol.CategoryUsage, "TEST_PROFILE_PREFLIGHT", "stopped before installation", nil)
		}
		return d, nil
	}
	code, stdout, stderr := runCLI(t, deps, "session", "new", "flags", "--profile", "project/a", "--profile", "b", "--no-default-profile")
	if code != 2 || stdout != "" || decodeJSON(t, stderr)["error"].(map[string]any)["code"] != "TEST_PROFILE_PREFLIGHT" {
		t.Fatalf("%d %s %s", code, stdout, stderr)
	}
	code, stdout, stderr = runCLI(t, testDeps(t), "session", "new", "empty", "--profile=")
	if code != 2 || stdout != "" || decodeJSON(t, stderr)["error"].(map[string]any)["code"] != protocol.CodeProfileNameInvalid {
		t.Fatalf("empty %d %s %s", code, stdout, stderr)
	}
}
