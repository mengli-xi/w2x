package main

import (
	"bytes"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	"w2x/internal/buildinfo"
	"w2x/internal/cli"
	trafficcmd "w2x/internal/commands/traffic"
)

// commonCommandTree 是两种 flavor 共有的命令面：leaf 主路径、别名与中间命令组。
//
// 它是命令树的唯一黄金清单：`go test ./cmd/...` 与 `go test -tags personal ./cmd/...` 都拿实际
// 装配结果和它逐项比对，因此“两版命令树相同”是同一条断言跑两次，而不是两份互相抄写的期望值。
// personal 专属命令只能加进 personalCommandTree，不允许写进这里。
var commonCommandTree = []string{
	"profile (group)",
	"profile create",
	"profile list",
	"profile remove",
	"profile save",
	"profile show",
	"record (group)",
	"record abort",
	"record create",
	"record create (alias: new)",
	"record list",
	"record remove",
	"record rounds",
	"record start",
	"record status",
	"record stop",
	"rules (group)",
	"rules add",
	"rules apply",
	"rules clear",
	"rules list",
	"rules rebuild",
	"rules remove",
	"rules reset",
	"rules show",
	"rules update",
	"session (group)",
	"session attach",
	"session detach",
	"session kill",
	"session list",
	"session new",
	"session start",
	"session stats",
	"session status",
	"session stop",
	"setup",
	"skills (group)",
	"skills get",
	"skills install",
	"traffic (group)",
	"traffic detail",
	"traffic replay",
	"traffic search",
	"traffic wait",
	"values (group)",
	"values add",
	"values list",
	"values remove",
	"values show",
	"values update",
}

// personalCommandTree 是 personal 产物额外注册的命令面。
//
// 检查点 5 的 `feedback` 由 WP2 登记；distribution 的命令树里没有它，这条用例就是两种构建命令
// 面差异的唯一断言点。
var personalCommandTree = []string{"feedback"}

// TestFlavorCommandTree 校验当前 flavor 的命令树与黄金清单完全一致。
//
// 两种 tag 各跑一次，因此 distribution 多出 personal 命令、或 personal 漏掉公共命令都会失败。
// 断言只停在命令面这一层，不复制各命令组的内部注册逻辑。
func TestFlavorCommandTree(t *testing.T) {
	got := commandTree(spec())
	want := append([]string(nil), commonCommandTree...)
	if buildinfo.Flavor == buildinfo.FlavorPersonal {
		want = append(want, personalCommandTree...)
	}
	sort.Strings(got)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("flavor %s command tree mismatch\n got: %q\nwant: %q", buildinfo.Flavor, got, want)
	}
}

// commandTree 把 Spec 展开成可比较的字符串列表：命令组、leaf 主路径与别名。
//
// 只读 Spec 的结构，不执行任何命令、不启动进程，两种 flavor 都能在无 HOME、无网络下跑。
func commandTree(s cli.Spec) []string {
	tree := make([]string, 0, len(s.Modules)+len(s.Groups))
	for _, group := range s.Groups {
		tree = append(tree, strings.Join(group.Path, " ")+" (group)")
	}
	for _, module := range s.Modules {
		path := strings.Join(module.Path, " ")
		tree = append(tree, path)
		for _, alias := range module.Aliases {
			tree = append(tree, path+" (alias: "+alias+")")
		}
	}
	return tree
}

// TestFlavorTrafficDepsKeepsProductionWiring 校验 flavor 钩子不会丢掉 traffic 的生产装配。
//
// 钩子是 WP3 唯一的接线点，最容易出现的错误是“在内部副本上补默认值”导致某个字段变 nil：
// 那样 search/wait 会在运行时退化成 internal 错误。这里用真实的 trafficcmd.DefaultDeps 过一遍
// 钩子，要求每个关键依赖与输入完全相同。
func TestFlavorTrafficDepsKeepsProductionWiring(t *testing.T) {
	base := trafficcmd.DefaultDeps()
	got := flavorTrafficDeps(base)
	if got.Resolve == nil || got.Composer == nil || got.Wait == nil || got.Observers == nil {
		t.Fatalf("flavor hook dropped a traffic dependency: %+v", got)
	}
	if got.Limits != base.Limits || got.ObserverInterval != base.ObserverInterval {
		t.Fatalf("flavor hook changed traffic settings: %+v", got)
	}
	for name, pair := range map[string][2]any{
		"Resolve":   {got.Resolve, base.Resolve},
		"Composer":  {got.Composer, base.Composer},
		"Wait":      {got.Wait, base.Wait},
		"Observers": {got.Observers, base.Observers},
	} {
		if !sameFunc(pair[0], pair[1]) {
			t.Fatalf("flavor hook replaced %s; WP0 只允许原样返回", name)
		}
	}
	// 不在这里调用 Resolve/Wait：它们会按真实 HOME 解析 Session，测试必须与用户真实状态隔离；
	// “装配结果真的被 traffic.Modules 用上”由 TestFlavorCommandTree 的完整命令树断言覆盖。
}

// TestDistributionBuildExcludesPersonalPackages 断言 distribution 产物不链接任何 personal 专属包。
//
// 判定规则（与 docs/flavor.md 一致）：
//  1. 包目录的所有非测试 Go 文件都带 `personal` build 约束 → personal 专属包（distribution 里不存在）；
//  2. 包目录路径含 `personal` 段（例如 internal/personal/...）→ personal 专属包，即使它没有 build 约束。
//
// 对 distribution 依赖图（`go list -deps .`，显式清空 GOFLAGS 且不带 -tags）里的本模块包做交集，
// 命中即失败；另外用同一份判定扫源码，要求 import personal 专属包的文件自己带 `personal` 约束，
// 这样报错会指向越界的 import 行，而不是只给一个依赖列表。
func TestDistributionBuildExcludesPersonalPackages(t *testing.T) {
	root, modulePath := moduleRoot(t)
	scan := scanModule(t, root, modulePath)
	if scan.personalConstrainedFiles == 0 {
		// 自检：约束解析一旦失效，这条用例会退化成永远通过。
		t.Fatal("no personal-constrained Go file found; the personal-package scan is not working")
	}
	// 第二种判定：路径约定。personal 专属包可以没有 build 约束，但必须放在名字带 personal 段的目录。
	for _, pkg := range scan.packages {
		if hasPersonalPathSegment(pkg.dir) {
			scan.personalOnly[pkg.dir] = true
		}
	}

	// 规则一：personal 专属包只能被带 `personal` 约束的文件 import。
	for _, file := range scan.files {
		if file.personalConstrained {
			continue
		}
		for _, imported := range file.imports {
			dir, ok := scan.dirOf[imported]
			if !ok || !scan.personalOnly[dir] {
				continue
			}
			t.Errorf("%s imports personal-only package %q without a //go:build personal constraint", file.path, imported)
		}
	}

	// 规则二：distribution 依赖图里不能出现 personal 专属包。
	for _, dir := range distributionDependencyDirs(t, root, modulePath) {
		if scan.personalOnly[dir] {
			t.Errorf("distribution build depends on personal-only package %q", modulePath+"/"+dir)
		}
	}
}

// sameFunc 比较两个依赖值的身份；函数值不能用 ==，只能比代码指针。
func sameFunc(left, right any) bool {
	if left == nil || right == nil {
		return left == right
	}
	value := reflect.ValueOf(left)
	other := reflect.ValueOf(right)
	if value.Kind() != reflect.Func || other.Kind() != reflect.Func {
		return false
	}
	return value.Pointer() == other.Pointer()
}

// moduleScan 是模块源码扫描结果。
type moduleScan struct {
	// packages 是模块内每个含非测试 Go 文件的包目录（相对模块根，"." 表示模块根）。
	packages []packageFacts
	// files 是全部非测试 Go 文件。
	files []fileFacts
	// dirOf 从 import path 反查包目录，用于把 import 映射回本模块的包。
	dirOf map[string]string
	// personalOnly 是被判定为 personal 专属的包目录集合。
	personalOnly map[string]bool
	// personalConstrainedFiles 是带 `personal` build 约束的文件数，用于自检扫描是否有效。
	personalConstrainedFiles int
}

type packageFacts struct {
	dir string
	// allPersonal 表示该包的所有非测试文件都带 `personal` 约束。
	allPersonal bool
}

type fileFacts struct {
	path                string
	dir                 string
	personalConstrained bool
	imports             []string
}

// distributionDependencyDirs 返回 distribution 构建依赖的本模块包目录（相对模块根）。
//
// GOFLAGS 必须清空：调用方环境里带 `-tags=personal` 时，不清空就会把 personal 依赖图当成
// distribution 的依赖图，让断言失去意义。也不传 -tags，缺省就是 distribution。
func distributionDependencyDirs(t *testing.T, root, modulePath string) []string {
	t.Helper()
	cmd := exec.Command(goTool(t), "list", "-deps", "-f", "{{.ImportPath}}", ".")
	cmd.Dir = filepath.Join(root, "cmd", "w2x")
	cmd.Env = cleanGoEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("go list -deps: %v: %s", err, stderr.String())
	}
	dirs := make([]string, 0, 32)
	prefix := modulePath + "/"
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		importPath := strings.TrimSpace(line)
		switch {
		case importPath == modulePath:
			dirs = append(dirs, ".")
		case strings.HasPrefix(importPath, prefix):
			dirs = append(dirs, strings.TrimPrefix(importPath, prefix))
		}
	}
	if len(dirs) < 2 {
		// 只解析出启动包本身说明 go list 输出格式变了，不能悄悄放行。
		t.Fatalf("go list -deps returned no module packages: %q", stdout.String())
	}
	return dirs
}

// goTool 返回构建用的 go 命令；不在 PATH 上时退回编译期记录的 GOROOT。
func goTool(t *testing.T) string {
	t.Helper()
	if path, err := exec.LookPath("go"); err == nil {
		return path
	}
	if runtime.GOROOT() == "" {
		t.Skip("go tool not found on PATH or in GOROOT; 依赖图断言需要本机 Go 工具链")
	}
	return filepath.Join(runtime.GOROOT(), "bin", "go")
}

// cleanGoEnv 复制当前环境并清掉 GOFLAGS，保证 go list 按默认（distribution）构建。
func cleanGoEnv() []string {
	env := make([]string, 0, len(os.Environ())+1)
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "GOFLAGS=") {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "GOFLAGS=")
}

// moduleRoot 从当前测试的工作目录向上找 go.mod，返回模块根与 module path。
func moduleRoot(t *testing.T) (string, string) {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		data, readErr := os.ReadFile(filepath.Join(dir, "go.mod"))
		if readErr == nil {
			for _, line := range strings.Split(string(data), "\n") {
				if strings.HasPrefix(line, "module ") {
					return dir, strings.TrimSpace(strings.TrimPrefix(line, "module "))
				}
			}
			t.Fatalf("%s has no module directive", filepath.Join(dir, "go.mod"))
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("no go.mod above %s", dir)
		}
		dir = parent
	}
}

// scanModule 遍历模块内的非测试 Go 文件，解析 build 约束与 import。
func scanModule(t *testing.T, root, modulePath string) moduleScan {
	t.Helper()
	scan := moduleScan{
		dirOf:        map[string]string{},
		personalOnly: map[string]bool{},
	}
	perDir := map[string][]bool{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if path == root {
				return nil
			}
			name := entry.Name()
			// go 工具本身忽略 testdata、vendor 与点/下划线开头的目录；bin 是构建产物，不是源码。
			if name == "testdata" || name == "vendor" || name == "bin" || name == "node_modules" ||
				strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		facts := parseGoFile(t, path)
		rel, relErr := filepath.Rel(root, facts.dir)
		if relErr != nil {
			return relErr
		}
		facts.dir = rel
		scan.files = append(scan.files, facts)
		perDir[rel] = append(perDir[rel], facts.personalConstrained)
		if facts.personalConstrained {
			scan.personalConstrainedFiles++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	for dir, constraints := range perDir {
		allPersonal := len(constraints) > 0
		for _, personal := range constraints {
			if !personal {
				allPersonal = false
				break
			}
		}
		scan.packages = append(scan.packages, packageFacts{dir: dir, allPersonal: allPersonal})
		if allPersonal {
			scan.personalOnly[dir] = true
		}
	}
	for dir := range perDir {
		importPath := modulePath
		if dir != "." {
			importPath = modulePath + "/" + filepath.ToSlash(dir)
		}
		scan.dirOf[importPath] = dir
	}
	return scan
}

// parseGoFile 读取一个 Go 文件的 `personal` 约束与 import 列表。
func parseGoFile(t *testing.T, path string) fileFacts {
	t.Helper()
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	file, err := parser.ParseFile(token.NewFileSet(), path, source, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	facts := fileFacts{
		path:                path,
		dir:                 filepath.Dir(path),
		personalConstrained: requiresPersonalTag(buildConstraint(source)),
	}
	for _, imported := range file.Imports {
		facts.imports = append(facts.imports, strings.Trim(imported.Path.Value, `"`))
	}
	return facts
}

// buildConstraint 收集文件头部的 `//go:build` 与旧式 `// +build` 行。
//
// build 约束必须写在 package 子句之前，因此读到 package 行就停止；返回内容只用于判断是否要求
// `personal` tag，不实现完整的表达式求值。
func buildConstraint(source []byte) string {
	var lines []string
	for _, line := range strings.Split(string(source), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "package ") {
			break
		}
		if strings.HasPrefix(trimmed, "//go:build") || strings.HasPrefix(trimmed, "// +build") {
			lines = append(lines, trimmed)
		}
	}
	return strings.Join(lines, "\n")
}

// requiresPersonalTag 判断 build 约束是否要求 `personal` tag。
//
// 只看 `!personal` 之外的 `personal` 出现：`!personal`（distribution 文件）不算要求 personal，
// 而 `personal`、`personal && linux` 都算。这里刻意不实现完整表达式求值，仓库只用这两种写法，
// 出现别的形状会按“不要求 personal”处理，并由 TestDistributionBuildExcludesPersonalPackages
// 的自检与命令树断言兜住。
func requiresPersonalTag(constraint string) bool {
	const keyword = "personal"
	seen := false
	for index := 0; index+len(keyword) <= len(constraint); index++ {
		if constraint[index:index+len(keyword)] != keyword || !identifierBoundary(constraint, index, len(keyword)) {
			continue
		}
		seen = true
		// 往回跳过空白与括号找 `!`：`!personal`、`!( personal )` 都是在排除 personal。
		back := index - 1
		for back >= 0 && strings.ContainsRune(" \t()", rune(constraint[back])) {
			back--
		}
		if back >= 0 && constraint[back] == '!' {
			return false
		}
	}
	return seen
}

// identifierBoundary 判断 s[start:start+length] 两侧不是标识符字符。
func identifierBoundary(s string, start, length int) bool {
	ident := func(c byte) bool {
		return c == '_' || c == '.' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
	}
	if start > 0 && ident(s[start-1]) {
		return false
	}
	if start+length < len(s) && ident(s[start+length]) {
		return false
	}
	return true
}

// hasPersonalPathSegment 判断包目录路径含 `personal` 段（`internal/personal/...` 或 `personal/...`）。
func hasPersonalPathSegment(dir string) bool {
	for _, segment := range strings.Split(filepath.ToSlash(dir), "/") {
		if segment == "personal" {
			return true
		}
	}
	return false
}
