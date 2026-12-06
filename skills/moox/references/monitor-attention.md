# 首页提示“N 项需要处理”的排查（Agent 用）

用户说首页提示“有问题需要处理”、监控告警、数据“长时间未更新”、某个组件或主机异常时，按这里的流程查：先取清单，再逐项判断是真问题、残留还是瞬时，
最后处理并复核。全程只读，处理动作按下面各条的说明做，破坏性运维（重置 View、清数据）另行向用户确认，见 [`cli-operations.md`](cli-operations.md)。

## 首页“需要处理”由什么组成

首页把四类问题合在一起计数：

| 来源 | 内容 | 怎么看 |
| --- | --- | --- |
| 监控告警 | Monitor 当前未恢复的告警（`alerts`） | `moox-cli doctor alerts` |
| 数据 | 告警之外仍不健康的数据集（落后、停止上报） | `moox-cli doctor alerts` |
| 策略 | 策略实例降级、目标过期等 | 控制台策略页，或 moox-cli 的策略命令 |
| 因子 | 因子任务计算降级、落后 | 控制台因子页，或 `moox-cli factor task status` |

`doctor alerts` 基于 Monitor 概览，除当前告警与数据集外，还列出不健康的业务检查、组件和主机（`business_check`、`component`、`host`）。首页直接读取的策略实例与因子任务细节仍需另外查看，报告末尾的“注”会提醒。

## 流程

1. **取清单**（只读，经 `moox.toml` 里的运维网关；Agent 不读 `moox.toml`，由 CLI 自己读取）：

   ```bash
   ./bin/moox-cli doctor alerts --format text      # 给人看
   ./bin/moox-cli doctor alerts                    # JSON，给 Agent 逐项处理
   ```

   退出码：0 没有问题，1 只有警告（降级），2 有严重问题，3 无法判断。每一项带 `source`（alert、dataset、business_check、component、host）、
   `severity`（critical、warning、info）、原因、原始信息和一条常见原因提示。`info` 只提示（例如因子“积累中”），不算故障。
   只看某个空间用 `--space-id crypto`；余额对账、交易、采集等关注项与空间无关，归在 `mooxsys` 下。
   同一类 doctor 还有 `doctor bootstrap`（安装后自检：核对本机/SSH 事实与 Monitor 总览中的上报、就绪与严重告警），
   清单里查不出原因时再用它。

2. **判断每一项是真问题、残留还是瞬时**，对照下面的“常见原因与处理”。先看起始时间：几分钟内的多半是重启或发布造成的瞬时现象。

3. **需要更深一层时**，用只读的数据库检查（经 SSH 公钥；`--host` 给控制机的 SSH 目标，取 `moox.toml` 里控制机的 SSH 用户与地址）：

   ```bash
   skills/moox/scripts/monitor-db-check.sh --host <用户>@<控制机地址>
   ```

   它列出：未恢复的告警状态和各自最近一次检查结果、检查概况、失效但还没被清理的自动检查、没有检查的孤儿默认规则、
   静默超过 2 分钟的视图序列、清理定时器的日志。契约测试是 `skills/moox/scripts/test-monitor-db-check.sh`。

4. **处理后复核**：重新跑 `doctor alerts`，预期退出码 0。残留项要说明等多久会自愈（见下），不要用重启组件去“催”。

## 常见原因与处理

先看 `alerts`（当前告警）；`incidents`（最近 48 小时的告警经过）里没有恢复记录的条目不一定还在告警，要看它的 `active` 字段，
不要把历史当成现状。

| 现象 | 原因 | 处理 |
| --- | --- | --- |
| 已停用的策略实例、已删除的视图或数据集还留着告警，或显示“数据生产端长时间未更新”（`producer stale`） | 指标与自动检查可能在下一次上报、评估或清理前仍保留；已停用的策略实例可以用 `strategy instance delete` 删除 | 已自动处理，等即可：新版 Storage（进程重启后生效）删除 View 后不再导出它的水位指标；Monitor 对指向已删除数据集的视图序列不显示（Storage 读取失败时按“还在”处理）；Monitor 的检查由每轮评估按事实生成，对象不再存在时检查当轮删除（在告警的推一条“已恢复”）；上报方停止上报期间它的检查保持原状态，以组件“停止上报”告警为准。**不要手改 `monitor.db`**（没有规则表，也没有要手工清理的残留） |
| Storage 或视图的数据集报 `producer stale` | Storage 主服务或视图进程整体停止上报（只有进程停了才报；进程在、数据集只是没有新提交时不报，由数据新鲜度判断） | 看 `setup status`、`monitor hosts` 确认 storage-primary / storage-view 是否在运行，按组件故障处理 |
| 重启或发布期间，采集、采集计划、“采集任务清单控制面数据过期”、某组件探针失败 | 依赖的服务重启或发布中，暂时不可用；Monitor 评估时读不到 | 几分钟内自愈，等 2～3 个评估周期（约 1～3 分钟）再看；不要因此去重启别的组件 |
| 主机“失联”（检查 ID 以 `presence` 结尾）或“host-agent 停止上报”（检查 ID 以 `agent` 结尾） | 主机采集代理超过 3 分钟没上报；主机网关也停报时判整机失联，网关仍在上报时判 HostAgent 停报。Monitor 刚启动的 3 分钟内不判定；除控制机外的主机同时失联、它们上面的组件同时停止上报，多半是控制机的主机网关停了（非控制机的上报都要经过它） | 看当前 `alerts`；只在 `incidents` 里出现的是历史。持续存在时按原因检查主机、host-agent 和主机网关（先看 `host-gateway（control）` 那一条） |
| “策略参数投递滞后”（`attention:strategy:param_delivery_stale`）告警 | 策略上报的关注项列出了实例：实例在运行、任务有可变成员，但连续多期（默认 10）结果都没有把下一期参数送达因子侧 | 看对应策略实例的结果里 `c_params_error` 与 FactorMgr 是否可达、参数提交是否被拒绝；规则见 [`docs/模块/因子.md`](../../../docs/模块/因子.md) 第 11 节 |
| 新建的因子任务一直没有结果 | 引擎在计算前检查每个任务：窗口没载入完、本地序列不足最长回看（可变成员按参数上限）、变更日志断档等检查不过时不计算；窗口载入后自动开始，不需要命令 | 不是故障：看 `factor task status --task-id <任务>` 给出的没通过项和处理办法，需要时导入历史（见初始数据导入） |
| 交易关注项（检查 ID 形如 `attention:trade:*`）：目标被拒绝（`target_rejected`）、组合账户自动暂停（`auto_paused`）、目标持续阻塞（`target_blocked`）、执行账户持续未就绪（`account_not_ready`）、目标连续过期（`target_expired`）、同一目标内反向下单（`target_reversal`）、接口限流（`rate_limited`）、成交额异常偏高（`turnover_high`）、下单结果未知偏多（`unknown_results`）、合约保证金率过低（`margin_ratio_low`）、密钥检测发现阻断项（`inspection_blocked`）、密钥检测连续失败（`inspection_failing`）、合约钱包可划转资金不足（`transfer_shortfall`）、钱包划转或归集出问题（`transfer_failing`）、估值降级（有持仓取不到价）（`valuation_degraded`）、清仓结束时有子单没收拾掉，需人工核对（`flatten_orders_unsettled`）、过期目标的挂单持续撤不下来（`release_orders_stuck`）、标的已下架的订单需人工核对成交（`orders_instrument_gone`）、本机时钟与交易所相差过大（`clock_skew`）、交易所账户里有逐仓持仓（`isolated_position`）、成交没能记进账本，账户卡在同一笔（`fill_ingest_failed`）、调仓运行失败（`rebalance_failed`） | Trade 每 30 秒按库里的状态和近期记录重新计算并上报 `moox_attention_active`。`rebalance_failed` 表示某个组合的目标收敛（调仓）运行出错：detail 写组合名、首次失败时刻与原因，下一次收敛跑完即消除；组合暂停、目标被删不算失败，会就地清掉记录；会话授权变化（策略停用释放会话）这一次没判出结果，记录原样留着；最后一次失败之后 1 小时没有新的失败也自动消失。`margin_ratio_low` 表示币安或 OKX 生产环境的实盘永续账户保证金率跌破阈值，风控已暂停组合并按比例减仓（同时会有 `auto_paused`），持续到用户恢复为止；账户类型还没检测写入的实盘永续账户不监控，只在日志里提示一次（模拟盘、测试网不监控）。`valuation_degraded` 表示受管资产取不到价（标的已下架、状态不可交易、交易所确认标的不存在，或暂时取价失败但有最后已知价），权益按最后已知价计、没有就按 0 计，不阻断权益采样和组合交易；detail 只带账户和资产。`transfer_failing` 的 detail 是固定文字，划转编号和金额只在 Trade 日志正文里。`flatten_orders_unsettled` 表示整组清仓、减仓或下架清仓结束时有子单没收拾掉（收尾满 30 分钟仍解析不出结果或一直读写不了子单，或交易所确认标的已不存在），动作已照常结束。`release_orders_stuck` 表示过期目标（含停用策略后关闭会话缩短了有效期的目标）的挂单连续撤不下来超过 10 分钟（多半是执行账户的会话一直建不起来或凭证失效），Trade 执行器的过期路径仍在每 5 秒重试；失败期间每次重试都刷新，由账户同步确认撤单结果后才消失，目标被新会话的目标取代后约 5 分钟消失。到交易所手工撤单只能防止成交，本地订单仍是挂单，关注项不会因此消失。`orders_instrument_gone` 表示账户同步发现订单的标的已下架、交易所查不到：未结束的单已按过期结束并释放资金预留；累计成交领先已入账成交明细的单（含已结束的单）成交明细已经拉不到，缺口按已入账值收掉；持仓、余额以交易所同步为准。`flatten_orders_unsettled`、`orders_instrument_gone` 两项按事件上报，约 5 分钟后自动消失，告警消失不代表已处理。`clock_skew` 表示下单或查询遇到时间戳超窗（币安 -1021、OKX 50102），订单按结果未知处理；按事件上报，约 5 分钟后自动消失。`isolated_position` 表示交易所账户里有逐仓持仓（moox 只支持全仓单向）：该持仓不入投影，所在组合已暂停（原因里有标的），按事件上报，逐仓持仓平掉后约 5 分钟自动消失 | `moox-cli trade logical show --space-id <空间> --logical-account-id <ID>` 看暂停原因，`trade actions --space-id <空间> --logical-account-id <ID> --action-type REDUCE` 看减仓结果；Agent 不恢复组合：把读数和减仓结果告诉用户，由用户确认安全后在管理台手动恢复。`valuation_degraded`：用 `trade positions` 看这个账户的资产，`trade holders` 看是否是下架标的的零头，把情况告诉用户，由用户决定是否在交易所处理这些资产；Agent 不代为卖出。`transfer_failing` 处理见 [`api-recipes.md`](api-recipes.md) 的“人工结束钱包划转记录”。`flatten_orders_unsettled`：detail 里有组合和动作号，用 `trade action --space-id <空间> --action-id <动作号>` 看结果里的 `manual_check_child_order_ids`，Trade 日志（`setup logs --host <Trade 所在主机> --component trade --lines 2000` 搜“交易关注项”）里也有单号。`orders_instrument_gone`：标的下架后交易所已查不到这些单，Trade 把未结束的按过期结束（原因写明“需人工核对”）、把成交缺口按已入账值收掉（详情写着“成交明细缺失”），持仓、余额以交易所同步为准；在 Trade 日志里搜“交易关注项”拿到单号，告诉用户到交易所核对这些单的实际成交。`release_orders_stuck`：在 Trade 日志里搜“交易关注项”看失败原因，用 `trade order list --space-id <空间> --logical-account-id <ID> --owner-type TARGET --only-open` 找这个组合还没结束的目标单，用 `trade account show` 看执行账户的状态和就绪原因，把情况告诉用户：要恢复凭证，或让执行账户的会话建起来，由账户同步确认撤单结果后关注项才会消失；用户到交易所手工撤单只能防止成交，关注项不会因此消失；Agent 不代为撤单。`flatten_orders_unsettled`、`orders_instrument_gone` 两项都把单号告诉用户，请用户到交易所核对这些单是否还挂着、成交了多少，Agent 不代为撤单或下单。`clock_skew`：请用户检查 Trade 所在主机的 NTP 校时，Agent 不改主机时间设置。`fill_ingest_failed`：detail 里有订单号和原因，把情况告诉用户核对订单与成交，Agent 不改订单状态。`isolated_position`：把标的告诉用户，请用户到交易所平掉逐仓持仓或改成全仓，Agent 不代为平仓；组合由用户确认后手动恢复。`rebalance_failed`：detail 里有组合名和首次失败的原因，用 `trade logical target --space-id <空间> --logical-account-id <ID>` 看当前目标，在 Trade 日志里按组合搜收敛失败的完整报错；取价、交易所接口一类的临时失败下一次收敛就会消除。其余各项按 detail 里的组合和原因查对应的目标、账户与订单（`trade logical target`、`trade account show`、`trade order list`） |
| 下架处理关注项（检查 ID `attention:trade:delist_detected`、`attention:trade:delist_failed`） | Trade 收到新的下架记录时，有组合持有或有账户没能判断是否持有，报 `delist_detected`（约 3 分钟，相当于一条通知）。`delist_failed` 有四种情况：进行中的下架记录当前轮有清仓动作失败或只平了一部分；当前轮有组合 30 分钟还没能发起清仓（组合一直忙，或组合里没有这个交易所的成员、成员标的表里解析不到）；下架事件消费者 3 分钟以上没在运行（只在启用 EventBus 时）；核对失败（下架后仍有持有或有账户没能判断）的记录在结束后 24 小时内 | `moox-cli trade delist list --active-only` 看进行中的记录、各轮各组合的动作号与状态，`trade action --space-id <空间> --action-id <动作号>` 看清仓结果。失败的清仓 Trade 会每 10 分钟用同一个动作号自动重发、到下一轮再规划，不用手工处理；核对失败是终态，把记录的结果（仍持有的组合、零头、没能判断的账户）告诉用户，由用户决定是否在交易所处理，Agent 不代为卖出。消费者没运行时看 Trade 日志里的“trade delist consumer”，多半是 EventBus 连不上或凭据权限不对 |
| Collector 关注项（检查 ID 形如 `attention:collector:*`）：`delist_source_failed`、`delist_readonly_key_missing`、`event_outbox_stuck`、`eventbus_consumer_failed`、`eastmoney_cooling_down`、`subject_tag_unhealthy` | `subject_tag_unhealthy` 是内置标的标签（种子导入的 `binance_spot`、`cn_hs300`、`hk_hsi` 等）的巡检：每分钟同步一轮之后按最近一次结果上报，detail 按问题归类列出标签（最近一次刷新失败、标签下没有可用的采集对象、上次刷新距今超过 3 个同步周期）。人工建的标签不巡检。Collector 的下架检测每 10 分钟轮询币安现货下架计划、币安 U 本位合约信息、OKX 现货与永续的产品信息，上报 `moox_attention_active`。某个来源连续失败 3 次是 `delist_source_failed`（多半是出口代理、域名白名单或交易所接口变动）；同一个 `delist_source_failed` 也在来源返回的条目被校验拒绝时出现（detail 写着“有下架条目被校验拒绝、没有发布（可能漏报）”：交易所、市场不对，或代码带冒号等，这些条目没有发布，等于漏报；代码大小写不同不算，会自动统一成大写）；读不到币安只读 Key 是 `delist_readonly_key_missing`（只算 warning，业务检查显示“需关注”，不挡 `setup verify`），币安现货来源本轮跳过，下一轮继续尝试；没配交易机时 Collector 的 `delist.auto_detect` 为 false，不轮询这些来源，也就没有这两项 | 先看 Collector 日志里的“下架检测来源”；缺只读 Key 分两种情况，和用户确认后在管理台「系统设置 › 密钥管理」处理：已有但被禁用的，请用户启用；还没有（或已删除）的，请用户新增一把类别为“交易所”、厂商 `binance`、环境“生产”、勾选“只读”的密钥（按属性自动识别，不依赖固定 ID）。补上或启用后下一轮轮询自动恢复；缺 Key 期间现货下架只能用 `moox-cli collector delist register` 或管理台“交易管理 › 下架名单”页的“手工登记下架”手工登记（登记后到 T−24h 会自动卖出策略持有的仓位；`--yes` 前向用户确认标的和下架时间；演练用 `--paper-only`）。detail 写着“被校验拒绝”时：在 Collector 日志里搜“登记下架通知”的 ERROR，里面有被拒条目的交易所、市场、代码和原因；漏掉的下架用 `collector delist register` 手工登记补上（同样先向用户确认标的和下架时间），再检查来源（接口返回是否变了），来源恢复正常后下一轮告警自动消失。`event_outbox_stuck` 是发件箱最老的事件超过 10 分钟没发布出去（EventBus 连不上或发布被拒），或有无法解码的事件被搁置成死信（detail 里写明条数）：先查 EventBus 是否可达、Collector 日志，死信需要人工看是哪条事件；`eventbus_consumer_failed` 是连上 EventBus 后 K 线合成的消费者连续 3 次创建失败，不影响下架事件发布，看日志里的失败原因（多为流或权限没配好）。`eastmoney_cooling_down` 是 Collector 访问东方财富被限流后，push2 与 push2test 都在主动冷却（连续 5 次传输层失败、或一次 429、403 触发；只算 warning，云函数采集不受影响，标的列表同步真的暂缓；push2 单独冷却时回退 push2test，同步照常，不上报）：什么都不用做，等冷却结束（首次 10 分钟，翻倍，最长 60 分钟）下一次同步探测成功就自动恢复，备用域名已自动换用；不要在冷却期间反复手工同步，也不要重启 Collector；绝不在生产主机上跑没有上限的临时脚本访问东方财富（实测用临时云函数并设请求总数上限，或写进 Collector 复用限流器）；细节见 `docs/模块/采集.md` 第 6a 节。`subject_tag_unhealthy`：用 `moox-cli collector subjects status --space-id <空间>` 看各标签最近一次同步的状态与失败原因、`collector subjects sync --space-id <空间> --tag-id <标签>` 手工同步一次（同步完关注项立即刷新）；刷新失败多半是行情源不可达或被限流，先看 Collector 日志里这个标签的同步错误 |
| 数据落后（`late_confirmed`、`success stale`、`run stale`） | 生产链路真的慢了：Collector、Storage Primary、View、Factor 之一 | 按 [`view-catchup.md`](view-catchup.md) 分别量 Primary、View、Factor 三段，再决定补算或修复 |
| 组件“从未收到监控上报”“监控上报已中断” | 进程没起，或上报经网关调不通 Monitor 的 `ReportMetrics`（本机或控制机的主机网关没起、组件不在服务目录里这个方法的调用方名单上） | `moox-cli setup status --host <主机>` 看进程与就绪，`setup logs --host <主机> --component <组件> --journal` 看启动失败的原因；进程在跑时在组件日志里搜 `metrics snapshot report failed` 看上报失败的原因 |

## 判定口径（给判断“是不是误报”用）

- Monitor 对一个指标序列 2 分钟没收到就算“停止上报”；Storage 主服务与视图的数据集序列例外，只在上报进程整体停止时才算（它们只在有提交时刷新，休市时可以静默几小时）。
- 数据新鲜度看“应收的最新一根 K 线晚于允许迟到仍没到”，不看“最近有没有上报”；“积累中”（`warming`）显示降级但不是故障，不告警。
- 概览里的主机地址等环境信息不要写进回复或文档；`doctor alerts` 的输出本身不含主机地址。

## 不要做

- 不要手改 `monitor.db`（检查由评估生成、不再产出时当轮删除，没有告警规则表）。
- 不要把重启当修复手段：重启 Monitor 不会清告警，重启 Storage 会让低频视图空窗。要重启先说明影响并取得用户同意，按 [`source-deploy.md`](source-deploy.md) 的流程。
- 不要打印凭据、令牌或主机地址；不要读取 `moox.toml`。
- 清单里的 critical 先于 warning 处理；拿不准是真故障还是瞬时的，先等一两个评估周期再复查，不要连续动手。
