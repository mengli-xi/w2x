# personal feedback

`w2x feedback` 只在 personal 产物里注册；distribution 产物里它不存在，实际调用是未注册命令
（usage、exit 2、stdout 为空、不写任何文件），不是隐藏 help。实现见 `internal/feedback`（schema、
校验、存储、预算）与 `internal/commands/feedback`（flag 适配与回执）。

feedback 独立于 Session 与 Whistle：不需要先创建 Session、不需要安装或启动 Whistle，也不读任何
Session 状态。它只保存 Agent 主动提交的一条本地记录，不联网、不上传。

## 1. 命令

```bash
w2x feedback --file feedback.json
cat feedback.json | w2x feedback --file -
```

`--file -` 从 stdin 读取，避免为了反馈向业务项目写临时文件。命令没有位置参数；缺少 `--file` 是
`FEEDBACK_INPUT_INVALID`（usage，exit 2），不会被当成空输入。

成功时 stdout 是正常 unary envelope：

```json
{
  "protocolVersion": 1,
  "ok": true,
  "command": { "id": "feedback.submit", "dataVersion": 1 },
  "data": {
    "feedbackId": "00000000-0000-4000-8000-000000000001",
    "stored": true,
    "path": "/Users/me/.w2x/go-v1/personal/feedback/00000000-0000-4000-8000-000000000001.json"
  }
}
```

`dataVersion: 1`，unary。`path` 是实际写入的绝对路径；`stored: true` 只证明记录已在本地落盘，
不证明问题根因已经确认。text 格式只输出 `stored feedback <id>` 与 `path: <path>`，不重复反馈正文。

失败时没有 `data`、没有回执，也不会声称已保存。需要换行表示多行命令时，`command` 字段仍然只是
一个 JSON 字符串；CLI 不抓 argv、不解析 shell。

## 2. 输入

单个输入最多 **16 KiB**（16384 字节），读取时最多读 16385 字节用于区分“恰好上限”和“超限”。
必须是严格 UTF-8、严格 JSON：

- 顶层必须是对象；
- 未知字段拒绝，不静默丢弃；
- 重复 key 拒绝（不采用“后者覆盖前者”）；
- 尾随内容、空文档、非 UTF-8 拒绝；
- 字段类型不符拒绝（字符串字段必须是 JSON 字符串）；`null` 按缺失处理；
- 必填字段缺失、空串或纯空白拒绝；
- 可选字段可以省略；一旦出现就不能是空串或纯空白。

长度按 Unicode code point 计，不按字节计；16 KiB 的总输入上限仍按字节。

| 字段           | 必填 | 上限      | 说明                                                         |
| -------------- | ---- | --------- | ------------------------------------------------------------ |
| `type`         | 是   | 枚举      | `missing-feature`、`problem`、`workflow`                     |
| `summary`      | 是   | 200 字符  | 一句话问题摘要                                               |
| `expected`     | 是   | 1000 字符 | 期望行为                                                     |
| `actual`       | 是   | 1000 字符 | 实际表现；原因未定位时明确写“未定位”，不要编造根因           |
| `reproduction` | 否   | 4000 字符 | 脱敏后的最小复现或稳定错误码；可用合成例子                 |
| `errorCode`    | 否   | 100 字符  | CLI/Whistle 的稳定错误码；不要求是封闭枚举                   |
| `sessionId`    | 否   | UUID v4   | 只做语法校验（小写 UUID v4），不读 Session，不要求仍然存在   |
| `command`      | 否   | 4096 字符 | Agent 自己填写并脱敏的完整命令行；CLI 不自动抓取 argv        |
| `impact`       | 否   | 1000 字符 | 这个问题影响了任务的哪一步                                   |

`type` 之外没有“其他/其它”兜底值；无法归类时选 `problem` 并在 `summary` 里说明。同一任务同一问题
不要每次重试都重复提交；没有问题时不强制生成空反馈。

## 3. 脱敏要求

feedback 只接受最小化、脱敏后的事实。提交前必须把凭据、token、Cookie、`Authorization` 头、签名
参数、个人信息、完整请求/响应正文、规则/Values 正文与 Agent transcript 去掉或替换：

- `command` 里出现密钥、Cookie、签名参数时替换成 `<redacted>`；
- 不要提交原始凭据、完整 URL 查询串、请求/响应 body 或 transcript；
- 复现用合成例子说明机制，不要为了反馈重放真实业务请求；
- 自动检查只能拒绝明显超限/非 UTF-8/结构错误，不能宣传为“保证任意文本无敏感内容”。

## 4. 存储

```text
<HOME>/.w2x/go-v1/personal/feedback/<feedbackId>.json
```

- 每条反馈一个文件，文件名是 **UUID v4**；目录 `0700`，文件 `0600`。
- 写入是“同目录临时文件 + rename”的原子写；rename 之前失败时目标文件不存在，不存在“写了一半”的
  回执。rename 成功但目录 fsync 失败时不会返回回执（`FEEDBACK_WRITE_FAILED`，原因
  `DIRECTORY_SYNC_FAILED`），Agent 可以自行决定是否重试。
- 记录由 CLI 补齐 `schemaVersion`（当前为 1）、`feedbackId`、`version`（CLI 版本）、`flavor`
  （`personal`）与 `createdAt`（UTC、毫秒、`Z` 结尾）；Agent 不需要也不允许自己填写这些字段
  （未知字段会按输入错误拒绝）。
- 已存在文件不会被覆盖：feedbackId 每次随机生成；写入使用原子替换原语，但目标路径是新 ID，正常
  情况下不存在同名文件。
- 目录里已有的反馈不会被修改、轮转或删除。预算只按普通文件的字节数累计，不解析正文。
- `session kill` 不删除反馈目录。反馈独立于 Session，清理某个 Session 不影响已提交的本地记录。

### 4.1 预算与锁

- 累计预算 **16 MiB**。即使预算已满，也不会删除或轮转已有反馈。
- 预算检查与写入在 `locks/feedback-budget.lock`（锁资源 kind `feedback-budget`，owner operation
  `feedback.submit`）下完成：先读当前占用，再判定，最后写入。累计字节数是全局事实，只有同一把锁
  下串行化，两个并发提交才不会一起越过上限。
- 排队与有界等待使用 `internal/storage/lock` 的通用实现，不再有 feedback 专用闸门：预算锁资源的
  跨进程闸门是 `locks/.gates/<sha256(canonical resource)>.gate`（普通文件，0600，`flock` 独占），
  文件名的动态段是 canonical resource 的 SHA-256，与 Session 锁共用同一套机制。原因：
  `lock.Acquire` 的 pending artifact precheck/postcheck 要求竞争者在检查窗口内看不到其他 live
  pending；多个进程同时提交时会各自发布 pending，即使短暂拿到 canonical 也会在 postcheck 看到
  别人的 pending 而主动撤回。闸门把“进入 artifact/canonical 竞争”串行化，同一时刻只有一个进程
  发布 pending；闸门一直持有到锁释放，进程退出时由内核释放，不留下 stale 目录。
- 闸门不是预算锁，预算的互斥权威仍是 `feedback-budget` 锁；即使有旧版本进程绕过闸门，锁本身
  仍然阻止它同时写预算。
- 等闸门与等预算锁共享通用预算（`lock.DefaultWaitBudget`，10 秒），由 `Submit` 的 ctx 取消：
  正常路径通常小于 1 秒，只有旧版本进程占用锁时才会接近上限。超过上限报
  `FEEDBACK_WRITE_FAILED`（`reason=LOCK_BUSY`，带 `lockReason=QUEUE_GATE_BUSY` 或底层 busy 原因，
  以及 `waitedMs`），不会无限等待。这里不再保留原来 feedback 专属的 30 秒预算：闸门消除了
  同相位碰撞，正常竞争只差一次“读占用 + 判定 + 原子写”，两套预算只会让 Agent 多记一个数字；
  预算锁另有 25 ms → 250 ms 退避重试，用于兜住旧版本进程与非 flock 平台。
- 5 个并发提交应得到 5 个不同 ID 与 5 个文件。反馈写成功但锁释放未被确认时，回执仍是成功，并附
  `FEEDBACK_LOCK_RELEASE_FAILED` warning：文件已经落盘，残留锁会在下一次提交时按进程身份回收。
  把这种情况改报写入失败会导致重复提交。

## 5. 错误码

所有 feedback 错误码都定义在 `internal/feedback`，不进入共享 `protocol` 包。

| code                      | category    | exit | 场景                                                           |
| ------------------------- | ----------- | ---- | -------------------------------------------------------------- |
| `FEEDBACK_INPUT_INVALID`  | usage       | 2    | 缺 `--file`、文件/stdin 不可读、超过 16 KiB、非 UTF-8、JSON/字段非法 |
| `FEEDBACK_STORE_FULL`     | operational | 1    | 本次写入会使累计字节超过 16 MiB；已有反馈保持原样               |
| `FEEDBACK_WRITE_FAILED`   | operational | 1    | 目录无法创建/不可写、锁不可用或丢失、原子写失败                 |

`FEEDBACK_INPUT_INVALID` 的 `details` 只有 `field`、`reason` 与必要的上限，不回显字段取值、文件
路径或文件内容。稳定原因：

| reason           | 含义                                                           |
| ---------------- | -------------------------------------------------------------- |
| `missing`        | 必填字段缺失（含 `--file` 未提供）                             |
| `empty`          | 字段出现但为空串/纯空白                                        |
| `type`           | JSON 类型不符（字符串字段收到数字/布尔/对象/数组）             |
| `unknown`        | 出现 schema 之外的字段                                         |
| `duplicate`      | 同一对象里重复 key                                             |
| `too-long`       | 超过该字段的字符上限；details 带 `limitCharacters`              |
| `too-large`      | 输入超过 16 KiB；details 带 `limitBytes`                        |
| `invalid-utf8`   | 输入不是严格 UTF-8                                             |
| `malformed-json` | JSON 语法错误、空文档、顶层不是对象或带尾随内容                |
| `unsupported`    | `type` 不在枚举内                                              |
| `invalid-uuid`   | `sessionId` 不是小写 UUID v4                                   |
| `unreadable`     | `--file` 指向的文件或 stdin 读失败                             |

排队等待超时统一出现在 `FEEDBACK_WRITE_FAILED` 的 `reason` 里，固定为 `LOCK_BUSY`；具体是闸门还是
锁本身 busy 由 `lockReason`（`QUEUE_GATE_BUSY` 或 canonical 侧的 busy 原因）给出，`waitedMs` 是实际
等待毫秒。

`missing`/`unreadable` 出现在 `--file` 本身时，`field` 固定为 `file`。

`FEEDBACK_STORE_FULL` 的 details 带 `usedBytes` 与 `limitBytes`。`FEEDBACK_WRITE_FAILED` 的
details 带 `reason`（`storage.ReasonOf` 的稳定原因，例如 `EACCES`、`ENOTDIR`，或
`LOCK_UNAVAILABLE`/`LOCK_BUSY`/`LOCK_LOST`/`ID_UNAVAILABLE`/`ENCODE_FAILED`）；锁相关失败还会带
`lockCode`，busy 类失败再带 `lockReason` 与 `waitedMs`。释放失败附带的 `lockReleaseReason`、
`lockQuarantine` 同样是诊断字段，不含路径或正文。

## 6. 不做的事

- 不提供列表、导出、清空、删除、远端上传或接收端确认。
- 不读取、修改或删除任何已有反馈内容；预算满时明确报错。
- 不自动抓取 argv、请求/响应、规则/Values 正文、流量或 transcript。
- 不依赖 Session、Whistle 或设备；`sessionId` 只是报告上下文。
- 不在 distribution 产物中注册、链接或暴露个人参考文档。

## 7. 验证

单元测试覆盖：每个字段的必填/可选/超长/类型错误、未知字段、重复 key、非 UTF-8、超过 16 KiB、
stdin/文件输入、`sessionId` 不需要存在、预算满且已有文件不变、写失败无回执、通用排队闸门与
`waitedMs` 超时细节、5 个并发提交得到 5 个文件、生产装配；`internal/feedback` 另有 5 个独立子进程同时提交的回归测试（fake 身份版在沙箱也
跑，real 身份版在缺少平台进程数据时 skip，由宿主机验证）；`cmd/w2x` 另有 distribution 负向测试
（命令树无 feedback、实际调用 usage/exit 2、stdout 为空、不创建 personal 目录）。
