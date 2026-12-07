//go:build unix && benchmark

package checkpoint4

// 本文件实现真实 `traffic wait` 子进程的启动、NDJSON 帧读取、目标延迟关联与 SIGTERM 收尾。

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// waitProcess 是一个后台运行的 `traffic wait`。
//
// `registry` 用来把 traffic item 的 URL token 关联回发送时刻；`collector` 用来读观察者状态文件里
// 的计数。两者显式注入而不是挂在 scenarioRun 上：检查点 5 的 soak 没有 checkpoint4 的场景结构，
// 但仍需要同一套关联与计数口径。
type waitProcess struct {
	registry  *targetRegistry
	collector *collector
	spec      WaitSpec
	cmd       *exec.Cmd
	stdout    io.ReadCloser
	stderr    *boundedBuffer
	state     *waitState
	readyCh   chan struct{}
	done      chan struct{}
	startedAt time.Time
}

// waitState 是帧读取与进程退出共享的状态。
type waitState struct {
	mu sync.Mutex

	report     WaitReport
	latency    LatencySamples
	readyAt    time.Time
	summary    *SummaryReport
	exitCode   *int
	reaped     bool
	terminated bool
	items      int

	// 以下字段只由帧读取 goroutine 写；finalize 在 done 关闭后读取。
	boundaryKind string
	reasonCodes  []string
	errorReport  *ErrorReport
	summaryStats *ObserverCounters
	frameErrors  []string

	// delivered 是已交付 traffic item 的最小事实（采集正确性 harness 用来按 ID 复核内容）。
	// 性能 harness 不读它；上限是 --count 的最大值 500，不存在无界增长。
	delivered []waitDeliveredItem
}

// waitDeliveredItem 是一条已交付 traffic item 的最小事实。
type waitDeliveredItem struct {
	// TrafficID 是 opaque ID。
	TrafficID string
	// URL、Method、Status 来自 summary 投影。
	URL    string
	Method string
	Status *int
	// State 与完整性来自 traffic 本身。
	State    string
	Complete bool
	Reasons  []string
}

// startWaitProcess 启动真实 w2x `traffic wait`。
func startWaitProcess(ctx context.Context, r *runner, registry *targetRegistry, coll *collector, sessionID string, spec WaitSpec) (*waitProcess, error) {
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	args := []string{
		"traffic", "wait", spec.Filter,
		"--count", strconv.Itoa(spec.Count),
		"--timeout", strconv.Itoa(int(timeout/time.Second)) + "s",
	}
	command := exec.Command(r.binary, args...)
	command.Env = append(append([]string(nil), r.env...), "W2X_SESSION="+sessionID)
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr := &boundedBuffer{limit: 1 << 20}
	command.Stderr = stderr
	wait := &waitProcess{
		registry:  registry,
		collector: coll,
		spec:      spec,
		cmd:       command,
		stdout:    stdout,
		stderr:    stderr,
		readyCh:   make(chan struct{}),
		done:      make(chan struct{}),
		startedAt: time.Now(),
		state: &waitState{report: WaitReport{
			Label:         spec.Label,
			Filter:        spec.Filter,
			ExpectedItems: spec.Count,
			StartedAt:     FormatTime(time.Now()),
			Notes:         []string{},
		}},
	}
	if err := command.Start(); err != nil {
		return nil, err
	}
	wait.state.report.PID = command.Process.Pid
	go wait.readFrames()
	go func() {
		select {
		case <-ctx.Done():
			wait.terminate()
		case <-wait.done:
		}
	}()
	return wait, nil
}

// readFrames 逐行读 stdout，结束后再 Wait，避免在读完管道前调用 Wait。
func (w *waitProcess) readFrames() {
	scanner := bufio.NewScanner(w.stdout)
	scanner.Buffer(make([]byte, 0, 256*1024), 24*1024*1024)
	for scanner.Scan() {
		line := append([]byte(nil), scanner.Bytes()...)
		w.handleLine(line)
	}
	if err := scanner.Err(); err != nil && err != io.EOF {
		w.state.addFrameError("read stdout: " + err.Error())
	}
	waitErr := w.cmd.Wait()
	w.state.mu.Lock()
	w.state.reaped = true
	if waitErr != nil {
		if exitError, ok := waitErr.(*exec.ExitError); ok {
			code := exitError.ExitCode()
			w.state.exitCode = &code
		}
	} else {
		code := 0
		w.state.exitCode = &code
	}
	w.state.report.ExitCode = w.state.exitCode
	w.state.report.Reaped = w.state.reaped
	w.state.report.ExitedAt = FormatTime(time.Now())
	close(w.done)
	w.state.mu.Unlock()
}

// handleLine 解析一帧 NDJSON。
func (w *waitProcess) handleLine(line []byte) {
	var frame streamFrame
	if err := json.Unmarshal(line, &frame); err != nil {
		w.state.addFrameError("decode frame: " + err.Error())
		return
	}
	switch frame.Type {
	case "item":
		w.handleItem(frame.Data)
	case "end":
		code := ""
		message := ""
		if frame.Error != nil {
			code, message = frame.Error.Code, frame.Error.Message
		}
		w.state.mu.Lock()
		if code != "" {
			w.state.errorReport = &ErrorReport{Code: code, Message: message}
		}
		appendReasons(&w.state.reasonCodes, coverageReasonsFromMeta(frame.Meta))
		w.state.mu.Unlock()
	}
}

// handleItem 处理 ready/traffic/summary 三类 item。
func (w *waitProcess) handleItem(raw json.RawMessage) {
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		w.state.addFrameError("decode item: " + err.Error())
		return
	}
	itemType, _ := data["itemType"].(string)
	switch itemType {
	case "ready":
		w.state.mu.Lock()
		w.state.report.Ready = true
		w.state.report.ObservationID = stringAt(data, "observationId")
		w.state.boundaryKind = stringAt(data, "boundaryKind")
		w.state.report.ReadyAt = stringAt(data, "readyAt")
		if parsed, err := time.Parse("2006-01-02T15:04:05.000Z", w.state.report.ReadyAt); err == nil {
			w.state.readyAt = parsed
		} else {
			w.state.readyAt = time.Now()
		}
		w.state.mu.Unlock()
		select {
		case <-w.readyCh:
		default:
			close(w.readyCh)
		}
	case "traffic":
		w.state.mu.Lock()
		w.state.items++
		w.state.report.Items = w.state.items
		w.state.delivered = append(w.state.delivered, deliveredItemFromData(data))
		w.state.mu.Unlock()
		w.handleTrafficItem(data)
	case "summary":
		w.handleSummary(data)
	}
}

// deliveredItemFromData 提取一条 traffic item 的复核事实。
func deliveredItemFromData(data map[string]any) waitDeliveredItem {
	item := waitDeliveredItem{}
	traffic, _ := data["traffic"].(map[string]any)
	item.TrafficID = stringAt(traffic, "trafficId")
	item.State = stringAt(traffic, "state")
	if completeness, ok := traffic["completeness"].(map[string]any); ok {
		item.Complete = boolAt(completeness, "complete")
		if values, ok := completeness["reasons"].([]any); ok {
			for _, value := range values {
				if text, ok := value.(string); ok {
					item.Reasons = append(item.Reasons, text)
				}
			}
		}
	}
	selected, _ := traffic["selected"].(map[string]any)
	summary, _ := selected["summary"].(map[string]any)
	item.URL = stringAt(summary, "url")
	item.Method = stringAt(summary, "method")
	if raw, ok := summary["status"]; ok {
		if number, ok := raw.(float64); ok {
			status := int(number)
			item.Status = &status
		}
	}
	return item
}

// deliveredItems 返回已交付 item 的副本（done 关闭后调用）。
func (w *waitProcess) deliveredItems() []waitDeliveredItem {
	w.state.mu.Lock()
	defer w.state.mu.Unlock()
	out := make([]waitDeliveredItem, len(w.state.delivered))
	copy(out, w.state.delivered)
	return out
}

// summaryFacts 返回 summary 的 matched/matchedCount。
func (w *waitProcess) summaryFacts() (bool, int, bool) {
	w.state.mu.Lock()
	defer w.state.mu.Unlock()
	if w.state.summary == nil {
		return false, 0, false
	}
	return w.state.summary.Matched, w.state.summary.MatchedCount, true
}

// handleTrafficItem 从 traffic item 里取 URL 并关联发送时刻。
func (w *waitProcess) handleTrafficItem(data map[string]any) {
	traffic, _ := data["traffic"].(map[string]any)
	selected, _ := traffic["selected"].(map[string]any)
	summary, _ := selected["summary"].(map[string]any)
	rawURL, _ := summary["url"].(string)
	token := tokenFromURL(rawURL)
	if token == "" {
		w.state.latency.AddUnmatched()
		return
	}
	send, ok := w.registry.take(token)
	if !ok {
		w.state.latency.AddUnmatched()
		return
	}
	if send.Err != nil {
		w.state.addFrameError(fmt.Sprintf("target %s failed before delivery: %v", send.Path, send.Err))
		return
	}
	w.state.latency.Add(time.Since(send.At))
}

// handleSummary 解析 summary item。
func (w *waitProcess) handleSummary(data map[string]any) {
	summary, _ := data["summary"].(map[string]any)
	if summary == nil {
		w.state.addFrameError("summary item has no summary object")
		return
	}
	report := &SummaryReport{
		Matched:               boolAt(summary, "matched"),
		Reason:                stringAt(summary, "reason"),
		RequestedCount:        intAt(summary, "requestedCount"),
		MatchedCount:          intAt(summary, "matchedCount"),
		WaitedMs:              int64At(summary, "waitedMs"),
		PendingCandidateCount: intAt(summary, "pendingCandidateCount"),
	}
	reasonCodes := coverageReasonsFromSummary(summary)
	counters := &ObserverCounters{}
	if stats, ok := summary["stats"].(map[string]any); ok {
		counters.Polls = int64At(stats, "polls")
		counters.BytesRead = int64At(stats, "readBytes")
		counters.Delivered = intAt(stats, "deliveredTargets")
		counters.Targets = intAt(stats, "selectedTargets") - counters.Delivered
		if pushedDown, ok := stats["pushedDown"].(bool); ok {
			report.PushedDown = pushedDown
		}
	}
	w.state.mu.Lock()
	w.state.summary = report
	w.state.report.Summary = report
	appendReasons(&w.state.reasonCodes, reasonCodes)
	w.state.summaryStats = counters
	w.state.mu.Unlock()
}

// terminate 发送 SIGTERM 并在有界时间内等待退出；SIGTERM 无效时再 Kill（只针对自己的子进程）。
func (w *waitProcess) terminate() {
	w.state.mu.Lock()
	alreadyExited := w.state.reaped
	if !alreadyExited {
		w.state.terminated = true
		w.state.report.TerminatedByHarness = true
	}
	w.state.mu.Unlock()
	if alreadyExited || w.cmd.Process == nil {
		return
	}
	_ = w.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-w.done:
	case <-time.After(10 * time.Second):
		_ = w.cmd.Process.Kill()
		<-w.done
	}
}

// finalReport 返回 wait 的最终报告（在 done 关闭后调用）。
func (w *waitProcess) finalReport() WaitReport {
	w.state.mu.Lock()
	defer w.state.mu.Unlock()
	report := w.state.report
	report.Latency = w.state.latency.Report()
	report.Summary = w.state.summary
	report.Error = w.state.errorReport
	report.Items = w.state.items
	report.Reaped = w.state.reaped
	report.ExitCode = w.state.exitCode
	report.TerminatedByHarness = w.state.terminated
	report.Notes = append(report.Notes, w.state.frameErrors...)
	if len(report.Notes) == 0 {
		report.Notes = []string{}
	}
	return report
}

// counterSnapshot 返回观察者状态文件里的计数（最后一次采样）。
func (w *waitProcess) counterSnapshot() *ObserverCounters {
	observationID := w.observationID()
	if observationID == "" {
		return nil
	}
	return w.collector.observerCounters(observationID)
}

// observationID 返回 ready 帧里的 observationId（并发安全）。
func (w *waitProcess) observationID() string {
	w.state.mu.Lock()
	defer w.state.mu.Unlock()
	return w.state.report.ObservationID
}

// processID 返回子进程 PID；未启动时返回 0。
func (w *waitProcess) processID() int {
	if w == nil || w.cmd == nil || w.cmd.Process == nil {
		return 0
	}
	return w.cmd.Process.Pid
}

// deliveredCount 返回已输出的 traffic item 数（并发安全）。
func (w *waitProcess) deliveredCount() int {
	w.state.mu.Lock()
	defer w.state.mu.Unlock()
	return w.state.items
}

// isReady 返回是否收到 ready 帧（并发安全）。
func (w *waitProcess) isReady() bool {
	w.state.mu.Lock()
	defer w.state.mu.Unlock()
	return w.state.report.Ready
}

// summaryCounters 返回 summary.stats 折算的计数（没有 summary 时为 nil）。
func (w *waitProcess) summaryCounters() *ObserverCounters {
	w.state.mu.Lock()
	defer w.state.mu.Unlock()
	if w.state.summaryStats == nil || w.state.summary == nil {
		return nil
	}
	return w.state.summaryStats
}

// readyTime 返回 ready 时刻；没有 ready 时返回启动时刻。
func (w *waitState) readyTime() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.readyAt.IsZero() {
		return w.readyAt
	}
	return time.Now()
}

// exitCodeValue 返回退出码（只用于诊断）。
func (w *waitState) exitCodeValue() any {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.exitCode != nil {
		return *w.exitCode
	}
	return nil
}

// addFrameError 记录一条帧读取错误（有界）。
func (w *waitState) addFrameError(message string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.frameErrors) >= 8 {
		return
	}
	w.frameErrors = append(w.frameErrors, message)
}

// errorCode 返回 failed end 的错误码。
func (w *waitState) errorCode() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.errorReport == nil {
		return ""
	}
	return w.errorReport.Code
}

// streamFrame 是 NDJSON 帧的公共字段。
type streamFrame struct {
	Type  string          `json:"type"`
	Data  json.RawMessage `json:"data"`
	OK    bool            `json:"ok"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Meta map[string]any `json:"meta"`
}

// coverageReasonsFromSummary 从 summary.source.coverage.reasonCodes 取值。
func coverageReasonsFromSummary(summary map[string]any) []string {
	source, _ := summary["source"].(map[string]any)
	return coverageReasonsFromSource(source)
}

// coverageReasonsFromMeta 从 end.meta.source.coverage.reasonCodes 取值。
func coverageReasonsFromMeta(meta map[string]any) []string {
	source, _ := meta["source"].(map[string]any)
	return coverageReasonsFromSource(source)
}

// coverageReasonsFromSource 从 source DTO 取 reasonCodes。
func coverageReasonsFromSource(source map[string]any) []string {
	if source == nil {
		return nil
	}
	coverage, _ := source["coverage"].(map[string]any)
	if coverage == nil {
		return nil
	}
	values, _ := coverage["reasonCodes"].([]any)
	reasons := make([]string, 0, len(values))
	for _, value := range values {
		if text, ok := value.(string); ok {
			reasons = append(reasons, text)
		}
	}
	return reasons
}

// appendReasons 追加去重后的 reason code。
func appendReasons(target *[]string, reasons []string) {
	seen := make(map[string]bool, len(*target))
	for _, reason := range *target {
		seen[reason] = true
	}
	for _, reason := range reasons {
		if reason == "" || seen[reason] {
			continue
		}
		seen[reason] = true
		*target = append(*target, reason)
	}
}

// stringAt 读取嵌套 map 的字符串字段。
func stringAt(value map[string]any, path ...string) string {
	raw, ok := lookupPath(value, path...)
	if !ok {
		return ""
	}
	text, _ := raw.(string)
	return text
}

// boolAt 读取布尔字段。
func boolAt(value map[string]any, key string) bool {
	raw, ok := value[key]
	if !ok {
		return false
	}
	flag, _ := raw.(bool)
	return flag
}

// intAt 读取整数字段（JSON number 解码成 float64）。
func intAt(value map[string]any, key string) int {
	raw, ok := value[key]
	if !ok {
		return 0
	}
	switch number := raw.(type) {
	case float64:
		return int(number)
	case int:
		return number
	default:
		return 0
	}
}

// int64At 读取 int64 字段。
func int64At(value map[string]any, key string) int64 {
	raw, ok := value[key]
	if !ok {
		return 0
	}
	if number, ok := raw.(float64); ok {
		return int64(number)
	}
	return 0
}

// lookupPath 沿嵌套 map 取值。
func lookupPath(value map[string]any, path ...string) (any, bool) {
	var current any = value
	for _, key := range path {
		object, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		current, ok = object[key]
		if !ok {
			return nil, false
		}
	}
	return current, true
}
