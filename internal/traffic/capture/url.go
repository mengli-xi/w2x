package capture

import (
	"net"
	"net/url"
	"strings"
)

// parseDomain 从 URL 原文安全解析出可证明的域名。
//
// 返回 ok=false 表示这条 URL 不是可解析的绝对 URL（例如 CONNECT 隧道的 "host:port" 或纯
// 路径）。此时 URL 原文仍然是事实，调用方保留它、只把 domain 置空并记 metadata issue：
// 解析失败不能让整批查询崩溃，也不能猜一个域名出来。
//
// 域名统一小写：WHATWG URL 的主机解析会小写化主机名，w2x 的域名匹配按大小写不敏感进行，
// 两边必须对同一份事实得出同一个 domain。
func parseDomain(raw string) (string, bool) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	if parsed.Scheme == "" {
		return "", false
	}
	hostname := parsed.Hostname()
	if hostname == "" {
		// http(s) 必须有主机：空主机说明 URL 本身不完整，不能当成“没有域名”的合法事实。
		if scheme := strings.ToLower(parsed.Scheme); scheme == "http" || scheme == "https" {
			return "", false
		}
		return "", true
	}
	return strings.ToLower(hostname), true
}

// canonicalIP 规范化 Whistle 观察到的客户端 IP literal。
//
// 只接受 IPv4/IPv6 literal（Whistle 的 req.ip 本来就是它看到的对端地址），不做 reverse DNS：
// 反向解析既可能阻塞又会把“设备”误解成某个主机名。IPv4 保留原样；IPv6 输出压缩小写形式，
// 因为同一地址有多种合法写法，保留原写法会让按地址去重的结果不稳定。
func canonicalIP(value string) (string, bool) {
	parsed := net.ParseIP(value)
	if parsed == nil {
		return "", false
	}
	if !strings.Contains(value, ":") {
		// 纯 IPv4 literal：与 Whistle 记录完全一致，不必改写。
		return value, true
	}
	return parsed.String(), true
}
