# ADR 0002：保留 Whistle 作为实际代理引擎

- 状态：已接受
- 日期：2026-11-03

## 决定

用 Go 重写 w2x 的 CLI、会话管理、Collector 和查询。实际网络代理、HTTPS 解密和 Whistle 规则执行仍交给 Whistle，不在本轮重写代理引擎。

用户在“保留 Whistle”和“一并替换 Whistle”之间明确选择前者。

## 取舍

讨论时说明：保留 Whistle 可以控制重写范围，沿用现有代理和规则能力，但仍需要 Node.js 运行 Whistle。用户接受这一边界。没有选择全链路 Go、去除全部 Node.js 依赖的方案，因为那会额外涉及 HTTPS、证书、协议和规则引擎重建；用户未补充其他选择原因。

## 后果与未定事项

- “使用 Go 实现 w2x”不等于“整个代理栈不依赖 Node.js”。
- 不要求在 Go 中重新实现 Whistle DSL。
- CLI/JSON 兼容、旧 Session 迁移、进程模型和故障恢复仍单独讨论，不能由本决定推导。
