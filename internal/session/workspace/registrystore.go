package workspace

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"

	"w2x/internal/protocol"
	"w2x/internal/storage"
)

// Registry 是 attachment epoch/journal 的文件入口。
//
// 它只做“按固定布局读写一份 epoch 或 journal”，不推进 epoch、不 replay、不删除 binding；
// 事务语义由 internal/session/attach 的 coordinator 负责。写入使用 file + 父目录 durability
// barrier，create-if-absent 语义用于 journal 发布。
type Registry struct {
	paths         storage.Paths
	createFile    func(string, []byte, func() error) error
	syncDirectory func(string) error
}

// NewRegistry 构造 registry。
func NewRegistry(paths storage.Paths) (*Registry, error) {
	if paths.Root() == "" {
		return nil, errors.New("workspace: storage paths are required")
	}
	return &Registry{paths: paths, createFile: storage.AtomicCreatePrivateFileGuarded, syncDirectory: storage.SyncDirectory}, nil
}

// ReadEpoch 读取 seqlock；文件不存在返回 (nil, nil)。
func (r *Registry) ReadEpoch() (*Epoch, error) {
	present, err := r.layoutReadable()
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, nil
	}
	data, err := storage.ReadPrivateFileLimited(r.paths.AttachmentEpochFile(), MaxEpochBytes)
	if err != nil {
		if isNotExist(err) {
			return nil, nil
		}
		return nil, classifyStorageError(err)
	}
	epoch, err := DecodeEpoch(data)
	if err != nil {
		return nil, err
	}
	return &epoch, nil
}

// WriteEpoch 原子写入 epoch。
//
// createIfAbsent 为 true 时使用 create-if-absent：fresh registry 的首个 mutation 必须由唯一
// 一个 writer 发布 odd epoch 1，不能覆盖别人的文件。
func (r *Registry) WriteEpoch(epoch Epoch, createIfAbsent bool) error {
	return r.WriteEpochGuarded(epoch, createIfAbsent, nil)
}

// WriteEpochGuarded 在完整文件 fsync 后复核 fence，再发布 epoch。
// fresh epoch 排他创建；已有 epoch 原子替换。已发布但目录同步失败时精确读回并重做 barrier。
func (r *Registry) WriteEpochGuarded(epoch Epoch, createIfAbsent bool, fence func() error) error {
	document, err := EncodeEpoch(epoch)
	if err != nil {
		return err
	}
	if err := r.ensureWritableLayout(); err != nil {
		return err
	}
	target := r.paths.AttachmentEpochFile()
	if createIfAbsent {
		if err := r.createFile(target, document, fence); err != nil {
			if errors.Is(err, os.ErrExist) {
				failure := protocolRecoveryFailed("epoch-already-exists")
				failure.Details["reasonCode"] = storage.ReasonOf(err)
				return failure
			}
			return r.confirmEpochPublication(target, document, fence, err)
		}
		return nil
	}
	if err := storage.AtomicWritePrivateFileGuarded(target, document, fence); err != nil {
		return r.confirmEpochPublication(target, document, fence, err)
	}
	return nil
}

// ReadJournal 读取 journal，并返回其规范化字节。
//
// 文件不存在返回 (nil, nil, nil)：调用方据此区分“没有 pending transaction”和“journal 损坏”。
func (r *Registry) ReadJournal() (*Journal, []byte, error) {
	present, err := r.layoutReadable()
	if err != nil {
		return nil, nil, err
	}
	if !present {
		return nil, nil, nil
	}
	data, err := storage.ReadPrivateFileLimited(r.paths.AttachmentJournalFile(), MaxJournalBytes)
	if err != nil {
		if isNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, classifyStorageError(err)
	}
	journal, canonical, err := DecodeJournal(data)
	if err != nil {
		return nil, nil, err
	}
	return &journal, canonical, nil
}

// CreateJournal 以 create-if-absent 语义发布 journal。
//
// journal 一旦发布就成为后续 replay 的唯一 intent；此函数绝不覆盖已有文件（包括自己刚发布但
// 尚未确认的那一份）。
func (r *Registry) CreateJournal(journal Journal) error {
	return r.CreateJournalGuarded(journal, nil)
}

// CreateJournalGuarded 只把完整 inode 发布为 intent，fence 失败时 canonical 仍不存在。
func (r *Registry) CreateJournalGuarded(journal Journal, fence func() error) error {
	document, err := EncodeJournal(journal)
	if err != nil {
		return err
	}
	if err := r.ensureWritableLayout(); err != nil {
		return err
	}
	if err := r.createFile(r.paths.AttachmentJournalFile(), document, fence); err != nil {
		// fence 的领域失败（锁丢失、epoch/expected 不符）不是文件 IO 失败，不改写其稳定码。
		var fenceFailure *protocol.Error
		if errors.As(err, &fenceFailure) {
			return fenceFailure
		}
		if errors.Is(err, os.ErrExist) {
			failure := protocolRecoveryFailed("journal-already-exists")
			failure.Details["reasonCode"] = storage.ReasonOf(err)
			return failure
		}
		return protocolStateIOError(err)
	}
	return nil
}

// ConfirmJournal 精确读回已发布 intent，再确认目录 durability；只读到相同正文不代表 barrier 已通过。
// 调用方须持 attachments 及涉及的 session 锁；fence 在重做 barrier 前复核锁与 epoch。
func (r *Registry) ConfirmJournal(journal Journal, fence func() error) error {
	expected, err := EncodeJournal(journal)
	if err != nil {
		return err
	}
	observation, err := r.Observe()
	if err != nil {
		return err
	}
	if observation.Journal == nil || !JournalEqual(observation.JournalBytes, expected) {
		return protocolRecoveryFailed("journal-publication-mismatch")
	}
	return r.confirmBarrier(fence)
}

// confirmEpochPublication 只恢复 rename 后的目录同步错误，不把普通 IO 失败或冲突当成已发布。
func (r *Registry) confirmEpochPublication(target string, expected []byte, fence func() error, publicationErr error) error {
	var durability *storage.DurabilityError
	if !errors.As(publicationErr, &durability) {
		var fenceFailure *protocol.Error
		if errors.As(publicationErr, &fenceFailure) {
			return fenceFailure
		}
		return protocolStateIOError(publicationErr)
	}
	observed, err := storage.ReadPrivateFileLimited(target, MaxEpochBytes)
	if err != nil {
		return protocolStateIOError(err)
	}
	if !bytes.Equal(observed, expected) {
		return protocolRecoveryFailed("epoch-publication-mismatch")
	}
	return r.confirmBarrier(fence)
}

// confirmBarrier 不删除 canonical；仍失败时停在 recovery-required，禁止写 final。
func (r *Registry) confirmBarrier(fence func() error) error {
	if fence != nil {
		if err := fence(); err != nil {
			return err
		}
	}
	if err := r.syncDirectory(r.paths.TransactionsRoot()); err != nil {
		return protocolStateIOError(errors.Join(&storage.DurabilityError{Reason: "DIRECTORY_SYNC_FAILED"}, err))
	}
	return nil
}

// RemoveJournal 删除 journal 并 fsync 目录。
//
// 删除是 final state/binding 全部重读验证之后的收尾动作；文件本来不存在视为成功（replay 可能
// 已经删过它）。
func (r *Registry) RemoveJournal() error {
	present, err := r.layoutReadable()
	if err != nil {
		return err
	}
	if !present {
		return nil
	}
	target := r.paths.AttachmentJournalFile()
	info, err := storage.LstatIfPresent(target)
	if err != nil {
		return classifyStorageError(err)
	}
	if info == nil {
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return protocolRecoveryFailed("journal-not-regular")
	}
	if err := os.Remove(target); err != nil && !isNotExist(err) {
		return protocolStateIOError(err)
	}
	if err := storage.SyncDirectory(filepath.Dir(target)); err != nil {
		return protocolStateIOError(err)
	}
	return nil
}

// Observation 是一次 epoch/journal 组合的快照。
type Observation struct {
	// Epoch 是当前 epoch；文件不存在时为 nil（虚拟 stable epoch 0）。
	Epoch *Epoch
	// Journal 是当前 pending journal；没有时为 nil。
	Journal *Journal
	// JournalBytes 是 journal 的规范化字节，用于“读到的就是计划的那一份”比较。
	JournalBytes []byte
}

// StableValue 返回用于稳定性比较的 epoch 值；fresh registry 视为 0。
func (o Observation) StableValue() int64 {
	if o.Epoch == nil {
		return 0
	}
	return o.Epoch.Epoch
}

// HasPending 判断快照中是否存在 pending transaction。
func (o Observation) HasPending() bool {
	return o.Journal != nil || (o.Epoch != nil && o.Epoch.Phase == PhaseMutating)
}

// Observe 读取一次 epoch/journal 组合。
//
// epoch 缺失但 journal 存在违反写序，直接返回 recovery failure，而不是猜一个 epoch。
func (r *Registry) Observe() (Observation, error) {
	epoch, err := r.ReadEpoch()
	if err != nil {
		return Observation{}, err
	}
	journal, canonical, err := r.ReadJournal()
	if err != nil {
		return Observation{}, err
	}
	if epoch == nil && journal != nil {
		return Observation{}, protocolRecoveryFailed("journal-without-epoch")
	}
	if epoch != nil && epoch.Phase == PhaseStable && journal != nil {
		// stable epoch 与 journal 同时存在说明 journal 删除后 epoch 没有推进（或被人为改写）。
		return Observation{}, protocolRecoveryFailed("stable-epoch-with-journal")
	}
	if epoch != nil && epoch.Phase == PhaseMutating && journal != nil &&
		(epoch.OperationID == nil || *epoch.OperationID != journal.OperationID) {
		return Observation{}, protocolRecoveryFailed("epoch-journal-operation-mismatch")
	}
	return Observation{Epoch: epoch, Journal: journal, JournalBytes: canonical}, nil
}

// ensureWritableLayout 创建并校验 root → transactions 目录链。
func (r *Registry) ensureWritableLayout() error {
	if err := r.paths.EnsureRoot(); err != nil {
		return protocolStateIOError(err)
	}
	if err := storage.EnsurePrivateChildDirectory(r.paths.TransactionsRoot()); err != nil {
		return protocolStateIOError(err)
	}
	return nil
}

// layoutReadable 校验 root → transactions 目录链是否可安全读取。
func (r *Registry) layoutReadable() (bool, error) {
	for _, candidate := range []string{r.paths.Root(), r.paths.TransactionsRoot()} {
		info, err := storage.LstatIfPresent(candidate)
		if err != nil {
			return false, classifyStorageError(err)
		}
		if info == nil {
			return false, nil
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return false, protocolRecoveryFailed("transactions-directory-not-directory")
		}
		if info.Mode().Perm() != privateDirectoryMode {
			return false, protocolRecoveryFailed("transactions-directory-mode")
		}
	}
	return true, nil
}

// JournalEqual 逐字节比较两份 journal 字节。
func JournalEqual(left, right []byte) bool { return bytes.Equal(left, right) }
