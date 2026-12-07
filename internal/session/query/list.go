package query

import (
	"context"
	"sort"
	"sync"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/status"
)

// ListResult 是一次成功 list 查询的事实。
type ListResult struct {
	// Items 是按 name、再按 UUID 稳定升序排列的条目。
	Items []status.ListItem
	// Hints 是 command-wide 建议（当前只有空列表的 next-step）。
	Hints []protocol.Hint
	// Warnings 是 command-wide 警告；item 级问题不复制到这里。
	Warnings []protocol.Warning
}

// listEntry 是 list 枚举与探测的中间状态。
//
// name 只用于排序：损坏条目读不出 name 时用空串，仍需保持稳定顺序（再按 UUID 比较）。
type listEntry struct {
	sessionID    string
	name         string
	state        session.State
	failure      *protocol.Error
	health       any
	stateChanged bool
	cancelled    bool
}

// List 枚举全部 Session 并做有界并行健康探测。
//
// 只读语义：不读 workspace attachment 作为过滤条件、不获取 mutation 锁、不写 state。单个条目损坏
// 只让该条目变成错误 item，不影响其余条目的枚举与探测结果。
func (u *UseCase) List(ctx context.Context) (ListResult, error) {
	enumerated, err := u.deps.Repository.ListStates()
	if err != nil {
		return ListResult{}, protocol.FromError(err)
	}
	entries := make([]listEntry, 0, len(enumerated))
	for _, item := range enumerated {
		entry := listEntry{sessionID: item.SessionID}
		if item.Err != nil {
			entry.failure = item.Err
			entries = append(entries, entry)
			continue
		}
		entry.state = item.State
		entry.name = item.State.Identity().Name
		entries = append(entries, entry)
	}

	// 每条独立交叉校验 name 索引：state 与 names/ 记录必须互相指向对方。
	// name 记录不可读或指向别的 UUID 时只把该条目降级为错误，不中断枚举。
	for index := range entries {
		if entries[index].state == nil {
			continue
		}
		meta := entries[index].state.Identity()
		record, recordErr := u.deps.Repository.ReadNameRecord(meta.Name)
		switch {
		case recordErr != nil:
			entries[index].failure = protocol.FromError(recordErr)
		case record == nil || record.SessionID != meta.ID || record.CreationOperationID != meta.CreationOperationID:
			entries[index].failure = nameIndexCorrupt(meta.Name)
		}
	}

	// 探测前就排好序：并发探测的完成顺序不得影响输出顺序。
	sortEntries(entries)
	u.probeEntries(ctx, entries)

	// 状态集合已固定：在投影之前观察 attachment 注册表，避免把半个事务投影成 verified。
	snapshot, snapshotErr := u.attachmentSnapshot(entryIDs(entries))
	if snapshotErr != nil {
		return ListResult{}, snapshotErr
	}

	items := make([]status.ListItem, 0, len(entries))
	for index := range entries {
		entry := entries[index]
		if entry.cancelled {
			return ListResult{}, cancelledError("")
		}
		if entry.failure != nil {
			failure := status.NewErrorItem(entry.sessionID, entry.name, entry.failure)
			items = append(items, status.ListItem{Failure: &failure})
			continue
		}
		health := entry.health
		if health == nil {
			health = status.NotProbed()
		}
		item, projectErr := u.project(entry.state, health, listCommand, entry.stateChanged)
		if projectErr != nil {
			failure := status.NewErrorItem(entry.sessionID, entry.name, protocol.FromError(projectErr))
			items = append(items, status.ListItem{Failure: &failure})
			continue
		}
		if snapshot.Pending(entry.sessionID) {
			item = markAttachmentsRecoveryRequired(item, snapshot.Reason)
		}
		items = append(items, status.ListItem{Status: &item})
	}

	result := ListResult{Items: items}
	if snapshot.AnyPending() {
		result.Warnings = append(result.Warnings, protocol.Warning{
			Code:    CodeAttachmentRecoveryRequired,
			Message: "Some workspace attachment transactions are not converged; their bindings are unverified.",
			Details: protocol.Object{"reason": snapshot.Reason, "count": len(snapshot.PendingIDs)},
		})
	}
	if len(items) == 0 {
		// 空列表是完整成功结果；session name 无法推断，因此 hint 不带任何 argv 占位符。
		result.Hints = append(result.Hints, protocol.Hint{
			Code:    CodeCreateFirst,
			Kind:    protocol.HintNextStep,
			Message: "Create a managed session before listing session status.",
		})
	}
	return result, nil
}

// entryIDs 收集需要观察 attachment 状态的 Session UUID。
func entryIDs(entries []listEntry) []string {
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.sessionID != "" {
			ids = append(ids, entry.sessionID)
		}
	}
	return ids
}

// markAttachmentsRecoveryRequired 把 item 的 attachment 投影降级为 recovery-required。
//
// 它保留其余 lifecycle/health 事实：只读查询能说明“这个 Session 的绑定此刻不可证明”，但不能
// 因此改写 durable lifecycle 或伪造已验证的 count。
func markAttachmentsRecoveryRequired(item status.Item, reason string) status.Item {
	if reason == "" {
		reason = "pending-transaction"
	}
	item = status.WithAttachments(item, status.AttachmentsRecoveryRequired{
		Status: "recovery-required",
		Reason: reason,
	})
	item.Warnings = append(item.Warnings, protocol.Warning{
		Code:    CodeAttachmentRecoveryRequired,
		Message: "Workspace attachment binding is not verified while a transaction is pending.",
		Details: protocol.Object{"reason": reason},
	})
	return item
}

// sortEntries 按 session name、再按不可变 UUID 升序排序。
func sortEntries(entries []listEntry) {
	sort.SliceStable(entries, func(left, right int) bool {
		if entries[left].name != entries[right].name {
			return entries[left].name < entries[right].name
		}
		return entries[left].sessionID < entries[right].sessionID
	})
}

// probeEntries 以有界并发探测所有 running Session。
//
// 探测写回各自下标：并发完成顺序与输出顺序无关。总预算到达后不再开始新探测，尚未完成的条目由
// probeEntry 得到 timeout 健康，而不是从输出里消失。
func (u *UseCase) probeEntries(ctx context.Context, entries []listEntry) {
	targets := make([]int, 0, len(entries))
	for index := range entries {
		if _, ok := entries[index].state.(*session.RunningState); ok {
			targets = append(targets, index)
		}
	}
	if len(targets) == 0 {
		return
	}
	deadline := time.Now().Add(u.deps.Limits.ListTotalProbe)
	workers := u.deps.Limits.ListProbeConcurrency
	if workers > len(targets) {
		workers = len(targets)
	}
	var wait sync.WaitGroup
	queue := make(chan int)
	for worker := 0; worker < workers; worker++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			for index := range queue {
				entries[index] = u.probeEntry(ctx, entries[index], deadline)
			}
		}()
	}
	for _, index := range targets {
		queue <- index
	}
	close(queue)
	wait.Wait()
}

// probeEntry 探测单个 running 条目，并在失败时保留可继续枚举的结论。
//
// state 重读失败（state 变得不可读）把该条目降级成错误 item；state 被删除则保留原投影并标记
// stateChanged，让输出仍能解释“它刚刚还在枚举里”。
func (u *UseCase) probeEntry(ctx context.Context, entry listEntry, deadline time.Time) listEntry {
	running, ok := entry.state.(*session.RunningState)
	if !ok {
		return entry
	}
	budget := u.deps.Limits.ListItemProbe
	if left := remaining(deadline); left < budget {
		budget = left
	}
	if budget <= 0 {
		entry.health = timeoutHealth(probeSummary, u.now())
		return entry
	}
	outcome := u.probeWithGeneration(ctx, running, probeSummary, budget)
	if outcome.Cancelled {
		entry.cancelled = true
		return entry
	}
	if outcome.Err != nil {
		entry.failure = protocol.FromError(outcome.Err)
		return entry
	}
	entry.health = outcome.Health
	entry.stateChanged = outcome.StateChanged
	if outcome.Missing {
		// state 已被删除：保留探测前的 durable 投影，并让 SESSION_STATE_CHANGED_DURING_QUERY 解释它。
		return entry
	}
	entry.state = outcome.State
	return entry
}

// nameIndexCorrupt 构造 name 索引不一致错误。
//
// details 只有 name：不公开索引路径或内部 operation id，避免把本地布局细节带给 Agent。
func nameIndexCorrupt(name string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, session.CodeNameIndexCorrupt,
		"Session name index is inconsistent", protocol.Object{"name": name})
}
