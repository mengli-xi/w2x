package rules

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"w2x/internal/config"
)

// TestLegacyNearLimitMutations 用旧 name/value 数组构造接近 1 MiB 的已落盘内容。
// 迁移增加的排序元数据不得阻止编辑；新增用户内容仍受同一容量上限约束。
func TestLegacyNearLimitMutations(t *testing.T) {
	type legacyRule struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	}
	legacy := make([]legacyRule, 17)
	for i := range legacy {
		legacy[i] = legacyRule{Name: fmt.Sprintf("r%02d", i), Value: strings.Repeat("x", 65000)}
	}
	legacy[16].Value = "x"
	encoded, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	maximum := config.DefaultLimits().Rules.RuleSetBytes
	legacy[16].Value += strings.Repeat("x", maximum-len(encoded)-1)
	encoded, err = json.Marshal(legacy)
	if err != nil || len(encoded) != maximum-1 {
		t.Fatalf("bytes=%d err=%v", len(encoded), err)
	}
	var decoded []Rule
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	current, err := UpgradeLegacy(decoded)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func() (Mutation, error)
	}{
		{"remove", func() (Mutation, error) { return Remove(current, "r00") }},
		{"clear", func() (Mutation, error) { return Clear(current) }},
		{"update", func() (Mutation, error) { return Update(current, Rule{Name: "r00", Value: strings.Repeat("y", 65000)}) }},
		{"replace", func() (Mutation, error) {
			return Apply(current, mustSet(t, []Rule{{Name: "small", Value: "small"}}), ApplyReplace)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if m, err := tc.mutate(); err != nil || !m.Changed {
				t.Fatalf("changed=%v err=%v", m.Changed, err)
			}
		})
	}
	t.Run("add exceeds user limit", func(t *testing.T) {
		_, err := Add(current, Rule{Name: "extra", Value: "x"})
		if err == nil || stableError(t, err).Code != CodeLimitExceeded {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("add after removal", func(t *testing.T) {
		removed, err := Remove(current, "r00")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Add(removed.Set, Rule{Name: "extra", Value: "x"}); err != nil {
			t.Fatal(err)
		}
	})
}
