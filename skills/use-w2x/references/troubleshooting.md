# w2x 排障

从稳定 error/warning 和当前状态开始。不要先 restart 或 rebuild；这些动作可能破坏区分目标、健康、解密和 Rule drift 所需的证据。

## 最小证据包

```bash
w2x --version
w2x session status <confirmed-uuid>
w2x session stats <confirmed-uuid>
W2X_SESSION=<uuid> w2x record list
W2X_SESSION=<uuid> w2x rules list
W2X_SESSION=<uuid> w2x values list
# UUID 是 status 实际返回的 data.session.id；路径固定为 <HOME>/.w2x/sessions/<uuid>/diagnostics/
tail -n 100 "$HOME/.w2x/sessions/<uuid>/diagnostics/events.ndjson"
```

当前用户拥有的 0755 状态根会自动收紧为 0700，不另写诊断文件；`STATE_ROOT_UNSAFE` 应核对
根的属主、类型和 owner 权限。不要接管别人的目录或换成符号链接。

使用 status 返回的不可变 UUID。每个能解析到已有 Session 的命令结束时，w2x 追加一行脱敏事件；它只记录 `schemaVersion`、`timestamp`、`w2xVersion`、`flavor`、`command.id`/`dataVersion`、`outcome`（成功，或稳定 `category`/`code`）、`durationMs`、`lifecycle`、`sourceEpoch`、`self`（本进程 `cpuMs` 与峰值 `maxRssBytes`）以及成功 `traffic.wait` 才出现的 `waitReason`（`matched`/`timeout`）。它特意不记录 argv、flag 值、过滤式与正则源码、路径、URL、headers、bodies、Cookie/token、Rule/Value 名称或内容、错误 message/details 和堆栈。

当前文件达到 3 MiB 时轮转并保留一个 `events.1.ndjson`，所以每个 Session 最多约 6 MiB。`session stop` 保留两个文件；`session kill` 随 Session 目录一起删除。写诊断失败不影响任何命令的输出和退出码。`sourceEpoch` 变化表示 Session 期间重启过 Whistle，同一个 epoch 下的日志才属于同一次运行。

不得要求用户提供原始 Session state、生成配置、请求 body、Cookie、Token 或 Agent transcript。

## 按症状定位

### 变更命令报 `SESSION_LOCKED`

同一 Session 上另一个变更命令正在持锁。变更命令遇到锁忙会先有界等待（约 10 s），仍忙才报这个错误。先确认是否有其他 Agent/命令正在操作同一 Session：看 `session status` 的 lifecycle/health、目标是否有活跃 Round、其他终端的输出，必要时与用户确认。不要立刻重复同一条命令，也不要把 `SESSION_LOCKED` 当成 Session 损坏去 kill 或手删锁文件。

### Profile 缺失、歧义、坏文件或编辑被拒

先区分“编辑 profile 文件”和“修改注入后的 Session 快照”：带 `--profile` 不解析 Session，
不读 `W2X_SESSION`，也不访问 Whistle；已有 Session 要改注入项时不带 `--profile`，用完整规则名 update/remove。

| code | 类别/退出 | 核对的 details 与处置 |
| --- | --- | --- |
| `PROFILE_NOT_FOUND` | operational / 1 | `level/name/path/reasonCode` 指向缺失文件。编辑不隐式创建，确认层级和项目目录后才 create；session new 的自动 default 缺失正常跳过，显式选择缺失才失败。 |
| `PROFILE_SELECTOR_AMBIGUOUS` | usage / 2 | `profile` 是 session new 的裸名；项目/全局两级同名，即使一份坏了也先报歧义。明确写 `--profile project/<name>` 或 `global/<name>`，不要靠删除另一份解决。 |
| `PROFILE_FILE_INVALID` | operational / 1 | `level/name/path/reasonCode`，不含文件正文。`CONTENT_INVALID` 是内容/schema/前缀等校验失败，`FILE_TOO_LARGE` 是读取超限；路径类型、权限、所有权等其他原因不能当内容错误绕过。 |
| `RULE_NAME_INVALID` | usage / 2 | Session 新自有规则用了保留前缀时，`prefix` 为 `global.` 或 `project.`、`reasonCode:"PROFILE_PREFIX_RESERVED"`。不要自行拼注入名 add/replace；已有注入项用 update/remove，merge 只允许命中现存注入项。 |
| `RULE_NAME_INVALID` | usage / 2 | 写 profile 时加前缀超长：`prefix/maxLength/level/name`，`maxLength` 是**不含前缀的规则名**可用长度。例如 `global.default.` 占 15 字符，原规则名最多 49；缩短规则名或 profile 名，不手改 JSON 逃过检查。读取已存坏文件则包装为 `PROFILE_FILE_INVALID` / `CONTENT_INVALID`。 |
| `SESSION_LOCKED` | operational / 1 | 文件锁忙沿用此 code，但不表示 Session 坏了。`level/name/path` 指目标 profile，另有 `reasonCode/waitedMs/resourceKind/operation`（闸门等待超时可为 `QUEUE_GATE_BUSY`）。约 10 s 有界等待后仍忙才报错；等同文件的写者完成再重试，不删锁、不修 Session。 |

`profile list` 对任一坏 `*.json` **整体失败**，不会给其余文件伪造成功列表；按错误路径定位，
非法文件名为 `reasonCode:"NAME_INVALID"`。目录查找失败也可能是 `PROFILE_IO_FAILED`（`path/reasonCode`），
不要把它当空目录或切换层级回退。输出的 path 是定位证据，不要求用户提交原文件正文。

默认 `profile remove` 也不删坏内容。确认只需丢弃该配置且获得删除授权后：

```bash
w2x profile remove project/<name> --force
```

force 仅对**当前用户拥有的安全普通文件**绕过内容损坏/超限；符号链接、目录、group/other 可写或非本人文件仍拒绝。
删坏内容回执为 `invalid:true`、无 digest；正常可解码文件即使带 force 仍给正常摘要。不要手删锁或放宽权限绕过保护。
`profile list` 的非法文件名不能用非法 selector remove，应交给用户按精确路径检查处理，不扩大删除范围。

`SESSION_PROFILE_OPTIONS_CONFLICT`（usage / 2，`details.profile`）表示重复选择，包含显式与自动 default 重复；
去掉重复项，或在确实只要显式选择时加 `--no-default-profile`。
跨 profile 同名 Value 是 `SESSION_PROFILE_VALUE_CONFLICT`（usage / 2，`name/profiles`），即使正文相同也拒绝；
修改 profile 的 Value 名及其引用，不依赖覆盖顺序。

### Profile 已改，但旧 Session 没变

这是快照语义，不是缓存故障。status 的 `durable.profiles` 是创建时的来源与摘要，不重读源文件，
也不保证注入规则仍存在。新建 Session 才会重新注入；或直接用 Session `rules add/update` 调整当前规则。
注入项 update（含 priority）/merge 保留层和来源，不能借更新提升到 Session 层；remove 才会删除。
Session clear/整份 apply 保留所有注入项，也不清 Values。`profile save` 排除注入 Rule/Value，编辑后仍排除。

### stop 失败或停在 needs-recovery

`SESSION_STOP_INCOMPLETE` 不等于 Session 需要删除。保留 error 的 `reasonCode`、pending/completed steps 和 UUID；sidecar 或 runtime 文件清理可能只完成了一部分。已证明退出的进程不应反复停止。按返回的恢复 hint 重试同一个 Session；未经授权不要改用 `kill`，也不要手删状态或 lock 文件。

stop 不发 SIGSTOP/SIGCONT，不追快照外新起的子孙，留给 Whistle 心跳超时（约 40 秒）退出。
旧版本留下 T 状态的 Whistle 时，核对 PID 与 storage 后手动 `kill -CONT <pid>`，再重试原命令；
不要凭命令行模式匹配杀进程。

### 主进程已不在，但可能还有子进程

`SESSION_PROCESS_ALREADY_GONE` 只证明记录的主进程不在，本次没有发信号；Whistle 起的子进程可能
仍在运行，会在心跳超时（约 40 秒）后自行退出。stop 仍标记 stopped，kill 仍删除受管目录，不追踪
或等待孤儿。kill warning 的 `details.previousProcessResidualReasonCodes` 如有值，只是删除前已经
持久化的 process residual reasonCode，不是本轮存活证据。不要把成功或 `resources.sidecars:absent`
当作所有子进程都已消失，也不要按命令行模式匹配杀孤儿。

### darwin 身份读取与 ps 权限

darwin 的 birth identity（boot session + 启动秒）和停止用的 PID/PPID 进程表都用进程内 sysctl，
不再执行 `/usr/sbin/sysctl` 或 `/bin/ps`。`darwin-ps-v1` 只是兼容持久化 token 的 scheme 名，
不是旧实现仍在运行的证据。zombie 在回收前仍为 live；查询无记录也只有 signal 0 的 ESRCH 才证明 missing。
权限/非法数据仍 fail closed，身份重读只覆盖原来的 timeout/io-failed，不重试 signal 或删除。
`session stats` 的 RSS/CPU/进程数采样仍依赖 `/bin/ps`；其 `SESSION_STATS_UNAVAILABLE` 不能直接
归因为身份失败。ps 卡住时会在该次采样开始后约 2 s 返回采样超时（最多再加 150 ms 回收宽限，
错误仍为 `SESSION_STATS_UNAVAILABLE` / `PROCESS_TABLE_UNAVAILABLE`），而不是无限等子进程。
如果 `session stats` 成功返回 `processCount: 0`、CPU/RSS 为 `null` 并附带 `SESSION_WHISTLE_PID_NOT_FOUND`
warning，说明 state 记的 Whistle 主进程 PID 已不在当前进程表里（例如机器重启后）；stats 不做所有权
证明，先用 `session status` 核对，需要恢复时再按需执行 `session stop` + `session start` 或 `session kill`。
可能遗留一个无法回收的 ps 直到它自己结束；同一采样器未回收前不再起新的 ps，不同 CLI 不共享限额，
不要反复另起 CLI 重试制造残留。第二次采样才卡住时，还要计入前面的 1 s CPU 窗口。
Whistle 启动/停止仍必须等明确收尾；不要为排障放宽所有权校验、删除 lock 或按命令行模式杀进程。

### Session 查询遇到 attachment 并发

status/list 读取期间，WAL、绑定或 Session state 可能被下一笔合法事务推进。w2x 会复核首尾窗口并有界重试；仍报 `SESSION_ATTACHMENT_RECOVERY_FAILED` 才按稳定的不一致排查，不要因为一次并发重试就删除绑定或强行恢复 Session。

### attachment 日志损坏或目录同步失败

`SESSION_ATTACHMENT_RECOVERY_FAILED` 的 `journal-schema` 可能来自旧空/半写 canonical journal，
不能把空文件当成“未发布”。先备份现场，由维护者审计全部 forward/reverse 绑定后定点修复；
不要直接删 journal，也不要把 `.attachment.json.<token>.tmp` 改名成 canonical。
新版本只在正文完整、文件 fsync 后原子发布，temp 不代表事务已经提交；status/list/discovery 不清理它。

`SESSION_STATE_IO_FAILED` 的 `DIRECTORY_SYNC_FAILED` 表示 barrier 未确认：canonical 可能已经发布，
不能据失败判断“没有写过”。先恢复磁盘/权限条件，再按原命令和同一 UUID 重试；不手删状态。
`ATOMIC_NOREPLACE_UNSUPPORTED` 表示平台或文件系统不支持排他 rename（Darwin `RENAME_EXCL`、
Linux `RENAME_NOREPLACE`）；应更换受支持的状态盘/平台，不放宽权限或改用普通 rename 绕过。
旧 `.session.json.<token>.tmp` 不在本次认领/清理范围，kill 仍拒绝 Session 目录中的未知内容。

### 无法解析 Session

- 检查 `W2X_SESSION` 和 `w2x session list`。
- 检查当前 workspace 或其祖先是否已 attach。
- 只有确实要改变 workspace 所属关系时才显式 attach。不得静默创建新 Session 来掩盖目标解析失败。

### 观察期间 Session 停止或重启

- 先保留 `session status`、稳定错误码和已拿到的 item。
- wait 在 Session stop/kill/重启时以唯一 failed end 结束：stopping/stopped → `SESSION_NOT_RUNNING`，state 消失 → `SESSION_ALREADY_KILLED`/`SESSION_NOT_FOUND`，新的运行实例 → `SESSION_CHANGED`；已交付 item 保留，但整体观察不是成功。
- running 实例不健康时，Rules/Values 修改会 fail closed。
- 没有明确授权和与故障相关的原因时，不得 abort 他人的活跃 Record、stop/start 共享 Session 或执行 `rules rebuild`。
- 不要跨 Whistle 实例拼接证据（诊断日志里 `sourceEpoch` 不同就是两次运行）：在重新确认的实例上重新观察。

### 只能看到 CONNECT 流量

`TRAFFIC_HTTPS_NOT_DECRYPTED` 表示匹配到的 HTTPS 请求没有被解密：search/detail 侧在匹配项全是 CONNECT 时给出（details 带 `affectedCount`/`abortedCount`/`checks`）；wait 侧在 CONNECT 记录的 host 命中过滤式时按 host 各给一条（details 带 `host`/`recordType`），并且这两类记录默认不参与锁定，只计入 `summary.stats.tunnelsSkipped`。search 侧先看每项 state/status 和 warning 的 `abortedCount`/`checks`，不要用整个设备的噪音归因目标 App。

- 全部 aborted：在链路已确认时先核 CA 信任/pinning；不要改 intercept 规则。w2x 默认 baseline 已启用 HTTPS 解密，禁止再加 `enable://https` / `enable://intercept`。
- 有 complete、status 200 的 CONNECT，却没有明文：查连接复用和实际请求动作，再核 intercept 状态；不是直接安装 CA 的证据。
- 尚在 in-flight 或 checks 为空：证据还不足，先有界读取，不提前给根因。

Android 按 [device-android.md](device-android.md) 先跑浏览器探针，只有 aborted 时核当前 CA；浏览器通过而目标 App 失败，查包的用户 CA 信任策略或 pinning。代理先设，再 force-stop 冷启，不只切后台。其他 App 的 CONNECT aborted 通常只是各自拒绝 MITM，不用去改目标 Rule。只看到 tunnel 不能证明请求/响应改写。

### Search 或 Detail 找不到流量

- 只有 Session 保留的 Whistle 缓存，没有第二份缓存或按 Round 的流量源；先确认目标 Session 与缓存是否还会保留目标时间窗。
- 保留缓存有上限（`--req-cache-size`，默认 3000 条）；过旧或已被淘汰的流量会返回稳定 not-found 结果。
- 无前缀 filter 匹配 URL；高级前缀以当前 `traffic search --help` 为准，未知前缀报 `FILTER_FIELD_UNKNOWN`。
- 对用户动作，在动作之前启动 `wait <filter>` 并读到 ready 帧（NDJSON `itemType:"ready"`，text `Ready:` 行）；进程已启动、start 帧或固定 sleep 都不证明边界已建立。不要反复选择保留历史中最新的一条。
- **Wait 超时不证明请求未发生**：ready 之前发出的请求不属于本次观察（wait 只看新请求，没有 `--new`；冷启类首秒请求最易触发此竞态）。超时后先用 `search` 查保留历史确认是否已被采集，再决定归因链路还是重新触发。

### Wait 报候选或目标丢失

`TRAFFIC_CANDIDATE_LOST`（exit 1）表示仍相关的候选在完整终态记录读到之前消失，不能再判断它是否匹配；即使轻量刷新已看到 `endTime`，也不等于完整记录已读到。锁定目标在交付前消失则报 `TRAFFIC_TARGET_LOST`。两者都是证据丢失，不是普通 timeout，也不证明业务失败。保留 failed end 的 `trafficId`、计数和已交付 item；先确认 Session 与缓存保留窗口，重建观察须重新等 ready，不能声称补齐了丢失证据，不自动 Replay。候选已读到完整终态记录但字段仍 unknown 时，后续淘汰只退休并保留 `filterDiagnostics`，不把 unknown 当成不匹配证明。

### Wait 已命中，但 response body/rules 不齐

wait 只交付终态记录：记录结束（complete 或 aborted）后才输出，但 `--select` 仍只决定输出字段；正文缺失会体现为 completeness `body-missing`（有界重读后仍缺）。保存同一 traffic ID，按 [workflows.md](workflows.md) 有界重读 detail 到所需字段可用或明确结束。不要用预期响应值当唯一 filter，也不要直接重放；真实错误响应为 FAIL，期限耗尽仍缺证据才是 INCONCLUSIVE。

host `curl -x` 请求会被 Whistle 代理记录；它不证明目标 App 走代理或信任 CA。找不到 host 探针也应查端口、代理是否生效、请求时间窗和缓存老化，不能先排除整个来源。

### 过滤表达式报错

表达式在读取任何流量之前就会被校验，所以没有 Session、没有 Whistle 也能复现：

| code                        | 类别/退出       | 含义与处置                                                            |
| --------------------------- | --------------- | --------------------------------------------------------------------- |
| `FILTER_REGEX_UNSUPPORTED`  | usage / 2       | 用了 Go 不支持的 JS 构造；按 `details.construct`（`lookahead`、`backreference` 等）换写法，见 [filter-regex.md](filter-regex.md) |
| `FILTER_SYNTAX_INVALID`     | usage / 2       | 括号/字符类未闭合、量词非法、flag 不受支持；`details` 指向出错位置     |
| `FILTER_LIMIT_EXCEEDED`     | usage / 2       | 表达式/谓词/正则源码/指令数超限；`details.limit` 指出是哪一项          |
| `FILTER_EVALUATION_TIMEOUT` | operational / 1 | 表达式合法但没在预算内算完（search 的 5 s 只计累计求值时间，单字段最多 3 MiB；读正文的 I/O 不计）；不是“没有匹配”，缩小范围或换更省的写法 |

`FILTER_REGEX_UNSUPPORTED`、`FILTER_SYNTAX_INVALID`、`FILTER_LIMIT_EXCEEDED` 不要靠重启 Session 或重发业务请求解决；`FILTER_EVALUATION_TIMEOUT` 可以先用 `d:`/`m:`/URL 条件收窄候选再重试。把表达式当成“没有命中”处理会得到错误的 `INCONCLUSIVE`。

### `--round` 报 `TRAFFIC_ROUND_UNSUPPORTED`

四个 traffic leaf 都注册 `--round` 只为了明确拒绝（usage，exit 2）：Round 只是规则激活账本，没有独立流量 Store，也没有“Round 流量已释放”这类读取分支。去掉 `--round`，从 Session 保留的 Whistle 缓存查找证据（`traffic search`/`detail`）；证据必须在老化前取走。`record status`/`record rounds` 只能读账本（`activeRound`/`lastRound` 与 revision），不能还原请求正文、headers 或 `matchedRules`，目标请求的完整性要单独判断。不要删除文件或猜另一轮。

### Replay 失败

请求 state 为 aborted 不代表请求字节必然丢失。Whistle 的合成 `body:'aborted'` 不是可重发正文，但可能与先前保存的真实 base64 共存；w2x 会保留并验证后者。以 detail 的 body 状态为准：只有完整、空或明确不存在的 body 才可按授权 Replay；invalid-base64、truncated、unavailable 仍拒绝，不能用合成文本补齐。

Replay 是有副作用的真实重发，先核业务影响和明确重发授权。它要求 running、healthy Session，以及完整的 method、URL、headers 和 body facts。Headers/body 截断、body 不可用、编码无效或 item 已老化时，必须在发送前停止，不编造事实。`REPLAY_EFFECT_UNKNOWN` 表示可能已经发送，不能自动重试；更换请求或重新触发也须在授权内。

### Rule 存在但行为没有变化

- `rules list/show` 只证明 canonical state，不证明 live match。
- 检查作用域：Session，还是活跃 Record 及其 Round。
- 检查 Value reference 和当前 Value 内容，不要先删除。
- 在授权内重新产生请求，用同一 ID 取齐 `rules` 和断言所需的 response fields；检查全部多匹配规则及最终合并结果，不只看第一条。`rules` 里的一项若 `operator` 是 `rule`，说明该协议没有独立键，具体动作看 `raw`。
- `changed:false` 只表示没有新 canonical revision；pending reconcile 仍可能写 Whistle，不等于没有恢复 effect。
- 仅当状态/错误证据明确指向 owned managed-list drift 时使用 `rules rebuild`，不得把它用于常规收敛。

## 升级信息

报告脱敏命令、Session UUID、Record/Round IDs、稳定 code/warning、lifecycle、`sourceEpoch`、耗时，以及 cleanup 是否完成。当解密、完整性、目标所有权或授权未解决时返回 `INCONCLUSIVE`。
