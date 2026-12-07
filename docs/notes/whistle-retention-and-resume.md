# Whistle 缓存与 Collector 补拉：事实核查

> 本文是开发过程记录，仅供追溯，不代表当前实现与验收状态。

- 日期：2026-11-03
- 状态：事实记录与待定设计，不是已批准的恢复方案
- 核查版本：本机安装的 Whistle `2.10.9`；不据此自动声明其他版本契约一致
- 上游项目：<https://github.com/avwo/whistle>
- 核查文件：安装包 `lib/util/data-server.js` 的 `clearCache`、`getIds`、`getData`

## 用户提出的问题

Whistle 没崩溃时，是否所有数据仍在，只需要 Collector 重启后补拉重启期间的数据？

## 源码事实

1. Whistle 保存的是有淘汰策略的内存缓存，不是持久消息队列。
2. `CLEAR_INTERVAL` 为 6000ms。`ids.length <= reqCacheSize` 时该轮请求缓存清理直接返回；超过阈值后按结束时间等条件删除。不能把源码中的 2 分钟和 6 分钟常量理解为无条件保留期。
3. 请求数达到 `reqCacheSize * 3` 时，清理会强制淘汰较早条目，目标数量相关阈值为 `reqCacheSize * 2`；这些数据不会因为 Collector 尚未读取而得到保护。
4. 清理不是单纯删除一个最旧连续前缀：较早未结束请求可能仍保留，而较晚已结束请求已被删。
5. `getIds` 接受旧 cursor，但 cursor 不存在时可能定位到剩余条目继续返回；`getData` 不返回已验证的“期间没有淘汰”或明确缺口清单。

## 隔离验证

直接在 VM 中加载上述安装包源码，替换 timer 和外部依赖，不启动真实代理、不读取用户流量。

- 配置 `reqCacheSize = 600`。
- 构造一个旧的未完成请求作为 cursor、600 个较旧的已完成请求、10 个新请求。
- 执行缓存清理，再用原 cursor 调用 `getData`。
- 结果：cursor 仍存在，中间请求已被删除，续读正常返回后面的 10 条；响应没有缺口字段。

这证明“Whistle 活着”“cursor 仍存在”“补拉返回成功”都不能单独构成零遗漏证明。

## 无正文的已知 ID 时间查询

进一步核查 Whistle 2.10.9 的 `getNetworkTime` 与 `getData`：

```text
GET /cgi-bin/get-data?startTime=-1&composerReqId=<known-id>&startSvrLogTime=-3
```

- `data.composerTime` 只包含 startTime/dnsTime/requestTime/responseTime/endTime，不要求 ID 来自 Composer。
- ID 存在但在途时有时间对象、可能无 endTime；不存在时字段在 JSON 中省略，不是固定 null。空缓存还会省略 endId。
- 不传 ids/status，不走正文编码路径。必须显式 `startTime=-1`；仅传 composerReqId 会默认顺带读取最近请求。
- composerTime 不回传 ID，需要绑定请求上下文和源身份；它不能提供 status、错误标志、正文完整性或业务成功证明。
- 一次只查一个 ID，不能把批量 status 核对的性能结果外推到数千次单 ID 调用。

本轮用官方源码执行了无网络 VM 探针，确认普通请求、在途/终态、未知 ID、空缓存的序列化形状，验证元信息查询不改变 body Buffer/base64；同时复现“先取得 endTime 提示、随后缓存清理、完整 ID 读取已缺失”。同 URL 的新请求不能还原原 ID。

因此，终态提示不是结果已取得。Go 方案须随后读取并校验该目标的最终记录；中间整条记录消失仍报目标结果丢失，不能提前按已完成退休。具体流程见 [总设计](../DESIGN.md)。

## 早期原型的缓存配置入口

已核对迁入仓库的 `session new --help` 和 `session start --help`：

- `--req-cache-size` 配置 Whistle 请求缓存，默认 3000，当前 w2x 允许 600–10000。该值是 Whistle 清理逻辑使用的数量阈值，不是严格条数上限或进程内存上限。
- `--traffic-max-age` 配置 w2x Live history 的保留时间，默认 20m，范围 1s–24h。
- `--traffic-max-items` 配置 w2x Live history 的条数预算，默认 6000，范围 1–100000。
- `--traffic-max-bytes` 配置 w2x Live history 的计费字节预算，默认 256MiB，范围 16MiB–8GiB；计费字节不等于进程实际 RSS。
- 当前这些配置在创建 Session 时冻结；`session start` 不提供修改它们的参数，stop/start 继承原配置。

这是早期原型的历史配置，不是当前产品支持的参数清单。增大 Whistle 缓存可以扩大补拉机会，但不提供不淘汰或零遗漏保证。

## 淘汰条件不是同一套逻辑

旧 w2x Live cache 的时间、条数、计费字节是任一超限即可淘汰；旧版先删除超过 maxAge 的条目，再在条数或字节超限时按旧到新删除，直到都满足预算。

Whistle `2.10.9` 的请求缓存不同。设 `N = reqCacheSize`，每约 6 秒执行一次清理：

| 清理时数量      | 该清理逻辑的行为                                                                                   |
| --------------- | -------------------------------------------------------------------------------------------------- |
| `<= N`          | 不因为请求年龄而清理请求记录                                                                       |
| `> N` 且 `< 3N` | 删除已结束超过 2 分钟的请求                                                                        |
| `>= 3N`         | 先强制删除最旧的 `数量 - 2N` 条，再按时间规则清理；最新 360 条采用 6 分钟阈值，其余采用 2 分钟阈值 |

因此数量门槛和时间条件不是简单 OR；强制淘汰分支又不要求请求先过时间阈值。`reqCacheSize` 不是严格条数或内存上限。

用户已选择不维护第二层流量缓存，见 [ADR 0007](../adr/0007-reuse-whistle-cache.md)，不能把旧 w2x 的三项独立限制套到 Whistle 上。

## 字节容量与单条正文限制要分开

进一步核查 Whistle `2.10.9` 的 `lib/inspectors/data.js`：

- 旧 w2x 的 `--traffic-max-bytes`（默认 256MiB）属于 w2x 自己的 Live cache，不是传给 Whistle 的总缓存容量参数，也不是进程 RSS 硬上限。
- Whistle 的 `data-server.js` 请求缓存清理按数量和条件性时间策略执行，没有旧 w2x 那种累计所有请求计费字节后进行淘汰的总量预算。
- Whistle 在抓取单条 request/response body 时另设阈值：非 strict 普通路径 `MAX_SIZE = 1MiB`，流式路径的 request/response 阈值为 2MiB，bigData/largeData 路径使用 16MiB；strict 路径还有更低限制和后处理检查。压缩、流式与输入 chunk 也影响最终保留表现，不能把这些常量当成全缓存内存硬上限。
- 超过正文采集阈值时，可能停止保留正文或使其不可用，请求记录本身仍可存在。这与整个请求记录被缓存淘汰不同。

选择仅使用 Whistle 缓存后，不能继续声称 `--traffic-max-bytes 256MiB` 对 Whistle 或 w2x 进程提供同样的总容量控制。若需要总内存边界，必须单独确认目标并设计，不能暗中重建第二份流量缓存。

## 对 Go 设计的启示（待确认）

- 可以优先尝试补拉，而不是每次重启都无条件放弃旧采集；但必须区分补拉成功与完整性已证明。
- 先确认同一个 Whistle 实例，并恢复最后已可靠提交的采集进度；未结束请求的后续响应也要恢复跟踪，不能只处理新请求。
- 必须考虑故障前已经采到的数据是否仍保留。早期原型的 capture 主体在 Collector 内存中；磁盘 checkpoint 不是正文备份。
- 若要宣称严格无损续采，需要额外验证可靠连续序列/淘汰证明，或研究源端持久化、确认后才能淘汰等交付机制；现有 get-data 成功响应本身不提供这一保证。
- 无法证明连续性时，应明确表达未知或缺口，不伪造完整恢复。
