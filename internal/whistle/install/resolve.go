package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"w2x/internal/protocol"
)

// 解析与安装对外使用的稳定错误码。契约见 docs/COMMANDS.md §1.6。
//
// 它们都是 operational（exit 1）：安装状态或环境不满足要求是可诊断的事实，不是用法错误。
const (
	CodeNotInstalled           = "WHISTLE_NOT_INSTALLED"
	CodeVersionUnsupported     = "WHISTLE_VERSION_UNSUPPORTED"
	CodeAPIIncompatible        = "WHISTLE_API_INCOMPATIBLE"
	CodeExecutableNotFound     = "WHISTLE_EXECUTABLE_NOT_FOUND"
	CodeArgvPathUnsupported    = "WHISTLE_ARGV_PATH_UNSUPPORTED"
	CodeNodeNotFound           = "NODE_NOT_FOUND"
	CodeNodeVersionUnsupported = "NODE_VERSION_UNSUPPORTED"
	CodeInstallFailed          = "WHISTLE_INSTALL_FAILED"
	CodeHomeInvalid            = "WHISTLE_HOME_INVALID"
)

// Source 说明这次安装来自 w2x 私有目录还是用户自己的 PATH，便于调用方显式区分两者。
type Source string

const (
	// SourceManaged 是 w2x 用 w2x setup 装进私有目录的版本。
	SourceManaged Source = "managed"
	// SourcePath 是 PATH 上用户自己的 w2 安装。
	SourcePath Source = "path"
)

// Installation 是当前实际选用的 Whistle 安装及其运行前置条件。
//
// 所有路径都是 realpath 之后的绝对路径，Session 创建时会把它们连同 Node 版本一起冻结进运行身份。
// NodeVersion 与 Source 用来明确“用哪份安装”。
type Installation struct {
	// Version 是 Whistle 版本，必须在支持矩阵内。
	Version string
	// StartingVersion 是随该 Whistle 一起安装的 starting 版本，必须等于矩阵声明。
	StartingVersion string
	// PackageRoot 是 Whistle 包根目录。
	PackageRoot string
	// CliEntry 是 bin.w2 指向的真实入口文件。
	CliEntry string
	// MainEntry 是 Whistle 主模块入口的真实路径。
	MainEntry string
	// NodeExecutable 是 PATH 上 node 的 realpath。
	NodeExecutable string
	// NodeVersion 是去掉 `v` 前缀的 Node 版本号。
	NodeVersion string
	// WhistleDataBase 是 Whistle 数据根（WHISTLE_PATH），与用户本地 Whistle 共用 CA。
	WhistleDataBase string
	// WhistleDataRoot 是 Whistle 自己创建的 <dataBase>/.whistle 目录。
	WhistleDataRoot string
	// CustomDirsRoot 是 Whistle 插件/自定义目录。
	CustomDirsRoot string
	// Source 说明安装来源。
	Source Source
}

// envWhistlePath 是 Whistle 数据根环境变量名。
const envWhistlePath = "WHISTLE_PATH"

// defaultWhistleDataDir 是 WHISTLE_PATH 为空时 Whistle 使用的默认数据目录名。
const defaultWhistleDataDir = ".WhistleAppData"

// whistlePackageDepthLimit 是从入口文件向上查找 Whistle 包目录的层数上限：
// 足够覆盖 npm/pnpm/bun 的嵌套布局，又不会一路走到文件系统根目录把无关 package.json 当成候选。
const whistlePackageDepthLimit = 6

// argvPathPattern 是 macOS 上可以逐字校验的 argv 路径字符集。
//
// ps 只展示空格分隔的 argv 文本，无法区分参数边界；含空格、引号或非 ASCII 的路径既无法证明所有权，
// 也不能安全地出现在启动命令里，因此必须在解析阶段拒绝，而不是等启动时才发现。
var argvPathPattern = regexp.MustCompile(`^[A-Za-z0-9_./:@%+=,-]+$`)

// nodeVersionPattern 匹配 `node --version` 的常规输出。
var nodeVersionPattern = regexp.MustCompile(`^v?([0-9]+)\.([0-9]+)\.([0-9]+)$`)

// Resolve 按固定顺序选择当前可用的 Whistle 安装。
//
// 顺序是 w2x 私有目录里支持矩阵内的版本 → PATH 上版本在矩阵内的 w2 → 都没有则 WHISTLE_NOT_INSTALLED
// （hint 指向 w2x setup）。找到候选但校验不通过时直接报错，不回退到下一个来源：静默换一个运行时会让
// 后续结果无法解释。Resolve 不写文件、不启动 Whistle。
func Resolve(ctx context.Context, deps Deps) (Installation, error) {
	d := deps.withDefaults()
	if err := requireHome(d.Home); err != nil {
		return Installation{}, err
	}
	core, source, err := selectInstallation(d)
	if err != nil {
		return Installation{}, err
	}
	return runtimeContract(ctx, d, core, source)
}

// requireHome 拒绝空或相对的 home 目录。
//
// 私有安装目录和默认数据根都由 home 推导；home 不可用时如果继续用相对路径，就会把状态写进当前工作
// 目录，产生一份看起来成功、但下次运行时找不到的安装。
func requireHome(home string) error {
	if home == "" || !filepath.IsAbs(home) {
		return protocol.NewError(protocol.CategoryOperational, CodeHomeInvalid,
			"User home directory could not be determined", protocol.Object{})
	}
	return nil
}

// whistleInstall 是某个目录里已装好的 Whistle 的可验证证据，不含 Node 与 Whistle 数据根。
type whistleInstall struct {
	version         string
	startingVersion string
	packageRoot     string
	cliEntry        string
	mainEntry       string
	enginesNode     string
}

// selectInstallation 依次尝试私有目录与 PATH，返回静态校验通过的安装证据。
func selectInstallation(d Deps) (whistleInstall, Source, error) {
	for _, spec := range supportedVersions {
		// 私有安装目录存在但 whistle 包不完整时属于损坏状态，交给 inspectInstallation 报错，
		// 不能跳过它去用 PATH 上那份，否则会静默换一个运行时。
		if !d.Files.IsDir(managedRoot(d.Home, spec.Version)) {
			continue
		}
		core, err := inspectInstallation(d.Files, managedPackageDir(d.Home, spec.Version), "")
		if err != nil {
			return whistleInstall{}, "", err
		}
		if _, err := checkContract(core); err != nil {
			return whistleInstall{}, "", err
		}
		return core, SourceManaged, nil
	}

	raw := findExecutableOnPath(d, "w2")
	if raw == "" {
		return whistleInstall{}, "", protocol.NewError(protocol.CategoryOperational, CodeNotInstalled,
			"No supported Whistle installation was found", protocol.Object{}).WithHints(setupHint())
	}
	cliEntry, err := d.Files.RealPath(raw)
	if err != nil {
		return whistleInstall{}, "", executableError(raw, "PATH w2 could not be resolved")
	}
	root, err := findWhistlePackageRoot(d.Files, cliEntry)
	if err != nil {
		return whistleInstall{}, "", err
	}
	core, err := inspectInstallation(d.Files, root, cliEntry)
	if err != nil {
		return whistleInstall{}, "", err
	}
	if _, err := checkContract(core); err != nil {
		return whistleInstall{}, "", err
	}
	return core, SourcePath, nil
}

// runtimeContract 把静态证据补成完整的 Installation：解析 Node、检查 argv 允许字符、解析数据根。
func runtimeContract(ctx context.Context, d Deps, core whistleInstall, source Source) (Installation, error) {
	nodeExecutable, nodeVersion, err := resolveNode(ctx, d, core.enginesNode)
	if err != nil {
		return Installation{}, err
	}
	// Node 与两个 Whistle 入口都会出现在 Session 启动 argv 里，必须先证明它们可逐字校验。
	for _, path := range []string{nodeExecutable, core.cliEntry, core.mainEntry} {
		if err := checkArgvPath(d.Platform, path); err != nil {
			return Installation{}, err
		}
	}
	base, err := whistleDataBase(d)
	if err != nil {
		return Installation{}, err
	}
	dataRoot := filepath.Join(base, ".whistle")
	return Installation{
		Version:         core.version,
		StartingVersion: core.startingVersion,
		PackageRoot:     core.packageRoot,
		CliEntry:        core.cliEntry,
		MainEntry:       core.mainEntry,
		NodeExecutable:  nodeExecutable,
		NodeVersion:     nodeVersion,
		WhistleDataBase: base,
		WhistleDataRoot: dataRoot,
		CustomDirsRoot:  filepath.Join(dataRoot, "custom_dirs"),
		Source:          source,
	}, nil
}

// checkContract 校验版本在支持矩阵内、starting 版本与矩阵声明一致，返回命中的矩阵行。
//
// 不符合矩阵时不做“尽力而为”的降级：w2x 大量依赖 Whistle 私有 API，版本漂移会让后续结果不可信，
// 因此直接失败（hint 指向 w2x setup），由用户决定装哪个版本。
func checkContract(core whistleInstall) (SupportedVersion, error) {
	spec, ok := supportedVersion(core.version)
	if !ok {
		return SupportedVersion{}, protocol.NewError(protocol.CategoryOperational, CodeVersionUnsupported,
			"Installed Whistle version is not supported",
			protocol.Object{"version": core.version}).WithHints(setupHint())
	}
	if core.startingVersion != spec.StartingVersion {
		return SupportedVersion{}, protocol.NewError(protocol.CategoryOperational, CodeAPIIncompatible,
			"Installed starting metadata contract is not supported",
			protocol.Object{
				"version":                 core.version,
				"startingVersion":         core.startingVersion,
				"expectedStartingVersion": spec.StartingVersion,
			}).WithHints(setupHint())
	}
	return spec, nil
}

// inspectInstallation 静态校验 dir 下的 Whistle 安装并返回证据。
//
// expectedCliEntry 非空时要求包内 bin.w2 的真实路径与它完全一致（PATH 场景：确保这个入口确实属于这份
// 安装，而不是同名脚本或另一份 whistle）。它不启动 Node，也不判断版本是否在支持矩阵内。
func inspectInstallation(f Files, dir, expectedCliEntry string) (whistleInstall, error) {
	packagePath := filepath.Join(dir, "package.json")
	raw, err := f.ReadFile(packagePath)
	if err != nil {
		return whistleInstall{}, executableError(packagePath, "Whistle package metadata is not readable")
	}
	var pkg struct {
		Name    string          `json:"name"`
		Version string          `json:"version"`
		Main    string          `json:"main"`
		Bin     json.RawMessage `json:"bin"`
		Engines *struct {
			Node string `json:"node"`
		} `json:"engines"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil || pkg.Name != "whistle" || pkg.Version == "" {
		return whistleInstall{}, executableError(packagePath, "Whistle package metadata is invalid")
	}
	binW2 := binW2Of(pkg.Bin)
	if binW2 == "" {
		return whistleInstall{}, executableError(packagePath, "Whistle package does not declare bin.w2")
	}
	root, err := f.RealPath(dir)
	if err != nil {
		return whistleInstall{}, executableError(dir, "Whistle package root could not be resolved")
	}
	cliEntry, err := f.RealPath(filepath.Join(root, binW2))
	if err != nil {
		return whistleInstall{}, executableError(filepath.Join(root, binW2), "Whistle w2 CLI entry is missing")
	}
	if expectedCliEntry != "" && cliEntry != expectedCliEntry {
		return whistleInstall{}, executableError(expectedCliEntry, "PATH w2 does not match the Whistle package bin.w2")
	}
	// whistle 2.10.9 没有声明 main，npm 的默认入口是包根目录的 index.js。
	main := pkg.Main
	if main == "" {
		main = "index.js"
	}
	mainEntry, err := f.RealPath(filepath.Join(root, main))
	if err != nil {
		return whistleInstall{}, executableError(filepath.Join(root, main), "Whistle main entry is missing")
	}
	startingVersion, err := findStartingVersion(f, root)
	if err != nil {
		return whistleInstall{}, err
	}
	enginesNode := ""
	if pkg.Engines != nil {
		enginesNode = pkg.Engines.Node
	}
	return whistleInstall{
		version:         pkg.Version,
		startingVersion: startingVersion,
		packageRoot:     root,
		cliEntry:        cliEntry,
		mainEntry:       mainEntry,
		enginesNode:     enginesNode,
	}, nil
}

// findStartingVersion 读取与这份 Whistle 一起安装的 starting 版本。
//
// 两份候选对应实际存在的两种布局：用户自己 npm install -g 时依赖嵌在 whistle/node_modules 下；
// w2x setup 用 npm ci 安装时 starting 会被提升到安装根的 node_modules 下（即 whistle 目录的兄弟）。
// 只看这两处，不向更上层目录搜索，避免把无关目录里的 starting 版本当成这份安装的一部分。
func findStartingVersion(f Files, packageDir string) (string, error) {
	nested := filepath.Join(packageDir, "node_modules", "starting", "package.json")
	hoisted := filepath.Join(filepath.Dir(packageDir), "starting", "package.json")
	for _, candidate := range []string{nested, hoisted} {
		if _, err := f.ReadFile(candidate); err != nil {
			continue
		}
		return readPackageVersion(f, candidate)
	}
	return "", executableError(nested, "Starting package metadata is missing")
}

// binW2Of 从 package.json 的 bin 字段取 w2 的相对路径；只接受对象形式且值非空。
func binW2Of(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var bins map[string]string
	if err := json.Unmarshal(raw, &bins); err != nil {
		return ""
	}
	return bins["w2"]
}

// readPackageVersion 读取 npm 包的 version 字段；缺失或非法都视为元数据损坏。
func readPackageVersion(f Files, packagePath string) (string, error) {
	raw, err := f.ReadFile(packagePath)
	if err != nil {
		return "", executableError(packagePath, "Package version metadata is not readable")
	}
	var pkg struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil || pkg.Version == "" {
		return "", executableError(packagePath, "Package version metadata is invalid")
	}
	return pkg.Version, nil
}

// findWhistlePackageRoot 从入口文件所在目录向上最多 whistlePackageDepthLimit 层，找 name 为 whistle 的
// package.json 所在目录。
func findWhistlePackageRoot(f Files, cliEntry string) (string, error) {
	dir := filepath.Dir(cliEntry)
	for depth := 0; depth < whistlePackageDepthLimit; depth++ {
		if raw, err := f.ReadFile(filepath.Join(dir, "package.json")); err == nil {
			var pkg struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(raw, &pkg) == nil && pkg.Name == "whistle" {
				return dir, nil
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", executableError(cliEntry, "PATH w2 is not owned by a Whistle package")
}

// resolveNode 从 PATH 找 node，解析 realpath 与版本，并校验它满足 Whistle 声明的 engines.node 下限。
//
// w2x 不安装 Node：找不到或版本过低都是明确失败（NODE_NOT_FOUND / NODE_VERSION_UNSUPPORTED），
// 不尝试下载、切换或猜测其他 Node。
func resolveNode(ctx context.Context, d Deps, enginesNode string) (string, string, error) {
	minimum, ok := parseEnginesNodeMinimum(enginesNode)
	if !ok {
		// 无法证明的 Node 版本声明一律按不兼容处理，避免用未验证的运行时启动 Whistle。
		return "", "", protocol.NewError(protocol.CategoryOperational, CodeAPIIncompatible,
			"Whistle engines.node declaration is not supported",
			protocol.Object{"enginesNode": enginesNode}).WithHints(setupHint())
	}
	raw := findExecutableOnPath(d, "node")
	if raw == "" {
		return "", "", nodeError("Node.js executable was not found on PATH", protocol.Object{})
	}
	executable, err := d.Files.RealPath(raw)
	if err != nil {
		return "", "", nodeError("Node.js executable could not be resolved", protocol.Object{"path": raw})
	}
	res, err := d.Runner.Run(ctx, Command{Path: executable, Args: []string{"--version"}})
	if err != nil {
		// 取消不是 Node 的问题，保留 context 语义让 CLI 输出 CLI_COMMAND_CANCELLED。
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", "", err
		}
		return "", "", nodeError("Node.js version could not be read", protocol.Object{"path": executable})
	}
	version, ok := parseNodeVersion(res.Stdout, res.ExitCode)
	if !ok {
		return "", "", nodeError("Node.js version could not be read", protocol.Object{"path": executable})
	}
	if !version.atLeast(minimum) {
		return "", "", protocol.NewError(protocol.CategoryOperational, CodeNodeVersionUnsupported,
			"Node.js version is lower than the version required by Whistle",
			protocol.Object{
				"version":  version.String(),
				"required": minimum.String(),
			}).WithHints(nodeHint())
	}
	return executable, version.String(), nil
}

// whistleDataBase 按 WHISTLE_PATH 解析 Whistle 数据根。
//
// 未设置或空值用 <home>/.WhistleAppData，允许 "~/"（含全角波浪号）相对 home 展开，其他值相对当前工作
// 目录取绝对路径。数据根必须与用户本地 Whistle 共用，这样 CA 和已信任的设备证书继续有效。
func whistleDataBase(d Deps) (string, error) {
	value, ok := d.LookupEnv(envWhistlePath)
	if !ok || value == "" {
		return filepath.Join(d.Home, defaultWhistleDataDir), nil
	}
	for _, prefix := range []string{"~/", "～/"} {
		if rest, found := strings.CutPrefix(value, prefix); found {
			return filepath.Join(d.Home, rest), nil
		}
	}
	abs, err := filepath.Abs(value)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", envWhistlePath, err)
	}
	return abs, nil
}

// findExecutableOnPath 按 PATH 顺序返回第一个可执行文件的路径（未解析符号链接）。
//
// PATH 未设置或没有命中返回空串，由调用方决定错误语义。这里不处理 Windows 的 .cmd 包装：
// 首版只支持 darwin/linux（argv 允许字符检查也只对 darwin 生效）。
func findExecutableOnPath(d Deps, name string) string {
	value, ok := d.LookupEnv("PATH")
	if !ok {
		return ""
	}
	for _, dir := range filepath.SplitList(value) {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, name)
		if d.Files.IsExecutable(candidate) {
			return candidate
		}
	}
	return ""
}

// checkArgvPath 校验路径只使用可在 argv 中逐字校验的字符集。
//
// 该限制只在 darwin 生效：Linux 可以读 /proc 拿到 argv 边界，macOS 只能看 ps 的
// 空格分隔文本。违反限制时报错而不是静默放行，否则 Session 所有权证明会建立在不可靠的匹配上。
func checkArgvPath(platform, path string) error {
	if platform != "darwin" || argvPathPattern.MatchString(path) {
		return nil
	}
	return protocol.NewError(protocol.CategoryOperational, CodeArgvPathUnsupported,
		"Whistle, Node and w2x paths must use only [A-Za-z0-9_./:@%+=,-]",
		protocol.Object{"path": path}).WithHints(argvPathHint())
}

// semver 是只用于比较下限的三段式版本号；不实现完整 semver（预发布、通配），够当前契约使用。
type semver struct {
	major int
	minor int
	patch int
}

// parseSemver 解析 1–3 段数字版本号；多余字符或空段都视为非法。
func parseSemver(raw string) (semver, bool) {
	parts := strings.Split(raw, ".")
	if len(parts) == 0 || len(parts) > 3 {
		return semver{}, false
	}
	values := make([]int, 3)
	for i, part := range parts {
		if part == "" {
			return semver{}, false
		}
		value := 0
		for _, r := range part {
			if r < '0' || r > '9' {
				return semver{}, false
			}
			value = value*10 + int(r-'0')
		}
		values[i] = value
	}
	return semver{major: values[0], minor: values[1], patch: values[2]}, true
}

// atLeast 报告 v 是否不低于 other。
func (v semver) atLeast(other semver) bool {
	if v.major != other.major {
		return v.major > other.major
	}
	if v.minor != other.minor {
		return v.minor > other.minor
	}
	return v.patch >= other.patch
}

// String 返回 "major.minor.patch" 形式。
func (v semver) String() string {
	return fmt.Sprintf("%d.%d.%d", v.major, v.minor, v.patch)
}

// parseNodeVersion 解析 `node --version` 的输出；非零退出码或输出不符合 semver 都视为不可读。
func parseNodeVersion(stdout []byte, exitCode int) (semver, bool) {
	if exitCode != 0 {
		return semver{}, false
	}
	text := strings.TrimSpace(string(stdout))
	match := nodeVersionPattern.FindStringSubmatch(text)
	if match == nil {
		return semver{}, false
	}
	version, ok := parseSemver(strings.Join(match[1:4], "."))
	return version, ok
}

// parseEnginesNodeMinimum 解析 Whistle 声明的 engines.node 下限（首版只有 ">= 8.8" 形式）。
// 无法证明的声明返回 false，由调用方按不兼容处理。
func parseEnginesNodeMinimum(declaration string) (semver, bool) {
	trimmed := strings.TrimSpace(declaration)
	rest, ok := strings.CutPrefix(trimmed, ">=")
	if !ok {
		return semver{}, false
	}
	return parseSemver(strings.TrimSpace(rest))
}

// setupHint 是所有“这台机器没有可用 Whistle”类错误的恢复建议。
func setupHint() protocol.Hint {
	return protocol.Hint{
		Code:    "WHISTLE_SETUP",
		Kind:    protocol.HintNextStep,
		Message: "Install the supported Whistle runtime with w2x setup.",
		Command: protocol.HintCommandOrNil([]string{"setup"}),
	}
}

// nodeHint 说明 Node 必须由用户自己准备：w2x 不下载也不切换 Node。
func nodeHint() protocol.Hint {
	return protocol.Hint{
		Code:    "NODE_REQUIRED",
		Kind:    protocol.HintRecovery,
		Message: "Install a supported Node.js version and put it on PATH; w2x does not install Node.",
	}
}

// argvPathHint 给出路径字符集失败的具体恢复方向。
func argvPathHint() protocol.Hint {
	return protocol.Hint{
		Code: "WHISTLE_ARGV_PATH_CHANGE",
		Kind: protocol.HintRecovery,
		Message: "Move Node, w2x and Whistle to paths using only [A-Za-z0-9_./:@%+=,-]; " +
			"spaces, quotes and non-ASCII characters cannot be verified in macOS process argv.",
	}
}

// executableError 表示“找到了候选，但它的元数据或入口不可信”。
//
// 它返回 WHISTLE_EXECUTABLE_NOT_FOUND，而不是把损坏的安装说成“没装过”。
func executableError(path, message string) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeExecutableNotFound, message,
		protocol.Object{"path": path})
}

// nodeError 构造 Node 缺失或不可读错误，details 保留可选上下文（例如路径）。
func nodeError(message string, details protocol.Object) *protocol.Error {
	return protocol.NewError(protocol.CategoryOperational, CodeNodeNotFound, message, details).WithHints(nodeHint())
}
