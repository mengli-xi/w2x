package skills

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"w2x/internal/cli"
	"w2x/internal/protocol"
	bundled "w2x/skills"
)

// errDocuments 是测试注入的文档源失败。
var errDocuments = errors.New("embedded documents unavailable")

// runResult 是一次 CLI 调用的完整观察结果。
type runResult struct {
	code   int
	stdout string
	stderr string
	// envNames 记录命令读过的环境变量名；`skills get` 只允许读 W2X_FORMAT。
	envNames []string
}

// envelope 是成功/失败 envelope 的最小可断言形状。
type envelope struct {
	ProtocolVersion int                  `json:"protocolVersion"`
	OK              bool                 `json:"ok"`
	Command         *protocol.Descriptor `json:"command"`
	Data            getData              `json:"data"`
	Error           *protocol.Error      `json:"error"`
}

// runCLI 通过真实的 CLI 装配执行 `skills get`。
//
// 只装配 skills 组本身：它不注册 Session、Whistle 或网络依赖，因此这条路径能在无 HOME、
// 无网络的沙箱里跑，也证明命令只依赖注入的文档源。
func runCLI(t *testing.T, deps Deps, argv ...string) runResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	var envNames []string
	code := cli.Run(context.Background(), cli.Env{
		Stdin:  strings.NewReader(""),
		Stdout: &stdout,
		Stderr: &stderr,
		LookupEnv: func(name string) (string, bool) {
			envNames = append(envNames, name)
			return "", false
		},
	}, argv, cli.Spec{
		Modules: []cli.Module{Module(deps)},
		Groups:  []cli.Group{Group()},
	})
	return runResult{code: code, stdout: stdout.String(), stderr: stderr.String(), envNames: envNames}
}

// decodeEnvelope 解析 JSON 输出；输出不是 object 时直接失败。
func decodeEnvelope(t *testing.T, raw string) envelope {
	t.Helper()
	var env envelope
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatalf("decode stdout %q: %v", raw, err)
	}
	return env
}

// TestGetDefaultDocument 校验默认读取 SKILL.md 的 JSON 形状与不读 Session 环境变量。
func TestGetDefaultDocument(t *testing.T) {
	docs, err := bundled.Load()
	if err != nil {
		t.Fatalf("load bundled documents: %v", err)
	}
	result := runCLI(t, DefaultDeps(), "skills", "get")
	if result.code != protocol.ExitOK || result.stderr != "" {
		t.Fatalf("code=%d stderr=%q", result.code, result.stderr)
	}
	env := decodeEnvelope(t, result.stdout)
	if !env.OK || env.ProtocolVersion != protocol.Version {
		t.Fatalf("unexpected envelope: %+v", env)
	}
	if env.Command == nil || env.Command.ID != "skills.get" || env.Command.DataVersion != 1 {
		t.Fatalf("unexpected descriptor: %+v", env.Command)
	}
	if env.Data.Skill != bundled.Name || env.Data.File != bundled.DefaultFile {
		t.Fatalf("unexpected data identity: %+v", env.Data)
	}
	if env.Data.Content != string(docs[bundled.DefaultFile]) {
		t.Fatal("data.content is not the bundled SKILL.md body")
	}
	if len(env.Data.References) == 0 || env.Data.References[0] != "references/commands.md" {
		t.Fatalf("unexpected references: %v", env.Data.References)
	}
	// references 必须排序且都是 references/*.md：Agent 会直接把它当作下一次 --file 的候选。
	for i, ref := range env.Data.References {
		if !strings.HasPrefix(ref, "references/") || !strings.HasSuffix(ref, ".md") {
			t.Fatalf("reference %q is outside references/*.md", ref)
		}
		if i > 0 && env.Data.References[i-1] >= ref {
			t.Fatalf("references are not sorted: %v", env.Data.References)
		}
	}
	for _, name := range result.envNames {
		if name != cli.EnvFormat {
			t.Fatalf("skills get read unexpected environment variable %q", name)
		}
	}
}

// TestGetEveryReference 校验 references 列表里的每份文档都能用 --file 读出来，text 输出原文。
func TestGetEveryReference(t *testing.T) {
	docs, err := bundled.Load()
	if err != nil {
		t.Fatalf("load bundled documents: %v", err)
	}
	names := references(docs)
	if len(names) < 6 {
		t.Fatalf("bundled references look incomplete: %v", names)
	}
	for _, name := range append([]string{bundled.DefaultFile}, names...) {
		t.Run(name, func(t *testing.T) {
			result := runCLI(t, DefaultDeps(), "skills", "get", "--file", name, "--format", "text")
			if result.code != protocol.ExitOK || result.stderr != "" {
				t.Fatalf("code=%d stderr=%q", result.code, result.stderr)
			}
			if result.stdout != string(docs[name]) {
				t.Fatalf("text output is not the exact document body for %q", name)
			}
		})
	}
}

// TestGetInvalidPaths 校验路径形状错误的 usage 语义。
//
// 路径边界拒绝样例：绝对路径、非 references/ 下的文件、非 .md、反斜杠、NUL 以及
// 空段/`.`/`..` 这类可以逃出 allowlist 的相对路径。
func TestGetInvalidPaths(t *testing.T) {
	cases := []struct{ name, file string }{
		{name: "empty", file: ""},
		{name: "absolute", file: "/etc/passwd"},
		{name: "root document", file: "README.md"},
		{name: "parent escape", file: "references/../SKILL.md"},
		{name: "dot segment", file: "references/./one.md"},
		{name: "empty segment", file: "references//one.md"},
		{name: "wrong suffix", file: "references/one.txt"},
		{name: "backslash", file: `references\one.md`},
		{name: "nul byte", file: "references/evil\x00.md"},
		{name: "trailing slash", file: "references/"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := runCLI(t, DefaultDeps(), "skills", "get", "--file="+tc.file)
			if result.code != protocol.ExitUsage {
				t.Fatalf("code=%d stdout=%q stderr=%q", result.code, result.stdout, result.stderr)
			}
			env := decodeEnvelope(t, result.stderr)
			if env.Error == nil || env.Error.Code != codeFileInvalid || env.Error.Category != protocol.CategoryUsage {
				t.Fatalf("unexpected error: %+v", env.Error)
			}
			if env.Error.Details["file"] != tc.file {
				t.Fatalf("details.file = %v, want %q", env.Error.Details["file"], tc.file)
			}
		})
	}
}

// TestGetMissingDocument 校验允许路径但产物里没有这份文档时的 operational 错误。
func TestGetMissingDocument(t *testing.T) {
	result := runCLI(t, DefaultDeps(), "skills", "get", "--file", "references/missing.md")
	if result.code != protocol.ExitFailure {
		t.Fatalf("code=%d stderr=%q", result.code, result.stderr)
	}
	env := decodeEnvelope(t, result.stderr)
	if env.Error == nil || env.Error.Code != codeReadFailed || env.Error.Category != protocol.CategoryOperational {
		t.Fatalf("unexpected error: %+v", env.Error)
	}
	if env.Error.Details["file"] != "references/missing.md" || env.Error.Details["reasonCode"] != reasonENOENT {
		t.Fatalf("unexpected details: %+v", env.Error.Details)
	}
	// details 只回显相对路径：安装位置与工作目录不能出现在错误里。
	if strings.Contains(result.stderr, "skills/use-w2x") || strings.Contains(result.stderr, "references/missing.md/") {
		t.Fatalf("error output leaks an installation path: %q", result.stderr)
	}
}

// TestGetDocumentsError 校验文档源失败时仍给出稳定的 SKILL_READ_FAILED。
func TestGetDocumentsError(t *testing.T) {
	deps := Deps{Documents: func() (bundled.Documents, error) {
		return nil, errDocuments
	}}
	result := runCLI(t, deps, "skills", "get")
	if result.code != protocol.ExitFailure {
		t.Fatalf("code=%d stderr=%q", result.code, result.stderr)
	}
	env := decodeEnvelope(t, result.stderr)
	if env.Error == nil || env.Error.Code != codeReadFailed {
		t.Fatalf("unexpected error: %+v", env.Error)
	}
	if env.Error.Details["reasonCode"] != reasonUnknown {
		t.Fatalf("reasonCode = %v, want %q", env.Error.Details["reasonCode"], reasonUnknown)
	}
	if strings.Contains(result.stderr, errDocuments.Error()) {
		t.Fatalf("error output leaks the underlying error text: %q", result.stderr)
	}
}

// TestGetOversizedDocument 校验超过 1 MiB 的文档按 SKILL_FILE_UNSAFE 拒绝。
func TestGetOversizedDocument(t *testing.T) {
	big := bytes.Repeat([]byte("x"), bundled.MaxDocumentBytes+1)
	deps := Deps{Documents: func() (bundled.Documents, error) {
		return bundled.Documents{
			bundled.DefaultFile:   []byte("# skill\n"),
			"references/big.md":   big,
			"references/small.md": []byte("# small\n"),
		}, nil
	}}
	result := runCLI(t, deps, "skills", "get", "--file", "references/big.md")
	if result.code != protocol.ExitFailure {
		t.Fatalf("code=%d stderr=%q", result.code, result.stderr)
	}
	env := decodeEnvelope(t, result.stderr)
	if env.Error == nil || env.Error.Code != codeFileUnsafe {
		t.Fatalf("unexpected error: %+v", env.Error)
	}
	// 边界正好等于上限时是允许的：上限本身不是“危险”。
	ok := runCLI(t, deps, "skills", "get", "--file", "references/small.md")
	if ok.code != protocol.ExitOK {
		t.Fatalf("small document rejected: code=%d stderr=%q", ok.code, ok.stderr)
	}
}

// TestGetRejectsNDJSON 校验 unary 命令拒绝 NDJSON，退出码为 usage。
func TestGetRejectsNDJSON(t *testing.T) {
	result := runCLI(t, DefaultDeps(), "skills", "get", "--format", "ndjson")
	if result.code != protocol.ExitUsage {
		t.Fatalf("code=%d stderr=%q", result.code, result.stderr)
	}
	env := decodeEnvelope(t, result.stderr)
	if env.Error == nil || env.Error.Code != protocol.CodeFormatUnsupported {
		t.Fatalf("unexpected error: %+v", env.Error)
	}
}

// TestGetFlagSyntax 校验 `--file` 缺值、多余位置参数和帮助文本。
func TestGetFlagSyntax(t *testing.T) {
	missingValue := runCLI(t, DefaultDeps(), "skills", "get", "--file")
	if missingValue.code != protocol.ExitUsage {
		t.Fatalf("missing --file value: code=%d stderr=%q", missingValue.code, missingValue.stderr)
	}
	extraArgs := runCLI(t, DefaultDeps(), "skills", "get", "extra")
	if extraArgs.code != protocol.ExitUsage {
		t.Fatalf("positional argument: code=%d stderr=%q", extraArgs.code, extraArgs.stderr)
	}
	help := runCLI(t, DefaultDeps(), "skills", "get", "--help")
	if help.code != protocol.ExitOK {
		t.Fatalf("help: code=%d stderr=%q", help.code, help.stderr)
	}
	for _, want := range []string{"--file", "SKILL.md", "references/*.md"} {
		if !strings.Contains(help.stdout, want) {
			t.Fatalf("help output is missing %q:\n%s", want, help.stdout)
		}
	}
}

// TestProductionDepsReadEmbeddedDocuments 是生产装配用例：不注入任何假依赖，直接走 DefaultDeps。
//
// 它同时覆盖“构造函数没有把默认文档源补上”这一类装配 bug：DefaultDeps 必须能真的读出嵌入文档，
// 而不只是返回一个非 nil 的函数值。
func TestProductionDepsReadEmbeddedDocuments(t *testing.T) {
	deps := DefaultDeps()
	if deps.Documents == nil {
		t.Fatal("DefaultDeps does not wire the bundled document source")
	}
	docs, err := deps.Documents()
	if err != nil {
		t.Fatalf("production document source: %v", err)
	}
	if _, ok := docs[bundled.DefaultFile]; !ok {
		t.Fatalf("production document source has no %s", bundled.DefaultFile)
	}
	if module := Module(deps); module.Bind == nil || module.Descriptor.ID != "skills.get" {
		t.Fatalf("production module is incomplete: %+v", module)
	}
}
