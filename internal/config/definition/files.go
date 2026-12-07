package definition

import (
	"errors"
	"io"
	"io/fs"
	"os"

	"w2x/internal/config"
	"w2x/internal/protocol"
)

// ErrInputFileTooLarge 表示文件超过调用方给出的字节上限。
//
// 它是唯一需要与“不可读/非 regular file”区分开的情形：超限属于 domain limit（映射成
// RULE_LIMIT_EXCEEDED / VALUE_LIMIT_EXCEEDED），不可读属于 CLI_ARGUMENT_INVALID。
var ErrInputFileTooLarge = config.ErrInputFileTooLarge

// InputFiles 是 `rules apply <json-file>` 与 `values --file` 的有界读取端口。
//
// 只允许普通文件：符号链接、目录、FIFO 都拒绝，避免“读到的内容”取决于路径之外的时序；上限在读取
// 之前就能从 lstat 判断，也在读取过程中再兜一次，防止文件在 stat 之后被写大。
type InputFiles interface {
	// Read 读取 path 的全部内容；超过 maximum 字节返回 ErrInputFileTooLarge。
	Read(path string, maximum int) ([]byte, error)
}

// OSFiles 是 InputFiles 的生产实现。
type OSFiles struct{}

// Read 见 InputFiles。
func (OSFiles) Read(path string, maximum int) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fileUnreadableError("file", unreadableReason(err))
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fileUnreadableError("file", "not-regular-file")
	}
	if info.Size() > int64(maximum) {
		return nil, ErrInputFileTooLarge
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fileUnreadableError("file", unreadableReason(err))
	}
	defer func() { _ = file.Close() }()
	// 多读一个字节：stat 之后文件可能被写大，多读的那一个字节就是“确实超限”的证据。
	data, err := io.ReadAll(io.LimitReader(file, int64(maximum)+1))
	if err != nil {
		return nil, fileUnreadableError("file", "read-failed")
	}
	if len(data) > maximum {
		return nil, ErrInputFileTooLarge
	}
	return data, nil
}

// unreadableReason 把打开失败折算成稳定 reason。
//
// 只区分“不存在/权限/其他”，不回显路径：错误 details 出现在 stdout 的 envelope 里，不应该把用户
// 本地目录结构带出去。
func unreadableReason(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "not-found"
	case errors.Is(err, fs.ErrPermission):
		return "permission-denied"
	default:
		return "read-failed"
	}
}

// mapFileError 把文件读取错误折算成公开的 usage/limit 错误。
//
// limit 是命中的 domain 上限（applyFileBytes / valueBytes），code 是该 domain 的 limit 错误码。
func mapFileError(err error, code, limit string, maximum int) error {
	if errors.Is(err, ErrInputFileTooLarge) {
		return fileTooLargeError(code, limit, maximum)
	}
	var typed *protocol.Error
	if errors.As(err, &typed) {
		return typed
	}
	return protocol.Wrap(err, protocol.CategoryUsage, protocol.CodeArgumentInvalid,
		"Input file could not be read", nil)
}
