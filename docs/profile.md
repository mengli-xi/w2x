# Profile 文件、查找、编辑与注入（ADR 0021 R46 / WP2–WP3）

- 状态：已实现文件编辑、Session 自有内容导出、session new 快照注入与 status/list 展示。
- 代码：`internal/profile/discovery`（独立查找）、`internal/profile`（内容/文件/编辑）、
  `internal/commands/profile`、`internal/commands/profileedit`（参数与输出适配）。
- 依据：[ADR 0021](adr/0021-profile-priority-exact-filter.md)、[命令契约](COMMANDS.md)、
  [Rules/Values](rules-values-record.md)、[配置状态](config-state.md)。

## 1. 文件和内容

```json
{"schemaVersion":1,"rules":[{"name":"cdn-pass","value":"img.example.test disable://intercept","priority":500}],"values":{"mock-user":"..."}}
```

- `schemaVersion` 必须为整数 1；`rules` 数组、`values` 对象必填，空集用 `[]` / `{}`，不能用 null。
  Rule 的 `name`、`value` 必填，`priority` 为 0–999 整数，省略时 500，显式 null 拒绝。
- 原始文件严格 UTF-8、严格 JSON；未知字段（含大小写变体）、重复 key（含转义后相同）、
  尾随内容、非法类型、未配对 Unicode surrogate、重复 Rule name 均拒绝。损坏文件 fail closed，
  不按空 profile 继续编辑。
- Rule/Value name、正文规范化、单条/数量/聚合限额复用现有 domain：单 Rule 64 KiB、256 Rules、
  canonical RuleSet 1 MiB；单 Value 512 KiB、64 Values、canonical ValueSet 1 MiB。
  CRLF/CR 折成 LF，Value 允许空正文；Rule 空白正文、两者 NUL 等沿用既有错误。
- **整份 profile 文件读写上限 4 MiB**，常量 `config.ProfileFileBytes` 与其他上限集中定义。
  读取计入原始空白/转义；写入计入实际序列化字节和末尾 LF。即使 domain 容量合法，HTML 等转义
  仍可能使文件超限；写入前拒绝，不能写出自己读不回来的文件。不扩大 domain 限额。
- `rules` 数组位置就是写入顺序，文件不存 sequence、高水位、来源或时间。Value 是名字到正文的对象，
  不存 bytes/digest/updatedAt。domain 适配时使用临时序号/时间，不落盘。
- 写入时预检 `<level>.<profile>.<rule>` 长度不超过 64（例如 `global.default.` 长度 15，
  rule 最长 49）。失败为 usage / `RULE_NAME_INVALID`，details 给出 `prefix`、`maxLength`、层级/名字。
  读取已有文件也执行此检查，失败作为损坏文件报告。
- canonical 字节固定为 `encoding/json.Marshal` 对规范内容的编码：字段顺序 schemaVersion/rules/values，
  Rule 字段 name/value/priority，Values key 升序，保留 Go JSON 转义；SHA-256 小写 hex **不含末尾 LF**。
  文件写一个末尾 LF。读取只按原始文件字节检查 4 MiB，不因另一种合法转义风格膨胀而误判损坏；
  no-op 不强制重编码，真正发布新文件时才检查输出字节上限。省略 priority、JSON key 格式或空白不同但规范内容相同，digest 相同。

## 2. 目录与查找

- 文件编辑 selector 必须写完整 `global/<name>` 或 `project/<name>`；session new 另接受无歧义裸名（见 §6）。名字复用 Record name 文法，
  1–64 个小写 ASCII 字母/数字/`-`、首尾字母或数字、UUID v4 形状保留，不 trim/lowercase。
- 全局：`<HOME>/.w2x/profiles/<name>.json`，**不放进 go-v1**。
- 项目：当前目录 realpath 向上查找，第一个有 `.w2x/profiles/` 目录的祖先即项目目录。
  跳过 HOME 本身，但继续向 HOME 的祖先直到文件系统根；找到目录即固定，不按文件是否存在继续回退。
- 没找到项目目录：普通 show/edit/remove 报 `PROFILE_NOT_FOUND`（path 为 cwd realpath 下的预期路径）；
  create/save 在 cwd realpath 创建 `.w2x/profiles/`。cwd 就是 HOME 时不能在此新建项目目录，usage 拒绝。
- `.w2x`、`profiles` 必须是真实目录，profile 必须为普通文件，只拒绝 group/other 可写（mode & 0022 != 0）；0644/0444 可读，
  不因只读开放权限拒绝 git checkout。符号链接、目录等仍拒绝。
  新目录 0700、新文件 0600；项目中已存在的目录不改权限。
- `profile list` 两级全部，固定 global、project、级内名字升序。目录不存在为空；非 `*.json` 忽略。
  任一 `*.json` 名字/内容/路径不安全时整体失败并带路径，不输出假成功或跳过坏文件。
  逐文件判断独立于列表汇总，后续调整逐项报告只改汇总层。

## 3. 命令与幂等

```text
w2x profile create <level>/<name>
w2x profile remove <level>/<name> [--force]
w2x profile list
w2x profile show <level>/<name>
w2x profile save <level>/<name> [--merge]
```

`create` 显式建立空文件，已存在的安全普通文件返回 `PROFILE_EXISTS`，即使内容损坏也不覆盖；
符号链接、目录、group/other 可写文件报 `PROFILE_FILE_INVALID`。`remove` 不存在报 `PROFILE_NOT_FOUND`，
只删文件、不删空目录。默认 remove 要求可解码内容，损坏时不删，错误 hint 指向 `profile remove <ref> --force`。

`remove --force` 是显式恢复路径，**只绕过普通文件的内容损坏/超限**；路径、类型和写权限检查不变，
且删除必须证明文件由当前用户拥有，删除前复核 inode/owner。非当前用户所有、符号链接、目录或
 group/other 可写文件即使 --force 仍拒绝。强制删除不可解码文件时返回 `invalid:true`，**不输出 digest**，
不能给损坏字节伪造一个 canonical 摘要；正常可解码文件即使带 --force，仍返回正常摘要，不带 invalid。
读取、编辑、save 一律不能用 --force 绕过坏文件。

以下 leaf 增加 `--profile <level>/<name>`，与 `--record` 互斥：

- `rules add/update/remove/clear/apply/list/show`
- `values add/update/remove/list/show`

`rules reset/rebuild` 不注册该 flag。只写名字、显式空值、同时指定 record/profile 均 usage / exit 2。
编辑不隐式创建，缺失报 `PROFILE_NOT_FOUND`。带 `--profile` 时完全不解析 Session：不读 `W2X_SESSION`、
不要求 attachment、不装配 Session 用例、不触碰任何 Session state/诊断日志/Whistle/managed 规则。

规则 CRUD/priority 与 WP1 相同：add 缺省 500，update 缺省保留 priority，显式修改也保留数组位置。
apply replace 按 JSON key 顺序、全部 500；merge 同名覆盖正文但保留 priority/位置，新规则按 key 顺序追加。
Values 的 positional/`--file` 恰好二选一及严格文本语义不变。内容相同返回 `changed:false`，不重写文件，
不因补齐默认 priority 或文件格式化制造修改。只改写入顺序或 priority 属于内容变化。

`profile save` 是唯一解析 Session 的 profile 命令：按 `W2X_SESSION > nearest workspace attachment`，
取得 Session mutation 锁、读取一致的 Session scope Rules/Values（**不含 Record，也不含带注入来源的项**）、按写入序号导出规则，
释放 Session 锁，再取得 profile 锁。默认整份替换；`--merge` 同名规则覆盖正文和 priority、位置保留，
新规则按导出顺序追加；Values 按名字覆盖。目标缺失则创建。同内容仍 no-op。

## 4. 输出

所有 `profile.*` descriptor 从 `dataVersion: 1` 起；其余既有 descriptor 不变（只增加新作用域模式）。
规则/值正文均不脱敏，使用者须自行控制输出去向。

| 命令 | data |
| --- | --- |
| `profile create/remove/save` | `changed,level,name,profile,path,digest`；正常 remove 的摘要为删除前内容；强制删损坏内容时无 digest、另带 invalid:true |
| `profile list` | 可收集 stream，每项 `level,name,profile,path,ruleCount,valueCount,digest` |
| `profile show` | unary，`level,name,profile,path,digest,rules:[{name,value,priority}],values:[{name,value,bytes}]` |

show 的规则按 priority 降序、数组位置升序；Values 按名字升序。list 与其他定义 list 一样默认 JSON，
支持 NDJSON/text，JSON 聚合最多 256 项 / 4 MiB、单项 64 KiB，空列表 `No profiles.`；其余 unary 拒绝 NDJSON。

rules/values 带 `--profile` 的输出：

- 公共 `scope:"profile",profile:"<level>/<name>",path,digest`，**不带 Session revision**。
- Rules mutation 另带现有 operation/changed/ruleCount/changes；list/show item 带 name/value/priority，
  **不带 layer**（具名或 default 的层级由注入时决定）。
- Values mutation/list/show 沿用 name/reference/bytes 与正文展示方式，不带 updatedAt；
  **digest 是整份 profile 摘要，单 Value 摘要另叫 valueDigest**。list 不含正文，show 另带 value。
  reference 是未来注入后的 `{w2x:session:<name>}`，不表示本次已在任何 Session 生效。
- Session/Record 既有 digest/revision/updatedAt 字段含义完全不变，因此不增加 dataVersion。
  聚合超限的 rerun hint 保留 `--profile`。

## 5. 锁、原子写与错误

锁路径为 `<HOME>/.w2x/go-v1/locks/profile-<sha256(canonical绝对文件路径)>.lock`；父目录已 realpath，
目标文件本身不允许符号链接。闸门/artifact 沿用 `internal/storage/lock`，不在项目里写锁。
同文件 create/remove/save/编辑在同一把锁内完成“读、变换、验证、写”。等待与取消沿用通用 10 s 预算；
副作用开始后同步完成文件收尾，不遗弃后台 mutation。发布前复核 lock ownership，temp + fsync + rename +
父目录 fsync，释放失败降级 warning，不把已提交 mutation 伪装成没写。

| code | 类别/退出 | 含义与安全 details |
| --- | --- | --- |
| `PROFILE_NAME_INVALID` | usage / 2 | selector 层级/名字非法；回显 profile selector |
| `PROFILE_NOT_FOUND` | operational / 1 | 目标或目录缺失；level/name/path/reasonCode |
| `PROFILE_EXISTS` | operational / 1 | create 目标已存在；level/name/path/reasonCode |
| `PROFILE_FILE_INVALID` | operational / 1 | 非安全普通文件、group/other 可写、所有权无法证明（删除）、损坏 JSON、未知版本或非法内容；level/name/path/reasonCode，不含正文 |
| `PROFILE_IO_FAILED` | operational / 1 | 目录/读写/删除或非 busy 的锁失败；path/reasonCode，可带 level/name 和锁原因/等待时间 |
| `SESSION_LOCKED` | operational / 1 | profile 文件锁仍忙；可重试，保留通用 reasonCode/waitedMs/resourceKind/operation，另带 level/name/path |
| `PROFILE_SELECTOR_AMBIGUOUS` | usage / 2 | session new 裸名两级同名；profile |
| `SESSION_PROFILE_OPTIONS_CONFLICT` | usage / 2 | profile 重复选择；profile |
| `SESSION_PROFILE_VALUE_CONFLICT` | usage / 2 | 不同 profile 的 Value 重名；name/profiles |
| `RULE_NAME_INVALID` | usage / 2 | 注入前缀超长；prefix/maxLength/level/name；maxLength 是原规则名的可用长度 |
| `RULE_LIMIT_EXCEEDED` | usage / 2 | 整份写入文件超 4 MiB（limit=profileFileBytes）；其余 Rule domain 上限照旧 |
| `VALUE_*` / `RULE_*` | 沿既有分类 | Rule/Value 文法、正文、存在性及 domain 容量错误 |
| `CLI_COMMAND_CANCELLED` | operational / 1 | 锁等待取消，不执行后续 mutation |

`SESSION_LOCKED` 复用 Rules/Record 的通用锁忙语义和历史 code，不表示 profile 需要 Session。
文案为 profile 文件锁被占用、稍后重试，不包装成 `PROFILE_IO_FAILED`，也不再把原因/等待时间改名为
`lockreasonCode`/`lockwaitedMs`。等待闸门超时保留 `reasonCode:QUEUE_GATE_BUSY` 和实际 `waitedMs`；
取消仍为 `CLI_COMMAND_CANCELLED`，其它锁 IO/身份失败仍走原失败分类。锁忙不会执行文件修改。
Locker 成功采集的本进程 birth 身份按实例复用（不缓存 unknown 或其他 PID），不改变 10 s 锁等待预算。

`PROFILE_LOCK_RELEASE_FAILED` warning 带 level/name/path/reasonCode。rename 已生效而目录 fsync 失败时，
`PROFILE_IO_FAILED` 的 reasonCode 为 `DIRECTORY_SYNC_FAILED`：新文件可能已可见，不能声称没有修改；
用户可 show 验证后再决定下一步。

## 6. session new 注入、排序与快照

```text
w2x session new <name> [--profile <selector> ...] [--no-default-profile]
```

- 解析顺序：显式具名 profile（CLI 顺序）、项目 default、全局 default。裸名同时探测两级；都存在时报
  usage / `PROFILE_SELECTOR_AMBIGUOUS`，须写完整 selector；先确定唯一来源再解码正文，
  即使其中一份损坏也不掩盖同名歧义。指定的文件缺失是 `PROFILE_NOT_FOUND`；
  自动 default 缺失则不注入。不安全路径/损坏文件不是缺失，不回退。`--no-default-profile` 仅跳过自动项，
  不禁止显式选择 default。任何重复选择（包括显式与自动 default）是 usage / `SESSION_PROFILE_OPTIONS_CONFLICT`。
- 启动前读取并校验全部选择：严格格式、名字、前缀后 64 字符、聚合 RuleSet/ValueSet domain 上限、
  渲染后 managed encoded form 的 3 MiB 上限。不同 profile 的同名 Value 即使正文相同也按 usage /
  `SESSION_PROFILE_VALUE_CONFLICT` 拒绝，details 给出名字与两个 selector，绝不按后者覆盖。失败不预留名称、不 spawn。
- 注入 Rule 名为 `<level>.<profile>.<rule>`，标签不决定顺序。Rule/Value 均持久保存
  `origin:{level,name,layer}`；自有内容没有 origin。Value 不加前缀，使用 Session physical reference。
- layer 为 `session`（3000–3999）、`profile`（2000–2999，所有显式选择共用）、`project-default`
  （1000–1999）、`global-default`（0–999）。显式 `--profile global/default` 也是 `profile` 层。
  排序键是 `(层偏移 + priority) DESC, sequence ASC`：按解析顺序，逐 profile 的原数组顺序，
  在整个 Session RuleSet 中从 1 连续分配唯一 sequence；不先按 priority 重编号。这样同优先级先 CLI、
  再数组位置，而后续 Session 自有 add 从同一高水位继续，不改变注入顺序。canonical 数组仍按名字保存。
- 初始 revision 0 / Value snapshot 0 含注入快照，HEAD desired `{0,0}`。它们在 spawn 之前发布，
  与 HTTPS baseline 一起渲染、一起 read-back；bootstrap 失败照 session new 原回滚语义处理。
  不新增缓存、同步器或单独的 profile managed list。源文件后续变化不影响已建 Session 或 restart。
- 创建 operation 的 `profiles:{selectors,noDefault,profiles}` 冻结选择及来源摘要；`profileSnapshot:{digest}`
  引用 `sessions/<uuid>/rules/creation.json` 的完整创建快照。快照先安全写入、读回并 fsync，然后才发布
  creating state；正文不进入 256 KiB session.json。文件位置、权限、发布失败及清理见 session-new.md。
- retry **完全不查找或读取源 profile**，只比较 CLI selector（含顺序）、`--no-default-profile`、启动意图
  与显式端口的规范化输入 digest。相同就使用 operation 引用的完整快照，源文件修改、删除、损坏均无影响；
  不同返回 `SESSION_NEW_RETRY_CONFLICT`。文件路径/内容 digest 不再参与这次输入冲突比较，仍保存在快照来源中。
- 先有快照、尚无 state 的 reserved-only 窗口也重放同一快照，不读取源文件；尚无完整快照且无 state 时
  没有已提交的创建内容，按既有 reserved-only 语义规划新输入。已交付旧 creating 不含 operation.profiles，
  按无注入继续恢复，即使现在有 default 也不加载。只有带 profiles 却缺少可信引用/文件的开发状态或外部损坏，
  才返回现有 `SESSION_NEEDS_RECOVERY`（stateRetained/recoveryRequired），保留现场且不启动/清理 candidate。
  running + creationCommit 仍只完成原收尾，不重新读取 profile 或 spawn。
- status/list 共用 `durable.profiles`（无注入省略），显示原始快照元数据，不检查当前文件；即使显式 remove
  删除注入规则也保留创建记录，不把它说成“仍有这些规则生效”。共同 DTO 的可选新增字段及 rules item 的
  可选 profile 不改变既有 dataVersion（Session 2、rules list/show 2）。持久版本迁移见 config-state。

### 6.1 注入项的后续编辑（用户最终确认）

注入是可编辑的 Session 快照：update/remove 允许；update（含改 priority）与 apply --merge 的同名
覆盖保留来源、层及 sequence，不自动提升到 Session 层。Value update 也保留来源，remove 删除。
`rules clear`、`rules apply` 默认整份替换**只作用于 Session 自有规则**，原样保留所有注入规则的正文、
priority、sequence、来源；要删除某条注入规则必须 remove。两者不清 Values。clear 后 list 仍展示注入项，
ruleCount 包含它们，已经只剩注入项时再 clear 是 changed:false、不推进 revision。
replace 仅给自有目标分配新序号，保留注入项及整个 RuleSet 高水位；相同自有结果仍 no-op。
reset 仍仅支持 --record。

`global.` / `project.` 为注入规则保留：Session add 与 apply replace 输入中的这些名字按 usage /
`RULE_NAME_INVALID` 拒绝（details.prefix、reasonCode:PROFILE_PREFIX_RESERVED）。merge 仅在命中现存
注入规则时允许该名字；其他保留名字均拒绝。update/remove 可继续操作已有注入项或历史自有项。
只在新写入边界限制，不改写、不拒读旧的自有前缀数据。Record 不接受注入，因此不限制这两个前缀；
profile 文件编辑也不受 Session 命名限制。

profile save 按来源排除注入 Rule/Value，编辑后的注入项仍排除；不按名字猜测，旧 Session 自有前缀项仍导出。

## 7. 验证

单测覆盖两级查找/realpath/跳过 HOME/直到根缺失、严格文件解码与安全、64/65 名字边界、优先级/顺序、
replace/merge/no-op、并发读改写、读写 4 MiB 边界及转义膨胀、CLI 作用域隔离（含诊断旁路）与 save。
`go vet -tags integration ./...` 为静态门槛；真实进程锁在宿主机跑：

```bash
go test -tags integration -run TestIntegrationProfileProcessQueue ./internal/commands/profile
# 原 Session/Whistle 回归（自身使用临时 HOME/WHISTLE_PATH/workspace）：
go test -tags integration -run TestIntegrationRulesValuesLifecycle ./internal/commands/rules
```

`TestConcurrentReadModifyWrite` 通过注入的进程内互斥锁端口验证 8 个写者全部成功、不丢更新及
读改写期间的 ownership fence，不以真实 10 s 队列预算判定内容正确性。它原本也已注入身份，不是 ps
探针；真实闸门串行化、超时与跨进程行为仍由 lock 单测和上述 ProfileProcessQueue 集成测试覆盖。

沙箱不能执行 `/bin/ps` 时真实身份/Whistle 用例不运行；不能把注入身份端口的单测说成真实跨进程验收。

WP3 注入与 status 的真实 Whistle 验收（测试内部使用临时 HOME/WHISTLE_PATH/workspace）：

```bash
W2X_TEST_NODE=/path/to/node \
W2X_TEST_WHISTLE_CLI=/path/to/node_modules/whistle/bin/whistle.js \
go test -tags integration -timeout 10m ./internal/commands/session -run 'TestIntegrationSessionProfiles|TestIntegrationSessionRulesMaterialization|TestIntegrationSessionListStatus' -count=1 -v
```

沙箱内仅运行 `go vet -tags integration ./...` 验证集成代码可编译；不将静态验证当成真实效果通过。
