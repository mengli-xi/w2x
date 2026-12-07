# 检查点 4 `traffic wait` 性能报告

> 本文是开发过程记录，仅供追溯，不替代当前版本验证。

> 发布说明：原始机器路径与进程身份已脱敏为占位或合成标识；测量数值、原始清理结论及限制不变。

- 状态：完整运行（full）
- 运行区间：2026-11-06T22:04:11.276Z 至 2026-11-06T22:12:33.500Z
- 原始聚合数据：同目录的 `checkpoint4-<日期>.json`
- 结论边界：数值只出报告，不设门槛（ADR 0019 R34）；硬门槛只卡不变量。

## 怎么跑

```bash
# 宿主机完整运行（每个场景按定义时长；cache-eviction 默认 120s）
make build
go run -tags benchmark ./scripts/benchmark/checkpoint4 \
  -binary ./bin/w2x \
  -whistle-package "$(npm root -g)/whistle" \
  -out docs/notes/benchmarks/checkpoint4-$(date +%F).json \
  -md  docs/notes/benchmarks/checkpoint4.md

# 冒烟（一条命令，8s/场景；只验证 harness 自身，不出性能结论）
go run -tags benchmark ./scripts/benchmark/checkpoint4 -smoke \
  -binary ./bin/w2x -whistle-package "$(npm root -g)/whistle" \
  -out /tmp/checkpoint4-smoke.json -md /tmp/checkpoint4-smoke.md

# 只输出场景骨架（不启动进程；用于审查报告形状）
go run -tags benchmark ./scripts/benchmark/checkpoint4 -plan \
  -out docs/notes/benchmarks/checkpoint4-pending.json \
  -md  docs/notes/benchmarks/checkpoint4.md
```

也可以只跑部分场景：`-scenarios idle-baseline,url-pushdown`，或环境变量
`W2X_BENCH_SCENARIOS` / `W2X_BENCH_DURATION=10s` / `W2X_BENCH_SMOKE=1`。

## 宿主机前置

- 已构建的 `bin/w2x`（`make build`），以及能解析到 Node 的 `PATH`（或 `-node`）。
- 一个本机 Whistle 2.10.9 包目录（例如 `npm root -g` 下的 `whistle`）；harness 会把它复制到临时目录并插桩，不修改原目录。
- `/bin/ps` 可执行。宿主机的负载、GC 与后台进程会影响数值，报告会记录 load average。
- 不需要也不应该使用用户自己的 w2x Session：harness 只用临时 HOME/WHISTLE_PATH。

## 实现位置

- 指标、报告 schema、场景展开与不变量判定在 `internal/benchmarks/checkpoint4`，它们的单测进入 `make check`。
- 真实进程编排（`session new`/`traffic wait`/`session stats`/`ps`/本机 fixture）在同包的 Unix 文件里（`//go:build benchmark`），只由 `scripts/benchmark/checkpoint4` 入口调用；`make check` 既不编译也不执行这些编排文件。
- 选这个分层而不是 `//go:build benchmark` 测试：纯判定能在离线单测里覆盖边界，而基准本身需要真实 Whistle 与进程表，不应混进默认测试套件。

## 口径

- Whistle CPU% = 主进程累计 CPU 时间差 / 首末两次 `ps` 采样之间的实际时长，单核满载 100%（与 `benchmarks/RESULTS.md`、get-data 契约 §15.7 的 C7 同口径）。
- Whistle RSS 是 `ps` 采样最大值，不是连续监测的峰值；wait 进程 RSS 同理。
- `session stats` 每个场景每 5000ms 采一次，提供 Whistle CPU 窗口值与观察者计数；它不触达 Whistle 控制面。
- get-data 请求数来自**插桩的 Whistle 副本**：在 `biz/webui/cgi-bin/get-data.js` 外包一层内存计数器，按 PID 每 250ms 原子写 `getdata-<pid>.json`；Whistle npm 主入口 `index.js` 在启动时 require 该模块，因此空闲场景也能读到 0。该计数只用于本 harness，不是产品行为。
- 目标延迟 = 目标请求发出（`http.Client.Do` 之前）到 wait 输出该 traffic item 的时间；通过 URL 里的一次性 token 关联，p50/p95 用 nearest-rank。
- 背景噪声是经 Session 代理发往本机 fixture 的请求；不访问外网。
- 机器负载（load average）在场景内每 5s 采样一次，起止值与最大值见 JSON。

## 环境

| 项 | 值 |
| --- | --- |
| platform | darwin/arm64 |
| Go | go1.26.4 |
| Node | v24.18.0 |
| Whistle | 2.10.9 |
| w2x | 2c0a0a8 |
| 时长/场景 | 按场景定义（见结果表/场景详情） |
| 噪声（最大速率） | 50.0/s |
| 场景筛选 | — |
| load average（起） | 12.53 / 13.78 / 15.27 |
| load average（止） | 12.52 / 12.66 / 14.11 |

## 结果

| 场景 | wait | Whistle CPU% | Whistle RSS max | wait CPU% | wait RSS max | polls | 读字节 | get-data | p50/p95/max (ms) | 状态 |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- | --- |
| idle-baseline | — | 0.13% | 115982336 B | — | — | — | — | 0 | — | ok |
| url-pushdown | url | 5.21% | 179421184 B | 0.49% | 25853952 B | 163 | 665004 | 192 | 55.7 / 506.2 / 506.2 (n=6) | ok |
| no-pushdown | method | 5.14% | 164872192 B | 1.18% | 26116096 B | 163 | 2390463 | 189 | 235.9 / 496.2 / 496.2 (n=6) | ok |
| parallel-3 | alpha | 5.54% | 192315392 B | 0.39% | 24657920 B | 111 | 319997 | 460 | 319.9 / 395.7 / 395.7 (n=3) | ok |
| parallel-3 | beta | 5.54% | 192315392 B | 0.34% | 24231936 B | 111 | 318235 | 460 | 296.6 / 421.0 / 421.0 (n=3) | ok |
| parallel-3 | gamma | 5.54% | 192315392 B | 0.38% | 24772608 B | 111 | 320001 | 460 | 379.4 / 427.8 / 427.8 (n=3) | ok |
| body-filter | body | 3.64% | 172064768 B | 5.98% | 27656192 B | 156 | 26053890 | 183 | 321.9 / 687.9 / 687.9 (n=6) | ok |
| cache-eviction | eviction | 9.33% | 243613696 B | 1.65% | 27131904 B | 218 | 10871554 | 238 | — | ok |
| cache-eviction | sigterm-probe | 9.33% | 243613696 B | — | — | — | — | 238 | — | ok |

### 与 C7 基线对比

C7（get-data 契约 §15.7）的基线是**一个空闲观察者每 500ms 轮询**：Whistle 主进程 CPU 增量约
**0.38%–0.45% 单核**，每次响应约 1.8KB。它不是空闲 Whistle 的绝对成本，也不含背景流量；
因此下表的 idle-baseline 只用于给出本机同次运行的空闲底，比较 wait 场景时要先减去它。

| 场景 | Whistle CPU%（单核） | 与 C7 基线的关系 |
| --- | ---: | --- |
| idle-baseline | 0.13% | 本机空闲底，不含观察者 |
| url-pushdown | 5.21% | +5.08 个百分点（相对 idle-baseline）；含 20 请求/s 背景流量，不能与纯空闲 C7 直接相减 |

## 场景详情

### idle-baseline — idle baseline

- 配置：Session running, no traffic wait and no background traffic.
- 期望：Whistle idle cost with no observers; the Whistle-side get-data counter must not increase.
- reqCacheSize：3000
- 测量窗口：62s
- load average（起/止）：11.78 / 13.56 / 15.17 / 12.63 / 13.44 / 15.02
- 状态：ok
- 噪声：目标 0.0/s，实际 0，错误 0，后端收到 0
- get-data（Whistle 侧）：0；观察者自报 polls：0；未归因差额：0
- Session 创建/健康握手发生在测量窗口之前，不计入上面的 Whistle 侧 delta。
- coverage：—；R31=unknown
- R31 依据：no wait in this scenario
- 发现：session stats sampling failures — 1 of 13 session stats calls failed; sessionStats aggregates only successful samples（scenario.sessionStats.failures）

### url-pushdown — single wait with URL pushdown

- 配置：One traffic wait filtered by a URL substring (pushable), with 20 unrelated requests/s.
- 期望：Discovery only reads matching records; wait delivers each target and exits naturally.
- reqCacheSize：3000
- 测量窗口：55s
- load average（起/止）：15.71 / 14.09 / 15.20 / 18.00 / 14.87 / 15.43
- 状态：ok
- 噪声：目标 20.0/s，实际 1093，错误 0，后端收到 1099
- get-data（Whistle 侧）：192；观察者自报 polls：163；未归因差额：29
- Session 创建/健康握手发生在测量窗口之前，不计入上面的 Whistle 侧 delta。
- coverage：no-eviction-ledger；R31=not-applicable
- R31 依据：R31 anchor eviction is only evaluated in the cache-eviction scenario

#### wait url

- 过滤式：`bench/target/url-pushdown`
- PID：83369；ready：是；退出码：0；SIGTERM：否
- items：6/6；summary：matched=true reason=matched 6/6 waited=51924ms pendingCandidates=0 pushedDown=true
- 延迟 p50/p95/max：55.7 / 506.2 / 506.2 (n=6)
- 观察者计数：polls=163, bytes=665004, decode=0ms, eval=0ms
- 状态文件已删除：是

### no-pushdown — single wait without pushdown

- 配置：One traffic wait filtered by method (m:POST, not pushable), with 20 unrelated requests/s.
- 期望：Every discovery page is scanned in full; wait still delivers each target exactly once.
- reqCacheSize：3000
- 测量窗口：55s
- load average（起/止）：15.74 / 14.56 / 15.30 / 12.83 / 13.86 / 14.99
- 状态：ok
- 噪声：目标 20.0/s，实际 1082，错误 0，后端收到 1088
- get-data（Whistle 侧）：189；观察者自报 polls：163；未归因差额：26
- Session 创建/健康握手发生在测量窗口之前，不计入上面的 Whistle 侧 delta。
- coverage：no-eviction-ledger；R31=not-applicable
- R31 依据：R31 anchor eviction is only evaluated in the cache-eviction scenario
- 发现：session stats sampling failures — 1 of 11 session stats calls failed; sessionStats aggregates only successful samples（scenario.sessionStats.failures）

#### wait method

- 过滤式：`m:POST`
- PID：87904；ready：是；退出码：0；SIGTERM：否
- items：6/6；summary：matched=true reason=matched 6/6 waited=51724ms pendingCandidates=0 pushedDown=false
- 延迟 p50/p95/max：235.9 / 496.2 / 496.2 (n=6)
- 观察者计数：polls=163, bytes=2390463, decode=10ms, eval=2ms
- 状态文件已删除：是

### parallel-3 — three waits in parallel

- 配置：Three concurrent traffic waits with different URL filters under the same noise.
- 期望：Observers do not block each other; each target is delivered by its own waiter.
- reqCacheSize：3000
- 测量窗口：49s
- load average（起/止）：14.20 / 14.10 / 15.04 / 14.04 / 14.10 / 15.00
- 状态：ok
- 噪声：目标 20.0/s，实际 960，错误 0，后端收到 969
- get-data（Whistle 侧）：460；观察者自报 polls：333；未归因差额：127
- Session 创建/健康握手发生在测量窗口之前，不计入上面的 Whistle 侧 delta。
- coverage：no-eviction-ledger；R31=not-applicable
- R31 依据：R31 anchor eviction is only evaluated in the cache-eviction scenario

#### wait alpha

- 过滤式：`bench/target/parallel/alpha`
- PID：92526；ready：是；退出码：0；SIGTERM：否
- items：3/3；summary：matched=true reason=matched 3/3 waited=45320ms pendingCandidates=0 pushedDown=true
- 延迟 p50/p95/max：319.9 / 395.7 / 395.7 (n=3)
- 观察者计数：polls=111, bytes=319997, decode=0ms, eval=0ms
- 状态文件已删除：是

#### wait beta

- 过滤式：`bench/target/parallel/beta`
- PID：92540；ready：是；退出码：0；SIGTERM：否
- items：3/3；summary：matched=true reason=matched 3/3 waited=45421ms pendingCandidates=0 pushedDown=true
- 延迟 p50/p95/max：296.6 / 421.0 / 421.0 (n=3)
- 观察者计数：polls=111, bytes=318235, decode=0ms, eval=0ms
- 状态文件已删除：是

#### wait gamma

- 过滤式：`bench/target/parallel/gamma`
- PID：92555；ready：是；退出码：0；SIGTERM：否
- items：3/3；summary：matched=true reason=matched 3/3 waited=45379ms pendingCandidates=0 pushedDown=true
- 延迟 p50/p95/max：379.4 / 427.8 / 427.8 (n=3)
- 观察者计数：polls=111, bytes=320001, decode=0ms, eval=0ms
- 状态文件已删除：是

### body-filter — body filter under large JSON noise

- 配置：One traffic wait with a body filter (b:), noise carries tens-of-KB JSON request bodies.
- 期望：Body conditions force full-record reads; targets are matched only when the marker is present.
- reqCacheSize：3000
- 测量窗口：54s
- load average（起/止）：12.33 / 13.71 / 14.84 / 11.22 / 13.18 / 14.58
- 状态：ok
- 噪声：目标 10.0/s，实际 535，错误 1，后端收到 542，正文 40960B
- get-data（Whistle 侧）：183；观察者自报 polls：156；未归因差额：27
- Session 创建/健康握手发生在测量窗口之前，不计入上面的 Whistle 侧 delta。
- coverage：no-eviction-ledger；R31=not-applicable
- R31 依据：R31 anchor eviction is only evaluated in the cache-eviction scenario
- 发现：background traffic errors — 1 background requests failed; latency/CPU numbers cover a lighter load than configured（scenario.Noise.Errors）

#### wait body

- 过滤式：`b:W2XBNEEDLE`
- PID：96290；ready：是；退出码：0；SIGTERM：否
- items：6/6；summary：matched=true reason=matched 6/6 waited=51691ms pendingCandidates=0 pushedDown=false
- 延迟 p50/p95/max：321.9 / 687.9 / 687.9 (n=6)
- 观察者计数：polls=156, bytes=26053890, decode=1276ms, eval=37ms
- 状态文件已删除：是

### cache-eviction — anchor eviction with reqCacheSize=600

- 配置：Session with --req-cache-size 600 under 50 requests/s; no matching target, the wait runs to its timeout. After the window, a second wait is cancelled with SIGTERM to cover the cancellation cleanup path.
- 期望：Whistle evicts the starting anchor; the wait records anchor-evicted-reanchored (R31) or fails with OBSERVATION_BOUNDARY_LOST. Both outcomes are recorded, not judged as success/failure. The SIGTERM probe must exit with CLI_COMMAND_CANCELLED and remove its state file.
- reqCacheSize：600
- 测量窗口：122s
- load average（起/止）：10.26 / 12.83 / 14.42 / 11.87 / 12.53 / 14.09
- 状态：ok
- 噪声：目标 50.0/s，实际 6105，错误 0，后端收到 6105
- get-data（Whistle 侧）：238；观察者自报 polls：218；未归因差额：20
- Session 创建/健康握手发生在测量窗口之前，不计入上面的 Whistle 侧 delta。
- coverage：no-eviction-ledger；R31=none
- R31 依据：anchor eviction was not reached in this window (smoke or too little traffic)
- 发现：session stats sampling failures — 1 of 25 session stats calls failed; sessionStats aggregates only successful samples（scenario.sessionStats.failures）

#### wait eviction

- 过滤式：`m:DELETE`
- PID：99976；ready：是；退出码：0；SIGTERM：否
- items：0/1；summary：matched=false reason=timeout 0/1 waited=120002ms pendingCandidates=0 pushedDown=false
- 延迟 p50/p95/max：—
- 观察者计数：polls=218, bytes=10871554, decode=41ms, eval=7ms
- 状态文件已删除：是

#### wait sigterm-probe

- 过滤式：`m:DELETE`
- PID：6924；ready：是；退出码：1；SIGTERM：是
- items：0/1；summary：—（没有 summary）
- 失败 end：CLI_COMMAND_CANCELLED Command was cancelled
- 延迟 p50/p95/max：—
- 观察者计数：polls=—
- 状态文件已删除：是

## 不变量（硬门槛）

| 不变量 | 状态 | 证据 |
| --- | --- | --- |
| no-get-data-without-waits | pass | Whistle-side get-data counter delta is 0 over the idle window |
| no-residual-process-or-temp-file | pass | session kill deleted the owned resources; every recorded birth identity is gone and no benchmark artifact remains |
| wait-exits-and-state-file-removed | pass | every wait exited, was reaped, and removed its observer state file |
| no-residual-process-or-temp-file | pass | session kill deleted the owned resources; every recorded birth identity is gone and no benchmark artifact remains |
| wait-exits-and-state-file-removed | pass | every wait exited, was reaped, and removed its observer state file |
| no-residual-process-or-temp-file | pass | session kill deleted the owned resources; every recorded birth identity is gone and no benchmark artifact remains |
| wait-exits-and-state-file-removed | pass | every wait exited, was reaped, and removed its observer state file |
| no-residual-process-or-temp-file | pass | session kill deleted the owned resources; every recorded birth identity is gone and no benchmark artifact remains |
| wait-exits-and-state-file-removed | pass | every wait exited, was reaped, and removed its observer state file |
| no-residual-process-or-temp-file | pass | session kill deleted the owned resources; every recorded birth identity is gone and no benchmark artifact remains |
| wait-exits-and-state-file-removed | pass | every wait exited, was reaped, and removed its observer state file |
| no-residual-process-or-temp-file | pass | session kill deleted the owned resources; every recorded birth identity is gone and no benchmark artifact remains |
| observer-resources-return-to-baseline | not-run | verified in-process by go test ./internal/traffic/wait -run TestObservationReleasesGoroutinesAndFDs (runs in make check, no real Whistle) |

## 发现

- **session stats sampling failures**：1 of 13 session stats calls failed; sessionStats aggregates only successful samples（scenario.sessionStats.failures）
- **session stats sampling failures**：1 of 11 session stats calls failed; sessionStats aggregates only successful samples（scenario.sessionStats.failures）
- **background traffic errors**：1 background requests failed; latency/CPU numbers cover a lighter load than configured（scenario.Noise.Errors）
- **session stats sampling failures**：1 of 25 session stats calls failed; sessionStats aggregates only successful samples（scenario.sessionStats.failures）

## 限制

- Single host, single Whistle 2.10.9 instance per scenario; results are not a cross-machine or SLA claim.
- HTTP-only fixture traffic through the Session proxy; no HTTPS MITM, SSE, WebSocket or gzip bodies.
- The harness copies and instruments a Whistle package to count get-data requests; the counter adds a small periodic file write per Whistle process.
- Session startup, session kill and process-table sampling themselves are outside the measured window.
- Scenario order is fixed and each scenario uses a fresh Session; cache and GC state are not carried across scenarios.
- cache-eviction needs the default 120s (or at least ~40s at 50 req/s with reqCacheSize=600) to reach Whistle cleanup; smoke mode does not prove R31.
- The repository sandbox cannot execute /bin/ps or start a real Whistle, so a template/pending report is not a measurement; checkpoint4.md only becomes evidence after a host run replaces the placeholders.
- The Whistle-side get-data counter is a benchmark-only patch in a copied installation; its file is flushed every 250ms, so the window edge has up to one flush interval of uncertainty.
- Observer poll/byte counters come from the 5s state-file writer (or summary.stats when a file was never sampled); they can lag the process by several seconds.
- Target latency includes harness pipe/JSON decoding and the wait command's own output path; it is not a product SLA or a proxy-only latency.
- When a run fails or -keep is set, the temporary root is preserved and its path is recorded in the JSON report; inspect it before deleting.

## 协调者解读（2026-11-07 首次完整运行）

这一节由协调者手写，重新生成报告时会被覆盖，需要重新补上。

- 三个不变量都通过：没有 wait 时 Whistle 侧 get-data 计数为 0；每个 wait 都退出并删除了状态文件；每个场景 `session kill` 后没有残留进程和临时文件。
- 单个 wait 加 20 请求/s 背景流量时，Whistle 约 5.2% 单核（空闲底 0.13%）。这一档没有「只有背景流量、没有 wait」的对照，5.2% 里有多少是 wait 带来的，本次数据分不出来。
- 3 个 wait 并行时 Whistle 约 5.5%，比单个 wait 只高约 0.3 个百分点；get-data 请求数随观察者数线性增长（单个约 190 次/分钟，3 个约 460 次/分钟）。
- body filter 场景里 wait 自身约 6% 单核、一分钟读了约 26 MB：不能下推的正文条件要把每条记录的正文都读回来求值，是本次成本最高的一档。
- 目标请求从发出到 wait 输出 item，p95 约 0.4–0.7 s，主要由 500 ms 的空闲轮询间隔决定。
- 每个场景都有 1 次 `session stats` 采样失败。协调者在临时 HOME 里让 wait 启动、交付、退出时连续调用 24 次 `session stats`，全部成功，判断是场景结束时 harness 取消了最后一次在途采样，不是命令缺陷；harness 目前不记录失败原因，下次改 harness 时补上。
- cache-eviction 场景没有触发 R31：背景流量持续不断，起点会跟着前移，不会老到被清理。R31 需要「缓存超过 reqCacheSize 后空闲 2 分钟以上」，这个场景的设计覆盖不到，目前只有单元测试证明。
- ADR 0016 R20（多个观察者是否需要共享发现）：按本次数据，多加两个观察者只多约 0.3 个百分点 Whistle CPU，协调者的判断是暂不需要；由用户看完报告再定。
