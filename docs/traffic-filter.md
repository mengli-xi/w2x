# Traffic 过滤表达式：DSL、三值求值与 Go 正则

- 实现：`internal/traffic/filter`（纯逻辑，不读 Whistle、不做规范化与投影）
- 依据：[ADR 0018](adr/0018-checkpoint3-traffic-query.md) R25/R26、[ADR 0016](adr/0016-implementation-revisions.md)、
  [ADR 0014](adr/0014-go-regexp-diagnostics.md)、[ADR 0021](adr/0021-profile-priority-exact-filter.md) R48、[COMMANDS §5](COMMANDS.md)
- 使用方：检查点 3 的 `traffic search`，检查点 4 的 `traffic wait`（含 `filterDiagnostics`）

本文件是过滤契约：语法、上限、三值语义、正则差异清单、预算模型和 URL 下推规则。
`m:`/`s:` 文法与完全相等语义以 ADR 0021 R48 为准；其余与本文冲突时以 ADR 0018 为准。

## 1. DSL

```text
expression := orExpr
orExpr     := andExpr ("||" andExpr)*
andExpr    := primary ("&&" primary)*
primary    := predicate | "(" expression ")"
predicate  := pattern | field ":" pattern
pattern    := bare | quoted | "/" regex-source "/" flags
```

`&&` 优先于 `||`。整个表达式作为一个 shell-quoted argv 传入。DSL 没有取反运算符，实现不私自添加。相邻谓词必须用 `&&` / `||` 连接，
空格不是隐式 AND，例如方法与状态码组合写成 `m:get && s:2xx`。

| 前缀    | 字段           | 候选内容                                             |
| ------- | -------------- | ---------------------------------------------------- |
| （无）  | `url`          | 完整 URL：scheme、host、可选 port、path、query        |
| `d:`    | `domain`       | URL hostname                                          |
| `m:`    | `method`       | 请求方法                                             |
| `s:`    | `status`       | 响应状态码的十进制字符串                             |
| `reqH:` | `req.headers`  | 请求 header 行                                       |
| `resH:` | `res.headers`  | 响应 header 行                                       |
| `reqB:` | `req.body`     | 请求体文本                                           |
| `b:`    | `req.body`     | 与 `reqB:` 等价的 Whistle 风格别名                   |
| `resB:` | `res.body`     | 响应体文本                                           |

- 字段表是闭合的。`https://...` 这类完整 scheme URL 按裸 URL 子串处理，不当成未知前缀；
  其他未知前缀（例如 `host:`、`ip:`）返回 `FILTER_FIELD_UNKNOWN`，details 里给出 `field` 与
  `supported`，不静默降级成 URL 查询。DSL 不提供 `ip:` 或按 header 名查值。
- 除 `m:`/`s:` 外，裸 pattern 与引号 pattern 都是**子串**匹配：两侧做小写折叠后比较，不做 NFC、
  percent-decode 或 query 重排。含空格、括号、`&&`、`||` 的 pattern 必须加引号。
- **`m:` 非正则 pattern 按 HTTP method 完全相等比较，不分 ASCII 大小写**。每项必须是非空的
  RFC 9110 tchar token：字母、数字及 `` ! # $ % & ' * + - . ^ _ ` | ~ ``；例如 `m:post`、
  `m:get,post`。`m:pos` 不匹配 POST，扩展 method token 也允许。若 token 含 DSL 分隔符（如 `&&`），
  需用引号 pattern 表达。
- **`s:` 非正则 pattern 按数字状态码完全相等比较**。每项为三位 ASCII 数字（首位 1–9），或
  `Nxx`（N 为 1–9，x 不分大小写，表示 N00–N99）；例如 `s:500`、`s:5xx`、`s:500,502`、
  `s:4xx,500`。`s:5xx` 匹配 500/599，不匹配 499/600，也不匹配非数字 sentinel。
- `m:`/`s:` 多项以逗号分隔，任一项匹配即真；不允许空项或任何空白（冒号后也不接受空白，
  表达式运算符两侧空白仍合法）。**引号 pattern 文法相同**，如 `m:"get,post"`、`s:"5XX"`；
  `s:50`、`s:5`、`s:5xxx`、`s:600x`、`m:`、`m:get,`、`m:"po st"` 等均报
  `FILTER_SYNTAX_INVALID`（usage / exit 2）。details 为 `field`（`method`/`status`）、`value`
  （引号内容为解码后的值）与 `expected`（期望写法），不悄悄退回子串。
- `/正则/` 写法语义不变：`m:/pos/i` 仍可匹配 POST，`s:/^50/` 仍可匹配 500–509。
  search 与 wait 共用同一套判定，`m:`/`s:` 不参与 URL 下推。
- `/pattern/flags` 只有存在未被转义的闭合 `/`、尾部全是受支持 flags、且其后是 token 边界时才
  按正则解析；否则按该字段的非正则文法处理（`m:`/`s:` 不能退回子串）。因此 `/api/login` 是 URL 子串，而 `m:/post/g` 因为「有显式字段 +
  看着像正则 + flag 不受支持」在解析阶段就报 `FILTER_SYNTAX_INVALID`，不静默退回子串。
- flags 只允许 `i/m/s/u`，不允许重复，不允许 `g/y/d/v`。

### 字段取值形状（由规范化层提供）

`Fields` 接口只返回 `FieldValue{State, Text}`，取值形状由规范化后的 capture 负责：

- `method` 或 `status` 缺失时字段不可用，求值为 unknown，不因完全相等语义改变。
- `status` 转成十进制字符串；`status` 为 `null` 时字段不可用。Whistle 的 `aborted`、
  `aborted (502)`、`captureError` 不产生数字 status，仍是 unknown（不从 sentinel 文本提取数字）。
- header 按观察顺序把每个 entry 编码成 `name: value` 并以 LF 连接，不合并重复 header。
  `state=unavailable` → 不可用，`truncated=true` → 只有前缀。
- body 用已存字节前缀做 UTF-8 replacement 解码；`empty`（Whistle 明确记录 0 字节的零长正文）是
  **可用**的空文本，能匹配空串；`absent`/`unavailable`/`invalid-base64` 一律不可用——「这次读不到
  正文」不等于「正文已完整检查为空」（[traffic-model.md](traffic-model.md) §3.6/§8）。
- `FieldValue` 的零值是 `FieldUnavailable`：实现漏填字段会得到 unknown，而不是「查过且为空」。

### 固定上限（全部在读取任何流量之前校验）

| 项目               | 上限    | 错误码                                   |
| ------------------ | ------- | ---------------------------------------- |
| 表达式 UTF-8 字节  | 8 KiB   | `FILTER_LIMIT_EXCEEDED`（`filterBytes`）  |
| token 数           | 256     | 同上（`tokens`）                          |
| 括号/AST 深度      | 16      | 同上（`astDepth`）                        |
| 谓词数             | 32      | 同上（`predicates`）                      |
| 其中正则谓词       | 8       | 同上（`regexPredicates`）                 |
| 单个正则源码字节   | 512     | 同上（`regexSourceBytes`）                |
| 编译后指令数       | 2000    | 同上（`regexInstructions`）               |

`regexInstructions` 是进程内正则的预算边界，2000 是候选值：ADR 0018 要求「编译后的程序有指令数
上限」但未定值，WP0 的正则基准给出最终数值后只改 `MaxRegexInstructions` 一处。
平铺谓词用平衡 AST 构造，32 条合法的 `a && a && …` 不会因为左深链被判超深。

`usage` 类错误（语法、字段、上限、Go 不支持构造）退出码为 2；`FILTER_EVALUATION_TIMEOUT` 是
`operational`，退出码 1。

## 2. 三值求值

取值是 `true`/`false`/`unknown`，用固定的 Kleene 真值表（完整表如下，不依赖外部规格）：

| A       | B       | `A && B` | `A \|\| B` |
| ------- | ------- | -------- | ---------- |
| true    | true    | true     | true       |
| true    | false   | false    | true       |
| true    | unknown | unknown  | true       |
| false   | true    | false    | true       |
| false   | false   | false    | false      |
| false   | unknown | false    | unknown    |
| unknown | true    | unknown  | true       |
| unknown | false   | false    | unknown    |
| unknown | unknown | unknown  | unknown    |

- 子串/正则谓词命中 → `true`。未命中：字段完整 → `false`；字段只有前缀或不可用 → `unknown`。
- `m:`/`s:` 完全相等需要完整字段；若只有前缀，即使前缀恰好等于某项也不能证明相等，判 unknown。
  生产规范化层对 method/status 只提供完整值或不可用值，不提供截断的 token。
- 只有能证明不命中才排除请求；`unknown` 不算 match，但计入诊断。
- `&&` 左侧为 false、`||` 左侧为 true 时短路：后面的字段不读，也不进入诊断。
- 求值结果同时返回 `UnknownFields`（固定顺序 `url/domain/method/status/req.headers/res.headers/
  req.body/res.body`，去重）。它只在最终结果为 `unknown` 时非空；`true`/`false` 即使是短路前
  见过缺失字段也不带字段。
- `AggregateDiagnostics` 按 distinct `trafficId` 聚合：同一请求的多轮求值只算一个 unknown，
  输出 `{unknownCount, unknownByField}` 供 wait 的 `filterDiagnostics` 使用。

### 子串匹配的大小写

- 两侧都用 **Go `strings.ToLower`**（逐码点简单映射），不是 JS `toLowerCase`。对 ASCII 两者一致。
- 已知差异：`U+0130`（İ）Go 折成 `i`，JS 折成 `i` + `U+0307`；希腊大写 `Σ` 在词尾位置 JS 折成
  `ς`，Go 不受上下文影响，一律 `σ`。因此含 İ/Σ 的文本在「子串是否命中」上可能与 JS 不同。
- 需要大小写精确语义时用不带 `i` 的正则；需要摆脱折叠差异时用正则表达具体码点。

## 3. Go 正则

- 每个正则谓词编译一次，跨 capture 复用；`i/m/s` 映射成 `(?i)/(?m)/(?s)`，`u` 只接受、
  不改变行为（Go 始终按 UTF-8/Unicode 匹配，不声称恢复 JS 的 u/non-u 两套行为）。
- 编译顺序固定：预扫 → Go 原生解析/编译 → 指令数上限。
- 预扫由 w2x 自己做，**不看 Go 的报错文字**：Go 把 `(?<=a)b` 报成 `invalid named capture`，
  把 `(a)\1` 报成 `invalid escape sequence`，无法与真正的拼写错误区分（ADR 0018）。

### 3.1 报错误的构造（`FILTER_REGEX_UNSUPPORTED`）

| 写法                              | `details.construct`   | 说明                                                          |
| --------------------------------- | --------------------- | ------------------------------------------------------------- |
| `(?=…)`、`(?!…)`                  | `lookahead`           | JS 合法，Go 不支持                                            |
| `(?<=…)`、`(?<!…)`                | `lookbehind`          | 同上；Go 的报错文字会误导                                      |
| `\1`…`\7`（后面不是八进制数字）   | `backreference`       | JS 是反向引用（无对应分组时是八进制），Go 拒绝                 |
| `\k<name>`                        | `backreference`       | 命名反向引用                                                   |
| `\8`、`\9`（含 `\80`、`\90`）   | `identity-escape`     | JS（Annex B）把 `\8`/`\9` 当字面量 8/9，Go 拒绝这些转义      |
| `\k` 后面不是 `<`                 | `identity-escape`     | JS（Annex B）把 `\k` 当字面量 k，Go 拒绝                      |
| `\p{Name=Value}`、`\P{Name=Value}` | `unicode-property`  | ES 的 u 模式允许属性赋值，Go 只认 `\p{Greek}`、`\p{L}` 这类不带 `=` 的属性名 |
| `(?>…)`                           | `atomic-group`        | 不是 ES 标准语法，但明确是「Go 不支持的结构」，按 unsupported 报  |
| `\uXXXX`、`\u{…}`                 | `unicode-escape`      | Go 只用 `\x{…}` 表示码点                                       |
| `\cX`                             | `control-escape`      | Go 不支持控制字符转义                                          |
| `\e`                              | `escape-e`            | Go 不支持                                                      |
| `\Z`                              | `escape-end-text`     | Go 用 `\z`；`\Z` 本身不支持 |
| `[^]`                             | `negated-empty-class` | JS 里是「任意字符」；Go 需要后续 `]` 才能闭合字符类             |
| `{1001}`、`{2,1001}`、`{1001,}`、嵌套重复乘积 > 1000 | `repeat-limit` | Go 解析器的硬上限就是 1000；JS 没有这个限制，因此按「JS 合法而 Go 不支持」归 unsupported。`{1000}`、`{1000,}` 的下限/次数不超过上限，照常编译 |

`repeat-limit` 的 details 额外带 `maximum: 1000`，Agent 才知道该改成多少。
`\8`/`\9`/`\k` 与 `\p{Name=Value}` 都是「JS 合法、Go 不支持」，因此统一报
`FILTER_REGEX_UNSUPPORTED`，不静默改写成字面量；`\12`、`\123` 这类八进制转义与
`\p{L}`、`\p{Greek}` 照常编译。
`a{5,2}`（数字倒序）在 JS 里同样是语法错误，因此归 `FILTER_SYNTAX_INVALID` 而不是 unsupported。

其余编译失败一律 `FILTER_SYNTAX_INVALID`：括号/字符类未闭合、`a**`、`\p{Bogus}`、未知 flag 等。
`/[a/` 这类尾部找不到闭合 `/` 的写法根本不会被识别成正则字面量，会退回 URL 子串。

### 3.2 能编译但含义不同（不报错，只在文档和 skill 说明）

| 写法                | JS 含义                                        | Go 含义                                       |
| ------------------- | ---------------------------------------------- | --------------------------------------------- |
| `[]a]`              | 空字符类 + 字面量 `a]`（永不匹配）             | 含 `]` 和 `a` 的字符类                        |
| `[^]]`              | `[^]`（任意字符）+ 字面量 `]`                  | 不含 `]` 的任意字符                           |
| `[[:alpha:]]`       | 字符类 `{[,:,a,l,p,h}` + 字面量 `]`            | POSIX 字母类                                  |
| `\p{L}`（无 `u`）   | 字面量 `p{L}`（identity escape）               | Unicode 类                                    |
| `\A`、`\z`、`\Q…\E`、`\x{…}`、`(?P<n>…)`、`(?i)` | identity escape 或不合法 | Go 原生语法，接受                              |
| `\12`、`\123`（两位以上八进制） | 有足够分组时是反向引用，否则八进制      | 一律八进制                                    |
| `i` flag            | JS Canonicalize 折叠                           | Go SimpleFold：`k`/`K`/`U+212A` 互相匹配，`s`/`ſ` 也折叠 |
| `\s`、`\S`          | 全部 Unicode 空白（含 `\uFEFF`、`\u00A0`）     | 只有 ASCII `[\t\n\f\r ]`                      |
| `.`                 | 排除 `\n \r \u2028 \u2029`                     | 只排除 `\n`（加 `s` flag 才全匹配）           |
| `m` 下的 `^`/`$`    | 认 `\n \r \u2028 \u2029`                       | 只认 `\n`                                     |
| 匹配单位            | 非 `u` 模式按 UTF-16 码元（`/./` 能匹配代理对的一半） | 按码点（一个 rune）                    |
| 非法 UTF-8 输入     | JS 字符串不存在非法 UTF-8                      | 每个非法字节按 `U+FFFD` 匹配                  |

两边一致的部分：`\w`、`\d`、`\b` 都是 ASCII 语义；`\n`/`\t` 等转义、字符类、量词、
分组、`|`、锚点的基本含义相同。

### 3.3 诊断观察点

`Options.Observer` 是唯一的注入点，默认 nil（不记录）。每次编译尝试产生一条
`RegexCompileEvent{Field, Flags, Outcome, Construct}`，`Outcome` 取
`compiled/unsupported/syntax-invalid/limit-exceeded`，`Construct` 只取 3.1 的固定类别。
事件里**不含正则源码**：源码可能含 Token、Cookie 或业务字面量（ADR 0014）。
检查点 5 的 personal 正则统计接这个点；distribution 不打包 sink，两版都保留普通错误诊断。

personal 的正则专项统计以命令为单位：`traffic search` 带过滤式、`traffic wait` 每执行一次，命令结束时
写一行 `.w2x/personal/regex/stats.ndjson`，记录这里的 `field/flags/outcome/construct` 与命令终态
（成功、usage 错误、求值超时、取消都算），不写正则源码、过滤式原文、URL、Session ID 与 traffic ID。
记录格式、分母口径、轮转与已知限制见 [personal-regex-stats.md](personal-regex-stats.md)。

## 4. 预算模型

| 预算                | 值                          | 位置                                |
| ------------------- | --------------------------- | ----------------------------------- |
| 单字段匹配字节      | 3 MiB 前缀                  | `FieldMatchLimitBytes`              |
| 编译后指令数        | 2000（候选）                | `MaxRegexInstructions`              |
| 单次求值总预算      | 累计求值时间（search 5 s）  | 调用方给出的 `EvaluationBudget`     |
| 截止检查位置        | 字段之间                    | 每个谓词读取字段之前                 |

- 单字段最多匹配 3 MiB 前缀（与每侧正文上限一致）。超出部分按截断的三值语义：
  子串/正则在前缀里命中仍是 `true`，没命中只能 `unknown`；完全相等只能为 `unknown`。截断按字节进行，可能切开多字节字符；
  子串比较是字节比较，正则把这些字节当 `U+FFFD`，两者都只会让结果更保守。
- **预算只计求值时间。** `EvaluationBudget` 由调用方建立、交给 `Filter.EvaluateWithBudget`，
  只在「即将求值一个字段」的位置累计并检查：计的是读字段、大小写折叠与正则/子串匹配，调用方的
  get-data 读取、JSON 解码、规范化与投影都不计。search 传 5 s（R26）。因此慢读取不会耗尽预算，
  500 条 1 MiB 正文的扫描不会因为 I/O 时间长而把子串 search 判成超时。
- 为什么用计量器而不是「每条记录用剩余预算建一个短 context」：`context.WithTimeout` 每条记录都要
  分配一个 timer 并注册到父 context，全量扫描下这些 timer 是额外分配、也要逐个 cancel 才不泄漏；
  而剩余预算本来就要按求值耗时扣减。计量器是同一语义的更小实现：整次扫描一个结构体，字段求值
  只多两次时钟读数。
- 预算跨记录累计，调用方整次命令只建一份。用尽前已经完成求值的记录仍按原语义参与 top-N 与计数，
  但命令整体失败：search 报 `FILTER_EVALUATION_TIMEOUT`、不输出部分结果。
- 截止检查放在字段之间，所以最坏超出预算是**单个字段**的求值时间。取消（SIGINT/SIGTERM/未忽略的 SIGHUP 等）
  仍由调用方 context 表达，返回 `CLI_COMMAND_CANCELLED`；预算用尽与 context 截止共用
  `FILTER_EVALUATION_TIMEOUT`，因为 Agent 的恢复动作相同。
- wait 不传独立求值预算：它把命令 context（只有取消语义）交给过滤器，求值时间由 `--timeout`
  观察窗口与每轮 get-data 请求超时共同约束，不存在「I/O 消耗求值预算」的问题。
- 求值**不启动 goroutine**：Go 的 `regexp` 匹配本身不可中断，所以这里不做「超时后丢下后台
  匹配」的实现，也不需要 wait 子进程。这取代了 DESIGN §8.1 的 regex worker 子进程与每批 250 ms
  硬截止（ADR 0018 R26 取代该写法）。
- Go 的 `regexp` 保证线性时间，最坏耗时由「单字段字节上限 × 指令数上限」共同约束；
  部分 body 正则 search 可能耗尽总预算并报超时，不以部分结果冒充成功。
- 编译期最坏代价：Go 解析器允许的重复展开上限（嵌套重复乘积 ≤ 1000）意味着病态表达式在
  判定指令数之前会先展开一次；这仍是有界的单次编译开销，且指令数超限后不会真的构建
  `regexp.Regexp`。

## 5. URL 下推

R25 要求 search 全量扫描、能下推就下推。本包只负责提取**一条**可以交给 Whistle `url=` 的
必要条件；Whistle 命中越多，w2x 只是多求值几条，结果仍由 w2x 自己判定。

### 5.1 Whistle 侧的匹配形状

`lib/util/data-server.js`（2.10.9）：`formatFilter` 把 `url` 参数 `trim` 后转小写，
`checkHeader` 在 `(isHttps ? "tunnel://" : "") + item.url` 的小写文本上做

```text
text.indexOf(url) !== -1 || text.indexOf(encodeURIComponent(url).toLowerCase()) !== -1
```

因此 Whistle 的命中集合是「小写子串命中」的**超集**：额外的 `encodeURIComponent` 形式只会
放进来更多条目，`tunnel://` 前缀也不会移除任何子串命中。

### 5.2 提取规则

1. 只沿合取（`&&`）分支收集 `url` / `domain` 的**子串**条件。合取里每条都必须成立，
   所以任意一条都是整个表达式的必要条件。
2. 遇到 `||` 的分支整体放弃：析取里任一分支命中即可，取单个条件会漏。
   只要另一侧合取项给出了条件，仍然可以下推。
3. 正则条件、非 url/domain 字段、空条件都不下推。只下推 URL 的原因见 ADR 0018：
   DSL 没有 IP 字段，`reqH:` 匹配的是「所有 header 行拼起来」而 Whistle 按具体名字查值。
4. 多条候选取最长的一条（选择性更好，仍是必要条件）。`domain` 推出的 host 子串是 url 的子串。
5. 针取自条件的**小写 ASCII 片段**，并跳过 `i`：见 5.4。
6. 结果写进 `Pushdown{Applied, URL, Field, Reason}`，search summary 据此报告「是否下推、
   下推了什么、为什么没有下推」。`Reason` 是闭合值：`disjunction`、`regex-pattern`、
   `empty-needle`、`case-folding`、`no-url-substring`。

### 5.3 超集性质

对任意 capture：如果 w2x 的子串谓词命中，那么它的小写针必然出现在 URL 的小写文本里，
Whistle 也会返回该条目。测试 `TestPushdownIsSuperset` 用一组 URL（含大写、İ、非 ASCII、
带空格/百分号编码的 query、`tunnel://`）断言「w2x 命中 ⇒ Whistle 命中」。

这条性质依赖两处前提，任一不成立时不下推：

- Whistle 记录的 `item.url` 与 w2x 的 `url` 字段表示同一个字符串（2.10.9 契约实测确认；
  HTTPS 隧道记录的 `tunnel://` 前缀只加在 Whistle 侧，不改变子串关系）。
- 规范化的 `domain` 是 URL host 的小写形式，因此 host 子串也是 url 子串（ASCII 域名）。
  IDN 被解码成非 ASCII 时该针不再是 url 子串，因此非 ASCII 针一律不下推。

### 5.4 为什么要跳过 `i`

w2x 用 `strings.ToLower`（逐码点简单映射），Whistle 用 JS `toLowerCase`。两者唯一会
**让 w2x 命中而 Whistle 漏掉**的差异是 `U+0130`（İ）：Go 折成 `i`，JS 折成 `i` + `U+0307`。
于是 `url:ip` 与 URL `https://İP.example/x` 时，w2x 命中，而 Whistle 的小写文本是
`https://i̇p.example/…`，找不到 `ip`，下推就会漏掉这条请求。

所以针取「不含 `i` 的最长 ASCII 片段」：`api.example.com` → `.example.com`，
`https://api.example.test/v1` → `.example.test/v1`。命中原针必然命中它的每一段，
超集性质因此可证，而选择性基本不变。副作用是极短的针（例如 `api` → `ap`），
它仍然能筛掉大部分不相关条目。Whistle 会对参数 `trim`，因此片段两侧空白会被去掉，
去掉后仍是被原针包含的片段。

## 6. 与其他工作包的接线

- `capture.Capture.Field` 负责取值形状与 available/truncated/unavailable 状态；源层把它接到
  `filter.Fields` 上（`internal/traffic/source.Fields`，WP4），只做字段名与三态转换，不参与求值。
- search（WP5）用 `Compile` 得到的 `Filter.Pushdown()` 决定是否把 `url=` 传给 Whistle，
  并把 `Pushdown` 写进 summary；`ContainsRegex()` 只用于诊断，不代表需要换执行路径。
- wait（WP5/检查点 4）用 `AggregateDiagnostics` 生成 `filterDiagnostics`。
- 本包不读 Whistle、不做命令、不做规范化与投影，也不新增 DSL 字段。
