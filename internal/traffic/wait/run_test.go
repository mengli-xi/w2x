package wait

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/traffic/observe"
	"w2x/internal/traffic/source"
	"w2x/internal/whistle/getdata"
)

// TestRunDeliversLockedTarget 覆盖“起点之后出现一条请求 → 锁定 → 终态交付”的完整循环。
//
// 依据 docs/traffic-observe.md §4/§5.2：发现时记录未终态就保守求值并锁定，5 s 存活核对看到
// endTime 后做一次完整读取，终态求值为 true 才交付。
func TestRunDeliversLockedTarget(t *testing.T) {
	h := newHarness(t, runningState(fixtureIncarnation))
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		return probeResponse(nil, fixtureServerPID), nil
	})
	observation, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, 30*time.Second))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	const (
		trafficID = "1780000000000-1"
		url       = "https://example.test/login"
	)
	discoveries := 0
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		switch request.Kind() {
		case getdata.KindDiscover:
			discoveries++
			if discoveries > 1 {
				return reportAnchor(request, discoverResponse(nil, nil, nil, 100)), nil
			}
			// 请求已经出现但还没有 endTime：观察层先锁定目标，不把它当成已完成结果。
			record := recordFixture(trafficID, url, fixtureStartedMS, false)
			return reportAnchor(request, discoverResponse([]string{trafficID},
				map[string]getdata.Record{trafficID: record}, stringPtr(trafficID), 100)), nil
		case getdata.KindRefresh:
			// 第一次是轻量存活核对（已出现 endTime），第二次是终态完整读取。
			record := recordFixture(trafficID, url, fixtureStartedMS, true)
			return refreshResponse([]string{trafficID}, map[string]getdata.Record{trafficID: record}), nil
		default:
			t.Fatalf("unexpected request kind %s", request.Kind())
			return nil, nil
		}
	})

	sink := &eventSink{}
	if err := observation.Run(context.Background(), sink.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	summary := sink.summary()
	if summary == nil {
		t.Fatalf("events = %v, want a summary", sink.kinds())
	}
	if !summary.Matched || summary.Reason != observe.SummaryMatched || summary.MatchedCount != 1 {
		t.Fatalf("summary = %+v", summary)
	}
	items := sink.items()
	if len(items) != 1 {
		t.Fatalf("items = %d, want 1", len(items))
	}
	if items[0].Capture.TrafficID != trafficID {
		t.Fatalf("item trafficId = %s", items[0].Capture.TrafficID)
	}
	if items[0].Observation.SelectionIndex != 0 || !items[0].Observation.SelectedByFilter ||
		items[0].Observation.FinalFilterResult != "true" {
		t.Fatalf("item observation = %+v", items[0].Observation)
	}
	kinds := h.getdata.kinds()
	want := []getdata.RequestKind{getdata.KindEndProbe, getdata.KindDiscover, getdata.KindRefresh, getdata.KindRefresh}
	if len(kinds) != len(want) {
		t.Fatalf("request kinds = %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("request kinds = %v, want %v", kinds, want)
		}
	}
	// 交付的 source 带 observationId；读取区间是本次观察的实际读取跨度。
	if summary.Source.ObservationID != fixtureObservationID {
		t.Fatalf("summary source observationId = %q", summary.Source.ObservationID)
	}
	if summary.Source.SessionID != fixtureSessionID || summary.Source.SourceEpoch != fixtureIncarnation {
		t.Fatalf("summary source = %+v", summary.Source)
	}
	if summary.Source.ReadStartedAt > summary.Source.ReadEndedAt {
		t.Fatalf("read interval is reversed: %+v", summary.Source)
	}
	if got := summary.Source.Coverage.ReasonCodes; len(got) != 1 || got[0] != source.ReasonNoEvictionLedger {
		t.Fatalf("coverage reasons = %v", got)
	}
	if summary.Stats.Polls < 3 || summary.Stats.ReadBytes <= 0 || !summary.Stats.PushedDown {
		t.Fatalf("stats = %+v", summary.Stats)
	}
}

// TestRunCandidateFullReadRetries 覆盖候选终态提示后的完整读取重试：读到事实才可交付，缺失则报丢失。
func TestRunCandidateFullReadRetries(t *testing.T) {
	for _, missing := range []bool{false, true} {
		name := "terminal record"
		if missing {
			name = "evicted before retry"
		}
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, runningState(fixtureIncarnation))
			h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
				return probeResponse(nil, fixtureServerPID), nil
			})
			observation, err := h.entry.Prepare(context.Background(), options(t, "s:200", 1, 10*time.Second))
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			defer observation.Close()
			const trafficID = "1780000000000-8"
			transport := unreachableGetDataError(t)
			discoveries, refreshes := 0, 0
			h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
				switch request.Kind() {
				case getdata.KindDiscover:
					discoveries++
					if discoveries > 1 {
						return reportAnchor(request, discoverResponse(nil, nil, nil, 100)), nil
					}
					record := recordFixture(trafficID, "https://example.test/retry", fixtureStartedMS, false)
					return reportAnchor(request, discoverResponse([]string{trafficID},
						map[string]getdata.Record{trafficID: record}, stringPtr(trafficID), 100)), nil
				case getdata.KindRefresh:
					refreshes++
					if refreshes == 2 {
						// 第一次刷新只给终态提示；随后的完整读取传输失败，不能提交半轮结果。
						return nil, transport
					}
					if refreshes > 3 {
						t.Fatalf("unexpected extra read after retry: %d", refreshes)
					}
					if refreshes == 3 && missing {
						return refreshResponse(nil, nil), nil
					}
					record := recordFixture(trafficID, "https://example.test/retry", fixtureStartedMS, true)
					return refreshResponse([]string{trafficID}, map[string]getdata.Record{trafficID: record}), nil
				default:
					t.Fatalf("unexpected request kind %s", request.Kind())
					return nil, nil
				}
			})
			sink := &eventSink{}
			if err := observation.Run(context.Background(), sink.emit); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if refreshes != 3 {
				t.Fatalf("refreshes = %d, want hint, failed full read, retry", refreshes)
			}
			if missing {
				failure := sink.failure()
				if failure == nil || failure.Code != observe.CodeCandidateLost || failure.Details["trafficId"] != trafficID {
					t.Fatalf("failure = %+v, want lost candidate", failure)
				}
				if sink.summary() != nil || len(sink.items()) != 0 || observation.Snapshot().Stats.CandidateMissingBeforeTerminal != 1 {
					t.Fatalf("events = %v snapshot = %+v, want failure without timeout or delivery", sink.kinds(), observation.Snapshot())
				}
			} else {
				if sink.failure() != nil || sink.summary() == nil || sink.summary().Reason != observe.SummaryMatched {
					t.Fatalf("events = %v, want matched after retry", sink.kinds())
				}
				items := sink.items()
				if len(items) != 1 || items[0].Capture.TrafficID != trafficID || items[0].Observation.FinalFilterResult != "true" {
					t.Fatalf("items = %+v, want the same candidate delivered once", items)
				}
			}
		})
	}
}

// TestRunPageBacklogContinuesImmediately 覆盖满页立即续读与空闲间隔。
//
// 满页（len(newIds) >= 页大小且仍有可推进锚点）时下一轮 Wait=0；未满页说明 Whistle 已扫到当时末尾，
// 回到 500 ms 空闲间隔（traffic-observe.md §3）。
func TestRunPageBacklogContinuesImmediately(t *testing.T) {
	h := newHarness(t, runningState(fixtureIncarnation))
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		return probeResponse(nil, fixtureServerPID), nil
	})
	prepared := options(t, "example.test", 1, 2*time.Second)
	prepared.PageSize = 2
	observation, err := h.entry.Prepare(context.Background(), prepared)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	discoveries := 0
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		if request.Kind() != getdata.KindDiscover {
			return refreshResponse(nil, nil), nil
		}
		discoveries++
		if discoveries == 1 {
			// 满页：两条都不命中过滤式，但仍有可推进锚点。
			first, second := recordFixture("1780000000000-1", "https://other.test/a", fixtureStartedMS, true),
				recordFixture("1780000000000-2", "https://other.test/b", fixtureStartedMS+1, true)
			return reportAnchor(request, discoverResponse([]string{first.ID, second.ID},
				map[string]getdata.Record{first.ID: first, second.ID: second}, stringPtr(second.ID), 2)), nil
		}
		return reportAnchor(request, discoverResponse(nil, nil, nil, 2)), nil
	})
	sink := &eventSink{}
	if err := observation.Run(context.Background(), sink.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	waits := h.clock.recordedWaits()
	if len(waits) < 3 {
		t.Fatalf("waits = %v", waits)
	}
	if waits[0] != 0 {
		t.Fatalf("first wait = %s, want 0（起点之后立即发现）", waits[0])
	}
	if waits[1] != 0 {
		t.Fatalf("second wait = %s, want 0（满页立即续读）", waits[1])
	}
	if waits[2] != observe.IdlePollInterval {
		t.Fatalf("third wait = %s, want %s", waits[2], observe.IdlePollInterval)
	}
	summary := sink.summary()
	if summary == nil || summary.Reason != observe.SummaryTimeout {
		t.Fatalf("summary = %+v, want timeout", summary)
	}
}

// TestRunCancellationExitsImmediately 覆盖撤销：等待用可取消 timer，取消后立刻以失败事件结束。
func TestRunCancellationExitsImmediately(t *testing.T) {
	h := newHarness(t, runningState(fixtureIncarnation))
	h.entry.deps.Wait = timerWait
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		if request.Kind() == getdata.KindEndProbe {
			return probeResponse(nil, fixtureServerPID), nil
		}
		return reportAnchor(request, discoverResponse(nil, nil, nil, 100)), nil
	})
	observation, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, time.Hour))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	// 观察进入 500 ms 空闲等待之后取消：Run 不能把这次等待睡完。
	time.AfterFunc(50*time.Millisecond, cancel)
	started := time.Now()
	sink := &eventSink{}
	if err := observation.Run(ctx, sink.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("Run returned after %s, want an immediate exit", elapsed)
	}
	failure := sink.failure()
	if failure == nil || failure.Code != protocol.CodeCancelled {
		t.Fatalf("failure = %v, want %s", failure, protocol.CodeCancelled)
	}
}

// TestRunRetriesTransportFailureWithinWindow 覆盖传输失败窗口内的重试：不向状态机报失败。
func TestRunRetriesTransportFailureWithinWindow(t *testing.T) {
	h := newHarness(t, runningState(fixtureIncarnation))
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		return probeResponse(nil, fixtureServerPID), nil
	})
	observation, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, 30*time.Second))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	baseline := h.session.healthCount()
	transport := unreachableGetDataError(t)
	const trafficID = "1780000000000-7"
	discoveries := 0
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		if request.Kind() != getdata.KindDiscover {
			return refreshResponse(nil, nil), nil
		}
		discoveries++
		if discoveries == 1 {
			return nil, transport
		}
		record := recordFixture(trafficID, "https://example.test/ok", fixtureStartedMS, true)
		return discoverResponse([]string{trafficID},
			map[string]getdata.Record{trafficID: record}, stringPtr(trafficID), 100), nil
	})
	sink := &eventSink{}
	if err := observation.Run(context.Background(), sink.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if failure := sink.failure(); failure != nil {
		t.Fatalf("failure = %+v, want none inside the retry window", failure)
	}
	if calls := h.session.healthCount() - baseline; calls != 0 {
		t.Fatalf("EnsureHealthy calls after prepare = %d, want 0 inside the window", calls)
	}
	if summary := sink.summary(); summary == nil || summary.MatchedCount != 1 {
		t.Fatalf("summary = %+v, want one delivered item", summary)
	}
	// 计数包含准备阶段的起点探针、失败的那一轮发现与重试成功的那一轮。
	if counters := observation.Counters(); counters.Polls != 3 {
		t.Fatalf("counters = %+v, want the probe, the failed attempt and the retry", counters)
	}
}

// TestRunTransportFailureBeyondWindowReportsCause 覆盖窗口外的收敛：先做一次健康探测，再按它的结论报错。
func TestRunTransportFailureBeyondWindowReportsCause(t *testing.T) {
	unhealthy := protocol.NewError(protocol.CategoryOperational, "SESSION_RUNNING_UNHEALTHY",
		"Running session failed the full ensure-running probe", nil)
	cases := []struct {
		name      string
		healthErr error
		wantCode  string
	}{
		{name: "unhealthy", healthErr: unhealthy, wantCode: "SESSION_RUNNING_UNHEALTHY"},
		{
			name:      "healthy but unreadable",
			healthErr: nil,
			wantCode:  getdata.ReasonSourceUnreachable.Code(),
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			h := newHarness(t, runningState(fixtureIncarnation))
			h.entry.deps.Limits.TransportRetryWindow = time.Millisecond
			h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
				return probeResponse(nil, fixtureServerPID), nil
			})
			observation, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, 30*time.Second))
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			baseline := h.session.healthCount()
			transport := unreachableGetDataError(t)
			h.getdata.setHandle(func(getdata.Request) (*getdata.Response, error) {
				return nil, transport
			})
			h.session.setHealthErr(testCase.healthErr)
			sink := &eventSink{}
			if err := observation.Run(context.Background(), sink.emit); err != nil {
				t.Fatalf("Run: %v", err)
			}
			failure := sink.failure()
			if failure == nil || failure.Code != testCase.wantCode {
				t.Fatalf("failure = %v, want %s", failure, testCase.wantCode)
			}
			if calls := h.session.healthCount() - baseline; calls != 1 {
				t.Fatalf("EnsureHealthy calls after prepare = %d, want 1", calls)
			}
			// 失败路径仍能拿到本次观察的 source（WP5 用它写 failed end meta）。
			if _, ok := observation.Source(); !ok {
				t.Fatal("source is missing on the failure path")
			}
		})
	}
}

// TestRunSessionStopsFailObservation 覆盖 R29：观察期间 Session 被 stop/kill/重启，以失败结束。
func TestRunSessionStopsFailObservation(t *testing.T) {
	completedReceipt := &session.KillReceipt{
		SessionID:            fixtureSessionID,
		Phase:                session.KillReceiptCompleted,
		NameMappingFinalized: true,
	}
	cases := []struct {
		name       string
		mutate     func(t *testing.T, h *harness)
		wantCode   string
		wantReason string
	}{
		{
			name:     "stopped",
			mutate:   func(t *testing.T, h *harness) { h.session.setState(t, stoppedState()) },
			wantCode: session.CodeNotRunning,
		},
		{
			name:     "state removed without receipt",
			mutate:   func(t *testing.T, h *harness) { h.session.removeState(t) },
			wantCode: session.CodeNotFound,
		},
		{
			name: "state removed after kill",
			mutate: func(t *testing.T, h *harness) {
				h.session.setReceipt(completedReceipt)
				h.session.removeState(t)
			},
			wantCode: session.CodeAlreadyKilled,
		},
		{
			name:       "incarnation changed",
			mutate:     func(t *testing.T, h *harness) { h.session.setState(t, runningState(fixtureNextEpoch)) },
			wantCode:   source.CodeSessionChanged,
			wantReason: ReasonStateIncarnation,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			h := newHarness(t, runningState(fixtureIncarnation))
			h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
				return probeResponse(nil, fixtureServerPID), nil
			})
			observation, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, 30*time.Second))
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			mutated := false
			h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
				if request.Kind() == getdata.KindDiscover && !mutated {
					// 第一轮发现之后改变 Session 事实：下一轮的每轮检测必须发现它。
					mutated = true
					testCase.mutate(t, h)
				}
				return reportAnchor(request, discoverResponse(nil, nil, nil, 100)), nil
			})
			sink := &eventSink{}
			if err := observation.Run(context.Background(), sink.emit); err != nil {
				t.Fatalf("Run: %v", err)
			}
			failure := sink.failure()
			if failure == nil || failure.Code != testCase.wantCode {
				t.Fatalf("failure = %v, want %s", failure, testCase.wantCode)
			}
			if testCase.wantReason != "" && failure.Details["reason"] != testCase.wantReason {
				t.Fatalf("failure details = %v, want reason %s", failure.Details, testCase.wantReason)
			}
		})
	}
}

// TestRunDetectsServerPIDChange 覆盖 C9：同端口重启后只有 server.pid 能识别换代（契约 §15.9）。
func TestRunDetectsServerPIDChange(t *testing.T) {
	h := newHarness(t, runningState(fixtureIncarnation))
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		return probeResponse(nil, fixtureServerPID), nil
	})
	observation, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, 30*time.Second))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		response := reportAnchor(request, discoverResponse(nil, nil, nil, 100))
		response.Server = &getdata.ServerIdentity{PID: fixtureOtherPID, Port: fixturePort, Version: "2.10.9"}
		return response, nil
	})
	sink := &eventSink{}
	if err := observation.Run(context.Background(), sink.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	failure := sink.failure()
	if failure == nil || failure.Code != source.CodeSessionChanged {
		t.Fatalf("failure = %v, want %s", failure, source.CodeSessionChanged)
	}
	if failure.Details["reason"] != ReasonServerPID {
		t.Fatalf("details = %v", failure.Details)
	}
}

// TestRunDetectsIdentityChange 覆盖每 5 s 一次的身份 nonce 核对。
func TestRunDetectsIdentityChange(t *testing.T) {
	h := newHarness(t, runningState(fixtureIncarnation))
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		return probeResponse(nil, fixtureServerPID), nil
	})
	observation, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, 30*time.Second))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	discoveries := 0
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		discoveries++
		if discoveries == 1 {
			// 让假时钟越过 5 s 核对周期，并同时替换端口上的身份 nonce。
			h.clock.Advance(6 * time.Second)
			h.identity.set("other-nonce", true)
		}
		return reportAnchor(request, discoverResponse(nil, nil, nil, 100)), nil
	})
	sink := &eventSink{}
	if err := observation.Run(context.Background(), sink.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	failure := sink.failure()
	if failure == nil || failure.Code != source.CodeSessionChanged {
		t.Fatalf("failure = %v, want %s", failure, source.CodeSessionChanged)
	}
	if failure.Details["reason"] != ReasonIdentityNonce {
		t.Fatalf("details = %v", failure.Details)
	}
}

// TestRunCachesStateFileReads 覆盖“先 stat，变了才重读”：文件没变时不重复反序列化 state。
func TestRunCachesStateFileReads(t *testing.T) {
	h := newHarness(t, runningState(fixtureIncarnation))
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		return probeResponse(nil, fixtureServerPID), nil
	})
	observation, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, 2*time.Second))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		return reportAnchor(request, discoverResponse(nil, nil, nil, 100)), nil
	})
	before := h.session.readCount()
	sink := &eventSink{}
	if err := observation.Run(context.Background(), sink.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if after := h.session.readCount(); after != before {
		t.Fatalf("state reads grew from %d to %d while the file was unchanged", before, after)
	}

	if counters := observation.Counters(); counters.Rounds < 2 {
		t.Fatalf("rounds = %d, want several polling rounds", counters.Rounds)
	}
}

// TestCountersSnapshotIsReadableWhileRunning 覆盖计数快照：WP5 可以从另一个 goroutine 读。
func TestCountersSnapshotIsReadableWhileRunning(t *testing.T) {
	h := newHarness(t, runningState(fixtureIncarnation))
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		return probeResponse(nil, fixtureServerPID), nil
	})
	observation, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, 2*time.Second))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		return reportAnchor(request, discoverResponse(nil, nil, nil, 100)), nil
	})
	sink := &eventSink{}
	if err := observation.Run(context.Background(), sink.emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	counters := observation.Counters()
	if counters.Rounds == 0 || counters.Polls == 0 || counters.ReadBytes == 0 || !counters.PushedDown {
		t.Fatalf("counters = %+v", counters)
	}
	if counters.Decode < 0 || counters.Eval < 0 {
		t.Fatalf("counters = %+v, durations must not be negative", counters)
	}
	snapshot := observation.Snapshot()
	if snapshot.Stats.Polls <= 0 || counters.Polls < int64(snapshot.Stats.Polls) {
		// 计数快照包含准备阶段的起点探针，状态机统计只累计轮内请求。
		t.Fatalf("snapshot polls = %d, counters = %d", snapshot.Stats.Polls, counters.Polls)
	}
	sourceDTO, ok := observation.Source()
	if !ok {
		t.Fatal("source is missing")
	}
	encoded, err := json.Marshal(sourceDTO)
	if err != nil {
		t.Fatalf("marshal source: %v", err)
	}
	if !strings.Contains(string(encoded), `"observationId":"`+fixtureObservationID+`"`) {
		t.Fatalf("source = %s, want observationId", encoded)
	}
}

// TestRunStopsOnCallbackFailure 覆盖输出失败：回调错误原样上浮并停止轮询。
func TestRunStopsOnCallbackFailure(t *testing.T) {
	h := newHarness(t, runningState(fixtureIncarnation))
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		return probeResponse(nil, fixtureServerPID), nil
	})
	observation, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, 30*time.Second))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		return reportAnchor(request, discoverResponse(nil, nil, nil, 100)), nil
	})
	outputErr := errors.New("output closed")
	sink := &eventSink{err: outputErr}
	if err := observation.Run(context.Background(), sink.emit); !errors.Is(err, outputErr) {
		t.Fatalf("Run error = %v, want the callback error", err)
	}
}

// unreachableGetDataError 取一个真实的“源不可达”适配器错误。
//
// 用端口 1 上真实的连接失败来得到 `source-unreachable`，而不是伪造一个适配器错误类型：分类逻辑必须按
// 真实适配器的 reason 决定重试还是结束。沙箱里没有进程监听 127.0.0.1:1，拨号失败是确定的。
func unreachableGetDataError(t *testing.T) error {
	t.Helper()
	client, err := getdata.New(getdata.Options{ControlURL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatalf("getdata.New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, doErr := client.Do(ctx, getdata.NewEndProbeRequest())
	var failure *getdata.Error
	if !errors.As(doErr, &failure) || failure.Reason() != getdata.ReasonSourceUnreachable {
		t.Skipf("loopback port 1 did not produce source-unreachable: %v", doErr)
	}
	return doErr
}
