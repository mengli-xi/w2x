package plan

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/storage"
	"w2x/internal/whistle/install"
)

const (
	testSessionID = "3f0f2c3a-1b2c-4d5e-8f90-112233445566"
	testSuffix    = "0123456789abcdef0123456789abcdef"
	testNonce     = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	testCandidate = "candidate-1"
)

// shortTempDir 返回 /tmp 下的短路径临时目录。
//
// starting 8.0.3 把 expectedMain 的完整路径编码成单段文件名，Build/Validate 会拒绝超过 255 字节
// 的名字；评审环境的 TMPDIR 可能本身就接近该上限，因此测试用短根，避免测试自身触发长度检查。
func shortTempDir(t *testing.T) string {
	t.Helper()
	directory, err := os.MkdirTemp("/tmp", "w2x-plan-")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	return directory
}

// testPaths 构造临时 HOME 下的 storage.Paths。
func testPaths(t *testing.T) storage.Paths {
	t.Helper()
	paths, err := storage.NewPaths(shortTempDir(t))
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	return paths
}

// testInstallation 构造绝对路径的冻结安装，不访问真实 Whistle。
func testInstallation(t *testing.T) install.Installation {
	t.Helper()
	root := shortTempDir(t)
	return install.Installation{
		Version:         "2.10.9",
		StartingVersion: "8.0.3",
		PackageRoot:     filepath.Join(root, "node_modules", "whistle"),
		CliEntry:        filepath.Join(root, "node_modules", "whistle", "bin", "whistle.js"),
		MainEntry:       filepath.Join(root, "node_modules", "whistle", "index.js"),
		NodeExecutable:  filepath.Join(root, "bin", "node"),
		NodeVersion:     "24.0.0",
		WhistleDataBase: filepath.Join(root, "whistle-data"),
		WhistleDataRoot: filepath.Join(root, "whistle-data", ".whistle"),
		CustomDirsRoot:  filepath.Join(root, "whistle-data", ".whistle", "custom_dirs"),
		Source:          install.SourceManaged,
	}
}

// testOptions 返回一组可直接 Build 的合法输入。
func testOptions(t *testing.T) Options {
	t.Helper()
	return Options{
		Paths:            testPaths(t),
		Installation:     testInstallation(t),
		SessionID:        testSessionID,
		StorageSuffix:    testSuffix,
		CandidateID:      testCandidate,
		Port:             18899,
		RequestCacheSize: 3000,
		IdentityNonce:    testNonce,
		Plugins:          PluginInput{AllowGlobal: true},
		SourceEnv:        []string{"PATH=/usr/bin", "HOME=/tmp/example", "LANG=C"},
	}
}

// buildTestPlan 构造计划并把错误转成 fatal。
func buildTestPlan(t *testing.T, mutate func(*Options)) Plan {
	t.Helper()
	options := testOptions(t)
	if mutate != nil {
		mutate(&options)
	}
	result, err := Build(options)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return result
}

func TestEncodeURIComponent(t *testing.T) {
	cases := map[string]string{
		"w2x-go1-abc-DEF":            "w2x-go1-abc-DEF",
		"#w2x-go1-abc#":              "%23w2x-go1-abc%23",
		"a b":                        "a%20b",
		"/Users/x/index.js#storage#": "%2FUsers%2Fx%2Findex.js%23storage%23",
		"-_.!~*'()":                  "-_.!~*'()",
		"中文":                         "%E4%B8%AD%E6%96%87",
	}
	for input, expected := range cases {
		if actual := EncodeURIComponent(input); actual != expected {
			t.Errorf("EncodeURIComponent(%q) = %q, want %q", input, actual, expected)
		}
	}
}

func TestBuildArgvAndStorage(t *testing.T) {
	p := buildTestPlan(t, nil)
	expectedStorage := "w2x-go1-" + testSessionID + "-" + testSuffix
	if p.Storage != expectedStorage {
		t.Fatalf("storage = %q", p.Storage)
	}
	expectedArgv := []string{
		"start",
		"-S", expectedStorage,
		"-p", "18899",
		"-H", "0.0.0.0",
		"-M", "capture",
		"-R", "3000",
		"--rcPath", "none",
		"--no-prev-options",
		"--config", p.ConfigPath,
	}
	if strings.Join(p.Argv, "\x00") != strings.Join(expectedArgv, "\x00") {
		t.Fatalf("argv = %#v\nwant %#v", p.Argv, expectedArgv)
	}
	if !filepath.IsAbs(p.ConfigPath) || filepath.Ext(p.ConfigPath) != ".json" {
		t.Fatalf("config path = %q", p.ConfigPath)
	}
}

func TestBuildDisabledModeArgv(t *testing.T) {
	p := buildTestPlan(t, func(options *Options) {
		options.Plugins = PluginInput{AllowGlobal: false}
		options.DisabledPluginSentinel = "w2xsentinel"
	})
	want := []string{"--no-global-plugins", "--config", p.ConfigPath}
	if strings.Join(p.Argv[len(p.Argv)-len(want):], "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("argv tail = %#v", p.Argv)
	}
}

func TestBuildPathsMatchStartingFormulas(t *testing.T) {
	p := buildTestPlan(t, nil)
	metadataRoot := filepath.Join(p.Paths.RuntimeRoot(), "starting", ".startingAppData")
	if p.StartingDataDir != filepath.Join(p.Paths.RuntimeRoot(), "starting") {
		t.Fatalf("starting dir = %q", p.StartingDataDir)
	}
	if p.ConfigsRoot != filepath.Join(p.Paths.RuntimeRoot(), "configs") {
		t.Fatalf("configs root = %q", p.ConfigsRoot)
	}
	if p.ExpectedMain != p.Installation.MainEntry+"#"+p.EncodedStorage+"#" {
		t.Fatalf("expected main = %q", p.ExpectedMain)
	}
	if p.MetadataFile != filepath.Join(metadataRoot, "%23"+p.EncodedStorage+"%23") {
		t.Fatalf("metadata = %q", p.MetadataFile)
	}
	if p.LegacyMetadataFallbackFile != filepath.Join(metadataRoot, EncodeURIComponent(p.ExpectedMain)) {
		t.Fatalf("legacy metadata = %q", p.LegacyMetadataFallbackFile)
	}
	if p.ErrorFile != filepath.Join(metadataRoot, "error."+EncodeURIComponent(p.ExpectedMain)) {
		t.Fatalf("error file = %q", p.ErrorFile)
	}
	if p.StorageDir != filepath.Join(p.Installation.CustomDirsRoot, p.EncodedStorage) {
		t.Fatalf("storage dir = %q", p.StorageDir)
	}
}

func TestBuildSanitizedEnvironment(t *testing.T) {
	p := buildTestPlan(t, func(options *Options) {
		options.SourceEnv = []string{
			"PATH=/usr/bin",
			"STARTING_DATA_DIR=/user/starting",
			"STARTING_EXEC_PATH=/user/node",
			"STARTING_OTHER=1",
			"PFORK_MODE=inline",
			"PFORK_EXEC_PATH=/user/evil-node",
			"WHISTLE_MODE=debug",
			"WHISTLE_PLUGIN_EXEC_PATH=/user/plugin-node",
			"WHISTLE_PLUGINS_PATH=/user/plugins",
			"NODE_OPTIONS=--require=/user/hook.js",
			"NODE_PATH=/user/modules",
			"WHISTLE_PATH=/user/data",
			"LANG=C",
		}
	})
	env := envMap(p.Env)
	for _, key := range []string{
		"STARTING_OTHER", "PFORK_MODE", "PFORK_EXEC_PATH", "WHISTLE_MODE",
		"WHISTLE_PLUGIN_EXEC_PATH", "WHISTLE_PLUGINS_PATH", "NODE_OPTIONS", "NODE_PATH",
	} {
		if _, present := env[key]; present {
			t.Errorf("environment retains %s", key)
		}
	}
	if env["STARTING_DATA_DIR"] != p.StartingDataDir {
		t.Errorf("STARTING_DATA_DIR = %q", env["STARTING_DATA_DIR"])
	}
	if env["STARTING_EXEC_PATH"] != p.Installation.NodeExecutable {
		t.Errorf("STARTING_EXEC_PATH = %q", env["STARTING_EXEC_PATH"])
	}
	if env["WHISTLE_PATH"] != p.Installation.WhistleDataBase {
		t.Errorf("WHISTLE_PATH = %q", env["WHISTLE_PATH"])
	}
	if env["PATH"] != "/usr/bin" || env["LANG"] != "C" {
		t.Errorf("ordinary environment changed: %#v", env)
	}
}

func TestBuildEnvironmentRejectsDuplicatesAndMalformedEntries(t *testing.T) {
	options := testOptions(t)
	options.SourceEnv = []string{"PATH=/usr/bin", "PATH=/bin"}
	if _, err := Build(options); err == nil {
		t.Fatal("duplicate environment key must be rejected")
	}
	options = testOptions(t)
	options.SourceEnv = []string{"NO_EQUALS"}
	if _, err := Build(options); err == nil {
		t.Fatal("malformed environment entry must be rejected")
	}
}

func TestBuildConfigDefaultMode(t *testing.T) {
	p := buildTestPlan(t, nil)
	payload, err := p.ConfigPayload()
	if err != nil {
		t.Fatalf("ConfigPayload: %v", err)
	}
	if len(payload) != 5 {
		t.Fatalf("keys = %#v", payload)
	}
	for _, key := range []string{"host", "port", "storage", "baseDir", "dataDirname", "rcPath", "mode"} {
		if _, present := payload[key]; present {
			t.Fatalf("config contains forbidden key %s", key)
		}
	}
	values := payload["values"].(map[string]any)
	if values[IdentityValueKey] != testNonce {
		t.Fatalf("identity value = %#v", values)
	}
	if _, present := payload["allowPluginList"]; present {
		t.Fatal("default mode must omit allowPluginList")
	}
	encoded, err := p.ConfigJSON()
	if err != nil {
		t.Fatalf("ConfigJSON: %v", err)
	}
	if !strings.HasSuffix(string(encoded), "\n") {
		t.Fatal("config JSON must end with LF")
	}
	var roundTrip map[string]any
	if err := json.Unmarshal(encoded, &roundTrip); err != nil {
		t.Fatalf("config JSON: %v", err)
	}
	if len(roundTrip) != 5 {
		t.Fatalf("round trip keys = %#v", roundTrip)
	}
}

func TestBuildConfigAllowlistAndDisabled(t *testing.T) {
	p := buildTestPlan(t, func(options *Options) {
		options.Plugins = PluginInput{AllowGlobal: true, Names: []string{"whistle.zeta", "alpha"}}
	})
	payload, err := p.ConfigPayload()
	if err != nil {
		t.Fatalf("ConfigPayload: %v", err)
	}
	list := payload["allowPluginList"].([]any)
	if len(list) != 2 || list[0] != "alpha" || list[1] != "zeta" {
		t.Fatalf("allowPluginList = %#v", list)
	}

	disabled := buildTestPlan(t, func(options *Options) {
		options.Plugins = PluginInput{AllowGlobal: false}
		options.DisabledPluginSentinel = "w2xsentinel"
	})
	payload, err = disabled.ConfigPayload()
	if err != nil {
		t.Fatalf("ConfigPayload: %v", err)
	}
	list = payload["allowPluginList"].([]any)
	if len(list) != 1 || list[0] != "w2xsentinel" {
		t.Fatalf("disabled allowPluginList = %#v", list)
	}
}

func TestConfigAllowlistRejectsExtraKeys(t *testing.T) {
	payload := map[string]any{
		"values":              map[string]any{IdentityValueKey: testNonce},
		"replaceValues":       true,
		"allowMultipleChoice": true,
		"disableAllRules":     false,
		"disableAllPlugins":   false,
		"host":                "127.0.0.1",
	}
	if err := validateConfigPayload(payload); err == nil {
		t.Fatal("extra config key must be rejected")
	}
	delete(payload, "host")
	payload["values"] = map[string]any{"other": testNonce}
	if err := validateConfigPayload(payload); err == nil {
		t.Fatal("unknown identity value key must be rejected")
	}
}

func TestBuildRejectsInvalidInputs(t *testing.T) {
	cases := map[string]func(*Options){
		"session id":     func(options *Options) { options.SessionID = "not-a-uuid" },
		"suffix":         func(options *Options) { options.StorageSuffix = "ABC" },
		"nonce":          func(options *Options) { options.IdentityNonce = "short" },
		"candidate":      func(options *Options) { options.CandidateID = "../escape" },
		"port":           func(options *Options) { options.Port = 0 },
		"cache low":      func(options *Options) { options.RequestCacheSize = 599 },
		"cache high":     func(options *Options) { options.RequestCacheSize = 10001 },
		"relative paths": func(options *Options) { options.Installation.MainEntry = "index.js" },
	}
	for name, mutate := range cases {
		options := testOptions(t)
		mutate(&options)
		if _, err := Build(options); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
}

func TestBuildAcceptsCacheBoundaries(t *testing.T) {
	for _, size := range []int{600, 10000} {
		p := buildTestPlan(t, func(options *Options) { options.RequestCacheSize = size })
		if p.RequestCache != size {
			t.Fatalf("cache = %d", p.RequestCache)
		}
	}
}

func TestValidateRejectsTamperedPaths(t *testing.T) {
	p := buildTestPlan(t, nil)
	tampered := p
	tampered.MetadataFile = filepath.Join(t.TempDir(), "metadata")
	if err := tampered.Validate(); err == nil {
		t.Fatal("tampered metadata path must be rejected")
	}
	tampered = p
	tampered.Storage = "w2x-go1-other-" + testSuffix
	if err := tampered.Validate(); err == nil {
		t.Fatal("tampered storage must be rejected")
	}
	tampered = p
	tampered.Env = append([]string{}, p.Env...)
	tampered.Env = append(tampered.Env, "PFORK_MODE=inline")
	if err := tampered.Validate(); err == nil {
		t.Fatal("retained PFORK key must be rejected")
	}
	tampered = p
	tampered.Argv = append([]string{}, p.Argv...)
	tampered.Argv[1] = "stop"
	if err := tampered.Validate(); err == nil {
		t.Fatal("tampered argv must be rejected")
	}
}

func TestNormalizePlugins(t *testing.T) {
	planDefault, err := NormalizePlugins(nil, true)
	if err != nil || planDefault.Mode != PluginModeDefault {
		t.Fatalf("default = %+v, %v", planDefault, err)
	}
	planDisabled, err := NormalizePlugins(nil, false)
	if err != nil || planDisabled.Mode != PluginModeDisabled {
		t.Fatalf("disabled = %+v, %v", planDisabled, err)
	}
	if _, err := NormalizePlugins([]string{"script"}, false); err == nil {
		t.Fatal("plugin with --no-global-plugins must conflict")
	}

	merged, err := NormalizePlugins([]string{
		"zeta",
		"whistle.alpha",
		"@scope/whistle.beta",
		"whistle.alpha",
		"alpha",
	}, true)
	if err != nil {
		t.Fatalf("NormalizePlugins: %v", err)
	}
	if merged.Mode != PluginModeAllowlist || len(merged.Requested) != 3 {
		t.Fatalf("merged = %+v", merged)
	}
	if merged.Requested[0] != (RequestedPlugin{Protocol: "alpha", PackageName: "whistle.alpha"}) {
		t.Fatalf("alpha = %+v", merged.Requested[0])
	}
	if merged.Requested[1] != (RequestedPlugin{Protocol: "beta", PackageName: "@scope/whistle.beta"}) {
		t.Fatalf("beta = %+v", merged.Requested[1])
	}
	if merged.Requested[2] != (RequestedPlugin{Protocol: "zeta"}) {
		t.Fatalf("zeta = %+v", merged.Requested[2])
	}

	if _, err := NormalizePlugins([]string{"whistle.alpha", "@scope/whistle.alpha"}, true); err == nil {
		t.Fatal("different packages for one protocol must conflict")
	}
	// 同一 package 重复只保留一个。
	duplicate, err := NormalizePlugins([]string{"whistle.alpha", "whistle.alpha"}, true)
	if err != nil || len(duplicate.Requested) != 1 {
		t.Fatalf("duplicate = %+v, %v", duplicate, err)
	}
}

func TestNormalizePluginsRejectsInvalidForms(t *testing.T) {
	for _, raw := range []string{
		"http", "https", "file", "enable", "script.js", "../script",
		"https://example.com/plugin", "whistle.script@1.0.0", "Whistle.script",
		"@scope/other", "plain path/with space", "",
	} {
		if _, err := NormalizePlugins([]string{raw}, true); err == nil {
			t.Errorf("plugin %q must be rejected", raw)
		}
	}
	for _, raw := range []string{"script", "whistle.script", "@scope/whistle.script", "my-plugin_1"} {
		if _, err := NormalizePlugins([]string{raw}, true); err != nil {
			t.Errorf("plugin %q must be accepted: %v", raw, err)
		}
	}
}

func TestValidatePluginSentinel(t *testing.T) {
	for _, sentinel := range []string{"", "Upper", "with space", "http"} {
		if err := ValidatePluginSentinel(sentinel); err == nil {
			t.Errorf("sentinel %q must be rejected", sentinel)
		}
	}
	if err := ValidatePluginSentinel("w2xsentinel"); err != nil {
		t.Fatalf("valid sentinel rejected: %v", err)
	}
}

// envMap 把 KEY=VALUE 列表转成 map，便于断言。
func envMap(env []string) map[string]string {
	result := make(map[string]string, len(env))
	for _, entry := range env {
		if index := strings.IndexByte(entry, '='); index > 0 {
			result[entry[:index]] = entry[index+1:]
		}
	}
	return result
}
