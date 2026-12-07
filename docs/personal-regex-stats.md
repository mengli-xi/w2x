# personal 正则专项统计

- 实现：sink 在 `internal/personal/regexstats`（只被 `cmd/w2x/spec_personal.go` import），命令层端口在
  `internal/commands/traffic`（`Deps.RegexStats`）
- 依据：[ADR 0014](adr/0014-go-regexp-diagnostics.md)、[ADR 0020](adr/0020-checkpoint5-flavor-feedback-skill.md)
  R39 与「工程默认」的正则统计存储一条、[traffic-filter.md](traffic-filter.md) §3.3
- 只有 personal 产物产生这些记录。distribution 不链接 sink，命令层的 `Deps.RegexStats` 恒为 nil。

用户目标是判断「正则用得多不多、Go 原生正则不够用的场景常不常见、是否有命令撞上求值预算」，不是保存
业务流量。因此记录的单位是**命令**，粒度只到稳定的分类字段。

## 1. 记录单位与分母口径

`traffic search` 带过滤表达式、`traffic wait`（过滤式必填）每执行一次，命令结束时写一行，不论表达式里
有没有正则：

| 命令终态 | 是否记录 | 说明 |
| -------- | -------- | ---- |
| 成功（exit 0） | 记 | `terminal.status = ok`，包含 `regexCount = 0` 的“没有用正则”命令 |
| usage 错误（exit 2） | 记 | 过滤式语法错误、Go 不支持的构造、`--limit`/`--count`/`--round` 等其他参数错误 |
| 求值超时 / 取消 / 运行失败（exit 1） | 记 | 终态带 `category`/`code`，例如 `operational``FILTER_EVALUATION_TIMEOUT` |
| 输出失败（exit 1）：stdout 已关闭、start 帧或最终 envelope 写不出去 | 记 | 终态 `output` / `CLI_OUTPUT_FAILED`，与命令诊断日志对同一情形的归类一致 |
| `traffic search` 没有过滤表达式 | 不记 | 没有发生过滤使用，不属于统计单位 |
| `traffic detail` / `traffic replay` / `session` 等其他命令 | 不记 | 只有带过滤式的 search/wait 是统计对象 |
| 进程被 `kill -9`、崩溃、被 `os.Exit` 提前终止 | 不记 | 没有收尾就没有记录，见 §5 |

记录本身由框架的**命令终态钩子**（`cli.Handler.Terminal`）收尾：记录器在命令开始执行、写任何输出
之前建立，退出码确定之后恰好写一行。因此成功、准备阶段失败、start 帧写失败、输出失败与观察/扫描
失败都只有这一个收尾点，没有任何“为了写记录而继续执行”的路径（start 帧写失败的命令不会继续扫描
缓存或开始观察）。

分母口径：

- **带过滤式的命令数** = 本文件的命令记录数（每条带过滤式的 search/wait 恰好一行）。
- **用到正则的命令占比** = `regexCount > 0` 的命令数 / 全部命令记录数。
- **不支持占比** = 至少有一个 `outcome = unsupported` 的命令数 / `regexCount > 0` 的命令数；
  `construct` 再给出具体不支持构造的分布。
- `regexCount` 是**本次实际发生的编译尝试次数**，不是表达式里写的正则个数：编译在第一个失败处停止，
  所以失败命令的这个数可能小于表达式里的正则数量。判断“是否用了正则”不受影响（`0` 与非 `0` 的边界
  仍然可靠），但不要把它当成正则谓词计数。
- 只有能解析到执行阶段的命令才有编译事件。`--round`、`--limit`、`--count`、`--timeout`、`--select`
  等参数在过滤式之前被拒绝时，记录里的 `regexes` 是空数组，`regexCount` 为 0 —— 它们仍然计入分母，
  因为“这条命令带了过滤式”。DSL 层的语法错误（例如 `resB:/post/g` 的非法 flag）在解析阶段就失败，
  同样没有编译事件。ndjson/text 格式的 search 把 start 帧写在过滤式校验之前，所以 stdout 在 start
  帧就写不出去时这条命令只计入分母、没有编译事件；wait 的准备阶段先于 start 帧，不受影响（见 §5）。

## 2. 存储

```
<HOME>/.w2x/go-v1/personal/
└── regex/
    ├── stats.ndjson       # 活动文件，单文件上限 1 MiB
    └── stats.ndjson.1     # 轮转后的上一份
```

- 路径来自 `storage.Paths.PersonalRegexDir()`：随状态一起搬迁，`session kill` 不会删它。
- 目录 0700、文件 0600，逐级用 `storage` 的 owned 目录原语创建并校验；路径上出现符号链接或非普通文件
  时放弃本次写入，不顺着链接写。
- 单个文件超过 1 MiB 就轮转：`stats.ndjson` 改名为 `stats.ndjson.1`（覆盖上一份），新建活动文件重新
  写一行 meta。因此占用上限约 2 MiB。
- 每次 `Flush` 重新打开文件并**用一次 `write` 写完一整行**（`O_APPEND`）。POSIX 保证 `O_APPEND` 下的
  单次 write 是“定位到末尾并写入”的原子操作，所以多个命令并发追加不会互相插入半行，不需要额外的锁，
  也不会留下被某个崩溃命令持有的锁文件。
- 写入不 fsync：统计不是业务事实，崩溃或断电最多丢最后几行，不需要为它付出持久化代价。

## 3. 记录格式

文件是 NDJSON：每行一个 JSON 对象，UTF-8，`\n` 结尾。字段名固定，新增字段只能追加（读方按名字取值）。

### 3.1 meta 记录

每个文件（含轮转后的新文件）以 meta 记录开始，声明本文件的记录范围起点：

```json
{"recordType":"meta","since":"2026-11-09T10:00:00.000Z","version":"v0.4.0","flavor":"personal"}
```

| 字段 | 含义 |
| ---- | ---- |
| `recordType` | 固定 `meta` |
| `since` | 本文件开始记录的时间（UTC，毫秒）；本文件里的命令都发生在这个时间之后 |
| `version` | 写入时的 w2x 版本号（不带 personal 后缀） |
| `flavor` | 固定 `personal` |

**统计范围 = 本文件最早的 `since`。** 正常串行写入时每份文件恰好一行 meta 且位于首行；如果多个命令
并发地第一次写同一个空文件，每个都看到空文件时会各写一行 meta，此时文件里会有多行 meta，每一行都
声明一段范围的起点。汇总时取最早的 `since`，不要假设“只有一行 meta”。

### 3.2 命令记录

```json
{"recordType":"command","at":"2026-11-09T10:03:12.480Z","version":"v0.4.0","flavor":"personal",
 "descriptor":"traffic.search/2","regexCount":2,
 "regexes":[{"field":"res.body","flags":"i","outcome":"compiled","construct":""},
            {"field":"url","flags":"","outcome":"unsupported","construct":"lookbehind"}],
 "terminal":{"status":"error","category":"usage","code":"FILTER_REGEX_UNSUPPORTED"}}
```

| 字段 | 含义 |
| ---- | ---- |
| `recordType` | 固定 `command` |
| `at` | 命令结束并写入记录的时间（UTC，毫秒） |
| `version` / `flavor` | 同 meta |
| `descriptor` | 命令身份 `<id>/<dataVersion>`，当前只有 `traffic.search/2` 与 `traffic.wait/2` |
| `regexCount` | `regexes` 数组长度，即本次实际发生的正则编译尝试次数（可以是 0） |
| `regexes` | 每次编译尝试一条，顺序与 AST 中谓词出现顺序一致；没有正则时是 `[]`（不是 `null`） |
| `terminal.status` | `ok` 或 `error` |
| `terminal.category` / `terminal.code` | 仅 `status = error` 时出现，取值与输出给 Agent 的错误完全一致 |

`regexes[]` 的元素：

| 字段 | 含义 |
| ---- | ---- |
| `field` | 该谓词匹配的字段：`url`、`domain`、`method`、`status`、`req.headers`、`res.headers`、`req.body`、`res.body` |
| `flags` | 表达式里写的 flags，只可能是 `i`/`m`/`s`/`u` 的子集，没有时为 `""` |
| `outcome` | `compiled`（成功分母）、`unsupported`（Go 不支持但 JS 合法）、`syntax-invalid`（语法错误）、`limit-exceeded`（超过指令数上限） |
| `construct` | `outcome = unsupported` 时的固定构造类别（`lookahead`、`lookbehind`、`backreference`、`identity-escape`、`unicode-property`、`atomic-group`、`unicode-escape`、`control-escape`、`escape-e`、`escape-end-text`、`negated-empty-class`、`repeat-limit`），其他情况是 `""` |

`terminal` 的常见取值（与 [traffic-filter.md](traffic-filter.md) §1、DESIGN §7 的错误码一致）：

| 场景 | `category` | `code` |
| ---- | ---------- | ------ |
| 成功 | — | — |
| 过滤式语法错误 / DSL 层拒绝 | `usage` | `FILTER_SYNTAX_INVALID` |
| Go 不支持的构造 | `usage` | `FILTER_REGEX_UNSUPPORTED` |
| 过滤式超过上限 | `usage` | `FILTER_LIMIT_EXCEEDED` |
| 求值预算用尽 | `operational` | `FILTER_EVALUATION_TIMEOUT` |
| 命令被取消（Ctrl-C、SIGTERM、调用方取消） | `operational` | `CLI_COMMAND_CANCELLED` |
| 输出已坏（stdout 关闭、start 帧写不出去） | `output` | `CLI_OUTPUT_FAILED` |
| Session 未运行 / 换代 / 读取失败 | `operational` | 对应的 Session 或 traffic 错误码 |

## 4. 绝不写入的内容

正则源码、过滤式原文、URL、域名、header、body、Session ID、traffic ID、argv、错误消息正文都不写入。
正则本身可能包含 Token、Cookie 或业务字面量（ADR 0014），因此 `regexes[]` 只有字段/flags/分类，
`terminal` 只有 category/code。写失败的原始错误也不写入，也不出现在命令输出里。

## 5. 已知限制

- **`kill -9` 的命令不会写入。** 记录在命令收尾时写；进程被 `SIGKILL`、崩溃或绕过收尾直接退出时，
  这条命令没有记录。统计因此是“能正常收尾的命令”的样本，不能当成全量用户行为统计。
  多个命令同时第一次写同一个空文件时也可能出现多行 meta（见 §3.1）。
- 进程在 `write` 中途被杀时，最后一行可能不完整：按行解析并跳过解析失败的行即可。
- **search 的 stdout 在 start 帧就坏掉时没有编译事件。** ndjson/text 格式的 search 先写 start 帧、
  再进入 handler 做过滤式校验；写不出去时命令立即以 `output`/`CLI_OUTPUT_FAILED` 结束，没有发生编译，
  因此这条记录只有分母意义（`regexCount = 0`）。这是“输出先于校验”的必然结果，不为统计重跑校验。
  wait 的 start 帧在准备阶段之后发出，过滤式已经编译过，不受影响。
- 写入失败（目录不可写、磁盘满、路径被占）一律吞掉，命令的输出与退出码不受影响，也不会输出 warning；
  这类失败无法从 CLI 输出中发现，需要用户自查文件是否在增长。
- 并发轮转可能发生两次：后一轮转会覆盖上一份，丢掉少量记录。这是统计为“尽力而为”的代价，换来不需要
  跨进程锁、也不会被崩溃的命令挡住。
- 统计只覆盖本机 personal 产物，不上报、不联网；`session kill` 不会删除它，只有用户自己清理
  `~/.w2x/go-v1/personal/regex/`。

## 6. 汇总

按行解析不需要特殊工具，例如统计“用正则的命令占比”与“不支持构造分布”：

```bash
f=~/.w2x/go-v1/personal/regex/stats.ndjson
# 命令总数与用了正则的命令数
awk -F'"recordType":"command"' 'NF>1{n++; if ($0 !~ /"regexCount":0/) r++} END{print n, r}' "$f"
# 不支持构造的分布
grep -o '"construct":"[a-z-]*"' "$f" | grep -v '""' | sort | uniq -c
```

读取时必须跳过 meta 行（`"recordType":"meta"`）和解析失败的行，并按 §3.1 取文件里最早的 `since`
作为覆盖起点；上一份文件（`stats.ndjson.1`）是一个独立文件，有自己的 meta。