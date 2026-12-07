package kill

import "strings"

// Data 是 `session.kill` 的成功 data（receipt 形状）。
//
// 它不复用 `SessionStatusItem`：Session 已经被删除，返回 lifecycle/health 只会鼓励 Agent 继续用
// 一个不存在实例的字段。字段顺序即 JSON 输出顺序。
type Data struct {
	// Changed 表示本次调用是否推进了永久删除；幂等 retry 为 false。
	Changed bool `json:"changed"`
	// Session 是已删除 Session 的不可变身份。
	Session SessionRef `json:"session"`
	// OperationID 是本次（或既有）kill operation。
	OperationID string `json:"operationId"`
	// PreviousLifecycle 是删除前的 lifecycle；reservation-only 为 null。
	PreviousLifecycle *string `json:"previousLifecycle"`
	// DeletedAt 是完成时间。
	DeletedAt string `json:"deletedAt"`
	// AbortedRounds 是被 kill 永久打断的 Round ID（最多一个）。
	AbortedRounds []string `json:"abortedRounds"`
	// DetachedWorkspaces 是被清理的 workspace。
	DetachedWorkspaces []string `json:"detachedWorkspaces"`
	// Resources 是各资源类别的结果。
	Resources ResourcesData `json:"resources"`
}

// SessionRef 是已删除 Session 的公开身份。
type SessionRef struct {
	// ID 是不可变 UUID。
	ID string `json:"id"`
	// Name 是 kill 时的 session name（历史事实）。
	Name string `json:"name"`
}

// ResourcesData 是回执里的资源结果投影。
//
// 只包含实际受管资源类别：没有 Collector、Live Store、Round 流量/账本。
type ResourcesData struct {
	// Process 是 Whistle 主进程结果。
	Process string `json:"process"`
	// Sidecars 是 owned sidecar 结果。
	Sidecars string `json:"sidecars"`
	// Storage 是 Whistle storage 目录结果。
	Storage string `json:"storage"`
	// Runtime 是 runtime artifact 结果。
	Runtime string `json:"runtime"`
	// Operations 是 operations 记账结果。
	Operations string `json:"operations"`
	// Config 是 Rules/Values/Record 配置子树结果。
	Config string `json:"config"`
	// State 是 durable state 结果。
	State string `json:"state"`
	// WorkspaceBindings 是 workspace 绑定结果。
	WorkspaceBindings string `json:"workspaceBindings"`
}

// Project 把用例结果投影成公开 data。
//
// 它只做形状转换：不补造资源类别、不推断未验证的删除。
func Project(result Result) Data {
	receipt := result.Receipt
	deletedAt := ""
	if receipt.DeletedAt != nil {
		deletedAt = *receipt.DeletedAt
	}
	detached := receipt.DetachedWorkspaces
	if detached == nil {
		detached = []string{}
	}
	aborted := receipt.AbortedRounds
	if aborted == nil {
		aborted = []string{}
	}
	return Data{
		Changed:            result.Changed,
		Session:            SessionRef{ID: receipt.SessionID, Name: receipt.SessionName},
		OperationID:        receipt.OperationID,
		PreviousLifecycle:  receipt.PreviousLifecycle,
		DeletedAt:          deletedAt,
		AbortedRounds:      aborted,
		DetachedWorkspaces: detached,
		Resources: ResourcesData{
			Process:           string(receipt.Resources.Process),
			Sidecars:          string(receipt.Resources.Sidecars),
			Storage:           string(receipt.Resources.Storage),
			Runtime:           string(receipt.Resources.Runtime),
			Operations:        string(receipt.Resources.Operations),
			Config:            string(receipt.Resources.Config),
			State:             string(receipt.Resources.State),
			WorkspaceBindings: string(receipt.Resources.WorkspaceBindings),
		},
	}
}

// RenderText 把同一份 data 渲染成 text 格式。
//
// text 与 JSON 描述同一批事实：没有额外字段、没有内部路径。
func RenderText(data Data) string {
	lines := []string{
		"changed: " + boolText(data.Changed),
		"session: " + data.Session.Name + " (" + data.Session.ID + ")",
		"operationId: " + data.OperationID,
		"deletedAt: " + data.DeletedAt,
		"resources: process=" + data.Resources.Process +
			" sidecars=" + data.Resources.Sidecars +
			" storage=" + data.Resources.Storage +
			" runtime=" + data.Resources.Runtime +
			" operations=" + data.Resources.Operations +
			" config=" + data.Resources.Config +
			" state=" + data.Resources.State +
			" workspaceBindings=" + data.Resources.WorkspaceBindings,
	}
	if data.PreviousLifecycle != nil {
		lines = append(lines, "previousLifecycle: "+*data.PreviousLifecycle)
	}
	if len(data.AbortedRounds) > 0 {
		lines = append(lines, "abortedRounds: "+strings.Join(data.AbortedRounds, ", "))
	}
	if len(data.DetachedWorkspaces) > 0 {
		lines = append(lines, "detachedWorkspaces: "+strings.Join(data.DetachedWorkspaces, ", "))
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
