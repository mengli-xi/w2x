package wait

import (
	"context"
	"strings"
	"testing"
	"time"

	"w2x/internal/traffic/observe"
	"w2x/internal/whistle/getdata"
)

// TestBuildRequestShapes 覆盖状态机读取语义到 get-data 请求的映射。
//
// 空游标必须映射成初始哨兵 `0`（DESIGN §5.1），带核对时锚点就是同一页的 cursor（DESIGN §5.5），
// 轻量刷新用 status=-0（契约 §4），完整读取不带 status。
func TestBuildRequestShapes(t *testing.T) {
	t.Run("initial cursor", func(t *testing.T) {
		request, err := buildRequest(observe.Read{Kind: observe.ReadDiscovery, Count: 100})
		if err != nil {
			t.Fatalf("buildRequest: %v", err)
		}
		if request.Kind() != getdata.KindDiscover || request.Cursor() != getdata.InitialCursor {
			t.Fatalf("request = kind %s cursor %q", request.Kind(), request.Cursor())
		}
		if request.Anchor() != "" {
			t.Fatalf("initial discovery must not carry an anchor: %q", request.Anchor())
		}
	})
	t.Run("anchored discovery", func(t *testing.T) {
		request, err := buildRequest(observe.Read{
			Kind: observe.ReadDiscovery, Cursor: "1780000000000-3", Count: 20, URL: "example.test", CheckAnchor: true,
		})
		if err != nil {
			t.Fatalf("buildRequest: %v", err)
		}
		if request.Kind() != getdata.KindDiscover || request.Anchor() != "1780000000000-3" {
			t.Fatalf("request = kind %s anchor %q", request.Kind(), request.Anchor())
		}
	})
	t.Run("refresh and full read", func(t *testing.T) {
		refresh, err := buildRequest(observe.Read{Kind: observe.ReadRefresh, IDs: []string{"a"}})
		if err != nil {
			t.Fatalf("buildRequest: %v", err)
		}
		if refresh.Kind() != getdata.KindRefresh {
			t.Fatalf("refresh kind = %s", refresh.Kind())
		}
		full, err := buildRequest(observe.Read{Kind: observe.ReadFull, IDs: []string{"a"}})
		if err != nil {
			t.Fatalf("buildRequest: %v", err)
		}
		if full.Kind() != getdata.KindRefresh {
			t.Fatalf("full kind = %s", full.Kind())
		}
	})
}

// TestTranslateKeepsAnchorEndTime 覆盖锚点核对结果里的时间事实映射。
//
// R31 用 composerTime.endTime 判断锚点的消失能不能由老化解释（契约 §15.1、§15.5）：锚点在途时
// endTime 缺失，终态时是毫秒数字。只有锚点在缓存里（Present）才有这份事实。
func TestTranslateKeepsAnchorEndTime(t *testing.T) {
	h := newHarness(t, runningState(fixtureIncarnation))
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		return probeResponse(stringPtr("1000"), fixtureServerPID), nil
	})
	observation, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, 30*time.Second))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	read := observe.Read{Kind: observe.ReadDiscovery, Cursor: "1000-1", Count: 100, CheckAnchor: true}
	ended := int64(1780000000010)
	cases := []struct {
		name        string
		anchor      *getdata.AnchorCheck
		wantPresent bool
		wantEnded   *int64
	}{
		{name: "present and ended", anchor: &getdata.AnchorCheck{ID: "1000-1", Present: true,
			Time: &getdata.ComposerTime{StartTime: 1780000000000, EndTime: &ended}}, wantPresent: true, wantEnded: &ended},
		{name: "present in flight", anchor: &getdata.AnchorCheck{ID: "1000-1", Present: true,
			Time: &getdata.ComposerTime{StartTime: 1780000000000}}, wantPresent: true},
		{name: "missing", anchor: &getdata.AnchorCheck{ID: "1000-1"}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			response := &getdata.Response{Kind: getdata.KindDiscover, Anchor: testCase.anchor}
			result, _, failure := observation.translate(read, response)
			if failure != nil {
				t.Fatalf("translate: %+v", failure.err)
			}
			if result.AnchorPresent != testCase.wantPresent {
				t.Fatalf("anchorPresent = %v, want %v", result.AnchorPresent, testCase.wantPresent)
			}
			switch {
			case !testCase.wantPresent:
				// 锚点缺失时不能声称任何时间事实。
				if result.AnchorTime != nil {
					t.Fatalf("anchor time = %+v, want none for a missing anchor", result.AnchorTime)
				}
			case testCase.wantEnded == nil:
				if result.AnchorTime == nil || result.AnchorTime.EndedAt != nil {
					t.Fatalf("anchor time = %+v, want in-flight (no endTime)", result.AnchorTime)
				}
			default:
				if result.AnchorTime == nil || result.AnchorTime.EndedAt == nil {
					t.Fatalf("anchor endTime missing, want %d", *testCase.wantEnded)
				}
				if got := result.AnchorTime.EndedAt.UnixMilli(); got != *testCase.wantEnded {
					t.Fatalf("anchor endTime = %d, want %d", got, *testCase.wantEnded)
				}
			}
		})
	}
}

// TestRunDeliversTerminalRecordWithoutBodyRetry 覆盖“不再等正文”的两类终态记录。
//
// SSE 的正文只在 frames 里（契约 §15.10），`res.body:false` 表示 Whistle 已整段丢弃正文：两者都不该
// 进入 R30 的 50ms/500ms 重读窗口，否则每条这类目标都会白等 500 ms。
func TestRunDeliversTerminalRecordWithoutBodyRetry(t *testing.T) {
	cases := []struct {
		name   string
		record func(id, url string, startMS float64) getdata.Record
	}{
		{name: "sse", record: sseRecordFixture},
		{name: "body discarded", record: func(id, url string, startMS float64) getdata.Record {
			record := recordFixture(id, url, startMS, true)
			record.Res.Body = getdata.Body{Text: getdata.BoolField(false)}
			return record
		}},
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
			const trafficID = "1780000000000-9"
			h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
				record := testCase.record(trafficID, "https://example.test/stream", fixtureStartedMS)
				return reportAnchor(request, discoverResponse([]string{trafficID},
					map[string]getdata.Record{trafficID: record}, stringPtr(trafficID), 100)), nil
			})
			sink := &eventSink{}
			if err := observation.Run(context.Background(), sink.emit); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if summary := sink.summary(); summary == nil || summary.MatchedCount != 1 {
				t.Fatalf("summary = %+v, want one delivered item", summary)
			}
			kinds := h.getdata.kinds()
			if len(kinds) != 2 || kinds[0] != getdata.KindEndProbe || kinds[1] != getdata.KindDiscover {
				t.Fatalf("request kinds = %v, want only the probe and one discovery", kinds)
			}
		})
	}
}

// TestRunItemKeepsSourceInterval 覆盖交付 item 的 source 读取区间与 observationId。
//
// item 由 WP5 投影，本层保证 `Observation.Source()` 在事件回调期间就是这一轮的 source：带
// observationId、读取区间从本次观察的起点探针开始、结束时间不早于开始时间。
func TestRunItemKeepsSourceInterval(t *testing.T) {
	h := newHarness(t, runningState(fixtureIncarnation))
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		return probeResponse(nil, fixtureServerPID), nil
	})
	observation, err := h.entry.Prepare(context.Background(), options(t, "example.test", 1, 30*time.Second))
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	const trafficID = "1780000000000-11"
	h.getdata.setHandle(func(request getdata.Request) (*getdata.Response, error) {
		record := recordFixture(trafficID, "https://example.test/item", fixtureStartedMS, true)
		return reportAnchor(request, discoverResponse([]string{trafficID},
			map[string]getdata.Record{trafficID: record}, stringPtr(trafficID), 100)), nil
	})
	var itemSource string
	sink := &eventSink{}
	sink.err = nil
	emit := func(event observe.Event) error {
		if event.Kind == observe.EventItem {
			dto, ok := observation.Source()
			if !ok {
				t.Fatal("source is missing while delivering an item")
			}
			itemSource = dto.ObservationID
			if dto.ReadStartedAt > dto.ReadEndedAt {
				t.Fatalf("read interval is reversed: %+v", dto)
			}
			if !strings.HasPrefix(dto.ReadStartedAt, "2026-11-04T00:00:00") {
				// 起点是准备阶段那次探针，之后每轮只推进 readEndedAt。
				t.Fatalf("readStartedAt = %q, want the starting probe time", dto.ReadStartedAt)
			}
		}
		return sink.emit(event)
	}
	if err := observation.Run(context.Background(), emit); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if itemSource != fixtureObservationID {
		t.Fatalf("item source observationId = %q", itemSource)
	}
}
