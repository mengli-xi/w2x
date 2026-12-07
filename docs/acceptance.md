# 检查点验收脚本

- 位置：`scripts/acceptance/checkpoint1.sh` … `checkpoint5.sh`、`scripts/acceptance/profile.sh`
- 依据：[ADR 0020](adr/0020-checkpoint5-flavor-feedback-skill.md)（R36–R44 与「工程默认」的验收与回归）、
  [state-foundation.md](state-foundation.md) §4–§5、[flavor.md](flavor.md)、[feedback.md](feedback.md)、
  [personal-regex-stats.md](personal-regex-stats.md)、[diagnostics.md](diagnostics.md)
- 关系：这些脚本会起真实进程和真实 Whistle，**故意不进入 `make check`**。单元测试与 `make check` 覆盖不到
  的部分（真实代理、真实端口、真实进程身份、跨进程锁排队）由它们验收。

## 1. 五个脚本

| 脚本 | 覆盖 | 需要真实 Whistle | 临时 HOME 开关 |
| ---- | ---- | ---------------- | -------------- |
| `checkpoint1.sh` | `setup`、`session new/status/list/stop/start/detach/attach/kill`、经代理转发 | 是 | `W2X_CP1_HOME` |
| `checkpoint2.sh` | Rules/Values 生效、Record/Round 局部规则、Whistle 意外退出后的收敛 | 是 | `W2X_CP2_HOME` |
| `checkpoint3.sh` | `traffic search/detail/replay` 的投影、过滤、错误与重放 | 是 | `W2X_CP3_HOME` |
| `checkpoint4.sh` | `traffic wait` 的 ready/交付/取消/超时、`session stats`、观察者状态文件 | 是 | `W2X_CP4_HOME` |
| `checkpoint5.sh` | 两种 flavor、`skills get`、personal feedback 与正则统计、Session 诊断日志、锁排队 | 最后一节 | `W2X_CP5_HOME` |

五个脚本都以 `set -euo pipefail` 开头，用 `step/pass/fail` 打印进度，`trap cleanup EXIT` 收尾：失败时尽力
`w2x session kill <本次 UUID>`，然后删掉自己的临时目录。它们不会按命令行模式杀进程，也不碰设备代理与系统
证书。

共同前提：

- `go` 在 `PATH` 里（构建产物用）。
- `jq`、`grep`、`cmp`；检查点 1–4 另需 `curl`、`python3`，以及 `setup` 用的 `node`/`npm`。
- 「前后对比」会读全局 `w2` 的路径与版本（`w2 -V`），只读不写；残留进程只检查本次 Session。

## 2. 单独跑

```bash
bash scripts/acceptance/checkpoint1.sh
bash scripts/acceptance/checkpoint2.sh
bash scripts/acceptance/checkpoint3.sh
bash scripts/acceptance/checkpoint4.sh
bash scripts/acceptance/checkpoint5.sh
```

没有设置 `W2X_BIN` 时，检查点 1–4 各自 `make build`（产物在仓库 `bin/w2x`）；检查点 5 把两种产物都编到
自己的临时目录（`make build BIN_DIR=<tmp>/bin`、`make build-personal BIN_DIR=<tmp>/bin`），不覆盖仓库
`bin/`。

默认使用真实 HOME：状态写在 `~/.w2x/go-v1/`，Session 的 Whistle storage 在真实 `WHISTLE_PATH` 下，
`session kill` 时删除。设 `W2X_CP<n>_HOME=<短路径目录>` 可整体换到临时 HOME 演练（同时把 `WHISTLE_PATH`
放到该目录下），不碰真实环境。检查点 5 只有最后一节（`session new` 与诊断日志）跟随这个约定；前面几节
始终使用自己的临时 HOME。

## 3. `W2X_BIN`：复用同一个产物

设 `W2X_BIN=<产物路径>` 时，脚本直接使用该产物、不再 `make build`；没设时行为与以前完全一致（先构建再跑）。
路径不是可执行文件时会立即失败。

```bash
make build                                     # bin/w2x（distribution）
W2X_BIN="$PWD/bin/w2x" bash scripts/acceptance/checkpoint3.sh
```

检查点 5 的 `W2X_BIN` 只覆盖 **distribution** 产物：personal 产物仍然编到它的临时目录，因此 flavor、覆盖层
与 personal 专项检查不会被跳过。给它的 `W2X_BIN` 也会先按 `go version -m` 核对 tag。

用途：验证「同一份分发产物」而不是「同一份源码重新构建一次」。

## 4. 用同一个 distribution 产物顺序回归检查点 1–5

```bash
export PATH=<Go bin>:$PATH
make build                                        # 只构建这一次
W2X_BIN="$PWD/bin/w2x" bash scripts/acceptance/checkpoint1.sh
W2X_BIN="$PWD/bin/w2x" bash scripts/acceptance/checkpoint2.sh
W2X_BIN="$PWD/bin/w2x" bash scripts/acceptance/checkpoint3.sh
W2X_BIN="$PWD/bin/w2x" bash scripts/acceptance/checkpoint4.sh
W2X_BIN="$PWD/bin/w2x" bash scripts/acceptance/checkpoint5.sh
```

顺序执行的理由：每个脚本都自建并 `kill` 自己的 Session（`session_name` 带时间戳与 `$RANDOM`），互不依赖；
按 1→5 跑时，前一节失败也能从脚本自己的清理输出看出还剩哪个 Session 需要手动 `session kill <UUID>`。

检查点 5 的最后一节会和检查点 1–4 一样在真实 HOME 里建一个 Session 并 kill 它；想完全隔离时给这一节也设
临时 HOME：

```bash
W2X_CP5_HOME=/tmp/w2x-cp5-home W2X_BIN="$PWD/bin/w2x" bash scripts/acceptance/checkpoint5.sh
```

不要把 `W2X_BIN` 指向 `bin/w2x-personal`：检查点 1–4 与检查点 5 的 distribution 断言会直接失败
（`--version`、`feedback` 未注册、覆盖层字节搜索）。

## 5. 检查点 5 具体检查什么

| 节 | 检查 | 依据 |
| -- | ---- | ---- |
| A | 两种产物编到临时目录；`go version -m` 的 `-tags` 与文件名约定一致；`--version` 是 `<version>` 与 `<version> (personal)` | flavor.md §1–§3、R37 |
| B | 帮助里两版都有 `skills`、只有 personal 有 `feedback`；distribution 调用 `feedback` 是 usage/exit 2、stdout 为空、不建 personal 目录；产物里搜不到覆盖层标记串（并先证明 personal 产物里确实有它） | flavor.md §5–§6、COMMANDS §1.5、ADR 0020「工程默认」 |
| C | 两版各读全部 reference 并与仓库文件逐字节比对；personal 的 `SKILL.md` 等于「公共正文 + 空行 + 覆盖层追加节」；distribution 读 `references/feedback.md` 与读不存在的文件除回显文件名外错误逐字相同 | COMMANDS §1.4、flavor.md §7 |
| D | 临时 HOME 下无 Session、无 Whistle 也能提交 feedback；带 `command`/`impact` 的字段原样落盘；六类负向输入都是 usage/exit 2 且不落盘；5 个进程并发提交得到 5 个不同 ID 与 5 个文件；目录 0700、文件 0600 | feedback.md §1–§5、R38、R44 |
| E | 临时 HOME 下（不需要 Whistle，正则编译早于 Session 解析）一条带正则、一条不支持的正则、一条不带正则的过滤式各写一行且字段正确；没有过滤式的命令不记；记录里没有过滤式原文与正则源码；distribution 不产生统计 | personal-regex-stats.md §1–§4、R39 |
| F | `session new` 不写诊断；几条命令后 `diagnostics/events.ndjson` 的字段、顺序、flavor、dataVersion 与文档一致（含 personal 产物写的一条）；`session stop` 后仍在并追加 `lifecycle=stopped`；3 个并发 `rules add` 全部成功；`session kill` 后整个 Session 目录不在 | diagnostics.md §2–§5、R36、R44 |
| 收尾 | 全局 `w2` 路径与版本未变；本次 Session 没有残留进程（只按本次 storage 名与自己记下的 PID 检查） | 检查点 1–4 的既有约定 |

D 节的成功提交与并发小节依赖真实的平台进程身份（darwin 进程内 sysctl / Linux `/proc`），F 节需要真实 Whistle 与可用
的本地端口。darwin 不再因 `ps` 执行权限阻止身份读取；内核数据不可读时仍 fail closed。
F 节及包含真实 Whistle 的完整脚本仍由宿主机执行（沙箱可能拒绝 `127.0.0.1` 绑定）；
脚本本身不为环境限制提供测试专用实现，`session stats` 的采样也仍依赖 ps。

## 6. 隔离与进程安全

- A–E 节只写自己的临时 HOME（`<tmp>/home`、`<tmp>/fbhome`、`<tmp>/rxhome`、`<tmp>/distrxhome`），不读写
  真实的 `~/.w2x/go-v1/personal`，也不改 `~/.WhistleAppData`。
- 起过的 Session 只按 UUID 调 `w2x session kill`（它自己走 `internal/whistle/proc` 的 stop 路径）。脚本里没有
  `pkill`/`killall`，也不按命令行模式匹配杀进程。
- 残留进程检查按本次 Session 的 storage 名（含 UUID）或脚本自己记录的 PID 判断，不会命中用户自己的
  Whistle 实例。
- 平台限制：需要本机已有 `node`/`npm`（`setup` 用）与 checkout 内的 `scripts/verify-flavor.sh`。

## 7. Profile / 优先级 / 完全相等验收（ADR 0021）

入口：`scripts/acceptance/profile.sh`。默认真实 HOME，`W2X_PROFILE_HOME=<目录>` 同时切换 HOME 和
`WHISTLE_PATH=<目录>/w`；`W2X_BIN=<绝对产物路径>` 复用已有产物，否则 `make build`。
需要 `node/npm`、`curl`、`jq`、`python3`、`pgrep`，构建时还需 Go。脚本调用 `setup`，私有运行时尚未就绪时可能下载；
不是沙箱内执行入口，不安装设备/系统证书，不改全局 w2。

建议宿主机用隔离 HOME 执行（所有临时目录都用 `/tmp` 短路径，不用 macOS 的长 `$TMPDIR`）：

```bash
export PATH=<Go bin>:<Node bin>:$PATH
make build
profile_home="$(mktemp -d /tmp/ph.XXXXXX)"
W2X_PROFILE_HOME="$profile_home" W2X_BIN="$PWD/bin/w2x" bash scripts/acceptance/profile.sh
# 成功后如不需保留私有运行时，可自行删除上面记录的 profile_home；失败先按输出收敛 Session。
```

脚本不覆盖已有 `global/default`，存在即在任何 profile 修改前 exit 1，提示用新的隔离 HOME；
只有本次创建且最终 digest 未被外部更改的全局 profile 才会删除，不使用 force。
默认真实 HOME 的验收期间不要并行编辑这个 profile 或新建依赖默认项的 Session；优先用隔离模式。
项目目录由脚本在 `/tmp` 自建并固定 profile 查找根，不修改当前项目配置。

| 阶段 | 断言 |
| --- | --- |
| 配置 | CLI create project/default、global/default、project/named，rules/values --profile 编辑；不手写 profile JSON |
| 注入与排序 | new --profile project/named 后 status 有三个创建来源；list 显示前缀与 Session > 具名 > 项目默认 > 全局默认，即使下层 priority=999、高层=0 |
| 真实效果 | 同一 URL 经代理依次得到 203（自有）、202（具名）、206（编辑后的具名）、201（项目默认）、204（全局默认）、200（后端）；使用单值 statusCode 协议而非多匹配算子 |
| 快照与编辑 | 改源文件不影响旧 Session；clear/整份 apply 留下注入项，update 注入项保持层与来源；显式 remove 才删除 |
| 导出 | save 只有 Session 自有 Rules/Values，编辑过的注入项也不导出 |
| 跳过默认 | no-default-profile 的新 Session 无 durable.profiles，Rules/Values 均为空 |
| 过滤 | `traffic search 'm:get && s:2xx'` 返回本地 URL 的 GET/2xx；`s:50` 为 FILTER_SYNTAX_INVALID、usage、exit 2、stdout 为空，details 含 field/value/expected |
| 收尾 | kill 本次两个 UUID，停止并 wait 自建 HTTP 服务；检查本次 storage 无残留、全局 w2 路径/版本未变 |

失败统一 exit 1 并尽力按本次 UUID kill；new 失败后只认本次随机名称的精确索引，不按命令行模式杀进程。
未完成清理或全局 profile 被外部更改时保留现场并提示人工核对；调用方提供的演练 HOME 不自动删除。
残留检查最多等待 60 s，等待条件是本次 storage 的进程退出，不用固定 sleep 声称已收尾。

沙箱内仅 `bash -n scripts/acceptance/profile.sh` 和逻辑自查，不运行真实 Whistle。
静态编译门槛是 `go vet -tags integration ./...`。协调者还需在宿主机执行相关集成测试（用例内部隔离 HOME/WHISTLE_PATH/workspace）：

```bash
W2X_TEST_NODE=/path/to/node \
W2X_TEST_WHISTLE_CLI=/path/to/node_modules/whistle/bin/whistle.js \
go test -tags integration -timeout 15m ./internal/commands/session ./internal/commands/rules ./internal/commands/profile \
  -run 'TestIntegrationSessionProfiles|TestIntegrationSessionRulesMaterialization|TestIntegrationSessionListStatus|TestIntegrationRulesValuesLifecycle|TestIntegrationSessionClearKeepsProfiles|TestIntegrationProfileProcessQueue' -count=1 -v
```

检查点 1–5 的普通 Session 创建均显式带 `--no-default-profile`，避免后来新增的宿主默认配置改变已有转发、规则和流量断言；
profile 注入由本脚本独立验收。检查点 5 的诊断 `rules.list` 版本按 R47 为 2，其余诊断字段断言不变。

### Darwin 身份 token 宿主机补验

以下用例不启动 Whistle、不访问用户状态；真实 ps 对拍同时覆盖测试自身 PID 与自建短命子进程，
固定 `LC_ALL=C TZ=UTC0`，每次 ps 最多等待 2 s。ps 不可执行或超时明确 skip，不能算对拍通过。
内核进程表用例比较新读取与旧 x/sys 读取的自身 PID/PPID。

```bash
go test ./internal/process -run TestDarwinObserveMatchesRealLegacyPS -count=1 -v
go test ./internal/whistle/proc -run 'TestSysctlTopologyOwnProcess|TestTopologyENOMEMBoundAndStopNoSignal' -count=1 -v
```

### FD 基线宿主机补验

FD 用例通过 `os.Open` + `Readdirnames` 计数并扣除枚举目录自身的 fd，不依赖 Darwin `/dev/fd`
逐项 lstat。若沙箱不允许读取 FD 目录或绑定本地 HTTP fixture，会说明 skip 原因，须在宿主机重跑：

```bash
go test ./internal/traffic/wait -run 'TestCountFDs|TestObservationReleasesGoroutinesAndFDs' -count=1 -v
```

### attachment 原子发布补验

macOS 上的文件系统用例必须实际调用 `RENAME_EXCL`，Linux 宿主机用同一组测试调用
`RENAME_NOREPLACE`。交叉构建/vet 不证明 Linux 文件系统支持；不以普通 rename 或 hard link 替代。

```bash
go test ./internal/storage -run 'TestRenameNoReplace|TestAtomic(Create|Publish)' -count=1 -v
go test ./internal/session/attach ./internal/session/workspace -run 'Publication|PublicationBoundary|FinalBoundary|Unpublished|OldEmpty|FreshEpoch|ConfirmJournal|RegistryStages' -count=1 -v
# 在已有 Node/Whistle 2.10.9 的环境里，不下载依赖，不跑 install 的真实安装用例：
TMPDIR=/tmp go test -tags integration -p 1 -count=1 -timeout 25m ./internal/session/... ./internal/storage/... ./internal/commands/session
# 两个 W2X_TEST_* 环境变量沿用上面的安装路径约定；输出真实命令的 IO 四元组：
python3 scripts/benchmark/attachment-io-count.py
```

IO 插桩写到 `/tmp` 的 overlay，不改 GOROOT/工作树；用例内部隔离 HOME、WHISTLE_PATH 与 workspace。
两种构建的排障指引仍须从真实产物读取 `skills get --file references/troubleshooting.md`，与源码正文比较。

## 8. 失败之后

脚本以非零码退出，并在退出前打印 `清理：kill 本次 Session <UUID>`。看到 `清理失败，请手动执行：…` 时按行里
给出的命令执行一次即可；不要用 `kill` 或 `pkill` 按名字收尾。残留的锁、观察者状态目录与诊断日志都随
`session kill` 一起清理。
## Session 第一档同步合并

恢复故障验收不需要真实 Whistle，不修改生产代码；用 `/tmp` Go overlay 运行包内真实用例的故障 fixture：

```bash
TMPDIR=/tmp GOPROXY=off GOFLAGS= python3 scripts/acceptance/session-sync-fault.py
```

这组独立验收不替代 `make check` 或真实生命周期集成。计数、5 轮耗时、旧状态 fixture 来源、
注入窗口与断电验证边界见 [第一档同步验收](notes/benchmarks/session-sync-tier1.md)。

锁普通 fsync、创建回滚与 runtime 删除屏障的后续验收也沿用此入口；计数、耗时、
同步错误出口与限制见 [锁同步验收](notes/benchmarks/session-lock-fsync.md)。

## 9. 维护验证门槛

### 9.1 覆盖矩阵

下表保留跨模块回归要求；具体参数、版本与状态判定以当前专题契约和最新 ADR 为准。
`session status --wait` 仍推迟，不注册或验收一个不存在的入口；正则按 R26 在进程内执行，
不恢复已被取代的 worker/250 ms 硬截止要求。

| 验证组 | 必须覆盖 |
| --- | --- |
| CLI 与输出 | 已注册 leaf、别名、全局参数位置、help/version 的无副作用路径、未知命令、format/pretty、精确退出码、hints、单项与聚合预算；非法输入在副作用前拒绝 |
| namespace 与所有权 | 旧状态/UUID、同名 Session、未知 schema、PID reuse、unknown identity、端口冲突、symlink 与错误根；不写旧文件、不向旧进程发信号 |
| 生命周期 | new/start/stop/kill 的成功、逐步失败、幂等重试与恢复；只补未完成步骤，观察退出不停止代理，stop 保留 active Round guard，KillData 不填虚构资源 |
| Rules/Values | Session/Record 隔离、同名 Values、局部优先与原生合并、修改保留、replace/merge、无变化不写、reset 只恢复 Rules、离线编辑与 drift/rebuild |
| Round | 只有规则激活账本；stop 不 drain、不结束观察；remove 不删 Whistle cache；无 capture Store/cursor/saturation 假字段 |
| 历史读取与规范化 | 有限分页、并发更新/淘汰、失效 cursor、源换代、空结果、超大字段/响应、严格 UTF-8/base64、压缩、CONNECT 与非单调 metadata |
| 过滤 | 全部字段/别名、布尔优先级、method/status 完全相等、substring、flags、Go 不支持构造与 Unicode 差异、三值逻辑、字段/程序上限、预算与取消 |
| 观察起点与选择 | ready 后才触发；起点前历史不命中，起点后请求不因启动竞态静默遗漏；按批内 startedAt DESC/ID tie-break 锁定同一 ID，不换请求凑成功 |
| 最终结果 | complete/失败/aborted、最终条件 false/unknown、endTime 后读取失败/淘汰、正文晚到/截断、同 URL 新请求；仅交付该目标的可用事实，多目标按可交付顺序输出并带 selectionIndex |
| 并发观察与核对 | 两个/重叠目标、局部失败隔离、Session 级故障、规则停用、独立取消；观察期至少每 5s 核对相关候选/目标，业务读取可复用，无关条目不登记，锁定够数后退休多余候选，候选丢失不伪装 timeout |
| stream 与取消 | ready 即时 flush、帧顺序与必填 source/completeness/filterDiagnostics/firstMatchedAt、唯一终态、count 加 ready/summary 预算、timeout exit 0、取消 exit 1、EPIPE 与慢消费者有界 |
| Replay | 完整/空/无正文、截断/不可用/非法 base64、非 HTTP(S)、头不完整；effect-unknown 和取消后不自动重发、不宣称必然未发送 |
| feedback 与统计 | 无 Session/Whistle 提交、UTF-8/大小/schema、可选 SessionId、预算/权限失败、真实回执、并发与安全路径；kill 不删反馈；正则成功分母、失败分类与记录范围正确，不逐 capture 写，日志失败不改业务结果，不落敏感原文 |
| flavor 与 skill | 两种真实产物分别检查帮助、调用、错误与所有 reference；distribution 不注册 personal 命令、不产统计、不允许 env/隐藏参数开启或绕过列表读私有文档；公共错误/诊断/正则说明保留；离线读取无 Session/Whistle/cwd 依赖且拒绝路径穿越 |
| 长时间运行 | 观察结束后 FD/goroutine/timer 不随轮数积累；API 卡住有总 deadline，无观察时无流量轮询；CPU/RSS/读取字节报告与负载对应 |

公开数组顺序、matchedRules 与重复 header 次序、重复 JSON key 拒绝须有回归；不利用 Go map 随机顺序
改变输出，不把 Values 的 LF 规范化套到流量原字节。规则排序按 R47，不恢复旧的按名称排序。
兼容期望确需变化时，逐项映射到对应决定与数据版本，不批量删断言或伪造 timeout。

### 9.2 实际资源与交付断言

- 隔离 smoke 在 spawn 前检查实际解析的 Whistle data/storage/CA、Starting 与 config 根都在本次临时环境；
  只检查 HOME/WHISTLE_PATH 环境变量不够。
- 在临时 fixture 中模拟旧/新客户端共用同一 CA authority、各用独立 logical storage；new/start/stop/kill 后
  断言旧 storage 与共享 CA/key 的内容和身份未被覆盖或删除。生产共用 CA 不等于全部物理资源隔离，
  不为测试改生产证书根，也不以 namespace 隔离授权删除共享目录。
- 真实进程验收只用本次临时 HOME/WHISTLE_PATH/workspace 和本地 HTTP/HTTPS fixture；不用真实业务流量，
  不改设备代理、系统证书、全局入口或既有实例。逐项确认本次资源退出，目录没有非预期残留。
- 不并行覆盖同一个构建目录后再运行真实进程。性能实测与系统回归先后执行，分别使用自己的临时产物目录。
- 交付至少跑 `make check`，并按变更范围跑真实入口验收；两种二进制的命令、帮助、skill 与错误路径分别检查，
  文档/skill 示例与真实命令面一致。报告区分通过、失败、跳过、上游限制，不拿旧实现数字冒充本次验证。
  构建产物、依赖目录、证书、流量数据、原始日志与凭据不进源码提交；发布或覆盖全局入口另需授权。

### 9.3 性能与正确性证据

- 性能场景区分静态已知 ID 核对、真实新请求发现、在途更新、body filter、两个及更多观察者、缓存压力。
  记录 CPU、内存、查询延迟、读取字节、ready/检测延迟与长期 goroutine/FD；标明压缩、采样口径、
  前后台负载、完成/跳过轮次与错误。静态短时实验不证明长期稳定，也不能外推成产品 SLA。
- CPU 以累计时间差除实际测量时间，单核满载为 100%；RSS/heap/FD 的采样最大值不冒充连续峰值，
  取不到的值不填 0。扫描完整计时且不重叠，不把未扫完、漏数据或禁用校验当性能收益。
- 性能数值和 soak 趋势只报告，不设通过阈值；硬门槛是无观察时 get-data 为 0、观察结束后
  goroutine/FD 回基线、无残留进程/临时文件、wait 已回收且状态文件已删（ADR 0019 R34、0020 R43）。
  正确性 harness 另按真值账本对账，任何未声明的差异都失败（ADR 0020 R45）。
- 正确性覆盖不同并发下 search 不漏不重与逐字段保真、超出缓存阈值的清理/coverage、背景噪声下 wait
  的 pre-ready 排除和准确交付、detail/replay 内容与到达次数；契约允许的差异须列明依据，不能静默忽略。
- harness 入口为 `scripts/benchmark/checkpoint4`、`checkpoint5` 与 `correctness`，使用 `-tags benchmark`。
  默认报告写到 `docs/notes/benchmarks/`；`-plan` 仅生成骨架，`-smoke` 只验 harness，不是性能证据。
  离线判定单测进入 `make check`，真实编排须在可启动 Whistle、可读进程表的宿主环境运行。
- 回归先排查重复读取、复制、序列化与预算，不擅自退回第二份缓存或更换正则引擎；未知私有 API
  版本/形状先核查契约，不凭一次成功外推兼容。历史报告及复跑参数只供追溯，不替代这些门槛。


## skills install 的隔离 npm 冒烟

```bash
W2X_TEST_SKILLS_NPX=1 go test -tags integration ./cmd/w2x -run '^TestIntegrationSkillsInstallNPX$' -v -count=1
W2X_TEST_SKILLS_NPX=1 go test -tags 'integration personal' ./cmd/w2x -run '^TestIntegrationSkillsInstallNPX$' -v -count=1
```

只有显式开关为 `1` 才运行，不进入 `make check`。需要 PATH 上的 Node >=22.20.0、npm/npx 和 npm 网络访问，
允许下载 `skills@1.7.4` 及其自动解析的运行依赖，不下载其他顶层包。测试构建当前 flavor 的二进制，再经真实 main 调用安装命令，
HOME、npm cache、workspace、WHISTLE_PATH 都落在短 `/tmp` 目录，清空可能指向用户配置的环境覆盖。
显式传 `--agent claude-code --agent codex`，断言两种目标 Agent 的 SKILL.md 与当前 flavor 生成的薄入口逐字相同、没有 references、源已清理后仍可读取、
Claude 链接落在 canonical 副本、global lock 存在且仍记录临时源，再用上游 `remove use-w2x -g -y` 卸载。
同一隔离 workspace 再以 `--project` 安装，预置一个其他来源的 lock 条目，断言 w2x 条目已删、其他条目保留、
global lock 原文不变、原 0644 项目 lock 写回后仍为 0644、回执包含 project/cwd 且无 warning；
用 `remove use-w2x -y` 在该 cwd 卸载，验证目录清理。
日志列出 cache 中的 npm 包名和数量。
不启动 Whistle，不操作现有 Session，不写真实 HOME。未设置开关是 skip，不是冒烟通过。

单测用可注入终端判定与 Runner 覆盖 stdin/stderr 的四种 TTY 组合、非终端缺 Agent 的 usage / 2、
`--project` argv 与范围回执、交互 stdio 接线、双范围核对成功/无匹配/命令失败/取消。
交互 add 除 w2x 自身中断或父 context 已结束外，一律先核对两个范围；上游非零退出或取消回执不能跳过核对。
核对命令失败/JSON 非法优先报 verify 阶段错误，不因 add 的取消回执改报取消。
真实 termios 判定覆盖 `/dev/null`、普通文件、关闭 fd 的拒绝及隔离伪终端的接受；`/dev/null` 输入/错误输出
经 CLI 入口在任何预检前返回 usage / 2。宿主机终端补验：
在临时 HOME、npm cache 和项目目录运行 `w2x skills install`，分别选择 Project/Global，确认 stdout 只有最终
契约回执、界面在 stderr，取消且核对不到本次源时报 `CLI_COMMAND_CANCELLED`，退出后终端输入与回显恢复；
交互选择不受 3 分钟限制。
扫描源/安装 spinner 的 Ctrl-C 回归使用固定版 clack 的 ANSI `◇  Canceled` 回执（上游 exit 0），断言先
调用两次 list；核对不到时退出 1、stdout 为空、临时源被清理；安装阶段已写出的合成部分文件保留，取消
message/hint 明确提示可能已部分安装。`Installation cancelled` 和 exit 130 同样先核对；只有 Runner 的
`Interrupted` 或父 context 已结束时不再核对。普通含 Canceled 的日志不能误判为取消。
Runner fake 另覆盖上游 exit 0/非零且输出含 `Canceled` 回执、`Installation failed` 或仅非零退出，核对到
本次源的 use-w2x 时返回成功并带 `SKILL_INSTALLER_REPORTED_ERROR` warning，项目 lock 仍删除本次条目、
保留其他条目与权限。warning 不猜具体后续步骤，提示查看上游输出；JSON envelope 和 text 均可见，
还能与项目 lock 清理 warning 同时返回。这些安装回归不真跑 npx、不依赖外网失败。
`--project` 不带 `--agent` 应提示显式 Agent，不能进入上游范围选择。上游首次安装可能另问是否安装
`find-skills`，只验收 use-w2x 时回答 No；探测到恰好一个 Agent 时会跳过 Agent 多选，需验证多选时可在
隔离 HOME 预建 `.claude` 和 `.codex` 目录。
在该伪终端分别设置 `CLAUDECODE=1`、`AI_AGENT=claude` 以及同时设置两者重跑，必须实际出现 Agent 多选与
Project/Global 范围选择，不能只断言安装 exit 0。单测通过安装入口检查交互 add 和两次 list 均过滤固定版
18 个检测变量及重复项，其他环境/路径覆盖保留；显式 `--agent` 路径保留全部检测变量，调用方环境不变。
宿主机存在 `/opt/.devin` 时，上游文件探测仍可能绕过界面；这不是可由环境变量过滤消除的情形。

默认 Runner 测试用系统 `script` 创建隔离伪终端，不联网：覆盖成功、context 取消、启动失败后的前台组和
termios 恢复、继承 SIGTTOU ignored 状态不变，以及 SIGINT 与其他信号退出的区分。缺少 `script` 明确 skip；
Linux/macOS 的 script 参数分别适配。安装用例测试仍只用 fake Runner，不执行 npx。
项目 lock 单测覆盖匹配删除、相对/符号链接源规范化、不匹配原文不动、其他条目/未知字段/大整数保留、
空 skills 保留文件、文件缺失、坏 JSON/重复 key/结构非法、不跟随 symlink、原普通权限保留，以及显式和交互
安装入口的清理接线。共享配置重写测试还覆盖 fence 失败不改原内容/权限、发布前权限收紧不被放宽回去；
私有 writer 的原 0600 契约保持不变。
JSON warning 在 envelope，text 同样显示；lock 清理异常不应把已核对的安装变成失败。
