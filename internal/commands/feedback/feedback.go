//go:build personal

// Package feedbackcmd 注册 personal 产物独有的根级命令 `w2x feedback`。
//
// 它只做 pflag 适配、输入读取和输出投影；严格校验、预算锁与原子写都在 internal/feedback。
// 本包只从带 personal 约束的文件 import，distribution 产物不会链接它，也不会注册该命令。
package feedbackcmd

import (
	"context"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"w2x/internal/cli"
	"w2x/internal/feedback"
	"w2x/internal/protocol"
	"w2x/internal/whistle/install"
)

// Deps 是命令层的依赖注入点。
type Deps struct {
	// NewStore 构造一次提交所需的本地存储。
	//
	// 生产用 DefaultDeps（HOME + 真实预算锁）；测试注入临时 HOME 或受控写入端，避免碰真实
	// `~/.w2x`。
	NewStore func() (*feedback.Store, error)
}

// DefaultDeps 返回生产依赖。
//
// HOME 在命令执行时解析，不在包初始化时读取；这样测试可以用临时 HOME 走完整生产装配，也不会
// 因为构造 Deps 就触碰真实用户目录。
func DefaultDeps() Deps {
	return Deps{NewStore: func() (*feedback.Store, error) {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return nil, protocol.NewError(protocol.CategoryOperational, install.CodeHomeInvalid,
				"User home directory could not be determined", nil)
		}
		return feedback.New(feedback.Options{Home: home})
	}}
}

// Module 返回 personal 的 `feedback` 命令。
func Module(deps Deps) cli.Module {
	return cli.Module{
		Path:  []string{"feedback"},
		Short: "Submit local feedback about w2x (personal build only)",
		Descriptor: protocol.Descriptor{
			ID:          feedback.DescriptorID,
			DataVersion: feedback.DataVersion,
		},
		Bind: func(cmd *cobra.Command) cli.Handler {
			var file string
			cmd.Args = cobra.NoArgs
			cmd.Flags().StringVar(&file, "file", "", "Read feedback JSON from <path>, or - for stdin")
			cmd.Long = "Submit one local feedback record about w2x itself.\n\n" +
				"The input is read as strict UTF-8 JSON from --file or standard input (-). Required fields are " +
				"type (missing-feature/problem/workflow), summary, expected and actual; reproduction, errorCode, " +
				"sessionId, command and impact are optional. Unknown fields, duplicate keys and oversized input " +
				"are rejected with FEEDBACK_INPUT_INVALID and exit 2; the record is never partially stored.\n\n" +
				"The record is written to the personal w2x data directory as <feedbackId>.json. Version, flavor " +
				"and the creation time are added by the CLI; the sessionId is only syntax-checked and no Session " +
				"is read. The success receipt contains feedbackId, stored and the absolute path. When the 16 MiB " +
				"budget is exhausted the command fails with FEEDBACK_STORE_FULL and keeps every existing record.\n\n" +
				"Feedback is local only: it is not uploaded, and there is no list/export/clear command. Do not " +
				"include credentials, tokens, cookies, request/response bodies, rule text or transcripts. The CLI " +
				"never captures argv; if you fill the optional command field, redact secrets to <redacted> first."
			cmd.Example = "  w2x feedback --file feedback.json\n  cat feedback.json | w2x feedback --file -"
			return cli.Handler{Unary: func(ctx context.Context, _ []string) (cli.UnaryResult, error) {
				// stdin 必须在执行期取：Bind 时命令还没挂到父节点上，`cmd.InOrStdin()` 会退回
				// os.Stdin，测试注入的 cli.Env.Stdin 与调用方的重定向就都失效了。
				return run(ctx, deps, file, cmd.InOrStdin())
			}}
		},
	}
}

// run 读取并校验输入，再交给存储层保存。
//
// 读取失败、输入非法都是 usage（exit 2）；存储失败是 operational（exit 1）。失败时不返回
// UnaryResult，因此 stdout 不可能出现回执。
func run(ctx context.Context, deps Deps, file string, stdin io.Reader) (cli.UnaryResult, error) {
	if file == "" {
		return cli.UnaryResult{}, feedback.NewInputError("file", "missing", nil)
	}
	data, err := readInput(file, stdin)
	if err != nil {
		return cli.UnaryResult{}, err
	}
	input, err := feedback.ParseInput(data)
	if err != nil {
		return cli.UnaryResult{}, err
	}
	if deps.NewStore == nil {
		return cli.UnaryResult{}, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Feedback storage is not configured", nil)
	}
	store, err := deps.NewStore()
	if err != nil {
		if classified := protocol.FromError(err); classified.Code != protocol.CodeInternal {
			return cli.UnaryResult{}, classified
		}
		return cli.UnaryResult{}, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Feedback storage could not be initialized", nil)
	}
	receipt, warnings, err := store.Submit(ctx, input)
	if err != nil {
		return cli.UnaryResult{}, err
	}
	return cli.UnaryResult{Data: receipt, Text: renderText(receipt), Warnings: warnings}, nil
}

// readInput 从 --file 指定的路径或 stdin 读取输入。
//
// 最多读 MaxInputBytes+1 字节：多读一个字节就足以让 ParseInput 区分“恰好达到上限”和“超限”，
// 不必把超大文件完整读进内存。文件路径与底层错误文本都不进入输出，避免泄漏用户目录。
func readInput(file string, stdin io.Reader) ([]byte, error) {
	if file == "-" {
		data, err := readLimited(stdin)
		if err != nil {
			return nil, feedback.NewInputError("file", "unreadable", nil)
		}
		return data, nil
	}
	handle, err := os.Open(file)
	if err != nil {
		return nil, feedback.NewInputError("file", "unreadable", nil)
	}
	defer func() { _ = handle.Close() }()
	data, err := readLimited(handle)
	if err != nil {
		return nil, feedback.NewInputError("file", "unreadable", nil)
	}
	return data, nil
}

// readLimited 读取至多 MaxInputBytes+1 字节。
func readLimited(source io.Reader) ([]byte, error) {
	return io.ReadAll(io.LimitReader(source, feedback.MaxInputBytes+1))
}

// renderText 生成 text 格式的回执。
//
// 只写“已保存”的事实与真实路径；不重复反馈正文，避免 text 输出把用户内容带到终端或日志。
func renderText(receipt feedback.Receipt) string {
	var builder strings.Builder
	builder.WriteString("stored feedback ")
	builder.WriteString(receipt.FeedbackID)
	builder.WriteString("\npath: ")
	builder.WriteString(receipt.Path)
	builder.WriteString("\n")
	return builder.String()
}
