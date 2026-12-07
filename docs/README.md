# 维护文档索引

使用者先看[根 README](../README.md) 的安装与快速上手；开发者常用命令见 [AGENTS.md](../AGENTS.md#常用命令)。
按任务选择相关文档。产品边界看总设计，公开行为看命令契约，状态、恢复和上游接口看专题文档；冲突时以最新已确认的 ADR 与用户决定为准。

## 总体与验收

- [DESIGN.md](DESIGN.md)：架构、数据源、资源所有权、观察与配置边界。
- [COMMANDS.md](COMMANDS.md)：命令面、参数、输出协议、数据版本与稳定错误。
- [acceptance.md](acceptance.md)：验收脚本、测试覆盖、隔离要求、验证门槛与宿主机补验入口。

## Session 与本地状态

- [state-foundation.md](state-foundation.md)：安全文件读写、严格解码、进程身份与目录锁。
- [session-state.md](session-state.md)：持久状态 schema、lifecycle、CAS 仓库、名称索引与目标解析。
- [session-new.md](session-new.md)：创建预检、candidate checkpoint、端口、回滚与创建收尾。
- [session-stop-start.md](session-stop-start.md)：停止证明、启动恢复、所有权、drift 与重建规则。
- [session-attach.md](session-attach.md)：workspace 绑定、epoch/journal 事务、发现与 new/kill 接入。
- [session-kill.md](session-kill.md)：永久删除的准入、批次、回执、预算与续接恢复。
- [session-query.md](session-query.md)：list/status 只读投影、健康探测与可收集 stream。
- [session-stats.md](session-stats.md)：CPU/RSS 快照、观察者状态文件、存活判定与采样限制。

## 配置与规则

- [config-state.md](config-state.md)：Rules/Values revision、快照、HEAD、物化、drift 与删除写序。
- [rules-values-record.md](rules-values-record.md)：Rules/Values/Record 定义命令、作用域、优先级、输入与幂等。
- [round-lifecycle.md](round-lifecycle.md)：局部规则激活账本、start/stop/abort 状态机与崩溃恢复。
- [profile.md](profile.md)：Profile 文件查找、编辑、导出、启动注入、来源与快照恢复。

## 流量与观察

- [traffic-commands.md](traffic-commands.md)：search/wait/detail/replay 参数、计数、输出与回放失败语义。
- [traffic-model.md](traffic-model.md)：请求规范化、字段完整性、投影、预算降级与 warning 聚合。
- [traffic-filter.md](traffic-filter.md)：过滤 DSL、三值语义、Go 正则、求值预算与 URL 下推。
- [traffic-source.md](traffic-source.md)：历史读取准入、有限分页、按 ID 读取与 coverage。
- [traffic-observe.md](traffic-observe.md)：候选和目标状态机、锁定、正文重读、锚点与丢失判定。
- [traffic-wait-source.md](traffic-wait-source.md)：观察准备、轮询、Session 故障检测与有界重试。
- [cli-observation-stream.md](cli-observation-stream.md)：观察 stream 的准备阶段、ready、end meta、输出失败与取消。

## 构建、诊断与反馈

- [release.md](release.md)：GitHub Release、四平台构建、校验、本地预演与失败重试。
- [flavor.md](flavor.md)：distribution/personal 编译隔离、产物校验与 skill 覆盖层。
- [diagnostics.md](diagnostics.md)：两版共有的 Session 诊断日志、只读目标解析、轮转与生命周期。
- [feedback.md](feedback.md)：personal 本地反馈的输入、脱敏、预算、原子保存与错误。
- [personal-regex-stats.md](personal-regex-stats.md)：personal 正则统计的记录范围、分母、格式、轮转与隐私边界。
- [personal-whistle-samples.md](personal-whistle-samples.md)：personal Whistle 资源采样的节流、字段、轮转与隐私边界。

## Whistle 契约

- [whistle-2.10.9-process.md](contracts/whistle-2.10.9-process.md)：启动计划、控制握手、进程所有权与安全停止。
- [whistle-2.10.9-get-data.md](contracts/whistle-2.10.9-get-data.md)：缓存分页、刷新、正文、淘汰与观察探针事实。
- [whistle-2.10.9-rules.md](contracts/whistle-2.10.9-rules.md)：受管列表写入、选中、排序、读回与原生规则合并。
- [whistle-2.10.9-composer.md](contracts/whistle-2.10.9-composer.md)：回放请求、Composer 回包、正文限制与副作用边界。
- [whistle-2.10.9-sessions.md](contracts/whistle-2.10.9-sessions.md)：尚未采用的 method/status 筛选接口及其事实限制。

## ADR

- [0001-go.md](adr/0001-go.md)：语言选择及性能验证边界。
- [0002-whistle-engine.md](adr/0002-whistle-engine.md)：保留 Whistle 代理引擎。
- [0003-function-first.md](adr/0003-function-first.md)：从功能与真实差异决策，不重新访谈未变行为。
- [0004-external-lifecycle.md](adr/0004-external-lifecycle.md)：Session 生命周期由外部控制。
- [0005-observe-without-stopping.md](adr/0005-observe-without-stopping.md)：观察失败不自动停止正常代理。
- [0006-traffic-storage-cost.md](adr/0006-traffic-storage-cost.md)：流量保留的读写成本约束。
- [0007-reuse-whistle-cache.md](adr/0007-reuse-whistle-cache.md)：不维护第二份流量正文缓存。
- [0008-observe-cache-differences.md](adr/0008-observe-cache-differences.md)：观察期每 5s 核对已读请求与丢失处置。
- [0009-agent-session-observers.md](adr/0009-agent-session-observers.md)：一个 Agent 一个 Session、多个独立观察者。
- [0010-history-query-and-new-observation.md](adr/0010-history-query-and-new-observation.md)：历史查询与新请求观察分开。
- [0011-session-managed-rules.md](adr/0011-session-managed-rules.md)：Session 显式管理规则，不绑定观察者退出。
- [0012-local-rule-scopes.md](adr/0012-local-rule-scopes.md)：局部优先、一次一个激活、停用与观察解耦。
- [0013-scoped-values.md](adr/0013-scoped-values.md)：Values 随作用域隔离、定义修改保留。
- [0014-go-regexp-diagnostics.md](adr/0014-go-regexp-diagnostics.md)：Go 正则、兼容诊断与 personal 统计边界。
- [0015-agent-feedback.md](adr/0015-agent-feedback.md)：personal 本地反馈、安全与 flavor 隔离。
- [0016-implementation-revisions.md](adr/0016-implementation-revisions.md)：私有 Whistle 安装、支持矩阵、发现与交付边界。
- [0017-checkpoint2-rules-record.md](adr/0017-checkpoint2-rules-record.md)：Rules/Values/Record 优先级、Round 与离线收敛。
- [0018-checkpoint3-traffic-query.md](adr/0018-checkpoint3-traffic-query.md)：全量 search、进程内正则软截止与 replay 限制。
- [0019-checkpoint4-traffic-wait.md](adr/0019-checkpoint4-traffic-wait.md)：CONNECT、正文晚到、锚点恢复、stats 与性能不变量。
- [0020-checkpoint5-flavor-feedback-skill.md](adr/0020-checkpoint5-flavor-feedback-skill.md)：诊断、flavor、skill、锁排队与正确性门槛。
- [0021-profile-priority-exact-filter.md](adr/0021-profile-priority-exact-filter.md)：Profile、规则优先级、method/status 完全相等与快照恢复。

## 过程记录

- [notes/](notes/)：交接、差异清单、旧术语与恢复讨论、源码核查、基准和验收历史数据；仅供追溯，不构成契约。
