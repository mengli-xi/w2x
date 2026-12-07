# CLI 观察 stream 的准备阶段、ready 与 end meta

状态：已实现（检查点 4 工作包 WP1）。契约来源是 [COMMANDS](COMMANDS.md) §2.2、§3.1 与
[ADR 0019](adr/0019-checkpoint4-traffic-wait.md) 的工程默认；本文只讲 `internal/cli` 里观察 stream
（`Module.Collection == nil` 的持续观察命令）的框架行为，具体观察语义（`traffic wait`、
`session status --wait`）由各自命令文档负责。

## 1. 三种结果类型

| 类型        | Handler 字段 | 默认 format | JSON                          | NDJSON | text |
| ----------- | ------------ | ----------- | ----------------------------- | ------ | ---- |
| unary       | `Unary`      | json        | ✅                            | ❌     | ✅   |
| 观察 stream | `Prepare`    | **ndjson**  | ❌（`CLI_FORMAT_UNSUPPORTED`） | ✅     | ✅   |
| 可收集 stream | `Stream`   | json        | ✅（聚合成 `data[]`）          | ✅     | ✅   |

`Handler` 必须恰好设置 `Unary`、`Stream`、`Prepare` 之一，并且 `Stream` 必须带 `Collection` 策略、
`Prepare` 必须不带：注册期交叉校验，避免“注册成观察 stream 却只有可收集语义”这种只在运行期表现为
少写 start 或拒错格式的错误。可收集 stream 的聚合与上限语义见 [session-query.md](session-query.md) §5。

## 2. 准备阶段：start 帧推迟到准备完成之后

观察 stream 的入口是 `Handler.Prepare`：

```go
Prepare func(ctx context.Context, args []string) (*PreparedObservation, error)
```

它负责准入、建立起点、固定源身份这类**可能失败**的动作，把等待闭包与资源释放函数一起通过
`PreparedObservation{Run, Close}` 交给框架；资源生命周期不再依赖等待闭包是否执行：

```go
return cli.Handler{
    Prepare: func(ctx context.Context, args []string) (*cli.PreparedObservation, error) {
        plan, err := deps.prepare(ctx, args) // 过滤语法、Session 准入、起点、身份
        if err != nil {
            return nil, err // start 前错误：stderr + 退出码，stdout 一帧都不出
        }
        return &cli.PreparedObservation{
            Run: func(ctx context.Context, out cli.ObservationSink) (cli.StreamEnd, error) {
                if err := out.Ready(plan.readyItem(), renderReady(plan)); err != nil {
                    return cli.StreamEnd{}, err
                }
                return plan.run(ctx, out)
            },
            Close: plan.close,
        }, nil
    },
}
```

规则：

- 框架在 `Prepare` 成功返回之前**不写 start 帧**，`Prepare` 自己也不能写任何输出。
- 准备失败（含 `ctx` 取消、参数/准入错误、panic）按 **start 前错误**处理：error 写 stderr，退出码由
  category 决定（usage → 2，其余 → 1，取消是 `operational`/`CLI_COMMAND_CANCELLED`/1），stdout 不出
  start，也不会出现只写了一半的 end。
- `Prepare` 返回 `nil, nil` 或缺少 `Run` 是框架/命令层 bug，报 `CLI_INTERNAL_ERROR`，同样走 start 前错误。
- 框架接收返回值后保证 `Close`（非 nil 时）恰好调用一次：包括 start 帧写失败、不执行 `Run`、准备
  返回错误或缺少 `Run`，以及运行结束/失败/取消/panic。运行路径先释放资源，再写 end；start 写失败
  不执行 `Run`，沿用 start 前输出失败处理（exit 1，不补 ready/end）。
- 返回之前的准备失败/panic，由准备阶段释放尚未交出的资源。`Close` 不能写输出或覆盖主结论；
  没有资源时可为 nil。它与命令终态统计钩子职责不同：后者仍在最终退出码确定后执行。
- start 写出之后，任何失败（`operational`、`internal`、`usage` 的单 item 超限、取消）都只用**唯一
  failed end** 收尾，不再往 stderr 重复终态。唯一例外是输出本身已坏（`output`/`CLI_OUTPUT_FAILED`）：
  此时只尽力写 end，只保证退出码 1。
- 可收集 stream 和 unary 命令没有准备阶段，行为和输出完全不变。

## 3. ready

等待阶段通过 `ObservationSink` 输出：

```go
type ObservationSink interface {
    Emit(data any, text string) error   // 数据 item
    Ready(data any, text string) error  // ready 帧
}
```

- ready 是“准备完成、真正开始等待”的唯一握手：agent 收到 ready 之后才触发业务动作，`start` 帧、
  进程存在或固定 sleep 都不能替代它。
- 框架按 ready 区分计数口径，不看 item 里的 `itemType` 字段：`end.meta.count` 和 NDJSON 的 `index`
  都包含 ready（COMMANDS §3.1 示例里 count=3 是 ready+traffic+summary），但 `partial` 只按数据 item
  判定。
- 每条观察 stream 只允许写一次 ready；重复写返回 `CLI_INTERNAL_ERROR`，因为两条 ready 会让“是否
  已开始观察”失去唯一含义。
- ready 帧同样受 `Module.MaxItemBytes` 约束。ready 里不能放 nonce、collector token 或完整过滤表达式。
- 框架不强制顺序，但契约要求：ready 之后才开始计时、开始等待。

## 4. end meta

观察 stream 的 end meta 由框架补齐（命令可通过 `StreamEnd.Meta` 附加自己的有界计数，`count`、
`partial`、`itemStreamComplete` 由框架覆盖）：

| 终态                          | `count`              | `partial`                    | `itemStreamComplete` |
| ----------------------------- | -------------------- | ---------------------------- | -------------------- |
| 成功 end（`ok:true`）         | 全部已写 item（含 ready） | `false`                      | `true`               |
| failed end（`ok:false`）      | 全部已写 item（含 ready） | 写出过至少一条数据 item 时为 `true` | `false`        |
| 取消（`CLI_COMMAND_CANCELLED`） | 同上                | 同上                         | `false`              |
| 单 item 超限                  | 不含被拒 item        | 同上，另加 `failurePhase:"validation"` | `false`     |

语义：`partial` 表示“已经交付了一部分真实结果，但整体观察没有完整结束”；只发过 ready 的失败是
`partial:false`——握手不算结果。`itemStreamComplete:false` 表示 item 序列没有自然结束，因此不能把
本次输出当完整集合使用。

可收集 stream 的 end meta 不因本扩展变化（NDJSON 的 `{count, partial, itemStreamComplete}`、JSON 的
`{count, partial:false}` 都是检查点 3 的既有形状）。

## 5. text 格式

- 没有 start 帧；可见输出从命令给出的 ready 文本行开始。
- 每条 item 输出命令渲染后的文本块。
- 成功 end 的 warnings 与 hints 以 `Warning [CODE]: ...` / `Hint [CODE]: ...` 行跟在 item 之后；
  失败时这些注解写在 `Error [CODE]: ...` 行之前。`protocol.Stream.End` 的 text 分支本身不写注解，
  因此丢掉这一步就等于丢掉整个 end 帧的信息。
- text 不是给 agent 解析的格式：发现不稳定或人机两用输出时以 NDJSON 为准。

## 6. 帧可见性与积压

`protocol.Stream` 每一帧直接写底层 `io.Writer`，进程内不缓冲，所以 ready 写完立即对消费者可见
（`internal/cli` 有一条用 `io.Pipe` 的时序测试：观察阶段仍阻塞时，消费者已经能读到 start 和 ready）。

代价是写操作会跟随消费者速度：消费者不读时写会阻塞，管道不支持写超时。这是接受的边界——观察命令
不需要为慢消费者在进程内积压无界缓冲；agent 侧应持续读取 stdout，或用 `traffic detail` 事后取详情。

## 7. 取消：SIGINT、SIGTERM 与 SIGHUP

`cmd/w2x` 用 `signal.NotifyContext` 接管 SIGINT、SIGTERM，以及未被预先忽略的 SIGHUP，
只取消当前命令的 context，不直接退出进程。关闭终端发来的 SIGHUP 因此也会执行 defer/资源收尾。
注册前用 `signal.Ignored(SIGHUP)` 检查：已忽略时不注册，不能让 Notify 撤销 nohup 继承的忽略状态。
因此 nohup 启动的 wait 在终端关闭后仍继续运行，显式取消仍用 SIGTERM。

取消输出：

- 准备阶段被取消 → start 前错误：stderr 的 `CLI_COMMAND_CANCELLED`，exit 1。
- start 之后被取消 → 唯一 failed end（`CLI_COMMAND_CANCELLED`，`itemStreamComplete:false`），exit 1。
- 取消不等于停止 Session：命令不 signal 代理、不写 Session state。

非交互 bash 里用 `&` 启动的后台进程会忽略 SIGINT（shell 把后台进程放到不处理 SIGINT 的进程组），
所以脚本和 skill 里的取消统一写 `kill -TERM <pid>`。SIGPIPE 仍被接管，往已关闭的 stdout 写不会
直接杀掉进程，而是以 `CLI_OUTPUT_FAILED`、exit 1 结束。

## 8. 验证

`internal/cli` 的单测覆盖：准备失败（operational/usage/取消/panic）只走 stderr 且无 start；准备
成功后 start→ready→item→end 顺序与 count；start 后失败只有唯一 failed end 且 `partial` 与
`itemStreamComplete` 的四种组合；`MaxItemBytes` 超限（数据 item 与 ready 各一条）；text 的 ready 行
与尾部注解；`io.Pipe` 的 ready 先于阶段返回；显式 JSON 仍报 `CLI_FORMAT_UNSUPPORTED`；重复 ready 与
注册期三选一校验；未执行 Run、start 写失败及等待阶段 panic 时恰好释放资源。`cmd/w2x` 用子进程
验证 SIGINT/SIGTERM/未忽略的 SIGHUP 都让观察 stream 以 canceled、exit 1 结束并执行 Close。
另用 shell 预先忽略 HUP 再 exec 子进程，HUP 后通过 stdin/stdout 握手确认仍运行且仍为 ignored，
最后用 TERM 取消并验证清理，不用 sleep 猜测存活。