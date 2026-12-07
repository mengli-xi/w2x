//go:build unix && benchmark

package checkpoint4

// 本文件是采集正确性 harness 的真实进程编排（只有 Unix-like 平台实现）。
//
// 复用检查点 4/5 的编排水位而不是复制一份：
//   - 隔离 HOME/WHISTLE_PATH、Whistle 副本插桩、`w2x` 子进程与 envelope 解码：`runner`；
//   - Session 建立/kill 与残留检查：`runner.newSession` / `runner.killSession`；
//   - 经代理的 HTTP 客户端：`newTrafficClient`（显式 Proxy，不读环境代理变量）；
//   - 真实 `traffic wait` 子进程：`waitProcess`；
//   - 报告原子写：`writeFileAtomic`。
//
// 本文件自己的编排只做正确性需要的部分：带真值账本的 fixture、按账本发送、把 CLI 输出喂给比较器。
//
// 安全边界与检查点 4 相同：只用临时 HOME/WHISTLE_PATH/workspace，只停止自己启动的子进程（Whistle
// 只走 `session kill`），只访问本机 fixture，不改设备代理与系统证书。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"w2x/internal/process"
	"w2x/internal/whistle/proc"
)

// RunCorrectness 执行一次采集正确性 harness 运行并写出报告。
//
// 失败语义：参数/环境错误在启动任何进程前返回；任何场景的对账不一致、场景错误、不变量失败或
// harness 自身错误都会写入报告并返回非零 error。失败时保留临时目录便于复核。
func RunCorrectness(ctx context.Context, options CorrectnessOptions) (runErr error) {
	opts, err := options.withCorrectnessDefaults()
	if err != nil {
		return err
	}
	if opts.PlanOnly {
		return WriteCorrectnessPlan(opts)
	}
	root, err := prepareRoot(opts.Root)
	if err != nil {
		return err
	}
	r := &runner{
		name:      "correctness",
		opts:      Options{Smoke: opts.Smoke, KeepRoot: opts.KeepRoot, LogWriter: opts.LogWriter},
		log:       opts.LogWriter,
		root:      root,
		home:      filepath.Join(root, "home"),
		whistle:   filepath.Join(root, "whistle-data"),
		workspace: filepath.Join(root, "workspace"),
		counter:   filepath.Join(root, "getdata-counter"),
		identity:  process.New(process.Options{}),
		sampler:   &proc.PSSampler{},
	}
	report := newCorrectnessReport(opts)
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
		if err := WriteCorrectnessReport(opts.OutPath, report); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("correctness: write report: %w", err))
		}
		if err := writeCorrectnessMarkdown(opts.MarkdownPath, report); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("correctness: write markdown: %w", err))
		}
		if opts.KeepRoot || runErr != nil {
			r.logf("temporary root preserved for inspection: %s", root)
			return
		}
		if err := os.RemoveAll(root); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("correctness: remove temporary root: %w", err))
		}
	}()

	// 复用检查点 4 的环境准备：/bin/ps 可用性、临时目录、Whistle 副本插桩、Node 解析与隔离环境。
	r.opts = correctnessRunnerOptions(opts)
	if err := r.prepare(ctx); err != nil {
		return err
	}
	report.Environment = r.environment

	openQuestions := make([]CorrectnessExpectedDifference, 0)
	for _, scenario := range SelectCorrectnessScenarios(opts.Scenarios) {
		scenarioReport, invariants, differences := r.runCorrectnessScenario(ctx, opts, scenario)
		report.Scenarios = append(report.Scenarios, scenarioReport)
		report.Invariants = append(report.Invariants, invariants...)
		report.Findings = append(report.Findings, scenarioReport.Findings...)
		openQuestions = append(openQuestions, differences...)
		if scenarioReport.Status == "failed" {
			r.logf("scenario %s failed: %s", scenario.ID, scenarioReport.Reason)
		}
	}
	report.OpenQuestions = BuildCorrectnessOpenQuestions(openQuestions)
	// 进程内 goroutine/FD 回基线由 make check 覆盖；跨进程 harness 不能伪造 pass。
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
		return errors.New("correctness: hard gate failed: " + strings.Join(failures, "; "))
	}
	return nil
}

// correctnessRunnerOptions 把正确性参数映射成共享 runner 需要的通用参数。
func correctnessRunnerOptions(options CorrectnessOptions) Options {
	return Options{
		Binary:         options.Binary,
		WhistlePackage: options.WhistlePackage,
		NodeBin:        options.NodeBin,
		Root:           options.Root,
		Smoke:          options.Smoke,
		KeepRoot:       options.KeepRoot,
		KillTimeout:    options.KillTimeout,
		NoiseScale:     options.NoiseScale,
		LogWriter:      options.LogWriter,
		Today:          options.Today,
	}
}

// newCorrectnessReport 构造报告骨架。
func newCorrectnessReport(options CorrectnessOptions) CorrectnessReport {
	status := StatusFull
	if options.Smoke {
		status = StatusSmoke
	}
	return CorrectnessReport{
		SchemaVersion: CorrectnessReportSchemaVersion,
		Kind:          CorrectnessReportKind,
		Status:        status,
		StartedAt:     FormatTime(time.Now()),
		Environment: Environment{
			Platform:  "",
			GoVersion: "",
			Notes:     defaultCorrectnessMetricNotes(),
		},
		Parameters:          correctnessParameters(options),
		Scenarios:           []CorrectnessScenarioReport{},
		Coverage:            CorrectnessCoverageMatrix(),
		ExpectedDifferences: CorrectnessDefaultExpectedDifferences(),
		Invariants:          []Invariant{},
		Findings:            []Finding{},
		OpenQuestions:       []CorrectnessOpenQuestion{},
		Limitations:         defaultCorrectnessLimitations(),
	}
}

// correctnessFixtureServer 是带真值账本的 fixture。
type correctnessFixtureServer struct {
	listener net.Listener
	server   *http.Server
	plan     *CorrectnessFixturePlan
	origin   string
}

// startCorrectnessFixture 在 127.0.0.1:0 上启动 fixture。
func startCorrectnessFixture(recorder *CorrectnessRecorder) (*correctnessFixtureServer, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("correctness: listen fixture: %w", err)
	}
	plan, err := NewCorrectnessFixturePlan(nil, "", recorder)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	origin := "http://" + listener.Addr().String()
	plan.SetOrigin(origin)
	server := &http.Server{
		Handler:           newCorrectnessFixtureHandler(plan),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = server.Serve(listener) }()
	return &correctnessFixtureServer{listener: listener, server: server, plan: plan, origin: origin}, nil
}

// Close 关闭 fixture。
func (f *correctnessFixtureServer) Close() {
	if f == nil || f.server == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = f.server.Shutdown(ctx)
	_ = f.listener.Close()
}

// correctnessScenarioRun 是一个场景运行期间的可变状态。
type correctnessScenarioRun struct {
	r        *runner
	options  CorrectnessOptions
	scenario CorrectnessScenario
	report   CorrectnessScenarioReport

	info     *sessionInfo
	fixture  *correctnessFixtureServer
	recorder *CorrectnessRecorder
	client   *http.Client

	runToken          string
	cases             []CorrectnessCase
	waits             []*waitProcess
	waitFacts         []WaitCleanupFact
	noise             *correctnessNoise
	observerDirectory string

	sent           atomic.Int64
	fixtureKnown   int64
	fixtureUnknown int64
	uncertainDiffs []CorrectnessExpectedDifference
}

// runCorrectnessScenario 执行一个场景并返回报告、不变量与待确认差异。
func (r *runner) runCorrectnessScenario(ctx context.Context, options CorrectnessOptions,
	scenario CorrectnessScenario,
) (scenarioReport CorrectnessScenarioReport, invariants []Invariant,
	uncertain []CorrectnessExpectedDifference,
) {
	run := &correctnessScenarioRun{
		r:        r,
		options:  options,
		scenario: scenario,
		recorder: NewCorrectnessRecorder(),
	}
	run.report = CorrectnessScenarioReport{
		ID:               scenario.ID,
		Title:            scenario.Title,
		Description:      scenario.Description,
		Expected:         scenario.Expected,
		Status:           "ok",
		StartedAt:        FormatTime(time.Now()),
		RequestCacheSize: scenario.RequestCacheSize,
		Checks:           []CorrectnessCheck{},
		Diffs:            []CorrectnessDiff{},
		Findings:         []Finding{},
	}
	r.logf("scenario %s: starting", scenario.ID)
	start := time.Now()
	if load, err := loadAverage(ctx); err == nil && load != nil {
		run.report.LoadAverage.Start = load
	}

	var scenarioErr error
	defer func() {
		// 先停 wait/噪声，再做 session kill；顺序反了会让 wait 在 Session 停止后报 SESSION_* 失败，
		// 掩盖真正的对账结论。
		run.stopWaits()
		run.stopNoise()
		if run.fixture != nil {
			run.fixture.Close()
		}
		killCtx, cancel := context.WithTimeout(context.Background(), r.opts.KillTimeout+10*time.Second)
		run.report.Cleanup = r.killSession(killCtx, run.info)
		cancel()
		run.finalize(scenarioErr, time.Since(start))
		scenarioReport = run.report
		invariants = run.invariants()
		uncertain = run.uncertainDiffs
	}()

	if err := run.execute(ctx); err != nil {
		scenarioErr = err
		run.report.Status = "failed"
		run.report.Reason = err.Error()
	}
	return
}

// execute 走完场景生命周期。
func (s *correctnessScenarioRun) execute(ctx context.Context) error {
	info, err := s.r.newSession(ctx, Scenario{ID: "corr-" + s.scenario.ID, RequestCacheSize: s.scenario.RequestCacheSize})
	if err != nil {
		return fmt.Errorf("session new: %w", err)
	}
	s.info = info
	s.observerDirectory, _ = s.r.paths.ObserversDirectory(info.ID)
	fixture, err := startCorrectnessFixture(s.recorder)
	if err != nil {
		return err
	}
	s.fixture = fixture
	// 经代理的客户端：禁用自动重定向（301 必须作为一个记录被观察），并显式设置 Proxy。
	base := newTrafficClient(info.Port, fixture.origin)
	base.client.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}
	base.client.Timeout = s.options.CommandTimeout
	s.client = base.client
	s.runToken = "c" + randomToken(4)
	s.report.Measured = true

	switch s.scenario.ID {
	case ScenarioCorrectnessSearch:
		return s.runSearchFidelity(ctx)
	case ScenarioCorrectnessCleanup:
		return s.runCacheCleanup(ctx)
	case ScenarioCorrectnessWait:
		return s.runWaitAccuracy(ctx)
	case ScenarioCorrectnessReplay:
		return s.runDetailReplay(ctx)
	default:
		return fmt.Errorf("correctness: no runner for scenario %q", s.scenario.ID)
	}
}

// registerCases 把账本登记到 fixture，并补齐绝对 URL。
func (s *correctnessScenarioRun) registerCases(cases []CorrectnessCase) error {
	for index := range cases {
		cases[index].Absolute = cases[index].AbsoluteURL(s.fixture.origin)
		if err := s.fixture.plan.Add(cases[index]); err != nil {
			return err
		}
	}
	s.cases = append(s.cases, cases...)
	return nil
}

// sendCase 发送一条账本请求。
func (s *correctnessScenarioRun) sendCase(ctx context.Context, c CorrectnessCase) (int, error) {
	status, err := sendCorrectnessCase(ctx, s.client, c)
	s.sent.Add(1)
	return status, err
}

// sendCorrectnessCase 按账本发送一条请求。
//
// header 用直接写 map 的方式设置：Go 的 Header.Set/Add 会规范化名字，而语料要求覆盖“大小写不同的
// 同名头”。正文用账本里的线上字节（gzip 请求不会被客户端重新压缩）。
func sendCorrectnessCase(ctx context.Context, client *http.Client, c CorrectnessCase) (int, error) {
	var body io.Reader
	if c.WireBody != nil {
		body = bytes.NewReader(c.WireBody)
	}
	request, err := http.NewRequestWithContext(ctx, c.Method, c.Absolute, body)
	if err != nil {
		return 0, err
	}
	if c.WireBody != nil {
		request.ContentLength = int64(len(c.WireBody))
	}
	for _, header := range c.RequestHeaders {
		request.Header[header.Name] = append(request.Header[header.Name], header.Value)
	}
	response, err := client.Do(request)
	if err != nil {
		return 0, err
	}
	defer func() { _ = response.Body.Close() }()
	_, copyErr := io.Copy(io.Discard, io.LimitReader(response.Body, 32<<20))
	if copyErr != nil {
		return response.StatusCode, copyErr
	}
	return response.StatusCode, nil
}

// sendBatch 按并发发送一批账本请求。
//
// abort 形状的传输错误是预期事实（契约 §8），不计入发送失败；其余传输错误记入 errors，由场景判失败。
// 固定数量的 worker 按账本下标顺序领取请求：每条请求一个 goroutine 去抢信号量时，Go 不保证按创建
// 顺序拿到，发送顺序会与下标错位，清理场景就无法用下标判断“被清掉的是最旧的一端”。
func (s *correctnessScenarioRun) sendBatch(ctx context.Context, cases []CorrectnessCase, concurrency int) []string {
	if concurrency <= 0 {
		concurrency = 1
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	failures := make([]string, 0)
	fail := func(message string) {
		mu.Lock()
		failures = append(failures, message)
		mu.Unlock()
	}
	queue := make(chan CorrectnessCase)
	for worker := 0; worker < concurrency; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range queue {
				s.sendBatchCase(ctx, item, fail)
			}
		}()
	}
	for index, item := range cases {
		select {
		case queue <- item:
		case <-ctx.Done():
			for _, skipped := range cases[index:] {
				fail(skipped.ID + ": " + ctx.Err().Error())
			}
			close(queue)
			wg.Wait()
			return failures
		}
	}
	close(queue)
	wg.Wait()
	return failures
}

// sendBatchCase 发送一条账本请求，并把与账本不符的结果交给 fail。
func (s *correctnessScenarioRun) sendBatchCase(ctx context.Context, item CorrectnessCase, fail func(string)) {
	remoteCtx, cancel := context.WithTimeout(ctx, s.options.CommandTimeout)
	defer cancel()
	status, err := s.sendCase(remoteCtx, item)
	if item.Response.Abort {
		// 上游中途断开：客户端读正文时报错是预期结果，只要拿到响应头即可。
		if status != item.Response.Status && !(status == 0 && err != nil) {
			fail(fmt.Sprintf("%s: abort case returned status %d (%v)", item.ID, status, err))
		}
		return
	}
	if err != nil {
		fail(fmt.Sprintf("%s: send: %v", item.ID, err))
		return
	}
	if status != item.Response.Status {
		fail(fmt.Sprintf("%s: status %d, want %d", item.ID, status, item.Response.Status))
	}
}

// stopWaits 幂等地终止本场景的 wait 子进程并收集收尾事实。
func (s *correctnessScenarioRun) stopWaits() {
	for _, wait := range s.waits {
		select {
		case <-wait.done:
		default:
			wait.terminate()
		}
		<-wait.done
		report := wait.finalReport()
		files := remainingObserverStateFiles(s.observerDirectory, report.ObservationID)
		s.waitFacts = append(s.waitFacts, WaitCleanupFact{
			Label:               report.Label,
			Exited:              report.Reaped && report.ExitCode != nil,
			Reaped:              report.Reaped,
			ExitCode:            report.ExitCode,
			RemainingStateFiles: files,
		})
	}
}

// waitForWaitsExit 有界等待所有 wait 自然结束。
func (s *correctnessScenarioRun) waitForWaitsExit(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for _, wait := range s.waits {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("correctness: wait %s did not exit before the deadline", wait.spec.Label)
		}
		select {
		case <-wait.done:
		case <-time.After(remaining):
			return fmt.Errorf("correctness: wait %s did not exit; waited %s", wait.spec.Label, timeout)
		}
	}
	return nil
}

// waitForReady 有界等待全部 wait 的 ready 帧。
func (s *correctnessScenarioRun) waitForReady() error {
	deadline := time.Now().Add(s.options.ReadyTimeout)
	for _, wait := range s.waits {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return fmt.Errorf("correctness: wait %s did not become ready within %s", wait.spec.Label, s.options.ReadyTimeout)
		}
		select {
		case <-wait.readyCh:
		case <-wait.done:
			return fmt.Errorf("correctness: wait %s exited before ready (error=%s)", wait.spec.Label, wait.state.errorCode())
		case <-time.After(remaining):
			return fmt.Errorf("correctness: wait %s did not become ready within %s", wait.spec.Label, s.options.ReadyTimeout)
		}
	}
	return nil
}

// startWait 启动一个真实 wait 子进程。
func (s *correctnessScenarioRun) startWait(ctx context.Context, label, filter string, count int) error {
	wait, err := startWaitProcess(ctx, s.r, newTargetRegistry(), nil, s.info.ID, WaitSpec{
		Label:   label,
		Filter:  filter,
		Count:   count,
		Timeout: s.options.WaitTimeout,
	})
	if err != nil {
		return fmt.Errorf("correctness: start wait %s: %w", label, err)
	}
	s.waits = append(s.waits, wait)
	return nil
}

// waitRun 把一个 wait 子进程折算成比较器输入。
func (s *correctnessScenarioRun) waitRun(wait *waitProcess) CorrectnessWaitRun {
	report := wait.finalReport()
	items := make([]correctnessSearchItemView, 0, len(wait.deliveredItems()))
	for _, delivered := range wait.deliveredItems() {
		items = append(items, correctnessSearchItemView{
			ItemType:  "traffic",
			TrafficID: delivered.TrafficID,
			State:     delivered.State,
			Completeness: struct {
				Complete bool     `json:"complete"`
				Reasons  []string `json:"reasons"`
			}{Complete: delivered.Complete, Reasons: delivered.Reasons},
			Summary: &correctnessSummaryView{
				Method: stringPointerIfNotEmpty(delivered.Method),
				URL:    stringPointerIfNotEmpty(delivered.URL),
				Status: delivered.Status,
			},
		})
	}
	matched, matchedCount, _ := wait.summaryFacts()
	return CorrectnessWaitRun{
		Label:        report.Label,
		Filter:       report.Filter,
		Count:        report.ExpectedItems,
		ExitCode:     report.ExitCode,
		Ready:        report.Ready,
		ErrorCode:    errorCodeOf(report.Error),
		Matched:      matched,
		MatchedCount: matchedCount,
		Items:        items,
	}
}

// errorCodeOf 从报告错误取 code。
func errorCodeOf(report *ErrorReport) string {
	if report == nil {
		return ""
	}
	return report.Code
}

// stopNoise 幂等地停止背景噪声。
func (s *correctnessScenarioRun) stopNoise() {
	if s.noise != nil {
		s.noise.Stop()
		s.noise = nil
	}
}

// finalize 汇总场景报告。
func (s *correctnessScenarioRun) finalize(scenarioErr error, elapsed time.Duration) {
	s.report.FinishedAt = FormatTime(time.Now())
	s.report.DurationMs = elapsed.Milliseconds()
	s.report.Sent = s.sent.Load()
	s.fixtureKnown = s.fixtureKnownCount()
	s.fixtureUnknown = int64(s.recorder.Unknown())
	s.report.FixtureReceived = s.fixtureKnown + s.fixtureUnknown
	s.report.FixtureUnknown = s.fixtureUnknown
	for _, check := range s.report.Checks {
		for _, diff := range check.Diffs {
			if diff.At == "" {
				diff.At = check.ObservedAt
				diff.LoadAverage = check.LoadAverage
			}
			s.report.Diffs = append(s.report.Diffs, diff)
		}
		for _, difference := range check.ExpectedDifferences {
			if difference.Uncertain {
				s.uncertainDiffs = append(s.uncertainDiffs, difference)
			}
		}
	}
	if s.report.Checks == nil {
		s.report.Checks = []CorrectnessCheck{}
	}
	if s.report.Diffs == nil {
		s.report.Diffs = []CorrectnessDiff{}
	}
	if scenarioErr != nil {
		s.report.Status = "failed"
		s.report.Reason = scenarioErr.Error()
		return
	}
	if len(s.report.Diffs) > 0 {
		s.report.Status = "failed"
		s.report.Reason = fmt.Sprintf("%d unexplained reconciliation difference(s); first: %s %s expected %q actual %q",
			len(s.report.Diffs), s.report.Diffs[0].CaseID+s.report.Diffs[0].Label,
			s.report.Diffs[0].Field, s.report.Diffs[0].Expected, s.report.Diffs[0].Actual)
		return
	}
	s.report.Status = "ok"
}

// fixtureKnownCount 返回 fixture 侧能关联到账本的到达数。
func (s *correctnessScenarioRun) fixtureKnownCount() int64 {
	ids := make([]string, 0, len(s.cases))
	for _, item := range s.cases {
		ids = append(ids, item.ID)
	}
	return int64(s.recorder.ReceiptIDs(ids))
}

// invariants 返回本场景的硬门槛判定。
func (s *correctnessScenarioRun) invariants() []Invariant {
	compared := 0
	for _, check := range s.report.Checks {
		compared += check.Compared
	}
	return EvaluateCorrectnessInvariants(CorrectnessScenarioFacts{
		ID:             s.scenario.ID,
		Measured:       s.report.Measured,
		Sent:           s.report.Sent,
		FixtureKnown:   s.fixtureKnown,
		FixtureUnknown: s.fixtureUnknown,
		Compared:       compared,
		Diffs:          s.report.Diffs,
		Waits:          s.waitFacts,
		Cleanup:        s.report.Cleanup,
	})
}

// addCheck 追加一个对账分组，并记录当时的时刻与负载。
//
// 组内差异默认继承这个时间；CLI 失败差异用 observedDiff 覆盖成真正失败的时刻，便于和宿主机日志
// 对齐（例如 wait-accuracy 的 SESSION_RUNNING_UNHEALTHY）。
func (s *correctnessScenarioRun) addCheck(check CorrectnessCheck) *CorrectnessCheck {
	if check.Diffs == nil {
		check.Diffs = []CorrectnessDiff{}
	}
	if check.ExpectedDifferences == nil {
		check.ExpectedDifferences = []CorrectnessExpectedDifference{}
	}
	if check.Notes == nil {
		check.Notes = []string{}
	}
	check.ObservedAt = FormatTime(time.Now())
	if load, err := loadAverage(context.Background()); err == nil {
		check.LoadAverage = load
	}
	s.report.Checks = append(s.report.Checks, check)
	return &s.report.Checks[len(s.report.Checks)-1]
}

// observedDiff 给一条差异补上当前时刻与负载。
func (s *correctnessScenarioRun) observedDiff(diff CorrectnessDiff) CorrectnessDiff {
	diff.At = FormatTime(time.Now())
	if load, err := loadAverage(context.Background()); err == nil {
		diff.LoadAverage = load
	}
	return diff
}

// correctnessEnvelope 是产品 JSON envelope 的完整解码形状（含 error.details）。
type correctnessEnvelope struct {
	OK      bool `json:"ok"`
	Command struct {
		ID          string `json:"id"`
		DataVersion int    `json:"dataVersion"`
	} `json:"command"`
	Data  json.RawMessage `json:"data"`
	Error *struct {
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Details map[string]any `json:"details"`
	} `json:"error"`
}

// decodeCorrectnessEnvelope 解码 stdout（失败时再试 stderr）。
func decodeCorrectnessEnvelope(result cliRun, args ...string) (correctnessEnvelope, error) {
	var envelope correctnessEnvelope
	stdout := strings.TrimSpace(result.Stdout)
	stderr := strings.TrimSpace(result.Stderr)
	text := stdout
	if text == "" {
		text = stderr
	}
	if err := json.Unmarshal([]byte(text), &envelope); err != nil {
		return envelope, fmt.Errorf("correctness: %s returned no JSON envelope (exit %d): %v; stdout=%s; stderr=%s",
			strings.Join(args, " "), result.ExitCode, err, stdout, stderr)
	}
	return envelope, nil
}

// envelopeError 把失败 envelope 渲染成稳定错误码 + details。
func envelopeError(envelope correctnessEnvelope, exitCode int, args ...string) string {
	code := ""
	message := ""
	if envelope.Error != nil {
		code = envelope.Error.Code
		message = envelope.Error.Message
	}
	return fmt.Sprintf("%s failed (exit %d, code %s): %s", strings.Join(args, " "), exitCode, code, message)
}

// envelopeReason 取 error.details.reason。
func envelopeReason(envelope correctnessEnvelope) string {
	if envelope.Error == nil || envelope.Error.Details == nil {
		return ""
	}
	value, _ := envelope.Error.Details["reason"].(string)
	return value
}

// reliability: search 可能在记录写入完成前返回 0 条；有界轮询同一个可观察事实，不用固定 sleep。

// searchByID 用唯一过滤式搜索，直到恰好一条或超时。
func (s *correctnessScenarioRun) searchByID(ctx context.Context, c CorrectnessCase,
	timeout time.Duration,
) (correctnessSearchView, error) {
	deadline := time.Now().Add(timeout)
	var lastView correctnessSearchView
	var lastErr error
	for {
		view, err := s.runSearch(ctx, c.Filter(), 50)
		if err == nil {
			lastView = view
			lastErr = nil
			if len(view.Items) == 1 {
				return view, nil
			}
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return lastView, lastErr
			}
			return lastView, nil
		}
		if err := sleepCtx(ctx, 200*time.Millisecond); err != nil {
			return lastView, err
		}
	}
}

// runSearch 调用一次真实 search。
func (s *correctnessScenarioRun) runSearch(ctx context.Context, filter string,
	limit int,
) (correctnessSearchView, error) {
	args := []string{"traffic", "search", filter, "--limit", strconv.Itoa(limit), "--format", "json"}
	commandCtx, cancel := context.WithTimeout(ctx, s.options.CommandTimeout)
	defer cancel()
	result, err := s.r.runCLI(commandCtx, s.options.CommandTimeout,
		[]string{"W2X_SESSION=" + s.info.ID}, args...)
	if err != nil {
		return correctnessSearchView{}, err
	}
	envelope, err := decodeCorrectnessEnvelope(result, args...)
	if err != nil {
		return correctnessSearchView{}, err
	}
	if !envelope.OK || result.ExitCode != 0 {
		return correctnessSearchView{}, errors.New(envelopeError(envelope, result.ExitCode, args...))
	}
	view, err := decodeCorrectnessSearchData(envelope.Data)
	if err != nil {
		return correctnessSearchView{}, err
	}
	return view, nil
}

// detailSelect 是采集正确性 harness 的 detail 全量投影。
func detailSelect() []string {
	return []string{"summary", "url", "req.headers", "req.body", "res.headers", "res.body"}
}

// runDetail 调用一次真实 detail。
func (s *correctnessScenarioRun) runDetail(ctx context.Context, trafficID string,
	selectFields []string,
) (correctnessDetailView, error) {
	args := []string{"traffic", "detail", trafficID, "--format", "json"}
	for _, field := range selectFields {
		args = append(args, "--select", field)
	}
	commandCtx, cancel := context.WithTimeout(ctx, s.options.CommandTimeout)
	defer cancel()
	result, err := s.r.runCLI(commandCtx, s.options.CommandTimeout,
		[]string{"W2X_SESSION=" + s.info.ID}, args...)
	if err != nil {
		return correctnessDetailView{}, err
	}
	envelope, err := decodeCorrectnessEnvelope(result, args...)
	if err != nil {
		return correctnessDetailView{}, err
	}
	if !envelope.OK || result.ExitCode != 0 {
		return correctnessDetailView{}, errors.New(envelopeError(envelope, result.ExitCode, args...))
	}
	return decodeCorrectnessDetailData(envelope.Data)
}

// detailByID 读取一条记录，并按契约 §6 对“晚到的 gzip 正文”做有界重读。
//
// 只有“账本期望正文可用、实际不可用”这一种情况重读；其它不一致立即返回，避免把真实差异拖成超时。
func (s *correctnessScenarioRun) detailByID(ctx context.Context, c CorrectnessCase,
	trafficID string,
) (correctnessDetailView, error) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		view, err := s.runDetail(ctx, trafficID, detailSelect())
		if err != nil {
			return view, err
		}
		if !detailBodyLate(c, view) {
			return view, nil
		}
		if time.Now().After(deadline) {
			return view, nil
		}
		if err := sleepCtx(ctx, 100*time.Millisecond); err != nil {
			return view, err
		}
	}
}

// detailBodyLate 判断是否属于“账本期望正文可用、当前读不到”的 gzip 晚到窗口。
func detailBodyLate(c CorrectnessCase, view correctnessDetailView) bool {
	if len(c.ExpectResponse.Alternatives) != 1 || c.ExpectResponse.Alternatives[0].State != "available" {
		return false
	}
	if c.ExpectResponse.Contract == "" || view.Selected.Response == nil || view.Selected.Response.Body == nil {
		return false
	}
	switch view.Selected.Response.Body.State {
	case "unavailable", "invalid-base64":
		return true
	default:
		return false
	}
}

// replayOnce 调用一次真实 replay，并把成功/失败都折算成比较器输入。
func (s *correctnessScenarioRun) replayOnce(ctx context.Context, c CorrectnessCase,
	trafficID string,
) (CorrectnessReplayView, error) {
	args := []string{"traffic", "replay", trafficID, "--format", "json",
		"--select", "res.headers", "--select", "res.body"}
	commandCtx, cancel := context.WithTimeout(ctx, s.options.CommandTimeout)
	defer cancel()
	before := len(s.recorder.Receipts(c.ID))
	result, err := s.r.runCLI(commandCtx, s.options.CommandTimeout,
		[]string{"W2X_SESSION=" + s.info.ID}, args...)
	if err != nil {
		return CorrectnessReplayView{}, err
	}
	envelope, err := decodeCorrectnessEnvelope(result, args...)
	if err != nil {
		return CorrectnessReplayView{}, err
	}
	receipts := s.recorder.Receipts(c.ID)
	view := CorrectnessReplayView{
		ExitCode:       result.ExitCode,
		ReceiptsBefore: before,
		ReceiptsAfter:  len(receipts),
	}
	if len(receipts) > before {
		receipt := receipts[len(receipts)-1]
		view.NewReceipt = &receipt
	}
	if !envelope.OK || result.ExitCode != 0 {
		if envelope.Error != nil {
			view.ErrorCode = envelope.Error.Code
		}
		view.RejectReason = envelopeReason(envelope)
		return view, nil
	}
	var data struct {
		Mode            string `json:"mode"`
		Dispatched      bool   `json:"dispatched"`
		SourceTrafficID string `json:"sourceTrafficId"`
		Request         *struct {
			Method string `json:"method"`
			URL    string `json:"url"`
		} `json:"request"`
		StatusCode *int `json:"statusCode"`
		Response   *struct {
			Headers *correctnessHeadersView `json:"headers"`
			Body    *correctnessBodyView    `json:"body"`
		} `json:"response"`
	}
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		return view, fmt.Errorf("correctness: decode replay data: %w", err)
	}
	view.Mode = data.Mode
	view.Dispatched = data.Dispatched
	view.SourceTrafficID = data.SourceTrafficID
	if data.Request != nil {
		view.RequestMethod = data.Request.Method
		view.RequestURL = data.Request.URL
	}
	view.StatusCode = data.StatusCode
	if data.Response != nil {
		view.ResponseHeaders = data.Response.Headers
		view.ResponseBody = data.Response.Body
	}
	return view, nil
}

// correctnessNoise 是一段背景噪声发送。
type correctnessNoise struct {
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	sent     atomic.Int64
	failures atomic.Int64
}

// startCorrectnessNoise 按目标速率持续发送多种形状的背景流量。
//
// 与性能 harness 的固定形状噪声分开：正确性要求“各种正文形态”的背景流量，同时噪声路径在独立
// 前缀下，wait 的过滤式不会命中它。发送原语仍用同一个经代理客户端。
func startCorrectnessNoise(ctx context.Context, client *http.Client, origin, run string,
	rate float64, shapes []correctnessShapeName,
) *correctnessNoise {
	noise := &correctnessNoise{}
	if rate <= 0 || len(shapes) == 0 {
		return noise
	}
	noiseCtx, cancel := context.WithCancel(ctx)
	noise.cancel = cancel
	interval := time.Duration(float64(time.Second) / rate)
	if interval <= 0 {
		interval = time.Millisecond
	}
	sem := make(chan struct{}, 32)
	ticker := time.NewTicker(interval)
	noise.wg.Add(1)
	go func() {
		defer noise.wg.Done()
		defer ticker.Stop()
		sequence := 0
		for {
			select {
			case <-noiseCtx.Done():
				return
			case <-ticker.C:
			}
			sequence++
			item, err := BuildCorrectnessNoiseCase(run, sequence, shapes[sequence%len(shapes)])
			if err != nil {
				noise.failures.Add(1)
				continue
			}
			item.Absolute = origin + item.Path + "?" + item.Query
			select {
			case sem <- struct{}{}:
			case <-noiseCtx.Done():
				return
			}
			noise.wg.Add(1)
			go func(item CorrectnessCase) {
				defer noise.wg.Done()
				defer func() { <-sem }()
				requestCtx, cancel := context.WithTimeout(noiseCtx, 15*time.Second)
				defer cancel()
				if _, err := sendCorrectnessCase(requestCtx, client, item); err != nil {
					noise.failures.Add(1)
					return
				}
				noise.sent.Add(1)
			}(item)
		}
	}()
	return noise
}

// Stop 停止噪声并等待在途请求结束。
func (n *correctnessNoise) Stop() {
	if n == nil {
		return
	}
	if n.cancel != nil {
		n.cancel()
	}
	n.wg.Wait()
}

// Sent 返回成功发出的噪声请求数。
func (n *correctnessNoise) Sent() int64 {
	if n == nil {
		return 0
	}
	return n.sent.Load()
}

// Failures 返回失败的噪声请求数。
func (n *correctnessNoise) Failures() int64 {
	if n == nil {
		return 0
	}
	return n.failures.Load()
}
