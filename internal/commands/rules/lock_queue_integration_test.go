//go:build integration

package rules

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"w2x/internal/session"
	"w2x/internal/storage"
	"w2x/internal/storage/lock"
)

// 这组用例覆盖 CP5-LOCK：并发变更命令从“同时起步全部 SESSION_LOCKED”改为“排队依次完成”。
//
// 沙箱里 `requireProcessTable` 会跳过它们：跨进程闸门之外的 owner 证明与 stop/清理都需要真实
// birth identity，无法在禁止 /bin/ps 的环境里安全跑；协调者在宿主机上执行
// `go test -tags integration ./internal/commands/rules/`。

// rulesAddChildEnv 让测试二进制进入“执行一次 rules add”的子进程模式。
const rulesAddChildEnv = "W2X_RULES_ADD_CHILD"

// rulesAddQueueChild 是并发 rules add 的子进程入口，不是独立用例。
func TestRulesAddQueueChild(t *testing.T) {
	index := os.Getenv(rulesAddChildEnv)
	if index == "" {
		t.Skip("child process for TestIntegrationConcurrentRulesAddQueue")
	}
	results := os.Getenv("W2X_RULES_ADD_RESULTS")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	sessionID := os.Getenv(session.EnvSession)
	code, stdout, stderr := runIntegration(ctx, t, integrationSpec(t),
		func() string { return sessionID },
		"rules", "add", "r"+index, "example"+index+".test statusCode://418")
	record := map[string]any{"code": code, "stdout": stdout, "stderr": stderr}
	encoded, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("encode result: %v", err)
	}
	if err := os.WriteFile(filepath.Join(results, "result-"+index+".json"), encoded, 0o600); err != nil {
		t.Fatalf("write result: %v", err)
	}
	if code != 0 {
		t.Fatalf("rules add r%s exit=%d stderr=%s", index, code, stderr)
	}
}

// TestIntegrationConcurrentRulesAddQueue 在真实 Whistle 上并发执行 3 个 `rules add`。
//
// 断言依据：
//   - 每个 `rules add` 的成功形状（changed/revision/ruleCount）与“规则真的写进 canonical RuleSet”
//     已由 TestIntegrationRulesValuesLifecycle 在 Whistle 2.10.9 上闭环验证；这里只复用同一套
//     rules add + rules list 入口，不引入新的 Whistle 行为假设。
//   - `rules list` 返回的 name→value 必须与每次 add 的输入逐条一致：add 是整块写入，队列失效时会
//     出现 SESSION_LOCKED 或 revision 覆盖（最终少于并发数）。
//
// 并发数取 3 而不是 5：变更命令每次只能等一个 10 秒预算（用户决定，不因本用例调整），而排队让后到
// 者要等前面每一条完整完成。宿主机实测单条 `rules add` 0.1–1.2 s，load≈8 时 5 条并发 4 s 全部成
// 功；但 load≈25 时 5 条并发的最后一条等满 10 s 报 SESSION_LOCKED。3 条并发最坏只需等 2 个临界
// 区（约 2.4 s），对负载有足够余量，同时仍能证明“同时起步的竞争者排队依次成功而不是互相让位”
// 这一结论——闸门失效时它们会直接 SESSION_LOCKED 或少写规则。
func TestIntegrationConcurrentRulesAddQueue(t *testing.T) {
	requireProcessTable(t)
	integrationEnv(t)

	const writers = 3
	results := filepath.Join(t.TempDir(), "results")
	if err := os.Mkdir(results, 0o700); err != nil {
		t.Fatalf("mkdir results: %v", err)
	}
	name := fmt.Sprintf("it-lock-queue-%x", time.Now().UnixNano()&0xffffff)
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
	if sessionID == "" {
		t.Fatalf("session new data = %+v", createdData)
	}
	registerSessionCleanup(t, os.Getenv("HOME"), sessionID)

	commands := make([]*exec.Cmd, 0, writers)
	outputs := make([]*strings.Builder, 0, writers)
	for index := 0; index < writers; index++ {
		// 用父测试二进制自身启动子进程：每个子进程都是一次真实命令执行，拥有自己的 Locker 与
		// 自己的进程身份，闸门与锁竞争都是跨进程的。
		cmd := exec.Command(os.Args[0], "-test.run=^TestRulesAddQueueChild$", "-test.timeout=5m")
		cmd.Env = append(os.Environ(),
			rulesAddChildEnv+"="+strconv.Itoa(index),
			"W2X_RULES_ADD_RESULTS="+results,
			session.EnvSession+"="+sessionID,
		)
		output := &strings.Builder{}
		cmd.Stdout, cmd.Stderr = output, output
		if err := cmd.Start(); err != nil {
			t.Fatalf("start child %d: %v", index, err)
		}
		commands = append(commands, cmd)
		outputs = append(outputs, output)
	}
	for index, cmd := range commands {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("child %d failed: %v\n%s", index, err, outputs[index].String())
		}
	}

	for index := 0; index < writers; index++ {
		raw, err := os.ReadFile(filepath.Join(results, fmt.Sprintf("result-%d.json", index)))
		if err != nil {
			t.Fatalf("read result %d: %v", index, err)
		}
		var record struct {
			Code   int    `json:"code"`
			Stdout string `json:"stdout"`
			Stderr string `json:"stderr"`
		}
		if err := json.Unmarshal(raw, &record); err != nil {
			t.Fatalf("decode result %d: %v", index, err)
		}
		if record.Code != 0 {
			t.Fatalf("rules add r%d exit=%d stderr=%s stdout=%s", index, record.Code, record.Stderr, record.Stdout)
		}
		if result := decode(t, record.Stdout); !result.OK {
			t.Fatalf("rules add r%d envelope = %+v", index, result)
		}
	}

	listed := rulesList(t, ctx, spec, lookup)
	if len(listed) != writers {
		t.Fatalf("rules list = %v, want %d rules", listed, writers)
	}
	for index := 0; index < writers; index++ {
		name := "r" + strconv.Itoa(index)
		want := fmt.Sprintf("example%d.test statusCode://418", index)
		if got := listed[name]; got != want {
			t.Fatalf("rule %q = %q, want %q (rules %v)", name, got, want, listed)
		}
	}
}

// holdLockChildEnv 让测试二进制进入“持有 Session 锁”的子进程模式。
const holdLockChildEnv = "W2X_HOLD_SESSION_LOCK"

// TestHoldSessionLockChild 持有一把 Session 锁直到被要求退出，用于覆盖“等待方等满预算”。
//
// 它只用真实 lock 实现（含真实进程身份），不写 Session state：把 locks/<session>.lock 持在手上就
// 足以让后续变更命令排队。
func TestHoldSessionLockChild(t *testing.T) {
	sessionID := os.Getenv(holdLockChildEnv)
	if sessionID == "" {
		t.Skip("child process for TestIntegrationRulesAddWaitsForBudget")
	}
	holdFor, err := time.ParseDuration(os.Getenv("W2X_HOLD_DURATION"))
	if err != nil {
		t.Fatalf("parse hold duration: %v", err)
	}
	results := os.Getenv("W2X_HOLD_RESULTS")
	paths, err := storage.NewPaths(os.Getenv("HOME"))
	if err != nil {
		t.Fatalf("storage.NewPaths: %v", err)
	}
	locker, err := lock.New(lock.Options{Paths: paths, WaitBudget: lock.DefaultWaitBudget})
	if err != nil {
		t.Fatalf("lock.New: %v", err)
	}
	handle, err := locker.Acquire(storage.SessionLockResource(sessionID),
		lock.OperationSessionAttach, "10000000-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatalf("hold session lock: %v", err)
	}
	// ready 文件让父测试知道锁已经在手上，再启动等待方，避免把“还没拿到锁”测成“等满预算”。
	if err := os.WriteFile(filepath.Join(results, "held"), nil, 0o600); err != nil {
		t.Fatalf("write held marker: %v", err)
	}
	time.Sleep(holdFor)
	if release := locker.Release(handle); !release.Released {
		t.Fatalf("release = %+v", release)
	}
}

// TestIntegrationRulesAddWaitsForBudget 覆盖“锁被另一个进程占用超过预算 → 约 10 秒后 SESSION_LOCKED”。
//
// 断言依据：等待语义、默认 10 秒预算与 details.waitedMs 由 state-foundation.md §4 定义，锁层已由
// TestAcquireWaitBudgetExpires / TestDefaultWaitBudgetQueueTimeout 覆盖；这里验证命令层真的用上了
// 那个预算——`rules add` 必须等满默认预算才失败，而不是立即 busy。
func TestIntegrationRulesAddWaitsForBudget(t *testing.T) {
	requireProcessTable(t)
	integrationEnv(t)

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	sessionID := ""
	spec := integrationSpec(t)
	lookup := func() string { return sessionID }
	name := fmt.Sprintf("it-lock-budget-%x", time.Now().UnixNano()&0xffffff)
	created := must(t, ctx, spec, lookup, "session", "new", name, "--no-global-plugins", "--no-default-profile")
	var createdData sessionData
	if err := json.Unmarshal(created.Data, &createdData); err != nil {
		t.Fatalf("decode session new: %v", err)
	}
	sessionID = createdData.Session.Session.ID
	if sessionID == "" {
		t.Fatalf("session new data = %+v", createdData)
	}
	registerSessionCleanup(t, os.Getenv("HOME"), sessionID)

	results := filepath.Join(t.TempDir(), "hold")
	if err := os.Mkdir(results, 0o700); err != nil {
		t.Fatalf("mkdir hold dir: %v", err)
	}
	// 持有时间必须明显大于默认预算（10 s），否则持锁方会在等待方超时前释放，用例就测不到超时。
	holdFor := lock.DefaultWaitBudget + 6*time.Second
	holder := exec.Command(os.Args[0], "-test.run=^TestHoldSessionLockChild$", "-test.timeout=5m")
	holder.Env = append(os.Environ(),
		holdLockChildEnv+"="+sessionID,
		"W2X_HOLD_DURATION="+holdFor.String(),
		"W2X_HOLD_RESULTS="+results,
	)
	holderOutput := &strings.Builder{}
	holder.Stdout, holder.Stderr = holderOutput, holderOutput
	if err := holder.Start(); err != nil {
		t.Fatalf("start lock holder: %v", err)
	}
	holderDone := make(chan error, 1)
	go func() { holderDone <- holder.Wait() }()
	t.Cleanup(func() {
		select {
		case <-holderDone:
		default:
			_ = holder.Process.Kill()
			<-holderDone
		}
	})

	heldDeadline := time.Now().Add(2 * time.Minute)
	for {
		if _, err := os.Stat(filepath.Join(results, "held")); err == nil {
			break
		}
		if !time.Now().Before(heldDeadline) {
			t.Fatalf("lock holder never became ready:\n%s", holderOutput.String())
		}
		time.Sleep(10 * time.Millisecond)
	}

	started := time.Now()
	code, stdout, stderr := runIntegration(ctx, t, spec, lookup,
		"rules", "add", "blocked", "example.test statusCode://418")
	elapsed := time.Since(started)
	if code == 0 {
		t.Fatalf("rules add succeeded while another process held the lock: %s", stdout)
	}
	// 失败命令的 envelope 走 stderr（cli 的输出契约：失败时不往 stdout 写任何帧），stdout 必须为空。
	if stdout != "" {
		t.Fatalf("failed rules add wrote stdout: %q", stdout)
	}
	result := decode(t, stderr)
	if result.Error == nil || result.Error.Code != lock.CodeLocked {
		t.Fatalf("rules add error = %+v (stderr %s)", result.Error, stderr)
	}
	if result.OK {
		t.Fatalf("failed envelope must have ok=false: %+v", result)
	}
	waited, ok := result.Error.Details["waitedMs"].(float64)
	if !ok {
		t.Fatalf("waitedMs missing from %+v", result.Error.Details)
	}
	if waited < 9000 {
		t.Fatalf("waitedMs = %v, want about the 10s default budget", waited)
	}
	if elapsed < 9*time.Second {
		t.Fatalf("rules add returned after %v, want it to wait for the default budget", elapsed)
	}
	if reason := result.Error.Details["reasonCode"]; reason != "QUEUE_GATE_BUSY" {
		t.Fatalf("reasonCode = %v, want QUEUE_GATE_BUSY", reason)
	}
}
