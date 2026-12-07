# Rules / Values / Record 定义命令（检查点 2 / WP4）

- 状态：已实现 `rules apply/add/update/remove/clear/reset/list/show/rebuild`、
  `values add/update/remove/list/show`、`record create`（别名 `new`）/`remove/list/status/rounds/
  start/stop/abort`；Round 生命周期见 [round-lifecycle.md](round-lifecycle.md)
- 代码：命令层 `internal/commands/{rules,values,record}`、用例层 `internal/config/definition`、
  生产装配 `internal/app/configdeps`
- Round：`record start/stop/abort/rounds`、`record status` 的 Round 投影与 active Record 的立即物化见
  [round-lifecycle.md](round-lifecycle.md)
- 相关契约：[ADR 0021 R47](adr/0021-profile-priority-exact-filter.md)（优先级与顺序以它为准）、
  [ADR 0017](adr/0017-checkpoint2-rules-record.md)、
  [命令契约 §1.2](COMMANDS.md)、[总设计 §6](DESIGN.md)、[配置存储与物化](config-state.md)

## 1. 职责边界

```text
internal/commands/{rules,values,record}   pflag 适配、作用域 flag、输出投影
  ↓ 结构化输入 / 公开 DTO
internal/config/definition                目标解析、mutation 锁、canonical commit、物化编排
  ↓                                   ↘
internal/config/store（权威源）        internal/config/materialize（managed list）
```

- 命令层不读写文件、不解析 JSON、不访问 Whistle；用例层不打印输出、不解析 argv。
- 三个命令组共用 `internal/app/configdeps` 这一份生产装配：同一 go-v1 布局、同一把 Session 锁、
  同一个 canonical store、同一个物化器、同一个 workspace discovery。
- Session/Record 不新增第二套规则存储、Rule lock、Record 索引或 Round schema；profile 的独立文件与锁见 §1.1。

### 1.1 Profile 文件编辑分支

`internal/commands/profileedit` 在 Session handler 前分流；profile 存储/变换在 `internal/profile`，
目录查找独立放在 `internal/profile/discovery`。这不是 Session 第二权威源：profile 是 Session 外配置，
文件编辑分支不注入或自动同步；session new 的快照注入见 [profile.md §6](profile.md#6-session-new-注入排序与快照)。以下 §2/§5/§6 的 Session 目标/物化/准入仅适用于未带 `--profile` 的调用。

`rules add/update/remove/clear/apply/list/show`、`values add/update/remove/list/show` 增加完整
`--profile <level>/<name>`，与 `--record` 互斥；reset/rebuild 不接受。完全不读 W2X_SESSION/attachment，
不启动 Session 诊断旁路，不碰 managed lists。文件必须先 create，缺失 `PROFILE_NOT_FOUND`。
priority/update/replace/merge 的内容与排序语义沿用 WP1；文件不存 sequence，以数组顺序表达。
相同规范内容 `changed:false`，不改 inode/mtime；前缀后的规则名最长 64。详见 [Profile](profile.md)。

profile scope 的 DTO 有 `scope:"profile"/profile/path/digest`、不带 revision；规则 item 有 priority、
无 layer。Value 无 updatedAt，digest 是整份文件，单值摘要另叫 valueDigest，reference 为未来的
Session 引用。已有 Session/Record 形状不变、dataVersion 不增加。下文 DTO 表仍描述原有两个 scope。

## 2. 目标解析

这些命令**没有** session positional selector，也不接受 `--session`（见 [目标解析](session-state.md) §7）：

```text
W2X_SESSION > nearest workspace attachment
```

- `W2X_SESSION` 由 `cli.Env.LookupEnv` 注入；空白、非法或指向不存在 Session 时直接失败，不回退
  attachment。
- 两者都没有时返回 `SESSION_TARGET_REQUIRED`（operational）。
- mutation 在 ambient 解析前先 reconcile 既有 attachment journal；取得 Session 锁后若发现新的
  pending journal 涉及本 UUID，释放锁、reconcile 并重新解析（有界 3 次），不制造
  `session lock → attachments lock` 的嵌套锁序。
- 只读命令（`rules list/show`、`values list/show`、`record list/status`）不 reconcile、不取锁，
  只读取一次 atomic HEAD 及其引用的不可变内容。

## 3. 作用域

| 命令面 | 说明 |
| --- | --- |
| `--profile <level>/<name>` | 独立 profile 文件，必须带 global/project 层级，不解析 Session |
| 未给 `--record` / `--profile` | Session RuleSet / ValueSet |
| `--record <name>` | 该 Session 下显式存在的 Record |
| `--record=` | 空串按 `RECORD_NAME_INVALID` 拒绝，不静默退回 Session scope |
| `record create` | Record 必须显式创建；`rules/values --record` 不隐式创建，缺失返回 `RECORD_NOT_FOUND` |
| `rules rebuild` | 不接受 `--record`，只作用于 running Session 的全部 managed artifact |

Record name 文法 `^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`，UUID v4 形状被拒绝（首版没有 Record UUID
索引，允许它会让人误以为存在不可变 identity）。

## 4. 命令与输出

```text
w2x rules apply <json-file> [--merge] [--record <name> | --profile <level>/<name>]
w2x rules add <name> <rule> [--priority <0-999>] [--record <name> | --profile <level>/<name>]
w2x rules update <name> <rule> [--priority <0-999>] [--record <name> | --profile <level>/<name>]
w2x rules remove <name> [--record <name> | --profile <level>/<name>]
w2x rules clear [--record <name> | --profile <level>/<name>]
w2x rules list [--record <name> | --profile <level>/<name>]
w2x rules show <name> [--record <name> | --profile <level>/<name>]
w2x rules rebuild

w2x values add|update <name> [value] [--file <path>] [--record <name> | --profile <level>/<name>]
w2x values remove <name> [--record <name> | --profile <level>/<name>]
w2x values list [--record <name> | --profile <level>/<name>]
w2x values show <name> [--record <name> | --profile <level>/<name>]

w2x record create|new <name>
w2x record remove <name> [--force]
w2x record list
w2x record status <name>
w2x record rounds <name>
w2x record start <name>
w2x record stop <name>
w2x record abort <name>
```

- `rules.list` / `rules.show` 的 `dataVersion: 2`（增加 priority/layer、排序语义变化）；其余定义命令仍为 1，
  Round 生命周期命令仍为 2。`apply/add/update/remove/clear/show/rebuild`、`values add/update/remove/show`、
  `record create/remove/status` 是 unary（拒绝 NDJSON），三个 `list` 是可收集 stream（JSON 聚合 /
  NDJSON / text，默认 JSON）。
- 收集策略：`rules list` / `values list` / `record list` 都是 `maxItems: 256`、`maxBytes: 4 MiB`；
  单 item 上限分别是 256 KiB / 64 KiB / 64 KiB。空 scope 是成功的空集合，text 输出
  `No rules.` / `No values.` / `No records.`。
- 聚合超限返回 `CLI_JSON_LIMIT_EXCEEDED` 并给出可执行的 NDJSON hint；hint 会保留本次显式作用域 flag
  （例如 `w2x rules list --record login --format ndjson`），不会把 Record scope 的建议变成 Session scope。
- 单 item 超限返回 `CLI_ITEM_LIMIT_EXCEEDED`：JSON/NDJSON 按 canonical JSON 字节计量（控制字符转义会
  计入），text 按渲染后的文本计量。

公开 data（规则 item 按 ADR 0021 升级，其余沿用）：

| 命令 | data |
| --- | --- |
| Rules mutation | `operation/scope[/recordName]/changed/revision/ruleCount/changes{added,updated,removed}` |
| `rules list/show` item | `scope[/recordName]/revision/name/value/priority/layer[/profile]`（完整未脱敏 DSL block；不公开写入序号） |
| `rules rebuild` | `operation:"rebuild"/changed/checkedCount/repairedCount/verified` |
| Values mutation | `operation/scope[/recordName]/changed/revision/valueCount/name/reference`（add/update 另带 `bytes/digest/updatedAt`，remove 省略） |
| `values list` item | `scope[/recordName]/revision/name/reference/bytes/digest/updatedAt`（不含正文） |
| `values show` | summary + 完整 `value` |
| Record 定义 | `sessionId/name/createdAt/updatedAt/revision/currentRulesRevision/roundCount/activeRoundId/lastRoundId` |
| `record create/remove` | `changed:true` + `record`（remove 另带 `deletedRounds`） |
| `record status` | `record` + 真实 `activeRound`/`lastRound`（账本缺失/不一致时 `ROUND_STATE_INVALID`） |
| `record rounds` item | `itemType:"round"` + 账本投影（按 sequence 降序） |
| `record start` | `ready/record/round`（`ready` 只表示局部规则已验证） |
| `record stop/abort` | `record/round`（终态账本投影） |
| `record list` item | `itemType:"record"` + `record` |

Values 的 `reference` 由用例层生成：Session 为 `{w2x:session:<name>}`，Record 为
`{w2x:record:<record-name>:<name>}`。Rule 正文里的相对引用 `{name}` 只在渲染 managed list 时按作用域
展开，`rules show/list` 仍返回用户原文。

`record new` 是 `record create` 的别名：`cli.Module.Aliases` 只替换最后一段路径，descriptor 与 hint
argv 仍使用主路径。

### 4.1 Rule 输入与整批容量

- Rule/Value name 使用 `^[a-z0-9](?:[a-z0-9._-]{0,62}[a-z0-9])?$`，不 trim、lowercase 或 Unicode
  normalization；Rule name 可为 UUID 形状，Value 额外拒绝 `w2x.identity`。Record name 另见 §3。
- Rule value 必须是严格 UTF-8；CRLF/lone CR 统一为 LF，保留首尾空行、空格、Tab、普通注释与其他
  Unicode。空白正文、NUL 或任一行以 `# @w2x:` 开头都报 `RULE_VALUE_INVALID`，防止伪造结构 marker。
- `rules apply` 只接受 JSON 对象（key 为合法 name、value 为 DSL string），拒绝重复 key、非法 UTF-8、
  非字符串、尾随内容及非法正文。整批先解析/校验，再生成一个目标 RuleSet；失败不写 revision 或 Whistle。
  默认 replace 删除可替换集合中未出现的 name（Session 注入项保留）；`--merge` 为原子 upsert；一次最多推进一个 revision。
  `apply {}` 等价 clear，`apply --merge {}` 为 no-op。update 替换整个 block，不支持改名或行内 patch。
- 生产容量由配置域的 limits 集中定义（Rules/Values 在 `internal/config/limits.go`，Record/Round
  在 `internal/config/definition` 与 `internal/config/store`），并可测试注入：apply 文件 2 MiB、单 Rule 64 KiB、
  每 scope 256 Rules / canonical RuleSet 1 MiB；单 Value 512 KiB、每 scope 64 Values / canonical
  ValueSet JSON 1 MiB；每 Session 256 Records、每 Record 4096 Rounds、Round 账本 256 KiB。
  `ruleSetBytes` 只计规范化后 `{name,value}` 数组的 deterministic JSON 字节（含 JSON 转义），
  不计 priority、sequence、lastSequence、origin 或 revision envelope；元数据由条数上限间接约束。
  此口径与旧格式一致，迁移不会使旧合法集合超限；remove/clear/update/更小的 replace 仍可执行，新增内容仍受上限约束。
  超限在分配/发布 revision、Round 或 Whistle effect 之前明确拒绝，不截断、不拆批。
- `add` 重名为 `RULE_ALREADY_EXISTS`，`update/remove/show` 缺失为 `RULE_NOT_FOUND`；no-op 只表示
  canonical 内容未变，仍须按 §5 检查准入并收敛既有 pending。读命令不自动恢复。

### 4.2 优先级、写入序号与幂等

- `rules add --priority <0-999>`：省略为 500；`rules update` 省略时保留原优先级，显式指定则修改；
  两者都支持 `--record`。参数只接受十进制非负整数，显式空值、非整数与越界是 usage / exit 2。
- 生效排序统一比较「层偏移 + priority」降序、同优先级 `sequence` 升序。自有项 `layer` 输出为
  `session`（偏移 3000）或 `record`（偏移 0，独立列表）；Record 整体仍在 Session 列表之前。
  具名 `profile` / `project-default` / `global-default` 层偏移为 2000 / 1000 / 0；
  注入项另带 `profile:"<level>/<name>"`，见 [profile.md §6](profile.md#6-session-new-注入排序与快照)。
- `priority` 和 `sequence` 是每条规则的持久内容；`sequence` 从 1 开始分配，RuleSet 另存
  `lastSequence` 高水位。canonical 数组仍按名字排序以稳定编码，不能把数组位置当作生效顺序。
  list 按生效顺序输出；show/list 的 priority 是相对值，不是 3000 偏移后的数字。
- add 分配 `lastSequence + 1`；update 保留序号、不支持改名；remove 删除规则但保留高水位。
  删除再 add 同名按新写入处理，与同优先级的其他规则相比排在后面。clear 保留高水位。
- replace 按输入 key 顺序、默认优先级 500 建立目标结果。比较规则集合、每条规则正文、priority 和
  生效顺序：完全相同就 `changed:false`，不分配序号；任一不同才从**当前高水位后**给可替换项
  重新编号（Session 注入项保留；Record/profile 则整份替换，不归零）。这是本工作包用户对「从头重排」的确认：重排顺序而非回收序号。
- merge 已有规则只覆盖正文、保留 priority/sequence；新规则按输入 key 顺序在高水位后追加，priority 500。
  重复 key（含转义后重复）仍严格拒绝。整批操作失败不发布局部结果。
- reset 恢复 Round 起始 revision 的规则、priority 与原 sequence，但保留当前 `lastSequence`，以免
  后续 add 回收本轮已经用过的序号。不回滚 Values，不改写起始 revision。
- 内容比较包含 priority/sequence/高水位，纯优先级或顺序变化也新增 revision；Rules mutation 不带
  规则 item，字段形状不变，dataVersion 保持 1。`changes.updated` 对 apply/update 计入同名规则的
  正文、priority 或 sequence 变化；reset 仍沿用「恢复的规则条数」。rebuild 不改变 canonical。
- 注入规则允许 update/remove，update/merge 保留层、来源、写入序号；Session clear/replace 只处理自有规则，
  完整保留注入项，两者不清 Values。Session 新自有名字不能以 global./project. 开头；merge 只有命中
  既有注入项才允许其保留名字，Record 不受限，历史数据照常读取。注入 Value update 保留来源、remove 删除；reset 仍仅 --record。
- `profile save` 按来源排除注入 Rule/Value，不因编辑自动变为可导出的自有项；不按名字前缀过滤。
- managed encoded form 的大小上限预检、锁、pending reconcile、read-back 和 no-op 的准入检查不变。
  旧格式的只读迁移见 [配置存储 §3.2](config-state.md#32-rule-revision-格式与旧数据迁移)。

## 5. 在线物化、离线修改与 drift

在线 Rules/Values mutation（含 reset）与 rebuild 在 canonical 提交和 Whistle effect 前复用 `Runtime.EnsureHealthy`：核对 PID/birth、nonce、storage 与能力基线。身份或全局规则禁用时拒绝，不改 revision、不写 Whistle。能力漂移沿用 `SESSION_RUNNING_UNHEALTHY`（`reasonCode: WHISTLE_CAPABILITY_DRIFT`，全局禁用带 `driftCodes: [RULES_DISABLED]`）；物化器的列表优先级能力失败仍为 `WHISTLE_CAPABILITY_UNAVAILABLE`。离线 Session、idle Record 与 profile 编辑不探测运行实例。

| Session 状态 | Session scope 修改 | idle Record 修改 |
| --- | --- | --- |
| running | 先收敛 pending 并校验 drift → 发布 revision → 写 managed list + read-back | 只写本地 canonical（不访问 Whistle） |
| stopped | 只推进 desired（离线修改，`session start` 收敛） | 只写本地 canonical |

- 每个 mutation 都先校验候选内容（name/value 文法、domain limits、渲染后的 managed 正文与 Whistle
  2.10.9 的 3 MiB encoded form 上限），再做任何 Whistle effect。超限返回 `RULE_LIMIT_EXCEEDED` /
  `VALUE_LIMIT_EXCEEDED`（`limit: managedListEncodedRequestBytes`）。
- 内容未变化时返回 `changed:false`，不创建 revision、不写 Whistle，但**仍执行**目标解析、Record
  存在性、lifecycle/Round 权限与 drift 检查；`add` 的重名、`update/remove/show` 的缺失仍照常报错。
- 已知 pending（`desired != materialized`）在 mutation 前按 canonical desired 幂等覆盖并 read-back，
  推进 materialized；这是上一次 effect 未确认时唯一的恢复路径。
- 没有 pending 而 managed list 正文/selected 位/list 顺序与 `render(desired)` 不一致时，返回
  `MANAGED_RULES_DIRTY`（带 `rules rebuild` hint）并且**不写** Whistle；唯一覆盖入口是显式 rebuild。
- no-op 仍会完成上次崩溃留下的 Value 快照退休义务（`valueCleanupPending`），不推进 revision；重发的是
  reconcile 之后重新读取的 HEAD，不会把刚推进的 materialized 写回旧值。
- `rules rebuild` 只允许 running、`creationCommit == nil`、且没有 active Round；全部 artifact 正确时
  只验证（`changed:false`），存在 drift 时只重写 drift 项，不改变 canonical revision，也不触碰
  Whistle Default、未知 named list 或全局 Values。

`rules reset --record` 的 no-op 仍先收敛 pending 并检查 drift；物化失败后重试同一 desired，不新增 revision。外部改写返回 `MANAGED_RULES_DIRTY`，不覆盖漂移。

## 6. Round 期间的拦截与物化

- open Round 期间修改 **Session** 作用域的 Rules/Values → `SESSION_RULES_LOCKED`；
- open Round 期间 `rules rebuild` → `SESSION_BUSY`；
- 目标 Record 就是本轮 Record 且 phase 为 `active` → 允许修改，并按 ADR 0017 R24 立即写 Record
  active list 并 read-back；`registering/completing/aborting` → `SESSION_BUSY`
  （`ROUND_NOT_MUTABLE`）；
- 其他 idle Record → 照旧只写本地 canonical，不访问 Whistle；
- `RULES_CANONICAL_STATE_INVALID`（`reasonCode: ACTIVE_ROUND_MISMATCH`）用于“Record HEAD 的
  activeRound 与 Session 指针指向不同一轮”；唯一例外是 Session 已取得 `completing`/`aborting`
  fence 而 Record HEAD 已恢复 idle（撤销动作已完成）。

判断集中在 `internal/config/definition` 的 `admitRulesScope` 与 `recordHasOpenRound`；`rules reset
--record` 的准入与物化见 [round-lifecycle.md](round-lifecycle.md) §7。

## 7. Values 输入与规范化

- `add/update` 要求位置参数 `<value>` 与 `--file <path>` **恰好二选一**：两者都缺或都给返回
  `CLI_ARGUMENT_INVALID`（`argument: "value|file"`），且发生在取锁与任何 effect 之前。显式空串
  `values add name ""` 是合法空 Value，不是“没提供”。
- `--file` 只接受普通文件（符号链接/目录/FIFO 拒绝，`CLI_ARGUMENT_INVALID` + `argument: "file"`）；
  超过单 Value 上限（512 KiB）返回 `VALUE_LIMIT_EXCEEDED`（`limit: valueBytes`）。canonical item 不保存
  源路径，也不按扩展名解释 JSON。
- 正文是 opaque 严格 UTF-8 文本：CRLF/lone CR 折成 LF，NUL 返回 `VALUE_INPUT_INVALID`，开头 BOM 属于
  正文，不做 trim 或 Unicode normalization。
- 内容相同的 update 返回 `changed:false` 且保留 `updatedAt`。
- `values remove` 允许作用于 running Session；w2x 不解析 Rule 依赖，删除后仍引用该 physical reference
  的 Rule 按 Whistle 原生 missing-value 语义运行，不生成 tombstone 或 warning。
- logical name 复用 Rule name 文法，并额外拒绝保留名 `w2x.identity`（`VALUE_NAME_INVALID`）。

## 8. Record 定义

- `record create`：需要 resolved Session（running 或 stopped）；在 Session 锁内独占创建子树，初始
  RuleSet revision 与 ValueSet 快照都是 0。重复 name 返回 `RECORD_NAME_IN_USE`（不伪造幂等成功）；
  达到每 Session 256 个上限时在创建目录之前返回 `RECORD_LIMIT_EXCEEDED`。
- `record remove`：只允许 idle Record（active Record 返回 `RECORD_ACTIVE`，`--force` 也不绕过）；有
  Round 历史时必须显式 `--force`（`RECORD_HAS_ROUNDS`）。删除以整棵子树原子 rename 到同父目录
  `.remove-<token>`（quarantine）为 commit point，之后有界递归删除；name 立即可复用，不保留 tombstone。
  quarantine 清理未完成只降级为 `RECORD_QUARANTINE_CLEANUP_FAILED` warning，删除本身仍算成功。
  不扫描也不删除 Whistle cache 或任何流量副本。
- `record list/status`：只读、不探测 Whistle。每条 item 的 `record.json` 与 Rule HEAD 在一次稳定窗口内
  读取：读取前后对 Record 目录做非符号链接 `lstat` 并比较 `dev/ino`，变化或无法证明稳定时返回
  `RECORD_CHANGED`（可重试），不返回半新半旧的 item。
- `record status` 输出真实 Round 投影：`activeRound` 来自 Session 指针 + 该轮账本，`lastRound` 来自
  `lastRoundId`（缺失时取序号最大的终态账本）。定义里有历史但账本读不到时 fail closed，返回
  `ROUND_STATE_INVALID`（`reasonCode: ROUND_LEDGER_UNAVAILABLE`），不把 `lastRound` 伪装成 null。

## 9. 错误与警告

本包新增或直接映射的稳定 code：

| code | category | 场景 |
| --- | --- | --- |
| `SESSION_BUSY` | operational | lifecycle 过渡态 / active Round claim / 未接入的 active Record 物化 |
| `SESSION_CREATION_COMMIT_PENDING` | operational | `session new` 收尾未完成 |
| `SESSION_NEW_RECOVERY_REQUIRED` | operational | origin=new 的 needs-recovery |
| `SESSION_KILL_IN_PROGRESS` / `SESSION_CREATION_IN_PROGRESS` | operational | kill/创建进行中 |
| `SESSION_RULES_LOCKED` | operational | active Round 期间修改 Session 作用域 |
| `SESSION_NOT_RUNNING` | operational | stopped Session 使用 `rules rebuild` |
| `RECORD_NOT_FOUND` / `RECORD_NAME_IN_USE` / `RECORD_CHANGED` | operational | Record 缺失 / 重名 / 读取期间被替换 |
| `RECORD_ACTIVE` / `RECORD_HAS_ROUNDS` / `RECORD_LIMIT_EXCEEDED` | operational | 删除与容量准入 |
| `ROUND_STATE_INVALID` | operational | 本版本读不到 Round 账本 |
| `MANAGED_RULES_DIRTY` | operational | running mutation 发现外部改写（带 `rules rebuild` hint） |
| `RULE_EFFECT_UNKNOWN` | operational | Whistle 写入/read-back 失败（保留 pending） |
| `RULE_*` / `VALUE_*` / `CLI_ARGUMENT_INVALID` | usage/operational | 文法、上限、输入源与内容校验 |
| `RULES_CANONICAL_STATE_INVALID` | operational | canonical HEAD/revision 不可信 |

warning：`RULES_RECOVERY_REQUIRED`（只读命令发现未完全物化）、`RECORD_QUARANTINE_CLEANUP_FAILED`、
`SESSION_LOCK_RELEASE_FAILED`、`SESSION_ATTACHMENT_RECOVERED`。

## 10. 输出与准入约束

| 项目 | 行为 |
| --- | --- |
| Collector 准入 | w2x 没有 Collector，不提供相应健康探测或 warning |
| active Round Record 物化 | 立即写 Record active list 并返回 `roundId`（R24） |
| `rules reset` | 恢复 Rules，不回滚 Values |
| `record start/stop/abort/rounds` | dataVersion 2，无 cursor/captures/completeness |
| `record status` 的 Round 视图 | 真实 `RecordView`/`RoundView`，无 `saturated`/`storeRevision`/`completeness` |
| 单 item 上限口径 | JSON/NDJSON 按 canonical JSON、text 按渲染文本计量 |
| JSON 聚合上限 | 4 MiB，与 `session list` 一致 |
| NDJSON rerun hint | `cli.Handler.RerunArgv` 结构化携带本次作用域 flag |
| Record name 冲突 code | store 返回 `RECORD_NAME_IN_USE` |
| `--force` 与 active Record | 返回 `RECORD_ACTIVE`，不能绕过活跃守卫 |
| 相对值引用展开 | 由 `internal/config/managed` 统一实现 |

## 11. 验证

- 优先级专项单测：`internal/config/{rules,managed,store,definition}` 与 `internal/commands/rules` 的
  `priority_test.go`、`store/checkpoint2_compat_test.go`。覆盖 0/500/999、非法 priority、同优先级写入顺序、
  update 保留序号、删除重加/clear/reset/replace 高水位、JSON key 顺序/重复 key、merge 元数据保留、
  纯排序 revision、no-op、旧 Session/Record 正文兼容及 effect-unknown 的 pending 恢复。

- `go test ./internal/config/definition/ ./internal/commands/rules/ ./internal/commands/values/ ./internal/commands/record/`：
  覆盖 apply replace/merge/empty、CRUD 前置条件、no-op、
  domain limits、managed form 上限、running/stopped/idle Record 的物化差异、drift 与 rebuild 准入、
  active Round 拦截、lifecycle 准入矩阵、文本/JSON/NDJSON 输出、item 与聚合上限、hint argv。
- `go test ./internal/config/store/`：Record snapshot 的 `dev/ino` 复核（`RECORD_CHANGED`）、枚举排序与
  quarantine 忽略、Record Rules/Values 内容幂等、删除的 commit/清理两段。
- `go test ./internal/config/materialize/`：`ReconcileRunningMutation` 的 pending 覆盖、drift 只报告、
  Record list 必须 idle；`MaterializeSessionDesired` 的 read-back 失败保留 pending。
- `go test ./internal/app/configdeps/`：生产装配（真实构造函数）走到 `Targets.Resolve`、state 仓库、
  `Files`、`W2X_SESSION` 解析，以及 `Runtime` 的 `EnsureHealthy`/`ProvenGone`（lifecycle 用例及其
  provision 依赖确实被构造出来）。
- `go test -tags integration -run TestIntegrationRulesValuesLifecycle ./internal/commands/rules/`：真实
  Whistle 2.10.9 上的 new → add/update/apply/apply --merge/remove 每步 curl 验证 → 同内容 apply
  `changed:false` → values 两种输入 + `{name}` 引用 → stop 离线 update → start 生效 → 篡改后
  `MANAGED_RULES_DIRTY` → `rules rebuild` 修复；另验证优先级/同优先级写入顺序、只改 key 顺序的 replace、
  删除重加、Record 独立排序与整体高于 Session、merge 保留优先级及 reset。真实代理部分须在宿主机隔离环境
  跑；沙箱禁止 `/bin/ps` 时整例 skip，`go vet -tags integration ./...` 只证明编译与静态检查。
### 11.1 关键验证边界

- active Round 动态修改与 reset：验证立即物化，不引入流量容量账本。
- Round staging→rename 与终态不可改写：见 `internal/config/store/round_test.go`。
- `RECORD_CHANGED`：store 层用 `dev/ino` 复核，见
  `TestRecordSnapshotRequiresStableDirectoryIdentity` 与 `TestRecordReadsRejectSymlinkedRecordsDirectory`。
- 256 Record 上限由用例层 `definition.Limits` 注入，store 只负责路径合法性。
- 多余位置参数统一报 `CLI_ARGUMENT_INVALID`，例如 `rules clear extra`。
- text 按渲染文本计量；`TestItemLimitMeasuresCanonicalJSON` 固定 JSON 转义口径。
- lifecycle leaf 使用 Round 账本投影，无 cursor/captures；见 `internal/commands/record/record_test.go`
  与 [round-lifecycle.md](round-lifecycle.md) §11。
