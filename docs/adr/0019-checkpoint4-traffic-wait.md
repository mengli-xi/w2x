# ADR 0019：检查点 4（traffic wait 与运行期性能命令）的实现决定

状态：已采纳（2026-11-06）

检查点 4 实现 `traffic wait` 与运行期性能命令。动工前核对了 DESIGN §5、COMMANDS §1.3/§2.2/§3/§5、HANDOFF M4、ADR 0016/0018、早期原型和检查点 3 代码，并在 Whistle 2.10.9 上跑了一组契约探针（[get-data 契约](../contracts/whistle-2.10.9-get-data.md) §15，下文的 C4、C5、C7、C8 指其中各节）。下面几处需要定下来。与 DESIGN、COMMANDS、HANDOFF、ADR 0016 冲突时以本 ADR 为准。

## 用户决定

| 编号 | 决定 |
| ---- | ---- |
| R28 | **CONNECT 记录不能作为 wait 的匹配结果**。w2x Session 默认 `* enable://intercept`，解密成功时 Whistle 只写内层 HTTPS 记录，不写 CONNECT 记录（C8，`lib/tunnel.js:249-282`）。CONNECT 记录只在两种情况下出现：客户端不信任 Whistle 根证书导致解密失败，Whistle 写一条 `res.statusCode` 为 `"captureError"`、url 为 `域名:443`、没有内容的记录（§8）；或者用户规则关了解密，留下纯隧道记录。全局代理下这类记录大多来自其他 App 和系统服务。过滤式没写 `m:CONNECT` 或 `tunnel://` 时，两种 CONNECT 记录都不参与锁定，summary 记 `tunnelsSkipped`。CONNECT 记录的 host 命中过滤式里的 host 条件时，发 `TRAFFIC_HTTPS_NOT_DECRYPTED` 警告，写明 host 和记录类型，同一 host 只警告一次，然后继续等到 `--timeout`；和过滤式无关的握手失败只计数。 |
| R29 | **wait 期间 Session 被外部 stop、kill 或重启，以失败结束，exit 1**。复用现有错误码：stopping/stopped 报 `SESSION_NOT_RUNNING`，state 消失报 `SESSION_ALREADY_KILLED` 或 `SESSION_NOT_FOUND`，实例换代报 `SESSION_CHANGED`。已交付的 item 保留，统计放进 failed end 的 meta。没收齐结果就不算成功，exit 0 会让只看退出码的 Agent 误判。 |
| R30 | **压缩响应的正文晚到时有界重读**。Whistle 收完上游响应就写 `endTime`、状态码和响应头，gzip/deflate 正文要等异步解压完才写进记录；间隙里记录没有任何正文字节，w2x 也拿不到压缩前的字节自己解压（`lib/inspectors/data.js:361-404`）。C4 的 208 轮里 187 轮首读时正文还没到，晚到 p50 4–13 ms、p99 37–51 ms、最长 54 ms。记录到终态而响应正文缺失时，每 50 ms 重读一次，最多等 500 ms，等待计入 `--timeout`；超过窗口照常交付，标 `incomplete` + `body-missing`。SSE 记录（`isSse`）的正文只在 frames 里，不等。用户问过能否先交付、正文交给 `traffic detail` 去取：过滤式带正文条件时本来就要等正文才能判定，而且会让大部分 gzip 接口多一次调用，所以不采用。 |
| R31 | **起点锚点被 Whistle 按老化清掉时，有条件重新锚定**。缓存超过 reqCacheSize（默认 3000）时，Whistle 每 6 s 删掉结束超过 2 分钟的记录，最新一条也删（C5）。设备连续 2 分钟没有新请求时，wait 的锚点会被删，但这时一条请求都没漏。上一轮成功轮询距今不到 2 分钟、且本轮新记录少于 2×reqCacheSize 时，用最近见过的 ID 重新锚定，coverage 记 `anchor-evicted-reanchored`；不满足才报 `OBSERVATION_BOUNDARY_LOST`。未知锚点会被 Whistle 静默回退并翻出记录，ID 序号也不补零，两者都不能当连续证据，所以只用 w2x 自己见过的 ID。 |
| R32 | **新增只读命令 `w2x session stats [name-or-uuid]`**，JSON/text。输出 Whistle 的 PID、进程数（含 pfork 子孙）、CPU（隔 1 s 采两次算窗口占用，命令约等 1 s）、RSS，以及每个正在运行的观察命令的计数（轮询次数、读取字节、解码与求值耗时、候选/目标/已交付数、自身 CPU/RSS/goroutine/FD）和存活状态。不并进 `session status`，免得每次 status 都多等 1 s。 |
| R33 | **观察命令的状态文件放 `.w2x/runtime/observers/<uuid>/<observationId>.json`**，归入 `session kill` 已有的 runtime 清理批次，Session 目录对未知文件 fail closed 的规则不变。每 5 s 和阶段变化时原子写，单文件不超过 4 KiB；正常结束、取消、失败都删除；被 kill -9 留下的文件，stats 只标为 gone 不删，`session kill` 时一起删。 |
| R34 | **检查点 4 只出性能报告，硬门槛只卡不变量**：没有观察时 get-data 请求为 0；观察结束后 goroutine/FD 回到基线；没有残留进程。harness 跑空闲、单观察者带/不带 URL 下推、3 个并行、body filter、reqCacheSize=600 淘汰六个场景，产出 `benchmarks/checkpoint4-*.json`。ADR 0016 R20（是否需要共享发现）由用户看完报告再定。C7 的第一个基线：一个空闲观察者每 500 ms 轮询，Whistle CPU 增量约单核 0.45%，每次响应约 1.8 KB。 |
| R35 | **删除 `traffic wait --new`**。wait 只看 ready 之后的新请求，`--new` 没有意义，传了按未知参数报 usage 错误、exit 2，不再作为冗余参数接受。skill 里所有 `--new` 的用法一起删掉，明确新请求观察与历史查询的区别：早期原型不带 `--new` 时会先匹配已有缓存。 |

## 工程默认（已向用户说明）

- **ready 之后才开始计时**。观察命令的 start 帧推迟到准备完成之后，过滤语法错误、Session 未运行这类错误仍走 stderr；end 帧 meta 补 `partial`/`itemStreamComplete`；text 格式补 ready 行与 warnings。
- **取消**：SIGINT、SIGTERM 和未预先忽略的 SIGHUP 都结束为 `CLI_COMMAND_CANCELLED`、exit 1；nohup 的 SIGHUP 忽略状态保留。非交互 bash 里用 `&` 启动的后台进程会忽略 SIGINT，验收脚本和 skill 统一用 SIGTERM。
- **并行**：多个 wait 不拿 Session 锁、不写 Session state，各自轮询，互不阻塞。
- **轮询**：单个循环，空闲间隔 500 ms，满页立即续读；锁定的目标每轮刷新，候选每 5 s 至少确认一次。
- **容量与丢失**：候选、目标、诊断 ID 合计上限 4096，超了报 `OBSERVATION_CAPACITY_EXCEEDED`；候选未终态就消失报 `TRAFFIC_CANDIDATE_LOST`，目标终态前消失报 `TRAFFIC_TARGET_LOST`。

## 取代的旧写法

- DESIGN §7 失败与恢复表「外部停止 Session」一行与 COMMANDS §3.2 末段「接口观察被外部停止时以 cancelled/session-stopped 原因结束」：按 R29。`session status --wait` 的 health 观察不受影响。
- DESIGN §5.5 关于 cursor 失效一律报 `OBSERVATION_BOUNDARY_LOST` 的写法：按 R31 增加重新锚定的例外。
- COMMANDS §1.3 wait 的 `--new` 参数与表格一行：按 R35。

## 工作包与依赖

```
WP0 契约探针（已完成）──> WP2 get-data 组合请求与短超时 ─┐
WP3 观察状态机（纯逻辑）─────────────────────────────────┼─> WP4 源层观察入口 ─┐
WP1 CLI 观察 stream 扩展 ────────────────────────────────────────────────────┼─> WP5 traffic wait ─> WP7 harness ─┐
WP6 观察者状态文件 + session stats + kill 接入 ─────────────────────────────────┴───────────────────────────────────┴─> 验收脚本、文档、skill
```

## 实现说明

### R31 条件 2（“本轮新记录少于 2×reqCacheSize”）改为记录事实判定

R31 原文的「本轮新记录少于 2×reqCacheSize」在真实配置下不可计算：Whistle 发现页上限 100 条，而
`--req-cache-size` 的范围是 600–10000，阈值最小 1200，单页永远达不到。原实现因此直接跳过这个闸门，
退化成“按最新优先逐条探测最近见过的 ID”，每条都发一次请求，64 条全部失败才报
`no-recent-anchor`；真正发生前缀截断时，整个判定要花 64 次往返。

实现改用契约 §15.5/§15.6 的两条清理事实（细节见 [traffic-observe.md §5.5](../traffic-observe.md)）：

1. 锚点缺失时先用一次轻量 `ids` 批量核对最近见过的 ID（R31 的 `anchor-probe`，与刷新同形状）。
   只要还有一条在缓存里，清理就只删了更旧的位置，重新锚定到最新仍存在的那条不会漏请求，coverage
   记 `anchor-evicted-reanchored`。
2. 一条都不剩时看这次观察记下的最新见过那条记录的终态事实。事实在发现页里记下，并由每轮锚点核对
   响应的 `data.composerTime.endTime` 刷新（设备安静后不会再从发现页读到锚点那条记录）。它已结束且
   `endTime` 早于 now−2 分钟，老化可以解释它的消失（老化只删结束超过 2 分钟的记录，在途记录没有
   `endTime`），于是从静默回退给出的保留窗口开头续读，并跳过 `startTime` 早于 ready 的旧请求；它还
   在途、结束不到 2 分钟或没有记录事实，则只有前缀截断能删掉它，报 `OBSERVATION_BOUNDARY_LOST`
   （reason `anchor-truncated`）。

残余风险：如果两次成功轮询之间（正常 ≤500 ms，传输重试窗口内最多 5 s）真的涌入 ≥2×reqCacheSize 条
记录并被截断，最新见过记录的 `endTime` 可能仍早于 now−2 分钟，这条判定会把截断误判成老化。按
`--req-cache-size` 最小值 600 计算，这需要在一次轮询间隔内出现 1200 条以上新请求；真实设备上不可达，
但它不是形式证明，而是依据单轮新记录上限的工程判断。
