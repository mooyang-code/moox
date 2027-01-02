# 全市场采集运维指南（Collector）

本指南覆盖 MooX 行情采集（`collector` 与 `collector-stream`）的全市场配置与日常运维：4 大市场接入（`crypto`、`stockcn`、`stockhk`、`stockus`）、采集方式切换（`stream`/`scf`/`local`）、K 线合成、SCF 云函数与代码包、采集计划对账/暂停/重登、标的同步与排除、下架登记、以及东方财富限流与冷却守则。

> A 股日线与 1h 附加字段（后复权因子、财务、申万行业、资金流、公告等）的专项接入步骤另见 [`ashare-daily.md`](ashare-daily.md)；SCF 私有网络与跨地域配置另见 [`private-network.md`](private-network.md)。

---

## 1. 四大市场与内置采集架构

| 空间 (`--space-id`) | 市场与默认采集方式 | 数据源与周期 | 标的标签与定时同步 | 关键特性 |
| --- | --- | --- | --- | --- |
| `crypto` | 默认 `stream`（WS 推送 + 本地执行端补采） | Binance / OKX 现货与永续（`1m`～`1mo`，`stream` 上限 `1d`）；币安永续支持 `funding_rate`/`funding_count`（`fill=zero`），Binance / OKX 永续均支持 `premium_index`/`mark_basis` 以及 `open_interest`/`oi_value`/`ls_account_ratio`/`top_ls_account_ratio`/`top_ls_position_ratio`（`fill=prev`），全部适用 `5m`/`15m`/`30m`/`1h`/`1d`（`1m` 不支持）；内置任务“Binance 合约 K 线 1h（含资金费率）”`dasftksvjhj2jom4vho0` 随 `setup start-space` 启用 | 币安/OKX 现货与永续自动标签；每小时经出口代理同步，推送侧疑似下架立即触发；自动过滤 OKX 上线/连续交易未到期的 `preopen` 新币与币安现货 `PRE_MARKET` 盘前交易对 | 可在 `moox.toml` `[scf_plan]` 配境外公网地域（如首尔、东京）加速首次接入的历史补齐；选了 `funding_rate`/`funding_count` 拒绝 `ingest=scf`；选了 `premium_index`/`mark_basis` 拒绝 `ingest=stream`；选了持仓量/多空比（`open_interest` 等 5 列）仅支持 `ingest=local`（币安 REST 限近 30 天、OKX 限约 1440 根，长历史靠持续实时采集 + 归档沉淀）；`collector-stream` 在 `H+55m` / `H+23h55m` 复核资金费率与结算次数差异并自动触发 `funding_fix` 强制补采。 |
| `stockcn` | 默认 `scf`（腾讯云函数） | 路由多源（1m/5m/1h/1d）；1d 支持 118 个附加字段，1h 仅支持后复权因子 `adj_factor`（详见 [`ashare-daily.md`](ashare-daily.md)） | `cn_hs300`（08:40）、`cn_a_share`（每小时 :23）、`cn_a_sh_sz`（每小时 :27）；标的属性每日 08:10 刷新；交易状态 09:05 / 12:05 腾讯快照检测 | A 股日线在交易日 D+1 的北京时间 08:00 到期采集；内嵌 5m 默认启动，1d/1h 需手动启用。 |
| `stockhk` | 默认 `scf` | 仅支持 `5m`；实时与 16:15 重取用东方财富（主）+ 腾讯分时（备）；补历史/缺口用通达信 MAC（延迟 60m，回看 3 年，受 300d 保留期限制补齐 299 天）→ 东方财富 → 腾讯 | `hk_hsi`（恒生指数成分，香港时间 08:20 同步）；交易状态 09:05 / 12:05 检测 | 固定每函数 25 只（约 4 函数）；允许迟到 30s；每个交易日 16:15 自动提交当天整天 `close_refetch` 强制重取修正 16:00 收市竞价与备源近似行。 |
| `stockus` | 默认 `scf`（极速体验 `express_mode = true` 为 `local`） | 仅支持 `5m`；标准部署走 CNBC（`stockus_cnbc_http`，1M 合成 5m，估算额，回看 300 天）；单机极速体验经 `MOOX_MARKET_CONFIG_DIR` 覆盖走新浪美股（`stockus_sina_http`，原始不复权 + 原生美元成交额，单页 1023 根、声明回看 16 天）；数据集按 `(dataset_id, series_tag)` 持久化锁死首个 `source_id`，严禁两源混写 | `us_spx`（标普 500，datahub + 东方财富 `push2`/`push2test` 对交易所）与 `us_ndx`（纳斯达克 100），交易日纽约时间 08:00 同步；交易状态 09:05 检测 | 标准部署每函数 50 只（标普 500 共 11 函数）、允许迟到 30s；极速体验本地拉取允许迟到 90s、单次超时 10s；收市后 20 分钟（纽约 16:20 / 半日市 13:20）自动提交 `close_refetch` 整天重取。 |

### 启用港股（`stockhk`）或美股（`stockus`）

`config init` 有可用的 VPC 入口主机时已生成 `stockus`（与 `stockcn` 同地域）；交易机是带 VPC 的云服务器时已生成 `stockhk`（定时函数放交易机所在地域、经交易机私网接入，补采放存储机地域）。
先看 `moox.toml` 的 `[[scf_plan.spaces]]`：已有对应空间就直接跳到第 3 步启动，**不要再追加同名空间**（`space_id` 重复会被校验拒绝）。

1. 只有缺少的空间才手工追加（数组表不能用 `config set`，直接编辑 `moox.toml`）。典型情况是交易机是轻量服务器、没生成 `stockhk`，此时让港股与 A 股共用存储机所在的 VPC 地域：
   ```toml
   [[scf_plan.spaces]]
   space_id = "stockhk"
   [scf_plan.spaces.markets]
   equity = ["ap-nanjing"]
   ```
2. 追加了空间才需要重新部署控制机 Collector（避开美股交易时段与北京时间 08:00–08:10）：
   ```bash
   ./bin/moox-cli setup deploy --file ./moox.toml --host control --component collector
   ```
3. 启动空间（自动同步标签、启用任务、创建云函数、导入因子任务与默认模拟盘示例策略）：
   ```bash
   ./bin/moox-cli setup start-space --file ./moox.toml --space-id stockhk
   ./bin/moox-cli setup start-space --file ./moox.toml --space-id stockus
   ```
   > 如需采集纳斯达克 100（默认任务绑 `us_spx`），另外建任务并指定 `--tag-id us_ndx`。
4. 验收：开盘后看 `./bin/moox-cli monitor health --space-id stockus` 与首个交易日收市后的整天重取 `./bin/moox-cli collector kline backfill-list --space-id stockus --source close_refetch`。

撤掉某个 SCF 空间时顺序**不能反**：先停用并删除该空间全部采集任务 → 等待计划撤掉定时器 → `./bin/moox-cli collector function delete --space-id <空间> --prefix <前缀> --yes` 删云上函数 → 最后再从 `moox.toml` 移除该空间段并重部署 Collector。

---

## 2. 采集任务管理与约束

```bash
# 查看可用数据类型、频率、基础字段与附加字段
./bin/moox-cli collector data-type list

# 列出 / 查看采集任务及结果清单
./bin/moox-cli collector task list --space-id crypto
./bin/moox-cli collector task show --space-id crypto --task-id <任务ID>
./bin/moox-cli collector task inventory --space-id crypto

# 创建 K 线采集任务（--output-field 会替换默认字段，选附加字段时须连基础字段一起列全；
# 币安永续 5m/15m/30m/1h/1d 均可选 funding_rate、funding_count，须走 stream/local 且拒绝 ingest=scf）
./bin/moox-cli collector task create --space-id crypto \
  --name "币安永续15m含资金费" --tag-id binance_swap --frequency 15m \
  --output-field open --output-field high --output-field low --output-field close \
  --output-field volume --output-field quote_volume --output-field trade_num \
  --output-field funding_rate --output-field funding_count

# 修改采集任务（内置 Merge 保留已有参数；停用或改输出字段/公告分组时默认预览，需 --yes；
# --notice-groups 支持简写 "组1关键词A|关键词B,组2" 或二维 JSON 数组 '[["业绩预告"],["减持"]]'，最终按 [][]string 发送）
./bin/moox-cli collector task update --space-id stockcn --task-id <任务ID> --enabled=true
./bin/moox-cli collector task update --space-id stockcn --task-id <任务ID> \
  --notice-groups '[["业绩预告"],["减持"]]' --yes

# 停用 / 删除采集任务（默认预览，--yes 执行；删除孤立采集结果用 delete-result）
./bin/moox-cli collector task disable --space-id crypto --task-id <任务ID> --yes
./bin/moox-cli collector task delete --space-id crypto --task-id <任务ID> --yes
./bin/moox-cli collector task delete-result --space-id crypto --dataset-id <数据集ID> --yes
```

核心硬约束：
- **一任务一结果**：同一结果数据集只由一条采集任务写入；若仍有启用的下游 `kline_resample` 合成任务引用该任务，删除会被拒绝（须先停/删合成任务）。
- **直采拒绝 K 线偏移**：带 `@` 的偏移频率（如 `1h@15m`）只能由 K 线合成产出，直采任务填 `@` 直接报错。
- **资金费适用范围与执行端**：`funding_rate` 与 `funding_count` 仅支持币安永续的 `5m`/`15m`/`30m`/`1h`/`1d`（`1m` 不支持），结算只计入从结算整点开始的那一根短周期 K 线；任务校验拒绝选了任一资金费字段且 `ingest=scf`，且带资金费字段的补历史固定走本地执行端。
- **永续溢价指数与标记基差（`premium_index`、`mark_basis`）**：Binance 与 OKX 永续均支持（`5m`/`15m`/`30m`/`1h`/`1d`，`fill=prev`，现货不支持）。两者为无量纲比率（正值表示溢价、负值表示贴水）：币安 `premium_index` 直采 `/fapi/v1/premiumIndexKlines` 收盘值、`mark_basis` 由 `/fapi/v1/markPriceKlines` 派生 `(close - mark_close) / mark_close`；OKX 两者均经 `FieldDeriver` 派生（`mark-price-candles` 与 `index-candles`，单页 100 根；`history-index-candles` 官方 10 次/2s 限至 1 req/s，`okx-swap` 默认 `not_before_ms: 5500`、`lateness_s: 25`，单进程 8 req/s 支持默认 50 标的，全量 OKX 永续 `local` 任务需调大 `allowed_lateness_seconds` 至 50～60s）。**任务校验与 `ingest-mode set` 均拒绝 `ingest=stream`**（WS 推送不调 REST 附加字段来源）：单选需传 `--ingest local` 或 `--ingest scf`；与资金费同选须传 `--ingest local`。
- **永续持仓量与多空比（`open_interest`、`oi_value`、`ls_account_ratio`、`top_ls_account_ratio`、`top_ls_position_ratio`）**：Binance 与 OKX 永续均支持（`5m`/`15m`/`30m`/`1h`/`1d`，`fill=prev`，现货不支持）。币安走 `/futures/data/*`（`openInterestHist` 一次同时取 `open_interest`/`oi_value`，按收盘时刻 `bar_end` 对齐与 500 根精确子窗分页，进程内独立 350ms 共享限速满足 1000 次/5 分钟，**公开 REST 仅留近 30 天**，更早补采自动截断留空不报错；启用前须在生产出口实测收盘后首次发布延迟与是否改值）；OKX 走 `/api/v5/rubik/stat/contracts/*`（`open_interest` 取基础币 `oiCcy`，日线用 `1Dutc`，持仓量 2 req/s、三多空比 1.8 req/s 独立限速，**保留最近约 1440 根**，且强制**收盘后 4 分钟定稿等待**，未填 `allowed_lateness_seconds` 默认 480 秒、显式不得低于 270 秒）。**仅支持 `--ingest local`**（同时拒绝 `stream` 与 `scf`，日常补采与首次历史补齐均固定走 `local`，本地执行端不截断 60 秒且同刻普通 K 线先于 OI 执行）；**币安选此 5 列必须显式填写 `allowed_lateness_seconds`**（默认仅 20 秒、有效预算 ~5 秒仅够约 15 次请求，按 `≥ 标的数 × 所选端点数 × 0.35s + 20s` 计算；300 标的 × 4 端点 ≈ 440s > 5m 周期，大标签全选请用 `1h`/`1d` 并设 `≥ 540s`），且同一交易所大标签避免同时直采多个叠加周期（整点串行会超窗，粗周期优先用 `kline_resample` 合成），长历史须靠持续实时积累 + Archive 归档沉淀。
- **输出字段只能减少，不能新增**：`collector task update --output-fields` 禁止新增列（避免下游因子任务列不匹配）；要新增附加字段须新建采集任务和对应因子任务。
- **公告分组 `notice_groups`**：最多 4 组，规范 JSON ≤400 字节；同一空间内最多只允许一条任务配置 `notice_groups`（含停用任务）；修改后下一轮对账自动下发，**历史数据不会自动重算**，须手工 `collector kline backfill --force` 重拉。
- **删除任务后不能再补采**其历史结果数据集（路由随任务消失）。

---

## 3. 采集方式切换（`stream` / `scf` / `local`）

采集方式记在每条 K 线任务上，不在 `moox.toml` 中配置：
- `stream`：由交易机 `collector-stream` 接收交易所 WS 收盘推送，补采走同进程本地执行端（仅支持 ≤`1d`，不允许 `1w`/`1mo`；默认截止 1m 5s、1h 8s）。
- `scf`：由腾讯云 SCF 定时函数拉取 REST，补采走 SCF 补采函数。
- `local`：由 `collector-stream` 进程本地定时拉取 REST 并执行补采。

```bash
# 查看各任务当前采集方式、交接进度与 collector-stream 心跳状态
./bin/moox-cli collector ingest-mode get --space-id crypto

# 切换整个空间（或通过 --dataset-id 指定单个数据集）的采集方式（不带 --yes 先预览，确认后加 --yes 执行，建议在分钟第 20～40 秒执行）
./bin/moox-cli collector ingest-mode set --space-id crypto --ingest scf --yes
./bin/moox-cli collector ingest-mode set --space-id crypto --dataset-id <数据集ID> --ingest stream --yes
```

交接机制与故障降级：
- 切换后下一轮对账自动选定未来生效周期 P（至少提前 3 分钟）：P 之前旧执行端写、P 起新执行端写，并在旧窗口过期 5 秒后自动切换数据集的 `allowed_lateness_seconds`。
- **切到 `stream` / `local` 要求 `collector-stream` 在线**，**切到 `stream` 拒绝 `1w`/`1mo` 及选了 `premium_index`/`mark_basis`/持仓量与多空比的任务**，**切到 `scf` 拒绝选了 `funding_rate`/`funding_count` 或持仓量与多空比的任务**；若 `collector-stream` 失联（心跳超时 180s 触发 `attention:collector:stream_heartbeat_lost`），先执行 `ingest-mode set --space-id <空间> --ingest scf` 预览，确认后加 `--yes` 紧急切回 SCF（此时无需等待失联的 `collector-stream` 确认即可放行交接；带资金费或持仓量/多空比的任务无法切回 SCF）。

---

## 4. K 线合成（Resample）

由细粒度源 K 线实时及历史合成粗粒度目标 K 线（如 `1m` → `5m`/`15m`/`1h`，或带偏移的 `15m` → `1h@15m`、`1h@15m` → `4h@15m`）。

- **偏移周期写法与校验**：目标频率支持 `<周期>@<偏移>`（如 `1h@15m`、`4h@2h`，整小时写 `h`、偏移为 0 省略 `@`、仅限 `epoch_utc` 日内周期，`1d` 及以上和 `session` 交易时段市场不支持偏移；直采任务填 `@` 会被拒绝）。目标的每个桶边界必须都是源的桶边界：**`目标周期 % 源周期 == 0` 且 `(目标偏移 − 源偏移) % 源周期 == 0`**（如 `5m`/`15m` → `1h@15m` 允许，`30m` → `1h@15m` 被拒）。
- **规则表附加字段传播（`funding_rate`、`funding_count`、`premium_index`、`mark_basis`、`open_interest`、`oi_value`、`ls_account_ratio`、`top_ls_account_ratio`、`top_ls_position_ratio`）**：合成只传播声明式规则表（`StandardFieldRules`）里已登记的列，当前支持 **`funding_rate`**、**`funding_count`**（`fill=zero`）与 **`premium_index`**、**`mark_basis`** 及 **持仓量/多空比 5 列**（`fill=prev`；其余不在规则表中的附加字段如财务、行业列仍不参与合成）：
  - `funding_rate` 采用 `sum_all_present`（`ReduceSumAllPresent`，可为负），`funding_count` 采用 `sum_int`（`ReduceSumInt`，整型求和）；常规 OHLCV 按桶主窗口 `[start, start + P)` 聚合，资金费两列均按**同序号整点桶平移窗口** `[start − Δ, start − Δ + P)`（`Δ = 目标偏移 − 源偏移`）求和（例如 `15m → 1h@15m` 的 `08:15`～`09:15` 那根取 `08:00`～`09:00` 四根 15m 之和，即 `08:00` 的结算）；
  - `premium_index`、`mark_basis` 与持仓量/多空比 5 列均采用 `last`（`ReduceLast`，不走平移窗口；其中持仓量/多空比 5 列要求非负），取主桶最后一根的收盘快照；最后一根缺值时对应列置空，其余列照常写入，建目标数据集时自动复制源列的 `fill=prev` 属性；
  - 平移窗口内缺少任意一根源行（含确认缺失 `SourceAbsence`）时对应资金费列置空，其余列照常写入；源数据集在 `[from, to)` 补写（如 `funding_fix` 资金费更正）且 `Δ > 0` 时，合成补写跟随区间自动扩至 `[from, to + Δ)`。
- **历史深度受源保留期限制**：合成目标不单独做源站补历史，由源数据集历史补齐与补写事件联动重算，最早可合成时间不早于源数据集在 Storage 的保留期（默认 `1m`/`5m` 35 天、`15m` 105 天、`1h` 420 天）。需要长历史偏移小时线时，先在 `moox.toml` 调长该空间源基础周期（如 `15m` 或 `5m`）的保留期、`setup deploy --host storage` 部署生效后再启用源任务；`collector resample preview` 会返回 `bars_per_day` 与按源保留期推算的 `earliest_resample_at` 提示。

```bash
# 1. 预览源任务与目标频率是否可行（含偏移校验、可合成字段及 bars_per_day / earliest_resample_at）
./bin/moox-cli collector resample preview --space-id crypto \
  --source-task-id <15m含资金费源任务ID> --target-frequency 1h@15m

# 2. 创建偏移合成任务（不传 --output-field 时输出源数据集的全部可合成列，含 funding_rate）
./bin/moox-cli collector task create --space-id crypto \
  --name "永续1h偏移15分" --source-task-id <15m含资金费源任务ID> --frequency 1h@15m

# 3. 提交历史合成作业（时间左闭右开，可选 --subjects 指定标的）
./bin/moox-cli collector resample backfill --space-id crypto \
  --task-id <合成任务ID> --from 2026-11-01T00:15:00Z --to 2026-12-01T00:15:00Z

# 4. 查看或取消合成作业
./bin/moox-cli collector resample jobs --space-id crypto --task-id <合成任务ID>
./bin/moox-cli collector resample show --space-id crypto --job-id <作业ID>
./bin/moox-cli collector resample cancel --space-id crypto --job-id <作业ID>
```

### 4.1 带偏移的 K 线：从零建到能用

用户要“每小时第 15 分开始的 1h 线”“从 02:00 起算的 4h 线”这类 K 线时，按下面的顺序做。偏移 K 线只能由合成产出：先有短周期直采，再合成偏移目标，最后在它上面建因子任务和策略。

**能不能做（先判断，做不了就直接告诉用户）**

| 条件 | 规则 |
| --- | --- |
| 市场 | 只支持 24 小时连续市场（`epoch_utc`，即 `crypto`）。A 股、港股、美股等交易时段市场一律不支持偏移 |
| 周期 | 只支持日内周期，`0 < 偏移 < 周期`、整分钟；`1d`、`1w`、`1mo` 不支持偏移。日线偏移（如按北京时间切日的 `1d@16h`）暂不支持：目前没有需求，而日线在多个模块有按 UTC 自然日的专门处理，放开要逐处核对（见 `docs/模块/采集.md` 第 7 节） |
| 写法 | `<周期>@<偏移>`，整小时写 `h`：`1h@15m`、`4h@2h`、`4h@15m`。`4h@120m` 会被规范成 `4h@2h`，`1h@0m` 会被规范成 `1h` |
| 源周期 | 目标的每个边界都必须是源的边界：`目标周期 % 源周期 == 0` 且 `(目标偏移 − 源偏移) % 源周期 == 0` |
| 后续要建因子任务 | 因子本地存储只支持 7 种基础周期（`1m`、`5m`、`15m`、`30m`、`1h`、`4h`、`1d`），其中能带偏移的只有 `5m`、`15m`、`30m`、`1h`、`4h`。所以 `2h@30m`、`45m@15m` 这类能合成，但不能建因子任务 |

**选源周期**（`1h@<N>m` 为例）：

| 偏移 N | 源直采周期 | 说明 |
| --- | --- | --- |
| 15 的倍数（15、30、45） | `15m` | 首选；偏移 30 也可用 `30m`，根数更少，同样能选 `funding_rate` / `funding_count` |
| 5 的倍数（如 10、20） | `5m` | |
| 其他（如 7） | `1m` | `1m` 不能选 `funding_rate` / `funding_count`，这种偏移拿不到资金费字段 |

`4h@<N>m` 可以直接从上表的源合成，也可以逐级从 `1h@<N>m` 合成（`1h@15m → 4h@15m`）；`4h@2h` 这类整小时偏移用 `1h` 作源即可。`30m → 1h@15m`、`1h → 4h@15m` 会被拒绝。

**步骤**

```bash
# 0. 先查有没有现成的源任务（同标签、同周期、需要的话已勾 funding_rate）
./bin/moox-cli collector task list --space-id crypto

# 1. 没有就先调长源周期的保留期，部署存储机生效后，再建源直采任务。合成的历史不会早于源在 Storage 的保留期
#    （默认 1m/5m 35 天、15m 105 天）。保留期配置键只写基础周期（如 15m），不能写 @。
#    补历史的深度在源任务首次接入时按当时线上生效的保留期定下（另受 history_seed.max_depth 默认 365 天封顶），
#    之后再调长保留期不会自动补更早的历史，所以必须先部署存储机、再建源任务。
./bin/moox-cli config set storage_retention.defaults.15m=420d --yes   # 先不带 --yes 预览；按空间单独设置见 config-access.md
./bin/moox-cli setup deploy --host storage                             # 让新保留期在线上生效
./bin/moox-cli collector task create --space-id crypto --name "永续15m含资金费" \
  --tag-id binance_swap --frequency 15m --output-field <基础字段…> --output-field funding_rate
#    （输出字段与采集方式的写法见第 2 节；带 funding_rate 的任务只能是 stream 或 local）

# 2. 预览：核对偏移是否合法、可合成字段、bars_per_day 与 earliest_resample_at（最早能合成到哪天）
./bin/moox-cli collector resample preview --space-id crypto \
  --source-task-id <源任务ID> --target-frequency 1h@15m

# 3. 建合成任务：不带 --tag-id（标的跟源走）；不给 --output-field 就输出全部可合成列，含 funding_rate
./bin/moox-cli collector task create --space-id crypto --name "永续1h偏移15分" \
  --source-task-id <源任务ID> --frequency 1h@15m

# 4. 等合成任务就绪（准备定时器每分钟建目标数据集），看历史是否在跟随合成
./bin/moox-cli collector task list --space-id crypto              # 记下合成任务的结果数据集 ID
./bin/moox-cli collector history-seed list --space-id crypto --only-running
./bin/moox-cli collector resample jobs --space-id crypto --task-id <合成任务ID>

# 5. 抽查结果（等 resample jobs 有作业完成，或至少过了一根偏移 K 线的收盘，否则可能查不到行）：
#    --interval 写完整偏移周期；按标签查时会同时匹配直采和合成任务
./bin/moox-cli data kline get --space-id crypto --tag-id binance_swap --interval 1h@15m --symbol BTC-USDT \
  --columns open,high,low,close,volume,funding_rate
```

- **历史怎么来**：源数据集有历史补齐记录时，合成任务就绪后会自动跟随合成，不用手动提交：源还在补时，等源的放行段补完提交一个放行段作业，源全部补完再提交一个全量作业；源早已补完时就绪后直接提交全量作业。所以源补齐期间 `resample jobs` 是空的，属于正常，不要因此去手动补。只有源没有补齐记录，或者要重算某一段时，才用 `collector resample backfill`（时间左闭右开、按目标桶对齐，单个作业最多 10080 个桶，超过就分段提交）。
- **数据时间**：`data_time` 是桶的开盘时刻，`1h@15m` 的 K 线落在 `00:15`、`01:15`…`23:15`。查询或补算的 `--from`、`--to` 也要对齐到 `xx:15`。
- **资金费**：偏移 K 线的 `funding_rate` 与 `funding_count` 均取同序号整点桶，即 `08:15～09:15` 那根取 `08:00` 的结算。源 K 线有确认缺失时对应列为空，不伪造 0。资金费更正会沿着源补写自动重算偏移 K 线，无需手工处理。

**接着建因子任务与策略**

- **因子任务**：因子任务文件里 `source_dataset_id` 写合成任务的结果数据集，`frequency` 写完整偏移周期（如 `1h@15m`），其余同 [`factor-dsl.md`](factor-dsl.md) 方式 A。补算（`factor recalc submit`）的 `--from`、`--to` 要对齐到偏移（`xx:15`），否则拒绝。离线核对时 `data rows export --frequency 1h@15m`、`factor local eval --freq 1h@15m`，输入首行 `data_time` 须落在 `xx:15:00Z`。
- **策略**：DSL 写 `bar: 1h@15m`，绑定的因子任务必须是同一偏移周期，`1h` 与 `1h@15m` 周期相同但偏移不同，会拒绝启用。`holding.anchor` 等锚点要落在 `xx:15`，详见 [`strategy-dsl.md`](strategy-dsl.md)。
- **其他模块**：K 线新鲜度监控、补采避让（`--avoid 1h@15m`）、归档都识别偏移周期。归档目录名把 `@` 换成 `-`，例如 `1h-15m`。

---

## 5. 采集计划、历史补齐与 K 线检查/补采

### 5.1 采集计划控制（`fetch-plan`）

```bash
# 查看空间整体健康、巡检水位、缺口、历史补齐与计划变更进度
./bin/moox-cli collector status --space-id crypto
./bin/moox-cli collector fetch-plan show --space-id crypto

# 改完任务或排除标的后，立即触发一轮对账（不必等 1 分钟周期）
./bin/moox-cli collector fetch-plan trigger --space-id crypto

# 手工暂停 / 恢复空间采集（停用全部 SCF 定时器、停止对账与补采，重启后仍保持）
./bin/moox-cli collector fetch-plan pause --space-id stockcn --yes
./bin/moox-cli collector fetch-plan resume --space-id stockcn

# Storage 数据整体清空后，让采集计划重新向 Storage 登记序列快照并重置补采与历史补齐
./bin/moox-cli collector fetch-plan reregister --space-id crypto --yes
```

> **重要踩坑（手工暂停与系统恢复追赶冲突）**：如果某个空间通过 `collector fetch-plan pause` 手工暂停了，且该空间上还有**启用的因子任务**，那么后续执行 `moox-cli system resume` 时，这些因子任务会因为源数据缺失而永远追不平，卡住整个策略与 Trade 放行！必须先停用该空间的因子任务（`factor task disable --yes`），待系统放行后再重新启用。

### 5.2 首次接入的历史补齐（`history-seed`）

新数据集首次进入采集计划（或 `fetch-plan reregister` 后），Collector 自动按 `min(保留期 - 1d, 行情源回看上限 - 1d, 365d)` 深度补齐历史。补齐期间下游因子任务和策略实例自动处于“待生效”状态，不计算也不下单。

```bash
# 查看全部或正在进行的历史补齐记录（--only-running 含下游合成目标）
./bin/moox-cli collector history-seed list --only-running

# 手动跳过剩余补齐立即放行下游（已补数据保留，默认预览，--yes 执行）
./bin/moox-cli collector history-seed skip --space-id crypto --dataset-id <数据集ID> --yes
```

### 5.3 K 线完整性检查、补采与确认缺失清理

```bash
# 检查时间范围内 K 线缺口（--deep 校验基础字段齐全，不含附加字段）
./bin/moox-cli collector kline check --space-id crypto --dataset-id <数据集ID> \
  --from 2026-11-20T00:00:00Z --to 2026-11-21T00:00:00Z

# 提交补采作业（--avoid 必填：填 auto 自动按运行中策略避让收线时刻，无运行策略填 none）
# 加 --force 不检查缺口直接整段重拉（修改 notice_groups 或修正源数据时使用）
./bin/moox-cli collector kline backfill --space-id crypto --dataset-id <数据集ID> \
  --from 2026-11-20T00:00:00Z --to 2026-11-21T00:00:00Z --avoid auto

# 查看、重试或取消补采作业（--source 可筛选 manual/auto/seed/close_refetch/catchup/funding_fix）
# 其中 funding_fix 由 collector-stream 资金费复核发现差异（费率差 > 1e-12 或结算次数变化，按变化字段精确匹配对应数据集）
# 自动合并按 (数据集, bar_start) 建立的强制补采作业，
# 不设避让、不阻塞恢复追赶；补写事件仅 manual 强制作业记 origin=force，其余（含 funding_fix、close_refetch）保留作业来源
./bin/moox-cli collector kline backfill-list --space-id crypto --attention
./bin/moox-cli collector kline backfill-list --space-id crypto --source funding_fix
./bin/moox-cli collector kline backfill-status --space-id crypto --job-id <作业ID>
./bin/moox-cli collector kline backfill-retry --space-id crypto --job-id <作业ID>
./bin/moox-cli collector kline backfill-cancel --space-id crypto --job-id <作业ID>

# 若行情源事后补齐了之前被判为“行情源永久缺失”的 K 线，清掉缺失记录后再补采
./bin/moox-cli collector kline absences-clear --space-id stockus --dataset-id <数据集ID> --frequency 5m
```

---

## 6. SCF 云函数与代码包运维

各空间全局共享同一个代码包名（默认 `moox-collector-plan`，命名空间固定 `moox-<space>-plan`，每 50 个函数自动分片）。`setup init` 与 `setup install --keep` 会自动检查并上传新版本代码包；日常升级或排查用以下命令：

```bash
# 列出代码包（每个包名保留最新 3 个可用包）与删除旧包
./bin/moox-cli collector package list
./bin/moox-cli collector package delete --package-id <包ID> --yes

# 仅打包不上传 / 打包并上传最新代码包（上传后 Collector 1 分钟内自动滚动升级各函数）
./bin/moox-cli collector function package --out ./collector-scf.zip
./bin/moox-cli collector function upload --version <版本号>

# 现场读回云上采集与补采函数并与计划比对（--drift 仅列漂移项；计划外函数单独列出）
./bin/moox-cli collector function list --space-id stockcn --drift

# 探测各采集函数此刻的公网出口 IP
./bin/moox-cli collector function probe-egress --space-id stockcn

# 清理计划外云函数（计划内的函数删后下一轮对账会重建；预览后加 --yes）
./bin/moox-cli collector function delete --space-id stockcn --name <函数名> --namespace moox-stockcn-plan --region ap-nanjing --yes

# 直调腾讯云 SCF 做网络检查、绑定 VPC 或手工触发（务必带 --namespace moox-<空间>-plan！）
./bin/moox-cli collector function inspect --region ap-nanjing --namespace moox-stockcn-plan --function <函数名>
./bin/moox-cli collector function attach-vpc --region ap-nanjing --namespace moox-stockcn-plan --function <函数名> --vpc-id <vpc> --subnet-id <subnet> --yes
./bin/moox-cli collector function invoke --region ap-nanjing --namespace moox-stockcn-plan --function <函数名>
```

> **SCF 排障日志**：云函数日志统一经入口网关上报日志中心，组件名为 `scf-collector`、主机名为空间 ID，例如：
> `./bin/moox-cli logs query --component scf-collector --host stockcn --field log_type=market_fetch_item_failure --since 1h`

---

## 7. 标的同步、临时排除与东方财富防限流守则

```bash
# 查看可用标的来源与各标签最近一次同步状态
./bin/moox-cli collector subjects listers
./bin/moox-cli collector subjects status --space-id stockcn

# 立即同步标签成员（同步完顺带跑该空间交易状态检测；美股建议带 --tag-id 逐个跑防超 170s 预算）
./bin/moox-cli collector subjects sync --space-id stockus --tag-id us_spx

# 临时将异常或下架标的排除出采集计划（不影响标签定义本身，可选 --expires-in 如 72h）
./bin/moox-cli collector subjects exclude --space-id crypto \
  --subjects FOO-USDT --market swap --reason "异常停牌" --expires-in 72h --yes
./bin/moox-cli collector subjects exclusions --space-id crypto
./bin/moox-cli collector subjects unexclude --space-id crypto --subjects FOO-USDT --market swap
```

### 东方财富限流与补采冷却守则

- **标的列表同步**：Collector 访问东方财富 `push2` 被限流时会自动冷却并回退 `push2test`；若主备均触发冷却，上报 `attention:collector:eastmoney_cooling_down`（warning），切勿连续手动高频执行 `collector subjects sync` 加剧封禁。
- **补采函数冷却**：港股/A 股补采函数连续 3 次遇断连（EOF）或超时会按函数进入主动冷却（首次 10 分钟，到期放 1 块探测仍断连则翻倍，最长 2 小时；**仅作用于历史补齐 `seed` 与强制重拉 `force`，平时补缺口 `gap` 的分块不受此冷却限制**）。港股最近 60 分钟内的缺口只能走东方财富/腾讯，若东方财富间歇断连导致自动补采每 5 分钟重发失败，待窗口满 60 分钟后会自动改由通达信补齐，无需人工干预；若不想持续请求，可临时停用任务或暂停空间采集。
- **交易状态与停牌**：`metadata tag list-members --space-id <空间> --tag-id <标签>` 可查看每个成员的 `trading_status`（`trading`/`suspended`/`delisted`）；停牌标的自动移出采集、监控新鲜度与因子全集，策略自动冻结其持仓。
- **新币上线与盘前交易自动过滤**：
  - **OKX**：`state=live` 但 `listTime` 或 `contTdSwTime`（连续交易开始时间）晚于取快照时刻的新币，交易状态记为 `preopen`，自动排除出可交易标签，避免开盘撮合前订阅缺推送并触发补采；到点后下一次同步自动加入。
  - **币安现货**：`exchangeInfo` 中状态为 `TRADING` 且 `permissionSets` 含 `PRE_MARKET` 的盘前交易对，交易状态记为 `PRE_MARKET`（`inactive`），自动排除出可交易现货标签；永续不受影响。
