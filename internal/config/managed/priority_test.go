package managed

import (
	"strings"
	"testing"

	"w2x/internal/config/rules"
	"w2x/internal/config/values"
)

func TestRenderPriorityAndWriteSequenceInBothScopes(t *testing.T) {
	set, err := rules.NewSet([]rules.Rule{
		{Name: "a", Value: "a", Priority: 500, Sequence: 3},
		{Name: "z", Value: "z", Priority: 500, Sequence: 1},
		{Name: "high", Value: "high", Priority: 999, Sequence: 2},
		{Name: "low", Value: "low", Priority: 0, Sequence: 4},
	})
	if err != nil {
		t.Fatal(err)
	}
	session, err := RenderSessionBody(set, values.Set{})
	if err != nil {
		t.Fatal(err)
	}
	record, err := RenderRecordBody(set, values.Set{}, "login")
	if err != nil {
		t.Fatal(err)
	}
	const expected = "# @w2x:rule name=high\nhigh\n# @w2x:end name=high\n\n# @w2x:rule name=z\nz\n# @w2x:end name=z\n\n# @w2x:rule name=a\na\n# @w2x:end name=a\n\n# @w2x:rule name=low\nlow\n# @w2x:end name=low\n"
	if record != expected || session != "* enable://intercept\n\n"+expected {
		t.Fatalf("session=%q record=%q", session, record)
	}
	// canonical 数组次序不参与生效排序；元数据相同，编码/渲染仍逐字节确定。
	set.Rules[0], set.Rules[3] = set.Rules[3], set.Rules[0]
	again, err := RenderRecordBody(set, values.Set{}, "login")
	if err != nil || again != record {
		t.Fatalf("%q %v", again, err)
	}
	if strings.Contains(record, "priority=") {
		t.Fatal("marker wire unexpectedly changed")
	}
}
