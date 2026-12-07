package main

import (
	"os"
	"path/filepath"
	"testing"

	"w2x/internal/session"
	"w2x/internal/storage"
)

// seedRunningFixture 从已交付夹具写入一个真实、可校验的 running Session 与匹配的 name 索引。
func seedRunningFixture(t *testing.T, paths storage.Paths) *session.RunningState {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "internal", "session", "testdata", "session-running-from-checkpoint-1.json"))
	if err != nil {
		t.Fatalf("read running fixture: %v", err)
	}
	state, err := session.DecodeState(data)
	if err != nil {
		t.Fatalf("DecodeState: %v", err)
	}
	running, ok := state.(*session.RunningState)
	if !ok {
		t.Fatalf("fixture = %T, want *session.RunningState", state)
	}
	encoded, err := session.EncodeState(running)
	if err != nil {
		t.Fatalf("EncodeState: %v", err)
	}
	if err := paths.EnsureRoot(); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(paths.SessionsRoot()); err != nil {
		t.Fatalf("ensure sessions root: %v", err)
	}
	dir, err := paths.SessionDirectory(running.ID)
	if err != nil {
		t.Fatalf("SessionDirectory: %v", err)
	}
	if err := storage.CreatePrivateDirectoryExclusive(dir); err != nil {
		t.Fatalf("create session dir: %v", err)
	}
	if err := storage.CreatePrivateFileExclusive(filepath.Join(dir, "session.json"), encoded); err != nil {
		t.Fatalf("write session.json: %v", err)
	}
	record := session.NewNameRecord(running.Name, running.ID, running.CreationOperationID, session.SystemClock{}).Activated(session.SystemClock{})
	nameDoc, err := session.EncodeNameRecord(record)
	if err != nil {
		t.Fatalf("EncodeNameRecord: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(paths.NamesRoot()); err != nil {
		t.Fatalf("ensure names root: %v", err)
	}
	if err := storage.CreatePrivateFileExclusive(filepath.Join(paths.NamesRoot(), running.Name+".json"), nameDoc); err != nil {
		t.Fatalf("write name record: %v", err)
	}
	return running
}
