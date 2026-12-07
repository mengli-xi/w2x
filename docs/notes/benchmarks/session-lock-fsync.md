# Session 锁普通 fsync 与删除屏障验收

> 本文是开发过程记录，仅供追溯，不替代当前版本验证。

基线 `c3b23ee`。本包补三处删除屏障，并把锁证据的同步改为普通 fsync；不合并 receipt、
detach 尾批、healthy start、new/start checkpoint 或两份 owner。schema、dataVersion、CLI 参数不变。

实现提交：`344715e` 补删除屏障；`9062bfc` 把锁同步改为普通 fsync。

## 修法与承诺

- `DeleteCreatingState` 的 state unlink 先同步 UUID 目录，rmdir 后再同步 sessions，才允许回滚释放 name。
  `DeleteNameRecord` 的 reserved unlink 后同步 names，才返回删除成功。现存记录的 revision/lifecycle/
  UUID/phase、锁复核与未知条目保护不变；已 absent 的重试补屏障。
- reserved name 清理仍沿用调用方的 best-effort 回滚与原始创建错误，不另造回滚 checkpoint 或错误协议。
  若屏障失败后掉电让 reserved 复活，下次同名 new 沿既有 reserved-only 窗口收敛；不宣称名称一定已释放。
- `proc.RemoveOwnedFile` 返回 Removed/Absent 前同步现存父目录；同批入口 `RemoveOwnedFiles` 每个父目录
  只同步一次，失败返回 `ARTIFACT_DIRECTORY_SYNC_FAILED`。proc.Stop、stop 的 artifacts-cleaned 与 kill 的
  runtime 批次接入同批入口；屏障失败不越过相应 checkpoint。candidate 回滚原来逐项写 checkpoint，
  不跨这些 checkpoint 合并屏障。generated config 启动后的删除也补上目录屏障。
- 锁 pending/canonical owner 与 pending/quarantine 清理、释放保留原同步次数，只把平台调用改为
  `unix.Fsync`。普通 writer 显式保留 `(*os.File).Sync`；两个 LockOwner 窄入口共用安全写入代码，
  不改变 session/name/receipt/journal/epoch/Rules/Values/HEAD 的强度。没有全局开关或新增依赖。
- 本地进程崩溃后 stale 判定不变。掉电后 owner 可能未落盘，但旧进程也已不在，仍按原 birth、
  invalid owner 的 10 秒 grace、quarantine 后 dev/ino/ownerToken 回读回收。live/unknown 不回收；
  O_EXCL、no-replace、operationId、所有权与失败出口不变。业务恢复依赖强同步状态，不依赖锁 owner 留存。

## 真实 CLI 计数与耗时

四元组：数据写 / 文件同步 / rename / 目录同步。只计 Go 侧，排除 stdout/stderr 与零字节闸门；
文件和目录同步总数均含 FULL 与普通 fsync。Darwin 上 `File.Sync` 记 FULL，锁的 `unix.Fsync` 记普通。
一个 attachment、无 active Round、一个 candidate，running kill 前存在 diagnostics；new 带
`--no-global-plugins --no-default-profile`。每轮隔离 HOME/WHISTLE_PATH/workspace，均在 `/tmp`，
顺序 new → stop → start → running kill；使用已有 Node 24.18.0、Whistle 2.10.9，不安装依赖。

计数由 `/tmp/w2x-lock-bench-final.py` 生成 Go overlay：os.File.Write/Sync、os.Rename、Darwin 排他
rename、Locker.Acquire 与锁专用 fsync；不改 GOROOT 或工作树。改前 plain 二进制在改代码前构建，
改后 plain 从最终实现构建。计时不使用插桩二进制；最终样本在测试任务结束后串行各跑 5 轮，
不混用早期预热/核对样本。插桩 new 本身可达数秒，不用于性能结论。

| 命令 | 改前四元组 | 改后四元组 | FULL / 普通（前 → 后） | 取锁 | 无插桩 5 轮中位数 |
| --- | --- | --- | --- | --- | --- |
| running kill | 33 / 33 / 42 / 58 | 33 / 33 / 42 / 62 | 91 / 0 → 41 / 54 | 9 → 9 | 796.8 → 469.2 ms（-327.6 ms，-41.1%） |
| stop | 8 / 7 / 8 / 9 | 8 / 7 / 8 / 13 | 16 / 0 → 14 / 6 | 1 → 1 | 231.7 → 190.5 ms（-41.3 ms，-17.8%） |
| session new | 32 / 31 / 35 / 46 | 32 / 31 / 35 / 47 | 77 / 0 → 42 / 36 | 6 → 6 | 2256.2 → 1978.9 ms（-277.3 ms，-12.3%） |

改后同步细分：

| 命令 | FULL 文件 / 目录 | 普通文件 / 目录 |
| --- | --- | --- |
| running kill | 15 / 26 | 18 / 36 |
| stop | 5 / 9 | 2 / 4 |
| session new | 19 / 23 | 12 / 24 |

每次锁 acquire+release 仍为 2 写 / 2 文件同步 / 3 rename / 4 目录同步，六次屏障全部为普通 fsync。
kill/stop 新增的 4 次 FULL 目录屏障，分别来自 proc.Stop 清理与后续 runtime 清理，各自按父目录
合批为 2 次；它们跨不同 checkpoint，恢复时即使已 absent 也须确认屏障。new 新增 1 次 FULL
目录同步来自启动后 generated config 删除。正常成功路径不经过 creating state / reserved name 回滚，
这两处修补不改变上表成功路径计数。数据写、rename、取锁次数均未减少。

样本（ms，按轮次，不丢弃慢样本）：

| 命令 | 改前 | 改后 |
| --- | --- | --- |
| running kill | 627.1, 796.8, 826.7, 827.2, 738.9 | 406.1, 631.7, 487.2, 469.2, 417.2 |
| stop | 320.2, 241.6, 231.7, 214.9, 168.6 | 217.3, 158.2, 235.0, 190.5, 148.4 |
| session new | 2256.2, 2384.2, 2261.1, 2158.6, 2063.9 | 3900.7, 1886.5, 1975.0, 1978.9, 2075.9 |

这是“锁降强度 + 补删除屏障”的净变化，不是只改锁的独立因果实验。五轮样本少，机器负载、
Whistle 启动和 CA 生成有波动；不声称统计显著，也不把估算的节省毫秒数当作保证。
17 个保留输出的实验 UUID（含早期核对轮次）经精确 `pgrep -fl w2x-go1-<uuid>` 检查无匹配，
没有按模式发送信号；最终轮次另记录本次 API PID/birth。每轮 kill 成功后删除本轮临时目录。
原始结果在 `/tmp/w2x-sync-locks-{before,after}/`，早期核对样本在 `/tmp/w2x-lock-before-explore/`，不进仓库。

## 回归与故障验收

三项修复先分别复现失败：UUID 目录、reserved names、runtime 父目录的同步计数均为 0（要求 1）。
补屏障后，删除计数、同目录合批、absent 重试、同步错误与重建后续接均通过。

`session-sync-fault.py` 仍只用 `/tmp` overlay，不向生产加故障开关：

- 创建回滚：state/UUID 与 sessions 两级屏障、reserved name 屏障；分别注入同步失败并重建仓库续接。
- runtime：普通文件删除/absent 重试，同目录两项共用屏障，目录同步失败转 residual。
  真实 stop 用例不写 artifacts-cleaned/stopped，真实 kill 用例保持 runtime pending，重试均收敛。
- kill 110 个边界中断、stop 42 个边界中断、创建快照 16 个边界中断全部续接；保留旧断电顺序模型。
- 锁真实 acquire/release 检查 2 文件/4 目录普通同步且没有强目录同步；六个同步位置分别注入错误，
  发布或释放失败可见，恢复同步后可再次 acquire/release。

没有删除、跳过或放宽已有断言，也没有原测试要求锁必须使用 FULL。唯一既有 fixture 调整：
stop 故障测试把 fake OS 的主进程退出事实移到 artifact 清理之前，与真实 proc.Stop 顺序一致；
新增 unlink/目录边界才不会在“fake 主进程还没退出”的位置中断。原“不重放已退出主进程的 Stop”断言保留。
原子 writer 的文件同步注入适配为同时识别旧 `handle.Sync()` 与新显式回调；未减少边界或断言。

## 验证与限制

- 最终 `make check` 退出 0：格式、三组 vet、默认/race/personal 测试、flavor 检查、两种构建均通过。
  锁的现有并发、stale、崩溃恢复测试均保留并通过。
- 指定 integration 退出 0，14 包通过；真实 Whistle 闭环、CLI SIGKILL 恢复、10 轮立即 stop/kill 通过。
  仅三个 helper 入口 SKIP（TestLockHelperProcess / TestLockContentionChild / TestLockQueueChild）；
  对应子进程测试正常执行，不是环境能力跳过。
- integration 之后运行指定 fault 脚本，退出 0。`GOOS=linux go build ./...` 与 `GOOS=linux go vet ./...` 均退出 0。
- 没跑真实安装测试，不执行 npm ci/install，不改用户实例、设备代理或证书。README/help/skill 无需更新：
  命令参数、公开输出与使用流程未变；锁协议、状态和删除写序在 docs 同步。
- 软件中断与目录顺序模型不是真实断电；不能证明硬件缓存的断电行为。Linux 只交叉构建/vet，
  不是 Linux 运行时验收。没有因本机环境限制留下必须由协调者补验的项目。

日志：`/tmp/w2x-lock-{check-delivery.log,integration-final.jsonl,fault-accepted.log}`。
协调者可在宿主机重跑（本轮均已通过，不是待补门槛）：

```bash
export PATH=/path/to/go/bin:/path/to/node/bin:$PATH
export GOPROXY=off GOFLAGS= TMPDIR=/tmp
export W2X_TEST_NODE=/path/to/node
export W2X_TEST_WHISTLE_CLI=/path/to/node_modules/whistle/bin/whistle.js
make check
TMPDIR=/tmp go test -tags integration -p 1 -count=1 ./internal/session/... ./internal/storage/... ./internal/commands/session
TMPDIR=/tmp python3 scripts/acceptance/session-sync-fault.py
GOOS=linux go build ./...
GOOS=linux go vet ./...
```
