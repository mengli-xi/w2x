package diagnostics

import (
	"errors"
	"os"
	"path/filepath"

	"w2x/internal/storage"
)

const (
	// EventBytes 是单条事件的上限：4 KiB。
	//
	// 正常事件不到 300 字节；上限只用来拒绝“有人把正文塞进事件”这种装配错误。
	EventBytes = 4 * 1024
	// EventsFileBytes 是单文件上限：3 MiB。轮转保留上一份，因此每个 Session 最多约 6 MiB。
	EventsFileBytes = 3 * 1024 * 1024

	// EventsFileName 是当前诊断文件名。
	EventsFileName = "events.ndjson"
	// PreviousEventsFileName 是轮转后保留的上一份文件名。
	PreviousEventsFileName = "events.1.ndjson"
)

// Sink 是诊断事件的追加端口。
//
// Append 返回 false 表示这次没有写入：调用方必须把它当成“这条诊断丢了”，不能改变命令输出与
// 退出码，也不能写第二条错误输出。实现必须自己吞掉所有 I/O 与 schema 失败。
type Sink interface {
	Append(sessionID string, event Event) bool
}

// FileLog 是把事件追加到 `<sessions>/<uuid>/diagnostics/events.ndjson` 的实现。
//
// 它不创建 Session 目录（那不是诊断的职责），只保证诊断子目录存在、文件权限正确、单次追加一行；
// 并发写者靠 O_APPEND 的单次 write 保证不交错半行。跨进程同时触发轮转时允许丢失其中一行——诊断
// 不值得为它引入第二把 Session 锁。
type FileLog struct {
	paths storage.Paths
	// fileBytes 覆盖单文件上限，只用于测试小文件轮转；0 表示 EventsFileBytes。
	//
	// 生产上不存在第二个取值：上限是格式契约的一部分，不能由调用方决定。
	fileBytes int
}

// NewFileLog 构造文件 sink。
func NewFileLog(paths storage.Paths) *FileLog { return &FileLog{paths: paths} }

// maxBytes 返回本次使用的单文件上限。
func (l *FileLog) maxBytes() int {
	if l.fileBytes > 0 {
		return l.fileBytes
	}
	return EventsFileBytes
}

// Append 见 Sink。
//
// 步骤固定：校验事件与单条上限 → 确认 Session 目录仍是真实目录 → 创建/校验 0700 诊断目录 →
// 按需轮转 → 一次追加一行。任何一步失败都只返回 false，不留下半行。
func (l *FileLog) Append(sessionID string, event Event) bool {
	if l == nil || l.paths.Root() == "" {
		return false
	}
	line, err := event.Encode()
	if err != nil || len(line) > EventBytes {
		return false
	}
	sessionDirectory, err := l.paths.SessionDirectory(sessionID)
	if err != nil {
		return false
	}
	// 诊断只能写进已存在的 Session：这里不创建 Session 目录，也不重建被 kill 删掉的内容。
	if _, err := storage.AssertDirectory(sessionDirectory, "SESSION_DIRECTORY_MISSING"); err != nil {
		return false
	}
	directory, err := l.paths.SessionDiagnosticsDirectory(sessionID)
	if err != nil {
		return false
	}
	if err := storage.EnsurePrivateChildDirectory(directory); err != nil {
		return false
	}
	current := filepath.Join(directory, EventsFileName)
	previous := filepath.Join(directory, PreviousEventsFileName)
	info, err := storage.LstatIfPresent(current)
	if err != nil {
		return false
	}
	if info != nil && info.Size()+int64(len(line)) > int64(l.maxBytes()) {
		// 加上本行会超出上限：先把当前文件退休。轮转失败就丢弃这条诊断，不写一个超限文件。
		if !rotate(current, previous, directory, info, l.maxBytes()) {
			return false
		}
	}
	return appendLine(current, line, l.maxBytes())
}

// rotate 把 current 退休为 previous。
//
// current 已超上限时整份删除（保留原 previous）：一个写不进新行的大文件如果只是改名，下一次追加会
// 再触发一次轮转，把真正有界的历史挤掉。previous 只在确认是非符号链接普通文件后才删除，否则放弃
// 这次轮转——不能让一个被替换的 previous 变成任意文件删除授权。
func rotate(current, previous, directory string, currentInfo os.FileInfo, limit int) bool {
	if currentInfo.Mode()&os.ModeSymlink != 0 || !currentInfo.Mode().IsRegular() {
		return false
	}
	if currentInfo.Size() > int64(limit) {
		return removeRegular(current) == nil
	}
	if err := removeRegular(previous); err != nil {
		return false
	}
	if err := os.Rename(current, previous); err != nil {
		return false
	}
	// 目录项落盘是尽力而为：诊断丢一次不等于命令失败，但能持久化就更接近“事后还能看到”。
	_ = storage.SyncDirectory(directory)
	return true
}

// removeRegular 删除一个存在的普通文件；不存在视为成功，符号链接/非普通文件视为失败。
func removeRegular(target string) error {
	info, err := storage.LstatIfPresent(target)
	if err != nil {
		return err
	}
	if info == nil {
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return errors.New("diagnostics: unsafe log entry")
	}
	return os.Remove(target)
}

// appendLine 用一次 O_APPEND write 追加整行。
//
// 打开前 lstat 挡符号链接与超限文件；打开后用 os.SameFile 复核 fd 仍是同一个普通文件，避免统计与
// 打开之间被换成别的东西（包括“新建到链接目标里”）。任何失败都返回 false，由调用方丢弃诊断。
func appendLine(target string, line []byte, limit int) bool {
	before, err := storage.LstatIfPresent(target)
	if err != nil {
		return false
	}
	if before != nil {
		if before.Mode()&os.ModeSymlink != 0 || !before.Mode().IsRegular() {
			return false
		}
		if before.Size()+int64(len(line)) > int64(limit) {
			return false
		}
	}
	file, err := storage.OpenPrivateAppendFile(target)
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() {
		return false
	}
	if before != nil && !os.SameFile(before, opened) {
		return false
	}
	if opened.Size()+int64(len(line)) > int64(limit) {
		return false
	}
	written, err := file.Write(line)
	return err == nil && written == len(line)
}
