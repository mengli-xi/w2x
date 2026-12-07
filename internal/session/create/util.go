package create

import (
	"w2x/internal/session"
)

// now 返回注入时钟的 canonical UTC 时间串。
func (r *runner) now() string { return session.FormatTimestamp(r.deps.Clock.Now()) }

// nextUpdatedAt 返回不回退的 updatedAt。
//
// 使用固定测试时钟时两次写入可能得到同一时间戳；schema 只要求不回退，因此这里显式取较大值，
// 避免假时钟把合法的连续写入变成非法迁移。
func (r *runner) nextUpdatedAt() string {
	stamp := r.now()
	if r.state != nil && stamp < r.state.UpdatedAt {
		return r.state.UpdatedAt
	}
	return stamp
}
