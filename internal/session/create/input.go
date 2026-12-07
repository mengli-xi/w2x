package create

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"

	"w2x/internal/config/store"
	"w2x/internal/profile/discovery"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/provision"
	"w2x/internal/whistle/plan"
)

// validatedInput 是通过语义预检、可直接落盘的创建意图。
type validatedInput struct {
	// profilesSkipped 表示预检因现存 state 未加载源文件，不得据此全新创建。
	profilesSkipped bool
	profiles        *session.ProfileSelection
	snapshot        *session.CreationSnapshot
	retryID         string
	seed            store.InitialContent
	// name 是校验过的 session name。
	name string
	// intent 是冻结的启动意图（request cache + plugin 策略）。
	intent session.LaunchIntent
	// requestedPort 是显式端口；nil 表示自动分配。
	requestedPort *int
	// digest 是规范化输入的 SHA-256，用于识别 retry 输入冲突。
	digest string
}

// validateInput 在产生任何副作用之前完成全部输入预检。
//
// 它只做纯计算：不读文件、不启动进程、不写状态。任何一步失败都返回 usage 错误（退出码 2），
// 因此非法 name/port/cache/plugin 不会留下 name 预留或临时目录。
func validateInput(input Input) (validatedInput, error) {
	for _, raw := range input.Profiles {
		if _, err := discovery.ParseSelector(raw); err != nil {
			return validatedInput{}, err
		}
	}
	if err := session.ValidateSessionName(input.Name); err != nil {
		return validatedInput{}, err
	}
	requestedPort, err := parseOptionalDecimal(input.Port, input.PortProvided, 1, 65535, CodePortInvalid,
		"Port must be a decimal integer between 1 and 65535")
	if err != nil {
		return validatedInput{}, err
	}
	requestCacheSize, err := parseOptionalDecimal(input.RequestCacheSize, input.RequestCacheSizeProvided,
		session.MinRequestCacheSize, session.MaxRequestCacheSize, CodeRequestCacheInvalid,
		"Request cache size must be a decimal integer between 600 and 10000")
	if err != nil {
		return validatedInput{}, err
	}
	plugins, err := plan.NormalizePlugins(input.Plugins, input.GlobalPlugins)
	if err != nil {
		return validatedInput{}, pluginUsageError(err)
	}
	// 归并后（按 protocol 去重）的数量必须在这里就收敛：state schema 只允许
	// MaxRequestedPlugins 条请求 plugin，等到第一次 durable CAS 才失败会返回
	// SESSION_STATE_SCHEMA_INVALID，把纯输入问题伪装成状态损坏。
	if len(plugins.Requested) > session.MaxRequestedPlugins {
		return validatedInput{}, protocol.NewError(protocol.CategoryUsage, CodePluginInvalid,
			"Too many requested plugins",
			protocol.Object{"maxPlugins": session.MaxRequestedPlugins}).WithHints(protocol.Hint{
			Code: "SESSION_PLUGIN_LIST_TOO_LONG",
			Kind: protocol.HintNextStep,
			Message: "Request at most 32 distinct plugin protocols; repeated forms of the same protocol " +
				"count once.",
		})
	}
	size := session.DefaultRequestCacheSize
	source := session.SourceDefault
	if requestCacheSize != nil {
		size = *requestCacheSize
		source = session.SourceCLI
	}
	validated := validatedInput{
		name:     input.Name,
		profiles: selectorInput(input.Profiles, input.NoDefaultProfile),
		intent: session.LaunchIntent{
			RequestCache: session.RequestCacheSetting{Size: size, Source: source},
			Plugins:      sessionPluginPlan(plugins),
		},
		requestedPort: requestedPort,
	}
	digest, err := normalizedOptionsDigest(validated)
	if err != nil {
		return validatedInput{}, internalError("Creation input digest could not be computed")
	}
	validated.digest = digest
	return validated, nil
}

// parseOptionalDecimal 解析可选的 canonical 十进制整数并校验闭区间。
//
// provided 为 false 时空串表示“未指定”，返回 nil,nil；provided 为 true 时空串是显式非法输入
// （`--port=` / `--req-cache-size=`），必须报 usage 错误，不能被当成默认值——否则用户以为限制了端口，
// 实际却自动分配。
func parseOptionalDecimal(raw string, provided bool, minimum, maximum int, code, message string) (*int, error) {
	if raw == "" {
		if !provided {
			return nil, nil
		}
		return nil, provision.DecimalUsageError(code, message, raw, minimum, maximum)
	}
	value, failure := provision.ParseDecimal(raw, minimum, maximum, code, message)
	if failure != nil {
		return nil, failure
	}
	return value, nil
}

// pluginUsageError 把 plan 的 plugin 校验错误映射成 usage 错误。
func pluginUsageError(err error) *protocol.Error {
	var pluginErr *plan.PluginError
	if errors.As(err, &pluginErr) {
		return protocol.NewError(protocol.CategoryUsage, pluginErr.Code, pluginErr.Message, nil)
	}
	return protocol.Wrap(err, protocol.CategoryUsage, "SESSION_PLUGIN_INVALID", "Plugin name is invalid", nil)
}

// sessionPluginPlan 把 plan 的归并结果转换成持久化的 plugin 策略。
//
// allowlist 之外的模式写成空数组（不是 null），保证 state 编解码的规范形状稳定。
func sessionPluginPlan(plugins plan.PluginPlan) session.PluginPlan {
	out := session.PluginPlan{
		Mode:      session.PluginMode(plugins.Mode),
		Requested: []session.RequestedPlugin{},
	}
	for _, requested := range plugins.Requested {
		item := session.RequestedPlugin{Protocol: requested.Protocol}
		if requested.PackageName != "" {
			name := requested.PackageName
			item.PackageName = &name
		}
		out.Requested = append(out.Requested, item)
	}
	return out
}

// normalizedOptionsDigest 计算规范化输入的 SHA-256。
//
// 输入包含启动意图、显式端口与 CLI selector/默认开关，不包含文件发现或内容摘要。未注入且沿用默认的旧输入不增加字段，以保留旧 retry 摘要。payload 用
// 固定字段顺序的结构体序列化（没有 map），因此同一输入总得到同一摘要。
func normalizedOptionsDigest(input validatedInput) (string, error) {
	type selection struct {
		Selectors []string `json:"selectors"`
		NoDefault bool     `json:"noDefault"`
	}
	var chosen *selection
	if input.profiles != nil && (len(input.profiles.Selectors) > 0 || input.profiles.NoDefault) {
		chosen = &selection{input.profiles.Selectors, input.profiles.NoDefault}
	}
	payload, err := json.Marshal(struct {
		Profiles      *selection           `json:"profiles,omitempty"`
		LaunchIntent  session.LaunchIntent `json:"launchIntent"`
		RequestedPort *int                 `json:"requestedPort"`
	}{Profiles: chosen, LaunchIntent: input.intent, RequestedPort: input.requestedPort})
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	_, _ = hash.Write(payload)
	_, _ = hash.Write([]byte("\n"))
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// selectorInput 只规范化 CLI 选择，不把文件内容/路径混入 retry 的输入身份。
func selectorInput(selectors []string, noDefault bool) *session.ProfileSelection {
	if len(selectors) == 0 && !noDefault {
		return nil
	}
	return &session.ProfileSelection{Selectors: append([]string{}, selectors...), NoDefault: noDefault, Profiles: []session.ProfileInfo{}}
}
