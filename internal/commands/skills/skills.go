// Package skills 注册随包指南读取与全局/项目级薄入口安装命令。
// get 只读内嵌文档；install 委托固定版本的外部安装器，不读 Session 或操作 Whistle。
package skills

import (
	"context"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"w2x/internal/cli"
	"w2x/internal/protocol"
	bundled "w2x/skills"
)

// dataVersion 是 `skills get` 输出形状的版本；data 字段变化时递增。
const dataVersion = 1

// skill 读取的稳定错误码（COMMANDS §1.4）。
const (
	// codeFileInvalid 表示 --file 不是 SKILL.md，也不是 references/ 下的相对 Markdown 路径。
	codeFileInvalid = "SKILL_FILE_INVALID"
	// codeReadFailed 表示允许的文档在本产物里读不到（distribution 读 personal 文档也走这里）。
	codeReadFailed = "SKILL_READ_FAILED"
	// codeFileUnsafe 表示文档超出体积上限，不能当作上下文塞给 Agent。
	codeFileUnsafe = "SKILL_FILE_UNSAFE"
)

// details.reasonCode 的取值：缺失文档固定为 ENOENT，其它读取失败固定为 UNKNOWN。
//
// 它让 Agent 能区分“这个产物没有这份文档”（例如 distribution 没有 feedback reference）与
// “读取本身坏了”，同时 details 里只回显相对路径，不暴露任何安装位置。
const (
	reasonENOENT  = "ENOENT"
	reasonUnknown = "UNKNOWN"
)

// Deps 是 `skills get` 的依赖注入点。
type Deps struct {
	// Documents 返回当前产物内嵌的全部文档（相对 skill 根的路径 → 内容）。
	//
	// 生产装配用 bundled.Load；测试注入固定文档集来覆盖超限、读取失败这类运行期不会出现的分支。
	Documents func() (bundled.Documents, error)
}

// DefaultDeps 返回生产依赖：读取编译期嵌入的文档。
func DefaultDeps() Deps { return Deps{Documents: bundled.Load} }

// Group 返回 `skills` 命令组的帮助说明。
func Group() cli.Group {
	return cli.Group{Path: []string{"skills"}, Short: "Read the bundled guide or install its discovery skill"}
}

// Module 返回 `skills get` 命令。
func Module(deps Deps) cli.Module {
	return cli.Module{
		Path:  []string{"skills", "get"},
		Short: "Read the bundled use-w2x skill without installing it or selecting a session",
		Descriptor: protocol.Descriptor{
			ID:          "skills.get",
			DataVersion: dataVersion,
		},
		Bind: func(cmd *cobra.Command) cli.Handler {
			var file string
			cmd.Long = "Read the use-w2x skill documentation that ships with this w2x binary.\n\n" +
				"Only SKILL.md and relative references/*.md paths inside the bundled skill are readable. " +
				"The command does not select a Session, read Whistle, or access the network; " +
				"text format prints the document body unchanged."
			cmd.Flags().StringVar(&file, "file", "",
				"Read SKILL.md or a relative references/*.md path (default: SKILL.md)")
			return cli.Handler{Unary: func(_ context.Context, _ []string) (cli.UnaryResult, error) {
				name := bundled.DefaultFile
				// `--file=` 是显式给了空值，必须按非法路径拒绝，不能退回默认文档：静默接受空值会让
				// Agent 以为读到了它请求的那份文档。
				if cmd.Flags().Changed("file") {
					name = file
				}
				return run(deps, name)
			}}
		},
	}
}

// run 校验路径并读取一份文档。
//
// 校验顺序固定为“路径形状 → 是否在嵌入清单 → 体积上限”：路径形状错误是 usage（exit 2），
// 后两者是 operational（exit 1）。读取清单失败时不回显底层错误文本，避免把嵌入路径带进输出。
func run(deps Deps, file string) (cli.UnaryResult, error) {
	if err := validateFile(file); err != nil {
		return cli.UnaryResult{}, err
	}
	docs, err := deps.Documents()
	if err != nil {
		return cli.UnaryResult{}, readFailed(file, reasonUnknown)
	}
	content, ok := docs[file]
	if !ok {
		// distribution 读 personal 专属文档也走这里：覆盖层字节没有编进产物，因此与读任意不
		// 存在的文件得到逐字相同的错误。
		return cli.UnaryResult{}, readFailed(file, reasonENOENT)
	}
	if len(content) > bundled.MaxDocumentBytes {
		return cli.UnaryResult{}, unsafeFile(file)
	}
	data := getData{
		Skill:      bundled.Name,
		File:       file,
		Content:    string(content),
		References: references(docs),
	}
	return cli.UnaryResult{Data: data, Text: data.Content}, nil
}

// getData 是 `skills get` 的 data 形状（descriptor skills.get/dataVersion 1）。
type getData struct {
	Skill      string   `json:"skill"`
	File       string   `json:"file"`
	Content    string   `json:"content"`
	References []string `json:"references"`
}

// validateFile 校验 `--file` 只指向随包 SKILL.md 或 references/ 下的相对 Markdown 路径。
//
// 反斜杠、NUL、空段、`.` 与 `..` 一律拒绝：这些写法在不同平台上可以指向 allowlist 之外的文件，
// 而 skill 文档是只读的随包资源，没有支持它们的必要。
func validateFile(file string) error {
	if file == bundled.DefaultFile {
		return nil
	}
	invalid := !strings.HasPrefix(file, "references/") ||
		!strings.HasSuffix(file, ".md") ||
		strings.ContainsRune(file, '\\') ||
		strings.ContainsRune(file, 0)
	if !invalid {
		for _, part := range strings.Split(file, "/") {
			if part == "" || part == "." || part == ".." {
				invalid = true
				break
			}
		}
	}
	if invalid {
		return protocol.NewError(protocol.CategoryUsage, codeFileInvalid,
			"Use SKILL.md or a relative references/*.md path", protocol.Object{"file": file})
	}
	return nil
}

// readFailed 构造“允许路径但读不到”的 operational 错误。
//
// details 只有相对路径与 reasonCode，没有绝对路径、安装位置或底层错误文本。
func readFailed(file, reasonCode string) error {
	return protocol.NewError(protocol.CategoryOperational, codeReadFailed,
		"Could not read the bundled skill document",
		protocol.Object{"file": file, "reasonCode": reasonCode})
}

// unsafeFile 构造“文档超出体积上限”的 operational 错误。
func unsafeFile(file string) error {
	return protocol.NewError(protocol.CategoryOperational, codeFileUnsafe,
		"Bundled skill document exceeds the size limit",
		protocol.Object{"file": file, "maxBytes": bundled.MaxDocumentBytes})
}

// references 返回当前产物可读的全部 reference 路径，按字典序排序。
//
// 排序是输出契约的一部分：Agent 会把 `data.references` 直接当作下一次 `--file` 的候选列表，
// 顺序不稳定会让同一产物的两次输出无法比较。
func references(docs bundled.Documents) []string {
	refs := make([]string, 0, len(docs))
	for name := range docs {
		if strings.HasPrefix(name, "references/") && strings.HasSuffix(name, ".md") {
			refs = append(refs, name)
		}
	}
	sort.Strings(refs)
	return refs
}
