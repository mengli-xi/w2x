# Traffic 观察状态机（`traffic wait` 的纯逻辑）

实现：`internal/traffic/observe`（检查点 4 / WP3）；过滤器侧新增的只读查询在
`internal/traffic/filter`（`RequiresTunnel`、`HostConditions`）。

状态：WP3 完成（纯逻辑 + 单测）。轮询循环与源层请求（WP4）、命令与输出（WP5）、观察者状态文件与
`session stats`（WP6）不在本文范围内。

权威顺序：[ADR 0019](adr/0019-checkpoint4-traffic-wait.md) → [DESIGN §5](DESIGN.md) →
[COMMANDS §1.3/§3.1/§4/§5](COMMANDS.md) → [get-data 契约 §15](contracts/whistle-2.10.9-get-data.md) →
本文 → [traffic-model.md](traffic-model.md) / [traffic-filter.md](traffic-filter.md)。

## 1. 职责与边界

| 本包负责 | 本包不负责 |
| --- | --- |
| 起点边界、发现调度、候选/目标/已交付的生命周期 | 发 HTTP、选择 get-data 请求形状、Session 身份与 stop/kill 检测（WP4，R29） |
| 三值求值的时机（保守求值与终态求值） | DSL 解析/编译、规范化、投影、warning 聚合（既有包） |
| 锁定顺序（`startedAt DESC` / ID 降序）与交付顺序 | 命令参数、ready/summary/end 帧写出、退出码（WP5） |
| R28（CONNECT）、R30（正文重读）、R31（锚点重定）、预算与丢失判定 | 观察者状态文件、`session stats`（WP6） |
| 汇总 `summary`（matched/reason/计数/completeness/diagnostics/stats） | 决定 source DTO 的内容（调用方给，本包只透传） |

本包是纯逻辑：不读时钟（`Plan`/`Apply` 的 `now` 参数注入）、不 sleep、不发请求、不落盘。典型单测
在毫秒内跑完，不会因为 50 ms/500 ms/5 s 这类节奏而变慢（节奏通过 `Limits` 注入）。

依赖方向：`observe` → `capture` / `filter` / `source`（只用 `source.Fields` 与 `source.Source` DTO）/
`session`（时间戳格式）/ `warnings`（warning code）。**因此 WP4 的“源层观察入口”不能放在
`internal/traffic/source` 包里**，否则会形成 `source → observe → source` 的 import 环；请放进独立包
（例如 `internal/traffic/wait` 或 `internal/app/...`）。

## 2. 状态与迁移

```text
New(readyAt, boundary, filter, count, timeout)
  │  cursor = boundary.endId（空缓存为“从缓存开头读”）
  ├─ Plan/Apply 循环
  │    ├─ 发现页新记录 ── false → 丢弃
  │    │                 ├─ true  → 锁定为目标（selectionIndex = 本轮填槽序号）
  │    │                 └─ unknown → 登记候选（未终态）或保留诊断后退休（终态）
  │    ├─ 目标：每轮存活核对
  │    │    ├─ Ended → 完整读取（ReadFull）→ 最终求值 → [正文窗口] → 交付
  │    │    └─ 消失 → TRAFFIC_TARGET_LOST
  │    ├─ 候选：每 5 s 存活核对
  │    │    ├─ Ended → 完整读取（ReadVerify）→ true 升级为目标 / false 退休 / unknown 保留诊断
  │    │    └─ 未读到完整终态记录就消失（含仅有 Ended 提示）→ TRAFFIC_CANDIDATE_LOST
  │    └─ 已交付：继续存活核对，消失只计 evictedAfterTerminal
  └─ 收齐 count → summary(matched) ／ 到 timeout → summary(timeout) ／ 读取失败 → failure
```

角色与字段（`entry`）只保存 ID、时刻、锁定序号、终态标记、正文重读时刻与最终求值结果；**不保存
capture/正文**（R02：不维护第二份正文缓存）。交付出去的 item 由调用方写走后即可回收。

状态迁移的关键约束：

- `terminalSeen` 记录终态提示并安排完整读取，`terminalRead` 记录已读到含 `endTime` 的完整记录。
  轻量刷新只设前者。仅有提示的候选消失仍报 `TRAFFIC_CANDIDATE_LOST`，累计
  `candidateMissingBeforeTerminal`，不能继续等到普通 timeout。发现页或后续完整读取都可取得后者；
  完整记录不保证每个字段完整，正文仍 unknown 时的后续淘汰只退休并保留诊断事实。完整读取返回
  非终态记录不算终态已读；传输重试未提交结果时也不改变这份事实。
- 目标一旦锁定就只在“终态完整读取成功”后交付；不因请求失败、状态码不合预期、正文缺失而换另一条
  记录凑成功（DESIGN §5.3）。最终求值结果只进 `observation.finalFilterResult`。
- 槽位填满（`selected == count`）后**停止发现**并退休未选候选：已锁定目标不再依赖尾游标存活，锚点
  丢失也不再是错误（DESIGN §5.5）。
- 交付顺序 = 终态可交付的先后，与 `selectionIndex` 无关；同一轮内按结果处理顺序交付。

## 3. 读取请求（`Plan`）

```go
type Plan struct {
    Requests []Read        // 本轮要发的读取，结果按相同顺序填回 Round.Results
    Wait     time.Duration // 发出 Requests 之前的等待（已按 idle/5s/50ms/timeout 剩余算好）
    Done     bool          // 观察已结束
}
```

| kind | 语义 | 结果 | WP4 的映射建议 |
| --- | --- | --- | --- |
| `discovery` | 从 `Cursor` 向新翻一页；`CheckAnchor` 时同请求核对锚点存在性 | `NewIDs`、`LastID`、`AnchorPresent`、`AnchorTime`、`Records` | cursor + count + `url=`（下推）；锚点核对用 `data.composerTime`（契约 §15.1，需要 WP2 的组合请求） |
| `refresh` | 轻量核对一批 ID：仍在缓存？已出现 endTime？ | `Liveness[]` | `ids` 轻量刷新（`status=-0` 保留响应侧）或 `composerReqId` 时间探针；**不得**伪造 status 前缀长度（契约 §4） |
| `verify` | 完整读取一条已终态的候选（重新求值） | `Records` | 不带 status 的 `ids` 刷新 |
| `full` | 完整读取一条已终态的目标（交付前必做） | `Records` | 同上 |
| `body-retry` | R30 的正文重读（也是完整读取） | `Records` | 同上，建议优先发出 |
| `anchor-probe` | R31 的锚点存在性核对：批量确认最近见过的 ID 里哪些仍在缓存 | `Liveness[]` | `ids` + `status=-0` 轻量刷新（与 `refresh` 同形状） |

`Read` 不依赖 `getdata.Request`：WP2 正在改适配器的请求组合，本包只描述语义。`Cursor` 为空串表示
“从缓存开头读”，由 WP4 映射成 Whistle 的初始 sentinel（`getdata.InitialCursor`）。

`Read.Count` 是配置页大小；WP4 可以在一次观察内按上一页响应估算更小的实际 count，并在
`ReadResult.PageSize` 里带回实际使用的页大小。“满页”按 `ReadResult.PageSize` 判断，不能拿配置页大小
比较——否则估算调小或适配器减半后的满页会被误判成“已扫到末尾”。

**轮询节奏完全由 `Plan.Wait` 决定**，调用方不再自己 sleep：

- 有待办动作（发现满页 backlog、正文重读、终态完整读取）时 `Wait = 0`，`Requests` 非空；
- 空闲时 `Wait = min(下一个到期动作, timeout 剩余)`，`Requests` 为空（此时仍要调 `Apply`，见 §7）；
- 一批 ids 读取不超过 `Limits.MaxReadBatch`（= `getdata.MaxRefreshIDs` = 100），按锁定序号稳定分批。

## 4. 求值时机（三值单调）

DSL 没有取反，`filter` 的三值求值在信息序上是单调的：把“不可用字段”换成真实事实，只会把
`unknown` 精化成 `true`/`false`，不会把 `true` 变成 `false`。因此“先保守求值、拿到事实再求值”不会
漏掉本来会命中的记录。实现：

- **未终态的新记录**：把响应侧字段（`status` / `res.headers` / `res.body`）一律当 unavailable 求值。
  `false` → 丢弃（请求侧已能证明不命中）；`true` → 锁定；`unknown` → 登记候选。
- **已终态的新记录**：记录里的响应侧就是完整事实，直接做完整求值（不额外发请求）。`true` → 锁定并
  立刻进入交付路径（含 R30 正文窗口）；`false` → 丢弃；`unknown` → 正文可能晚到时进正文窗口，否则
  保留诊断事实后退休（不登记候选，也不算“证明不匹配”）。
- **候选重新求值**：只在它的终态提示之后（`refresh` 报 `Ended`）做一次完整读取。轻量刷新会删掉 url
  与请求头（契约 §4），不能用于求值，所以候选的核对分两步：5 s 存活核对 → 终态后完整读取。
- **目标最终求值**：终态完整读取后重跑一次过滤，结果写入 `finalFilterResult`，并按 R30 决定是否还要
  等正文。

副作用：依赖响应字段的过滤式（`s:`、`resB:` 等）在“发现时记录尚未结束”的情况下，锁定延迟最多约
一个候选核对周期（5 s）+ 一次读取往返；发现时记录已经结束则没有额外延迟。

## 5. 规则

### 5.1 起点与发现

- 起点是 ready 时固定的 `endId`（空缓存为 `empty`）；发现游标从它开始，发现页里出现的起点记录本身
  也会被跳过，因此边界之前的记录不会成为候选。
- 满页（`len(NewIDs) >= Count`）立即续读；未满页说明 Whistle 已在这次请求里扫到当时缓存末尾，回到
  空闲间隔。没有可推进锚点（`LastID` 为空）时不设 backlog，避免用同一游标空转。
- 发现的 URL 下推来自 `filter.Pushdown()`：只是必要条件，本包仍对每条候选完整求值。
- ID 是 opaque token：只有相等比较，不按字典序推断顺序（契约 §15.5：序号不补零）。
- 起点之前的记录不会成为候选：除游标从 `endId` 开始之外，`startTime` 早于 `ready` 的记录也被跳过。
  正常续读看不到它们，只有 R31 从保留窗口开头续读时才会翻到（§5.5）。

### 5.2 锁定与填槽

- 每轮新求值为 `true` 的记录**按 `startedAt` 降序、ID 词法降序**填剩余槽位；`selectionIndex` 是锁定
  顺序。先到先得：后续较新的请求不替换已锁目标（DESIGN §5.3）。
- `--count` 是 distinct 目标数；同一 ID 重复出现不重复计数（跟踪表按 ID 去重）。
- 槽满即停止发现并退休未选候选。

### 5.3 R28：CONNECT 记录不参与锁定

依据契约 §8 / §15.8：解密成功时 Whistle 只写内层 HTTPS 记录，不写 CONNECT 记录；出现 CONNECT 记录
说明客户端不信任根证书（`captureError` 记录）或规则关了解密（纯隧道记录）。全局代理下这类记录大多
来自其他 App 与系统服务。

- 判定“显式要求隧道”：过滤式里出现 `m:` 完全相等列表包含 `connect`（如 `m:get,CONNECT`，
  不分大小写，引号 pattern 同样适用，ADR 0021 R48），或 url/domain 子串条件包含
  `tunnel://`（Whistle 给隧道记录 URL 加的前缀）。任一分支出现即算——析取的另一条分支仍可能命中已
  解密请求，此时多读一条比漏掉用户明确想要的记录安全。正则条件不算（无法在语法层证明），由 warning
  提示用户改用 `m:CONNECT`。
- 没有显式要求时：CONNECT 记录（`captureError` 与纯隧道两种，都带 `isHttps:+method=CONNECT`）不登记
  候选、不锁定，计入 `stats.tunnelsSkipped`；其余照常求值。
- host 命中过滤式的 host 条件时发一次 `TRAFFIC_HTTPS_NOT_DECRYPTED`（details 带 `host` 与
  `recordType`：`capture-error` / `tunnel`），**同一 host 只发一次**，与过滤式无关的只计数。host 条件
  来自 `d:` 子串条件与能从 url 子串条件里认出 host 的片段（见 `filter.HostConditions`）；取不到就不告警。
  `d:` 的子串本身就是主机名，`d:localhost`、`d:intranet-host` 这类不含点的名字同样算 host 条件；裸 url
  子串仍保守，没有点的片段（`localhost`、路径截出的 `api`）不算 host 条件。
- host 从 CONNECT 记录的 url 文本（`host:port`）取：CONNECT 记录的 url 没有 scheme，规范化后
  `domain` 为 nil（契约 §8）。

### 5.4 R30：终态正文的有界重读

Whistle 收完上游响应就写 `endTime`、状态码与响应头，gzip/deflate 正文要等异步解压完才写进记录
（契约 C4：208 轮里 187 轮首读时正文还没到，最长 54 ms）。

- 目标（或候选）拿到终态完整记录后，如果响应正文键缺失且确实曾有正文（completeness 带
  `body-missing`）、并且不是下列终局形态，就进入重读窗口：每 50 ms 完整重读一次，从**首次看到终态**
  起最多 500 ms。
- 不等的情况：SSE（`isSse`，正文只在 `frames` 里）、`res.body:false`（Whistle 因超限整段丢弃正文）、
  `aborted`（中断是终局事实）。
- 窗口内出现正文 → 用新记录重新求值并交付；窗口到点 → 照常交付，item 的 completeness 为
  `incomplete` + `body-missing`。
- 窗口内的每次等待与重读都计入 `--timeout`：timeout 先到时按 §5.6 结束，未交付目标进
  `pendingTargetIds`。
- 未到期的重读时刻也参与下一次唤醒（`Plan.Wait` = 距 `bodyRetryAt` 的剩余量），窗口截止时刻是最迟
  唤醒点：否则调用方会按空闲间隔（500 ms）睡过去，`BodyRetryInterval` 形同虚设。
- 终态提示与完整读取不一致（读取结果里没有 `endTime`）时复用同一窗口重读；窗口到点按当前事实交付，
  不把源侧不一致当成永久缺失。

### 5.5 R31：起点锚点被老化清掉

Whistle 在缓存超过阈值时每 6 s 清理一次（契约 §15.5、§15.6）：老化只删 `endTime` 超过 2 分钟的
记录（在途记录没有 `endTime`，不会被老化删掉）；缓存达到 3×上限时按位置从旧往新截断前缀，连在途
记录也删。设备连续 2 分钟没有新请求时，wait 的锚点会被老化删掉，但这时一条请求都没漏。

发现请求报告锚点已不在缓存（`AnchorPresent=false`）时：

1. 槽已满（不再需要发现）→ 不报错，也不处理该页（DESIGN §5.5）。
2. 上一次成功轮询距今 ≥ 2 分钟 → `OBSERVATION_BOUNDARY_LOST`（reason `poll-stale`）。
3. 用一次 `anchor-probe` 批量确认最近见过的 ID 里还有哪些在缓存（与刷新相同的轻量 `ids` 请求，
   `Plan` 里最多 `MaxReadBatch` 条，最新的在前）。锚点自己已经被核对为缺失，不重复问它——§15.6 的
   `abort(true)` 会清空捕获数据但保留记录，这种 ID 当锚点会立刻再次失效。
   - **还有一条在**：清理只删更旧的位置（老化按 `endTime` 删，截断按位置删），这个 ID 之后的记录都
     还在，重新锚定到**最新仍存在**的那条不会漏请求；coverage 追加 `anchor-evicted-reanchored`。
   - **一条都不剩**：看这次观察记下的**最新见过的那条记录**的终态事实（第 4 条）。
4. 最新见过记录的终态事实。事实来自两次读到它的地方：发现页里的记录，以及之后每轮锚点核对响应的
   `data.composerTime`（`endTime` 缺失表示仍在途）。设备安静下来后不会再从发现页读到锚点那条记录，
   必须用 `composerTime` 刷新，否则会拿“第一次看到时还在途”的旧事实去判老化。
   - 它已结束且 `endTime` 早于 now − 2 分钟：老化正好会删掉它（老化只删结束超过 2 分钟的记录），
     而上一轮成功轮询不到 2 分钟，所以 `ready` 之后的记录都还在保留窗口里。没有已见 ID 可用时只能
     从 Whistle 静默回退给出的保留窗口开头续读（游标置空）；回退页里 `startTime` 早于 `ready` 的
     记录是 ready 时就已在缓存里的旧请求，不能成为候选。coverage 同样记
     `anchor-evicted-reanchored`。
   - 它还在途、结束不到 2 分钟，或没有记录事实：老化删不掉它，只有前缀截断能（截断按位置删，连
     在途记录也删），这说明可能有请求被截断而 w2x 没读到 → `OBSERVATION_BOUNDARY_LOST`
     （reason `anchor-truncated`）。

判定只用 w2x 自己见过的事实：Whistle 的 ID 序号不补零，字典序不能当连续性证据（契约 §15.5），上游的
静默回退也不能当连续证据。原来「本轮新记录 ≥ 2×reqCacheSize」的条件在真实配置下不可达（发现页上限
100，`--req-cache-size` 范围 600–10000，阈值最小 1200），已改为上面的记录事实判定，见
[ADR 0019 实现说明](adr/0019-checkpoint4-traffic-wait.md#实现说明)。

### 5.6 timeout 与结束

- timeout 从 `readyAt` 起单调计时；`Plan.Wait` 不会睡过 deadline。
- 到点后 `Apply` 结束为 `summary{matched:false, reason:"timeout"}`（成功结束，exit 0），并附有界
  `pendingTargetIds`（按锁定顺序，默认最多 100 条）与 `pendingCandidateCount`。
- 收齐 `count` 个交付 → `summary{matched:true, reason:"matched"}`。`matchedCount` 只算已交付最终结果，
  不是仅锁定或仅看到 `endTime`。
- 任何读取失败/丢失/预算超限 → 唯一的 `failure` 事件；已交付 item 不被改写成成功观察。

## 6. 计数、预算与 summary

预算（`Limits.MaxTrackedIDs`，默认 4096）覆盖候选、目标、已交付与诊断 ID 的**并集**；超限立刻
`OBSERVATION_CAPACITY_EXCEEDED`，不静默丢候选或诊断（静默丢弃会让“没有匹配”无法证明）。

`Summary` 字段：

| 字段 | 含义 |
| --- | --- |
| `matched` / `reason` | `matched`/`timeout`；timeout 也是成功结束 |
| `requestedCount` / `matchedCount` | `--count` / 已交付条数 |
| `waitedMs` | 从 ready 起实际等待的毫秒数 |
| `source` | 调用方给的 source DTO，原样透传（coverage 已并入 observation 侧的 reason code） |
| `completeness` | 已交付 item 完整性的聚合（全源覆盖看 `source.coverage`） |
| `filterDiagnostics` | `{unknownCount, unknownByField}`，按 trafficId 去重、取每个 ID 的最新求值 |
| `stats` | 见下表 |
| `pendingTargetIds` / `pendingCandidateCount` | 只在 timeout 时出现 |

`stats`：

| 字段 | 含义 |
| --- | --- |
| `selectedTargets` | 锁定过的目标数（含已交付） |
| `deliveredTargets` | 已交付目标数 |
| `candidateMissingBeforeTerminal` | 尚未读到完整终态记录就消失的候选数，含仅有终态提示（触发 `TRAFFIC_CANDIDATE_LOST`） |
| `targetMissingBeforeTerminal` | 交付前消失的目标数（触发 `TRAFFIC_TARGET_LOST`） |
| `evictedAfterTerminal` | 交付后被淘汰的目标数（只计数） |
| `tunnelsSkipped` | 按 R28 跳过的 CONNECT 记录数 |
| `polls` / `readBytes` / `pushedDown` | 调用方喂入的请求数/读取字节/是否下推 |

诊断按 ID 去重：同一请求的多轮求值只算一个 unknown，轮询次数不会变成请求数；终态明确 `true`/`false`
后该 ID 的诊断被清除，退休候选的 unknown 事实保留。

## 7. 接线点（WP4 / WP5）

WP4 的实现（准备、轮询、R29 故障检测、计数快照）见 [traffic-wait-source.md](traffic-wait-source.md)。

### 7.1 轮询循环（WP4）

```go
observation, err := observe.New(observe.Options{
    Context: ctx, Filter: compiled, Count: count, Timeout: timeout,
    ReadyAt: readyAt, Boundary: boundary, ReqCacheSize: run.ReqCacheSize,
}) // Limits 留零值即生产默认

for !observation.Done() {
    plan := observation.Plan(clock.Now())
    time.Sleep(plan.Wait)                       // Requests 非空时 Wait 恒为 0
    round := source.Execute(ctx, plan.Requests) // 按同样顺序填 Round.Results；失败填 Round.Err
    round.Source, round.Stats = sourceDTO, stats
    for _, event := range observation.Apply(round, clock.Now()) {
        switch event.Kind {
        case observe.EventItem:    // 投影 event.Item.Capture，输出 traffic item（带 event.Item.Observation）
        case observe.EventWarning: // 收进本次观察的 warnings（不要按 code 去重）
        case observe.EventSummary: // 输出 summary item，然后成功 end
        case observe.EventFailure: // 唯一 failed end；error 用 event.Failure
        }
    }
}
```

`Round.Results` 必须逐条带回 `Request`（`ReadResult.Request` 原样使用 plan 里的 `Read`）：本包据此知道
问了哪些 ID、要不要看锚点。`ReadResult.Records` 里缺某个 ID 就等于“该 ID 不在缓存里”（会按相对角色
触发丢失判定或退休）。`RecordResult.Sse` 填 Whistle 的 `isSse`（契约 §15.10；
`content-type: text/event-stream` 是同一事实的可观测等价物），`RecordResult.BodyDiscarded` 填
`res.body: false`（整段丢弃）。规范化失败的记录不放进 `Records` 即可，本包不猜测它是否匹配。

每轮都要调 `Apply`——包括 `plan.Requests` 为空、只推进时间的轮次：timeout 与正文窗口只在 `Apply` 判定。
若本轮读取失败（源不可达、`SESSION_CHANGED` 等，R29），把它放进 `Round.Err`，本包会保留已交付 item 并
以唯一 failure 结束；Session 生命周期的错误码由 WP4 自己给（本包只做 `protocol.FromError`）。

### 7.2 输出（WP5）

- `EventItem`：投影 `event.Item.Capture`（`projection.Resolve`/`BoundProject` 同 search），把
  `event.Item.Observation` 放进外层 `observation` 字段；每交付一条后不要再保留它的正文。
- `EventWarning`：观测级 warning（R28，按 host 去重，可能多条同 code）。每条 item 的 headers/body/
  rules/metadata 截断 warning 由 WP5 用 `warnings.Aggregate` 对已交付 item 聚合。
- `EventSummary`：`Summary` 直接作为 summary item 的 `summary` 字段；`Summary.Source` 已含
  observation 侧 coverage reason。
- `EventFailure`：唯一 failed end；meta 用 `observation.Snapshot()` 报告有界计数，source 用
  `observation.Source()`，并把 `Snapshot.CoverageReasons` 追加进 `source.coverage.reasonCodes`（失败
  路径不经过 Summary）。
- timeout 是成功结束（exit 0）；`failure` 是 operational（exit 1）。取消由框架映射成
  `CLI_COMMAND_CANCELLED`（R29 的工程默认）。

## 8. 错误码

| code | 类别/退出 | 触发 |
| --- | --- | --- |
| `OBSERVATION_BOUNDARY_LOST` | operational / 1 | 仍需发现时锚点失效且不能安全重新锚定（R31） |
| `OBSERVATION_CAPACITY_EXCEEDED` | operational / 1 | 候选/目标/已交付/诊断 ID 并集超过预算 |
| `TRAFFIC_CANDIDATE_LOST` | operational / 1 | 候选在完整终态记录读到之前消失，含终态提示后、完整读取前 |
| `TRAFFIC_TARGET_LOST` | operational / 1 | 锁定目标在交付前不可读（含终态提示后、完整读取前） |

details 只放安全上下文：丢失判定带 `trafficId`，边界失效带闭合 `reason` 与 `reqCacheSize`，预算带
`maximumTrackedIds`。取消、Session 换代、get-data 失败沿用各自既有 code（R29）。

## 9. 观察约束与理由

| 约束 | 理由 |
| --- | --- |
| 只看 ready 之后的新请求（无 `--new`） | ADR 0019 R35：新请求观察与历史查询分开 |
| 逐条交付 + `observation.selectionIndex`，交付顺序按终态可交付先后 | COMMANDS §3.1 的流式终态协议 |
| 交付后不保留 capture/正文 | R02：不维护第二份正文缓存 |
| timeout 的 reason 只有 `matched`/`timeout` | 源故障走 failed end，不伪装成 timeout（R29） |
| CONNECT 记录默认跳过，host 命中时每 host 一条 warning | ADR 0019 R28：隧道记录不代表解密后的业务请求 |
| 终态正文有界重读（50 ms / 500 ms） | ADR 0019 R30：给晚到正文一个有界读取窗口 |
| 锚点失效时有条件重新锚定 | ADR 0019 R31：只有能证明边界安全时才继续发现 |
| 候选核对分“5 s 存活核对 + 终态后完整读取” | 轻量刷新会删 url/请求头（契约 §4）；只在能改变结论时读正文 |

## 10. 验证与未覆盖

单测（`internal/traffic/observe`，全部离线、毫秒级）：装配校验与生产默认值、起点记录被跳过、false/
true/unknown 三条路径、`count=2` 时锁定顺序与交付顺序不同、槽满停止发现但继续刷新、每轮填槽的
`startedAt DESC`/ID 降序、满页 backlog 立即续读、CONNECT 跳过与每 host 一次 warning、无关 host 不
告警、显式 `m:CONNECT` 可锁定、正文窗口内到达/超窗 incomplete/SSE/`body:false`/aborted 不等、
正文等待计入 timeout、终态提示与完整读取不一致的有界重读、锁定后最终求值变化仍交付、timeout summary、
候选/目标/交付后丢失、预算超限、5 s 候选核对与批次 ≤100、轮转、`filterDiagnostics` 按 ID 去重、
source/stats 透传。候选终态提示后、完整读取前被淘汰由 `TestCandidateLostAfterTerminalHintFails` 覆盖；
完整终态已读但正文 unknown 时的淘汰由 `TestCandidateEvictedAfterFullTerminalReadRetires` 覆盖
（发现页与后续完整读取两条入口）；完整读取待办在重试期间保留、非终态重读后消失仍报丢失由
`TestCandidateFullReadRetryKeepsPendingEvidence` 覆盖。轮询入口的传输失败重试成功/重试时已淘汰由
`internal/traffic/wait.TestRunCandidateFullReadRetries` 覆盖。R31 的四处判定由 `TestAnchorEvictedReanchors`（批量核对 + 最新仍存在）、
`TestAnchorProbeSkipsTheFailedAnchor`、`TestAnchorEvictedFallsBackToRetentionStart`（老化 + 回退页
跳过起点之前的旧请求）、`TestAnchorEvictedByTruncationFails`（在途/结束不到 2 分钟/无记录事实）、
`TestAnchorEvictedAfterTwoMinutesFails`（poll-stale）覆盖。过滤器侧新增 `TestRequiresTunnel`/`TestHostConditions`/`TestHostNeedleIPv6`/
`TestDomainNeedleKeepsBareHost`，`d:localhost` 的 CONNECT 告警由 `TestTunnelWarningForBareHostCondition`
覆盖。

未覆盖 / 已知限制（WP4 集成时按真实环境验证）：

- R31 的真实老化主场景由命令层慢速集成用例
  `TestIntegrationTrafficWaitReanchorsAfterCacheAgeing` 覆盖：`session new --req-cache-size 600` 后灌入
  700 条，空闲到契约 §15.5 的缓存整体老化，再发目标请求并断言 `anchor-evicted-reanchored`。该用例约
  3 分钟，默认 `t.Skip`，`W2X_TEST_SLOW=1` 时运行（见
  [traffic-commands.md §11](traffic-commands.md#11-验证)）。`Read` → get-data 的映射、锚点核对
  （`composerTime`）、源实例身份与 stop/kill 检测仍由 WP4/命令层其他集成用例覆盖；契约依据见
  §15.1/§15.8/§15.9/§15.11。
- 候选锁定延迟：发现时未结束且过滤式依赖响应字段时，最多约 5 s（候选核对周期）+ 一次读取往返；对
  实时性要求高的场景需要 WP4 侧实测后再决定是否调整 `Limits.CandidateCheckInterval`。
- `captureError` 与纯隧道记录靠“`status` 是否为 nil + `state=aborted`”区分（契约 §8）；若未来 Whistle
  在纯隧道记录上也写 sentinel，`recordType` 归因会退化，但不影响跳过与 warning 行为。
- host 条件来自 `d:` 子串条件（子串本身就是主机名，`d:localhost` 这类不含点的名字也算）与能识别出
  host 的 url 子串（没有点的片段与路径片段无法区分，仍然不算）；正则条件不算，取不到时不告警（宁可
  少一条诊断，也不误报）。
- 轮转只在跟踪集合变化或调用方只执行了部分批次时可见；全量执行时每个候选仍然每 5 s 至少核对一次。
- `pendingCandidateCount` 包含“已终态但仍在正文窗口内”的候选；`tunnelsSkipped` 只统计发现阶段仍在
  进行时的 CONNECT 记录（槽满后停止发现，也就不再计数）。
- 交付的 item 若最终求值仍为 `unknown`（正文永久缺失 + 依赖正文的过滤式），由调用方按
  `finalFilterResult` 与 `completeness` 自行判断，本包不换记录、不伪造 `true`。
