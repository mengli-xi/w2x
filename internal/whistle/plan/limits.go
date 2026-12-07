package plan

import (
	"fmt"
	"path/filepath"
	"strings"
)

// MaxArtifactFileNameBytes 是 macOS/Linux 单段文件名的字节上限（NAME_MAX）。
//
// starting 8.0.3 把 expectedMain 的**完整路径**编码进单个文件名；HOME 或 Whistle 安装路径稍长，
// 该文件名就会超过上限，lstat/写入返回 ENAMETOOLONG。这类失败必须在生成计划时就能说清楚，
// 不能等 spawn 前的 artifact 检查把它伪装成“文件已存在”。
const MaxArtifactFileNameBytes = 255

// ArtifactNameLength 是一个派生文件名的字节长度事实。
//
// 它只携带稳定标签、实际字节数与上限，不携带路径：路径里可能出现 HOME 用户名等本地信息，
// 对外错误只需要说明“哪一个派生文件名太长”。
type ArtifactNameLength struct {
	// Name 是稳定标签：canonical-metadata / legacy-metadata / starting-error。
	Name string
	// Bytes 是实际文件名（encodeURIComponent 之后）的字节数。
	Bytes int
	// Limit 是允许的单段文件名字节上限。
	Limit int
}

// ArtifactNameTooLongError 表示 starting 派生文件名超过文件系统单段上限。
//
// Artifacts 只包含确实超限的条目，顺序固定（canonical metadata、legacy metadata、error file），
// 保证同一环境下的错误内容可复现。它是环境事实（HOME/安装路径过长），不是 state 损坏，调用方
// 应映射成独立的 operational 错误码，而不是 artifact 冲突。
type ArtifactNameTooLongError struct {
	// Artifacts 是超限的派生文件名事实，至少一条。
	Artifacts []ArtifactNameLength
}

// Error 汇总超限条目；只用于诊断文本，对外输出由 protocol 层重建。
func (e *ArtifactNameTooLongError) Error() string {
	parts := make([]string, 0, len(e.Artifacts))
	for _, artifact := range e.Artifacts {
		parts = append(parts, fmt.Sprintf("%s name is %d bytes (limit %d)", artifact.Name, artifact.Bytes, artifact.Limit))
	}
	return "plan: derived file name exceeds the filesystem limit: " + strings.Join(parts, "; ")
}

// artifactNameLengths 返回三个 starting 派生文件名的字节长度，顺序固定。
//
// 只测量文件名的最后一段：目录层级不影响 NAME_MAX，而整条路径的 PATH_MAX 由操作系统的
// 路径长度限制负责，本检查不越权代替它。
func artifactNameLengths(p Plan) []ArtifactNameLength {
	entries := []struct {
		name string
		path string
	}{
		{name: "canonical-metadata", path: p.MetadataFile},
		{name: "legacy-metadata", path: p.LegacyMetadataFallbackFile},
		{name: "starting-error", path: p.ErrorFile},
	}
	lengths := make([]ArtifactNameLength, 0, len(entries))
	for _, entry := range entries {
		lengths = append(lengths, ArtifactNameLength{
			Name:  entry.name,
			Bytes: len(filepath.Base(entry.path)),
			Limit: MaxArtifactFileNameBytes,
		})
	}
	return lengths
}

// validateArtifactNames 拒绝任何超过 NAME_MAX 的派生文件名。
//
// 它是 plan.Validate 的一部分，因此 Build（生成计划）与所有后续 Validate 调用（spawn/signal/
// 删除前复核）都会在任何副作用之前失败。
func (p Plan) validateArtifactNames() error {
	lengths := artifactNameLengths(p)
	tooLong := make([]ArtifactNameLength, 0, len(lengths))
	for _, length := range lengths {
		if length.Bytes > length.Limit {
			tooLong = append(tooLong, length)
		}
	}
	if len(tooLong) == 0 {
		return nil
	}
	return &ArtifactNameTooLongError{Artifacts: tooLong}
}
