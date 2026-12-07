# w2x 总设计

- 日期：2026-11-04
- 状态：初始总设计；实现期间的修订以相关专题契约和最新 ADR 为准。
- 阅读顺序：本文 → [命令与协议](COMMANDS.md) → [实现交接与验收](notes/HANDOFF.md)。
- 用户已确认的约束与本文补齐的工程方案分别列出。工程方案是本稿推荐的默认实施方式，不冒充逐项用户原话；新增依赖仍需获得授权。

> **2026-11-04 修订**：开工前的用户决定和工程修订见 [ADR 0016](adr/0016-implementation-revisions.md)，与本文冲突时以 ADR 0016 为准。涉及：`w2x setup` 安装 Whistle、支持矩阵只有 2.10.9、发现阶段下推与两段式读取、5s 核对并入轮询循环、正则改为进程内执行、`session status --wait` 推迟、性能监控、按检查点交付。

## 1. 目标与边界

### 1.1 已确认的产品约束

| ID  | 要求                                                                                                               |
| --- | ------------------------------------------------------------------------------------------------------------------ |
| R01 | 用 Go 实现 w2x，保留 Whistle 的代理、HTTPS 解密及规则引擎。                                                        |
| R02 | 性能优先，不维护第二份流量正文缓存，不恢复逐请求文本文件存储。历史来自 Whistle 当前缓存。                          |
| R03 | 一个 Agent 一个 Session；同一 Agent 可并发运行多个观察者。Session 生命周期由外部控制，不等于 CLI 进程生命周期。    |
| R04 | 观察者局部故障各自隔离；Session 级故障影响所有相关观察者。观察退出不自动停止或重启正常代理。                       |
| R05 | 历史查询与新请求观察分开。观察有明确起点，不用旧请求冒充本次命中，默认取得目标请求最终状态后返回。                 |
| R06 | 每 5s 轻量核对已读请求，仅在观察期间运行，不为统计扫描整个 Session 的全部新流量。                                  |
| R07 | 本观察已读、仍可能匹配的非终态候选或选中目标消失，观察报错；已交付最终结果后的正常淘汰只统计。                     |
| R08 | 保留长期/局部规则；可保存多组，同一 Session 一次只激活一个局部作用域，局部优先。                                   |
| R09 | Rules/Values 由 Agent 显式管理，Values 随作用域隔离；观察结束不撤规则，规则停用不自动结束观察。                    |
| R10 | 未涉及本次变化的旧行为沿用，包括配置定义中的修改保留、CRUD、回放授权及安全边界；不重新访谈旧功能。                 |
| R11 | w2x 过滤使用 Go 原生正则；不改变 Whistle DSL 的正则语义，不预建 JS fallback。                                      |
| R12 | personal 包含本地 feedback 和正则专项统计；distribution 不包含这两项。普通报错、原故障诊断及公共正则说明两版都有。 |
| R13 | skill 通过 `w2x skills get` 获取，内容与 flavor/实际命令一致；`skills install` 可交互选择 Agent 与范围，或显式安装全局/项目级薄入口。                                                     |
| R14 | 不承诺 Whistle 存活就零遗漏；恢复服务不等于补齐证据。不自动重放业务请求。                                          |

### 1.2 本稿采用的工程方案

1. **不再运行常驻全量 Collector，也不新增常驻 Go daemon。** Go CLI 直接、按需访问 Whistle；每个观察命令持有自己的有界状态。
2. **保留 Session、Record、Round、Rules、Values 的必要外部能力。** Record 仍是可复用局部规则定义；Round 只记录一次局部激活，不再拥有流量 Store、路由 checkpoint 或独立保留保证。
3. **保留已有命令名称，集中改变 Traffic 的数据源和观察语义。** `traffic --round` 明确拒绝，不能偷换成 Session 查询。
4. **观察命令默认使用 NDJSON，提供真实 ready。** 普通命令继续默认 JSON。观察的显式 JSON 聚合模式不支持，避免隐藏 ready 或无界保存已完成正文；这是明确的接口变化。
5. **状态根与 Whistle storage prefix 固定。** 状态位于 `~/.w2x/`，logical storage 使用固定的 `w2x-go1-` 存储名前缀；不接管或删除不属于当前 Session 的资源。
6. **使用 Cobra/pflag 处理命令行。** 用户已批准（R15）；不为避免审批而手写 argv 解析器。其余优先 Go 标准库，不引入数据库、额外正则引擎或遥测 SDK。
7. **（已由 ADR 0016 修订为进程内执行）原生正则不代表可中断。** 为保留既有硬预算/取消保障，含 regex 的过滤使用短生命、可回收的 Go 原生过滤 worker；它不是 JS 兼容层、常驻 daemon 或流量缓存。纯 substring 不启动 worker。

这些选择落实已确认约束，避免为了共享少量查询再增加一个需要恢复的服务。若后续负载证明跨观察者共享读取有必要，再单独评估；首版不建设通用订阅服务。

## 2. 总体结构

```text
Agent：持有 Session UUID，监管观察命令，决定测试/恢复/清理
  │
  ├─ Go CLI：session / record / rules / values
  │    ├─ 小型配置与生命周期状态、锁、恢复记录
  │    └─ Whistle 控制 API 与已有 owned-process 管理契约
  │
  ├─ Go CLI：traffic search / detail / replay
  │    └─ 按需读取 Whistle 当前缓存；不保存第二份正文
  │
  ├─ Go CLI：traffic wait A
  │    └─ 自己的边界、过滤器、候选/目标 ID、deadline、输出
  └─ Go CLI：traffic wait B
       └─ 独立状态与错误，不消费 A 的事件

Whistle：Session-owned 后台代理，转发、HTTPS、规则执行、唯一流量历史缓存
```

### 2.1 不照搬旧 Collector

删除“Whistle → 持续全量拉取 → 第二份 Live/Round Store → query socket”的链路。没有观察/查询时，不为流量统计拉取缓存。

保留配置状态文件、规则/值定义、轻量 Round 账本和有界诊断；这些不是流量正文缓存。必要的单批响应、解码缓冲和正在输出的单条结果属于命令执行内存，处理后释放，不形成可重查的历史副本。

多个观察者各自读取 Whistle。原始请求不会因读取而被消费；首版不要求跨进程合并两次读取。可在单个观察者内复用本轮已经读到的元信息，避免同一 ID 刚被业务读取后又额外核对。

含 regex 时可有一个当前命令独占的短命 Go 过滤子进程。只传求值所需的有界字段批次，完成/取消/超时后回收；不保存请求历史，不管理 Whistle。不要把临时计算缓冲或结果交付误实现为可复用正文 Store。

### 2.2 进程生命周期

- 生产启动沿用已核查的 `w2`/Whistle 托管与所有权契约，CLI 退出后代理继续运行。
- 不把性能实验脚本的 stdin/EOF 退出机制用于生产：实验刻意让子进程随测试回收，不能代表生产 Session 生命周期。
- 观察命令退出只取消自己的 HTTP 请求、timer 和轻量状态。
- Whistle 退出、身份改变或控制 API 不能可靠读取时，各相关观察命令在有界检测内结束；不要求独立进程在同一时刻收到通知。
- Agent 的运行平台负责监管后台命令并把 ready/退出推回 Agent。w2x 不接入特定 Agent 的私有目录或会话接口。

## 3. 状态、配置与资源所有权

### 3.1 路径与隔离

沿当前运行环境解析工具根目录，测试通过隔离 HOME/依赖注入指定根；不写死用户名、Agent home/config/cache 路径。

建议布局：

```text
<HOME>/.w2x/
  profiles/...                 # 用户配置，卸载保留
  sessions/<uuid>/session.json
  sessions/<uuid>/rules/...
  sessions/<uuid>/records/<name>/...
  sessions/<uuid>/diagnostics/...  # 两版普通 Session 诊断，沿原生命周期
  names/...
  workspaces/...
  transactions/...
  locks/...
  operations/...
  receipts/...
  runtime/starting/...
  runtime/configs/...
  runtime/observers/<uuid>/<observationId>.json  # 观察命令运行期状态（ADR 0019 R33）
  personal/regex/...          # 仅 personal
  personal/feedback/...       # 仅 personal，独立于 Session
```

状态根没有公开覆盖开关。所有索引、绑定、锁、回执、Starting metadata 和运行配置共用此布局；不自动迁移或识别旧目录，升级前须用旧版本 stop 或 kill 全部 Session。不更改 schema 或 Whistle 存储名。
状态根须为当前用户拥有的真实目录；新建使用 0700，已有根只移除 group/other 权限位且不另写诊断，不增加 owner 权限。类型、属主或 owner 权限不符以 `STATE_ROOT_UNSAFE` 拒绝。

Whistle logical storage 使用固定格式 `w2x-go1-<uuid>-<nonce>`，所有权证明与删除范围按此格式校验。实际 Whistle data root、Node/Whistle 可执行路径和 `WHISTLE_PATH` 仍从真实环境/安装发现得到，并冻结在运行身份中。

不要把本地元数据布局调整扩成擅自更换生产 Whistle/CA 根目录。沿用真实 Whistle 路径 authority；只隔离自己拥有的 logical storage/Starting/config。测试另用临时 WHISTLE_PATH，绝不安装系统或设备证书。普通 Session 诊断仍随 Session 清理，personal 兼容统计与主动反馈则独立保留。

### 3.2 保留的状态与安全合同

- Session 创建、运行、停止、恢复、永久删除的基本行为沿用；不重造未涉及变化的产品流程。
- 配置仍保留 desired/materialized、revision、pending reconcile 和 read-back。内容相同不新增 revision；只有实际版本变化才重新读/解析/写配置。
- 读长生命周期状态前先比较 revision 或 inode/size/mtime 等稳定信号；不在每轮观察重复解析整套 Rules/Values。
- 锁、原子替换、权限和路径检查保留等价保障。使用 Go/OS 的原生机制落实这些保障，不依赖特定语言的实现细节。
- 锁 owner 与清理/释放的文件、目录屏障只用普通 fsync（Darwin 不请求 F_FULLFSYNC，Linux 不变）。
  本地进程崩溃仍按 birth/grace/quarantine 判 stale；掉电后 owner 可能缺失，但旧进程也已退出，
  仍沿用相同回收规则。业务持久状态保留 File.Sync 的强度，见 [目录锁](state-foundation.md#4-目录锁)。
- stop/kill 仍需要 nonce、PID birth、executable/argv、storage 等组合所有权证明；unknown 不授权 signal 或删除。
- 身份采集的 `timeout`/`io-failed` 由 `internal/process.ObserveWithRetry` 统一只读重读：最多 3 次、
  固定 200 ms 退避、总上限 12.4 s，受调用方更短 context/deadline 限制。darwin 身份改用进程内 sysctl，不再执行子命令；
  token 仍为兼容旧状态的 `darwin-ps-v1`，不改变秒级精度或重读分类。
  确定性 unknown 不重试，用尽仍 fail closed；启动、停止/删除、恢复与健康准入共用此机制，
  不将 signal/删除放进重试体。Locker 只缓存本进程成功读取的已知 birth token：本进程存活时 PID
  不会被复用；其他 PID/锁状态/unknown 不缓存。具体边界见 [状态基础 §3](state-foundation.md#3-进程身份)。
- darwin 的所有权进程表用进程内 `kern.proc.all`，只投影 PID/PPID；Linux 保持 ps。树与 birth token
  的所有权规则不变。`session stats` 仍执行 ps 采样 RSS/CPU，不与停止用的进程表混用。
  两条只读 ps 路径共享有界等待：单次默认 2 s，取消/超时后 SIGKILL，最多再等 150 ms；
  未退出则后台 Wait、不交付半截输出，同一采样器实例未回收前拒绝新采样以防 benchmark/soak 堆积。
  内核卡住的 ps 可能遗留直到自己结束，跨 CLI 不共享限额。Whistle start/stop 等 mutation 不接入，
  仍等明确收尾；错误分类与 schema 不变，见 [session stats §6](session-stats.md#6-错误与限制)。
- attachment journal 与 fresh epoch 先在同目录 temp 写完整并 fsync，再用平台原子 no-replace
  rename 发布 canonical，目录 fsync 确认后才写 final。Darwin/Linux 分别要求 RENAME_EXCL /
  RENAME_NOREPLACE，不支持就失败；发布后 barrier 失败精确读回并重做同步，不删除 canonical。
  旧空/半写 journal 仍 fail closed；temp 不是 intent，schema 与 dataVersion 不变，见
  [attachment 事务](session-attach.md#3-事务协议epoch--journal)。
- 只读命令不隐式启动代理、修复配置、回放请求或清理他人资源。
- 所有 deadline 使用单调时间；不要用跨次墙钟读数判定合法 pending 状态损坏。请求内部异常 timing 作为事实限制处理，不据此伪造正文丢失。

## 4. 历史查询

历史指 **Whistle 当前仍保留的缓存**，不是永久归档。

1. 解析并固定 Session/运行身份。
2. 固定本次扫描的源尾边界，按 opaque cursor 有界分页。
3. 当前批处理过滤和所需投影，只保留返回 top-N 所需的有限候选/投影；达到输出/单项预算时按既有合同处理，不无界累积全部正文。
4. 请求在扫描期间完成或缓存变化是正常并发现象。输出读取区间、实际扫描/返回计数和可证明的限制，不假装是持久 MVCC 快照。
5. 源身份变化、协议非法或不能继续界定扫描边界时明确失败/报告不完整；不能自动跳到新实例或扫描无限新流量。

`search --limit` 默认 50，范围 1–500；它限制返回数量，不是伪造“只扫描这些就覆盖全部”的许可。`detail/replay` 只按给定 ID 读当前缓存，不因找不到就换成同 URL 的另一条。

源返回成功不证明没有中间淘汰。没有淘汰账本时，覆盖范围只能声称当前可见缓存，不填虚构 Store revision、保留字节数或完整采集率。

## 5. 新请求观察状态机

```text
初始化/验证身份 → 建立起点 → ready 并 flush
  → 发现候选 → 首次匹配后锁定目标 ID
  → 等待同一目标的终态提示
  → 读取并验证完整终态事实/所需投影
  → 输出终态 item
  → 收齐 count 或 timeout → summary → end

任意阶段：取消/输出失败/源故障/目标结果丢失 → 只收尾本观察 → failed end
```

### 5.1 起点与 ready

- ready 前固定当前 Whistle 身份及真实 `endId`；空缓存使用客户端 sentinel `"0"`。
- 起点是本次观察建立的源边界，不是猜测设备点击时刻。Agent 收到 ready 后再触发操作；不能仅靠命令进程存在或固定 sleep。
- `start` 帧不等于 ready。规则激活返回的 ready 也不等于某个流量观察已就绪。
- Traffic ID/cursor 是 opaque token，不按数字或字符串大小推断源顺序、补齐或连续性。保留旧结果排序中仅用于稳定展示/选择的 ID 词法 tie-break，它不构成源连续性证明。
- 建立起点后的后台请求仍可能匹配；w2x 不自动证明请求与某次点击的因果关系。

### 5.2 发现候选与过滤

默认沿用 500ms 的无进展等待间隔，有 backlog 时有界追赶，不在每页后固定 sleep。所有请求受当前观察的总 deadline 和 adapter I/O 上限约束。

- 每个观察者有自己的 cursor，不注册一个全 Session 消费游标。发现结果同时包含当前 cursor 的存在性检查，避免另一次请求之间的假连续判断。
- 完整 filter 仍在 Go 侧求值。可下推**已证明不会漏掉目标**的稳定 URL 必要条件，首版只考虑经过上游契约验证的 ASCII URL substring；不能把响应状态/正文条件下推后跳过尚未完成的请求。
- 存在 OR、动态响应字段或不能证明等价时，不做危险下推；采用有界读取并完整求值。
- 静态条件已能证明 false 的条目可排除。依赖未来响应的候选只保留有界 ID/轻量状态，后续从 Whistle 重读，不保存正文前缀作为第二缓存。
- 使用响应正文过滤时，必须读取当时可用的完整正文事实；不能用没有前缀的 base64 后缀冒充完整正文做正则匹配。
- 候选及本命令需要保留的去重/诊断 ID 状态受统一轻量预算限制（基线 pending 默认 4096）；超过预算明确报观察容量不足，不能建立无界 seen 集合，也不能静默逐出后声称没有匹配。

“只核对已读取请求”不能缩窄为仅锁定目标。对本观察已经读到、尚未取得最终状态且仍可能匹配的候选，也要维持有界跟踪和核对；例如响应尚未到达的 `s:200 && resB:success` 候选不能被静默丢弃。

已能证明与过滤目标无关的条目不登记。候选在终态前确认消失，当前观察报 `TRAFFIC_CANDIDATE_LOST`，说明判断所需事实丢失，不声称它必然匹配或业务失败。候选终态已读且明确不匹配则退休；终态求值仍 unknown 保留有界诊断事实，不算无匹配证明。普通历史查询不自动登记到其他观察者。

锁定足够目标后，剩余候选不再影响本次选择，停止发现并退休这些未选候选；不再让无关候选的后续生命周期打断已经锁定的目标。

### 5.3 锁定目标与终态

- 首次 filter 为 true 时锁定 ID；`--count` 默认 1、范围 1–500。保留旧批内选择顺序：`startedAt DESC`，时间相同按 ID 的稳定词法降序 tie-break；逐批填充剩余目标槽位，重复 ID 不重复计数。后续较新请求不替换已锁目标。
- 锁定后不因请求失败、响应不符合预期或正文缺失而换另一条请求凑成功。
- 后续读取同一 ID 到 complete/明确失败/aborted。HTTP 4xx/5xx 不等于 CLI 故障。若发现时已经拿到合法终态记录及所需投影，直接交付，不强制重复探针和详情请求。
- 最终事实可能与首次匹配版本不同。记录匹配时刻与最终 filter 求值（true/false/unknown），不能声称最终版本仍满足当初条件；业务断言由 Agent 完成。
- 正文未保留/截断与整个请求结果消失分开处理。终态 item 存在时返回可用事实和完整性说明，不能无限等待上游不会再提供的字段。
- “完整读取终态记录”不等于每个字段都完整。压缩/异步处理期间正文可能晚于 endTime 可见；无法证明字段已永久缺失时，只能报告当前不可用或 unknown，不能假装空正文或永久丢失。以 M0 探针核实原生字段，再做有界读取，不能靠固定 sleep 冒充最终结果。

### 5.4 终态提示不等于最终结果

已核查 Whistle 2.10.9 的只读路径：

```text
GET /cgi-bin/get-data?startTime=-1&composerReqId=<known-id>&startSvrLogTime=-3
```

`data.composerTime` 只包含该已知 ID 的时间字段；存在但尚未结束时可能没有 endTime，缺失时字段省略。它没有 status、错误标志或正文。必须绑定本次请求上下文、源身份，并校验已知 startTime；形状非法不能当普通缺失。

该路径适合少量目标/锚点提示，不适合替代数千 ID 的批量核对。必须带 `startTime=-1`，否则可能意外读取最近请求及正文。元信息表示缺失时，对锁定目标用一次有界完整 ID 读取确认；不把可选探针的字段/契约异常直接误判成目标已被淘汰。

即使看到有效 endTime，也必须随后取得合法的完整终态记录/所需结果。终态提示与终态完整读取分开记账：提示与完整读取之间候选被淘汰，报 `TRAFFIC_CANDIDATE_LOST`；锁定目标被淘汰，仍报 `TRAFFIC_TARGET_LOST`。不能把它们提前归为“终态之后正常淘汰”，也不能把候选丢失报成普通 timeout。候选已读到完整终态记录、求值仍 unknown 时，后续淘汰只退休并保留诊断事实；目标则在输出终态 item 后才可退休正文读取职责。

### 5.5 边界与源变化

- 对非零发现 cursor，可在同次读取附带 `composerReqId=cursor`，核对该源响应中的锚点存在事实；能力须先通过契约探针。源端过滤导致 lastId 与全局 endId 不同的情况要单独验证，不能未经证明推进 endId 或无限重扫同一段无匹配历史。
- cursor 已失效时，不盲信 Whistle 的静默 fallback。若还需发现新目标，报 `OBSERVATION_BOUNDARY_LOST`，不重启 Session、不跳到新尾、不把历史当新请求。
- 已经锁定足够目标后停止发现，不再依赖无关尾游标的存活；继续读取锁定目标即可，避免因无关锚点过期打断观察。
- 源 incarnation/nonce/PID 身份变化使旧观察失败，不混合两个 Whistle 实例的数据。不能把任意 Session revision 变化当成源换代：规则、Values、attachment 或局部作用域变更本身不终止观察。
- 锚点存在仍不证明中间没有请求被淘汰。任何输出都不得据此声明全量零遗漏。

### 5.6 5s 核对

- 仅观察存活时运行，跟踪本观察仍有必要的非终态候选与选中目标。观察退出即停止，不清理其他观察者或代理。
- 元信息刚在业务读取中得到核对时，复用这一事实，不为了 tick 再重复读同一个 ID。
- 批量轻量协议只使用真实已观察的正文长度；不伪造巨大 offset 后声称正文完整。元信息响应不能用于最终正文返回或 replay。
- 静态已完成请求的 status benchmark 不代表在途增量正文协议已验证。少量在途目标优先使用时间探针；需要批量处理时先通过动态契约测试。收到的 base64 后缀不是完整正文，不能直接解码/拼接后宣称完整，也不能据省略正文推断数据没变。
- 未取得最终结果的目标消失：本观察失败。尚未取得终态、仍可能匹配的候选消失也要失败，不能当作普通 timeout。已交付终态的目标在本观察尚有其他目标时淘汰：只计数并退休该 ID，不延长观察寿命来追踪历史。
- 正常淘汰、暂时落后、目标丢失和无法确认分别统计；不将“累计读过数量 − 当前缓存量”作为漏采数。
- 5s 不是所有故障的检测时限；业务读取/进程故障可更早被发现。

## 6. Rules / Values / Record / Round

### 6.1 沿用的配置能力

- Record 保留可复用的局部 Rules/Values 定义；同一 Session 一次一个 active Round。
- Round 表示一次规则激活期，不拥有流量副本。保留 ID、sequence、开始/结束时间、规则起始/最终 revision、终止原因与清理结果等轻量账本。
- 配置修改留在所属定义，下次启用继续使用；不新增模板/临时副本机制。
- 规则顺序按 [ADR 0021 R47](adr/0021-profile-priority-exact-filter.md)：层 + 相对优先级降序、
  同优先级写入序号升序，不再按名称排序。Session 排序区间 3000–3999（相对值 0–999，默认 500）；
  Record 是独立层，相对值即排序值，整个 Record 列表仍在 Session 之前。具名 profile / 项目默认 /
  全局默认区间为 2000–2999 / 1000–1999 / 0–999，已实现启动前校验、快照注入与 status/list 展示。
  同层按 CLI 顺序、原数组顺序统一分配 sequence；前缀只作标签。
- `rules apply` 默认替换自有规则（JSON key 顺序、全取 500；Session 注入项原样保留），`--merge` 原子 upsert（已有规则只覆盖正文、保留优先级与
  写入序号，新规则按 key 顺序追加）。规则集合、正文、priority 与生效顺序相同时不分配序号、
  不新增 revision；只改顺序也属于内容变化。
- 每个 RuleSet 持久保存序号高水位，删除不回收。replace 生效结果变化时从当前高水位之后给可替换项重新编号（Session 注入项不动），
  不把计数器归零；clear 保留高水位，reset 恢复起始规则的优先级与序号但保留当前高水位。update 不支持
  改名、保留序号，删除后再 add 同名分配新序号。详见 [规则定义 §4.2](rules-values-record.md#42-优先级写入序号与幂等)。
- `rules reset --record` 恢复该 Round 的开始 Rules revision，不回滚 Values。
- Values 保留严格 UTF-8、LF 规范化、空内容合法、positional/`--file` 二选一、同名跨作用域隔离与显式 reference。
- active Round 期间，Session Rules/Values mutation 的既有禁止条件沿用；active Record 和其他 idle Record 的允许行为沿用。无 active Round 且 running/healthy 才允许 `rules rebuild`，以当前源码为准。

### 6.1.1 Session 外的 Profile

按 [ADR 0021 R46](adr/0021-profile-priority-exact-filter.md) 已实现文件存储/查找/编辑：全局在
`<HOME>/.w2x/profiles/`，项目从 cwd realpath 向根找最近目录，跳过 HOME 本身。文件编辑与 Session 创建共用独立查找包。
`profile create/remove/list/show/save` 与 `rules/values --profile <level>/<name>` 不隐式创建编辑目标；
只有 save 解析 Session。文件编辑不经过 Session 装配或诊断，不访问 Whistle；规则的 layer 在注入前未知，
文件仅存 priority 与数组写入顺序。严格解码、原子替换、0600/0700、按文件路径派生的状态目录锁和
4 MiB 读写上限见 [profile.md](profile.md)。内容不变不重写，profile 没有 revision。

save 持 Session 锁导出 Session 自有规则/Values，不导出 Record 或带 origin 的注入项；释放后才获取文件锁，
默认替换，merge 同名覆盖、保留位置、新项追加，不凭名字前缀猜来源。

session new 先按 CLI 顺序解析 --profile（裸名两级同名须写全），再加载项目/global default，
--no-default-profile 跳过自动项。启动前完整校验文件、前缀、同名 Value 冲突及聚合 managed 大小。
创建 operation 冻结选择、来源摘要及完整快照引用；先发布受管 rules/creation.json，再发布 creating state，
初始 canonical revision/snapshot 0 在 spawn 前从完整快照建立；
与 managed 基线一起 read-back，失败沿既有回滚语义。Session state v4 在所有 lifecycle 保存来源文件
元数据，status/list 共用可选 durable.profiles，不跟随文件后续修改。Rule v4、Value v3 保存 origin，
旧格式严格只读升级，HEAD 仍 v2。retry 完全不读源文件，只比较 CLI 选择/开关与原启动输入；完整快照先于 creating state 发布；
编辑注入项/clear/replace 的已确认语义及精确恢复窗口见 [profile.md §6](profile.md#6-session-new-注入排序与快照)。

### 6.2 必要变化

- 移除 Collector 健康、Round Store 容量、routing checkpoint/ack 对配置命令的依赖；保留 Whistle 所有权、生命周期、配置一致性和 read-back 的检查。
- `record start` 的 ready 只表示局部规则已启用并验证，不表示流量观察边界已建立。
- `record stop` 不再为流量 drain；只收敛局部规则和轻量激活账本。`abort` 保留异常收敛职责，但不编造流量 incomplete 账本。
- 停用局部规则不结束观察，不清 Whistle cache，不回滚规则组定义。
- 局部列表高于 Session 基线，组内顺序与可合并协议沿原生语义。验证实际列表顺序和效果，不仅校验正文/selected 位。
- `record remove --force` 仍要求 idle，并按既有规则删除定义/元账本，不追溯删除 Whistle 中的请求。

Round DTO 升版本，删除 startCursor/stopCursor/storeRevision/saturated/capture completeness。终态采用明确的 `stopped/aborted` 与 cleanup 事实，不把旧“流量 complete/incomplete”换个含义沿用。

## 7. 失败与恢复

| 事件                            | 当前命令/观察                                                       | Session / Whistle          |
| ------------------------------- | ------------------------------------------------------------------- | -------------------------- |
| 输入或 Go 正则非法              | usage error，exit 2                                                 | 不变                       |
| 仍相关候选/目标未取终态即不可读 | 对应观察失败，exit 1                                                | 正常代理继续，其他观察独立 |
| 已交付终态后淘汰                | 统计，不伪造正文                                                    | 不变                       |
| 源边界无法证明仍适用            | 发现阶段观察失败，不自动换起点                                      | 不重启代理                 |
| Whistle/源身份故障              | 各受影响观察有界失败                                                | 不自动重启或删除           |
| 观察 timeout                    | 沿用正常事实结果：matched=false、reason=timeout，exit 0             | 不变；不证明请求没有发生   |
| SIGINT/SIGTERM 取消             | `CLI_COMMAND_CANCELLED`，exit 1，清理本观察                         | 不变                       |
| 输出管道关闭                    | 输出失败，收尾，不承诺最后一帧一定送达                              | 不变                       |
| 规则作用域停用                  | 不自动结束观察，真实命中事实不改写                                  | 仅撤局部生效               |
| 外部停止 Session                | 未完成观察以明确 session-stopped/cancelled 原因结束，不伪装取得结果 | 按显式生命周期操作停止     |
| 自动诊断写失败                  | 不覆盖主命令结果，不能声称诊断已保存                                | 不变                       |
| 显式 feedback 保存失败          | feedback 本身失败，无假回执                                         | 不影响原业务结果           |

恢复仍由 Agent 决定。重建观察从新起点开始，不声称弥补未观察间隔；读取重试必须有界且不改变 source identity。Replay 是真实重发，沿用授权、完整请求校验与 effect-unknown 不自动重试。

## 8. 正则、flavor、feedback 与 skill

**状态（检查点 5 已完成）**：编译期 flavor 与构建校验见 [flavor.md](flavor.md)；`skills get` 与 skill 覆盖层见
[COMMANDS §1.4](COMMANDS.md) 与 [flavor.md](flavor.md) §7；personal 本地 feedback 见 [feedback.md](feedback.md)；
正则专项统计见 [personal-regex-stats.md](personal-regex-stats.md)；两版共有的 Session 命令诊断日志见
[diagnostics.md](diagnostics.md)。随包 skill 按实际命令面编写，公共正则说明与 personal 反馈指引拆分，
distribution 产物不含 personal 文案或数据路径。

### 8.1 正则

过滤的非正则 `m:`/`s:` 按 [ADR 0021 R48](adr/0021-profile-priority-exact-filter.md) 改为完全相等：
method 为不分大小写的 HTTP token 列表，status 为三位数字或 `Nxx` 列表；逗号表示任一项匹配，
不接受空项或空白（引号 pattern 也一样），非法输入报 usage / `FILTER_SYNTAX_INVALID`。
method/status 缺失仍为 unknown；两者不参与 URL 下推。search/wait 共用求值器，`/正则/` 语义不变。
完整文法和错误 details 见 [traffic-filter.md §1](traffic-filter.md)。

Go `regexp`，执行侧编译一次复用；不建设 JS Worker/fallback。父命令先用 Go 原生语法解析验证输入，即使没有候选也必须报告非法正则；内部 worker 初始化时的必要编译不重复计入用户使用次数。保留现有过滤字段、布尔组合、substring、`b:` 等别名。外层 `i/m/s` 映射 Go 对应 flags；`u` 保留为兼容输入标记，但 Go 本身始终按其 UTF-8/Unicode 语义处理，不能宣称恢复了 JS 的 u/non-u 两套行为。明确记录并测试 Unicode、边界、lookaround/backreference 差异。

旧实现对每批 regex 求值有 250ms 硬 deadline，search 的 regex 总预算为 5s。Go 标准 regexp 保证线性输入复杂度，但调用本身没有 context 中断接口，不能因此删除硬截止或超时后遗留求值 goroutine。默认方案将含 regex 的 AST 放在当前命令的 Go 过滤 worker 中执行：初始化时编译一次，按有界批次求值；父进程持有原 deadline，超时/取消终止并 wait 确认子进程退出。worker 主控制循环必须能在父管道 EOF 时结束，不能因匹配正在执行而留下孤儿。发送/接收也受总预算约束，内部协议不进入公共命令面。

这取代 JS 执行环境，但不承诺完全没有执行隔离开销；M6 必须单独测含 regex 的路径。不能只启动一个 goroutine 后超时返回，把仍在耗 CPU 的工作丢在后台。

> 实现说明：检查点 3 按 ADR 0018 R26 改为**进程内** Go 过滤，不再起 worker 子进程——Go `regexp` 保证线性
> 时间，最坏耗时由“单字段 3 MiB 前缀 × 指令数上限”共同约束，截止检查放在字段之间，超时返回
> `FILTER_EVALUATION_TIMEOUT`。上面关于 worker 子进程与每批 250 ms 硬截止的段落已被取代，实际预算模型见
> [traffic-filter.md](traffic-filter.md) §4。

不支持语法明确报错，不降级 substring，不近似改写，不改变 Whistle DSL。

### 8.2 构建矩阵

| 能力                                    | personal | distribution（默认）            |
| --------------------------------------- | -------- | ------------------------------- |
| 公共 CLI、Go 正则、普通错误及原故障诊断 | 有       | 有                              |
| 本地 feedback 命令                      | 有       | 不注册、不可调用                |
| 正则专项使用/编译统计                   | 有       | 不编入专项 sink，不产生专项记录 |
| 公共正则 skill                          | 有       | 有                              |
| feedback 指引/个人 reference            | 有       | 不打包、不提供读取入口          |

使用编译期 flavor，不靠 cwd、用户名、安装位置或运行时环境变量开启功能。构建入口校验 flavor，分发产物必须做实际命令/资源负向测试，不能只检查 help 或文件名。

### 8.3 personal 诊断与反馈

正则专项日志按命令/编译尝试记录使用分母、结果、Go 错误类别及可确定的特征分类；不逐 capture 写日志、不保存原始正则或匹配内容，不把所有编译失败都称为 JS 兼容需求。普通故障诊断两版照旧。

feedback 是独立于 Session 的本地显式提交，不需要成功创建 Session 或安装 Whistle。只记录 Agent 提供的最小化问题、期望/实际、影响、可选脱敏复现和错误码；自动附版本、flavor、时间、反馈 ID，不自动抓取 argv、流量、规则正文或 transcript，不联网。

主动反馈不能被无声轮转删除；本稿建议有界存储，达到预算时明确报满并保留已有反馈。自动诊断采用既有有界轮转策略。反馈回执只证明已保存，不证明问题根因已验证。

### 8.4 skill

完整指南编译进 CLI，`skills get` 离线、无 Session/Whistle 依赖、不修改 Agent 配置。`skills install` 是显式的联网安装入口，
委托固定 `skills@1.7.4` 管理全局或 cwd 项目级 Agent 目录，只装引导读取当前二进制的薄入口，不导出完整指南。
未指定 Agent 时仅在 stdin/stderr 都通过平台 termios ioctl 时交互选择；交互 add/list 的子进程环境移除固定版
Agent 检测变量，防止上游在已准入的终端交互中强制 yes/当前 Agent。非交互环境不变；上游文件探测仍是限制。
自动化必须显式指定 `--agent`，默认全局，`--project` 改为 cwd。
交互结束用两个范围的 list 核对本次临时源，回执区分 Agent 显示名与 ID。项目安装成功后，只原子删除
`skills-lock.json` 中指向本次临时源的 local/use-w2x 条目；无法清理则 warning，其他条目与 global lock 不接管。公共与 personal
内容保持单一来源并按构建选择，不复制两份完整手册。安装输出、超时、遥测与失败边界见 [COMMANDS §1.4](COMMANDS.md#14-skills)。

检查点 5 已交付：迁移提示删除，正文按真实命令、ready 流程、终态语义、`--round`/缓存参数变化和 Go 正则规则
重写；混合的 `regex-and-feedback.md` 已拆成两版共有的 `references/filter-regex.md` 与 personal 的
`references/feedback.md`，distribution 产物里没有后者。`cmd/w2x` 的命令面一致性测试覆盖两种 flavor，白名单为空。

## 9. 性能与验证边界

现有 [实验](notes/benchmarks/RESULTS.md) 只证明静态已知 ID 核对的成本量级。不能将 37ms/轮外推成新请求发现、在途正文过滤、多观察者全链路或长期稳定性的承诺。

实施必须另测：实时新请求、响应分阶段到达、噪声流量、两个以上观察者、JSON/body filter、缓存压力与 source 淘汰。无需观察时对账请求为 0；不保留正文历史；观察完成/取消后释放缓冲、goroutine、HTTP body 和锁。

所有第三方私有 API 使用必须先通过源码/契约探针。`composerReqId`、status 省正文、精确 cursor、URL 下推及规则顺序均有专门门槛，见交接清单。未知版本/形状不猜测成功，不为绕过限制恢复第二份缓存。
