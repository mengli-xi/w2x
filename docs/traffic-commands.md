# Traffic 命令层：search、wait、detail 与 replay

实现：`internal/commands/traffic`（生产装配在 `internal/app/trafficdeps`，Composer 适配器在
`internal/whistle/composer`）。

状态：`traffic search`（检查点 3 / WP5）、`traffic detail`（WP6）、`traffic replay`（WP7）与
`traffic wait`（检查点 4 / WP5）已实现并注册。本文写四个 leaf 的契约与共用约定。

权威顺序：[ADR 0019](adr/0019-checkpoint4-traffic-wait.md)（wait）/[ADR 0018](adr/0018-checkpoint3-traffic-query.md)
R25–R27 → [COMMANDS.md](COMMANDS.md) §1.3/§2/§3/§4/§5 → 本文 → [traffic-source.md](traffic-source.md) /
[traffic-model.md](traffic-model.md) / [traffic-filter.md](traffic-filter.md) /
[traffic-observe.md](traffic-observe.md) / [traffic-wait-source.md](traffic-wait-source.md)。
与 ADR 冲突时以 ADR 为准。

## 1. 职责与注册面

| 本包负责 | 本包不负责 |
| --- | --- |
| Cobra flag 适配与 usage 校验顺序 | 目标解析、准入、健康探测（`internal/traffic/source`） |
| `--select` 默认值选择与保序去重（调用 `projection.Resolve`） | 规范化、完整性、投影形状、单 item 降级（`internal/traffic/{capture,projection}`） |
| search 的有界 top-N、summary 组装与合计输出预算 | 按边界扫描 Whistle 缓存（`source.Reader.Scan`） |
| wait 的 ready/summary/end 帧、观察者状态文件接线与 warning 聚合 | 观察状态机、轮询、R29 故障检测（`internal/traffic/{observe,wait}`） |
| detail 的 traffic-id 形状校验（`source.ValidateTrafficID`）与 unary envelope | 按 ID 读取 Whistle 缓存（`source.Reader.Read`） |
| replay 的完整性校验、投影选择、effect-unknown 映射与 unary envelope | Composer HTTP 交互、回包形状解析与字节上限（`internal/whistle/composer`） |
| 过滤表达式编译与求值编排、warning 聚合、text 头尾行 | 过滤 DSL 与正则预算本身（`internal/traffic/filter`） |

```text
w2x traffic search [filter] [--select <field> ...] [--limit <count>]
w2x traffic wait <filter> [--select <field> ...] [--count <count>] [--timeout <duration>]
w2x traffic detail <traffic-id> [--select <field> ...]
w2x traffic replay <traffic-id> [--select <field> ...] [--no-wait]
```

descriptor 固定 `traffic.search` / `traffic.wait` / `traffic.detail` / `traffic.replay`，都是
`dataVersion: 2`（COMMANDS §2.3：Whistle cache 来源与观察语义）。search 是可收集 stream（默认 JSON
聚合，NDJSON/text 均可用）；wait 是观察 stream（默认 NDJSON，拒绝显式 JSON，`Handler.Prepare` 把
ready 推迟到准备完成之后）；detail 与 replay 是 unary（默认 JSON，`--format text` 可用，显式 NDJSON
由框架拒绝：`CLI_FORMAT_UNSUPPORTED`，usage，exit 2）。`cmd/w2x/spec.go` 通过
`traffic.Modules(traffic.DefaultDeps())` 一次性注册四个 leaf，命令列表由本包唯一维护：
`Deps.Resolve` 返回同一个源层端口（`Scan` + `Read` + `Admit`），search/detail/replay 因此共用同一套
目标解析与准入链，不会对同一个 Session 得出两种健康结论；`Deps.Wait` 组装观察入口（复用同一套
`source.Admit` 与健康探测链），`Deps.Observers` 注册观察者状态文件，`Deps.Composer` 只为 replay
构造 Composer 端口。

## 2. 共用规则

1. **`--round` 先于其他所有校验**。四个 traffic leaf 都注册 `--round`，只为了在命令层明确拒绝：只要
   该 flag 出现（含 `--round=""`）就返回 usage `TRAFFIC_ROUND_UNSUPPORTED`，details 为
   `{"option":"--round"}`，附一条 diagnostic hint，不构造依赖、不解析目标、不回退 Session 缓存、不返回
   假空集合。Round 只是规则激活账本，没有独立流量源（ADR 0017 R22 / ADR 0018 R27）。
2. **usage 错误全部先于 Session 准入**。顺序：`--round` → 各自的参数校验（search：`--limit` →
   `--select` → 过滤表达式；wait：`--count` → `--timeout` → `--select` → 过滤表达式；detail：
   traffic-id 形状 → `--select`；replay：traffic-id 形状 → `--no-wait`/`--select` 冲突 →
   `--select`）→ 才 `Resolve()`/`Wait()` 生产依赖并读取。非法参数不会触碰 Session state、锁或
   Whistle，也不会暴露“目标是哪个 Session”。
3. **`--select` 是可重复字符串数组**，校验使用 `projection.Resolve`（replay 用
   `projection.ResolveReplay`）这个纯函数。显式 `--select` 完全替换默认预设；重复字段按首次出现保序
   去重；未知值返回 `PROJECTION_FIELD_UNKNOWN`（details 带 `field` 与 `supported`），`matchedRules`
   作为 `rules` 的历史别名只对 search/detail/wait 生效。
4. **输出格式沿用框架**：`--format > W2X_FORMAT > 命令类型默认值`，`--pretty` 只用于 JSON。unary
   （detail、replay）不接受 NDJSON；可收集 stream（search）默认 JSON 聚合；观察 stream（wait）默认
   NDJSON、拒绝 JSON（COMMANDS §2.2）。
5. **命令层不复制源层语义**：source DTO、`state`、`completeness`、`selected` 形状都由 `source` /
   `capture` / `projection` 决定。query 类 warning 由 `warnings.Aggregate(..., countScope)` 从实际输出的
   capture 聚合（search 口径 `matched-distinct-traffic-id`，detail 是 `detail-item`）；replay 的 warning
   只描述本次响应（口径 `replay-response`），因为它没有第二次 capture 可聚合。

## 3. `traffic search`

### 3.1 参数

| 参数 | 契约 |
| --- | --- |
| `[filter]` | 可选的过滤表达式（语法见 [traffic-filter.md](traffic-filter.md) §1）。省略时匹配全部 capture，此时不做任何求值、也不下推。含空格、`&&`、`||`、括号的表达式必须整体 shell-quoted。位置参数最多一个，显式空串不是“省略”而是语法错误。 |
| `--select <field>` | 可重复。search 默认投影 `summary`；允许字段为闭合集合 `summary url timing req.headers req.body res.headers res.body rules`。 |
| `--limit <count>` | 默认 `50`，只接受 canonical 十进制 `1`–`500`。空值、`0`、负数、前导零（`007`）、小数、指数、符号、空白、`>500` 都返回 usage `CLI_ARGUMENT_INVALID`（`details.option: "--limit"`），**不 clamp**、不 trim。它只限制返回条数，不是扫描范围。 |
| `--round <id>` | 注册但一律拒绝：usage `TRAFFIC_ROUND_UNSUPPORTED`、exit 2。 |

### 3.2 扫描与下推（R25）

- **全量扫描**，必须读到缓存末尾：Whistle 只能从旧往新翻页，提前停止得到的会是缓存里**最旧**的一段。
- 没有过滤表达式时按 endId 边界扫描；有过滤时若过滤里存在可证明的 URL/域名**必要条件**，就把它交给
  Whistle 的 `url=` 先筛（提取规则与超集证明见 [traffic-filter.md](traffic-filter.md) §5）。Whistle 的命中
  集合是 w2x 命中集合的超集，**每条候选仍由 w2x 完整求值**，所以结果不依赖下推，只减少传输的正文。
- 规范化失败的记录（缺 id/startTime/req）由源层跳过并计数；它们不进 `scannedCount`。跳过条数不进入
  summary（见 §6 的已知限制）。
- 结果顺序固定 `startedAt DESC`，时间相同按 `trafficId` 字典序**降序**（稳定 tie-break）。首版没有
  `--order`。
- 命令层只维护大小为 `--limit` 的有界 top-N：不累积全部匹配项。每个 matched 候选按已解析的 `--select` 立即投影，top-N 只保留投影后的 item 与 warning 聚合需要的标量事实，未选中的正文/headers 不留在进程里。
  `matchedCount`/`truncated` 仍来自全量求值，不靠提前停止伪造结论。
- 规范化时间戳是固定格式 UTC 毫秒，因此排序用字符串比较即可，不需要逐条解析时间。
- 扫描期间 cursor 被清理或触到发现预算（按记录条数）时，`source.coverage` 记 `cursor-missing-during-scan` /
  `scan-page-budget` 且 `continuity: known-gap`（traffic-source.md §5）。

### 3.3 过滤预算（R26）

正则与子串都在 w2x 进程内求值。search 的预算 **5s** 是**累计求值时间**：`runSearch` 为整次扫描建一份
`filter.EvaluationBudget`，`filter.EvaluateWithBudget` 在每个谓词开始匹配之前累计并检查，用尽返回
`FILTER_EVALUATION_TIMEOUT`（operational，exit 1），**不输出部分结果**；取消返回
`CLI_COMMAND_CANCELLED`。get-data 的读取、JSON 解码、规范化与投影都不计入预算——预算不是扫描开始时设的
墙钟截止，所以 500 条 1 MiB 正文这类慢读取不会让子串 search 也报超时。截止检查仍在字段之间，最坏超出一个
字段的求值时间。search 没有整体墙钟上限：I/O 由 get-data 适配器自己的超时档位约束。求值不启动 goroutine，
返回后没有残留匹配工作。

### 3.4 计数含义

| 字段 | 含义 |
| --- | --- |
| `scannedCount` | w2x **实际求值**的条数。下推时小于缓存条数（只求值 Whistle 返回的候选），不下推时等于交给回调的规范化记录数（不含规范化失败被跳过的记录）。**不**表示缓存总条数。 |
| `matchedCount` | 过滤结果为 `true` 的条数。`unknown` 不算匹配（字段不可用/只有前缀），它只进 `filterDiagnostics`。 |
| `returnedCount` | 入选 top-N 并输出的条数，`<= --limit`；失败的投影降级仍算返回。 |
| `truncated` | `matchedCount > returnedCount`，即“有匹配因为 `--limit` 没有返回”。它不描述扫描覆盖面——覆盖面只看 `source.coverage`。 |

同一 `trafficId` 且同一 `startedAt` 的重复记录（分页边界重叠）只保留一份，因此 `returnedCount` 与调用方
看到的条数恒等。

### 3.5 输出

成功 stream 恰好有 `returnedCount` 条 traffic item 加**一条** summary item，summary 永远在最后且永远
存在（零匹配时 `data` 里只有 summary）。

traffic item：

```json
{
  "itemType": "traffic",
  "traffic": {
    "trafficId": "<opaque-id>",
    "source": {"kind": "whistle-cache", "sessionId": "<uuid>", "sourceEpoch": "<incarnation>",
               "readStartedAt": "2026-11-04T00:00:00.000Z", "readEndedAt": "2026-11-04T00:00:01.000Z",
               "coverage": {"scope": "retained-cache", "continuity": "unknown",
                            "reasonCodes": ["no-eviction-ledger"]}},
    "state": "complete",
    "completeness": {"complete": true, "reasons": []},
    "selected": {"summary": {"method": "POST", "url": "https://example.test/login", "status": 500,
                             "clientIp": null, "startedAt": "2026-11-04T00:00:01.000Z",
                             "endedAt": "2026-11-04T00:00:01.100Z", "durationMs": 100}}
  }
}
```

summary item：

```json
{
  "itemType": "summary",
  "summary": {
    "scannedCount": 120,
    "matchedCount": 3,
    "returnedCount": 3,
    "truncated": false,
    "pushdown": {"applied": true, "field": "url", "url": "/api/login", "reason": null},
    "readBytes": 48213,
    "source": {"kind": "whistle-cache", "...": "同 traffic item 的 source"},
    "completeness": {"complete": true, "reasons": []},
    "filterDiagnostics": {"unknownCount": 0, "unknownByField": {}}
  }
}
```

summary 字段：

| 字段 | 含义 |
| --- | --- |
| `pushdown` | 本次是否把 URL 条件交给 Whistle。`applied: true` 时 `field` 是 `url`/`domain`、`url` 是真正交给 `url=` 的小写 ASCII 子串、`reason` 为 `null`；`applied: false` 时 `field`/`url` 为 `null`，`reason` 是 [traffic-filter.md](traffic-filter.md) §5.2 的闭合原因码（`disjunction`、`regex-pattern`、`empty-needle`、`case-folding`、`no-url-substring`）。**没有过滤表达式时三者都是 `null`**：没有需要下推的条件，也不伪造原因码。 |
| `readBytes` | 从 Whistle 读到的 JSON 实体字节数（含 endId/锚点探针响应），**不是**线上流量体积，也不含被页大小减半丢弃的尝试。 |
| `source` | 本次读取的源引用与覆盖范围；历史查询没有 `observationId`。`sourceEpoch` 是运行 incarnation，不是身份 nonce。 |
| `completeness` | 保留项的 completeness `reasons` 并集；`complete` 要求所有保留项完整**且** `source.coverage.continuity` 不是 `known-gap`。已知缺口时 `complete: false` 但 `reasons` 可能为空——原因在 `source.coverage`（闭集合里没有表达“扫描跨度不连续”的 capture reason，ADR 0018 R27 删掉了 `cursor-gap`）。 |
| `filterDiagnostics` | 最终结果为 `unknown` 的求值次数与字段分布，字段顺序固定为 `url/domain/method/status/req.headers/res.headers/req.body/res.body`；`unknownByField` 永远是对象（无 unknown 时是 `{}`）。它不改变 `completeness`，也不把 unknown 当匹配。 |

`metadataIssues` 在存在时出现在 traffic item 上，且不受 `--select` 影响（traffic-model.md §5.2）。聚合
warning **不在** summary 内：它按框架契约进 JSON envelope 的 `warnings` 与 NDJSON `end` 帧，`countScope`
为 `matched-distinct-traffic-id`，聚合口径是入选 top-N 的 matched 集合（见 §6）。

NDJSON 帧序：`start` → traffic item × `returnedCount` → `summary` → `end`（`meta.count` = items 总数，
`itemStreamComplete: true`，`warnings` 在 `end` 帧）。命令在扫描、过滤、投影与字节计量全部完成之后
才开始 Emit，因此开始输出后不会再有致命失败：失败要么发生在第一帧 item 之前（failed `end`），要么是
输出写入本身失败。

text 输出逐项渲染，行顺序固定（便于快照与 diff）：

```text
Traffic: <trafficId>
State: complete
Source: whistle-cache <sessionId> <sourceEpoch>
summary:
{ 两空格缩进的 selected 投影，顺序 summary/url/timing/request/response/matchedRules }
Metadata issues: [...]          # 仅在该 item 有 metadata issue 时出现
Completeness: complete
Summary: <returned>/<matched> matching items returned
Scanned: <scannedCount>
Truncated: false
Pushdown: applied field=url url="/api/login"
Read bytes: 48213
Source: whistle-cache <sessionId> <sourceEpoch>
Coverage: retained-cache continuity=unknown reasons=no-eviction-ledger
Completeness: complete
Filter diagnostics: unknown=0
```

`Pushdown` 行的三种形态：`applied field=<field> url="<needle>"`、`not applied (<reason>)`、`not applied`
（没有过滤表达式）。有 reasons 时 `Completeness:` 行追加 ` (reason1, reason2)`。text 只用于人工查看，
机器消费请用 JSON/NDJSON。

## 4. `traffic detail`

### 4.1 输入与投影

| 项目 | 契约 |
| --- | --- |
| 位置参数 | 恰好 1 个 opaque `traffic-id`（用 `--` 分隔以 `-` 开头的值） |
| 默认投影 | `summary timing req.headers res.headers rules`，**不含** `req.body`/`res.body` |
| 允许字段 | `summary/url/timing/req.headers/req.body/res.headers/res.body/rules`（`matchedRules` 为别名） |
| 读取方式 | `source.Reader.Read(ctx, id)`：`ids=<id>`、不带 `status`、按 ID 精确读取 |
| 会话目标 | 与 rules/values/record 同一规则：`W2X_SESSION` > 最近 workspace attachment |

默认投影刻意不含正文：详情命令不应该在 Agent 只想看终态和命中规则时输出敏感大字段。需要正文时必须
显式 `--select req.body`/`res.body`，且一次显式 `--select` 会替换全部默认项。

**默认不输出不等于没有读取**：`source.Reader.Read` 固定发 `ids=<id>` 且不带 `status`（status 刷新会
删掉 url 与该侧 headers，见 traffic-source.md §4），所以 Whistle 会把两侧正文随记录一起传回，只是命令
不把它们投影进 `selected`。

`selected` 形状由 `internal/traffic/projection` 决定（未选择的键省略而不是 `null` 占位；response 尚不存在时
显式选择的 `res.headers`/`res.body` 返回 `unavailable` 事实）。命令层只负责选择哪些字段，不重新解释形状。

### 4.2 读取与错误语义

| 情况 | 结果 |
| --- | --- |
| traffic-id 为空、超过 128 B、以 `-` 开头、含逗号/控制字符或非法 UTF-8 | usage `CLI_ARGUMENT_INVALID`，exit 2（准入之前） |
| 未传 `--round` 但显式传了非法 `--select` | usage `PROJECTION_FIELD_UNKNOWN`，exit 2（准入之前） |
| 出现 `--round` | usage `TRAFFIC_ROUND_UNSUPPORTED`，exit 2（先于上面两项） |
| 目标不是 running | `SESSION_NOT_RUNNING`，exit 1 |
| 身份/健康探测失败 | `EnsureHealthy` 的具体错误原样返回，exit 1 |
| ID 形状合法但不在保留缓存里 | `TRAFFIC_NOT_FOUND`，exit 1；**不**按同 URL 找另一条记录，也不区分“从未存在”与“已被清理” |
| 记录存在但不足以构成 capture | `TRAFFIC_SOURCE_INCOMPLETE`（`reason: record-unusable` + 固定 `path`），exit 1 |
| 读取期间运行实例换代 | `SESSION_CHANGED`，exit 1 |
| 在途或字段不完整 | **成功**（exit 0）：返回已有事实与 `state`/`completeness` |

在途/不完整不是业务失败。`in-flight` 记录的 `completeness` 是 `{complete:false, reasons:[]}`：没有已知
字段损失，但也不能反推成 complete（`traffic-model.md` §3.1）。Whistle 丢弃的正文按 WP2 规则报
`unavailable` + `body-missing`，命令不重读、不等待，也不伪造空正文。

### 4.3 单 item 降级

输出 item 先按 `projection.BoundItem(item, projection.DefaultItemBytes)` 计量（默认 16 MiB，含
`itemType/traffic` wrapper）。超限时返回只含 `trafficId/source/state/completeness/metadataIssues` 的最小项
（`selected: {}`），`completeness` 追加 `projection-limit`，并聚合一条
`TRAFFIC_PROJECTION_TRUNCATED` warning（`countScope: detail-item`、`affectedCount`）。命令仍然成功：字段太多
装不下是记录事实的限制，不是 usage 错误，因此不会出现 `CLI_ITEM_LIMIT_EXCEEDED`。

框架层的 `MaxItemBytes` 设为 64 MiB，只用于拦住明显失控的
输出：单 item 预算已经是 16 MiB，`--pretty` 缩进还会让字节数略微增加。

### 4.4 输出

JSON data 是 `projection.Item`：

```json
{
  "trafficId": "<opaque-id>",
  "source": {
    "kind": "whistle-cache",
    "sessionId": "<uuid>",
    "sourceEpoch": "<incarnation>",
    "readStartedAt": "2026-11-04T00:00:02.000Z",
    "readEndedAt": "2026-11-04T00:00:02.100Z",
    "coverage": {
      "scope": "retained-cache",
      "continuity": "unknown",
      "reasonCodes": ["no-eviction-ledger"]
    }
  },
  "state": "complete",
  "completeness": { "complete": true, "reasons": [] },
  "selected": {
    "summary": { "method": "POST", "url": "https://example.test/login", "status": 200 },
    "timing": { "startedAt": "2026-11-04T00:00:01.000Z", "endedAt": "2026-11-04T00:00:01.100Z", "durationMs": 100, "phases": [] },
    "request": { "headers": { "headers": { "state": "available", "entries": [], "truncated": false }, "trailers": { "state": "available", "entries": [], "truncated": false } } },
    "response": { "headers": { "headers": { "state": "available", "entries": [], "truncated": false }, "trailers": { "state": "available", "entries": [], "truncated": false } } },
    "matchedRules": []
  }
}
```

历史查询**不带** `observationId`：只有 `traffic wait`（检查点 4）在自己的层里追加它。`metadataIssues` 在存在
时必须带出，且不受 `--select` 影响。`source.coverage` 只声称“Whistle 当前保留的缓存”，`continuity:
"unknown"` 不等于“证明有缺口”。

text 格式的头部顺序固定：

```text
Traffic: <trafficId>
State: <state>
<每个已选投影块的 field: + 两空格缩进 JSON>
Metadata issues: [...]        # 仅有归因时输出
Source: whistle-cache
Completeness: complete|incomplete
```

## 5. `traffic replay`

### 5.1 参数与校验顺序

| 参数 | 契约 |
| --- | --- |
| `<traffic-id>` | 恰好 1 个 opaque ID（用 `--` 分隔以 `-` 开头的值）；形状校验与 detail 相同（`source.ValidateTrafficID`） |
| `--select <field>` | 可重复。默认 `res.headers res.body`；允许字段是闭合集合 `summary res.headers res.body`。显式值完全替换默认项，重复按首次出现保序去重。最小 source identity（`sourceTrafficId` 与 `source`）与 `statusCode` 始终保留，不受 `--select` 影响 |
| `--no-wait` | 只等 dispatch ack。与 `--select` 同时出现返回 usage `REPLAY_SELECT_REQUIRES_WAIT`（details `{"option":"--select"}`） |
| `--round <id>` | 注册但一律拒绝：usage `TRAFFIC_ROUND_UNSUPPORTED`、exit 2 |

校验顺序固定：`--round` → traffic-id 形状 → `--no-wait`/`--select` 冲突 → `--select` 字段集合 →
才 `Resolve()` 并读取。全部 usage 错误都在 Session 准入之前，不会构造 get-data/Composer 客户端。

### 5.2 读取、完整性与发送前复核

1. `source.Reader.Read(ctx, traffic-id)` 读取**一条**记录：找不到是 `TRAFFIC_NOT_FOUND`，记录不足以
   构成 capture 是 `TRAFFIC_SOURCE_INCOMPLETE`（`reason: record-unusable`）。
2. 完整性校验是纯函数，失败返回 `TRAFFIC_SOURCE_INCOMPLETE` + `details.reason`，**绝不调用 Composer**：

   | reason | 拒绝条件 |
   | --- | --- |
   | `method` | method 缺失、不是 RFC 7230 token 或超过短字符串上限 |
   | `url` | URL 缺失或不是带 host 的 http/https 绝对 URL。CONNECT 隧道记录是 `<host>:<port>`，因此不能重放 |
   | `request.headers` | 请求 headers `unavailable` 或 `truncated`；name 不是 token；value 含 CR/LF（header 注入） |
   | `request-content-encoded` | 任一请求 header 是 `Content-Encoding`，不论值（见下） |
   | `request.body` | 正文是 `truncated`/`invalid-base64`/`unavailable`；`available` 时 `len(bytes) != storedBytes != totalBytes`；`empty` 声明了非零字节；`absent` 却带 payload 或长度 |
   | `composer-method-body-unsupported` | GET/HEAD/OPTIONS/CONNECT 带非空字节正文 |

   三种可重放正文的发送方式：`available` 按原字节；`empty` 发显式零长度（`body:""` + `base64:""`）；
   `absent` 省略 `body`/`base64`。不重新编码、不补默认 body、不从元信息推测正文。

   **Content-Encoding 是硬拒绝**：Whistle 2.10.9 记录请求体前会先解压（`contracts/whistle-2.10.9-composer.md`
   §4）。解压成功时缓存里只有解压后的字节，magic 不匹配时是原样字节，解压失败时只剩错误栈；三种情况
   都没有线上原始压缩字节。重放它们必然改变请求内容，所以统一拒绝。用 Composer 的 `isGzip` 重新压缩
   属于明确非目标（ADR 0018 工程默认）。
3. 发送前再调用一次 `Reader.Admit`：重新证明 Session 仍 running、健康探测通过，并取得固定运行快照
   （sessionId/incarnation/port）。若与第 1 步读到的 `source.sessionId`/`source.sourceEpoch` 不是同一代，
   返回 `SESSION_CHANGED`，不把请求发给可能已被复用的端口。
4. **只有 POST 之前可以取消**：取消返回 operational `CLI_COMMAND_CANCELLED`，且没有发出请求。POST 之后
   的取消、超时与失败都按 effect-unknown 处理，不能伪装成“未发送”。

### 5.3 发送与 effect-unknown

Composer payload 字段：`url`、`method`、`headers`（永远是字符串）、`body`/`base64`（仅在有正文时）、
`needResponse`（wait 模式）、`noStore:true`、`enableProxyRules:true`、`useH2:false`。`headers` 必须是
字符串才能进入 Whistle 的 composer 历史判断，`noStore` 才真正生效；`enableProxyRules` 让重放经过
Session 自己的代理，Session 与 active Record 规则照常作用。目标侧看到的来源 IP 是 **127.0.0.1**，
按原始客户端 IP 写的规则效果会不同。

适配器只发送 `POST /cgi-bin/composer`，单次总时限（默认 30s）覆盖 POST、读完响应体与清理。回包按
`contracts/whistle-2.10.9-composer.md` §2 的六种形状解析：

| 形状 | 处理 |
| --- | --- |
| wait 完整回包 | `statusCode` + headers/trailers（含 `rawHeaderNames`）+ `base64` |
| no-wait ack | `{"ec":0}`；只返回 dispatch ack，请求仍然真实发出 |
| 2 MiB 提前回包 | base64 解码后超过 2 MiB 时只证明前缀：`state:"truncated"`、`totalBytes:null`，并产生 body 截断 warning |
| Whistle 渲染的 502 HTML 页 | 当作**正常回包**返回 `statusCode:502` 与页面正文；`502` 不等于 composer 报错 |
| `headers:''` + 错误栈 `body` | headers/trailers 为 `unavailable`，错误栈作为响应正文返回 |
| CONNECT 精简回包 | 只有 `statusCode` 与 headers；正文 `absent`，trailers `unavailable` |

wire 与解码后各有独立字节上限（默认各 64 MiB），超限返回 `TRAFFIC_ADAPTER_LIMIT_EXCEEDED`。响应正文
再按 capture 的 3 MiB 上限裁剪，复用 WP2 的 body 投影与截断语义。

失败映射：

| 适配器原因 | 结果 |
| --- | --- |
| `adapter-limit-exceeded` | operational `TRAFFIC_ADAPTER_LIMIT_EXCEEDED`，details 带 `reason`/`path`/`sessionId`/`sourceTrafficId` |
| `configuration-invalid` / `request-invalid` | internal `CLI_INTERNAL_ERROR`（应用层校验与适配器不一致，是内部错误） |
| timeout / 连接失败 / HTTP 错误 / 回包无法解析 / POST 后取消 | operational `REPLAY_EFFECT_UNKNOWN`，details 带 `reason`、`path`、`recoveryRequired:true` 与一条 diagnostic hint |

`REPLAY_EFFECT_UNKNOWN` 表示请求**可能已经生效**：命令不自动重试，不输出任何成功事实，Agent 必须先
核对目标侧效果再决定是否再次授权重放。

### 5.4 输出

wait 模式 data：

```json
{
  "mode": "wait",
  "dispatched": true,
  "sourceTrafficId": "<opaque-id>",
  "source": {"kind": "whistle-cache", "sessionId": "<uuid>", "sourceEpoch": "<incarnation>",
             "readStartedAt": "2026-11-04T00:00:02.000Z", "readEndedAt": "2026-11-04T00:00:02.100Z",
             "coverage": {"scope": "retained-cache", "continuity": "unknown",
                          "reasonCodes": ["no-eviction-ledger"]}},
  "request": {"method": "POST", "url": "https://example.test/login"},
  "statusCode": 202,
  "response": {
    "headers": {"headers": {"state": "available", "entries": [], "truncated": false},
                "trailers": {"state": "available", "entries": [], "truncated": false}},
    "body": {"state": "available", "encoding": "utf8", "data": "{\"ok\":true}",
             "contentType": "application/json", "storedBytes": 11, "totalBytes": 11}
  }
}
```

no-wait 模式 data 只有 `mode:"no-wait"`、`dispatched:true`、`sourceTrafficId` 与 `source`；没有
`request`/`statusCode`/`response`，因为它们并不存在。

`response` 是可选投影：`res.headers` 同时给 headers 与 trailers 两个 block，`res.body` 复用 WP2 的
body 投影（utf8/base64、storedBytes/totalBytes、截断事实）。只选 `summary` 时整个 `response` 键省略。

截断事实通过 warning 表达，`countScope` 固定 `replay-response`：响应 header block 被裁剪
（`TRAFFIC_HEADERS_TRUNCATED`）、正文被裁剪或 2 MiB 提前回包（`TRAFFIC_BODY_TRUNCATED`）、以及单 item
超预算降级（`TRAFFIC_PROJECTION_TRUNCATED`）。降级只省略 `response` 这个可选部分（预算
`Limits.ReplayItemBytes`，默认 16 MiB），保留 `mode/dispatched/source/request/statusCode` 并让命令成功：
已经发生的效果不能因为投影装不下被改写成失败。

命令**不返回新的 trafficId**。重放的请求会以 `fc:1` 进入 Whistle 缓存，但把它当成输出会让 Agent 误以为
那是一条新的、独立的观察结果；需要时用 `traffic search`/`detail` 重新查询。

text 格式：

```text
Replay: wait|no-wait
Dispatched: true
Source traffic: <trafficId>
Source: whistle-cache <sessionId> <sourceEpoch>
Request: <method> <url>        # 仅 wait
Status: <statusCode>           # 仅 wait
response:                      # 仅 wait 且选择了响应投影
<两空格缩进的 response JSON>
```

### 5.5 错误码

见 §7。replay 专有的是 `REPLAY_SELECT_REQUIRES_WAIT`、`TRAFFIC_ADAPTER_LIMIT_EXCEEDED` 与
`REPLAY_EFFECT_UNKNOWN`；其余复用源层、Session 与投影码。

## 6. `traffic wait`

wait 是观察 stream：准备阶段完成后写 ready，只看 ready 之后出现在 Whistle 缓存里的新请求。状态机、
轮询与 R29 故障检测分别在 [traffic-observe.md](traffic-observe.md) 与
[traffic-wait-source.md](traffic-wait-source.md)，本节只写命令层的输入与输出契约。

### 6.1 参数

```text
w2x traffic wait <filter> [--select <field> ...] [--count <count>] [--timeout <duration>]
```

| 参数 | 契约 |
| --- | --- |
| `<filter>` | **必填**过滤表达式（语法见 [traffic-filter.md](traffic-filter.md) §1）。显式空串是语法错误，不是“匹配全部”。含空格/`&&`/`||`/括号时必须整体 shell-quoted。 |
| `--select <field>` | 可重复。默认投影 `summary`；允许字段与 search 相同的闭合集合，`matchedRules` 是 `rules` 的别名。显式值完全替换默认项，重复按首次出现保序去重。 |
| `--count <count>` | 默认 `1`，只接受 canonical 十进制 `1`–`500`；空值、`0`、前导零、符号、小数、指数与超限都是 usage `CLI_ARGUMENT_INVALID`（`details.option: "--count"`），不 clamp。它是 distinct 目标数：同一 trafficId 不重复计数。 |
| `--timeout <duration>` | 默认 `30s`，只接受正整数加 `s`/`m`/`h` 单位（`1s`–`24h`）；`30`、`1.5s`、`0s`、`25h`、`1h30m`、`30S` 都是 usage `CLI_ARGUMENT_INVALID`（`details.option: "--timeout"`）。从 ready 起单调计时，匹配到目标不重新申请整段预算。 |
| `--round <id>` | 注册但一律拒绝：usage `TRAFFIC_ROUND_UNSUPPORTED`、exit 2（先于其它校验）。Round 不拥有流量。 |
| `--new` | **不注册**（ADR 0019 R35）。传了按未知参数报 usage `CLI_UNKNOWN_OPTION`、exit 2；wait 只看 ready 之后的新请求，没有“也匹配已有缓存”的模式。 |

### 6.2 输出帧

默认 NDJSON；`--format text` 可用；显式 JSON（含 `W2X_FORMAT=json`）返回
`CLI_FORMAT_UNSUPPORTED`（usage，exit 2）。帧序固定：

```text
start                      # 准备成功之后才写；准备失败时 stdout 一帧都没有
item  ready                # 唯一握手，写完立即对消费者可见
item  traffic × N          # 终态可交付顺序，逐条流式输出
item  summary              # 只在正常结束（matched 或 timeout）时出现
end   ok:true              # count/partial:false/itemStreamComplete:true
```

ready 的 data 是 `{"itemType":"ready", mode:"traffic", observationId, sessionId, sourceEpoch,
readyAt, boundaryKind}`。`boundaryKind` 为 `whistle-end-id` 或 `empty`（整段缓存为空）；不暴露身份
nonce、collector token 或过滤表达式原文。

traffic item 的 `traffic` 与 search 同形状；`observation` 与 `itemType`、`traffic` 同级，都在 `data`
下（COMMANDS §3.1），不嵌进 `traffic`：

```json
{
  "itemType": "traffic",
  "traffic": {
    "trafficId": "<opaque-id>",
    "source": {"kind": "whistle-cache", "sessionId": "<uuid>", "sourceEpoch": "<incarnation>",
               "observationId": "<id>", "readStartedAt": "…", "readEndedAt": "…",
               "coverage": {"scope": "retained-cache", "continuity": "unknown",
                            "reasonCodes": ["no-eviction-ledger"]}},
    "state": "complete",
    "completeness": {"complete": true, "reasons": []},
    "selected": {"summary": {"method": "POST", "url": "https://example.test/login", "status": 500, "…": "…"}}
  },
  "observation": {"selectionIndex": 0, "firstMatchedAt": "…",
                  "selectedByFilter": true, "finalFilterResult": "true"}
}
```

- `traffic` 只带 trafficId/source/state/completeness/selected（以及存在时的 metadataIssues），字段集与
  search 相同。
- `traffic.source` 是交付时刻的实际读取区间；`observationId` 与 ready 相同。
- 外层 `observation.selectionIndex` 是锁定顺序，与交付顺序无关；`finalFilterResult` 是终态完整记录的
  最终求值结果（`true`/`false`/`unknown`），不替换 `selectedByFilter`。它描述本次观察，不替代 traffic
  原有字段。
- `metadataIssues` 在存在时带出，不受 `--select` 影响。

summary item 的 `summary` 直接复用状态机形状：`matched`、`reason`（`matched`/`timeout`）、
`requestedCount`、`matchedCount`（已交付终态数，不是锁定数）、`waitedMs`、`source`、`completeness`、
`filterDiagnostics`、`stats`；timeout 时另有 `pendingTargetIds`（按锁定顺序、最多 100 条）与
`pendingCandidateCount`。`source.coverage.reasonCodes` 已含观察侧追加的
`anchor-evicted-reanchored`（R31）。

end 帧：

| 终态 | meta |
| --- | --- |
| matched / timeout（成功） | `{count, partial:false, itemStreamComplete:true}`，命令不加额外字段 |
| 观察失败（唯一 failed end） | `{count, partial, itemStreamComplete:false, observation:{stats, pendingTargetIds?, pendingCandidateCount?}, source?}` |
| 取消 | 同上，错误码 `CLI_COMMAND_CANCELLED`、exit 1 |

失败路径不经过 summary，所以有界计数与已知 source 放在 meta：`observation.stats` 是状态机快照
（`selectedTargets`/`deliveredTargets`/丢失计数/tunnelsSkipped 等），`source` 是最近一次读取的 DTO，
其 `coverage.reasonCodes` 已合并 `Snapshot.CoverageReasons`。`partial` 只按已交付的数据 item 判定：
只发过 ready 的失败是 `partial:false`。

warning 走 end 帧（text 下是尾部 `Warning [CODE]: …` 行）：

- R28 的 `TRAFFIC_HTTPS_NOT_DECRYPTED` 每条都保留，**不按 code 去重**：同一 code 可能对应多个 host。
- 已交付 item 的 headers/body/rules/metadata 截断事实用 `warnings.Aggregate` 聚合
  （`countScope: matched-distinct-traffic-id`）。
- 单条 item 受框架 `MaxItemBytes` 约束（16 MiB，与 search 相同）。超限返回
  `CLI_ITEM_LIMIT_EXCEEDED`、exit 2 与唯一 failed end（`failurePhase:"validation"`）；wait 不做
  search 那样的逐条投影降级，因为交付的是一条真实观察结果，不是可裁剪的查询集合。

text 格式：ready 一行（`Ready: …`）、每条 traffic 一个块（Traffic/State/Source → 投影 →
metadata 归因 → `Observation:` → Completeness）、summary 一段（`Wait:`/`Matched:`/`Waited:`/
`Pending:`/`Stats:`/Source/Coverage/Completeness/Filter diagnostics`），最后是 warnings/hints 注解。

### 6.3 ready 语义

- ready 是准备完成、真正开始等待的**唯一**握手：过滤语法、Session 准入、起点探针（`endId`）、身份
  固定与观察者状态文件注册都已完成。进程存在、`start` 帧或固定 sleep 都不能替代它。
- 起点固定为 ready 当时的缓存尾 `endId`；ready 之前已经保留的请求不会成为候选（ADR 0019 R35）。
  因此 Agent 必须在读到 ready 之后才触发被测动作。
- timeout 从 ready 起计时；准备阶段另有 10s 有界预算（超时报 get-data 的 request-timeout）。
- 后台运行时用 `kill -TERM <pid>` 取消：非交互 shell 里 `&` 启动的进程组忽略 SIGINT。

### 6.4 timeout、退出码与 Session 故障

| 情况 | 终态 | exit |
| --- | --- | --- |
| 收齐 `--count` 个终态结果 | summary `matched`，成功 end | 0 |
| 到 `--timeout` 仍未收齐 | summary `matched:false`/`reason:timeout`，成功 end；**不证明请求未发生** | 0 |
| 观察期间 Session 被 stop | 唯一 failed end `SESSION_NOT_RUNNING`（stopping/stopped 同码） | 1 |
| 观察期间 Session 被 kill | `SESSION_ALREADY_KILLED` / `SESSION_KILL_IN_PROGRESS` / `SESSION_NOT_FOUND` | 1 |
| 观察期间运行实例换代 | `SESSION_CHANGED`（state incarnation / `server.pid` / 身份 nonce） | 1 |
| 候选/目标/锚点/预算故障 | `TRAFFIC_CANDIDATE_LOST` / `TRAFFIC_TARGET_LOST` / `OBSERVATION_BOUNDARY_LOST` / `OBSERVATION_CAPACITY_EXCEEDED` | 1 |
| 取消（SIGINT/SIGTERM/未忽略的 SIGHUP） | 唯一 failed end `CLI_COMMAND_CANCELLED` | 1 |
| usage（参数、过滤语法、`--round`、`--new`、显式 JSON） | start 之前的 stderr 错误 | 2 |

失败时已交付的 traffic item 保留（`partial:true`）且不会被改写成成功观察；Session 故障由观察入口
在轮询中检测（R29），命令不再对同一事实另写一份判断。

### 6.5 R28/R29/R30/R31 对使用者可见的表现

| 决定 | 使用者看到什么 |
| --- | --- |
| R28 | 过滤式没写 `m:CONNECT`/`tunnel://` 时 CONNECT 记录不参与锁定，`summary.stats.tunnelsSkipped` 计数；CONNECT 的 host 命中过滤式的 host 条件时发 `TRAFFIC_HTTPS_NOT_DECRYPTED`（details 带 `host`/`recordType`），同一 host 一次，然后继续等到 timeout。host 条件来自 `d:` 子串（不要求含点，`d:localhost` 也算）与能认出 host 的 url 子串（没有点的不算）。 |
| R29 | 不等“收齐”就结束：failed end 给具体码，meta 带已交付计数；只看退出码的 Agent 不会误判成功。 |
| R30 | 终态已出现但 gzip/deflate 正文还没写入时，w2x 每 50ms 重读、最多 500ms；窗口到点仍缺失按 `completeness: incomplete` + `body-missing` 交付。SSE 与 `res.body:false` 不等。 |
| R31 | 起点锚点被 Whistle 老化清理时，在安全条件下用最近见过的 ID 重新锚定，并把 `anchor-evicted-reanchored` 追加进 `source.coverage.reasonCodes`；不能安全重定才报 `OBSERVATION_BOUNDARY_LOST`。 |

观察者状态文件（ADR 0019 R33、[session-stats.md](session-stats.md)）由命令层维护：注册时
`phase=preparing`，准备完成切 `observing`，第一条终态 item 前切 `delivering`；等待期间每 5s 用
`Observation.Counters()` 上报计数；成功、timeout、失败、取消都删除文件。准备成功后，命令通过
`PreparedObservation.Close` 把状态文件与观察读取资源的释放责任一并交给 CLI 框架：即使 start 帧写失败、
等待闭包没有执行，也恰好关闭一次；正常路径在 end 前关闭。交出资源之前的准备失败由命令就地清理。
start 帧写失败仍不执行观察、不补 ready/end，exit 1；正则终态统计仍记一次 output/`CLI_OUTPUT_FAILED`。
写入前的 Session fence 拒绝（`FenceError`）不会盖过观察本身的结论：观察循环会在同一轮或下一轮给出
R29 的具体错误码；只有观察本来要成功结束时，写文件失败才作为错误报出（复用 `SESSION_NOT_RUNNING` / `SESSION_CHANGED` /
`SESSION_NOT_FOUND` / `SESSION_STATE_IO_FAILED`）。

### 6.6 观察约束与理由

| 约束 | 理由 |
| --- | --- |
| 删除 `--new`，wait 只看 ready 之后的新请求 | ADR 0019 R35：明确区分新请求观察与历史查询。传 `--new` 现在是 usage 错误。 |
| 终态 item 按可交付顺序逐条流式输出，并带 `observation.selectionIndex` | COMMANDS §3.1 的流式终态协议。输出顺序不代表网络发生顺序。 |
| 交付后不保留 capture/正文 | R02：状态机与命令层都不维护第二份正文缓存。 |
| timeout 的 reason 只有 `matched`/`timeout` | Source 故障走 failed end，不伪装成 timeout。 |
| Session 停止以失败结束 | ADR 0019 R29：Session 故障不能伪装成观察成功。 |
| CONNECT 默认跳过，host 命中时每 host 一条 warning | ADR 0019 R28：隧道记录不代表已取得解密后的业务请求。 |
| 终态正文有界重读（50ms/500ms） | ADR 0019 R30：给 endTime 后晚到的正文一个有界读取窗口。 |
| 锚点失效时条件性重新锚定 | ADR 0019 R31：只有能证明边界安全时才继续发现。 |
| 没有 `--round` 流量源 | ADR 0018 R27：Round 只是规则激活账本，`--round` 一律 usage 拒绝。 |

## 7. 上限与降级（search 聚合与 replay item 预算）

| 上限 | 值 | 超限行为 |
| --- | --- | --- |
| search JSON 聚合 item 数 | 501（500 traffic + 1 summary） | 框架 `CLI_JSON_LIMIT_EXCEEDED` + 换 NDJSON 的 hint；命令层永远不会产出第 502 条（`--limit` 上限 500）。 |
| search JSON 聚合字节 | 64 MiB | 同上。 |
| 单条 traffic item | 16 MiB（含 `itemType/traffic` wrapper，canonical JSON） | 按 WP2 规则降级为只含身份的最小 item（`selected: {}`、`completeness` 追加 `projection-limit`）并产生 `TRAFFIC_PROJECTION_TRUNCATED`；**不**返回 `CLI_ITEM_LIMIT_EXCEEDED`。 |
| replay data | 16 MiB（`Limits.ReplayItemBytes`，canonical JSON） | 只省略可选的 `response`，保留 mode/dispatched/source/request/statusCode 并产生 `TRAFFIC_PROJECTION_TRUNCATED`；命令仍成功。 |
| search 保留投影合计 | 64 MiB − 256 KiB | 累计已保留的 traffic item 字节超过该预算后，后续条目套用同一条降级规则。余量留给 summary 与 envelope 外层，避免“刚好装下”的 items 加 summary 撞上框架上限，把成功查询变成 usage 错误。 |
| search 扫描期保留内存 | `--limit` × 每条已选投影的 item 大小 | top-N 在 offer 时就按已解析的 `--select` 投影，未选中的正文、headers 与 rules 不留在进程里；默认只选 `summary` 时每条只保留标量事实，显式选 `req.body`/`res.body` 时才会按 capture 的 3 MiB 上限保留该侧正文。`matchedCount`/`truncated` 仍来自全量求值，排序键与去重口径不变。 |

已知限制：规范化失败被跳过的记录只在源层 `ScanResult.Skipped` 里计数，search summary 不暴露
`skippedCount`。这意味着“缓存里存在但不可用”
的记录不会出现在 search 输出中；`source.coverage` 只描述扫描跨度，不描述单条记录丢弃。

## 8. 错误码

| code | 类别/退出 | 含义 |
| --- | --- | --- |
| `TRAFFIC_ROUND_UNSUPPORTED` | usage / 2 | 出现 `--round`；没有 Round 流量 Store。details 为 `{option: "--round"}`，附 diagnostic hint。 |
| `CLI_ARGUMENT_INVALID` | usage / 2 | search：`--limit` 非法或位置参数过多（details 带 `option`/`value`/`minimum`/`maximum`）；wait：`--count`/`--timeout` 非法或缺少必填过滤式；detail/replay：traffic-id 形状非法。 |
| `PROJECTION_FIELD_UNKNOWN` | usage / 2 | `--select` 未知字段；`details.field`/`supported`。 |
| `FILTER_SYNTAX_INVALID` / `FILTER_FIELD_UNKNOWN` / `FILTER_LIMIT_EXCEEDED` / `FILTER_REGEX_UNSUPPORTED` | usage / 2 | search/wait 的过滤表达式问题（traffic-filter.md §1/§3）。 |
| `FILTER_EVALUATION_TIMEOUT` | operational / 1 | search 的 5s **累计求值**预算用尽（或父 context 已过期），没有输出任何 item。 |
| `REPLAY_SELECT_REQUIRES_WAIT` | usage / 2 | replay：`--no-wait` 与 `--select` 同时出现；details `{option: "--select"}`，附 recovery hint。 |
| `CLI_COMMAND_CANCELLED` | operational / 1 | 调用方取消。replay 只在 POST 之前返回该码；POST 之后的取消是 `REPLAY_EFFECT_UNKNOWN`。wait 取消会删除观察者状态文件。 |
| `SESSION_TARGET_REQUIRED` / `SESSION_NOT_FOUND` / `SESSION_NOT_RUNNING` / `SESSION_RUNNING_UNHEALTHY` | operational / 1 | 目标解析与准入（复用既有 Session 码）。 |
| `SESSION_CHANGED` | operational / 1 | 读取期间运行实例换代，结果不能混代（ADR 0018 R27）。 |
| `TRAFFIC_NOT_FOUND` | operational / 1 | detail/replay：ID 形状合法但不在保留缓存里。 |
| `TRAFFIC_SOURCE_INCOMPLETE` | operational / 1 | detail：记录存在但不足以构成 capture（`reason: record-unusable`）。replay：§5.2 的完整性原因（`method`/`url`/`request.headers`/`request-content-encoded`/`request.body`/`composer-method-body-unsupported`）。 |
| `TRAFFIC_ADAPTER_LIMIT_EXCEEDED` | operational / 1 | replay：Composer 回包超过 wire/decoded 字节上限；details 带 `reason`/`path`/`sessionId`/`sourceTrafficId`。 |
| `REPLAY_EFFECT_UNKNOWN` | operational / 1 | replay：POST 之后无法证明效果（timeout/连接失败/HTTP 错误/回包无法解析/POST 后取消）；`details.recoveryRequired:true`，不自动重试。 |
| `OBSERVATION_BOUNDARY_LOST` | operational / 1 | wait：仍需发现时锚点失效且不能安全重新锚定（R31）；details 带闭合 `reason` 与 `reqCacheSize`。 |
| `OBSERVATION_CAPACITY_EXCEEDED` | operational / 1 | wait：候选/目标/已交付/诊断 ID 并集超过预算；details 带 `maximumTrackedIds`。 |
| `TRAFFIC_CANDIDATE_LOST` | operational / 1 | wait：候选未读到完整终态记录就消失（含终态提示后、完整读取前）；details 带 `trafficId`。 |
| `TRAFFIC_TARGET_LOST` | operational / 1 | wait：锁定目标在交付前不可读；details 带 `trafficId`。 |
| `WHISTLE_GET_DATA_*` | operational / 1 | get-data 适配器失败，保留 `reason`/`path`/`httpStatus`。 |
| `WHISTLE_COMPOSER_*` | internal / 1 | 仅在适配器原因未映射成上面三个公开码时作为内部诊断出现；不把上游原文带进输出。 |

## 9. 查询与回放约束

| 约束 | 理由 |
| --- | --- |
| search 的 `scannedCount` 是 w2x **实际求值**的条数，下推时小于缓存条数 | R25：没有本地 Store，按实际交给过滤器的记录计数。 |
| 没有 Live Store / Round Store：直接读 Whistle 当前保留缓存，source 只有 `whistle-cache`，`--round` 一律拒绝 | 第二缓存与 Round 流量 Store 已移除（ADR 0016 R20、ADR 0018 R27）。因此也没有 `revision`、`observation`、`collectorGeneration`、`round-capacity` 之类字段。 |
| search 的 `completeness`/`warnings` 聚合范围是入选 top-N 的 matched 集合 | R25 要求有界 top-N，不为排序保留全部匹配项。代价是“被 `--limit` 挤出、且自身有字段损失”的记录不会出现在 warning 计数里。 |
| search 的 `filterDiagnostics` 按求值次数累计，不按 `trafficId` 去重 | search 对每条记录只求值一次，去重集合会是无界状态。同一 `trafficId` 在缓存里重复出现时会被计两次（wait 仍用去重口径）。 |
| search 增加“保留投影合计预算”的降级 | 让 64 MiB 的 JSON 聚合上限不把成功查询变成 usage 错误。 |
| search 的 text 输出增加 `Pushdown`/`Read bytes`/`Coverage`/`Filter diagnostics` 行 | summary 中的这些事实在 text 格式中也必须呈现。 |
| 正则进程内执行 + 5s 总预算，无 worker 子进程 | R26；Go `regexp` 线性时间，最坏超出预算一个字段的求值时间。 |
| 找不到 ID 是 `TRAFFIC_NOT_FOUND` | R27：去掉 Live Store/Collector 痕迹，与 wait 统一 |
| 读取期间换代是 `SESSION_CHANGED` | R27：复用已有 Session 错误码 |
| detail 的来源是 Whistle 缓存而不是本地 `captures/<sha256>.json` | ADR 0007 / 0016；没有 capture 目录、digest 校验或 revision 快照 |
| detail 的 source 只有 `kind/sessionId/sourceEpoch/读取区间/coverage`，没有 `startRevision/endRevision` | 没有 Store revision；换代由 `sourceEpoch` + `SESSION_CHANGED` 表达 |
| 单 item 降级不产生 `capture-limit`，只产生 `projection-limit` | 不落盘、不做持久化 envelope 计量（`traffic-model.md` §9） |
| 没有 `limit-facts`/`limit-observations.json` 记账 | 该诊断面属于 Collector（traffic-model.md §9） |
| replay 总是设置 `noStore:true` 且总带字符串 `headers`，不写 Whistle composer 历史 | 避免重放污染 Agent 下一次查询；契约 §3 的 `checkHistory` 要求三个字段都是字符串 |
| replay 硬拒绝任何带 `Content-Encoding` 的请求（`request-content-encoded`） | Whistle 只存解压后字节或错误栈，没有线上原始压缩字节（契约 §4、ADR 0018） |
| replay 不返回新 trafficId，不依赖 Round/Collector 准入 | 没有第二 Store/Collector；重放记录以 `fc:1` 进入 Whistle 缓存，需要时用 search/detail 查询 |
| replay 在 POST 前额外做一次完整 Session 准入并比较 sessionId/incarnation | 防止端口被别的进程复用 |
| replay 不做“请求 JSON 超过 query.itemBytes”预检 | 请求正文已被 capture 限制在 3 MiB、header/URL 也有上限，真实请求不可能超过 16 MiB；输出侧仍有 `ReplayItemBytes` 降级 |
| replay 的 text 输出增加 `Request`/`Status` 行 | data 中的这些事实在 text 格式中也必须呈现 |

## 10. 实现落点

- `internal/commands/traffic/traffic.go`：命令组、`TRAFFIC_ROUND_UNSUPPORTED`、统一的
  `Deps`/`Reader`/`Composer` 端口与 `Modules`（search + detail + replay 一次注册）。
- `internal/commands/traffic/search.go`：参数校验顺序、top-N、下推编排、summary、合计输出预算与 text 渲染。
- `internal/commands/traffic/detail.go`：traffic-id 校验、`projectDetail`、unary envelope 与 text 渲染。
- `internal/commands/traffic/replay.go`：完整性校验与每个拒绝 reason、发送前准入复核、effect-unknown
  映射、响应投影与单 item 降级、text 渲染。
- `internal/commands/traffic/wait.go`：wait 的参数校验顺序、准备阶段（准入 → 观察者注册 → 阶段推进）、
  ready/traffic/summary/end 投影、warning 合并、计数上报与文本渲染。
- `internal/whistle/composer`：`POST /cgi-bin/composer` 的 payload 构造、noStore/enableProxyRules、有界
  读取、六种回包形状解析与 wire/decoded 上限。
- `internal/app/trafficdeps`：复用 `configdeps` 的目标解析/state/健康探测链，新增 get-data 与 Composer
  客户端工厂，以及观察入口与观察者状态文件写入端（`WaitEntry`/`RegisterObserver`）；详见
  [traffic-source.md](traffic-source.md) §8 与 [traffic-wait-source.md](traffic-wait-source.md)。

## 11. 验证

单测（`internal/commands/traffic`，假源，无需 Whistle/端口）：

- search：命令身份与注册面、top-N 排序与 `trafficId` tie-break、重复记录去重、`--limit` 合法/非法取值表、
  `truncated`、下推与不下推时的计数与 summary 形状、`--round` 优先级、select/limit/过滤语法错误先于依赖
  解析、正则预算超时（父 context 已过期 ⇒ `FILTER_EVALUATION_TIMEOUT`，只有 start 与 failed end 帧）、
  慢读取不消耗求值预算（假源每条记录前 sleep，预算远小于累计读取耗时仍成功）、累计求值本身超预算仍报
  超时、取消、`resB:` unknown 诊断、单 item 降级、保留投影合计降级、summary completeness（含 `known-gap` 时
  `complete:false` + 空 reasons）、三种输出格式（JSON 聚合、NDJSON 帧序与“扫描完成前没有 item 帧”、text
  快照）、准入错误整体失败、`rerunArguments` 只回放显式输入。
- detail：默认投影不含正文、`--select` 替换默认并保序去重、`res.body` 只返回 body、traffic-id 五种非法
  形状、未知投影字段、`--round` 的优先级（非法 ID/select 都不能盖过）、`TRAFFIC_NOT_FOUND`/
  `SESSION_CHANGED`/`SESSION_NOT_RUNNING`/`TRAFFIC_SOURCE_INCOMPLETE` 透传、在途记录成功返回 `in-flight`
  与 `completeness`、`res.headers` 在无响应时返回 unavailable、metadata 归因与 warning、单 item 降级、
  JSON/text/NDJSON 三种格式、help 不解析依赖。
- replay：每个完整性拒绝 reason（且断言没有发出 POST、没有第二次准入）、available/empty/absent 三种
  正文重建、`--select` 替换默认与保序去重、`--no-wait` 只返回 ack、`--no-wait`/`--select` 冲突、未知
  投影字段、`--round` 优先级、`SESSION_CHANGED`（sessionId 或 incarnation 变化）、读取/准入错误透传、
  POST 前取消与 POST 后五类失败的区别、`REPLAY_EFFECT_UNKNOWN` 的 `recoveryRequired` 与 hint、
  `TRAFFIC_ADAPTER_LIMIT_EXCEEDED`、单 item 降级只省略 response、响应 headers/body 截断 warning、
  JSON/text 输出。
- composer 适配器（`internal/whistle/composer`）：payload 字段（含 `noStore`/`enableProxyRules`/字符串
  `headers`/base64 正文）、no-wait 省略 `needResponse`、空正文发显式零长度、六种回包形状、正好 2 MiB 与
  超过 2 MiB 的提前回包、3 MiB 正文裁剪、`headers:''` + 错误栈、CONNECT 精简回包、非法形状表、header
  条目/字节截断、wire/decoded 上限、非 loopback 控制地址与非法参数在 POST 前失败、总时限覆盖响应体读取。
  依赖 httptest 的用例在沙箱禁止 loopback 绑定时 `t.Skip` 并写明原因。
- wait：命令身份与注册面、`--new` 是未知参数、count/timeout/select/过滤语法的 usage 表、`--round`
  优先级、显式 JSON（flag 与 `W2X_FORMAT`）拒绝、准备失败与状态文件注册失败只写 stderr、ready 身份
  不一致按 internal 失败、准备末尾 `SetPhase` 失败会关掉已注册文件、成功帧序（start→ready→traffic→
  summary→end）与 `partial:false`、timeout 是成功结束并带 pending 摘要、失败只有一个 failed end 且
  meta 带快照/source/coverage、只发 ready 的失败 `partial:false`、取消立即结束并删除真实状态文件、
  `--select` 替换默认并保序、text 格式、每周期计数上报、写文件 fence 失败不盖过观察结论、观察本来
  成功时写文件失败会报错、删除文件失败不把成功改写成失败。使用真实 `observers.Writer` 的用例断言
  文件在运行中存在（schema/phase/身份正确）并在成功、取消与 start 写失败后删除；正常结束、timeout、
  取消与未执行等待阶段时，文件写入端和观察资源各恰好关闭一次。
- 装配（不依赖 ps）：真实 `DefaultDeps` 构造命令树并断言四个 leaf 的注册面与预算，search/replay 无
  目标时走到 `Targets.Resolve` 并返回 `SESSION_TARGET_REQUIRED`；detail 的同一条链路另有专门用例；
  wait 无目标时同样走到 `Targets.Resolve` 并只写 stderr；真实 `DefaultDeps.Composer(8899)` 不为 nil、
  端口 0 在本地失败；`trafficdeps.Composer(1)` 向无 Whistle 的端口重放时返回 `WHISTLE_COMPOSER_*`；
  `trafficdeps.NewObserverRegistrar` 的第一次调用走到真实 `observers.Register`（非法 UUID 在路径与
  进程身份之前被拒绝，合法 UUID + 不存在的 Session 被 fence 拒绝且不留文件）；漏装配 `Resolve` 时给
  稳定 internal 错误。

集成（`//go:build integration`，真实 Whistle 2.10.9 + 真实 `session new` + 临时 HOME/`WHISTLE_PATH`）：

- search：经代理发三条正常请求（不同路径/方法/状态码）与一条上游中途断开的中断请求，断言无过滤 search
  按 `startedAt DESC` 返回全部请求（含 `aborted` 项，中断请求不导致命令失败）、URL 下推后 `scannedCount`
  变小且结果与全量求值一致、`resB:/…/` 正则命中同一组请求且不下推、`session stop` 后返回
  `SESSION_NOT_RUNNING`。
- detail：经代理发 gzip 响应与命中 Session 规则的请求，默认 detail 不含正文、`--select res.body` 返回解压
  后的正文、`matchedRules.scope` 在 Session 规则下是 `session`、active Round 的 Record 规则下是 `record`、
  不存在的 ID 返回 `TRAFFIC_NOT_FOUND`。
- wait：真实 `session new` 后后台启动 `traffic wait`，读到 ready 再经代理发请求，拿到 traffic item
  与 summary；运行中 `session stats` 看到观察者 alive/`observing`；`--count 2` 收两个请求；gzip 响应
  交付时正文可见（§15.4/R30）；`--timeout 2s` 得到 timeout summary 且 exit 0；观察中 `session stop`
  以 `SESSION_NOT_RUNNING` 失败（R29）并删除状态文件（R33）。
- wait R31 老化重新锚定（慢用例，默认跳过）：用 `session new --req-cache-size 600` 建 Session，经代理
  灌入 700 条（>600 且 <3×600，只触发老化而不触发截断），启动 `traffic wait --timeout 4m` 并读到
  ready；空闲到契约 §15.5 的老化窗口（实测约 2m5s）并轮询 get-data 确认缓存整体清空（含 ready 时的
  起点记录），再发一条过滤式唯一命中的目标请求；断言 wait 不失败、交付该请求、`summary.matched=true`、
  `summary.source.coverage.reasonCodes` 含 `anchor-evicted-reanchored`，最后 `session kill` 后 state
  目录与代理端口都消失。用例约 3 分钟，未设置 `W2X_TEST_SLOW=1` 时 `t.Skip` 并写明原因：

  ```bash
  W2X_TEST_SLOW=1 go test -tags integration -timeout 10m \
    -run TestIntegrationTrafficWaitReanchorsAfterCacheAgeing ./internal/commands/traffic
  ```
- replay：后端计数证明经代理的 POST 在 replay 后状态码与正文一致且计数 +1；`--no-wait` 也计数 +1；
  Session `resHeaders` 规则进入重放回包；带 `Content-Encoding: gzip` 的请求被拒绝且计数不变；正文超过
  3 MiB 的记录被拒绝且计数不变；`/cgi-bin/history` 条数不因重放增加（noStore）；`session stop` 后返回
  `SESSION_NOT_RUNNING` 且计数不变。每条沙箱无法执行的断言都标注了依据的契约条目。

沙箱里 `/bin/ps` 不可执行（或不能绑定 loopback）时相关集成用例 `t.Skip` 并写明原因，不用测试专用身份
实现绕过。