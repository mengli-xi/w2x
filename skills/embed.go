// Package skills 把随包的 use-w2x skill 文档编进二进制，并按构建 flavor 合并 personal 覆盖层。
//
// 它是 skill 文档的唯一来源：公共正文只在 skills/use-w2x/ 维护一份，personal 版只用
// skills/personal/use-w2x/ 下新增的文件覆盖（references/feedback.md 进入 references 列表，
// SKILL.append.md 追加到 SKILL.md 末尾），不复制整份手册。
//
// 职责边界：本包只提供“当前产物有哪些文档、内容是什么”。命令行参数、允许路径（allowlist）、
// 错误码与输出格式属于 `internal/commands/skills`；本包不读运行期文件系统、不解析 Session、
// 不访问 Whistle 或网络，也不修改任何 Agent 配置。
package skills

import (
	"bytes"
	"embed"
	"fmt"
	"io/fs"
	"strings"
)

const (
	// Name 是随包 skill 的目录名，同时是 `skills get` 的 data.skill 取值。
	Name = "use-w2x"
	// DefaultFile 是没有 `--file` 时读取的文档。
	DefaultFile = "SKILL.md"
	// MaxDocumentBytes 是单份文档的 UTF-8 字节上限（1 MiB）。
	//
	// 超限按 SKILL_FILE_UNSAFE 拒绝：随包文档都是随二进制发布的固定内容，出现超大文件只可能是
	// 打包出错，不能把它整份塞进 Agent 的上下文。
	MaxDocumentBytes = 1024 * 1024
)

// baseDir 是公共正文在嵌入文件系统里的根目录。
const baseDir = "use-w2x"

// Documents 是一次读取的文档快照：key 是相对 skill 根的斜杠路径（如 `references/commands.md`），
// value 是原始字节。key 与 `skills get --file` 接受的形式一致。
type Documents map[string][]byte

//go:embed use-w2x
var baseFS embed.FS

// overlay 是 personal 覆盖层的全部内容。distribution 返回零值，表示没有任何覆盖层。
type overlay struct {
	// appendSKILL 非空时追加到 SKILL.md 末尾。
	appendSKILL []byte
	// files 是 personal 才有的新增文档。
	files map[string][]byte
}

// Load 返回当前产物内嵌的全部文档（含 flavor 覆盖层）。
//
// 每次调用都返回新的 map 与新的 SKILL.md 字节切片，调用方可以自由持有：命令层不做缓存，
// 避免同一份文档在不同请求间被意外改写。返回错误只可能是嵌入内容本身损坏（构建问题），
// 运行期不存在“文档不在磁盘上”这种情况。
func Load() (Documents, error) {
	docs := make(Documents, 8)
	err := fs.WalkDir(baseFS, baseDir, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		content, readErr := baseFS.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		name, nameErr := relativeName(path)
		if nameErr != nil {
			return nameErr
		}
		docs[name] = content
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read embedded skill: %w", err)
	}

	extra := personalOverlay()
	for name, content := range extra.files {
		docs[name] = content
	}
	if len(extra.appendSKILL) > 0 {
		base, ok := docs[DefaultFile]
		if !ok {
			return nil, fmt.Errorf("embedded skill is missing %s", DefaultFile)
		}
		docs[DefaultFile] = appendSection(base, extra.appendSKILL)
	}
	return docs, nil
}

// relativeName 把嵌入路径 `use-w2x/...` 换成相对 skill 根的路径。
func relativeName(path string) (string, error) {
	name, ok := strings.CutPrefix(path, baseDir+"/")
	if !ok || name == "" {
		return "", fmt.Errorf("embedded skill path %q is outside %s/", path, baseDir)
	}
	return name, nil
}

// appendSection 把 personal 追加的小节拼到 SKILL.md 末尾。
//
// 合并规则固定成一个空行分隔、末尾恰好一个换行：personal 与 distribution 的 SKILL.md 开头逐字
// 相同，因此两者的差异只剩末尾这一节，比较两份内容时不需要再处理空白差异。
func appendSection(base, appendix []byte) []byte {
	merged := bytes.TrimRight(base, "\n")
	merged = append(append([]byte{}, merged...), '\n', '\n')
	merged = append(merged, bytes.TrimLeft(appendix, "\n")...)
	merged = bytes.TrimRight(merged, "\n")
	return append(merged, '\n')
}
