//go:build personal

// Package whistlesample 是 personal 产物专用的 Whistle 运行期资源采样器。
//
// 职责：在每条可解析到 running Session 的命令写完诊断之后，若该运行代次（sourceEpoch）
// 距上次采样已超过 10 分钟或从未采过，用现有的 proc.PSSampler 采一次 Whistle 主进程及其
// 进程树的内存/CPU/进程数，追加到 `<HOME>/.w2x/go-v1/personal/whistle/samples.ndjson`。
//
// 边界：
//   - 只在 personal 构建链接（由 cmd/w2x/spec_personal.go 注入）；distribution 不编译本包。
//   - 不写 Session 名、Session UUID 或任何业务流量/配置内容，仅用 sourceEpoch 关联同一次运行。
//   - 主进程不在进程表里时不写全 0 样本；不记磁盘读写（darwin 需 libproc/cgo，本仓库不开 cgo）。
//   - 采样在命令输出和诊断之后执行，不改输出、退出码和 durationMs；所有失败一律吞掉。
package whistlesample

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"w2x/internal/buildinfo"
	"w2x/internal/diagnostics"
	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/whistle/proc"
)

const (
	// SchemaVersion 是资源采样记录的 wire 版本。
	SchemaVersion = 1
	// SamplesFileName 是活动采样文件名。
	SamplesFileName = "samples.ndjson"
	// PreviousSamplesFileName 是轮转后保留的上一份文件名。
	PreviousSamplesFileName = "samples.ndjson.1"
	// MaxFileBytes 是单个采样文件的字节上限（1 MiB）；保留上一份，总占用约 2 MiB。
	MaxFileBytes = 1 << 20
	// DefaultInterval 是同一运行代次（sourceEpoch）的最小采样间隔。
	DefaultInterval = 10 * time.Minute
	// DefaultPSTimeout 是旁路 ps 采样的上限，短于 `session stats` 的 2 s，超时即放弃本次。
	DefaultPSTimeout = time.Second
	// DefaultTailBytes 是节流判断读取活动文件尾部的最大字节数（32 KiB）。
	//
	// 单条样本约 220–260 字节，32 KiB 覆盖最近约 120 条样本，保证每条命令结束时的判断开销有固定上界，
	// 不会随着文件增长到 1 MiB 而整份重读。
	DefaultTailBytes int64 = 32 * 1024

	// timestampFormat 是样本时间戳的固定格式（UTC 毫秒，与 diagnostics/session 一致）。
	timestampFormat = "2006-01-02T15:04:05.000Z"
)

// errUnsafePath 表示采样路径上是符号链接或非普通文件。
var errUnsafePath = errors.New("whistlesample: sample path is not a regular file")

// ProcessSampler 是只读进程表采样端口，生产实现为 *proc.PSSampler。
type ProcessSampler interface {
	// Sample 返回同一时点的进程表快照。
	Sample(ctx context.Context) ([]proc.ProcessRow, error)
}

// Sample 是一条 Whistle 资源采样记录。
//
// 字段集合封闭，不含 Session 名、Session UUID 或任何业务信息，通过 sourceEpoch 把同一次
// Whistle 运行的样本串起来。
type Sample struct {
	// SchemaVersion 恒为 SchemaVersion。
	SchemaVersion int `json:"schemaVersion"`
	// Timestamp 是采样完成时间（UTC 毫秒、Z 结尾）。
	Timestamp string `json:"timestamp"`
	// W2xVersion 是构建注入的 w2x 版本号（不含 personal 后缀）。
	W2xVersion string `json:"w2xVersion"`
	// SourceEpoch 是运行代次（currentRun.incarnationId）。
	SourceEpoch string `json:"sourceEpoch"`
	// StartedAt 是 state 记录的 Whistle 启动时间（currentRun.startedAt）；缺失或非法时省略。
	StartedAt string `json:"startedAt,omitempty"`
	// RSSBytes 是 Whistle 主进程的常驻内存（字节）。
	RSSBytes int64 `json:"rssBytes"`
	// CPUTimeMs 是 Whistle 主进程的累计 CPU 时间（毫秒，来自 ps time 列）。
	CPUTimeMs int64 `json:"cpuTimeMs"`
	// ProcessCount 是主进程加全部子孙进程的数量。
	ProcessCount int `json:"processCount"`
	// TreeRSSBytes 是主进程与全部子孙进程的 RSS 字节之和。
	TreeRSSBytes int64 `json:"treeRssBytes"`
}

// Options 是构造 Collector 所需的配置。
type Options struct {
	// Paths 是 `<HOME>/.w2x/go-v1` 的路径布局；本包只读写 PersonalWhistleDir()。
	Paths storage.Paths
	// Processes 是进程表采样端口；nil 时使用 &proc.PSSampler{Timeout: DefaultPSTimeout}。
	Processes ProcessSampler
	// Now 注入时钟；nil 时使用 time.Now。
	Now func() time.Time
	// Version 是写入样本的版本号；空时使用 buildinfo.Version。
	Version string
	// Interval 是同一 sourceEpoch 的最小采样间隔；<= 0 时使用 DefaultInterval。
	Interval time.Duration
	// PSTimeout 是单次 ps 采样超时；<= 0 时使用 DefaultPSTimeout。
	PSTimeout time.Duration
	// MaxBytes 覆盖单文件上限；<= 0 时使用 MaxFileBytes（仅测试用于触发小文件轮转）。
	MaxBytes int
	// TailBytes 覆盖节流判断读尾部字节数；<= 0 时使用 DefaultTailBytes。
	TailBytes int64
}

// Collector 负责节流判断、采样与安全追加。
type Collector struct {
	options Options
}

// New 构造一个 Whistle 资源采样器。
//
// 构造函数不做任何 I/O，也不验证目录是否存在；所有读写都发生在 Observe 并吞掉失败。
func New(options Options) *Collector {
	if options.Processes == nil {
		timeout := options.PSTimeout
		if timeout <= 0 {
			timeout = DefaultPSTimeout
		}
		options.Processes = &proc.PSSampler{Timeout: timeout}
	}
	if options.Now == nil {
		options.Now = time.Now
	}
	if options.Version == "" {
		options.Version = buildinfo.Version
	}
	if options.Interval <= 0 {
		options.Interval = DefaultInterval
	}
	if options.PSTimeout <= 0 {
		options.PSTimeout = DefaultPSTimeout
	}
	if options.MaxBytes <= 0 {
		options.MaxBytes = MaxFileBytes
	}
	if options.TailBytes <= 0 {
		options.TailBytes = DefaultTailBytes
	}
	return &Collector{options: options}
}

// Observe 满足 diagnostics.AfterAppend 钩子签名。
//
// 只在目标 Session 处于 running 且当前代次超过节流间隔未采样时采一次。所有错误（ps 不可用、
// 超时、主进程已不在、目录不可写、路径不安全）一律吞掉，不写 stderr 也不影响命令结果。
func (c *Collector) Observe(info diagnostics.AfterAppendInfo) {
	if c == nil || c.options.Paths.Root() == "" {
		return
	}
	running, ok := info.State.(*session.RunningState)
	if !ok || running == nil {
		return
	}
	epoch := running.CurrentRun.IncarnationID
	pid := running.CurrentRun.APIPID
	if !session.ValidSessionID(epoch) || pid <= 0 {
		return
	}

	directory := c.options.Paths.PersonalWhistleDir()
	active := filepath.Join(directory, SamplesFileName)
	previous := filepath.Join(directory, PreviousSamplesFileName)
	now := c.options.Now().UTC()
	should, tailNeedsNewline, err := c.checkThrottle(active, previous, epoch, now)
	if err != nil || !should {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), c.options.PSTimeout)
	defer cancel()
	rows, err := c.options.Processes.Sample(ctx)
	if err != nil {
		return
	}
	sample, ok := buildSample(rows, pid, epoch, running.CurrentRun.StartedAt, c.options.Version, c.options.Now().UTC())
	if !ok {
		return
	}
	_ = c.appendSample(sample, tailNeedsNewline)
}

// checkThrottle 有界读取活动文件尾部判断 epoch 是否在节流窗口内已采样；未命中时再查轮转后的上一份。
//
// 任一路径上是符号链接或非普通文件时返回 errUnsafePath，直接放弃采样与写入；文件不存在时跳过该文件。
// 活动文件尾若因上次异常退出没有换行，通过 tailNeedsNewline 通知写入端补换行。
func (c *Collector) checkThrottle(active, previous, epoch string, now time.Time) (should bool, tailNeedsNewline bool, err error) {
	tail, offset, exists, err := readTail(active, c.options.TailBytes)
	if err != nil {
		return false, false, err
	}
	if exists && len(tail) > 0 {
		tailNeedsNewline = tail[len(tail)-1] != '\n'
		if lastAt, found := findLastSampleTime(tail, offset, epoch); found {
			return !withinThrottleWindow(now, lastAt, c.options.Interval), tailNeedsNewline, nil
		}
	}
	// 活动文件未命中时再查上一份（samples.ndjson.1）：另一个 Session 触发轮转后，本代次的最近采样
	// 可能刚被移到上一份，不查上一份会把同一运行代次误判成“从未采过”而立刻重复采样。
	prevTail, prevOffset, prevExists, err := readTail(previous, c.options.TailBytes)
	if err != nil {
		return false, false, err
	}
	if prevExists && len(prevTail) > 0 {
		if lastAt, found := findLastSampleTime(prevTail, prevOffset, epoch); found {
			return !withinThrottleWindow(now, lastAt, c.options.Interval), tailNeedsNewline, nil
		}
	}
	return true, tailNeedsNewline, nil
}

// withinThrottleWindow 判断采样时间是否仍处于节流间隔内。
func withinThrottleWindow(now, lastAt time.Time, interval time.Duration) bool {
	elapsed := now.Sub(lastAt)
	return elapsed >= 0 && elapsed < interval
}

// readTail 读取普通文件末尾最多 limit 字节；文件不存在时 exists=false、err=nil。
//
// 打开前 lstat 拦符号链接与非普通文件，打开后用 os.SameFile 复核 fd，防止顺着软链读取别的文件。
func readTail(path string, limit int64) (tail []byte, offset int64, exists bool, err error) {
	info, err := storage.LstatIfPresent(path)
	if err != nil {
		return nil, 0, false, err
	}
	if info == nil {
		return nil, 0, false, nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, 0, false, errUnsafePath
	}
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, false, nil
		}
		return nil, 0, false, err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil {
		return nil, 0, false, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, 0, false, errUnsafePath
	}
	size := opened.Size()
	if size <= 0 {
		return nil, 0, true, nil
	}
	if size > limit {
		offset = size - limit
	}
	buf := make([]byte, size-offset)
	n, readErr := file.ReadAt(buf, offset)
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return nil, 0, false, readErr
	}
	return buf[:n], offset, true, nil
}

// findLastSampleTime 在尾部字节里从新到旧查找指定 sourceEpoch 的最近一次合法采样时间。
//
// offset > 0 时第一段可能从行中间切开，丢弃到第一个换行；任何损坏或截断的 JSON 行直接跳过，
// 不会 panic 也不会阻断后续采样。
func findLastSampleTime(tail []byte, offset int64, sourceEpoch string) (time.Time, bool) {
	data := tail
	if offset > 0 {
		idx := bytes.IndexByte(data, '\n')
		if idx < 0 {
			return time.Time{}, false
		}
		data = data[idx+1:]
	}
	lines := bytes.Split(data, []byte{'\n'})
	for index := len(lines) - 1; index >= 0; index-- {
		line := bytes.TrimSpace(lines[index])
		if len(line) == 0 {
			continue
		}
		var header struct {
			SourceEpoch string `json:"sourceEpoch"`
			Timestamp   string `json:"timestamp"`
		}
		if err := json.Unmarshal(line, &header); err != nil {
			continue
		}
		if header.SourceEpoch != sourceEpoch {
			continue
		}
		parsed, err := time.Parse(timestampFormat, header.Timestamp)
		if err != nil {
			continue
		}
		return parsed, true
	}
	return time.Time{}, false
}

// buildSample 从进程表快照聚合主进程及整棵树的资源事实。
//
// 主进程不在快照里时返回 ok=false：不写一条全 0 的样本（该情形归 `session stats` 警告）。
func buildSample(
	rows []proc.ProcessRow,
	pid int,
	sourceEpoch string,
	startedAt string,
	version string,
	sampledAt time.Time,
) (Sample, bool) {
	byPID := make(map[int]proc.ProcessRow, len(rows))
	for _, row := range rows {
		byPID[row.PID] = row
	}
	mainRow, present := byPID[pid]
	if !present {
		return Sample{}, false
	}
	if mainRow.RSSBytes < 0 || mainRow.CPUTimeMs < 0 {
		return Sample{}, false
	}
	descendants := proc.CollectDescendants(rows, pid)
	treeRSS := mainRow.RSSBytes
	for _, childPID := range descendants {
		if child, ok := byPID[childPID]; ok && child.RSSBytes > 0 {
			treeRSS += child.RSSBytes
		}
	}
	sample := Sample{
		SchemaVersion: SchemaVersion,
		Timestamp:     sampledAt.UTC().Format(timestampFormat),
		W2xVersion:    version,
		SourceEpoch:   sourceEpoch,
		RSSBytes:      mainRow.RSSBytes,
		CPUTimeMs:     mainRow.CPUTimeMs,
		ProcessCount:  1 + len(descendants),
		TreeRSSBytes:  treeRSS,
	}
	if session.ValidTimestamp(startedAt) {
		sample.StartedAt = startedAt
	}
	return sample, true
}

// appendSample 把样本安全追加到活动文件，必要时轮转并保留上一份。
func (c *Collector) appendSample(sample Sample, tailNeedsNewline bool) error {
	if err := ensureSamplesDirectory(c.options.Paths); err != nil {
		return err
	}
	encoded, err := json.Marshal(sample)
	if err != nil {
		return err
	}
	line := append(encoded, '\n')

	directory := c.options.Paths.PersonalWhistleDir()
	active := filepath.Join(directory, SamplesFileName)
	previous := filepath.Join(directory, PreviousSamplesFileName)

	info, err := storage.LstatIfPresent(active)
	if err != nil {
		return err
	}
	rotated := false
	if info != nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return errUnsafePath
		}
		if info.Size()+int64(len(line)) > int64(c.options.MaxBytes) {
			if err := rotateSamples(active, previous, info, c.options.MaxBytes); err != nil {
				return err
			}
			rotated = true
		}
	}
	before, err := storage.LstatIfPresent(active)
	if err != nil {
		return err
	}
	if before != nil && (before.Mode()&os.ModeSymlink != 0 || !before.Mode().IsRegular()) {
		return errUnsafePath
	}

	payload := line
	// 旧文件尾因崩溃缺换行且未发生轮转时，在本次单次 write 前补一个换行，避免把新样本粘在坏行后面。
	if !rotated && tailNeedsNewline && before != nil && before.Size() > 0 {
		payload = append([]byte{'\n'}, line...)
	}

	file, err := storage.OpenPrivateAppendFile(active)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil {
		return err
	}
	if !opened.Mode().IsRegular() {
		return errUnsafePath
	}
	if before != nil && !os.SameFile(before, opened) {
		return errUnsafePath
	}
	_, err = file.Write(payload)
	return err
}

// rotateSamples 把活动文件轮转为上一份；已超限的大文件直接删除而不挤掉正常历史。
func rotateSamples(active, previous string, info os.FileInfo, limit int) error {
	if info.Size() > int64(limit) {
		return removeRegularFile(active)
	}
	if err := removeRegularFile(previous); err != nil {
		return err
	}
	return os.Rename(active, previous)
}

// removeRegularFile 只删除存在的非符号链接普通文件。
func removeRegularFile(path string) error {
	info, err := storage.LstatIfPresent(path)
	if err != nil {
		return err
	}
	if info == nil {
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return errUnsafePath
	}
	return os.Remove(path)
}

// ensureSamplesDirectory 逐级创建并校验 `<HOME>/.w2x/go-v1/personal/whistle`（0700）。
func ensureSamplesDirectory(paths storage.Paths) error {
	if err := paths.EnsureRoot(); err != nil {
		return err
	}
	if err := storage.EnsurePrivateChildDirectory(paths.PersonalRoot()); err != nil {
		return err
	}
	return storage.EnsurePrivateChildDirectory(paths.PersonalWhistleDir())
}

// NewHook 构造供 diagnostics.DefaultWithAfterAppend 使用的懒路径采样钩子。
//
// HOME 在每次调用时解析，避免装配期固化 HOME；sampler 复用同一个指针实例（PSSampler 首次使用后
// 不可复制，且单实例限额阻止未回收 ps 堆积）。
func NewHook(forHome func() (string, error), sampler ProcessSampler) func(diagnostics.AfterAppendInfo) {
	if sampler == nil {
		sampler = &proc.PSSampler{Timeout: DefaultPSTimeout}
	}
	return func(info diagnostics.AfterAppendInfo) {
		if forHome == nil {
			return
		}
		home, err := forHome()
		if err != nil || home == "" {
			return
		}
		paths, err := storage.NewPaths(home)
		if err != nil {
			return
		}
		New(Options{Paths: paths, Processes: sampler}).Observe(info)
	}
}

// DefaultHook 返回生产用的 personal Whistle 资源采样钩子。
func DefaultHook() func(diagnostics.AfterAppendInfo) {
	return NewHook(os.UserHomeDir, &proc.PSSampler{Timeout: DefaultPSTimeout})
}
