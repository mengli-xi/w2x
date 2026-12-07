# Session 持久状态模型与目标解析（实现说明）

- 状态：已实现（本包不注册任何命令；`session new/start/stop` 见 `internal/session/create`、
  `internal/session/lifecycle`）
- 代码：`internal/session/`
- 相关契约：[总设计 §3/§6/§7](DESIGN.md)、[Session 命令](session-new.md)、
  [本地状态地基](state-foundation.md)、[ADR 0016 检查点](adr/0016-implementation-revisions.md)
- 测试：`internal/session/*_test.go`；验证命令 `make check`

本文件记录 Session 的 durable 状态 schema、严格编解码、lifecycle 迁移、状态仓库（CAS 与锁复核）、
name 索引和目标解析。它不定义任何 `w2x session ...` 命令的行为，也不包含 Whistle 进程/控制 API、
attachment journal、workspace 绑定写入、kill receipt 存储与 Round 设计。

## 1. 包边界

```text
internal/session/
  session.go      包文档、status/stage/枚举常量、Clock、UUID v4 生成
  limits.go       domain cap 与字符串/路径上限
  identity.go     UUID/name/digest/timestamp/processStartId/绝对路径校验
  values.go       共享值类型（storage、installation、run、candidate plan、residual…）
  unions.go       candidate stage / repair key / kill target 的精确 wire union
  round.go        activeRound 的 phase 判别 union（registering/active/completing/aborting）
                  （生命周期推进在 internal/config/definition，见 round-lifecycle.md）
  state.go        Meta + 7 个 lifecycle variant + 初始 creating 构造器
  state_codec.go  EncodeState / DecodeState（严格、字段顺序固定）
  validate.go     唯一的语义校验入口（含 cap 与跨字段一致性）
  transition.go   纯函数 ValidateTransition
  names.go        names/<name>.json 记录与编解码
  repository.go   sessions/<uuid>/session.json 与 name 索引的安全读写/CAS/枚举
  target.go       目标解析、selector 与 name 校验、注入端口与默认实现
```

包内不读环境变量（目标解析用注入的 `EnvLookup`）、不读系统时间（用注入的 `Clock`）、不启动进程、
状态根只来自 `internal/storage` 的 `go-v1` 布局。

## 2. Schema 总览

当前 `schemaVersion: 4`（兼容已交付 v1 两个形状、v2 与开发 v3，reader 在内存里升级，见 §3），
status 固定为 `creating | starting | running | stopping | stopped | killing | needs-recovery`。`ready`
不是合法 status（health 是独立投影），`deleted` 不持久化（kill 成功后 state 不再存在）。

v3 增加可选 `profiles:[{level,name,layer,path,digest}]`，所有 lifecycle 保留不可变创建快照身份；
creating/origin=new operation 的可选 `profiles:{selectors,noDefault,profiles}` 冻结选择与摘要，
与 Meta 对应信息必须相同。v4 operation 增加 profileSnapshot:{digest}，引用在 state 之前发布的 rules/creation.json 完整快照，
初始 canonical 从它建立，不扩大 state 大小上限；缺少快照的有 profiles 开发状态只允许显式恢复。
旧 v1/v2 缺少这些字段，读为无注入；旧版本夹带新字段仍拒绝。详见 [profile.md](profile.md)。

所有 variant 共享不可变身份：`id`（UUID v4）、`name`、`kind: "managed"`、`creationOperationId`、
`launchIntent`、`attachments`、`createdAt`、`updatedAt` 与单调 `revision`。新建时 `attachments` 是空
数组（不是 `null`）；只有 attachment transaction 可以修改它。`id/name/creationOperationId/launchIntent/
createdAt` 在创建后永不改变，state 路径只由 `id` 定位。

每个 variant 只携带自己该有的证据（顶层字段顺序即 JSON 输出顺序）：

| status           | 独有字段                                                                                  |
| ---------------- | ----------------------------------------------------------------------------------------- |
| `creating`       | `stage`、`operation`、`candidate`、`retiredCandidates`、`failureAudit`                      |
| `starting`       | `storage`、`lastRun`、`operation`、`candidate`、`retiredCandidates`、`failureAudit`        |
| `running`        | `storage`、`currentRun`、`creationCommit`、`activeRound`、`failureAudit`                   |
| `stopping`       | `storage`、`operation`（含 `targetRun` 与 `checkpoints`）、`residuals`、`failureAudit`     |
| `stopped`        | `storage`、`lastRun`、`resources`、`activeRound`、`failureAudit`                           |
| `killing`        | `operation`（含 `target`、`activeRound`、`resources`）、`residuals`、`failureAudit`        |
| `needs-recovery` | `origin`，并再按 `new`/`start`/`stop` 分成三个不同的 variant（各自带自己的证据与前序错误） |

关键子结构：

- `storage`：`logicalStorage`（`w2x-go1-<uuid>-<32 位 hex>`）+ `storageDir` + `whistleDataBase` +
  `whistleDataRoot` + `customDirsRoot`，全部是不可变绝对路径。
- `currentRun`：`incarnationId`、`attemptId`、`candidateId`、`requestedPort`、`storage`、
  `installation`、`childEnvironment`、`expectedMain`、`metadataFile`、`errorFile`、`identityKey`
  （固定 `w2x.identity`，即 nonce 的保存方式）、`identityNonce`、Starting `metadata`、`apiPid`、
  `processStartId`、`whistleVersion`、`proxy` 快照与 `startedAt`。
- `installation`：Whistle/Starting 版本、packageRoot、`w2` 入口、主模块入口、冻结的 node 可执行路径
  与 Whistle data 根。
- `candidate`：`stage`（candidate-planned → spawn-started → spawn-observed → preflight）、`plan`、
  `preparedAt`，并按 stage 追加 `spawnedAt` / `metadata`+`apiPid`+`processStartId` / `preflight`；
  `repair` 与 `cleanup` 是可选的有界证据。
- `stop operation`：`targetRun`（signal 的唯一授权来源）与追加式 `checkpoints`
  （`proof-verified` 必须最前，`stage` 必须等于最后一个 checkpoint）。新写序将 proof/invoked、
  sidecars/process-gone 各合批一次，artifacts-cleaned 后直接写 stopped；旧合法 checkpoint 组合继续接受，
  不迁移 schema/dataVersion，见 [stop 写序](session-stop-start.md#21-流程)。
- `killing`：`target` 按来源分成 `unallocated` / `candidate` / `allocated`（`run` 与
  `stoppedResources` 恰好一个非 null），加上每个资源类别的单调状态
  （`process/sidecars/storage/runtime/operations/config/state/workspaceBindings`；检查点 1 的 v1
  没有 `config`，检查点 2 的 v1 已带上，升级规则见 §3）。

`activeRound` 是 Session 上唯一 open Round 的指针，出现在 `running` 与 `killing.operation` 中；`stopped`
仍保留该字段但只接受 `null`。它是 phase 判别 union（`internal/session/round.go`）：

```text
registering → { roundId, recordName, generation, phase, startOperationId }
active      → { roundId, recordName, generation, phase }
completing  → { roundId, recordName, generation, phase, completionCheckpoint }
aborting    → { roundId, recordName, generation, phase, abortOwner }
```

- `roundId` 是 UUID v4，`recordName` 使用与 `records/<name>` 单段路径 identity 同一份文法
  （`storage.IsRecordName`），`generation` 是 1..2^31-1 的 routing generation。w2x 没有
  `collectorGeneration`、没有 `finalizing`（normal stop 由 `completing` fence 表达）。
- 每个 phase 的附加字段必须恰好一一对应：registering 只有 `startOperationId`（UUID），completing 只有
  `completionCheckpoint`（有界字符串），aborting 只有 `abortOwner`（UUID，即 fence 它的 abort/kill
  operation）。多一个或少一个都按 `SESSION_STATE_SCHEMA_INVALID` 处理，不做“挑一个解释继续”。
- `killing.operation.activeRound` 只接受 `null` 或 `aborting`：kill 的 commit 会把 registering/active/
  aborting 一律 fence 成 `aborting`（`abortOwner` = 本次 kill operation），durable `completing` 则先按
  自己的 fence 写 normal terminal 并清指针，因此不会以其他 phase 出现在 killing 快照里。
- `stopped` 携带非 null 指针是 schema 错误：stopping 不保存该字段，带 open Round 进入 stop 会让指针被
  静默丢弃，Round 再也无法收敛。

Domain cap（全部在构造 JSON 之前生效）：state ≤ 256 KiB、name 记录 ≤ 16 KiB、`attachments` ≤ 32
（正常 mutation ≤ 16，超过 16 后只允许单调减少）、`retiredCandidates` ≤ 3、candidate 数 ≤ 3、
`failureAudit` ≤ 32 条且 ≤ 64 KiB、`residuals` ≤ 32、observed plugins ≤ 32、requested plugins ≤ 32、
LAN URL ≤ 16、disabled plugin 映射 ≤ 32、cleanup 证据 ≤ 7、环境策略清 key/前缀各 ≤ 64。

## 3. 严格编解码与错误码

`DecodeState` 依次执行五层校验：

1. 空文档与 256 KiB 字节上限（在 JSON 解析之前）；
2. 文档级严格性：重复 key、尾随内容、非法 JSON；
3. `schemaVersion` 只接受当前版本 4、开发 v3、已交付 v2 与两个检查点写出的 v1（缺失或其它版本一律拒绝，绝不按猜测
   的 schema 解析后写回）。v1 有两个形状，按文档自己的形状分发到各自的精确 wire 类型，按该形状回比后
   在内存里升级成 4，不就地改写文件，下一次正常写入自然落成 v4；v2 严格按原形状解码后升级为空 profile：
   - **检查点 1（提交 1054aac）**：`killing` 的 `resources` 没有 `config`、`operation.activeRound`
     只能是 null；升级时 `config` 补成 `pending`（检查点 1 的 kill 没有配置批次，重试时该批次会确认
     子树不存在后继续 `state` 批次），其余字段原样保留。
   - **检查点 2（提交 e7ecb43）**：`killing` 的 `resources` 已带 `config`、`operation.activeRound`
     可以是 aborting 快照，`running` 等 variant 的 `activeRound` 可以是 Round 对象。这一形状与 v2
     字段完全相同，只升版本号；`config` 与 Round 指针原样保留（它们是已确认的清理进度与 fence）。
   - 两个形状不能混用：没有 `config` 却带非 null `operation.activeRound`，或有 `config` 但
     `activeRound`/`resources` 不合 v2 的规则（例如 killing 的 Round 不是 aborting、缺资源类别），
     都按 schema 无效拒绝。name 索引结构未变，版本仍是 `NameIndexSchemaVersion = 1`；
4. variant 精确字段集合：先用 `status`（`needs-recovery` 再用 `origin`）判别 variant，再用
   `encoding/json` 的 `DisallowUnknownFields` 拒绝该 variant 未声明的字段（未知字段、variant 错配）；
5. 语义校验（`ValidateState`：语法、跨字段一致性、domain cap），再重新编码并与输入逐值比较，
   拒绝“必需字段缺失”和规范形状不符（例如漏写 `failureAudit`、把数组写成 `null`）。

字段顺序由结构体定义固定，测试逐个 variant 断言顶层顺序与嵌套的 `currentRun`/`candidate` 顺序。

错误语义：

| 情况                                                         | code                          | 说明                                            |
| ------------------------------------------------------------ | ----------------------------- | ----------------------------------------------- |
| schema 不可信、缺/多字段、variant 错配、cap 超限、旧开发数据 | `SESSION_STATE_SCHEMA_INVALID` | details 只带 `field` 路径与稳定 `reason`；带重建 hint |
| 文件系统层面的不安全/失败                                    | `SESSION_STATE_IO_FAILED`      | details 带 `operation` 与 `reasonCode`          |
| revision CAS 不匹配、create-if-absent 冲突                    | `SESSION_STATE_CONFLICT`       | details 带 `reasonCode`                         |
| 写前无法证明持有对应锁                                        | `SESSION_LOCK_LOST`            | 与 `internal/storage/lock` 的 code 一致         |
| lifecycle 迁移非法                                            | `SESSION_STATE_TRANSITION_INVALID` | category `internal`                         |
| name 索引与 state 交叉校验不一致                              | `SESSION_NAME_INDEX_CORRUPT`   | details 带 `name` 与 `reason`                   |

schema 无效统一附带 hint `SESSION_STATE_RECREATE`：删除该 Session 在 `.w2x/go-v1` 下的数据后重新
`w2x session new`。hint 不承诺迁移，也不伪造尚不存在的命令入口。

## 4. Lifecycle 迁移

`ValidateTransition(previous, next)` 是纯函数（不访问文件系统、时钟或进程），`previous == nil` 表示首次
创建。它校验：

- 首次创建只能是 `revision = 1` 的 `reserved` creating，且 attachment 为空、candidate 为 null；
- `next.revision` 必须恰为 `previous.revision + 1`；`updatedAt` 不得回退；
- `schemaVersion/id/name/kind/creationOperationId/createdAt/launchIntent` 不可变；
- status 迁移在封闭白名单内：

```text
creating        → creating | running | needs-recovery | killing
starting        → starting | running | stopped | needs-recovery | killing
running         → running | stopping | killing
stopping        → stopping | stopped | needs-recovery | killing
stopped         → stopped | starting | killing
needs-recovery  → needs-recovery | creating | starting | running | stopped | killing
                  origin=stop 额外允许 → stopping（必须先回到自己的 checkpoint 机器才能发布 stopped）
killing         → killing
```

- attachment 超过正常上限（16）时只允许单调减少；
- 同一阶段内的所有权证据不可替换：
  - `running → running`：`storage` 与 `currentRun` 必须逐字段相同；
  - `running → stopping`：stop 的 `targetRun`/`storage` 必须等于已发布的运行身份；
  - `stopping → stopping`（含 stop recovery）：`operationId`、`targetRun` 不可变，checkpoint 只能追加；
  - `stopping|recovery(stop) → stopped`：`lastRun` 与 `resources` 必须能由 `targetRun` 推导；
  - `stopped → stopped`：`storage/lastRun/resources` 不可变；`stopped → starting`：storage/lastRun 不变、
    candidate plan 必须匹配 storage、incarnation 必须换新；
  - `creating/starting → running`：`currentRun` 必须来自已验证 preflight（candidate/incarnation/nonce/
    storage/API PID/birth token/版本/metadata/端口/startedAt 全部对应）；
  - `creating → creating`：operation 与 candidate plan 不可变、candidate stage 只能前进；清空 candidate
    只允许“用一条新的退休摘要替换当前 candidate”。`retiredCandidates` 是有界历史（最多 3 条）：满额时
    丢弃最旧一条、其余摘要逐字段保持，这样更长的恢复序列仍能合法收敛；
  - `killing → killing`：operation ID 与 target 不可变；`activeRound` 只能保持不变或从 `aborting` 清空
    （终态已写），不能凭空出现。

Whistle 侧的 effect 验证（可达性、能力、read-back）由后续 session 命令在发布 running/stopped 之前完成；
本包只保证状态内部自洽与可恢复。

## 5. 状态仓库

布局（全部来自 `internal/storage` 的 `go-v1`）：

```text
<HOME>/.w2x/go-v1/
  sessions/<uuid>/session.json     durable lifecycle state
  sessions/<uuid>/{rules,values,records}/   检查点 2 的 canonical 配置（见 config-state.md）
  names/<name>.json                name → UUID 索引
```

`session.json` 仍是 lifecycle 的唯一权威；同一个 Session 目录下的 `rules/`、`values/` 与 `records/`
由 `internal/config/store` 独占写入，状态仓库不读它们，它们也不进入 `session.json`。

读路径（`ReadState` / `ReadNameRecord`）：

- 目录必须是真实目录（非符号链接）；state/name 文件通过 `storage.ReadPrivateFileLimited` 读取，执行
  非符号链接、普通文件、恰好 0600、字节上限校验，超限与类型不符都 fail closed；
- 不存在返回 `(nil, nil)`，让调用方区分“没有这个 Session”和“状态损坏”；
- 解码成功后再校验 `state.id` 与目录 UUID 一致；name 记录再校验内容 `name` 与文件名一致。

写路径（`CreateState` / `CompareAndSwapState` / `CreateNameRecord` / `UpdateNameRecord`）：

- 每个写操作都要求调用方传入 `*lock.Handle` 并通过注入的 `LockAsserter`（生产为
  `internal/storage/lock`）复核：resource 必须与目标 Session/name 一致，`AssertOwned` 必须通过；
  锁由命令层按既有顺序获取，仓库不自己取锁；
- 初始 state 用 `sessions/<uuid>` 目录的 `mkdir` 表达 create-if-absent，并在写后重新读回逐字节确认；
  发布前要求 name 记录处于 `reserved`、且指向同一 `sessionId/operationId`（`active` 记录指向缺失 state
  只能来自 kill 或损坏，不允许借此重建初始 state）；
- CAS 以 revision 为唯一期望值：磁盘 revision 不等于调用方读到的值就返回 `SESSION_STATE_CONFLICT`，
  不覆盖文件；随后执行 `ValidateTransition` 与 name 索引交叉校验，写后重新读回逐字节确认；
- name 记录：`CreateNameRecord` 只接受 `reserved` 且 `createdAt == updatedAt`；`UpdateNameRecord` 要求
  `sessionId/operationId/createdAt` 不可变、`updatedAt` 不回退、`active` 记录只允许刷新 `updatedAt`，
  激活时还要求目标 state 存在并与记录一致。

删除创建回滚状态时，先 unlink `session.json` 并同步 UUID 目录，再 rmdir 空 UUID 目录并同步
`sessions/`，最后才允许释放 reserved name。reserved name unlink 后同步 `names/`；屏障失败不返回
删除成功。已 absent 的同 UUID/name 重试仍补屏障，现存的 revision/lifecycle/UUID/phase 检查不放宽。
这些业务状态和目录仍使用 `File.Sync`（Darwin `F_FULLFSYNC`），不沿用锁的普通 fsync。

枚举（`ListStates`）：root/sessions 目录缺失时返回空切片；条目数上限 4096；按目录名排序；只有
namespace 本身不可读才返回整体错误——单个条目损坏（非法 JSON、schema 无效、缺 state、非 UUID 目录名、
符号链接目录）只填充该条目的 `Err`，由 list 命令决定投影。最终展示顺序由 list 决定，不由本包决定。

## 6. Name 索引与 `session new`

`names/<name>.json` 是 `name → UUID` 的唯一入口，永不自动 repoint 到另一个 UUID。读写都要求持有
`session-name-<name>` 锁，并与 state 交叉校验 `sessionId/name/operationId`；不一致按
`SESSION_NAME_INDEX_CORRUPT` 处理，不按 name 猜测 UUID，也不扫描 sessions。

`reserved` 记录指向缺失 state 是创建崩溃窗口：按 name 解析返回 `SESSION_CREATION_IN_PROGRESS`，而不是
把它当成损坏或已 kill；`active` 记录指向缺失 state 才是损坏。

create-if-absent 的发布方式：先以 `O_EXCL` 原子认领 canonical 路径（唯一裁决点），再把已 `fsync` 的
临时文件 `rename` 到该路径，因此内容对读者是原子可见的。不使用 hard link 发布：受限沙箱与部分
文件系统会直接拒绝 `link`（EPERM），lock 包也已明确放弃该方式；认领与内容替换之间若出现空文件，读者
会把它当作索引损坏而不是半截记录。

## 7. 目标解析

优先级固定：显式 positional > `W2X_SESSION` > 最近 workspace attachment。

- 显式 selector 与 `W2X_SESSION` 共用同一校验：exact lowercase UUID v4 或 exact session name
  （`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`），**不 trim、不折叠大小写**；空白或非法的 `W2X_SESSION`
  返回 usage error（`SESSION_SELECTOR_INVALID`），不回退到 workspace；非法显式 selector 同样不回退。
- 环境变量通过注入的 `EnvLookup` 读取（`("", false)` 表示未设置），默认实现是
  `NoEnvironment`；不使用 `os.Getenv`。
- 完全没有目标来源时返回 `SESSION_TARGET_REQUIRED`（带选择下一步 hint），不按 live Session 数量猜默认值。
- workspace 来源通过注入的 `WorkspaceAttachments` 端口查询最近绑定；默认实现 `NoWorkspaceAttachments`
  永远返回“没有绑定”。绑定必须与 state 的 `id/name` 以及某条完整 attachment 记录（bindingId、
  workspacePath、workspaceHash、attachedAt）唯一匹配，否则返回
  `SESSION_WORKSPACE_BINDING_CORRUPT`。
- UUID 找不到 state 时通过注入的 `KillReceipts` 端口区分：completed 且 name 映射已收尾 →
  `SESSION_ALREADY_KILLED`；其它回执 → `SESSION_KILL_IN_PROGRESS`；无回执 → `SESSION_NOT_FOUND`。
  name selector 不查历史回执。
- 按 UUID 解析还会与 name 索引交叉校验，不一致返回 `SESSION_NAME_INDEX_CORRUPT`。

目标解析不做 reconcile、不写 attachment、不获取 mutation 锁：这些属于后续命令与 attachment 包；
`start/stop` 在解析前自己的 reconcile 与锁内重试由命令层实现。

## 8. 状态模型约束与理由

| 项目 | 行为 | 约束与理由 |
| --- | --- | --- |
| Collector | 不持久化 Collector 状态或检查点 | 不维护第二份流量缓存与 Collector |
| 启动意图 | `requestCache` + `plugins` | 不需要第二份缓存的保留预算 |
| metadata 布局 | 不提供旧布局回退 | 支持矩阵只有 Whistle 2.10.9 |
| `activeRound` | 4 个 phase 的判别 union | normal stop 由 `completing` 表达，无 Collector 字段 |
| plugin/diagnostic 字段 | 保留有界 discovered/disabled 清单 | plugin 策略漂移仍属 status 关注点 |
| 子进程环境策略 | `childEnvironment` 持久化在 plan/run/stoppedResources | 保证 spawn 可复现性，不记录完整 env |
| schema 错误码 | `SESSION_STATE_SCHEMA_INVALID` | 状态不可信与纯 IO 失败区分；后者用 `SESSION_STATE_IO_FAILED` |
| CAS 期望 | revision，写后重新读回逐字节确认 | 锁提供互斥 |
| create-if-absent 发布 | `O_EXCL` 认领 + rename 内容 | 不依赖受限文件系统可能禁止的 hard link |
| name 记录内容 | `name/sessionId/operationId/phase/timestamps` | retry 输入一致性与 attachment plan 属于 `new`/attachment 包；状态层只提供 name→UUID 与交叉校验 |
| 列表枚举失败 | 单个条目损坏只填该条目的 `Err` | 区分 Session 不可读与 namespace 不可读 |
| 必需字段缺失检测 | 重新编码后与输入逐值比较（`shape-mismatch`） | 对嵌套结构与可空字段同样有效，错误里给出首个差异路径 |
| 时间字段 | canonical UTC 毫秒（`2006-01-02T15:04:05.000Z`） | 与 lock owner 的时间格式统一，可直接按字典序比较 |

`needs-recovery` 的迁移白名单包含 `needs-recovery → creating/starting/running/stopped`，
命令层仍需按 origin 与 spec 语义决定是否允许某个收敛方向；本包不代替命令层做产品决策。

## 9. 后续包需要补的部分

- `session new` 已由 `internal/session/create` 补齐（见 [session-new.md](session-new.md)）：它在本包之上实现
  state 变更构造、candidate checkpoint、Whistle effect 验证、回滚与公开 DTO，并只额外使用本包的
  `DeleteCreatingState`/`DeleteNameRecord` 两个删除入口。
- `session start/stop` 已由 `internal/session/lifecycle` 补齐（见
  [session-stop-start.md](session-stop-start.md)）；`session kill` 与 kill receipt 由
  `internal/session/kill` + `internal/session/killstore` 补齐（见 [session-kill.md](session-kill.md)）。
- `session attach/detach`、workspace binding 存储与 attachment 事务由 `internal/session/attach` +
  `internal/session/workspace` 补齐（见 [session-attach.md](session-attach.md)）；它们只通过本包的
  revision CAS 修改 `attachments`，并用 `creationCommit` marker 表达 initial creation 的收尾阶段。
- `list/status` 已由 `internal/session/query` 补齐（见 [session-query.md](session-query.md)）：只读 attachment
  快照复用 `workspace.Discovery`，running + `creationCommit` 投影 marker 并添加
  `SESSION_AUTO_ATTACH_PENDING`；`status --wait` 仍按 ADR 0016 推迟。
- Round（检查点 2）：`activeRound` 的 phase 判别 union 由 `internal/config/definition` 的 Round 生命周期
  推进（registering → active → completing/aborting → 清空），完整 `round.json` 账本与 `record.json`
  计数器在 `internal/config/store`，见 [round-lifecycle.md](round-lifecycle.md)。`session kill` 写完整 v2
  终态（`aborted`/`session-kill`/`discarded-with-session`），见 [session-kill.md](session-kill.md)。
- `recordCleanupPending`（离线 abort 的 Record-list 清理义务）位于 **Session Rule HEAD**
  （`sessions/<uuid>/rules/head.json`，见 [config-state.md](config-state.md) §3），不在 `session.json`
  中复制第二份：它是配置层对运行时列表的义务，两个标记会引入同步问题。
- `WorkspaceAttachments` / `KillReceipts` 真实端口已分别由 `workspace.Discovery` 与
  `killstore.Store` 实现；本包仍只提供接口与“总是返回无”的默认实现（用于无 attachment 的测试装配）。
- `ListStates` 的投影与排序：本包只返回 per-entry 快照与 per-entry 错误。