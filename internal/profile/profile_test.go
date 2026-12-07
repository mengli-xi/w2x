package profile

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"w2x/internal/config"
	"w2x/internal/config/rules"
	"w2x/internal/process"
	"w2x/internal/profile/discovery"
	"w2x/internal/protocol"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

func fixture(t *testing.T) (*Store, discovery.Ref) {
	t.Helper()
	s, err := New(context.Background(), t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.Locks = testLocker(t, s.Dirs.Home)
	return s, discovery.Ref{Level: "global", Name: "default"}
}
func code(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || protocol.FromError(err).Code != want {
		t.Fatalf("got %v want %s", err, want)
	}
}
func mustCreate(t *testing.T, s *Store, r discovery.Ref) Result {
	t.Helper()
	result, _, err := s.Create(r)
	if err != nil {
		t.Fatalf("%+v details=%+v cause=%v", err, protocol.FromError(err).Details, protocol.FromError(err).Unwrap())
	}
	if !result.Changed {
		t.Fatal("create unchanged")
	}
	return result
}
func write(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestStrictFileReadFailClosed(t *testing.T) {
	invalid := []string{
		`{"schemaVersion":2,"rules":[],"values":{}}`,
		`{"schemaVersion":1,"rules":[],"values":{},"unknown":1}`,
		`{"schemaVersion":1,"rules":[],"values":{},"values":{}}`,
		`{"schemaVersion":1,"rules":[{"name":"a","value":"x","sequence":1}],"values":{}}`,
		`{"schemaVersion":1,"rules":[{"name":"a","value":"x","priority":null}],"values":{}}`,
		`{"schemaVersion":1,"rules":[{"name":"a","value":"x","priority":1000}],"values":{}}`,
		`{"schemaVersion":1,"rules":[{"name":"a","value":"x"},{"name":"a","value":"y"}],"values":{}}`,
		`{"schemaVersion":1,"rules":[],"values":{"a":"x","a":"y"}}`,
		`{"schemaVersion":1,"rules":[],"values":{"a":null}}`,
		`{"schemaVersion":1,"rules":[],"values":{"a":"\ud800"}}`,
		`{"schemaVersion":1,"rules":[],"values":{"a":"\udc00"}}`,
		`{"schemaVersion":1,"rules":null,"values":{}}`,
		`{"schemaVersion":1,"rules":[],"values":{}} {}`,
		`{"schemaVersion":1,"rules":[],"values":{"a":"` + string([]byte{0xff}) + `"}}`,
	}
	for i, raw := range invalid {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			s, r := fixture(t)
			created := mustCreate(t, s, r)
			write(t, created.Path, []byte(raw))
			_, err := s.Read(r)
			code(t, err, protocol.CodeProfileCorrupt)
			if protocol.FromError(err).Details["path"] != created.Path {
				t.Fatal("missing safe path")
			}
			_, _, err = s.EditRules(r, RuleEditInput{Operation: "clear"})
			code(t, err, protocol.CodeProfileCorrupt)
			b, err := os.ReadFile(created.Path)
			if err != nil || string(b) != raw {
				t.Fatal("corrupt file was overwritten")
			}
		})
	}
	s, r := fixture(t)
	created := mustCreate(t, s, r)
	write(t, created.Path, []byte(`{"schemaVersion":1,"rules":[{"name":"z","value":"x"},{"name":"a","value":"y","priority":0}],"values":{"a":"\ud83d\ude00","b":"\\ud800"}}`))
	snap, err := s.Read(r)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Content.Rules[0].Name != "z" || snap.Content.Rules[0].Priority != 500 || snap.Content.Values["a"] != "😀" {
		t.Fatalf("defaults/order/Unicode: %+v", snap.Content)
	}
}

func TestUnsafeFileAndListPolicy(t *testing.T) {
	for _, kind := range []string{"symlink", "directory", "mode"} {
		t.Run(kind, func(t *testing.T) {
			s, r := fixture(t)
			created := mustCreate(t, s, r)
			if err := os.Remove(created.Path); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "symlink":
				other := filepath.Join(t.TempDir(), "other")
				write(t, other, []byte("secret"))
				if err := os.Symlink(other, created.Path); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(created.Path, 0700); err != nil {
					t.Fatal(err)
				}
			case "mode":
				write(t, created.Path, []byte(`{}`))
				if err := os.Chmod(created.Path, 0664); err != nil {
					t.Fatal(err)
				}
			}
			_, err := s.Read(r)
			code(t, err, protocol.CodeProfileCorrupt)
			_, err = s.List()
			code(t, err, protocol.CodeProfileCorrupt)
		})
	}
	s, r := fixture(t)
	items, err := s.List()
	if err != nil || len(items) != 0 {
		t.Fatalf("missing dirs: %v %v", items, err)
	}
	created := mustCreate(t, s, r)
	write(t, filepath.Join(filepath.Dir(created.Path), "ignored.txt"), []byte("bad"))
	items, err = s.List()
	if err != nil || len(items) != 1 {
		t.Fatalf("list non-json: %v %v", items, err)
	}
}

func TestCRUDPriorityNoopAndPrefixBoundary(t *testing.T) {
	s, r := fixture(t)
	_, err := s.Read(r)
	code(t, err, protocol.CodeProfileNotFound)
	_, _, err = s.EditRules(r, RuleEditInput{Operation: "clear"})
	code(t, err, protocol.CodeProfileNotFound)
	created := mustCreate(t, s, r)
	_, _, err = s.Create(r)
	code(t, err, protocol.CodeProfileExists)
	prefix := r.Level + "." + r.Name + "."
	name := strings.Repeat("x", 64-len(prefix))
	result, _, err := s.EditRules(r, RuleEditInput{Operation: "add", Name: name, Value: "x"})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = s.EditRules(r, RuleEditInput{Operation: "add", Name: name + "x", Value: "y"})
	code(t, err, "RULE_NAME_INVALID")
	details := protocol.FromError(err).Details
	if details["prefix"] != prefix || details["maxLength"] != 64-len(prefix) {
		t.Fatalf("prefix details: %v", details)
	}
	before, err := os.Stat(created.Path)
	if err != nil {
		t.Fatal(err)
	}
	updated, _, err := s.EditRules(r, RuleEditInput{Operation: "update", Name: name, Value: "x"})
	if err != nil || updated.Changed {
		t.Fatalf("no-op: %+v %v", updated, err)
	}
	after, err := os.Stat(created.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) || result.Digest != updated.Digest {
		t.Fatal("no-op rewrote file")
	}
	p := 900
	_, _, err = s.EditRules(r, RuleEditInput{Operation: "add", Name: "z", Value: "z", Priority: &p})
	if err != nil {
		t.Fatal(err)
	}
	p = 700
	updated, _, err = s.EditRules(r, RuleEditInput{Operation: "update", Name: name, Value: "v", Priority: &p})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Content.Rules[0].Name != name || updated.Content.Rules[0].Priority != 700 || updated.Show().Rules[0].Name != "z" {
		t.Fatalf("order/priority: %+v", updated.Content)
	}
	updated, _, err = s.EditRules(r, RuleEditInput{Operation: "update", Name: name, Value: "vv"})
	if err != nil || updated.Content.Rules[0].Priority != 700 {
		t.Fatalf("preserve: %v %v", updated, err)
	}
	for _, operation := range []string{"add", "update"} {
		res, _, err := s.EditValue(r, ValueEditInput{Operation: operation, Name: "flags", Value: "a\r\nb"})
		if err != nil {
			t.Fatal(err)
		}
		if operation == "update" && res.Changed {
			t.Fatal("value no-op changed")
		}
	}
	snap, err := s.Read(r)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Content.Values["flags"] != "a\nb" {
		t.Fatal(snap.Content)
	}
	b, err := os.ReadFile(created.Path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "sequence") || strings.Contains(string(b), "updatedAt") {
		t.Fatalf("domain metadata leaked: %s", b)
	}
	for _, path := range []string{filepath.Dir(created.Path), filepath.Dir(filepath.Dir(created.Path))} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0700 {
			t.Fatalf("dir permission: %v %v", info, err)
		}
	}
	info, err := os.Stat(created.Path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("file permission: %v %v", info, err)
	}
	removed, _, err := s.Remove(r, false)
	if err != nil || !removed.Changed || removed.Digest != snap.Digest {
		t.Fatalf("remove: %v %v", removed, err)
	}
	if _, err := os.Stat(filepath.Dir(created.Path)); err != nil {
		t.Fatal("removed parent dir")
	}
	_, _, err = s.Remove(r, false)
	code(t, err, protocol.CodeProfileNotFound)
}

func TestApplyAndSaveMerge(t *testing.T) {
	s, r := fixture(t)
	mustCreate(t, s, r)
	apply, err := rules.ParseApplyJSON([]byte(`{"z":"z","a":"a"}`))
	if err != nil {
		t.Fatal(err)
	}
	res, _, err := s.EditRules(r, RuleEditInput{Operation: "apply", Apply: apply})
	if err != nil {
		t.Fatal(err)
	}
	if res.Content.Rules[0].Name != "z" || res.Content.Rules[1].Name != "a" {
		t.Fatal(res.Content)
	}
	p := 900
	_, _, err = s.EditRules(r, RuleEditInput{Operation: "update", Name: "z", Value: "old", Priority: &p})
	if err != nil {
		t.Fatal(err)
	}
	merge, err := rules.ParseApplyJSON([]byte(`{"z":"new","n":"n"}`))
	if err != nil {
		t.Fatal(err)
	}
	res, _, err = s.EditRules(r, RuleEditInput{Operation: "apply", Apply: merge, Merge: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Content.Rules[0] != (Rule{"z", "new", 900}) || res.Content.Rules[2].Name != "n" {
		t.Fatal(res.Content)
	}
	incoming := Content{1, []Rule{{"n", "NN", 123}, {"z", "ZZ", 456}, {"b", "BB", 789}}, map[string]string{"v": "new"}}
	saved, _, err := s.Save(r, incoming, true)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(saved.Content.Rules) != fmt.Sprint([]Rule{{"z", "ZZ", 456}, {"a", "a", 500}, {"n", "NN", 123}, {"b", "BB", 789}}) {
		t.Fatal(saved.Content)
	}
	saved, _, err = s.Save(r, incoming, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved.Content.Rules) != 3 || saved.Content.Rules[0].Name != "n" {
		t.Fatal(saved.Content)
	}
	saved, _, err = s.Save(r, incoming, false)
	if err != nil || saved.Changed {
		t.Fatalf("save no-op: %v %v", saved, err)
	}
	ref := discovery.Ref{Level: "project", Name: "created"}
	saved, _, err = s.Save(ref, incoming, false)
	if err != nil || !saved.Changed {
		t.Fatalf("save missing project: %v %v", saved, err)
	}
	found, err := discovery.Find(s.Dirs.Home, s.Dirs.CWD)
	if err != nil || found.Project != filepath.Dir(saved.Path) {
		t.Fatalf("project create discovery: %+v %v", found, err)
	}
	if entries, err := os.ReadDir(filepath.Join(s.Dirs.CWD, ".w2x")); err != nil || len(entries) != 1 || entries[0].Name() != "profiles" {
		t.Fatalf("locks polluted project: %v %v", entries, err)
	}
}

func TestConcurrentReadModifyWrite(t *testing.T) {
	s, r := fixture(t)
	mustCreate(t, s, r)
	// 这里验证 Store 把整个读改写放在锁内，不测试真实闸门的 10 s 等待预算。
	// 进程内互斥无墙钟截止；真实排队与超时由 storage/lock 及 ProfileProcessQueue 集成测试负责。
	serial := &serialProfileLocks{}
	s.Locks = serial
	const writers = 8
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			other, err := New(context.Background(), s.Dirs.Home, s.Dirs.CWD)
			if err == nil {
				other.Locks = s.Locks
				_, _, err = other.EditRules(r, RuleEditInput{Operation: "add", Name: fmt.Sprintf("r%d", i), Value: "x"})
			}
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	snap, err := s.Read(r)
	if err != nil || len(snap.Content.Rules) != writers {
		t.Fatalf("lost update: %v %v", snap.Content, err)
	}
	if serial.acquired != writers || serial.released != writers {
		t.Fatalf("lock acquire/release=%d/%d want %d", serial.acquired, serial.released, writers)
	}
	path, _ := s.Dirs.Path(r, false)
	paths, _ := storage.NewPaths(s.Dirs.Home)
	lockPath, err := paths.LockDirectory(storage.ProfileLockResource(path))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(lockPath, paths.LocksRoot()+string(os.PathSeparator)) {
		t.Fatal(lockPath)
	}
}

func TestFileSizeReadAndWriteBoundary(t *testing.T) {
	s, r := fixture(t)
	created := mustCreate(t, s, r)
	empty, _, err := Encode(Empty())
	if err != nil {
		t.Fatal(err)
	}
	exact := append(empty, []byte(strings.Repeat(" ", config.ProfileFileBytes-len(empty)))...)
	write(t, created.Path, exact)
	if _, err := s.Read(r); err != nil {
		t.Fatalf("exact read bound: %v", err)
	}
	write(t, created.Path, append(exact, ' '))
	_, err = s.Read(r)
	code(t, err, protocol.CodeProfileCorrupt)
	// HTML 转义不计入 domain JSONBytes，却计入实际文件，两个合法 1 MiB 集合也可能写出超过 4 MiB。
	c := Empty()
	for i := 0; i < 15; i++ {
		c.Rules = append(c.Rules, Rule{fmt.Sprintf("r%d", i), strings.Repeat("<", 64*1024), 500})
	}
	c.Values["v"] = strings.Repeat("<", 500*1024)
	c, err = Normalize(c, r)
	if err != nil {
		t.Fatalf("domain should accept: %v", err)
	}
	_, _, err = Encode(c)
	code(t, err, "RULE_LIMIT_EXCEEDED")
	// 原始文件可不用 HTML 转义，读取按原始字节限额；no-op 不能为了规范重编码而失败或写盘。
	var plain bytes.Buffer
	encoder := json.NewEncoder(&plain)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(c); err != nil {
		t.Fatal(err)
	}
	if plain.Len() > config.ProfileFileBytes {
		t.Fatal("fixture exceeds raw read limit")
	}
	write(t, created.Path, plain.Bytes())
	if _, err := s.Read(r); err != nil {
		t.Fatalf("valid unescaped file: %v", err)
	}
	unchanged, _, err := s.Save(r, c, false)
	if err != nil || unchanged.Changed {
		t.Fatalf("unescaped no-op: %+v %v", unchanged, err)
	}
	c.Values["v"] += "x"
	_, _, err = s.Save(r, c, false)
	code(t, err, "RULE_LIMIT_EXCEEDED")
	// 构造恰好 4 MiB 与多一个字节的编码；仍须通过两个原 domain 聚合上限。
	c = Empty()
	c.Values["v"] = strings.Repeat("a", 500*1024)
	for i := 0; i < 15; i++ {
		c.Rules = append(c.Rules, Rule{fmt.Sprintf("r%d", i), strings.Repeat("a", 64*1024), 500})
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	delta := config.ProfileFileBytes - len(raw) - 1
	for i := range c.Rules {
		n := delta / 5
		if n > len(c.Rules[i].Value) {
			n = len(c.Rules[i].Value)
		}
		c.Rules[i].Value = strings.Repeat("<", n) + c.Rules[i].Value[n:]
		delta -= n * 5
	}
	c.Values["v"] += strings.Repeat("a", delta)
	c, err = Normalize(c, r)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := Encode(c)
	if err != nil || len(b) != config.ProfileFileBytes {
		t.Fatalf("exact encode bound: %d %v", len(b), err)
	}
	if _, err := Decode(b, r); err != nil {
		t.Fatalf("own encoding unreadable: %v", err)
	}
	c.Values["v"] += "a"
	_, _, err = Encode(c)
	code(t, err, "RULE_LIMIT_EXCEEDED")
	// 写入路径必须真正执行该检查，不能仅测试 Encode。
	write(t, created.Path, empty)
	_, _, err = s.Save(r, c, false)
	code(t, err, "RULE_LIMIT_EXCEEDED")
	after, err := os.ReadFile(created.Path)
	if err != nil || string(after) != string(empty) {
		t.Fatal("oversize changed target")
	}
}

// testIdentity 保持真实 token 文法和 comparator，但不调用沙箱禁止的 ps。
type testIdentity struct{}

func (testIdentity) Observe(int) process.Observation {
	return process.Live("linux-proc-v1:eae98c4a-4cbc-4f76-8b97-8a9fe41777d5:42", process.PrecisionTick)
}
func (testIdentity) Compare(expected string, o process.Observation) process.Comparison {
	return process.New(process.Options{Platform: "linux"}).Compare(expected, o)
}
func testLocker(t *testing.T, home string) *lock.Locker {
	t.Helper()
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatal(err)
	}
	l, err := lock.New(lock.Options{Paths: paths, Identity: testIdentity{}})
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func TestProjectExistingDirectoryModesAndMissingEdit(t *testing.T) {
	s, _ := fixture(t)
	ref := discovery.Ref{Level: "project", Name: "team"}
	for _, p := range []string{filepath.Join(s.Dirs.CWD, ".w2x"), filepath.Join(s.Dirs.CWD, ".w2x", "profiles")} {
		if err := os.Mkdir(p, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0755); err != nil {
			t.Fatal(err)
		}
	}
	r := mustCreate(t, s, ref)
	for _, p := range []string{filepath.Dir(r.Path), filepath.Dir(filepath.Dir(r.Path))} {
		info, err := os.Stat(p)
		if err != nil || info.Mode().Perm() != 0755 {
			t.Fatalf("changed project directory mode: %v %v", info, err)
		}
	}
	_, _, err := s.EditValue(discovery.Ref{Level: "project", Name: "missing"}, ValueEditInput{Operation: "add", Name: "v", Value: "x"})
	code(t, err, protocol.CodeProfileNotFound)
}

func TestCancelledProfileLockWait(t *testing.T) {
	s, r := fixture(t)
	mustCreate(t, s, r)
	path, _ := s.Dirs.Path(r, false)
	owner, err := s.Locks.Acquire(storage.ProfileLockResource(path), lock.OperationProfileMutate, "10000000-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Locks.Release(owner)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	paths, _ := storage.NewPaths(s.Dirs.Home)
	contender, err := lock.New(lock.Options{Paths: paths, Identity: testIdentity{}, WaitContext: ctx})
	if err != nil {
		t.Fatal(err)
	}
	s.Locks = contender
	_, _, err = s.EditRules(r, RuleEditInput{Operation: "add", Name: "a", Value: "x"})
	code(t, err, protocol.CodeCancelled)
	snapshot, err := s.Read(r)
	if err != nil || len(snapshot.Content.Rules) != 0 {
		t.Fatalf("cancelled mutation changed target: %+v %v", snapshot, err)
	}
}

func TestCheckoutPermissionsAndForceRecovery(t *testing.T) {
	s, r := fixture(t)
	created := mustCreate(t, s, r)
	if err := os.Chmod(created.Path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Read(r); err != nil {
		t.Fatalf("checkout mode rejected: %v", err)
	}
	same, _, err := s.EditRules(r, RuleEditInput{Operation: "clear"})
	if err != nil || same.Changed {
		t.Fatalf("readable no-op: %+v %v", same, err)
	}
	info, err := os.Stat(created.Path)
	if err != nil || info.Mode().Perm() != 0644 {
		t.Fatal("no-op changed checkout permissions")
	}
	if _, _, err := s.EditRules(r, RuleEditInput{Operation: "add", Name: "x", Value: "x"}); err != nil {
		t.Fatal(err)
	}
	info, err = os.Stat(created.Path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("writer did not publish 0600")
	}
	write(t, created.Path, []byte("{broken"))
	if err := os.Chmod(created.Path, 0644); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.Create(r)
	code(t, err, protocol.CodeProfileExists)
	_, _, err = s.Remove(r, false)
	code(t, err, protocol.CodeProfileCorrupt)
	if len(protocol.FromError(err).Hints) != 1 {
		t.Fatal("missing force recovery hint")
	}
	removed, _, err := s.Remove(r, true)
	if err != nil || !removed.Changed || !removed.Invalid || removed.Digest != "" {
		t.Fatalf("forced recovery: %+v %v", removed, err)
	}
	b, err := json.Marshal(removed.Data())
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]any
	if err := json.Unmarshal(b, &data); err != nil {
		t.Fatal(err)
	}
	if _, ok := data["digest"]; ok {
		t.Fatalf("invented digest: %s", b)
	}
	if data["invalid"] != true {
		t.Fatalf("missing invalid fact: %s", b)
	}
	if _, err := os.Lstat(created.Path); !os.IsNotExist(err) {
		t.Fatal("forced remove left file")
	}
	for _, mode := range []os.FileMode{0664, 0602, 0666} {
		write(t, created.Path, []byte("bad"))
		if err := os.Chmod(created.Path, mode); err != nil {
			t.Fatal(err)
		}
		_, _, err = s.Remove(r, true)
		code(t, err, protocol.CodeProfileCorrupt)
		if _, err := os.Lstat(created.Path); err != nil {
			t.Fatal("force removed unsafe permissions")
		}
		if err := os.Chmod(created.Path, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(created.Path); err != nil {
			t.Fatal(err)
		}
	}
	other := filepath.Join(t.TempDir(), "target")
	write(t, other, []byte("bad"))
	if err := os.Symlink(other, created.Path); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.Remove(r, true)
	code(t, err, protocol.CodeProfileCorrupt)
	if _, err := os.Lstat(created.Path); err != nil {
		t.Fatal("force removed symlink")
	}
	if err := os.Remove(created.Path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(created.Path, 0700); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.Remove(r, true)
	code(t, err, protocol.CodeProfileCorrupt)
	if info, err := os.Stat(created.Path); err != nil || !info.IsDir() {
		t.Fatal("force removed directory")
	}
}

func TestProjectAtHomeNeverAliasesGlobal(t *testing.T) {
	home := t.TempDir()
	s, err := New(context.Background(), home, home)
	if err != nil {
		t.Fatal(err)
	}
	s.Locks = testLocker(t, s.Dirs.Home)
	global := discovery.Ref{Level: "global", Name: "default"}
	created := mustCreate(t, s, global)
	project := discovery.Ref{Level: "project", Name: "default"}
	_, err = s.Read(project)
	code(t, err, protocol.CodeProfileNotFound)
	_, _, err = s.EditRules(project, RuleEditInput{Operation: "clear"})
	code(t, err, protocol.CodeProfileNotFound)
	_, _, err = s.Remove(project, true)
	code(t, err, protocol.CodeProfileNotFound)
	_, _, err = s.Create(project)
	code(t, err, protocol.CodeArgumentInvalid)
	_, _, err = s.Save(project, Empty(), false)
	code(t, err, protocol.CodeArgumentInvalid)
	snapshot, err := s.Read(global)
	if err != nil || snapshot.Path != created.Path || snapshot.Digest != created.Digest {
		t.Fatalf("project request changed global: %+v %v", snapshot, err)
	}
}
