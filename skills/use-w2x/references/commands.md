# w2x 命令与作用域速查

以当前安装版本的 `--help` 为权威。本文件只记录容易误用的稳定关系，不替代完整 CLI 帮助。

## 获取 skill

```bash
w2x skills get                               # JSON：正文与附属文档路径
w2x skills get --format text                 # 只输出 SKILL.md 正文
w2x skills get --file references/workflows.md --format text
w2x skills install --agent claude-code --agent codex # 自动化必须显式选 Agent，默认全局
w2x skills install --project --agent codex          # 项目级：只认 cwd，不找仓库根
```

项目安装成功后只删除指向本次临时源的 `skills-lock.json` 中 `use-w2x` 条目，不动其他条目或全局 lock。
若回执带 `SKILL_PROJECT_LOCK_CLEANUP_WARNING`，安装本身已成功，但 lock 清理未确认；按 `details.reason`
检查当前项目的 lock，不要自动删整个文件或重装其他 skill。

文档与当前安装的 CLI 同包发布，离线可读；无需 Session，不写入 Agent 配置。只接受 `SKILL.md` 和 `references/` 下的 Markdown 相对路径：`..`、反斜杠、空段等路径按 `SKILL_FILE_INVALID` 拒绝（usage，exit 2），不在嵌入清单里的文档按 `SKILL_READ_FAILED` 拒绝（operational，exit 1）。`data.references` 是当前产物可读的全部 reference，按字典序排列，可以直接作为下一次 `--file` 的候选。

## 安装 Whistle 运行时

```bash
w2x setup
w2x setup --format text
```

`setup` 把版本矩阵内的 Whistle（首版 2.10.9 + starting 8.0.3）装进 w2x 私有目录，然后报告最终解析到的安装：`data.whistle.version/source/packageRoot/cliEntry` 与 `data.node`。它不启动 Whistle、不创建 Session、不写全局 npm prefix、不改 PATH、不动用户已有的 `w2` 与 `~/.WhistleAppData`；Node 必须已经在 PATH 上。私有目录里已有通过校验的安装时返回 `changed:false`。

其他命令报 `WHISTLE_NOT_INSTALLED`、`WHISTLE_VERSION_UNSUPPORTED` 时 hint 指向 `setup`；解析顺序是私有目录里支持矩阵内的版本 → PATH 上版本在矩阵内的 `w2` → 失败，找到候选但元数据或版本不符时直接失败，不静默换一个运行时。安装失败是 `WHISTLE_INSTALL_FAILED`（`details.stage` 指向 prepare/npm-not-found/npm-ci/verify/rename）；不要手工改私有目录或换成不受支持的版本绕过校验。

## 目标解析

- 选择目标的顺序是：`session list` 选出候选，`session status <session>` 确认并记录 UUID，之后用单命令环境变量固定，例如 `W2X_SESSION=<uuid> w2x record list`。
- `session start/stop/status/stats` 接受可选的位置 selector，`session attach`/`kill` 必须显式给目标；解析顺序是位置 selector、`W2X_SESSION`、最近 workspace attachment。
- Record、Rules、Values 和 Traffic 命令不接受 `--session`（rules/values 的 `--profile` 完全跳过 Session，见下文）；其他调用按 `W2X_SESSION`、最近 workspace attachment 的顺序解析。隐式解析只适合已确认的目标，不能作为选择目标的依据。
- `session attach <name-or-uuid>` 绑定当前 workspace；`session detach` 删除最近的绑定。attach 是持久修改，清理时按原状态恢复。
- 修改前立即运行 `session status`。name 可以复用，因此证据中应保留不可变 UUID。
- 名字文法见 SKILL.md 的「名字规则」：Session/Record 名是 1–64 个小写字母、数字或 `-`，Rule/Value 名还允许 `.` 和 `_`。

## 生命周期

```bash
w2x session new <name> [--port <port>] [--req-cache-size <count>] [--plugin <name> ...] [--no-global-plugins] [--profile <selector> ...] [--no-default-profile]
w2x session start [name-or-uuid] [--port <port>] [--rebuild-rules]
w2x session stop [name-or-uuid]
w2x session status [name-or-uuid]
w2x session stats [name-or-uuid]
w2x session list
w2x session attach <name-or-uuid>
w2x session detach
w2x session kill <name-or-uuid> [--force]
```

`session new` 只在实例端到端验证通过后才报成功；`--port` 省略时分配一个空闲端口。`--req-cache-size` 是 Whistle 请求缓存条数阈值，默认 3000，范围 600–10000。`--plugin` 可重复，只允许显式列出的全局插件；`--no-global-plugins` 关闭全部全局与开发插件，两者互斥。

`session new --profile <selector>` 可重复，按命令行顺序选择；selector 为裸名或 `project/<name>` / `global/<name>`，两级同名须写全。随后自动注入项目 default、全局 default，`--no-default-profile` 跳过这两项；显式与自动选择重复是 usage 错误。所有内容启动前校验，注入是快照，修改源文件不改变已有 Session。`session status` 的 `durable.profiles`（无注入时省略）给出创建快照的 `level/name/layer/path/digest`，按解析顺序排列；不是当前文件内容或健康证明。

`start` 在同一个不可变 storage 上重启，默认先尝试上次的端口，被占用才换一个并给出 `SESSION_PORT_CHANGED`；显式 `--port` 被占用是 `SESSION_PORT_IN_USE`，不会被替换。`--rebuild-rules` 只对 stopped Session 生效，用本地 canonical revision 覆盖 drift 的 w2x-owned managed lists。

`stats` 是只读性能快照：隔 1 s 采两次进程表，报告 Whistle 主进程 PID、进程数（含 pfork 子孙）、CPU
窗口占用与 RSS，以及当前 `traffic wait` 观察者的计数与 alive/gone/corrupt。Session 必须 running（否则
`SESSION_NOT_RUNNING`/`SESSION_BUSY`/`SESSION_NEEDS_RECOVERY`），命令约等 1 s；它不修规则、不清理
gone 的状态文件（那属于 `session kill`）。CPU/RSS/进程数采样仍执行 `/bin/ps`，
不因 darwin 身份和停止进程表改用 sysctl 而摆脱 ps 依赖。每次 ps 采样超时仍是 2 s，之后发 SIGKILL
并最多再等 150 ms；ps 卡住会返回 `SESSION_STATS_UNAVAILABLE`（exit 1），不再无限等待，可能遗留
一个无法回收的 ps 直到自己结束。第二次采样才超时时，总耗时还包含前面的 1 s 窗口；不要反复另起
CLI 重试造成 ps 堆积。这不改变 Whistle 启动/停止命令必须等明确收尾的约束。

`stop` 保留 storage、rules、environment、attachments 和 diagnostics；`kill` 是永久删除。
主进程已不在时，两者仍照常收敛，`SESSION_PROCESS_ALREADY_GONE` 提醒 Whistle 子进程可能继续运行
到心跳超时（约 40 秒），不会追踪或等待孤儿。kill warning 的可选
`details.previousProcessResidualReasonCodes` 只读删除前持久化的 process residual，不是新扫描结果。
成功不证明所有子进程都已退出。

new/start、stop/kill 与 traffic 开始前的 running 健康检查会统一重读暂时失败的进程身份：仅
`timeout`/`io-failed`，最多 3 次，固定 200 ms 退避、总上限 12.4 s，并服从当前阶段更短预算；
darwin 身份通过进程内 sysctl 读取，无子命令 2 s 超时，秒级 `darwin-ps-v1` token 保持兼容；
停止进程表也改用 `kern.proc.all`，只取 PID/PPID。Linux 实现不变。权限/解析/未知 scheme 不重试，用尽仍按 unknown 拒绝，不因此重复发信号。
`API_PID_NOT_LIVE`、`main-exit-unconfirmed` 或 kill 的 `STOP_INCOMPLETE` 都不是超时专用原因码；
不要据此断言 Session 已死，也不要按命令行模式杀进程。
kill 在 `SESSION_KILL_INCOMPLETE` / `pendingStep:process` 下附加 `details.residuals`，字段与
`SESSION_STOP_INCOMPLETE` 相同（kind/reasonCode，已知时带 pid/path）。先看本次具体原因；空数组
只说明本次没有底层 Stop 诊断，不是无残留或进程已死的证明。



live endpoint 只从当前 status 实际返回的 `health.port` / `health.lanUrls` 读取，不从可能为 null 的 `durable.currentRun` 猜端口。`drifted` 的这些字段可能缺失；version/bind-host 等 drift 也可能只带 durable LAN snapshot，不能当作刚测过的设备可达地址。仅 `LAN_URLS_CHANGED` 分支明确带本轮重测地址，仍须在设备侧验证。`unreachable`/`timeout`/`not-probed` 不能提供当前 endpoint 证明。

## Records

```bash
w2x record create <name>   # 别名：w2x record new <name>
w2x record list
w2x record status <name>
w2x record rounds <name>
w2x record start <name>
w2x record stop <name>
w2x record abort <name>
w2x record remove <name> [--force]
```

同一个 Record 定义可以反复 start，每次 start 都创建新的 Round。只有 idle Record 可以删除；存在历史时需要 `--force`，但即使带 `--force` 也不能删除 running Record。

Round 只是规则激活账本，不拥有流量。**Round 信息只能从 `record status`/`record rounds` 读取**（`activeRound`/`lastRound`、phase、revision），没有别的命令能按 Round 查流量：四个 traffic leaf 注册 `--round` 只为了明确拒绝，报 `TRAFFIC_ROUND_UNSUPPORTED`（usage，exit 2）。Round 期间的规则照样作用于实时流量，证据从 Session 保留的 Whistle 缓存读取。

stop/abort 中断后重试原命令；已有终态时会沿用账本事实、补齐历史计数后清指针。kill 也能续接该窗口，不改写 cleanup/cause。不要因看到终态就认定收尾已结束；有历史的 Record 仍须 `--force` 才能删除。

账本不是流量备份：流量只存在于 Whistle 的保留缓存，会按 `--req-cache-size` 老化。`record status/rounds` 在 session stop 后仍可读，但不能从中还原请求正文、headers 或 `matchedRules`；这些必须在仍然保留时用 `traffic search/detail` 取走。

## Rules 与 Values

不带 `--record` / `--profile` 时，Rules/Values 属于 Session；带 `--record <name>` 时属于该 Record。共享 Session 上的临时或可重复实验优先使用 Record 作用域。

```bash
w2x rules apply <json-file> [--merge] [--record <name> | --profile <level>/<name>]
w2x rules add <name> '<完整 Whistle DSL block>' [--priority <0-999>] [--record <name> | --profile <level>/<name>]
w2x rules update <name> '<完整 Whistle DSL block>' [--priority <0-999>] [--record <name> | --profile <level>/<name>]
w2x rules remove <name> [--record <name> | --profile <level>/<name>]
w2x rules list [--record <name> | --profile <level>/<name>]
w2x rules show <name> [--record <name> | --profile <level>/<name>]
w2x rules clear [--record <name> | --profile <level>/<name>]
w2x rules reset --record <name>
w2x rules rebuild

w2x values add <name> [<value> | --file <path>] [--record <name> | --profile <level>/<name>]
w2x values update <name> [<value> | --file <path>] [--record <name> | --profile <level>/<name>]
w2x values list [--record <name> | --profile <level>/<name>]
w2x values show <name> [--record <name> | --profile <level>/<name>]
w2x values remove <name> [--record <name> | --profile <level>/<name>]
```

规则按「优先级降序、同优先级写入序号升序」生效，不按名字排序。`rules add --priority <0-999>`
省略为 500；`rules update` 不带 `--priority` 保留原优先级，更新始终保留原写入序号，不支持改名。
越界或非整数返回 usage（exit 2）。Record 整份列表仍高于 Session，不跨列表比较相对优先级。
`rules list/show` 为 dataVersion 2，返回完整正文、`priority`（相对值）和 `layer`；
list 按实际生效顺序输出。Session 列表的层依次是 `session`（3000–3999）、`profile`（2000–2999）、
`project-default`（1000–1999）、`global-default`（0–999），注入项另有完整 selector 的 `profile` 字段。
同层先比较 priority，再按写入顺序；多个具名 profile 同优先级时先 CLI 顺序、再原数组顺序。
Record 的 `layer:"record"` 是独立列表，不与上述区间混排。profile 文件编辑结果只有 priority，没有 layer。

`rules apply` 默认替换可编辑规则（Session 只替换自有项，保留注入项；Record/profile 替换整份）：新自有规则取 500，注入项保持原优先级与序号，顺序由 JSON key 顺序决定，重复 key 仍拒绝。
带 `--merge` 时已有规则只覆盖正文，保留优先级与写入位置，新规则按输入顺序追加、优先级 500。
replace 的规则集合、正文、优先级与生效顺序都相同时仍为 no-op；Session/Record 只改顺序也会新增 revision（profile 只改文件，不含 revision）。
删除再 add 同名会排在后来；clear/reset 不回收已用序号。
Session clear 保留注入规则、只删自有项，不清 Values；只剩注入项时 changed:false，list/ruleCount 仍包含它们。
Session 新自有名字不能以 global./project. 开头；merge 只有命中既有注入项时可使用这些名字。
Record 不限制前缀，旧已存名字仍可读取/update/remove；注入规则也可显式 remove。
`rules reset --record` 把活跃 Record 恢复到 Round start 时捕获的规则、优先级和写入位置（保留当前序号高水位，不恢复 Values）。Values 是与 managed Rules 一起嵌入的文件局部 payload，不会修改 Whistle global Values。`{name}` 在 Rule 的 value-key 位置会按当前 scope 展开；全限定 reference 适合明确绑定某一 scope。`changed:false` 只表示没有新 canonical revision，pending reconcile 仍可能写 Whistle。

在线 Rules/Values mutation（含 reset）与 rebuild 在 canonical 提交和 Whistle effect 前复用 `Runtime.EnsureHealthy`：核对 PID/birth、nonce、storage 与能力基线。身份或全局规则禁用时拒绝，不改 revision、不写 Whistle。能力漂移沿用 `SESSION_RUNNING_UNHEALTHY`（`reasonCode: WHISTLE_CAPABILITY_DRIFT`，全局禁用带 `driftCodes: [RULES_DISABLED]`）；物化器的列表优先级能力失败仍为 `WHISTLE_CAPABILITY_UNAVAILABLE`。离线 Session、idle Record 与 profile 编辑不探测运行实例。

`rules reset --record` 的 no-op 仍先收敛 pending 并检查 drift；物化失败后重试同一 desired，不新增 revision。外部改写返回 `MANAGED_RULES_DIRTY`，不覆盖漂移。

使用 `values add/update` 实际返回的 `reference`：

```text
Session: {w2x:session:<value-name>}
Record:  {w2x:record:<record-name>:<value-name>}
```

Rule 示例：

```text
//api.example.test/common resMerge://{w2x:record:ab-check:response.json}
```

## Profiles（Session 外的可复用配置）

```bash
w2x profile create global/default
w2x rules add --profile global/default cdn-pass 'img.example.test disable://intercept' --priority 500
w2x values add --profile global/default mock-user '{}'
w2x rules list --profile global/default
w2x values show --profile global/default mock-user
w2x profile list
w2x profile show global/default
W2X_SESSION=<uuid> w2x profile save project/login
W2X_SESSION=<uuid> w2x profile save project/login --merge
w2x profile remove project/login
```

selector 必须写 `global/<name>` 或 `project/<name>`，名字沿用 Record 文法。rules 的
add/update/remove/clear/apply/list/show 与 values 的 add/update/remove/list/show 支持 `--profile`，
与 `--record` 互斥；rules reset/rebuild 不接受。必须先 create，编辑缺失报 `PROFILE_NOT_FOUND`，
不会自动创建。此模式不读 W2X_SESSION/attachment，不访问 Session、诊断日志或 Whistle，修改不影响已有 Session。

全局目录 `<HOME>/.w2x/profiles/`；项目从当前目录 realpath 向上找最近 `.w2x/profiles/`，跳过 HOME
本身但继续找到根。create/save 没有项目目录时在 cwd 创建，cwd=HOME 则拒绝。remove 只删文件。
读取允许 0644 等只读开放权限，只拒绝 group/other 可写；w2x 发布的新文件仍为 0600。
损坏错误的 hint 指向 `profile remove <level>/<name> --force`：仅对当前用户拥有的安全普通文件绕过内容
损坏/超限，删除后返回 invalid:true、无 digest；链接、目录、group/other 可写或非当前用户所有文件即使
force 也拒绝。默认 remove 不删坏文件，create 遇已有安全普通文件只报 PROFILE_EXISTS（即使损坏）。
文件严格校验（含版本、重复 key、未知字段、权限与符号链接），损坏不能当成空 profile；list 中任一坏
`*.json` 整体失败并给路径，不应手工改 JSON 绕过校验。单条/数量/聚合限额与 Rules/Values 相同，整份
文件读写另限 4 MiB；注入前缀 `<level>.<profile>.` 加规则名不能超过 64 字符。

规则按 priority 降序、同优先级写入顺序展示；update 保留数组位置。apply replace 按 JSON key 顺序、
全取 500，merge 覆盖同名正文但保留 priority/位置、新规则追加。相同内容 `changed:false`，不改文件。
文件锁忙时直接返回可重试的 `SESSION_LOCKED`，文案指向 profile 文件，`reasonCode`/`waitedMs`
说明原因和等待时间；不再把锁忙当作 `PROFILE_IO_FAILED`。等其它写者结束后再重试，不要去修 Session。

profile scope 的结果有 scope/profile/path/digest，不带 revision/updatedAt；规则有 priority、无 layer。
Value 的 digest 是整份 profile 摘要，单值摘要为 valueDigest；reference 是未来注入后的 Session 引用，
不是已生效的证明。profile list 是可收集 stream，show 返回完整规则与 Values，其他 profile leaf 为 unary。

save 正常解析 Session，只导出 Session 自有 Rules/Values，不导出 Record 或注入项；即使注入项已 update，
仍按来源排除，不按名字前缀猜测。导出带 priority/写入顺序，默认替换、缺失创建。
merge 同名规则覆盖正文/priority 但位置不动，新项追加，Values 同名覆盖。session new 的注入参数与 status
快照字段见上文「生命周期」；现有 Session 要采用新内容，需新建 Session 或直接 rules add/update，restart 不重新加载。
不要把保存/编辑成功当成代理效果验证。

## Traffic

```bash
w2x traffic search [filter] [--select <field>...] [--limit <1-500>]
w2x traffic wait <filter> [--select <field>...] [--count <1-500>] [--timeout <duration>]
w2x traffic detail <traffic-id> [--select <field>...]
```

Replay 是有副作用的独立操作，核对业务影响并取得明确重发授权后才执行：

```bash
W2X_SESSION=<uuid> w2x traffic replay <traffic-id> [--select <field>...] [--no-wait]
```

四个 traffic leaf 都读 Session 保留的 Whistle 缓存，都没有可用的 `--round`（传了报 `TRAFFIC_ROUND_UNSUPPORTED`，usage，exit 2）；证据需要在缓存老化前取走。用 wait/detail 而不是 replay 验证 `matchedRules`。

Search/Wait 默认选择 `summary`，detail 默认 `summary/timing/req.headers/res.headers/rules`。Search、Wait、Detail 可选择 `summary`、`url`、`timing`、`req.headers`、`req.body`、`res.headers`、`res.body`、`rules`（输出 JSON 中该字段名为 `matchedRules`，`--select matchedRules` 也被接受为同义写法）。Replay 的范围更窄，只接受 `summary`、`res.headers`、`res.body`，且使用 `--select` 时必须采用默认 wait 模式。

无前缀 filter 匹配 URL。显式条件前缀共八个：`d:`（domain）、`m:`（method）、`s:`（status）、`reqH:`/`resH:`（请求/响应头）、`reqB:`/`resB:`（请求/响应体）、`b:`（`reqB:` 的别名，与 whistle `includeFilter://b:` 同义）。未知前缀报 `FILTER_FIELD_UNKNOWN`，`details.supported` 回显合法列表。wait 只看 ready 之后的新请求，没有 `--new`（传了是 `CLI_UNKNOWN_OPTION`，exit 2）；filter 必填，显式空串是语法错误。

`m:`/`s:` 的非正则 pattern 是**完全相等**，不是子串：`m:post` 不分大小写匹配 POST，`m:get,post` 匹配任一 HTTP method token（RFC 9110 tchar）；`s:500` 匹配 500，`s:5xx` 匹配 500–599，`s:500,502`、`s:4xx,500` 匹配任一项。status 每项必须为三位数字（首位 1–9）或 `Nxx`（N=1–9，x 不分大小写）。逗号列表不接受空项或任何空白，引号 pattern 文法相同；`s:50`、`s:5`、`m:`、`m:get,`、`m:"po st"` 等报 `FILTER_SYNTAX_INVALID`（usage，exit 2），details 带 `field`（`method`/`status`）、`value`、`expected`。method/status 缺失仍判 unknown，`aborted`/`captureError` 等非数字状态也不会匹配 `Nxx`（规范化后为 unknown）。search 与 wait 共用判定，`/正则/` 写法不变；完整说明见 [filter-regex.md](filter-regex.md)。

search 读取量取决于能不能把 URL 条件交给 Whistle 先筛。w2x 从过滤式里用 `&&` 连起来的无前缀 URL 或 `d:` 子串中挑最长的一条交给 Whistle，Whistle 只返回 URL 命中的记录，w2x 再对这些候选完整求值，结果和不交时一样，只是少读。交不了时（summary 的 `pushdown.reason`：`no-url-substring` 只有 `m:`/`s:`/头/正文条件，`regex-pattern` URL 只有正则，`disjunction` 条件在 `||` 里），search 要从 Whistle 读出整个缓存，正文也一起读，耗时主要看缓存里正文的总大小：一万条小正文约 1 s，几百条 1 MiB 级正文要 5 s 以上。按正文、状态码或头查之前，先用已知信息缩小范围：

- 知道接口所在域名或路径时带上，例如 `d:api.example.test && resB:errCode`、`api.example.test/user && s:500`；
- 交给 Whistle 的子串要能写成普通文本，URL 正则和 `||` 里的条件都交不了，能改写成子串就改写；
- summary 里 `pushdown.applied` 为 `false` 且 `readBytes` 很大时，下一次查询先补 URL 条件。

最小只读示例：

```bash
W2X_SESSION='<confirmed-uuid>' w2x session status
W2X_SESSION='<confirmed-uuid>' w2x traffic search 'd:api.example.test' --limit 20 --select summary --select url
W2X_SESSION='<confirmed-uuid>' w2x traffic wait 'api.example.test/common' --count 1 --timeout 30s --select summary --select rules
W2X_SESSION='<confirmed-uuid>' w2x traffic detail 'observed-traffic-id' --select summary --select res.body --select rules
```

wait 是观察 stream：默认 NDJSON、显式 JSON 被拒绝；必须读到 ready 帧（`itemType:"ready"`，text 为 `Ready:` 行）再触发动作，后台运行用 `kill -TERM <pid>` 取消。它只交付终态记录，`--select` 不改变匹配时机；需要响应断言时保存该 ID，按工作流有界重读 detail。timeout 也是 exit 0，不证明请求未发生：超时后先 search 核对保留历史。

默认输出为 JSON；可收集 stream（`search` 等）支持 NDJSON，观察 stream `wait` 默认 NDJSON，unary detail/replay 不支持 NDJSON。text 仅用于人工查看。

Traffic item 的 `metadataIssues` 是不受 select 影响的安全诊断，仅有固定字段名和原因，不带原值；warning 的 `issues` 给匹配项计数，`unattributedCount` 表示没有具体归因的记录数。`metadata-truncated` 也可能是类型或 timing 校验失败，不必然发生字节截断，排查见 troubleshooting。

## 数据源与生命周期约束

使用命令时需遵守以下边界：

- **没有第二份流量缓存。** 流量一律来自 Whistle 自己的保留缓存，按 `--req-cache-size` 老化。
- **没有 Collector，也没有 Collector 健康项。** `session status`/`list` 没有 Collector 字段、generation 或 `COLLECTOR_UNHEALTHY`；`session stats` 直接读本机进程表。诊断日志的 `sourceEpoch` 是 Whistle 运行实例的 incarnation，不是 Collector 代次。
- **`traffic wait` 只看 ready 之后的新请求。** 不接受 `--new`；需要历史用 `traffic search`。后台取消用 `kill -TERM <pid>`，`&` 启动的后台进程忽略 SIGINT。
- **Round 不拥有流量。** 没有 `saturated`/`ROUND_SATURATED`，没有 `ROUND_CAPTURES_RELEASED` 之类读取分支；`--round` 在四个 traffic leaf 上一律 usage `TRAFFIC_ROUND_UNSUPPORTED`。Round 信息只从 `record status`/`record rounds` 读，流量证据在 Whistle 缓存老化前用 `traffic search`/`detail` 取。
- **filter 正则是 Go 原生正则。** 不支持的 JS 构造报 `FILTER_REGEX_UNSUPPORTED`，不退回子串；能编译但含义不同的写法见 [filter-regex.md](filter-regex.md)。
- **锁争用排队并有界等待。** 同一 Session 上并发变更时，后来的命令先有界等待（约 10 s）持锁方结束，仍忙才报 `SESSION_LOCKED`。收到该错误时先确认是否有其他 Agent/命令在操作同一 Session，不要立刻重复同一条命令。
- **创建与恢复入口。** `session status --wait` 仍未注册（传了是 usage 错误）；`session new` 成功后自动 attach 当前 workspace，`--rebuild-rules` 只修 managed-list drift，不是常规步骤。
