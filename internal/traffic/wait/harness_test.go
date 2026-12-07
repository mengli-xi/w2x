package wait

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/traffic/filter"
	"w2x/internal/traffic/observe"
	"w2x/internal/traffic/source"
	"w2x/internal/whistle/getdata"
)

// 本文件是观察入口单测的假依赖集合。
//
// 全部假依赖只实现本包声明的窄接口：单测因此完全离线（不绑定端口、不需要真实 Whistle），而生产装配
// 是否真的把依赖接上，由 `internal/app/trafficdeps` 的装配测试单独证明。

const (
	fixtureSessionID     = "11111111-1111-4111-8111-111111111111"
	fixtureIncarnation   = "22222222-2222-4222-8222-222222222222"
	fixtureNextEpoch     = "33333333-3333-4333-8333-333333333333"
	fixtureObservationID = "44444444-4444-4444-8444-444444444444"
	fixturePort          = 18889
	fixtureServerPID     = 4711
	fixtureOtherPID      = 9911
	fixtureIdentityKey   = "w2x.identity"
	fixtureNonce         = "nonce-value"
)

// runningState 构造一条带身份事实的 running state 夹具。
func runningState(incarnation string) *session.RunningState {
	return &session.RunningState{
		Meta: session.Meta{
			SchemaVersion: 1,
			Revision:      1,
			ID:            fixtureSessionID,
			Name:          "fixture",
			Kind:          "managed",
			LaunchIntent: session.LaunchIntent{
				RequestCache: session.RequestCacheSetting{Size: 600, Source: session.SourceDefault},
			},
		},
		Status: session.StatusRunning,
		CurrentRun: session.CurrentRun{
			IncarnationID:  incarnation,
			IdentityKey:    fixtureIdentityKey,
			IdentityNonce:  fixtureNonce,
			WhistleVersion: "2.10.9",
			Proxy:          session.ProxyAddress{Port: fixturePort},
		},
	}
}

// stoppedState 构造一条 stopped state 夹具。
func stoppedState() *session.StoppedState {
	return &session.StoppedState{
		Meta:   session.Meta{SchemaVersion: 1, Revision: 2, ID: fixtureSessionID, Name: "fixture"},
		Status: session.StatusStopped,
	}
}

// fakeSession 同时实现目标解析、state 读取、state 文件路径、kill 回执与健康探测。
//
// 五个端口在单测里必须对同一个“Session 事实”给出一致答案，所以合成一个可控对象；它的 state 文件也
// 真实落在 t.TempDir() 里，这样“先 stat 再重读”的缓存逻辑是被真的文件变化驱动的，而不是模拟出来的。
type fakeSession struct {
	mu sync.Mutex
	// state 是 ReadState 返回的 durable state；nil 表示文件/记录不存在。
	state session.State
	// readErr 是 ReadState 的失败。
	readErr error
	// reads 记录 ReadState 被真正调用的次数（用于证明 stat 未变时不重读）。
	reads int
	// receipt 是 kill 回执；nil 表示没有回执。
	receipt *session.KillReceipt
	// receiptErr 是回执读取失败。
	receiptErr error
	// healthErr 是 EnsureHealthy 的返回值。
	healthErr error
	// healthHook 在健康探测期间执行（模拟探测期间的取消/时间推进等副作用）。
	healthHook func()
	// healthCalls 记录 EnsureHealthy 调用次数。
	healthCalls int
	// resolveErr 是 Resolve 的失败。
	resolveErr error
	// path 是 state 文件路径。
	path string
	// writes 是写文件的序号，用来强制文件大小变化。
	writes int
}

// newFakeSession 在临时目录里建立 state 文件并返回假依赖。
func newFakeSession(t *testing.T, state session.State) *fakeSession {
	t.Helper()
	session := &fakeSession{
		state: state,
		path:  filepath.Join(t.TempDir(), "session.json"),
	}
	session.writeFile(t)
	return session
}

// writeFile 把 state 文件写成一段唯一字节（大小随 writes 变化）。
//
// 内容本身不参与判断：观察层只 stat 文件（mtime+size），重读时才走 ReadState；写不同长度是为了让
// “文件变了”在 mtime 分辨率不足时仍然可判。
func (f *fakeSession) writeFile(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	f.writes++
	content := fmt.Sprintf(`{"write":%d,"pad":%q}`, f.writes, sizepad(f.writes))
	path := f.path
	f.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir state dir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write state file: %v", err)
	}
}

// setState 修改 durable state 并同步更新 state 文件（模拟一次真实写入）。
func (f *fakeSession) setState(t *testing.T, state session.State) {
	t.Helper()
	f.mu.Lock()
	f.state = state
	f.mu.Unlock()
	f.writeFile(t)
}

// removeState 删除 state 文件并清空 durable state（模拟 kill 收尾）。
func (f *fakeSession) removeState(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	f.state = nil
	path := f.path
	f.mu.Unlock()
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove state file: %v", err)
	}
}

// setReceipt 设置 kill 回执。
func (f *fakeSession) setReceipt(receipt *session.KillReceipt) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.receipt = receipt
}

// setReceiptErr 设置回执读取失败。
func (f *fakeSession) setReceiptErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.receiptErr = err
}

// setHealthErr 设置健康探测结果（nil 表示健康）。
func (f *fakeSession) setHealthErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.healthErr = err
}

// setHealthHook 设置健康探测期间的副作用（例如收到 SIGINT/SIGTERM 取消 ctx）。
func (f *fakeSession) setHealthHook(hook func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.healthHook = hook
}

// setReadErr 设置 state 读取失败。
func (f *fakeSession) setReadErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readErr = err
}

// readCount 返回 ReadState 调用次数。
func (f *fakeSession) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

// healthCount 返回 EnsureHealthy 调用次数。
func (f *fakeSession) healthCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.healthCalls
}

// Resolve 实现 source.Targets。
func (f *fakeSession) Resolve() (*session.Target, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.resolveErr != nil {
		return nil, f.resolveErr
	}
	if f.state == nil {
		return nil, session.MissingSessionError(fixtureSessionID, f.receipt)
	}
	return &session.Target{State: f.state}, nil
}

// ReadState 实现 source.States / StateFiles。
func (f *fakeSession) ReadState(string) (session.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.readErr != nil {
		return nil, f.readErr
	}
	return f.state, nil
}

// StatePath 实现 StateFiles。
func (f *fakeSession) StatePath(string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.path, nil
}

// ReadReceipt 实现 Receipts。
func (f *fakeSession) ReadReceipt(string) (*session.KillReceipt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.receiptErr != nil {
		return nil, f.receiptErr
	}
	return f.receipt, nil
}

// EnsureHealthy 实现 source.Runtime / Runtime。
//
// 锁外执行 healthHook：取消回调常常要模拟框架的动作，在锁内调用容易把测试写成死锁。
func (f *fakeSession) EnsureHealthy(context.Context, string) error {
	f.mu.Lock()
	f.healthCalls++
	hook := f.healthHook
	err := f.healthErr
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return err
}

// fakeIdentity 是可控的身份 nonce 读取端口。
type fakeIdentity struct {
	mu      sync.Mutex
	value   string
	present bool
	err     error
	calls   int
}

// IdentityValue 实现 IdentityProbe。
func (f *fakeIdentity) IdentityValue(context.Context, string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.value, f.present, f.err
}

// set 替换身份事实。
func (f *fakeIdentity) set(value string, present bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.value, f.present = value, present
}

// fakeClock 是可推进的假时钟，同时提供“等待即推进”的 WaitFunc。
type fakeClock struct {
	mu    sync.Mutex
	now   time.Time
	waits []time.Duration
}

// newFakeClock 返回从固定 UTC 时刻开始的假时钟。
func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)}
}

// Now 实现 Clock。
func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance 推进假时钟。
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// Wait 实现 WaitFunc：记录等待并推进时钟，因此轮询节奏在毫秒内跑完。
func (c *fakeClock) Wait(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.waits = append(c.waits, d)
	c.now = c.now.Add(d)
	c.mu.Unlock()
	return nil
}

// recordedWaits 返回已发生的等待列表（副本）。
func (c *fakeClock) recordedWaits() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.waits...)
}

// fakeGetData 是脚本化的 get-data 端口。
//
// 它按请求类别与游标作答，记录每次请求，便于断言“观察发了哪些读取”。请求形状（ids/count）由适配器
// 自己的测试覆盖，这里只关心观察层用它做了什么。
type fakeGetData struct {
	mu       sync.Mutex
	handle   func(request getdata.Request) (*getdata.Response, error)
	requests []getdata.Request
	fail     error
}

// Do 实现 source.GetData。
func (f *fakeGetData) Do(ctx context.Context, request getdata.Request) (*getdata.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.requests = append(f.requests, request)
	fail := f.fail
	handle := f.handle
	f.mu.Unlock()
	if fail != nil {
		return nil, fail
	}
	if handle == nil {
		return nil, fmt.Errorf("unexpected get-data request (%s)", request.Kind())
	}
	return handle(request)
}

// setHandle 替换响应脚本。
func (f *fakeGetData) setHandle(handle func(request getdata.Request) (*getdata.Response, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handle = handle
}

// setFail 让后续请求全部返回该错误。
func (f *fakeGetData) setFail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = err
}

// kinds 返回已发生请求的类别序列。
func (f *fakeGetData) kinds() []getdata.RequestKind {
	f.mu.Lock()
	defer f.mu.Unlock()
	kinds := make([]getdata.RequestKind, 0, len(f.requests))
	for _, request := range f.requests {
		kinds = append(kinds, request.Kind())
	}
	return kinds
}

// probes 返回 endId 探针次数。
func (f *fakeGetData) probes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	count := 0
	for _, request := range f.requests {
		if request.Kind() == getdata.KindEndProbe {
			count++
		}
	}
	return count
}

// harness 是一次单测里的全部假依赖与入口。
type harness struct {
	clock    *fakeClock
	session  *fakeSession
	identity *fakeIdentity
	getdata  *fakeGetData
	entry    *Entry
	limits   Limits
}

// newHarness 组装一个可用的观察入口。
func newHarness(t *testing.T, state session.State) *harness {
	t.Helper()
	clock := newFakeClock()
	session := newFakeSession(t, state)
	identity := &fakeIdentity{value: fixtureNonce, present: true}
	port := &fakeGetData{}
	limits := Limits{
		PrepareBudget:          10 * time.Second,
		TransportRetryWindow:   5 * time.Second,
		TransportRetryInterval: 250 * time.Millisecond,
		IdentityCheckInterval:  5 * time.Second,
	}
	reader, err := source.New(source.Deps{
		Targets: session,
		States:  session,
		Runtime: session,
		GetData: func(int) (source.GetData, error) {
			return &fakeGetData{fail: fmt.Errorf("source reader must not read")}, nil
		},
		Clock:  clock,
		Limits: source.DefaultLimits(),
	})
	if err != nil {
		t.Fatalf("source.New: %v", err)
	}
	entry, err := New(Deps{
		Source:           reader,
		States:           session,
		Receipts:         session,
		Runtime:          session,
		GetData:          func(int) (source.GetData, error) { return port, nil },
		Identity:         func(int) (IdentityProbe, error) { return identity, nil },
		Clock:            clock,
		Wait:             clock.Wait,
		NewObservationID: func() (string, error) { return fixtureObservationID, nil },
		Limits:           limits,
	})
	if err != nil {
		t.Fatalf("wait.New: %v", err)
	}
	return &harness{clock: clock, session: session, identity: identity, getdata: port, entry: entry, limits: limits}
}

// probeResponse 构造 endId 探针响应。
func probeResponse(endID *string, pid int) *getdata.Response {
	return &getdata.Response{
		Kind:      getdata.KindEndProbe,
		EndID:     endID,
		Server:    &getdata.ServerIdentity{PID: pid, Port: fixturePort, Version: "2.10.9"},
		BodyBytes: 64,
	}
}

// discoverResponse 构造发现页响应。
func discoverResponse(ids []string, records map[string]getdata.Record, lastID *string, pageSize int) *getdata.Response {
	if records == nil {
		records = map[string]getdata.Record{}
	}
	return &getdata.Response{
		Kind:      getdata.KindDiscover,
		NewIDs:    ids,
		Records:   records,
		LastID:    lastID,
		PageSize:  pageSize,
		Server:    &getdata.ServerIdentity{PID: fixtureServerPID, Port: fixturePort, Version: "2.10.9"},
		BodyBytes: 512,
	}
}

// anchoredDiscoverResponse 构造带锚点核对结果的发现页响应。
func anchoredDiscoverResponse(anchor string, present bool, ids []string, records map[string]getdata.Record, lastID *string, pageSize int) *getdata.Response {
	response := discoverResponse(ids, records, lastID, pageSize)
	response.Anchor = &getdata.AnchorCheck{ID: anchor, Present: present}
	return response
}

// refreshResponse 构造按 ID 刷新的响应。
func refreshResponse(ids []string, records map[string]getdata.Record) *getdata.Response {
	if records == nil {
		records = map[string]getdata.Record{}
	}
	return &getdata.Response{
		Kind:       getdata.KindRefresh,
		RefreshIDs: ids,
		Records:    records,
		Server:     &getdata.ServerIdentity{PID: fixtureServerPID, Port: fixturePort, Version: "2.10.9"},
		BodyBytes:  256,
	}
}

// fixtureStartedMS 是记录夹具的 startTime 毫秒值（fake clock 的 ready 时刻之后 500 ms）。
//
// 观察只接受 ready 之后出现的记录：R31 从保留窗口开头续读时，startTime 早于 ready 的记录是 ready
// 时就已在缓存里的旧请求，会被跳过。夹具因此必须落在 ready 之后，否则“回退页过滤”会让所有用例都
// 读不到记录。
var fixtureStartedMS = float64(time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC).Add(500 * time.Millisecond).UnixMilli())

// recordFixture 构造一条可被规范化的完整记录夹具。
func recordFixture(id, url string, startMS float64, ended bool) getdata.Record {
	record := getdata.Record{
		ID:        id,
		URL:       getdata.StringField(url),
		StartTime: getdata.NumberField(startMS),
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
	if ended {
		record.EndTime = getdata.NumberField(startMS + 10)
	}
	return record
}

// sseRecordFixture 构造一条 SSE 终态记录（正文只在 frames 里，永远读不到 res.body）。
func sseRecordFixture(id, url string, startMS float64) getdata.Record {
	record := recordFixture(id, url, startMS, true)
	record.Res.Headers = getdata.HeaderBlock{
		Present: true,
		Fields: []getdata.HeaderField{
			{Name: "content-type", Values: []string{"text/event-stream"}},
		},
	}
	return record
}

// compileFilter 编译一个观察用的过滤式（裸 pattern 按 URL 子串）。
func compileFilter(t *testing.T, expression string) *filter.Filter {
	t.Helper()
	compiled, err := filter.Compile(expression, filter.Options{})
	if err != nil {
		t.Fatalf("filter.Compile(%q): %v", expression, err)
	}
	return compiled
}

// options 返回一份用于单测的观察参数（状态机节奏压到毫秒级）。
func options(t *testing.T, expression string, count int, timeout time.Duration) Options {
	t.Helper()
	return Options{
		Filter:  compileFilter(t, expression),
		Count:   count,
		Timeout: timeout,
	}
}

// stringPtr 返回字符串指针。
func stringPtr(value string) *string { return &value }

// sizepad 生成一段随序号增长的填充（用来强制 state 文件大小变化）。
func sizepad(writes int) string {
	pad := ""
	for i := 0; i < writes; i++ {
		pad += "x"
	}
	return pad
}

// eventSink 收集状态机事件，模拟 WP5 的输出回调。
type eventSink struct {
	events []observe.Event
	// err 非空时 emit 返回它（模拟输出失败）。
	err error
}

// emit 实现 Run 的事件回调。
func (s *eventSink) emit(event observe.Event) error {
	if s.err != nil {
		return s.err
	}
	s.events = append(s.events, event)
	return nil
}

// kinds 返回事件类别序列。
func (s *eventSink) kinds() []observe.EventKind {
	kinds := make([]observe.EventKind, 0, len(s.events))
	for _, event := range s.events {
		kinds = append(kinds, event.Kind)
	}
	return kinds
}

// items 返回交付的 item。
func (s *eventSink) items() []*observe.Item {
	items := make([]*observe.Item, 0, len(s.events))
	for _, event := range s.events {
		if event.Kind == observe.EventItem && event.Item != nil {
			items = append(items, event.Item)
		}
	}
	return items
}

// summary 返回成功结束的 summary。
func (s *eventSink) summary() *observe.Summary {
	for _, event := range s.events {
		if event.Kind == observe.EventSummary {
			return event.Summary
		}
	}
	return nil
}

// failure 返回失败结束的错误。
func (s *eventSink) failure() *protocol.Error {
	for _, event := range s.events {
		if event.Kind == observe.EventFailure {
			return event.Failure
		}
	}
	return nil
}

// reportAnchor 按请求补上“锚点仍在缓存”的核对结果。
//
// 契约 §15.1：锚点存在性只能看响应里的 data.composerTime。观察层在带锚点的发现请求上必须看到
// Present=true，否则会按 R31 认为锚点被老化清掉。
func reportAnchor(request getdata.Request, response *getdata.Response) *getdata.Response {
	if anchor := request.Anchor(); anchor != "" {
		response.Anchor = &getdata.AnchorCheck{ID: anchor, Present: true}
	}
	return response
}
