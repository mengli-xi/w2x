//go:build personal

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"w2x/internal/cli"
	"w2x/internal/diagnostics"
	"w2x/internal/personal/whistlesample"
	"w2x/internal/protocol"
	"w2x/internal/storage"
	"w2x/internal/whistle/proc"
)

// TestPersonalFlavorDiagnosticsWiresWhistleSampler 校验 personal 装配的后置采样钩子可正常落盘且不影响诊断。
//
// 生产接线烟测与可控采样断言各自使用独立临时 HOME：避免宿主机进程表恰好存在夹具的 apiPid 时，
// 生产烟测先写入真实样本导致后续可控采样被 10 分钟节流跳过。
func TestPersonalFlavorDiagnosticsWiresWhistleSampler(t *testing.T) {
	t.Run("production spec wiring smoke", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		paths, err := storage.NewPaths(home)
		if err != nil {
			t.Fatalf("NewPaths: %v", err)
		}
		running := seedRunningFixture(t, paths)

		// 验证生产 spec().Diagnostics 能完成诊断写入，且无论 ps 是否可用都不影响命令收尾。
		finish := spec().Diagnostics.Begin(cli.DiagnosticRequest{
			Descriptor: protocol.Descriptor{ID: "session.status", DataVersion: 2},
			Selector:   func() (string, bool) { return running.ID, true },
		})
		if finish == nil {
			t.Fatal("personal spec().Diagnostics must resolve existing session")
		}
		finish(cli.DiagnosticOutcome{Success: true})

		diagDir, err := paths.SessionDiagnosticsDirectory(running.ID)
		if err != nil {
			t.Fatalf("SessionDiagnosticsDirectory: %v", err)
		}
		if _, err := os.Stat(filepath.Join(diagDir, diagnostics.EventsFileName)); err != nil {
			t.Fatalf("expected diagnostics events.ndjson: %v", err)
		}
	})

	t.Run("controlled sampler writes sample", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		paths, err := storage.NewPaths(home)
		if err != nil {
			t.Fatalf("NewPaths: %v", err)
		}
		running := seedRunningFixture(t, paths)

		// 用 NewHook + 可控进程快照验证完整链路：diagnostics.DefaultWithAfterAppend → personal/whistle/samples.ndjson。
		pid := running.CurrentRun.APIPID
		hook := whistlesample.NewHook(os.UserHomeDir, staticWhistleSampler{rows: []proc.ProcessRow{
			{PID: pid, PPID: 1, RSSBytes: 64 << 20, CPUTimeMs: 320},
			{PID: pid + 1, PPID: pid, RSSBytes: 16 << 20, CPUTimeMs: 20},
		}})
		diag := diagnostics.DefaultWithAfterAppend(hook)
		finishWithHook := diag.Begin(cli.DiagnosticRequest{
			Descriptor: protocol.Descriptor{ID: "rules.list", DataVersion: 2},
			Selector:   func() (string, bool) { return running.ID, true },
		})
		if finishWithHook == nil {
			t.Fatal("DefaultWithAfterAppend must resolve existing session")
		}
		finishWithHook(cli.DiagnosticOutcome{Success: true})

		samplePath := filepath.Join(paths.PersonalWhistleDir(), whistlesample.SamplesFileName)
		raw, err := os.ReadFile(samplePath)
		if err != nil {
			t.Fatalf("read personal whistle samples: %v", err)
		}
		if strings.Contains(string(raw), running.ID) || strings.Contains(string(raw), running.Name) {
			t.Fatalf("sample leaked session identity: %s", raw)
		}
		var sample map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &sample); err != nil {
			t.Fatalf("decode sample: %v (%s)", err, raw)
		}
		if sample["sourceEpoch"] != running.CurrentRun.IncarnationID || sample["processCount"] != float64(2) ||
			sample["rssBytes"] != float64(64<<20) || sample["treeRssBytes"] != float64(80<<20) {
			t.Fatalf("unexpected sample = %v", sample)
		}
	})
}

type staticWhistleSampler struct {
	rows []proc.ProcessRow
}

func (s staticWhistleSampler) Sample(context.Context) ([]proc.ProcessRow, error) {
	return append([]proc.ProcessRow(nil), s.rows...), nil
}
