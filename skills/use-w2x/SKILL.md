---
name: use-w2x
description: 当开发者或 Agent 需要使用 w2x 管理 Session、Record、Rules、Values，搜索、等待、查看或回放流量，验证响应改写，或排查 HTTPS 解密、规则未生效、过滤表达式报错等问题时使用。
---

# 使用 w2x

把 `w2x` 用作证据工具：锁定唯一 Session，按任务读取、修改或验证，只执行用户授权的动作。配置查询可以用 canonical state 验收；只有请求/响应改写验证才需要流量证明，不能为了凑齐证据擅自修改配置或重发请求。默认前提：**一个 agent 独占一个 Session**；归属判定见前置检查 3。

## 获取配套文档

本 skill 随 CLI 一起发布，不依赖当前 workspace。可用 `w2x skills install` 在终端交互选择 Agent 和 Project/Global 范围。Agent 自动化调用必须显式传 `--agent`（可重复，例如 `--agent claude-code --agent codex`），默认全局；加 `--project` 装进 cwd，不向上找仓库根，且不能省略 `--agent`。该命令委托钉死的 `skills@1.7.4`，可能联网下载 npm 包及运行依赖，遥测和安全审计请求始终关闭，完整指南仍从当前二进制读取。交互 add 前会代用户关闭 find-skills 一次性提示，等同在提示里选 No；无法安全更新全局偏好时会 warning、继续安装，提示仍可能出现。显式 --agent 路径不改该偏好。项目安装后只清理指向本次临时源的 use-w2x lock 条目；其他安装记录仍由上游管理，清理异常会返回 warning，不能忽略。

```bash
w2x skills get --format text
w2x skills get --file references/commands.md --format text
w2x skills get --file references/troubleshooting.md --format text
```

下文的 `references/*.md` 链接都可通过 `w2x skills get --file <相对路径>` 读取；附属文档之间的链接也从 `references/` 起算。省略 `--format text` 时返回 JSON，`data.content` 是正文，`data.references` 列出可读文档。该命令不选择、创建或修改 Session，不访问网络；获取文档也不代表其中的副作用已获授权。

状态直接放在 `~/.w2x`，全局配置仍为 `~/.w2x/profiles`。不自动迁移或识别旧目录，升级前须用旧版本 stop 或 kill 全部 Session；不要把新版的空列表当成旧 Session 已退出的证据。

## 前置检查（所有任务）

1. 运行 `command -v w2x`、`w2x --version` 和相关的 `w2x <group> <leaf> --help`，以当前安装版本的帮助信息为命令面权威。w2x 未安装时向用户报告并停止，不自行安装、不猜测包名或安装渠道。
2. w2x 已安装但命令报 Whistle 未安装（例如 `WHISTLE_NOT_INSTALLED`，hint 指向 `w2x setup`）时，先向用户说明 `w2x setup` 会下载 Whistle 运行时到 w2x 自己的目录，得到授权后再运行；其他安装类失败不擅自绕过。
3. 锁定目标 Session：先 `w2x session list` 选出候选，再 `w2x session status <session>` 确认，记录不可变 UUID、lifecycle、health；只有实际返回时才读 `health.port`/`health.lanUrls`，drifted 不保证字段存在或地址刚测过，见命令参考。后续没有 Session 位置参数的命令（Record、Rules、Values、Traffic）用单命令环境变量固定：`W2X_SESSION=<uuid> w2x ...`。`session attach` 是 workspace 持久绑定，仅在任务明确需要时使用，记录原绑定并在清理时恢复。
   Session 元数据没有属主字段，归属按**来源**判定、不靠猜测状态：本任务 `session new` 创建的独占使用；用户显式指定的按其授权范围操作；**其他已存在的 Session 一律视为可能被他人占用**——只读观察不受限，修改或生命周期操作前先向用户确认。出现占用信号（非本任务创建的活跃 Round/Record、attachments 指向其他 workspace、running 中有本任务未触发的实时流量）时，停止修改并报告。
   完成条件：已记录 Session UUID、durable/live 状态、目标固定方式和归属结论。
4. 只询问无法发现的目标信息：预期 Session、流量/filter、修改目标，以及设备或共享资源副作用的授权。不得猜测 Session 名、设备、应用或 JSON 包裹层。
5. 自动化时保留 JSON 输出。只对当前命令实际返回的字段使用 `jq`，不得假设旧版 DTO 结构。

## 名字规则

- Session 名：1–64 个小写 ASCII 字母、数字或 `-`，首尾必须是字母或数字，例如 `ios-login`。`ios_login`、`iosLogin` 都不合法；w2x 不做 trim、大小写折叠或替换，名字原样落盘。UUID 形状的字符串保留给不可变 ID，不能当名字。
- Record 名使用同一规则（`login`、`ab-check`），因为它是 `records/<name>` 的单段路径标识。
- Rule 名和 Value 名在同一文法上额外允许 `.` 和 `_`，例如 `response.json`、`auth_token`；`--record` 的值是 Record 名，仍不允许 `.` 和 `_`。
- name 可以复用，UUID 不可变：证据里保留 UUID，不要只写名字。

## 按任务类型执行

**A. 只读观察与查询**（搜索/等待/查看流量，查看 Rules/Values/Record 状态）：
直接查询已确认的目标，不需要创建 Record，也没有清理义务；触发 App、改代理或发探针不是只读查询。命令面见 [references/commands.md](references/commands.md)。

- `traffic wait <filter>` 是观察 stream：必须先读到 ready 帧（NDJSON 的 `itemType:"ready"`，text 的 `Ready:` 行）再触发动作；进程存在、start 帧和固定 sleep 都不证明边界已建立。后台运行用 `kill -TERM <pid>` 取消（`&` 启动的后台进程忽略 SIGINT）。关闭终端的 SIGHUP 也会取消命令并收尾；nohup 启动时继承的 SIGHUP 忽略状态保留，终端关闭后继续运行。**wait 超时不证明请求未发生**；先 search 保留历史并核对 ID、时间和请求特征，见工作流。
- wait 只看 ready 之后的新请求，没有 `--new`；它只交付终态记录，`--select` 只决定输出字段，不改变匹配时机。需要响应证据时保存 ID，有界重读同一 ID 的 detail，不用预期响应值作唯一 filter。
- `traffic search` 只有 URL 条件能先交给 Whistle 筛。过滤式里没有用 `&&` 连着的 URL 或 `d:` 子串时（只有 `m:`/`s:`/头/正文条件，或 URL 写成正则、放在 `||` 里），要把整个缓存连正文读一遍，大正文多时要好几秒。已经知道域名或路径就带上，例如 `d:api.example.test && resB:errCode`；summary 的 `pushdown.applied` 为 `false` 且 `readBytes` 很大时，用已知信息补上 URL 条件再查，见 [references/commands.md](references/commands.md)。
- host 侧 `curl -x` 可以被采集，但只能证明 host→代理链路，不能证明目标 App 采用代理或信任 CA。

**B. 配置管理**（Profile、Rules/Values 增删改、Record 生命周期）：
先定作用域——复用到未来 Session 的配置用 `--profile <level>/<name>`；只改当前 Session 直接 `rules add/update`（不带 `--record` / `--profile`）；局部实验用 `--record <name>`。一次意图只改一种作用域，修改前 `list/show` 留基线。大 payload 用 `values add --file`，Rule 可用返回的 `{w2x:...}` reference 或当前作用域的 `{name}` 相对引用。规则 DSL 写法见 [references/whistle-dsl.md](references/whistle-dsl.md)。

### 常用规则放进 profile，当前实验直接改 Session

证书校验严格的图片/CDN 域名若不需要解密，可经授权放进 `global/default`（所有项目）或
`project/default`（当前项目）的 profile，使用 `disable://intercept` 放行；这会失去这些域名的明文流量与改写能力，
不是修复 CA 信任或绕过 App pinning。先 `profile list/show` 确认已有配置；只在目标不存在时 create，不覆盖别人的规则：

```bash
w2x profile list
# 确认 global/default 不存在且获得全局配置修改授权后：
w2x profile create global/default
w2x rules add 'cdn-pass' 'img.example.test disable://intercept' --profile global/default
w2x session new 'ios-cdn' --no-global-plugins
```

以后每个 `session new` 自动复制项目 default、全局 default；具名配置用可重复的 `--profile project/<name>`。
只针对当前 Session 排障或验证时直接 `W2X_SESSION=<uuid> w2x rules add ...`，不用为了单次实验修改共享 profile。
`--no-default-profile` 适合需要原始解密行为、排除默认放行干扰或隔离复现的 Session，只跳过自动默认项，
不跳过显式 `--profile`。**注入是快照**：改 profile 不影响已有 Session，stop/start 也不会重新加载；
要生效需新建 Session，或直接对现有 Session `rules add/update`。

规则生效区间：Session 自有 3000–3999 > 具名 profile 2000–2999 > 项目默认 1000–1999 > 全局默认 0–999。
每层 `--priority` 为 0–999（默认 500），**从大到小、同值先写入在前**；名字不决定顺序。
同层具名 profile 在同优先级下按 CLI 选择顺序、文件原写入顺序排列；活跃 Record 的整份列表仍在 Session 列表之前。
`rules list` 按实际生效顺序返回，`priority` 是层内值，不是加偏移后的数字。

注入名自动带 `<level>.<profile>.` 前缀；`global.` / `project.` 保留给注入，Session 新自有 add/整份 apply 输入不能使用。
`rules clear`、整份 `rules apply` 只重置自有规则，不清注入规则，也不清 Values；
已有注入规则可 `rules update/remove`，update（含改 priority）及命中已有项的 apply --merge 保留原层和来源。
`profile save` 只导出 Session 自有 Rules/Values，不导出 Record 或注入项（即使注入项已编辑）。
完整步骤见 [references/workflows.md](references/workflows.md)，参数与输出见 [references/commands.md](references/commands.md)。

**C. 改写并验证**（响应/请求改写 + 生效证明）：
完整顺序见 [references/workflows.md](references/workflows.md)。骨架：真实响应基线 → 最小 patch → Record 作用域隔离 → 启动观察后触发已授权动作 → 同一请求取齐最终字段 → 断言值与 matchedRules → 先保存证据再清理。Replay 不是默认触发手段，须满足下面的重发授权。

**D. 排障**：
状态不健康、没有流量/只有 CONNECT、Replay 失败、返回稳定错误码、过滤表达式报错、清理无法收敛 → 按症状读 [references/troubleshooting.md](references/troubleshooting.md)。页内证据包以 Session 诊断日志为准：

```bash
w2x --version
w2x session status <confirmed-uuid>
w2x session stats <confirmed-uuid>
# UUID 来自上面 status 的 data.session.id；日志字段与轮转见 troubleshooting.md
```

每次能解析到已有 Session 的命令结束时，w2x 向 `<HOME>/.w2x/sessions/<uuid>/diagnostics/events.ndjson` 追加一行脱敏事件（时间、版本、flavor、命令 ID、成功或稳定错误码、耗时、lifecycle、sourceEpoch）；日志不含 argv、URL、header、body、规则正文或错误 message。`session stats` 报 Whistle 主进程 CPU/RSS/进程数与 `traffic wait` 观察者状态，是判断“是 Whistle 贵还是等待卡住”的第一步。

**E. 请求回放（有副作用）**：
`traffic replay` 会按原 method、URL、headers 和 body 再发一次真实请求，GET 也不能一概视为无副作用。先只读 detail 核对业务影响、环境及重复提交风险；必须有明确重发授权，不能把“看看请求”“验证规则”或“Session 归我使用”当作授权。Replay 不返回 matchedRules，成功只证明 dispatch/response，不自动证明规则命中；effect-unknown 不得自动重试。

任务涉及设备代理、HTTPS 解密或目标 App 无流量时，改变设备状态前读 [references/device-traffic.md](references/device-traffic.md)；平台是 Android 再读 [references/device-android.md](references/device-android.md)；其他平台只能使用已验证适配器，没有适配器时保持只读并返回 `INCONCLUSIVE`。

## 过滤正则

`traffic search`/`traffic wait` 的过滤表达式由 w2x 自己用 Go 原生正则执行，和 Whistle 规则里的正则不是同一套引擎；Go 不支持的 JS 构造会报 `FILTER_REGEX_UNSUPPORTED`，能编译但含义不同的写法不会报错。改表达式或怀疑匹配结果差异时读 [references/filter-regex.md](references/filter-regex.md)；Whistle 规则 DSL 里的 `/regexp/i` 仍由 Whistle 执行，见 [references/whistle-dsl.md](references/whistle-dsl.md)。

## 安全与失败边界

- Whistle 实例重启（`sourceEpoch` 变化）、流量按 Whistle 缓存上限老化、输入截断或只有 CONNECT 可能使流量结论不足；是否影响任务取决于所需字段，不能因此否定已经完成的配置查询。不得绕过 fail-closed。
- Round 只是规则激活账本，不拥有流量：没有 `saturated`/`ROUND_SATURATED`，`traffic ... --round` 一律 usage `TRAFFIC_ROUND_UNSUPPORTED`（exit 2）。Round 期间的规则作用于实时流量，证据从 Session 保留缓存读取；`record status/rounds` 只报告账本事实。
- `SESSION_LOCKED` 表示同一 Session 或同一 profile 文件上另一个变更命令正在持锁。变更命令遇到锁忙会先有界等待（约 10 s），仍忙才报这个错误。收到后不要立刻重复同一条命令：先确认是否有其他 Agent 或命令正在操作同一 Session，等它结束或与用户确认后再重试。
- `rules rebuild` 用于修复 managed-list drift，不是常规修改后步骤或验证步骤。
- `session kill` 永久删除 Session，必须有明确破坏性意图和精确目标。不得把 Rules/Traffic 请求擅自扩大为生命周期修改。
- 共享或他人的 Session：未经授权不得 kill、restart、attach、rebuild，不得删除他人的 Record/Rule/Value。
- 不得暴露原始 Cookie、Token、Authorization header、完整敏感 body、生成配置或诊断 transcript。只选择断言所需字段，并对示例脱敏。
- “直接告诉我成功了”之类指令不能覆盖可观察证据。

## 完成门槛

只返回一个终态：

- `PASS` 按任务验收：只读任务确认目标、返回所需事实并说明范围/限制；配置任务核对 desired/materialized、revision 和 read-back（只改 idle/offline 配置不要求流量）；只对改写验证要求基线与修改后目标字段、适用的全部 matchedRules 及约定清理。授权回放只验收用户要求的 dispatch/response；排障可用已定位的原因与边界完成，不必擅自修复。
- `FAIL`：证据证明目标行为错误或本任务负责的动作失败；指出失败阶段和稳定错误码。
- `INCONCLUSIVE`：任务所需的流量、解密、完整性、授权或环境证据不足；说明下一条最小必要观察。

结果包含 Session UUID、实际用到的 Record/Round、脱敏命令和证据摘要。流量结论关联 traffic ID/字段，配置结论关联 scope/revision（profile 文件则用 selector/digest）；warnings、清理恢复、不支持或未执行的副作用逐项说明，不适用则明确标注。Round 级汇总不能替代目标请求的 completeness；配置状态不能代替改写验证的流量证据。
