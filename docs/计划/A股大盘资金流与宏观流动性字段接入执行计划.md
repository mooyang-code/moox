# A 股大盘资金流与宏观流动性字段接入执行计划

- 日期：2026-12-01
- 状态：v3（已确认方案：未上线项目直接原地更新内置全字段日线任务 `dasftksvjhj2jom4vhj0`、不考虑平滑迁移；数据未更新判定改按请求区间内最后一个 A 股交易日比较；先完成全部编码与独立多轮审查，再在发布测试阶段执行国内出口 T0 验证与上线）
- 基线：`main` `80a7f1025`
- 关联：
  - 《[QuantOL 借鉴功能落地执行计划](QuantOL借鉴功能落地执行计划.md)》：总计划，本文是其 Phase 4 的专项展开；
  - 《[A 股日线附加数据接入执行计划](A股日线附加数据接入执行计划.md)》：沿用其建立的通用附加字段能力（`marketdata.FieldSource`），对应原计划第二批（资金流）与第三批（全市场同值的宏观流动性字段）；
  - 《[A 股换手率与估值市值字段接入执行计划](A股换手率与估值市值字段接入执行计划.md)》：沿用同样的 T0 实测门禁、独立提供方登记、内置日线任务升级与数值验收流程；
  - 《[数据源页字段目录与事件架构收敛执行计划](数据源页字段目录与事件架构收敛执行计划.md)》：字段中文名、分组与提供方显示名现已完全收敛至 Collector 的 `FieldOffers()`，不再在 `config/setup/metadata.yaml` 或前端映射表中重复维护。
- 参考：开源项目 `QuantOL`（`akshare_source.py`、`baostock_source.py`）整理的东财资金流与货币供应量维度；采集全部在 Collector 里用 Go 原生 HTTP 实现，不引入 Python / AkShare / Baostock 依赖。
- 约束：遵循 `AGENTS.md`（无需兼容历史、设计合理性优先）；单用户；严守防前视偏差（Look-ahead Bias）与 `docs/模块/采集.md` 第 6a 节东方财富限流规范。

---

## 1. 目标与范围

为 A 股策略补齐“市场级资金情绪”与“宏观流动性”两类非个股维度的日线信号，使策略可直接通过现有的 `sources: {daily: {bar: 1d}}` 与 `scale` / `filter` 实现大盘仓位打折与宏观看盘过滤：

1. **A 股大盘资金流向**（日频，近约 120 个交易日历史）：沪深两市主力、超大单、大单、中单、小单五档净流入额与净占比，共 10 个日线附加字段。
2. **中国央行月度货币供应量**（月频，2008-01 至今完整历史）：M0、M1、M2 货币余额、同比增速与统计月份，共 7 个日线附加字段，按保守生效日写入每个交易日。
3. **内置日线因子**：在 `modules/factor/factors/stockcn_daily.yaml` 新增 `cn_m1_m2_spread`（M1-M2 同比剪刀差）、`mkt_main_flow_ma`（大盘主力净流入均值）、`mkt_main_flow_ratio_ma`（大盘主力净流入占比均值）。

**不在本计划内：**
- 宽基指数（沪深 300 / 中证 500）日线行情、两融余额、北向资金、市场宽度（涨跌家数）：后续按需单独立项；
- 独立市场级单序列数据集（如 `CN_MARKET`）及 Strategy DSL 全局广播引用语法：见 3.1 架构取舍，本计划先复用现有 `FieldSource` 附加字段体系落地，暂不改 Factor 与 Strategy 引擎契约。

---

## 2. 关键事实（2026-12-01 代码与接口实测核对）

### 2.1 接口初测结论（2026-12-01 本机实测）

#### （1）东方财富沪深两市大盘资金流向
- **接口地址**：`https://push2his.eastmoney.com/api/qt/stock/fflow/daykline/get`
- **关键参数**：`lmt=0&klt=101&secid=1.000001&secid2=0.399001&fields1=f1,f2,f3,f7&fields2=f51,f52,f53,f54,f55,f56,f57,f58,f59,f60,f61,f62,f63,f64,f65`
- **实测样本**（2026-12-01 实测首行）：
  ```text
  2026-06-05,-94891401216.0,68914348032.0,25977057280.0,-36203405312.0,-58687995904.0,-3.09,2.25,0.85,-1.18,-1.91,4027.74,-0.74,15314.70,-2.21
  ```
- **列语义与算术核验**（共 15 列，第 0～10 列为日期与五档资金流，第 11～14 列为上证/深证指数收盘与涨跌幅）：

  | 下标 | 参数 | 含义 | 单位 | 样例核验 |
  | ---: | --- | --- | --- | --- |
  | 0 | `f51` | 交易日期 | `YYYY-MM-DD` | `2026-06-05` |
  | 1 | `f52` | 主力净流入额 | 元 | `-94891401216.0`（= 大单 + 超大单，精确吻合） |
  | 2 | `f53` | 小单净流入额 | 元 | `68914348032.0`（小 + 中 + 大 + 超大 ≈ 0） |
  | 3 | `f54` | 中单净流入额 | 元 | `25977057280.0` |
  | 4 | `f55` | 大单净流入额 | 元 | `-36203405312.0` |
  | 5 | `f56` | 超大单净流入额 | 元 | `-58687995904.0` |
  | 6 | `f57` | 主力净流入占比 | % | `-3.09`（= `-1.18 + (-1.91)`，精确吻合） |
  | 7 | `f58` | 小单净流入占比 | % | `2.25` |
  | 8 | `f59` | 中单净流入占比 | % | `0.85` |
  | 9 | `f60` | 大单净流入占比 | % | `-1.18` |
  | 10 | `f61` | 超大单净流入占比 | % | `-1.91` |

- **历史窗口**：2026-12-01 实测最早一行是 `2026-06-05`，即接口固定返回**最近约 120 个交易日**，不含更早历史。
- **限流观测**：首次请求正常返回；连续快速重试后 `push2his.eastmoney.com` 返回空连接断连（`curl: (52)`），印证了 `docs/模块/采集.md` 第 6a 节的限流特性。因此 **必须按 `swsresearch` 模式在单次函数调用内只请求 1 次并缓存**，禁止按股票逐只请求。

#### （2）东方财富宏观数据中心：中国月度货币供应量
- **接口地址**：`https://datacenter-web.eastmoney.com/api/data/v1/get`
- **关键参数**：`reportName=RPT_ECONOMY_CURRENCY_SUPPLY&columns=REPORT_DATE,BASIC_CURRENCY,BASIC_CURRENCY_SAME,CURRENCY,CURRENCY_SAME,FREE_CASH,FREE_CASH_SAME&pageNumber=1&pageSize=500&sortColumns=REPORT_DATE&sortTypes=-1&source=WEB&client=WEB`
- **实测结果**（2026-12-01 实测）：
  - `success: true`，`pages: 1`，`count: 226`（单次请求即返回 **2008-01 至 2026-10** 全部 226 期历史，无需翻页）；
  - 全量返回字段共 11 个：`REPORT_DATE`、`TIME`、`BASIC_CURRENCY`、`BASIC_CURRENCY_SAME`、`BASIC_CURRENCY_SEQUENTIAL`、`CURRENCY`、`CURRENCY_SAME`、`CURRENCY_SEQUENTIAL`、`FREE_CASH`、`FREE_CASH_SAME`、`FREE_CASH_SEQUENTIAL`；
  - **字段口径核对**（以 `2026-10` 实测样本为例）：
    - `BASIC_CURRENCY` = `3590550.61`（亿元，即 **M2 广义货币**），`BASIC_CURRENCY_SAME` = `7.1`（M2 同比 %）；
    - `CURRENCY` = `1168959.97`（亿元，即 **M1 狭义货币**），`CURRENCY_SAME` = `4.4`（M1 同比 %）；
    - `FREE_CASH` = `149971.13`（亿元，即 **M0 流通中现金**），`FREE_CASH_SAME` = `10.7`（M0 同比 %）；
  - **无真实发布日字段**：`REPORT_DATE` 固定为统计月 1 日（如 `2026-10-01 00:00:00`），且 2026-12-01 当天最新一期为 `2026-10`（11 月数据要到 12 月中旬公布）。

### 2.2 当前代码框架核对（相对 2026-11-11 的变化）

- **字段目录已收敛**：`config/setup/metadata.yaml` 不再登记 `field_definitions`；前端 `web/src/views/data/sources/extra-field-sources.ts` 直接读接口返回的 `provider_name` 与 `display_name`，无需在前端维护提供方中文名映射表。
- **分组白名单位置**：
  - 后端枚举定义：`modules/collector/internal/marketdata/fields.go`（当前 5 组：`成交估值`、`财务数据`、`行业`、`复权`、`合约指标`）；
  - 后端目录契约测试：`modules/collector/internal/sources/catalog/catalog_test.go`（校验每个 `FieldSpec.Group` 在白名单中）；
  - 前端分组排序：`web/src/views/data/sources/field-catalog.ts` 的 `GROUP_ORDER`（未在数组里的组也能展示，补充进去可固定业务排序）。
- **限速配置已内嵌二进制**：新增来源配置文件位于 `modules/collector/config/markets/stockcn/sources/<provider_id>.yaml`（由 `config/markets/embed.go` 编进二进制），同步在 `modules/collector/internal/marketfetch/markets_test.go` 与 `modules/collector/internal/marketwiring/fields_test.go` 核对。
- **内置日线任务原地更新**：项目未上线、无需平滑兼容旧数据集，直接原地更新 `config/setup/collection-tasks.yaml` 中的内置全字段 A 股日线任务 `dasftksvjhj2jom4vhj0`（66 列），发布测试时重建任务与数据集，同步更新 `docs/模块/采集.md` 与 `skills/moox/references/ashare-daily.md`。

---

## 3. 设计

### 3.1 架构取舍：附加字段广播（本计划） vs 独立市场数据集（后续演进）

- **本计划采纳“复用 `FieldSource` 附加字段 + 单次调用缓存广播”**：
  - 参照 [swsresearch/provider.go](../../modules/collector/internal/sources/stockcn/swsresearch/provider.go) 模式：每个 SCF 函数实例（一次调用覆盖 ~40 只股票）内用 `sync.Mutex + loaded` 缓存，只发 **1 次** HTTP 请求，随后将全市场数值写入该次调用覆盖的沪深股票日线行中；
  - **优点**：Factor 与 Strategy 引擎零改动，策略直接用 `daily.mkt_main_net_inflow_ratio`、`daily.cn_m1_m2_spread` 配合 `scale` / `filter` 即可生效；沪深 300 每日 300 行在 Pebble + zstd 压缩下存储增量极小；
  - **边界**：若未来 A 股日线股票池扩大到全市场 5000+ 只且市场级/宏观指标数量大幅增长，再统一演进为独立市场序列数据集 + Strategy DSL 全局广播引用语法。

### 3.2 新增字段分组

在 `modules/collector/internal/marketdata/fields.go` 新增两个一级分组：
- `GroupMarketFlow = "市场资金"`
- `GroupMacro = "宏观经济"`

并在 `catalog_test.go` 与前端 `field-catalog.ts` 的 `GROUP_ORDER` 中补充这两个分组（排在 `财务数据` 之后、`标识信息` 之前）。

### 3.3 来源一：大盘资金流（`eastmoney_fund_flow`）

- **包路径**：`modules/collector/internal/sources/stockcn/eastmoneyfundflow/`
- **Descriptor**：`ID: "eastmoney_fund_flow"`、`SourceID: "fund_flow_http"`、`DisplayName: "东方财富大盘资金流"`、`Hosts: ["push2his.eastmoney.com"]`
- **限速配置**：`modules/collector/config/markets/stockcn/sources/eastmoney_fund_flow.yaml`（与 `swsresearch.yaml` 对齐：`requests_per_second: 1`、`burst: 1`、`max_concurrent: 1`、`cooldown: 1s`、`request_timeout: 10s`；每个函数实例在互斥锁内只请求 1 次，更大的并发配置没有意义）
- **字段清单**（10 个，全部 `DOUBLE`、适用 `1d`、`Group: 市场资金`、`Fill: prev`，避免个股停牌日被误填为 0 干扰 `scale`）：

  | 字段 ID | 中文显示名 | 单位 | 来源列 |
  | --- | --- | --- | --- |
  | `mkt_main_net_inflow` | 大盘主力净流入额 | 元 | `f52`（col 1） |
  | `mkt_main_net_inflow_ratio` | 大盘主力净流入占比 | % | `f57`（col 6） |
  | `mkt_super_large_net_inflow` | 大盘超大单净流入额 | 元 | `f56`（col 5） |
  | `mkt_super_large_net_inflow_ratio` | 大盘超大单净流入占比 | % | `f61`（col 10） |
  | `mkt_large_net_inflow` | 大盘大单净流入额 | 元 | `f55`（col 4） |
  | `mkt_large_net_inflow_ratio` | 大盘大单净流入占比 | % | `f60`（col 9） |
  | `mkt_mid_net_inflow` | 大盘中单净流入额 | 元 | `f54`（col 3） |
  | `mkt_mid_net_inflow_ratio` | 大盘中单净流入占比 | % | `f59`（col 8） |
  | `mkt_retail_net_inflow` | 大盘小单净流入额 | 元 | `f53`（col 2） |
  | `mkt_retail_net_inflow_ratio` | 大盘小单净流入占比 | % | `f58`（col 7） |

- **缓存与错误处理口径**：
  - 使用 `commonsrc.EastMoneyHeaders()`（完整浏览器 UA + Referer）；
  - 单实例 `sync.Mutex + loaded` 缓存；若当前标的上游 `ctx` 已被取消，不缓存本次失败，留给下一个标的取；
  - **结构性错误（返回 error）**：HTTP 非 2xx（含 404）、JSON 解析失败、`data == nil`、`data.code != "000001"`、`klines` 为空、任意行列数 `< 11` 或日期格式无效；
  - **数据未更新（返回普通错误，严禁包 `ErrNoClosedBar`）**：记响应中最大交易日为 `latestDay`，按 `packages/marketcalendar` 的 A 股交易日历计算请求区间 `[req.Start, req.End)` 内最后一个交易日 `expectedLastDay`（无交易日时直接留空不报错）；若 `latestDay.Before(expectedLastDay)`，说明请求区间末尾交易日晚于接口已公布的最新交易日，返回普通错误，实时采集与多日补采口径一致，避免写出空列或被补采误判成永久缺失；
  - **正常留空（不报错）**：北交所标的、早于接口约 120 个交易日历史窗口的区间、单个数值解析失败或为 `NaN`/`Inf` 的字段。

### 3.4 来源二：宏观货币供应量（`eastmoney_macro_money`）

- **包路径**：`modules/collector/internal/sources/stockcn/eastmoneymacro/`
- **Descriptor**：`ID: "eastmoney_macro_money"`、`SourceID: "macro_money_http"`、`DisplayName: "东方财富货币供应量"`、`Hosts: ["datacenter-web.eastmoney.com"]`
- **限速配置**：`modules/collector/config/markets/stockcn/sources/eastmoney_macro_money.yaml`（同样对齐 `swsresearch.yaml`：`requests_per_second: 1`、`burst: 1`、`max_concurrent: 1`、`cooldown: 1s`、`request_timeout: 10s`；单实例仅请求 1 次）
- **字段清单**（7 个，适用 `1d`、`Group: 宏观经济`、`Fill: prev`）：

  | 字段 ID | 中文显示名 | 类型 | 单位 / 口径 | 来源字段 |
  | --- | --- | --- | --- | --- |
  | `cn_money_report_month` | 货币统计月份 | INT | `yyyymm` 整数（如 `202610`），标识本行使用的统计期 | `REPORT_DATE` |
  | `cn_m2_supply` | M2 货币供应量 | DOUBLE | 亿元 | `BASIC_CURRENCY` |
  | `cn_m2_yoy` | M2 同比增长 | DOUBLE | % | `BASIC_CURRENCY_SAME` |
  | `cn_m1_supply` | M1 货币供应量 | DOUBLE | 亿元 | `CURRENCY` |
  | `cn_m1_yoy` | M1 同比增长 | DOUBLE | % | `CURRENCY_SAME` |
  | `cn_m0_supply` | M0 货币供应量 | DOUBLE | 亿元 | `FREE_CASH` |
  | `cn_m0_yoy` | M0 同比增长 | DOUBLE | % | `FREE_CASH_SAME` |

- **防前视偏差（Look-ahead Bias）生效规则**：
  - 央行月度金融统计数据通常于次月 10～15 日公布，个别月份更晚（例如 2020 年 1 月的数据到 2020-02-20 才公布），而接口只返回统计月 1 日（`REPORT_DATE`），不含发布日期；
  - 统一约定每期数据的**生效日为统计月次月 16 日**，对绝大多数月份是保守的，不是严格保证，例外见第 6 节第 3 条（例如 `2026-10` 自 `2026-11-16` 起生效，`2025-12` 自 `2026-01-16` 起生效）；
  - 对请求区间 `[req.Start, req.End)` 内的每个日期 `day`，按生效日升序二分查找 `effectiveDate <= DateInt(day)` 的最新一期写入：
    - 补历史时不使用生效日之前的月份；公布晚于次月 16 日的个别月份，补出的历史会比真实公布日提前几天用到（第 6 节第 3 条）；
    - 实时采集时若某月央行推迟至 17 日公布，16 日仍顺延取上一期已公布数据，不阻塞日线整行写入；
    - 早于 `2008-02-16`（首期 `2008-01` 生效前）留空不报错。
  - **结构性错误**：HTTP 非 2xx（含 404）、JSON 解析失败、`!success`、`result == nil` 或无有效数据行、`REPORT_DATE` 无效；单个数值字段为 `null` / `"-"` / `NaN` / `Inf` 时仅跳过该字段。

### 3.5 内置日线因子（`modules/factor/factors/stockcn_daily.yaml`）

新增 3 个内置日线因子（均自包含，都用 `ts_last_valid` 兜底偶发缺值）。策略的 `scale` 引用的列缺数时持有标的按缺数出场（见《策略 DSL 手册》），所以资金流均值先对原始列取最近 5 个交易日里最后一个有值的，再求均值：单日留空不会让之后 `window` 天全部为空。不用 `fill_nan(…, 0)`：它会把约 120 个交易日窗口之前本来没有数据的历史填成 0，长回放会用到假值。

| 因子 ID | 中文名 | 分类 | 表达式 | 推导回看 |
| --- | --- | --- | --- | ---: |
| `cn_m1_m2_spread` | M1-M2 同比剪刀差 | `macro`（宏观类） | `ts_last_valid(cn_m1_yoy, 30) - ts_last_valid(cn_m2_yoy, 30)` | 30 |
| `mkt_main_flow_ma` | 大盘主力净流入均值 | `market_flow`（市场资金类） | `params: {window: {type: int, min: 2, max: 60, default: 5}}` / `ts_mean(ts_last_valid(mkt_main_net_inflow, 5), window)` | 64 |
| `mkt_main_flow_ratio_ma` | 大盘主力净流入占比均值 | `market_flow`（市场资金类） | `params: {window: {type: int, min: 2, max: 60, default: 5}}` / `ts_mean(ts_last_valid(mkt_main_net_inflow_ratio, 5), window)` | 64 |

回看按参数最坏情况推导（60 + 5 − 1 = 64，以编译结果为准）；默认 `window = 5` 时实际用到 9 个交易日。

策略示例（5m 主帧 + 日线附加来源 + `scale` 仓位缩放）：
```yaml
bar: 5m
sources:
  daily: {bar: 1d}
rules:
  - id: pick
    type: rank
    filter: "daily.roe_ttm > 0"
    score: "rank(daily.roe_ttm) + rank(daily.mom_adj)"
    select: {top: 20}
    weight: {total: 1}
    scale:
      expr: "(daily.cn_m1_m2_spread > -2 ? 1 : 0.6) * (daily.mkt_main_flow_ratio_ma > -1.5 ? 1 : 0.7)"
```

### 3.6 内置采集任务更新（`config/setup/collection-tasks.yaml`）

- 原地更新内置全字段 A 股日线任务 `dasftksvjhj2jom4vhj0`（不更换 ID、不保留平滑双跑迁移），名称更新为：
  `A 股日线（复权、行业、财务、换手率、股本、大盘资金流、宏观货币）`
- `output_fields` 共 66 列：22 个基础字段 + 原 27 个附加字段 + 新增 17 个附加字段（10 个 `mkt_*` + 7 个 `cn_*`）；
- 仍保持 `enabled: false`、`start: manual`，不随 `setup start` 自动开启。

---

## 4. 任务清单

| # | 内容 | 依赖 | 验收标准 |
| --- | --- | --- | --- |
| T1 | 实现 `eastmoney_fund_flow` 提供方、限速配置、录制样本与单测；`fields.go` 新增 `GroupMarketFlow`、`GroupMacro` | — | 用录制样本单测覆盖：10 列数值精确解析、多标的并发/连续调用仅发 1 次 HTTP、`ctx` 取消不缓存失败、区间早于窗口留空不报错、区间内最后交易日晚于 `latestDay` 返回普通错误（非 `ErrNoClosedBar`）、纯非交易日区间留空不报错、404 / 错误代码 / 列数不足报错、非有限值跳过、北交所返回空 |
| T2 | 实现 `eastmoney_macro_money` 提供方、限速配置、录制样本与单测 | T1（`GroupMacro`） | 用 2026-12-01 录制样本单测覆盖：次月 16 日生效边界（15 日仍用上期、16 日切换本期）、跨年（`2025-12` → `2026-01-16`）、早于 `2008-02-16` 留空、单实例只发 1 次 HTTP、`success=false`/404/空数据报错、单字段 `null`/`"-"` 跳过 |
| T3 | 目录登记、内置任务、内置因子与前后端测试同步 | T1、T2 | 更新 `catalog.go`、`catalog_test.go`、`fields_test.go`（7 个来源、44 个字段）、`markets_test.go`、`collection-tasks.yaml`、`field-catalog.ts`、`stockcn_daily.yaml`、`factorlib_test.go`、`definition_hashes.json`、`stock_daily_library_test.go`；`stockcn_daily.yaml` 头部注释里的分类与字段说明同步补上宏观类、市场资金类；`go test ./modules/collector/... ./modules/cli/... ./modules/factor/... ./packages/factorexpr/...` 与 `pnpm --dir web test` 全绿 |
| T4 | 同步文档与 skill | T3 | 更新 `docs/模块/采集.md`（4a 分组、4b 来源表与 2 节新来源说明）、`docs/模块/因子.md`、`docs/实现状态.md`、`docs/策略DSL手册.md`（补充大盘资金流 + M1-M2 剪刀差 `scale` 示例）、`modules/collector/docs/行情接口目录.md`、`skills/moox/references/ashare-daily.md`、`skills/moox/references/strategy-dsl.md`（内置日线任务名称）；`make verify` 通过 |
| T5 | 发布测试、国内出口验证与数值验收 | T4 | 按第 5 节执行发布、国内云函数出口安全探测（08:00 翻日与并发验证）、补历史与数值验收 |

---

## 5. 发布与验收步骤

1. **发布程序与云函数**：按 `setup deploy` 发布 `collector`、`factor`、`admin`（内嵌管理台），并重新上传 `stockcn` 云函数代码包。
2. **重建内置日线任务与数据集**：未上线项目直接按新配置重建 `dasftksvjhj2jom4vhj0` 及其结果数据集 `dataset_dasftksvjhj2jom4vhj0`（若控制机已有旧任务/数据集直接清理重建），重启 `collector` 后显式启用。
3. **补历史与重建日线因子任务**：对 `dataset_dasftksvjhj2jom4vhj0` 执行 `collector kline backfill --avoid auto --force`（补最近 1～2 年：宏观货币全区间有值，大盘资金流近约 120 交易日有值）；重建日线因子任务并启用 `cn_m1_m2_spread`、`mkt_main_flow_ma`、`mkt_main_flow_ratio_ma` 后提交 `factor recalc submit --avoid auto`。
4. **国内出口验证与数值验收**：
   - 在国内出口按安全探测规范（总请求上限 ≤ 20）核对 08:00 翻日与并发表现；
   - 核对 `moox-cli collector data-type list` 与管理台“数据源 › 附加字段来源 / 字段定义”正确展示“东方财富大盘资金流”“东方财富货币供应量”及“市场资金”“宏观经济”分组；
   - 抽检最近 5 个交易日的 `mkt_main_net_inflow`、`mkt_main_net_inflow_ratio` 与东方财富大盘资金流向网页逐日核对，误差在四舍五入范围内；
   - 抽检最近 3 个月跨 15 日/16 日边界的 `cn_money_report_month`、`cn_m1_yoy`、`cn_m2_yoy` 及 `cn_m1_m2_spread`，确认与央行公布值一致且 16 日准确切换；
   - 用研究回放跑通 1 个引用 `daily.cn_m1_m2_spread` 与 `daily.mkt_main_flow_ratio_ma` 的 A 股择时/仓位缩放策略（回放区间限定在大盘资金流有值的最近 3 个月内）。

---

## 6. 已知差别与限制

1. **大盘资金流历史长度有限**：东财 `push2his` 大盘资金流接口固定只返回最近约 120 个交易日（约半年）。补采更早历史时，窗口前的 `mkt_*` 列正常留空；上线持续运行后可自然向后长期积累。**上线初期，引用 `mkt_*` 字段或因子的策略只能回放这个窗口内的区间**（再扣掉因子回看，约 3～5 个月）：更早的区间这些列为空，`scale` 缺数时持仓按缺数出场，回放结果没有意义。
2. **新增来源会增加全字段日线任务的耦合面**：带全部附加字段的内置任务将从 5 个来源增至 7 个来源，任一来源在 08:00 报错会导致当日整行延迟到自动补采；对只要纯日线或核心基本面的用户，仍保留纯日线任务 `dasftksvjhj2jom4vhi0`，也可用 `collector task create` 按需勾选子集。
3. **宏观货币供应量的生效日是固定日期，绝大多数月份保守，不是严格保证**：因接口不提供真实发布日期，统一按次月 16 日生效。若央行在次月 10～14 日公布，策略会晚 2～6 天感知。公布晚于次月 16 日的个别月份（例如 2020 年 1 月的数据到 2020-02-20 才公布）有两个差别：① 补历史时，16 日到真实公布日之间的几天会提前用到当时还没公布的数据；② 实时采集在这几天写入的是上期值（接口里还没有新一期），事后用 `--force` 补采会把这几天改写成本期值，两条路径结果不同。不为此维护发布日历。
4. **2025 年 M1 统计口径修订**：中国人民银行自 2025 年 1 月起启用修订后的 M1 口径（纳入个人活期存款、非银行支付机构客户备付金），跨 2025 年初的长区间回测对比 `cn_m1_yoy` 与 `cn_m1_m2_spread` 时需注意口径变化。
5. **全市场同值按股存储**：本方案将全市场指标写入每只股票的日线行，沪深 300 规模下存储与传输开销极低，但暂不适用于北交所标的（与其余 5 个来源的 A 股附加字段一致）。
6. **停牌股的大盘资金流与其他股票不同**：停牌日补出的行沿用停牌前一天的值（`fill=prev`），所以这只股票的 `mkt_main_flow_ma`、`mkt_main_flow_ratio_ma` 在停牌期间和复牌后前 `window − 1` 个交易日内与其他股票不一致，`scale` 逐行求值会得到不同的系数。宏观字段按月变化，基本不受影响。
7. **大盘资金流连续缺 5 个交易日以上时因子为空**：`ts_last_valid(…, 5)` 只兜住连续不超过 4 个交易日的缺失；来源连续更久取不到值时，资金流因子为空，引用它的 `scale` 会让持仓按缺数出场。
8. **待发布测试确认项**：本机初测已验证接口结构、算术一致性和 226 期历史，但北京时间 08:00 大盘资金流是否稳定已翻至上一交易日、南京云函数出口实测耗时，以及约 15 个函数同时请求是否被断连，仍须在 T5 发布测试阶段确认。
