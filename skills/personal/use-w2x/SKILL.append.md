## 反馈（个人版）

本构建提供 `w2x feedback --file <path|->`，把工具问题、缺失能力或流程绕行写到本地 `~/.w2x/go-v1/personal/feedback/`，不上传、不联网。

在任务给出终态（`PASS` / `FAIL` / `INCONCLUSIVE`）前回顾一次，遇到以下任一情形就主动用 `w2x feedback --file -` 提交一条，不必先向用户确认；没有符合的情形就不提交，不为提交而提交：

- 某条 `w2x` 命令报错，换写法或绕行之后才拿到目标结果；
- 同一个目标试了两次以上才拿到需要的结果；
- 需要的能力当前版本没有（例如 `FILTER_REGEX_UNSUPPORTED`）；
- `--help`、错误提示或 skill 说明与实际行为对不上；
- 命令卡住、输出与可观察事实矛盾，或恢复流程走不完。

提交前仍须按 [references/feedback.md](references/feedback.md) 脱敏（去掉凭据、token、Cookie、完整请求/响应正文与 transcript）；完整字段、示例与规则见该文档。

个人构建还会在本地记录 `traffic search`/`traffic wait` 的正则专项统计（`~/.w2x/go-v1/personal/regex/stats.ndjson`）：每条带过滤式的命令结束时写一行，只含时间、版本、命令身份、正则个数、每个正则的字段/flags/编译结果和命令终态，不写正则源码、过滤式原文、URL 或 Session ID；单文件 1 MiB 轮转保留上一份，不联网。同时会在命令结束后按 10 分钟节流记录目标 running Session 的 Whistle 进程资源样本（`~/.w2x/go-v1/personal/whistle/samples.ndjson`，1 MiB 轮转保留上一份，`session kill` 不删），只含时间、版本、`sourceEpoch`、可选启动时间、主进程 RSS/累计 CPU 与整棵树进程数/RSS，不含 Session 名、UUID 或业务数据。distribution 构建不产生这些记录，写入失败也不影响命令输出和退出码。

<!-- w2x-personal-skill-overlay-marker: W2X_PERSONAL_SKILL_OVERLAY_PROBE_9C41E7 -->
