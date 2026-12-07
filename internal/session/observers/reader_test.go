package observers

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"w2x/internal/process"
	"w2x/internal/storage"
	"w2x/internal/testutil/processenv"
)

// TestReaderClassifiesEntries 覆盖 alive/gone 的判定与 corrupt 的分类。
func TestReaderClassifiesEntries(t *testing.T) {
	paths := testPaths(t)
	liveState := validState()
	writeStateFile(t, paths, testSessionID, testObservationID, mustEncode(t, liveState))

	otherID := "70000000-0000-4000-8000-000000000004"
	otherState := validState()
	otherState.ObservationID = otherID
	writeStateFile(t, paths, testSessionID, otherID, mustEncode(t, otherState))

	cases := map[string]struct {
		observation process.Observation
		status      Status
		reason      Reason
	}{
		"alive":        {observation: process.Live(testStartID, process.PrecisionTick), status: StatusAlive},
		"gone-missing": {observation: process.Missing(), status: StatusGone, reason: ReasonProcessMissing},
		"gone-reused":  {observation: process.Live(testOtherStartID, process.PrecisionTick), status: StatusGone, reason: ReasonProcessReused},
		"gone-unknown": {observation: process.Unknown(process.ReasonPermissionDenied), status: StatusGone, reason: ReasonProcessIdentityUnknown},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			reader := newTestReader(t, paths, fakeIdentity{observation: testCase.observation})
			entries, err := reader.Read(testSessionID)
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			if len(entries) != 2 {
				t.Fatalf("entries = %d", len(entries))
			}
			for _, entry := range entries {
				if entry.Status != testCase.status || entry.Reason != testCase.reason {
					t.Fatalf("%s: status/reason = %s/%s", entry.ObservationID, entry.Status, entry.Reason)
				}
				if entry.State == nil {
					t.Fatalf("%s: parsed entries must carry their content", entry.ObservationID)
				}
			}
		})
	}
}

// TestReaderReportsCorruptEntries 覆盖严格解析：损坏文件如实报告，不跳过也不删除。
func TestReaderReportsCorruptEntries(t *testing.T) {
	paths := testPaths(t)
	directory, err := paths.ObserversDirectory(testSessionID)
	if err != nil {
		t.Fatalf("ObserversDirectory: %v", err)
	}
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// 合法文件作为对照。
	writeStateFile(t, paths, testSessionID, testObservationID, mustEncode(t, validState()))

	unknownVersion := "70000000-0000-4000-8000-000000000010"
	writeStateFile(t, paths, testSessionID, unknownVersion,
		[]byte(`{"schemaVersion":2,"observationId":"`+unknownVersion+`"}`))

	unknownFieldID := "70000000-0000-4000-8000-000000000011"
	data := string(mustEncode(t, validState()))
	data = replaceOnce(data, `"observationId":"`+testObservationID+`"`, `"observationId":"`+unknownFieldID+`"`)
	data = replaceOnce(data, `"phase"`, `"unexpected":1,"phase"`)
	writeStateFile(t, paths, testSessionID, unknownFieldID, []byte(data))

	tooLargeID := "70000000-0000-4000-8000-000000000012"
	target := writeStateFile(t, paths, testSessionID, tooLargeID, []byte("{}"))
	large := make([]byte, MaxStateBytes+1)
	for index := range large {
		large[index] = 'x'
	}
	if err := os.WriteFile(target, large, 0o600); err != nil {
		t.Fatalf("write oversize: %v", err)
	}

	modeID := "70000000-0000-4000-8000-000000000013"
	modePath := writeStateFile(t, paths, testSessionID, modeID, mustEncode(t, validState()))
	if err := os.Chmod(modePath, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	sessionMismatchID := "70000000-0000-4000-8000-000000000014"
	mismatch := validState()
	mismatch.ObservationID = sessionMismatchID
	mismatch.SessionID = "70000000-0000-4000-8000-0000000000aa"
	writeStateFile(t, paths, testSessionID, sessionMismatchID, mustEncode(t, mismatch))

	observationMismatchID := "70000000-0000-4000-8000-000000000015"
	observationMismatch := validState()
	observationMismatch.ObservationID = "70000000-0000-4000-8000-0000000000bb"
	writeStateFile(t, paths, testSessionID, observationMismatchID, mustEncode(t, observationMismatch))

	// 非 uuid 文件名：只能是本包之外的写者。
	if err := os.WriteFile(filepath.Join(directory, "notes.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatalf("write notes: %v", err)
	}
	// 符号链接：指向一份合法文档，也必须按损坏报告且不跟随。
	symlinkID := "70000000-0000-4000-8000-000000000016"
	symlinkTarget := filepath.Join(directory, symlinkID+".json")
	validTarget, err := paths.ObserversFile(testSessionID, testObservationID)
	if err != nil {
		t.Fatalf("ObserversFile: %v", err)
	}
	if err := os.Symlink(validTarget, symlinkTarget); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	reader := newTestReader(t, paths, fakeIdentity{observation: process.Live(testStartID, process.PrecisionTick)})
	entries, err := reader.Read(testSessionID)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	got := map[string]Entry{}
	for _, entry := range entries {
		key := entry.ObservationID
		if key == "" {
			key = "<invalid>"
		}
		got[key] = entry
	}
	expect := map[string]Reason{
		testObservationID:     "",
		unknownVersion:        ReasonSchemaUnsupported,
		unknownFieldID:        ReasonDocumentInvalid,
		tooLargeID:            ReasonFileTooLarge,
		modeID:                ReasonFileModeInvalid,
		sessionMismatchID:     ReasonSessionIDMismatch,
		observationMismatchID: ReasonObservationIDMismatch,
		symlinkID:             ReasonFileNotRegular,
		"<invalid>":           ReasonFileNameInvalid,
	}
	for id, reason := range expect {
		entry, present := got[id]
		if !present {
			t.Fatalf("entry %s is missing from the report (got %v)", id, keysOf(got))
		}
		if reason == "" {
			if entry.Status != StatusAlive {
				t.Fatalf("%s: status = %s (%s)", id, entry.Status, entry.Reason)
			}
			continue
		}
		if entry.Status != StatusCorrupt || entry.Reason != reason {
			t.Fatalf("%s: status/reason = %s/%s, want corrupt/%s", id, entry.Status, entry.Reason, reason)
		}
	}
	// 损坏文件必须原地保留：stats 只读，清理属于 `session kill`。
	for _, id := range []string{tooLargeID, modeID, symlinkID} {
		path := filepath.Join(directory, id+".json")
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("%s must be left in place: %v", id, err)
		}
	}
}

// TestReaderEmptyAndUnsafeDirectories 覆盖不存在、符号链接与条目超限的目录。
func TestReaderEmptyAndUnsafeDirectories(t *testing.T) {
	paths := testPaths(t)
	reader := newTestReader(t, paths, fakeIdentity{observation: process.Live(testStartID, process.PrecisionTick)})
	entries, err := reader.Read(testSessionID)
	if err != nil || len(entries) != 0 {
		t.Fatalf("missing directory: entries=%v err=%v", entries, err)
	}

	// 目录被换成符号链接：fail closed，不跟随。
	target := t.TempDir()
	observersRoot := paths.ObserversRoot()
	if err := os.MkdirAll(observersRoot, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	directory := filepath.Join(observersRoot, testSessionID)
	if err := os.Symlink(target, directory); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if _, err := reader.Read(testSessionID); !errors.Is(err, ErrDirectoryInvalid) {
		t.Fatalf("err = %v, want ErrDirectoryInvalid", err)
	}
	if err := os.Remove(directory); err != nil {
		t.Fatalf("remove symlink: %v", err)
	}

	// 条目数超过上限：报错而不是继续扫描。
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for index := 0; index < MaxDirectoryEntries+1; index++ {
		name := filepath.Join(directory, "junk-"+string(rune('a'+index%26))+string(rune('a'+index/26))+".txt")
		if err := os.WriteFile(name, []byte("{}"), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	if _, err := reader.Read(testSessionID); !errors.Is(err, ErrDirectoryLimitExceeded) {
		t.Fatalf("err = %v, want ErrDirectoryLimitExceeded", err)
	}
}

// TestReaderUsesRealProcessIdentity 用真实身份判定 alive/gone。
//
// 平台内核数据不可读时跳过（ADR/契约 §7 执行环境限制），
// 不在生产代码里引入测试专用身份实现。
func TestReaderUsesRealProcessIdentity(t *testing.T) {
	if err := processenv.IdentityError(); err != nil {
		t.Skipf("platform process data unavailable: %v", err)
	}
	identity := process.New(process.Options{})
	self := identity.Observe(os.Getpid())
	if self.Status != process.StatusLive {
		t.Fatalf("own process identity = %+v", self)
	}
	paths := testPaths(t)
	alive := validState()
	alive.Process = ProcessIdentity{PID: os.Getpid(), ProcessStartID: self.ProcessStartID}
	writeStateFile(t, paths, testSessionID, testObservationID, mustEncode(t, alive))

	// 一个已经退出的进程：Run 返回后它的 PID 必然不再对应同一个进程。
	deadPID := exitedPID(t)
	gone := validState()
	gone.ObservationID = "70000000-0000-4000-8000-000000000020"
	gone.Process = ProcessIdentity{PID: deadPID, ProcessStartID: self.ProcessStartID}
	writeStateFile(t, paths, testSessionID, gone.ObservationID, mustEncode(t, gone))

	reader, err := NewReader(ReaderDeps{Paths: paths, Identity: identity})
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	entries, err := reader.Read(testSessionID)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	byID := map[string]Entry{}
	for _, entry := range entries {
		byID[entry.ObservationID] = entry
	}
	if entry := byID[testObservationID]; entry.Status != StatusAlive {
		t.Fatalf("self observer status = %s (%s)", entry.Status, entry.Reason)
	}
	if entry := byID[gone.ObservationID]; entry.Status != StatusGone || entry.Reason != ReasonProcessMissing {
		t.Fatalf("exited observer status = %s (%s)", entry.Status, entry.Reason)
	}
}

// newTestReader 构造使用指定身份端口的 reader。
func newTestReader(t *testing.T, paths storage.Paths, identity process.Identity) *Reader {
	t.Helper()
	reader, err := NewReader(ReaderDeps{Paths: paths, Identity: identity})
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	return reader
}

// replaceOnce 替换第一处子串；找不到即失败，避免夹具静默失效。
func replaceOnce(source, from, to string) string {
	index := indexOf(source, from)
	if index < 0 {
		panic("observers test fixture: pattern not found: " + from)
	}
	return source[:index] + to + source[index+len(from):]
}

// indexOf 是 strings.Index 的内联版本，避免为测试再引入一个依赖。
func indexOf(source, pattern string) int {
	for index := 0; index+len(pattern) <= len(source); index++ {
		if source[index:index+len(pattern)] == pattern {
			return index
		}
	}
	return -1
}

// keysOf 返回 map 的键，仅用于失败信息。
func keysOf(entries map[string]Entry) []string {
	keys := make([]string, 0, len(entries))
	for key := range entries {
		keys = append(keys, key)
	}
	return keys
}

// exitedPID 启动一个立即退出的进程并返回它已经不再使用的 PID。
//
// 用真实进程而不是猜一个大 PID：后者可能正好被系统复用，gone 断言就会偶发失败。
func exitedPID(t *testing.T) int {
	t.Helper()
	command := exec.Command("/usr/bin/true")
	if err := command.Start(); err != nil {
		t.Fatalf("start true: %v", err)
	}
	pid := command.Process.Pid
	if err := command.Wait(); err != nil {
		t.Fatalf("wait true: %v", err)
	}
	return pid
}
