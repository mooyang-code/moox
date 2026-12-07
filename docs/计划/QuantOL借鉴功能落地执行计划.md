# QuantOL 借鉴功能落地执行计划

- 日期：2026-12-01
- 状态：方案已确认（2026-12-01），按 Phase 1 → Phase 2 → Phase 3 → Phase 4 依次实施；未上线项目，不考虑历史兼容与平滑迁移、不新增表；每阶段独立多轮代码审查通过后再推进，全部完成后终审并编译发布
- 基线：`moox` 当前 `main` 分支（`80a7f1025`）
- 原则：遵循 `AGENTS.md`（无需兼容历史、设计合理性优先、schema 遵循 SQLite 排版与校验规范）；所有改动严格贴合 `moox` 现有分层（Strategy 与真实账户解耦、Factor 连续时序网格、Collector `FieldSource` 目录与限速体系、前端 VChart + klinecharts）。

---

## 0. 总体分期与实施顺序

按 **投入产出比（ROI）与外部依赖** 拆分为 4 个独立可发布的阶段，每阶段均可单独合入并上线验收：

| 阶段 | 主题 | 涉及模块 | 外部依赖 / 风险 | 可独立发布 |
| --- | --- | --- | --- | --- |
| **Phase 1** | **K 线浏览弹窗内置技术指标切换** | `web/`（纯前端） | 无（`klinecharts@9.8.12` 原生能力） | 是 |
| **Phase 2** | **策略回放风险调整指标、多维诊断图表与 CSV 导出** | `modules/strategy/`、`web/` | 低（回放表加 1 列 `c_swap_gross_value`） | 是 |
| **Phase 3** | **策略回放单标的 K 线信号打点联动** | `web/`（可选 `modules/strategy/` 轻接口） | 中（依赖 Phase 1 组件抽离与跨数据源取 OHLCV；View 只保留每个序列最近 1 万根，见 3.2） | 是 |
| **Phase 4** | **A 股大盘资金流与宏观流动性数据源**（已展开独立执行计划） | `modules/collector/`、`modules/factor/`、`config/`、`web/`、`docs/`、`skills/` | 中（已完成接口初测，上线前补国内云函数 08:00 T0 确认） | 是 |

---

## Phase 1：K 线浏览弹窗内置技术指标切换（纯前端）

### 1.1 目标
在现有 [kline-modal.vue](../../web/src/views/data/view-browse/kline-modal.vue) 中开放 `klinecharts@9.8.12` 原生技术指标切换，使采集结果与因子结果页看 K 线时即可直接叠加常用技术指标，无需导出到外部看盘软件。

### 1.2 设计细节
1. **指标清单与分区**：
   - **主图叠加（`candle_pane`，可多选）**：`MA`（默认参数 5/10/20/60）、`EMA`（默认 12/26）、`BOLL`；
   - **副图指标（独立 pane，含已有 `VOL`）**：`VOL`（默认开启）、`MACD`、`RSI`、`KDJ`；为防止主图被压扁，副图除 `VOL` 外最多同时开启 2 个（达到上限时禁用未选项或提示先关闭一个）。
2. **图表生命周期集成**：
   - 主图调用 `chart.createIndicator(name, true, { id: "candle_pane" })` / `chart.removeIndicator("candle_pane", name)`；
   - 副图维护 `paneIds: Map<string, string>`，开启时 `chart.createIndicator(name, false, { height: 104, minHeight: 80 })` 并记录返回的 `paneId`，关闭时 `chart.removeIndicator(paneId, name)`；
   - **兼容现有回放动画**：`togglePlayback` 逐根调用 `chart.applyNewData(records.slice(0, cursor))` 时，`klinecharts` 会自动重算已挂指标；`renderChart()` 重建图表时按当前选中状态恢复全部指标；`disposeChart()` 清空 `paneIds`；
   - **高度适配**：根据当前开启的副图数量动态调整 `.kline-chart-host` 的 `min-height`（如 1 个副图 420px，2 个 520px，3 个 600px）；
   - **Tooltip 开启**：同步调整 `klinecharts` 样式配置，将 `indicator.tooltip.showRule` 设为 `TooltipShowRule.Always`（各 pane 左上角常驻显示指标名、参数与悬停/最新数值），`candle.tooltip.showRule` 设为 `TooltipShowRule.FollowCross`（十字线移动时展示开高低收涨跌幅）；
   - **偏好持久化**：使用 `localStorage`（仅存指标开关列表，不写入 URL query）记住用户常用组合。

### 1.3 任务拆解与涉及文件
| # | 内容 | 涉及文件 | 验收标准 |
| --- | --- | --- | --- |
| P1-1 | 抽离指标目录配置、互斥/上限校验与偏好读写纯逻辑 | `web/src/views/data/view-browse/kline-indicators.ts`（新增）<br>`web/src/views/data/view-browse/kline-indicators.test.ts`（新增） | Vitest 覆盖默认项、副图上限限制、非法本地存储兜底 |
| P1-2 | 在 K 线弹窗工具栏加入主图/副图指标切换条并接入 `klinecharts` 生命周期 | [kline-modal.vue](../../web/src/views/data/view-browse/kline-modal.vue) | 采集结果/因子结果页打开弹窗：主/副图开关实时生效；改条数重拉、播放/暂停、窗口 resize、关闭重开均无报错或 pane 残留 |

---

## Phase 2：策略回放风险调整指标、多维诊断图表与 CSV 导出

### 2.1 目标
补齐研究回放的核心绩效度量与可视化诊断能力（单策略回放与策略池回放自动共用同一套 `accumulator` 与 `replayBook`），解决当前回放页面“只有累计收益/年化/最大回撤 + 单条净值线”的诊断深度不足问题。

### 2.2 后端设计

#### （1）理论账本补充永续总名义价值（`SwapGrossValue`）
- **背景**：当前 [ledger.go](../../modules/strategy/internal/ledger/ledger.go) 仅输出 `SpotValue`（现货市值之和）与 `SwapValue`（永续**净**名义价值，多空抵消）。对市场中性多空永续策略，净名义价值接近 0，无法反映真实资金利用率/总杠杆。
- **改动**：
  - `ledger.Outcome` 增加 `SwapGrossValue float64`（`values()` 同时返回 `spot, swapNet, swapGross`，其中 `swapGross += math.Abs(pos.Value)`）；
  - [strategy.sql](../../modules/strategy/schema/strategy.sql) 的 `t_strategy_replay_bars` 增加 `c_swap_gross_value REAL NOT NULL DEFAULT 0`；
  - `modules/strategy/proto/strategy.proto` 的 `ReplayBar` 增加 `double swap_gross_value = 18;`；
  - 同步更新 `store/replays.go`（`sqlInsertReplayBar`、`sqlListReplayBars`、`sqlListReplayBarsBrief`）、`runner.go`、`precision.go`、`rpc/convert.go` 与前端 [strategy-types.ts](../../web/src/api/strategy-types.ts)。

#### （2）绩效累计器扩展（[metrics.go](../../modules/strategy/internal/replay/metrics.go) + `precision.go`）
以下字段全部序列化在既有 `c_metrics_json` 中，不增加主表列：

| 字段（JSON） | 类型 | 计算口径与边界规则 |
| --- | --- | --- |
| `annualized_volatility` | `*float64` | Welford 在线样本标准差 `s * sqrt(periodsPerYr)`；要求 `Bars >= minBars`（≥1 周）、有效样本 ≥2、无溢出 |
| `sharpe_ratio` | `*float64` | 无风险利率统一取 `0`：`(mean / s) * sqrt(periodsPerYr)`；区间不足一周、`s == 0` 或发生爆仓/期末权益 ≤ 0 时省略（`nil`） |
| `sortino_ratio` | `*float64` | 标准全样本下行偏差 `downsideDev = sqrt(Σ min(r_i, 0)^2 / n)`，`(mean / downsideDev) * sqrt(periodsPerYr)`；`downsideDev == 0`（零亏损期）、不足一周或爆仓时省略 |
| `calmar_ratio` | `*float64` | `annualized_return / max_drawdown`；无年化或 `max_drawdown <= 0` 时省略 |
| `max_drawdown_peak_at` | `time.Time` | 最大回撤起点（峰值）的 `bar_end`（无回撤时省略） |
| `max_drawdown_trough_at` | `time.Time` | 最大回撤谷底的 `bar_end` |
| `max_drawdown_recovered_at` | `time.Time` | 谷底后权益首次回到或超过该峰值的 `bar_end`（未恢复时省略） |
| `max_drawdown_bars` | `int` | 峰值到谷底经历的周期数 |
| `max_drawdown_recovery_bars` | `*int` | 谷底到恢复经历的周期数（未恢复时为 `nil`） |
| `positive_bars` / `negative_bars` / `flat_bars` | `int` | 有效统计期中 `bar_return > 1e-12`、`< -1e-12`、其余（含空仓/skipped）的期数 |
| `bar_win_rate` | `*float64` | `positive_bars / (positive_bars + negative_bars)`（剔除零波动空仓期；分母为 0 时省略） |
| `bar_payoff_ratio` | `*float64` | `avgPositiveReturn / abs(avgNegativeReturn)`（无负收益期时省略） |

- **关键边界约束**：
  1. **爆仓后冻结样本**：`outcome.Bankrupt` 触发之后各期权益不变（`bar_return = 0`），**停止向收益率均值/方差/下行偏差/正负期计数喂入数据**，防止爆仓后零收益把波动率拉低；
  2. **防非法 JSON**：所有 `*float64` 经 `math.IsNaN` / `math.IsInf` 守门，非法一律置 `nil` 并用 `round4Ptr` 修约；
  3. **透明口径**：在 `limitations(...)` 中追加一条固定说明：“夏普与索提诺按无风险利率 0、逐期收益按全年 bar 数年化；胜率与盈亏比为逐期（bar）口径，非逐笔开平仓口径”。

### 2.3 前端设计
- **拆分图表组件**：新增 `web/src/views/strategy/replay/replay-charts.vue`（复用已有的 `@visactor/vchart` 按需懒加载）与纯计算辅助函数放入 [model.ts](../../web/src/views/strategy/replay/model.ts)，避免 [replay/index.vue](../../web/src/views/strategy/replay/index.vue) 体积膨胀。
- **绩效卡片区升级**：在原有 8 项基础上扩充为 12 项（桌面 4 列 × 3 行、窄屏 2 列）：
  - 累计收益、年化收益、最大回撤（副行展示回撤起止/恢复状态，如 `峰值→谷底 N 期，恢复 M 期` / `尚未恢复`）、年化波动率；
  - 夏普比率、索提诺比率、卡玛比率、周期胜率 / 盈亏比（如 `54.2% / 1.18`）；
  - 平均单边换手、平均持仓数、总手续费、周期（ok/跳过）与未达成/清算。
- **图表区 3 个诊断 Tab**：
  1. **权益与仓位（默认）**：双 Y 轴 VChart（左轴：权益曲线；右轴：现货/股票模式绘“仓位利用率 `spot_value / equity`”，含永续模式绘“总敞口率 `(spot_value + swap_gross_value) / equity`”与“净敞口率 `(spot_value + swap_value) / equity`”）；支持运行中轮询的增量 `updateData`；
  2. **水下回撤**：基于 `series` 前端推导 `(equity - runningPeak) / runningPeak`，红色面积图，Tooltip 显示当前回撤 %、权益与历史峰值；
  3. **收益分布**：基于 `series` 的 `bar_return` 前端等宽分箱（约 30～40 桶）柱状图，叠加均值与 `±1σ` 垂直标线，顶部附勾选框“排除零收益/空仓期”与偏度/峰度/正负平期数统计。
- **明细展开行增加持仓占比条**：当该期持仓数 > 0 时，在持仓表内嵌列展示相对总权益的权重水平条（多头绿、空头红），天然兼容多空和 20+ 只标的。
- **一键导出 CSV**：回放详情头部增加“导出周期 CSV”按钮，基于已加载的 `series`（最多 20,000 行）在浏览器端生成 UTF-8 BOM CSV。

### 2.4 任务拆解与验收
| # | 内容 | 涉及文件 | 验收标准 |
| --- | --- | --- | --- |
| P2-1 | `ledger` + `strategy.sql` + `strategy.proto` + `store` + `runner` + `rpc` 增加 `SwapGrossValue` | `modules/strategy/internal/ledger/ledger.go`<br>`modules/strategy/schema/strategy.sql`<br>`modules/strategy/proto/strategy.proto`<br>`modules/strategy/internal/store/replays.go`<br>`modules/strategy/internal/replay/runner.go`<br>`modules/strategy/internal/replay/precision.go`<br>`modules/strategy/internal/rpc/convert.go` | `sqlite3 :memory: < modules/strategy/schema/strategy.sql` 通过；`git diff --check` 无告警；多空对冲永续单测验证 `SwapValue == 0` 且 `SwapGrossValue == 2 * equity` |
| P2-2 | `metrics.go` 扩展风险调整指标、最大回撤区间与恢复时长、正负收益期统计 | `modules/strategy/internal/replay/metrics.go`<br>`modules/strategy/internal/replay/precision.go`<br>`modules/strategy/internal/replay/runner.go`<br>`modules/strategy/internal/replay/metrics_test.go`<br>`modules/strategy/internal/replay/baseline_test.go`（如涉及快照） | 单测覆盖：正常序列数值精确核对、短于一周省略年化/Sharpe/Sortino/Calmar、零亏损期 Sortino 省略不报 Inf、爆仓截断后零期不污染波动率、回撤未恢复与恢复两种情形；`go test ./modules/strategy/...` 全绿 |
| P2-3 | 前端 `model.ts` 纯函数（指标解析、仓位/敞口序列、水下回撤、收益分箱、CSV 构建）+ `replay-charts.vue` + `replay/index.vue` | `web/src/api/strategy-types.ts`<br>`web/src/views/strategy/replay/model.ts`<br>`web/src/views/strategy/replay/model.test.ts`<br>`web/src/views/strategy/replay/replay-charts.vue`（新增）<br>`web/src/views/strategy/replay/index.vue` | `pnpm --dir web test` 通过；单策略/策略池、现货/永续/股票回放、运行中轮询刷新、已取消部分指标 4 种场景渲染正常；导出 CSV 用 Excel/Numbers 打开无乱码 |
| P2-4 | 同步文档 | `docs/模块/策略.md`（第 10 节）<br>`docs/模块/前端.md` | 文档与实际字段、限制说明一致（未上线项目直接修改 `t_strategy_replay_bars` 表结构，不建新表、不保留平滑迁移步骤） |

---

## Phase 3：策略回放单标的 K 线信号打点联动

### 3.1 目标
在回放详情中点击任意持仓或目标标的，直接弹出 K 线图并在图上标注该标的在区间内的**开仓、加仓、减仓、清仓、缺价清算**节点，用于直观复盘择时策略（`pool` + `hold`）与截面换仓行为。

### 3.2 关键设计（避开两个隐藏坑）
1. **坑 1：因子结果数据集未必包含完整的 `open/high/low` 列**
   - 点击标的打开 K 线时，前端先通过 `GetFactorTask(task.factor_task_id)` 拿到**源 K 线数据集 ID（`source_dataset_id`）**，再用既有 Storage `QueryTimeSeriesRows`（带 `limit` 单次查询）按 `(subject_id, [window_start, window_end])` 查询源数据集的完整 OHLCV；若回放区间早于当前 View 保留期导致无数据，明确提示“回放区间已超出 K 线 View 保留范围”，不画空图；若区间超过单次展示上限（如 5,000 根），以点击的周期为中心截取窗口并给出提示。
   - **View 保留范围的已确认取舍**：仅查 View（每序列保留最近 1 万根，加密 5m 约 35 天、1m 约 7 天，A 股 5m 约 10 个月，日线基本不受限），超出直接提示，不回落主存/归档。
2. **坑 2：全量拉取 20,000 期完整 `positions_json` 会拖垮浏览器**
   - **已确认方案**：在 `StrategyMgr` 新增只读接口 `ListReplayInstrumentEvents(replay_id, instrument_id, market)`，后端按 `(instrument_id, market)` 隔离提取该标的发生仓位变化的期次（推导 `开多 / 加多 / 减多 / 平多 / 开空 / 加空 / 减空 / 平空 / 反手 / 缺价清算`），覆盖完整回放区间；前端将回放 `bar_end_time` 精确映射到对应 K 线的 `bar_start` 时间戳进行打点。
3. **组件复用与 Overlay 渲染**：
   - 扩展 `kline-modal.vue` 支持 `markers?: KlineSignalMarker[]`，利用 `klinecharts@9.8.12` 的 `registerOverlay` 渲染开多/开空/加减仓/清仓/清算标记。

### 3.3 任务拆解与验收
| # | 内容 | 涉及文件 | 验收标准 |
| --- | --- | --- | --- |
| P3-1 | （若采用推荐方案）新增 `ListReplayInstrumentEvents` 只读 RPC 及单测（含服务目录 ACL 登记） | `modules/strategy/proto/strategy.proto`<br>`modules/strategy/internal/rpc/`<br>`modules/strategy/internal/store/replays.go`<br>`packages/servicecatalog/catalog.yaml`<br>`web/src/api/strategy.ts` | 单测验证多头开/加/减/平、空头开/平、同标的双市场（spot vs swap）隔离、缺价清算事件准确输出；服务目录校验通过 |
| P3-2 | `kline-modal.vue` 支持 `markers` Overlay 渲染，在回放明细表与目标列挂载点击入口 | [kline-modal.vue](../../web/src/views/data/view-browse/kline-modal.vue)<br>`web/src/views/data/view-browse/kline-markers.ts`（新增）<br>[replay/index.vue](../../web/src/views/strategy/replay/index.vue) | 点击任意标的弹出 K 线并正确标注买卖/清仓点，时区与当前空间严格对齐；与 Phase 1 指标开关及回放动画无冲突 |

---

## Phase 4：A 股大盘资金流与宏观流动性数据源（独立专项计划已就绪）

本阶段已结合 **2026-12-01 接口初测结果** 与最新代码架构（`FieldOffers` 收敛后不再修改 `metadata.yaml` 和 `extra-field-sources.ts`）展开为仓库内正式专项执行计划，完整字段规格、算术核验、防前视偏差规则与上线清单见：

👉 [A股大盘资金流与宏观流动性字段接入执行计划.md](A股大盘资金流与宏观流动性字段接入执行计划.md)

### 核心实测结论与设计摘要
1. **大盘资金流（`eastmoney_fund_flow`，10 字段，`GroupMarketFlow = "市场资金"`，`fill=prev`）**：
   - 接口：`https://push2his.eastmoney.com/api/qt/stock/fflow/daykline/get`（`secid=1.000001&secid2=0.399001&klt=101&lmt=0`），已验证 `f52 = f55 + f56`、`f57 = f60 + f61`；
   - 历史窗口为最近约 120 个交易日（早于窗口留空不报错；请求起点晚于最新交易日报普通错误，严禁包 `ErrNoClosedBar`）；上线初期引用 `mkt_*` 的策略只能回放这个窗口内的区间；
   - 单次云函数调用内按 `swsresearch` 模式 `sync.Mutex + loaded` 缓存，仅发 1 次请求（严守第 6a 节东财限流规范），限速配置对齐 `1/1/1`。
2. **宏观货币供应量（`eastmoney_macro_money`，7 字段，`GroupMacro = "宏观经济"`，`fill=prev`）**：
   - 接口：`https://datacenter-web.eastmoney.com/api/data/v1/get?reportName=RPT_ECONOMY_CURRENCY_SUPPLY&pageSize=500`，单次请求即返 2008-01 至 2026-10 全部 226 期历史；
   - 接口无发布日字段，按**统计月次月 16 日起生效**（`effectiveDate <= DateInt(day)` 二分取值）；对绝大多数月份保守，公布晚于 16 日的个别月份（如 2020 年 1 月的数据 2020-02-20 才公布）补历史会提前几天用到，实时与 `--force` 补采在这几天结果不同，见专项计划第 6 节。
3. **内置日线任务与因子**：
   - 未上线项目无需平滑迁移，直接原地更新内置全字段 A 股日线任务 `dasftksvjhj2jom4vhj0`（66 列：22 基础 + 44 附加）；
   - `stockcn_daily.yaml` 新增 `cn_m1_m2_spread`（回看 30）、`mkt_main_flow_ma`（回看 64）、`mkt_main_flow_ratio_ma`（回看 64）；两个资金流均值先用 `ts_last_valid(…, 5)` 兜底再求均值，避免单日缺值让 `scale` 引用的列为空、持仓按缺数出场。
4. **编码与发布测试顺序**：先完成全部编码、单测与多轮独立代码审查，再在发布测试阶段执行国内云函数出口 T0 实测（08:00 翻日 + ~15 并发验证）并编译发布。

---

## 5. 全量验证基线与风险控制

1. **每次合入前统一门禁**：
   - Go：`go test ./modules/strategy/... ./modules/collector/... ./modules/factor/... ./modules/cli/... ./packages/factorexpr/...`
   - Schema：`sqlite3 :memory: < modules/strategy/schema/strategy.sql` 与 `git diff --check`
   - 前端：`pnpm --dir web test`、`pnpm --dir web build`
   - 仓库总门禁：`make verify`（含边界检查 `check-module-boundaries.sh`、格式与 proto 检查）
2. **上线注意事项（未上线项目，不考虑平滑迁移）**：
   - Phase 2 直接修改现有表 `t_strategy_replay_bars` 增加 `c_swap_gross_value`（不建新表），发布时直接按新 schema 重建/刷新回放库；
   - Phase 4 直接原地更新内置日线任务 `dasftksvjhj2jom4vhj0`，发布时重建对应采集任务与数据集；上线测试阶段核对国内出口 08:00 翻日与并发表现。

---

## 6. 已确认决策（2026-12-01）

1. **实施顺序**：按 **Phase 1 → Phase 2 → Phase 3 → Phase 4** 依次推进；每阶段完成后启动独立审查 Agent 做多轮代码审查直至无问题；全部完成后再做一轮全量终审，最后编译发布到正式环境。
2. **Phase 1 Tooltip**：开启指标及 K 线 Tooltip（`indicator.tooltip: Always`，`candle.tooltip: FollowCross`）。
3. **Phase 2 粒度与表结构**：CSV 基于 `series` 导出周期汇总列；仅修改现有表 `t_strategy_replay_bars` 增加 1 列，不建新表、不考虑历史兼容与平滑迁移。
4. **Phase 3 接口与取数**：后端新增轻量只读 RPC `ListReplayInstrumentEvents` 覆盖完整回放区间；K 线仅查 View，超出 View 保留范围明确提示不画空图。
5. **Phase 4 归属与节奏**：10 个 `mkt_*` + 7 个 `cn_*` 直接并入内置全字段日线任务并原地更新 `dasftksvjhj2jom4vhj0`；全部编码与审查完成后再统一编译发布测试。
