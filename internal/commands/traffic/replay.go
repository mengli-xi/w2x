package traffic

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"w2x/internal/cli"
	"w2x/internal/protocol"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/projection"
	"w2x/internal/traffic/source"
	traffictext "w2x/internal/traffic/text"
	trafficwarnings "w2x/internal/traffic/warnings"
	"w2x/internal/whistle/composer"
)

// replay 的稳定错误码。
const (
	// CodeReplaySelectRequiresWait 表示 `--no-wait` 与 `--select` 同时出现：no-wait 只返回 ack，
	// 没有可供投影的响应。
	CodeReplaySelectRequiresWait = "REPLAY_SELECT_REQUIRES_WAIT"
	// CodeAdapterLimitExceeded 表示 Composer 回包超过 wire/decoded 字节上限。
	CodeAdapterLimitExceeded = "TRAFFIC_ADAPTER_LIMIT_EXCEEDED"
	// CodeReplayEffectUnknown 表示 POST 之后无法证明重放是否已经生效。
	//
	// 一旦返回该错误，命令不自动重试、不输出成功事实；Agent 必须先核对目标侧效果。
	CodeReplayEffectUnknown = "REPLAY_EFFECT_UNKNOWN"
)

// replayJSONBytes 是 replay 输出 data 的框架层上限，与 detail 相同（64 MiB）。
//
// 真正的降级预算是 Limits.ReplayItemBytes（16 MiB）；这里只拦住明显失控的输出。
const replayJSONBytes = 64 * 1024 * 1024

// replayCountScope 是 replay 响应警告的计数口径（单次重放的响应一侧）。
const replayCountScope = "replay-response"

// httpMethodToken 是 RFC 7230 token；重放方法必须能安全拼进 HTTP 请求行。
var httpMethodToken = regexp.MustCompile(`^[!#$%&'*+\-.^_` + "`" + `|~0-9A-Za-z]+$`)

// ReplayModule 返回 `traffic replay` 命令。
//
// 它是 unary 命令：成功时返回源 traffic 身份、重建后的请求事实与（wait 模式）重放响应；失败时
// 区分 usage、源不完整、适配器限制与 effect-unknown。POST 之后任何无法证明结果的失败都不是
// 成功，也不自动重试。
func ReplayModule(deps Deps) cli.Module {
	return cli.Module{
		Path:  []string{"traffic", "replay"},
		Short: "Replay a retained request through the Session's Whistle Composer",
		Descriptor: protocol.Descriptor{
			ID:          "traffic.replay",
			DataVersion: 2,
		},
		MaxItemBytes: replayJSONBytes,
		Bind: func(cmd *cobra.Command) cli.Handler {
			var (
				round      string
				selectArgs []string
				noWait     bool
			)
			// 位置参数校验与 search/detail 共用 roundAwareArgs：--round 必须是第一个错误。
			cmd.Args = roundAwareArgs(cobra.ExactArgs(1))
			// --round 只为给出明确拒绝而注册；值不参与任何逻辑，Changed 即报错。
			cmd.Flags().StringVar(&round, "round", "", "Round ID (unsupported: Round traffic is not available)")
			cmd.Flags().StringArrayVar(&selectArgs, "select", nil,
				"Replay response field to return (repeatable; replaces the default projection)")
			cmd.Flags().BoolVar(&noWait, "no-wait", false,
				"Dispatch the request without waiting for its response")
			cmd.Long = "Replay one retained request through the Session's own Whistle Composer.\n\n" +
				"The request is reconstructed from the retained record and sent through the Session proxy, so " +
				"Session and active Record rules apply. The source IP seen by the target is 127.0.0.1; rules " +
				"written against the original client IP behave differently. The response body is bounded by " +
				"the same 3 MiB capture limit as every other traffic command, and Whistle's 2 MiB early " +
				"response is reported as truncated with an unknown total length.\n\n" +
				"The default projection is res.headers and res.body; each `--select` value replaces the whole " +
				"default projection, duplicates keep their first position, and the allowed values are " +
				fieldList(projection.ReplaySupportedFields()) +
				". Source identity and statusCode are always returned. `--select` cannot " +
				"be combined with `--no-wait` (REPLAY_SELECT_REQUIRES_WAIT).\n\n" +
				"Before dispatch the command verifies that the retained request can be replayed byte for byte: " +
				"method and http/https URL must be valid, request headers must be complete, and the request body " +
				"must be available, empty or provably absent with consistent lengths. Truncated, unavailable or " +
				"invalid base64 bodies, non-empty GET/HEAD/OPTIONS/CONNECT bodies and any request carrying " +
				"Content-Encoding are rejected with TRAFFIC_SOURCE_INCOMPLETE and details.reason. Whistle stores " +
				"compressed request bodies decompressed (or as an error stack), so w2x cannot send the original " +
				"wire bytes; that is why request-content-encoded is a hard rejection. The Session is admitted " +
				"again right before dispatch, so a replaced instance fails with SESSION_CHANGED instead of " +
				"replaying into a recycled port.\n\n" +
				"Cancellation is honoured only before the POST is dispatched (CLI_COMMAND_CANCELLED). After " +
				"dispatch, a timeout, connection failure, HTTP error or unparsable response is " +
				"REPLAY_EFFECT_UNKNOWN with details.recoveryRequired=true: the request may already have taken " +
				"effect, so it is never retried automatically. `--no-wait` returns only the dispatch " +
				"acknowledgement. No new trafficId is returned: the replayed request is recorded with fc:1 but " +
				"that is not this command's output.\n\n" +
				"`--round` is rejected with TRAFFIC_ROUND_UNSUPPORTED: the Go build keeps no Round traffic store." + identityRetryHelp
			cmd.Example = "  w2x traffic replay abc123\n" +
				"  w2x traffic replay abc123 --select summary --select res.body\n" +
				"  w2x traffic replay abc123 --no-wait"
			return cli.Handler{Unary: func(ctx context.Context, args []string) (cli.UnaryResult, error) {
				// 1. --round 先于其他所有校验：它拒绝的是整个命令形态。
				if cmd.Flags().Changed("round") {
					return cli.UnaryResult{}, roundUnsupportedError()
				}
				// 2. traffic-id 形状是纯校验，必须在 Session 准入之前完成。
				trafficID, err := source.ValidateTrafficID(args[0])
				if err != nil {
					return cli.UnaryResult{}, err
				}
				// 3. --no-wait 与 --select 冲突先于字段值校验：no-wait 根本没有响应可投影。
				if noWait && cmd.Flags().Changed("select") {
					return cli.UnaryResult{}, replaySelectRequiresWaitError()
				}
				var supplied []string
				if cmd.Flags().Changed("select") {
					supplied = selectArgs
				}
				selection, err := projection.ResolveReplay(supplied)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				// 4. 到这里才构造生产依赖并读取：任何 usage 错误都不应触碰 Session 或 Whistle。
				reader, err := resolveReplayReader(ctx, deps)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				result, err := reader.Read(ctx, trafficID)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				// 5. 发送前的完整性校验是纯函数：不通过时不构造 Composer、不再探测 Session。
				request, err := reconstructReplayRequest(result.Capture)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				if err := replayCancelled(ctx); err != nil {
					return cli.UnaryResult{}, err
				}
				// 6. 发送前再准入一次，防止端口被别的进程复用；身份必须与读取时同一代。
				run, err := reader.Admit(ctx)
				if err != nil {
					// 发送前取消优先映射成框架统一的取消码：健康探测可能把 context 取消包装成
					// 自己的错误，但此时请求确实还没有发出。
					if cancelErr := replayCancelled(ctx); cancelErr != nil {
						return cli.UnaryResult{}, cancelErr
					}
					return cli.UnaryResult{}, err
				}
				if run.SessionID != result.Source.SessionID || run.Incarnation != result.Source.SourceEpoch {
					return cli.UnaryResult{}, replaySessionChangedError(run, result.Source)
				}
				if err := replayCancelled(ctx); err != nil {
					return cli.UnaryResult{}, err
				}
				replayer, err := resolveReplayComposer(deps, run.Port)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				// 7. POST 之后不再检查取消：此时请求可能已经生效，取消不能伪装成“未发送”。
				replayed, replayErr := replayer.Replay(ctx, composer.Request{
					Method:  request.method,
					URL:     request.url,
					Headers: request.headers,
					Body:    request.body,
					Wait:    !noWait,
				})
				if replayErr != nil {
					return cli.UnaryResult{}, mapComposerFailure(run.SessionID, trafficID, replayErr)
				}
				data, projectionLimited, err := buildReplayData(trafficID, result.Source, request, replayed,
					selection, noWait, deps.Limits.withDefaults().ReplayItemBytes)
				if err != nil {
					return cli.UnaryResult{}, err
				}
				return cli.UnaryResult{
					Data:     data,
					Text:     renderReplayText(data),
					Warnings: replayWarnings(replayed, noWait, projectionLimited),
				}, nil
			}}
		},
	}
}

// replaySelectRequiresWaitError 构造 `--no-wait` + `--select` 的 usage 错误。
func replaySelectRequiresWaitError() error {
	return protocol.NewError(protocol.CategoryUsage, CodeReplaySelectRequiresWait,
		"Replay --select requires the default wait mode", protocol.Object{"option": "--select"}).
		WithHints(protocol.Hint{
			Code:    CodeReplaySelectRequiresWait,
			Kind:    protocol.HintRecovery,
			Message: "Remove --no-wait to project the replay response, or remove --select for a dispatch acknowledgement.",
		})
}

// resolveReplayReader 组装一次 replay 的源层入口。
func resolveReplayReader(ctx context.Context, deps Deps) (Reader, error) {
	reader, err := deps.Resolve(ctx)
	if err != nil {
		return nil, err
	}
	if reader == nil {
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Traffic replay reader is not available", nil)
	}
	return reader, nil
}

// resolveReplayComposer 为本次准入的端口构造 Composer 端口。
func resolveReplayComposer(deps Deps, port int) (Composer, error) {
	if port <= 0 {
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Running Session has no control port for replay", nil)
	}
	if deps.Composer == nil {
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Traffic replay Composer is not configured", nil)
	}
	replayer, err := deps.Composer(port)
	if err != nil {
		return nil, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Whistle Composer client could not be initialized", nil)
	}
	if replayer == nil {
		return nil, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
			"Whistle Composer client is not available", nil)
	}
	return replayer, nil
}

// replayCancelled 只在 POST 之前检查取消。
//
// 返回的 code 是框架统一的 CLI_COMMAND_CANCELLED；POST 之后的取消由适配器映射成
// REPLAY_EFFECT_UNKNOWN，两者不能混用。
func replayCancelled(ctx context.Context) error {
	if ctx.Err() == nil {
		return nil
	}
	return protocol.Wrap(ctx.Err(), protocol.CategoryOperational, protocol.CodeCancelled,
		"Traffic replay was cancelled before it was dispatched", nil)
}

// replaySessionChangedError 构造“读取与发送不是同一代实例”的错误。
func replaySessionChangedError(run source.Run, observed source.Source) error {
	return protocol.NewError(protocol.CategoryOperational, source.CodeSessionChanged,
		"Session was restarted while the replay was being prepared",
		protocol.Object{"sessionId": run.SessionID, "sourceEpoch": observed.SourceEpoch})
}

// mapComposerFailure 把 Composer 适配器失败映射成命令错误。
//
// 适配器限制与本地请求错误有明确原因；其余失败都发生在 POST 之后，只能按 effect-unknown 返回：
// 不能声称请求未发送，也不能自动重试。
func mapComposerFailure(sessionID, trafficID string, err error) error {
	var failure *composer.Error
	if !errors.As(err, &failure) {
		return protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Whistle Composer replay failed", nil)
	}
	details := protocol.Object{
		"sessionId":       sessionID,
		"sourceTrafficId": trafficID,
		"reason":          string(failure.Reason()),
		"path":            failure.Path(),
	}
	switch failure.Reason() {
	case composer.ReasonAdapterLimitExceeded:
		return protocol.Wrap(err, protocol.CategoryOperational, CodeAdapterLimitExceeded,
			"Whistle Composer response exceeded adapter limits", details)
	case composer.ReasonConfigurationInvalid, composer.ReasonRequestInvalid:
		// 这些原因只应在 POST 之前产生；走到这里说明应用层校验与适配器不一致，是内部错误。
		return protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Replay adapter rejected a request that passed application validation", details)
	default:
		details["recoveryRequired"] = true
		return protocol.Wrap(err, protocol.CategoryOperational, CodeReplayEffectUnknown,
			"Replay dispatch result could not be verified; the request effect is unknown", details).
			WithHints(protocol.Hint{
				Code:    CodeReplayEffectUnknown,
				Kind:    protocol.HintDiagnostic,
				Message: "Verify the request effect on the target before retrying; w2x does not retry automatically.",
			})
	}
}

// reconstructedRequest 是从 capture 重建出的请求事实。
type reconstructedRequest struct {
	method  string
	url     string
	headers string
	body    composer.Body
}

// replayReasons 是完整性拒绝原因的闭合集合（进入 details.reason）。
const (
	replayReasonMethod                = "method"
	replayReasonURL                   = "url"
	replayReasonHeaders               = "request.headers"
	replayReasonContentEncoded        = "request-content-encoded"
	replayReasonBody                  = "request.body"
	replayReasonMethodBodyUnsupported = "composer-method-body-unsupported"
)

// reconstructReplayRequest 在发送前校验并重建一次请求。
//
// 校验顺序固定：method → url → 请求 headers → Content-Encoding → body → method/body 组合。
// 每个失败都返回 TRAFFIC_SOURCE_INCOMPLETE + details.reason，绝不调用 Composer。所有长度一致性
// 检查都基于规范化后的 capture 事实，不从元信息或历史长度猜测正文。
func reconstructReplayRequest(item capture.Capture) (reconstructedRequest, error) {
	fail := func(reason string) (reconstructedRequest, error) {
		return reconstructedRequest{}, protocol.NewError(protocol.CategoryOperational,
			source.CodeSourceIncomplete, "Replay source request is incomplete",
			protocol.Object{"trafficId": item.TrafficID, "reason": reason})
	}
	if item.Method == nil || !httpMethodToken.MatchString(*item.Method) ||
		len(*item.Method) > capture.DefaultLimits().Metadata.ShortStringBytes {
		return fail(replayReasonMethod)
	}
	method := *item.Method
	if item.URL == nil {
		return fail(replayReasonURL)
	}
	requestURL := *item.URL
	if !replayableURL(requestURL) {
		return fail(replayReasonURL)
	}
	headers, encoded, ok := reconstructReplayHeaders(item.Request)
	if !ok {
		return fail(replayReasonHeaders)
	}
	if encoded {
		// Whistle 记录请求体前会先解压；缓存里没有线上原始压缩字节（契约 §4），重放必然改变
		// 请求内容，因此这里硬拒绝而不是“尽量接近”。
		return fail(replayReasonContentEncoded)
	}
	body, ok := reconstructReplayBody(item.Request.Body)
	if !ok {
		return fail(replayReasonBody)
	}
	if body.State == composer.BodyBytes && len(body.Bytes) > 0 && methodBodyUnsupported(method) {
		// Composer 对 GET/HEAD/OPTIONS/CONNECT 丢弃 payload；POST 前拒绝才能避免“看起来重放成功
		// 但上游没收到正文”。
		return fail(replayReasonMethodBodyUnsupported)
	}
	return reconstructedRequest{method: method, url: requestURL, headers: headers, body: body}, nil
}

// replayableURL 只接受带 host 的 http/https 绝对 URL。
func replayableURL(value string) bool {
	parsed, err := url.Parse(value)
	if err != nil {
		return false
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return false
	}
	return parsed.Host != ""
}

// reconstructReplayHeaders 把 capture 请求头拼成字符串。
//
// headers 必须完整可用且未截断；任一 value 含 CR/LF 或 name 不是 token 都拒绝，避免重放请求被
// header 注入改写成另一条请求。返回 encoded 表示原请求带 Content-Encoding。
func reconstructReplayHeaders(message capture.Message) (headers string, encoded bool, ok bool) {
	block := message.Headers
	if block.State != capture.HeaderAvailable || block.Truncated {
		return "", false, false
	}
	lines := make([]string, 0, len(block.Entries))
	for _, entry := range block.Entries {
		if !headerNameToken.MatchString(entry.Name) || !headerNameToken.MatchString(entry.OriginalName) {
			return "", false, false
		}
		if strings.ContainsAny(entry.Value, "\r\n") {
			return "", false, false
		}
		if strings.EqualFold(entry.Name, "content-encoding") {
			encoded = true
		}
		lines = append(lines, entry.OriginalName+": "+entry.Value)
	}
	return strings.Join(lines, "\r\n"), encoded, true
}

// headerNameToken 与 Composer 适配器使用同一套 token 规则。
var headerNameToken = regexp.MustCompile(`^[!#$%&'*+\-.^_` + "`" + `|~0-9A-Za-z]+$`)

// reconstructReplayBody 校验三种可重放正文状态。
//
// available 必须长度自洽并按原字节发送；empty 必须是零长度且 totalBytes==0（显式空正文）；
// absent 必须没有任何 payload/size 声明。其余状态与任何“声明长度与内容矛盾”都拒绝。
func reconstructReplayBody(body capture.Body) (composer.Body, bool) {
	switch body.State {
	case capture.BodyAvailable:
		if body.Payload == nil || body.TotalBytes == nil {
			return composer.Body{}, false
		}
		if len(body.Payload.Bytes) != body.StoredBytes || body.StoredBytes != *body.TotalBytes {
			return composer.Body{}, false
		}
		bytes := make([]byte, len(body.Payload.Bytes))
		copy(bytes, body.Payload.Bytes)
		return composer.Body{State: composer.BodyBytes, Bytes: bytes}, true
	case capture.BodyEmpty:
		if body.Payload == nil || len(body.Payload.Bytes) != 0 || body.StoredBytes != 0 ||
			body.TotalBytes == nil || *body.TotalBytes != 0 {
			return composer.Body{}, false
		}
		return composer.Body{State: composer.BodyBytes, Bytes: []byte{}}, true
	case capture.BodyAbsent:
		if body.Payload != nil || body.StoredBytes != 0 || body.TotalBytes != nil {
			return composer.Body{}, false
		}
		return composer.Body{State: composer.BodyAbsent}, true
	default:
		return composer.Body{}, false
	}
}

// methodBodyUnsupported 表示 Composer 会丢弃 payload 的 HTTP 方法。
func methodBodyUnsupported(method string) bool {
	switch strings.ToUpper(method) {
	case "GET", "HEAD", "OPTIONS", "CONNECT":
		return true
	default:
		return false
	}
}

// replayRequestFacts 是重建后请求的公开事实。
type replayRequestFacts struct {
	Method string `json:"method"`
	URL    string `json:"url"`
}

// replayData 是 `traffic replay` 的 data 形状。
//
// mode 与 dispatched 明确区分“已经发出”和“等到了回包”；no-wait 不输出 request/status/response，
// 因为那些事实并不存在。Response 是可选投影：单 item 超预算时只省略它，不改写已经发生的效果。
type replayData struct {
	Mode            string              `json:"mode"`
	Dispatched      bool                `json:"dispatched"`
	SourceTrafficID string              `json:"sourceTrafficId"`
	Source          source.Source       `json:"source"`
	Request         *replayRequestFacts `json:"request,omitempty"`
	StatusCode      *int                `json:"statusCode,omitempty"`
	Response        *projection.Message `json:"response,omitempty"`
}

// buildReplayData 组装 replay 输出并按单 item 预算降级。
//
// 返回的 projectionLimited 为 true 时，调用方必须聚合 TRAFFIC_PROJECTION_TRUNCATED warning；
// 命令仍成功，因为“响应太大装不下”是输出预算事实，不是重放失败。
func buildReplayData(
	trafficID string,
	reference source.Source,
	request reconstructedRequest,
	replayed composer.Result,
	selection []projection.Field,
	noWait bool,
	itemBytes int,
) (replayData, bool, error) {
	data := replayData{
		Mode:            "wait",
		Dispatched:      true,
		SourceTrafficID: trafficID,
		Source:          reference,
	}
	if noWait {
		data.Mode = "no-wait"
		return boundReplayData(data, itemBytes)
	}
	data.Request = &replayRequestFacts{Method: request.method, URL: request.url}
	statusCode := replayed.StatusCode
	data.StatusCode = &statusCode
	var message *projection.Message
	if containsProjectionField(selection, projection.FieldResHeaders) {
		headers := projection.ProjectHeaders(replayed.Response)
		message = &projection.Message{Headers: &headers}
	}
	if containsProjectionField(selection, projection.FieldResBody) {
		body := projection.ProjectMessageBody(replayed.Response)
		if message == nil {
			message = &projection.Message{}
		}
		message.Body = &body
	}
	data.Response = message
	return boundReplayData(data, itemBytes)
}

// boundReplayData 在单 item 预算内返回 replay data。
//
// 只省略可选的 response；mode/dispatched/source/request/statusCode 是“已经发出并等到回包”的
// 事实，不能因为投影过大被删掉，更不能把成功重放改写成失败。
func boundReplayData(data replayData, itemBytes int) (replayData, bool, error) {
	encoded, err := protocol.MarshalValue(data)
	if err != nil {
		return replayData{}, false, protocol.Wrap(err, protocol.CategoryInternal, protocol.CodeInternal,
			"Replay result could not be measured", nil)
	}
	if itemBytes <= 0 || len(encoded) <= itemBytes || data.Response == nil {
		return data, false, nil
	}
	data.Response = nil
	return data, true, nil
}

// containsProjectionField 判断已选投影是否包含某字段。
func containsProjectionField(fields []projection.Field, want projection.Field) bool {
	for _, field := range fields {
		if field == want {
			return true
		}
	}
	return false
}

// replayWarnings 汇总一次 wait 重放的响应侧截断事实。
//
// 2 MiB 提前回包与 3 MiB 正文上限都体现为 body.state=truncated；这里不把截断改写成失败。
// no-wait 没有响应事实，因此不产生响应 warning。
func replayWarnings(replayed composer.Result, noWait, projectionLimited bool) []protocol.Warning {
	if noWait {
		return nil
	}
	warnings := make([]protocol.Warning, 0, 3)
	if replayed.Response.Headers.Truncated || replayed.Response.Trailers.Truncated {
		warnings = append(warnings, protocol.Warning{
			Code:    trafficwarnings.CodeHeadersTruncated,
			Message: "Replay response header blocks were truncated.",
			Details: protocol.Object{
				"countScope":            replayCountScope,
				"requestAffectedCount":  0,
				"responseAffectedCount": 1,
			},
		})
	}
	if replayed.Response.Body.State == capture.BodyTruncated {
		warnings = append(warnings, protocol.Warning{
			Code:    trafficwarnings.CodeBodyTruncated,
			Message: "Replay response body was truncated.",
			Details: protocol.Object{
				"countScope":            replayCountScope,
				"requestAffectedCount":  0,
				"responseAffectedCount": 1,
			},
		})
	}
	if projectionLimited {
		warnings = append(warnings, protocol.Warning{
			Code:    trafficwarnings.CodeProjectionTruncated,
			Message: "Replay response projection exceeded the item limit and was reduced.",
			Details: protocol.Object{"countScope": replayCountScope, "affectedCount": 1},
		})
	}
	return warnings
}

// renderReplayText 渲染 replay 的 text 输出。
//
// 头部顺序固定：先说明是否等到回包，再给源身份、重建请求与状态，最后是 response 投影块。
func renderReplayText(data replayData) string {
	lines := []string{
		"Replay: " + data.Mode,
		"Dispatched: true",
		"Source traffic: " + data.SourceTrafficID,
		"Source: " + data.Source.Kind + " " + data.Source.SessionID + " " + data.Source.SourceEpoch,
	}
	if data.Mode == "wait" {
		if data.Request != nil {
			lines = append(lines, "Request: "+data.Request.Method+" "+data.Request.URL)
		}
		if data.StatusCode != nil {
			lines = append(lines, "Status: "+strconv.Itoa(*data.StatusCode))
		}
		if data.Response != nil {
			lines = append(lines, traffictext.Selected(projection.Selected{Response: data.Response})...)
		}
	}
	return strings.Join(lines, "\n")
}
