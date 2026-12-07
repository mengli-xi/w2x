package capture

// MetadataIssueField 是被拒绝或省略的元数据字段。
//
// 它只描述固定字段路径，不携带原值、长度或异常文本：metadata issue 会被原样输出给 Agent，
// 而原值可能包含 URL 参数、token 或错误栈。
type MetadataIssueField string

const (
	IssueFieldURL          MetadataIssueField = "url"
	IssueFieldMethod       MetadataIssueField = "req.method"
	IssueFieldClientIP     MetadataIssueField = "req.ip"
	IssueFieldHTTPVersion  MetadataIssueField = "req.httpVersion"
	IssueFieldRequestType  MetadataIssueField = "req.headers.content-type"
	IssueFieldResponseType MetadataIssueField = "res.headers.content-type"
	IssueFieldStatusCode   MetadataIssueField = "res.statusCode"
	IssueFieldErrorMessage MetadataIssueField = "errMsg"
	IssueFieldTTFB         MetadataIssueField = "ttfb"
	IssueFieldDNSTime      MetadataIssueField = "dnsTime"
	IssueFieldHTTPSTime    MetadataIssueField = "httpsTime"
	IssueFieldRequestTime  MetadataIssueField = "requestTime"
	IssueFieldResponseTime MetadataIssueField = "responseTime"
	IssueFieldEndTime      MetadataIssueField = "endTime"
	IssueFieldTiming       MetadataIssueField = "timing"
)

// MetadataIssueReason 是字段被拒绝或省略的原因。
type MetadataIssueReason string

const (
	// IssueSizeLimit 表示取值超过容量上限。
	IssueSizeLimit MetadataIssueReason = "size-limit"
	// IssueEntryLimit 表示条目数量超过上限。
	IssueEntryLimit MetadataIssueReason = "entry-limit"
	// IssueInvalidType 表示字段存在但类型不符。
	IssueInvalidType MetadataIssueReason = "invalid-type"
	// IssueInvalidValue 表示类型正确但取值非法。
	IssueInvalidValue MetadataIssueReason = "invalid-value"
	// IssueNonMonotonic 表示时间戳顺序不符合既定 phase 顺序。
	IssueNonMonotonic MetadataIssueReason = "non-monotonic"
)

// MetadataIssue 是一条可安全输出的元数据归因。
//
// 同一 field/reason 组合在单条 capture 里只出现一次；上界是字段数×原因数，不保存原始字段
// 内容，因此不会因为异常数据放大输出。
type MetadataIssue struct {
	Field  MetadataIssueField  `json:"field"`
	Reason MetadataIssueReason `json:"reason"`
}

// issueFields 是字段的固定输出顺序。
var issueFields = [...]MetadataIssueField{
	IssueFieldURL,
	IssueFieldMethod,
	IssueFieldClientIP,
	IssueFieldHTTPVersion,
	IssueFieldRequestType,
	IssueFieldResponseType,
	IssueFieldStatusCode,
	IssueFieldErrorMessage,
	IssueFieldTTFB,
	IssueFieldDNSTime,
	IssueFieldHTTPSTime,
	IssueFieldRequestTime,
	IssueFieldResponseTime,
	IssueFieldEndTime,
	IssueFieldTiming,
}

// issueReasons 是原因的固定输出顺序。
var issueReasons = [...]MetadataIssueReason{
	IssueSizeLimit,
	IssueEntryLimit,
	IssueInvalidType,
	IssueInvalidValue,
	IssueNonMonotonic,
}

// IssueFields 返回 metadata issue 字段的闭合集合（按输出顺序的副本）。
func IssueFields() []MetadataIssueField {
	out := make([]MetadataIssueField, len(issueFields))
	copy(out, issueFields[:])
	return out
}

// IssueReasons 返回 metadata issue 原因的闭合集合（按输出顺序的副本）。
func IssueReasons() []MetadataIssueReason {
	out := make([]MetadataIssueReason, len(issueReasons))
	copy(out, issueReasons[:])
	return out
}

// recordIssue 记录一条 metadata 归因，并同时标记对应的完整性 reason。
//
// 同一 field/reason 只记一次：同一个字段可能被多处校验，重复项只会让输出不稳定。
func recordIssue(reasons *reasonSet, issues *[]MetadataIssue, field MetadataIssueField, reason MetadataIssueReason, completeness Reason) {
	reasons.add(completeness)
	for _, existing := range *issues {
		if existing.Field == field && existing.Reason == reason {
			return
		}
	}
	*issues = append(*issues, MetadataIssue{Field: field, Reason: reason})
}

// sortedIssues 返回按固定字段/原因顺序排列的归因副本。
//
// 规范化按发现顺序记录，输出按固定顺序重排：Agent 对照两个字段时不依赖实现里的校验次序。
func sortedIssues(issues []MetadataIssue) []MetadataIssue {
	if len(issues) == 0 {
		return nil
	}
	out := make([]MetadataIssue, 0, len(issues))
	for _, field := range issueFields {
		for _, reason := range issueReasons {
			for _, issue := range issues {
				if issue.Field == field && issue.Reason == reason {
					out = append(out, issue)
				}
			}
		}
	}
	return out
}

// reasonSet 是一个小型的、保持闭合集合顺序的 reason 集合。
type reasonSet struct {
	present map[Reason]bool
}

func newReasonSet() *reasonSet {
	return &reasonSet{present: map[Reason]bool{}}
}

func (s *reasonSet) add(reason Reason) {
	if s.present == nil {
		s.present = map[Reason]bool{}
	}
	s.present[reason] = true
}

func (s *reasonSet) has(reason Reason) bool { return s.present[reason] }

func (s *reasonSet) freeze(complete bool) Completeness {
	collected := make([]Reason, 0, len(s.present))
	for reason := range s.present {
		collected = append(collected, reason)
	}
	return FreezeCompleteness(complete, collected)
}
