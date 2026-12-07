package filter

import (
	"context"
	"testing"
	"time"

	"w2x/internal/protocol"
)

// 本文件固定「单次求值总预算只计求值时间」的语义（traffic-filter.md §4）：
// 预算由调用方交给过滤器，按谓词累计，跨记录持续，与记录之间的 I/O 无关。

// steppingClock 是确定性的单调时钟：每读一次就前进固定步长。
//
// 用可控时钟而不是 sleep，测试能精确断言「累计求值时间」的语义，也不必真的等到预算耗尽。
type steppingClock struct {
	now  time.Time
	step time.Duration
}

// newSteppingClock 构造从固定时刻起步的时钟。
func newSteppingClock(step time.Duration) *steppingClock {
	return &steppingClock{now: time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC), step: step}
}

// Now 前进一个步长并返回当前时刻。
func (c *steppingClock) Now() time.Time {
	c.now = c.now.Add(c.step)
	return c.now
}

// budgetWithClock 用注入时钟构造预算；limit 与生产同一条路径（EvaluationBudget）。
func budgetWithClock(limit, step time.Duration) *EvaluationBudget {
	return &EvaluationBudget{limit: limit, now: newSteppingClock(step).Now}
}

// TestEvaluateBudgetAccumulatesAcrossPredicates 校验预算是按谓词累计的求值时间。
//
// 每次谓词求值读两次时钟（开始与计量结束），步长 4ms、预算 10ms：前三个谓词累计 12ms，
// 第四个谓词必须在开始匹配之前被拒，证明截止检查仍在字段之间。
func TestEvaluateBudgetAccumulatesAcrossPredicates(t *testing.T) {
	compiled, err := Compile("m:post && s:201 && d:.test && reqB:request", Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	budget := budgetWithClock(10*time.Millisecond, 4*time.Millisecond)
	_, err = compiled.EvaluateWithBudget(context.Background(), completeCapture(), budget)
	stable := requireCode(t, err, CodeEvaluationTimeout)
	if stable.Category != protocol.CategoryOperational || stable.Category.ExitCode() != protocol.ExitFailure {
		t.Fatalf("category/exit = %q/%d, want operational/1", stable.Category, stable.Category.ExitCode())
	}
	if budget.Spent() != 12*time.Millisecond {
		t.Fatalf("spent = %v, want three charged predicates", budget.Spent())
	}
}

// TestEvaluateBudgetAccumulatesAcrossRecords 校验累计量跨多次求值持续。
//
// 同一份预算用于整个扫描：每条记录各花 4ms，第三条之后累计 12ms，第四条必须在求值前被拒。
// 若预算被当作「单条记录预算」重置，这里会静默成功。
func TestEvaluateBudgetAccumulatesAcrossRecords(t *testing.T) {
	compiled, err := Compile("m:post", Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	budget := budgetWithClock(10*time.Millisecond, 4*time.Millisecond)
	for index := 0; index < 3; index++ {
		evaluation, evalErr := compiled.EvaluateWithBudget(context.Background(), completeCapture(), budget)
		if evalErr != nil {
			t.Fatalf("record %d: %v", index, evalErr)
		}
		if evaluation.Value != TruthTrue {
			t.Fatalf("record %d value = %v", index, evaluation.Value)
		}
	}
	_, err = compiled.EvaluateWithBudget(context.Background(), completeCapture(), budget)
	requireCode(t, err, CodeEvaluationTimeout)
}

// TestEvaluateWithBudgetNilMeansNoBudget 校验 nil 预算等价于只看 context：不引入隐式默认预算。
func TestEvaluateWithBudgetNilMeansNoBudget(t *testing.T) {
	compiled, err := Compile("m:post", Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	evaluation, err := compiled.EvaluateWithBudget(context.Background(), completeCapture(), nil)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if evaluation.Value != TruthTrue {
		t.Fatalf("value = %v", evaluation.Value)
	}
}

// TestNewEvaluationBudgetUsesRealClock 用生产构造函数（不注入时钟）走到求值的第一次计时。
//
// 默认时钟只补在内部副本上、生产拿到 nil 计时器的漏装配在本项目出现过，所以这里断言构造函数
// 自己接上了时钟，并且真时钟下正常求值、确实累计了非负的耗时。
func TestNewEvaluationBudgetUsesRealClock(t *testing.T) {
	budget := NewEvaluationBudget(5 * time.Second)
	if budget == nil || budget.now == nil {
		t.Fatalf("budget = %+v, want a real clock", budget)
	}
	compiled, err := Compile("m:post", Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	evaluation, err := compiled.EvaluateWithBudget(context.Background(), completeCapture(), budget)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if evaluation.Value != TruthTrue {
		t.Fatalf("value = %v", evaluation.Value)
	}
	if budget.Spent() < 0 || budget.Spent() >= budget.limit {
		t.Fatalf("spent = %v, want a charged but unexhausted budget", budget.Spent())
	}
}

// TestEvaluateBudgetNonPositiveLimitExpiresImmediately 校验非正预算等于立即超时。
//
// 命令层已经保证预算为正；过滤器不把非正值解释成「无限制」，否则少传一个值就会让预算静默失效。
func TestEvaluateBudgetNonPositiveLimitExpiresImmediately(t *testing.T) {
	compiled, err := Compile("m:post", Options{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	budget := NewEvaluationBudget(0)
	_, err = compiled.EvaluateWithBudget(context.Background(), completeCapture(), budget)
	requireCode(t, err, CodeEvaluationTimeout)
}
