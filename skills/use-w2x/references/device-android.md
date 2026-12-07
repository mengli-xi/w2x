# Android 设备流量适配

先读 [device-traffic.md](device-traffic.md)。本文件只适用于 Android；设备代理、浏览器启动、force-stop 和证书 UI 都需要对应授权，不自动安装 CA 或网络工具。

## 1. 固定设备和当前 endpoint

```bash
adb devices
SERIAL='<observed-serial>'
adb -s "$SERIAL" get-state
W2X_SESSION='<confirmed-uuid>' w2x session status
```

只使用 status 实际返回的 `health.port` / `health.lanUrls`。drifted 的字段可能缺失，也可能是旧 snapshot；仅 `LAN_URLS_CHANGED` 分支带本轮重测地址，仍须验证设备可达。不要把历史 IP、8888 或某块网卡写死。真机通常走主机 LAN；标准 Android 模拟器通常用 `10.0.2.2`，`127.0.0.1` 则是设备自身。

## 2. 先保存完整代理状态，确认能恢复再写

Android 的 legacy `http_proxy` 会改写现代 global proxy 字段；**它为空、`null` 或 `:0` 不代表设备没有代理**。修改前必须保存下面五个键的原值和**键是否存在**，区分不存在、空字符串和字面值 `null`：

- `http_proxy`
- `global_http_proxy_host`
- `global_http_proxy_port`
- `global_http_proxy_exclusion_list`
- `global_proxy_pac_url`

例如在 Bash 中只导出这五个键，文件存本任务目录，不写进 skill 安装目录：

```bash
set -o pipefail
umask 077
TASK_DIR='<task-owned-directory>'
adb -s "$SERIAL" shell settings list global | python3 -c '
import sys
keys = {"http_proxy", "global_http_proxy_host", "global_http_proxy_port", "global_http_proxy_exclusion_list", "global_proxy_pac_url"}
for line in sys.stdin:
    line = line.rstrip("\r\n")
    if line.partition("=")[0] in keys:
        print(line)
' > "$TASK_DIR/proxy-before.txt"
```

命令失败即停止，不能把失败后空文件当成无代理。键不在成功的完整枚举中才算不存在。此文件可能含内部 host/PAC URL，不公开粘贴。

还要在本机查看 `adb -s "$SERIAL" shell dumpsys connectivity`、`adb -s "$SERIAL" shell dumpsys device_policy` 及当前网络设置，核对 effective/global proxy、Wi-Fi/网络级代理、PAC 和管理策略；只记录必要的代理事实，不上传完整 dumpsys。OEM 输出、权限或当前网络无法确认时停止修改，不能靠 grep 没匹配就判无代理。

**下面的 legacy 临时代理流程只适用于**：已证实 effective proxy 为空，或是与保存的 `http_proxy` 一致的简单 direct host:port；无 PAC、无 exclusion list、无 DPM 管理代理、无网络级代理，且五键原值都已保存、恢复手段已确认。现代 host/port 配置但 legacy 为空、配置互相矛盾、存在第三方管理或不能保证恢复时，不执行下节写入。先找该设备已验证的设置 UI/管理接口恢复路径并取得授权；本参考不提供未经验证的 PAC/策略覆盖脚本。

依据：[AOSP Android 14 ProxyTracker](https://android.googlesource.com/platform/packages/modules/Connectivity/+/refs/tags/android-14.0.0_r1/service/src/com/android/server/connectivity/ProxyTracker.java) 的 `loadDeprecatedGlobalHttpProxy` 会构造空 exclusions 的 direct proxy，`setGlobalProxy` 随后重写四个现代键。不能只备份 legacy 值，也不能靠逐键 put 证明内存中的 effective proxy 已恢复。

## 3. 设置临时代理，先跑浏览器探针

通过上节检查并获授权后：

```bash
HOST='<device-verified-host>'
PORT='<observed-session-port>'
adb -s "$SERIAL" shell settings put global http_proxy "${HOST}:${PORT}"
adb -s "$SERIAL" shell settings get global http_proxy
```

重新读取五键和 effective proxy，确认临时 direct proxy 已生效，再继续。不要只看 put 的退出码。可用已有设备 curl 做有限 HTTP 端口探针，不安装工具；ping 失败不等于 HTTP 端口不通。

**离线链路探针（可选，先于 HTTPS 探针）**：只想先确认「设备 → 代理 → w2x → Record 规则」这条链通不通时，用一个假域名走 http，不依赖外网、不涉及 CA，十几秒出结果。规则放在本任务自己的 Record 里，用完随 Record 回收：

```bash
PROBE="w2x-probe-$(date +%s)"
W2X_SESSION='<confirmed-uuid>' w2x rules add "$PROBE" 'ct-proxy-probe.local statusCode://204' --record '<task-record>'
# 在受管后台进程或第二终端运行：
W2X_SESSION='<confirmed-uuid>' w2x traffic wait "$PROBE" --timeout 15s --select summary
# 读到 ready 帧（NDJSON itemType:"ready" / text 的 Ready: 行）后再触发浏览器：
adb -s "$SERIAL" shell am start -a android.intent.action.VIEW -d "http://ct-proxy-probe.local/$PROBE"
```

命中一条带标记的 GET 就说明四件事：设备到本机可达、代理设置生效、w2x 在收流量、Record 规则在生效。它不证明 CA 信任，HTTPS 仍按下面的浏览器探针测。没命中先按 §2 查代理是否真生效、LAN 地址是否选对，再查 VPN / Private DNS。结束后 `w2x rules remove "$PROBE" --record '<task-record>'`，浏览器按 HOME 收起，不 force-stop。

**HTTPS 解密默认开启，不要添加 `enable://https` / `enable://intercept` 规则，也不要修改 baseline。** 先测浏览器，不先动目标 App。用本次唯一标记，例如 `PROBE="w2x-probe-$(date +%s)"`，把同一个值传给两个终端/受管进程：

```bash
# 在受管后台进程或第二终端运行；不要阻塞当前触发终端。
W2X_SESSION='<confirmed-uuid>' w2x traffic wait '<w2x-probe-ts>' --timeout 25s --select summary
```

```bash
# 使用与 wait 相同的标记；此时代理已设置并核对。
adb -s "$SERIAL" shell am start -a android.intent.action.VIEW -d 'https://example.com/<w2x-probe-ts>'
```

等到 wait 写出 ready 帧（NDJSON `itemType:"ready"` / text 的 `Ready:` 行）后再打开浏览器；进程在跑、start 帧或固定 sleep 都不证明边界已建立。后台 wait 用 `kill -TERM <pid>` 取消。超时先查保留历史。**CONNECT 的 URL 只有 host:port，不含路径标记**，所以标记 wait 没命中时，还要在刚才的时间窗口查浏览器目标 host，不能直接判“无流量”：

```bash
W2X_SESSION='<confirmed-uuid>' w2x traffic search '<w2x-probe-ts>' --select summary --select url
W2X_SESSION='<confirmed-uuid>' w2x traffic search 'example.com' --select summary --select url
adb -s "$SERIAL" shell input keyevent KEYCODE_HOME
```

把 ID、时间、host 与本次浏览器动作对应起来；已有浏览器连接可能复用隧道，不能把旧 CONNECT 当新证据。该流程约 20–25 秒，用户曾在 vivo Android 16 验证，但 OEM 行为仍以当前设备观察为准。

| 本次观察 | 结论与下一步 |
| --- | --- |
| 出现带标记的解密 GET | 设备代理通、intercept 生效、浏览器信任这张 CA；再验证目标 App |
| 同期目标 host 的 CONNECT，`state: aborted` | 先核 CA 未装/未信任；信任已证实仍失败再查 pinning/客户端策略，不改规则 |
| 成功 CONNECT（200），无明文请求 | 查浏览器连接复用、实际访问动作和 intercept；不直接安装 CA |
| 标记与同期 host 都无流量 | 先查设备是否走代理：端口、网络/VPN、Private DNS；排除 ready 之前就发出的动作、过滤条件和缓存老化后再下结论 |

## 4. 仅在 CONNECT aborted 时核 CA

在 host 侧取当前 Session 提供的 CA subject 与 SHA-256 fingerprint，再打开同一设备的用户凭据页：

```bash
set -o pipefail
curl --fail --silent --show-error --max-time 10 "http://${HOST}:${PORT}/cgi-bin/rootca" | openssl x509 -noout -subject -fingerprint -sha256
adb -s "$SERIAL" shell am start -a com.android.settings.TRUSTED_CREDENTIALS_USER
```

在本机常规配置中多个 Session 共用 `whistle.<数字>` CA；仍以当前 endpoint 的证书为准，不凭名字相似认定同一张。用已绑定 **同一 SERIAL** 的 appilot 查看 UI（先按当前安装帮助确认设备选择方式，再 `appilot dump | grep -i whistle`），进入证书详情比对 CN/fingerprint；dump 未匹配可能是页面未到位或需滚动，不直接证明未安装。没有 appilot 就用已验证的同设备 UI 能力或让用户核对，不盲选默认设备。

没有安装或不能确认时停下，请求授权后引导用户安装；不要自行添加/删除证书。`adb shell curl` **不能用来判 CA**：常见设备 curl 只认系统 CA，不采用 Android 用户 CA；不带 `-k` 可能因用户 CA 不受信失败，带 `-k` 则绕过验证。带 `-k` 成功只说明链路通，二者都不证明目标 App 信任。即使带 `-k`，网络或服务失败仍可导致 curl 失败。

## 5. 浏览器通过后再测 App

顺序必须是**代理先设，再 force-stop 冷启**；系统代理只影响新连接，不能先 `am start` 再补代理，也不能仅切后台。先确认目标包和允许中断 App，再：

```bash
adb -s "$SERIAL" shell am force-stop '<confirmed-package>'
# 用已核实的 launcher activity/深链冷启；不猜包名或 Activity。
adb -s "$SERIAL" shell am start -n '<confirmed-package>/<confirmed-launcher-activity>'
```

启动观察和触发步骤见 [workflows.md](workflows.md)。浏览器成功、目标 App 仍 CONNECT aborted，优先判断该包不信任用户 CA（例如 release networkSecurityConfig）或有 pinning；核对 debug/local_test 包，需要换包先获授权，w2x 规则不能修复此信任策略。

其他 App、公司组件或系统服务产生的 CONNECT aborted 是常见噪音，不应因它们去改目标规则。按目标 host、时间、请求特征筛选；证据看目标请求自己的 completeness，不拿 Round 级汇总替代。

Whistle 2.10.x 只开全局 capture 时可能跳过 User-Agent 含 `Cronet` 的客户端（`lib/tunnel.js`）。w2x 内置的 `* enable://intercept` baseline 绕开该限制，不能删除或重复覆盖 baseline。

## 6. 恢复并核对

本节仅用于第 2 节准入的简单配置；PAC/DPM/网络级代理不适用。

1. 先核对当前五键/effective proxy 仍是本任务设置的临时值；若第三方已改配置，停止覆盖并报告。
2. 原 effective proxy 是简单 direct：把保存的原 `http_proxy` host:port 写回；原 effective proxy 确认无代理：先写 `http_proxy :0` 清掉内存中的临时 global proxy。读 effective proxy 确认恢复动作已生效，不能仅删除 legacy key——AOSP 对空 legacy 值不会自动清掉当前代理。
3. 再按备份恢复五键的精确存储状态：先与当前值和键是否存在比对，相同则不再写入；不同才把原存在的键写回原值（空值也保留），把原不存在的键用 `settings delete global <key>` 删除。只处理这五个键，不导入整个 settings 表。包含 shell 特殊字符时必须通过已验证的参数转义/设备接口写入，不能直接拼接执行。
4. 重新成功枚举五键，逐项比对键是否存在与值，并核对 effective proxy、当前网络和管理策略仍与基线一致。若 OEM 没有应用配置、发生并发改动或读不到状态，停止并报告恢复未完成，不能写个 `:0` 就宣称已恢复。
5. 仅清理本任务文件；浏览器 HOME 只收起页面，不 force-stop 他人进程。CA 若未获明确删除授权则保留，并报告本任务是否安装过。

恢复分两阶段：第 2 步先恢复 effective proxy，第 3 步再还原五键的精确存储状态。原 `http_proxy` 为空或不存在时，这可能需要先写 `:0`，确认生效后再恢复空值或删除键；不是要求同一键只能写一次。每阶段只做必要的差异写入，后续核对只读，不能靠反复 put 刷新状态。保存 SERIAL、Session UUID、前后代理事实和恢复结果；不在报告里暴露内部代理地址或完整 UI/dumpsys。
