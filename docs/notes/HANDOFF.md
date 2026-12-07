# 交给实现 Agent：Go 重写执行与验收清单

> 本文是开发过程记录，仅供追溯，不代表当前实现与验收状态。

> **2026-11-04 修订**：开工前的用户决定和工程修订见 [ADR 0016](../adr/0016-implementation-revisions.md)，与本文冲突时以 ADR 0016 为准。涉及：`w2x setup` 安装 Whistle、支持矩阵只有 2.10.9、发现阶段下推与两段式读取、5s 核对并入轮询循环、正则改为进程内执行、`session status --wait` 推迟、性能监控、按检查点交付。

## 0. 任务边界

用户把本轮工作限定为完善设计，产品实现交给后续 Agent。当前会话只交付设计、来源核查和已授权实验，不代表 Go 产品已经实现。

请先读：

1. [DESIGN.md](../DESIGN.md)：完整架构与算法。
2. [COMMANDS.md](../COMMANDS.md)：命令、输出、版本和必要行为变化。
3. [change-scope.md](change-scope.md)：哪些是既有行为，不应重新访谈。
4. 本文件的验证门槛与实现顺序。

用户已确认的决定以总设计 R01–R14 和后续最新用户指令为准。总设计 §1.2 的工程方案是推荐默认，不冒充逐项用户原话；若用户已明确按本设计授权实施，不应重新问 Rules/Values 等旧问题。Cobra/pflag 是建议的新依赖，**若实施授权未包含它，安装前只就依赖取得确认**。任何其他新增依赖仍需批准。

## 1. 仓库现状，不要误判

- 设计阶段曾参考早期原型及其测试与文档；原型的验证结果不能当作当前产品的验收结果。
- 现有 Go 文件 `scripts/bench-cache-reconciliation.go` 只是实验。它的直接子进程/stdio 清理方式、采样器和简化数据模型不能作为生产 Session 实现。
- 没有切换用户全局 w2x，没有部署新实现。不要覆盖现有全局安装或操作用户已有 Session。
- 仅使用仓库内 Go 契约与测试作为实现和验收入口；保留用户已有变更，提交/推送另需授权。
- 文档中的早期“待定”只是历史访谈，不自动构成必须继续提问的清单。最新决定包括：正则专项统计也仅 personal，不再是待选项。

## 2. 建议代码组织

结构表达职责，不逐行翻译早期原型框架：

```text
cmd/w2x/                  # 入口、信号、构建信息；无业务逻辑
internal/cli/             # 成熟参数解析器、命令装配、输出策略
internal/session/         # 生命周期、目标解析、所有权与配置根
internal/config/          # Record/Rules/Values、revision、materialization
internal/traffic/         # 标准化、filter、projection、query、observation
internal/whistle/         # 私有 HTTP API/安装发现/进程适配器
internal/storage/         # 小型状态、锁、原子写、恢复；无 capture Store
internal/protocol/        # envelope、事件、稳定错误、hints、输出上限
internal/diagnostics/     # 两版普通诊断 + personal 专项实现
internal/feedback/        # personal-only 本地反馈
skills/use-w2x/           # skill 单一内容源，构建期按 flavor 嵌入
```

允许合并不值得独立成包的小职责。不要为了可能的未来 JS 引擎、第三种缓存、远端 feedback 或共享订阅服务预建抽象。

Go/Node/Whistle 环境和目录从实际运行环境/官方发现接口/已保存运行身份解析。短命令与后台进程环境不同，先在发起端解析，再携带明确路径与身份，不能在后台猜用户目录。

## 3. 实现顺序与文件所有权

### M0：上游契约与测试骨架

先固化探针结果和 fixture，再写应用状态机。用临时 HOME、WHISTLE_PATH、workspace 和本机 HTTP/HTTPS fixture，不用真实业务流量、不改设备代理或系统证书。

必须验证的私有契约：

1. `get-data` 的分页、opaque cursor、endId、空缓存及 cursor 不存在时的 fallback；证明何时可推进，不能排序 ID 猜测。
2. `composerReqId` 时间查询：必须配 `startTime=-1`，普通代理请求 ID 可用；存在/在途/终态/缺失/空缓存的 JSON 字段形状；不触发正文编码。
3. 终态提示后、完整读取前淘汰目标：不能换同 URL 请求，也不能把提示当成结果已交付。
4. `ids/status` 批量省正文：只使用真实已读长度，核对 metadata、partial body、gzip/streaming 的语义；不能把省略字段当源字段不存在。
5. 响应正文迟于 endTime 可见、压缩解码失败、正文超限/未保留：哪些字段能证明当前状态，不能证明时明确 unknown，不猜永久缺失或完整。
6. 可选 URL 下推：纯 URL 必要条件、无匹配、满页、部分匹配、剩余全不匹配、并发插入/淘汰；未证明安全则不用该优化。响应条件不得错误下推而漏掉后续更新。
7. 规则 selected/order/read-back、局部优先、原生单值/多匹配合并、同名 scoped Values、配置未变 no-op。
8. Whistle/starting 安装发现、运行身份、进程/sidecar 清理。未知版本/布局不猜测兼容。

本轮已在官方安装包 Whistle 2.10.9 上完成静态源码和隔离 VM 核查：`composerTime` 仅时间字段；不存在时省略；不带 `startTime=-1` 会意外带回数据；看到 endTime 后记录仍可能被淘汰。还未完成生产 Go 适配器或实际 HTTP 的这组契约测试。

原基线验证 Whistle 2.10.5，性能实验使用 2.10.9。不要把两个版本的某一项成功外推为所有私有 API 已兼容；明确支持矩阵，能力不满足时显式失败，不以恢复第二缓存兜底。

### M1：CLI/协议/状态与所有权基础

- 固定 Go namespace、Whistle storage prefix、schema/runtime 标识和实际路径。
- 建立安全状态读写、稳定版本缓存、锁顺序、恢复 checkpoint、typed error 和输出上限。
- 参数、format、取消、EPIPE、help/version 的无副作用路径先验收。
- 为后续模块先定义窄端口：clock、filesystem/state、process identity/control、Whistle HTTP、output。
- 源状态、正文、身份 token 不进入普通日志；错误保留可安全公开的具体阶段和 reasonCode。

### M2：Session 与配置能力

- 迁移完整 Session 命令面与目标选择，不静默回退显式错误目标。
- 迁移 Record/Rules/Values 的既有配置能力，保留离线配置、desired/materialized 和恢复语义。
- Round 变为局部规则激活元账本，去掉 data-store/drain/Collector ack。
- 所有副作用前纯预检输入与容量；read-back 验证后才宣告生效。
- 先完成 config/process 单元与 fixture 测试，再跑新建、复用、失败恢复和清理 smoke。

### M3：按需历史查询与回放

- Whistle cache adapter、标准化、过滤、投影和有界历史扫描。
- Go regex 原生实现；保留既有 filter DSL/tokenization/字段/别名，只明确改变 regex 引擎能力。
- 保留每批 250ms/search 总 5s 的既有求值预算。Go regexp 本身不可 context 中断，按总设计使用命令独占的短命 Go worker，不是 JS fallback；验证超时、父进程异常退出、EOF 和取消后都不留子进程或求值工作。
- 保留 per-field unknown/truncated/unavailable 与 HTTP/CONNECT 区分，不把没有匹配当成数据一定完整。
- Replay 从当前可信源取完整请求；保持授权边界及 effect-unknown，不把重读/恢复变成真实业务重发。

### M4：观察与就绪协议

- producer 必须在实际等待前交付 ready，不是结果完成后追加一个字段。
- 每观察者独立 cursor/候选/目标/deadline，锁定后只跟踪同一 ID。
- 5s 核对仅在观察期，覆盖本观察仍可能匹配的非终态候选与锁定目标；已证明无关的条目不跟踪。候选消失不能静默退化成 timeout；锁定足够目标后退休其余候选。候选/锁定/终态提示/最终结果交付分开。
- 取消、超时、局部缺失、规则停用、源身份变化及其他观察者继续运行都有回归。
- 新请求发现成本另测，不能套用静态已知 ID benchmark。

### M5：flavor、诊断、feedback、skill

- 默认 distribution；personal 编译包含反馈与正则专项统计。禁止运行时开关把公开版本变成个人版。
- 分发构建不链接/注册个人命令，不提供个人参考文档；不是仅隐藏帮助。
- personal 正则诊断只做低频安全计数，包含成功分母和记录范围，不保存原始正则/流量。
- personal feedback 本地持久保存并返回真实回执，独立于 Session；明确失败，不自动联网或清空历史。
- 由同一内容源生成/嵌入不同 flavor 的 skill；更新 Go 语义，不继续发“尚未实现”的过渡文案。

### M6：系统回归、性能与交付

- 两种实际二进制分别执行命令/帮助/skill/错误路径。
- 只在隔离环境跑真实 Whistle 测试，检查所有本次资源退出、目录无非预期残留。
- 性能报告含 CPU、内存、查询延迟、读取字节量、观察就绪/检测延迟及长期 goroutine/FD 数。
- 文档准确列出已通过、失败、跳过和上游限制；没有本次验证不能复用早期原型的通过数字。

如果委托多个实现 Agent：先定共享模型/端口，再按 Session、配置、Traffic、CLI/打包分配不重叠文件。最终集成由一个 Agent 负责。不要并行覆盖同一个构建目录后运行真实进程；本轮曾因此产生导出缺失与清理失败。

## 4. 最低测试矩阵

| 验证组           | 必须覆盖                                                                                                                                                                                 |
| ---------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| CLI 基础         | 35 个既有 leaf、已有别名、全局参数位置、help/version、未知命令、format/pretty、精确退出码和 hints                                                                                        |
| namespace/所有权 | 非当前 namespace 的 state、同名 Session、旧 UUID、未知 schema、PID reuse、未知 identity、端口冲突、symlink、错误根目录；断言不写旧文件、不 signal 旧进程                                               |
| 生命周期         | new/start/stop/kill 成功与逐步失败，幂等重试只补未完成步骤；CLI/观察退出不带走代理；stop active Round guard 沿用                                                                         |
| 规则和值         | Session/Record 隔离、同名 Values、局部优先、原生合并、定义修改保留、apply replace/merge、无变化不写、reset 只 Rules、离线编辑、drift/rebuild 约束                                        |
| Round            | 仅规则激活账本，无 capture Store/cursor/saturation 虚构字段；stop 不 drain、不结束观察；remove 不删 Whistle cache                                                                        |
| 历史读取         | 有限分页、并发更新/淘汰、cursor 失效、源换代、空结果、超大字段/响应、严格 UTF-8/base64、压缩、CONNECT、metadata 非单调                                                                   |
| 过滤             | substring、布尔优先级、全部字段与别名、i/m/s/u 映射、Go 不支持构造、Unicode 差异、unknown 三值逻辑；worker 编译一次、批次/字节上限、硬 deadline、取消/父 EOF/异常退出无残留              |
| 观察起点         | ready 前不触发测试；起点前历史不命中；起点后新请求不因启动竞态静默漏掉；不以 start 帧/PID/sleep 当 ready                                                                                 |
| 目标跟踪         | 首次选中同一 ID，到 complete/失败/aborted；最终条件变 false/unknown 如实返回；不换请求凑成功                                                                                             |
| 最终结果         | endTime 提示后读取失败、目标淘汰、正文暂未就绪/截断、同 URL 新请求出现；只能交付该目标的真实可用事实                                                                                     |
| 并发观察         | 两个目标、重叠目标、一个失败另一个继续、Session 级故障各自结束、规则停用仍观察、一个取消不清另一个状态                                                                                   |
| 核对             | 5s、有观察才运行、相关候选/目标都覆盖、静态无关条目不登记；候选消失不能伪 timeout；锁定够数后退休多余候选；业务读取覆盖核对、终态后淘汰只统计                                            |
| 输出/取消        | ready 即时 flush、NDJSON 顺序、必填 source/completeness/filterDiagnostics/firstMatchedAt、最多一次终态、count+ready+summary 预算、timeout exit 0、取消 exit 1、EPIPE、慢消费者无无界缓存 |
| Replay           | 完整/空/无 body、截断/不可用/非法 base64、非 HTTP(S)、headers 不完整、effect-unknown 与取消后不得重试或宣称未发送                                                                        |
| feedback         | personal 无 Session/Whistle 也可提交，UTF-8/大小/schema、可选 SessionId、预算满/权限失败真实报错、回执、并发、本地安全路径、kill Session 不删反馈                                        |
| 正则日志         | personal 的成功分母/失败分类、不逐 capture 写、日志失败不改业务结果；表达式/URL/Token/body/transcript 不进入日志                                                                         |
| 分发隔离         | distribution help 无 feedback、实际调用失败、env/隐藏参数不可开启、无专项统计文件、私有 reference 不能绕过列表读取；公共错误/诊断/regex 指引正常                                         |
| skill            | 离线可读、无 Session/Whistle/cwd 依赖、无路径穿越、全部 reference 可读、两 flavor 内容正确、命令例子与真实帮助一致                                                                       |
| 长时间运行       | 观察结束后 FD/goroutine/timer 不随轮数累积；API 卡住有总 deadline；无观察无流量轮询；CPU/RSS/bytes 报告与负载对应                                                                        |

健康等待还须逐格覆盖 COMMANDS §1.1.1：初始 stopped/needs-recovery/busy/身份未知不 ready；显式 stop/kill 的可信终态 exit 0；自然死亡、状态无证据消失、源换代与过渡停滞 exit 1；非致命警告只在事实变化时输出，不因 observedAt 变化刷屏。KillData v2 必须没有 collector/captures 假字段。

### 4.1 实际资源路径的硬断言

- 隔离 smoke 在 spawn 前验证**实际解析的** Whistle data/storage/CA 与 Starting/config 根都位于本次临时环境，不能只检查 HOME/WHISTLE_PATH 环境变量已设置。
- 在临时 fixture 中模拟两个客户端共用同一 CA authority、各自使用独立 logical storage。Go new/start/stop/kill 后断言旧 storage 与共享 CA/key 的内容及身份未被覆盖或删除。
- 生产共用真实 CA authority 不等于“全部物理资源隔离”。不得为测试方便擅自改生产证书根，也不能用“namespace 隔离”授权删除共享目录。

## 5. 既有测试如何复用

旧源码和测试是行为证据，不是要求逐行保留所有内部机制：

- 规则/值/Session/安全/回放的正常与异常用例尽量作为 Go 黑盒/领域 fixture 迁移。
- Live/Round Store、Collector routing/ack、磁盘 captures、JS Worker/Proxy/WeakMap 等旧实现专属测试不能强行搬成新产品需求。
- JS 病理正则旧测试可能期待 Worker timeout；Go 可以在线性时间返回真实匹配结果，不应为了“同码通过”伪造 timeout。
- 将改动导致的期望变化逐条映射到 R 编号和命令数据版本，不能批量删失败测试而不说明原因。
- 不用 Go map 的随机迭代改变公开数组顺序。Rule name 的稳定 ASCII 排序、matchedRules/重复 header 的既有次序和重复 JSON key 拒绝都要按源码/测试迁移；流量正文原字节不能套用 Values 配置的 LF 规范化。
- 源码与旧规格不一致时先核实：例如当前 rebuild 无 active Round、当前 Store 已内存化、别名 b:/matchedRules 已存在。
- 保留旧 wait 的批内 startedAt DESC/ID tie-break 目标选择；多目标按终态可交付顺序流式输出及 selectionIndex 是新协议明确变化，不能混淆选择与输出顺序。

## 6. 性能证据的使用限制

参见 [已有结果](benchmarks/RESULTS.md)。3000×64KiB、20s 复验下，5s 元信息核对单轮约 37ms/1.49MiB；完整正文约 1.34s/253MiB。它说明不应为统计反复传正文，不是最终 Go 产品的时延预算。

新的验收报告至少区分：静态已知 ID 核对、真实新请求发现、在途响应更新、body filter、两个及更多观察者、上游缓存压力。标明压缩策略、采样口径、前后台负载、完成/跳过轮次与错误；不拿未扫完、漏掉数据或禁用校验当性能收益。

阈值建议以相同 fixture 下基线/新实现对照报告为依据；不得宣称现有短时实验已证明所有长期 Session 故障消失。若出现明显回归，先找重复读取/复制/序列化和预算问题，不擅自退回第二缓存或换正则引擎。

## 7. 文档与产物验收

建议运行（具体包路径以实际 Go 组织为准）：

```bash
gofmt -l <Go 源码目录>
go vet ./...
go test ./...
go test -race ./...
go test -tags personal ./...
# 构建并烟测 distribution/personal 两种真实产物
# 在独立临时环境顺序执行 HTTP/HTTPS、规则、观察、清理和升级隔离测试
```

构建脚本应明确两种 flavor；普通构建默认 distribution，冲突 flavor 配置不能误生成可分发的 personal 产物。不要将编译产物、node_modules、证书、流量数据、原始日志或凭据加入源码提交。

交付必须同时包含：

- Go 源码及两 flavor 构建方式。
- 命令/输出兼容变更表，尤其观察 NDJSON、ready、终态、`--round` 和第二缓存参数。
- 与真实产物一致的 skill，personal feedback 使用说明与两版公共正则说明。
- 本轮交付明确的 Go 构建产物，不自动发布 registry 或覆盖全局入口。
- 可复核的测试、性能、资源清理结果及仍存在的上游限制。
- 不接管旧运行实例、不覆盖全局入口；运行实例由其所有者通过匹配的客户端授权停止/管理。
- Go metadata/storage namespace 隔离不能擅自替用户更换生产 Whistle/CA 根；只管理自己拥有的资源，不删除共享证书根。

## 8. 设计交付复审

已完成两条独立只读审查及修订后的复核。发现并关闭的问题包括：相关非终态候选的核对范围、旧批内选择顺序、观察事件的完整字段、健康等待的状态/预算合同、KillData v2 资源字段、实际 storage/CA 路径验收及 Markdown 表格。

本轮也校验了文档链接、表格列数及 JSON/JSONL 示例的字段与顺序。以上仅是设计验证，不代表 Go 产品代码、真实 flavor 产物或生产行为已通过测试。

## 9. 开工时不要再做的事

- 不再问是否保留已有 Values 作用域、组内修改是否持久、普通 CRUD 是否需要。
- 不把“取消第二缓存”扩成删除局部规则/Values/回放等能力。
- 不承诺 Whistle 存活、cursor 存在或补拉成功就代表零遗漏。
- 不将 personal feedback/正则专项统计偷偷带进 distribution，也不把普通错误诊断一起删掉。
- 不因为任务是 Go 重写，就未经批准引入数据库、遥测服务、JS 兼容层、全局守护服务或新的 Agent 集成体系。
- 不把本设计的工程建议伪装成用户逐字确认；有真实冲突时只提出新的必要决策，不重开整轮旧行为访谈。
