//go:build !personal

package main

import (
	"w2x/internal/cli"
	trafficcmd "w2x/internal/commands/traffic"
	"w2x/internal/diagnostics"
)

// withFlavorModules 在 distribution 产物里不追加任何命令：personal 命令根本不会被链接进来。
func withFlavorModules(s cli.Spec) cli.Spec { return s }

// flavorTrafficDeps 在 distribution 产物里原样返回 traffic 依赖。
//
// distribution 不编入正则专项统计，因此不能替换 search/wait 的过滤执行入口；这里必须原样返回，
// 不能在内部副本上补默认值——traffic.Modules 立刻使用返回值装配命令，任何字段丢失都会让
// search/wait 变成 nil 依赖的 internal 错误。
func flavorTrafficDeps(deps trafficcmd.Deps) trafficcmd.Deps { return deps }

// flavorDiagnostics 在 distribution 产物里只启用公共 Session 诊断日志，不附带 personal 采样钩子。
func flavorDiagnostics() cli.CommandDiagnostics { return diagnostics.Default() }
