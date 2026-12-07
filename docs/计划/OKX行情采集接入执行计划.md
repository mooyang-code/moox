# OKX 行情采集接入执行计划

- 日期：2026-12-05
- 状态：v5（吸收第一轮独立审查、agy 审查与改动章节复审；用户已授权：计划对齐后直接编码，每阶段新 Agent 与 agy 并行审查，最后总审查后发布生产验证）
- 基线：`main` `730ee6143`
- 范围：`modules/collector`（Collector、collector-stream、云函数代码包），管理台运行状态页测试样例，文档 `docs/模块/采集.md`、`docs/部署与运维.md`、`skills/moox`
- 约束：遵循 `AGENTS.md`（无需兼容历史、设计合理性优先）；单用户、不过度设计；小问题写进“已知差别”，不为它加状态、开关和分支。

---

## 1. 已定事项（2026-12-05 讨论，用户同意全部默认做法）

1. **定位**：OKX 是独立的行情来源。单独建标签（`sync.source=okx`）、任务和数据集，序列标签 `venue:okx|market:<品种>|source:<source_id>`。不做币安的备用来源，也不和币安写进同一个数据集。用途：在 OKX 账户上下单的策略用 OKX 自己的价格算因子。
2. **范围**：USDT 现货 + USDT 线性永续。标签默认只留加密货币：剔除股票、商品、外汇、债券永续和稳定币。
3. **采集方式**：与币安一样支持 stream、scf、local 三种，默认 stream（WS 推送）。补数据沿用 crypto 现有规则：首次补历史走补采函数（crypto 配了首尔、东京这类直达存储机的地域时），没配时退回交易机本地执行端；平时的缺口补采与强制重拉按任务采集方式走（stream 任务走交易机本地执行端，scf 任务走补采函数）。
   - 12-05 用户补充：OKX 可能用云函数补数据；新项目不考虑兼容与改动代价，一切以合理性为准。据此去掉“同一空间每个品种只能有一个市场”的限制，云函数（定时函数、补采函数、补采名额与冷却）也按“数据源-品种”区分（4.7）。
4. **频率**：用到哪个就订哪个，和币安一样直接订阅（不只订 1m 再本地合成）。
5. **不内置**：全新安装不建 OKX 标签和任务，只提供能力；补历史深度按数据集保留期。
6. **已知差别**（见第 6 节）整体认可：`trade_num` 留空、不订产品状态推送、不处理 64008 升级通知、资金费率第二期、千倍币标的 ID 两边对不上、没有 8h。

## 2. OKX 接口事实（官方文档 2026-12-05 逐节读取 + 实测）

### 2.1 WebSocket

| 项 | 内容 | 出处 |
|---|---|---|
| 地址 | K 线频道在 `wss://ws.okx.com/ws/v5/business`；`funding-rate`、`instruments` 频道在 `/ws/v5/public`（不同地址，不能同连）。端口用 443，8443 即将停用（在 8443 上建连会收到 `notice` 64010） | Overview › Production Trading Services、WS / Candlesticks channel |
| 建连 | 每 IP 每秒 3 次 | Overview › WebSocket › Connect |
| 订阅次数 | 每条连接 subscribe/unsubscribe/login 合计每小时 480 次 | 同上 |
| 报文大小 | 一条订阅报文的 args 总长不超过 64 KB；文档没写单连接流数上限 | Overview › Subscribe |
| 保活 | 连接后 30 秒内没订阅、或 30 秒没有推送就断开；客户端在 N<30 秒没收到消息时发文本 `ping`，收文本 `pong`（不是 JSON） | Connect |
| 升级通知 | 服务升级前 60 秒推 `{"event":"notice","code":"64008",...}` | Overview › Notification |
| 订阅报文 | `{"id":"1","op":"subscribe","args":[{"channel":"candle1m","instId":"BTC-USDT"}]}`；`id` 是 1～32 位字母数字字符串 | Subscribe |
| 回执 | 成功 `{"id":"1","event":"subscribe","arg":{...},"connId":"..."}`；失败 `{"id":"1","event":"error","code":"60018","msg":"...instId:XXX doesn't exist..."}`，**不带 arg** | Candlesticks channel；实测 |
| 推送 | `{"arg":{"channel":"candle1m","instId":"BTC-USDT"},"data":[[ts,o,h,l,c,vol,volCcy,volCcyQuote,confirm]]}`，`ts` 是开盘时间（毫秒），`confirm` 1 为已定稿；“最快 1 秒推一次” | Candlesticks channel |
| 频道名 | `candle1m/3m/5m/15m/30m/1H/2H/4H`；6H 及以上默认按 UTC+8 对齐，要用 `candle6Hutc/12Hutc/1Dutc/1Wutc/1Mutc`；大小写敏感；没有 8h | 同上；实测 `candle1h` 被拒 |
| 量的单位 | 现货 `vol`=基础币、`volCcy`=计价币；永续 `vol`=**张数**、`volCcy`=基础币；`volCcyQuote` 都是计价币（USDT） | 同上 |
| 没有的字段 | 成交笔数、主动买量、收盘时间 | 同上 |

### 2.2 REST（域名 `https://openapi.okx.com`，交易模块与出口代理白名单已在用）

| 接口 | 要点 |
|---|---|
| `GET /api/v5/market/candles` | 只能取最近 1440 根；`limit` 最大 300、默认 100；新到旧；`after`=早于该 ts、`before`=晚于该 ts；每 IP 2 秒 40 次；当前这根可能未定稿（`confirm=0`）；无成交时开高低收取上一根收盘价 |
| `GET /api/v5/market/history-candles` | 多年历史（实测 5m 可回到 1000 天前）；`limit` 最大 300（12-05 实测 `limit=300` 返回 300 根；交易模块 `exchange/okx/kline.go` 注释写的 100 已过时）；每 IP 2 秒 20 次 |
| `GET /api/v5/public/instruments?instType=SPOT\|SWAP` | 每 IP+品种 2 秒 20 次。现货有 `baseCcy`/`quoteCcy`；**永续这两个字段为空**，基础币取 `ctValCcy`、结算币取 `settleCcy`（`uly` 形如 `BTC-USDT`）；`ctType` linear/inverse；`state` live/suspend/rebase/post_only/preopen/test；`expTime` 在下架公告发布后填上（现货、永续都适用）；`instCategory` 1 加密、3 股票、4 商品、5 外汇、6 债券；现货 `groupId=17` 是稳定币组；下架后产品从列表消失 |
| `GET /api/v5/public/funding-rate-history` | 只有近 3 个月（实测最早 2026-09-02）；`fundingRate` 是预测值、`realizedRate` 是实际值；每 IP+instId 2 秒 10 次（第二期用） |
| 限速 | 触发后返回错误码 50011（公共接口按 IP 计） |

### 2.3 实测（2026-12-05，本机经代理；交易机见 2.4）

- **每根都有且只有一次 `confirm=1`，之后不再改**；**没有成交的分钟也推**（成交量为 0 的平盘根），冷门币不会因无成交缺数。
- 每条连接 500 多个流时推送积压（延迟每分钟涨约 30 秒）；**每条连接 100 个流无积压**。
- 全部 USDT 现货 + 永续（1042 个流）只订 1m：约 37 KB/s、252 条/秒。
- `confirm=1` 相对收盘：p50 1.3～1.6 秒，p90 2.5～3.1 秒，p99 约 4 秒，最大 5 秒。
- 一条报文订 N 个流回 N 条同 id 回执；无效标的只拒它自己。**每条报文只订 1 个流**、每秒 25 条连发 100 条：100 条全部成功、全部有数据、未被断开。
- 产品数（2026-12-05）：USDT 现货 live 498；USDT 线性永续 live 559，其中股票 247、商品 9、加密约 290。和币安永续同名（按基础币）258 个，只在 OKX 的约 30 个（含 PEPE 这类在币安叫 1000PEPE 的）。
- 交易机（香港）到 `openapi.okx.com`、`ws.okx.com`（Cloudflare）建连约 3 毫秒。

### 2.4 交易机实测

2026-12-05 23:52～23:56 CST，交易机上用交叉编译的一次性 Go 程序（跑完即删），订加密货币 USDT 线性永续 288 个的 `candle1m`，每连接 100 个流、每条报文 1 个流：

| 周期 | 应到 | `confirm=1` 到齐 | 相对收盘 p50 | p90 | p99 | 最大 |
|---|---|---|---|---|---|---|
| 15:53Z | 288 | 288 | 0.76 秒 | 1.16 秒 | 1.38 秒 | 1.41 秒 |
| 15:54Z | 288 | 288 | 0.72 秒 | 1.20 秒 | 1.42 秒 | 1.46 秒 |

“最大”列就是每期最后一根的到达时间（推送侧 `PeriodStat.LastArrival` 的口径）：两期分别 1.41、1.46 秒，加提交预留 1 秒也远早于 1m 截止（收盘后 5 秒）。样本只有 2 期、不跨整点，上线后按阶段 F 补看一天。

下行约 20 KB/s（30591 条消息 / 约 4 分钟）。本机经代理测到的 1.3～5 秒主要是代理带来的，以交易机为准。

## 3. 现状：代码里“每个品种只有一家交易所”与写死币安的地方

crypto 没有路由文件，K 线来源就是标签的 `sync.source`，序列标签按来源生成，所以“OKX 独立数据集”在 Collector 的计划与写入层面是现成的。但下列地方要改，否则 OKX 会订错符号、被误判退市，或者和币安互相覆盖：

| # | 位置 | 问题 |
|---|---|---|
| P1 | `markets/crypto/rules.go` `ParseSubject`；`marketfetch.ProviderSymbol`、`DefaultProviderSymbol`、`parseSubject`；`marketwiring.ResolveSymbol`（不看 provider）；调用点 `kline_pipeline.go:162`、`kline_committer.go:117`、`fetchplan/plan_desired.go:264`、`stream/runtime.go:274-290`、`stream/gate.go:225,314` | 符号换算只按市场，crypto 一律得到币安写法 `BTCUSDT` |
| P2 | `fetchplan/task_groups.go:211`（`pair != external` 进 `Pairs`） | 标的属性 `pair` 是空间共享的（币安永续写入），会被当成 OKX 的订阅符号 |
| P3 | `fetchplan/plan_desired.go:313,359` `PlanItemName(executor, space, marketType)`；`fetchplan/stream_plan.go:45` `StreamPlanItem.Market` | 推送、本地执行端的计划项只按品种命名、下发的 `Market` 只有品种，币安永续与 OKX 永续撞名，后者覆盖前者 |
| P4 | `stream/runtime.go:123`、`localexec/scheduler.go:33` | collector-stream 运行时和本地执行端按品种做键，同上互相覆盖 |
| P5 | `stream/gate.go`、`stream/metrics.go`、`stream/delist.go`、`rpc/stream_collector.go` | 指标标签、周期统计、疑似下架、连接状态的 `market` 只有品种；疑似下架回到 Collector 后按品种同步标签、检测交易状态 |
| P12 | `fetchplan/plan_desired.go:127,216-224`、`plan_backfill_func.go:27`、`plan_cloud.go:321-388`、`klinecheck/backfill.go:259`、`klinecheck/function_cooldown.go` | 云函数一侧的“市场”只有品种：定时函数名 `PlanFunctionName(space, marketType, region, i)`、补采函数名 `BackfillFunctionName(space, marketType, region)`、函数归属匹配、补采名额与冷却的键 `space\|marketType\|region` 都不含数据源。为了不让两家算出同名函数，`plan_desired.go:216` 要求同一空间品种唯一，而且**不分执行端**——OKX 永续一建，整个空间的计划就报 `market type %s is used by more than one market`（币安的计划也不再更新）。即使只共用补采函数，冷却也会串：OKX 拒绝首尔出口时，币安在首尔的补采被一起冷却 |
| P13 | `rpc/service.go:1097` `fieldOffers.Find(space, market, field)`；`marketwiring/fields.go:32-41` `bindFields`；`marketdata/fields.go:169` `FieldSources` | 附加字段来源只按（市场，品种）匹配：OKX 永续任务能选上币安的资金费率，补采时拿 `BTC-USDT-SWAP` 去查币安，推送侧 `FundingCacheForMarket` 对 okx 返回 nil、每期都不提交 |
| P14 | `stream/manager.go:442-445` `sync`；`stream/runtime.go:94,376`、`manager.go:167` | 运行时每 10 秒 `Apply` 一次并无条件唤醒每个分片，`sync` 把不在 `subscribed` 里的流（含被拒的）全部重订。币安对不存在的流也回成功，从没触发；OKX 回 60018，一个被拒的流每小时重订 360 次，同一连接上有 2 个就超过每小时 480 次的额度。`conn.go:250` 注释“下次重连时重试”与实现不符 |
| P15 | `sources/binance/marketdata_adapter.go:110-128`、`marketdata/feed_guard.go:455-472`、`localexec/executor.go:18` | REST 限速是“随请求下发的值优先”（crypto 默认 RPS 50），限流器在每次调用新建的 `Router` 里，本地执行端并发 4，实际上限是 4 × 单实例速率；币安靠进程级的 `defaultWeightGovernor` 兜住，OKX 照搬适配器写法就没有进程级限速 |
| P6 | `tradingstatus/runner.go:136` `runJob` | 只按空间 + 品种挑标签，币安的检测会拿币安列表判 OKX 标签成员 |
| P7 | `markets/config.go` 的 `trading_status` 校验、`bootstrap/subject_sync.go` `newTradingStatusRunner` | 来源只允许 tencent、binance |
| P8 | `subjectsync/tag_runner.go:335,359`、`tradingstatus/sources.go:125`、`marketdata.BinanceTrading` | “正常交易”写死币安原始值 `TRADING` |
| P9 | `marketfetch/kline_committer.go:293-295` | 现货、永续的行一律写 `trade_num`，OKX 没有这个值 |
| P10 | `bootstrap/subject_sync.go:71` `CategoryListers` | 产品分类只登记了币安 |
| P11 | `config/stream` 推送截止默认 1m 5 秒、1h 8 秒（`bootstrap/config.go:148`），提交预留 1 秒 | 交易机实测 OKX 每期最后一根最晚 1.46 秒到，现有截止够用，不改（见 2.4、4.6） |

（表按发现顺序编号，P12～P15 是第一轮审查补的。）

不需要改的：没有只按 `source_id` 做键的地方（OKX 的 `spot_http`/`swap_http` 与币安同名也不会撞：`stream.ProvidersFrom` 按 provider 取，`runtime.newMarket` 同时比对 provider 与 source_id，`Catalog.Lookup` 带 provider，数据源配置按 provider 文件名加载）、stream 框架的连接层（一条报文一个流时回执按 id 对应、文本 ping 保活、建连限额、先建新连接收到数据再关旧连接的轮换都与 OKX 兼容，只改 P14 一处）、`trade_num` 留空的下游（Storage 行允许缺列，`seriessync/convert.go:102` 空值当 Null）、DNS 预热（从目录自动收集地址）、出口代理白名单（已含 `openapi.okx.com`）、Storage 应用标签快照（只新建不存在的标的，不改已有属性，OKX 同步不会抹掉币安写的 `pair`）、合成任务（`resample` 已允许源行缺 `trade_num`）、下架检测（已轮询 OKX 永续 `expTime`）。

## 4. 设计

### 4.1 符号换算按“市场 + 数据源”（P1、P2）

- `markets` 增加可选接口（例如 `VenueSymbolRules`）：`ProviderCode(provider, instrumentType, subjectID) (string, error)`。crypto 规则实现它：`binance` 给 `BTCUSDT`；`okx` 现货给 `BTC-USDT`、永续给 `BTC-USDT-SWAP`；其他数据源报 `ErrUnsupportedSymbol`。股票市场不实现，照旧用 `ParseSubject`。
- `marketfetch.ProviderSymbol(market, subjectID)` 用 `market.Provider` 走上面的接口；`DefaultProviderSymbol`、`parseSubject` 增加 provider 参数；`kline_pipeline` 的 provider 取本批计划市场的 `Provider`（crypto 不是按路由分配，链上只有这一家）。上表 P1 的调用点全部走这一个入口，不在数据源包里另写反向解析。
- `pair` 只对币安生效：`taskGroupsForRoute` 只在 provider 为 `binance` 时读取标的的 `pair`；OKX 的标的快照不填 `Pair`。

### 4.2 市场统一按“数据源 + 品种”区分（P3～P5；云函数见 4.7）

- 引入“行情市场键” `<provider>-<marketType>`（如 `binance-swap`、`okx-swap`）。不用 `/`：市场键会进入本地执行端的追踪号与 `FunctionName`（`localexec/scheduler.go:74,78`，即 Storage 写入来源），用和其他名字一样的 `-`。生成与拆解各只有一个函数（`marketfetch.MarketKey(provider, marketType)`、`ParseMarketKey`），品种不含 `-`，按最后一个 `-` 拆。
- 计划项名改为 `<执行端>-<空间>-<provider>-<marketType>`（如 `stream-crypto-okx-swap`）；`StreamPlanItem.Market` 下发市场键。没有兼容负担，发布时计划整体换名一次（过渡见阶段 F）。
- collector-stream 运行时、本地执行端按市场键做键；`Gate`、指标的 `market` 标签、周期统计、连接状态、疑似下架上报一律用市场键。
- Collector 收到疑似下架时把市场键拆成 provider 与品种：`subjectsync.Filter` 增加 `Source`，`TradingStatusRunner.Run` 增加 source 参数，只同步、只检测这一家的标签。
- 管理台运行状态页的“市场”列显示市场键，按需加宽列；不另做映射。
- 市场键是采集“市场”的唯一身份：推送、本地执行端、云函数（4.7）、指标、状态都用它。股票市场的 provider 是标签的 `sync.source`（如 `eastmoney-equity`），K 线实际来源仍由路由按标的分配，不受影响。

### 4.3 交易状态与标签同步（P6～P8）

- `marketdata.BinanceTrading` 改名为统一的“正常交易”值（如 `marketdata.InstrumentTrading = "TRADING"`）：币安原值就是它；OKX 适配器把 `live` 写成它，其余状态保留原值（`suspend`、`rebase`、`post_only`；`preopen`、`test` 在快照里就排除了，见 4.4 第 4 条）。`tag_runner.keepTradable` 与币安判定改用新常量，逻辑不变。
- `TradingStatusJob` 增加 `tag_source`：为空表示不按来源筛（股票：标签来源是 eastmoney、cnbc 等，检测统一用腾讯）；crypto 的任务写 `binance` 或 `okx`，`runJob` 只挑 `sync.source` 等于它的标签。
- 新增 `tradingstatus.OKXSource`（只用标的同步的 OKX 产品列表，不另调接口）：`live` 记交易；其余状态（`suspend`、`rebase`、`post_only` 及以后出现的新值）记停牌；列表里没有的保留原值，由标签同步移出（与币安一致）。不按 `expTime` 判退市：`marketdata.Instrument` 没有这个字段，OKX 产品到期后直接从列表消失，到期前的“计划下架”走下架公告检测（下一条）。
- 下架公告检测（`tradingstatus/delist`）现在只轮询 OKX 永续的 `expTime`，补一个 OKX 现货（`instType=SPOT`，同一个解析函数，`Market` 记现货），让交易模块也能收到 OKX 现货的计划下架事件。
- `market.yaml` 的 `trading_status` 加两行：`{market_type: spot, source: okx, cron: "27 * * * *", timezone: UTC}`、`swap` 同；与币安的第 25 分错开。跟随 `delist.auto_detect` 开关（同样经出口代理）。

### 4.4 `sources/okx` 包（结构照搬 `sources/binance`）

1. **适配器**：`MarketDataAdapter`，现货、永续各一个实例；`Descriptor` 的 `source_id` 用 `spot_http`/`swap_http`（与币安同样的叫法，推送与 REST 写同一个序列标签）。
2. **WS 来源**（`stream.Source`）：
   - `Endpoints`：`wss://ws.okx.com/ws/v5/business`（可配置）。
   - `Stream(symbol, freq)`：返回 `candle<周期>:<instId>`（内部写法，`Subscribe` 拆开）；周期表：1m、3m、5m、15m、30m→同名；1h→`1H`、2h→`2H`、4h→`4H`、6h→`6Hutc`、12h→`12Hutc`、1d→`1Dutc`（REST 另有 1w→`1Wutc`、1M→`1Mutc`）；不支持的返回 false。`KlineSpec.Frequencies` 与币安相同（1m、5m、15m、30m、1h、1d、1w、1M）。
   - `Limits`：每连接 100 个流、每条报文 1 个流；`MaxConnAge` 24 小时（OKX 不强制，用于定期换新连接）。
     - 建连：每个来源每 1 秒最多 1 次（`ConnectsPerWindow: 1`、`ConnectWindow: 1s`），现货 + 永续合计每秒 2 次，低于每 IP 每秒 3 次。不能写成“每 5 秒 5 次”：`dialBudget` 是滑动窗口计数，启动时会一下放出 5 次，两个来源就是 10 次。
     - 订阅报文：每秒 50 条（`MessagesPerSecond`）。这个节奏由一个来源的全部连接共用（`manager.go:104,259`），1000 个流约 20 秒订完，赶得上首份推送计划的 30 秒提前量（`planLeadTimePushOnly`）；每秒 20 条要 50 秒，重启后第一期会缺。每连接每小时 480 次的额度只在首次订阅和重连时消耗，100 个流远低于它。阶段 B 实测 5 条以上连接、合计每秒 50 条能否全部成功；不行就退回 20 条，把“重启后第一期由补采补齐”写进已知差别。
   - `Keepalive`：`ClientPing: "ping"`、`Interval: 20s`、`ReadTimeout: 60s`。
   - `Subscribe`/`Unsubscribe`：`id` 用十进制字符串；`Decode` 把回执里的 `id` 解析回 int。
   - `Decode`：`pong` 与 `event=notice` 返回空事件；`event=subscribe|unsubscribe` 返回成功回执；`event=error` 带 id 时：只有 `code=60018`（标的不存在）返回失败回执、记这个流被拒（每条报文只有一个流），其他错误码（如 60014 请求过于频繁、63999 内部错误）返回带请求号的 `EventError`，连接层把这次请求判失败、`sync` 出错后关连接按退避重连（见 4.9）；不带 id 时返回 `EventError`；`event=channel-conn-count-error`（频道连接数超限，交易模块的私有流见过）返回 `EventError`；其他不认识的事件（如 `channel-conn-count` 通知）忽略；推送按 `confirm` 分 `KlineUpdate`/`KlineFinal`，`Symbol` 取 `arg.instId` 大写。
   - 字段：`BarStart`=`ts` 对齐到周期；`Volume` 现货取 `vol`、永续取 `volCcy`；`Amount` 取 `volCcyQuote`；`ProviderTimestamp`=收盘时刻；不写成交笔数（见 4.5）。
   - `StatusStreams` 为空（产品状态频道在另一个地址，不订）。
3. **REST K 线**（`KlineFetcher`）：
   - 翻页：从区间终点按 `after` 往前翻，每页 300 根；先用 `candles`，某页返回空或不足一页、而还没到起点时，从同一游标切到 `history-candles` 接着翻；`history-candles` 不足一页说明到了上市时间，停止。“不足一页”按过滤 `confirm` 之前的原始行数判断（否则实时取数每次都会多打一次 `history-candles`）。不按“起点是否在最近 1440 根内”预先选接口（贴着边界时窗口会在请求期间移动，漏掉最早几根）。行为对齐交易模块的 `exchange/okx/kline.go`，代码各写各的。结果按开盘时间升序、去重，只收 `confirm=1`；`History.SupportsArbitraryRange=true`。
   - 一次 `FetchKlines` 覆盖整个请求区间（补采默认一块 1000 根，约 4 页），而 `FeedGuard` 对整次调用只扣 1 个令牌、套 1 个超时（`feed_guard.go:72-77`）。所以 OKX 适配器的 `RateLimitPolicy.RequestTimeout` 按整次调用设（默认 15 秒），每页另设 5 秒超时，每页都从下面的包级令牌桶取令牌。**限速做在 `sources/okx` 包里、进程级**（P15，对应币安的 `defaultWeightGovernor`）：包级单例，`candles`、`history-candles` 各一个令牌桶（默认每秒 15 次、2 次，速率取 `okx.yaml`），现货、永续两个适配器实例与本地执行端的 4 个并发槽共用。`history-candles` 取 2 次：补历史走补采函数时，同一个补采函数最多同时跑“预留并发 − 1”= 4 个分块（`SeedFunctionLimit`），每个实例各有自己的令牌桶，同一函数的实例按经验共用出口 IP（未核实，阶段 B 实测），4 × 2 = 8 次每秒才在官方每 IP 10 次每秒之内；`candles` 主要给实时取数与近期缺口用，15 次每秒低于官方 20 次（交易模块在交易机上也调 OKX 公开 K 线，但只用于实盘组合页的 K 线与盈亏贡献榜，且币安优先、OKX 作备源，不在下单路径上）；随请求下发的 RPS 不能放宽它（适配器的 `RateLimitPolicy` 照常填，外层自适应速率照常生效，只是最终都要过这两个桶）。`code=50011` 或 HTTP 429 归为 `ErrRateLimited`。
4. **标的快照**（`InstrumentFetcher`）：现货取 `quoteCcy=USDT`；永续取 `settleCcy=USDT` 且 `ctType=linear`、`ruleType=normal`（排除盘前合约）；排除 `state=test`、`preopen`。标的 ID 用 `crypto.SubjectID(base, quote)`：现货 `baseCcy`/`quoteCcy`，永续 `ctValCcy`/`settleCcy`。同一标的出现多次时与币安同样处理。`TradingStatus` 按 4.3 归一。
5. **产品分类**（`CategoryLister`）：取现货、永续两份列表，按基础币汇总：`instCategory` 3/4/5/6 → `stocks`/`commodities`/`forex`/`bonds`，另外凡是 `instCategory` 非空且不是 1（加密）的都再标一个 `non_crypto`（含以后新增的类别；字段为空时不标，免得全部基础币被当成非加密、同步因“剔除了全部标的”失败。12-05 实测 USDT 现货 498 个都带这个字段：加密 300、股票 196、商品 2）；现货 `groupId=17` → `stablecoin`。标签用现有 `sync.exclude_categories` 剔除，**默认写 `non_crypto,stablecoin`**：标签同步要求配置的每个分类至少命中一个基础币，否则整轮失败（`subjectsync/tag_runner.go:304-308`，防币安改标签名），而 OKX 现在没有外汇、债券产品（12-05 实测 USDT 线性永续 544 个：加密 288、股票 247、商品 9），写 `forex`、`bonds` 会让同步每次都失败。`bootstrap/subject_sync.go` 登记 `okx`。
6. **配置**：`config/markets/crypto/sources/okx.yaml`（REST 基础地址、WS 地址与限额，结构同 `binance.yaml`）。
7. **目录登记**：`catalog.go` 加 `entry(crypto, spot, "okx", "spot_http", ...)`、`entry(crypto, swap, "okx", "swap_http", ...)`。
8. **测试**：用实录的推送、回执、错误、`pong`、`notice` 报文做 `Decode` 测试（`testdata`，参照 `stream_recorded_test.go`）；REST 翻页与新旧接口切换、单位换算、标的快照过滤与分类映射各有单测。

### 4.5 `trade_num` 留空（P9）

`marketdata.NormalizedKline` 增加一个标记“来源不提供成交笔数”的布尔字段（OKX 适配器置真）；`KlineCommitter` 行构造遇到它时不写 `trade_num`（`quote_volume` 照写）。不写 0，免得被当成真实值。因子侧 `seriessync` 与合成任务已允许缺列，核对一遍即可。

### 4.6 推送截止（P11）

推送截止目前按频率全局配置（1m 5 秒、1h 8 秒），提交预留 1 秒，即收盘后 4 秒内要收齐（`stream/gate.go:230-231`，到齐提前提交，过截止才到的算缺失）。判断口径是**每期最后一根的到达时间**（`PeriodStat.LastArrival`），不是单根分位：交易机实测（2.4）两期分别 1.41、1.46 秒，**不改，沿用全局值**，不加按数据源的截止配置。阶段 F 看一天 `okx-swap` 的每期最后到达时间（含整点、5m 与 1h 边界）；若其 p99 加 1 秒超过截止，调大全局截止（配置项），仍不做按数据源配置。

### 4.7 云函数按市场键区分，去掉品种唯一限制（P12）

- **函数名带数据源，同时精简前缀**（12-05 用户要求精简）：
  - 定时函数 `moox-<空间>-<provider>-<品种>-<地域>-<序号>`，如 `moox-crypto-okx-swap-seoul-000`（30 字符）、`moox-stockcn-eastmoney-equity-nanjing-000`（41 字符）。
  - 补采函数 `moox-<空间>-<provider>-<品种>-<地域>-backfill`，如 `moox-crypto-okx-swap-seoul-backfill`（35 字符）：每家各有自己的补采函数、预留并发名额与冷却状态，一家被某地域出口拒绝不影响另一家。
  - 前缀从 `moox-fetch-plan-` 精简为 `moox-`：`fetch-plan` 当初用来区分计划管理的函数和更早的旧函数，旧函数已不存在；`moox-` 保留，用来在云账号里认出系统建的函数。函数类型放到末尾（序号或 `backfill`），两种函数共用同一个前缀，`NamespaceFor` 照旧按末尾序号分片（`backfill` 不是数字，落在第一片，与现在一致）。
  - 现在线上是 `moox-fetch-plan-crypto-swap-tokyo-000`（37 字符）、`moox-fetch-plan-stockcn-equity-nanjing-000`（42 字符），新名字加了数据源反而不比现在长。
  - 每段的作用：空间（命名空间可按空间覆盖或共用，名字也是日志、写入来源里的全局标识）、数据源与品种（市场键）、序号。地域段**不是唯一性必需的**：序号在一个市场的整组函数里统一编号，地域按序号轮流分配（`plan_desired.go:333-336`），去掉地域也不会撞名（12-05 给用户的说明里写成“序号按地域各自编号”，是错的）。仍保留地域段，理由：补采函数每个地域一个，名字必须带地域，定时函数也带上后两种函数用同一套候选与归属规则；改地域配置时名字随之改变，不会出现同名函数分处两个地域（那种情况下不带 `--region` 按名字删函数会连计划内的那个一起删）；名字本身能看出在哪个地域。用户要更短时，定时函数去掉地域段只是改一行生成与对应的匹配。地域不做缩写表，只照旧去掉 `ap-`。
  - provider 照现有 `planNameSanitizer` 去掉 `_`、空格、`.`。腾讯云函数名限 2～60 个字符（官方 CreateFunction 文档，12-05 核实）。长度**不在 `BuildDesiredState` 里校验**（那里报错会让整个空间的计划停更，和这次删掉的品种唯一校验同类）：建任务、改任务采集方式时按该品种配置的采集地域与补采地域算出最长的定时、补采函数名，超过 60 个字符就拒绝并说明；漏网的由腾讯云接口按单个函数报错，不影响其他函数。
  - 命名空间 `moox-<空间>-plan` 不改（`moox-cli` 的 `isPlanNamespace` 按它认命名空间）。
- **删掉 `plan_desired.go:216` 的品种唯一校验**：名字按构造不会再撞，不需要任何特例。OKX 与币安一样可以 `ingest=scf`，整空间切 scf 照常可用，不加“不支持云函数”之类的标记、拒绝或跳过逻辑。
- **归属按命名空间判断，不再按名字猜**：命名空间固定为 `moox-<空间>-plan`（分片 `-2`、`-3`…），去掉 moox.toml 与 Collector 配置里覆盖命名空间的选项（`topology/scf_plan.go` 的 `namespace` 与 `render.go` 的渲染、`fetch_plan_config.go` 的全局与按空间 `namespace`），Collector 按空间 ID 现算。这个命名空间只由 Collector 为本空间建（线上 12-05 四个空间都是这个名字），里面的函数都归本空间：`belongs`、计划外扫描（`scanUnplanned`）、代码包检查（`plan_package.go:125`）、按名字或前缀删除都只看“函数在本空间的命名空间里”。删掉按名字格式猜归属的整套代码：`ownsFunctionName`、`ownsBackfillName`、`matchesFleetName`、`matchesBackfillName`、`isConfiguredBackfillName`、`OtherSpaces` 与 `otherSCFSpaces`、`fleetPrefix`、`backfillPrefix`；按前缀删除不再要求前缀是本空间的函数名前缀（只在本空间的命名空间里找）。函数名只管生成（唯一、可读），不承担归属判断，也就不用从名字里拆数据源。命名空间的生成与识别只留一处实现，放在 Collector 与 `moox-cli` 都已引用的 `packages/tencentenv`：本空间的命名空间与分片（Collector 归属判断）、任意空间的计划命名空间（删云账号前的检查、CLI 的 `isPlanNamespace`）。升级后旧格式 `moox-fetch-plan-…` 的函数作为计划外函数出现在本空间的命名空间里，交接完成后用新版本按前缀删（阶段 F）。
- **计划内的补采函数**（`plannedNames`）：数据源取已生效与未生效计划里全部计划项（含 stream、local 项）的市场键，乘上该品种的补采地域（`BackfillRegions`）。这样币安、OKX 的补采函数都算计划内；已经没有计划项的数据源留下的补采函数才算计划外。
- **计划外函数的类型**（运行状态页，`plan_cloud.go:550`）改为按名字末尾 `-backfill` 判断：两种函数共用前缀后，按补采前缀判断会把计划外的函数全显示成补采函数。
- `marketfetch.PlanFleetMarker` 只用于拼旧名字，删掉。
- **按前缀列函数的地方**一并改成 `moox-`（列出后再按命名空间筛）：Collector 删云账号前的检查（`bootstrap/fetch_plan.go:404`）、计划外函数扫描（`plan_cloud.go:453`）、代码包检查（`plan_package.go:125`）、函数删除（`plan_cloud.go:659`）；`moox-cli` 的 `fetchPlanFunctionPrefix`（`setup_functions.go:18`，只在 `isPlanNamespace` 认的命名空间里按前缀匹配，前缀变短也不会删到别的函数）与 `setup wipe` 的提示文字。新前缀也能匹配旧名字，所以新 CLI 的 `setup wipe --clean-functions` 能把旧名函数一起删掉。
- 顺手修一个现有问题：CLI 认分片命名空间的规则是 `moox-<空间>-ns<N>`（`setup_functions.go:42`），而 Collector 生成的是 `<命名空间>-<N>`，即 `moox-<空间>-plan-2`（`plan_reconciler.go:105`），`setup wipe --clean-functions` 会漏掉分片命名空间里的函数。改为认 `moox-<空间>-plan-<N>`，删掉 `-ns<N>`。
- **补采侧的键**：只有 `klinecheck` 的 `functionKey`（名额与冷却，`backfill.go:259,1037`）改为（空间，市场键，地域）；补历史可用的地域与优选地域（`backfill_region`）是部署配置，照旧按品种取。`EnsureBackfillFunctionIn`、`BackfillFunctionName`、`backfillRef` 的参数从品种改为计划市场（取它的市场键）。
- **配置分两层**：
  - 地域（moox.toml `[scf_plan.spaces.markets]` → `scf_markets`）仍按品种写：这是部署属性（网络、入口主机），同品种的各家数据源共用，不让用户写 `eastmoney-equity` 这种键。
  - 取数参数（market.yaml 与 moox.toml 的 `scf_plan.markets`：`not_before_ms`、`lateness_s` 等）是数据源自己的特性：键可以是 `<provider>-<品种>` 或 `<品种>`，查找顺序“市场键 → 品种 → 空间 → 全局”（在现有 `fetchFor`/`latenessFor` 的逐级沿用上多一级）。crypto 现有的 `spot`/`swap` 值注释写明是币安 REST 的定稿时间，改写成 `binance-spot`/`binance-swap`；OKX 的值按阶段 B 实测写 `okx-spot`/`okx-swap`。
- **出口探测**（market.yaml `egress_probe: binance`）不改：它只在出口均衡等场景探测一个数据源，写进已知差别。
- 管理台运行状态页不解析函数名（按接口返回的字段展示），只把 `web/src/views/collector/runtime-status/runtime-status.test.ts` 的样例函数名改成新格式；`skills/moox` 与 `docs/` 里提到 `moox-fetch-plan-` 开头的地方改成新前缀。

### 4.8 附加字段只认同一数据源（P13）

- 规则：附加字段的来源**本身也是这个（市场，品种）的 K 线来源**时（crypto 的币安），只给数据源相同的任务和管线用；股票的附加字段来源（东方财富资金流、新浪财务等）是独立的 provider，不受影响。
- 建任务校验（`rpc/service.go:1097`）：`fieldOffers.Find` 增加数据源条件，OKX 永续任务选资金费率时拒绝“输出字段 funding_rate 在数据源 okx 下没有来源”。
- 管线绑定（`marketwiring.bindFields`、`Catalog.FieldSources`）：只按同一规则过滤 `Fields`，OKX 管线不绑币安的资金费率来源。`ExtraFieldIDs` **不过滤**，保持全市场：它的作用是“选了目录里登记的附加字段而管线没有来源时判配置错误”（`marketfetch/kline_fields.go:114-119`），过滤掉之后 OKX 任务若带着 `funding_rate`（如先建任务后改标签来源）会静默不取，而不是报错。
- “来源本身也是 K 线来源”的判定：目录登记项同时实现 K 线取数与附加字段（现在只有 `sources/binance/funding.go`）；股票的附加字段都是独立 provider，不受影响。
- 管理台任务表单不改：它按（市场，品种）列可选字段（`web/src/views/collector/collection-tasks/collection-task-params.ts:37-40`），OKX 永续任务仍会看到“资金费率”，选了由后端拒绝并说明原因（写进已知差别）。

### 4.9 被拒的流不在唤醒时重订（P14）

- `ConnManager.sync` 计算要订的流时排除 `slot.rejected`；被拒的流只在重连（`manager.go:291` 清空）和轮换（`manager.go:421`）时重试。OKX `MaxConnAge` 24 小时，相当于每个坏流每天最多重试一次。`sync` 同时删掉已不在分片期望里的被拒记录（现在不删；排除之后若不删，一个流被拒、移出、再加回时会一直不订）。
- **只有确定是永久性的拒绝才记被拒**：OKX 只有 60018（标的不存在）。其他错误回执（频率、内部错误等）多半是暂时的，若也记被拒，这个流要到重连或 24 小时轮换才重试；而被拒的流 3 期后标成疑似下架、从缺失数里扣掉（`stream/delist.go:66-69`、`rpc/stream_collector.go:169`），不告警，实时数据只靠 5 分钟一次的补采。所以这类回执由 `Decode` 返回带请求号的 `EventError`，`Conn` 把对应的待回执请求判为失败（回执通道区分“被拒”与“请求失败”），`sync` 返回错误，现有路径关连接、按退避重连，重连后整条连接的流全部重订。不加时间戳、重试计时之类的状态。
- 币安从不拒订阅，行为不变。顺手把 `conn.go:250` 与 `sync` 上的注释改成与实现一致。
- 被拒的流照常计入连接状态的 `Rejected`，疑似下架检测照常（连续 3 期没有收盘推送就上报），不另加处理。

## 5. 阶段

### 阶段 A：公共层（不含 OKX，币安行为不变）
1. 符号换算按市场 + 数据源（4.1），`pair` 只对币安。
2. 行情市场键（4.2）：计划项名、collector-stream 运行时、本地执行端、`Gate`、指标、周期统计、疑似下架、连接状态；`subjectsync.Filter.Source`、`TradingStatusRunner.Run` 带 source。
3. 交易状态按来源（4.3 前两条）；`InstrumentTrading` 常量。
4. `trade_num` 可缺（4.5）。
5. 云函数按市场键（4.7）：定时与补采函数名（新前缀 `moox-`、类型放末尾）、归属改按命名空间（命名空间固定为 `moox-<空间>-plan`，删掉覆盖选项与按名字猜归属的代码）、计划内补采函数按计划项的市场键枚举、计划外函数按 `-backfill` 判类型、按前缀列函数的各处（含 `moox-cli`，顺手修分片命名空间的识别）、补采名额与冷却键、取数参数按市场键覆盖、建任务与改任务时校验函数名长度（采集方式不影响最长的补采函数名）；删掉品种唯一校验与 `PlanFleetMarker`；crypto market.yaml 的 `scf_plan.markets` 改写成 `binance-spot`/`binance-swap`。
6. 附加字段只认同一数据源（4.8，只过滤 `Fields`）。
7. 被拒的流不在唤醒时重订；回执区分“被拒”与“请求失败”（4.9）。
8. 验收：现有全部测试通过；新增测试：
   - 同一空间币安永续 + 另一家永续，分别在 stream/stream、scf/stream、scf/scf 三种组合下：计划生成不报错，两家各自成项或各自一组函数、互不覆盖；币安的计划内容除名字外不变。
   - 函数名：新格式生成（定时、补采）；`NamespaceFor` 对两种新名字分片正确。归属：本空间命名空间（含分片）里的函数都归本空间，包括旧格式名字；别的命名空间里的同名函数不归本空间（`crypto` 与 `crypto-x` 各自的命名空间互不认领）；按前缀删除只删本空间命名空间里的。
   - 补采：两家同品种同地域的补采函数不同名，一家冷却不影响另一家的名额；两家的补采函数都算计划内，已经没有计划项的数据源留下的补采函数算计划外；计划外函数按 `-backfill` 判类型。
   - `moox-cli`：`isPlanNamespace` 认 `moox-<空间>-plan` 与 `moox-<空间>-plan-<N>`，不认别的命名空间。
   - 函数名长度：建任务（scf 或配了补采地域的品种）时最长函数名超过 60 个字符被拒绝；`BuildDesiredState` 不因长度报错。
   - 取数参数：`okx-swap` 有覆盖时用它，没有时沿用 `swap`，再沿用空间与全局。
   - 附加字段：另一家永续的任务选 `funding_rate` 被拒，管线不绑币安资金费率来源；币安任务照旧。
   - `ConnManager`：用一个会拒绝某个流的假来源，多次 `Apply` 后对它只发过一次订阅；重连后重试一次；移出再加回后会重订。假来源对某个请求回“请求失败”（带请求号的 `EventError`）时，这个流不记被拒，连接被关掉并重连、重订。
   - 计划项“旧名到新名”：上一版是 `stream-crypto-swap`、这一版是 `stream-crypto-binance-swap` 时，过渡期的计划内容与 collector-stream 运行时的取舍固定成测试（见阶段 F 的预期）。
9. 阶段完成后起独立 Agent 审查（Fable 5.2、中等），修到没有大、中问题。

### 阶段 B：`sources/okx`
1. 4.4 第 1～8 项。
2. 验收：单测（含限速：两个适配器实例 + 4 个并发调用时，每秒请求数不超过 `okx.yaml` 的设定；翻页跨 `candles`/`history-candles` 边界不漏根、到上市时间停止）；另用一个临时程序（不进仓库）调 `okx` 的 `Source` 与 `ConnManager` 对真实地址订阅 10 个标的加 1 个不存在的 instId，跑 3 分钟：`Decode` 无错误、回执全部对上（不存在的那个记为被拒）、每期都有 `KlineFinal`、对不存在的 instId 只发过一次订阅；再订全部 USDT 永续 1m + 5m（约 580 个流、6 条连接），看建连每秒不超过 2 次、合计每秒 50 条订阅全部成功、20 秒内订完；REST 取一段 5m 与推送的定稿值逐根比对一致。超速订阅会回什么错误码、会不会断开，在本机经代理用一条连接测（不在交易机上测，免得影响交易模块对 OKX 的访问），确认 4.4 第 2 条与 4.9 的归类。另在 crypto 的补采地域（首尔、东京）各调一次补采函数补一小段 OKX 5m，确认这些地域的出口能访问 OKX、写入正确（未核实：OKX 对日本、韩国出口是否放行）；再在一个地域同时放 4 个补历史分块（各约 1000 根、落在 `history-candles` 范围），看 50011 次数与同一函数各实例的出口 IP 是否相同，据此确认 `history-candles` 每秒 2 次够不够保守。实测 OKX REST 的定稿时间：收盘后多久 `candles` 返回这一根的 `confirm=1`（现货、永续，1m 与 5m 各测几个边界，交易机与首尔/东京补采函数各测一次），据此写 `okx-spot`/`okx-swap` 的 `not_before_ms` 与 `lateness_s`；没测之前不要把 OKX 任务切到 scf。
3. 阶段完成后独立 Agent 审查。

### 阶段 C：OKX 交易状态与配置
1. `tradingstatus.OKXSource`、`market.yaml` 两行、`newTradingStatusRunner` 装配；下架公告检测补 OKX 现货（4.3 末条）。
2. 验收：单测覆盖 live/suspend/rebase/post_only/未知状态/不在列表；OKX 标签与币安标签同空间并存时，各自只被自己的来源检测；OKX 现货 `expTime` 有值时发出计划下架事件。
3. 审查同上。

### 阶段 D：文档与 skill
1. `docs/模块/采集.md`：数据源一节加 OKX（端点、限额、字段口径、已知差别）；序列标签、分类剔除、交易状态检测、推送截止、行情市场键、云函数与补采函数命名、取数参数按市场键覆盖的描述改成多来源；去掉“只有币安提供分类”“同一空间品种唯一”之类的说法。`docs/部署与运维.md` 与 `moox.toml` 样例里涉及函数名格式的地方同步。
2. `skills/moox`：建 OKX 标签与任务的写法（`sync.source=okx`、`market_type`、`sync.exclude_categories=non_crypto,stablecoin`，并说明细分类 `stocks`/`commodities`/`forex`/`bonds` 只在 OKX 确实有这类产品时才能写，否则同步失败），只在涉及 crypto 数据源的段落补充；`moox-fetch-plan-` 前缀的说法改成 `moox-`。

### 阶段 E：整体审查、合入
1. 起独立 Agent 对整体做一轮总审查，修到没有大、中问题。
2. 本地跑术语检查、RPC 白名单、前端 prettier/eslint（如动了管理台），开分支提 PR，等 CI 全过后合入 main，同步 CNB。

### 阶段 F：发布与验收
1. 发布前看线上提交与 main 上夹带的改动，写进确认清单；用旧版本 `moox-cli collector function list` 列出各空间现有的函数（定时函数、补采函数），记下哪些空间有定时函数。用 `moox-cli config get` 查 moox.toml 的 `[[scf_plan.spaces]]` 是否残留 `namespace`，有就直接编辑 moox.toml 删掉那一行（`config set` 只改已有单值键、删不了键；新版 CLI 严格解析，残留键会让它读不了 moox.toml）。12-05 已查：没有残留。
   - 控制机上 Collector 的 `app.yaml` **一定**带 `scf_plan.spaces.<空间>.namespace`（旧 CLI 无条件渲染），新 Collector 严格解码会起不来：Collector 必须用新版 CLI 的 `setup deploy` 重新渲染配置后启动，不能只换二进制；启动前在控制机确认 `app.yaml` 里已没有 `namespace`（总审查中 1）。
2. Trade（交易机）、collector-stream（交易机）、Collector（控制机）与云函数代码包**同一次发布**，按这个顺序：
   - **Trade 最先**：`packages/events` 的下架事件校验新增来源值 `OKX_SPOT_INSTRUMENTS`，旧 Trade 校验不过就 TERM 丢弃，而 Collector 对同一条下架通知只发一次（总审查中 2）。交易模块不按来源值分支，但要重新构建部署。
   - **collector-stream 先于 Collector**：新 Collector 要拆市场键，旧 collector-stream 按品种做键，新 Collector 先起会让旧端只认其中一项、缺根到它升级；新 collector-stream 配旧 Collector 没有副作用。
   - Collector 换上后立即用新版 CLI 上传代码包（`collector function upload --version <提交>`），新名函数建出来后自动升级到新包。
   - **云函数改名：不暂停、不预删，升级后交接完成再删旧名函数。** 新计划把旧名定时函数当退役项交接：交接窗口里 `composeTarget` 给它们保留旧份（`plan_record.go:567-570,614-617`），对账照常 `Ensure`、它们照常采集；窗口过后 `Target` 为空，对账停掉定时器（`plan_advance.go:252-253`）。旧名补采函数不在计划里，也不会被新代码重建。旧名函数**出现在 `collector function list` 的 `unplanned` 里、`functions` 里不再有旧名**之后，用新版本先预览再删：`moox-cli collector function delete --space-id <空间> --prefix moox-fetch-plan-`（不加 `--yes` 只预览），确认后加 `--yes`。`fetch-plan show` 没有未生效计划不够：休市时股票空间日内任务的新份生效点 P 被排到下个交易日开盘首个交易桶，首份交接计划一分钟内就确认了，但到 P 加截止之前不会生成裁掉旧份的计划，旧名定时函数一直带着旧份、仍算计划内，这时删掉会被下一轮核对重建（总审查 agy 中 2）。所以 crypto 的旧名补采函数升级后就能删，股票空间的旧名函数等下个交易日各市场开盘首期过完截止后再删（头份还没生效时新计划原地替换这一份，旧名函数当场退役，计划生效后就能删，12-05 发布就是这种情况，见第 8 节“阶段 F 发布记录”）。预期删除个数：crypto 4、A 股 4、港股 12（香港地域的补采函数没建过）、美股 11。
     - 升级前**不能**用旧版本预先删定时函数：交接窗口会按旧名把它们重建出来（改动章节复审的定向确认指出）。
     - 命名空间容量：线上 12-05 各空间函数数为 A 股 4、港股 13、美股 11、crypto 4（每个命名空间最多 11 个），交接窗口新旧并存也远低于每个命名空间 50 个。
     - 时间仍选所有股票市场休市、又不在 A 股 08:00 日线采集前后的时段（周末，或港股收盘后到美股开盘前，具体时刻发布前核实），免得交接窗口落在开盘时段。
   - 发布后核对：各空间新名函数个数与计划一致、旧名函数已删完（`collector function list` 的计划外为空）；股票空间下一期正常采集；股票空间新函数的出口 IP 去重（`egressbalance`，只在空闲时段跑）在开盘前做完。
   - ~~Monitor 旧序列清理~~：12-05 只读核对线上 Monitor 库，`t_monitor_metric_series` 里没有带 `market` 标签的序列（`moox_stream_*` 指标不进 Monitor，采集侧序列按数据集做键），`t_monitor_checks` 也没有引用计划项名或旧函数名，这一步不用做。
   - **改名过渡的预期**（阶段 A 实施时改了，见第 8 节）：计划项从 `stream-crypto-swap` 换成 `stream-crypto-binance-swap` 时，新旧两项会并存一个旧份窗口（`plan_record.go` 的 `allocationSame` 按函数名比较，走追加一份；`composeTarget` 给旧项的新份不带标的）。collector-stream 运行时与本地执行端按计划项名做键，两项各自按自己的份采集：生效点之前由旧项写、之后由新项写，交接窗口里两套连接并存（币安推送连接数暂时翻倍），不缺根。`TestRenamedStreamItemHandsOverWithoutOverlap` 固定了“每个生效时刻只有一项带标的、两项都下发过、收敛后只剩新项”。
   - 发布后核对：交接前后币安各数据集没有缺根；交接完成后币安的计划项、连接数、每期 `missing` 恢复到发布前水平。
3. 建一个 OKX 永续标签（`sync.exclude_categories=non_crypto,stablecoin`），先建 5m 推送任务、看首次补历史经首尔、东京补采函数跑通（能访问 OKX、50011 次数），再建 1m 推送任务（任务名用不超过 10 个字的中文，如“OKX永续1分钟”：结果数据集显示名取不到合适的中文名时一律回落为“采集结果”，同一空间第二个这样的任务会因显示名重复建不了，`taskresult/result.go` 的 `ResultDisplayName`，现有行为）；看：标签同步成员数约 290、交易状态无误判、每期 `missing` 为 0 或由补采补齐、首次补历史跑完、行的 `provider_symbol` 是 `BTC-USDT-SWAP`、`trade_num` 为空、`volume` 是基础币数量（与 OKX 网页对比 2～3 根）。
4. 同时确认币安的推送、补采、交易状态、标签同步一天内无变化。
5. 看一天 `okx-swap` 每期最后一根的到达时间（含整点、5m 与 1h 边界），按 4.6 判断是否要调大全局截止；看 OKX 连接的 `Rejected` 与重连次数。
6. 云函数路径：把验收用的 OKX 5m 数据集切到 scf 跑 30 分钟（6 期），看每期 `missing`、50011 次数和函数耗时，再切回 stream；首次补历史经首尔、东京补采函数跑完，且币安的补采名额与冷却不受影响。
7. 验收用的 OKX 标签与任务是否保留由用户决定（默认不内置，验收后删除）。

## 6. 已知差别（不处理）

- `trade_num` 留空；没有主动买量。
- 不订 OKX 产品状态推送：下架靠每小时一次的 REST 检测和已有的下架公告检测，推送侧连续 3 期缺收盘推送时立即补查一次。
- 64008 升级通知不处理：断开后自动重连，断开期间收盘的根由补采补回。
- 资金费率第一期不做（历史只有 3 个月，要另开 public 连接或走 REST），需要时第二期按币安的 REST 缓存方式补。
- OKX 的云函数定时采集只做功能验收（阶段 F 第 6 条），没有按 OKX 每 IP 限速调过每函数标的数与出口分散；默认仍用 stream。
- 云函数地域按品种配置，同品种的各家数据源共用；某家数据源被某地域拒绝时只能整品种换地域。
- 出口探测（`egress_probe`）仍只探测币安。
- 采集名单排除（`plan_change.go:376`）只按品种：排除一个永续标的会同时作用于币安和 OKX 的永续任务。
- 资金费率在第二期之前只有币安任务能选；管理台表单对 OKX 永续任务仍列出它，选了由后端拒绝。
- 千倍币标的 ID 两家对不上：币安永续 `1000PEPE-USDT`，OKX `PEPE-USDT`，价格差 1000 倍；同名不同币也可能撞（例如 CAT）。两边数据集独立，不影响采集，只在跨交易所对比时注意。
- 没有 8h 周期。1w、1M 与币安一样只能 REST 取（推送只到 1d），REST 用 `1Wutc`、`1Mutc`。
- 实测只覆盖 1m、几分钟、不跨整点；每连接 100 个流是保守值，可在 `okx.yaml` 调整。
- 数据浏览页的“市场”列按 `series_tag` 里的品种显示（`web/src/views/data/shared/series-market.ts`），币安永续与 OKX 永续都显示“永续”，悬浮提示里有完整的 `venue:okx|…`。
- OKX 分类只用 `non_crypto`、`stablecoin` 做默认剔除；细分类（股票、商品、外汇、债券）可以写，但 OKX 没有这类产品时同步会失败（沿用币安那套防标签改名的检查）。
- 股票空间函数名里的数据源是标签的 `sync.source`（如 `eastmoney`），不是 K 线的实际来源（由路由按标的分配）；改标签来源会让这一组函数整体换名重建。
- 取数参数的内置默认值改成按市场键写（`binance-swap`）后，部署配置里按品种写的覆盖（`swap`）对币安不再生效：合并是按同名键（`fetch_plan_config.go:212-232`），查找时市场键先于品种。要覆盖某一家的取数参数就按市场键写；`moox-cli` 现在也不渲染按市场的取数参数，文档注明即可。
- 命名空间固定为 `moox-<空间>-plan` 后，同一云账号的同一地域只能放一套环境（两套同空间 ID 的环境会把对方的函数当计划外停掉定时器）；用户手工放进这些命名空间的函数也会被当计划外、停掉定时器。
- 订阅节奏：每秒 50 条时 1000 个流约 20 秒订完，而首份推送计划的 30 秒提前量里还含最多 10 秒的计划轮询（`runtime.go:94`）；collector-stream 重启时没有提前量。两种情况下第一期都可能缺几根，由补采补齐。

## 7. 风险

- **交易机带宽**：下行每订一组（约 290 个永续 × 1 个频率）约 20 KB/s；上行（已知瓶颈）是写 Storage 的行数，随 OKX 标的 × 频率增加，和币安叠加。按需开频率；验收时看提交耗时指标。
- **补历史**：瓶颈在 Storage View（5m 约每秒 1100 行），300 个永续 5m 补半年约 4 小时，1m 约 5 倍；按保留期补，期间看实时提交是否被挤。走补采函数时，进程级限速只管一个函数实例：`history-candles` 默认每秒 2 次，是按同一补采函数最多 4 个并发分块、各实例共用出口 IP 算的（4.4 第 3 条）；补历史的全局写入限速（默认每秒 1 万行，约 33 页）兜不住这一层。阶段 B 实测 4 个并发分块的 50011 次数，阶段 F 看首轮补历史的 50011 次数与耗时（300 个永续 5m 按每地域 8 页每秒、两个地域估算，约 1 小时多）。
- **计划项与云函数改名**：交接窗口里币安推送连接暂时翻倍、不缺根；所有空间的云函数换名，旧名定时函数经交接退役，交接完成后用新版本按前缀删掉旧名函数（阶段 F 第 2 条）。
- **补采函数数量翻倍**：crypto 每家数据源各有一组补采函数（按需创建），账号的预留并发总额随之增加；建函数报配额超限时调小 `backfill_reserved_concurrency` 或申请配额。
- **命名空间分片**：`NamespaceFor` 按函数名末尾序号分片（每片 50 个），同一空间各市场的 000～049 号都落在第一片。crypto 四个市场全开 scf 时估计约 40 个函数（含补采函数），低于 50；真超了建函数会报配额错误，到时再改为按空间内的总序号分片。
- **函数名长度**：空间 ID 最长 32 个字符，加了 provider 之后极端组合会超过腾讯云的 60 个字符；建任务时校验（4.7）；现有四个空间（crypto、stockcn、stockhk、stockus）按可能用到的地域估算都不超过 50 个字符。
- **OKX REST 与交易模块共用交易机出口 IP**：公共行情接口按 IP 限速，采集侧进程级限速留了余量（15/2 次每秒对官方 20/10 次每秒）；交易模块只在实盘组合页的展示里把 OKX 公开 K 线当备源用，不在下单路径上。手工大范围补采时看 50011 次数。

## 8. 进度

| 阶段 | 状态 | 说明 |
|---|---|---|
| A 公共层 | 完成（ec511cc80、b05107c8d、dc84463cc），审查通过 | 见下方“阶段 A 实施记录” |
| B okx 包 | 完成（d4b159f7d，审查修复 006c8ab74），审查通过；真实地址验证完成 | 见下方“阶段 B 实施记录” |
| C 交易状态 | 完成（e307922b7，审查修复 7ace707c4），审查通过 | 见下方“阶段 C 实施记录” |
| D 文档与 skill | 完成（928b45562，审查修复 ec9fd0ff2），审查通过 | |
| E 审查与合入 | 完成：合入 main（#361，1d303518f），CNB 已同步 | |
| F 发布与验收 | 进行中：Trade、collector-stream、Collector、管理台与云函数代码包已发布（1d303518f）；腾讯云账户余额不足，新名函数建不出来，股票空间交接、OKX 补历史与云函数验收等充值后继续 | 见下方“阶段 F 发布记录” |

### 阶段 A 实施记录（2026-12-05）

与计划的偏差（有意为之）：
- 交易状态任务不加 `tag_source` 配置项：交易所来源（目前只有 binance）在装配时把 `TagSource` 设成来源名（`bootstrap/subject_sync.go`），股票任务为空、不按来源筛。
- `PlanDeploy.Namespace` 与 Collector 配置、moox.toml 里的 `namespace` 选项整体删掉，命名空间按空间 ID 现算（`packages/tencentenv/scf_namespace.go`）。Collector 配置严格解码，线上旧配置里的 `scf_plan.spaces.<空间>.namespace` 会让新 Collector 起不来：**发布前先重新渲染配置**（CLI 渲染整体替换 `scf_plan`，旧键随之消失）。
- 函数名长度只在建任务、改任务时校验（`PlanOptions.CheckFunctionNames`），计划生成不校验；只算补采函数名（比同地域的定时函数名长，补采地域又含定时函数的地域），所以切采集方式不用再校验。
- 附加字段按管线数据源过滤 `Fields`；建任务校验的报错带“（数据源 binance）”。
- collector-stream 运行时与本地执行端按**计划项名**做键（计划原文写按市场键）：改名交接期旧项与新项同一个市场键，按市场键做键只能留一项，旧项退订后约 1 小时的 1m 缺口（新测试发现）。按项名做键后两项各自按自己的份采集、无缝交接；指标、疑似下架、连接状态的 `Market` 仍用市场键。本地执行端的追踪号与写入来源 `FunctionName` 用项名（项名本身含市场键）。
- `NormalizedKline.TradeCountMissing` 带 `json:",omitempty"`：为假时不进 JSON，现有数据源的 K 线基线文件不变。
- 内置取数参数（market.yaml）按市场键写 `binance-spot`/`binance-swap`；查找按“越具体越优先”，内置的市场键值优先于用户按品种写的覆盖（第 6 节已知差别已写）。
- `PullStreamPlanReq.market` 没有调用方，保留不动。

审查后的修改（b05107c8d，见第 9 节“阶段 A 代码审查”）：
- 计划内函数（`plannedNames`）与定时函数引用（`timerFunctionRefs`，暂停与代码包升级用）跳过退役项（`Target` 为空）：交接生效后旧名函数是计划外函数，可按前缀删除；交接窗口里已生效计划的旧份 `Target` 不为空，仍在计划内。
- 币安带请求号的错误回执改为“请求失败”（关连接、退避重连、整条重订），只有 OKX 的 60018（标的不存在）记为被拒。
- 没有可用代码包时只看定时函数（`packageGate` 跳过补采函数）。
- 命令行帮助、协议与前端注释改成按命名空间认归属；推送连接表“市场”列加宽。

### 阶段 B 实施记录（2026-12-05）

与计划的偏差（有意为之）：
- 稳定币分组：现货 `groupId` 11、17 两组都记 `stablecoin`（计划原写只有 17）。12-05 实测：11 组是 USDC-USDT、PYUSD-USDT 等零费率对，17 组是 RLUSD-USDT、USDG-USDT、USDT-USD；放在普通费率组的稳定币（USD1、USDS 等）认不出来，写进已知差别。
- 进程级速率写在 `okx.yaml` 的 `api.endpoint_rps`（键 `candles`、`history-candles`），`SourceAPIConfig` 加了这个字段；不认识的键与非正数报错。
- 整次调用超时取下发值与默认 15 秒中较大的：下发值是按币安“一次调用一个请求”定的，OKX 一次调用要翻页、排进程级令牌。
- 提供方时间取收盘时刻（OKX 不给收盘时间）。
- 有起点的取数把终点收到第 limit 根之后，只翻需要的页，结果取最早的 limit 根（与币安 startTime + limit 一致）；没有起点时取最近的 limit 根，第一页多要一根（最新一根可能没定稿）。
- 交易所代码与按标的算出的写法不一致的产品跳过并记日志，不让整份快照失败。
- 推送周期只登记 `KlineSpec` 支持的 1m、5m、15m、30m、1h、1d：计划列的 3m、2h、4h、6h、12h 在 crypto 任务里建不了。
- 不带请求号的错误回执（实测 60012 非法请求就不带 id）只返回 `EventError`（记日志）：请求格式是固定的，不另处理。
- 测试样例是 12-05 本机经代理录的真实报文（订阅、退订回执，60018、60012，现货、永续的更新与定稿）；`notice`、`channel-conn-count-error` 用构造的报文。

真实地址验证（2026-12-05，本机经代理，一次性测试跑完即删）：
- 推送：全部 USDT 永续 1m 订阅，6 条连接、每条报文 1 个流，订阅峰值每秒 23 条（报文节奏受“等上一条回执再发下一条”与代理往返时间限制，不到每秒 50 条），全部订完约 40 秒（计划估 20 秒）；3 期 189 根定稿与 REST 逐根比对 0 处不一致。订阅耗时在交易机上复测（阶段 F），代理往返是主因。
- REST：收盘后返回定稿值的时间 0.46～2.64 秒（含代理往返，现货、永续相近），云函数取数推迟定为 3 秒，截止用空间默认的 15 秒。
- 审查期间补测：不存在的 instId 返回 HTTP 200 + `code=51001`（错误码分支能走到）；`history-candles` 写 `limit=500` 也只回 300 根且 `code=0`（单页上限变小时不会报错，所以停止条件改为空页）。

### 阶段 C 实施记录（2026-12-05）

- 交易状态：`tradingstatus.OKXSource` 按标的同步的 OKX 产品列表判定（live 记交易，其余记停牌，列表里没有的保留原值）；`newTradingStatusRunner` 对币安、OKX 两种来源统一装配，`TagSource` 设成交易所名，币安另带下架记录。
- 下架检测：`delist.OKX` 带 `Market`（spot/swap），现货请求 `instType=SPOT`、只认 `-USDT`，来源值新增 `OKX_SPOT_INSTRUMENTS`（事件校验与两个 proto 的注释同步）；交易模块、管理台不按来源值分支，不用改。
- `market.yaml`：`trading_status` 加 OKX 两行（第 27 分）；`scf_plan.markets` 加 `okx-spot`、`okx-swap` 的 `not_before_ms: 3000`。

### 阶段 F 发布记录（2026-12-05）

- 发布前：main 上 bf753c5b3..1d303518f 除 #361 外只有 README 改动（#357～#360），线上各组件在 bf753c5b3。币安推送基线：现货 399、永续 520，每期齐全。
- 顺序与时刻（PST）：12:40 Trade（交易机）→ 12:41 collector-stream（交易机）→ 12:43 Collector（控制机，新版 CLI `setup deploy` 重新渲染，`app.yaml` 已没有 `namespace`）→ 12:46 管理台（入口 `index-kza4kn3t.js`）→ 12:47 云函数代码包 `moox-collector-plan_1d303518f_57d5dd4c-…`。
- 币安交接：新 collector-stream 配旧计划照常推送（连接名已是 `binance-spot`、`binance-swap`）；Collector 换上后 04:44:10 CST 生成 crypto plan 5，04:45:15 生效，旧计划项的连接在交接窗口过后关闭；12:38～12:52 每期现货 399、永续 520，缺 0。
- **腾讯云账户余额不足**：Collector 换上后三个股票空间各生成新计划（A 股 plan 6、港股 plan 7、美股 plan 8），建新名函数全部返回 `FailedOperation.AccountInsufficient`（“创建失败：账户余额不足”），对账每分钟重试。补采函数同样建不出来：首次补历史固定走首尔、东京补采函数（OKX 这次的补历史卡在这里）；scf 任务的补采（港股）也卡住。推送与本地任务的平时缺口补采走交易机上 collector-stream 的本地执行端（`bootstrap/fetch_plan.go` 的 `backfillExecutor`），不受影响。执行端没就绪时分块退回待认领、退回这次尝试，不耗重试次数，充值后自动续跑。
- **股票空间这次走的是原地替换，不是追加一份**：线上是 12-05 周末全新安装的，三个股票数据集唯一的一份要到下个开盘才生效（A 股、港股 12-07 01:30 UTC，美股 12-07 14:30 UTC）。新计划把这一份原地换成新名函数的分配（`action=replace`），旧名定时函数 `Target` 为空，定时器当场停用（`Enabled=false`，cron 是占位的 `0 * * * * * *`）。第 5 节写的“交接窗口里旧名函数保留旧份”只适用于头份已经生效的情况。周末不开市，不丢数据；但新名函数要在各市场开盘前建出来，否则开盘后没有定时函数采集（建出来以后，缺的根由补采补齐）。充值后计划一生效，旧名函数就列在计划外，不用等开盘首期过完就能删。
- OKX 验收（不依赖云函数的部分）：建标签 `okx_swap`，同步到 287 个成员；建任务“OKX永续1分钟”（`dca7hbivka49oqnr84ng`，结果数据集 `dataset_dca7hbivka49oqnr84ng`），plan 10 于 04:50:10 CST 生效，3 条连接（100+100+87 个流）连到 `wss://ws.okx.com/ws/v5/business`，首期 20:52Z 起每期 287 根齐全；BTC、ETH、SOL、DOGE 共 6 根、另随机抽 20 个标的共 120 根，与 OKX `history-candles` 逐字段一致（`volume`=`volCcy`、`quote_volume`=`volCcyQuote`），`provider_symbol` 是 `BTC-USDT-SWAP` 这种写法，`trade_num` 不写。
- 第一个整点（21:13～21:28 UTC）：标签同步 `binance_spot`（21:13）、`binance_swap`（21:17）、`okx_swap`（21:19，与配置的第 19 分一致）都成功；交易状态检测币安（第 25 分）、OKX（第 27 分）两轮都没有告警，三个标签的成员交易状态与发布前完全相同（399、520、287 个全是 trading），OKX 没有误判停牌。检测成功且没有变化时不写日志，也没有改成员交易状态的命令可做正面验证，所以“OKX 这一轮确实跑过”是间接证据：它与标签同步共用 OKX 产品列表，同步成功说明经出口代理能访问 OKX，检测失败会记 `source check` 告警，两轮都没有。另外手工 `subjects sync` 后 RPC 会顺带把空间的交易状态检测全跑一遍（`rpc/subject_sync.go`），04:48 CST 建标签同步时已跑过一次，同样无告警。21:22～21:27 推送：币安每期 0 缺，OKX 每期 0 缺，5 条连接无重连；OKX 补历史 `failed_chunks` 仍为 0（执行端未就绪不耗重试次数）。
- 充值后（12-06 00:15 UTC 左右生效）：
  - 计划生效：港股 plan 7（08:16:25 CST）、美股 plan 8（08:16:36 CST）、A 股 plan 6（08:22:38 CST）。读回新名定时函数：A 股 3 个、港股 8 个、美股 10 个，存在、定时器开着且 cron 一致、标的分配哈希一致、代码包最新、环境一致。补采函数是补采分块第一次派到某个地域时才建（`klinecheck/backfill.go` 调 `EnsureBackfillFunctionIn`），没用过的地域在 `function list` 里显示为不存在、算进 drift（A 股南京、港股香港、美股南京、crypto 币安 4 个），属预期。
  - 删旧名函数：四个空间都先预览、再 `collector function delete --space-id <空间> --prefix moox-fetch-plan- --yes`，crypto 4、A 股 4、港股 12、美股 11，共 31 个全部删掉，与预期个数一致；之后四个空间的计划外函数都是 0。
  - 出口 IP 去重：只有 A 股配了（`markets/stockcn/market.yaml` 的 `egress_balance`，允许删建的时段是北京时间 15:10～次日 07:50）。plan 6 在 08:22 生效，刚过时段终点，Collector 会在当天 15:10 自动做，赶得上周一开盘。`probe-egress` 现读：A 股 3 个函数 3 个 IP，港股 8 个 8 个，美股 10 个 8 个（港股、美股按设计不做去重）。
  - 股票各市场的首期要到周一才能看（A 股、港股 12-07 01:30 UTC，美股 14:30 UTC）：目前只能说计划已生效、函数配置已对上，首期待验。
  - 港股补历史（与这次发布无关，老问题）：12-05 11:08 UTC 开始，东方财富一直断开补采函数，到充值时只完成 20/190 块；充值后积压分块一起放出，四个内地地域访问 push2his 全部 EOF，几秒内用完 5 次重试，13 块记失败，各地域进入冷却（见记忆里的港股断连与冷却说明）。补历史跑完后用 `collector kline backfill-retry` 重试失败块。美股补历史 8465/8466，失败的 1 块是 CNBC 给 CAT 2026-06-22 09:30 的价格 0.0000，发布前（12-05 20:39、12-06 00:22 CST）就失败了，也与这次发布无关。
  - OKX 1m 首次补历史：00:16 UTC 首尔、东京补采函数建好后开始跑，00:27 时 1143/14063，约每分钟 88 块，预计 02:35 UTC 跑完；失败 0，Collector 日志与云函数日志里都没有 50011。
  - 币安：`kline check` 12-05 00:00～12-06 00:30 UTC，现货应有 585732 根、永续 763360 根，缺 0（状态页 24 小时内各 1 个标的 3 根的缺口已由交易机本地执行端补齐）。
  - 建任务“OKX永续5分钟”（`dcaao5avka49oqnr84o0`，数据集 `dataset_dcaao5avka49oqnr84o0`），00:28 UTC 生成 plan 11，3 条 5m 连接（100+100+87 个流）。
  - 云函数 30 分钟验收：00:29:23 UTC `collector ingest-mode set --space-id crypto --dataset-id dataset_dcaao5avka49oqnr84o0 --ingest scf --yes`，plan 12，5m 生效周期 00:40Z。建出 12 个定时函数（首尔偶数号、东京奇数号，整组统一编号），每函数 25 个标的（全局 `symbols_per_function` 25，未超过 40），12 个函数 11 个出口 IP（首尔 000 与 010 共用）。
  - 云函数验收结果（00:40～01:05 共 6 期，期间 1m、5m 两份补历史同时在首尔、东京跑）：每期 12 个批次、287 项；取数 p50 约 2 秒、最长 2.27 秒，收盘后约 5.3 秒取完，定时器最晚 0.67 秒；50011 为 0（定时与补采都没有，共用 IP 的首尔 000、010 也没有）。1722 项里失败 5 项（每期 3、0、0、1、0、1），全部是 `no closed bar`：冷门标的（LA、QUANT、SPACE、ZETA、TRIA）收盘后约 5 秒内 OKX REST 还没定稿，3 次尝试用完后放弃，事后 OKX 已给出定稿；自动扫描（每 5 分钟）建补缺口作业，下一轮就补上（00:40 的 3 根由作业 3 块全成功补齐）。抽 BTC、ETH、SOL、DOGE 与上述 4 个冷门标的共 48 根，与 `history-candles` 逐字段一致（含补采补上的 4 根）。5m 补历史里 AEON 等上市前的区间在函数日志里记 `no closed bar`，分块按“行情源确认没有”结束，不算失败。
  - 观察（不改）：OKX 定稿比 12-05 经代理测的 2.6 秒晚，冷门标的偶尔超过 5 秒；把 `okx-swap` 的 `not_before_ms` 从 3000 调到 5000 大概能消掉这类失败，代价是晚 2 秒取完。OKX 默认走 stream，云函数方式只做功能验收（第 6 节），缺的根由补采补齐，先不调。
  - 01:11:22 UTC 切回 stream（plan 14，5m 生效周期 01:20Z）。01:22 UTC 12 个定时函数退役成计划外，按名字逐个删除（没用 `--prefix moox-crypto-okx-swap-`，那样会连首尔、东京两个补采函数一起删）：11 个当场删掉，首尔 004 第一次返回“已经有一个云端操作在跑”，01:27 读回已删，crypto 只剩 OKX 首尔、东京两个补采函数，计划外为 0。推送接手后 01:20、01:25 两期每期 287 根齐全（最后一根 1.5 秒内到），`kline check` 00:40～01:30 共 2870 根缺 0（云函数 01:15 那期 BLEND 缺的 1 根已由自动补缺口补上）。

## 9. 计划审查记录

### 第一轮（2026-12-05，独立 Agent，Fable 5.2 中等，审 v1）

逐条对照代码核实后的处理：

| 意见 | 结论 | 处理 |
|---|---|---|
| 大：`plan_desired.go:216` 品种唯一性校验不分执行端，OKX 与币安永续并存时整空间计划报错 | 成立 | 新增 P12。v2 曾改为“收窄到 scf 市场 + OKX 拒绝 scf、整空间切换跳过”；v3 按用户决定改为云函数也按市场键、整条删掉这个校验（4.7），v2 的特例全部取消 |
| 中：附加字段只按（市场，品种）匹配，OKX 永续能选上币安资金费率 | 成立 | 新增 P13、4.8 |
| 中：被拒的流每 10 秒重订，耗掉 OKX 每连接每小时 480 次额度 | 成立（`runtime.go:94` 每 10 秒 `Apply` → `manager.go:167` 唤醒 → `sync` 重订） | 新增 P14、4.9；另发现被拒记录不随流移出而删，一并改 |
| 中：REST 限速落不到每 IP | 成立 | 新增 P15；4.4 第 3 条改为包级进程级限速 |
| 中：4.6 口径不对，按单根 p99 判断会每期都缺 | **不成立**：审查人用的是 2.3 本机经代理的数（最大 5 秒）；2.4 交易机表的“最大”列就是每期最后一根的到达时间（1.41、1.46 秒），加提交预留 1 秒仍远早于截止 | 4.6 写明按每期最后到达时间判断；样本少，阶段 F 补看一天，超了调全局截止 |
| 中：计划项改名不是短暂重连，币安 1m 停一到两期 | 成立 | 阶段 F 第 2 条写明预期与核对；Collector 与 collector-stream 同一次发布；阶段 A 加过渡测试 |
| 小：`stream_plan.go:45` 的 `Market` 也取品种 | 成立 | 并入 P3 |
| 小：市场键含 `/` 会进追踪号与 `FunctionName` | 成立 | 市场键改用 `-`，只留一对生成/拆解函数 |
| 小：采集名单排除只按品种 | 成立 | 写进已知差别 |

另自查：没有只按 `source_id` 做键的地方（见第 3 节“不需要改的”）。

### 用户决定（2026-12-05）

用户问品种唯一限制能否去掉（OKX 可能用云函数补数据），并明确“新项目，不考虑兼容性和代价，一切以合理性为准”。据此 v3：
- 云函数侧也按市场键：定时函数名、补采函数名、归属匹配、补采名额与冷却、取数参数覆盖（4.7）；删掉品种唯一校验。
- 理由除了命名，还有一个正确性问题：补采名额与冷却按函数计，两家共用补采函数时，一家被某地域出口拒绝会把另一家一起冷却。
- 取消 v2 的“不支持云函数”标记、建任务拒绝 scf、整空间切换跳过 OKX；OKX 与币安一样支持三种采集方式。
- 新增范围：所有空间的云函数换名（发布时删旧名函数）、OKX REST 定稿时间实测、Monitor 旧序列清理。

### 函数名精简（2026-12-05 用户要求）

前缀 `moox-fetch-plan-` 精简为 `moox-`，补采函数的类型标记从前面移到末尾（`-backfill`），见 4.7。

### agy 审查（2026-12-05，审 v1，独立进行，没给它第一轮的结论）

逐条对照代码核实后的处理：

| 意见 | 结论 | 处理 |
|---|---|---|
| 大：品种唯一校验让整空间计划报错；应收窄到 scf 并禁止 OKX 切 scf | 问题成立，与第一轮相同；改法已被 v3 取代 | v3 函数名带数据源后整条删掉校验，OKX 可以用 scf |
| 大：首次补历史在配了补采地域时强制走补采函数，与“补历史走本地”矛盾，且会抢币安的补采名额与冷却 | 行为属实（`klinecheck/backfill.go:965-975`）；改法已被 v3 取代 | v3 接受补历史走补采函数，补采函数按市场键各一组，名额与冷却不再共用；阶段 F 云函数代码包同一次发布 |
| 大：`history-candles` 单页上限只有 100 | **不成立**：12-05 实测 `limit=300` 返回 300 根；依据的交易模块注释已过时 | 2.2 注明实测 |
| 大（附带）：一次 `FetchKlines` 内部翻多页，而 `FeedGuard` 只扣 1 个令牌、套 1 个 5 秒超时；按 1440 根预选接口在边界会漏根 | 成立 | 4.4 第 3 条：整次调用超时 15 秒、每页 5 秒、每页取包级令牌；改为先 `candles`、不足一页再切 `history-candles` |
| 大：配置的分类一个基础币都没命中时标签同步整轮失败，OKX 没有外汇、债券产品 | 成立（`tag_runner.go:304-308`；实测永续 544 个无外汇债券） | 4.4 第 5 条加 `non_crypto`，默认剔除改为 `non_crypto,stablecoin` |
| 大：被拒的流每 10 秒重订 | 成立，与第一轮相同 | 已在 4.9 |
| 中：建连额度是滑动窗口，“每 5 秒 5 次”启动时两个来源会一下放出 10 次；订阅节奏按来源共用，每秒 20 条订 1000 个流要 50 秒，超过首份计划 30 秒提前量 | 成立（`manager.go:104,259,502-540`、`plan_record.go:22`） | 4.4 第 2 条：每来源每秒 1 次建连、每秒 50 条订阅，阶段 B 实测；不采纳“一条报文订多个流再在来源里按 id 聚合回执”：失败回执不带 `arg`，要从报错文字里解析标的，复杂且脆 |
| 中：计划项改名的交接窗口内币安漏一期；建议解码已生效计划时把旧名归一 | 问题成立，与第一轮相同；不采纳归一（兼容代码） | 阶段 F 接受一次性缺 1～2 根、由补采补回 |
| 中：资金费率未按数据源隔离 | 成立，与第一轮相同 | 已在 4.8 |
| 中：`Instrument` 没有 `ExpTime`，4.3 按 `expTime` 判退市做不到；`preopen` 前后矛盾；下架公告检测漏了 OKX 现货 | 三点都成立 | 4.3 去掉 `expTime` 规则、`preopen` 统一在快照排除；补 OKX 现货下架公告检测（阶段 C） |
| 小：任务名超过 10 个字时结果数据集显示名回落为“采集结果”，同空间第二个会重名 | 属实（现有行为） | 阶段 F 第 3 条用短中文任务名 |
| 小：OKX 会夹推 `channel-conn-count` 等事件 | 合理 | 4.4 第 2 条 `Decode` 处理 |
| 小：数据浏览页两家永续都显示“永续” | 属实 | 写进已知差别 |
| 小：出口探测写死币安 | 属实 | 已在已知差别 |
| “同意”部分提到的 `t_collector_instrument_status` 主键扩为（空间，品种，数据源，标的） | **不存在这张表**：交易状态记在 Storage 的标签成员上（`t_subject_tags.c_trading_status`，`tradingstatus/runner.go:3`），OKX 与币安是不同标签，本来就不会互相覆盖 | 不处理 |

### 改动章节复审（2026-12-05，独立 Agent，Fable 5.2 中等，审 v4 新增部分）

逐条对照代码核实后的处理：

| 意见 | 结论 | 处理 |
|---|---|---|
| 大：升级后用 `collector function delete` 删旧名函数走不通（`belongs` 拒绝、前缀必须是新前缀、计划外扫描看不到）；计划写的“旧定时器不会被停用”也与代码不符 | 成立（`plan_cloud.go:602-607,639,461`；`plan_advance.go:252-253` 对 `Target` 为空的项停定时器） | 先改为“旧版本下暂停、按旧前缀预删、升级、恢复”，定向确认时被指出不行（见下）；最终改为归属按命名空间、升级后交接完成再删（4.7、阶段 F） |
| 中：计划内补采函数怎么枚举数据源没写，否则所有补采函数都显示成计划外 | 成立（`plan_cloud.go:433-438`）。附带说的“`disableUnplanned` 每轮对它们起停定时器操作”**不成立**：补采函数没有定时器，`plan_fleet_verify.go:284` 直接跳过 | 4.7：数据源取已生效与未生效计划全部计划项的市场键 × 补采地域；阶段 A 加测试 |
| 中：4.9 把所有被拒都当永久，暂时性错误会让一个流静默只靠补采一整天 | 成立（`stream/delist.go:66-69`、`rpc/stream_collector.go:169`） | 采纳“只有 60018 记被拒，其余错误让这次订阅失败、走重连”：`Decode` 返回带请求号的 `EventError`，回执区分被拒与请求失败；不加时间戳与重试计时 |
| 中：补历史走补采函数时 `history-candles` 限速必然超（每函数 4 个并发分块 × 每实例 8 次/秒） | 成立（`SeedFunctionLimit`、`history_seed.go:20`；实例共用出口 IP 未核实） | `history-candles` 默认降到每秒 2 次，`candles` 保持 15；阶段 B 在首尔、东京测 4 个并发分块的 50011 次数与出口 IP。另查了交易模块：只在组合页展示里把 OKX 公开 K 线当备源，不在下单路径 |
| 中：4.8 的 `ExtraFieldIDs` 不能跟着过滤，否则 OKX 任务带 `funding_rate` 时静默不取 | 成立（`kline_fields.go:114-119`、`marketwiring/fields.go:38-40`） | 4.8 改为只过滤 `Fields` |
| 小：计划外函数按补采前缀判类型 | 成立（`plan_cloud.go:550`） | 4.7 改按 `-backfill` 后缀 |
| 小：`PlanFleetMarker` 改名后无用 | 成立 | 删掉 |
| 小：“序号按地域各自编号”与代码不符 | 成立：序号整组统一编号、地域按序号轮流（`plan_desired.go:333-336`） | 4.7 改写地域段的理由（仍保留，理由见 4.7）；向用户更正 |
| 小：函数名超长在 `BuildDesiredState` 报错会让整空间计划停更 | 成立 | 改为建任务、改采集方式时校验 |
| 小：股票空间函数名里的数据源是标签来源 | 属实 | 写进已知差别 |
| 小：内置默认值改成市场键后，部署配置按品种写的覆盖对币安不生效 | 属实（`fetch_plan_config.go:212-232`） | 写进已知差别 |
| 小：`non_crypto` 应写成“`instCategory` 非空且不等于 1”，现货是否带该字段未核实 | 采纳；12-05 实测 USDT 现货 498 个都带（加密 300、股票 196、商品 2） | 4.4 第 5 条 |
| 小：“不足一页”要按过滤 `confirm` 前的原始行判断 | 成立 | 4.4 第 3 条 |
| 小：订阅耗时的已知差别只写了每秒 20 条的情况 | 成立 | 已知差别补上两种情况 |
| 小（现有问题）：CLI 认分片命名空间是 `-ns<N>`，Collector 生成的是 `-plan-<N>` | 成立（`setup_functions.go:42`、`plan_reconciler.go:105`） | 4.7 顺手修 |
| 小：阶段 F 核对股票空间新函数的出口 IP 去重在开盘前做完 | 采纳 | 阶段 F 第 2 条 |
| 补采侧只有 `functionKey` 要改，补历史的地域与优选地域按品种取即可 | 成立（`seed.go:95`、`function_cooldown.go:151` 都是部署配置） | 4.7 去掉“优选地域改为市场键” |

### 定向确认（2026-12-05，同一审查人，只看 v5 的改法）

| 改法 | 审查人意见 | 处理 |
|---|---|---|
| 阶段 F：升级前暂停、按旧前缀预删旧名函数，再升级、恢复 | **不同意**：恢复后第一份新计划里旧名项有旧份（`composeTarget`，`plan_record.go:567-570,614-617`），`Target` 不为空就 `startEnsure`（`plan_advance.go:251-259`），会按旧名把定时函数重建出来，退役后只停定时器不删，新版本又删不掉。建议 `belongs` 加“在本空间自己的命名空间里”，或升级前停用股票空间的 scf 任务 | 成立（核对代码属实）。采纳按命名空间判断归属，并更进一步：命名空间固定为 `moox-<空间>-plan`、去掉覆盖选项，删掉按名字猜归属的整套代码（命名空间可被覆盖或共用时，按命名空间判断不安全）。阶段 F 改为不暂停、不预删，交接完成后用新版本按前缀删。审查人另提的“交接窗口新旧并存超过每个命名空间 50 个”已用线上 12-05 的函数数排除（每个命名空间最多 11 个） |
| 计划内补采函数按计划项市场键枚举；计划外类型按 `-backfill` | 同意；并更正上一轮的附带说法（`plan_fleet_verify.go:288` 跳过没有定时器的函数） | — |
| 只有 60018 记被拒，其余回执判请求失败、走重连 | 同意（在 `conn.go:181-190` 的等待通道加一种结果） | — |
| `history-candles` 每秒 2 次 | 同意 | — |
| 只过滤 `Fields` | 同意 | — |
| 函数名长度改在建任务、改采集方式时校验 | 同意；补采函数名比定时函数名长 5 个字符，而且 stream 任务的首次补历史也会用到，要一起算 | 4.7 已写“最长的定时、补采函数名” |
| 保留地域段 | 同意 | — |
| 小问题全部采纳 | 同意 | — |

按命名空间判断归属的再确认（同一审查人）：同意，无大问题。中等（未核实）：去掉覆盖后同一云账号同一地域不能再有两套同空间 ID 的环境——本机没有 `moox-e2e` 等第二套环境，单用户一套生产，写进已知差别。小问题采纳：命名空间规则只留 `packages/tencentenv` 一处；线上函数已核对全部在 `moox-<空间>-plan`（12-05 `collector function list`）；阶段 F 示例固定写 `--prefix moox-fetch-plan-` 并先 `--dry-run`；手工放进命名空间的函数写进已知差别；测试里 `default`、`legacy`、`moox-collector` 等命名空间样例跟着改。

### 阶段 A 代码审查（2026-12-05，独立 Agent Fable 5.2 中等 + agy，并行，审 ec511cc80）

两边都没有大问题。中问题（两边对齐后采纳，修复在 b05107c8d）：
- Agent：币安带请求号的错误回执被解成“被拒”，一批最多 100 个流要等重连或 24 小时轮换才重订。改为请求失败。
- agy：退役项（`Target` 为空）在计划生效后仍算计划内：旧名函数不进计划外、被标成补采函数，删后记不一致，代码包升级每 2 分钟仍去查它。改为跳过退役项，并补交接窗口内外的断言。
- agy：关键路径缺测试（`ProviderCode`、非币安不带 `pair`、OKX 永续选资金费率被拒、函数名校验参数）。已补。

小问题：
- 采纳：`packageGate` 跳过补采函数；命令行帮助与协议注释残留旧归属说法；阶段 F 删除命令写成了不存在的 `--dry-run`（默认预览、`--yes` 才删）；推送连接表市场列偏窄；moox.toml 残留 `namespace` 写进发布步骤；文档残留放阶段 D。
- 不采纳：切到 scf 时校验函数名（补采函数名最长，建任务时已校验，两位审查人同意）；配置里的市场键转小写（原来按品种写时也不转，配置说明写小写）。
- 接受（不改）：交接窗口里新旧两项的指标互相覆盖；没写 `sync.source` 的 crypto 标签不再做交易状态检测；第一个补采函数在首次读回前可能短暂显示为计划外。

复审（同两位审查人，只看 b05107c8d 的修复差异）：都无大、中问题，并确认退役项不进暂停范围没有问题（退役计划生效前它的停定时器已确认，之后作为计划外函数由 `disableUnplanned` 兜底）。小问题采纳两条（`disableUnplanned` 注释残留、`packageGate` 跳过补采函数补断言，dc84463cc）；接受一条：旧名补采函数 `moox-fetch-plan-backfill-…` 不以 `-backfill` 结尾，阶段 F 删除之前在运行状态页显示为计划外的定时函数。

### 阶段 B 代码审查（2026-12-05，独立 Agent Fable 5.2 中等 + agy，并行，审 dc84463cc..d4b159f7d）

agy 无大、中问题；Agent 无大问题、中问题 1 条。对齐后的处理（修复在 006c8ab74）：
- 中（Agent）：`history-candles` 不足一页就判上市，单页上限一旦比 300 小会悄悄少数据，翻页上限用完也直接返回部分结果。agy 按单页 300 推演认为没问题，没有考虑上限变小；补测 `limit=500` 只回 300 根且不报错，采纳：只在空页时判上市，翻页用完报 `ErrProtocol`。
- 小，两边都提：`streams_per_message` 可配成大于 1，而回执配对只在 1 时正确。采纳：`Limits` 写死 1，删掉配置项，`okx.yaml` 写了就报错。
- 小（Agent）：轮换遇新被拒就中止，而 OKX 不断开旧连接，轮换窗口里会每个检查周期新建连接重订，直到标签同步移走该标的。采纳：照常轮换、记成被拒（目前只有 OKX 的 60018 会产生被拒）。
- 小（agy）：`channel-conn-count-error` 不带 `code`、`msg`，日志是空的。采纳：原样记整条报文。
- 小（Agent）：本地执行端并发调大后补采分块会一起等不到令牌。只在 `okx.yaml` 注释与文档写明核算方法。
- 不采纳：非 2xx 不解析错误码（实测 51001 是 HTTP 200）；实时取数遇空页多打一次 `history-candles`（只影响 scf 模式的停牌标的）；scf 模式每函数标的数受 15 次每秒限制（已在已知差别，写进文档：切 scf 前把 `symbols_per_function` 调到 40 以内）。

### 阶段 C 代码审查（2026-12-05，独立 Agent Fable 5.2 中等 + agy，并行，审 8c5930fa0，挪到分支后为 e307922b7）

两边都无大、中问题。小问题采纳（7ace707c4）：装配测试里币安与 OKX 的 stub 区分开（原来两份相同，绑错来源测不出来）；`delist` 包注释、`DelistConfig`、`markets.Config.TradingStatus`、`eventbus_test`、`render.go` 里“三个来源”“OKX 永续”“每个 market_type 一条”的过时说法。

### 阶段 B、C 修复复审（2026-12-05，独立 Agent Fable 5.2 中等 + agy，并行，只看 006c8ab74 与 7ace707c4）

Agent 无大、中问题：按单页 300 逐种情况推演（实时一期、1000 根跨 1440 根边界、跨上市、无起点取最近 N 根），翻页上限 `limit/300+3` 是紧的但够用；rotate 去掉中止后被拒记录、`subscribed`、`Ready` 一致，没有新增反复建连的路径。小问题：推送分片的流全部被拒时轮换一直不成功（改动前就有，写进已知限制）；`okx.yaml` 注释的“约 4 页”改成 4～6 页（随阶段 D 提交）；轮换测试没断言建连次数（连接寿命 300 毫秒本来就在连续轮换，不补）。

agy 无大、中问题：按单页 300 推出翻页上限在跨上市、整页耗尽再切换等最坏组合下总页数恒不超过 `limit/300+3`（`limit=1000` 为 6 页，刚好够）；rotate 的 `conn`、`subscribed`、`rejected` 在同一把锁内替换，新被拒的流之后只在重连、下次轮换或移出再加回时重试；`okx.yaml` 的限速核算注释准确。小问题 1 条：空页时游标倒退检查靠 `oldest` 零值小于正时间戳成立，建议加 `oldest != 0`。不采纳：游标是毫秒时间戳，不会是负数。

结论：阶段 B、C 审查通过。

### 阶段 D 文档审查（2026-12-05，独立 Agent Fable 5.2 中等 + agy，并行，审 7ace707c4..928b45562）

两边都无大问题。agy 中问题 1 条：`moox.toml.example` 改了注释没更新 `configinit` 的金样，`make verify` 卡在 `TestSubmitWritesTheFileAndEndsTheSession`（全量本地校验也发现了），重新生成。
小问题采纳（ec9fd0ff2）：`moox.toml.example` 港股、美股段还写“命名空间默认”（两边都提）；`docs/实现状态.md` 的计划外函数与交易状态来源、README 的加密货币行情只写币安；采集文档补“按市场的取数参数不在 `moox.toml` 里”，并说清字段逐级取值的实际效果（内置市场键已写的字段按品种盖不掉，没写的字段按品种对各家都生效）；交易状态已知差别补“crypto 标签还要 `sync.source` 与交易所相同”；skill 示例的 `subjects sync` 加 `--tag-id okx_swap`，免得连币安一起同步；`subjects sync` 的命令帮助不再只写币安、东财（命令索引随之重新生成）。
agy 的输出在第一条小问题处截断，两边已无大、中问题，没有为剩余小问题重跑。

### 阶段 E 整体总审查（2026-12-05，独立 Agent Fable 5.2 中等 + agy，并行，审 730ee6143..ec9fd0ff2）

两边都无大问题；键的一致性、币安行为不变、OKX 端到端都核对通过。对齐后的处理：
- 中（Agent）：控制机 Collector 的 `app.yaml` 一定带旧 CLI 渲染的 `namespace`，新 Collector 严格解码起不来。改阶段 F：必须用新版 CLI 重新渲染配置。
- 中（Agent，我核对 `trade/internal/eventconsumer/delist.go` 也得出同样结论）：旧 Trade 收到 `OKX_SPOT_INSTRUMENTS` 下架事件会 TERM 丢弃，Collector 只发一次。改阶段 F：Trade 最先发布。
- 中（agy）：休市时旧名定时函数要到下个交易日开盘首期过完才退役，提前删会被重建；`config set` 删不了键。改阶段 F 的删除判据与 namespace 的查法。
- 中（agy）：推送方式下建周线、月线任务（或整空间切到 stream）没被拦住，入库后 `BuildDesiredState` 报错、整个空间的采集计划都算不出来（改动前就有，这次文档写了 OKX 支持周线、月线，更容易踩到）。采纳（64213501a）：建任务与切换采集方式时检查频率。改任务不能改采集参数与采集方式，所以只有这两个入口。
- 小，采纳：推送连接日志打市场键（agy）；升级交接测试用真实的旧五段串市场字段（agy）；发布顺序写明 collector-stream 先于 Collector（Agent）；先用 5m 任务试补采函数（Agent）；删除预期个数（Agent）；`config/setup/README.md`（Agent）、`monitor-attention.md`、`出口代理.md`、SCF 运维命令 `--namespace` 说明（agy）的残留说法；运行状态测试的 Prettier 格式（本地全量校验发现）。
- 不采纳：OKX 任务显式选 `trade_num` 时拒绝（只影响手工 `kline check --deep`，文档已写 OKX 不给成交笔数）；指定标签同步后只检测对应交易所的交易状态（币安每小时本来就拉一次，多一次可忽略）；定时函数旧名换新名的专门交接测试（Agent，交接走的是已有的退役路径，周末在线上直接观察）；`localexec` 两个市场键并存、`[[scf_plan.spaces]]` 禁 `namespace` 的单测（agy，前者 Agent 已核对按项名区分，后者是通用的严格解码）。

### 阶段 E 修复复审（2026-12-05，独立 Agent Fable 5.2 中等 + agy，并行，只看 ec9fd0ff2..64213501a）

两边都无大、中问题：校验在 `ResolveIngest` 定下采集方式之后、建结果数据集之前，与 `plan_desired.go` 用同一个判断，scf/local 与 1d 及以下不受影响；整空间切换在改库前整体检查。
小问题不采纳：补 1mo、1d、local 建周线的对照断言（测试桩的结果数据集固定是 1m，正向用例要改桩；月线与周线走同一个判断）；建连限速等待日志也带市场键（限速按来源共用，日志少见）；已有任务参数解析失败时的错误码。

结论：阶段 E 审查通过。
