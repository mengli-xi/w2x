package observe

import (
	"net"
	"net/url"
	"strings"

	"w2x/internal/protocol"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/warnings"
)

// tunnelSkip 实现 ADR 0019 R28：CONNECT 记录默认不参与候选与锁定。
//
// 依据契约 §8 / §15.8：解密成功时 Whistle 只写内层 HTTPS 记录，不写 CONNECT 记录；出现 CONNECT
// 记录说明客户端不信任根证书（captureError 记录）或规则关了解密（纯隧道记录）。全局代理下这类
// 记录大多来自其他 App 和系统服务，把它们当成“匹配结果”会让 Agent 拿到一条没有 HTTP 事实的隧道。
//
// 过滤式显式要求隧道（`m:CONNECT` 或 `tunnel://` 条件）时返回 skip=false，让它走正常求值。
//
// 返回值：
//   - skip：是否跳过（不登记候选、不锁定）；
//   - warning：需要发出的 TRAFFIC_HTTPS_NOT_DECRYPTED（同一 host 只发一次，与过滤式无关的握手
//     失败只计数）。
func (o *Observation) tunnelSkip(record capture.Capture) (*protocol.Warning, bool) {
	if !record.Tunnel || o.requiresTunnel {
		return nil, false
	}
	o.stats.TunnelsSkipped++
	host := tunnelHost(record)
	if host == "" || !o.hostMatches(host) || o.tunnelWarned[host] {
		return nil, true
	}
	o.tunnelWarned[host] = true
	return &protocol.Warning{
		Code: warnings.CodeHTTPSNotDecrypted,
		Message: "Whistle recorded an HTTPS CONNECT tunnel for " + host +
			" without decrypted requests; traffic through it is not visible to w2x.",
		Details: protocol.Object{
			"countScope": "observed-tunnel-distinct-host",
			"host":       host,
			"recordType": tunnelRecordType(record),
		},
	}, true
}

// hostMatches 报告一条 CONNECT 记录的 host 是否命中过滤式里的 host 条件。
//
// 命中判定用子串包含（与 DSL 的子串语义一致）：`d:example.com` 对 `api.example.com` 也成立。
// 没有可识别的 host 条件时不产生 warning（见 filter.HostConditions 的保守规则）。
func (o *Observation) hostMatches(host string) bool {
	for _, needle := range o.hostConditions {
		if strings.Contains(host, needle) {
			return true
		}
	}
	return false
}

// tunnelHost 取 CONNECT 记录的主机名。
//
// CONNECT 记录的 url 是 `host:port`（契约 §8），规范化后 Domain 为 nil（没有 scheme 的 URL 不产生
// domain），因此这里从原始 url 里取 host；取不到就返回空串，调用方不产生 warning。
func tunnelHost(record capture.Capture) string {
	if record.Domain != nil {
		return strings.ToLower(*record.Domain)
	}
	if record.URL == nil {
		return ""
	}
	raw := strings.ToLower(strings.TrimSpace(*record.URL))
	if strings.Contains(raw, "://") {
		if parsed, err := url.Parse(raw); err == nil {
			return parsed.Hostname()
		}
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		return host
	}
	return raw
}

// tunnelRecordType 区分两类 CONNECT 记录（写入 warning details，便于 Agent 判断该查什么）。
//
// 契约 §8：captureError 记录的 res.statusCode 是字符串 sentinel，规范化后 Status 为 nil 且
// state=aborted；纯隧道记录的状态码是数字 200。两类都带 isHttps+method=CONNECT（Capture.Tunnel）。
func tunnelRecordType(record capture.Capture) string {
	if record.State == capture.StateAborted && record.Status == nil {
		return "capture-error"
	}
	return "tunnel"
}
