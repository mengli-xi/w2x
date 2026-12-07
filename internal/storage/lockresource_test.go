package storage

import (
	"encoding/json"
	"testing"
)

func TestLockResourceCanonicalJSON(t *testing.T) {
	tests := []struct {
		resource LockResource
		want     string
	}{
		{SessionLockResource(v4SessionID), `{"kind":"session","sessionId":"` + v4SessionID + `"}`},
		{SessionNameLockResource(testSessionName), `{"kind":"session-name","name":"` + testSessionName + `"}`},
		{AttachmentsLockResource(), `{"kind":"attachments"}`},
		{KillAuditLockResource(), `{"kind":"kill-audit"}`},
		// feedback 预算锁是 personal 独占的本地存储锁，canonical 形状与其他无动态段的锁一致。
		{FeedbackBudgetLockResource(), `{"kind":"feedback-budget"}`},
	}
	for _, test := range tests {
		data, err := json.Marshal(test.resource)
		if err != nil {
			t.Fatalf("marshal %v: %v", test.resource, err)
		}
		if string(data) != test.want {
			t.Fatalf("json = %s, want %s", data, test.want)
		}
		var parsed LockResource
		if err := json.Unmarshal(data, &parsed); err != nil {
			t.Fatalf("unmarshal %s: %v", data, err)
		}
		if !parsed.Equal(test.resource) {
			t.Fatalf("round trip = %+v", parsed)
		}
	}
}

func TestLockResourceUnmarshalRejectsInvalidDocuments(t *testing.T) {
	tests := []string{
		`{"kind":"session"}`,                                                      // 缺动态段
		`{"kind":"session","sessionId":"not-a-uuid"}`,                             // 非法 UUID
		`{"kind":"session","sessionId":"` + v4SessionID + `","name":"ios"}`,       // 混合动态段
		`{"kind":"attachments","name":"ios"}`,                                     // 不该带动态段
		`{"kind":"unknown"}`,                                                      // 未知 kind
		`{"kind":"attachments","kind":"kill-audit"}`,                              // 重复 key
		`{"kind":"attachments","extra":true}`,                                     // 未知字段
		`{"kind":"attachments"} {}`,                                               // 尾随内容
		`[]`,                                                                      // 不是对象
		`{"kind":"attachments","sessionId":""}`,                                   // 冗余动态段（空值同样拒绝）
		`{"kind":"attachments","name":""}`,                                        // 冗余动态段（空值同样拒绝）
		`{"kind":"kill-audit","sessionId":"","name":""}`,                          // 冗余动态段（空值同样拒绝）
		`{"kind":"feedback-budget","sessionId":""}`,                               // 冗余动态段（空值同样拒绝）
		`{"kind":"feedback-budget","name":"x"}`,                                   // 未声明动态段的 kind
		`{"kind":"session","sessionId":"` + v4SessionID + `","name":""}`,          // 未声明 name 的 kind
		`{"kind":"session-name","sessionId":"","name":"` + testSessionName + `"}`, // 未声明 sessionId 的 kind
	}
	for _, document := range tests {
		var resource LockResource
		if err := json.Unmarshal([]byte(document), &resource); err == nil {
			t.Fatalf("unmarshal accepted %s", document)
		}
	}
}

// TestLockResourceRejectsRedundantDynamicSegments 要求每种 kind 只允许自己的字段出现。
//
// 判定必须按“字段是否出现”而不是“字段是否为空”：`{"kind":"attachments","sessionId":""}` 尽管语义上
// 等价于不带动态段，但它让 owner 与锁路径的一致性出现多种写法，必须拒绝。
func TestLockResourceRejectsRedundantDynamicSegments(t *testing.T) {
	documents := []string{
		`{"kind":"attachments","sessionId":""}`,
		`{"kind":"attachments","name":""}`,
		`{"kind":"kill-audit","sessionId":"","name":""}`,
		`{"kind":"feedback-budget","sessionId":"` + v4SessionID + `"}`,
		`{"kind":"session","sessionId":"` + v4SessionID + `","name":""}`,
		`{"kind":"session-name","name":"` + testSessionName + `","sessionId":""}`,
	}
	for _, document := range documents {
		var resource LockResource
		if err := json.Unmarshal([]byte(document), &resource); err == nil {
			t.Fatalf("unmarshal accepted redundant dynamic segment %s", document)
		}
	}
	// 反向保证：拒绝冗余字段不能把合法文档一起拒掉。
	for _, canonical := range []string{
		`{"kind":"session","sessionId":"` + v4SessionID + `"}`,
		`{"kind":"session-name","name":"` + testSessionName + `"}`,
		`{"kind":"attachments"}`,
		`{"kind":"kill-audit"}`,
		`{"kind":"feedback-budget"}`,
	} {
		var resource LockResource
		if err := json.Unmarshal([]byte(canonical), &resource); err != nil {
			t.Fatalf("unmarshal rejected canonical document %s: %v", canonical, err)
		}
	}
}

func TestLockResourceValidate(t *testing.T) {
	if err := AttachmentsLockResource().Validate(); err != nil {
		t.Fatalf("attachments: %v", err)
	}
	if err := (LockResource{Kind: LockResourceSession, SessionID: v4SessionID}).Validate(); err != nil {
		t.Fatalf("session: %v", err)
	}
	if err := (LockResource{Kind: LockResourceSessionName, Name: testSessionName}).Validate(); err != nil {
		t.Fatalf("session-name: %v", err)
	}
	if err := (LockResource{Kind: LockResourceSession}).Validate(); err == nil {
		t.Fatal("session without id accepted")
	}
	if err := (LockResource{Kind: LockResourceKillAudit, Name: "x"}).Validate(); err == nil {
		t.Fatal("kill-audit with name accepted")
	}
	if err := FeedbackBudgetLockResource().Validate(); err != nil {
		t.Fatalf("feedback-budget: %v", err)
	}
	if err := (LockResource{Kind: LockResourceFeedbackBudget, SessionID: v4SessionID}).Validate(); err == nil {
		t.Fatal("feedback-budget with session id accepted")
	}
}

func TestLockResourceRejectsCaseVariantKeys(t *testing.T) {
	// LockResource 自己负责精确匹配：它调用 storage.DecodeStrictJSON，因此大小写变体同样被拒绝。
	documents := []string{
		`{"Kind":"attachments"}`,
		`{"KIND":"attachments"}`,
		`{"kind":"attachments","Kind":"kill-audit"}`,
		`{"kind":"session","SessionID":"` + v4SessionID + `"}`,
		`{"kind":"session-name","NAME":"ios-login"}`,
	}
	for _, document := range documents {
		var resource LockResource
		if err := json.Unmarshal([]byte(document), &resource); err == nil {
			t.Fatalf("unmarshal accepted case-variant document %s", document)
		}
	}
}
