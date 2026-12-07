package wait

import (
	"context"
	"math"
	"strings"
	"time"

	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/observe"
	"w2x/internal/traffic/whistlesource"
	"w2x/internal/whistle/getdata"
)

// livenessStatus 是轻量刷新里每项 status 的取值。
//
// `-0` 表示“请求侧删掉 headers/base64、响应侧完整保留”（契约 §4）：观察只需要“还在不在”“有没有
// endTime”，不需要请求正文；伪造正文长度或省略响应侧都会让 endTime 判断失去依据。
const livenessStatus = "-0"

// buildRequest 把状态机的一次读取语义翻译成 get-data 请求。
//
// 语义映射（traffic-observe.md §3）：
//   - discovery：`count` + `startTime=<cursor>`（空游标映射成初始哨兵 `0`），CheckAnchor 时用组合
//     请求在同一响应里核对锚点存在性（契约 §15.1）；
//   - refresh / anchor-probe：`ids` + `status=-0` 的轻量刷新，只用来判存活/终态提示（R31 的锚点
//     存在性核对用同一请求形状，只是语义不同）；
//   - verify/full/body-retry：`ids` 且不带 status 的完整读取（status 会删掉 url 与 headers）。
func buildRequest(read observe.Read) (getdata.Request, error) {
	switch read.Kind {
	case observe.ReadDiscovery:
		cursor := read.Cursor
		if cursor == "" {
			cursor = getdata.InitialCursor
		}
		var pushed *getdata.Filter
		if read.URL != "" {
			pushed = &getdata.Filter{URL: read.URL}
		}
		if read.CheckAnchor {
			// 锚点就是这一页的 cursor（DESIGN §5.5）：存在性只能由响应里的 data.composerTime 判断。
			return getdata.NewAnchoredDiscoverRequest(cursor, read.Count, pushed, cursor)
		}
		return getdata.NewDiscoverRequest(cursor, read.Count, pushed)
	case observe.ReadRefresh, observe.ReadAnchorProbe:
		statuses := make([]string, len(read.IDs))
		for i := range statuses {
			statuses[i] = livenessStatus
		}
		return getdata.NewRefreshRequest(read.IDs, statuses)
	default:
		return getdata.NewRefreshRequest(read.IDs, nil)
	}
}

// execute 按顺序执行本轮读取，并把响应翻译成状态机结果。
//
// 任一请求失败都丢弃整轮结果：状态机只按 Plan 的语义解释结果，把半轮结果交上去会让“这一页读到哪些
// 记录”变成猜测。失败按传输/取消/稳定失败三分类返回，由调用方决定是否重试。
func (o *Observation) execute(ctx context.Context, requests []observe.Read) ([]observe.ReadResult, observe.RoundStats, *readFailure) {
	stats := observe.RoundStats{}
	results := make([]observe.ReadResult, 0, len(requests))
	var decode time.Duration
	defer func() {
		// 计数只在这里累加一次：失败的尝试也是真实发出的请求与读到的字节，不能让统计比实际少。
		o.addPolls(stats)
		o.addDecode(decode)
	}()
	for _, read := range requests {
		if err := ctx.Err(); err != nil {
			return nil, stats, cancelledFailure(err)
		}
		// 发现页的 count 由本层决定：状态机只说“要读一页”，页大小是 get-data 请求形状的一部分。
		// 用估算值而不是 Plan 里的配置值，才能做到一次 wait 内第二页起不再从配置页大小重新缩。
		if read.Kind == observe.ReadDiscovery {
			read.Count = o.discoveryCount
		}
		request, buildErr := buildRequest(read)
		if buildErr != nil {
			// 构造失败说明本层把状态机的语义翻译错了（参数已校验过），按稳定内部失败结束。
			return nil, stats, failureOf(internalError("Traffic observation read request is invalid", buildErr))
		}
		stats.Polls++
		response, doErr := o.client.Do(ctx, request)
		if doErr != nil {
			return nil, stats, classifyGetDataFailure(doErr)
		}
		stats.ReadBytes += int64(response.BodyBytes)
		if read.Kind == observe.ReadDiscovery {
			// 按这一页实测的每条字节数估算下一页：正文变大时页变小、变小时页涨回上界。估算里不含
			// 适配器减半丢弃的尝试，所以只见成功页的字节量；偏小时由减半重试兜底。
			o.discoveryCount = getdata.NextDiscoveryCount(getdata.DiscoveryCountInput{
				PreviousCount: read.Count,
				MaxCount:      o.discoveryMaxCount,
				Response:      response,
			})
		}
		if read.Kind == observe.ReadDiscovery && read.URL != "" {
			stats.PushedDown = true
		}
		if serverErr := o.checkServer(response); serverErr != nil {
			return nil, stats, failureOf(serverErr)
		}
		result, used, translateErr := o.translate(read, response)
		decode += used
		if translateErr != nil {
			return nil, stats, translateErr
		}
		results = append(results, result)
	}
	return results, stats, nil
}

// translate 把一次响应翻译成状态机结果，并返回规范化耗时。
//
// 记录按 whistlesource → capture.Normalize 的同一路径规范化（与 search/detail 共用）：规范化失败的
// 记录不放进 Records，状态机按“这一条不可用”处理，不猜它是否匹配。
func (o *Observation) translate(read observe.Read, response *getdata.Response) (observe.ReadResult, time.Duration, *readFailure) {
	result := observe.ReadResult{Request: read}
	var decode time.Duration
	switch read.Kind {
	case observe.ReadDiscovery:
		result.NewIDs = append([]string(nil), response.NewIDs...)
		// 实际页大小可能小于请求值（适配器因响应过大减半过）：状态机按它判断“本页是否满页”。
		result.PageSize = response.PageSize
		if response.LastID != nil {
			result.LastID = *response.LastID
		}
		if read.CheckAnchor {
			// Anchor 为 nil 说明适配器没有返回核对结果；只有显式 Present 才能证明锚点仍在。
			result.AnchorPresent = response.Anchor != nil && response.Anchor.Present
			// composerTime 的 endTime 是锚点自身的最新终态事实（契约 §15.1、§15.5），R31 用它判断
			// 锚点的消失能不能由老化解释。
			if result.AnchorPresent && response.Anchor.Time != nil {
				facts := &observe.AnchorTime{}
				if ended := response.Anchor.Time.EndTime; ended != nil {
					endedAt := time.UnixMilli(*ended).UTC()
					facts.EndedAt = &endedAt
				}
				result.AnchorTime = facts
			}
		}
		records, used := o.normalizeRecords(response.Records)
		decode += used
		result.Records = records
	case observe.ReadRefresh, observe.ReadAnchorProbe:
		// 锚点核对同样用“记录还在不在”回答存在性（契约 §15.5：ids 刷新即保留缓存的直接证据）。
		result.Liveness = make([]observe.Liveness, 0, len(read.IDs))
		for _, id := range read.IDs {
			record, ok := response.Records[id]
			result.Liveness = append(result.Liveness, observe.Liveness{
				ID:      id,
				Present: ok,
				// 终态提示只是“值得做一次完整读取”的线索，保守：只有能证明是数字时间才算。
				Ended: ok && recordLooksEnded(record),
			})
		}
	default:
		records, used := o.normalizeRecords(response.Records)
		decode += used
		result.Records = records
	}
	return result, decode, nil
}

// normalizeRecords 把每条记录规范化，并统计解码耗时。
//
// 单条失败只跳过该条（与 search 同口径）：一条坏记录不能挡住整页可用流量，也不能被伪装成“这条不在
// 缓存里”——状态机会把缺失记录按相对角色处理。
func (o *Observation) normalizeRecords(records map[string]getdata.Record) (map[string]observe.RecordResult, time.Duration) {
	if len(records) == 0 {
		return nil, 0
	}
	normalized := make(map[string]observe.RecordResult, len(records))
	var decode time.Duration
	for id, record := range records {
		started := o.deps.Clock.Now()
		src := whistlesource.FromRecord(record)
		parsed, err := capture.Normalize(src, o.deps.CaptureLimits)
		decode += o.deps.Clock.Now().Sub(started)
		if err != nil {
			continue
		}
		sse, discarded := recordFlags(record)
		normalized[id] = observe.RecordResult{
			Capture:       parsed,
			Sse:           sse,
			BodyDiscarded: discarded,
		}
	}
	return normalized, decode
}

// recordLooksEnded 判断轻量刷新的记录是否已经出现可用的 endTime。
//
// 契约 §5/§15.4：`endTime` 是上游毫秒数字。这里保守处理——只有数字（有限且非负）才算终态提示，
// 缺失、null、字符串与非法值都当“还没结束”，让状态机继续按候选跟踪；真正的结论仍由完整读取给出。
func recordLooksEnded(record getdata.Record) bool {
	number, ok := record.EndTime.Number()
	if !ok {
		return false
	}
	return !math.IsNaN(number) && !math.IsInf(number, 0) && number > 0
}

// recordFlags 取两条“不再等正文”的事实。
//
// Sse：契约 §15.10 的 `isSse` 事实在适配器里没有单独字段，`content-type: text/event-stream` 是它的
// 可观测等价物；SSE 正文只在 frames 里，R30 的正文重读永远等不到。
// BodyDiscarded：`res.body:false` 表示 Whistle 已整段丢弃正文，同样不会再出现。
func recordFlags(record getdata.Record) (sse bool, bodyDiscarded bool) {
	if record.Res == nil {
		return false, false
	}
	return isEventStream(record.Res.Headers), record.Res.Body.State() == getdata.BodyDropped
}

// isEventStream 判断响应头里是否声明了 SSE。
func isEventStream(headers getdata.HeaderBlock) bool {
	if !headers.Present {
		return false
	}
	for _, field := range headers.Fields {
		if !strings.EqualFold(field.Name, "content-type") {
			continue
		}
		for _, value := range field.Values {
			if strings.Contains(strings.ToLower(value), "text/event-stream") {
				return true
			}
		}
	}
	return false
}
