package wait

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"time"

	"w2x/internal/protocol"
	"w2x/internal/session"
	"w2x/internal/whistle/getdata"
)

// checkSession 做一次 R29 的 Session 故障检测。
//
// 两部分：
//   - 每轮：先 stat state 文件（变了才重读），判断 Session 是否还 running、incarnation 是否变；
//   - 每 5 s：核对控制端口上的身份 nonce（复用 stop/ProvenGone 的比较语义）。
//
// 返回 nil 表示当前仍可继续观察。状态文件消失/停止/换代是稳定失败；身份读取本身失败属于“这一轮没读
// 到”，按传输失败走有界重试窗口。
func (o *Observation) checkSession(ctx context.Context, now time.Time) *readFailure {
	if err := o.checkState(); err != nil {
		return failureOf(err)
	}
	if now.Sub(o.lastIdentityCheck) >= o.deps.Limits.IdentityCheckInterval {
		o.lastIdentityCheck = now
		return o.checkIdentity(ctx)
	}
	return nil
}

// checkState 比对 state 文件并核对运行实例。
//
// 先 stat 再决定是否重读：观察每 500 ms 一轮，完整反序列化 state 只为发现“什么都没变”不划算。
// state 文件是原子替换写入的，mtime+size 变化足以作为“需要重读”的信号。
func (o *Observation) checkState() error {
	path, err := o.deps.States.StatePath(o.run.SessionID)
	if err != nil {
		return err
	}
	info, statErr := os.Stat(path)
	if statErr != nil {
		if errors.Is(statErr, fs.ErrNotExist) {
			return o.missingState()
		}
		return stateIOError(statErr)
	}
	if o.stateCache.loaded &&
		info.ModTime().Equal(o.stateCache.modTime) && info.Size() == o.stateCache.size {
		return nil
	}
	state, readErr := o.deps.States.ReadState(o.run.SessionID)
	if readErr != nil {
		return readErr
	}
	if state == nil {
		return o.missingState()
	}
	o.stateCache = stateCache{modTime: info.ModTime(), size: info.Size(), loaded: true}
	return o.assertSameRun(state)
}

// assertSameRun 核对 state 仍是准备时那一个 running 实例。
//
// 只比 incarnation 不比 revision：revision 会因无关写入（Round 指针、attachment）递增，把它当换代
// 会让正常观察随机失败。
func (o *Observation) assertSameRun(state session.State) error {
	running, ok := state.(*session.RunningState)
	if !ok {
		return sessionNotRunningError(o.run.SessionID, state.Lifecycle())
	}
	if running.CurrentRun.IncarnationID != o.run.Incarnation {
		return sessionChangedError(o.run.SessionID, o.run.Incarnation, ReasonStateIncarnation)
	}
	return nil
}

// missingState 在 state 文件消失时给出稳定错误码。
//
// 与 `session.Resolver` 共用三态判断：完成的 kill 回执是 SESSION_ALREADY_KILLED，未完成回执是
// SESSION_KILL_IN_PROGRESS，没有回执才是 SESSION_NOT_FOUND。
func (o *Observation) missingState() error {
	receipt, err := o.deps.Receipts.ReadReceipt(o.run.SessionID)
	if err != nil {
		return protocol.FromError(err)
	}
	return session.MissingSessionError(o.run.SessionID, receipt)
}

// checkIdentity 读取并核对控制端口上的身份 nonce。
//
// 依据 session stop / ProvenGone 的同一判据：nonce 不一致或 key 已经不存在，都说明端口上应答的不是
// 准备时那个实例。读取失败不是“身份不同”，按源不可达进入重试窗口。
func (o *Observation) checkIdentity(ctx context.Context) *readFailure {
	value, present, err := o.identity.IdentityValue(ctx, o.identityKey)
	if err != nil {
		if ctx.Err() != nil {
			return cancelledFailure(ctx.Err())
		}
		return transportFailure(protocol.Wrap(err, protocol.CategoryOperational,
			getdata.ReasonSourceUnreachable.Code(),
			"Whistle identity could not be verified while observing",
			protocol.Object{"reason": string(getdata.ReasonSourceUnreachable), "path": "$.identity"}))
	}
	if !present || value != o.identityNonce {
		return failureOf(sessionChangedError(o.run.SessionID, o.run.Incarnation, ReasonIdentityNonce))
	}
	return nil
}

// checkServer 核对每轮响应里的源实例身份。
//
// 契约 §15.7：每轮 get-data 都带 server 对象。同端口重启后 port/version 可能不变，只有 pid 能识别
// 换代（§15.9）；缺身份时不能声称“仍是同一个实例”，按源响应不可信结束。
func (o *Observation) checkServer(response *getdata.Response) error {
	if !response.Server.Known() {
		return serverIdentityMissingError()
	}
	if response.Server.PID != o.serverPID {
		return sessionChangedError(o.run.SessionID, o.run.Incarnation, ReasonServerPID)
	}
	return nil
}
