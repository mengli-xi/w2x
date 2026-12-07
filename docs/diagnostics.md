# Session 命令诊断日志（两种构建都有）

- 状态：已实现（检查点 5，ADR 0020 R36）
- 代码：`internal/diagnostics`（事件 schema、文件 sink、Recorder）、`internal/cli`（命令结束钩子）、
  `internal/commands/session`（位置 selector 与 workspace-only 声明）、`cmd/w2x/spec.go`（生产装配）、
  `internal/session/kill`（`diagnostics/` 的删除规则）、`internal/storage`（Session/诊断路径、
  私有追加文件原语）
- 相关契约：[ADR 0020 R36](adr/0020-checkpoint5-flavor-feedback-skill.md)、[总设计 §3.1/§8.2](DESIGN.md)、
  [`session kill`](session-kill.md)、[`session stop/start`](session-stop-start.md)、
  [Session 持久状态](session-state.md)

两版产物（distribution 与 personal）都有这份日志：它是原故障诊断，不是 personal 专项统计
（后者见 [flavor.md](flavor.md) §4）。本文是该日志格式、只读解析规则和生命周期的唯一说明。

## 1. 位置与产出

```text
<HOME>/.w2x/go-v1/sessions/<uuid>/diagnostics/
├── events.ndjson      # 当前文件，单文件上限 3 MiB
└── events.1.ndjson    # 上一份轮转（存在时才有）
```

- 目录 `0700`、文件 `0600`，都是 w2x owned 路径：诊断目录被换成符号链接、当前文件被换成符号链接或
  非普通文件时一律拒绝写入（不跟随链接、不创建到链接目标里）。
- 文件名固定为 `events.ndjson` / `events.1.ndjson`，位于 `go-v1/` 下的对应 Session 目录。
- 每个 Session 最多约 6 MiB（当前 + 上一份）。`session stop` 保留两个文件；`session kill` 随
  Session 目录一起删除（见 §5）。

## 2. 什么时候记

一条命令**执行完成**时追加一行，前提是它的目标 Session 能被解析到并且仍然存在。

| 情况 | 是否记 |
| --- | --- |
| 正常结束（成功） | 记 `outcome.status=success` |
| 以稳定错误码失败（operational/internal/output/usage） | 记该 `category` 与 `code` |
| 输出失败且没有稳定错误码（管道关闭、start 帧写失败） | 记 `output` / `CLI_OUTPUT_FAILED`，退出码不受影响 |
| `session new`、`session list` | 不记（`session.new` 在 state 发布前没有目标；`session.list` 不是针对某个 Session 的命令） |
| 目标解析不到：没有 selector/`W2X_SESSION`/attachment、UUID/name 不存在、state 或 name 索引不可信 | 不记 |
| 命令结束时 Session 已被删除（例如 `session kill` 成功） | 不记 |
| help、`--version`、未知命令/选项、位置参数错误、格式决策失败 | 不记（命令没有执行） |

### 2.1 只读目标解析规则

诊断的目标解析**只读**，顺序与业务目标一致：

1. 位置 selector（只有把第一个 positional 当作 Session 的命令声明了它：`session start/stop/attach/
   kill/status/stats`）；
2. `W2X_SESSION`；
3. 最近 workspace attachment。

`session detach` 跳过前两步：它的业务目标固定是当前 workspace 绑定，诊断必须看同一个 Session，否则
会把它记到环境变量指向的另一个 Session 上。

解析过程中：

- 不 reconcile attachment pending journal：`workspace.Discovery` 只在稳定窗口内读取，遇到 pending
  事务或不可解释的 epoch/journal 组合返回错误，诊断随即放弃本次记录；
- 不获取任何 Session 锁，不创建目录，不改 `session.json`、name 索引、binding 或 transactions；
- 不在 state 与 name 索引之间做任何“修复”，交叉校验不通过就当作解析失败。

因此“诊断写不进去”永远不会变成一个业务错误，也不会把一次本该成功的命令变成失败。

## 3. 事件 schema

每条事件是一行 NDJSON，字段集合封闭（当前 `schemaVersion: 2`），顺序固定：

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `schemaVersion` | number | 当前为 `2`（旧日志文件里的历史 `1` 行保留不变，见 §3.4） |
| `timestamp` | string | 写入时刻，UTC、毫秒精度、`Z` 结尾（与 `session.json` 的时间格式相同） |
| `w2xVersion` | string | 构建注入的版本号，**不含** ` (personal)` 后缀 |
| `flavor` | string | `distribution` 或 `personal` |
| `command.id` | string | 稳定命令 ID，例如 `traffic.search` |
| `command.dataVersion` | number | 该命令输出的数据版本 |
| `outcome.status` | string | `success` 或 `error` |
| `outcome.category` | string | 仅 `error`：`usage`/`operational`/`internal`/`output` |
| `outcome.code` | string | 仅 `error`：稳定错误码，例如 `SESSION_NOT_FOUND` |
| `durationMs` | number | 命令执行耗时（非负毫秒，从执行前开始计时到输出写完） |
| `lifecycle` | string | 写入时读到的 Session lifecycle（`running`/`stopped`/…） |
| `sourceEpoch` | string \| null | 当前运行实例的 incarnation；没有运行实例时为 `null` |
| `self.cpuMs` | number \| null | 本条 w2x 命令进程自身的累计 CPU 时间（`getrusage(RUSAGE_SELF)` 的 user+sys，毫秒）；非 unix 平台或系统调用失败写 `null` |
| `self.maxRssBytes` | number \| null | 本条 w2x 命令进程启动以来的常驻内存峰值（`ru_maxrss` 折算字节：darwin 原值即字节，linux 为 KiB × 1024，不读 statm）；非 unix、未核对平台或调用失败写 `null` |
| `waitReason` | string（可选） | 仅当 `command.id == "traffic.wait"` 且 `outcome.status == "success"` 时出现，取值封闭为 `matched` 或 `timeout`（与 wait 输出的 `summary.reason` 同源）；其他命令与所有失败路径（含 summary 之后输出失败 `CLI_OUTPUT_FAILED`）不出现该键 |

成功示例（普通命令）：

```json
{"schemaVersion":2,"timestamp":"2026-11-20T10:00:00.120Z","w2xVersion":"0.4.0","flavor":"distribution","command":{"id":"traffic.search","dataVersion":2},"outcome":{"status":"success"},"durationMs":42,"lifecycle":"running","sourceEpoch":"57820272-96f5-4101-bc6d-6637257483fb","self":{"cpuMs":6,"maxRssBytes":29360128}}
```

成功示例（`traffic.wait`）：

```json
{"schemaVersion":2,"timestamp":"2026-11-20T10:00:08.015Z","w2xVersion":"0.4.0","flavor":"distribution","command":{"id":"traffic.wait","dataVersion":2},"outcome":{"status":"success"},"durationMs":8015,"lifecycle":"running","sourceEpoch":"57820272-96f5-4101-bc6d-6637257483fb","self":{"cpuMs":14,"maxRssBytes":31457280},"waitReason":"timeout"}
```

失败示例：

```json
{"schemaVersion":2,"timestamp":"2026-11-20T10:00:01.500Z","w2xVersion":"0.4.0","flavor":"personal","command":{"id":"session.stop","dataVersion":2},"outcome":{"status":"error","category":"operational","code":"SESSION_OWNERSHIP_UNPROVEN"},"durationMs":812,"lifecycle":"running","sourceEpoch":"57820272-96f5-4101-bc6d-6637257483fb","self":{"cpuMs":9,"maxRssBytes":28311552}}
```

### 3.1 永远不写的内容

原始 argv、flag 值、过滤式与正则源码、URL、header、body、Cookie/token、规则与 Value 名称或正文、
workspace 路径、错误 message 与 details、堆栈、transcript。事件里只有上表那些字段；`outcome` 只带
稳定 `category`/`code`；`waitReason` 经由 `cli.WaitReason` 封闭枚举与命令 ID 白名单传入，不开放
任意字符串通道。

不记录磁盘读写（`ru_inblock`/`ru_oublock`）：`getrusage` 的块计数不含页缓存命中，w2x 进程自身的
磁盘读写量也很小，记下来只有噪音，无法区分等锁、等 fsync 还是等 Whistle。

写入前会校验这些字段的语法（命令 ID、错误码、版本号、lifecycle、epoch、`self` 非负、`waitReason`
白名单与取值等）：装配错了就丢弃这一行，宁可少一条诊断也不写一个形状不可信的文件。

### 3.2 身份读取失败的解释边界

身份证明的暂时失败统一按 [状态基础 §3](state-foundation.md#3-进程身份) 有界重读：仅 `timeout`
与 `io-failed`，最多 3 次、固定 200 ms 退避、总上限 12.4 s，并服从调用方更短预算。权限、解析、
不支持的平台/scheme 不重试；用尽的 unknown 仍 fail closed，不证明 gone 或 live。

- `SESSION_RUNNING_UNHEALTHY` 的 `API_PID_NOT_LIVE` 既覆盖 missing，也覆盖最终仍 unknown 的采集。
- stop residual 的 `main-exit-unconfirmed` 也可能是 unknown、取消或退出确认超期，不专指平台命令超时。
- kill 的 process / `STOP_INCOMPLETE` 是底层 stop 未完成的汇总，不是具体 timeout 证据。
  `SESSION_KILL_INCOMPLETE` 在 `pendingStep:process` 时另带本次 stop 的 `details.residuals`，与
  `SESSION_STOP_INCOMPLETE` 同形，供区分身份未知、退出确认与 lineage 等具体原因；在调用 Stop
  之前就失败时是空数组，不是清理成功的证明。该字段不进入 events.ndjson 或 kill 回执。
- `SESSION_AUTO_ATTACH_FAILED` 是 attachment 收尾失败的汇总；锁 owner 身份读取只是可能的来源。

日志不增加 attempts/reasonCode 字段，也不采集原始平台命令输出；排障需结合命令错误 envelope
（启动身份错误仍保留 `status`/`reasonCode`/实际 `attempts`）与阶段事实，不能用汇总码倒推超时根因。
darwin 身份读取使用进程内 sysctl（boot session + 秒级启动时间），不执行外部 sysctl/ps；
`darwin-ps-v1` 是兼容原状态的 scheme 名，不表示仍依赖 ps。进程表 snapshot 改用 `kern.proc.all`
只取 PID/PPID，错误仍是独立路径，不增加重试。Linux 身份与进程表的数据来源不变；只读 ps 等待策略见下文。
`session stats` 的 RSS/CPU/进程数仍执行 `/bin/ps`，执行权限或 ps 阻塞不能归因到身份 sysctl。
ps 卡住时，每次采样约 2 s 超时后发 SIGKILL，最多再等 150 ms 就返回采样超时
（`SESSION_STATS_UNAVAILABLE` / `PROCESS_TABLE_UNAVAILABLE`，exit 1）；第二次采样卡住还要计入
前面的 1 s CPU 窗口。宽限后后台继续回收，可能遗留一个无法回收的 ps 子进程直到它自己结束。
同一采样器未回收前不再起新的 ps，但不同 CLI 实例不共享限额；不要反复重试制造残留。
日志仍只记稳定错误码，不写底层超时文本、输出或残留 PID；该错误不证明 Whistle 身份或服务已失效。
Whistle 启动/停止与安装等 mutation 仍等明确收尾，详见 [session stats §6.1/§6.2](session-stats.md#61-ps-卡住时的有界返回与回收)。

### 3.3 字段与写入约束

| 项目 | 行为 | 理由 |
| --- | --- | --- |
| 运行代次字段 | `sourceEpoch`（incarnation，无运行实例时为显式 `null`） | w2x 没有 Collector，运行代次由 state 的 `currentRun.incarnationId` 承载 |
| flavor 字段 | 必填 | distribution/personal 都可能写同一个 HOME，需区分日志来自哪个构建 |
| 文件命名与上限 | `events.ndjson`/`events.1.ndjson`，各 3 MiB | 当前文件与上一份历史均有界 |
| 每次追加是否 fsync | 否，只做单次 `O_APPEND` 写 | 诊断丢一行不影响命令结果，避免每条命令都等待磁盘 |
| 单条事件上限 | 4 KiB | 装配错误兜底 |

### 3.4 schemaVersion 1 与 2 的区别

- `schemaVersion: 1`：最初的 9 个顶层字段（`schemaVersion` 至 `sourceEpoch`），不含 `self` 与
  `waitReason`。升级后旧文件里的 v1 行不会被改写或删除，读日志脚本应按 `schemaVersion` 判读或对
  `.self`/`.waitReason` 允许缺失。
- `schemaVersion: 2`：保留全部 v1 字段与顺序，新增 `self`（`cpuMs`/`maxRssBytes`，取不到写 `null`）
  与条件可选的 `waitReason`（仅成功的 `traffic.wait` 出现，取值 `matched`/`timeout`）。
  对比 `durationMs` 与 `self.cpuMs` 即可看出耗时主要花在 w2x 自身计算还是等待外部（Whistle、锁、磁盘）。

## 4. 写入与轮转

- 追加前校验事件与单条上限（4 KiB），然后：确认 Session 目录仍是真实目录 → 创建/校验 `0700`
  诊断目录 → 需要时轮转 → 用一次 `O_APPEND` `write` 追加整行。
- 当前文件加上本行会超过 3 MiB 时，先把 `events.ndjson` 改名为 `events.1.ndjson`（覆盖上一份），然后
  写新文件；只保留上一份，不会出现第三代文件。
- 当前文件已经超过上限（例如被外部写大）时整份删除而不是改名：一个写不进新行的大文件如果只是改名，
  下一次追加会再触发轮转，把真正有界的历史挤掉。
- 打开文件时拒绝符号链接，并在打开后用 `os.SameFile` 复核 fd 仍是同一个普通文件；`events.1.ndjson`
  只有在确认是非符号链接普通文件时才会被删除/覆盖。
- 并发：`O_APPEND` 的单次 `write` 保证多个命令同时写不会交错半行。跨进程同时触发轮转时允许丢掉其中
  一行（rename 竞争），诊断不值得为它引入第二把 Session 锁。
- **写失败一律吞掉**：不写 stderr、不改退出码、不重试。命令结束钩子的 panic 也被框架挡住。

## 5. 生命周期

| 操作 | 诊断日志 |
| --- | --- |
| `session new` | 不产生日志；目录由第一条真正可解析的命令创建 |
| `session stop` | 保留两个文件；`stop` 自己在结束时追加一行（`lifecycle` 读的是结束时的 `stopped`） |
| `session start` | 保留并继续追加 |
| `session kill` | 随 Session 目录一起删除 |

`session kill` 的接入方式：

- `sessions/<uuid>` 的已知内容从“`session.json` + `rules`/`values`/`records`”扩展为再加上
  `diagnostics`；其他任何未登记条目仍然让整个 `state` 批次 fail closed（`SESSION_KILL_INCOMPLETE`，
  可重试）。
- `diagnostics/` 由 `state` 批次自身的 `deleteDiagnosticsDirectory` 删除，顺序在 `session.json` 之前：
  否则 `rmdir` 会因目录非空失败，把一次正常 kill 变成“未完成”。
- 删除仍按 owned 目录规则校验：`diagnostics` 本身必须是非符号链接目录，内容由
  `storage.RemoveOwnedDirectory` 逐层校验类型与条目上限；符号链接、非普通文件、条目过多都 fail closed，
  绝不会变成对任意内容的递归删除授权。
- kill 回执与输出 schema 不变：诊断删除的结果记在既有的 `resources.state` 里，没有新增资源类别。
- 并发的“命令结束写诊断”与 kill 有天然竞态：如果命令在 kill 删完诊断目录之后又创建了它，`rmdir` 会
  失败并让 kill 返回 `SESSION_KILL_INCOMPLETE`；用同一 UUID 重试即收敛（state 已删除后，诊断写入会
  因为 Session 目录不存在而静默失败，不会再次创建）。

## 6. 接线点

```text
cmd/w2x/spec.go            cli.Spec.Diagnostics = diagnostics.Default()
internal/cli               Run: 格式决策通过 → Begin → 执行 → Complete(终态)
internal/diagnostics       Recorder（只读解析 + 追加） / FileLog（轮转与安全追加）
internal/commands/session  Module.DiagnosticSelector / DiagnosticWorkspaceOnly
```

- `cli.CommandDiagnostics.Begin(DiagnosticRequest) func(DiagnosticOutcome)`：`Begin` 返回结束回调，
  返回 `nil` 表示“本命令不写诊断”。`DiagnosticRequest` 带 descriptor、位置 selector、是否
  workspace-only 与 `W2X_SESSION` 读取函数（与格式决策共用同一个 `Env`）。
- `diagnostics.Default()` 在第一次 `Begin` 时按真实 HOME 懒装配：help、version、参数错误都不读 HOME，
  也不创建目录；装配失败（例如 HOME 不可解析）折算成“本次不写诊断”。
- 两版装配完全相同，没有 flavor 分支：`flavor` 字段来自 `buildinfo.Flavor`，因此 personal 产物写
  `personal`，distribution 产物写 `distribution`。

## 7. 排障用法

stop 不再冻结主进程，也不追快照外的子孙；主进程不在时，stop/kill 照常收敛，子孙可能残留到
心跳超时（约 40 秒）。stopped 或 kill 成功不证明所有子进程已退出。
`SESSION_PROCESS_ALREADY_GONE` 明说这段残留窗口；kill 的 warning details 如有
`previousProcessResidualReasonCodes`，它们来自删除前已持久化的 process residual，不是新进程扫描结果。
只返回 reasonCode，不附 PID/路径，不写进 events.ndjson，也不新增持久诊断。

旧版本留下 T 状态的 Whistle 时，核对 PID 与 storage 后手动 `kill -CONT <pid>`，再重试原 stop/kill；
w2x 不提供专门的解冻入口。

```bash
# 最近 100 条（UUID 来自 `w2x session status <name-or-uuid>`）
tail -n 100 "$HOME/.w2x/go-v1/sessions/<uuid>/diagnostics/events.ndjson"

# 只看失败
grep '"status":"error"' "$HOME/.w2x/go-v1/sessions/<uuid>/diagnostics/events.ndjson"

# 按命令统计耗时（需要 jq）
jq -r '[.command.id, .durationMs] | @tsv' "$HOME/.w2x/go-v1/sessions/<uuid>/diagnostics/events.ndjson"
```

`sourceEpoch` 变了一个值表示 Session 期间重启过 Whistle（新的 incarnation）；同一个 epoch 下的日志才
属于同一次运行。README 的使用者段落由检查点 5 的文档工作包统一维护，这里不重复。

## 8. 验证

```bash
make check
```

单测覆盖：

- 成功与失败命令各写一行、字段与顺序正确、`sourceEpoch` 为 incarnation 或 `null`；
- 解析不到 Session（无 selector/环境/attachment、未知 UUID、非法 selector、name 索引不可信）时
  Session 目录里没有诊断目录；
- `session new`/`session list` 不写；命令结束时 Session 已删除不写、也不会重建目录；
- 只读解析：解析前后整个 `go-v1` 树（路径、类型、内容摘要、mtime）逐字节相同；
- 位置 selector 优先于 `W2X_SESSION`，`W2X_SESSION` 优先于 workspace attachment，workspace-only 命令
  忽略环境变量；
- 轮转（保留一份、不产生第三代、不产生半行）、超限文件退休、并发追加不交错；
- 目录/文件权限 `0700`/`0600`、符号链接拒绝、Session 目录缺失静默失败、schema 非法事件被丢弃；
- `session kill` 删除 diagnostics、崩溃后只剩 diagnostics 时重试仍成功、符号链接与内部符号链接
  fail closed、无法安全删除时保持 `SESSION_KILL_INCOMPLETE`；
- 生产装配：`diagnostics.DefaultRecorder()`（真实 HOME）与 `cmd/w2x` 的 `spec()` 都接上钩子，
  并真的写出/不写出文件。

沙箱里未跑、需要宿主机执行的集成用例：真实 Whistle 下
`session new → 几条命令 → 日志里有对应行 → session stop 后仍在 → session kill 后整个目录不在`。
### Profile 文件编辑不参与 Session 诊断

ADR 0021 R46 的 `profile create/remove/list/show` 与 `rules/values --profile` 完全不使用 Session，
通过解析后的 Handler 声明跳过 Session 诊断 Begin；连旁路也不能读取 W2X_SESSION、workspace attachment
或追加 Session 日志。`profile save` 仍正常解析并导出 Session scope，沿用普通 Session 诊断合同。
这不改变 Session/Record 既有日志字段或 dataVersion。
