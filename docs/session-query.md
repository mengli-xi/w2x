# `session list` 与 `session status`

- 状态：已实现（除 `session status --wait` 按 ADR 0016 推迟外，session 命令组已全部实现；
  session-group 复审已完成，本次为统一修复）
- 代码：`internal/session/query`（只读用例与健康探测）、`internal/session/status`（四个 lifecycle 命令 +
  两个查询命令共用的 `SessionStatusItem` 投影与 text 渲染）、`internal/commands/session`（命令）、
  `internal/cli`（可收集 stream 框架）
- 相关契约：[总设计 §3.2](DESIGN.md)、[命令契约 §1.1/§1.1.1/§2](COMMANDS.md)、
  [观察 stream 协议](cli-observation-stream.md)、[Session 持久状态](session-state.md)、
  [`session stop`/`session start`](session-stop-start.md)
- 测试：`internal/cli/collect_test.go`、`internal/session/query/*_test.go`、
  `internal/session/status/render_test.go`、`internal/commands/session/query_test.go`；集成用例
  `TestIntegrationSessionListStatus` 带 `//go:build integration`

命令与安全边界由本文及相关契约定义。w2x 没有 Collector、
没有第二份流量缓存；Round 与 Rules/Values 属于检查点 2。

## 1. 命令形态

```text
w2x session status [name-or-uuid] [--format json|text]
w2x session list [--format json|ndjson|text] [--pretty]
```

- descriptor 为 `session.status` / `session.list`，`dataVersion: 2`（与 `session.new/start/stop` 同一个
  `SessionStatusItem` 形状）。
- 目标优先级固定为 **显式 positional > `W2X_SESSION` > 最近 workspace attachment**。生产装配注入真实
  `workspace.Discovery`：省略 positional 时按 canonical cwd 逐级向上找最近 binding，并在 epoch/journal
  稳定窗口内才接受结果；pending journal 或窗口不稳定时返回 `SESSION_ATTACHMENT_RECOVERY_REQUIRED`，不猜
  一个目标。非法显式目标与非法 `W2X_SESSION` 都直接失败，不回退。`session list` 是全局枚举，完全忽略
  `W2X_SESSION` 和 workspace 绑定。
- `status` 是 unary：只支持 JSON/text，`--format ndjson` 返回 `CLI_FORMAT_UNSUPPORTED`（exit 2）且不执行
  handler。`list` 是**可收集 stream**（见 §5）：默认 JSON，NDJSON/text 也可用。
- `--wait` 没有注册（ADR 0016），调用会返回 `CLI_UNKNOWN_OPTION`。
- 两个命令都不获取 mutation 锁、不写 state、不 reconcile journal、不 signal 进程、不修复 Whistle。

## 2. 输出矩阵

| Command      | JSON                                            | NDJSON                                | text                                     |
| ------------ | ----------------------------------------------- | ------------------------------------- | ---------------------------------------- |
| `status`     | unary `data: SessionStatusItem`                 | `CLI_FORMAT_UNSUPPORTED`, exit 2      | 单 item 文本块 + item 内 annotations      |
| `list`       | `data: SessionStatusItem[]`, `meta.partial=false` | start/item/end                      | 稳定顺序的 item 文本块 + 外层注解         |
| empty `list` | `data: []`, `meta.count=0` + `SESSION_CREATE_FIRST` | start + end（无 item），hint 在 end | `No w2x sessions.` + hint 行              |

- `data` 里每个 item 是 §7 定义的判别 union：`session`（身份与 lifecycle）、`durable`（该 lifecycle 真实拥有的
  证据）、`health`、`warnings`、`hints`。
- `status` 普通成功的 outer `warnings/hints` 固定为空：session 级注解只放 item 内，避免同一事实出现两次。
  `list` 的 outer 通道只承载 command-wide 信息：空列表 next-step，以及至少一个条目处于 pending attachment
  事务时的 `SESSION_ATTACHMENT_RECOVERY_REQUIRED`。
- JSON/NDJSON 中 `argv` 是结构化数组，不拼 shell 字符串；text 里只渲染 `Hint [CODE]: message`。
- `status` 解析目标并读出 state 后总是 exit 0，即使 `health` 是 `unreachable`/`timeout`/`identity-mismatch`/
  `drifted`。只有目标不存在、state/schema 不可信、探测期间 state 变坏、kill 回执判定或命令取消才 exit 1/2。

## 3. `SessionStatusItem` 的 lifecycle 投影

所有 lifecycle 共享 `revision`、`statePath`、`launchIntent`、`attachments`，有注入时另带 `profiles`，其余字段按 lifecycle 判别：

| lifecycle        | durable 额外字段                                                                  | health                | hints（query）                                        |
| ---------------- | --------------------------------------------------------------------------------- | --------------------- | ----------------------------------------------------- |
| `creating`       | `initialization.stage`；candidate 落盘后加 `initialization.storage/candidate`      | `not-probed/none`     | 稍后重查（无 argv）                                    |
| `starting`       | `storage`、`lastRun`、`operation{kind:start,operationId,stage}`、`candidate`       | `not-probed/none`     | 稍后重查（无 argv）                                    |
| `running`        | `storage`、`currentRun`、`recording`（open Round 或 null）、`creationCommit`（null 或 marker 投影） | summary/full 探测结果 | 见 §4 |
| `stopping`       | `storage`、`operation{kind:stop,...,targetRun}`                                    | `not-probed/none`     | 稍后重查（无 argv）                                    |
| `stopped`        | `storage`、`lastRun`                                                              | `not-probed/none`     | `w2x session start <uuid>`                             |
| `killing`        | `operation{kind:kill,...,target.kind,resources}`（7 个 Go 真实资源类别，见下）      | `not-probed/none`     | 稍后重查（无 argv）                                    |
| `needs-recovery` | `recovery{origin,stage,residuals[{kind,reasonCode}]}`                              | `not-probed/none`     | 纯诊断说明（无 argv）                                  |

- `killing.operation.resources` 沿用 `internal/session` 的 `KillResources`：`process`、`sidecars`、
  `storage`、`runtime`、`operations`、`state`、`workspaceBindings`。没有 Collector、Live Store 或 Round
  流量/账本槽位；text 渲染与 JSON 使用同一组类别（`session kill` 的 receipt 用同样的 7 类）。
- `durable.attachments` 有三种形状：`verified`（`status/count/workspaces`）、`limit-exceeded`
  （`status/count`，不返回截断路径，并附 `SESSION_ATTACHMENT_LIMIT_EXCEEDED` warning）或
  `recovery-required`（`status/reason`，不返回 count/path，并附 `SESSION_ATTACHMENT_RECOVERY_REQUIRED`
  warning）。只有 `workspace.Discovery` 的只读快照证明该 Session 处于 stable 状态时才给 `verified`。
- `durable.recording` 为 null 或 `{roundId, recordName, phase}`，phase ∈
  `registering | active | completing | aborting`（没有 `finalizing`）。它只公开 safe Round 身份与
  phase；routing generation、Collector identity、checkpoint 都是内部事实。存在 open Round 时 item 附
  `SESSION_ACTIVE_ROUND` warning（details 为同样三个字段）与 `SESSION_ACTIVE_ROUND_FINISH` hint。
  该 hint 目前**不带 argv**：`record stop` 尚未注册，构造一条不可执行的命令只会让 Agent 反复重试不存在的
  入口。ADR 0017 R22 允许在 dataVersion 2 内把该字段从 null 改为对象。
- `durable.creationCommit` 为 null 或 `{operationId, phase, workspace:{path}}`。marker 存在时 item 添加
  `SESSION_AUTO_ATTACH_PENDING` warning 与 `w2x session new <name>` 的 recovery hint；不暴露
  bindingId、workspaceHash 或事务内部字段。
- `durable.profiles` 是创建时的 `[{level,name,layer,path,digest}]`（按解析顺序，无注入省略），
  status/list 与 lifecycle 成功投影共用，text 也逐项显示。查询不读取 profile 文件，path/digest 是原快照，
  不是文件当前内容或剩余规则生效的证明；Session clear 只删自有规则，显式 remove 注入项后仍保留来源记录。layer 取 profile/project-default/global-default。
  这是 dataVersion 2 的可选加字段，原无注入形状不变。
- `revision` 是 state 里已发布的 durable revision；`statePath` 是 `~/.w2x/go-v1/sessions/<uuid>/session.json`。
- 不公开 identity nonce、API PID、birth token、candidate/config/metadata 路径、physical storage root 或
  plugin 安装路径。允许公开的本地诊断包括 `statePath`、verified workspace 路径、profile 创建快照路径与 logical storage。
- 字段上限（投影先按 cap 构造，再做 256 KiB 的 defense-in-depth 校验）：LAN URLs 16、requested
  plugins 32、residuals 32（直接沿用 state 的 domain cap）、item warnings 8、item hints 4、attachment
  正常上限 16（17–32 为 `limit-exceeded`，>32 是 state corruption）；每个公开 path/string 还受 state
  schema 的 domain/path 长度限制。drift 列表只来自固定 code 集合，天然有界。

## 4. running 的健康探测

探测严格只读，且失败只进入 `health`/`warnings`：

1. `provision.PlanFromRun` 从 durable 身份重建启动计划（路径/安装/child env 逐字段校验）。重建失败说明
   state 已不可信，直接报 `drifted` + `STARTING_METADATA_MISMATCH(reason=unsafe)`，不猜实例状态。
2. `proc.Adapter.ProveOwnership` 完成组合证明：canonical Starting metadata 的 main/storage、control API 的
   pid/port/version/storage、identity nonce 精确读回、API PID 的 birth token。
3. `status` 追加 `get-data` capability 检查（与启动 preflight 同一份 `proc.CapabilityGaps` 判定）与按当前
   网卡重算 LAN 地址；`list` 只做前两步（summary scope）。

`health.status` 的封闭取值：

| status              | 触发                                                                                       |
| ------------------- | ------------------------------------------------------------------------------------------ |
| `not-probed`        | 非 running lifecycle，或探测期间 generation 变化后无法重试                                  |
| `healthy`           | 全部检查通过；`probeScope` 为 `summary`（list）或 `full`（status）                          |
| `unreachable`       | control API 连不上、控制读取失败、记录的 PID 不 live/身份不可采集                            |
| `timeout`           | 探测在预算内没有完成（status 5s；list 单 item 2s、整阶段 5s）                                |
| `identity-mismatch` | 已解析字段的正面不匹配，`reason` ∈ `api-pid`/`port`/`storage`/`nonce-missing`/`nonce-mismatch` |
| `drifted`           | metadata/capability/LAN/版本/bind host 与 durable 基线不符，或 control 返回非 2xx/不可解析   |

`drifted.drifts[]` 使用固定顺序去重的 typed code：`BIND_HOST_CHANGED`、`WHISTLE_VERSION_CHANGED`、
`STARTING_METADATA_MISMATCH`（`reason` ∈ `missing/unsafe/options/storage/pid`）、`HTTPS_CAPTURE_DISABLED`、
`MULTIPLE_CHOICE_DISABLED`、`RULES_DISABLED`、`MULTI_ENV_ENABLED`、`PLUGIN_POLICY_MISMATCH`（`reason` ∈
`global-disabled/unexpected/missing/disabled/package-mismatch`）、`LAN_URLS_CHANGED`、
`CONTROL_API_INCOMPATIBLE`（只带稳定 `reasonCode`）。

item 级 warning 与 hint：

| 情况                       | warning                        | hint                                                                 |
| -------------------------- | ------------------------------ | -------------------------------------------------------------------- |
| 探测期间 state 变化        | `SESSION_STATE_CHANGED_DURING_QUERY` | 无                                                             |
| 过渡态                     | `SESSION_OPERATION_IN_PROGRESS` | 稍后重查（无 argv）                                                   |
| needs-recovery             | `SESSION_NEEDS_RECOVERY`       | 纯诊断说明（无 argv）                                                 |
| unreachable / timeout      | `SESSION_CONTROL_UNREACHABLE` / `SESSION_PROBE_TIMEOUT` | `status` → `SESSION_RETRY_STATUS`；`list` → `SESSION_INSPECT`（均为 `w2x session status <uuid>`） |
| identity mismatch          | `SESSION_IDENTITY_MISMATCH`    | 无（不回显 nonce）                                                    |
| drifted                    | `SESSION_DRIFT_DETECTED`（`details.driftCodes`） | `list` → `SESSION_INSPECT`；`status` 且只含“重启可重建”的能力漂移 → `SESSION_DRIFT_STOP` + `SESSION_DRIFT_START` |
| attachment 超过正常上限    | `SESSION_ATTACHMENT_LIMIT_EXCEEDED` | 无                                                              |
| open Round（running）      | `SESSION_ACTIVE_ROUND`         | `SESSION_ACTIVE_ROUND_FINISH`（纯说明，无 argv）                       |

- 每个 item 最多 8 条 warnings、4 条 hints；超限保留前 N−1 条并追加
  `SESSION_ITEM_WARNINGS_TRUNCATED` / `SESSION_ITEM_HINTS_TRUNCATED`（details 带 `droppedCount`）。
- 所有可执行 hint 的 argv 由 `protocol.ApplicationArgv` 用已注册命令路径 + 不可变 UUID 生成，不做字符串拼接，
  也绝不引用未注册命令。
- 探测完成后会重读 state 并比较 `sessionId + revision + incarnationId`；generation 变化时在剩余预算内最多重试
  一次，第二次仍变化则发布最新 durable state + `not-probed` + `SESSION_STATE_CHANGED_DURING_QUERY`。
  state 在探测期间消失时，`status` 返回 `SESSION_NOT_FOUND`；`list` 保留探测前的 durable 投影 + `not-probed`
  + 同一条 warning，让“刚刚还在枚举里的 Session”仍有可解释的输出。

## 5. 框架扩展：可收集 stream

`internal/cli` 新增第三种结果类型 `kindCollect`（`Module.Collection != nil`）：

| 类型              | 默认 format | JSON         | NDJSON | text |
| ----------------- | ----------- | ------------ | ------ | ---- |
| unary             | json        | ✅           | ❌（`CLI_FORMAT_UNSUPPORTED`） | ✅ |
| 观察 stream       | **ndjson**  | ❌（`CLI_FORMAT_UNSUPPORTED`） | ✅ | ✅ |
| 可收集 stream     | json        | ✅（聚合成 `data[]`） | ✅ | ✅ |

观察 stream（`traffic wait` 这类持续观察命令）继续默认 NDJSON、拒绝 JSON，因为把 ready 帧推迟到结束才可见
会让 Agent 误以为存在实时握手。它们的准备阶段、ready 与 end meta 在检查点 4 扩展（`Handler.Prepare`），
见 [cli-observation-stream.md](cli-observation-stream.md)；可收集 stream 的行为不受那次扩展影响。

可收集 stream 的约定：

- JSON：把 item 收集进 `data` 数组，`meta` 为 `{count, partial:false}`；受 `maxItems` 与 `maxBytes` 两个上限
  约束，`bytes` 维度按完整 envelope（含 warnings/hints）计量。任一超限返回 `CLI_JSON_LIMIT_EXCEEDED`
  （usage / exit 2），`details` 为 `{processedCount, bufferedItemCount, limit, limitKind}`（bytes 维度另有
  `bytes`），并追加一条由模块路径生成的 `CLI_USE_NDJSON` hint（`argv: ["w2x", <path...>, "--format", "ndjson"]`）。
  被截断的数组绝不会作为成功结果输出。
- NDJSON：`start` → 每个 item 一帧 → `end`；成功 end 的 `meta` 为 `{count, partial:false,
  itemStreamComplete:true}`。
- text：逐项渲染；`Collection.EmptyText` 在零 item 时输出；外层 warnings/hints 以 `Warning [CODE]` /
  `Hint [CODE]` 行跟在最后。
- 单 item 上限（`Module.MaxItemBytes`，`status/list` 为 256 KiB）在**所有**格式下生效：JSON/NDJSON 计量
  canonical JSON 字节，text 计量渲染文本字节。超限返回 `CLI_ITEM_LIMIT_EXCEEDED`（usage / exit 2），不提供
  NDJSON hint（换格式修不好单个 item）；NDJSON 已输出 start/items 时以 failed end +
  `failurePhase: "validation"` 收尾，`count` 不包含被拒 item。
- `--pretty` 仍然只对 JSON 有效。

## 6. `list` 的枚举、排序与损坏隔离

- 枚举只读 `sessions/<uuid>/session.json`（`Repository.ListStates`，按 UUID 升序），随后逐个交叉校验
  `names/<name>.json`。
- 排序在**探测之前**完成：先 session name、再不可变 UUID 升序。并发探测按各自下标写回，完成顺序不影响输出。
  读不出 name 的损坏条目 name 视为空串参与排序，仍保持确定性。
- 单个条目损坏（非法 JSON、schema 不符、目录名非法、name 记录缺失/指向别的 UUID）只把该条变成错误 item：
  `{session:{id,name}, error:{category,code,message,details}, warnings:[], hints:[]}`，命令仍然 exit 0。
  只有状态根本身不可读才让整条命令失败。
- `list` 对 running Session 用 summary scope 并行探测：最多 8 个并发、每 item 2s、整个 probe 阶段 5s。
  到总预算后不再开始新探测，未完成的 item 得到 `timeout` 健康而不是被删掉。stopped 不发任何网络请求。
- 空列表是 exit 0 的完整结果，并返回**不带 argv** 的 `SESSION_CREATE_FIRST`：session name 无法推断，
  放 `<name>` 占位符等于伪造一条不可执行命令。

## 7. 错误

| code                                                                             | 退出 | 场景                                              |
| -------------------------------------------------------------------------------- | ---- | ------------------------------------------------- |
| `SESSION_TARGET_REQUIRED` / `SESSION_SELECTOR_INVALID`                            | 1 / 2 | 没有目标来源 / selector 非法（含 `W2X_SESSION`）   |
| `SESSION_NOT_FOUND`                                                              | 1    | selector 解析不到 state 或 name 记录               |
| `SESSION_ALREADY_KILLED` / `SESSION_KILL_IN_PROGRESS`                             | 1    | UUID 只命中 completed / 未完成的 kill 回执（生产装配使用真实 `killstore`） |
| `SESSION_CREATION_IN_PROGRESS`                                                   | 1    | name 已 reserved，初始 state 未发布                |
| `SESSION_NAME_INDEX_CORRUPT`                                                     | 1（list 内为 item 错误） | name 索引与 state 交叉校验失败        |
| `SESSION_WORKSPACE_BINDING_CORRUPT`                                              | 1    | attachment 与目标 state 不一致 |
| `SESSION_ATTACHMENT_RECOVERY_REQUIRED`                                           | 1（list 为 outer warning + item 投影） | 该 Session 的 attachment 事务未收敛或快照不稳定；只读路径不 reconcile |
| `SESSION_STATE_SCHEMA_INVALID` / `SESSION_STATE_IO_FAILED`                        | 1（list 内为 item 错误） | state 不可信 / 读取失败              |
| `CLI_FORMAT_UNSUPPORTED`                                                         | 2    | `status --format ndjson`                          |
| `CLI_JSON_LIMIT_EXCEEDED` / `CLI_ITEM_LIMIT_EXCEEDED`                             | 2    | 聚合超限 / 单 item 超限                            |
| `CLI_COMMAND_CANCELLED`                                                          | 1    | 父 context 取消（探测中取消不会改写成 health）     |

## 8. 查询约束

1. **没有 Collector**：不提供 Collector 健康项与相关 probe；health 只描述
   Whistle 与本工具的关系。
2. **只读 attachment 快照**：查询复用 `workspace.Discovery` 的只读观察（epoch/journal 稳定窗口），
   pending journal 时把受影响的 Session 投影成 `recovery-required/pending-transaction`，列表外层给
   `SESSION_ATTACHMENT_RECOVERY_REQUIRED`；`status` 对该 Session 返回 exit 1 的同一错误码。查询不
   reconcile、不获取 mutation 锁、不写 epoch/journal，也不做逐条 forward binding 校验（那是 mutation
   事务的不变量）。
3. **creationCommit 与 recording 已接入**：running + marker 时投影 marker 并添加
   `SESSION_AUTO_ATTACH_PENDING` warning 与 `session new <name>` hint；running + open Round 时投影
   `recording` 并添加 `SESSION_ACTIVE_ROUND` warning。`record stop` 尚未注册，因此该 warning 对应的 hint
   只给文字说明，不伪造 argv。
4. **不做孤儿 storage 扫描**：`list` 不读 Whistle custom_dirs，不报告孤儿 storage 数量。
   这不是“孤儿不存在”的断言。
5. **plugin 漂移不带 plugin 名**：drift 复用 `proc.CapabilityGaps` 的稳定 code，因此
   `PLUGIN_POLICY_MISMATCH` 只有 `reason`，不附具体 plugin protocol。
6. **保守的 hint**：healthy running 不给 hint；identity mismatch / metadata drift /
   needs-recovery 只给 warning 或纯诊断 hint，不猜可执行恢复命令；没有 operator rename/attach 命令时也不生成
   其 argv。
7. **list 的 outer 通道**：空列表 next-step 与 attachment pending 的
   `SESSION_ATTACHMENT_RECOVERY_REQUIRED`；孤儿 storage 扫描仍未实现。
8. **`status --wait` 尚未实现**（ADR 0016），本文描述的都是单次快照语义。

## 9. 验证边界

- 单测覆盖：框架三格式/两种超限/空集合/hint argv parser round-trip/观察 stream 不变；status 的各 lifecycle
  投影、健康探测的 unreachable/timeout/identity-mismatch/metadata-drift/capability-drift/LAN-drift/
  control-incompatible 分支、NDJSON 拒绝、目标解析各分支与 kill 回执分支（用法与 `start/stop` 共用同一个
  真实 `killstore`，生产装配另有一条“先写 completed 回执、再用生产 `DefaultDeps` 读回”的断言）；list 的排序、单条损坏、
  name 索引损坏、空列表、超时保留条目与只读断言（state/name 字节不变、未创建锁目录）。
- 生产装配单测用真实 `DefaultDeps`（临时 HOME）断言 query 依赖齐全（含真实 `workspace.Discovery`
  作为 ambient 目标端口与只读 attachment 快照端口），并实际跑一次空 `list` 与 `status <不存在>`。
- attachment 相关单测：pending journal 时 status 返回 `SESSION_ATTACHMENT_RECOVERY_REQUIRED`、无关事务不影响
  本次查询、list 只把受影响条目投影成 `recovery-required` 并给 outer warning、marker 的
  `creationCommit`/`SESSION_AUTO_ATTACH_PENDING`/`session new` hint 投影。
- `//go:build integration` 的 `TestIntegrationSessionListStatus` 需要真实 Whistle 2.10.9 与可执行的
  `/bin/ps`；受限沙箱里 `requireProcessTable` 会 skip，由宿主机执行。