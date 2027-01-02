# 首页提示“N 项需要处理”的排查（Agent 用）

用户说首页提示“有问题需要处理”、监控告警、数据“长时间未更新”、某个组件或主机异常时，按这里的流程查：先取清单，再逐项判断是真问题还是瞬时现象，最后处理并复核。全程只读诊断，破坏性运维（重置 View、清数据、停用任务等）另行向用户确认，见 [`cli-operations.md`](cli-operations.md)。

## 首页“需要处理”由什么组成

首页把四类问题合在一起计数：

| 来源 | 内容 | 怎么看 |
| --- | --- | --- |
| 监控告警 | Monitor 当前未恢复的告警（`alerts`） | `./bin/moox-cli doctor alerts` |
| 数据 | 告警之外仍不健康的数据集（落后、停止上报） | `./bin/moox-cli doctor alerts` |
| 策略 | 策略实例降级、目标过期等 | `./bin/moox-cli strategy instance list --space-id <空间>` |
| 因子 | 因子任务计算降级、落后 | `./bin/moox-cli factor status` / `factor task status` |

`doctor alerts` 基于 Monitor 概览，除当前告警与数据集外，还列出不健康的业务检查、组件和主机（`business_check`、`component`、`host`）。

## 排查流程

1. **取清单**（只读，先执行 `source "<SKILL_DIR>/find_bin.sh"` 导出 `$MOOX_CLI` 与 `$SKILL_DIR`，经 `moox.toml` 里的操作员网关查询）：

   ```bash
   "$MOOX_CLI" doctor alerts --format text      # 给人看
   "$MOOX_CLI" doctor alerts                    # JSON，给 Agent 逐项处理
   ```

   退出码：`0` 没有问题，`1` 只有警告（降级），`2` 有严重问题，`3` 无法判断。`info` 只提示（如因子“积累中”），不算故障。
   只看某个空间用 `--space-id crypto`；各模块 `attention:*` 关注项与空间无关，归在 `mooxsys` 下。
   安装后或需要交叉核对本机 `/readyz` 与进程事实时，用 `"$MOOX_CLI" doctor bootstrap --node <主机ID>`。

2. **查日志首选日志中心（`logs query`）**：
   优先使用 `"$MOOX_CLI" logs query --component <组件> --important --since 1h` 定位错误、关键事件与链路号（写法见 [`logs-query.md`](logs-query.md)）；仅当日志中心不可用或需看标准错误崩溃输出时，回退用 `"$MOOX_CLI" setup logs --host <主机> --component <组件>`。

3. **深度核对 Monitor 库与通知推送失败（只读）**：
   当需要排查 Monitor 内部检查状态或告警推送失败（`send_failed`）时，运行脚本（优先用 `--file ./moox.toml` 自动复用 `moox-cli host exec` 的 SSH 端口与私钥，也兼容 `--host <user@ip> [-i key] [-p port]`）：

   ```bash
   "$SKILL_DIR/scripts/monitor-db-check.sh" --file ./moox.toml
   ```

   它输出：未恢复告警与最近检查结果（含降级恢复期保留的原始失败原因）、各类检查概况、最近 10 条告警事件与 `c_event_type = 'send_failed'` 的推送失败记录、静默超过 2 分钟的视图输出水位序列、以及日志中的告警/静默汇总推送错误（查看主机快照与组件上报新鲜度请结合 `"$MOOX_CLI" monitor hosts`、`monitor host-metrics --host-id <主机>` 与 `doctor alerts`）。

4. **处理后复核**：重跑 `"$MOOX_CLI" doctor alerts`，确认退出码为 `0`（或仅剩可解释的预期降级）。

---

## 一、4 类非 `attention` 基础检查

| 检查前缀 / 名称 | 触发条件与含义 | 排查与处理 |
| --- | --- | --- |
| **组件上报**：`reporter:<host>:<comp>`、`ready:<host>:<comp>`、`restart:<host>:<comp>` | 已登记部署超过约 2 分钟无上报（严重）、上报未就绪满 60 秒（严重）、10 分钟内重启 3 次（严重）。主机网关快照同步超 90 秒落在 `ready:<host>:host-gateway`。 | `setup status --host <主机>`、`logs query --component <组件> --important`；进程起不来用 `setup logs --host <主机> --component <组件> --journal`。**控制机网关停摆**会导致全部非控制机组件同时报停止上报与失联，先看 `host-gateway（control）`。 |
| **主机类**：`host:<id>:presence`、`agent`、`cpu`、`memory`、`filesystem_usage` | HostAgent 停报满 3 分钟：网关也停报判整机失联 `presence`（严重），网关仍报判 `agent` 停报（警告）；CPU ≥80%（3 次，恢复 70%）、内存 ≥90%（5 次，恢复 80%）、磁盘 ≥80%（3 次，恢复 75%）。 | `monitor hosts`、`host agent status --host <主机>`；高负载看告警事件附带的 `top_processes`；磁盘满看清理策略或 [`infra-ops.md`](infra-ops.md)。 |
| **数据与 K 线新鲜度**：`kline_freshness:<空间>:<数据集>:<频率>`、`dataset:*` | 按市场交易日历判“应收最新一根超过允许迟到仍未到”（`late_confirmed`）、`run stale`、`success stale`、`task_result_prepare_stalled`（任务启用超 30 分钟仍未就绪）或 `producer stale`（仅 Storage 主/视图进程整体停报时触发，单序列休市静默不报）。 | 按 [`view-catchup.md`](view-catchup.md) 分别量 Primary、View、Factor 三层水位；数据积累中（`warming`）和历史补齐期（`history_seeding`）不告警。 |
| **全局常驻巡检**：`calendar_expiry:<市场>`、`metrics_ingest:series_limit` | 交易日历距到期 ≤60 天（`calendar_expiring` 警告）或已过期（`calendar_expired` 严重）；指标新序列达到每小时（2000）/每日（10000）限额 90% 或发生丢弃（警告）。 | 日历到期需升级含最新 `packages/marketcalendar` 的版本；序列超限按文案点名的服务查日志，排查是否有高基数动态标签泄露。 |

---

## 二、全量 53 个模块关注项（`moox_attention_active` / `attention:<服务>:<kind>`）

所有模块均通过 `moox_attention_active{kind,name,severity,detail}` 上报关注项，Monitor 生成 `attention:<服务>:<kind>` 检查并自动翻译 detail 里的数据集 ID 为中文名。

### 1. Admin（2 项，`attention:admin:*`）

| Kind | 级别 | 触发原因 | 排查与处理 |
| --- | :---: | --- | --- |
| `certificate_invalid` | critical | 每 5 分钟证书巡检发现 CA 或某台已登记主机（含停用主机）的主机证书缺失、损坏、签名/SAN 不符或已过期。告警原因里写明缺的登记地址和重签命令，原样转给用户。 | 首次装机期间等其他主机部署完后 5 分钟内自动消；已运行主机执行 `setup deploy --host <主机>` 重签并重启 `host-gateway`（含 `eventbus` 时一起重启），见 [`infra-ops.md`](infra-ops.md)。 |
| `certificate_expiring` | warning | CA 或某台主机的主机证书（5 年有效）距离到期不足 90 天。 | 按 [`infra-ops.md`](infra-ops.md) 第 4.3 节执行 `setup deploy --host <主机>` 并重启 `host-gateway` / `eventbus` 续签。 |

### 2. Archive（4 项，`attention:archive-mgr:*`）

| Kind | 级别 | 触发原因 | 排查与处理 |
| --- | :---: | --- | --- |
| `worker_offline` | critical | 有启用的归档任务且 `archive-worker` 超过 2 分钟无心跳（告警约 3.5 分钟）。 | `archive overview` 看最后心跳与主机；检查因子机 `setup status --host factor`、`logs query --component archive-worker` 与到控制机 `11003` 连通性。 |
| `task_failing` | critical | 归档任务处于异常：距上次成功超「保留期 − 2 天」、累积无法补齐区间、分区登记行数倒退被拒、或启用 S3 后未校验副本超 72 小时。 | `archive tasks list` 看 `health_reason`、`blocked_reason` 与 `unrecoverable`；导入补齐后用 `archive tasks clear-unrecoverable --yes` 清理；详情见 [`archive.md`](archive.md)。 |
| `object_store_down` | critical | 配置外部 S3 后，worker 每分钟 HEAD 探测连续不可用超过 5 分钟。 | `archive overview` 看 `worker.object_store.probe_error`，在局域网运行 `archive worker check-objectstore` 排查网络/桶/密钥权限。 |
| `task_ensure_failed` | critical | 每 5 分钟读 Storage 数据集清单连续 3 轮失败，或个别有限保留期数据集因目录名冲突/不支持频率建不出归档任务。 | 检查 Storage 健康状态与 `logs query --component archive-mgr --important`；目录冲突用 `archive tasks prepare` 排查。 |

### 3. Storage（4 项，`attention:storage-primary:*` / `attention:storage-view:*`）

| Kind | 级别 | 触发原因 | 排查与处理 |
| --- | :---: | --- | --- |
| `deadline_rejected` | critical | `storage-primary` 近 10 分钟内连续因“周期建立前截止已过”拒绝写入（常见于采集方式切换后截止未对齐或采集严重迟到）。 | `logs query --component storage-primary --important` 与 `collector status` 核对截止配置与采集耗时，缺失数据由补采补齐。 |
| `outbox_backlog` | critical | `storage-primary` 数据变更事件投递发件箱积压，最早待发条目等待超 2 分钟。 | 检查 EventBus 健康（`eventbus overview`）及 `logs query --component storage-primary --important`。 |
| `view_follow_lagging` | warning | `storage-view` 某数据集 View 距上次追上变更日志头部超过 2 分钟（历史补齐期间及结束后 24h 内自动放宽）。 | 初始导入、大补采/补算期间属预期，写入停止后自愈；平时出现按 [`view-catchup.md`](view-catchup.md) 排查。 |
| `view_file_over_limit` | warning | 某 View 索引文件体积超过 `[storage_view] max_view_file_bytes`（默认 4 GiB），只告警不动数据。 | 按 [`storage.md`](storage.md) 评估存储机内存，必要时调小 `view_rows_per_series`、收紧 `max_age` 或扩容主机。 |

### 4. Collector（10 项，`attention:collector:*`）

| Kind | 级别 | 触发原因 | 排查与处理 |
| --- | :---: | --- | --- |
| `delist_source_failed` | critical | 下架检测某来源连续失败 3 次，或本轮返回条目被校验拒绝未发布（可能漏报）。 | `logs query --component collector --keyword "下架" --since 2h`；检查出口代理与白名单；若条目被拒，确认后用 `collector delist register` 手工补录。 |
| `delist_readonly_key_missing` | warning | 未找到启用的币安生产只读 Key（`category=exchange, provider=binance, environment=production, readonly=true`），币安现货下架检测跳过。 | 用 `secret open` 打开管理台「系统设置 › 密钥管理」启用或新增币安生产只读 Key，下一轮自动恢复；缺 Key 期间手工登记下架。 |
| `event_outbox_stuck` | critical | Collector 事件发件箱最老待发事件超 10 分钟未发出，或存在无法解码的死信事件。 | 查 `eventbus overview` 与 `logs query --component collector --important`；恢复 EventBus 连接或排查死信事件详情。 |
| `eventbus_consumer_failed` | critical | 连上 EventBus 后 K 线合成消费者连续 3 次创建失败（不影响下架事件发布）。 | 查 `logs query --component collector --important` 与 `eventbus streams`，核对流与角色权限。 |
| `eastmoney_cooling_down` | warning | 访问东方财富被限流后主备（`push2` 与 `push2test`）同时处于主动冷却，标的列表同步暂缓（不影响云函数 K 线采集）。 | **等待自动恢复**（首次 10m 翻倍最长 60m），切勿冷却期反复手工 `subjects sync` 或重启 Collector。 |
| `stream_heartbeat_lost` | critical | 空间有启用的推送/本地 K 线任务，但 `collector-stream` 心跳缺失或超 180 秒。 | 查交易机 `setup status --host trading`、`logs query --component collector-stream`；紧急切回 SCF 时先运行 `collector ingest-mode set --space-id <空间> --ingest scf` 预览，确认后加 `--yes` 执行切换。 |
| `stream_periods_missing` | warning | `collector-stream` 某数据集连续 3 个周期在截止时仍有失败标的（疑似下架不计）。 | 查 `logs query --component collector-stream --since 1h` 与交易所 WS 连通性，缺口由自动补采修复。 |
| `fetch_coordination_failing` | critical | 采集计划协调失败（`cloud`/`quota`/`package`/`capacity`/`preflight` 等）或对账成功距今超 15 分钟。 | `collector status --space-id <空间>` 与 `collector fetch-plan show` 看失败原因；配额满删计划外函数，缺包用 `collector function upload`。 |
| `subject_tag_unhealthy` | warning | 内置自动标的标签刷新失败、无可用采集对象或超过 3 个同步周期未刷新。 | `collector subjects status --space-id <空间>` 查原因，修复后执行 `collector subjects sync --space-id <空间> --tag-id <标签>` 立即刷新。 |
| `resample_job_stuck` | warning | K 线合成历史作业连续 5 次执行失败（多为 Storage 或元数据故障）；作业不会失败，按 1～15 分钟退避继续重试。 | `logs query --component collector --important --since 1h` 看失败原因，恢复 Storage 后作业自动续跑；任务已删除或参数无效的作业才会置为失败。 |

### 5. Factor（2 项，`attention:factor-mgr:*`）

| Kind | 级别 | 触发原因 | 排查与处理 |
| --- | :---: | --- | --- |
| `watermark_stalled` | critical | 某因子任务连续水位因缺源数据阻塞超过 30 分钟（不自动跳过）。 | `factor task status --task-id <任务ID>` 查阻塞起点，用 `collector kline check` / `backfill` 补齐缺失 K 线或确认行情源缺失。 |
| `engine_offline` | critical | 有启用的因子任务且 `factor-engine` 超过 2 分钟无心跳（告警约 3.5 分钟）。 | `factor status` 看引擎心跳，检查因子机 `setup status --host factor`、`logs query --component factor-engine` 及到控制机 `11003` 连通性。 |

### 6. Strategy（1 项，`attention:strategy:*`）

| Kind | 级别 | 触发原因 | 排查与处理 |
| --- | :---: | --- | --- |
| `param_delivery_stale` | warning | 运行中的策略实例关联了含可变成员的因子任务，但连续多期（默认 10 期）未能将下一期参数送达因子侧。 | `strategy result list --space-id <空间> --instance-id <实例ID>` 查 `params_error`，并查 `logs query --component strategy --important` 与 FactorMgr 连通性。 |

### 7. Trade（28 项，`attention:trade:*`）

所有涉及实盘恢复、撤单、平仓、划转确认的动作均须先向用户展示事实并取得明确同意（操作命令详见 [`trade.md`](trade.md)）。

| Kind | 级别 | 触发原因 | 排查与处理 |
| --- | :---: | --- | --- |
| `balance_sync_failing` | critical | 执行账户余额同步连续失败 3 次、超 15 分钟未成功或余额差异超阈值（默认 5%）。 | `trade account show` 查错误，`logs query --component trade --important` 看同步失败原因，修复网络/密钥后 `trade account sync`。 |
| `target_rejected` | critical | 策略发来的目标被 Trade 拒绝（市场不支持、标的不在允许范围、换算失败、控制模式冲突等）。 | `logs query --component trade --keyword "target" --since 1h` 与 `trade logical show` 核对成员市场、标的范围与控制模式。 |
| `auto_paused` | critical | 组合账户被系统自动暂停（外部订单/成交、逐仓持仓、保证金率风控、复查阻断项等；其余风控触发的暂停只报 `risk_limit_breached`）。 | `trade logical show` 查暂停原因；排除根因并经用户确认安全后由 `trade logical resume --yes` 恢复。组合还有未解除的风控记录时，`resume` 要带 `--risk-event-ids <全部记录 ID>`（`trade risk events --logical-account-id <组合ID> --active-only` 查）；受全部组合限制时先按 `risk_limit_breached` 一行解除全部组合记录。 |
| `target_blocked` | warning | 组合目标持续阻塞超过 1 根 K 线（资金不足、拒单、可卖量不足等）。 | `trade logical target` 看 `blocked_targets` 逐标的阻塞原因（注意 `deferred` 顺延不算阻塞）。 |
| `account_not_ready` | critical | 执行账户持续未就绪超过 2 分钟（私有流断开、待余额确认、会话启动失败等）。 | `trade account show` 看就绪原因，排查日志与交易所连通性，必要时 `trade account sync`。 |
| `target_expired` | warning | 连续 3 个目标过期时仍存在未收敛差额。 | 结合 `trade logical target`、`trade order list` 检查滑点、限流、单笔上限或流动性不足原因。 |
| `target_reversal` | warning | 同一目标、同一账户、同一标的发生反向下单（切换 1 次告警，2 次熔断跳过）。 | 查 `trade order list` 与 `logs query --component trade`，核对是否存在外部持仓变动或行情跳变。 |
| `rate_limited` | warning | 触发交易所接口限流（429/418/-1003/OKX 50011），下单或请求被本地暂缓。 | 查 `logs query --component trade --keyword "rate"`，减少高频无必要手动查询或调大 `batch_interval_seconds`。 |
| `turnover_high` | warning | 1 小时目标单成交额超过目标变化所需成交额的 1.5 倍加权益 5%。 | 查 `trade fills` 与策略结果，排查策略目标频繁抖动或参数异常。 |
| `unknown_results` | critical | 1 分钟内提交结果未知（`SUBMIT_UNKNOWN`）订单超过 5 笔。 | 排查交易机到交易所网络稳定性，`trade order list --space-id <空间> --only-open` 跟踪查单认领进度。 |
| `margin_ratio_low` | critical | 币安/OKX 生产实盘永续账户保证金率跌破阈值且保证金规则动作是 `PAUSE_REDUCE`：风控已限制开仓、暂停组合并发起 `REDUCE` 减仓。 | `trade logical show --space-id <空间>` 与 `trade actions --space-id <空间> --logical-account-id <组合ID> --action-type REDUCE` 查看减仓状态，`trade risk events --space-id <空间> --active-only` 取记录 ID；向用户汇报并待用户确认安全后再 `trade logical resume --risk-event-ids <全部 ID> --yes`。 |
| `inspection_blocked` | critical | 实盘账户每小时密钥复查发现阻断项（提现权限、双向持仓、时钟超 3s 等），已暂停所在组合。 | `trade account show` 看 `inspection` 阻断项，按提示在交易所/密钥管理修复后跑 `trade account reinspect --yes`。 |
| `inspection_failing` | warning | 实盘账户每小时密钥复查连续 6 次因网络/限流/5xx 未检测成功。 | 排查交易机网络与交易所状态，恢复后可手动 `trade account reinspect --yes` 复核。 |
| `transfer_shortfall` | warning | 币安普通账户合约钱包可划转 USDT 不足，现货买单被按比例缩小或阻塞。 | `trade logical target` 看缺口；提示用户检查合约保证金占用或补充资金。 |
| `transfer_failing` | critical | 币安普通账户钱包划转/归集连续失败，或有未结划转超过 10 分钟（按事件及状态上报）。 | `logs query --component trade --keyword "transfer" --since 24h` 查 `transfer_id`；请用户到币安核对到账后执行 `trade transfer resolve --yes`。 |
| `valuation_degraded` | warning | 受管现货/股票资产取不到新鲜报价，权益按最后已知价、最近成交价或 0 降级估算。 | `trade positions` 与 `trade holders` 核查受影响标的（多为停牌或下架残余零头），由用户决定是否在交易所处置。 |
| `flatten_orders_unsettled` | critical | 整组清仓/减仓/下架清仓收尾满 30 分钟仍有子单未能收拾（按事件上报，约 5 分钟后自动消失，**消失不代表已处理**）。 | `trade action --space-id <空间> --action-id <ID>` 看 `action.result.manual_check_order_ids`，将单号告知用户到交易所核对是否仍挂单及成交量。 |
| `release_orders_stuck` | critical | 过期目标（含停用策略关闭会话后）的限价挂单连续撤不下来超过 10 分钟。 | `trade order list --space-id <空间> --owner-type TARGET --only-open` 与 `trade account show --space-id <空间>`；通常因密钥失效或账户 `ERROR` 建不起会话，修复凭证让同步确认撤单后才消除（仅去交易所手工撤无法消本地挂单）。 |
| `orders_instrument_gone` | critical | 账户同步发现未结订单或成交缺口对应标的已下架，已按过期结束并收平缺口（约 5 分钟自动消失，需人工核对）。 | `logs query --component trade --keyword "交易关注项"` 取单号，告知用户到交易所核对实际成交。 |
| `fill_ingest_failed` | critical | 某笔交易所成交入账失败（如状态非法或超量），账户卡在同一笔并保持未就绪。 | 看告警 detail 里的订单号、成交号与原因及 `logs query --component trade --important`，由用户核对订单与成交后排查。 |
| `clock_skew` | critical | 下单或查单遇到交易所时间戳超窗（币安 -1021 / OKX 50102），订单按结果未知处理。 | 立即检查交易机 NTP 时钟同步（`host exec --host trading -- timedatectl status`），校时后约 5 分钟恢复。 |
| `isolated_position` | critical | 交易所账户存在逐仓持仓（MooX 仅支持全仓单向），已跳过投影并暂停所在组合。 | 将 detail 里的标的告知用户，请用户到交易所平掉或切回全仓后，再恢复组合。 |
| `delist_detected` | warning | Trade 收到新的下架通知且有组合持有或无法判断是否持有（约 3 分钟通知型告警）。 | `trade delist list --active-only` 查看规划的 T−24h / T−2h 清仓轮次，必要时提前人工介入。 |
| `delist_failed` | critical | 下架清仓失败/部分完成、超 30 分钟未发起、下架事件消费者停摆超 3 分钟、或下架后核对仍有残留。 | `trade delist list` 与 `trade action` 查清仓动作；消费者停摆查 `logs query --component trade --keyword "delist"` 与 EventBus；核对失败将残留标的汇报用户处置。 |
| `pair_unbalanced` | warning | 配对的两条腿没配平：一条腿 2 分钟没跟上，已把另一条腿退回并 24 小时内不加仓；或实际名义比例偏离目标超过 10%、有一条腿停牌、整对退出后还有一条腿没平掉，持续 5 分钟。 | `trade logical target` 看 `blocked_targets`，`trade order list` 查落后那条腿为什么下不了单；`trade positions` 核对两条腿。只剩单腿时请用户决定是否手工平掉。冷却 24 小时后自动恢复，重启 trade 也会清掉冷却。 |
| `rebalance_failed` | critical | 某组合的目标收敛过程本身出错（取价、下单、落库报错），下一次成功收敛或 1 小时无新失败后消除。 | `trade logical target` 与 `logs query --component trade --important` 定位报错根因。 |
| `risk_limit_breached` | critical | 组合有未解除的风控触发记录（当日亏损比例、当日亏损金额、最大回撤达到上限，或保证金率低于阈值，含只告警；已由 `margin_ratio_low` 上报的减仓记录不重复列）。 | `trade risk status --space-id <空间>` 看数值、限制开仓与清仓进度，`trade risk events --space-id <空间> --active-only` 取记录 ID；向用户汇报事实，由用户决定：策略组合确认后 `trade logical resume --risk-event-ids <全部 ID> --yes`，自主下单组合或只告警记录用 `trade risk release --event-ids <ID> --note <原因> --yes`。“清仓未完成”要到交易所核对剩余持仓。“全部组合（空间环境 结算币）”开头的条目（如“全部组合（A 股模拟盘 CNY）”、“全部组合（加密实盘 USDC）”，加密、A 股、港股、美股依次是 crypto、stockcn、stockhk、stockus）是该空间同环境同结算币分桶的合计亏损记录：`trade risk total status --space-id <空间>`、`trade risk total events --space-id <空间> --settlement-asset <结算币> --active-only` 查看，用户决定后 `trade risk total release --space-id <空间> --environment ACCOUNT_ENVIRONMENT_PRODUCTION --settlement-asset <结算币> --event-ids <ID> --note <原因> --yes` 解除（环境按条目换成 `_TESTNET`、`_PAPER`，结算币按条目填写如 `USDT`/`USDC`/`CNY`），再分别恢复各策略组合。 |
| `risk_unreadable` | critical | 开着亏损规则的组合超过 10 分钟没有新的权益数据（股票只在交易时段内），或风控设置读不出来：这期间不判断亏损（保证金规则按内置默认照常保护），读不出上限时开仓、目标换算和下单报错。“全部组合（空间环境 结算币）”开头的条目另含停更的组合：合计仍照常判断（停更的按最后一个点计入），只有全部组合设置读不出来时才不判断。 | `trade logical show` 与 `trade account show` 看同步与就绪原因，排查 `logs query --component trade --important`；设置读不出来只会在库里的内容被手工改坏时出现，这时 `trade risk settings` 读写都会报错：先清掉这一级的规则和上限（空间默认传空规则；组合单独设置再带上 `logical_account_id`），`gateway call trpc.moox.trade.TradeMgr UpdateRiskSettings --space-id <空间> --data '{"rules":[]}' --yes`，再重新设置。全部组合的设置读不出来时（`trade risk total settings show` 报错），清掉告警里那个空间、环境、结算币分桶的规则：`gateway call trpc.moox.trade.TradeMgr UpdateTotalRiskSettings --space-id <空间> --data '{"environment":"ACCOUNT_ENVIRONMENT_PRODUCTION","settlement_asset":"USDT"}' --yes`（测试网、模拟盘换成 `_TESTNET`、`_PAPER`，结算币换成告警条目的结算币），再重新设置。 |

### 8. LogCenter（2 项，`attention:logcenter:*`）

| Kind | 级别 | 触发原因 | 排查与处理 |
| --- | :---: | --- | --- |
| `write_rejected` | critical | 只剩当天的日志仍超过磁盘上限，日志中心暂停接收，期间的日志丢弃（交易、采集不受影响）；每小时检查一次，低于上限才恢复。 | `logs query --important --since 1h` 看哪个组件刷屏并先止住；要恢复接收，调大日志中心的磁盘上限（`max_disk_bytes`）或经用户同意清掉当天的分区。 |
| `merge_failing` | critical | 日志存储的后台合并连续失败 3 次以上（多为某个数据块读不出）：小文件越积越多，约半天用尽文件句柄，之后写日志、查日志都失败。 | `setup logs --host <控制机> --component logcenter` 看报错里的 part 目录；处置见 `docs/模块/日志中心.md` 已知差别第 45 条（停掉 logcenter、把读不出的 part 挪走再启动）。 |

级别的划分：数据、交易或日志已经停了是 critical；还在工作、但要留意的是 warning。代码里的声明与本表由 `packages/report` 的用例逐行核对。

---

## 判定口径与禁止事项

- **不误判休市与积累期**：Storage 主服务与视图的数据集序列只在进程整体停止上报时才判 `producer stale`，单序列休市静默不告警；数据新鲜度按交易日历判“应收最新一根是否迟到”；`warming`（数据积累中）与 `history_seeding`（历史补齐待生效）不告警。
- **不手改 `monitor.db`**：Monitor 每轮评估按当前事实重建检查，已停用或删除的对象当轮自动清除并推送恢复，没有孤儿规则表。
- **不把重启当修复**：重启 Monitor 不会消除真实告警，且启动前 3 分钟会冻结判定；重启 Storage 会造成低频视图短暂停更。
- **保密口径**：`moox.toml` 是明文可正常读取，但**严禁读取 `moox.secrets.toml`**，也不要在回复或文档里打印凭据、令牌或生产主机公网地址。
- **先重后轻**：先处理 `critical` 再处理 `warning`；拿不准是否发布/重启导致的瞬时告警时，等 1～2 个评估周期（1～2 分钟）再复查。
