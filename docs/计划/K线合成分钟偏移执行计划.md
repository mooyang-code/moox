# K 线合成分钟偏移执行计划

日期：2026-12-11。状态：第四版。已按两轮独立审查（Opus 5.5、agy）修订；D1～D4 用户已于 2026-12-11 按建议拍板；2026-12-12 对照外部参考实现改正偏移 K 线的资金费归属（第 4.2 节），晚公布资金费的更正移到《资金费复核与新币过滤执行计划》；这部分改动经 agy 三轮审查达成一致。未编码。
范围：K 线合成可以产出“起点偏移若干分钟”的 K 线（例如每小时第 15 分开始的小时线 `1h@15m`）。偏移写在频率里，随频率带给存储、因子、策略、监控、归档与控制台；短周期直采可以带资金费率，合成时一并汇总。
改动模块：`packages/frequency`、`packages/barclock`、`packages/storagepolicy`、`packages/avoidwin`、`packages/report`、`packages/factorexpr`、storage、collector（合成、资金费）、factor、strategy、monitor、archive、cli、web、文档与 skill。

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
| C3 | **带偏移的频率要显式解析**：新增 `frequency.ParseBar`，原来的 `Parse`、`IsCanonical`、`Normalize` 继续拒绝 `@`；第 6.1 节列出的“解析失败就静默放过”的地方逐个改，不靠报错兜底 | 大多数调用方没改到时会报错；但两轮审查在 Storage、保留期、策略 DSL、合成参数、Monitor、前端查出十几处解析失败后直接返回、丢弃错误、退化成 0 或别的周期，这些必须逐条改，并补测试 |
| C4 | **分桶走 `packages/barclock`，只加不改**：新增 `NewEpochOffset` 与 `ClockForBar`，现有 `NewEpoch`、`Market.Clock` 签名不动；交易时段市场（`session`）不支持偏移 | `Market.Clock` 被 A 股、港股、美股各行情源用到，改签名波及面大；新增函数只给需要偏移的调用方用 |
| C5 | **因子引擎用“偏移轴”换算时间，频率字符串全程保留**：任务、源、结果、事件、补写变更里的频率都是完整的 `1h@15m`；时间在边界经 `periodclock.Axis` 换成“轴上时间 = 真实时间 − 偏移”，引擎内部的网格、窗口、连续性按基础周期在轴上算 | 频率字段同时用于匹配（例如补写变更按 `r.Freq != spec.Source.Freq` 过滤），改成基础周期会让偏移任务收不到变更、事件失配。只换算时间、不换频率，改动集中在 `periodclock`、`storageio` 与本地存储的网格解析 |
| C6 | **资金费率跟着短周期直采走**：5m～30m 直采也能选 `funding_rate`，结算记录只计入从结算整点开始的那一根；合成规则表加 `funding_rate`，偏移目标按“同序号的整点桶”求和（第 4.2 节） | 资金费在整点后约 2 分钟就进了缓存（`funding_cache.go` 的 `fundingPublishDelay`），15m 源那一根就能带上它，不用额外的辅助数据集。归属与外部参考实现一致：一根偏移 K 线记它开盘时刻所在整点那一小时的结算（`1h@15m` 的 08:15 那根记 08:00 的结算），这样 moox 现有的账本规则“第 k 根的费率用第 k−1 根的持仓结算”在偏移 K 线上照样成立 |
| C7 | **历史深度受源数据集保留期限制**，本期不新增“直接从行情源补偏移历史”的机制 | 合成目标的历史从源数据集合成，起点不早于源的保留期（现状）。要一年的偏移小时线，就让源有一年：源用直采 15m（或 5m）任务，把该空间这个频率的保留期调到 400 天，源自己的首次补历史就会补 365 天（第 5 节） |
| C8 | 允许的偏移：`0 < 偏移 < 周期`、整分钟，只用于 `epoch_utc` 的日内周期；`1d`、`1w`、`1mo`、`30s` 本期都不支持 | `1d` 偏移牵涉策略的交易日归属、池的锚点日历、Monitor 与归档的日线分支、因子本地存储按年分块，不是零成本，另做 |

### 1.1 写法

- 形如 `<周期>@<偏移>`：周期是现有规范的日内频率；偏移用同样的语法，`<N>m` 或 `<H>h`，整小时写成 `h`（`4h@120m` 归一为 `4h@2h`）。
- 偏移为 0 不写：`1h@0m` 归一为 `1h`。偏移不小于周期时报错（`1h@60m`、`1h@75m`）。
- 大小写与别名沿用频率包：`1H@15m` 输入时归一为 `1h@15m`；数字不带前导零。合成参数在入库前归一，定义哈希按规范写法算，`1H@15m` 与 `1h@15m` 去重。
- 控制台显示为“1h（偏移 15 分）”；CLI 与 API 只用规范写法。
- 需要做文件名或目录名的地方（归档目录名建议等）把 `@` 换成 `-`：`1h-15m`。

### 1.2 带偏移的分桶

- 桶起点 = `offset + ⌊(t − offset) / P⌋ × P`，`data_time` 取桶起点（与现在一样取开盘时刻）。`1h@15m` 的桶是 00:15、01:15……23:15，最后一根 23:15～次日 00:15。
- 交易序号 = `⌊(start − offset) / P⌋`，相邻两根相差 1。
- **日期归属**：一根 K 线属于它开盘时刻的 UTC 日期。23:15 那根属于当天，策略的持有日历、池的锚点日历都按这个口径（`period/holding.go` 的 cryptoAxis 按桶起点日期定交易日，不用改，补测试）。

## 2. 频率包与分桶时钟

### 2.1 `packages/frequency`

| 新增 | 说明 |
| --- | --- |
| `type Bar struct { Base Frequency; Offset time.Duration }` | 周期加偏移，`String()` 输出规范写法 |
| `ParseBar(raw) (Bar, error)` | 接受普通频率与 `@` 写法，按 1.1 归一，按 C8 校验。普通频率（含 `1d`、`1w`、`1mo`、`30s`）照常返回、偏移为 0 |
| `IsCanonicalBar(raw) bool` | 是否合法且已是规范写法；Storage 等“只收规范值”的地方用它 |
| `Bar.Floor(t)`、`Bar.Aligned(t)`、`Bar.End(start)` | 按 1.2 求桶起点、判断是否桶边界、求收盘；给不需要交易日历的调用方用，公式与 `barclock` 共用一个函数 |

`Parse`、`IsCanonical`、`Normalize`、`Duration` 不变，遇到 `@` 报错。

前端 `web/src/utils/frequency.ts` 同步：`parseBar`、`isCanonicalBar`、`formatBar`（显示“偏移 N 分”）、`barSeconds`（基础周期秒数）。前端各处按正则自己解析频率的函数（第 6.1、6.2 节列出）改为调用它们。

### 2.2 `packages/barclock`

- 新增 `NewEpochOffset(period, offset)`：带偏移的 `epoch_utc` 时钟。`BucketAt`、`LatestClosed`、`Between`、`Ordinal`、`BucketAtOrdinal`、`SourceTimes` 按 1.2 计算；偏移为 0 时与 `NewEpoch` 完全一致（含 `1d`）。
- 新增 `ClockForBar(alignment, calendarID, bar frequency.Bar)`：`epoch_utc` 返回上面的时钟；`session` 收到偏移报“交易时段市场不支持分钟偏移”，偏移为 0 时走原逻辑。
- 新增 `ValidateBarSource(source, target Bar)`，规则见 3.1。

## 3. 合成任务

### 3.1 校验

合成参数的校验在 `resample.ValidateTaskParamsBasic` 与 `ValidateTaskParamsForSource` 两处。所有入口都要经过它们：创建、更新、种子导入、启动清单、`rpc/service.go` 的预览、`rpc/resample_jobs.go` 的作业提交，以及离线种子任务走的 `resample/preparer.go` → `Catalog.PrepareTarget`（现在只调了前者，补调后者）。在现有规则之外：

1. **频率归一**：`domain/collect_params.go` 把直采与合成分开：
   - 合成的 `TargetFrequency`、非空的 `SourceFrequency`（按 `source_task_id` 创建时为空，不解析）用 `ParseBar` 归一，解析失败报错；
   - 直采的 `Frequency` 仍走直采白名单，遇 `@` 报 3.3 的文案。
   - `resample/catalog.go`（约 287 行）与 `rpc/service.go`（约 1281 行）的 `Normalize` 改 `ParseBar`，否则逐级合成 `1h@15m → 4h@15m` 会被拒。
2. **目标的每个桶边界都要是源的桶边界**：`目标周期 % 源周期 == 0`，并且 `(目标偏移 − 源偏移) % 源周期 == 0`。例：
   - `5m → 1h@15m`、`15m → 1h@15m` 接受；`30m → 1h@15m` 拒绝，提示“偏移 15 分不是源周期 30m 的整数倍”；
   - `1h@15m → 4h@15m` 接受，`1h → 4h@15m` 拒绝。
3. 目标带偏移时源数据集必须是 `epoch_utc`；`session` 市场直接拒绝。
4. 合成任务可以选 `funding_rate`（第 4 节）：`validateCollectionTaskTagRoutes` 对非 `kline` 任务现在一律拒绝附加字段，改为放行 `StandardFieldRules` 里有的字段，且源数据集要有这一列。

`collector resample preview` 返回校验结果，响应（`collector.proto` 的预览消息）新增两个字段：目标每天的根数、按源保留期能合成的最早时间（第 5 节）。`rpc/resample_jobs.go` 的 `allowedResampleFrequencies` 只枚举标准频率，改为：源带偏移时把同偏移的更长周期也列为候选；控制台的偏移输入另算（第 7 节）。

### 3.2 执行

- 目标数据集的频率字段写规范写法（`1h@15m`），`alignment` 仍是 `epoch_utc`。
- 事件主路径、兜底检查、历史作业、补历史跟随都通过 `barclock` 取桶，换成带偏移的时钟后逻辑不变。例如事件主路径在源周期的收盘时刻恰好等于目标桶收盘（xx:15）时合成该桶；`engine.go` 求源时刻的 `SourceTimes` 补一条带偏移的测试。
- 合成目标不登记周期快照，写完一桶后上报完成标记（`engine.go` 的 `ReportPeriodCompleted`）。Storage 处理完成标记时校验数据集频率的地方（`primarystore/period.go` 的 `validatePeriodDataset` 等）改 `IsCanonicalBar`。
- `taskresult/result.go` 里解析目标频率出错就吞掉的地方改为报错。

### 3.3 入口

- CLI：`collector resample preview --target-frequency 1h@15m`、`collector task create --source-task-id … --frequency 1h@15m` 直接可用；`--help` 与 skill 写明写法。
- API：`target_frequency` 接受 `@` 写法，不新增参数字段（预览响应新增的两个字段见 3.1）。
- 直采任务（`kline` 类型）的频率仍用 `marketdata.ParseFrequency` 的白名单，遇到 `@` 报“偏移 K 线只能由合成产出，请先建直采任务，再建合成任务”。

## 4. 资金费率进短周期直采与合成

### 4.1 直采

1. **可选频率**：`FundingFieldSpecs` 的适用频率从 `1h、1d` 扩到 `5m、15m、30m、1h、1d`。`1m` 仍不支持：收盘时（整点后 1 分钟）结算记录多半还没进缓存。
2. **归属规则**：一条结算记录只计入**开盘时刻 ≤ 结算时刻 < 收盘时刻**的那一根，也就是从结算整点开始的那根短周期 K 线。
   - 缓存的 `Sum`、`Prepare` 现在按“与 K 线有重叠的小时槽”计入，对短于 1 小时的 K 线会把同一小时的结算重复计入 4 根（15m）。
   - 改为只取起点落在 `[开盘, 收盘)` 内的小时槽，`fundingHours` 改成这个口径；区间里没有整点的 K 线直接返回 `(0, true)`。对 1h、1d 结果不变。
   - 补采走的 `SumFundingRates` 已经按结算时刻落在区间内计（含结算时刻晚几毫秒的情况），不改，补测试确认一致。
3. **取数时机不变**：整点后约 2 分钟取这一小时的槽。15m 那根在 xx:15 收盘，5m 在 xx:05 收盘，都晚于取数时刻。
   - 槽没就绪时（接口异常，或同进程补采触发限频退避），推送路径按现有规则挂起，到收盘后的等待上限仍未就绪就放弃这一期、转缺口补采；拉取路径等待。与 1h 相同，5m 的余量只有约 3 分钟，更容易走到补采，接受。
   - 整点后才晚公布的个别记录：“收盘前 5 分钟再取一次覆盖”只能修正 1h 那根，短周期那根已经提交。由《资金费复核与新币过滤执行计划》的资金费复核发现差异后自动强制重取那几根，本计划不另做。
4. **执行端**：选了 `funding_rate` 的 15m 任务和 1h 一样用 `collector-stream`（推送或本地拉取）。实施时先核实 `ingest=scf` 与首次补历史走 SCF 时能否带资金费、会不会打满限频；不能的话在任务校验里拒绝“`funding_rate` + `ingest=scf`”，补历史固定走本地执行端。上线前实测 15m 推送与拉取两条路径。

### 4.2 合成

1. **规则表**：`resample/fields.go` 的 `StandardFieldRules` 加 `funding_rate`，用 `ReduceSumAllPresent`（任一源行为空则结果为空），`Nullable: true`、可为负；源数据集有这一列时才合成。不用 `ReduceSum`：它不看空值，会把空值当 0 加。
2. **归属窗口（同序号的整点桶）**：其他列按桶本身 `[start, start + P)` 的源行聚合；`funding_rate` 改按窗口 `[start − Δ, start − Δ + P)` 的源行求和，`Δ = 目标偏移 − 源偏移`。
   - 3.1 的校验保证 `Δ` 是源周期的整数倍，且 `Δ ≥ 0`（源偏移小于源周期，目标偏移与它同余），窗口正好落在源的桶边界上。不带偏移的目标 `Δ = 0`，与现在一样。
   - 例：`15m → 1h@15m` 的 08:15～09:15 那根，`funding_rate` 取 08:00、08:15、08:30、08:45 四根 15m 之和，即 08:00 的结算。逐级合成 `1h@15m → 4h@15m` 时 `Δ = 0`：源已经按这个口径归好，直接按桶求和。
   - 窗口在桶收盘前就已全部收盘，事件主路径、兜底、历史作业取数时都已就绪，不需要额外等待。
   - 窗口里缺任意一根源行时这一列为空，其他列照常写。包括补历史的第一根取不到更早的行，也包括确认缺失（`SourceAbsence`）的源行：主窗口遇到确认缺失会剔除那一根继续聚合，平移窗口不能照搬，否则缺 08:00 那根会把其余三根的 0 加成 0，伪造“没有结算”。
   - 实现：
     - 在规则上标记“按整点桶取源行”；`engine.go` 的 `readSource` 一次读出主窗口与平移窗口的并集（时间戳去重）。`bar.go` 不持有时钟，平移窗口的时刻直接按 `[桶开盘 − Δ, 桶收盘 − Δ)` 以源基础周期步进生成，这一列只取这几根，其余列不变；`ValidateResamplePair` 同步认这种规则。
     - 读并集后，`engine.go` 判断“源行不全、本标的待定”的地方（现在是 `len(rows[subject]) != len(expected)`）改为按主窗口应有的时刻逐个核对，否则多出的平移行会让判断出错；`bar.go` 的 `Aggregate` 现在要求行数等于主窗口应有根数，同样改为按时间戳分别取主窗口行与平移窗口行。
     - **补写跟随**（`resample/triggers.go` 的 `submitTask`）：源在 `[from, to)` 补写时，现在只重合成与它相交的目标桶；任务有平移列且 `Δ > 0` 时，查桶区间扩为 `[from, to + Δ)`。否则源 08:00 那根补写（例如资金费更正）只会重算 07:15 那根，漏掉真正用到它的 08:15 那根。
   - 已知差别：`P > 1h` 的偏移目标（如 `4h@1h`）遇到 1 小时结算一次的合约时，窗口里晚于开盘时刻的结算发生在本根持有期间，严格说要用本根持仓结算。外部参考实现只做 1h 偏移，没有这种情况；为少数周期与合约组合不另加规则，写进文档。
3. **列属性**：目标数据集这一列复制源列的 `fill=zero` 属性，因子引擎读列的口径才与直采数据集相同（否则缺行会按“沿用上一行”补，重复计费）。
   - `storagesource.DatasetInfo` 现在只带数据集级 `Attributes`，要补上按列的属性；`resample/catalog.go` 建列时带上。
4. **显示**：`taskresult` 的合成输出字段表（`KlineOutputField`）补 `funding_rate` 的中文名与分组，否则控制台编辑抽屉在预览返回前会把已勾选的 `funding_rate` 当不可用字段清掉。
5. 计划清单与 skill 里“合成不传播附加字段”的说法改掉，只对规则表里的列成立。

### 4.3 结果

`15m（含 funding_rate）→ 1h@15m`：
- 07:15～08:15 那根的 OHLCV 由 07:15、07:30、07:45、08:00 四根 15m 合成；`funding_rate` 取 07:00～08:00 四根 15m 之和，即 07:00 的结算。
- 08:00 的结算记在 08:15～09:15 那根，在 09:15 收盘时可见。
- 结算 08:00 发生时持有的是 07:15 那根开盘调的仓，就是 08:15 那根的上一根，与 `docs/模块/采集.md` 资金费一节的账本规则一致。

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
- **提示**：
  - `preview` 与控制台在源保留期不够时提示“目标最早只能合成到 X”。
  - `factor task apply` 的保留期预检（`cli/command/setup_retention.go`）按目标基础周期（`1h`）查保留期，但偏移数据集实际受源（如 `15m`）限制：能读到源频率时按两者较小者判断；提示里的配置键写基础周期，不写 `1h@15m`。
- “不落源数据、直接从行情源按 15m 取历史再合成”可以把存储代价降到只存目标，但要新建一条补历史路径，本期不做（第 9 节）。

## 6. 下游改造清单

### 6.1 解析失败会静默放过的地方（逐条改，各补一条用偏移频率的测试）

| 位置 | 现状 | 改法 |
| --- | --- | --- |
| `storage/.../primarystore/period.go` `validateSnapshotAlignment` | 解析失败 `return nil` | 改 `ParseBar`，对齐用 `Bar.Aligned`。合成不登记快照，这里只为不留静默分支 |
| `storage/.../pebble/period_progress.go` `periodWindowLower` | 解析失败返回 nil（扫全部记录） | 改 `ParseBar`，按基础周期算回看。这里扫的是直采周期账本，合成不走，只为不留静默分支 |
| `storage/.../view/follow_apply.go` | 解析失败退化为加 1 纳秒 | 改 `ParseBar`，按基础周期 |
| `packages/storagepolicy`：`barsWithin`（约 313 行 `f, _ :=`）、`fallbackStandard`、`sortedKeys`、`DeriveViewMaxAge`、`ResolveViewMaxAge` | `barsWithin` 解析失败按 31 天一根算（会让 `1h@15m` 的保留期预检误拒）；View 两个函数直接拒绝 `@` | 都先 `ParseBar` 取基础周期再算或查；配置键不允许写 `@`（保留期、View 上限按基础周期配） |
| `strategy/internal/dsl/holding.go` 锚点检查 | 解析失败直接跳过 | 改 `ParseBar`，锚点必须 `Bar.Aligned`：`1h@15m` 的锚点要在 xx:15 |
| `strategy/internal/dsl/sources.go`（主帧约 125 行、来源自身 `source.Bar` 约 119 行） | `main, _ :=`，时长为 0 | 改 `ParseBar`，比较基础周期时长 |
| `collector/internal/domain/collect_params.go` `normalizeFrequency` | 解析失败原样返回 | 见 3.1 第 1 条 |
| `collector/internal/planner/taskresult/result.go`（约 879 行） | 吞掉解析错误 | 改为报错 |
| Monitor `kline/kline_freshness.go`（`canonicalRuleFrequency`、`isValidKlineFrequency` 等）、`observability/overview.go` | `Normalize` 失败原样返回、`IsCanonical` 判不合法后跳过，偏移 View 的指标与新鲜度被静默丢掉 | 改 `ParseBar`/`IsCanonicalBar`；指标的 `DatasetKey.Freq` 保留完整 `1h@15m`，与 `metrics/bar_arrivals.go` 对齐 |
| 因子 `bootstrap/dataset_observer.go` | 解析失败跳过，漏报期望数据集 | 改 `ParseBar` |
| 前端 `views/factor/shared/health.ts` `freqSeconds` | 正则不认 `@`，返回 0，把落后的因子显示成“已追平” | 改用 `barSeconds` |
| 前端 `views/data/view-browse/view-browse-utils.ts` | 解析失败时预览窗退化为 1 天 | 改用 `barSeconds` |

### 6.2 其余要改的地方

| 位置 | 现状 | 改动 |
| --- | --- | --- |
| Storage 元数据 `metadata/sqlite/crud_dataset.go`、`primarystore/period.go` `validatePeriodDataset` | 数据集频率 `IsCanonical` | 改 `IsCanonicalBar` |
| Storage `pebble/period_snapshot.go`、指标 `observability/dataset_metrics.go`、`packages/report/dataset_metrics.go` | `Parse` | 改 `ParseBar`，时长按基础周期 |
| Collector 合成 `resample/frequency.go`、`engine.go`、`bar.go`、`catalog.go`、`seed.go`、`fields.go`、`preparer.go`、`triggers.go` | 定长周期、`NewEpoch`；单一源窗口；补写跟随只查相交的桶 | 第 3、4 节（平移窗口与补写跟随见 4.2 第 2 条） |
| Collector `observability/realtime_inventory.go`、`rpc/task_result_inventory.go` | 结果数据集频率、清单 | 改 `ParseBar`，时钟用 `ClockForBar` |
| Collector 资金费 `marketfetch/funding_fields.go`、`funding_cache.go` | 只支持 1h、1d；按重叠计入 | 第 4.1 节 |
| Collector 直采 `marketdata/frequency.go`、`domain/schedule.go` | 白名单 | 不放开，报错文案见 3.3 |
| 因子 `domain/frequency.go` `ParseFrequency` | `IsCanonical` | 改 `IsCanonicalBar`，返回 `Bar` |
| 因子 `periodclock`（`clock.go`、`continuous.go`、`axis.go`、`session.go`） | crypto 返回 `Continuous{}`；`Axis.Identity()` 只看有没有交易时段 | 按 C5：`AxisFor` 对带偏移的 `epoch_utc` 频率返回偏移轴，`ToAxis` 减偏移、`FromAxis` 加偏移；`Continuous` 作为轴上的零偏移时钟，`Duration` 取基础周期；`Identity()` 改为“无交易时段且偏移为 0”；`Session` 收到偏移报错 |
| 因子 `storageio/axis.go` | 用 `!sessionSpace(spaceID)` 判断，crypto 空间一律不换算 | 改为按 `axis.Identity()` 判断，Storage 读写、完成标记都经换算 |
| 因子 `recalc/service.go`（约 240 行） | 按 `axis.Identity()` 决定“严格报错”还是“吸附到交易时段” | 改按 `periodclock.IsContinuous(spaceID)`：crypto 的偏移任务补算区间不对齐时报错，不吸附 |
| 因子 `catalog/params.go` `checkPeriod`（动态调参） | 按真实时间校验周期边界 | 改用 `AxisFor(...).ToAxis` 后再校验 |
| 因子 `seriesstore/grid.go` `gridFor`、`Step` | 只认 7 个写死的频率 | 用 `ParseBar(freq).Base` 匹配网格；网格在轴上，块从轴上零点切 |
| 因子其余引擎代码（`localdata`、`recalcexec`、`continuity`、`serieswindow`、`seriessync`、`trigger/eventconsumer`、`engine/localwrite.go`） | 频率字符串比对、轴上时间 | 不改；频率字符串全程是完整写法，时间都已在边界换算。T6 用端到端测试覆盖补写变更、实时事件、本地导入三条路径 |
| 因子离线工具 `packages/factorexpr/tool/tool.go` | 按周期取整生成网格 | `--freq 1h@15m` 可用，生成网格前校验首行 `Bar.Aligned`；`factor local eval` 可离线核对偏移数据。skill 脚本 `scripts/factor_py_check.py` 的频率正则同步支持 `@` |
| 策略 `period/calendar.go`（`ParseBarDuration`、`clockFor`）、`calendar_epoch.go`、`calendar_session.go` | 自写解析（前面先整体转小写）+ `NewEpoch` | 删掉 `ParseBarDuration` 与前置转小写（`1M` 与 `1m` 不同），改用 `ParseBar`；`epochClockFor` 用 `NewEpochOffset`（偏移 0 的 `1d` 照常放行）；`calendar_session.go` 改 `ParseBar` 并拒绝偏移 |
| 策略 DSL `dsl/validate.go` `supportedBar`、锚点 | `Parse`；单市场省略 `market` 的策略与漂移池在保存时没校验锚点 | `bar` 接受偏移写法；`bar` 带偏移时在 `Validate` 统一校验普通策略与漂移池（`dsl/pool_drift.go`）的锚点 `Bar.Aligned` |
| 策略 `replay/pool.go`、`replay/runner.go`、`replay/compute.go`、`bootstrap/observer.go` | `Parse` | 改 `ParseBar` |
| 策略绑定 View | 主帧 `bar` 与 View 频率比较 | 比较完整写法：主帧 `1h@15m` 绑到 `1h` 的 View 时报“周期相同但偏移不同” |
| 策略附加来源 `input/sources.go`（`checkSourceBar`、`ExpectedViews`）、实时汇合 `trigger/gather.go`（`arrivalBarEnd`、`sweepStale`） | 来源收盘必须恰好等于主帧收盘才汇合；相位不同的来源事件被当作“对不上主帧”丢弃 | `checkSourceBar` 允许相位不同（来源周期仍须长于主帧）。运行时本来就取“最近一根已收盘”的来源行，不改。**汇合规则**：来源的一根在 `(上一根主帧收盘, 本根主帧收盘]` 内收盘时，本根主帧要等它；`arrivalBarEnd` 把来源事件映射到收盘时刻 ≥ 来源收盘的第一根主帧；`ExpectedViews` 与 `sweepStale` 用同一判断。等不齐时沿用现有语义：下一根主帧到齐时把这一根记为 `skipped(market_missing)`，不加定时器 |
| Monitor `marketclock/market_clock.go`、`config/dataset_health_policy.go`、`observability/*`、`alerttext/alerttext.go` | `Truncate(duration)`；告警标题按末字符切单位 | 改用带偏移的时钟，新鲜度按 xx:15 收盘判断；告警标题用“1h（偏移 15 分）” |
| 归档 `schedule/schedule.go`（`PartitionClose`、`PartitionUnit`、`BarSpan`）、`service/dirname.go` | 日分区收盘 = 分区结束（UTC 零点）；目录名遇 `@` 退化 | `PartitionUnit`、`BarSpan` 改 `ParseBar`；`PartitionClose` 加上偏移：`1h@15m` 的 D 日分区最后一根 23:15 在次日 00:15 收盘，分区收盘取次日 00:15；目录名按 1.1 用 `1h-15m` |
| 避让窗口 `packages/avoidwin`、CLI `command/avoid.go` | 周期封顶 30 分钟、按 UTC 纪元截断，假设收线都在 30 分钟边界上 | `Window` 加 `Offset`：频率带偏移时窗口取 `Period = 基础周期`、`Offset = 偏移`，`blocked` 按 `t − Offset` 截断再加回；不带偏移的保持原样。不用 gcd 的办法：互质偏移（如 `1h@7m`）会得到 1 分钟周期，与 60 秒的收线后窗口重叠，`Blocked` 死循环 |
| CLI `command/setup_verify.go`、`command/import.go`、`seriesformat/check.go` | `Parse`/`IsCanonical` | 改 `ParseBar`/`IsCanonicalBar` |
| Trade | 不读 K 线频率 | 不改。目标有效期由策略按收盘时刻算，自然带偏移 |
| 前端 `views/collector/task-results/task-results-model.ts`（空状态预计收盘）、`collection-tasks/resample-jobs.ts`（源任务置灰） | 只按周期算 | 计入偏移；其余见第 7 节 |

### 6.3 复查清单

改完后全仓 `rg` 复查，模式包括：

- `frequency(pkg)?\.(Parse|IsCanonical|Normalize)\(`、`ParseFrequency`、`ParseBarDuration`、`\.Duration\(\)`、`Truncate\(`、`sessionSpace`、`Identity\(\)`；
- 解析结果用 `_ :=` 丢弃错误的写法，以及“解析出错直接 return nil / 原样返回 / 返回 0”的写法；
- 前端按正则解析频率的地方（`/^(\d+)([mhd])$/` 一类）、`frequencyMinutes`、`parseFrequency`；
- skill 脚本里的频率正则。

每处要么改成 `ParseBar`，要么写明为什么只会遇到不带偏移的频率（例如直采专用路径）。

## 7. 控制台

- **新建合成任务表单**：目标频率旁加“偏移”输入，单位分钟，默认 0。
  - 输入时按 3.1 即时提示：不是源周期的倍数、不小于周期、交易时段市场不可用。
  - 提交时合成为 `1h@15m`。
- **直采任务表单**：5m～30m 的永续任务可以勾选资金费率（与 1h 相同的候选规则）。
- **合成任务输出字段**：源有 `funding_rate` 时可勾选（4.2 第 3 条）。
- **频率显示**：任务列表、采集结果、因子任务、策略实例里的频率统一用 `formatBar`，显示为“1h（偏移 15 分）”。
- **空状态**：“等待第一个目标桶收盘（预计 HH:MM）”按偏移计算。

## 8. 文档与 skill

- `docs/模块/采集.md`：
  - 第 7 节写偏移写法、校验、`funding_rate` 合成规则、历史深度与保留期的关系；
  - 资金费一节写 5m～30m 可选、结算只计入从整点开始的那一根、偏移 K 线按同序号整点桶归属；晚公布记录的自动更正写在《资金费复核与新币过滤执行计划》对应的文档改动里。
- `docs/模块/存储.md`：频率写法；保留期与 View 上限按基础周期解析。
- `docs/模块/因子.md`：可用偏移频率，引擎内部的偏移轴。
- `docs/模块/策略.md`：`bar` 可用偏移频率，混用报错，附加来源的汇合规则。
- skill：
  - `collector.md` 第 4 节改掉“合成不传播附加字段”，补偏移与资金费的例子；
  - `strategy-dsl.md` 的 `bar` 写法；
  - `strategy-migration.md`：外部框架的“小时偏移 N 分”对应 `1h@<N>m` 的合成链路（直采 15m 或 5m 并带资金费 → 合成 → 因子任务 → 策略）；
  - `factor-dsl.md` 的离线核对参数（`--freq`）。
- 文档只写通用写法，不写外部策略的名字与参数。

## 9. 不在本次范围

- `1d` 及更长周期的偏移（如按北京时间切的日线 `1d@16h`），原因见 C8。
- 交易时段市场（A 股、港股、美股）的偏移。
- 不落源数据、直接从行情源取历史再合成（第 5 节最后一条）。
- 直采任务带偏移：行情源不提供。
- `1m` 直采带资金费率。
- 偏移 K 线未收盘的实时那一根。
- 附加来源等不齐时的超时求值（沿用“下一根到齐时记跳过”）。

## 10. 已拍板事项

2026-12-11 用户确认，四项都按建议执行。

| 编号 | 问题 | 决定 |
| --- | --- | --- |
| D1 | 偏移放在频率写法里（C1），还是作为数据集的单独属性 | 放在频率里。单独属性要每个下游都去读，漏读就悄悄错位；混用两种相位时也发现不了 |
| D2 | 资金费率的做法 | 5m～30m 直采也能带 `funding_rate`，合成时求和（第 4 节）；复用现有资金费缓存与补采，不新增辅助数据集机制。2026-12-12 用户确认按外部参考实现改正归属：偏移目标按同序号的整点桶求和（第 4.2 节第 2 条） |
| D3 | 长历史怎么来 | 靠“源用直采 15m/5m + 调长保留期”（第 5 节），本期不做直接取历史的新路径；存储与 View 的代价可接受 |
| D4 | `1d` 偏移 | 本期不做（C8），需要时另开 |

## 11. 实施步骤

每步单独可测，按顺序合入同一集成分支 `feature/kline_bar_offset`，全部完成、整体审查通过后再发布。

| 步骤 | 内容 | 测试 |
| --- | --- | --- |
| T1 | 频率包：`Bar`、`ParseBar`、`IsCanonicalBar`、`Floor`/`Aligned`/`End`；`Parse` 等遇 `@` 报错；前端 `frequency.ts` 同步 | `1h@15m`、`1H@15m` → 规范、`1h@0m` → `1h`、`4h@120m` → `4h@2h`；`1h@60m`、`1d@16h`、`1w@1h`、`30s@10s` 拒绝；`1M` 与 `1m` 区分；Go 与前端同一组用例 |
| T2 | `barclock` 新增 `NewEpochOffset`、`ClockForBar`、`ValidateBarSource`，现有函数不动 | 序号连续；`Between` 跨天；`LatestClosed` 在 xx:14:59 与 xx:15:00 的取值；`SourceTimes` 返回 4 根 15m；偏移 0 与 `NewEpoch` 逐项一致（含 `1d`） |
| T3 | Storage、`packages/storagepolicy`、`packages/report`：数据集频率、完成标记、周期账本回看、保留期与 View 上限、指标 | 建 `1h@15m` 数据集；xx:15 的完成标记能被正确定稿；保留期、View 上限、`barsWithin` 按 `1h` 算 |
| T4 | 资金费：`fundingHours` 改口径、`FundingFieldSpecs` 扩频率、SCF 与补历史执行端核实、15m 推送与拉取实测 | 15m 的 08:00 那根有值、08:15/08:30/08:45 为 0；结算晚几毫秒仍归 08:00 那根；1h、1d 结果与改前逐值一致；`SumFundingRates` 与缓存口径一致 |
| T5 | 合成：参数归一与校验（含 `preparer.go`）、附加字段放行、执行、事件与兜底、历史作业、补历史跟随、`funding_rate` 规则与列属性、预览新字段；CLI 与 API | 单测覆盖 3.1 每条接受与拒绝；`1H@15m` 与 `1h@15m` 定义哈希相同；源行 `funding_rate` 为空时目标为空；端到端 `15m → 1h@15m`：历史作业 3 天每个标的每天 24 根、开盘分钟都是 15、每根资金费等于同序号整点桶（开盘时刻向前取整到整点的那一小时）四根 15m 之和、目标列带 `fill=zero`；`1h@15m → 4h@15m` 的资金费等于四根源行之和；窗口缺源行（含确认缺失）时只这一列为空；源 15m 的 08:00 那根补写后，`1h@15m` 的 08:15 那根被重合成；`1h@15m → 4h@15m` 可建；实时桶在 xx:15 后 5 秒内写满并上报完成 |
| T6 | 因子：`ParseFrequency`、`periodclock` 偏移轴与 `Identity`、`storageio` 换算、`grid.go`、补算对齐、动态调参校验、离线工具与核对脚本 | 在 `1h@15m` 数据集上建因子任务，结果 `data_time` 在 xx:15；上游补写变更能触发重算；实时事件能触发计算；本地导入与 Storage 读回键一致；补算传 07:00 报错（不吸附）；离线 `eval` 与线上逐值一致 |
| T7 | 策略：`bar` 解析与 DSL 全部校验、时钟、锚点（含漂移池）、附加来源与实时汇合、View 绑定检查、回放（含现算） | 锚点 07:15 通过、07:00 拒绝；23:15 那根归当天（holding 日历）；主帧 `1h@15m` 绑 `1h` View 报错；回放与现算回放每期 `bar_end` 在 xx:15；附加 `1d` 来源：收盘在次日 00:15 的那根主帧（23:15 开盘）等到 D 日日线（D+1 00:00 收盘）后求值，日线缺失时下一根到齐后记跳过 |
| T8 | Monitor、归档、避让窗口与 `--avoid`、CLI 导入与 `setup verify` | 新鲜度按 xx:15 判断，偏移 View 的指标与告警标题正常；D 日分区含 23:15 那根，且次日 00:15 后才可导出，目录名 `1h-15m`；`--avoid 1h@15m` 避开 xx:15 前后；`1h@7m`、`3h@45m` 下 `Blocked` 不死循环且不漏 |
| T9 | 控制台：偏移输入与即时提示、资金费勾选、合成输出字段、频率显示、空状态、因子健康与 View 预览 | 前端单测：提示规则、`formatBar`、`barSeconds`、候选过滤、编辑抽屉不清掉 `funding_rate` |
| T10 | 文档与 skill（第 8 节） | `make test-skill-contracts test-docs-architecture` |
| T11 | 按 6.3 复查；独立 Agent 审查整个分支 | 全量 `go test ./...`、前端测试、CI |

## 12. 验收

在 crypto 空间全新部署后：

1. **数据**：
   - 建永续直采 15m 任务（带 `funding_rate`，保留期先调到 400 天），补历史完成；
   - 建合成任务 `15m → 1h@15m`。
   - 抽 3 个标的、3 天：每天 24 根，开盘时刻都在 xx:15；OHLCV 与 15m 手算一致；资金费等于开盘时刻所在整点那一小时内的结算之和（08:15 那根是 08:00 的结算），与币安逐笔核对。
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
