# Whistle 2.10.9 Composer 契约结论（replay 用）

- 日期：2026-11-06
- 支持矩阵：仅 Whistle `2.10.9`；其它版本必须重跑同一组探针，不能外推。
- 探针：`internal/whistle/getdata/probe_composer_integration_test.go`
  （`//go:build integration && unix`，`TestProbeComposer` + `TestProbeGzipRequestBodies`）。
- 上游源码（只读核对）：`lib/service/composer.js`、`lib/service/compose-data.js`、
  `lib/service/service.js`、`biz/webui/lib/index.js`、`lib/util/common.js`（`hasRequestBody`/`checkHistory`）、
  `lib/inspectors/data.js`（重放请求的记录形状）。
- 相关 ADR：`docs/adr/0018-checkpoint3-traffic-query.md`（replay 的工程默认）。

本文件只记录实测事实与源码依据，不规定 w2x 的输出 schema。每条都标了探针名，便于复跑核对。

复跑：

```bash
go test -tags integration ./internal/whistle/getdata/ -run 'TestProbeComposer|TestProbeGzipRequestBodies' -v -timeout 20m
```

## 1. 端点与请求体上限

| 事实 | 依据 | 探针 |
| --- | --- | --- |
| replay 用 `POST /cgi-bin/composer`，JSON body；body-parser 之后由 service 处理 | `biz/webui/lib/index.js:531`、`lib/service/service.js:423` | 全部 composer 探针 |
| `/cgi-bin/composer` 单独注册在 webui 的 `/cgi-bin/*` 通用 body-parser **之前**，所以那套 30mb 上限**不适用** | `biz/webui/lib/index.js:531`（注册） vs `:593-598`（`app.all('/cgi-bin/*', …)` + `PARSE_CONF limit '3mb'` / `UPLOAD_PARSE_CONF limit '30mb'`） | `request_body_limit` |
| 真正生效的是 service 侧 `jsonParser` 的 `LIMIT_SIZE = 1024*1024*128`（128 MiB） | `lib/service/service.js:37,42,423` | 源码（边界未实测） |
| 实测 31 MiB 的 JSON 请求体返回 `200 {"ec":0}`（说明 30mb 没生效）；3 MiB 的 `base64` 请求体能完整到达上游 | 同上 | `request_body_limit` |

未覆盖：128 MiB 边界（要一次构造 >128 MiB 请求体）、`content-length` 与实际正文不一致、`repeatCount`
（源码里按次数克隆请求，未实测）。

请求体字段（探针用到的）：`url`、`method`、`headers`（字符串按 `name: value` 行解析，也接受对象）、
`body`（文本）/`base64`（二进制）、`needResponse`（等回包）、`noStore`、`isGzip`、`reqId`。
`reqId` 是**调用方提供**的流式回包键：源码 `var timer = reqId && setTimeout(…, 3000)`
（`lib/service/composer.js:243`），不传就没有 3s 流式路径。

## 2. 回包形状

### 2.1 等回包（`needResponse: true`，快速完成、正文 < 2 MiB）

```json
{"ec":0,"res":{"statusCode":200,"headers":{…},"rawHeaderNames":{…},"trailers":{},"rawTrailerNames":{},"base64":"…"}}
```

- `res` 字段集合实测为 `base64, headers, rawHeaderNames, rawTrailerNames, statusCode, trailers`；**没有 `reqId`**
  （`result.reqId = timer ? undefined : reqId`，快速路径 timer 仍在，故省略）。
- `headers` 是对象（name 已小写），`rawHeaderNames` 给小写名 → 原始大小写。
- 响应头里有 `x-whistle-req-id`，其值**等于**该次重放在 get-data 里的记录 `id`（实测相等）——
  replay 可以据此把回包与记录绑定，不必靠 URL 匹配。
- 探针：`wait_returns_status_headers_base64`、`replay_record_has_fc_and_applies_session_rules`。

### 2.2 不等回包（没有 `needResponse`）

`{"ec":0}`，没有 `res` 键；请求仍然真实发出（fixture 收到）。探针：`no-wait_returns_dispatch_ack_only`。

### 2.3 2 MiB 提前回包

正文超过 2 MiB（`MAX_LENGTH = 1024*2048`）时，composer 在第一次超过时立刻回包并继续读完剩余响应：

- `res.base64` 解码后约 2.0–2.1 MiB（实测 3 MiB 正文 → 2,133,115 字节；另一次 2,121,647 字节，取决于分块）。
- **没有 `reqId`**，也没有“已截断/总长”标记；源码该分支不写流式键，因此**前缀之外的正文不可再取**。
- `res.statusCode` 仍是上游真实状态码。

依据：`lib/service/composer.js:271-285`（`buffer.length > MAX_LENGTH` → `handleResponse()`）。探针：
`two_mebibyte_early_response`。

### 2.4 上游慢于 3s：走 compose-data 流

响应 3s 内没有结束且调用方传了 `reqId` 时，timer 触发，正文改为写入 composer 缓冲区，
回包是 `statusCode + headers + rawHeaderNames + rawTrailerNames + trailers + reqId`，**没有 `base64`**。
后续增量通过 `GET /cgi-bin/compose-data?ids=<reqId>` 取，每次读取会清空缓冲（`compose-data.js:9-24`）。

实测：17 字节首块 + 3.5s 后 4 字节尾块 → 回包带 `reqId`（回显调用方传入值），两次轮询拼回完整
`slow-first-chunk:tail`（21 字节）。依据：`lib/service/composer.js:242-260`。探针：
`slow_response_streams_through_compose-data`。

未覆盖：`compose-data` 的 1.28 MiB 缓冲上限（`lib/service/compose-data.js:5`）在大响应上的行为、
`_hasW2End` 收尾语义、并发 `/cgi-bin/compose-data` 读取。

### 2.5 上游失败

**上游连接失败（如 ECONNREFUSED）不会走 composer 自己的错误分支**：composer 连的是 Whistle 自己的代理，
代理返回一个 502 页面，被当成正常响应回包：

```json
{"ec":0,"res":{"statusCode":502,"headers":{…,"content-type":"text/html; charset=utf8","x-server":"Whistle",…},
 "base64":"<Whistle 的 502 错误页 HTML>","rawHeaderNames":{…},"trailers":{},"rawTrailerNames":{}}}
```

- `headers` 是对象（不是空字符串），`base64` 解码后是 `<pre>From: Whistle@2.10.9 … Error: connect ECONNREFUSED …`
  加一个 “Reload this page” 链接的 HTML 页。
- 因此 **`statusCode 502` 不等于“composer 报错”**：它可能是上游真实返回的 502，也可能是 Whistle 的代理错误页。
  区分办法是 `x-server: Whistle` + `content-type: text/html` + 正文形态，或直接 `statusCode >= 502` 时保守处理。
- 探针：`upstream_refused_becomes_a_proxied_502_page`。

**composer 自身拿不到响应**（实测：上游声明 `content-encoding: gzip` 但正文不是 gzip，解压流报错）才走源码的
错误分支：

```json
{"ec":0,"res":{"statusCode":502,"headers":"","body":"Error: incorrect header check\n    at …"}}
```

- `headers` 是**空字符串**（不是对象），`body` 是错误栈，没有 `base64`。
- 依据：`lib/service/composer.js:452-460`。探针：`composer_internal_error_uses_headers_empty_string`。

### 2.6 CONNECT

```json
{"ec":0,"res":{"statusCode":200,"headers":{"proxy-agent":"Whistle","x-whistle-req-id":"…","x-whistle-frames-mode":"1"}}}
```

- 没有 `base64`、`rawHeaderNames`、`trailers`（`getResponse` 只回 `statusCode`/`headers`）。
- 重放的 CONNECT 在 get-data 里是一条隧道记录：`url: "<host>:<port>"`、`isHttps: true`、`req.method: "CONNECT"`、
  `res.statusCode: 200`、`fc: 1`。
- 依据：`lib/service/composer.js:130-176`（`handleConnect`/`getResponse`）。探针：
  `connect_keeps_body_on_the_tunnel_socket`。

## 3. 正文与方法保真

| 事实 | 依据 | 探针 |
| --- | --- | --- |
| `GET`/`HEAD`/`OPTIONS` 的 `body`/`base64` 被**丢弃**（上游收到 0 字节） | `lib/service/composer.js:425-450`（`common.hasRequestBody` 只对 GET/HEAD/OPTIONS/CONNECT 之外的 method 为真）+ `lib/util/common.js:1636-1650` | `methods_decide_whether_body_is_sent` |
| `POST`/`PUT` 正文完整保留（24 字节） | 同上 | 同上 |
| `CONNECT` 走隧道分支，正文写到隧道 socket（不经 HTTP 正文通道） | `composer.js:425-434`（`isConn` 分支） | 源码；探针只验证记录形状 |
| 重复请求头的记录形状 | Node 的 HTTP 解析把重复 header 连接成单值：`x-dup: a` + `x-dup: b` → 记录的 `req.headers["x-dup"] = "a, b"`（字符串，不是数组） | `lib/inspectors/data.js`（`headers: req.headers`）+ Node 解析 | `duplicate_request_headers_survive_replay` |
| 重复请求头**重放后不保真** | composer 把 `x-dup: one` + `x-dup: two` 解析成数组，但上游只收到**一条** `x-dup: one, two`（`len=1 values=["one, two"]`） | `composer.js:parseHeaders` → `hparser.formatHeaders` → `http.request` | 同上 |
| `noStore: true` 不写 composer 历史 | `composer.js:414-421`（`!reqBody.noStore && …` 才 `handleComposerHistory`） | `noStore_skips_composer_history` |
| 进历史的前提：`url`/`method`/`headers` 都是**字符串**（不传 `headers` 就不进历史） | `lib/util/common.js:1504-1519`（`checkHistory`） | 同上 |
| 重放请求在记录里带 `fc: 1` | `lib/inspectors/data.js:168`（`fc: req.fromComposer ? 1 : undefined`） | `replay_record_has_fc_and_applies_session_rules` |
| 重放请求经 Session/Record 规则 | 实测 `resHeaders` 规则进了回包 `res.headers`，记录的 `rules.resHeaders.file` 是 `"File: w2x-session-managed"`；`x-whistle-composer-<uid>` 出现在 `req.rawHeaderNames` | `composer.js:381`（`enableProxyRules`）、`lib/util/index.js:3392-3395`（`fromComposer`） | 同上 |
| `enableProxyRules: false` 会带 `x-whistle-disable-rules: 1`，规则不生效 | `composer.js:382-385` | 源码（未实测） |

## 4. gzip 请求体：get-data 里存的是什么

这一节是 ADR 0018「带 `Content-Encoding` 的请求不能 replay」的直接依据。

| 场景 | get-data 记录 | 探针 |
| --- | --- | --- |
| 经代理发送 `content-encoding: gzip` + 58 字节 gzip 正文（解压后 34 字节） | `req.base64` 解码 = **解压后的 34 字节**；`req.size = 58`（线上压缩字节）、`req.unzipSize = 34` | `gzip_request_body_is_stored_decompressed` |
| 声明 gzip 但正文不是 gzip（magic 不匹配） | `req.base64` 解码 = **原始字节原样**；`req.size = 34`；**没有 `unzipSize`**；请求侧**没有 `hasGzipError` 字段** | `declared_gzip_but_plain_body_is_stored_as_is` |
| gzip magic 正确但数据损坏 | **没有 `base64`**；`req.body` 是**字符串**：`"From: Whistle@2.10.9\r\nNode: …\r\nError: invalid block type\n at …"`；`req.size = 12`；没有 `unzipSize` | `corrupt_gzip_body_is_replaced_by_error_stack` |
| composer `isGzip: true` 重放（请求体给的是**明文 base64**） | 上游收到 `content-encoding: gzip`（54 字节）；记录里 `req.base64` 解码 = 明文 34 字节、`size = 54`、`unzipSize = 34` | `composer_isGzip_replay_is_also_stored_decompressed` |

源码：`lib/inspectors/data.js:299-315`（`unzipBody(reqInfo, reqBody, cb)` → `reqBody = err ? util.getErrorStack(err) : body`
再 `setUnzipSize`）、`lib/util/zlib.js:42-92`（gzip magic 不匹配时 `callback(null, body)` 并 `return true`）、
`lib/util/data-server.js:216-220`（只有 Buffer 才转 base64，字符串原样留在 `body` 里）。

**能否可靠区分「解压成功 / 未解压 / 解压失败」**：可以，但不是靠专用标志，而是靠三件事的组合：

1. `base64` 存在且 `unzipSize` 存在（且 `size != unzipSize`）→ 正文是**解压后**的字节；
2. `base64` 存在但**没有** `unzipSize` → 正文是**原样**字节（gzip magic 不匹配，Whistle 没解压）；
3. 没有 `base64`、`body` 是含 `Error:` 的字符串 → 解压**失败**，缓存里是错误栈。

请求侧没有响应侧那个 `hasGzipError` 字段（它只由 `lib/inspectors/data.js:377` 写到 `resData`），所以判断必须
基于上面的组合，不能用单一 flag。**无论哪种情形，缓存里都没有“线上原始压缩字节”**：成功时只剩解压结果，
失败时只剩错误栈。这就是 ADR 0018 拒绝 replay 带 `Content-Encoding` 请求的理由，实测结论与之一致。

未覆盖：`br`/`deflate`（同一 `unzip` 分派，未实测）；`content-encoding` 大小写与多值；多段 gzip；
`isGzip: true` 与上游已带 `content-encoding` 的冲突处理。

## 5. 未覆盖清单（composer）

- 2 MiB 提前回包之后的续读（源码没有对应接口，实测也没有 `reqId`）。
- `compose-data` 的 1.28 MiB 上限、`_hasW2End` 收尾、并发轮询；长响应（>1.28 MiB 增量）。
- `repeatCount`/`repeatTimes` 多次重放、`isTest`（`testId` 不回包体）、`useH2`/HTTP2、`WEBSOCKET`。
- CONNECT 正文是否真的写入隧道 socket（本包只验证记录形状）。
- `enableProxyRules: false`、`noStore` 与 2s 延迟落盘（`saveComposerHistory`）的相互作用。
- 128 MiB 请求体边界；`content-length` 与实际正文不一致。
- 上游 3xx/重定向（composer 的 `http.request` 不跟随，行为未实测）、trailers 透传到回包（实测 `trailers: {}`）。
