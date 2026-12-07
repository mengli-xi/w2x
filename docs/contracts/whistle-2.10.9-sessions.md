# Whistle 2.10.9 `/cgi-bin/sessions` 契约结论

- 日期：2026-11-05（实测批次：2026-11-13，宿主机负载约 17–20）
- 支持矩阵：仅 Whistle `2.10.9`（`w2 --version` 精确匹配）
- 用途：判断这个接口能否替代或补充 `get-data` 做 `m:`（method）/`s:`（status）条件下的下推
- 集成探针：`internal/whistle/getdata/probe_sessions_integration_test.go`（`//go:build integration && unix`）
- 上游源码（只读核对）：`biz/webui/cgi-bin/sessions.js`、`biz/webui/lib/index.js`、
  `lib/util/data-server.js` 的 `formatApiOptions`/`getIdIndex`/`getSessionsForApi`/`checkUrl`/
  `checkMethod`/`checkStatus`/`filterHeader`/`checkType`/`toBase64String`、`lib/util/common.js` 的 `sendGzip`
- 状态：**已实测**。10 个探针在宿主机（Whistle 2.10.9 + 隔离 HOME）全部通过：第一轮 9 个通过，
  `TestProbeSessionsSubURLHeaderAndType` 因准备阶段漏发一条 fixture 请求失败（已修），第二轮补跑通过。
  各节结论都已回填实测值；实测与源码推断不一致的地方单列在 §7。

不是通用 Whistle 契约：其他版本必须重跑同一组探针，不能外推。记录形状、缓存清理、
`res.statusCode` 的取值集合等已由 [get-data 契约](whistle-2.10.9-get-data.md) 覆盖，本文件不复述，
只写这个接口新增或不同的部分。

## 复跑方式

```bash
# 需要 PATH 上同时有 node 和 w2，且 w2 指向 whistle@2.10.9。
go test -tags integration ./internal/whistle/getdata/ -run TestProbeSessions -v -timeout 40m
```

探针复用同目录已有的启动与发送 helper（`startWhistleWithOptions`/`probeTransport`/`probeSend`/
`probeGetData`/`probeAllIDs`/`probeWaitRecords`），临时 HOME、临时 `WHISTLE_PATH`、本地 `httptest`
fixture，不访问外网，不碰用户已有的 Whistle 与 `~/.w2x`。用例只记录事实（`t.Logf`），只在结果与
源码能直接确定的行为冲突时 `t.Errorf`，因此日志本身就是回填素材。

`TestProbeSessionsEvictedCursor` 需要灌 1801 条请求并等一次清理 tick，是唯一的慢用例；
`TestProbeSessionsCountAndLatest` 灌 125 条。其余用例都只用个位数或十条以内的记录。

## 结论总表

| # | 问题 | 结论（实测 / 源码依据） | 探针 |
| --- | --- | --- | --- |
| 1 | 路由 | `/cgi-bin/sessions` 走 cgiHandler；`/cgi-bin/sessions/*`（含尾部斜杠）走 service，不是这个 API | `TestProbeSessionsEndpointShape` |
| 2 | 参数通道 | 只读 `req.body`；GET query 完全不生效，content-type 不符时**静默返回未过滤结果** | 同上 |
| 3 | 数组/逗号 | 数组先 `join()`（无空格）再大写；逗号串按 `,` 切、**不 trim**，`"GET, POST"` 的第二项不匹配 | `TestProbeSessionsMethodStatusSemantics` |
| 4 | 对象参数 | `reqHeader`/`resHeader` 必须是对象；JSON body 或 urlencoded 的 `reqHeader[name]=…` 都可以 | `TestProbeSessionsEndpointShape` |
| 5 | 鉴权 | 与 get-data 同一套中间件；未配置 username/password 时无需鉴权 | 同上 |
| 6 | 压缩 | 走 `sendGzip`：协商 gzip 且 JSON 串 ≥512 字符才压缩，否则明文 `res.json` | 同上 |
| 7 | `count` | 上限 `MAX_COUNT=120`；`count<=0`、`>=120` 都是 120；数字串可用 | `TestProbeSessionsCountAndLatest` |
| 8 | `startId` | 半开区间：返回第一个 `id > startId` 的记录；必须是**字符串**，JSON 数字被静默忽略 | `TestProbeSessionsPagination` |
| 9 | 末尾判定 | 没有 `endId`/`lastId`；只能靠「返回条数 < count」推断已扫到快照末尾 | 同上 |
| 10 | 清理/插入 | 插入新请求不漏不重；游标被清理后从保留窗口开头继续（静默缺口，与 get-data 同） | `TestProbeSessionsEvictedCursor` |
| 11 | method 语义 | 完全相等比较（过滤器大写、记录侧不转换），无子串/无通配 | `TestProbeSessionsMethodStatusSemantics` |
| 12 | status 语义 | 完全相等比较 `String(statusCode).toUpperCase()`：对数字码有效，**`5xx` 不通配**，字符串状态必须整串匹配，在途记录是 `"UNDEFINED"` | 同上 + `TestProbeSessionsAbortedStatus` |
| 13 | subUrl | 与 get-data `url=` **不是同一套**：少 `encodeURIComponent` 兜底（实测 `subUrl="enc space"` 0 条 vs get-data 同关键字 1 条），https 记录不小写 | `TestProbeSessionsSubURLHeaderAndType` |
| 14 | header 过滤 | name 当对象键**精确**匹配（实测 `X-Token` 0 条、`x-token` 1 条），subValue 小写子串，多值头用 `\n` 连接（`set-cookie` 两条命中第二条） | 同上 |
| 15 | type | 独立分类器（IMG/HTML/CSS/JS/JSON/WS/TUNNEL/RULES/CAPTUREERROR/ERROR/MOCK/…），未知值静默返回空（实测 `TUNNEL` 命中 CONNECT、`JSON`/`HTML`/`ERROR` 各 1 条、`NOPE` 0 条） | 同上 |
| 16 | 组合 | 所有条件同时成立（逻辑与），没有「或」 | 同上 |
| 17 | 返回形状 | 顶层**裸数组**，元素就是 Whistle 内存里的 session 对象（与 get-data 的 `data.data[id]` 同一份） | `TestProbeSessionsRecordShape` |
| 18 | 副作用 | `toBase64String` 原地改写 `body`→`base64`+`''`，与 get-data/get-session 完全相同的转换；之后 get-data 读到的记录逐字段不变（实测：无差异字段） | `TestProbeSessionsNoSideEffects` |
| 19 | 大正文 | 没有单页字节上限、没有正文截断；被筛掉的记录不做 base64、不进 JSON | `TestProbeSessionsLargeBody` |
| 20 | 能不能用 | 能补充、不能替代：`s:` 只支持完全相等的数字码，翻页完整性没有上游账本 | 文末「能否采用」 |

## 1. 调用方式

**事实**

- **路由**（`biz/webui/lib/index.js:441,593-598`）：`app.all('/cgi-bin/sessions/*')` 把带子路径的请求
  转给 service 进程（`/cgi-bin/sessions/import`、`/cgi-bin/sessions/export` 在那里实现），
  `/cgi-bin/sessions` 本身落到 `cgiHandler` → `require('../cgi-bin/sessions.js')`。
  Express 的 `path-to-regexp` 把 `/cgi-bin/sessions/*` 编译成 `/^\/cgi-bin\/sessions\/(.*)\/?$/`，
  所以**尾部斜杠 `/cgi-bin/sessions/` 也走 service**，不是这个 API。
- **入口**（`biz/webui/cgi-bin/sessions.js:1-6`）：`util.sendGzip(req, res, proxy.getSessionsForApi(req.body))`。
  函数只取 `req.body`，**不读 `req.query`**。
- **body 解析**（`biz/webui/lib/index.js:593-598`）：`/cgi-bin/*` 先挂 `bodyParser.urlencoded({extended:true,limit:'3mb'})`
  再挂 `bodyParser.json({limit:'3mb'})`。body-parser 1.20.6 的 `json()`/`urlencoded()` 都会先执行
  `req.body = req.body || {}`（`node_modules/body-parser/lib/types/json.js:112`、
  `urlencoded.js:90`），所以：
  - GET 无 body：`req.body` 是 `{}`（真值对象）→ `formatApiOptions({})` → `count=120`、`startId=null`
    → 返回缓存头部的 120 条，**query 里的过滤条件被完全忽略且不报错**；
  - POST 但 content-type 不是 `application/json` / `application/x-www-form-urlencoded`：两个 parser 都跳过
    → `req.body` 还是 `{}` → 同样**静默返回未过滤结果**；
  - `application/x-www-form-urlencoded` 用 qs（`extended:true`）解析，`reqHeader%5Bname%5D=…` 这种
    嵌套写法可以构出对象参数。
- **数组 / 逗号**（`lib/util/data-server.js:825-840`）：`method`/`status` 是数组时先 `join()`（逗号无空格），
  再 `toUpperCase().split(',')`；是字符串时先 `util.getString()`（`lib/util/index.js:2471-2473`，会 trim，
  非字符串变 `''`）再同样处理。**split 之后不再 trim**，所以 `"GET, POST"` 的第二项是 `" POST"`。
- **对象参数**（`lib/util/data-server.js:826-828,768-781`）：`reqHeader`/`resHeader` 只认 `{name,subValue}`
  对象（`name || key`，`subValue` 为 null 表示只要求该头存在）；urlencoded 的 qs 展开同样能构出这个形状。
- **鉴权**（`biz/webui/lib/index.js:519-528`）：`/cgi-bin/sessions` 不在 `DONT_CHECK_PATHS` 也不在
  `GUEST_PATHS`（后者只有 `/cgi-bin/sessions/export`），走与 get-data 相同的中间件。未配置
  username/password 时 `verifyLogin` 直接返回 true（`index.js` 中 `verifyLogin` 的 `if (!username && !password) return true`），
  因此命令行调用不需要任何认证头。
- **压缩**（`lib/util/common.js:1423-1473`）：`sendGzip` 在请求头不带 `gzip` 时直接 `res.json(data)`；
  带 gzip 但 `JSON.stringify(data).length < 512`（`GZIP_THRESHOLD`，`common.js:34`）时同样 `res.json`；
  否则用 `Content-Encoding: gzip` + `Content-Type: application/json; charset=utf-8` 返回。
  `Content-Type` 在明文分支由 `res.json` 设置，同样是 `application/json; charset=utf-8`。
- **信封**：没有信封。返回值就是 `getSessionsForApi` 的数组，`sendGzip` 原样 `JSON.stringify`。

**验证**（`TestProbeSessionsEndpointShape`）

3 条记录上分别请求：带 query 的 GET、JSON POST、错误 content-type 的 JSON POST、urlencoded body、
带尾部斜杠、`accept-encoding: gzip` 与非 gzip、空结果的 gzip 协商。断言 GET 与错误 content-type 都返回
**全部记录**（证明过滤条件没被读），urlencoded 的 `method`/`reqHeader[...]` 生效，尾部斜杠不是 200。

实测结果：

| 请求 | 结果 |
| --- | --- |
| GET `/cgi-bin/sessions?method=POST&count=1&subUrl=…`（无 body） | 200，`application/json; charset=utf-8`，无 `Content-Encoding`，3 条 / 3128 字节——query 里的过滤条件完全不生效 |
| POST JSON `{count:1,method:POST}` | 200，1 条（`…-001`） |
| POST JSON + `content-type: text/plain` | 200，未过滤（3 条 / 3128 字节），不报错 |
| POST urlencoded `count=1&method=POST` | 200，1 条 |
| POST urlencoded `reqHeader[name]=x-w2x-probe&reqHeader[subValue]=yes` | 200，命中 1 条（1081 字节） |
| POST `/cgi-bin/sessions/` | **404**，`text/html; charset=utf-8`，正文 `<pre>Cannot POST /cgi-bin/sessions/</pre>` |
| identity（4 条记录） | 4208 字节，无 `Content-Encoding` |
| `accept-encoding: gzip` + 非空结果 | 200，`Content-Encoding: gzip`，761 字节 |
| `accept-encoding: gzip` + 空结果 | 200，无 `Content-Encoding`，实体 `[]` |

全部请求都没有带任何鉴权头。

**对适配器的影响**

- 只能用 POST + `application/json`（或 urlencoded）。参数放 query、或 content-type 写错，都会**不报错地
  退化成「返回头部 120 条」**——这是最危险的失效方式：调用方会把未过滤结果当成过滤结果。
- 不能只发 `{}` 就认为「没有过滤条件」；必须显式确认自己发了哪个条件，并核对返回条数与预期一致。
- 尾部斜杠必须避免；带错路径会拿到 service 的 404 而不是 API 结果。

## 2. 翻页与完整性

**事实**

- **`count`**（`lib/util/data-server.js:34-43`）：默认 `MAX_COUNT=120`；`if (count > 0 && count < MAX_COUNT)`
  才使用传入值。所以 `count=120`、`121`、`200`、`0`、负数都等于 120；`count` 是**命中数**上限，不是扫描数。
  字符串数字（`"5"`）因为 JS 的隐式转换也能用，并会被原样赋给 `result.count`。
- **`startId`**（`:44-48`、`:58-88`、`:815-817`）：`util.isString(options.startId)` 为假时按「未指定」处理，
  也就是说 **JSON 数字 `startId` 会被静默忽略，从缓存开头重新返回**。`startTime` 只在 `startId` 缺失
  或 `startId < startTime`（字符串比较）时作为游标。
- **`getIdIndex(ids, startId)`**：在有序 `ids` 上二分，返回**第一个 `id > startId` 的下标**（半开区间，
  不含游标自身）；没有更大的 id 时返回 `-1`，`getSessionsForApi` 直接返回 `[]`。`startId` 为空/未指定时
  返回 0（从头开始）。这与 get-data 的 `getIds` 不同：get-data 先用 `ids.indexOf(startTime)+1` 精确定位，
  只有未知游标才二分。
- **`startTime` 作为游标有歧义**：id 是 `"<startTime>-<counter>"`，字符串比较下 `"<ts>-000" > "<ts>"`，
  所以传 `startTime=<ts>` 会**重复返回该毫秒的第一条**（已被读过的记录）。它不能当「不含」游标用。
- **`latest`**：真值时从 `len-1` 倒着扫到 `index`，凑满 `count` 条后 `reverse()`，返回区间内**最新**的
  `count` 条（升序）。是 truthy 判断，JSON 字符串 `"false"` 同样会打开。
- **没有 `endId`/`lastId`/`hasNew`**：响应里没有任何「缓存尾部」「是否还有更多」「缺口」字段。
  调用方唯一的判据是：**本次返回条数 < 生效的 `count`** ⇒ 在本次快照里，`startId` 之后到缓存末尾
  已经被完整扫描过（`addSession` 只在扫完整个 `[index, len)` 后才可能不足 `count`）。
- **插入新请求**：`ids` 是追加数组，翻页期间新记录只会追加在末尾 → 不影响已读区间，继续用最后一条
  id 当 `startId` 即可，不漏不重。
- **缓存清理**（`lib/util/data-server.js:147-202`，阈值与 get-data 契约 §11 相同）：强制截断是前缀删除，
  按时间老化是任意位置删除。`getIdIndex` 对已被删除的游标做二分，返回第一个更大的 id（通常是保留窗口
  起点）→ **无重复、有静默缺口**，与 get-data 的结论一致。
- **顺序假设的弱点（仅源码推断）**：`getIdIndex` 假定 `ids` 按字符串升序。id 的计数器不补零
  （`"<ts>-9"` 之后是 `"<ts>-10"`），同一毫秒内跨过 9→10、99→100… 时数组在字符串序上出现局部逆序，
  二分可能落到错误位置（跳过或重复若干条）。get-data 因为有 `indexOf` 精确路径而不受影响。
  另外进程内时钟回拨会让整段 id 乱序，二分彻底失效。这两点无法用普通探针稳定复现，只能按源码记录。

**验证**（`TestProbeSessionsPagination`、`TestProbeSessionsCountAndLatest`、`TestProbeSessionsEvictedCursor`）

7 条记录上验证 `startId` 半开区间、未知 id 落在两条之间、早晚于缓存、数字 `startId` 被忽略、
`startTime` 重复同毫秒首条、`startTime` 覆盖更旧的 `startId`、`count` 大于剩余量时的尾部页、
翻页途中插入 2 条后仍能覆盖全部记录；125 条记录上验证 `count` 的 119/120/121/130/200/0/-5/`"5"` 行为与
`latest` 的两种用法；1801 条记录触发清理后验证被淘汰 `startId` 与存活 `startId` 的差异。

实测结果（7 条记录，id 形如 `1794565399573-000` … `1794565399596-006`）：

- `startId="…-001"` → `[…-002, …-003]`：半开区间成立；未知 `startId="…-0020"` → `[…-003, …-004]`；
  晚于缓存 → `[]`；早于缓存 → 头两条；JSON 数字 `startId=1` → 头两条（被忽略）。
- `startTime=1794565399573`（取自 `…-000`）→ `[…-000, …-001]`：**重复返回了已读过的同毫秒首条**。
- `startId="…-000"` + `startTime=1794565399596` → 只返回 `[…-006]`：`startTime` 覆盖了更旧的 `startId`，
  该毫秒只有一条记录。
- `startId="…-005"&count=5` → 1 条（少于 count ⇒ 到末尾）；`startId="…-006"&count=5` → `[]`。
- 扫描中插入 2 条后分页累计 9 条 = 缓存 9 条，无重复无漏项。
- `count`：119→119、120→120、121→120、130→120、200→120、0→120、-5→120、`"5"`→5。
- `latest=true&count=3` → 缓存最后 3 条（升序）；`latest=true&count=3&startId=…-000` → 同样最后 3 条；
  `latest="false"`（字符串）→ **也打开了 latest**（返回最后 2 条）。
- 清理：灌 1801 条后可见 1801 条；一个 tick 后可见 1200 条，保留窗口起点 `1794565409528-601`；
  anchor `1794565408819-010` 与保留窗口起点之间静默消失 590 条已观察请求（无任何缺口字段）；
  用被淘汰的 `startId` 翻页 → `[…-601, …-602]`（正好是保留窗口首两条，没有回退或重复）；
  存活 `startId=…-601` → `[…-602, …-603]`；`startId=保留窗口倒数第三条&count=120` → 2 条。

`getIdIndex` 的排序弱点**不在**探针覆盖范围内（需要人为制造同一毫秒内跨位数的计数器），仍只有源码依据。

**对适配器的影响**

- 翻页规则只能是：`startId = 上一页最后一条记录的 id`；返回条数 < `count` 视为本轮扫描结束。
  不能反过来用「返回空数组」区分「到末尾」与「游标被淘汰」。
- `count` 必须显式传 1..120 的整数；不要依赖默认值，也不要传数字型 `startId`。
- 不能把「游标仍被接受」当成「没有缺口」的证据：淘汰是静默的，上游不提供账本。
- 若真的要把它当扫描通道，排序弱点意味着「理论上可能出现重复或漏项」，需要调用方自己去重/对账——
  这一点比 get-data 弱（get-data 对已存在游标走 `indexOf` 精确路径）。

## 3. 筛选语义

**事实**

所有条件在 `addSession` 里用 `&&` 串联（`lib/util/data-server.js:841-853`），**没有任何「或」**。

| 参数 | 语义 | 关键细节 |
| --- | --- | --- |
| `method` | `method.indexOf(session.req.method) !== -1`（`:802-807`） | 过滤器 `toUpperCase()` 后按 `,` 切分；记录侧**原样**比较，不转换大小写。数组 `["post","get"]` → `"POST,GET"`；字符串 `"post"` → `["POST"]`。逗号后带空格会失配 |
| `status` / `statusCode` | `status.indexOf(String(session.res.statusCode).toUpperCase()) !== -1`（`:809-811`，`:826` 取 `statusCode \|\| status`） | 完全相等、无通配：`5xx` 永远不匹配；字符串状态必须整串（`aborted (200)` 而不是 `aborted`）；在途记录 `String(undefined)="UNDEFINED"`，可用 `status=undefined` 命中 |
| `subUrl` | `:689-694` | http 记录：`session.url.toLowerCase()` 子串；`isHttps` 记录：`'tunnel://' + session.url` **不小写**。过滤器 `util.getString(...).toLowerCase()`。**没有** get-data `checkHeader` 里那次 `encodeURIComponent(keyword)` 兜底比较 |
| `reqHeader` / `resHeader` | `:768-800` | `headers[filter.name]` 直接取键 → **name 必须与记录里的头名完全一致（Whistle 存小写）**；`subValue` 小写后做子串比较；值为数组时先 `join('\n')`；只给 name 不给 subValue（或 subValue 为空）时只要求该头存在 |
| `type` | `:719-766` | `CAPTUREERROR`/`WS`/`TUNNEL`/`RULES` + `IMG/HTML/CSS/JS/JSON` + `FONT/MEDIA/WASM` + `ERROR`（`hasError`：`reqError`/`resError`/`customData.error` 或非数字状态码或 `>=400`）+ `MOCK`/`IMPORT`/`COMPOSER`，别名表见 `:702-710`。未知值返回 `undefined` → 该条件为假 → **静默空结果** |
| `startId`/`startTime`/`count`/`latest` | 见 §2 | — |

记录侧事实（沿用 get-data 契约 §8/§13）：`req.method` 是 Node 解析后的大写方法名；`res.statusCode`
可以是数字、`"aborted"`、`"aborted (NNN)"`、`"captureError"`，在途时缺失；CONNECT 隧道记录
`req.method="CONNECT"`、`isHttps=true`、`url="host:port"`。

**验证**

- `TestProbeSessionsMethodStatusSemantics`：GET/POST/500/404 四条常规记录 + 原始 TCP 请求制造的
  `PROPFIND` 与小写 `get`；过滤器覆盖 `GET`/`[get]`/`post`/`PROPFIND`/`GET,POST`/`GET, POST`；状态覆盖
  `200`/`500`/`5xx`/`[500,404]`/`500,404`/`500, 404`/`statusCode` 别名；在途记录用 `status=undefined`；
  隧道记录用 `method=CONNECT`、`type=TUNNEL`、`subUrl=tunnel://`。
- `TestProbeSessionsAbortedStatus`：`enable://abortRes` 产生 `"aborted (NNN)"`，验证前缀不匹配、整串匹配。
- `TestProbeSessionsSubURLHeaderAndType`：`subUrl` 大小写/片段/`enc space` 对比 get-data；
  `reqHeader` 大小写名、subValue、多值 `set-cookie`；`type=JSON/HTML/ERROR/NOPE`。

实测结果（`TestProbeSessionsMethodStatusSemantics`、`TestProbeSessionsAbortedStatus`）：

- `method=GET` → 3 条（`/ms/get`、`/ms/err500`、`/ms/missing`，都是 GET）；`method=[get]` → 同样 3 条；
  `method=post` → 1 条；`method=GET,POST` → 4 条；`method="GET, POST"` → 3 条（POST 失配）。
- 原始 TCP `PROPFIND`：`HTTP/1.1 200 OK`，记录里 `req.method="PROPFIND"`，`method=PROPFIND` → 1 条。
- 原始 TCP 小写 `get`：**`HTTP/1.1 400 Bad Request`，没有写入记录**——记录里的 method 只可能是大写。
- `status=200` → 3 条（含 PROPFIND 那条）；`status=500` → 1 条；`status=5xx` → **0 条**；
  `status=[500,404]`、`status="500,404"` → 2 条；`status="500, 404"` → 1 条；`statusCode=500` → 1 条。
- 在途记录 `res.statusCode` 缺失，`status=undefined` 命中它。
- `abortRes`（`statusCode="aborted (200)"`）：`status=aborted` → 0 条；`status="aborted (200)"`（小写传入）→ 1 条。
- 隧道 CONNECT 记录：`method=CONNECT` → 1 条，`subUrl=tunnel://` → 1 条，`subUrl=127.0.0.1:<port>` → 1 条。

实测结果（`TestProbeSessionsSubURLHeaderAndType`，第二轮补跑）：

- `subUrl=/sub/alpha`（小写过滤器）、`subUrl=/SUB/ALPHA`（大写过滤器）、`subUrl=alpha`（片段）各命中 1 条：
  过滤器被小写、http 记录的 url 也被小写，子串匹配成立。
- `subUrl="enc space"` → **sessions 0 条**；同一个关键字 `get-data url="enc space"` → **1 条**。
  记录 url 里是 `%20`，只有 get-data 的 `encodeURIComponent(keyword)` 兜底能命中——两套过滤器确实不同。
- `reqHeader name=x-token` → 1 条；`name="X-Token"` → **0 条**（对象键精确匹配，必须小写）；
  `subValue=hello` → 1 条，`subValue=zzz` → 0 条（小写子串）。
- `reqHeader name=x-dup`（同一请求头发两次）→ 1 条：存在性判断不受多值影响。
- `resHeader name=set-cookie&subValue=w2x=2` → 1 条：响应侧两条 `set-cookie` 合并后仍能命中第二条的值。
- `type=JSON` → 1 条，`type=HTML` → 1 条，`type=ERROR` → 1 条（500 记录），`type=NOPE`（未知值）→ **0 条**。

**对适配器的影响**

- `m:` 的完全相等可以下推：`m:post` ↔ `method=POST`，多值 ↔ 数组（不要用带空格的逗号串）。
- `s:` 只有「数字码完全相等」可以下推。`s:5xx` 这种通配、`s:aborted` 这种前缀、以及任何范围/比较语义
  **都不能**下推；字符串状态必须整串给出，等于把 Whistle 的内部状态字符串泄漏到用户语法里。
- `reqHeader`/`resHeader` 的名称大小写与 get-data 的 `headerName` 行为不同（后者小写后再比），
  混用时必须各自按自己的规则构造。
- `type` 不是 w2x 现有过滤语法的一部分，只能用于「优化/预筛」，不能作为用户可见语义。

## 4. 返回的记录

**事实**

- 顶层是**数组**，元素直接是 `reqData[id]` 的引用，`JSON.stringify` 后与 get-data 的 `data.data[id]`
  是同一份对象（`getSessionsForApi` 与 `proxy.getData` 都调用同一个 `toBase64String`，见
  `lib/util/data-server.js:216-221`、`:941-942`、`:845-847`）。
- 因此字段集合同 get-data 契约 §7/§13：`id/url/startTime/req/res/rules/rulesHeaders/...`，
  `req`/`res` 带 `headers`/`rawHeaderNames`/`size`/`base64`/`body`，正文是 base64 后 `body:""`。
- 与 get-data 不同的只有三点：①没有外层信封（没有 `ec`/`newIds`/`endId`/`composerTime`/`server`/`svrLog`）；
  ②顺序是 `ids` 升序数组（get-data 的 `data` 是按 id 的对象，`newIds` 另给顺序）；
  ③这是同步快照，一次请求只有一页，不能同时要 `ids+status` 那种「省正文」模式。
- **没有 frames**：frames 在独立的 `framesCache`，只有 `getFramesForApi`/`get-frames` 返回。
- **在途记录**：`res` 只有连接侧的 `ip`/`port`（`resData` 在请求到达时就被写入这两个字段，
  `lib/inspectors/data.js:152` 起），没有 `statusCode`/`size`/`body`；记录也没有 `endTime`。
  所以在 `status` 过滤下它的状态是 `"UNDEFINED"`。实测形状见下。
- `abort` 是函数字段，`JSON.stringify` 会丢弃，因此响应里看不到它。

**验证**（`TestProbeSessionsRecordShape`）

同一条 POST（带请求正文、响应正文、两条 `set-cookie`）分别用 get-data（`url=<marker>`）和
sessions（`subUrl=<marker>`）读取，对比顶层/`req`/`res` 的字段集合与每个字段的值，并单独观察在途记录。

实测结果：

- 两侧记录的顶层字段集合与每个字段的取值**逐字段完全一致**（`TestProbeSessionsRecordShape` 的
  `probeSessionsDiffKeys` 为空），字段为
  `connectTime dnsTime endTime id isSse nodeVersion req requestTime res responseTime rules rulesHeaders
  startTime ttfb url useH2 version`；`isHttps`/`captureError`/`reqError`/`resError`/`frames` 两侧都不存在。
- `req` 字段：`base64 body headers httpVersion ip method port rawHeaderNames size`；
  `res` 字段：`base64 body headers ip port rawHeaderNames size statusCode statusMessage`。
- 在途记录顶层字段是 `connectTime dnsTime id nodeVersion req requestTime res rules rulesHeaders startTime
  url useH2 version`（没有 `endTime`/`responseTime`/`ttfb`/`isSse`），`res` 是
  `{"ip":"127.0.0.1","port":"54992"}`（`port` 是字符串，且没有 `statusCode`），`req` 没有 `base64`。
- HTTPS 隧道记录（另一条用例实测）：`isHttps:true`、`req.method:"CONNECT"`、`url:"127.0.0.1:<port>"`、
  `res.statusCode:200`（数字）、`res.headers:{"proxy-agent":"Whistle"}`，没有 `req.size`/`req.body`。

**对适配器的影响**

- 记录映射层可以复用：sessions 返回的记录与 get-data 的记录是同一个对象，不需要第二套解析。
- 但**信封不同**：调用方要能区分「数组」与「三层信封」，不能假设统一的响应外壳。
- 没有 `ids+status` 等价能力：只要命中，就必须接收完整正文（包括 base64）。想只拿头部信息的场景
  这个接口帮不上忙。

## 5. 副作用

**事实**

- `addSession` 在命中后调用 `toBase64String(session.req)`/`toBase64String(session.res)`
  （`lib/util/data-server.js:845-847`、`:216-221`）：如果 `body` 是 Buffer，就写入 `base64` 字段并把
  `body` 改成 `''`，**直接修改内存里的 session 对象**。
- 同一个函数在 get-data 的两条路径上也会调用：无过滤 `getList`（`:287-293`）与带过滤的
  `toBase64String`（`:941-942`），以及 `get-session` 走的 `proxy.getItem`（`:624-629`）。
  也就是说这是 Whistle 对「第一次被读取」的统一变形，不是 sessions 特有的破坏。
- 转换是幂等的：第二次调用时 `body` 已是字符串，`Buffer.isBuffer` 为假，什么都不做。
- Whistle 自己的 Web UI 不调用这个接口：前端 bundle（`biz/webui/htdocs/js/index.js`，全仓唯一的 UI
  bundle）里只出现 `/cgi-bin/sessions/export`，读流量走 `get-data`（bundle 里的
  `getData: Dt + "get-data"`），那条路径同样会做这次转换，所以调用 sessions 不会让 UI 看到不同的记录。
- 唯一的真实代价：转换把正文从 Buffer 变成 base64 字符串（内存约 4/3），并把 `body` 清空。
  被过滤掉的记录**不会**被转换，这也是 §6 里「过滤能省成本」的前提。

**验证**（`TestProbeSessionsNoSideEffects`）

先 get-data 读一次（记录基线），再连续两次 sessions 读同一条，最后再 get-data 读一次；比较两次 sessions
之间、以及 sessions 前后的整条记录（含 `req`/`res` 的每个字段）与 base64 解码后的正文字节。

实测结果：先 get-data 读一次（`req.base64` 24 字符 / `req.size=24`、`res.base64` 25 字符 /
`res.size=25`），再连续两次 sessions 读同一条，最后再 get-data 读一次：

- 两次 sessions 之间、以及 sessions 前后，`probeSessionsDiffKeys` 全部为空；
- `req`/`res` 每个字段不变，base64 解码后的正文字节不变，`size` 不变；
- 两侧 `body` 都是 `""`（`req=`/`res=`）。

**对适配器的影响**

- 调用 sessions 不会让后续 get-data 读到损坏或不同的记录；两条通道可以混用同一条记录。
- 但「第一次读取」会把正文转成 base64 并常驻内存，因此**先被 sessions 命中的记录**会比「只被 get-data
  过滤掉」更早占内存。批量扫描时这会放大驻留量。
- 不能把 `body` 为空串当成「没有正文」：base64 才是正文来源，这与 get-data 契约 §10 的结论一致。

## 6. 大正文与序列化成本

**事实**

- `getSessionsForApi` 只受 `count`（≤120）约束，没有字节上限、没有单条截断、没有类似 get-data
  `MAX_LEN`/6MB 的限制；响应是 `res.json` 或一次 `gzip(JSON.stringify(...))`，不流式。
- 过滤在 `toBase64String` 和 `push` 之前（`lib/util/data-server.js:841-853`）：**被筛掉的记录既不转 base64
  也不进 JSON**，所以 `method`/`status`/`subUrl`/header/type 条件确实能省掉大正文的传输与序列化成本。
- 命中记录的正文照原样返回，大小只受 Whistle 自己的正文保留上限约束（get-data 契约 §10：
  1MiB / `enable://bigData` 16MiB）。
- 代价仍在服务端：扫描本身是同步 O(n) 循环（`for (; index < len; index++)`），一次请求要遍历
  `startId` 之后的所有 id，即使命中很少。

**验证**（`TestProbeSessionsLargeBody`）

8 条 512 KiB 正文 + 1 条小正文 POST：测未过滤一页的实体字节、`method=POST` 过滤后的实体字节、
`subUrl` 命中单条大正文时的实体字节与 base64 解码长度，并与同缓存 get-data 一页对比。

实测结果（8 条 512 KiB 正文 + 1 条小正文 POST，共 9 条记录）：

| 请求 | 响应字节 | 记录数 |
| --- | --- | --- |
| `{count:120}`（不过滤） | 5,601,570 | 9（每条约 622,396 字节） |
| `{count:120, method:"POST"}` | 1,082 | 1 |
| `{count:120, subUrl:"/big/pad/00"}` | 700,062 | 1（512 KiB 正文完整，base64 长度符合 4/3） |
| 同缓存 get-data `count=100&startTime=0` | 5,603,705 | 9 |

`res.size` 合计 4,194,322 字节，按 base64 4/3 推算 5,592,429 字节，实测 5,601,570（系数 1.335），
差额是每条约 1 KiB 的固定元信息。过滤页只有 1,082 字节，说明被筛掉的 8 条大正文既不转 base64 也不进
JSON；单条大正文页 700,062 字节、base64 解码长度正好 512 KiB，说明既没有单页字节上限也没有正文截断。

**对适配器的影响**

- 用 method/status 做下推确实能省掉「非命中记录的正文读取与传输」，这是相对 get-data 唯一实质性的收益。
- 但没有「只读头部」的模式：命中越多、页越大，单页响应没有上界（120 × 16MiB 量级），调用方必须自己
  把 `count` 压到可控范围。
- 扫描成本与命中数无关，缓存越大单次调用越慢；这不是「随机访问」，而是带过滤的全表扫。

## 7. 与源码推断不一致的条目

只有一项是真正的事实偏差，其余是「源码推断被实测加强」或「实测给出的具体数值与推断不冲突但值得记住」。

**事实偏差（已在上文改正）**

- **在途记录的 `res` 不是空对象。** 源码推断是 `resData = {}` 起步、所以在途时 `res` 应该为空；
  实测是 `{"ip":"127.0.0.1","port":"54992"}`——请求到达时已经写入了连接侧 `ip`/`port`。
  `statusCode`/`size`/`body` 仍然缺失，所以 `status` 过滤下它依旧是 `"UNDEFINED"`，结论不受影响。

**推断被实测加强**

- **小写 method 根本进不了记录。** 源码只能看出 `checkMethod` 用记录侧原值比较，无法确定记录里会不会出现
  小写方法；实测原始 TCP `get / …` 得到 `400 Bad Request` 且不产生记录，`PROPFIND` 则正常记录。
  所以「记录侧 `req.method` 恒为大写、`method=` 只需大写比较」这一点现在有实测支撑。
- **`latest` 的 truthy 判断**：源码推断字符串 `"false"` 也会打开 latest，实测确认（返回最后 2 条）。
- **`startTime` 作游标会重复**：源码推断 `"<ts>-NNN" > "<ts>"`，实测 `startTime=<ts of 首条>` 确实重复
  返回了已读过的首条。
- **被淘汰游标从保留窗口开头继续**：源码推断 `getIdIndex` 返回第一个更大的 id，实测正好是保留窗口首条
  （`…-601`），且与后续页不重复。
- **过滤能省掉正文成本**：源码推断过滤在 `toBase64String` 之前，实测 `method=POST` 过滤页只有 1,082 字节
  而不过滤页 5,601,570 字节。
- **`subUrl` 与 get-data 的 `url=` 不同源**：源码推断 sessions 的 `checkUrl` 少了 `encodeURIComponent`
  兜底，实测同一关键字 `enc space` 在 sessions 命中 0 条、在 get-data 命中 1 条，差异成立。
- **header name 必须小写**：源码看是「对象键精确匹配」，实测 `X-Token` 0 条、`x-token` 1 条。
- **未知 `type` 静默返回空**：实测 `type=NOPE` → 0 条（`checkType` 返回 `undefined`，条件为假）。

**数值口径差异（不是矛盾）**

- 本轮清理用例的静默缺口是 590 条，get-data 契约 §11 记录的是 598 条：两次的 anchor 位置与灌入数量不同，
  缺口大小取决于 anchor 落在哪里，不是固定值。

## 能否采用

**结论：可以作为 `m:`/`s:` 的下推补充，但不能替代 get-data。**

可以下推的：

- `m:<method>` → `method`（完全相等、大小写不敏感，数组形式传多值）。前提是用户语法本身就是完全相等，
  与 `checkMethod` 的 `indexOf` 语义一致（记录侧不转换大小写，实测记录里的 method 都是大写）。
- `s:<数字码>`、`s:<码1>,<码2>` → `status`。前提是用户语法只是「枚举数字状态码」的完全相等。

不能下推的：

- `s:5xx`、任何前缀/范围/通配：`checkStatus` 是 `String(statusCode).toUpperCase()` 的完全相等比较。
- `s:aborted` 之类字符串状态：必须写成 `"aborted (200)"` 这种 Whistle 内部字符串，等于把实现细节
  泄漏给用户，不建议。
- `m:` 的多值若允许空格分隔（`"GET, POST"`），必须在构造时归一成数组，否则第二项失配。

前提条件（缺一不可）：

1. **只能 POST + `application/json`**，参数全部放 body；任何 content-type 失误都会静默返回未过滤结果，
   调用方必须用「返回条数 ≤ count」和结果自检来发现退化。
2. **翻页完整性自己保证**：`startId` 用上一页最后一条记录的 id（必须字符串），「返回条数 < count」
   才表示本轮扫到快照末尾。上游不提供 `endId`/缺口账本；缓存清理时会出现静默缺口（与 get-data 相同），
   另外 `getIdIndex` 依赖字符串序，同毫秒跨位数或时钟回拨时理论上会重复/漏项。
3. **ID/游标可以互通**：两个接口读写同一个 `ids` 数组与 `reqData`，get-data 的 `newIds`/`lastId` 可以直接
   当 `startId`，sessions 返回的 `id` 可以直接当 get-data 的 `startTime`/`lastId`。但语义不对称：
   `startId` 是半开区间，get-data 的 `startTime` 是「含」的（`indexOf+1`），混用时不要共用一套推进规则。
4. **混用 get-data 时注意字段裁剪**：get-data 的 `ids+status` 会删 `url`/`headers`/`rules`；sessions 永远返回
   完整记录。混用时不能假设两次读到的字段集合相同。
5. **记录映射可以复用**：sessions 的数组元素就是 get-data 的 `data.data[id]`，同一个对象、同样的 base64
   与 `body:""` 变形，副作用等价（见 §5）。

最大风险：**静默失效 + 没有缺口账本**。参数通道（query vs body、content-type、数字 `startId`、带空格的
逗号串、未知 `type`）写错时接口一律返回 200 和「看起来合理」的结果，不会报错；同时翻页只能靠
「条数 < count」推断末尾，游标被清理后从保留窗口开头静默继续。两者叠加意味着「少筛了」或「漏了几百条」
都不会有任何上游信号，只能靠调用方自己的条数校验与结果自检来发现。相对而言，
`m:`/`s:` 下推带来的收益（少读非命中记录的正文）是真实的，但前提是调用方愿意承担这套自检成本。
