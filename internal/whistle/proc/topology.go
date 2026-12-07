package proc

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sort"

	"w2x/internal/process"
)

const (
	// psPath 是 macOS/Linux 上都存在的进程表命令。
	psPath = "/bin/ps"
	// maxTopologyBytes 是进程表输出的上限，避免异常环境把内存撑大。
	maxTopologyBytes = 1024 * 1024
	// maxLineageDepth 是 descendant 到 root 的 parent chain 上限。
	maxLineageDepth = 32
)

// ProcessRow 是进程表的一行。
type ProcessRow struct {
	// PID 是进程 ID。
	PID int
	// PPID 是父进程 ID。
	PPID int
	// RSSBytes 是常驻内存字节数；只有 PSSampler 的 snapshot 会填充它。
	//
	// Topology（停止所有权证明）的 snapshot 不采集内存字段，那里的行保持 0，不能把 0 当成测量值。
	RSSBytes int64
	// CPUTimeMs 是进程启动以来的累计 CPU 时间（毫秒）；同样只有 PSSampler 填充。
	CPUTimeMs int64
}

// Topology 返回同一时点的 PID/PPID snapshot。
//
// 任何不完整或不可解析的 snapshot 都以 error 返回；调用方不得把 error 当成“没有子孙进程”。
type Topology interface {
	Snapshot(ctx context.Context) ([]ProcessRow, error)
}

// CollectDescendants 返回 root 的全部子孙，按“深度降序、PID 升序”排列。
//
// 先停止更深的后代，再处理直接子进程，避免父进程先退出导致子孙被 reparent 后失去可证明归属。
// 同一行重复/环由 visited 截断；没有子孙是合法结果。
func CollectDescendants(rows []ProcessRow, root int) []int {
	children := make(map[int][]int, len(rows))
	for _, row := range rows {
		children[row.PPID] = append(children[row.PPID], row.PID)
	}
	depth := make(map[int]int, len(rows))
	queue := []int{root}
	visited := map[int]bool{root: true}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, child := range children[current] {
			if visited[child] {
				continue
			}
			visited[child] = true
			depth[child] = depth[current] + 1
			queue = append(queue, child)
		}
	}
	result := make([]int, 0, len(depth))
	for pid := range depth {
		result = append(result, pid)
	}
	sort.Slice(result, func(left, right int) bool {
		if depth[result[left]] != depth[result[right]] {
			return depth[result[left]] > depth[result[right]]
		}
		return result[left] < result[right]
	})
	return result
}

// lineageEntry 是一个 descendant 到 root 路径上的一跳。
type lineageEntry struct {
	// PID 是当前进程。
	PID int
	// StartID 是冻结时的 birth token。
	StartID string
	// PPID 是冻结时的父进程。
	PPID int
}

// targetProof 是一个 descendant 的冻结身份与 parent chain。
type targetProof struct {
	// PID 是 descendant。
	PID int
	// StartID 是目标自己的 birth token。
	StartID string
	// Lineage 从目标到 root 的直接子进程（不包含 root）。
	Lineage []lineageEntry
}

// proofStatus 是 lineage 冻结/recheck 的封闭结果。
type proofStatus string

const (
	// proofVerified 表示目标与 parent chain 都可证明。
	proofVerified proofStatus = "verified"
	// proofMissing 表示目标已经不存在。
	proofMissing proofStatus = "missing"
	// proofResidual 表示无法安全 signal。
	proofResidual proofStatus = "residual"
)

// proveLineage 冻结 target 到 root 的 parent chain 与每个进程的 birth token。
//
// 先按 snapshot 的 PPID 回溯到 root；每一跳都重新 observe，发现 missing/unknown/reused 立即
// 返回 residual。root 自身的 birth token 必须与已证明的 rootStartID 相同。
func (a *Adapter) proveLineage(ctx context.Context, rows []ProcessRow, target, root int, rootStartID string) (targetProof, proofStatus, string) {
	byPID := make(map[int]ProcessRow, len(rows))
	for _, row := range rows {
		byPID[row.PID] = row
	}
	rootRow, ok := byPID[root]
	if !ok || rootRow.PID != root {
		return targetProof{}, proofResidual, "root-missing"
	}
	rootObservation := a.observe(ctx, root)
	if a.identity.Compare(rootStartID, rootObservation).Status != process.ComparisonSame {
		return targetProof{}, proofResidual, "root-identity-unknown"
	}
	lineage := make([]lineageEntry, 0, 4)
	visited := make(map[int]struct{}, 4)
	cursor := target
	for {
		if len(lineage) >= maxLineageDepth {
			return targetProof{}, proofResidual, "lineage-limit-exceeded"
		}
		if _, duplicate := visited[cursor]; duplicate {
			return targetProof{}, proofResidual, "parent-changed"
		}
		visited[cursor] = struct{}{}
		row, present := byPID[cursor]
		if !present {
			return targetProof{}, proofResidual, "parent-changed"
		}
		observation := a.observe(ctx, cursor)
		if observation.Status == process.StatusMissing {
			if len(lineage) == 0 {
				return targetProof{PID: target}, proofMissing, ""
			}
			return targetProof{}, proofResidual, "ancestor-missing"
		}
		if observation.Status != process.StatusLive {
			return targetProof{}, proofResidual, "target-identity-unknown"
		}
		startID := observation.ProcessStartID
		if process.ParseProcessStartID(startID).Status != process.TokenKnown {
			return targetProof{}, proofResidual, "target-identity-unknown"
		}
		lineage = append(lineage, lineageEntry{PID: cursor, StartID: startID, PPID: row.PPID})
		if row.PPID == root {
			if rootObservation.Status != process.StatusLive || a.identity.Compare(rootStartID, rootObservation).Status != process.ComparisonSame {
				return targetProof{}, proofResidual, "root-identity-unknown"
			}
			return targetProof{PID: target, StartID: lineage[0].StartID, Lineage: lineage}, proofVerified, ""
		}
		cursor = row.PPID
	}
}

// recheckProof 在 signal 前重新验证冻结的 lineage。
//
// rows 必须来自 signal 之前重新取的 snapshot，而不是冻结 lineage 时用的那一份：只有新快照才能发现
// 证明之后发生的 parent 变化或祖先消失。目标 missing 视为已退出（skip）；祖先/root 的 missing、
// reused 或 parent 变化都返回 residual。
func (a *Adapter) recheckProof(ctx context.Context, rows []ProcessRow, proof targetProof, root int, rootStartID string) (proofStatus, string) {
	byPID := make(map[int]ProcessRow, len(rows))
	for _, row := range rows {
		byPID[row.PID] = row
	}
	rootRow, ok := byPID[root]
	if !ok {
		return proofResidual, "root-missing"
	}
	_ = rootRow
	if a.identity.Compare(rootStartID, a.observe(ctx, root)).Status != process.ComparisonSame {
		return proofResidual, "root-identity-unknown"
	}
	for index, entry := range proof.Lineage {
		row, present := byPID[entry.PID]
		if !present {
			if index == 0 {
				return proofMissing, ""
			}
			return proofResidual, "ancestor-missing"
		}
		if row.PPID != entry.PPID {
			return proofResidual, "parent-changed"
		}
		comparison := a.identity.Compare(entry.StartID, a.observe(ctx, entry.PID))
		switch comparison.Status {
		case process.ComparisonSame:
		case process.ComparisonMissing:
			if index == 0 {
				return proofMissing, ""
			}
			return proofResidual, "ancestor-missing"
		case process.ComparisonReused:
			if index == 0 {
				return proofResidual, "target-reused"
			}
			return proofResidual, "ancestor-reused"
		default:
			if index == 0 {
				return proofResidual, "target-identity-unknown"
			}
			return proofResidual, "ancestor-identity-unknown"
		}
	}
	// parent chain 的最后一跳必须仍指向 root。
	last := proof.Lineage[len(proof.Lineage)-1]
	if last.PPID != root {
		return proofResidual, "parent-changed"
	}
	return proofVerified, ""
}

// boundedBuffer 只保留前 limit 字节，但始终报告完整写入长度。
//
// 后续写入必须按成功返回，否则子进程会因管道写失败而异常退出，让“输出过长”伪装成 ps 故障。
type boundedBuffer struct {
	buffer []byte
	limit  int
}

// Write 实现 io.Writer。
func (b *boundedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - len(b.buffer); room > 0 {
		if len(p) > room {
			b.buffer = append(b.buffer, p[:room]...)
		} else {
			b.buffer = append(b.buffer, p...)
		}
	}
	return len(p), nil
}

// Bytes 返回已采集的前缀。
func (b *boundedBuffer) Bytes() []byte { return b.buffer }

// topologyError 把 snapshot 失败折算成 residual reason。
func topologyError(err error) string {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return "topology-io-failed"
	}
	return "topology-unavailable"
}

// formatPID 只用于诊断详情，不参与所有权判断。
func formatPID(pid int) string { return fmt.Sprintf("pid:%d", pid) }
