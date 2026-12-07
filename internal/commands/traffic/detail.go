package traffic

import (
	"context"
	"strings"

	"github.com/spf13/cobra"

	"w2x/internal/cli"
	"w2x/internal/protocol"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/projection"
	"w2x/internal/traffic/source"
	traffictext "w2x/internal/traffic/text"
	trafficwarnings "w2x/internal/traffic/warnings"
)

// detailJSONBytes 是 detail 输出 data 的框架层上限。
//
// 单条 traffic item 已先按 `projection.DefaultItemBytes`（16 MiB）降级，因此这里不能再用 16 MiB：
// 那是记录事实的预算，不是 usage 上限，`--pretty` 缩进还会让它略微变大。这里用 64 MiB
// 只拦住明显失控的输出。
const detailJSONBytes = 64 * 1024 * 1024

// DetailModule 返回 `traffic detail` 命令。
//
// 它是 unary 命令：成功时返回一个 traffic item（trafficId/source/state/completeness/selected），
// 在途或字段不完整只体现在 state/completeness 上，不伪装成业务失败。找不到 ID 返回
// TRAFFIC_NOT_FOUND（operational，exit 1），读取期间源换代返回 SESSION_CHANGED。
func DetailModule(deps Deps) cli.Module {
	return cli.Module{
		Path:  []string{"traffic", "detail"},
		Short: "Show one traffic item retained in the Session's Whistle cache",
		Descriptor: protocol.Descriptor{
			ID:          "traffic.detail",
			DataVersion: 2,
		},
		MaxItemBytes: detailJSONBytes,
		Bind: func(cmd *cobra.Command) cli.Handler {
			var (
				round      string
				selectArgs []string
			)
			cmd.Args = roundAwareArgs(cobra.ExactArgs(1))
			// --round 只为给出明确拒绝而注册；值不参与任何逻辑，Changed 即报错。
			cmd.Flags().StringVar(&round, "round", "", "Round ID (unsupported: Round traffic is not available)")
			cmd.Flags().StringArrayVar(&selectArgs, "select", nil,
				"Traffic field to return (repeatable; replaces the default projection)")
			cmd.Long = "Show one traffic item from the Session's retained Whistle cache.\n\n" +
				"The default projection is summary, timing, req.headers, res.headers and rules; request and " +
				"response bodies are not output by default. Reading one detail still requests the full record " +
				"without `status` (a status refresh drops headers), so Whistle returns both bodies along with the " +
				"other side facts; they are simply not projected unless `--select req.body`/`res.body` asks for " +
				"them. Each " +
				"`--select` value replaces the whole default projection, duplicates keep their first position, " +
				"and unknown fields are rejected before any Session admission with PROJECTION_FIELD_UNKNOWN.\n\n" +
				"An in-flight or partially captured request still returns the facts that exist together with " +
				"`state` and `completeness`; Whistle-dropped bodies are reported as unavailable rather than " +
				"re-read or waited for. A projection that still exceeds 16 MiB is reduced to the identity-only " +
				"item plus the projection-limit reason and a TRAFFIC_PROJECTION_TRUNCATED warning.\n\n" +
				"Malformed traffic IDs are CLI_ARGUMENT_INVALID (usage, exit 2). A well-formed ID " +
				"that is absent from the retained cache is TRAFFIC_NOT_FOUND (exit 1); it is never replaced by " +
				"another request with the same URL. If the Session's Whistle instance is replaced while " +
				"reading, the command returns SESSION_CHANGED instead of mixing two run incarnations.\n\n" +
				"`--round` is rejected with TRAFFIC_ROUND_UNSUPPORTED: the Go build keeps no Round traffic store." + identityRetryHelp
			cmd.Example = "  w2x traffic detail abc123\n" +
				"  w2x traffic detail abc123 --select summary --select res.body\n" +
				"  w2x traffic detail abc123 --format text"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				// 1. --round 先于其他所有校验：它拒绝的是整个命令形态，不该先报 ID/select 细节。
				if cmd.Flags().Changed("round") {
					return cli.UnaryResult{}, roundUnsupportedError()
				}
				// 2. traffic-id 形状是纯校验，必须在 Session 准入之前完成。
				trafficID, err := source.ValidateTrafficID(args[0])
				if err != nil {
					return cli.UnaryResult{}, err
				}
				// 3. --select 同样是纯函数；nil 表示没传，使用 detail 默认预设。
				var supplied []string
				if cmd.Flags().Changed("select") {
					supplied = selectArgs
				}
				selection, err := projection.Resolve(supplied, projection.Default(projection.UseCaseDetail))
				if err != nil {
					return cli.UnaryResult{}, err
				}
				// 4. 到这里才构造生产依赖并读取：任何 usage 错误都不应触碰 Session 或 Whistle。
				reader, err := resolveDetail(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				result, err := reader.Read(ctx, trafficID)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				item, degraded, err := projectDetail(result, selection)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				var limited []string
				if degraded {
					// 降级必须报告，否则 Agent 会以为拿到的是完整投影。
					limited = append(limited, item.TrafficID)
				}
				return cli.UnaryResult{
					Data: item,
					Text: renderDetailText(item, result.Source.Kind),
					Warnings: trafficwarnings.Aggregate([]capture.Capture{result.Capture}, limited,
						trafficwarnings.ScopeDetailItem),
				}, nil
			}}
		},
	}
}

// resolveDetail 组装一次 detail 读取。
//
// 放在 usage 校验之后：help、非法参数与非法投影都不会创建任何状态或访问进程。
func resolveDetail(ctx context.Context, deps Deps) (Reader, error) {
	reader, err := deps.Resolve(ctx)
	if err != nil {
		return nil, err
	}
	if reader == nil {
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Traffic detail reader is not available", nil)
	}
	return reader, nil
}

// projectDetail 把一条规范化 capture 投影成公开 item，并按单 item 预算降级。
//
// 返回的 degraded 为 true 时，调用方必须把该 trafficId 计入 TRAFFIC_PROJECTION_TRUNCATED
// warning；这里不自己聚合 warning，避免同一事实出现两条不同 code。
func projectDetail(result source.ReadResult, selection []projection.Field) (projection.Item, bool, error) {
	item := projection.Item{
		TrafficID:      result.Capture.TrafficID,
		Source:         result.Source,
		State:          result.Capture.State,
		Completeness:   result.Capture.Completeness,
		MetadataIssues: result.Capture.MetadataIssues,
		Selected:       projection.Project(result.Capture, selection),
	}
	bounded, degraded, err := projection.BoundItem(item, projection.DefaultItemBytes)
	if err != nil {
		return projection.Item{}, false, protocol.Wrap(err, protocol.CategoryInternal,
			protocol.CodeInternal, "Traffic item could not be measured", nil)
	}
	return bounded, degraded, nil
}

// renderDetailText 渲染 text 格式的一个 traffic item。
//
// 头部顺序固定为 Traffic/State → 投影块 → metadata 归因 → Source/Completeness：State 是 Agent
// 判断“是否终态”的第一事实，Source/Completeness 是读取边界与可信度，放在投影之后不打断阅读。
func renderDetailText(item projection.Item, sourceKind string) string {
	lines := []string{
		"Traffic: " + item.TrafficID,
		"State: " + string(item.State),
	}
	lines = append(lines, traffictext.Selected(item.Selected)...)
	lines = append(lines, traffictext.MetadataIssues(item.MetadataIssues)...)
	lines = append(lines, "Source: "+sourceKind)
	lines = append(lines, "Completeness: "+completenessText(item.Completeness))
	return strings.Join(lines, "\n")
}

// completenessText 把完整性事实渲染成 complete/incomplete。
func completenessText(completeness capture.Completeness) string {
	if completeness.Complete {
		return "complete"
	}
	return "incomplete"
}
