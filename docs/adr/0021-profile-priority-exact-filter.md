# ADR 0021：profile、规则优先级与 `m:`/`s:` 完全相等

状态：已采纳（2026-11-13）

检查点 5 之后用户提出三件事：启动 Session 时自动注入常用规则（profile）；规则顺序不再由名字决定；`m:`/`s:` 改成完全相等。同时探查了 Whistle 2.10.9 的 `/cgi-bin/sessions`，结论是暂不采用。与 DESIGN §6、`rules-values-record.md`、`config-state.md`、`traffic-filter.md` 冲突时以本 ADR 为准。

## 用户决定

| 编号 | 决定 |
| ---- | ---- |
| R46 | **新增 profile**：一份存在 Session 之外的 Rules + Values，`session new` 时复制进新 Session（快照，之后改 profile 不影响已有 Session）。分全局（`~/.w2x/profiles/<name>.json`）和项目（从当前目录往上最近的 `.w2x/profiles/<name>.json`）两级；每级名为 `default` 的 profile 在 `session new` 时自动注入，`--no-default-profile` 跳过；首版就支持具名 profile，`session new --profile <name>` 可重复。agent 用现有的 `rules`/`values` 命令加 `--profile <level>/<name>` 编辑 profile，不手改 JSON；`profile save` 把当前 Session 自己的规则存成 profile。注入后的规则名自动加前缀 `<level>.<profile>.`，只作标签，不影响顺序。典型用途是放开某些域名（`disable://intercept`），避免证书校验严格的图片、CDN 请求加载失败。 |
| R47 | **规则加优先级，按优先级渲染**。每条规则有一个整数优先级，渲染到 Whistle 时从大到小排（Whistle 从上往下匹配，排前面的先生效）；优先级相同按写入顺序，先写入的在前。不同层级占不同区间：Session 自己的规则 3000–3999、具名 profile 2000–2999、项目默认 1000–1999、全局默认 0–999。取代 DESIGN §6.1「组内规则名称顺序沿现有稳定 ASCII 排序」。 |
| R48 | **`m:`/`s:` 改成完全相等**。`m:post`（不分大小写）、`m:get,post`；`s:500`、`s:5xx`（500–599）、`s:500,502`、`s:4xx,500`。不符合这几种写法的按 usage 错误拒绝，例如 `s:50`、`s:5`，不悄悄退回子串。`/正则/` 写法照旧。 |
| R49 | **`/cgi-bin/sessions` 已探明、暂不采用**。它能按 method/status 完全相等筛掉记录并省掉正文读取，但只在「过滤式只有 method/status、没有 URL 条件、缓存里大正文多」时有明显收益，而接入要多一套读取路径和兜底。契约见 [whistle-2.10.9-sessions.md](../contracts/whistle-2.10.9-sessions.md)。重新考虑的条件：实际使用里出现按状态码或 method 查询慢的情况；届时先在大正文缓存上对比两个接口的端到端耗时再决定。 |

## 工程默认（已向用户说明）

### profile 文件与查找

- 文件格式（严格 UTF-8、严格 JSON、重复 key 拒绝、未知字段拒绝）：

  ```json
  {
    "schemaVersion": 1,
    "rules": [
      {"name": "cdn-pass", "value": "img.example.com disable://intercept", "priority": 500}
    ],
    "values": {"mock-user": "..."}
  }
  ```

  `rules` 是数组，数组顺序就是写入顺序；`priority` 是层内相对值 0–999，省略时 500。规则名、Value 名沿用 Rule/Value name 文法；规则名加上注入前缀后仍要满足 64 字符上限，写入 profile 时就按前缀长度校验。
- profile 名沿用 Record name 文法（`^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$`）。层级只有 `global`（全局）和 `project`（项目）。
- 全局目录是 `<HOME>/.w2x/profiles/`，不放进 `go-v1/`：profile 是用户编辑的配置，不随状态布局版本走。
- 项目目录：从当前目录的 realpath 往上找，第一个含 `.w2x/profiles/` 目录的祖先；跳过 `<HOME>` 本身（`~/.w2x/profiles` 是全局目录），找到文件系统根为止。没找到就没有项目级。
- 文件写入用原子替换，目录 0700、文件 0600（项目目录里已存在的目录不改权限）。并发写同一个 profile 用按文件的锁串行化。

### 注入

- `session new` 解析顺序：`--profile` 给出的具名 profile（按命令行顺序）、项目 `default`、全局 `default`。
- `--profile <name>` 先找项目级、再找全局；两级都有同名时报错，要求写成 `project/<name>` 或 `global/<name>`。显式指定的和自动注入的 `default` 重复时报 usage 错误。
- 所有 profile 在启动 Whistle 之前读取并校验：文件格式、名字文法、前缀后的长度、Value 同名冲突（不同 profile 的同名 Value 报错，不按顺序覆盖）、渲染后 managed 正文的大小上限。任何一项失败都不启动 Whistle。
- 注入和 managed 规则基线一起写入、一起读回，失败按 `session new` 现有的回滚语义处理。
- 注入的规则记下来源层与 profile；Session state 记下注入了哪些 profile（层级、名字、路径、内容 digest），`session status` 显示。
- 注入的 Value 不加前缀（规则正文按名字引用 Value，改名就得改写规则正文），作为 Session scope Value 存放，同样记下来源。

### 编辑命令

- `rules add/update/remove/clear/apply/list/show` 与 `values add/update/remove/list/show` 增加 `--profile <level>/<name>`，必须写完整层级，与 `--record` 互斥。`rules reset`、`rules rebuild` 不接受 `--profile`。
- 新增 `profile create <level>/<name>`、`profile remove <level>/<name>`、`profile list`（两级全部，带层级、路径、规则数、Value 数、digest）、`profile show <level>/<name>`、`profile save <level>/<name> [--merge]`。`rules --profile` 不隐式创建 profile，缺失报 `PROFILE_NOT_FOUND`，与 `--record` 一致。
- `profile save` 只导出来源为 Session 自己的规则和 Value，带上层内优先级和写入顺序；不导出注入来的 `global.*`/`project.*` 规则，避免前缀叠成两层。默认整份替换，`--merge` 按名字合并。
- profile 编辑只写文件，不碰任何 Session 或 Whistle。带 `--profile` 时不解析 Session 目标，不读 `W2X_SESSION`，也不要求 workspace attachment。
- `profile list` 遇到任一读不进来的 `*.json`（内容不合法、文件名不合法、符号链接或可写权限过宽）整体失败，错误带路径，不跳过坏文件（用户 2026-11-14 确认）。目录不存在视为空。
- `profile remove` 默认不删内容损坏的文件；`--force` 只对当前用户拥有的普通文件绕过内容校验，回执带 `invalid: true`、不带 digest。符号链接、目录和权限过宽的文件即使 `--force` 也拒绝。
- 读取 profile 只拒绝 group/other 可写（项目 profile 从 git checkout 出来通常是 0644）；w2x 写出的文件仍是 0600。整份文件读写上限 4 MiB，写入时也检查，保证写出的文件读得回来。
- 项目级找不到 `.w2x/profiles/` 时，`profile create`/`profile save` 在当前目录下新建；当前目录就是 HOME 时拒绝。锁文件放在 w2x 状态目录，不放进项目目录。

### 优先级

- 规则增加两个持久字段：层内相对优先级（0–999，默认 500）和写入序号（同一 RuleSet 内单调递增）。注入的规则另带来源层与 profile。
- `rules add` 接受 `--priority <0-999>`；`rules update` 不带 `--priority` 时保持原优先级和位置，带了就改优先级、保留写入序号。超出范围按 usage 错误拒绝。
- `rules apply` 整份替换时按 JSON key 顺序作为写入顺序（解析器须保留 key 顺序），全部取默认优先级；`--merge` 时已有规则不动，新规则追加在后。
- Record 的 RuleSet 同样按「优先级从大到小、写入序号从小到大」排序，只有一个层（相对值即排序值）；Record 列表整体仍在 Session 列表之上。
- 迁移：旧 canonical 内容没有这两个字段时，读取时视为优先级 500、写入序号按现有名字顺序；下一次写入落成新格式。这样升级后的实际生效顺序不变。
- `rules list` 按实际生效顺序输出，item 增加 `priority`（层内相对值）、`layer`，注入的规则另带 `profile`；排序含义变了，`rules.list`/`rules.show` 的 dataVersion 加一。

### `m:`/`s:` 文法

- `m:` 每一项是 HTTP method token（RFC 9110 tchar），不分大小写比较。
- `s:` 每一项是三位数字（首位 1–9），或 `Nxx`（N 为 1–9，`x` 不分大小写）。
- 多项用逗号分隔，不允许空项和空白；违反时报 `FILTER_SYNTAX_INVALID`，details 带 `field`、`value` 与期望写法。
- 记录没有 method 或 status 时（在途、失败记录）仍按现有三值语义判为 unknown。
- 引号 pattern 同样按完全相等解释；`/正则/` 不变。URL 下推规则不变（只看 url/domain 子串）。

## 后续确认：Session 批量操作与崩溃恢复

前两条由用户 2026-11-14 确认，其余是随之确定的工程默认。

- 注入项 update（含改 priority）/apply --merge 保留层、来源、序号，remove 直接删除；Value update 保留来源。
- Session rules clear/apply replace 只重置自有规则，原样保留注入项，避免撤掉 default 的 CDN 放行规则；不清 Values。
- global./project. 前缀保留给注入规则：Session add/replace 输入拒绝；merge 仅命中现存注入项时允许。
  update/remove 可操作已有项，旧数据照常读、不迁移。Record 不接受注入，因此不限制前缀；reset 仍只 --record。
- retry 完全不读取源 profile，只比较 selector 顺序、默认开关及原启动输入；相同使用完整冻结快照。
  新创建先安全持久化独立完整快照，再发布引用它的 creating state。旧无 profiles 的 creating 保持原恢复行为；
  有 profiles 却缺少可信引用/快照时明确失败、保留现场，不回读文件。细节见 session-new.md/config-state.md。

## 取代的旧写法

- DESIGN §6.1「组内规则名称顺序沿现有稳定 ASCII 排序」：按 R47。DESIGN §6.1「不新增模板/临时副本机制」说的是 Record 启用时不另做副本，与 profile 不冲突，保留。
- `traffic-filter.md` §1 中 `m:`/`s:` 的子串语义：按 R48。

## 工作包与依赖

```
WP1 规则优先级与渲染顺序（含迁移、rules 命令、Record）─> WP2 profile 存储与编辑命令 ─> WP3 session new 注入与 status 展示 ─┐
WP4 m:/s: 完全相等（独立）──────────────────────────────────────────────────────────────────────────────────────────────┴─> WP5 skill 与文档定稿、验收
```

每个工作包同步更新对应设计文档（`rules-values-record.md`、`config-state.md`、`session-new.md`、`traffic-filter.md`，profile 新建 `profile.md`），WP5 更新随包 skill。
