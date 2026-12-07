package lock

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/storage"
)

// hookIdentity 在每次观察前执行测试钩子，用于在指定时点篡改锁状态。
type hookIdentity struct {
	inner process.Identity
	hook  func(call int)
	calls int
}

func (h *hookIdentity) Observe(pid int) process.Observation {
	h.calls++
	if h.hook != nil {
		h.hook(h.calls)
	}
	return h.inner.Observe(pid)
}

func (h *hookIdentity) Compare(expected string, observation process.Observation) process.Comparison {
	return h.inner.Compare(expected, observation)
}

// TestAcquireSetSurfacesRollbackReleaseFailure 覆盖“已获取的锁回滚释放失败”必须显式暴露。
//
// 场景：attachments 已获取、session 锁 busy，回滚前 attachments 的 owner 被别人替换，因此
// Release 返回 OWNER_MISMATCH；AcquireSet 不能把这种情况吞成普通 busy。
func TestAcquireSetSurfacesRollbackReleaseFailure(t *testing.T) {
	paths := testPaths(t)
	const otherPID = 8888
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

	attachments := storage.AttachmentsLockResource()
	attachmentsOwner, err := paths.LockOwnerFile(attachments)
	if err != nil {
		t.Fatalf("LockOwnerFile: %v", err)
	}
	tampered := fixtureOwner(attachments, 9999, testToken(9999), operationID2)
	wrapped := &hookIdentity{
		inner: identity,
		hook: func(call int) {
			// 第 2 次观察发生在 session 锁获取期间，此时 attachments 已经持有。
			if call != 2 {
				return
			}
			if writeErr := os.WriteFile(attachmentsOwner, tampered, 0o600); writeErr != nil {
				t.Errorf("tamper attachments owner: %v", writeErr)
			}
			if chmodErr := os.Chmod(attachmentsOwner, 0o600); chmodErr != nil {
				t.Errorf("chmod attachments owner: %v", chmodErr)
			}
		},
	}
	contender, _ := newTestLocker(t, paths, wrapped, nil)
	_, err = contender.AcquireSet([]storage.LockResource{busyResource, attachments}, OperationSessionAttach, operationID2)
	protocolErr := requireProtocolError(t, err, CodeReleaseFailed)
	if protocolErr.Details["acquireErrorCode"] != CodeLocked {
		t.Fatalf("details = %+v", protocolErr.Details)
	}
	locks, ok := protocolErr.Details["locks"].([]protocol.Object)
	if !ok || len(locks) != 1 {
		t.Fatalf("locks detail = %#v", protocolErr.Details["locks"])
	}
	if locks[0]["reasonCode"] != string(ReleaseOwnerMismatch) {
		t.Fatalf("locked resource details = %+v", locks[0])
	}
	// 回滚失败的锁不能被静默删除或替换。
	if data, readErr := os.ReadFile(attachmentsOwner); readErr != nil || string(data) != string(tampered) {
		t.Fatalf("attachments owner changed: %s (%v)", data, readErr)
	}
	if info, statErr := storage.LstatIfPresent(lockPathOf(t, paths, attachments)); statErr != nil || info == nil {
		t.Fatalf("attachments lock was removed: %v, %v", info, statErr)
	}
}

// TestUnknownArtifactNameFailsClosed 要求不符合 `<uuid>.(pending|quarantine)` 的 artifact 判为异常。
func TestUnknownArtifactNameFailsClosed(t *testing.T) {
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
	artifactDir, err := paths.LockArtifactDirectory(resource)
	if err != nil {
		t.Fatalf("LockArtifactDirectory: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(artifactDir); err != nil {
		t.Fatalf("ensure artifact dir: %v", err)
	}
	unknown := filepath.Join(artifactDir, "not-an-artifact")
	if err := os.Mkdir(unknown, 0o700); err != nil {
		t.Fatalf("mkdir unknown artifact: %v", err)
	}

	locker, _ := newTestLocker(t, paths, liveIdentity(map[int]string{ownerPID: testToken(ownerPID)}), nil)
	_, err = locker.Acquire(resource, OperationAttachmentReconcile, operationID1)
	requireProtocolError(t, err, CodeArtifactLimit)
	if info, statErr := storage.LstatIfPresent(unknown); statErr != nil || info == nil {
		t.Fatalf("unknown artifact was removed: %v, %v", info, statErr)
	}
}

// TestPublishWindowDoesNotOverwriteReclaimedDirectory 覆盖 mkdir 之后、发布 owner 之前目录被回收重建。
//
// 通过 BeforeOwnerPublish 钩子把本次 mkdir 的目录移走，模拟另一 writer 按宽限回收；恢复后的
// create-if-absent 发布必须失败并返回 lock lost，绝不能覆盖对方的 owner。
func TestPublishWindowDoesNotOverwriteReclaimedDirectory(t *testing.T) {
	t.Run("recreated with foreign owner", func(t *testing.T) {
		paths := testPaths(t)
		resource := storage.SessionLockResource(testSessionA)
		const otherPID = 9999
		otherOwner := fixtureOwner(resource, otherPID, testToken(otherPID), operationID2)
		identity := liveIdentity(map[int]string{
			ownerPID: testToken(ownerPID),
			otherPID: testToken(otherPID),
		})
		var displaced string
		locker, _ := newTestLocker(t, paths, identity, func(config *Options) {
			config.BeforeOwnerPublish = func(lockPath string) error {
				displaced = filepath.Join(filepath.Dir(lockPath), "displaced-"+filepath.Base(lockPath))
				if err := os.Rename(lockPath, displaced); err != nil {
					return err
				}
				if err := os.Mkdir(lockPath, 0o700); err != nil {
					return err
				}
				ownerPath := filepath.Join(lockPath, storage.LockOwnerFileName())
				if err := os.WriteFile(ownerPath, otherOwner, 0o600); err != nil {
					return err
				}
				return os.Chmod(ownerPath, 0o600)
			}
		})

		_, err := locker.Acquire(resource, OperationSessionNew, operationID1)
		requireProtocolError(t, err, CodeLockLost)

		// 对方 owner 必须逐字节保持不变，且目录仍在 canonical 路径。
		canonical := lockPathOf(t, paths, resource)
		ownerPath := filepath.Join(canonical, storage.LockOwnerFileName())
		data, readErr := os.ReadFile(ownerPath)
		if readErr != nil || string(data) != string(otherOwner) {
			t.Fatalf("recovered directory owner = %s (%v), want %s", data, readErr, otherOwner)
		}
		if parsed, ok := parseOwner(data); !ok || parsed.OwnerToken != mustOwnerToken(t, otherOwner) {
			t.Fatalf("canonical owner was modified: %s", data)
		}
		// 本次 mkdir 的目录被移走后不会再被使用，也不会被当作 canonical 删除。
		if info, statErr := storage.LstatIfPresent(displaced); statErr != nil || info == nil {
			t.Fatalf("displaced directory missing: %v, %v", info, statErr)
		}
		// 本次获取不能留下自己的 pending。
		artifacts, artifactErr := paths.LockArtifactDirectory(resource)
		if artifactErr != nil {
			t.Fatalf("LockArtifactDirectory: %v", artifactErr)
		}
		entries, readDirErr := os.ReadDir(artifacts)
		if readDirErr != nil {
			t.Fatalf("read artifacts: %v", readDirErr)
		}
		if len(entries) != 0 {
			t.Fatalf("leftover artifacts: %v", entries)
		}
	})

	t.Run("reclaimed without replacement", func(t *testing.T) {
		paths := testPaths(t)
		resource := storage.SessionLockResource(testSessionB)
		identity := liveIdentity(map[int]string{ownerPID: testToken(ownerPID)})
		var displaced string
		locker, _ := newTestLocker(t, paths, identity, func(config *Options) {
			config.BeforeOwnerPublish = func(lockPath string) error {
				displaced = filepath.Join(filepath.Dir(lockPath), "displaced-"+filepath.Base(lockPath))
				return os.Rename(lockPath, displaced)
			}
		})
		_, err := locker.Acquire(resource, OperationSessionNew, operationID1)
		requireProtocolError(t, err, CodeLockLost)
		if info, statErr := storage.LstatIfPresent(lockPathOf(t, paths, resource)); statErr != nil || info != nil {
			t.Fatalf("canonical path should stay absent: %v, %v", info, statErr)
		}
		if info, statErr := storage.LstatIfPresent(displaced); statErr != nil || info == nil {
			t.Fatalf("displaced directory missing: %v, %v", info, statErr)
		}
	})
}

// ensureArtifactDirectory 建好 root/locks/.artifacts/<resource>，供直接调用 tentativeRemove 的测试使用。
func ensureArtifactDirectory(t *testing.T, paths storage.Paths, resource storage.LockResource) {
	t.Helper()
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
}

// mustOwnerToken 读取 fixture owner 文档里的 ownerToken，便于断言未覆盖。
func mustOwnerToken(t *testing.T, document []byte) string {
	t.Helper()
	parsed, ok := parseOwner(document)
	if !ok {
		t.Fatalf("fixture owner invalid: %s", document)
	}
	return parsed.OwnerToken
}

// TestPostcheckRetractsWhenLiveArtifactAppears 覆盖发布 owner 之后出现 live artifact 时必须撤回自己。
//
// 契约顺序是 artifact precheck → canonical publish-if-absent → ownerToken readback → artifact
// postcheck。postcheck 发现 live artifact 表示另一个 writer 正在获取，本次获取不能进入临界区。
func TestPostcheckRetractsWhenLiveArtifactAppears(t *testing.T) {
	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionB)
	const otherPID = 7777
	identity := liveIdentity(map[int]string{
		ownerPID: testToken(ownerPID),
		otherPID: testToken(otherPID),
	})
	var pendingPath string
	locker, _ := newTestLocker(t, paths, identity, func(config *Options) {
		config.AfterOwnerPublish = func(string) error {
			var err error
			pendingPath, err = paths.LockArtifactPath(resource, "30000000-0000-4000-8000-0000000000cc.pending")
			if err != nil {
				return err
			}
			if err := storage.CreatePrivateDirectoryExclusive(pendingPath); err != nil {
				return err
			}
			ownerPath := filepath.Join(pendingPath, storage.LockOwnerFileName())
			if err := os.WriteFile(ownerPath,
				fixtureOwner(resource, otherPID, testToken(otherPID), operationID2), 0o600); err != nil {
				return err
			}
			return os.Chmod(ownerPath, 0o600)
		}
	})

	_, err := locker.Acquire(resource, OperationSessionNew, operationID1)
	protocolErr := requireProtocolError(t, err, CodeLocked)
	if protocolErr.Details["reasonCode"] != "ACTIVE_OR_INCOMPLETE_ARTIFACT" {
		t.Fatalf("details = %+v", protocolErr.Details)
	}
	// busy 的 operation 必须是调用方真实 operation，而不是内部占位标签。
	if protocolErr.Details["operation"] != string(OperationSessionNew) {
		t.Fatalf("details = %+v", protocolErr.Details)
	}
	// 自己刚发布的 canonical 必须被撤回，不能进入临界区。
	if info, statErr := storage.LstatIfPresent(lockPathOf(t, paths, resource)); statErr != nil || info != nil {
		t.Fatalf("canonical lock survived postcheck: %v, %v", info, statErr)
	}
	// 别人的 live artifact 不能被删除。
	if info, statErr := storage.LstatIfPresent(pendingPath); statErr != nil || info == nil {
		t.Fatalf("live artifact was removed: %v, %v", info, statErr)
	}
}

// TestReleaseReportsQuarantineReadFailure 覆盖 quarantine 回读失败但还原成功的情形。
//
// 回读失败属于 IO 失败，但 canonical 已还原，调用方仍只看到 IO_FAILED；重点是“还原成功”不能被
// 误报成还原失败。
func TestReleaseReportsQuarantineReadFailure(t *testing.T) {
	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionA)
	identity := liveIdentity(map[int]string{ownerPID: testToken(ownerPID)})
	armed := false
	locker, _ := newTestLocker(t, paths, identity, func(config *Options) {
		config.AfterQuarantineMove = func(quarantine string) error {
			if !armed {
				return nil
			}
			// 宽权限让严格 reader 拒绝读取 quarantine 里的 owner。
			return os.Chmod(filepath.Join(quarantine, storage.LockOwnerFileName()), 0o644)
		}
	})
	held, err := locker.Acquire(resource, OperationSessionNew, operationID1)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	armed = true
	release := locker.Release(held)
	if release.Released || release.Reason != ReleaseIOFailed || release.Quarantine != "" {
		t.Fatalf("release = %+v", release)
	}
	// 还原成功：canonical 路径重新出现（owner 被测试改成 0644，但目录已回来）。
	if info, statErr := storage.LstatIfPresent(held.LockPath()); statErr != nil || info == nil {
		t.Fatalf("canonical lock was not restored: %v, %v", info, statErr)
	}
}

// TestReleaseReportsQuarantineRestoreFailure 覆盖 quarantine 证据不匹配且无法还原 canonical。
func TestReleaseReportsQuarantineRestoreFailure(t *testing.T) {
	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionA)
	identity := liveIdentity(map[int]string{ownerPID: testToken(ownerPID)})
	armed := false
	var held *Handle
	locker, _ := newTestLocker(t, paths, identity, func(config *Options) {
		config.AfterQuarantineMove = func(quarantine string) error {
			if !armed {
				return nil
			}
			// 证据不匹配：quarantine 里的 owner 换成别人的。
			ownerPath := filepath.Join(quarantine, storage.LockOwnerFileName())
			if err := os.WriteFile(ownerPath, fixtureOwner(resource, 4321, testToken(4321), operationID2), 0o600); err != nil {
				return err
			}
			if err := os.Chmod(ownerPath, 0o600); err != nil {
				return err
			}
			// 还原目标被占位，使 RenameNoReplace(quarantine, canonical) 失败。
			return os.Mkdir(held.LockPath(), 0o700)
		}
	})
	var err error
	held, err = locker.Acquire(resource, OperationSessionNew, operationID1)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	armed = true
	release := locker.Release(held)
	if release.Released || release.Reason != ReleaseQuarantineRestoreFailed {
		t.Fatalf("release = %+v", release)
	}
	if !storage.IsLockArtifactName(release.Quarantine) {
		t.Fatalf("quarantine name = %q", release.Quarantine)
	}
	artifactDir, artifactErr := paths.LockArtifactDirectory(resource)
	if artifactErr != nil {
		t.Fatalf("LockArtifactDirectory: %v", artifactErr)
	}
	if info, statErr := storage.LstatIfPresent(filepath.Join(artifactDir, release.Quarantine)); statErr != nil || info == nil {
		t.Fatalf("quarantine was not retained: %v, %v", info, statErr)
	}
}

// TestTentativeRemoveRestoresMismatchedDirectory 覆盖证据不匹配但还原成功时的稳定原因。
func TestTentativeRemoveRestoresMismatchedDirectory(t *testing.T) {
	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionA)
	ensureArtifactDirectory(t, paths, resource)
	lockPath := writeLockFixture(t, paths, resource,
		fixtureOwner(resource, ownerPID, testToken(ownerPID), operationID1), time.Time{})
	info, err := storage.AssertDirectory(lockPath, "TEST_LOCK")
	if err != nil {
		t.Fatalf("AssertDirectory: %v", err)
	}
	locker, _ := newTestLocker(t, paths, liveIdentity(map[int]string{ownerPID: testToken(ownerPID)}), nil)
	otherToken := "30000000-0000-4000-8000-0000000000ff"
	err = locker.tentativeRemove(resource, OperationSessionNew, lockPath, info, ownerTokenIs(otherToken))
	protocolErr := requireProtocolError(t, err, CodeLockLost)
	if protocolErr.Details["reasonCode"] != "OWNER_MISMATCH" {
		t.Fatalf("details = %+v", protocolErr.Details)
	}
	if info, statErr := storage.LstatIfPresent(lockPath); statErr != nil || info == nil {
		t.Fatalf("lock directory was not restored: %v, %v", info, statErr)
	}
}

// TestTentativeRemoveReportsQuarantineRestoreFailure 覆盖 quarantine 还原失败时的独立原因与保留名。
func TestTentativeRemoveReportsQuarantineRestoreFailure(t *testing.T) {
	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionA)
	ensureArtifactDirectory(t, paths, resource)
	lockPath := writeLockFixture(t, paths, resource,
		fixtureOwner(resource, ownerPID, testToken(ownerPID), operationID1), time.Time{})
	info, err := storage.AssertDirectory(lockPath, "TEST_LOCK")
	if err != nil {
		t.Fatalf("AssertDirectory: %v", err)
	}
	locker, _ := newTestLocker(t, paths, liveIdentity(map[int]string{ownerPID: testToken(ownerPID)}), func(config *Options) {
		config.AfterQuarantineMove = func(string) error {
			// 还原目标被占位，使 RenameNoReplace(quarantine, source) 失败。
			return os.Mkdir(lockPath, 0o700)
		}
	})
	otherToken := "30000000-0000-4000-8000-0000000000ff"
	err = locker.tentativeRemove(resource, OperationSessionNew, lockPath, info, ownerTokenIs(otherToken))
	protocolErr := requireProtocolError(t, err, CodeLockLost)
	if protocolErr.Details["reasonCode"] != "QUARANTINE_RESTORE_FAILED" {
		t.Fatalf("details = %+v", protocolErr.Details)
	}
	quarantineName, _ := protocolErr.Details["quarantine"].(string)
	if !storage.IsLockArtifactName(quarantineName) {
		t.Fatalf("quarantine detail = %q", quarantineName)
	}
	artifactDir, artifactErr := paths.LockArtifactDirectory(resource)
	if artifactErr != nil {
		t.Fatalf("LockArtifactDirectory: %v", artifactErr)
	}
	if info, statErr := storage.LstatIfPresent(filepath.Join(artifactDir, quarantineName)); statErr != nil || info == nil {
		t.Fatalf("quarantine was not retained: %v, %v", info, statErr)
	}
}

// TestDoesNotReclaimMalformedKnownToken 要求已知 scheme 但格式不对的 token 不能授权回收。
//
// 进程仍存活时，损坏的 token 只能让 Compare 返回 unknown/malformed-platform-data；按契约它既不是
// reused 也不是 missing，必须保守 busy。
func TestDoesNotReclaimMalformedKnownToken(t *testing.T) {
	const livePID = 3333
	tokens := map[string]string{
		"uppercase uuid":     "linux-proc-v1:" + strings.ToUpper(testBootID) + ":1",
		"leading zero ticks": "linux-proc-v1:" + testBootID + ":01",
	}
	for name, token := range tokens {
		t.Run(name, func(t *testing.T) {
			paths := testPaths(t)
			resource := storage.SessionLockResource(testSessionB)
			ownerData := fixtureOwner(resource, livePID, token, operationID1)
			writeLockFixture(t, paths, resource, ownerData, lockBaseTime.Add(-time.Hour))
			identity := liveIdentity(map[int]string{
				ownerPID: testToken(ownerPID),
				livePID:  testToken(livePID),
			})
			locker, _ := newTestLocker(t, paths, identity, nil)
			_, err := locker.Acquire(resource, OperationSessionAttach, operationID2)
			protocolErr := requireProtocolError(t, err, CodeLocked)
			if protocolErr.Details["reasonCode"] != "ACTIVE_OR_INCOMPLETE_OWNER" {
				t.Fatalf("details = %+v", protocolErr.Details)
			}
			// 损坏 token 的 owner 不能被改写或回收。
			if data, readErr := os.ReadFile(filepath.Join(lockPathOf(t, paths, resource), storage.LockOwnerFileName())); readErr != nil || string(data) != string(ownerData) {
				t.Fatalf("owner changed: %s (%v)", data, readErr)
			}
		})
	}
}

// TestArtifactEnumerationIsBounded 证明枚举上限把本次自己的 pending 也算在内。
//
// 上限 16 包含本次获取刚发布的 pending：15 条历史 artifact + 自己 = 16 时仍能给出 busy；
// 16 条历史 artifact + 自己 = 17 时必须是 SESSION_LOCK_ARTIFACT_LIMIT，而不是继续处理。
func TestArtifactEnumerationIsBounded(t *testing.T) {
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
	artifactDir, err := paths.LockArtifactDirectory(resource)
	if err != nil {
		t.Fatalf("LockArtifactDirectory: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(artifactDir); err != nil {
		t.Fatalf("ensure artifact dir: %v", err)
	}
	for index := 0; index < maxArtifactEntries-1; index++ {
		name := fmt.Sprintf("00000000-0000-4000-8000-%012d.quarantine", index)
		if err := os.Mkdir(filepath.Join(artifactDir, name), 0o700); err != nil {
			t.Fatalf("mkdir artifact: %v", err)
		}
	}
	locker, _ := newTestLocker(t, paths, liveIdentity(map[int]string{ownerPID: testToken(ownerPID)}), nil)
	_, err = locker.Acquire(resource, OperationAttachmentReconcile, operationID1)
	protocolErr := requireProtocolError(t, err, CodeLocked)
	if protocolErr.Details["reasonCode"] != "ACTIVE_OR_INCOMPLETE_ARTIFACT" {
		t.Fatalf("details = %+v", protocolErr.Details)
	}

	// 再多一条历史 artifact：本次 pending 让它超过上限，必须直接报 limit。
	extra := fmt.Sprintf("00000000-0000-4000-8000-%012d.quarantine", maxArtifactEntries-1)
	if err := os.Mkdir(filepath.Join(artifactDir, extra), 0o700); err != nil {
		t.Fatalf("mkdir artifact: %v", err)
	}
	_, err = locker.Acquire(resource, OperationAttachmentReconcile, operationID2)
	requireProtocolError(t, err, CodeArtifactLimit)
}

// TestAcquireCleansCanonicalLockWhenOwnerPublishFails 覆盖“owner 已落盘但发布调用仍报错”的收尾。
//
// CreatePrivateFileExclusive 可能已经把 owner 写进去、只在后续 fsync 才失败；此时 Acquire 返回错误，
// 调用方会认为没拿到锁，因此绝对不能把带 owner 的 canonical 目录留在原地。这里用 BeforeOwnerPublish
// 先发布本次 token 的 owner，让真正的 O_EXCL 发布以 EEXIST 失败，重建这一窗口。
func TestAcquireCleansCanonicalLockWhenOwnerPublishFails(t *testing.T) {
	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionA)
	identity := liveIdentity(map[int]string{ownerPID: testToken(ownerPID)})
	var ownerToken string
	locker, _ := newTestLocker(t, paths, identity, func(config *Options) {
		next := config.NewToken
		config.NewToken = func() (string, error) {
			token, err := next()
			if err == nil && ownerToken == "" {
				ownerToken = token
			}
			return token, err
		}
		config.BeforeOwnerPublish = func(lockPath string) error {
			if ownerToken == "" {
				return fmt.Errorf("owner token is not captured")
			}
			value := &owner{
				SchemaVersion:  ownerSchemaVersion,
				OwnerToken:     ownerToken,
				PID:            ownerPID,
				ProcessStartID: testToken(ownerPID),
				OperationID:    operationID1,
				Operation:      OperationSessionNew,
				Resource:       resource,
				AcquiredAt:     lockBaseTime.Format(ownerTimestampLayout),
			}
			data, err := value.marshal()
			if err != nil {
				return err
			}
			return storage.CreatePrivateFileExclusive(filepath.Join(lockPath, storage.LockOwnerFileName()), data)
		}
	})

	_, err := locker.Acquire(resource, OperationSessionNew, operationID1)
	if err == nil {
		t.Fatal("acquire unexpectedly succeeded")
	}
	// 发布失败必须无残留：调用方会按“没拿到锁”继续，残留会把它锁在 SESSION_LOCKED 之外。
	if info, statErr := storage.LstatIfPresent(lockPathOf(t, paths, resource)); statErr != nil || info != nil {
		t.Fatalf("canonical lock survived a failed owner publish: %v, %v", info, statErr)
	}
}

// TestReleaseDistinguishesOwnerReadFailure 覆盖 owner 回读 IO 失败不能折叠成 OWNER_MISMATCH。
//
// effect fence 仍然保守失败（不区分原因），但 Release 的调用方必须能区分“证据不匹配”和
// “读不到证据”：两者的恢复动作不同。
func TestReleaseDistinguishesOwnerReadFailure(t *testing.T) {
	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionA)
	locker, _ := newTestLocker(t, paths, liveIdentity(map[int]string{ownerPID: testToken(ownerPID)}), nil)
	held, err := locker.Acquire(resource, OperationSessionNew, operationID1)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	ownerPath := filepath.Join(held.LockPath(), storage.LockOwnerFileName())
	// 宽权限让严格 reader 拒绝读取：这是 IO 失败，不是 owner 被替换。
	if err := os.Chmod(ownerPath, 0o644); err != nil {
		t.Fatalf("chmod owner: %v", err)
	}
	requireProtocolError(t, locker.AssertOwned(held), CodeLockLost)
	release := locker.Release(held)
	if release.Released || release.Reason != ReleaseIOFailed {
		t.Fatalf("release = %+v, want IO_FAILED", release)
	}
	// 无法证明归属时不得移动或删除 canonical 目录。
	if info, statErr := storage.LstatIfPresent(held.LockPath()); statErr != nil || info == nil {
		t.Fatalf("canonical lock was touched without proof: %v, %v", info, statErr)
	}
}

// TestScanSkipsForeignArtifactRemovedDuringInspection 覆盖“别人的 artifact 在扫描中途被正常清理”。
//
// ReadDir 与随后的 AssertDirectory 之间没有任何同步：对方清理自己的 pending 后本进程会拿到 ENOENT。
// 契约要求把这种“已经不存在”当作跳过，而不是 SESSION_STATE_IO_FAILED；对方的 artifact 在枚举时还是
// live 的，所以不做该处理时这里只能得到 busy 或 IO 失败，只有跳过才能成功获取。
func TestScanSkipsForeignArtifactRemovedDuringInspection(t *testing.T) {
	paths := testPaths(t)
	resource := storage.AttachmentsLockResource()
	ensureArtifactDirectory(t, paths, resource)
	const otherPID = 5555
	foreign, err := paths.LockArtifactPath(resource, "30000000-0000-4000-8000-0000000000aa.pending")
	if err != nil {
		t.Fatalf("LockArtifactPath: %v", err)
	}
	if err := storage.CreatePrivateDirectoryExclusive(foreign); err != nil {
		t.Fatalf("create foreign pending: %v", err)
	}
	ownerPath := filepath.Join(foreign, storage.LockOwnerFileName())
	if err := os.WriteFile(ownerPath,
		fixtureOwner(resource, otherPID, testToken(otherPID), operationID2), 0o600); err != nil {
		t.Fatalf("write foreign owner: %v", err)
	}
	if err := os.Chmod(ownerPath, 0o600); err != nil {
		t.Fatalf("chmod foreign owner: %v", err)
	}

	removed := false
	locker, _ := newTestLocker(t, paths, liveIdentity(map[int]string{
		ownerPID: testToken(ownerPID),
		otherPID: testToken(otherPID),
	}), func(config *Options) {
		config.BeforeArtifactInspect = func(artifactPath string) error {
			if removed || filepath.Base(artifactPath) != filepath.Base(foreign) {
				return nil
			}
			removed = true
			return os.RemoveAll(artifactPath)
		}
	})

	handle, err := locker.Acquire(resource, OperationAttachmentReconcile, operationID1)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	if !removed {
		t.Fatal("artifact 扫描没有经过注入的删除窗口")
	}
	if release := locker.Release(handle); !release.Released {
		t.Fatalf("release = %+v", release)
	}
}

// TestScanTreatsVanishedOwnPendingAsLockLost 要求“自己的 pending 消失”仍然是锁丢失。
//
// 别人的 artifact 消失可以跳过，因为那只是别人收尾；自己的 pending 消失意味着本次 acquisition 的
// 发布证据被别人移除，继续获取可能让两个 writer 同时进入临界区，因此必须 fail-closed。
func TestScanTreatsVanishedOwnPendingAsLockLost(t *testing.T) {
	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionA)
	var ownerToken string
	locker, _ := newTestLocker(t, paths, liveIdentity(map[int]string{ownerPID: testToken(ownerPID)}),
		func(config *Options) {
			next := config.NewToken
			config.NewToken = func() (string, error) {
				token, err := next()
				if err == nil && ownerToken == "" {
					ownerToken = token
				}
				return token, err
			}
			config.BeforeArtifactInspect = func(artifactPath string) error {
				if ownerToken == "" || filepath.Base(artifactPath) != ownerToken+".pending" {
					return nil
				}
				return os.RemoveAll(artifactPath)
			}
		})

	_, err := locker.Acquire(resource, OperationSessionNew, operationID1)
	requireProtocolError(t, err, CodeLockLost)
	if info, statErr := storage.LstatIfPresent(lockPathOf(t, paths, resource)); statErr != nil || info != nil {
		t.Fatalf("canonical lock was published after own pending vanished: %v, %v", info, statErr)
	}
}

// TestArtifactNameRequiresUUIDv4 要求 artifact 名与文档一致：token 段必须是 UUID v4。
//
// 原来的 `[0-9a-f-]{36}` 会放行 36 个连字符或版本位错误的伪 UUID，从而把无关目录当成锁中间态。
func TestArtifactNameRequiresUUIDv4(t *testing.T) {
	valid := []string{
		"30000000-0000-4000-8000-000000000001.pending",
		"30000000-0000-4000-8000-000000000001.quarantine",
	}
	for _, name := range valid {
		if !storage.IsLockArtifactName(name) {
			t.Fatalf("IsLockArtifactName(%q) = false, want true", name)
		}
	}
	invalid := []string{
		strings.Repeat("-", 36) + ".pending",               // 只有分隔符
		strings.Repeat("0", 36) + ".quarantine",            // 缺少分隔符
		"30000000-0000-1000-8000-000000000001.pending",     // v1 版本位
		"30000000-0000-4000-c000-000000000001.pending",     // variant 不是 8/9/a/b
		"30000000-0000-4000-8000-00000000000A.pending",     // 大写
		"30000000-0000-4000-8000-000000000001",             // 缺后缀
		"30000000-0000-4000-8000-000000000001.tmp",         // 未知后缀
		"30000000-0000-4000-8000-0000000000001.pending",    // 段长度不对
		"30000000-0000-4000-8000-000000000001.pending.bak", // 尾随内容
		"30000000-0000-4000-8000-000000000001.PENDING",     // 后缀大小写
	}
	for _, name := range invalid {
		if storage.IsLockArtifactName(name) {
			t.Fatalf("IsLockArtifactName(%q) = true, want false", name)
		}
	}
}

// TestNonUUIDArtifactNameFailsClosed 要求扫描遇到伪 UUID artifact 名时按异常集合失败。
//
// 直接用 os.Mkdir 建目录，绕过 LockArtifactPath 的命名校验，模拟磁盘上已经存在的异常中间态。
func TestNonUUIDArtifactNameFailsClosed(t *testing.T) {
	paths := testPaths(t)
	resource := storage.AttachmentsLockResource()
	ensureArtifactDirectory(t, paths, resource)
	artifactDir, err := paths.LockArtifactDirectory(resource)
	if err != nil {
		t.Fatalf("LockArtifactDirectory: %v", err)
	}
	unknown := filepath.Join(artifactDir, strings.Repeat("-", 36)+".pending")
	if err := os.Mkdir(unknown, 0o700); err != nil {
		t.Fatalf("mkdir pseudo-uuid artifact: %v", err)
	}

	locker, _ := newTestLocker(t, paths, liveIdentity(map[int]string{ownerPID: testToken(ownerPID)}), nil)
	_, err = locker.Acquire(resource, OperationAttachmentReconcile, operationID1)
	requireProtocolError(t, err, CodeArtifactLimit)
	// 无法识别的中间态不能被回收或删除。
	if info, statErr := storage.LstatIfPresent(unknown); statErr != nil || info == nil {
		t.Fatalf("pseudo-uuid artifact was removed: %v, %v", info, statErr)
	}
}

// TestReleaseQuarantineUsesOwnerToken 要求 Release 的 quarantine 名沿用 ownerToken。
//
// 释放隔离区用 ownerToken 命名；随机 token 会让残留 fence 无法指回持有者。
// tentativeRemove 用的是独立随机 token，二者不会重名。
func TestReleaseQuarantineUsesOwnerToken(t *testing.T) {
	paths := testPaths(t)
	resource := storage.SessionLockResource(testSessionA)
	armed := false
	quarantineName := ""
	locker, _ := newTestLocker(t, paths, liveIdentity(map[int]string{ownerPID: testToken(ownerPID)}),
		func(config *Options) {
			config.AfterQuarantineMove = func(quarantine string) error {
				if armed {
					quarantineName = filepath.Base(quarantine)
				}
				return nil
			}
		})
	held, err := locker.Acquire(resource, OperationSessionNew, operationID1)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	armed = true
	if release := locker.Release(held); !release.Released {
		t.Fatalf("release = %+v", release)
	}
	if want := held.OwnerToken + ".quarantine"; quarantineName != want {
		t.Fatalf("release quarantine = %q, want %q", quarantineName, want)
	}
}
