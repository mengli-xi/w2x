package status

import (
	"fmt"
	"strings"

	"w2x/internal/protocol"
)

// 本文件是 `session status`/`session list` 的 text 渲染。
//
// 它与 `session new/start/stop` 共用的 Render(data Data) 分开：那三个命令的文本输出已经发布，
// 追加注解会改变它们的行为；query 的文本块需要把 item 自己的 warnings/hints 紧跟在该 item 之后，
// 并且要能表达 7 个 lifecycle 与全部健康变体。

// RenderItem 渲染一个 `SessionStatusItem`，并把该 item 的注解跟在后面。
func RenderItem(item Item) string {
	return renderDurable(item) + renderAnnotations(item.Warnings, item.Hints)
}

// RenderListItem 渲染 list 的一个条目（正常投影或单条目错误）。
func RenderListItem(item ListItem) string {
	if item.Failure != nil {
		return RenderErrorItem(*item.Failure)
	}
	if item.Status != nil {
		return RenderItem(*item.Status)
	}
	return ""
}

// RenderErrorItem 渲染“这个 Session 自身不可读”的条目。
//
// 它只报身份与稳定错误，不猜 lifecycle/health：读不出 state 时任何生命周期结论都是伪造的。
func RenderErrorItem(item ErrorItem) string {
	var builder strings.Builder
	fmt.Fprintf(&builder, "Session: %s (%s)\n", item.Session.Name, item.Session.ID)
	fmt.Fprintf(&builder, "Unreadable: %s: %s\n", item.Error.Code, item.Error.Message)
	return builder.String() + renderAnnotations(item.Warnings, item.Hints)
}

// renderDurable 按 durable 判别联合渲染对应 lifecycle 的文本块。
func renderDurable(item Item) string {
	switch durable := item.Durable.(type) {
	case RunningDurable:
		return renderRunningHealth(item, durable)
	case StoppedDurable:
		return renderStopped(item, durable)
	case CreatingDurable:
		return renderCreating(item, durable)
	case StartingDurable:
		return renderStarting(item, durable)
	case StoppingDurable:
		return renderStopping(item, durable)
	case KillingDurable:
		return renderKilling(item, durable)
	case RecoveryDurable:
		return renderRecovery(item, durable)
	default:
		return renderHeader(item)
	}
}

// renderRunningHealth 渲染 running Session 与它的健康变体。
func renderRunningHealth(item Item, durable RunningDurable) string {
	var builder strings.Builder
	builder.WriteString(renderHeader(item))
	fmt.Fprintf(&builder, "Health: %s/%s\n", HealthStatus(item.Health), probeScopeOf(item.Health))
	if health, ok := item.Health.(DriftedHealth); ok {
		for _, drift := range health.Drifts {
			fmt.Fprintf(&builder, "Drift: %s\n", driftText(drift))
		}
	}
	if health, ok := item.Health.(IdentityMismatchHealth); ok {
		fmt.Fprintf(&builder, "Identity reason: %s\n", health.Reason)
	}
	fmt.Fprintf(&builder, "Storage: %s\n", durable.Storage)
	fmt.Fprintf(&builder, "Local control: http://127.0.0.1:%d\n", durable.CurrentRun.Port)
	fmt.Fprintf(&builder, "Request cache: %d (%s)\n",
		durable.LaunchIntent.RequestCache.Size, durable.LaunchIntent.RequestCache.Source)
	fmt.Fprintf(&builder, "Plugins: %s (%d requested)\n",
		durable.LaunchIntent.Plugins.Mode, len(durable.LaunchIntent.Plugins.Requested))
	if durable.Recording != nil {
		fmt.Fprintf(&builder, "Recording: %s (%s, %s)\n",
			durable.Recording.RecordName, durable.Recording.RoundID, durable.Recording.Phase)
	}
	fmt.Fprintf(&builder, "State: %s\n", durable.StatePath)
	builder.WriteString("LAN proxy URLs:\n")
	if len(durable.CurrentRun.LanURLs) == 0 {
		builder.WriteString("  (none detected)\n")
	} else {
		for _, url := range durable.CurrentRun.LanURLs {
			fmt.Fprintf(&builder, "  %s\n", url)
		}
	}
	return builder.String()
}

// renderCreating 渲染 initial `session.new` 的进度。
func renderCreating(item Item, durable CreatingDurable) string {
	var builder strings.Builder
	builder.WriteString(renderHeader(item))
	fmt.Fprintf(&builder, "Stage: %s\n", durable.Initialization.Stage)
	if durable.Initialization.Storage != "" {
		fmt.Fprintf(&builder, "Storage: %s\n", durable.Initialization.Storage)
	}
	if candidate := durable.Initialization.Candidate; candidate != nil {
		fmt.Fprintf(&builder, "Planned port: %d\n", candidate.Port)
	}
	fmt.Fprintf(&builder, "State: %s\n", durable.StatePath)
	return builder.String()
}

// renderStarting 渲染 stopped→running 的启动进度。
func renderStarting(item Item, durable StartingDurable) string {
	var builder strings.Builder
	builder.WriteString(renderHeader(item))
	fmt.Fprintf(&builder, "Stage: %s\n", durable.Operation.Stage)
	fmt.Fprintf(&builder, "Storage: %s\n", durable.Storage)
	fmt.Fprintf(&builder, "Planned port: %d\n", durable.Candidate.Port)
	fmt.Fprintf(&builder, "Last run: %s (whistle %s)\n", durable.LastRun.StartedAt, durable.LastRun.WhistleVersion)
	fmt.Fprintf(&builder, "State: %s\n", durable.StatePath)
	return builder.String()
}

// renderStopping 渲染停止检查点进度。
func renderStopping(item Item, durable StoppingDurable) string {
	var builder strings.Builder
	builder.WriteString(renderHeader(item))
	fmt.Fprintf(&builder, "Stage: %s\n", durable.Operation.Stage)
	fmt.Fprintf(&builder, "Storage: %s\n", durable.Storage)
	if durable.Operation.TargetRun != nil {
		fmt.Fprintf(&builder, "Stop target port: %d\n", durable.Operation.TargetRun.Port)
	}
	fmt.Fprintf(&builder, "State: %s\n", durable.StatePath)
	return builder.String()
}

// renderKilling 渲染永久删除进度。
func renderKilling(item Item, durable KillingDurable) string {
	var builder strings.Builder
	builder.WriteString(renderHeader(item))
	fmt.Fprintf(&builder, "Stage: %s\n", durable.Operation.Stage)
	if durable.Operation.Target != nil {
		fmt.Fprintf(&builder, "Kill target: %s\n", durable.Operation.Target.Kind)
	}
	if resources := durable.Operation.Resources; resources != nil {
		// 资源类别与 `session kill` 的 durable KillResources 一致：进程、sidecar、storage、runtime
		// artifact、operations 记账、durable state、workspace 绑定。不要保留已删除的 collector/config
		// 等旧类别，否则 text 会声称一个不存在的清理维度。
		fmt.Fprintf(&builder,
			"Resources: process=%s sidecars=%s storage=%s runtime=%s operations=%s config=%s state=%s workspaceBindings=%s\n",
			resources.Process, resources.Sidecars, resources.Storage, resources.Runtime,
			resources.Operations, resources.Config, resources.State, resources.WorkspaceBindings)
	}
	fmt.Fprintf(&builder, "State: %s\n", durable.StatePath)
	return builder.String()
}

// renderRecovery 渲染 needs-recovery 的 safe 投影。
func renderRecovery(item Item, durable RecoveryDurable) string {
	var builder strings.Builder
	builder.WriteString(renderHeader(item))
	fmt.Fprintf(&builder, "Recovery origin: %s\n", durable.Recovery.Origin)
	fmt.Fprintf(&builder, "Stage: %s\n", durable.Recovery.Stage)
	for _, residual := range durable.Recovery.Residuals {
		fmt.Fprintf(&builder, "Residual: %s (%s)\n", residual.Kind, residual.ReasonCode)
	}
	fmt.Fprintf(&builder, "State: %s\n", durable.StatePath)
	return builder.String()
}

// renderAnnotations 渲染 item 自己的 warnings 与 hints。
func renderAnnotations(warnings []protocol.Warning, hints []protocol.Hint) string {
	var builder strings.Builder
	for _, warning := range warnings {
		fmt.Fprintf(&builder, "Warning [%s]: %s\n", warning.Code, warning.Message)
	}
	for _, hint := range hints {
		fmt.Fprintf(&builder, "Hint [%s]: %s\n", hint.Code, hint.Message)
	}
	return builder.String()
}

// driftText 渲染一条漂移；只拼接该 code 允许公开的字段。
func driftText(drift Drift) string {
	parts := []string{drift.Code}
	for _, value := range []string{drift.Reason, drift.Plugin, drift.ReasonCode} {
		if value != "" {
			parts = append(parts, value)
		}
	}
	return strings.Join(parts, " ")
}

// probeScopeOf 返回健康投影的 probeScope；非 running 结果固定 none。
func probeScopeOf(health any) string {
	switch typed := health.(type) {
	case RunningHealth:
		return typed.ProbeScope
	case DriftedHealth:
		return typed.ProbeScope
	case UnreachableHealth:
		return typed.ProbeScope
	case TimeoutHealth:
		return typed.ProbeScope
	case IdentityMismatchHealth:
		return typed.ProbeScope
	default:
		return "none"
	}
}

// ListItem 是 `session list` 的一个条目。
//
// 正常 Session 使用 Status；单个 Session 状态损坏时使用 Failure，让整个 list 仍然成功返回其余
// 条目。两者恰好设置一个。
type ListItem struct {
	// Status 是正常投影。
	Status *Item
	// Failure 是该 Session 自身不可读的投影。
	Failure *ErrorItem
}

// Data 返回写入 JSON/NDJSON 的 data。
func (i ListItem) Data() any {
	if i.Failure != nil {
		return *i.Failure
	}
	if i.Status != nil {
		return *i.Status
	}
	return nil
}

// Text 返回 text 格式的渲染结果。
func (i ListItem) Text() string { return RenderListItem(i) }

// ErrorHeader 是错误条目公开的最小身份。
type ErrorHeader struct {
	// ID 是 session 目录名（不可变 UUID）。
	ID string `json:"id"`
	// Name 是读出的 session name；state 不可读时为空串。
	Name string `json:"name"`
}

// ErrorItem 是“单个 Session 状态不可读”的 list item 投影。
type ErrorItem struct {
	// Session 是该条目能证明的身份。
	Session ErrorHeader `json:"session"`
	// Error 是该条目自身的稳定错误。
	Error *protocol.Error `json:"error"`
	// Warnings 是该条目的非致命诊断。
	Warnings []protocol.Warning `json:"warnings"`
	// Hints 是该条目的下一步建议。
	Hints []protocol.Hint `json:"hints"`
}

// NewErrorItem 用枚举到的 UUID 与可选的 session name 构造错误条目。
func NewErrorItem(sessionID, name string, e *protocol.Error) ErrorItem {
	return ErrorItem{
		Session:  ErrorHeader{ID: sessionID, Name: name},
		Error:    e,
		Warnings: []protocol.Warning{},
		Hints:    []protocol.Hint{},
	}
}

// LifecycleOf 返回投影的 lifecycle；错误条目为空串。
func (i ListItem) LifecycleOf() string {
	if i.Status == nil {
		return ""
	}
	return i.Status.Session.Lifecycle
}
