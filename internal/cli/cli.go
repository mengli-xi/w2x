// Package cli 负责命令装配、参数解析、输出格式决策和退出码，是 Cobra 唯一的使用者。
//
// 它不包含业务逻辑：每个命令以 Module 注册，解析完成后才调用 Module 的处理函数。
// 解析和执行分两步，这样 help、version 和参数错误都不会触发任何业务副作用。
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"w2x/internal/buildinfo"
	"w2x/internal/protocol"
)

// EnvFormat 是可以覆盖默认输出格式的环境变量。优先级：--format > W2X_FORMAT > 默认值。
const EnvFormat = "W2X_FORMAT"

// Env 是 CLI 与进程环境之间的全部接口。测试用它替换真实的 stdin/stdout/stderr 和环境变量。
type Env struct {
	Stdin     io.Reader
	Stdout    io.Writer
	Stderr    io.Writer
	LookupEnv func(string) (string, bool)
}

// UnaryResult 是单结果命令的成功返回。Text 是 text 格式下的渲染结果；为空时退回缩进 JSON。
type UnaryResult struct {
	Data     any
	Text     string
	Warnings []protocol.Warning
	Hints    []protocol.Hint
}

// ItemSink 是流式命令写 item 的唯一出口。Emit 返回的错误（例如管道已关闭）必须让处理函数尽快结束。
type ItemSink interface {
	Emit(data any, text string) error
}

// ObservationSink 是观察 stream 专用的 ItemSink：比普通 sink 多一个 ready 语义。
//
// 框架要靠 ready 区分“还没开始观察”和“已经交付过结果”，因此不能用 item 自带的字段猜：
// ready 帧在计数上算一条 item（NDJSON 的 index 连续、end.meta.count 含它），但不算数据 item，
// failed end 的 partial 只按数据 item 判定（COMMANDS §3.1）。
type ObservationSink interface {
	ItemSink
	// Ready 写 ready 帧：它是准备完成、真正开始等待的握手，text 格式下由命令给出人读文本。
	// 每条观察 stream 只允许写一次；重复写是命令层 bug，框架返回 internal 错误。
	Ready(data any, text string) error
}

// ObservationPhase 是观察 stream 准备完成之后的等待阶段。
//
// 它由 PreparedObservation.Run 承载，只能在准入、起点、身份等准备动作成功之后执行：此时框架已经写出
// start 帧，之后的所有失败都只以唯一 failed end 收尾。
type ObservationPhase func(ctx context.Context, out ObservationSink) (StreamEnd, error)

// PreparedObservation 把准备好的等待阶段与资源释放责任一起交给框架。
//
// Run 只在 start 写成功后调用；Close 无论 Run 是否执行都由框架恰好调用一次，且在写 end 前完成。
// Close 可为 nil（无资源），不得写输出或改变命令结论；准备阶段返回错误时也可携带 Close。
// Prepare 返回之前发生的失败或 panic 仍由准备阶段自己释放尚未交出的资源。
type PreparedObservation struct {
	Run   ObservationPhase
	Close func()
}

// CollectionPolicy 把 stream 命令从“观察 stream”变成“可收集 stream”。
//
// 观察 stream（`traffic wait` 这类持续观察命令）默认 NDJSON 并拒绝 JSON，因为把 ready 帧推迟到
// 结束才可见会让 Agent 误以为存在实时握手。普通枚举命令（`session list`）相反：它产出有限集合，
// 默认 JSON 聚合成 `data` 数组更符合 Agent 消费习惯，NDJSON/text 仍然可用。
type CollectionPolicy struct {
	// MaxItems 是 JSON `data` 数组允许的最大 item 数。
	MaxItems int
	// MaxBytes 是完整 JSON envelope（含 data/warnings/hints）的字节上限。
	MaxBytes int
	// EmptyText 是 text 格式下没有任何 item 时输出的文本；空集合是成功结果，不能靠伪造 item 触发。
	EmptyText string
}

// WaitReason 是 `traffic.wait` 成功结束的封闭原因枚举。
//
// 只接受 matched 或 timeout，与 wait 输出的 summary.reason 同源；不能传入任意字符串，避免诊断通道
// 退化成第二条输出通道。
type WaitReason string

const (
	// WaitReasonMatched 表示等待在超时前收齐了目标请求。
	WaitReasonMatched WaitReason = "matched"
	// WaitReasonTimeout 表示等待因到达 --timeout 正常结束。
	WaitReasonTimeout WaitReason = "timeout"
)

// Valid 判断 reason 是否属于封闭集合。
func (r WaitReason) Valid() bool {
	return r == WaitReasonMatched || r == WaitReasonTimeout
}

// StreamEnd 是流式命令成功结束时附带的终态信息。count 由框架填写。
type StreamEnd struct {
	Warnings []protocol.Warning
	Hints    []protocol.Hint
	Meta     protocol.Object
	// WaitReason 仅由观察等待命令（traffic.wait）在正常结束时上报封闭原因；其他命令留空。
	WaitReason WaitReason
}

// Handler 是解析完成后执行的命令逻辑。Unary、Stream 与 Prepare 必须恰好设置一个。
type Handler struct {
	Unary func(ctx context.Context, args []string) (UnaryResult, error)
	// Stream 是可收集 stream（Module.Collection 非 nil）的处理函数。
	Stream func(ctx context.Context, args []string, out ItemSink) (StreamEnd, error)
	// Prepare 是观察 stream（Module.Collection 为 nil）的入口，负责可能失败的准备阶段。
	//
	// 准备阶段做准入、建立起点、固定身份这类“失败就不该开始观察”的动作，并把结果通过返回的
	// PreparedObservation 交给等待阶段，避免两段逻辑共享隐式可变状态。框架在 Prepare 成功返回
	// 之前不写 start 帧，因此准备失败（含 ctx 取消）按 start 前错误处理：stderr 输出 error，
	// 退出码由 category 决定，stdout 不出 start。start 之后的错误只走唯一 failed end。
	//
	// Prepare 自己不能写任何输出，也不能假设 stdout 已就绪；ready 帧由返回的 phase 通过
	// ObservationSink.Ready 发出；资源释放交给 PreparedObservation.Close，而不是只放在 Run 的 defer 中。
	Prepare func(ctx context.Context, args []string) (*PreparedObservation, error)
	// Terminal 是命令终态钩子：执行前返回结束回调，退出码确定后调用一次。
	//
	// 用它承载“每条执行过的命令必须恰好收尾一次”的旁路产物（例如 personal 构建的正则专项统计）：
	// 开始端点在任何输出之前调用，结束端点无论准备失败、start 帧写不出去、输出失败还是正常结束都恰好
	// 调用一次，实现方不需要在每条返回路径上重复收尾，也不会为了收尾去做业务动作。参数是本次执行
	// 的位置参数（框架已复制，实现可以长期持有）。
	//
	// 两端都只在命令真的开始执行之后发生：help、version、未知命令、参数错误与格式决策失败不会调用
	// 它。实现不得写 stdout/stderr，也不得改变命令输出和退出码；框架兜住 panic 并把失败吞掉。
	Terminal func(args []string) (finish func(outcome DiagnosticOutcome))
	// RerunArgv 返回集合聚合超限时重跑 hint 在命令路径之后附带的参数。
	//
	// 它只在执行期调用（此时 flag 已经解析），只包含本次显式出现的 flag（例如 `--record login`）：
	// hint 必须是一条“同样的命令加 --format ndjson”，丢掉作用域 flag 会把它变成另一条命令
	// （Session 作用域）。框架仍负责追加 `--format ndjson`，这里不要重复。
	RerunArgv func() []string
	// SkipSessionDiagnostics 在完全不使用 Session 的执行模式下阻止诊断目标解析。
	// 在 flag 已解析后求值；profile 文件编辑连旁路也不能读取 W2X_SESSION 或写 Session 日志。
	SkipSessionDiagnostics func() bool
}

// Module 描述一个叶子命令。
//
// Bind 在 Cobra 命令上声明位置参数和 flag，返回的 Handler 通过闭包读取解析结果。
// Bind 没有设置 cmd.Args 时视为不接受位置参数。
//
// Collection 非 nil 时该命令是可收集 stream（Handler.Stream）：默认 JSON，三个格式都支持。
// Collection 为 nil 的 stream 是观察 stream（Handler.Prepare）：默认 NDJSON、拒绝 JSON，并且
// start 帧推迟到准备阶段完成之后。
type Module struct {
	Path  []string
	Short string
	// DiagnosticSelector 返回本命令实际使用的 Session 位置 selector。
	//
	// 只有把第一个 positional 当作 Session selector 的命令才设置它。诊断的目标解析按
	// “位置 selector → `W2X_SESSION` → workspace attachment”进行；没有这个位置参数的命令只看后两个
	// 来源。它只服务诊断，不参与业务执行，也不能用来改变命令的解析结果。
	DiagnosticSelector func(args []string) (string, bool)
	// DiagnosticWorkspaceOnly 让诊断的目标解析跳过位置 selector 与 `W2X_SESSION`，只按 workspace
	// attachment 解析。
	//
	// 用于业务目标固定是“当前 workspace 绑定”的命令（例如 `session detach`）：诊断必须与被诊断
	// 命令看同一个 Session，否则会把它记到环境变量指向的另一个 Session 上。
	DiagnosticWorkspaceOnly bool
	// Aliases 是同一 leaf 的额外命令名（只替换最后一段），例如 `record create` 的 `new`。
	//
	// 别名必须与已注册的命令路径（含其它模块的别名）互不相同，否则装配整体失败：静默覆盖会让
	// Agent 以为执行了 A 却实际执行了 B。别名不会出现在 `Path` 里，Collection/描述符仍按主路径
	// 注册，因此 hint argv 也只生成主路径。
	Aliases    []string
	Descriptor protocol.Descriptor
	Collection *CollectionPolicy
	// MaxItemBytes 是单个 item 的 UTF-8 字节上限；0 表示不限。
	//
	// JSON/NDJSON 按 canonical JSON 字节计量，text 按渲染后的 item 文本计量。超限使用
	// CLI_ITEM_LIMIT_EXCEEDED，不提供换格式的 hint，因为换格式修不好单个超限 item。
	MaxItemBytes int
	Bind         func(cmd *cobra.Command) Handler
}

// DiagnosticOutcome 是命令终态的可持久化投影。
//
// 它只带“成功，或稳定 category/code”，不带 message/details：诊断不是第二条错误输出通道。
// WaitReason 是给 `traffic.wait` 成功结束预留的封闭枚举，其他命令与失败路径恒为空。
type DiagnosticOutcome struct {
	// Success 表示命令以成功结束。
	Success bool
	// Category 与 Code 只在失败时有效。
	Category protocol.Category
	Code     string
	// WaitReason 只在成功且由受限枚举上报时有效（matched/timeout）。
	WaitReason WaitReason
}

// DiagnosticRequest 是开始一次命令诊断所需的上下文。
type DiagnosticRequest struct {
	// Descriptor 是被执行命令的稳定描述符。
	Descriptor protocol.Descriptor
	// Selector 返回本命令的位置 Session selector；命令没有该位置参数时可以是 nil。
	Selector func() (string, bool)
	// WorkspaceOnly 见 Module.DiagnosticWorkspaceOnly。
	WorkspaceOnly bool
	// LookupEnv 读 `W2X_SESSION`，与格式决策共用同一个 Env；可以为 nil。
	LookupEnv func(string) (string, bool)
}

// CommandDiagnostics 是命令结束钩子：命令执行前只读解析目标 Session，执行后追加一条终态。
//
// Begin 必须只读：不修复 attachment、不取 Session 锁、不改任何 state；解析失败或目标不存在时返回
// nil，表示本命令不写诊断。非 nil 的返回值在命令结束（输出写完或输出失败）后调用一次。
// 两个方向都不得让错误或 panic 逃出，也不能写 stdout/stderr：钩子失败不能改变命令输出和退出码。
type CommandDiagnostics interface {
	// Begin 返回本次命令的结束回调；返回 nil 表示不写诊断。
	Begin(req DiagnosticRequest) func(DiagnosticOutcome)
}

// Group 给中间命令组提供帮助说明。没有登记的组仍会自动创建，只是没有说明。
type Group struct {
	Path  []string
	Short string
}

// Spec 是一次运行装配的全部命令。由 cmd/w2x 按 flavor 组装后传入，不使用包级注册表。
type Spec struct {
	// BeforeCommand 在解析与格式决策成功后、诊断和业务访问状态前执行。
	// help/version 不调用；生产装配用它校验现有状态根的安全性，失败按正常协议返回。
	BeforeCommand func(context.Context, []string) error
	Modules       []Module
	Groups        []Group
	// Diagnostics 是命令结束诊断钩子；nil 表示本产物不写诊断。
	//
	// 它只影响“是否追加一条诊断”，不影响命令树、输出格式或退出码；help、version、参数错误与格式
	// 决策失败都不会调用它。
	Diagnostics CommandDiagnostics
}

// plan 是解析阶段选中的命令，执行阶段才使用。
type plan struct {
	module  *Module
	handler Handler
	args    []string
}

// Run 解析 args（不含程序名）并执行选中的命令，返回进程退出码。
func Run(ctx context.Context, env Env, args []string, spec Spec) int {
	root, flags, selected, err := build(env, spec)
	if err != nil {
		return writePreDispatchError(env, args, nil, protocol.FromError(err), nil)
	}
	root.SetArgs(args)
	execErr := root.Execute()
	if execErr != nil {
		pe := protocol.FromError(execErr)
		var hints []protocol.Hint
		if pe.Code == protocol.CodeSubcommandRequired {
			if argv, ok := pe.Details["helpArgv"].([]string); ok {
				hints = []protocol.Hint{{
					Code: protocol.CodeShowHelp, Kind: protocol.HintNextStep,
					Message: "Show available subcommands.", Command: &protocol.HintCommand{Argv: argv},
				}}
				delete(pe.Details, "helpArgv")
			}
		}
		return writePreDispatchError(env, args, nil, pe, hints)
	}
	if *selected == nil {
		// help 或 version 已由 Cobra 写到 stdout，不做格式校验，也不执行任何命令。
		return protocol.ExitOK
	}
	p := *selected
	kind := kindOf(p.handler)
	format, ferr := decideFormat(flags.format, flags.formatSet, flags.pretty, env, kind)
	if ferr != nil {
		w := &protocol.Writer{Stdout: env.Stdout, Stderr: env.Stderr, Format: fallbackFormat(flags.format, flags.formatSet, env)}
		desc := p.module.Descriptor
		return finish(w.WriteError(&desc, ferr, nil, ferrHints(ferr)), ferr.Category.ExitCode())
	}
	w := &protocol.Writer{Stdout: env.Stdout, Stderr: env.Stderr, Format: format, Pretty: flags.pretty}
	if spec.BeforeCommand != nil {
		if err := spec.BeforeCommand(ctx, p.module.Path); err != nil {
			pe := protocol.FromError(err)
			desc := p.module.Descriptor
			return finish(w.WriteError(&desc, pe, nil, pe.Hints), pe.Category.ExitCode())
		}
	}
	// 诊断钩子在这里开始：格式决策已经通过，业务执行还没开始，因此计时与“命令是否真的执行了”一致。
	// 结束回调在输出写完（或输出失败）之后调用一次，钩子自身的失败不影响下面的退出码。
	finishDiagnostics := beginDiagnostics(spec.Diagnostics, p, env)
	finishTerminal := beginTerminal(p.handler, p.args)
	trace := &commandTrace{}
	var code int
	switch kind {
	case kindUnary:
		code = runUnary(ctx, w, p, trace)
	case kindCollect:
		code = runCollect(ctx, w, p, trace)
	default:
		code = runStream(ctx, w, p, trace)
	}
	outcome := trace.outcome(code)
	completeDiagnostics(finishDiagnostics, outcome)
	completeTerminal(finishTerminal, outcome)
	return code
}

type globalFlags struct {
	format    string
	formatSet bool
	pretty    bool
}

type resultKind int

const (
	// kindUnary 是单结果命令。
	kindUnary resultKind = iota
	// kindStream 是观察 stream：默认 NDJSON，拒绝 JSON。
	kindStream
	// kindCollect 是可收集 stream：默认 JSON，三个格式都支持。
	kindCollect
)

// kindOf 由 Handler 设置的那一种处理函数决定结果类型；调用它之前 build 已经校验过三选一。
func kindOf(h Handler) resultKind {
	switch {
	case h.Unary != nil:
		return kindUnary
	case h.Prepare != nil:
		return kindStream
	default:
		return kindCollect
	}
}

// build 组装 Cobra 命令树。selected 在叶子命令被选中时写入，Execute 返回后读取。
func build(env Env, spec Spec) (*cobra.Command, *globalFlags, **plan, error) {
	flags := &globalFlags{}
	var selected *plan

	// Version 用 buildinfo.DisplayVersion：personal 会多一个 ` (personal)` 后缀。模板本身不变，
	// 因此两种产物的版本号字段格式仍然一致。
	root := &cobra.Command{
		Use:           "w2x",
		Short:         "Agent-friendly CLI for Whistle HTTP APIs and test traffic workflows",
		Version:       buildinfo.DisplayVersion(),
		SilenceErrors: true,
		SilenceUsage:  true,
		Args:          cobra.ArbitraryArgs,
		RunE:          groupRunE(nil),
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetVersionTemplate("{{.Version}}\n")
	root.Flags().BoolP("version", "V", false, "Print the version number")
	root.PersistentFlags().StringVar(&flags.format, "format", "", "Output format: json, ndjson, or text (default: json; env: "+EnvFormat+")")
	root.PersistentFlags().BoolVar(&flags.pretty, "pretty", false, "Pretty-print JSON output; only valid with JSON format")
	root.SetOut(env.Stdout)
	root.SetErr(env.Stderr)
	root.SetIn(env.Stdin)
	root.SetFlagErrorFunc(flagError)
	root.PersistentPreRun = func(cmd *cobra.Command, _ []string) {
		flags.formatSet = cmd.Flags().Changed("format")
	}

	groupShort := map[string]string{}
	for _, g := range spec.Groups {
		groupShort[strings.Join(g.Path, " ")] = g.Short
	}
	nodes := map[string]*cobra.Command{"": root}
	// leafKeys 记录已注册的 leaf（含别名），让后续模块不能把 leaf 当成中间命令组复用。
	leafKeys := map[string]struct{}{}
	ensureGroup := func(path []string) (*cobra.Command, error) {
		parent := root
		for i := range path {
			key := strings.Join(path[:i+1], " ")
			if _, isLeaf := leafKeys[key]; isLeaf {
				return nil, fmt.Errorf("command path %q is both a leaf and a command group", key)
			}
			if c, ok := nodes[key]; ok {
				parent = c
				continue
			}
			c := &cobra.Command{
				Use:   path[i],
				Short: groupShort[key],
				Args:  cobra.ArbitraryArgs,
				RunE:  groupRunE(append([]string(nil), path[:i+1]...)),
			}
			parent.AddCommand(c)
			nodes[key] = c
			parent = c
		}
		return parent, nil
	}

	for i := range spec.Modules {
		m := &spec.Modules[i]
		if len(m.Path) == 0 || m.Bind == nil {
			return nil, nil, nil, fmt.Errorf("module %q is incomplete", m.Descriptor.ID)
		}
		if m.Collection != nil && (m.Collection.MaxItems <= 0 || m.Collection.MaxBytes <= 0) {
			return nil, nil, nil, fmt.Errorf("module %q has an invalid collection policy", m.Descriptor.ID)
		}
		if m.MaxItemBytes < 0 {
			return nil, nil, nil, fmt.Errorf("module %q has a negative item limit", m.Descriptor.ID)
		}
		if len(m.Descriptor.ID) == 0 {
			return nil, nil, nil, fmt.Errorf("module %q has no command id", strings.Join(m.Path, " "))
		}
		key := strings.Join(m.Path, " ")
		if _, dup := nodes[key]; dup {
			return nil, nil, nil, fmt.Errorf("command path %q registered twice", key)
		}
		aliasKeys := make([]string, 0, len(m.Aliases))
		for _, alias := range m.Aliases {
			// 别名只替换最后一段：`record new` 与 `record create` 是同一 leaf，不能跨组重定向。
			if alias == "" || strings.ContainsAny(alias, " \t/") || alias == m.Path[len(m.Path)-1] {
				return nil, nil, nil, fmt.Errorf("module %q has an invalid alias %q", m.Descriptor.ID, alias)
			}
			aliasKey := strings.Join(append(append([]string(nil), m.Path[:len(m.Path)-1]...), alias), " ")
			if _, dup := nodes[aliasKey]; dup {
				return nil, nil, nil, fmt.Errorf("command path %q registered twice", aliasKey)
			}
			aliasKeys = append(aliasKeys, aliasKey)
		}
		parent, err := ensureGroup(m.Path[:len(m.Path)-1])
		if err != nil {
			return nil, nil, nil, err
		}
		cmd := &cobra.Command{Use: m.Path[len(m.Path)-1], Short: m.Short, Aliases: append([]string(nil), m.Aliases...)}
		h := m.Bind(cmd)
		// 三种结果类型必须由 Handler 三选一声明：Unary / Stream（可收集）/ Prepare（观察）。
		// 让类型与 Collection 策略交叉校验，避免“注册成观察 stream 却只有可收集语义”这种
		// 只在运行期才表现为少写 start 或拒错格式的隐性错误。
		declared := 0
		for _, set := range []bool{h.Unary != nil, h.Stream != nil, h.Prepare != nil} {
			if set {
				declared++
			}
		}
		if declared != 1 {
			return nil, nil, nil, fmt.Errorf("module %q must set exactly one of Unary, Stream or Prepare", m.Descriptor.ID)
		}
		if m.Collection != nil && h.Stream == nil {
			return nil, nil, nil, fmt.Errorf("module %q declares a collection policy but is not a collect stream", m.Descriptor.ID)
		}
		if m.Collection == nil && h.Stream != nil {
			return nil, nil, nil, fmt.Errorf("module %q is a collect stream without a collection policy", m.Descriptor.ID)
		}
		if cmd.Args == nil {
			cmd.Args = cobra.NoArgs
		}
		cmd.Args = typedArgs(cmd.Args)
		cmd.RunE = func(_ *cobra.Command, args []string) error {
			selected = &plan{module: m, handler: h, args: args}
			return nil
		}
		parent.AddCommand(cmd)
		nodes[key] = cmd
		leafKeys[key] = struct{}{}
		// 别名与主路径共用同一个节点：后续模块既不能复用别名路径，也不能在同一父级再注册同名 leaf。
		for _, aliasKey := range aliasKeys {
			nodes[aliasKey] = cmd
			leafKeys[aliasKey] = struct{}{}
		}
	}
	return root, flags, &selected, nil
}

// groupRunE 处理只给出命令组、没有给出叶子命令的情况。
// path 为 nil 表示根命令。多出来的位置参数就是未知命令名。
func groupRunE(path []string) func(*cobra.Command, []string) error {
	return func(_ *cobra.Command, args []string) error {
		if len(args) > 0 {
			return protocol.NewError(protocol.CategoryUsage, protocol.CodeUnknownCommand, "Unknown command",
				protocol.Object{"argv": append(append([]string(nil), path...), args...)})
		}
		// help hint 的 argv 同样只能来自 ApplicationArgv：唯一 argv 来源，避免这条建议由字符串拼接
		// 变成另一条命令。
		details := protocol.Object{}
		if helpArgv := protocol.ApplicationArgvOrNil(path, "--help"); helpArgv != nil {
			details["helpArgv"] = helpArgv
		}
		return protocol.NewError(protocol.CategoryUsage, protocol.CodeSubcommandRequired, "Subcommand is required",
			details)
	}
}

// typedArgs 把 Cobra 的位置参数校验错误转成稳定的 usage 错误。
func typedArgs(check cobra.PositionalArgs) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if err := check(cmd, args); err != nil {
			var pe *protocol.Error
			if errors.As(err, &pe) {
				return pe
			}
			return protocol.NewError(protocol.CategoryUsage, protocol.CodeArgumentInvalid, "Invalid positional arguments",
				protocol.Object{"command": cmd.CommandPath(), "count": len(args)})
		}
		return nil
	}
}

// flagError 把 pflag 的解析错误转成稳定错误。只回显 flag 名，不回显取值，避免把规则正文或凭据带到输出里。
func flagError(_ *cobra.Command, err error) error {
	msg := err.Error()
	if name, ok := strings.CutPrefix(msg, "unknown flag: "); ok {
		return protocol.NewError(protocol.CategoryUsage, protocol.CodeUnknownOption, "Unknown option", protocol.Object{"option": name})
	}
	if strings.HasPrefix(msg, "unknown shorthand flag: ") {
		return protocol.NewError(protocol.CategoryUsage, protocol.CodeUnknownOption, "Unknown option", nil)
	}
	return protocol.Wrap(err, protocol.CategoryUsage, protocol.CodeArgumentInvalid, "Invalid option", protocol.Object{"option": flagNameOf(msg)})
}

// flagNameOf 从 pflag 报错里取出 flag 名，例如 `invalid argument "x" for "--port" flag`。取不到时返回空串。
func flagNameOf(msg string) string {
	if i := strings.LastIndex(msg, `for "`); i >= 0 {
		rest := msg[i+len(`for "`):]
		if j := strings.Index(rest, `"`); j >= 0 {
			return rest[:j]
		}
	}
	if name, ok := strings.CutPrefix(msg, "flag needs an argument: "); ok {
		return strings.Trim(name, "'")
	}
	return ""
}

// decideFormat 按 --format > W2X_FORMAT > 默认值决定格式，并校验它与命令类型、--pretty 是否兼容。
//
// 默认值是命令类型的属性：观察 stream 默认 ndjson；unary 与可收集 stream 默认 json。显式格式的
// 限制同样按类型区分——观察 stream 拒绝 json（聚合成一个 JSON 会把 ready 帧推迟到结束才可见，
// Agent 会误以为有实时握手），unary 拒绝 ndjson。
func decideFormat(flagValue string, flagSet, pretty bool, env Env, kind resultKind) (protocol.Format, *protocol.Error) {
	raw, explicit := flagValue, flagSet
	if !explicit {
		if v, ok := env.LookupEnv(EnvFormat); ok {
			raw, explicit = v, true
		}
	}
	var format protocol.Format
	if explicit {
		f, ok := protocol.ParseFormat(raw)
		if !ok {
			return "", protocol.NewError(protocol.CategoryUsage, protocol.CodeFormatInvalid, "Invalid output format", protocol.Object{"value": raw})
		}
		format = f
	} else if kind == kindStream {
		format = protocol.FormatNDJSON
	} else {
		format = protocol.FormatJSON
	}
	if kind == kindUnary && format == protocol.FormatNDJSON {
		return "", protocol.NewError(protocol.CategoryUsage, protocol.CodeFormatUnsupported, "NDJSON format is not supported for unary commands", protocol.Object{"format": string(format)})
	}
	if kind == kindStream && format == protocol.FormatJSON {
		return "", protocol.NewError(protocol.CategoryUsage, protocol.CodeFormatUnsupported, "JSON format is not supported for streaming commands", protocol.Object{"format": string(format)})
	}
	if pretty && format != protocol.FormatJSON {
		return "", protocol.NewError(protocol.CategoryUsage, protocol.CodePrettyUnsupported, "--pretty is only supported with JSON output", protocol.Object{"effectiveFormat": string(format)})
	}
	return format, nil
}

func ferrHints(e *protocol.Error) []protocol.Hint {
	if e.Code == protocol.CodeFormatUnsupported && e.Details["format"] == string(protocol.FormatJSON) {
		return []protocol.Hint{{Code: protocol.CodeUseNDJSON, Kind: protocol.HintRecovery, Message: "Use --format ndjson for streaming commands."}}
	}
	return nil
}

// fallbackFormat 决定格式错误本身用什么格式输出：来源合法就用它，否则用 JSON。
func fallbackFormat(flagValue string, flagSet bool, env Env) protocol.Format {
	raw := flagValue
	if !flagSet {
		v, ok := env.LookupEnv(EnvFormat)
		if !ok {
			return protocol.FormatJSON
		}
		raw = v
	}
	if f, ok := protocol.ParseFormat(raw); ok {
		return f
	}
	return protocol.FormatJSON
}

// writePreDispatchError 输出解析阶段的错误。
//
// 解析失败时 Cobra 的 flag 值不可信，这里用一个只认识 --format/--pretty 的 pflag 集合重新读一遍，
// 忽略其他未知参数；这次也失败就用 JSON。格式来源本身非法时，改为报告格式错误。
func writePreDispatchError(env Env, args []string, cmd *protocol.Descriptor, e *protocol.Error, hints []protocol.Hint) int {
	fs := pflag.NewFlagSet("recover", pflag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.ParseErrorsAllowlist.UnknownFlags = true
	format := fs.String("format", "", "")
	pretty := fs.Bool("pretty", false, "")
	w := &protocol.Writer{Stdout: env.Stdout, Stderr: env.Stderr, Format: protocol.FormatJSON}
	if fs.Parse(args) == nil {
		f, ferr := decideFormat(*format, fs.Changed("format"), *pretty, env, kindUnary)
		switch {
		case ferr == nil:
			w.Format, w.Pretty = f, *pretty
		case ferr.Code == protocol.CodeFormatUnsupported:
			// 解析错误时还不知道命令类型，ndjson 是合法格式，直接用它输出 error 事件。
			w.Format = protocol.FormatNDJSON
		default:
			w.Format = fallbackFormat(*format, fs.Changed("format"), env)
			e, hints = ferr, nil
		}
	}
	return finish(w.WriteError(cmd, e, nil, hints), e.Category.ExitCode())
}

// commandTrace 收集诊断需要的命令终态事实。
//
// 它只记录“是否失败 + 稳定 category/code”，不记录 message/details：诊断日志不能成为第二个错误输出
// 通道，也不能把可能含路径、URL 或流量片段的错误正文写进持久化文件。
type commandTrace struct {
	// failure 是命令的终态错误；只保留第一次，后续分支不会覆盖真正的根因。
	failure *protocol.Error
	// waitReason 是观察等待命令在正常结束时上报的封闭原因；仅在最终退出码为 0 时带入终态。
	waitReason WaitReason
}

// record 记录命令的终态错误。
func (t *commandTrace) record(e *protocol.Error) {
	if t != nil && t.failure == nil && e != nil {
		t.failure = e
	}
}

// recordWaitReason 记录合法的等待结束原因；非法值被忽略，不把任意字符串带进诊断终态。
func (t *commandTrace) recordWaitReason(reason WaitReason) {
	if t != nil && reason.Valid() {
		t.waitReason = reason
	}
}

// outcome 把退出码与记录到的失败折算成诊断终态。
//
// 退出码非 0 却没有任何稳定错误时（例如 stdout 已关闭、stream start 写失败）按 output 分类的
// CLI_OUTPUT_FAILED 报告：否则诊断会把一次真实失败记成成功，让排障时看到相反的事实。
// 失败路径（含 summary 之后写 end 帧失败）一律不携带 WaitReason。
func (t *commandTrace) outcome(code int) DiagnosticOutcome {
	if t != nil && t.failure != nil {
		return DiagnosticOutcome{Category: t.failure.Category, Code: t.failure.Code}
	}
	if code == protocol.ExitOK {
		var reason WaitReason
		if t != nil && t.waitReason.Valid() {
			reason = t.waitReason
		}
		return DiagnosticOutcome{Success: true, WaitReason: reason}
	}
	return DiagnosticOutcome{Category: protocol.CategoryOutput, Code: protocol.CodeOutputFailed}
}

// beginDiagnostics 调用诊断钩子的开始阶段。
//
// 钩子自己不许 panic 或写输出，但框架仍要挡住：诊断是旁路能力，任何实现缺陷都不能让一条本来会成功
// 的命令失败。返回 nil 表示本次不写诊断。
func beginDiagnostics(hook CommandDiagnostics, p *plan, env Env) (finish func(DiagnosticOutcome)) {
	if hook == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			finish = nil
		}
	}()
	if p.handler.SkipSessionDiagnostics != nil && p.handler.SkipSessionDiagnostics() {
		return nil
	}
	req := DiagnosticRequest{
		Descriptor:    p.module.Descriptor,
		WorkspaceOnly: p.module.DiagnosticWorkspaceOnly,
		LookupEnv:     env.LookupEnv,
	}
	if p.module.DiagnosticSelector != nil {
		// 复制 args：钩子在执行期才调用 selector，不能让模块看到框架后续可能复用的切片。
		args := append([]string(nil), p.args...)
		selector := p.module.DiagnosticSelector
		req.Selector = func() (string, bool) { return selector(args) }
	}
	return hook.Begin(req)
}

// completeDiagnostics 调用诊断钩子的结束回调，并吞掉 panic。
func completeDiagnostics(finish func(DiagnosticOutcome), outcome DiagnosticOutcome) {
	if finish == nil {
		return
	}
	defer func() { _ = recover() }()
	finish(outcome)
}

// beginTerminal 调用命令终态钩子的开始端点，返回结束回调。
//
// 它在写出任何输出之前调用：实现可以在这里建立“每条命令恰好收尾一次”的旁路产物，因此即使随后
// start 帧就写不出去，结束回调仍能按真实终态收尾。返回 nil 表示本次不需要收尾。钩子自己不许 panic
// 或写输出，但框架仍要挡住：这是旁路能力，实现缺陷不能让一条本来会成功的命令失败。
func beginTerminal(h Handler, args []string) (finish func(DiagnosticOutcome)) {
	if h.Terminal == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			finish = nil
		}
	}()
	// 复制 args：钩子在执行期才使用它，不能让模块看到框架后续可能复用的切片。
	return h.Terminal(append([]string(nil), args...))
}

// completeTerminal 调用终态钩子的结束回调，并吞掉 panic。收尾失败不能改变命令的退出码。
func completeTerminal(finish func(DiagnosticOutcome), outcome DiagnosticOutcome) {
	if finish == nil {
		return
	}
	defer func() { _ = recover() }()
	finish(outcome)
}

func runUnary(ctx context.Context, w *protocol.Writer, p *plan, trace *commandTrace) (code int) {
	desc := p.module.Descriptor
	defer func() {
		if r := recover(); r != nil {
			e := protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal, "Internal error", nil)
			trace.record(e)
			code = finish(w.WriteError(&desc, e, nil, nil), protocol.ExitFailure)
		}
	}()
	res, err := p.handler.Unary(ctx, p.args)
	if err != nil {
		e := protocol.FromError(err)
		trace.record(e)
		return finish(w.WriteError(&desc, e, nil, e.Hints), e.Category.ExitCode())
	}
	text := res.Text
	if w.Format == protocol.FormatText && text == "" {
		alt := *w
		alt.Format, alt.Pretty = protocol.FormatJSON, true
		if limitErr := checkItemLimit(res.Data, "", protocol.FormatJSON, p.module.MaxItemBytes, 0); limitErr != nil {
			e := protocol.FromError(limitErr)
			trace.record(e)
			return finish(w.WriteError(&desc, e, nil, e.Hints), e.Category.ExitCode())
		}
		return finish(alt.WriteUnary(desc, res.Data, res.Warnings, res.Hints, ""), protocol.ExitOK)
	}
	if limitErr := checkItemLimit(res.Data, text, w.Format, p.module.MaxItemBytes, 0); limitErr != nil {
		e := protocol.FromError(limitErr)
		trace.record(e)
		return finish(w.WriteError(&desc, e, nil, e.Hints), e.Category.ExitCode())
	}
	return finish(w.WriteUnary(desc, res.Data, res.Warnings, res.Hints, text), protocol.ExitOK)
}

// observationSink 是观察 stream 的 ItemSink 实现。
//
// 它比可收集 stream 的 sink 多两件事：ready 只认第一条（重复是命令层 bug），以及把“数据 item”
// 与 ready 分开计数——failed end 的 partial 只表示已经交付过至少一条数据 item。
// 单 item 上限在这里检查：观察 stream 的帧同样按 Module.MaxItemBytes 计量，否则一条超大 item
// 会绕过所有输出预算直接写到管道里。
type observationSink struct {
	s      *protocol.Stream
	format protocol.Format
	limit  int
	ready  bool
	items  int
}

// Emit 写一条数据 item。
func (k *observationSink) Emit(data any, text string) error {
	if err := checkItemLimit(data, text, k.format, k.limit, k.s.Count()); err != nil {
		return err
	}
	if err := k.s.Item(data, text); err != nil {
		return err
	}
	k.items++
	return nil
}

// Ready 写 ready 帧。重复调用返回 internal：两条 ready 会让“是否已开始观察”失去唯一含义。
func (k *observationSink) Ready(data any, text string) error {
	if k.ready {
		return protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal, "Stream ready written twice", nil)
	}
	if err := checkItemLimit(data, text, k.format, k.limit, k.s.Count()); err != nil {
		return err
	}
	if err := k.s.Item(data, text); err != nil {
		return err
	}
	k.ready = true
	return nil
}

// runStream 执行观察 stream：准备阶段 → start → ready/数据 item → 唯一 end。
//
// 准备阶段失败时 stdout 一帧都不写，错误按 start 前规则走 stderr 和退出码。start 写出之后，
// 任何失败（含取消和单 item 超限）只用唯一 failed end 收尾，不再往 stderr 重复终态。
// text 格式的 start 是空操作，所以“可见输出”从 ready 行开始；warnings/hints 由 End 之前的注解行
// 承载，因为 protocol.Stream.End 的 text 分支只写错误行，成功时不写任何内容。
func runStream(ctx context.Context, w *protocol.Writer, p *plan, trace *commandTrace) (code int) {
	desc := p.module.Descriptor
	// 清理作用域覆盖 start 失败与等待阶段 panic；先收尾底层工作，再写唯一终态。
	s := w.Stream(desc)
	sink := &observationSink{s: s, format: w.Format, limit: p.module.MaxItemBytes}
	var end StreamEnd
	var herr error
	if code, stopped := func() (int, bool) {
		prepared, perr := invokePrepare(ctx, p)
		if prepared != nil && prepared.Close != nil {
			defer prepared.Close()
		}
		if perr != nil {
			e := protocol.FromError(perr)
			trace.record(e)
			return finish(w.WriteError(&desc, e, nil, e.Hints), e.Category.ExitCode()), true
		}
		if err := s.Start(nil); err != nil {
			return protocol.ExitFailure, true
		}
		end, herr = invokePhase(ctx, prepared.Run, sink)
		return 0, false
	}(); stopped {
		return code
	}
	meta := protocol.Object{}
	for k, v := range end.Meta {
		meta[k] = v
	}
	meta["count"] = s.Count()
	if herr != nil {
		e := protocol.FromError(herr)
		trace.record(e)
		// partial 只按已交付的数据 item 判定：ready 是握手，不是观察结果。
		meta["partial"] = sink.items > 0
		meta["itemStreamComplete"] = false
		if e.Code == protocol.CodeItemLimitExceeded {
			// 被拒 item 不计入 count，和可收集 stream 的 validation 语义保持一致。
			meta["failurePhase"] = "validation"
		}
		// 错误自带的 hints 与命令已产出的 hints 合并输出，保证 failed end 仍是唯一的终态。
		hints := append(append([]protocol.Hint(nil), end.Hints...), e.Hints...)
		if e.Category == protocol.CategoryOutput {
			// 输出已经坏了，再写 end 多半也失败；尽力而为，退出码不受影响。
			_ = s.End(e, end.Warnings, hints, meta)
			return protocol.ExitFailure
		}
		if err := s.WriteText(textAnnotations(end.Warnings, hints)); err != nil {
			return protocol.ExitFailure
		}
		return finish(s.End(e, end.Warnings, hints, meta), e.Category.ExitCode())
	}
	meta["partial"] = false
	meta["itemStreamComplete"] = true
	trace.recordWaitReason(end.WaitReason)
	if err := s.WriteText(textAnnotations(end.Warnings, end.Hints)); err != nil {
		return protocol.ExitFailure
	}
	return finish(s.End(nil, end.Warnings, end.Hints, meta), protocol.ExitOK)
}

// invokePrepare 调用观察 stream 的准备阶段并把 panic 转成 internal 错误。
//
// 这里和 invokeStream 一样不能让 panic 逃出去；区分的是发生时机：准备阶段的 panic 还没有 start 帧，
// 因此按 start 前错误报在 stderr。返回的 Run 为 nil 同样是 internal，但仍保留 Close 交给框架收尾。
func invokePrepare(ctx context.Context, p *plan) (prepared *PreparedObservation, err error) {
	defer func() {
		if r := recover(); r != nil {
			prepared, err = nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal, "Internal error", nil)
		}
	}()
	prepared, err = p.handler.Prepare(ctx, p.args)
	if err == nil && (prepared == nil || prepared.Run == nil) {
		return prepared, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal, "Observation phase is missing", nil)
	}
	return prepared, err
}

// invokePhase 调用观察 stream 的等待阶段并把 panic 转成 internal 错误。
func invokePhase(ctx context.Context, phase ObservationPhase, out ObservationSink) (end StreamEnd, err error) {
	defer func() {
		if r := recover(); r != nil {
			end, err = StreamEnd{}, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal, "Internal error", nil)
		}
	}()
	return phase(ctx, out)
}

// finish 合并写输出的结果和本来的退出码：输出失败时一律退出 1。
func finish(writeErr error, code int) int {
	if writeErr != nil {
		return protocol.ExitFailure
	}
	return code
}
