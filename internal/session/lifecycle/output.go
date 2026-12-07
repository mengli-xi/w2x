package lifecycle

import (
	"w2x/internal/session"
	"w2x/internal/session/status"
)

// Data 是 `session start/stop` 的公开成功 data（与 `session new` 同形）。
type Data = status.Data

// Project 把 start/stop 结果投影成公开 data。
//
// running 使用本次探测的 health 事实（ensure-running 的 probe 或刚完成的 preflight），stopped 固定
// not-probed；previousLifecycle 让 Agent 区分“本来就 stopped”和“本次从 running 停下来的”。
func Project(result Result) Data {
	var item status.Item
	switch state := result.State.(type) {
	case *session.RunningState:
		health := status.HealthyRunning(
			state.CurrentRun.Proxy.ObservedAt,
			state.CurrentRun.WhistleVersion,
			state.CurrentRun.Proxy.BindHost,
			state.CurrentRun.Proxy.Port,
			state.CurrentRun.Proxy.LanURLs,
		)
		if result.Health != nil {
			health = status.HealthyRunning(
				result.Health.ObservedAt,
				result.Health.Version,
				result.Health.BindHost,
				result.Health.Port,
				result.Health.LanURLs,
			)
		}
		item = status.FromRunning(state, result.StatePath, health, result.Warnings, status.RunningHints())
	case *session.StoppedState:
		item = status.FromStopped(state, result.StatePath, result.Warnings, status.StoppedHints(state.ID))
	}
	return status.Data{
		Changed:           result.Changed,
		Recovered:         result.Recovered,
		PreviousLifecycle: status.Previous(result.PreviousLifecycle),
		Session:           item,
	}
}

// RenderText 用同一份公开 DTO 渲染 text 输出。
func RenderText(data Data) string { return status.Render(data) }
