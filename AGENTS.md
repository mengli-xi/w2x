# w2x 实现指南

本文件适用于本仓库的代码、测试、文档和随包发布的 `skills/`。若具体任务说明与本文件冲突，
以用户最新确认并写入任务说明的要求为准。新增依赖仍须获得授权。

## 常用命令

```sh
make build                       # distribution，bin/w2x
make build-personal              # 开发专用，bin/w2x-personal
make check                       # 格式、vet、默认/race/personal 测试、flavor 与两种构建
# 使用已有 Node/Whistle；用例内部隔离 HOME、WHISTLE_PATH 和 workspace：
W2X_TEST_NODE=<node 路径> W2X_TEST_WHISTLE_CLI=<whistle.js 路径> \
  go test -tags integration -timeout 15m ./internal/commands/session ./internal/commands/rules ./internal/commands/profile
# 验收脚本会调用 setup，先确认运行时已就绪；每次用新的短临时 HOME：
W2X_CP1_HOME=<临时 HOME> bash scripts/acceptance/checkpoint1.sh
# checkpoint2.sh … checkpoint5.sh 对应 W2X_CP2_HOME … W2X_CP5_HOME
W2X_PROFILE_HOME=<临时 HOME> bash scripts/acceptance/profile.sh
make release VERSION=0.0.0-test
python3 scripts/release/test-build.py dist 0.0.0-test
python3 scripts/release/test-install.py dist 0.0.0-test
```

构建隔离见 [flavor](docs/flavor.md)。集成测试的宿主机条件、环境开关和全部验收入口见
[acceptance](docs/acceptance.md)。发版与安装测试见 [release](docs/release.md)；安装测试只用本地 HTTP
和临时目录，不进 `make check`，不读写真实安装目录。上面的尖括号参数须换成实际路径，不要原样执行。

## 1. 项目目标

`w2x` 是面向 AI/Agent 的 Whistle CLI，通过封装 Whistle HTTP API，为 Android 和 iOS 测试闭环提供
可复用的代理会话、规则与值管理、局部规则激活、流量查询、等待、详情和请求回放。

CLI 的首要属性是行为明确、输出稳定、失败可诊断、状态可恢复。流量历史来自 Whistle 缓存，
不维护第二份正文缓存。不要为了 happy path 牺牲生命周期正确性、数据完整性或所有权安全。

## 2. 开始任务前

1. 按[文档索引](docs/README.md)阅读任务相关的总设计、命令契约、专题文档、ADR 与验收说明。
   已确认的最新决定优先，工程建议与用户决定分开记录，不重新访谈未变化的已确认行为。
2. 检查当前工作树，只修改授权范围，保留已有变更。
3. 明确本次输入、输出、错误语义与非目标；真实规格冲突先报告，不擅自补全产品决策。
4. 一次只实现任务明确授权的框架、命令或能力，不注册未实现的占位命令。
5. 如获授权进行协作，文件责任与验证边界必须清晰；最终交付者负责范围、整合和验收。

## 3. 架构与实现质量

- 使用明确的 Go 类型与窄职责包，错误通过 `error`、`errors.Is/As` 和稳定协议错误表达。
  不用不安全转换、空值默认或吞错掩盖状态不变量，原始凭据与底层异常文本不进入公开错误。
- CLI 参数由已选的 cobra/pflag 解析，不手写 argv 解析器。参数适配、用例、领域模型、Whistle HTTP、
  本地持久化和进程控制分层；核心逻辑不依赖终端 IO 或 cobra 对象。
- 外部依赖通过明确端口注入，使核心测试无需真实 Whistle、网络、系统时钟或进程表。
- 禁止隐藏全局可变状态、隐式默认 Session、静默 fallback 与不可观测降级；影响可信度的事实显式返回或持久化。
- 错误保留稳定机器可读 code、清晰 message 和安全上下文；不将不同异常统一为模糊的操作失败。
- stdout 只写契约输出，不写调试与进度噪音。JSON/NDJSON/text、hint 与退出码遵循 Go 命令协议。
- 持久状态用安全原子写、版本化严格解码、权限与路径校验；进程、锁、规则效果与清理须考虑取消、
  中断、并发、幂等和恢复。持锁副作用开始后必须等明确收尾，不遗弃仍在执行的 mutation。
- 不凭猜测使用 Whistle 私有 API。以支持版本源码、已确认契约和可复现探针为依据；未知版本或能力
  不足显式失败。信号和删除必须证明归属，unknown 不等于 gone，不能扩大删除或停止范围。
- Go 的 `context` 取消只收尾本命令，不隐式停止复用 Session；回放 effect unknown 不自动重发。

### 面向未来场景

识别已确认的扩展轴（命令、Whistle 能力、输出、Session 复用与多轮 Record），保留清晰模块边界，
不提前实现未授权功能或建立推测性通用框架。只有当前需求或已确认近期场景出现第二个变化来源时再抽象，
用职责命名，不用含糊的 Manager/Helper/Utils。

禁止以下取巧方式：

- 将协议、路径、端口、超时或状态目录散落硬编码在业务逻辑里。
- 依赖调用顺序、当前目录、默认会话或残留进程等隐式前提。
- 用 sleep 代替 ready、checkpoint 或可证明的状态条件。
- 用不可验证/不可恢复的整段覆盖替代已有的局部更新协议。
- 为通过测试削弱类型、跳过错误分支、减少契约校验或伪造成功。
- 复制相似逻辑而不复用已经稳定的公共语义。

## 4. 中文注释规范

- 包、类型、接口及核心模块说明职责、边界和不负责什么。
- 核心/公共方法说明用途、关键输入输出、前置条件与失败语义；导出标识用以其名称开头的 Go 文档注释。
- 对重要判断、迁移、锁/并发、重试、幂等、原子写、兼容和 fallback，解释约束及违反后的后果。
- 中文准确简洁，代码标识符、协议名和固定术语可保留英文；不逐行翻译赋值或循环。
- 行为改变同步相邻注释；不保留临时调试过程、失效历史或错误注释。

## 5. 测试与验证

- 新行为覆盖成功、非法参数/状态、外部依赖失败及恢复清理；修缺陷先增加能复现的失败测试。
- 解析、状态机、规则渲染、游标、projection 和输出 envelope 用单测覆盖核心边界；文件、HTTP、时钟、
  进程操作用可控 fixture 或适配器。单测不依赖机器上已运行的 Whistle。
- 不删除、跳过或弱化现有断言来通过变更。公开兼容 fixture 用合成身份保留已交付 wire 形状与严格校验。
- 交付至少运行 `make check`：格式、vet、默认/race/personal 测试、flavor 检查及两种构建。
- 涉及真实 Whistle、生命周期或配置效果时，再运行相应 `go test -tags integration` 及隔离验收脚本，
  入口见 [验收说明](docs/acceptance.md)。集成测试只用临时 HOME、WHISTLE_PATH、workspace 和
  本地 HTTP fixture，不读写用户真实状态、不安装设备证书、不操作现有实例。
- 受限环境明确 skip 的用例不能写成通过；报告原因与宿主机补验命令，不绕过权限或修改测试规避限制。
- 命令/帮助变化还要检查相关 `--help`、成功路径与失败退出码；skill 变化验证两种 flavor 的真实嵌入内容。

## 6. 文档同步

命令分发、命令或状态协议变化，在同一变更中同步：

- `README.md` 面向使用者，用英文说明要求、安装、快速上手、命令总览、输出与退出码、状态位置和卸载；契约与开发细节放在 `docs/`；
- `--help` 的参数、默认值与简短说明；
- `docs/` 的命令、schema、生命周期、错误语义、架构和恢复契约；
- `skills/` 和指定运维文档的版本依赖、能力限制与排障指引。

示例不使用未实现选项。内部重构确实不影响文档时，在交付中明确说明“无需更新文档”及原因。

## 7. 变更纪律

- 只修改任务范围，不顺手重构、全仓格式化或升级依赖。
- 只有任务明确授权时才切换分支、提交、推送或改写历史。
- 不提交依赖目录、构建产物、coverage、临时 prompt、运行日志、凭据、证书、本地会话或审计原始数据。
- 完成后列出修改文件、关键设计、迁移内容、验证结果、限制和后续必要验收。

### 7.1 提交说明格式

每个提交只做一件事，说明按下面的格式写：

- 首行 `type(module): 做了什么`，写这次改动带来的结果，不超过 72 列（一个汉字算两列）。不写「优化」「完善」「修复问题」这类看不出改了什么的词，也不写任务序号（「T3」「阶段一第 4 步」）。
- `type` 取 `feat`（新功能）、`fix`（修缺陷）、`refactor`（调结构、不改外部行为）、`perf`、`docs`、`style`、`test`、`build`、`ci`、`chore`、`revert`；`module` 写受影响的模块，例如 `session`、`whistle`、`lock`、`cli`。
- 首行说不全时空一行再写正文。正文先写外部可见的行为变化，多件事再分点，每点一件事；改动原因从首行和代码看不出来时补一两句，只写有依据的原因。
- 正文不写测试情况和审查过程（如「根据审查意见修改」），不逐项罗列函数名、文件名，不加 Co-Authored-By 或 Authored by 行。
- 改动混有几件互不相关的事时拆成多个提交。

示例：

```
fix(session): 空的 --port= 与 --req-cache-size= 按非法输入拒绝

原来空值被当成「未指定」，session new x --port= 会按自动端口建出 Session。
```

## 8. 完成定义

只有同时满足以下条件才算完成：

1. 实现与已确认契约一致，没有扩展到未授权功能。
2. 架构边界清晰，不以短期取巧破坏已知扩展场景。
3. 中文职责与关键原因注释完整、准确。
4. 自动化测试覆盖核心行为及主要失败路径，现有安全保障不削弱。
5. 使用文档、帮助及技术契约已同步。
6. `make check` 和必要集成/CLI 验收通过；受限环境的 skip 和宿主机补验明确列出，不伪称全通过。
7. 如实报告限制、风险与未完成项，不把降级或不确定状态表示为成功。
