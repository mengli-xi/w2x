// Package plan 构造托管 Whistle 的启动计划：纯逻辑的 argv、子进程环境、generated config、
// starting metadata/error/config/storage 精确路径与 plugin 归并。
//
// 它不启动进程、不写文件、不读真实 HOME 环境变量：所有输入（HOME 派生的 storage.Paths、
// 冻结的 Whistle 安装、调用方环境副本）都由调用方显式传入。路径公式与 Whistle 2.10.9 +
// starting 8.0.3 源码绑定，任何改写都必须同步 docs/contracts/whistle-2.10.9-process.md。
package plan

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"w2x/internal/storage"
	"w2x/internal/whistle/install"
)

const (
	// IdentityValueKey 是固定 ASCII identity Value key；nonce 才是随机验证值。
	IdentityValueKey = "w2x.identity"
	// BindHost 是托管 Whistle 固定的监听地址。
	BindHost = "0.0.0.0"
	// CaptureMode 是固定 capture 模式；不传 -D，保留 Whistle 全局 CA 语义。
	CaptureMode = "capture"

	// startingDirName 是固定 STARTING_DATA_DIR 的末级目录名，父级来自 storage.RuntimeRoot。
	startingDirName = "starting"
	// configsDirName 是 generated config 的父目录名。
	configsDirName = "configs"
	// startingAppDataDirName 是 starting 8.0.3 在其 STARTING_DATA_DIR 下创建的目录。
	startingAppDataDirName = ".startingAppData"

	// MinRequestCacheSize 与 MaxRequestCacheSize 是 --req-cache-size 的已确认范围。
	MinRequestCacheSize = 600
	MaxRequestCacheSize = 10000

	// StoragePrefix 是 w2x 受管 Whistle logical storage 的固定前缀。
	//
	// 它同时用于构造 storage 与从持久化计划反解 suffix；导出是为了让 session 层的 reconcile
	// 不必复制这个字面量。
	StoragePrefix = "w2x-go1-"
)

var (
	uuidV4Pattern      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	storageSuffixRe    = regexp.MustCompile(`^[0-9a-f]{32}$`)
	identityNonceRe    = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	candidateIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

// Options 是构造启动计划的全部输入。
type Options struct {
	// Paths 是 <HOME>/.w2x/go-v1 的路径布局；starting/configs 从 RuntimeRoot 派生。
	Paths storage.Paths
	// Installation 是已冻结的 Whistle/Node 安装解析结果，本包不自己找 PATH。
	Installation install.Installation
	// SessionID 是 canonical lowercase UUID v4，用于 logical storage 前缀。
	SessionID string
	// StorageSuffix 是 16-byte random 的 32 位 lowercase hex。
	StorageSuffix string
	// CandidateID 是本次 candidate 的稳定标识，用于 config 文件名；必须是安全单段名。
	CandidateID string
	// Port 是已解析的监听端口。
	Port int
	// RequestCacheSize 是已验证的 Whistle request cache size。
	RequestCacheSize int
	// IdentityNonce 是 32-byte random 的 base64url-without-padding identity。
	IdentityNonce string
	// Plugins 是原始 plugin 输入与是否允许全局 plugins。
	Plugins PluginInput
	// DisabledPluginSentinel 是 disabled 模式的随机合法 protocol sentinel。
	DisabledPluginSentinel string
	// SourceEnv 是调用方环境的完整快照（KEY=VALUE 列表），用于生成清洗后的子进程环境。
	SourceEnv []string
}

// PluginInput 是未归并的 plugin 输入。
type PluginInput struct {
	// AllowGlobal 为 false 表示 --no-global-plugins。
	AllowGlobal bool
	// Names 是重复的 --plugin 原始值。
	Names []string
}

// Plan 是可直接交给进程适配器的启动计划。
//
// 所有路径都是绝对路径；storage/suffix/nonce/plugin 归并结果与入口路径在构造时校验一次，
// 之后 Validate 可以重新推导路径，拒绝被替换过的持久化字段。
type Plan struct {
	SessionID      string
	CandidateID    string
	StorageSuffix  string
	Storage        string
	EncodedStorage string
	IdentityKey    string
	IdentityNonce  string
	Port           int
	RequestCache   int
	Plugins        PluginPlan
	// AllowPluginList 是 generated config 里实际写入的 protocol 列表；default 模式为空。
	AllowPluginList []string
	// DisabledPluginSentinel 只在 disabled 模式保留，便于 state 记录与测试。
	DisabledPluginSentinel string

	Installation install.Installation
	Paths        storage.Paths

	StartingDataDir string
	ConfigsRoot     string
	ConfigPath      string
	ExpectedMain    string

	MetadataFile               string
	LegacyMetadataFallbackFile string
	ErrorFile                  string
	StorageDir                 string

	// Argv 是传给 Whistle CLI 的结构化参数，不含 Node 可执行文件和 argv[0]。
	Argv []string
	// Env 是清洗后的完整子进程环境（KEY=VALUE）。
	Env []string
}

// Build 校验输入并生成启动计划。
//
// 所有输入先做形状校验（UUID、hex、nonce、端口、cache、candidate id、安装路径），再按固定
// 顺序推导 storage、expectedMain、metadata/error/config/storage 路径和 argv/env。任何一步
// 不满足都返回 error，不生成“部分可用”的计划。
func Build(options Options) (Plan, error) {
	if !uuidV4Pattern.MatchString(options.SessionID) {
		return Plan{}, errors.New("plan: session id must be a lowercase UUID v4")
	}
	if !storageSuffixRe.MatchString(options.StorageSuffix) {
		return Plan{}, errors.New("plan: storage suffix must be 32 lowercase hex characters")
	}
	if !candidateIDPattern.MatchString(options.CandidateID) {
		return Plan{}, errors.New("plan: candidate id is invalid")
	}
	if options.Port < 1 || options.Port > 65535 {
		return Plan{}, errors.New("plan: port must be 1..65535")
	}
	if options.RequestCacheSize < MinRequestCacheSize || options.RequestCacheSize > MaxRequestCacheSize {
		return Plan{}, fmt.Errorf("plan: request cache size must be %d..%d", MinRequestCacheSize, MaxRequestCacheSize)
	}
	if !identityNonceRe.MatchString(options.IdentityNonce) {
		return Plan{}, errors.New("plan: identity nonce must be 32-byte base64url without padding")
	}
	if err := validateInstallation(options.Installation); err != nil {
		return Plan{}, err
	}

	plugins, err := NormalizePlugins(options.Plugins.Names, options.Plugins.AllowGlobal)
	if err != nil {
		return Plan{}, err
	}
	var allowPluginList []string
	switch plugins.Mode {
	case PluginModeDefault:
	case PluginModeAllowlist:
		for _, plugin := range plugins.Requested {
			allowPluginList = append(allowPluginList, plugin.Protocol)
		}
	case PluginModeDisabled:
		if err := ValidatePluginSentinel(options.DisabledPluginSentinel); err != nil {
			return Plan{}, err
		}
		allowPluginList = []string{options.DisabledPluginSentinel}
	}

	storageName := StoragePrefix + options.SessionID + "-" + options.StorageSuffix
	encodedStorage := EncodeURIComponent(storageName)
	expectedMain := options.Installation.MainEntry + "#" + encodedStorage + "#"
	startingDataDir := filepath.Join(options.Paths.RuntimeRoot(), startingDirName)
	configsRoot := filepath.Join(options.Paths.RuntimeRoot(), configsDirName)
	metadataRoot := filepath.Join(startingDataDir, startingAppDataDirName)

	p := Plan{
		SessionID:                  options.SessionID,
		CandidateID:                options.CandidateID,
		StorageSuffix:              options.StorageSuffix,
		Storage:                    storageName,
		EncodedStorage:             encodedStorage,
		IdentityKey:                IdentityValueKey,
		IdentityNonce:              options.IdentityNonce,
		Port:                       options.Port,
		RequestCache:               options.RequestCacheSize,
		Plugins:                    plugins,
		AllowPluginList:            allowPluginList,
		DisabledPluginSentinel:     options.DisabledPluginSentinel,
		Installation:               options.Installation,
		Paths:                      options.Paths,
		StartingDataDir:            startingDataDir,
		ConfigsRoot:                configsRoot,
		ConfigPath:                 filepath.Join(configsRoot, options.CandidateID+".json"),
		ExpectedMain:               expectedMain,
		MetadataFile:               filepath.Join(metadataRoot, EncodeURIComponent("#"+encodedStorage+"#")),
		LegacyMetadataFallbackFile: filepath.Join(metadataRoot, EncodeURIComponent(expectedMain)),
		ErrorFile:                  filepath.Join(metadataRoot, "error."+EncodeURIComponent(expectedMain)),
		StorageDir:                 filepath.Join(options.Installation.CustomDirsRoot, encodedStorage),
	}
	p.Argv = buildArgv(p)
	p.Env, err = BuildEnv(options.SourceEnv, EnvironmentPolicy{
		NodeExecutable:  options.Installation.NodeExecutable,
		StartingDataDir: startingDataDir,
		WhistleDataBase: options.Installation.WhistleDataBase,
	})
	if err != nil {
		return Plan{}, err
	}
	if err := p.Validate(); err != nil {
		return Plan{}, err
	}
	return p, nil
}

// ConfigPathFor 返回某个 candidate 的 generated config 路径。
//
// kill/stop 需要在没有完整 Plan 的情况下删除 per-incarnation 的 config；把派生逻辑留在 plan 包，
// 避免调用方复制 `runtime/configs/<candidateId>.json` 的字面量后与真实布局分叉。
func ConfigPathFor(paths storage.Paths, candidateID string) string {
	return filepath.Join(paths.RuntimeRoot(), configsDirName, candidateID+".json")
}

// buildArgv 生成固定的 start 参数序列。
//
// `--rcPath none` 阻止用户 ~/.whistlerc 注入 baseDir/mode/凭据；`--no-prev-options` 只作为
// restart 防御项，不替代 rc 隔离。disabled 模式额外传 `--no-global-plugins`，与 allowPluginList
// sentinel 一起排除 dev plugins。
func buildArgv(p Plan) []string {
	argv := []string{
		"start",
		"-S", p.Storage,
		"-p", fmt.Sprintf("%d", p.Port),
		"-H", BindHost,
		"-M", CaptureMode,
		"-R", fmt.Sprintf("%d", p.RequestCache),
		"--rcPath", "none",
		"--no-prev-options",
	}
	if p.Plugins.Mode == PluginModeDisabled {
		argv = append(argv, "--no-global-plugins")
	}
	argv = append(argv, "--config", p.ConfigPath)
	return argv
}

// Validate 重新推导所有 owned 路径与固定字段，拒绝被替换过的持久化计划。
//
// 进程适配器在 spawn/signal/删除前都必须调用它：state 里的路径不能直接当作清理目标。
func (p Plan) Validate() error {
	if !uuidV4Pattern.MatchString(p.SessionID) || !storageSuffixRe.MatchString(p.StorageSuffix) {
		return errors.New("plan: session identity is invalid")
	}
	if !candidateIDPattern.MatchString(p.CandidateID) {
		return errors.New("plan: candidate id is invalid")
	}
	if p.Storage != StoragePrefix+p.SessionID+"-"+p.StorageSuffix {
		return errors.New("plan: storage does not match session identity")
	}
	if p.EncodedStorage != EncodeURIComponent(p.Storage) {
		return errors.New("plan: encoded storage is inconsistent")
	}
	if !identityNonceRe.MatchString(p.IdentityNonce) || p.IdentityKey != IdentityValueKey {
		return errors.New("plan: identity value is invalid")
	}
	if p.Port < 1 || p.Port > 65535 {
		return errors.New("plan: port is invalid")
	}
	if p.RequestCache < MinRequestCacheSize || p.RequestCache > MaxRequestCacheSize {
		return errors.New("plan: request cache size is invalid")
	}
	if err := validateInstallation(p.Installation); err != nil {
		return err
	}
	if err := p.validatePluginPlan(); err != nil {
		return err
	}
	if !slices.Equal(p.Argv, buildArgv(p)) {
		return errors.New("plan: argv does not match the managed baseline")
	}

	startingDataDir := filepath.Join(p.Paths.RuntimeRoot(), startingDirName)
	configsRoot := filepath.Join(p.Paths.RuntimeRoot(), configsDirName)
	metadataRoot := filepath.Join(startingDataDir, startingAppDataDirName)
	expectedMain := p.Installation.MainEntry + "#" + p.EncodedStorage + "#"
	checks := map[string]bool{
		"starting data dir":  p.StartingDataDir == startingDataDir,
		"configs root":       p.ConfigsRoot == configsRoot,
		"config path":        p.ConfigPath == filepath.Join(configsRoot, p.CandidateID+".json"),
		"expected main":      p.ExpectedMain == expectedMain,
		"metadata file":      p.MetadataFile == filepath.Join(metadataRoot, EncodeURIComponent("#"+p.EncodedStorage+"#")),
		"legacy metadata":    p.LegacyMetadataFallbackFile == filepath.Join(metadataRoot, EncodeURIComponent(expectedMain)),
		"starting error":     p.ErrorFile == filepath.Join(metadataRoot, "error."+EncodeURIComponent(expectedMain)),
		"storage directory":  p.StorageDir == filepath.Join(p.Installation.CustomDirsRoot, p.EncodedStorage),
		"starting data root": filepath.Base(p.StartingDataDir) == startingDirName,
		"configs basename":   filepath.Base(p.ConfigPath) == p.CandidateID+".json",
	}
	for name, ok := range checks {
		if !ok {
			return fmt.Errorf("plan: %s does not match the managed layout", name)
		}
	}
	if !strings.HasPrefix(p.StartingDataDir, p.Paths.RuntimeRoot()+string(filepath.Separator)) {
		return errors.New("plan: starting data dir escapes the w2x runtime root")
	}
	if !strings.HasPrefix(p.ConfigPath, p.ConfigsRoot+string(filepath.Separator)) {
		return errors.New("plan: config path escapes the configs root")
	}
	// 文件名长度必须在任何副作用之前判定：超限时 spawning 前那次 lstat 只会返回 ENAMETOOLONG，
	// 既不能证明 artifact 不存在，也不能被当成“文件已存在”。
	if err := p.validateArtifactNames(); err != nil {
		return err
	}
	return p.validateEnv()
}

// validatePluginPlan 校验归并结果与 config 的 allowPluginList 完全一致。
func (p Plan) validatePluginPlan() error {
	switch p.Plugins.Mode {
	case PluginModeDefault:
		if len(p.Plugins.Requested) != 0 || len(p.AllowPluginList) != 0 || p.DisabledPluginSentinel != "" {
			return errors.New("plan: default plugin mode carries plugin configuration")
		}
	case PluginModeAllowlist:
		if len(p.AllowPluginList) != len(p.Plugins.Requested) {
			return errors.New("plan: allowlist length is inconsistent")
		}
		for index, plugin := range p.Plugins.Requested {
			if p.AllowPluginList[index] != plugin.Protocol {
				return errors.New("plan: allowlist order is inconsistent")
			}
			if !protocolPattern.MatchString(plugin.Protocol) {
				return errors.New("plan: plugin protocol is invalid")
			}
		}
		if p.DisabledPluginSentinel != "" {
			return errors.New("plan: allowlist mode carries a disabled sentinel")
		}
	case PluginModeDisabled:
		if len(p.Plugins.Requested) != 0 || len(p.AllowPluginList) != 1 ||
			p.AllowPluginList[0] != p.DisabledPluginSentinel {
			return errors.New("plan: disabled plugin mode is inconsistent")
		}
		if err := ValidatePluginSentinel(p.DisabledPluginSentinel); err != nil {
			return err
		}
	default:
		return errors.New("plan: unknown plugin mode")
	}
	return nil
}

// validateInstallation 校验冻结安装的所有路径都是绝对路径，且 Node 与 starting 执行路径一致。
func validateInstallation(installation install.Installation) error {
	if installation.Version == "" {
		return errors.New("plan: installation version is missing")
	}
	required := map[string]string{
		"node executable": installation.NodeExecutable,
		"whistle entry":   installation.CliEntry,
		"whistle main":    installation.MainEntry,
		"package root":    installation.PackageRoot,
		"whistle data":    installation.WhistleDataBase,
		"custom dirs":     installation.CustomDirsRoot,
	}
	for name, value := range required {
		if !filepath.IsAbs(value) || filepath.Clean(value) != value {
			return fmt.Errorf("plan: installation %s must be a clean absolute path", name)
		}
	}
	return nil
}

// StartingMetadata 是 starting 8.0.3 canonical metadata 中与所有权相关的字段。
//
// PID 与 BootstrapPID 只表示字段存在；null/0/负数在解析阶段被视为 malformed，不会写成 0。
type StartingMetadata struct {
	// Main 是 starting 记录的 expectedMain。
	Main string
	// Storage 是 options.storage 里的 logical storage。
	Storage string
	// PID 是已完成的 main PID 字段。
	PID int
	// HasPID 表示 pid 字段存在。
	HasPID bool
	// BootstrapPID 是启动期的 _pid 字段。
	BootstrapPID int
	// HasBootstrapPID 表示 _pid 字段存在。
	HasBootstrapPID bool
}

// Config 是 generated config 的唯一允许形状。
//
// 字段与 JSON key 一一对应；Builder 不接收任意 object merge，并在序列化前再次校验 exact-key
// allowlist，避免 host/port/storage/baseDir/rcPath/mode/凭据/plugin path 通过 config 覆盖 argv。
type Config struct {
	Values              map[string]string `json:"values"`
	ReplaceValues       bool              `json:"replaceValues"`
	AllowMultipleChoice bool              `json:"allowMultipleChoice"`
	DisableAllRules     bool              `json:"disableAllRules"`
	DisableAllPlugins   bool              `json:"disableAllPlugins"`
	AllowPluginList     []string          `json:"allowPluginList,omitempty"`
}

var allowedConfigKeys = map[string]struct{}{
	"values":              {},
	"replaceValues":       {},
	"allowMultipleChoice": {},
	"disableAllRules":     {},
	"disableAllPlugins":   {},
	"allowPluginList":     {},
}

var requiredConfigKeys = []string{
	"values", "replaceValues", "allowMultipleChoice", "disableAllRules", "disableAllPlugins",
}

// ConfigPayload 返回 generated config 的精确 key/value 形状。
func (p Plan) ConfigPayload() (map[string]any, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	payload := map[string]any{
		"values":              map[string]any{p.IdentityKey: p.IdentityNonce},
		"replaceValues":       true,
		"allowMultipleChoice": true,
		"disableAllRules":     false,
		"disableAllPlugins":   false,
	}
	if p.Plugins.Mode != PluginModeDefault {
		list := make([]any, 0, len(p.AllowPluginList))
		for _, protocol := range p.AllowPluginList {
			list = append(list, protocol)
		}
		payload["allowPluginList"] = list
	}
	if err := validateConfigPayload(payload); err != nil {
		return nil, err
	}
	return payload, nil
}

// ConfigJSON 序列化 generated config；调用方在 spawn 前以 0600 独占写入该内容。
func (p Plan) ConfigJSON() ([]byte, error) {
	payload, err := p.ConfigPayload()
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}

// validateConfigPayload 是运行时 guard：即使未来重构改动了 payload，也不能悄悄加入 baseline override。
func validateConfigPayload(payload map[string]any) error {
	if len(payload) != len(requiredConfigKeys) && len(payload) != len(requiredConfigKeys)+1 {
		return errors.New("plan: generated config has an unexpected key count")
	}
	for key := range payload {
		if _, allowed := allowedConfigKeys[key]; !allowed {
			return fmt.Errorf("plan: generated config key is not allowed: %s", key)
		}
	}
	for _, key := range requiredConfigKeys {
		if _, present := payload[key]; !present {
			return fmt.Errorf("plan: generated config key is required: %s", key)
		}
	}
	values, ok := payload["values"].(map[string]any)
	if !ok || len(values) != 1 {
		return errors.New("plan: generated config values must contain exactly the identity value")
	}
	for key, value := range values {
		if key != IdentityValueKey {
			return errors.New("plan: generated config values contain an unknown key")
		}
		if text, ok := value.(string); !ok || !identityNonceRe.MatchString(text) {
			return errors.New("plan: generated config identity value is invalid")
		}
	}
	for _, key := range []string{"replaceValues", "allowMultipleChoice"} {
		if value, ok := payload[key].(bool); !ok || !value {
			return fmt.Errorf("plan: generated config %s must be true", key)
		}
	}
	for _, key := range []string{"disableAllRules", "disableAllPlugins"} {
		if value, ok := payload[key].(bool); !ok || value {
			return fmt.Errorf("plan: generated config %s must be false", key)
		}
	}
	if raw, present := payload["allowPluginList"]; present {
		list, ok := raw.([]any)
		if !ok || len(list) == 0 {
			return errors.New("plan: generated config allowPluginList must be a non-empty array")
		}
		for _, item := range list {
			protocol, ok := item.(string)
			if !ok || !protocolPattern.MatchString(protocol) {
				return errors.New("plan: generated config allowPluginList entry is invalid")
			}
		}
	}
	return nil
}
