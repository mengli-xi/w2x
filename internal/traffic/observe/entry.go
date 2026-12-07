package observe

import (
	"time"

	"w2x/internal/traffic/filter"
)

// role 是跟踪条目的角色。
//
// 候选、目标、已交付共用一套生命周期字段（终态提示、完整读取、正文重读），角色只决定“拿到结果
// 之后做什么”：候选要重新求值，目标要交付，已交付只在消失时计数。
type role uint8

const (
	// roleCandidate 是求值为 unknown、尚未终态的发现记录。
	roleCandidate role = iota + 1
	// roleTarget 是已锁定、尚未交付的目标。
	roleTarget
	// roleDelivered 是已交付的目标：只为 evictedAfterTerminal 统计继续核对存活。
	roleDelivered
)

// entry 是一条被跟踪的请求的可变状态。
//
// 它不保存 Capture/正文：本包不维护第二份正文缓存（R02），所有过滤字段都从每轮重新读到的记录里
// 取，交付后只留 ID、时间、最终求值结果与诊断事实。
type entry struct {
	// id 是 opaque traffic ID。
	id string
	// role 决定结果处理方式。
	role role
	// firstSeenAt 是首次读到该 ID 的时刻。
	firstSeenAt time.Time
	// nextCheckAt 是候选下一次存活核对的时刻（候选专用）。
	nextCheckAt time.Time
	// selectionIndex 是锁定顺序（目标/已交付专用）。
	selectionIndex int
	// firstMatchedAt 是首次求值为 true 的时刻（item.observation.firstMatchedAt）。
	firstMatchedAt time.Time
	// terminalSeen 表示已观察到 endTime（可来自轻量提示），只用于安排完整读取。
	terminalSeen bool
	// terminalRead 表示已读到过含 endTime 的完整记录；字段仍可能不完整或求值为 unknown。
	// 只有这份事实允许候选在后续淘汰时正常退休，轻量提示不能替代它。
	terminalRead bool
	// terminalSeenAt 是首次观察到终态的时刻（R30 正文窗口的起点）。
	terminalSeenAt time.Time
	// readDue 表示已排入下一轮的完整读取（终态提示之后）。
	readDue bool
	// bodyRetryAt 非零表示正文重读窗口内的下一次重读时刻。
	bodyRetryAt time.Time
	// finalResult 是最终完整读取的过滤求值结果（目标/已交付专用）。
	finalResult filter.Truth
}
