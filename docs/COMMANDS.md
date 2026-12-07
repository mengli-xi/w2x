# CLI 命令与输出契约

状态：已实现命令与输出契约；明确标为推迟的能力不注册。profile、规则优先级与 method/status 完全相等以 [ADR 0021](adr/0021-profile-priority-exact-filter.md) 为准。

状态根为 `<HOME>/.w2x`，不自动迁移或识别旧目录；升级前用旧版本 stop 或 kill 全部 Session。
使用状态的命令在诊断与业务访问前校验已有根：须为当前用户拥有的真实目录并具备 owner 的 0700 权限，
group/other 权限位自动移除，不另写诊断文件。类型、属主或 owner 权限不符返回 operational / exit 1 的
`STATE_ROOT_UNSAFE`，details 包含 `path/reasonCode`，hint 为 `STATE_ROOT_RECOVERY`。help/version、参数错误和
离线 skills 不访问状态根；新建根使用 0700。具体原因码见 [状态基础](state-foundation.md)。

> **2026-11-04 修订**：开工前的用户决定和工程修订见 [ADR 0016](adr/0016-implementation-revisions.md)，与本文冲突时以 ADR 0016 为准。涉及：`w2x setup` 安装 Whistle、支持矩阵只有 2.10.9、发现阶段下推与两段式读取、5s 核对并入轮询循环、正则改为进程内执行、`session status --wait` 推迟、性能监控、按检查点交付。

## 1. 命令面

命令按 Session 生命周期、规则配置、流量查询与观察、skill 和运行时安装划分；personal 构建额外提供本地 feedback。不注册未实现或明确推迟的入口。

| 组       | 保留的命令                                              | 本次变化                                                                   |
| -------- | ------------------------------------------------------- | -------------------------------------------------------------------------- |
| Session  | `new/start/stop/attach/detach/list/status/kill`         | 去 Collector/第二缓存字段；`status --wait` 推迟；新增只读 `stats`（运行期性能快照） |
| Record   | `create/remove/list/status/rounds/start/stop/abort`     | 保留局部 Rules/Values 与激活账本，不保留 Round 流量 Store                  |
| Rules    | `apply/add/update/remove/clear/reset/list/show/rebuild` | 配置能力沿用；移除不存在的 Collector/Store admission，保留安全与一致性检查 |
| Profile  | `create/remove/list/show/save` | Session 外的 Rules/Values 文件；只有 save 解析 Session，详见 [profile.md](profile.md) |
| Values   | `add/update/remove/list/show`                           | 沿用作用域、引用和输入语义                                                 |
| Traffic  | `search/wait/detail/replay`                             | 直接读取 Whistle cache；wait 新请求+终态+ready；四个命令拒绝 `--round`     |
| Skills   | `get/install`                                           | Go 内嵌指南与全局/项目级薄入口安装，按 flavor 提供正确内容                                        |
| Feedback | `feedback --file <input>`                               | 仅 personal，本地保存回执；输入细节见 §1.5                                 |
| Setup    | `setup`（新增）                                         | 把固定 Whistle 版本装进 w2x 私有目录并报告解析结果；契约见 §1.6            |

保留已有别名：`record new` → create，投影 `matchedRules` → `rules`，过滤字段 `b:` → `reqB:`。不顺手新增 `values apply/reset/rebuild`、`record prune`、`session recover/rm`、后台观察任务管理或其他未要求入口。

### 1.1 Session

**实现状态**：已实现 `session new`（`internal/session/create`）、`session stop` 与 `session start`
（`internal/session/lifecycle`）、`session attach` 与 `session detach`（`internal/session/attach`）、
`session kill`（`internal/session/kill` + `internal/session/killstore`）、只读的
`session list`/`session status`（`internal/session/query`）与检查点 4 的只读
`session stats`（`internal/session/query` + `internal/session/observers`），candidate 装配、workspace attachment 事务与
公开状态投影分别抽到 `internal/session/provision`、`internal/session/attach` +
`internal/session/workspace` 与 `internal/session/status`；说明见 [session-new.md](session-new.md)、
[session-stop-start.md](session-stop-start.md)、[session-attach.md](session-attach.md)、
[session-kill.md](session-kill.md)、[session-query.md](session-query.md) 与
[session-stats.md](session-stats.md)。
九个 leaf（`new/start/stop/attach/detach/kill/list/status/stats`）全部注册；`status --wait` 继续推迟
（ADR 0016，`--wait` 未注册）。其中 `session.stats` 是检查点 4 新命令、`dataVersion: 1`；其余八个已实现
leaf 的 descriptor 都是 `dataVersion: 2`：首次对外发布
就没有 Collector/第二缓存字段；版本汇总见 §2.3，形状变化以本文件与
[session-new.md](session-new.md) §9、[session-stop-start.md](session-stop-start.md) §4、
[session-attach.md](session-attach.md) §5、[session-kill.md](session-kill.md) §1、
[session-query.md](session-query.md) §3 为准。

`session attach <name-or-uuid>` / `session detach` 只改变“这个 workspace 选择哪个 Session”：不探测
Whistle、不启动/停止进程、不删除数据。attach 接受 running/stopped，过渡态返回 `SESSION_BUSY`，
needs-recovery 返回 `SESSION_NEEDS_RECOVERY`；重复 attach 同一目标是 `changed:false` 的幂等成功，
detach 找不到绑定也是幂等成功但带 `SESSION_NOT_ATTACHED` warning。两者都不暴露 `bindingId` /
`workspaceHash`。

`session kill <name-or-uuid> [--force]` 是显式永久删除：`<session>` positional 必填（不接受
`W2X_SESSION`/workspace attachment 作为唯一证据），`--force` 只绕过多 workspace guard。成功 data 使用
kill receipt 形状（`changed`、`session{id,name}`、`operationId`、`previousLifecycle`、`deletedAt`、
`abortedRounds`、`detachedWorkspaces`、实际受管资源类别），不复用 `SessionStatusItem`；UUID 已删除时返回 exit 0、
`changed:false` 与 `SESSION_ALREADY_KILLED`。资源类别只有 process/sidecars/storage/runtime/operations/
config/state/workspaceBindings——没有 Collector、Live Store 或 Round 流量/账本。`config` 是检查点 2 新增的
Session 自有 Rules/Values/Record 子树（`sessions/<uuid>/{rules,values,records}`），删除批次在 state 之前执行。
`SESSION_KILL_INCOMPLETE` 在 `pendingStep:process` 时，details 增加本次底层停止的 `residuals`：
沿用 `SESSION_STOP_INCOMPLETE` 的 `{kind,reasonCode,pid?,path?}` 形状与数量上限；未调用 Stop 时
为空数组，不表示已清理。其它批次不增加该字段，顶层原因码与 dataVersion 不变。


`SESSION_PROCESS_ALREADY_GONE` 的 message 提醒：Whistle 子进程可能残留到心跳超时（约 40 秒）。
主进程已不在时 stop/kill 仍照常收敛，不追子孙、不等待。kill 若读到已有 process residual，warning
的可选 details 带 `previousProcessResidualReasonCodes`（按持久顺序去重）；无记录则省略，不另写盘、不扫描。
该 warning code、输出 schema 和 dataVersion 不变；stopped 或 kill 成功不代表所有子进程都已退出。

查询实现的边界（详见 §1.1.1）：没有 Collector 健康项、不读 attachment journal、
不做孤儿 storage 扫描、`creationCommit` 表达尚未完成的创建收尾（完成后为 null）、`recording` 只表达 open Round（ADR 0017 R22 在
dataVersion 2 内加入 `recording` 字段与 `SESSION_ACTIVE_ROUND` warning）；`list` 是**可收集 stream**（默认 JSON 聚合、
`maxItems: 256`、`maxBytes: 4 MiB`、空列表 `No w2x sessions.`），`status` 是 unary（拒绝 NDJSON）。
可收集 stream 是 `internal/cli` 新增的第三种结果类型，观察 stream（`traffic wait`）的默认 NDJSON/拒绝 JSON
行为不变。`status`/`list` 与 `start`/`stop` 共用同一个 kill receipt 账本：UUID 只命中 completed 回执时返回
`SESSION_ALREADY_KILLED`，命中未完成回执时返回 `SESSION_KILL_IN_PROGRESS`。

`session start --rebuild-rules` 是 stopped Session 的显式授权入口：用本地 canonical revision 覆盖 drift 的
w2x-owned managed lists，全部正确时不重写、只重写 drift 项；running Session 必须改用 `w2x rules rebuild`，
否则返回 `SESSION_REBUILD_RULES_REQUIRES_STOPPED`。normal `session start` 只收敛可证明的 offline pending，
其他正文、selection 或 list 顺序不符返回 `SESSION_ENV_ARTIFACT_DRIFT` 并回滚到 stopped。`session stop` 对
`starting` 状态返回 `SESSION_BUSY`，中断的 start 由 `session start` 自己的回滚收敛，stop 只处理带 stop
证据的现场（`stopping` / `needs-recovery/origin=stop`）。

握手不再写任何 managed list：HTTPS intercept 基线与 Session Rules 由 `internal/config/materialize` 在
`session new`（bootstrap）与 `session start`（desired/materialized 收敛）时写入并 read-back 验证。布局、
revision/HEAD 与 drift 语义见 [config-state.md](config-state.md)。

```text
w2x session new <name> [--port <port>] [--req-cache-size <count>]
                      [--plugin <name> ... | --no-global-plugins]
                      [--profile <selector> ...] [--no-default-profile]
w2x session start [name-or-uuid] [--port <port>] [--rebuild-rules]
w2x session stop [name-or-uuid]
w2x session attach <name-or-uuid>
w2x session detach
w2x session list
w2x session status [name-or-uuid]
w2x session kill <name-or-uuid> [--force]
w2x session stats [name-or-uuid]
```

- 目标选择沿用：显式 selector 优先；适用命令其次 `W2X_SESSION`，再最近 workspace attachment。非法显式目标不回退。
- 一个 Agent 一个 Session 是使用约定，不新增 Agent 私有目录探测或认证系统。skill 固定不可变 UUID，避免同名或 workspace 重绑定误用。
- `session new --profile <selector>` 可重复，支持裸名（两级都有则 usage）或完整 selector；
  解析顺序为具名项 CLI 顺序、项目 default、全局 default，`--no-default-profile` 仅跳过自动项。
  重复选择是 usage，跨 profile 同名 Value 直接拒绝，所有文件/聚合容量/managed 大小启动前校验。
  注入快照与基线一起写入并 read-back；state v4 保存 level/name/layer/path/digest，status/list 的
  `durable.profiles`（无注入省略）公开原始创建信息，不重新读文件。可选新增字段保留 dataVersion 2。
- `--req-cache-size` 默认 3000，当前范围 600–10000，仍是 Whistle 请求数量清理阈值，不是严格条数/RSS 上限。
- stop 保留配置/规则/绑定，仍遵守现有 active Round guard；kill 显式且永久。`--force` 只绕过既有多 workspace guard，不绕过 ownership/路径/锁。
- kill 在 destructive mutation 之前先预留 `prepared-capacity` 回执（容量不足 ⇒
  `SESSION_KILL_RECEIPT_CAPACITY`，零副作用），所有权无法证明时保持原 state
  （`SESSION_OWNERSHIP_UNPROVEN`）；commit 后按 process → storage → runtime → operations → state
  分批删除，预算用尽返回 `SESSION_KILL_INCOMPLETE` 并用同一 UUID argv 继续。
- 普通 status/list 仍只读，不隐式修复。`status --wait` 只增加持续健康观察，不启动或重启服务，不发现全量流量。

身份读取的暂时失败由 `internal/process` 统一有界重读：仅 `timeout`/`io-failed`，最多 3 次、
固定 200 ms 退避、单次取证总上限 12.4 s，同时服从调用方更短 context/deadline；darwin 使用进程内 sysctl，
不再有 2 s 子命令超时，`darwin-ps-v1` 秒级 token 保持兼容。new/start、stop/kill（含恢复、signal 前复核与退出确认）、回滚和 running 健康准入
共用机制，锁 owner、kill claim 与 traffic wait 观察者注册的采集同样接入。权限/解析/未知 scheme 不重试，用尽仍 unknown，
不重复发信号、不授权删除；命令错误码、details 字段及 dataVersion 不变。启动 `attempts` 为实际
采集次数（已无预算时可为 0），确定性 unknown 已采集一次即失败。详见
[state-foundation §3](state-foundation.md#3-进程身份)。

`session stats [name-or-uuid]`（ADR 0019 R32/R33）是只读、unary 的运行期性能快照，descriptor 为
`session.stats`、`dataVersion: 1`，不复用 `SessionStatusItem`，也不并进 `session status`（status 不该为
CPU 窗口多等约 1 s）。目标解析与 `session status` 完全一致（显式 positional > `W2X_SESSION` > 最近
workspace attachment）；非 running 目标按既有稳定码失败：`stopped` → `SESSION_NOT_RUNNING`，
过渡态 → `SESSION_BUSY`，`needs-recovery` → `SESSION_NEEDS_RECOVERY`。它不写 state、不获取 mutation 锁、
不 probe/修复 Whistle、不删除 gone 的观察者文件；`--format ndjson` 返回 `CLI_FORMAT_UNSUPPORTED`。

输出字段：`session{id,name,incarnation}`、`sampledAt`、`whistle{pid, processCount, cpu{cumulativeMs,
percent, windowMs}, rssBytes}`、`observers[]`（每个状态文件的内容 + `alive`/`gone`/`corrupt`）以及
`totals`（活着的观察者数、总轮询次数等）。state 记录的 Whistle 主进程 PID 不在进程表里时，保持
`processCount: 0` 与 `null` CPU/RSS，同时在 `warnings` 附加 `SESSION_WHISTLE_PID_NOT_FOUND`
（text 末尾附 `Warning [SESSION_WHISTLE_PID_NOT_FOUND]: …`），只陈述该 PID 不在进程表里、不做
所有权或 PID 复用证明，提示 Session 可能需要 `session stop` 后 `session start` 或 `session kill`。CPU 隔 **1 s** 采两次累计 CPU 时间算窗口占用（`percent` 是
单核百分比，多线程可超过 100；任一次采样缺主进程或累计值回退时为 `null`），命令因此约等 1 s，窗口
长度写进 `--help`。`processCount` 含 pfork 子孙（进程契约 §5）；CPU/RSS 只描述主进程，仍依赖外部 `/bin/ps`（darwin 身份和停止进程表改用 sysctl 不影响此采样），与 C7 基线
（get-data 契约 §15.7）可比。每次 ps 默认 2 s 超时，超时/取消后 SIGKILL 并最多等 150 ms 回收；
宽限后放弃等待、后台继续回收，不交付半截输出。ps 卡住时返回原 `SESSION_STATS_UNAVAILABLE`
（`PROCESS_TABLE_UNAVAILABLE`，exit 1），可能遗留一个无法回收的 ps 直到自己结束；第二次采样
卡住时总耗时还包含前面的 CPU 窗口。同一采样器有未回收 ps 时后续采样直接超时，跨 CLI 不共享限额。
这仅适用于只读 ps，不改变 Whistle 启动/停止等 mutation 的等待语义。观察者状态文件位于
`runtime/observers/<sessionUUID>/<observationId>.json`（≤ 4 KiB，每 5 s 与阶段变化时原子写，正常结束/
取消/失败都删除），由 `session kill` 的 runtime 批次一并删除。字段含义、gone/corrupt 判定、null 语义与
清理时机见 [session-stats.md](session-stats.md)。
- 健康等待 ready 后只输出有意义的健康/警告变化及终态，不持续刷 healthy 日志。显式 Session stop/kill 是预期终止；取消仅结束等待。

#### 1.1.1 `session status --wait` 的完整合同（已推迟，首版不实现，见 ADR 0016）

descriptor 固定为 `session.status`、dataVersion 2，`mode=health`；不另造公共命令 ID。普通 status 仍是只读 unary，其健康投影和既有退出语义不改变。

| 初始状态                                                               | 行为                                                       |
| ---------------------------------------------------------------------- | ---------------------------------------------------------- |
| running，运行身份可证明，必要控制 API/能力可用                         | 发 ready，进入健康观察                                     |
| 只有已知非致命警告，如 LAN 地址变化、未测试版本警告                    | ready 携带实际 health/warnings，不伪装端到端设备链路已验证 |
| stopped                                                                | `SESSION_NOT_RUNNING`，exit 1，不发 ready，不隐式 start    |
| needs-recovery                                                         | `SESSION_NEEDS_RECOVERY`，exit 1，不自动修复               |
| creating/starting/stopping/killing 等过渡态                            | `SESSION_BUSY`，exit 1，不发 ready 等待自动收敛            |
| 目标不存在、状态不可读、身份未知/不匹配、控制不可达/超时、关键能力漂移 | 保留具体失败类别，exit 1，不发 ready，不 signal 代理       |

非致命例外采用闭合分类：`LAN_URLS_CHANGED` 及既有 `WHISTLE_VERSION_UNTESTED` warning 可继续；身份、端口/storage、必要 Starting metadata、控制协议和既定核心能力不可信时失败。不能把所有 drift 都当警告，更不能把任意 Session revision 变化都当身份故障。

| ready 后发生的事                                                        | 终态与退出码                                                                 |
| ----------------------------------------------------------------------- | ---------------------------------------------------------------------------- |
| 持续健康                                                                | 继续等待，无默认总时长；外部可取消                                           |
| 已知非致命 health/warnings 改变                                         | 输出 health item，继续等待；仅时间戳更新不重复输出                           |
| 看到可信 stopping/killing fence                                         | 跟踪这次显式操作，不把预期 API 断开误报为自然崩溃；尚不能称清理完成          |
| 状态收敛为 stopped                                                      | health summary `reason=session-stopped`，成功 end，exit 0                    |
| Session 文件消失且有本 namespace、同 UUID 的可信 completed kill receipt | health summary `reason=session-killed`，成功 end，exit 0；不声称此前一直健康 |
| 已提交的 stop/kill 迟迟不收敛、进入 needs-recovery                      | `SESSION_TRANSITION_STALLED` 或具体 recovery 错误，exit 1，不替外部完成操作  |
| Session 文件无可信终止证据而消失/损坏                                   | `SESSION_STATE_UNAVAILABLE`，exit 1，不能猜测已正常 kill                     |
| Whistle 自然退出、控制不可用、关键身份/能力失败                         | 具体服务/身份错误，exit 1；不自动重启                                        |
| 新运行 incarnation 出现                                                 | `SESSION_CHANGED`，exit 1，不跨代继续                                        |
| 取消/输出失败                                                           | 沿用 exit 1，只清理本等待                                                    |

工程默认：初始化共享 5s 预算；运行期每 1s 发起一次不重叠的窄探测，单轮全部检查共享 2s deadline，未完成不再叠加新轮。明确可重试的只读传输失败可在剩余预算内重读一次，身份/协议失败不靠重试掩盖。已观察到的合法停止/删除过渡最多等待 30s 收敛（单调时间）；超期仅报告未收敛，不断言进程已死。它不是全量 status 用例的逐秒重跑，不反复扫描 attachments、目录或 Rules/Values 正文。

health item 的变化比较忽略 observedAt 等每次自然更新的时间字段，使用健康状态、稳定错误/警告、身份与实际地址等事实。只收到流的 start 不代表 ready；只收到停止 fence 不代表 stop/kill 已完成。

### 1.2 Record、Rules、Values

在线 Rules/Values mutation（含 reset）与 rebuild 在 canonical 提交和 Whistle effect 前复用 `Runtime.EnsureHealthy`：核对 PID/birth、nonce、storage 与能力基线。身份或全局规则禁用时拒绝，不改 revision、不写 Whistle。能力漂移沿用 `SESSION_RUNNING_UNHEALTHY`（`reasonCode: WHISTLE_CAPABILITY_DRIFT`，全局禁用带 `driftCodes: [RULES_DISABLED]`）；物化器的列表优先级能力失败仍为 `WHISTLE_CAPABILITY_UNAVAILABLE`。离线 Session、idle Record 与 profile 编辑不探测运行实例。

**实现状态**：已实现 `rules apply/add/update/remove/clear/reset/list/show/rebuild`、
`values add/update/remove/list/show`、`record create`（别名 `new`）/`remove/list/status/rounds/
start/stop/abort`（`internal/commands/{rules,values,record}` + `internal/config/definition`，生产装配在
`internal/app/configdeps`）。Round 生命周期见 [round-lifecycle.md](round-lifecycle.md)。
三个命令组没有 session positional selector：未带 `--profile` 时目标固定按 `W2X_SESSION > nearest workspace attachment`
解析，`--record` 只选择其中的 Record。定义类 leaf（`rules.*`、`values.*`、`record.create/remove/list`）
除 `rules.list/show` 为 `dataVersion: 2` 外，其余是 `dataVersion: 1`；
`record.status/rounds/start/stop/abort` 是 `dataVersion: 2`（Round 改为规则激活账本，ADR 0017 R22）。`rules list`/`values list`/`record list`/`record rounds` 是可收集 stream
（`maxItems: 256`、`maxBytes: 4 MiB`、空列表 `No rules.`/`No values.`/`No records.`/`No rounds.`），
item 上限分别 256 KiB / 64 KiB / 64 KiB / 64 KiB。运行态语义：running Session 的 Session scope 修改
先收敛 pending 并校验 drift，再写 managed list 并 read-back（drift 返回 `MANAGED_RULES_DIRTY` 并提示
`rules rebuild`）；active Record 的修改立即写 Record list 并 read-back；stopped Session 与 idle Record
只推进本地 canonical。内容不变返回 `changed:false` 且不新增 revision，但仍做目标/存在性/drift 检查。
`record status` 输出真实 `activeRound`/`lastRound` 投影；账本缺失或不一致时 `ROUND_STATE_INVALID`
fail closed。Round 期间 Session scope 修改是 `SESSION_RULES_LOCKED`、`rules rebuild` 是
`SESSION_BUSY`、active Record 的修改按 ADR 0017 R24 立即生效，其余 phase 是 `SESSION_BUSY`
(`ROUND_NOT_MUTABLE`)。准入与输出约束（无 Collector 准入、Round 不拥有流量/cursor/completeness、
单 item 上限计量口径、聚合上限 4 MiB、hint 保留作用域 flag）见
[rules-values-record.md](rules-values-record.md) §10 与 [round-lifecycle.md](round-lifecycle.md) §10。

旧调用方式继续使用，避免把作用域重命名成另一套无必要概念：

```text
w2x record create <name>
w2x record start <name>
w2x record stop <name>
w2x record abort <name>
w2x record list
w2x record status <name>
w2x record rounds <name>
w2x record remove <name> [--force]

w2x rules apply <json-file> [--merge] [--record <name> | --profile <level>/<name>]
w2x rules add <name> <rule> [--priority <0-999>] [--record <name> | --profile <level>/<name>]
w2x rules update <name> <rule> [--priority <0-999>] [--record <name> | --profile <level>/<name>]
w2x rules remove <name> [--record <name> | --profile <level>/<name>]
w2x rules clear [--record <name> | --profile <level>/<name>]
w2x rules reset --record <name>
w2x rules list [--record <name> | --profile <level>/<name>]
w2x rules show <name> [--record <name> | --profile <level>/<name>]
w2x rules rebuild

w2x values add <name> [value] [--file <path>] [--record <name> | --profile <level>/<name>]
w2x values update <name> [value] [--file <path>] [--record <name> | --profile <level>/<name>]
w2x values remove <name> [--record <name> | --profile <level>/<name>]
w2x values list [--record <name> | --profile <level>/<name>]
w2x values show <name> [--record <name> | --profile <level>/<name>]
```

规则按层与相对优先级降序、同优先级写入序号升序生效。`--priority` 只用于 add/update，范围 0–999，
add 省略为 500，update 省略时保留，始终保留原写入序号；不支持改名。越界、非整数或显式空值是 usage / exit 2。
Session `layer:"session"` 的排序值为 3000 + priority；Record `layer:"record"` 的排序值为 priority，
整个 Record 列表仍高于 Session。list 按生效顺序输出，list/show item 增加 `priority`（相对值）与 `layer`。注入 layer 为
`profile`（2000+priority）、`project-default`（1000+priority）、`global-default`（priority），
另带完整 selector 的 `profile`；同层按 CLI/profile 数组顺序分配 sequence，标签不影响排序。
replace 只对可替换项按 JSON key 顺序、全取默认 500；Session 注入项原样保留。
自有生效结果完全相同为 no-op，否则从当前高水位后给自有项重新编号（Record/profile 则整份替换）。
merge 只覆盖既有规则正文、保留 priority/序号，新规则按 key 顺序追加。remove/clear/reset 不回收写入序号；
reset 恢复起始规则元数据但保留当前高水位。只改顺序会新增 revision。存储迁移与边界见
[rules-values-record.md §4.2](rules-values-record.md#42-优先级写入序号与幂等)。

Session clear/replace 只重置自有规则，完整保留注入项及其来源/序号，不清 Values；只剩注入项时
clear 是 changed:false，ruleCount/list 仍包括它们。新 Session 自有名字的 global./project. 前缀保留，
add/replace 拒绝，merge 仅命中现存注入项时允许；Record 不限制，旧数据不迁移。update/remove 不变。
retry 仅比较 CLI selector/顺序、默认开关及启动参数，完全不读取源 profile；完整快照先于 creating state
安全发布，缺少可信快照的有 profiles 创建返回 SESSION_NEEDS_RECOVERY 并保留现场。旧无 profiles
creating 沿原逻辑恢复。精确发布/清理协议见 session-new.md。

这是能力清单，不改输入互斥：Value positional 和 `--file` 必须按旧规则二选一；不能因为两个都可选就允许缺输入。Record 必须显式 create，不因 rules/values/start 隐式创建。

定义修改保留。`rules reset --record` 只恢复当前 Round 开始 Rules revision，不恢复 Values：它要求目标
Record 有 `active` phase 的 Round，发布一条新的单调 revision（`operation: reset` + `roundId` +
`restoredFromRevision`，保留当前序号高水位）并立即物化，规则及其元数据已等于起始 revision 时返回 `changed:false`（高水位保留不影响此判断）。
`rules rebuild` 只在 running 且无 active Round 时执行；停止态使用现有 start/rebuild 路径。

stop/abort/kill 续接“终态已写、指针未清”时沿用已提交事实，先幂等补齐 Record 计数器再清指针；终态分类冲突仍拒绝，不放宽账本校验。`record remove` 的历史 `--force` 保护不变。

Round ready 只表示规则激活完成。停止 Round 不 drain 流量、不释放一个不存在的 capture Store，也不自动结束观察者。

`rules reset --record` 的 no-op 仍先收敛 pending 并检查 drift；物化失败后重试同一 desired，不新增 revision。外部改写返回 `MANAGED_RULES_DIRTY`，不覆盖漂移。

### 1.2.1 Profile（ADR 0021 R46）

```text
w2x profile create <level>/<name>
w2x profile remove <level>/<name> [--force]
w2x profile list
w2x profile show <level>/<name>
w2x profile save <level>/<name> [--merge]
```

`rules add/update/remove/clear/apply/list/show`、`values add/update/remove/list/show` 支持
`--profile global/<name>` / `project/<name>`，与 `--record` 互斥；不写层级或空值是 usage 错误。
`rules reset/rebuild` 不接受。profile 编辑只写文件，不读 W2X_SESSION/attachment，不触碰 Session、
诊断日志或 Whistle；目标必须显式 create，缺失为 `PROFILE_NOT_FOUND`。

全局目录 `<HOME>/.w2x/profiles/`；项目从 cwd realpath 向根查找最近的 `.w2x/profiles/`，跳过 HOME
本身但不停止向上查找。create/save 找不到项目目录时在 cwd 新建（cwd=HOME 则拒绝）。
文件严格 UTF-8/JSON/schemaVersion 1、重复 key/未知字段拒绝，数组位置即规则写入顺序；默认 priority 500。
读写文件 4 MiB 上限、Rule/Value domain 上限不变，前缀后的 Rule name 最长 64。

`profile save` 正常解析 Session、导出 Session scope 一致快照（不含 Record），默认替换、缺失创建；
merge 同名覆盖但保留原规则位置，新项追加。按来源排除注入 Rule/Value（包括编辑后保留来源的项），不按名字猜测。
session new 已支持快照注入，规则分层、retry 冲突及已确认的规则编辑/恢复语义见 [profile.md §6](profile.md#6-session-new-注入排序与快照)。

所有 `profile.*` dataVersion 1；list 为可收集 stream，item 是
`level/name/profile/path/ruleCount/valueCount/digest`；show 为 unary，data 是
`level/name/profile/path/digest/rules:[{name,value,priority}]/values:[{name,value,bytes}]`；
create/remove/save 返回 `changed/level/name/profile/path/digest`，正常 remove 用删除前摘要；
`remove --force` 仅删除当前用户拥有的安全普通文件中的损坏内容，回执为 invalid:true、无 digest。
show 规则按 priority 降序、数组顺序，Values 按名字；list 按 global/project、名字排序，坏文件整体失败。
list 的 maxItems/maxBytes/itemBytes 为 256 / 4 MiB / 64 KiB。

rules/values 的新 profile scope 输出 `scope:"profile"/profile/path/digest`，不含 revision/updatedAt，
规则 item 有 priority、无 layer；Value 的单值摘要叫 `valueDigest`，`digest` 固定为整份 profile 摘要，
reference 指未来注入后的 Session key。原 Session/Record 字段不变、既有 descriptor 不升版。
内容未变 `changed:false`，不重写文件。文件锁只放 .w2x 状态目录，按 canonical 文件路径 sha256 派生，
读改写在锁内完成。文件锁忙与 Rules/Record 一样直接返回 `SESSION_LOCKED`（operational / 1，
可重试、profile 文案），保留 `reasonCode`/`waitedMs` 并给出 level/name/path，不再包装为
`PROFILE_IO_FAILED`；取消及非 busy 锁失败不变。读取允许 0644 等只读开放权限，只拒绝 group/other 可写；新文件仍 0600。损坏错误给出 remove --force
恢复 hint，但符号链接/目录/非当前用户所有的文件不能借 force 删除。完整输出、错误、锁与 WP3 边界见 [profile.md](profile.md)。

### 1.3 Traffic

**实现状态**：`traffic search`、`traffic wait`、`traffic detail` 与 `traffic replay` 已实现并注册
（`internal/commands/traffic`，Composer 适配器在 `internal/whistle/composer`，descriptor
`traffic.search` / `traffic.wait` / `traffic.detail` / `traffic.replay`，都是 `dataVersion: 2`）。
`traffic wait` 是观察 stream（默认 NDJSON、准备完成后才写 start/ready），其余三个的格式默认值不变。

- `search` 是可收集 stream：默认 `summary` 投影、有界 top-N（`startedAt DESC`、`trafficId` 降序
  tie-break）、URL 下推、5s 过滤预算、summary 计数/下推/读取字节/source/completeness/filterDiagnostics
  与三种输出格式；聚合 warning 走 envelope / NDJSON `end` 帧，completeness/warning 口径是入选 top-N 的
  matched 集合。
- `wait` 是观察 stream：准备阶段（过滤语法 → Session 准入 → 起点探针 → 身份固定 → 观察者状态文件）
  成功后才写 start/ready，只看 ready 之后的新请求；成功收齐或 timeout 都以成功 end 结束（exit 0），
  Session 被 stop/kill/重启时以唯一 failed end 结束（R29）。traffic item 流式交付并带 `observation`。
- `detail` 是 unary：默认投影 `summary/timing/req.headers/res.headers/rules`（不读正文），显式
  `--select` 完全替换默认；找不到 ID 是 `TRAFFIC_NOT_FOUND`，读取期间换代是 `SESSION_CHANGED`。
- `replay` 是 unary：经 Session 自己的 Whistle Composer 重放一条保留请求，默认投影
  `res.headers/res.body`；发送前校验请求完整性与 Session 同代身份，POST 之后无法证明结果时返回
  `REPLAY_EFFECT_UNKNOWN`（`recoveryRequired:true`，不自动重试）。`--no-wait` 只返回 dispatch ack，
  不能与 `--select` 同时使用（`REPLAY_SELECT_REQUIRES_WAIT`）。
- 四个 leaf 由 `traffic.Modules` 一次性注册，共用同一个源层端口与准入链；`--round` 一律
  `TRAFFIC_ROUND_UNSUPPORTED`（usage，exit 2，先于其它校验）。

契约见 [traffic-commands.md](traffic-commands.md)。它们共用的源层（目标解析、准入、按边界扫描、按 ID
读取、source DTO、过滤器接线）见 [traffic-source.md](traffic-source.md)；规范化/投影与过滤分别在
[traffic-model.md](traffic-model.md) 与 [traffic-filter.md](traffic-filter.md)。

随包 skill 已按实际命令面定稿（检查点 5）：`--new` 已删除，ready 帧与 `kill -TERM` 取消写进前置流程，
Round 段落是“规则激活账本、不拥有流量、`--round` 一律 usage 拒绝”，过滤正则差异拆到
`references/filter-regex.md`，数据源与生命周期限制集中在 `references/commands.md` 的「数据源与生命周期约束」，
personal 才有的 feedback 指引只在覆盖层（见 §1.4/§1.5）。

```text
w2x traffic search [filter] [--select <field> ...] [--limit <count>]
w2x traffic detail <traffic-id> [--select <field> ...]
w2x traffic wait <filter> [--select <field> ...] [--count <count>]
                       [--timeout <duration>]
w2x traffic replay <traffic-id> [--select <field> ...] [--no-wait]
```

| 项目                   | 契约                                                                                                            |
| ---------------------- | --------------------------------------------------------------------------------------------------------------- |
| search limit           | 默认 50，1–500，沿用严格十进制校验                                                                              |
| wait count             | 默认 1，1–500，distinct 目标，不重复计数更新                                                                    |
| wait timeout           | 默认 30s，正整数 `s/m/h`，1s–24h；从 ready 后的观察阶段计时，初始化另有有界预算，不因匹配到目标重新申请整段预算 |
| wait `--new`           | 删除（ADR 0019 R35）；观察只看 ready 之后的新请求，传 `--new` 按未知参数报 usage、exit 2                        |
| search/wait 默认投影   | `summary`                                                                                                       |
| detail 默认投影        | `summary/timing/req.headers/res.headers/rules`，不默认 body                                                     |
| 显式 select            | 替换默认项，保留顺序并首次去重                                                                                  |
| replay 投影            | 沿用 `summary/res.headers/res.body` 范围，默认后两者；`--no-wait` 不可同时 select                               |
| 所有 Traffic `--round` | 明确 `TRAFFIC_ROUND_UNSUPPORTED` / usage / exit 2，不回退 Session，不返回假空集合                               |

过滤语义（[ADR 0021 R48](adr/0021-profile-priority-exact-filter.md)，search/wait 共用）：

- `m:` 非正则 pattern 按 HTTP method token（RFC 9110 tchar）不分大小写完全相等比较，例如
  `m:post`、`m:get,post`；不再用子串，`m:pos` 不匹配 POST。
- `s:` 非正则 pattern 每项为三位数字（首位 1–9），或 `Nxx`（N 为 1–9、x 不分大小写，匹配
  N00–N99），例如 `s:500`、`s:5xx`、`s:500,502`、`s:4xx,500`。
- 逗号分隔多项，任一项匹配即真；不允许空项或空白，引号 pattern 也必须遵循此文法。
  `s:50`、`s:5`、`m:`、`m:get,`、`m:"po st"` 等报 `FILTER_SYNTAX_INVALID`（usage / exit 2），
  details 带 `field`（`method`/`status`）、`value`、`expected`（期望写法）。
- `/正则/` 语义不变；method/status 缺失仍判 unknown，`aborted`/`captureError` 等非数字状态经
  规范化后同样是 unknown。URL 下推仍只取 url/domain 子串，`m:`/`s:` 不参与下推。

Replay 需要请求事实完整和明确授权。不能使用元信息省正文响应或历史长度记账重建请求；effect-unknown 不自动重试，取消后也不声称请求必然未发送。

### 1.4 Skills

```text
w2x skills get [--file <relative-markdown-path>] [--format json|text]
```

默认 `SKILL.md`，JSON data 保留 `skill/file/content/references`。只读内嵌 allowlist，不依赖 cwd、Session、Whistle 或网络，不写 Agent 配置；拒绝路径逃逸和未打包的 reference。

公共正则文档 `references/filter-regex.md` 两版都有；feedback reference（`references/feedback.md`）和提交指引仅
personal。原混合迁移文档 `regex-and-feedback.md` 已按 flavor 拆分并删除，distribution 不再携带任何 feedback 文案。

**实现状态**：`skills get` 已实现并注册（`internal/commands/skills`，descriptor `skills.get`、`dataVersion: 1`、unary）。文档由仓库根包 `w2x/skills` 用 `go:embed` 编进二进制：公共正文只有一份
`skills/use-w2x/`，personal 覆盖层是 `skills/personal/use-w2x/` 下的新增文件（`references/feedback.md`
进入 `data.references`，`SKILL.append.md` 追加到 `SKILL.md` 末尾），由带 `//go:build personal` 的文件嵌入，
distribution 产物里没有这些字节（覆盖层说明见 [flavor.md](flavor.md) §7）。

- 允许路径只有 `SKILL.md` 与 `references/` 下以 `.md` 结尾的相对路径；反斜杠、NUL、空段、`.`、`..` 按
  `SKILL_FILE_INVALID`（usage、exit 2）拒绝。`--file=` 是显式空值，同样按非法路径拒绝，不退回默认文档。
- 不在嵌入清单 → `SKILL_READ_FAILED`（operational、exit 1，`details {file, reasonCode:"ENOENT"}`，不回显安装
  路径或底层错误文本）；单份文档超过 1 MiB → `SKILL_FILE_UNSAFE`（operational、exit 1）。distribution 读
  `references/feedback.md` 与读任意不存在的文档走同一条分支，错误除回显的请求路径外逐字相同。
- `text` 输出正文原文；`data.references` 按字典序排序，可以直接当作下一次 `--file` 的候选。unary 命令拒绝
  NDJSON（`CLI_FORMAT_UNSUPPORTED`、exit 2）。
- 正文按实际命令面编写；`references/commands.md` 的「数据源与生命周期约束」集中说明
  缓存、观察起点、Round 与锁等待限制。`cmd/w2x` 的文档一致性测试把代码块里的
  `w2x <group> <leaf> --flag` 调用与真实 `spec()` 命令树比对，两种 flavor 各跑一次，白名单为空。

#### `skills install`：全局或项目级发现入口

```text
w2x skills install [--agent <id> ...] [--project] [--format json|text]
```

descriptor `skills.install`、`dataVersion: 1`、unary，两种 flavor 都注册。不设默认 Agent：
未传 `--agent` 且 stdin/stderr 都是终端时，交给上游交互选择 Agent、范围并确认；上游探测到恰好一个
Agent 时会直接选用它而跳过 Agent 多选，其他情况下使用上游选择界面（包含其 universal Agent 规则）。否则按
`SKILL_AGENT_REQUIRED`（usage / 2）拒绝。终端判定使用平台 termios ioctl，stdin 和 stderr 都必须支持终端属性读取；
`/dev/null`、普通文件、管道或关闭的 fd 在预检/写盘前拒绝，stdout 可重定向。
显式 `--agent` 走非交互安装，可重复、保序去重，不接受空值、别名、通配符、大小写变体或逗号列表。
显式 ID 清单来自 skills CLI 1.7.4 的 `agents` 表，只校验 ID，不复制 Agent 目录逻辑。
上游把非法 ID 和安装失败都报 exit 1，因此在联网和写盘前校验更简单可靠。
上游仅支持项目安装的 ID（如 `eve`、`promptscript`）仍是有效 ID，但 global 安装会报 operational 错误。
显式 Agent 默认全局安装；`--project` 改装进 cwd，不向上找仓库根。`--project` 不带 `--agent` 按
`SKILL_SCOPE_INVALID`（usage / 2）拒绝：上游没有固定 project 同时交互选择 Agent 的参数。
不提供 uninstall/update/list 子命令。

薄入口的 `name`、`description` 直接取当前 flavor 内嵌 `SKILL.md` 的单行 frontmatter scalar，正文只有一个
固定中文模板：先查 `command -v w2x`，再读 `w2x skills get --format text` 和所需 reference。
没有 w2x 或报 unknown command 时请用户安装或升级，不猜命令。不复制完整指南、references 或 personal 追加节。

执行与边界：

- 与 `setup` 共用 PATH 查找和 Node 版本解析；要求 Node >=22.20.0 及 npx，不满足就失败，不调用 npx。
- 在私有 0700 临时目录写 `use-w2x/SKILL.md`（0600），不经 shell，执行
  `npx --yes skills@1.7.4 add <临时目录> --global --agent <ids...> --skill use-w2x --yes --json`。
  `--project` 时去掉 `--global`；子进程 cwd 始终为调用方 cwd。`--json` 使上游在部分失败时返回非零。
- 交互执行 `npx --yes skills@1.7.4 add <临时目录> --skill use-w2x`，不传 skills 的
  `--yes`、`--json`、`--agent` 或 `--global`。stdin 接调用方 stdin，两条输出流都转发至 w2x stderr，
  同时有界采集尾部以识别固定版本的 `Installation cancelled` 和 spinner 的 `◇  Canceled`
  （包括 ANSI 覆盖旧帧、ASCII 的 `o`/`x` 回执）；后者可能由上游吞掉 Ctrl-C 后 exit 0 产生。
  上游 exit 130 也属于取消回执，不把其他信号退出一概视为取消。
  只有 w2x 自身收到中断（Runner 的 `Interrupted`）或父 context 已结束时不再运行 list 核对。
  其余情况先核对安装结果，不能仅凭上游取消回执认定 use-w2x 未安装。
  取消错误提示可能已有部分 Agent 文件写入，不宣称安装未发生，不自动回滚或重试。
  调用交互 add 前，w2x 代用户关闭可选 `find-skills` 的一次性提示，效果等同在上游提示里选 No，
  不安装 find-skills；这是全局持久偏好，也影响之后直接运行 skills CLI。非交互路径自带 `--yes`，不改偏好。
  lock 无法安全更新时照常安装并在成功回执附 `SKILL_FIND_SKILLS_PROMPT_WARNING`，提示仍可能出现；
  w2x 等全部交互结束后再核对。
  独立进程组交接控制终端前台权限，退出后恢复前台组与 termios，保留取消时整组收尾的保护。
  恢复窗口临时忽略 SIGTTOU（仅捕获仍可能因孤立后台组返回 EIO），结束后保留原 ignored/default 状态。
- 交互 add 结束后，除上述 w2x 自身中断/父 context 结束外，不论退出码或取消/失败回执，均有界执行
  `list --json` 和 `list -g --json`；要求唯一条目 `name=use-w2x`、`sourceType=local`、source 规范化后
  等于本次临时源，且有 Agent。核对成功即按成功返回，照常清理项目 lock；若 add 非零退出或输出含取消回执、
  `Installation failed` 失败回执，则加 `SKILL_INSTALLER_REPORTED_ERROR` warning，说明 use-w2x 已安装，
  但 skills CLI 随后报告错误或取消（例如可选后续步骤失败），请查看上面的 skills CLI 输出，不推断具体步骤。
  核对不到唯一匹配时，有取消回执则报 `CLI_COMMAND_CANCELLED`，否则沿用安装失败分类。
  核对命令自身失败或 JSON 非法优先报 verify 阶段错误，不改报取消。
  回执报告实际范围；`list` 的 Agent 显示名原样放入 `agentDisplayNames`，不冒充 ID。
- 终端交互 add 及其两次 list 核对的子进程环境，移除固定版 `@vercel/detect-agent` 读取的全部 18 个检测变量
  （如 `AI_AGENT`、`CLAUDECODE`、`CODEX_*`、`CURSOR_*`；精确清单及包内来源见 `internal/skillinstall/agents.go`），
  防止上游覆盖用户选择、强制 yes/当前 Agent。按完整变量名过滤，包括重复项；不修改 w2x 自身环境、Node 预检
  或显式 `--agent` 路径的环境，也不删除 `CLAUDE_CONFIG_DIR` 等安装路径覆盖。
  **限制**：上游还探测 `/opt/.devin` 文件，无法用环境清理抑制；存在时仍可能直接按非交互方式安装。
  需要确定目标时使用显式 `--agent` 和范围参数，不假设任何环境都能保证上游显示选择界面。
- 外部运行时依赖是 MIT 的 `skills@1.7.4`，不新增 Go 依赖；npx 可能联网下载该包及 npm 运行依赖。
  固定覆盖子进程环境中的 `DISABLE_TELEMETRY=1`、`DO_NOT_TRACK=1`，无开启开关；同时关闭安全审计请求。
- skills CLI 管理目录、symlink 和 lock；除交互前关闭一次性提示外，w2x 只在项目安装成功后删除本次临时源的失效记录（见下）。
  1.7.4 实测默认 symlink 模式将源**复制**至
  `<HOME>/.agents/skills/use-w2x`，Codex 直接使用该 canonical 目录，Claude Code 链接到它，不指回临时源；
  因此不传 `--copy`。上游环境覆盖（如 `CLAUDE_CONFIG_DIR`）仍生效，w2x 不推导其路径。
- global lock 默认为 `<HOME>/.agents/.skill-lock.json`（version 3），设置 `XDG_STATE_HOME` 时为
  `<XDG_STATE_HOME>/skills/.skill-lock.json`。local source 记录保留已删除的临时目录；不靠上游 update
  更新入口，改用当前二进制重跑 `w2x skills install`。w2x 不清理 global lock 的安装记录。
  交互前只把 `dismissed.findSkillsPrompt` 设为 true；已经为 true 时完全不写文件。路径变量从注入的
  `Deps.Env` 取（相对 XDG 路径按调用方 cwd 解析），不读进程全局环境来覆盖它。
  skills@1.7.4 的空 lock 是 `{version:3, skills:{}, dismissed:{}}`；readSkillLock 接受 version>=3，
  小于 3 或缺失版本时会丢弃重建。w2x 遇到这类已有文件只警告、不升级版本；坏 JSON/重复键、无效结构、
  symlink、读写失败同样只警告，不擅自重建。其他 skills、dismissed 键、lastSelectedAgents、未知字段和
  版本/数值字面量都保留。已有文件用 `AtomicRewriteConfigFileGuarded` 原子重写、保留普通权限位，
  发布前复核原文和权限，已观察到并发改写就不覆盖；这不是上游参与的跨进程事务。
  缺文件时使用上游空 lock 形状并加本次 dismissal，在私有 staging 目录内按上游 writeFile 的
  `0666 & umask` 创建、fsync 后 no-replace rename，再同步父目录；不覆盖并发创建的文件。
  warning details.file 固定 `.skill-lock.json`，reason 为
  `home-unavailable/read-failed/invalid/unsupported-version/prepare-failed/changed/write-failed/durability-unknown`；
  最后一种不宣称 rename 未发生。
  上游可覆盖已有同名 skill，不自动备份。
- 项目安装的 canonical 副本在 `<cwd>/.agents/skills/use-w2x`，Agent 链接及 `skills-lock.json` 都按 cwd。
  成功并核对完成后，仅当 `skills["use-w2x"]` 为 `sourceType=local` 且 source 规范化后指向本次临时源时，
  删除该条目。其他条目、未知字段、顶层字段与数值字面量保留；格式沿用上游两空格缩进、末尾换行。
  上游 `removeSkillFromLocalLock` 即使删除最后一条也写回，故这里同样保留 `skills:{}` 文件。
  复用安全原子写（0600 temp，完整写入后在 fd 上保留原文件普通权限位，再 fsync、rename），
  例如 0644 保持 0644、0600 保持 0600，不保留特殊权限位。不跟随文件 symlink，读取上限 8 MiB；
  发布前核对原文和权限，已观察到并发改写或权限改变则不覆盖。这不是上游参与的跨进程事务。
  文件缺失、JSON/结构非法、条目缺失或来源不匹配、读写失败均不改变安装成功判定，返回
  `SKILL_PROJECT_LOCK_CLEANUP_WARNING`，details 含 `file` 与 `reason`：
  `missing/invalid/entry-missing/source-mismatch/read-failed/changed/write-failed/durability-unknown`。
  最后一种表示 rename 已生效但目录同步失败，不宣称文件未变；其余不匹配/解析/读取错误不改原文件。
- `Limits` 默认非交互总超时 3 分钟（含 Node 预检）；交互前预检与结束后核对各有 3 分钟预算，
  用户交互不套总超时。公开诊断尾部 4096 字节。取消/超时结束本次进程组并等待 npx 退出，再清理临时源。
  失败可能已写部分 Agent 目录，不自动重试、回滚或删除上游资源。
- 子进程 stdout/stderr 分别只采集最后 64 KiB，不写 w2x stdout；交互输出另转发 stderr。
  非交互 `--json` 仍有前置日志，解析最后的 JSON 数组，要求唯一 `use-w2x` 为 `installed` 且范围匹配。
  上游只返回 canonical 路径和 Agent 显示名，没有可靠的逐 Agent 目标路径，回执不报路径。
- 失败 details 的 `outputTail` 先去控制序列、URL、凭据行和环境值，再截断尾部；不回显底层 Go error 或环境转储。
  这不是任意自由文本无敏感信息的保证。

成功 JSON data 示例：

```json
{"skill":"use-w2x","agents":["claude-code","codex"],"scope":"global","cwd":"<cwd>","skillsCliVersion":"1.7.4"}
```

交互回执不含 `agents`，改为 `agentDisplayNames:["Claude Code","Codex"]`。该字段原样取自
`skills list --json` 的 `agents`：只列出上游当时探测为已安装、且能看到该 skill 的 Agent 显示名，
是可见性快照，不等于用户在界面里勾选的集合，也不等于上游写入或共享目录覆盖的全部目标。
例如 universal 目录实际覆盖 14 个 Agent 时，回执仍可能只有 `["Codex"]`；不能据此判断其余 Agent 未选择或未安装。
两种路径都返回 `scope` 和 `cwd`（核对与项目写入使用的当前目录）。
text 输出一行 `Installed use-w2x for <agents> (<scope>, cwd: <cwd>; skills CLI 1.7.4).`；交互 text 所列名称也只是上述快照，不是目标全集。
上游错误/取消与项目 lock 清理 warning 放在 envelope 的 `warnings`（不在 data），可同时出现；
text 在成功行后追加 `Warning [code]: message`。
失败沿用框架 stderr envelope，stdout 为空；交互提示可能已写 stderr。NDJSON 按 `CLI_FORMAT_UNSUPPORTED`（usage / 2）拒绝。

| code | 类别/退出 | 含义 |
| --- | --- | --- |
| `SKILL_AGENT_INVALID` | usage / 2 | ID 不在 1.7.4 清单；不回显非法输入 |
| `SKILL_AGENT_REQUIRED` | usage / 2 | 非终端未指定 Agent；hint 给出重复 `--agent` 示例 |
| `SKILL_SCOPE_INVALID` | usage / 2 | `--project` 未显式指定 `--agent` |
| `SKILL_INSTALLER_UNAVAILABLE` | operational / 1 | npx 缺失、Node 缺失/不可读/低于要求；hint 提示安装 Node/npm |
| `SKILL_INSTALL_FAILED` | operational / 1 | `stage` 为 document/prepare/npx/result/verify-project/verify-global/verify-result/cleanup；非零退出带 `exitCode`，可用时带脱敏 `outputTail` |
| `SKILL_INSTALL_TIMEOUT` | operational / 1 | 安装预算耗尽；可用时带 `outputTail`；部分目录可能已写入 |
| `CLI_COMMAND_CANCELLED` | operational / 1 | w2x 自身中断/调用方取消，或上游取消回执且核对不到唯一匹配；可能已部分写入，不自动撤销安装 |
| `SKILL_INSTALLER_REPORTED_ERROR` | warning / 0 | 已核对 use-w2x 安装成功，但 skills CLI 随后报告错误或取消；查看上游输出，项目 lock 仍照常清理 |
| `SKILL_PROJECT_LOCK_CLEANUP_WARNING` | warning / 0 | 安装成功，但项目 lock 清理无法确认；`details` 含 `file`、`reason`，见上述清理边界 |

卸载交给上游：全局 `npx skills@1.7.4 remove use-w2x -g`；项目级在安装目录执行，去掉 `-g`
（非交互加 `-y`）。直接调用上游时，如需关闭遥测，
须自行设置上述两个环境变量。

### 1.5 personal Feedback

**实现状态**：已实现（personal 产物）。schema、严格校验、预算锁与原子写见
`internal/feedback`，flag 适配与回执见 `internal/commands/feedback`；只在 personal 的
`withFlavorModules` 里注册。字段表、上限、错误语义与脱敏要求见 [feedback.md](feedback.md)；
personal skill 的命令指引、字段表（含 `command`/`impact`）与脱敏要求见
`skills/personal/use-w2x/references/feedback.md`，distribution 产物里没有这些字节。

```text
w2x feedback --file <path|->
```

`-` 表示 stdin，避免为了反馈向业务项目写临时文件。最小输入示意：

```json
{
  "type": "missing-feature",
  "summary": "需要匹配两段相同文本",
  "expected": "能够表达此过滤条件",
  "actual": "Go 正则不支持反向引用",
  "reproduction": "合成例子：([a-z]+)-\\1",
  "errorCode": "FILTER_REGEX_UNSUPPORTED"
}
```

- descriptor `feedback.submit`，`dataVersion: 1`，unary；根级命令，不接受位置参数。缺少 `--file` 是
  `FEEDBACK_INPUT_INVALID`（usage，exit 2）。
- type 为 `missing-feature/problem/workflow`；summary、expected、actual 必填，reproduction/errorCode/sessionId/command/impact 可选（ADR 0020 R38）。`command` 是 Agent 自己填写并脱敏的完整命令行，`impact` 写影响了任务的哪一步。未知字段报 usage 错误，原始附件不透传。
- 输入上限 16 KiB，严格 UTF-8 与严格 JSON：重复 key、未知字段、类型不符、尾随内容、空文档都拒绝；`null` 按缺失处理，可选字段出现时不能为空。字段字符上限：summary 200、expected 1000、actual 1000、reproduction 4000、errorCode 100、command 4096、impact 1000；sessionId 是小写 UUID v4 语法。
- 校验失败统一 `FEEDBACK_INPUT_INVALID`（usage，exit 2），details 只有 `field`、`reason` 与上限，不回显字段取值、文件路径或正文。
- 版本、flavor、时间、feedbackId 由 CLI 添加（记录里还有 `schemaVersion: 1`）。SessionId 是报告上下文，不需要该会话仍存在，也不因此读取它的流量或配置。
- 记录写在 `<HOME>/.w2x/personal/feedback/<feedbackId>.json`：目录 0700、文件 0600，原子写（临时文件 + rename），已有反馈不修改、不轮转、不删除。单条上限 16 KiB、累计存储预算 16 MiB，作为内部默认而非新增公开配置面；达到预算报 `FEEDBACK_STORE_FULL`（operational，exit 1），不静默删除主动反馈。
- 预算检查与写入在 `feedback-budget` 锁的同一持有期内完成；进入预算锁前先经该锁资源的通用跨进程排队闸门（`locks/.gates/<sha256>.gate`，`flock`）排队，避免多进程同时发布 pending artifact 互相撤回。等闸门与等锁共享通用 10 秒有界预算，超时报 `FEEDBACK_WRITE_FAILED`（`reason=LOCK_BUSY`，`lockReason`/`waitedMs` 给出细节），不无限等待。写成功但锁释放未确认时回执仍成功并附 `FEEDBACK_LOCK_RELEASE_FAILED` warning。
- 不提供未要求的反馈列表、导出、清空、远端上传等命令；回执返回实际本地存储位置，后续按需汇总。
- 成功返回 `feedbackId/stored/path`，保存失败 exit 1 且没有回执，不声称已收集；反馈提交结果与原测试结果分开。其他存储失败是 `FEEDBACK_WRITE_FAILED`（operational，exit 1）。
- 禁止提交原始凭据、个人信息、完整请求/响应/transcript；CLI 不自动抓取 argv，完整命令只能由 Agent 填进可选的 `command` 字段，填写前把凭据、token、Cookie、签名参数替换成 `<redacted>`（ADR 0020 R38）。Agent 先最小化并脱敏；自动检查不能被宣传为能保证任意文本无敏感内容。
- distribution 实际调用该命令必须是未注册命令，不能仅隐藏 help：命令树里没有它，实际调用 usage、exit 2、stdout 为空、不创建 personal 目录；`cmd/w2x` 有对应负向测试。

### 1.6 Setup

```text
w2x setup [--format json|text] [--pretty]
```

descriptor `setup`、dataVersion 1、unary；没有位置参数和命令专属 flag。它把支持矩阵内的 Whistle（首版为
Whistle 2.10.9 + starting 8.0.3）装进 w2x 私有目录，然后报告最终解析到的安装。命令面其余部分（session、
record、rules、values、traffic 等）仍按各自章节实现，不在本节范围内。

- 安装位置：`<home>/.w2x/runtime/whistle/<version>/`，里面是一份 npm 工程（内嵌 `package.json` +
  `package-lock.json`，全部传递依赖钉死），实际包目录是其中的 `node_modules/whistle`。不写全局 npm
  prefix、不改 PATH、不动用户已有的 `w2`、`~/.WhistleAppData`，不改动其他 Session 或用户数据。
- 安装流程：同级临时目录执行 `npm ci --ignore-scripts --no-audit --no-fund` → 校验 Whistle 版本、
  starting 版本和 `bin.w2` → 原子 rename。目标目录已存在且校验通过时什么都不做（`changed:false`）。
- 并发：不引入锁。两个 `setup` 各自装进自己的临时目录，先 rename 成功的那份生效；失败方校验已存在的
  那份通过后清理自己的临时目录并返回 `changed:false`。因此目标目录要么不存在，要么是一份完整安装。
- 失败与取消：终止 npm 子进程并等它退出后删除临时目录，不留下半个目标目录。取消仍是
  `CLI_COMMAND_CANCELLED`（exit 1），不伪装成安装失败。
- registry：lockfile 的 `resolved` 一律写公共 `https://registry.npmjs.org/`；安装时沿用调用者自己的
  npm registry 配置，不在仓库或运行逻辑中硬编码镜像。`--ignore-scripts` 的依据是当前依赖树没有
  `preinstall/install/postinstall` 脚本、没有 `binding.gyp`、没有 `*.node`。
- 已存在的私有目录校验不通过时报 `WHISTLE_INSTALL_FAILED`（stage `verify`），不自动覆盖或删除；需要用户
  自己移除该目录后重试。
- Node 不由 w2x 安装：只从 PATH 找 `node`，取 realpath 和版本并校验它满足 Whistle 的 `engines.node`
  下限。`WHISTLE_PATH` 为空时数据根用 `~/.WhistleAppData`，支持 `~/` 前缀。

成功 data：

```json
{
  "changed": true,
  "whistle": {
    "version": "2.10.9",
    "startingVersion": "8.0.3",
    "packageRoot": "<managed 包目录>",
    "cliEntry": "<bin.w2 的 realpath>",
    "source": "managed"
  },
  "node": { "executable": "<node realpath>", "version": "24.10.0" }
}
```

`source` 为 `managed`（w2x 私有目录）或 `path`（PATH 上的 `w2`）；`changed` 只在本次调用真正发布了新安装时
为 true。text 格式是若干 `key: value` 行：`changed`、`whistle`、`packageRoot`、`cliEntry`、`node`。

解析顺序（`setup` 之后的其他命令复用同一规则）：w2x 私有目录里支持矩阵内的版本 → PATH 上版本在矩阵内的
`w2` → 失败。找到候选但元数据、`bin.w2`、starting 契约或版本不符时直接失败，不回退到下一个来源，避免
静默换一个运行时。

| code                            | 类别/退出       | 含义与 details                                                             |
| ------------------------------- | --------------- | -------------------------------------------------------------------------- |
| `WHISTLE_NOT_INSTALLED`         | operational / 1 | 私有目录和 PATH 都没有可用 Whistle；hint 指向 `w2x setup`                  |
| `WHISTLE_VERSION_UNSUPPORTED`   | operational / 1 | 找到的版本不在矩阵；`details.version` 为实际版本，同样 hint 到 setup       |
| `WHISTLE_API_INCOMPATIBLE`      | operational / 1 | starting 版本不符（`details.startingVersion`）；或 `engines.node` 无法解析 |
| `WHISTLE_EXECUTABLE_NOT_FOUND`  | operational / 1 | 元数据、`bin.w2`、主入口或 starting 元数据不可信；`details.path`           |
| `WHISTLE_ARGV_PATH_UNSUPPORTED` | operational / 1 | macOS 上 Node/Whistle 路径含 argv 无法校验的字符；`details.path`           |
| `NODE_NOT_FOUND`                | operational / 1 | PATH 上没有 `node`，或版本读不出来                                         |
| `NODE_VERSION_UNSUPPORTED`      | operational / 1 | Node 低于 Whistle 要求；`details.version` 与 `required`                    |
| `WHISTLE_INSTALL_FAILED`        | operational / 1 | 安装失败；`details.stage` 见下，npm 非零退出时带 `details.exitCode`        |
| `WHISTLE_HOME_INVALID`          | operational / 1 | 取不到可用的 home 目录（空或相对路径），无法确定私有目录与默认数据根       |

`WHISTLE_INSTALL_FAILED` 的 `details.stage` 取值为 `prepare`（写 npm 工程/创建目录）、`npm-not-found`、
`npm-ci`（npm 非零退出，带 `details.exitCode`）、`verify`（装出来的版本或 `bin.w2` 不符，带
`details.reason`）和 `rename`（并发目标无效或发布失败）。

错误 hint 走 envelope 顶层的 `hints` 数组，沿用框架合同，不塞进 `error` 对象。`setup` 不做版本升级、
卸载或旧目录清理，也不启动 Whistle、不创建 Session。以上环境事实（Node/Whistle 路径与版本、数据根）会被
后续 Session 创建冻结进运行身份，所以 `setup` 不提供 `--force` 之类的绕过校验开关。

## 2. 输出格式与版本

### 2.1 沿用框架合同

- 保留通用 envelope/NDJSON `start/item/end/error`，`protocolVersion:1`。
- 普通命令保持 `--format > W2X_FORMAT > json`，`--pretty` 仅 JSON。
- exit 0：成功/help/version/正常观察 timeout 事实；exit 1：operational/internal/output/cancellation；exit 2：usage/parse/不支持格式/JSON 聚合超限。
- 只允许有限、安全的 JSON 值；大整数 ID 用字符串，不输出 NaN/Infinity，不无限序列化后才检查上限。
- 日志不进入 stdout；错误保留稳定 code/category 和必要安全上下文。typed hints 不拼接执行 shell，不回显敏感原 argv。

### 2.1.1 共享输出与失败边界

- envelope/event 均带 `protocolVersion: 1` 与命令 descriptor（分发前失败可为 null）；稳定 error
  使用 `category/code/message/details`，未知错误转固定内部错误，不序列化原始 stack 或底层对象。
  warning/hint 进入独立数组，hint 的 command 是结构化 argv，不是待执行的 shell 字符串；只引用
  已注册的真实命令，参数用不可变 UUID 或本次已校验作用域构造。
- JSON 成功写 stdout，未开始 stream 的错误写 stderr；已开始 NDJSON 的错误只用唯一 failed end，
  不重复 stderr。输出端失败是 `CLI_OUTPUT_FAILED`（exit 1），不把端口错误重新解释成 usage。
- unary 支持 JSON/text，可收集 stream 支持 JSON/NDJSON/text，观察 stream 支持 NDJSON/text。
  可收集 JSON 任一 item/聚合上限失败不输出截断成功数组；单项上限在所有格式生效。各命令容量与
  生命周期投影见 [查询契约](session-query.md) §3/§5、各命令专题和 [观察协议](cli-observation-stream.md)。
- producer 返回前完成其资源收尾，stream 迭代/计数/终态由 writer 唯一负责；取消/输出失败要停止并
  收尾本命令底层工作，不遗弃仍在运行的副作用，也不自动停止 Session。已交付的 item 不改写为
  未发生；EPIPE/强制退出不保证最后一帧可送达。失败与 partial/itemStreamComplete 见观察协议。

### 2.2 观察格式的明确变化

`traffic wait` 和 `session status --wait` 是持续观察模式：

- 未显式指定 format、也没有 W2X_FORMAT 时，默认 **NDJSON**。
- 支持 NDJSON 和 text；显式 JSON（包括来自 W2X_FORMAT）返回 `CLI_FORMAT_UNSUPPORTED`，提示 `--format ndjson`。
- 不往单个 JSON envelope 前拼接 ready 行，也不向 stderr 偷塞 ready。这样不会让 Agent 以为默认调用具备实时握手，实际上却只在结束后拿到缓存结果。
- start 帧推迟到准备阶段（准入、建立起点、固定身份）完成之后：准备失败按 start 前错误处理（stderr + category 退出码，stdout 不出 start），start 之后的失败只有唯一 failed end。end meta 带 `partial`/`itemStreamComplete`，text 格式有 ready 行并在成功结束时输出 warnings/hints。SIGINT、SIGTERM 和未预先忽略的 SIGHUP 都结束为 `CLI_COMMAND_CANCELLED`、exit 1，并执行清理；nohup 继承的 SIGHUP 忽略状态保留，关闭终端不取消该命令；非交互 bash 里 `&` 启动的后台进程忽略 SIGINT，脚本取消用 `kill -TERM`。
- 这一变化仅限持续观察。普通 search/status 等格式默认不变。

### 2.3 数据版本

以下为当前 descriptor 的实际版本；数据版本以各命令的公开形状为准：

| 命令                                                      | 新 dataVersion | 原因                                                                            |
| --------------------------------------------------------- | -------------- | ------------------------------------------------------------------------------- |
| `session.new`                                             | 2              | 首次发布即无 Collector/第二缓存字段                                             |
| `session.start/stop/list/status`                          | 2              | 相同 Session DTO 变化；status 普通/--wait 使用同一个 descriptor，按输出模式区分 |
| `session.kill`                                            | 2              | 独立 KillData 的 resources 变化，不能漏掉                                       |
| `session.attach/detach`                                   | 2              | 与当前 Session 生命周期共用公开投影                                            |
| `traffic.search/wait/detail/replay`                       | 2              | Whistle cache 来源与观察语义                                                    |
| `record.status/rounds/start/stop/abort`                   | 2              | Round 改为规则激活账本                                                          |
| `rules.list/show`                                         | 2              | R47：priority/layer 与生效顺序                                                    |
| Record create/remove/list、其他 Rules、Values、Skills       | 1              | 定义命令及既有输出版本                                                          |
| `profile.create/remove/list/show/save` / `session.stats`      | 1              | 新命令                                                                         |
| `feedback.submit`                                         | 1              | personal 新命令                                                                 |

KillData 保留 changed/session/operationId/previousLifecycle/deletedAt/abortedRounds/detachedWorkspaces。resources 明确为 `process/storage/runtime/operations/config/state`（以及 `sidecars`/`workspaceBindings`）：process 只有 Whistle 及其 owned sidecars 已证明退出才完成；storage 仅本 Session 的 Whistle logical storage；`config` 覆盖 Rules/Values/Record 定义与 Rule HEAD（Round 元账本由后续包接入同一批次）。删除旧 collector/captures 字段，不能填假 deleted/absent 维持旧形状。状态枚举沿用 pending/deleted/absent/skipped；需要清理但尚未证明完成的资源不能写 skipped 伪装成功。

## 3. 观察事件协议

以下是本稿的必填字段合同。示例 ID 为占位字符串，实际生成合法 ID；示例时间/业务数据为合成值。不得因示例简化而丢掉已有 source、完整性或过滤诊断。

### 3.1 Traffic 观察数据项

| itemType | 必填字段                                                                   | 可选字段/说明                                                                                                |
| -------- | -------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------ |
| ready    | mode=traffic、observationId、sessionId、sourceEpoch、readyAt、boundaryKind | boundaryKind 为 whistle-end-id 或 empty；不公开身份 nonce                                                    |
| traffic  | traffic、observation                                                       | traffic 沿用 trafficId/source/state/completeness/selected；metadataIssues 在存在时必须带出，不受 select 隐藏 |
| summary  | summary                                                                    | 沿用嵌套 summary，不能把其字段拍平到 item 顶层                                                               |

外层 item 的 `observation` 必须包含 selectionIndex、firstMatchedAt、selectedByFilter=true、finalFilterResult（true/false/unknown）；它不替代 traffic 原有字段。

`summary` 必须包含 matched、reason（matched/timeout）、requestedCount、matchedCount、waitedMs、source、completeness、filterDiagnostics 和 stats；timeout 时可附有界 pendingTargetIds、pendingCandidateCount。matchedCount 计已交付最终结果，不是仅锁定或看见 endTime 的数量。

- `filterDiagnostics` 沿用 unknownCount 与 unknownByField，按保留的 ID/最新求值事实去重，不把同一请求的轮询次数当成不同请求。去重/诊断状态也受观察预算限制，不能无界增长或无声近似后声称精确。
- `stats` 至少区分 selectedTargets、deliveredTargets、candidateMissingBeforeTerminal、targetMissingBeforeTerminal、evictedAfterTerminal；统计只覆盖本观察，不是 Session 全量流失率。
- `source` 使用 §4 的明确形状；单条 completeness 是该记录的字段完整性，summary.completeness 是本次实际观察事实的聚合。全源覆盖另由 source.coverage 表达，不能把单条 complete=true 当作全量零遗漏。

下面展示一个普通 HTTP 500 已完整观察到的成功结果：

```jsonl
{"protocolVersion":1,"type":"start","command":{"id":"traffic.wait","dataVersion":2},"meta":{}}
{"protocolVersion":1,"type":"item","command":{"id":"traffic.wait","dataVersion":2},"index":0,"data":{"itemType":"ready","mode":"traffic","observationId":"<id>","sessionId":"<uuid>","sourceEpoch":"<incarnation>","readyAt":"2026-11-04T00:00:00.000Z","boundaryKind":"whistle-end-id"}}
{"protocolVersion":1,"type":"item","command":{"id":"traffic.wait","dataVersion":2},"index":1,"data":{"itemType":"traffic","traffic":{"trafficId":"<opaque-id>","source":{"kind":"whistle-cache","sessionId":"<uuid>","sourceEpoch":"<incarnation>","observationId":"<id>","readStartedAt":"2026-11-04T00:00:01.100Z","readEndedAt":"2026-11-04T00:00:01.110Z","coverage":{"scope":"retained-cache","continuity":"unknown","reasonCodes":["no-eviction-ledger"]}},"state":"complete","completeness":{"complete":true,"reasons":[]},"selected":{"summary":{"method":"POST","url":"https://example.test/login","status":500,"clientIp":null,"startedAt":"2026-11-04T00:00:01.000Z","endedAt":"2026-11-04T00:00:01.100Z","durationMs":100}}},"observation":{"selectionIndex":0,"firstMatchedAt":"2026-11-04T00:00:01.050Z","selectedByFilter":true,"finalFilterResult":"true"}}}
{"protocolVersion":1,"type":"item","command":{"id":"traffic.wait","dataVersion":2},"index":2,"data":{"itemType":"summary","summary":{"matched":true,"reason":"matched","requestedCount":1,"matchedCount":1,"waitedMs":1110,"source":{"kind":"whistle-cache","sessionId":"<uuid>","sourceEpoch":"<incarnation>","observationId":"<id>","readStartedAt":"2026-11-04T00:00:00.000Z","readEndedAt":"2026-11-04T00:00:01.110Z","coverage":{"scope":"retained-cache","continuity":"unknown","reasonCodes":["no-eviction-ledger"]}},"completeness":{"complete":true,"reasons":[]},"filterDiagnostics":{"unknownCount":0,"unknownByField":{}},"stats":{"selectedTargets":1,"deliveredTargets":1,"candidateMissingBeforeTerminal":0,"targetMissingBeforeTerminal":0,"evictedAfterTerminal":0}}}}
{"protocolVersion":1,"type":"end","command":{"id":"traffic.wait","dataVersion":2},"ok":true,"warnings":[],"hints":[],"meta":{"count":3,"partial":false,"itemStreamComplete":true}}
```

- ready 在初始化和边界验证完成后产生并 flush，等待动作必须真实在其后运行。不能先等完再把 ready 插进最终数组。
- 不把 nonce、collectorToken、完整表达式等秘密塞进 ready。
- 目标锁定保留旧批内 startedAt DESC/ID tie-break 选择顺序。终态 item 按可交付顺序流式发送，并带 selectionIndex；这与旧 wait 最后统一交付的顺序不同，是新流式终态协议的明确变化。每条交付后释放正文，不为排序或 count>1 聚合保留全部正文，也不把输出顺序当网络发生顺序。
- `selectedByFilter` 说明曾满足定位条件；`finalFilterResult` 单独报告最终版本 true/false/unknown，避免换请求凑预期。
- `matched` 表示收齐所需数量的目标最终结果，不是业务通过；HTTP 500/aborted 也是请求事实。
- 正常 timeout：summary 为 matched=false、reason=timeout，仍 exit 0；尚未取得终态的目标不算 completed match，可返回有界 pending ID 摘要。
- 协议 item 数包含 ready/summary，不能充当请求数。count 上限 500 时 item 预算至少包含 500 traffic + ready + summary。
- start 前错误在 stderr 输出 error；start 后只输出唯一 failed end，不再重复 stderr 终态。输出已关闭时只保证收尾与退出码，不保证最后一帧可写。

失败路径不保证成功 summary：start 后输出唯一 failed end，error 保留具体原因，meta 可携带有界观察计数及已知 source；尚未建立的起点/身份不得补造。终态 item 的已交付事实不因后续 failure 被改写成成功的整体观察。

框架侧的准备阶段、ready 计数口径、`partial`/`itemStreamComplete` 四种组合、text 注解与信号取消见
[cli-observation-stream.md](cli-observation-stream.md)。

### 3.2 健康观察数据项

`session status --wait` 使用 §1.1.1 的状态表，descriptor 为 session.status/dataVersion 2，不返回 traffic item：

| itemType | 必填字段                                                                                                                                                       |
| -------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| ready    | mode=health、observationId、sessionId、sourceEpoch、readyAt、health、warnings；health 沿用普通 status 的健康投影，不能只剩 healthy 布尔；不带 traffic boundary |
| health   | observationId、sessionId、sourceEpoch、observedAt、health、warnings；仅关键事实/警告集合变化时输出                                                             |
| summary  | 嵌套 summary，含 mode=health、observationId、sessionId、sourceEpoch、reason（session-stopped/session-killed）、waitedMs、lastHealth                            |

其后是通用 end。正常外部终止使用 summary+成功 end；故障/取消按唯一 failed end。不能把 observedAt 每次变化当健康变化刷屏，也不能把 status --wait 扩成全量流量核对。接口观察被外部停止时则以明确 cancelled/session-stopped 原因结束，不伪装取得目标结果。

## 4. 数据源与完整性

Traffic source 的必填字段为 kind=whistle-cache、sessionId、sourceEpoch、readStartedAt、readEndedAt、coverage；观察结果另有 observationId，历史查询不补造该字段。coverage 为 `{scope:"retained-cache",continuity:"unknown"或"known-gap",reasonCodes:[...]}`，不提供凭当前 API 无法证明的全源 complete 状态。

read 时间表示本工具实际读取区间，不是设备动作的精确时刻；sourceEpoch 为非敏感运行 incarnation，不是身份 nonce。健康观察使用自身 health 投影，不虚构读过某个 traffic source。

不得继续填充不存在的：Live Store revision、Round Store revision、第二缓存 age/items/bytes、Round captures complete、`saturated` 或 `terminal.store`。

保留每条请求的 state、body/headers/rules 完整性、metadata issues、warnings。请求结束不等于正文完整；元信息响应省略正文不等于源正文缺失；源缺失也不能变成空 body 允许 Replay。

现有投影 `storedBytes` 如沿用，只能表示本次可提供的正文片段字节数，不能宣称 w2x 还保存着一份可恢复的正文。不得将当次归一化/输出预算伪装成长期缓存容量。

## 5. 新增或必须明确的错误

| code（建议）                    | 类别/退出       | 含义                                                       |
| ------------------------------- | --------------- | ---------------------------------------------------------- |
| `FILTER_REGEX_UNSUPPORTED`      | usage / 2       | 确定的 Go 不支持构造；不自动判断整条表达式原本一定合法 JS  |
| `FILTER_SYNTAX_INVALID`         | usage / 2       | 其他过滤/编译语法错误，沿用既有分类                        |
| `TRAFFIC_ROUND_UNSUPPORTED`     | usage / 2       | 已移除独立 Round 流量源，不做隐式替代                      |
| `OBSERVATION_BOUNDARY_LOST`     | operational / 1 | 尚需发现目标时，不能证明继续使用原观察边界安全             |
| `OBSERVATION_CAPACITY_EXCEEDED` | operational / 1 | 有界候选/目标状态不足，不能静默丢候选                      |
| `TRAFFIC_CANDIDATE_LOST`        | operational / 1 | 仍相关候选未读到完整终态记录就消失（含仅有终态提示）；不能归为普通 timeout |
| `TRAFFIC_TARGET_LOST`           | operational / 1 | 锁定目标的最终结果尚未取得就不可读                         |
| `SESSION_TRANSITION_STALLED`    | operational / 1 | 健康等待观察到合法 stop/kill 过渡，但未在预算内收敛        |
| `SESSION_STATE_UNAVAILABLE`     | operational / 1 | 状态不可读/消失，且无可信已完成终止证据                    |
| `SESSION_RUNNING_UNHEALTHY` | operational / 1 | 在线配置的既有完整健康准入失败；能力漂移含 `WHISTLE_CAPABILITY_DRIFT` / `RULES_DISABLED`，不提交 canonical 或写 Whistle |
| `WHISTLE_CAPABILITY_UNAVAILABLE` | operational / 1 | 列表优先级或 multiple-choice 能力不满足，不自动修复全局设置 |
| `SESSION_CHANGED`               | operational / 1 | 观察期间源运行身份改变，不能混代                           |
| `CLI_COMMAND_CANCELLED`         | operational / 1 | 当前命令被取消；不等于停止 Session                         |
| `PROFILE_NAME_INVALID`         | usage / 2       | 完整 selector 或名字非法；details.profile |
| `PROFILE_NOT_FOUND`            | operational / 1 | profile/目录缺失；level/name/path/reasonCode |
| `PROFILE_EXISTS`               | operational / 1 | create 目标已存在；level/name/path/reasonCode |
| `PROFILE_SELECTOR_AMBIGUOUS`   | usage / 2 | session new 裸名两级同名；profile |
| `SESSION_PROFILE_OPTIONS_CONFLICT` | usage / 2 | 显式/自动 profile 重复；profile |
| `SESSION_PROFILE_VALUE_CONFLICT` | usage / 2 | 跨 profile 的 Value 重名；name/profiles |
| `PROFILE_FILE_INVALID`         | operational / 1 | 损坏、未知版本、路径/写权限不安全；level/name/path/reasonCode，不含正文 |
| `PROFILE_IO_FAILED`            | operational / 1 | 目录/文件或非 busy 锁失败；锁忙复用 `SESSION_LOCKED`，保留可重试语义 |
| `FEEDBACK_STORE_FULL`           | operational / 1 | 本地反馈预算已满，未保存新记录                             |
| `FEEDBACK_WRITE_FAILED`         | operational / 1 | 显式提交失败，无保存成功回执                               |

已存在、语义仍相同的稳定错误优先复用，不为每个底层 errno 创造新公共命令面。普通健康/所有权错误的 reasonCode 要保留，不能又合成泛化的“会话异常”。
