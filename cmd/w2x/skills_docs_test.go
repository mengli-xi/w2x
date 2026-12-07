package main

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"

	"w2x/internal/buildinfo"
	"w2x/internal/cli"
	"w2x/internal/protocol"
	bundled "w2x/skills"
)

// overlayProbeMarker 是 personal 覆盖层文件里保留的唯一标记串。
//
// distribution 的字节搜索（skills_docs_distribution_test.go）用它证明覆盖层没有被编进产物；
// personal 用它证明覆盖层确实生效。它只写在 personal 的正文里，不出现在公共文档中。
const overlayProbeMarker = "W2X_PERSONAL_SKILL_OVERLAY_PROBE_9C41E7"

// skillInvocation 是随包文档代码块里的一条 `w2x ...` 调用。
type skillInvocation struct {
	document string
	line     int
	text     string
	path     []string
	flags    []string
}

// TestSkillDocumentsDescribeRealCommands 断言随包文档里的每条 w2x 调用都指向真实命令路径与 flag。
//
// 两种 tag 各跑一次：personal 的覆盖层文档同样要满足这条约束。判定依据是 spec() 装配出的真实
// 命令树和它的 `--help` 输出，而不是手写的命令清单——文档说“以当前安装版本的帮助为准”，
// 这条用例把这句话变成可执行的检查。
func TestSkillDocumentsDescribeRealCommands(t *testing.T) {
	docs := loadSkillDocuments(t)
	// paths 是 spec() 注册的命令路径（含中间命令组与别名），用来判定文档里的路径是否存在。
	// 不能用 `--help` 做这件事：Cobra 对未知子命令加 --help 会打印父命令帮助并以 0 退出。
	paths := commandPaths(spec())
	total := 0
	// helpCache 按命令路径缓存 --help 输出：文档里同一条命令会出现多次，重复执行没有价值。
	helpCache := map[string]string{}
	for _, name := range sortedDocumentNames(docs) {
		for _, invocation := range collectSkillInvocations(name, docs[name]) {
			total++
			pathKey := strings.Join(invocation.path, " ")
			if _, ok := paths[pathKey]; !ok {
				// 路径本身不存在，不再重复报它的每个 flag。
				reportSkillDocMismatch(t, invocation, pathKey+" (command path)", "command path is not registered")
				continue
			}
			help, cached := helpCache[pathKey]
			if !cached {
				stdout, stderr, code := runSpecCLI(t, append(append([]string{}, invocation.path...), "--help")...)
				if code != protocol.ExitOK {
					t.Fatalf("%q --help failed: code=%d stderr=%q", pathKey, code, stderr)
				}
				help = stdout
				helpCache[pathKey] = help
			}
			for _, flag := range invocation.flags {
				if !helpListsFlag(help, flag) {
					reportSkillDocMismatch(t, invocation, pathKey+" --"+flag, "flag is not listed by --help")
				}
			}
		}
	}
	// 自检：解析规则一旦失效（例如文档改用别的代码块标记），这条用例会退化成永远通过。
	if total < 40 {
		t.Fatalf("only %d w2x invocations found in the bundled skill; the document scan is not working", total)
	}
}

// TestSkillReferencesMatchFlavor 断言两种 flavor 的 references 列表与 SKILL.md 附加内容。
//
// distribution 不含 feedback reference 与追加小节；personal 两者都有，但仍然只从一份
// skills/use-w2x/ 公共正文派生。
func TestSkillReferencesMatchFlavor(t *testing.T) {
	docs := loadSkillDocuments(t)
	want := referenceNames(docs)
	if len(want) < 6 {
		t.Fatalf("bundled references look incomplete: %v", want)
	}
	stdout, stderr, code := runSpecCLI(t, "skills", "get")
	if code != protocol.ExitOK || stderr != "" {
		t.Fatalf("skills get: code=%d stderr=%q", code, stderr)
	}
	var envelope struct {
		Command *protocol.Descriptor `json:"command"`
		Data    struct {
			File       string   `json:"file"`
			Content    string   `json:"content"`
			References []string `json:"references"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
		t.Fatalf("decode skills get output: %v", err)
	}
	if envelope.Command == nil || envelope.Command.ID != "skills.get" {
		t.Fatalf("unexpected descriptor: %+v", envelope.Command)
	}
	if envelope.Data.File != bundled.DefaultFile {
		t.Fatalf("default file = %q, want %q", envelope.Data.File, bundled.DefaultFile)
	}
	if strings.Join(envelope.Data.References, ",") != strings.Join(want, ",") {
		t.Fatalf("data.references = %v, want %v", envelope.Data.References, want)
	}
	hasFeedback := false
	for _, reference := range envelope.Data.References {
		if reference == "references/feedback.md" {
			hasFeedback = true
		}
	}
	switch buildinfo.Flavor {
	case buildinfo.FlavorPersonal:
		if !hasFeedback {
			t.Fatalf("personal references are missing feedback.md: %v", want)
		}
		if !strings.Contains(envelope.Data.Content, overlayProbeMarker) {
			t.Fatal("personal SKILL.md is missing the appended overlay section")
		}
	case buildinfo.FlavorDistribution:
		if hasFeedback {
			t.Fatalf("distribution references contain feedback.md: %v", want)
		}
		if strings.Contains(envelope.Data.Content, overlayProbeMarker) {
			t.Fatal("distribution SKILL.md contains personal overlay bytes")
		}
	}
}

// reportSkillDocMismatch 报告一条文档与命令树不一致。
//
// 正文按实际命令面编写，没有白名单：任何不一致都必须改正文或改命令树，不能靠抑制
// 让过期示例留在随包文档里。
func reportSkillDocMismatch(t *testing.T, invocation skillInvocation, signature, reason string) {
	t.Helper()
	t.Errorf("%s:%d: %q references %q, which is not in the real command tree (%s)",
		invocation.document, invocation.line, invocation.text, signature, reason)
}

// collectSkillInvocations 从文档的 fenced code block 里抽出 w2x 调用。
//
// 只扫代码块：正文里的行内示例常带省略号或是否定句（例如「不编造 `w2x feedback ...`」），
// 把它们当成真实调用会产生假失败。抽取规则与文档的书写习惯一致：
//   - `w2x` 必须作为独立单词出现，`W2X_SESSION=`、`w2x-probe-...` 都不会被当成命令；
//   - 命令路径是 `w2x` 之后连续的小写命令段，遇到 flag、占位符或引号参数即结束；
//   - flag 取该行所有 `--name` 形式，`[--flag]` 这类方括号写法也算。
func collectSkillInvocations(document string, content []byte) []skillInvocation {
	var invocations []skillInvocation
	inFence := false
	for index, rawLine := range strings.Split(string(content), "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "```") {
			inFence = !inFence
			continue
		}
		if !inFence {
			continue
		}
		// 丢弃行尾注释：`w2x record create <name>   # 别名：...` 里的第二处 w2x 是说明文字。
		if cut := strings.Index(line, " #"); cut >= 0 {
			line = strings.TrimSpace(line[:cut])
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		for start := 0; ; {
			at := commandWordIndex(line, start)
			if at < 0 {
				break
			}
			invocation := skillInvocation{document: document, line: index + 1, text: line}
			invocation.path, invocation.flags = parseSkillCall(line[at+len("w2x"):])
			if len(invocation.path) > 0 || len(invocation.flags) > 0 {
				invocations = append(invocations, invocation)
			}
			start = at + len("w2x")
		}
	}
	return invocations
}

// parseSkillCall 把 `w2x` 之后的字段拆成命令路径与 flag 名。
func parseSkillCall(rest string) (path, flags []string) {
	for _, field := range strings.Fields(rest) {
		if !commandSegment(field) {
			break
		}
		path = append(path, field)
	}
	for _, field := range strings.Fields(rest) {
		if name, ok := flagName(field); ok {
			flags = append(flags, name)
		}
	}
	return path, flags
}

// commandSegment 判断一个字段是否可能是命令路径的一段：小写字母开头的标识符，可带 `-`。
//
// 首字符不允许是 `-`：`--file`、`[--record` 是 flag，不是命令段。
func commandSegment(field string) bool {
	if field == "" || field[0] < 'a' || field[0] > 'z' {
		return false
	}
	for index := 1; index < len(field); index++ {
		c := field[index]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-':
		default:
			return false
		}
	}
	return true
}

// flagName 从一个字段里取出 `--name` 形式的 flag 名，兼容 `[--flag]` 与 `--flag=value`。
func flagName(field string) (string, bool) {
	token := strings.Trim(field, "[]()")
	name, ok := strings.CutPrefix(token, "--")
	if !ok || name == "" {
		return "", false
	}
	if equal := strings.IndexByte(name, '='); equal >= 0 {
		name = name[:equal]
	}
	if name == "" {
		return "", false
	}
	for index := 0; index < len(name); index++ {
		c := name[index]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-':
		default:
			return "", false
		}
	}
	return name, true
}

// commandWordIndex 从 from 开始查找作为独立单词出现的 `w2x`；找不到返回 -1。
//
// 命令只会出现在行首或环境变量前缀之后，因此要求前后都是空白或行首/行尾。
// `'<w2x-probe-ts>'`、`PROBE="w2x-probe-..."`、`{w2x:record:...}` 都是参数、变量值或
// Whistle 引用，把它们当成命令会抽出假的 flag。
func commandWordIndex(line string, from int) int {
	const word = "w2x"
	for index := from; index+len(word) <= len(line); index++ {
		if line[index:index+len(word)] != word {
			continue
		}
		if index > 0 && !isSpaceByte(line[index-1]) {
			continue
		}
		if end := index + len(word); end < len(line) && !isSpaceByte(line[end]) {
			continue
		}
		return index
	}
	return -1
}

// isSpaceByte 判断字节是否是空白，用于识别独立单词边界。
func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// identifierByte 判断字节是否属于标识符，用来给 flag 名和单词找边界。
func identifierByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// helpListsFlag 判断 `--help` 输出里是否列出了某个 flag。
//
// 帮助文本是命令面的权威（SKILL.md 要求以当前安装版本的帮助为准）；`--form` 不能命中
// `--format`，所以匹配到名字后还要检查下一个字节不是标识符。
func helpListsFlag(help, flag string) bool {
	needle := "--" + flag
	for offset := 0; offset < len(help); {
		index := strings.Index(help[offset:], needle)
		if index < 0 {
			return false
		}
		end := offset + index + len(needle)
		if end == len(help) || !identifierByte(help[end]) {
			return true
		}
		offset = end
	}
	return false
}

// runSpecCLI 用真实的 spec() 装配执行一条命令，返回 stdout、stderr 与退出码。
func runSpecCLI(t *testing.T, argv ...string) (string, string, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), cli.Env{
		Stdin:  strings.NewReader(""),
		Stdout: &stdout,
		Stderr: &stderr,
		LookupEnv: func(string) (string, bool) {
			return "", false
		},
	}, argv, spec())
	return stdout.String(), stderr.String(), code
}

// commandPaths 返回 spec() 里已注册的命令路径集合，包括中间命令组与 leaf 别名。
func commandPaths(s cli.Spec) map[string]struct{} {
	paths := map[string]struct{}{"": {}}
	for _, group := range s.Groups {
		paths[strings.Join(group.Path, " ")] = struct{}{}
	}
	for _, module := range s.Modules {
		for index := 1; index <= len(module.Path); index++ {
			paths[strings.Join(module.Path[:index], " ")] = struct{}{}
		}
		for _, alias := range module.Aliases {
			aliasPath := append(append([]string{}, module.Path[:len(module.Path)-1]...), alias)
			paths[strings.Join(aliasPath, " ")] = struct{}{}
		}
	}
	return paths
}

// loadSkillDocuments 读取当前产物内嵌的全部 skill 文档。
func loadSkillDocuments(t *testing.T) bundled.Documents {
	t.Helper()
	docs, err := bundled.Load()
	if err != nil {
		t.Fatalf("load bundled skill: %v", err)
	}
	return docs
}

// sortedDocumentNames 返回按字典序排序的文档路径，让失败顺序稳定。
func sortedDocumentNames(docs bundled.Documents) []string {
	names := make([]string, 0, len(docs))
	for name := range docs {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// referenceNames 返回可读 reference 路径（references/*.md，字典序）。
func referenceNames(docs bundled.Documents) []string {
	names := make([]string, 0, len(docs))
	for name := range docs {
		if strings.HasPrefix(name, "references/") && strings.HasSuffix(name, ".md") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// TestCollectSkillInvocations 固定文档扫描规则本身。
//
// 这条用例是上一条断言的地基：如果扫描被写宽（把变量值当命令）或写窄（漏掉 [--flag] 写法），
// 命令面一致性的结论就不再可信。
func TestCollectSkillInvocations(t *testing.T) {
	document := strings.Join([]string{
		"正文里的 `w2x skills get --file nope` 不是代码块调用，不参与断言。",
		"```bash",
		"W2X_SESSION='<uuid>' w2x traffic search 'd:api' --limit 20 --select summary",
		"w2x values add <name> [<value> | --file <path>] [--record <name>]",
		`PROBE="w2x-probe-$(date +%s)"`,
		"adb -s \"$SERIAL\" shell am start -d 'https://example.com/<w2x-probe-ts>'",
		"w2x --version",
		"```",
	}, "\n")
	got := collectSkillInvocations("fixture.md", []byte(document))
	want := []struct{ path, flags string }{
		{path: "traffic search", flags: "limit,select"},
		{path: "values add", flags: "file,record"},
		{path: "", flags: "version"},
	}
	if len(got) != len(want) {
		t.Fatalf("collected %d invocations, want %d: %+v", len(got), len(want), got)
	}
	for index, expected := range want {
		if path := strings.Join(got[index].path, " "); path != expected.path {
			t.Fatalf("invocation %d path = %q, want %q", index, path, expected.path)
		}
		if flags := strings.Join(got[index].flags, ","); flags != expected.flags {
			t.Fatalf("invocation %d flags = %q, want %q", index, flags, expected.flags)
		}
	}
}

// TestSkillDocCheckDetectsStaleCalls 证明一致性检查确实会让过时调用失败。
//
// 一半是“命令路径不存在”的判定，一半是 flag 名的边界匹配（`--form` 不能命中 `--format`）。
func TestSkillDocCheckDetectsStaleCalls(t *testing.T) {
	paths := commandPaths(spec())
	for _, stale := range []string{"traffic wag", "skills fetch", "session statsu"} {
		if _, ok := paths[stale]; ok {
			t.Fatalf("%q should not be a registered command path", stale)
		}
	}
	for _, real := range []string{"", "traffic", "skills get", "record new"} {
		if _, ok := paths[real]; !ok {
			t.Fatalf("%q should be a registered command path: %v", real, paths)
		}
	}
	stdout, stderr, code := runSpecCLI(t, "traffic", "wait", "--help")
	if code != protocol.ExitOK {
		t.Fatalf("traffic wait --help: code=%d stderr=%q", code, stderr)
	}
	if code != protocol.ExitOK {
		t.Fatalf("traffic wait --help: code=%d", code)
	}
	if !helpListsFlag(stdout, "timeout") {
		t.Fatal("helpListsFlag missed a real flag")
	}
	if helpListsFlag(stdout, "time") || helpListsFlag(stdout, "bogus") {
		t.Fatal("helpListsFlag matched a flag that is not listed")
	}
}
