//go:build personal

package whistlesample

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"w2x/internal/diagnostics"
	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/whistle/proc"
)

const (
	epochA = "11111111-1111-4111-8111-111111111111"
	epochB = "22222222-2222-4222-8222-222222222222"
	sessID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
)

// fakeSampler 记录调用次数并返回预设的进程快照或错误。
type fakeSampler struct {
	mu    sync.Mutex
	rows  []proc.ProcessRow
	err   error
	calls int
}

func (f *fakeSampler) Sample(ctx context.Context) ([]proc.ProcessRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return append([]proc.ProcessRow(nil), f.rows...), nil
}

func (f *fakeSampler) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// runningState 构造带指定代次、PID 与启动时间的 running state。
func runningState(epoch string, pid int, startedAt string) *session.RunningState {
	return &session.RunningState{
		Meta: session.Meta{
			ID:   sessID,
			Name: "secret-session-name",
		},
		Status: session.StatusRunning,
		CurrentRun: session.CurrentRun{
			IncarnationID: epoch,
			APIPID:        pid,
			StartedAt:     startedAt,
		},
	}
}

func mustPaths(t *testing.T) storage.Paths {
	t.Helper()
	paths, err := storage.NewPaths(t.TempDir())
	if err != nil {
		t.Fatalf("NewPaths: %v", err)
	}
	return paths
}

func readSamples(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read %s: %v", path, err)
	}
	var out []map[string]any
	for _, raw := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		var row map[string]any
		if err := json.Unmarshal([]byte(trimmed), &row); err != nil {
			t.Fatalf("invalid json line %q: %v", trimmed, err)
		}
		out = append(out, row)
	}
	return out
}

// TestCollectorWritesSampleWithTreeRSSAndPrivacyBoundary 覆盖成功采样、整棵树 RSS 汇总、可选 startedAt 与脱敏边界。
func TestCollectorWritesSampleWithTreeRSSAndPrivacyBoundary(t *testing.T) {
	paths := mustPaths(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	sampler := &fakeSampler{rows: []proc.ProcessRow{
		{PID: 1, PPID: 0, RSSBytes: 999999, CPUTimeMs: 1},
		{PID: 4200, PPID: 1, RSSBytes: 100 << 20, CPUTimeMs: 4520},
		{PID: 4201, PPID: 4200, RSSBytes: 25 << 20, CPUTimeMs: 120},
		{PID: 4202, PPID: 4201, RSSBytes: 10 << 20, CPUTimeMs: 30},
	}}
	collector := New(Options{
		Paths:     paths,
		Processes: sampler,
		Now:       func() time.Time { return now },
		Version:   "0.5.0",
	})
	collector.Observe(diagnostics.AfterAppendInfo{
		FinishedAt: now,
		State:      runningState(epochA, 4200, "2026-12-01T09:00:00.000Z"),
	})

	filePath := filepath.Join(paths.PersonalWhistleDir(), SamplesFileName)
	raw, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("read samples: %v", err)
	}
	// 不得包含 Session 名或 Session UUID。
	for _, forbidden := range []string{"secret-session-name", sessID} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("samples leaked %q: %s", forbidden, raw)
		}
	}
	samples := readSamples(t, filePath)
	if len(samples) != 1 {
		t.Fatalf("samples = %d, want 1", len(samples))
	}
	s := samples[0]
	if s["schemaVersion"] != float64(SchemaVersion) ||
		s["timestamp"] != "2026-12-01T10:00:00.000Z" ||
		s["w2xVersion"] != "0.5.0" ||
		s["sourceEpoch"] != epochA ||
		s["startedAt"] != "2026-12-01T09:00:00.000Z" ||
		s["rssBytes"] != float64(100<<20) ||
		s["cpuTimeMs"] != float64(4520) ||
		s["processCount"] != float64(3) ||
		s["treeRssBytes"] != float64(135<<20) {
		t.Fatalf("unexpected sample = %v", s)
	}

	// 验证目录 0700、文件 0600。
	dirInfo, err := os.Stat(paths.PersonalWhistleDir())
	if err != nil || dirInfo.Mode().Perm() != storage.PrivateDirectoryMode {
		t.Fatalf("dir mode = %v, err=%v", dirInfo, err)
	}
	fileInfo, err := os.Stat(filePath)
	if err != nil || fileInfo.Mode().Perm() != storage.PrivateFileMode {
		t.Fatalf("file mode = %v, err=%v", fileInfo, err)
	}

	// startedAt 缺失时省略该字段，不猜值。
	collector.Observe(diagnostics.AfterAppendInfo{
		FinishedAt: now,
		State:      runningState(epochB, 4200, ""),
	})
	samples = readSamples(t, filePath)
	if len(samples) != 2 {
		t.Fatalf("samples = %d, want 2", len(samples))
	}
	if _, hasStartedAt := samples[1]["startedAt"]; hasStartedAt {
		t.Fatalf("missing startedAt must be omitted: %v", samples[1])
	}
}

// TestCollectorThrottleWithinIntervalAndImmediateOnNewEpoch 覆盖 10 分钟内不重复采、过 10 分钟再采、换代次立刻采。
func TestCollectorThrottleWithinIntervalAndImmediateOnNewEpoch(t *testing.T) {
	paths := mustPaths(t)
	current := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	sampler := &fakeSampler{rows: []proc.ProcessRow{
		{PID: 4200, PPID: 1, RSSBytes: 50 << 20, CPUTimeMs: 100},
	}}
	collector := New(Options{
		Paths:     paths,
		Processes: sampler,
		Now:       func() time.Time { return current },
		Version:   "0.5.0",
	})

	// 第一次：从没采过 -> 采。
	collector.Observe(diagnostics.AfterAppendInfo{State: runningState(epochA, 4200, "")})
	if sampler.callCount() != 1 {
		t.Fatalf("calls = %d, want 1", sampler.callCount())
	}

	// 9 分 59 秒后同代次 -> 节流跳过，不调用 ps。
	current = current.Add(9*time.Minute + 59*time.Second)
	collector.Observe(diagnostics.AfterAppendInfo{State: runningState(epochA, 4200, "")})
	if sampler.callCount() != 1 {
		t.Fatalf("calls within 10m = %d, want 1", sampler.callCount())
	}

	// 同一时刻换新代次 epochB -> 立刻采。
	collector.Observe(diagnostics.AfterAppendInfo{State: runningState(epochB, 4200, "")})
	if sampler.callCount() != 2 {
		t.Fatalf("calls on new epoch = %d, want 2", sampler.callCount())
	}

	// 再过 1 秒（距 epochA 刚好满 10 分钟） -> epochA 再次采。
	current = current.Add(time.Second)
	collector.Observe(diagnostics.AfterAppendInfo{State: runningState(epochA, 4200, "")})
	if sampler.callCount() != 3 {
		t.Fatalf("calls after 10m = %d, want 3", sampler.callCount())
	}

	filePath := filepath.Join(paths.PersonalWhistleDir(), SamplesFileName)
	samples := readSamples(t, filePath)
	if len(samples) != 3 {
		t.Fatalf("samples = %d, want 3", len(samples))
	}
}

// TestCollectorHandlesCorruptTailWithoutPanicOrCorruption 覆盖文件尾损坏时不 panic、不写坏新行。
func TestCollectorHandlesCorruptTailWithoutPanicOrCorruption(t *testing.T) {
	paths := mustPaths(t)
	if err := ensureSamplesDirectory(paths); err != nil {
		t.Fatalf("ensureSamplesDirectory: %v", err)
	}
	filePath := filepath.Join(paths.PersonalWhistleDir(), SamplesFileName)

	// 先写一条 2 分钟前 epochA 的合法行，再追加半截损坏 JSON（无结尾换行）。
	validLine := `{"schemaVersion":1,"timestamp":"2026-12-01T10:00:00.000Z","w2xVersion":"0.5.0","sourceEpoch":"` + epochA + `","rssBytes":1024,"cpuTimeMs":10,"processCount":1,"treeRssBytes":1024}` + "\n"
	corruptTail := `{"schemaVersion":1,"timestamp":"2026-12-01T10:01`
	if err := os.WriteFile(filePath, []byte(validLine+corruptTail), 0o600); err != nil {
		t.Fatalf("seed corrupt tail: %v", err)
	}

	now := time.Date(2026, 12, 1, 10, 2, 0, 0, time.UTC)
	sampler := &fakeSampler{rows: []proc.ProcessRow{
		{PID: 4200, PPID: 1, RSSBytes: 2048, CPUTimeMs: 20},
	}}
	collector := New(Options{
		Paths:     paths,
		Processes: sampler,
		Now:       func() time.Time { return now },
		Version:   "0.5.0",
	})

	// epochA 在损坏行之前 2 分钟刚采过：跳过损坏行后仍能识别到合法行并节流。
	collector.Observe(diagnostics.AfterAppendInfo{State: runningState(epochA, 4200, "")})
	if sampler.callCount() != 0 {
		t.Fatalf("epochA should still be throttled despite corrupt tail, calls = %d", sampler.callCount())
	}

	// 新代次 epochB 触发写入：补换行后再写新样本，保证新行是独立可解析 JSON。
	collector.Observe(diagnostics.AfterAppendInfo{State: runningState(epochB, 4200, "")})
	if sampler.callCount() != 1 {
		t.Fatalf("epochB calls = %d, want 1", sampler.callCount())
	}

	raw, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) < 3 {
		t.Fatalf("expected valid + corrupt + new sample lines, got %q", raw)
	}
	var last map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
		t.Fatalf("new sample line corrupted by previous tail: %q: %v", lines[len(lines)-1], err)
	}
	if last["sourceEpoch"] != epochB || last["rssBytes"] != float64(2048) {
		t.Fatalf("last sample = %v", last)
	}
}

// TestCollectorSkipsMissingMainProcessAndErrors 覆盖主进程不在、非 running、ps 失败时不写样本。
func TestCollectorSkipsMissingMainProcessAndErrors(t *testing.T) {
	t.Run("main pid absent", func(t *testing.T) {
		paths := mustPaths(t)
		sampler := &fakeSampler{rows: []proc.ProcessRow{{PID: 1, PPID: 0, RSSBytes: 1024, CPUTimeMs: 1}}}
		collector := New(Options{Paths: paths, Processes: sampler, Version: "0.5.0"})
		collector.Observe(diagnostics.AfterAppendInfo{State: runningState(epochA, 4200, "")})
		if sampler.callCount() != 1 {
			t.Fatalf("calls = %d, want 1", sampler.callCount())
		}
		if _, err := os.Stat(paths.PersonalWhistleDir()); !os.IsNotExist(err) {
			t.Fatalf("missing main pid must not create sample file/dir: %v", err)
		}
	})

	t.Run("ps error swallowed", func(t *testing.T) {
		paths := mustPaths(t)
		sampler := &fakeSampler{err: errors.New("proc: process stats snapshot timed out")}
		collector := New(Options{Paths: paths, Processes: sampler, Version: "0.5.0"})
		collector.Observe(diagnostics.AfterAppendInfo{State: runningState(epochA, 4200, "")})
		if _, err := os.Stat(paths.PersonalWhistleDir()); !os.IsNotExist(err) {
			t.Fatalf("ps error must not create sample file/dir: %v", err)
		}
	})

	t.Run("stopped state skipped without ps", func(t *testing.T) {
		paths := mustPaths(t)
		sampler := &fakeSampler{rows: []proc.ProcessRow{{PID: 4200, PPID: 1, RSSBytes: 1024, CPUTimeMs: 1}}}
		collector := New(Options{Paths: paths, Processes: sampler, Version: "0.5.0"})
		collector.Observe(diagnostics.AfterAppendInfo{State: &session.StoppedState{Status: session.StatusStopped}})
		if sampler.callCount() != 0 {
			t.Fatalf("stopped session must not invoke ps, calls = %d", sampler.callCount())
		}
	})
}

// TestCollectorRotatesAndRejectsSymlink 覆盖 1 MiB 轮转（保留上一份）与符号链接拒绝。
func TestCollectorRotatesAndRejectsSymlink(t *testing.T) {
	t.Run("rotates and keeps one previous", func(t *testing.T) {
		paths := mustPaths(t)
		current := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		sampler := &fakeSampler{rows: []proc.ProcessRow{{PID: 4200, PPID: 1, RSSBytes: 1024, CPUTimeMs: 1}}}
		collector := New(Options{
			Paths:     paths,
			Processes: sampler,
			Now:       func() time.Time { return current },
			Version:   "0.5.0",
			MaxBytes:  450,
		})
		for i := 0; i < 6; i++ {
			collector.Observe(diagnostics.AfterAppendInfo{State: runningState(epochA, 4200, "")})
			current = current.Add(11 * time.Minute)
		}
		dir := paths.PersonalWhistleDir()
		active := filepath.Join(dir, SamplesFileName)
		previous := filepath.Join(dir, PreviousSamplesFileName)
		if samples := readSamples(t, active); len(samples) == 0 {
			t.Fatal("active sample file must contain valid lines")
		}
		if samples := readSamples(t, previous); len(samples) == 0 {
			t.Fatal("previous rotated file must exist with valid lines")
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		for _, entry := range entries {
			if entry.Name() != SamplesFileName && entry.Name() != PreviousSamplesFileName {
				t.Fatalf("unexpected file %q in whistle samples dir", entry.Name())
			}
		}
	})

	t.Run("rejects symlinked sample file", func(t *testing.T) {
		paths := mustPaths(t)
		if err := ensureSamplesDirectory(paths); err != nil {
			t.Fatalf("ensureSamplesDirectory: %v", err)
		}
		victim := filepath.Join(t.TempDir(), "victim.ndjson")
		if err := os.WriteFile(victim, []byte("keep\n"), 0o600); err != nil {
			t.Fatalf("write victim: %v", err)
		}
		active := filepath.Join(paths.PersonalWhistleDir(), SamplesFileName)
		if err := os.Symlink(victim, active); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		sampler := &fakeSampler{rows: []proc.ProcessRow{{PID: 4200, PPID: 1, RSSBytes: 1024, CPUTimeMs: 1}}}
		collector := New(Options{Paths: paths, Processes: sampler, Version: "0.5.0"})
		collector.Observe(diagnostics.AfterAppendInfo{State: runningState(epochA, 4200, "")})
		if sampler.callCount() != 0 {
			t.Fatalf("symlinked sample file must abort before ps, calls = %d", sampler.callCount())
		}
		got, err := os.ReadFile(victim)
		if err != nil || string(got) != "keep\n" {
			t.Fatalf("victim modified: %q (%v)", got, err)
		}
	})
}

// TestCollectorBoundedTailReadOnLargeFile 覆盖大文件只读尾部有界字节仍能命中近期代次。
func TestCollectorBoundedTailReadOnLargeFile(t *testing.T) {
	paths := mustPaths(t)
	if err := ensureSamplesDirectory(paths); err != nil {
		t.Fatalf("ensureSamplesDirectory: %v", err)
	}
	filePath := filepath.Join(paths.PersonalWhistleDir(), SamplesFileName)
	// 先写入超过 TailBytes 的历史噪声行，再在末尾追加最近一次 epochA。
	var b strings.Builder
	oldLine := `{"schemaVersion":1,"timestamp":"2026-12-01T08:00:00.000Z","w2xVersion":"0.5.0","sourceEpoch":"` + epochB + `","rssBytes":1024,"cpuTimeMs":1,"processCount":1,"treeRssBytes":1024}` + "\n"
	for b.Len() < 4096 {
		b.WriteString(oldLine)
	}
	b.WriteString(`{"schemaVersion":1,"timestamp":"2026-12-01T10:00:00.000Z","w2xVersion":"0.5.0","sourceEpoch":"` + epochA + `","rssBytes":1024,"cpuTimeMs":1,"processCount":1,"treeRssBytes":1024}` + "\n")
	if err := os.WriteFile(filePath, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("seed large file: %v", err)
	}

	now := time.Date(2026, 12, 1, 10, 5, 0, 0, time.UTC)
	sampler := &fakeSampler{rows: []proc.ProcessRow{{PID: 4200, PPID: 1, RSSBytes: 1024, CPUTimeMs: 1}}}
	collector := New(Options{
		Paths:     paths,
		Processes: sampler,
		Now:       func() time.Time { return now },
		Version:   "0.5.0",
		TailBytes: 1024,
	})
	collector.Observe(diagnostics.AfterAppendInfo{State: runningState(epochA, 4200, "")})
	if sampler.callCount() != 0 {
		t.Fatalf("recent epochA inside tail window must be throttled, calls = %d", sampler.callCount())
	}
}

// TestCollectorThrottlesAcrossRotation 覆盖跨轮转、不同 epoch 串行时原代次不被重复采样。
//
// 复现路径：epochA 采样 → epochB 的样本触发轮转，把 epochA 移入 samples.ndjson.1 → 10 分钟内再对
// epochA 执行命令必须仍命中节流（总 ps 调用 2 次而非 3 次）；满 10 分钟后才重新采一次。
func TestCollectorThrottlesAcrossRotation(t *testing.T) {
	paths := mustPaths(t)
	current := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	sampler := &fakeSampler{rows: []proc.ProcessRow{
		{PID: 4200, PPID: 1, RSSBytes: 50 << 20, CPUTimeMs: 100},
	}}
	// 单条样本约 200 字节，上限 300 字节使第 2 条样本触发轮转。
	collector := New(Options{
		Paths:     paths,
		Processes: sampler,
		Now:       func() time.Time { return current },
		Version:   "0.5.0",
		MaxBytes:  300,
	})

	collector.Observe(diagnostics.AfterAppendInfo{State: runningState(epochA, 4200, "")})
	if sampler.callCount() != 1 {
		t.Fatalf("after epochA: calls = %d, want 1", sampler.callCount())
	}

	current = current.Add(time.Minute)
	collector.Observe(diagnostics.AfterAppendInfo{State: runningState(epochB, 4200, "")})
	if sampler.callCount() != 2 {
		t.Fatalf("after epochB rotation: calls = %d, want 2", sampler.callCount())
	}
	// 确认确实发生轮转：epochA 在上一份，epochB 在活动文件。
	dir := paths.PersonalWhistleDir()
	activeSamples := readSamples(t, filepath.Join(dir, SamplesFileName))
	prevSamples := readSamples(t, filepath.Join(dir, PreviousSamplesFileName))
	if len(activeSamples) != 1 || activeSamples[0]["sourceEpoch"] != epochB {
		t.Fatalf("active samples = %v, want only epochB", activeSamples)
	}
	if len(prevSamples) != 1 || prevSamples[0]["sourceEpoch"] != epochA {
		t.Fatalf("previous samples = %v, want only epochA", prevSamples)
	}

	// 10 分钟内再次观察 epochA：必须从 samples.ndjson.1 命中节流，不再调 ps。
	current = current.Add(time.Minute)
	collector.Observe(diagnostics.AfterAppendInfo{State: runningState(epochA, 4200, "")})
	if sampler.callCount() != 2 {
		t.Fatalf("epochA within 10m after rotation must be throttled, calls = %d, want 2", sampler.callCount())
	}

	// 距 epochA 满 10 分钟后允许再次采样。
	current = current.Add(8 * time.Minute)
	collector.Observe(diagnostics.AfterAppendInfo{State: runningState(epochA, 4200, "")})
	if sampler.callCount() != 3 {
		t.Fatalf("epochA after 10m must sample again, calls = %d, want 3", sampler.callCount())
	}
}

// TestCollectorPreviousFileEdgeCases 覆盖上一份文件不存在、损坏、是符号链接时的安全行为。
func TestCollectorPreviousFileEdgeCases(t *testing.T) {
	t.Run("previous missing", func(t *testing.T) {
		paths := mustPaths(t)
		if err := ensureSamplesDirectory(paths); err != nil {
			t.Fatalf("ensureSamplesDirectory: %v", err)
		}
		active := filepath.Join(paths.PersonalWhistleDir(), SamplesFileName)
		otherLine := `{"schemaVersion":1,"timestamp":"2026-12-01T10:00:00.000Z","w2xVersion":"0.5.0","sourceEpoch":"` + epochB + `","rssBytes":1024,"cpuTimeMs":1,"processCount":1,"treeRssBytes":1024}` + "\n"
		if err := os.WriteFile(active, []byte(otherLine), 0o600); err != nil {
			t.Fatalf("write active: %v", err)
		}
		sampler := &fakeSampler{rows: []proc.ProcessRow{{PID: 4200, PPID: 1, RSSBytes: 2048, CPUTimeMs: 2}}}
		now := time.Date(2026, 12, 1, 10, 1, 0, 0, time.UTC)
		collector := New(Options{Paths: paths, Processes: sampler, Now: func() time.Time { return now }, Version: "0.5.0"})
		collector.Observe(diagnostics.AfterAppendInfo{State: runningState(epochA, 4200, "")})
		if sampler.callCount() != 1 {
			t.Fatalf("calls = %d, want 1 when previous does not exist", sampler.callCount())
		}
	})

	t.Run("previous corrupt", func(t *testing.T) {
		paths := mustPaths(t)
		if err := ensureSamplesDirectory(paths); err != nil {
			t.Fatalf("ensureSamplesDirectory: %v", err)
		}
		dir := paths.PersonalWhistleDir()
		otherLine := `{"schemaVersion":1,"timestamp":"2026-12-01T10:00:00.000Z","w2xVersion":"0.5.0","sourceEpoch":"` + epochB + `","rssBytes":1024,"cpuTimeMs":1,"processCount":1,"treeRssBytes":1024}` + "\n"
		if err := os.WriteFile(filepath.Join(dir, SamplesFileName), []byte(otherLine), 0o600); err != nil {
			t.Fatalf("write active: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, PreviousSamplesFileName), []byte(`{corrupt-json-without-newline`), 0o600); err != nil {
			t.Fatalf("write corrupt previous: %v", err)
		}
		sampler := &fakeSampler{rows: []proc.ProcessRow{{PID: 4200, PPID: 1, RSSBytes: 2048, CPUTimeMs: 2}}}
		now := time.Date(2026, 12, 1, 10, 1, 0, 0, time.UTC)
		collector := New(Options{Paths: paths, Processes: sampler, Now: func() time.Time { return now }, Version: "0.5.0"})
		collector.Observe(diagnostics.AfterAppendInfo{State: runningState(epochA, 4200, "")})
		if sampler.callCount() != 1 {
			t.Fatalf("calls = %d, want 1 when previous is corrupt", sampler.callCount())
		}
		samples := readSamples(t, filepath.Join(dir, SamplesFileName))
		if len(samples) != 2 || samples[1]["sourceEpoch"] != epochA {
			t.Fatalf("active samples after corrupt previous = %v", samples)
		}
	})

	t.Run("previous symlink fails closed", func(t *testing.T) {
		paths := mustPaths(t)
		if err := ensureSamplesDirectory(paths); err != nil {
			t.Fatalf("ensureSamplesDirectory: %v", err)
		}
		dir := paths.PersonalWhistleDir()
		victim := filepath.Join(t.TempDir(), "victim.ndjson")
		if err := os.WriteFile(victim, []byte("keep\n"), 0o600); err != nil {
			t.Fatalf("write victim: %v", err)
		}
		if err := os.Symlink(victim, filepath.Join(dir, PreviousSamplesFileName)); err != nil {
			t.Fatalf("symlink previous: %v", err)
		}
		sampler := &fakeSampler{rows: []proc.ProcessRow{{PID: 4200, PPID: 1, RSSBytes: 2048, CPUTimeMs: 2}}}
		now := time.Date(2026, 12, 1, 10, 1, 0, 0, time.UTC)
		collector := New(Options{Paths: paths, Processes: sampler, Now: func() time.Time { return now }, Version: "0.5.0"})
		collector.Observe(diagnostics.AfterAppendInfo{State: runningState(epochA, 4200, "")})
		if sampler.callCount() != 0 {
			t.Fatalf("symlinked previous must fail closed before ps, calls = %d", sampler.callCount())
		}
		got, err := os.ReadFile(victim)
		if err != nil || string(got) != "keep\n" {
			t.Fatalf("victim modified: %q (%v)", got, err)
		}
	})
}
