package source

import (
	"context"
	"sync"
	"testing"
	"time"

	"w2x/internal/session"
	"w2x/internal/whistle/getdata"
)

// 本文件是本包单测的假依赖集合。
//
// 全部假依赖都只实现源层自己声明的窄接口：单测因此完全离线（不需要绑定端口、不需要真实 Whistle），
// 而生产装配是否真的把依赖接上，由 `internal/app/trafficdeps` 的装配测试单独证明。

const (
	fixtureSessionID   = "11111111-1111-4111-8111-111111111111"
	fixtureIncarnation = "22222222-2222-4222-8222-222222222222"
	fixtureNextEpoch   = "33333333-3333-4333-8333-333333333333"
	fixturePort        = 18889
)

// runningFixture 构造一条 running state 夹具。
func runningFixture(incarnation string, cacheSize int) *session.RunningState {
	return &session.RunningState{
		Meta: session.Meta{
			SchemaVersion: 1,
			Revision:      1,
			ID:            fixtureSessionID,
			Name:          "fixture",
			Kind:          "managed",
			LaunchIntent: session.LaunchIntent{
				RequestCache: session.RequestCacheSetting{Size: cacheSize, Source: session.SourceDefault},
			},
		},
		Status: session.StatusRunning,
		CurrentRun: session.CurrentRun{
			IncarnationID:  incarnation,
			WhistleVersion: "2.10.9",
			Proxy:          session.ProxyAddress{Port: fixturePort},
		},
	}
}

// stoppedFixture 构造一条 stopped state 夹具。
func stoppedFixture() *session.StoppedState {
	return &session.StoppedState{
		Meta:   session.Meta{SchemaVersion: 1, Revision: 2, ID: fixtureSessionID, Name: "fixture"},
		Status: session.StatusStopped,
	}
}

// fakeTargets 是固定目标解析器。
type fakeTargets struct {
	state session.State
	err   error
}

func (f *fakeTargets) Resolve() (*session.Target, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &session.Target{State: f.state}, nil
}

// fakeStates 是内存在 state 仓库，支持读取后注入状态变化。
type fakeStates struct {
	mu     sync.Mutex
	state  session.State
	err    error
	reads  int
	hook   func(read int, current session.State) session.State
	closed bool
}

func (f *fakeStates) ReadState(string) (session.State, error) {
	f.mu.Lock()
	f.reads++
	read := f.reads
	state := f.state
	err := f.err
	closed := f.closed
	hook := f.hook
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if closed {
		return nil, nil
	}
	// hook 在锁外执行：它通常需要调用 set 模拟“读取期间 state 被改写”，持锁会死锁。
	if hook != nil {
		state = hook(read, state)
	}
	return state, nil
}

// set 模拟读取期间 state 被改写。
func (f *fakeStates) set(state session.State) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state = state
}

// fakeRuntime 记录健康探测调用。
type fakeRuntime struct {
	mu    sync.Mutex
	calls []string
	err   error
	hook  func()
}

func (f *fakeRuntime) EnsureHealthy(_ context.Context, sessionID string) error {
	f.mu.Lock()
	f.calls = append(f.calls, sessionID)
	hook := f.hook
	err := f.err
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return err
}

// counted 返回探测次数。
func (f *fakeRuntime) counted() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// fakeClock 是每次调用前进 1ms 的时钟。
type fakeClock struct {
	mu      sync.Mutex
	current time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{current: time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)}
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.current = f.current.Add(time.Millisecond)
	return f.current
}

// step 是一个脚本化的 get-data 响应。
type step struct {
	// kind 是期望的请求类别；不符就让测试失败。
	kind getdata.RequestKind
	// cursor 是期望的游标；空串表示不检查。
	cursor string
	// response 是本次返回的响应；nil 表示调用 err。
	response *getdata.Response
	// err 是本次返回的错误。
	err error
}

// fakeGetData 是按脚本顺序作答的 get-data 端口。
type fakeGetData struct {
	mu    sync.Mutex
	t     *testing.T
	steps []step
	index int
	calls []string
}

func (f *fakeGetData) Do(ctx context.Context, request getdata.Request) (*getdata.Response, error) {
	f.mu.Lock()
	f.t.Helper()
	if err := ctx.Err(); err != nil {
		f.mu.Unlock()
		return nil, err
	}
	if f.index >= len(f.steps) {
		f.mu.Unlock()
		f.t.Fatalf("unexpected get-data request #%d (kind %s)", f.index+1, request.Kind())
		return nil, nil
	}
	scripted := f.steps[f.index]
	f.index++
	f.calls = append(f.calls, string(request.Kind()))
	f.mu.Unlock()

	if request.Kind() != scripted.kind {
		f.t.Fatalf("request #%d kind = %s, want %s", f.index, request.Kind(), scripted.kind)
	}
	if scripted.cursor != "" && request.Cursor() != scripted.cursor {
		f.t.Fatalf("request #%d cursor = %q, want %q", f.index, request.Cursor(), scripted.cursor)
	}
	if scripted.err != nil {
		return nil, scripted.err
	}
	return scripted.response, nil
}

// exhausted 表示脚本全部被消费。
func (f *fakeGetData) exhausted() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.index == len(f.steps)
}

// record 构造一条可被规范化的 Whistle 记录夹具。
//
// 夹具刻意做成“完整记录”：GET 没有请求正文、响应正文是零长、命中规则存在。这样完整性 reason 为空，
// 断言 capture 状态时不会被夹具自身的缺失掩盖。
func record(id, url string, startMS float64) getdata.Record {
	return getdata.Record{
		ID:        id,
		URL:       getdata.StringField(url),
		StartTime: getdata.NumberField(startMS),
		EndTime:   getdata.NumberField(startMS + 10),
		Req: &getdata.RequestSide{
			Method:  getdata.StringField("GET"),
			IP:      getdata.StringField("127.0.0.1"),
			Headers: getdata.HeaderBlock{Present: true},
		},
		Res: &getdata.ResponseSide{
			StatusCode: getdata.NumberField(200),
			Headers:    getdata.HeaderBlock{Present: true},
			Body:       getdata.Body{Text: getdata.StringField("")},
		},
		Rules: getdata.Rules{Present: true},
	}
}

// discoverPage 构造一页发现响应。
func discoverPage(pageSize int, ids []string, records map[string]getdata.Record, lastID, endID *string) *getdata.Response {
	return &getdata.Response{
		Kind:      getdata.KindDiscover,
		NewIDs:    ids,
		Records:   records,
		LastID:    lastID,
		EndID:     endID,
		PageSize:  pageSize,
		BodyBytes: 1024,
	}
}

// endProbeResponse 构造 endId 探针响应。
func endProbeResponse(endID *string) *getdata.Response {
	return &getdata.Response{Kind: getdata.KindEndProbe, EndID: endID, BodyBytes: 64}
}

// composerProbeResponse 构造 composerTime 存在性探针响应。
func composerProbeResponse(present bool) *getdata.Response {
	response := &getdata.Response{Kind: getdata.KindComposerTime, BodyBytes: 64}
	if present {
		response.ComposerTime = &getdata.ComposerTime{StartTime: 1}
	}
	return response
}

// refreshResponse 构造按 ID 刷新的响应。
func refreshResponse(id string, present bool) *getdata.Response {
	response := &getdata.Response{Kind: getdata.KindRefresh, RefreshIDs: []string{id}, Records: map[string]getdata.Record{}}
	if present {
		response.Records[id] = record(id, "https://example.test/detail", 1000)
	} else {
		response.MissingRefreshIDs = []string{id}
	}
	return response
}

// newReader 用假依赖构造 Reader。
func newReader(t *testing.T, targets Targets, states States, runtime Runtime, client GetData, limits Limits) *Reader {
	t.Helper()
	reader, err := New(Deps{
		Targets: targets,
		States:  states,
		Runtime: runtime,
		GetData: func(int) (GetData, error) { return client, nil },
		Clock:   newFakeClock(),
		Limits:  limits,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return reader
}

// stringPtr 返回字符串指针。
func stringPtr(value string) *string { return &value }
