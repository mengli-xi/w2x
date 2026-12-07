//go:build unix && benchmark

package checkpoint4

// 本文件是四个采集正确性场景的编排：search 保真度、缓存清理、wait 不漏不误、detail/replay 抽样。
//
// 每个场景都走同一条路径：构造账本 → 登记到 fixture → 按账本发送 → 用真实 CLI 读回 →
// 比较器逐字段核对。场景函数只负责“发什么、读什么、把哪一组事实交给比较器”，判定口径在
// correctness_compare.go 的纯函数里。

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"
)

// visibilityTimeout 返回等待记录可见的上限。
func (s *correctnessScenarioRun) visibilityTimeout() time.Duration {
	if s.options.Smoke {
		return 10 * time.Second
	}
	return 45 * time.Second
}

// bulkCase 构造一条并入批次的额外形状（慢响应/中断），保持账本桶槽唯一。
func (s *correctnessScenarioRun) bulkCase(batch string, index int, shape correctnessShapeName) (CorrectnessCase, error) {
	return BuildCorrectnessCase(s.runToken, batch, index/100, index%100, shape, nil)
}

// runSearchFidelity 执行 search 完整性与保真度场景。
func (s *correctnessScenarioRun) runSearchFidelity(ctx context.Context) error {
	corpus := BuildCorrectnessCorpus(s.runToken, "corpus")
	if err := s.registerCases(corpus); err != nil {
		return err
	}
	batches := make(map[string][]CorrectnessCase, len(s.options.Concurrency))
	for _, concurrency := range s.options.Concurrency {
		batch := fmt.Sprintf("c%d", concurrency)
		cases := BuildCorrectnessBatch(s.runToken, batch, s.options.Records, correctnessBulkShapes())
		// 每个并发批次再加一条慢响应与一条中途断开：它们只在少量实例上出现，不会支配运行时间。
		slow, err := s.bulkCase(batch, s.options.Records, shapeGetSlow)
		if err != nil {
			return err
		}
		aborted, err := s.bulkCase(batch, s.options.Records+1, shapeGetAborted)
		if err != nil {
			return err
		}
		cases = append(cases, slow, aborted)
		if err := s.registerCases(cases); err != nil {
			return err
		}
		batches[batch] = cases
	}
	// 完整语料逐条发送：慢响应与中途断开在并发 1 下也覆盖得到。
	if failures := s.sendBatch(ctx, corpus, 1); len(failures) > 0 {
		return fmt.Errorf("correctness: corpus send failed: %s", strings.Join(failures, "; "))
	}
	order := make([]string, 0, len(s.options.Concurrency))
	for _, concurrency := range s.options.Concurrency {
		batch := fmt.Sprintf("c%d", concurrency)
		order = append(order, batch)
		failures := s.sendBatch(ctx, batches[batch], concurrency)
		if len(failures) > 0 {
			return fmt.Errorf("correctness: batch %s send failed: %s", batch, strings.Join(failures, "; "))
		}
	}

	s.reconcileTransport("corpus", corpus)
	for _, batch := range order {
		s.reconcileTransport(batch, batches[batch])
	}
	s.reconcileCaseSet(ctx, "corpus", corpus)
	for _, batch := range order {
		s.reconcileCaseSet(ctx, batch, batches[batch])
	}
	return nil
}

// reconcileTransport 核对 fixture 侧收到的请求与账本一致。
func (s *correctnessScenarioRun) reconcileTransport(label string, cases []CorrectnessCase) {
	check := s.addCheck(CorrectnessCheck{Kind: "transport", Label: label})
	check.Notes = append(check.Notes,
		"fixture receipts are the wire truth: method, path, query, ledger headers and body sha256/length")
	for _, item := range cases {
		CompareTransport(s.scenario.ID, item, s.recorder.Receipts(item.ID), check)
	}
}

// reconcileCaseSet 对一组账本执行 per-ID search、detail 与批次 search 对账。
func (s *correctnessScenarioRun) reconcileCaseSet(ctx context.Context, label string, cases []CorrectnessCase) {
	single := s.addCheck(CorrectnessCheck{Kind: "search-single", Label: label})
	single.Notes = append(single.Notes,
		"每个 ID 用唯一 URL 子串过滤，必须恰好 1 条；批次 search 的 matchedCount/returnedCount/truncated 再与账本条数比较")
	detailCheck := s.addCheck(CorrectnessCheck{Kind: "detail", Label: label})
	for _, item := range cases {
		view, err := s.searchByID(ctx, item, s.visibilityTimeout())
		if err != nil {
			single.addDiff(s.observedDiff(CorrectnessDiff{
				Scenario: s.scenario.ID, CaseID: item.ID, Field: "cli.search",
				Expected: "search 成功", Actual: err.Error(), Contract: contractCommand + " §3",
			}))
			continue
		}
		CompareSearchSingle(s.scenario.ID, item, view, s.info.ID, single)
		if len(view.Items) != 1 || view.Items[0].TrafficID == "" {
			continue
		}
		trafficID := view.Items[0].TrafficID
		detailView, detailErr := s.detailByID(ctx, item, trafficID)
		if detailErr != nil {
			detailCheck.addDiff(s.observedDiff(CorrectnessDiff{
				Scenario: s.scenario.ID, CaseID: item.ID, TrafficID: trafficID, Field: "cli.detail",
				Expected: "detail 成功", Actual: detailErr.Error(), Contract: contractCommand + " §4",
			}))
			continue
		}
		CompareDetailCase(s.scenario.ID, item, detailView, detailCheck)
	}
	batch := s.addCheck(CorrectnessCheck{Kind: "search-batch", Label: label})
	view, err := s.runSearch(ctx, correctnessBatchFilter(s.runToken, label), s.options.SearchLimit)
	if err != nil {
		batch.addDiff(s.observedDiff(CorrectnessDiff{
			Scenario: s.scenario.ID, Label: label, Field: "cli.search",
			Expected: "批次 search 成功", Actual: err.Error(), Contract: contractCommand + " §3",
		}))
		return
	}
	CompareSearchBatch(s.scenario.ID, label, cases, view, s.options.SearchLimit, s.info.ID, batch)
}

// runCacheCleanup 执行缓存清理与 coverage 场景。
//
// 测量口径（依据 contracts/whistle-2.10.9-get-data.md §11 与 lib/util/data-server.js:147-202）：
//   - len>=3N 的 6s tick 会强制截断最旧的前缀、保留 2N 条；
//   - 此外只要 len>N，每个 tick 都会删掉 endTime 早于 now-2min 的记录，所以“等最旧的桶清空”
//     这种等法必然跨进老化阶段，保留集每个 tick 都在变；
//   - 因此在“强制截断已发生且计数稳定”之后立刻取一次桶枚举 + 整批 summary，并要求整次测量在
//     最早可能老化时刻（sendStarted+CACHE_TIME）之前结束。窗口时间写进检查说明与报告。
func (s *correctnessScenarioRun) runCacheCleanup(ctx context.Context) error {
	const bucketSize = 100
	cases := BuildCorrectnessBatch(s.runToken, "e", s.options.CleanupRecords, correctnessCleanupShapes())
	if err := s.registerCases(cases); err != nil {
		return err
	}
	sendStarted := time.Now()
	if failures := s.sendBatch(ctx, cases, 8); len(failures) > 0 {
		return fmt.Errorf("correctness: cleanup send failed: %s", strings.Join(failures, "; "))
	}
	sendFinished := time.Now()
	s.reconcileTransport("e", cases)

	// 先证明最新一条可见，再等 Whistle 的清理 tick；否则“最旧的一条不见了”可能只是还没写进去。
	// 不能要求全部 N 条同时可见：Whistle 在 len>=3x reqCacheSize 的 tick 上会强制截断到 2x，
	// 发送期间就可能已经清理过（契约 §11）。
	if _, err := s.searchByID(ctx, cases[len(cases)-1], s.visibilityTimeout()); err != nil {
		return fmt.Errorf("correctness: newest cleanup record was not visible: %w", err)
	}
	settle, err := s.waitForCleanupTruncation(ctx, len(cases), sendStarted, sendFinished)
	if err != nil {
		return err
	}
	measurement, err := s.measureCleanup(ctx, cases, bucketSize)
	if err != nil {
		return err
	}

	check := s.addCheck(CorrectnessCheck{Kind: "cleanup", Label: "e"})
	check.Notes = append(check.Notes,
		"每 100 条一个桶，桶 search 用 --limit=桶容量 取回桶内全部条目；桶计数之和、桶条目数与整批 matchedCount 必须一致",
		"断言按 Whistle 真实规则：强制截断只删最旧前缀（保留量 2N..total-reqCacheSize），按 endTime 老化会产生任意位置的缺口，"+
			"所以不要求严格连续后缀；已淘汰的记录不得出现在任何查询结果里")
	check.Notes = append(check.Notes, cleanupWindowNote(settle, measurement))

	for bucket, view := range measurement.bucketViews {
		validateBucketItems(s.scenario.ID, s.runToken, bucket, view, check)
	}
	validateReturnedItems(s.scenario.ID, correctnessRunFilter(s.runToken), measurement.whole, check)
	present := s.cleanupSnapshotPresent(check, cases, measurement, bucketSize)
	s.reportCleanupShape(check, cases, present, measurement, bucketSize)
	window := settle.window(measurement)
	if !window.BeforeAging() {
		// 测量落进老化窗口不是产品差异，但它削弱了断言口径，必须在报告（markdown 的“发现”一节）
		// 里写明，而不是只留在 JSON 的检查说明里。
		retained := 0
		for _, exists := range present {
			if exists {
				retained++
			}
		}
		s.report.Findings = append(s.report.Findings, Finding{
			Title: "cache cleanup: measured inside Whistle's endTime ageing window",
			Detail: fmt.Sprintf(
				"桶枚举在 %s 至 %s 完成，不早于最早老化时刻 %s（发送开始+CACHE_TIME）；保留 %d/%d 条。"+
					"本轮没有断言保留量下界（2N）与最新桶完整性，只保留 total-reqCacheSize 上限与如实性检查。",
				FormatTime(measurement.startedAt), FormatTime(measurement.finishedAt),
				FormatTime(window.AgingStartsAt()), retained, len(cases)),
			Evidence: contractGetData + " §11 / Whistle 2.10.9 lib/util/data-server.js:168-202",
		})
	}
	CompareCleanup(s.scenario.ID, CorrectnessCleanupView{
		Total:        len(cases),
		BucketSize:   bucketSize,
		CacheSize:    s.scenario.RequestCacheSize,
		BucketCounts: measurement.bucketCounts,
		Present:      present,
		Limit:        s.options.SearchLimit,
		Summary:      measurement.whole.Summary,
		Window:       window,
	}, s.info.ID, check)
	return nil
}

// correctnessCleanupSettle 是“强制截断已发生且整批计数稳定”的观察结果。
type correctnessCleanupSettle struct {
	sendStarted   time.Time
	sendFinished  time.Time
	agingStartsAt time.Time
	settledAt     time.Time
	samples       []correctnessCleanupSample
}

// window 把稳定观测与测量时间拼成对账口径需要的窗口事实。
func (s correctnessCleanupSettle) window(measurement correctnessCleanupMeasurement) CorrectnessCleanupWindow {
	return CorrectnessCleanupWindow{
		SendStartedAt:      s.sendStarted,
		SendFinishedAt:     s.sendFinished,
		SettledAt:          s.settledAt,
		MeasureStartedAt:   measurement.startedAt,
		MeasureFinishedAt:  measurement.finishedAt,
		TruncationObserved: correctnessCleanupTruncationObserved(s.samples, measurement.cacheSize),
	}
}

// cleanupSettleInterval 是整批 matchedCount 的轻量观察间隔。
//
// 必须短于一个清理 tick（6s），否则两次观察之间必然跨 tick，无法用它区分“计数稳定”与“正在老化”；
// 2s 让一次 settled 判定最多多等一个样本，同时不会把 2 分钟的老化窗口等没。
const cleanupSettleInterval = 2 * time.Second

// waitForCleanupTruncation 等到强制截断的 tick 已经发生且整批计数稳定。
//
// 不再等“最旧的桶变成 0”：那要等满 CleanupTimeout（默认 120s），正好撞上按 endTime 老化的起点
// （CACHE_TIME=2min），于是测量期落在老化中、保留集每个 tick 都变。强制截断本身发生在 len>=3N 之后
// 的下一个 6s tick（lib/util/data-server.js:147-203），所以只等两个证据：整批 matchedCount 落到
// total-reqCacheSize 以内，并且连续两次观察相同；判定口径见 correctnessCleanupSettled。
//
// 窗口保护：最早可能开始老化的时刻是 sendStarted+CACHE_TIME。到那时还没看到截断就不再等下去——
// 继续等老化把计数“等”小，会把“强制截断没发生”掩盖成一次正常测量。已经进入老化阶段但截断已发生
// 时，直接进入测量（measureCleanup 用自洽性重试兜住跨 tick），并由窗口口径降级断言。
func (s *correctnessScenarioRun) waitForCleanupTruncation(ctx context.Context, total int,
	sendStarted, sendFinished time.Time,
) (correctnessCleanupSettle, error) {
	settle := correctnessCleanupSettle{
		sendStarted:   sendStarted,
		sendFinished:  sendFinished,
		agingStartsAt: sendStarted.Add(correctnessWhistleCacheTime),
	}
	cacheSize := s.scenario.RequestCacheSize
	ceiling := total - cacheSize
	deadline := sendStarted.Add(s.options.CleanupTimeout)
	filter := correctnessRunFilter(s.runToken)
	var reason string
	for {
		view, err := s.runSearch(ctx, filter, 1)
		if err != nil {
			return settle, fmt.Errorf("correctness: cleanup settle search: %w", err)
		}
		settle.samples = append(settle.samples, correctnessCleanupSample{
			Elapsed:      time.Since(sendFinished),
			MatchedCount: view.Summary.MatchedCount,
		})
		settled, settleReason := correctnessCleanupSettled(settle.samples, total, cacheSize)
		reason = settleReason
		now := time.Now()
		last := settle.samples[len(settle.samples)-1]
		if settled {
			settle.settledAt = now
			return settle, nil
		}
		if !now.Before(settle.agingStartsAt) {
			if last.MatchedCount > ceiling {
				return settle, s.cleanupTruncationError(ctx, total, settle, reason)
			}
			// 截断已发生，但计数仍在动（老化已经在删）：不再等跨 tick 的稳定观察。
			settle.settledAt = now
			return settle, nil
		}
		if !now.Before(deadline) {
			if last.MatchedCount > ceiling {
				return settle, s.cleanupTruncationError(ctx, total, settle, reason)
			}
			settle.settledAt = now
			return settle, nil
		}
		delay := cleanupSettleInterval
		if remaining := time.Until(deadline); remaining < delay {
			delay = remaining
		}
		if remaining := time.Until(settle.agingStartsAt); remaining < delay {
			delay = remaining
		}
		if err := sleepCtx(ctx, delay); err != nil {
			return settle, err
		}
	}
}

// cleanupTruncationError 汇总“没等到强制截断”的可复核证据。
//
// 失败结论可能是三件完全不同的事，报告必须能让协调者分开：Whistle 的 tick 没跑（时间线一直贴着
// 2000）、发送本身没写全（时间线一开始就低于 2000）、或者残留记录是“并发注册顺序与桶号不一致 /
// 没有 endTime 不会被老化”的那一条（逐条给出 trafficId、state、startedAt/endedAt）。所以这里
// 同时写时间线与残留明细，并把同样的证据放进 finding，而不是只留一句“超时”。
func (s *correctnessScenarioRun) cleanupTruncationError(ctx context.Context, total int,
	settle correctnessCleanupSettle, reason string,
) error {
	elapsed := time.Since(settle.sendStarted).Round(100 * time.Millisecond)
	ceiling := total - s.scenario.RequestCacheSize
	evidence := s.cleanupResidualEvidence(ctx, total)
	timeline := correctnessCleanupTimeline(settle.samples)
	s.report.Findings = append(s.report.Findings, Finding{
		Title: "cache cleanup: forced truncation was not observed",
		Detail: fmt.Sprintf(
			"发送 %d 条后 %s 内整批 matchedCount 一直高于 total-reqCacheSize=%d（%s）；时间线 %s；%s",
			total, elapsed, ceiling, reason, timeline, evidence),
		Evidence: contractGetData + " §11 / Whistle 2.10.9 lib/util/data-server.js:168-202",
	})
	return fmt.Errorf("correctness: Whistle's forced truncation (len>=3x reqCacheSize at a 6s tick) "+
		"was not observed within %s: %s; timeline: %s; %s", elapsed, reason, timeline, evidence)
}

// cleanupResidualEvidence 在等待截断失败的路径上探测残留记录，给出可区分归因的明细。
//
// 逐个桶读 matchedCount（--limit=1 只读计数），再对最低的非空桶取条目，逐条写出 trafficId、state、
// startedAt/endedAt。依据 lib/util/data-server.js:184-187：按时间老化要求 curData.endTime 存在，
// 没有 endTime 的记录只会被强制截断处理；而并发发送时 Whistle 的 ids 顺序（注册顺序）也可能与账本
// 桶号顺序不一致。这两种情况都与“产品把已淘汰记录报出来”是不同结论。
func (s *correctnessScenarioRun) cleanupResidualEvidence(ctx context.Context, total int) string {
	const bucketSize = 100
	buckets := int(math.Ceil(float64(total) / float64(bucketSize)))
	counts := make([]string, 0, buckets)
	lowest, lowestCount := -1, 0
	for bucket := 0; bucket < buckets; bucket++ {
		view, err := s.runSearch(ctx, correctnessBucketFilter(s.runToken, "e", bucket), 1)
		if err != nil {
			counts = append(counts, fmt.Sprintf("%04d=err(%v)", bucket, err))
			continue
		}
		count := view.Summary.MatchedCount
		if count > 0 {
			counts = append(counts, fmt.Sprintf("%04d=%d", bucket, count))
		}
		if count > 0 && lowest < 0 {
			lowest, lowestCount = bucket, count
		}
	}
	detail := "buckets with records: <none>"
	if len(counts) > 0 {
		detail = "buckets with records: " + strings.Join(counts, " ")
	}
	if lowest < 0 {
		return detail
	}
	detail += fmt.Sprintf("; lowest bucket %04d matchedCount=%d", lowest, lowestCount)
	view, err := s.runSearch(ctx, correctnessBucketFilter(s.runToken, "e", lowest),
		bucketCapacity(total, bucketSize, lowest))
	if err != nil {
		return detail + fmt.Sprintf("; lowest bucket search failed: %v", err)
	}
	detail += fmt.Sprintf(" returnedCount=%d", view.Summary.ReturnedCount)
	for index, item := range view.Items {
		if index >= 5 {
			detail += fmt.Sprintf("; ... %d more", len(view.Items)-index)
			break
		}
		detail += "; " + cleanupItemEvidence(item)
	}
	return detail
}

// cleanupItemEvidence 把一条残留记录的生命周期事实写成一行证据。
//
// endedAt 为 null 是“记录没有 endTime”的直接证据：这类记录不会被按时间老化删除
// （lib/util/data-server.js:184-187），所以它在最旧的桶里活着与按时间老化不矛盾。
func cleanupItemEvidence(item correctnessSearchItemView) string {
	startedAt, endedAt, url := "<missing summary>", "<missing summary>", "<missing summary>"
	if item.Summary != nil {
		startedAt = item.Summary.StartedAt
		if startedAt == "" {
			startedAt = "<empty>"
		}
		endedAt = "<null>"
		if item.Summary.EndedAt != nil {
			endedAt = *item.Summary.EndedAt
		}
		url = correctnessStringValue(item.Summary.URL)
	}
	return fmt.Sprintf("trafficId=%s state=%s startedAt=%s endedAt=%s url=%s",
		item.TrafficID, item.State, startedAt, endedAt, url)
}

// correctnessCleanupMeasurement 是一次清理快照的观测。
//
// 桶计数、桶条目与整批 summary 是分别的 CLI 调用，不是原子快照。Whistle 每 6s 清理一次，强制截断
// 之后到老化开始之前计数不变，所以正常一次即自洽；不自洽（跨了 tick）就重测，绝不把混合计数当成
// 产品缺口。
type correctnessCleanupMeasurement struct {
	cacheSize        int
	bucketCounts     []int
	bucketItemCounts []int
	bucketViews      []correctnessSearchView
	whole            correctnessSearchView
	startedAt        time.Time
	finishedAt       time.Time
}

// cleanupMeasureAttempts 是一次场景里最多重测的次数。
//
// 失败通常意味着刚好跨过一个 6s tick；立刻重测就落在下一个 tick 之前的空档里，因此不需要等待。
const cleanupMeasureAttempts = 3

// measureCleanup 取一次自洽的清理快照（桶枚举 + 整批 summary）。
func (s *correctnessScenarioRun) measureCleanup(ctx context.Context, cases []CorrectnessCase,
	bucketSize int,
) (correctnessCleanupMeasurement, error) {
	buckets := int(math.Ceil(float64(len(cases)) / float64(bucketSize)))
	measurement := correctnessCleanupMeasurement{
		cacheSize:        s.scenario.RequestCacheSize,
		bucketCounts:     make([]int, buckets),
		bucketItemCounts: make([]int, buckets),
		bucketViews:      make([]correctnessSearchView, buckets),
	}
	var reason string
	for attempt := 1; attempt <= cleanupMeasureAttempts; attempt++ {
		measurement.startedAt = time.Now()
		for bucket := 0; bucket < buckets; bucket++ {
			view, err := s.runSearch(ctx, correctnessBucketFilter(s.runToken, "e", bucket),
				bucketCapacity(len(cases), bucketSize, bucket))
			if err != nil {
				return measurement, fmt.Errorf("correctness: bucket %d search: %w", bucket, err)
			}
			measurement.bucketViews[bucket] = view
			measurement.bucketCounts[bucket] = view.Summary.MatchedCount
			measurement.bucketItemCounts[bucket] = len(view.Items)
		}
		whole, err := s.runSearch(ctx, correctnessRunFilter(s.runToken), s.options.SearchLimit)
		if err != nil {
			return measurement, fmt.Errorf("correctness: whole-run search: %w", err)
		}
		measurement.whole = whole
		measurement.finishedAt = time.Now()
		if correctnessCleanupSnapshotConsistent(measurement.bucketCounts, measurement.bucketItemCounts,
			len(cases), bucketSize, whole.Summary.MatchedCount) {
			return measurement, nil
		}
		reason = fmt.Sprintf("桶计数 %v、桶条目 %v 与整批 matchedCount %d 不是同一快照",
			measurement.bucketCounts, measurement.bucketItemCounts, whole.Summary.MatchedCount)
		s.r.logf("scenario %s: cleanup snapshot was not self-consistent (attempt %d): %s; retrying",
			s.scenario.ID, attempt, reason)
	}
	return measurement, fmt.Errorf("correctness: cleanup snapshot never became self-consistent after %d attempts: %s",
		cleanupMeasureAttempts, reason)
}

// cleanupWindowNote 把测量窗口写成报告可复核的一行。
func cleanupWindowNote(settle correctnessCleanupSettle, measurement correctnessCleanupMeasurement) string {
	window := settle.window(measurement)
	aging := "本次测量在按 endTime 老化开始之前完成"
	if !window.BeforeAging() {
		aging = "本次测量已跨入按 endTime 老化的窗口（保留量下界与最新桶完整性不再断言）"
	}
	return fmt.Sprintf(
		"清理窗口：发送于 %s 开始、%s 结束（耗时 %s），整批计数稳定于 %s，"+
			"桶枚举 %s 至 %s（耗时 %s）；Whistle 每 %s 一个清理 tick，最早在发送开始后 %s 才可能按 endTime 老化（CACHE_TIME），%s；时间线 %s",
		FormatTime(settle.sendStarted), FormatTime(settle.sendFinished),
		settle.sendFinished.Sub(settle.sendStarted).Round(time.Millisecond),
		FormatTime(settle.settledAt),
		FormatTime(measurement.startedAt), FormatTime(measurement.finishedAt),
		measurement.finishedAt.Sub(measurement.startedAt).Round(time.Millisecond),
		correctnessWhistleClearInterval, correctnessWhistleCacheTime, aging,
		correctnessCleanupTimeline(settle.samples))
}

// cleanupSnapshotPresent 把桶枚举的条目还原成账本下标的保留事实。
//
// 每个条目必须能映射回账本下标且只出现一次；整批 search 返回的条目也必须能在桶枚举里找到。前者是
// “不漏不重”的直接证据，后者证明两次查询对同一份保留集的说法一致（桶枚举看不到的已淘汰记录不能
// 出现在整批 search 里，反之也不能有整批 search 报出而桶枚举漏掉的幽灵记录）。
func (s *correctnessScenarioRun) cleanupSnapshotPresent(check *CorrectnessCheck, cases []CorrectnessCase,
	measurement correctnessCleanupMeasurement, bucketSize int,
) []bool {
	present := make([]bool, len(cases))
	seen := make(map[string]struct{}, len(cases))
	for bucket, view := range measurement.bucketViews {
		for _, item := range view.Items {
			url := ""
			if item.Summary != nil {
				url = correctnessStringValue(item.Summary.URL)
			}
			index, reason := correctnessCleanupIndexFromURL(url, "e", bucketSize, len(cases))
			if reason != "" {
				check.addDiff(CorrectnessDiff{
					Scenario: s.scenario.ID, TrafficID: item.TrafficID, Field: "summary.url",
					Expected: "本次运行 /w2xc/<run>/e/<bucket>/<slot>/<shape> 形状", Actual: reason,
					Contract: contractFilter + " §1",
				})
				continue
			}
			if index/bucketSize != bucket {
				check.addDiff(CorrectnessDiff{
					Scenario: s.scenario.ID, TrafficID: item.TrafficID, Field: "bucket",
					Expected: fmt.Sprintf("%d 的条目只出现在桶 %d", bucket, bucket), Actual: fmt.Sprint(index / bucketSize),
					Contract: contractCommand + " §3.4",
				})
			}
			if present[index] {
				check.addDiff(CorrectnessDiff{
					Scenario: s.scenario.ID, TrafficID: item.TrafficID, Field: "trafficId",
					Expected: "同一快照内每个账本下标只出现一次", Actual: fmt.Sprintf("下标 %06d 重复", index),
					Contract: contractCommand + " §3.4",
				})
				continue
			}
			present[index] = true
			seen[item.TrafficID] = struct{}{}
		}
	}
	for _, item := range measurement.whole.Items {
		if _, ok := seen[item.TrafficID]; ok {
			continue
		}
		check.addDiff(CorrectnessDiff{
			Scenario: s.scenario.ID, TrafficID: item.TrafficID, Field: "snapshot.subset",
			Expected: "整批 search 的条目都能在桶枚举里找到（同一快照）", Actual: "桶枚举里没有这条",
			Contract: contractCommand + " §3.4 / " + contractGetData + " §11",
		})
	}
	return present
}

// reportCleanupShape 把“错位保留”的事实写成 finding（形状数值由 CompareCleanup 写进检查说明）。
//
// 并发发送时 Whistle 的 ids 顺序是注册顺序，可能与账本下标顺序不一致；按 endTime 老化也不保证
// 连续。因此缺口不是硬门槛，但必须能被复核：错位保留的记录（下标低于“连续后缀起点”却仍在缓存里）
// 逐条给出 trafficId、state、startedAt/endedAt，协调者才能判断是 harness 期望问题（顺序/没有
// endTime）还是产品问题（例如把已淘汰的记录报出来）。
func (s *correctnessScenarioRun) reportCleanupShape(check *CorrectnessCheck, cases []CorrectnessCase,
	present []bool, measurement correctnessCleanupMeasurement, bucketSize int,
) {
	retained := 0
	items := make(map[int]correctnessSearchItemView, len(cases))
	for _, view := range measurement.bucketViews {
		for _, item := range view.Items {
			url := ""
			if item.Summary != nil {
				url = correctnessStringValue(item.Summary.URL)
			}
			index, reason := correctnessCleanupIndexFromURL(url, "e", bucketSize, len(cases))
			if reason != "" {
				continue
			}
			items[index] = item
		}
	}
	for _, exists := range present {
		if exists {
			retained++
		}
	}
	suffixStart := len(cases) - retained
	shifted := make([]int, 0, 8)
	for index, exists := range present {
		if exists && index < suffixStart {
			shifted = append(shifted, index)
		}
	}
	if len(shifted) == 0 {
		return
	}
	details := make([]string, 0, 5)
	for index, position := range shifted {
		if index >= 5 {
			details = append(details, fmt.Sprintf("... 还有 %d 条", len(shifted)-index))
			break
		}
		item, ok := items[position]
		if !ok {
			details = append(details, fmt.Sprintf("index=%06d state=<unmapped>", position))
			continue
		}
		details = append(details, fmt.Sprintf("index=%06d %s", position, cleanupItemEvidence(item)))
	}
	s.report.Findings = append(s.report.Findings, Finding{
		Title: "cache cleanup: retained set is not a contiguous ledger suffix",
		Detail: fmt.Sprintf(
			"保留集里有 %d 条记录的下标低于连续后缀起点 %d（账本 %d 条、保留 %d 条）：%s。"+
				"Whistle 的 ids 顺序是注册顺序，并发发送与 endTime 老化都可能让保留集与账本桶号顺序不一致，"+
				"所以这不是硬门槛；逐条的生命周期事实用于区分“harness 期望问题”与“产品报出已淘汰记录”。",
			len(shifted), suffixStart, len(cases), retained, strings.Join(details, "; ")),
		Evidence: contractGetData + " §11 / Whistle 2.10.9 lib/util/data-server.js:147-202",
	})
}

// validateBucketItems 确认桶 search 返回的条目都属于该桶且没有重复。
func validateBucketItems(scenario, run string, bucket int, view correctnessSearchView, check *CorrectnessCheck) {
	prefix := fmt.Sprintf("/w2xc/%s/e/%04d/", run, bucket)
	seen := make(map[string]struct{}, len(view.Items))
	for _, item := range view.Items {
		url := ""
		if item.Summary != nil {
			url = correctnessStringValue(item.Summary.URL)
		}
		if !strings.Contains(url, prefix) {
			check.addDiff(CorrectnessDiff{
				Scenario: scenario, TrafficID: item.TrafficID, Field: "summary.url",
				Expected: "属于桶 " + prefix, Actual: url, Contract: contractFilter + " §1",
			})
		}
		if _, duplicate := seen[item.TrafficID]; duplicate {
			check.addDiff(CorrectnessDiff{
				Scenario: scenario, TrafficID: item.TrafficID, Field: "trafficId",
				Expected: "同一桶内唯一", Actual: "重复出现", Contract: contractCommand + " §3.4",
			})
		}
		seen[item.TrafficID] = struct{}{}
	}
	if len(view.Items) != view.Summary.ReturnedCount {
		check.addDiff(CorrectnessDiff{
			Scenario: scenario, Field: "summary.returnedCount",
			Expected: fmt.Sprint(len(view.Items)), Actual: fmt.Sprint(view.Summary.ReturnedCount),
			Contract: contractCommand + " §3.4",
		})
	}
}

// validateReturnedItems 确认整批 search 返回的条目都属于本次运行且没有重复。
func validateReturnedItems(scenario, filter string, view correctnessSearchView, check *CorrectnessCheck) {
	seen := make(map[string]struct{}, len(view.Items))
	for _, item := range view.Items {
		url := ""
		if item.Summary != nil {
			url = correctnessStringValue(item.Summary.URL)
		}
		if !strings.Contains(strings.ToLower(url), strings.ToLower(filter)) {
			check.addDiff(CorrectnessDiff{
				Scenario: scenario, TrafficID: item.TrafficID, Field: "summary.url",
				Expected: "属于本次运行 " + filter, Actual: url, Contract: contractFilter + " §1",
			})
		}
		if _, duplicate := seen[item.TrafficID]; duplicate {
			check.addDiff(CorrectnessDiff{
				Scenario: scenario, TrafficID: item.TrafficID, Field: "trafficId",
				Expected: "唯一", Actual: "重复出现", Contract: contractCommand + " §3.4",
			})
		}
		seen[item.TrafficID] = struct{}{}
	}
	if len(view.Items) != view.Summary.ReturnedCount {
		check.addDiff(CorrectnessDiff{
			Scenario: scenario, Field: "summary.returnedCount",
			Expected: fmt.Sprint(len(view.Items)), Actual: fmt.Sprint(view.Summary.ReturnedCount),
			Contract: contractCommand + " §3.4",
		})
	}
}

// runWaitAccuracy 执行 wait 不漏不误场景。
func (s *correctnessScenarioRun) runWaitAccuracy(ctx context.Context) error {
	type targetSet struct {
		label  string
		filter string
		count  int
		cases  []CorrectnessCase
	}
	build := func(batch string, slot int, shape correctnessShapeName,
		extra []CorrectnessHeader,
	) CorrectnessCase {
		item, err := BuildCorrectnessCase(s.runToken, batch, 0, slot, shape, extra)
		if err != nil {
			panic("correctness: " + err.Error())
		}
		// all 是值的拷贝，Absolute 必须在拷贝前写好，否则 forbidden/byURL 会拿到空 URL。
		item.Absolute = item.AbsoluteURL(s.fixture.origin)
		return item
	}
	aCase := build("wa", 1, shapePostText, nil)
	bCase1 := build("wb", 1, shapePut64KiB, nil)
	bCase2 := build("wb", 2, shapePut64KiB, nil)
	waitHeader := CorrectnessHeader{Name: "X-W2XC-Wait", Value: s.runToken + "-c"}
	cCase := build("wc", 1, shapePostText, []CorrectnessHeader{waitHeader})
	targets := []targetSet{
		{label: "wait-a", filter: correctnessBatchFilter(s.runToken, "wa"), count: 1, cases: []CorrectnessCase{aCase}},
		{label: "wait-b", filter: "m:PUT&&" + correctnessBatchFilter(s.runToken, "wb"), count: 2,
			cases: []CorrectnessCase{bCase1, bCase2}},
		{label: "wait-c", filter: "reqH:\"x-w2xc-wait: " + waitHeader.Value + "\"", count: 1,
			cases: []CorrectnessCase{cCase}},
	}
	// ready 之前放在同一批次前缀（以及同一 header）下的请求：它们已经存在于缓存里，不能被当成新目标。
	preReady := make([]CorrectnessCase, 0, 4)
	for slot := 90; slot <= 92; slot++ {
		preReady = append(preReady, build("wa", slot, shapePostText, nil))
	}
	preReady = append(preReady, build("wc", 90, shapePostText, []CorrectnessHeader{waitHeader}))

	all := append([]CorrectnessCase{}, preReady...)
	for _, set := range targets {
		all = append(all, set.cases...)
	}
	if err := s.registerCases(all); err != nil {
		return err
	}
	if failures := s.sendBatch(ctx, preReady, 1); len(failures) > 0 {
		return fmt.Errorf("correctness: pre-ready send failed: %s", strings.Join(failures, "; "))
	}
	// 等 pre-ready 请求真正进入缓存：ready 的起点必须晚于它们，否则本条测试没有意义。
	for _, item := range preReady {
		if _, err := s.searchByID(ctx, item, s.visibilityTimeout()); err != nil {
			return fmt.Errorf("correctness: pre-ready request %s was not visible: %w", item.ID, err)
		}
	}

	s.noise = startCorrectnessNoise(ctx, s.client, s.fixture.origin, s.runToken,
		s.options.NoiseRate*s.options.NoiseScale, correctnessNoiseShapes())
	for _, set := range targets {
		if err := s.startWait(ctx, set.label, set.filter, set.count); err != nil {
			return err
		}
	}
	if err := s.waitForReady(); err != nil {
		return err
	}
	for _, set := range targets {
		if failures := s.sendBatch(ctx, set.cases, 2); len(failures) > 0 {
			return fmt.Errorf("correctness: target send for %s failed: %s", set.label, strings.Join(failures, "; "))
		}
	}
	if err := s.waitForWaitsExit(s.options.WaitTimeout + 30*time.Second); err != nil {
		return err
	}

	forbidden := make(map[string]bool, len(preReady))
	for _, item := range preReady {
		forbidden[item.Absolute] = true
	}
	byURL := make(map[string]CorrectnessCase, len(all))
	for _, item := range all {
		byURL[item.Absolute] = item
	}
	for index, set := range targets {
		wait := s.waits[index]
		run := s.waitRun(wait)
		check := s.addCheck(CorrectnessCheck{Kind: "wait", Label: set.label})
		check.Notes = append(check.Notes,
			"ready 之前已存在的同前缀请求不得交付；噪声请求不得被误匹配；交付的 trafficId 再用 detail 与账本比较")
		CompareWaitRun(s.scenario.ID, run, set.cases, forbidden, check)
		for _, delivered := range wait.deliveredItems() {
			item, ok := byURL[delivered.URL]
			if !ok || delivered.TrafficID == "" {
				continue
			}
			detailCheck := s.addCheck(CorrectnessCheck{Kind: "detail", Label: set.label})
			detailView, err := s.detailByID(ctx, item, delivered.TrafficID)
			if err != nil {
				detailCheck.addDiff(s.observedDiff(CorrectnessDiff{
					Scenario: s.scenario.ID, CaseID: item.ID, TrafficID: delivered.TrafficID, Field: "cli.detail",
					Expected: "detail 成功", Actual: err.Error(), Contract: contractCommand + " §4",
				}))
				continue
			}
			CompareDetailCase(s.scenario.ID, item, detailView, detailCheck)
		}
	}
	s.reconcileTransport("wait", all)
	if s.noise != nil {
		sent := s.noise.Sent()
		failures := s.noise.Failures()
		s.stopNoise()
		if failures > 0 {
			s.report.Findings = append(s.report.Findings, Finding{
				Title:    "background noise failures",
				Detail:   fmt.Sprintf("%d background request(s) failed; the wait checks cover a lighter load than configured", failures),
				Evidence: fmt.Sprintf("configured noise rate=%.1f/s; background requests sent=%d", s.options.NoiseRate, sent),
			})
		}
	}
	return nil
}

// runDetailReplay 执行 detail 全量投影与 replay 抽样场景。
func (s *correctnessScenarioRun) runDetailReplay(ctx context.Context) error {
	cases := BuildCorrectnessCorpus(s.runToken, "r")
	if err := s.registerCases(cases); err != nil {
		return err
	}
	if failures := s.sendBatch(ctx, cases, 1); len(failures) > 0 {
		return fmt.Errorf("correctness: detail corpus send failed: %s", strings.Join(failures, "; "))
	}
	s.reconcileTransport("r", cases)

	details := make(map[string]correctnessDetailView, len(cases))
	trafficIDs := make(map[string]string, len(cases))
	detailCheck := s.addCheck(CorrectnessCheck{Kind: "detail", Label: "corpus"})
	detailCheck.Notes = append(detailCheck.Notes,
		"每种形态抽样 detail 全量投影：method/url/status/headers/body sha256/state/completeness 与账本比较")
	for _, item := range cases {
		view, err := s.searchByID(ctx, item, s.visibilityTimeout())
		if err != nil || len(view.Items) != 1 || view.Items[0].TrafficID == "" {
			detailCheck.addDiff(CorrectnessDiff{
				Scenario: s.scenario.ID, CaseID: item.ID, Field: "trafficId",
				Expected: "search 恰好找到 1 条并给出 trafficId",
				Actual:   fmt.Sprintf("items=%d err=%v", len(view.Items), err),
				Contract: contractCommand + " §3.4",
			})
			continue
		}
		trafficID := view.Items[0].TrafficID
		trafficIDs[item.Shape] = trafficID
		detailView, detailErr := s.detailByID(ctx, item, trafficID)
		if detailErr != nil {
			detailCheck.addDiff(s.observedDiff(CorrectnessDiff{
				Scenario: s.scenario.ID, CaseID: item.ID, TrafficID: trafficID, Field: "cli.detail",
				Expected: "detail 成功", Actual: detailErr.Error(), Contract: contractCommand + " §4",
			}))
			continue
		}
		details[item.Shape] = detailView
		CompareDetailCase(s.scenario.ID, item, detailView, detailCheck)
	}

	byShape := make(map[string]CorrectnessCase, len(cases))
	for _, item := range cases {
		byShape[item.Shape] = item
	}
	replayCheck := s.addCheck(CorrectnessCheck{Kind: "replay", Label: "sampling"})
	replayCheck.Notes = append(replayCheck.Notes,
		"可重放请求在 fixture 侧多出恰好一条到达且方法/路径/query/头/正文一致；不可重放请求必须被拒绝且没有新到达")
	sampled := append(correctnessReplayShapeSampling(), correctnessReplayRejectSampling()...)
	for _, shape := range sampled {
		item, ok := byShape[shape]
		if !ok {
			replayCheck.addDiff(CorrectnessDiff{
				Scenario: s.scenario.ID, Label: shape, Field: "ledger",
				Expected: "语料包含该形状", Actual: "<missing>", Contract: contractCommand + " §5",
			})
			continue
		}
		trafficID := trafficIDs[shape]
		detailView, seen := details[shape]
		if trafficID == "" {
			replayCheck.addDiff(CorrectnessDiff{
				Scenario: s.scenario.ID, CaseID: item.ID, Field: "trafficId",
				Expected: "detail 读取成功后才能 replay", Actual: "<missing>",
				Contract: contractCommand + " §5",
			})
			continue
		}
		observedRequestBodyState := ""
		if seen && detailView.Selected.Request != nil && detailView.Selected.Request.Body != nil {
			observedRequestBodyState = detailView.Selected.Request.Body.State
		}
		decision := item.ReplayDecision(observedRequestBodyState)
		view, err := s.replayOnce(ctx, item, trafficID)
		if err != nil {
			replayCheck.addDiff(s.observedDiff(CorrectnessDiff{
				Scenario: s.scenario.ID, CaseID: item.ID, TrafficID: trafficID, Field: "cli.replay",
				Expected: "replay 命令返回可解释 envelope", Actual: err.Error(),
				Contract: contractCommand + " §5",
			}))
			continue
		}
		CompareReplay(s.scenario.ID, item, decision, trafficID, view, replayCheck)
	}
	return nil
}
