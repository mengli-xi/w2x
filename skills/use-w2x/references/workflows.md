# w2x 任务工作流

前提：agent 独占目标 Session，或用户已明确授权本次修改。占位符只替换为已观察或用户提供的值；编写断言前先检查实际 JSON。需要 Session 且没有 Session 位置参数的命令都用 `W2X_SESSION=<uuid>` 固定目标；profile 文件编辑不选择 Session。

## 先分开“请求出现”和“响应证据齐全”

`traffic wait` 只交付终态记录；仅按 URL 匹配也会等记录结束再交付，`--select res.body --select rules` 只决定输出字段，不改变匹配时机。

1. 用窄 URL、请求标识或请求特征找目标，不用预期响应值作唯一 filter，否则错误响应会被藏成 timeout。
2. 保存命中的同一 traffic ID，以及 Session UUID、Round ID（如有）、请求时间和关联动作。
3. 若仍为 in-flight 或所需响应字段尚未到达，在约定期限内有界重读同一 ID 的 `traffic detail`，例如最多 10 次、间隔 500ms，同时设置 10s 总期限。间隔只限频，不证明响应完成；单次查询也受自身 timeout 约束。每次检查实际 state、字段可用性、completeness 和 warnings，不改成读“最新一条”。
4. 字段足以支持断言就判断；目标响应明确不符为 `FAIL`。请求已 aborted、字段永久不可用、已老化或期限耗尽且缺证据为 `INCONCLUSIVE`，不得自动 Replay。

wait 只看 ready 之后的新请求，没有 `--new`：读到 ready 帧（NDJSON 的 `itemType:"ready"`，text 的 `Ready:` 行）再执行已授权动作。启动进程、收到 start 帧和固定 sleep 都不是证明。使用受管后台进程或第二个终端启动 wait，不要把阻塞 wait 和触发命令串行放在同一 shell；后台进程用 `kill -TERM <pid>` 取消。超时后先 search 保留历史，用请求标识、时间和 ID 核对。需要可靠的动作边界时，先等 `record start` 成功再启动 wait，ready 之后才触发。

## 首次配置 CDN 放行 profile → 新建 Session → 验证规则顺序

先确认域名确实不需要明文观察或改写，并获得对应项目/全局配置的修改授权。只放行已确认的域名，
不要用 `* disable://intercept` 关闭全部解密。全局 default 适合跨项目的稳定放行，项目 default 适合本项目独有域名。

1. 在项目目录查现有 profile；下例仅在 `project/default` 不存在时 create，已存在则 show 留基线后编辑：

   ```bash
   w2x profile list
   w2x profile create project/default
   w2x rules add 'cdn-pass' 'img.example.test disable://intercept' --profile project/default
   w2x rules list --profile project/default
   ```

   需跨项目复用时把 selector 换成 `global/default`，不要同时重复配置同一意图。
   profile 编辑不需要 Session，也不会让现有 Session 改变。

2. 新建本任务 Session，记录回执的 UUID；不要复用别人的 Session 做启动测试：

   ```bash
   w2x session new 'cdn-check' --no-global-plugins
   w2x session status <new-uuid>
   W2X_SESSION=<new-uuid> w2x rules list
   ```

   `status.data.durable.profiles` 应含 `project/default` 的 level/name/layer/path/digest，
   规则名应为 `project.default.cdn-pass`，layer 为 `project-default`、priority 为 500。
   没有全局 default 就不会出现全局项，不为了凑齐层级创建无关配置。

3. 用 list 验证实际顺序：Session 自有（3000–3999）> 显式具名（2000–2999）> 项目默认（1000–1999）>
   全局默认（0–999），各层从大到小、同值先写入在前。`--profile project/login` 等具名选择只有在文件已存在时才可用，
   显式选择 default 也属于具名层；与自动 default 重复会报 usage。
   Record 激活时其整份列表在上方。单值协议排前先生效，多匹配/合并协议按 Whistle 自身语义叠加，不能只查第一条 matchedRules。

4. 经已授权的设备操作验证该域名可加载；放行后的 HTTPS 通常只有 CONNECT，不能再要求该域名有明文 body/rules。
   `rules list` 只证明配置与顺序，host 探针也不能证明 App 的链路。
   需对比默认规则影响时新建隔离 Session：

   ```bash
   w2x session new 'cdn-control' --no-default-profile --no-global-plugins
   ```

   此参数仅跳过自动默认项。改 profile 后需再新建 Session；stop/start 不重新注入。
   只想立刻调整现有 Session，用 `rules update project.default.cdn-pass ...`（完整替换 DSL）或直接 add 自有规则，
   不用保留前缀创建新的自有规则。update 注入项不提升层级，remove 才会显式删除注入项。
   clear/整份 apply 只重置自有规则，注入项与 Values 留在原处；清理时逐条恢复基线，不清空共享 profile。

过滤 method/status 时使用完全相等，例如 `m:get && s:2xx`；谓词之间必须有 `&&` / `||`，空格不是 AND。逗号表示字段内任选：`m:get,post && s:4xx,500`。`s:50` 是 usage 错误，
需要状态子串时显式用 `s:/^50/`，不要把 Whistle `includeFilter://s:` 的文法套到 traffic filter。

## 使用 Record Value 改写响应

1. 锁定目标并创建本任务独占的 Record：

   ```bash
   w2x session status <confirmed-uuid>
   W2X_SESSION=<uuid> w2x record create <record>
   ```

2. 取得真实基线，按上面的同 ID 流程取齐断言字段：

   ```bash
   W2X_SESSION=<uuid> w2x traffic search 'api.example.test/common' --limit 20 --select summary --select url
   W2X_SESSION=<uuid> w2x traffic detail <traffic-id> --select summary --select res.body
   ```

   历史没有目标请求时，才在授权范围内触发一次。不要因为只读查询缺证据就自动改代理、重发业务请求或创建 Session。需要独立基线 Round 时，先取得相应授权；Round 只是规则激活账本，流量只存在于 Whistle 保留缓存，仍须在老化前取走证据。

3. 按实际响应结构生成最小 merge object。不凭空增加 `data`、`result` 或 `payload` 包裹层。大内容写入本任务文件，避免敏感正文进入命令行或报告。

4. 装配 Record Rules/Values：

   ```bash
   W2X_SESSION=<uuid> w2x values add response.json --file <merge.json> --record <record>
   W2X_SESSION=<uuid> w2x rules add <rule-name> '//api.example.test/common resMerge://{response.json}' --record <record>
   ```

   `{response.json}` 是当前 scope 的相对引用；需要全限定引用时读取 Values 命令返回的 reference，不猜物理 key。

5. 启动修改后的 Round，记录返回的 ID。启动观察后触发已授权动作：

   ```bash
   W2X_SESSION=<uuid> w2x record start <record>
   # 下条在受管后台进程或第二终端运行；读到 ready 帧（itemType:"ready"）后再触发动作。
   W2X_SESSION=<uuid> w2x traffic wait 'api.example.test/common' --count 1 --timeout 30s --select summary
   # 另一终端/设备适配器触发已授权动作，保存命中 ID 后：
   W2X_SESSION=<uuid> w2x traffic detail <traffic-id> --select summary --select res.body --select rules
   ```

   必要时有界重读同一 ID。wait 超时先 search 保留历史（按时间与请求特征），不立即重复动作。

   Replay 只在明确重发授权后使用，它可能重复下单、提交或删除；返回 response 但不返回 matchedRules，也不保证产生新的缓存记录。host 探针可以被采集：`curl -x` 是普通代理流量，可检查其 rules，但只能证明 host 链路，不能代替目标 App 的请求与 CA 信任证明。找不到预期流量时依次检查：目标 Session 与端口是否正确、设备是否真的走了代理、请求是否发生在 ready 之前、过滤条件是否过窄、缓存是否已经老化。不要因为来源是 host 就排除。

6. 对目标请求同时断言：基线值与修改后值、必要兄弟字段、全部相关 matchedRules 中本任务的 Record Rule，以及各字段的完整性。多个合并协议可能共同贡献结果，见 DSL 参考。

   遇到 `metadata-truncated`，看同一 item 的 `metadataIssues` 区分容量、类型/值和 timing 顺序问题；无字段归因时明确未知，不把该码直接等同正文被截断或 DTO 失败。按本任务所需字段验收，已完整的响应与业务断言可以保留，不相关诊断单列限制。

   **判证据看目标请求那一条的 completeness。** 其他 App 的 CONNECT 记录默认不参与 wait 锁定，只会以 `TRAFFIC_HTTPS_NOT_DECRYPTED` 等警告指向具体 host；它不影响目标 item 的字段完整性，也不能反过来证明目标请求被观察到。

7. **先保存证据，再 stop。** 把所需 detail 字段在 `record stop`/`abort` 前导出到本任务受控文件，报告只给脱敏摘要。停止 Round 不会保留流量本体：证据只在 Whistle 保留缓存里，会按缓存上限老化；停止后也无法从账本还原请求事实。

8. 按约定 `record stop`，移除本任务临时 Rules/Values；已有配置按基线恢复，不清空整个作用域。Record 仅在用户要求时删除，有历史需 `--force`。无法安全清理时保留当前状态、错误和最小恢复步骤，不替用户 kill/restart。

## 真实设备请求

1. 先读设备公共协议和当前平台适配器，确认设备、App、Session endpoint、完整原代理及授权。
2. Android 顺序固定为**代理先设，再 force-stop 冷启**，不能先开 App 再设代理，也不能只切后台。配置只影响新连接。
3. 先按 Android 参考跑浏览器 HTTPS 探针，不先动目标 App；探针通过后再启动 App 验证。默认已开启 HTTPS intercept，不添加 `enable://https` / `enable://intercept`，不改 baseline。
4. Round 成功激活后启动 wait，读到 ready 帧再执行一次可区分的 App 动作；没命中先查保留历史。
5. 保存目标 ID，取齐响应与规则证据；恢复并核对本任务修改的设备状态。host 或浏览器探针不代替目标 App 的最终证据。

## 跨 Round 复用与保留窗口

- idle 时修改 Record Rules/Values，再 start 新 Round；active 时的动态修改须保留对应 revision 和流量证据。Round 期间 Session 级 Rules 修改是 `SESSION_RULES_LOCKED`。
- Round 只是规则激活账本：没有 `saturated`/`ROUND_SATURATED`，也没有 `traffic wait --round`，四个 traffic leaf 的 `--round` 一律 usage `TRAFFIC_ROUND_UNSUPPORTED`（exit 2）。规则照样作用于实时流量，证据从 Session 保留的 Whistle 缓存读取。
- `record stop`/`record abort` 只收敛规则激活账本（open Round 的 phase 与 revision），不 drain、不释放也不保留流量。流量记录由 Whistle 按 `--req-cache-size` 老化；因此必须在仍然保留时用 `traffic search`/`detail` 取走证据。
- `record status`/`record rounds` 在 session stop 后仍可读，报告 `activeRound`/`lastRound` 与 revision 等账本事实。账本不是 body/rules 备份：它不能还原请求正文、headers 或 `matchedRules`。
