# `session stats` 与观察者状态文件

- 状态：已实现（检查点 4，工作包 WP6）。`traffic wait` 不在本文件范围内，但它写入的状态文件按本文
  契约读取。
- 代码：`internal/session/observers`（状态文件 schema、写入器、读取器、自身资源采集）、
  `internal/session/query`（stats 用例与 text 渲染）、`internal/commands/session`（命令）、
  `internal/whistle/proc`（`PSSampler`）、`internal/session/kill`（runtime 批次接入）
- 相关契约：[ADR 0019 R32/R33](adr/0019-checkpoint4-traffic-wait.md)、
  [命令契约 §1.1/§2.3/§5](COMMANDS.md)、[总设计 §3](DESIGN.md)、
  [Whistle 2.10.9 进程契约 §2/§5](contracts/whistle-2.10.9-process.md)、
  [get-data 契约 §15.7（C7）](contracts/whistle-2.10.9-get-data.md)、
  [`session status`/`session list`](session-query.md)
- 测试：`internal/session/observers/*_test.go`、`internal/session/query/stats_test.go`、
  `internal/whistle/proc/stats_test.go`、`internal/session/kill/{delete,kill}_test.go`、
  `internal/commands/session/stats_test.go`；集成用例 `TestIntegrationSessionStats`
  带 `//go:build integration`

## 1. 命令形态

```text
w2x session stats [name-or-uuid] [--format json|text]
```

- descriptor 为 `session.stats`，`dataVersion: 1`。它是检查点 4 的新命令，不复用
  `SessionStatusItem`，也不并进 `session status`：status 不该为了 CPU 窗口多等约 1 s（R32）。
- 目标解析与 `session status` 完全一致：**显式 positional > `W2X_SESSION` > 最近 workspace
  attachment**，复用同一个 `session.Resolver`、同一份生产装配与同一套错误码。非法显式目标不回退。
- 只读、unary：不写 durable state、不获取 mutation 锁、不 reconcile journal、不 probe/修复 Whistle、
  不删除 gone 的状态文件。只支持 JSON/text；`--format ndjson` 返回 `CLI_FORMAT_UNSUPPORTED`（exit 2）。
- 非 running 的目标按既有稳定码失败：`stopped` → `SESSION_NOT_RUNNING`（operational/1，hint 指向
  `session start <uuid>`），`creating/starting/stopping/killing` → `SESSION_BUSY`，
  `needs-recovery` → `SESSION_NEEDS_RECOVERY`。命令不等待过渡收敛。

## 2. 输出形状

```json
{
  "session": { "id": "<uuid>", "name": "ios-login", "incarnation": "<uuid>" },
  "sampledAt": "2026-11-06T10:00:01.000Z",
  "whistle": {
    "pid": 4242,
    "processCount": 3,
    "cpu": { "cumulativeMs": 78230, "percent": 0.45, "windowMs": 1000 },
    "rssBytes": 188743680
  },
  "observers": [
    {
      "observationId": "<uuid>",
      "status": "alive",
      "observation": {
        "schemaVersion": 1,
        "observationId": "<uuid>",
        "sessionId": "<uuid>",
        "incarnation": "<uuid>",
        "command": "traffic.wait",
        "phase": "observing",
        "process": { "pid": 51234, "processStartId": "darwin-ps-v1:<boot>:<epoch>" },
        "startedAt": "2026-11-06T09:59:58.000Z",
        "updatedAt": "2026-11-06T10:00:00.000Z",
        "counters": {
          "polls": 12, "bytesRead": 21240, "decodeMs": 6, "evalMs": 4,
          "candidates": 2, "targets": 1, "delivered": 1
        },
        "self": { "cpuMs": 45, "rssBytes": 62914560, "goroutines": 9, "fds": 11 }
      }
    },
    { "observationId": "<uuid>", "status": "gone", "reason": "PROCESS_MISSING", "observation": { "...": "..." } }
  ],
  "totals": {
    "aliveObservers": 1, "goneObservers": 1, "corruptObservers": 0,
    "polls": 12, "bytesRead": 21240, "decodeMs": 6, "evalMs": 4,
    "candidates": 2, "targets": 1, "delivered": 1
  }
}
```

| 字段 | 含义与来源 |
| --- | --- |
| `session.id/name` | durable state 的不可变身份；与 `session status` 同一解析结果。 |
| `session.incarnation` | 当前运行代次（`currentRun.incarnationId`）。stats 不跨代混报。 |
| `sampledAt` | 第二次进程表采样与观察者文件读取之后的时间（canonical UTC 毫秒）。 |
| `whistle.pid` | durable run identity 里的 Whistle 主进程 PID（启动时由控制 API 的 `server.pid` 证明）。stats **不重新证明所有权**，见 §5。 |
| `whistle.processCount` | 该 PID 加上全部子孙的数量。pfork 子进程的父进程仍是 Whistle 主进程（进程契约 §5），因此按 PPID 树计数即可覆盖。主进程不在进程表里时为 0。 |
| `whistle.cpu.cumulativeMs` | 主进程窗口结束时的累计 CPU（`ps` 的 `time`）。取不到为 `null`。 |
| `whistle.cpu.percent` | `(第二次累计 - 第一次累计) / windowMs × 100`，即**单核**百分比；多线程可超过 100。任一次采样缺主进程、或累计值回退（PID 复用）时为 `null`。 |
| `whistle.cpu.windowMs` | 两次采样的名义窗口长度，生产固定 1000 ms（help 里写明）。 |
| `whistle.rssBytes` | 主进程常驻内存（`ps` 的 `rss` × 1024）。主进程不在进程表里时为 `null`。 |
| `observers[]` | 该 Session 的状态文件，按文件名升序；见 §3。 |
| `observers[].observation` | 状态文件的原始内容（§4）。`corrupt` 条目不携带内容；身份交叉校验失败的文档也不携带内容，避免展示别的 Session 的数据。 |
| `totals` | 只汇总 **alive** 条目的计数（`polls`、`bytesRead`、`decodeMs`、`evalMs`、`candidates`、`targets`、`delivered`）；`aliveObservers`/`goneObservers`/`corruptObservers` 是三类条目数。gone/corrupt 的计数不加进汇总：它们可能属于上一个进程或另一个会话。 |

CPU 与 RSS 只描述主进程，`processCount` 是整棵树：这两个量纲故意分开。C7 基线（get-data 契约
§15.7）测的就是主进程 CPU（空闲 500 ms 轮询约单核 0.38–0.45%），把 pfork 子进程的 CPU 加进来会让
报告与基线不可比。

text 格式对同一组事实逐行渲染；`null` 写成 `unknown`（不是 0），gone/corrupt 条目带原因码，非致命
warning 按 `Warning [CODE]: …` 附在末尾。

## 3. `alive` / `gone` / `corrupt`

状态文件的判定是封闭集合：

| 状态 | 条件 |
| --- | --- |
| `alive` | 文件通过严格解析，且写它的进程 birth token 与当前观察结果相同（`internal/process` 的 `same-or-indistinguishable`）。 |
| `gone` | 文件通过严格解析，但进程 `missing`（`PROCESS_MISSING`）、PID 被复用（`PROCESS_REUSED`），或身份无法证明（`PROCESS_IDENTITY_UNKNOWN`，例如内核身份数据不可读、权限不足、跨平台 token）。 |
| `corrupt` | 文件不可信：文件名不是 `<uuid v4>.json`（`FILE_NAME_INVALID`）、非普通文件/符号链接（`FILE_NOT_REGULAR`）、权限不是 0600（`FILE_MODE_INVALID`）、超过 4 KiB（`FILE_TOO_LARGE`）、`schemaVersion` 不支持（`SCHEMA_VERSION_UNSUPPORTED`）、严格解码失败（`DOCUMENT_INVALID`）、文档 `sessionId` 与目录不符（`SESSION_ID_MISMATCH`）或 `observationId` 与文件名不符（`OBSERVATION_ID_MISMATCH`）。 |

- `PROCESS_IDENTITY_UNKNOWN` 归入 `gone`：stats 不声称一个无法证明的存活。原因码单独给出，客户端可以据此
  区分“确定已退出”和“现在证明不了”。这不是把 unknown 折叠成 reused。
- corrupt 文件**不跳过、不删除、不猜测内容**。唯一的跳过是“`ReadDir` 之后文件被正常关闭的观察者删除”
  （ENOENT）：那是并发结束，不是损坏；把它报成 corrupt 会让输出在并发关闭时忽真忽假。
- 目录本身不是真实目录（符号链接/非目录）或条目数超过 64 时整个命令失败
  （`SESSION_STATS_UNAVAILABLE`，reason 为 `OBSERVERS_DIRECTORY_INVALID` /
  `OBSERVERS_DIRECTORY_TOO_LARGE`）：无法解释的目录不能当成“没有观察者”。

## 4. 状态文件

路径（从 `storage.Paths` 派生，不硬编码）：

```text
<HOME>/.w2x/go-v1/runtime/observers/<sessionUUID>/<observationId>.json
```

- `schemaVersion` 当前为 1；`observationId` 是观察命令自己生成的 UUID v4，同时是文件名。
- `incarnation` 是观察开始时的运行代次：Session 换代后旧文件不会再被当成当前观察。
- `process.pid` + `process.processStartId` 复用 `internal/process` 的 birth token；只有 PID 不足以
  识别进程。
- `command` 是封闭集合，当前只有 `traffic.wait`；`phase` 是封闭集合
  `preparing | observing | delivering`（结束原因不落盘：文件在结束前被删除）。
- `counters` 是累计计数与当前集合大小，含义由观察命令维护。
- `self` 是观察者自己的资源事实：`cpuMs`（getrusage user+sys 累计）、`rssBytes`、`goroutines`、
  `fds`。取不到的项写 `null` **并在下面说明**，不填 0：
  - darwin 没有无依赖的瞬时 RSS 来源，`rssBytes` 取 `getrusage.ru_maxrss`（进程启动以来的**峰值**，
    单位字节）；linux 读 `/proc/self/statm` 得到当前 RSS。两者都是真实测量值，但不是同一个量。
  - `fds` 来自 `/proc/self/fd`（linux）或 `/dev/fd`（darwin），条目里包含列目录自身打开的句柄，
    因此可能比业务句柄多 1；计数失败写 `null`。
  - 非 unix 平台 `cpuMs`/`rssBytes` 写 `null`。
- 单文件上限 **4 KiB**。超限是编程错误：写入直接失败，读取把超限文件报成 corrupt；不会截断后冒充成功。
- 写入是原子的（同目录 0600 临时文件 → fsync → fence → rename → fsync 目录），失败时磁盘上保留上一份
  完整文档，不会出现半个文件。
- 写入节奏：注册时写一份；之后**每 5 s** 与**阶段变化时**各写一次。写入前复核 Session 仍是同一
  incarnation 且处于 running；不是就**不写**，并通过 `*observers.FenceError`（`SESSION_CHANGED` /
  `SESSION_NOT_RUNNING` / `SESSION_STATE_MISSING` / `SESSION_STATE_UNREADABLE`）告诉调用方。
- 清理时机：正常结束、取消、失败都通过 `Close` 删除文件（幂等）。准备成功后由 CLI 框架持有
  `PreparedObservation.Close`，即使 start 帧写失败、等待阶段未执行也关闭一次，不靠进入轮询才清理。
  目录 `runtime/observers/<uuid>/` 保留到 `session kill`：正常关闭只删文件，避免并发观察者在目录
  回收上互相竞争。被 kill -9 留下的文件
  由 stats 标成 gone，由 `session kill` 的 runtime 批次一起删除。

## 5. 与 Session 生命周期、kill 的关系

- stats 从 durable state 取 PID，不重新做所有权证明（nonce/API/argv/birth 组合证明属于 stop/kill）。
  主进程已经不在进程表里时如实给出 `processCount: 0` 与 `null` CPU/RSS，而不是报一个“零消耗”的健康
  结论；同时附加一条 `SESSION_WHISTLE_PID_NOT_FOUND` warning（details 带 `sessionId` 与 `pid`），
  提醒 state 记的 Whistle 主进程 PID 已不在进程表里，Session 可能需要 `session stop` 后再
  `session start`，或直接 `session kill`。
  - 该 warning 只陈述“该 PID 未出现在当前进程表里”，不声称 Whistle 已停止、Session 已损坏，也不做
    PID 复用证明（PID 仍在进程表里时即便累计 CPU 回退也不会发此 warning）。
- `session kill` 的 runtime 批次在删除 generated config / Starting metadata / error file 之后，删除
  `runtime/observers/<uuid>/`。规则与既有 runtime 批次一致：路径必须在 runtime 根之下，本身是非符号
  链接目录，内容由 `storage.RemoveOwnedDirectory` 逐层校验（符号链接、非普通文件、条目过多都 fail
  closed）。不安全时该批次停在 pending 并返回 `SESSION_KILL_INCOMPLETE`，现场保留。
- kill 不等活着的观察者，也不给它们发信号：它们之后会因为 Session 消失而在自己下一次写入/轮询时失败
  （ADR 0019 R29）。回执 schema 没有变化：观察者目录由 Session UUID 派生，不需要记录文件清单，因此
  检查点 2、3 写下的回执继续可读。

## 6. 错误与限制

| code | 场景 |
| --- | --- |
| `SESSION_NOT_RUNNING` / `SESSION_BUSY` / `SESSION_NEEDS_RECOVERY` | 目标生命周期不允许采样。 |
| `SESSION_STATS_UNAVAILABLE` | 本机进程表不可采样（reason `PROCESS_TABLE_UNAVAILABLE`）或观察者状态目录不可枚举。 |
| `SESSION_NOT_FOUND` / `SESSION_ALREADY_KILLED` / `SESSION_KILL_IN_PROGRESS` | 与其他 session 命令共用同一目标解析与回执判定。 |
| `CLI_COMMAND_CANCELLED` | CPU 窗口等待期间被取消。 |

非致命 warning（不改变退出码 0）：

| code | 场景 |
| --- | --- |
| `SESSION_WHISTLE_PID_NOT_FOUND` | 采样结束时 durable state 记录的 Whistle 主进程 PID 不在进程表里（`processCount: 0`、CPU/RSS 为 `null`）；details 带 `sessionId` 与 `pid`。不证明所有权或 PID 复用。 |

- CPU 只能证明“窗口内消耗了多少 CPU 时间”，不是长期采样；`windowMs` 是名义窗口，percent 用累计差值
  除以它计算，不做浮点插值。
- `processCount` 与 CPU/RSS 来自同一时点的两次 `ps` 快照，二者之间进程可能已变化；不把两次快照合并成
  “更完整”的树。
- 观察者计数由观察命令自己上报，stats 不做跨进程校验；只保证文件形状、身份与 liveness 可信。
- `/bin/ps` 不可执行的环境（受限沙箱）里 CPU/RSS/进程数不可得，命令报 `SESSION_STATS_UNAVAILABLE`；
  这与 darwin 身份/停止进程表已改用进程内 sysctl 无关。
  darwin 观察者身份用 boot session + `kern.proc.pid`（秒级 token 兼容旧版），不依赖 ps；内核身份
  不可得时观察者为 `gone/PROCESS_IDENTITY_UNKNOWN`。两条路径都 fail closed，不用测试专用替代实现掩盖。

### 6.1 ps 卡住时的有界返回与回收

每次 ps 采样的默认超时仍是 **2 s**。超时或调用方 context 取消后，只向本次启动的 ps 发 SIGKILL，
再给固定 **150 ms** 回收宽限：通常足以让已响应 SIGKILL 的 ps 完成调度与管道收尾，但不会为内核
不可中断等待无限等下去。宽限后仍未退出就放弃等待，由后台 goroutine 继续 Wait；返回时不读取、
不解析、不交付任何半截输出。已到 deadline 后即使宽限内 exit 0 也仍是采样超时，取消仍是采样失败；
只有未超时的成功输出才进入原解析器。

因此 ps 卡住时，`session stats` 会在该次采样开始后约 **2 s（最多再加 150 ms 宽限）**返回
`SESSION_STATS_UNAVAILABLE` / `PROCESS_TABLE_UNAVAILABLE`（exit 1），不改变 schema、错误码或 reason。
底层超时文本仍为 `proc: process stats snapshot timed out`，取消仍为 `proc: process stats snapshot failed`。
第二次采样才卡住时，命令总耗时还包含第一次采样与 1 s CPU 窗口，不能把 2 s 理解为整条命令的总预算。

内核不允许退出时，可能遗留一个无法回收的 ps 子进程直到它自己结束；CLI 退出也不证明 ps 已退出。
这不是 Whistle 故障或所有权失效的证据，不自动停止 Session，也不按命令行匹配杀进程。
单个采样器实例最多一个未回收 ps（包括仍在正常采样的在途调用）；其余调用直接返回同一采样超时，
直到后台回收完成才允许启动下一个。限额是实例级，不是跨 CLI 的全机限额：反复另起 CLI 仍可能留下多个 ps。

### 6.2 调用点与执行边界

生产 `PSSampler` 只在 `internal/commands/session/session.go` 与 `internal/session/query/query.go`
装配，经 `UseCase.Stats` 单次调用采两次；没有 sidecar、observer 或 traffic wait 的生产采样循环。
但 `internal/benchmarks/checkpoint4` 的 collector 与 checkpoint5 soak 会长期反复采样，因此不能
依赖短命 CLI 来防堆积。采样器改为指针使用，生产装配及 benchmark/soak 都复用实例状态；首次使用后不可复制。

| exec 调用点 | 命令与归类 | 本次处理 |
| --- | --- | --- |
| `proc/stats.go: PSSampler.Sample` → `proc/ps.go: startPS` | `/bin/ps -axo pid=,ppid=,rss=,time=`，只读采样 | 接入共享有界等待、实例级限额 |
| `proc/topology_ps.go: PSTopology.Snapshot` → `startPS`（非 darwin） | `/bin/ps -axo pid=,ppid=`，只读拓扑 | 同上；失败仍不能证明 gone 或授权 signal |
| `internal/process/exec.go: execRunner.Run` | 已无生产调用方；仅测试 echo/false/sh/sleep | 不改，不扩大到未使用的通用 runner |
| `proc/adapter.go: ExecRunner.Run` ← `Adapter.Start` | 冻结的 Node + Whistle CLI start，有副作用 | 保留终止后等待明确退出 |
| 同上 ← `Adapter.stopCommand` | Node + Whistle CLI `stop -S <storage>`，有副作用 | 同上，storage guard 不变 |
| `internal/whistle/install/runner.go: ExecRunner.Run` | `npm ci` 写盘；另有 Node `--version` 只读探测 | 不接入；安装临时目录删除必须等子进程及其子孙明确退出 |

benchmark 独立 exec 也未接入：`harness_unix.go` 的 prepare 单 PID ps 与 commandOutput
（Node/w2x --version）是只读；runCLI 可执行生命周期 mutation、copyTree 的 cp 写盘，不能放弃等待；
`waitproc_unix.go` 启动受监管的 traffic wait，含观察者文件生命周期；`checkpoint5_fd_unix.go` 的 lsof、
`loadavg_unix.go` 的 sysctl 是只读但不属于本次 ps 采样路径。历史实验脚本
`scripts/bench-cache-reconciliation.go` 的 samplePS（单 PID ps）、安装发现（npm root -g）、
version 是只读，startOwnedWhistle 的 Node 启动有副作用；都不属于产品采样路径，保持原样。
测试 fixture 自己启动的命令也保持原样。

有界等待单测注入不响应 Kill 的假子进程，用 Go `testing/synctest` 的虚拟时钟推进 deadline/宽限，
不真实睡眠。覆盖超时、取消、宽限内退出但不改错误分类、成功解析、启动/退出失败、并发拒绝与回收后恢复；
每个假进程都在测试结束前放行并等后台 Wait 完成。非 darwin topology 用例需在 Linux 上实际运行。
