//go:build unix && benchmark

package checkpoint4

// 本文件实现单个场景的编排：Session、本机 HTTP fixture、经代理的噪声/目标流量、真实
// `traffic wait` 子进程、`session stats`/进程表采样，以及 kill 后的不变量判定。

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"w2x/internal/session/observers"
	"w2x/internal/whistle/proc"
)

// scenarioRun 是一个场景运行期间的可变状态。
type scenarioRun struct {
	r        *runner
	scenario Scenario
	plan     ScenarioPlan

	report ScenarioReport
	info   *sessionInfo

	fixture *fixtureServer
	traffic *trafficClient
	noise   *noiseRun

	observerDirectory string
	cancel            context.CancelFunc

	collector *collector
	registry  *targetRegistry
	waits     []*waitProcess

	pidsMu sync.Mutex

	sendWG sync.WaitGroup

	stateFiles map[string][]string

	windowStart time.Time
	windowEnd   time.Time

	counterStart    GetDataCounter
	counterEnd      GetDataCounter
	counterStartErr error
	counterEndErr   error
}

// ScenarioPlan 是展开后的场景（目标时间表已固定）。
//
// 与 Scenario 分开是为了让单测可以只验证“展开”这一层；真实运行使用展开后的 WaitSpec。
type ScenarioPlan = Scenario

// runScenario 执行一个场景并返回报告与不变量。
func (r *runner) runScenario(ctx context.Context, scenario Scenario) (scenarioReport ScenarioReport, invariants []Invariant) {
	plan := BuildScenarioPlan(scenario, r.opts)
	run := &scenarioRun{
		r:        r,
		scenario: scenario,
		plan:     plan,
		registry: newTargetRegistry(),
		collector: &collector{
			r:         r,
			observers: map[string]observers.State{},
		},
	}
	run.collector.s = run
	run.report = ScenarioReport{
		ID:               scenario.ID,
		Title:            scenario.Title,
		Description:      scenario.Description,
		Expected:         scenario.Expected,
		Status:           "ok",
		StartedAt:        FormatTime(time.Now()),
		RequestCacheSize: effectiveRequestCacheSize(scenario),
		Errors:           []string{},
		Findings:         []Finding{},
	}
	if scenario.Noise != nil {
		rate := scenario.Noise.RatePerSecond * r.opts.NoiseScale
		run.report.Noise = NoiseReport{
			RatePerSecond: rate,
			BodyBytes:     scenario.Noise.BodyBytes,
		}
	}
	r.logf("scenario %s: starting (duration %s)", scenario.ID, EffectiveDuration(scenario, r.opts))

	// defer 顺序：先停子进程与采样，再 kill Session，最后组装报告。即使中途失败也必须走完这条链，
	// 否则会留下 wait 进程或托管 Whistle。
	defer func() {
		run.stopAll()
		// 状态文件必须在 kill 之前读取：kill 会删除 runtime/observers/<uuid>/，之后再读只能得到
		// “目录不存在”，无法证明 wait 自己删过文件。
		run.captureStateFiles()
		killCtx, cancel := context.WithTimeout(context.Background(), r.opts.KillTimeout+10*time.Second)
		run.report.Cleanup = r.killSession(killCtx, run.info)
		cancel()
		run.finalize()
		scenarioReport = run.report
		facts := ScenarioFacts{
			ID:                      run.scenario.ID,
			HasWaits:                len(run.plan.Waits) > 0,
			GetDataCounterAvailable: run.counterAvailable(),
			GetDataDelta:            run.report.GetData.WhistleSideDelta,
			Cleanup:                 run.report.Cleanup,
		}
		for _, wait := range run.waits {
			final := wait.finalReport()
			facts.Waits = append(facts.Waits, WaitCleanupFact{
				Label:               final.Label,
				Exited:              final.ExitCode != nil,
				Reaped:              final.Reaped,
				ExitCode:            final.ExitCode,
				RemainingStateFiles: run.stateFiles[final.Label],
			})
		}
		invariants = EvaluateScenarioInvariants(facts)
		r.logf("scenario %s: %s", run.scenario.ID, run.report.Status)
	}()

	if err := run.execute(ctx); err != nil {
		run.report.Errors = append(run.report.Errors, err.Error())
	}
	return run.report, nil
}

// execute 走完场景的完整生命周期；错误只记录，清理与判定在 defer 里统一完成。
func (s *scenarioRun) execute(ctx context.Context) error {
	windowCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	ctx = windowCtx
	info, err := s.r.newSession(ctx, s.scenario)
	if err != nil {
		return fmt.Errorf("session new: %w", err)
	}
	s.info = info
	s.collector.sessionID = info.ID
	s.collector.whistlePID = info.APIPID
	s.report.Noise.RatePerSecond = noiseRate(s.scenario, s.r.opts)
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
	s.report.Noise.BackendRequests = 0

	// settle：Session 创建后的启动/GC/预热不计入测量窗口。
	settle := 2 * time.Second
	if s.r.opts.Smoke {
		settle = 500 * time.Millisecond
	}
	if err := sleepCtx(ctx, settle); err != nil {
		return err
	}

	s.windowStart = time.Now()
	s.report.Measured = true
	s.counterStart, s.counterStartErr = ReadGetDataCounters(s.r.counter)
	if s.scenario.Noise != nil {
		s.noise = startNoise(ctx, s.traffic, s.scenario.Noise, s.r.opts.NoiseScale)
	}
	s.collector.start(ctx)

	if err := s.startWaits(ctx, info.ID); err != nil {
		return err
	}
	if len(s.waits) == 0 {
		if err := sleepCtx(ctx, EffectiveDuration(s.scenario, s.r.opts)); err != nil {
			return err
		}
	} else {
		if err := s.waitForWaits(ctx); err != nil {
			return err
		}
	}

	s.stopNoise()
	s.collector.stop()
	if s.noise != nil {
		s.report.Noise.Requests = s.noise.Requests()
		s.report.Noise.Errors = s.noise.Failures()
	}
	s.windowEnd = time.Now()

	// 计数器每 250ms 刷新一次；窗口结束后多等一个刷新周期再读，避免把最后一批请求漏掉，并在
	// 报告里注明这个快照误差。
	if err := sleepCtx(ctx, 400*time.Millisecond); err != nil {
		return err
	}
	s.counterEnd, s.counterEndErr = ReadGetDataCounters(s.r.counter)
	s.verify()
	// 在测量窗口之外补一条 SIGTERM 收尾探针：成功与 timeout 已经由上面的场景覆盖，这里只验证
	// “取消后进程退出、观察者状态文件被删除”，不把它的资源数值混进测量窗口。
	if s.scenario.ID == ScenarioCacheEviction {
		if err := s.runSigtermProbe(ctx); err != nil {
			s.addError("SIGTERM cleanup probe: %v", err)
		}
	}
	return nil
}

// runSigtermProbe 启动一个 wait，收到 ready 后发 SIGTERM，并记录退出事实。
func (s *scenarioRun) runSigtermProbe(ctx context.Context) error {
	var spec WaitSpec
	for _, candidate := range s.plan.Waits {
		if candidate.CleanupProbe {
			spec = candidate
			break
		}
	}
	if spec.Label == "" {
		return errors.New("no cleanup probe wait is configured")
	}
	wait, err := startWaitProcess(ctx, s.r, s.registry, s.collector, s.info.ID, spec)
	if err != nil {
		return err
	}
	s.pidsMu.Lock()
	s.waits = append(s.waits, wait)
	s.pidsMu.Unlock()
	select {
	case <-wait.readyCh:
	case <-wait.done:
		return fmt.Errorf("probe exited before ready: exit=%v stderr=%s",
			wait.state.exitCodeValue(), strings.TrimSpace(wait.stderr.String()))
	case <-time.After(s.r.opts.ReadyTimeout):
		wait.terminate()
		return fmt.Errorf("probe did not report ready within %s", s.r.opts.ReadyTimeout)
	case <-ctx.Done():
		return ctx.Err()
	}
	wait.terminate()
	select {
	case <-wait.done:
	case <-time.After(10 * time.Second):
		return errors.New("probe did not exit after SIGTERM")
	}
	report := wait.finalReport()
	if report.ExitCode == nil || !report.Reaped {
		return errors.New("probe did not exit and get reaped")
	}
	if report.Error == nil || report.Error.Code != "CLI_COMMAND_CANCELLED" {
		return fmt.Errorf("probe end error = %+v, want CLI_COMMAND_CANCELLED", report.Error)
	}
	return nil
}

// verify 检查场景的功能期望；不变量（退出、状态文件删除、残留）在 defer 里判定。
func (s *scenarioRun) verify() {
	for _, wait := range s.waits {
		report := wait.finalReport()
		if !report.Ready {
			s.addError("wait %q never reported ready", wait.spec.Label)
			continue
		}
		if wait.spec.CleanupProbe {
			// 取消路径的成功条件已在 runSigtermProbe 里检查；这里不再要求 summary。
			continue
		}
		if report.ExitCode == nil || !report.Reaped {
			s.addError("wait %q did not exit and get reaped", wait.spec.Label)
		}
		if s.scenario.ID == ScenarioCacheEviction {
			// 两种预期结局：timeout summary（exit 0）或 OBSERVATION_BOUNDARY_LOST（exit 1）。
			switch {
			case report.Summary != nil && report.Summary.Reason == "timeout":
			case report.Error != nil && report.Error.Code == CodeBoundaryLost:
			case report.Error != nil:
				s.addError("wait %q ended with unexpected %s", wait.spec.Label, report.Error.Code)
			default:
				s.addError("wait %q ended without summary or error", wait.spec.Label)
			}
			continue
		}
		if report.Items != wait.spec.Count {
			s.addError("wait %q delivered %d/%d items", wait.spec.Label, report.Items, wait.spec.Count)
		}
		if report.Summary == nil || !report.Summary.Matched {
			s.addError("wait %q did not finish with a matched summary", wait.spec.Label)
			continue
		}
		if (s.scenario.ID == ScenarioURLPushdown || s.scenario.ID == ScenarioParallel3) &&
			!report.Summary.PushedDown {
			s.addError("wait %q did not push the URL condition down to Whistle", wait.spec.Label)
		}
		if s.scenario.ID == ScenarioNoPushdown && report.Summary.PushedDown {
			s.addError("wait %q pushed down a method-only filter", wait.spec.Label)
		}
	}
}

// CodeBoundaryLost 是 R31 无法重新锚定时 wait 的稳定错误码。
const CodeBoundaryLost = "OBSERVATION_BOUNDARY_LOST"

// startWaits 启动所有 wait 进程，并在有界时间内等待每个 ready 帧。
func (s *scenarioRun) startWaits(ctx context.Context, sessionID string) error {
	for _, spec := range s.plan.Waits {
		if spec.CleanupProbe {
			// SIGTERM 探针在测量窗口之后单独启动，不能混进窗口的 wait 列表。
			continue
		}
		wait, err := startWaitProcess(ctx, s.r, s.registry, s.collector, sessionID, spec)
		if err != nil {
			return fmt.Errorf("start wait %q: %w", spec.Label, err)
		}
		s.pidsMu.Lock()
		s.waits = append(s.waits, wait)
		s.pidsMu.Unlock()
		s.collector.registerWaitPIDs()
		select {
		case <-wait.readyCh:
		case <-wait.done:
			if !wait.isReady() {
				stderr := wait.stderr.String()
				return fmt.Errorf("wait %q exited before ready: exit=%v stderr=%s",
					spec.Label, wait.state.exitCodeValue(), strings.TrimSpace(stderr))
			}
		case <-time.After(s.r.opts.ReadyTimeout):
			wait.terminate()
			return fmt.Errorf("wait %q did not report ready within %s", spec.Label, s.r.opts.ReadyTimeout)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for _, wait := range s.waits {
		s.scheduleTargets(ctx, wait)
	}
	return nil
}

// scheduleTargets 在 ready 之后按时间表发送目标请求。
func (s *scenarioRun) scheduleTargets(ctx context.Context, wait *waitProcess) {
	if len(wait.spec.Targets) == 0 {
		return
	}
	readyAt := wait.state.readyTime()
	s.sendWG.Add(1)
	go func() {
		defer s.sendWG.Done()
		for _, target := range wait.spec.Targets {
			at := readyAt.Add(target.At)
			if err := waitUntilOrDone(ctx, at, wait.done); err != nil {
				return
			}
			if err := s.sendTarget(ctx, wait, target); err != nil {
				if ctx.Err() != nil {
					return
				}
				s.addError("target %s/%s: %v", wait.spec.Label, target.Path, err)
			}
		}
	}()
}

// sendTarget 发送一个目标请求，并在 registry 里登记发送时刻。
func (s *scenarioRun) sendTarget(ctx context.Context, wait *waitProcess, target TargetSpec) error {
	token := randomToken(8)
	body := buildBody(target.BodyMarker, target.BodyBytes)
	record := targetSend{At: time.Now(), Wait: wait.spec.Label, Path: target.Path}
	s.registry.record(token, record)
	requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	status, err := s.traffic.send(requestCtx, target.Method, target.Path, token, body)
	cancel()
	if err != nil {
		s.registry.fail(token, err)
		return err
	}
	if status != target.Status {
		err := fmt.Errorf("backend returned %d, want %d", status, target.Status)
		s.registry.fail(token, err)
		return err
	}
	return nil
}

// waitForWaits 等待所有 wait 进程退出；超出窗口仍存活时发送 SIGTERM。
func (s *scenarioRun) waitForWaits(ctx context.Context) error {
	duration := EffectiveDuration(s.scenario, s.r.opts)
	deadline := s.windowStart.Add(duration + 30*time.Second)
	for {
		allDone := true
		for _, wait := range s.waits {
			select {
			case <-wait.done:
			default:
				allDone = false
			}
		}
		if allDone {
			break
		}
		if time.Now().After(deadline) {
			for _, wait := range s.waits {
				select {
				case <-wait.done:
				default:
					wait.terminate()
				}
			}
			break
		}
		if err := sleepCtx(ctx, 100*time.Millisecond); err != nil {
			return err
		}
	}
	s.sendWG.Wait()
	return nil
}

// stopAll 幂等地停止噪声、采样与仍存活的 wait 进程。
func (s *scenarioRun) stopAll() {
	if s.cancel != nil {
		s.cancel()
	}
	s.stopNoise()
	s.collector.stop()
	for _, wait := range s.waits {
		select {
		case <-wait.done:
		default:
			wait.terminate()
		}
	}
	// 等目标发送 goroutine 退出，避免它们在 Session kill 之后继续写日志/改计数。
	s.sendWG.Wait()
	if s.fixture != nil {
		s.fixture.Close()
	}
}

// stopNoise 停止噪声发送。
func (s *scenarioRun) stopNoise() {
	if s.noise != nil {
		// 保留指针：finalize 需要读取 Stop 之后的最终计数；Stop 本身幂等。
		s.noise.Stop()
	}
}

// observerDirectory 是本次 Session 的观察者状态文件目录。
func (s *scenarioRun) observerDirectoryPath() string { return s.observerDirectory }

// addError 记录一条场景错误。
func (s *scenarioRun) addError(format string, args ...any) {
	s.report.Errors = append(s.report.Errors, fmt.Sprintf(format, args...))
}

// counterAvailable 表示首末两次 Whistle 侧计数都可读。
func (s *scenarioRun) counterAvailable() bool {
	return s.counterStartErr == nil && s.counterEndErr == nil &&
		s.counterStart.Available && s.counterEnd.Available
}

// finalize 把采样、计数与 coverage 组装进报告。
func (s *scenarioRun) finalize() {
	s.report.FinishedAt = FormatTime(time.Now())
	if !s.windowStart.IsZero() && !s.windowEnd.IsZero() {
		s.report.DurationMs = s.windowEnd.Sub(s.windowStart).Milliseconds()
	}
	if s.collector != nil {
		s.report.SessionStats = s.collector.aggregate()
		if s.info != nil {
			s.report.Whistle = s.collector.processCost(s.info.APIPID)
		}
		s.report.LoadAverage = s.collector.loadAverage()
	}
	if s.fixture != nil {
		s.report.Noise.BackendRequests = s.fixture.Requests()
		s.report.Noise.BackendSawNeedle = s.fixture.SawNeedle()
	}
	s.report.Waits = make([]WaitReport, 0, len(s.waits))
	for _, wait := range s.waits {
		final := wait.finalReport()
		remaining, captured := s.stateFiles[final.Label]
		if !captured {
			remaining = s.remainingStateFiles(final)
		}
		final.StateFileDeleted = len(remaining) == 0
		final.Process = s.collector.processCost(final.PID)
		final.Counters = wait.counterSnapshot()
		if final.Counters == nil {
			final.Counters = wait.summaryCounters()
			if final.Counters != nil {
				final.Notes = append(final.Notes,
					"counters came from summary.stats; the preparation probe is not included")
			}
		}
		if final.Process.Samples == 0 && wait.spec.CleanupProbe {
			final.Notes = append(final.Notes, "SIGTERM cleanup probe runs outside the measurement window")
		}
		s.report.Waits = append(s.report.Waits, final)
	}
	s.report.GetData = s.getDataReport()
	s.report.Coverage = s.coverageReport()
	s.collectFindings()
	if len(s.report.Errors) > 0 && s.report.Status != "skipped" {
		s.report.Status = "failed"
		s.report.Reason = s.report.Errors[0]
	}
}

// collectFindings 把需要复核但不算失败的事实写进报告。
func (s *scenarioRun) collectFindings() {
	if s.scenario.ID == ScenarioBodyFilter && s.report.Noise.BackendSawNeedle == 0 {
		s.report.Findings = append(s.report.Findings, Finding{
			Title:    "body marker never reached the backend",
			Detail:   "no fixture request carried the W2XBNEEDLE marker; body-filter matching may be measuring empty bodies",
			Evidence: "scenario.noise.backendSawNeedle=0",
		})
	}
	if s.report.Noise.Errors > 0 {
		s.report.Findings = append(s.report.Findings, Finding{
			Title:    "background traffic errors",
			Detail:   fmt.Sprintf("%d background requests failed; latency/CPU numbers cover a lighter load than configured", s.report.Noise.Errors),
			Evidence: "scenario.Noise.Errors",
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
		// 这一类不是命令失败：采样循环在窗口结束时取消了在途调用。单独记一条，避免复核者把它
		// 当成会话/命令缺陷，也避免把它混进成功样本数。
		s.report.Findings = append(s.report.Findings, Finding{
			Title: "session stats sample cancelled by the end of the measurement window",
			Detail: fmt.Sprintf("%d in-flight session stats call(s) were cancelled when the scenario window closed; "+
				"they are counted separately from failures", s.report.SessionStats.Canceled),
			Evidence: "scenario.sessionStats.canceled",
		})
	}
	for _, wait := range s.report.Waits {
		if wait.Latency.UnmatchedItems > 0 {
			s.report.Findings = append(s.report.Findings, Finding{
				Title:    "unmatched wait item",
				Detail:   fmt.Sprintf("wait %q emitted %d traffic items without a matching sent target token", wait.Label, wait.Latency.UnmatchedItems),
				Evidence: "scenario.waits[].latency.unmatchedItems",
			})
		}
		if wait.Error != nil && wait.Error.Code == CodeBoundaryLost {
			s.report.Findings = append(s.report.Findings, Finding{
				Title:    "observation boundary lost",
				Detail:   fmt.Sprintf("wait %q could not re-anchor after eviction; delivered items are partial", wait.Label),
				Evidence: "scenario.waits[].error.code=" + CodeBoundaryLost,
			})
		}
	}
}

// processCost 是 collector 的便捷方法。
func (c *collector) processCost(pid int) ProcessCost {
	return SummarizeProcess(c.samples(), pid)
}

// getDataReport 汇总 Whistle 侧与观察侧的 get-data 计数。
func (s *scenarioRun) getDataReport() GetDataReport {
	note := ""
	var observerPolls int64
	for _, wait := range s.waits {
		if counters := wait.counterSnapshot(); counters != nil {
			observerPolls += counters.Polls
			continue
		}
		if summary := wait.summaryCounters(); summary != nil {
			note += "; wait " + wait.spec.Label + " counters came from summary.stats"
			observerPolls += summary.Polls
		}
	}
	return buildGetDataReport(s.counterStart, s.counterStartErr, s.counterEnd, s.counterEndErr, observerPolls, note)
}

// buildGetDataReport 把首末计数快照折算成 get-data 报告。
//
// 检查点 4 与检查点 5 共用：两边对“未归因差额”和“计数不可用”的表达必须一致，否则同一事实在不同
// 报告里会得到不同的可用性结论。extraNote 追加调用方自己的口径说明。
func buildGetDataReport(start GetDataCounter, startErr error, end GetDataCounter, endErr error, observerPolls int64, extraNote string) GetDataReport {
	report := GetDataReport{
		Note: "Whistle-side count from the patched get-data handler (250ms flush); " +
			"observer polls are self-reported and include the preparation probe" + extraNote,
		ObserverPolls: observerPolls,
	}
	if startErr != nil || endErr != nil {
		report.Note += "; counter read error: " + counterErrorText(startErr, endErr)
		return report
	}
	if !start.Available || !end.Available {
		report.Note += "; counter file missing (Whistle may not have started the web UI)"
		return report
	}
	delta, pids, err := CounterDelta(start, end)
	if err != nil {
		report.Note += "; " + err.Error()
		return report
	}
	report.WhistleSideDelta = delta
	report.CounterAvailable = true
	report.CounterPIDs = pids
	unattributed := delta - observerPolls
	report.Unattributed = &unattributed
	return report
}

// counterErrorText 合并两个计数器读取错误。
func counterErrorText(errs ...error) string {
	parts := make([]string, 0, len(errs))
	for _, err := range errs {
		if err != nil {
			parts = append(parts, err.Error())
		}
	}
	return strings.Join(parts, "; ")
}

// coverageReport 汇总 ready/summary/failed end 的 coverage 事实。
func (s *scenarioRun) coverageReport() CoverageReport {
	report := CoverageReport{R31: "unknown"}
	seen := map[string]bool{}
	errorCode := ""
	for _, wait := range s.waits {
		if wait.spec.CleanupProbe {
			// SIGTERM 探针不在测量窗口内，也不参与 R31 判断。
			continue
		}
		if report.BoundaryKind == "" {
			report.BoundaryKind = wait.state.boundaryKind
		}
		for _, reason := range wait.state.reasonCodes {
			if seen[reason] {
				continue
			}
			seen[reason] = true
			report.ReasonCodes = append(report.ReasonCodes, reason)
		}
		if code := wait.state.errorCode(); code != "" {
			errorCode = code
		}
	}
	if len(s.waits) == 0 {
		report.Note = "no wait in this scenario"
		return report
	}
	outcome, note := R31Outcome(report.ReasonCodes, errorCode)
	report.R31 = outcome
	report.Note = note
	if s.scenario.ID != ScenarioCacheEviction && outcome == "none" {
		report.R31 = "not-applicable"
		report.Note = "R31 anchor eviction is only evaluated in the cache-eviction scenario"
	}
	if s.scenario.ID == ScenarioCacheEviction && outcome == "none" {
		report.Note = "anchor eviction was not reached in this window (smoke or too little traffic)"
	}
	return report
}

// captureStateFiles 在 kill 之前记录每个观察结束后仍存在的状态文件。
func (s *scenarioRun) captureStateFiles() {
	s.stateFiles = map[string][]string{}
	for _, wait := range s.waits {
		final := wait.finalReport()
		s.stateFiles[final.Label] = s.remainingStateFiles(final)
	}
}

// remainingStateFiles 返回某个观察结束后仍存在的状态文件。
func (s *scenarioRun) remainingStateFiles(wait WaitReport) []string {
	return remainingObserverStateFiles(s.observerDirectoryPath(), wait.ObservationID)
}

// remainingObserverStateFiles 返回目录下仍存在的观察者状态文件。
//
// 检查点 4 的场景收尾与检查点 5 的 soak 每一轮都用它判断“wait 自己删掉了状态文件”；目录不存在
// 视为没有残留（kill 已删除整批），读取失败则把错误当作一条残留证据，不静默放过。
func remainingObserverStateFiles(directory, observationID string) []string {
	if directory == "" {
		return nil
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return []string{directory + ": " + err.Error()}
	}
	if observationID == "" {
		if len(entries) == 0 {
			return nil
		}
		remaining := make([]string, 0, len(entries))
		for _, entry := range entries {
			remaining = append(remaining, filepath.Join(directory, entry.Name()))
		}
		return remaining
	}
	target := observationID + ".json"
	for _, entry := range entries {
		if entry.Name() == target {
			return []string{filepath.Join(directory, entry.Name())}
		}
	}
	return nil
}

// noiseRate 返回场景实际生效的噪声速率。
func noiseRate(scenario Scenario, options Options) float64 {
	if scenario.Noise == nil {
		return 0
	}
	return scenario.Noise.RatePerSecond * options.NoiseScale
}

// sleepCtx 是可取消等待。
func sleepCtx(ctx context.Context, duration time.Duration) error {
	if duration <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// waitUntilOrDone 等到指定时刻；等待期间 ctx 取消或 wait 已退出都立即返回。
func waitUntilOrDone(ctx context.Context, at time.Time, done <-chan struct{}) error {
	delay := time.Until(at)
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		return errors.New("wait exited before the target was due")
	case <-timer.C:
		return nil
	}
}

// ---------------------------------------------------------------------------
// HTTP fixture 与 traffic client
// ---------------------------------------------------------------------------

// fixtureServer 是本机 HTTP 后端：只回固定 JSON，并统计收到的请求。
type fixtureServer struct {
	listener net.Listener
	server   *http.Server
	origin   string
	requests atomic.Int64
	needles  atomic.Int64
}

// startFixture 在 127.0.0.1:0 上监听；绑定失败是硬错误（沙箱里应跳过整个 harness）。
func startFixture() (*fixtureServer, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	fixture := &fixtureServer{listener: listener, origin: "http://" + listener.Addr().String()}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(writer http.ResponseWriter, request *http.Request) {
		fixture.requests.Add(1)
		// 读完整个请求正文（上限 32 MiB）：只读前 1 MiB 会让 http.Server 在响应后关闭连接，
		// 大正文灌数据时客户端可能在下半段写入时收到 EPIPE，凭空增加 seed 失败。
		body, _ := io.ReadAll(io.LimitReader(request.Body, 32<<20))
		_ = request.Body.Close()
		if bytes.Contains(body, []byte("W2XBNEEDLE")) {
			fixture.needles.Add(1)
		}
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusOK)
		_, _ = writer.Write([]byte(`{"ok":true}`))
	})
	fixture.server = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = fixture.server.Serve(listener) }()
	return fixture, nil
}

// Requests 返回后端收到的请求数。
func (f *fixtureServer) Requests() int64 { return f.requests.Load() }

// SawNeedle 返回正文含 body filter 标记的请求数。
func (f *fixtureServer) SawNeedle() int64 { return f.needles.Load() }

// Close 关闭 fixture。
func (f *fixtureServer) Close() {
	if f == nil || f.server == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = f.server.Shutdown(ctx)
	_ = f.listener.Close()
}

// trafficClient 是经 Session 代理访问本机后端的客户端。
type trafficClient struct {
	client *http.Client
	origin string
}

// newTrafficClient 构造经代理的客户端。
//
// transport 显式设置 Proxy，不读环境代理变量；只发 HTTP（不触发 CONNECT/MITM），因此不需要证书。
func newTrafficClient(proxyPort int, origin string) *trafficClient {
	proxyURL := &url.URL{Scheme: "http", Host: "127.0.0.1:" + strconv.Itoa(proxyPort)}
	transport := &http.Transport{
		Proxy:                 http.ProxyURL(proxyURL),
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       30 * time.Second,
		DisableCompression:    true,
		ExpectContinueTimeout: time.Second,
	}
	return &trafficClient{client: &http.Client{Transport: transport}, origin: origin}
}

// send 发一个请求并把响应体读完（最多 1MiB），返回状态码。
func (c *trafficClient) send(ctx context.Context, method, path, token string, body []byte) (int, error) {
	target := c.origin + path
	if token != "" {
		target += "?benchToken=" + token
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return 0, err
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.client.Do(request)
	if err != nil {
		return 0, err
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
	return response.StatusCode, nil
}

// buildBody 构造固定形状的 JSON 正文；marker 非空时把它放在开头。
func buildBody(marker string, size int) []byte {
	if size <= 0 {
		return nil
	}
	content := `{"marker":"` + marker + `","pad":"`
	if len(content) >= size-2 {
		return []byte(content + `"}`)
	}
	padding := strings.Repeat("x", size-len(content)-2)
	return []byte(content + padding + `"}`)
}

// ---------------------------------------------------------------------------
// 噪声
// ---------------------------------------------------------------------------

// noiseRun 是一段背景噪声发送。
type noiseRun struct {
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	requests atomic.Int64
	failures atomic.Int64
}

// startNoise 按目标速率持续发送噪声；并发上限 32，避免把客户端自身压垮。
func startNoise(ctx context.Context, client *trafficClient, spec *NoiseSpec, scale float64) *noiseRun {
	rate := spec.RatePerSecond * scale
	run := &noiseRun{}
	if rate <= 0 {
		return run
	}
	noiseCtx, cancel := context.WithCancel(ctx)
	run.cancel = cancel
	interval := time.Duration(float64(time.Second) / rate)
	if interval <= 0 {
		interval = time.Millisecond
	}
	sem := make(chan struct{}, 32)
	ticker := time.NewTicker(interval)
	run.wg.Add(1)
	go func() {
		defer run.wg.Done()
		defer ticker.Stop()
		sequence := 0
		for {
			select {
			case <-noiseCtx.Done():
				return
			case <-ticker.C:
			}
			sequence++
			body := buildBody("", spec.BodyBytes)
			path := fmt.Sprintf("%s/%d", spec.PathPrefix, sequence)
			select {
			case sem <- struct{}{}:
			case <-noiseCtx.Done():
				return
			}
			run.wg.Add(1)
			go func(path string, body []byte) {
				defer run.wg.Done()
				defer func() { <-sem }()
				requestCtx, requestCancel := context.WithTimeout(noiseCtx, 15*time.Second)
				defer requestCancel()
				status, err := client.send(requestCtx, spec.Method, path, "", body)
				if err != nil {
					run.failures.Add(1)
					return
				}
				run.requests.Add(1)
				if spec.Status != 0 && status != spec.Status {
					run.failures.Add(1)
				}
			}(path, body)
		}
	}()
	return run
}

// Stop 停止噪声并等待在途请求结束。
func (n *noiseRun) Stop() {
	if n == nil {
		return
	}
	if n.cancel != nil {
		n.cancel()
	}
	n.wg.Wait()
}

// Requests 返回成功发出的噪声请求数。
func (n *noiseRun) Requests() int64 { return n.requests.Load() }

// Failures 返回失败的噪声请求数。
func (n *noiseRun) Failures() int64 { return n.failures.Load() }

// ---------------------------------------------------------------------------
// 目标发送登记
// ---------------------------------------------------------------------------

// targetSend 是一次目标发送的登记。
type targetSend struct {
	At   time.Time
	Wait string
	Path string
	Err  error
}

// targetRegistry 用一次性 token 把 wait 输出与发送时刻关联起来。
type targetRegistry struct {
	mu    sync.Mutex
	sends map[string]targetSend
}

// newTargetRegistry 构造空登记表。
func newTargetRegistry() *targetRegistry {
	return &targetRegistry{sends: map[string]targetSend{}}
}

// record 登记一次发送。
func (r *targetRegistry) record(token string, send targetSend) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sends[token] = send
}

// fail 记录发送失败。
func (r *targetRegistry) fail(token string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	send := r.sends[token]
	send.Err = err
	r.sends[token] = send
}

// take 取出并删除 token 的发送记录；不存在返回 ok=false。
func (r *targetRegistry) take(token string) (targetSend, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	send, ok := r.sends[token]
	if ok {
		delete(r.sends, token)
	}
	return send, ok
}

// tokenFromURL 从结果 URL 的 query 里取出 benchToken。
func tokenFromURL(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return parsed.Query().Get("benchToken")
}

// ---------------------------------------------------------------------------
// 采样
// ---------------------------------------------------------------------------

// collector 在测量窗口内采样进程表、`session stats`、观察者状态文件与负载。
type collector struct {
	r *runner
	s *scenarioRun

	sessionID  string
	whistlePID int

	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu        sync.Mutex
	proc      []ProcSample
	stats     []statsSample
	observers map[string]observers.State
	load      []LoadSample
	errors    []string
	pidSet    map[int]struct{}
}

// start 启动采样循环。
func (c *collector) start(ctx context.Context) {
	sampleCtx, cancel := context.WithCancel(ctx)
	c.cancel = cancel
	c.pidSet = map[int]struct{}{c.whistlePID: {}}
	c.sampleProc(sampleCtx)
	c.sampleObservers(sampleCtx)
	c.sampleStats(sampleCtx)

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		ticker := time.NewTicker(c.r.opts.SampleInterval)
		defer ticker.Stop()
		count := 0
		for {
			select {
			case <-sampleCtx.Done():
				return
			case <-ticker.C:
			}
			c.sampleProc(sampleCtx)
			c.sampleObservers(sampleCtx)
			count++
			if count%5 == 0 {
				c.sampleLoad(sampleCtx)
			}
		}
	}()
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		ticker := time.NewTicker(c.r.opts.StatsInterval)
		defer ticker.Stop()
		for {
			select {
			case <-sampleCtx.Done():
				return
			case <-ticker.C:
			}
			c.sampleStats(sampleCtx)
		}
	}()
}

// stop 停止采样并补一次最终进程表采样。
func (c *collector) stop() {
	if c == nil || c.cancel == nil {
		return
	}
	c.cancel()
	c.wg.Wait()
	c.cancel = nil
	finalCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.sampleProc(finalCtx)
	c.sampleObservers(finalCtx)
	c.sampleLoad(finalCtx)
}

// pruneExitedWaits 把已经退出的 wait PID 从采样集合移除。
//
// 否则进程退出后的每次采样都会记一条 missing，给 CPU 报告加上没有意义的断档说明；wait 的 CPU
// 窗口本来就应止于退出。
func (c *collector) pruneExitedWaits() {
	if c.s == nil {
		// 检查点 5 的 soak 复用同一个采样器，但没有 checkpoint4 的场景结构；它自己管理 PID 集合。
		return
	}
	c.s.pidsMu.Lock()
	defer c.s.pidsMu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, wait := range c.s.waits {
		if wait.cmd == nil || wait.cmd.Process == nil {
			continue
		}
		select {
		case <-wait.done:
			delete(c.pidSet, wait.cmd.Process.Pid)
		default:
		}
	}
}

// registerWaitPIDs 把已启动的 wait PID 加入采样集合。
func (c *collector) registerWaitPIDs() {
	if c.s == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pidSet == nil {
		c.pidSet = map[int]struct{}{c.whistlePID: {}}
	}
	for _, wait := range c.s.waits {
		if wait.cmd != nil && wait.cmd.Process != nil {
			c.pidSet[wait.cmd.Process.Pid] = struct{}{}
		}
	}
}

// pids 返回当前需要采样的 PID。
func (c *collector) pids() []int {
	c.mu.Lock()
	defer c.mu.Unlock()
	pids := make([]int, 0, len(c.pidSet))
	for pid := range c.pidSet {
		pids = append(pids, pid)
	}
	return pids
}

// sampleProc 取一次进程表并记录所有目标 PID。
func (c *collector) sampleProc(ctx context.Context) {
	c.pruneExitedWaits()
	samples, err := sampleProcessRows(ctx, c.r.sampler, c.pids())
	if err != nil {
		c.recordError("process table sample: " + err.Error())
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.proc = append(c.proc, samples...)
}

// sampleProcessRows 取一次进程表，为每个 PID 生成一条采样事实。
//
// 检查点 4 的场景采样与检查点 5 的 soak 都走这里：同一份“缺失即 Present=false”的转换，避免两处
// 对“进程不在场”给出不同解释（缺失不能被当成 CPU/RSS 为 0）。
func sampleProcessRows(ctx context.Context, sampler *proc.PSSampler, pids []int) ([]ProcSample, error) {
	sampleCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	at := time.Now()
	rows, err := sampler.Sample(sampleCtx)
	if err != nil {
		return nil, err
	}
	samples := make([]ProcSample, 0, len(pids))
	for _, pid := range pids {
		row, present := FindProcessRow(rows, pid)
		samples = append(samples, ProcSample{
			At:       at,
			PID:      pid,
			Present:  present,
			CPUMs:    row.CPUTimeMs,
			RSSBytes: row.RSSBytes,
		})
	}
	return samples, nil
}

// sampleObservers 读取观察者状态文件的计数快照。
func (c *collector) sampleObservers(ctx context.Context) {
	if c.r.observerDir == nil || c.sessionID == "" {
		return
	}
	entries, err := c.r.observerDir.Read(c.sessionID)
	if err != nil {
		c.recordError("read observers: " + err.Error())
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, entry := range entries {
		if entry.State == nil {
			continue
		}
		c.observers[entry.ObservationID] = *entry.State
	}
}

// sampleStats 调用一次 `session stats`（约 1s）。
//
// 采样循环结束时 ctx 被取消，在途调用会以进程被终止失败；那一条标成 Canceled，不计入失败，避免
// 报告把 harness 自己的收尾写成命令缺陷。真正的失败原因写进报告（最多 3 条）。
func (c *collector) sampleStats(ctx context.Context) {
	sampleCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	data, err := c.r.runSessionStats(sampleCtx, c.sessionID)
	sample := statsSample{At: time.Now()}
	switch {
	case err == nil:
		sample.Data = data
		sample.Sampled = true
	case ctx.Err() != nil:
		// 只有“采样循环被场景结束取消”这一种情况算取消；20s 超时属于真正的慢/卡，仍进 Failures。
		sample.Canceled = true
		sample.Err = err
	default:
		sample.Err = err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stats = append(c.stats, sample)
}

// sampleLoad 采集一次负载。
func (c *collector) sampleLoad(ctx context.Context) {
	load, err := loadAverage(ctx)
	if err != nil || load == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.load) >= 128 {
		return
	}
	c.load = append(c.load, LoadSample{At: FormatTime(time.Now()), Load: *load})
}

// recordError 记录一条采样错误（去重上限 8 条）。
func (c *collector) recordError(message string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.errors) >= 8 {
		return
	}
	c.errors = append(c.errors, message)
}

// samples 返回进程采样副本。
func (c *collector) samples() []ProcSample {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]ProcSample(nil), c.proc...)
}

// aggregate 汇总 `session stats` 样本。
func (c *collector) aggregate() StatsAggregate {
	c.mu.Lock()
	defer c.mu.Unlock()
	return aggregateStatsSamples(c.stats)
}

// loadAverage 返回场景窗口的负载起止与采样。
func (c *collector) loadAverage() LoadAverage {
	c.mu.Lock()
	defer c.mu.Unlock()
	result := LoadAverage{Samples: append([]LoadSample(nil), c.load...)}
	if len(c.load) > 0 {
		first := c.load[0].Load
		last := c.load[len(c.load)-1].Load
		result.Start = &first
		result.End = &last
	}
	return result
}

// observerStates 返回观察者状态文件的最后一次快照。
//
// 检查点 5 的 soak 需要观察进程自身的 goroutine/FD（状态文件里的 `self` 段）；检查点 4 只用
// Counters。返回副本，调用方不能改采样器内部状态。
func (c *collector) observerStates() map[string]observers.State {
	c.mu.Lock()
	defer c.mu.Unlock()
	states := make(map[string]observers.State, len(c.observers))
	for observationID, state := range c.observers {
		states[observationID] = state
	}
	return states
}

// observerCounters 返回某个观察 ID 的最后一次计数快照。
func (c *collector) observerCounters(observationID string) *ObserverCounters {
	c.mu.Lock()
	defer c.mu.Unlock()
	state, ok := c.observers[observationID]
	if !ok {
		return nil
	}
	counters := state.Counters
	return &ObserverCounters{
		Polls:      counters.Polls,
		BytesRead:  counters.BytesRead,
		DecodeMs:   counters.DecodeMs,
		EvalMs:     counters.EvalMs,
		Candidates: counters.Candidates,
		Targets:    counters.Targets,
		Delivered:  counters.Delivered,
	}
}
