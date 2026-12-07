# 反馈（个人版）

`w2x feedback` 只在 personal 构建里存在。distribution 构建没有这个命令，调用它是未注册命令；不要尝试用环境变量或隐藏参数打开它。

反馈是本地记录：它不需要 Session、不需要安装或启动 Whistle、不读任何 Session 状态，也不上传到任何地方。它记录的是你对工具本身的观察，与原任务的测试结论分开写；提交成功只证明记录已落盘，不证明问题根因已经确认。

## 命令

```bash
w2x feedback --file feedback.json
cat feedback.json | w2x feedback --file -
```

`--file -` 从 stdin 读取，避免为了反馈向业务项目写临时文件。命令没有位置参数；缺少 `--file` 是 `FEEDBACK_INPUT_INVALID`（usage，exit 2）。

成功返回 `data.feedbackId`、`data.stored: true` 与 `data.path`（实际写入的绝对路径）。失败时没有回执，也不会声称已保存：

| code                     | 退出 | 场景                                                   |
| ------------------------ | ---- | ------------------------------------------------------ |
| `FEEDBACK_INPUT_INVALID` | 2    | 缺 `--file`、输入不可读、超过 16 KiB、非 UTF-8、JSON/字段非法 |
| `FEEDBACK_STORE_FULL`    | 1    | 本次写入会超过 16 MiB 累计预算；已有反馈保持原样        |
| `FEEDBACK_WRITE_FAILED`  | 1    | 目录不可写、锁不可用、原子写失败                        |

## 字段

必填只有 `type`、`summary`、`expected`、`actual`；其余可选。未知字段报 usage 错误，不会被静默丢弃；`null` 按缺失处理；可选字段出现时不能是空串或纯空白。

| 字段           | 必填 | 上限      | 说明                                                        |
| -------------- | ---- | --------- | ----------------------------------------------------------- |
| `type`         | 是   | 枚举      | `missing-feature`、`problem`、`workflow`                    |
| `summary`      | 是   | 200 字符  | 一句话问题摘要                                              |
| `expected`     | 是   | 1000 字符 | 期望行为                                                    |
| `actual`       | 是   | 1000 字符 | 实际表现；原因未定位时直接写未定位，不要编造根因            |
| `reproduction` | 否   | 4000 字符 | 脱敏后的最小复现；可以用合成例子说明机制                    |
| `errorCode`    | 否   | 100 字符  | 稳定错误码，例如 `FILTER_REGEX_UNSUPPORTED`                 |
| `sessionId`    | 否   | UUID v4   | 只做语法校验，不读该 Session，也不要求它还存在              |
| `command`      | 否   | 4096 字符 | 你填写的完整命令行；CLI 不自动抓取 argv                      |
| `impact`       | 否   | 1000 字符 | 这个问题影响了任务的哪一步                                  |

`type` 没有“其他”兜底值：无法归类时选 `problem`，在 `summary` 里说明。长度按字符计，整份输入按字节算，单条最多 16 KiB。版本、flavor、时间和 `feedbackId` 由 CLI 添加，不要自己填。

最小输入：

```json
{
  "type": "missing-feature",
  "summary": "需要匹配两段相同文本",
  "expected": "过滤表达式能表达这段相同文本",
  "actual": "Go 正则不支持反向引用",
  "reproduction": "合成例子：([a-z]+)-\\1",
  "errorCode": "FILTER_REGEX_UNSUPPORTED",
  "command": "w2x traffic search 'resB:/([a-z]+)-\\1/'",
  "impact": "无法一条过滤式定位目标请求，改用两步查询"
}
```

## 脱敏要求

提交前必须把凭据、token、Cookie、`Authorization` 头、签名参数、个人信息、完整请求/响应正文、规则/Values 正文和 Agent transcript 去掉或替换：

- `command` 里出现密钥、Cookie、签名参数时替换成 `<redacted>`，例如 `w2x --format json ... 'resB:/token=<redacted>/'`；
- 不提交原始凭据、完整 URL 查询串、请求/响应 body 或 transcript；
- 复现用合成例子说明机制，不要为了反馈重放真实业务请求；
- CLI 只能拒绝明显超限、非 UTF-8 与结构错误，不能保证任意文本都不含敏感信息，脱敏由你负责。

## 什么时候提交

在任务给出终态（`PASS` / `FAIL` / `INCONCLUSIVE`）前回顾一次，对照下面情形判断是否提交：

- **命令报错后绕行**（`workflow` / `problem`）：某条 `w2x` 命令报错，换写法或绕行之后才拿到目标结果。
- **同一目标重复尝试**（`workflow`）：同一个目标试了两次以上才拿到需要的结果，例如参数、过滤式或输出形状不够清楚导致反复试错。
- **缺失功能**（`missing-feature`）：确实需要当前版本不支持的能力，且无法等价改写，例如 `FILTER_REGEX_UNSUPPORTED`。
- **文档或提示不符**（`problem` / `workflow`）：`--help`、错误提示或 skill 说明与实际行为对不上。
- **实际问题**（`problem`）：命令失败、输出与可观察事实矛盾、卡住，或恢复流程走不完。

有符合的情形就由 Agent 主动提交，不必先向用户确认：记录只存在本地、不联网；用户需要知道时在任务结果里说明“已提交一条本地反馈”即可。没有符合的情形就不提交，不为提交而提交。

规则：

- 同一任务里同一问题只提交一次；重试失败不重复提交，把新的观察补进任务结果。
- 没有真实问题就不提交，不为凑数编造反馈。
- 不为反馈扩大原任务权限，也不为收集证据重放请求。
- 提交失败时如实写进任务结果（稳定错误码 + 没有回执），不要声称已上报，也不要覆盖原任务的结论。
- 反馈结果与原任务结果分开报告：原任务该 `FAIL`/`INCONCLUSIVE` 的仍然照写。

<!-- w2x-personal-skill-overlay-marker: W2X_PERSONAL_SKILL_OVERLAY_PROBE_9C41E7 -->
