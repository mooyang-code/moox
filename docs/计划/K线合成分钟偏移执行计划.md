# K 线合成分钟偏移执行计划

日期：2026-12-11。状态：第二版，已按一轮独立审查（Opus 5.5）修订；D1～D4 用户已于 2026-12-11 按建议拍板，未编码。
范围：K 线合成可以产出“起点偏移若干分钟”的 K 线（例如每小时第 15 分开始的小时线 `1h@15m`）。偏移写在频率里，随频率带给存储、因子、策略、监控、归档与控制台；短周期直采可以带资金费率，合成时一并汇总。
改动模块：`packages/frequency`、`packages/barclock`、`packages/storagepolicy`、`packages/avoidwin`、`packages/factorexpr`、storage、collector（合成、资金费）、factor、strategy、monitor、archive、cli、web、文档与 skill。

## 0. 背景

外部策略常用偏移过的小时 K 线：K 线从每小时第 N 分开始（10、15、30、35、55 分都见过），策略在第 N 分收盘时算信号、下单。这样做有两个目的：

- 避开整点下单的拥挤；
- 让多套策略的信号与换仓时刻错开。

MooX 现在的日内 K 线全部按 Unix 零点对齐（`epoch_utc`），迁移这类策略只能改成整点版本。信号的统计性质差不多，但换仓的根和时刻都不同，和原框架回放无法逐期对齐。

目标是把偏移做成合成模块的通用能力：

- 合成任务可以选目标频率的偏移；
- 产出的数据集自带偏移；
- 因子、策略等下游读这份 K 线时，自动按偏移分桶、按偏移后的收盘时刻触发；
- 资金费率等附加列按真实结算时刻归入偏移后的 K 线。

## 1. 结论

| 编号 | 结论 | 理由 |
| --- | --- | --- |
| C1 | **偏移写进频率**：`<周期>@<偏移>`，例如 `1h@15m`、`4h@90m` | 偏移决定“这是哪一条序列”：同一批标的的 `1h` 与 `1h@15m` 是两份不同的数据，必须是两个频率值。写进频率后，数据集、因子结果数据集、View、策略的 `bar` 自然带着它，不用每个下游单独读一个属性；两份相位不同的数据混用时频率不相等，能当场发现 |
| C2 | **偏移频率只能由合成产出**，直采拒绝 | 行情源只提供整点对齐的 K 线；直采任务填 `1h@15m` 时报错，提示改建合成任务 |
| C3 | **带偏移的频率要显式解析**：新增 `frequency.ParseBar`，原来的 `Parse`、`IsCanonical`、`Normalize` 继续拒绝 `@`；第 6.1 节列出的“解析失败就静默放过”的地方逐个改，不靠报错兜底 | 大多数调用方没改到时会报错；但审查查出 Storage、保留期、策略 DSL、合成参数里有十来处解析失败后直接返回、丢弃错误或退化成 0，这些必须逐条改，并补测试 |
| C4 | **分桶走 `packages/barclock`，只加不改**：新增 `NewEpochOffset` 与 `ClockForBar`，现有 `NewEpoch`、`Market.Clock` 签名不动；交易时段市场（`session`）不支持偏移 | `Market.Clock` 被 A 股、港股、美股各行情源用到，改签名波及面大；新增函数只给需要偏移的调用方用 |
| C5 | **因子引擎内部不认识偏移**：仿照交易时段市场的“轴”，在 `periodclock` 的边界上把真实时间换成“轴上时间 = 真实时间 − 偏移”、频率换成基础周期；本地时序存储、窗口、补算、长缺口判断都按基础周期算 | 因子本地存储（`seriesstore/grid.go`）只认 7 个写死的频率，块从 Unix 零点切；引擎里约 10 处直接用 `Continuous{}`。在边界换算，改动集中在 `periodclock` 与引擎入口，不用逐处加偏移 |
| C6 | **资金费率跟着短周期直采走**：5m～30m 直采也能选 `funding_rate`，结算记录只计入从结算整点开始的那一根；合成规则表加 `funding_rate`（`sum`） | 资金费在整点后约 2 分钟就进了缓存（`funding_cache.go` 的 `fundingPublishDelay`），比 xx:15 收盘早。所以 15m 源那一根就能带上它，合成到 `1h@15m` 时按结算时刻落在哪根就归哪根，和原框架同一口径，也不用额外的辅助数据集 |
| C7 | **历史深度受源数据集保留期限制**，本期不新增“直接从行情源补偏移历史”的机制 | 合成目标的历史从源数据集合成，起点不早于源的保留期（现状）。要一年的偏移小时线，就让源有一年：源用直采 15m（或 5m）任务，把该空间这个频率的保留期调到 400 天，源自己的首次补历史就会补 365 天（第 5 节） |
| C8 | 允许的偏移：`0 < 偏移 < 周期`、整分钟，只用于 `epoch_utc` 的日内周期；`1d`、`1w`、`1mo`、`30s` 本期都不支持 | `1d` 偏移牵涉策略的交易日归属、池的锚点日历、Monitor 与归档的日线分支、因子本地存储按年分块，不是零成本，另做 |

### 1.1 写法

- 形如 `<周期>@<偏移>`：周期是现有规范的日内频率；偏移用同样的语法，`<N>m` 或 `<H>h`，整小时写成 `h`（`4h@120m` 归一为 `4h@2h`）。
- 偏移为 0 不写：`1h@0m` 归一为 `1h`。偏移不小于周期时报错（`1h@60m`、`1h@75m`）。
- 大小写与别名沿用频率包：`1H@15m` 输入时归一为 `1h@15m`；数字不带前导零。合成参数在入库前归一，定义哈希按规范写法算，`1H@15m` 与 `1h@15m` 去重。
- 控制台显示为“1h（偏移 15 分）”；CLI 与 API 只用规范写法。

### 1.2 带偏移的分桶

- 桶起点 = `offset + ⌊(t − offset) / P⌋ × P`，`data_time` 取桶起点（与现在一样取开盘时刻）。`1h@15m` 的桶是 00:15、01:15……23:15，最后一根 23:15～次日 00:15。
- 交易序号 = `⌊(start − offset) / P⌋`，相邻两根相差 1。
- **日期归属**：一根 K 线属于它开盘时刻的 UTC 日期。23:15 那根属于当天，策略的持有日历、池的锚点日历都按这个口径（`period/holding.go` 的 cryptoAxis 按桶起点日期定交易日，不用改，补测试）。

## 2. 频率包与分桶时钟

### 2.1 `packages/frequency`

| 新增 | 说明 |
| --- | --- |
| `type Bar struct { Base Frequency; Offset time.Duration }` | 周期加偏移，`String()` 输出规范写法 |
| `ParseBar(raw) (Bar, error)` | 接受普通频率与 `@` 写法，按 1.1 归一，按 C8 校验 |
| `IsCanonicalBar(raw) bool` | 是否合法且已是规范写法；Storage 等“只收规范值”的地方用它 |
| `Bar.Floor(t)`、`Bar.Aligned(t)`、`Bar.End(start)` | 按 1.2 求桶起点、判断是否桶边界、求收盘；给不需要交易日历的调用方用，公式与 `barclock` 共用一个函数 |

`Parse`、`IsCanonical`、`Normalize`、`Duration` 不变，遇到 `@` 报错。前端 `web/src/utils/frequency.ts` 同步：`parseBar`、`isCanonicalBar`、`formatBar`（显示“偏移 N 分”）；`frequencyMinutes` 等按分钟换算的函数遇到 `@` 返回基础周期的分钟数。

### 2.2 `packages/barclock`

- 新增 `NewEpochOffset(period, offset)`：带偏移的 `epoch_utc` 时钟。`BucketAt`、`LatestClosed`、`Between`、`Ordinal`、`BucketAtOrdinal`、`SourceTimes` 按 1.2 计算；偏移为 0 时与 `NewEpoch` 完全一致。
- 新增 `ClockForBar(alignment, calendarID, bar frequency.Bar)`：`epoch_utc` 返回上面的时钟；`session` 收到偏移报“交易时段市场不支持分钟偏移”，偏移为 0 时走原逻辑。
- 新增 `ValidateBarSource(source, target Bar)`，规则见 3.1。

## 3. 合成任务

### 3.1 校验

合成参数的校验在 `resample.ValidateTaskParamsBasic` 与 `ValidateTaskParamsForSource` 两处，所有入口（创建、更新、种子导入、启动清单、`rpc/service.go` 的预览与 `rpc/resample_jobs.go` 的作业提交）都经过它们。在现有规则之外：

1. 目标频率用 `ParseBar` 解析并归一（`domain/kline_resample.go` 的 `normalizeFrequency` 改用 `ParseBar`，解析失败报错，不再原样返回）。源频率也可以带偏移（逐级合成）。
2. **目标的每个桶边界都要是源的桶边界**：`目标周期 % 源周期 == 0`，并且 `(目标偏移 − 源偏移) % 源周期 == 0`。例：
   - `5m → 1h@15m`、`15m → 1h@15m` 接受；`30m → 1h@15m` 拒绝，提示“偏移 15 分不是源周期 30m 的整数倍”；
   - `1h@15m → 4h@15m` 接受，`1h → 4h@15m` 拒绝。
3. 目标带偏移时源数据集必须是 `epoch_utc`；`session` 市场直接拒绝。

`collector resample preview` 返回校验结果，外加两项：目标每天的根数、按源保留期能合成的最早时间（第 5 节）。

### 3.2 执行

- 目标数据集的频率字段写规范写法（`1h@15m`），`alignment` 仍是 `epoch_utc`。
- 事件主路径、兜底检查、历史作业、补历史跟随都通过 `barclock` 取桶，换成带偏移的时钟后逻辑不变。例如事件主路径在源周期的收盘时刻恰好等于目标桶收盘（xx:15）时合成该桶。
- 合成目标不登记周期快照，写完一桶后上报完成标记（`engine.go` 的 `ReportPeriodCompleted`）。Storage 处理完成标记时按频率回看的 `periodWindowLower`（`pebble/period_progress.go`）要改用 `ParseBar`，按基础周期算回看；不改的话解析失败返回 nil，回看范围会错。
- `taskresult/result.go` 里解析目标频率出错就吞掉的地方改为报错。

### 3.3 入口

- CLI：`collector resample preview --target-frequency 1h@15m`、`collector task create --source-task-id … --frequency 1h@15m` 直接可用；`--help` 与 skill 写明写法。
- API：`target_frequency` 接受 `@` 写法，不新增字段。
- 直采任务（`kline` 类型）的频率仍用 `marketdata.ParseFrequency` 的白名单，遇到 `@` 报“偏移 K 线只能由合成产出，请先建直采任务，再建合成任务”。

## 4. 资金费率进短周期直采与合成

### 4.1 改动

1. **可选频率**：`FundingFieldSpecs` 的适用频率从 `1h、1d` 扩到 `5m、15m、30m、1h、1d`。`1m` 仍不支持：收盘时（整点后 1 分钟）结算记录多半还没进缓存。
2. **归属规则**：一条结算记录只计入**开盘时刻 ≤ 结算时刻 < 收盘时刻**的那一根，也就是从结算整点开始的那根短周期 K 线。
   - 缓存的 `Sum`、`Prepare` 现在按“与 K 线有重叠的小时槽”计入，对短于 1 小时的 K 线会把同一小时的结算重复计入 4 根（15m）。
   - 改为只取起点落在 `[开盘, 收盘)` 内的小时槽，`fundingHours` 改成这个口径。对 1h、1d 结果不变。
   - 补采走的 `SumFundingRates` 已经按结算时刻落在区间内计，不改，补测试确认一致。
3. **取数时机不变**：整点后约 2 分钟取这一小时的槽。15m 那根在 xx:15 收盘，5m 在 xx:05 收盘，都晚于取数时刻。
   - 槽没就绪时，推送路径按现有规则挂起，拉取路径等待，与 1h 相同。
   - 已知差别：整点后才晚公布的个别记录，靠“收盘前 5 分钟再取一次覆盖”只能修正 1h 那根；短周期那根已经提交，要靠补采修正。
4. **合成规则表**：`resample/fields.go` 的 `StandardFieldRules` 加 `funding_rate`，用 `ReduceSum`，`Nullable: true`；源数据集有这一列时才合成。
   - 目标数据集的这一列复制源列的 `fill=zero` 属性（`catalog.go` 建列时带上），因子引擎读列的口径与直采数据集相同。
   - 计划清单里“合成不传播附加字段”的说法改掉，只对规则表里的列成立。
5. **执行端**：选了 `funding_rate` 的 15m 任务和 1h 一样要用 `collector-stream`（推送或本地拉取）。上线前实测 15m 推送与拉取两条路径都能带资金费。

### 4.2 结果

`15m（含 funding_rate）→ 1h@15m`：07:15～08:15 那根由 07:15、07:30、07:45、08:00 四根 15m 组成，08:00 结算的资金费在 08:00 那根里，所以归入 07:15～08:15。这与“按结算时刻归入”一致，没有错位。

## 5. 历史深度

- 合成目标的历史只能从源数据集合成，起点不早于源的保留期（现状）。默认保留期：`1m`、`5m` 35 天，`15m` 105 天，`1h` 420 天。
- 要长历史的偏移小时线：
  1. 偏移是 15 的倍数时建直采 15m 任务，否则用 5m；
  2. 先把该空间这个频率的保留期调到 400 天（`storage-policy.json` 的 `retention.spaces`），再启用任务；
  3. 首次补历史按 `min(保留期 − 1 天, 行情源回看上限 − 1 天, 365 天)` 补 365 天；
  4. 合成目标跟随补齐。
- 代价（以约 520 个永续计）：
  - 15m 一年约 1800 万行；
  - View 首次索引约 4～5 小时（按 5m 约 1100 行/秒的实测）；
  - 补历史本身：crypto 走本地执行端，1h 一年实测约 53 分钟，15m 的 K 线请求约是它的 4 倍，资金费按合约查询的次数不变，估计 3～4 小时。
  - 现货同量级（不带资金费）。
- `preview` 与控制台在源保留期不够时提示“目标最早只能合成到 X，因子回看 N 根需要 Y”。
- “不落源数据、直接从行情源按 15m 取历史再合成”可以把存储代价降到只存目标，但要新建一条补历史路径，本期不做（第 9 节）。

## 6. 下游改造清单

### 6.1 解析失败会静默放过的地方（逐条改，各补一条用偏移频率的测试）

| 位置 | 现状 | 改法 |
| --- | --- | --- |
| `storage/.../primarystore/period.go` `validateSnapshotAlignment` | 解析失败 `return nil` | 改 `ParseBar`，对齐用 `Bar.Aligned`。合成不登记快照，这里只为不留静默分支 |
| `storage/.../pebble/period_progress.go` `periodWindowLower` | 解析失败返回 nil | 见 3.2 |
| `storage/.../view/follow_apply.go` | 解析失败退化为加 1 纳秒 | 改 `ParseBar`，按基础周期 |
| `packages/storagepolicy` `Resolve`（约 313 行 `f, _ :=`）、`DeriveViewMaxAge`、`ResolveViewMaxAge` | 丢弃错误；View 两个函数直接拒绝 `@` | 三处都先 `ParseBar` 取基础周期再查；配置键不允许写 `@`（保留期、View 上限按基础周期配） |
| `strategy/internal/dsl/holding.go` 锚点检查 | 解析失败直接跳过 | 改 `ParseBar`，锚点必须 `Bar.Aligned`：`1h@15m` 的锚点要在 xx:15 |
| `strategy/internal/dsl/sources.go` | `main, _ :=`，时长为 0 | 改 `ParseBar`，比较基础周期时长 |
| `collector/internal/domain/kline_resample.go` `normalizeFrequency` | 解析失败原样返回 | 见 3.1 第 1 条 |
| `collector/internal/planner/taskresult/result.go`（约 879 行） | 吞掉解析错误 | 改为报错 |

### 6.2 其余要改的地方

| 位置 | 现状 | 改动 |
| --- | --- | --- |
| Storage 元数据 `metadata/sqlite/crud_dataset.go` | 数据集频率 `IsCanonical` | 改 `IsCanonicalBar` |
| Storage `pebble/period_snapshot.go`、指标 `observability/dataset_metrics.go`、`packages/report/dataset_metrics.go` | `Parse` | 改 `ParseBar`，时长按基础周期 |
| Collector 合成 `resample/frequency.go`、`engine.go`、`catalog.go`、`seed.go`、`fields.go` | 定长周期、`NewEpoch` | 第 3、4 节 |
| Collector `observability/realtime_inventory.go`、`rpc/task_result_inventory.go` | 结果数据集频率、清单 | 改 `ParseBar`，时钟用 `ClockForBar` |
| Collector 资金费 `marketfetch/funding_fields.go`、`funding_cache.go` | 只支持 1h、1d；按重叠计入 | 第 4.1 节 |
| Collector 直采 `marketdata/frequency.go`、`domain/schedule.go` | 白名单 | 不放开，报错文案见 3.3 |
| 因子 `domain/frequency.go` `ParseFrequency` | `IsCanonical` | 改 `IsCanonicalBar`，返回 `Bar` |
| 因子 `periodclock`（`clock.go`、`continuous.go`） | crypto 返回 `Continuous{}`，轴就是真实时间 | 按 C5：带偏移的频率返回“偏移轴”时钟，`ToAxis` 减偏移、`FromAxis` 加偏移，引擎内部频率换成基础周期 |
| 因子引擎入口：Storage 读写、事件入口、补算提交与结果写出、对外接口 | 直接用任务频率 | 在这些边界经 `periodclock` 换算。`seriesstore`、`serieswindow`、`localdata`、`recalcexec`、`continuity` 等内部代码只见基础周期与轴上时间，不改 |
| 因子离线工具 `packages/factorexpr/tool/tool.go` | 按周期取整生成网格 | 支持 `--frequency 1h@15m`，`factor local eval` 可离线核对偏移数据 |
| 策略 `period/calendar.go`（`ParseBarDuration`、`clockFor`）、`calendar_epoch.go` | 自写解析 + `NewEpoch` | 删掉 `ParseBarDuration`，改用 `ParseBar`；`epochClockFor` 用 `NewEpochOffset` |
| 策略 DSL `dsl/validate.go` `supportedBar` | `Parse` | `bar` 接受偏移写法 |
| 策略 `replay/pool.go`、`replay/runner.go`、`bootstrap/observer.go` | `Parse` | 改 `ParseBar` |
| 策略绑定 View | 主帧 `bar` 与 View 频率比较 | 比较完整写法：主帧 `1h@15m` 绑到 `1h` 的 View 时报“周期相同但偏移不同” |
| 策略附加来源 `input/sources.go`（`checkSourceBar`、`ExpectedViews`） | 要求来源周期是主帧的整数倍且收盘对齐；只在来源与主帧同时收盘时等待来源 | `checkSourceBar` 允许相位不同（来源周期仍须长于主帧）。运行时本来就取“最近一根已收盘”的来源行，不改。**等待规则**：上一期主帧收盘到本期主帧收盘之间有来源 K 线收盘时，本期要等这个来源；按现有等待上限，超时按缺数处理。不改的话相位不同时永远不等，来源没就绪就悄悄当缺数 |
| Monitor `marketclock/market_clock.go`、`kline/kline_freshness.go`、`config/dataset_health_policy.go`、`observability/*` | `Truncate(duration)` | 改用带偏移的时钟：新鲜度按 xx:15 收盘判断 |
| 归档 `schedule/schedule.go` `PartitionClose`、`BarSpan` | 日分区收盘 = 分区结束（UTC 零点） | 加上偏移：`1h@15m` 的 D 日分区最后一根 23:15 在次日 00:15 收盘，分区收盘取次日 00:15；`BarSpan` 改 `ParseBar` |
| 避让窗口 `packages/avoidwin`、CLI `--avoid` | 周期封顶 30 分钟，假设收线都在 30 分钟边界上 | 频率带偏移时，窗口周期取 gcd(周期, 偏移)，再封顶 30 分钟：`1h@15m` 按 15 分钟避让。`Window` 不加字段；`--avoid` 接受 `1h@15m` |
| CLI `command/setup_verify.go` | `Parse` | 改 `ParseBar` |
| Trade | 不读 K 线频率 | 不改。目标有效期由策略按收盘时刻算，自然带偏移 |
| 前端 | `frequency.ts` 只认标准写法 | 第 7 节 |

### 6.3 复查清单

改完后全仓 `rg` 复查，模式包括：

- `frequency(pkg)?\.(Parse|IsCanonical|Normalize)\(`、`ParseFrequency`、`ParseBarDuration`、`\.Duration\(\)`、`Truncate\(`；
- 解析结果用 `_ :=` 丢弃错误的写法，以及“解析出错直接 return nil / 原样返回”的写法；
- 前端的 `frequencyMinutes`、`parseFrequency`。

每处要么改成 `ParseBar`，要么写明为什么只会遇到不带偏移的频率（例如直采专用路径）。

## 7. 控制台

- **新建合成任务表单**：目标频率旁加“偏移”输入，单位分钟，默认 0。
  - 输入时按 3.1 即时提示：不是源周期的倍数、不小于周期、交易时段市场不可用。
  - 提交时合成为 `1h@15m`。
- **直采任务表单**：5m～30m 的永续任务可以勾选资金费率（与 1h 相同的候选规则）。
- **频率显示**：任务列表、采集结果、因子任务、策略实例里的频率统一用 `formatBar`，显示为“1h（偏移 15 分）”。
- **空状态**：“等待第一个目标桶收盘（预计 HH:MM）”按偏移计算。

## 8. 文档与 skill

- `docs/模块/采集.md`：
  - 第 7 节写偏移写法、校验、`funding_rate` 合成规则、历史深度与保留期的关系；
  - 资金费一节写 5m～30m 可选、结算只计入从整点开始的那一根。
- `docs/模块/存储.md`：频率写法；保留期与 View 上限按基础周期解析。
- `docs/模块/因子.md`：可用偏移频率，引擎内部的偏移轴。
- `docs/模块/策略.md`：`bar` 可用偏移频率，混用报错，附加来源的等待规则。
- skill：
  - `collector.md` 第 4 节改掉“合成不传播附加字段”，补偏移与资金费的例子；
  - `strategy-dsl.md` 的 `bar` 写法；
  - `strategy-migration.md`：外部框架的“小时偏移 N 分”对应 `1h@<N>m` 的合成链路（直采 15m 或 5m 并带资金费 → 合成 → 因子任务 → 策略）；
  - `factor-dsl.md` 的离线核对参数。
- 文档只写通用写法，不写外部策略的名字与参数。

## 9. 不在本次范围

- `1d` 及更长周期的偏移（如按北京时间切的日线 `1d@16h`），原因见 C8。
- 交易时段市场（A 股、港股、美股）的偏移。
- 不落源数据、直接从行情源取历史再合成（第 5 节最后一条）。
- 直采任务带偏移：行情源不提供。
- `1m` 直采带资金费率。
- 偏移 K 线未收盘的实时那一根。

## 10. 已拍板事项

2026-12-11 用户确认，四项都按建议执行。

| 编号 | 问题 | 决定 |
| --- | --- | --- |
| D1 | 偏移放在频率写法里（C1），还是作为数据集的单独属性 | 放在频率里。单独属性要每个下游都去读，漏读就悄悄错位；混用两种相位时也发现不了 |
| D2 | 资金费率的做法 | 5m～30m 直采也能带 `funding_rate`，合成时求和（第 4 节）。按结算时刻归入，与原框架同口径、没有错位；复用现有资金费缓存与补采，不新增辅助数据集机制 |
| D3 | 长历史怎么来 | 靠“源用直采 15m/5m + 调长保留期”（第 5 节），本期不做直接取历史的新路径；存储与 View 的代价可接受 |
| D4 | `1d` 偏移 | 本期不做（C8），需要时另开 |

## 11. 实施步骤

每步单独可测，按顺序合入同一集成分支 `feature/kline_bar_offset`，全部完成、整体审查通过后再发布。

| 步骤 | 内容 | 测试 |
| --- | --- | --- |
| T1 | 频率包：`Bar`、`ParseBar`、`IsCanonicalBar`、`Floor`/`Aligned`/`End`；`Parse` 等遇 `@` 报错；前端 `frequency.ts` 同步 | `1h@15m`、`1H@15m` → 规范、`1h@0m` → `1h`、`4h@120m` → `4h@2h`；`1h@60m`、`1d@16h`、`1w@1h`、`30s@10s` 拒绝；Go 与前端同一组用例 |
| T2 | `barclock` 新增 `NewEpochOffset`、`ClockForBar`、`ValidateBarSource`，现有函数不动 | 序号连续；`Between` 跨天；`LatestClosed` 在 xx:14:59 与 xx:15:00 的取值；`SourceTimes` 返回 4 根 15m；偏移 0 与 `NewEpoch` 逐项一致 |
| T3 | 6.1 节全部静默分支，以及 Storage 的数据集频率、完成标记回看、保留期与 View 上限 | 每处一条带偏移频率的测试：建 `1h@15m` 数据集、上报 xx:15 的完成标记能被正确定稿、保留期与 View 上限解析为 `1h` 的值、`1H@15m` 与 `1h@15m` 合成参数定义哈希相同 |
| T4 | 资金费：`fundingHours` 改口径、`FundingFieldSpecs` 扩频率、15m 推送与拉取实测 | 15m 的 08:00 那根有值、08:15/08:30/08:45 为 0；1h、1d 结果与改前逐值一致；`SumFundingRates` 与缓存口径一致 |
| T5 | 合成：校验、执行、事件与兜底、历史作业、补历史跟随、`funding_rate` 规则与列属性；CLI 与 API；`preview` 的历史深度提示 | 单测覆盖 3.1 每条接受与拒绝；端到端 `15m → 1h@15m`：历史作业 3 天每个标的每天 24 根、开盘分钟都是 15、资金费等于四根 15m 之和；实时桶在 xx:15 后 5 秒内写满并上报完成 |
| T6 | 因子：`ParseFrequency`、`periodclock` 偏移轴、引擎边界换算、离线工具 | 在 `1h@15m` 数据集上建因子任务，结果 `data_time` 在 xx:15；本地存储按基础周期落盘；补算区间两端按偏移对齐；离线 `eval` 与线上逐值一致 |
| T7 | 策略：`bar` 解析、时钟、锚点、附加来源（相位不同与等待规则）、View 绑定检查、回放 | 锚点 07:15 通过、07:00 拒绝；23:15 那根归当天（holding 日历）；主帧 `1h@15m` 绑 `1h` View 报错；回放每期 `bar_end` 在 xx:15；附加 `1d` 来源在 00:15 那期等到当天日线 |
| T8 | Monitor、归档、避让窗口与 `--avoid`、报表、`setup verify` | 新鲜度按 xx:15 判断；D 日分区含 23:15 那根，且次日 00:15 后才可导出；`--avoid 1h@15m` 避开 xx:15 前后 |
| T9 | 控制台：偏移输入与即时提示、资金费勾选、频率显示、空状态 | 前端单测：提示规则、`formatBar`、候选过滤 |
| T10 | 文档与 skill（第 8 节） | `make test-skill-contracts test-docs-architecture` |
| T11 | 按 6.3 复查；独立 Agent 审查整个分支 | 全量 `go test ./...`、前端测试、CI |

## 12. 验收

在 crypto 空间全新部署后：

1. **数据**：
   - 建永续直采 15m 任务（带 `funding_rate`，保留期先调到 400 天），补历史完成；
   - 建合成任务 `15m → 1h@15m`。
   - 抽 3 个标的、3 天：每天 24 根，开盘时刻都在 xx:15；OHLCV 与 15m 手算一致；资金费等于结算时刻落在桶内的记录之和，与币安逐笔核对。
2. **实时**：
   - 连续观察 3 根，目标在 xx:15 后 5 秒内写满并上报完成；
   - 停掉事件消费者后，兜底在约 1 分钟内补齐。
3. **因子**：在偏移数据集上建因子任务，结果在 xx:15 出值；提交一段补算，与实时结果逐值一致。
4. **策略**：
   - 写 `bar: 1h@15m` 的策略，回放与观察实例都在 xx:15 后出目标；
   - 漂移池锚点写 xx:15 通过；
   - 绑整点 View 报错。
5. **监控与归档**：数据集与策略的健康状态正常、无误报；日分区包含 23:15 那根。
6. **拒绝路径**：以下都给出明确报错：
   - 直采任务填 `1h@15m`；
   - A 股合成填偏移；
   - `30m → 1h@15m`；
   - `1d@16h`。

## 13. 发布

- 涉及 storage、collector（含 `collector-stream`）、factor、strategy、monitor、archive、admin（前端）、cli，按整体版本发布（下一个版本号）。
- 发布前列出 main 上夹带的其他改动，写进确认清单。
- 装完按惯例检查告警与证书（`doctor alerts`、`setup trust-browser --check`）。
- 不涉及表结构变化。资金费归属口径的改动对 1h、1d 结果不变；已有 15m 以下的数据集本来不能选资金费，不受影响。
