# 主动对账成本：初测与复验

> 本文是开发过程记录，仅供追溯，不替代当前版本验证。

> 发布说明：原始机器路径与进程身份已脱敏为占位或合成标识；测量数值、原始清理结论及限制不变。

- 本地日期：2026-11-04；原始报告使用 UTC 时间，首轮文件名因此为 2026-11-03。
- 结论：已知 ID 的低频元信息核对成本较低；反复读取并校验完整正文明显更重。用户已选择每 5s 轻量核对 Agent 已读取的请求；异常退出门槛仍待决定。
- 这是隔离实验，不是 Go 产品实现或长期稳定性验收。

## 环境与方法

macOS arm64、Go 1.26.4、Node 24.18.0、Whistle 2.10.9。每个负载启动独立 Whistle 直接子进程，使用隔离 HOME/storage/workspace，不启动 w2x Collector，不维护第二份流量正文缓存。

先通过本机 HTTP fixture 填满指定合成数据，再验证每个响应完整且仍在缓存。Whistle `reqCacheSize=10000`，测试中没有触发请求淘汰；测量结束再核对所有已知 ID。前台固定 4Hz 读取单个请求详情，后台扫描不重叠。

- 第一轮：1000 条 × 8KiB、3000 条 × 64KiB，每条件 16 秒。
- 主会话独立复验：3000 条 × 64KiB，每条件 20 秒。
- 每轮在开始和结束都测 baseline，显示宿主负载、GC 和顺序效应。
- HTTP 使用 `Accept-Encoding: identity`，字节数是响应 JSON 实体，不含 HTTP framing/TCP 开销。
- 完整读取路径包含 JSON/base64 解码及合成正文校验；其客户端 CPU 不是最终产品中任何实现都不可避免的固定开销。

## 大负载复验结果

以下来自 [20 秒独立复验](cache-reconciliation-repeat.json)。CPU 以单核 100% 计，不是整个多核机器的占用比例。

| 模式                    | Whistle CPU | Go 客户端 CPU | 前台 detail p95 | 后台单轮平均耗时 |  每轮 JSON |
| ----------------------- | ----------: | ------------: | --------------: | ---------------: | ---------: |
| baseline                |       0.70% |         1.54% |          2.08ms |                — |          — |
| 已知 ID 轻量核对，每 5s |       0.90% |         1.97% |          2.86ms |          36.91ms |   1.487MiB |
| 已知 ID 轻量核对，每 1s |       2.65% |         3.21% |          2.47ms |          34.15ms |   1.487MiB |
| 完整正文扫描，每 5s     |       8.80% |        23.22% |          4.76ms |        1339.97ms | 253.053MiB |
| baseline 重复           |       0.30% |         1.72% |          2.41ms |                — |          — |

各条件前台均完成 80 次读取；5s 模式完成 4 轮，1s 模式完成 20 轮。错误、缺失、校验失败、扫描超期和跳过起点均为 0；测量结束 3000 个已知 ID 仍齐全。

5s 轻量核对相对前后 baseline，Whistle 约增加 0.2–0.6 个百分点，Go 客户端约增加 0.25–0.43 个百分点。完整扫描每轮传输约为轻量核对的 170 倍。

第一轮大负载也得到相同方向：轻量核对每轮约 37–40ms，完整正文约 1.32s。两轮具体 p95 有波动，不能据此承诺 SLA 或把 1s 核对看成比 5s 核对更低延迟。

## 小负载

[首轮报告](cache-reconciliation-2026-11-03.json) 中，1000 条 × 8KiB：

- 5s 轻量核对单轮约 13.17ms、0.495MiB。
- 完整正文扫描单轮约 73.15ms、11.43MiB。
- 轻量核对 Go CPU 约 1.38%，baseline 为 1.25–1.38%；这个尺度的差异容易被测量噪声覆盖，不能声称“零成本”。

## 内存解读

大负载复验中，Go 客户端采样 RSS：baseline 约 54.9MiB，5s/1s 轻量核对约 55.0MiB，完整扫描约 56.5MiB；轻量条件的 heap 采样最大值约 3.3–3.4MiB，完整扫描约 26.5MiB。

Whistle 自身采样 RSS 约 686–803MiB，不能用 `3000 × 64KiB` 直接推断进程内存。RSS 包含运行时、序列化与已分配堆，且受 GC/测量顺序影响；它是采样最大值，不是连续监测的精确峰值。轻量条件 RSS 低于早期 baseline 不代表对账能节省 Whistle 内存。

所有条件都保留相同的已知 ID/长度清单，所以本实验没有单独量化这份元信息清单相对完全无索引方案的额外内存。客户端 CPU 包含相同采样器与 fixture 的进程内开销，ps 子进程 CPU 未计入。

## 能证明与不能证明的事

- 轻量核对支持检查已经读取过的请求是否仍存在，并获取部分当前元信息，无需重复传正文。
- 它不是全局缓存缺口检测，不会因此发现所有从未观察到的请求，也不是正文逐字节一致性校验。
- 本次没有模拟缓存淘汰、故障或恢复；“缺失为 0”只表示这些合成已知 ID 在实验中始终可见，不是无漏采保证。
- 测试是静态已完成 HTTP 请求，正文为重复字节且禁用压缩；不是实时增长、长连接、HTTPS、gzip 开启或真实业务流量的结论。
- 条件顺序固定，单次 16/20 秒，只有一次大负载重复；适合判断成本量级，不足以证明长期稳定性或统计显著性。
- 5s 是缓存核对周期，不是服务故障检测时限；后者仍需设计。

## 讨论结论

用户选择每 5s 轻量核对 Agent 已读取的请求，不覆盖整个 Session 的全部新请求，也不重复读取完整正文。实验表明不必因完整扫描昂贵而直接放弃所有主动对账；但这份轻量信息有限，不能将任何 ID 消失一律判为漏采，更不能凭它触发未确认的异常退出政策。若希望覆盖 Session 中持续出现的新请求，还需核验相应读取路径和成本，不能把本实验外推为全流量采集开销。

## 复现与验证

```bash
go run scripts/bench-cache-reconciliation.go \
  -loads 1000:8192,3000:65536 -seconds 16 \
  -out docs/notes/benchmarks/cache-reconciliation.json

go vet scripts/bench-cache-reconciliation.go
go run -race scripts/bench-cache-reconciliation.go \
  -loads 30:1024 -seconds 1 \
  -out docs/notes/benchmarks/cache-reconciliation-smoke.json
```

主会话已独立复验大负载，执行 gofmt 检查、go vet 和 race smoke。之后只增强失败原因保留与 CPU 采样失败检测，再次执行 go vet 和 race smoke；成功测量路径未改变。smoke 仅验协议、并发与资源收尾，不用于性能比较。

正式实验及独立复验均通过父进程独占 stdin 请求 Whistle 直接子进程退出，并 Wait 确认。所有正式测量临时目录已删除。

### 早期试跑

- `cache-reconciliation-dry-run.json`：CLI 启动失败，无性能数据；公共 kill 在 captures 清理停住。主会话复核该隔离 Session 的 target 为 unallocated、全部资源已 verified-absent/deleted、目录无 symlink 后，只移除了本次创建的临时目录；原失败记录保留。
- `cache-reconciliation-dry-run-direct.json`：早期采样器和扫描截止条件有问题，已明确标记为无效，不纳入性能结论。
- `cache-reconciliation-dry-run-v2.json`：修正后的短时协议与清理 smoke，不纳入性能结论。
- `cache-reconciliation-race-smoke.json`、`cache-reconciliation-final-smoke.json`：race 验证，不纳入性能结论。
