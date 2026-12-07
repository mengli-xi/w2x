package install

import (
	"os"
	"path/filepath"
)

// Files 是解析与安装实际用到的文件系统操作。
//
// 只暴露这些操作，测试可以用内存实现替换，从而在不触碰真实磁盘的前提下覆盖失败与并发分支。
// 它不提供删除目录树之外的变更手段：安装状态只由 Rename 一次性发布。
type Files interface {
	// ReadFile 读取普通文件内容；文件不存在时返回的错误必须能被 errors.Is(err, fs.ErrNotExist) 识别。
	ReadFile(path string) ([]byte, error)
	// WriteFile 以 0644 权限覆盖写入文件，父目录必须已存在。
	WriteFile(path string, data []byte) error
	// IsDir 报告 path 是否是目录；不存在或不可读都返回 false。
	IsDir(path string) bool
	// IsExecutable 报告 path 是否是存在且带可执行位的文件。
	IsExecutable(path string) bool
	// RealPath 返回解析全部符号链接后的绝对路径。
	RealPath(path string) (string, error)
	// MkdirAll 递归创建私有运行时目录（0700），已存在时不报错。
	MkdirAll(path string) error
	// MkdirTemp 在 dir 下创建唯一临时目录并返回其路径。
	MkdirTemp(dir, pattern string) (string, error)
	// RemoveAll 删除 path 及其内容，不存在时不报错。
	RemoveAll(path string) error
	// Rename 原子移动目录；目标已存在且非空时必须失败，不能静默覆盖。
	Rename(from, to string) error
}

// OSFiles 是 Files 的真实实现。
type OSFiles struct{}

func (OSFiles) ReadFile(path string) ([]byte, error) { return os.ReadFile(path) }

func (OSFiles) WriteFile(path string, data []byte) error { return os.WriteFile(path, data, 0o644) }

func (OSFiles) IsDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func (OSFiles) IsExecutable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

func (OSFiles) RealPath(path string) (string, error) { return filepath.EvalSymlinks(path) }

// MkdirAll 也负责全新 setup 首次创建的 .w2x，不能留下会被状态 reader 拒绝的 0755 根。
func (OSFiles) MkdirAll(path string) error { return os.MkdirAll(path, 0o700) }

func (OSFiles) MkdirTemp(dir, pattern string) (string, error) { return os.MkdirTemp(dir, pattern) }

func (OSFiles) RemoveAll(path string) error { return os.RemoveAll(path) }

func (OSFiles) Rename(from, to string) error { return os.Rename(from, to) }
