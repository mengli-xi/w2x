package attach

import (
	"strings"

	"w2x/internal/session"
)

// WorkspaceRef 是 attach 的 workspace 投影。
//
// 它不暴露 bindingId/workspaceHash：Agent 只需要知道命令从哪个 cwd 执行、绑定落在哪个 ancestors
// 层级；哈希与内部 UUID 属于实现细节。
type WorkspaceRef struct {
	// Cwd 是发起命令的 canonical 工作目录。
	Cwd string `json:"cwd"`
	// BindingRoot 是绑定所在的 canonical workspace 层级。
	BindingRoot string `json:"bindingRoot"`
}

// SessionLifecycleRef 是 Session 的最小公开身份。
type SessionLifecycleRef struct {
	// ID 是不可变 UUID。
	ID string `json:"id"`
	// Lifecycle 是 durable lifecycle。
	Lifecycle string `json:"lifecycle"`
}

// AttachData 是 `session.attach` 的成功 data。
type AttachData struct {
	// Changed 表示本次调用是否真正写入/更新了绑定。
	Changed bool `json:"changed"`
	// Workspace 是 workspace 投影。
	Workspace WorkspaceRef `json:"workspace"`
	// PreviousSession 是 rebind 前的旧目标；没有旧绑定时为 null。
	PreviousSession *SessionLifecycleRef `json:"previousSession"`
	// Session 是目标 Session。
	Session *SessionLifecycleRef `json:"session"`
	// AttachedAt 是（既有或新的）绑定时间。
	AttachedAt string `json:"attachedAt"`
}

// DetachWorkspaceRef 是 detach 的 workspace 投影（bindingRoot 允许 null）。
type DetachWorkspaceRef struct {
	// Cwd 是发起命令的 canonical 工作目录。
	Cwd string `json:"cwd"`
	// BindingRoot 是刚被删除的绑定层级；没有绑定时为 null。
	BindingRoot *string `json:"bindingRoot"`
}

// DetachData 是 `session.detach` 的成功 data。
type DetachData struct {
	// Changed 表示本次调用是否真正删除了绑定。
	Changed bool `json:"changed"`
	// Workspace 是 workspace 投影；没有绑定时 bindingRoot 为 null。
	Workspace DetachWorkspaceRef `json:"workspace"`
	// DetachedSession 是刚被解除绑定的 Session。
	DetachedSession *SessionLifecycleRef `json:"detachedSession"`
	// EffectiveSessionAfter 是 detach 后当前目录继承到的祖先绑定目标。
	EffectiveSessionAfter *SessionLifecycleRef `json:"effectiveSessionAfter"`
}

// SessionLifecycleOf 把 state 投影成最小身份；nil 返回 nil。
func SessionLifecycleOf(state session.State) *SessionLifecycleRef {
	if state == nil {
		return nil
	}
	meta := state.Identity()
	return &SessionLifecycleRef{ID: meta.ID, Lifecycle: string(state.Lifecycle())}
}

// ProjectAttach 把 outcome 的 data 统一成公开形状。
func ProjectAttach(outcome Outcome) AttachData {
	data, _ := outcome.Data.(AttachData)
	return data
}

// ProjectDetach 把 outcome 的 data 统一成公开形状。
func ProjectDetach(outcome Outcome) DetachData {
	data, _ := outcome.Data.(DetachData)
	return data
}

// RenderAttachText 把 attach data 渲染成 text。
func RenderAttachText(data AttachData) string {
	lines := []string{
		"changed: " + boolText(data.Changed),
		"workspace: " + data.Workspace.Cwd + " (bindingRoot: " + data.Workspace.BindingRoot + ")",
		"attachedAt: " + data.AttachedAt,
	}
	if data.Session != nil {
		lines = append(lines, "session: "+data.Session.ID+" ("+data.Session.Lifecycle+")")
	}
	if data.PreviousSession != nil {
		lines = append(lines, "previousSession: "+data.PreviousSession.ID+" ("+data.PreviousSession.Lifecycle+")")
	}
	return strings.Join(lines, "\n")
}

// RenderDetachText 把 detach data 渲染成 text。
func RenderDetachText(data DetachData) string {
	root := "null"
	if data.Workspace.BindingRoot != nil {
		root = *data.Workspace.BindingRoot
	}
	lines := []string{
		"changed: " + boolText(data.Changed),
		"workspace: " + data.Workspace.Cwd + " (bindingRoot: " + root + ")",
	}
	if data.DetachedSession != nil {
		lines = append(lines, "detachedSession: "+data.DetachedSession.ID+" ("+data.DetachedSession.Lifecycle+")")
	}
	if data.EffectiveSessionAfter != nil {
		lines = append(lines, "effectiveSessionAfter: "+data.EffectiveSessionAfter.ID+
			" ("+data.EffectiveSessionAfter.Lifecycle+")")
	}
	return strings.Join(lines, "\n")
}

// boolText 渲染布尔值。
func boolText(value bool) string {
	if value {
		return "true"
	}
	return "false"
}
