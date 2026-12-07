// Package install 解析当前可用的 Whistle 安装，并把支持矩阵里的固定版本装进 w2x 私有目录。
//
// 它只回答两个问题：当前该用哪个 Whistle（Resolve），以及如何准备一份可信的私有安装（Install）。
// 它不安装 Node、不启动 Whistle、不写全局 npm prefix、不改 PATH，也不管理 Session 生命周期。
// home 目录、环境变量、文件系统与子进程全部经 Deps 注入，因此单元测试不依赖本机 node/npm/Whistle。
package install

import (
	"os"
	"runtime"
)

// Deps 是解析与安装所需的全部外部依赖。
//
// 包内不读取任何隐藏的全局状态：调用方给出 Deps，生产环境用 DefaultDeps()，测试注入内存文件系统与
// 假子进程。缺失字段由 withDefaults 补真实实现，便于测试只覆盖关心的部分。
type Deps struct {
	// Home 是用户 home 目录的绝对路径，用于定位 <home>/.w2x 私有目录和默认 Whistle 数据根。
	Home string
	// LookupEnv 读进程环境，至少用于 PATH 和 WHISTLE_PATH。
	LookupEnv func(string) (string, bool)
	// Platform 是 runtime.GOOS 取值，决定是否执行 argv 允许字符检查（只对 darwin 生效）。
	Platform string
	// Files 是文件系统能力。
	Files Files
	// Runner 执行 node/npm 等子进程。
	Runner Runner
}

// DefaultDeps 返回接真实环境的依赖。
//
// 取不到 home 目录时 Home 留空：此时私有目录解析会失败而不是退回某个猜测的路径。
func DefaultDeps() Deps {
	home, _ := os.UserHomeDir()
	return Deps{
		Home:      home,
		LookupEnv: os.LookupEnv,
		Platform:  runtime.GOOS,
		Files:     OSFiles{},
		Runner:    ExecRunner{},
	}
}

// withDefaults 给缺失字段补上真实实现，返回补齐后的副本。
func (d Deps) withDefaults() Deps {
	def := DefaultDeps()
	if d.LookupEnv == nil {
		d.LookupEnv = def.LookupEnv
	}
	if d.Platform == "" {
		d.Platform = def.Platform
	}
	if d.Files == nil {
		d.Files = def.Files
	}
	if d.Runner == nil {
		d.Runner = def.Runner
	}
	return d
}
