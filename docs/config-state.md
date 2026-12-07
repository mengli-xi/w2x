# Rules/Values 配置存储与物化（检查点 2 / WP3）

- 状态：已实现（store 与 materializer 已接进 `session new/start/kill`、`rules/values/record`
  定义命令与 Round 生命周期）
- 代码：`internal/config/store`（canonical 持久化）、`internal/config/materialize`（managed list 物化）
- 相关契约：[ADR 0021 R47](adr/0021-profile-priority-exact-filter.md)（规则顺序与迁移）、
  [ADR 0017](adr/0017-checkpoint2-rules-record.md)、
  [总设计 §3.2/§6](DESIGN.md)、[配置定义命令](rules-values-record.md)、
  [managed list 契约](contracts/whistle-2.10.9-rules.md)、[`session new`](session-new.md)、
  [`session stop/start`](session-stop-start.md)、[`session kill`](session-kill.md)

## 1. 职责边界

```text
CLI/定义命令
  ↓ 只写 canonical 权威源
internal/config/store         rules/head.json、rules/revisions/<n>.json、values/snapshots/<n>.json
  ↓ desired {rulesRevision, valuesRevision}
internal/config/materialize   渲染 managed 正文 → control.WriteManagedList → read-back → materialized
  ↓
Whistle w2x-session-managed / w2x-record-active-managed
```

- store 不访问 Whistle、不判断 drift、不推进 Round；materializer 不创建 revision、不决定 lifecycle。
- 握手（`internal/whistle/proc`）只做 capability 检查，**不写任何 list**：检查点 1 的
  `EnsureManagedList` 会把 Session 列表写回只含 HTTPS 基线的正文，导致 `session start` 清掉已物化的
  Session 规则。

## 2. 持久化布局

```text
go-v1/sessions/<uuid>/
├── session.json                     # 既有 Session 状态（不属于本包）
├── rules/
│   ├── head.json                    # 唯一可变 pointer（schemaVersion 2）
│   ├── creation.json                # 有 profile 选择的完整不可变创建快照
│   └── revisions/<n>.json           # 不可变 Rule revision（create-if-absent）
├── values/
│   └── snapshots/<n>.json           # 不可变 Value 快照（只保留 desired + last materialized）
└── records/<record-name>/
    ├── record.json                  # 定义与计数器（不含 current rule revision）
    ├── rules/{head.json,revisions/}
    └── values/snapshots/
```

所有动态段（UUID、Record name、十进制 revision）先做文法校验再拼路径；每层 owned 目录必须是真实目录，
reader 拒绝符号链接、宽权限与超限文件。

## 3. HEAD 与不可变内容

```jsonc
// Session Rule HEAD
{ "schemaVersion": 2, "desired": { "rulesRevision": 3, "valuesRevision": 1 },
  "materialized": { "rulesRevision": 2, "valuesRevision": 1 },
  "recordCleanupPending": true,          // 可选
  "valueCleanupPending": [2] }           // 可选，1–2 项

// Record Rule HEAD
{ "schemaVersion": 2, "desired": { "rulesRevision": 4, "valuesRevision": 2 },
  "activeRound": { "roundId": "<uuid>", "materialized": null } }   // idle 时为 null
```

不变量：

- `desired` 是本地 commit point，必须在第一次 Whistle effect 之前 durable（`session new` 在 spawn
  之前发布 revision 0、Value 快照 0（可含 profile 注入内容）与 HEAD）。
- `desired == materialized` 是唯一“没有 pending”的状态；两者不等表示已知 offline pending 或 crash
  留下的待收敛状态。
- 不可变 revision/snapshot 使用 create-if-absent：已存在时即使内容相同也拒绝覆盖。发布 HEAD 前崩溃
  只留下**精确编号**的 orphan，后续 mutation 按该编号重读确认内容一致后继续，不扫描目录。
- 内容幂等：`AppendSessionRules` / `AppendSessionValues` 在 canonical 内容未变化时返回
  `changed:false`，不新增 revision、不写 HEAD。stopped Session 的连续离线编辑因此只推进 desired，
  由下一次 normal start 一次收敛。
- 所有 HEAD 写入都要求调用方持有该 Session 的 mutation 锁：`store` 校验 handle 资源等于
  `session-<uuid>`，并在 atomic rename 之前复核一次（`storage.AtomicWritePrivateFileGuarded`）。
- 损坏或悬空引用 fail closed（`RULES_CANONICAL_STATE_INVALID`）；只有“引用的 Value 快照刚被合法退休”
  会在 HEAD 字节变化时重读（最多 3 次），持续变化返回 `RULES_SNAPSHOT_UNSTABLE`。
- HEAD 继续写 `schemaVersion: 2`；Rule revision 写版本 4（兼容旧无版本及 v3），Value snapshot 写版本 3（兼容 v2），见 §3.2/§8。
  检查点 1 的 Session 没有 Rule HEAD（按 `{0,0}` 虚拟组合处理），没有需要迁移的 v1 HEAD 文件。

### 3.1 Value 快照退休

- 每个 scope 只保留 desired 与 last materialized 引用的快照（两者相同则一份）。
- 每次 HEAD 发布统一计算解除引用的旧编号：先把新指针与 `valueCleanupPending` 一起落盘，再逐项按编号
  删除，最后写回不带标记的 HEAD。删除失败保留精确义务，下一次 mutation/reconcile 先重试，不累积。
- 只删能证明不再被引用的编号：列表严格升序、1–2 项、每项 `< desired.valuesRevision` 且
  `!= materialized.valuesRevision`；不扫描目录、不推断历史。

### 3.2 Rule revision 格式与旧数据迁移

```json
{"schemaVersion":4,"lastSequence":2,"revision":1,"rules":[{"name":"a","value":"* statusCode://418","priority":500,"sequence":2},{"name":"z","value":"* statusCode://503","priority":500,"sequence":1}],"operation":"apply","operationId":"11111111-1111-4111-8111-111111111111","createdAt":"2026-01-01T00:00:00.000Z","applyMode":"replace"}
```

- `rules` canonical 数组按 Name 升序保存，`priority`（0–999）与 `sequence`（正整数、同 Set 唯一）
  决定生效顺序。`lastSequence` 是高水位，必须不小于任何现存 sequence，包括空集也持久保存。
- 所有分配都从当前高水位递增，remove/clear 不回收；reset 恢复起始规则元数据但保留当前高水位；
  replace 目标生效结果变化时按 JSON key 顺序给可替换项重新分配，Session 注入项不动；完全相同时仍 no-op。详细语义见
  [规则定义 §4.2](rules-values-record.md#42-优先级写入序号与幂等)。
- 旧已交付 Rule revision **没有 schemaVersion、priority、sequence、lastSequence**。严格 reader
  接受此完整旧形状，在内存赋 priority 500、按原名字顺序赋 sequence 1..N、高水位 N；Session 与
  Record 使用同一个 reader。渲染字节及实际生效顺序与升级前一致，不制造 drift。
- 不改写不可变旧 revision、不因只读升级推进 HEAD；下一次有内容变化的 Rules mutation 写新版 revision。
  no-op 不额外落盘，也不会把仍被 materialized 引用的旧正文变成新顺序。
- 新版必须同时提供版本 4、高水位及每条 priority/sequence；缺字段、null、越界、重复序号、低于
  现存序号的高水位、未知字段/版本或新旧字段混杂均返回 `RULES_CANONICAL_STATE_INVALID`。
- 内容幂等与 orphan 比较包含全部规则元数据及高水位，不能只比 name/value；只改生效顺序必须识别为
  内容变化。现有规则域没有单独的 RuleSet digest，后续对 canonical JSON 求 digest 时同样包含这些字段。
- 冻结旧 wire fixture：`internal/config/store/testdata/checkpoint2-rule-revision.json`，兼容测试分别
  走 Session/Record HEAD 读取、完整旧正文比较、后续写入新版本和旧文件不可变性检查。

## 4. 物化与 drift

在线 Rules/Values mutation（含 reset）与 rebuild 在 canonical 提交和 Whistle effect 前复用 `Runtime.EnsureHealthy`：核对 PID/birth、nonce、storage 与能力基线。身份或全局规则禁用时拒绝，不改 revision、不写 Whistle。能力漂移沿用 `SESSION_RUNNING_UNHEALTHY`（`reasonCode: WHISTLE_CAPABILITY_DRIFT`，全局禁用带 `driftCodes: [RULES_DISABLED]`）；物化器的列表优先级能力失败仍为 `WHISTLE_CAPABILITY_UNAVAILABLE`。离线 Session、idle Record 与 profile 编辑不探测运行实例。

- Session 正文 = HTTPS intercept 基线（`* enable://intercept`）+ canonical RuleSet/ValueSet 渲染；
  Record active 正文不含基线。渲染是 `(rules, values, scope)` 的纯函数，read-back 必须逐字节相等。
- `session new`（bootstrap）：读 desired → 必要时写 Session list → 确保 Record list 为空且未选中 →
  推进 `materialized = desired`。
- `session start`（normal）：先处理 `recordCleanupPending`（清空并 unselect Record list，read-back
  通过后删除标记），再按正文分支收敛：
  1. `actual == render(旧 materialized)`：写入并 read-back latest desired，推进 materialized；
  2. `actual == render(desired)`：只推进 materialized，不重复写 Whistle；
  3. 其他正文 / 缺失 list / selection 或顺序不符 → `SESSION_ENV_ARTIFACT_DRIFT`（回滚 candidate，
     保持 stopped）。
- 旧 Session（无 HEAD）的 normal start 只校验 Session list 正文恰好等于基线；不写 HEAD，第一次配置
  修改才创建 revision/HEAD（`--rebuild-rules` 属于显式修改，会先发布 HEAD）。
- `session start --rebuild-rules`：校验全部 expected artifact，全部正确时不重写（只推进 pending 组合
  或清理义务），存在 drift 时只重写 drift 项；下一条 effect 是 pending 发布 → 写 Whistle → read-back
  → materialized。
- `backRulesFirst` 打开时 Whistle 反转 list 优先级，w2x 无法表达“Record 局部高于 Session 基线”：
  ADR 0017 R21 要求视为 capability drift，握手与 materializer 都直接返回
  `WHISTLE_CAPABILITY_UNAVAILABLE`（`reasonCode: BACK_RULES_FIRST_ENABLED`），不透配反转顺序。
  顺序判定只在 Record list 真正参与解析（存在、selected、非空）时要求它排在 Session 之前。
- Whistle 写入/读回失败返回 `RULE_EFFECT_UNKNOWN`（`recoveryRequired: true`）：HEAD 保留 pending，
  下一次 mutation 或 start 继续收敛同一 desired 组合。

### 4.1 确定性正文与作用域引用

- managed render 是 `(RuleSet, ValueSet, scope)` 的纯函数。Rule blocks 在前、Value blocks 在后，
  Rule 按层 + priority 降序、同优先级 sequence 升序，Value 仍按 name ASCII 升序；
  block 间一个空行，集合末尾一个 LF。Rule value 本身的末尾
  LF 仍属用户内容，end marker 前另加结构性 LF，不能 trim 或合并空白。
- Rule marker 为 `# @w2x:rule name=<name>` / `# @w2x:end name=<name>`；Value marker 为
  `# @w2x:value name=<name>` / `# @w2x:end-value name=<name>`。内嵌 key 使用 scope-qualified
  physical name，fence 长度为正文最长连续反引号数量加一且至少为 3，避免正文突破边界。
- 相对引用只在渲染时展开，canonical 与 list/show 保留原文。逐行保留 `#` 注释尾部，注释前按空白
  定位 token（原空白逐字节保留）。整块 `{name}` shorthand，或首个 `://` 后以 `{` 开头的 value-key
  位置，才取到 token 最后一个 `}` 之间的候选；候选还须通过 Value name 文法才展开。尾部字节保留。
- 已限定引用、绝对路径、内联 JSON、空/不配对/嵌套花括号和正则量词不按裸名改写。展开不查询
  ValueSet；缺失引用仍按 Whistle 原生 missing-value 语义处理，不让增删 Value 隐式改写另一条 Rule。
  判据按 token 而非完整 DSL 解析；`http://{response.json}/x` 这类永远不能匹配正常 host 的 token
  仍可能展开，不借此改变现有渲染/测试语义。
- 不反向导入或宽松解析 managed body。marker、空白、最终 LF、规则顺序或正文的任意差异都属于
  exact drift；read-back 同时核对 selected 与适用的 list 优先级，不能只凭写入 ack 宣告物化成功。

## 5. 与 kill / create 回滚的接线

终态事务按“账本 → Record 计数器 → Session 指针”发布。账本已终态而指针未清时，stop/abort/kill 都须按账本事实重走 `PublishRoundTerminal`，确认计数器后才清指针；终态不可改写，计数不能漏记或重复。

- `session kill` 在 killing commit 之后、进程批次之前调用 `PublishRoundTerminal` 把被 fence 的 Round
  收敛为完整 v2 终态（`aborted`/`session-kill`/`discarded-with-session`）；durable `completing` 则在
  commit 之前按 normal terminal（`stopped`/`stop`/`discarded-with-session`）收敛。终态写入失败返回
  `SESSION_KILL_INCOMPLETE`（`reasonCode: ROUND_TERMINAL_FAILED`），不发送 signal、不删除资源。
- `session kill` 新增 `config` 删除批次（在 `operations` 之后、`state` 之前）：只删
  `sessions/<uuid>/{rules,values,records}` 三个固定 basename 的真实目录，按 basename、containment、
  非符号链接与有界递归校验；未知内容留在原地，state 批次随后 fail closed 并报
  `SESSION_KILL_INCOMPLETE`。回执与公开 DTO 增加 `resources.config`（R22 就地修订 v2）。
- `session new` 的 clean rollback 先删除本次写入的配置子树再删除 creating state：否则
  `sessions/<uuid>` 因非空而无法删除，name 预留会永久泄漏。
- `session start` 的物化失败走既有 candidate 回滚路径（保留 Whistle storage），返回原始 code（例如
  `SESSION_ENV_ARTIFACT_DRIFT`）并带 `resultingLifecycle: stopped`。

## 6. 错误码

| code | 场景 |
| --- | --- |
| `RULES_CANONICAL_STATE_INVALID` | HEAD/revision/快照 schema 或交叉引用不可信，或 canonical 状态缺失 |
| `RULES_STATE_IO_FAILED` | 配置文件的文件系统操作失败（details 带 `operation`/`reasonCode`） |
| `RULES_SNAPSHOT_UNSTABLE` | 读取期间 HEAD 持续变化，无法取得一致组合 |
| `SESSION_ENV_ARTIFACT_DRIFT` | normal start 发现 w2x-owned managed list 与 canonical 期望不符 |
| `RULE_EFFECT_UNKNOWN` | Whistle 写入或 read-back 无法证明效果（保留 pending） |
| `ROUND_STATE_INVALID` | Round 账本缺失/不一致、phase 不可 stop、起始 revision 漂移 |
| `WHISTLE_CAPABILITY_UNAVAILABLE` | `backRulesFirst` 打开（或 multiple-choice 被关闭） |
| `SESSION_REBUILD_RULES_REQUIRES_STOPPED` | running Session 使用 `session start --rebuild-rules` |
| `SESSION_LOCK_LOST` | HEAD 发布前后无法证明持有 Session lock |

## 7. 本包的边界

- 本包不实现用户命令：`rules/values/record` 定义命令见 [rules-values-record.md](rules-values-record.md)；
  Round 生命周期见 [round-lifecycle.md](round-lifecycle.md)。`internal/config/store` 提供完整 Round 账本
  入口（`CreateRound`/`PublishRoundActive`/`PublishRoundTerminal`/`ReadRound`/`ListRounds`/
  `CleanupPreCommitRounds`/`ReserveRecordRoundSequence`），终态与 `record.json` 计数器在同一入口推进；
  `session kill` 也走 `PublishRoundTerminal`，因此 kill 写出的终态能被 `record rounds/status` 读出。
- 检查点 2 原存储包不改变领域语义；ADR 0021 的规则优先级与渲染变更见 §3.2/§4.1。原存储包新增
  `storage.AtomicWritePrivateFileGuarded`、`store.SessionConfigDirectoryNames()` 与检查点 2 的
  `store.PublishRoundTerminal` 三个导出入口（`storage.IsRecordName` 是 WP5 为 Session state 复用同一份
  Record name 文法而新增的单点判据）。
- 验证：`go test ./internal/config/store/ ./internal/config/materialize/`（crash 点重试、内容幂等、
  orphan 收敛、快照退休、drift 三分支、rebuild 只重写 drift 项、旧 Session）；真实 Whistle 用例见
  `internal/commands/session/integration_test.go` 的 `TestIntegrationSessionRulesMaterialization`
  （沙箱禁止 `/bin/ps` 时跳过）。

## 8. Session 外的 Profile（ADR 0021 R46）

Profile 不进入 Session HEAD/revision：全局文件在 `<HOME>/.w2x/profiles/<name>.json`，项目文件从 cwd
realpath 向上找到最近 `.w2x/profiles/`（跳过 HOME 本身）。格式 `schemaVersion:1`，Rule 数组顺序即
写入顺序、priority 省略为 500；Values 是对象，不保存 domain sequence/时间或 Session revision。
严格 UTF-8/JSON、重复 key/未知字段/版本/不安全文件拒绝。完整文件读写上限 4 MiB（含转义、末尾 LF），
RuleSet/ValueSet 各自 1 MiB 及单条/数量上限沿用。损坏文件不能按空集合覆盖。

文件由 `internal/profile` 原子替换，新目录 0700/文件 0600，项目中已有目录不改权限；
读取允许 git checkout 的 0644 等只读开放模式，只拒绝 group/other 可写。默认 remove 拒绝坏内容；
显式 `profile remove --force` 仅删除当前用户拥有的安全普通文件中的损坏内容，返回 invalid:true、无 digest；按 canonical
文件路径 sha256 派生的 profile 锁位于 go-v1/locks，绝不写到项目。读改写在同一持锁期内完成；
内容不变不写文件。`rules/values --profile` 不触碰 Session store/Whistle/诊断日志。
`profile save` 只在 Session 锁内读取一致的 Session scope，然后释放此锁再保存文件，默认替换、merge
按名字覆盖但保留原位置；按 `origin` 排除注入项（含编辑后仍保留来源的项），不按名字猜来源。

profile digest 为规范文件 JSON（无末尾 LF）的 sha256 小写 hex；省略默认 priority/原始格式不影响摘要。
新增错误 PROFILE_NOT_FOUND/PROFILE_EXISTS/PROFILE_NAME_INVALID/PROFILE_FILE_INVALID/PROFILE_IO_FAILED
及完整失败、输出与锁合同见 [profile.md](profile.md)。

WP3 增加持久来源：Rule revision v4、Value snapshot v3 的条目可带
`origin:{level:"global"|"project",name:<profile>,layer:"profile"|"project-default"|"global-default"}`，
省略表示自有项。来源参与内容幂等与 orphan 比较，update/merge 保留来源；Session replace 保留注入项，仅输入的替换项产生自有内容。
旧 Rule v3 与 Value v2 严格禁止夹带 origin，在内存升级为空来源；旧无版本 Rule 仍沿 WP1 名字顺序迁移。
不改写旧不可变文件、不推进 HEAD；下一次实际写入采用新版。init revision 0 允许非空的注入规则，
不允许 Session 自有规则冒充初始化内容。

Session state 写为 v4（兼容 v1/v2 与开发 v3）：Meta 可选 profiles 是
`[{level,name,layer,path,digest}]`，creating operation 另有 profiles 选择及 profileSnapshot:{digest} 引用。
新有注入创建在 name 锁下、初始 state 发布前先把完整恢复内容写入
`sessions/<uuid>/rules/creation.json`：schemaVersion 1、0600 文件、0700 目录、4 MiB 上限，
严格解码、来源及各 profile digest 验证。temp/fsync/guarded rename/读回及父目录 fsync 完成后才发布 state。
快照写失败不发布 creating、不启动 Whistle；后续 state 失败保留 reserved-only 现场，retry 重用快照。

初始 canonical revision/snapshot 0 从此完整快照建立，在 spawn 前 durable。retry 仅比较原 CLI 输入，
不再读取/比对源 profile；修改、删除、损坏均不影响恢复。已交付无 profiles 的 creating 仍按原逻辑恢复空
注入；带 profiles 但缺少可信快照的开发/损坏状态报 SESSION_NEEDS_RECOVERY，保留现场、不回读源文件。

该文件是不可变创建恢复输入，不是新的可变配置 authority：后续 rules/values 编辑仅改变 canonical/HEAD，
不改它；running 后 restart 只读 canonical。文件随 rules 子树保留，clean rollback 与显式 kill 的 config
批次一并删除，needs-recovery 不清理；没有额外删除范围。state 的 256 KiB 上限不变。
旧 v1/v2 state 及旧 Rules/Values 格式在内存升级、不就地重写；新增旧 creating 夹具
`internal/session/create/testdata/creating-from-wp2.json`，验证存在新/坏 default 时也不读文件、仍可恢复。
原 checkpoint1/2、WP1 Rule、WP2 Value、Session 兼容夹具继续保留。
