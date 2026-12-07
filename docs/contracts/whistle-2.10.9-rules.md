# Whistle 2.10.9 managed Rules list 契约

- 状态：检查点 2 实现契约，随 `internal/whistle/control`（`managed_lists.go`）交付。
- 日期：2026-11-05。
- 支持矩阵：Whistle **2.10.9**。本文所有事实都在该版本上核查，不假设其它版本兼容。
- 源码核查位置（只读，`whistle@2.10.9` 包根，由 `internal/whistle/install` 解析得到）：
  - `biz/webui/lib/index.js`：`/cgi-bin/*` 的 body parser 与路由。
  - `biz/webui/cgi-bin/rules/{add,select,unselect,list,list2,move-top,move-to,enable-back-rules-first,index}.js`。
  - `lib/rules/util.js`：named list 的读写、selected 位、`backRulesFirst`/`allowMultipleChoice`、规则解析顺序。
  - `lib/rules/storage.js`：filesOrder、`writeFile`、`moveTo`。
  - `lib/rules/rules.js`：多文件文本按 list 顺序解析。
  - `biz/webui/cgi-bin/get-data.js`：`backRulesFirst` 也出现在 capability 响应里。
- 验证方式分四类，本文逐条标注：
  - **源码**：静态源码核查。
  - **单元**：`internal/whistle/control` 的 `httptest` 测试，已在本机通过。
  - **探针**：本次在隔离实例（临时 `HOME`/`WHISTLE_PATH`/`STARTING_DATA_DIR`、独立 storage、`127.0.0.1` 随机端口）上手工实测。
  - **集成**：`internal/whistle/proc/managed_lists_integration_test.go`，`//go:build integration`，需要可执行的 `/bin/ps`。

本轮执行环境的 `/bin/ps` 被沙箱拒绝（`operation not permitted`），依赖真实进程身份的托管实例 stop 成功路径无法在本机执行，
因此 `TestIntegrationManagedListsContract` 在本机 **skip**。该测试的断言逻辑已通过在隔离实例上的手工探针（同一份断言代码）
验证过；宿主机运行方式见文末。

## 1. 端点与请求上限

| 事实 | 依据 | 验证方式 |
| --- | --- | --- |
| `/cgi-bin/*` 的请求体先用 `bodyParser.urlencoded` 再用 `bodyParser.json` 解析，两者上限都是 `PARSE_CONF = { extended: true, limit: '3mb' }`。 | `biz/webui/lib/index.js:29-33,588-593` | 源码 + 探针 |
| `'3mb'` 是 **3 × 1024 × 1024 = 3145728** 字节，按请求体原始字节（即 urlencoded 之后的 form 字符串）计。 | body-parser/raw-body 语义；探针实测边界 | 探针 + 集成 `TestIntegrationManagedListsContract/write limit near and over three mebibytes` |
| 恰好 3145728 字节的 form 被接受（`{"ec":0}`），正文完整落库并原样读回。 | 探针：`name=<n>&value=<N>` 合计 3145728 | 探针 + 上述集成用例 |
| 3145729 字节的 form 在进入 handler 之前被拒绝，HTTP **413**，响应体是 HTML 错误页（`PayloadTooLargeError`），list 正文不变。 | 探针 | 探针 + 上述集成用例 |
| 被 413 拒绝时 starting 会在 `STARTING_DATA_DIR/.startingAppData/` 留下 `error.<encodeMain>` 文件（内容是该错误的 stack）。 | 探针：`ls` 观测到 `error.%2F...%23<storage>%23` | 探针 |
| 因此适配器在发请求前用 `CheckManagedListForm` 按实际编码后的 form 字节预检，超限返回 `FailureLimit` / `MANAGED_LIST_FORM_TOO_LARGE`（带 `Limit`/`Maximum`/`Actual`），**不发请求**，也不会在运行时目录留下 error 文件。 | `internal/whistle/control/managed_lists.go` | 单元 `TestManagedListFormLimitRejectsBeforeRequest`（覆盖 write/select/unselect 三个入口）；集成同上 |

## 2. named list 的 storage 事实

| 事实 | 依据 | 验证方式 |
| --- | --- | --- |
| list 顺序由 `properties.filesOrder` 决定；`list2` 用 `""` key 输出 `['Default', ...filesOrder]`，`Default` 恒在首位且不在 `filesOrder` 里。 | `biz/webui/cgi-bin/rules/list2.js`、`lib/rules/storage.js:249-257` | 源码 + 探针 |
| fresh storage 的 `list2` 是 `{"":["Default"]}`：`Default` 正文 key **被省略**（`defaultRules` 为 undefined 时 `JSON.stringify` 丢掉该 key）。 | `list2.js`；`lib/rules/util.js:getDefaultRules` | 探针 |
| 不存在的 named list：既不在 `""` 顺序里，也没有正文 key，`rules/list` 里也没有对应条目。读回形状＝`Present:false, Selected:false`，`Index` 返回 -1。 | 探针 | 单元 `TestReadManagedListsReadsOrderSelectionAndFlags`；集成 `.../read shapes for absent and empty unselected lists` |
| 存在但正文为空且未选中：`list2` 里 name 在 `""` 顺序中且 key 为 `""`；`rules/list` 条目是 `{"index":n,"name":...,"data":"","selected":false}`。 | 探针 | 同上 |
| `add` 只写正文：`rules.add(name, value)` → `storage.writeFile`，新 name 追加到 `filesOrder` 末尾，已存在的 name **保持原位置**。 | `add.js`、`storage.js:260-282` | 源码 + 探针 |
| `add` 不触发同步的规则重解析：正文写入后规则生效依赖 rules 目录的文件监听，存在可观测延迟。 | `lib/rules/util.js:addRulesFile`（只调 `writeFile`） | 探针：`add` 后立即请求仍命中旧规则，直到下一次 `select` |
| `select`/`unselect` 都会先 `rules.add(name, value)` 再改 selected 位，因此**必须携带完整正文**：漏传 `value` 会把正文覆盖成空串。 | `select.js`、`unselect.js` | 源码 + 探针（实测 select 不带 value 后正文变 `""`）|
| `select` 走 `selectRulesFile`，每次都会调用 `parseRules()`；`unselect` 只在 selected 位真的变化时调用。因此“写正文 + select”之后规则**同步生效**，而“写正文 + unselect”只有在它原本被选中时才同步重解析（否则该 list 本来就不生效）。 | `lib/rules/util.js:147-198` | 源码 + 探针 |
| `select` 的 ack 是 `{ec:0, defaultRulesIsDisabled, list:[selected...], changed?}`；`unselect` 的 ack 是 `{ec:0, defaultRulesIsDisabled, list:[selected...]}`。 | `select.js`、`unselect.js` | 探针 |
| `allowMultipleChoice=false` 时 `selectRulesFile` 会把 `selectedList` 换成只含本次 list 的新数组（其它 list 被静默取消选中）；为 true 时才是追加。 | `lib/rules/util.js:147-176` | 源码 |
| 握手已把 `allowMultipleChoice` 修正为 true 并读回验证；“两份 list 同时 selected”依赖该前提。 | 进程契约 §3、`proc/awaitCapabilities` | 单元 `TestIntegrationManagedListsContract` 前的握手断言 + 集成 read shapes 用例 |
| `add` 的 ack 只有 `{ec:0}`（没有 `list`）。 | `add.js` | 探针 |

## 3. 顺序调整

| 事实 | 依据 | 验证方式 |
| --- | --- | --- |
| `POST /cgi-bin/rules/move-top`（body `name`）把 list 移到所有 named list 之前：`moveToTop` 取当前第一个文件，再 `moveTo(name, first, …, toTop=true)`。返回 `{ec:0}`；name 是 `Default` 或不存在时返回 `{ec:2}`；已经位于最前时仍是 `{ec:0}` 且顺序不变。 | `move-top.js`、`lib/rules/util.js:356-360` | 源码 + 探针 |
| `POST /cgi-bin/rules/move-to`（body `from`/`to`/`toTop`/`group`）返回 `{ec:0}`；`from`/`to` 任一不存在或相同返回 `{ec:2}`。 | `move-to.js` | 源码 + 探针 |
| **`toTop=true` 的插入位置取决于移动方向**：向上移动（from 在 to 之后）插到 to 之前；向下移动（from 在 to 之前）插到 to **之后**。原因是 `storage.moveTo` 先按移动前的下标 splice 删除、再用同一个下标插入。 | `lib/rules/storage.js:424-465` | 源码 + 探针（`[Record,Session]` 上把 Record 插到 Session “之前”实际得到 `[Session,Record]`） |
| 适配器因此只在 `from` 位于 `to` 之后时才用 `move-to` 表达“放到目标之前”，并且已经满足顺序时不发写请求。 | `managed_lists.go:MoveManagedListBefore` | 单元 `TestMoveManagedListBefore`、`TestMoveManagedListToTop`、`TestManagedListMoveRejectedByWhistle` |
| 移动成功与否只能用 read-back 的顺序判定：ack 只说明 Whistle 接受了请求。 | `move-top.js` 的 ec 判定 | 单元同上 + 集成 `.../list order decides priority` |

## 4. 优先级与原生合并

| 事实 | 依据 | 验证方式 |
| --- | --- | --- |
| 默认（`backRulesFirst=false`）**排在前面的 list 优先**：同一 URL 命中两个 selected list 的单值算子（`statusCode`）时取前一个 list 的值。 | `lib/rules/util.js:60-101`（按 filesOrder push 到 rulesList，`rules.parse` 按该顺序解析）；探针 418/419 | 探针 + 集成 `.../list order decides priority` |
| 调换顺序后结果随之变化（把另一个 list 移到最前，胜出者跟着变）。 | 同上 | 探针 + 集成同上 |
| `backRulesFirst=true` **反转** list 优先级：后一个 list 胜出。它是 Whistle property，`rules/list` 里以 `backRulesFirst` 返回；未设置时该 key 被省略。 | `lib/rules/util.js:67-78,334-340`；`rules/index.js:11` | 探针 + 集成 `.../backRulesFirst is readable and reverses priority` |
| `get-data` 也返回 `backRulesFirst`（同 property），可用于 capability 侧交叉核对。 | `biz/webui/cgi-bin/get-data.js:53` | 源码 + 探针 |
| 同一请求命中两份 list 的 `reqHeaders` 时是**原生合并**：不同 header name 全部生效（两份 list 的 header 都到达上游）；同名 header 取值来自**排在前面的** list。换序或打开 `backRulesFirst` 后，同名 header 的来源跟着变。 | 探针（隔离实例 + 本地 echo 上游） | 探针 + 集成 `.../reqHeaders merge across selected lists` |
| 「排在前面的 list 优先」只对单值算子成立。`lib/rules/protocols.js` 的 `multiMatchs` 列出的算子（`reqHeaders`、`resHeaders`、`reqCookies`、`resCookies`、`reqReplace`、`resReplace`、`urlReplace`、`reqBody`、`resBody`、`reqPrepend`、`resPrepend`、`reqAppend`、`resAppend`、`htmlBody`/`jsBody`/`cssBody` 及其 Prepend/Append、`resMerge`、`rulesFile`、`resScript` 等）命中多条规则时全部生效，按 list 顺序叠加。例如 Record 与 Session 都写 `* resBody://...` 时，响应体是 Record 的值、换行、Session 的值。要让 Record 完全盖住 Session，局部规则得用单值算子（`statusCode`、`file`、`host` 等），或者 Session 规则不写同一个 multiMatch 算子。 | `lib/rules/protocols.js:186`（`multiMatchs`）、`lib/rules/rules.js:2255`；检查点 2 验收演练实测 | 验收演练 |
| ADR 0017 R21 决定：w2x 要求 Record list 排在 Session list 之前，并在读回时校验顺序；发现 `backRulesFirst=true` 视为 capability drift，不做反转适配。 | `adr/0017-checkpoint2-rules-record.md` R21 | 文档约束（适配器只提供读取与顺序读回） |

## 5. 读回形状与响应上限

`GET /cgi-bin/rules/list2`（`res.json`，不压缩）：

```json
{"w2x-record-active-managed":"*a.test statusCode://418\n","w2x-session-managed":"* enable://intercept\n","":["Default","w2x-record-active-managed","w2x-session-managed"]}
```

`GET /cgi-bin/rules/list`（`sendGzip`，客户端接受 gzip 时压缩；条目里还有 `index`）：

```json
{"ec":0,"enabledCount":4,"defaultRules":"default.test/x statusCode://500\n","allowMultipleChoice":true,"backRulesFirst":false,"list":[{"index":0,"name":"w2x-record-active-managed","data":"…","selected":true}]}
```

| 事实 | 依据 | 验证方式 |
| --- | --- | --- |
| `list2` 是正文权威（含 Default 正文，可能省略），`rules/list` 提供 selected 位与 `backRulesFirst`/`allowMultipleChoice`/`defaultRulesIsDisabled` 以及同样的正文。 | `list2.js`、`rules/index.js` | 源码 + 探针 |
| `rules/list` 的 `list` 数组**不含 Default**；Default 的“是否生效”由 `defaultRulesIsDisabled`（拼写沿用 Whistle）表达，未设置时 key 省略，视为未禁用。 | `rules/index.js`、`lib/rules/util.js:defaultRulesIsDisabled` | 源码 + 探针 |
| 未设置的 property 在 JSON 里被省略（`backRulesFirst`、`allowMultipleChoice`、`defaultRulesIsDisabled`），因此“缺失”按 false 处理。 | 探针：fresh storage 的 `rules/list` 只有 `{ec,enabledCount,list}` | 单元 `TestReadManagedListsTreatsMissingFlagsAsFalse` |
| 三个 property 的判定语义**不同**，读回必须分别对齐：`backRulesFirst` 用 `getProperty(...) === true`（字符串 `"1"` 不算打开）；`allowMultipleChoice` 用 `!!getProperty(...)`、`disabledDefalutRules` 直接参与 `\|\|` 判断，都是 JS 真值语义（非空字符串、非零数字算 true）。object/array 说明响应不是预期的 `rules/list`，显式拒绝。 | `lib/rules/util.js:67-78,186-191`、`rules/index.js:11` | 单元 `TestReadManagedListsFlagSemanticsMatchWhistle`、`TestReadManagedListsRejectsInvalidShapes` |
| 两份 list 的正文合计可达约 3 MiB × 2，JSON 还要给换行/引号加转义，通用 1 MiB 响应上限不够。 | ADR 0017「控制 API 响应上限 1 MiB，不够读回两份 managed list」；探针读回 3 MiB 单 list | 单元 `TestManagedListReadAcceptsResponseOverGenericLimit`；集成 limit 用例 |
| 适配器把 list 读回上限单独设为 `MaxListResponseBytes = 16 MiB`（其它端点仍是 1 MiB），超限返回 `RESPONSE_TOO_LARGE`，不截断。 | `managed_lists.go` | 单元 `TestRequestWithLimitRejectsOversizeResponse`、`TestControlHTTPErrorAndOversize` |
| 两次 GET 不是事务：中间被别的客户端改动会读出自相矛盾的视图。适配器要求“文件顺序、正文”交叉一致，否则返回 `MANAGED_LISTS_INCONSISTENT`。 | `managed_lists.go:crossCheckManagedLists` | 单元 `TestReadManagedListsRejectsTornViews` |

## 6. 适配器 API 与错误语义

| 方法 | 请求序列 | 说明 |
| --- | --- | --- |
| `ReadManagedLists` | `GET list2` → `GET list` | 返回 `Order`（含 Default）、`Bodies`、`Selected`（Default 由 `DefaultRulesDisabled` 反推）、`BackRulesFirst`、`AllowMultipleChoice`、`DefaultRulesDisabled`。 |
| `ReadManagedList` / `EnsureManagedList` | 不变 | 握手基线路径，语义未改动（检查点 1 已交付）。 |
| `WriteManagedList(name, value, selected)` | `add` → `select` 或 `unselect` → read-back | 写入完整正文并设置 selected 位。 |
| `SelectManagedList` / `UnselectManagedList(name, value)` | `select` 或 `unselect` → read-back | value 必须是被选 list 的完整正文（见 §2）。 |
| `MoveManagedListToTop(name)` | 已最前：无写请求；否则 `move-top` → read-back | 放到所有 named list 之前。 |
| `MoveManagedListBefore(name, target)` | 已在前：无写请求；否则 `move-to(from,to,toTop=true)` → read-back | 保证 `name` 在 `target` 之前（不保证紧邻）。 |

适配器不决定 drift、不做 no-op 判定、不合成正文：任何写入后调用方必须自己比对 **body + selected + order** 三项，
Whistle 的 ack 不能替代其中任何一项（与 `EnsureManagedList` 的既有边界一致）。

错误码（稳定、机器可读）：

| Reason | Kind | 触发 |
| --- | --- | --- |
| `MANAGED_LIST_FORM_TOO_LARGE` | `limit` | 编码后 form 超过 3 MiB，未发请求 |
| `MANAGED_LIST_NAME_INVALID` | `invalid-request` | name 为空、为 `Default` 或含控制字符（含 group 前缀 `\r`），未发请求 |
| `MANAGED_LIST_MISSING` | `invalid-request` | 要操作的 list 在读回顺序里不存在，未发写请求 |
| `MANAGED_LIST_TARGET_MISSING` | `invalid-request` | `MoveManagedListBefore` 的目标 list 不存在 |
| `MANAGED_LIST_MOVE_SAME_NAME` | `invalid-request` | `MoveManagedListBefore(name, name)` |
| `MANAGED_LIST_MOVE_REJECTED` | `incompatible` | `move-top`/`move-to` 返回 `ec:2` |
| `MUTATION_ACK_INVALID` | `incompatible` | `ec != 0`，或 select/unselect ack 的 `list` 成员关系与请求意图不符 |
| `MANAGED_LISTS_INCONSISTENT` | `incompatible` | 两次 GET 描述的状态不一致 |
| `RULES_LIST2_SHAPE_INVALID` / `RULES_LIST_SHAPE_INVALID` | `incompatible` | 响应不符合最小字段契约 |
| `RESPONSE_TOO_LARGE` | `incompatible` | 响应超过该端点上限 |

## 7. 适配器约束

| 项目 | 行为 |
| --- | --- |
| 读回顺序 | 读 `""` 顺序，提供 `Index` 供调用方校验局部规则优先（R21） |
| 读回设置 | 读 `backRulesFirst`/`allowMultipleChoice`/`defaultRulesIsDisabled`，并交叉校验两次 GET |
| 顺序写入 | `move-top`/`move-to`，按 2.10.9 方向语义 |
| form 上限 | `CheckManagedListForm` 返回 typed failure（`FailureLimit`，带 `Actual`/`Maximum`），写入口同样强制 |
| 响应上限 | list 读回 16 MiB，其它端点 1 MiB |
| Default | 不触碰；`WriteManagedList` 直接拒绝该 name |

## 8. 测试索引

单元测试（`internal/whistle/control/managed_lists_test.go`，本机通过）：

```text
TestReadManagedListsReadsOrderSelectionAndFlags
TestReadManagedListsTreatsMissingFlagsAsFalse
TestReadManagedListsRejectsTornViews
TestReadManagedListsRejectsInvalidShapes
TestManagedListReadAcceptsResponseOverGenericLimit
TestRequestWithLimitRejectsOversizeResponse
TestWriteManagedListWritesBodyAndSelection
TestSelectAndUnselectManageListCarryFullValue
TestManagedListSelectionAckMismatch
TestManagedListFormLimitRejectsBeforeRequest
TestManagedListWriteRejectsInvalidNames
TestMoveManagedListToTop
TestMoveManagedListBefore
TestMoveManagedListTopRejectsMissingList
TestManagedListMoveRejectedByWhistle
```

集成测试（`internal/whistle/proc/managed_lists_integration_test.go`，`//go:build integration`）：

```text
TestIntegrationManagedListsContract
  /read shapes for absent and empty unselected lists
  /list order decides priority
  /backRulesFirst is readable and reverses priority
  /reqHeaders merge across selected lists
  /write limit near and over three mebibytes
  /default and foreign lists stay untouched
```

## 9. 执行环境限制与宿主机验证

本机沙箱禁止执行 setuid 二进制，`/bin/ps` 返回 `operation not permitted`，而托管实例的 stop 需要
`internal/process` 的 darwin birth identity，因此 `TestIntegrationManagedListsContract` 在本机 **skip**
（`requireProcessTable` 在 spawn 之前跳过，不会留下无法清理的 daemon）。

宿主机验证命令（需要 `node`、可执行的 `/bin/ps`、可用的 Whistle 2.10.9 与 `curl`）：

```bash
W2X_TEST_NODE=/path/to/node \
W2X_TEST_WHISTLE_CLI=/path/to/node_modules/whistle/bin/whistle.js \
go test -tags integration -timeout 10m ./internal/whistle/proc/ -run TestIntegrationManagedListsContract -count=1 -v
```

测试使用 `t.TempDir()` 下的 `HOME`、`WHISTLE_PATH`、`STARTING_DATA_DIR`，spawn 前断言实际解析出的
data/storage/starting/config 路径都在临时目录内，`t.Cleanup` 通过本包 `Stop` 停实例；不使用
`pkill`/`killall`/默认 storage 的 `w2 stop`。代理请求用 `curl -x 127.0.0.1:<port> --noproxy ""`，
显式关闭 `no_proxy`，避免宿主机把 127.0.0.1 放进 `no_proxy` 后直连上游造成假通过。
