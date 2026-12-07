# `session stop` 与 `session start`

- 状态：已实现（除 `session status --wait` 按 ADR 0016 推迟外，session 命令组已全部实现；
  session-group 复审已完成，本次为统一修复）
- 代码：`internal/session/lifecycle`（用例）、`internal/session/provision`（与 `session new` 共用的
  candidate 装配）、`internal/session/status`（三个 lifecycle 命令共用的公开投影）、
  `internal/commands/session`（命令）
- 相关契约：[总设计 §3/§7](DESIGN.md)、[命令契约 §1.1](COMMANDS.md)、
  [Session 持久状态](session-state.md)、[`session new`](session-new.md)、
  [Whistle 2.10.9 进程契约](contracts/whistle-2.10.9-process.md)
- 测试：`internal/session/lifecycle/*_test.go`、`internal/commands/session/*_test.go`；集成用例带
  `//go:build integration`

命令与安全边界由本文及相关契约定义。w2x 没有 Collector、没有第二份流量缓存；
workspace attachment 事务见 [session-attach.md](session-attach.md)，Round 与 Rules/Values 属于检查点 2。

## 1. 命令形态

```text
w2x session stop [session]
w2x session start [session] [--port <port>] [--rebuild-rules]
```

- descriptor `session.stop` / `session.start`，`dataVersion: 2`（与 `session.new` 同一个
  `SessionStatusItem` 形状）。
- 两者都是 unary，支持 json/text；位置参数 0..1 个，优先级固定为
  **显式 positional > `W2X_SESSION` > 最近 workspace attachment**（见 §7）。完全没有目标来源返回
  `SESSION_TARGET_REQUIRED`。
- `--rebuild-rules` 已注册，是 **stopped Session** 的显式授权入口：用本地 canonical revision 覆盖
  drift 的 w2x-owned managed lists。running Session 上使用它返回
  `SESSION_REBUILD_RULES_REQUIRES_STOPPED`（应改用 `w2x rules rebuild`）；它不修改 canonical revision、
  不触碰 Whistle Default/未知 named list/Whistle 全局 Values，也不改变 start lifecycle 自身的
  `changed` 计算。
- 成功 data 固定为 `{ changed, recovered, previousLifecycle, session }`；失败只返回 error envelope，
  `details` 至少包含 `resultingLifecycle` 与 `recoveryRequired`。两者都不公开 identity nonce、API PID、
  candidate/config/metadata 路径或 physical storage root。
- hints 只引用已注册命令：running → 两条不含命令的说明（与 `session new` 相同）；stopped →
  `w2x session start <uuid>`。

## 2. stop

### 2.1 流程

```text
resolve/lock
  → 读取最新 state
  → running：只读所有权证明 → durable stopping + stop-proof checkpoint
      → 停止 Whistle 子孙与主进程（proc.Stop：发现一次子孙 → 复核 lineage/birth 后 SIGTERM →
        w2 stop → 有界确认主进程与已 signal 子孙退出）→ 验证 identity-gone → 清理 runtime artifacts
      → 发布 stopped
  → stopping / needs-recovery(origin=stop)：从最后一个 checkpoint 继续
  → stopped：幂等成功（changed=false）
  → creating/starting/killing/其它 needs-recovery：稳定 busy/in-progress 错误
```

`stopping` 的 `operation` 固定保存 `targetRun`（nonce、API PID、birth token、精确可执行路径、
metadata/error 路径、storage/data root）与追加式 `checkpoints`。它就是 `w2x stop` 之前必须落盘的
stop-proof：proc 的 storage-scoped stop 会删掉 Starting metadata，恢复不能把“metadata 已删”误判成
“从未证明过 ownership”。

checkpoint 顺序（`internal/session` 的封闭枚举，`proof-verified` 必须最前、stage 恒等于最后一个）：

| checkpoint | 含义 |
| --- | --- |
| `proof-verified` | 本机所有权证明已通过，`targetRun` 已冻结 |
| `process-stop-invoked` | storage-scoped `w2 stop` 的 write-ahead fence；**只表示可能已经执行** |
| `sidecars-stopped` | 本次快照内已证明的子孙已确认退出；不包括快照后新起的 pfork，它们靠心跳超时自行退出 |
| `process-gone` | 记录的 main PID 已被证明消失（missing 或 reused） |
| `identity-gone` | 旧端口不再以本 run 的 nonce 应答（被别的 identity 占用也算旧实例消失） |
| `artifacts-cleaned` | config / starting error / canonical metadata 已删除或确认不存在，父目录屏障已确认 |
| `publishing-stopped` | 旧写序的最终发布前标记；继续接受与恢复，新写序不单独发布 |

新写序把 `proof-verified` 与 `process-stop-invoked` 同次写入 stopping，冻结完整 targetRun 后才允许
Stop effect；`Stop.Complete` 返回后把 `sidecars-stopped` 与 `process-gone` 同次追加。
`identity-gone`、`artifacts-cleaned` 仍各自持久化，随后直接发布 stopped，不单写 publishing-stopped。
只合并这三处，不合并其它 checkpoint 或失败出口。旧的 proof-only、sidecars-only、publishing-stopped
及其它合法 checkpoint 组合仍严格读取，恢复照旧核对进程事实，不把 invoked 当作已退出。

runtime 清理同批按父目录合并屏障：config 目录一次，Starting metadata/error 共用一次。
已 absent 的重试也同步现存父目录；同步失败保留 residual，不写 artifacts-cleaned 或 stopped。
这些删除屏障仍用 `File.Sync`（Darwin `F_FULLFSYNC`），不使用锁的普通 fsync。

### 2.2 所有权证明

写任何 state 之前先判断记录的 main PID：

1. birth token `missing`：
   - 端口仍以本次 nonce 应答 → `SESSION_OWNERSHIP_UNPROVEN`，零副作用，保持 running。
   - 否则记为 `process-missing`，直接收敛：不发 signal、不调用 `w2 stop`，只清理 artifacts，并给
     `SESSION_PROCESS_ALREADY_GONE` warning。root 消失后子孙已失去可证明的 PPID 归属，只能等它自行
     退出，不猜 signal。
2. birth token `reused` / `unknown` → `SESSION_OWNERSHIP_UNPROVEN`（unknown 不是 gone）。
3. birth token 相同 → `proc.ProveOwnership` 的完整组合证明（canonical metadata 的 main/storage、
   control API 的 pid/port/version/storage、identity nonce 读回、API PID 的 birth token）。

任何证明失败都**不发送 signal、不删除 artifact**，状态保持 running。

身份采集统一使用 [状态基础 §3](state-foundation.md#3-进程身份) 的只读重读：仅 `timeout` 与
`io-failed` 最多 3 次、固定 200 ms 退避、总上限 12.4 s，并服从当前 context/deadline。其它 unknown
不重试；用尽后仍按上表失败。准入、恢复、metadata/API PID、lineage 复核与子孙退出确认均复用它，
不因重读重复发 SIGTERM 或 `w2 stop`，不扩大目标范围。主 PID 与子孙集合各有一个 5 s 退出窗口，
身份重读与轮询共享所在窗口；`main-exit-unconfirmed` 也可能表示 unknown、取消或预算耗尽。

stop 不发送 SIGSTOP/SIGCONT，不追快照外的新子孙。先停子孙可保留 signal 前现有的 PPID 链复核，
复核快照只检查已选集合，不发现新目标。主进程退出后晚起的 pfork 可能继续运行到心跳超时（约 40 秒），
这是有意保留的 Whistle 行为，不承诺 stopped 意味着所有子进程都已退出。


### 2.3 恢复语义

- `stopping`：逐个 checkpoint 继续。`process-gone` 已记录则不重放 signal；否则先比较记录的 birth
  token，`missing`/`reused` 记为 gone，仍 live 则重新走 `proc.Stop` 的完整证明后再 stop。
- `needs-recovery/origin=stop`：CAS 回 `stopping` 后走同一套步骤（契约 §8：stop recovery 必须先回到
  自己的 checkpoint 机器）。成功时 `recovered: true` 并追加 `SESSION_LIFECYCLE_RECOVERED`。
- 任一步无法证明完成：发布 `needs-recovery/origin=stop`，保存 `priorError`、typed `residuals`、失败
  审计与已完成的 checkpoints，返回 `SESSION_STOP_INCOMPLETE`
  （`resultingLifecycle=needs-recovery`、`recoveryRequired=true`）。已证明子孙仍存活时保留
  `descendant-still-alive` residual；不重放已完成的 checkpoint，重试 live root 时重走完整证明。

### 2.4 保留与删除

- 保留：session state、logical storage 与 storage 目录、`launchIntent`、再次 start 所需的
  `resources`（安装证据、childEnvironment 策略、expectedMain、metadata/error 路径）以及
  `lastRun`（incarnationId、storage、版本、bind host/port、LAN URLs、startedAt/stoppedAt）。
- 删除：generated config、starting error、canonical metadata、本 incarnation 的主进程及快照内已证明的子孙（快照外子孙可能残留到心跳超时）。
- stopped state 不含 nonce、API PID、birth token、control 观察；`activeRound` 固定 null。
- active Round 守卫：`running.activeRound` 不是 null 时返回 `SESSION_ACTIVE_ROUND`。检查与后续写
  stopping 的 CAS 在同一个 session 锁临界区内完成，因此不存在“检查时没有 Round、写入时已经有了”的
  窗口。details 只公开 safe `roundId`/`recordName`/`roundPhase`；hint 目前**不带 argv**（`record stop`
  尚未注册），只说明先收敛该 Round。state 迁移层还有一道同语义的不变量：
  `running(activeRound≠null) → stopping` 直接报 `SESSION_STATE_TRANSITION_INVALID`
  （`reason=stop-with-active-round`），防止实现漏掉守卫时把指针静默丢弃。

### 2.5 错误与 warning

| code | 退出 | 场景 |
| --- | --- | --- |
| `SESSION_TARGET_REQUIRED` / `SESSION_SELECTOR_INVALID` / `SESSION_NOT_FOUND` | 1 / 2 / 1 | 目标解析 |
| `SESSION_ALREADY_KILLED` / `SESSION_KILL_IN_PROGRESS` | 1 | UUID 只命中 kill 回执 |
| `SESSION_CREATION_IN_PROGRESS` | 1 | initial `session new` 未收敛 |
| `SESSION_BUSY` | 1 | `starting`：由 `session start` 收敛，stop 不代为回滚 candidate |
| `SESSION_NEEDS_RECOVERY` | 1 | `needs-recovery/origin=start` |
| `SESSION_NEW_RECOVERY_REQUIRED` | 1 | `needs-recovery/origin=new` |
| `SESSION_KILL_IN_PROGRESS` | 1 | 目标正在永久删除 |
| `SESSION_ACTIVE_ROUND` | 1 | 存在 active Round |
| `SESSION_OWNERSHIP_UNPROVEN` | 1 | 证明链不成立；零副作用 |
| `SESSION_STOP_INCOMPLETE` | 1 | 清理无法证明完成，进入 needs-recovery |
| `SESSION_LOCKED` / `SESSION_LOCK_LOST` / `SESSION_STATE_IO_FAILED` | 1 | 锁与状态写入（`SESSION_LOCKED` 先做默认 10 s 有界等待，超时才报） |

warning：`SESSION_PROCESS_ALREADY_GONE`、`SESSION_PORT_REUSED`、`SESSION_LIFECYCLE_RECOVERED`、
`SESSION_LOCK_RELEASE_FAILED`。
`SESSION_PROCESS_ALREADY_GONE` 保留 code，message 明说 Whistle 子进程可能还在运行，会在心跳超时
（约 40 秒）后自行退出；正常准入、发现主进程消失的恢复路径和已有 process-gone checkpoint 都提示。
这不增加进程扫描或等待，不改变 stopped 的输出结构与 dataVersion。

## 3. start

### 3.1 流程

```text
validate --port → resolve/lock → 读取最新 state
  → running：full ensure-running 探测（健康则 changed=false）
  → stopped：stopped→starting→running
  → stopping / needs-recovery(origin=stop)：先完成 stop，再启动（recovered=true）
  → starting / needs-recovery(origin=start)：先回滚 candidate 到 stopped，再启动（recovered=true）
  → creating / killing / needs-recovery(origin=new)：稳定 busy/in-progress 错误
```

`stopped→starting` 固定顺序：解析安装（只读）→ 校验不可变 data root → 选择/探测端口 → 生成
candidateId/nonce/sentinel → 持久化 `starting` + 完整 candidate plan → 写 config → spawn → ownership
milestone → metadata/birth → preflight → 删除 config → **收敛 managed Rules** → 发布 running。

`starting` 复用 `session new` 的 candidate 协议（`internal/session/provision`）：

```text
candidate-planned → spawn-started → spawn-observed → preflight
```

- 每一步先 durable 写 checkpoint 再做该阶段的外部 effect；`spawn-started` 之后的崩溃永远只允许
  observe/cleanup，不重复 spawn。
- generated config 仅完整写入并 close，不做 fsync；崩溃后只按 durable candidate fence 清理，
  不以 config 是否存在/完整授权重复 spawn。
- 启动预算 30 秒（所有 candidate 共享），回滚预算独立 15 秒；两者都可注入，单测用毫秒级值。
- 每次 start 都重新生成 config、重新读回 identity nonce、重新验证 HTTPS capture、multiple-choice 与
  plugin 策略；不复用上一轮 observation。握手**不再写** managed list：HTTPS 基线与 Session Rules 由
  `internal/config/materialize` 在 preflight 之后、running 发布之前收敛（见 §3.6）。
- `running.currentRun` 写入新的 `incarnationId`、candidateId、identity nonce、API PID 与
  `processStartId`；storage 与 data root 必须与 stopped 冻结值一致。

### 3.2 端口策略

- 未传 `--port`：先探测上次端口；可用则复用。不可用（或探测后到 milestone 之间被抢占）时分配新
  端口并追加 `SESSION_PORT_CHANGED` warning（含 `previousPort`）。自动模式最多 3 个 candidate；每次
  碰撞都把该 candidate 回滚到 stopped（保留 storage）后用新的 candidateId/nonce/端口重新发布
  `starting`。显式 `--port=`（空值）不是“未传”：它在解析目标与取锁之前返回 `SESSION_PORT_INVALID`。
- 显式 `--port`：先用 `proc.IsPortAvailable` 探测，冲突立即 `SESSION_PORT_IN_USE`，**不换端口**，
  只有一个 candidate。探测与 spawn 之间的 TOCTOU 碰撞（milestone 之前 listener 不是本次候选）同样
  报 `SESSION_PORT_IN_USE`（`reasonCode: PORT_COLLISION`），不会退化成 `priorError:
  CLI_INTERNAL_ERROR`；回滚完整时 state 回到 stopped。显式端口与 running 当前端口不同时返回
  `SESSION_PORT_CHANGE_REQUIRES_STOP`，并给出 `session stop <uuid>` 与
  `session start <uuid> --port <port>` 两条 typed hint。

### 3.3 running 的 ensure-running

`start` 对 `creationCommit: null` 的 running state 是幂等确认：

- full 探测 = `proc.ProveOwnership`（metadata + API pid/port/version/storage + nonce + birth token）+
  只读 capability 检查（`proc.CapabilityGaps`：capture、multiple-choice、rules、plugin 策略）。
- healthy → `changed=false`、`recovered=false`，不重启、不旋转 nonce、不增加 revision。
- API 不可达 → `SESSION_RUNNING_UNHEALTHY`（`health=unreachable`）；身份不符 →
  `health=identity-mismatch`；metadata/capability 漂移 → `health=drifted` 并带 `driftCodes`。
- **传输失败有界重试一次**：control 客户端每个请求最多 2 秒（`control.DefaultRequestTimeout`），
  高负载下 Whistle 的 control 端点偶发单次超时，一次慢响应不构成“不健康”的证据。`ProofFailure`
  的 `transient`（超时/连接失败）与 Capabilities 的同两类失败在 `ProofDeadline`（5 秒）预算内重试
  一次（间隔 100 ms），两次仍失败才报错；身份不符、metadata 漂移、PID 不在、capability drift 是
  确定性结论，立即失败。取消优先于重试：父 ctx 已取消直接报取消。
- **平台身份读取另由公共机制重读**：`ProveOwnership` 内的 metadata/API PID 读取对 `timeout` 与
  `io-failed` 有界重试，仍受同一个 5 s ProofDeadline 约束；这不是外层整链传输重试，不设置
  `ProofFailure.transient`，以免耗尽后再叠加身份重读。traffic 命令准入与 `EnsureHealthy` 共用此链，
  status/list 也通过同一 prover 受各自更短预算约束。
- `API_PID_NOT_LIVE` 的条件是最终 API PID observation 不是 live，既可能是 missing，也可能是
  重读用尽后的 unknown；现有 reasonCode 无法单独证明是 timeout。主 PID token 的变化仍立即失败。
- 不自动修复、不降级 state、不重启进程。

### 3.6 managed Rules 的 preflight 与收敛

在 candidate preflight 通过之后、`running` 发布之前，start 用本地 canonical 状态收敛 w2x-owned
managed lists（详细契约见 [config-state.md](config-state.md)）：

1. `recordCleanupPending`：先保持 Session list 原样，清空并 unselect Record active list、read-back
   验证后删除标记；清理失败保留标记。
2. 旧 Session（无 Rule HEAD）：只校验 Session list 正文恰好等于 HTTPS intercept 基线，不写 HEAD。
3. known offline pending：`actual == render(旧 materialized)` → 写入并 read-back latest desired；
   `actual == render(desired)` → 只推进 materialized。
4. 其他正文、缺失 list、selection 或 list 顺序不符（Record list 参与解析时必须排在 Session 之前，
   且 `backRulesFirst` 必须关闭）→ `SESSION_ENV_ARTIFACT_DRIFT`，按回滚路径回到 stopped。
5. `--rebuild-rules`：先验证全部 expected artifact，全部正确时不重写；存在 drift 时只重写 drift 项
   （写入前发布 pending，read-back 通过后推进 materialized）。

物化失败走与 candidate 失败相同的回滚路径（保留 Whistle storage），返回原始 code（例如
`SESSION_ENV_ARTIFACT_DRIFT`）并带 `resultingLifecycle: stopped`。

### 3.4 回滚

- 与 `session new` 共用 `provision.Cleanup`，但 `RemoveStorage=false`：**start 回滚永远不删除
  Whistle storage**。
- 清理完整 → 发布 `stopped`（保留 storage、`lastRun`、配置意图），追加一条 failure audit，返回
  `SESSION_START_FAILED`（`resultingLifecycle=stopped`、`recoveryRequired=false`）。
- 清理不完整 → 发布 `needs-recovery/origin=start`，保存 `priorError`/residuals/失败审计，返回
  `SESSION_START_ROLLBACK_INCOMPLETE`（`resultingLifecycle=needs-recovery`、
  `recoveryRequired=true`）。
- 取消（SIGINT/SIGTERM/未忽略的 SIGHUP）在 spawn 之后发生时同样先按回滚预算收敛到 stopped，再返回
  `CLI_COMMAND_CANCELLED`；不把半成品留成 running。

### 3.5 错误与 warning

| code | 退出 | 场景 |
| --- | --- | --- |
| `SESSION_PORT_INVALID` | 2 | `--port` 非 canonical 十进制、越界或显式空值 |
| `SESSION_TARGET_REQUIRED` / `SESSION_SELECTOR_INVALID` / `SESSION_NOT_FOUND` | 1 / 2 / 1 | 目标解析 |
| `SESSION_CREATION_IN_PROGRESS` / `SESSION_KILL_IN_PROGRESS` / `SESSION_NEW_RECOVERY_REQUIRED` | 1 | 不允许 start 收敛的 lifecycle |
| `SESSION_CREATION_COMMIT_PENDING` | 1 | initial `session new` 收尾未完成 |
| `SESSION_PORT_IN_USE` / `SESSION_PORT_PROBE_FAILED` / `SESSION_PORT_ALLOCATION_FAILED` | 1 | 端口 |
| `SESSION_PORT_CHANGE_REQUIRES_STOP` | 1 | running 换端口 |
| `WHISTLE_STORAGE_ROOT_UNAVAILABLE` | 1 | 当前安装 data root 与冻结值不一致（保持 stopped） |
| `WHISTLE_RUNTIME_PATH_TOO_LONG` | 1 | HOME/安装路径过长，starting 派生文件名超过 255 字节（写 config/spawn 之前失败，保持 stopped） |
| `WHISTLE_START_FAILED` / `WHISTLE_START_TIMEOUT` | 1 | spawn/ready 失败 |
| `WHISTLE_IDENTITY_MISMATCH` / `WHISTLE_API_INCOMPATIBLE` / `WHISTLE_VERSION_UNSUPPORTED` | 1 | 握手/身份 |
| `WHISTLE_CAPABILITY_UNAVAILABLE` / `WHISTLE_PLUGIN_UNAVAILABLE` | 1 | capability/plugin preflight（含 `backRulesFirst` 打开） |
| `SESSION_ENV_ARTIFACT_DRIFT` | 1 | normal start 发现 managed list 与 canonical 期望不符（回滚到 stopped） |
| `SESSION_REBUILD_RULES_REQUIRES_STOPPED` | 1 | running Session 使用 `--rebuild-rules` |
| `RULE_EFFECT_UNKNOWN` | 1 | 物化写入/read-back 无法证明效果（保留 pending，回滚到 stopped） |
| `RULES_CANONICAL_STATE_INVALID` / `RULES_STATE_IO_FAILED` | 1 | canonical Rules/Values 状态不可用 |
| `SESSION_START_FAILED` | 1 | 启动失败且已回滚到 stopped |
| `SESSION_START_ROLLBACK_INCOMPLETE` | 1 | 回滚不完整，进入 needs-recovery |
| `SESSION_RUNNING_UNHEALTHY` | 1 | running 的 ensure-running 不健康 |

warning：`SESSION_PORT_CHANGED`、`SESSION_WHISTLE_INSTALLATION_CHANGED`、
`SESSION_TEMP_CONFIG_RETAINED`、`SESSION_LIFECYCLE_RECOVERED`、`SESSION_LOCK_RELEASE_FAILED`。

## 4. 公开输出

`{ changed, recovered, previousLifecycle, session }`，其中 `session` 是 `SessionStatusItem`：

- running：`durable{revision, statePath, launchIntent, attachments, storage, currentRun, creationCommit:null}`
  + `health{status:healthy, probeScope:full, observedAt, version, bindHost, port, lanUrls}`。
- stopped：`durable{revision, statePath, launchIntent, attachments, storage, lastRun{storage,
  whistleVersion, bindHost, port, lanUrls, startedAt, stoppedAt}}` + `health{status:not-probed,
  probeScope:none}`。
- 不公开 nonce、API PID、birth token、candidate/config/metadata 路径或 physical storage root。

## 5. 生命周期约束与理由

| 项目 | 行为 | 约束与理由 |
| --- | --- | --- |
| Collector / Live Store | 不存在相关停止或清理检查点 | 不维护第二份流量缓存 |
| stop 的 control unreachable | `SESSION_OWNERSHIP_UNPROVEN` | `proc.Stop` 的证明链要求 control API 可用；新增 fallback 属于安全语义变更，需要单独评审（见 §8） |
| start 对 `running` 的实参 | `--rebuild-rules` 只对 stopped 生效（running 报 `SESSION_REBUILD_RULES_REQUIRES_STOPPED`）；换端口返回 `SESSION_PORT_CHANGE_REQUIRES_STOP` | running 的规则修复入口是 `rules rebuild`；换端口须先 stop |
| start 对残留 `starting` | 回滚到 stopped 后重新启动 | 避免信任可能过期的 preflight |
| start 对残留 `stopping`/`needs-recovery(origin=stop)` | 复用 stop 的收敛路径 | 状态必须可恢复 |
| stop 对残留 `starting` | `SESSION_BUSY`，提示用 `session start` 收敛 | stop 只处理带 stop 证据的现场；start 的 candidate 由 start 自己回滚 |
| candidate 装配 | new/start 共用 `internal/session/provision` | candidate 协议、kinds 与清理语义只有一份 |
| 状态 DTO | `internal/session/status` 单一投影 | 三个 lifecycle 命令的 `SessionStatusItem` 形状必须一致 |
| Round / activeRound | 4 个 phase 的判别 union；stop 在锁内做 non-null 守卫并拒绝 | 活跃 Round 须由 `record stop/abort` 收尾 |
| launchIntent | 不含第二缓存的 traffic retention | 不持久化第二份流量缓存预算 |
| `dataVersion` | 2 | 首次发布即为无 Collector 形状 |

## 6. 检查点 2 剩余步骤

- `record start/stop/abort`、完整 `round.json` 账本与 active Round 下的 Record list 物化属于后续包；
  stop 的 active Round 守卫已按最终语义实现，等 `record stop` 注册后再把 hint 换成可执行 argv。
- `running.recording` 字段与 `SESSION_ACTIVE_ROUND` warning 已在 `status/list` 投影中实现
  （见 [session-query.md](session-query.md)）。

## 7. 目标解析与锁

- 解析顺序固定 `显式 positional > W2X_SESSION > 最近 workspace attachment`；非法显式值或非法
  `W2X_SESSION` 直接 usage error，不回退。`W2X_SESSION` 通过注入的 `EnvLookup` 读取（生产为
  `os.LookupEnv`），核心用例不直接读环境变量。
- workspace attachment 端口已接入真实 `workspace.Discovery`（canonical cwd + 祖先 binding + seqlock
  稳定检查）。只读解析遇到 pending journal 或窗口不稳定时安全失败（`SESSION_ATTACHMENT_RECOVERY_REQUIRED`）。
- `start/stop` 的 ambient 解析（没有显式 positional）前先按 attachment 事务协议 reconcile 既有 journal
  （成功时加 `SESSION_ATTACHMENT_RECOVERED` warning）；取得 session 锁后发现新的、涉及本 UUID 的
  pending journal 时释放锁、reconcile 并重新解析（有界 3 次）。禁止 `session lock → attachments lock`
  的嵌套。
- 每次命令生成独立 operationId，以 `session.start`/`session.stop` 获取 UUID session 锁；锁释放失败
  在成功路径降级为 warning，在失败路径只作为 details，不覆盖 root cause。

## 8. 已知限制 / 后续建议

1. **stop 没有本机 fallback 证明**：control API 不可达时 `proc.ProveOwnership` 失败，stop 返回
   `SESSION_OWNERSHIP_UNPROVEN` 并保持 running。要增加严格本机 fallback（metadata + OS
   birth + exact argv，然后只 signal 已证明的 PID tree），需要先在 `internal/whistle/proc` 增加一条
   受评审的证明路径；不要用“进程看起来像”替代。
2. **start 不 promote 残留 candidate**：见 §5；如果将来频繁在 spawn 后崩溃，可以评估恢复健康 candidate，
   但必须重新验证 preflight 而不是沿用旧观察。
3. **stop 不代为回滚 interrupted start**：见 §5；`session start` 是唯一入口（hint 已指向它）。
4. `SESSION_RUNNING_UNHEALTHY` 的 `health` 分类是粗粒度的（proc 的证明结果把 control
   unreachable/timeout 折叠成 `API_*_UNAVAILABLE`）。`ProofFailure.transient` 只用于决定是否重试，
   不改变 `health` 分类：两种传输失败对 Agent 的可行动作相同（先 stop 再 start），区分它们只会
   让输出多一个不稳定字段。
5. Round 的 durable 指针（`activeRound`）已接入 state，但产生它的 `record start` 属于后续包：在
   `record` 命令落地前，真实用户的 Session 不会出现 open Round，`SESSION_ACTIVE_ROUND` 只由手工写入的
   state 或后续包的 mutation 触发。kill receipt 相关分支已由 `session kill` 与真实账本接线（生产装配把
   `killstore.Store` 注入 `lifecycle.Deps.Receipts`），可用 `kill` 之后再用 UUID 执行 `start/stop`
   验证 `SESSION_ALREADY_KILLED`。

## 9. 验证

```bash
make check
```

- 单测（fake 进程/身份/锁/时钟 + 真实 httptest control 服务）：
  stop 的 running→stopped、已 stopped 幂等、每个 checkpoint 后重试、`process-stop-invoked` 后进程已
  退出/仍存活、unknown 不当作 gone、所有权不成立不 signal、needs-recovery(stop) 收敛、creating/
  starting/killing 的稳定错误、取消；
  start 的 stopped→running、上次端口被占换端口、显式端口冲突（含 spawn 后才发现被占用）、spawn 后
  失败回滚到 stopped、回滚不完整进 needs-recovery、回滚不删 storage、running 幂等与 unhealthy/drift、
  端口 milestone 前碰撞换 candidate、starting/needs-recovery 的收敛、data root 不一致、取消；目标解析
  各分支。
- `//go:build integration`：真实 Whistle 2.10.9 + 临时 HOME/`WHISTLE_PATH` 下的
  `new → curl -x → stop → start → curl -x → stop`，断言进程退出、storage 保留、无残留。
  darwin 的 birth identity 与停止进程表分别通过进程内 `kern.proc.pid` / `kern.proc.all` 读取，
  不依赖 `/bin/ps`；Linux 保持原实现。内核身份数据不可读时预检 `t.Skip`，真实 Whistle/网络
  集成仍由宿主机执行（沙箱可能拒绝监听本地端口）：

  ```bash
  W2X_TEST_NODE=/path/to/node \
  W2X_TEST_WHISTLE_CLI=/path/to/node_modules/whistle/bin/whistle.js \
  go test -tags integration -timeout 15m ./internal/commands/session/ -run Integration -count=1 -v
  ```

- CLI 冒烟（临时 HOME）：`session stop --help`、`session start --help`、不存在的 session、
  缺少目标（`SESSION_TARGET_REQUIRED`）、`--rebuild-rules`（`CLI_UNKNOWN_OPTION`）。