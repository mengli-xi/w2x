package install

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
)

// memFiles 是 Files 的内存实现，用来在单元测试里构造安装布局、注入失败，不需要真实磁盘。
//
// 它刻意模拟几个关键语义：Rename 到已存在的目录一定失败（因此并发冲突走校验已存在目标的分支），
// RealPath 只能解析仍在内存树里的路径（对应真实世界里入口文件缺失的失败）。
type memFiles struct {
	files map[string]string
	dirs  map[string]bool
	execs map[string]bool
	real  map[string]string

	// writeErr 让下一次 WriteFile 失败，用于覆盖 prepare 阶段。
	writeErr error
	// renameErr 强制 Rename 失败；beforeRename 在失败前执行，用来模拟并发的另一个 setup。
	renameErr    error
	beforeRename func(from, to string)

	tempSeq int
	removed []string
	calls   []Command
}

func newMemFiles() *memFiles {
	return &memFiles{
		files: map[string]string{},
		dirs:  map[string]bool{"/": true},
		execs: map[string]bool{},
		real:  map[string]string{},
	}
}

func (m *memFiles) addDir(path string) {
	for p := filepath.Clean(path); p != "/" && p != "."; p = filepath.Dir(p) {
		m.dirs[p] = true
	}
}

func (m *memFiles) addFile(path, content string) {
	path = filepath.Clean(path)
	m.addDir(filepath.Dir(path))
	m.files[path] = content
}

func (m *memFiles) addExecutable(path string) {
	path = filepath.Clean(path)
	m.addDir(filepath.Dir(path))
	m.files[path] = "#!/bin/sh\n"
	m.execs[path] = true
}

// addWhistle 在 root 下写入一份可通过校验的 whistle 安装布局（含 starting 与入口文件）。
func (m *memFiles) addWhistle(root, version, starting string) {
	m.addFile(filepath.Join(root, "package.json"), fmt.Sprintf(
		`{"name":"whistle","version":%q,"bin":{"w2":"bin/whistle.js","wproxy":"bin/whistle.js"},"engines":{"node":">= 8.8"}}`,
		version))
	m.addExecutable(filepath.Join(root, "bin", "whistle.js"))
	m.addFile(filepath.Join(root, "index.js"), "module.exports = {};\n")
	m.addFile(filepath.Join(root, "node_modules", "starting", "package.json"),
		fmt.Sprintf(`{"name":"starting","version":%q}`, starting))
}

func (m *memFiles) ReadFile(path string) ([]byte, error) {
	content, ok := m.files[filepath.Clean(path)]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return []byte(content), nil
}

func (m *memFiles) WriteFile(path string, data []byte) error {
	if m.writeErr != nil {
		err := m.writeErr
		m.writeErr = nil
		return err
	}
	m.addFile(path, string(data))
	return nil
}

func (m *memFiles) IsDir(path string) bool { return m.dirs[filepath.Clean(path)] }

func (m *memFiles) IsExecutable(path string) bool { return m.execs[filepath.Clean(path)] }

func (m *memFiles) RealPath(path string) (string, error) {
	clean := filepath.Clean(path)
	if target, ok := m.real[clean]; ok {
		return target, nil
	}
	if _, ok := m.files[clean]; ok {
		return clean, nil
	}
	if m.dirs[clean] {
		return clean, nil
	}
	return "", fs.ErrNotExist
}

func (m *memFiles) MkdirAll(path string) error {
	m.addDir(path)
	return nil
}

func (m *memFiles) MkdirTemp(dir, pattern string) (string, error) {
	if !m.IsDir(dir) {
		return "", fs.ErrNotExist
	}
	m.tempSeq++
	path := filepath.Join(dir, fmt.Sprintf("%s%d", pattern, m.tempSeq))
	m.dirs[path] = true
	return path, nil
}

func (m *memFiles) RemoveAll(path string) error {
	clean := filepath.Clean(path)
	m.removed = append(m.removed, clean)
	for p := range m.files {
		if p == clean || strings.HasPrefix(p, clean+"/") {
			delete(m.files, p)
			delete(m.execs, p)
		}
	}
	for p := range m.dirs {
		if p == clean || strings.HasPrefix(p, clean+"/") {
			delete(m.dirs, p)
		}
	}
	return nil
}

func (m *memFiles) Rename(from, to string) error {
	from, to = filepath.Clean(from), filepath.Clean(to)
	if m.beforeRename != nil {
		m.beforeRename(from, to)
	}
	if m.renameErr != nil || m.dirs[to] || m.IsDir(to) {
		return fmt.Errorf("rename %s: %w", from, fs.ErrExist)
	}
	if !m.IsDir(from) {
		return fs.ErrNotExist
	}
	for p, content := range m.files {
		if p == from || strings.HasPrefix(p, from+"/") {
			delete(m.files, p)
			m.files[to+strings.TrimPrefix(p, from)] = content
		}
	}
	for p := range m.execs {
		if p == from || strings.HasPrefix(p, from+"/") {
			delete(m.execs, p)
			m.execs[to+strings.TrimPrefix(p, from)] = true
		}
	}
	for p := range m.dirs {
		if p == from || strings.HasPrefix(p, from+"/") {
			delete(m.dirs, p)
			m.dirs[to+strings.TrimPrefix(p, from)] = true
		}
	}
	m.addDir(filepath.Dir(to))
	return nil
}

// leftoverTemps 报告 parent 下以 pattern 开头的残留临时目录，用于断言失败路径的清理。
func (m *memFiles) leftoverTemps(parent, prefix string) []string {
	var leftovers []string
	for p := range m.dirs {
		if filepath.Dir(p) == parent && strings.HasPrefix(filepath.Base(p), prefix) {
			leftovers = append(leftovers, p)
		}
	}
	return leftovers
}

// runnerFunc 让测试用函数实现 Runner，并记录收到的命令。
type runnerFunc func(ctx context.Context, cmd Command) (Result, error)

func (f runnerFunc) Run(ctx context.Context, cmd Command) (Result, error) { return f(ctx, cmd) }

// testDeps 构造只依赖内存实现的 Deps：home、环境变量、平台都显式给出，不读真实环境。
func testDeps(files *memFiles, env map[string]string, runner Runner) Deps {
	return Deps{
		Home: "/home/u",
		LookupEnv: func(key string) (string, bool) {
			value, ok := env[key]
			return value, ok
		},
		Platform: "darwin",
		Files:    files,
		Runner:   runner,
	}
}

// nodeRunner 回答 node --version，其余子进程调用一律失败：单元测试不允许真的跑 npm。
func nodeRunner(version string, calls *[]Command) runnerFunc {
	return func(_ context.Context, cmd Command) (Result, error) {
		if calls != nil {
			*calls = append(*calls, cmd)
		}
		if filepath.Base(cmd.Path) != "node" || len(cmd.Args) != 1 || cmd.Args[0] != "--version" {
			return Result{}, fmt.Errorf("unexpected command: %s %v", cmd.Path, cmd.Args)
		}
		return Result{ExitCode: 0, Stdout: []byte(version + "\n")}, nil
	}
}
