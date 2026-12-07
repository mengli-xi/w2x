# ADR 0017：检查点 2（Rules、Values、Record/Round）的实现决定

状态：已采纳（2026-11-05）

检查点 2 实现 Rules、Values、Record 与 Round。动工前核对 DESIGN 与早期原型的规格、源码，发现以下几处需要定下来。与 DESIGN/COMMANDS 冲突时以本 ADR 为准。

## 用户决定

| 编号 | 决定 |
| ---- | ---- |
| R21 | **局部规则优先**。Record 的 managed list 始终排在 Session 列表之前，读回时校验列表顺序，不只比对正文和 selected 位。Whistle 打开 `backRulesFirst`（会反转列表优先级）时视为 capability drift，直接报错，不去适配反转后的顺序。早期原型的 Session 优先顺序与 DESIGN「局部高于 Session 基线」不符，按 DESIGN 实现局部优先。 |
| R22 | **公开形状就地修订 dataVersion 2**。`session status/list` 的 `activeRound`/`recording` 从 null 变为对象，`session kill` 结果加 `abortedRounds` 与配置资源类别，都在 v2 内修订，不升版本；产品尚未对外发布。 |
| R23 | **`record stop` 要求 Session running 且健康**；Whistle 不可达时返回错误并提示改用 `record abort`。`record abort` 是唯一的离线收敛入口：进程被证明已消失（missing/reused，unknown 不算）时，把 Round 记为 aborted，并标记 `recordCleanupPending`，由下次 `session start` 清理 Record 列表。正常结束与被迫结束在 Round 账本里可区分。 |
| R24 | **Round 进行中拒绝 `rules rebuild`**（返回 `SESSION_BUSY`）。Round 期间 Session 列表出现 drift 时，先 `record abort` 再 rebuild。Round 期间 Session Rules/Values 的修改照旧拒绝（`SESSION_RULES_LOCKED`），Record 局部 Rules/Values 可以修改并立即生效。 |

## 工程默认（已向用户说明）

- **Round v2 字段**：status 取 `registering | active | completing | aborting | stopped | aborted`；`termination.cause` 取 `stop | user-abort | session-kill`；新增 `cleanup: { recordRules: "verified" | "deferred-to-next-start" | "discarded-with-session" }`：stop 与在线 abort 读回确认列表已撤销时写 `verified`；离线 abort 写 `deferred-to-next-start`，由下次 `session start` 清理；`session kill` 写 `discarded-with-session`，表示列表随 Session 的 Whistle 实例与 storage 一并删除，没有单独读回。删除 `startCursor`、`stopCursor`、`storeRevision`、`saturated`、`completeness`，没有 `finalizing` 阶段。
- **检查点 1 建的旧 Session 没有 Rule HEAD**：缺 HEAD 时按 `desired = materialized = {0, 0}` 处理；`session start` 时校验 Session 列表正文恰好等于 HTTPS intercept 基线；第一次修改配置时再写 HEAD。

## 检查点 1 代码中需要随检查点 2 修正的问题

- 握手每次都用 `EnsureManagedList` 把 Session 列表写回只含 HTTPS 基线的内容，`session start` 会清掉已物化的 Session 规则。基线写入要移到物化器：new 时 bootstrap，start 时按 desired/materialized 收敛。
- `session kill` 的状态目录校验遇到 `session.json` 以外的文件就拒绝删除，有了 rules/records 后 kill 无法完成。需要加配置删除批次。
- 控制 API 响应上限 1 MiB，不够读回两份 managed list（合计可达约 6 MiB），list 读回需要单独的上限。

## 工作包与依赖

```
WP1 领域模型与渲染 ─┐
                    ├─> WP3 存储、物化器与生命周期接线 ─> WP4 rules/values/record 定义命令 ─┐
WP2 managed list 适配器 ┘                                └─> WP5 activeRound 与 stop/kill/status ┴─> WP6 Round 生命周期与验收
```

WP1 与 WP2 并行，WP4 与 WP5 并行。
