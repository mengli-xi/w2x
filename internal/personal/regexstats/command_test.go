//go:build personal

package regexstats

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/cli"
	trafficcmd "w2x/internal/commands/traffic"
	"w2x/internal/protocol"
	"w2x/internal/storage"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/filter"
	"w2x/internal/traffic/source"
)

// 本文件用真实命令入口与真实 sink 验证正则专项统计的端到端事实：
// `traffic search` 成功、usage 错误、以及统计不可写时命令行为什么完全不受影响。
//
// 只有流量源是假实现（命令层声明的 Reader 端口），不启动 Whistle、不绑定端口；HOME 指到临时目录，
// 用户真实的 `~/.w2x` 不参与。
//
// `traffic wait` 的端到端接线由 `internal/commands/traffic` 的命令层用例覆盖（那里能复用观察夹具），
// 本文件不重复造一份观察状态机。

const (
	// fixtureSessionID 是 fixture 的 Session UUID；统计文件里不能出现它。
	fixtureSessionID = "44444444-4444-4444-8444-444444444444"
	// fixtureIncarnation 是 fixture 的实例身份。
	fixtureIncarnation = "55555555-5555-4555-8555-555555555555"
	// fixtureTrafficID 是 fixture 的 trafficId；统计文件里不能出现它。
	fixtureTrafficID = "secret-traffic-id"
	// fixtureURL 是 fixture 的 URL；统计文件里不能出现它。
	fixtureURL = "https://example.test/secret-url-path?token=secret-url-token"
	// fixtureBody 是 fixture 的响应正文；正则源码与正文都不能进入统计文件。
	fixtureBody = "secret-body-token"
)

// scanReader 是只支持全量扫描的假流量源。
type scanReader struct {
	captures []capture.Capture
}

// Scan 按顺序回调全部 capture。
func (r *scanReader) Scan(_ context.Context, options source.ScanOptions) (source.ScanResult, error) {
	for _, record := range r.captures {
		if err := options.Visit(record); err != nil {
			return source.ScanResult{}, err
		}
	}
	return source.ScanResult{Source: source.Source{
		Kind:          source.KindWhistleCache,
		SessionID:     fixtureSessionID,
		SourceEpoch:   fixtureIncarnation,
		ReadStartedAt: "2026-11-09T09:59:59.000Z",
		ReadEndedAt:   "2026-11-09T10:00:01.000Z",
		Coverage: source.Coverage{
			Scope:       source.ScopeRetainedCache,
			Continuity:  source.ContinuityUnknown,
			ReasonCodes: []string{source.ReasonNoEvictionLedger},
		},
	}}, nil
}

// Read 实现 Reader；search 不走按 ID 读取。
func (r *scanReader) Read(context.Context, string) (source.ReadResult, error) {
	return source.ReadResult{}, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
		"this fixture only supports scanning", nil)
}

// Admit 实现 Reader；search 不需要 replay 准入。
func (r *scanReader) Admit(context.Context) (source.Run, error) {
	return source.Run{}, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
		"this fixture only supports scanning", nil)
}

// sensitiveCapture 构造一条带明显可识别字面量的 capture。
//
// 字面量都带 `secret-` 前缀：统计文件里出现任何一个都说明采集越界。
func sensitiveCapture(t *testing.T) capture.Capture {
	t.Helper()
	url := fixtureURL
	domain := "example.test"
	method := "GET"
	status := 200
	total := len(fixtureBody)
	return capture.Capture{
		TrafficID:    fixtureTrafficID,
		URL:          &url,
		Domain:       &domain,
		Method:       &method,
		Status:       &status,
		StartedAt:    "2026-11-09T10:00:00.000Z",
		State:        capture.StateComplete,
		Completeness: capture.FreezeCompleteness(true, nil),
		Response: &capture.Message{
			Headers: capture.HeaderBlock{State: capture.HeaderAvailable, Entries: []capture.HeaderEntry{}},
			Body: capture.Body{
				State:       capture.BodyAvailable,
				Payload:     &capture.BodyPayload{Bytes: []byte(fixtureBody), UTF8: true},
				StoredBytes: total,
				TotalBytes:  &total,
			},
		},
	}
}

// runSearch 用真实 traffic 命令树执行一次 search。
func runSearch(t *testing.T, deps trafficcmd.Deps, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = cli.Run(context.Background(), cli.Env{
		Stdin:  strings.NewReader(""),
		Stdout: &out,
		Stderr: &errOut,
		LookupEnv: func(string) (string, bool) {
			return "", false
		},
	}, args, cli.Spec{Modules: trafficcmd.Modules(deps), Groups: []cli.Group{trafficcmd.Group()}})
	return code, out.String(), errOut.String()
}

// depsFor 用假源与真实统计工厂组装依赖。
func depsFor(t *testing.T, home string) trafficcmd.Deps {
	t.Helper()
	reader := &scanReader{captures: []capture.Capture{sensitiveCapture(t)}}
	deps := trafficcmd.DefaultDeps()
	deps.Resolve = func(context.Context) (trafficcmd.Reader, error) { return reader, nil }
	deps.RegexStats = NewFactory(func() (string, error) { return home, nil })
	return deps
}

// TestSearchWritesStatsRecordWithoutSensitiveInput 验证成功命令写一行且不泄漏输入。
func TestSearchWritesStatsRecordWithoutSensitiveInput(t *testing.T) {
	home := t.TempDir()
	code, stdout, stderr := runSearch(t, depsFor(t, home), "traffic", "search", "resB:/"+fixtureBody+"/i")
	if code != protocol.ExitOK {
		t.Fatalf("search exit = %d (%s%s)", code, stdout, stderr)
	}
	// 命令输出本身完全不变：trafficId 照常出现在结果里。
	if !strings.Contains(stdout, fixtureTrafficID) {
		t.Fatalf("stdout lost the traffic item: %s", stdout)
	}

	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	path := filepath.Join(paths.PersonalRegexDir(), StatsFileName)
	records := commandRecords(t, path)
	if len(records) != 1 {
		t.Fatalf("records = %v", records)
	}
	record := records[0]
	if record["descriptor"] != "traffic.search/2" || record["regexCount"] != float64(1) {
		t.Fatalf("record = %v", record)
	}
	regexes, _ := record["regexes"].([]any)
	if len(regexes) != 1 {
		t.Fatalf("regexes = %v", regexes)
	}
	regex, _ := regexes[0].(map[string]any)
	if regex["field"] != "res.body" || regex["flags"] != "i" ||
		regex["outcome"] != string(filter.RegexOutcomeCompiled) || regex["construct"] != "" {
		t.Fatalf("regex = %v", regex)
	}
	terminal, _ := record["terminal"].(map[string]any)
	if terminal["status"] != terminalOK {
		t.Fatalf("terminal = %v", terminal)
	}

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read stats: %v", err)
	}
	// 反向断言：正则源码、过滤式原文、URL、Session ID、trafficId 与正文都不得出现。
	for _, secret := range []string{
		fixtureBody, "secret-url-path", "secret-url-token", fixtureTrafficID,
		fixtureSessionID, fixtureIncarnation, "resB:",
	} {
		if strings.Contains(string(content), secret) {
			t.Fatalf("stats file contains %q:\n%s", secret, content)
		}
	}
}

// TestSearchUsageErrorWritesStatsRecord 验证不支持的构造在准入前失败也留下一条 usage 记录。
func TestSearchUsageErrorWritesStatsRecord(t *testing.T) {
	home := t.TempDir()
	code, stdout, stderr := runSearch(t, depsFor(t, home), "traffic", "search", `resB:/(?<=a)b/`)
	if code != protocol.ExitUsage {
		t.Fatalf("search exit = %d (%s%s)", code, stdout, stderr)
	}
	if !strings.Contains(stdout+stderr, filter.CodeRegexUnsupported) {
		t.Fatalf("output lost the unsupported code: %s%s", stdout, stderr)
	}

	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	records := commandRecords(t, filepath.Join(paths.PersonalRegexDir(), StatsFileName))
	if len(records) != 1 {
		t.Fatalf("records = %v", records)
	}
	record := records[0]
	regexes, _ := record["regexes"].([]any)
	if len(regexes) != 1 {
		t.Fatalf("regexes = %v", regexes)
	}
	regex, _ := regexes[0].(map[string]any)
	if regex["outcome"] != string(filter.RegexOutcomeUnsupported) ||
		regex["construct"] != filter.ConstructLookbehind {
		t.Fatalf("regex = %v", regex)
	}
	terminal, _ := record["terminal"].(map[string]any)
	if terminal["status"] != terminalError || terminal["category"] != "usage" ||
		terminal["code"] != filter.CodeRegexUnsupported {
		t.Fatalf("terminal = %v", terminal)
	}
}

// TestSearchIgnoresUnwritableStatsFile 验证统计不可写时命令输出与退出码完全不变。
func TestSearchIgnoresUnwritableStatsFile(t *testing.T) {
	home := t.TempDir()
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	if err := paths.EnsureRoot(); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	// 用普通文件占住 regex 目录：sink 的目录创建会失败，Flush 必须吞掉它。
	if err := os.MkdirAll(filepath.Dir(paths.PersonalRegexDir()), storage.PrivateDirectoryMode); err != nil {
		t.Fatalf("mkdir personal: %v", err)
	}
	if err := os.WriteFile(paths.PersonalRegexDir(), []byte("not a directory"), storage.PrivateFileMode); err != nil {
		t.Fatalf("occupy regex path: %v", err)
	}

	code, stdout, stderr := runSearch(t, depsFor(t, home), "traffic", "search", "resB:/"+fixtureBody+"/i")
	if code != protocol.ExitOK {
		t.Fatalf("search exit = %d (%s%s)", code, stdout, stderr)
	}
	if stderr != "" {
		t.Fatalf("stderr = %s", stderr)
	}
	if strings.Contains(stdout, "stats") {
		t.Fatalf("stdout mentions statistics: %s", stdout)
	}
	data, err := os.ReadFile(paths.PersonalRegexDir())
	if err != nil {
		t.Fatalf("read occupying file: %v", err)
	}
	if string(data) != "not a directory" {
		t.Fatalf("occupying file was rewritten: %q", data)
	}
}
