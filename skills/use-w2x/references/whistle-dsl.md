# Whistle DSL 速查（客户端测试常用子集）

每条 Rule 是一行 `pattern operation... [filters...]`。本文只收录客户端（App/真机）测试高频子集，完整语法以官方文档 https://wproxy.org/whistle/ 为准。

## w2x 场景注意

- 大内容、多行或引号复杂的 payload 用 `w2x values add <name> --file <path> [--record <record>]`，在 Rule 里引用返回的 `{w2x:session:<name>}` 或 `{w2x:record:<record>:<name>}`。
- Rule 支持 scope-relative `{name}`：例如 `resMerge://{response.json}` 在渲染时展开为当前 Session/Record 的物理 key，canonical Rule 保留原文，可跨 Record 复用。只在 value-key 位置展开合法裸名；已全限定的 `{w2x:...}`、绝对路径、内联 JSON 和正则量词不改写。展开不证明 Value 存在，先用 values list/show 核对。
- w2x 不管理 Whistle global Values，不能依赖全局同名值；文件局部内容交给 `values add/update` 管理，不要手工混入不受管理的同名内嵌块。
- 内联值必须用 `()` 包裹，如 `resBody://({"ok":1})`；不加括号会被当成文件路径。内联值不能含空格和换行。

## Pattern 写法

| 模式 | 匹配行为 |
| --- | --- |
| `example.com` | 该域名任意协议、任意端口的所有请求 |
| `example.com:8080` | 仅限指定端口 |
| `//example.com/path/to` | 任意协议 + 路径前缀匹配（以 `/` 为边界），客户端 HTTPS 场景最常用 |
| `$//example.com/path/to` | 路径精确匹配（query 任意） |
| `^//*.example.com/path/***` | `^` 开启通配符：域名 `*`（不跨 `.`）/`**`；路径 `*`（不跨 `/`）/`**`（跨段）/`***`（含 `?` 后全部）；末尾 `$` 收边界 |
| `/regexp/i` | JavaScript 正则，`i` 忽略大小写 |

多主机变体（如 `config-a` / `config-b`）用 `^` 通配：`^//config-*.example.test/common`。

表中的 `/regexp/i` 是 **Whistle 自己的 JavaScript 正则**，由 Whistle 执行，与 `traffic search`/`traffic wait` 过滤表达式里的 Go 正则无关（那套限制见 [filter-regex.md](filter-regex.md)）。

## 响应改写（最常用）

| 协议 | 用途 | 要点 |
| --- | --- | --- |
| `resMerge://value` | 合并对象到 JSON/JSONP 响应，保留兄弟字段 | AB 实验、开关配置类首选；响应体 >2MB 默认跳过，需 `enable://resMergeBigData`；value 支持 `a.b.c: 1` 的深路径写法，字面点号用 `\.` 转义 |
| `resBody://value` | 整体替换响应体 | 仅对有 body 的状态码生效（204/304 无效）；会丢弃原响应全部字段 |
| `resReplace://value` | `String.replace` 式局部替换 | 支持 `key=new` 与 `/regex/g=new`，适用 JSON/XML/HTML/文本 |
| `resHeaders://k=v&k2=v2` | 新增/覆盖响应头 | |
| `headerReplace://res.<header>:old=new` | 按关键字/正则局部替换头 | `req.` 前缀作用于请求头 |
| `statusCode://code` | 拦截请求直接返回状态码，不发往服务器 | 模拟 404/500/401 等 |
| `replaceStatus://code` | 真实响应完成后替换状态码 | 基于真实响应改状态码 |
| `delete://resBody.x.y\|resHeaders.x\|resCookies.x` | 删除响应字段/头/Cookie | `resBody.x.y` 仅对 JSON/JSONP 生效 |

## 请求改写

| 协议 | 用途 | 要点 |
| --- | --- | --- |
| `reqHeaders://k=v` | 新增/覆盖请求头 | |
| `reqMerge://value` | 合并对象到请求体 | 支持 form / multipart / JSON |
| `urlParams://k=v` | 增改 URL 查询参数 | 删除用 `delete://urlParams.k` |
| `redirect://url` | 302 重定向，不发往原后台 | 301 用 `redirect://url replaceStatus://301`；路径拼接用 `^.../*** redirect://` + 反引号 `$1` |
| `file://path 或 (value)` | 本地文件/内联内容 mock 响应 | 内联必须 `()` 包裹 |

## 弱网与故障模拟

```text
//api.example.test/feed resDelay://3000            # 响应延迟 3s（毫秒）
//api.example.test/feed resSpeed://10              # 限速 10 kb/s（对无 body 的请求无效）
//api.example.test/feed resDelay://5000 enable://abortRes   # 延迟后中断请求
//api.example.test/feed statusCode://500           # 服务端错误
```

## Filters（精细化生效条件）

追加在规则行尾，多个 filter 之间是「或」关系；`includeFilter` 收窄、`excludeFilter` 排除：

| 前缀 | 匹配对象 | 示例 |
| --- | --- | --- |
| `m:` | HTTP 方法 | `includeFilter://m:POST` |
| `s:` | 响应状态码 | `includeFilter://s:/^20/` |
| `b:` | 请求体内容 | `includeFilter://b:keyword` |
| `reqH.<key>:` / `resH.<key>:` | 请求/响应头 | `includeFilter://reqH.x-test-env:staging` |
| `clientIp:` | 客户端 IP | 多设备共用 Session 时隔离目标设备 |
| `chance:<0-1>` | 按概率生效 | `includeFilter://chance:0.5` |
| 其他 | 按 pattern 匹配 URL | `excludeFilter://*/heartbeat` |

## 规则控制

- Round 进行中，active Record 的规则排在 Session 规则前面。「Record 优先」只对单值算子成立：`statusCode`、`file`、`host` 这类算子只取排在前面的那条，Record 盖住 Session。
- `multiMatchs` 多匹配算子不会互相覆盖，命中的规则全部生效，按 Record 在前、Session 在后的顺序叠加。这类算子包括 `reqHeaders`、`resHeaders`、`headerReplace`、`urlParams`、`reqCors`、`resCors`、`reqCookies`、`resCookies`、`reqReplace`、`resReplace`、`urlReplace`、`reqBody`、`resBody`、`reqPrepend`、`resPrepend`、`reqAppend`、`resAppend`、`htmlBody`/`jsBody`/`cssBody` 及其 Prepend/Append、`resMerge`、`reqMerge`（内部 `params`）、`rulesFile`、`resScript`。例如 Record 和 Session 都写 `* resBody://...`，响应体是 Record 的值、换行、再接 Session 的值。
- 想让 Record 完全替换 Session 的效果：Record 用单值算子（例如整份响应用 `file://`），或者 Session 规则不写同一个多匹配算子。写之前先 `rules list` 看 Session 作用域里已有哪些算子。
- 检查全部 matchedRules（包括同 operator 的 list 展开项）和最终响应/请求，不只看第一条。`lineProps://important` 会影响优先级，但不代表其余规则都不参与。版本依据：[Whistle 2.10.9 protocols.js](https://github.com/avwo/whistle/blob/v2.10.9/lib/rules/protocols.js) 的 `multiMatchs`。
- `matchedRules` 的每一项都带 `operator`，那是 **Whistle 的协议键**，不是你在 Rule 行首写的 pattern：`statusCode`、`file`、`redirect`、`tpl` 这类没有独立协议键的算子会显示为 `operator: "rule"`，而 `host` 规则显示为 `operator: "host"`。看到 `rule` 不要以为命中的是通配规则，具体动作看同一项的 `raw`；怀疑“规则写了但没生效”时按 [troubleshooting.md](troubleshooting.md) 的「Rule 存在但行为没有变化」逐项核对。
- `ignore://protocol1|protocol2` 忽略指定协议的已匹配规则（`*` 全部、`-p` 排除）；`skip` 则跳过后继续匹配同类其他规则。

## w2x 组合示例

```text
//config-a.example.test/common resMerge://{w2x:record:ab-check:merge.json}
^//config-*.example.test/common resMerge://{w2x:record:ab-check:merge.json} includeFilter://s:200
//api.example.test/login statusCode://401 includeFilter://m:POST
//api.example.test/detail resDelay://3000 excludeFilter://*/preload
```
