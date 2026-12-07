package skills

import (
	"strings"
	"testing"
)

// TestEntryPointUsesCurrentFlavor 固定整个模板，并从当前 flavor 真正嵌入的文档核对 frontmatter。
// make check 分别在 distribution/personal 下执行，入口不得带完整正文或 personal 追加节。
func TestEntryPointUsesCurrentFlavor(t *testing.T) {
	docs, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	got, err := EntryPoint(docs)
	if err != nil {
		t.Fatal(err)
	}
	header, _, _ := strings.Cut(string(docs[DefaultFile]), "\n---\n")
	want := header + "\n---\n\n# 使用 w2x\n\n这是发现入口。完整指南随当前安装的 w2x 提供；先读取指南，再按用户授权操作。\n\n```bash\ncommand -v w2x\nw2x skills get --format text\nw2x skills get --file references/<文件>.md --format text\n```\n\nw2x 不在 PATH 或报 unknown command 时，提示用户安装或升级 w2x；停止操作，不猜命令或安装渠道。\n"
	if string(got) != want {
		t.Fatalf("entry point differs:\n%s", got)
	}
}

func TestEntryPointRejectsBrokenEmbeddedMetadata(t *testing.T) {
	for _, raw := range []string{"", "---\nname: use-w2x", "---\nname: other\ndescription: test\n---\n", "---\nname: use-w2x\ndescription: |\n  multiline\n---\n", "---\nname: use-w2x\nname: use-w2x\ndescription: test\n---\n"} {
		if _, err := EntryPoint(Documents{DefaultFile: []byte(raw)}); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
	docs := Documents{DefaultFile: []byte("---\ndescription: custom trigger\nname: use-w2x\n---\nnot copied")}
	got, err := EntryPoint(docs)
	if err != nil || !strings.Contains(string(got), "description: custom trigger\n") || strings.Contains(string(got), "not copied") {
		t.Fatalf("%s %v", got, err)
	}
}
