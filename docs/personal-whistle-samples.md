# personal Whistle 资源采样

- 实现：`internal/personal/whistlesample`（带 `//go:build personal`，只被 `cmd/w2x/spec_personal.go`
  import）；接入点在 `internal/diagnostics`（`Deps.AfterAppend` / `DefaultWithAfterAppend`）与
  `cmd/w2x/spec.go`（`flavorDiagnostics()`）
- 只有 personal 产物产生这份文件。distribution 不链接本包，也不创建 `personal/whistle/`。

目标是留存 Whistle 进程在长期运行里的内存、CPU 与进程数变化，补足 `session stats` 只有临时快照的空白。

## 1. 触发时机与节流

一条命令执行完并写完诊断事件后，若复用同一次只读目标解析（位置 selector → `W2X_SESSION` → workspace
attachment，不取锁、不修复）读到的 Session 处于 `running`，且当前运行代次（`sourceEpoch` /
`currentRun.incarnationId`）满足下面任一条件，就采一次：

- 从未采过该 `sourceEpoch`；
- 距该 `sourceEpoch` 上一次采样已满 **10 分钟**。

节流判断不整份读取文件：每次先读活动文件（`samples.ndjson`）末尾最多 **32 KiB**（约覆盖最近 120
条样本），从末尾倒扫完整 JSON 行、跳过损坏或截断的行；若活动文件尾部未命中该 `sourceEpoch`，再以同样
的 32 KiB 上限倒扫上一份轮转文件（`samples.ndjson.1`），避免其他 Session 触发轮转后把同一运行代次误判
为从未采过。任一路径出现符号链接或非普通文件时立即放弃。活动文件末尾若因上次崩溃缺换行，追加前会先补
一个换行，保证新样本落在独立行上。

- 采样发生在命令输出写完、退出码确定与 `diagnostics/events.ndjson` 写入之后，不改变命令输出、退出码与
  `durationMs`。
- `session new`、`session list` 与跳过 Session 诊断的命令（如 `profile` 编辑、`rules/values --profile`）
  不触发采样；非 `running` 的 Session 不调用 `ps`。
- 并发的两条命令偶尔各自采一次可以接受，不加跨进程锁。

## 2. 存储与轮转

```text
<HOME>/.w2x/go-v1/personal/
└── whistle/
    ├── samples.ndjson     # 活动文件，单文件上限 1 MiB
    └── samples.ndjson.1   # 轮转后的上一份
```

- 路径由 `storage.Paths.PersonalWhistleDir()` 提供，目录 `0700`、文件 `0600`。
- 写入前校验路径链与普通文件身份，拒绝符号链接和非普通文件。
- 单文件加上本行超过 **1 MiB** 时轮转到 `samples.ndjson.1`（覆盖上一份），总占用上限约 2 MiB；已超限的
  异常大文件直接删除而不挤掉正常上一份。
- 每次追加用一次 `O_APPEND` `write` 写完一整行，不 `fsync`。
- `session kill` 与 `session stop` 均不删除这份文件（它位于 `personal/` 目录，不在 Session 目录内），需要
  清理时由用户手动删除 `~/.w2x/go-v1/personal/whistle/`。

## 3. 样本格式

每行一个 JSON 对象（NDJSON），字段集合封闭（`schemaVersion: 1`）：

```json
{"schemaVersion":1,"timestamp":"2026-12-01T10:00:00.000Z","w2xVersion":"0.5.0","sourceEpoch":"57820272-96f5-4101-bc6d-6637257483fb","startedAt":"2026-12-01T09:00:00.000Z","rssBytes":104857600,"cpuTimeMs":4520,"processCount":3,"treeRssBytes":141557760}
```

| 字段 | 类型 | 说明 |
| --- | --- | --- |
| `schemaVersion` | number | 恒为 `1` |
| `timestamp` | string | 采样完成时刻（UTC 毫秒、`Z` 结尾） |
| `w2xVersion` | string | 构建注入的版本号，不含 ` (personal)` 后缀 |
| `sourceEpoch` | string | 运行代次（`currentRun.incarnationId`），用于把同一次运行的样本串起来 |
| `startedAt` | string（可选） | 来自 state 的 `currentRun.startedAt`；缺失或格式无效时省略，不猜 |
| `rssBytes` | number | Whistle 主进程常驻内存（字节，`ps` 的 `rss × 1024`） |
| `cpuTimeMs` | number | Whistle 主进程累计 CPU 时间（毫秒，`ps` 的 `time` 列） |
| `processCount` | number | 主进程加上全部子孙进程的数量 |
| `treeRssBytes` | number | 主进程与全部子孙进程的 RSS 字节之和 |

采集复用现有的 `internal/whistle/proc.PSSampler`（`/bin/ps -axo pid=,ppid=,rss=,time=`），单次超时上限
为 **1 s**（短于 `session stats` 的 2 s），超时即放弃本次。

## 4. 绝不写入的内容与已知限制

- **不写业务信息与 Session 身份**：不写 Session 名、Session UUID、端口、URL、规则、流量、argv 或错误正文，
  仅靠 `sourceEpoch` 与诊断日志关联。
- **主进程不在进程表时不写样本**：该情形属于 `session stats` 的 `SESSION_WHISTLE_PID_NOT_FOUND` 警告范围，
  不写全 0 假样本。
- **不记 Whistle 磁盘读写**：darwin 读取其他进程的磁盘 IO 需要 `libproc`（cgo），本仓库不开 cgo。
- **失败一律吞掉**：受限环境 `/bin/ps` 不可执行、超时、目录不可写或路径不安全时静默放弃，不影响任何命令。
- 本采样同样不做进程所有权证明：只按 state 记录的主进程 PID 从 `ps` 快照汇总。
