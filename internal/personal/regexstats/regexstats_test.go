//go:build personal

package regexstats

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"w2x/internal/buildinfo"
	trafficcmd "w2x/internal/commands/traffic"
	"w2x/internal/protocol"
	"w2x/internal/storage"
	"w2x/internal/traffic/filter"
)

// 本文件验证 personal 正则专项统计的落盘事实：记录格式、meta 范围、轮转、权限、并发追加与写失败
// 的吞掉语义。
//
// 全部用例在临时 HOME 里跑，不读写用户真实的 `~/.w2x`；不启动 Whistle，也不绑定端口。

// fixedNow 返回固定时钟，让时间字段可以被逐字断言。
func fixedNow() time.Time {
	return time.Date(2026, 11, 9, 10, 0, 0, 0, time.UTC)
}

// testPaths 在临时 HOME 上构造路径布局。
func testPaths(t *testing.T) storage.Paths {
	t.Helper()
	paths, err := storage.NewPaths(t.TempDir())
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	return paths
}

// newTestRecorder 构造带固定时钟与固定版本的记录器。
func newTestRecorder(t *testing.T, paths storage.Paths) *Recorder {
	t.Helper()
	return New(Options{
		Paths:      paths,
		Descriptor: protocol.Descriptor{ID: "traffic.search", DataVersion: 2},
		Now:        fixedNow,
		Version:    "v9.9.9-test",
		Flavor:     string(buildinfo.FlavorPersonal),
	})
}

// readLines 读取统计文件的行。
func readLines(t *testing.T, path string) []string {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = file.Close() }()
	var lines []string
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan %s: %v", path, err)
	}
	return lines
}

// decodeLine 解析一行 JSON 对象。
func decodeLine(t *testing.T, line string) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal([]byte(line), &value); err != nil {
		t.Fatalf("decode %q: %v", line, err)
	}
	return value
}

// commandRecords 返回文件里的命令级记录（跳过 meta 行）。
func commandRecords(t *testing.T, path string) []map[string]any {
	t.Helper()
	lines := readLines(t, path)
	records := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		record := decodeLine(t, line)
		if record["recordType"] == recordTypeMeta {
			continue
		}
		records = append(records, record)
	}
	return records
}

// TestRecorderWritesMetaAndCommandRecord 校验首行 meta 与一条完整命令记录的形状。
func TestRecorderWritesMetaAndCommandRecord(t *testing.T) {
	paths := testPaths(t)
	recorder := newTestRecorder(t, paths)
	recorder.ObserveRegexCompile(filter.RegexCompileEvent{
		Field: filter.FieldResBody, Flags: "i", Outcome: filter.RegexOutcomeCompiled,
	})
	recorder.ObserveRegexCompile(filter.RegexCompileEvent{
		Field: filter.FieldURL, Flags: "", Outcome: filter.RegexOutcomeUnsupported, Construct: filter.ConstructLookbehind,
	})
	recorder.Flush(protocolTerminal(protocol.CategoryUsage, filter.CodeRegexUnsupported))

	path := filepath.Join(paths.PersonalRegexDir(), StatsFileName)
	lines := readLines(t, path)
	if len(lines) != 2 {
		t.Fatalf("lines = %d (%v)", len(lines), lines)
	}
	meta := decodeLine(t, lines[0])
	if meta["recordType"] != recordTypeMeta {
		t.Fatalf("first line is not meta: %v", meta)
	}
	if meta["since"] != "2026-11-09T10:00:00.000Z" {
		t.Fatalf("meta.since = %v", meta["since"])
	}
	if meta["version"] != "v9.9.9-test" || meta["flavor"] != "personal" {
		t.Fatalf("meta = %v", meta)
	}

	record := decodeLine(t, lines[1])
	if record["recordType"] != recordTypeCommand {
		t.Fatalf("record = %v", record)
	}
	for key, want := range map[string]any{
		"at":         "2026-11-09T10:00:00.000Z",
		"version":    "v9.9.9-test",
		"flavor":     "personal",
		"descriptor": "traffic.search/2",
		"regexCount": float64(2),
	} {
		if record[key] != want {
			t.Fatalf("record.%s = %v, want %v", key, record[key], want)
		}
	}
	regexes, ok := record["regexes"].([]any)
	if !ok || len(regexes) != 2 {
		t.Fatalf("regexes = %v", record["regexes"])
	}
	first, _ := regexes[0].(map[string]any)
	if first["field"] != "res.body" || first["flags"] != "i" ||
		first["outcome"] != "compiled" || first["construct"] != "" {
		t.Fatalf("regexes[0] = %v", first)
	}
	second, _ := regexes[1].(map[string]any)
	if second["field"] != "url" || second["flags"] != "" ||
		second["outcome"] != "unsupported" || second["construct"] != filter.ConstructLookbehind {
		t.Fatalf("regexes[1] = %v", second)
	}
	terminal, _ := record["terminal"].(map[string]any)
	if terminal["status"] != terminalError || terminal["category"] != "usage" ||
		terminal["code"] != filter.CodeRegexUnsupported {
		t.Fatalf("terminal = %v", terminal)
	}
}

// TestRecorderWritesZeroRegexRecord 校验没有正则的命令写 regexCount=0 且 regexes 是空数组。
//
// 空数组而不是 null：汇总脚本可以直接遍历，不必区分两种空值。
func TestRecorderWritesZeroRegexRecord(t *testing.T) {
	paths := testPaths(t)
	recorder := newTestRecorder(t, paths)
	recorder.Flush(terminalOKRecord())
	record := commandRecords(t, filepath.Join(paths.PersonalRegexDir(), StatsFileName))[0]
	if record["regexCount"] != float64(0) {
		t.Fatalf("regexCount = %v", record["regexCount"])
	}
	regexes, ok := record["regexes"].([]any)
	if !ok || len(regexes) != 0 {
		t.Fatalf("regexes = %v", record["regexes"])
	}
	terminal, _ := record["terminal"].(map[string]any)
	if terminal["status"] != terminalOK {
		t.Fatalf("terminal = %v", terminal)
	}
	// 成功记录不带 category/code：字段存在会让读方以为有一个分类 unknown 的错误。
	if _, present := terminal["category"]; present {
		t.Fatalf("success terminal has category: %v", terminal)
	}
	if _, present := terminal["code"]; present {
		t.Fatalf("success terminal has code: %v", terminal)
	}
}

// TestRecorderIgnoresSecondFlush 校验同一命令重复 flush 只写一行。
func TestRecorderIgnoresSecondFlush(t *testing.T) {
	paths := testPaths(t)
	recorder := newTestRecorder(t, paths)
	recorder.ObserveRegexCompile(filter.RegexCompileEvent{
		Field: filter.FieldURL, Outcome: filter.RegexOutcomeCompiled,
	})
	recorder.Flush(terminalOKRecord())
	recorder.Flush(protocolTerminal(protocol.CategoryOperational, filter.CodeEvaluationTimeout))
	// 收尾之后迟到的编译事件也不能进入记录。
	recorder.ObserveRegexCompile(filter.RegexCompileEvent{
		Field: filter.FieldURL, Outcome: filter.RegexOutcomeCompiled,
	})
	path := filepath.Join(paths.PersonalRegexDir(), StatsFileName)
	if lines := readLines(t, path); len(lines) != 2 {
		t.Fatalf("lines = %v", lines)
	}
	record := commandRecords(t, path)[0]
	if terminal, _ := record["terminal"].(map[string]any); terminal["status"] != terminalOK {
		t.Fatalf("terminal = %v", terminal)
	}
	if record["regexCount"] != float64(1) {
		t.Fatalf("regexCount = %v", record["regexCount"])
	}
}

// TestMaxFileBytesIsOneMebibyte 锁住生产轮转上限。
//
// 轮转上限是容量承诺（统计占用最多约 2 MiB），因此它必须是一个显式数字，而不是从别处推导出来的值。
func TestMaxFileBytesIsOneMebibyte(t *testing.T) {
	if MaxFileBytes != 1<<20 {
		t.Fatalf("MaxFileBytes = %d", MaxFileBytes)
	}
	if got := New(Options{}).options.MaxBytes; got != MaxFileBytes {
		t.Fatalf("default MaxBytes = %d", got)
	}
}

// TestRecorderRotationKeepsPreviousFile 校验轮转后保留上一份，且新文件重新写 meta。
//
// 用例用 4 KiB 的注入上限而不是 1 MiB：轮转判定与上限数值无关，而真的写满 1 MiB 要在慢速文件系统上
// 打开文件上千次。1 MiB 这个生产默认值由 TestMaxFileBytesIsOneMebibyte 单独锁住。
func TestRecorderRotationKeepsPreviousFile(t *testing.T) {
	paths := testPaths(t)
	const limit = 4096
	active := filepath.Join(paths.PersonalRegexDir(), StatsFileName)
	previous := filepath.Join(paths.PersonalRegexDir(), PreviousStatsFileName)

	// 每条记录带 8 个正则（表达式允许的上限），约 900 字节：写几条就会触发轮转。
	events := make([]filter.RegexCompileEvent, 0, 8)
	for index := 0; index < 8; index++ {
		events = append(events, filter.RegexCompileEvent{
			Field: filter.FieldResBody, Flags: "ims", Outcome: filter.RegexOutcomeSyntaxInvalid,
		})
	}
	for index := 0; ; index++ {
		recorder := New(Options{
			Paths:      paths,
			Descriptor: protocol.Descriptor{ID: "traffic.search", DataVersion: 2},
			Now:        fixedNow,
			Version:    "v9.9.9-test",
			Flavor:     "personal",
			MaxBytes:   limit,
		})
		for _, event := range events {
			recorder.ObserveRegexCompile(event)
		}
		recorder.Flush(terminalOKRecord())
		info, err := os.Lstat(active)
		if err != nil {
			t.Fatalf("lstat active: %v", err)
		}
		if info.Size() > limit {
			t.Fatalf("active file grew to %d bytes without rotation", info.Size())
		}
		if _, err := os.Lstat(previous); err == nil {
			break
		}
		if index > 100 {
			t.Fatal("rotation never happened")
		}
	}
	// 上一份必须自己也以 meta 开头：轮转后的读方要靠它确定记录范围起点。
	previousLines := readLines(t, previous)
	if meta := decodeLine(t, previousLines[0]); meta["recordType"] != recordTypeMeta {
		t.Fatalf("previous first line = %v", meta)
	}
	// 轮转后活动文件重新从 meta 开始，并且已经带上触发轮转的那条记录。
	activeLines := readLines(t, active)
	if len(activeLines) < 2 {
		t.Fatalf("active lines = %d", len(activeLines))
	}
	if meta := decodeLine(t, activeLines[0]); meta["recordType"] != recordTypeMeta {
		t.Fatalf("active first line = %v", meta)
	}
	if command := decodeLine(t, activeLines[len(activeLines)-1]); command["recordType"] != recordTypeCommand {
		t.Fatalf("last active line = %v", command)
	}
	previousInfo, err := os.Lstat(previous)
	if err != nil {
		t.Fatalf("lstat previous: %v", err)
	}
	if previousInfo.Size() > limit {
		t.Fatalf("previous file = %d bytes, want at most %d", previousInfo.Size(), limit)
	}
}

// TestRecorderModesArePrivate 校验目录 0700、文件 0600。
func TestRecorderModesArePrivate(t *testing.T) {
	paths := testPaths(t)
	newTestRecorder(t, paths).Flush(terminalOKRecord())

	for _, directory := range []string{paths.PersonalRoot(), paths.PersonalRegexDir()} {
		info, err := os.Lstat(directory)
		if err != nil {
			t.Fatalf("lstat %s: %v", directory, err)
		}
		if !info.IsDir() || info.Mode().Perm() != storage.PrivateDirectoryMode {
			t.Fatalf("%s mode = %v", directory, info.Mode())
		}
	}
	info, err := os.Lstat(filepath.Join(paths.PersonalRegexDir(), StatsFileName))
	if err != nil {
		t.Fatalf("lstat stats: %v", err)
	}
	if info.Mode().Perm() != storage.PrivateFileMode {
		t.Fatalf("stats mode = %v", info.Mode())
	}
}

// TestRecorderAppendsConcurrentlyWithoutTornLines 校验并发命令不会写出交错半行。
//
// O_APPEND 的单次 write 是原子的，因此多个 goroutine 各自用独立记录器并发 flush 之后，每一行都必须
// 是完整可解析的 JSON，命令记录数必须等于命令数。首次并发创建文件时多个写方都会看到空文件并各写一行
// meta：因此这里只要求“第一行是 meta、meta 行本身可解析”，不要求全局只有一个 meta（见格式文档）。
func TestRecorderAppendsConcurrentlyWithoutTornLines(t *testing.T) {
	paths := testPaths(t)
	const workers = 8
	const perWorker = 8

	var waitGroup sync.WaitGroup
	start := make(chan struct{})
	for worker := 0; worker < workers; worker++ {
		waitGroup.Add(1)
		go func(worker int) {
			defer waitGroup.Done()
			<-start
			for index := 0; index < perWorker; index++ {
				recorder := New(Options{
					Paths:      paths,
					Descriptor: protocol.Descriptor{ID: "traffic.wait", DataVersion: 2},
					Now:        fixedNow,
					Version:    "v9.9.9-test",
					Flavor:     "personal",
				})
				recorder.ObserveRegexCompile(filter.RegexCompileEvent{
					Field: filter.FieldURL, Flags: "i", Outcome: filter.RegexOutcomeCompiled,
				})
				recorder.Flush(terminalOKRecord())
			}
		}(worker)
	}
	close(start)
	waitGroup.Wait()

	path := filepath.Join(paths.PersonalRegexDir(), StatsFileName)
	lines := readLines(t, path)
	if first := decodeLine(t, lines[0]); first["recordType"] != recordTypeMeta {
		t.Fatalf("first line = %v", first)
	}
	commands := 0
	metas := 0
	for index, line := range lines {
		record := decodeLine(t, line)
		switch record["recordType"] {
		case recordTypeCommand:
			commands++
			regexes, ok := record["regexes"].([]any)
			if !ok || len(regexes) != 1 {
				t.Fatalf("line %d regexes = %v", index, record["regexes"])
			}
		case recordTypeMeta:
			metas++
		default:
			t.Fatalf("line %d type = %v", index, record["recordType"])
		}
	}
	if commands != workers*perWorker {
		t.Fatalf("command records = %d, want %d", commands, workers*perWorker)
	}
	if metas < 1 {
		t.Fatalf("meta records = %d", metas)
	}
}

// TestRecorderSwallowsWriteFailures 校验统计不可写时不报错、不创建文件。
//
// personal 目录被替换成符号链接时，storage 的 owned 目录原语会拒绝写入；Flush 没有返回值，因此
// 命令完全不受影响，链接目标也不会被写入。
func TestRecorderSwallowsWriteFailures(t *testing.T) {
	home := t.TempDir()
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	if err := paths.EnsureRoot(); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	target := t.TempDir()
	if err := os.Symlink(target, paths.PersonalRoot()); err != nil {
		t.Skipf("symlink not supported in this environment: %v", err)
	}

	recorder := newTestRecorder(t, paths)
	recorder.ObserveRegexCompile(filter.RegexCompileEvent{
		Field: filter.FieldURL, Outcome: filter.RegexOutcomeCompiled,
	})
	recorder.Flush(terminalOKRecord())

	entries, err := os.ReadDir(target)
	if err != nil {
		t.Fatalf("read link target: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("stats were written through the symlink: %v", entries)
	}
}

// TestRecorderRejectsSymlinkedStatsFile 校验 stats.ndjson 是符号链接时不顺着写。
func TestRecorderRejectsSymlinkedStatsFile(t *testing.T) {
	paths := testPaths(t)
	if err := os.MkdirAll(paths.PersonalRegexDir(), storage.PrivateDirectoryMode); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("keep me"), storage.PrivateFileMode); err != nil {
		t.Fatalf("write victim: %v", err)
	}
	if err := os.Symlink(victim, filepath.Join(paths.PersonalRegexDir(), StatsFileName)); err != nil {
		t.Skipf("symlink not supported in this environment: %v", err)
	}

	newTestRecorder(t, paths).Flush(terminalOKRecord())

	data, err := os.ReadFile(victim)
	if err != nil {
		t.Fatalf("read victim: %v", err)
	}
	if string(data) != "keep me" {
		t.Fatalf("victim = %q", data)
	}
}

// TestNewFactoryResolvesHomePerCommand 校验工厂每次调用都重新解析 HOME。
func TestNewFactoryResolvesHomePerCommand(t *testing.T) {
	first := t.TempDir()
	second := t.TempDir()
	home := first
	factory := NewFactory(func() (string, error) { return home, nil })
	descriptor := protocol.Descriptor{ID: "traffic.search", DataVersion: 2}

	factory(descriptor).Flush(terminalOKRecord())
	home = second
	factory(descriptor).Flush(terminalOKRecord())

	for _, directory := range []string{first, second} {
		paths, err := storage.NewPaths(directory)
		if err != nil {
			t.Fatalf("storage.NewPaths: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(paths.PersonalRegexDir(), StatsFileName)); err != nil {
			t.Fatalf("stats missing for HOME %s: %v", directory, err)
		}
	}
}

// TestNewFactoryReturnsNilWithoutHome 校验 HOME 不可用时工厂退化成不记录。
func TestNewFactoryReturnsNilWithoutHome(t *testing.T) {
	failure := NewFactory(func() (string, error) { return "", errors.New("no home") })
	if recorder := failure(protocol.Descriptor{ID: "traffic.search", DataVersion: 2}); recorder != nil {
		t.Fatalf("recorder = %T, want nil", recorder)
	}
	empty := NewFactory(func() (string, error) { return "", nil })
	if recorder := empty(protocol.Descriptor{ID: "traffic.search", DataVersion: 2}); recorder != nil {
		t.Fatalf("recorder = %T, want nil", recorder)
	}
	missing := NewFactory(nil)
	if recorder := missing(protocol.Descriptor{ID: "traffic.search", DataVersion: 2}); recorder != nil {
		t.Fatalf("recorder = %T, want nil", recorder)
	}
}

// TestDefaultFactoryWritesUnderProcessHome 证明生产装配的工厂真的会落盘到进程 HOME 之下。
//
// 不注入假依赖：DefaultFactory → os.UserHomeDir → storage.Paths → 真实文件写入。只把 HOME 指到临时
// 目录，用户真实的 `~/.w2x` 不参与。
func TestDefaultFactoryWritesUnderProcessHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	factory := DefaultFactory()
	if factory == nil {
		t.Fatal("DefaultFactory returned nil")
	}
	recorder := factory(protocol.Descriptor{ID: "traffic.wait", DataVersion: 2})
	if recorder == nil {
		t.Fatal("production recorder is nil")
	}
	recorder.ObserveRegexCompile(filter.RegexCompileEvent{
		Field: filter.FieldResBody, Flags: "i", Outcome: filter.RegexOutcomeCompiled,
	})
	recorder.Flush(terminalOKRecord())

	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	records := commandRecords(t, filepath.Join(paths.PersonalRegexDir(), StatsFileName))
	if len(records) != 1 {
		t.Fatalf("records = %v", records)
	}
	if records[0]["descriptor"] != "traffic.wait/2" {
		t.Fatalf("descriptor = %v", records[0]["descriptor"])
	}
	if records[0]["version"] != buildinfo.Version {
		t.Fatalf("version = %v", records[0]["version"])
	}
	if records[0]["flavor"] != string(buildinfo.Flavor) || buildinfo.Flavor != buildinfo.FlavorPersonal {
		t.Fatalf("flavor = %v", records[0]["flavor"])
	}
	regexes, _ := records[0]["regexes"].([]any)
	if len(regexes) != 1 {
		t.Fatalf("regexes = %v", regexes)
	}
}

// TestDescriptorIDFallback 校验空 descriptor 写出可识别的占位值。
func TestDescriptorIDFallback(t *testing.T) {
	if got := descriptorID(protocol.Descriptor{}); got != "unknown/0" {
		t.Fatalf("descriptor = %q", got)
	}
	if got := descriptorID(protocol.Descriptor{ID: "traffic.search", DataVersion: 3}); got != "traffic.search/3" {
		t.Fatalf("descriptor = %q", got)
	}
}

// terminalOKRecord 构造成功终态。
func terminalOKRecord() trafficcmd.RegexStatsTerminal {
	return trafficcmd.RegexStatsTerminal{OK: true}
}

// protocolTerminal 构造失败终态。
func protocolTerminal(category protocol.Category, code string) trafficcmd.RegexStatsTerminal {
	return trafficcmd.RegexStatsTerminal{Category: category, Code: code}
}
