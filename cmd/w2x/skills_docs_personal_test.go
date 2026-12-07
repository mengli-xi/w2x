//go:build personal

package main

import (
	"strings"
	"testing"

	"w2x/internal/protocol"
)

// TestPersonalSkillOverlayIsBundled 断言 personal 产物真的带上覆盖层，并且能通过 skills get 读出来。
//
// 与 distribution 的字节搜索互为对照：一边证明没有编进去，一边证明编进去了。占位正文由 WP5
// 重写，这里只固定“覆盖层存在且可读”这一结构事实。
func TestPersonalSkillOverlayIsBundled(t *testing.T) {
	docs := loadSkillDocuments(t)
	feedback, ok := docs["references/feedback.md"]
	if !ok {
		t.Fatalf("personal build is missing references/feedback.md: %v", sortedDocumentNames(docs))
	}
	if !strings.Contains(string(feedback), overlayProbeMarker) {
		t.Fatal("personal feedback reference lost the overlay probe marker")
	}
	if !strings.Contains(string(docs["SKILL.md"]), overlayProbeMarker) {
		t.Fatal("personal SKILL.md is missing the appended overlay section")
	}
	skillBody := string(docs["SKILL.md"])
	for _, want := range []string{
		"## 反馈（个人版）",
		"`PASS` / `FAIL` / `INCONCLUSIVE`",
		"w2x feedback --file -",
		"FILTER_REGEX_UNSUPPORTED",
		"personal/whistle/samples.ndjson",
	} {
		if !strings.Contains(skillBody, want) {
			t.Fatalf("personal SKILL.md is missing %q", want)
		}
	}
	stdout, stderr, code := runSpecCLI(t, "skills", "get", "--file", "references/feedback.md", "--format", "text")
	if code != protocol.ExitOK || stderr != "" {
		t.Fatalf("skills get --file references/feedback.md: code=%d stderr=%q", code, stderr)
	}
	if stdout != string(feedback) {
		t.Fatal("personal feedback reference text output is not the bundled body")
	}
}
