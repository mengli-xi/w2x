# Round 生命周期（检查点 2 / WP6）

- 状态：已实现 `record start/stop/abort/rounds`、`record status` 的 Round 投影与 `rules reset --record`
- 代码：用例层 `internal/config/definition/{rounds.go,round_output.go,scope.go}`、账本与计数器
  `internal/config/store/round.go`、Record list 物化 `internal/config/materialize/record.go`、
  运行实例事实 `internal/session/lifecycle/round_support.go` + `internal/app/configdeps`
- 相关契约：[ADR 0017](adr/0017-checkpoint2-rules-record.md)（冲突时以它为准）、
  [命令契约 §1.2](COMMANDS.md)、[总设计 §6](DESIGN.md)、[配置存储与物化](config-state.md)、
  [Session 状态](session-state.md)、[rules/values/record 定义命令](rules-values-record.md)

## 1. 职责边界

```text
internal/commands/record             pflag 适配、公开 DTO 渲染
  ↓
internal/config/definition           phase 状态机、sequence/账本顺序、终态与清理事实
  ↓                       ↘
internal/config/store      internal/config/materialize
round.json + 计数器        w2x-record-active-managed（正文 + selected + 顺序 + read-back）
```

- Round 只记录一次局部规则激活：身份、sequence、起始 revision、终态与清理结果。**不拥有流量**：没有
  cursor、Store revision、captures、completeness 或 drain。
- 只有物化器写 Whistle；只有用例层推进 Session `activeRound` 指针；只有 store 写 `round.json` 与
  `record.json` 计数器。
- 没有常驻 worker、journal 或第二次轮询：崩溃恢复完全由“下一次同一个命令按 durable 事实继续”完成。

## 2. 状态机

```text
idle ──start──> registering ──物化 + read-back──> active ──stop──> completing ──> stopped
                    │                              │                  │
                    └──────────── abort ───────────┴──────────────────┴──> aborting ──> aborted
```

| 事实 | 唯一权威 | 说明 |
| --- | --- | --- |
| 当前 phase | Session `activeRound` 指针 | `registering/active/completing/aborting`；`stopped` Session 只接受 null |
| 本轮身份/序号/起始 revision | `records/<name>/rounds/<roundId>/round.json` | 起始写入后 identity 不可改 |
| 局部规则是否真的生效 | Record Rule HEAD 的 `activeRound.materialized` | 只有 read-back 通过才推进 |
| 这一轮是否结束 | `round.json` 终态 | `stopped`/`aborted`；终态不可再修改 |
| 历史轮数/最近一轮 | `record.json` 的 `roundCount`/`lastRoundId` | 与终态一起推进，幂等 |

### 2.1 `round.json` v2 字段

```jsonc
{
  "schemaVersion": 1,
  "id": "<uuid>",
  "sessionId": "<uuid>",
  "recordName": "login",
  "sequence": 1,
  "status": "registering|active|completing|aborting|stopped|aborted",
  "startedAt": "2026-01-02T00:00:00.000Z",
  "stoppedAt": null,
  "startSessionRulesRevision": 3,
  "startRecordRulesRevision": 1,
  "finalRecordRulesRevision": null,
  "termination": null,
  "cleanup": null
}
```

- 非终态时 `stoppedAt/finalRecordRulesRevision/termination/cleanup` 必须全部为 null；终态时四者必须
  同时存在且互相一致（`termination.at == stoppedAt`、`stopped` ↔ `cause: stop`）。
- `status` 的 `completing/aborting` 是 Session 指针上的 fence phase。账本在 fence 期间保持最后一个已
  确认状态（`registering`/`active`），终态写入时才推进；因此公开投影用“指针 phase + 账本事实”，
  不能假设两份文件逐步同步。
- `sequence` 在 start 时从 `record.json.nextSequence` 保留，一旦保留就不复用；崩溃留下的 gap 合法。
- `roundCount`/`lastRoundId` 只在**终态**推进：active Round 不计入历史。

### 2.2 `cleanup.recordRules` 的三个取值

| 取值 | 写入方 | 含义 |
| --- | --- | --- |
| `verified` | `record stop`、在线 `record abort` | Record list 已撤掉并 read-back 验证为空且未选中 |
| `deferred-to-next-start` | 离线 `record abort`（进程被证明消失） | 运行时列表无法当场清理；Session Rule HEAD 留下 `recordCleanupPending`，由下一次 `session start` 清空并 read-back |
| `discarded-with-session` | `session kill` | Record list 随该 Session 的 Whistle 实例与 storage 一起删除，w2x 没有单独 read-back |

`discarded-with-session` 是 ADR 0017 工程默认的就地扩展：kill 的终态在进程批次之前写入，此刻把
“随实例一起消失”写成 `verified` 或 `deferred-to-next-start` 都会在不可变账本里说假话。

## 3. `record start <name>`

准入门：durable `running`、初始创建已收尾、实例健康、没有 open Round、Record 存在、Round 历史未达
4096。健康检查复用 `session start` 的 ensure-running 探针（所有权证明 + 能力基线）。

顺序固定：

1. **只读预检**（`Materializer.PrepareRecordStart`）：Session list 正文 == `render(session desired)` 且
   selected；Record active list 为空且未选中；顺序符合 R21。任一不符返回 `MANAGED_RULES_DIRTY` 并
   hint `rules rebuild`——此时还没有 roundId、sequence 或任何本地写入。
2. **清理 pre-commit 残留**：`.create-*` staging 目录，以及“序号为 `nextSequence-1`、仍为 registering、
   没有被指针引用”的账本。后者从未发生 Whistle effect（指针是 start 的本地 commit point）。
3. **保留 sequence**：`record.json` 的 `nextSequence+1`、`revision+1`。
4. **写 registering 账本**：staging 目录写完完整 `round.json` 再原子 rename，正式目录可见时账本已完整。
5. **发布 registering 指针**（`startOperationId` = 本次操作）：从此这一轮被 fence，Session 规则被
   `SESSION_RULES_LOCKED` 锁住。
6. **物化 Record list**：先把 Record Rule HEAD 推进为 `{roundId, materialized:null}`（明确的 pending
   fence），再写正文并 selected，read-back 校验正文、selected 位、“Record list 在 Session list 之前”
   以及 Session list 仍 present + selected + 正文等于 desired（R21 要求两份同时 selected；Session list
   不是本次写的，不符按 `MANAGED_RULES_DIRTY` 报告），最后把 `materialized` 推进到 desired。
7. **账本 active → 指针 active**：`ready:true` 只表示局部规则已验证生效，不表示建立了流量观察边界。

崩溃恢复矩阵：

| 崩溃点 | durable 现场 | 下一次 `record start` |
| --- | --- | --- |
| 预检失败 | 无写入 | 修复 drift 后重试 |
| sequence 保留后、账本前 | 只有 gap | 清理 staging（无），重新分配新 sequence |
| 账本后、指针前 | 未引用的 registering 账本 | 作为 pre-commit orphan 删除，再分配新 sequence |
| 指针后、物化中 | 指针 registering + 账本 registering + HEAD pending | resume：校验起始 revision 不变 → 重做物化（幂等）→ active |
| 账本 active 后、指针 active 前 | 指针 registering、账本 active | resume：物化已验证 → 账本已是 active → 指针 active |

resume 分支不分配新 sequence、不改写 `startOperationId`、不重新计算起始 revision；起始 revision 与
账本不一致时返回 `ROUND_STATE_INVALID`（`REGISTERING_RULE_REVISION_MISMATCH`），交给 abort 收敛。

resume 的只读预检用 resume 口径（首次 start 的预检没有放宽）：Record Rule HEAD 的 fence 要么还没发布
（崩溃在指针与 HEAD 之间），要么正是本轮的 `roundId`——其他 roundId 仍按 `RECORD_ACTIVE_ROUND` 拒绝；
Record active list 只接受空/未选中，或正文已经等于期望值（Whistle 写入生效但 selected 位或顺序还没
补上），`BeginRecordRound` 会补齐 selected 位、`MoveBefore` 顺序与 `materialized`。

## 4. `record stop <name>`

准入门：durable `running` + 健康（ADR 0017 R23）。Whistle 不可达时返回原始健康错误并附
`record abort <name>` 的可执行 hint。指针 phase 决定行为：

- `active`：发布 `completing` fence（`completionCheckpoint: record-rules-cleared`）→ 撤列表并 read-back
  → 写终态 `stopped`/`stop`/`verified` + 计数器 → 清指针。
- `completing`：直接按同一序列收敛（幂等重试）。
- `registering`/`aborting`：返回 `ROUND_STATE_INVALID` + `record abort` hint，不猜测能否正常结束。

终态时间取 completing 状态的 durable `updatedAt`：它是重试时唯一不变的锚点，保证“账本已写、指针 CAS
失败”的重试写出完全相同的字节。

| 崩溃点 | 现场 | 下一次 stop |
| --- | --- | --- |
| fence 后、撤列表前 | 指针 completing | 重做撤列表（幂等）→ 终态 → 清指针 |
| 撤列表后、终态前 | 指针 completing、HEAD idle | 终态（列表已空）→ 清指针 |
| 终态后、计数器前 | 指针 completing、账本 stopped、计数落后 | 沿用账本事实重走 `PublishRoundTerminal`，补计数后清指针；账本字节不变 |
| 计数器后、清指针前 | 指针 completing、账本 stopped、计数已写 | 幂等确认计数后清指针；不重复计数 |
| 指针清除后 | 指针 null | `RECORD_NOT_ACTIVE` |

## 5. `record abort <name>`

abort 是唯一的离线收敛入口。它先把指针 fence 成 `aborting`（`abortOwner` = 本次操作），再按证据选择
清理方式：

- **健康**：撤 Record list 并 read-back → `cleanup: verified`。
- **进程被证明消失**：birth identity 明确 `missing`/`reused`，且旧 identity nonce 不再被该端口服务 →
  写 Session Rule HEAD `recordCleanupPending: true` → 清 Record HEAD 的 `activeRound` →
  `cleanup: deferred-to-next-start`。
- **unknown（活但不可达、身份未知）**：返回 `ROUND_CLEANUP_UNPROVEN`，不写终态、不撤列表、不清指针。
  指针停在 `aborting`，下一次 abort 仍可收敛。

`recordCleanupPending` 位于 **Session Rule HEAD**（`sessions/<uuid>/rules/head.json`，见
[config-state.md](config-state.md) §3），不复制到 `session.json`：它是配置层对“运行时列表还没撤掉”的
唯一义务，再加一份到 Session state 会出现两个标记的同步问题，而 `session.json` 的 schema 也不该为配置
清理义务增加可变字段。

离线收敛之后的恢复顺序（集成用例同样按此编写）：

```text
record abort login        # 终态 aborted/deferred-to-next-start，Session 仍 durable running
session stop              # 进程已消失，走 process-missing 路径收敛到 stopped
session start             # 消费 recordCleanupPending：清空并 read-back Record list，然后清标记
```

`session start` 对 running 状态只做 ensure-running 探测（不重启），所以在进程已消失时不会直接完成清理；
abort 成功结果因此附带 `session stop` 的可执行 hint。

跨步骤崩溃：标记与指针的顺序固定为“先写 Session 标记，再清 Record HEAD”。任意一步之后崩溃，重试
abort 会看到 `aborting` 指针并重做（幂等）；若指针已清而标记未清，`session start` 仍会清空列表；
不会出现“指针已清、标记没写、列表还残留”的组合。

终态账本存在不等于终态事务结束。stop/abort 重试都沿用已提交的终态事实，调用 `PublishRoundTerminal` 补齐 `roundCount/lastRoundId` 后才清指针；不重复撤列表或重算 cleanup/cause。`completing` 只接受 stopped，`aborting` 只接受 aborted，相反终态仍报冲突。已有终态时不依赖新的健康探测，离线 abort 的恢复 hint 仍按账本的 deferred 事实返回。

## 6. `record rounds` / `record status`

- `record rounds <name>` 是可收集 stream（`maxItems 256`、`maxBytes 4 MiB`、空列表 `No rounds.`），
  按 `sequence` 降序。它不探测 Whistle：账本已是全部可交付事实。
- `record status <name>` 返回定义 + `activeRound` + `lastRound`。`activeRound` 用指针 phase + 账本；
  账本已进入终态而指针尚未清除时只投影成 `lastRound`。`lastRound` 优先用 `lastRoundId`，它缺失但
  账本已有终态时按序号取最大的终态（覆盖“终态已写、计数器未推进”的崩溃窗口）。
- Record HEAD 的 `activeRound.roundId` 必须与 Session 指针一致，除“completing/aborting + HEAD 已 idle”
  外都按 canonical 状态错误 fail closed（`RULES_CANONICAL_STATE_INVALID`，`ACTIVE_ROUND_MISMATCH`）。

## 7. Round 期间的规则修改与 `rules reset --record`

- Session 作用域：`SESSION_RULES_LOCKED`。
- 本轮 Record：phase 为 `active` 时允许修改，立即写 Record active list 并 read-back（ADR 0017 R24）；
  `registering/completing/aborting` 返回 `SESSION_BUSY`（`ROUND_NOT_MUTABLE`）。
- 其他 idle Record：照旧只写本地 canonical，不访问 Whistle。
- `rules rebuild`：有 open Round 时返回 `SESSION_BUSY`。

`rules reset --record <name>` 只在该 Record 有 `active` phase 的 Round 时可用。它读取账本的
`startRecordRulesRevision`，发布一条**新的**单调 revision（恢复起始规则、priority 与 sequence，但保留当前序号高水位，记录
`operation: reset`、`roundId`、`restoredFromRevision`），立即物化并 read-back；不移动 current pointer、
不改写历史 revision、不恢复 Values。内容已经等于起始 revision 时返回 `changed:false`，不新增 revision；
否则 `changes.updated` 是恢复的规则条数。

`rules reset --record` 的 no-op 仍先收敛 pending 并检查 drift；物化失败后重试同一 desired，不新增 revision。外部改写返回 `MANAGED_RULES_DIRTY`，不覆盖漂移。

## 8. 与 `session kill` 的衔接

kill 对 open Round 的处理保持不变（durable `completing` 先按 normal terminal 收敛，其余 fence 成
`aborting`），终态写入升级为完整 v2 账本：

- commit 之后、进程批次之前写 `aborted` / `session-kill` / `discarded-with-session`，同时推进计数器；
- 时间取 kill commit 的 durable `updatedAt`，重试写出相同字节；
- 账本缺失时返回 `ROUND_STATE_INVALID`（`ROUND_LEDGER_MISSING`），kill 报
  `SESSION_KILL_INCOMPLETE`（`ROUND_TERMINAL_FAILED`）并要求先收敛，不伪造历史；
- 若账本已是符合 fence 的终态，kill 沿用其中的时间、最终 revision、cause 与 cleanup，补齐计数后清指针，不把 `verified` 改为 `discarded-with-session`，也不把 `user-abort` 改为 `session-kill`。相反分类的终态仍冲突，store 的逐字段比较不变。
- 配置子树随后被删除，因此 kill 之后 `record rounds` 不再有这一轮。

## 9. 错误与 hint

| code | 场景 |
| --- | --- |
| `SESSION_NOT_RUNNING` | Round 生命周期要求 durable running |
| `SESSION_RULES_LOCKED` | Round 期间修改 Session 作用域 Rules/Values |
| `SESSION_BUSY` | 其他 Record 已有 open Round；本轮 phase 不允许修改；`rules rebuild` |
| `RECORD_ALREADY_ACTIVE` | 同一 Record 已有 open Round |
| `RECORD_NOT_ACTIVE` | stop/abort/reset 时目标 Record 没有 open Round |
| `RECORD_ROUND_LIMIT_EXCEEDED` | Round 历史达 4096 |
| `ROUND_STATE_INVALID` | 账本缺失/不一致、phase 不可 stop、起始 revision 漂移 |
| `ROUND_CLEANUP_UNPROVEN` | Whistle 不可达且进程消失未被证明，拒绝离线收敛 |
| `MANAGED_RULES_DIRTY` | start 预检发现 w2x-owned list 被外部改写（hint `rules rebuild`） |
| `RULE_EFFECT_UNKNOWN` | 写 list 或 read-back 无法证明效果（保留 pending） |
| `WHISTLE_CAPABILITY_UNAVAILABLE` | `backRulesFirst` / multiple-choice 不满足（R21） |

`session stop` 的 `SESSION_ACTIVE_ROUND` 与 `session status/list` 的 Round warning 现在都带
`w2x record stop <record>` 的结构化 argv；`record stop` 的健康错误带 `w2x record abort <record>`；
离线 abort 的结果带 `w2x session stop <uuid>`。

## 10. Round 约束与理由

| 项目 | 行为 | 约束与理由 |
| --- | --- | --- |
| 流量所有权 | 无 Store、captures、cursor、drain、completeness | DESIGN §6：Round 只记录规则激活 |
| ready 含义 | 局部规则物化 + read-back | 不伪造流量观察边界 |
| phase | `registering/active/completing/aborting` | normal stop 由 `completing` 表达 |
| list 优先级 | **Record 列表在前** | ADR 0017 R21：局部优先，顺序读回校验 |
| cleanup 事实 | `verified`/`deferred-to-next-start`/`discarded-with-session` | 区分三种真实清理路径 |
| 离线清理标记 | Session Rule HEAD `recordCleanupPending`，不写 `session.json` | 避免第二份权威 |
| `abort` 与 `completing` | 视为已取得 normal fence，收敛为 `stopped`/`stop` | fence 一旦 durable 就不能被改写 |
| 计数推进 | `roundCount`/`lastRoundId` 与终态同一入口推进 | 投影不会自相矛盾 |
| `record rounds` 聚合上限 | 4 MiB / 256 items | 与可收集 stream 的统一口径一致 |

## 11. 验证

- `go test ./internal/config/store/`：账本创建/激活/终态幂等与不可改写、计数器、枚举顺序、staging
  忽略、pre-commit 清理边界、输入校验与锁复核。
- `go test ./internal/config/materialize/`：start 预检 drift、`backRulesFirst`、fence→read-back→
  materialized、pending 覆盖与 drift 只报告、撤列表、离线标记与 `session start` 清理。
- `go test ./internal/config/definition/`：start/stop/abort/reset 的成功路径与前置条件、registering
  与 completing 崩溃重试、pre-commit orphan、离线 abort 的 missing/unknown 证据、`recordCleanupPending`、
  status/rounds 投影、终态不可修改。
- `go test ./internal/session/kill/`：kill 写出完整 v2 终态（`aborted`/`session-kill`/
  `discarded-with-session`）、completing 收敛为 `stopped`、账本冲突 fail closed。
- `go test -tags integration -run 'TestIntegrationRecordRound|TestIntegrationKillWithActiveRound' ./internal/commands/rules/`：
  真实 Whistle 2.10.9 上的局部优先 202/418、Round 中修改与 reset、Session scope 锁定、两轮历史、
  离线 abort → stop → start 恢复、kill 的 `abortedRounds`。沙箱禁止 `/bin/ps` 时整例 skip。
恢复入口核查：`record abort` 遇 completing 复用 normal stop 收敛；`session stop` 对任何非空 Round 指针仍返回 `SESSION_ACTIVE_ROUND`，不代收尾；running 的 `session start` 只探测健康、不清指针。后两者不写终态或计数，无需改接线。
