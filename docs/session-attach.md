# workspace attachment：`session attach` / `session detach` 与 new/kill 接入

- 状态：已实现（除 `session status --wait` 按 ADR 0016 推迟外，session 命令组已全部实现；
  session-group 复审已完成，本次为统一修复）
- 代码：`internal/session/workspace`（binding/epoch/journal 存储与 discovery）、
  `internal/session/attach`（事务协调、attach/detach 用例、new-commit 与 kill detach-all）、
  `internal/commands/session`（命令注册）
- 相关契约：[总设计 §3.1](DESIGN.md)、[命令契约 §1.1](COMMANDS.md)、
  [Session 持久状态](session-state.md)、[`session new`](session-new.md)、
  [`session stop/start`](session-stop-start.md)、[`session kill`](session-kill.md)
- 测试：`internal/session/workspace/*_test.go`、`internal/session/attach/*_test.go`、
  `internal/session/create/*_test.go`、`internal/commands/session/*_test.go`；集成用例带
  `//go:build integration`

命令与安全边界由本文及相关契约定义。w2x 没有 Collector、Live Store 或第二份流量缓存；
Round 不属于 attachment 的职责。attachment 只表示“这个 workspace 当前选择哪个 managed Session”。

## 1. 职责边界

```text
internal/session/workspace/
  workspace.go     canonical workspace（realpath + SHA-256）、ancestor 枚举、错误码
  binding.go       forward binding 的严格编解码、digest、projection
  repository.go    workspaces/<hash>/attachment.json 的安全读写、orphan 观察、bounded flat scan
  registry.go      epoch seqlock 与 journal 的 schema/cap/图闭合校验
  registrystore.go epoch/journal 文件入口（create-if-absent / atomic / fsync）
  discovery.go     只读 nearest discovery（seqlock 稳定窗口）+ `session.WorkspaceAttachments` 端口

internal/session/attach/
  attach.go        依赖注入、错误码、lifecycle 准入与共用 predicate
  transaction.go   `attachments lock → sorted session locks` 的 exact-final 事务与崩溃重放
  mutation.go      exact-final batch 组装、state attachments-only 克隆、capacity orphan 选择
  service.go       attach/detach use case、new-commit、name 激活与 marker clear finalizer
  kill.go          kill 的 binding 证明（fast path + bounded scan）与 detach-all 批次
  plan.go          `session new` 的 canonical autoAttachPlan
  command.go       `session attach` / `session detach` 的编排与错误映射
  output.go        public DTO（不暴露 bindingId/workspaceHash）与 text 渲染
```

本包不解析命令行、不渲染终端、不做 HTTP/进程操作，也不实现 Session lifecycle。

## 2. 存储布局

```text
<HOME>/.w2x/go-v1/
  workspaces/<sha256(realpath(workspace))>/attachment.json   forward binding
  transactions/attachment-epoch.json                          epoch seqlock
  transactions/attachment.json                                write-ahead journal
  transactions/.<canonical basename>.<32 位随机 hex>.tmp        尚未发布的专属临时文件
  locks/attachments.lock/                                     attachment 事务锁
  sessions/<uuid>/session.json                                attachments 反向索引
```

workspace 目录内不创建任何文件。所有状态路径来自 `internal/storage` 的固定 `go-v1/` 布局。

Forward binding（`schemaVersion: 1`，canonical JSON，≤ 8 KiB）：

```json
{
  "schemaVersion": 1,
  "bindingId": "<uuid v4>",
  "workspacePath": "/repo/app",
  "workspaceHash": "<sha256>",
  "sessionId": "<uuid v4>",
  "sessionName": "ios-login",
  "attachedAt": "2026-11-20T10:00:00.000Z"
}
```

session 反向索引沿用 `session.Meta.Attachments`（`bindingId/workspacePath/workspaceHash/attachedAt`）。
读取方在 parse 之前先做 4096-byte 路径上限、8 KiB binding 上限、非 symlink、普通文件、恰好 0600、
目录 0700 与 hash 重算一致性校验；任何一项不满足都返回 `SESSION_WORKSPACE_BINDING_CORRUPT`，
绝不降级成“这一层没有绑定”，也不会跳过后继续采用更远的父级绑定。

## 3. 事务协议（epoch + journal）

- 事务锁固定为 `attachments lock → 按 UUID 排序的 session locks`，按序逐个“先拿该资源的跨进程排队
  闸门、再拿锁”，闸门与锁同生命周期；任一锁在有界等待（默认 10 s，`details.waitedMs` 给出实际等待）
  用尽后仍 busy 就逆序释放已持有的锁并返回 `SESSION_LOCKED`。持锁期间只做文件/state I/O。
- `attachment-epoch.json` 是单调 seqlock：stable 为偶数且无 operation，mutating 为奇数并携带
  operationId。接近 `Number.MAX_SAFE_INTEGER` 时返回 `SESSION_ATTACHMENT_EPOCH_EXHAUSTED` 且不开始
  mutation。
- journal 的 schema/上限：≤ 2 个 session、≤ 32 个 binding、单 session final state ≤ 256 KiB、
  序列化 ≤ 1 MiB。每个 `final.state` 是完整 exact state（revision 恰为 expected + 1），
  forward/reverse 图必须闭合。
- 写序：durable odd epoch → 完整 journal 原子 create-if-absent 发布并确认目录 barrier →
  全部 final state/binding → 重读验证 → 删除 journal 并同步目录 → durable even epoch。
  fresh epoch 与 journal 共用 `AtomicCreatePrivateFileGuarded`：同目录随机 `O_EXCL` temp →
  写完整正文 → fd chmod 0600 → 文件 fsync → close → 锁与目标前提 fence → 内核原子 no-replace
  rename → 父目录 fsync。rename 是内容提交点，父目录 fsync 是允许下一项 mutation 的持久化点。
  不在 rename 前额外 fsync temp 所在目录；已有 epoch 仍用 guarded 原子替换。
- rename 后目录 fsync 失败不删除 canonical，也不能只凭正文相同就写 final：精确读回本事务的
  epoch/journal、复核锁并重做目录 barrier，仍失败就停止。跨命令 replay 同样先确认 journal barrier。
  平台或文件系统不支持原子 no-replace 时返回 `ATOMIC_NOREPLACE_UNSUPPORTED`，不降级成
  lstat + 普通 rename；Darwin 要求 `RENAME_EXCL`，Linux 要求 `RENAME_NOREPLACE`。
- 恢复规则固定：odd + journal 存在 ⇒ 按 journal 重放；odd + journal 不存在 ⇒ 只可能发生在首个
  state/binding 写入前或 final 验证 + journal 删除后，直接推进 even；stable + journal 存在或
  epoch 缺失 + journal 存在 ⇒ `SESSION_ATTACHMENT_RECOVERY_FAILED`。
- 未发布 temp 不是 intent，绝不提升、解析或据其正文猜提交状态；odd + 无 canonical journal 仍推进 even。
  temp 位于 0700 transactions 目录、文件为 0600，名字只来自固定 epoch/journal basename 与随机 token。
  正常失败只按 inode 复核删除本次 temp；崩溃残留不被只读或 mutation 入口自动清理，也不阻塞其它 Session。
  未枚举或认领未知条目；不认领旧 `.session.json.<token>.tmp`，kill 的未知内容拒绝规则不变。
- 旧合法 journal 仍严格读取。空/半写 canonical journal 保持 `journal-schema` fail-closed，不能当 absent：
  先备份现场，审计全局 forward/reverse 状态，再定点修复，不建议直接删除 journal。
  epoch/journal schema 仍为 1，公开 dataVersion 不变，无状态迁移。
- 每条 `final.state`/binding 的 replay 只接受 `current == expected`（写 final）或 `current == final`
  （no-op）；第三种 digest/revision 一律 fail closed，不覆盖别人的合法 mutation。
- reconcile 先只读两次 epoch/journal；同一 stable epoch 且均无 pending 时不取写锁。
  读到 pending、变化或读取错误时获取 attachments 锁，锁内重查；后续 mutation 的 exact expected
  precondition 与会话锁内 pending 检查不变，不把只读快路径当作长期无并发的证明。
- 命令级失败语义与契约一致：先 reconcile 再 mutation（成功加 `SESSION_ATTACHMENT_RECOVERED`）；
  本命令已发布 journal 但写入失败时同一次调用内做一次幂等收敛（成功加
  `SESSION_ATTACHMENT_TRANSACTION_RECOVERED`）；仍不收敛返回
  `SESSION_ATTACHMENT_TRANSACTION_INCOMPLETE` 并保留 journal。发布冲突沿用 `epoch-already-exists` /
  `journal-already-exists`（reasonCode: `RENAME_TARGET_EXISTS`）；IO 失败沿用 `SESSION_STATE_IO_FAILED`，reasonCode 区分
  `ATOMIC_NOREPLACE_UNSUPPORTED` / `DIRECTORY_SYNC_FAILED`；kill-commit 保留 kill incomplete 映射。

## 4. nearest binding discovery

- 只读端口（`start/stop/status` 省略 positional 时）使用 `workspace.Discovery`：读取 epoch 前值 →
  逐级向上查找 binding → 再读 journal/epoch 后值。只有两次 epoch 相同、无 pending journal 且仍为
  stable 才接受结果；最多重试 2 次，仍不稳定返回 `SESSION_ATTACHMENT_RECOVERY_REQUIRED`。
- 只读路径不 reconcile、不 reclaim 锁、不写文件；fresh registry（epoch/journal 都不存在）视为
  virtual stable epoch 0。
- attach/detach 在 `attachments lock` 内重新执行 nearest discovery，因此并发 writer 无法让 detach
  删除错误的祖先层级。
- `session new` 的 autoAttachPlan 使用同一 discovery，但会先 reconcile（`new` 是 mutation），
  命中祖先时把 `bindingRoot` 设为该祖先并冻结其 forward digest 作为 expected precondition。

## 5. 命令语义

### 5.1 `session attach <name-or-uuid>`

```json
{
  "changed": true,
  "workspace": { "cwd": "/repo/app", "bindingRoot": "/repo/app" },
  "previousSession": null,
  "session": { "id": "<uuid>", "lifecycle": "running" },
  "attachedAt": "2026-11-20T10:00:00.000Z"
}
```

- 只接受 running/stopped：过渡态 `SESSION_BUSY`（带稍后重试 hint），needs-recovery
  `SESSION_NEEDS_RECOVERY`，不存在 `SESSION_NOT_FOUND`（UUID 只命中 completed 回执时
  `SESSION_ALREADY_KILLED`）。不做 live probe。
- 最近绑定已指向同一目标且反向索引完全一致 ⇒ `changed:false`，保留原 `attachedAt`，不写 journal、
  不增加 revision、不产生 warning。
- 绑定在别处 ⇒ 单事务 rebind：目标加入 reverse、旧目标移除 reverse、forward 改指新目标。
- 命中祖先绑定时 warning `SESSION_ANCESTOR_ATTACHMENT_UPDATED`，表示该祖先下没有更近 override 的
  目录都会受影响。public DTO 不暴露 `bindingId/workspaceHash`。
- 目标已有 16 条绑定 ⇒ 只按 reverse index 检查最多 16 个 workspace path，只有 forward/reverse
  完全一致且路径明确 `ENOENT` 的条目才能通过 `capacity-gc` 事务删除；之后仍满返回
  `SESSION_ATTACHMENT_LIMIT_REACHED`（成功回收时带 `SESSION_ORPHAN_ATTACHMENTS_REMOVED`）。
  17–32 条只允许单调减少；>32 返回 `SESSION_ATTACHMENT_RECOVERY_LIMIT`。
- running 仍有 `creationCommit` 时：只有 cwd 与持久化 `autoAttachPlan.cwd` 完全相同的“原 workspace”
  可以完成 initial finalize；其它 workspace 返回 `SESSION_CREATION_COMMIT_PENDING` 与同名 `new`
  的 hint。exact finalize 失败返回 `SESSION_AUTO_ATTACH_FAILED`。

### 5.2 `session detach`

```json
{
  "changed": true,
  "workspace": { "cwd": "/repo/app/src", "bindingRoot": "/repo/app" },
  "detachedSession": { "id": "<uuid>", "lifecycle": "running" },
  "effectiveSessionAfter": null
}
```

- 只删除最近一层绑定，不级联 ancestor；一次调用不会删除多个 workspace。
- 没有绑定 ⇒ exit 0、`changed:false`、`bindingRoot:null` 与 `SESSION_NOT_ATTACHED` warning
  （pending journal 仍会先被 reconcile，不会永久停在 recovery-required）。
- 删除后立即重新执行 ancestor resolution：若继承了另一 binding，返回 `effectiveSessionAfter` 并添加
  `SESSION_PARENT_ATTACHMENT_ACTIVE` warning 与“再 detach 一次”的 hint。
- binding 存在但 path/hash/schema 不匹配、为 symlink、类型或权限不安全 ⇒ operational error，
  不按“不存在”吞掉。
- detach 只删除 workspace attachment，不停止或删除 Session。

## 6. `session new` 的接入

1. 首次 `creating` 写入前通过 `AutoAttachPlanFor` 冻结 canonical plan：`cwd`、选定 `bindingRoot`、
   `workspaceHash`、`expectedBindingDigest`（无既有绑定为 null）与 operationId。
2. Whistle preflight 通过后，同一次 CAS 发布 `running + creationCommit: {phase:"auto-attach-pending"}`。
3. 释放 session 锁后执行 `new-commit` attachment 事务：双向写入，exact final state 把 marker 单向
   推进为 `attachment-verified-name-pending`（不清 marker）。
4. 独立 name 锁把记录 `reserved → active`；随后重新取得 session 锁，验证冻结绑定仍 exact，再以
   session CAS 清除 marker。该 CAS 是 `new` 的 durable success linearization point。
5. 失败时返回 `SESSION_AUTO_ATTACH_FAILED`（details 含 `sessionCreated/sessionId/lifecycle:running/
   proxyReady:true/attached:false` 与同名 `new` hint），不停止健康实例。同名 `new` 按 state/name
   两侧收敛：auto-attach-pending 重放原 plan（且必须从原 canonical workspace 发起，否则
   `SESSION_NEW_RETRY_CONFLICT`）；attachment-verified + reserved 只做 name CAS；active name +
   attachment-verified 只做 session CAS；active name + marker absent 才返回 `SESSION_NAME_IN_USE`。

marker 任一 phase 存在时，普通 start/stop/attach/detach 都阻断（原 workspace 的 exact attach
除外）；显式 kill 可以竞争，但会让最后的 session CAS 失败。

## 7. `session kill` 的接入

- 长证明阶段先 reconcile pending journal，再只按 reverse index 直读每个对应 hash 目录并验证 forward
  binding，分类 `active`（路径仍存在）/`orphan`（明确 ENOENT）/`uncertain`（permission/timeout/
  identity mismatch ⇒ commit 前安全失败，`--force` 也不能绕过）。
- 索引不一致（forward absent 或字段不 exact）时执行 2 秒 bounded flat scan：非递归 readdir、
  只读固定名称与限长 JSON、结果 ≤ 32 条、第 33 条返回 `SESSION_ATTACHMENT_RECOVERY_LIMIT`、超时返回
  `SESSION_WORKSPACE_SCAN_TIMEOUT`。scan 结果写入 proof 并产生 `SESSION_BINDINGS_RECOVERED` warning。
- 多个 active binding 且没有 `--force` ⇒ `SESSION_SHARED_BY_WORKSPACES`（安全 count/路径 + `--force`
  hint），零 destructive mutation；orphan 不需 `--force`。
- killing commit 之后、删除 session state 之前，state 批次先释放 session 锁，再用同一个事务协议删除
  全部 workspace 绑定并清空 reverse index（journal kind `kill-commit`），随后重新取得 session 锁继续
  删 state。detach-all 失败返回 `SESSION_KILL_INCOMPLETE`（pendingStep=state），同一 UUID 重试幂等
  继续；`detachedWorkspaces` 与 `resources.workspaceBindings` 使用真实结果（`deleted`/`absent`）。

## 8. 错误码与 warning

| code | 退出 | 场景 |
| --- | --- | --- |
| `SESSION_WORKSPACE_UNAVAILABLE` | 1 | cwd 不可用或 realpath 失败 |
| `SESSION_WORKSPACE_PATH_TOO_LONG` | 1 | canonical 路径超过 4096 bytes |
| `SESSION_WORKSPACE_BINDING_CORRUPT` | 1 | hash/path/schema/类型/权限/双向索引不一致 |
| `SESSION_WORKSPACE_SCAN_TIMEOUT` | 1 | kill flat scan 超时 |
| `SESSION_ATTACHMENT_RECOVERY_LIMIT` | 1 | attachment 恢复超过 32 条 |
| `SESSION_ATTACHMENT_RECOVERY_REQUIRED` | 1 | 只读快照遇到 pending journal 或窗口不稳定 |
| `SESSION_ATTACHMENT_RECOVERY_FAILED` | 1 | epoch/journal 组合无法解释 |
| `SESSION_ATTACHMENT_TRANSACTION_INCOMPLETE` | 1 | journal 已发布但 final 未收敛，可重试 |
| `SESSION_ATTACHMENT_EPOCH_EXHAUSTED` | 1 | seqlock 无法继续推进 |
| `SESSION_ATTACHMENT_LIMIT_REACHED` | 1 | 16 条正常上限已满 |
| `SESSION_BUSY` / `SESSION_NEEDS_RECOVERY` | 1 | attach 目标处于过渡态 / needs-recovery |
| `SESSION_CREATION_COMMIT_PENDING` | 1 | initial creation 收尾尚未完成 |
| `SESSION_CREATION_COMMIT_CONFLICT` | 1 | marker 在收尾期间被改写 |
| `SESSION_AUTO_ATTACH_FAILED` | 1 | Session 已 running，但 initial attachment 无法完成 |
| `SESSION_SHARED_BY_WORKSPACES` | 1 | kill 发现多个 active workspace 且无 `--force` |
| `SESSION_LOCKED` / `SESSION_LOCK_RELEASE_FAILED` | 1 | 事务锁有界等待后仍 busy / 释放未确认 |

warning：`SESSION_NOT_ATTACHED`、`SESSION_ANCESTOR_ATTACHMENT_UPDATED`、
`SESSION_PARENT_ATTACHMENT_ACTIVE`、`SESSION_ORPHAN_ATTACHMENTS_REMOVED`、
`SESSION_ATTACHMENT_RECOVERED`、`SESSION_ATTACHMENT_TRANSACTION_RECOVERED`、
`SESSION_BINDINGS_RECOVERED`、`SESSION_LOCK_RELEASE_FAILED`。

## 9. 事务与查询约束

| 项目 | 行为 | 约束与理由 |
| --- | --- | --- |
| kill 授权 | journal 不携带 `authority` | kill 不可逆线性化点是 killing state 的 revision CAS；detach-all 只是 commit 之后的幂等批次 |
| kill 的 attach 原子性 | killing commit 先落 state，随后同一事务协议删 binding | killing 不可逆、binding 只减不增；crash 后由同一 UUID 重试收敛 |
| `session new` retry 输入校验 | creating state 内 `normalizedOptionsDigest` + `autoAttachPlan`；marker-pending 只校验原 workspace | name 记录只承担 name→UUID 与创建 operation 交叉校验（见 session-state.md §8） |
| reserved-only 窗口重算 plan | 按当前 canonical workspace 重新规划 | 该窗口没有 state、持久化 plan 或 binding/进程副作用 |
| orphan 回收后的 warning | 成功路径 warning，错误路径只给 details | 保持 exit code 与 warning 语义不混淆 |
| `status/list` 的 attachment 投影 | 复用 `workspace.Discovery.AttachmentSnapshot`：只观察 epoch/journal 稳定窗口，pending 时投影为 `recovery-required`，不做逐条 forward 校验 | 只读路径不 reconcile；forward/reverse exact 是 mutation 事务的不变量，查询只报告“此刻能否证明” |

## 10. 验证

- `make check`（gofmt、vet、默认/race/personal 测试、两种 flavor 构建）。
- `workspace` 单测：canonical hash/长度、binding 编解码与 digest、符号链接/宽权限/未知字段拒绝、
  journal cap 与图闭合、fresh registry 不创建文件、从子目录发现祖先 binding。
- `attach` 单测（真实文件系统 + 内存锁 + 假时钟）：attach/detach 正常与幂等、rebind、祖先继承与逐层
  detach、不安全 binding 报错、busy/needs-recovery/不存在、容量上限与 orphan 回收、锁争用、
  journal 发布后崩溃（state 已写/未写两种）幂等收敛、third digest fail closed、initial creation 的
  exact finalize 与幂等、kill 证明 fallback/unsafe/scan 超时、detach-all 与无绑定批次、
  autoAttachPlan 使用祖先 binding、只读 discovery 对 pending journal 安全失败。
- `create` 单测：成功后自动 attach、name 激活失败返回 `SESSION_AUTO_ATTACH_FAILED` 并保留 marker、
  name 已激活但 name 锁释放失败降级为 `SESSION_LOCK_RELEASE_FAILED` warning 且 marker 继续清理、
  同名 `new` 只完成收尾（不重新 spawn）。
- `lifecycle` 单测：marker 存在时 start/stop 返回 `SESSION_CREATION_COMMIT_PENDING` 且状态不变。
- `commands/session`：attach/detach help、缺少/多余 positional、不存在目标、无绑定时 detach 的 warning、
  生产装配（真实 `DefaultDeps`）断言关键依赖非 nil 并跑一次 detach/attach 路径。
- `session status/list`：pending journal 时 `status` 返回 `SESSION_ATTACHMENT_RECOVERY_REQUIRED`、`list`
  只把受影响条目投影成 `recovery-required` 并给 outer warning；running + marker 投影
  `creationCommit` 与 `SESSION_AUTO_ATTACH_PENDING`（详见 [session-query.md](session-query.md)）。
- `//go:build integration`（真实 Whistle 2.10.9、临时 HOME/WHISTLE_PATH/workspace）：子目录内
  `new a`（自动 attach）→ 无 positional 的 `stop`/`start` 命中它 → `detach` → 无 positional 的
  `stop` 返回 `SESSION_TARGET_REQUIRED` → `attach a` → `kill a` 后 binding 被移除、
  `detachedWorkspaces` 正确、state 已删除。沙箱禁止 `/bin/ps` 时整例 `t.Skip`。

```bash
W2X_TEST_NODE=/path/to/node \
W2X_TEST_WHISTLE_CLI=/path/to/node_modules/whistle/bin/whistle.js \
go test -tags integration -timeout 20m ./internal/commands/session/ -run Integration -count=1 -v
```
### 原子发布与 IO 计数

新增用例在 temp 创建、半写、文件 fsync 后、rename 前后、目录 fsync 后退出子进程，检查 canonical
只能 absent 或完整；重建 coordinator 覆盖两份 final state、binding、journal 删除后的恢复，仍只接受
expected/final。另覆盖目录 barrier 持续失败时 initial publisher/replay 都不写 final、并发 no-replace、
已有 canonical/链接、旧空/半写 journal、未知临时条目与另一 Session 的 mutation。

计数入口：`scripts/benchmark/attachment-io-count.py`（临时 Go overlay，不改工作树或 GOROOT）。
在 `TestIntegrationWorkspaceAttachmentLifecycle` 的生产装配 `runCLIWith` 边界计数：`os.File.Write`、
文件/目录 `Sync`、普通及排他 rename；包含锁 quarantine，排除命令外 fixture 与清理。插桩的 `Stat`
只为区分文件与目录，不用于耗时比较。临时 HOME、WHISTLE_PATH、workspace 全在 `/tmp`。

| 命令 | 改前：数据写 / 文件 fsync / rename / 目录 fsync | 改后 |
| --- | --- | --- |
| fresh `session new` | 36 / 36 / 39 / 55 | 36 / 36 / 41 / 55 |
| 带一个 binding 的 `session kill` | 53 / 53 / 68 / 92 | 53 / 53 / 69 / 92 |

new 的旧值与此前 36 / 36 / 39 / 55 一致：journal 多一次 rename，fresh epoch 另多一次；已有 epoch
的 attachment 事务只多一次。数据写与两种 fsync 次数不变，没有减少 kill 同步。此表不代表延迟实测；
Linux 仅交叉构建/vet，文件系统排他语义须在 Linux 宿主机补验。
