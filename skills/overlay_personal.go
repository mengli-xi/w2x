//go:build personal

package skills

import _ "embed"

// 覆盖层只新增文件，公共正文仍然只来自 skills/use-w2x/：
//   - personal/use-w2x/SKILL.append.md 追加到 SKILL.md 末尾；
//   - personal/use-w2x/references/feedback.md 进入 references 列表。
//
// 两个文件都只在这个带 `personal` 约束的文件里嵌入，所以 distribution 产物里不会有它们的字节。
//
//go:embed personal/use-w2x/SKILL.append.md
var personalSkillAppend []byte

//go:embed personal/use-w2x/references/feedback.md
var personalFeedbackReference []byte

// personalOverlay 返回 personal 覆盖层内容。
//
// 新增 personal 文档时在这里补一条 map 项，不要另外复制一份 SKILL.md：整份复制会让公共正文出现
// 两个需要同步的来源。
func personalOverlay() overlay {
	return overlay{
		appendSKILL: personalSkillAppend,
		files: map[string][]byte{
			"references/feedback.md": personalFeedbackReference,
		},
	}
}
