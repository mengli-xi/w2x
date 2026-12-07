# Whistle 2.10.9 + starting 8.0.3 进程契约

- 状态：GO1 实现契约，随 `internal/whistle/plan`、`internal/whistle/control`、`internal/whistle/proc` 交付。
- 日期：2026-11-05。
- 支持矩阵：Whistle **2.10.9** / starting **8.0.3**。w2x 不接受其他版本；版本不符直接失败，不发
  `WHISTLE_VERSION_UNTESTED` warning（ADR 0016）。
- 源码核查位置（只读）：
  - `whistle@2.10.9`：`bin/whistle.js`、`index.js`、`lib/config.js`、`lib/index.js`、
    `lib/util/data-server.js`、`lib/rules/util.js`、`lib/plugins/index.js`、`lib/plugins/util.js`、
    `lib/plugins/get-plugins-sync.js`、`biz/webui/cgi-bin/*`。
  - `starting@8.0.3`：`lib/index.js`、`lib/cli.js`、`lib/bootstrap.js`、`lib/util.js`。
- 本文区分源码核查、单元测试与真实 Whistle 集成测试。darwin 身份与停止进程表使用进程内 sysctl；
  `/bin/ps` 的执行权限不再决定生命周期集成测试是否可跑。

## 1. 启动计划

### 1.1 logical storage 与 identity

| 事实 | 验证方式 |
| --- | --- |
| logical storage 为 `w2x-go1-<session-uuid>-<32 位 lowercase hex>`，只作为 `-S` 的逻辑名传给 Whistle。 | 源码核查 + `TestBuildArgvAndStorage` |
| identity nonce 是独立的 32-byte random base64url-without-padding，不与 storage suffix 互相推导。 | `TestBuildRejectsInvalidInputs`、`TestBuildConfigDefaultMode` |
| identity Value key 固定为 `w2x.identity`。 | `TestBuildConfigDefaultMode`、`TestIntegrationManagedWhistleLifecycle`（宿主机） |

storage prefix 固定为 `w2x-go1-`（DESIGN §3.1），所有权证明与删除范围按此格式校验。

### 1.2 固定 argv

```text
start -S <logical-storage> -p <port> -H 0.0.0.0 -M capture -R <req-cache-size>
      --rcPath none --no-prev-options [--no-global-plugins] --config <abs-config.json>
```

- `bin/whistle.js` 在 2.10.9 中声明了 `-S/--storage`、`-p/--port`、`-H/--host`、`-M/--mode`、
  `-R/--reqCacheSize`、`--rcPath`、`--no-prev-options`、`--no-global-plugins`、`--config`。
- `-M capture` 走 `config.js` 的 mode 分支：`capture` 设置 `config.isEnableCapture = true`，
  `get-data.interceptHttpsConnects` 因而为 true。
- `--rcPath none` 在 2.10.9 中仍表示不读取 `~/.whistlerc`；`--no-prev-options` 只禁止 starting
  合并历史 argv，不能替代 rc 隔离。
- disabled plugin 模式额外传 `--no-global-plugins`；Whistle 会把它变成 starting options 的
  `noGlobalPlugins: true`。
- 验证方式：`TestBuildArgvAndStorage`、`TestBuildDisabledModeArgv`。

### 1.3 子进程环境

必须删除继承的 `STARTING_*`、`PFORK_*`、`WHISTLE_MODE`、`WHISTLE_PLUGIN_EXEC_PATH`、
`WHISTLE_PLUGINS_PATH`、`NODE_OPTIONS`、`NODE_PATH`，然后固定：

```text
STARTING_DATA_DIR = <HOME>/.w2x/go-v1/runtime/starting
STARTING_EXEC_PATH = <冻结的 Node 可执行文件>
WHISTLE_PATH = <真实环境下解析出的绝对 Whistle data base>
```

- starting 8.0.3 的 `getDataDir()` 读 `STARTING_DATA_DIR`，并在其下创建 `.startingAppData`。
- `STARTING_EXEC_PATH` 决定 `execCmd` 使用的 Node；`PFORK_EXEC_PATH` 决定 worker Node，因此必须删除。
- 普通变量按调用方环境副本保留；不持久化完整环境。
- 验证方式：`TestBuildSanitizedEnvironment`、`TestBuildEnvironmentRejectsDuplicatesAndMalformedEntries`。

### 1.4 starting metadata / error / config / storage 公式

设 `E = encodeURIComponent(storage)`，`M = <whistle package root>/index.js`：

```text
expectedMain               = M + "#" + E + "#"
metadataFile               = <STARTING_DATA_DIR>/.startingAppData/<encodeURIComponent("#" + E + "#")>
legacyMetadataFallbackFile = <STARTING_DATA_DIR>/.startingAppData/<encodeURIComponent(expectedMain)>
errorFile                  = <STARTING_DATA_DIR>/.startingAppData/error.<encodeURIComponent(expectedMain)>
storageDir                 = <WHISTLE_PATH>/.whistle/custom_dirs/<E>
```

- 源码依据：`bin/whistle.js` 的 `main` 构造为 `index.js` + `#` + `encodeURIComponent(storage)` + `#`；
  starting `getHashIndex/getRunningPath` 只取最后一个 `#... #` 段并再次 `encodeURIComponent`；
  `removeConfig` 同时删除 canonical 与 legacy fallback。
- starting 的 `start` 先写 `_pid` 与 `main`，约 1200ms 后写 `pid` 与 `options`；fresh 实例在握手
  早期可能只有 `_pid`，因此证明同时接受 `pid` / `_pid`。
- `E` 由 `EncodeURIComponent` 生成，逐字节对齐 ECMAScript；Go 标准库没有等价函数。
- 验证方式：`TestBuildPathsMatchStartingFormulas`、`TestEncodeURIComponent`、
  `TestReadStartingMetadataRejectsUnsafeEntries`、`TestReadStartingMetadataRejectsMalformedSchemas`、
  `TestIntegrationManagedWhistleLifecycle`（实际文件断言，宿主机）。

运行时路径落点：

- `STARTING_DATA_DIR` 与 configs 根从 `internal/storage.Paths.RuntimeRoot()` 派生，固定为
  `<HOME>/.w2x/go-v1/runtime/{starting,configs}`。
- generated config 使用 `configs/<candidate-id>.json`（单层），满足
  “绝对 `.json` + spawn 前 write-ahead + 精确删除”的要求。
- w2x 在 `EnsureRuntimeDirs` 中预创建 `starting/.startingAppData`（0700）。starting 自己也会
  `ensureDirSync`，预创建不改变其行为，只是让 spawn 前的 absent 检查与 metadata 读取有确定父目录。

派生文件名的长度上限（plan 层硬约束）：

| 事实 | 处理 |
| --- | --- |
| `metadataFile`、`legacyMetadataFallbackFile`、`errorFile` 的文件名都是单段路径，macOS/Linux 的 NAME_MAX 是 255 字节 | `plan.Validate` 逐项测量 `filepath.Base` 的字节数；任一项超限返回 `*plan.ArtifactNameTooLongError` |
| 超限由 HOME 或 Whistle 安装路径过长引起（私有安装把包根放在 `<HOME>/.w2x/go-v1/runtime` 下） | 对外映射为 `WHISTLE_RUNTIME_PATH_TOO_LONG`（operational / exit 1），details 给出超限条目的稳定标签、实际字节数与上限；hint 指向“换更短 HOME”或“让 PATH 上 2.10.9 的 `w2` 生效” |
| 检查必须在任何副作用之前 | `plan.Build` 末尾即调用 `Validate`，`session new`/`session start` 都在写 config、spawn 之前失败；超限时不会创建 runtime 目录或不写任何 artifact |
| spawn 前的 artifact 检查需要区分“已存在”和“无法检查” | `proc.CheckCandidateArtifactsAbsent` 返回 `*proc.ArtifactPresentError` 或 `*proc.ArtifactInspectError`；调用方分别报 `CANDIDATE_ARTIFACTS_PRESENT` 与 `ARTIFACT_UNREADABLE`，不再把权限/长度等 lstat 失败折叠成“已存在” |

- 验证方式：`TestBuildRejectsArtifactFileNameOverLimit`、`TestBuildAcceptsArtifactFileNamesAtLimit`、
  `TestCheckCandidateArtifactsDistinguishesPresentFromUninspectable`、
  `TestCheckCandidateArtifactsReportsPresentArtifact`、`TestBuildPlanReportsRuntimePathTooLong`、
  `TestPlanForRestartReportsRuntimePathTooLong`、`TestRunReportsRuntimePathTooLong`、
  `TestStartReportsRuntimePathTooLong`。

### 1.5 Generated config

2.10.9 `index.js` 在启动时调用 `loadConfig(options)`，用 `require(path.resolve(config))` 读取
`--config`；`.json` 是数据解析边界，不能省略扩展名。`config.js` 把 `replaceValues` 映射到
`replaceExistValue`，`index.js` 再调用 `rulesUtil.addValues(config.values, ...)`。

允许的 exact key：

```json
{
  "values": { "w2x.identity": "<nonce>" },
  "replaceValues": true,
  "allowMultipleChoice": true,
  "disableAllRules": false,
  "disableAllPlugins": false,
  "allowPluginList": ["<protocol>"]
}
```

- `allowPluginList` 只在 allowlist / disabled 模式出现；`plugins/util.js:excludePlugin` 用
  `config.allowPluginList.indexOf(name) === -1` 排除 plugin，而 `config.js:getPluginList` 会把空数组
  变成 `undefined`，所以 disabled 模式必须使用随机、合法、不可命中的 sentinel protocol。
- 禁止 `host/port/storage/baseDir/dataDirname/rcPath/mode/username/password/plugin path` 等 key；
  builder 在序列化前再次校验 allowlist。
- 验证方式：`TestBuildConfigDefaultMode`、`TestBuildConfigAllowlistAndDisabled`、
  `TestConfigAllowlistRejectsExtraKeys`、`TestValidatePluginSentinel`。

### 1.6 Plugin 输入归并

- 接受 protocol、`whistle.<protocol>`、`@scope/whistle.<protocol>` 三种形式；路径、URL、版本表达式
  与非小写 protocol 直接拒绝。
- protocol-only 与 package form 并存时保留 package identity；同一 protocol 两个不同 package 冲突。
- 结果按 protocol ASCII 升序，与 argv 顺序无关。
- 保留 protocol 集合逐项核对自 2.10.9 `lib/rules/protocols.js` 与 `PROXY_RE`；`http/https/file/...`
  在输入阶段返回 `SESSION_PLUGIN_INVALID`。
- 验证方式：`TestNormalizePlugins`、`TestNormalizePluginsRejectsInvalidForms`。

## 2. Control API

客户端固定 `http://127.0.0.1:<port>`、禁用环境代理与重定向、每请求最多 2s、响应体上限 1 MiB。

| Endpoint | 2.10.9 事实 | 验证方式 |
| --- | --- | --- |
| `GET /cgi-bin/server-info` | `{ec:0, server:{pid, port, version, bip, multiEnv, ...}}`；`util.getServerInfo` 的 `PID` 是当前 Whistle 主进程。 | `TestServerInfoSuccess`、`TestServerInfoRejectsInvalidShapes` |
| `GET /cgi-bin/status` | `{storage, version, name}`；`storage` 是 `config.storage`，在 `config.js` 中已 `encodeURIComponent`；`name` 来自 package.json，为 `whistle`。**没有 `ec` 字段**。 | `TestStatusRequiresWhistleName` |
| `GET /cgi-bin/values/value?key=` | `{value: string|null}`；不存在的 key 返回 `null`。 | `TestIdentityValue` |
| `GET /cgi-bin/get-data?startTime=-1&startSvrLogTime=-3&count=1` | capability 字段来自 `biz/webui/cgi-bin/get-data.js`；`server` 是 `util.getServerInfo`；`plugins` key 形如 `script:`；`disabledPlugins` 的值可能是数字 `1`。`startSvrLogTime=-3` 跳过 server log。 | `TestCapabilitiesFullShape`、`TestCapabilitiesMultiEnv`、`TestCapabilitiesRejectsMissingAndInvalidFields` |
| `POST /cgi-bin/intercept-https-connects` | body `interceptHttpsConnects=1`。 | `TestRepairCapabilityRequests` |
| `POST /cgi-bin/rules/allow-multiple-choice` | body `allowMultipleChoice=1`。 | 同上 |
| `POST /cgi-bin/rules/disable-all-rules` | body `disabledAllRules=0`。 | 同上 |
| `POST /cgi-bin/plugins/disable-all-plugins` | body `disabledAllPlugins=0`。 | 同上 |
| `POST /cgi-bin/plugins/disable-plugin` | body `name=<protocol>&disabled=0`。 | 同上 |
| `GET /cgi-bin/rules/list2` | `''` 是 name 数组；`Default` 可省略正文，其他 name 必须有 string body。 | `TestManagedListMalformedResponses` |
| `GET /cgi-bin/rules/list` | `{ec:0, list:[{name,data,selected?}]}`。 | `TestEnsureManagedListWritesAndReadsBack` |
| `POST /cgi-bin/rules/add` / `select` | add 返回 `{ec:0}`；select 返回 `{ec:0,list:[<selected names>]}`。 | 同上 |

Capability 事实：

- `interceptHttpsConnects` 是 `properties.isEnableCapture()`：`-M capture` 使其为 true；
  `multiEnv` 为 true 时它恒为 false。
- `allowMultipleChoice`、`disabledAllRules`、`disabledAllPlugins` 是 JSON boolean。
- `server.multiEnv` 缺失或 false 表示未启用；`true` 或其他出现的非布尔值都不接受。
- `disabledPlugins` 是独立 map，必须与 registry 分开判断；registry 条目没有 `disabled` 字段。
- registry 条目字段为 `moduleName`、`version`、`path`；不完整的条目被忽略。
- 验证方式：上述 control 测试 + `TestHandshake...` 系列。

Managed list 基线：

```text
name    = w2x-session-managed
content = "* enable://intercept\n"
selected = true
```

它不是 canonical RuleSet，也不通过 `rules list/show` 暴露给用户。**握手只读不写**：它在 capability
之后读一次 managed lists，只校验优先级能力（`backRulesFirst` 必须关闭）。基线与 Session Rules 的物化
由 `internal/config/materialize` 负责（`session new` bootstrap、`session start` 收敛），
见 [config-state.md](../config-state.md)。

### 2.1 HTTP 生命周期与预算

- control 读取接受调用方 `context.Context`，单请求超时不超过 2 秒及父 deadline 的剩余时间；
  caller 取消、timeout、不可达、HTTP/协议/容量错误保留 typed failure，不能将主动取消报告为实例失联。
- adapter 拥有 response body，所有返回路径都关闭它；请求 context/timer 随调用释放。读完或提前
  失败都不遗留 socket/body reader；底层清理不覆盖已确定的主错误。
- capability 修复只在 ownership milestone 之后、当前 candidate 的预算内进行；每个缺失项只发一次，
  随后 read-back。POST 失败或无法证明效果使 candidate 失败并进入既有有界回滚，不当作未发送后
  盲重试，也不凭 ack 发布 running。
- 文件写入、checkpoint、删除等 mutation 的 deadline 是下一步的准入预算。已经开始的步骤必须在
  持有对应锁时等明确完成或确认取消后无后续副作用，不能先释放锁再让后台写入继续。停止与回滚
  的各阶段预算见 [Session start/stop](../session-stop-start.md) 和 [Session new](../session-new.md)。

## 3. 启动握手

顺序与错误分流（`Handshake`）：

1. 轮询 `server-info`；只有拿到合法响应且 `port` 与计划一致才继续。
2. 读 `status`。`storage` 必须等于 `encodeURIComponent(logicalStorage)`；这是 **port ownership
   milestone**。此前任何 4xx、非法 JSON、非 Whistle 响应、端口/存储不匹配都判为 `port-occupied`，
   且不发送任何 POST。连接拒绝、网络错误、5xx 与 timeout 在 deadline 内重试。
3. milestone 之后版本不符 → `version-unsupported`，不再换端口。
4. 读 `values/value?key=w2x.identity`：值不符立即 `identity-mismatch`；值缺失重试到 deadline（按
   `timeout` 处理，避免把“配置尚未生效”误报成 mismatch）。
5. 读 capability；首次不满足时对每个缺失项发送一次 mutation，再重新读取。仍不满足 →
   `capability-unavailable` / `plugin-unavailable`。
6. 读一次 managed lists 做只读 capability 检查：`backRulesFirst` 为 true →
   `capability-unavailable` (`BACK_RULES_FIRST_ENABLED`，ADR 0017 R21)。握手不写任何 list；
   HTTPS 基线与 Session Rules 由 `internal/config/materialize` 写入并 read-back 验证。

验证方式：`TestHandshakeSuccessAndNoWritesBeforeMilestone`、
`TestHandshakePortOccupiedOnNonWhistleListener`、`TestHandshakePortOccupiedOnStorageMismatch`、
`TestHandshakeIdentityMismatch`、`TestHandshakeVersionUnsupported`、
`TestHandshakeRepairsCapabilitiesOnce`、`TestHandshakeCapabilityUnavailableAfterRepair`、
`TestHandshakeMultiEnvFails`、`TestHandshakeAllowlistPluginMissing`、
`TestHandshakeAllowlistPluginPackageMismatch`、`TestHandshakeDisabledModeRejectsGlobalPlugins`、
`TestHandshakeRejectsBackRulesFirst`、`TestHandshakeTimeoutBeforeMilestone`、
`TestHandshakeTimeoutAfterMilestoneWhenNonceMissing`、`TestHandshakeCancelled`；
真实 listener：`TestIntegrationHandshakeReportsPortOccupiedWithoutWriting`。

## 4. 所有权证明与 stop

证明链（`ProveOwnership`）：

1. canonical starting metadata 存在、是普通文件、JSON/schema 合法。
2. `main` 精确等于 `expectedMain`，`options.storage` 精确等于 logical storage。
3. legacy metadata fallback **不存在**（存在即拒绝 signal，且不删除它）。
4. `GET /status.storage` 等于 encoded storage；`server-info.port` 等于计划端口；
   `server-info.version` 与 `status.version` 等于冻结安装版本。
5. `values/value?key=w2x.identity` 精确等于 nonce。
6. metadata 中仍存活的 `pid` / `_pid` 只能等于 `server-info.pid`；至少一个存活且等于 API PID。
7. `internal/process` 对该 PID 返回 live 且 token 属于已知 scheme；同一调用内后续 signal/exit
   复核使用该 token。

任一步不满足都返回 typed `ProofFailure`，不发 signal、不删除 artifact。

stop 顺序（`Stop`）：

1. 空 storage 直接拒绝（`SESSION_PROCESS_GUARD_FAILED`）。
2. 完成上述证明。
3. 重读 canonical metadata，确认 legacy fallback 不存在。
4. 主进程仍活着时取一份 PID/PPID 树，校验 root birth，采集子孙及每一跳的 birth token。
   按深度降序、PID 升序排列。signal 前另取一份复核快照，只检查已选集合的 PPID 链和 birth，
   不把新子孙加入集合。missing 记为 skipped；unknown/reused、parent-changed、ancestor-missing
   或取表失败都返回 residual，不 signal 无法证明的目标，不执行 `w2 stop`。
5. 对已证明子孙发 SIGTERM。signal 的 ESRCH 记 skipped，其它失败记 `signal-failed`。
   先停子孙保留了既有 signal 前 lineage 守卫，不必在主进程退出、PPID 改变后改写证明规则。
6. 再次核对 metadata 与主进程 birth，非 same 时返回 `main-exit-unconfirmed`（missing/reused）或
   `main-identity-changed`（unknown），不把旧 PID 交给 starting。通过后执行
   `node <whistle cli> stop -S <storage>`（5 s 单步预算）。starting 8.0.3
   对 metadata 的 pid（缺失时 _pid）发 SIGTERM 并删除 metadata，不等待退出。
   命令无法启动返回 `stop-command-unavailable`。
7. 有界等待主 PID missing/reused（5 s），unknown 不算退出。
8. 在另一个共享 5 s 窗口内等待已 signal 子孙退出，不重复 signal、不重取进程表。
   窗口耗尽后保留 `descendant-still-alive` 或 `descendant-exit-unconfirmed` residual。
9. 主 PID 消失后 nonce 仍被服务，返回 `instance-still-serving`。
10. legacy fallback 出现或不可读时返回 residual，不删除它。
11. 零 residual 才删除 config、canonical metadata 与 error file，不删除 storage。

Stop 不发 SIGSTOP/SIGCONT，不多轮发现子孙。`Complete` 仅证明主进程、本次快照中已证明的子孙及
owned artifacts 已收敛，不承诺快照外子孙已退出。任何已观察到但不能确认的资源都返回 residual，
不继续删除 storage；`w2 stop` 自己可能已删除 metadata，w2x 不会为保留证据而重建它。
`session stop` / `session kill` 分别投影成 `SESSION_STOP_INCOMPLETE` / `SESSION_KILL_INCOMPLETE`。
下一次命令若已证明主进程不在，照常标记 stopped 或删除，不追踪/等待孤儿。
`SESSION_PROCESS_ALREADY_GONE` 的 message 提醒子孙可能再运行约 40 秒；kill 的可选 warning details
只从已加载的持久 process residual 提取 `previousProcessResidualReasonCodes`，不增加写盘或进程扫描。
code、输出 schema 与 dataVersion 不变。

验证：`TestStopSuccess`、`TestStopFailClosedResiduals` 保留信号、lineage、退出确认与 artifact 失败边界；
`TestStopNeverFreezesMain` 覆盖成功和 stop command 失败均无冻结信号；
`TestStopDoesNotChaseLateDescendants` 证明不追快照外子孙；`TestStopWaitsForSignaledDescendants`
覆盖子孙稍晚退出；`TestStopCancellationDoesNotSignal` 覆盖取表边界取消；
`TestStopRechecksMainBeforeStopCommand` 覆盖子孙收尾期间主进程 missing/reused/unknown，不调用 w2 stop。
`TestIntegrationStopCLISIGKILLDoesNotFreezeWhistle` 在真实 proc.Stop 发完子孙信号、调用 w2 stop 前杀掉
独立 CLI 调用进程，再从真实 `session stop` / `kill` 入口收尾。测试只注入命令边界的 checkpoint，
所有权、进程表、信号和恢复都使用生产路径。

停止证明的边界：

- 本包不持久化 `processStartId`：stop 在单次调用内 fresh observe 并立即用于 signal/exit 复核。
  调用方若要持久化 run 身份，应自行保存 `Ownership.MainStartID`。
- 不解析 `/bin/ps` 的完整 argv 做 executable proof；所有权由 metadata main/storage + API
  port/version/storage/pid/nonce + birth identity 绑定。`command` 字段只用于诊断；w2x 没有 Collector。
- 子孙 lineage 无法证明时直接中止整个 stop（不执行 `w2 stop`）；主进程保持存活，metadata 保留为恢复证据。
- `stop` 不删除 Whistle storage；storage 清理属于后续 session 删除流程。

## 5. pfork 子孙与心跳退出

2.10.9 在 `whistleStarted` 事件里懒加载 service，plugin 也用 pfork；握手后仍可能 fork。
快照之后、主进程退出之前新起的子孙不追踪，不扩大信号范围，留给 Whistle 自己收尾。

`pfork/lib/main.js` 的 `HEARTBEAT_INTERVAL=6000`、`HEARTBEAT_TIMEOUT=20000`；连续两次超时后
`process.exit(1)`。主进程被 SIGKILL 后，pfork 子孙可能再运行约 40 秒。w2x 不用冻结、进程组、
子进程持久清单或运行时补丁来缩短这段时间；没证明归属的进程不发信号。

旧版冻结方案会在 stop CLI 被 SIGKILL 时遗留 T 状态主进程，HTTP 证明随后无法应答。现在去掉冻结，
也去掉“连续两轮无新子孙”判定及 `main-freeze-failed` / `main-resume-failed` /
`descendant-sweep-limit-exceeded` 的产生路径。已持久化的旧 residual 仍可读取，无 schema 迁移。
旧冻结现场的手动处理见 [诊断文档](../diagnostics.md#7-排障用法)。

`TestIntegrationManagedWhistleLifecycle` 等待 pfork 出现后检查已采集的进程退出；
`TestIntegrationImmediateSessionStopAndKill` 重复 10 轮立即 stop/kill，只检查停止前采集的 birth token
与本次 storage 删除结果，不证明所有晚起的孤儿都已退出。

隔离插件实测：每 200 ms 写自身 `config.pluginDataDir`；SIGKILL 主进程后立即 `session kill`，
45 s 观察中 storage 与 Session 目录未被重建。插件在约 40 s 后停止写入并退出，写入路径在
`<WHISTLE_PATH>/.whistle/.plugins/whistle.<plugin>%2F<storage>/`，不在删除范围内。
这只描述该最小插件，不保证任意插件的写入行为。

## 6. 支持版本与实现事实汇总

| 项目 | 契约 |
| --- | --- |
| 版本处理 | 只支持 2.10.9，版本不符直接失败 |
| storage prefix | `w2x-go1-<uuid>-<hex>` |
| config 路径 | `runtime/configs/<candidate>.json` |
| starting 目录 | `<HOME>/.w2x/go-v1/runtime/starting` |
| `disabledPlugins` 值 | 2.10.9 实际写数字 `1`；接受 bool/number/string/null 的 JS truthiness |
| status `ec` | 2.10.9 不返回 `ec`；实现不要求 |
| `get-data` shape | 接受 `wName` 等 additive 字段，忽略未知字段 |
| pfork | 在 `whistleStarted` 事件中懒触发；集成测试需等待其出现 |
| argv proof | 不解析命令行文本；使用 metadata+API+nonce+birth 组合证明 |
| processStartId | 本包只在单次 stop 调用内使用；session 层可自行持久化 |
| Collector | w2x 没有 Collector；本包不实现相关 endpoint 与 argv 证明 |

## 7. 执行环境限制与宿主机验证

darwin 身份与停止进程表使用进程内 sysctl，Linux 进程表仍依赖 ps。测试先做独立身份预检，
无法读取内核身份时在 spawn 前明确 skip；本地端口或运行时受限也须如实报告。不要把 skip 当作通过。

```bash
W2X_TEST_NODE=/path/to/node \
W2X_TEST_WHISTLE_CLI=/path/to/node_modules/whistle/bin/whistle.js \
TMPDIR=/tmp go test -tags integration -p 1 -timeout 15m ./internal/whistle/proc ./internal/session/... ./internal/commands/session -count=1 -v
```

测试只用临时 HOME、WHISTLE_PATH、STARTING_DATA_DIR 和 workspace，spawn 前校验实际路径。
只按本次 UUID 或已证明的 PID 收尾，不用命令行模式匹配杀进程，不使用默认 storage 的 w2 stop。
