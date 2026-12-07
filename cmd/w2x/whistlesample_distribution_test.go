//go:build !personal

package main

import (
	"os"
	"path/filepath"
	"testing"

	"w2x/internal/cli"
	"w2x/internal/diagnostics"
	"w2x/internal/protocol"
	"w2x/internal/storage"
)

// TestDistributionDiagnosticsCreatesNoPersonalWhistleSamples 断言 distribution 诊断后不产生 personal Whistle 采样文件。
func TestDistributionDiagnosticsCreatesNoPersonalWhistleSamples(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("NewPaths: %v", err)
	}
	running := seedRunningFixture(t, paths)

	finish := spec().Diagnostics.Begin(cli.DiagnosticRequest{
		Descriptor: protocol.Descriptor{ID: "session.status", DataVersion: 2},
		Selector:   func() (string, bool) { return running.ID, true },
	})
	if finish == nil {
		t.Fatal("existing session must produce a diagnostic ticket")
	}
	finish(cli.DiagnosticOutcome{Success: true})

	// 公共诊断日志必须写出，但 personal/whistle 不能存在。
	diagDir, err := paths.SessionDiagnosticsDirectory(running.ID)
	if err != nil {
		t.Fatalf("SessionDiagnosticsDirectory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(diagDir, diagnostics.EventsFileName)); err != nil {
		t.Fatalf("expected diagnostics events.ndjson: %v", err)
	}
	if _, err := os.Lstat(paths.PersonalRoot()); !os.IsNotExist(err) {
		t.Fatalf("distribution must not create personal directory: %v", err)
	}
}
