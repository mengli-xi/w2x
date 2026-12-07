# 流量模型：规范化、完整性与投影（检查点 3 / WP2）

状态：已实现（`internal/traffic/{capture,projection,warnings,text}`）。本文只描述 search/detail/replay
共用的领域层；读取 Whistle、source/observation、过滤 DSL、命令参数与输出 envelope 分别属于
WP1/WP4、WP3、WP5–WP7。

权威顺序：ADR 0018 → [COMMANDS.md](COMMANDS.md) §1.3/§2/§3.1/§4 → 本文。规范化与投影约束见 §9。

## 1. 包边界

| 包 | 职责 | 不负责 |
| --- | --- | --- |
| `internal/traffic/capture` | 把一条 Whistle 记录规范化为 source-neutral `Capture`；计算逐字段 metadata issue 与完整性 reason；给过滤器提供字段读取面 | 读 Whistle、落盘、过滤、投影 |
| `internal/traffic/projection` | `--select` 校验与保序去重、默认投影、`selected` 形状、单 item 超预算降级 | source 引用、observation、JSON/NDJSON 输出路径 |
| `internal/traffic/warnings` | 把 completeness reason 聚合成公开 warning；CONNECT-only 诊断；同 code 去重 | 产生 reason、改 completeness、决定退出码 |
| `internal/traffic/text` | `--format text` 的投影块与 metadata 归因行 | 命令头部（Traffic/State/Source/Completeness）、重读 capture |
| `internal/traffic/whistlesource` | 把 `getdata.Record` 已保留的 Whistle 事实翻译成 `capture.Source` | 字段可用性判定、容量截断、完整性、读 Whistle |
| `internal/traffic/source` | 目标解析、准入、按边界扫描 Whistle 缓存、按 ID 读取、source DTO、`filter.Fields` 接线 | 过滤求值、top-N、投影、命令与输出形状 |

读取 Whistle 缓存的那一层（`internal/traffic/source`）见 [traffic-source.md](traffic-source.md)。

本包不 import `internal/whistle/getdata`：Whistle 适配器的解析形状与规范化需要的形状各自演进，两者之间必须有
显式映射。映射由 `internal/traffic/whistlesource`（检查点 3 WP1）负责：它同时依赖 `getdata` 与 `capture`，
把一条 `getdata.Record` 翻译成 `capture.Source`，不做判定、截断或过滤。除 `internal/whistle/control`（只取两个
managed list 名常量）和 `internal/protocol`（输出形状与 usage 错误）外没有其他依赖。

## 2. 输入类型 `capture.Source`

`Source` 的每个字段都表达“Whistle 说了什么”，不含任何 w2x 计算出的结论。标量用 `capture.Value`
表达，因为它必须区分四种事实（用 Go 零值无法区分）：

| 构造函数 | 含义 | 典型后果 |
| --- | --- | --- |
| `capture.Missing()` | Whistle 没有这个键 | 可选字段缺失，通常无归因 |
| `capture.Null()` | 键存在且值为 `null` | 逐字段语义不同（见 §3.1） |
| `capture.Str/Num/Bool` | 合法标量 | 正常规范化 |
| `capture.Other()` | 键存在但不是标量 | `invalid-type` metadata issue |

其余结构与 Whistle 2.10.9 `get-data` 的字段对应：

- `Request`/`Response`：`method`、`ip`、`httpVersion`、`statusCode`、`headers`、`trailers`、
  `rawHeaderNames`/`rawTrailerNames`、`body`/`base64`/`size`/`unzipSize`。
- `HeaderSource.Fields` 保留 Whistle JSON 对象顺序：截断必须按稳定观察顺序保留**完整条目前缀**，一个名字下
  的多个值分别成条。
- `BodySource.Size`/`UnzipSize` 是 Whistle 的 `req.size|res.size`、`unzipSize` 字节信号。正文被整段丢弃时
  base64 缺失但这两个数字仍在，是判断“确实曾有正文”的唯一证据。
- `RulesSource`/`RuleGroup`/`RuleEntry`：`rules` 的 operator 顺序、`file`、`rawPattern`、`raw` 和可选
  `list`。
- 记录级事实：`IsHTTPS`（隧道记录的 `isHttps:true`）、`RequestError`/`ResponseError`（`reqError`/
  `resError`）、`CaptureError`（`captureError`）、`FromComposer`（`fc`）。

映射约定（`internal/traffic/whistlesource.FromRecord`）：

- `rules` 缺失**或不是对象**时 `RulesSource.Present = false`（规范化据此记 `rules-missing`）。
- `headers`/`trailers` 缺失**或不是对象**时 `HeaderSource.Present = false`；单个 header 值不是
  `string`/`[]string` 时置 `HeaderField.Invalid`。
- `endTime` 为 `null` 用 `capture.Null()`，与“键不存在”区分（§3.1）。
- `rawHeaderNames` 只收录字符串值；非字符串值按缺失处理并回退到观察拼写。
- `Req`/`Res` 为 nil 表示适配器没有给出可用对象（缺失、`null` 或不是对象）：规范化据此判
  `$.req` 失败，或按“没有响应”处理（已结束则记 `headers-missing`/`body-missing`）。
- `rules` 的 operator 顺序与 headers 的条目顺序都取自 Whistle JSON 的成员顺序，映射只复制不重排。

## 3. 规范化规则

`capture.Normalize(src, limits) (Capture, error)`。只有三个字段会让整条记录不可用并返回
`*capture.NormalizationError`（`Path` 是固定字段路径，`Reason` 为 `required-field-invalid`）：

- `$.id`：空或超过 `metadata.shortStringBytes`；
- `$.startTime`：不是有限毫秒数，或换算后年份不在 0–9999（JS 的扩展年份写法不是通用 ISO 8601）；
- `$.req`：Whistle 没给请求对象。

其余字段一律降级并留下归因或 completeness reason，不能让一个可疑字段让整页读取失败。

### 3.1 状态与 summary

| 事实 | 规范化结果 |
| --- | --- |
| `endTime` 缺失/`null` | `endedAt = null`，未观察到结束 |
| `endTime` 非法（类型/非有限/早于 startTime） | `endedAt = null` + `metadata-missing` + `endTime` issue |
| 结束时间存在但不可用，或 `endTime` 显式为 `null` | 额外补 `metadata-missing` |

`state` 的判定顺序：`reqError|resError|captureError` → `aborted`；否则 `endedAt == null` 时
`endTime` 存在 → `incomplete`、不存在 → `in-flight`；再否则 completeness 完整 → `complete`，否则
`incomplete`。

仍在进行且没有已知字段损失时，`completeness = {complete:false, reasons:[]}`：**不能**用
`len(reasons)==0` 反推 complete。

`summary` 的 `startedAt`/`endedAt` 用 fixed format `2006-01-02T15:04:05.000Z`（UTC，毫秒）；小数毫秒按 JS
`TimeClip` 向零截断。`durationMs` 只在两个时间戳都可解析且 `endedAt >= startedAt` 时给出，否则为 `null`。

### 3.2 URL 与 domain

- 类型不符 → `url`/`domain` 都为 `null` + `url: invalid-type`。
- 超过 `metadata.urlBytes` → 两者都为 `null` + `url: size-limit`（不保存前缀，避免被误认成完整 URL）。
- 不是可解析的绝对 URL（没有 scheme，或 http(s) 没有主机）→ 保留 URL 原文、`domain = null` +
  `url: invalid-value` + `metadata-missing`。
- 可解析但没有主机（CONNECT 隧道的 `host:port`、非分层 scheme）→ 保留 URL、`domain = null`，不加归因。
- 主机名小写化（与 WHATWG 主机解析一致）；IPv6 去括号。

### 3.3 clientIp

只接受 IPv4/IPv6 literal，不做 reverse DNS。纯 IPv4 原样保留；IPv6 输出 `net.IP.String()` 的压缩小写形式。
类型不符 → `invalid-type`，超长 → `size-limit`，非法 literal → `invalid-value`，值都为 `null`。

### 3.4 statusCode

| 输入 | 结果 |
| --- | --- |
| 缺失 | `null`，无归因 |
| `"captureError"` | `null`，无归因（TLS 失败 sentinel，失败事实由 `aborted` 表达） |
| `"200"`-`"999"`（`^[1-9][0-9]{2}$`） | 数字 |
| `"aborted"`、`"aborted (502)"`、`"abc"`、`"99"` | `null` + `invalid-value` |
| 整数 0–999 | 数字 |
| 其他数字（含小数、<0、>999） | `null` + `invalid-value` |
| 其他类型（含 `null`） | `null` + `invalid-type` |

### 3.5 headers 与 trailers

- `Present=false`：请求侧永远记 `headers-missing`；响应侧只在“已观察到结束时间”时记。
  返回 `state:"unavailable"`、空 entries、`truncated:false`。
- name 小写参与匹配，`originalName` 取 `rawHeaderNames[lower]` → `rawHeaderNames[observed]` → 观察拼写。
- 单 name 上限 `headers.nameBytes`、单 value 上限 `headers.valueBytes`、每侧条目上限
  `headers.entriesPerSide`、整块上限 `headers.blockBytesPerSide`（entry 计 `name + ": " + value + CRLF`）。
- 任一上限或遇到非法 name/非字符串值：按稳定观察顺序保留完整条目前缀、置 `truncated:true` 并加对应
  `request-headers-truncated`/`response-headers-truncated`。
- trailers 复用同一套条目/字节上限，但缺失不算完整性缺口；截断共用该侧的 headers reason。
- `contentType` 取该侧**第一个** `content-type` entry 的值；超过 `metadata.shortStringBytes` 时置 `null` +
  `<side>.headers.content-type: size-limit`。

### 3.6 body

`state` 六态与判定顺序：

1. `body` 是非空字符串 → 按 UTF-8 编码成字节（含 Whistle 合成文本，但合成 `aborted` 见下）。
2. `base64` 是字符串 → 先校验 canonical base64；非法 → `invalid-base64`、无 payload、加 `body-missing`。
3. `body == ""` 且 `base64` 缺失且**没有字节信号** → `empty`（零长 payload、`utf8:true`、`totalBytes:0`）。
4. `!required && body` 缺失、为 `false` 或为 `null` 且 `base64` 缺失 → `absent`。
5. **零字节信号**：`size === 0`（可读数字）且 `unzipSize` 缺失或也为 0、`base64` 缺失、`body` 为 `false`、
   `null` 或 `""` → `empty`（零长 payload、`utf8:true`、`totalBytes:0`、不产生 reason）。
6. `base64` 存在（任意类型），或 `body` 存在且既不是字符串也不是 `false`/`null` → `unavailable` + `body-missing`。
7. 仍要求正文 → `unavailable` + `body-missing`；否则 `absent`。

第 5 步的依据与安全边界（契约 §10、§10.1）：Whistle 对**零长**正文写 `body:false`、`body:null` 或
`body:""` 且该侧 `size` 为 0——`false` 是 `util.hasBody` 为假时保留的初始值，`null` 来自
`formatBuffer(null)`（判定有正文但一个字节都没收到），三者含义相同。这些取值也可能是“正文整段丢弃”，
两者只能靠 `size` 区分——丢弃时 `size` 是完整字节数（> 0），所以只有 `size` 可靠地为 0 才判 `empty`。
第 4 步排在前面是刻意的：framing 已证明该侧没有正文时 `absent` 是更强、更早的结论，不需要 `size` 佐证；
`body:null` 与 `false` 一样参与第 4 步，GET 这类 framing 判定不会被零长判定改成 `empty`。`body` 键缺失
表示正文尚未产生（第 4 步里它同样表示“没有内容”，但第 5 步不认它），`unzipSize` 非零或 `size` 不是数字时
（两个信号矛盾或不可读）也不下结论，继续按 framing/字节信号判定。

中断记录（`reqError`/`resError`/`captureError` 任一为真）**不参与**第 5 步（`body` 为 `false` 或 `null`
都一样）：契约 §8 的中断形状就是
`body:"aborted"` + `reqError:true` + `req.size:0`，中断前收到 0 字节不等于“这一侧正文确定为 0 字节”，
所以任一中断事实都会让两侧回到 `unavailable` + `body-missing`（除按 framing 已判定的 `absent`）。
中断本身仍由 `state=aborted` 表达，不新增 reason。

`required` 的来源：

- 请求侧：恒为必需，除非 method 是 GET/HEAD/OPTIONS/CONNECT 且 headers **完整未截断**、无
  `Transfer-Encoding`、`Content-Length` 缺失或全为零（RFC 9112 §6；`Content-Type` 不算信号）。
- 响应侧：只在“已观察到结束时间”时必需，除非 method 为 HEAD、CONNECT 且 2xx、或 status 为 1xx/204/304。
- **字节信号优先**：`size`/`unzipSize` > 0 时一律视为“确实有正文”。Whistle 超限时整段丢弃正文（不留
  前缀），此时 base64 缺失但字节数仍在，必须报 `unavailable`，不能因为残留空 `body` 字符串误报 `empty`/`absent`。
  反过来 `size === 0` 是“0 字节正文”的可靠信号（见第 5 步），只能把 `false`/`null`/`""` 的正文判成 `empty`。
- `reqError:true` 且 `body === "aborted"` 时排除合成文本，只用可能共存的 base64；没有 base64 时按上面的
  framing/信号规则判定。

正文上限 `bodyBytesPerSide`（默认 3 MiB，base64 解码前计）：

- 未超限 → `available`，`storedBytes == totalBytes == len(bytes)`。
- 超限 → `truncated`，保留前缀到上限后最多回退 3 字节找回合法 UTF-8 边界（`storedBytes > 0`），并加
  `request-body-truncated`/`response-body-truncated`。回退只发生在写入侧。
- `utf8` 是对已存字节整体做一次 `utf8.Valid` 的结果；投影和过滤都只读这个标志。

### 3.7 timing 与 errMsg

- `ttfb` 是 Whistle 直接给的耗时值；phase 是相邻绝对时间戳的差值，顺序固定
  `dns/https/request/response/download`。
- 类型不符 → `invalid-type`，非有限或负数（ttfb）/时间戳早于前一个 → `invalid-value`/`non-monotonic`；
  被丢弃的 phase **不推进** `previous`。
- 条目数超过 `metadata.timingEntries` → 停止并记 `timing: entry-limit`。
- `errMsg` 超过 `metadata.errorBytes` 或类型不符 → `null` + 归因。所有短字符串元数据（method、httpVersion、
  content-type）共享 `metadata.shortStringBytes`。

### 3.8 matchedRules

- `rules` 缺失 → `rules-missing`，`matchedRules = []`（这是“未知”，不是“没有命中”）。
- 每个 operator 的 `list` 非空时只扁平化 `list`，否则用顶层条目；重复项按 Whistle 顺序保留，不去重。
- 只处理扁平化后的前 `rules.items` 项（默认 512）；被丢弃的坏项仍占观察位置，防止异常数据让实现跳过坏项
  继续吃后面的项。
- 单条字段上限：`operatorBytes`、`patternBytes`、`rawBytes`；operator 非法或超限、条目不是对象、
  canonical JSON 超过 `itemBytes` → 丢弃整条；`pattern`/`raw` 缺失、类型不符或超限 → 置 `null`。
  任一情况都加 `rules-truncated`。
- 数组累计 canonical JSON 超过 `rules.totalBytes` 时，在**该项之前**停止（不跳过它再选后面更小的项）。
- `scope` 只由 `file` 精确映射：`"File: w2x-session-managed"` → `session`，
  `"File: w2x-record-active-managed"` → `record`，其他来源 → `unknown`。常量取自
  `internal/whistle/control`，不暴露内部 list 名。

### 3.9 metadata issues

闭合字段 15 个、原因 5 个（`size-limit`/`entry-limit`/`invalid-type`/`invalid-value`/`non-monotonic`）。
同一 field/reason 只记一次，按固定字段、原因顺序输出；无 issue 时省略该键。归因只描述位置与原因，不保存原值、
长度或异常文本。`metadata-truncated` 与 `metadata-missing` 是两种不同事实，见 §4。

### 3.10 容量限制

`capture.DefaultLimits()` 是唯一的生产默认值（定义在 `internal/traffic/capture/limits.go`），可整体注入便于
测试边界，但没有 flag、环境变量或本地 override 文件。3 MiB 正文上限同时是过滤器的单字段上限——两者必须
一致，否则“过滤能读到的字节”和“投影能输出的字节”会互相矛盾。

## 4. 完整性 reason 闭合集合

顺序固定，输出必须按此去重：

| reason | 触发 | warning |
| --- | --- | --- |
| `body-missing` | 确有正文但当前记录没有可用字节（丢弃/gzip 未到/非法 base64） | — |
| `headers-missing` | 请求侧 headers 缺失，或已结束却没有 res 对象 | — |
| `rules-missing` | Whistle 没提供 `rules` | — |
| `metadata-missing` | 元数据缺失或非法（endTime、URL 无法解析） | `TRAFFIC_METADATA_TRUNCATED` |
| `request-headers-truncated` / `response-headers-truncated` | header block 只保留前缀 | `TRAFFIC_HEADERS_TRUNCATED` |
| `request-body-truncated` / `response-body-truncated` | 正文只保留前缀 | `TRAFFIC_BODY_TRUNCATED` |
| `rules-truncated` | 命中规则条目/字段/总字节被截断 | `TRAFFIC_RULES_TRUNCATED` |
| `metadata-truncated` | 某元数据字段被拒绝或省略 | `TRAFFIC_METADATA_TRUNCATED` |
| `capture-limit` | 整条 capture 曾被降级为最小骨架 | `TRAFFIC_CAPTURE_TRUNCATED` |
| `projection-limit` | 所选投影超出单 item 预算，输出降级 | `TRAFFIC_PROJECTION_TRUNCATED` |

**不属于完整性 reason 的事实**：

| 删除项 | 理由 |
| --- | --- |
| `cursor-gap` | 不再有 Collector cursor；Whistle cache 的分页边界由 source 层用 `SESSION_CHANGED`/覆盖面表达 |
| `evicted` | 没有第二缓存和它的淘汰账本；Whistle 自己淘汰请求不进入单条完整性 |
| `pending-timeout` / `pending-capacity` | Collector pending 队列已移除；观察者自己的候选预算见 ADR 0016 |
| `interrupted` | 由 `state=aborted` 表达，不需要再复制成 reason |
| `aborted-before-drain` | Round 不再 drain 流量 |
| `collector-unhealthy` | 改用已有 Session 健康/身份错误码（ADR 0018 R27） |
| `checkpoint-stale` | 没有 Collector checkpoint |
| `round-capacity` | Round 只保留规则激活账本，没有流量容量 |
| `store-commit-gap` | 没有本地 capture Store 和它的提交账本 |

`capture-limit` 是公开 reason 闭合集合的一员，但 w2x 不落盘、不做持久化 envelope 计量，规范化不会产生它；
单条上限由 query 层的 `projection-limit` 承担。

## 5. 投影

### 5.1 字段与默认值

search/wait/detail 的允许值固定为 8 项（闭合集合）：

```text
summary  url  timing  req.headers  req.body  res.headers  res.body  rules
```

`matchedRules` 作为 `rules` 的历史别名被接受；其他未知值返回 usage `PROJECTION_FIELD_UNKNOWN`
（`details.field` + `details.supported`），且该校验是纯函数 `projection.Resolve`，必须在读 source 之前调用。

| 命令 | 默认投影 |
| --- | --- |
| search / wait | `summary` |
| detail | `summary timing req.headers res.headers rules`（不含正文） |
| replay | `res.headers res.body`（字段子集只有 `summary res.headers res.body`） |

重复字段按首次出现保序去重；显式 `--select` 完全替代默认预设（`supplied` 为空切片时得到空投影，不与默认合并）。

### 5.2 形状

`selected` 只包含被选择的键，未选择的键必须省略（`Selected` 全是 `omitempty` 指针），不能用 `null` 占位。
`req.headers`/`req.body` 合并进同一个 `request` 对象，`res.*` 合并进 `response`，不因参数顺序重复对象。

- `summary`：`method/url/status/clientIp/startedAt/endedAt/durationMs`。
- `url`：`url/domain`。
- `timing`：`startedAt/endedAt/durationMs/phases`（缺失 phase 输出空数组，不增加 availability 状态）。
- `req.headers`/`res.headers`：同时返回该侧 `headers` 与 `trailers` 两个 block。
- `req.body`/`res.body`：`state/encoding/data/contentType/storedBytes/totalBytes`。
- `rules`：写入 `matchedRules`，每项 `operator/scope/pattern/raw`。

response 尚不存在时，显式选择的 `res.headers` 返回两个 `state:"unavailable"` 空 block，`res.body` 返回固定
unavailable 事实；这是“用户明确要求了这个字段”，不是省略。

正文编码只由已存字节整体是否通过 UTF-8 校验决定，与是否截断无关：`encoding:"utf8"` 时 `data` 逐字节忠实
（保留开头 BOM，重新编码的字节数等于 `storedBytes`），否则 `encoding:"base64"` + canonical base64。
`absent/unavailable/invalid-base64` 的 `encoding`/`data` 为 `null`。

### 5.3 单 item 上限降级

`projection.BoundItem(item, itemBytes)` 按 stream item 形状（含 `itemType/traffic` wrapper，默认 16 MiB）计量：

- 未超限 → 原样返回，`degraded=false`。
- 超限 → 返回只含 `trafficId/source/state/completeness/metadataIssues` 的最小 item（`selected` 为 `{}`），
  `completeness` 追加 `projection-limit`，`degraded=true`。

调用方必须把 `degraded=true` 的 trafficId 交给 `warnings.Aggregate`，否则会出现“静默降级”。这里**不能**让框架
报 `CLI_ITEM_LIMIT_EXCEEDED`：那是 usage 错误，而“字段太多装不下”是记录事实的限制，命令仍应成功。

## 6. warning 聚合

`warnings.Aggregate(captures, projectionLimitedIDs, countScope)` 把 reason 映射成 §4 的 warning code，按
distinct trafficId 计数，同 code 至多一条。每个命令只产生一组 warning，不再提供按 code 合并多组的辅助。

- headers/body warning 附 `requestAffectedCount`/`responseAffectedCount`；其余附 `affectedCount`。
- metadata warning 另附 `issues:[{field,reason,affectedCount}]`（固定字段/原因顺序）与 `unattributedCount`
  （有 metadata reason 但没有 issue 明细的旧记录）；不从 source 汇总倒推每项归因。
- `TRAFFIC_HTTPS_NOT_DECRYPTED`：本次匹配记录**全部**是 CONNECT 隧道时产生一次，附 `affectedCount`、
  `abortedCount` 与 `checks`。全部 aborted → `ca-trust`/`certificate-pinning`；存在 complete 且 status 200 的
  隧道 → `connection-reuse`/`https-intercept`；两者都不满足 → 空 `checks`。它不改变 completeness。
- `COLLECTOR_UNHEALTHY` 及 Collector/Store 相关 warning 不移植（ADR 0018 R27）；Session 健康问题使用已有
  Session 错误码。

`countScope`：search/wait 用 `matched-distinct-traffic-id`，detail 用 `detail-item`。计数范围必须写明，同名
warning 在不同命令下统计对象不同。

## 7. text 渲染

`text.Selected(sel)` 输出 `field:\n<两空格缩进 JSON>` 块，顺序固定为 `summary`、`url`、`timing`、`request`、
`response`、`matchedRules`；`request`/`response` 各自渲染成一个对象（含已选子字段），与 JSON 输出使用同一套
转义策略（不转义 HTML）。`text.MetadataIssues(issues)` 输出单行 `Metadata issues: [...]`，不受 `--select` 影响。

## 8. 过滤器字段读取面（WP3 接线）

`(*capture.Capture).Field(name capture.FieldName) (capture.FieldValue, bool)`：

| 字段名 | 文本 |
| --- | --- |
| `url` / `domain` / `method` / `status` | 对应标量；`status` 转十进制字符串 |
| `req.headers` / `res.headers` | `name: value` 行以 `\n` 连接（重复 header 各自成行） |
| `req.body` / `res.body` | 已存字节的 replacement decoding（非法 UTF-8 折叠成 U+FFFD） |

`FieldValue.State` 是三态：`FieldAvailable`、`FieldTruncated`（拿到了前缀：匹配成功仍成立，匹配失败不能断言
false）、`FieldUnavailable`（缺失/unavailable/invalid-base64/absent/无响应）。未知字段名返回 `ok=false`，
调用方必须报内部错误，不能当 unknown——拼错字段名会让条件永远不匹配且没有诊断。

**零长正文（`empty`）是 `FieldAvailable` 且文本为空串**：`body:""` + `size:0` 与 `body:false` + `size:0` 都
已被证明为 0 字节（§3.6 第 3、5 步），所以 search/wait 里 `req.body="^$"` 这类条件可以匹配它；`absent`
仍然是 `FieldUnavailable`，因为 framing 只说明“本条没有 payload”，不构成“已完整检查为空”的证据（§3.6
第 4 步与 in-flight 记录同理）。这条三值语义的变化只影响零长正文：以前它落在 `unavailable`，任何正文条件
都不可能匹配。

## 9. 规范化与投影约束

| 约束 | 理由 |
| --- | --- |
| 字节信号（`size`/`unzipSize` > 0）强制正文必需 | Whistle 超限时整段丢弃正文但保留字节数，不能把残留 `body:""` 判成 `empty`/`absent` |
| 不做 16 MiB 持久化 envelope 计量，不产生 `capture-limit` | w2x 不落盘；单条预算由 `projection-limit` 承担，避免为每条 capture 序列化一遍 3 MiB 正文 |
| 完整性 reason 删除 Collector/Store 十项 | 没有 Collector、第二缓存、Round Store（§4） |
| 不做 limit-facts/`limit-observations.json` | 该文件属于 Collector 诊断面，ADR 0016 已移除 Collector |
| `capture.Tunnel` 用 `isHttps` 与 CONNECT 判定 | Whistle 只在隧道路径写 `isHttps:true`，比只比 method 更不容易把自定义 method 误判成隧道 |
| `aborted` 也包含 `captureError:true` | 该 sentinel 只在捕获失败时出现；Whistle 当前同时置 `reqError`，这里只兜一层 |
| 域名 host 小写化、IPv6 用 Go 规范化 | 同一主机的多种写法必须得到同一 domain；IPv4-mapped IPv6 会输出 `1.2.3.4` 而不是 `::ffff:102:304` |
| URL 解析用 `net/url` 而非 WHATWG | 不做 IDN punycode 与首尾控制字符裁剪；bare host 为 invalid-value，CONNECT `host:port` 无归因 |
| `rawHeaderNames` 只支持字符串映射 | 非字符串原始拼写按缺失处理并回退到观察拼写；不影响 header 本身是否保留 |
| metadata issue 输出按固定字段/原因顺序 | 固定顺序让两个命令的归因可比 |
| JSON `selected` 的键序与 text 投影块顺序都固定为投影形状顺序，不随 `--select` 参数顺序变化 | JSON 对象本身无顺序语义，`--select` 的保序去重只影响选了哪些字段 |
| 非 UTF-8 正文替换解码用 Go 的折叠规则 | 过滤器只需“像不像”，投影仍逐字节忠实（`encoding:"base64"`） |

## 10. 验证

`internal/traffic/{capture,projection,warnings,text}` 的单测覆盖：普通 HTTP、已解密 HTTPS、CONNECT 隧道、
三种中断 sentinel、in-progress、正文整段丢弃、零长正文（`body:false` + `size:0` 的请求/响应，契约 §10）、
gzip 正文未到、absent 判定与 framing、base64 非法/截断/UTF-8 回退、headers/trailers/rules/timing/metadata 的
每个上限、每个 completeness reason、投影保序去重/未知字段/默认值/可选键省略/3 MiB 截断/单 item 降级、
`matchedRules` scope、warning 聚合与 text 快照。夹具覆盖规范化及投影的成功、缺失与截断形状；规范化与投影约束见 §9。
