//go:build personal

package feedback

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"w2x/internal/protocol"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// Options 是 Store 的构造参数。
type Options struct {
	// Home 是注入的用户 HOME；必须是非根绝对路径。
	Home string
	// Clock 默认系统时钟，只决定记录里的 createdAt。
	Clock Clock
	// NewID 默认生成随机 UUID v4；测试可注入确定性序列。
	NewID func() (string, error)
	// Locker 默认用 Home 构造真实锁；测试可注入带假进程身份的实例。
	Locker *lock.Locker
	// WriteFile 默认使用 storage.AtomicWritePrivateFileGuarded；仅用于测试写入失败路径。
	WriteFile func(target string, data []byte, fence func() error) error
	// MaxStoreBytes 覆盖累计预算；0 表示默认 16 MiB，只供测试收敛预算。
	MaxStoreBytes int
}

// Store 是 personal feedback 的本地存储。
//
// 它只负责“校验后的输入 → 一个新文件 + 回执”；不做列表、导出、清空或删除，也不读取已有反馈的
// 内容（预算只按文件字节数累计）。所有读写都限定在 storage.Paths.PersonalFeedbackDir()。
type Store struct {
	// submitMu 串行化同一进程内的提交。
	//
	// 跨进程/跨 Store 的竞争由 lock 的通用排队闸门与 feedback-budget 锁处理；同一个 Store 的多个
	// goroutine 没必要各自打开闸门、反复 flock。本地排队只是减少无谓的系统调用，不替代闸门或预算锁。
	submitMu      sync.Mutex
	paths         storage.Paths
	locker        *lock.Locker
	clock         Clock
	newID         func() (string, error)
	writeFile     func(target string, data []byte, fence func() error) error
	maxStoreBytes int
}

// Receipt 是提交成功后的回执。
//
// Stored 为 true 只证明文件已在本地落盘，不证明问题根因已验证；Path 是实际绝对路径。
type Receipt struct {
	FeedbackID string `json:"feedbackId"`
	Stored     bool   `json:"stored"`
	Path       string `json:"path"`
}

// New 构造 Store。
//
// 只做路径校验与依赖装配：不创建任何目录、不获取锁、不读 feedback 目录。目录与锁在 Submit 里按
// “先拿预算锁、再建目录、再判定预算、最后写入”的顺序处理。
func New(options Options) (*Store, error) {
	paths, err := storage.NewPaths(options.Home)
	if err != nil {
		return nil, err
	}
	clock := options.Clock
	if clock == nil {
		clock = systemClock{}
	}
	newID := options.NewID
	if newID == nil {
		newID = newUUIDv4
	}
	writeFile := options.WriteFile
	if writeFile == nil {
		writeFile = storage.AtomicWritePrivateFileGuarded
	}
	locker := options.Locker
	if locker == nil {
		// 生产路径使用真实进程身份：拿不到 birth token 时 Acquire 会拒绝发布 owner，Submit 折算成
		// FEEDBACK_WRITE_FAILED，而不是在没有互斥的情况下写预算。
		locker, err = lock.New(lock.Options{Paths: paths})
		if err != nil {
			return nil, err
		}
	}
	maxStoreBytes := options.MaxStoreBytes
	if maxStoreBytes <= 0 {
		maxStoreBytes = MaxStoreBytes
	}
	return &Store{
		paths:         paths,
		locker:        locker,
		clock:         clock,
		newID:         newID,
		writeFile:     writeFile,
		maxStoreBytes: maxStoreBytes,
	}, nil
}

// Submit 保存一条已校验的 feedback，并返回真实回执。
//
// 预算检查与写入在同一把 feedback-budget 锁下完成：累计字节数是全局事实，只有“读占用 → 判定 →
// 写文件”串行化，两个并发提交才不会一起越过上限。任何失败都不返回回执，也不会声称已保存。
func (s *Store) Submit(ctx context.Context, input Input) (Receipt, []protocol.Warning, error) {
	s.submitMu.Lock()
	defer s.submitMu.Unlock()

	feedbackID, err := s.newID()
	if err != nil || !storage.IsUUIDv4(feedbackID) {
		return Receipt{}, nil, writeFailure("ID_UNAVAILABLE", nil)
	}
	version, flavor := buildInfoMeta()
	entry := NewEntry(input, Meta{
		FeedbackID: feedbackID,
		Version:    version,
		Flavor:     flavor,
		CreatedAt:  s.clock.Now().UTC().Format(createdAtLayout),
	})
	record, err := entry.Marshal()
	if err != nil {
		return Receipt{}, nil, writeFailure("ENCODE_FAILED", nil)
	}

	// 排队与有界等待都交给通用锁实现：Acquire 先拿该资源的跨进程闸门再竞争 canonical 锁，闸门
	// 一直持有到 Release，因此下一个进程只会在本次提交完全收尾后进入，不会看到本进程的 pending
	// artifact。feedback 不再维护自己的闸门与 30 秒预算：通用预算（默认 10 秒）足够覆盖“旧版本
	// 进程占着预算锁”的窗口，正常路径是毫秒级；把两套预算并成一套也让 Agent 只需要记住一个默认值。
	handle, lockErr := s.acquire(ctx, feedbackID)
	if lockErr != nil {
		return Receipt{}, nil, lockErr
	}
	if err := s.ensureDirectory(); err != nil {
		return Receipt{}, nil, s.releaseAfterError(handle, writeFailure(storage.ReasonOf(err), nil))
	}
	used, err := s.usedBytes()
	if err != nil {
		return Receipt{}, nil, s.releaseAfterError(handle, writeFailure(storage.ReasonOf(err), nil))
	}
	// 先按“已用 + 本次”判断，避免两个大文件相加时溢出 int；恰好达到上限仍允许写入。
	if used > s.maxStoreBytes || len(record) > s.maxStoreBytes-used {
		return Receipt{}, nil, s.releaseAfterError(handle, storeFull(used, s.maxStoreBytes))
	}

	directory := s.paths.PersonalFeedbackDir()
	target := filepath.Join(directory, feedbackID+".json")
	// fence 让“锁在 rename 之前被回收”变成一次可见失败：预算判定与最终发布都必须在同一把锁
	// 的持有期内完成，否则另一并发提交可能在判定之后、写入之前吃掉剩余预算。
	writeErr := s.writeFile(target, record, func() error { return s.locker.AssertOwned(handle) })
	release := s.locker.Release(handle)
	if writeErr != nil {
		return Receipt{}, nil, writeFailureFromError(writeErr, releaseDetails(release))
	}
	var warnings []protocol.Warning
	if !release.Released {
		warnings = append(warnings, releaseWarning(release))
	}
	return Receipt{FeedbackID: feedbackID, Stored: true, Path: target}, warnings, nil
}

// acquire 取得预算锁。
//
// 排队与有界等待由 lock 实现：AcquireContext 用本次 Submit 的 ctx 作为取消源，先拿
// feedback-budget 资源的排队闸门，再在通用预算内重试 canonical 锁，超时报 SESSION_LOCKED 并带
// waitedMs。只有这个 busy 会折算成 FEEDBACK_WRITE_FAILED/LOCK_BUSY；身份不可用、闸门文件 IO
// 失败等其它错误折算成 LOCK_UNAVAILABLE，用重试掩盖它们只会让 Agent 看不到真正原因。ctx 取消直接
// 上浮取消错误，由 CLI 映射成 CLI_COMMAND_CANCELLED。
func (s *Store) acquire(ctx context.Context, operationID string) (*lock.Handle, error) {
	handle, err := s.locker.AcquireContext(ctx,
		storage.FeedbackBudgetLockResource(), lock.OperationFeedbackSubmit, operationID)
	if err == nil {
		return handle, nil
	}
	classified := protocol.FromError(err)
	if classified.Code == protocol.CodeCancelled {
		return nil, classified
	}
	reason := "LOCK_UNAVAILABLE"
	switch {
	case classified.Code == lock.CodeLocked:
		reason = "LOCK_BUSY"
	case classified.Code == lock.CodeStateIOFailed:
		// 目录不可写/不可读这类失败与“锁被占用”无关：顶层 reason 保留稳定的 IO 原因（例如 EACCES），
		// 免得 Agent 把权限问题当成竞争问题去重试。
		if ioReason, ok := classified.Details["reasonCode"].(string); ok && ioReason != "" {
			reason = ioReason
		}
	}
	extra := protocol.Object{"lockCode": classified.Code}
	if value, ok := classified.Details["reasonCode"]; ok {
		extra["lockReason"] = value
	}
	// 等满预算的 busy 要带等待时长：Agent 据此判断是“别的进程正在提交”还是“旧版本进程占着锁”。
	if value, ok := classified.Details["waitedMs"]; ok {
		extra["waitedMs"] = value
	}
	return nil, writeFailure(reason, extra)
}

// ensureDirectory 创建并校验 go-v1/personal/feedback 的整个 owned 目录链。
//
// 每一级都要求是真实目录且权限收敛为 0700；符号链接或类型不符立即失败，绝不沿链接写入。
func (s *Store) ensureDirectory() error {
	if err := s.paths.EnsureRoot(); err != nil {
		return err
	}
	if err := storage.EnsurePrivateChildDirectory(s.paths.PersonalRoot()); err != nil {
		return err
	}
	return storage.EnsurePrivateChildDirectory(s.paths.PersonalFeedbackDir())
}

// usedBytes 统计 feedback 目录内普通文件的累计字节数。
//
// 只统计普通文件，符号链接/子目录不跟随也不删除；临时文件残留也计入预算，避免被当作“免费空间”。
// 目录里的内容不解析，因此预算检查不需要读任何反馈正文。
func (s *Store) usedBytes() (int, error) {
	entries, err := os.ReadDir(s.paths.PersonalFeedbackDir())
	if err != nil {
		return 0, err
	}
	total := 0
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return 0, err
		}
		if info.Mode().IsRegular() {
			total += int(info.Size())
		}
	}
	return total, nil
}

// releaseAfterError 释放锁，并把释放失败的原因附到主错误 details。
//
// 主错误已经决定命令失败；这里不能因为释放也失败就换成另一个错误，否则 Agent 会看不到真正的
// 失败原因。附带的 reasonCode 只用于诊断，不含路径或内容。
func (s *Store) releaseAfterError(handle *lock.Handle, primary *protocol.Error) *protocol.Error {
	result := s.locker.Release(handle)
	if result.Released {
		return primary
	}
	primary.Details["lockReleaseReason"] = string(result.Reason)
	if result.Quarantine != "" {
		primary.Details["lockQuarantine"] = result.Quarantine
	}
	return primary
}

// releaseDetails 把释放失败折成 details，供写入失败时一并报告。
func releaseDetails(result lock.ReleaseResult) protocol.Object {
	if result.Released {
		return nil
	}
	details := protocol.Object{"lockReleaseReason": string(result.Reason)}
	if result.Quarantine != "" {
		details["lockQuarantine"] = result.Quarantine
	}
	return details
}

// releaseWarning 把“文件已保存、但锁释放未确认”转成非致命诊断。
func releaseWarning(result lock.ReleaseResult) protocol.Warning {
	details := protocol.Object{"reasonCode": string(result.Reason)}
	if result.Quarantine != "" {
		details["quarantine"] = result.Quarantine
	}
	return protocol.Warning{
		Code:    CodeLockReleaseFailed,
		Message: "Feedback was stored, but the budget lock could not be released cleanly",
		Details: details,
	}
}

// storeFull 构造预算已满错误。
func storeFull(used, limit int) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeStoreFull,
		"Feedback store is full; existing feedback was kept",
		protocol.Object{"usedBytes": used, "limitBytes": limit})
}

// writeFailure 构造写入失败错误。
//
// reason 只放稳定原因码（storage.ReasonOf 的结果、“LOCK_UNAVAILABLE”这类固定值），extra 只允许
// 放锁错误码等安全上下文；不包含目标路径、文件内容或底层错误文本。
func writeFailure(reason string, extra protocol.Object) *protocol.Error {
	details := protocol.Object{"reason": reason}
	for key, value := range extra {
		details[key] = value
	}
	return protocol.NewError(protocol.CategoryOperational, CodeWriteFailed,
		"Feedback could not be stored", details)
}

// writeFailureFromError 把写入错误折算成稳定 reason。
//
// 原子写的 fence 失败会返回 protocol 错误（锁已丢失），这不是普通 IO 错误；直接套
// storage.ReasonOf 会把它误报成 IO_FAILED，丢掉“预算锁不再属于本次提交”这一关键原因。
func writeFailureFromError(err error, extra protocol.Object) *protocol.Error {
	var classified *protocol.Error
	if errors.As(err, &classified) {
		details := protocol.Object{}
		for key, value := range extra {
			details[key] = value
		}
		details["lockCode"] = classified.Code
		if reason, ok := classified.Details["reasonCode"]; ok {
			details["lockReason"] = reason
		}
		return writeFailure("LOCK_LOST", details)
	}
	return writeFailure(storage.ReasonOf(err), extra)
}
