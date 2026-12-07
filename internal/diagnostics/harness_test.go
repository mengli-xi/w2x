package diagnostics

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// 夹具沿用 internal/session/testdata 里由已交付二进制写出的真实 state（检查点 1 形状），
// 再用当前编码器写成当前 schema：这样单测读到的是一份真实、可校验的 Session，而不是手写 JSON。
const (
	fixtureRunningState = "../session/testdata/session-running-from-checkpoint-1.json"
	fixtureStoppedState = "../session/testdata/session-stopped-from-checkpoint-1.json"
	runningName         = "cp1-running"
	stoppedName         = "cp1-stopped"
	// fixtureTime 是固定时钟，让 timestamp 断言可复现。
	fixtureDuration = 120 * time.Millisecond
)

// fixedTime 是测试用的固定时刻。
var fixedTime = time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

// fixedClock 是可控时钟：Now 每次加 step，用来断言 durationMs。
type fixedClock struct {
	now  time.Time
	step time.Duration
}

// Now 见 session.Clock。
func (c *fixedClock) Now() time.Time {
	current := c.now
	c.now = c.now.Add(c.step)
	return current
}

// harness 是一套隔离的 go-v1 布局 + 真实 state 仓库。
type harness struct {
	home   string
	paths  storage.Paths
	locker *lock.Locker
	repo   *session.Repository
	clock  *fixedClock
}

// newHarness 在临时 HOME 下构造真实 path/锁/state 仓库，并写入 sessions/ 与 names/ 布局。
func newHarness(t *testing.T) *harness {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("NewPaths: %v", err)
	}
	if err := paths.EnsureRoot(); err != nil {
		t.Fatalf("EnsureRoot: %v", err)
	}
	locker, err := lock.New(lock.Options{Paths: paths})
	if err != nil {
		t.Fatalf("lock.New: %v", err)
	}
	repo, err := session.NewRepository(session.RepositoryOptions{Paths: paths, Locks: locker})
	if err != nil {
		t.Fatalf("NewRepository: %v", err)
	}
	return &harness{home: home, paths: paths, locker: locker, repo: repo, clock: &fixedClock{now: fixedTime}}
}

// seedSession 把夹具 state 写成 sessions/<uuid>/session.json，并发布匹配的 active name 记录。
//
// 夹具里的 storage.logicalStorage 与 id 绑定，因此不替换 id：路径派生自夹具自身的 UUID。
func (h *harness) seedSession(t *testing.T, fixture string) session.State {
	t.Helper()
	data, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatalf("read fixture %s: %v", fixture, err)
	}
	state, err := session.DecodeState(data)
	if err != nil {
		t.Fatalf("DecodeState(%s): %v", fixture, err)
	}
	meta := state.Identity()
	if len(meta.Attachments) != 0 {
		t.Fatalf("fixture %s must not carry attachments", fixture)
	}
	encoded, err := session.EncodeState(state)
	if err != nil {
		t.Fatalf("EncodeState: %v", err)
	}
	directory, err := h.paths.SessionDirectory(meta.ID)
	if err != nil {
		t.Fatalf("SessionDirectory: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(h.paths.SessionsRoot()); err != nil {
		t.Fatalf("ensure sessions root: %v", err)
	}
	if err := storage.CreatePrivateDirectoryExclusive(directory); err != nil {
		t.Fatalf("create session directory: %v", err)
	}
	if err := storage.CreatePrivateFileExclusive(filepath.Join(directory, "session.json"), encoded); err != nil {
		t.Fatalf("write session.json: %v", err)
	}
	h.seedNameRecord(t, state)
	return state
}

// seedNameRecord 发布 active name 记录，让 UUID 解析通过 state↔name 交叉校验。
func (h *harness) seedNameRecord(t *testing.T, state session.State) {
	t.Helper()
	meta := state.Identity()
	record := session.NewNameRecord(meta.Name, meta.ID, meta.CreationOperationID, h.clock).Activated(h.clock)
	document, err := session.EncodeNameRecord(record)
	if err != nil {
		t.Fatalf("EncodeNameRecord: %v", err)
	}
	if err := storage.EnsurePrivateChildDirectory(h.paths.NamesRoot()); err != nil {
		t.Fatalf("ensure names root: %v", err)
	}
	path := filepath.Join(h.paths.NamesRoot(), meta.Name+".json")
	if err := storage.CreatePrivateFileExclusive(path, document); err != nil {
		t.Fatalf("write name record: %v", err)
	}
}

// eventsPath 返回某 Session 的当前诊断文件路径。
func (h *harness) eventsPath(t *testing.T, sessionID string) string {
	t.Helper()
	directory, err := h.paths.SessionDiagnosticsDirectory(sessionID)
	if err != nil {
		t.Fatalf("SessionDiagnosticsDirectory: %v", err)
	}
	return filepath.Join(directory, EventsFileName)
}

// readEvents 读取并解析当前诊断文件的全部事件行。
func (h *harness) readEvents(t *testing.T, sessionID string) []map[string]any {
	t.Helper()
	return readEventFile(t, h.eventsPath(t, sessionID))
}

// fakeAttachments 是可控的最近 workspace attachment 端口。
type fakeAttachments struct {
	attachment *session.WorkspaceAttachment
	err        error
	// calls 记录被调用次数：诊断解析必须只读，调用次数就是它是否去找过 workspace 的证据。
	calls int
}

// NearestAttachment 见 session.WorkspaceAttachments。
func (f *fakeAttachments) NearestAttachment() (*session.WorkspaceAttachment, error) {
	f.calls++
	return f.attachment, f.err
}
