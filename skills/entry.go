package skills

import (
	"bytes"
	"fmt"
	"strings"
)

// entryBody 是唯一的发现入口模板；不复制指南和 references，避免安装后与二进制版本脱节。
const entryBody = `
# 使用 w2x

这是发现入口。完整指南随当前安装的 w2x 提供；先读取指南，再按用户授权操作。

` + "```bash\ncommand -v w2x\nw2x skills get --format text\nw2x skills get --file references/<文件>.md --format text\n```\n" + `
w2x 不在 PATH 或报 unknown command 时，提示用户安装或升级 w2x；停止操作，不猜命令或安装渠道。
`

// EntryPoint 从当前 flavor 的 SKILL.md frontmatter 生成薄入口。
// 内嵌文档约定 name/description 为单行 YAML scalar；保留原始 scalar 字节，不改变触发条件。
// 文档不符合约定时返回错误，不用默认描述掩盖构建内容损坏。
func EntryPoint(docs Documents) ([]byte, error) {
	raw := docs[DefaultFile]
	if !bytes.HasPrefix(raw, []byte("---\n")) {
		return nil, fmt.Errorf("skill frontmatter missing")
	}
	header, _, ok := strings.Cut(string(raw[4:]), "\n---\n")
	if !ok {
		return nil, fmt.Errorf("skill frontmatter unterminated")
	}
	fields := map[string]string{}
	for _, line := range strings.Split(header, "\n") {
		key, value, found := strings.Cut(line, ": ")
		if !found || (key != "name" && key != "description") || fields[key] != "" || strings.TrimSpace(value) == "" || strings.HasPrefix(value, "|") || strings.HasPrefix(value, ">") {
			return nil, fmt.Errorf("skill frontmatter must contain single-line name and description")
		}
		fields[key] = value
	}
	if fields["name"] != Name || fields["description"] == "" {
		return nil, fmt.Errorf("skill metadata invalid")
	}
	return []byte("---\nname: " + fields["name"] + "\ndescription: " + fields["description"] + "\n---\n" + entryBody), nil
}
