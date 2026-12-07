package store

import (
	"errors"
	"io/fs"
	"os"
	"sort"
	"strings"

	"w2x/internal/config/name"
	"w2x/internal/config/rules"
	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// 本文件实现 Round 账本（`record.json` 的计数器 + `rounds/<round-id>/round.json`）。
//
// 职责边界：
//   - 账本只记录一次局部规则激活的身份、序号、起始 revision、终态与清理事实；不保存流量、cursor、
//     checkpoint 或 completeness（DESIGN §6：Round 不再拥有流量）；
//   - 创建走“staging 目录 + 原子 rename”，正式目录可见时 round.json 已经完整；终态只写一次，之后
//     不可再修改；
//   - Record 计数器（nextSequence/roundCount/lastRoundId）与终态在同一入口推进，避免两个调用方各写
//     一份“已结束一轮”的事实。
//
// 它不访问 Whistle、不判断 health、不决定 phase 迁移：那些属于 Round 用例层与物化器。
const (
	// roundsDirectoryName 是 Record 子树下 Round 集合的固定目录名。
	roundsDirectoryName = "rounds"
	// roundFileName 是单条 Round 的 canonical 账本文件名。
	roundFileName = "round.json"
	// roundStagingPrefix 是创建中的 Round 目录前缀。
	//
	// 点号开头与删除事务的 quarantine 同义：只读枚举必须忽略它，避免把未发布的 staging 当成一条
	// Round 历史。
	roundStagingPrefix = ".create-"
	// RoundLedgerSchemaVersion 是本包写入的 Round 账本 schema。
	//
	// 检查点 2 尚未对外发布，因此 v2 字段集直接写在 schemaVersion 1 里，不额外造一个需要迁移的版本。
	RoundLedgerSchemaVersion = 1
	// MaxRoundLedgerBytes 是单条 round.json 的字节上限（契约固定 256 KiB）。
	MaxRoundLedgerBytes = 256 * 1024
	// MaxRoundsPerRecord 是单 Record 的 Round 历史上限。
	//
	// 达到上限后 `record start` 在保留 sequence/物化规则之前拒绝；首版只能通过 `record remove
	// --force` 释放整条历史，不做部分清理或静默淘汰。
	MaxRoundsPerRecord = 4096
)

// RoundStatus 是 Round 账本的封闭状态集合。
//
// `registering|active` 表示这一轮还没收敛；`stopped|aborted` 是唯一两种终态。`completing|aborting`
// 是 Session 指针上的 fence phase：账本在 fence 期间保持最后一个已确认状态，终态写入时才推进，因此
// 读取方必须把“指针 phase”与“账本 status”分开投影，不能假设两者逐步同步。
type RoundStatus string

const (
	// RoundStatusRegistering 表示 Round 身份已提交、局部规则尚未确认生效。
	RoundStatusRegistering RoundStatus = "registering"
	// RoundStatusActive 表示 Round 已确认规则生效。
	RoundStatusActive RoundStatus = "active"
	// RoundStatusCompleting 表示 normal terminal 已取得 fence。
	RoundStatusCompleting RoundStatus = "completing"
	// RoundStatusAborting 表示 Round 被 abort/kill fence。
	RoundStatusAborting RoundStatus = "aborting"
	// RoundStatusStopped 表示按 normal `record stop` 收敛。
	RoundStatusStopped RoundStatus = "stopped"
	// RoundStatusAborted 表示被 user-abort/session-kill 强制收敛。
	RoundStatusAborted RoundStatus = "aborted"
)

// ValidRoundStatus 判断 status 是否属于封闭枚举。
func ValidRoundStatus(status RoundStatus) bool {
	switch status {
	case RoundStatusRegistering, RoundStatusActive, RoundStatusCompleting,
		RoundStatusAborting, RoundStatusStopped, RoundStatusAborted:
		return true
	default:
		return false
	}
}

// Terminal 判断账本状态是否为终态。
//
// 终态是 Round 历史的唯一不可变点：之后任何写入都只能是与现有字节一致的重试。
func (s RoundStatus) Terminal() bool {
	return s == RoundStatusStopped || s == RoundStatusAborted
}

// RoundTerminalStatus 是 Round 终态的分类。
//
// 只有两种终态：正常 stop 收敛的 `stopped`，以及 abort/kill 强制收敛的 `aborted`。容量或数据缺失
// 不新增状态，它们是终止原因之外的独立事实。
type RoundTerminalStatus string

const (
	// RoundTerminalStopped 表示 Round 按 normal stop 收敛。
	RoundTerminalStopped RoundTerminalStatus = "stopped"
	// RoundTerminalAborted 表示 Round 被 abort/kill 强制收敛。
	RoundTerminalAborted RoundTerminalStatus = "aborted"
)

// RoundStatus 把终态分类投影成账本状态。
func (s RoundTerminalStatus) RoundStatus() RoundStatus {
	return RoundStatus(string(s))
}

// RoundTerminationCause 是结束该 Round 的原因（封闭枚举）。
type RoundTerminationCause string

const (
	// RoundTerminationStop 表示 normal `record stop`。
	RoundTerminationStop RoundTerminationCause = "stop"
	// RoundTerminationUserAbort 表示 `record abort`。
	RoundTerminationUserAbort RoundTerminationCause = "user-abort"
	// RoundTerminationSessionKill 表示 `session kill` 在不可逆 commit 中 fence 了该 Round。
	RoundTerminationSessionKill RoundTerminationCause = "session-kill"
)

// ValidRoundTerminationCause 判断 cause 是否属于封闭枚举。
func ValidRoundTerminationCause(cause RoundTerminationCause) bool {
	switch cause {
	case RoundTerminationStop, RoundTerminationUserAbort, RoundTerminationSessionKill:
		return true
	default:
		return false
	}
}

// RoundCleanupRecordRules 描述终态时 Record active list 的清理事实。
//
// 只有两个取值：撤掉列表并 read-back（verified），或把这次清理交给下一次 `session start`
// （deferred-to-next-start）。后者只在 Whistle 已被证明消失、无法当场清理时使用，并在 Session
// Rule HEAD 上留下 `recordCleanupPending` 义务。
type RoundCleanupRecordRules string

const (
	// RoundCleanupVerified 表示 Record active list 已撤掉并 read-back 验证（record stop / 在线 record abort）。
	RoundCleanupVerified RoundCleanupRecordRules = "verified"
	// RoundCleanupDeferred 表示清理推迟到下一次 `session start`（Whistle 已被证明消失的离线 abort）。
	RoundCleanupDeferred RoundCleanupRecordRules = "deferred-to-next-start"
	// RoundCleanupDiscarded 表示 Record list 随 Session 的 Whistle 实例与 storage 一起删除，
	// w2x 没有单独 read-back（`session kill`）。
	//
	// 它与 verified 分开：kill 的终态在进程批次之前写入，此刻列表可能仍然生效；把“随实例一起消失”说成
	// “已验证清空”会让不可变账本说假话。
	RoundCleanupDiscarded RoundCleanupRecordRules = "discarded-with-session"
)

// ValidRoundCleanupRecordRules 判断清理事实是否属于封闭枚举。
func ValidRoundCleanupRecordRules(value RoundCleanupRecordRules) bool {
	switch value {
	case RoundCleanupVerified, RoundCleanupDeferred, RoundCleanupDiscarded:
		return true
	default:
		return false
	}
}

// RoundLedger 是一条 Round 的 canonical 账本内容。
//
// 字段顺序即 JSON 输出顺序。非终态时 stoppedAt/finalRecordRulesRevision/termination/cleanup 全部为
// null；终态时四者必须同时存在，由 normalizeRoundLedger 强制。
type RoundLedger struct {
	// SchemaVersion 是账本 schema 版本。
	SchemaVersion int `json:"schemaVersion"`
	// ID 是 Round 的不可变 UUID v4。
	ID string `json:"id"`
	// SessionID 是所属 Session 的 UUID。
	SessionID string `json:"sessionId"`
	// RecordName 是所属 Record name。
	RecordName string `json:"recordName"`
	// Sequence 是该 Record 内单调递增的序号（从 1 开始，允许 crash gap）。
	Sequence int `json:"sequence"`
	// Status 是 Round 状态。
	Status RoundStatus `json:"status"`
	// StartedAt 是 Round 开始时间（canonical UTC 毫秒串）。
	StartedAt string `json:"startedAt"`
	// StoppedAt 是终态收敛时间；非终态为 null。
	StoppedAt *string `json:"stoppedAt"`
	// StartSessionRulesRevision 是 Round 开始时 Session Rules revision。
	StartSessionRulesRevision int `json:"startSessionRulesRevision"`
	// StartRecordRulesRevision 是 Round 开始时 Record Rules revision。
	StartRecordRulesRevision int `json:"startRecordRulesRevision"`
	// FinalRecordRulesRevision 是终态时的 Record Rules revision；非终态为 null。
	FinalRecordRulesRevision *int `json:"finalRecordRulesRevision"`
	// Termination 是结束原因；非终态为 null。
	Termination *RoundTermination `json:"termination"`
	// Cleanup 是 Record active list 的清理事实；非终态为 null。
	Cleanup *RoundCleanup `json:"cleanup"`
}

// RoundTermination 是终态账本里的结束原因。
type RoundTermination struct {
	// Cause 是结束原因。
	Cause RoundTerminationCause `json:"cause"`
	// At 是结束时间（与 stoppedAt 相同）。
	At string `json:"at"`
}

// RoundCleanup 是终态账本里的清理事实。
type RoundCleanup struct {
	// RecordRules 是 Record active list 的清理结论。
	RecordRules RoundCleanupRecordRules `json:"recordRules"`
}

// RoundCreateInput 是一次 Round 创建（registering）的事实。
type RoundCreateInput struct {
	// SessionID 是所属 Session。
	SessionID string
	// RecordName 是所属 Record。
	RecordName string
	// RoundID 是本次 Round 的 UUID v4。
	RoundID string
	// Sequence 是本次 Round 的序号（由 record.json.nextSequence 保留）。
	Sequence int
	// StartedAt 是开始时间。
	StartedAt string
	// StartSessionRulesRevision 是开始时 Session Rules revision。
	StartSessionRulesRevision int
	// StartRecordRulesRevision 是开始时 Record Rules revision。
	StartRecordRulesRevision int
}

// RoundTerminalInput 是一次 Round 终态发布的事实。
//
// counters 与终态一起推进：`record rounds/status` 读到终态时，Record 的 roundCount/lastRoundId 必须
// 已经把它计入，否则投影会永久自相矛盾。
type RoundTerminalInput struct {
	// SessionID 是所属 Session。
	SessionID string
	// RecordName 是所属 Record。
	RecordName string
	// RoundID 是 Round 的不可变 UUID v4。
	RoundID string
	// Status 是终态分类。
	Status RoundTerminalStatus
	// Cause 是结束原因。
	Cause RoundTerminationCause
	// At 是收敛时间（canonical UTC 毫秒串）。
	At string
	// FinalRecordRulesRevision 是终态时的 Record Rules revision。
	FinalRecordRulesRevision int
	// Cleanup 是 Record active list 的清理事实。
	Cleanup RoundCleanupRecordRules
}

// TerminalInput 返回已提交终态的发布输入，用于补齐计数器而不重新计算历史事实。
//
// 调用方须先确认 Status.Terminal()；账本由严格 reader 校验，终态的指针字段必定存在。
// 非终态调用属于编程错误，不能以零值伪装成一条终态。
func (l RoundLedger) TerminalInput() RoundTerminalInput {
	if !l.Status.Terminal() {
		panic("TerminalInput requires a terminal round ledger")
	}
	return RoundTerminalInput{
		SessionID: l.SessionID, RecordName: l.RecordName, RoundID: l.ID,
		Status: RoundTerminalStatus(l.Status), Cause: l.Termination.Cause, At: *l.StoppedAt,
		FinalRecordRulesRevision: *l.FinalRecordRulesRevision, Cleanup: l.Cleanup.RecordRules,
	}
}

// RoundTerminalResult 是一次终态发布的结果。
type RoundTerminalResult struct {
	// Changed 表示本次调用真的推进了终态（或计数器）。
	Changed bool
	// RecordAbsent 表示 Record 子树不存在，因此没有账本可写。
	//
	// 这不是错误：没有 Record 定义就没有 Round 历史，kill 后续会删除整个配置子树。
	RecordAbsent bool
}

// recordCounterUpdate 是终态对 Record 计数器的投影。
type recordCounterUpdate struct {
	definition RecordDefinition
	changed    bool
}

// CreateRound 创建一条 registering Round 账本。
//
// 发布方式是“staging 目录写完完整 round.json 再原子 rename 到 `rounds/<round-id>`”：正式目录一旦
// 可见，账本就已经完整，读者不会看到半个历史。已存在同 ID 且 identity 完全相同的 registering/active
// 账本时按幂等重试返回；其他情形 fail closed，不覆盖别人写的 Round。
func (s *Store) CreateRound(handle *lock.Handle, input RoundCreateInput) (RoundLedger, error) {
	if err := s.assertSessionLock(handle, input.SessionID); err != nil {
		return RoundLedger{}, err
	}
	ledger := RoundLedger{
		SchemaVersion:             RoundLedgerSchemaVersion,
		ID:                        input.RoundID,
		SessionID:                 input.SessionID,
		RecordName:                input.RecordName,
		Sequence:                  input.Sequence,
		Status:                    RoundStatusRegistering,
		StartedAt:                 input.StartedAt,
		StartSessionRulesRevision: input.StartSessionRulesRevision,
		StartRecordRulesRevision:  input.StartRecordRulesRevision,
	}
	document, err := encodeRoundLedger(ledger)
	if err != nil {
		return RoundLedger{}, err
	}
	layout, err := s.recordPaths(input.SessionID, input.RecordName)
	if err != nil {
		return RoundLedger{}, err
	}
	roundsDirectory, roundDirectory, err := s.roundDirectories(layout, input.RoundID)
	if err != nil {
		return RoundLedger{}, err
	}
	existing, err := readRoundLedgerIfPresent(roundDirectory)
	if err != nil {
		return RoundLedger{}, err
	}
	if existing != nil {
		if !sameRoundIdentity(*existing, ledger) || existing.Status.Terminal() {
			return RoundLedger{}, stateInvalidError("$.roundId", "ROUND_ALREADY_EXISTS")
		}
		return *existing, nil
	}
	if err := storage.EnsurePrivateChildDirectory(roundsDirectory); err != nil {
		return RoundLedger{}, stateIOError("ensure-rounds", storage.ReasonOf(err))
	}
	staging, err := directChild(roundsDirectory, roundStagingPrefix+input.RoundID)
	if err != nil {
		return RoundLedger{}, err
	}
	if err := storage.CreatePrivateDirectoryExclusive(staging); err != nil {
		// staging 目录已经存在说明上一次创建没有清理干净：不能猜它属于本次操作，必须由调用方的
		// orphan 清理按精确规则处理。
		return RoundLedger{}, stateIOError("create-round-staging", storage.ReasonOf(err))
	}
	stagedPath, err := directChild(staging, roundFileName)
	if err != nil {
		return RoundLedger{}, err
	}
	if err := storage.CreatePrivateFileExclusive(stagedPath, document); err != nil {
		return RoundLedger{}, stateIOError("create-round", storage.ReasonOf(err))
	}
	if err := storage.SyncDirectory(staging); err != nil {
		return RoundLedger{}, stateIOError("create-round", storage.ReasonOf(err))
	}
	if err := storage.RenameNoReplace(staging, roundDirectory); err != nil {
		return RoundLedger{}, stateIOError("publish-round", storage.ReasonOf(err))
	}
	if err := storage.SyncDirectory(roundsDirectory); err != nil {
		return RoundLedger{}, stateIOError("publish-round", storage.ReasonOf(err))
	}
	return ledger, nil
}

// PublishRoundActive 把 registering 账本推进为 active。
//
// 它是幂等的：已经是 active 时只读回返回，不重复写盘。终态账本不可再改，因此这里也拒绝从终态回退。
func (s *Store) PublishRoundActive(
	handle *lock.Handle,
	sessionID, recordName, roundID string,
) (RoundLedger, error) {
	if err := s.assertSessionLock(handle, sessionID); err != nil {
		return RoundLedger{}, err
	}
	ledger, roundDirectory, err := s.requireRound(sessionID, recordName, roundID)
	if err != nil {
		return RoundLedger{}, err
	}
	if ledger.Status == RoundStatusActive {
		return ledger, nil
	}
	if ledger.Status != RoundStatusRegistering {
		return RoundLedger{}, stateInvalidError("$.status", "ROUND_STATUS_NOT_ACTIVATABLE")
	}
	ledger.Status = RoundStatusActive
	if err := s.writeRoundLedger(handle, roundDirectory, ledger); err != nil {
		return RoundLedger{}, err
	}
	return ledger, nil
}

// PublishRoundTerminal 写入 Round 终态并推进 Record 计数器。
//
// 顺序固定为“终态账本 → record.json 计数器”，两次写入都幂等：终态字节必须完全一致，计数器以
// `lastRoundId == roundId` 判定已完成。调用方必须持有该 Session 的 mutation 锁；每次写盘前复核。
func (s *Store) PublishRoundTerminal(handle *lock.Handle, input RoundTerminalInput) (RoundTerminalResult, error) {
	terminal, err := terminalLedgerFacts(input)
	if err != nil {
		return RoundTerminalResult{}, err
	}
	if err := s.assertSessionLock(handle, input.SessionID); err != nil {
		return RoundTerminalResult{}, err
	}
	// Record 定义是“这条 Round 属于哪个 Record”的唯一权威；缺失时没有历史可写。
	definition, err := s.ReadRecordDefinition(input.SessionID, input.RecordName)
	if err != nil {
		return RoundTerminalResult{}, err
	}
	if definition == nil {
		return RoundTerminalResult{RecordAbsent: true}, nil
	}
	ledger, roundDirectory, err := s.requireRound(input.SessionID, input.RecordName, input.RoundID)
	if err != nil {
		return RoundTerminalResult{}, err
	}
	changed := false
	if ledger.Status.Terminal() {
		// 终态是历史：只接受与本次结论逐字段相同的重试。
		if !sameRoundTerminal(ledger, terminal) {
			return RoundTerminalResult{}, stateInvalidError("$.terminal", "ROUND_TERMINAL_CONFLICT")
		}
	} else {
		next := ledger
		next.Status = terminal.Status
		next.StoppedAt = terminal.StoppedAt
		next.FinalRecordRulesRevision = terminal.FinalRecordRulesRevision
		next.Termination = terminal.Termination
		next.Cleanup = terminal.Cleanup
		if err := s.writeRoundLedger(handle, roundDirectory, next); err != nil {
			return RoundTerminalResult{}, err
		}
		ledger = next
		changed = true
	}
	counter, err := s.publishRecordCounter(handle, *definition, ledger)
	if err != nil {
		return RoundTerminalResult{}, err
	}
	return RoundTerminalResult{Changed: changed || counter.changed}, nil
}

// ReadRound 读取一条 Round 账本。
//
// Record 或 Round 不存在返回 (nil, nil)：调用方据此区分“没有历史”和“账本损坏”。
func (s *Store) ReadRound(sessionID, recordName, roundID string) (*RoundLedger, error) {
	if !session.ValidSessionID(roundID) {
		return nil, stateInvalidError("$.roundId", "ROUND_ID_INVALID")
	}
	layout, err := s.recordPaths(sessionID, recordName)
	if err != nil {
		return nil, err
	}
	present, err := assertDirectoryChain(layout.ownerDirectory)
	if err != nil || !present {
		return nil, err
	}
	_, roundDirectory, err := s.roundDirectories(layout, roundID)
	if err != nil {
		return nil, err
	}
	ledger, err := readRoundLedgerIfPresent(roundDirectory)
	if err != nil || ledger == nil {
		return nil, err
	}
	if err := validateRoundIdentity(*ledger, sessionID, recordName, roundID); err != nil {
		return nil, err
	}
	return ledger, nil
}

// ListRounds 返回一个 Record 的全部 Round 账本，按 sequence 降序（同序号按 ID 升序稳定）。
//
// 只读枚举忽略点号开头的 staging/quarantine 目录；其他不合文法的条目说明目录被外部写过，fail closed
// 而不是跳过。每条账本的 identity 必须与路径一致，避免把别的 Record 的历史拼进来。
func (s *Store) ListRounds(sessionID, recordName string) ([]RoundLedger, error) {
	layout, err := s.recordPaths(sessionID, recordName)
	if err != nil {
		return nil, err
	}
	present, err := assertDirectoryChain(layout.ownerDirectory)
	if err != nil || !present {
		return nil, err
	}
	roundsDirectory, err := directChild(layout.ownerDirectory, roundsDirectoryName)
	if err != nil {
		return nil, err
	}
	info, err := storage.LstatIfPresent(roundsDirectory)
	if err != nil {
		return nil, stateIOError("list-rounds", storage.ReasonOf(err))
	}
	if info == nil {
		return nil, nil
	}
	entries, err := os.ReadDir(roundsDirectory)
	if err != nil {
		return nil, stateIOError("list-rounds", storage.ReasonOf(err))
	}
	ledgers := make([]RoundLedger, 0, len(entries))
	for _, entry := range entries {
		roundID := entry.Name()
		if strings.HasPrefix(roundID, ".") {
			continue
		}
		if !session.ValidSessionID(roundID) || !entry.IsDir() {
			return nil, stateInvalidError("$", "ROUND_ENTRY_INVALID")
		}
		roundDirectory, err := directChild(roundsDirectory, roundID)
		if err != nil {
			return nil, err
		}
		ledger, err := readRoundLedgerIfPresent(roundDirectory)
		if err != nil {
			return nil, err
		}
		if ledger == nil {
			// 枚举后被删除：本次结果不含它即可，下一次读取自然消失。
			continue
		}
		if err := validateRoundIdentity(*ledger, sessionID, recordName, roundID); err != nil {
			return nil, err
		}
		ledgers = append(ledgers, *ledger)
	}
	sort.Slice(ledgers, func(left, right int) bool {
		if ledgers[left].Sequence != ledgers[right].Sequence {
			return ledgers[left].Sequence > ledgers[right].Sequence
		}
		return ledgers[left].ID < ledgers[right].ID
	})
	return ledgers, nil
}

// CleanupPreCommitRounds 清理一个 Record 的 pre-commit 残留。
//
// 两种残留都可证明“从未生效”：
//   - `.create-<round-id>` staging：Round 目录还没 rename 到 canonical 名，读者从未看到它；
//   - 序号为 maximumSequence、仍为 registering、且没有被 Session 指针引用的账本：sequence 已保留但
//     Whistle effect 从未发生（Session 指针是 start 的本地 commit point，指针缺失即证明未生效）。
//
// 清理只删除已校验的精确目录，不扫描无关内容；无法证明安全时 fail closed，由调用方报告而不是继续
// 新建 Round。
func (s *Store) CleanupPreCommitRounds(handle *lock.Handle, sessionID, recordName string, maximumSequence int) error {
	if err := s.assertSessionLock(handle, sessionID); err != nil {
		return err
	}
	layout, err := s.recordPaths(sessionID, recordName)
	if err != nil {
		return err
	}
	present, err := assertDirectoryChain(layout.ownerDirectory)
	if err != nil || !present {
		return err
	}
	roundsDirectory, err := directChild(layout.ownerDirectory, roundsDirectoryName)
	if err != nil {
		return err
	}
	info, err := storage.LstatIfPresent(roundsDirectory)
	if err != nil {
		return stateIOError("cleanup-rounds", storage.ReasonOf(err))
	}
	if info == nil {
		return nil
	}
	entries, err := os.ReadDir(roundsDirectory)
	if err != nil {
		return stateIOError("cleanup-rounds", storage.ReasonOf(err))
	}
	for _, entry := range entries {
		name := entry.Name()
		target, err := directChild(roundsDirectory, name)
		if err != nil {
			return err
		}
		switch {
		case strings.HasPrefix(name, roundStagingPrefix):
			if err := removeRoundDirectory(target); err != nil {
				return err
			}
		case session.ValidSessionID(name) && entry.IsDir():
			ledger, err := readRoundLedgerIfPresent(target)
			if err != nil {
				return err
			}
			if ledger == nil || ledger.Status.Terminal() || ledger.Sequence != maximumSequence {
				continue
			}
			if err := removeRoundDirectory(target); err != nil {
				return err
			}
		case strings.HasPrefix(name, "."):
			// 其他点号目录不是本事务创建的 staging；保留现场，由人工判断。
			continue
		default:
			return stateInvalidError("$", "ROUND_ENTRY_INVALID")
		}
	}
	return storage.SyncDirectory(roundsDirectory)
}

// ReadRecordRulesRevision 读取 Record 在指定 revision 的 RuleSet。
//
// 它用于 `rules reset --record`：恢复内容必须来自不可变 revision，而不是当前 HEAD 或 Whistle 正文。
func (s *Store) ReadRecordRulesRevision(sessionID, recordName string, revision int) (rules.Set, error) {
	scope, err := RecordScope(sessionID, recordName)
	if err != nil {
		return rules.Set{}, err
	}
	paths, err := s.pathsFor(scope)
	if err != nil {
		return rules.Set{}, err
	}
	present, err := assertDirectoryChain(paths.ownerDirectory, paths.rulesDirectory)
	if err != nil || !present {
		return rules.Set{}, stateInvalidError("$", "RECORD_RULES_UNAVAILABLE")
	}
	return s.readRules(paths, revision)
}

// requireRound 读取一条必须存在的 Round 账本及其目录。
func (s *Store) requireRound(sessionID, recordName, roundID string) (RoundLedger, string, error) {
	if !session.ValidSessionID(roundID) {
		return RoundLedger{}, "", stateInvalidError("$.roundId", "ROUND_ID_INVALID")
	}
	layout, err := s.recordPaths(sessionID, recordName)
	if err != nil {
		return RoundLedger{}, "", err
	}
	present, err := assertDirectoryChain(layout.ownerDirectory)
	if err != nil || !present {
		return RoundLedger{}, "", stateInvalidError("$", "ROUND_LEDGER_MISSING")
	}
	_, roundDirectory, err := s.roundDirectories(layout, roundID)
	if err != nil {
		return RoundLedger{}, "", err
	}
	ledger, err := readRoundLedgerIfPresent(roundDirectory)
	if err != nil {
		return RoundLedger{}, "", err
	}
	if ledger == nil {
		return RoundLedger{}, "", stateInvalidError("$", "ROUND_LEDGER_MISSING")
	}
	if err := validateRoundIdentity(*ledger, sessionID, recordName, roundID); err != nil {
		return RoundLedger{}, "", err
	}
	return *ledger, roundDirectory, nil
}

// roundDirectories 返回 `rounds/` 与 `rounds/<round-id>/`。
func (s *Store) roundDirectories(layout recordLayout, roundID string) (string, string, error) {
	roundsDirectory, err := directChild(layout.ownerDirectory, roundsDirectoryName)
	if err != nil {
		return "", "", err
	}
	roundDirectory, err := directChild(roundsDirectory, roundID)
	if err != nil {
		return "", "", err
	}
	return roundsDirectory, roundDirectory, nil
}

// writeRoundLedger 原子重写一个已存在的 Round 账本。
//
// rename 之前复核 session 锁：锁被回收后继续改写历史会让两个 writer 的终态互相覆盖。
func (s *Store) writeRoundLedger(handle *lock.Handle, roundDirectory string, ledger RoundLedger) error {
	document, err := encodeRoundLedger(ledger)
	if err != nil {
		return err
	}
	path, err := directChild(roundDirectory, roundFileName)
	if err != nil {
		return err
	}
	if err := storage.AtomicWritePrivateFileGuarded(path, document, func() error {
		return s.assertSessionLock(handle, ledger.SessionID)
	}); err != nil {
		return stateIOError("publish-round", storage.ReasonOf(err))
	}
	return nil
}

// publishRecordCounter 把终态 Round 计入 record.json 计数器。
//
// `lastRoundId == roundId` 是“已经计入”的判据；sequence 允许 crash gap，因此不要求
// roundCount == sequence-1，只拒绝“计数已经达到或超过本 Round 序号”的自相矛盾状态。
func (s *Store) publishRecordCounter(
	handle *lock.Handle,
	definition RecordDefinition,
	ledger RoundLedger,
) (recordCounterUpdate, error) {
	if definition.LastRoundID != nil && *definition.LastRoundID == ledger.ID {
		return recordCounterUpdate{definition: definition}, nil
	}
	if definition.RoundCount >= ledger.Sequence {
		return recordCounterUpdate{}, stateInvalidError("$.roundCount", "RECORD_COUNTER_MISMATCH")
	}
	next := definition
	next.RoundCount = definition.RoundCount + 1
	roundID := ledger.ID
	next.LastRoundID = &roundID
	next.Revision = definition.Revision + 1
	if ledger.StoppedAt != nil && *ledger.StoppedAt > next.UpdatedAt {
		next.UpdatedAt = *ledger.StoppedAt
	}
	document, err := encodeRecordDefinition(next)
	if err != nil {
		return recordCounterUpdate{}, err
	}
	layout, err := s.recordPaths(ledger.SessionID, ledger.RecordName)
	if err != nil {
		return recordCounterUpdate{}, err
	}
	if err := storage.AtomicWritePrivateFileGuarded(layout.definitionPath, document, func() error {
		return s.assertSessionLock(handle, ledger.SessionID)
	}); err != nil {
		return recordCounterUpdate{}, stateIOError("publish-record-counter", storage.ReasonOf(err))
	}
	return recordCounterUpdate{definition: next, changed: true}, nil
}

// terminalLedgerFacts 校验终态输入并投影成待写账本事实。
func terminalLedgerFacts(input RoundTerminalInput) (RoundLedger, error) {
	if !session.ValidSessionID(input.RoundID) {
		return RoundLedger{}, stateInvalidError("$.id", "ROUND_ID_INVALID")
	}
	switch input.Status {
	case RoundTerminalStopped, RoundTerminalAborted:
	default:
		return RoundLedger{}, stateInvalidError("$.status", "ROUND_STATUS_INVALID")
	}
	if !ValidRoundTerminationCause(input.Cause) {
		return RoundLedger{}, stateInvalidError("$.termination.cause", "ROUND_CAUSE_INVALID")
	}
	// 终态与 cause 必须一致：`stopped` 只来自 normal stop，`aborted` 只来自 user-abort/session-kill。
	// 交叉组合会让不可变历史自相矛盾（“正常停止却由 kill 结束”）。
	if (input.Status == RoundTerminalStopped) != (input.Cause == RoundTerminationStop) {
		return RoundLedger{}, stateInvalidError("$.termination.cause", "ROUND_STATUS_CAUSE_MISMATCH")
	}
	if !ValidRoundCleanupRecordRules(input.Cleanup) {
		return RoundLedger{}, stateInvalidError("$.cleanup.recordRules", "ROUND_CLEANUP_INVALID")
	}
	if !validTimestamp(input.At) {
		return RoundLedger{}, stateInvalidError("$.stoppedAt", "TIMESTAMP_INVALID")
	}
	if input.FinalRecordRulesRevision < 0 {
		return RoundLedger{}, stateInvalidError("$.finalRecordRulesRevision", "REVISION_INVALID")
	}
	at := input.At
	final := input.FinalRecordRulesRevision
	return RoundLedger{
		SchemaVersion:            RoundLedgerSchemaVersion,
		ID:                       input.RoundID,
		SessionID:                input.SessionID,
		RecordName:               input.RecordName,
		Status:                   input.Status.RoundStatus(),
		StoppedAt:                &at,
		FinalRecordRulesRevision: &final,
		Termination:              &RoundTermination{Cause: input.Cause, At: input.At},
		Cleanup:                  &RoundCleanup{RecordRules: input.Cleanup},
	}, nil
}

// sameRoundIdentity 判断两条账本是否描述同一轮的起始事实。
func sameRoundIdentity(left, right RoundLedger) bool {
	return left.ID == right.ID && left.SessionID == right.SessionID &&
		left.RecordName == right.RecordName && left.Sequence == right.Sequence &&
		left.StartedAt == right.StartedAt &&
		left.StartSessionRulesRevision == right.StartSessionRulesRevision &&
		left.StartRecordRulesRevision == right.StartRecordRulesRevision
}

// sameRoundTerminal 判断两条终态账本的终态事实是否完全相同。
func sameRoundTerminal(existing, expected RoundLedger) bool {
	return existing.Status == expected.Status &&
		existing.StoppedAt != nil && expected.StoppedAt != nil && *existing.StoppedAt == *expected.StoppedAt &&
		existing.FinalRecordRulesRevision != nil && expected.FinalRecordRulesRevision != nil &&
		*existing.FinalRecordRulesRevision == *expected.FinalRecordRulesRevision &&
		existing.Termination != nil && expected.Termination != nil &&
		*existing.Termination == *expected.Termination &&
		existing.Cleanup != nil && expected.Cleanup != nil && *existing.Cleanup == *expected.Cleanup
}

// validateRoundIdentity 校验账本与路径 identity 一致。
func validateRoundIdentity(ledger RoundLedger, sessionID, recordName, roundID string) error {
	if ledger.ID != roundID || ledger.SessionID != sessionID || ledger.RecordName != recordName {
		return stateInvalidError("$", "ROUND_IDENTITY_MISMATCH")
	}
	return nil
}

// readRoundLedgerIfPresent 读取 `rounds/<round-id>/round.json`。
//
// 目录或文件不存在都返回 (nil, nil)：创建/删除的中间态不投影成“损坏的半个账本”，而由调用方按
// “没有这条历史”处理。
func readRoundLedgerIfPresent(roundDirectory string) (*RoundLedger, error) {
	info, err := storage.LstatIfPresent(roundDirectory)
	if err != nil {
		return nil, stateIOError("read-round", storage.ReasonOf(err))
	}
	if info == nil {
		return nil, nil
	}
	if _, err := storage.AssertDirectory(roundDirectory, "ROUND_DIRECTORY_NOT_REAL"); err != nil {
		return nil, stateInvalidError("$", "ROUND_DIRECTORY_NOT_REAL")
	}
	path, err := directChild(roundDirectory, roundFileName)
	if err != nil {
		return nil, err
	}
	data, err := storage.ReadPrivateFileLimited(path, MaxRoundLedgerBytes)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, stateIOError("read-round", storage.ReasonOf(err))
	}
	ledger, err := decodeRoundLedger(data)
	if err != nil {
		return nil, err
	}
	return &ledger, nil
}

// removeRoundDirectory 删除一条已证明属于本包的 Round 目录。
//
// 只接受真实目录，且目录内必须是本包写入的固定文件；其他内容说明有本包之外的写者，继续删就是在替
// 未知内容做决定。
func removeRoundDirectory(roundDirectory string) error {
	info, err := storage.LstatIfPresent(roundDirectory)
	if err != nil {
		return stateIOError("remove-round", storage.ReasonOf(err))
	}
	if info == nil {
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return stateInvalidError("$", "ROUND_DIRECTORY_NOT_REAL")
	}
	entries, err := os.ReadDir(roundDirectory)
	if err != nil {
		return stateIOError("remove-round", storage.ReasonOf(err))
	}
	for _, entry := range entries {
		if entry.Name() == roundFileName && entry.Type().IsRegular() {
			continue
		}
		return stateInvalidError("$", "ROUND_DIRECTORY_CONTENT_INVALID")
	}
	if err := storage.RemoveOwnedDirectory(roundDirectory); err != nil {
		return stateIOError("remove-round", storage.ReasonOf(err))
	}
	return nil
}

// encodeRoundLedger 输出 canonical Round 账本字节。
func encodeRoundLedger(ledger RoundLedger) ([]byte, error) {
	normalized, err := normalizeRoundLedger(ledger)
	if err != nil {
		return nil, err
	}
	data, err := encodeJSON(normalized)
	if err != nil {
		return nil, err
	}
	if len(data) > MaxRoundLedgerBytes {
		return nil, stateInvalidError("$", "ROUND_LEDGER_TOO_LARGE")
	}
	return data, nil
}

// decodeRoundLedger 严格解析 Round 账本。
func decodeRoundLedger(data []byte) (RoundLedger, error) {
	if len(data) > MaxRoundLedgerBytes {
		return RoundLedger{}, stateInvalidError("$", "ROUND_LEDGER_TOO_LARGE")
	}
	var ledger RoundLedger
	if err := storage.DecodeStrictJSON(data, &ledger); err != nil {
		return RoundLedger{}, stateInvalidError("$", "ROUND_SCHEMA_INVALID")
	}
	return normalizeRoundLedger(ledger)
}

// normalizeRoundLedger 校验账本的语法与终态交叉事实。
//
// 编码与解码共用它：能写出去的内容与能被接受的内容只有一套规则。
func normalizeRoundLedger(ledger RoundLedger) (RoundLedger, error) {
	if ledger.SchemaVersion != RoundLedgerSchemaVersion {
		return RoundLedger{}, stateInvalidError("$.schemaVersion", "SCHEMA_VERSION_UNSUPPORTED")
	}
	if !session.ValidSessionID(ledger.ID) {
		return RoundLedger{}, stateInvalidError("$.id", "ROUND_ID_INVALID")
	}
	if !session.ValidSessionID(ledger.SessionID) {
		return RoundLedger{}, stateInvalidError("$.sessionId", "SESSION_ID_INVALID")
	}
	if !name.ValidRecordName(ledger.RecordName) {
		return RoundLedger{}, stateInvalidError("$.recordName", "RECORD_NAME_INVALID")
	}
	if ledger.Sequence < 1 {
		return RoundLedger{}, stateInvalidError("$.sequence", "SEQUENCE_INVALID")
	}
	if !ValidRoundStatus(ledger.Status) {
		return RoundLedger{}, stateInvalidError("$.status", "ROUND_STATUS_INVALID")
	}
	if !validTimestamp(ledger.StartedAt) {
		return RoundLedger{}, stateInvalidError("$.startedAt", "TIMESTAMP_INVALID")
	}
	if ledger.StartSessionRulesRevision < 0 || ledger.StartRecordRulesRevision < 0 {
		return RoundLedger{}, stateInvalidError("$.startSessionRulesRevision", "REVISION_INVALID")
	}
	terminalFieldsPresent := ledger.StoppedAt != nil || ledger.FinalRecordRulesRevision != nil ||
		ledger.Termination != nil || ledger.Cleanup != nil
	if !ledger.Status.Terminal() {
		if terminalFieldsPresent {
			return RoundLedger{}, stateInvalidError("$.status", "NON_TERMINAL_ROUND_HAS_TERMINAL_FACTS")
		}
		return ledger, nil
	}
	if ledger.StoppedAt == nil || ledger.FinalRecordRulesRevision == nil ||
		ledger.Termination == nil || ledger.Cleanup == nil {
		return RoundLedger{}, stateInvalidError("$.status", "TERMINAL_ROUND_MISSING_FACTS")
	}
	if !validTimestamp(*ledger.StoppedAt) || *ledger.StoppedAt < ledger.StartedAt {
		return RoundLedger{}, stateInvalidError("$.stoppedAt", "TIMESTAMP_INVALID")
	}
	if *ledger.FinalRecordRulesRevision < 0 {
		return RoundLedger{}, stateInvalidError("$.finalRecordRulesRevision", "REVISION_INVALID")
	}
	if !ValidRoundTerminationCause(ledger.Termination.Cause) {
		return RoundLedger{}, stateInvalidError("$.termination.cause", "ROUND_CAUSE_INVALID")
	}
	if ledger.Termination.At != *ledger.StoppedAt {
		return RoundLedger{}, stateInvalidError("$.termination.at", "TERMINATION_AT_MISMATCH")
	}
	if (ledger.Status == RoundStatusStopped) != (ledger.Termination.Cause == RoundTerminationStop) {
		return RoundLedger{}, stateInvalidError("$.termination.cause", "ROUND_STATUS_CAUSE_MISMATCH")
	}
	if !ValidRoundCleanupRecordRules(ledger.Cleanup.RecordRules) {
		return RoundLedger{}, stateInvalidError("$.cleanup.recordRules", "ROUND_CLEANUP_INVALID")
	}
	return ledger, nil
}

// ReserveRecordRoundSequence 保留下一个 Round sequence 并推进 Record 定义 revision。
//
// sequence 一旦保留就不复用：即使随后崩溃留下 crash gap，也不会把同一序号分配给两轮。定义的
// updatedAt 只在真实变化时推进，revision 必须变化以反映“分配过一次 Round”。
func (s *Store) ReserveRecordRoundSequence(
	handle *lock.Handle,
	sessionID, recordName, updatedAt string,
) (RecordDefinition, error) {
	if err := s.assertSessionLock(handle, sessionID); err != nil {
		return RecordDefinition{}, err
	}
	if !validTimestamp(updatedAt) {
		return RecordDefinition{}, stateInvalidError("$.updatedAt", "TIMESTAMP_INVALID")
	}
	definition, err := s.ReadRecordDefinition(sessionID, recordName)
	if err != nil {
		return RecordDefinition{}, err
	}
	if definition == nil {
		return RecordDefinition{}, recordNotFoundError(recordName)
	}
	next := *definition
	if next.NextSequence < 1 || next.NextSequence > MaxRoundsPerRecord+1 {
		return RecordDefinition{}, stateInvalidError("$.nextSequence", "SEQUENCE_INVALID")
	}
	next.NextSequence = definition.NextSequence + 1
	next.Revision = definition.Revision + 1
	if updatedAt > next.UpdatedAt {
		next.UpdatedAt = updatedAt
	}
	document, err := encodeRecordDefinition(next)
	if err != nil {
		return RecordDefinition{}, err
	}
	layout, err := s.recordPaths(sessionID, recordName)
	if err != nil {
		return RecordDefinition{}, err
	}
	if err := storage.AtomicWritePrivateFileGuarded(layout.definitionPath, document, func() error {
		return s.assertSessionLock(handle, sessionID)
	}); err != nil {
		return RecordDefinition{}, stateIOError("reserve-round-sequence", storage.ReasonOf(err))
	}
	return next, nil
}
