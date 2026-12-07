# ADR 0018：检查点 3（search、detail、replay）的实现决定

状态：已采纳（2026-11-06）

检查点 3 实现 `traffic search`、`traffic detail`、`traffic replay`。动工前核对了 DESIGN、COMMANDS、HANDOFF、ADR 0016、早期原型的规格与源码、Whistle 2.10.9 源码和检查点 1 的 get-data 适配器，发现以下几处需要定下来。与 DESIGN、COMMANDS、HANDOFF、ADR 0016 冲突时以本 ADR 为准。

## 用户决定

| 编号 | 决定 |
| ---- | ---- |
| R25 | **search 全量扫描，能下推就下推 URL 条件**。结果按 `startedAt` 倒序取最新 N 条，必须扫到缓存末尾，`--limit` 只限制返回数量。过滤条件里有 URL 或域名的必要条件时交给 Whistle 先筛，只传命中条目的正文。`scannedCount` 改为「w2x 实际求值的条数」，下推时不等于缓存条数；summary 写明本次是否下推，并报告读取字节数。不设扫描预算截断：Whistle 只能从旧往新翻页，截断后得到的是最旧的一段。 |
| R26 | **正则在进程内执行，用软截止**。单字段最多匹配 3 MiB（超出部分按截断的三值语义处理），编译后的程序有指令数上限。早期原型的每批 250 ms 改为在字段之间检查截止，最多超出一个字段的求值时间；search 总预算 5 s 保留，超时如实报错。用户接受：部分 body 正则 search 会比早期原型更容易超时。不建 worker 子进程。 |
| R27 | **错误码去掉 Live Store 与 Collector 的痕迹，并与 wait 统一**。detail/replay 找不到 ID 返回 `TRAFFIC_NOT_FOUND`（取代 `LIVE_TRAFFIC_NOT_FOUND`）；search/detail/replay 读取期间源换代统一用 `SESSION_CHANGED`（取代 `TRAFFIC_SOURCE_CHANGED`）；`COLLECTOR_UNHEALTHY` 等 Collector 相关的码全部删除，改用已有的 Session 健康与身份错误码。skill 同步修改。 |

## 工程默认（已向用户说明）

- **带 `Content-Encoding` 的请求不能 replay**，返回 `TRAFFIC_SOURCE_INCOMPLETE`，reason 为 `request-content-encoded`。Whistle 2.10.9 记录请求体时先解压（`lib/inspectors/data.js:309-314`），解压失败存的是错误栈，缓存里没有线上的原始字节，重放发出去的内容与原请求不同。App 很少压缩请求体，这个限制影响面窄；以后有真实需要再加「gzip 用 Composer 重新压缩」（`lib/service/composer.js` 的 `isGzip` 分支）。用户问过能否单独存一份原始字节：那等于小范围的第二份流量缓存，与 ADR 0016 R20 冲突，不在本检查点做。
- **只下推 URL**。ADR 0016 写的「下推 URL、请求头、IP」改为只下推 URL：过滤 DSL 没有 IP 字段；`reqH:` 匹配的是所有 `name: value` 行拼起来的子串，Whistle 的 header 过滤按具体名字查值，两者不等价；单个 IP 下推在 2.10.9 上不生效（`contracts/whistle-2.10.9-get-data.md`）。能下推的是裸 URL 子串和由 `d:` 推出的 host 子串，Whistle 两边转小写并额外匹配 encodeURIComponent 形式，命中范围是 w2x 的超集，最终仍由 w2x 求值。只在合取分支里取一个必要条件，含 OR 或不能证明等价时不下推。
- **正则的语法差异明确报错**。Go 不支持的构造（lookahead、lookbehind、反向引用、原子组、`\u` 转义等）在读源之前由 w2x 自己预扫源码判定，返回 `FILTER_REGEX_UNSUPPORTED`，不依赖 Go 的报错文字。能编译但含义不同的写法（`\s`、`.`、`i` 的大小写折叠、`[]a]` 等）写进文档和 skill，不做改写。flags `i/m/s` 对应 Go 的 `(?i)/(?m)/(?s)`；`u` 只接受、不改变行为。
- **replay 经过 Session 自己的代理**，Session 与 Record 规则照常生效；发送前再校验一次 Session 身份；`noStore:true` 不写 Whistle 的 composer 历史；POST 之后出错返回 `REPLAY_EFFECT_UNKNOWN`，不自动重试。「明确授权」由 Agent 自己取得，不新增 CLI 确认参数。

## 检查点 1 代码中需要随检查点 3 修正的问题

- get-data 适配器遇到字符串 `statusCode` 时整页失败（`internal/whistle/getdata/response.go` 的 `parseStatusCode`）。Whistle 会给中断请求和 TLS 失败的隧道写 `'aborted'`、`'aborted (502)'`、`'captureError'`（`lib/https/index.js:884`、`lib/tunnel.js:124`），设备没装 CA 时很常见。改为单条记录宽松解析：这类值置 null 并记 metadata issue，外层 envelope 仍严格校验。
- get-data 请求没带 `startSvrLogTime=-3`，每页都会捎带服务端日志。
- 适配器的 Record 只解析了一部分字段，缺 `rules`、`req.ip`、`httpVersion`、trailers、timing、`size` 等投影需要的字段。

## 取代的旧写法

- DESIGN §1.2 第 7 条、§2.1 与 §8.1 关于 regex worker 子进程和 250 ms 硬截止的写法，HANDOFF M3 的同类写法：按 R26。
- ADR 0016「新请求发现」第 1 条的下推范围：按上面的「只下推 URL」。

## 工作包与依赖

```
WP0 契约探针 + 正则基准 ──┬──> WP1 get-data 适配器修正 ─┐
WP2 规范化/完整性/投影 ───┤                              ├─> WP4 源层（准入、身份、边界、coverage）─┬─> WP5 search ─┐
WP3 过滤 DSL/Go 正则/下推提取 ┘                           │                                          └─> WP6 detail ─┼─> 验收脚本
                          └──(Composer 探针)──> WP7 Composer 适配器 + replay（依赖 WP2、WP4、WP6）────────────────┘
```

WP0、WP2、WP3 可并行；WP5 与 WP6 可并行。验收脚本 `scripts/acceptance/checkpoint3.sh` 由协调者在全部合入后写。
