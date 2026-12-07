package source

import (
	"context"
	"time"

	"w2x/internal/session"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/filter"
	"w2x/internal/traffic/whistlesource"
	"w2x/internal/whistle/getdata"
)

// StopReason 是扫描结束原因的闭合集合。
//
// 它只描述“为什么停”，不描述覆盖是否完整：覆盖由 Coverage 表达。命令层可以用它区分
// “读到缓存末尾”（正常全量）与“触顶提前停止”（结果只是最旧的一段）。
type StopReason string

const (
	// StopEndBoundary 表示读到了扫描开始时固定的 endId，或缓存当时为空。
	StopEndBoundary StopReason = "end-boundary"
	// StopScannedTail 表示下推扫描时本页未满：Whistle 已在这次请求内扫到当时缓存末尾。
	StopScannedTail StopReason = "scanned-tail"
	// StopPageBudget 表示触到发现预算提前停止，缓存尾段没有被读取。
	//
	// 预算按已扫描记录条数计，但“预算用尽、尾段没读到”的语义与对外字段不变，因此保留这个原因值。
	StopPageBudget StopReason = "page-budget"
)

// ScanOptions 是一次扫描的输入。
type ScanOptions struct {
	// Pushdown 是 `filter.Filter.Pushdown()` 的结果：Applied 为真时把 URL 必要条件交给 Whistle，
	// 减少需要传输的正文。它只是必要条件，调用方仍必须对每条候选完整求值。
	Pushdown filter.Pushdown
	// Visit 收到每条规范化后的 capture，调用方在这里求值过滤并维护自己的 top-N。
	//
	// 返回错误会立即停止扫描并把该错误原样返回：本包不吞掉调用方的失败，也不在失败后继续读。
	Visit func(capture.Capture) error
}

// ScanResult 是一次扫描的统计事实（供 search summary 使用，R25）。
type ScanResult struct {
	// Source 是本次读取的源引用。
	Source Source
	// Pages 是实际读取的发现页数（不含 endId 探针与 cursor 存在性探针）。
	Pages int
	// ReadBytes 是从 Whistle 读到的 JSON 实体字节数（含探针响应），不是线上流量体积。
	ReadBytes int64
	// Evaluated 是实际交给回调的条数；下推时小于缓存条数。
	Evaluated int
	// Skipped 是规范化失败而被跳过的条数：这些记录存在但不足以构成可用 capture。
	Skipped int
	// PushedDown 表示本次是否把 URL 条件下推给了 Whistle。
	PushedDown bool
	// StopReason 是扫描停止原因。
	StopReason StopReason
}

// Scan 从缓存最旧处向新扫描，逐条把规范化结果交给回调。
//
// 边界规则（契约 §1、§3、§11）：
//   - 不下推：先用 `count=0` 取当时的 endId，读到它就停；边界落在页中间时同样立即停止，页里
//     boundary 之后、扫描期间新增的记录不会被求值，也不会继续翻页；
//   - 下推：本页命中数少于页大小、或 lastId 缺失就停，因为 Whistle 在一次请求里已经扫到当时末尾；
//   - 记录数上限 3 × reqCacheSize + 余量（余量 = PageBudgetMargin × PageSize 条）：Whistle 在 3 倍
//     上限时强制截断到 2 倍，正常扫描不会触顶；预算按记录数而不是页数计，所以估算把每页 count 压小
//     不会造成误截断。触顶说明发生了异常，此时停止并在 coverage 里记 `scan-page-budget`，不返回
//     半页伪造的“扫描完成”；
//   - cursor 被清理：Whistle 不报错，而是静默从保留窗口开头继续。这个续读方式本身不会重复（保留窗口
//     起点晚于锚点），但中间一段记录已被淘汰。为了不静默跳过，每页之后用 composerTime 存在性探针
//     确认刚用过的 cursor 仍在缓存，缺失则记 `cursor-missing-during-scan` 并继续按同一 cursor 链续读。
//
// 取消与超时通过 ctx 传到 get-data 适配器：HTTP 响应体会在返回前关闭，本包不另起 goroutine，因此
// 返回后不会残留读取者。
func (r *Reader) Scan(ctx context.Context, options ScanOptions) (ScanResult, error) {
	if options.Visit == nil {
		return ScanResult{}, internalError("Traffic scan requires a visitor")
	}
	run, err := r.Admit(ctx)
	if err != nil {
		return ScanResult{}, err
	}
	client, err := r.client(run)
	if err != nil {
		return ScanResult{}, err
	}

	result := ScanResult{PushedDown: options.Pushdown.Applied}
	started := r.now()
	// pushed 为 nil 表示不下推；下推时即使 URL 为空也按“下推模式”的停止规则处理，避免把
	// “命中数少于页大小”误当成“还有下一页”。
	var pushed *getdata.Filter
	if options.Pushdown.Applied {
		pushed = &getdata.Filter{URL: options.Pushdown.URL}
	}

	// 固定本次扫描的尾边界。不下推时才需要：下推扫描由 Whistle 的“本页是否扫到末尾”自行界定。
	var boundary string
	hasBoundary := false
	if pushed == nil {
		probe, probeErr := client.Do(ctx, getdata.NewEndProbeRequest())
		if probeErr != nil {
			return ScanResult{}, GetDataFailure(probeErr)
		}
		result.ReadBytes += int64(probe.BodyBytes)
		if probe.EndID != nil {
			boundary = *probe.EndID
			hasBoundary = true
		}
		if !hasBoundary {
			// 空缓存：没有边界也没有记录，直接按“读到边界”结束。
			result.StopReason = StopEndBoundary
			return r.finishScan(run, started, result, coverageInput{})
		}
	}

	coverage := coverageInput{}
	cursor := getdata.InitialCursor
	// count 是下一页发现请求的页大小：第一页用配置页大小，之后按上一页实测的每条字节数估算。
	// 不减半重试的状态必须由调用方持有，否则每一页都会从配置值重新缩一遍，白白多读几倍字节。
	count := r.deps.Limits.PageSize
	// scanned 是累计交给本层的发现记录条数（按 newIds 计，含规范化失败的记录）：预算按记录数而不是
	// 页数计，否则估算把页压小以后，正常扫描会因为“页更多”被误判成截断。
	scanned := 0
	budget := r.recordBudget(run.ReqCacheSize)
	for {
		if scanned >= budget {
			coverage.budgetHit = true
			result.StopReason = StopPageBudget
			break
		}
		// 每页之前确认续读锚点仍在缓存：Whistle 对被淘汰的 cursor 不报错，而是静默从保留窗口开头继续。
		// 先探针再翻页，缺口归因给“这一页开始时锚点已经没了”，不会把原因算到下一页头上。
		if cursor != getdata.InitialCursor {
			missing, probeErr := r.cursorEvicted(ctx, client, cursor, &result)
			if probeErr != nil {
				return ScanResult{}, probeErr
			}
			if missing {
				coverage.cursorMissing = true
			}
		}
		request, requestErr := getdata.NewDiscoverRequest(cursor, count, pushed)
		if requestErr != nil {
			return ScanResult{}, GetDataFailure(requestErr)
		}
		requested := request.Count()
		page, pageErr := client.Do(ctx, request)
		if pageErr != nil {
			return ScanResult{}, GetDataFailure(pageErr)
		}
		result.Pages++
		result.ReadBytes += int64(page.BodyBytes)
		// 这一页占用的预算按 newIds 计：页大小是请求的上限而不是承诺，实际只会更小。
		scanned += len(page.NewIDs)
		// 用这一页的实测大小估算下一页的 count：适配器的减半重试只在一次 Do 里有效，估算偏小时它仍是
		// 兜底；估算偏大时下一轮不会再从配置页大小重新缩一遍。空页沿用当前 count（没有样本）。
		count = getdata.NextDiscoveryCount(getdata.DiscoveryCountInput{
			PreviousCount: requested,
			MaxCount:      r.deps.Limits.PageSize,
			Response:      page,
		})
		// 记录按 Whistle 的观察顺序（从旧到新）回调：调用方据此维护稳定 top-N。
		boundaryReached := false
		for _, id := range page.NewIDs {
			// 边界可能落在页中间：Whistle 不知道 w2x 固定的 endId，页里 boundary 之后可能已经有
			// 扫描期间新进来的记录。读到 boundary（含）就必须立即停止，不再求值后续记录，也不再
			// 翻页，否则 scannedCount 会把“扫描开始后新增”的记录算进本次结果
			// （traffic-source.md §3.1）。即使 boundary 这条记录不可用，读到它也算到达边界。
			atBoundary := pushed == nil && id == boundary
			record, ok := page.Records[id]
			if !ok {
				// 适配器保证 newIds 里的每条都有记录；这里跳过只可能是形状漂移，不能凭空造一条。
				result.Skipped++
				if atBoundary {
					boundaryReached = true
					break
				}
				continue
			}
			normalized, normalizeErr := capture.Normalize(whistlesource.FromRecord(record), r.deps.Limits.Capture)
			if normalizeErr != nil {
				// 单条记录不足以构成 capture：跳过并计数，不让一条坏记录挡住整页可用流量。
				result.Skipped++
				if atBoundary {
					boundaryReached = true
					break
				}
				continue
			}
			result.Evaluated++
			if visitErr := options.Visit(normalized); visitErr != nil {
				return ScanResult{}, visitErr
			}
			if atBoundary {
				boundaryReached = true
				break
			}
		}
		if boundaryReached {
			result.StopReason = StopEndBoundary
			break
		}
		if pushed != nil {
			if len(page.NewIDs) < page.PageSize || page.LastID == nil {
				result.StopReason = StopScannedTail
				break
			}
		} else {
			if page.LastID == nil || *page.LastID == boundary {
				result.StopReason = StopEndBoundary
				break
			}
		}
		next, advanced, cursorErr := getdata.NextDiscoveryCursor(getdata.DiscoveryCursorInput{
			CurrentCursor: cursor,
			// 传这一页实际请求的 count：NextDiscoveryCursor 用它确认 Response.PageSize 没有超出
			// 请求范围（PageSize ≤ RequestedCount）。用配置值看不出“这一页是否按估算缩小过”。
			RequestedCount: requested,
			Filtered:       pushed != nil,
			Response:       page,
		})
		if cursorErr != nil {
			return ScanResult{}, GetDataFailure(cursorErr)
		}
		if !advanced {
			// 没有可推进的锚点：继续读同一个 cursor 只会重复同一段。
			result.StopReason = StopEndBoundary
			break
		}
		cursor = next
	}
	return r.finishScan(run, started, result, coverage)
}

// finishScan 复核源没有换代并补齐 source DTO。
//
// 复核必须在返回结果之前：扫描期间 Session 可能被 stop/start，把两代实例的记录拼进同一个结果会让
// Agent 得到一段无法追溯到任何单一实例的历史。
func (r *Reader) finishScan(run Run, started time.Time, result ScanResult, coverage coverageInput) (ScanResult, error) {
	if err := r.ensureSameRun(run); err != nil {
		return ScanResult{}, err
	}
	result.Source = buildSource(run, session.FormatTimestamp(started),
		session.FormatTimestamp(r.now()), buildCoverage(coverage))
	return result, nil
}

// cursorEvicted 用 composerTime 存在性探针判断刚用过的 cursor 是否仍在缓存里。
//
// 契约 §11：`composerReqId` 命中时返回 composerTime，被淘汰时该字段缺失。存在性探针的代价是每页
// 一个小请求；这比“静默接受一段已知可能不连续的扫描”便宜得多。探针本身失败就整体失败：此时无法
// 证明连续性，也不该把失败伪装成“没有缺口”。
func (r *Reader) cursorEvicted(ctx context.Context, client GetData, cursor string, result *ScanResult) (bool, error) {
	request, err := getdata.NewComposerTimeRequest(cursor)
	if err != nil {
		return false, GetDataFailure(err)
	}
	probe, probeErr := client.Do(ctx, request)
	if probeErr != nil {
		return false, GetDataFailure(probeErr)
	}
	result.ReadBytes += int64(probe.BodyBytes)
	return probe.ComposerTime == nil, nil
}

// recordBudget 返回本次扫描允许读取的发现记录条数上限。
//
// Whistle 在缓存条数达到 3 × reqCacheSize 时强制截断到 2 × reqCacheSize（lib/util/data-server.js），
// 因此 3 × reqCacheSize 是正常扫描能读到的记录数上界；余量按“配置页大小 × 余量页数”折算成记录数，
// 覆盖扫描期间的并发写入。
//
// 为什么按记录数而不是页数：每页实际 count 由上一页响应估算（getdata.NextDiscoveryCount），正文大时
// 可以远小于配置页大小，按页折算会把“能扫完的缓存”判成截断。按记录数计则与页大小无关。
//
// 上界仍然成立：只有游标真的推进时才会继续翻页，而推进的必要条件是本页至少有一条 newId，所以页数
// 不超过“记录预算 + 1”，上游异常也不会无穷翻页。reqCacheSize 取冻结配置，不写死条数。
func (r *Reader) recordBudget(reqCacheSize int) int {
	size := reqCacheSize
	if size <= 0 {
		size = session.MinRequestCacheSize
	}
	return 3*size + r.deps.Limits.PageBudgetMargin*r.deps.Limits.PageSize
}
