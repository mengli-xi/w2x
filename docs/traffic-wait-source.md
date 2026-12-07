# Traffic 观察入口（`traffic wait` 的准备与轮询）

实现：`internal/traffic/wait`（检查点 4 / WP4），生产装配在 `internal/app/trafficdeps`。观察状态机本身
是 `internal/traffic/observe`（见 [traffic-observe.md](traffic-observe.md)），命令层与输出（参数、ready/
summary/end 投影、观察者状态文件）不在这里。

状态：WP4 完成（准备 + 轮询 + R29 故障检测 + 单测/集成用例）。`traffic wait` 命令、投影输出和
观察者状态文件写入属于 WP5。

权威顺序：[ADR 0019](adr/0019-checkpoint4-traffic-wait.md) → [DESIGN §5](DESIGN.md) →
[COMMANDS §3.1/§4](COMMANDS.md) → [get-data 契约 §15](contracts/whistle-2.10.9-get-data.md) →
[traffic-observe.md](traffic-observe.md) → 本文。

## 1. 职责与边界

| 本包负责 | 本包不负责 |
| --- | --- |
| 准备：复用 `source.Admit` 的准入，固定运行实例与起点，产出 ready 字段 | 命令参数解析、usage 错误分类（WP5） |
| 轮询：把 `observe.Plan` 翻译成 get-data 请求，按同序回填 `Round` | 观察状态机语义（候选/目标/交付/预算） |
| R29：state 文件、`server.pid`、身份 nonce 的每轮检测 | ready/summary/traffic item 的输出形状（WP5） |
| 传输失败的有界重试与 `EnsureHealthy` 收敛 | 观察者状态文件、`session stats`（WP6） |
| 记录规范化接线（`whistlesource` → `capture.Normalize`）与计数快照 | 投影、warning 聚合、退出码 |

包位置是独立包而不是 `internal/traffic/source`：`observe` 已经 import `source`（`source.Fields` 与
`source.Source`），把入口放进 `source` 会形成 import 环（traffic-observe.md §1）。依赖方向：
`wait` → `source` / `observe` / `capture` / `whistlesource` / `session`。

## 2. 准备（`Entry.Prepare`）

```go
entry, _ := trafficdeps.WaitEntry()                  // 生产装配
observation, err := entry.Prepare(ctx, wait.Options{  // 命令层已校验过滤式、count、timeout
    Filter: compiled, Count: 1, Timeout: 30 * time.Second,
})
if err != nil { /* 准备失败，无资源交给调用方 */ return }
defer observation.Close()                            // 即使最终不调用 Run 也必须释放
ready := observation.Ready()                          // mode/observationId/sessionId/sourceEpoch/readyAt/boundaryKind
if err := observation.Run(ctx, emitEvent); err != nil { /* 输出失败 */ }
```

顺序固定：

1. `source.Admit(ctx)`：目标解析（`W2X_SESSION` > 最近 attachment）、running 要求、一次完整健康探测
   （`lifecycle.EnsureHealthy` 的所有权证明链），返回固定的 `source.Run`（sessionId、incarnation、控制
   端口、reqCacheSize）。探测期间换代时有界重试一次，仍不稳定返回 `SESSION_CHANGED`（与 search 同一份
   实现，不重写）。
2. 为固定端口构造本观察专用的 get-data 客户端与身份读取端口；读一次 state 取 `IdentityKey`/
   `IdentityNonce`，并与固定 incarnation 交叉核对。
   **stat 在 ReadState 之前**取：缓存里的 mtime 不能晚于读到的内容，否则“读取期间发生的写入”会被
   后续每轮当成“文件没变”。
3. 一次 `count=0` 探针取 `endId`：有 `endId` 时起点是 `whistle-end-id`，空缓存是 `empty`（发现游标
   由 WP4 映射成初始哨兵 `0`）。同一次响应固定 `server.pid`（契约 §15.7），之后每轮都要与它比较。
4. 生成 `observationId`（128 位十六进制，默认 `session.NewUUIDv4`），随后 `observe.New` 建立状态机，
   `readyAt` 就是此刻：timeout 从这里起单调计时。

准备预算：准入 + 起点探针共享 **10 s** 总预算（`Limits.PrepareBudget`）。超了返回 get-data 的
`WHISTLE_GET_DATA_REQUEST_TIMEOUT`（details 带 `budgetMs`），不新造机器可读码，不重试、不隐式 start
Session。准备失败属于“start 帧之前”的错误：命令层写 stderr 并按 category 决定退出码。

准备好的 `Observation` 可以被多次读取计数（见 §6），但 `Run` 只能驱动一次。调用方在 `Run` 返回后
或放弃 `Run` 时必须调用 `Close`（幂等），释放本观察专用的 get-data/control 空闲连接；准备失败则由
`Entry.Prepare` 就地释放。这些连接在起点探针之后就可能存在，不等到轮询开始才产生。工厂端口独占于
本观察，持有连接池的端口通过 `CloseIdleConnections` 提供收尾；无连接池的内存端口不需要此动作。
命令层把此责任连同状态文件 Close 交给框架，见 [观察 stream](cli-observation-stream.md) §2。

## 3. 轮询循环（`Observation.Run`）

```text
for !state.Done():
    plan = state.Plan(now)                 // Wait 已按 idle/backlog/正文窗口/timeout 剩余算好
    等待 plan.Wait（可取消 timer；Requests 非空时恒为 0）
    round = runRound(plan)                 // 见下
    events = state.Apply(round, now)       // 每轮都调用，含只推进时间的轮次
    emit(events...)                        // item / warning / summary / failure
```

- **等待**：`Deps.Wait` 注入，生产实现是 `timerWait`（`time.NewTimer` + `ctx.Done()`），不用
  `time.Sleep`。SIGINT/SIGTERM/未忽略的 SIGHUP 取消 ctx 时立即退出，并把取消作为唯一 failure 事件交给调用方（框架映射成
  `CLI_COMMAND_CANCELLED`）。测试用假时钟推进，不真等 500 ms。
- **每轮都 `Apply`**：timeout 与 R30 正文重读窗口只在 `Apply` 里判定；`Requests` 为空的轮次仍然喂
  source 与统计。
- **请求映射**（traffic-observe.md §3）：

  | `observe.Read.Kind` | get-data 请求 |
  | --- | --- |
  | `discovery` | `count` + `startTime=<cursor>`（空游标 → `0`）；`CheckAnchor` 时用 `NewAnchoredDiscoverRequest` 在同一响应里核对 `data.composerTime`；下推来自 `filter.Pushdown` 的 `url=` |
  | `refresh` / `anchor-probe` | `ids` + `status=-0`（响应侧完整保留，只判存活与 `endTime`；契约 §4）。R31 的锚点存在性核对用同一请求形状，回答的是“最近见过的 ID 里哪些仍在缓存” |
  | `verify` / `full` / `body-retry` | `ids` 且**不带** `status`：完整事实（status 会删掉 url 与两侧 headers） |

- **结果回填**：`ReadResult.Request` 原样带回 plan 里的 `Read`；`NewIDs`/`LastID`/`AnchorPresent` 来自
  发现响应；`Liveness` 按请求 ID 顺序给出 `Present`/`Ended`；`Records` 是规范化后的记录。规范化失败的
  单条记录不放进 `Records`（与 search 同口径），状态机按“这一条不可用”处理。
- **发现页大小**：`observe.Read.Count` 是配置页大小，本层在一次 wait 内按上一页响应估算实际 count
  （`getdata.NextDiscoveryCount`，与 search 的 `Scan` 同一规则）：第一页用配置值，之后
  `count = ⌊(单次响应上限 ÷ 2) ÷ ⌈响应字节数 ÷ 记录条数⌉⌋`，夹到 `[1, 配置页大小]`；空页沿用当前
  count。估算状态属于本层（一次 `Do` 内的减半重试跨页就丢了），状态机只负责“要读一页”。
  回填的 `ReadResult.PageSize` 是**实际**页大小（适配器可能再减半过），状态机按它判断“满页立即续读”，
  count 变小不会被误判成“已扫到缓存末尾”。
- **`Sse`/`BodyDiscarded`**：契约 §15.10 的 `isSse` 在适配器里没有单独字段，`content-type:
  text/event-stream` 是它的可观测等价物；`res.body:false` 表示 Whistle 已整段丢弃正文（契约 §4）。
  两者都不会进入 R30 的正文重读窗口。
- **锚点**：带锚点的发现请求用 `composerReqId=<cursor>`；只有响应里出现 `data.composerTime` 才算
  “锚点仍在”，`newIds` 为空不能证明任何一方（契约 §15.1）。`composerTime.endTime` 一并填进
  `ReadResult.AnchorTime`：R31 用它刷新最新见过记录的终态事实（§15.5 的老化阈值判定）。
- 任一请求失败都丢弃整轮结果并交给状态机的唯一 failure 路径；已交付 item 不回滚。

## 4. 传输失败与重试

传输层失败（`source-unreachable`、`request-timeout`、`request-failed`）不代表“这一轮没有新请求”：

1. 第一次失败起进入 **5 s** 窗口（`Limits.TransportRetryWindow`）。窗口内不向状态机报失败
   （`Round.Err` 留空），只等 `TransportRetryInterval`（250 ms）后重发同一批请求；
2. 窗口用尽后做一次 `EnsureHealthy`：
   - 探测失败 → 报它的稳定错误码（例如 `SESSION_RUNNING_UNHEALTHY`）；
   - 实例健康却仍读不到 → 报 get-data 的源故障码（例如 `WHISTLE_GET_DATA_SOURCE_UNREACHABLE`）；
3. 成功一轮即清空窗口。

`cancelled`、`response-invalid`、`response-too-large`、`http-error` 不是传输失败：立刻以稳定错误结束。
失败尝试同样是真实发出的请求，计入 `Polls`。

## 5. R29：观察期间的 Session 故障

每轮读取之前检测（顺序固定：先 state，再每 5 s 的身份 nonce）：

| 证据 | 结论 | code / details |
| --- | --- | --- |
| state 文件存在但生命周期不是 running（含 stopping/stopped） | `SESSION_NOT_RUNNING` | `lifecycle` |
| state 文件消失，有已完成且 name 映射已收尾的 kill 回执 | `SESSION_ALREADY_KILLED` | `sessionId` |
| state 文件消失，有未完成的 kill 回执 | `SESSION_KILL_IN_PROGRESS` | `sessionId` |
| state 文件消失，没有回执 | `SESSION_NOT_FOUND` | `selector` |
| state 的 `incarnation` 与准备时固定的不同 | `SESSION_CHANGED` | `reason: state-incarnation` |
| 任一响应 `server.pid` 与准备时固定的不同 | `SESSION_CHANGED` | `reason: server-pid`（契约 §15.9） |
| 每 5 s 的身份 nonce 不一致或 key 不存在 | `SESSION_CHANGED` | `reason: identity-nonce` |
| 响应缺 `server.pid` | `WHISTLE_GET_DATA_RESPONSE_INVALID` | `path: $.server.pid` |
| state 文件读不出来（非“不存在”） | `SESSION_STATE_IO_FAILED` | — |

- **先 stat，变了才重读**：`StatePath` + `os.Stat` 的 mtime+size 作为“需要重读”的信号，避免每 500 ms
  反序列化整份 state。准备阶段的缓存按 §2 的顺序建立。
- **只比 incarnation 不比 revision**：revision 会因无关写入（Round 指针、attachment）递增，把它当换代
  会让正常观察随机失败。
- **state 消失的三态判断复用 `session.MissingSessionError`**：与 `session status`/目标解析同一份逻辑，
  不在观察层另写一份“是不是被 kill 了”。
- **身份 nonce**：复用 stop/`ProvenGone` 的 `control.Client.IdentityValue` 与 nonce 比较；读取本身
  失败不是“身份不同”，按传输失败（§4）处理。
- 任一结论都以**唯一 failure 事件**结束观察，已交付 item 保留；失败路径仍能用 `Observation.Source()`
  拿到 source DTO 写 failed end meta。

## 6. 计数快照

`Observation.Counters()` 返回累计计数（并发安全，WP5 每 5 s 写观察者状态文件时可直接读）：

| 字段 | 含义 |
| --- | --- |
| `Rounds` | 已完成的轮询轮次（含只推进时间的轮次） |
| `Polls` | 累计发出的 get-data 请求数（含准备起点探针与失败尝试） |
| `ReadBytes` | 从 Whistle 读到的 JSON 实体字节数（含探针，不是线上流量体积） |
| `PushedDown` | 本次观察是否向下推过 URL 条件 |
| `Decode` | 记录解码（`capture.Normalize`）累计耗时 |
| `Eval` | 过滤求值累计耗时；求值在状态机里，这里测的是整段 `Apply`，是该耗时的上界 |

`RoundStats`（喂给状态机的 `summary.stats`）只统计轮内请求，因此 `summary.stats.polls` 比
`Counters.Polls` 少准备阶段的那一次探针。

`Observation.Snapshot()` 是每轮 `Apply` 之后缓存的状态机快照（候选/目标/已交付、pending 摘要、R31
coverage reason）；它不是实时读状态机——状态机不是并发安全的。

## 7. source DTO

观察结果的 source 由 `source.ObservationSource` 构造：带 `observationId`，`readStartedAt` 固定为起点
探针开始时刻、`readEndedAt` 随每轮读取推进（“本次观察的实际读取区间”）。历史查询用
`source.buildSource`，不带 `observationId`（`omitempty`），行为不变。

```json
{"kind":"whistle-cache","sessionId":"<uuid>","sourceEpoch":"<incarnation>",
 "observationId":"<id>","readStartedAt":"2026-11-04T00:00:00.000Z",
 "readEndedAt":"2026-11-04T00:00:01.110Z",
 "coverage":{"scope":"retained-cache","continuity":"unknown","reasonCodes":["no-eviction-ledger"]}}
```

观察侧的 `anchor-evicted-reanchored`（R31）由状态机并入 summary（或由 WP5 追加到 failed end 的
source），本层只提供基础 coverage。

## 8. 验证

单测（`internal/traffic/wait`，假 get-data 端口 + 假时钟，全部离线）：

- 准备：ready 六字段与起点（有/无 `endId`）、准备预算超时、准入失败上浮、缺身份事实、缺起点身份、
  必填输入缺失；
- 循环：起点之后出现的请求被锁定并终态交付（discovery → refresh → full 的顺序）、满页立即续读与
  500 ms 空闲间隔、取消立即退出、SSE/`body:false` 不进入正文重读、每轮 `Apply` 与计数、回调失败
  停止轮询；
- 传输：窗口内重试成功且不报失败、窗口外按 `EnsureHealthy` 的结论给码、失败尝试计数；
- R29：stopped、state 消失（有/无回执）、incarnation 变化、`server.pid` 变化、身份 nonce 变化、
  “先 stat 再重读”的缓存；
- 请求映射：空游标 → `0`、带锚点发现、刷新与完整读取的类别；
- source DTO：`observationId`、读取区间、coverage。

集成（`-tags integration`，真实 Whistle 2.10.9，沙箱按 `/bin/ps` 缺失跳过）：真实 `session new` →
准备 → 经代理发一个请求 → 循环交付；观察中 `session stop` 得到 `SESSION_NOT_RUNNING`；`session kill`
之后得到 `SESSION_ALREADY_KILLED`。

未覆盖：

- 候选锁定延迟（依赖响应字段的过滤式）在真实负载下的表现，需要在验收 harness 里实测；
- Whistle 在极端负载下把 `server` 对象省略的行为只按“源响应不可信”处理，契约没有覆盖该形状；
- 观察者状态文件与 `session stats` 的字段映射由 WP5/WP6 负责，本包只提供计数快照。