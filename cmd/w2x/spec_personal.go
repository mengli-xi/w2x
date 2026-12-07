//go:build personal

package main

import (
	"w2x/internal/cli"
	feedbackcmd "w2x/internal/commands/feedback"
	trafficcmd "w2x/internal/commands/traffic"
	"w2x/internal/diagnostics"
	"w2x/internal/personal/regexstats"
	"w2x/internal/personal/whistlesample"
)

// withFlavorModules 追加 personal 专属的根级命令。
//
// feedback 是真实注册的 leaf，不是隐藏帮助：distribution 产物里它根本不存在（未注册命令、
// usage、exit 2、不落盘）。这里用的 DefaultDeps 在命令执行时才解析 HOME 与预算锁。
func withFlavorModules(s cli.Spec) cli.Spec {
	s.Modules = append(s.Modules, feedbackcmd.Module(feedbackcmd.DefaultDeps()))
	return s
}

// flavorTrafficDeps 是 personal 的 traffic 依赖钩子：接入正则专项统计。
//
// 只替换 `RegexStats` 一个字段：Resolve/Composer/Wait/Observers/Limits 必须保持
// trafficcmd.DefaultDeps 的值，否则 personal 产物会在不相关的路径上偏离 distribution（
// TestFlavorTrafficDepsKeepsProductionWiring 守住这一点）。
//
// 工厂按进程 HOME 解析 `go-v1/personal/regex/stats.ndjson`，每次 search/wait 新建一个记录器，
// 命令结束（成功、usage 错误、求值超时、取消）时 flush 一行。写失败被 sink 吞掉，不改变命令输出
// 与退出码；distribution 没有这个钩子，因此不产生任何统计文件。
func flavorTrafficDeps(deps trafficcmd.Deps) trafficcmd.Deps {
	deps.RegexStats = regexstats.DefaultFactory()
	return deps
}

// flavorDiagnostics 在 personal 产物里接入诊断写完后的 Whistle 资源采样钩子。
//
// 复用同一次只读目标解析与读到的 state，在命令输出与诊断事件写完之后按 10 分钟节流采一次
// Whistle 进程树资源到 `go-v1/personal/whistle/samples.ndjson`；失败一律吞掉。
func flavorDiagnostics() cli.CommandDiagnostics {
	return diagnostics.DefaultWithAfterAppend(whistlesample.DefaultHook())
}
