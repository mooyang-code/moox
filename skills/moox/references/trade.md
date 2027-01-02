# 交易运维与操作指南（Trade）

本指南覆盖 MooX 交易模块（`trade`）的完整操作：核心概念、多市场模拟盘（加密 / A 股 / 港股 / 美股）、实盘与测试网接入、下单、资金与风控设置、人工下单/撤单/清仓、下架与钱包划转处理，以及组合绩效/现金流/标签/敞口/日报全套命令。

> **安全边界与铁律**
> - 凡会改动账户、组合、设置或产生订单的写命令默认**只预览**，加 `--yes` 才真正执行。
> - **实盘账户（`ACCOUNT_ENVIRONMENT_PRODUCTION`）与真实下单、清仓、解除下架禁止前，必须把预览内容清楚展示给用户并获得明确同意**，严禁代用户决定。
> - 交易所密钥的增删改启停只能在 Web 管理台「系统设置 › 密钥管理」完成，用 `./bin/moox-cli secret open`（或 `./bin/moox-cli console open secrets`）弹出浏览器让用户填写；Agent 仅用 `./bin/moox-cli secret list` / `secret show` 查脱敏元信息。

---

## 1. 核心概念与约束

| 对象 | 说明 | 关键规则 |
| --- | --- | --- |
| **执行账户**（`TradingAccount`） | 实际对接交易所或本地模拟撮合的账户 | 分为模拟盘（`EXECUTION_MODE_PAPER`）和实盘/测试网（`EXECUTION_MODE_LIVE`）。同一把交易所密钥（交易所 + 环境 + `credential_secret_id`）只能有一个启用的实盘账户；开通永续（`swap`）结算币必须是 `USDT`，保证金模式一律全仓 `CROSS`。 |
| **组合账户 / 逻辑账户**（`LogicalAccount`） | 策略资金单元，由一个或多个同环境、同结算币的执行账户组成 | 三值环境：`ACCOUNT_ENVIRONMENT_PAPER`（模拟盘）、`ACCOUNT_ENVIRONMENT_TESTNET`（测试网）、`ACCOUNT_ENVIRONMENT_PRODUCTION`（实盘）。成员可跨交易所或来自不同子账户，可交易市场为启用成员市场的并集；一个执行账户最多属于一个组合。 |
| **控制模式**（`control_mode`） | 决定谁可以控制组合下单 | `CONTROL_MODE_STRATEGY`（策略驱动，默认；**新建后默认处于 `PAUSED` 暂停态**，必须手动 `trade logical resume` 才会开始下单）；`CONTROL_MODE_MANUAL`（自主下单，无暂停态，拒绝策略目标）。 |
| **订单来源**（`owner_type`） | 服务端自动标记，用于审计与筛选 | `TARGET`（策略目标子单）、`OPERATOR`（人工下单/清仓/风控减仓/下架清仓）、`SYSTEM`（BNB 补买、稳定币调平）、`EXTERNAL`（交易所外部订单）。 |
| **账户类型**（`account_mode`） | 实盘账户检测写入 | `BINANCE_STANDARD`（币安普通账户，现货与合约双钱包，自动划转/归集）、`BINANCE_PORTFOLIO_MARGIN`（币安统一账户）、`OKX_UNIFIED`（OKX 统一账户）。 |

常用环境与状态枚举（CLI 参数严格区分大小写）：
- `--exchange`：`binance`、`okx`、`ashare`、`hkex`、`usstock`
- `--market-type`：`spot`、`swap`、`equity`
- `--execution-mode`：`EXECUTION_MODE_PAPER`、`EXECUTION_MODE_LIVE`
- `--environment`：`ACCOUNT_ENVIRONMENT_PAPER`、`ACCOUNT_ENVIRONMENT_TESTNET`、`ACCOUNT_ENVIRONMENT_PRODUCTION`
- `--status`（执行账户）：`ENABLED`、`DISABLED`、`ERROR`

---

## 2. 模拟盘端到端接入（加密 / A 股 / 港股 / 美股）

模拟盘与实盘共用同一套“建执行账户 → 建组合 → 加入成员 → **恢复组合自动执行** → 绑定策略实例 → 开始下单（试运行转正式）”流程：

### 2.1 四市场模拟盘参数与规则差异

| 市场 | `--space-id` | `--exchange` | `--markets` | `--settlement-asset` | 关键规则与差异 |
| --- | --- | --- | --- | --- | --- |
| 加密货币 | `crypto` | `binance` / `okx` | `'["spot"]'` / `'["swap"]'` / `'["spot","swap"]'` | `USDT` | 7×24 全天交易；永续须传 `--margin-mode CROSS` 与 `--leverage`（1～20，建后不可改；多子账户组合建议 2 倍防单所标的资金不足）；币安模拟盘自动按公开接口结算资金费率，OKX 模拟盘不结算资金费。 |
| A 股 | `stockcn` | `ashare` | `'["equity"]'` | `CNY` | 仅模拟盘；交易时段 09:30–11:30、13:00–14:57（15:00 收盘撤单）；**T+1**（当日买入次日可卖，资金顺延不阻塞）；整手（主板 100 股、科创板 ≥200 股/1 股递增、北交所 ≥100 股/1 股递增）；含涨跌停与 ±2%/10 tick 价格笼子；自动按 09:15 后快照做红利再投资除权除息；默认佣金 0.025%（最低 5 元）+ 卖方印花税 0.05% + 过户费 0.001%。 |
| 港股 | `stockhk` | `hkex` | `'["equity"]'` | `HKD` | 仅模拟盘；标的仅限 `hk_hsi` 恒生指数成分；**T+0**，无涨跌停；每手股数按腾讯实时快照逐只自动拉取；港交所分档价位表；无真实盘口，建户建议填 `--slippage-bps 5`～`10` 模拟买卖价差；默认佣金 0.03%（最低 3 港元）+ 印花税 0.1% 等。 |
| 美股 | `stockus` | `usstock` | `'["equity"]'` | `USD` | 仅模拟盘；标的仅限 `us_spx` 标普 500 启用成员；**T+0**，无涨跌停，1 股起买按 1 股递增（不支碎股，不足 1 股视作已满足）；纽约时间 09:30–16:00（半日市 13:00）；无盘口，建户可填滑点；默认佣金 0.01%（最低 1 美元）+ 卖方 SEC 费。 |

> **股票模拟盘防坑**：股票组合的 `order_mode` 必须保持默认的 `PSEUDO_MARKET`（限价 IOC），改成 `MARKET` 会被后端拒绝：市价单不受涨跌停、价格笼子和港股价位表约束。

### 2.2 完整命令串联示例

以下以加密货币永续模拟盘为例（股票把 `--space-id`、`--exchange`、`--markets`、`--settlement-asset` 替换为上表对应值，且不传 `--margin-mode` 和 `--leverage`）：

```bash
# 1. 创建模拟执行账户（默认预览，确认后加 --yes）
./bin/moox-cli trade paper create --space-id crypto \
  --account-name "模拟合约主账户" --exchange binance \
  --markets '["swap"]' --settlement-asset USDT --margin-mode CROSS \
  --initial-balance 100000 --leverage 2 --order-retention-days 5 --yes

# 2. 创建策略驱动的模拟组合账户（记下返回的 logical_account_id）
./bin/moox-cli trade logical create --space-id crypto \
  --name "模拟动量组合" --environment ACCOUNT_ENVIRONMENT_PAPER \
  --settlement-asset USDT --control-mode CONTROL_MODE_STRATEGY --yes

# 3. 将执行账户加入组合（--enabled 与 --priority 每次必填）
./bin/moox-cli trade logical add-member --space-id crypto \
  --logical-account-id <组合ID> --account-id <执行账户ID> \
  --enabled --priority 1 --yes

# 4. 【关键必做】新建策略组合默认处于 PAUSED 状态，必须恢复自动执行才会下单！
./bin/moox-cli trade logical resume --space-id crypto \
  --logical-account-id <组合ID> --yes

# 5. 策略实例绑定该组合并启用后，先通过影子目标观察，再确认转正式执行
./bin/moox-cli trade shadow list --space-id crypto --instance-id <策略实例ID>
./bin/moox-cli strategy instance confirm --space-id crypto --instance-id <策略实例ID> --yes
```

> **重要提醒**：`trade logical create` 新建的策略驱动组合**默认暂停**（暂停原因“新建的组合账户，等待恢复自动执行”）。如果不执行第 4 步 `trade logical resume`，组合会正常接收目标但**永远不会下单**！

### 2.3 模拟账户维护与关闭

- 模拟账户创建后，初始资金、费率、滑点和永续杠杆均**不可修改**；唯一可随时修改的是订单与成交明细保留天数（默认 5 天，0 不清理，1～365）：
  ```bash
  ./bin/moox-cli trade account update --space-id crypto --account-id <执行账户ID> --order-retention-days 30 --yes
  ```
- 关闭模拟账户（不可逆，需先移出组合，且该名称仍被占用不可复用）：
  ```bash
  ./bin/moox-cli trade logical remove-member --space-id crypto --logical-account-id <组合ID> --account-id <执行账户ID> --yes
  ./bin/moox-cli trade paper close --space-id crypto --account-id <执行账户ID> --yes
  ```

---

## 3. 实盘与测试网接入全流程

### 3.1 开启实盘总开关（生产实盘前置）

默认部署中 `modules/trade/config/app.yaml` 的 `runtime.live_trading_enabled` 为 `false`，启用 `ACCOUNT_ENVIRONMENT_PRODUCTION` 实盘账户或发实盘单会被直接拒绝（测试网与模拟盘不受此开关限制）。

需要开启生产实盘时，在 `moox.toml` 中添加覆盖项并重新部署交易机：

```toml
[overrides."trade"."app.yaml"]
"runtime.live_trading_enabled" = true
```

```bash
./bin/moox-cli setup deploy --file ./moox.toml --host trading --component trade
```

> **测试网冒烟前置（生产实盘强烈建议）**：首次接入新交易所/环境或改动交易执行代码后，应由用户在测试网或小额环境验证完整生命周期（源码仓库提供由人工运行的 `modules/trade/scripts/testnet-smoke.sh`，Agent 绝不代用户执行真实资金冒烟下单）。

### 3.2 在 Web 管理台录入交易所密钥

交易所密钥不放在 `moox.secrets.toml`，必须由用户在 Web 管理台「系统设置 › 密钥管理」录入：

```bash
./bin/moox-cli secret open    # 弹出浏览器直达 /#/settings/secrets
```

录入规范：
- **分类**：`exchange`（交易所）
- **提供方**：小写交易所名 `binance` 或 `okx`
- **额外配置（`extra_config`）**：
  - `environment`：`production` 或 `testnet`
  - OKX 必填 `passphrase`
  - 若专门给 Collector 做币安现货下架检测用的只读 Key，勾选“只读”（写入 `"readonly":"true"`），Trade 会拒绝用只读 Key 建执行账户。

录入后用只读命令取回 `secret_id`（输出已打码）：

```bash
./bin/moox-cli secret list --category exchange
```

### 3.3 检测密钥 → 建户 → 设杠杆 → 入组 → 恢复

```bash
# 1. 只读检测密钥的账户类型、权限、持仓模式与本机时钟偏差（不落库、不下单）
./bin/moox-cli trade inspect-credential \
  --exchange binance --environment ACCOUNT_ENVIRONMENT_PRODUCTION \
  --credential-secret-id <密钥ID> --markets '["spot","swap"]'

# 2. 新建实盘（或测试网）执行账户（阻断项未通过时会被服务端拒绝）
./bin/moox-cli trade account create --space-id crypto \
  --name "币安实盘主户" --exchange binance \
  --markets '["spot","swap"]' --settlement-asset USDT \
  --environment ACCOUNT_ENVIRONMENT_PRODUCTION \
  --credential-secret-id <密钥ID> --yes

# 3. 开通永续时设置默认杠杆（"*" 表示账户默认，也可指定单标的）
./bin/moox-cli trade account leverage --space-id crypto \
  --account-id <执行账户ID> --instrument-id '*' --leverage 2 --yes

# 4. 新建组合并加入成员（若账户里已有需要由策略接管的仓位，加 --adopt-existing-exposure）
./bin/moox-cli trade logical create --space-id crypto \
  --name "实盘趋势组合" --environment ACCOUNT_ENVIRONMENT_PRODUCTION \
  --settlement-asset USDT --control-mode CONTROL_MODE_STRATEGY --yes

./bin/moox-cli trade logical add-member --space-id crypto \
  --logical-account-id <组合ID> --account-id <执行账户ID> \
  --enabled --priority 1 --adopt-existing-exposure --yes

# 5. 核对风控参数（第 4 节）无误后，经用户确认再恢复自动执行
./bin/moox-cli trade logical resume --space-id crypto --logical-account-id <组合ID> --yes
```

日常账户巡检与维护：
- `./bin/moox-cli trade account list --space-id crypto` / `trade account show --space-id crypto --account-id <ID>`
- `./bin/moox-cli trade account sync --space-id crypto --account-id <ID>`：立即向交易所全量同步余额、持仓与挂单
- `./bin/moox-cli trade account reinspect --space-id crypto --account-id <ID> --yes`：手动复查账户类型与权限（**有风险**：发现阻断项会连带暂停所在组合）
- `./bin/moox-cli trade capabilities --space-id crypto --account-id <ID>` / `trade instruments --space-id crypto --account-id <ID>`：查看账户执行能力与可下单标的列表

> **密钥检测常见阻断项**：密钥带提现权限、本机时钟偏差 ≥3 秒（`clock_skew`）、合约处于双向持仓模式（须切单向持仓）、币安普通账户同时开现货与合约却缺万向划转权限、OKX 现货模式开通永续、疑似开通统一账户前建的旧密钥。

---

## 4. 下单、资金与风控设置

`trade logical order-settings` 和 `trade logical fund-settings` **内置 Merge 机制**：仅修改传入的 Flag，其余已存配置原样保留；修改前均默认预览，加 `--yes` 保存并立即对后续收敛生效。

### 4.1 下单设置（`trade logical order-settings`，全部 15 项）

| Flag | 默认值 | 范围 / 可选值 | 说明 |
| --- | --- | --- | --- |
| `--rebalance-threshold-mode` | `TARGET_RATIO` | `TARGET_RATIO`、`POSITION_RATIO`、`EQUITY_RATIO`、`ALWAYS` | 调仓免调阈值模式（建仓、清仓、反向持仓不受限） |
| `--rebalance-threshold-ratio` | `0.05` | `[0, 1]` | 调仓阈值比例（0.05 表示 5%） |
| `--min-notional-spot` | `10` | `>= 0` | 现货最小下单额（与交易所门槛取大；差额低于此值视作已满足不阻塞） |
| `--min-notional-swap` | `5` | `>= 0` | 永续最小下单额（合约减仓/清仓例外，低于门槛也照常下） |
| `--max-child-notional` | `100000` | `(0, 1000000]` | 单笔子单金额上限（股票高价股不足一手时自动按一手下） |
| `--randomize-split` | `false` | bool | 开启后子单金额在上限的 50%～100% 之间按确定性种子随机拆单 |
| `--batch-interval-seconds` | `0`（默认） | `0`～`3600` | 分批下单间隔秒数（0 表示实盘 1s / 模拟盘 0.3s） |
| `--order-mode` | `PSEUDO_MARKET` | `PSEUDO_MARKET`、`MARKET` | 伪市价（限价 IOC，逐轮加滑点）或市价单（股票组合不接受 `MARKET`） |
| `--slippage-step` | `0.015` | `(0, 0.5)` | 伪市价单每次追加的滑点步长 |
| `--slippage-max` | `0.06` | `>= slippage-step` 且 `< 0.5` | 伪市价单滑点上限 |
| `--max-attempts` | `4` | `1`～`10` | 伪市价连续未完全成交的最大尝试次数 |
| `--resting-ratio` | `0` | `[0, 1]` | 限价 GTC 挂单金额占比（超单笔上限时仅首片挂单；默认仅调仓/加减仓生效） |
| `--resting-ttl-seconds` | `0` | `0`～`604800` | 挂单寿命秒数（0 表示保留到下份目标到达或过期；开启建仓/清仓挂单时须 5～3600 秒） |
| `--resting-allow-open` | `false` | bool | 允许普通建仓（0 → 非 0）先挂单；须 `--resting-ratio > 0` 且寿命 5～3600 秒（配对目标与有交易时段的日线组合自动退回吃单） |
| `--resting-allow-close` | `false` | bool | 允许单成员普通清仓先挂单；**会延迟策略 `stop`/`hold.exit` 出场**，风控/下架/配对退场/多成员清仓仍强制吃单 |

```bash
./bin/moox-cli trade logical order-settings --space-id crypto --logical-account-id <组合ID> \
  --rebalance-threshold-mode TARGET_RATIO --rebalance-threshold-ratio 0.05 \
  --max-attempts 4 --yes
```

### 4.2 资金设置（`trade logical fund-settings`，全部 8 项）

| Flag | 默认值 | 范围 / 格式 | 说明 |
| --- | --- | --- | --- |
| `--reserve-ratio` | `0` | `[0, 1)` | 资金预留比例（换算目标时从权益扣除，如 `0.05` 表示留 5%） |
| `--bnb-reserve-amount` | `0`（关闭） | **`0` 或严格 `> 10`（单位 USDT！）** | **每个币安生产实盘执行账户**保留的 BNB 市值（USDT）。统一账户目标为 N，普通账户仅维护现货钱包且目标为 N/2（合约钱包 BNB 需自行转入） |
| `--bnb-discount` | `false` | bool | 开启币安生产账户 BNB 抵扣手续费开关（只开不关） |
| `--dust-convert` | `false` | bool | 定期把受管现货零头（< 5 USDT，不含用户原有未交易币）兑成 BNB（仅币安生产实盘） |
| `--dust-convert-interval-days` | `15` | `1`～`365` | 零头兑 BNB 间隔天数 |
| `--stablecoin-margin` | 空 | JSON 映射 | 稳定币保证金目标比例（仅币安生产统一账户；须含结算币且和为 1），如 `'{"USDT":"0.7","USDC":"0.3"}'` |
| `--margin-coins` | 空 | JSON 映射 | 保证金币固定 U 值映射（不含结算币、非负），如 `'{"WBETH":"5000"}'` |
| `--arbitrage-base-assets` | 空 | 逗号分隔或重复 | 套利底仓资产列表（不纳入策略调仓与整组清仓） |

```bash
./bin/moox-cli trade logical fund-settings --space-id crypto --logical-account-id <组合ID> \
  --reserve-ratio 0.05 --bnb-reserve-amount 50 --bnb-discount --yes
```

### 4.3 风控（`trade risk`）

风控设置分空间默认和组合单独设置两级，口径与已知差别见仓库 `docs/模块/交易.md` 5.5 节。

**触发规则**（组合按规则整条覆盖默认）：

| 规则 | 判断 | 默认 |
| --- | --- | --- |
| `daily_loss_ratio` / `daily_loss_amount` | 分钟权益点的当日亏损比例 / 金额（结算币） | 关闭 |
| `drawdown` | 分钟权益点的最大回撤 | 关闭 |
| `margin_ratio` | 币安普通账户的 总权益 ÷ 合约持仓名义，不高于阈值触发 | 开启，阈值 0.5 |
| `unified_mmr` | 币安 / OKX 统一账户 `uniMMR`（OKX 为 `mgnRatio`），低于阈值触发 | 开启，阈值 1.5 |

动作：`ALERT` 只告警；`PAUSE` 限制开仓并暂停；`PAUSE_REDUCE`（只用于两条保证金规则，保证金规则的默认动作）再按 `reduce_ratio`（默认 0.1）同比例减仓；`PAUSE_FLATTEN` 再清仓。保证金规则只对生产环境的实盘永续账户判断。

**下单前上限**（组合按字段覆盖默认）：`--max-symbol-weight` 单标的权重、`--max-gross-weight` 总敞口（权益的倍数）、`--max-leverage` 账户杠杆、`--hourly-cap-spot` / `--hourly-cap-swap` 单标的每自然小时（UTC）加仓建仓金额（JSON 映射，键为标的或 `*`；减仓不受限，超额顺延不算阻塞）。超过权重上限的策略目标整份拒绝（只减仓的目标除外）；总敞口上限同时拦人工开仓单；杠杆超过上限的开仓单被拒。

```bash
# 各组合数值、上限、是否限制开仓与清仓进度
./bin/moox-cli trade risk status --space-id crypto
# 触发记录（记录 ID 用于解除）
./bin/moox-cli trade risk events --space-id crypto --active-only
# 查看与修改设置（不带组合 ID 是空间默认；settings set 只改给出的规则和上限，规则整条替换、上限按字段替换）
./bin/moox-cli trade risk settings show --space-id crypto --logical-account-id <组合ID>
./bin/moox-cli trade risk settings set --space-id crypto \
  --rules '[{"rule":"daily_loss_ratio","enabled":true,"limit":"0.05","action":"PAUSE"}]' --yes
./bin/moox-cli trade risk settings set --space-id crypto --logical-account-id <组合ID> \
  --rules '[{"rule":"unified_mmr","enabled":true,"limit":"2","action":"PAUSE_REDUCE","reduce_ratio":"0.15"}]' \
  --max-symbol-weight 0.5 --max-gross-weight 1.5 --max-leverage 3 --hourly-cap-swap '{"*":"50000"}' --yes
# 组合改回跟随默认
./bin/moox-cli trade risk settings set --space-id crypto --logical-account-id <组合ID> \
  --rules '[{"rule":"daily_loss_ratio","follow_default":true}]' --yes
```

解除（**须先向用户汇报亏损事实，由用户决定**）：

- 策略驱动组合：`trade logical resume --space-id crypto --logical-account-id <组合ID> --risk-event-ids <全部未解除记录 ID> --yes`，记录 ID 要与库里完全一致（含只告警）。
- 自主下单组合解除开仓限制、或对只告警记录表示已知晓：`trade risk release --space-id crypto --logical-account-id <组合ID> --event-ids <记录 ID> --note "<原因>" --yes`。

保证金减仓沿用暂停来源 `MARGIN`：减仓完成、核对保证金安全后用 `trade logical resume`（带记录 ID）恢复，恢复后保证金仍低才会再次触发。限制开仓期间只能平仓（合约只减仓、现货与股票只能卖出）；清仓进行中不能解除。解除后当日亏损和回撤从现在起重新计算。实盘组合开了清仓动作（含全部组合规则的 `PAUSE_FLATTEN`）时，出入金前先把动作改为 `ALERT`，到账后按实际时间补录（8.2 节），10 分钟后再改回。

**全部组合当日总亏损**（`trade risk total`，按空间）：同一空间、同一环境、同一结算币（如 crypto 下的 `USDT` 与 `USDC` 各自独立，stockcn 为 `CNY`，stockhk 为 `HKD`，stockus 为 `USD`）的组合分别分桶合计，不跨空间、不跨结算币、不换算汇率。只有 `daily_loss_ratio`、`daily_loss_amount` 两条规则，动作 `ALERT`、`PAUSE`、`PAUSE_FLATTEN`，默认关闭，当日起点与单组合规则一致，股票只在交易时段内判断。`settings show|set` 与 `release` 均须指定 `--settlement-asset`；`settings set` 只改给出的规则（整条替换），关掉一条规则写 `"enabled":false`。

```bash
# 本空间各（环境，结算币）分桶的合计数值、计价币、状态与停更组合（可加 --settlement-asset 过滤）
./bin/moox-cli trade risk total status --space-id crypto
./bin/moox-cli trade risk total settings show --space-id crypto --environment ACCOUNT_ENVIRONMENT_PRODUCTION --settlement-asset USDT
./bin/moox-cli trade risk total settings set --space-id crypto --environment ACCOUNT_ENVIRONMENT_PRODUCTION --settlement-asset USDT \
  --rules '[{"rule":"daily_loss_amount","enabled":true,"limit":"1000","action":"PAUSE"}]' --yes
./bin/moox-cli trade risk total events --space-id crypto --environment ACCOUNT_ENVIRONMENT_PRODUCTION --settlement-asset USDT --active-only
# 解除后各策略组合还要分别恢复自动执行
./bin/moox-cli trade risk total release --space-id crypto --environment ACCOUNT_ENVIRONMENT_PRODUCTION --settlement-asset USDT \
  --event-ids <记录 ID> --note "<原因>" --yes
```

触发后仅暂停并限制同空间、同环境、同结算币分桶内的组合开仓（不影响其他结算币组合，例如 `USDT` 触发不影响 `USDC` 组合），`PAUSE_FLATTEN` 仅对该分桶内的组合清仓；该分桶有未解除的限制开仓记录时，桶内任何组合都不能恢复。解除同样须先向用户汇报事实、由用户决定。

---

## 5. 人工下单、撤单、清仓与幂等重试

所有人工干预均生成可追踪的 `action_id`，并写入操作记录：

```bash
# 人工下单（默认市价单；限价单须同时提供 --limit-price 与 --fill-policy FILL_POLICY_GTC|IOC|FOK）
./bin/moox-cli trade order submit --space-id crypto \
  --logical-account-id <组合ID> --account-id <执行账户ID> \
  --instrument-id BTC-USDT-SWAP --market-type swap \
  --side ORDER_SIDE_BUY --quantity 0.01 \
  --order-type ORDER_TYPE_LIMIT --limit-price 80000 --fill-policy FILL_POLICY_GTC \
  --reason "人工补仓" --yes

# 撤单
./bin/moox-cli trade order cancel --space-id crypto --order-id <订单ID> --reason "撤掉旧挂单" --yes

# 组合整组暂停 / 恢复 / 清仓；单执行账户平仓
./bin/moox-cli trade logical pause --space-id crypto --logical-account-id <组合ID> --reason "临时维护" --yes
./bin/moox-cli trade logical resume --space-id crypto --logical-account-id <组合ID> --yes   # 有未解除的风控记录时加 --risk-event-ids（见 4.3）
./bin/moox-cli trade logical flatten --space-id crypto --logical-account-id <组合ID> --reason "紧急清仓" --yes
./bin/moox-cli trade account flatten --space-id crypto --account-id <执行账户ID> --reason "清仓迁出" --yes

# 追踪人工操作结果与历史
./bin/moox-cli trade action --space-id crypto --action-id <操作ID>
./bin/moox-cli trade actions --space-id crypto --logical-account-id <组合ID>
```

> **超时后的幂等重试原则**：`trade order submit` 超时时**绝对不要直接重新运行命令**（会生成新的 `action_id` 与 `client_order_id` 导致重复下单！）。必须先用 `trade actions` 和 `trade order list --logical-account-id <ID>` 查清是否已落库或发往交易所；确认未受理且要重试时，用 `--data` 显式带上原预览里的 `action_id` 与 `client_order_id`。

---

## 6. 目标执行阶段（Target Lanes）与卡单排障

Trade 收敛一份目标时严格按 **6 个阶段**顺序推进（前阶段有可下单或批额度顺延时不进入后阶段）：
1. **撤旧单与冲突检查** → 2. **减仓**（现货/股票卖出、合约减仓） → 3. **合约加仓** → 4. **币安普通账户钱包划转**（合约 → 现货） → 5. **现货/股票买入** → 6. **币安普通账户钱包归集**（多余现货 USDT → 合约）。

日常排查命令：

```bash
# 查看组合当前目标状态、各标的差额与 blocked_targets 原因
./bin/moox-cli trade logical target --space-id crypto --logical-account-id <组合ID>

# 查看当前持仓、未完成挂单、历史订单与成交
./bin/moox-cli trade positions --space-id crypto --logical-account-id <组合ID>
./bin/moox-cli trade order list --space-id crypto --logical-account-id <组合ID> --only-open
./bin/moox-cli trade order show --space-id crypto --order-id <订单ID>
./bin/moox-cli trade fills --space-id crypto --logical-account-id <组合ID>
```

常见卡单情形处置：
- **`SUBMIT_UNKNOWN` 长期卡住**（如 OKX 查单返回空数组）：该挂单会挡住后续撤旧单、过期释放与清仓。提交满 10 分钟后，到交易所核对实际成交状态，再对该单执行 `trade order cancel --order-id <ID> --yes` 强制按过期结束（不向交易所发请求，若实际已成交会由账户同步纠正持仓）。
- **进程强杀导致挂单停在 `CANCELING`**：在开启 `resting_ratio` 时可能出现，对挂单执行 `trade order cancel` 或 `trade logical flatten` 即可解开。
- **`release_orders_stuck`（过期目标挂单撤不下来超过 10 分钟）**：常见于密钥失效或账户 `ERROR` 导致会话建不起来；须先修复密钥并让账户恢复就绪，再由同步确认撤单（仅在交易所手工撤单无法消除本地挂单状态）。
- **逐仓持仓自动暂停（`isolated_position`）**：MooX 只支持全仓单向；需用户到交易所平掉或切回全仓后，再执行 `trade logical resume`。

---

## 7. 下架处理与钱包划转人工处理

### 7.1 下架名单、持仓核查、手工登记与解除禁止

Collector 每 10 分钟检测币安/OKX 下架计划并广播事件，Trade 收到后立即将标的加入全局下架名单（只减不增），并在下架前 T−24h、T−2h 自动发起策略持仓清仓。

```bash
# 查看全局下架名单、下架记录与时间线（跨空间，不需 --space-id）
./bin/moox-cli trade blocked list
./bin/moox-cli trade delist list --active-only

# 查看跨空间哪些执行账户持有某标的（含零头与模拟盘标记）
./bin/moox-cli trade holders --exchange binance --market-type swap --exchange-symbol FOOUSDT

# 手工补录交易所下架通知（补漏报或演练；演练务必加 --paper-only！）
./bin/moox-cli collector delist register \
  --exchange binance --market swap --symbol FOOUSDT \
  --delist-at 2026-12-10T08:00:00Z --paper-only --yes

# 解除下架禁止并取消进行中的下架处理（高危：解除后策略会恢复买入，须用户明确确认）
./bin/moox-cli trade blocked unblock \
  --exchange binance --market-type swap --exchange-symbol FOOUSDT --yes
```

也可通过 `./bin/moox-cli console open blocked` 打开 Web 管理台「交易管理 › 下架名单」页面可视化查看与解除。

### 7.2 币安普通账户钱包划转超时人工结束

币安万向划转无客户端幂等键；若某笔划转超过 10 分钟仍未对账出结果（触发 `attention:trade:transfer_failing` 告警），或超过 24 小时不再自动对账而阻塞当前归集：

1. 先用日志中心查询 Trade 日志取得 `transfer_id`、金额与方向：
   ```bash
   ./bin/moox-cli logs query --component trade --keyword "transfer" --since 24h
   ```
2. **必须由用户亲自登录币安核对划转记录是否实际到账**（Agent 绝不代为猜测）。
3. 按用户确认的核对结果执行（仅处理超过 10 分钟的未结记录）：
   ```bash
   # 已到账填 COMPLETED；确认未到账填 FAILED
   ./bin/moox-cli trade transfer resolve --space-id crypto \
     --transfer-id <划转编号> --result COMPLETED --note "已在币安核对到账" --yes
   ```

---

## 8. 组合绩效、收益拆解、现金流、标签、敞口与资产日报

### 8.1 绩效曲线、收益拆解与账户流水

```bash
# 单位净值曲线、多周期收益、回撤与绩效指标（--logical-account-id / --tag-id / --environment 三选一）
./bin/moox-cli trade perf --space-id crypto --logical-account-id <组合ID> --btc-denominated
./bin/moox-cli trade perf --space-id crypto --environment ACCOUNT_ENVIRONMENT_PAPER --settlement-asset USDT

# 收益拆解：手续费（按手续费资产分列）、已实现盈亏与资金费（最长 90 天）
./bin/moox-cli trade pnl --space-id crypto --logical-account-id <组合ID> \
  --start-time 2026-11-01T00:00:00Z --end-time 2026-12-01T00:00:00Z
# 输出里的 execution_costs 是策略下单的成交成本：slippage_bps 是比下单前最新成交价差多少基点，可以填进回放的滑点；
# 只有 live 为 true 的是实盘成交；live 为 false 的是模拟盘或测试网，不能用来估算实盘

# 账户资金流水（多市场且都支持流水时须填 --market-type spot|swap）
./bin/moox-cli trade bills --space-id crypto --account-id <执行账户ID> --market-type swap
```

### 8.2 现金流管理（防止出入金失真净值）

成员变更和影响受管权益的资金设置变动会自动写入 `CONFIRMED` 结构性现金流；用户手工向交易所出入金后，应确认待核对记录或补录现金流：

```bash
# 列出待核对或全部现金流（--logical-account-id 与 --tag-id 二选一）
./bin/moox-cli trade cashflow list --space-id crypto --logical-account-id <组合ID> --status PENDING_REVIEW

# 手工补录现金流（正数转入、负数转出；--account-id 可选；--occurred-at 必填，填实际到账或扣款时刻，风控按它区分出入金和亏损）
./bin/moox-cli trade cashflow create --space-id crypto \
  --logical-account-id <组合ID> --account-id <执行账户ID> \
  --value 10000 --occurred-at 2026-12-01T08:30:00+08:00 --note "追加本金" --yes

# 确认（CONFIRMED）或忽略（IGNORED）现金流（两者可互改恢复）
./bin/moox-cli trade cashflow update --space-id crypto \
  --cashflow-id <现金流ID> --status CONFIRMED --note "已核对" --yes
```

### 8.3 组合标签、跨组合净敞口、盈亏榜与单标的复盘

```bash
# 组合标签增删改与成员绑定（成员必须同环境且同结算币）
./bin/moox-cli trade tag list --space-id crypto
./bin/moox-cli trade tag create --space-id crypto --name "趋势策略组" --logical-account-ids '["<组合1>","<组合2>"]' --yes
./bin/moox-cli trade tag update --space-id crypto --tag-id <标签ID> --name "趋势策略组V2" --yes
./bin/moox-cli trade tag set-members --space-id crypto --tag-id <标签ID> --logical-account-ids '["<组合1>"]' --yes
./bin/moox-cli trade tag delete --space-id crypto --tag-id <标签ID> --yes

# 跨组合净敞口与集中度占比（--environment 与 --tag-id 二选一；默认超 30% 标预警）
./bin/moox-cli trade exposure --space-id crypto --environment ACCOUNT_ENVIRONMENT_PRODUCTION --settlement-asset USDT

# 加密货币过去 X 小时估算盈亏贡献榜（盈利/亏损前十，--window-hours 1～720，默认 24）
./bin/moox-cli trade pnl-leaders --space-id crypto --logical-account-id <组合ID> --window-hours 24

# 加密货币单标的近 N 天 1 小时公开 K 线、持仓成本线与成交打点（--days 1～90，默认 7）
./bin/moox-cli trade asset-detail --space-id crypto --asset BTC --logical-account-id <组合ID> --days 7
```

### 8.4 资产日报计划

资产日报独立推送到 Monitor 中用途为 `digest` 或 `all` 的通知渠道，**不受 `monitor mute` 告警屏蔽影响**，且 Trade 暂停期间仍照常发送：

```bash
# 列出资产日报计划
./bin/moox-cli trade digest list --space-id crypto

# 新建或整条覆盖更新（--enabled 与 --redact-amount 每次必填，防误关脱敏）
# --scope-type 支持 SPACE（--scope-id 填 PAPER/TESTNET/PRODUCTION）、LOGICAL_ACCOUNT、TAG
./bin/moox-cli trade digest upsert --space-id crypto \
  --scope-type SPACE --scope-id PRODUCTION \
  --enabled=true --timezone Asia/Shanghai --send-time 08:00 --redact-amount=false --yes

# 立即试发一条资产日报（不修改当日定时发送标记）
./bin/moox-cli trade digest trigger --space-id crypto --schedule-id <计划ID> --yes

# 删除资产日报计划
./bin/moox-cli trade digest delete --space-id crypto --schedule-id <计划ID> --yes
```
