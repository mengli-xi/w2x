# 检查点 5 性能报告

> 本文是开发过程记录，仅供追溯，不替代当前版本验证。

> 发布说明：原始机器路径与进程身份已脱敏为占位或合成标识；测量数值、原始清理结论及限制不变。

- 状态：完整运行（full）
- 运行区间：2026-11-09T19:38:04.053Z 至 2026-11-09T20:21:48.556Z
- 原始聚合数据：同目录的 `checkpoint5-<日期>.json`
- 结论边界：数值只出报告，不设门槛（ADR 0019 R34、ADR 0020 R42/R43）；soak 的平稳性只是趋势描述，不改变退出码。

## 怎么跑

```bash
# 宿主机完整运行（背景 60s + 两个缓存规模 + body 正则 + detail + 30 分钟 soak）
make build
go run -tags benchmark ./scripts/benchmark/checkpoint5 \
  -binary ./bin/w2x \
  -whistle-package "$(npm root -g)/whistle" \
  -checkpoint4 docs/notes/benchmarks/checkpoint4-2026-11-07.json \
  -out docs/notes/benchmarks/checkpoint5-$(date +%F).json \
  -md  docs/notes/benchmarks/checkpoint5.md

# 冒烟（一条命令，每阶段缩小规模；只验证 harness 自身，不出性能结论）
go run -tags benchmark ./scripts/benchmark/checkpoint5 -smoke \
  -binary ./bin/w2x -whistle-package "$(npm root -g)/whistle" \
  -out /tmp/checkpoint5-smoke.json -md /tmp/checkpoint5-smoke.md

# 只输出场景骨架（不启动进程；用于审查报告形状）
go run -tags benchmark ./scripts/benchmark/checkpoint5 -plan \
  -out docs/notes/benchmarks/checkpoint5-pending.json \
  -md  docs/notes/benchmarks/checkpoint5.md
```

也可以只跑部分场景：`-scenarios background-only,search-cache-3000`，或环境变量
`W2X_BENCH_SCENARIOS` / `W2X_BENCH_SMOKE=1` / `W2X_BENCH_DURATION=5m`（缩短 soak）/
`W2X_BENCH_C5_SEARCH_RUNS` / `W2X_BENCH_C5_DETAIL_RUNS` / `W2X_BENCH_C5_SOAK_DURATION` /
`W2X_BENCH_C5_SOAK_CYCLE` / `W2X_BENCH_C5_SOAK_SAMPLE_INTERVAL` / `W2X_BENCH_C5_RECORDS` /
`W2X_BENCH_C5_BODY_REGEX_BYTES` / `W2X_BENCH_C5_LARGE_BODY_BYTES` / `W2X_BENCH_C5_CHECKPOINT4`。

## 宿主机前置

- 已构建的 `bin/w2x`（`make build`），以及能解析到 Node 的 `PATH`（或 `-node`）。
- 一个本机 Whistle 2.10.9 包目录（例如 `npm root -g` 下的 `whistle`）；harness 会把它复制到临时目录并插桩，不修改原目录。
- `/bin/ps` 可执行；darwin 上 FD 采样还需要 `lsof`（Linux 读 `/proc/<pid>/fd`）。
- `/bin/ps` 不可用或 Whistle 起不来时 harness 直接失败：模板与骨架不是测量结果。
- 不需要也不应该使用用户自己的 w2x Session：harness 只用临时 HOME/WHISTLE_PATH。

## 实现位置

- 指标、判定口径、场景展开、报告 schema 与 Markdown 在 `internal/benchmarks/checkpoint4` 的
  `checkpoint5_*.go`（包名仍是 `checkpoint4`，复用该包已有的隔离环境、Whistle 副本插桩、
  进程表/`session stats` 采样、Session 生命周期与 kill 收尾、报告原子写），它们的单测进入 `make check`。
- 真实编排（`session new`/`session kill`/`traffic search`/`traffic detail`/`traffic wait`/`ps`/
  `lsof`/本机 fixture）在同包的 `checkpoint5_run_unix.go`（`//go:build unix && benchmark`），
  只由 `scripts/benchmark/checkpoint5` 入口调用；`make check` 既不编译也不执行这些编排文件。
- 选择“同包新文件 + 独立入口/报告”而不是新建包：新建包要么复制约一千行编排，要么先把检查点 4 的
  `runner`/`collector` 抽成公共包并重改已交付代码；两者都不属于本工作包应有的风险。

## 口径

- Whistle CPU% = 主进程累计 CPU 时间差 / 首末两次 `ps` 采样之间的实际时长，单核满载 100%（与 `benchmarks/RESULTS.md`、get-data 契约 §15.7 的 C7 同口径）。
- Whistle/wait 的 RSS 与 FD 是采样最大值，不是连续监测的峰值；FD 取不到时是 null，不是 0。
- search/detail 延迟 = CLI 进程启动到退出的实际耗时（含进程启动、Whistle 读取、投影与 JSON 输出），p50/p95 用 nearest-rank。它不是产品 SLA，也不是 proxy-only 延迟。
- `readBytes`/`scannedCount`/`matchedCount`/`returnedCount` 直接取每次 search 的 summary；`readBytes` 是从 Whistle 读到的 JSON 实体字节数，不含被页大小折半丢弃的尝试。
- body 正则场景的每条请求正文是 Whistle 请求正文保留上限 1 MiB 减 1 KiB；search 的总预算是 5s，用尽时报告`FILTER_EVALUATION_TIMEOUT`（operational，exit 1），`timeoutRuns` 计数并保留该次运行。
- soak 每轮 = 启动 wait → 交付 1 个目标 → SIGTERM 取消；每轮记录 ready/交付/退出/状态文件删除，按采样间隔记录 Whistle 与 wait 的 RSS/FD、观察者状态文件里的 goroutine 数，以及同期的 `session stats`。
- soak 平稳性判定口径：对每个指标取有值的采样序列，按时间三等分，比较首段与末段的中位数（偶数个取中间两个的平均）。 有效采样少于 6 个时该指标记 unknown：两段各不足 2 个样本，中位数不具描述意义。 |变化| ≤ 10% 记 flat；10% < |变化| ≤ 25% 记 mild；> 25% 记 drift。 结论：没有采样 ⇒ no-samples；有失败轮次 ⇒ cycle-failures；任一指标 drift ⇒ drifting；任一指标 unknown ⇒ inconclusive；只有 mild ⇒ mild-change；全部 flat ⇒ stable。 这些阈值只用于描述趋势，不设置通过/失败门槛，也不改变 harness 退出码（ADR 0019 R34、ADR 0020 R43）。
- 机器负载（load average）在场景内每 5s 采样一次，起止值与最大值见 JSON。

## 环境

| 项 | 值 |
| --- | --- |
| platform | darwin/arm64 |
| Go | go1.26.4 |
| Node | v24.18.0 |
| Whistle | 2.10.9 |
| w2x | 2ca3a5c |
| 噪声（最大速率） | 20.0/s |
| search/detail 重复次数 | 5 / 5 |
| soak | 1800s 总时长 / 10s 轮间隔 / 60s 采样间隔 |
| 正文大小（body 正则 / detail 大正文） | 1047552 B / 1048576 B |
| 场景筛选 | — |
| 检查点 4 对照 | [checkpoint4-2026-11-07.json](checkpoint4-2026-11-07.json) |
| load average（起） | 16.59 / 14.82 / 14.09 |
| load average（止） | 19.90 / 17.34 / 16.68 |

## 结果

### 背景流量（无 wait）

| 场景 | Whistle CPU% | Whistle RSS max | 噪声 (req/s) | 说明 |
| --- | ---: | ---: | ---: | --- |
| background-only | 2.92% | 193839104 B | 20.0 | 与检查点 4 url-pushdown 同速率/方法/路径前缀 |

### 与检查点 4 的对照

| 检查点 4 场景 | Whistle CPU% | Whistle RSS max | 噪声 (req/s) | 口径说明 |
| --- | ---: | ---: | ---: | --- |
| idle-baseline | 0.13% | 115982336 B | 0.0 | idle window without observers or noise; not comparable to the background-only run |
| url-pushdown | 5.21% | 179421184 B | 20.0 | same noise rate/method/path prefix and reqCacheSize as background-only |
| no-pushdown | 5.14% | 164872192 B | 20.0 | listed for context only |
| parallel-3 | 5.54% | 192315392 B | 20.0 | listed for context only |
| body-filter | 3.64% | 172064768 B | 10.0 | listed for context only |
| cache-eviction | 9.33% | 243613696 B | 50.0 | listed for context only |

**一个 wait 自身的 Whistle CPU 份额**：+2.30 个百分点（wait share = checkpoint 4 url-pushdown CPU − this run's background-only CPU; both use 20 req/s noise, the same fixture and reqCacheSize 3000, but they are different runs on a shared host）。

> 对照用的是检查点 4 上一次运行的数值，不是同一次运行：宿主负载、GC 状态与页面缓存都可能不同，差值只能当作量级参考。

### search 延迟与读取量

| 场景 | 用例 | 期望下推 | 下推 | runs | p50/p95/max (ms) | readBytes 中位 | scannedCount 中位 | matched 中位 | 超时 |
| --- | --- | --- | --- | ---: | --- | ---: | ---: | ---: | ---: |
| search-cache-3000 | url-pushdown | 是 | 是 | 5 | 1063.5 / 1552.9 / 1552.9 (n=5) | 13878 | 6 | 6 | 0 |
| search-cache-3000 | no-pushdown | 否 | 否 | 5 | 800.2 / 2311.5 / 2311.5 (n=5) | 6133537 | 3001 | 0 | 0 |
| search-cache-10000 | url-pushdown | 是 | 是 | 5 | 455.2 / 489.0 / 489.0 (n=5) | 41532 | 20 | 20 | 0 |
| search-cache-10000 | no-pushdown | 否 | 否 | 5 | 2029.4 / 2209.4 / 2209.4 (n=5) | 20441193 | 10001 | 0 | 0 |
| body-regex-budget | body-regex-scan | 否 | 否 | 5 | 45090.6 / 46920.9 / 46920.9 (n=5) | 699462344 | 501 | 0 | 0 |
| body-regex-budget | body-substring-control | 否 | 否 | 5 | 50797.5 / 52651.2 / 52651.2 (n=5) | 699462370 | 501 | 500 | 0 |

> body 正则用例（`body-regex-scan`）与子串对照（`body-substring-control`）读取同样的字节；两者的耗时差近似正则求值成本。超时列是 `FILTER_EVALUATION_TIMEOUT` 的次数，不是失败门槛。

### detail 延迟

| 场景 | 用例 | 正文 | runs | p50/p95/max (ms) | 错误码 |
| --- | --- | ---: | ---: | --- | --- |
| detail-latency | small-body | 1024 B | 5 | 567.1 / 1065.6 / 1065.6 (n=5) | — |
| detail-latency | large-body | 1048576 B | 5 | 990.4 / 1636.9 / 1636.9 (n=5) | — |

### soak

轮次：180（交付 180，被 SIGTERM 取消 180，自然退出 0，失败 0）

结论：drifting（至少一个指标变化超过 25%）（只报告，不设门槛）

| 指标 | 采样数 | 首段中位 | 末段中位 | 变化 | 分类 |
| --- | ---: | ---: | ---: | ---: | --- |
| whistle.rssBytes | 26 | 189202432.00 | 246382592.00 | +30.22% | drift |
| whistle.fds | 26 | 25.00 | 25.00 | +0.00% | flat |
| wait.rssBytes | 26 | 22953984.00 | 22896640.00 | -0.25% | flat |
| wait.fds | 26 | 11.00 | 11.00 | +0.00% | flat |
| wait.goroutines | 25 | 9.00 | 9.00 | +0.00% | flat |

判定口径：对每个指标取有值的采样序列，按时间三等分，比较首段与末段的中位数（偶数个取中间两个的平均）。 有效采样少于 6 个时该指标记 unknown：两段各不足 2 个样本，中位数不具描述意义。 |变化| ≤ 10% 记 flat；10% < |变化| ≤ 25% 记 mild；> 25% 记 drift。 结论：没有采样 ⇒ no-samples；有失败轮次 ⇒ cycle-failures；任一指标 drift ⇒ drifting；任一指标 unknown ⇒ inconclusive；只有 mild ⇒ mild-change；全部 flat ⇒ stable。 这些阈值只用于描述趋势，不设置通过/失败门槛，也不改变 harness 退出码（ADR 0019 R34、ADR 0020 R43）。

| 采样 | 经过 | Whistle RSS | Whistle FD | wait RSS | wait FD | wait goroutines | stats |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| 1 | 1s | 125992960 | 25 | 22347776 | 11 | — | ok |
| 2 | 73s | 162299904 | 25 | 22822912 | 11 | 9 | ok |
| 3 | 141s | 153387008 | 25 | 22839296 | 11 | 9 | ok |
| 4 | 213s | 240812032 | 25 | 22921216 | 11 | 9 | ok |
| 5 | 282s | 142540800 | 25 | 22986752 | 11 | 9 | ok |
| 6 | 352s | 216104960 | 25 | 23003136 | 11 | 9 | ok |
| 7 | 422s | 242647040 | 25 | 23035904 | 11 | 9 | ok |
| 8 | 491s | 243466240 | 25 | 23347200 | 11 | 9 | ok |
| 9 | 563s | 245563392 | 25 | 22642688 | 11 | 9 | ok |
| 10 | 631s | 246333440 | 25 | 22249472 | 11 | 9 | ok |
| 11 | 702s | 176504832 | 25 | 22724608 | 11 | 8 | ok |
| 12 | 772s | 140361728 | 25 | 23363584 | 11 | 8 | ok |
| 13 | 842s | 203014144 | 25 | 23068672 | 11 | 9 | ok |
| 14 | 912s | 244842496 | 25 | 22593536 | 11 | 8 | ok |
| 15 | 982s | 244940800 | 25 | 22822912 | 11 | 9 | ok |
| 16 | 1052s | 245923840 | 25 | 23166976 | 11 | 8 | ok |
| 17 | 1122s | 246497280 | 25 | 22839296 | 11 | 8 | ok |
| 18 | 1192s | 247021568 | 25 | 23216128 | 11 | 9 | ok |
| 19 | 1263s | 248086528 | 25 | 23330816 | 11 | 9 | ok |
| 20 | 1333s | 248168448 | 25 | 22839296 | 11 | 9 | ok |
| 21 | 1402s | 248643584 | 25 | 23150592 | 11 | 9 | ok |
| 22 | 1472s | 249085952 | 25 | 22429696 | 11 | 9 | ok |
| 23 | 1542s | 179421184 | 25 | 22953984 | 11 | 9 | ok |
| 24 | 1612s | 244252672 | 25 | 22724608 | 11 | 9 | ok |
| 25 | 1682s | 161087488 | 25 | 22953984 | 11 | 9 | ok |
| 26 | 1751s | 244678656 | 25 | 22511616 | 11 | 9 | ok |

## 场景详情

### background-only — background traffic without any wait

- 配置：Session with the default reqCacheSize, 20 requests/s of noise and no traffic wait; same rate, method and path prefix as checkpoint 4's url-pushdown scenario.
- 期望：Whistle CPU for background traffic alone; subtracting it from checkpoint 4's url-pushdown isolates the cost of one wait.
- reqCacheSize：3000
- 场景耗时：61s
- 状态：ok
- 背景噪声：目标 20.0/s，实际 1240，错误 0，后端收到 1240
- session stats 采样：成功 12，失败 0，被场景结束取消 1；窗口 CPU 最大值 5.00%
- get-data（Whistle 侧）：0；观察者自报 polls：0；未归因差额：0
- 发现：session stats sample cancelled by the end of the measurement window — 1 in-flight session stats call(s) were cancelled when the window closed; they are counted separately from failures（scenario.sessionStats.canceled）

### search-cache-3000 — search latency with a 3000-record cache

- 配置：Session with --req-cache-size 3000 filled with 3000 records (every 500th URL carries the pushable needle), then traffic search with a pushable URL filter and a non-pushable method filter.
- 期望：A pushable filter scans only the matching candidates; a method-only filter evaluates every record in the cache. Both report readBytes and scannedCount from the summary.
- reqCacheSize：3000
- 场景耗时：11s
- 状态：ok
- 灌数据：目标 3000 条，实际发出 3000，失败 0，后端收到 3000，正文 256 B，耗时 2s
- 背景噪声：目标 0.0/s，实际 0，错误 0，后端收到 3000
- session stats 采样：成功 2，失败 0，被场景结束取消 1；窗口 CPU 最大值 18.00%
- get-data（Whistle 侧）：325；观察者自报 polls：0；未归因差额：325
- 发现：session stats sample cancelled by the end of the measurement window — 1 in-flight session stats call(s) were cancelled when the window closed; they are counted separately from failures（scenario.sessionStats.canceled）

#### search url-pushdown

- 过滤式：`bench/seed/hot`
- 期望下推：是；实际下推：是；原因/针：`bench/seed/hot`
- 运行：5 次，成功 5，失败 0（其中超时 0）
- 延迟 p50/p95/max：1063.5 / 1552.9 / 1552.9 (n=5)
- readBytes 中位/区间：13878 / 13878–13878
- scannedCount/matched/returned 中位：6 / 6 / 6

#### search no-pushdown

- 过滤式：`m:POST`
- 期望下推：否；实际下推：否；原因/针：no-url-substring
- 运行：5 次，成功 5，失败 0（其中超时 0）
- 延迟 p50/p95/max：800.2 / 2311.5 / 2311.5 (n=5)
- readBytes 中位/区间：6133537 / 6133387–6133593
- scannedCount/matched/returned 中位：3001 / 0 / 0

### search-cache-10000 — search latency with a 10000-record cache

- 配置：Same as search-cache-3000 but with --req-cache-size 10000 and 10000 records.
- 期望：Compare against search-cache-3000: the cost of a full-cache scan at the largest supported reqCacheSize (10000 is session.MaxRequestCacheSize).
- reqCacheSize：10000
- 场景耗时：11s
- 状态：ok
- 灌数据：目标 10000 条，实际发出 10000，失败 0，后端收到 10000，正文 256 B，耗时 5s
- 背景噪声：目标 0.0/s，实际 0，错误 0，后端收到 10000
- session stats 采样：成功 2，失败 0，被场景结束取消 1；窗口 CPU 最大值 34.00%
- get-data（Whistle 侧）：1025；观察者自报 polls：0；未归因差额：1025
- 发现：session stats sample cancelled by the end of the measurement window — 1 in-flight session stats call(s) were cancelled when the window closed; they are counted separately from failures（scenario.sessionStats.canceled）

#### search url-pushdown

- 过滤式：`bench/seed/hot`
- 期望下推：是；实际下推：是；原因/针：`bench/seed/hot`
- 运行：5 次，成功 5，失败 0（其中超时 0）
- 延迟 p50/p95/max：455.2 / 489.0 / 489.0 (n=5)
- readBytes 中位/区间：41532 / 41526–41532
- scannedCount/matched/returned 中位：20 / 20 / 20

#### search no-pushdown

- 过滤式：`m:POST`
- 期望下推：否；实际下推：否；原因/针：no-url-substring
- 运行：5 次，成功 5，失败 0（其中超时 0）
- 延迟 p50/p95/max：2029.4 / 2209.4 / 2209.4 (n=5)
- readBytes 中位/区间：20441193 / 20440969–20441795
- scannedCount/matched/returned 中位：10001 / 0 / 0

### body-regex-budget — body regex near the evaluation budget

- 配置：Session filled with records whose request body is just below Whistle's 1 MiB request-body retention limit; search runs a body regex that has to scan every body, plus a substring control with the same I/O.
- 期望：Records whether FILTER_EVALUATION_TIMEOUT is reached and how much I/O the scan does; the substring control separates I/O cost from regex evaluation cost.
- reqCacheSize：600
- 场景耗时：476s
- 状态：ok
- 灌数据：目标 500 条，实际发出 500，失败 0，后端收到 500，正文 1047552 B，耗时 1s
- 背景噪声：目标 0.0/s，实际 0，错误 0，后端收到 500
- session stats 采样：成功 95，失败 0，被场景结束取消 1；窗口 CPU 最大值 73.00%
- get-data（Whistle 侧）：790；观察者自报 polls：0；未归因差额：790
- 发现：session stats sample cancelled by the end of the measurement window — 1 in-flight session stats call(s) were cancelled when the window closed; they are counted separately from failures（scenario.sessionStats.canceled）

#### search body-regex-scan

- 过滤式：`reqB:/W2XN5BODY[0-9]{8}/`
- 期望下推：否；实际下推：否；原因/针：no-url-substring
- 运行：5 次，成功 5，失败 0（其中超时 0）
- 延迟 p50/p95/max：45090.6 / 46920.9 / 46920.9 (n=5)
- readBytes 中位/区间：699462344 / 699462329–699462372
- scannedCount/matched/returned 中位：501 / 0 / 0

#### search body-substring-control

- 过滤式：`reqB:W2XN5BODY`
- 期望下推：否；实际下推：否；原因/针：no-url-substring
- 运行：5 次，成功 5，失败 0（其中超时 0）
- 延迟 p50/p95/max：50797.5 / 52651.2 / 52651.2 (n=5)
- readBytes 中位/区间：699462370 / 699462355–699462390
- scannedCount/matched/returned 中位：501 / 500 / 5

### detail-latency — detail latency for small and 1 MiB bodies

- 配置：Session with one small-bodied record and one 1 MiB-bodied record; traffic detail reads each record with the default projection (which still transfers both bodies).
- 期望：End-to-end traffic detail latency for a small body versus a 1 MiB body.
- reqCacheSize：3000
- 场景耗时：8s
- 状态：ok
- 灌数据：目标 2 条，实际发出 2，失败 0，后端收到 2，正文 —，耗时 0s
- 灌数据说明：mixed body sizes: 1024 B, 1048576 B
- 背景噪声：目标 0.0/s，实际 0，错误 0，后端收到 2
- session stats 采样：成功 2，失败 0，被场景结束取消 0；窗口 CPU 最大值 2.00%
- get-data（Whistle 侧）：24；观察者自报 polls：0；未归因差额：24

#### detail small-body

- 路径：`/bench/seed/detail/small`；正文 1024 B；trafficId：1794253849242-002
- 运行：5 次，成功 5，失败 0
- 延迟 p50/p95/max：567.1 / 1065.6 / 1065.6 (n=5)

#### detail large-body

- 路径：`/bench/seed/detail/large`；正文 1048576 B；trafficId：1794253849246-003
- 运行：5 次，成功 5，失败 0
- 延迟 p50/p95/max：990.4 / 1636.9 / 1636.9 (n=5)

### soak-wait-cycles — 30-minute wait start/deliver/SIGTERM soak

- 配置：Every 10 s a traffic wait is started, one target is delivered, then the wait is cancelled with SIGTERM, under 20 requests/s of background noise; every minute Whistle and w2x RSS/FDs plus the observer's goroutines are sampled.
- 期望：No monotonic growth in Whistle or wait RSS/FDs/goroutines across the run; every cycle exits, is reaped and removes its observer state file. Stability is reported, not gated.
- reqCacheSize：3000
- 场景耗时：1800s
- 状态：ok
- 背景噪声：目标 20.0/s，实际 36040，错误 0，后端收到 36220
- session stats 采样：成功 360，失败 0，被场景结束取消 1；窗口 CPU 最大值 12.00%
- get-data（Whistle 侧）：1196；观察者自报 polls：0；未归因差额：1196
- 发现：session stats sample cancelled by the end of the measurement window — 1 in-flight session stats call(s) were cancelled when the window closed; they are counted separately from failures（scenario.sessionStats.canceled）

#### soak

- 轮数：180（交付 180，被 SIGTERM 取消 180，自然退出 0，失败 0）
- 平稳性结论：drifting（至少一个指标变化超过 25%）

## 不变量（硬门槛）

| 不变量 | 状态 | 证据 |
| --- | --- | --- |
| no-get-data-without-waits | pass | Whistle-side get-data counter delta is 0 over the background-only window |
| no-residual-process-or-temp-file | pass | session kill deleted the owned resources; every recorded birth identity is gone and no benchmark artifact remains |
| no-residual-process-or-temp-file | pass | session kill deleted the owned resources; every recorded birth identity is gone and no benchmark artifact remains |
| no-residual-process-or-temp-file | pass | session kill deleted the owned resources; every recorded birth identity is gone and no benchmark artifact remains |
| no-residual-process-or-temp-file | pass | session kill deleted the owned resources; every recorded birth identity is gone and no benchmark artifact remains |
| no-residual-process-or-temp-file | pass | session kill deleted the owned resources; every recorded birth identity is gone and no benchmark artifact remains |
| wait-exits-and-state-file-removed | pass | every wait exited, was reaped, and removed its observer state file |
| no-residual-process-or-temp-file | pass | session kill deleted the owned resources; every recorded birth identity is gone and no benchmark artifact remains |
| observer-resources-return-to-baseline | not-run | verified in-process by go test ./internal/traffic/wait -run TestObservationReleasesGoroutinesAndFDs (runs in make check, no real Whistle) |

## 发现

- **session stats sample cancelled by the end of the measurement window**：1 in-flight session stats call(s) were cancelled when the window closed; they are counted separately from failures（scenario.sessionStats.canceled）
- **session stats sample cancelled by the end of the measurement window**：1 in-flight session stats call(s) were cancelled when the window closed; they are counted separately from failures（scenario.sessionStats.canceled）
- **session stats sample cancelled by the end of the measurement window**：1 in-flight session stats call(s) were cancelled when the window closed; they are counted separately from failures（scenario.sessionStats.canceled）
- **session stats sample cancelled by the end of the measurement window**：1 in-flight session stats call(s) were cancelled when the window closed; they are counted separately from failures（scenario.sessionStats.canceled）
- **session stats sample cancelled by the end of the measurement window**：1 in-flight session stats call(s) were cancelled when the window closed; they are counted separately from failures（scenario.sessionStats.canceled）

## 限制

- Single host, single Whistle 2.10.9 instance per scenario; results are not a cross-machine or SLA claim.
- HTTP-only fixture traffic through the Session proxy; no HTTPS MITM, SSE, WebSocket or gzip bodies.
- search latency includes CLI process startup and JSON rendering; it is not a proxy-only latency.
- Whistle 2.10.9 keeps request bodies only up to 1 MiB by default (larger bodies are dropped as body:false); the body-regex scenario seeds bodies just below that retention limit, so it measures regex cost on retained bodies, not the 3 MiB per-field match limit.
- Whistle keeps records in its reqCacheSize; the seeded record count is the intended cache content, not a guaranteed one. The report prints how many records the backend actually received.
- The harness copies and instruments a Whistle package to count get-data requests; the counter adds a small periodic file write per Whistle process.
- Session startup, session kill and process-table sampling themselves are outside the measured windows.
- Each scenario uses a fresh Session; cache and GC state are not carried across scenarios.
- FD sampling uses lsof on darwin and /proc/<pid>/fd on linux; entries are null when the platform source is unavailable, never 0.
- Soak stability thresholds only describe trends; they are not pass/fail gates (ADR 0019 R34, ADR 0020 R43).
- The repository sandbox cannot execute /bin/ps or start a real Whistle, so a template/pending report is not a measurement.
- Comparison with checkpoint 4 uses a previous run's numbers on the same host class, not a simultaneous run; load average and GC state differ.
- When a run fails or -keep is set, the temporary root is preserved and its path is recorded in the JSON report.

## 协调者解读（2026-11-10 完整运行）

这一节由协调者手写，重新生成报告时会被覆盖，需要重新补上。

- 本次运行时宿主机 load average 在 15 到 28 之间（另有两个实现任务在跑 `make check`），延迟数值偏高。同日早些时候在 search 预算修正前跑过一次完整版（未入库），可以当作另一组参照：search 3000 条不下推 p50 约 0.48 s、10000 条约 1.78 s，detail 1 MiB p50 约 0.43 s。两次差异主要来自负载，下面的结论两组数都成立。
- 不变量全部通过：没有 wait 时 Whistle 侧 get-data 计数为 0；每个 wait 都退出并删除了状态文件；每个场景 `session kill` 后没有残留进程和临时文件。
- 一个 wait 自身的 Whistle CPU 份额：两次运行分别是 2.30 和 2.52 个百分点（检查点 4 url-pushdown 的 5.2% 减去本次只有背景流量的 2.7%–2.9%）。检查点 4 的 5.2% 里大约一半是 20 请求/s 背景流量本身。
- ADR 0016 R19（默认缓存 3000 条）的参考数据：不能下推的 search 在 3000 条缓存下读约 6.1 MB、p50 0.5–0.8 s；10000 条缓存下读约 20.4 MB、p50 1.8–2.0 s。能下推 URL 时两档都在 1 s 左右或更低，读取量只有几十 KB。是否调整默认值仍等用户真机测试后决定。
- body 正则：缓存里放 500 条约 1 MiB 的请求正文（Whistle 默认只保留 1 MiB 以内的正文，更大的记为 `body:false`），一次 search 要读回约 700 MB，正则扫描与子串对照都要 45–51 s，过滤式本身的正则求值不是瓶颈；真正的开销见下一节。5 s 求值预算改为累计求值耗时后（692fbbf）不再触发 `FILTER_EVALUATION_TIMEOUT`；修正前按墙钟计时，读取时间也算进预算，这个场景每次都超时。
- detail：1 KiB 正文 p50 0.03–0.57 s，1 MiB 正文 0.43–0.99 s，主要是进程启动、准入探测和负载。
- soak：180 轮（启动 wait、交付 1 个目标、SIGTERM）全部按预期结束，没有失败。w2x wait 进程的 RSS、FD、goroutine 数始终平稳，Whistle 的 FD 数也平稳。Whistle RSS 在 140–250 MB 之间随 GC 锯齿波动，判定器报的「drift +30%」主要是首段包含启动预热（第一个采样 126 MB）。后 15 分钟锯齿峰值每分钟涨约 0.5 MB，两次运行一致。soak 期间一直有 20 请求/s 的背景流量（30 分钟共 36040 条），缓存约 2.5 分钟就满了，之后靠 Whistle 的 2 分钟老化保持稳态，所以这部分增长不能用缓存变大解释。它发生在 Whistle 进程里，w2x 一侧平稳；30 分钟、约 15 MB 的量级不影响检查点 5，是否是 Whistle 自身的缓慢增长要更长的 soak 才能判断。
- `session stats` 采样：每个场景最多 1 次在途采样在测量窗口结束时被 harness 取消，已单独计数，没有失败。

## 协调者补充：大正文 search 的开销拆解与优化（2026-11-11）

这一节同样由协调者手写。场景是缓存里有 500 条约 1 MiB 文本正文，过滤式只能在 w2x 侧求值。

先在隔离 Session 上把耗时拆开（宿主负载 12–20，数值偏高）：

| 做法 | 耗时 |
| --- | --- |
| 直接按 23 条一页翻完 get-data，带 `Accept-Encoding: gzip` | 14.7 s，其中 12.5 s 在等 Whistle 出首字节 |
| 同上，不带 gzip | 1.9 s |
| 当时 main 上的 `w2x traffic search`（子串或正则都一样） | 56–60 s |

`sample` 显示 w2x 的时间花在三处：

- 等 Whistle 压缩。Go 的 HTTP 客户端默认请求 gzip，Whistle 的 get-data 对超过 512 字节的响应整页 gzip，压缩在它唯一的事件循环里做。
- `isCanonicalBase64` 用正则检查每条约 1.4 MB 的 base64，Go regexp 在这种输入上走 NFA，是 w2x 进程里最大的 CPU 热点。
- get-data 严格 JSON 解析：每一层对象都用 `Token` 加 `json.RawMessage` 解出下一层，大字符串在文档、data、记录表、记录、请求侧、正文这几层各被扫描和复制一次。

已合入的改动和 benchmark `body-regex-budget` 的 p50：

| 版本 | 正则 | 子串对照 |
| --- | ---: | ---: |
| 2026-11-10 完整运行 | 45.1 s | 50.8 s |
| 发现页按上一页字节数估算页大小（3be05c2） | 36.9 s | 36.4 s |
| 再加上 get-data 不请求 gzip、base64 改逐字节检查（a06c63c） | 15.3 s | 15.5 s |
| 再加上 get-data 响应单遍解析（79d29d1，负载 28–40） | 5.5 s | 5.8 s |

同一版本上回归了 search-cache-3000、search-cache-10000 和 detail-latency：不下推的 search 在 3000 条和 10000 条缓存下 p50 分别是 0.79 s 和 2.0 s，与 2026-11-10 持平；URL 下推和 detail 没有变慢。

79d29d1 把 get-data 严格解析器改成一个 `json.Decoder` 从头读到尾、一次建出保留成员顺序的值树，各层不再把子值拷成 `json.RawMessage` 重扫；判定语义和错误 path 不变。同一次运行里不下推的 search 在 10000 条缓存下 p50 是 0.97 s。

detail 和小正文 search 的变化落在负载噪声里。为排除负载影响，在负载 22–25 下把 814f0d4 和 79d29d1 交替各跑两轮 detail-latency 与 search-cache-3000：

| 用例 | 814f0d4 p50（两轮） | 79d29d1 p50（两轮） |
| --- | --- | --- |
| detail small-body | 60.0 / 42.2 ms | 95.3 / 45.2 ms |
| detail large-body | 99.7 / 77.5 ms | 97.0 / 61.1 ms |
| search-cache-3000 url-pushdown | 509.1 / 52.0 ms | 53.2 / 49.0 ms |
| search-cache-3000 no-pushdown | 847.5 / 656.6 ms | 345.3 / 358.0 ms |

其中 79d29d1 第一轮的 Session 收尾 `session kill` 返回 `SESSION_KILL_INCOMPLETE`（`RECEIPT_RESOURCES_DELETED_MIRROR_FAILED`），harness 按硬门槛判失败；对同一个 UUID 重试 kill 后恢复完成。失败出在 Session 状态收尾，不经过 get-data 解析；具体原因还没查。

