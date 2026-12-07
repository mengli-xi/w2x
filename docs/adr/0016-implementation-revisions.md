# ADR 0016：开工前的方案修订

- 状态：已接受
- 日期：2026-11-04
- 来源：用户在实施前评审总设计时逐条确认。本 ADR 覆盖 DESIGN、COMMANDS、HANDOFF 中与之冲突的旧写法。

## 用户决定

| ID  | 决定                                                                                                    |
| --- | ------------------------------------------------------------------------------------------------------- |
| R15 | 命令行解析使用 Cobra/pflag，已批准。                                                                    |
| R16 | w2x 自己安装 Whistle，命令为 `w2x setup`。装进 w2x 私有目录，优先使用我们支持的版本，不覆盖用户本地安装。 |
| R17 | 交付按功能纵切，每个检查点都有用户能直接运行的命令和验收脚本。                                          |
| R18 | 性能监控做两层：开发期回归 harness，以及运行期只读命令。                                                |
| R19 | `--req-cache-size` 默认保持 3000，等性能监控有实测数据再定。                                            |
| R20 | 不恢复第二份流量缓存；先按“下推 + 两段式发现”实现，到检查点 4 用实测数据决定是否需要共享发现。            |

以下工程默认已向用户说明，用户回复“先做”，按此实施：

- `session status --wait` 推迟，不在首版实现。`traffic wait` 自己检测 Session 故障。
- 正则在进程内执行，不用 worker 子进程；见下文。
- 支持矩阵首版只有 Whistle 2.10.9。

## Whistle 安装与解析

- `w2x setup` 把固定版本装到 `<w2x root>/go-v1/runtime/whistle/<version>/`。用内嵌的 `package-lock.json` 跑 `npm ci`，钉死传递依赖；先装到同级临时目录，校验版本和 `bin.w2` 后原子 rename。已装好且校验通过时什么都不做。
- 不写全局 npm prefix，不改 PATH，不动用户已有的 `w2`。
- 解析顺序：w2x 私有目录里的支持版本 → PATH 上版本在支持矩阵内的 `w2` → 失败，错误 hint 指向 `w2x setup`。`session new` 不自动联网安装。
- Session 创建时冻结 Whistle 可执行路径和版本；被 Session 引用的版本目录不删除。
- Node 不由 w2x 安装，只检测、校验最低版本并冻结路径。
- `WHISTLE_PATH` 数据根仍用真实环境的值，CA 与用户本地 Whistle 共用，设备已信任的证书继续有效。
- 支持矩阵外的版本直接失败。COMMANDS 中 `WHISTLE_VERSION_UNTESTED` 的非致命警告不再使用：w2x 大量依赖私有 API，版本不对时结果不可信。

## 新请求发现

Whistle 2.10.9 源码事实（`lib/util/data-server.js`）：

- `get-data?startTime=<cursor>` 是发现新请求的唯一路径，每页最多 100 条，每条带完整 base64 正文，没有只取元信息的参数。
- 传 `url`、请求头 `name/value`、`ip` 时，Whistle 只返回命中的条目。URL 用小写子串匹配，HTTPS 隧道带 `tunnel://` 前缀。
- 带过滤且没有命中时 `lastId` 为空。`getData` 是同步函数，扫描和 `endId` 在同一个 tick 内得到。
- `ids=<a,b>&status=<reqLen>-<resLen>` 能省掉已知 ID 的正文，但会同时删掉 headers。
- `count=0` 不返回条目，只返回 `endId`。

据此发现阶段按以下顺序实现，前提是 M0 契约测试证实这些行为：

1. 从 filter AST 提取 URL、请求头、IP 的必要条件，交给 Whistle 过滤。只能下推合取中的必要条件；含 OR 或无法证明等价时不下推。
2. 下推后的 cursor：本页命中数未达上限时推进到 `endId`，达到上限时推进到 `lastId`。
3. 候选和锁定目标用 `ids+status` 批量刷新；filter 需要正文或响应头时再整条读取。
4. 每轮先用 `count=0` 探测 `endId`，不变就跳过本轮。
5. 推不下去的过滤才全量拉取。skill 引导 Agent 在 wait 里带 URL 条件。

5s 核对并入每个观察者唯一的轮询循环：每轮发现新请求并批量刷新跟踪中的 ID。“每个跟踪中的 ID 至少每 5s 确认一次存在”作为不变量，业务读取计入。`composerReqId` 只作少量目标的补充探针。

## 正则

Go `regexp` 在进程内执行。用编译后程序大小上限和单字段字节上限约束最坏耗时，字段之间、请求之间检查 context。实测 16MiB 输入下的最坏耗时；只有实测超过 250ms/5s 预算时，才回到 worker 子进程方案。

## 性能监控

- **开发期 harness**：在隔离环境跑固定场景（空闲、单观察者、多观察者、带/不带 URL 条件、body filter、缓存压力），采样 w2x 与 Whistle 的 CPU、RSS、FD、goroutine、读取字节、查询延迟、ready/检测延迟，输出 JSON 报告并与上次结果对比。不进产品命令面。
- **运行期只读命令**：每个观察命令把有界计数（轮询次数、读取字节、解码耗时、跟踪 ID 数）定期写到 Session 目录下自己的状态文件，退出时删除。只读命令汇总这些文件和 Whistle 进程的 CPU/RSS。具体命令名和输出契约在检查点 4 前单独设计。

## 检查点

| 检查点 | 内容                                               | 用户可运行的验证                                            |
| ------ | -------------------------------------------------- | ----------------------------------------------------------- |
| 1      | `w2x setup`、Session 生命周期、M0 契约、CLI 基础   | 安装后建 Session，curl 走代理，确认全局 `w2` 未动、本次 Session 无残留 |
| 2      | Rules、Values、Record                              | 加规则 mock 接口并 curl 验证；局部规则覆盖与撤销             |
| 3      | search、detail、replay                             | 查询、过滤、正则报错                                         |
| 4      | traffic wait、运行期性能命令                       | ready 先出现、终态结果、并行 wait、timeout、开销实测         |
| 5      | flavor、skill、feedback、性能报告                  | 两种产物负向测试，Agent 跑真实测试闭环                       |

开发期二进制输出到仓库 `bin/`，不放进 PATH。
