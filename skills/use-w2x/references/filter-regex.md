# 过滤正则：Go 与 JS 的差异

`traffic search`/`traffic wait` 的过滤表达式由 w2x 自己求值，里面的 `/pattern/flags` 走 **Go 原生正则**（RE2 语法）。使用前要分清两类正则：

- **w2x 流量过滤**：`d:`、`m:`、`s:`、`reqH:`、`resH:`、`reqB:`/`b:`、`resB:` 和无前缀 URL 条件里的 `/.../`，由 w2x 用 Go 执行，本文全部适用。
- **Whistle 规则 DSL**：Rule 行首的 `/regexp/i` 和 `includeFilter://s:/^20/` 仍由 Whistle 用自己的 JS 引擎执行，本文的限制不适用，见 [whistle-dsl.md](whistle-dsl.md)。

普通字符串匹配、字段前缀和 `&&`、`||` 组合不因换引擎而取消。多个谓词须显式连接，
例如 `m:get && s:2xx`；空格不是 AND。

## 优先用明确的过滤条件

URL、域名、header、body 只需包含匹配时不必使用正则；method/status 非正则条件则按完全相等匹配：

```text
d:api.example.com && m:post
api/login
```

`m:` 每项是 HTTP method token（RFC 9110 tchar），不分大小写完全相等：`m:post`、`m:get,post`。
`s:` 每项是三位数字（首位 1–9）或 `Nxx`（N=1–9，x 不分大小写）：`s:500`、`s:5xx`（500–599）、
`s:500,502`、`s:4xx,500`。逗号表示任一项匹配，不接受空项或任何空白；引号 pattern 文法相同，
如 `m:"get,post"`、`s:"5XX"`。`s:50`、`s:5`、`s:5xxx`、`s:600x`、`m:`、`m:get,`、`m:"po st"`
均为 `FILTER_SYNTAX_INVALID`（usage，exit 2），details 给出 `field`（`method`/`status`）、`value` 与
`expected`（期望写法），不会悄悄退回子串。method/status 缺失为 unknown；非数字的 aborted/captureError
状态经规范化后同样是 unknown，不匹配 `Nxx`。search/wait 共用语义，URL 下推仍只看 url/domain 子串。

需要子串 method/status 时显式用正则，例如 `m:/pos/i` 能匹配 POST；`/正则/` 原有语义不变。
基础分组、选择、字符类和重复能表达多数定位需求：

```text
resB:/foo|bar/
resB:/[0-9]+/
d:/api\.example\.com/i
```

上面是过滤表达式的片段，不是命令。把它作为当前查询/观察命令的一个完整参数传入，并正确引用，避免 shell 解释 `&&`、`||`、括号或反斜杠。

## 什么时候被当成正则

- 只有存在未被转义的闭合 `/`、尾部全是受支持 flags、其后是 token 边界时，才按正则解析；否则按字段的非正则文法处理（URL 等字段是子串，`m:`/`s:` 必须符合上述完全相等文法）。
- 因此 `/[/`、`/[a/` 这类不闭合写法**不会报错**，会当作 URL 子串匹配。
- `m:/post/g` 是「有显式字段 + 看着像正则 + flag 不受支持」，在解析阶段报 `FILTER_SYNTAX_INVALID`，不会静默退回子串。
- 正则源码上限 512 字节、每个表达式最多 8 个正则谓词；超过报 `FILTER_LIMIT_EXCEEDED`。

## flags 映射

| 写法  | Go 行为                                                          |
| ----- | ---------------------------------------------------------------- |
| `i`   | 映射成 `(?i)`                                                    |
| `m`   | 映射成 `(?m)`                                                    |
| `s`   | 映射成 `(?s)`                                                    |
| `u`   | 只接受，不改变行为：Go 始终按 UTF-8/Unicode 语义匹配，没有 JS 的 u/non-u 两套行为 |
| 其他  | 解析阶段报 `FILTER_SYNTAX_INVALID`（`g`、`y`、`d`、`v` 都不支持，重复 flag 也拒绝） |

## 固定上限与预算

全部在读取任何流量之前校验；超限统一是 `FILTER_LIMIT_EXCEEDED`（usage，exit 2，`details.limit` 指出是哪一项）：

| 项目             | 上限 |
| ---------------- | ---- |
| 表达式 UTF-8 字节 | 8 KiB |
| token 数         | 256   |
| 括号/AST 深度    | 16    |
| 谓词数           | 32    |
| 其中正则谓词      | 8     |
| 单个正则源码字节  | 512   |
| 编译后指令数      | 2000  |

求值预算：单个字段最多匹配 3 MiB 前缀；`traffic search` 的过滤预算是 5 s **累计求值时间**（只计读字段、折叠大小写与正则/子串匹配；从 Whistle 读正文、解码与投影不计，所以正文多的扫描不会因为 I/O 慢而超时）。`traffic wait` 没有独立的求值预算，它的时间由 `--timeout` 观察窗口约束。截止检查在字段之间，所以最坏会超出**一个字段**的求值时间。超过预算是 `FILTER_EVALUATION_TIMEOUT`（operational，exit 1），不是“没有匹配”；body 正则最容易触发。

## 不支持的 JS 构造

这些写法在 JS 里合法、Go 拒绝，报 `FILTER_REGEX_UNSUPPORTED`（usage，exit 2），`details.construct` 指出具体类别：

| 写法                              | `details.construct`   | 说明                                                     |
| --------------------------------- | --------------------- | -------------------------------------------------------- |
| `(?=…)`、`(?!…)`                  | `lookahead`           | 前瞻                                                     |
| `(?<=…)`、`(?<!…)`                | `lookbehind`          | 后顾；Go 的报错文字（`invalid named capture`）会误导，不要照它排查 |
| `\1`…`\7`（后面不是八进制数字）   | `backreference`       | 反向引用                                                 |
| `\k<name>`                        | `backreference`       | 命名反向引用                                             |
| `\8`、`\9`（含 `\80`、`\90`）     | `identity-escape`     | JS 把 `\8`/`\9` 当字面量 8/9，Go 拒绝这些转义            |
| `\k` 后面不是 `<`                 | `identity-escape`     | JS 把 `\k` 当字面量 k                                    |
| `\p{Name=Value}`、`\P{Name=Value}` | `unicode-property`    | Go 只认 `\p{Greek}`、`\p{L}` 这类不带 `=` 的属性名       |
| `(?>…)`                           | `atomic-group`        | Go 不支持                                                |
| `\uXXXX`、`\u{…}`                 | `unicode-escape`      | Go 只用 `\x{…}` 表示码点                                 |
| `\cX`                             | `control-escape`      | 控制字符转义                                             |
| `\e`                              | `escape-e`            | 不支持                                                   |
| `\Z`                              | `escape-end-text`     | Go 用 `\z`                                               |
| `[^]`                             | `negated-empty-class` | JS 里是“任意字符”，Go 需要后续 `]` 才能闭合字符类        |
| `{1001}`、`{2,1001}`、`{1001,}`、嵌套重复乘积 > 1000 | `repeat-limit` | Go 解析器硬上限是 1000，`details.maximum` 给出该数值；`{1000}`、`{1000,}` 仍可用 |

`repeat-limit` 之外的编译失败都是 `FILTER_SYNTAX_INVALID`：括号/字符类未闭合、`a**`、`\p{Bogus}`、`a{5,2}`（JS 里同样是语法错误）、未知 flag。`\12`、`\123` 这类八进制转义与 `\p{L}`、`\p{Greek}` 照常编译。

## 能编译但含义不同

这些**不会报错**，行为却和 JS 不一样。怀疑“同一个表达式结果变了”时先查这张表：

| 写法                          | JS 含义                                       | Go 含义                                        |
| ----------------------------- | --------------------------------------------- | ---------------------------------------------- |
| `[]a]`                        | 空字符类 + 字面量 `a]`（永不匹配）            | 含 `]` 和 `a` 的字符类                         |
| `[^]]`                        | `[^]`（任意字符）+ 字面量 `]`                 | 不含 `]` 的任意字符类                          |
| `[[:alpha:]]`                 | 字符类 `{[,:,a,l,p,h}` + 字面量 `]`           | POSIX 字母类                                   |
| `\p{L}`（不带 `u`）           | 字面量 `p{L}`                                 | Unicode 类                                     |
| `\A`、`\z`、`\Q…\E`、`\x{…}`、`(?P<n>…)`、`(?i)` | identity escape 或非法           | Go 原生语法，接受                              |
| `\12`、`\123`（两位以上八进制） | 有足够分组时是反向引用，否则八进制           | 一律八进制                                     |
| `i` flag                      | JS Canonicalize 折叠                          | Go SimpleFold：`k`/`K`/`U+212A` 互相匹配，`s`/`ſ` 也折叠 |
| `\s`、`\S`                    | 全部 Unicode 空白（含 `\uFEFF`、`\u00A0`）    | 只有 ASCII `[\t\n\f\r ]`                       |
| `.`                           | 排除 `\n`、`\r`、`\u2028`、`\u2029`           | 只排除 `\n`（加 `s` flag 才全匹配）            |
| `m` 下的 `^`/`$`              | 认 `\n`、`\r`、`\u2028`、`\u2029`             | 只认 `\n`                                      |
| 匹配单位                      | 非 `u` 模式按 UTF-16 码元（`/./` 能匹配代理对的一半） | 按码点（一个 rune）                    |
| 非法 UTF-8 输入               | JS 字符串不存在非法 UTF-8                     | 每个非法字节按 `U+FFFD` 匹配                   |

两边一致的部分：`\w`、`\d`、`\b` 都是 ASCII 语义；`\n`/`\t` 等转义、字符类、量词、分组、`|`、锚点的基本含义相同。

## 子串匹配的大小写

除 `m:`/`s:` 外，非正则 pattern（例如 `api/login`）是子串匹配，两侧都用 Go 的 `strings.ToLower`（逐码点简单映射），不是 JS `toLowerCase`。ASCII 两者一致，已知差异：

- `U+0130`（İ）Go 折成 `i`，JS 折成 `i` + `U+0307`；
- 希腊大写 `Σ` 在词尾位置 JS 折成 `ς`，Go 不受上下文影响，一律 `σ`。

含 İ/Σ 的文本可能因此与 JS 命中结果不同。需要大小写精确语义时用不带 `i` 的正则，需要摆脱折叠差异时用正则写出具体码点。

## 遇到表达式报错

| code                        | 类别/退出       | 处置                                                                 |
| --------------------------- | --------------- | -------------------------------------------------------------------- |
| `FILTER_REGEX_UNSUPPORTED`  | usage / 2       | 按 `details.construct` 换写法；无法等价改写时说明限制，不靠重启 Session 或重发请求试 |
| `FILTER_SYNTAX_INVALID`     | usage / 2       | 检查括号/字符类闭合、量词、flag；`m:`/`s:` 非正则错误按 `details.field/value/expected` 改写               |
| `FILTER_LIMIT_EXCEEDED`     | usage / 2       | 按 `details.limit` 缩短表达式、减少谓词或正则个数                     |
| `FILTER_EVALUATION_TIMEOUT` | operational / 1 | 表达式合法但没在预算内算完：缩小字段范围（`d:`、`m:`、URL 条件）或换更省的写法，不是“没有匹配” |
| `FILTER_FIELD_UNKNOWN`      | usage / 2       | 前缀不在八个受支持字段里，按 `details.supported` 改                    |

遇到不支持语法时：

1. 把它当作表达式执行失败，不是“没有匹配流量”。
2. 先确认表达式属于 w2x 过滤还是 Whistle 规则。
3. 只做能证明保留原意的改写；不能等价改写时明确说明限制（例如 `([a-z]+)-\1` 不能拆成两个字符类后声称仍检查了两段相同）。
4. 不靠重启 Session 修语法限制，不擅自重发业务请求来试表达式。

编译成功也不证明与旧 JS 的匹配语义完全相同。怀疑结果差异时，保留期望与实际表现，在安全条件下构造脱敏最小例子，并核对上面的「能编译但含义不同」表；不能仅因一次无匹配就断言引擎有缺陷。
