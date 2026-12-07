package lock

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/storage"
)

const (
	testBootID      = "eae98c4a-4cbc-4f76-8b97-8a9fe41777d5"
	testSessionName = "ios-login"
	testSessionA    = "550e8400-e29b-41d4-a716-446655440000"
	testSessionB    = "550e8400-e29b-41d4-a716-446655440001"
	operationID1    = "10000000-0000-4000-8000-000000000001"
	operationID2    = "10000000-0000-4000-8000-000000000002"
	ownerPID        = 4242
)

// lockBaseTime 是注入时钟的固定“现在”；宽限测试通过调整目录 mtime 而不是真的等待。
var lockBaseTime = time.Date(2026, 7, 11, 0, 0, 0, 0, time.UTC)

// fixedClock 是可注入的固定时钟。
type fixedClock struct{ now time.Time }

func (c fixedClock) Now() time.Time { return c.now }

// testToken 生成 fake identity 使用的 linux scheme token。
func testToken(pid int) string {
	return fmt.Sprintf("linux-proc-v1:%s:%d", testBootID, pid)
}

// fakeIdentity 用内存表模拟进程身份，测试不依赖真实 ps 或 /proc。
type fakeIdentity struct {
	live    map[int]string
	unknown map[int]process.UnknownReason
	missing map[int]bool
}

func (f *fakeIdentity) Observe(pid int) process.Observation {
	if f.missing[pid] {
		return process.Missing()
	}
	if reason, ok := f.unknown[pid]; ok {
		return process.Unknown(reason)
	}
	if token, ok := f.live[pid]; ok {
		return process.Live(token, process.PrecisionTick)
	}
	return process.Unknown(process.ReasonIOFailed)
}

func (f *fakeIdentity) Compare(expected string, observation process.Observation) process.Comparison {
	return compareIdentity.Compare(expected, observation)
}

// compareIdentity 复用真实 comparator，保证测试覆盖的 grammar 行为与生产一致。
var compareIdentity = process.New(process.Options{Platform: "linux"})

// tokenSequence 生成确定性的 UUID v4 序列，便于断言 owner 内容。
type tokenSequence struct {
	mu sync.Mutex
	n  int
}

func (s *tokenSequence) next() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	return fmt.Sprintf("30000000-0000-4000-8000-%012d", s.n), nil
}

// testPaths 返回临时 HOME 下的状态布局。
func testPaths(t *testing.T) storage.Paths {
	t.Helper()
	paths, err := storage.NewPaths(t.TempDir())
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	return paths
}

// newTestLocker 构造带 fake identity 的 Locker；options 可覆盖默认值。
//
// 默认 WaitBudget 为负（只尝试一次）：这些单元测试断言的是“某一次获取的具体结果”，等待会把
// “立即 busy”变成“预算用尽后 busy”，既拖慢套件也掩盖真正的失败原因。需要排队语义的用例显式
// 覆盖 WaitBudget。
func newTestLocker(t *testing.T, paths storage.Paths, identity process.Identity, options func(*Options)) (*Locker, *tokenSequence) {
	t.Helper()
	tokens := &tokenSequence{}
	config := Options{
		IdentityWait: func(context.Context, time.Duration) bool { return true },
		Paths:        paths,
		Clock:        fixedClock{now: lockBaseTime},
		Identity:     identity,
		PID:          ownerPID,
		NewToken:     tokens.next,
		WaitBudget:   -1,
	}
	if options != nil {
		options(&config)
	}
	locker, err := New(config)
	if err != nil {
		t.Fatalf("lock.New: %v", err)
	}
	return locker, tokens
}

// liveIdentity 构造只登记指定 PID/token 的 fake identity。
func liveIdentity(entries map[int]string) *fakeIdentity {
	return &fakeIdentity{live: entries}
}

// fixtureOwner 构造一份 schema 合法的 owner 文档，用于模拟其他进程遗留的锁。
func fixtureOwner(resource storage.LockResource, pid int, token, operationID string) []byte {
	value := &owner{
		SchemaVersion:  ownerSchemaVersion,
		OwnerToken:     "30000000-0000-4000-8000-00000000ffff",
		PID:            pid,
		ProcessStartID: token,
		OperationID:    operationID,
		Operation:      OperationSessionNew,
		Resource:       resource,
		AcquiredAt:     lockBaseTime.Format(ownerTimestampLayout),
	}
	data, err := value.marshal()
	if err != nil {
		panic(err)
	}
	return data
}

// writeLockFixture 直接创建 canonical 锁目录并写入 owner 内容（含损坏内容），用于模拟遗留状态。
func writeLockFixture(t *testing.T, paths storage.Paths, resource storage.LockResource, ownerData []byte, mtime time.Time) string {
	t.Helper()
	lockDir, err := paths.LockDirectory(resource)
	if err != nil {
		t.Fatalf("LockDirectory: %v", err)
	}
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatalf("mkdir lock dir: %v", err)
	}
	if ownerData != nil {
		ownerPath := filepath.Join(lockDir, storage.LockOwnerFileName())
		if err := os.WriteFile(ownerPath, ownerData, 0o600); err != nil {
			t.Fatalf("write owner: %v", err)
		}
		if err := os.Chmod(ownerPath, 0o600); err != nil {
			t.Fatalf("chmod owner: %v", err)
		}
	}
	if !mtime.IsZero() {
		if err := os.Chtimes(lockDir, mtime, mtime); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
	}
	return lockDir
}

// lockPathOf 返回 canonical 锁目录并断言其存在性。
func lockPathOf(t *testing.T, paths storage.Paths, resource storage.LockResource) string {
	t.Helper()
	path, err := paths.LockDirectory(resource)
	if err != nil {
		t.Fatalf("LockDirectory: %v", err)
	}
	return path
}

// requireProtocolError 断言稳定错误码与关键 details。
func requireProtocolError(t *testing.T, err error, code string) *protocol.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %s, got nil", code)
	}
	protocolErr := protocol.FromError(err)
	if protocolErr.Code != code {
		t.Fatalf("code = %s (%v), want %s", protocolErr.Code, err, code)
	}
	return protocolErr
}

// requireNoEntry 断言路径不存在。
func requireNoEntry(t *testing.T, path string) {
	t.Helper()
	info, err := storage.LstatIfPresent(path)
	if err != nil {
		t.Fatalf("lstat %q: %v", path, err)
	}
	if info != nil {
		t.Fatalf("%q still exists", path)
	}
}

func TestAcquireWritesExactOwnerAndReleases(t *testing.T) {
	paths := testPaths(t)
	identity := liveIdentity(map[int]string{ownerPID: testToken(ownerPID)})
	locker, _ := newTestLocker(t, paths, identity, nil)
	resource := storage.SessionNameLockResource(testSessionName)

	handle, err := locker.Acquire(resource, OperationSessionNew, operationID1)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	lockDir := lockPathOf(t, paths, resource)
	dirInfo, err := os.Lstat(lockDir)
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("lock dir mode = %v, %v", dirInfo.Mode(), err)
	}
	ownerPath := filepath.Join(lockDir, storage.LockOwnerFileName())
	ownerInfo, err := os.Lstat(ownerPath)
	if err != nil || ownerInfo.Mode().Perm() != 0o600 {
		t.Fatalf("owner mode = %v, %v", ownerInfo.Mode(), err)
	}
	data, err := os.ReadFile(ownerPath)
	if err != nil {
		t.Fatalf("read owner: %v", err)
	}
	want := fmt.Sprintf(
		`{"schemaVersion":1,"ownerToken":"%s","pid":%d,"processStartId":"%s","operationId":"%s",`+
			`"operation":"session.new","resource":{"kind":"session-name","name":"%s"},"acquiredAt":"%s"}`+"\n",
		handle.OwnerToken, ownerPID, testToken(ownerPID), operationID1, testSessionName,
		lockBaseTime.Format(ownerTimestampLayout),
	)
	if string(data) != want {
		t.Fatalf("owner json =\n%s\nwant\n%s", data, want)
	}
	// 字段顺序也是契约的一部分：解析后的 map 不能替代字节级断言。
	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("owner is not valid JSON: %v", err)
	}

	if err := locker.AssertOwned(handle); err != nil {
		t.Fatalf("AssertOwned: %v", err)
	}
	// 同一个进程再拿一次同一把锁：持有者同时握着该资源的排队闸门，因此竞争者先卡在闸门上，
	// 根本走不到 canonical owner 检查。owner 层的 busy 语义由 TestLiveOwnerWithoutGateIsBusy 用
	// “旧版本进程只写 canonical 不拿闸门”的遗留状态覆盖。
	if _, err := locker.Acquire(resource, OperationSessionAttach, operationID2); err == nil {
		t.Fatal("second acquire in the same process succeeded")
	} else if protocolErr := requireProtocolError(t, err, CodeLocked); protocolErr.Details["reasonCode"] != "QUEUE_GATE_BUSY" {
		t.Fatalf("details = %+v", protocolErr.Details)
	}

	spoofed := *handle
	spoofed.OwnerToken = operationID2
	requireProtocolError(t, locker.AssertOwned(&spoofed), CodeLockLost)
	release := locker.Release(&spoofed)
	if release.Released || release.Reason != ReleaseOwnerMismatch {
		t.Fatalf("spoofed release = %+v", release)
	}
	if _, err := os.Stat(ownerPath); err != nil {
		t.Fatalf("owner file was removed by a mismatched release: %v", err)
	}

	release = locker.Release(handle)
	if !release.Released {
		t.Fatalf("release = %+v", release)
	}
	requireNoEntry(t, lockDir)
	// pending artifact 也必须清理干净。
	artifacts, err := paths.LockArtifactDirectory(resource)
	if err != nil {
		t.Fatalf("LockArtifactDirectory: %v", err)
	}
	entries, err := os.ReadDir(artifacts)
	if err != nil {
		t.Fatalf("read artifacts: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("leftover artifacts: %v", entries)
	}
}

func TestAcquireRequiresPublishingOwnIdentity(t *testing.T) {
	tests := []struct {
		name       string
		identity   process.Identity
		pid        int
		reasonCode string
	}{
		{
			name:       "unknown identity",
			identity:   &fakeIdentity{unknown: map[int]process.UnknownReason{ownerPID: process.ReasonTimeout}},
			reasonCode: string(process.ReasonTimeout),
		},
		{
			name:       "malformed own token",
			identity:   liveIdentity(map[int]string{ownerPID: "linux-proc-v1:" + strings.ToUpper(testBootID) + ":1"}),
			reasonCode: string(process.TokenMalformed),
		},
		{
			name:       "future scheme own token",
			identity:   liveIdentity(map[int]string{ownerPID: "future-proc-v2:opaque"}),
			reasonCode: string(process.TokenUnknownScheme),
		},
		{
			name:       "invalid pid",
			identity:   liveIdentity(map[int]string{ownerPID: testToken(ownerPID)}),
			pid:        -1,
			reasonCode: "INVALID_PID",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			paths := testPaths(t)
			options := func(config *Options) {
				if test.pid != 0 {
					config.PID = test.pid
				}
			}
			locker, _ := newTestLocker(t, paths, test.identity, options)
			resource := storage.AttachmentsLockResource()
			_, err := locker.Acquire(resource, OperationAttachmentReconcile, operationID1)
			protocolErr := requireProtocolError(t, err, CodeProcessIdentityUnavailable)
			if protocolErr.Details["reasonCode"] != test.reasonCode {
				t.Fatalf("details = %+v", protocolErr.Details)
			}
			requireNoEntry(t, lockPathOf(t, paths, resource))
			// 身份不可用时不允许发布任何 owner 或 canonical 目录。
			root := paths.Root()
			if info, statErr := storage.LstatIfPresent(root); statErr == nil && info != nil {
				entries, readErr := os.ReadDir(root)
				if readErr != nil {
					t.Fatalf("read root: %v", readErr)
				}
				for _, entry := range entries {
					if entry.Name() == "locks" {
						t.Fatal("locks root was created before identity was proven")
					}
				}
			}
		})
	}
}

func TestAcquireTreatsLiveOwnerAsBusy(t *testing.T) {
	paths := testPaths(t)
	const otherPID = 1111
	identity := liveIdentity(map[int]string{
		ownerPID: testToken(ownerPID),
		otherPID: testToken(otherPID),
	})
	first, _ := newTestLocker(t, paths, identity, func(config *Options) { config.PID = otherPID })
	resource := storage.SessionLockResource(testSessionA)
	held, err := first.Acquire(resource, OperationSessionNew, operationID1)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	contender, _ := newTestLocker(t, paths, identity, nil)
	_, err = contender.Acquire(resource, OperationSessionAttach, operationID2)
	protocolErr := requireProtocolError(t, err, CodeLocked)
	// 先卡在排队闸门上：第一位持有者仍握着闸门，竞争者还没走到 canonical owner 检查。
	if protocolErr.Details["reasonCode"] != "QUEUE_GATE_BUSY" {
		t.Fatalf("details = %+v", protocolErr.Details)
	}
	// owner 仍然是第一把锁的内容。
	data, readErr := os.ReadFile(filepath.Join(lockPathOf(t, paths, resource), storage.LockOwnerFileName()))
	if readErr != nil {
		t.Fatalf("read owner: %v", readErr)
	}
	if parsed, ok := parseOwner(data); !ok || parsed.OwnerToken != held.OwnerToken {
		t.Fatalf("owner was replaced: %s", data)
	}
	if release := first.Release(held); !release.Released {
		t.Fatalf("release = %+v", release)
	}
}

// TestLiveOwnerWithoutGateIsBusy 覆盖“旧版本进程不拿闸门”的最后防线。
//
// 闸门只消除同时争：如果持有者根本没走闸门（旧版本二进制、外部工具），canonical owner 与 artifact
// 检查仍必须把它判成 busy，绝不能因为闸门空闲就放行第二个 writer。
func TestLiveOwnerWithoutGateIsBusy(t *testing.T) {
	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionA)
	const otherPID = 2222
	identity := liveIdentity(map[int]string{ownerPID: testToken(ownerPID), otherPID: testToken(otherPID)})
	writeLockFixture(t, paths, resource,
		fixtureOwner(resource, otherPID, testToken(otherPID), operationID1), time.Time{})

	locker, _ := newTestLocker(t, paths, identity, nil)
	_, err := locker.Acquire(resource, OperationSessionAttach, operationID2)
	protocolErr := requireProtocolError(t, err, CodeLocked)
	if protocolErr.Details["reasonCode"] != "ACTIVE_OR_INCOMPLETE_OWNER" {
		t.Fatalf("details = %+v", protocolErr.Details)
	}
}

func TestBusyForOwnerIsRealLiveChildProcess(t *testing.T) {
	cmd, stdin := startHelperProcess(t)
	defer func() { _ = cmd.Wait() }()
	defer func() { _ = stdin.Close() }()
	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionA)
	// 用真实存活子进程 PID + 与之匹配的 fake token 模拟另一位持有者。
	writeLockFixture(t, paths, resource,
		fixtureOwner(resource, cmd.Process.Pid, testToken(cmd.Process.Pid), operationID1), time.Time{})
	identity := liveIdentity(map[int]string{
		ownerPID:        testToken(ownerPID),
		cmd.Process.Pid: testToken(cmd.Process.Pid),
	})
	locker, _ := newTestLocker(t, paths, identity, nil)
	_, err := locker.Acquire(resource, OperationSessionAttach, operationID2)
	requireProtocolError(t, err, CodeLocked)
}

func TestReclaimsOwnerWhoseProcessExited(t *testing.T) {
	cmd, stdin := startHelperProcess(t)
	pid := cmd.Process.Pid
	_ = stdin.Close()
	_ = cmd.Wait()

	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionB)
	writeLockFixture(t, paths, resource, fixtureOwner(resource, pid, testToken(pid), operationID1), time.Time{})

	identity := &fakeIdentity{
		live:    map[int]string{ownerPID: testToken(ownerPID)},
		missing: map[int]bool{pid: true},
	}
	locker, _ := newTestLocker(t, paths, identity, nil)
	handle, err := locker.Acquire(resource, OperationSessionNew, operationID2)
	if err != nil {
		t.Fatalf("reclaim acquire: %v", err)
	}
	if handle.OwnerToken == "" {
		t.Fatal("missing owner token")
	}
	data, readErr := os.ReadFile(filepath.Join(lockPathOf(t, paths, resource), storage.LockOwnerFileName()))
	if readErr != nil {
		t.Fatalf("read owner: %v", readErr)
	}
	parsed, ok := parseOwner(data)
	if !ok || parsed.PID != ownerPID || parsed.OperationID != operationID2 {
		t.Fatalf("owner = %s", data)
	}
	if release := locker.Release(handle); !release.Released {
		t.Fatalf("release = %+v", release)
	}
}

func TestDoesNotReclaimUnknownOwnerIdentity(t *testing.T) {
	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionA)
	const otherPID = 2222
	writeLockFixture(t, paths, resource, fixtureOwner(resource, otherPID, testToken(otherPID), operationID1),
		lockBaseTime.Add(-time.Hour))

	identity := &fakeIdentity{
		live:    map[int]string{ownerPID: testToken(ownerPID)},
		unknown: map[int]process.UnknownReason{otherPID: process.ReasonPermissionDenied},
	}
	locker, _ := newTestLocker(t, paths, identity, nil)
	_, err := locker.Acquire(resource, OperationSessionAttach, operationID2)
	protocolErr := requireProtocolError(t, err, CodeLocked)
	if protocolErr.Details["reasonCode"] != "ACTIVE_OR_INCOMPLETE_OWNER" {
		t.Fatalf("details = %+v", protocolErr.Details)
	}
	// unknown 身份即使目录很旧也不能按 mtime 回收。
	data, readErr := os.ReadFile(filepath.Join(lockPathOf(t, paths, resource), storage.LockOwnerFileName()))
	if readErr != nil {
		t.Fatalf("read owner: %v", readErr)
	}
	if parsed, ok := parseOwner(data); !ok || parsed.PID != otherPID {
		t.Fatalf("owner changed: %s", data)
	}
}

func TestDoesNotReclaimWellFormedFutureSchemeOwner(t *testing.T) {
	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionA)
	const otherPID = 3333
	writeLockFixture(t, paths, resource,
		fixtureOwner(resource, otherPID, "future-proc-v2:opaque.payload", operationID1),
		lockBaseTime.Add(-time.Hour))
	locker, _ := newTestLocker(t, paths, liveIdentity(map[int]string{ownerPID: testToken(ownerPID)}), nil)
	_, err := locker.Acquire(resource, OperationSessionAttach, operationID2)
	requireProtocolError(t, err, CodeLocked)
}

func TestIncompleteOwnerGrace(t *testing.T) {
	paths := testPaths(t)
	resource := storage.SessionNameLockResource(testSessionName)
	identity := liveIdentity(map[int]string{ownerPID: testToken(ownerPID)})
	locker, _ := newTestLocker(t, paths, identity, nil)

	for _, test := range []struct {
		name  string
		owner []byte
	}{
		{"missing owner", nil},
		{"corrupt owner", []byte("{not-json}\n")},
		{"unknown schema version", []byte(`{"schemaVersion":2}` + "\n")},
		{"unknown operation label", []byte(`{"schemaVersion":1,"operation":"session.new.extra"}` + "\n")},
	} {
		t.Run(test.name, func(t *testing.T) {
			lockDir := writeLockFixture(t, paths, resource, test.owner, lockBaseTime.Add(-5*time.Second))
			_, err := locker.Acquire(resource, OperationSessionNew, operationID1)
			protocolErr := requireProtocolError(t, err, CodeLocked)
			if protocolErr.Details["reasonCode"] != "ACTIVE_OR_INCOMPLETE_OWNER" {
				t.Fatalf("details = %+v", protocolErr.Details)
			}

			if err := os.Chtimes(lockDir, lockBaseTime.Add(-11*time.Second), lockBaseTime.Add(-11*time.Second)); err != nil {
				t.Fatalf("chtimes: %v", err)
			}
			handle, acquireErr := locker.Acquire(resource, OperationSessionNew, operationID1)
			if acquireErr != nil {
				t.Fatalf("reclaim after grace: %v", acquireErr)
			}
			if release := locker.Release(handle); !release.Released {
				t.Fatalf("release = %+v", release)
			}
			requireNoEntry(t, lockDir)
		})
	}
}

func TestOwnerResourceMustMatchLockPath(t *testing.T) {
	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionA)
	other := storage.SessionLockResource(testSessionB)
	// owner 声明的是另一把锁：不能当成当前锁的有效 owner，只能按宽限回收。
	writeLockFixture(t, paths, resource, fixtureOwner(other, 4444, testToken(4444), operationID1),
		lockBaseTime.Add(-time.Hour))
	locker, _ := newTestLocker(t, paths, liveIdentity(map[int]string{ownerPID: testToken(ownerPID)}), nil)
	handle, err := locker.Acquire(resource, OperationSessionAttach, operationID2)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if release := locker.Release(handle); !release.Released {
		t.Fatalf("release = %+v", release)
	}
}

func TestOversizedOwnerFailsClosed(t *testing.T) {
	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionA)
	oversized := append([]byte(strings.Repeat("x", maxOwnerBytes+1)), '\n')
	writeLockFixture(t, paths, resource, oversized, lockBaseTime.Add(-time.Hour))
	locker, _ := newTestLocker(t, paths, liveIdentity(map[int]string{ownerPID: testToken(ownerPID)}), nil)
	_, err := locker.Acquire(resource, OperationSessionAttach, operationID2)
	protocolErr := requireProtocolError(t, err, CodeStateIOFailed)
	if protocolErr.Details["reasonCode"] != "FILE_TOO_LARGE" {
		t.Fatalf("details = %+v", protocolErr.Details)
	}
	if info, statErr := os.Stat(filepath.Join(lockPathOf(t, paths, resource), storage.LockOwnerFileName())); statErr != nil || info.Size() != int64(maxOwnerBytes+2) {
		t.Fatalf("owner file was modified: %v, %v", info, statErr)
	}
}

func TestSymlinkOwnerFailsClosed(t *testing.T) {
	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionA)
	lockDir := writeLockFixture(t, paths, resource, nil, lockBaseTime.Add(-time.Hour))
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte("do-not-touch"), 0o600); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(lockDir, storage.LockOwnerFileName())); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	locker, _ := newTestLocker(t, paths, liveIdentity(map[int]string{ownerPID: testToken(ownerPID)}), nil)
	_, err := locker.Acquire(resource, OperationSessionAttach, operationID2)
	protocolErr := requireProtocolError(t, err, CodeStateIOFailed)
	if protocolErr.Details["reasonCode"] != "FILE_NOT_REGULAR" {
		t.Fatalf("details = %+v", protocolErr.Details)
	}
	if data, readErr := os.ReadFile(outside); readErr != nil || string(data) != "do-not-touch" {
		t.Fatalf("outside content = %q, %v", data, readErr)
	}
}

func TestReleaseRefusesReplacedOwnerToken(t *testing.T) {
	paths := testPaths(t)
	identity := liveIdentity(map[int]string{ownerPID: testToken(ownerPID)})
	locker, tokens := newTestLocker(t, paths, identity, nil)
	resource := storage.SessionLockResource(testSessionA)
	held, err := locker.Acquire(resource, OperationSessionNew, operationID1)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	_ = tokens

	// 模拟另一个持有者已经替换了 owner（例如锁被回收后重新获取）。
	replacement := &owner{
		SchemaVersion:  ownerSchemaVersion,
		OwnerToken:     "30000000-0000-4000-8000-0000000000aa",
		PID:            5555,
		ProcessStartID: testToken(5555),
		OperationID:    operationID2,
		Operation:      OperationSessionAttach,
		Resource:       resource,
		AcquiredAt:     lockBaseTime.Format(ownerTimestampLayout),
	}
	data, marshalErr := replacement.marshal()
	if marshalErr != nil {
		t.Fatalf("marshal: %v", marshalErr)
	}
	ownerPath := filepath.Join(lockPathOf(t, paths, resource), storage.LockOwnerFileName())
	if err := os.WriteFile(ownerPath, data, 0o600); err != nil {
		t.Fatalf("write owner: %v", err)
	}
	if err := os.Chmod(ownerPath, 0o600); err != nil {
		t.Fatalf("chmod: %v", err)
	}

	requireProtocolError(t, locker.AssertOwned(held), CodeLockLost)
	release := locker.Release(held)
	if release.Released || release.Reason != ReleaseOwnerMismatch {
		t.Fatalf("release = %+v", release)
	}
	if _, err := os.Stat(ownerPath); err != nil {
		t.Fatalf("replaced owner was removed: %v", err)
	}
	// 别人的锁目录必须保持原样。
	if parsed, ok := parseOwner(readFileOrFail(t, ownerPath)); !ok || parsed.OwnerToken != replacement.OwnerToken {
		t.Fatalf("owner changed: %s", readFileOrFail(t, ownerPath))
	}
}

// readFileOrFail 读取文件内容并在失败时终止测试。
func readFileOrFail(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %q: %v", path, err)
	}
	return data
}

func TestAcquireCleansPendingWhenOwnerWriteFails(t *testing.T) {
	paths := testPaths(t)
	identity := liveIdentity(map[int]string{ownerPID: testToken(ownerPID)})
	locker, _ := newTestLocker(t, paths, identity, func(config *Options) {
		config.WriteOwner = func(string, []byte) error { return errors.New("simulated owner write failure") }
	})
	resource := storage.AttachmentsLockResource()
	_, err := locker.Acquire(resource, OperationAttachmentReconcile, operationID1)
	requireProtocolError(t, err, CodeStateIOFailed)
	requireNoEntry(t, lockPathOf(t, paths, resource))
	artifacts, artifactErr := paths.LockArtifactDirectory(resource)
	if artifactErr != nil {
		t.Fatalf("LockArtifactDirectory: %v", artifactErr)
	}
	entries, readErr := os.ReadDir(artifacts)
	if readErr != nil {
		t.Fatalf("read artifacts: %v", readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("leftover artifacts: %v", entries)
	}
}

func TestAcquireRejectsInvalidArguments(t *testing.T) {
	paths := testPaths(t)
	locker, _ := newTestLocker(t, paths, liveIdentity(map[int]string{ownerPID: testToken(ownerPID)}), nil)
	invalid := storage.LockResource{Kind: storage.LockResourceSession, SessionID: "nope"}
	_, err := locker.Acquire(invalid, OperationSessionNew, operationID1)
	protocolErr := requireProtocolError(t, err, CodeStateIOFailed)
	if protocolErr.Details["reasonCode"] != "LOCK_ARGUMENT_INVALID" {
		t.Fatalf("details = %+v", protocolErr.Details)
	}
	if _, err := locker.Acquire(storage.AttachmentsLockResource(), Operation("session.new "), operationID1); err == nil {
		t.Fatal("accepted unknown operation label")
	}
	if _, err := locker.Acquire(storage.AttachmentsLockResource(), OperationSessionNew, "not-a-uuid"); err == nil {
		t.Fatal("accepted invalid operation id")
	}
}

func TestArtifactLimitFailsClosed(t *testing.T) {
	paths := testPaths(t)
	resource := storage.AttachmentsLockResource()
	if err := paths.EnsureRoot(); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(paths.LocksRoot()); err != nil {
		t.Fatalf("ensure locks: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(paths.LockArtifactsRoot()); err != nil {
		t.Fatalf("ensure artifacts root: %v", err)
	}
	artifacts, err := paths.LockArtifactDirectory(resource)
	if err != nil {
		t.Fatalf("LockArtifactDirectory: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(artifacts); err != nil {
		t.Fatalf("ensure artifacts: %v", err)
	}
	for index := 0; index <= maxArtifactEntries; index++ {
		name := fmt.Sprintf("00000000-0000-4000-8000-%012d.quarantine", index)
		if err := os.Mkdir(filepath.Join(artifacts, name), 0o700); err != nil {
			t.Fatalf("mkdir artifact: %v", err)
		}
	}
	locker, _ := newTestLocker(t, paths, liveIdentity(map[int]string{ownerPID: testToken(ownerPID)}), nil)
	_, err = locker.Acquire(resource, OperationAttachmentReconcile, operationID1)
	requireProtocolError(t, err, CodeArtifactLimit)
}

func TestLivePendingArtifactBlocksAcquisition(t *testing.T) {
	paths := testPaths(t)
	resource := storage.AttachmentsLockResource()
	const otherPID = 6666
	identity := liveIdentity(map[int]string{
		ownerPID: testToken(ownerPID),
		otherPID: testToken(otherPID),
	})
	if err := paths.EnsureRoot(); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(paths.LocksRoot()); err != nil {
		t.Fatalf("ensure locks: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(paths.LockArtifactsRoot()); err != nil {
		t.Fatalf("ensure artifacts root: %v", err)
	}
	artifactDir, err := paths.LockArtifactDirectory(resource)
	if err != nil {
		t.Fatalf("LockArtifactDirectory: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(artifactDir); err != nil {
		t.Fatalf("ensure artifact dir: %v", err)
	}
	pending, err := paths.LockArtifactPath(resource, "30000000-0000-4000-8000-0000000000bb.pending")
	if err != nil {
		t.Fatalf("LockArtifactPath: %v", err)
	}
	if err := storage.CreatePrivateDirectoryExclusive(pending); err != nil {
		t.Fatalf("create pending: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pending, storage.LockOwnerFileName()),
		fixtureOwner(resource, otherPID, testToken(otherPID), operationID2), 0o600); err != nil {
		t.Fatalf("write pending owner: %v", err)
	}
	if err := os.Chmod(filepath.Join(pending, storage.LockOwnerFileName()), 0o600); err != nil {
		t.Fatalf("chmod pending owner: %v", err)
	}

	// 另一位活跃进程正在获取：不能共享目录，也不能回收它的 pending。
	locker, _ := newTestLocker(t, paths, identity, nil)
	_, err = locker.Acquire(resource, OperationAttachmentReconcile, operationID1)
	protocolErr := requireProtocolError(t, err, CodeLocked)
	if protocolErr.Details["reasonCode"] != "ACTIVE_OR_INCOMPLETE_ARTIFACT" {
		t.Fatalf("details = %+v", protocolErr.Details)
	}
	if _, statErr := os.Stat(pending); statErr != nil {
		t.Fatalf("live pending was removed: %v", statErr)
	}

	// 身份变成 missing 后，同一个 pending 必须是可回收的 stale artifact。
	missing := &fakeIdentity{
		live:    map[int]string{ownerPID: testToken(ownerPID)},
		missing: map[int]bool{otherPID: true},
	}
	reclaimer, _ := newTestLocker(t, paths, missing, nil)
	handle, acquireErr := reclaimer.Acquire(resource, OperationAttachmentReconcile, operationID1)
	if acquireErr != nil {
		t.Fatalf("reclaim with stale artifact: %v", acquireErr)
	}
	if release := reclaimer.Release(handle); !release.Released {
		t.Fatalf("release = %+v", release)
	}
	if _, statErr := os.Stat(pending); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("stale pending survived: %v", statErr)
	}
}

// TestFeedbackBudgetResourceOrdering 固定 personal feedback 预算锁的标签与排序位置。
//
// feedback-budget 不参与 Session 事务，排在 kill-audit 之后；Operation 必须属于封闭集合，否则
// Acquire 会在发布 owner 之前拒绝，personal 的 feedback 就永远无法保存。
func TestFeedbackBudgetResourceOrdering(t *testing.T) {
	if !OperationFeedbackSubmit.Valid() {
		t.Fatal("feedback.submit is not a valid lock operation")
	}
	ordered, err := CanonicalOrder([]storage.LockResource{
		storage.FeedbackBudgetLockResource(),
		storage.KillAuditLockResource(),
		storage.SessionLockResource(testSessionA),
	})
	if err != nil {
		t.Fatalf("CanonicalOrder: %v", err)
	}
	want := []storage.LockResource{
		storage.SessionLockResource(testSessionA),
		storage.KillAuditLockResource(),
		storage.FeedbackBudgetLockResource(),
	}
	for index := range want {
		if !ordered[index].Equal(want[index]) {
			t.Fatalf("position %d = %v, want %v", index, ordered[index], want[index])
		}
	}
}

func TestCanonicalOrder(t *testing.T) {
	resources := []storage.LockResource{
		storage.SessionLockResource(testSessionB),
		storage.AttachmentsLockResource(),
		storage.SessionLockResource(testSessionA),
		storage.KillAuditLockResource(),
	}
	ordered, err := CanonicalOrder(resources)
	if err != nil {
		t.Fatalf("CanonicalOrder: %v", err)
	}
	want := []storage.LockResource{
		storage.AttachmentsLockResource(),
		storage.SessionLockResource(testSessionA),
		storage.SessionLockResource(testSessionB),
		storage.KillAuditLockResource(),
	}
	if len(ordered) != len(want) {
		t.Fatalf("length = %d", len(ordered))
	}
	for index := range want {
		if !ordered[index].Equal(want[index]) {
			t.Fatalf("position %d = %v, want %v", index, ordered[index], want[index])
		}
	}
	// 输入切片不能被原地打乱。
	if !resources[0].Equal(storage.SessionLockResource(testSessionB)) {
		t.Fatal("input slice was mutated")
	}
	// name 锁唯一允许的嵌套是 name → kill-audit。
	named, err := CanonicalOrder([]storage.LockResource{
		storage.KillAuditLockResource(),
		storage.SessionNameLockResource(testSessionName),
	})
	if err != nil {
		t.Fatalf("name+kill-audit must be allowed: %v", err)
	}
	if len(named) != 2 || !named[0].Equal(storage.SessionNameLockResource(testSessionName)) ||
		!named[1].Equal(storage.KillAuditLockResource()) {
		t.Fatalf("name+kill-audit order = %v", named)
	}
	// name 锁与 session/attachments 同批获取违反 §3.1.2，必须在排序阶段就拒绝。
	for _, mixed := range [][]storage.LockResource{
		{storage.SessionNameLockResource(testSessionName), storage.SessionLockResource(testSessionA)},
		{storage.AttachmentsLockResource(), storage.SessionNameLockResource(testSessionName)},
		{storage.SessionNameLockResource(testSessionName), storage.AttachmentsLockResource(),
			storage.KillAuditLockResource()},
	} {
		if _, err := CanonicalOrder(mixed); !errors.Is(err, ErrNameLockNesting) {
			t.Fatalf("CanonicalOrder(%v) err = %v, want ErrNameLockNesting", mixed, err)
		}
	}
	if _, err := CanonicalOrder([]storage.LockResource{storage.AttachmentsLockResource(), storage.AttachmentsLockResource()}); !errors.Is(err, ErrDuplicateResource) {
		t.Fatalf("duplicate err = %v", err)
	}
}

// TestAcquireSetRejectsNameLockNesting 覆盖 name 锁与 session/attachments 锁同批获取的拒绝语义。
//
// 生产代码没有任何调用方这样用（AcquireSet 只有测试在用）；约束放在锁层是为了让未来新增的调用方
// 无法悄悄违反 §3.1.2 的固定锁序。拒绝必须发生在任何 canonical 目录创建之前。
func TestAcquireSetRejectsNameLockNesting(t *testing.T) {
	for _, mixed := range [][]storage.LockResource{
		{storage.SessionNameLockResource(testSessionName), storage.SessionLockResource(testSessionA)},
		{storage.SessionNameLockResource(testSessionName), storage.AttachmentsLockResource()},
	} {
		paths := testPaths(t)
		locker, _ := newTestLocker(t, paths, liveIdentity(map[int]string{ownerPID: testToken(ownerPID)}), nil)
		_, err := locker.AcquireSet(mixed, OperationSessionNew, operationID1)
		protocolErr := requireProtocolError(t, err, CodeStateIOFailed)
		if protocolErr.Details["reasonCode"] != "LOCK_ARGUMENT_INVALID" {
			t.Fatalf("details = %+v", protocolErr.Details)
		}
		// 拒绝必须无副作用：一把锁都不能创建。
		for _, resource := range mixed {
			if info, statErr := storage.LstatIfPresent(lockPathOf(t, paths, resource)); statErr != nil || info != nil {
				t.Fatalf("%v: lock directory was created: %v, %v", resource, info, statErr)
			}
		}
	}
}

func TestAcquireSetRollsBackOnBusy(t *testing.T) {
	paths := testPaths(t)
	const otherPID = 7777
	identity := liveIdentity(map[int]string{
		ownerPID: testToken(ownerPID),
		otherPID: testToken(otherPID),
	})
	busyResource := storage.SessionLockResource(testSessionA)
	first, _ := newTestLocker(t, paths, identity, func(config *Options) { config.PID = otherPID })
	held, err := first.Acquire(busyResource, OperationSessionNew, operationID1)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	defer func() { _ = first.Release(held) }()

	contender, _ := newTestLocker(t, paths, identity, nil)
	_, err = contender.AcquireSet([]storage.LockResource{
		storage.SessionLockResource(testSessionA),
		storage.AttachmentsLockResource(),
	}, OperationSessionAttach, operationID2)
	protocolErr := requireProtocolError(t, err, CodeLocked)
	if protocolErr.Details["sessionId"] != testSessionA {
		t.Fatalf("details = %+v", protocolErr.Details)
	}
	// attachments 已经获取过，必须被回滚释放。
	requireNoEntry(t, lockPathOf(t, paths, storage.AttachmentsLockResource()))
	// 别人的锁不能被回滚误删。
	if info, statErr := storage.LstatIfPresent(lockPathOf(t, paths, busyResource)); statErr != nil || info == nil {
		t.Fatalf("other lock was removed: %v, %v", info, statErr)
	}
}

func TestAcquireSetSuccessThenRelease(t *testing.T) {
	paths := testPaths(t)
	identity := liveIdentity(map[int]string{ownerPID: testToken(ownerPID)})
	locker, _ := newTestLocker(t, paths, identity, nil)
	resources := []storage.LockResource{
		storage.SessionLockResource(testSessionB),
		storage.AttachmentsLockResource(),
		storage.SessionLockResource(testSessionA),
	}
	set, err := locker.AcquireSet(resources, OperationSessionAttach, operationID1)
	if err != nil {
		t.Fatalf("AcquireSet: %v", err)
	}
	handles := set.Handles()
	if len(handles) != 3 {
		t.Fatalf("handles = %d", len(handles))
	}
	if handles[0].Resource.Kind != storage.LockResourceAttachments || handles[1].Resource.SessionID != testSessionA {
		t.Fatalf("acquisition order = %+v", handles)
	}
	for _, handle := range handles {
		if err := locker.AssertOwned(handle); err != nil {
			t.Fatalf("AssertOwned(%v): %v", handle.Resource, err)
		}
	}
	results := set.Release()
	if len(results) != 3 {
		t.Fatalf("release results = %d", len(results))
	}
	for _, result := range results {
		if !result.Released {
			t.Fatalf("release result = %+v", result)
		}
	}
	for _, resource := range resources {
		requireNoEntry(t, lockPathOf(t, paths, resource))
	}
}

// dumpArtifacts 在竞争测试失败时打印 artifact 目录内容，便于定位残留中间态。
func dumpArtifacts(t *testing.T, paths storage.Paths, resource storage.LockResource) {
	t.Helper()
	dir, err := paths.LockArtifactDirectory(resource)
	if err != nil {
		t.Logf("artifact dir error: %v", err)
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Logf("read artifact dir: %v", err)
		return
	}
	for _, entry := range entries {
		ownerPath := filepath.Join(dir, entry.Name(), storage.LockOwnerFileName())
		data, readErr := os.ReadFile(ownerPath)
		t.Logf("artifact %s owner=%s err=%v", entry.Name(), data, readErr)
	}
	if canonical, err := paths.LockDirectory(resource); err == nil {
		data, readErr := os.ReadFile(filepath.Join(canonical, storage.LockOwnerFileName()))
		t.Logf("canonical owner=%s err=%v", data, readErr)
	}
}

// TestLockHelperProcess 是可被父测试回收的辅助子进程。
func TestLockHelperProcess(t *testing.T) {
	if os.Getenv("W2X_LOCK_HELPER") != "1" {
		t.Skip("helper process")
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}

// startHelperProcess 启动辅助子进程并返回它和 stdin 管道。
func startHelperProcess(t *testing.T) (*exec.Cmd, io.WriteCloser) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestLockHelperProcess$")
	cmd.Env = append(os.Environ(), "W2X_LOCK_HELPER=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	return cmd, stdin
}

// TestLockContentionChild 是真实多进程竞争的子进程入口。
func TestLockContentionChild(t *testing.T) {
	if os.Getenv("W2X_LOCK_CHILD") != "1" {
		t.Skip("contention child")
	}
	home := os.Getenv("W2X_LOCK_HOME")
	results := os.Getenv("W2X_LOCK_RESULTS")
	stalePID, err := strconv.Atoi(os.Getenv("W2X_LOCK_STALE_PID"))
	if err != nil {
		t.Fatalf("stale pid env: %v", err)
	}
	children, err := strconv.Atoi(os.Getenv("W2X_LOCK_CHILDREN"))
	if err != nil {
		t.Fatalf("children env: %v", err)
	}
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	ownPID := os.Getpid()
	identity := &fakeIdentity{
		live:    map[int]string{ownPID: testToken(ownPID)},
		missing: map[int]bool{stalePID: true},
	}
	locker, err := New(Options{
		Paths: paths,
		// 使用真实时钟：owner/artifact 目录的 mtime 来自真实文件系统，注入一个固定过去的时钟会让
		// incompleteOwnerGrace 永远不成立，owner 缺失的中间态就会变成不可回收的永久 fence。宽限期
		// 语义只有和 mtime 同一时间基准时才成立。
		Identity: identity,
		PID:      ownPID,
		// 本用例断言的是“同时起步时恰好一个进程拿到锁”。不等待才能真正区分赢家与让位者：带预算的
		// 排队会让后到者在赢家释放后依次成功，acquired 计数就不再是 1。排队语义由
		// TestAcquireQueuesConcurrentProcesses 覆盖。
		WaitBudget: -1,
	})
	if err != nil {
		t.Fatalf("lock.New: %v", err)
	}
	resource := storage.SessionNameLockResource(testSessionName)
	// 起跑文件同步：所有子进程先完成装配并写出 ready 文件，父测试再创建 start 文件。没有这一步时
	// 各进程的 exec/调度延迟会把竞争窗口拉成几十毫秒，机器负载高时先起步的一方早已完成，断言就
	// 退化成“只有一个进程真的尝试过”。同步后每次运行的竞争形态一致，高负载下也不再靠加长超时兜底。
	waitForStartFile(t, results)

	handle, err := locker.Acquire(resource, OperationSessionNew, operationID1)
	if err != nil {
		protocolErr := requireProtocolError(t, err, CodeLocked)
		writeChildResult(t, results, ownPID, "busy:"+protocolErr.Code)
		return
	}

	writeChildResult(t, results, ownPID, "acquired")
	if err := os.WriteFile(filepath.Join(results, fmt.Sprintf("winner-%d", ownPID)), []byte(handle.OwnerToken), 0o600); err != nil {
		t.Fatalf("write winner marker: %v", err)
	}
	// 等所有子进程都完成一次成功/放弃，再复核所有权：这能证明没人删掉赢家新建的锁。
	waitForChildResults(t, results, children)
	if err := locker.AssertOwned(handle); err != nil {
		t.Fatalf("winner lost ownership: %v", err)
	}
	if release := locker.Release(handle); !release.Released {
		t.Fatalf("winner release = %+v", release)
	}
}

// waitForReadyChildren 等待所有子进程写出 ready 文件。
func waitForReadyChildren(t *testing.T, dir string, expected int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read results: %v", err)
		}
		ready := 0
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "ready-") {
				ready++
			}
		}
		if ready >= expected {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d/%d children became ready", ready, expected)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitForStartFile 等待父测试放行；先写 ready 文件，让父测试知道本进程已经装配完成。
func waitForStartFile(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("ready-%d", os.Getpid())), nil, 0o600); err != nil {
		t.Fatalf("write ready: %v", err)
	}
	start := filepath.Join(dir, "start")
	deadline := time.Now().Add(2 * time.Minute)
	for {
		if _, err := os.Stat(start); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the start file")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// writeChildResult 写入一个子进程的最终结果文件。
func writeChildResult(t *testing.T, dir string, pid int, status string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("attempt-%d", pid)), []byte(status), 0o600); err != nil {
		t.Fatalf("write result: %v", err)
	}
}

// waitForChildResults 等待所有子进程写出结果文件。
func waitForChildResults(t *testing.T, dir string, expected int) {
	t.Helper()
	// 赢家会等所有子进程写出结果后才释放锁；子进程此时只做一次获取并立即写结果，因此这个上限只
	// 需要覆盖 exec 与调度延迟。放宽到 2 分钟是为了在高负载（并行跑整个仓库的集成包）下不误报，
	// 而不是给产品逻辑里的等待留余量——产品等待由各自用例单独断言。
	deadline := time.Now().Add(2 * time.Minute)
	for {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read results: %v", err)
		}
		count := 0
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "attempt-") {
				count++
			}
		}
		if count >= expected {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d results, have %d", expected, count)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestConcurrentProcessesReclaimExactlyOneStaleLock(t *testing.T) {
	parent := t.TempDir()
	home := filepath.Join(parent, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	resource := storage.SessionNameLockResource(testSessionName)
	// stale PID 由子进程的 fake identity 明确标记为 missing，避免依赖真实 pid 回收时机。
	const stalePID = 999999
	writeLockFixture(t, paths, resource, fixtureOwner(resource, stalePID, testToken(stalePID), operationID1),
		lockBaseTime.Add(-time.Hour))
	results := filepath.Join(parent, "results")
	if err := os.Mkdir(results, 0o700); err != nil {
		t.Fatalf("mkdir results: %v", err)
	}

	const children = 4
	commands := make([]*exec.Cmd, 0, children)
	var waitGroup sync.WaitGroup
	for index := 0; index < children; index++ {
		// 子进程只做一次获取；显式 -test.timeout 让高负载下的慢启动报成“超时”而不是默认的 10 分钟挂死。
		cmd := exec.Command(os.Args[0], "-test.run=^TestLockContentionChild$", "-test.timeout=5m")
		cmd.Env = append(os.Environ(),
			"W2X_LOCK_CHILD=1",
			"W2X_LOCK_HOME="+home,
			"W2X_LOCK_RESULTS="+results,
			"W2X_LOCK_STALE_PID="+strconv.Itoa(stalePID),
			"W2X_LOCK_CHILDREN="+strconv.Itoa(children),
		)
		output := &strings.Builder{}
		cmd.Stdout = output
		cmd.Stderr = output
		if err := cmd.Start(); err != nil {
			t.Fatalf("start child: %v", err)
		}
		commands = append(commands, cmd)
		waitGroup.Add(1)
		go func(cmd *exec.Cmd, output *strings.Builder) {
			defer waitGroup.Done()
			if err := cmd.Wait(); err != nil {
				t.Errorf("child failed: %v\n%s", err, output.String())
			}
		}(cmd, output)
	}
	// 等所有子进程装配完成再放行，让竞争窗口尽量短且每次一致（见子进程里的 waitForStartFile）。
	waitForReadyChildren(t, results, children)
	if err := os.WriteFile(filepath.Join(results, "start"), nil, 0o600); err != nil {
		t.Fatalf("release start file: %v", err)
	}
	waitGroup.Wait()
	if t.Failed() {
		dumpArtifacts(t, paths, resource)
		t.FailNow()
	}

	entries, err := os.ReadDir(results)
	if err != nil {
		t.Fatalf("read results: %v", err)
	}
	acquired, winners := 0, 0
	for _, entry := range entries {
		name := entry.Name()
		data, readErr := os.ReadFile(filepath.Join(results, name))
		if readErr != nil {
			t.Fatalf("read %q: %v", name, readErr)
		}
		switch {
		case strings.HasPrefix(name, "winner-"):
			winners++
		case strings.HasPrefix(name, "attempt-") && string(data) == "acquired":
			acquired++
		}
	}
	if acquired != 1 || winners != 1 {
		t.Fatalf("acquired = %d, winners = %d, want exactly one", acquired, winners)
	}
	requireNoEntry(t, lockPathOf(t, paths, resource))
}

// TestAcquireQueuesConcurrentProcesses 用真实子进程验证“同一资源排队依次完成”。
//
// 这是 CP5-LOCK 的主回归：闸门之前，同时起步的 5 个进程会因为 artifact precheck/postcheck 各自
// 撤回，全部 SESSION_LOCKED。断言包含三件事：
//   - 每个子进程都在预算内成功（没有进程被饿死）；
//   - 持有期间的计数文件递增到 N，且 enter/exit 日志深度始终不超过 1（同一时刻只有一个持有者）；
//   - 释放后闸门文件仍在（不会因为 unlink 与 flock 的竞态而换 inode），且能被下一次获取立即拿到。
//
// fake-identity 变体用内存身份，不依赖 /bin/ps，沙箱也能跑；real-identity 变体走生产身份 adapter，
// 沙箱禁止 /bin/ps 时按环境能力跳过，由宿主机验证。
func TestAcquireQueuesConcurrentProcesses(t *testing.T) {
	if !gateFileLockSupported {
		t.Skip("本平台没有 flock，闸门退化为无操作；并发排队由宿主机（darwin/linux）验证")
	}
	t.Run("fake-identity", func(t *testing.T) {
		runQueueProcesses(t, "fake")
	})
	t.Run("real-identity", func(t *testing.T) {
		observation := process.New(process.Options{}).Observe(os.Getpid())
		if observation.Status != process.StatusLive {
			t.Skipf("platform process identity is unavailable (%+v); 真实身份下的并发排队由宿主机验证",
				observation)
		}
		runQueueProcesses(t, "real")
	})
}

// runQueueProcesses 启动 N 个子进程同时获取同一把锁，并断言互斥与排队成功。
func runQueueProcesses(t *testing.T, mode string) {
	t.Helper()
	parent := t.TempDir()
	home := filepath.Join(parent, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	results := filepath.Join(parent, "results")
	if err := os.Mkdir(results, 0o700); err != nil {
		t.Fatalf("mkdir results: %v", err)
	}
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	resource := storage.SessionLockResource(testSessionA)

	const children = 5
	commands := make([]*exec.Cmd, 0, children)
	var waitGroup sync.WaitGroup
	for index := 0; index < children; index++ {
		cmd := exec.Command(os.Args[0], "-test.run=^TestLockQueueChild$", "-test.timeout=5m")
		cmd.Env = append(os.Environ(),
			"W2X_LOCK_QUEUE_CHILD=1",
			"W2X_LOCK_QUEUE_IDENTITY="+mode,
			"W2X_LOCK_QUEUE_HOME="+home,
			"W2X_LOCK_QUEUE_RESULTS="+results,
		)
		output := &strings.Builder{}
		cmd.Stdout = output
		cmd.Stderr = output
		if err := cmd.Start(); err != nil {
			t.Fatalf("start child: %v", err)
		}
		commands = append(commands, cmd)
		waitGroup.Add(1)
		go func(cmd *exec.Cmd, output *strings.Builder) {
			defer waitGroup.Done()
			if err := cmd.Wait(); err != nil {
				t.Errorf("child failed: %v\n%s", err, output.String())
			}
		}(cmd, output)
	}
	waitForReadyChildren(t, results, children)
	if err := os.WriteFile(filepath.Join(results, "start"), nil, 0o600); err != nil {
		t.Fatalf("release start file: %v", err)
	}
	waitGroup.Wait()
	if t.Failed() {
		dumpArtifacts(t, paths, resource)
		t.FailNow()
	}

	// 计数文件：每个持有者读出当前值再写回 +1。没有互斥时两个进程会读到同一个值，最终计数小于 N。
	counter, err := os.ReadFile(filepath.Join(results, "counter"))
	if err != nil {
		t.Fatalf("read counter: %v", err)
	}
	if got := strings.TrimSpace(string(counter)); got != strconv.Itoa(children) {
		t.Fatalf("counter = %q, want %d sequential increments", got, children)
	}
	// enter/exit 日志：深度必须始终 <= 1，证明没有任何两个子进程同时进入临界区。
	logData, err := os.ReadFile(filepath.Join(results, "critical.log"))
	if err != nil {
		t.Fatalf("read critical log: %v", err)
	}
	depth, enters, exits := 0, 0, 0
	for _, line := range strings.Split(strings.TrimSpace(string(logData)), "\n") {
		if line == "" {
			continue
		}
		switch {
		case strings.HasPrefix(line, "enter "):
			depth++
			enters++
			if depth > 1 {
				t.Fatalf("two processes were inside the critical section at once:\n%s", logData)
			}
		case strings.HasPrefix(line, "exit "):
			depth--
			exits++
		default:
			t.Fatalf("unexpected critical log line %q", line)
		}
	}
	if depth != 0 || enters != children || exits != children {
		t.Fatalf("critical section log = %d enters / %d exits / depth %d, want %d/%d/0",
			enters, exits, depth, children, children)
	}

	// 闸门文件必须一直存在且是 0600 普通文件：删除它与 flock 有竞态，产品选择保留 0 字节文件。
	gatePath, err := paths.LockGateFile(resource)
	if err != nil {
		t.Fatalf("LockGateFile: %v", err)
	}
	info, err := os.Lstat(gatePath)
	if err != nil {
		t.Fatalf("lstat gate: %v", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		t.Fatalf("gate mode = %v, want regular 0600", info.Mode())
	}
	if info.Size() != 0 {
		t.Fatalf("gate size = %d, want 0", info.Size())
	}
	// 所有子进程释放后闸门必须回到可获取状态：否则队列会在下一次命令上永久挂住。
	identity := liveIdentity(map[int]string{os.Getpid(): testToken(os.Getpid())})
	locker, err := New(Options{
		Paths:      paths,
		Clock:      fixedClock{now: lockBaseTime},
		Identity:   identity,
		PID:        os.Getpid(),
		WaitBudget: -1,
	})
	if err != nil {
		t.Fatalf("lock.New: %v", err)
	}
	handle, err := locker.Acquire(resource, OperationSessionAttach, operationID2)
	if err != nil {
		t.Fatalf("acquire after all children released: %v", err)
	}
	if release := locker.Release(handle); !release.Released {
		t.Fatalf("release = %+v", release)
	}
}

// TestLockQueueChild 是排队回归的子进程入口，不是独立用例。
func TestLockQueueChild(t *testing.T) {
	if os.Getenv("W2X_LOCK_QUEUE_CHILD") != "1" {
		t.Skip("queue child")
	}
	home := os.Getenv("W2X_LOCK_QUEUE_HOME")
	results := os.Getenv("W2X_LOCK_QUEUE_RESULTS")
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	ownPID := os.Getpid()
	options := Options{Paths: paths, PID: ownPID, WaitBudget: 30 * time.Second}
	switch os.Getenv("W2X_LOCK_QUEUE_IDENTITY") {
	case "fake":
		options.Identity = &fakeIdentity{live: map[int]string{ownPID: testToken(ownPID)}}
	case "real":
		// 生产身份 adapter：子进程自己就是真实进程，闸门与 owner 证明都走真实平台数据。
		options.Identity = process.New(process.Options{})
	default:
		t.Fatalf("unknown identity mode %q", os.Getenv("W2X_LOCK_QUEUE_IDENTITY"))
	}
	locker, err := New(options)
	if err != nil {
		t.Fatalf("lock.New: %v", err)
	}
	resource := storage.SessionLockResource(testSessionA)
	waitForStartFile(t, results)

	// 预算 30 秒远大于 5 个进程依次完成一次临界区所需的时间：任何 SESSION_LOCKED 都说明排队失效，
	// 而不是“预算不够”。
	handle, err := locker.Acquire(resource, OperationSessionAttach, operationID2)
	if err != nil {
		t.Fatalf("child acquire: %v", err)
	}
	counterPath := filepath.Join(results, "counter")
	current := 0
	if data, readErr := os.ReadFile(counterPath); readErr == nil {
		if current, err = strconv.Atoi(strings.TrimSpace(string(data))); err != nil {
			t.Fatalf("parse counter %q: %v", data, err)
		}
	} else if !errors.Is(readErr, fs.ErrNotExist) {
		t.Fatalf("read counter: %v", readErr)
	}
	if err := os.WriteFile(counterPath, []byte(strconv.Itoa(current+1)+"\n"), 0o600); err != nil {
		t.Fatalf("write counter: %v", err)
	}
	appendCriticalLog(t, results, fmt.Sprintf("enter %d\n", ownPID))
	time.Sleep(20 * time.Millisecond)
	appendCriticalLog(t, results, fmt.Sprintf("exit %d\n", ownPID))

	if release := locker.Release(handle); !release.Released {
		t.Fatalf("child release = %+v", release)
	}
	if err := os.WriteFile(filepath.Join(results, fmt.Sprintf("result-%d", ownPID)), []byte("acquired"), 0o600); err != nil {
		t.Fatalf("write result: %v", err)
	}
}

// appendCriticalLog 以 O_APPEND 追加一行，避免多进程覆写互相截断。
func appendCriticalLog(t *testing.T, dir, line string) {
	t.Helper()
	file, err := os.OpenFile(filepath.Join(dir, "critical.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open critical log: %v", err)
	}
	if _, err := file.WriteString(line); err != nil {
		_ = file.Close()
		t.Fatalf("append critical log: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close critical log: %v", err)
	}
}

// TestAcquireWaitBudgetExpires 覆盖“闸门被占 → 等满预算 → SESSION_LOCKED 带 waitedMs”。
//
// 用注入的 300ms 预算而不是 10 秒默认值：断言的是“会等满自己的预算再失败”，预算长度本身由
// TestDefaultWaitBudgetQueueTimeout 单独覆盖。
func TestAcquireWaitBudgetExpires(t *testing.T) {
	if !gateFileLockSupported {
		t.Skip("本平台没有 flock，闸门退化为无操作；有界等待由宿主机验证")
	}
	paths := testPaths(t)
	identity := liveIdentity(map[int]string{ownerPID: testToken(ownerPID)})
	holder, _ := newTestLocker(t, paths, identity, nil)
	resource := storage.SessionLockResource(testSessionA)
	held, err := holder.Acquire(resource, OperationSessionNew, operationID1)
	if err != nil {
		t.Fatalf("holder acquire: %v", err)
	}
	defer func() {
		if release := holder.Release(held); !release.Released {
			t.Fatalf("holder release = %+v", release)
		}
	}()

	waiter, _ := newTestLocker(t, paths, identity, func(config *Options) {
		config.WaitBudget = 300 * time.Millisecond
	})
	started := time.Now()
	_, err = waiter.Acquire(resource, OperationSessionAttach, operationID2)
	elapsed := time.Since(started)
	protocolErr := requireProtocolError(t, err, CodeLocked)
	if protocolErr.Details["reasonCode"] != "QUEUE_GATE_BUSY" {
		t.Fatalf("details = %+v", protocolErr.Details)
	}
	waited, ok := protocolErr.Details["waitedMs"].(int64)
	if !ok {
		t.Fatalf("waitedMs missing from details %+v", protocolErr.Details)
	}
	if waited < 250 || waited > 5000 {
		t.Fatalf("waitedMs = %d, want the injected 300ms budget", waited)
	}
	if elapsed < 250*time.Millisecond {
		t.Fatalf("acquire returned after %v, want it to wait for the budget", elapsed)
	}
}

// TestDefaultWaitBudgetQueueTimeout 用产品默认预算覆盖“约 10 秒后报 SESSION_LOCKED”。
//
// 这里不注入预算：断言 DefaultWaitBudget 真的落到了生产装配出来的 Locker 上，并且超时错误带
// waitedMs。10 秒是产品语义的一部分（Agent 需要知道命令会等多久），因此这条用例本身就是慢用例。
func TestDefaultWaitBudgetQueueTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("默认预算用例会真的等待约 10 秒")
	}
	if !gateFileLockSupported {
		t.Skip("本平台没有 flock，闸门退化为无操作；有界等待由宿主机验证")
	}
	paths := testPaths(t)
	identity := liveIdentity(map[int]string{ownerPID: testToken(ownerPID)})
	holder, _ := newTestLocker(t, paths, identity, nil)
	resource := storage.SessionLockResource(testSessionA)
	held, err := holder.Acquire(resource, OperationSessionNew, operationID1)
	if err != nil {
		t.Fatalf("holder acquire: %v", err)
	}
	defer func() {
		if release := holder.Release(held); !release.Released {
			t.Fatalf("holder release = %+v", release)
		}
	}()

	waiter, err := New(Options{
		Paths:    paths,
		Clock:    fixedClock{now: lockBaseTime},
		Identity: identity,
		PID:      ownerPID,
	})
	if err != nil {
		t.Fatalf("lock.New: %v", err)
	}
	if waiter.WaitBudget() != DefaultWaitBudget {
		t.Fatalf("wait budget = %v, want %s", waiter.WaitBudget(), DefaultWaitBudget)
	}
	started := time.Now()
	_, err = waiter.Acquire(resource, OperationSessionAttach, operationID2)
	elapsed := time.Since(started)
	protocolErr := requireProtocolError(t, err, CodeLocked)
	waited, ok := protocolErr.Details["waitedMs"].(int64)
	if !ok {
		t.Fatalf("waitedMs missing from details %+v", protocolErr.Details)
	}
	if waited < 9000 || waited > 15000 {
		t.Fatalf("waitedMs = %d, want about the 10s default budget", waited)
	}
	if elapsed < 9*time.Second {
		t.Fatalf("acquire returned after %v, want it to wait for the default budget", elapsed)
	}
}

// TestAcquireWaitHonoursCancellation 覆盖等待期间 ctx 取消优先于 busy。
func TestAcquireWaitHonoursCancellation(t *testing.T) {
	if !gateFileLockSupported {
		t.Skip("本平台没有 flock，闸门退化为无操作；取消语义由宿主机验证")
	}
	paths := testPaths(t)
	identity := liveIdentity(map[int]string{ownerPID: testToken(ownerPID)})
	holder, _ := newTestLocker(t, paths, identity, nil)
	resource := storage.SessionLockResource(testSessionA)
	held, err := holder.Acquire(resource, OperationSessionNew, operationID1)
	if err != nil {
		t.Fatalf("holder acquire: %v", err)
	}
	defer func() {
		if release := holder.Release(held); !release.Released {
			t.Fatalf("holder release = %+v", release)
		}
	}()

	// 绑在 Locker 上的命令级取消源：等待方必须在取消后立即返回，而不是等满 10 秒预算。
	ctx, cancel := context.WithCancel(context.Background())
	waiter, _ := newTestLocker(t, paths, identity, func(config *Options) {
		config.WaitContext = ctx
		config.WaitBudget = 10 * time.Second
	})
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	started := time.Now()
	_, err = waiter.Acquire(resource, OperationSessionAttach, operationID2)
	elapsed := time.Since(started)
	protocolErr := requireProtocolError(t, err, protocol.CodeCancelled)
	if protocolErr.Details["reasonCode"] != "WAIT_CANCELLED" {
		t.Fatalf("details = %+v", protocolErr.Details)
	}
	if _, ok := protocolErr.Details["waitedMs"]; !ok {
		t.Fatalf("waitedMs missing from details %+v", protocolErr.Details)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("cancelled wait returned after %v", elapsed)
	}

	// 显式 AcquireContext 的取消源必须覆盖 Locker 上不可取消的默认值。
	explicit, _ := newTestLocker(t, paths, identity, nil)
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	if _, err := explicit.AcquireContext(ctx2, resource, OperationSessionAttach, operationID2); err == nil {
		t.Fatal("AcquireContext with a cancelled ctx succeeded")
	} else if protocol.FromError(err).Code != protocol.CodeCancelled {
		t.Fatalf("AcquireContext error = %+v", protocol.FromError(err))
	}
}

// TestGateSymlinkFailsClosed 覆盖闸门文件的 O_NOFOLLOW 防线。
//
// 如果 locks/.gates/ 里的闸门被替换成符号链接，跟随它会去锁一个 w2x 之外的文件（甚至让两个进程
// 锁到不同 inode 而同时进入临界区）。因此打开失败必须 fail closed 成 SESSION_STATE_IO_FAILED，
// 不能降级成“没有闸门，继续抢锁”。
func TestGateSymlinkFailsClosed(t *testing.T) {
	if !gateFileLockSupported {
		t.Skip("本平台没有 flock，不存在闸门文件")
	}
	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionA)
	if err := paths.EnsureRoot(); err != nil {
		t.Fatalf("ensure root: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(paths.LocksRoot()); err != nil {
		t.Fatalf("ensure locks root: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(paths.LockGatesRoot()); err != nil {
		t.Fatalf("ensure gates root: %v", err)
	}
	target := filepath.Join(t.TempDir(), "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	gatePath, err := paths.LockGateFile(resource)
	if err != nil {
		t.Fatalf("LockGateFile: %v", err)
	}
	if err := os.Symlink(target, gatePath); err != nil {
		t.Fatalf("symlink gate: %v", err)
	}

	identity := liveIdentity(map[int]string{ownerPID: testToken(ownerPID)})
	locker, _ := newTestLocker(t, paths, identity, nil)
	_, err = locker.Acquire(resource, OperationSessionNew, operationID1)
	protocolErr := requireProtocolError(t, err, CodeStateIOFailed)
	// ELOOP 就是 O_NOFOLLOW 拒绝符号链接的稳定原因；换成“继续无闸门抢锁”会让这道防线消失。
	if protocolErr.Details["reasonCode"] != "ELOOP" {
		t.Fatalf("details = %+v", protocolErr.Details)
	}
	requireNoEntry(t, lockPathOf(t, paths, resource))
}

func TestReleaseRefusesMissingOwnerFile(t *testing.T) {
	paths := testPaths(t)
	locker, _ := newTestLocker(t, paths, liveIdentity(map[int]string{ownerPID: testToken(ownerPID)}), nil)
	resource := storage.SessionLockResource(testSessionA)
	held, err := locker.Acquire(resource, OperationSessionNew, operationID1)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	ownerPath := filepath.Join(held.LockPath(), storage.LockOwnerFileName())
	if err := os.Remove(ownerPath); err != nil {
		t.Fatalf("remove owner: %v", err)
	}
	requireProtocolError(t, locker.AssertOwned(held), CodeLockLost)
	release := locker.Release(held)
	if release.Released || release.Reason != ReleaseOwnerMismatch {
		t.Fatalf("release = %+v", release)
	}
	if _, statErr := os.Stat(held.LockPath()); statErr != nil {
		t.Fatalf("lock dir was removed without a valid owner: %v", statErr)
	}
}

func TestAssertOwnedRejectsReplacedDirectory(t *testing.T) {
	paths := testPaths(t)
	locker, _ := newTestLocker(t, paths, liveIdentity(map[int]string{ownerPID: testToken(ownerPID)}), nil)
	resource := storage.SessionLockResource(testSessionA)
	held, err := locker.Acquire(resource, OperationSessionNew, operationID1)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	ownerPath := filepath.Join(held.LockPath(), storage.LockOwnerFileName())
	ownerData := readFileOrFail(t, ownerPath)
	// 把原目录移走，再用同一份 owner 内容新建一个目录：owner 看似一致，但 dev/ino 已不同。
	moved := filepath.Join(filepath.Dir(held.LockPath()), "moved-"+filepath.Base(held.LockPath()))
	if err := os.Rename(held.LockPath(), moved); err != nil {
		t.Fatalf("rename lock dir: %v", err)
	}
	if err := os.Mkdir(held.LockPath(), 0o700); err != nil {
		t.Fatalf("mkdir replacement: %v", err)
	}
	if err := os.WriteFile(ownerPath, ownerData, 0o600); err != nil {
		t.Fatalf("write replacement owner: %v", err)
	}
	if err := os.Chmod(ownerPath, 0o600); err != nil {
		t.Fatalf("chmod replacement owner: %v", err)
	}
	requireProtocolError(t, locker.AssertOwned(held), CodeLockLost)
	release := locker.Release(held)
	if release.Released || release.Reason != ReleaseOwnerMismatch {
		t.Fatalf("release = %+v", release)
	}
	// 两个目录都还在：不匹配的释放不能删除任何一方。
	if _, statErr := os.Stat(held.LockPath()); statErr != nil {
		t.Fatalf("replacement dir removed: %v", statErr)
	}
	if _, statErr := os.Stat(moved); statErr != nil {
		t.Fatalf("moved dir removed: %v", statErr)
	}
}

// TestFailedAcquireLeavesNoPendingArtifact 覆盖撤回路径必须清掉自己的 pending。
//
// 旧版本进程（只写 canonical、不拿排队闸门）留下 live owner：后到者拿到闸门后被 canonical owner
// 拒绝，不能把自己的 pending 留在 artifact 目录里，否则它会成为下一个竞争者的 10 秒宽限 fence。
// 产品代码在 Acquire 的错误路径上按 owner token quarantine 掉自己的 pending；这里用真实文件系统
// 断言清理发生。
func TestFailedAcquireLeavesNoPendingArtifact(t *testing.T) {
	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionA)
	const otherPID = 8888
	identity := liveIdentity(map[int]string{ownerPID: testToken(ownerPID), otherPID: testToken(otherPID)})

	// 持有者用遗留 fixture 模拟“只写 canonical、不拿闸门”的旧版本进程：这样后到者能拿到闸门，
	// 并在 canonical owner 检查处被拒绝，从而真正覆盖 pending 清理路径。
	writeLockFixture(t, paths, resource,
		fixtureOwner(resource, otherPID, testToken(otherPID), operationID1), time.Time{})
	second, _ := newTestLocker(t, paths, identity, nil)
	if _, err := second.Acquire(resource, OperationSessionNew, operationID2); err == nil {
		t.Fatalf("second acquire must fail while the first owner is live")
	} else if protocolErr := requireProtocolError(t, err, CodeLocked); protocolErr.Details["reasonCode"] != "ACTIVE_OR_INCOMPLETE_OWNER" {
		t.Fatalf("details = %+v", protocolErr.Details)
	}
	artifactDir, err := paths.LockArtifactDirectory(resource)
	if err != nil {
		t.Fatalf("LockArtifactDirectory: %v", err)
	}
	entries, err := os.ReadDir(artifactDir)
	if err != nil {
		t.Fatalf("read artifacts: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("failed acquire left artifacts: %v", entries)
	}
}
