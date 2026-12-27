# 资金费套利：从建标签到看收益

配对规则（`type: pair`）让一多一空两条腿同进同出，赚两边的资金费差。写法见 [strategy-dsl.md](strategy-dsl.md) 的“配对规则”，两份可直接改的示例在源码的 `examples/strategies/`，首次启动 crypto 空间时也会登记为策略定义（不建实例）：

| 示例 | 策略定义 ID | 两条腿 | 说明 |
| --- | --- | --- | --- |
| `funding_carry_leveraged_1h.yaml` | `default_funding_carry_leveraged_1h` | 都是永续，手工指定（ANUU 与 ANT） | 主要示例，下面按它讲 |
| `funding_carry_spot_swap_1h.yaml` | `default_funding_carry_spot_swap_1h` | 现货做多、永续做空，自动配对 | 只作写法演示：2024-12 到 2026-11 的回放扣掉手续费后年化约 3% |

`strategy list` 里没有时自己建：`strategy create --strategy-id <上表的 ID> --dsl-file examples/strategies/<示例文件>`。不要为此重跑 `setup start-space`：它会把这个空间里停用的采集任务和默认示例实例重新启用。

先跟用户说清楚：资金费会随资金进场收窄，过去的收益不代表以后；**先跑模拟盘，实盘要用户明确同意**。

## 1. 建数据

以股票类永续为例。普通加密永续已有合约任务，可以直接用带 `funding_rate` 的 1 小时任务，跳过前两步。

```bash
# 手动标签：只放要用的合约（binance_tradfi_swap 只登记标的，不要直接绑任务）
moox-cli metadata tag upsert --space-id crypto --tag-id arb_tradfi_swap --name 股票永续套利 --mode manual \
  --attribute market_type=swap --attribute sync.source=binance --create-only
moox-cli metadata tag members --space-id crypto --tag-id arb_tradfi_swap --add ANUU-USDT,ANT-USDT

# 1 小时 K 线，输出字段必须带 funding_rate
moox-cli collector task create --space-id crypto --name 股票永续小时K线 --frequency 1h --ingest stream --tag-id arb_tradfi_swap \
  --output-field open --output-field high --output-field low --output-field close \
  --output-field volume --output-field quote_volume --output-field trade_num --output-field funding_rate

# 因子任务：成员 funding_avg（最近 168 根的平均费率 × 8，即每 8 小时的平均费率）
moox-cli factor task create --space-id crypto --name 股票永续小时因子 --source-dataset-id dataset_<采集任务 ID> --frequency 1h
moox-cli factor member add --space-id crypto --task-id <因子任务> --factor-id funding_avg --status enabled
moox-cli factor task enable --space-id crypto --task-id <因子任务>
```

`funding_avg` 的定义由 `setup start-space` 登记；`factor list` 里没有时自己建：把 `params: {n: {type: int, min: 24, max: 720, default: 168}}` 与 `output: ts_mean(funding_rate, n) * 8` 两行存成文件，先 `factor category upsert --category-id funding --name 资金费类`，再 `factor create --factor-id funding_avg --name "平均资金费率（每 8 小时）" --category-id funding --spec-file <文件>`（名称、分类要与默认定义一致，否则以后导入默认因子会报冲突）。

等历史补齐后用 `factor task status` 确认能计算；`funding_avg` 要攒满 168 根才有值。

## 2. 先回放

```bash
# 原样用示例时跳过前两条，<策略> 直接写 default_funding_carry_leveraged_1h；要改写法，把 DSL 存成 s.yaml 改好再建
moox-cli strategy validate --space-id crypto --dsl-file s.yaml --factor-task swap=<因子任务>
moox-cli strategy create --dsl-file s.yaml
moox-cli strategy replay start --space-id crypto --strategy-id <策略> --factor-task swap=<因子任务> \
  --from <起点> --to <终点> --swap-fee-bps 5 --funding-column funding_rate --rebalance-threshold 0.02
```

- `--funding-column` 填**原始的** `funding_rate`，填成 `funding_avg` 会放大 8 倍。
- `--rebalance-threshold` 填组合实际用的调仓阈值；不写就是每根精确调仓，手续费会高估很多。
- 指标里 `total_funding` 是资金费净收入，`total_fee` 是手续费，剩下的是价差。
- 区间短于一个月的结果只能用来比较写法，不能当预期收益。

## 3. 开模拟盘

```bash
moox-cli trade paper create --space-id crypto --account-name <名称> --exchange binance --initial-balance 10000 \
  --leverage 2 --margin-mode CROSS --markets '["swap"]' --order-retention-days 0 --yes
moox-cli trade logical create --space-id crypto --name <名称> --control-mode CONTROL_MODE_STRATEGY --environment ACCOUNT_ENVIRONMENT_PAPER --yes
moox-cli trade logical add-member --space-id crypto --logical-account-id <组合> --account-id <账户> --enabled --priority 1 --yes
moox-cli trade logical order-settings --space-id crypto --logical-account-id <组合> \
  --rebalance-threshold-mode TARGET_RATIO --rebalance-threshold-ratio 0.02 --max-child-notional 2000 --yes
moox-cli strategy instance create --space-id crypto --strategy-id <策略> --factor-task swap=<因子任务> --logical-account-id <组合>
```

再 `strategy instance enable`、看过影子目标后 `strategy instance confirm`，最后 `trade logical resume`。

- **订单保留天数要设 0（不清理）**：收益拆分从成交明细算，默认 5 天清理后价差就算不出来。套利的成交很少，不会占多少空间。
- 组合只能有一个启用的成员账户，否则两条腿的保证金不能互相抵扣。
- 单笔上限按盘口深浅设，盘口薄的合约要小；不要给套利组合设很小的每小时额度，会被当成下不了单而退回。

## 4. 参数怎么选

| 参数 | 建议 | 原因 |
| --- | --- | --- |
| 看多久的平均费率 | 7 天（默认 168 根）或更长 | 按单次费率开平，手续费会超过资金费 |
| 出场 | 平均费率转负才平 | 少进出 |
| 成交额条件 | 写在 `hold.entry`，不写 `filter` | 写在 `filter` 里会在门槛附近反复开平 |
| `ratio` | 空腿名义 ÷ 多腿名义；2 倍杠杆 ETF 对底层用 2 | 让涨跌抵消 |
| 总仓位 | 永续对永续不超过 1.5 倍 | 2 倍时普通账户的保证金率正好是默认阈值 0.5，会马上触发减仓；开始下单时页面会提示 |
| 调仓阈值 | 2% 左右 | 小了手续费多，大了两条腿偏得多 |

## 5. 看收益与状态

```bash
moox-cli trade pairs --space-id crypto --logical-account-id <组合>
```

管理台在组合详情的“配对”页签看同样的内容（只有配对组合才显示）。实盘的资金费要翻交易所流水，页签不自动刷新，也不要用脚本频繁调用这条命令。

- 净收益 = 资金费 + 价差 − 手续费，从最早一笔还留着的成交算起。价差是两条腿涨跌相抵后的盈亏，**不要用成交记录里的“已实现盈亏”相加**：现货成交那一列恒为 0。
- `note` 不为空说明有一项算不全（成交已清理、取不到现价、资金费没取全），这时不给净收益。
- 核对资金费：`trade ledger` 的 `FUNDING_FEE` 逐笔对交易所公布的费率。

## 6. 出问题怎么处理

| 状态或告警 | 含义 | 处理 |
| --- | --- | --- |
| 两腿不平 | 比例明显偏离，或只有一条腿 | 建仓的几秒内正常；持续几分钟看 `trade order list` 的拒单原因 |
| 已退回，暂不加仓（`pair_unbalanced`） | 一条腿下不了单超过 2 分钟，另一条腿已退到相同进度，24 小时后再试 | 查资金、最小下单额、每小时额度；修好后等冷却结束，重启 Trade 也会清掉冷却 |
| 有一条腿停牌 | 两条腿都不动 | 等恢复；已公告下架的会自动两条腿一起平掉 |
| 平仓中很久 | 退出策略的一对还有一条腿没平掉 | 到交易页人工平掉这条腿；动手前确认它不在当前目标里 |

实盘前另外确认：账户能交易股票类永续（币安要单独签协议，由用户自己签）；现货对永续只支持币安统一账户；账户里没有手工的同标的持仓。
