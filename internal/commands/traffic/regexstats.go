package traffic

import (
	"w2x/internal/cli"
	"w2x/internal/protocol"
	"w2x/internal/traffic/filter"
)

// 正则专项统计的命令层端口（ADR 0014、ADR 0020 R39）。
//
// 端口放在 traffic 包而不是 sink 包：命令层只声明“要记什么”，真正的落盘位置、轮转与错误吞掉由
// personal 专属包实现。distribution 产物里 Deps.RegexStats 为 nil，本包不会 import 任何 sink，
// 因此分发构建既不产生统计文件，也不承担 observer 的调用开销。
//
// 统计单位是**一条命令**：只要有过滤表达式就记一行，成功、usage 错误、求值超时与取消都记。
// 记录里不含正则源码、过滤式原文、URL、Session ID 或 traffic ID——这些都可能带凭据或业务字面量
// （ADR 0014），命令层因此只转发 filter 包已经固定的安全分类。

// RegexStatsTerminal 是一条统计记录的命令终态。
//
// OK 为 true 表示命令成功结束（exit 0）；否则 Category/Code 给出框架的稳定分类与错误码，覆盖
// usage 错误、求值超时（FILTER_EVALUATION_TIMEOUT）与取消（CLI_COMMAND_CANCELLED）。
type RegexStatsTerminal struct {
	OK       bool
	Category protocol.Category
	Code     string
}

// RegexStatsRecorder 是单条命令的正则专项统计记录器。
//
// 它同时是 `filter.RegexObserver`：Compile 把每次正则编译尝试交给 ObserveRegexCompile，命令结束时
// 调用一次 Flush。实现必须容忍重复 Flush（只写第一条），并且不得把写入失败变成命令错误——统计是
// 尽力而为的诊断，不能覆盖业务终态。
type RegexStatsRecorder interface {
	filter.RegexObserver
	// Flush 按命令终态写一行记录；只应调用一次，重复调用必须被忽略。
	Flush(terminal RegexStatsTerminal)
}

// RegexStatsFactory 为一次 traffic 命令执行新建记录器。
//
// nil 表示当前构建不做正则专项统计（distribution 的默认值）。工厂在命令开始前、全部 usage 校验
// 之前调用：只有这样才能把 usage 错误也计入分母。返回 nil 表示本次不记录，调用方无需分支。
type RegexStatsFactory func(descriptor protocol.Descriptor) RegexStatsRecorder

// regexStatsSession 是一次命令的正则统计会话，nil 安全。
//
// 命令层拿到的可能是一个 nil（distribution 或工厂返回 nil），因此 observer/finish 都必须在 nil
// 接收者上可用：否则 search/wait 会被迫在每条执行路径上重复判空，漏一处就会在生产构建里 panic。
type regexStatsSession struct {
	recorder RegexStatsRecorder
}

// startRegexStats 为一次命令建立统计会话；工厂为 nil 时返回 nil。
//
// descriptor 传命令的稳定身份（`traffic.search/2` 这类），记录里因此能区分是哪个命令用了正则。
func startRegexStats(factory RegexStatsFactory, descriptor protocol.Descriptor) *regexStatsSession {
	if factory == nil {
		return nil
	}
	recorder := factory(descriptor)
	if recorder == nil {
		return nil
	}
	return &regexStatsSession{recorder: recorder}
}

// observer 返回传给 filter.Compile 的观察点。
//
// 显式返回 nil 而不是把 nil 指针装进接口：装进接口会得到一个非 nil 的 filter.RegexObserver，
// 过滤器会调用到 nil 接收者的方法上。
func (s *regexStatsSession) observer() filter.RegexObserver {
	if s == nil {
		return nil
	}
	return s.recorder
}

// finish 按命令终态写一行；nil 会话什么也不做。
//
// 终态来自框架的命令终态钩子（`cli.Handler.Terminal`），不是命令层的某个返回值：这样
// 准备失败、start 帧写失败、输出失败与正常结束都只有一条收尾路径。
func (s *regexStatsSession) finish(outcome cli.DiagnosticOutcome) {
	if s == nil {
		return
	}
	s.recorder.Flush(regexStatsTerminalOfOutcome(outcome))
}

// regexStatsTerminalOfOutcome 把命令终态投影折算成统计用终态。
//
// 投影来自框架记录的“第一个稳定错误 + 退出码”，因此取消、内部错误与业务错误的分类与输出给 Agent 的
// 完全一致；退出码非 0 却没有任何稳定错误时（stdout 已关闭、start 帧写失败）另记
// `output`/`CLI_OUTPUT_FAILED`，与命令诊断日志对同一情形的归类一致。否则统计里的“超时占比”会和
// Agent 看到的错误码对不上。
func regexStatsTerminalOfOutcome(outcome cli.DiagnosticOutcome) RegexStatsTerminal {
	if outcome.Success {
		return RegexStatsTerminal{OK: true}
	}
	return RegexStatsTerminal{Category: outcome.Category, Code: outcome.Code}
}
