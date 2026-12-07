package wait

import (
	"context"
	"time"

	"w2x/internal/traffic/observe"
)

// Run 驱动观察状态机直到结束，并把每个事件交给调用方回调。
//
// 循环形状见 docs/traffic-observe.md §7.1：
//
//	Plan → 等待（可取消）→ 发请求 → 填 Round → Apply → emit
//
// 约束：
//   - 每轮都调用 Apply，包括 Requests 为空、只推进时间的轮次：timeout 与 R30 正文重读窗口只在 Apply
//     里判定；
//   - 等待用可取消 timer，ctx 取消时立即退出并把取消作为唯一 failure 事件交给调用方（框架映射成
//     CLI_COMMAND_CANCELLED）；
//   - 传输失败在有界窗口内不向状态机报失败（Round.Err 留空，Apply 只推进时间），窗口外用一次
//     EnsureHealthy 决定报健康错误还是源故障码。
//
// 返回值：正常结束（summary 或 failure 事件已交付）为 nil；回调返回错误（例如输出已关闭）时原样返回
// 该错误并停止轮询。观察本身的失败通过 EventFailure 表达，不重复作为 error 返回。
func (o *Observation) Run(ctx context.Context, emit func(observe.Event) error) error {
	if emit == nil {
		return internalError("Traffic observation requires an event sink", nil)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for !o.state.Done() {
		plan := o.state.Plan(o.deps.Clock.Now())
		if plan.Done {
			break
		}
		if err := o.deps.Wait(ctx, plan.Wait); err != nil {
			return o.terminate(err, emit)
		}
		round, retryDelay := o.runRound(ctx, plan)
		if err := o.apply(round, emit); err != nil {
			return err
		}
		if retryDelay > 0 && !o.state.Done() {
			if err := o.deps.Wait(ctx, retryDelay); err != nil {
				return o.terminate(err, emit)
			}
		}
	}
	return nil
}

// terminate 用一次失败事件收尾（取消等不再有可读结果的情况）。
func (o *Observation) terminate(err error, emit func(observe.Event) error) error {
	if o.state.Done() {
		return nil
	}
	return o.apply(observe.Round{Err: err, Source: o.currentSource()}, emit)
}

// runRound 执行一轮读取并组装 Round。
//
// 顺序固定：先做 Session 故障检测（避免把 stop/kill 误报成“没有新请求”），再按 plan 发请求。返回的
// retryDelay 非零表示本轮是窗口内的传输失败，调用方应等待该时长后重试同一批请求。
func (o *Observation) runRound(ctx context.Context, plan observe.Plan) (observe.Round, time.Duration) {
	round := observe.Round{}
	if ctx.Err() != nil {
		round.Err = ctx.Err()
		round.Source = o.currentSource()
		return round, 0
	}
	if failure := o.checkSession(ctx, o.deps.Clock.Now()); failure != nil {
		round.Err = failure.err
		round.Source = o.currentSource()
		return round, 0
	}
	if len(plan.Requests) == 0 {
		// 只推进时间的轮次：仍要交回 source 与统计，Apply 负责判定 timeout 与正文重读窗口。
		round.Source = o.currentSource()
		return round, 0
	}
	results, stats, failure := o.execute(ctx, plan.Requests)
	o.readEnded = o.deps.Clock.Now()
	round.Stats = stats
	round.Source = o.currentSource()
	if failure == nil {
		o.transportSince = time.Time{}
		round.Results = results
		return round, 0
	}
	if failure.cancelled || !failure.transport {
		round.Err = failure.err
		return round, 0
	}
	return o.transportRound(ctx, failure, round)
}

// transportRound 处理窗口内的传输失败与窗口外的一次健康探测。
//
// 窗口内：不重复向状态机报失败（它会把网络抖动当成观察失败），只返回重试等待；窗口外：做一次完整
// 健康探测，按它的结论报具体错误码——实例已经不健康就报它的稳定码，健康却仍读不到就报 get-data 的
// 源故障码。
func (o *Observation) transportRound(ctx context.Context, failure *readFailure, round observe.Round) (observe.Round, time.Duration) {
	now := o.deps.Clock.Now()
	if o.transportSince.IsZero() {
		o.transportSince = now
	}
	if now.Sub(o.transportSince) < o.deps.Limits.TransportRetryWindow {
		return round, o.deps.Limits.TransportRetryInterval
	}
	if healthErr := o.deps.Runtime.EnsureHealthy(ctx, o.run.SessionID); healthErr != nil {
		round.Err = healthErr
		return round, 0
	}
	round.Err = failure.err
	return round, 0
}

// apply 调用状态机并把事件按顺序交给回调，同时更新计数快照。
func (o *Observation) apply(round observe.Round, emit func(observe.Event) error) error {
	started := o.deps.Clock.Now()
	events := o.state.Apply(round, o.deps.Clock.Now())
	eval := o.deps.Clock.Now().Sub(started)
	o.finishRound(eval, round.Source)
	for _, event := range events {
		if err := emit(event); err != nil {
			return err
		}
	}
	return nil
}
