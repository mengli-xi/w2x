# Session 第一档同步合并验收

> 本文是开发过程记录，仅供追溯，不替代当前版本验证。

基线 `733a070`。只改 name 删除屏障、kill 中间回执、空 reconcile、重复目录屏障、generated config 和 stop 三处合并。
锁的同步强度、其它持久文件的原子 writer、schema 与 dataVersion 不变。

## 改动与提交

| 提交 | 结果 |
| --- | --- |
| `c13d815` | exact name 删除后同步 names；absent 重试仍补屏障，失败不发布 finalized |
| `3e0e6cb` | kill 不写 commit 与五批进度镜像；删除 state 前保留 resources-deleted receipt |
| `3250513` | reconcile 两次相同 stable 观察且无 pending 时只读；否则取锁重查 |
| `2a16a54` | fresh 快照少一次 rules 同步；config 整批一次；diagnostics 与 state unlink 共用屏障 |
| `e6b902f` | generated config 保留 O_EXCL、完整写入、close，不再 fsync |
| `6ec23e6` | proof/invoked、sidecars/process-gone 各合批；artifacts-cleaned 后直接发布 stopped |
| `2860853` | config/state/name 目录同步返回错误时，不越过删除 checkpoint，重试补齐屏障 |

目录合并另需承担一个恢复责任：state-absent/resources-deleted 仍持 session 锁清理 diagnostics 和空 UUID
目录，否则共享屏障前掉电可能只保留 state 删除，跳过复活的 diagnostics。这不是扩大删除范围；未知内容、
symlink、容量限制与归属复核都保留。reservation-only 不引入 Session 目录清理。

## 真实 CLI 计数与耗时

四元组：数据写 / 文件 fsync / rename / 目录 fsync。只计 Go 侧，排除 stdout/stderr 与零字节闸门。
一个 attachment、无 active Round、一个 candidate；kill 前明确存在 diagnostics。new 使用
`--no-global-plugins --no-default-profile`。每轮为隔离 HOME/WHISTLE_PATH/workspace 下的
new → stop → start → running kill，路径均在 `/tmp`。使用已有 Node 24.18.0、Whistle 2.10.9，不安装依赖。

计数用 `/tmp/w2x-sync-bench.py` 生成 Go overlay：os.File.Write/Sync、os.Rename、Darwin 排他 rename、
Locker.Acquire；不改工作树或 GOROOT，不用插桩耗时做性能比较。

| 命令 | 改前四元组 | 改后四元组 | 取锁次数 | 无插桩 5 轮中位数（前 → 后） |
| --- | --- | --- | --- | --- |
| running kill | 53 / 53 / 69 / 93 | 33 / 33 / 42 / 58 | 16 → 9 | 895.2 → 676.2 ms（-24.5%） |
| stop | 11 / 10 / 11 / 12 | 8 / 7 / 8 / 9 | 1 → 1 | 265.8 → 220.5 ms（-17.0%） |
| session new | 36 / 36 / 41 / 55 | 32 / 31 / 35 / 46 | 8 → 6 | 2263.3 → 2144.0 ms（-5.3%） |

与旧审计的差异：基线已原子发布 journal/fresh epoch，new 多 2 次 rename，kill 多 1 次；锁本身仍为
2 写 / 2 文件同步 / 3 rename / 4 目录同步。无 diagnostics 的旧集成场景 kill 目录同步为 92，不混入上表。

无插桩样本（ms，按轮次）：

| 命令 | 改前 | 改后 |
| --- | --- | --- |
| new | 3211.2, 2204.6, 2097.0, 2263.3, 2322.8 | 3014.1, 2128.4, 2074.9, 2277.4, 2144.0 |
| stop | 242.3, 222.8, 323.4, 378.6, 265.8 | 319.9, 207.4, 220.5, 274.4, 172.1 |
| kill | 833.6, 895.2, 1296.5, 811.4, 1096.3 | 676.2, 517.5, 623.2, 784.3, 710.5 |

样本少、机器负载有波动，不声称统计显著或所有环境都能省同样时间。12 个保留输出的本实验 UUID 经精确
`pgrep -fl w2x-go1-<uuid>` 检查无残留匹配；不按模式发信号。每轮 kill 成功后临时目录由实验脚本清理。
原始计数、输出与耗时在 `/tmp/w2x-sync-{before,after}/`，不进仓库。

## 恢复与故障注入

入口：

```bash
TMPDIR=/tmp GOPROXY=off GOFLAGS= python3 scripts/acceptance/session-sync-fault.py
```

overlay 只存在于 `/tmp`；fixture 源在 `scripts/acceptance/syncfault/*.go.txt`，复用包内真实 repository、
use case、HTTP fixture 与内存锁/进程。生产代码没有故障开关。注入目录屏障前后、原子 writer 文件同步前后、
rename 前后和 unlink 前后，丢弃命令进度并重建仓库/用例。额外模拟目录 unlink 部分回退，不只检查页缓存的 ENOENT。

- name 回归先失败：`names directory syncs = 0, want 1`；补屏障后通过，含 absent 重试。
- kill：94 个边界中断，prepared receipt 可一直落后；恢复继续单调进度，不判 corrupt、不遗漏资源。
- 创建快照：16 个边界中断，完整快照先于 state 引用；fresh rules 只同步一次。
- generated config：真实 WriteConfig 的 write/close 后中断；另测文件缺失/半写，旧 candidate 不重复 spawn。
- stop：30 个边界中断，包含 pre-effect fence、合批退出事实、identity、artifact、终态；旧 root 已退出时不重放 Stop。
- 掉电顺序模型：config 的 rules/values 删除回退、state 已 absent 但 diagnostics 删除回退、name 删除回退，均能重试删除。
- 错误出口：让 config/state/name 的目录同步返回注入错误，断言 config 仍 pending、receipt 未 finalized；重建后重试收敛。
- 旧状态：用 `733a070` 生产代码在测试二进制中生成 18 组 kill state/receipt 和 7 份 stop checkpoint；
  只替换临时 HOME（含编码路径），运行身份为原 fixture 的合成身份。覆盖 prepared、committed、每批旧进度、
  resources-deleted、completed/finalized，以及 proof-only、sidecars-only、publishing-stopped。
  新代码逐组恢复；不改变 reader 校验或 wire 字段。
- 未删除、跳过或放宽任何已有断言。新测试与独立 overlay 验收不替换已有测试。

这是软件故障/顺序模型，不是真实断电。边界注入用 panic 中断，底层文件 defer 仍会执行；既有原子 writer/
journal 子进程退出测试继续负责 temp/半写/rename 的进程崩溃窗口。它不能证明硬件或文件系统的断电实现正确。

## 未顺手修改的同类缺口

以下为当时的历史记录。后续三处修补与锁普通 fsync 的计数/验收见
[锁同步验收](session-lock-fsync.md)，不改写本包的基线结果。

- `Repository.DeleteCreatingState` 删除 state/UUID 目录后没有同步 Session/sessions 父目录，随后创建回滚会删除 name。
- `Repository.DeleteNameRecord` 的 reserved name 回滚删除没有同步 names；调用方随后可报告清理完整。
- `proc.RemoveOwnedFile` 删除 runtime 文件不同步父目录，stop 的 artifacts-cleaned、kill 的 runtime checkpoint
  都可能依赖这次删除。未把本包扩成全部 runtime 删除屏障修补。

这三项是源码观察，不冒充已经复现的掉电缺陷；按任务约束只记录，后续单独评估。

## 验证边界

命令参数、公开输出与帮助没有变化，README/skill 无需更新；写序与恢复契约已同步到 session-kill、
session-stop-start、session-state、session-new、session-attach。

- `make check` 退出 0：格式、三组 vet、默认/race/personal 测试、flavor 检查、两种构建均通过。
- 指定 integration 命令退出 0，14 个包通过；真实 Whistle 闭环、CLI SIGKILL 恢复和 10 轮立即 stop/kill 均通过。
  三条 SKIP 仅为 `TestLockHelperProcess`、`TestLockContentionChild`、`TestLockQueueChild` 在父测试中的 helper 入口，
  不是能力不足或沙箱限制跳过；对应子进程测试正常执行。无需要宿主机补跑的环境 skip。
- overlay 故障验收退出 0。原始日志在 `/tmp/w2x-sync-{make-check,integration,fault-complete}.log`。

未运行真实安装测试，不执行 npm ci/install，不操作用户实例、设备代理或证书。
宿主机可重复（不是因环境受限而尚未通过的门槛）：

```bash
export GOPROXY=off GOFLAGS= W2X_TEST_NODE=/path/to/node
export W2X_TEST_WHISTLE_CLI=/path/to/node_modules/whistle/bin/whistle.js
make check
TMPDIR=/tmp go test -tags integration -p 1 -count=1 ./internal/session/... ./internal/storage/... ./internal/commands/session
TMPDIR=/tmp python3 scripts/acceptance/session-sync-fault.py
```
