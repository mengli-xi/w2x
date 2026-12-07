package create

import (
	"w2x/internal/protocol"
	"w2x/internal/session/status"
)

// 公开 DTO 的类型别名都指向 internal/session/status。
//
// `session new/start/stop` 必须返回同一个 `SessionStatusItem` 形状：如果这里复制一份结构体，
// 三个命令的字段顺序或 null 表示迟早会分叉。别名让调用方仍然写 create.Data，但真实定义只有一份。
type (
	// Data 是 `session new` 的成功 data（changed/recovered/previousLifecycle/session）。
	Data = status.Data
	// StatusItem 是 Session 的状态投影。
	StatusItem = status.Item
	// StatusHeader 是不可变身份与 lifecycle。
	StatusHeader = status.Header
	// RunningDurable 是 running 状态的 durable 投影。
	RunningDurable = status.RunningDurable
	// PublicAttachments 是 attachment 投影。
	PublicAttachments = status.Attachments
	// PublicWorkspace 是一个 workspace 绑定的公开字段。
	PublicWorkspace = status.Workspace
	// PublicRunSnapshot 是已验证的运行快照。
	PublicRunSnapshot = status.RunSnapshot
	// RunningHealth 是 running 状态的健康投影。
	RunningHealth = status.RunningHealth
)

// Project 把创建结果投影成公开 data。
func Project(result Result) Data {
	run := result.State.CurrentRun
	item := status.FromRunning(
		result.State,
		result.StatePath,
		status.HealthyRunning(run.Proxy.ObservedAt, run.WhistleVersion, run.Proxy.BindHost, run.Proxy.Port, run.Proxy.LanURLs),
		result.Warnings,
		nil,
	)
	item.Hints = Hints(Data{})
	return Data{
		Changed:           result.Changed,
		Recovered:         result.Recovered,
		PreviousLifecycle: status.Previous(result.PreviousLifecycle),
		Session:           item,
	}
}

// Hints 返回成功创建后的建议。
//
// 与 `session start` 共用同一份定义，只包含不含命令的说明：hint 里不能出现尚未注册的命令。
func Hints(Data) []protocol.Hint { return status.RunningHints() }

// RenderText 用同一份公开 DTO 渲染 text 输出。
func RenderText(data Data) string { return status.Render(data) }
