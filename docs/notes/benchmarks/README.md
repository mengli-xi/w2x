# 性能 harness 索引

> 本目录记录开发过程中的实验与验收结果，仅供追溯，不替代当前版本验证。

- 检查点 4（`traffic wait` 性能）：[checkpoint4.md](checkpoint4.md) 与 `checkpoint4-<日期>.json`；入口
  `scripts/benchmark/checkpoint4`。
- 检查点 5（背景流量对照、search/detail 延迟、body 正则预算、soak）：[checkpoint5.md](checkpoint5.md)；
  入口 `scripts/benchmark/checkpoint5`，细节见下文的检查点 5 小节。
- 采集正确性 harness（检查点 5 / WP9，**硬门槛**）：[correctness.md](correctness.md) 与
  `correctness-<日期>.json`；入口 `scripts/benchmark/correctness`，细节见下文。它与性能 harness 不同：
  任何对账不一致都让 harness 失败。

# 采集正确性 harness

`correctness.md` 是采集正确性 harness 的报告（怎么跑、覆盖矩阵、对账口径、预期差异表、结果），
原始数据由 harness 写成同目录的 `correctness-<日期>.json`；`correctness-pending.json` 是 `-plan`
生成的骨架，不含测量值。入口是 `scripts/benchmark/correctness`（需要 `-tags benchmark`），账本、
fixture、比较器、预期差异判定与报告 schema 在 `internal/benchmarks/checkpoint4` 的 `correctness_*`
文件里，离线单测进入 `make check`。

它复用检查点 4/5 的隔离 HOME/`WHISTLE_PATH`、真实 `session new`/`session kill`、进程身份与残留检查，
在本地 fixture 上维护真值账本（方法、URL、请求/响应头、正文 sha256 与长度、状态码、应答形状），
经 Session 代理发大量请求后用 `traffic search`/`detail`/`wait`/`replay` 逐条对账：

1. `search-fidelity`：`--req-cache-size 10000`，1/8/32 三种并发各发数百条；每条用唯一 URL 子串
   search 必须恰好 1 条，再用 detail 全量投影比较方法、URL、状态码、头、正文 sha256/长度、state 与
   completeness。
2. `cache-cleanup`：`--req-cache-size 600` 发 2000 条，在 Whistle 的强制截断 tick（`len>=3N` 时删到
   `2N`）之后、按 `endTime` 老化的 2 分钟窗口打开之前完成一次测量：按 100 条一桶取回桶内**全部条目**，
   核对桶计数之和 = 桶条目数 = 整批 `matchedCount`（不漏不重、summary/coverage 不夸大）、保留量落在
   `2N..total-reqCacheSize`、最新一个桶完整，也就是“被清掉的是最旧的一端”。按 `endTime` 老化会产生
   任意位置的缺口（甚至先删最新一条），所以不要求严格连续后缀；错位保留的记录会把 trafficId、state、
   startedAt/endedAt 写进报告，用来区分 harness 期望问题与产品问题。窗口时间写进检查说明。
3. `wait-accuracy`：50 请求/s 背景噪声下并行 3 个不同过滤式/`--count` 的 wait；ready 之前放同前缀请求，
   ready 之后发目标，核对每个目标恰好交付一次、内容与账本一致、噪声与 pre-ready 请求不被误匹配。
4. `detail-replay`：每种形态抽样 detail 全量投影；可重放请求核对 fixture 第二次到达的方法/路径/头/正文，
   不可重放请求（gzip 请求体、超限正文、GET 带正文）必须被拒绝且 fixture 没有新到达。

```bash
# 完整运行（宿主机）
make build
go run -tags benchmark ./scripts/benchmark/correctness \
  -binary ./bin/w2x -whistle-package "$(npm root -g)/whistle" \
  -out docs/notes/benchmarks/correctness-$(date +%F).json \
  -md  docs/notes/benchmarks/correctness.md

# 冒烟（只验证 harness 自身；清理场景仍需跨过 Whistle 的 1800 条强制截断门槛）
go run -tags benchmark ./scripts/benchmark/correctness -smoke \
  -binary ./bin/w2x -whistle-package "$(npm root -g)/whistle" \
  -out /tmp/correctness-smoke.json -md /tmp/correctness-smoke.md
```

规模可用 `-records`、`-concurrency`、`-cleanup-records`、`-noise-rate`、`-wait-timeout` 或
`W2X_BENCH_CORR_*` 环境变量缩放。沙箱里只能生成骨架与跑离线单测（`make check` 不启动 Whistle，
也不绑定端口）。

# 检查点 4 `traffic wait` 性能 harness

检查点 4 的 `traffic wait` 性能测量与硬门槛在 [checkpoint4.md](checkpoint4.md)（运行方式、口径、结果表与限制），
原始聚合数据由 harness 写成同目录的 `checkpoint4-<日期>.json`，首次宿主机完整运行是
`checkpoint4-2026-11-07.json`。`checkpoint4-pending.json` 是 `-plan` 生成的骨架，不含测量值。

harness 入口是 `scripts/benchmark/checkpoint4`（需要 `-tags benchmark`），核心判定与报告 schema 在
`internal/benchmarks/checkpoint4`（`make check` 只跑后者的离线单测，既不启动 Whistle，也不编译基准编排）。它用真实
`session new` 建隔离 Session，用真实 `w2x traffic wait` 进程、`session stats` 与本机 HTTP fixture
测量六个场景；数值只出报告，不设门槛，硬门槛只卡不变量（ADR 0019 R34）。

# 检查点 5 性能 harness

检查点 5 的 harness 复用检查点 4 的隔离环境、Whistle 副本插桩、进程表/`session stats` 采样、Session
生命周期与 kill 收尾，并在同一包里以 `checkpoint5_*` 文件扩展；入口是独立的
`scripts/benchmark/checkpoint5`，报告写到 `checkpoint5-<日期>.json` 与 `checkpoint5.md`。场景包括：

1. `background-only`：只有 20 请求/s 背景流量、没有 wait，与检查点 4 `url-pushdown` 同口径，
   用于拆出 wait 自身占的 Whistle CPU（`-checkpoint4 <报告>` 才会生成对照数值）。
2. `search-cache-3000` / `search-cache-10000`：缓存灌到 3000 / 10000 条后，各测可下推与不可下推两种
   过滤式的 `traffic search` 端到端耗时（p50/p95/max）、`readBytes`、`scannedCount`。
3. `body-regex-budget`：正文接近单字段 3 MiB 上限、多条记录下跑 body 正则，记录是否触发
   `FILTER_EVALUATION_TIMEOUT`；另有一条子串对照分离 I/O 与正则求值成本。
4. `detail-latency`：小正文与 1 MiB 级正文的 `traffic detail` 耗时。
5. `soak-wait-cycles`：30 分钟内每 10s 启动 wait → 交付 → SIGTERM 取消，每分钟采样 Whistle/wait 的
   RSS、FD 与观察者 goroutine，并给出平稳性判定口径（只报告、不设门槛）。

```bash
# 完整运行
make build
go run -tags benchmark ./scripts/benchmark/checkpoint5 \
  -binary ./bin/w2x -whistle-package "$(npm root -g)/whistle" \
  -checkpoint4 docs/notes/benchmarks/checkpoint4-2026-11-07.json \
  -out docs/notes/benchmarks/checkpoint5-$(date +%F).json \
  -md  docs/notes/benchmarks/checkpoint5.md

# 冒烟（只验证 harness，不出性能结论）
go run -tags benchmark ./scripts/benchmark/checkpoint5 -smoke \
  -binary ./bin/w2x -whistle-package "$(npm root -g)/whistle" \
  -out /tmp/checkpoint5-smoke.json -md /tmp/checkpoint5-smoke.md
```

`checkpoint5-pending.json` 是 `-plan` 生成的骨架，不含测量值；沙箱里只能生成骨架与跑离线单测
（`make check`）。数值由宿主机运行产生，报告中的判定口径与限制见 `checkpoint5.md`。

下面的内容是第一组缓存对账成本实验，与检查点 4/5 的 harness 相互独立。

# 缓存对账成本实验

状态：已完成两种负载初测及大负载独立复验，见 [结果与限制](RESULTS.md)。原始聚合 JSON 保留在本目录；不是已批准的 Go 产品实现。

## 问题

用户选择先测主动对账的具体开销，只有开销较大时才考虑退回顺带统计。实验不能预先把“主动对账”都等同于重新传输全部正文，也不能自行决定何种开销算大。

## 对照设计

在隔离的 Whistle 中预置合成、已完成的 HTTP 请求，保持前台详情查询负载一致，比较：

1. 只做按需读取，无后台核对。
2. 低频轻量核对已知 ID，省略已经完整读取过的正文。
3. 较高频轻量核对已知 ID。
4. 重复读取完整正文的扫描，作为较重对照。
5. 末尾再次测按需读取，观察宿主负载、缓存预热和 GC 对结果的影响。

使用至少两种缓存规模/正文大小组合。每轮扫描必须完整计时，不重叠执行；记录完成轮数与超期情况，不能把未完成扫描当成低开销。

## 指标与口径

- Whistle 与 Go 实验客户端分别统计 CPU；以累计 CPU 时间差除以实际测量时间计算，单核满载记作 100%。
- 进程 RSS 与 Go heap 的采样最大值须标注为采样值，不冒充连续监测得到的精确峰值。
- 前台单请求详情读取的 p50/p95/max 延迟；它不是最终 Go CLI 的端到端延迟。
- 后台核对耗时、完成轮数、实际读取的 JSON 字节数，注明压缩口径。
- 查询错误、缺失条目和每个实验的清理结果。

不能只比较客户端 CPU：重复 JSON 序列化和传输也会给 Whistle 增加负担。

## 上游协议依据

已核查官方安装包 Whistle `2.10.9`：

- `biz/webui/cgi-bin/get-data.js` 解析 `ids` 和 `status` 列表。
- `lib/util/data-server.js` 的 `getList`、`setBody`、`removeBase64` 支持按已读正文长度省略旧内容。
- 轻量核对只使用已经完整读取过的 ID 与真实观察到的 base64 长度，不伪造超大偏移来隐藏正文。

主会话用该源码做了无网络 VM 验证：一个 8KiB 合成响应，在已经完整读取后，轻量响应保留 ID、endTime 和 res.size，但不带 res.base64。这只是协议验证，不是实际 HTTP 性能结论。

## 安全与实验边界

- 不接触用户 Session、设备、规则和真实业务流量。
- 正式实验使用独立 HOME、Whistle storage 和 workspace，直接启动本脚本拥有的 Whistle 子进程，不启动旧 w2x Collector，避免第二套缓存/轮询污染测量。
- 仅向本机测试 HTTP 服务发请求；通过父进程独占 stdin 请求子进程退出并 Wait 确认，不按来源不明的 PID 发信号。早期 CLI 试跑及其清理情况另见结果说明。
- 不逐条写流量文件；结果只保存合成场景配置及聚合指标，不包含正文、headers、tokens 或完整状态。
- 已知 ID 核对不是全局缺口检测：无法据此证明从未观察到的请求没有被淘汰，也不是正文逐字节一致性校验。
- 静态、已完成的 HTTP 缓存负载不代表长连接、实时大流量、HTTPS 或所有机器上的表现。
