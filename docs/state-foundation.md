# 本地状态基础（实现说明）

- 状态：已实现（Session 生命周期命令 `new/start/stop` 已基于本包实现）
- 代码：`internal/storage`、`internal/storage/lock`、`internal/process`
- 相关契约：[总设计 §3](DESIGN.md)、[Session 持久状态](session-state.md)、
  [session new](session-new.md)

本文件记录 Session 生命周期要用的本地状态地基：路径布局、安全文件读写、严格 JSON 解码、进程
birth identity 和本地 mutation 目录锁。它不定义任何 `w2x session ...` 命令，也不定义 session 状态文件
schema。

## 1. 路径布局

状态根固定为 `<HOME>/.w2x`，不自动迁移或识别旧目录；升级前用旧版本 stop 或 kill 全部 Session。HOME 由调用方注入（`storage.NewPaths`），
包内不读环境变量，也没有根目录覆盖开关；解析路径本身不产生任何副作用。

```text
<HOME>/.w2x/
  sessions/    每个 Session 的归属根
  names/       session name 索引
  workspaces/  workspace 绑定
  locks/       mutation 锁（与 session 数据分开）
  operations/  长操作记账
  receipts/    回执
  runtime/     starting metadata、生成的配置等运行期数据
               runtime/observers/<uuid>/<observationId>.json 是观察命令的临时状态文件，
               由 storage.Paths 的 ObserversRoot/ObserversDirectory/ObserversFile 派生（见 session-stats.md）
```

`Paths` 提供上述目录的取值函数与锁路径函数；动态段（UUID v4、session name）在拼路径前先做语法校验，
业务代码不自行拼字符串。`Paths.EnsureRoot` 显式创建并校验 `<HOME>/.w2x` 0700 目录：
HOME 允许本身是符号链接（macOS 临时目录等），从 `.w2x` 起的 owned 分量必须是真实目录。
`.w2x` 还须属于当前有效用户：状态入口先在 no-follow 打开的目录 fd 上只移除 group/other 位，
手工创建的 0755 根会收紧为 0700，不另写诊断文件；不增加已有 owner 权限，属主不符、非目录或 symlink
以 `STATE_ROOT_UNSAFE` 拒绝。`reasonCode` 分别为 `STATE_ROOT_OWNER_MISMATCH`、
`STATE_ROOT_NOT_DIRECTORY`、`STATE_ROOT_SYMLINK`、`STATE_ROOT_OWNER_PERMISSIONS_REQUIRED`；
无法证明属主的平台返回 `STATE_ROOT_OWNER_UNAVAILABLE`，检查前后目录身份不同为 `STATE_ROOT_CHANGED`。
全新 setup 的目录创建与 `Paths.EnsureRoot` 均使用 0700。

## 2. 安全文件读写

`internal/storage` 提供的原语与保障：

- 私有目录 0700，私有文件 0600；已存在的符号链接或类型不符立即失败，不跟随链接写入。
- 原子写：同目录 0600 临时文件 → 写入 → 在 fd 上 `chmod` 收敛权限 → `fsync` → `rename` → `fsync`
  目录。`rename` 之前失败时只删除本次 `O_EXCL` 创建的临时文件，已有目标保持原样；`rename` 之后只剩
  目录 `fsync` 一步，它失败无法回滚，因此返回 `*DurabilityError`（`reasonCode=DIRECTORY_SYNC_FAILED`）
  明确表示“目标已替换但未确认持久化”。调用方不得把它当成“写入没有发生”并据此重放 mutation：读回的
  内容可能已经是新版本，必须按失败上报并由上层重新读取/收敛。
- 已存在的共享配置重写可显式使用 `AtomicRewriteConfigFileGuarded`：复用同一原子 writer，temp 仍为 0600，
  完整写入后在 fd 上应用原文件 `Mode().Perm()`，只保留普通权限位，不保留 setuid/setgid 等特殊位；发布前
  复核权限，已观察到权限改变则拒绝（`FILE_MODE_CHANGED`），不能把期间收紧的权限放宽回旧值。缺失、symlink、
  非普通文件和 group/other 可写仍拒绝。其他私有 writer 及原 `AtomicWriteConfigFileGuarded` 的 0600 契约不变。
- 有上限读取：先 `lstat` 再以 `O_NOFOLLOW` 打开，并在打开后的 handle 上重验普通文件/0600/大小；
  多读一个字节区分“恰好到上限”和超限，超限时调用方拿不到任何内容。
- 锁 owner 独占写入：`CreateLockOwnerExclusive` 以 `O_CREAT|O_EXCL|O_WRONLY`（含 `O_NOFOLLOW`）创建
  0600 文件，经 fd 写完整内容、在 **fd 上** `chmod` 收敛权限（不按路径二次查找，避免目录被替换后改到
  别人文件上）、`fsync` 文件与父目录；目标已存在即失败，绝不覆盖。
- 完整内容排他发布：`AtomicCreatePrivateFileGuarded` 复用原子 writer 的 temp/write/fd chmod/
  文件 fsync/close/fence 顺序，再用 `RenameNoReplace` 提交、fsync 父目录。不额外同步 temp 目录；
  canonical 只会 absent 或完整。目录同步失败返回 `DurabilityError` 并保留 canonical；journal 与
  fresh epoch 用它，锁 owner 的 `O_EXCL` 协议不变。崩溃 temp 不被当成 intent，恢复见
  [attachment 事务](session-attach.md#3-事务协议epoch--journal)。
- 排他移动：`RenameNoReplace` 使用 Darwin `renamex_np(RENAME_EXCL)` 或 Linux
  `renameat2(RENAME_NOREPLACE)`（复用 x/sys）。目标存在返回 `RENAME_TARGET_EXISTS` 且支持
  `errors.Is(err, fs.ErrExist)`；源不存在仍支持 `fs.ErrNotExist`。平台/文件系统不支持返回
  `ATOMIC_NOREPLACE_UNSUPPORTED`，不退回先 lstat 再普通 rename，也不使用 hard link。
- 删除：`RemoveOwnedDirectory` 不用 `rm -rf`，每层限制条目数与递归深度，遇到符号链接或非普通文件
  立即失败；调用方必须先完成 owner/stale 校验。
- 错误以稳定 `reasonCode` 表达（`FILE_NOT_REGULAR`、`FILE_MODE_INVALID`、`FILE_TOO_LARGE`、
  `OWNED_DIRECTORY_SYMLINK` 等），由上层折算成 `SESSION_STATE_IO_FAILED`。

严格 JSON 解码（`DecodeStrictJSON` / `DecodeVersionedJSON`）拒绝未知字段、任意层级的重复 key、尾随内容
和空文档。`DecodeVersionedJSON` 对缺失或不支持的 `schemaVersion` 返回 `*SchemaVersionError`
（`errors.Is(err, ErrUnknownSchemaVersion)`），调用方据此拒绝覆盖较新的状态，而不是按旧 schema 解析后
写回。

key 匹配是**逐字节精确**的：解码前先按目标类型遍历文档，每个对象 key 必须与 struct 的 json tag/字段名
完全相等，否则返回 `*UnknownFieldError`（错误文本沿用 encoding/json 的 `unknown field "..."` 形状，
上层可复用同一字段名提取，但匹配不再大小写不敏感）。因此 `{"schemaVersion":1,"SchemaVersion":2}` 和
`{"SCHEMAVERSION":3}` 都会被拒绝，不会出现“大小写变体覆盖已校验值”。嵌套 struct、slice/array 中的
struct、匿名字段提升同样覆盖；`map`、`interface` 与实现 `json.Unmarshaler` 的类型由类型自己负责精确
匹配（`LockResource` 就通过 `DecodeStrictJSON` 复核自己的 wire 字段）。map 的 key 是数据而非 wire 字段
名：大小写不同的 key 是不同数据 key，完全相同的重复 key 仍然拒绝。

**已交付检查点写出的落盘文件，后续检查点必须能读。** 检查点交给用户验收后，用户的真实 HOME 里就有了
这一版的文件；后续检查点改落盘结构时：

- 升 `schemaVersion`，写出一律用新版本；
- reader 按版本分发到各自的精确 wire 类型，旧版本在内存里升级成新版本，不就地改写文件，下次正常写入时
  自然落成新版本；补上的字段只能取旧版本下成立的事实，说不清就停下来定规则，不填默认值；
- 兼容旧版本不放宽校验：旧版本里出现新版本才有的字段照样拒绝；
- 每次改落盘结构都加旧版本夹具测试，放在对应包的 `testdata/`，文件名注明检查点。公开夹具可在
  已交付 wire 形状上将运行身份整体替换为合成数据；须保持字段集合/顺序、schema、路径编码与交叉
  引用一致，注明合成来源，并继续覆盖严格解码、内存升级、读不改盘与拒绝混合版本，不能放宽 reader。

检查点 2 的 kill 回执与 Session durable state 就是这样处理旧版本文件的：回执只处理检查点 1 的 v1
（见 [session-kill.md](session-kill.md) §5）；Session state 的 v1 有两个已交付形状（检查点 1 与检查点 2），
reader 按形状分发，见 [session-state.md](session-state.md) §3。

## 3. 进程身份

`internal/process` 实现契约里的 `Identity`：`Observe(pid)` 返回 `live(processStartId, precision)`、
`missing` 或 `unknown(reason)`；`Compare(expected, observation)` 返回
`same-or-indistinguishable`、`reused`、`missing` 或 `unknown(reason)`。

- darwin：通过 `golang.org/x/sys/unix` v0.49.0 的进程内 sysctl 读取 `kern.bootsessionuuid` 与
  `kern.proc.pid` 的 `Proc.P_starttime.Sec`，不执行 `/usr/sbin/sysctl` 或 `/bin/ps`。
  boot UUID 仍严格解析并规范化为小写；启动时间保留秒级、不加入微秒。token 逐字保持
  `darwin-ps-v1:<uuid>:<epoch-seconds>`，precision `second`；scheme 中的 `ps` 是持久化兼容名，
  不能改名使已有 Session、锁 owner 与 kill 回执变成 cross-scheme。宿主机对拍确认 SZOMB 的旧
  `ps lstart` 同样给出原启动秒，signal 0 成功；因此 zombie 仍为 live，不能当成已退出。
- linux：`/proc/sys/kernel/random/boot_id` + `/proc/<pid>/stat` 第 22 字段（从最后一个 `)` 之后切
  字段，comm 里的空格和 `)` 不影响编号）。token 为 `linux-proc-v1:<uuid>:<ticks>`，precision `tick`；
  linux 代码在 macOS 上也能编译，解析逻辑用 fixture 单测。
- darwin 的 PID sysctl 无记录时，x/sys v0.49.0 将零长度响应映射为 EIO；EIO/ESRCH 均走原
  `probeMissing`：只有 signal 0 得到 ESRCH 才返回 `missing`，EPERM/EACCES 是
  `unknown/permission-denied`，仍存在或其他探测失败为 `unknown/io-failed`。sysctl 本身的失败
  不授权删除或 signal；权限与非法字段仍映射到既有 unknown reason。
- token 解析先看 1–256 字节与通用 grammar（`<scheme>:<payload>`），已知 scheme 再做精确 grammar；
  已知前缀但 UUID 大小写、字段数、前导零不合法一律 `unknown/malformed-platform-data`，未知 scheme 是
  `unknown/cross-or-unknown-scheme`。两者都不会被折叠成 `reused`。
- darwin 单测在 sysctl 读取边界注入 boot UUID 与启动字段，并与旧 lstart 解析夹具对拍；另有真实
  自身/自建子进程 PID 的 C/UTC ps lstart 逐字符串 token 对拍（每次 2 s 超时，ps 不可用则 skip），
  宿主机命令见 [验收说明](acceptance.md#darwin-身份-token-宿主机补验)。真实身份、
  锁与观察者测试以独立内核读取预检环境能力，不再因为 `/bin/ps` 禁止执行而跳过。
- `Observe` 仍是一次原始观察；`ObserveWithRetry(ctx, identity, pid, options)` 是统一的只读重读机制，
  由启动、stop/kill 的准入与恢复、完整所有权证明、signal 前 birth/lineage 复核、退出确认、candidate
  回滚与 `ProvenGone` 共用。running 健康检查（包括 traffic 准入、status/list）通过同一个
  `proc.ProveOwnership` 接入；锁 owner 与 kill claim 身份采集也复用它，覆盖 new 的 auto-attach 取锁；traffic wait 发布 ready 前的观察者自身身份注册也接入，服从注册 context。
- 可重试原因仅为 `timeout`（取证超时）与 `io-failed`（平台读取失败）；`permission-denied`、`malformed-platform-data`、`unsupported-platform`、
  `cross-or-unknown-scheme` 不重试。live token 的未知 scheme 也不会触发重读。`io-failed` 本身较粗，
  可能包含持续性 I/O 故障，因此只能有界重读，不能据此宣称故障一定暂时。
- 每次取证最多 3 次（含首次），固定 200 ms 退避；独立总上限仍为 12.4 s（沿用旧 darwin 两条 2 s 命令 × 3
  次 + 两次间隔计算出的预算），同时受调用方 context/deadline 与注入时钟 deadline 的更短预算约束。剩余时间不足
  一次间隔时不再等待/采集；已取消或已到期时可为 0 次。`Now`/`Wait` 可注入，单测不为重读真睡。
  darwin 不再有子命令及其 2 s 超时；同步 sysctl 不能在内核调用中途被 context 中断，在每次调用
  前后检查取消/截止，不发布过期结果，也不启动可能遗留的采集 goroutine。
- 重试只包住身份读取，不包 signal、`w2 stop` 或删除。重读用尽仍返回 unknown（同步读取返回时若总预算
  已到期则为 unknown/timeout），调用方保持原有 busy、ownership failure 或 residual，不当作 gone/live。
  stop 的退出确认仍共享原有 5 s 窗口，健康检查仍共享原有 5 s ProofDeadline，不为每次重读重置预算。
- `Locker` 按实例缓存一次成功且 scheme 已知的**本进程** birth identity；PID 与 `os.Getpid()` 精确
  相等才可复用。当前进程仍存活时其 PID 不会被复用，boot/birth token 也不会变化；缓存不包含锁状态
  或其他 PID 的存活事实。并发首次采集串行化，等待与采集共享 12.4 s 身份预算并服从各调用 context；
  unknown/未知 scheme 不缓存，后续 acquire 仍可重新有界取证。取消不发布新的 owner。
- acquire 及闸门内自身 artifact 的 stale 检查都复用该自身证据，避免持有闸门时反复读取平台身份；比较仍
  使用原 token grammar，不能把未知 scheme 当 reused。其他 PID 的 stale 判定、`session stats` 的
  观察者存活展示与 benchmark 自检仍用原始观察；锁回收协议不变；darwin 进程表改用 `kern.proc.all` 的 PID/PPID，
  仅在 sysctl 边界排除 `(PID=0, PPID=0)` 的 kernel_task（旧 ps -ax 不列出），
  其余非正 PID/负 PPID 整体报错，保持下游正 PID 不变量。`kern.proc.all` 每轮先查大小，
  预留 1/8 加 16 条增长空间；最多 3 轮读取（2 次 ENOMEM 重试），轮间及调用前后检查 context。
  用尽按既有 topology-unavailable 返回，Stop 不发信号；同步系统调用自身不可中途取消。
  Linux 进程表仍用 ps；`session stats` 的 CPU/RSS/进程数采样仍执行 ps，
  其他 PID 的 unknown 仍按 busy，不能授权回收。

## 4. 目录锁

锁目录位于 `.w2x/locks/`：

```text
locks/session-<uuid>.lock/owner.json
locks/session-name-<name>.lock/owner.json
locks/attachments.lock/owner.json
locks/kill-audit.lock/owner.json
locks/feedback-budget.lock/owner.json        # 只在 personal 构建里出现
locks/.artifacts/<sha256(canonical resource)>/<ownerToken>.(pending|quarantine)/owner.json
locks/.gates/<sha256(canonical resource)>.gate
```

`feedback-budget.lock` 是 personal 产物的本地存储锁（`feedback` 的累计预算检查与写入，见
[feedback.md](feedback.md) §4.1）：distribution 构建不装配 feedback 命令，因此既不会创建这把锁，
也不会创建它的闸门与 artifact 目录。资源 kind 是 `feedback-budget`，**不携带动态段**——预算是全局
事实，所有提交共用同一把锁。

`.gates/` 是跨进程排队闸门：每个 canonical resource 一个空普通文件（0600），文件名的动态段与
`.artifacts/` 一样是 canonical resource JSON 的 SHA-256，因此同一把锁的所有进程永远指向同一个
inode。闸门只承载 `flock` 独占，不承载 owner 或任何证据；放在独立目录而不是 `.artifacts/` 之下，
是因为 artifact 枚举只接受 `<uuid>.(pending|quarantine)`。闸门文件**永不删除**：`unlink` 与 `flock`
存在竞态（先删再建会让两个进程各自锁住不同 inode 并同时进入临界区）。残留代价是每个曾用过的
resource 一个 0 字节文件（目录项本身几十字节），上限约等于“Session 数 + name 数 + 3 个全局锁
（attachments、kill-audit、feedback-budget）”，因此不设回收。

owner 是精确 wire schema（字段顺序固定，最大 4 KiB）：

```json
{
  "schemaVersion": 1,
  "ownerToken": "<uuid v4>",
  "pid": 12345,
  "processStartId": "darwin-ps-v1:<uuid>:1783728000",
  "operationId": "<uuid v4>",
  "operation": "session.stop",
  "resource": { "kind": "session", "sessionId": "<uuid v4>" },
  "acquiredAt": "2026-07-11T00:00:00.000Z"
}
```

`operation` 是封闭集合（`session.new/start/stop/kill/attach/detach`、`record.mutate`、`rules.mutate`、
`rules.rebuild`、`attachment.reconcile`、`session.name-reconcile`、`kill.audit`、`feedback.submit`）；
`resource` 是 `session` / `session-name` / `attachments` / `kill-audit` / `feedback-budget` 的封闭
union，且必须与 canonical 锁路径互相反推。`feedback.submit` 与 `feedback-budget` 只在 personal 构建
里出现（feedback 与 Session 数据无关，不能复用任何 session/record/reconcile 标签），它的 resource
不携带动态段（见 [feedback.md](feedback.md) §4.1）。每种 kind 只允许自己的动态段出现：冗余字段即使
为空（`{"kind":"attachments","sessionId":""}`）也按非法文档拒绝，避免同一 resource 出现多种写法。
owner 解析失败（未知字段、重复 key、未知 schemaVersion、未知 operation、resource 不匹配）只意味着
“owner 无效”，不允许被当作 mismatched identity 证据。

锁的同步只用普通 `fsync(2)`：pending/canonical owner 的文件同步、发布后的目录同步、pending/
quarantine 清理与释放后的目录同步，均由 `internal/storage/lock` 显式选择。Darwin 用 `unix.Fsync`，
不请求 `F_FULLFSYNC`；Linux 同样调用 fsync，行为不变。同步次数与失败出口不省略。
`AtomicWriteLockOwner` / `CreateLockOwnerExclusive` 只复用安全 writer 的窄入口，不改变普通原子写；
`session.json`、name、receipt、journal/epoch、canonical Rules/Values/HEAD 继续使用 `File.Sync`
（Darwin 为 `F_FULLFSYNC`）。generated config 的既有无同步策略不变。

本地进程崩溃后，owner 的 stale 判定与回收不变。系统掉电后 owner 文件或目录项可能没有落盘，
但旧进程也已不在；合法 owner 仍按 birth identity 判定，缺失/无效 owner 仍给 10 秒 grace，
随后移入 quarantine、回读 dev/ino 与 ownerToken 后才回收。live/unknown 不回收，不因弱同步绕过宽限。
这不是零同步，也不承诺锁证据在掉电后一定保留；业务恢复仍由强同步的持久状态与 checkpoint 决定。

获取与回收：

1. 采集自身 `processStartId` 失败 → `SESSION_PROCESS_IDENTITY_UNAVAILABLE`，不发布任何 canonical
   证据。校验与身份采集都在拿闸门之前完成，失败时不会占用队列。
2. 先拿该 resource 的排队闸门（`locks/.gates/<hash>.gate`，`O_NOFOLLOW` + 0600，`flock` 独占）。
   闸门把“进入 artifact/canonical 竞争”串成一条队列：同一时刻只有一个进程发布 pending，因此步骤 3
   的 precheck/postcheck 不会让同时起步的竞争者互相让位。闸门一直持有到 `Release`（释放失败也释放
   闸门），进程退出（含 `kill -9`）时由内核释放，不需要回收。
   - 等闸门与等锁共享同一个 deadline（默认 `DefaultWaitBudget` = 10 秒）。命令层装配 `Locker` 时统一
     传 `WaitBudget: lock.DefaultWaitBudget` 与命令 ctx 作为 `WaitContext`，不在各命令里散落常量。
   - 闸门等待用真实时间推进（注入的 `Clock` 只用于 owner 时间戳与宽限判定），轮询 2 ms → 25 ms，
     可被 ctx 取消。
   - 预算用尽仍拿不到闸门 → `SESSION_LOCKED`，`reasonCode=QUEUE_GATE_BUSY`，`details.waitedMs`
     给出实际等待毫秒；等待期间 ctx 取消 → `CLI_COMMAND_CANCELLED`（`reasonCode=WAIT_CANCELLED`）。
   - 不支持 `flock` 的平台退化为无闸门：仍保留有界重试与全部 canonical 证据检查（步骤 3–11），
     只是同一资源上同时起步的竞争者无法真正排队，可能需要更多次重试才收敛。
3. 先在 `.artifacts/<resource>/` 发布 `<ownerToken>.pending`（含 owner），再做 artifact precheck；
   然后竞争 canonical 目录：`mkdir` 成功即持有，随后以 **create-if-absent**（`O_CREAT|O_EXCL`）
   发布 owner。不能用“临时文件 + 普通 rename”按路径覆盖写：本次 mkdir 的目录可能在这中间被别人按 10 秒
   宽限回收重建，rename 会把后来者的 owner 顶掉。O_EXCL 让目标已存在时直接失败，绝不覆盖。
4. 发布 owner 后用 ownerToken/operationId 做 canonical readback（effect fence），再做 artifact
   postcheck：若此时出现 live/unknown/宽限内的其他 writer 证据，把自己刚发布的 canonical 移入
   quarantine 并以 busy 失败，不进入临界区。拿到闸门后这种证据只可能来自旧版本进程（绕过闸门）或
   未过宽限期的遗留 artifact；这类 busy 会在同一 deadline 内带退避重试（25 ms → 250 ms），超时才报
   `SESSION_LOCKED`。
5. 已存在的锁：owner 合法时按进程身份比较 —— `same-or-indistinguishable` 或 `unknown` 一律
   `SESSION_LOCKED`；只有 `missing`/`reused` 才是 stale。stale 回收最多重试一次。
6. owner 缺失、损坏或未写完时按锁目录 mtime 给 10 秒宽限，超时才回收；这一路不使用 mtime 判断合法
   owner 的存活。
7. 回收与释放都先 `rename` 到 `<token>.quarantine`，再用 dev/ino 与 ownerToken 回读校验；不一致
   就还原。因此两个竞争者不会互删，也不会删除后来者新建的锁。stale 回收与 pending abort 用随机
   token，`Release` 用自己 owner 的 ownerToken（残留 fence 能指回持有者）。
   artifact 名必须是 `<uuid v4>.(pending|quarantine)`，token 段按 UUID v4 精确校验。
8. 释放复用同一 fence，ownerToken/operationId 不匹配返回 `OWNER_MISMATCH`，绝不删除别人的锁。
   读取 canonical 目录/owner 本身的 IO 失败返回 `IO_FAILED` 且不移动 canonical——无法证明归属不等于
   别人拿走了锁，两者不能折叠。`AssertOwned` 作为 effect fence 仍统一返回 `SESSION_LOCK_LOST`：任何
   无法证明归属的情况都必须让调用方停止副作用。`Release` 返回带类型的结果，锁包不把失败降级成静默
   成功，由调用方决定 warning/residual。
9. `AcquireSet` 按固定顺序获取一组锁（attachments → 按 UUID 升序的 session 锁 → session-name →
   kill-audit → feedback-budget），每把锁都是“先拿闸门再拿锁”，整组持有期间同时持有各资源的闸门。
   `feedback-budget` 排在所有 Session 资源之后，因此它与 Session 事务的固定锁序不可能互相颠倒；
   实际使用中 `feedback submit` 只单独获取这一把锁（`lock.Acquire`），不同批获取 session 锁。
   闸门层面的死锁由同一个固定顺序排除：任何进程都不可能持有后面的闸门再去要前面的。任一失败逆序
   释放已取得的锁（`Release` 同时释放各自的闸门）后返回 busy；回滚释放失败时返回
   `SESSION_LOCK_RELEASE_FAILED` 并带上原始获取错误码。`session-name` 锁只允许与 kill-audit 同批：
   与 session/attachments 锁同批获取必然构成契约 §3.1.2 禁止的嵌套，`CanonicalOrder` 在任何获取之前
   返回 `ErrNameLockNesting`（折算为 `LOCK_ARGUMENT_INVALID`）。
10. artifact 枚举是有界的：每次最多读 `maxArtifactEntries+1`（16+1）条并停止；本次获取自己的 pending
   也计入上限，超过即 `SESSION_LOCK_ARTIFACT_LIMIT`，不做无界扫描。扫描别人的 artifact 时，条目在
   `ReadDir` 与 `lstat` 之间被别人正常清理掉（ENOENT）按“已不存在”跳过，不报
   `SESSION_STATE_IO_FAILED`；跳过不构成竞争证据，canonical 检查与 postcheck 仍然把关。自己的
   pending 不适用该放宽：它消失或回读不符一律是 `SESSION_LOCK_LOST`。
11. quarantine 回读不匹配时先尝试还原 canonical。普通证据不匹配返回 `SESSION_LOCK_LOST` 且
    `reasonCode=OWNER_MISMATCH`；还原失败则保留 quarantine 作为 fence，返回 `SESSION_LOCK_LOST`
    且 `reasonCode=QUARANTINE_RESTORE_FAILED`，details.quarantine 给出保留目录的 basename。`Release`
    用同一区分：`ReleaseReason` 增加 `QUARANTINE_RESTORE_FAILED` 并在 `ReleaseResult.Quarantine`
    返回保留名，调用方不能把“无法还原”折叠成普通 owner 不匹配。

`SESSION_LOCKED` 的 `details` 除 `resourceKind`/`operation`/`reasonCode` 外，在启用等待时总带
`waitedMs`（本次获取从开始排队到失败的毫秒数），供 Agent 判断是“有别的进程正在改同一个 Session”
还是“旧版本进程占着锁不走”。

只读命令（`session status/list/stats`、`traffic search/detail/wait`、`rules list/show` 等）不获取
这些锁，因此不受排队与预算影响：它们最多用 `AssertOwned` 复核、或直接读 state/回执/观察者文件。

稳定错误码：`SESSION_LOCKED`、`SESSION_LOCK_LOST`、`SESSION_PROCESS_IDENTITY_UNAVAILABLE`、
`SESSION_LOCK_ARTIFACT_LIMIT`、`SESSION_LOCK_RELEASE_FAILED`、`SESSION_STATE_IO_FAILED`
（details 里带 `reasonCode`，参数非法为 `LOCK_ARGUMENT_INVALID`）。

## 5. 锁发布与竞争约束

- 锁 artifact 的目录键使用 canonical resource JSON 的 SHA-256，全部位于 `.w2x/locks/`。
- canonical owner 使用“独占 mkdir 后 `O_CREAT|O_EXCL` 发布”，保证 no-replace：目标已存在即失败，不会覆盖别人刚发布的 owner。hard link 在受限文件系统上可能被
  禁止，因此不依赖它；若目录已被回收，写入要么落到已脱离路径的 inode，要么因目标存在/父目录消失而
  失败，随后 effect fence 以 dev/ino 不符返回 `SESSION_LOCK_LOST`。半写 owner 对读者只是 invalid
  owner，按 10 秒宽限处理，与契约一致。
- 发布 owner 后执行 artifact postcheck。发现 live/unknown/宽限内的其他 artifact 时，把自己刚发布的
  canonical 移入 quarantine 并以 busy 失败。为避免同时起步的竞争者反复互相让位造成活锁，
  每资源用一把 `flock` 排队闸门：同一时刻只有一个进程进入 artifact/canonical
  竞争，因此并发变更命令从“同时起步全部 `SESSION_LOCKED`”变成“排队依次完成”，且至少有一个进程
  能在预算内完成。闸门不替代锁——owner 证明、quarantine、stale 回收与 effect fence 语义不变，
  旧版本进程绕过闸门时上述检查仍是最后防线；等待超时仍报 `SESSION_LOCKED`（带 `waitedMs`）。
  释放时 artifact 清理失败不会把“已删除 canonical 锁”误报成释放失败。
- 平台输出含非 ASCII 或超长时返回 `unknown/malformed-platform-data`，按 `unknown` fail closed。
