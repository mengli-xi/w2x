//go:build unix && benchmark

package checkpoint4

// 本文件是检查点 5 性能 harness 的真实进程编排（只有 Unix-like 平台实现）。
//
// 它复用检查点 4 的编排水位而不是复制一份：
//   - 隔离环境、Whistle 副本插桩、`w2x` 子进程与 envelope 解码：`runner`；
//   - Session 建立/kill 与残留检查：`runner.newSession` / `runner.killSession`；
//   - 本机 HTTP fixture、经代理的客户端与背景噪声：`fixtureServer` / `trafficClient` / `startNoise`；
//   - 进程表与 `session stats` 采样：`collector`（不挂 scenarioRun 时自己管理 PID 集合）；
//   - 真实 `traffic wait` 子进程：`waitProcess`；
//   - 报告原子写与 Markdown 渲染：`writeFileAtomic` / 本包的 `checkpoint5_*` 渲染。
//
// 安全边界与检查点 4 相同：只用临时 HOME/WHISTLE_PATH/workspace，只停止自己启动的子进程（Whistle
// 只走 `session kill`），只访问本机 fixture，不改设备代理与系统证书。
//
// 为什么这些编排文件不进入 `make check`：它们需要 `/bin/ps`、真实 Whistle、本机端口与 `lsof`；
// 指标、判定与报告形状在 `checkpoint5_*.go` 的纯函数里，默认测试套件覆盖那部分。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"w2x/internal/process"
	"w2x/internal/session/observers"
	"w2x/internal/whistle/proc"
)

// Checkpoint5BackgroundWindow 返回 background-only 场景的测量窗口。
//
// 完整运行与检查点 4 的 url-pushdown 同窗口（60s），两者相减才是“wait 自身份额”的同口径比较；
// 冒烟只验证 harness，窗口缩到 8s。
func Checkpoint5BackgroundWindow(options Checkpoint5Options) time.Duration {
	if options.Smoke {
		return 8 * time.Second
	}
	return 60 * time.Second
}

// RunCheckpoint5 执行一次检查点 5 harness 运行并写出报告。
//
// 失败语义与检查点 4 相同：参数错误在启动进程前返回；场景失败、不变量失败或 harness 自身错误写入
// 报告并返回非零 error；失败时保留临时目录便于复核残留。
func RunCheckpoint5(ctx context.Context, options Checkpoint5Options) (runErr error) {
	opts, err := options.withDefaults()
	if err != nil {
		return err
	}
	if opts.PlanOnly {
		return WriteCheckpoint5Plan(opts)
	}
	root, err := prepareRoot(opts.Root)
	if err != nil {
		return err
	}
	r := &runner{
		name:      "checkpoint5",
		opts:      opts.runnerOptions(),
		log:       opts.LogWriter,
		root:      root,
		home:      filepath.Join(root, "home"),
		whistle:   filepath.Join(root, "whistle-data"),
		workspace: filepath.Join(root, "workspace"),
		counter:   filepath.Join(root, "getdata-counter"),
		identity:  process.New(process.Options{}),
		sampler:   &proc.PSSampler{},
	}
	report := r.newCheckpoint5Report(opts)
	defer func() {
		report.FinishedAt = FormatTime(time.Now())
		if end, loadErr := loadAverage(context.Background()); loadErr == nil && end != nil {
			report.Environment.LoadAverage.End = end
		}
		if runErr != nil {
			report.Error = runErr.Error()
		}
		if opts.KeepRoot || runErr != nil {
			report.Parameters.Root = root
		}
		if err := WriteCheckpoint5Report(opts.OutPath, report); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("checkpoint5: write report: %w", err))
		}
		if err := writeCheckpoint5Markdown(opts.MarkdownPath, report); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("checkpoint5: write markdown: %w", err))
		}
		if opts.KeepRoot || runErr != nil {
			r.logf("temporary root preserved for inspection: %s", root)
			return
		}
		if err := os.RemoveAll(root); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("checkpoint5: remove temporary root: %w", err))
		}
	}()

	if err := r.prepare(ctx); err != nil {
		return err
	}
	report.Environment = r.environment

	checkpoint4Report, checkpoint4Err := LoadCheckpoint4Report(opts.Checkpoint4ReportPath)
	comparisonNote := ""
	if checkpoint4Err != nil {
		comparisonNote = "checkpoint 4 report could not be read: " + checkpoint4Err.Error()
	}

	var backgroundCost *ProcessCost
	backgroundCacheSize := 3000
	for _, scenario := range SelectCheckpoint5Scenarios(opts.Scenarios) {
		scenarioReport, invariants := r.runCheckpoint5Scenario(ctx, opts, scenario)
		report.Scenarios = append(report.Scenarios, scenarioReport)
		report.Invariants = append(report.Invariants, invariants...)
		report.Findings = append(report.Findings, scenarioReport.Findings...)
		if scenario.ID == Scenario5BackgroundOnly {
			cost := scenarioReport.Whistle
			backgroundCost = &cost
			backgroundCacheSize = scenarioReport.RequestCacheSize
		}
		if scenarioReport.Status == "failed" {
			r.logf("scenario %s failed: %s", scenario.ID, scenarioReport.Reason)
		}
	}
	report.Comparison = BuildCheckpoint5Comparison(
		opts.Checkpoint4ReportPath, checkpoint4Report, comparisonNote, backgroundCost, backgroundCacheSize)
	report.Invariants = append(report.Invariants, ResourceBaselineInvariant())

	failures := make([]string, 0)
	for _, invariant := range report.Invariants {
		if invariant.Status == InvariantStatusFail {
			failures = append(failures, invariant.ID+": "+invariant.Evidence)
		}
	}
	for _, scenario := range report.Scenarios {
		if scenario.Status == "failed" {
			failures = append(failures, "scenario "+scenario.ID+": "+scenario.Reason)
		}
	}
	if len(failures) > 0 {
		return errors.New("checkpoint5: hard gate failed: " + strings.Join(failures, "; "))
	}
	return nil
}

// newCheckpoint5Report 构造检查点 5 的报告骨架。
func (r *runner) newCheckpoint5Report(options Checkpoint5Options) Checkpoint5Report {
	status := StatusFull
	if options.Smoke {
		status = StatusSmoke
	}
	maxNoise := 0.0
	for _, scenario := range SelectCheckpoint5Scenarios(options.Scenarios) {
		plan := BuildCheckpoint5Plan(scenario, options)
		for _, noise := range []*NoiseSpec{plan.Noise, soakNoise(plan)} {
			if noise == nil {
				continue
			}
			if rate := noise.RatePerSecond * options.NoiseScale; rate > maxNoise {
				maxNoise = rate
			}
		}
	}
	return Checkpoint5Report{
		SchemaVersion: Checkpoint5ReportSchemaVersion,
		Kind:          Checkpoint5ReportKind,
		Status:        status,
		StartedAt:     FormatTime(time.Now()),
		Environment: Environment{
			Platform:  runtime.GOOS + "/" + runtime.GOARCH,
			GoVersion: runtime.Version(),
			Notes:     defaultCheckpoint5MetricNotes(),
		},
		Parameters:  checkpoint5Parameters(options, maxNoise),
		Comparison:  BuildCheckpoint5Comparison("", nil, "template: no checkpoint 4 report was read", nil, 0),
		Limitations: defaultCheckpoint5Limitations(),
	}
}

// soakNoise 返回 soak 场景的背景噪声配置（其它场景为 nil）。
func soakNoise(plan Checkpoint5Scenario) *NoiseSpec {
	if plan.Soak == nil {
		return nil
	}
	return &plan.Soak.Noise
}

// checkpoint5ScenarioRun 是一个检查点 5 场景运行期间的可变状态。
type checkpoint5ScenarioRun struct {
	r       *runner
	options Checkpoint5Options
	plan    Checkpoint5Scenario

	report Checkpoint5ScenarioReport
	info   *sessionInfo

	fixture *fixtureServer
	traffic *trafficClient
	noise   *noiseRun

	registry  *targetRegistry
	collector *collector

	observerDirectory string
	cancel            context.CancelFunc

	counterStart    GetDataCounter
	counterEnd      GetDataCounter
	counterStartErr error
	counterEndErr   error

	windowStart time.Time
	windowEnd   time.Time

	collectorStarted bool
	noiseStopped     bool

	waitFacts []WaitCleanupFact
}

// runCheckpoint5Scenario 执行一个场景并返回报告与不变量。
func (r *runner) runCheckpoint5Scenario(ctx context.Context, options Checkpoint5Options, scenario Checkpoint5Scenario) (scenarioReport Checkpoint5ScenarioReport, invariants []Invariant) {
	plan := BuildCheckpoint5Plan(scenario, options)
	run := &checkpoint5ScenarioRun{
		r:        r,
		options:  options,
		plan:     plan,
		registry: newTargetRegistry(),
	}
	run.report = Checkpoint5ScenarioReport{
		ID:               plan.ID,
		Title:            plan.Title,
		Description:      plan.Description,
		Expected:         plan.Expected,
		Status:           "ok",
		StartedAt:        FormatTime(time.Now()),
		RequestCacheSize: plan.RequestCacheSize,
		Searches:         []Checkpoint5SearchCase{},
		Details:          []Checkpoint5DetailCase{},
		Errors:           []string{},
		Findings:         []Finding{},
	}
	run.report.Noise = checkpoint5PlannedNoise(plan, options.NoiseScale)
	r.logf("scenario %s: starting", plan.ID)

	defer func() {
		run.stopAll()
		killCtx, cancel := context.WithTimeout(context.Background(), r.opts.KillTimeout+10*time.Second)
		run.report.Cleanup = r.killSession(killCtx, run.info)
		cancel()
		run.finalize()
		scenarioReport = run.report
		invariants = EvaluateCheckpoint5Invariants(run.facts())
		r.logf("scenario %s: %s", run.report.ID, run.report.Status)
	}()

	if err := run.execute(ctx); err != nil {
		run.addError("%v", err)
	}
	return run.report, nil
}

// checkpoint5PlannedNoise 返回计划生效的噪声事实。
func checkpoint5PlannedNoise(plan Checkpoint5Scenario, scale float64) NoiseReport {
	noise := plan.Noise
	if noise == nil {
		noise = soakNoise(plan)
	}
	if noise == nil {
		return NoiseReport{}
	}
	return NoiseReport{RatePerSecond: noise.RatePerSecond * scale, BodyBytes: noise.BodyBytes}
}

// execute 走完场景生命周期；错误只记录，清理与判定在 defer 里统一完成。
func (s *checkpoint5ScenarioRun) execute(ctx context.Context) error {
	windowCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	ctx = windowCtx

	info, err := s.r.newSession(ctx, Scenario{ID: s.plan.ID, RequestCacheSize: s.plan.RequestCacheSize})
	if err != nil {
		return fmt.Errorf("session new: %w", err)
	}
	s.info = info
	s.collector = &collector{
		r:          s.r,
		sessionID:  info.ID,
		whistlePID: info.APIPID,
		observers:  map[string]observers.State{},
	}
	s.observerDirectory, err = s.r.paths.ObserversDirectory(info.ID)
	if err != nil {
		return err
	}
	fixture, err := startFixture()
	if err != nil {
		return fmt.Errorf("start fixture: %w", err)
	}
	s.fixture = fixture
	s.traffic = newTrafficClient(info.Port, fixture.origin)
	s.report.Measured = true
	// Session 创建后的启动/健康握手/GC/预热不计入任何测量窗口（与检查点 4 同一处理）。
	settle := 2 * time.Second
	if s.options.Smoke {
		settle = 500 * time.Millisecond
	}
	if err := sleepCtx(ctx, settle); err != nil {
		return err
	}
	s.counterStart, s.counterStartErr = ReadGetDataCounters(s.r.counter)

	var measureErr error
	switch {
	case s.plan.ID == Scenario5BackgroundOnly:
		measureErr = s.runBackgroundWindow(ctx)
	case len(s.plan.Searches) > 0:
		measureErr = s.runSearchScenario(ctx)
	case len(s.plan.Details) > 0:
		measureErr = s.runDetailScenario(ctx)
	case s.plan.Soak != nil:
		measureErr = s.runSoak(ctx)
	default:
		measureErr = errors.New("no measurement is defined for this scenario")
	}

	s.stopNoise()
	s.stopCollector()
	if s.noise != nil {
		s.report.Noise.Requests = s.noise.Requests()
		s.report.Noise.Errors = s.noise.Failures()
	}
	if s.windowEnd.IsZero() {
		s.windowEnd = time.Now()
	}
	// 计数器每 250ms 刷新一次；窗口结束后多等一个刷新周期再读，避免漏掉最后一批请求。
	_ = sleepCtx(ctx, 400*time.Millisecond)
	s.counterEnd, s.counterEndErr = ReadGetDataCounters(s.r.counter)
	if measureErr == nil && ctx.Err() != nil {
		measureErr = ctx.Err()
	}
	return measureErr
}

// runBackgroundWindow 只有背景流量、没有 wait 的对照窗口。
func (s *checkpoint5ScenarioRun) runBackgroundWindow(ctx context.Context) error {
	window := Checkpoint5BackgroundWindow(s.options)
	if s.plan.Noise != nil {
		s.noise = startNoise(ctx, s.traffic, s.plan.Noise, s.r.opts.NoiseScale)
	}
	s.startCollector(ctx)
	s.windowStart = time.Now()
	if err := sleepCtx(ctx, window); err != nil {
		return err
	}
	s.stopNoise()
	s.stopCollector()
	s.windowEnd = time.Now()
	return nil
}

// runSearchScenario 灌满缓存后测量 search。
func (s *checkpoint5ScenarioRun) runSearchScenario(ctx context.Context) error {
	seedStarted := time.Now()
	s.report.Seed = s.seed(ctx, s.plan.Seed, s.plan.Seed.Records)
	s.report.Seed.DurationMs = time.Since(seedStarted).Milliseconds()
	// Whistle 写入缓存是同步的；给 fixture/Whistle 一点时间把最后一批记录归档，再开始计时。
	if err := sleepCtx(ctx, 500*time.Millisecond); err != nil {
		return err
	}
	s.startCollector(ctx)
	s.windowStart = time.Now()
	for _, spec := range s.plan.Searches {
		runs := s.measureSearch(ctx, spec, s.options.SearchRuns)
		caseReport := SummarizeCheckpoint5SearchCase(spec, runs)
		s.report.Searches = append(s.report.Searches, caseReport)
		s.verifySearchCase(spec, caseReport)
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	s.windowEnd = time.Now()
	s.stopCollector()
	return nil
}

// verifySearchCase 校验 search 用例的计划与实际是否一致。
//
// 下推与否是过滤式决定的，不应该在运行之间变化；不一致说明报告行会被贴错标签。失败运行不一定是
// 场景失败：body 正则用例允许 FILTER_EVALUATION_TIMEOUT，那是要观察的事实。
func (s *checkpoint5ScenarioRun) verifySearchCase(spec SearchCaseSpec, report Checkpoint5SearchCase) {
	if report.OKRuns == 0 {
		if spec.AllowTimeout && report.TimeoutRuns > 0 {
			s.report.Findings = append(s.report.Findings, Finding{
				Title: "filter evaluation timeout reached",
				Detail: fmt.Sprintf("every run of search %q ended with %s after %s",
					spec.Label, CodeFilterEvaluationTimeout, latencyText(report.Latency)),
				Evidence: "searches[].errorCodes contains " + CodeFilterEvaluationTimeout,
			})
			return
		}
		s.addError("search %q produced no successful run (error codes: %s)",
			spec.Label, listText(report.ErrorCodes))
		return
	}
	if report.TimeoutRuns > 0 {
		s.report.Findings = append(s.report.Findings, Finding{
			Title: "filter evaluation timeout reached",
			Detail: fmt.Sprintf("%d of %d runs of search %q ended with %s; latency/readBytes only cover the completed runs",
				report.TimeoutRuns, report.Runs, spec.Label, CodeFilterEvaluationTimeout),
			Evidence: "searches[].timeoutRuns",
		})
	}
	if report.PushdownApplied == nil {
		return
	}
	if spec.ExpectPushdown && !*report.PushdownApplied {
		s.addError("search %q did not push the URL needle down (reason: %s)",
			spec.Label, fallback(report.PushdownReason, "—"))
	}
	if !spec.ExpectPushdown && *report.PushdownApplied {
		s.addError("search %q pushed down a filter that has no URL condition", spec.Label)
	}
}

// measureSearch 重复执行一条 search 并记录每次运行事实。
func (s *checkpoint5ScenarioRun) measureSearch(ctx context.Context, spec SearchCaseSpec, runs int) []Checkpoint5SearchRun {
	results := make([]Checkpoint5SearchRun, 0, runs)
	limit := spec.Limit
	if limit <= 0 {
		limit = 20
	}
	for index := 1; index <= runs; index++ {
		if ctx.Err() != nil {
			break
		}
		args := []string{"traffic", "search", spec.Filter, "--limit", strconv.Itoa(limit), "--format", "json"}
		started := time.Now()
		result, err := s.r.runCLI(ctx, 300*time.Second, []string{"W2X_SESSION=" + s.info.ID}, args...)
		elapsed := float64(time.Since(started)) / float64(time.Millisecond)
		run := Checkpoint5SearchRun{Index: index, DurationMs: elapsed, ExitCode: result.ExitCode}
		if err != nil {
			run.ErrorCode = "HARNESS_RUN_FAILED"
			run.ErrorMessage = compactReason(err.Error())
			results = append(results, run)
			continue
		}
		items, code, message, decodeErr := decodeCheckpoint5SearchOutput(result)
		if decodeErr != nil {
			run.ErrorCode = "CHECKPOINT5_DECODE_FAILED"
			run.ErrorMessage = compactReason(decodeErr.Error())
			results = append(results, run)
			continue
		}
		if code != "" {
			run.ErrorCode = code
			run.ErrorMessage = message
			results = append(results, run)
			continue
		}
		summary, ok := findCheckpoint5SearchSummary(items)
		if !ok {
			run.ErrorCode = "CHECKPOINT5_SUMMARY_MISSING"
			run.ErrorMessage = "the search output had no summary item"
			results = append(results, run)
			continue
		}
		run.OK = true
		run.ReadBytes = &summary.ReadBytes
		run.ScannedCount = &summary.ScannedCount
		run.MatchedCount = &summary.MatchedCount
		run.ReturnedCount = &summary.ReturnedCount
		truncated := summary.Truncated
		run.Truncated = &truncated
		applied := summary.Pushdown.Applied
		run.PushdownApplied = &applied
		if summary.Pushdown.URL != nil {
			run.PushdownURL = *summary.Pushdown.URL
		}
		if summary.Pushdown.Reason != nil {
			run.PushdownReason = *summary.Pushdown.Reason
		}
		results = append(results, run)
	}
	return results
}

// runDetailScenario 灌入小/大正文记录后测量 detail。
func (s *checkpoint5ScenarioRun) runDetailScenario(ctx context.Context) error {
	seedStarted := time.Now()
	s.report.Seed = s.seedDetailRecords(ctx)
	s.report.Seed.DurationMs = time.Since(seedStarted).Milliseconds()
	if err := sleepCtx(ctx, 500*time.Millisecond); err != nil {
		return err
	}
	trafficIDs := make([]string, len(s.plan.Details))
	for index, detail := range s.plan.Details {
		id, err := s.findTrafficID(ctx, detail.Path)
		if err != nil {
			s.addError("traffic id for %q: %v", detail.Path, err)
			continue
		}
		trafficIDs[index] = id
	}
	s.startCollector(ctx)
	s.windowStart = time.Now()
	for index, detail := range s.plan.Details {
		var runs []Checkpoint5DetailRun
		if trafficIDs[index] == "" {
			// 没有 ID 就没法测；错误已经记录，报告里保留一条 0 次运行的用例。
			s.report.Details = append(s.report.Details,
				SummarizeCheckpoint5DetailCase(detail, "", nil))
			continue
		}
		runs = s.measureDetail(ctx, trafficIDs[index], s.options.DetailRuns)
		s.report.Details = append(s.report.Details,
			SummarizeCheckpoint5DetailCase(detail, trafficIDs[index], runs))
		if ctx.Err() != nil {
			break
		}
	}
	s.windowEnd = time.Now()
	s.stopCollector()
	return nil
}

// seedDetailRecords 按 detail 用例灌入记录（每条大小不同，因此不用 SeedSpec）。
func (s *checkpoint5ScenarioRun) seedDetailRecords(ctx context.Context) SeedReport {
	report := SeedReport{TargetRecords: len(s.plan.Details)}
	if len(s.plan.Details) == 0 {
		return report
	}
	var sizes []string
	for _, detail := range s.plan.Details {
		sizes = append(sizes, fmt.Sprintf("%d B", detail.BodyBytes))
		body := buildBody("", detail.BodyBytes)
		status, err := s.traffic.send(ctx, detail.Method(), detail.Path, "", body)
		if err != nil || status != 200 {
			report.Errors++
			if err != nil {
				report.Note = compactReason(err.Error())
			} else {
				report.Note = fmt.Sprintf("backend returned %d for %s", status, detail.Path)
			}
			continue
		}
		report.Sent++
	}
	if report.Errors == 0 {
		report.Note = "mixed body sizes: " + strings.Join(sizes, ", ")
	}
	return report
}

// findTrafficID 用 search 找回一条记录的 traffic ID。
//
// 不读 Whistle 私有 API：search 是产品命令，返回的 trafficId 就是 detail 接受的 opaque ID。
func (s *checkpoint5ScenarioRun) findTrafficID(ctx context.Context, path string) (string, error) {
	args := []string{"traffic", "search", path, "--limit", "10", "--format", "json"}
	result, err := s.r.runCLI(ctx, 120*time.Second, []string{"W2X_SESSION=" + s.info.ID}, args...)
	if err != nil {
		return "", err
	}
	items, code, message, decodeErr := decodeCheckpoint5SearchOutput(result)
	if decodeErr != nil {
		return "", decodeErr
	}
	if code != "" {
		return "", fmt.Errorf("search failed with %s: %s", code, message)
	}
	for _, item := range items {
		if item.Traffic == nil || item.Traffic.TrafficID == "" {
			continue
		}
		if strings.Contains(item.Traffic.Selected.Summary.URL, path) {
			return item.Traffic.TrafficID, nil
		}
	}
	return "", fmt.Errorf("no traffic item has a URL containing %q", path)
}

// measureDetail 重复执行一条 detail 并记录每次运行事实。
func (s *checkpoint5ScenarioRun) measureDetail(ctx context.Context, trafficID string, runs int) []Checkpoint5DetailRun {
	results := make([]Checkpoint5DetailRun, 0, runs)
	for index := 1; index <= runs; index++ {
		if ctx.Err() != nil {
			break
		}
		args := []string{"traffic", "detail", trafficID, "--format", "json"}
		started := time.Now()
		result, err := s.r.runCLI(ctx, 120*time.Second, []string{"W2X_SESSION=" + s.info.ID}, args...)
		elapsed := float64(time.Since(started)) / float64(time.Millisecond)
		run := Checkpoint5DetailRun{Index: index, DurationMs: elapsed, ExitCode: result.ExitCode}
		if err != nil {
			run.ErrorCode = "HARNESS_RUN_FAILED"
			run.ErrorMessage = compactReason(err.Error())
			results = append(results, run)
			continue
		}
		data, code, message, decodeErr := decodeCheckpoint5UnaryData(result)
		if decodeErr != nil {
			run.ErrorCode = "CHECKPOINT5_DECODE_FAILED"
			run.ErrorMessage = compactReason(decodeErr.Error())
			results = append(results, run)
			continue
		}
		if code != "" {
			run.ErrorCode = code
			run.ErrorMessage = message
			results = append(results, run)
			continue
		}
		var item struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal(data, &item); err != nil {
			run.ErrorCode = "CHECKPOINT5_DECODE_FAILED"
			run.ErrorMessage = compactReason(err.Error())
			results = append(results, run)
			continue
		}
		run.OK = true
		run.State = item.State
		results = append(results, run)
	}
	return results
}

// runSoak 反复启动/交付/取消 wait，并按间隔采样资源。
func (s *checkpoint5ScenarioRun) runSoak(ctx context.Context) error {
	soak := s.plan.Soak
	s.noise = startNoise(ctx, s.traffic, &soak.Noise, s.r.opts.NoiseScale)
	s.startCollector(ctx)
	s.windowStart = time.Now()
	deadline := s.windowStart.Add(soak.Duration)
	report := &Checkpoint5SoakReport{Samples: []Checkpoint5SoakSample{}, FailureSamples: []string{}}
	var lastSample time.Time
	index := 0
	for ctx.Err() == nil && time.Now().Before(deadline) {
		index++
		cycleStart := time.Now()
		wantSample := lastSample.IsZero() || time.Since(lastSample) >= soak.SampleInterval
		cycle, sample, fact := s.runSoakCycle(ctx, index, soak, wantSample)
		report.Cycles++
		if cycle.Delivered {
			report.DeliveredCycles++
		}
		if cycle.CancelledByHarness {
			report.CancelledCycles++
		}
		if cycle.Delivered && !cycle.CancelledByHarness {
			report.NaturalExitCycles++
		}
		if failure := cycleFailure(cycle); failure != "" {
			report.CycleFailures++
			if len(report.FailureSamples) < 5 {
				report.FailureSamples = append(report.FailureSamples, failure)
			}
		}
		s.waitFacts = append(s.waitFacts, fact)
		if sample != nil {
			report.Samples = append(report.Samples, *sample)
			lastSample = time.Now()
		}
		if next := cycleStart.Add(soak.Cycle); time.Now().Before(next) {
			if err := sleepCtx(ctx, time.Until(next)); err != nil {
				break
			}
		}
	}
	report.Stability = AssessCheckpoint5SoakStability(*report)
	s.report.Soak = report
	s.windowEnd = time.Now()
	s.stopNoise()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return nil
}

// runSoakCycle 执行一轮 wait 生命周期并（可选）采样。
//
// 每轮用 --count 2 启动 wait、只发送 1 个目标：wait 交付该目标后仍然存活，随后由 harness 发
// SIGTERM 取消。这样既覆盖真实交付路径，也覆盖取消清理路径，而不是让 wait 交付后自然退出。
func (s *checkpoint5ScenarioRun) runSoakCycle(ctx context.Context, index int, soak *SoakSpec, wantSample bool) (Checkpoint5SoakCycle, *Checkpoint5SoakSample, WaitCleanupFact) {
	cycle := Checkpoint5SoakCycle{Index: index, StartedAt: FormatTime(time.Now())}
	token := randomToken(8)
	path := "/bench/soak/" + token
	timeout := 2 * soak.Cycle
	if timeout < 5*time.Second {
		timeout = 5 * time.Second
	}
	spec := WaitSpec{
		Label:   fmt.Sprintf("cycle-%d", index),
		Filter:  soak.FilterPrefix + "/" + token,
		Count:   2,
		Timeout: timeout,
	}
	started := time.Now()
	wait, err := startWaitProcess(ctx, s.r, s.registry, s.collector, s.info.ID, spec)
	if err != nil {
		cycle.Note = compactReason(err.Error())
		return cycle, nil, WaitCleanupFact{Label: spec.Label}
	}
	ready := false
	select {
	case <-wait.readyCh:
		ready = true
	case <-wait.done:
	case <-time.After(s.r.opts.ReadyTimeout):
	case <-ctx.Done():
	}
	var sample *Checkpoint5SoakSample
	if ready {
		readyMs := time.Since(started).Milliseconds()
		cycle.ReadyMs = &readyMs
		if err := s.sendSoakTarget(ctx, token, path); err != nil {
			cycle.Note = "target: " + compactReason(err.Error())
		}
		cycle.Delivered = s.waitForSoakDelivery(ctx, wait, deliveryTimeout(soak))
		if wantSample {
			value := s.sampleSoak(ctx, wait)
			sample = &value
		}
	}
	wait.terminate()
	cycle, fact := s.finishSoakCycle(cycle, wait, spec)
	return cycle, sample, fact
}

// finishSoakCycle 等待进程收尾并把退出事实写进 cycle。
func (s *checkpoint5ScenarioRun) finishSoakCycle(cycle Checkpoint5SoakCycle, wait *waitProcess, spec WaitSpec) (Checkpoint5SoakCycle, WaitCleanupFact) {
	select {
	case <-wait.done:
	case <-time.After(15 * time.Second):
		wait.terminate()
		<-wait.done
	}
	final := wait.finalReport()
	cycle.ExitCode = final.ExitCode
	cycle.Reaped = final.Reaped
	cycle.CancelledByHarness = final.TerminatedByHarness
	if final.Error != nil {
		cycle.ErrorCode = final.Error.Code
	}
	if final.Latency.Count > 0 {
		deliveryMs := int64(floatPtrValue(final.Latency.P50Ms))
		cycle.DeliveryMs = &deliveryMs
	}
	remaining := remainingObserverStateFiles(s.observerDirectory, final.ObservationID)
	cycle.StateFileDeleted = len(remaining) == 0
	fact := WaitCleanupFact{
		Label:               spec.Label,
		Exited:              final.ExitCode != nil,
		Reaped:              final.Reaped,
		ExitCode:            final.ExitCode,
		RemainingStateFiles: remaining,
	}
	return cycle, fact
}

// deliveryTimeout 返回一轮里等待“目标被 wait 交付”的上限。
func deliveryTimeout(soak *SoakSpec) time.Duration {
	timeout := soak.Cycle / 2
	if timeout < 3*time.Second {
		timeout = 3 * time.Second
	}
	return timeout
}

// waitForSoakDelivery 轮询等待 wait 输出至少一条 traffic item。
func (s *checkpoint5ScenarioRun) waitForSoakDelivery(ctx context.Context, wait *waitProcess, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if wait.deliveredCount() > 0 {
			return true
		}
		select {
		case <-wait.done:
			return wait.deliveredCount() > 0
		case <-ctx.Done():
			return false
		case <-time.After(100 * time.Millisecond):
		}
	}
	return wait.deliveredCount() > 0
}

// sendSoakTarget 发送 soak 的目标请求，并把发送时刻登记到 registry。
func (s *checkpoint5ScenarioRun) sendSoakTarget(ctx context.Context, token, path string) error {
	s.registry.record(token, targetSend{At: time.Now(), Wait: "soak", Path: path})
	requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	status, err := s.traffic.send(requestCtx, "GET", path, token, nil)
	if err != nil {
		s.registry.fail(token, err)
		return err
	}
	if status != 200 {
		err := fmt.Errorf("backend returned %d", status)
		s.registry.fail(token, err)
		return err
	}
	return nil
}

// sampleSoak 采样 Whistle 与当轮 wait 的资源事实。
func (s *checkpoint5ScenarioRun) sampleSoak(ctx context.Context, wait *waitProcess) Checkpoint5SoakSample {
	at := time.Now()
	sample := Checkpoint5SoakSample{At: FormatTime(at)}
	if !s.windowStart.IsZero() {
		sample.ElapsedSeconds = at.Sub(s.windowStart).Seconds()
	}
	waitPID := 0
	if wait != nil {
		waitPID = wait.processID()
	}
	pids := []int{s.info.APIPID}
	if waitPID > 0 {
		pids = append(pids, waitPID)
	}
	if rows, err := sampleProcessRows(ctx, s.r.sampler, pids); err == nil {
		for _, row := range rows {
			if !row.Present {
				continue
			}
			switch row.PID {
			case s.info.APIPID:
				rss := row.RSSBytes
				cpu := row.CPUMs
				sample.WhistleRSSBytes = &rss
				sample.WhistleCPUMs = &cpu
			default:
				rss := row.RSSBytes
				sample.WaitRSSBytes = &rss
			}
		}
	}
	if fds, err := sampleOpenFDs(ctx, s.info.APIPID); err == nil {
		sample.WhistleFDs = fds
	}
	if waitPID > 0 {
		if fds, err := sampleOpenFDs(ctx, waitPID); err == nil {
			sample.WaitFDs = fds
		}
		if observationID := wait.observationID(); observationID != "" {
			if state, ok := s.collector.observerStates()[observationID]; ok {
				sample.WaitGoroutines = state.Self.Goroutines
			}
		}
	}
	stats, err := s.r.runSessionStats(ctx, s.info.ID)
	if err != nil {
		sample.StatsOK = false
		sample.StatsError = compactReason(err.Error())
	} else {
		sample.StatsOK = true
		if stats.Whistle.ProcessCount > 0 {
			value := stats.Whistle.ProcessCount
			sample.WhistleProcessCount = &value
		}
	}
	return sample
}

// seed 按配置灌入记录。
//
// 并发有界（默认 8）、单条最多重试一次：灌数据是测量前提，静默少写记录会让 readBytes/scannedCount
// 与“缓存 N 条”的标签不符。失败数写进报告并记一条 finding，不把整轮跑判成失败（数值仍然描述了实际
// 缓存内容）。
func (s *checkpoint5ScenarioRun) seed(ctx context.Context, spec SeedSpec, records int) SeedReport {
	report := SeedReport{TargetRecords: records, BodyBytes: spec.BodyBytes}
	if records <= 0 {
		return report
	}
	concurrency := spec.Concurrency
	if concurrency <= 0 {
		concurrency = 8
	}
	var sent, failed atomic.Int64
	sem := make(chan struct{}, concurrency)
	var waitGroup sync.WaitGroup
	for index := 0; index < records; index++ {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			index = records
			continue
		}
		waitGroup.Add(1)
		go func(index int) {
			defer waitGroup.Done()
			defer func() { <-sem }()
			path := Checkpoint5SeedPath(spec, index)
			body := buildBody(spec.BodyMarker, spec.BodyBytes)
			for attempt := 0; attempt < 2; attempt++ {
				if ctx.Err() != nil {
					break
				}
				requestCtx, cancel := context.WithTimeout(ctx, 180*time.Second)
				status, err := s.traffic.send(requestCtx, spec.Method, path, "", body)
				cancel()
				if err == nil && status == 200 {
					sent.Add(1)
					return
				}
			}
			failed.Add(1)
		}(index)
	}
	waitGroup.Wait()
	report.Sent = sent.Load()
	report.Errors = failed.Load()
	if report.Errors > 0 {
		report.Note = fmt.Sprintf("%d records could not be written; the cache content is smaller than the target", report.Errors)
	}
	return report
}

// startCollector 启动共享采样器。
func (s *checkpoint5ScenarioRun) startCollector(ctx context.Context) {
	if s.collector == nil || s.collectorStarted {
		return
	}
	s.collector.start(ctx)
	s.collectorStarted = true
}

// stopCollector 停止共享采样器并补一次最终采样。
func (s *checkpoint5ScenarioRun) stopCollector() {
	if s.collector == nil || !s.collectorStarted {
		return
	}
	s.collector.stop()
	s.collectorStarted = false
}

// stopNoise 幂等地停止背景噪声。
func (s *checkpoint5ScenarioRun) stopNoise() {
	if s.noise == nil || s.noiseStopped {
		return
	}
	s.noise.Stop()
	s.noiseStopped = true
}

// stopAll 幂等地停止当前阶段仍在运行的东西。
func (s *checkpoint5ScenarioRun) stopAll() {
	if s.cancel != nil {
		s.cancel()
	}
	s.stopNoise()
	s.stopCollector()
	if s.fixture != nil {
		s.fixture.Close()
	}
}

// addError 记录一条场景错误。
func (s *checkpoint5ScenarioRun) addError(format string, args ...any) {
	s.report.Errors = append(s.report.Errors, fmt.Sprintf(format, args...))
}

// counterAvailable 表示首末两次 Whistle 侧计数都可读。
func (s *checkpoint5ScenarioRun) counterAvailable() bool {
	return s.counterStartErr == nil && s.counterEndErr == nil &&
		s.counterStart.Available && s.counterEnd.Available
}

// facts 返回不变量判定需要的场景事实。
func (s *checkpoint5ScenarioRun) facts() Checkpoint5ScenarioFacts {
	return Checkpoint5ScenarioFacts{
		ID:                      s.plan.ID,
		RequiresZeroGetData:     s.plan.ID == Scenario5BackgroundOnly,
		GetDataCounterAvailable: s.counterAvailable(),
		GetDataDelta:            s.report.GetData.WhistleSideDelta,
		// soak 计划了 wait；即使它一轮都没跑起来（例如启动即失败），也必须判定“wait 收尾”不变量，
		// 否则空 soak 会以“没有 wait”为由跳过检查。
		HasWaits: len(s.waitFacts) > 0 || (s.plan.Soak != nil),
		Waits:    s.waitFacts,
		Cleanup:  s.report.Cleanup,
	}
}

// finalize 把采样、计数与发现组装进报告。
func (s *checkpoint5ScenarioRun) finalize() {
	s.report.FinishedAt = FormatTime(time.Now())
	if !s.windowStart.IsZero() && !s.windowEnd.IsZero() {
		s.report.DurationMs = s.windowEnd.Sub(s.windowStart).Milliseconds()
	}
	if s.collector != nil {
		s.report.SessionStats = s.collector.aggregate()
		if s.info != nil {
			s.report.Whistle = SummarizeProcess(s.collector.samples(), s.info.APIPID)
		}
		s.report.LoadAverage = s.collector.loadAverage()
	}
	if s.fixture != nil {
		s.report.Noise.BackendRequests = s.fixture.Requests()
		// search/detail 场景的 fixture 只接收灌数据请求；把实际到达数写进 seed 事实，读者才能核对
		// “缓存里应有 N 条”与 readBytes/scannedCount 是否自洽。
		if s.report.Seed.TargetRecords > 0 {
			s.report.Seed.BackendRequests = s.fixture.Requests()
		}
	}
	if s.noise != nil {
		s.report.Noise.Requests = s.noise.Requests()
		s.report.Noise.Errors = s.noise.Failures()
	}
	var observerPolls int64
	if s.report.SessionStats.ObserverTotals != nil {
		observerPolls = s.report.SessionStats.ObserverTotals.Polls
	}
	s.report.GetData = buildGetDataReport(s.counterStart, s.counterStartErr, s.counterEnd, s.counterEndErr,
		observerPolls, "; observer polls come from the last session stats sample")
	s.collectFindings()
	if len(s.report.Errors) > 0 {
		s.report.Status = "failed"
		s.report.Reason = s.report.Errors[0]
	}
}

// collectFindings 把需要复核但不算失败的事实写进报告。
func (s *checkpoint5ScenarioRun) collectFindings() {
	if s.report.Seed.Errors > 0 {
		s.report.Findings = append(s.report.Findings, Finding{
			Title: "seed workload was incomplete",
			Detail: fmt.Sprintf("%d of %d records could not be written; readBytes/scannedCount describe the actual cache content",
				s.report.Seed.Errors, s.report.Seed.TargetRecords),
			Evidence: "scenario.seed.errors",
		})
	}
	if s.report.SessionStats.Failures > 0 {
		detail := fmt.Sprintf("%d of %d session stats calls failed; sessionStats aggregates only successful samples",
			s.report.SessionStats.Failures, s.report.SessionStats.total())
		if len(s.report.SessionStats.FailureReasons) > 0 {
			detail += "; reasons: " + strings.Join(s.report.SessionStats.FailureReasons, " | ")
		}
		s.report.Findings = append(s.report.Findings, Finding{
			Title:    "session stats sampling failures",
			Detail:   detail,
			Evidence: "scenario.sessionStats.failures",
		})
	}
	if s.report.SessionStats.Canceled > 0 {
		s.report.Findings = append(s.report.Findings, Finding{
			Title: "session stats sample cancelled by the end of the measurement window",
			Detail: fmt.Sprintf("%d in-flight session stats call(s) were cancelled when the window closed; "+
				"they are counted separately from failures", s.report.SessionStats.Canceled),
			Evidence: "scenario.sessionStats.canceled",
		})
	}
	if s.report.Soak != nil && s.report.Soak.CycleFailures > 0 {
		s.report.Findings = append(s.report.Findings, Finding{
			Title:    "soak cycles with lifecycle problems",
			Detail:   fmt.Sprintf("%d of %d cycles did not deliver or clean up as expected", s.report.Soak.CycleFailures, s.report.Soak.Cycles),
			Evidence: "scenario.soak.cycleFailures",
		})
	}
}

// cycleFailure 返回一轮 soak 的问题描述；空串表示这一轮正常。
func cycleFailure(cycle Checkpoint5SoakCycle) string {
	label := fmt.Sprintf("cycle %d", cycle.Index)
	switch {
	case cycle.ReadyMs == nil:
		return label + ": the wait never reported ready"
	case !cycle.Delivered:
		return label + ": the target was not delivered before cancellation"
	case !cycle.Reaped || cycle.ExitCode == nil:
		return label + ": the wait did not exit and get reaped"
	case !cycle.StateFileDeleted:
		return label + ": the observer state file was not removed"
	case cycle.CancelledByHarness && cycle.ErrorCode != "CLI_COMMAND_CANCELLED":
		return label + ": SIGTERM ended with " + fallback(cycle.ErrorCode, "no stable error code")
	}
	if cycle.Note != "" {
		return label + ": " + cycle.Note
	}
	return ""
}

// decodeCheckpoint5SearchOutput 解码 search 的 JSON 聚合输出。
//
// 成功时 data 是 traffic item + summary item 的数组；失败时返回稳定错误码与消息（不把失败伪装成
// “0 条结果”，否则延迟统计会把失败当成极快的一次运行）。
func decodeCheckpoint5SearchOutput(result cliRun) ([]checkpoint5SearchItem, string, string, error) {
	data, code, message, err := decodeCheckpoint5UnaryData(result)
	if err != nil || code != "" {
		return nil, code, message, err
	}
	var items []checkpoint5SearchItem
	if err := json.Unmarshal(data, &items); err != nil {
		return nil, "", "", fmt.Errorf("decode search items: %w", err)
	}
	return items, "", "", nil
}

// decodeCheckpoint5UnaryData 解码 unary/聚合 envelope 的 data 或稳定错误码。
func decodeCheckpoint5UnaryData(result cliRun) (json.RawMessage, string, string, error) {
	stdout := strings.TrimSpace(result.Stdout)
	stderr := strings.TrimSpace(result.Stderr)
	text := stdout
	if text == "" {
		text = stderr
	}
	var envelope struct {
		OK    bool            `json:"ok"`
		Data  json.RawMessage `json:"data"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(text), &envelope); err != nil {
		return nil, "", "", fmt.Errorf("no JSON envelope (exit %d): %v; stdout=%s; stderr=%s",
			result.ExitCode, err, stdout, stderr)
	}
	if !envelope.OK || result.ExitCode != 0 {
		code, message := "", ""
		if envelope.Error != nil {
			code, message = envelope.Error.Code, envelope.Error.Message
		}
		if code == "" {
			code = "CHECKPOINT5_UNKNOWN_ERROR"
		}
		return nil, code, compactReason(message), nil
	}
	return envelope.Data, "", "", nil
}

// checkpoint5SearchItem 是 search 输出的一条 item（traffic 或 summary）。
type checkpoint5SearchItem struct {
	ItemType string `json:"itemType"`
	Traffic  *struct {
		TrafficID string `json:"trafficId"`
		Selected  struct {
			Summary struct {
				URL string `json:"url"`
			} `json:"summary"`
		} `json:"selected"`
	} `json:"traffic"`
	Summary *checkpoint5SearchSummary `json:"summary"`
}

// checkpoint5SearchSummary 是 search summary 的子集。
type checkpoint5SearchSummary struct {
	ScannedCount  int   `json:"scannedCount"`
	MatchedCount  int   `json:"matchedCount"`
	ReturnedCount int   `json:"returnedCount"`
	Truncated     bool  `json:"truncated"`
	ReadBytes     int64 `json:"readBytes"`
	Pushdown      struct {
		Applied bool    `json:"applied"`
		URL     *string `json:"url"`
		Reason  *string `json:"reason"`
	} `json:"pushdown"`
}

// findCheckpoint5SearchSummary 在 items 里找唯一的 summary item。
func findCheckpoint5SearchSummary(items []checkpoint5SearchItem) (checkpoint5SearchSummary, bool) {
	for _, item := range items {
		if item.ItemType == "summary" && item.Summary != nil {
			return *item.Summary, true
		}
	}
	return checkpoint5SearchSummary{}, false
}
