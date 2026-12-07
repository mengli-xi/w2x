# flavor：distribution 与 personal 两种构建

两种产物的差异由**编译期 build tag** 决定，不看 cwd、用户名、安装位置或运行时环境变量。分发产物不能在
运行期被切换成个人版，personal 命令和个人数据读写也不会被链接进 distribution 产物。

本文描述检查点 5 的 flavor 机制：构建校验、`--version`、personal 路径与 feedback 预算锁（§1–§5），
`skills get` 与 skill 覆盖层（§7），以及 personal 专属命令与正则专项统计的接线（§6）。两版共有的 Session
命令诊断日志不是 flavor 差异，见 [diagnostics.md](diagnostics.md)。

## 1. 产出

```bash
# distribution（默认）：bin/w2x
make build

# personal：bin/w2x-personal
make build-personal
```

两者都用 `-ldflags "-X w2x/internal/buildinfo.Version=<git describe>"` 注入版本号，产物只落在
`$(BIN_DIR)`（默认 `bin/`，已 gitignore），不进 PATH、不覆盖全局安装的 w2x。

**构建目标会清掉外部 `GOFLAGS`**（recipe 以 `GOFLAGS=` 开头）。原因是 `GOFLAGS=-tags=personal` 会让默认
`make build` 产出 personal 产物：flavor 只能由构建入口决定，不能被调用者的 shell 环境改写。`BIN_DIR`
可覆盖，验收脚本用它把产物编到自己的临时目录：

```bash
make build BIN_DIR=/tmp/w2x-acceptance/bin
```

## 2. 校验

每个构建目标在产物生成后立即执行 `scripts/verify-flavor.sh <产物> <distribution|personal>`：读
`go version -m <产物>` 里实际编入的 `-tags`，

- `bin/w2x` 带 `personal` → 报错并**删除该产物**；
- `bin/w2x-personal` 不带 `personal` → 报错并**删除该产物**。

`go version -m` 记录的是参与编译的 tag 全集（包括从 `GOFLAGS` 带进来的），因此漏清 `GOFLAGS` 也会被发现，
而不是只比对文件名。

`make check` 里的 `check-flavor` 目标（`scripts/check-flavor.sh`）证明这条约束真的成立：它把产物编到临时
目录，在 `GOFLAGS=-tags=personal` 下跑 `make build` 并要求结果仍是 distribution，在 `GOFLAGS=-tags=<别的>`
下跑 `make build-personal` 并要求结果仍是 personal，最后负向自检 `verify-flavor.sh` 会拒绝并删除 flavor
不符的产物。

手工校验同样可以只查产物：

```bash
go version -m bin/w2x | grep -- -tags            # 应该没有任何 personal
go version -m bin/w2x-personal | grep -- -tags   # 应该含 personal
```

## 3. `--version`

| flavor       | 输出                        |
| ------------ | --------------------------- |
| distribution | `<version>`                 |
| personal     | `<version> (personal)`      |

distribution 只输出版本号；personal 只追加 ` (personal)` 后缀，版本号字段本身的
格式不变。后缀是编译期常量（`internal/buildinfo/flavor_personal.go` 的 `flavorVersionSuffix`），分发产物
不可能在运行期打印出 personal 标记。实现是 `buildinfo.DisplayVersion()`，模板仍是 `{{.Version}}\n`。

## 4. personal 数据布局

personal 数据放在状态根之下，随状态一起搬迁，不进独立的顶层命名空间：

```
<HOME>/.w2x/personal/
├── feedback/            # feedback 条目：<feedbackId>.json，目录 0700、文件 0600
├── regex/
│   └── stats.ndjson     # 正则专项统计，1 MiB 轮转、保留上一份
└── whistle/
    └── samples.ndjson   # Whistle 运行期资源采样，10 分钟节流、1 MiB 轮转、保留上一份
```

路径由 `storage.Paths` 提供：`PersonalRoot()`、`PersonalFeedbackDir()`、`PersonalRegexDir()`、
`PersonalWhistleDir()`。它们只给路径、不创建目录、不判断当前 flavor——flavor 是编译期事实，
由调用方的 build tag 负责。

feedback 的预算检查与写入必须共用一把锁，锁资源是
`storage.FeedbackBudgetLockResource()`（kind `feedback-budget`，`locks/feedback-budget.lock`，不带动态
段）：累计字节数是全局事实，同一把锁下“读占用 → 判定 → 写入”才能避免两个并发提交一起越过上限。

## 5. personal 专属代码的 import 规则

**personal 专属包只能从带 `//go:build personal` 的文件 import。** 这样 distribution 产物不会链接个人
代码，也不会出现“命令注册了但实现被裁掉”的半成品。

“personal 专属包”按两条规则判定（`cmd/w2x/flavor_test.go` 的
`TestDistributionBuildExcludesPersonalPackages` 实现并强制）：

1. 包目录里**所有**非测试 Go 文件都带 `personal` build 约束（distribution 里根本不存在这个包）；
2. 包目录路径含 `personal` 段（例如 `internal/personal/...`），即使它没有 build 约束也算 personal 专属，
   防止“忘了加 tag 的个人代码”被静默链接进分发产物。

检查方式：

- `go list -deps -f '{{.ImportPath}}' .`（显式清空 `GOFLAGS`、不带 `-tags`，即 distribution 依赖图）
  与 personal 专属包集合求交集，必须为空；
- 扫源码：任何**不带** `personal` 约束的文件都不允许 import personal 专属包，报错会直接指向越界的
  import 行；
- 自检：模块里必须存在带 `personal` 约束的文件（当前是 `cmd/w2x/spec_personal.go`、
  `internal/buildinfo/flavor_personal.go`），否则判定逻辑失效会让断言退化成永远通过。

## 6. 接线点

`cmd/w2x` 用一对 `//go:build !personal` / `//go:build personal` 的文件按 flavor 分派，两条命令面保持
同一个装配入口：

- `withFlavorModules(cli.Spec) cli.Spec`：personal 追加 `feedback`（distribution 原样返回）。
  `skills get/install` 不属于 flavor 差异：两种产物都注册，差异只在嵌入的文档集合（§7）。
- `flavorTrafficDeps(trafficcmd.Deps) trafficcmd.Deps`：personal 用它接入正则专项统计 observer
  （`internal/personal/regexstats`，记录格式见 [personal-regex-stats.md](personal-regex-stats.md)）。两个实现都必须原样返回 `trafficcmd.DefaultDeps()` 的其余字段，
  `TestFlavorTrafficDepsKeepsProductionWiring` 守住这一点。
- `flavorDiagnostics() cli.CommandDiagnostics`：distribution 返回 `diagnostics.Default()`；personal 通过
  `diagnostics.DefaultWithAfterAppend` 注入 Whistle 资源采样钩子（`internal/personal/whistlesample`，
  见 [personal-whistle-samples.md](personal-whistle-samples.md)），复用同一次只读目标解析与 state 读取。

命令面本身由 `TestFlavorCommandTree` 断言：黄金清单 `commonCommandTree` 是两种 flavor 共有的命令树，
`go test ./cmd/...` 与 `go test -tags personal ./cmd/...` 各比对一次，因此两版必须完全一致；personal 专属
命令只能登记进 `personalCommandTree`（当前只有 `feedback`）。注意 personal 的额外命令是**真实注册**，不是
隐藏帮助；distribution 调用它是未注册命令（usage、exit 2、不落盘）。

## 7. skill 覆盖层

随包 skill 与命令面一样按编译期 flavor 选择内容，但**公共正文只有一份**：

```
skills/
├── embed.go                              # 合并公共正文与 flavor 覆盖层，导出 Documents
├── overlay_distribution.go  (!personal)  # 覆盖层为空
├── overlay_personal.go      (personal)   # 嵌入下面两个文件
├── use-w2x/                              # 公共正文（两版都发布）
│   ├── SKILL.md
│   └── references/*.md
└── personal/use-w2x/                     # 只在 personal 产物里存在
    ├── SKILL.append.md                   # 追加到 SKILL.md 末尾的一小节
    └── references/feedback.md            # 追加到 data.references
```

- `skills/embed.go` 用 `//go:embed use-w2x` 嵌入公共正文，再按当前 flavor 合并覆盖层：`SKILL.append.md`
  以一个空行分隔追加到 `SKILL.md` 末尾，其余文件按相对路径进入文档集合。`w2x skills get` 读的就是这份
  合并结果（见 COMMANDS §1.4），不存在运行期的“当前是不是 personal”判断。
- `skills/overlay_personal.go` 带 `//go:build personal` 并只在那里 `//go:embed` 覆盖层文件，所以
  distribution 产物里没有这些字节。distribution 读 `references/feedback.md` 与读任意不存在的文档得到
  同一条错误；`cmd/w2x` 的测试既做进程内断言，也把 distribution 产物编到临时目录做字节搜索。
- 两层内容不复制：personal 不另存一份 `SKILL.md`，公共章节的修改两版自动同步。新增 personal 文档时在
  `skills/overlay_personal.go` 的 map 里加一项，不要整份复制。
- `cmd/w2x` 的文档一致性测试扫描两种构建各自的嵌入文档：代码块里的 `w2x <group> <leaf> --flag` 调用
  必须能在真实 `spec()` 命令树里找到对应路径与 flag。正文按实际命令面编写，测试白名单为空；新增或修改
  示例时不能靠抑制让过期调用留在随包文档里。

`skills install` 两版都从上述合并结果读取 name/description，生成相同职责的薄入口；不安装完整指南或 personal
追加节。Agent 后续用当前 PATH 上的 `w2x skills get` 读取完整内容，切换二进制 flavor 不需要复制手册。
安装委托固定的 `skills@1.7.4`，会联网下载 npm 包及运行依赖，遥测始终关闭。两版均不设默认 Agent：终端可交互
选择 Agent 与范围；非终端须显式 `--agent`，默认全局，`--project` 安装进 cwd（不寻找仓库根，且要求 `--agent`）。
交互显示名通过独立回执字段返回；两版项目安装后都只删除本次临时源的失效 use-w2x lock 条目，保留其他条目、
未知字段与空 skills 文件，清理异常以 warning 返回；global lock 不清理安装记录。
两版均在交互 add 前代用户关闭 find-skills 一次性提示（等同选 No），仅更新全局 dismissed 标记，
保留其余字段和权限；无法安全更新则返回 warning、继续安装。显式 --agent 路径不改此偏好。进程、lock 和 canonical 副本边界见
[COMMANDS §1.4](COMMANDS.md#14-skills)。

## 8. 当前边界

- 全部接线已完成：命令面与 `--version`（§3）、personal 路径与 feedback 预算锁（§4）、`skills get` 与 skill
  覆盖层（§7）、personal 的 `feedback` 命令与正则专项统计（§6）、两版共有的 Session 命令诊断日志
  （[diagnostics.md](diagnostics.md)）。
- `skills/personal/use-w2x/` 的正文已定稿：`SKILL.append.md` 是追加到 personal SKILL.md 末尾的一小节，
  `references/feedback.md` 是 personal 才有的反馈指引。两者都保留覆盖层唯一标记串，distribution 产物的
  字节搜索与 personal 的覆盖层生效断言继续使用它。
- 公共正文 `skills/use-w2x/` 按实际命令面编写；数据源与生命周期限制集中在
  `references/commands.md` 的「数据源与生命周期约束」一节。它与真实命令树的一致性由 `cmd/w2x` 的
  文档一致性测试在两种 tag 下各跑一次。
- 验证目标（`fmt-check`、`vet`、`test`、`test-race`、`test-personal`）沿用调用方的 `GOFLAGS`；只有 `build`
  与 `build-personal` 会清掉它。要确定按环境默认值跑检查时用 `GOFLAGS= make check`。
