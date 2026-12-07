//go:build integration

package rules

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"

	"w2x/internal/app/configdeps"
	"w2x/internal/cli"
	recordcmd "w2x/internal/commands/record"
	"w2x/internal/config/definition"
	"w2x/internal/config/materialize"
	configstore "w2x/internal/config/store"
	"w2x/internal/process"
	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/session/lifecycle"
	"w2x/internal/session/provision"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
	"w2x/internal/whistle/control"
	"w2x/internal/whistle/proc"
)

// 本文件在真实 Whistle 2.10.9 上验证 Round 生命周期。
//
// 它复用同包的 integration harness（同一份生产装配、临时 HOME/WHISTLE_PATH 与 curl 代理请求），因此
// 与定义命令的集成用例看到完全相同的命令树与隔离边界。

// roundData 是 `record start` 的 data 投影。
type roundData struct {
	Ready bool `json:"ready"`
	Round struct {
		ID                       string  `json:"id"`
		Sequence                 int     `json:"sequence"`
		Status                   string  `json:"status"`
		StoppedAt                *string `json:"stoppedAt"`
		StartRecordRulesRevision int     `json:"startRecordRulesRevision"`
		FinalRecordRulesRevision *int    `json:"finalRecordRulesRevision"`
		Termination              *struct {
			Cause string `json:"cause"`
		} `json:"termination"`
		Cleanup *struct {
			RecordRules string `json:"recordRules"`
		} `json:"cleanup"`
	} `json:"round"`
}

// managedLists 读取一次 Whistle managed list。
func managedLists(t *testing.T, ctx context.Context, port int) control.ManagedLists {
	t.Helper()
	client, err := control.New(port)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	lists, failure := client.ReadManagedLists(ctx)
	if failure != nil {
		t.Fatalf("ReadManagedLists: %v (%s)", failure, failure.Reason)
	}
	return lists
}

// TestIntegrationRecordRoundLifecycle 覆盖局部规则优先、Round 期间的局部修改、reset、Session scope
// 锁定、normal stop 与两轮历史。
func TestIntegrationRecordRoundLifecycle(t *testing.T) {
	requireProcessTable(t)
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is required for the proxy round trip")
	}
	home, _ := integrationEnv(t)
	backend := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		_, _ = response.Write([]byte("w2x-round-ok"))
	}))
	t.Cleanup(backend.Close)

	name := fmt.Sprintf("it-round-%x", time.Now().UnixNano()&0xffffff)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	sessionID := ""
	spec := integrationSpec(t)
	lookup := func() string { return sessionID }

	created := must(t, ctx, spec, lookup, "session", "new", name, "--no-global-plugins", "--no-default-profile")
	var createdData sessionData
	if err := json.Unmarshal(created.Data, &createdData); err != nil {
		t.Fatalf("decode session new: %v", err)
	}
	sessionID = createdData.Session.Session.ID
	registerSessionCleanup(t, home, sessionID)
	port := createdData.Session.Durable.CurrentRun.Port

	// Session 基线：所有请求 418。
	must(t, ctx, spec, lookup, "rules", "add", "session-baseline", "* statusCode://418")
	must(t, ctx, spec, lookup, "record", "create", "login")
	must(t, ctx, spec, lookup, "rules", "add", "local", "* statusCode://202", "--record", "login")
	if got := proxyStatus(t, port, backend.URL); got != 418 {
		t.Fatalf("idle Record must not affect traffic: %d", got)
	}

	// 1. record start：局部规则优先，Record list 排在 Session list 之前并 selected。
	started := must(t, ctx, spec, lookup, "record", "start", "login")
	var first roundData
	if err := json.Unmarshal(started.Data, &first); err != nil {
		t.Fatalf("decode start: %v", err)
	}
	if !first.Ready || first.Round.Status != "active" || first.Round.Sequence != 1 ||
		first.Round.StartRecordRulesRevision != 1 {
		t.Fatalf("start data = %+v", first)
	}
	if got := proxyStatus(t, port, backend.URL); got != 202 {
		t.Fatalf("proxied status after start = %d", got)
	}
	lists := managedLists(t, ctx, port)
	recordList := lists.List(control.ManagedRecordActiveListName)
	if !recordList.Present || !recordList.Selected || recordList.Value == "" {
		t.Fatalf("record list = %+v", recordList)
	}
	if lists.Index(control.ManagedRecordActiveListName) > lists.Index(control.ManagedSessionListName) {
		t.Fatalf("record list must precede the session list: %v", lists.Order)
	}

	// 2. Round 进行中修改 Record 规则：立即生效；reset 回到起始 revision。
	updated := must(t, ctx, spec, lookup, "rules", "update", "local", "* statusCode://203", "--record", "login")
	var updatedData rulesMutation
	if err := json.Unmarshal(updated.Data, &updatedData); err != nil {
		t.Fatalf("decode update: %v", err)
	}
	if !updatedData.Changed || updatedData.Scope != "record" || updatedData.Revision != 2 {
		t.Fatalf("active Record update = %+v", updatedData)
	}
	if got := proxyStatus(t, port, backend.URL); got != 203 {
		t.Fatalf("proxied status after active update = %d", got)
	}
	reset := must(t, ctx, spec, lookup, "rules", "reset", "--record", "login")
	var resetData rulesMutation
	if err := json.Unmarshal(reset.Data, &resetData); err != nil {
		t.Fatalf("decode reset: %v", err)
	}
	if !resetData.Changed || resetData.Operation != "reset" || resetData.Revision != 3 {
		t.Fatalf("reset data = %+v", resetData)
	}
	if got := proxyStatus(t, port, backend.URL); got != 202 {
		t.Fatalf("proxied status after reset = %d", got)
	}

	// canonical 已是起始内容，外部改写仍必须报 drift，不能返回 changed:false 的假成功。
	client, err := control.New(port)
	if err != nil {
		t.Fatal(err)
	}
	original := managedLists(t, ctx, port).List(control.ManagedRecordActiveListName).Value
	if _, failure := client.WriteManagedList(ctx, control.ManagedRecordActiveListName, "* statusCode://503", true); failure != nil {
		t.Fatal(failure)
	}
	if got := proxyStatus(t, port, backend.URL); got != 503 {
		t.Fatalf("drift fixture status=%d", got)
	}
	code, _, stderr := runIntegration(ctx, t, spec, lookup, "rules", "reset", "--record", "login")
	if failure := decode(t, stderr).Error; code != 1 || failure == nil || failure.Code != "MANAGED_RULES_DIRTY" {
		t.Fatalf("reset drift exit=%d stderr=%s", code, stderr)
	}
	shown := must(t, ctx, spec, lookup, "rules", "show", "local", "--record", "login")
	var unchanged rulesMutation
	if err := json.Unmarshal(shown.Data, &unchanged); err != nil {
		t.Fatal(err)
	}
	if unchanged.Revision != 3 {
		t.Fatalf("drift advanced revision=%d", unchanged.Revision)
	}
	if got := proxyStatus(t, port, backend.URL); got != 503 {
		t.Fatalf("reset overwrote drift=%d", got)
	}
	// fixture 恢复原正文，后续生命周期仍使用同一 Round。
	if _, failure := client.WriteManagedList(ctx, control.ManagedRecordActiveListName, original, true); failure != nil {
		t.Fatal(failure)
	}

	// 3. Round 期间 Session scope 与 rebuild 都被拒绝。
	lockedCode, _, lockedStderr := runIntegration(ctx, t, spec, lookup,
		"rules", "add", "session-extra", "* statusCode://500")
	if lockedCode != 1 {
		t.Fatalf("Session scope mutation exit=%d stderr=%s", lockedCode, lockedStderr)
	}
	if errCode := decode(t, lockedStderr).Error; errCode == nil || errCode.Code != "SESSION_RULES_LOCKED" {
		t.Fatalf("Session scope error = %+v", errCode)
	}
	busyCode, _, busyStderr := runIntegration(ctx, t, spec, lookup, "rules", "rebuild")
	if busyCode != 1 {
		t.Fatalf("rebuild exit=%d stderr=%s", busyCode, busyStderr)
	}
	if errCode := decode(t, busyStderr).Error; errCode == nil || errCode.Code != "SESSION_BUSY" {
		t.Fatalf("rebuild error = %+v", errCode)
	}

	// 4. record stop：回到 Session 规则，Record list 清空并 unselect。
	stopped := must(t, ctx, spec, lookup, "record", "stop", "login")
	var stoppedData roundData
	if err := json.Unmarshal(stopped.Data, &stoppedData); err != nil {
		t.Fatalf("decode stop: %v", err)
	}
	if stoppedData.Round.Status != "stopped" || stoppedData.Round.Termination == nil ||
		stoppedData.Round.Termination.Cause != "stop" || stoppedData.Round.Cleanup == nil ||
		stoppedData.Round.Cleanup.RecordRules != "verified" || stoppedData.Round.StoppedAt == nil {
		t.Fatalf("stop data = %+v", stoppedData.Round)
	}
	if got := proxyStatus(t, port, backend.URL); got != 418 {
		t.Fatalf("proxied status after stop = %d", got)
	}
	lists = managedLists(t, ctx, port)
	recordList = lists.List(control.ManagedRecordActiveListName)
	if recordList.Value != "" || recordList.Selected {
		t.Fatalf("record list after stop = %+v", recordList)
	}

	// 5. 第二轮：sequence 递增，rounds 按 sequence 降序返回终态。
	second := must(t, ctx, spec, lookup, "record", "start", "login")
	var secondData roundData
	if err := json.Unmarshal(second.Data, &secondData); err != nil {
		t.Fatalf("decode second start: %v", err)
	}
	if secondData.Round.Sequence != 2 || secondData.Round.ID == first.Round.ID {
		t.Fatalf("second round = %+v", secondData.Round)
	}
	must(t, ctx, spec, lookup, "record", "stop", "login")
	rounds := must(t, ctx, spec, lookup, "record", "rounds", "login")
	var items []struct {
		ItemType string `json:"itemType"`
		Round    struct {
			ID          string  `json:"id"`
			Sequence    int     `json:"sequence"`
			Status      string  `json:"status"`
			StoppedAt   *string `json:"stoppedAt"`
			Termination *struct {
				Cause string `json:"cause"`
			} `json:"termination"`
		} `json:"round"`
	}
	if err := json.Unmarshal(rounds.Data, &items); err != nil {
		t.Fatalf("decode rounds: %v", err)
	}
	if len(items) != 2 || items[0].Round.Sequence != 2 || items[1].Round.Sequence != 1 ||
		items[0].ItemType != "round" || items[0].Round.ID != secondData.Round.ID ||
		items[1].Round.ID != first.Round.ID || items[0].Round.Status != "stopped" ||
		items[0].Round.StoppedAt == nil || items[1].Round.Termination == nil ||
		items[1].Round.Termination.Cause != "stop" {
		t.Fatalf("rounds = %+v", items)
	}
}

// fenceOnlyMaterializer 让第一次 BeginRecordRound 只发布 Record HEAD 的 pending fence 就报告读回超时。
//
// 它复现“HEAD 已 durable 指向本轮、Whistle 列表还没写”的崩溃窗口：这是生产代码里真实可能的失败
// （`rules/add` 的 ack 或 read-back 超时）。生产代码没有测试开关，因此集成用例只在装配层替换物化器；
// 真实 store、锁、control 客户端与 Whistle 实例都不变。
type fenceOnlyMaterializer struct {
	definition.Materializer
	store  *configstore.Store
	failed bool
}

// BeginRecordRound 见 definition.Materializer。
func (f *fenceOnlyMaterializer) BeginRecordRound(
	ctx context.Context,
	input materialize.RecordInput,
	roundID string,
) error {
	if f.failed {
		return f.Materializer.BeginRecordRound(ctx, input, roundID)
	}
	f.failed = true
	record, err := f.store.ReadRecordCurrent(input.SessionID, input.RecordName)
	if err != nil {
		return err
	}
	if record == nil {
		return protocol.NewError(protocol.CategoryOperational, configstore.CodeRecordNotFound,
			"Record was not found", protocol.Object{"recordName": input.RecordName})
	}
	head := record.Head
	head.ActiveRound = &configstore.RecordActiveRound{RoundID: roundID}
	if err := f.store.PublishRecordHead(input.SessionID, input.RecordName, head, input.Lock); err != nil {
		return err
	}
	return protocol.NewError(protocol.CategoryOperational, "RULE_EFFECT_UNKNOWN",
		"Managed Rules effect could not be verified by read-back",
		protocol.Object{"sessionId": input.SessionID, "reasonCode": "READ_BACK_TIMEOUT"})
}

// roundFailingSpec 在真实装配上把 record 命令组的物化器换成 fenceOnlyMaterializer。
func roundFailingSpec(t *testing.T) cli.Spec {
	t.Helper()
	deps, err := configdeps.New(context.Background(), os.Getenv("HOME"), os.LookupEnv)
	if err != nil {
		t.Fatalf("configdeps.New: %v", err)
	}
	deps.Materializer = &fenceOnlyMaterializer{Materializer: deps.Materializer, store: deps.Store}
	useCase, err := definition.New(deps)
	if err != nil {
		t.Fatalf("definition.New: %v", err)
	}
	return integrationSpecWith(t, recordcmd.Deps{
		Resolve: func(context.Context) (recordcmd.Runner, error) { return useCase, nil },
	})
}

// TestIntegrationRecordStartResumesAfterHeadFence 覆盖“BEGIN 发布 HEAD fence 之后失败”的重试收敛。
//
// 第一次 start 在发布 Record Rule HEAD 的 fence 之后报 RULE_EFFECT_UNKNOWN：此时指针是 registering、
// HEAD 已指向本轮、Record list 还没写。重试必须走 resume 分支收敛到 active，并且两份 managed list
// 同时 selected、Record list 排在 Session list 之前（R21）。
func TestIntegrationRecordStartResumesAfterHeadFence(t *testing.T) {
	requireProcessTable(t)
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is required for the proxy round trip")
	}
	home, _ := integrationEnv(t)
	backend := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		_, _ = response.Write([]byte("w2x-round-resume"))
	}))
	t.Cleanup(backend.Close)

	name := fmt.Sprintf("it-resume-%x", time.Now().UnixNano()&0xffffff)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	sessionID := ""
	lookup := func() string { return sessionID }
	production := integrationSpec(t)

	created := must(t, ctx, production, lookup, "session", "new", name, "--no-global-plugins", "--no-default-profile")
	var createdData sessionData
	if err := json.Unmarshal(created.Data, &createdData); err != nil {
		t.Fatalf("decode session new: %v", err)
	}
	sessionID = createdData.Session.Session.ID
	registerSessionCleanup(t, home, sessionID)
	port := createdData.Session.Durable.CurrentRun.Port

	must(t, ctx, production, lookup, "rules", "add", "session-baseline", "* statusCode://418")
	must(t, ctx, production, lookup, "record", "create", "login")
	must(t, ctx, production, lookup, "rules", "add", "local", "* statusCode://202", "--record", "login")

	// 第一次 start：HEAD fence 已发布，读回超时。
	failing := roundFailingSpec(t)
	code, _, stderr := runIntegration(ctx, t, failing, lookup, "record", "start", "login")
	if code != 1 {
		t.Fatalf("interrupted start exit=%d stderr=%s", code, stderr)
	}
	envelope := decode(t, stderr)
	if envelope.Error == nil || envelope.Error.Code != "RULE_EFFECT_UNKNOWN" {
		t.Fatalf("interrupted start error = %+v", envelope.Error)
	}
	// 中断的现场：Record list 还没写，Round 仍未 active。
	lists := managedLists(t, ctx, port)
	if recordList := lists.List(control.ManagedRecordActiveListName); recordList.Selected || recordList.Value != "" {
		t.Fatalf("record list after interrupted start = %+v", recordList)
	}

	// 重试：resume 同一 roundId 并收敛到 active。
	resumed := must(t, ctx, failing, lookup, "record", "start", "login")
	var resumedData roundData
	if err := json.Unmarshal(resumed.Data, &resumedData); err != nil {
		t.Fatalf("decode resumed start: %v", err)
	}
	if !resumedData.Ready || resumedData.Round.Status != "active" || resumedData.Round.Sequence != 1 {
		t.Fatalf("resumed start = %+v", resumedData)
	}
	if got := proxyStatus(t, port, backend.URL); got != 202 {
		t.Fatalf("proxied status after resume = %d", got)
	}
	// R21：两份 list 必须同时 selected，且 Record list 在 Session list 之前。
	lists = managedLists(t, ctx, port)
	recordList := lists.List(control.ManagedRecordActiveListName)
	sessionList := lists.List(control.ManagedSessionListName)
	if !recordList.Present || !recordList.Selected || recordList.Value == "" {
		t.Fatalf("record list after resume = %+v", recordList)
	}
	if !sessionList.Present || !sessionList.Selected || sessionList.Value == "" {
		t.Fatalf("session list after resume = %+v", sessionList)
	}
	if lists.Index(control.ManagedRecordActiveListName) > lists.Index(control.ManagedSessionListName) {
		t.Fatalf("record list must precede the session list: %v", lists.Order)
	}

	// 用生产装配收尾，确认收敛后的 Round 能被正常停止。
	must(t, ctx, production, lookup, "record", "stop", "login")
	if got := proxyStatus(t, port, backend.URL); got != 418 {
		t.Fatalf("proxied status after stop = %d", got)
	}
}

// TestIntegrationRecordRoundOfflineAbort 覆盖 Whistle 消失后的离线收敛与 session start 清理。
func TestIntegrationRecordRoundOfflineAbort(t *testing.T) {
	requireProcessTable(t)
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is required for the proxy round trip")
	}
	home, _ := integrationEnv(t)
	backend := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		_, _ = response.Write([]byte("w2x-round-offline"))
	}))
	t.Cleanup(backend.Close)

	name := fmt.Sprintf("it-abort-%x", time.Now().UnixNano()&0xffffff)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	sessionID := ""
	spec := integrationSpec(t)
	lookup := func() string { return sessionID }

	created := must(t, ctx, spec, lookup, "session", "new", name, "--no-global-plugins", "--no-default-profile")
	var createdData sessionData
	if err := json.Unmarshal(created.Data, &createdData); err != nil {
		t.Fatalf("decode session new: %v", err)
	}
	sessionID = createdData.Session.Session.ID
	registerSessionCleanup(t, home, sessionID)
	port := createdData.Session.Durable.CurrentRun.Port

	must(t, ctx, spec, lookup, "rules", "add", "session-baseline", "* statusCode://418")
	must(t, ctx, spec, lookup, "record", "create", "login")
	must(t, ctx, spec, lookup, "rules", "add", "local", "* statusCode://202", "--record", "login")
	must(t, ctx, spec, lookup, "record", "start", "login")
	if got := proxyStatus(t, port, backend.URL); got != 202 {
		t.Fatalf("proxied status after start = %d", got)
	}

	// 用本测试自己记录的精确 PID 停止 Whistle（proc 的 stop 路径，不做任何模式匹配）。
	stopOwnedWhistle(t, home, sessionID)

	// record stop 无法证明健康：返回错误并提示 record abort。
	stopCode, _, stopStderr := runIntegration(ctx, t, spec, lookup, "record", "stop", "login")
	if stopCode != 1 {
		t.Fatalf("offline stop exit=%d stderr=%s", stopCode, stopStderr)
	}
	envelope := decode(t, stopStderr)
	if envelope.Error == nil || envelope.Error.Details["recordName"] != "login" {
		t.Fatalf("offline stop error = %+v", envelope.Error)
	}
	if len(envelope.Hints) == 0 {
		t.Fatalf("offline stop must hint at record abort: %+v", envelope)
	}
	abortHint := false
	for _, hint := range envelope.Hints {
		if hint.Command != nil && len(hint.Command.Argv) == 4 &&
			hint.Command.Argv[1] == "record" && hint.Command.Argv[2] == "abort" {
			abortHint = true
		}
	}
	if !abortHint {
		t.Fatalf("offline stop hints = %+v", envelope.Hints)
	}

	// record abort 离线收敛：cleanup 推迟到下一次 start。
	aborted := must(t, ctx, spec, lookup, "record", "abort", "login")
	var abortedData roundData
	if err := json.Unmarshal(aborted.Data, &abortedData); err != nil {
		t.Fatalf("decode abort: %v", err)
	}
	if abortedData.Round.Status != "aborted" || abortedData.Round.Termination == nil ||
		abortedData.Round.Termination.Cause != "user-abort" || abortedData.Round.Cleanup == nil ||
		abortedData.Round.Cleanup.RecordRules != "deferred-to-next-start" {
		t.Fatalf("abort data = %+v", abortedData.Round)
	}

	// 实例已消失：先 stop（走 process-missing 路径），再 start 清理残留 Record list。
	must(t, ctx, spec, lookup, "session", "stop")
	restarted := must(t, ctx, spec, lookup, "session", "start")
	var restartedData sessionData
	if err := json.Unmarshal(restarted.Data, &restartedData); err != nil {
		t.Fatalf("decode start: %v", err)
	}
	newPort := restartedData.Session.Durable.CurrentRun.Port
	lists := managedLists(t, ctx, newPort)
	recordList := lists.List(control.ManagedRecordActiveListName)
	if recordList.Value != "" || recordList.Selected {
		t.Fatalf("leftover Record list survived session start: %+v", recordList)
	}
	if got := proxyStatus(t, newPort, backend.URL); got != 418 {
		t.Fatalf("proxied status after recovery = %d", got)
	}
}

// TestIntegrationKillWithActiveRound 覆盖 kill 对 open Round 的可见结论。
//
// 终态账本的字段（aborted/session-kill/discarded-with-session）由
// internal/session/kill 的真实 store 用例覆盖：kill 成功后配置子树会连同账本一起删除，集成层能观察
// 到的是回执里的 abortedRounds 与 warning。
func TestIntegrationKillWithActiveRound(t *testing.T) {
	requireProcessTable(t)
	home, _ := integrationEnv(t)
	name := fmt.Sprintf("it-kill-%x", time.Now().UnixNano()&0xffffff)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	sessionID := ""
	spec := integrationSpec(t)
	lookup := func() string { return sessionID }

	created := must(t, ctx, spec, lookup, "session", "new", name, "--no-global-plugins", "--no-default-profile")
	var createdData sessionData
	if err := json.Unmarshal(created.Data, &createdData); err != nil {
		t.Fatalf("decode session new: %v", err)
	}
	sessionID = createdData.Session.Session.ID
	registerSessionCleanup(t, home, sessionID)
	must(t, ctx, spec, lookup, "record", "create", "login")
	started := must(t, ctx, spec, lookup, "record", "start", "login")
	var startedData roundData
	if err := json.Unmarshal(started.Data, &startedData); err != nil {
		t.Fatalf("decode start: %v", err)
	}
	killed := must(t, ctx, spec, lookup, "session", "kill", sessionID, "--force")
	var killData struct {
		AbortedRounds []string `json:"abortedRounds"`
	}
	if err := json.Unmarshal(killed.Data, &killData); err != nil {
		t.Fatalf("decode kill: %v", err)
	}
	if len(killData.AbortedRounds) != 1 || killData.AbortedRounds[0] != startedData.Round.ID {
		t.Fatalf("abortedRounds = %v, want [%s]", killData.AbortedRounds, startedData.Round.ID)
	}
	warned := false
	for _, warning := range killed.Warnings {
		if warning.Code == "SESSION_ACTIVE_ROUND_ABORTED" {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("warnings = %+v", killed.Warnings)
	}
}

// stopOwnedWhistle 用 durable state 重建计划并停止本测试自己的 Whistle 进程。
//
// 它只操作该 Session 记录的精确 PID（proc 的所有权证明 + 精确 signal），不做任何命令行模式匹配，
// 也不触碰用户自己的 Whistle 或其它 Session。
func stopOwnedWhistle(t *testing.T, home, sessionID string) {
	t.Helper()
	paths, err := storage.NewPaths(home)
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	locker, err := lock.New(lock.Options{Paths: paths})
	if err != nil {
		t.Fatalf("lock.New: %v", err)
	}
	repository, err := session.NewRepository(session.RepositoryOptions{Paths: paths, Locks: locker})
	if err != nil {
		t.Fatalf("NewRepository: %v", err)
	}
	state, err := repository.ReadState(sessionID)
	if err != nil || state == nil {
		t.Fatalf("ReadState = %+v, %v", state, err)
	}
	running, ok := state.(*session.RunningState)
	if !ok {
		t.Fatalf("state = %T, want running", state)
	}
	adapter := proc.New(proc.Options{})
	provisionDeps, err := provision.New(provision.Deps{
		Paths:    paths,
		Process:  lifecycle.ProcAdapter{Adapter: adapter},
		Identity: process.New(process.Options{}),
		Clock:    session.SystemClock{},
	})
	if err != nil {
		t.Fatalf("provision.New: %v", err)
	}
	plan, err := provisionDeps.PlanFromRun(running.ID, running.LaunchIntent, running.CurrentRun)
	if err != nil {
		t.Fatalf("PlanFromRun: %v", err)
	}
	client, err := control.New(running.CurrentRun.Proxy.Port)
	if err != nil {
		t.Fatalf("control.New: %v", err)
	}
	stopCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	result, err := adapter.Stop(stopCtx, plan, client)
	if err != nil || !result.Complete {
		t.Fatalf("stop owned Whistle: err=%v result=%+v", err, result)
	}
}
