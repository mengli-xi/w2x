# `w2x session new`

- 状态：已实现（除 `session status --wait` 按 ADR 0016 推迟外，session 命令组已全部实现；
  session-group 复审已完成，本次为统一修复）
- 代码：`internal/session/create`（用例）、`internal/session/provision`（candidate 装配，与 `start` 共用）、
  `internal/session/status`（公开投影）、`internal/commands/session`（命令）
- 相关契约：[总设计 §3/§7](DESIGN.md)、[命令契约 §1.1](COMMANDS.md)、
  [Session 持久状态](session-state.md)、[Whistle 2.10.9 进程契约](contracts/whistle-2.10.9-process.md)
- 测试：`internal/session/create/*_test.go`、`internal/commands/session/*_test.go`；集成用例带
  `//go:build integration`

本文记录 `session new` 的流程、checkpoint、错误码，以及 initial workspace attachment 的完成顺序。
命令与安全边界由本文及相关契约定义。w2x 没有 Collector 或第二份流量缓存；attachment 使用 epoch/journal 事务。

## 1. 命令形态

```text
w2x session new <name> [--port <port>] [--req-cache-size <count>]
                      [--plugin <name> ... | --no-global-plugins]
                      [--profile <selector> ...] [--no-default-profile]
```

- descriptor `session.new`，`dataVersion: 2`（理由见 §9）；unary，支持 json/text。
- `--profile <selector>` 可重复；具名项先按 CLI 顺序，之后项目 default、全局 default；
  `--no-default-profile` 跳过自动项。裸名两级都有时须写全，重复选择报 usage。完整排序、快照、retry
  比对与已确认的编辑语义见 [profile.md §6](profile.md#6-session-new-注入排序与快照)。
- `--plugin` 可重复，与 `--no-global-plugins` 互斥（`SESSION_PLUGIN_OPTIONS_CONFLICT`）。
- `session` 命令组注册 `new`、`start`、`stop`、`attach`、`detach`、`kill`、`list`、`status` 八个 leaf；
  public `recover` 不注册，帮助与 hint 不得承诺它（`session status --wait` 按 ADR 0016 推迟）。

## 2. 输入预检（任何副作用之前）

`internal/session/create/input.go` 只做纯计算，失败一律 usage（exit 2），不创建状态目录：

| 输入 | 规则 | 错误码 |
| --- | --- | --- |
| name | `^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`，不 trim、不折叠大小写 | `SESSION_NAME_INVALID` |
| name | UUID 形状保留给不可变 ID | `SESSION_NAME_RESERVED` |
| `--port` | canonical 十进制 `1..65535`；`--port=`（显式空值）是非法输入，不等于“未指定” | `SESSION_PORT_INVALID` |
| `--req-cache-size` | canonical 十进制 `600..10000`，默认 3000/source=default；`--req-cache-size=` 同样非法 | `SESSION_REQ_CACHE_SIZE_INVALID` |
| `--plugin` | protocol / `whistle.<p>` / `@scope/whistle.<p>`，按 protocol 归并；归并后最多 32 个 | `SESSION_PLUGIN_INVALID` |
| 两个 plugin 选项 | 互斥 | `SESSION_PLUGIN_OPTIONS_CONFLICT` |

规范化输入（launch intent + 显式端口 + CLI profile selector 顺序和默认开关）计算 SHA-256 摘要并冻结进 creating state，用于识别“同名残留创建
但输入不同”的 retry：摘要不一致返回 `SESSION_NEW_RETRY_CONFLICT`，不把 retry 当成配置更新。

profile 文件只读预检随后执行：名字、格式、前缀长度、跨文件 Value 冲突、聚合 domain 与 managed
encoded form 上限全部在名称预留与启动前完成；失败不 spawn。创建 operation 保存选择/来源摘要及完整快照引用；
retry 完全不读取源文件，只比较 CLI 输入 digest 并重放受管快照。无 profile 的旧默认输入保持原摘要，支持旧 creating 重试。
预检遇到现存 state 时不读 profile，已有 Session 仍报 `SESSION_ALREADY_EXISTS`；若持锁后该记录已消失，
或变为无完整快照的 reserved-only、需要重新创建，则返回 `SESSION_STATE_CONFLICT` 要求重试，不使用未加载的空计划。

安装解析（`internal/whistle/install.Resolve`）随后执行，它是只读的；找不到受支持的 Whistle 时沿用
`WHISTLE_NOT_INSTALLED` 等错误与指向 `w2x setup` 的 hint，`session new` 不自动联网安装。

## 3. 锁序与 durable state

```text
validate → resolve installation → name lock（预留 name + 写并重读 initial creating state）
         → release name lock → UUID session lock（candidate → running + auto-attach-pending）
         → release session lock → attachments lock → sorted session locks（new-commit 事务）
         → release → name lock（reserved → active）→ release
         → UUID session lock（marker clear，public success point）→ release
```

- name 记录固定为 `names/<name>.json`，state 固定为 `sessions/<uuid>/session.json`；两者都由
  `internal/session` 的严格编解码与 revision CAS 维护，`session new` 不直接写 JSON。
- 初始 state 是 `creating/revision=1/reserved`，其中冻结 `launchIntent`（request cache + plugin 策略）、
  `operation.normalizedOptionsDigest`、`operation.requestedPort` 与 canonical `autoAttachPlan`
  （canonical cwd、选定 binding root/hash、expected binding digest 与 operationId）。写后
  **重新读回逐字节确认** 之后才允许 storage/config/process 副作用。
- name 锁与 session 锁永不嵌套：name 预留成功后立刻释放；只有 running 已发布后才重新获取 name 锁做
  `reserved → active`。
- 锁由 `internal/storage/lock` 提供：无 owner、身份 unknown、grace 期内的锁都返回 `SESSION_LOCKED`，
  不抢占。变更命令先排队：同一资源的跨进程闸门把同时起步的 `session new/start/stop/kill` 串行化，锁忙
  时在默认 10 秒预算内等待，超时才报 `SESSION_LOCKED` 并在 `details.waitedMs` 给出等待时长；等待期间
  收到 SIGINT/SIGTERM/未忽略的 SIGHUP 立即返回 `CLI_COMMAND_CANCELLED`。释放失败不静默忽略（见 §8）。

### 3.1 完整创建快照的发布与恢复

- 有 profile 选择的创建，将完整 Rules/Values（含 priority、sequence、origin、Value 时间）、来源清单、
  Session UUID、name、operationId、输入 digest 写到固定 `sessions/<uuid>/rules/creation.json`。
  operation.profileSnapshot.digest 是规范文件全文（含 LF）的 SHA-256；路径不能由用户或引用字段指定。
- 文件 schemaVersion 1，严格 UTF-8/JSON、未知字段/重复 key/版本/必需字段拒绝；验证 domain 上限、
  顺序、来源与每个 profile 的内容 digest。整份最多 4 MiB；state 仍最多 256 KiB，schemaVersion 升为 4。
- 持 name 锁及匹配 reserved name 记录认领 UUID 目录；目录 0700、快照 0600。快照使用 temp + fsync +
  guarded rename + 读回；fresh 的原子 writer 已同步 rules，随后只同步 UUID 与 sessions 父目录，
  再原子发布并读回 creating state。已有相同快照的 retry 仍同步 rules、UUID 与 sessions，补齐可能失败的屏障。
  已有快照只接受相同字节，不覆盖；未知条目/符号链接拒绝。快照写入/同步失败不发布 state、不启动 Whistle。
- 快照发布后 state 写入失败，保留 reserved 记录及精确现场；下一次同名 new 从受管快照继续，不读源文件。
  如果连完整快照都尚未发布，也没有 creating，则沿既有 reserved-only 语义重新规划；未识别残留不递归删除。
- 完整快照在整个 Session 生命周期保留于 rules 配置子树。clean rollback 先删除配置子树（含该文件），
  再删 state/name；needs-recovery 保留现场；显式 session kill 由既有 config 批次删除它。restart 不读它，
  只使用 canonical desired，后续编辑也不改快照。
- 旧 v1/v2 creating 没有 operation.profiles，继续恢复无注入内容，不加载现在的 default。开发 v3 可读升级；
  若带 profiles 却没有引用/文件，或快照无法校验，返回现有 SESSION_NEEDS_RECOVERY，details 给出
  stateRetained:true、recoveryRequired:true、reasonCode:CREATION_SNAPSHOT_MISSING/INVALID；不清理原 candidate。
  恢复可信原快照或显式 kill 后重新创建，不以读取源 profile 作为 fallback。

### 3.2 同名状态的处理

| 现存状态 | 行为 |
| --- | --- |
| 无 name 记录 | 生成新 UUID + operation，写 reserved 记录与初始 state |
| reserved 记录 + 缺 state | name/state 崩溃窗口：复用同一 UUID/operation 重新发布初始 state（`recovered:true`） |
| reserved 记录 + creating state | 摘要一致则复用并继续；摘要不同报 `SESSION_NEW_RETRY_CONFLICT` |
| reserved 记录 + running + `creationCommit` | 不重新 spawn：auto-attach-pending 重放原 plan（必须从原 canonical workspace 发起，否则 `SESSION_NEW_RETRY_CONFLICT`）；attachment-verified 只做 name CAS |
| active 记录 + running + `attachment-verified-name-pending` | 只做最终 session CAS（marker clear） |
| active 记录 + running + `auto-attach-pending` | `SESSION_NAME_INDEX_CORRUPT`（marker 与 name 推进顺序被破坏） |
| reserved 记录 + running/stopped 等已收尾状态 | 收敛 name 记录到 active 后报 `SESSION_ALREADY_EXISTS`（附 `status`） |
| active 记录 + 任意已收尾 state | `SESSION_ALREADY_EXISTS`（`needs-recovery` 则是 `SESSION_NEEDS_RECOVERY`） |
| 任意记录 + `needs-recovery` | `SESSION_NEEDS_RECOVERY`，附 `origin`，不重新创建 |
| reserved/active 记录 + 缺 state 且已 active | `SESSION_NAME_INDEX_CORRUPT`（不按 name 猜 UUID） |

## 4. Candidate 状态机与 checkpoint

每个 candidate 都是独立的 write-ahead 屏障：

```text
candidate-planned → spawn-started → spawn-observed → preflight → (single CAS) running
```

| checkpoint | durable 内容 | 之后才允许的 effect |
| --- | --- | --- |
| `candidate-planned` | 完整 candidate plan（port/storage/nonce/config/metadata/error/storageDir/冻结安装/子进程环境策略） | `spawn-started` checkpoint |
| `spawn-started` | `spawnedAt` | 写 generated config、`w2 start`；崩溃后只允许 observe/cleanup，绝不重复 spawn |
| `spawn-observed` | Starting metadata 摘要、API PID、进程 `processStartId` | identity/capability preflight（其中包含一次性的 capability 修复 POST） |
| `preflight` | 已验证的 `VerifiedPreflight`（版本、API PID、birth token、metadata、plugin 清单、禁用映射、观察时间） | running + `auto-attach-pending` 发布 |

- generated config 保留 O_EXCL、完整写入与 close，不做 fsync；它不是恢复 authority。系统崩溃后
  允许文件缺失或不完整，仍按 durable spawn-started fence 只清理旧 candidate，不据此重复 spawn。
- spawn 之前用 `proc.CheckCandidateArtifactsAbsent` 证明 config、canonical metadata、legacy metadata
  fallback、error file 与 storage 目录全部不存在；任何一个已存在都直接失败，不删除别人的 artifact。
- `spawn-observed` 的 API PID 身份来自 `internal/process` 的 birth token；它随 running 持久化为
  `currentRun.processStartId`，供之后的 recovery 判断该进程是否已经退出。这一步的读取对暂时性
  `unknown` 做有界重试，规则与错误码见 §8.1。
- full preflight 通过后**单次 CAS** 发布 `running + creationCommit: auto-attach-pending`：不存在
  “running 已对外可见但 attach intent 尚未 durable”的窗口。发布点之前的失败都走回滚，发布点之后只做
  attachment/name/marker 收尾（删除 generated config、new-commit 事务、name 激活、marker clear）。

## 5. 端口策略

- 显式 `--port`：先用 `proc.IsPortAvailable` 在 `0.0.0.0` 上探测；不可用直接
  `SESSION_PORT_IN_USE`（探测本身出错时 `SESSION_PORT_PROBE_FAILED`），不启动、不换端口。
  探测与 spawn 之间的 TOCTOU 碰撞（milestone 之前 listener 不是本次候选）同样报
  `SESSION_PORT_IN_USE`，不会因为错误没有 protocol 语义而退化成 `CLI_INTERNAL_ERROR`。
- 自动端口：`proc.AllocatePort`（listen-on-zero 后释放）给出候选；**同一 session lock 内**换新端口，
  每次 candidate 都换新的 storage suffix、identity nonce 与 config 路径。
- 每次创建调用最多 3 个 candidate，共用同一个 30 秒单调 deadline（`Limits.StartDeadline`）。只有 **port
  ownership milestone 之前**（`status.storage` 尚未匹配）的碰撞才换端口；3 个全部碰撞返回
  `SESSION_PORT_ALLOCATION_FAILED`。
- milestone 之后的 identity/version/capability/plugin/baseline 失败都按该 candidate 的具体错误返回，
  不再换端口（`WHISTLE_IDENTITY_MISMATCH`、`WHISTLE_VERSION_UNSUPPORTED`、`WHISTLE_CAPABILITY_UNAVAILABLE`、
  `WHISTLE_PLUGIN_UNAVAILABLE`、`WHISTLE_API_INCOMPATIBLE`）。
- 握手不再写 managed list，只做 capability 检查。检查点 2 起创建流程在 spawn 之前发布初始 canonical
  Rules/Values（含 profile 快照的 revision 0 + Value 快照 0 + HEAD `{desired:{0,0}, materialized:null}`），在 preflight 之后、
  running 发布之前写 bootstrap（HTTPS intercept 基线 + 冻结 Rules/Values 渲染 + 空 Record list）并 read-back
  验证；bootstrap 失败按 candidate 失败回滚，不会发布“running 但规则未物化”的 Session。细节见
  [config-state.md](config-state.md)。

## 6. 超时与取消

- 启动预算 30 秒、回滚预算 15 秒，均为注入的 `Limits`；单测注入毫秒级值覆盖超时路径，不真实等待。
- deadline 到期：当前 candidate 进入回滚；清理完整时删除 creating state 与 name 预留并返回
  `WHISTLE_START_TIMEOUT`。
- SIGINT/SIGTERM/未忽略的 SIGHUP（`main.go` 的 signal context）：candidate 的 effect 立即结束，回滚使用
  `context.WithoutCancel` + 15 秒预算执行；命令返回 `CLI_COMMAND_CANCELLED`，绝不把半成品留成 running。

## 7. 失败：清理、needs-recovery 与 reconcile

### 7.1 回滚

`rollbackCandidate` 在独立回滚 deadline 内按固定顺序执行，并把每一步追加为 durable checkpoint：

```text
process-stop-invoked → whistle-gone → config-removed → error-removed → metadata-removed → storage-removed
```

进程判定：

- metadata 不存在：本 candidate 从未写出 ownership 证据，直接删除本次 candidate 的 config/error/storage；
- metadata 存在且记录的 PID 全部 `missing`：进程已退出，可以删除 owned artifacts；
- 仍有 live PID：必须通过 `proc.Stop` 的完整所有权证明（nonce + metadata + API PID + legacy fallback
  absent）才发信号；证明失败或 stop 未收敛时保留 typed residual，**绝不** signal 未证明的 PID；
- 证明失败（`Proven=false`）且 ownership milestone 尚未建立（candidate 还在 `candidate-planned`/
  `spawn-started`）：在回滚预算内等待 metadata 记录的 PID 自然退出（只观察、不发信号），全部消失后
  再删除 owned artifacts；预算内没有退出则把 PID 作为 residual 进入 needs-recovery；
- 证明成立但 `Stop` 报告 `Complete=false`（子孙进程未确认退出、artifact 未删除、nonce 仍在服务等）：
  无论 metadata 记录的 PID 是否已消失，都必须保留 `Stop` 的 residual 并进入 needs-recovery，绝不删除
  storage——metadata PID 消失只证明主进程退出，不证明子孙或 artifact 已收敛；
- 任一 PID 身份 `unknown`：暂时失败先做公共有界重读，仍 unknown 则作为 residual 进入 needs-recovery。

`legacyMetadataFallbackFile` 只允许保持 absent；出现即 residual，既不 signal 也不删除。

### 7.2 清理完整

删除 creating state（`Repository.DeleteCreatingState`，要求 revision CAS 与 lifecycle=creating）与 name
预留（`Repository.DeleteNameRecord`，现存记录只接受 reserved），保留原始错误。先 unlink state 并同步
UUID 目录，再 rmdir 并同步 sessions；name unlink 后同步 names。删除接口在屏障失败时返回错误，
同 UUID/name 已 absent 的重试仍补屏障。下一次同名 `new` 从零开始。

### 7.3 清理不完整

单次 CAS 到 `needs-recovery/origin=new`，保存 `priorError`、typed `residuals`、原 candidate 与 cleanup
checkpoint，并追加一条有界失败审计；本次调用返回 `SESSION_ROLLBACK_INCOMPLETE`（details 含
`priorError` 与 `residuals`）。此后同名 `new` 直接返回 `SESSION_NEEDS_RECOVERY`，不再 spawn。

### 7.4 遗留 creating 的 reconcile

拿到 session 锁后发现 `creating` 且带 candidate：用 state 自身身份重建 candidate plan（逐字段对比
持久化路径/安装/子进程环境策略，不一致按 `SESSION_STATE_SCHEMA_INVALID` fail closed），执行同一套回滚。

- 清理完整：追加退休摘要（`SESSION_STALE_ATTEMPT_RECOVERED` warning），本次调用继续创建；
- 清理不完整：进入 needs-recovery 并返回 `SESSION_NEEDS_RECOVERY`。

尝试预算按“本次调用”独立计数（`MaxCandidateCount` 次），不从 `retiredCandidates` 的长度起算：reconcile
退休的 candidate 属于上一次调用，§7.4 的“继续创建”不能被它挤掉一次甚至全部尝试；同理 candidate plan
的 `index` 也是本次调用的尝试序号，不受历史摘要影响。`retiredCandidates` 是最多 3 条的**有界历史**
（满额丢弃最旧一条），这样更长的恢复序列不会写出超限 state 而把创建永久卡在
`SESSION_STATE_SCHEMA_INVALID`。

## 8. 错误码

| code | 类别/退出 | 场景 |
| --- | --- | --- |
| `SESSION_NAME_INVALID` / `SESSION_NAME_RESERVED` | usage / 2 | name 语法或 UUID 形状 |
| `SESSION_PORT_INVALID` | usage / 2 | 显式 port 非 canonical 十进制或越界 |
| `SESSION_REQ_CACHE_SIZE_INVALID` | usage / 2 | request cache 越界 |
| `SESSION_PLUGIN_INVALID` / `SESSION_PLUGIN_OPTIONS_CONFLICT` | usage / 2 | plugin 形式非法 / 选项互斥或同 protocol 冲突 |
| `SESSION_ALREADY_EXISTS` | operational / 1 | 同名 running/stopped 等 |
| `SESSION_NEEDS_RECOVERY` | operational / 1 | 同名 needs-recovery 或 stale 清理不完整 |
| `SESSION_NEW_RETRY_CONFLICT` | operational / 1 | 同名中断创建但规范化输入不同 |
| `SESSION_LOCKED` | operational / 1 | name/session 锁被有效 owner 持有，且有界等待（默认 10 s）后仍未释放 |
| `SESSION_LOCK_RELEASE_FAILED` | operational / 1 | running 之前的锁释放失败；running 之后降级为 warning |
| `SESSION_PROCESS_IDENTITY_UNAVAILABLE` | operational / 1 | 拿不到锁 owner 的 birth identity，或启动阶段重试后仍读不到 API PID 的 birth identity（details 见 §8.1） |
| `SESSION_STATE_IO_FAILED` | operational / 1 | 状态目录/写盘/runtime 目录/candidate plan 失败（`reasonCode`；spawn 前的 artifact 检查区分 `CANDIDATE_ARTIFACTS_PRESENT`、`ARTIFACT_UNREADABLE`） |
| `WHISTLE_RUNTIME_PATH_TOO_LONG` | operational / 1 | HOME 或 Whistle 安装路径过长，starting 派生文件名超过 255 字节；details 含超限文件名标签、实际字节数与上限 |
| `SESSION_STATE_SCHEMA_INVALID` | operational / 1 | 持久化 candidate 证据无法重建或与派生路径不一致 |
| `WHISTLE_NOT_INSTALLED` / `WHISTLE_VERSION_UNSUPPORTED` / `WHISTLE_API_INCOMPATIBLE` 等 | operational / 1 | 安装解析失败（hint 指向 `w2x setup`） |
| `SESSION_PORT_IN_USE` | operational / 1 | 显式端口被占用，或 milestone 前 listener 不是本次候选 |
| `SESSION_PORT_PROBE_FAILED` | operational / 1 | 端口探测本身失败 |
| `SESSION_PORT_ALLOCATION_FAILED` | operational / 1 | 自动端口 3 个 candidate 全部在 milestone 前碰撞 |
| `WHISTLE_START_FAILED` | operational / 1 | `w2 start` 无法执行或非零退出（附 `exitCode`），或托管进程在端口归属证明之后退出（details 见 §8.1） |
| `WHISTLE_START_TIMEOUT` | operational / 1 | 共享启动 deadline 内未 ready（含 metadata 未出现） |
| `WHISTLE_IDENTITY_MISMATCH` | operational / 1 | nonce 读回不符或 metadata 与计划不符 |
| `WHISTLE_CAPABILITY_UNAVAILABLE` / `WHISTLE_PLUGIN_UNAVAILABLE` | operational / 1 | preflight 效果不满足 |
| `SESSION_ROLLBACK_INCOMPLETE` | operational / 1 | 失败且至少一个 residual 无法证明清理完成 |
| `SESSION_AUTO_ATTACH_FAILED` | operational / 1 | Session 已健康 running，但 initial workspace attachment 无法完成（marker 保留） |
| `CLI_COMMAND_CANCELLED` | operational / 1 | SIGINT/SIGTERM/未忽略的 SIGHUP；不等于停止 Session |

创建期 error details 只包含安全字段：`sessionId`、`name`、`stage`、`port`、`reasonCode`、`exitCode`、
`priorError`、`residuals`（启动阶段身份读取的失败还带 `status`、`attempts`、`pid`，见 §8.1）。
**不返回** identity nonce、generated config 内容、plugin 本地路径或 raw stack。
needs-recovery 错误的 `stage` 同样使用以下固定枚举
（`validate | lock | prepare-state | allocate-port | spawn | identity | preflight | persist-ready |
rollback`）：durable checkpoint 名（`reserved`、`candidate-planned`、`spawn-started` 等）只在 state 与
failure audit 中使用，不直接进入 error details。

### 8.1 启动阶段读取出生身份的重试规则

`spawn-observed` 需要把 API PID 的 `processStartId` 写进 candidate。此时端口归属与 Starting metadata
都已证明，只剩“再观察一次 birth identity”这一步；平台命令（darwin 的 `sysctl`+`ps`、linux 的
`boot_id`+`/proc/<pid>/stat`）在负载高的机器上会偶发超时或执行失败，所以这一步不能“观察一次就失败”：

- `unknown/timeout` 与 `unknown/io-failed`：复用 `internal/process.ObserveWithRetry`，在本次启动的
  同一 deadline 内最多观察 3 次，固定 200 ms 退避，单次取证总上限 12.4 s；单条平台命令仍为 2 s。
  取消会中断平台命令与退避，deadline 先到则停止采集并按 unknown 上报，不重新申请启动预算。
- `permission-denied`、`malformed-platform-data`、`unsupported-platform`、`cross-or-unknown-scheme`
  是确定性 unknown，不重试（首次即确定时 `attempts:1`）。可重试原因及总预算详见
  [状态基础 §3](state-foundation.md#3-进程身份)。
- `missing`：端口归属证明之后进程已退出（或 PID 已被复用），这属于启动失败，不是“身份不可用”；
  用 `WHISTLE_START_FAILED`，让 Agent 重试整条命令，而不是去查平台命令。
- 只有 live token 才能继续；token scheme 未知是确定性事实（实现或版本不一致），不重试。

| 观察结果 | 错误码 | details |
| --- | --- | --- |
| live + token scheme 已知 | 无（继续 `spawn-observed`） | — |
| `unknown`（重试用尽或 deadline 先到） | `SESSION_PROCESS_IDENTITY_UNAVAILABLE` | `stage:"identity"`、`status:"unknown"`、`reasonCode`（`internal/process` 的 `UnknownReason`，如 `timeout`、`permission-denied`、`io-failed`、`malformed-platform-data`）、`attempts`、`pid` |
| `missing`（首次或重试期间） | `WHISTLE_START_FAILED` | `stage:"identity"`、`status:"missing"`、`attempts`、`pid` |
| live 但 token scheme 未知 | `SESSION_PROCESS_IDENTITY_UNAVAILABLE` | `stage:"identity"`、`status:"unknown-scheme"`、`attempts`（首次即确定时为 1）、`pid` |

细节约束：

- 重试中的身份读取不消费 candidate 尝试预算，也不换端口：失败仍然按该 candidate 的具体错误返回并走同一
  回滚路径（清理完整则删除 creating state 与 name 预留，不完整则进入 needs-recovery）。
- 启动、stop/kill、回滚与 running 健康证明共用同一机制；锁 owner 身份读取也在发布锁之前重读，
  以避免 auto-attach 因一次平台抖动失败。重读用尽的 unknown 仍当 busy/失败/residual，所有权证明
  与 signal 范围不变；`SESSION_AUTO_ATTACH_FAILED` 也可能来自其它 attachment/锁/状态错误，不能仅凭该码归因。
- `attempts` 是实际采集次数；调用前预算已耗尽或已取消时可以为 0。错误码及 details 字段集合不变。
- `details.status` 没有 `reused` 分支：单次 `Observe` 只回答 live/missing/unknown，没有期望 token 可比，
  PID 复用只能表现为 `missing`（旧进程已不在）或之后的 `Compare` 结果，不在这一步单独上报。

## 9. 公开输出（`dataVersion: 2`）

```json
{
  "changed": true,
  "recovered": false,
  "previousLifecycle": null,
  "session": {
    "session": { "id": "<uuid>", "name": "ios-login", "kind": "managed", "lifecycle": "running", "createdAt": "..." },
    "durable": {
      "revision": 8,
      "statePath": "/Users/example/.w2x/sessions/<uuid>/session.json",
      "launchIntent": { "requestCache": { "size": 3000, "source": "default" }, "plugins": { "mode": "default", "requested": [] } },
      "attachments": { "status": "verified", "count": 1, "workspaces": [{ "path": "/repo/app", "attachedAt": "..." }] },
      "storage": "w2x-go1-<uuid>-<hex>",
      "currentRun": { "storage": "...", "bindHost": "0.0.0.0", "port": 8899, "whistleVersion": "2.10.9", "lanUrls": ["http://192.168.1.10:8899"], "startedAt": "..." },
      "recording": null,
      "creationCommit": null
    },
    "health": { "status": "healthy", "probeScope": "full", "observedAt": "...", "version": "2.10.9", "bindHost": "0.0.0.0", "port": 8899, "lanUrls": ["..."] },
    "warnings": [],
    "hints": []
  }
}
```

- 注入时 `durable.profiles` 为 `[{level,name,layer,path,digest}]`，无注入省略；list/status 共用，
  text 显示同样信息。元数据始终表示创建时选择，不是当前文件或当前生效规则的证明。
- running durable 含 `recording:null`（创建时没有 open Round），后续可投影活跃 Round；不含 Collector 字段，w2x 没有第二份流量缓存。
- **不返回** identity nonce、generated config 内容、plugin 本地路径；`discovered` plugin 清单只存在内部
  state，不进入 public DTO。
- `health` 是本次 full preflight 的观察结果（`healthy/full`），不是永久网络事实。
- 成功返回时 `attachments.count` 至少为 1：`session new` 已自动 attach 当前 workspace，且
  `creationCommit` 已清为 null。Hints 固定为两个不含命令的说明：`SESSION_PERSISTS` 与
  `SESSION_CONFIGURE_DEVICE_PROXY`。
- text 输出用同一份 DTO 渲染：name/uuid、lifecycle、health、Whistle 版本与 HTTPS capture、storage、
  local control URL、request cache 与 source、plugin mode/requested 数、state 绝对路径、LAN URL 列表。

### 9.1 版本依据

首次发布即为无 Collector/第二缓存形状，`session.new` 与其他生命周期命令保持
`dataVersion: 2`。汇总见 [COMMANDS §2.3](COMMANDS.md#23-数据版本)。

## 10. 创建协议约束与理由

| 项目 | 行为 | 约束与理由 |
| --- | --- | --- |
| Collector / 第二缓存 | 不存在；preflight 只做 Whistle HTTP/metadata/identity/capability | 不维护第二份流量缓存 |
| 自动 attach | `auto-attach-pending` → epoch/journal 事务 → name active → marker clear | public success point 必须晚于绑定验证与名称激活；见 [session-attach.md](session-attach.md) §6 |
| candidate checkpoint | `candidate-planned → spawn-started → spawn-observed → preflight` | 没有 Collector；running 用单次 CAS 发布 |
| name 记录 | name/sessionId/operationId/phase/timestamps | 状态层不固化 attachment 事务；摘要存在 state 的 operation 里 |
| 清理完整的失败 | 删除 creating state 与 name 预留，保留原始错误 | 没有 residual 就不占用名称，也不制造无意义的 needs-recovery |
| 只有 reserved 记录 | 有完整创建快照则校验输入后重放；尚无快照时用当前输入重新规划 | 快照先于 state 发布，不能重读 profile 改写已冻结内容 |
| staging 目录 | `runtime/configs/<candidate>.json` | 与 `internal/whistle/plan` 的布局一致 |
| Whistle 版本 | 只支持 2.10.9，版本不符直接失败 | ADR 0016 支持矩阵 |
| `dataVersion` | 2（见 §9.1） | 首次对外发布即为无 Collector 形状 |

## 11. 初始 workspace attachment 的完成顺序（已实现）

`session new` 现在按以下固定顺序收尾（实现细节见 [session-attach.md](session-attach.md) §6）：

1. 首次 durable creating 写入前调用 `attach.Service.AutoAttachPlanFor` 冻结 canonical
   `autoAttachPlan`（cwd、binding root/hash、expected binding digest、operationId）。
2. preflight 通过后同一次 CAS 发布 `running + auto-attach-pending`。
3. 释放 session 锁后执行 `new-commit` attachment 事务，把 marker 单向推进为
   `attachment-verified-name-pending`。
4. name 锁把记录 `reserved → active`。
5. 重新取得 session 锁，验证冻结绑定仍 exact，再以 session CAS 清除 marker（public success point）。

失败时返回 `SESSION_AUTO_ATTACH_FAILED`，保留已证明健康的 running 实例与 marker，由同名 `new`
或原 workspace 的显式 attach 继续收敛；其它 workspace 的 attach 返回
`SESSION_CREATION_COMMIT_PENDING`。

## 12. 验证

- `make check`（gofmt、vet、默认/race/personal 测试、两种 flavor 构建）。
- 单测覆盖：输入预检不产生文件（含 `--plugin` 超过 32 个的 usage 预检）、同名 running/stopped/
  needs-recovery、锁被占、显式端口冲突（含探测后 spawn 前被占用的 `SESSION_PORT_IN_USE`）、自动端口
  milestone 前碰撞换端口、3 次碰撞、milestone 后失败不换端口、30 秒 deadline（毫秒级注入）、取消、
  回滚完整/不完整两条路径（含“证明成立但 stop 未收敛”保留 residual 的时序）、每个 checkpoint 之后崩溃
  的重启行为、reconcile 之后的候选预算与有界退休历史、reserved-only 崩溃窗口、retry 输入冲突、
  running+reserved 收敛、checkpoint 先落盘再 effect、cleanup checkpoint、DTO 字段顺序与 text/hints。
- 启动阶段身份读取（§8.1）单测：第一次 `unknown`、第二次 live 时创建成功；连续 `unknown` 用尽重试后报
  `SESSION_PROCESS_IDENTITY_UNAVAILABLE` 且 details 带 `status`/`reasonCode`/`attempts`；重试期间变成
  `missing` 报 `WHISTLE_START_FAILED`；scheme 未知不重试；deadline 先到时不再重试；三种失败都照旧回滚。
- 自动 attach 相关单测：成功路径 `attachments.count == 1` 且 marker 已清；name 激活失败返回
  `SESSION_AUTO_ATTACH_FAILED` 并保留 marker；name 已激活、只有 name 锁释放失败时返回
  `SESSION_LOCK_RELEASE_FAILED` warning 并继续清除 marker；同名 `new` 只完成收尾、不重新 spawn。
- `//go:build integration`：真实 Whistle 2.10.9 + 临时 HOME/WHISTLE_PATH 下执行
  `w2x session new <name> --no-global-plugins`，断言 running、端口上 Whistle 身份（server-info/status/nonce）
  匹配、`curl -x` 经代理访问本地 httptest 服务，并用 `proc` 的 stop 收尾且无 residual；另有
  workspace attachment 闭环用例（见 [session-attach.md](session-attach.md) §10）。
  沙箱禁止 `/bin/ps`（setuid）时整例 `t.Skip`，因为 mutation 锁与 stop 所有权证明都依赖真实 birth identity；
  宿主机命令：

  ```bash
  W2X_TEST_NODE=/path/to/node \
  W2X_TEST_WHISTLE_CLI=/path/to/node_modules/whistle/bin/whistle.js \
  go test -tags integration -timeout 10m ./internal/commands/session/ -run Integration -count=1 -v
  ```

- CLI 冒烟（临时 HOME）：`w2x session new --help`、非法 name（exit 2、`SESSION_NAME_INVALID`）、
  未知参数（exit 2、`CLI_UNKNOWN_OPTION`）。

## 13. 后续工作

- `session start/stop`、`session attach/detach`、`session kill`、`session list/status` 均已实现（见
  [session-stop-start.md](session-stop-start.md)、[session-attach.md](session-attach.md)、
  [session-kill.md](session-kill.md)、[session-query.md](session-query.md)）。
- `session new` 在 name 映射缺失时先查同名未完成 kill 回执（`create.Deps.KillReceipts`），存在即返回
  `SESSION_KILL_IN_PROGRESS` 并给出 `w2x session kill <uuid>` 的 retry hint。
- `session status --wait`（ADR 0016 已推迟）。
- Round：`session new` 只发布 `activeRound: null`；open Round 的 phase 判别 union 与 `record start/
  stop/abort` 属于后续包（见 [session-state.md](session-state.md)、[session-query.md](session-query.md)）。
