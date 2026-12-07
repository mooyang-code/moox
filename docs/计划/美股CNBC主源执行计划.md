# 美股 5m 改用 CNBC 为唯一数据源执行计划（2026-11-24，第四版定稿：用户改为只用 CNBC；复审没有大、中问题）

> **第五版（2026-11-24 编码时）的变化，以这里为准：**
> - T0 实测（本机直连）：CNBC 16:00 及之后的 1M 成交量不可信（11-23 NVDA 16:00 那根 32.7 亿股，全天日线 7.8 亿；MSFT 1.37 亿，日线 3040 万），不能用来补收盘竞价。用户选**收盘那根完全不改写**：3.2 整节作废，不请求日线，16:00 那根 1M 丢掉；`refetch_after_close_minutes` 维持 20。
> - `adjusted` 与 `unadjusted` 返回相同（KO、AAPL 一年前日线），用 `unadjusted`。
> - 1M 回看：2025-12-24 有、2025-11-24 没有，声明 300 天；单日 1M 一次取全（391 根含 16:00）；多天区间会带盘前盘后，数据源按 5 天一段请求。
> - `BRK.B`、`BF.B` 写点能取，`BRK_B` 为空；SPY、CBOE 能取。
> - 结算延迟：纽约 10:35 边界 30 只，边界后 2 秒最后一分钟都已在且与 60 秒后相同，维持 5 秒。
> - 成交量口径：10 只 × 5 天常规时段 CNBC ÷ 新浪 0.58～1.0（不含 16:00 那根）；成交额 均价估算与新浪比中位数约 −0.1%，最差 −2.7%。
> - 编码分支 `feature/us_cnbc_source`（worktree `../moox-wt-cnbc`）。

第四版的变化：用户 11-24 晚决定美股 K 线**只用 CNBC，不再用东方财富**（连备源也不要）。第三版里与东方财富备源有关的内容（折扣系数 k、`AmountMultiplier`、候选链修正）全部删掉，改为删除美股的东方财富 K 线源。第三版备份在 scratchpad 的 `美股CNBC主源执行计划-v3.md`。

前三版的审查（Fable 5.2，中等强度，两轮）：第一轮 1 个大问题、6 个中问题，第二轮 1 个中问题，都已改。其中大问题 1（备源的断连错误盖掉主源“确认没有”）和中问题 2（强制重取会落到东方财富）只在有东方财富备源时成立，第四版没有备源，不再需要。

## 1. 背景

美股 5m 现在只有东方财富一个源（`modules/collector/config/markets/stockus/route.yaml`），没有备源。

- **港股 11-23 先例**：2026-11-23，港股的东方财富从南京、香港多个出口 IP 成片断开（`docs/模块/采集.md` 第 4c 节）。
- **美股 11-24 实测**：北京时间 22:45～22:53，从南京 A 股函数 000、001、002 请求东方财富美股 `push2his`（1m、5m）。
  - 180 个请求全部在约 0.39 秒时被断开（EOF），一根都没拿到。
  - 生产代码访问的也是这个地址，所以这几个南京出口当时取不到东方财富的美股。
- **CNBC 的实测**，结论见 `docs/计划/美股盘前数据源调研.md` 第三至五轮和末尾的“补充”：
  - 南京云函数一次成功率 99.6%：503 只同时取，499 只成功，失败的是零星超时，没有 429、403。
  - 本机和控制机并发 64、约 6000 次请求，一次都没失败。
  - 用 1M 合成的 5m 与 CNBC 最终的 5M 完全一致（503/503）。5M 接口滞后 2～3 分钟。
  - 能按日期区间取历史：5M 一年前、1M 半年前仍有。
  - 成交量约为全市场的八成，盘前约五成；没有成交额。
- **收盘竞价的实测**：11-24 本会话取了 11-20 的 CNBC 1M 和日线，这次的数字还没写进调研文档，T0 第 1 项补写。
  - 收盘竞价的量放在开始时刻 16:00 的那根 1M 里。
  - 但那根的收盘价不是正式收盘价。
  - 16:01 之后每分钟只有几千股。
  - 11-20 的数字：

| 标的 | 16:00 那根 1M 的量 | 16:00 那根 1M 的收盘 | 正式收盘 | 日线 |
| --- | --- | --- | --- | --- |
| AVGO | 11,008,840 | 305.57 | 304.41 | 日线 `/harmony/app/bars/AVGO/1D/20261120000000/…/adjusted/EST5EDT.json`：收 304.41，量 58,535,719 |
| MSFT | 15,878,369 | 484.20 | 484.52 | |
| AAPL | 16,658,687 | 344.65 | 342.56 | |

**用户 11-24 的决定**：

- 出于请求稳定性，美股统一用 CNBC 为数据源（白天先定 CNBC 为主、东方财富为备，晚上改为**只用 CNBC，不用东方财富**）；
- CNBC 的成交额用成交量与平均价格估算。

## 2. 目标与范围

- 新增美股 CNBC 数据源：取 1M，在本地合成 5m。
- 路由只有 CNBC 一个源，删除美股的东方财富 K 线源（`sources/stockus/eastmoney`、`sources/eastmoney.yaml`）。
- 请求到当天收盘那根时，用收盘竞价的量和正式收盘价改写这根（行键纽约 15:55，半日市 12:55）。
- 线上美股的已有数据清空，按 CNBC 重新补历史。

不做：

- 盘前盘后：交易时段仍是 09:30～16:00，与现在相同。
- 备源：CNBC 失败时这一期缺数，等自动补采；CNBC 能补约半年，比东方财富的 21 天长。
- 标普 500 成分的交易所对照：现在由控制机翻东方财富美股列表（`sources/stockus/exchangelist`，标签 `sync.source: eastmoney`），这是标的同步，不是 K 线，这次不动。用户 11-24 定先不动（见第 5 节）。
- CNBC 报价接口（`restQuote`）。

## 3. 设计

### 3.1 CNBC 数据源 `sources/stockus/cnbc`

**登记**

| 项 | 取值 |
| --- | --- |
| provider id | `cnbc` |
| source_id | `stockus_cnbc_http` |
| 配置文件 | `config/markets/stockus/sources/cnbc.yaml`。`marketwiring/pipeline.go` 要求链上每个来源都有启用的配置 |
| 登记位置 | `sources/catalog/catalog.go` 的 `routedEntry` |
| 主机 | `ts-api.cnbc.com` |
| 周期 | 只有 5m |
| `TimestampMode` | `open`：流水线只校验这个值，行键由数据源给的 `BarStart` 决定，CNBC 直接用开始时刻 |
| `CompleteOHLCV` | true |
| `HasAmount` | true（估算值，见 3.3） |
| `History` | `SupportsArbitraryRange: true`：CNBC 按精确区间取，区间开头那根没有成交时，不应判成覆盖失败（`marketdata/types.go:207-226`）。起点早于实测的 1M 最早日期时，数据源直接报 `ErrHistoryOutOfRange` |
| 交易所 | `KlineSpec.Exchanges` 仍声明 `XNAS`、`XNYS`、`XASE`（请求带着交易所，不声明会被判不支持，`marketdata/types.go:149-151`）；交易所不拼进 URL |
| 代码 | 代码原样写，例如 `BRK.B`。T0 实测核对 |

**请求**：`GET /harmony/app/bars/{代码}/1M/{开始}/{结束}/adjusted/EST5EDT.json`

- 开始、结束按纽约时间写，格式 `yyyyMMddHHmmss`。
- 现在的东方财富源用的是不复权（`fqt=0`），换源后口径要保持一致。实施前用一只近期分红或拆股的标的核对 `adjusted` 会不会改价：
  - 会改价时，换成不复权的写法，URL 里这一段的取值要先实测；
  - 没有不复权的写法时，回来找用户定。
  
  这一项决定历史价格的口径，必须编码前确认（T0）。
- 必须带浏览器 User-Agent（`Mozilla/5.0 …`），否则 Akamai 返回 403。
- 补采的分块最多是一只标的的一个交易日（`klinecheck/check.go:474-477` 按不连续处断开），所以一次请求最多是一天的 1M（约 391 根）。`max_bars_per_request` 写 78 即可，流水线和补采都不读它。

**合成 5m**（调研第四轮已用 503 只验证）：

- 开盘取第一根 1M 的开盘，收盘取最后一根 1M 的收盘，最高、最低取极值，成交量求和。
- 一根 5m 里缺几分钟的 1M（那一分钟没有成交），照常合成；5 分钟都没有成交就不出这一根，与东方财富一致。
- 只返回已经收完的 5m，即 `now` 不早于这一根的结束时刻。
- 区间里一根都没有、且区间已经过去时，报 `ErrNoClosedBar`。规则与现在 `sources/stockus/eastmoney/provider.go` 的 `FetchKlines` 相同（那个文件在 T2 删掉，实现时先照抄再删），这样全天停牌、已退市的标的不会卡住补采。

**结算延迟**：

- 现在是 5 秒（`settle_delay_ms`、`not_before_ms`）。调研里最早一次取数是边界后 8 秒，5 秒没有直接证据。
- 最后一分钟的 1M 还没发布时，数据源分不清“没成交”和“还没出”，会写出收盘价错、量偏少的根，要到 16:20 整天重取才改回。
- 所以按 T0 第 2 项的实测定这两个值。截止是收盘后 90 秒，多等几秒没有代价。

### 3.2 收盘那根的改写

**问题**：CNBC 把收盘竞价的量放在开始时刻等于收市时刻的那根 1M 里，即 16:00 那根，半日市是 13:00 那根。按交易时段合成时，这根不在时段内，会被丢掉。合成出来的收盘那根因此有两个问题：

- 少了收盘竞价的量；
- 收盘价取的是最后一分钟 1M 的收盘，与正式收盘价最多差约 0.5%。

**触发条件只有一个**：请求区间包含当天收盘那根，而且 `now` 不早于“收市时刻 + 1 分钟”，就改写。

- 收市时刻取 `packages/barclock` 给出的当天实际收市时刻，代码不写死 16:00。
- 请求 1M 的区间终点相应延长 1 分钟。

**改写的内容**：

- **成交量**：加上开始时刻等于收市时刻的那根 1M 的量。这一分钟里混进的盘后成交只有零头，已接受。
- **收盘价**：用 CNBC 当天日线的 `close`。
- **最高、最低**：用正式收盘价扩展。16:00 那根 1M 的最高、最低混了盘后成交，不用。
- **成交额**：加上“收盘竞价的量 × 正式收盘价”。

**取不到日线时**：

- 日线请求失败：整次请求报错，由分块重试。
- 日线里没有当天那一根：只加量，不改收盘价，记一条警告日志。

**会在哪几条路径上发生**：

- **实时那一期**：16:00:05 那一期的区间只到 16:00，不会触发，写的是不含收盘竞价的值。
- **重试或自动补采**：实时重试拖到 16:01 之后，或者 16:02:30 起的自动补采取到这一根时，也会改写，并多发一次日线请求。这时 16:00 那根 1M 或日线可能还没定稿，16:20 的整天重取会再改一次。写进已知差别。
- **整天重取和事后补采**：一定会改写。

**`refetch_after_close_minutes` 取多少**：

- 现在的 20 分钟，是按东方财富约 16:16 才把竞价并进来定的。
- 改成 CNBC 后能不能提前，看 T0 第 1 项的实测：16:00 那根 1M 与日线在 16:20 时是否已经出现、是否定稿。

### 3.3 成交额估算

CNBC 没有成交额，按每根 1M 的“成交量 × 平均价”求和：

- 平均价取 `(开 + 高 + 低 + 收) / 4`；
- 收盘竞价那一分钟按“量 × 正式收盘价”算（3.2）。

估算误差没有测成：本来要拿东方财富的成交额对照，但它在南京被断开了。实施时用新浪 5m 的成交额（如果有）抽查一次，误差写进已知差别即可，不作为上线门槛。

**`amount_quality` 的取值**：现在只有 `reported`，以及腾讯 A 股用的 `estimated_close_x_volume`（收盘价 × 量）。

- 改成一个通用的 `estimated`，表示“上游没有成交额，这是估算值”；各来源的算法写在文档里。
- 审查已核对，只有采集模块按这个字符串写（`marketfetch/kline_pipeline.go:751`）。因子、Storage、管理台只把它当字段名，没有按取值判断的代码。
- 要改的地方：
  - `kline_pipeline.go:751`，以及 `:773` 的注释；
  - `marketdata/kline.go` 的注释；
  - `sources/stockcn/tencent/provider.go:76`、`resample/bar.go:63` 的注释；
  - `marketfetch/stock_amount_test.go:31`；
  - `config/markets/stockcn/route.yaml`；
  - `docs/模块/采集.md`；
  - `modules/collector/docs/行情接口目录.md`。
- A 股函数要到下次传 stockcn 代码包时才换成 `estimated`，期间新旧两种取值并存。写进已知差别，不为此单独传包。

### 3.4 路由与删除东方财富美股源

**路由**（`config/markets/stockus/route.yaml`）：

```yaml
- frequency: 5m
  providers:
    - {id: cnbc, source_id: stockus_cnbc_http, weight: 1, role: primary}
```

- 只有一个源：熔断阈值走已有的单一来源口径（`marketwiring/pipeline.go:76-79`），不用改。
- CNBC 报 `ErrNoClosedBar` 就是最终结论，补采按“行情源确认没有”处理，不存在被备源错误覆盖的问题。
- 整天重取只有 CNBC 可用，不会被别的源覆盖。

**删除东方财富美股 K 线源**（项目不需要兼容旧版本，按“主动清理过时代码”）：

- 删掉 `internal/sources/stockus/eastmoney/` 整个目录（含 `daterange.go` 与测试、testdata）、`config/markets/stockus/sources/eastmoney.yaml`、`catalog.go` 里的登记。
- `eastmoneykline` 共用代码里只为美股存在的部分一并清掉：`DateRange` 回调（只有美股用，见 `client.go:87-91` 的注释）以及“写了 DateRange 的市场容错多带的根”这类分支；实施时逐个确认没有别的调用方再删。
- 保留：`sources/stockus/exchangelist`、`datahub`、`nasdaq`；标签的 `sync.source: eastmoney`；`config/setup/metadata.yaml` 里 stockus 的 `eastmoney` 数据源；`jobs/kline/definition.go:43`。任务校验和结果数据集的 `data_source_id` 按标签的数据源走，取数按路由走（`marketwiring/handler.go:37-41`、`marketfetch/plan.go:54-60`），删掉 K 线登记不会断。
- 连带变化：目录里没有 stockus 的 `eastmoney` K 线登记后，采集计划里美股的分组名从 `eastmoney/stockus_http` 变成 `eastmoney/eastmoney`（`fetchplan/task_groups.go:163-168`），只是名字，不参与取数；`market_registry_test.go:77` 的期望值跟着改。
- `eastmoneykline` 里删掉 `DateRange`：字段 `client.go:87-91`、跳过分支 `client.go:200`、`outsideRequest`（`client.go:282-291`）；`client.go:165-168` 改为直接调 `UTCDateRange`，`:85`、`:89`、`:148-150` 的美股注释一起改。

### 3.5 限速与并发

`cnbc.yaml` 的 `rate_limit`：

| 项 | 取值 | 依据 |
| --- | --- | --- |
| `scope` | `egress_ip` | |
| `requests_per_second` | 50 | 单函数 50 只、并发 16；实测并发 64 都没触顶 |
| `burst` | 20 | |
| `max_concurrent` | 16 | 与 `scf_plan.symbols_per_function: 50` 配合，3～5 秒取完 |
| `cooldown` | 1s | |
| `request_timeout` | 3s | 南京实测 p90 约 1.4～1.8 秒，零星超时靠重试 |

- 重试沿用每源尝试次数，不另加。
- 每个包含当天收盘那根、并触发改写的分块，多一次日线请求。

### 3.6 清空线上数据与补历史

- 线上 stockus 的任务 `dasftksvjhj2jom4vhl0` 从 11-16 起停用，它的结果数据集里是东方财富的全市场口径。直接接上 CNBC 的话，同一条序列前后口径差两成。
- 线上没有正式使用，按“线上可随便覆盖”的约定，上线时用 `collector task delete` 删掉这个任务（默认连结果数据集一起删），再用同样的参数重建。
- 自动补采只从采集计划生效点往后扫（`klinecheck/backfill.go:817-820`）。更早的历史要手工提交强制作业（`kline backfill --force`，强制时才打开 `BeforeFirstPlan`，`backfill.go:211`）。
- **作业上限**：强制作业把每只标的的每个交易日当成一个缺口。一次检查最多 5000 个缺口（`klinecheck/check.go:26`），超过就整个提交失败（`backfill.go:217-219`），所以 503 只时，**一个作业不超过 9 个交易日**。每个空间同时执行 5 块（`backfill.go:33`）。
- **天数**：补多少天，取 stockus 5m 在 Storage 的保留期与 CNBC 1M 最早可取日期中较短的那个，实施时先查。按这个天数除以 9 算出作业个数，约 125 个交易日时约 14 个作业，约 35 天时约 3 个。
- **耗时**：先提交一个作业，量出每块的耗时，再估总时长。每块一次 1M 请求，含收盘那根时再加一次日线请求，都放在非交易时段跑。
- **排队**：强制作业统一排在最后分名额（`backfill.go:351-355`）。历史作业没跑完时，当天 16:20 的整天重取会排在它们后面。所以历史作业要在首个交易日开盘前跑完；跑不完的，停止提交新的历史作业，首日核对时刻顺延。
- 美股的因子、策略还没有接（`docs/模块/采集.md` 第 4d 节）。实施时先确认线上没有引用这个数据集的因子任务、View，有就一起处理。
- 重建后结果数据集的 `data_source_id` 来自标签的 `sync.source`，仍是 `eastmoney`（标的的交易所对照确实来自东方财富列表），不改。

## 4. 任务清单

### T0 编码前实测（本机直连，请求都有上限，不碰东方财富）

1. **收盘改写的依据**：用 11-25 北京时间 05:00～05:30 的观察（scratchpad 的 `cnbcclose/close.jsonl`、`cnbcclose/daily.jsonl`）和补测的少量请求，确认下面三件事，结果连同 1 节的 11-20 数字写回调研文档。任何一项不成立，3.2 就要重写：
   - 日线接口的确切地址和返回格式；
   - 16:00 那根 1M 的量与官方收盘竞价量是否相符，纳斯达克、纽交所上市的各抽几只；
   - 16:00 那根 1M 和日线什么时候出现、什么时候定稿。据此定 `refetch_after_close_minutes`。
2. **结算延迟**：抽 30 只，在 5 分钟边界后 2、3、5、8、12 秒各取一次 1M，看最后一分钟那根的出现率，据此定 `settle_delay_ms` 与 `not_before_ms`。只有北京时间夜里美股开盘时能测。
3. **单日与历史**：`adjusted` 会不会改价；单日 1M 一次能不能取全；1M 最早能取到哪天。
4. **成交量口径**：10 只、最近 5 个交易日，CNBC 合成 5m（含收盘竞价）的全天量 ÷ 新浪 5m 全天量，只为写进已知差别（预计约八成），不用于计算。
5. **代码写法**：`BRK.B`、`BF.B` 这类带点的代码怎么写，以及 107 上市的 ETF（SPY）能不能取到。
6. **录测试数据**：把原始返回放进 `sources/stockus/cnbc/testdata/`：
   - 一只常规交易日的整天 1M，含 16:00 那根；
   - 同一天的日线；
   - 一只缺分钟、有整 5 分钟无成交的标的；
   - 能取到的话，再录一个半日市（11-27）或夏令时的交易日。

### T1 CNBC 数据源

- 新增 `internal/sources/stockus/cnbc/`：
  - `provider.go`：登记、请求、解析；
  - `kline.go`：合成 5m、收盘改写、成交额估算；
  - 对应的测试。
- 测试覆盖：
  - 解析；
  - 合成规则；
  - 缺分钟；
  - 5 分钟都无成交不出根；
  - 只返回已收完的根；
  - 收盘改写：
    - 收市 + 1 分钟之前不改，之后改；
    - 量、价、高低、成交额都对；
    - 日线缺当天时只加量；
    - 日线失败时报错；
  - 半日市按 13:00；
  - 冬令时与夏令时；
  - 区间无根报 `ErrNoClosedBar`；
  - 起点早于最早日期报 `ErrHistoryOutOfRange`；
  - 请求带上了 User-Agent；
  - 403、429、超时映射到对应的错误。
- `catalog.go` 用 `routedEntry` 登记，并新增 `config/markets/stockus/sources/cnbc.yaml`。

### T2 路由与删除东方财富美股源

- `route.yaml` 改成 3.4 的样子，并改写注释：来源、口径、实测依据。
- 按 3.4 删除东方财富美股 K 线源和只为它存在的共用代码。
- 更新测试与基线：
  - `marketwiring` 下的 `stockus_kline_test.go`、`stockus_refetch_e2e_test.go`、`stockus_e2e_test.go`、`market_registry_test.go`；
  - `marketwiring/testdata/pipeline_baseline.json`；
  - `bootstrap/stockus_plan_test.go`、`bootstrap/market_plan_baseline_test.go`。
- 整天重取的端到端测试改用 CNBC 的假服务：冬令时、夏令时、半日市三种情况都要取全，收盘那根已改写。
- 同步改注释：
  - “只有东方财富一个源”：`market.yaml`、`catalog.go:155`、`config/setup/collection-tasks.yaml:42`；
  - `market.yaml` 里 `refetch_after_close_minutes` 那段按东方财富 16:16 并入写的说明，以及 `scf_plan` 里“等于东方财富限速的 `max_concurrent`”；
  - `config/setup/metadata.yaml:162` 改成“东方财富只做交易所对照”。

### T3 成交额质量标记

按 3.3 把 `estimated_close_x_volume` 改成 `estimated`。

### T4 文档

- `docs/模块/采集.md` 第 4d 节：
  - 数据源、实测结论、市场参数表、上线步骤、已知差别，都按 CNBC 重写；
  - 删掉东方财富 K 线的实测结论和它独有的已知差别（日期区间规则、盘中开盘价、16:16 并入竞价、5m 与日线对账等），交易所对照（107 记为 `XASE` 等）保留；
  - 删掉“延迟开盘的标的整天重取失败”这条已知差别，因为 CNBC 声明了任意区间。
- `docs/模块/采集.md` 第 4d 节上线第 0 步“`metadata source list` 里有 `eastmoney`”保留，注明它现在只用于标的同步。
- `docs/模块/采集.md` 第 4e 节：删掉“调研首选是 CNBC 为主、东方财富为备（成交量打折……）”这句，CNBC 一行改为“已接入，唯一数据源”，东方财富一行改为“K 线已不用，只做标普 500 的交易所对照”；第 81、227、270 行改 `amount_quality`。
- `modules/collector/docs/行情接口目录.md`：加 CNBC 一行，删东方财富美股那一行。
- `docs/实现状态.md:33`：“只有东方财富一个来源”改成 CNBC。
- `docs/计划/美股盘前数据源调研.md`：
  - 补 11-24 东方财富在南京被断开的结果；
  - 补 11-20 的收盘竞价数字和 T0 第 1、2 项的实测；
  - 更正“CNBC 标签要换成收盘时刻”这一句：标签是开始时刻，直接当行键。
- 已知差别至少写这几条：
  - 成交量约为全市场的八成，与别的市场口径不同；
  - 没有备源：CNBC 失败时这一期缺数，等自动补采；
  - 成交额是估算值；A 股在下次传包前，`amount_quality` 新旧两种取值并存；
  - 收盘那根先写后改，重试或自动补采在 16:01～16:20 之间取到它时会提前改一次；
  - 收盘竞价那分钟的 1M 混进了少量盘后成交；
  - CNBC 是网页自用接口，没有文档，随时可能变；

### T5 检查

- collector 模块的 `go vet`、`go test ./...`。
- 合并前的本地检查（术语、RPC 白名单、prettier/eslint）都要跑。
- 子 Agent 审查（Fable 5.2，中等强度），按“只修大中问题”的口径。

### T6 上线（避开美股交易时段，北京时间 22:30～次日 05:00）

1. 合入 main，等 CI。
2. 换控制机的 Collector：路由编在二进制里，补采和整天重取的分块在控制机生成。再只上传 stockus 的新代码包（`collector function upload --space-id stockus …`），不重传 stockcn、stockhk 的。按 `docs/模块/采集.md` 第 4d 节的上线步骤和 `skills/moox` 的部署说明做。
3. 删除旧任务 `dasftksvjhj2jom4vhl0`，用 `--all-output-fields` 重建“美股 K 线 5m”（绑 `us_spx`），再执行 `setup start --space-id stockus`。
4. 按 3.6 在非交易时段分批提交历史的强制补采作业，每个作业不超过 9 个交易日，先跑一个量耗时，在首个交易日开盘前跑完。用 `backfill-status` 看完成情况，抽查一只最早那天是不是 78 根。
5. 开盘后核对：
   - 第一期 11 个函数全部成功，行的 `source_provider=cnbc`；
   - 抽 3 只与新浪逐根比价，差异在调研的范围内；
   - K 线新鲜度检查通过。
6. 收市 20 分钟后核对：
   - 整天重取作业全部成功；
   - 统计整天重取改动了多少根非收盘根：这是实时那一期写错的根，因为这种错误不表现为缺数；
   - 抽 3 只看收盘那根：收盘价等于日线收盘，量含收盘竞价。
7. 把 main 快进推到 CNB，更新记忆。

## 5. 待定

- `refetch_after_close_minutes`、结算延迟：等 T0 第 1、2 项的实测。
- `adjusted` 是否改价、1M 最早日期：等 T0 实测。
- 标普 500 成分的交易所对照仍翻东方财富美股列表（控制机直连，有限流器和页数上限）。CNBC 的请求不需要交易所，如果要彻底不碰东方财富，可以另起一项把交易所对照换成别的来源（例如 datahub CSV 自带的字段或纳斯达克接口），用户 11-24 定：先不动。
