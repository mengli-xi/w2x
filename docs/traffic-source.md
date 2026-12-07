# Traffic 源层：目标解析、准入、扫描、按 ID 读取

实现：`internal/traffic/source`（生产装配在 `internal/app/trafficdeps`）。

状态：WP4 已完成；`traffic search`（WP5）、`traffic detail`（WP6）与 `traffic replay`（WP7）已在该
层之上实现，命令契约见 [traffic-commands.md](traffic-commands.md)。`traffic wait`（检查点 4）的准备与
轮询在独立包 `internal/traffic/wait`，见 [traffic-wait-source.md](traffic-wait-source.md)；本文只覆盖
search/detail/replay 的读取源层。replay 的 Composer 交互在 `internal/whistle/composer`。

权威顺序：[ADR 0018](adr/0018-checkpoint3-traffic-query.md) R25/R27 → [COMMANDS.md](COMMANDS.md) §1.3/§4/§5 →
本文 → [traffic-model.md](traffic-model.md) / [traffic-filter.md](traffic-filter.md)。

## 1. 职责与边界

| 本包负责 | 本包不负责 |
| --- | --- |
| 解析目标 Session（与 rules/values/record 同一规则） | 命令参数解析、usage 错误分类 |
| 准入：running + 一次完整健康探测 | 过滤求值、top-N、summary 组装（WP5） |
| 从缓存最旧处按 cursor 向新扫描，按边界停止 | 投影、JSON/NDJSON 输出形状（WP5–WP7） |
| 按 traffic-id 读取一条完整记录 | Composer HTTP 交互与发送前完整性校验（WP7）、wait 的观察循环 |
| 生成 source DTO（kind/sessionId/sourceEpoch/读取区间/coverage；观察类用 `ObservationSource` 追加 `observationId`） | `traffic wait` 的准备、轮询与 Session 故障检测（检查点 4，见 [traffic-wait-source.md](traffic-wait-source.md)） |
| 把规范化 capture 的字段读取面接到 `filter.Fields` | 规范化与投影语义本身（WP2 拥有） |

包内不累积记录：扫描把每页每条记录的 `capture.Capture` 交给调用方回调，由调用方维护自己的 top-N。
这样 `--limit` 只限制返回数量，不会为了排序而把整份缓存正文留在进程里。

依赖方向：`source` → `capture` / `filter` / `whistlesource` / `getdata` / `session` / `protocol`。
它不 import `internal/config/definition`（目标解析通过窄接口注入）。

## 2. 目标解析与准入

### 2.1 目标

`Admit` 通过 `Targets.Resolve()` 解析目标。生产实现是 `definition.AmbientTargets`，即与
`rules`/`values`/`record` 完全相同的规则：`W2X_SESSION` > 最近 workspace attachment，都没有时
`SESSION_TARGET_REQUIRED`。traffic 命令没有 session positional selector，`--round` 一律在命令层被拒
（`TRAFFIC_ROUND_UNSUPPORTED`，不属于本层）。

不重复实现解析是硬要求：另写一份会让“rules 命令看到的 Session”和“traffic 读的缓存”分叉。

### 2.2 准入

顺序固定：

1. state 必须是 `running`，否则 `SESSION_NOT_RUNNING`（与 rules/values/record 同码）。过渡态
   （creating/starting/stopping/killing/needs-recovery）同样不是 running，命令不代为收敛。
2. `Runtime.EnsureHealthy(ctx, sessionId)`：生产实现是 `lifecycle.UseCase.EnsureHealthy`，即
   `session start/stop` 的整条所有权证明链（control 可达、API PID、端口、storage、version、identity
   nonce、capability 基线）。失败原样返回（例如 `SESSION_RUNNING_UNHEALTHY`），本层不发明第二份
   “健康”定义，也不尝试修复、重启或写 state。探测自身的传输失败（超时/连接失败）已在
   `lifecycle` 内按 `ProofDeadline` 预算有界重试一次（见 [session-stop-start.md](session-stop-start.md) §3.3）：
   高负载下一次慢响应不会变成准入失败，而身份不符、漂移、PID 不在仍然立即失败。
3. 探测之后重读 state。若 incarnation 变了，最多再探测一次；第二次仍变则返回 `SESSION_CHANGED`：
   不能拿 A 代的健康结论去读 B 代的缓存。重试成功后返回的快照来自重读后的 state。

**usage 错误先于准入**。过滤语法/上限、`--select`、`--limit`、`--round` 都在命令层校验完毕，再调用
`Scan`/`Read`/`Admit`。本层的 `ValidateTrafficID` 也是纯函数，命令层应在准入之前调用它。

快照 `Run` 固定三件事：`SessionID`、`Incarnation`（= sourceEpoch）、`Port`，外加
`ReqCacheSize`（发现预算用）。`ReqCacheSize` 取 state 里冻结的 `--req-cache-size`；旧 state 缺少该字段时
退回 Whistle 的最小值 600（`lib/util/data-server.js` 的钳位下限），不写死条数。

## 3. 扫描（search 用）

```go
result, err := reader.Scan(ctx, source.ScanOptions{
    Pushdown: compiled.Pushdown(),
    Visit:    func(record capture.Capture) error { /* 求值过滤、维护 top-N */ },
})
```

### 3.1 分页与边界

不下推时：

1. 先发一次 `count=0` 的 endId 探针，把**扫描开始时**的缓存尾部固定下来；空缓存（无 `endId`）直接
   结束，不返回值、也不伪造边界。
2. 从 sentinel cursor `"0"`（`getdata.InitialCursor`）开始逐页发现，读到 `lastId == endId` 就停。
   扫描期间新增的记录因此不会被读到，也不会被说成“本次已覆盖”。

下推时（`Pushdown.Applied`）：把过滤提取出的 URL 必要条件交给 Whistle 的 `url=` 参数，不固定 endId。
停止条件是“本页命中数少于实际页大小”或“`lastId` 缺失”——Whistle 在一次请求里已经扫到当时末尾
（契约 §3）。命中集合是 w2x 命中集合的超集，所以读到的每条候选仍由调用方完整求值。

游标推进一律用 `getdata.NextDiscoveryCursor`，按 `Response.PageSize`（可能被响应上限缩小过）判断
满页，并按 `advanced` 判“没有可推进锚点”；`RequestedCount` 传**这一页实际请求的 count**（不是配置页
大小），`NextDiscoveryCursor` 用它确认 `Response.PageSize ≤ RequestedCount`。

### 3.1.1 发现页大小估算

适配器在单页响应超过 `MaxResponseBytes`（默认 64 MiB）时会把页大小减半重试，但这次减半只对一次 `Do`
有效：如果 `Scan` 每页都用配置页大小（100）请求，就会在每一页重复“100 → 50 → 25”的浪费——Whistle
每页要序列化 100 条正文，实际只用得上 25 条。

因此 `Scan` 自己持有当前页大小 `count`：

- 第一页仍按 `Limits.PageSize`（默认 100）开始；
- 每页之后用 `getdata.NextDiscoveryCount` 按上一页的响应估算下一页：有记录时
  `每条平均字节数 = ⌈响应字节数 ÷ 记录条数⌉`，`下一页 count = ⌊(单次响应上限 ÷ 2) ÷ 平均字节数⌋`，
  再夹到 `[MinDiscoverCount, PageSize]`；上一页没有记录时沿用当前 count；
- 估算偏小时适配器的减半重试仍是兜底；正文变小以后平均字节数随之变小，count 自己涨回上限，不需要
  单独的“逐步放大”逻辑。

目标字节数取“单次响应上限的一半”，与 `getdata.Client` 使用同一份上限配置（不另写常数）：留出的另一半
覆盖信封开销和单条记录远超平均值的情况。这个估算只改变请求的 count，不改变 `ReadBytes` 的含义
（仍只计实际读到的响应）。

### 3.2 发现预算（按记录条数）

预算 = `3 × reqCacheSize + PageBudgetMargin × PageSize` 条记录（默认余量 10 页 × 配置页大小 100 条 =
1000 条）：每次发现响应里 `newIds` 的条数计入本次预算，累计到上限就停止。

- 3 倍是 Whistle 的强制截断阈值（`reqCacheSize` 的 3 倍时截到 2 倍），所以正常扫描不会触顶；
- 预算按记录数而不是页数计，因为每页实际 `count` 由上一页响应估算（§3.1），正文大时可以远小于配置
  页大小。按页折算时，同样一段缓存会因为“页更多”被判成截断——那是把正常扫描误报成 known-gap；
- 余量按“配置页大小 × 余量页数”折算成记录数，只覆盖扫描期间的并发写入；页大小被估算缩小不需要额外
  余量（记录数与页大小无关）；
- 上界仍然成立：只有游标真的推进才会继续翻页，而推进的必要条件是本页至少一条 `newIds`，因此页数不会
  超过“记录预算 + 1”。上游异常时最坏情况和以前同阶，不会无限翻页；
- 触顶时停止，`StopReason = page-budget`，coverage 记 `scan-page-budget`（对外字段与原因值都不变：
  “发现预算用尽”是同一件事，只是计量单位从页变成记录）。此时结果只是缓存里最旧的一段，调用方必须
  把它当成截断，而不是“扫描完成”。

### 3.3 缓存清理与 known-gap

Whistle 对已被清理的 cursor 不报错：`getData` 里 `ids.indexOf` 失败后从保留窗口开头继续，保留窗口是
前缀截断，所以**不会重复、只会缺口**，响应里没有任何缺口字段（契约 §11）。

因此每页请求**之前**（除 sentinel 外）用一次只读的 `composerReqId` 探针确认锚点仍在缓存：

- 探针返回 `composerTime` → 锚点仍在；
- 缺失 → 锚点已被清理，coverage 记 `cursor-missing-during-scan`、`continuity = known-gap`；
- 探针本身失败 → 整次扫描失败。无法证明连续性时不能把失败伪装成“没有缺口”。

已知缺口时**不重读、不跳页**：继续用同一 cursor 链（Whistle 会从保留窗口开头返回），直到边界。代价是
每页多一个小请求；比静默接受一段可能不连续的扫描便宜。毫秒级竞态（清理恰好发生在探针与翻页之间）
仍可能漏检，这与契约 §11 的“未覆盖”一致。

### 3.4 单条记录失败

每页按 `newIds` 的观察顺序（旧→新）逐条：`whistlesource.FromRecord` → `capture.Normalize` → 回调。

- `capture.Normalize` 只有 `$.id`/`$.startTime`/`$.req` 会失败：该条记入 `Skipped` 并跳过，不让一条坏
  记录挡住整页可用流量（ADR 0018 R27 的口径与 `traffic-model.md` §3 一致）。
- 回调返回错误会立即停止扫描并原样返回该错误：本层不吞掉调用方的失败，也不在失败后继续读。
- 回调里的 filter 求值超时/取消同样以错误形式上浮，命令层据此输出 `FILTER_EVALUATION_TIMEOUT` 或
  `CLI_COMMAND_CANCELLED`。

### 3.5 统计与取消

`ScanResult` 给 summary（R25）提供：

| 字段 | 含义 |
| --- | --- |
| `Pages` | 实际发现页数（不含 endId 探针与锚点探针） |
| `ReadBytes` | 从 Whistle 读到的 JSON 实体字节数，含探针响应；**不是**线上流量体积 |
| `Evaluated` | 实际交给回调的条数（下推时小于缓存条数） |
| `Skipped` | 规范化失败被跳过的条数 |
| `PushedDown` | 本次是否下推 URL 条件 |
| `StopReason` | `end-boundary` / `scanned-tail` / `page-budget` |
| `Source` | §5 的 source DTO |

`ReadBytes` 来自 `getdata.Response.BodyBytes`（identity 编码、含信封开销）。响应过大触发页大小减半时，
它只含最后一次成功响应，不含被丢弃的尝试。

取消与超时完全由调用方 `context` 决定：`ctx` 直接传给 get-data 适配器，HTTP 响应体在返回前关闭；本包
不启动 goroutine，因此返回后没有残留读取者或仍在跑的匹配。

### 3.6 源换代

扫描结束后重读 state：`incarnation` 变了（或 state 消失、不再是 running）就返回 `SESSION_CHANGED` 并
丢弃本次结果。只比 incarnation 不比 revision：revision 会因无关写入（例如 Round 指针）递增，把它当换代
会让正常读取随机失败。

## 4. 按 ID 读取（detail/replay 用）

```go
result, err := reader.Read(ctx, trafficID)   // result.Capture / result.Source
```

- 请求形状固定为 `ids=<id>` 且不带 `status`：status 刷新会删掉 url 与该侧 headers（契约 §4），而
  detail/replay 需要完整事实。
- `ids` 回显里存在但 `data` 里没有 → `TRAFFIC_NOT_FOUND`（取代旧的 `LIVE_TRAFFIC_NOT_FOUND`）。不区分
  “从未存在”与“已被清理”：Whistle 没有淘汰账本，声称其中之一就是伪造证据。
- 记录存在但 `capture.Normalize` 失败 → `TRAFFIC_SOURCE_INCOMPLETE`，details 带 `reason:
  record-unusable` 与固定字段 `path`。不用同 URL 的另一条记录顶替，也不伪造空正文。
- 读取结束后同样复核 incarnation，变化返回 `SESSION_CHANGED`。

`ValidateTrafficID` 的规则与 `getdata.NewRefreshRequest` 的 ID 校验一致：非空、≤128 B、不以 `-` 开头
（`-1`/`-2` 是 Whistle 的 startTime 特殊语义）、不含逗号（上游 `ids` 分隔符）、不含控制字符、合法 UTF-8；
否则 `CLI_ARGUMENT_INVALID`（usage，exit 2）。`Read` 自己也会再校验一次，防止其他调用方绕过。

## 5. source DTO 与 coverage

```json
{
  "kind": "whistle-cache",
  "sessionId": "<uuid>",
  "sourceEpoch": "<incarnation>",
  "readStartedAt": "2026-11-04T00:00:00.000Z",
  "readEndedAt": "2026-11-04T00:00:01.000Z",
  "coverage": {
    "scope": "retained-cache",
    "continuity": "unknown",
    "reasonCodes": ["no-eviction-ledger"]
  }
}
```

- `sourceEpoch` 是运行实例的 incarnation ID，不是身份 nonce；同一次读取内固定（不随每页变化）。
- `readStartedAt`/`readEndedAt` 是本工具实际读取的区间（UTC 毫秒），不是设备动作时刻。
- 历史查询**不带** `observationId`：只有观察类命令（`traffic wait`，检查点 4）用它。观察入口
  （[traffic-wait-source.md](traffic-wait-source.md)）通过 `ObservationSource` 构造带 `observationId` 的
  source，字段在历史查询里因为 `omitempty` 整条省略。
- `coverage.scope` 固定 `retained-cache`：只声称“Whistle 当前保留的缓存”，不提供靠现有 API 无法证明的
  全源完整率、保留字节数或 Store revision。

`continuity` 与 `reasonCodes`：

| reasonCode | 触发 | continuity |
| --- | --- | --- |
| `no-eviction-ledger` | 恒有：Whistle 没有淘汰账本 | 不改变 |
| `cursor-missing-during-scan` | 扫描中锚点 cursor 已被清理 | `known-gap` |
| `scan-page-budget` | 扫描触到发现预算（按记录条数）提前停止 | `known-gap` |

`reasonCodes` 按上表顺序输出（固定顺序，便于两个命令对账）。没有已知缺口时是 `continuity: "unknown"`
+ 只有 `no-eviction-ledger`：这只是“无法证明连续”，不等于“证明有缺口”。

## 6. 过滤器接线

`source.Fields(capture)` 返回一个 `filter.Fields`：

- 字段名一一对应（`url`/`domain`/`method`/`status`/`req.headers`/`res.headers`/`req.body`/`res.body`），
  单测遍历 `filter.AllFields` 保证没有漏配；
- 三态一一对应：`capture.FieldAvailable → filter.FieldAvailable`、
  `capture.FieldTruncated → filter.FieldTruncated`（前缀命中仍可证明 true，未命中只能 unknown）、
  其余 → `filter.FieldUnavailable`；
- 取值形状（status 十进制字符串、header 按观察顺序拼行、body 的 replacement decoding）完全由规范化层
  决定，本层只做转换，不复制语义。

`filter` 与 `capture` 的字段集合与三态语义一一对应，因此没有做任何一侧的语义修改。

## 7. 错误码

| code | 类别/退出 | 含义 |
| --- | --- | --- |
| `SESSION_NOT_RUNNING` | operational / 1 | 目标不是 running（复用 rules/values/record 的码） |
| `SESSION_CHANGED` | operational / 1 | 读取期间运行实例换代，结果不能混代 |
| `TRAFFIC_NOT_FOUND` | operational / 1 | 该 ID 不在当前保留缓存里 |
| `TRAFFIC_SOURCE_INCOMPLETE` | operational / 1 | 记录存在但不足以构成 capture（`reason: record-unusable`） |
| `CLI_ARGUMENT_INVALID` | usage / 2 | traffic-id 形状非法（不是准入错误） |
| `SESSION_TARGET_REQUIRED` / `SESSION_NOT_FOUND` | operational / 1 | 由目标解析复用返回 |
| `SESSION_RUNNING_UNHEALTHY` 等 | operational / 1 | 由 `EnsureHealthy` 原样返回 |
| `WHISTLE_GET_DATA_*` | operational / 1 | get-data 适配器失败，原样保留 reason/path |
| `CLI_COMMAND_CANCELLED` | operational / 1 | 调用方取消（含适配器的 cancelled） |

## 8. 生产装配

`internal/app/trafficdeps`：

- `New(home, envLookup)` 复用 `configdeps.New` 的同一条链：`Targets`（AmbientTargets）、`States`
  （`session.Repository`）、`Runtime`（lifecycle `EnsureHealthy` 的只读端口），因此目标解析与健康判据不会
  与 rules/record 命令分叉；
- 新增 `GetData`：为控制端口构造 `getdata.Client`（只允许 `http://127.0.0.1:<port>`，默认时限与 64 MiB
  响应上限）。每次调用新建客户端，不复用其他实例的连接；
- 新增 `Composer`：为 replay 的控制端口构造 `composer.Client`（同样只允许 `http://127.0.0.1:<port>`，
  默认 30s 总时限与 wire/decoded 各 64 MiB）。它只构造传输端口，不做完整性校验或 effect-unknown 映射，
  那些属于 `internal/commands/traffic`；
- `Limits` 固定 `source.DefaultLimits()`（页大小 100、余量 10、`capture.DefaultLimits()`）。

装配测试用真实构造函数走到每个关键依赖的第一次调用：无目标的 `Admit` 返回 `SESSION_TARGET_REQUIRED`、
不存在的 Session 让 `EnsureHealthy` 返回 `SESSION_NOT_FOUND`、`ReadState` 返回 `(nil, nil)`、端口 1 上
的 get-data 客户端返回 `WHISTLE_GET_DATA_*` 失败、Composer 客户端向端口 1 重放返回
`WHISTLE_COMPOSER_*` 失败。真实 Session 与健康成功分支留给集成用例。

## 9. 验证与未覆盖

单测（`internal/traffic/source`，假 get-data 端口，无需绑定端口）：不下推读到 endId、下推页未满、下推
`lastId` 缺失、发现预算、cursor 被清理后的 known-gap 与续读游标链、空缓存、回调错误提前停止、context
取消、单条记录规范化失败被跳过、源换代（扫描/读取/准入）、按 ID 找不到、记录不可用、traffic-id 校验、
source DTO 的 JSON 形状（且不含 `observationId`）、字段接线三态与 `filter` 真实求值。

集成（`//go:build integration && unix`，真实 Whistle 2.10.9 + 隔离 HOME/`WHISTLE_PATH` + 本地 fixture）：
经代理发三条请求后全量扫描读到三条并停在 endId、带下推只读到命中两条、按 ID 读取一条与扫描结果一致、
stopped 目标的准入返回 `SESSION_NOT_RUNNING`。

未覆盖 / 已知限制：

- 集成用例的 Session state 是夹具：`session new` 的真实生命周期装配属于检查点 1 的集成用例，这里只
  验证源层行为（真实 get-data + 真实规范化 + 真实分页）；
- 锚点探针与翻页之间的毫秒级清理竞态可能漏检（契约 §11 同样未覆盖）；
- `ReadBytes` 是响应字节数，不折算压缩、不含被页大小减半丢弃的尝试；
- `scan-page-budget` 的余量（10 页，按配置页大小折算成 1000 条记录）是工程默认，不是契约常量；
  真实负载若证明不够，只改 `source.DefaultLimits()` 一处。
