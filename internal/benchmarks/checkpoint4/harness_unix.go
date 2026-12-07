//go:build unix && benchmark

package checkpoint4

// 本文件是检查点 4 性能 harness 的真实进程编排入口（只有 Unix-like 平台实现）。
//
// 为什么放在 `internal/benchmarks/checkpoint4` 而不是 `//go:build benchmark` 测试：
//   - 指标、报告、不变量判定是同包的普通 Go 代码，`make check` 会编译并跑它们的单测；
//   - 真实编排需要 `/bin/ps`、真实 Whistle、临时 HOME/WHISTLE_PATH 和本机端口，不适合进入
//     `make check`；它只由 `scripts/benchmark/checkpoint4` 的 main 调用。
//
// 安全边界：
//   - 只使用 `os.MkdirTemp` 下的临时 HOME/WHISTLE_PATH/workspace，不读写真实 `~/.w2x` 或
//     `~/.WhistleAppData`；
//   - 只启动自己拥有的 `w2x`/Whistle/`traffic wait` 子进程；停止 Whistle 只走 `session kill`，
//     不按命令行模式匹配杀进程；
//   - 只向本机 fixture 发流量，不访问外网；不改系统代理或证书。

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"w2x/internal/process"
	"w2x/internal/session"
	"w2x/internal/session/observers"
	"w2x/internal/storage"
	"w2x/internal/whistle/proc"
)

// Run 执行一次 harness 运行并写出报告。
//
// 失败语义：
//   - 参数/环境错误在启动任何进程前返回；
//   - 场景失败、不变量失败或 harness 自身错误都会写入报告并返回非零 error；
//   - 失败时保留临时目录（除非显式删除），方便复核残留进程/文件。
func Run(ctx context.Context, options Options) (runErr error) {
	opts, err := options.withDefaults()
	if err != nil {
		return err
	}
	if opts.PlanOnly {
		return WritePlan(opts)
	}
	root, err := prepareRoot(opts.Root)
	if err != nil {
		return err
	}
	r := &runner{
		name:      "checkpoint4",
		opts:      opts,
		log:       opts.LogWriter,
		root:      root,
		home:      filepath.Join(root, "home"),
		whistle:   filepath.Join(root, "whistle-data"),
		workspace: filepath.Join(root, "workspace"),
		counter:   filepath.Join(root, "getdata-counter"),
		identity:  process.New(process.Options{}),
		sampler:   &proc.PSSampler{},
	}
	report := r.newReport()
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
		if err := WriteReport(opts.OutPath, report); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("checkpoint4: write report: %w", err))
		}
		if err := writeMarkdown(opts.MarkdownPath, report); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("checkpoint4: write markdown: %w", err))
		}
		if opts.KeepRoot || runErr != nil {
			r.logf("temporary root preserved for inspection: %s", root)
			return
		}
		if err := os.RemoveAll(root); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("checkpoint4: remove temporary root: %w", err))
		}
	}()

	if err := r.prepare(ctx); err != nil {
		return err
	}
	report.Environment = r.environment
	for _, scenario := range SelectScenarios(opts.Scenarios) {
		scenarioReport, invariants := r.runScenario(ctx, scenario)
		report.Scenarios = append(report.Scenarios, scenarioReport)
		report.Invariants = append(report.Invariants, invariants...)
		report.Findings = append(report.Findings, scenarioReport.Findings...)
		if scenarioReport.Status == "failed" {
			r.logf("scenario %s failed: %s", scenario.ID, scenarioReport.Reason)
		}
	}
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
		return errors.New("checkpoint4: hard gate failed: " + strings.Join(failures, "; "))
	}
	return nil
}

// runner 是一次 harness 运行的共享状态。
//
// 检查点 4 与检查点 5 共用这个结构：隔离环境、Whistle 副本插桩、`w2x` 子进程调用、Session
// 生命周期与 kill 收尾都在这里。`name` 只影响日志前缀，报告文件名与 schema 由各自的入口负责。
type runner struct {
	name      string
	opts      Options
	log       io.Writer
	root      string
	home      string
	whistle   string
	workspace string
	counter   string

	binary      string
	whistlePkg  string
	nodePath    string
	env         []string
	identity    process.Identity
	sampler     *proc.PSSampler
	paths       storage.Paths
	observerDir *observers.Reader

	environment Environment
}

// newReport 构造报告骨架。
func (r *runner) newReport() Report {
	status := StatusFull
	if r.opts.Smoke {
		status = StatusSmoke
	}
	now := time.Now()
	maxNoise := 0.0
	for _, scenario := range SelectScenarios(r.opts.Scenarios) {
		if scenario.Noise == nil {
			continue
		}
		if rate := scenario.Noise.RatePerSecond * r.opts.NoiseScale; rate > maxNoise {
			maxNoise = rate
		}
	}
	return Report{
		SchemaVersion: ReportSchemaVersion,
		Kind:          ReportKind,
		Status:        status,
		StartedAt:     FormatTime(now),
		Environment: Environment{
			Platform:  runtime.GOOS + "/" + runtime.GOARCH,
			GoVersion: runtime.Version(),
			Notes:     defaultMetricNotes(),
		},
		Parameters: Parameters{
			DurationSeconds:    r.opts.Duration.Seconds(),
			SampleIntervalMs:   r.opts.SampleInterval.Milliseconds(),
			StatsIntervalMs:    r.opts.StatsInterval.Milliseconds(),
			ScenarioFilter:     append([]string(nil), r.opts.Scenarios...),
			Smoke:              r.opts.Smoke,
			KeepRoot:           r.opts.KeepRoot,
			NoiseRatePerSecond: maxNoise,
		},
		Limitations: defaultLimitations(),
	}
}

// prepare 建立隔离目录、复制并插桩 Whistle、解析 Node 与执行环境。
func (r *runner) prepare(ctx context.Context) error {
	// 托管 Session 的 ownership proof、stop 与进程采样都依赖 ps；不可用时立刻给出明确原因，
	// 而不是等到 session new 才报一个身份错误。
	if err := exec.Command("/bin/ps", "-p", strconv.Itoa(os.Getpid())).Run(); err != nil {
		return fmt.Errorf("checkpoint4: /bin/ps is not executable in this environment: %w", err)
	}
	for _, directory := range []string{r.home, r.whistle, r.workspace, r.counter} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			return fmt.Errorf("checkpoint4: create %s: %w", directory, err)
		}
	}
	binary, err := filepath.Abs(r.opts.Binary)
	if err != nil {
		return err
	}
	info, err := os.Stat(binary)
	if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		return fmt.Errorf("checkpoint4: %s is not an executable w2x binary", binary)
	}
	r.binary = binary

	sourcePackage, err := filepath.Abs(r.opts.WhistlePackage)
	if err != nil {
		return err
	}
	r.whistlePkg = filepath.Join(r.root, "whistle")
	if err := copyTree(sourcePackage, r.whistlePkg); err != nil {
		return fmt.Errorf("checkpoint4: copy Whistle package: %w", err)
	}
	if err := ApplyGetDataCounterPatch(r.whistlePkg, r.counter); err != nil {
		return err
	}
	node, err := resolveNode(r.opts.NodeBin)
	if err != nil {
		return err
	}
	r.nodePath = node
	binDirectory := filepath.Join(r.root, "bin")
	if err := os.MkdirAll(binDirectory, 0o700); err != nil {
		return err
	}
	whistleCLI := filepath.Join(r.whistlePkg, "bin", "whistle.js")
	if _, err := os.Stat(whistleCLI); err != nil {
		return fmt.Errorf("checkpoint4: copied Whistle has no bin/whistle.js: %w", err)
	}
	w2Link := filepath.Join(binDirectory, "w2")
	if err := os.Symlink(whistleCLI, w2Link); err != nil {
		return fmt.Errorf("checkpoint4: link w2: %w", err)
	}
	r.env, err = isolatedEnv(r.home, r.whistle, binDirectory, filepath.Dir(node))
	if err != nil {
		return err
	}
	r.paths, err = storage.NewPaths(r.home)
	if err != nil {
		return err
	}
	reader, err := observers.NewReader(observers.ReaderDeps{Paths: r.paths, Identity: r.identity})
	if err != nil {
		return err
	}
	r.observerDir = reader

	// 环境事实只做展示，取不到不阻断运行；口径说明里已注明这些字段可能为空。
	version := packageVersion(filepath.Join(r.whistlePkg, "package.json"))
	if version == "" {
		return errors.New("checkpoint4: copied Whistle package has no readable version")
	}
	if version != "2.10.9" {
		return fmt.Errorf("checkpoint4: Whistle %s is not the supported 2.10.9", version)
	}
	nodeVersion, _ := r.commandOutput(ctx, 10*time.Second, node, "--version")
	w2xVersion, _ := r.commandOutput(ctx, 10*time.Second, r.binary, "--version")
	load, _ := loadAverage(ctx)
	r.environment = Environment{
		Platform:               runtime.GOOS + "/" + runtime.GOARCH,
		GoVersion:              runtime.Version(),
		NodeVersion:            strings.TrimSpace(nodeVersion),
		WhistleVersion:         version,
		W2XVersion:             strings.TrimSpace(w2xVersion),
		Binary:                 r.binary,
		WhistlePackage:         r.whistlePkg,
		WhistleInstrumentation: "copied package; get-data handler wrapped in-process; per-PID counters every 250ms",
		LoadAverage:            LoadAverage{Start: load, Samples: []LoadSample{}},
		Notes:                  defaultMetricNotes(),
	}
	r.logf("using w2x %s, Whistle %s, node %s", r.binary, version, node)
	return nil
}

// commandOutput 运行一个只读命令并返回合并后的 stdout（失败返回 error，调用方决定是否忽略）。
func (r *runner) commandOutput(ctx context.Context, timeout time.Duration, path string, args ...string) (string, error) {
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	command := exec.CommandContext(commandCtx, path, args...)
	output, err := command.Output()
	if err != nil {
		return "", err
	}
	return string(output), nil
}

// logf 写一行进度。
func (r *runner) logf(format string, args ...any) {
	name := r.name
	if name == "" {
		name = "checkpoint4"
	}
	fmt.Fprintf(r.log, "["+name+"] "+format+"\n", args...)
}

// cliRun 是一次 `w2x` 子进程调用的事实。
type cliRun struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// runCLI 在隔离环境里运行真实的 w2x 二进制。
//
// 返回的 error 只表示“进程没有正常启动/等待失败”；非零退出码放在 ExitCode 里，由调用方结合
// envelope 解释（Session 命令的稳定错误码在 JSON error 里）。
func (r *runner) runCLI(ctx context.Context, timeout time.Duration, extraEnv []string, args ...string) (cliRun, error) {
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	command := exec.CommandContext(commandCtx, r.binary, args...)
	command.Env = append(append([]string(nil), r.env...), extraEnv...)
	var stdout, stderr boundedBuffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	result := cliRun{Stdout: stdout.String(), Stderr: stderr.String()}
	if err == nil {
		return result, nil
	}
	var exitError *exec.ExitError
	if errors.As(err, &exitError) {
		result.ExitCode = exitError.ExitCode()
		return result, nil
	}
	return result, fmt.Errorf("checkpoint4: run %s: %w", strings.Join(args, " "), err)
}

// runSessionStats 调用一次 `session stats` 并解码 data。
//
// 采样器（检查点 4）与 soak（检查点 5）共用这一处：调用方式、超时与失败语义必须一致，否则同一
// 命令在两份报告里会有不同的“失败”定义。错误原样返回，由调用方决定算失败还是算被取消。
func (r *runner) runSessionStats(ctx context.Context, sessionID string) (statsOutput, error) {
	var data statsOutput
	if strings.TrimSpace(sessionID) == "" {
		return data, errors.New("checkpoint4: session ID is required for session stats")
	}
	sampleCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	result, err := r.runCLI(sampleCtx, 20*time.Second, nil,
		"session", "stats", sessionID, "--format", "json")
	if err != nil {
		return data, err
	}
	envelope, err := decodeCLIEnvelope(result, "session", "stats")
	if err != nil {
		return data, err
	}
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		return data, fmt.Errorf("checkpoint4: decode session stats data: %w", err)
	}
	return data, nil
}

// cliEnvelope 是产品 JSON envelope 的最小解码形状。
type cliEnvelope struct {
	OK      bool `json:"ok"`
	Command struct {
		ID          string `json:"id"`
		DataVersion int    `json:"dataVersion"`
	} `json:"command"`
	Data  json.RawMessage `json:"data"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// decodeCLIEnvelope 解码 unary JSON 输出，并把失败变成带 code/stderr 的可诊断错误。
func decodeCLIEnvelope(result cliRun, args ...string) (cliEnvelope, error) {
	var envelope cliEnvelope
	// start 之前的错误（参数、Session 未运行等）由产品写 stderr；成功结果写 stdout。两处都尝试，
	// 失败时才能给出稳定错误码而不是“非 JSON 输出”。
	stdout := strings.TrimSpace(result.Stdout)
	stderr := strings.TrimSpace(result.Stderr)
	text := stdout
	if text == "" {
		text = stderr
	}
	if err := json.Unmarshal([]byte(text), &envelope); err != nil {
		return envelope, fmt.Errorf("checkpoint4: %s returned no JSON envelope (exit %d): %v; stdout=%s; stderr=%s",
			strings.Join(args, " "), result.ExitCode, err, stdout, stderr)
	}
	if !envelope.OK || result.ExitCode != 0 {
		code, message := "", ""
		if envelope.Error != nil {
			code, message = envelope.Error.Code, envelope.Error.Message
		}
		return envelope, fmt.Errorf("checkpoint4: %s failed (exit %d, code %s): %s; stderr=%s",
			strings.Join(args, " "), result.ExitCode, code, message, strings.TrimSpace(result.Stderr))
	}
	return envelope, nil
}

// sessionInfo 是一个已启动 Session 的只读事实。
type sessionInfo struct {
	ID             string
	Name           string
	StatePath      string
	APIPID         int
	ProcessStartID string
	Port           int
	StorageDir     string
	MetadataFile   string
	ErrorFile      string
	ObserversDir   string
}

// sessionNewOutput 是 `session new` 的 data 子集。
type sessionNewOutput struct {
	Changed bool `json:"changed"`
	Session struct {
		Session struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			Lifecycle string `json:"lifecycle"`
		} `json:"session"`
		Durable struct {
			StatePath string `json:"statePath"`
		} `json:"durable"`
	} `json:"session"`
}

// newSession 用真实 `session new` 建立一个隔离 Session。
func (r *runner) newSession(ctx context.Context, scenario Scenario) (*sessionInfo, error) {
	name := "bench-" + scenario.ID + "-" + randomToken(4)
	args := []string{"session", "new", name, "--no-global-plugins"}
	if scenario.RequestCacheSize > 0 {
		args = append(args, "--req-cache-size", strconv.Itoa(scenario.RequestCacheSize))
	}
	result, err := r.runCLI(ctx, 180*time.Second, nil, args...)
	if err != nil {
		return nil, err
	}
	envelope, err := decodeCLIEnvelope(result, args...)
	if err != nil {
		return nil, err
	}
	var data sessionNewOutput
	if err := json.Unmarshal(envelope.Data, &data); err != nil {
		return nil, fmt.Errorf("checkpoint4: decode session new data: %w", err)
	}
	if data.Session.Session.ID == "" || data.Session.Durable.StatePath == "" {
		return nil, fmt.Errorf("checkpoint4: session new returned incomplete data: %s", envelope.Data)
	}
	if data.Session.Session.Lifecycle != "running" {
		return nil, fmt.Errorf("checkpoint4: session %s is %s after new, want running",
			data.Session.Session.ID, data.Session.Session.Lifecycle)
	}
	stateBytes, err := os.ReadFile(data.Session.Durable.StatePath)
	if err != nil {
		return nil, fmt.Errorf("checkpoint4: read session state: %w", err)
	}
	state, err := session.DecodeState(stateBytes)
	if err != nil {
		return nil, fmt.Errorf("checkpoint4: decode session state: %w", err)
	}
	running, ok := state.(*session.RunningState)
	if !ok {
		return nil, fmt.Errorf("checkpoint4: session %s is not running", data.Session.Session.ID)
	}
	if running.CurrentRun.APIPID <= 0 {
		return nil, errors.New("checkpoint4: running session has no Whistle API PID")
	}
	observersDirectory, err := r.paths.ObserversDirectory(data.Session.Session.ID)
	if err != nil {
		return nil, fmt.Errorf("checkpoint4: derive observers directory: %w", err)
	}
	return &sessionInfo{
		ID:             data.Session.Session.ID,
		Name:           data.Session.Session.Name,
		StatePath:      data.Session.Durable.StatePath,
		APIPID:         running.CurrentRun.APIPID,
		ProcessStartID: running.CurrentRun.ProcessStartID,
		Port:           running.CurrentRun.Proxy.Port,
		StorageDir:     running.Storage.StorageDir,
		MetadataFile:   running.CurrentRun.MetadataFile,
		ErrorFile:      running.CurrentRun.ErrorFile,
		ObserversDir:   observersDirectory,
	}, nil
}

// killOutput 是 `session kill` 的 data 子集。
type killOutput struct {
	Changed   bool              `json:"changed"`
	Resources map[string]string `json:"resources"`
}

// killSession 用生产 `session kill` 停止并清理 Session，然后做残留检查。
//
// 不在 harness 里直接给 Whistle 发信号：所有权证明、storage 清理与回执都属于产品路径；harness
// 只挑选“这一次运行是否真的没有残留”的观察事实。
func (r *runner) killSession(ctx context.Context, info *sessionInfo) CleanupReport {
	report := CleanupReport{Notes: []string{}}
	if info == nil {
		// 没有创建 Session 就没有可清理的 owned 资源；这条不变量在本场景为空真。场景本身的失败由
		// Errors/status 报告，不用一个误导性的清理失败重复表达。
		report.SessionKillOK = true
		report.IdentityVerified = true
		report.Notes = append(report.Notes, "no session was created; cleanup invariant is vacuously satisfied")
		return report
	}
	before, err := r.collectIdentities(ctx, info.APIPID)
	if err != nil {
		report.Notes = append(report.Notes, "pre-kill identity snapshot failed: "+err.Error())
	}
	report.IdentityVerified = err == nil && len(before) > 0
	for _, record := range before {
		if !record.Live {
			report.IdentityVerified = false
		}
	}
	args := []string{"session", "kill", info.ID}
	result, runErr := r.runCLI(ctx, r.opts.KillTimeout, nil, args...)
	if runErr != nil {
		report.Notes = append(report.Notes, runErr.Error())
	}
	envelope, decodeErr := decodeCLIEnvelope(result, args...)
	if decodeErr != nil {
		report.Notes = append(report.Notes, decodeErr.Error())
	} else {
		var data killOutput
		if err := json.Unmarshal(envelope.Data, &data); err != nil {
			report.Notes = append(report.Notes, "decode kill data: "+err.Error())
		} else {
			report.ReceiptResources = data.Resources
			report.SessionKillOK = true
			for key, value := range data.Resources {
				if value == "pending" {
					report.SessionKillOK = false
					report.Notes = append(report.Notes, "kill receipt still pending: "+key)
				}
			}
		}
	}
	report.IdentityChecks = r.compareIdentities(ctx, before, &report)
	report.ResidualArtifacts = existingArtifacts(info)
	if len(report.ResidualArtifacts) > 0 {
		report.Notes = append(report.Notes, "session-owned paths still exist after kill")
	}
	return report
}

// identityRecord 是一个进程在 kill 前的身份事实。
type identityRecord struct {
	PID   int
	Token string
	Live  bool
}

// collectIdentities 记录 Whistle 主进程与其 PPID 子孙的 birth identity。
func (r *runner) collectIdentities(ctx context.Context, root int) ([]identityRecord, error) {
	rows, err := r.sampler.Sample(ctx)
	if err != nil {
		return nil, err
	}
	if _, ok := FindProcessRow(rows, root); !ok {
		return nil, fmt.Errorf("Whistle PID %d is not in the process table", root)
	}
	pids := processTreePIDs(rows, root)
	records := make([]identityRecord, 0, len(pids))
	for _, pid := range pids {
		observation := r.identity.Observe(pid)
		record := identityRecord{PID: pid}
		if observation.Status == process.StatusLive {
			record.Token = observation.ProcessStartID
			record.Live = true
		}
		records = append(records, record)
	}
	return records, nil
}

// compareIdentities 在 kill 之后重新观察每个 PID，并按 birth token 判断是否残留。
func (r *runner) compareIdentities(ctx context.Context, before []identityRecord, report *CleanupReport) []IdentityCheck {
	checks := make([]IdentityCheck, 0, len(before))
	for _, record := range before {
		observation := r.identity.Observe(record.PID)
		check := IdentityCheck{
			PID:         record.PID,
			Before:      record.Token,
			AfterStatus: string(observation.Status),
		}
		if observation.Status == process.StatusLive {
			check.After = observation.ProcessStartID
			check.Residual = record.Live && observation.ProcessStartID == record.Token
		}
		if !record.Live {
			check.Before = ""
			report.Notes = append(report.Notes, fmt.Sprintf(
				"PID %d had no birth identity before kill; residual cannot be proven by token", record.PID))
		}
		checks = append(checks, check)
	}
	return checks
}

// existingArtifacts 返回 kill 之后仍存在的、本场景 Session 拥有的路径。
func existingArtifacts(info *sessionInfo) []string {
	candidates := []string{
		info.StatePath,
		info.StorageDir,
		info.MetadataFile,
		info.ErrorFile,
		info.ObserversDir,
	}
	artifacts := make([]string, 0)
	for _, path := range candidates {
		if path == "" {
			continue
		}
		if _, err := os.Lstat(path); err == nil {
			artifacts = append(artifacts, path)
		}
	}
	return artifacts
}

// processTreePIDs 返回 root 与全部 PPID 子孙（BFS，去重）。
func processTreePIDs(rows []proc.ProcessRow, root int) []int {
	children := make(map[int][]int, len(rows))
	for _, row := range rows {
		children[row.PPID] = append(children[row.PPID], row.PID)
	}
	visited := map[int]struct{}{root: {}}
	queue := []int{root}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, child := range children[current] {
			if _, seen := visited[child]; seen {
				continue
			}
			visited[child] = struct{}{}
			queue = append(queue, child)
		}
	}
	pids := make([]int, 0, len(visited))
	for pid := range visited {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	return pids
}

// boundedBuffer 是并发安全、有上限的字节缓冲。
//
// 子进程输出可能非常大（16MiB item 的 NDJSON），必须上限保护；上限之外只记一条截断说明。
type boundedBuffer struct {
	mu        sync.Mutex
	buffer    bytes.Buffer
	limit     int
	truncated bool
}

// Write 实现 io.Writer。
func (b *boundedBuffer) Write(data []byte) (int, error) {
	original := len(data)
	b.mu.Lock()
	defer b.mu.Unlock()
	limit := b.limit
	if limit <= 0 {
		limit = 8 << 20
	}
	remaining := limit - b.buffer.Len()
	if remaining <= 0 {
		b.truncated = true
		return original, nil
	}
	if len(data) > remaining {
		b.truncated = true
		data = data[:remaining]
	}
	_, _ = b.buffer.Write(data)
	return original, nil
}

// String 返回当前内容（截断时附一条说明）。
func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.truncated {
		return b.buffer.String() + "\n[output truncated by harness]"
	}
	return b.buffer.String()
}

// copyTree 用系统 `cp -a` 复制 Whistle 包（保留符号链接与权限）。
//
// 不用 Go 递归复制：npm 布局里有符号链接与平台相关权限，`cp -a` 是这些语义已经验证过的实现。
func copyTree(source, destination string) error {
	if _, err := os.Lstat(destination); err == nil {
		return fmt.Errorf("checkpoint4: destination %s already exists", destination)
	}
	command := exec.Command("cp", "-a", source, destination)
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

// resolveNode 解析 Node 可执行文件的绝对路径。
func resolveNode(explicit string) (string, error) {
	path := explicit
	if path == "" {
		found, err := exec.LookPath("node")
		if err != nil {
			return "", fmt.Errorf("checkpoint4: node is required on PATH: %w", err)
		}
		path = found
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(absolute)
	if err != nil || info.IsDir() {
		return "", fmt.Errorf("checkpoint4: %s is not a Node executable", absolute)
	}
	return absolute, nil
}

// isolatedEnv 构造子进程环境：只保留必要变量，HOME/WHISTLE_PATH/PATH 指向临时环境。
//
// 删除代理变量与 NODE_OPTIONS：前者会让 w2x 子进程或 fixture 客户端把本机流量发到外部代理，
// 后者会改变 Whistle 的启动行为。其余普通变量保留，避免 Node 在不同平台上缺少 locale 等设置。
func isolatedEnv(home, whistlePath, binDirectory, nodeDirectory string) ([]string, error) {
	skip := map[string]struct{}{
		"HOME": {}, "WHISTLE_PATH": {}, "W2X_SESSION": {}, "W2X_FORMAT": {},
		"HTTP_PROXY": {}, "HTTPS_PROXY": {}, "ALL_PROXY": {}, "NO_PROXY": {},
		"http_proxy": {}, "https_proxy": {}, "all_proxy": {}, "no_proxy": {},
		"NODE_OPTIONS": {},
	}
	env := make([]string, 0, len(os.Environ())+3)
	pathValue := ""
	for _, entry := range os.Environ() {
		index := strings.IndexByte(entry, '=')
		if index <= 0 {
			return nil, errors.New("checkpoint4: environment entry is malformed")
		}
		key := entry[:index]
		if _, removed := skip[key]; removed {
			continue
		}
		if key == "PATH" {
			pathValue = entry[index+1:]
			continue
		}
		env = append(env, entry)
	}
	newPath := binDirectory + string(os.PathListSeparator) + nodeDirectory
	if pathValue != "" {
		newPath += string(os.PathListSeparator) + pathValue
	}
	env = append(env,
		"HOME="+home,
		"WHISTLE_PATH="+whistlePath,
		"PATH="+newPath,
	)
	return env, nil
}

// prepareRoot 建立或清理本次运行的临时根目录。
func prepareRoot(explicit string) (string, error) {
	if explicit == "" {
		root, err := os.MkdirTemp("", "w2x-bench-checkpoint4-")
		if err != nil {
			return "", err
		}
		return root, nil
	}
	absolute, err := filepath.Abs(explicit)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(absolute, 0o700); err != nil {
		return "", err
	}
	entries, err := os.ReadDir(absolute)
	if err != nil {
		return "", err
	}
	if len(entries) > 0 {
		return "", fmt.Errorf("checkpoint4: -root %s is not empty", absolute)
	}
	return absolute, nil
}

// packageVersion 读取 package.json 的 version；读取失败返回空串。
func packageVersion(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var document struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		return ""
	}
	return document.Version
}

// randomToken 返回 n 字节随机数的十六进制串。
func randomToken(n int) string {
	const alphabet = "0123456789abcdef"
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		// 随机源失败时退回时间；token 只用于关联，不承担安全职责。
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	for index := range raw {
		raw[index] = alphabet[int(raw[index])%len(alphabet)]
	}
	return string(raw)
}
