package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"w2x/internal/cli"
	trafficcmd "w2x/internal/commands/traffic"
	"w2x/internal/protocol"
	"w2x/internal/traffic/capture"
	"w2x/internal/traffic/source"
)

// 本文件是两种 flavor 共用的正则专项统计夹具：假的流量源 + 走真实命令树的 search 调用。
//
// 只有源层被替换（那是命令层声明的端口），命令装配、过滤求值、输出与统计接线都走生产代码；
// 因此 flavor 之间的差异只可能来自 flavorTrafficDeps 钩子本身。

// statsFixtureSessionID 是夹具 Session UUID。
const statsFixtureSessionID = "66666666-6666-4666-8666-666666666666"

// statsFixtureReader 是只支持全量扫描的假流量源。
type statsFixtureReader struct {
	captures []capture.Capture
}

// Scan 按顺序回调全部 capture。
func (r *statsFixtureReader) Scan(_ context.Context, options source.ScanOptions) (source.ScanResult, error) {
	for _, record := range r.captures {
		if err := options.Visit(record); err != nil {
			return source.ScanResult{}, err
		}
	}
	return source.ScanResult{Source: source.Source{
		Kind:          source.KindWhistleCache,
		SessionID:     statsFixtureSessionID,
		SourceEpoch:   "77777777-7777-4777-8777-777777777777",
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
func (r *statsFixtureReader) Read(context.Context, string) (source.ReadResult, error) {
	return source.ReadResult{}, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
		"this fixture only supports scanning", nil)
}

// Admit 实现 Reader；search 不需要 replay 准入。
func (r *statsFixtureReader) Admit(context.Context) (source.Run, error) {
	return source.Run{}, protocol.NewError(protocol.CategoryInternal, protocol.CodeInternal,
		"this fixture only supports scanning", nil)
}

// statsFixtureCapture 构造一条能被 `resB:` 匹配到的 capture。
func statsFixtureCapture() capture.Capture {
	url := "https://example.test/api/login"
	domain := "example.test"
	method := "POST"
	status := 200
	body := "token-1"
	total := len(body)
	return capture.Capture{
		TrafficID:    "fixture-traffic",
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
				Payload:     &capture.BodyPayload{Bytes: []byte(body), UTF8: true},
				StoredBytes: total,
				TotalBytes:  &total,
			},
		},
	}
}

// runStatsSearch 用给定的 traffic 依赖执行一次 `traffic search`，返回退出码与两条输出流。
//
// 命令树由 traffic 包的 Modules 装配，与被 spec() 注册的是同一份实现；依赖本身由调用方按 flavor
// 构造（distribution 用 DefaultDeps，personal 再过一个 flavor 钩子）。
func runStatsSearch(t *testing.T, deps trafficcmd.Deps, filter string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = cli.Run(context.Background(), cli.Env{
		Stdin:  strings.NewReader(""),
		Stdout: &out,
		Stderr: &errOut,
		LookupEnv: func(string) (string, bool) {
			return "", false
		},
	}, []string{"traffic", "search", filter}, cli.Spec{
		Modules: trafficcmd.Modules(deps),
		Groups:  []cli.Group{trafficcmd.Group()},
	})
	return code, out.String(), errOut.String()
}

// statsSearchDeps 用生产依赖 + 假源组装 search 依赖，并保留调用方给的 RegexStats 钩子。
func statsSearchDeps(t *testing.T) trafficcmd.Deps {
	t.Helper()
	deps := trafficcmd.DefaultDeps()
	reader := &statsFixtureReader{captures: []capture.Capture{statsFixtureCapture()}}
	deps.Resolve = func(context.Context) (trafficcmd.Reader, error) { return reader, nil }
	return deps
}
