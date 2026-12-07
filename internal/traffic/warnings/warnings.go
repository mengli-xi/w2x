// Package warnings 把一次 traffic 查询的完整性事实汇总成公开 warning。
//
// 职责边界：本包只按闭合契约把 capture 的 completeness reason 聚合成 warning，并给出 CONNECT
// 隧道的解密诊断。它不产生 reason、不改 completeness、不决定退出码：warning 是非致命诊断，
// 业务结果仍按 capture 事实返回。
package warnings

import (
	"w2x/internal/protocol"
	"w2x/internal/traffic/capture"
)

// 公开 warning code。每个 code 在一次命令里至多一条，同 code 只保留首次出现。
const (
	CodeHTTPSNotDecrypted   = "TRAFFIC_HTTPS_NOT_DECRYPTED"
	CodeHeadersTruncated    = "TRAFFIC_HEADERS_TRUNCATED"
	CodeBodyTruncated       = "TRAFFIC_BODY_TRUNCATED"
	CodeRulesTruncated      = "TRAFFIC_RULES_TRUNCATED"
	CodeMetadataTruncated   = "TRAFFIC_METADATA_TRUNCATED"
	CodeCaptureTruncated    = "TRAFFIC_CAPTURE_TRUNCATED"
	CodeProjectionTruncated = "TRAFFIC_PROJECTION_TRUNCATED"
)

// ScopeMatchedDistinctTrafficID 是 search/wait 聚合 warning 的默认计数口径。
const ScopeMatchedDistinctTrafficID = "matched-distinct-traffic-id"

// ScopeDetailItem 是 detail 聚合 warning 的计数口径（单条 item）。
const ScopeDetailItem = "detail-item"

// metadataIssueDetail 是 metadata warning 里的一条固定 field/reason 归因计数。
type metadataIssueDetail struct {
	Field         capture.MetadataIssueField  `json:"field"`
	Reason        capture.MetadataIssueReason `json:"reason"`
	AffectedCount int                         `json:"affectedCount"`
}

// Aggregate 按 matched captures 聚合 warning。
//
// captures 是本次命令实际匹配（冻结）的记录，按 trafficId 去重计数；projectionLimitedIDs 是
// 被单 item 预算降级的 trafficId。countScope 说明计数口径（detail 单条、search/wait 的
// matched distinct trafficId），不能省略：同一名字的 warning 在不同命令下统计范围不同。
//
// 计数来自按 trafficId 去重后的集合大小，同一记录不会被数两次。
func Aggregate(captures []capture.Capture, projectionLimitedIDs []string, countScope string) []protocol.Warning {
	if countScope == "" {
		countScope = ScopeMatchedDistinctTrafficID
	}
	byReason := make(map[capture.Reason]map[string]bool, len(captures))
	for _, item := range captures {
		for _, reason := range item.Completeness.Reasons {
			affected := byReason[reason]
			if affected == nil {
				affected = map[string]bool{}
				byReason[reason] = affected
			}
			affected[item.TrafficID] = true
		}
	}
	for _, trafficID := range projectionLimitedIDs {
		affected := byReason[capture.ReasonProjectionLimit]
		if affected == nil {
			affected = map[string]bool{}
			byReason[capture.ReasonProjectionLimit] = affected
		}
		affected[trafficID] = true
	}
	count := func(reason capture.Reason) int {
		return len(byReason[reason])
	}

	warnings := make([]protocol.Warning, 0, 6)
	if warning, ok := httpsNotDecrypted(captures, countScope); ok {
		warnings = append(warnings, warning)
	}
	requestHeaders := count(capture.ReasonRequestHeadersTruncated)
	responseHeaders := count(capture.ReasonResponseHeadersTruncated)
	if requestHeaders+responseHeaders > 0 {
		warnings = append(warnings, protocol.Warning{
			Code:    CodeHeadersTruncated,
			Message: "Some matched traffic header blocks were truncated.",
			Details: protocol.Object{
				"countScope":            countScope,
				"requestAffectedCount":  requestHeaders,
				"responseAffectedCount": responseHeaders,
			},
		})
	}
	requestBody := count(capture.ReasonRequestBodyTruncated)
	responseBody := count(capture.ReasonResponseBodyTruncated)
	if requestBody+responseBody > 0 {
		warnings = append(warnings, protocol.Warning{
			Code:    CodeBodyTruncated,
			Message: "Some matched traffic bodies were truncated.",
			Details: protocol.Object{
				"countScope":            countScope,
				"requestAffectedCount":  requestBody,
				"responseAffectedCount": responseBody,
			},
		})
	}
	if warning, ok := metadataWarning(captures, countScope); ok {
		warnings = append(warnings, warning)
	}
	warnings = appendReasonWarning(warnings, capture.ReasonRulesTruncated, CodeRulesTruncated,
		"Matched rules were truncated.", count(capture.ReasonRulesTruncated), countScope)
	warnings = appendReasonWarning(warnings, capture.ReasonCaptureLimit, CodeCaptureTruncated,
		"Traffic capture was reduced to a bounded representation.", count(capture.ReasonCaptureLimit), countScope)
	warnings = appendReasonWarning(warnings, capture.ReasonProjectionLimit, CodeProjectionTruncated,
		"Traffic projection exceeded the item limit and was reduced.", count(capture.ReasonProjectionLimit), countScope)
	return warnings
}

// httpsNotDecrypted 为“只观察到 HTTPS CONNECT 隧道”给出一次性诊断。
//
// 隧道本身不是错误：客户端只发 CONNECT 说明 w2x 没有可用的解密请求，Agent 需要知道问题可能
// 在证书信任、证书固定或连接复用，而不是继续添加规则。全部 aborted 时是客户端拒证；存在
// 200 的隧道却没有解密请求时通常是连接复用/HTTPS 拦截开关。warning 不改变 completeness。
func httpsNotDecrypted(captures []capture.Capture, countScope string) (protocol.Warning, bool) {
	if len(captures) == 0 {
		return protocol.Warning{}, false
	}
	aborted := 0
	connected := false
	for _, item := range captures {
		if !item.Tunnel {
			return protocol.Warning{}, false
		}
		if item.State == capture.StateAborted {
			aborted++
		}
		if item.State == capture.StateComplete && item.Status != nil && *item.Status == 200 {
			connected = true
		}
	}
	allAborted := aborted == len(captures)
	message := "The filter matched only HTTPS CONNECT tunnels; decrypted requests were not observed."
	checks := make([]string, 0, 2)
	switch {
	case allAborted:
		message = "Whistle intercepted the CONNECT tunnels, but the client rejected the certificate; check CA trust or certificate pinning."
		checks = append(checks, "ca-trust", "certificate-pinning")
	case connected:
		checks = append(checks, "connection-reuse", "https-intercept")
	}
	return protocol.Warning{
		Code:    CodeHTTPSNotDecrypted,
		Message: message,
		Details: protocol.Object{
			"countScope":    countScope,
			"affectedCount": len(captures),
			"abortedCount":  aborted,
			"checks":        checks,
		},
	}, true
}

// metadataWarning 只归因实际 capture 自身的 metadata 问题。
//
// 没有 issue 明细的记录计入 unattributedCount：旧记录只有 completeness reason 时不能反推是哪
// 个字段出了问题，更不能把 source 级缺失投射到每条匹配项上。
func metadataWarning(captures []capture.Capture, countScope string) (protocol.Warning, bool) {
	affected := map[string]bool{}
	unattributed := map[string]bool{}
	counts := make(map[metadataIssueDetail]map[string]bool)
	for _, item := range captures {
		hasMetadataReason := false
		for _, reason := range item.Completeness.Reasons {
			if reason == capture.ReasonMetadataTruncated || reason == capture.ReasonMetadataMissing {
				hasMetadataReason = true
				break
			}
		}
		if !hasMetadataReason {
			continue
		}
		affected[item.TrafficID] = true
		if len(item.MetadataIssues) == 0 {
			unattributed[item.TrafficID] = true
		}
		for _, issue := range item.MetadataIssues {
			key := metadataIssueDetail{Field: issue.Field, Reason: issue.Reason}
			ids := counts[key]
			if ids == nil {
				ids = map[string]bool{}
				counts[key] = ids
			}
			ids[item.TrafficID] = true
		}
	}
	if len(affected) == 0 {
		return protocol.Warning{}, false
	}
	details := make([]metadataIssueDetail, 0, len(counts))
	for _, field := range capture.IssueFields() {
		for _, reason := range capture.IssueReasons() {
			key := metadataIssueDetail{Field: field, Reason: reason}
			if ids := counts[key]; len(ids) > 0 {
				details = append(details, metadataIssueDetail{Field: field, Reason: reason, AffectedCount: len(ids)})
			}
		}
	}
	return protocol.Warning{
		Code:    CodeMetadataTruncated,
		Message: "Some traffic metadata was omitted or rejected; this does not by itself indicate body truncation.",
		Details: protocol.Object{
			"countScope":        countScope,
			"affectedCount":     len(affected),
			"unattributedCount": len(unattributed),
			"issues":            details,
		},
	}, true
}

func appendReasonWarning(
	warnings []protocol.Warning,
	reason capture.Reason,
	code string,
	message string,
	affectedCount int,
	countScope string,
) []protocol.Warning {
	if affectedCount == 0 {
		return warnings
	}
	return append(warnings, protocol.Warning{
		Code:    code,
		Message: message,
		Details: protocol.Object{"countScope": countScope, "affectedCount": affectedCount},
	})
}
