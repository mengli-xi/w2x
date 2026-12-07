# 真实设备流量公共排障协议

本参考只定义所有设备平台都必须证明的事实，不包含任何平台命令。完成公共检查后，只能使用 `SKILL.md` 为当前平台直接路由的已验证适配器；没有适配器时不得猜测设备状态或借用其他平台命令。

## 公共诊断协议

1. **固定身份：** 记录平台、不可变设备标识、目标 App、Session UUID、主机可达地址和 `session status` 返回的实际端口。后续命令始终操作同一设备和 Session。
2. **保存状态：** 修改前读取完整配置及 effective proxy，包含 direct host/port、排除列表、PAC、设备管理策略和当前网络级代理，保留键是否存在及原值。仅一个 legacy key 为空不证明没有代理。无法确认来源或不能保证恢复时停止修改；不得用“关闭代理”代替恢复未知状态。
3. **验证网络：** 证明设备能访问主机的实际 Session 端口。`127.0.0.1` 是设备自身；不要假定固定网卡、固定主机 IP 或 8888 端口。
4. **验证代理采纳：** 先设代理，再按授权 force-stop 冷启目标 App，旧连接不会自动迁移。先用浏览器探针检查设备链路，探针通过后才测试 App。启动 `traffic wait` 后必须读到 ready 帧（NDJSON `itemType:"ready"` / text 的 `Ready:` 行）再触发动作；进程已启动、start 帧和固定 sleep 都不是证明，后台 wait 用 `kill -TERM <pid>` 取消。超时先 search 保留历史。没有流量先查端口、VPN/Private DNS、App 代理采纳和 QUIC/HTTP3，不先归因 CA。
5. **验证 TLS：** w2x 默认 baseline 已开启 HTTPS 解密，不添加 `enable://https` / `enable://intercept`。CONNECT aborted 在已验证链路下优先检查 CA 信任/pinning；成功 CONNECT 却没有解密请求才查连接复用与 intercept。浏览器探针成功只证明浏览器信任，目标 App 可有独立用户 CA 策略。
6. **验证目标行为：** 需要 App 改写证明时，取同一目标请求的最终字段及全部相关 matchedRules；只读/配置任务不强求改写证据。host `curl -x` 可被采集，但不能证明设备或 App 走代理。其他 App 的 CONNECT 噪音不替代目标请求 completeness，Round 汇总也不能代替。
7. **恢复状态：** 按原配置恢复本任务改动，并同时核对持久配置和 effective proxy；只比对 legacy key 不够。配置有第三方改动、原状态不可复现或读不到时停止覆盖并报告。无法恢复时返回 `FAIL` 或 `INCONCLUSIVE`，不得静默结束。

涉及设备设置或 UI 操作时，必须先获得相应副作用授权，并使用该平台可用的设备自动化能力。

## 适配器边界

平台适配器必须实现：固定设备身份，读取、设置、核对和恢复代理，验证设备到 Session host/port 的连通性，区分系统信任、App 证书策略和 pinning，并触发目标 App 请求完成 w2x 证据闭环。

当前平台没有已验证适配器时，只执行无副作用的 w2x 观察。需要设备侧修改时返回 `INCONCLUSIVE`，并指出缺少的最小平台能力。
