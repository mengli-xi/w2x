package source

import (
	"context"
	"testing"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/traffic/capture"
	"w2x/internal/whistle/getdata"
)

// TestReadReturnsNormalizedCapture 覆盖 detail/replay 的按 ID 读取：完整事实 + source DTO。
func TestReadReturnsNormalizedCapture(t *testing.T) {
	const trafficID = "1780000000000-12"
	client := &fakeGetData{t: t, steps: []step{
		{kind: getdata.KindRefresh, cursor: "-1", response: refreshResponse(trafficID, true)},
	}}
	state := runningFixture(fixtureIncarnation, 600)
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{}, client, Limits{})
	result, err := reader.Read(context.Background(), trafficID)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if result.Capture.TrafficID != trafficID {
		t.Fatalf("trafficId = %s", result.Capture.TrafficID)
	}
	if result.Capture.URL == nil || *result.Capture.URL != "https://example.test/detail" {
		t.Fatalf("url = %v", result.Capture.URL)
	}
	if result.Capture.State != capture.StateComplete {
		t.Fatalf("state = %s", result.Capture.State)
	}
	assertCleanSource(t, result.Source)
	if !client.exhausted() {
		t.Fatalf("unused scripted steps: %d", len(client.steps)-client.index)
	}
}

// TestReadNotFound 覆盖 TRAFFIC_NOT_FOUND：不换成同 URL 的另一条记录。
func TestReadNotFound(t *testing.T) {
	const trafficID = "1780000000000-99"
	client := &fakeGetData{t: t, steps: []step{
		{kind: getdata.KindRefresh, response: refreshResponse(trafficID, false)},
	}}
	state := runningFixture(fixtureIncarnation, 600)
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{}, client, Limits{})
	_, err := reader.Read(context.Background(), trafficID)
	typed := requireCode(t, err, CodeTrafficNotFound)
	if typed.Details["trafficId"] != trafficID {
		t.Fatalf("details = %v", typed.Details)
	}
}

// TestReadValidatesIDBeforeAdmission 覆盖 usage 错误先于准入：非法 ID 不解析目标、不探测 Whistle。
func TestReadValidatesIDBeforeAdmission(t *testing.T) {
	targets := &fakeTargets{err: protocol.NewError(protocol.CategoryOperational,
		"SESSION_TARGET_REQUIRED", "No target", nil)}
	runtime := &fakeRuntime{}
	reader := newReader(t, targets, &fakeStates{}, runtime, &fakeGetData{t: t}, Limits{})
	_, err := reader.Read(context.Background(), "a,b")
	requireCode(t, err, protocol.CodeArgumentInvalid)
	if runtime.counted() != 0 {
		t.Fatalf("health probe ran before argument validation: %d", runtime.counted())
	}
}

// TestReadReportsSourceChange 覆盖读取期间源换代。
func TestReadReportsSourceChange(t *testing.T) {
	const trafficID = "1780000000000-12"
	client := &fakeGetData{t: t, steps: []step{
		{kind: getdata.KindRefresh, response: refreshResponse(trafficID, true)},
	}}
	state := runningFixture(fixtureIncarnation, 600)
	states := &fakeStates{state: state}
	// 第 1 次读取是准入，第 2 次读取是读完之后复核：此时 Session 已被重启。
	states.hook = func(read int, current session.State) session.State {
		if read == 2 {
			return runningFixture(fixtureNextEpoch, 600)
		}
		return current
	}
	reader := newReader(t, &fakeTargets{state: state}, states, &fakeRuntime{}, client, Limits{})
	_, err := reader.Read(context.Background(), trafficID)
	typed := requireCode(t, err, CodeSessionChanged)
	if typed.Details["sourceEpoch"] != fixtureIncarnation {
		t.Fatalf("details = %v", typed.Details)
	}
}

// TestReadReportsUnusableRecord 覆盖记录存在但不足以构成 capture。
func TestReadReportsUnusableRecord(t *testing.T) {
	const trafficID = "1780000000000-13"
	broken := record(trafficID, "https://example.test/broken", 1000)
	broken.StartTime = getdata.StringField("not-a-number")
	client := &fakeGetData{t: t, steps: []step{
		{kind: getdata.KindRefresh, response: &getdata.Response{
			Kind: getdata.KindRefresh, RefreshIDs: []string{trafficID},
			Records: map[string]getdata.Record{trafficID: broken},
		}},
	}}
	state := runningFixture(fixtureIncarnation, 600)
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{}, client, Limits{})
	_, err := reader.Read(context.Background(), trafficID)
	typed := requireCode(t, err, CodeSourceIncomplete)
	if typed.Details["path"] != "$.startTime" || typed.Details["reason"] != "record-unusable" {
		t.Fatalf("details = %v", typed.Details)
	}
}

// TestReadPropagatesGetDataFailure 覆盖适配器失败：不伪装成 not-found。
func TestReadPropagatesGetDataFailure(t *testing.T) {
	client := &fakeGetData{t: t, steps: []step{
		{kind: getdata.KindRefresh, err: context.DeadlineExceeded},
	}}
	state := runningFixture(fixtureIncarnation, 600)
	reader := newReader(t, &fakeTargets{state: state}, &fakeStates{state: state}, &fakeRuntime{}, client, Limits{})
	_, err := reader.Read(context.Background(), "1780000000000-14")
	requireCode(t, err, protocol.CodeInternal)
}
