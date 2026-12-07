# ADR 0020：检查点 5（flavor、诊断、feedback、skill 与性能收口）的实现决定

状态：已采纳（2026-11-09）

检查点 5 实现 distribution/personal 两种构建的差异、`w2x skills get`、personal 的 `w2x feedback` 与正则专项统计、两版共有的 Session 命令诊断日志，按实际命令面重写随包 skill，并收口性能报告与系统回归。动工前核对了 HANDOFF M5/M6、DESIGN §8–§9、COMMANDS §1.4/§1.5、ADR 0014–0019 与早期原型。下面几处需要定下来，与 DESIGN、COMMANDS、HANDOFF、ADR 0014–0016 冲突时以本 ADR 为准。

## 用户决定

| 编号 | 决定 |
| ---- | ---- |
| R36 | **提供 Session 命令诊断日志，两种 flavor 都有**。R12 定了「原故障诊断两版都有」，检查点 1–4 尚未实现。每条能解析到已有 Session 的命令结束时，向 `go-v1/sessions/<uuid>/diagnostics/events.ndjson` 追加一行：时间、版本、flavor、descriptor、成功或 category/code、耗时、lifecycle、sourceEpoch（运行代次）。目标 Session 的解析只读，不触发 attachment 修复；`session new`、`session list` 不记。单文件 3 MiB 轮转、保留上一份，每个 Session 最多约 6 MiB；`session stop` 保留，`session kill` 随 Session 目录一起删除。写失败不改命令输出和退出码。 |
| R37 | **`--version` 只给 personal 加标记**：distribution 仍只打印 `<version>`，personal 打印 `<version> (personal)`。 |
| R38 | **feedback 增加两个可选字段 `command` 与 `impact`**。`command` 是 Agent 自己填写的完整命令行字符串，CLI 不自动抓取 argv，只做长度与 UTF-8 校验；personal skill 要求 Agent 填写前把凭据、token、Cookie、签名参数替换成 `<redacted>`。`impact` 写这个问题影响了任务的哪一步。必填仍是 `type/summary/expected/actual`；未知字段报 usage 错误，不静默丢弃。COMMANDS §1.5「禁止提交完整 argv」相应改为「完整命令可选，由 Agent 脱敏后填写，CLI 不自动抓取」。 |
| R39 | **正则专项统计以命令为单位，每条带过滤式的 `traffic search`/`traffic wait` 结束时写一行**，不论有没有正则：时间、版本、descriptor、正则个数、每个正则的字段/flags/结果/不支持的构造、命令终态（成功，或 category/code，含求值超时）。不写正则源码、过滤式原文、URL、Session ID。这样「用到正则的命令占比」「不支持占比」「超时占比」都有分母。只在 personal 构建里产生。 |
| R40 | **随包 skill 不写安装渠道**。前置检查改为 `command -v w2x` 与 `w2x --version`，没装就向用户报告，不自己安装；命令报 Whistle 未安装时，经用户授权运行 `w2x setup`。分发渠道定下来后再补。 |
| R41 | **ADR 0016 R20 关闭：不做多个观察者共享发现**。检查点 4 实测 3 个 wait 并行只比 1 个多约 0.3 个百分点 Whistle CPU；共享需要选主或常驻观察进程（接近常驻 Collector），还会丢掉按过滤式的 URL 下推。以后出现大量并行 wait 的场景再评估。 |
| R42 | **ADR 0016 R19（`--req-cache-size` 默认 3000）继续挂起**，由用户用真机测试后决定；检查点 5 的性能报告提供 search 在 3000 与 10000 条缓存下的实测作参考。 |
| R43 | **检查点 5 性能报告补全套场景**：只有背景流量、没有 wait 的对照（拆出检查点 4 中 wait 自身的份额）；`traffic search` 在 3000/10000 条缓存下有无 URL 下推的耗时与读取字节；body 正则逼近 5 s 预算；`traffic detail` 延迟；30 分钟反复起停 wait 的 soak（Whistle 与 w2x 的 RSS、FD、goroutine）；harness 记录 `session stats` 失败原因。R31 的静默老化已由慢速集成用例 `TestIntegrationTrafficWaitReanchorsAfterCacheAgeing` 在宿主机实测通过（ee9379b）。 |
| R44 | **锁争用改为排队加有界等待**。实测同一 Session 上 5 个并发 `rules add` 全部 `SESSION_LOCKED`、一条没加上：通用锁获取后的 artifact postcheck 会让同时起步的竞争者全部让位（`state-foundation.md` §5 记为已知取舍）。改为在通用锁外加按资源的跨进程排队闸门（`flock`，进程退出自动释放），任一时刻只有一个进程在争同一把锁；变更命令遇到锁忙时有界等待（默认 10 s）再报 `SESSION_LOCKED`。行为变化：并发的变更命令从「立即失败」变为「排队依次完成」。feedback 的专用闸门改用这个通用实现。 |
| R45 | **新增采集正确性 harness，作为检查点 5 的硬门槛**。性能 harness 只核对发出与后端收到的条数，不核对每条记录的内容。本地服务带唯一 ID 与真值账本（方法、URL、请求/响应头、正文 sha256 与长度、状态码），覆盖空/小/大/二进制/gzip/chunked 正文与 500、慢响应、中途断开，经代理以不同并发发送几千条；对账 search 的完整性（缓存容量内恰好一次、不漏不重）与保真度（逐字段一致）、超出 reqCacheSize 时清理与 coverage 的表现、wait 在背景流量中不漏不误、detail 与 replay 抽样一致。任何不一致都判失败。 |

## 工程默认（已向用户说明）

- **构建**：Makefile 两个目标清掉外部 build tag，构建后用 `go version -m` 校验产物：`bin/w2x` 带 `personal`、或 `bin/w2x-personal` 不带，都报错退出。personal 专属包只从带 `//go:build personal` 的文件 import，distribution 产物不链接它们；distribution 调用 `feedback` 是未注册命令（usage、exit 2、不落盘），不是隐藏帮助。
- **`skills get`**：契约为 descriptor `skills.get`/1，unary，`--file` 默认 `SKILL.md`，data `skill/file/content/references`，text 输出原文。用 `go:embed` 把 `skills/use-w2x/` 编进二进制；personal 只新增文件（`references/feedback.md`）并在 SKILL.md 末尾追加一小节，distribution 产物里没有这些字节。distribution 读 personal 文件与读任意不存在的文件，得到完全相同的错误。用测试保证 skill 代码块里的命令路径与 flag 都在真实命令树里存在。
- **feedback**：`w2x feedback --file <path|->`，descriptor `feedback.submit`/1。一条一个文件，存在 `go-v1/personal/feedback/<feedbackId>.json`，原子写，目录 0700、文件 0600，预算检查与写入在一把锁下完成；单条 16 KiB、累计 16 MiB，满了报 `FEEDBACK_STORE_FULL` 并保留已有反馈；严格 UTF-8 与严格 JSON（重复 key 拒绝）；`sessionId` 只做语法校验，不读 Session；回执 `feedbackId/stored/path`。不做列表、导出、清空。
- **正则统计存储**：`go-v1/personal/regex/stats.ndjson`，1 MiB 轮转保留上一份，记录起始时间作为统计范围；被 `kill -9` 的命令不会写入，汇总时说明。写失败不影响命令。
- **skill 正文**：不写 ADR/R 编号；数据源、观察起点与生命周期限制集中写在 `references/commands.md` 一节。`matchedRules.operator` 的判读以实测为准（Whistle 源码里 `host` 有自己的 `host` 键，`statusCode`、`file` 等归到 `rule`）。Round 信息只能通过 `record status`/`record rounds` 查看，traffic 命令带 `--round` 报 `TRAFFIC_ROUND_UNSUPPORTED`。
- **验收与回归**：feedback、`skills get`、正则统计在临时 HOME 里验收，不往用户真实的 personal 目录写测试数据。检查点 1–4 的验收脚本加 `W2X_BIN` 覆盖，用同一个 distribution 产物顺序重跑。会启动真实进程的性能实测与系统回归先后执行，各自把产物编到自己的临时目录。

## 取代的旧写法

- ADR 0016 R20：按 R41 关闭。R19：按 R42 继续挂起。
- COMMANDS §1.5「禁止提交……完整 argv」：按 R38。
- skill 与 README 里早期原型的安装命令：按 R40。

## 工作包与依赖

```
WP0 flavor 基础 ─┬─> WP1 skills get 与嵌入 ─────────┐
                 ├─> WP2 feedback ──────────────────┤
                 ├─> WP3 正则专项统计 ──────────────┼─> WP5 skill 与文档定稿 ─> WP8 系统回归与验收脚本
                 └─> WP4 Session 命令诊断日志 ──────┘                          ↑
WP6 性能 harness 扩展（只写代码，可并行）──────────────────> WP7 宿主机性能实测 ┘
```
