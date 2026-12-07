package capture

import (
	"strings"
	"testing"
)

// TestHeaderLimits 覆盖 headers 的条目、名字、value、整块与类型上限。
func TestHeaderLimits(t *testing.T) {
	base := DefaultLimits()

	t.Run("entries per side", func(t *testing.T) {
		limits := base
		limits.Headers.EntriesPerSide = 2
		source := completedSource()
		source.Request.Headers = headerSource(
			hf("x-a", "1"), hf("x-b", "2"), hf("x-c", "3"),
		)
		capture := mustNormalizeWith(t, source, limits)

		if len(capture.Request.Headers.Entries) != 2 {
			t.Fatalf("entries = %+v, want the first two", capture.Request.Headers.Entries)
		}
		if !capture.Request.Headers.Truncated {
			t.Fatal("Truncated = false")
		}
		if capture.Request.Headers.State != HeaderAvailable {
			t.Fatalf("state = %q", capture.Request.Headers.State)
		}
		if !hasReason(capture.Completeness, ReasonRequestHeadersTruncated) {
			t.Fatalf("Reasons = %v", capture.Completeness.Reasons)
		}
	})

	t.Run("repeated value counts separately", func(t *testing.T) {
		limits := base
		limits.Headers.EntriesPerSide = 2
		source := completedSource()
		source.Request.Headers = headerSource(hf("accept", "a", "b", "c"))
		capture := mustNormalizeWith(t, source, limits)

		if len(capture.Request.Headers.Entries) != 2 {
			t.Fatalf("entries = %+v, want two values", capture.Request.Headers.Entries)
		}
		if capture.Request.Headers.Entries[0].Value != "a" || capture.Request.Headers.Entries[1].Value != "b" {
			t.Fatalf("entries = %+v, want the observed value prefix", capture.Request.Headers.Entries)
		}
	})

	t.Run("value bytes", func(t *testing.T) {
		limits := base
		limits.Headers.ValueBytes = 4
		source := completedSource()
		source.Request.Headers = headerSource(hf("x-a", "12345"))
		capture := mustNormalizeWith(t, source, limits)

		if len(capture.Request.Headers.Entries) != 0 || !capture.Request.Headers.Truncated {
			t.Fatalf("entries = %+v, truncated = %v", capture.Request.Headers.Entries, capture.Request.Headers.Truncated)
		}
	})

	t.Run("block bytes", func(t *testing.T) {
		limits := base
		// 一条 "x-a: 1234567890" 计 3+4+10=17 字节，第二条会把整块顶过 20。
		limits.Headers.BlockBytesPerSide = 20
		source := completedSource()
		source.Request.Headers = headerSource(hf("x-a", "1234567890"), hf("x-b", "1"))
		capture := mustNormalizeWith(t, source, limits)

		if len(capture.Request.Headers.Entries) != 1 || !capture.Request.Headers.Truncated {
			t.Fatalf("entries = %+v, truncated = %v", capture.Request.Headers.Entries, capture.Request.Headers.Truncated)
		}
	})

	t.Run("name bytes", func(t *testing.T) {
		limits := base
		limits.Headers.NameBytes = 3
		source := completedSource()
		source.Request.Headers = headerSource(hf("x-long-name", "1"))
		capture := mustNormalizeWith(t, source, limits)

		if len(capture.Request.Headers.Entries) != 0 || !capture.Request.Headers.Truncated {
			t.Fatalf("entries = %+v, truncated = %v", capture.Request.Headers.Entries, capture.Request.Headers.Truncated)
		}
	})

	t.Run("invalid name stops the prefix", func(t *testing.T) {
		source := completedSource()
		source.Request.Headers = headerSource(hf("x-a", "1"), hf("bad name", "2"), hf("x-c", "3"))
		capture := mustNormalize(t, source)

		if len(capture.Request.Headers.Entries) != 1 || !capture.Request.Headers.Truncated {
			t.Fatalf("entries = %+v, truncated = %v", capture.Request.Headers.Entries, capture.Request.Headers.Truncated)
		}
	})

	t.Run("empty value array is not truncation", func(t *testing.T) {
		source := completedSource()
		source.Request.Headers = headerSource(hf("x-a", "1"), hf("x-empty"))
		capture := mustNormalize(t, source)

		if len(capture.Request.Headers.Entries) != 1 {
			t.Fatalf("entries = %+v", capture.Request.Headers.Entries)
		}
		if capture.Request.Headers.Truncated {
			t.Fatal("an empty value array must not mark the block truncated")
		}
	})

	t.Run("invalid value type", func(t *testing.T) {
		source := completedSource()
		source.Request.Headers = headerSource(
			hf("x-a", "1"),
			HeaderField{Name: "x-b", Invalid: true},
			hf("x-c", "3"),
		)
		capture := mustNormalize(t, source)

		if len(capture.Request.Headers.Entries) != 1 || !capture.Request.Headers.Truncated {
			t.Fatalf("entries = %+v, truncated = %v", capture.Request.Headers.Entries, capture.Request.Headers.Truncated)
		}
	})
}

// TestMissingHeaders 覆盖 headers 缺失：请求已结束才算完整性缺口。
func TestMissingHeaders(t *testing.T) {
	source := completedSource()
	source.Request.Headers = HeaderSource{}
	capture := mustNormalize(t, source)

	if capture.Request.Headers.State != HeaderUnavailable {
		t.Fatalf("state = %q", capture.Request.Headers.State)
	}
	if len(capture.Request.Headers.Entries) != 0 || capture.Request.Headers.Truncated {
		t.Fatalf("block = %+v", capture.Request.Headers)
	}
	if !hasReason(capture.Completeness, ReasonHeadersMissing) {
		t.Fatalf("Reasons = %v, want headers-missing", capture.Completeness.Reasons)
	}
}

// TestRawHeaderNamesFallback 覆盖 rawHeaderNames 只覆盖部分名字时仍保留其余原始拼写。
func TestRawHeaderNamesFallback(t *testing.T) {
	source := completedSource()
	source.Request.Headers = namedHeaderSource(
		map[string]string{"host": "Host"},
		hf("host", "api.example.test"),
		hf("X-Custom", "1"),
	)
	capture := mustNormalize(t, source)

	if capture.Request.Headers.Entries[0].OriginalName != "Host" {
		t.Fatalf("original name = %q", capture.Request.Headers.Entries[0].OriginalName)
	}
	if capture.Request.Headers.Entries[1].Name != "x-custom" || capture.Request.Headers.Entries[1].OriginalName != "X-Custom" {
		t.Fatalf("entry = %+v", capture.Request.Headers.Entries[1])
	}
}

// TestTrailerTruncationUsesHeaderReason 覆盖 trailers 复用 headers 的条目上限与 reason。
func TestTrailerTruncationUsesHeaderReason(t *testing.T) {
	limits := DefaultLimits()
	limits.Headers.EntriesPerSide = 1
	source := completedSource()
	source.Response.Trailers = headerSource(hf("x-a", "1"), hf("x-b", "2"))
	capture := mustNormalizeWith(t, source, limits)

	if !capture.Response.Trailers.Truncated {
		t.Fatal("trailers not truncated")
	}
	if !hasReason(capture.Completeness, ReasonResponseHeadersTruncated) {
		t.Fatalf("Reasons = %v", capture.Completeness.Reasons)
	}
}

// TestRulesLimits 覆盖 matchedRules 的条目、字段、单项与总量上限。
func TestRulesLimits(t *testing.T) {
	t.Run("item count", func(t *testing.T) {
		limits := DefaultLimits()
		limits.Rules.Items = 2
		source := completedSource()
		source.Rules.Groups = append(source.Rules.Groups, RuleGroup{Operator: "reqCookies", Top: RuleEntry{File: Str("Default")}})
		capture := mustNormalizeWith(t, source, limits)

		if len(capture.MatchedRules) != 2 {
			t.Fatalf("MatchedRules = %d, want 2", len(capture.MatchedRules))
		}
		if !hasReason(capture.Completeness, ReasonRulesTruncated) {
			t.Fatalf("Reasons = %v", capture.Completeness.Reasons)
		}
	})

	t.Run("list entries count toward the same budget", func(t *testing.T) {
		limits := DefaultLimits()
		limits.Rules.Items = 2
		source := completedSource()
		source.Rules.Groups = []RuleGroup{{
			Operator: "host",
			List:     []RuleEntry{{File: Str("Default")}, {File: Str("Default")}, {File: Str("Default")}},
		}}
		capture := mustNormalizeWith(t, source, limits)

		if len(capture.MatchedRules) != 2 || !hasReason(capture.Completeness, ReasonRulesTruncated) {
			t.Fatalf("MatchedRules = %d, reasons = %v", len(capture.MatchedRules), capture.Completeness.Reasons)
		}
	})

	t.Run("operator bytes", func(t *testing.T) {
		limits := DefaultLimits()
		limits.Rules.OperatorBytes = 2
		source := completedSource()
		capture := mustNormalizeWith(t, source, limits)

		if len(capture.MatchedRules) != 0 {
			t.Fatalf("MatchedRules = %+v, want none", capture.MatchedRules)
		}
		if !hasReason(capture.Completeness, ReasonRulesTruncated) {
			t.Fatalf("Reasons = %v", capture.Completeness.Reasons)
		}
	})

	t.Run("pattern and raw become null", func(t *testing.T) {
		limits := DefaultLimits()
		limits.Rules.PatternBytes = 2
		limits.Rules.RawBytes = 2
		source := completedSource()
		capture := mustNormalizeWith(t, source, limits)

		if len(capture.MatchedRules) != 3 {
			t.Fatalf("MatchedRules = %d, want all operators kept", len(capture.MatchedRules))
		}
		for _, rule := range capture.MatchedRules {
			if rule.Pattern != nil || rule.Raw != nil {
				t.Fatalf("rule = %+v, want null pattern/raw", rule)
			}
		}
		if !hasReason(capture.Completeness, ReasonRulesTruncated) {
			t.Fatalf("Reasons = %v", capture.Completeness.Reasons)
		}
	})

	t.Run("item bytes drop the whole item", func(t *testing.T) {
		limits := DefaultLimits()
		limits.Rules.ItemBytes = 10
		source := completedSource()
		capture := mustNormalizeWith(t, source, limits)

		if len(capture.MatchedRules) != 0 || !hasReason(capture.Completeness, ReasonRulesTruncated) {
			t.Fatalf("MatchedRules = %d, reasons = %v", len(capture.MatchedRules), capture.Completeness.Reasons)
		}
	})

	t.Run("total bytes stop before the next item", func(t *testing.T) {
		source := completedSource()
		firstItemBytes, err := CanonicalJSONBytes(mustNormalize(t, source).MatchedRules[0])
		if err != nil {
			t.Fatalf("CanonicalJSONBytes() error = %v", err)
		}
		limits := DefaultLimits()
		// 恰好容纳 "[]" + 第一条，第二条会越过上限。
		limits.Rules.TotalBytes = 2 + firstItemBytes
		capture := mustNormalizeWith(t, source, limits)

		if len(capture.MatchedRules) != 1 {
			t.Fatalf("MatchedRules = %d, want 1", len(capture.MatchedRules))
		}
		if !hasReason(capture.Completeness, ReasonRulesTruncated) {
			t.Fatalf("Reasons = %v", capture.Completeness.Reasons)
		}
	})

	t.Run("default item prefix has no off-by-one", func(t *testing.T) {
		limits := DefaultLimits()
		entries := make([]RuleEntry, limits.Rules.Items+1)
		for index := range entries {
			entries[index] = RuleEntry{File: Str("Default"), RawPattern: Str("api.example.test")}
		}
		source := completedSource()
		source.Rules = RulesSource{Present: true, Groups: []RuleGroup{{Operator: "host", List: entries}}}
		capture := mustNormalizeWith(t, source, limits)

		if len(capture.MatchedRules) != limits.Rules.Items {
			t.Fatalf("MatchedRules = %d, want %d", len(capture.MatchedRules), limits.Rules.Items)
		}
		if !hasReason(capture.Completeness, ReasonRulesTruncated) {
			t.Fatalf("Reasons = %v", capture.Completeness.Reasons)
		}
	})

	t.Run("invalid entry still occupies an observed slot", func(t *testing.T) {
		limits := DefaultLimits()
		limits.Rules.Items = 2
		source := completedSource()
		source.Rules.Groups = []RuleGroup{
			{Operator: "host", Top: RuleEntry{Invalid: true}},
			{Operator: "", Top: RuleEntry{}},
			{Operator: "reqHeaders", Top: RuleEntry{File: Str("Default")}},
		}
		capture := mustNormalizeWith(t, source, limits)

		if len(capture.MatchedRules) != 0 {
			t.Fatalf("MatchedRules = %+v, want none: the first two observed entries are unusable", capture.MatchedRules)
		}
		if !hasReason(capture.Completeness, ReasonRulesTruncated) {
			t.Fatalf("Reasons = %v", capture.Completeness.Reasons)
		}
	})
}

// TestMetadataLimitsAndIssues 覆盖元数据字段的归因与降级。
func TestMetadataLimitsAndIssues(t *testing.T) {
	t.Run("url size limit clears url and domain", func(t *testing.T) {
		limits := DefaultLimits()
		limits.Metadata.URLBytes = 8
		source := completedSource()
		capture := mustNormalizeWith(t, source, limits)

		if capture.URL != nil || capture.Domain != nil {
			t.Fatalf("url = %v domain = %v, want both nil", capture.URL, capture.Domain)
		}
		if !hasIssue(capture.MetadataIssues, IssueFieldURL, IssueSizeLimit) {
			t.Fatalf("issues = %+v", capture.MetadataIssues)
		}
		if !hasReason(capture.Completeness, ReasonMetadataTruncated) {
			t.Fatalf("Reasons = %v", capture.Completeness.Reasons)
		}
	})

	t.Run("invalid url keeps the raw value but drops the domain", func(t *testing.T) {
		source := completedSource()
		source.URL = Str("api.example.test")
		capture := mustNormalize(t, source)

		if capture.URL == nil || *capture.URL != "api.example.test" {
			t.Fatalf("url = %v", capture.URL)
		}
		if capture.Domain != nil {
			t.Fatalf("domain = %v, want nil", capture.Domain)
		}
		if !hasIssue(capture.MetadataIssues, IssueFieldURL, IssueInvalidValue) {
			t.Fatalf("issues = %+v", capture.MetadataIssues)
		}
		if !hasReason(capture.Completeness, ReasonMetadataMissing) {
			t.Fatalf("Reasons = %v, want metadata-missing", capture.Completeness.Reasons)
		}
	})

	t.Run("url invalid type", func(t *testing.T) {
		source := completedSource()
		source.URL = Num(1)
		capture := mustNormalize(t, source)
		if !hasIssue(capture.MetadataIssues, IssueFieldURL, IssueInvalidType) {
			t.Fatalf("issues = %+v", capture.MetadataIssues)
		}
	})

	t.Run("ipv6 domain is lowercased", func(t *testing.T) {
		source := completedSource()
		source.URL = Str("https://API.Example.TEST:8443/x")
		capture := mustNormalize(t, source)
		if capture.Domain == nil || *capture.Domain != "api.example.test" {
			t.Fatalf("domain = %v", capture.Domain)
		}
	})

	t.Run("method and protocol invalid type", func(t *testing.T) {
		source := completedSource()
		source.Request.Method = Num(1)
		source.Request.HTTPVersion = Num(2)
		capture := mustNormalize(t, source)

		if capture.Method != nil || capture.Protocol != nil {
			t.Fatalf("method = %v protocol = %v", capture.Method, capture.Protocol)
		}
		if !hasIssue(capture.MetadataIssues, IssueFieldMethod, IssueInvalidType) {
			t.Fatalf("issues = %+v", capture.MetadataIssues)
		}
		if !hasIssue(capture.MetadataIssues, IssueFieldHTTPVersion, IssueInvalidType) {
			t.Fatalf("issues = %+v", capture.MetadataIssues)
		}
	})

	t.Run("error message type and size", func(t *testing.T) {
		source := completedSource()
		source.ErrMsg = Other()
		capture := mustNormalize(t, source)
		if capture.Error != nil || !hasIssue(capture.MetadataIssues, IssueFieldErrorMessage, IssueInvalidType) {
			t.Fatalf("error = %v issues = %+v", capture.Error, capture.MetadataIssues)
		}

		limits := DefaultLimits()
		limits.Metadata.ErrorBytes = 4
		source = completedSource()
		source.ErrMsg = Str("too long")
		capture = mustNormalizeWith(t, source, limits)
		if capture.Error != nil || !hasIssue(capture.MetadataIssues, IssueFieldErrorMessage, IssueSizeLimit) {
			t.Fatalf("error = %v issues = %+v", capture.Error, capture.MetadataIssues)
		}
	})

	t.Run("content type size", func(t *testing.T) {
		limits := DefaultLimits()
		limits.Metadata.ShortStringBytes = 40
		source := completedSource()
		source.Response.Headers = headerSource(hf("content-type", strings.Repeat("x", 41)))
		capture := mustNormalizeWith(t, source, limits)

		if capture.Response.ContentType != nil {
			t.Fatalf("content type = %v, want nil", capture.Response.ContentType)
		}
		if !hasIssue(capture.MetadataIssues, IssueFieldResponseType, IssueSizeLimit) {
			t.Fatalf("issues = %+v", capture.MetadataIssues)
		}
	})

	t.Run("client ip", func(t *testing.T) {
		source := completedSource()
		source.Request.IP = Str("private-value")
		capture := mustNormalize(t, source)
		if capture.ClientIP != nil || !hasIssue(capture.MetadataIssues, IssueFieldClientIP, IssueInvalidValue) {
			t.Fatalf("ip = %v issues = %+v", capture.ClientIP, capture.MetadataIssues)
		}

		source = completedSource()
		source.Request.IP = Num(1)
		capture = mustNormalize(t, source)
		if capture.ClientIP != nil || !hasIssue(capture.MetadataIssues, IssueFieldClientIP, IssueInvalidType) {
			t.Fatalf("ip = %v issues = %+v", capture.ClientIP, capture.MetadataIssues)
		}
	})

	t.Run("status codes", func(t *testing.T) {
		cases := []struct {
			name   string
			status Value
			want   *int
			issue  MetadataIssueReason
		}{
			{name: "numeric string", status: Str("404"), want: intPtr(404)},
			{name: "missing", status: Missing(), want: nil},
			{name: "null", status: Null(), issue: IssueInvalidType},
			{name: "zero", status: Num(0), want: intPtr(0)},
			{name: "out of range", status: Num(1000), issue: IssueInvalidValue},
			{name: "not integer", status: Num(20.5), issue: IssueInvalidValue},
			{name: "illegal string", status: Str("abc"), issue: IssueInvalidValue},
		}
		for _, testCase := range cases {
			t.Run(testCase.name, func(t *testing.T) {
				source := completedSource()
				source.Response.StatusCode = testCase.status
				capture := mustNormalize(t, source)
				if testCase.want == nil {
					if capture.Status != nil {
						t.Fatalf("status = %v, want nil", *capture.Status)
					}
				} else if capture.Status == nil || *capture.Status != *testCase.want {
					t.Fatalf("status = %v, want %d", capture.Status, *testCase.want)
				}
				if testCase.issue == "" {
					if len(capture.MetadataIssues) != 0 {
						t.Fatalf("issues = %+v, want none", capture.MetadataIssues)
					}
					return
				}
				if !hasIssue(capture.MetadataIssues, IssueFieldStatusCode, testCase.issue) {
					t.Fatalf("issues = %+v, want statusCode %s", capture.MetadataIssues, testCase.issue)
				}
			})
		}
	})

	t.Run("timing phases", func(t *testing.T) {
		source := completedSource()
		source.TTFB = Num(2)
		source.DNSTime = Num(1_704_067_200_010)
		source.HTTPSTime = Num(1_704_067_200_015)
		source.RequestTime = Num(1_704_067_200_020)
		source.ResponseTime = Num(1_704_067_200_040)
		capture := mustNormalize(t, source)

		want := []TimingEntry{
			{Name: "ttfb", DurationMs: 2},
			{Name: "dns", DurationMs: 10},
			{Name: "https", DurationMs: 5},
			{Name: "request", DurationMs: 5},
			{Name: "response", DurationMs: 20},
			{Name: "download", DurationMs: 83},
		}
		if len(capture.Timing) != len(want) {
			t.Fatalf("timing = %+v", capture.Timing)
		}
		for index, entry := range capture.Timing {
			if entry != want[index] {
				t.Fatalf("timing[%d] = %+v, want %+v", index, entry, want[index])
			}
		}
	})

	t.Run("non monotonic timestamps are dropped", func(t *testing.T) {
		source := completedSource()
		source.RequestTime = Num(1_704_067_200_020)
		source.ResponseTime = Num(1_704_067_200_010)
		capture := mustNormalize(t, source)

		// 非法 responseTime 被丢弃，但 download 仍相对最后一个合法时间戳计算。
		if len(capture.Timing) != 2 || capture.Timing[0].Name != "request" || capture.Timing[1].Name != "download" {
			t.Fatalf("timing = %+v", capture.Timing)
		}
		if !hasIssue(capture.MetadataIssues, IssueFieldResponseTime, IssueNonMonotonic) {
			t.Fatalf("issues = %+v", capture.MetadataIssues)
		}
	})

	t.Run("timing entry limit", func(t *testing.T) {
		limits := DefaultLimits()
		limits.Metadata.TimingEntries = 1
		source := completedSource()
		source.DNSTime = Num(1_704_067_200_001)
		source.RequestTime = Num(1_704_067_200_002)
		capture := mustNormalizeWith(t, source, limits)

		if len(capture.Timing) != 1 {
			t.Fatalf("timing = %+v", capture.Timing)
		}
		if !hasIssue(capture.MetadataIssues, IssueFieldTiming, IssueEntryLimit) {
			t.Fatalf("issues = %+v", capture.MetadataIssues)
		}
	})

	t.Run("invalid end time keeps the request incomplete", func(t *testing.T) {
		source := completedSource()
		source.EndTime = Str("not-a-finite-millisecond")
		capture := mustNormalize(t, source)

		if capture.EndedAt != nil {
			t.Fatalf("EndedAt = %v, want nil", capture.EndedAt)
		}
		if capture.State != StateIncomplete {
			t.Fatalf("State = %q", capture.State)
		}
		if !hasIssue(capture.MetadataIssues, IssueFieldEndTime, IssueInvalidType) {
			t.Fatalf("issues = %+v", capture.MetadataIssues)
		}
		if !hasReason(capture.Completeness, ReasonMetadataMissing) {
			t.Fatalf("Reasons = %v", capture.Completeness.Reasons)
		}
	})

	t.Run("null end time is not an observed end", func(t *testing.T) {
		source := completedSource()
		source.EndTime = Null()
		capture := mustNormalize(t, source)

		if capture.State != StateInFlight {
			t.Fatalf("State = %q, want in-flight", capture.State)
		}
		if !hasReason(capture.Completeness, ReasonMetadataMissing) {
			t.Fatalf("Reasons = %v, want metadata-missing for an explicit null endTime", capture.Completeness.Reasons)
		}
	})

	t.Run("issue dedupe keeps one field reason pair", func(t *testing.T) {
		source := completedSource()
		source.Request.Method = Other()
		source.TTFB = Num(-1)
		capture := mustNormalize(t, source)
		if len(capture.MetadataIssues) != 2 {
			t.Fatalf("issues = %+v", capture.MetadataIssues)
		}
	})
}

// TestCanonicalJSONBytes 固定 canonical JSON 的结构字节数（不转义 HTML）。
func TestCanonicalJSONBytes(t *testing.T) {
	size, err := CanonicalJSONBytes(struct {
		Raw string `json:"raw"`
	}{Raw: "<a&b>"})
	if err != nil {
		t.Fatalf("CanonicalJSONBytes() error = %v", err)
	}
	want := len(`{"raw":"<a&b>"}`)
	if size != want {
		t.Fatalf("size = %d, want %d", size, want)
	}
}

// TestHeaderNameValid 覆盖 token 字符集合的边界。
func TestHeaderNameValid(t *testing.T) {
	for _, name := range []string{"content-type", "x_a", "X-1", "!#$%&'*+-.^_`|~"} {
		if !headerNameValid(name) {
			t.Fatalf("headerNameValid(%q) = false", name)
		}
	}
	for _, name := range []string{"", "a b", "a:b", "中文", "a\tb"} {
		if headerNameValid(name) {
			t.Fatalf("headerNameValid(%q) = true", name)
		}
	}
}

func intPtr(value int) *int { return &value }

// TestMillisToISO 覆盖必需时间戳的可用范围。
func TestMillisToISO(t *testing.T) {
	if _, iso, ok := millisToISO(Num(1_704_067_200_000.5)); !ok || iso != "2024-01-01T00:00:00.000Z" {
		t.Fatalf("millisToISO truncated = %q ok = %v", iso, ok)
	}
	if _, _, ok := millisToISO(Str("1")); ok {
		t.Fatal("string timestamp accepted")
	}
	if _, _, ok := millisToISO(Num(9e15)); ok {
		t.Fatal("out of range timestamp accepted")
	}
	if _, _, ok := millisToISO(Num(-9e15)); ok {
		t.Fatal("negative out of range timestamp accepted")
	}
}

// TestRequestFramingRequiresCompleteHeaders 覆盖 headers 截断时不能证明“没有正文”。
func TestRequestFramingRequiresCompleteHeaders(t *testing.T) {
	limits := DefaultLimits()
	limits.Headers.EntriesPerSide = 1
	source := completedSource()
	source.Request.Method = Str("GET")
	source.Request.Headers = headerSource(hf("host", "api.example.test"), hf("content-length", "0"))
	source.Request.Body = BodySource{}
	capture := mustNormalizeWith(t, source, limits)

	if capture.Request.Headers.Truncated != true {
		t.Fatal("headers not truncated")
	}
	if capture.Request.Body.State != BodyUnavailable {
		t.Fatalf("body = %q, want unavailable: truncated headers cannot prove absence", capture.Request.Body.State)
	}
}

// TestRulesWholeItemAndFieldTypes 覆盖非字符串规则字段与非法条目。
func TestRulesWholeItemAndFieldTypes(t *testing.T) {
	source := completedSource()
	source.Rules = RulesSource{Present: true, Groups: []RuleGroup{
		{Operator: "host", Top: RuleEntry{File: Num(1), RawPattern: Num(2), Raw: Num(3)}},
	}}
	capture := mustNormalize(t, source)

	if len(capture.MatchedRules) != 1 {
		t.Fatalf("MatchedRules = %+v", capture.MatchedRules)
	}
	rule := capture.MatchedRules[0]
	if rule.Scope != ScopeUnknown || rule.Pattern != nil || rule.Raw != nil {
		t.Fatalf("rule = %+v", rule)
	}
	if !hasReason(capture.Completeness, ReasonRulesTruncated) {
		t.Fatalf("Reasons = %v", capture.Completeness.Reasons)
	}
	if !strings.Contains(string(rule.Scope), "unknown") {
		t.Fatalf("scope = %q", rule.Scope)
	}
}
