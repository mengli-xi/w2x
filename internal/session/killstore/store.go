package killstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// receiptFileName 是账本文件的固定 basename。
const receiptFileName = "kill-receipts.json"

// CodeBusy 表示目标回执的 claim 仍属于一个可证明存活/身份未知的进程。
//
// 它与锁的 SESSION_LOCKED 分开：锁说的是“mutation 互斥”，claim 说的是“另一个 kill 已经取得
// destructive 授权或正在证明它”。
const CodeBusy = "SESSION_BUSY"

// Locks 是回执账本需要的锁端口（生产实现是 internal/storage/lock）。
//
// 账本只用 kill-audit 锁：读取可以在无锁下进行，任何写入都必须在锁内完成，否则两个 kill 会
// 各自认为自己是本次 operation 的写者。
type Locks interface {
	// Acquire 以非阻塞方式获取一把锁。
	Acquire(resource storage.LockResource, operation lock.Operation, operationID string) (*lock.Handle, error)
	// AssertOwned 在写入前复核锁仍属于该 handle。
	AssertOwned(handle *lock.Handle) error
	// Release 释放锁并返回可诊断结果。
	Release(handle *lock.Handle) lock.ReleaseResult
}

// Options 是账本的依赖注入点。
//
// Paths、Locks 必填；Clock/Identity 为零值时使用生产默认实现，PID 为零时使用当前进程 PID。
type Options struct {
	// Paths 是 <HOME>/.w2x/go-v1 布局（回执文件固定在其 receipts/ 下）。
	Paths storage.Paths
	// Locks 是 kill-audit 锁端口。
	Locks Locks
	// Clock 提供回执时间戳；默认系统时钟。
	Clock session.Clock
	// Identity 观察 claim 进程的 birth token；默认生产实现。
	Identity process.Identity
	// IdentityWait 注入身份重读退避；nil 使用可取消 timer。
	IdentityWait func(context.Context, time.Duration) bool
	// PID 是 claimant 的 PID；默认当前进程。
	PID int
	// MaxStoreBytes 覆盖账本字节上限；0 表示使用契约固定的 10 MiB。
	//
	// 生产不做覆盖；测试用它把容量路径压缩到可断言的大小，避免为了触发 10 MiB 上限构造上万条回执。
	MaxStoreBytes int
}

// Store 是 kill 回执账本。
//
// 它不做业务流程判断（是否需要 kill、能否证明所有权），也不删除 Session 资源；所有 destructive
// 决定都属于 internal/session/kill。Store 保证的是“账本自身可信且有界”。
type Store struct {
	paths         storage.Paths
	locks         Locks
	clock         session.Clock
	identity      process.Identity
	identityWait  func(context.Context, time.Duration) bool
	pid           int
	maxStoreBytes int
}

// NewStore 校验必填依赖并补齐默认实现。
func NewStore(options Options) (*Store, error) {
	if options.Paths.Root() == "" {
		return nil, errors.New("killstore: storage paths are required")
	}
	if options.Locks == nil {
		return nil, errors.New("killstore: locks are required")
	}
	clock := options.Clock
	if clock == nil {
		clock = session.SystemClock{}
	}
	identity := options.Identity
	if identity == nil {
		identity = process.New(process.Options{})
	}
	pid := options.PID
	if pid == 0 {
		pid = os.Getpid()
	}
	limit := options.MaxStoreBytes
	if limit <= 0 {
		limit = MaxStoreBytes
	}
	return &Store{
		paths: options.Paths, locks: options.Locks, clock: clock, identity: identity,
		pid: pid, maxStoreBytes: limit, identityWait: options.IdentityWait,
	}, nil
}

// FilePath 返回账本文件绝对路径（供诊断与测试断言，不进入公开 DTO）。
func (s *Store) FilePath() (string, error) {
	root, err := s.receiptsRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, receiptFileName), nil
}

// receiptsRoot 返回回执目录并校验它是 go-v1 的直接子目录。
func (s *Store) receiptsRoot() (string, error) {
	root := s.paths.Root()
	receipts := s.paths.ReceiptsRoot()
	if root == "" || filepath.Dir(receipts) != filepath.Clean(root) {
		return "", errors.New("killstore: receipts directory is not a direct child of the w2x root")
	}
	return receipts, nil
}

// load 读取账本；文件不存在返回空账本。
//
// 读取不做目录创建：只读 lookup 不允许因为发现账本缺失就创建 owned 目录。
func (s *Store) load() (document, error) {
	path, err := s.FilePath()
	if err != nil {
		return document{}, wrapStoreError(err)
	}
	info, err := storage.LstatIfPresent(path)
	if err != nil {
		return document{}, wrapStoreError(err)
	}
	if info == nil {
		return emptyDocument(), nil
	}
	data, err := storage.ReadPrivateFileLimited(path, s.maxStoreBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return emptyDocument(), nil
		}
		// 文件存在但不可信（权限/为符号链接/超限）与内容损坏同样处理：fail closed。
		return document{}, corruptError("STORE_UNREADABLE", err)
	}
	doc, err := decodeDocument(data, s.maxStoreBytes)
	if err != nil {
		return document{}, err
	}
	return doc, nil
}

// write 在已持有 kill-audit 锁时原子写账本。
func (s *Store) write(handle *lock.Handle, doc document) error {
	if err := s.locks.AssertOwned(handle); err != nil {
		return err
	}
	data, err := encodeDocument(doc, s.maxStoreBytes)
	if err != nil {
		return err
	}
	if err := s.ensureLayout(); err != nil {
		return wrapStoreError(err)
	}
	path, err := s.FilePath()
	if err != nil {
		return wrapStoreError(err)
	}
	if err := storage.AtomicWritePrivateFile(path, data); err != nil {
		return wrapStoreError(err)
	}
	return nil
}

// ensureLayout 创建回执目录（只在写入路径上调用）。
func (s *Store) ensureLayout() error {
	if err := s.paths.EnsureRoot(); err != nil {
		return err
	}
	root, err := s.receiptsRoot()
	if err != nil {
		return err
	}
	return storage.EnsurePrivateChildDirectory(root)
}

// withAuditLock 在 kill-audit 锁内执行一次读写事务。
//
// 锁释放失败不能静默：帐本已经写入的结果仍有效，但调用方必须看到“锁没有确认释放”这一事实。
func (s *Store) withAuditLock(operationID string, apply func(handle *lock.Handle) error) (err error) {
	handle, acquireErr := s.locks.Acquire(storage.KillAuditLockResource(), lock.OperationKillAudit, operationID)
	if acquireErr != nil {
		return protocol.FromError(acquireErr)
	}
	applyErr := apply(handle)
	release := s.locks.Release(handle)
	if applyErr != nil {
		return applyErr
	}
	if !release.Released {
		return protocol.NewError(protocol.CategoryOperational, lock.CodeReleaseFailed,
			"The kill audit lock could not be released safely",
			protocol.Object{"reasonCode": string(release.Reason)})
	}
	return nil
}

// Lookup 返回该 UUID 的回执（只读）。
//
// lookup 与 mutation 共用同一过期判定，但只读路径不修改账本：eligible 过期回执在这里被隐藏，
// 磁盘上的记录留给下一次 `new/kill` 的 cleanup 处理。
func (s *Store) Lookup(sessionID string) (*Receipt, error) {
	if !session.ValidSessionID(sessionID) {
		return nil, corruptError("LOOKUP_SESSION_ID_INVALID", nil)
	}
	doc, err := s.load()
	if err != nil {
		return nil, err
	}
	receipt := findReceipt(doc, sessionID)
	if receipt == nil {
		return nil, nil
	}
	if expired(receipt, s.clock.Now()) {
		return nil, nil
	}
	copied := *receipt
	return &copied, nil
}

// ReadReceipt 实现 session.KillReceipts。
func (s *Store) ReadReceipt(sessionID string) (*session.KillReceipt, error) {
	receipt, err := s.Lookup(sessionID)
	if err != nil || receipt == nil {
		return nil, err
	}
	projection := projectionOf(*receipt)
	return &projection, nil
}

// UnfinishedReceiptsByName 实现 session.KillReceiptNames。
//
// 只读、无锁；同名的未完成回执最多 MaxReceiptsPerName 条（超过说明账本损坏）。
func (s *Store) UnfinishedReceiptsByName(name string) ([]session.KillReceipt, error) {
	if !session.ValidSessionName(name) {
		return nil, nil
	}
	doc, err := s.load()
	if err != nil {
		return nil, err
	}
	now := s.clock.Now()
	result := []session.KillReceipt{}
	for index := range doc.Receipts {
		receipt := doc.Receipts[index]
		if receipt.SessionName != name || !receipt.Phase.InProgress() || expired(&receipt, now) {
			continue
		}
		result = append(result, projectionOf(receipt))
	}
	return result, nil
}

// projectionOf 把完整回执投影成 target resolution 需要的四项事实。
func projectionOf(receipt Receipt) session.KillReceipt {
	return session.KillReceipt{
		SessionID:            receipt.SessionID,
		SessionName:          receipt.SessionName,
		Phase:                session.KillReceiptPhase(receipt.Phase),
		NameMappingFinalized: receipt.NameMappingFinalized,
	}
}

// findReceipt 在账本内按 UUID 查找回执。
func findReceipt(doc document, sessionID string) *Receipt {
	for index := range doc.Receipts {
		if doc.Receipts[index].SessionID == sessionID {
			return &doc.Receipts[index]
		}
	}
	return nil
}

// expired 判断 completed 回执是否已过 30 天保留期。
//
// 只有 completed 且 name mapping 已收尾的回执才会过期：未完成的删除永远需要回执解释。
// 30 天只从 deletedAt 起算，幂等 retry 不延长期限。
func expired(receipt *Receipt, now time.Time) bool {
	if receipt.Phase != PhaseCompleted || !receipt.NameMappingFinalized || receipt.DeletedAt == nil {
		return false
	}
	deletedAt, err := time.Parse(time.RFC3339Nano, *receipt.DeletedAt)
	if err != nil {
		return false
	}
	return now.Sub(deletedAt) > Retention
}

// ReserveKind 说明一次容量预留的结果种类。
type ReserveKind string

const (
	// ReserveKindNew 表示新建了 prepared-capacity 回执。
	ReserveKindNew ReserveKind = "new"
	// ReserveKindAdopted 表示接管/续用了已有的未完成回执。
	ReserveKindAdopted ReserveKind = "adopted"
	// ReserveKindCompleted 表示该 UUID 已有 completed 回执（幂等路径）。
	ReserveKindCompleted ReserveKind = "completed"
)

// ReserveInput 是一次容量预留的输入。
type ReserveInput struct {
	// OperationID 是本次 kill operation ID。
	OperationID string
	// ReceiptID 是新回执 ID；接管已有回执时忽略。
	ReceiptID string
	// SessionID 是目标 UUID。
	SessionID string
	// SessionName 是 kill 时的 name。
	SessionName string
	// Target 是目标种类。
	Target Target
	// PreviousLifecycle 是 kill 前 lifecycle。
	PreviousLifecycle *string
	// StateDigest 是 claim 时的 state 摘要；reservation-only 为 nil。
	StateDigest *string
	// ClaimToken 是本次 claim token。
	ClaimToken string
	// AbortedRounds 是本次 commit 将 fence 成 aborting 的 Round ID（最多一个）。
	AbortedRounds []string
}

// Reservation 是一次容量预留的结论。
type Reservation struct {
	// Kind 是结果种类。
	Kind ReserveKind
	// Receipt 是当前账本内的回执（新建或既有）。
	Receipt Receipt
}

// Reserve 在 kill-audit 锁内预留容量并建立 claim。
//
// 行为固定：
//   - 已有 completed 回执：直接返回，由调用方走幂等路径（不伪造新的 deletion event）；
//   - 已有未完成回执：prepared 的 live/unknown claim 返回 SESSION_BUSY；可证明 stale 时接管（换成
//     本次 claim 与 operation），其余阶段直接续用；
//   - 没有回执：按“把本次 kill 的最大可能增长计入容量”的规则检查 10 MiB，然后原子写入。
//
// 任何失败都不会产生 destructive mutation：本函数只写账本。
func (s *Store) Reserve(ctx context.Context, input ReserveInput) (Reservation, error) {
	if !session.ValidSessionID(input.SessionID) {
		return Reservation{}, corruptError("RESERVE_SESSION_ID_INVALID", nil)
	}
	if !session.ValidSessionID(input.OperationID) || !session.ValidSessionID(input.ClaimToken) {
		return Reservation{}, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Kill reservation identifiers are invalid", nil)
	}
	claim, err := s.newClaim(ctx, input.StateDigest, input.ClaimToken)
	if err != nil {
		return Reservation{}, err
	}
	var outcome Reservation
	applyErr := s.withAuditLock(input.OperationID, func(handle *lock.Handle) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		doc, err := s.load()
		if err != nil {
			return err
		}
		now := s.clock.Now()
		doc = evict(doc, now, s.maxStoreBytes)
		if existing := findReceipt(doc, input.SessionID); existing != nil {
			return s.reserveExisting(ctx, handle, doc, existing, input, claim, &outcome)
		}
		receipt := Receipt{
			SchemaVersion:        SchemaVersion,
			ReceiptID:            input.ReceiptID,
			SessionID:            input.SessionID,
			SessionName:          input.SessionName,
			OperationID:          input.OperationID,
			Target:               input.Target,
			Phase:                PhasePreparedCapacity,
			PreviousLifecycle:    input.PreviousLifecycle,
			NameMappingFinalized: false,
			Claim:                &claim,
			Resources:            pendingResources(),
			CompletedSteps:       []Step{},
			PendingStep:          stepCopy(Steps[0]),
			WarningCodes:         []string{},
			AbortedRounds:        abortedRoundsCopy(input.AbortedRounds),
			DetachedWorkspaces:   []string{},
			Attempts:             []Attempt{},
			CreatedAt:            formatStamp(now),
			UpdatedAt:            formatStamp(now),
		}
		if err := validateReceipt(receipt); err != nil {
			return err
		}
		// 最大增长计入容量：本次回执之后还可能长到 256 KiB（20 条 attempt 摘要等），必须现在就
		// 为这部分预留空间，否则后续 phase 的写入会因为“in-progress 不淘汰”而无法落盘。
		if err := ensureCapacity(doc, receipt, s.maxStoreBytes); err != nil {
			return err
		}
		doc.Receipts = append(doc.Receipts, receipt)
		if err := s.write(handle, doc); err != nil {
			return err
		}
		outcome = Reservation{Kind: ReserveKindNew, Receipt: receipt}
		return nil
	})
	if applyErr != nil {
		return Reservation{}, applyErr
	}
	return outcome, nil
}

// reserveExisting 处理“该 UUID 已有回执”的三种情况。
func (s *Store) reserveExisting(
	ctx context.Context,
	handle *lock.Handle,
	doc document,
	existing *Receipt,
	input ReserveInput,
	claim Claim,
	outcome *Reservation,
) error {
	now := s.clock.Now()
	if existing.Phase == PhaseCompleted {
		*outcome = Reservation{Kind: ReserveKindCompleted, Receipt: *existing}
		return nil
	}
	if existing.Phase == PhasePreparedCapacity {
		if existing.Claim == nil {
			return corruptError("PREPARED_WITHOUT_CLAIM", nil)
		}
		stale := false
		if existing.Claim.ClaimToken != claim.ClaimToken {
			stale = s.claimStale(ctx, *existing.Claim)
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		if existing.Claim.ClaimToken != claim.ClaimToken && !stale {
			// live 或 unknown：不抢占、不接管，也不把别人的 reservation 当作失败回执。
			return protocol.NewError(protocol.CategoryOperational, CodeBusy,
				"Another process is already killing this session",
				protocol.Object{"sessionId": existing.SessionID, "phase": string(existing.Phase)})
		}
		// 可证明 stale（或本次就是同一 claim 的继续）：接管同一条回执，换成自己的 operation 与 claim。
		// 目标种类与 lifecycle 也跟随本次重新证明的结果，避免回执继续宣称一个已经不成立的
		// reservation-only 目标。
		existing.OperationID = input.OperationID
		existing.Claim = &claim
		existing.Target = input.Target
		existing.PreviousLifecycle = input.PreviousLifecycle
		// Round 事实同样按本次 state 重新计算：上一次 attempt 若在 commit 前失败，它的 abortedRounds
		// 只是意图，不能覆盖本次真实结论。
		existing.AbortedRounds = abortedRoundsCopy(input.AbortedRounds)
		if input.SessionName != "" {
			existing.SessionName = input.SessionName
		}
		if input.StateDigest != nil {
			existing.Claim.ExpectedStateDigest = input.StateDigest
		}
	}
	existing.UpdatedAt = formatStamp(now)
	*outcome = Reservation{Kind: ReserveKindAdopted, Receipt: *existing}
	return s.write(handle, doc)
}

// abortedRoundsCopy 返回有界的 round ID 副本，保证 JSON 里是数组而不是 null。
func abortedRoundsCopy(roundIDs []string) []string {
	if len(roundIDs) == 0 {
		return []string{}
	}
	if len(roundIDs) > MaxAbortedRounds {
		return append([]string{}, roundIDs[:MaxAbortedRounds]...)
	}
	return append([]string{}, roundIDs...)
}

// claimStale 判断 claim 的进程是否已经被证明消失/复用。
//
// 只有 missing 与 same-scheme mismatch（reused）才算 stale；unknown 一律按 live 处理，避免在
// 身份不可判定时抢走别人的 destructive 授权。
func (s *Store) claimStale(ctx context.Context, claim Claim) bool {
	comparison := s.identity.Compare(claim.ProcessStartID, process.ObserveWithRetry(ctx, s.identity, claim.PID, process.RetryOptions{Now: s.clock.Now, Wait: s.identityWait}).Observation)
	switch comparison.Status {
	case process.ComparisonMissing, process.ComparisonReused:
		return true
	default:
		return false
	}
}

// newClaim 采集 claimant 自身的 PID 与 birth token。
//
// 拿不到 birth token 时返回 SESSION_PROCESS_IDENTITY_UNAVAILABLE：一个只有 PID 的 live claim 无法
// 让下一个进程判断它是否已 stale，等于永久占用回执。
func (s *Store) newClaim(ctx context.Context, stateDigest *string, claimToken string) (Claim, error) {
	observation := process.ObserveWithRetry(ctx, s.identity, s.pid, process.RetryOptions{Now: s.clock.Now, Wait: s.identityWait}).Observation
	if ctx.Err() != nil {
		return Claim{}, ctx.Err()
	}
	if observation.Status != process.StatusLive || observation.ProcessStartID == "" {
		return Claim{}, protocol.NewError(protocol.CategoryOperational, lock.CodeProcessIdentityUnavailable,
			"The kill claimant process identity is unavailable", protocol.Object{"pid": s.pid}).
			WithHints(protocol.Hint{
				Code:    "SESSION_PROCESS_IDENTITY_RETRY",
				Kind:    protocol.HintDiagnostic,
				Message: "The platform process identity (birth marker) could not be read; retry on a supported host.",
			})
	}
	return Claim{
		ClaimToken:          claimToken,
		PID:                 s.pid,
		ProcessStartID:      observation.ProcessStartID,
		ClaimedAt:           formatStamp(s.clock.Now()),
		ExpectedStateDigest: stateDigest,
	}, nil
}

// Mutate 在 kill-audit 锁内按 UUID 更新一条回执。
//
// operationID 必须与账本内的当前授权一致：另一个进程的 operation 不能续写别人的回执。
// apply 返回错误时不写盘，并把同一错误原样交给调用方。
func (s *Store) Mutate(sessionID, operationID string, apply func(*Receipt) error) (*Receipt, error) {
	if !session.ValidSessionID(sessionID) {
		return nil, corruptError("MUTATE_SESSION_ID_INVALID", nil)
	}
	var updated Receipt
	applyErr := s.withAuditLock(operationID, func(handle *lock.Handle) error {
		doc, err := s.load()
		if err != nil {
			return err
		}
		receipt := findReceipt(doc, sessionID)
		if receipt == nil {
			return corruptError("MUTATE_RECEIPT_ABSENT", nil)
		}
		if receipt.OperationID != operationID {
			return corruptError("MUTATE_OPERATION_MISMATCH", nil)
		}
		if err := apply(receipt); err != nil {
			return err
		}
		receipt.UpdatedAt = formatStamp(s.clock.Now())
		if err := validateReceipt(*receipt); err != nil {
			return err
		}
		if err := s.write(handle, doc); err != nil {
			return err
		}
		updated = *receipt
		return nil
	})
	if applyErr != nil {
		return nil, applyErr
	}
	return &updated, nil
}

// Cancel 取消本次调用自己建立的 prepared reservation。
//
// 只有同一 operation 与 claimToken 的 prepared 回执可以被取消；调用方必须已经证明不存在 matching
// killing state（它持有 session lock 并重读过 state）。已提交阶段返回 corrupt 错误，而不是静默
// 删除一条已经授权的 audit 记录。
func (s *Store) Cancel(sessionID, operationID, claimToken string) error {
	return s.withAuditLock(operationID, func(handle *lock.Handle) error {
		doc, err := s.load()
		if err != nil {
			return err
		}
		receipt := findReceipt(doc, sessionID)
		if receipt == nil {
			return nil
		}
		if receipt.OperationID != operationID || receipt.Claim == nil || receipt.Claim.ClaimToken != claimToken {
			return corruptError("CANCEL_CLAIM_MISMATCH", nil)
		}
		if receipt.Phase != PhasePreparedCapacity {
			return corruptError("CANCEL_AFTER_COMMIT", nil)
		}
		kept := make([]Receipt, 0, len(doc.Receipts))
		for _, item := range doc.Receipts {
			if item.SessionID == sessionID {
				continue
			}
			kept = append(kept, item)
		}
		doc.Receipts = kept
		return s.write(handle, doc)
	})
}

// RecordIdempotentRetry 记录一次“已删除后再次 kill”的幂等 retry。
//
// 它只更新 retry 计数、时间与 bounded attempt 摘要，绝不刷新 deletedAt（30 天保留期不因 retry
// 延长），也不伪造新的 deletion event。
func (s *Store) RecordIdempotentRetry(sessionID, outcomeCode string) (*Receipt, error) {
	if !session.ValidSessionID(sessionID) {
		return nil, corruptError("RETRY_SESSION_ID_INVALID", nil)
	}
	var updated Receipt
	applyErr := s.withAuditLock(sessionID, func(handle *lock.Handle) error {
		doc, err := s.load()
		if err != nil {
			return err
		}
		receipt := findReceipt(doc, sessionID)
		if receipt == nil {
			// 本次调用已经读到 completed 证明，但等待锁期间它被 cleanup 回收：不重建回执，也不报
			// corruption。调用方仍然可以返回 changed:false / SESSION_ALREADY_KILLED。
			return nil
		}
		if receipt.Phase != PhaseCompleted {
			return corruptError("RETRY_ON_UNFINISHED_RECEIPT", nil)
		}
		now := s.clock.Now()
		if receipt.IdempotentRetryCount < int(^uint(0)>>1) {
			receipt.IdempotentRetryCount++
		}
		stamp := formatStamp(now)
		receipt.LastRetriedAt = &stamp
		receipt.UpdatedAt = stamp
		receipt.Attempts = appendAttempt(receipt.Attempts, Attempt{
			AttemptedAt: stamp, PreviousPhase: PhaseCompleted, OutcomeCode: outcomeCode,
		})
		if err := validateReceipt(*receipt); err != nil {
			return err
		}
		updated = *receipt
		return s.write(handle, doc)
	})
	if applyErr != nil {
		return nil, applyErr
	}
	if updated.SessionID == "" {
		return nil, nil
	}
	return &updated, nil
}

// RecordAttempt 追加一条 bounded attempt 摘要（不改变阶段）。
func (s *Store) RecordAttempt(sessionID, operationID, outcomeCode string, completedStep, pendingStep *Step) (*Receipt, error) {
	now := s.clock.Now()
	return s.Mutate(sessionID, operationID, func(receipt *Receipt) error {
		receipt.Attempts = appendAttempt(receipt.Attempts, Attempt{
			AttemptedAt:   formatStamp(now),
			PreviousPhase: receipt.Phase,
			OutcomeCode:   outcomeCode,
			CompletedStep: stepCopyPtr(completedStep),
			PendingStep:   stepCopyPtr(pendingStep),
		})
		return nil
	})
}

// appendAttempt 追加 attempt 摘要并保持 20 条上限（淘汰最旧的一条）。
func appendAttempt(attempts []Attempt, attempt Attempt) []Attempt {
	next := append(append([]Attempt{}, attempts...), attempt)
	if len(next) > MaxAttempts {
		next = next[len(next)-MaxAttempts:]
	}
	return next
}

// ensureCapacity 判断账本在容纳这条回执的最大增长后是否仍不超过 10 MiB。
func ensureCapacity(doc document, receipt Receipt, limit int) error {
	receiptBytes, err := encodeReceiptSize(receipt)
	if err != nil {
		return err
	}
	candidate := document{SchemaVersion: doc.SchemaVersion, Receipts: append(append([]Receipt{}, doc.Receipts...), receipt)}
	current, err := encodeDocument(candidate, limit)
	if err != nil {
		return err
	}
	// 预留本次回执还能增长到单条上限的余量。
	if len(current)+MaxReceiptBytes-receiptBytes > limit {
		return capacityError("RESERVATION_EXCEEDS_STORE", limit)
	}
	return nil
}

// encodeReceiptSize 返回单条回执的 canonical 字节数。
func encodeReceiptSize(receipt Receipt) (int, error) {
	data, err := encodeReceipt(receipt)
	if err != nil {
		return 0, err
	}
	return len(data), nil
}

// evict 按契约顺序淘汰 eligible completed 回执。
//
// 顺序固定：30 天过期 → 同名超过 20 条时最旧 → 全局最旧。未完成阶段与 name mapping 未收尾的
// completed 回执永不参与淘汰。
func evict(doc document, now time.Time, limit int) document {
	kept := make([]Receipt, 0, len(doc.Receipts))
	for _, receipt := range doc.Receipts {
		if eligible(receipt) && expired(&receipt, now) {
			continue
		}
		kept = append(kept, receipt)
	}
	kept = evictPerName(kept)
	doc.Receipts = evictGlobalOldest(kept, limit)
	return doc
}

// eligible 判断回执是否允许被淘汰。
func eligible(receipt Receipt) bool {
	return receipt.Phase.EligibleForEviction(receipt.NameMappingFinalized)
}

// evictPerName 让同一 name 最多保留 MaxReceiptsPerName 条真实 kill receipt。
func evictPerName(receipts []Receipt) []Receipt {
	byName := map[string][]int{}
	for index := range receipts {
		name := receipts[index].SessionName
		byName[name] = append(byName[name], index)
	}
	drop := map[int]struct{}{}
	for _, indexes := range byName {
		if len(indexes) <= MaxReceiptsPerName {
			continue
		}
		// 最旧的 eligible completed 先淘汰；不够时保留剩余记录（宁可超限也不淘汰未完成回执）。
		excess := len(indexes) - MaxReceiptsPerName
		for _, index := range indexes {
			if excess == 0 {
				break
			}
			if !eligible(receipts[index]) {
				continue
			}
			drop[index] = struct{}{}
			excess--
		}
	}
	return filterReceipts(receipts, drop)
}

// evictGlobalOldest 在总字节超过 10 MiB 时按 deletedAt 从旧到新淘汰。
func evictGlobalOldest(receipts []Receipt, limit int) []Receipt {
	kept := receipts
	for {
		data, err := encodeDocument(document{SchemaVersion: SchemaVersion, Receipts: kept}, limit)
		if err != nil || len(data) <= limit {
			return kept
		}
		oldest := -1
		for index := range kept {
			if !eligible(kept[index]) {
				continue
			}
			if oldest == -1 || olderReceipt(kept[index], kept[oldest]) {
				oldest = index
			}
		}
		if oldest == -1 {
			// 没有可淘汰的回执：容量失败留给调用方（reserve 会返回 CAPACITY）。
			return kept
		}
		kept = append(append([]Receipt{}, kept[:oldest]...), kept[oldest+1:]...)
	}
}

// olderReceipt 比较两条回执的 deletedAt（相等时用 createdAt）。
func olderReceipt(left, right Receipt) bool {
	leftStamp, rightStamp := stampOf(left), stampOf(right)
	return leftStamp < rightStamp
}

// stampOf 返回用于排序的时间串。
func stampOf(receipt Receipt) string {
	if receipt.DeletedAt != nil {
		return *receipt.DeletedAt
	}
	return receipt.CreatedAt
}

// filterReceipts 按索引集合过滤。
func filterReceipts(receipts []Receipt, drop map[int]struct{}) []Receipt {
	kept := make([]Receipt, 0, len(receipts))
	for index := range receipts {
		if _, remove := drop[index]; remove {
			continue
		}
		kept = append(kept, receipts[index])
	}
	return kept
}

// pendingResources 返回全部 pending 的资源状态。
func pendingResources() Resources {
	return Resources{
		Process: StatusPending, Sidecars: StatusPending, Storage: StatusPending,
		Runtime: StatusPending, Operations: StatusPending, Config: StatusPending,
		State: StatusPending, WorkspaceBindings: StatusPending,
	}
}

// stepCopy 返回一个 Step 的副本指针。
func stepCopy(step Step) *Step {
	copied := step
	return &copied
}

// stepCopyPtr 复制一个可空 Step。
func stepCopyPtr(step *Step) *Step {
	if step == nil {
		return nil
	}
	return stepCopy(*step)
}
