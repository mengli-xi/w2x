//go:build integration && unix

package getdata_test

// 本文件是检查点 4 WP2（get-data 观察用请求与短超时）的端到端集成用例。
//
// 它只验证适配器本身：新请求的 query 形状在真实 Whistle 上得到 C1 期望的响应、`-0` 刷新的
// 部分记录可以被消费、`server.pid` 能绑定实例、stop 之后的请求被识别为“源不可达”。观察
// 状态机与轮询循环不在本包（WP3–WP5），这里不实现它们。
//
// 前置状态用本包既有的真实入口：`startWhistle` 以直接子进程方式启动隔离 HOME/WHISTLE_PATH 的
// Whistle 2.10.9（见 integration_test.go 的说明），经代理发真实请求，不写任何夹具 state 文件。
// 停止只走实例自己记录的进程组（不按命令行模式匹配），与 `internal/whistle/proc` 同一条路径。

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"

	"w2x/internal/whistle/getdata"
)

// waitForRecordID 用发现请求等到指定路径的记录出现，返回它的 ID。
//
// 记录的 ID 只能在出现后从响应里读；这里按 URL 过滤轮询，等到即停，不用固定 sleep 猜。
func waitForRecordID(t *testing.T, client *getdata.Client, path string) string {
	t.Helper()
	deadline := time.Now().Add(contractQueryTimeout)
	for {
		page := discover(t, client, getdata.InitialCursor, getdata.MaxDiscoverCount, &getdata.Filter{URL: path})
		if len(page.NewIDs) == 1 {
			return page.NewIDs[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s 在 %s 内没有出现（发现结果 %v）", path, contractQueryTimeout, page.NewIDs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// waitForTerminalAnchor 用 composerReqId 时间探针等到锚点进入终态（有 endTime）。
//
// 依据契约 §5 与 §15.1：composerTime 出现表示记录仍在缓存，endTime 出现表示已终态；
// 锚点存在性不能用 newIds 是否为空推断。
func waitForTerminalAnchor(t *testing.T, client *getdata.Client, id string) getdata.ComposerTime {
	t.Helper()
	deadline := time.Now().Add(contractQueryTimeout)
	for {
		probe := composerProbe(t, client, id)
		if probe.ComposerTime != nil && probe.ComposerTime.EndTime != nil {
			return *probe.ComposerTime
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s 在 %s 内没有进入终态: %+v", id, contractQueryTimeout, probe.ComposerTime)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestWaitAdapterRequests 验证检查点 4 WP2 需要的四件事都接到真实 Whistle 上。
//
// 断言依据（契约章节 + 探针名，全部来自 docs/contracts/whistle-2.10.9-get-data.md §15）：
//   - 发现 + 锚点同请求：§15.1 C1（TestProbeWaitDiscoveryAnchor）；composerTime 在 data 对象里。
//   - `-0` 刷新保留响应侧、删 url 与请求 headers：§15.3 C3（TestProbeWaitStatusMinusZero）。
//   - server.pid/port/version 每轮都存在且 pid 是处理该请求的进程：§15.7 C7（TestProbeWaitIdentityAndCost）。
//   - stop 之后请求连接被拒：§15.9 C9（TestProbeWaitInstanceChange）。
func TestWaitAdapterRequests(t *testing.T) {
	instance := startWhistle(t)
	client := contractClient(t, instance)
	proxy := proxyClient(t, instance)
	fixture := fixtureServer(t)

	const path = "/wait/adapter"
	fetchViaProxy(t, proxy, http.MethodPost, fixture.URL+path+"?w2x=cp4-wp2", []byte("request-body-cp4-wp2"),
		map[string]string{"content-type": "text/plain"})
	id := waitForRecordID(t, client, path)
	t.Logf("记录 ID=%q", id)
	anchorTime := waitForTerminalAnchor(t, client, id)

	// 1) 发现 + 锚点核对同请求：cursor 与锚点都用这条已观察到的记录（ADR 0019 R31 的重新锚定
	// 也是这个形状）。§15.1 的“已在尾部”情形应同时给出空 newIds 与存在的 composerTime。
	anchored, err := getdata.NewAnchoredDiscoverRequest(id, getdata.MaxDiscoverCount, nil, id)
	if err != nil {
		t.Fatalf("construct anchored discover: %v", err)
	}
	page, err := client.Do(context.Background(), anchored)
	if err != nil {
		t.Fatalf("anchored discover: %v", err)
	}
	if page.Anchor == nil {
		t.Fatalf("锚点核对请求没有返回锚点结论: %+v", page)
	}
	if !page.Anchor.Present {
		t.Fatalf("存活锚点 %q 被判定为不存在（composerTime 缺失）", id)
	}
	if page.Anchor.Time == nil || page.Anchor.Time.EndTime == nil {
		t.Fatalf("锚点时间字段不完整: %+v", page.Anchor.Time)
	}
	if page.Anchor.Time.StartTime != anchorTime.StartTime {
		t.Fatalf("锚点 startTime=%d，探针读到 %d", page.Anchor.Time.StartTime, anchorTime.StartTime)
	}
	if len(page.NewIDs) != 0 || page.LastID != nil {
		// 尾部之后没有新记录；§15.1 的“已在尾部”行。
		t.Fatalf("尾部锚点之后仍有 newIds=%v lastId=%v", page.NewIDs, page.LastID)
	}
	if page.EndID == nil || *page.EndID != id {
		t.Fatalf("尾部 endId=%v，期望 %q", page.EndID, id)
	}

	// 未知锚点必须与“锚点存活但无新记录”区分开：§15.1 “未知等长 cursor”行，
	// composerTime 缺失（发现结果仍可能由静默回退给出，不能当连续证据）。
	unknown, err := getdata.NewAnchoredDiscoverRequest(id+"0", getdata.MaxDiscoverCount, nil, id+"0")
	if err != nil {
		t.Fatalf("construct unknown anchored discover: %v", err)
	}
	unknownPage, err := client.Do(context.Background(), unknown)
	if err != nil {
		t.Fatalf("unknown anchored discover: %v", err)
	}
	if unknownPage.Anchor == nil || unknownPage.Anchor.Present {
		t.Fatalf("未知锚点被判定为存在: %+v", unknownPage.Anchor)
	}

	// 2) 实例身份：§15.7 C7，pid 是处理请求的进程，port 与控制端口一致，version 是支持矩阵版本。
	if !page.Server.Known() {
		t.Fatalf("响应没有可用的 server.pid: %+v", page.Server)
	}
	control, err := url.Parse(instance.controlURL)
	if err != nil {
		t.Fatalf("parse control url: %v", err)
	}
	wantPort, err := strconv.Atoi(control.Port())
	if err != nil {
		t.Fatalf("parse control port: %v", err)
	}
	if page.Server.Port != wantPort {
		t.Fatalf("server.port=%d，期望 %d", page.Server.Port, wantPort)
	}
	if page.Server.Version != whistleVersion {
		t.Fatalf("server.version=%q，期望 %q", page.Server.Version, whistleVersion)
	}
	if page.Server.PID != instance.cmd.Process.Pid {
		// 主进程 pid 与 server.pid 在 pfork/service 模式下可能不同，这里只记录差异；
		// 观察层需要的“同一实例”判据是每轮 pid 稳定，而不是它等于主进程 pid。
		t.Logf("server.pid=%d，测试启动的主进程 pid=%d", page.Server.PID, instance.cmd.Process.Pid)
	}

	// 3) `-0` 轻量刷新：部分记录必须能整页解析，且正文不可用要与空正文分开。
	// §15.3 C3：url/rulesHeaders/请求 headers 被删；响应侧整侧保留。
	refresh, err := getdata.NewRefreshRequest([]string{id}, []string{"-0"})
	if err != nil {
		t.Fatalf("construct -0 refresh: %v", err)
	}
	refreshed, err := client.Do(context.Background(), refresh)
	if err != nil {
		t.Fatalf("-0 refresh: %v", err)
	}
	if !refreshed.StatusRefresh {
		t.Fatalf("-0 刷新没有被标成部分记录: %+v", refreshed)
	}
	record, ok := refreshed.Records[id]
	if !ok {
		t.Fatalf("-0 刷新缺少记录 %q: %+v", id, refreshed.MissingRefreshIDs)
	}
	if record.URL.Present() {
		t.Fatalf("-0 刷新保留了 url（源码无条件删除）: %+v", record.URL)
	}
	if record.Req == nil || record.Res == nil {
		t.Fatalf("-0 刷新缺少 req/res 对象: %+v", record)
	}
	if record.Req.Headers.Present {
		t.Fatalf("-0 刷新保留了请求 headers: %+v", record.Req.Headers)
	}
	if !record.Res.Headers.Present {
		t.Fatalf("-0 刷新丢了响应 headers: %+v", record.Res.Headers)
	}
	if got := record.Req.Body.State(); got != getdata.BodyStripped {
		t.Fatalf("请求正文状态=%v，期望 BodyStripped（body:\"\" 且无 base64 不是空正文）", got)
	}
	if got := record.Res.Body.State(); got != getdata.BodyCaptured {
		t.Fatalf("响应正文状态=%v，期望 BodyCaptured", got)
	}

	// 4) Session 被外部停止后，请求必须被识别为“源不可达”，而不是超时或解析失败。
	// §15.9 C9：stop 之后 get-data 是连接被拒；观察层据此按源故障结束。
	instance.stop(t)
	observer, err := getdata.New(getdata.Options{
		ControlURL: instance.controlURL,
		Timeouts:   durationPtr(getdata.ObservationTimeoutProfile()),
	})
	if err != nil {
		t.Fatalf("construct observer client: %v", err)
	}
	_, doErr := observer.Do(context.Background(), getdata.NewEndProbeRequest())
	var getDataErr *getdata.Error
	if !errors.As(doErr, &getDataErr) {
		t.Fatalf("stop 之后的请求错误 = %v，期望 *getdata.Error", doErr)
	}
	if getDataErr.Reason() != getdata.ReasonSourceUnreachable {
		t.Fatalf("stop 之后的请求 reason=%q，期望 %q（契约 §15.9）", getDataErr.Reason(), getdata.ReasonSourceUnreachable)
	}
	// 错误只带 reason 与固定路径，不回显端口或上游文本。
	if len(getDataErr.Details()) != 2 {
		t.Fatalf("错误 details = %v", getDataErr.Details())
	}
}

// durationPtr 返回档位指针（集成用例里也用它构造观察客户端）。
func durationPtr(profile getdata.TimeoutProfile) *getdata.TimeoutProfile { return &profile }
