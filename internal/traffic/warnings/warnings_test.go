package warnings

import (
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/traffic/capture"
)

// makeCapture 构造只带聚合所需事实的 capture。
func makeCapture(id string, state capture.State, tunnel bool, reasons []capture.Reason, issues ...capture.MetadataIssue) capture.Capture {
	return capture.Capture{
		TrafficID:      id,
		State:          state,
		Tunnel:         tunnel,
		Completeness:   capture.FreezeCompleteness(false, reasons),
		MetadataIssues: issues,
	}
}

func warningByCode(warnings []protocol.Warning, code string) (protocol.Warning, bool) {
	for _, warning := range warnings {
		if warning.Code == code {
			return warning, true
		}
	}
	return protocol.Warning{}, false
}

// TestAggregateEmptyInput 覆盖没有匹配项时不产生 warning。
func TestAggregateEmptyInput(t *testing.T) {
	if got := Aggregate(nil, nil, ""); len(got) != 0 {
		t.Fatalf("warnings = %+v, want none", got)
	}
}

// TestAggregateTruncationWarnings 覆盖 reason 到 warning 的闭合映射与计数。
func TestAggregateTruncationWarnings(t *testing.T) {
	captures := []capture.Capture{
		makeCapture("a", capture.StateIncomplete, false, []capture.Reason{
			capture.ReasonRequestHeadersTruncated,
			capture.ReasonRequestBodyTruncated,
			capture.ReasonRulesTruncated,
			capture.ReasonCaptureLimit,
		}),
		makeCapture("b", capture.StateIncomplete, false, []capture.Reason{
			capture.ReasonResponseHeadersTruncated,
			capture.ReasonResponseBodyTruncated,
		}),
		// 同一 trafficId 的重复 reason 只计一次。
		makeCapture("a", capture.StateIncomplete, false, []capture.Reason{
			capture.ReasonRequestHeadersTruncated,
		}),
	}
	warnings := Aggregate(captures, []string{"b", "c"}, "matched-distinct-traffic-id")

	headers, ok := warningByCode(warnings, CodeHeadersTruncated)
	if !ok {
		t.Fatalf("warnings = %+v", warnings)
	}
	if headers.Details["requestAffectedCount"] != 1 || headers.Details["responseAffectedCount"] != 1 {
		t.Fatalf("headers details = %+v", headers.Details)
	}
	if headers.Details["countScope"] != "matched-distinct-traffic-id" {
		t.Fatalf("countScope = %v", headers.Details["countScope"])
	}

	body, ok := warningByCode(warnings, CodeBodyTruncated)
	if !ok || body.Details["requestAffectedCount"] != 1 || body.Details["responseAffectedCount"] != 1 {
		t.Fatalf("body warning = %+v ok = %v", body, ok)
	}

	rules, ok := warningByCode(warnings, CodeRulesTruncated)
	if !ok || rules.Details["affectedCount"] != 1 {
		t.Fatalf("rules warning = %+v ok = %v", rules, ok)
	}

	captureLimited, ok := warningByCode(warnings, CodeCaptureTruncated)
	if !ok || captureLimited.Details["affectedCount"] != 1 {
		t.Fatalf("capture warning = %+v ok = %v", captureLimited, ok)
	}

	projection, ok := warningByCode(warnings, CodeProjectionTruncated)
	if !ok || projection.Details["affectedCount"] != 2 {
		t.Fatalf("projection warning = %+v ok = %v", projection, ok)
	}

	if _, ok := warningByCode(warnings, CodeMetadataTruncated); ok {
		t.Fatal("metadata warning emitted without a metadata reason")
	}
}

// TestAggregateMetadataWarning 覆盖 metadata issue 归因、顺序与 unattributed 计数。
func TestAggregateMetadataWarning(t *testing.T) {
	captures := []capture.Capture{
		makeCapture("a", capture.StateIncomplete, false, []capture.Reason{capture.ReasonMetadataTruncated},
			capture.MetadataIssue{Field: capture.IssueFieldURL, Reason: capture.IssueSizeLimit},
			capture.MetadataIssue{Field: capture.IssueFieldStatusCode, Reason: capture.IssueInvalidValue},
		),
		makeCapture("b", capture.StateIncomplete, false, []capture.Reason{capture.ReasonMetadataMissing},
			capture.MetadataIssue{Field: capture.IssueFieldURL, Reason: capture.IssueSizeLimit},
		),
		// 只有 completeness reason、没有 issue 明细的旧记录进入 unattributed。
		makeCapture("c", capture.StateIncomplete, false, []capture.Reason{capture.ReasonMetadataTruncated}),
	}
	warnings := Aggregate(captures, nil, ScopeDetailItem)

	warning, ok := warningByCode(warnings, CodeMetadataTruncated)
	if !ok {
		t.Fatalf("warnings = %+v", warnings)
	}
	if warning.Details["affectedCount"] != 3 || warning.Details["unattributedCount"] != 1 {
		t.Fatalf("details = %+v", warning.Details)
	}
	issues, ok := warning.Details["issues"].([]metadataIssueDetail)
	if !ok {
		t.Fatalf("issues type = %T", warning.Details["issues"])
	}
	want := []metadataIssueDetail{
		{Field: capture.IssueFieldURL, Reason: capture.IssueSizeLimit, AffectedCount: 2},
		{Field: capture.IssueFieldStatusCode, Reason: capture.IssueInvalidValue, AffectedCount: 1},
	}
	if len(issues) != len(want) {
		t.Fatalf("issues = %+v", issues)
	}
	for index, detail := range issues {
		if detail != want[index] {
			t.Fatalf("issues[%d] = %+v, want %+v", index, detail, want[index])
		}
	}
}

// TestAggregateHTTPSNotDecrypted 覆盖 CONNECT-only 诊断的三种结论。
func TestAggregateHTTPSNotDecrypted(t *testing.T) {
	t.Run("all aborted", func(t *testing.T) {
		captures := []capture.Capture{
			makeCapture("a", capture.StateAborted, true, nil),
			makeCapture("b", capture.StateAborted, true, nil),
		}
		warning, ok := warningByCode(Aggregate(captures, nil, ""), CodeHTTPSNotDecrypted)
		if !ok {
			t.Fatal("warning missing")
		}
		if warning.Details["affectedCount"] != 2 || warning.Details["abortedCount"] != 2 {
			t.Fatalf("details = %+v", warning.Details)
		}
		checks, _ := warning.Details["checks"].([]string)
		if len(checks) != 2 || checks[0] != "ca-trust" || checks[1] != "certificate-pinning" {
			t.Fatalf("checks = %v", checks)
		}
	})

	t.Run("connected without decrypted requests", func(t *testing.T) {
		connected := makeCapture("a", capture.StateComplete, true, nil)
		status := 200
		connected.Status = &status
		warning, ok := warningByCode(Aggregate([]capture.Capture{connected}, nil, ""), CodeHTTPSNotDecrypted)
		if !ok {
			t.Fatal("warning missing")
		}
		checks, _ := warning.Details["checks"].([]string)
		if len(checks) != 2 || checks[0] != "connection-reuse" || checks[1] != "https-intercept" {
			t.Fatalf("checks = %v", checks)
		}
	})

	t.Run("neither aborted nor connected", func(t *testing.T) {
		warning, ok := warningByCode(Aggregate([]capture.Capture{makeCapture("a", capture.StateIncomplete, true, nil)}, nil, ""), CodeHTTPSNotDecrypted)
		if !ok {
			t.Fatal("warning missing")
		}
		checks, ok := warning.Details["checks"].([]string)
		if !ok || len(checks) != 0 {
			t.Fatalf("checks = %v", checks)
		}
	})

	t.Run("mixed traffic is not a CONNECT-only observation", func(t *testing.T) {
		captures := []capture.Capture{
			makeCapture("a", capture.StateAborted, true, nil),
			makeCapture("b", capture.StateComplete, false, nil),
		}
		if _, ok := warningByCode(Aggregate(captures, nil, ""), CodeHTTPSNotDecrypted); ok {
			t.Fatal("warning emitted for mixed methods")
		}
	})
}

// TestAggregateKeepsPlainMissingReasonsQuiet 覆盖“缺失”类 reason 不发 warning。
//
// body-/headers-/rules-missing 只进入 completeness：它们说明该字段没有来源，但既不是容量
// 截断，也不改变 Agent 对已取得字段的验收方式。
func TestAggregateKeepsPlainMissingReasonsQuiet(t *testing.T) {
	captures := []capture.Capture{
		makeCapture("a", capture.StateIncomplete, false, []capture.Reason{
			capture.ReasonBodyMissing,
			capture.ReasonHeadersMissing,
			capture.ReasonRulesMissing,
		}),
	}
	warnings := Aggregate(captures, nil, "")
	if len(warnings) != 0 {
		t.Fatalf("warnings = %+v, want none for plain missing reasons", warnings)
	}
}

// mergeWarnings 是测试内的去重辅助：生产代码不再合并两组 warning（每个命令只产生一组），
// 这里保留同一算法验证“同 code 只保留首次出现”的性质。
func mergeWarnings(primary, secondary []protocol.Warning) []protocol.Warning {
	seen := make(map[string]bool, len(primary)+len(secondary))
	merged := make([]protocol.Warning, 0, len(primary)+len(secondary))
	for _, warning := range append(append([]protocol.Warning{}, primary...), secondary...) {
		if seen[warning.Code] {
			continue
		}
		seen[warning.Code] = true
		merged = append(merged, warning)
	}
	return merged
}

// TestMergeDedupesByCode 覆盖同 code 只保留首次出现。
func TestMergeDedupesByCode(t *testing.T) {
	primary := []protocol.Warning{{Code: CodeBodyTruncated, Message: "first"}}
	secondary := []protocol.Warning{
		{Code: CodeBodyTruncated, Message: "second"},
		{Code: CodeHeadersTruncated, Message: "third"},
	}
	merged := mergeWarnings(primary, secondary)
	if len(merged) != 2 {
		t.Fatalf("merged = %+v", merged)
	}
	if merged[0].Message != "first" || merged[1].Code != CodeHeadersTruncated {
		t.Fatalf("merged = %+v", merged)
	}
}
