# 采集正确性 harness 报告（检查点 5 / WP9）

> 本文是开发过程记录，仅供追溯，不替代当前版本验证。

> 发布说明：原始机器路径与进程身份已脱敏为占位或合成标识；测量数值、原始清理结论及限制不变。

- 状态：完整运行（full）
- 运行区间：2026-11-09T20:37:23.092Z 至 2026-11-09T20:52:02.062Z
- 原始数据：同目录的 `correctness-2026-11-09.json`（`-plan` 的骨架是 `correctness-pending.json`）
- 结论边界：任何对账不一致都让 harness 失败；契约写明的合法差异必须出现在下面的预期差异表里。
- 本文件由 `go run -tags benchmark ./scripts/benchmark/correctness -plan` 生成模板；表中的 `—` 表示未测量，不是测得 0。

## 怎么跑

```bash
# 宿主机完整运行（search 三种并发各 400 条 + 清理 2000 条 + 3 个 wait + detail/replay 抽样）
make build
go run -tags benchmark ./scripts/benchmark/correctness \
  -binary ./bin/w2x \
  -whistle-package "$(npm root -g)/whistle" \
  -out docs/notes/benchmarks/correctness-$(date +%F).json \
  -md  docs/notes/benchmarks/correctness.md

# 冒烟（一条命令，只验证 harness 自身；清理场景仍需跨过 1800 条门槛）
go run -tags benchmark ./scripts/benchmark/correctness -smoke \
  -binary ./bin/w2x -whistle-package "$(npm root -g)/whistle" \
  -out /tmp/correctness-smoke.json -md /tmp/correctness-smoke.md

# 只输出报告骨架（不启动进程；用于审查报告形状）
go run -tags benchmark ./scripts/benchmark/correctness -plan \
  -out docs/notes/benchmarks/correctness-pending.json \
  -md  docs/notes/benchmarks/correctness.md
```

只跑部分场景：`-scenarios search-fidelity,wait-accuracy`；环境变量：`W2X_BENCH_SCENARIOS`、`W2X_BENCH_SMOKE=1`、`W2X_BENCH_CORR_RECORDS`（每个并发档位条数）、`W2X_BENCH_CORR_CONCURRENCY`（逗号分隔）、`W2X_BENCH_CORR_CLEANUP_RECORDS`、`W2X_BENCH_CORR_NOISE_RATE`、`W2X_BENCH_CORR_WAIT_TIMEOUT`、`W2X_BENCH_CORR_CLEANUP_TIMEOUT`。

## 宿主机前置

- 已构建的 `bin/w2x`（`make build`），以及能解析到 Node 的 `PATH`（或 `-node`）。
- 一个本机 Whistle 2.10.9 包目录；harness 会复制到临时目录，不修改原目录。
- `/bin/ps` 可执行（Session 所有权证明与残留检查依赖它）。
- 只用临时 HOME/`WHISTLE_PATH`/workspace；不读写真实的 `~/.w2x`、`~/.WhistleAppData`，不改设备代理与系统证书。

## 环境与规模

| 项 | 值 |
| --- | --- |
| platform | darwin/arm64 |
| Go | go1.26.4 |
| Node | v24.18.0 |
| Whistle | 2.10.9 |
| w2x | 0861c5b |
| 并发档位 | 1, 8, 32 |
| 每档批量请求数 | 400 |
| 清理场景请求数（reqCacheSize=600） | 2000 |
| wait 背景噪声 | 50.0/s |
| 批量 search --limit | 500 |
| wait 超时 / ready / 清理等待 | 60.0s / 20.0s / 120.0s |
| 场景筛选 | — |
| 根目录（仅保留时） | — |

## 覆盖矩阵

| 维度 | 取值 | 覆盖它的形状 | 证明方式 |
| --- | --- | --- | --- |
| method | GET | get-text, get-with-body | detail 的 summary.method 与账本逐条比较 |
| method | POST | post-text, post-binary, post-gzip-request | detail 的 summary.method 与账本逐条比较 |
| method | PUT / DELETE / HEAD / OPTIONS | put-64k, delete-empty, head-text, options-empty | 同上；HEAD/204 的响应正文按契约 absent |
| request body | GET 带正文（Whistle 视为无正文） | get-with-body | fixture 收到 0 字节列为预期差异；记录按 unavailable + body-missing 比较 |
| request body | empty / 300 B text / 64 KiB / 1 MiB-1 KiB / binary(0x00+非 UTF-8) / gzip / over 1 MiB | post-empty, post-text, put-64k, post-1m, post-binary, post-gzip-request, post-over-limit | detail 的 req.body sha256/length/state/completeness 与账本比较 |
| response body | empty / text / JSON / binary / gzip / chunked / 近 1 MiB / 超 1 MiB | get-empty-response, get-text, get-500, post-binary, post-gzip-request, put-64k, get-res-near-limit, get-res-over-limit | detail 的 res.body sha256/length/state 与账本比较；超限按契约 unavailable |
| status | 200 / 204 / 301 / 404 / 500 | get-text, delete-empty, get-301, get-404, get-500 | search 与 detail 的 status 与账本比较 |
| behavior | 2 s 慢响应 / 上游中途断开 | get-slow, get-aborted | 慢响应只影响耗时；中断按 state=aborted 与 body-missing 比较 |
| headers | 自定义头 / 同名多值 / 大小写不同 | header-variants, 所有形状的 X-W2XC-Case | headers.entries 的小写名与值逐项比较；rawHeaderNames 回退作为事实记录 |

## 对账口径

- 账本在发送前构造：每条请求的唯一 ID 同时出现在 URL 路径与 query 里，过滤式用 `/w2xc/<ID>/` 精确命中。
- 每个场景先核对 fixture 实际收到的请求（方法、路径、query、账本设置的头、正文 sha256/长度），再核对 w2x 记录；前者证明 harness 没发错，后者才归因到产品。
- search 完整性：按唯一 ID 的 search 必须恰好 1 条；批次 search 的 `matchedCount`、`returnedCount`、`truncated` 与账本条数一致，且没有重复 trafficId 或账本外的 URL。
- detail 保真度：`--select summary url req.headers req.body res.headers res.body` 与账本逐字段比较；正文比较 sha256 与字节长度，编码（utf8/base64）由已存字节的 UTF-8 校验决定。
- 清理与 coverage：先等强制截断的 tick 生效（整批 `matchedCount` 落到 `total-reqCacheSize` 以内且连续两次轻量观察相同），再按每 100 条一个桶取回桶内全部条目；桶计数之和、桶条目数与整批 `matchedCount`必须一致，保留量落在 `2N..total-reqCacheSize`、最新一个桶完整（都在按 `endTime` 老化的 2 分钟窗口打开之前），summary 的 `matchedCount`/`returnedCount`/`truncated` 与实测一致，coverage 必须带 `no-eviction-ledger`。按 `endTime` 老化会产生任意位置的缺口，因此不要求严格连续后缀；错位保留的记录会把 trafficId/state/startedAt/endedAt 写进发现。
- wait：每个 wait 读到 ready 后才发目标；ready 之前放在同一批次前缀里的请求不得被交付；交付的 trafficId 再用 detail 与账本比较内容。
- replay：可重放请求在 fixture 侧必须多出恰好一条到达，且方法/路径/query/账本头/正文 sha256 与原记录一致；不可重放请求必须返回 `TRAFFIC_SOURCE_INCOMPLETE` + 具体 `details.reason`，且 fixture 没有新到达。
- 任何未在下面的预期差异表里声明的偏离都是硬门槛失败，报告会把 ID、字段、期望、实际全部列出；每条差异还带观测时间与 1/5/15 分钟负载（CLI 失败取失败时刻，其它差异取对账组开始时刻），便于与宿主机日志对照。

## 预期差异表

| ID | 形状 | 字段 | 期望 | 契约依据 | 状态 |
| --- | --- | --- | --- | --- | --- |
| head-no-response-body | head-text | response.body.state | absent，且不产生 body-missing | docs/traffic-model.md §3.6 / docs/contracts/whistle-2.10.9-get-data.md §10 | enforced |
| status-204-no-response-body | delete-empty, options-empty | response.body.state | absent，且不产生 body-missing | docs/traffic-model.md §3.6 | enforced |
| gzip-request-stored-decompressed | post-gzip-request | request.body | 记录的是解压后的字节；sha256 按解压结果比较 | docs/contracts/whistle-2.10.9-composer.md §4（探针 gzip_request_body_is_stored_decompressed） | enforced |
| gzip-response-stored-decompressed | post-gzip-request | response.body | 记录的是解压后的字节；gzip 正文可能晚于 endTime，detail 有界重读 | docs/contracts/whistle-2.10.9-get-data.md §6 / §15.4（C4 gzip 晚到） | enforced |
| request-over-whistle-limit-unavailable | post-over-limit | request.body | unavailable + body-missing（Whistle 整段丢弃正文，只留 req.size） | docs/contracts/whistle-2.10.9-get-data.md §10（请求侧 1 MiB 上限） | enforced |
| response-over-whistle-limit-unavailable | get-res-over-limit | response.body | unavailable + body-missing（Whistle 整段丢弃正文，只留 res.size） | docs/contracts/whistle-2.10.9-get-data.md §10（响应侧 1 MiB 上限） | enforced |
| get-with-body-record-unavailable | get-with-body | request.body | unavailable + body-missing：Whistle 不转发也不记录 GET 正文，w2x 因 Content-Length>0 如实标不完整 | Whistle 2.10.9 lib/util/common.js:1647-1660 (hasRequestBody) / docs/traffic-model.md §3.6 | enforced |
| get-with-body-not-forwarded | get-with-body | transport.body | fixture 收到 0 字节请求正文 | Whistle 2.10.9 lib/util/common.js:1647-1660 (hasRequestBody) / docs/contracts/whistle-2.10.9-composer.md §3（探针 methods_decide_whether_body_is_sent） | enforced |
| aborted-mid-response | get-aborted | state | state=aborted、statusCode 仍是 200、响应正文 unavailable + body-missing | docs/contracts/whistle-2.10.9-get-data.md §8（上游在响应头之后断开） | enforced |
| duplicate-header-node-join | header-variants | *.headers.<name> | 同名多值头可以分别成条，也可以是单条 "a, b" | docs/contracts/whistle-2.10.9-composer.md §3（探针 duplicate_request_headers_survive_replay） | enforced |
| header-raw-name-fallback | header-variants | *.headers.<name>.originalName | mixed-case 拼写被保留；rawHeaderNames 缺失时回退观察拼写（事实，不判失败） | docs/contracts/whistle-2.10.9-get-data.md §14.3 | enforced |
| zero-length-body-recorded-empty | post-empty, delete-empty, get-empty-response, get-301 | request/response.body.state | empty + complete（修复 cp5-emptybody 后；修复合入前 harness 会失败，这是预期的） | docs/traffic-model.md §3.6（零长正文） | enforced |
| capture-3mib-truncation-unreachable | all | response.body.state | 本 harness 不触发 w2x 的 3 MiB 截断（Whistle 1 MiB 上限先丢弃正文） | docs/traffic-model.md §3.6 / docs/contracts/whistle-2.10.9-get-data.md §10 | not-covered |
| replay-2mib-early-response | replay | response.body.state | 重放回包超过 2 MiB 时只证明前缀（truncated，totalBytes=null） | docs/contracts/whistle-2.10.9-composer.md §2.3 | not-covered |

`enforced` 的比较器实际执行；`not-covered` 是本轮语料没有触发、但已知道理的限制；`uncertain` 只在契约未收敛时使用（本轮没有这种行，零长正文已按产品修复后的 empty + complete 要求）。

## 结果

| 场景 | 状态 | 发出 | fixture 收到 | 对账项 | 差异 | 已声明差异 |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| search-fidelity | ok | 1227 | 1227 | 4506 | — | 3 |
| cache-cleanup | ok | 2000 | 2000 | 2000 | — | — |
| wait-accuracy | ok | 8 | 158 | 16 | — | — |
| detail-replay | ok | 21 | 21 | 51 | — | 3 |

### search-fidelity — search completeness and fidelity under 1/8/32 concurrency

- 状态：ok
- reqCacheSize：10000；耗时：743.7s
- 发出 1227 条；fixture 收到 1227 条（其中不属于账本的背景请求 0 条）

| 对账类型 | 标签 | 期望 | 比较 | 差异 | 已声明差异 |
| --- | --- | ---: | ---: | ---: | ---: |
| transport | corpus | 21 | 21 | 0 | 2 |
| transport | c1 | 402 | 402 | 0 | 0 |
| transport | c8 | 402 | 402 | 0 | 0 |
| transport | c32 | 402 | 402 | 0 | 0 |
| search-single | corpus | 21 | 21 | 0 | 0 |
| detail | corpus | 0 | 21 | 0 | 1 |
| search-batch | corpus | 21 | 21 | 0 | 0 |
| search-single | c1 | 0 | 0 | 0 | 0 |
| detail | c1 | 0 | 402 | 0 | 0 |
| search-batch | c1 | 402 | 402 | 0 | 0 |
| search-single | c8 | 402 | 402 | 0 | 0 |
| detail | c8 | 0 | 402 | 0 | 0 |
| search-batch | c8 | 402 | 402 | 0 | 0 |
| search-single | c32 | 402 | 402 | 0 | 0 |
| detail | c32 | 0 | 402 | 0 | 0 |
| search-batch | c32 | 402 | 402 | 0 | 0 |

本场景没有对账差异。

### cache-cleanup — cache cleanup is measured before Whistle's time ageing starts

- 状态：ok
- reqCacheSize：600；耗时：33.8s
- 发出 2000 条；fixture 收到 2000 条（其中不属于账本的背景请求 0 条）

| 对账类型 | 标签 | 期望 | 比较 | 差异 | 已声明差异 |
| --- | --- | ---: | ---: | ---: | ---: |
| transport | e | 2000 | 2000 | 0 | 0 |
| cleanup | e | 0 | 0 | 0 | 0 |

本场景没有对账差异。

### wait-accuracy — traffic wait delivers each target once and nothing else

- 状态：ok
- reqCacheSize：3000；耗时：22.6s
- 发出 8 条；fixture 收到 158 条（其中不属于账本的背景请求 150 条）

| 对账类型 | 标签 | 期望 | 比较 | 差异 | 已声明差异 |
| --- | --- | ---: | ---: | ---: | ---: |
| wait | wait-a | 1 | 1 | 0 | 0 |
| detail | wait-a | 0 | 1 | 0 | 0 |
| wait | wait-b | 2 | 2 | 0 | 0 |
| detail | wait-b | 0 | 1 | 0 | 0 |
| detail | wait-b | 0 | 1 | 0 | 0 |
| wait | wait-c | 1 | 1 | 0 | 0 |
| detail | wait-c | 0 | 1 | 0 | 0 |
| transport | wait | 8 | 8 | 0 | 0 |

本场景没有对账差异。

### detail-replay — detail and replay agree with the fixture

- 状态：ok
- reqCacheSize：3000；耗时：52.8s
- 发出 21 条；fixture 收到 21 条（其中不属于账本的背景请求 0 条）

| 对账类型 | 标签 | 期望 | 比较 | 差异 | 已声明差异 |
| --- | --- | ---: | ---: | ---: | ---: |
| transport | r | 21 | 21 | 0 | 2 |
| detail | corpus | 0 | 21 | 0 | 1 |
| replay | sampling | 0 | 9 | 0 | 0 |

本场景没有对账差异。

## 不变量（硬门槛）

| 不变量 | 状态 | 证据 |
| --- | --- | --- |
| correctness-reconciliation | pass | 4506 reconciliation item(s) matched the ledger; no unexplained difference |
| correctness-fixture-ledger | pass | 1227 ledger request(s) reached the fixture; 0 unrelated noise receipt(s) |
| no-residual-process-or-temp-file | pass | session kill deleted the owned resources; every recorded birth identity is gone and no benchmark artifact remains |
| correctness-reconciliation | pass | 2000 reconciliation item(s) matched the ledger; no unexplained difference |
| correctness-fixture-ledger | pass | 2000 ledger request(s) reached the fixture; 0 unrelated noise receipt(s) |
| no-residual-process-or-temp-file | pass | session kill deleted the owned resources; every recorded birth identity is gone and no benchmark artifact remains |
| correctness-reconciliation | pass | 16 reconciliation item(s) matched the ledger; no unexplained difference |
| correctness-fixture-ledger | pass | 8 ledger request(s) reached the fixture; 150 unrelated noise receipt(s) |
| wait-exits-and-state-file-removed | pass | every wait exited, was reaped, and removed its observer state file |
| no-residual-process-or-temp-file | pass | session kill deleted the owned resources; every recorded birth identity is gone and no benchmark artifact remains |
| correctness-reconciliation | pass | 51 reconciliation item(s) matched the ledger; no unexplained difference |
| correctness-fixture-ledger | pass | 21 ledger request(s) reached the fixture; 0 unrelated noise receipt(s) |
| no-residual-process-or-temp-file | pass | session kill deleted the owned resources; every recorded birth identity is gone and no benchmark artifact remains |
| observer-resources-return-to-baseline | not-run | verified in-process by go test ./internal/traffic/wait -run TestObservationReleasesGoroutinesAndFDs (runs in make check, no real Whistle) |

## 发现

本轮没有记录到只记录不修复的事实。

## 待宿主机确认

本轮没有未收敛的观察；`uncertain` 分支会在真实运行里写到这里。

## 限制

- Single host, single Whistle 2.10.9 instance per scenario; results are not a cross-machine claim.
- HTTP-only fixture traffic through the Session proxy; no HTTPS MITM, SSE, WebSocket or CONNECT tunnels.
- Bodies above Whistle's 1 MiB per-side retention limit are expected to be dropped whole; w2x's 3 MiB truncation path needs enable://bigData and is not covered.
- Whistle does not forward request bodies for GET/HEAD/OPTIONS/CONNECT (lib/util/common.js:1647-1660), so the fixture receipt for get-with-body is expected to be empty while the record is incomplete + body-missing.
- Zero-length bodies (POST/DELETE empty request, 200/301 empty response) must be recorded as empty + complete; a run against a build before the cp5-emptybody fix fails by design.
- The fixture records method/URL/headers/body sha256+length only; request bodies are not retained by the harness.
- Background noise in the wait scenario uses the same fixture but a different path prefix, so it never enters the target ledger.
- Cache cleanup runs under two independent Whistle rules (lib/util/data-server.js:18-24,147-203): forced truncation (len>=3x reqCacheSize, keeps 2x) and endTime ageing (anything older than 2 minutes, whatever its id order). The snapshot is therefore taken right after the truncation tick and before sendStarted+2min, and its bucket counts, bucket items and whole matchedCount must agree; when the measurement does end up inside the ageing window the retained-count lower bound and the newest-bucket gate are dropped and the report says so.
- Per-ID search/detail calls are separate CLI processes; their process startup is part of the run time, not of the correctness claim.
- The repository sandbox cannot execute /bin/ps or bind local ports, so a template/pending report is not a measurement.
- When a run fails or -keep is set, the temporary root is preserved and its path is recorded in the JSON report.


## 协调者说明（2026-11-10 宿主机完整运行）

这一节由协调者手写，重新生成报告时会被覆盖，需要重新补上。

本报告是第三次完整运行，前两次发现的问题都已修复：

- 零长正文（POST/DELETE 空请求、200/301 空响应）被判成 `incomplete` + `body-missing`，第一次运行有 363 条。Whistle 对零字节正文有两种写法：判定这一侧有正文、但一个字节都没收到时写 `body:null`；判定这一侧没有正文时写 `body:false`。两次产品修复（77ca455、f4236b8）把这两种写法都判成 `empty` + complete，契约 §10 已补上源码依据。
- 原来的清理场景没有考虑 Whistle 的按时间老化：缓存超过 reqCacheSize 后，每个 tick 都会删掉结束超过 2 分钟的记录。现在改成在强制截断之后、老化开始之前测一次（5f05db7），契约 §11 已补上这条规则。
- harness 并发发送时请求顺序与账本下标错位，第二次运行把 172 条较新的记录报成「保留集不连续」；改为按下标顺序发送后（001bdc7）没有再出现。
- 完整运行之前的冒烟运行里，detail 在负载下偶发一次 `SESSION_RUNNING_UNHEALTHY`。原因是健康探测对 control API 只试一次，一次超过 2 s 就判不健康；现在对超时和连接失败在探测预算内重试一次（a899348），身份不符等确定性结论仍立即失败。三次完整运行都没有出现。
