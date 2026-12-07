# `w2x session kill` 与 kill receipt

- 状态：已实现（除 `session status --wait` 按 ADR 0016 推迟外，session 命令组已全部实现；
  session-group 复审已完成，本次为统一修复）
- 代码：`internal/session/kill`（用例）、`internal/session/killstore`（回执账本与 kill-audit 锁）、
  `internal/session`（state/name 收尾入口）、`internal/commands/session`（命令）
- 相关契约：[总设计 §3/§7](DESIGN.md)、[命令契约 §1.1](COMMANDS.md)、
  [Session 持久状态](session-state.md)、[`session new`](session-new.md)、
  [`session stop/start`](session-stop-start.md)、
  [Whistle 2.10.9 进程契约](contracts/whistle-2.10.9-process.md)
- 测试：`internal/session/kill/*_test.go`、`internal/session/killstore/*_test.go`、
  `internal/commands/session/*_test.go`；集成用例带 `//go:build integration`

命令与安全边界由本文及相关契约定义。w2x 没有 Collector、Live Store、Round
流量与第二份流量缓存；Rules/Values 的 canonical 存储与 Round 指针（`activeRound`）已接入，Round 的完整
账本仍由后续包实现。

## 1. 命令形态

```text
w2x session kill <session> [--force]
```

- descriptor `session.kill`，`dataVersion: 2`（与 `session.new/start/stop` 同一批命令的版本）。
- `<session>` 是**必填**的显式 positional：exact lowercase UUID v4 或 exact current session name，
  不做 trim、不折叠大小写。省略 positional 或给出额外 positional 都是 `CLI_ARGUMENT_INVALID`
  （exit 2），不会退回 `W2X_SESSION` 或 workspace attachment。
- `--force` 只绕过多 workspace 共享保护，不绕过 ownership/path 证明，也不改变目标解析。
- 成功 data 是 receipt 形状（不是 `SessionStatusItem`，因为 Session 已经不存在）：

```json
{
  "changed": true,
  "session": { "id": "<uuid>", "name": "ios-login" },
  "operationId": "<uuid>",
  "previousLifecycle": "running",
  "deletedAt": "2026-11-20T10:00:00.000Z",
  "abortedRounds": [],
  "detachedWorkspaces": [],
  "resources": {
    "process": "deleted",
    "sidecars": "deleted",
    "storage": "deleted",
    "runtime": "deleted",
    "operations": "absent",
    "config": "deleted",
    "state": "deleted",
    "workspaceBindings": "skipped"
  }
}
```

- 资源状态取值只有 `pending | deleted | absent | skipped`；成功返回时不会出现 `pending`。
- 不公开 nonce、API PID、birth token、generated config、内部 storage/runtime 路径或删除内容。
- 幂等 retry（UUID 已删除）返回 exit 0、`changed: false` 与 `SESSION_ALREADY_KILLED` warning；如果这次
  真实删除曾 abort 一个 open Round，retry 仍会追加 `SESSION_ACTIVE_ROUND_ABORTED`。
- `abortedRounds` 首版最多 1 条（同一 Session 同时最多一个 open Round）。

## 2. 流程

```text
validate selector
  → 只读解析（current state 或回执；reserved name + 缺失 state ⇒ reservation-only 目标）
  → 获取 session lock → 重新读取 state
  → durable completing 的 Round 先按 normal terminal 收敛并清指针（见 §4.1）
  → 准入证明（失败：保持原 state，零副作用，SESSION_OWNERSHIP_UNPROVEN）
  → kill-audit 锁内预留 prepared-capacity 回执（含 live claim；容量不足 ⇒ 零副作用）
  → killing commit（state CAS，不可逆；open Round 同时 fence 成 aborting；receipt 可保持 prepared）
  → Round 终态（`round.json`）→ 清 killing 的 Round 快照
  → 分批删除：process → storage → runtime → operations → config → state（每批 checkpoint）
  → 回执 resources-deleted → 删除 session state → 释放 session lock
  → 回执 completed/nameMappingFinalized:false
  → name lock → kill-audit lock：删除 exact name mapping，置 nameMappingFinalized:true
```

- 已有 `killing` state 时从 `operation.resources` 的单调进度继续，不重新做准入证明。
- `committed-killing` 阶段一旦产生就不再取消：`start/stop` 对 `killing` 固定返回
  `SESSION_KILL_IN_PROGRESS`，唯一出路是用同一 UUID 再 `kill`。
- 命令只持 session lock（`session lock → kill-audit lock` 是唯一允许的嵌套）；name 收尾在释放
  session lock 之后进行，name lock 永不与 session lock 嵌套。

## 3. 准入证明（destructive 之前）

run/candidate 的 birth identity、完整 live proof、process 批次内的 signal 前复核与退出确认均复用
[统一身份重读](state-foundation.md#3-进程身份)：只对 `timeout`/`io-failed` 最多观察 3 次，固定
200 ms 退避，每次取证总上限 12.4 s，并受当前阶段 context/deadline 约束。kill claim 自身采集与
旧 claimant 的 stale 判定使用同一机制；其它 unknown 立即失败/按 busy，用尽后也不授权接管或删除。
重读只为取证，不重新执行 process 批次、重复发信号或放宽 nonce/birth/lineage 证明。

`SESSION_KILL_INCOMPLETE` 的 `pendingStep:process` / `reasonCode:STOP_INCOMPLETE` 只表示底层
stop 没有证明 Complete；它可能来自身份未知、仍存活的主/子进程、进程树快照失败或 artifact 清理失败，
不能单凭该码断言平台命令超时。恢复仍沿原 checkpoint 继续。


| durable lifecycle | 证明 | 失败结果 |
| --- | --- | --- |
| `running` | 记录的 run PID birth token `same` ⇒ `proc.ProveOwnership` 完整组合证明（metadata/API PID/storage/nonce/argv/birth） | `SESSION_OWNERSHIP_UNPROVEN` |
| `running`，PID `missing` | 端口不得再以本次 run 的 identity nonce 应答 | 仍在应答 ⇒ `SESSION_OWNERSHIP_UNPROVEN` |
| `running`，PID `reused`/`unknown` | 不适用 missing 分支 | `SESSION_OWNERSHIP_UNPROVEN` |
| `stopped` | 校验 storage 归属（logical storage 前缀 + basename + customDirsRoot 父目录 + 非 symlink） | `SESSION_KILL_UNSAFE_PATH` |
| `stopping` / `needs-recovery(origin=stop)` | 已记录 `process-gone` checkpoint 视为进程消失；否则按 `running` 的证明 | 同上 |
| `creating`/`starting`/`needs-recovery(new\|start)`，candidate `planned` | `CheckCandidateArtifactsAbsent`：还没有 spawn，config/metadata/error 必须都不存在 | 存在 ⇒ `SESSION_OWNERSHIP_UNPROVEN` |
| 同上，candidate `spawn-observed`/`preflight` | 用 candidate 的 API PID + birth token 走同一套 `missing`/`same` 证明 | 同上 |
| 同上，candidate `spawn-started`（无 observation） | 不做 token-scoped discovery，直接 fail closed | `SESSION_OWNERSHIP_UNPROVEN` |
| `creating` reserved（无 candidate） | 没有进程/storage 可证明 | — |

- legacy metadata fallback 只允许保持 absent：出现即所有权异常，既不 signal 也不删除。
- commit 之后的恢复路径**不再用 nonce 拒绝**：`resources.process` 仍 pending 时，PID `same` 才做
  完整 live proof（nonce 守卫在里面），`unknown` 返回 `SESSION_OWNERSHIP_UNPROVEN` 等下次重试，
  `missing`/`reused` 直接当作“没有 owned root”继续清理。否则 Session 会永久卡在 `killing`。
- 多 workspace guard（已接入 attachment 证明）：先按 reverse index 直读每个对应 hash 目录并验证
  forward binding，分类 `active`（路径仍存在）/`orphan`（明确 ENOENT）/`uncertain`
  （permission/timeout/identity mismatch）。只有 active 计入 guard；多于一条且没有 `--force` 时返回
  `SESSION_SHARED_BY_WORKSPACES`（含安全的 workspace 数量与路径、`--force` typed hint），零副作用；
  `uncertain` 在任何 destructive mutation 之前返回 safety error，`--force` 也不能绕过。
- 索引不一致（forward absent 或字段不 exact）时执行 2 秒 bounded flat scan（非递归 readdir、≤ 32 条、
  第 33 条 `SESSION_ATTACHMENT_RECOVERY_LIMIT`、超时 `SESSION_WORKSPACE_SCAN_TIMEOUT`），成功时追加
  `SESSION_BINDINGS_RECOVERED` warning。schema/symlink/path/hash 不安全或目标不明确的 binding 不自动
  删除，返回 `SESSION_WORKSPACE_BINDING_CORRUPT`。

主进程已不在时照常删除，不追子孙、不扫描孤儿、不等待心跳。成功只证明本次受管资源删除批次
已收敛，不证明 Whistle 起的所有子进程都已消失，也不保证任意插件不会在退出前写文件。

## 4. 删除范围与顺序

固定批次（每批完成只写 state checkpoint；不写中间 receipt 镜像）：

| 批次 | 删除内容 | 校验 |
| --- | --- | --- |
| `process` | `proc.Stop`（所有权证明 → 发现一次子孙并复核 lineage/birth 后 SIGTERM → `w2 stop -S <storage>` → 有界确认退出） | 已证明 absent 时不发 signal；任何 residual 都让本批停在 pending |
| `storage` | `<customDirsRoot>/<encodeURIComponent(logicalStorage)>` | basename 含本 Session UUID；父目录 = 冻结 customDirsRoot；非 symlink；`storage.RemoveOwnedDirectory` 的层数/条目/类型上限 |
| `runtime` | generated config、canonical Starting metadata、error file，以及 `runtime/observers/<uuid>/` 观察者状态目录 | 每个路径必须在 `runtime/` 之下；非 symlink 普通文件/目录或不存在的路径。观察者目录由 `storage.RemoveOwnedDirectory` 逐层校验，符号链接或非普通文件让整批 fail closed（ADR 0019 R33） |
| `operations` | `operations/<uuid>` | basename = UUID，父目录是 w2x owned operations 根；非 symlink |
| `config` | `sessions/<uuid>/{rules,values,records}`（检查点 2 的 Rules/Values/Record 子树，含 Round 账本） | 每个 basename 是固定配置目录名；父目录 = 本 Session 目录；非 symlink；有界递归（深度 8、单层 8192、总计 100k 条），超出即 fail closed |
| `state` | 先 detach-all（删除全部 workspace binding 并清空 reverse index），再删除 `sessions/<uuid>/diagnostics/`（owned 目录规则），然后删除 `session.json` + 空目录（unlink → fsync → rmdir → fsync 父目录） | binding 走同一 attachment 事务协议；目录内只允许 `session.json`、已知配置目录名与 `diagnostics`；其他未登记内容仍 fail closed。`diagnostics` 必须在 `rmdir` 之前删掉，否则目录非空会让本批次失败 |

runtime 文件同批删除后按父目录各同步一次；metadata/error 共用屏障，absent 重试也同步现存父目录。
同步失败保持 runtime pending，不发布完成 checkpoint。这里仍用 `File.Sync`（Darwin `F_FULLFSYNC`），
不使用锁的普通 fsync。

config 三棵子树整批删除后只同步一次 Session 父目录，先于 config 完成 checkpoint；retry 即使均 absent
也补齐该屏障。diagnostics 删除不单独同步，与 state unlink 共用后续 Session 目录屏障。
state-absent/resources-deleted 恢复仍在 session 锁下清理 diagnostics 与空 UUID 目录，再发布 completed；
否则掉电在共享屏障之前可能只保留 state 删除、让 diagnostics 复活后被跳过。未知内容仍 fail closed。

`diagnostics/` 是 Session 命令诊断日志（[diagnostics.md](diagnostics.md)）：它随 Session 生命周期
存在，`session stop` 保留，kill 的 `state` 批次把它当作已登记内容按 owned 目录规则删除；回执与输出
schema 不变，诊断删除的结果记在既有的 `resources.state` 里。如果并发命令在删除之后又创建了它，
`rmdir` 会失败并让 kill 返回 `SESSION_KILL_INCOMPLETE`；同一 UUID 重试即收敛。

**绝不删除**：Whistle 全局 CA、全局 plugin 安装、其他 storage、其他 Session 的 state/name/binding、
`~/.w2x` 下不属于目标 Session 的任何东西（包括 `profiles/`、personal 数据），以及 `locks/`、`receipts/`、`runtime/` 根目录本身。
单测 `TestKillPreservesOutOfScopeResources` 专门断言这些文件在 kill 之后仍然存在。

- 任一批次无法在预算内证明完成 ⇒ `SESSION_KILL_INCOMPLETE`：保留 `killing`/checkpoint，details 含
  `completedSteps`/`pendingStep`/`retryable: true`/`attachmentsRemoved`，hint 复用本次完整 kill argv
  （含原 `--force`，UUID 为目标）。下一次 kill 只继续未完成批次。
- `pendingStep:process` 时 details 附加 `residuals` 数组，与 `SESSION_STOP_INCOMPLETE` 同形：
  每项 `{kind,reasonCode}`，已知时另带 `pid` 或 `path`。本次底层 Stop 的 residual 经同一安全映射与
  数量上限后带出，不输出内部 Target、nonce 或 birth token；原 `reasonCode:STOP_INCOMPLETE` 等
  顶层原因不改。STOP_COMMAND_FAILED、OWNERSHIP_UNPROVEN、STOP_INCOMPLETE 三种失败都在
  residual 为空且 Stop 给出 Reason 时补一条 process/Reason；stopErr 没有 Reason 时使用错误自身的
  稳定 code（未分类错误为 CLI_INTERNAL_ERROR），STOP_INCOMPLETE 没有 Reason 时仍用 stop-incomplete。
  Stop 未证明归属且未给出任何诊断，或在调用 Stop 前就因预算、锁、control client 或 Round 终态失败时，
  数组可能为空，表示本次没有底层停止诊断，**不是已无残留**。
  其它 pendingStep 不增加该字段。它只描述本次失败，不写进回执、不额外调用 Stop、不猜测修复 lineage。

- 预算：进程批次 15 秒、删除批次 30 秒（`kill.Limits`，单测注入毫秒级/纳秒级值）。已开始的批次必须
  等到可记录结果，因此这些数字不是整个命令的强制 wall-clock 上界。
- `storage` 批次失败返回 `reasonCode: STORAGE_DELETE_FAILED`，并照常走 `SESSION_KILL_INCOMPLETE`
  的统一出口：details 带 `pendingStep: storage`、`retryable: true`，hint 是同一 UUID 的完整 kill
  argv（`SESSION_RETRY_KILL`）。retry 时 process 已是终态、只重试 storage 及之后的批次，所以目录
  一旦可删（例如外部写者退出、权限恢复）重试就会成功。不承诺所有孤儿已经退出：快照外 pfork 或 root 原已消失时的子孙可能残留到心跳超时
  （约 40 秒），外部写者仍可能影响 storage 删除。这是有意沿用的 Whistle 行为，不增加补偿清理。
- state 批次必须在 `attachments → sorted sessions` 锁序下执行 detach-all，因此它会先释放 kill 持有的
  session 锁、完成 attachment 事务后再重新取得 session 锁；`session lock → attachments lock` 的嵌套是
  禁止的。detach-all 失败返回 `SESSION_KILL_INCOMPLETE`（`pendingStep=state`），同一 UUID 重试幂等
  继续；回执的 `detachedWorkspaces` 与 `resources.workspaceBindings` 使用真实结果。
- 每个 effect 边界都 `AssertOwned` 复核 session lock；锁丢失 ⇒ `SESSION_KILL_INCOMPLETE`，不再删除。

### 4.1 Round（`activeRound`）的接线

下表是尚未有终态账本时的发布行为。若 stop/abort 已写出符合 fence 分类的终态，kill 先沿用已提交的全部事实（包括 cleanup、cause、时间与最终 revision），重走 `PublishRoundTerminal` 补齐计数，再清指针。终态账本不可改写；stopped/aborted 与 fence 相反时仍报 `ROUND_TERMINAL_CONFLICT`，不 signal。

kill 不因 open Round 而拒绝，但也不会把 Round 声明成正常完成：

| commit 前的 durable phase | kill 的处理 | 回执/结果 |
| --- | --- | --- |
| `completing` | 先按该 fence 完成 normal terminal：写 `round.json`（`status: stopped`、`cause: stop`、`cleanup.recordRules: discarded-with-session`），再 CAS 清 Session 指针，然后继续准入证明 | 不报告 aborted；`abortedRounds` 为空 |
| `registering` / `active` / `aborting` | 在 killing commit 里一并转成 `aborting`，写 `abortOwner: <killOperationId>`；commit 后第一件事是写 `round.json`（`status: aborted`、`cause: session-kill`、`cleanup.recordRules: discarded-with-session`），再清 killing 快照 | 回执 `abortedRounds` 记录该 round ID，结果附 `SESSION_ACTIVE_ROUND_ABORTED` warning |
| 无 open Round | 与旧行为一致 | `abortedRounds` 为空数组 |

- Round 终态账本由 `internal/config/store` 的 `PublishRoundTerminal` 写：布局固定为
  `sessions/<uuid>/records/<record-name>/rounds/<round-id>/round.json`，create-if-absent，已存在时只接受
  逐字节相同的重试，不同终态 fail closed（`RULES_CANONICAL_STATE_INVALID`，`reasonCode:
  ROUND_TERMINAL_CONFLICT`）。Record 定义不存在时视为“没有账本可写”而不是错误。
- 账本是**完整 v2 字段**（identity、sequence、起始 revision、终态、cleanup），并与
  `record.json` 计数器（`roundCount/lastRoundId`）一起推进；因此 kill 写出的终态能被
  `record rounds`/`record status` 读出。`cleanup.recordRules` 用 `discarded-with-session`：kill 的终态在
  进程批次之前写入，Record list 随该实例与 storage 一起删除，w2x 没有单独 read-back（见
  [round-lifecycle.md](round-lifecycle.md) §2.2）。Record Rule HEAD 的 `activeRound:null` 清理由 Round
  生命周期负责；kill 的目标 Session 随后整体删除。
- 终态写入失败（例如账本已是另一条终态）返回 `SESSION_KILL_INCOMPLETE`（`pendingStep: process`、
  `reasonCode: ROUND_TERMINAL_FAILED`），保持 `killing` 与 aborting 快照，不发送 signal、不删除资源。
  下一次 kill 只重试 Round 终态，然后继续批次。
- crash 之后重试从 durable 事实恢复：killing 快照仍带 aborting → 继续写终态并清快照；快照已清但回执有
  `abortedRounds` → 直接按回执恢复同一 warning，不重复写终态。

## 5. kill receipt

- 账本：`<HOME>/.w2x/receipts/kill-receipts.json`，`0600`、原子写、只由 `kill-audit` 锁保护。
- schema `schemaVersion: 2`，字段顺序固定、严格解码（重复 key/未知字段/尾随内容/规范形状不符都拒绝，
  重新编码逐字节比较）。写出一律是 v2。
- 单条上限 256 KiB，整本上限 10 MiB；`attempts` ≤ 20、`warningCodes` ≤ 20、`detachedWorkspaces` ≤ 32、
  `abortedRounds` ≤ 1（每项必须是 UUID v4）。
- **v1 账本（检查点 1 写出）**：v1 回执没有 `resources.config` 和 `abortedRounds`。检查点 1 已交给用户使用，
  真实 HOME 里有 v1 账本，所以 reader 读到 v1 时在内存里升级，不就地改写文件；下一次因为别的原因写账本时
  整份写成 v2。升级规则：
  - `abortedRounds` 记为 `[]`：检查点 1 没有 Round。
  - `phase: completed` 的回执 `config` 记为 `absent`：检查点 1 的 Session 没有配置子树，kill 已经完成。
  - 没完成的回执 `config` 记为 `pending`：`completedSteps` 里没有 `config`，重试 kill 时会走 `config` 批次，
    配置子树不存在时这一批的结论是 `absent`，然后照常走 `state` 批次。
  - v1 按 v1 自己的 wire 类型严格解码、按 v1 形状逐字节比较，校验没有放宽：v1 回执带 `config` 或
    `abortedRounds` 判 corrupt。
  - 文档版本与回执版本必须一致：v1 文件里出现标 2 的回执、v2 文件里出现标 1 或缺新字段的回执，都判 corrupt。
    已交付的二进制不会写出混合版本，出现了就说明文件被别的写者改过，不去猜哪一层的版本号可信。
  - kill 中途断掉时，检查点 1 在 `session.json` 的 killing 状态里也留了不带 `config` 的资源列表。
    这份 v1 state 由 `internal/session` 的 reader 在内存里升级（`config` 补成 `pending`），重试 kill 会先走
    `config` 批次确认配置子树不存在、再继续 `state` 批次；见 [session-state.md](session-state.md) §3。
- 新写序：`prepared-capacity → resources-deleted → completed`。state 存在时以 killing state 为权威，
  receipt 可停在 prepared；commit 和 process/storage/runtime/operations/config 五批不再镜像。
  `resources-deleted` receipt 必须在删除 state 之前持久化，不能省略。
- 旧 `committed-killing` 及各批进度 receipt 仍严格接受。prepared 与 matching killing state 组合
  从 state 的单调资源进度继续，不重新抢占 claim，也不重做已 checkpoint 的批次；state-absent 矩阵不变。
- `prepared-capacity` 必带 live claim `{claimToken, pid, processStartId, claimedAt, expectedStateDigest}`
  （reservation-only 回执的 `expectedStateDigest` 为 null）。claimant 拿不到自身 birth token 时返回
  `SESSION_PROCESS_IDENTITY_UNAVAILABLE`，绝不写一个只有 PID 的 claim。
- claim 仍是 live/unknown ⇒ `SESSION_BUSY`，不抢占、不覆盖；claimant PID 已 `missing`/`reused` 时才
  接管同一条回执（换成新的 operation 与 claim，`expectedStateDigest` 重新计算）。
- `prepared-capacity` 的容量预留把“本次回执还能增长到单条上限”的余量一起算入 10 MiB；不足时返回
  `SESSION_KILL_RECEIPT_CAPACITY` 且零副作用（没有 attachment/state/process/storage mutation）。
- 淘汰顺序：30 天过期（只从 completed 的 `deletedAt` 起算）→ 同名超过 20 条时最旧 → 全局最旧。
  `prepared-capacity | committed-killing | resources-deleted` 与 `completed/nameMappingFinalized:false`
  永不淘汰。
- 只读 lookup 隐藏 eligible 过期回执但不改写账本；`new/kill` 写入时顺带 cleanup，没有后台 GC。
- repeated kill 追加 bounded attempt 摘要（`{attemptedAt, previousPhase, outcomeCode, completedStep,
  pendingStep}`）；幂等 retry 只更新 `idempotentRetryCount/lastRetriedAt` 与摘要，不刷新 `deletedAt`、
  不伪造新的 deletion event。
- `completed/nameMappingFinalized:false` 表示 state 已删除但旧 name mapping 还需要回执解释：任何
  unrelated cleanup 都不能淘汰它，后续 kill 只完成 name 收尾。
- state-absent 矩阵（`kill <uuid>` 视角）：

| 回执状态 | `kill <uuid>` |
| --- | --- |
| 没有回执 | `SESSION_NOT_FOUND`（在获取任何锁之前判定） |
| `prepared-capacity`，target=name-reservation | live/unknown claim ⇒ `SESSION_BUSY`；否则接管并完成收尾 |
| `prepared-capacity`，正常目标 | `SESSION_KILL_RECEIPT_CORRUPT`（不猜资源路径） |
| `committed-killing` | `SESSION_KILL_RECEIPT_CORRUPT` |
| `resources-deleted` | 收敛 diagnostics/空 UUID 目录，再完成 terminal audit/name cleanup，`changed:false` |
| `completed/nameMappingFinalized:false` | 完成 exact name cleanup，`changed:false` |
| `completed/nameMappingFinalized:true` | exit 0、`changed:false`、`SESSION_ALREADY_KILLED` |

- exact name mapping 删除后先 fsync `names/`，再发布 `nameMappingFinalized:true`。目录同步失败则不发布
  finalized；重试看到映射已 absent 时仍补齐该屏障。同名映射已属于新 UUID 时不删除它。
- name selector 始终只解析 current mapping：没有 current mapping 就是 `SESSION_NOT_FOUND`，绝不按
  历史回执的 name 回退；同名新 Session 复用 name 后，旧回执只作为 UUID 的证据。

## 6. start/stop/status 与 `session new` 的衔接

- `start/stop/status/list` 的 UUID 只命中 `completed/nameMappingFinalized:true` 回执时返回
  `SESSION_ALREADY_KILLED`，不重建 state；其它回执（含 `resources-deleted`、`completed` 未收尾）
  返回 `SESSION_KILL_IN_PROGRESS`。生产装配把真实账本注入 `lifecycle.Deps.Receipts` 与
  `query.Deps.Receipts`（同一个 `killstore.Store`）；`session list` 只在条目本身被成功枚举时投影，
  UUID 已删除的条目不会再出现在枚举里，因此回执分支只在显式 selector（`status`）上可见。
- `start/stop` 遇到 durable `killing` 固定返回 `SESSION_KILL_IN_PROGRESS`。
- `session new`：name 映射缺失时先查同名未完成回执，存在即返回 `SESSION_KILL_IN_PROGRESS` 并给出
  `w2x session kill <uuid>` 的 retry hint（`create.Deps.KillReceipts`）。这条检查保证新旧 Session
  不会共享未完成的 destructive audit。

## 7. 错误码与 warning

| code | 退出 | 场景 |
| --- | --- | --- |
| `CLI_ARGUMENT_INVALID` | 2 | 缺少/多余 positional |
| `SESSION_SELECTOR_INVALID` | 2 | selector 不是 exact UUID/name |
| `SESSION_NOT_FOUND` | 1 | 没有 current state/name/回执 |
| `SESSION_ALREADY_KILLED` | 0（warning） | UUID 已删除的幂等 retry |
| `SESSION_KILL_IN_PROGRESS` | 1 | 目标 killing、未完成回执、或 `new` 撞到未完成 audit |
| `SESSION_BUSY` | 1 | 回执 claim 属于 live/unknown 进程 |
| `SESSION_LOCKED` | 1 | session/name 锁被有效 owner 持有，且有界等待（默认 10 s）后仍未释放 |
| `SESSION_OWNERSHIP_UNPROVEN` | 1 | 证明链不成立；零副作用 |
| `SESSION_KILL_UNSAFE_PATH` | 1 | 删除候选路径 basename/containment/类型校验失败 |
| `SESSION_SHARED_BY_WORKSPACES` | 1 | 多 active workspace 且没有 `--force` |
| `SESSION_ATTACHMENT_RECOVERY_LIMIT` | 1 | binding 证明/恢复超过 32 条 |
| `SESSION_WORKSPACE_SCAN_TIMEOUT` | 1 | 索引不一致时的 bounded flat scan 超时 |
| `SESSION_WORKSPACE_BINDING_CORRUPT` | 1 | binding 不安全或目标不明确；零 destructive mutation |
| `SESSION_KILL_RECEIPT_CAPACITY` | 1 | 账本无法为本次 kill 预留容量；零副作用 |
| `SESSION_KILL_RECEIPT_CORRUPT` | 1 | 账本/回执不可信，或回执与 state 组合不一致 |
| `SESSION_KILL_INCOMPLETE` | 1 | killing 已提交但清理无法证明完成；可 retry |
| `SESSION_STATE_IO_FAILED` / `SESSION_STATE_CONFLICT` / `SESSION_STATE_SCHEMA_INVALID` | 1 | 状态读写/CAS/schema |
| `SESSION_NAME_INDEX_CORRUPT` | 1 | name 索引与 state/回执不一致 |
| `SESSION_PROCESS_IDENTITY_UNAVAILABLE` | 1 | 拿不到 claim 需要的 birth identity |
| `CLI_COMMAND_CANCELLED` | 1 | 在 commit 之前取消 |

warning：`SESSION_ALREADY_KILLED`、`SESSION_PROCESS_ALREADY_GONE`、`SESSION_LIFECYCLE_RECOVERED`、
`SESSION_BINDINGS_RECOVERED`、`SESSION_ATTACHMENT_RECOVERED`、`SESSION_ACTIVE_ROUND_ABORTED`（details 只带
safe round ID）、`SESSION_LOCK_RELEASE_FAILED`。

`SESSION_PROCESS_ALREADY_GONE` 的 message 提醒：Whistle 子进程可能还在运行，会在心跳超时
（约 40 秒）后自行退出。该 code、输出 schema 与 dataVersion 不变。若当前已加载的持久 state
带 process residual，details 的 `previousProcessResidualReasonCodes` 返回其 reasonCode，按原顺序去重；
没有就省略 details。只读已有 residual，不带 PID/路径，不把它们当作本轮仍存活的证明，不新增写盘或扫描。
已有 process-gone checkpoint 以及 committed kill 的 missing/reused 恢复也给出相同提醒。
已删除 state 后的幂等回执不补造这些诊断，历史 reasonCode 不另存回执。

## 8. 删除协议约束

| 项目 | 行为 | 约束与理由 |
| --- | --- | --- |
| 资源类别 | process / sidecars / storage / runtime / operations / config / state / workspaceBindings | 只报告真实受管资源；`config` 是 Session 自有 Rules/Values/Record 子树 |
| `abortedRounds` | 回执与 DTO 均报告被 fence 的 Round | kill 必须如实报告 `activeRound` 的收尾事实 |
| commit 点 | killing state 的 revision CAS | 持 session lock 的 CAS 是不可逆线性化点，回执在删除 state 前补齐 |
| gate 细节 | long proof 冻结 binding 证明；short commit 只复核 state/claim + killing revision | binding 删除是 commit 之后的幂等批次 |
| kill-commit journal | killing state 先 CAS，随后同一事务协议删 binding | killing 不可逆、binding 只减不增；crash 后同一 UUID 重试收敛 |
| `detachedWorkspaces` | 来自 detach-all 批次的真实值 | 不填推测值 |
| candidate `spawn-started` | 无 observation 时返回 `SESSION_OWNERSHIP_UNPROVEN` | 不做 token-scoped discovery；宁可不删也不猜 signal |
| 回执阶段校验 | state CAS 成功后回执落后可由 state 补齐 | state 是单一权威来源 |
| 回执容量 | 固定 10 MiB；`Options.MaxStoreBytes` 仅供测试注入 | 让容量路径可断言，不必构造上万条回执 |
| 公开结果 | 独立 receipt DTO，不复用 `SessionStatusItem` | Session 已删除，lifecycle/health 会误导 Agent |

## 9. workspace attachment 的接入点（已实现）

`session kill` 现在按 [session-attach.md](session-attach.md) §7 使用 attachment 服务：

1. 长证明前先 reconcile pending journal；持有 session 锁后发现新的、涉及本 UUID 的 journal 时释放、
   reconcile 并重试（有界 3 次）。
2. `InspectForKillStable` 只按 reverse index 直读并验证 forward binding；索引不一致才进入 2 秒
   bounded flat scan，`uncertain` binding 在 commit 前安全失败。
3. `guardWorkspaces` 只按 active workspace 数量判断共享保护，`--force` 只绕过这一条。
4. state 批次释放 session 锁后调用 `CommitKillDetachAll`（journal kind `kill-commit`），随后重新取得
   锁删除 state；`detachedWorkspaces` 与 `resources.workspaceBindings` 是真实值。

## 10. 检查点 2 剩余部分

- Round 生命周期命令（`record start/stop/abort`）与完整 `round.json` 账本（sequence、boundaries、
  completeness、`terminal.store`、Record 计数器与 Record Rule HEAD 清理）属于后续包；本包只写最小终态，
  并且不清理临时 Record managed list（那需要活的 Whistle 与 Record 规则物化）。
- Round 账本目录随 `config` 批次一起删除（`records/<name>/rounds/` 已包含在该批次里）。
- `session status --wait` 的 `reason=session-killed` 分支（ADR 0016 已推迟）。

## 11. 验证

```bash
make check
```

- `killstore` 单测：prepared claim、live/unknown/stale claim、容量零副作用、30 天/同名 20 条/不可淘汰
  状态、只读 lookup 不改写、同名未完成查询、损坏账本、幂等 retry 与 attempt 上限、取消自己的 claim。
- `kill` 单测（假进程/身份/锁/时钟 + 真实 httptest control + 真实 config store）：active Round 的
  abort/终态/warning/`abortedRounds`、`completing` 的 normal terminal、aborting fence 后崩溃再 kill 收敛、
  账本终态冲突 fail closed；stopped/running/needs-recovery 成功；
  多 active workspace 的 guard/`--force`、binding 被真实删除、`detachedWorkspaces` 填充；
  PID 消失但端口仍以 nonce 应答被拒；unknown/reused/证明失败零副作用；容量不足零副作用；每个批次
  之后“崩溃”再 kill 能继续；commit 后 PID missing/reused 直接继续、unknown 拒绝；预算用尽返回
  `SESSION_KILL_INCOMPLETE` 并可继续；UUID 幂等；name 不回退历史；reservation-only；多 workspace
  guard 与 `--force`；symlink/越界路径拒绝；删除范围之外的文件仍然存在；`config` 批次删除
  `rules/values/records`、`diagnostics/`（已知内容，随 Session 删除）、符号链接的诊断目录/条目、
  以及未登记的 state 目录内容仍然 fail closed（各有用例）。
- `commands/session` 单测：kill help/缺少 positional/不存在目标；`start/stop` 用 UUID 命中 completed
  回执返回 `SESSION_ALREADY_KILLED`；生产装配（真实 `New`/`Module`）断言关键依赖非 nil 并执行一次
  不触发进程操作的 kill 路径。
- `//go:build integration`：真实 Whistle 2.10.9 + 临时 HOME/`WHISTLE_PATH` 下
  `new → curl -x → kill`（断言进程退出、storage/runtime 删除、receipt 完成、再次 kill 幂等），
  `new → stop → kill`，以及 `TestIntegrationImmediateSessionStopAndKill`（`new` 后立即 stop/kill，
  重复 10 轮；stop 断言主 PID 与全部子孙 birth token 消失且 storage 保留，kill 断言 storage 批次
  删除成功）。darwin 的 mutation 锁身份与所有权进程表改用进程内 sysctl，不再以 `/bin/ps`
  执行权限决定 skip；内核身份数据不可读时跳过，沙箱的本地监听限制仍需宿主机集成验收。
  PID/PPID 树 + birth token 的所有权规则、signal 范围与回执格式不变：

  ```bash
  W2X_TEST_NODE=/path/to/node \
  W2X_TEST_WHISTLE_CLI=/path/to/node_modules/whistle/bin/whistle.js \
  go test -tags integration -timeout 15m ./internal/commands/session/ -run Integration -count=1 -v
  ```

- CLI 冒烟（临时 HOME）：`session kill --help`、缺少 positional（exit 2、`CLI_ARGUMENT_INVALID`）、
  不存在的 Session（`SESSION_NOT_FOUND`，不创建任何状态目录）。
