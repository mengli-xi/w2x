# Whistle 2.10.9 get-data 契约结论

- 日期：2026-11-04
- 支持矩阵：仅 Whistle `2.10.9`（`w2 --version` 精确匹配）
- 适配器：`internal/whistle/getdata`
- 集成测试：`internal/whistle/getdata/integration_test.go`（`//go:build integration && unix`；进程组清理依赖 Unix syscall）
- 上游源码（只读核对）：`lib/util/data-server.js` 的 `getIds`、`getList`、`setBody`、
  `removeBase64`、`formatFilter`、`checkItem`、`proxy.getData`，以及
  `biz/webui/cgi-bin/get-data.js`

本文件记录真实 Whistle 2.10.9 上验证到的事实、验证方式、对应测试和适配器设计影响。
不是通用 Whistle 契约：其他版本必须重新跑同一组测试，不能外推。

## 复跑方式

```bash
# 需要 PATH 上同时有 node 和 w2，且 w2 指向 whistle@2.10.9。
go test -tags integration ./internal/whistle/getdata/ -run TestContract -v
```

集成测试在临时 HOME/`WHISTLE_PATH` 下用直接子进程启动 Whistle（不使用 `w2 start`，
不写 `~/.WhistleAppData`、`~/.w2x`，不安装根 CA），本地 `httptest` fixture 通过
Whistle 代理访问，不访问外网。测试结束时停止整个进程组、`Wait` 并删除临时目录。

## 结论总表

| #   | 事实                                                                         | 测试名                                                       | 结果                                     |
| --- | ---------------------------------------------------------------------------- | ------------------------------------------------------------ | ---------------------------------------- |
| 1   | 无过滤分页、`endId`、空缓存字段缺失                                          | `TestContractPaginationAndEmptyCache`                        | 通过                                     |
| 2   | 未知 cursor 的静默回退（长度 > 6 时二分定位）                                | `TestContractUnknownCursorFallback`                          | 通过                                     |
| 3   | URL/请求头过滤、无命中形状、满页 `lastId`、扫描中插入不漏                    | `TestContractURLFilterAndCursorNoLeak`                       | 通过                                     |
| 4   | `ids+status` 省正文、删 headers、`preLen` 语义                               | `TestContractStatusRefresh`                                  | 通过                                     |
| 5   | `composerReqId` 时间探针形状与 `startTime=-1` 必要性                         | `TestContractComposerTime`                                   | 通过                                     |
| 6   | 正文晚于 `endTime` 可见                                                      | `TestContractResponseBodyAfterEndTime`                       | 复现（仅 gzip 变体，8 轮中 7–8 轮）      |
| 7   | 单个字面 `ip` 参数在 2.10.9 不生效（额外发现）                               | `TestContractSingleLiteralIPFilterIsNoOp`                    | 通过（证明未过滤，不是过滤器行为）       |

## 1. 无过滤分页与空缓存

**事实**

- 空缓存 `startTime=0&count=N`：`newIds: []`、`ids: []`、`data: {}`；
  `endId`、`lastId`、`hasNew`、`composerTime` 都在 JSON 中省略，不是 `null`。
- `count=0&startTime=0` 空缓存：`newIds/ids/data` 存在，`lastId` 与 `endId` 同样省略。
- 非空缓存 `count=0`：`lastId` 与 `endId` 都存在且相等。
- 无过滤分页按 cursor 之后连续一段 ID 返回；每页 `lastId` 等于本页最后一条返回记录。
- `endId` 等于响应生成时缓存中的最后一条记录；当 `lastId != endId` 时 `hasNew` 为
  `true`，当二者相等时 `hasNew` 省略（不是固定 `false`）。
- 到达尾部后：`newIds: []`、`lastId` 省略、`endId` 仍存在。
- 页大小上限 100；`count` 必须是 1..100（适配器在本地拒绝 0 和 >100）。

**验证**

发送 7 条本地请求，用 `count=3` 逐页读取并把 `NextDiscoveryCursor` 的输出作为下一页
cursor；核对三页拼接等于一次 `count=100` 的完整 ID 序列，且尾页之后不再产生新 ID。

**对适配器的影响**

- `Response.LastID` / `EndID` 用 `*string` 区分“缺失”与“有值”；缺失是合法事实。
- 发现 cursor 初始 sentinel 使用 `"0"`；空缓存时不推进、不伪造尾部。
- `hasNew` 只作为可选提示，不能把“缺失”当成 `false` 的强断言。

## 2. 未知 cursor 的静默回退

**事实**

`getIds(startTime, count)` 在 cursor 不存在时不会报错：

- cursor 长度 > 6 且落在缓存 ID 区间内：用二分找到第一个大于 cursor 的 ID，从那里继续。
- cursor 早于缓存最早 ID：从缓存开头返回。
- cursor 晚于缓存最后 ID：返回空页（`newIds: []`、`lastId` 省略、`endId` 存在）。
- cursor 长度 ≤ 6（例如 `zzz`）：`ids.indexOf` 失败后 index 保持 0，从缓存开头重新返回。
- 响应没有任何“缺口/淘汰/游标失效”字段。

**验证**

构造不存在的等长游标（`ids[2] + "0"`）确认从 `ids[3]` 开始；用早于/晚于缓存的游标
确认开头重扫与空页；用短游标确认同样从头开始。

**对适配器的影响**

- 不能把“cursor 仍可查询”或“返回成功”当成无缺口证明。
- 观察层需要自己区分 cursor 是否存在；发现阶段不能因为上游静默回退就跳到新尾部。
  契约测试只证明回退行为，不授权适配器把回退结果当作连续数据。

## 3. URL / 请求头过滤与 cursor 推进

**事实**

- `url` 参数是对完整 URL 的小写子串匹配；HTTPS 隧道记录的 URL 带 `tunnel://` 前缀。
- 带过滤时 Whistle 只返回命中条目；从 cursor 之后第一个候选开始扫描，直到累计
  `count` 个命中或扫描到缓存末尾（同步完成，没有跨 tick 竞态）。
- 无命中时：`newIds: []`、`lastId` 省略、`endId` 存在。
- 命中数达到 `count` 时：`lastId` 是最后一个命中；`endId` 可能更靠后（本页未扫完）。
- 命中数未达 `count`（扫到缓存末尾）时：`lastId` 是本页最后命中，`endId` 是缓存尾。
- 在两次分页之间插入新的命中/非命中请求，下一页从 `lastId` 继续即可拿到新命中，
  上述推进规则没有漏项。
- 请求头过滤使用 `name`/`value`，两边都小写后做子串匹配；`name` 存在而 `value` 为空时
  只要求该 header 存在。
- **额外发现**：单个字面 `ip` 参数（如 `ip=10.9.9.9`）在 2.10.9 不生效。源码
  `formatFilter` 把单个 IP 放进 `filter.ip`，但 `checkClientIp` 在 `clientIp !== filter.ip`
  且没有 `clientId`/`ipList` 时仍返回 `true`。只有逗号列表（走 `ipList`）或
  `self`/`clientIp` 等形式才产生过滤效果。

**验证**

发送 `hit1, miss1, hit2, miss2, hit3, miss3`，用 `url=/hit/` 和 `count=2` 分页；
满页后推进到 `lastId`，再插入 `miss4, hit4`，核对第二页拿到 `hit3+hit4`、第三页为空；
用一次无过滤全量读取核对命中集合与页集合完全一致。另发带 `x-token` 的请求验证 header
过滤与无命中形状；用 `ip=10.9.9.9` 验证单 IP 不过滤。

**对适配器的影响**

- 下推 cursor 规则（`NextDiscoveryCursor`）：
  - 无过滤：有 `newIds` 时推进到 `lastId`；否则保持当前 cursor。
  - 有过滤且命中数 == count：推进到 `lastId`。
  - 有过滤且命中数 < count：推进到 `endId`。
  - 空缓存（`endId` 缺失）：保持当前 cursor，`advanced=false`。
  - 只做相等比较，不解析 ID 数字或字典序。
- 首版只允许下推 URL 与请求头条件；`ip` 不能作为唯一过滤依据，Go 侧仍必须完整求值。
- 过滤下推不改变“cursor 存活不等于零缺口”的结论。

## 4. `ids+status` 省正文与 `preLen`

**事实**

`status` 与 `ids` 按下标对齐，每项形如 `<reqLen>-<resLen>`。两侧语义不对称：

| status    | 请求侧                                                       | 响应侧                                                       |
| --------- | ------------------------------------------------------------ | ------------------------------------------------------------ |
| `0-0`     | 完全保留（headers、base64）                                  | 完全保留（headers、base64）                                  |
| `-0`      | 删除 headers、base64、rawHeaderNames（`removeBase64`）        | 完全保留                                                     |
| `0-4`     | 完全保留                                                     | 删除 headers/base64/rawHeaderNames，返回 `preLen: 4` + 后缀  |
| `4-4`     | 删除该侧 headers，返回 `preLen: 4` + 后缀                    | 同左                                                         |
| `0-1000`  | 完全保留                                                     | 删除该侧 headers 与整个 body，没有 `preLen`                  |
| `1000-1000` | 删除该侧 headers 与整个 body，没有 `preLen`                | 同左                                                         |

- 数字段 `k > 0` 时该侧 headers 一定被删除；`k < 当前 base64 长度` 时返回
  `preLen = k` 与 `base64.substring(k)`（按 base64 字符截断），否则整个 body 被删除且
  没有 `preLen`。
- `preLen` 是 **base64 字符前缀长度**，不是解码后的字节偏移；调用方只能用它保存的
  前 k 个 base64 字符拼接后缀，不能按字节偏移改正文。
- 无论 status 内容如何，只要请求带 `status` 字符串，记录的 `url` 与 `rulesHeaders`
  都会被删除；`rules` 只在响应段等于 `"0"` 时保留。
- `ids` 按请求原样回显，包括缓存中已不存在的 ID；`data` 只包含实际存在的记录。
- 因此不存在“只删响应正文但保留响应 headers”的 status 组合；响应 headers 与响应
  正文截断互斥。请求侧 `"0"` 会保留完整请求正文。

**验证**

POST 一条带请求正文和响应正文的记录，先用无 `status` 刷新取完整值，再分别用
`0-0`、`-0`、`0-4`、`0-1000`、`1000-1000` 刷新，断言字段存在性、`preLen` 与
`base64 == 完整值[4:]`，并核对缺失 ID 进入 `MissingRefreshIDs`。

**对适配器的影响**

- 批量刷新只能使用真实已观察的正文长度；不能伪造巨大 offset 后声称正文完整。
- 带 status 的刷新不能用于需要 `url`、请求头或响应头的判定。
- `preLen` 原样暴露给上层，适配器不解码、不拼接、不规范化。
- 完整读取与 status 刷新使用不同的记录校验模式：完整模式要求 `url`、禁止 `preLen`；
  status 模式允许两者缺失。

## 5. `composerReqId` 时间探针

**事实**

`GET /cgi-bin/get-data?startTime=-1&composerReqId=<id>`：

- 空缓存或目标不存在：`composerTime` 字段省略；空缓存同时省略 `endId`。
- 目标存在但在途：`composerTime` 是对象，含 `startTime`（以及 `dnsTime`/
  `requestTime`/`responseTime` 中的一部分），没有 `endTime`。
- 目标已终态：`composerTime` 含 `startTime/dnsTime/requestTime/responseTime/endTime`。
- `composerTime` 只有时间字段；不回传 ID、status、错误标志或正文。
- 该查询固定 `newIds: []`、`ids: []`、`data: {}`、`lastId` 省略；`endId` 按缓存状态出现。
- 不传 `startTime=-1` 时（只传 `composerReqId` + `count`），Whistle 按“最近请求”分页：
  `newIds` 非空、`data` 带完整记录和正文。这正是适配器拒绝该组合的原因。

**验证**

在空缓存上探针不存在 ID；用会阻塞的 fixture 制造在途请求，探针确认有 `startTime`
无 `endTime`；释放后轮询到 `endTime`。另用原始 HTTP（绕过适配器）验证不带
`startTime=-1` 会返回最近请求与正文，而带上后 `newIds` 为空。

**对适配器的影响**

- `NewComposerTimeRequest` 固定写入 `startTime=-1`；结构体字面量也会被
  `validate()` 拒绝。不存在省略该参数的构造路径。
- `composerTime` 缺失表示“当前不可见”，不是错误、也不是永久淘汰证明。
- 探针结果必须绑定已知 ID 与源身份；适配器不提供 ID 回显。
- 即使看到 `endTime`，仍需随后读取完整终态记录。

## 6. 正文晚于 `endTime` 可见

**事实：已复现（限 gzip 变体）**

- 本地 fixture 的普通响应与 chunked 响应：首次读取时 `endTime` 与 `res.base64` 同时可见，
  未复现“endTime 先出现、正文后到”。
- gzip 响应：多轮复现（三次运行的记录分别为 8/8、8/8、7/8 轮）。首次按唯一 URL
  过滤读取时记录已有 `endTime`，但 `res.base64` 缺失；随后 10ms 间隔刷新，正文在
  2s 内出现。这是时序相关现象，不保证每一轮都命中。
- 因此 `endTime` 存在不能证明正文已经可见或完整；也不能把此刻缺失当成永久丢失。

**验证方法**

每轮发送一条带唯一 query 的请求（plain / chunked / gzip 三种 fixture），响应返回后立即
用 `url=<唯一路径>` 做一次发现读取，检查 `endTime` 与 `res.base64`；若正文缺失则
每 10ms 用 `ids` 刷新，最多 2s，记录正文是否出现。共 8 轮 × 3 变体。
测试只有在完全未复现时才 `Skip` 并写明尝试方法；本次复现，因此通过。

**对适配器的影响**

- 适配器只报告“本次响应中正文可用/不可用”，不把缺失转成空正文。
- 观察层在终态提示后需要一次有界完整读取；正文仍不可用时只能报告当前不可用或
  unknown，不能声明永久缺失、完整或零遗漏。
- 固定 sleep 不是可靠方案；本次复现说明延迟依赖响应形态（gzip），需要可配置的有界重读。

## 7. 记录字段形状（源码 + 实测）

- 正常记录包含 `id`、`url`、`startTime`、`req`、`res`，以及可选的
  `dnsTime/requestTime/responseTime/connectTime/endTime`。
- 2.10.9 的 data 记录通常 **没有** `isHttps` 字段；适配器将其视为可选，缺失即 `false`。
  HTTPS 隧道记录通过 `tunnel://` URL 表达，内层请求有各自记录。
- `res.statusCode` 正常是数字；规则 `replaceStatus` 可以写入数字字符串（如 `"404"`），
  中断与 TLS 失败还会写 `"aborted"`、`"aborted (NNN)"`、`"captureError"`（§8）。
  **检查点 3 起适配器不再校验它**：数字、字符串、`null`、其他类型都原样保留成字段事实，
  由规范化层按 `traffic-model.md` §3.4 的规则判成数字、`null` 或 metadata issue（§14）。
- `reqError`/`resError` 只在出错时写 `true`，缺失视为 `false`；`captureError` 同理。
  非布尔值按“未声明”处理（不会让整页失败）。
- `req.headers`/`res.headers` 的值可能是字符串或字符串数组（重复 header）。适配器保留
  JSON 成员顺序与该侧 `rawHeaderNames`/trailers（§14）；单个值类型不符只让该条目变成
  `Invalid`，不再整页失败。
- 正文以 `base64` 返回；适配器保持原样，不解码、不做 UTF-8 规范化。`body`（空串 / 合成
  `aborted` / 解压错误栈 / `false`）、`size`、`unzipSize` 都原样保留。
- `data` 记录 key 只应来自 `newIds` 与 `ids`；出现额外 key、重复 ID 仍按形状非法处理。
  记录自身的 `id` 必须与 key 一致（§14 说明为什么这是唯一保留的记录级形状检查）。

## 适配器错误与校验约定

- 错误码前缀 `WHISTLE_GET_DATA_`，reason 闭合为：
  `configuration-invalid`、`request-invalid`、`request-failed`、`request-timeout`、
  `source-unreachable`、`http-error`、`response-invalid`、`response-too-large`、`cancelled`。
  `source-unreachable` 只表示与控制端口建立连接失败（Session 被 stop/kill 后端口不再监听，§15.9），
  与响应读取中断（`request-failed`）、超时、形状非法分开（§16.5）。
- `Details()` 只含 `reason` 与固定 `path`；不回显 URL、ID、正文、上游错误文本。
- 校验分两层（检查点 3 起）：
  - **信封严格**：`ec`、`data`、`newIds`、`ids`、`data.data`、`lastId`、`endId`、`hasNew`、
    `composerTime` 的缺失、`null`、类型不符仍是 `response-invalid`。这些字段决定调用方能否
    相信“这一页有哪些记录”，不能降级。
  - **单条记录宽松**：字段缺失、`null`、类型不符、字符串 `statusCode` 都保留成事实
    （缺失 / `null` / 字符串 / 数字 / 布尔 / 其他），由规范化层判定并记 metadata issue。
    只有“记录不是对象”与“`id` 不是与 key 一致的非空字符串”仍让整页失败，理由见 §14。
- 请求固定带 `startSvrLogTime=-3`（发现、刷新、`endId` 探针、`composerReqId` 探针都一样）：
  Whistle 据此跳过 `svrLog` 与 `curSvrLogId`（`biz/webui/cgi-bin/get-data.js`），不再每页
  捎带服务端日志。
- 三档超时（首字节 30s、chunk 空闲 15s、总时限 120s）与响应字节上限（默认 64MiB）
  可配置；超限返回 `response-too-large`，不截断后解析。发现请求超限时按页大小减半重试，
  最小到 1；减到 1 仍超限才报错（§14）。三档超时以 `TimeoutProfile` 整体注入，历史查询用
  `DefaultTimeoutProfile()`，新请求观察用 `ObservationTimeoutProfile()`（5s/2s/10s，§16.4）。
- 控制地址只接受 `http://127.0.0.1:<port>`；默认 HTTP 客户端不读取代理环境变量，
  注入的客户端禁止跟随重定向，避免查询离开 loopback。

## 未覆盖 / 后续契约

以下不在检查点 1 的工作包范围内，未在真实 HTTP 上验证（检查点 3 的 WP0 已补上其中一部分，见 §8–§13）：

- `count > 100`、一次请求同时带 `ids` 与发现 cursor 的组合。
- ~~HTTPS CONNECT 记录与 `tunnel://` URL 过滤细节~~：已由 §8 覆盖（隧道、MITM TLS 失败、`url=tunnel://`）。
- ~~缓存淘汰、`reqCacheSize` 边界~~：已由 §11 覆盖；并发清理与读取的毫秒级竞态仍未覆盖。
- 规则/进程所有权/安装发现契约（另有工作包）。
- ~~观察相关的上游事实~~：已由 §15 覆盖（发现 + 锚点、刷新覆盖、`-0` 刷新、压缩正文延迟、缓存清理
  与在途记录、身份字段与空闲开销、HTTPS 记录形态、换实例、SSE）。观察状态机本身与
  `TRAFFIC_CANDIDATE_LOST` / `OBSERVATION_BOUNDARY_LOST` 的语义仍属 WP2 实现与测试范围。

这些能力实现前必须另跑契约测试，不能从本文件外推。

---

以下 8–13 节是检查点 3 开工前的补充探针（WP0）。它们与上面的检查点 1 结论不冲突；若描述同一端点，
以本节更晚实测的细节为准。所有探针在真实 Whistle 2.10.9 + 隔离 HOME/`WHISTLE_PATH` + 本地 fixture 上跑通，
探针代码在 `internal/whistle/getdata/probe_*_integration_test.go`（`//go:build integration && unix`）。
§14 是 WP1 落地后适配器自身的行为变化（不是新的 Whistle 事实）。

复跑：

```bash
go test -tags integration ./internal/whistle/getdata/ -run 'TestProbe' -v -timeout 40m
```

探针直接读 get-data 的完整 JSON，不经过 `internal/whistle/getdata` 的严格解析，因此能记录适配器会拒绝或归一化
的原始形状。**信封是三层的**：`{ec, data:{newIds, data:{<id>: record}, endId, lastId, composerTime, ...}}`；
记录表在 `data.data`，`composerTime` 在 `data`，不在顶层。

## 8. 中断与失败记录

| 场景 | 记录里的事实 | 源码依据 | 探针 |
| --- | --- | --- | --- |
| 上游在响应头之后断开（声明 Content-Length 8192，只发 16 字节后关连接） | `reqError: true`、`req.body: "aborted"`（字符串）、`req.size: 0`；`res.statusCode: 200`（**数字**，不被覆盖）、`res.size: 16`、`res` 没有 `body`/`base64`；`endTime`/`responseTime`/`ttfb` 均存在。客户端侧是 `200` + `unexpected EOF` | `lib/inspectors/data.js:437-479`（handleError 的 Aborted 分支）、`data.js:518-521`（`setResStatus` 在 `data.responseTime` 已存在时提前返回） | `TestProbeInterruptionRecords/upstream_aborts_mid_response` |
| 客户端在响应中途断开 | 与上一行**同样的形状**：`reqError: true`、`req.body: "aborted"`、`res.statusCode` 数字 200、`res.size` 是已写出的部分字节（12）、无正文。3s 内不再变化 | 同上（res `close` → handleError 走 Aborted 分支） | `TestProbeInterruptionRecords/client_aborts_mid_response` |
| HTTPS 隧道，IP host（Whistle 不 MITM，纯透传），客户端不信任自签证书 | 只有一条 **CONNECT 记录**：`url: "127.0.0.1:<port>"`（host:port，无 scheme、无 `tunnel://` 前缀）、`isHttps: true`、`req.method: "CONNECT"`、`res.statusCode: 200`（数字）、`res.headers: {"proxy-agent":"Whistle"}`、没有 `req.size`/`req.body`、**没有** `reqError`/`resError` | `lib/tunnel.js:329`（`url: options.host`）、`lib/tunnel.js:807`（连接建立即写 `code||200`） | `TestProbeInterruptionRecords/ip_tunnel_tls_failure_keeps_a_connect_record` |
| MITM 场景（域名 + `host` 规则映射到本地 TLS fixture），客户端不信任 Whistle 根证书 | 内层 HTTP 记录数 **0**；出现一条 **captureError 隧道记录**：`captureError: true`、`res.statusCode: "captureError"`（字符串）、`req.body: "aborted"`、`reqError: true`、`url: "<domain>:443"`、`isHttps: true`、`req.method: "CONNECT"`、`res.headers: {}`（空对象，且没有 `res.ip`/`res.port`）；`rules` 里能看到命中的 `enable`/`host` 规则。写入是异步的（实测 CONNECT 后 20–90ms） | `lib/tunnel.js:104-124`（`captureError: true` + `emitAborted(data, reqEmitter, 'captureError')`） | `TestProbeInterruptionRecords/mitm_tls_failure_leaves_no_record` |
| 规则 `enable://abortRes` | 客户端看连接被毁（Go 侧 `EOF`）；记录 `res.statusCode: "aborted (200)"`（字符串）、`reqError: true`、`req.body: "aborted"`、`res.headers` 保留上游头、**没有** `res.size` | `lib/inspectors/res.js:1170-1176`（`req.__statusCode = _res.statusCode`）+ `lib/inspectors/data.js:477` | `TestProbeInterruptionRecords/abortRes_rule_writes_aborted_status` |

结论：

- `res.statusCode` 的取值集合实测为：数字（正常/中断但响应头已到）、`"aborted"`、`"aborted (NNN)"`、`"captureError"`。
  适配器必须按单条记录宽松解析（ADR 0018 已定），不能整页失败。
- **不能靠 `statusCode` 判断中断**：上下游中断时它仍是真实状态码 200，唯一信号是 `reqError`（客户端断开也写
  `reqError`，不是 `resError`）和 `req.body:"aborted"`。
- `url=tunnel://` 过滤命中隧道记录：`checkItem` 对 `isHttps` 记录拼 `'tunnel://' + url` 再做小写子串匹配
  （`lib/util/data-server.js:585`）。实测 `url=tunnel://` 与 `url=127.0.0.1:<port>` 各命中 1 条。
- 有 `isHttps` 字段，但只出现在 CONNECT/隧道记录上；内层 HTTPS 请求记录没有它（检查点 1 的结论在这里得到确认）。

- **上游连接被拒不算中断**：经代理请求一个没有监听的端口（如 `127.0.0.1:1`）时，记录**没有** `reqError`/`resError`，
  Whistle 把它自己回给客户端的 502 当成正常响应记下，规范化后 `state` 是 `complete`。要构造 `aborted` 记录，用
  「上游先发响应头再中途断开」。依据：检查点 3 `traffic search` 集成用例在宿主机实测（`internal/commands/traffic`
  的 `TestIntegrationTrafficSearch` 原先按 aborted 断言而失败）。

未覆盖：上游在**响应头之前**断开（连接已建立后断开，按源码应得到 `resError:true` + `statusCode` 502 + 错误栈 body，未实测）；
HTTP/2 或 WebSocket 升级失败；代理链（上游代理）错误。

## 9. `rules` 字段

`TestProbeRuleFields` 在同一个 Session list 里写 `resHeaders`、在 Record list 里写 `reqHeaders`，两边各命中一条后
读一条完整记录：

| 事实 | 取值 |
| --- | --- |
| `rules` 是 `{<protocol>: rule}` 对象，未命中的协议不出现 | `{"enable":…,"reqHeaders":…,"resHeaders":…}` |
| 每个 rule 的字段 | `raw`（整行，如 `127.0.0.1:63817 resHeaders://x-w2x-session=1`）、`rawPattern`（`127.0.0.1:63817`）、`rawMatcher`（`resHeaders://x-w2x-session=1`）、`matcher`、`name`、`pattern`（带尾部 `/`，如 `127.0.0.1:63817/`）、`protocol`（此处 `null`）、`isDomain`、`isRegExp`、`isTpl`、`lineProps`、`not`、`file`、`files`（`null`）、多值算子还有 `list` 数组、以及仅供 UI 的 `url`（`<value>/<path?query>` 这种拼接值，不可当 URL 用） |
| **`file` 不是裸 list 名** | `"File: w2x-session-managed"` / `"File: w2x-record-active-managed"`；依据 `lib/rules/util.js:76` 的 `var file = (type || 'File: ') + name`。Default list 是 `"File: Default"`，mock/service/shadow 规则用 `"Mock Rules"` 等其它前缀 |
| 两份 list 同时生效 | Record 的 `reqHeaders` 让上游收到 `x-w2x-record: 1`；Session 的 `resHeaders` 让响应的 `res.headers` 多出 `x-w2x-session: 1` |
| `rulesHeaders` | 这两条规则下是 `{}`（空对象，不是缺失） |
| 单值算子的 `list` | `enable` 规则有 `list`；`host` 规则没有 `list`（只有单条 rule 字段），因此不能假设每个协议都带 `list` |

注意：带 `ids+status` 刷新时 `rules` 会被上游删除（检查点 1 第 4 节），所以 `rules` 只能从完整读取里拿。

未覆盖：`rulesHeaders` 出现真实值的条件；`style`/`log`/`weinre` 等 UI 专用协议；插件规则（`plugins` 已禁用）；
`file` 前缀在 `Default`/mock 规则上的实测值（只有源码）。

## 10. 正文保留信号

`TestProbeBodyRetention` + `TestProbeLargePage` 的结论。先给两侧正文的取值表，这是适配器做三值语义的唯一依据：

| 观测到的形状 | 含义 | 依据 |
| --- | --- | --- |
| 该侧没有 `body` 键 | 还没有正文事实（在途），或该侧结构上没有正文（如 CONNECT 的 `res`） | 字段由回调写入 |
| `body: false` | 该侧**没有捕获到正文**：既可能是请求/响应本来就没有正文（GET 的 `req.size=0`），也可能是正文**整段丢弃**（`size` 超上限） | `lib/inspectors/data.js:275-296, 356-380`（`reqBody/resBody = false`） |
| `body: null` | 该侧**没有收到字节**：判定这一侧有正文、但一个字节都没收到，`util.formatBuffer(null)` 得到 `null`（键仍存在，不是缺失）。与 `body:false` 一样必须结合 `size` 区分「本来没有正文」与「正文被丢弃」 | `lib/inspectors/data.js` 约 247–253、341–347（`setReqBody`/`setResBody` 里 `body = util.formatBuffer(body); reqData.body = body`）；宿主机实测见下表 |
| `body: ""` + `base64` | 捕获到了字节（Whistle 把 Buffer 转成 base64 后清空 `body`） | `lib/util/data-server.js:216-220`（`toBase64String`） |
| `body: "aborted"` | 中断占位符 | `lib/inspectors/data.js:465-471`、`lib/tunnel.js:33-34` |
| `body: "<From: Whistle… Error: … 栈>"` | 解压失败，存的是**错误栈字符串**（没有 `base64`） | `lib/inspectors/data.js:308-315`、`util.getErrorStack` |

因此 `body:false`/`body:null` 必须结合 `size` 才能区分「没有正文」与「正文被丢弃」；两者都没有截断前缀（没有 `preLen`）。

| 事实 | 取值 | 探针 |
| --- | --- | --- |
| 请求正文 64 KiB | 完整保留：`base64` 存在、`req.size=65536`、无 `unzipSize` | `body_retention/small_body_is_kept` |
| 请求正文 3 MiB | **整段丢弃**：`req.body=false`、无 `base64`、无 `preLen`、`req.size=3145728` | `request_over_limit_is_dropped_whole` |
| 响应正文 3 MiB（带 content-length） | `res.body=false`、`res.size=3145728`、无 `base64`/`preLen` | `response_over_limit_is_dropped_whole` |
| 响应正文 3 MiB（chunked，无 content-length） | 同上：`body:false`、`size=3145728` | `chunked_response_over_limit_is_dropped_whole` |
| 16 MiB 响应 + `enable://bigData` | **保留**（判断是 `size > 16MiB`，等于不丢）：`size=16777216`、base64 长度 22369624 | `TestProbeLargePage` |
| 20 MiB 响应 + `enable://bigData` | 丢弃：`body:false`、`size=20971520` | `TestProbeLargePage` |
| gzip 响应，`endTime` 已出现而正文未就绪 | `res.size=66`（压缩后字节）、无 `base64`、无 `unzipSize`、无 `hasGzipError`；10ms 轮询下 2s 内正文出现（多轮均在第 0 轮复现） | `gzip_response_body_arrives_after_endTime` |

上限（非 strict 模式）：请求侧 1 MiB（`captureStream` 打开时 2 MiB），响应侧 1 MiB（`captureStream` 打开时 2 MiB），
`enable://bigData`/`largeData` 时 16 MiB；`lib/inspectors/data.js:7-11, 194-196, 258, 343`。

**能否区分「正文还会来」和「正文没了」**：能，但要靠 `body` 键本身而不是 `size`——
正文未就绪时该键缺失，确定丢弃或本来没有正文时是 `false`/`null`/`""`（三者只能靠 `size` 区分，见 §10.1），
中断是 `"aborted"`，解压失败是错误栈字符串。
反过来 `res.size > 0` 不能说明正文还在（丢弃时 size 照样是完整字节数）。观察层必须保留「缺失 / false / null /
字符串 / base64」五种事实，不能压成“空正文”。

未覆盖：`config.strict` 打开时的 `MAX_BODY_SIZE=360KiB` 截断、SSE/`captureStream`、媒体类型
（`MAX_RES_BODY_SIZE` 2 MiB 分支）、chunked+gzip 组合、请求侧的 `hasGzipError`（源码里只有响应侧写它）。

### 10.1 零长正文的实测形状

Whistle 2.10.9 上经代理发请求后直接读 `/cgi-bin/get-data`，三条零长正文记录的形状是：

| 请求 | `req` | `res` |
| --- | --- | --- |
| `GET`（无正文）→ 200 `Content-Length: 0` | `size:0, body:false` | `size:0, body:null` |
| `POST` 空正文（`Content-Length: 0`）→ 200 `Content-Length: 0` | `size:0, body:null` | `size:0, body:null` |
| `DELETE`（无 Content-Length）→ 301 `Content-Length: 0` | `size:0, body:null` | `size:0, body:false` |

三条记录都没有 `base64`、`unzipSize` 键；`body` 键存在、值为 JSON `null`（不是键缺失）。所以
「零长正文」不是单一形态：`false` 来自 `util.hasBody` 为假时保留的初始值，`null` 来自
`formatBuffer(null)`，`""` 出现在空 Buffer 被格式化的路径上。规范化必须把三者同等对待，并且只在
`size` 可读且为 0 时判成空正文。

## 11. 扫描边界：缓存清理与锚点

`TestProbeScanBoundary` 用 Whistle 自己的最小容量（见下）验证。**`--req-cache-size` 有 600 的下限**：
`lib/util/data-server.js:10-12` 在模块加载时把 `config.reqCacheSize < 600` 钳到 600，而 `lib/index.js` 是在
`config.extend(options)` 之后才 `require('./lib')`，所以 600 就是可用的最小值，与 `plan.MinRequestCacheSize` 一致。

| 事实 | 取值 | 依据 |
| --- | --- | --- |
| 清理阈值 | `len > MAX_LENGTH`(600) 时每个 tick（6s）检查；`len >= 3×600` 时强制截断到 `2×600=1200` 条 | `lib/util/data-server.js:18-24, 90-200` |
| 实测 | 灌入 1809 条 → 下一个 tick 后可见 1200 条，最早一条由 `<ts>-000` 变成 `<ts>-609`；选定 anchor（第 11 条）被淘汰；anchor 与保留窗口起点之间 **598 条已观察请求静默消失**，响应里没有任何缺口字段 | 同上 |
| 用**被淘汰**的 cursor 翻页 | `startTime=<anchor>` 返回**保留窗口开头**两条（`<ts>-609`、`<ts>-610`），即从缓存开头重启。因为保留窗口起点晚于 anchor，返回的 id 都 `> anchor`，所以**不会重复**，但中间 598 条被跳过且无提示（silent gap，不是 duplicate） | `lib/util/data-server.js:223-241`（`ids.indexOf` 失败且 `ids[0] > startTime` 时 index 保持 0） |
| `startTime=<cursor>&composerReqId=<cursor>` 同请求 | 存活 cursor：正常翻页（`newIds` 2 条）+ `data.composerTime` 出现（含 `startTime/dnsTime/requestTime/responseTime/endTime`）；被淘汰 cursor：`composerTime` **缺失** + `newIds` 从保留窗口开头返回 | `lib/util/data-server.js:928-960`（两者相互独立） |
| URL 过滤 + 扫描中插入 | 第一页 `ids=[hit1,hit2]`、`lastId=hit2`、`endId=miss3`；插入 `miss4,hit4` 后第二页 `ids=[hit3,hit4]`，与全量过滤读取的命中集合完全一致 | `lib/util/data-server.js:912-928` |
| **按时间老化** | 只要 `len > MAX_LENGTH`(600)，**每个** tick 都会删掉 `endTime` 早于 now−2 分钟（`CACHE_TIME`）的记录；强制截断的那一轮里，`preserveLen = len - PRESERVE_LEN(360)` 之后的最末 360 条改用 6 分钟阈值（`MAX_CACHE_TIME`）。没有 `endTime` 的记录不参与时间老化 | `lib/util/data-server.js:18-24`（`CLEAR_INTERVAL`/`CACHE_TIME`/`MAX_CACHE_TIME`/`PRESERVE_LEN`）、`:147-203`（`clearCache`/`isTimeout`） |
| 按时间老化的形状 | `isTimeout` 判定的是 `now - curData.endTime > CACHE_TIME`，与 id 顺序无关，所以**保留集不是 id 顺序上的连续后缀**：任意位置（包括最新一条）都可能先被删。`len` 降到 `<= MAX_LENGTH` 后 `clearCache` 直接返回，保留集就此冻结 | `lib/util/data-server.js:168-202` |

对适配器的要求：

- `composerTime` 在 `data` 对象内部，不在信封顶层；这一点写错会让“锚点是否存在”永远判为 false
  （本工作包第一轮就踩过）。
- 组合查询可以当**存在性检查**：`composerTime` 出现 = 该 ID 当前仍在缓存。但它同时是发现请求，被淘汰时
  `newIds` 会静默从保留窗口开头重启，所以调用方必须在同一响应里同时检查「锚点存在」和「翻页起点是否连续」，
  不能只看 `newIds` 非空。
- **强制截断**是前缀截断（从 `ids` 头部删 `overflow` 条），不是环形缓冲，所以这一分支**不会重复、只会缺口**。
  但这条不适用于**按时间老化**：那个分支按 `endTime` 逐条删（`isTimeout` 的第二项），与 id 顺序无关，
  保留集可以在任意位置出现缺口，最旧的记录也可能比新记录活得更久，甚至最新一条先被删。读取层不能把
  「保留窗口是连续后缀」当作前提，也不能用 id 顺序推断「哪条一定还在」。

未覆盖：清理 tick 与读取在同一毫秒内的竞态；`dumpCount`/`latest` 组合；`count=0` 与截断的交互；
`ids` 刷新已淘汰 ID（检查点 1 已覆盖“原样回显 + 缺失进 MissingRefreshIDs”）。

## 12. 大页

`TestProbeLargePage` 打开 `enable://bigData` 后测量一页响应的字节数（identity 编码，`accept-encoding: identity`，
计入完整 JSON 实体）：

| 条件 | 一页响应字节 | 每条 | 备注 |
| --- | --- | --- | --- |
| 100 条小正文（~60 B） | 226,636 | ≈ 2,266 | 固定元信息开销约 2.2 KiB/条 |
| 4 条 × 8 MiB 正文 | 44,750,012 | ≈ 10.7 MiB | 正文合计 33,554,432，放大 1.334（base64 4/3） |
| 1 条 × 16 MiB 正文 | 22,369,624（base64 字符数） | — | 16 MiB 是保留上限（含等于） |

按实测放大系数（1.334 × 正文 + 2.2 KiB/条）推算 64 MiB 响应上限下的一页能装多少条：
1 MiB/条 → 约 47 条；3 MiB/条 → 约 15 条；8 MiB/条 → 5 条；16 MiB/条 → 2 条。
反过来，如果一页真的装 100 条：8 MiB/条 ≈ 1067 MiB，16 MiB/条 ≈ 2.1 GiB。

结论：“响应超过 64 MiB 时页大小减半”只能是回退路径，不是容量规划——从 100 条减到 5 条需要 5 次减半
（100→50→25→12→6→5）。数据表明更划算的做法是：默认 `count` 不要假设 100 条都能装进 64 MiB，
在读到 `response-too-large` 后按「已知正文长度的最大值」直接缩到上面的条数，而不是逐次减半。

未覆盖：真实混合负载（大小正文同页）；`strict` 模式；Whistle gzip 压缩后的响应字节数（本表是 identity）。

## 13. 其他字段

`TestProbeMiscFields`（普通 HTTP GET，经代理）：

| 事实 | 取值 |
| --- | --- |
| 记录顶层字段 | `connectTime, dnsTime, endTime, id, isSse, nodeVersion, req, requestTime, res, responseTime, rules, rulesHeaders, startTime, ttfb, url, useH2, version`（另有可选 `fc`/`isHttps`/`captureError`/`reqError`/`resError`/`sniPlugin`/`realUrl`/`pipe`/`fwdHost`/`abort`(函数，JSON 中不出现)） |
| `req` 字段 | `body, base64, headers, httpVersion, ip, method, port, rawHeaderNames, size`（可选 `unzipSize`） |
| `res` 字段 | `base64, body, headers, ip, port, rawHeaderNames, size, statusCode, statusMessage`（可选 `unzipSize`/`trailers`/`rawTrailerNames`） |
| `req.ip` | `"127.0.0.1"`，**没有** `::ffff:` 前缀（`ip: req.clientIp`，Whistle 在 util 层做过去前缀） |
| `req.httpVersion` / `useH2` | `"1.1"` / `false` |
| timing | `startTime`、`dnsTime`、`requestTime`、`responseTime`、`endTime`、`connectTime`、`ttfb` 全部出现；`ttfb` 是毫秒差值（实测 1–5） |
| trailers | `res.trailers: {"x-probe-trailer":"trailer-value"}`、`res.rawTrailerNames: {"x-probe-trailer":"X-Probe-Trailer"}` |
| `rawHeaderNames` | 小写名 → 原始大小写（`{"content-type":"Content-Type"}`） |
| 端口类型 | 普通记录 `req.port` 是**数字**（63861）；CONNECT 记录是**字符串**（`"59494"`）。适配器必须宽松解析 |

未覆盖：HTTP/2 记录（`useH2:true` 的字段差异）、WebSocket 帧记录、`realUrl`/`sniPlugin`/`pipe` 的出现条件、
`ttfb` 缺失的场景（例如上下行都在同一 tick 内完成）。

## 14. 检查点 3 WP1：记录级宽松解析与页大小回退（适配器行为变化）

ADR 0018 的「检查点 1 代码中需要随检查点 3 修正的问题」在 `internal/whistle/getdata` 落地，
并新增 `internal/traffic/whistlesource` 把记录映射成 `capture.Source`。本节记录新的适配器
行为与理由；§1–§13 的 Whistle 事实不变。

### 14.1 为什么信封严格、记录宽松

§8 的实测显示中断与 TLS 失败会写出字符串 `statusCode`，设备没装 CA 时很常见。检查点 1 的
严格解析让这类记录整页失败，等于一条坏记录挡住整页可用流量。现在分层处理：

| 层 | 检查 | 失败方式 |
| --- | --- | --- |
| 信封 | `ec`/`data`/`newIds`/`ids`/`data.data`/`lastId`/`endId`/`hasNew`/`composerTime` | `response-invalid`，整页失败 |
| 记录身份 | 记录是对象；`id` 是与 key 一致的非空字符串 | `response-invalid`，整页失败 |
| 记录内容 | 其余字段一律保留事实 | 不失败；规范化层记 metadata issue 或按单条 `NormalizationError` 跳过 |

记录身份为什么仍然整页失败：`data.data` 的 key 与记录里的 `id` 是流量身份，调用方要用它
引用这条记录；适配器没有单条错误通道，也不能凭空发明一个 ID。契约 §7 已经规定 key 与 `id`
不一致属于形状非法。记录内容则相反：`startTime`、`req`、`url` 缺失时，
`capture.Normalize` 会返回 `*capture.NormalizationError`（`$.startTime`、`$.req`、`$.id`）
或记 metadata issue，这正是 `traffic-model.md` §3 约定的单条失败/降级口径。

### 14.2 记录字段事实（`getdata.Record`）

- 每个标量字段是 `getdata.Field`，区分 `FieldMissing`/`FieldNull`/`FieldString`/
  `FieldNumber`/`FieldBool`/`FieldOther`。零值等于“缺失”，不能用它推断 `null`。
  映射包只按这个类型改写成 `capture.Value`（`capture.Missing/Null/Str/Num/Bool/Other`）。
- 携带的事实：`url`、`startTime`、`endTime`、`dnsTime`、`httpsTime`、`requestTime`、
  `responseTime`、`ttfb`、`errMsg`、`isHttps`、`reqError`、`resError`、`captureError`、
  `fc`、`rules`；请求侧 `method`、`ip`、`httpVersion`、`headers`、`rawHeaderNames`、
  `trailers`、`rawTrailerNames`、`body`、`base64`、`preLen`、`size`、`unzipSize`；响应侧
  同样的 headers/trailers/body 事实加 `statusCode`。
- `req`/`res` 缺失、为 `null` 或不是对象时映射成“没有可用对象”（`Record.Req/Res = nil`），
  规范化层据此判 `$.req` 失败或“没有响应”。
- `fc` 在 Whistle 里写数字 `1`（`lib/inspectors/data.js:161`），适配器把 `true` 与 `1` 都
  当 composer 标记，其余取值按未声明处理，避免把设备流量误标成 `w2x replay`。
- `preLen` 仍是 `status` 刷新特有的事实：完整读取出现 `preLen` 说明把刷新响应当成完整记录，
  正文只是后缀，整页 `response-invalid`；刷新模式保留它但不使用（映射不传给规范化层）。
- 记录里其余未使用的字段（`useH2`、`connectTime`、`nodeVersion` 等）不进入 `Record`：
  规范化与投影都不读它们，保留会扩大适配器对外形状而没有消费方。

### 14.3 headers 顺序

`headers`、`trailers` 用按 JSON token 顺序解码的成员列表，而不是 `map[string]any`：
`capture.HeaderSource.Fields` 依赖观察顺序做“保留完整条目前缀”的截断，`rules` 的 operator
顺序决定 `matchedRules` 的输出顺序。一个名字下的多个值仍各自成条。`rawHeaderNames` /
`rawTrailerNames` 只收录字符串值，非字符串值按缺失处理并回退到观察拼写。

### 14.4 页大小减半与响应上限

§12 实测：4 条 8 MiB 正文的一页是 44,750,012 字节（约 42.7 MiB），单条 16 MiB 正文的
base64 是 22,369,624 字节。默认 64 MiB 上限因此至少能装 2 条 16 MiB 正文或 5 条 8 MiB
正文的记录，**不需要调大**：上限本身不是容量规划，调大只会让单次读取占用更多内存。

一页 100 条 16 MiB 正文理论上约 2.1 GiB，因此保留回退路径：发现请求读到
`response-too-large` 时把 `count` 减半重试同一个游标窗口（100→50→25→12→6→3→1），最小到
1；减到 1 仍超限返回 `response-too-large`，不跳过记录、不返回半页。尝试次数由减半收敛，
总时限（120s）覆盖所有尝试。

`Response.PageSize` 是本次实际使用的 `count`（非发现查询为 0）。游标推进必须按它判断
“满页”，否则把一次被缩小的页误判成“扫到缓存末尾”（`NextDiscoveryCursor` 已改为使用它，
并校验 `1 <= PageSize <= RequestedCount`）。

w2x 读 get-data 不请求 gzip：`buildHTTPClient` 在默认 Transport 上设
`DisableCompression = true`，请求不带 `Accept-Encoding: gzip`。原因是 Whistle 的
`lib/util/common.js` 的 `sendGzip`（约 1452 行）会在响应 JSON 超过 512 字节且客户端接受
gzip 时整页压缩，而压缩跑在 Whistle 的单一事件循环里、解压又要 w2x 再做一次；两端都在
loopback，省下的传输字节不值这份 CPU（宿主实测缓存 500 条约 1 MiB 正文、按 23 条一页翻完
22 页：带 gzip 共 14.7s，其中 12.5s 在等 Whistle 出首字节；不带 gzip 共 1.9s）。不压缩时 `Content-Length` 就是解码后 JSON 的字节数，超限仍在读正文
前拒绝；正文与读取计数按解压后字节理解的语义不变。只改了这个客户端，control 与 composer
的客户端保持原样。

### 14.5 新测试

- `internal/whistle/getdata/response_test.go`：单条记录宽松解析、信封严格、记录身份、
  headers 顺序、`rules` 顺序、中断/隧道/`captureError`/`abortRes`/正文丢弃/解压错误栈夹具。
- `internal/whistle/getdata/client_test.go`：响应过大时的页大小减半（Content-Length 预检与
  流式两条路径）、减到 1 报错、非发现查询不重试。
- `internal/whistle/getdata/traffic_integration_test.go`：真实 Whistle 一页读出正常与中断
  两条记录，映射后中断记录 `state=aborted`、正常记录 `state=complete`。
- `internal/traffic/whistlesource/source_test.go`：映射逐字段核对、三种缺失事实、16 MiB
  正文只断言长度、headers 顺序与原始拼写、`rules` 作用域与坏条目。

## 15. 观察（检查点 4 `traffic wait` 契约探针）

- 日期：2026-11-05
- 探针：`internal/whistle/getdata/probe_wait_*_integration_test.go`（`//go:build integration && unix`）
- 复跑：

```bash
go test -tags integration ./internal/whistle/getdata/ -run 'TestProbeWait' -v -timeout 30m
```

宿主机（macOS arm64，node v24.18.0，w2 指向 whistle@2.10.9）实测 11 个用例全 PASS，耗时 **227s**；
其中 `TestProbeWaitCacheEviction` 132s（含 2m5s 老化等待）、`TestProbeWaitIdentityAndCost` 61s（60s 空转轮询）。
探针只读 get-data 原始 JSON，不经过 `internal/whistle/getdata` 的严格解析，也不实现 wait。

本章只记「新请求观察」需要、且 §1–§14 尚未覆盖的事实。§1–§14 的结论不变。

### 15.0 结论总表

| # | 问题 | 结论 | 探针 |
| --- | --- | --- | --- |
| C1 | 发现请求能否同请求核对 cursor 锚点 | 能；`data.composerTime` 与 `newIds` 相互独立，锚点缺失时 newIds 仍可能由静默回退给出记录 | `TestProbeWaitDiscoveryAnchor` |
| C2 | 同请求带 `ids+status` 与发现 cursor 时 `data` 谁赢 | status 版本覆盖发现版本；`newIds` 仍含该 ID，响应无法区分 | `TestProbeWaitRefreshOverwrite` |
| C3 | `status=-0` 对各类记录保留什么 | 请求侧只留非 header 事实（body 会变成空串），响应侧整侧保留；`url`/`rulesHeaders` 必删，`rules` 视响应段而定 | `TestProbeWaitStatusMinusZero` |
| C4 | gzip/deflate 正文晚于 endTime 的延迟 | 208 轮中 187 轮晚到，p50 4–13ms、p99 37–51ms、max 54ms；`body:false` 不会再变成 base64 | `TestProbeWaitBodyArrival` |
| C5 | 锚点被淘汰后续读会不会返回旧记录 | 本次未重复；但回退依赖 ID 字典序，而 count 不补零，不能当作连续性不变量；2 分钟后连最新一条都被删 | `TestProbeWaitCacheEviction` |
| C6 | 清理各分支对在途记录 | 超 N 不删；3N 截断删（请求继续但记录不复活）；6 分钟 abort 只写源码依据 | `TestProbeWaitCleanupInFlight` |
| C7 | 身份字段与空闲轮询开销 | `server.pid` 可每轮绑定实例；空闲轮 1766–1767 B，60s×500ms 轮询 CPU 0.38–0.45% 单核 | `TestProbeWaitIdentityAndCost` |
| C8 | MITM 下 CONNECT 与内层记录 | 被拦截的连接**不写 CONNECT 记录**，未拦截的隧道只有 CONNECT；两者不共存 | `TestProbeWaitHTTPSOrder` |
| C9 | stop/kill/换实例的表现 | 连接被拒；同端口重启后 pid 变、缓存空，只有 pid（加 port/version）能识别换代 | `TestProbeWaitInstanceChange` |
| C10 | SSE 在 endTime 前正文是否增长 | 不增长：SSE 记录始终没有 `res.body`/`base64`，只有 `res.size` 增长；完整事件在 `frames` | `TestProbeWaitSSEStreaming`、`TestProbeWaitStreamingNonSSE` |

### 15.1 C1：发现请求与 `composerReqId` 锚点同请求

**事实**（一次请求：`startSvrLogTime=-3&startTime=<cursor>&count=N&url=<substr>&composerReqId=<cursor>`）

| 场景 | `newIds` | `lastId` | `endId` | `hasNew` | `composerTime` |
| --- | --- | --- | --- | --- | --- |
| 命中 2 条、未满页、缓存尾是不命中记录 | 2 条命中 | 最后一条命中 | 缓存尾（≠ lastId） | `true` | 有（startTime/dns/request/response/endTime） |
| 满页（count=2，还有未扫到的命中） | 2 条命中 | 最后一条命中 | 缓存尾（后面还有命中） | `true` | 有 |
| 满页后续读（cursor=lastId） | 1 条 | = `newIds[0]` | = `newIds[0]` | 省略 | 有（新 cursor 的时间） |
| 无命中 | 空 | 省略 | 缓存尾 | 省略 | 有 |
| 已在尾部 | 空 | 省略 | = cursor | 省略 | 有 |
| 未知等长 cursor | 2 条（静默回退） | 回退页的最后一条 | 缓存尾 | `true` | **缺失** |

- `data` 的 key 恰好等于 `newIds`（本次没有 `ids` 参数时没有额外 key）。
- 锚点存在性与发现结果互不影响：**无命中** 和 **已在尾部** 都仍返回 `composerTime`；未知 cursor 时
  `composerTime` 缺失但 `newIds` 非空。
- 因此「`newIds` 非空」不能当连续性证据，「`composerTime` 缺失」只能说明该 ID 不在 `reqData`。

**源码依据**：`lib/util/data-server.js:882-937`（`proxy.getData`：`newIds` 与 `getList(options.ids)` 两条
独立路径）、`:871-879`（`getNetworkTime`）、`:968-992`（`hasNew`/`lastId`/`endId`）、`:585`
（`checkItem` 对 `isHttps` 记录拼 `tunnel://` 前缀）、`:223-241`（`getIds` 的回退）。

**未覆盖**：`hasNew` 在带 `curReqId`/帧场景下的语义；发现与读取发生在同一毫秒时的字段组合；游标恰好落在
被截断前缀末尾的边界。

### 15.2 C2：发现 + `ids+status` + `composerReqId` 同请求的覆盖关系

**事实**（`startTime=<cursor>&count=10&ids=<a>,<b>&status=0-0,0-0&composerReqId=<cursor>`）

- `newIds=[a,b]`，`ids` 原样回显，`data[a]`/`data[b]` 都是 **status 裁过的版本**：不含 `url`、
  `rulesHeaders`，但请求/响应 headers 与正文都在（`0-0` 语义）。响应里没有任何字段能区分「这条 ID
  同时出现在 `newIds` 与 `ids`」。
- `count=0` 变体（`ids` + `status=-0` + `composerReqId`）：`newIds` 空、`lastId == endId`、`composerTime`
  仍有值，`data` 里是被裁版本（`-0` 删请求 headers、保留响应侧）。
- `status` 项少于 `ids`：缺 status 的 ID 保留完整记录（含 `url`）。
- `ids` 刷新**不受**发现阶段的 `url`/header 过滤影响：过滤无命中时 `newIds` 为空，但 `ids` 指定的
  不匹配记录仍会出现在 `data` 里。
- 只带 `ids`、不带 `startTime` 的刷新会把「末尾 `count` 条记录」当成 `newIds` 返回（本次 3 条，
  正文完整）。适配器的 `KindRefresh` 固定 `startTime=-1`，因此不触发该行为。

**源码依据**：`lib/util/data-server.js:919-937`（发现先 `setData`，随后 `getList(options.ids, options.status)`
再写同一个 `data[id]`）、`:283-310`（`getList`/`setBody`/`removeBase64`）、`:228-231`（缺省游标取尾部）。

**未覆盖**：`ids` 超过一页（>100）时的交互；`status` 与 `url` 过滤同时命中满页时的覆盖顺序（本次只验证了
「发现 + 刷新」这一固定顺序）；`ids` 里出现重复 ID（cgi 会原样传，`getList` 按数组映射，未探测响应形状）。

### 15.3 C3：`status=-0` 在各记录形态下保留的字段

`status=-0` 的规律（源码 `lib/util/data-server.js:283-310`）：只要带 status 就删顶层 `url`、
`rulesHeaders`；`rules` 在响应段为 `"0"` 时保留；请求段 `-` 走 `removeBase64`（删 `headers`/`base64`/
`rawHeaderNames`），响应段 `0` 走 `setBody(len=0)` 原样返回。

| 记录形态 | `endTime` | `reqError` | `res.statusCode` | `res.headers` | `req` 侧 | `res` 正文键 |
| --- | --- | --- | --- | --- | --- | --- |
| 普通终态（POST 有请求/响应正文） | 有 | 无 | 数字 200 | 有 | headers/base64/rawHeaderNames 删；`method/size/ip/httpVersion` 留；`body` 变成 `""` | `base64` 完整保留 |
| 在途（上游还没回响应头） | 缺 | 无 | 缺 | 缺 | 同上 | 缺（`res` 只有 `ip`/`port`） |
| 中断（上游响应头后断开） | 有 | `true` | 数字 200 | 有 | `body:"aborted"` 保留，headers 删 | 缺（无 `body`、无 `base64`） |
| CONNECT（纯隧道） | 有 | 无 | 数字 200 | `{"proxy-agent":"Whistle"}` | `method:"CONNECT"` 留、headers 删；本来就没有 `size`/`body` | 缺 |
| gzip 正文晚到 | 有 | 无 | 数字 200 | 有 | 同普通终态 | 就绪前缺，就绪后 `base64` |

关键细节：

- **请求侧 `body:""` + `base64` 缺失 = 正文不可用**。序列化时 `toBase64String` 把 Buffer 转成 base64
  并把 `body` 置空串，`-0` 再删掉 `base64`；所以「空串 body」不是「空正文」。
- 在途记录的 `res` 只有 `ip`/`port`（`setReqStatus` 写入），`-0` 刷新后仍没有 `statusCode`/`headers`。
- gzip 晚到窗口用 1 MiB 可压缩正文采样到迁移（间隔约 3–30ms）：

```text
missing size=0      end=false
missing size=264462 end=false
missing size=528924 end=true      ← endTime 先于正文
missing size=528924 end=true
base64(len=1398104) size=528924 end=true
```

- `-0` 刷新在上述所有状态里都保留 `res.headers`，因此可以用它观察「正文还没到」而不丢响应头。

**源码依据**：`lib/util/data-server.js:283-310`、`:245-253`；`lib/inspectors/data.js:344-351`（`setResBody`）、
`:521-532`（`setResStatus` 写 `statusCode`/`headers`）、`:446-479`（中断分支）。

**未覆盖**：非零 `preLen` 与「正文还没到」的组合；解压错误栈 body 的 `-0` 刷新（只覆盖了完整读取）；
`captureError`/`abortRes` 记录的 `-0` 刷新（§8 只有完整读取）。

### 15.4 C4：压缩正文晚于 `endTime` 的延迟分布

208 轮 = 4 变体 × 4 正文大小（1 KiB / 32 KiB / 256 KiB / 1 MiB）× 13 轮，正文为「一半随机一半全零」
的可压缩数据（压缩后仍在 1 MiB 上限内；1 MiB 正文压缩后 528,924 B）。每轮：响应结束后立刻按唯一 URL
发现读取，`endTime` 已存在但 `res.base64` 缺失时每 5ms 用 `ids` 重读，直到出现（上限 3s）。

| 变体 | 轮数 | 首读即见正文 | 晚到 | p50 | p99 | max |
| --- | --- | --- | --- | --- | --- | --- |
| gzip + chunked | 52 | 4 | 48 | 13.465ms | 41.052ms | 42.177ms |
| gzip + content-length | 52 | 5 | 47 | 3.961ms | 37.075ms | 38.776ms |
| deflate + chunked | 52 | 4 | 48 | 4.449ms | 40.304ms | 43.156ms |
| deflate + content-length | 52 | 8 | 44 | 5.015ms | 50.666ms | 53.508ms |

（延迟口径：`正文首次可见时刻 - 记录 endTime`，含探针自身的读取往返，是上界。）

- 187/208 轮首读时 `endTime` 已存在而正文缺失 → 「endTime 存在」**不能**证明正文可见，这是常态而不是偶发。
- 每轮解压结果与原文逐字节一致；所有压缩轮次都写了 `unzipSize`（= 解压后长度），且 `res.size` = 压缩后字节数。
- `content-encoding: gzip` 但正文没有 gzip 魔数：`res.hasGzipError: true`、正文是**原始字节的 base64**
  （28 B → base64 40 字符）、没有 `unzipSize`、没有错误栈。
- `content-encoding: br` 但正文不是 brotli：正文是**错误栈字符串**（实测 279 字符）、没有 `base64`、
  没有 `hasGzipError`。这证明运行时确实有 `BrotliDecompress`（否则走 `noop`，正文会变成原始字节的 base64）。
- 3 MiB 未压缩响应：`res.body:false`、`size=3145728`，随后 2s 内多次刷新都保持 `false`，不会再变成 base64。

**源码依据**：`lib/inspectors/data.js:386-411`（`stream.end` 里异步 `unzipBody` 回调才 `setResBody(true)`）、
`:211-224`（`setUnzipSize`）、`:353-385`（正文写入与丢弃）；`lib/util/zlib.js:4-6`（`async-limiter`
并发 10）、`:55-95`（gzip 魔数、br、deflate 分支）；上限见 §10。

**未覆盖**：`br` 的**成功**解压（Go 标准库没有 brotli 编码器，且本包不允许新增依赖，只能用「声明 br 但正文
不合法」证明解压被尝试）；并发 >10 个大正文时 `async-limiter` 的排队延迟（本探针串行发送）；多重
`content-encoding`、stric 模式、`enable://captureStream` 下的请求侧流式正文。

### 15.5 C5：缓存清理、被淘汰锚点与二分回退

**事实**（`reqCacheSize=600`，即 2.10.9 的最小值）

- 灌入 1800 条（=3×600）后下一个 6s tick 触发强制截断：可见 1200 条（=2×600），删掉前 600 条前缀。
- 选定第 301 条为 anchor 并被淘汰；用 `startTime=<anchor>` 续读得到 100 条（`count=100`），首条是
  **保留窗口起点**（`<ts>-601`），`lastId` 是本页最后一条，`endId` 是缓存尾。
- 本次回退**没有**返回 anchor 之前的记录（没有重复），返回的 ID 全部在当次缓存里。
- 但 ID 形如 `<startTime>-<count>`，`count` 单调递增且**不补零**（`lib/util/data-server.js:310`：
  `data.startTime + '-' + ++count`），同毫秒内字典序与到达顺序在 9→10、99→100 处相反；`getIds` 的
  二分回退（`:229-241`）正是按字典序定位。所以「回退后的续读连续」不能作为观察层的不变量，探针只断言
  「返回的 ID 必然属于当前缓存」。
- 灌入后所有记录都老化超过 2 分钟时（实测等待 **2m5s**），缓存被整体清空：1200 条全删，**包括最新一条**。
  清空后：`count=0` 返回 `{newIds:[], ids:[], data:{}}`，`lastId`/`endId` 都省略、`composerTime` 缺失；
  用最新 ID 的 `count=2` 续读同样是空页且 `endId` 省略。
- 强制截断（`len>=3N`）是前缀截断，不是环形缓冲：被淘汰区间不会重复出现，但缺口没有任何响应字段。
  这一结论只覆盖强制截断；按 `endTime` 的时间老化会删掉任意位置的记录（见 §11）。

**源码依据**：`lib/util/data-server.js:147-200`（`clearCache`：`len<=MAX_LENGTH` 直接返回；`len>=3N` 前缀
截断到 2N；否则只删 `endTime` 超过 2 分钟的；`preserveLen` 之外用 6 分钟阈值）、`:223-241`（`getIds`
回退）、`:310`（ID 拼接不补零）。

**未覆盖**：清理 tick 与读取在同一毫秒的竞态；`dumpCount`/`latest`；部分老化（新旧混合）时的删除顺序；
被淘汰区间内跨「计数位数」边界的回退（本次 anchor 与保留窗口都在同一计数位数内）。

### 15.6 C6：清理各分支与在途记录

**事实**

- 651 条（>N，<3N）经过 ~9s（至少两个 6s tick）：在途记录与全部新近记录都保留（可见 651 条）；
  只有 `endTime` 存在且超过 2 分钟的记录会被删，在途记录没有 `endTime`。
- 灌到 1851 条（≥3N）后下一个 tick 强制截断：可见 1200 条，**第一条在途记录被删除**，而请求仍在进行；
  该 ID 的 `composerReqId` 探针同时消失。
- 放行请求后，被删记录**不会**重新出现在缓存里（`handleRequest` 只在请求开始时注册），`composerReqId`
  仍然缺失。

**源码依据**：`lib/util/data-server.js:180-199`（`isTimeout`、`i < overflow` 无条件删、保留分支的
`curData.abort(true)`）；`:311-325`（`handleRequest` 只在开始时写 `reqData[id]`）。

**未实测（只写源码依据）**：缓存超过 N 时，`startTime` 超过 6 分钟的在途记录会在保留分支里被调用
`curData.abort(true)`（`lib/util/data-server.js:196`）。按 `lib/inspectors/data.js:176-184` 的定义
（`clear === true` 只把 `data/reqData/resData/reqBody/resBody` 置 `false` 并标记 `cleared`），它**清空捕获
数据但不取消 HTTP 请求**，记录仍留在 `ids` 里但内容不再更新。等待 6 分钟成本过高，本包没有实测。

### 15.7 C7：源实例身份与空闲轮询开销

**身份字段**（每轮 get-data 都返回）

- 信封顶层：`allowMultipleChoice clientIp custom1 custom2 data disabledAllPlugins disabledAllRules
  disabledPlugins ec enableHttp2 enabledCount hasInvalidCerts interceptHttpsConnects list plugins server
  supportH2 svrLog version`。
- `server`：`baseDir bip dnsOrder doh host ipv4 ipv6 ipv6Only isWin latestClientVersion latestVersion mac
  nodeVersion pInfo pid port rulesMFlag verbatim version`。
- 实测：`server.pid` == 测试启动的 node 进程 PID（66417），60s × 500ms 轮询 120 次没有变化；
  `server.port` == 监听端口；`version=2.10.9`；`nodeVersion=v24.18.0`；`whistleId` 缺失（未登录）；
  `mac` = `<client ip>\n<storage>`；`baseDir` 是 `WHISTLE_PATH` 的哈希（不同临时目录不同）。

**空闲轮询开销**

- 空闲 `count=0` 一轮响应 **1766–1767 字节**（20 轮，avg 1766）。
- 本实例上「带 `startSvrLogTime=-3`」与「不带」都是 1767 字节：没有流量时 `svrLog` 本来就是空数组，
  `-3` 主要省掉 `curSvrLogId` 而非日志内容。
- 60s × 500ms（120 轮）空闲轮询：0 失败、`server.pid` 不变；Whistle 进程 CPU 增量 **230ms / 270ms**
  （两次运行，约 **0.38% / 0.45%** 单核）。按 120 轮折算约 2ms CPU、1.8KB 响应/轮，即 ~212KB/分钟/观察者。
  该数值是上界：探针每轮新建 HTTP 连接（没有复用 keep-alive）。

**源码依据**：`biz/webui/cgi-bin/util.js:22-78`（`getServerInfo`：`pid: PID`、`port`、`baseDir`、
`mac: req.ip + '\n' + config.storage`）、`biz/webui/cgi-bin/get-data.js`（`startSvrLogTime == -3` 时
`curSvrLogId` 省略、`lastSvrLogId` 代替、`svrLog: []`）。

**未覆盖**：多观察者并发时的 CPU 分担；keep-alive 复用连接后的字节/CPU（应更低，未测）；Whistle 压缩响应；
`pInfo`（进程拓扑）在 pfork 模式下的含义。

### 15.8 C8：HTTPS 连接上 CONNECT 记录与内层 HTTPS 记录

**事实**（两个独立实例：一个有规则，一个没有规则）

| 场景 | 记录 | `url` | `isHttps` | `req.method` | `res` |
| --- | --- | --- | --- | --- | --- |
| MITM 成功（`* enable://intercept` + `host` 规则，客户端 `InsecureSkipVerify`） | **只有内层 1 条** | `https://<domain>/c8/inner?...` | 无该字段 | `GET` | 数字 200、`base64`=11 B |
| 同上，`url=tunnel://<domain>` 过滤 | **0 条** | — | — | — | — |
| 纯隧道（IP host、实例无规则、客户端不信任自签证书） | **只有 CONNECT 1 条** | `127.0.0.1:<port>` | `true` | `CONNECT` | 数字 200、`headers={"proxy-agent":"Whistle"}`、无 `size`/`body` |
| 同上，marker（客户端 URL 里的 query）过滤 | 0 条（没有内层记录） | — | — | — | — |

- 被拦截的连接**不写 CONNECT 记录**：源码在命中拦截时直接 `dispatch(...)` 并 `return`
  （`lib/tunnel.js:249-282`），创建 CONNECT 数据记录的 `handleTunnel` 不执行。
- 所以「CONNECT 记录与内层记录出现在同一连接上」不会发生：一个 TLS 连接只产生其中一种。等待 CONNECT
  之后再出现内层记录会永远等不到；反过来把 CONNECT 记录当成内层请求也不成立（它没有 `req.size`/`body`，
  `res` 只有 `proxy-agent` 头）。
- 时间差（仅供量级参考）：MITM 下客户端请求发出到内层记录 `startTime` 30ms、`startTime→endTime` 9ms；
  纯隧道下请求发出到 CONNECT `startTime` 2ms、`startTime→endTime` 2ms。
- `d:` 推出的 host 子串下推：
  - MITM 场景只命中内层记录 1 条；
  - 纯隧道场景命中 CONNECT 记录（`url=127.0.0.1:<port>`），但该候选没有请求/响应事实。
  两种场景都不会误命中对方，但**命中 CONNECT 时不能当作匹配目标**。
- 另需注意：`enable://intercept` 经 `lib/util/index.js:2023`、`:2213-2217` 写入 `req._filters.intercept`，
  使 `isCustomIntercept()` 对所有 host（含 IP）成立；因此「纯隧道」探针必须使用没有写规则的实例，
  否则 IP 连接也会走拦截 + `captureError` 路径。

**源码依据**：`lib/tunnel.js:201-215`（`isIntercept`）、`:249-282`（拦截分支 `dispatch` + return）、
`:317-330`（CONNECT 记录创建）、`:806-810`（上游连上即写 `responseTime/endTime` 与 `statusCode=code||200`）、
`:104-124`（`captureError` 记录，见 §8）；`lib/inspectors/data.js:172`（内层记录 `url` 是完整 URL）；
`lib/util/data-server.js:585`（`tunnel://` 前缀匹配）。

**未覆盖**：`wss:`/WebSocket 隧道记录；`enable://capture`、`--intercept` 属性与规则的组合；SNI 插件；
HTTP/2 内层记录；MITM 但 TLS 握手失败（§8 已覆盖 `captureError`）。

### 15.9 C9：外部 stop、kill 与同端口换实例

**事实**

- 正常 `stop`（对测试实例自己记录的进程组发 SIGTERM 并 `Wait`）：随后 get-data **连接被拒**
  （`dial tcp 127.0.0.1:<port>: connect: connection refused`）。
- 对记录的 PID 发 SIGKILL：同样**连接被拒**（没有出现「子进程继续应答」的情况）。
- 同一端口、同一 storage 重启新实例：`server.port`、`mac`（=client ip + storage）、`version`、
  `nodeVersion` 都一样，`server.pid` 变化（75025 → 75063），`baseDir` 不同（探针用不同临时
  `WHISTLE_PATH`；生产同一 Session 下该字段应相同，观察层不应依赖它）。
- 新实例缓存为空：`count=0` 没有 `newIds`/`endId`；用旧 ID 续读为空、`composerReqId` 缺失。

**结论**：观察者识别「换了实例」只能靠每轮响应里的 `server.pid`（辅以 port/version），并且必须把
「连接被拒/超时」当作源故障而不是「没有新请求」。端口和 storage 都可能在换代后不变。

**源码依据**：缓存是进程内模块变量（`lib/util/data-server.js:31-38` 的 `ids`/`reqData`），进程退出即消失；
`server.pid` 来自 `biz/webui/cgi-bin/util.js:30` 的 `process.pid`。

**未覆盖**：stop/kill 期间（进程退出、端口尚未释放）的竞态窗口；pid 复用（理论上同一 pid 被新进程复用）；
w2x 自己的 session 记录（handler/identity nonce）与 `server.pid` 的对齐方式（属 WP2 设计）。

### 15.10 C10：SSE 与长流式响应的正文

**事实（SSE，`text/event-stream`）**

- 记录带 `isSse:true`（还有 `isCse:true`）；`endTime` 在流结束前始终缺失；`res.size` 随事件增长
  （85 → 544 字节，约 860ms 内 8 次采样，单调不减）。
- `res` 里**从头到尾没有 `body`、也没有 `base64`**（终态也一样）。原因：`setResBody` 在 `isSse` 分支
  只把残余交给 `parseFrame`，从不写 `resData.body`（`lib/inspectors/data.js:344-351`）。
- 完整事件在 `framesCache`：`startTime=-1&curReqId=<id>` 一次读到 16 条 `frames`
  （字段 `base64/bin/frameId/isClient/length/reqId`），解压后合计 240 字节。`frames` 是 SSE 正文的
  唯一出口。
- `status=-0` 刷新：响应 **2607 字节**，同实例 `count=0` 空轮询基线 **1823 字节**（差 784 B）；
  `res.headers`/`res.size` 保留、`req.headers` 删除、正文仍然缺失。

**事实（非 SSE 的持续写出）**

- `res.size` 随 chunk 增长，`endTime` 缺失期间 `res.body` 一直 missing：`captureStream` 关闭时正文只在
  `stream.end` 才写（`lib/inspectors/data.js:331-340`），所以轮询读不到增量正文。

**源码依据**：`lib/inspectors/data.js:77-133`（`parseFrame`：完整事件 emit 给帧缓存，只留残余）、
`:344-361`（`setResBody`/`isSse`）、`:364-385`（写入时累计 `res.size`）；`lib/util/data-server.js:335-372`
（`decodeData`/`handleFrame`/`getFrames`）、`:990`（`frames` 字段）、`lib/util/index.js:4004`
（`MAX_FRAME_PAYLOAD=1 MiB`，单帧切分）。

**对观察层的含义**：SSE/长流式记录不能用 `res.base64` 求值正文过滤或当作终态正文；要么把正文判为
`unknown`，要么显式走 `frames`（本次只验证了 `frames` 有内容，未验证其截断/淘汰语义）。

**未覆盖**：SSE 正文超过 `MAX_RES_BODY_SIZE`/`MAX_PAYLOAD` 时的帧切分与 `MAX_FRAMES_LENGTH` 淘汰；
`x-whistle-custom-frame-separator`；WebSocket 帧；`enable://captureStream` 下非 SSE 响应是否暴露增量正文。

### 15.11 对 WP2（`traffic wait` 实现）的直接约束

- 发现与锚点核对可以合并成一次请求，但**必须**用 `data.composerTime` 判断锚点存在性；`newIds` 非空不能
  证明连续，`composerTime` 缺失也不证明没有新记录。
- 不要把 `ids+status` 与发现放在同一次请求里同时消费：同一 ID 的完整版本会被 status 版本覆盖，
  同一响应里无法区分。要么分开请求，要么只对不含 `status` 的刷新读取完整记录。
- 请求侧 `body:""` + 无 `base64` 表示正文不可用（`-0` 刷新），不能当空正文。
- 终态提示（`endTime`）与正文可见性无关：压缩响应几乎必然先在 `endTime` 后 4–54ms 才见正文，
  必须有有界重读，且「正文缺失」不能立刻判为永久丢失。
- cursor 被淘汰后上游会静默回退并从保留窗口重启：必须用锚点存在性 + 起点连续性双重判断，报
  `OBSERVATION_BOUNDARY_LOST`；同理，被 3N 截断的在途候选必须报 `TRAFFIC_CANDIDATE_LOST`。
- 实例身份用 `server.pid`（+port/version）绑定，连接被拒/超时按源故障处理；不要用 storage/端口判断换代。
- `d:` 推出的 host 子串在两种 TLS 形态下都会命中上游记录，但命中 CONNECT 记录时该候选没有 HTTP 事实，
  不能当作匹配目标；SSE 记录没有正文，正文过滤对这类记录只能判 unknown 或走 `frames`。

## 16. 检查点 4 WP2：观察用适配器能力（适配器行为变化）

本节记录 `internal/whistle/getdata` 为检查点 4（`traffic wait`）补齐的能力。§15 是 Whistle 事实，
本节是适配器怎么用这些事实；观察状态机、轮询循环与 `traffic wait` 命令本身不在本节范围（WP3–WP5）。

### 16.1 发现 + 锚点存在性同请求

新增 `NewAnchoredDiscoverRequest(cursor, count, filter, anchor)`：query 形状与普通发现相同，额外带
`composerReqId=<anchor>`（探针 `TestProbeWaitDiscoveryAnchor`，契约 §15.1）：

```text
startSvrLogTime=-3&startTime=<cursor>&count=<N>[&url=<下推过滤>]&composerReqId=<anchor>
```

- 锚点存在性只取自 `data.composerTime` 是否出现，落在 `Response.Anchor`
  （`AnchorCheck{ID, Present, Time}`）。`Present=false` 表示该 ID 不在当前缓存里；`newIds` 是否为空
  与它无关（无命中、已在尾部都可能返回 `composerTime`；未知游标时静默回退仍可能给出 `newIds`）。
- 普通 `NewDiscoverRequest` 不带 `composerReqId`，`Response.Anchor` 恒为 `nil`。`nil` 表示“没有核对”，
  调用方不能把它当成“锚点已淘汰”。
- `cursor == InitialCursor`（初始哨兵 `"0"`）时拒绝带锚点（`request-invalid`，`$.anchor`）：哨兵不对应
  任何真实记录，带上它只会被上游当成未知 ID，把“还没建立锚点”误判成“锚点已被淘汰”。适配器不静默
  丢掉锚点。
- 响应出现预期外的 `composerTime`（没核对锚点的请求，或锚点对象形状非法）仍是 `response-invalid`
  （`$.data.composerTime*`）：`composerTime` 属于信封，不降级成额外收获。
- 锚点核对不改变发现语义：`Response.Kind` 仍是 `discover`，`NextDiscoveryCursor` 照常按
  `newIds/lastId/endId/PageSize` 推进。

### 16.2 发现与 `ids+status` 不能混用

`New*DiscoverRequest` 没有 `ids/status` 参数，`Request.validate()`（含结构体字面量）继续拒绝该组合
（`request-invalid`，`$`）。依据契约 §15.2（C2）：同一 ID 的完整版本会被 status 版本覆盖，响应里没有
任何字段能区分。轻量刷新与发现必须是两次请求。

### 16.3 `-0` 轻量刷新：部分记录与正文不可用

`NewRefreshRequest(ids, statuses)` 本来就支持 `status=-0`（`validStatus` 接受空段）。检查点 4 补上
“怎么把这种响应交给调用方”：

- `Response.StatusRefresh=true` 表示这次刷新带了 `status`：记录缺 `url`、`rulesHeaders`、`rules`
  （响应段不是 `"0"` 时）与该侧 `headers/base64` 是上游按 §4/§15.3 删除的，**不是丢数据**，调用方必须
  按“部分记录”使用，不能当完整记录。缺字段本身不会让整页失败（记录级宽松，§14.1）。
- `Body.State()` 把单侧正文的字段事实压成 `BodyNotObserved` / `BodyCaptured` / `BodyStripped` /
  `BodyDropped` / `BodyInterrupted` / `BodySyntheticText` / `BodyOther`。其中
  **`body:""` 且没有 `base64` = `BodyStripped`（正文不可用），不是空正文**（§15.3：`-0` 先
  `toBase64String` 再 `removeBase64`）；真正的零长正文是 `base64` 存在且为空串（`BodyCaptured`）。
  `BodyDropped`（`body:false`）与“本来没有正文”仍要靠 `size` 区分（§10）。
- `preLen` 语义不变（§4、§14.2）：它只是 base64 后缀长度，适配器不解码、不拼接。

### 16.4 三档超时档位

`Options.Timeouts *TimeoutProfile` 整体注入三档时限（首字节 / chunk 空闲 / 总时限）；`nil` 表示
`DefaultTimeoutProfile()`，档位里的零值字段补默认值，负值按 `configuration-invalid`
（`$.timeouts.*`）拒绝。两个预置：

| 档位 | 首字节 | chunk 空闲 | 总时限 | 用途 |
| --- | --- | --- | --- | --- |
| `DefaultTimeoutProfile()` | 30s | 15s | 120s | `traffic search/detail/replay` |
| `ObservationTimeoutProfile()` | 5s | 2s | 10s | 新请求观察的每轮轮询 |

观察档位的取值理由：

- 首字节 5s：Whistle 是本机进程，空闲一轮响应约 1.8 KB（§15.7）；5s 覆盖调度/GC/并发观察者排队，
  同时把“源卡住”的发现时间从 30s 压到两轮轮询量级。
- chunk 空闲 2s：压缩正文晚到实测 p99 37–51ms、max 54ms（§15.4），ADR 0019 R30 的有界重读窗口是
  500ms；2s 是它的 4 倍，更大的相邻字节间隔已不属于“正文晚到”。
- 总时限 10s：首字节 5s 之外留一页在本机读完的余量；单轮超过 10s 时观察层应按源故障结束。

档位在构造期固定，`Do` 的重试共用同一个总时限（§14.4 不变）。历史查询的默认值不变。

### 16.5 源不可达与错误分类

Session 被 stop/kill 后控制端口不再监听，请求连接被拒（§15.9，探针 `TestProbeWaitInstanceChange`）。
适配器把它报成新 reason `source-unreachable`（`WHISTLE_GET_DATA_SOURCE_UNREACHABLE`），判定依据是
错误链里的 `*net.OpError` 且 `Op == "dial"`，不看错误文本、不绑定具体 errno。与相邻原因的分界：

| 场景 | reason |
| --- | --- |
| 连接建立失败（refused / no route / 名字解析失败） | `source-unreachable` |
| 响应体读到一半断开 | `request-failed` |
| 首字节 / chunk 空闲 / 总时限到点 | `request-timeout` |
| 调用方取消 | `cancelled` |
| 非 2xx、JSON 形状非法、超过字节上限 | `http-error` / `response-invalid` / `response-too-large` |

### 16.6 源实例身份

`Response.Server`（`ServerIdentity{PID, Port, Version}`）来自信封的 `server` 对象与顶层 `version`
（§15.7）。解析刻意宽松：`server` 缺失时是 `nil`，`pid`/`port` 不是正整数（类型不符、`null`、0、负数、
超出 int32）时为 0，`Version` 缺失时回退 `server.version`。理由：身份与“这一页有哪些记录”无关，
`search/detail/replay` 不需要它，不该因为一个展示字段整页失败。

观察层**必须**自己要求 `Server.Known()`（正整数 PID），并把它当作每轮绑定实例的依据：同端口、同
storage 重启后只有 `pid` 会变（§15.9），`port`/`version`/`mac`/`baseDir` 都不可靠。缺身份时按源故障
结束观察，不能声称“仍是同一个实例”。

### 16.7 测试

单测（`httptest`；沙箱禁止绑定 loopback 端口时 `skip` 并写明原因）：

- `request_test.go`：锚点请求 query 逐项断言（与 `TestProbeWaitDiscoveryAnchor` 的 `probeWaitPageQuery`
  一致）、锚点/cursor 校验、`InitialCursor` 带锚点被拒、发现与 `ids+status` 组合构造失败。
- `response_test.go`：锚点在/不在/预期外 `composerTime`、`-0` 部分记录与 `Body.State()`、
  `server.pid` 解析与缺失、`Response.StatusRefresh`。
- `client_test.go`：锚点参数真的上线、观察档位首字节 5s 生效（阻塞 handler）、chunk 空闲与总时限
  读档位、连接被拒报 `source-unreachable`、读取中断仍是 `request-failed`。
- `cursor_test.go`：带锚点的发现页照常推进游标。

集成（`//go:build integration && unix`，真实 Whistle 2.10.9 + 隔离 HOME/`WHISTLE_PATH`）：
`wait_integration_test.go` 的 `TestWaitAdapterRequests` 发一条真实请求后做一次发现 + 锚点核对、
一次未知锚点核对、一次 `-0` 刷新、读 `server.pid/port/version`，最后 stop 实例并断言错误为
`source-unreachable`。

相关契约：[Whistle 2.10.9 `/cgi-bin/sessions` 契约结论](whistle-2.10.9-sessions.md)（method/status 下推的候选接口，未采用）。
