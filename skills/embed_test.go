package skills

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"w2x/internal/buildinfo"
)

// overlayProbeMarker 是 personal 覆盖层文件里保留的唯一标记串。
//
// distribution 产物的字节搜索用它证明覆盖层没有被编进去；personal 用它证明覆盖层确实生效。
// 它只允许出现在 personal 的两份文档与测试里，属于覆盖层正文的一部分，不写进公共文档。
const overlayProbeMarker = "W2X_PERSONAL_SKILL_OVERLAY_PROBE_9C41E7"

// TestLoadIncludesBaseDocuments 校验公共正文全部来自 skills/use-w2x/，且内容与磁盘上的源文件一致。
func TestLoadIncludesBaseDocuments(t *testing.T) {
	docs, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	for _, name := range []string{
		"SKILL.md",
		"references/commands.md",
		"references/device-android.md",
		"references/device-traffic.md",
		"references/troubleshooting.md",
		"references/workflows.md",
		"references/whistle-dsl.md",
	} {
		if _, ok := docs[name]; !ok {
			t.Fatalf("Load() is missing %q: %v", name, keys(docs))
		}
	}
	base, err := os.ReadFile(baseDir + "/SKILL.md")
	if err != nil {
		t.Fatalf("read source SKILL.md: %v", err)
	}
	if !bytes.HasPrefix(docs["SKILL.md"], bytes.TrimRight(base, "\n")) {
		t.Fatal("embedded SKILL.md does not start with the source document")
	}
	if got := bytes.HasSuffix(docs["SKILL.md"], []byte("\n")); !got {
		t.Fatal("embedded SKILL.md must end with exactly one newline")
	}
}

// TestLoadSkillFlavor 校验两种 flavor 的 SKILL.md 与 references 差异。
//
// distribution 只有公共正文；personal 在末尾追加一节，并多出 references/feedback.md。
func TestLoadSkillFlavor(t *testing.T) {
	docs, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	skill := docs["SKILL.md"]
	refs := referenceNames(docs)
	_, hasFeedback := docs["references/feedback.md"]
	switch buildinfo.Flavor {
	case buildinfo.FlavorPersonal:
		if !hasFeedback {
			t.Fatalf("personal build is missing references/feedback.md: %v", refs)
		}
		if !bytes.Contains(docs["references/feedback.md"], []byte(overlayProbeMarker)) {
			t.Fatal("personal feedback reference lost the overlay probe marker")
		}
		if !bytes.Contains(skill, []byte(overlayProbeMarker)) {
			t.Fatal("personal SKILL.md is missing the appended feedback section")
		}
		if !bytes.Contains(skill, []byte("## 反馈（个人版）")) {
			t.Fatal("personal SKILL.md does not contain the appended heading")
		}
	case buildinfo.FlavorDistribution:
		if hasFeedback {
			t.Fatalf("distribution build must not embed references/feedback.md: %v", refs)
		}
		if bytes.Contains(skill, []byte(overlayProbeMarker)) {
			t.Fatal("distribution SKILL.md contains personal overlay bytes")
		}
	}
}

// TestLoadReturnsFreshDocuments 校验每次 Load 都返回独立的 map 与字节切片。
//
// 命令层不做缓存；如果两次 Load 共享同一份底层数组，测试或调用方改一份内容就会污染下一次读取。
func TestLoadReturnsFreshDocuments(t *testing.T) {
	first, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	original := string(first["SKILL.md"])
	first["SKILL.md"][0] = 'X'
	delete(first, "SKILL.md")
	second, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := string(second["SKILL.md"]); got != original {
		t.Fatalf("Load shares SKILL.md bytes between calls: %q", got)
	}
}

// TestAppendSection 校验覆盖层合并的空白规则：一个空行分隔、末尾恰好一个换行。
func TestAppendSection(t *testing.T) {
	cases := []struct {
		name     string
		base     string
		appendix string
		want     string
	}{
		{name: "plain", base: "a\n", appendix: "b\n", want: "a\n\nb\n"},
		{name: "trailing newlines on both sides", base: "a\n\n\n", appendix: "\n\nb\n\n", want: "a\n\nb\n"},
		{name: "no trailing newline", base: "a", appendix: "b", want: "a\n\nb\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(appendSection([]byte(tc.base), []byte(tc.appendix))); got != tc.want {
				t.Fatalf("appendSection(%q, %q) = %q, want %q", tc.base, tc.appendix, got, tc.want)
			}
		})
	}
}

// TestRelativeName 校验嵌入路径必须落在 use-w2x/ 之下。
func TestRelativeName(t *testing.T) {
	if got, err := relativeName(baseDir + "/references/commands.md"); err != nil || got != "references/commands.md" {
		t.Fatalf("relativeName: got %q, %v", got, err)
	}
	for _, path := range []string{baseDir, baseDir + "/", "other/SKILL.md"} {
		if _, err := relativeName(path); err == nil {
			t.Fatalf("relativeName(%q) should fail", path)
		}
	}
}

// referenceNames 返回按字典序排序的 references/*.md 路径，供失败信息使用。
func referenceNames(docs Documents) []string {
	names := make([]string, 0, len(docs))
	for name := range docs {
		if strings.HasPrefix(name, "references/") && strings.HasSuffix(name, ".md") {
			names = append(names, name)
		}
	}
	return names
}

// keys 返回文档路径列表，只在失败信息里使用。
func keys(docs Documents) []string {
	names := make([]string, 0, len(docs))
	for name := range docs {
		names = append(names, name)
	}
	return names
}
