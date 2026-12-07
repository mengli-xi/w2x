package discovery

import (
	"os"
	"path/filepath"
	"testing"
	"w2x/internal/protocol"
)

func mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
}
func real(t *testing.T, path string) string {
	t.Helper()
	p, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestFindNearestSkipHomeAndRoot(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	cwd := filepath.Join(home, "work", "nested")
	mkdir(t, cwd)
	mkdir(t, filepath.Join(home, ".w2x", "profiles"))
	d, err := Find(home, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if d.Project != "" {
		t.Fatalf("HOME must not be project: %+v", d)
	}
	if d.Global != filepath.Join(real(t, home), ".w2x", "profiles") {
		t.Fatalf("global: %+v", d)
	}
	// 跳过 HOME 但不能在 HOME 停止；其祖先仍参与项目发现。
	mkdir(t, filepath.Join(root, ".w2x", "profiles"))
	d, err = Find(home, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if d.Project != filepath.Join(real(t, root), ".w2x", "profiles") {
		t.Fatalf("ancestor above home: %+v", d)
	}
	mkdir(t, filepath.Join(home, "work", ".w2x", "profiles"))
	d, err = Find(home, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if d.Project != filepath.Join(real(t, home), "work", ".w2x", "profiles") {
		t.Fatalf("nearest: %+v", d)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(cwd, alias); err != nil {
		t.Fatal(err)
	}
	throughAlias, err := Find(home, alias)
	if err != nil {
		t.Fatal(err)
	}
	if throughAlias != d {
		t.Fatalf("realpath mismatch: %+v / %+v", throughAlias, d)
	}
}
func TestMissingProjectAndHomeCreationGuard(t *testing.T) {
	home := t.TempDir()
	d, err := Find(home, home)
	if err != nil {
		t.Fatal(err)
	}
	if d.Project != "" {
		t.Fatalf("unexpected project: %+v", d)
	}
	if _, err := d.Path(Ref{"project", "new"}, true); err == nil {
		t.Fatal("created project at HOME")
	}
	path, err := d.Path(Ref{"project", "new"}, false)
	if err == nil || protocol.FromError(err).Code != protocol.CodeProfileNotFound {
		t.Fatalf("missing project at HOME: %v", err)
	}
	if path != filepath.Join(d.Home, ".w2x", "profiles", "new.json") {
		t.Fatal(path)
	}
}
func TestUnsafeDirectories(t *testing.T) {
	for _, part := range []string{".w2x", "profiles"} {
		t.Run(part, func(t *testing.T) {
			home := t.TempDir()
			cwd := t.TempDir()
			target := t.TempDir()
			p := filepath.Join(cwd, ".w2x")
			if part == "profiles" {
				mkdir(t, p)
				p = filepath.Join(p, "profiles")
			}
			if err := os.Symlink(target, p); err != nil {
				t.Fatal(err)
			}
			if _, err := Find(home, cwd); err == nil {
				t.Fatal("followed directory symlink")
			}
		})
	}
}
func TestParse(t *testing.T) {
	for _, raw := range []string{"default", "", "global/", "local/x", "global/../x", "project/X", "global/a/b"} {
		if _, err := Parse(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	for _, raw := range []string{"global/default", "project/team-1"} {
		ref, err := Parse(raw)
		if err != nil || ref.String() != raw {
			t.Fatalf("%q: %+v %v", raw, ref, err)
		}
	}
}
