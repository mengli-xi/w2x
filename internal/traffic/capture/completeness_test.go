package capture

import "testing"

// TestReasonVocabularyIsClosedAndOrdered 固定闭合集合的内容与顺序。
func TestReasonVocabularyIsClosedAndOrdered(t *testing.T) {
	want := []Reason{
		"body-missing",
		"headers-missing",
		"rules-missing",
		"metadata-missing",
		"request-headers-truncated",
		"response-headers-truncated",
		"request-body-truncated",
		"response-body-truncated",
		"rules-truncated",
		"metadata-truncated",
		"capture-limit",
		"projection-limit",
	}
	got := append([]Reason(nil), reasons[:]...)
	if len(got) != len(want) {
		t.Fatalf("reasons = %v", got)
	}
	for index, reason := range got {
		if reason != want[index] {
			t.Fatalf("reasons[%d] = %q, want %q", index, reason, want[index])
		}
	}
}

// TestFreezeCompletenessDedupesInClosedOrder 检查去重与固定顺序。
func TestFreezeCompletenessDedupesInClosedOrder(t *testing.T) {
	frozen := FreezeCompleteness(true, []Reason{
		ReasonProjectionLimit,
		ReasonBodyMissing,
		ReasonProjectionLimit,
	})
	if frozen.Complete {
		t.Fatal("Complete = true, want false when reasons exist")
	}
	if len(frozen.Reasons) != 2 || frozen.Reasons[0] != ReasonBodyMissing || frozen.Reasons[1] != ReasonProjectionLimit {
		t.Fatalf("Reasons = %v", frozen.Reasons)
	}
	if frozen.Reasons == nil {
		t.Fatal("Reasons must be a non-nil slice so JSON encodes []")
	}

	empty := FreezeCompleteness(true, nil)
	if !empty.Complete || len(empty.Reasons) != 0 || empty.Reasons == nil {
		t.Fatalf("empty completeness = %+v", empty)
	}

	incomplete := FreezeCompleteness(false, nil)
	if incomplete.Complete {
		t.Fatal("Complete = true for an explicitly incomplete collection")
	}
}

// TestCompletenessAddKeepsCompleteFalse 检查追加 reason 会让 complete 变 false。
func TestCompletenessAddKeepsCompleteFalse(t *testing.T) {
	base := FreezeCompleteness(true, nil)
	added := base.Add(ReasonRulesTruncated)
	if added.Complete {
		t.Fatal("Complete = true after adding a reason")
	}
	if len(added.Reasons) != 1 || added.Reasons[0] != ReasonRulesTruncated {
		t.Fatalf("Reasons = %v", added.Reasons)
	}
	if !base.Complete {
		t.Fatal("Add mutated the receiver")
	}

	already := FreezeCompleteness(false, nil)
	unchanged := already.Add()
	if unchanged.Complete || len(unchanged.Reasons) != 0 {
		t.Fatalf("Add() = %+v", unchanged)
	}

	duplicate := FreezeCompleteness(false, []Reason{ReasonBodyMissing}).Add(ReasonBodyMissing, ReasonHeadersMissing)
	if len(duplicate.Reasons) != 2 || duplicate.Reasons[0] != ReasonBodyMissing || duplicate.Reasons[1] != ReasonHeadersMissing {
		t.Fatalf("Reasons = %v", duplicate.Reasons)
	}
}

// TestMetadataIssueVocabulary 覆盖 issue 闭合集合的内容与顺序。
func TestMetadataIssueVocabulary(t *testing.T) {
	fields := IssueFields()
	if len(fields) != 15 {
		t.Fatalf("IssueFields() = %v", fields)
	}
	if fields[0] != IssueFieldURL || fields[14] != IssueFieldTiming {
		t.Fatalf("IssueFields() order = %v", fields)
	}
	reasons := IssueReasons()
	wantReasons := []MetadataIssueReason{
		IssueSizeLimit,
		IssueEntryLimit,
		IssueInvalidType,
		IssueInvalidValue,
		IssueNonMonotonic,
	}
	if len(reasons) != len(wantReasons) {
		t.Fatalf("IssueReasons() = %v", reasons)
	}
	for index, reason := range reasons {
		if reason != wantReasons[index] {
			t.Fatalf("IssueReasons()[%d] = %q", index, reason)
		}
	}
}

// TestSortedIssuesUsesFixedOrder 检查归因按固定字段/原因顺序输出，而不是按发现顺序。
func TestSortedIssuesUsesFixedOrder(t *testing.T) {
	issues := []MetadataIssue{
		{Field: IssueFieldTiming, Reason: IssueEntryLimit},
		{Field: IssueFieldURL, Reason: IssueInvalidType},
		{Field: IssueFieldURL, Reason: IssueSizeLimit},
	}
	sorted := sortedIssues(issues)
	if len(sorted) != 3 {
		t.Fatalf("sorted = %+v", sorted)
	}
	// 固定顺序是「字段优先、原因按 size-limit→entry-limit→invalid-type→…」。
	if sorted[0] != issues[2] {
		t.Fatalf("sorted[0] = %+v, want url size-limit first", sorted[0])
	}
	if sorted[1] != issues[1] {
		t.Fatalf("sorted[1] = %+v", sorted[1])
	}
	if sorted[2] != issues[0] {
		t.Fatalf("sorted[2] = %+v", sorted[2])
	}
	if sortedIssues(nil) != nil {
		t.Fatal("sortedIssues(nil) must stay nil so JSON omits the key")
	}
}
