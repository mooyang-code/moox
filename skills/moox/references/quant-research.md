# AI 量化研究与因子研发 SOP（防幻觉闭环与上线前评审）

本指南面向 Agent 与研究者的协同因子研发：在 MooX 平台上完成**上下文核验 → 数据体检 → 假说与表达式离线评估/六维压测 → 可交易性回放、IS/OOS 切分与组合相关性对比 → 观察实例/模拟盘 True OOS 试跑 → 上线前硬逻辑与回撤预案复核**的完整闭环。

> **不可逾越的铁律（每次研究前先核对）**
> 1. **零幻觉上下文**：动手写任何因子表达式、策略 DSL 或 CLI 命令前，必须先跑第 1 节拉取真实算子白名单、市场字段字典与现有策略池现状；严禁凭记忆编造算子名、字段名或命令参数。
> 2. **禁止直连运行中因子机的 Pebble 目录**：`factor-engine` 打开本地 `seriesstore` 持排他锁，离线研究统一读取归档 `.csv.gz` 分区目录或本地 CSV，绝不把 `--input` 指向运行中因子机的数据目录。
> 3. **尊重平台存储与回放边界**：View 默认单序列上限 10,000 根（1h 约 417 天），单次回放上限 20,000 根（1h 约 833 天）；跨 3～10 年长历史单因子研究统一走归档数据 + `factor local` 离线工具，不靠抬高线上内存上限硬扛。
> 4. **先假说后编码，如实统计全部试验次数**：每个研究思路开工前固定唯一 `--idea-id` 并在固定研究根目录（或显式 `--trial-log`）下运行；注意**仅 `factor local stress` 自动记入 `./.moox-research-trials.jsonl`**，`report` 批量筛查、参数邻域扫描与策略回放改参均不自动入账，须通过整库压测或终验显式传 `--trials` 如实折减 Deflated Sharpe Ratio（DSR），严禁换 `--idea-id` 或滥用 `--no-trial-log` 洗白试验次数。
> 5. **外部写操作先预览、实盘由人拍板**：创建线上因子/策略、启用实例、确认实盘及模拟/实盘账户写操作均遵循 [`../SKILL.md`](../SKILL.md) 安全边界；**回撤预案属于人工硬逻辑纪律，只进第 3 节评审表，严禁在策略或交易逻辑中写成全自动“回撤越跌越加仓”的下单代码**。

执行命令前先按 [`cli-bootstrap.md`](cli-bootstrap.md) 加载当前平台的 `moox-cli`（`source "<SKILL_DIR>/find_bin.sh"` 导出 `"$MOOX_CLI"`；以下示例均使用 `"$MOOX_CLI"`，在源码仓或产物包根目录也可写 `./bin/moox-cli`）。

---

## 1. 零幻觉上下文拉取清单（动手前必跑）

在提出因子构想或生成第一行 YAML 前，按顺序拉齐以下四类事实输入给上下文：

### 1.1 算子白名单与表达式规范

```bash
# 1. 拉取与因子引擎同源的内置算子完整 JSON 白名单（离线可用，无需连集群）
"$MOOX_CLI" factor local functions --json

# 2. 若目标集群启用了自定义 wasm UDF 算子（udf.*），连集群查完整线上可用函数清单
"$MOOX_CLI" factor functions
```

- 表达式语法、空值三值逻辑、回看推导、成员列名规则及 WorldQuant BRAIN 等价配方（含不适用项边界）以 [`factor-dsl.md`](factor-dsl.md) 为准。
- 注意：`factor local` 系列工具是纯离线子命令（`functions`、`check`、`eval`、`inspect`、`report`、`stress`），其中信号报告 `report` 与六维压测 `stress` 是**两条独立子命令**。

### 1.2 市场字段字典与数据集真实列

```bash
# 1. 查看各市场/品种/频率支持的基础行情列与可选附加字段（extra_fields，含适用市场与频率）
"$MOOX_CLI" collector data-type list

# 2. 针对线上已建好的具体源数据集，核对它实际已开通的列名（任务建好后输出字段不可新增）
"$MOOX_CLI" metadata dataset columns --space-id <空间> --dataset-id <源数据集ID>
```

- **A 股日线与 1h 附加字段**：先读 [`ashare-daily.md`](ashare-daily.md)（确认 `adj_factor`、`sw_l1`～`sw_l3`、81 项 `fin_*`、`turnover_rate`、`total_shares`、`float_shares`、`limit_pct`、`mkt_*`、`cn_*`、`ff_*`、`notice_*` 的历史深度与生效口径，例如大盘资金流仅近约 120 个交易日、财务无营业成本/毛利列改用营业利润率）。
- **加密市场附加字段**：币安永续支持在建任务时加选 `funding_rate`、`funding_count`（`fill=zero`，拒绝 `ingest=scf`）；Binance 与 OKX 永续均支持加选 `premium_index`（永续溢价指数）、`mark_basis`（标记基差，拒绝 `ingest=stream`）以及 `open_interest`（基础币持仓量）、`oi_value`（USD 持仓价值）、`ls_account_ratio`（全市场多空人数比）、`top_ls_account_ratio`（大户多空人数比）与 `top_ls_position_ratio`（大户多空持仓比，仅支持 `--ingest local`），均设 `fill=prev`、适用 `5m`/`15m`/`30m`/`1h`/`1d`。使用前先用 `metadata dataset columns` 确认目标数据集已开通对应列；跨交易所比较时注意：① `premium_index` 币安直采官方冲击价溢价指数、OKX 采用 `(close - index_close) / index_close`；② `top_ls_*_ratio` 币安按保证金前 20%、OKX 按持仓价值前 5%；③ 持仓量与多空比公开 REST 历史深度受限（币安仅近 30 天、OKX 约 1440 根即 `1h` 约 60 天 / `1d` 约 4 年，且 OKX 实时采集在收盘后 4 分钟定稿写入），长历史研究须靠持续实时积累配合 Archive 归档沉淀，并在开工前用 `factor local inspect` 核对覆盖窗口。各市场采集差异见 [`collector.md`](collector.md)。

### 1.3 策略 DSL 与现有策略池现状

- 策略 DSL 语法、市场模式、配权、换仓、止损与策略池约束以 [`strategy-dsl.md`](strategy-dsl.md) 为准。
- 动笔前先盘点当前空间已有的策略实例与基准回放，明确新思路要补充哪类低相关 alpha，避免重复开发已有因子：

```bash
"$MOOX_CLI" strategy instance list --space-id <空间>
"$MOOX_CLI" strategy replay list --space-id <空间>
```

### 1.4 离线研究目录与数据准备（零锁冲突）

> **先建输出目录**：`factor local inspect/report/stress`、`archive partitions download` 与 `data rows export` 写入 `--output` 时**不会自动创建父目录**；若目录不存在，`factor local stress` 甚至会先写完试验账本再因无法创建输出文件报错退出。开始前先在固定研究根目录一次性建好目录：

```bash
mkdir -p ./research ./reports ./research-data/crypto-swap-1h ./research-data/stockcn-1d
```

- **长历史（首选，跨多年）**：使用归档 `.csv.gz` 分区目录（详见 [`archive.md`](archive.md)）。可直接读取因子机归档目录的只读副本（一并携带 `dataset.json` 保留准确字段填充规则），或经 `archive partitions list` + `archive partitions download` 流式下载带 SHA-256 校验的分区文件到本地研究目录：
  - **分区键规则**：日内数据集（如 `1h`）按日分区，分区键为 `YYYY-MM-DD`（如 `2026-10-15`）；日线及以上（`1d`）按月分区，分区键为 `YYYY-MM`（如 `2026-10`）。
  - `archive partitions list` 默认每页 50 条，跨多年日分区须配合 `--page` 翻页；单独下载的分区文件不含 `dataset.json`，离线工具缺期填充会退回默认规则。

```bash
# 加密 1h（日分区）：列出并下载到 ./research-data/crypto-swap-1h/
"$MOOX_CLI" archive partitions list --space-id crypto --dataset-id <1h源数据集ID> \
  --from-month 2025-01 --to-month 2026-12 --page 1 --page-size 50
"$MOOX_CLI" archive partitions download --space-id crypto --dataset-id <1h源数据集ID> \
  --partition 2026-10-15 --output ./research-data/crypto-swap-1h/20261015.csv.gz

# A 股 1d（月分区）：列出并下载到 ./research-data/stockcn-1d/
"$MOOX_CLI" archive partitions list --space-id stockcn --dataset-id <1d源数据集ID> \
  --from-month 2020-01 --to-month 2026-12 --page 1 --page-size 50
"$MOOX_CLI" archive partitions download --space-id stockcn --dataset-id <1d源数据集ID> \
  --partition 2026-10 --output ./research-data/stockcn-1d/202610.csv.gz
```

- **短期线上切片（辅助）**：数据尚在 Storage 保留期内且只需抽样验证时，可用 `data rows export` 导出 JSON 并用技能附带脚本转为 CSV（详见 [`data-query.md`](data-query.md) 与 [`factor-dsl.md`](factor-dsl.md) 第 9 节）：

```bash
"$MOOX_CLI" data rows export --space-id crypto --dataset-id <源数据集ID> \
  --subject BTC-USDT --frequency 1h --from 2026-09-01T00:00:00Z --to 2026-11-01T00:00:00Z \
  --columns open,high,low,close,volume,quote_volume --page-size 2000 --output ./research-data/btc-1h.json
python3 "<SKILL_DIR>/scripts/factor_py_check.py" rows-to-csv ./research-data/btc-1h.json --output ./research-data/btc-1h.csv
```

---

## 2. 四步闭环研发工作流（SOP）

### Step 1：数据体检（6 Tips，`factor local inspect`）

拿到本地 CSV / `.csv.gz` 文件或归档分区目录后，**严禁跳过体检直接写因子**。先运行 `factor local inspect` 自动完成 BRAIN 6 Tips 数据体检（`--format json` 含下表全部原始指标字段，`--format markdown` 面向人工阅读，频率以中文展示如“季频级（约 66 期）”且省略部分极值与起止字段）：

```bash
# 加密 1h 归档目录体检（输出完整 JSON 供逐项核验；需人读摘要可改 --format markdown）
"$MOOX_CLI" factor local inspect \
  --input ./research-data/crypto-swap-1h \
  --freq 1h \
  --from 2024-01-01 --to 2026-12-01 \
  --columns open,high,low,close,volume,quote_volume,funding_rate \
  --format json --output ./reports/inspect-crypto-1h.json

# A 股 1d 归档目录体检（重点核对复权因子、行业、财务与流动性列）
"$MOOX_CLI" factor local inspect \
  --input ./research-data/stockcn-1d \
  --freq 1d \
  --columns close,volume,amount,adj_factor,sw_l1,limit_pct,turnover_rate,total_shares,fin_revenue_ttm,fin_net_profit_parent_ttm \
  --format json --output ./reports/inspect-stockcn-1d.json
```

**逐项核对的 6 个检查点与决策门控（JSON 字段口径）**：

| 检查点 | 关键 JSON 字段 | 研发决策含义 |
| --- | --- | --- |
| 1. 全池覆盖率 vs 行内非空率 | `cs_coverage_mean`、`cs_coverage_min`、`row_non_null_mean`、`missing_ratio` | 区分“早期标的尚未上市（整行缺失）”与“字段本身大面积空值”；有效覆盖过低或仅覆盖少量标的的列慎用于宽截面排名 |
| 2. 有效时间范围 | `first_valid_time`、`last_valid_time`、`time_coverage_ratio` | 确认字段历史是否覆盖完整牛熊周期；短历史列（如 A 股 `mkt_*` 仅近 ~120 交易日）不得混入多年回测做全期对比 |
| 3. 真实更新频率 | `inferred_frequency`（如 `per_bar`/`quarterly_like`）、`update_change_rates`（`1`/`5`/`22`/`66`/`252` 期）、`median_update_interval` | **核心防坑**：窗口必须与真实更新周期匹配！例如 `quarterly_like`（Markdown 显示“季频级（约 66 期）”）的财报字段做 `delta(x, 5)` 绝大多数日子恒为 0，应改用 `66`/`252` 交易日或 `ts_bars_since` 事件变更写法 |
| 4. 零值与正负占比 | `zero_ratio`、`positive_ratio`、`negative_ratio` | 识别稀疏事件列（如 `notice_count`、`funding_count`）、含负值科目（如净利润、股东权益）以及是否有异常负成交量/负价格 |
| 5. 分位数与极值分布 | `min`、`p1`、`p5`、`p25`、`p50`、`p75`、`p95`、`p99`、`max` | 厚尾极值明显时，在因子表达式里显式使用 `cs_winsorize(x, 3)` / `gs_winsorize(x, 3, sw_l1)`、`log` 或 `cs_rank` |
| 6. 市场必备列完整性 | `adj_factor`、`sw_l1`、`limit_pct`、`funding_rate` 等 | A 股缺 `adj_factor` 时绝不用裸 `close` 算跨日收益率；加密永续做资金费相关策略须确认 `funding_rate` 覆盖无大段断档 |

> 若体检触发严重缺失告警、历史跨度不足或真实更新频率与假说冲突，**在此止步**，先换数据源或修正假说，不要带着脏数据进入 Step 2。

---

### Step 2：假说 → 表达式 → 本地编译、信号评估与六维压测

#### 2.1 先立假说与固定 `--idea-id`

在写 YAML 前，用不超过 3 句话写明经济学假说（赚谁的钱、为何有效、在何种机制下可能失效），并为其分配一个固定、语义清晰的 `--idea-id`（例如 `crypto_rev_vol_2026q4` 或 `cn_opmargin_drift`）。同一研究思路下的全部变体、窗口调整与表达式改写**必须共用同一个 `--idea-id`**，并在固定研究目录执行（或统一传 `--trial-log <固定路径>`，防止切换目录导致账本从 0 计数）。

按 [`factor-dsl.md`](factor-dsl.md) 写出候选因子库 YAML（格式为 `[{factor_id, name, spec}]`，单库可放多个假设变体并行评测）：

```yaml
- factor_id: rev_vol_adj
  name: 波动率调整短期反转
  spec: |
    params:
      ret_win: {type: int, min: 2, max: 48, default: 6}
      vol_win: {type: int, min: 12, max: 168, default: 48}
    let:
      ret: pct_change(close, ret_win)
      vol: ts_std(pct_change(close, 1), vol_win)
    output: -cs_winsorize(ret / vol, 3)
```

#### 2.2 离线编译检查（`factor local check`）

```bash
"$MOOX_CLI" factor local check --library ./research/lib.yaml
```

核对项：
- `ok: true`；
- `input_columns` 全部命中 Step 1 体检通过的列；
- `lookback` 在目标市场本地历史与引擎 `window.lookback` 容忍范围内；
- `cross_section_points` 合理（时序套截面如 `ts_mean(cs_rank(x), N)` 会按窗口成倍放大每期截面重算次数，分钟级长窗口须警惕）。

#### 2.3 单/多因子信号评估报告（`factor local report`）

```bash
# 加密 1h 批量信号评估（注意 --from 需提前预留至少 lookback 根数据；此处仅看样本内，保留末尾 OOS 留白）
"$MOOX_CLI" factor local report \
  --library ./research/lib.yaml \
  --input ./research-data/crypto-swap-1h \
  --freq 1h \
  --from 2024-01-01 --to 2026-06-01 \
  --horizons 1,4,24 \
  --decay-lags 1,2,3,5,10 \
  --quantiles 5 \
  --workers 4 \
  --format markdown --output ./reports/report-crypto.md

# A 股 1d 信号评估（必须带 --observed-grid --adj-col adj_factor，行业中性化传 --group-col sw_l1）
"$MOOX_CLI" factor local report \
  --library ./research/lib.yaml \
  --input ./research-data/stockcn-1d \
  --freq 1d \
  --from 2019-01-01 --to 2025-06-01 \
  --observed-grid \
  --adj-col adj_factor \
  --group-col sw_l1 \
  --horizons 1,5,20 \
  --decay-lags 1,2,3,5,10 \
  --quantiles 5 \
  --format markdown --output ./reports/report-stockcn.md
```

重点解读：
- **样本外留白**：在离线挖掘阶段就严格预留最后一段样本外区间（如最新 20%～30% 或近 1 年）不参与选参，只在定稿后一次性检验。
- **IC / RankIC 与 HAC 显著性**：`horizon > 1` 时 `ic_t_stat` / `rank_ic_t_stat` 已使用 Newey-West HAC 修正重叠前瞻收益自相关；关注 `rank_ic_mean`、方向稳定性、`rank_icir` 与胜率。
- **分层单调性与多空表现**：检查各分位组（Q1→Q5）收益是否单调（`monotonicity`），以及 1x 总敞口等权多空的 `sharpe`、`max_drawdown`、`avg_turnover` 与 `gross_margin_bps`（毛 Margin 过低时实盘手续费会直接吞噬全部收益）。
- **衰减与换仓周期匹配**：结合信号自相关和增量前瞻衰减曲线选择合理的持仓/调仓周期（例如 1h 信号若在滞后 1 根即衰减殆尽，往往是微结构噪音而非可交易 alpha）。
- **分组中性化与分行业 IC**：传入 `--group-col` 后检查 `group_neutral_ic` 是否大幅塌陷，确认收益来自行业内选股而非单押一两个行业。
- 默认开启 `--fill-gaps` 按生产 `seriesstore` 规则填充单标的内部缺期并仅在真实行上输出统计，与线上因子引擎保持同口径（仅在核对旧 Python 因子等价性时才用 `factor local eval --no-fill-gaps`）。
- **试验计数注意**：`factor local report` **不会写入** `./.moox-research-trials.jsonl`；记录你在 `report` 中实际筛选过的变体总数，便于在 2.4 步如实并入试验次数与 DSR 计算。

#### 2.4 六维鲁棒性压力测试与 Deflated Sharpe（`factor local stress`）

信号初筛通过后，**必须**运行六维压测并携带固定的 `--idea-id`。为防止只压测筛出来的唯一赢家导致试验账本低估 `M`，推荐**省略 `--factor-id` 对同思路因子库的全部候选变体一起跑 `stress`**，或在终验单个优胜因子时把“账本次数 + 未入账的 `report` 与回放选参次数”用 `--trials <总次数>` 显式传入重算严格 DSR：

```bash
# 加密 1h 六维压测（省略 --factor-id 将库内同思路变体全部纳入账本；自动探测 open 与 quote_volume 列）
"$MOOX_CLI" factor local stress \
  --library ./research/lib.yaml \
  --input ./research-data/crypto-swap-1h \
  --freq 1h \
  --from 2024-01-01 --to 2026-06-01 \
  --horizon 4 \
  --quantiles 5 \
  --idea-id crypto_rev_vol_2026q4 \
  --format markdown --output ./reports/stress-rev-vol.md

# A 股 1d 六维压测（读取原始采集归档时省略 --cap-col 自动以 amount 流动性代理规模中性化；
# 仅当输入为已含市值列的因子结果归档或外部 CSV 时才可传 --cap-col total_mv）
"$MOOX_CLI" factor local stress \
  --library ./research/lib.yaml \
  --input ./research-data/stockcn-1d \
  --freq 1d \
  --from 2019-01-01 --to 2025-06-01 \
  --observed-grid \
  --adj-col adj_factor \
  --group-col sw_l1 \
  --liquidity-col amount \
  --horizon 5 \
  --idea-id cn_alpha_2026q4 \
  --format markdown --output ./reports/stress-cn-alpha.md
```

**六维压测自动检查清单与红线口径**（对应 `packages/factorexpr/tool/stress.go`）：

| 维度 | 检查内容 | 标红（`red`）/ 警告（`warn`）触发口径 |
| --- | --- | --- |
| 1. 去量级压测（`de_magnitude`） | 原始 `scale(cs_demean(x))` 对比 `cs_rank(x)`、`sign(cs_demean(x))`、`sign(cs_rank(x)-0.5)` | 任一变体爆仓（无条件）、基线显著时无法建仓或夏普较原始回落 `> 40%` 标红；原始单标的平均最大权重 `> 25%` 警告 |
| 2. 延迟与执行价探测（`delay_plus1` / `next_open`） | 对比 `Delay 0 (close→close)`、`Delay +1 (close→close)` 与 `Delay 0 (next_open→next_open)` | 基线 IC 显著时：`Delay +1` IC 下跌 `≥ 70%` 标红（`≥ 40%` 警告，疑似前视偏差或微结构噪声）；`next_open` 较 `close` IC 下跌 `≥ 50%` 标红（收盘价价差反转幻觉） |
| 3. 参数 `±20%` 邻域扫描（`param_scan`） | 对每个声明的 `params` 扫 `0.8x / 0.9x / 1.0x / 1.1x / 1.2x`（小整数补 `±1`） | 邻域任一点爆仓（无条件），或基线显著时出现夏普/RankIC 变号、退化为常值、夏普回落 `> 50%` 触发警告（参数尖峰过拟合） |
| 4. 流动性收缩（`sub_universe`） | 按 `--liquidity-col` 滚动 `--liquidity-window`（默认 20）期均值缩至高流动性 Top 50% 与 Top 30% | 子池爆仓（无条件），或基线夏普显著时跌幅超广度折算红线 `1 - 0.75·√ratio`（Top 50% 约 `47.0%`、Top 30% 约 `58.9%`；不可分层或基线夏普不显著时回退 RankIC 显著下的跌幅 `> 50%` 或退化为常值）标红 |
| 5. 分组中性化切换（`neutralization`） | 对比无中性化、行业中性（`--group-col`）与市值/规模 5 分桶中性（`--cap-col`，缺则用流动性代理） | 基线 RankIC 显著时，中性化后信号方差归零（100% 被分组吸收）或 RankIC 衰减 `> 50%` 触发警告（注意：无市值列用 `amount` 代理时实质为流动性中性化） |
| 6. 试验账本与 DSR（`trial_dsr`） | 按 `--idea-id` 聚合 `./.moox-research-trials.jsonl`（完全相同定义/配置/输入自动去重），按 Bailey & López de Prado (2014) 算 DSR | 累计试验 `> 50` 次触发过拟合红线；工具本身**不按 DSR 数值自动标红**，人工评审建议以 `DSR ≥ 0.95` 为参考门槛（只读临时验算才用 `--no-trial-log`） |

**重要判定前提与退出门槛（必读）**：
- **基线统计显著性门槛与静默跳过说明**：维度 1～5 的全部衰减类 `red`/`warn` 判定均以基线统计显著为前提（`IC`/`RankIC` 需 `|均值| ≥ 0.01`，组合夏普需 `|Sharpe| ≥ 0.5`，且样本 `≥ 10` 期时均需 `|t| ≥ 1.5`）。当基线不显著时：
  - 维度 1、2、4、5 会在各自 `message` 中提示「基线统计显著性不足，跳过……判定」，**不会生成 `alerts`**；
  - **特别注意维度 3（`param_scan`）**：基线不显著时其 `message` 保持为空、`triggered` 为 `false`、`sign_flip_count` 停在 `0`（Markdown 会显示“夏普变号 0 次”），因此**必须先核对 `baseline_long_short.sharpe` 与 `baseline_ic` 的 `rank_ic_mean`、`rank_ic_t_stat` 是否跨过门槛**，未达标时维度 3 一律视为未检验。
- **基线爆仓前提**：维度 1、3、4 的爆仓告警仅在**基线未爆仓**时触发（触发不受显著性门槛屏蔽）；若**基线组合自身已爆仓**（`baseline_long_short.bankrupt == true` 或 `de_magnitude` 中 `raw` 变体的 `portfolio.bankrupt == true`），这几个维度不会再产出爆仓红线（仅在 `trial_dsr.message` 提示“多空组合已爆仓”），必须直接检查基线 `bankrupt` 标志。
- **硬退出门槛**：
  1. **基线自身爆仓**（`baseline_long_short.bankrupt` 或 `de_magnitude` 中 `raw` 变体 `portfolio.bankrupt` 为 `true`）→ **直接淘汰**；
  2. 触发任一 `red` 红线且无法用硬逻辑根除（例如 `Delay +1` 归零、去量级崩塌、微盘依赖、累计试验超红线）→ **直接淘汰**；
  3. 基线未达显著性门槛（含维度 3 静默跳过）或关键维度因缺列被跳过（如缺失 `open` 导致未测 `next_open`、A 股漏传 `--group-col`）→ **一律视为未通过或未检验，严禁把“0 条告警”当作压测通过放行进入 Step 3**；**仅两类场景允许标为「不适用」**：① 加密等无行业分类列的市场，行业中性化（`mode == "industry"`）标不适用（但**仍须完成规模/流动性分桶中性化**）；② 未声明 `params` 的无参数因子，维度 3（`param_scan`）标不适用。

---

### Step 3：可交易性回放、IS/OOS 切分与组合相关性对比

离线信号通过六维压测后，将因子合入线上因子定义与因子任务（流程见 [`factor-dsl.md`](factor-dsl.md) 第 8 节，写生产操作须先向用户说明并获确认）。**注意：启用新成员不会自动补算历史**，使用 `--input view` 回放前须先提交历史补算并确认完成（`--from` / `--to` 为 RFC3339 左闭右开）：

```bash
"$MOOX_CLI" factor recalc submit --avoid auto --space-id <空间> --task-id <因子任务ID> \
  --from 2026-01-01T00:00:00Z --to 2026-12-01T00:00:00Z
"$MOOX_CLI" factor recalc show --space-id <空间> --job-id <补算作业ID>
```

#### 3.1 策略 DSL 语法与列校验

```bash
"$MOOX_CLI" strategy validate \
  --space-id <空间> \
  --dsl-file ./research/strategy.yaml \
  --factor-task swap=<永续因子任务ID>
```

#### 3.2 发起真实口径回放（`strategy replay start`，严守防偷看 OOS 顺序）

> **防偷看 OOS 纪律**：策略调优阶段**只回放到样本内切分点 `split_time`**（或在管理台回放页开启「遮盖 OOS」开关），严禁边看全样本边反复改 DSL 与参数；同时把 Step 3 改参重跑的次数人工计入评审表总试验次数 `M`。**仅在逻辑与参数全部定稿后**，才将 `--to` 放宽至全样本跑一次终验回放，并用 3.4 节 `strategy replay split` 一次性核对 IS/OOS 一致性。

```bash
# 加密永续 1h 回放示例（--input view 须在 10,000 根上限 ≈ 417 天内；此处 334 天 ≈ 8,016 根）
# 如需 1h 跨 2 年验证，改用 --input compute（上限 20,000 根 ≈ 833 天，需因子机本地历史齐全）或按年分段跑离线 factor local report
"$MOOX_CLI" strategy replay start \
  --space-id crypto \
  --dsl-file ./research/strategy.yaml \
  --factor-task swap=<永续因子任务ID> \
  --from 2026-01-01T00:00:00Z --to 2026-12-01T00:00:00Z \
  --input view \
  --fill-mode next_open \
  --swap-fee-bps 5 \
  --slippage-bps 2 \
  --funding-column funding_rate \
  --rebalance-threshold 0.05 \
  --compact-bars

# A 股 1d 主帧策略回放示例（主帧 1d View 同时含 adj_factor 与 limit_pct，自动启用除权复权与涨跌停拦截）
"$MOOX_CLI" strategy replay start \
  --space-id stockcn \
  --dsl-file ./research/strategy_cn_1d.yaml \
  --factor-task equity=<日线因子任务ID> \
  --from 2024-01-01T00:00:00Z --to 2026-12-01T00:00:00Z \
  --input view \
  --fill-mode next_open \
  --spot-fee-bps 8 \
  --slippage-bps 5 \
  --rebalance-threshold 0.05 \
  --compact-bars
```

关键参数与防坑：
- `--fill-mode next_open`：消除“当根 `close` 算完信号立刻按同根 `close` 成交”的理想化偏差，股票日线与短周期反转必选。
- `--rebalance-threshold`：填实盘/模拟组合将使用的调仓阈值（如 `0.05`）；不填时每根按 0 阈值精确调仓，会严重高估换手与手续费。
- `--compact-bars`：候选池宽或区间长时强烈建议开启，不存逐期全量 `targets_json`/`positions_json`，仅保留曲线、指标、摘要与仓位变动事件，防止 SQLite 膨胀。
- **View 长度与 A 股主帧边界**：
  - `--input view` 超出 View 保留窗口时，服务端会拒绝并在错误里给出可用最早起点；加密 1h View 上限约 417 天（10,000 根），`--input compute` 上限 20,000 根（1h 约 833 天，不支持策略池与股票市场）。
  - A 股回放**只从主帧 `equity` View 读取 `adj_factor` 与 `limit_pct`**（不从附加来源 `daily:equity` 读取）。若策略是日内主帧 + `sources: {daily: {bar: 1d}}`（绑定 `--factor-task equity=<日内任务> --factor-task daily:equity=<日线任务>`）：A 股内置 `1h` 源含 `adj_factor` 但不含 `limit_pct`（不拦截涨跌停），`5m` 源两者皆无且同样受 View 10,000 根 / 回放 20,000 根限制。
- **固定基准回放**：回放按空间有条数（50 条）与保留期（90 天）清理限制；对要长期留作对照的基准回放或现有实盘镜像回放，完成后立即固定：

```bash
"$MOOX_CLI" strategy replay pin --space-id <空间> --replay-id <基准回放ID>
```

- **全池等权基准模板**：需要计算策略相对“全市场等权”的超额收益与信息比率（IR）时，可用下方最小 DSL 草稿配 `--compact-bars` 跑一条基准回放并 `pin`（**股票策略严禁写 `market`**；加密单市场回放可省略 `market` 或写 `market: {select: swap}` / `{select: spot}`，加密双市场或策略池成员必须显式写如 `market: {select: both, prefer: swap}`）：

```yaml
name: full_universe_equal_weight
rules:
  - id: equal_weight
    type: rank
    score: "0"
    select:
      top: 10000
    weight:
      total: 1
```

#### 3.3 回放全维质量诊断（`strategy replay show`）

```bash
"$MOOX_CLI" strategy replay show --space-id <空间> --replay-id <回放ID>
```

解析返回的 `replay.metrics_json`（JSON 字符串），逐项检查：
1. **一票否决异常项**：
   - `bankrupt_at`：权益首次 ≤ 0（**模拟爆仓**）时刻；**非空直接一票否决**；
   - `liquidations`：标的连续缺价达到上限后按最后价强制清算的次数（注意：它不是爆仓，但次数偏高说明数据源存在长期断档或退市标的未清理）；
   - `unfilled_bars`：存在目标未完全达成的期数（涵盖涨跌停不可成交、缺价等全部未成交原因）。
2. **成本安全垫**：`gross_margin_bps`（毛 Margin）是否达到单边综合交易成本（手续费 + 滑点）的 **2 倍以上**，`net_margin_bps` 是否稳健为正。
3. **风险调整收益**：核对 `daily_sharpe_ratio`、`max_drawdown`、`calmar_ratio`、`total_fee`、`total_slippage`、`total_funding`；`fitness` 仅按 BRAIN 等价口径作参考，**不作为硬准入门槛**。
4. **跨年稳定性与老化检查**：逐年检查 `yearly`、`quarterly`、`worst_year` 与 `recent_two_years`（`recent_two_years` 仅在回放实际跨度超过 2 年时给出，因此 1h View 回放不含该字段，需结合 `--input compute` 回放或归档上的离线分年 `factor local report` 排查近 2 年是否横盘老化）。
5. **多空分腿归因**：核对 `leg_attribution`（`long` 与 `short` 的 `price_pnl`、`fee`、`slippage`、`funding`、`net_pnl`、`average_exposure`），确认多空两腿并非“一腿暴赚、一腿被资金费或单边行情持续反噬”。
6. **事后 Beta 与资金容量**：核对 `ex_post_beta`（加密对 BTC-USDT，股票对全池复权等权；多空市场中性策略应接近 0）与 `capacity_p10`（按 1% 成交额估算的 10% 低分位资金容量，应显著高于计划实盘规模）。
7. **局限说明**：务必逐条读完 `limitations`（如 A 股是否缺少 `adj_factor`/`limit_pct` 导致降级、未设调仓阈值等）。

#### 3.4 样本内 / 样本外切分检查（`strategy replay split`）

对定稿后的全区间终验回放执行只读切分重算：

```bash
"$MOOX_CLI" strategy replay split \
  --space-id <空间> \
  --replay-id <定稿回放ID> \
  --split-time 2026-08-01T00:00:00Z
```

核对真实返回字段：`in_sample` 与 `out_of_sample` 各自的 `total_return`、`annualized_return`、`max_drawdown`、`sharpe_ratio`、`daily_sharpe_ratio`、`average_turnover`，以及顶层 `sharpe_consistency`、`daily_sharpe_consistency` 与 `note`（注意：`EvaluateReplaySplit` **不返回毛/净 Margin**；如需核对分段 Margin，看 `strategy replay show` 的 `yearly`/`quarterly` 或按 IS/OOS 区间分别跑两段回放）。若 OOS 指标相对 IS 断崖式衰减或转负，视为样本内过拟合，不得硬上实盘。

#### 3.5 多回放日频对齐对比、双相关矩阵与边际贡献（`strategy replay compare`）

新策略的真正价值不在单策略夏普多高，而在**对现有组合的增量边际贡献**。将新候选回放与现有实盘策略回放放入服务端 `CompareReplays` 统一按共同区间日频严格内连接对齐对比（单次 2～10 条）：

```bash
# 1. 策略池内部双相关与边际贡献预览（不要把全池基准混进来，以免改变矩阵的“等权组合下跌日”集合）
"$MOOX_CLI" strategy replay compare \
  --space-id crypto \
  --replay-id <现有策略1回放ID> \
  --replay-id <现有策略2回放ID> \
  --replay-id <新候选策略回放ID> \
  --base-weights '{"<现有策略1回放ID>":0.5,"<现有策略2回放ID>":0.5}' \
  --candidate-id <新候选策略回放ID> \
  --candidate-weight 0.2

# 2. 相对全池等权基准的超额收益与信息比率（IR）
"$MOOX_CLI" strategy replay compare \
  --space-id crypto \
  --replay-id <新候选策略回放ID> \
  --replay-id <全池等权基准回放ID> \
  --benchmark-id <全池等权基准回放ID>
```

重点核查：
- **共同对齐天数与样本充足性**：相关矩阵中，全样本不足 60 个对齐日、下跌日不足 20 个下跌日时，服务端会标记 `insufficient_sample: true`；**样本不足时不得宣称“低相关”**。另外，`marginal.candidate_base_downside_correlation` 按基准组合 `base_weights` 的下跌日单独计算，没有自己的 `insufficient_sample` 标志，须单独核对 `base_downside_samples ≥ 20`。
- **双相关门槛**：新候选与现有组合/成员的**全样本日收益相关性**和**下跌日相关性（防危机同跌）**均宜 `< 0.5`（重点看 `marginal.candidate_base_correlation` 与 `marginal.candidate_base_downside_correlation`）。
- **基准超额与 IR**：相对全池等权基准核对 `excess_total_return`、`excess_annualized_return`、`tracking_error` 与 `information_ratio`。
- **边际贡献方向口径**：`marginal` 中的 `delta_*` 均为 **加入后 − 加入前**，回撤为正数，因此 **`delta_daily_sharpe_ratio > 0`、`delta_max_drawdown < 0`（负值表示回撤缩小）** 才是正向改善。
- **必须跑真实策略池回放**：`CompareReplays` 的边际贡献是基于对齐日收益固定比例近似合成（不含真实策略池的再平衡成本、杠杆与漂移约束），决定入池前必须把候选写进 `strategy_pool` 跑一次完整策略池回放验证。

---

### Step 4：观察实例试跑、模拟盘验证与实盘前复核（True OOS）

回放全部过关只是入场券，**最真实的样本外检验是向前运行的实盘环境**。按以下三阶逐级放量，绝不跳步：

#### 4.1 第一阶：观察实例（不挂账户，只算目标）

先创建策略定义与**不传 `--logical-account-id`** 的观察实例（创建和启用均为外部写操作，须先向用户说明并确认）：

```bash
"$MOOX_CLI" strategy create --dsl-file ./research/strategy.yaml
"$MOOX_CLI" strategy instance create --space-id <空间> --strategy-id <策略ID> \
  --factor-task swap=<永续因子任务ID>
"$MOOX_CLI" strategy instance enable --space-id <空间> --instance-id <观察实例ID>        # 先预览
"$MOOX_CLI" strategy instance enable --space-id <空间> --instance-id <观察实例ID> --yes  # 确认后执行
```

连续观察至少数个完整调仓周期：

```bash
"$MOOX_CLI" strategy result list --space-id <空间> --instance-id <观察实例ID>
"$MOOX_CLI" strategy target list --space-id <空间> --instance-id <观察实例ID>
```

核对项：每期状态为 `ok`、无 `skipped` / `config_error` / 缺数告警、目标标的数与单标的权重符合预期、换手节奏与回放一致。

#### 4.2 第二阶：模拟盘试跑（验证执行约束与 True OOS）

按 [`trade.md`](trade.md) 准备模拟执行账户与策略驱动模拟组合。注意两处硬约束：① `trade logical create` 新建的策略组合**默认处于 `PAUSED` 暂停态**，必须先恢复自动执行否则永远不会下单；② 若策略 DSL 声明了 `factor_params`，启用时会独占绑定主帧因子任务，不能让观察实例与模拟实例同时启用共用同一个因子任务（需先停用观察实例或另建因子任务）：

```bash
# 1. 查看已有模拟组合，确认环境为 ACCOUNT_ENVIRONMENT_PAPER；若组合处于 PAUSED 态先恢复自动执行
"$MOOX_CLI" trade logical list --space-id <空间>
"$MOOX_CLI" trade logical resume --space-id <空间> --logical-account-id <模拟组合ID>        # 先预览
"$MOOX_CLI" trade logical resume --space-id <空间> --logical-account-id <模拟组合ID> --yes  # 确认后执行

# 2. 创建挂载模拟组合的策略实例并启用（启用后先进入试运行，仅记影子目标不下单）
"$MOOX_CLI" strategy instance create --space-id <空间> --strategy-id <策略ID> \
  --factor-task swap=<永续因子任务ID> --logical-account-id <模拟组合ID>
"$MOOX_CLI" strategy instance enable --space-id <空间> --instance-id <模拟实例ID>        # 先预览
"$MOOX_CLI" strategy instance enable --space-id <空间> --instance-id <模拟实例ID> --yes  # 确认后执行

# 3. 观察若干期影子目标，核对目标权重换算出的下单数量与最小下单额
"$MOOX_CLI" trade shadow list --space-id <空间> --instance-id <模拟实例ID>

# 4. 先预览确认，拿到 session_id 后确认转模拟盘正式下单
"$MOOX_CLI" strategy instance confirm --space-id <空间> --instance-id <模拟实例ID>
"$MOOX_CLI" strategy instance confirm --space-id <空间> --instance-id <模拟实例ID> --session-id <会话ID> --yes
```

在模拟盘完整跑过一段 True OOS 观察期后，核对净值与收益拆解（注意 `trade perf` 与 `trade pnl` 的时间参数为 `--start-time` / `--end-time`）：

```bash
"$MOOX_CLI" trade perf --space-id <空间> --logical-account-id <模拟组合ID> \
  --start-time 2026-11-01T00:00:00Z --end-time 2026-12-01T00:00:00Z
"$MOOX_CLI" trade pnl --space-id <空间> --logical-account-id <模拟组合ID> \
  --start-time 2026-11-01T00:00:00Z --end-time 2026-12-01T00:00:00Z
```

重点验证：实盘规则约束下的信号推进、最小下单额拦截、5% 调仓阈值、永续资金费、A 股 T+1 / 整手 / 涨跌停 / 除权等是否与回放显著背离。注意：按 [`trade.md`](trade.md) 第 8.1 节，`trade pnl` 中 `execution_costs` 里 `live: false`（模拟盘与测试网）的 `slippage_bps` **不能用来估算实盘滑点**，真实盘口冲击须在上线小额实盘后以 `live: true` 成交校准。

#### 4.3 第三阶：上线实盘前的强制审批门

- 在挂载实盘组合（`ACCOUNT_ENVIRONMENT_PRODUCTION`）或对实盘实例执行 `strategy instance confirm` 前，Agent **必须**按第 3 节填写完整《上线前强制评审表》并附全部关键数据证据，提交给用户审阅。
- **只有用户在对话中明确同意评审结论与上实盘动作后**，才可执行实盘写操作；实盘首次接入与测试网冒烟须严格遵守 [`trade.md`](trade.md) 第 3 节（`testnet-smoke.sh` 仅由用户本人运行）。

---

## 3. 上线前强制评审模板（BRAIN 四原则 + 邢不行硬逻辑与回撤预案）

每次候选因子/策略拟进入模拟盘重点观察或申请上实盘前，**逐项填写下表并给出一票否决结论**（不得留空，不得以“指标还行”敷衍）：

```markdown
# 策略/因子上线前强制评审表

- **策略 / 因子名称**：`<name>`（`--idea-id`: `<idea_id>`）
- **目标市场与周期**：`<crypto 1h / stockcn 1d / ...>`
- **计划初始资金与目标组合**：`<金额>` / `<组合名称或策略池>`
- **对应回放 ID（已 pin）**：`<replay_id>`；**对比基准回放 ID**：`<benchmark_replay_id>`

---

## 一、经济学硬逻辑（讲不清就不上）
- [ ] **赚谁的钱 / 对手盘是谁**：<写清风险溢价、行为偏差或微观结构来源>
- [ ] **做多与做空对象**：做多哪类标的、做空（或不持有）哪类标的？
- [ ] **三句话通俗解释**：不依赖专业黑话，能否用 3 句话向自己讲明白为何长期有效？
  1. ...
  2. ...
  3. ...
- [ ] **结构纯度核验**：`baseline_long_short.bankrupt` 与 `de_magnitude` 的 `raw` 变体 `portfolio.bankrupt` 均为 `false`；`de_magnitude`（去量级）与 `neutralization`（中性化）均已**实际完成判定**且无红线/结构性塌陷？（注：加密等无行业列的市场，行业中性化可填「不适用」，但仍须完成规模/流动性分桶中性化）

## 二、数据与频率匹配（防前视、防多重检验过拟合）
- [ ] **零幻觉核对**：全部算子与输入列均来自 `factor local functions` 与 `collector data-type list` / `metadata dataset columns`，并完成 `factor local inspect`（JSON 全字段）体检。
- [ ] **频率对齐**：表达式滚动窗口与字段真实更新周期（`inferred_frequency`）匹配，A 股已用 `adj_factor` 复权并在离线工具启用 `--observed-grid`。
- [ ] **防前视验证**：`factor local stress` 的 `delay_plus1` 与 `next_open` 均已**实际完成判定**（基线显著且 `open` 列有效）且无红线告警。
- [ ] **总试验次数与 DSR**：`--idea-id` 账本累计 `<N_ledger>` + 未入账的 `report` 与回放选参次数 `<N_extra>` = 总试验 `M = <N>`（**评审从严门槛：`M < 50`**，较工具代码 `> 50` 告警更严）；按总次数 `M` 折减后的 Deflated Sharpe Ratio = `<DSR>`（参考目标 `≥ 0.95`）；基线确认达显著性门槛后，参数 `±20%` 邻域无爆仓、无变号、无尖峰塌陷（未声明 `params` 的无参数因子此项填「不适用」）。
- [ ] **流动性验证**：`sub_universe`（Top 50% / Top 30%）已实际判定且未触发红线，收益非微盘幻觉。

## 三、成本安全垫与跨期稳定性（防纸面盈利与 Alpha 老化）
- [ ] **真实口径与零爆仓**：使用 `--fill-mode next_open`、真实双边费率/滑点、永续 `--funding-column`（适用时）与实盘 `--rebalance-threshold`；`bankrupt_at` 为空（**非空直接一票否决**），`liquidations` 与 `unfilled_bars` 处于合理范围。
- [ ] **成本安全垫**：`gross_margin_bps = <X> bps`，单边综合成本（费率 + 滑点）= `<C> bps`，满足 `gross_margin_bps >= 2 * C` 且 `net_margin_bps > 0`。
- [ ] **跨年稳定性与老化**：`yearly` / `worst_year` = `<年份: 收益/回撤>`；`recent_two_years` 无持续横盘老化（1h View 回放跨度 ≤ 417 天不适用时，填明「不适用」并附 `--input compute` 或归档离线分年 `report` 证据）；定稿后一次性 `strategy replay split` 的 IS/OOS 一致性（`daily_sharpe_consistency` 等）无断崖衰减。
- [ ] **分腿与风险敞口**：`leg_attribution` 多空两腿贡献健康；`ex_post_beta = <Beta>` 符合定位；`capacity_p10 = <金额>` 远大于计划资金规模；`limitations` 无致命缺口。

## 四、组合边际贡献（服务整体组合，而非单点虚荣）
- [ ] **样本充足性**：`strategy replay compare`（仅含策略池成员，不混入全池基准）对齐天数 = `<D>` 天，全样本（≥ 60 天）、矩阵下跌日（≥ 20 天）均未触发 `insufficient_sample`，且 `base_downside_samples ≥ 20`。
- [ ] **低相关性把关**：与现有实盘策略池全样本相关性 `candidate_base_correlation = <r_all>`（目标 `< 0.5`），**下跌日相关性** `candidate_base_downside_correlation = <r_down>`（目标 `< 0.5`）。
- [ ] **边际增量确认**：`CompareReplays` 边际预览显示改善（`delta_daily_sharpe_ratio > 0` 或 `delta_max_drawdown < 0`，负值表示回撤缩小），且已跑完整 `strategy_pool` 策略池回放复验通过。
- [ ] **True OOS 试跑**：观察实例与模拟盘已运行 `<周期数/天数>`，无异常跳过，执行规则约束（最小下单额、调仓阈值、资金费/T+1/除权）与回放一致（实盘滑点上线后按 `live: true` 成交复核）。

## 五、回撤预案（邢不行硬逻辑纪律 —— 纯人工决策，严禁写成自动越跌越加仓代码）
- [ ] **预期正常回撤场景**：哪些具体市场阶段会引发本策略合理回撤？（如极端单边轧空、流动性收缩、小盘/动量风格反转等）历史最大回撤 `<MDD_hist>`，实盘心理容忍上限 `<MDD_tol>`。
- [ ] **逻辑永久失效信号**：出现哪些可量化事实即判定硬逻辑已失效、必须停机下线？（如连续 `<N>` 个月多空分腿同步失灵、实盘滑点持续击穿毛 Margin、市场规则/对手盘结构不可逆变化）
- [ ] **回撤 10% / 15% 备用现金与硬止损纪律（人工执行）**：
  - 回撤达到 **10%** 时：人工复核 `leg_attribution`、换手成本与市场环境，确认逻辑未失效后，按预案决定是否动用预留备用现金 `<比例>` 人工分批补仓，或维持观察。
  - 回撤达到 **15%** 时：二次深度复核全部失效信号；确认仍属正常风格周期才按计划动用第二档备用现金 `<比例>`，若出现任一失效信号立即减仓暂停。
  - 回撤达到硬止损线 **`<如 20%>`** 时：无条件人工停机、评估清仓并归档复盘，绝不情绪化死扛或临时放宽底线。

---

## 最终评审结论
- **建议动作**：`[ ] 驳回重写` / `[ ] 退回模拟盘继续观察` / `[ ] 通过，申请小资金上实盘（待用户明确确认）`
- **关键风险备注**：<一句话点明当前最大不确定性>
```

---

## 4. 常见研发误区与反模式自检

| 误区 / 反模式 | 风险与后果 | 正确做法 |
| --- | --- | --- |
| 没查白名单直接凭印象写 BRAIN 原生函数（如 `ts_std_dev`、`group_neutralize`、`implied_volatility_call_30`） | 编译报错或虚构平台不存在的数据源 | 动手前先跑 `factor local functions --json`、`collector data-type list`，查 [`factor-dsl.md`](factor-dsl.md) 第 11 节对照表 |
| 把信号评估和压测当成同一条命令，或跳过 `factor local inspect` 直接跑回测 | 忽略字段稀疏/季频更新/除权缺口，写出无意义的短窗差分因子 | 严格按 `factor local inspect`（优先 JSON）→ `factor local check` → `factor local report` → `factor local stress` 顺序执行 |
| 看到 `factor local stress` 输出 0 条告警就直接放行 | 基线统计显著性不足（`\|IC\| < 0.01`、`\|Sharpe\| < 0.5` 或 `\|t\| < 1.5`）时衰减判定被跳过（且 `param_scan` 不写 `message`、变号计数停在 0）；基线自身爆仓时维度 1/3/4 也不发爆仓红线 | 先核对基线 `bankrupt == false` 与基线 `sharpe` / `rank_ic_mean` / `rank_ic_t_stat` 跨过门槛，再逐维查 `message` 与 `skipped_reason`；除无行业列的行业中性化与无参数因子的 `param_scan` 标不适用外，其余跳过均视为未检验 |
| A 股离线评估漏传 `--observed-grid` 或 `--adj-col adj_factor`，或在原始采集归档上硬传 `--cap-col total_mv` | 节假日错误填充、除权产生约 −50% 假亏损，或因源归档不含因子列 `total_mv` 直接报错 | A 股离线固定带 `--observed-grid --adj-col adj_factor`；读原始归档省略 `--cap-col`（用 `amount` 代理），仅含市值列的结果归档/CSV 才传 `--cap-col` |
| 离线 `--from` 未预留 `lookback`，或未先建 `--output` 父目录 | 前 `lookback - 1` 根全为 NaN，或 `stress` 记完账本后因目录不存在写报告失败 | `--from` 提前至少 `lookback` 根；开工先 `mkdir -p` 建好全部数据与报告目录 |
| 只把 `report` 筛出的 1 个赢家跑 `stress`、切换工作目录、换 `--idea-id` 或滥用 `--no-trial-log` | 账本严重低估真实试验次数 `M`，DSR 虚高掩盖过拟合 | 固定目录与 `--idea-id`，整库跑 `stress` 并在终验把未入账的 `report`/回放试参次数通过 `--trials` 合并折减 |
| 策略回放超 View 10,000 根上限、边看全样本边调参、或把 `liquidations` 当爆仓 / 漏看 `bankrupt_at` | 报起点过早、OOS 污染失真、或把缺价清算误认爆仓 / 漏看真爆仓 | 1h View 回放控制在 417 天内（长历史用 `--input compute` 或离线归档）；调优期只回放到切分点；以 `bankrupt_at` 判爆仓 |
| 把全池等权基准混进策略池内部 `CompareReplays`、把 `delta_max_drawdown` 符号读反，或拿模拟盘 `live: false` 滑点当实盘滑点 | 扭曲策略池等权下跌日集合、误判回撤增减、低估真实盘口冲击 | 池内相关性与基准超额分两次对比；`delta_max_drawdown < 0` 为回撤缩小；模拟盘只验规则与方向，实盘滑点按 `live: true` 成交校准 |
| 在策略 DSL 或交易代码里尝试写“回撤 10%/15% 自动加仓”的自动化逻辑 | 遇到逻辑永久失效时马丁式放大亏损直至爆仓 | 回撤加仓与止损永远是**人工复核硬逻辑后的仓位纪律**，只写进上线前评审表，绝不自动化下单 |
