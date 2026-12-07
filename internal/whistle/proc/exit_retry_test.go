package proc

import (
	"context"
	"testing"
	"time"

	"w2x/internal/process"
)

// TestWaitForExitDoesNotOverwriteLastLiveAtDeadline 防止到期后的零次采集覆盖最后一次 live 事实。
func TestWaitForExitDoesNotOverwriteLastLiveAtDeadline(t *testing.T) {
	identity := newFakeIdentity()
	identity.setLive(4242, identityToken(100))
	observed := &flakyBirth{Identity: identity, calls: map[int]int{}, firstLive: true, exhaust: true, reason: process.ReasonTimeout}
	now := time.Now()
	adapter := New(Options{
		Identity: observed, ExitTimeout: time.Second, PollInterval: time.Second,
		Now:   func() time.Time { return now },
		Sleep: func(_ context.Context, delay time.Duration) bool { now = now.Add(delay); return true },
	})
	gone, reason := adapter.waitForExit(context.Background(), 4242, identityToken(100))
	if gone || reason != "main-still-alive" || observed.calls[4242] != 1 {
		t.Fatalf("gone=%v reason=%s reads=%v", gone, reason, observed.calls)
	}
}
