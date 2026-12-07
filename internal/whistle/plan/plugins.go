package plan

import (
	"regexp"
	"sort"
)

// PluginMode 是已确认的三种互斥 plugin discovery 模式。
type PluginMode string

const (
	// PluginModeDefault 沿用 Whistle 默认全局 plugin discovery。
	PluginModeDefault PluginMode = "default"
	// PluginModeAllowlist 只启用显式列出的全局 plugins。
	PluginModeAllowlist PluginMode = "allowlist"
	// PluginModeDisabled 禁用全部全局 plugins。
	PluginModeDisabled PluginMode = "disabled"
)

// RequestedPlugin 是一个规范化后的 plugin 请求。
//
// Protocol 决定 Whistle allowPluginList；PackageName 只在 package form 输入时存在，用来额外
// 约束 registry 里的 moduleName。protocol-only 输入允许任意实际 module provider。
type RequestedPlugin struct {
	// Protocol 是 Whistle plugin protocol。
	Protocol string
	// PackageName 是规范化前用户写的 package 形式；空串表示 protocol-only。
	PackageName string
}

// PluginPlan 是归并后的 plugin 模式与请求列表。
type PluginPlan struct {
	// Mode 是三种互斥模式之一。
	Mode PluginMode
	// Requested 按 protocol ASCII 升序排列，与 argv 输入顺序无关。
	Requested []RequestedPlugin
}

var (
	protocolPattern         = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
	unscopedPackagePattern  = regexp.MustCompile(`^whistle\.([a-z][a-z0-9_-]*)$`)
	scopedPackagePattern    = regexp.MustCompile(`^@([a-z0-9][a-z0-9._-]*)/whistle\.([a-z][a-z0-9_-]*)$`)
	pluginSentinelPattern   = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
	reservedPluginProtocols = pluginReservedProtocols()
)

// pluginReservedProtocols 是 Whistle 2.10.9 内建/保留 protocol 集合。
//
// 数据逐项核对自 2.10.9 的 lib/rules/protocols.js 与 PROXY_RE：这些名字永远不可能由 plugin
// provider 提供，必须在输入阶段拒绝，不能拖到 capability preflight 才报 unavailable。
// 集合只包含能通过首版小写 plugin 输入语法的名字。
func pluginReservedProtocols() map[string]struct{} {
	names := []string{
		"style", "host", "rule", "pipe", "weinre", "proxy",
		"https2http-proxy", "http2https-proxy", "internal-proxy",
		"pac", "filter", "ignore", "enable", "disable", "delete", "log",
		"plugin", "referer", "auth", "ua", "params", "method", "cache",
		"attachment",
		// aliasProtocols 中能通过小写输入语法的别名。
		"download", "skip", "http-proxy", "xhttp-proxy", "status", "hosts",
		"xhost", "html", "js", "css",
		// PROXY_RE 的 lowercase 全集。
		"socks", "xsocks", "xproxy", "https-proxy", "xhttps-proxy",
		"internal-http-proxy", "xinternal-http-proxy",
		"internal-https-proxy", "xinternal-https-proxy", "xinternal-proxy",
		"xhttps2http-proxy", "xhttp2https-proxy",
		// file/tpl/dust/jsonp 族与 http/https/tunnel。
		"file", "xfile", "xsfile", "rawfile", "tpl", "xtpl", "xstpl",
		"xrawfile", "xsrawfile", "dust", "xdust", "xsdust", "jsonp",
		"xjsonp", "xsjsonp", "http", "https", "ws", "wss", "tunnel",
	}
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		set[name] = struct{}{}
	}
	return set
}

// NormalizePlugins 按 protocol 确定性归并 plugin 输入。
//
// allowPlugins 对应 CLI 是否允许全局 plugins（`--no-global-plugins` 取反）。归并规则：
// protocol-only 去重；protocol-only 与 package form 并存时保留更严格的 package identity；
// 相同 package 去重；同一 protocol 指向两个不同 package 时报冲突。结果按 protocol 升序，
// 不依赖 argv 顺序。非法、路径、URL、版本表达式与保留 protocol 一律拒绝。
func NormalizePlugins(raw []string, allowPlugins bool) (PluginPlan, error) {
	if !allowPlugins && len(raw) > 0 {
		return PluginPlan{}, pluginError("SESSION_PLUGIN_OPTIONS_CONFLICT",
			"--plugin cannot be combined with --no-global-plugins")
	}
	if !allowPlugins {
		return PluginPlan{Mode: PluginModeDisabled}, nil
	}
	if len(raw) == 0 {
		return PluginPlan{Mode: PluginModeDefault}, nil
	}

	byProtocol := make(map[string]RequestedPlugin, len(raw))
	for _, value := range raw {
		parsed, err := parsePlugin(value)
		if err != nil {
			return PluginPlan{}, err
		}
		existing, ok := byProtocol[parsed.Protocol]
		if !ok {
			byProtocol[parsed.Protocol] = parsed
			continue
		}
		if existing.PackageName != "" && parsed.PackageName != "" {
			if existing.PackageName != parsed.PackageName {
				return PluginPlan{}, pluginError("SESSION_PLUGIN_OPTIONS_CONFLICT",
					"Different plugin packages provide the same protocol")
			}
			continue
		}
		// protocol-only 与 package form 并存时保留更严格的 package identity。
		if parsed.PackageName != "" {
			byProtocol[parsed.Protocol] = parsed
		}
	}

	requested := make([]RequestedPlugin, 0, len(byProtocol))
	for _, plugin := range byProtocol {
		requested = append(requested, plugin)
	}
	sort.Slice(requested, func(left, right int) bool {
		return requested[left].Protocol < requested[right].Protocol
	})
	return PluginPlan{Mode: PluginModeAllowlist, Requested: requested}, nil
}

// parsePlugin 解析单个 plugin 输入。
//
// 只接受 protocol、`whistle.<protocol>`、`@scope/whistle.<protocol>` 三种形式；其余（含路径、
// URL、`@version`）都按非法输入拒绝，不做 trim 或猜测。
func parsePlugin(raw string) (RequestedPlugin, error) {
	var protocol string
	var packageName string
	if match := unscopedPackagePattern.FindStringSubmatch(raw); match != nil {
		protocol = match[1]
		packageName = raw
	} else if match := scopedPackagePattern.FindStringSubmatch(raw); match != nil {
		protocol = match[2]
		packageName = raw
	} else if protocolPattern.MatchString(raw) {
		protocol = raw
	}
	if protocol == "" {
		return RequestedPlugin{}, pluginError("SESSION_PLUGIN_INVALID", "Plugin name is invalid")
	}
	if _, reserved := reservedPluginProtocols[protocol]; reserved {
		return RequestedPlugin{}, pluginError("SESSION_PLUGIN_INVALID", "Plugin name is reserved")
	}
	return RequestedPlugin{Protocol: protocol, PackageName: packageName}, nil
}

// ValidatePluginSentinel 校验 disabled 模式使用的不可命中 protocol sentinel。
//
// Whistle 的 `allowPluginList: []` 会被解析为 undefined，无法排除 dev plugins；必须用一个随机、
// 合法但不可能存在的 protocol 才能让最终 registry 为空。
func ValidatePluginSentinel(sentinel string) error {
	if !pluginSentinelPattern.MatchString(sentinel) {
		return pluginError("SESSION_PLUGIN_INVALID", "Disabled plugin sentinel is invalid")
	}
	if _, reserved := reservedPluginProtocols[sentinel]; reserved {
		return pluginError("SESSION_PLUGIN_INVALID", "Disabled plugin sentinel is reserved")
	}
	return nil
}

// PluginError 是 plugin 输入校验的稳定错误；调用方映射成 usage error。
type PluginError struct {
	// Code 是稳定错误码。
	Code string
	// Message 是可公开的简短说明。
	Message string
}

func (e *PluginError) Error() string { return e.Code + ": " + e.Message }

// pluginError 构造 plugin 校验错误。
func pluginError(code, message string) error { return &PluginError{Code: code, Message: message} }
