# 因子表达式（DSL）与 Python 因子转换

MooX 的因子用一份 YAML 表达式定义（spec）描述，由 Go 写的表达式引擎计算；旧的 Python 因子（`compute(df, params, context)`）已经退役。
用户拿着原来的 Python 因子来时，按本文把它转写成标准写法、逐值核对、确认后写入系统。

全文的 `SKILL_ROOT` 指当前加载的 `SKILL.md` 所在目录的真实绝对路径（例如产物包里的 `skills/moox`），每个脚本命令块执行前先替换。纯产物包用户优先直接使用内置的 `./bin/moox-cli factor local functions|check|eval|inspect|report|stress`（纯 Go 编译进 `moox-cli`，**零 Go 工具链依赖、无需源码仓库、不连网**）与线上 `./bin/moox-cli factor validate|preview`。

## 1. 工具

| 工具 | 作用 | 依赖 |
| --- | --- | --- |
| `./bin/moox-cli factor local functions [--json \| --markdown]` | **离线**列出全部内置函数、参数范围、回看规则（与引擎同源；线上含已启用 UDF 用 `./bin/moox-cli factor functions`） | 无（内置于 `moox-cli`） |
| `./bin/moox-cli factor local check --library lib.yaml [--factor-id ID]` | **离线**编译定义，输出类型、输入列、输出列、回看与规范文本，截面因子另给 `cross_section_points`；线上校验用 `./bin/moox-cli factor validate` | 无（内置于 `moox-cli`） |
| `./bin/moox-cli factor local eval --library lib.yaml --factor-id ID --input bars_or_dir --freq 1h [--from T] [--to T] [--param ID.参数=值] [--observed-grid] [--fill-gaps \| --no-fill-gaps] --output dsl.csv` | **离线**试算，支持单 CSV/`.csv.gz` 与归档目录、`1m`～`1d` 规范周期及日内偏移周期（如 `--freq 1h@15m`、`--freq 4h@2h`）；默认 `--fill-gaps` 按生产规则补齐单标的内部缺期供窗口计算并支持 `is_filled`（仅输出真实行，与生产实时/回放一致；`--no-fill-gaps` 切回旧空洞屏蔽，用于对照旧 Python 因子）；`--observed-grid` 适用于含休市跳空的 A/港/美股；线上试算用 `./bin/moox-cli factor preview` | 无（内置于 `moox-cli`） |
| `./bin/moox-cli factor local inspect --input bars_or_dir [--columns col1,col2] [--from T] [--to T] [--format markdown\|json\|csv]` | **离线** 6 Tips 数据体检：全池截面覆盖率与行内非空率、`N=1,5,22,66,252` 真实更新频率探测（保留原始时间轴、识别稀疏事件列）、零值/正负号占比与 `p1..p99` 分位数分布 | 无（内置于 `moox-cli`） |
| `./bin/moox-cli factor local report --library lib.yaml [--factor-id ID] --input bars_or_dir --freq 1d --observed-grid [--horizons 1,5,20] [--adj-col adj_factor] [--group-col sw_l1] [--workers 4] [--format markdown\|json\|csv]` | **离线**单/批量因子信号研究报告（加密 7×24 去掉 `--observed-grid`）：IC / RankIC（均值、ICIR、胜率与 Newey-West HAC 滞后 H−1 的 t-stat，H 较大时有限样本 `|t|≈2` 仍略偏松）、无前视偏差的非重叠分层单调性与 1x 多空组合（夏普、回撤、换手、毛 Margin）、信号自相关与增量前瞻衰减、分组中性化与首前瞻期分行业 IC；`--from` 按原始行过滤，需自行预留回看期（`--observed-grid` 日内年化按 A 股 4h/日估算） | 无（内置于 `moox-cli`） |
| `./bin/moox-cli factor local stress --library lib.yaml [--factor-id ID] --input bars_or_dir --freq 1d --observed-grid [--horizon 1] [--idea-id IDEA] [--adj-col adj_factor] [--group-col sw_l1] [--format markdown\|json]` | **离线**六维鲁棒性压力测试与多重检验防护：去量级（`cs_rank` / `sign`）、Delay +1 与 `next_open→next_open` 前视/微结构检测、`±20%` 参数邻域扫描、Sub-universe 流动性 Top 50%/30% 收缩、无中性化/行业/市值分桶中性化切换、本地 JSONL 试验账本（`./.moox-research-trials.jsonl`，按 `--idea-id` 累计超 50 次标红，`--no-trial-log` 只读试跑）与 Deflated Sharpe Ratio（DSR） | 无（内置于 `moox-cli`） |
| `"$SKILL_ROOT/scripts/factor-expr.sh" functions\|check\|eval\|inspect\|report\|stress …` | 兼容包装脚本：自动优先调用 `$MOOX_CLI` 或 `./bin/moox-cli factor local`，仅在缺少支持 `factor local` 的 `moox-cli` 且身处源码仓库时回退 `go build` | 优先 `moox-cli` |
| `python3 "$SKILL_ROOT/scripts/factor_py_check.py" synthetic` | 生成合成 OHLCV K 线 | Python 标准库 |
| `python3 "$SKILL_ROOT/scripts/factor_py_check.py" rows-to-csv` | 把 `moox-cli data kline get`、`moox-cli data rows export` 的 JSON 转成 CSV（自动兼容字符串/布尔列并跳过 `__params`） | Python 标准库 |
| `python3 "$SKILL_ROOT/scripts/factor_py_check.py" run-python` | 按旧契约运行原 Python 因子，context 与旧 worker 相同（见第 6 节第 10 条） | pandas、numpy（用户原环境） |
| `python3 "$SKILL_ROOT/scripts/factor_py_check.py" compare` | 逐值比较原结果与 DSL 结果（支持 `--strict-start` 与宽松算子 `--no-warmup-null` 严格拦截） | Python 标准库 |

CSV 统一格式：`data_time`（RFC3339 UTC）、`subject_id`、`series_tag`、各数值列，空值写空串。

**离线边界与虚拟列 `is_filled`：** `factor local eval` / `report` / `stress` 不连接引擎本地存储，不支持 `udf.`；默认开启 `--fill-gaps`，按生产同步器同源的字段 `fill` 规则（读取归档目录 `dataset.json` 或默认 `prev_close` / `zero` / `prev`）填充单标的内部缺期并提供虚拟列 **`is_filled`**（填充行为 `1`，真实行为 `0`），股票市场可配合 `--observed-grid` 跳过休市日；传 `--no-fill-gaps` 可切回旧的回看窗口空洞屏蔽模式。线上真数据验证仍可用 `./bin/moox-cli factor preview`。

## 2. 新旧对照

| 方面 | 旧 Python 因子 | 表达式（DSL） |
| --- | --- | --- |
| 定义形式 | 一个 `.py` 文件，`compute(df, params, context)` 返回 DataFrame | 因子库 YAML 里的一项 `{factor_id, name, spec, allow_partial_universe}` |
| 元数据 | 目录里手填 `factor_type`、`input_columns`、`outputs`、`params`、`lookback_periods` | 只写 spec；类型、输入列、输出列、回看全部由编译推导 |
| 参数 | `params` 字典，常见 `window` / `windows` / `output_names` | `params:` 声明可调参数（类型、范围、默认值）；输出列名固定，不再有列表参数与 `{参数名}` 列名模板；策略可在运行中每期调整取值 |
| 中间量 | 局部变量 | `let:`，有序，后面的可以引用前面的 |
| 输出 | DataFrame 的列 | 单输出写 `output: <表达式>`（列名就是成员键）；共用参数的多输出写 `outputs:` 输出名 → 表达式（至少两个），最多 64 个 |
| 分组 | 时序因子要自己 `groupby("series_tag")`；截面因子自己 `groupby(data_time)` | 自动：时序算子按 (subject_id, series_tag) 序列滚动，截面算子按 (data_time, series_tag) 分组 |
| 窗口 | `rolling(n, min_periods=…)`，常见 `min_periods=1` | 严格窗口：窗口内有一个 NaN 结果就是 NaN，没有 `min_periods` |
| 时间轴 | 只有存在的行，`rolling` 按行数滚动 | 生产本地存储按字段 `fill` 规则补成连续网格；离线 `eval`/`report` 默认 `--fill-gaps` 与生产一致（传 `--no-fill-gaps` 可切回旧空洞屏蔽） |
| 空值 | NaN / ±Inf 写成 null | 同样：NaN、±Inf 一律记为 NaN，写入时为 null |
| 截面全集 | `allow_partial_universe` | 不变：false 时本期全集不完整就整因子跳过，true 时剔除不可用标的照常计算（只对截面因子有效） |

## 3. 表达式规格

```yaml
params:                            # 可选：可调参数的声明；type 为 int 或 float，min/max/default 必填
  window: {type: int, min: 2, max: 120, default: 20}
let:                               # 可选：有序中间量，只能引用前面的 let、params 和输入列
  ma: ts_mean(close, window)
output: close / ma - 1              # 单输出写 output；多输出写 outputs: {输出名: 表达式, …}（输出名固定，不随参数变化）
cross_section_history: current     # 可选，只对截面因子有效：current（默认）或 observed，见“截面函数”一节的“历史截面的全集”
```

- 输入列就是表达式里出现的源数据列名（`open`、`high`、`low`、`close`、`volume`、`quote_volume` 等，以源数据集实际的列为准；另可使用生产虚拟列 `is_filled`），不用声明。
- 名字（因子 ID、输出名、参数名）一律小写：`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`，名字内部用单下划线，不能连续下划线（双下划线留给成员键与列名的分段）；
  因子 ID 最长 24 个字符，输出名与参数名最长 16 个字符。`let` 的名字是小写字母开头、只含小写字母、数字和下划线，最长 32 个字符。**`params`、`let` 的名字不能与源数据列（如 `open`/`close`/`volume`）、虚拟列 `is_filled`、函数名、系统列（`subject_id`、`freq`、`data_time`、`series_tag`、`__params`）或 `true`/`false`/`nil`/`nan` 重名**。
- 因子任务展示名（`name`，直接用作结果数据集名）：**必须 1～10 个字、包含至少一个汉字，且在同一空间内唯一**。
- 输出：单输出因子写 `output: <表达式>`，没有输出名，列名就是成员键；多输出因子写 `outputs`（至少两个），输出名不能等于因子 ID、不能是 `var`、不能匹配参数值语法（如 `n5`），也不带因子前缀（写 `mid`，不写 `boll_mid`）。
  只有确实共用同一组参数的输出才放在一个因子里；不共用参数的拆成独立因子，引擎同一期合并公共子表达式，不会多算。
- 语法：数字、`true`/`false`、空值常量 `nan`、标识符、`+ - * / % **`、比较 `== != < <= > >=`、`and`/`or`/`not`、`c ? a : b` 和函数调用；
  字符串只能写在 `cs_ref` 的标的参数位置（`cs_ref(close, "BTC-USDT")`）；其余一律拒绝。
- 窗口、位移等结构位置只接受整数字面量或**整数参数**（范围必须落在算子允许范围内），回看按参数范围上限推导，所以策略调参时窗口永远够用；其余数值位置可以放字面量或任意参数。
- 参数声明进因子指纹（`definition_hash`），取值不进：改范围、默认值会改变指纹，策略调整取值不会。同一定义可以用不同的固定参数多次加入同一个因子任务（成员键不同），也可以作为可变成员由策略逐期调参，见下一节。
- NaN 语义：任一输入为 NaN 结果即为 NaN（`where`、`fill_nan`、`is_nan` 除外）；除以 0 为 NaN；比较运算遇到 NaN 结果也是 NaN。
  `nan` 用来主动写出空值，例如 `where(c, x, nan)`；它不能写在窗口、位移、分位数等编译期位置。常量运算算出 NaN 时报错（防止 `0/0` 之类的笔误），
  只有运算里写了 `nan` 时才允许。取整用 `floor`、`ceil`、`round`（`round` 在 0.5 处远离零：2.5 → 3，−2.5 → −3）。
- 回看由编译推导：`ts_*` 为 L(x)+n−1，`delay`/`delta`/`pct_change` 为 L(x)+k，嵌套相加（`ts_rank(ts_mean(x, 20), 20)` 是 39）；
  `ema`/`sma` 截断到起点权重低于 1e−9 的 K 根（`ema(x, 20)` 为 208）；`ema(x, n, k)` 显式指定预热总根数 K=k（含起点那一根，窗口里最老的一根作为递推初值）：`ema(close, 20, 50000)` 是 EMA20 用 5 万根预热，k 不写或为 0 按通常方式；`ema(close, 50000, 50000)` 的起点权重约 13.5%（(1 − 2/50001)^49999），是近似值。
- 用到任何截面函数（`cs_*`、`gs_*`、`gx_*`）的因子是截面因子，否则是时序因子。
- 限制：spec 64 KiB，单条表达式 4096 字符、512 个节点，一个因子内联 `let` 之后全部输出合计不超过 4096 个节点，最多 16 个参数、64 个输出，窗口 1～100000，回看不超过 100000；实际可用的回看还受数据源回看数量、保留期与引擎 `window.lookback` 的限制。

### 成员键与列名

因子加入因子任务后成为「成员」，结果数据集里的列名由「因子 ID + 参数 + 是否可变 + 输出」按规则推导，不存别名。写策略规则、筛选条件或 SQL 时，列名就是这里推导出的名字：

```text
成员键 = 因子ID [ "__" 参数段 ]      参数段 = "var" | 值 { "_" 值 }      值 = n?[0-9]+(p[0-9]+)?
列名   = 成员键 [ "__" 输出名 ]       单输出因子没有输出段
```

- **参数值的写法**：十进制，小数点写 `p`、负号写 `n`（`0.5` → `0p5`，`-1` → `n1`），只写值、不写参数名，顺序是定义里 `params` 的声明顺序。
- **参数全为默认值时省略参数段**，成员键就是因子 ID（`rsi`、`boll`）；**可变成员（由策略逐期提交参数）固定以 `__var` 结尾**（`ma_fast__var`），一个因子在一个任务里最多一个可变成员，需要多个可变值就注册多个因子（`ma_fast`、`ma_slow`）。
- **单输出与多输出**：单输出因子的列名就是成员键；多输出因子的列名是成员键加 `__输出名`。

| 成员 | 成员键 | 列名 |
| --- | --- | --- |
| `ema`，span=20、warmup=50000（固定） | `ema__20_50000` | `ema__20_50000` |
| `rsi`，参数全为默认值 | `rsi` | `rsi` |
| `boll`，参数全为默认值（输出 mid/up/low/pctb） | `boll` | `boll__mid`、`boll__up`、`boll__low`、`boll__pctb` |
| `boll`，window=30 | `boll__30` | `boll__30__mid` 等 |
| `ma_fast`（可变） | `ma_fast__var` | `ma_fast__var` |

策略规则里直接用列名；要读可变成员这一行**实际用的**参数，用 `params("成员键", "参数名")`。其底层来自因子结果数据集的系统列 **`__params`**（类型 `json`，只记录该行各可变成员实际生效的参数，固定成员不入列，任务无可变成员时为空；补算可变成员时按原行 `__params` 分段重算并合并写回）：

```yaml
rules:
  - id: trend
    type: rank
    filter: "close > ema__20_50000 && rsi < 70 && close > boll__mid"
    score: 'rank(ma_fast__var / close) - 0.01 * params("ma_fast__var", "window")'
    select: {top: 10}
    weight: {total: 1}
```

完整规则（含长度上限、`__params` 的结构与可变成员的提交流程）见 `docs/模块/因子.md` 的「成员键与列名」「动态调参」两节与 `docs/模块/策略.md`；加成员时控制台和 `moox-cli factor task apply` 都会直接打印成员键与列名。

### 函数清单

以 `factor-expr.sh functions` 的输出为准；下表由 `"$SKILL_ROOT/scripts/factor-expr.sh" functions --markdown` 生成（2026-12-31），
函数有增减时重新生成整张表，不要手改。

| 类别 | 函数 | 参数 | 回看 | 说明 |
| --- | --- | --- | --- | --- |
| 逐元素 | `abs` | x | 各参数回看的最大值 | 绝对值 |
| 逐元素 | `ceil` | x | 各参数回看的最大值 | 向上取整 |
| 逐元素 | `clip` | x、lo、hi | 各参数回看的最大值 | 截断到 [lo, hi]；lo > hi 时为 NaN |
| 逐元素 | `exp` | x | 各参数回看的最大值 | 自然指数 |
| 逐元素 | `fill_nan` | x、v | 各参数回看的最大值 | x 为 NaN 时取 v |
| 逐元素 | `floor` | x | 各参数回看的最大值 | 向下取整 |
| 逐元素 | `is_nan` | x | 各参数回看的最大值 | x 是否为 NaN（结果不会是 NaN） |
| 逐元素 | `log` | x | 各参数回看的最大值 | 自然对数；x ≤ 0 时为 NaN |
| 逐元素 | `max` | a、b | 各参数回看的最大值 | 二元取大；任一为 NaN 时为 NaN |
| 逐元素 | `min` | a、b | 各参数回看的最大值 | 二元取小；任一为 NaN 时为 NaN |
| 逐元素 | `power` | x、y | 各参数回看的最大值 | x 的 y 次方；底数为负且指数不是整数时为 NaN |
| 逐元素 | `round` | x | 各参数回看的最大值 | 四舍五入到整数，0.5 远离零取整（2.5 → 3，−2.5 → −3） |
| 逐元素 | `sign` | x | 各参数回看的最大值 | 符号：正数为 1，负数为 −1，0 为 0 |
| 逐元素 | `signed_power` | x、e | 各参数回看的最大值 | sign(x) · \|x\|^e |
| 逐元素 | `sqrt` | x | 各参数回看的最大值 | 平方根；x < 0 时为 NaN |
| 逐元素 | `where` | c（布尔）、a、b | 各参数回看的最大值 | 条件选择：c 为真取 a，为假取 b；c 为 NaN 时为 NaN。等价于 c ? a : b |
| 时序 | `chip_cost` | open（序列）、high（序列）、low（序列）、close（序列）、turnover（序列）、n（常量 20～500）、q（常量 0.01～0.99） | 各参数回看的最大值+n−1 | 筹码分布的分位成本价：从低价往上累计到全部筹码的 q 时的价格，q=0.5 是平均成本。参数与口径同 chip_profit，结果与输入价格同一复权口径 |
| 时序 | `chip_profit` | open（序列）、high（序列）、low（序列）、close（序列）、turnover（序列）、n（常量 20～500） | 各参数回看的最大值+n−1 | 筹码分布的获利比例（0～1）：最近 n 根推算出的持仓里，成本不高于当根收盘价的占比。turnover 是换手率（百分比）；价格用复权价；窗口内价格没有波动、全程没有换手、价格不是正数或最高价低于最低价时为 NaN |
| 时序 | `delay` | x（序列）、k（常量 1～100000） | L(x)+k | k 期前的值 |
| 时序 | `delta` | x（序列）、k（常量 1～100000） | L(x)+k | x − delay(x, k) |
| 时序 | `ema` | x（序列）、n（常量 1～100000）、k（常量 0～100000，可选，默认 0） | L(x)+K−1，K 为 k；k 不写或为 0 时为让起点权重衰减到 1e−9 以下的根数 | 指数移动平均，α = 2/(n+1)，截断到最近 K 根（ewm(span=n, adjust=False)），窗口里最老的一根收盘价作为递推的初始值；可选的 k 显式指定预热总根数 K（含起点）：ema(close, 20, 50000) 是 EMA20 用 5 万根预热；k 不写或为 0 时由 n 推出；n 远大于 k 时起点权重不可忽略，值是近似的 |
| 时序 | `ema_relaxed` | x（序列）、n（常量 1～100000）、k（常量 0～100000，可选，默认 0） | 同 ema：L(x)+K−1 | 同 ema(x, n, k)；窗口开头是 NaN（序列还没开始）时，从第一个有效值开始递推，相当于 pandas ewm(span=n, adjust=False) 从序列首根算起；有效值之后再出现 NaN 时为 NaN。宽松窗口算子只用于与外部因子逐值对齐，新写因子优先用 ema |
| 时序 | `pct_change` | x（序列）、k（常量 1～100000，可选，默认 1） | L(x)+k | x / delay(x, k) − 1；分母为 0 时为 NaN |
| 时序 | `sma` | x（序列）、n（常量 2～100000）、m（常量 1～100000） | L(x)+K−1，K 为让起点权重衰减到 1e−9 以下的根数 | 国君 SMA：y = (m·x + (n−m)·y₋₁) / n，截断到最近 K 根 |
| 时序 | `ts_argmax` | x（序列）、n（常量 1～100000） | L(x)+n−1 | 窗口内最大值距今的根数（0 为当期，并列取最早的一根） |
| 时序 | `ts_argmax_relaxed` | x（序列）、n（常量 1～100000）、m（常量 1～100000） | L(x)+n−1 | 窗口内最大值距今的根数（0 为当期，并列取最早的一根）；序列开头的宽松窗口规则同 ts_mean_relaxed |
| 时序 | `ts_argmin` | x（序列）、n（常量 1～100000） | L(x)+n−1 | 窗口内最小值距今的根数（0 为当期，并列取最早的一根） |
| 时序 | `ts_argmin_relaxed` | x（序列）、n（常量 1～100000）、m（常量 1～100000） | L(x)+n−1 | 窗口内最小值距今的根数（0 为当期，并列取最早的一根）；序列开头的宽松窗口规则同 ts_mean_relaxed |
| 时序 | `ts_bars_since` | c（布尔序列）、n（常量 1～100000） | L(x)+n−1 | 最近 n 根里 c 最后一次为真距今的根数，当根为真记 0；c 为 NaN 不算为真；没有为 NaN |
| 时序 | `ts_corr` | x（序列）、y（序列）、n（常量 2～100000） | L(x)+n−1 | 窗口内相关系数；任一方标准差为 0 时为 NaN |
| 时序 | `ts_corr_relaxed` | x（序列）、y（序列）、n（常量 2～100000）、m（常量 2～100000） | L(x)+n−1 | 窗口内相关系数；任一条序列在窗口里有效值之后又出现 NaN（中途缺失）时为 NaN，否则从两条序列都开始的位置起取共同的有效尾段，有效对数 ≥ m 才出值，m ≥ 2 |
| 时序 | `ts_count` | c（布尔序列）、n（常量 1～100000） | L(x)+n−1 | 窗口内条件为真的个数 |
| 时序 | `ts_count_relaxed` | c（布尔序列）、n（常量 1～100000）、m（常量 1～100000） | L(x)+n−1 | 窗口内条件为真的个数；序列开头的宽松窗口规则同 ts_mean_relaxed |
| 时序 | `ts_cov` | x（序列）、y（序列）、n（常量 2～100000） | L(x)+n−1 | 窗口内样本协方差（ddof=1） |
| 时序 | `ts_cov_relaxed` | x（序列）、y（序列）、n（常量 2～100000）、m（常量 2～100000） | L(x)+n−1 | 窗口内样本协方差（ddof=1）；共同有效尾段的规则同 ts_corr_relaxed，m ≥ 2 |
| 时序 | `ts_decay_linear` | x（序列）、n（常量 1～100000） | L(x)+n−1 | 线性衰减加权平均：最新一根权重为 n，最老一根为 1 |
| 时序 | `ts_kurt` | x（序列）、n（常量 4～100000） | L(x)+n−1 | 窗口内无偏超额峰度 |
| 时序 | `ts_kurt_relaxed` | x（序列）、n（常量 4～100000）、m（常量 4～100000） | L(x)+n−1 | 窗口内无偏超额峰度；序列开头的宽松窗口规则同 ts_mean_relaxed，m ≥ 4 |
| 时序 | `ts_last_valid` | x（序列）、n（常量 1～100000） | L(x)+n−1 | 最近 n 根（含当根）里最后一个非 NaN 的 x；没有为 NaN。只有最近一次有效值落在窗口内时，才等于无限期前向填充 |
| 时序 | `ts_max` | x（序列）、n（常量 1～100000） | L(x)+n−1 | 窗口内最大值 |
| 时序 | `ts_max_relaxed` | x（序列）、n（常量 1～100000）、m（常量 1～100000） | L(x)+n−1 | 窗口内最大值；序列开头的宽松窗口规则同 ts_mean_relaxed |
| 时序 | `ts_mean` | x（序列）、n（常量 1～100000） | L(x)+n−1 | 窗口内均值 |
| 时序 | `ts_mean_relaxed` | x（序列）、n（常量 1～100000）、m（常量 1～100000） | L(x)+n−1 | 窗口内均值；窗口开头是 NaN（序列还没开始）时，在不少于 m 个有效值上计算，相当于 pandas rolling(n, min_periods=m)；有效值之后再出现 NaN 时为 NaN。宽松窗口算子只用于与外部因子逐值对齐，开头的值噪声大，新写因子优先用 ts_mean |
| 时序 | `ts_median` | x（序列）、n（常量 1～100000） | L(x)+n−1 | 窗口内中位数 |
| 时序 | `ts_median_relaxed` | x（序列）、n（常量 1～100000）、m（常量 1～100000） | L(x)+n−1 | 窗口内中位数；序列开头的宽松窗口规则同 ts_mean_relaxed |
| 时序 | `ts_min` | x（序列）、n（常量 1～100000） | L(x)+n−1 | 窗口内最小值 |
| 时序 | `ts_min_relaxed` | x（序列）、n（常量 1～100000）、m（常量 1～100000） | L(x)+n−1 | 窗口内最小值；序列开头的宽松窗口规则同 ts_mean_relaxed |
| 时序 | `ts_product` | x（序列）、n（常量 1～100000） | L(x)+n−1 | 窗口内连乘 |
| 时序 | `ts_product_relaxed` | x（序列）、n（常量 1～100000）、m（常量 1～100000） | L(x)+n−1 | 窗口内连乘；序列开头的宽松窗口规则同 ts_mean_relaxed |
| 时序 | `ts_quantile` | x（序列）、n（常量 1～100000）、q（常量 0～1） | L(x)+n−1 | 窗口内 q 分位数，线性插值 |
| 时序 | `ts_quantile_relaxed` | x（序列）、n（常量 1～100000）、q（常量 0～1）、m（常量 1～100000） | L(x)+n−1 | 窗口内 q 分位数，线性插值；序列开头的宽松窗口规则同 ts_mean_relaxed |
| 时序 | `ts_rank` | x（序列）、n（常量 1～100000） | L(x)+n−1 | 当期值在窗口内的百分位，并列取平均名次（pandas rank(pct=True)） |
| 时序 | `ts_rank_relaxed` | x（序列）、n（常量 1～100000）、m（常量 1～100000） | L(x)+n−1 | 当期值在窗口内的百分位，分母是窗口内的有效个数（pandas rolling(n, min_periods=m).rank(pct=True)）；序列开头的宽松窗口规则同 ts_mean_relaxed |
| 时序 | `ts_reg_beta` | y（序列）、x（序列）、n（常量 2～100000） | 各参数回看的最大值+n−1 | 窗口内 y 对 x 带截距最小二乘回归的斜率 Cov(y,x)/Var(x)；Var(x) 为 0 或窗口含 NaN 时为 NaN |
| 时序 | `ts_reg_resid` | y（序列）、x（序列）、n（常量 2～100000） | 各参数回看的最大值+n−1 | 窗口内 y 对 x 带截距最小二乘回归在当期的残差 y_t − (α + β·x_t)；Var(x) 为 0 或窗口含 NaN 时为 NaN |
| 时序 | `ts_resi` | y（序列）、n（常量 2～100000） | L(x)+n−1 | 对时间序号 1..n 做最小二乘后当期的残差 |
| 时序 | `ts_rsquare` | y（序列）、n（常量 2～100000） | L(x)+n−1 | 对时间序号 1..n 做最小二乘的 R² |
| 时序 | `ts_skew` | x（序列）、n（常量 3～100000） | L(x)+n−1 | 窗口内无偏偏度 |
| 时序 | `ts_skew_relaxed` | x（序列）、n（常量 3～100000）、m（常量 3～100000） | L(x)+n−1 | 窗口内无偏偏度；序列开头的宽松窗口规则同 ts_mean_relaxed，m ≥ 3 |
| 时序 | `ts_slope` | y（序列）、n（常量 2～100000） | L(x)+n−1 | 对时间序号 1..n 做最小二乘的斜率 |
| 时序 | `ts_std` | x（序列）、n（常量 2～100000） | L(x)+n−1 | 窗口内样本标准差（ddof=1） |
| 时序 | `ts_std_relaxed` | x（序列）、n（常量 2～100000）、m（常量 2～100000） | L(x)+n−1 | 窗口内样本标准差（ddof=1）；序列开头的宽松窗口规则同 ts_mean_relaxed，m ≥ 2 |
| 时序 | `ts_sum` | x（序列）、n（常量 1～100000） | L(x)+n−1 | 窗口内求和 |
| 时序 | `ts_sum_relaxed` | x（序列）、n（常量 1～100000）、m（常量 1～100000） | L(x)+n−1 | 窗口内求和；序列开头的宽松窗口规则同 ts_mean_relaxed |
| 时序 | `ts_value_when` | c（布尔序列）、x（序列）、n（常量 1～100000） | L(x)+n−1 | 最近 n 根里 c 最后一次为真那一根的 x；没有为 NaN |
| 时序 | `ts_var` | x（序列）、n（常量 2～100000） | L(x)+n−1 | 窗口内样本方差（ddof=1） |
| 时序 | `ts_var_relaxed` | x（序列）、n（常量 2～100000）、m（常量 2～100000） | L(x)+n−1 | 窗口内样本方差（ddof=1）；序列开头的宽松窗口规则同 ts_mean_relaxed，m ≥ 2 |
| 时序 | `ts_zscore` | x（序列）、n（常量 2～100000） | L(x)+n−1 | (x − ts_mean) / ts_std；标准差为 0 时为 NaN |
| 时序 | `ts_zscore_relaxed` | x（序列）、n（常量 2～100000）、m（常量 2～100000） | L(x)+n−1 | (x − ts_mean) / ts_std；序列开头的宽松窗口规则同 ts_mean_relaxed，m ≥ 2 |
| 截面（聚合广播） | `cs_corr` | x（序列）、y（序列） | 各参数回看的最大值 | x、y 都有效的行上的截面皮尔逊相关系数，广播到截面每一行；有效对数少于 3 或任一方方差为 0 时为 NaN。秩相关写成 cs_corr(cs_rank(x), cs_rank(y)) |
| 截面（聚合广播） | `cs_count` | c（布尔序列） | L(x) | 截面里条件为真的个数，c 为 NaN 的行不计；广播到截面每一行；c 全为 NaN 时为 NaN |
| 截面 | `cs_demean` | x（序列） | L(x) | 截面去均值 x − mean |
| 截面（聚合广播） | `cs_max` | x（序列） | L(x) | 截面最大值，广播到截面每一行；没有有效样本时为 NaN |
| 截面（聚合广播） | `cs_mean` | x（序列） | L(x) | 截面均值，广播到截面每一行（含输入为 NaN 的行）；没有有效样本时为 NaN |
| 截面（聚合广播） | `cs_median` | x（序列） | L(x) | 截面中位数，广播到截面每一行；没有有效样本时为 NaN |
| 截面（聚合广播） | `cs_min` | x（序列） | L(x) | 截面最小值，广播到截面每一行；没有有效样本时为 NaN |
| 截面（聚合广播） | `cs_quantile` | x（序列）、q（常量 0～1） | L(x) | 截面 q 分位数，线性插值（与 ts_quantile 同口径），广播到截面每一行；q 只能写 0～1 的字面量，不能用参数 |
| 截面 | `cs_rank` | x（序列） | L(x) | 截面百分位（名次 / 有效样本数，并列取平均名次）；按 (data_time, series_tag) 分组，排除 NaN |
| 截面（聚合广播） | `cs_ref` | x（序列）、subject（标的字符串） | L(x) | 同一截面里参考标的的 x，广播到截面每一行；参考标的本期不在截面里或 x 为 NaN 时整个截面为 NaN。标的写成字符串字面量，加成员和启用任务时校验它在任务的标的范围内 |
| 截面 | `cs_resid` | y（序列）、x（序列，变参，1～8 个） | 各参数回看的最大值 | 每个截面上 y 对常数项与 x1…xk（1～8 个）做最小二乘，输出残差；任一变量为 NaN 的行不参与、输出 NaN。有效行数不超过 k+1 或设计矩阵奇异时整个截面为 NaN，计入失败指标（cs_resid_singular） |
| 截面 | `cs_scale` | x（序列） | L(x) | 截面缩放 x / sum(\|x\|)；分母为 0 时为 NaN |
| 截面（聚合广播） | `cs_std` | x（序列） | L(x) | 截面样本标准差（ddof=1），广播到截面每一行；有效样本少于 2 时为 NaN |
| 截面（聚合广播） | `cs_sum` | x（序列） | L(x) | 截面求和，广播到截面每一行；没有有效样本时为 NaN |
| 截面 | `cs_winsorize` | x（序列）、k（常量 0～100） | L(x) | 截面按 μ ± k·σ（样本标准差 ddof=1）截断极值；有效样本少于 2 或 σ = 0 时原样返回 x，NaN 保持 NaN；k 为大于 0 且不超过 100 的字面量（典型 3 或 4） |
| 截面 | `cs_zscore` | x（序列） | L(x) | 截面标准化 (x − mean) / std（ddof=1）；样本少于 2 或标准差为 0 时为 NaN |
| 截面（聚合广播） | `gs_count` | c（布尔序列）、g（分组键序列） | 各参数回看的最大值 | 组内条件为真的个数，c 为 NaN 的行不计；广播到组内每一行；组内 c 全为 NaN 时为 NaN |
| 截面 | `gs_cumshare` | x（序列）、g（分组键序列） | 各参数回看的最大值 | 组内按 x 降序排列（并列按标的 ID），累计到本行（含本行）的 x 之和占组内总和的比例；x 应为非负量，组内有负数或总和为 0 时整组为 NaN |
| 截面 | `gs_demean` | x（序列）、g（分组键序列） | 各参数回看的最大值 | 组内去均值 x − 组内均值 |
| 截面（聚合广播） | `gs_mean` | x（序列）、g（分组键序列） | 各参数回看的最大值 | 组内均值，广播到组内每一行（含输入为 NaN 的行）；组内没有有效样本时为 NaN |
| 截面（聚合广播） | `gs_median` | x（序列）、g（分组键序列） | 各参数回看的最大值 | 组内中位数，广播到组内每一行；组内没有有效样本时为 NaN |
| 截面 | `gs_rank` | x（序列）、g（分组键序列） | 各参数回看的最大值 | 组内百分位（与 cs_rank 同口径） |
| 截面 | `gs_resid` | y（序列）、g（分组键序列）、x（序列，变参，0～8 个） | 各参数回看的最大值 | 同 cs_resid，但截距换成分组哑变量（每组一个截距，g 为 NaN 的行输出 NaN）：先在组内对 y 与各 x 去均值，再做不带截距的回归；不给 x 时等于 gs_demean(y, g)。有效行数不超过 k+组数或奇异时整个截面为 NaN，计入失败指标（cs_resid_singular） |
| 截面（聚合广播） | `gs_sum` | x（序列）、g（分组键序列） | 各参数回看的最大值 | 组内求和，广播到组内每一行；组内没有有效样本时为 NaN |
| 截面 | `gs_winsorize` | x（序列）、k（常量 0～100）、g（分组键序列） | 各参数回看的最大值 | 组内按组均值与组标准差（ddof=1）以 μ ± k·σ 截断极值；组内有效样本少于 2 或 σ = 0 时原样返回 x，x 或 g 为 NaN 输出 NaN；k 为大于 0 且不超过 100 的字面量（典型 3 或 4） |
| 截面（聚合广播） | `gs_wmean` | x（序列）、w（序列）、g（分组键序列） | 各参数回看的最大值 | 组内加权均值 Σw·x / Σw，w ≤ 0 或为 NaN、x 为 NaN 的行不参与；广播到组内每一行；没有可用的行时为 NaN |
| 截面 | `gs_zscore` | x（序列）、g（分组键序列） | 各参数回看的最大值 | 组内标准化（ddof=1）；组内样本少于 2 或标准差为 0 时为 NaN |
| 截面（聚合广播） | `gx_rank` | v（序列）、g（分组键序列） | 各参数回看的最大值 | 组间百分位：每组取 v 的组内均值作为该组的值（v 通常是 gs_* 的结果，组内为常数；组内全为 NaN 的组不参与），在组之间按 cs_rank 的口径排名，再广播回组内每一行 |
| 截面（聚合广播） | `gx_zscore` | v（序列）、g（分组键序列） | 各参数回看的最大值 | 组间标准化：每组的值同 gx_rank，在组之间按 cs_zscore 的口径标准化（ddof=1，少于 2 组或标准差为 0 时为 NaN），再广播回组内每一行 |

### 截面函数

截面函数按 (data_time, series_tag) 分组，只在成员的标的范围内计算，分两类，空值规则不同：

| 类别 | 函数 | 输入为 NaN 的行 | 输出 |
| --- | --- | --- | --- |
| 逐行变换 | `cs_rank`、`cs_zscore`、`cs_demean`、`cs_scale`、`cs_winsorize`、`gs_rank`、`gs_demean`、`gs_zscore`、`gs_winsorize`、`gs_cumshare`、`cs_resid`、`gs_resid` | 不参与统计 | 该行为 NaN |
| 聚合广播 | `cs_mean`、`cs_sum`、`cs_count`、`cs_std`、`cs_median`、`cs_quantile`、`cs_min`、`cs_max`、`cs_corr`、`cs_ref`、`gs_mean`、`gs_sum`、`gs_count`、`gs_median`、`gs_wmean`、`gx_rank`、`gx_zscore` | 不参与统计 | 统计量写给同一截面（分组函数是同一组）的每一行，包括输入为 NaN 的行；没有有效样本时整个截面为 NaN（`cs_sum`、`cs_count` 也是 NaN，不是 0） |

- **条件截面**不需要新参数：`cs_rank(where(c, x, nan))` 只在 c 为真的标的里排名，其余为 NaN；`cs_mean(where(c, ret, nan))` 是满足条件的标的的均值。
- `cs_count(c)` 只收布尔，c 为 NaN 的行不计；`cs_std` 是样本标准差（ddof=1），有效样本少于 2 时为 NaN；`cs_quantile(x, q)` 与 `ts_quantile` 同口径（线性插值），
  q 只能写 0～1 的字面量，不能用参数（参数可以按标的取不同值）。
- 典型写法：“触发条件的标的数不超过全集的 4%（向上取整）才成立”写成 `c and cs_count(c) <= ceil(cs_count(close > 0) * 0.04)`；
  “与截面中位数的偏差”写成 `abs(x - cs_median(x))`。截面比例、个数参与比较时有 1e−16 级的浮点误差，阈值要留余量，例如 `cs_count(c) / cs_count(close > 0) <= 0.04 + 1e-9`。
- **参考序列** `cs_ref(x, "BTC-USDT")`：取同一截面里这个标的的 x，广播到每一行；它本期不在截面里或 x 为 NaN 时整个截面为 NaN。
  与时序算子组合得到“与基准的滚动相关”“相对基准的超额”：`ts_corr(pct_change(close), pct_change(cs_ref(close, "BTC-USDT")), 20)`。
  保存定义时只检查标的 ID 的写法（非空，只含字母、数字和 `. _ - :`，最长 64 个字符）；加成员、启用成员、启用任务时检查它在任务源数据集的标的范围内，不在就拒绝。
  用到 `cs_ref` 的因子是截面因子，建议设 `allow_partial_universe: true`；参考标的某一期缺数时这一列整个截面为 NaN，策略按缺数处理。
- **截面相关** `cs_corr(x, y)`：x、y 都有效的行上的皮尔逊相关，有效对数少于 3 或任一方方差为 0 时为 NaN。
  秩相关写成 `cs_corr(cs_rank(x), cs_rank(y))`；“滚动秩相关的信息比”：`ic = cs_corr(delay(cs_rank(f), k), cs_rank(pct_change(close, k)))`，
  再写 `ts_mean(ic, w) / ts_std(ic, w)`（只用已实现收益，不需要未来数据）。
- **分组截面**（`gs_*`、`gx_*`）：最后一个参数 g 是分组键，必须是依赖输入列的数值序列（既可以是源数据集里的行业代码列如 `sw_l1`，也可以是动态分桶表达式如 `min(floor(cs_rank(x) * 5), 4)`），不能是常量或参数。
  每个截面内按 g 的取值分组，g 为 NaN 的行不属于任何组，**所有分组函数在这些行上都输出 NaN**（没有源行的序列 g 也是 NaN，这一点与 `cs_mean` 等不同）。
  - `gs_rank`、`gs_demean`、`gs_zscore`、`gs_winsorize` 与 `gs_mean`、`gs_sum`、`gs_count`（只收布尔）、`gs_median`：组内按对应 `cs_` 函数的口径计算；`gs_winsorize(x, k, g)` 的 `k` 只收大于 0 且不超过 100 的字面量，组内有效样本少于 2 或 σ = 0 时原样保留有效 `x`。
  - `gs_wmean(x, w, g)`：组内 Σw·x / Σw，w ≤ 0 或为 NaN 的行不参与。
  - `gs_cumshare(x, g)`：组内按 x 降序排列（并列按标的 ID），累计到本行（含本行）的 x 之和占组内总和的比例；x 应为非负量，组内有负数或总和为 0 时整组为 NaN。
  - `gx_rank(v, g)`、`gx_zscore(v, g)`：组间比较。每组取 v 的有效均值作为该组的值（v 通常是 `gs_*` 的结果，组内为常数），
    在组之间按 `cs_rank`、`cs_zscore` 的口径排名或标准化，再写回组内每一行。
  - 一个截面最多 1000 个组，超出时整个截面为 NaN，并计入失败指标（原因 `gs_too_many_groups`）。
  - 例：“组内按成交额累计占比 ≤ 70% 的头部，用市值加权动量给组打分，取得分前 3 的组”：
    `gx_rank(gs_wmean(where(gs_cumshare(amount, ind) <= 0.7, mom, nan), mcap, ind), ind)`，在策略里按这一列过滤。
- **截面回归残差** `cs_resid(y, x1[, x2 … x8])`、`gs_resid(y, g[, x1 … x8])`：每个截面上 y 对截距（`gs_resid` 为每组一个截距）与 1～8 个自变量做最小二乘，
  输出残差；任一变量（`gs_resid` 还有 g）为 NaN 的行不参与、输出 NaN。`gs_resid` 不给 x 时等于 `gs_demean(y, g)`（分组中性化），
  例外：有效行数不超过组数（例如每组只有 1 个样本）时 `gs_resid` 为 NaN，`gs_demean` 为 0。
  - 自变量按书写顺序进入定义哈希，个数与顺序不同就是不同的定义。
  - 有效行数不超过参数个数（`cs_resid` 为 k+1，`gs_resid` 为 k+组数），或某个 x 与截距、分组、其他 x 共线（例如 x 在每组内是常数）时，
    整个截面为 NaN，并计入失败指标（原因 `cs_resid_singular`）。
  - 例：理论值偏离度 `-cs_resid(log(mcap), a, b, c) / log(mcap)`；行业中性化的动量 `gs_resid(mom, ind, log(mcap))`。
  - 奇异按各列自身的尺度判定（消去截距、分组与前面的 x 后剩下的范数相对原列范数小到 max(n, k)·ε 量级）。转写外部因子时可以用 numpy
    `np.linalg.lstsq` 在完整设计矩阵上核对：先把各列标准化或去均值，相对误差 1e−9 只对条件好的数据成立。
- **历史截面的全集** `cross_section_history`（spec 顶层，只对截面因子有效）：
  - `current`（默认）：每个历史时刻的截面只用本期可用的标的，已下架、移出全集的标的被排除，时序套截面的因子（“过去 N 根是否进过前 10%”“滚动秩相关”）会带幸存者偏差。
  - `observed`：历史时刻的截面由本地存储里在读取区间内有数据的标的组成，与本期是否可用无关；新加入并回补历史的标的也参与加入前的截面。
    多出来的标的只读本地历史，不同步、不再跟进源数据的修正；本期不可用的标的没有结果行；上游判为失败的标的那一期整条不进面板。
    只纳入本任务范围里本期不可用的标的与已经没有任务在同步的标的（已下架、移出）；“正在同步”只来自预载最近一次取到的在册清单，
    所以结果与执行顺序、重启时的就绪先后无关。实时、补算、回放、试算之间的已知差别与处理方式见 `docs/模块/因子.md`。
    同一数据源被多个任务共用时，启用或停用另一个任务会改变 observed 的值，而定义哈希不变。补算、研究回放同一口径；试算是近似口径（只纳入不在册的标的）。
  - 只有写了 `observed` 时定义哈希才变化（不写与写 `current` 相同）；从 `current` 改成 `observed` 要按“修改已有因子的定义”的流程停用、更新、再启用。
  - 面板会扩大，内存与耗时随额外标的数增加；先用 `check` 看 `cross_section_points`，长窗口时在合成数据上试算。
- **计算量**：时序套截面（例如 `ts_mean(cs_rank(x), 20)`）每期要重算 20 个历史截面。`check` 输出的 `cross_section_points`
  是计算一个目标时刻要算的截面个数之和（各截面算子的需求区间长度之和，参数取声明范围的最坏情况）：单层截面为 1，`ts_mean(cs_rank(x), 20)` 为 20，
  `ts_mean(cs_rank(ts_mean(cs_rank(x), 5)), 20)` 为 20 + 24 = 44。分钟级、长窗口先看这个数再决定。

### 窗口内事件记忆

引擎不跨点保存状态，状态类信号用“在最近 n 根里回看最近一次事件”表达：`ts_last_valid(x, n)`、`ts_bars_since(c, n)`、`ts_value_when(c, x, n)`，回看为 L(x)+n−1。
c 的真值判定是“非 NaN 且不为 0”，距今根数当根记 0。常用写法：

```yaml
let:
  # 滞回：高于上限记 1，低于下限记 0，中间保持；窗口里没有事件时按 0
  band: fill_nan(ts_last_valid(where(x > hi, 1, where(x <= lo, 0, nan)), 200), 0)
  # 开平仓状态：两个条件同时成立时以写在外层的为准
  holding: fill_nan(ts_last_valid(where(open_c, 1, where(close_c, 0, nan)), 200), 0)
  came_from: ts_value_when(z != delay(z, 1), delay(z, 1), 200)   # 当前状态是从哪个状态进入的
  dwell: ts_bars_since(z != delay(z, 1), 200)                      # 进入当前状态以来的根数
```

**窗口有界**：只有最近一次事件落在最近 n 根以内时，结果才等于无限期保持；n 按“最长停留时长”取，上限 100000。
迁移外部状态类因子时要统计“窗口内没有事件”的点数，这些点的结果是 NaN（或 `fill_nan` 的默认值），与无限期保持不同。
需要严格递推（例如以截断后的值为基准）的状态写成自定义算子（`udf.`）。

### 宽松窗口算子（`*_relaxed`）

引擎的时序算子默认是**严格窗口**：窗口里没凑满、或有 NaN，结果就是 NaN。宽松窗口算子是底层能力，让序列开头、窗口还没攒满时也能出值：
`ema_relaxed(x, n, k)`，以及下列滚动算子的 `_relaxed` 版本（`ts_slope`、`ts_rsquare`、`ts_resi`、`ts_reg_beta`、`ts_reg_resid`、`ts_decay_linear` 没有宽松版）：`ts_sum`、`ts_mean`、`ts_min`、`ts_max`、`ts_std`、`ts_var`、`ts_zscore`、`ts_rank`、
`ts_median`、`ts_skew`、`ts_kurt`、`ts_argmax`、`ts_argmin`、`ts_product`、`ts_count` 的 `(x, n, m)`，`ts_quantile_relaxed(x, n, q, m)`，
`ts_corr_relaxed(x, y, n, m)`、`ts_cov_relaxed(x, y, n, m)`。

- `ts_*_relaxed(x, n, m)` 对应 pandas `rolling(n, min_periods=m)`：窗口开头是 NaN（序列还没开始）时，有效值不少于 `m` 个就出值；`m ≤ n`，
  m 的下限沿用严格版本对 n 的下限（`ts_std`、`ts_var`、`ts_zscore`、`ts_corr`、`ts_cov` 为 2，`ts_skew` 为 3，`ts_kurt` 为 4）。
  `ts_rank_relaxed` 的百分位分母是窗口内的有效个数；`ts_corr_relaxed`、`ts_cov_relaxed` 的任一条序列在窗口里有中途 NaN 时为 NaN，否则从两条序列都开始的位置起取共同的有效尾段，有效对数 ≥ m 才出值。
- `ema_relaxed(x, n, k)` 对应 `ewm(span=n, adjust=False)` 从序列首根递推；`k` 的含义同 `ema`。
- 有效值之后再出现 NaN 仍为 NaN（pandas 的 `min_periods` 会跳过中途 NaN，这里不跳过）；窗口没有 NaN 时与严格算子逐位一致，只影响序列开头。
- **何时用**：只在需要与外部（pandas）因子在上市初期逐值对齐时用。**新写因子默认用严格算子。**
- **为什么不默认用**：用 1～2 根数据算的均值、标准差噪声很大，`ema_relaxed` 的开头值带起点偏差；截面排名里新上市标的会从第一根就参与并容易被噪声推到极端位置。
  需要排除历史不足的标的时，优先在策略里用年龄剔除（`aged_out`）与 `min_universe`，不要靠因子本身。
- 用了宽松算子的因子，验收时"暖机新空"必须为 0，并用一个历史很短的标的单独核对序列开头。

## 4. pandas → DSL 对照

时序写法都隐含“按序列分组”，转写时去掉 `groupby("series_tag")` / `groupby(level=…)` / `transform(lambda …)` 这层外壳，只留里面的运算。

| pandas | DSL |
| --- | --- |
| `s.rolling(n).mean()` / `.sum()` / `.min()` / `.max()` / `.median()` | `ts_mean(s, n)` / `ts_sum` / `ts_min` / `ts_max` / `ts_median` |
| `s.rolling(n).std()` / `.var()`（ddof=1） | `ts_std(s, n)` / `ts_var(s, n)` |
| `s.rolling(n).skew()` / `.kurt()` | `ts_skew(s, n)` / `ts_kurt(s, n)` |
| `s.rolling(n).quantile(q)`（linear） | `ts_quantile(s, n, q)` |
| `s.rolling(n).rank(pct=True)`（method="average"） | `ts_rank(s, n)` |
| `s.rolling(n).corr(t)` / `.cov(t)` | `ts_corr(s, t, n)` / `ts_cov(s, t, n)` |
| `s.rolling(n).apply(np.argmax)` 换算成距今根数 | `ts_argmax(s, n)`（0 为当期，并列取最早） |
| `(s - s.rolling(n).mean()) / s.rolling(n).std()` | `ts_zscore(s, n)` 或照原式写 |
| `s.shift(k)` / `s.diff(k)` / `s.pct_change(k)` | `delay(s, k)` / `delta(s, k)` / `pct_change(s, k)` |
| `s.ewm(span=n, adjust=False).mean()` | `ema(s, n)`；n 很大、要精确对齐时用 `ema(s, n, k)` 固定预热根数；新上市标的需要从首根递推时用 `ema_relaxed(s, n, k)`（见第 6 节第 1 条） |
| `s.rolling(n, min_periods=m).<统计>()`，下游依赖序列开头的值 | 对应严格算子的 `_relaxed` 版本，例如 `ts_mean_relaxed(s, n, m)`、`ts_quantile_relaxed(s, n, q, m)`、`ts_corr_relaxed(s, t, n, m)`；有哪些、口径如何见第 3 节“宽松窗口算子” |
| `s.ewm(alpha=m/n, adjust=False).mean()`（国君 SMA） | `sma(s, n, m)` |
| `np.where(c, a, b)` | `where(c, a, b)` 或 `c ? a : b`（注意第 6 节的 NaN 差异） |
| `s.clip(lo, hi)` / `s.abs()` / `np.log(s)` / `np.sqrt(s)` / `np.sign(s)` | `clip(s, lo, hi)` / `abs(s)` / `log(s)` / `sqrt(s)` / `sign(s)` |
| `np.maximum(a, b)` / `np.minimum(a, b)` | `max(a, b)` / `min(a, b)` |
| `np.floor(s)` / `np.ceil(s)` | `floor(s)` / `ceil(s)` |
| `np.round(s)`、`s.round()`、Python 3 的 `round()` | **不等价**：它们是银行家舍入（2.5 → 2、3.5 → 4），DSL 的 `round` 在 0.5 处远离零（2.5 → 3）；只在没有恰好 .5 的值时一致，否则按原口径写成 `where(x - floor(x) == 0.5, 2 * round(x / 2), round(x))`，并在验收里单独核对 |
| `s.fillna(v)` / `s.isna()` | `fill_nan(s, v)` / `is_nan(s)` |
| `(c).rolling(n).sum()`（布尔计数） | `ts_count(c, n)` |
| `df.groupby(["data_time", "series_tag"])[x].rank(pct=True)` | `cs_rank(x)` |
| 同上，`rank(pct=True, ascending=False)` | `cs_rank(-x)` |
| 同上，`rank(method="min")`（并列取最小名次，不是比例） | `round(cs_rank(x) * cs_count(ok) - (gs_count(ok, x) - 1) / 2)`，其中 `ok` 是 `not is_nan(x)`；`pct=True` 时再除以 `cs_count(ok)`。用名次、分位做选币过滤的完整写法见 [strategy-dsl.md](strategy-dsl.md)“外部选币框架的写法怎样转” |
| 截面 `(x - mean) / std`（ddof=1） | `cs_zscore(x)` |
| 截面 `x - mean` / `x / x.abs().sum()` | `cs_demean(x)` / `cs_scale(x)` |
| `df.groupby(["data_time", "series_tag"])[x].transform("mean")` / `"sum"` / `"median"` / `"std"` / `"min"` / `"max"` | `cs_mean(x)` / `cs_sum(x)` / `cs_median(x)` / `cs_std(x)` / `cs_min(x)` / `cs_max(x)`（整组 NaN 时为 NaN；pandas 的 `sum` 给 0，要用 `min_count=1` 才一致） |
| 同上，布尔列 c 的 `transform("sum", min_count=1)`（数条件为真的行；pandas 的 `count` 数的是非空行，False 也算进去，不等价） / `transform(lambda s: s.quantile(q))` | `cs_count(c)`（c 为布尔，整组 NaN 时为 NaN） / `cs_quantile(x, q)`（q 只收字面量） |
| 截面里取指定标的的值，例如按 `data_time` 合并 `df[df.subject_id == "BTC-USDT"][x]` | `cs_ref(x, "BTC-USDT")` |
| 截面去极值 `clip(mean - k*std, mean + k*std)`（ddof=1） | `cs_winsorize(x, k)`（`k` 为 `(0, 100]` 字面量；有效样本 `< 2` 或 `σ = 0` 原样返回 `x`） |
| 截面皮尔逊相关 / 秩相关 `groupby(time).apply(lambda g: g[x].corr(g[y]))` | `cs_corr(x, y)` / `cs_corr(cs_rank(x), cs_rank(y))`（有效对数 `< 3` 或方差为 0 得 NaN） |
| 截面 OLS 回归残差（市值/多因子中性化，`np.linalg.lstsq` / `statsmodels.OLS`） | `cs_resid(y, x1[, x2 … x8])`（自带截距，最多 8 个自变量；奇异或样本不足得 NaN） |
| 分组截面（行业内）`groupby(["data_time", "industry"])[x]` 排名 / 标准化 / 去均值 / 去极值 | `gs_rank(x, g)` / `gs_zscore(x, g)` / `gs_demean(x, g)` / `gs_winsorize(x, k, g)`（`g` 须为依赖输入列的数值序列，如 `sw_l1` 或动态分桶；`g` 为 NaN 时输出 NaN） |
| 分组截面聚合 `groupby(["data_time", "industry"])[x].transform("mean"\|"sum"\|"median"\|"count")` | `gs_mean(x, g)` / `gs_sum(x, g)` / `gs_median(x, g)` / `gs_count(c, g)`（`c` 为布尔）；组内加权均值用 `gs_wmean(x, w, g)`，组内降序累计占比用 `gs_cumshare(x, g)` |
| 组间比较（先按组求均值，再在各组之间排名/标准化并广播回组内） | `gx_rank(gs_mean(x, g), g)` / `gx_zscore(gs_mean(x, g), g)` |
| 行业哑变量 + 连续因子联合 OLS 中性化 | `gs_resid(y, g[, x1 … x8])`（不写 `x` 时等价 `gs_demean(y, g)`，每组仅 1 个有效样本且全截面有效行数 ≤ 组数时 `gs_resid` 为 NaN） |
| 双序列滚动 OLS 回归斜率 Beta / 当期残差 | `ts_reg_beta(y, x, n)` / `ts_reg_resid(y, x, n)`（带截距，`Var(x) == 0` 或窗口含 NaN 得 NaN；基准序列可配 `cs_ref`） |
| 有界前向填充 `s.ffill(limit=n-1)` / 距上次事件根数 / 上次事件发生时的取值 | `ts_last_valid(s, n)` / `ts_bars_since(c, n)` / `ts_value_when(c, x, n)`（`n` 为含当根的有限窗口，最大 100000） |
| `params["window"]`、`params["windows"]` + `output_names` | `params: {window: {type: int, min: 2, max: 120, default: 20}}`，每个旧窗口值对应一个成员（固定参数不同的成员，或可变成员 `ma_fast`、`ma_slow`）或一个共用参数的输出，输出名固定 |

### `rolling(n).apply(内置函数)`

引擎没有"窗口加任意函数"的通用写法。apply 里传的是下面这些内置函数时，有逐值等价的写法：
注意 numpy 和 scipy 的默认参数与 pandas 不同，表里已经写进了修正。窗口参数 `n` 可以直接在表达式里参与数值运算，但作为窗口参数时必须是常量或参数本身。

| pandas / numpy 写法 | DSL | 注意 |
| --- | --- | --- |
| `apply(np.mean)` / `np.sum` / `np.min` / `np.max` / `np.median` | `ts_mean(s, n)` / `ts_sum` / `ts_min` / `ts_max` / `ts_median` | — |
| `apply(np.prod)` | `ts_product(s, n)` | — |
| `apply(np.std)` | `ts_std(s, n) * sqrt((n - 1) / n)` | numpy 默认 ddof=0，`ts_std` 是 ddof=1；直接写 `.rolling(n).std()` 才是 ddof=1，用 `ts_std(s, n)` |
| `apply(np.var)` | `ts_var(s, n) * (n - 1) / n` | 同上 |
| `apply(np.argmax)` / `apply(np.argmin)` | `n - 1 - ts_argmax(s, n)` / `n - 1 - ts_argmin(s, n)` | numpy 从窗口最老的一根算起（0 为最老），`ts_argmax` 是距今根数（0 为当期）；遇到并列，两边都取最早的一根 |
| `apply(np.ptp)`（极差） | `ts_max(s, n) - ts_min(s, n)` | — |
| `apply(lambda w: np.percentile(w, p))` | `ts_quantile(s, n, p / 100)` | 只在 numpy 默认的 linear 插值下等价；p 是 0～100，q 是 0～1 |
| `apply(lambda w: np.polyfit(np.arange(n), w, 1)[0])` | `ts_slope(s, n)` | 回归残差、R² 分别用 `ts_resi`、`ts_rsquare` |
| 线性权重 1..n 的加权平均 | `ts_decay_linear(s, n)` | 最新一根权重为 n |
| `apply(scipy.stats.skew)`（默认 `bias=True`） | `ts_skew(s, n) * (n - 2) / sqrt(n * (n - 1))` | `ts_skew` 与 pandas `.rolling(n).skew()` 一样是无偏的；scipy 默认有偏，要换算 |
| `apply(scipy.stats.kurtosis)`（默认 `bias=True`、`fisher=True`） | `(ts_kurt(s, n) * (n - 2) * (n - 3) / (n - 1) - 6) / (n + 1)` | `ts_kurt` 与 pandas `.rolling(n).kurt()` 一样是无偏超额峰度；n ≥ 4 |

这张表在合成 K 线上用 `run-python` 加 `eval`、`compare` 逐值核对过（n = 20，其中一组数据带大量并列值）：
在 `compare` 的默认容差（rtol 1e−9）内全部一致。scipy 的两行是按 `bias=True` 的公式（m3/m2^1.5、m4/m2^2 − 3）核对的。

**转不了的 apply**：

- **自定义 lambda 要在窗口内二次遍历**：例如平均绝对偏差 `np.abs(w - w.mean()).mean()`，要先算窗口均值，再逐根处理，表达式写不出来。
- **跳过 NaN 的函数**：例如 `np.nanmean`、`np.nanstd`。引擎是严格窗口，只有"序列开头的 NaN"能用 `_relaxed` 算子处理。
  截面上不受这条限制：`cs_*` 本身就跳过输入为 NaN 的标的。
- **非线性的自定义权重**：例如 `np.average(w, weights=...)`。
- **窗口长度来自运算**：例如窗口写成 `2 * n + 1`。换算要在参数层面做，做法是拆成多个参数，例如 `ewm(com=n)` 与 `ewm(com=3n)` 换成 `ema(close, short_span)` 与 `ema(close, long_span)`，转换脚本里按 `span = 2·com + 1` 换算后写进成员参数。

遇到这些写法，按下面"不支持"的规则处理。确实常用的（如 MAD、`nanmean`），可以在 `packages/factorexpr` 里新增函数。
新增后要发布 factor-mgr 和因子引擎，并重新编译本机的 `moox-cli`。

**前向填充（`ffill`）**：有界替代是 `ts_last_valid(x, n)`，只在最近 n 根里找最后一个有效值，与无限期前向填充有差别（最近一次有效值落在窗口外时为 NaN）；
n 按最长的缺值间隔取，验收时统计窗口内没有有效值的点数，告诉用户差别。

**不支持、不能硬转的写法**：不定长窗口（`expanding()`、`cumsum()`、`cummax()`）、未来数据（`shift(-k)`）、
`ewm(adjust=True)`、`rank` 的非 average 并列方式（除非用上表 `gs_count` 显式推导最小名次）、上面列出的那几类 `rolling().apply`、跨标的的时序运算、读取外部文件或网络。
遇到这些先告诉用户，给出等价或近似的候选写法（例如用足够长的固定窗口代替 `expanding`），由用户决定；绝不悄悄换成近似公式。

### 翻译决策路径（Agent 收到 Python 因子时按顺序判断）

1. **优先拆成内置算子 + `let:` 组合**：先跑 `moox-cli factor local functions` 查内置函数表，用 `let:` 把多步 Pandas 链式调用拆开（如先算 `vwap`、`up/dn` 成交量或 `cs_ref` 基准收益，再套 `ts_*` / `cs_*` / `gs_*`）。绝大多数时序与截面因子都能在这一步 100% 等价转写。
2. **逐项核对语义边界**：按第 6 节逐条排查 `min_periods`（严格 vs `*_relaxed`）、`ddof`（`1` vs `0`）、`NaN` 比较、`round` 舍入、退市宽表 `rolling` 污染以及因子与策略同名截面函数差异，再用 `factor_py_check.py compare` 在真实数据与合成数据上逐值验收。
3. **内置算子确实表达不了时的两条扩展路径**：
   - 含复杂状态机、窗口内二次遍历、特殊迭代算法的私有/特定时序因子：按 [`udf.md`](udf.md) 编译为 **Wasm 自定义算子（`udf.<名称>(...)`）**，带 SHA-256 版本哈希，线上 MooX 与离线研究共用同一份字节码；
   - 高频通用的基础数学/统计操作（如筹码分布、截面回归残差）：在 `packages/factorexpr` 补成 Go 原生内置算子并同步发版。

## 5. 验收规则（`compare` 的判定）

`compare` 以 (data_time, subject_id, series_tag) 对齐两份结果，每个输出列分成这几类：

| 分类 | 含义 | 判定 |
| --- | --- | --- |
| 一致 | 两边都有值，`|a−b| ≤ atol + rtol·max(|a|,|b|)`（默认 rtol 1e−9、atol 1e−12） | 必须有 |
| 双空 | 两边都是 null | 允许 |
| 暖机新空 | 原来有值、DSL 为空，且距该序列第一根 K 线不足“该输出的回看 − 1”个周期（旧的 `min_periods=1`） | 允许，这是严格窗口的预期差异 |
| 空洞新空 | 原来有值、DSL 为空，且按因子回看的窗口里缺了 K 线 | 允许，这是离线 `eval --no-fill-gaps` 的空洞屏蔽（默认 `--fill-gaps` 与生产引擎一致会先填充再算），不能据此判断生产也为空 |
| 其余新空 | 原来有值、DSL 为空，不属于上面两类 | 默认失败；只有逐条确认是退化窗口（分母为 0、窗口内常数等）后，才加 `--allow-new-null` |
| 旧空新值 | 原来为空、DSL 有值 | 失败，说明写法不等价 |
| 离散跳变 | 排名类列（`--discrete`）超出容差 | 不超过双方有值点的 1%（`--max-discrete-ratio`）时允许 |
| 超差 | 其余超出容差 | 失败 |

另外，两份结果里都不能有身份重复的行，比较区间（`--start`、`--end`）内的行集合必须一致，原因子的每个输出列都要在 DSL 结果里有对应的列（列名不同时用 `--rename 原列名=DSL 列名`，见第 6 节第 5 条）。
回看从 `--check`（`factor-expr.sh check` 的输出）读取：因子回看用于空洞判定，每个输出的回看用于暖机判定；没有它时用 `--lookback` 手填，所有输出共用。
方差、标准差、z 分数类在价格量级上可以放宽到 `--column-rtol 列名=1e-7`（pandas 在线算法自身的误差）。
排名类（`ts_rank`、`cs_rank` 及以它们为最外层的输出）标为 `--discrete`：pandas 的滑动和在内容相同的窗口上会差末位，打破本该存在的并列，DSL 用精确求和保住并列。

## 6. 语义差异与陷阱（转写时逐条检查）

1. **`min_periods=1`**：旧代码几乎都这么写，头几行有值；DSL 是严格窗口，前 lookback−1 行为空。
   - **只喂单个因子列**：这是允许的差异，不要为了"对上"去拆窗口。
   - **下游会用到序列开头的值**：例如截面排名、选币策略要覆盖历史短的新上市标的，或者长回看 EMA 在标的上市不满 K 根时也要有值。这时空值会改变选币结果，不再是允许的差异。
     - 改用 relaxed 算子：`ema_relaxed` 对应 ewm 从首根递推，`ts_*_relaxed(x, n, m)` 对应 `rolling(n, min_periods=m)`。
     - 比较时"暖机新空"必须为 0，并且用一个历史很短的标的单独核对序列开头。
     - 迁移整套策略的做法见 [strategy-migration.md](strategy-migration.md)。
2. **NaN 参与比较**：pandas 里 `NaN > 0` 是 False，`np.where(change > 0, a, 0)` 在 change 为 NaN（例如第一行）时取 0；DSL 的比较遇到 NaN 得 NaN，`where` 结果也是 NaN。
   通常只影响暖机期；如果用户需要旧行为，写成 `where(fill_nan(change, 0) > 0, a, 0)`，并告诉用户这是有意保留的旧语义。
3. **空洞**：旧 Python 代码按存在的行滚动，跨过缺失 K 线时窗口实际覆盖更长的时间；生产引擎与离线 `eval` 默认 `--fill-gaps` 均先按 `fill` 规则生成填充行参与窗口计算（且仅输出真实行）。
   与旧 Python 因子比对时，在 `eval` 加上 `--no-fill-gaps`（切回旧的规则网格空洞屏蔽）即可让 `compare` 将缺根窗口归入“空洞新空”；主验收仍应使用连续且与生产实际输入一致的数据，带空洞的原始 CSV 配合 `--no-fill-gaps` 只用于核对非空洞段等价性（`synthetic --gaps N`），生产复核（第 9 节）保持默认 `--fill-gaps`。
   空洞会让一致样本变少，排名类的跳变比例可能超过 1%，这不代表写法错误。
4. **公式照抄，不“修正”**：例如旧 Bias 是 `close / 均值`（没有减 1），转写时保持 `close / ts_mean(close, window)`；要改公式是另一件事，必须用户明确要求。
5. **输出列名**：列名由成员键推导（因子 ID、参数段、输出名，见第 3 节“成员键与列名”），不能另起别名，也没有列名模板。旧列名里带参数值的（例如 `bias_20`）写不出原名，转写后是 `bias`（默认参数）或 `bias__30` 这类名字；
   结果列按名字落盘，列名变了历史数据接不上，要告诉用户。`compare` 用 `--rename 原列名=DSL 列名` 对应两边的列。
6. **参数默认值**：旧代码 `params.get("window", 20)` 的默认值要写成显式 `params`；目录里的 `params` 才是生产实际用的值。
7. **分母为 0**：pandas 得 ±Inf 再归一为 null，DSL 直接为 NaN，结果一样；但 `0/0` 之外的退化（如窗口内常数导致 std=0）会在 DSL 里稳定为空，归入“其余新空”时要逐条确认。
8. **`lookback_periods`**：旧目录里是手填的，DSL 以 `check` 推导的为准；两者不一致时在汇报里说明（推导值偏大说明原来手填偏小，原因子在窗口不满时其实在用不完整的数据）。
9. **截面因子**：确认原因子是按 `(data_time, series_tag)` 分组，还是只按 `data_time`；DSL 固定按 `(data_time, series_tag)`。原来跨 series_tag 混排的写法需要和用户确认。
10. **`context`**：旧 worker 传入 `period_time`（目标周期的 Unix 秒）、`frequency`、`period_times`（本次输入覆盖的周期），时序因子另有 `subject_id`，
   截面因子另有 `expected_subjects`、`available_subjects`。`run-python` 按同样的键构造（`period_time` 取最后一根，`period_times` 取输入的全部时刻，两个全集都取输入里的全部标的）。
   表达式里没有这些量：读取 `context` 改变计算方式的因子（例如按 `frequency` 换算窗口、按全集补零）要先和用户确认等价写法，不能直接转。
11. **退市/缺期后宽表 `rolling(n, min_periods=m)` 继续吐旧值污染截面**：在 Python 宽表（`pivot` 成 `T × S`）上调用 `rolling(n, min_periods=m).corr()` / `.mean()` 时，某个标的退市或停止更新后（当期价格为 `NaN`），pandas 仍会在后续 `n − m` 期内继续输出过期的滚动结果；如果直接把该宽表送进 `rank(axis=1, pct=True)`，会把已下架标的混入截面分母、污染全市场排名。写 Python 对照脚本时，宽表滚动结果进入截面算子前必须按真实观测行掩码 `.where(real_mask)` 截断；MooX 引擎通过 `RealPresent` / `PresentOnly` 原生避免此类污染。
12. **因子 DSL 与策略 DSL 同名截面函数的口径区别（务必分清）**：

   | 维度 | 因子 DSL（`packages/factorexpr`） | 策略 DSL `score`（`packages/strategycore`） |
   | --- | --- | --- |
   | 截面排名 | `cs_rank(x)` = `rank_avg / N` ∈ `(0, 1]`（等价 pandas `rank(method="average", pct=True)`，单样本 = `1.0`） | `rank(x)` = `(rank_avg − 1) / (N − 1)` ∈ `[0, 1]`（单样本 = `0.5`） |
   | 截面标准化 | `cs_zscore(x)` 用样本标准差 **`ddof=1`**（样本 `< 2` 或零方差得 `NaN`） | `zscore(x)` 用总体标准差 **`ddof=0`**（等价 numpy 默认，零方差得 `0`） |
   | 样本范围 | 因子任务内本期有效标的（或 `where(条件, x, nan)` 缩窄后的子集） | 通过策略 `universe` 与规则 `filter` 之后的候选标的 |

   在同层样本数相同且无并列时，两者的排名只差正线性缩放、排序顺序等价；但把 `cs_zscore` 挪到策略 `zscore`（或反过来）在小样本下会因 `ddof=1` 与 `ddof=0` 差 `sqrt(N / (N − 1))`，写对拍脚本时需按所在层级匹配对应 `ddof`。
13. **外部框架 `float32` 紧凑缓存漂移**：部分 Python 优化框架默认把因子转成 `float32` 落盘以省内存，在大标的池上会把原本不等的浮点因子截成相等或反转微差，造成边界名次跳变。MooX 因子与策略全程使用 `float64`（且 arm64 关键乘加阻断 FMA 融合），与外部 Python 对拍时请确认外部侧关闭 `float32` 压缩缓存。

## 7. 转换流程（Agent 按顺序执行）

### 7.1 收集原因子

向用户要（或在仓库历史里找）：Python 源码、原目录条目（`factor_id`、`factor_type`、`input_columns`、`outputs`、`params`、`lookback_periods`）、
原来所在的因子任务（源数据集与频率）。旧库可以从 git 历史取：`git show fd8d3ca3^:modules/factor/factors/<文件>.py`、`git show fd8d3ca3^:modules/factor/factors/catalog.json`。

### 7.2 写出 DSL

在工作目录（例如 `./factor-convert/<factor_id>/`）新建 `lib.yaml`，内容与正式因子库格式相同：

```yaml
- factor_id: zf_abs_mean         # 小写 snake_case（原 ZfAbsMean）
  name: 上涨振幅均值分位          # 展示名
  spec: |
    params: {window: {type: int, min: 2, max: 120, default: 20}}
    let:
      tp: (close + high + low) / 3
      amp: (high - low) / open
    output: ts_rank(ts_mean(where(pct_change(tp) > 0, amp, 0), window), window)
```

逐条对照第 4、6 节；拿不准某个函数的细节时运行 `factor-expr.sh functions` 看说明。

### 7.3 编译检查

```bash
SKILL_ROOT='/absolute/path/resolved-from-the-loaded-SKILL.md'
"$SKILL_ROOT/scripts/factor-expr.sh" check --library ./factor-convert/zf_abs_mean/lib.yaml
```

必须 `"ok":true`，并核对：`outputs` 与原输出列一一对应（列名不同的逐个记下，比较时用 `--rename`，见第 6 节第 5 条）；`input_columns` 都在源数据集里；`factor_type` 与原来一致；记下 `lookback`。
失败时按 `error.path` 与行列修改后重试。

### 7.4 准备数据

**真实 K 线优先**（每次最多 1000 根，按时间段分几次取，长度至少 lookback + 300 根，选 3 个以上标的）：

```bash
SKILL_ROOT='/absolute/path/resolved-from-the-loaded-SKILL.md'
./bin/moox-cli data kline get --space-id crypto --tag-id binance_spot --symbol BTC-USDT --interval 1m \
  --from 2026-10-17T00:00:00Z --to 2026-10-17T16:00:00Z --limit 1000 \
  --columns open,high,low,close,volume,quote_volume,trade_num --output ./factor-convert/btc-1.json
python3 "$SKILL_ROOT/scripts/factor_py_check.py" rows-to-csv ./factor-convert/*.json --output ./factor-convert/bars.csv
```

运维机上也可以用 `moox-cli data rows export --space-id <空间> --dataset-id <源数据集> --subject <标的> --columns open,high,low,close,volume,quote_volume ...` 导出后同样转换。
**合成数据必做一份**（覆盖收平、并列等边界，截面因子要多个标的）：

```bash
SKILL_ROOT='/absolute/path/resolved-from-the-loaded-SKILL.md'
python3 "$SKILL_ROOT/scripts/factor_py_check.py" synthetic --subjects 5 --bars 600 --output ./factor-convert/synthetic.csv
```

真实数据有缺失 K 线时，按 7.5 节给 `eval` 加 `--no-fill-gaps` 后，`compare` 会把符合窗口判定的差异归入“空洞新空”；挑无空洞且字段有效的时间段做主验收。

### 7.5 两边各算一遍

```bash
SKILL_ROOT='/absolute/path/resolved-from-the-loaded-SKILL.md'
W=./factor-convert/zf_abs_mean
# 原 Python 因子：用用户原来的 Python 环境（需要 pandas、numpy），参数与输入列取原目录的值
python3 "$SKILL_ROOT/scripts/factor_py_check.py" run-python --factor-file "$W/zf_abs_mean.py" \
  --params '{"window": 20}' --inputs open,high,low,close --type timeseries --freq 1m \
  --input ./factor-convert/bars.csv --output "$W/py.csv"
# DSL：--freq 写源数据的规范频率（支持偏移频率如 1h@15m；带偏移时输入 CSV 首行 data_time 须按偏移对齐，如 xx:15:00Z，否则报错）。
# 与旧 Python 因子比对时加 --no-fill-gaps，让缺失 K 线窗口按“空洞新空”隔离（第 9 节生产复核保持默认 --fill-gaps）。
"$SKILL_ROOT/scripts/factor-expr.sh" eval --library "$W/lib.yaml" --factor-id zf_abs_mean \
  --input ./factor-convert/bars.csv --freq 1m --no-fill-gaps --output "$W/dsl.csv"
```

截面因子用 `--type cross_section`（旧契约：一次拿到全部标的，多一列 `subject_id`）。
`eval` 共用表达式编译器与执行器，默认 `--fill-gaps` 已对齐生产的本地填充规则（且仅输出真实行；在 `expr/3` 口径下，内部缺期填充行不进入截面样本——逐行截面输出 `NaN`，聚合广播类接收真实样本统计值——与生产实时/补算及研究快照三端逐位一致），仍不模拟任务生命周期、连续水位和截面标的齐全检查。生产里严格截面因子（`allow_partial_universe: false`）遇到本期可用标的不全会整因子跳过；截面主验收要求每个时刻全部标的齐全。

### 7.6 比较

```bash
SKILL_ROOT='/absolute/path/resolved-from-the-loaded-SKILL.md'
W=./factor-convert/zf_abs_mean
"$SKILL_ROOT/scripts/factor-expr.sh" check --library "$W/lib.yaml" > "$W/check.jsonl"
python3 "$SKILL_ROOT/scripts/factor_py_check.py" compare --expected "$W/py.csv" --actual "$W/dsl.csv" \
  --freq 1m --check "$W/check.jsonl" --factor-id zf_abs_mean --rename zf_abs_mean_20=zf_abs_mean \
  --discrete zf_abs_mean --report "$W/report.json"
```

原因子的输出列是 `zf_abs_mean_20`，DSL 的列是 `zf_abs_mean`，所以要 `--rename`；`--discrete` 写 DSL 的列名。

真实数据和合成数据都要通过（退出码 0）。未通过时：

- **超差 / 旧空新值**：写法不等价，回到 7.2，用报告里的样例点定位（常见：漏了一层窗口、`ddof`、NaN 比较、公式被“修正”）。
- **离散跳变超过 1%**：先确认排名的参数（窗口、方向）；再看样例点两边的值是否只差一个名次。
- **其余新空**：逐条看样例点是不是退化窗口（分母为 0、窗口内常数）；能解释才加 `--allow-new-null`，并在汇报里写明原因。

### 7.7 向用户汇报并确认

给用户看：原 Python 关键代码与 DSL spec 并排、`check` 的派生字段（尤其 lookback 与原目录的差异）、两份数据的 `compare` 汇总表、
所有放行的差异及原因、写入方式（第 8 节）和影响（启用成员不会自动补算历史，需要历史因子值时另行提交补算）。**用户明确同意后再写入。**

## 8. 写入系统

写入的是生产因子定义，属于外部写操作，每次都要用户确认。两种方式任选：

### 方式 A：仓库因子库 + `moox-cli factor task apply`（可重复执行，适合批量）

1. 把 7.2 的条目追加到 `modules/factor/factors/<库文件>.yaml`（同一文件里 `factor_id` 不能重复），再跑一次 `check` 确认整个库都能编译。
2. 写一份因子任务文件（yaml，格式同仓库的 `config/setup/factor-tasks.yaml`，`source_dir` 相对这个文件所在的目录），登记定义和成员。
   成员写在所属任务的 `members` 里（线上任务已有的成员也照写，内容相同算已存在），新成员先写 `status: disabled`：

   ```yaml
   source_dir: ./modules/factor/factors
   tasks:
     - id: ftask_spot_1m
       name: 现货一分钟
       space_id: crypto
       source_dataset_id: dataset_dasftksvjhj2jom4vhd0
       frequency: 1m
       members:
         - {factor: zf_abs_mean, status: disabled}   # → 列 zf_abs_mean
   definitions:
     - {factor_id: zf_abs_mean, file: price_volume.yaml}
   ```

3. 执行（注意参数区分：**`--file` 指定因子任务 YAML 文件，`--config` 指定 `moox.toml`**，默认 `./moox.toml`）：

   ```bash
   ./bin/moox-cli factor task apply --file ./my-factors.yaml --config ./moox.toml
   ```

   先只读核对线上已有的分类、定义、任务和成员：线上没有的新建，内容相同的记 `exists`；
   有任何一项内容不同（`conflict`）就逐项列出差异、一项都不写，退出码非 0。每个成员打印成员键与列名；线上任务里多出来的成员只报告 `orphan`，不自动移除。FactorMgr 会重新编译定义，编不过会整体报错。
4. 核对无误后用 `moox-cli factor member enable` 启用成员（启用不会自动补算历史；需要历史因子值时用 `moox-cli factor recalc submit` 指定范围），再把文件里的 `status` 改成 `enabled`，下次导入才不会报状态不同。
5. 仓库里的因子库改动按项目规范提交。

**同一个因子的多组参数**：定义里用 `params` 声明可调参数，一个定义可以用不同的固定参数多次加入同一个因子任务，
每个成员带自己的参数，成员键按参数生成（全默认就是因子 ID，否则“因子ID__值1_值2…”，按声明顺序写全部参数值）。
不要为了换参数新建把参数写死的定义（例如 `ema20_warmup50000`）。因子任务文件里的写法（写在任务的 `members` 下；`moox.toml` 里不写因子任务）：

```yaml
members:
  - {factor: ema, params: {span: 20, warmup: 50000}}   # 没给的参数取定义的默认值 → 成员键、列名 ema__20_50000
  - {factor: ma_fast, var: true}                       # 可变成员，由关联的策略逐期提交参数 → ma_fast__var
```

固定参数加成员之后不再改，要换参数就另加一个成员；可变成员的 `params`（可省略）是默认参数，策略还没提交过时用它。

### 源数据是偏移 K 线时（如 `1h@15m`）

偏移 K 线只能由 Collector 的合成任务（`kline_resample`）产出。因子任务的源必须是这个合成任务的结果数据集，不能直接指向 `15m` 源再写 `frequency: 1h@15m`。

1. **确认合成任务已就绪**。先查有没有现成的：`moox-cli collector task list --space-id crypto --data-type kline_resample`，看 `collect_params.target_frequency`。没有就按 [`collector.md`](collector.md) 4.1 节建：`collector resample preview` 预览，再 `collector task create --source-task-id <源任务ID> --frequency 1h@15m` 创建。然后用 `collector task show --task-id <合成任务ID>` 等 `prepare_state` 变成 `ready`；结果数据集 ID 在 `result.dataset_id`。历史合成进度用 `collector history-seed list --only-running`、`collector resample jobs --task-id <合成任务ID>` 查看。
2. **写因子任务文件**：`source_dataset_id` 写合成结果数据集，`frequency` 写完整规范周期：

   ```yaml
   tasks:
     - id: ftask_swap_1h15
       name: 永续 1h 偏移 15 分
       space_id: crypto
       source_dataset_id: <合成任务的 result.dataset_id>
       frequency: 1h@15m
       members:
         - {factor: zf_abs_mean, status: disabled}
   ```

   能带偏移的基础周期只有 `5m`、`15m`、`30m`、`1h`、`4h`（`1m`、`1d` 不能偏移），例如 `1h@15m`、`4h@15m`、`4h@2h`。`2h@30m` 这类能合成，但建不了因子任务。只有 `crypto` 这类 24 小时连续市场支持偏移。
3. **补算**：等合成历史补完再提交补算。`factor recalc submit` 的 `--from`、`--to` 必须对齐到偏移（如 `xx:15`），否则会被拒绝；进度看 `factor recalc list --task-id <因子任务ID>`、`factor recalc show --job-id <作业ID>`。
4. **离线核对**：导出、试算、比较都传完整周期：`data rows export --frequency 1h@15m`、`factor local eval --freq 1h@15m`。输入首行 `data_time` 须落在 `xx:15:00Z`（见 7.5 节、第 9 节）。

### 方式 B：控制台

「因子计算 → 因子定义 → 新建」：填 `factor_id` 与名称，把 spec 粘进编辑器（输入时自动校验，显示“编译通过”），
在「试算」里选择目标因子任务、可选几个标的，点「试算」用生产源数据算最近几期并核对数值，最后「保存因子」。
保存后的定义不属于任何因子任务：到「因子计算 → 因子任务」里把它添加到对应任务（选固定或可变，填参数，页面预览成员键和列名）并启用。

### 修改已有因子的定义（动态变更，不改 Go、不重启引擎）

因子定义是 FactorMgr 里的 YAML 数据，引擎每分钟第 45 秒按目录哈希同步；定义哈希变了，下一次同步就会拿到新定义。改定义属于生产写操作，每一步都先告诉用户并等确认。

**先判断要做哪一种**（越靠上越安全）：

| 想做的事 | 做法 |
| --- | --- |
| 多一组参数（如多一个窗口值） | 不改定义：往任务里加一个成员（`AddTaskMember`，或在因子任务文件里加成员后 `factor task apply`），不影响正在跑的成员 |
| 换表达式或算子，且不想中断现有结果 | 新建一个因子（新 `factor_id`，如 `xxx_v2`），任务里加新成员，策略切到新列后再停用旧成员 |
| 原地改表达式、参数范围（`min`/`max`） | 走下面的流程（有一段空窗，会重新预热） |

**限制**（`UpdateFactor` 的服务端校验，违反即拒绝，不会改一半）：

- 只要有一个任务里该因子的成员处于 `enabled`，更新就被拒绝，要求先停用。
- 引用它的任务有已经开始的补算作业（正在运行，或领取过又归还、进度已越过起点）时也拒绝，先 `factor recalc cancel`，改完再重新提交（与切换自定义算子版本同一组前提）。
- 因子已被任务引用时，还要求定义兼容：**不能增删参数、改参数名、调参数顺序、改参数类型、改参数默认值**（成员键依赖默认值），**不能增删、改名、重排输出**。可以改的是表达式本身，以及参数的 `min` / `max`。
- 已有成员的参数值必须仍满足新的范围，否则报“参数不再合法”；新定义让某个成员无法通过校验，整次更新失败。
- 没有被任何任务引用的因子可以随便改（不受上面两条兼容限制）。
- `moox-cli factor task apply` 遇到“已存在但定义不同”只报 `conflict`，`moox-cli factor import --dir` 遇到已存在的因子 ID 直接报“已存在”并整批拒绝（不比较内容），都**不会替换**；改定义必须走 `factor update`。

**流程**（运维机，用户的 `moox.toml`）：

1. **查引用**：`factor show` 的返回里 `usages` 列出全部空间的引用：任务、任务所属的空间（`space_id`）、成员键和状态，确认影响面（引用它的因子任务、策略实例）。

   ```bash
   moox-cli factor show --factor-id upper_shadow
   ```

2. **离线验证新表达式**：按 7.3～7.6 用 `check` 和 `eval` 验证；也可以用 `moox-cli factor validate --spec-file new.yaml --factor-id <因子>` 看服务端编译结果和新的 `definition_hash`。
3. **停用引用它的成员**：对 `usages` 里每个状态为 `enabled` 的成员执行 `factor member disable`。停用期间该成员的结果列不再产出，依赖它的策略实例拿不到这一列（实际表现未逐项验证），所以先告诉用户，并按需先停用相关策略实例。

   ```bash
   moox-cli factor member disable --space-id <空间> --task-id ftask_xxx --member-key upper_shadow__12          # 只预览
   moox-cli factor member disable --space-id <空间> --task-id ftask_xxx --member-key upper_shadow__12 --yes    # 确认后执行
   ```

4. **更新定义**：`factor update` 已内置 Merge（自动读回原定义并保留未给出字段），直接传新 `--spec-file` 即可（无需手工拼完整 JSON）；返回的 `definition_hash` 应与第 2 步一致：
   ```bash
   ./bin/moox-cli factor update --factor-id upper_shadow --spec-file new.yaml
   ```
5. **重新启用成员**（`factor member enable`），等引擎下一次同步（最长约 1 分钟）并预热完成；预热依据回看窗口，长回看的因子要等本地序列重新就绪。启用不会自动补算历史，需要历史因子值时用 `factor recalc submit`。
6. **重新启用依赖它的策略实例**：定义哈希变了，引用它的策略实例要重新启用，不然继续停在旧状态。
7. **验证**：按第 9 节核对定义、引擎同步和数值；确认结果列重新按期产出。
8. **同步配置与库文件**：把改动同步到仓库因子库（或 `local/` 下的因子库）和用户的因子任务文件；库文件与线上定义不一致，下次 `factor task apply` 会报 `conflict`。

**注意**：上线前不确定的改动，先用“新建因子 + 新成员”并行跑一段时间对比，再切换，比原地停用更安全；原地改只适合还没有策略依赖、或能接受空窗的场景。

## 9. 写入后验证

1. **定义**：控制台因子详情（或 `GetFactor`）里的类型、输入列、输出列、回看与 7.3 的 `check` 结果一致。
2. **引擎**：引擎默认每分钟第 45 秒同步目录；成员启用时管理端对齐结果列，实际数据要等目录同步、窗口载入完成、任务检查通过之后产生（因子任务没有阶段，见 `docs/模块/因子.md` 的“生命周期”）。
   控制台「因子计算」总览 / `GetStatus` 里引擎在线、目录一致，`factor_compile_errors_total` 不增长（编译失败只会出现在引擎与管理端的表达式版本不一致时）。
3. **补算**：启用不会自动补算；需要历史因子值时提交补算，在「因子任务」页或 `moox-cli factor recalc list|show` 看任务从排队到完成。
4. **生产数值复核**：取一段时间的源 K 线和结果列，本地 `eval` 后与生产结果比较。须保证输入、成员参数、截面全集与预热长度一致；有填充或历史修正时，原始 Storage 导出不一定等于生产当时的本地窗口。
   时序因子取一两个标的即可；**截面因子必须导出该因子任务在这段时间的全部标的**（不带 `--subject`，或逐个导出后合并），否则本地排名、标准化的样本不同，
   结果必然对不上。源数据要比比较区间提前至少“因子回看”个周期，比较时用 `--start`、`--end` 只比较目标区间。用了 relaxed 窗口（`*_relaxed`、`ema_relaxed`）的因子，值取决于数据从哪一根开始，源数据要从引擎本地的起点（Storage 里该标的的第一根）导出，只提前“回看”根数不够；多成员、全部标的的批量做法见 [strategy-migration.md](strategy-migration.md) 第 9.3 节：

   ```bash
   ./bin/moox-cli data rows export --file ./moox.toml --space-id crypto --dataset-id <源数据集> --subject BTC-USDT --frequency 1m \
     --from <起> --to <止> --columns open,high,low,close,volume,quote_volume --output src.json
   ./bin/moox-cli data rows export --file ./moox.toml --space-id crypto --dataset-id <因子结果数据集> --subject BTC-USDT --frequency 1m \
     --from <起> --to <止> --columns zf_abs_mean --output prod.json
   python3 "$SKILL_ROOT/scripts/factor_py_check.py" rows-to-csv src.json --output src.csv
   python3 "$SKILL_ROOT/scripts/factor_py_check.py" rows-to-csv prod.json --output prod.csv
   # 偏移频率数据集（如 1h@15m）在导出、eval 与 compare 时 --frequency / --freq 均传完整规范写法 1h@15m（输入首行 data_time 须落在 xx:15:00Z）
   ./bin/moox-cli factor local eval --library lib.yaml --factor-id zf_abs_mean --input src.csv --freq 1m --output local.csv
   # 生产复核加 --strict-start（严禁把比较区间前 lookback-1 根当暖机新空放行）；宽松算子另加 --no-warmup-null；股票日线/分时市场在 eval 与 compare 两侧都必须加 --observed-grid
   python3 "$SKILL_ROOT/scripts/factor_py_check.py" compare --expected prod.csv --actual local.csv \
     --freq 1m --lookback 40 --start <比较区间起点> --end <止> --strict-start
   ```

   生产结果只有比较区间内写过的行；源数据提前的部分只用来计算，`--start` 把它们排除在行集合比较之外。

## 10. 现有 11 个因子的转换（参考样例）

生产因子库 `modules/factor/factors/price_volume.yaml` 就是由下列旧因子按本流程转来的，转换时在合成数据上 `compare` 全部通过
（排名类输出按 `--discrete` 比较，并列跳变在 1% 的允许范围内）。

| factor_id | 旧 Python 核心（均为 `min_periods=1`，按 series_tag 分组） | DSL 输出 | lookback（window=20 时；生产按参数上限 120 推导） |
| --- | --- | --- | --- |
| bias | `close / rolling_mean(close, w)` | `close / ts_mean(close, window)` | 20 |
| bias_q | `rolling_rank(close / mean - 1, w)` | `ts_rank(close / ts_mean(close, window) - 1, window)` | 39 |
| cci | `(tp - m) / (0.015 * rolling_mean(abs(tp - m), w))` | 同式，`tp`、`m` 写在 `let` | 39 |
| min_max | `(tp - rolling_min) / (rolling_max - rolling_min) - 0.5` | 同式，`ts_min`/`ts_max` | 20 |
| quote_volume_mean | `rolling_mean(quote_volume, w)` | `ts_mean(quote_volume, window)` | 20 |
| quote_volume_mean_q | `rolling_rank(rolling_mean(quote_volume, w), w)` | `ts_rank(ts_mean(quote_volume, window), window)` | 39 |
| volume_mean_q | `rolling_rank(rolling_mean(volume, w), w)` | `ts_rank(ts_mean(volume, window), window)` | 39 |
| zf_abs_mean | `rolling_rank(rolling_mean(np.where(pct_change(tp) > 0, amp, 0), w), w)` | `ts_rank(ts_mean(where(pct_change(tp) > 0, amp, 0), window), window)` | 40 |
| zf_mean_q | `rolling_rank(rolling_mean((high - low) / open, w), w)` | `ts_rank(ts_mean(amp, window), window)` | 39 |
| zf_std | `rolling_std(np.where(pct_change(close) > 0, amp, -amp), w)` | `ts_std(where(pct_change(close) > 0, amp, -amp), window)` | 21 |
| zscore_abs_mean_q | `rolling_rank(rolling_mean(abs((close - m) / s), w), w)` | `ts_rank(ts_mean(abs((close - m) / s), window), window)` | 58 |

## 11. WorldQuant BRAIN 常用写法对照与等价配方

研究 WorldQuant BRAIN 风格多因子时，绝大多数常用表达式都能直接映射到 MooX 内置算子或简短的 `let` 组合配方；全部 18 条跨类别回归用例与本节全部 YAML 片段的编译校验见 `packages/factorexpr/brain_recipes_test.go`。

### 11.1 常用算子速查对照

| WorldQuant BRAIN | MooX 表达式（DSL） | 口径差异与注意项 |
| --- | --- | --- |
| `rank(x)` / `zscore(x)` / `demean(x)` / `scale(x)` | `cs_rank(x)` / `cs_zscore(x)` / `cs_demean(x)` / `cs_scale(x)` | `cs_rank` 取值 `(0, 1]`（名次 ÷ 有效样本数，并列取平均）；`cs_scale` 为 `x / sum(|x|)`，分母为 0 得 NaN |
| `group_neutralize(x, g)` | `gs_demean(x, g)` 或 `gs_resid(x, g)` | `g` 支持静态行业列（如 `sw_l1`）与动态分桶表达式；全截面有效行数不超过组数（如每组仅 1 个有效样本）时 `gs_resid` 整截面得 NaN、`gs_demean` 仍给 0；若同截面存在其他样本数 ≥ 2 的组，单样本组在 `gs_resid` 中同样为 0 |
| `group_rank(x, g)` / `group_zscore(x, g)` / `group_mean(x, w, g)` | `gs_rank(x, g)` / `gs_zscore(x, g)` / `gs_wmean(x, w, g)`（等权用 `gs_mean(x, g)`） | MooX 另提供 `gs_cumshare`（累计占比）与组间比较 `gx_rank` / `gx_zscore` |
| `vwap` | 加密：`quote_volume / volume`；A 股：`amount / volume` | 成交额列名按市场区分；`volume == 0` 时结果为 NaN |
| `ts_delay(x, k)` / `ts_delta(x, k)` / `returns` | `delay(x, k)` / `delta(x, k)` / `pct_change(close, 1)` | A 股日线须先乘复权因子 `adj_close = close * adj_factor` 再求 `pct_change` / `delta` |
| `ts_mean` / `ts_sum` / `ts_std_dev` / `ts_rank` / `ts_corr` / `ts_covariance` / `ts_decay_linear` | `ts_mean` / `ts_sum` / `ts_std` / `ts_rank` / `ts_corr` / `ts_cov` / `ts_decay_linear` | 均为严格窗口（窗内任一 NaN 即返回 NaN），样本标准差与协方差使用 `ddof=1` |
| `signed_power(x, e)` / `clamp(x, lo, hi)` / `if_else(c, a, b)` | `signed_power(x, e)` / `clip(x, lo, hi)` / `where(c, a, b)` | MooX 比较遇 NaN 返回 NaN，`where(nan, a, b)` 返回 NaN（不是取 `b`） |
| `vector_neut(y, x)` / `regression_neut(y, x)` | `cs_resid(y, x1[, x2 ... x8])` / `gs_resid(y, g[, x1 ... x8])` | 带截距（或每组一截距）联合 OLS 残差，口径对齐 `regression_neut`；BRAIN `vector_neut` 为无截距投影，两者在非去均值输入上存在截距差异 |
| `winsorize(x, std=k)` / `group_winsorize(x, std=k, g)` | `cs_winsorize(x, k)` / `gs_winsorize(x, k, g)` | 内置一等算子，`k` 为 `(0, 100]` 字面量；有效样本 `< 2` 或 `σ = 0` 原样返回 `x`，`x` 或 `g` 为 NaN 输出 NaN |
| `ts_regression(y, x, n, rettype=2/0)` | `ts_reg_beta(y, x, n)` / `ts_reg_resid(y, x, n)` | 内置一等算子（`n ≥ 2`），带截距双遍中心化 OLS；基准序列用 `cs_ref(close, "BTC-USDT")` 提取；自变量窗口逐位相同（`Var(x) == 0`）或含 NaN 返回 NaN |
| `bucket(rank(x), range="0,1,0.2")` | `min(floor(cs_rank(x) * 5), 4)` 或 `clip(ceil(cs_rank(x) * 5 - 1e-9) - 1, 0, 4)` | 见 11.2 边界与小截面均分说明；一个截面最多 1000 个组 |
| `days_from_last_change(x)` | `ts_bars_since(x != delay(x, 1), n)` | 见 11.2 窗口有界与中间缺值说明；可配 `ts_value_when` 取变更当日价格 |
| `trade_when(entry, alpha, exit)` | `ts_last_valid` 状态位 + `ts_value_when` 组合 | 见 11.2，切忌在 `ts_last_valid` 内把退出写成 `nan` |

### 11.2 五类高频等价配方与注意项

#### 1. 截面 / 组内去极值（`cs_winsorize` / `gs_winsorize`）

```yaml
# 截面 3σ 去极值 + 标准化（优先直接使用一等算子 cs_winsorize）
output: cs_zscore(cs_winsorize(x, 3))
```

```yaml
# 组内 3σ 去极值 + 标准化（支持静态行业列 sw_l1 或动态分桶表达式）
output: gs_zscore(gs_winsorize(x, 3, sw_l1), sw_l1)
```

- **注意项**：`cs_winsorize(x, k)` 与 `gs_winsorize(x, k, g)` 的 `k` 只收 `(0, 100]` 的字面量（不可传参数），有效样本少于 2 或 `σ == 0` 时原样保留有效 `x`，`x` 或 `g` 为 `nan` 输出 `nan`，截面超过 1000 组（`gs_too_many_groups`）整截面返回 `nan`。由样本标准差上界性质，组内有效样本数 `≤ 10` 时最大 z 分数严格小于 3（`(n-1)/sqrt(n) < 3`），3σ 截断不会触发，需从 11 个样本起才可能截断离群值。

#### 2. 双序列滚动回归 Beta 与特质残差（`ts_reg_beta` / `ts_reg_resid`）

```yaml
let:
  ret: pct_change(close, 1)
  mkt: pct_change(cs_ref(close, "BTC-USDT"), 1)
outputs:
  beta: ts_reg_beta(ret, mkt, 20)
  resid: ts_reg_resid(ret, mkt, 20)
```

- **注意项**：`ts_reg_beta(y, x, n)` 与 `ts_reg_resid(y, x, n)` 均采用中心化双遍精确求和（残差按 `(y_t - mean(y)) - beta * (x_t - mean(x))` 计算，避免大均值小方差与大截距相消），窗口 `n ≥ 2` 支持整数参数；当窗口内自变量 `mkt` **逐位相同**（如价格不变导致收益全为 0，`Var(x) == 0`）或任一序列含 NaN 时自动返回 NaN，而当因变量 `y` 为常数且 `x` 非退化时斜率与残差精确为 `0`。若输入存在浮点舍入导致的近似常数（例如复利固定涨 1% 产生的 `1e-16` 级尾差），`Var(x)` 非严格为 0 仍会除出极大斜率，可按需加方差下限保护（例如 `where(ts_var(mkt, 20) > 1e-12, ts_reg_beta(ret, mkt, 20), nan)`）。使用 `cs_ref` 时因子升级为截面因子，`cross_section_points` 会按滚动窗口长度累加（上例为 21），建议设 `allow_partial_universe: true`。

#### 3. 动态分桶（`bucket(rank(x))`）

```yaml
let:
  lev: fin_total_liabilities / fin_total_assets
  # 5 分桶（编号 0..4）；必须用 min(..., 4) 拦截唯一最高名次 cs_rank == 1.0 落入桶 5
  # 如需“行业 × 杠杆”联合分桶，可改写为 ind_lev: sw_l1 * 10 + lev_bucket 并传入 gs_demean（总组数须 ≤ 1000）
  lev_bucket: min(floor(cs_rank(lev) * 5), 4)
output: gs_demean(cs_rank(delta(fin_operating_profit_ttm / fin_revenue_ttm, 20)), lev_bucket)
```

- **注意项**：`cs_rank(x)` 取值范围是 `[1/m, 1.0]`；最高名次无并列时精确等于 `1.0`，直接写 `floor(cs_rank(x) * n)` 会溢出到第 `n` 号桶，因此必须套 `min(..., n - 1)`。`floor` 写法简洁，但在小截面上最低桶偏少、最高桶偏多（例如 5 只标的时 5 桶人数为 `[0, 1, 1, 1, 2]`）；若小截面希望每桶人数尽量均分（标的数为 `n` 的整数倍时严格等分），优先使用 `clip(ceil(cs_rank(x) * n - 1e-9) - 1, 0, n - 1)`。

#### 4. 距上次变更根数（`days_from_last_change`）

```yaml
let:
  adj_close: close * adj_factor
  # 先短窗前向填充偶发单日缺值，避免“旧值 → NaN → 新值”跨缺口时漏判变更
  period: ts_last_valid(fin_report_period, 5)
  changed: period != delay(period, 1)
  days_since: ts_bars_since(changed, 60)
  px_at_change: ts_value_when(changed, adj_close, 60)
outputs:
  days_since: days_since
  report_drift: adj_close / px_at_change - 1
```

- **注意项**：MooX 因子引擎无跨窗口隐藏状态，`ts_bars_since` / `ts_value_when` 必须显式给出有限回看窗口 `n`（最大 100000）。变更当根返回 `0`，距今超过 `n - 1` 根（窗口内无变更事件）返回 `NaN`；若需把无事件视为上限值，外层再套 `fill_nan(days_since, 60)`。由于 `x` 或 `delay(x, 1)` 为 NaN 时 `!=` 结果为 NaN（`ts_bars_since` 不计为真），若原始字段出现「旧值 → NaN → 新值」会漏掉此次变更（套 `fill_nan(..., 60)` 还会被误判为“长期未变”），因此建议先用 `ts_last_valid(fin_report_period, 5)` 填补连续不超过 4 根的缺失再做 `!= delay(..., 1)` 比较（窗口按实际可能的最大连续缺根数加 1 选取）。

#### 5. 条件入场、持有与退出（`trade_when(entry, alpha, exit)`）

```yaml
let:
  adj_close: close * adj_factor
  ret5: pct_change(adj_close, 5)
  vol_ratio: volume / ts_mean(volume, 10)
  alpha: -ret5
  # 1) 把未知（NaN）条件显式归为假，防止暖机或偶发缺值污染事件流
  entry_ok: fill_nan(where(vol_ratio > 1.5, 1, 0), 0) == 1 and not is_nan(alpha)
  exit_ok: fill_nan(where(ret5 > 0.08, 1, 0), 0) == 1
  # 2) 用独立状态事件位（退出=0、入场=1、其余=nan）记录最近一次事件；退出写在外层故优先于入场
  active: fill_nan(ts_last_valid(where(exit_ok, 0, where(entry_ok, 1, nan)), 20), 0)
  held_alpha: ts_value_when(entry_ok, alpha, 20)
output: where(active == 1, held_alpha, nan)
```

- **关键防坑**：**绝对不能**写成 `ts_last_valid(where(exit_ok, nan, where(entry_ok, alpha, nan)), 20)`——因为 `ts_last_valid` 会跳过 `nan`，退出当天写入的 `nan` 会被当成“无事件”，继续沿用退出前的旧 `alpha`！采用“状态位 `active` + 最近入场值 `held_alpha` 共用同一窗口 `n`”后，退出事件立即把状态位置 `0` 并在窗口内持续清空信号，超过 `n` 根无新入场时自动过期为 `nan`。
- **与 BRAIN 语义的一处口径差异**：上例把 `not is_nan(alpha)` 放进 `entry_ok`，表示“入场条件满足但 `alpha` 本身为 `nan` 时忽略本次入场、维持既有持仓”；若需要完全贴合 BRAIN“入场触发且 `alpha` 为 `nan` 时用 `nan` 覆盖并清空旧持仓”的语义，先定义 `entry_raw: fill_nan(where(vol_ratio > 1.5, 1, 0), 0) == 1`（必须同样把 NaN 归为假，否则 MooX 三值逻辑下 `true or nan` 仍为 `nan`，会在缺失日吞掉退出事件），再把 `entry_ok` 写为 `entry_raw and not is_nan(alpha)`、`exit_ok` 写为 `fill_nan(where(ret5 > 0.08, 1, 0), 0) == 1 or (entry_raw and is_nan(alpha))`。

### 11.3 明确不在范围内的项

| 类别 | BRAIN 典型字段/算子 | 不在范围内的原因与 MooX 替代路径 |
| --- | --- | --- |
| 期权隐含波动率（IV） | `implied_volatility_call_30`、`implied_volatility_put_30` | 当前无期权数据源；待确定期权市场为主战场后按需独立接入 |
| 社交媒体 / 新闻情绪 | `scl12_*`、`nws_*` | 当前无社媒/舆情数据源；A 股公告事件已通过采集层关键词分组聚合为 `notice_count`、`notice_g1`～`notice_g4` |
| 融券 / 借券成本 | `short_interest`、`borrow_fee` | 当前无融券与借券数据源；加密永续资金费率已直接提供 `funding_rate` 附加字段 |
| 毛利率 / 营业成本 | `gross_profit / revenue` | 当前 A 股财务采集科目不含营业成本与毛利，改用营业利润率 `fin_operating_profit_ttm / fin_revenue_ttm` 替代 |
| 三维嵌套数组算子 | `vec_avg`、`vec_sum`、`vec_max`、`vec_stddev` | MooX 保持二维标量列架构，不支持单元格内嵌数组；事件型多记录数据统一在采集层聚合为标量列 |
| 跨期状态换手截断 | `hump(x, h)` | MooX 因子层保持无跨期状态纯函数；换手抑制由策略层 `buffer` / `hold` / `holding`（及回放 `rebalance_threshold`）与交易层 `rebalance_threshold_mode` / `rebalance_threshold_ratio` 承接 |

## 自定义算子（`udf.`）

DSL 写不出来的那一步算法（递归滤波、带分支与迭代的状态更新等），可以用 Rust 写成自定义算子，在表达式里写成 `udf.<名称>(<序列输入>..., <参数>...)`。
它是时序算子，可以和内置算子任意组合（输入是任意数值表达式，截面写在外层，例如 `cs_rank(udf.xxx(...))`）。
编写、发布、切换版本的完整流程见 [`udf.md`](udf.md)；`moox-cli factor functions` 与控制台的函数参考会列出已启用的自定义算子（类别 `timeseries`，签名带 `udf.` 前缀）。
