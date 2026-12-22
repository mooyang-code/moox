// Package margin 是风控的保证金率部分：按账户快照算保证金率读数，执行按比例减仓、归集，并把减仓结果写回暂停状态。
// 阈值、动作和触发记录由上层的风控服务决定。
//
// 口径（币安、OKX 生产环境、已启用且就绪的实盘永续账户）：
//   - 币安普通账户（BINANCE_STANDARD，规则 margin_ratio）：交易所总权益 ÷ 合约持仓名义，不高于阈值（默认 0.5）时触发。总权益取账户快照的
//     ExchangeEquity：现货快照不填这个字段，多市场合并时相加，所以普通账户上它就是合约接口的 totalMarginBalance（钱包余额 + 未实现盈亏 +
//     多资产模式下的抵押，正是币安决定强平的口径，保证金币手工划到合约钱包的部分也算在内）。持仓名义 = Σ 持仓数量绝对值 × 标记价
//     （没有标记价用开仓均价）。计划 4.6 的“策略权益不用交易所总权益”指的是换算目标的权益，不是这里的风控读数。
//   - 币安统一账户（BINANCE_PORTFOLIO_MARGIN）与 OKX 统一账户（OKX_UNIFIED，规则 unified_mmr）：
//     uniMMR / mgnRatio 低于阈值（默认 1.5）时触发；交易所给了 uniMMR（币安 papi account 的 uniMMR 或 OKX 的 mgnRatio，
//     写在快照的 UniMMR）就直接用它比阈值，只有它为空才退回折算后有效保证金权益（ExchangeEquity）÷ 维持保证金（MaintenanceMargin）：
//   - 币安统一账户：accountEquity ÷ accountMaintMargin；
//   - OKX 跨币种/组合保证金（acctLv=3/4）：顶层折算后权益 adjEq ÷ 顶层维持保证金 mmr（绝不用未打折的 totalEq）；
//   - OKX 合约/单币种保证金（acctLv=2）：结算币全仓权益（details[USDT].eq - isoEq）÷ details[USDT].mmr。
//   - 分母为零或数据缺失（没有持仓、维持保证金或有效保证金权益没填、快照太久没更新）一律不触发：数据不全时不能凭空减仓。
//     普通账户的总权益填了但不大于 0（亏光甚至穿仓）是最危险的情况，有合约持仓就触发。
//   - 没就绪的账户这一轮不判断，但快照太久没更新的告警照发。
//   - 账户类型还没有检测写入（依赖交易所检测任务 T5）的实盘永续账户不监控、告警一次。
//   - 测试网和模拟盘不监控。
package margin

import (
	"fmt"
	"strings"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/risksettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

// Reading 是一个执行账户这一轮的保证金率读数。
type Reading struct {
	AccountName string
	// Rule 是读数适用的规则：普通账户是 margin_ratio，统一账户是 unified_mmr。
	Rule  risksettings.Rule
	Value shared.Decimal
	// PointTime 是账户快照的时刻（Unix 毫秒）。
	PointTime int64
	// FromUniMMR 为真表示 Value 直接取自交易所给的 uniMMR；Computed 是用总权益 ÷ 维持保证金自己算的值（算不出来为零），
	// 两个值都写进日志，V3 实测时对照。
	FromUniMMR bool
	Computed   shared.Decimal
}

// Breached 报告读数是否触发：普通账户不高于阈值就触发，统一账户低于阈值才触发。
func (r Reading) Breached(threshold shared.Decimal) bool {
	if r.Rule == risksettings.RuleUnifiedMMR {
		return r.Value.Cmp(threshold) < 0
	}
	return r.Value.Cmp(threshold) <= 0
}

// Describe 只用在日志里（比值是变化的数字，不进暂停原因和告警详情）。
func (r Reading) Describe(threshold shared.Decimal) string {
	if r.Rule == risksettings.RuleUnifiedMMR {
		source := "总权益 ÷ 维持保证金（交易所没给 uniMMR）"
		if r.FromUniMMR {
			source = "交易所的 uniMMR"
		}
		return fmt.Sprintf("%s：%s %.4f 低于阈值 %s（自己用 accountEquity ÷ accountMaintMargin 算 %.4f）", r.AccountName, source, r.Value.Float64(), threshold, r.Computed.Float64())
	}
	return fmt.Sprintf("%s：总权益 ÷ 持仓名义 = %.4f，不高于阈值 %s", r.AccountName, r.Value.Float64(), threshold)
}

// UnsupportedNote 说明范围内的账户为什么没有被监控（固定文字，没有被跳过时为空串）。
func UnsupportedNote(account store.TradingAccountRecord) string {
	if !account.MarginMonitorScope() {
		return ""
	}
	if exchange.AccountMode(account.AccountMode) == exchange.AccountModeUnspecified {
		return "账户类型还没有检测写入（依赖交易所检测），保证金率监控对这个账户不生效"
	}
	return ""
}

// Read 算出一个账户的保证金率读数；数据不全（分母为零、没有持仓、有效保证金权益没填）时 ok 为假，不触发。
func Read(account store.TradingAccountRecord, positions []store.PositionRecord) (Reading, bool) {
	reading := Reading{AccountName: account.Name, PointTime: account.LastSyncAt, Rule: risksettings.RuleMarginRatio}
	equity := parseOrZero(account.Snapshot.ExchangeEquity)
	if exchange.AccountMode(account.AccountMode) != exchange.AccountModeBinanceStandard {
		reading.Rule = risksettings.RuleUnifiedMMR
		maintenance := parseOrZero(account.Snapshot.MaintenanceMargin)
		// 有效保证金权益为 0 可能是字段缺失（落库默认 "0"），不据此计算；非零（含穿仓负值）且维持保证金 > 0 时可算出比值。
		if !equity.IsZero() && maintenance.Cmp(shared.Zero()) > 0 {
			reading.Computed = equity.Div(maintenance)
		}
		// 优先用交易所给的 uniMMR（币安 papi account 的 uniMMR / OKX 的 mgnRatio）：
		// 它的分子已按抵押率打折并计入挂单浮亏/强平费，比自己算的更准；交易所没给时才退回折算后有效保证金权益 ÷ 维持保证金。
		if uni := parseOrZero(account.Snapshot.UniMMR); !uni.IsZero() {
			reading.Value, reading.FromUniMMR = uni, true
		} else if !reading.Computed.IsZero() {
			reading.Value = reading.Computed
		} else {
			return reading, false
		}
		return reading, true
	}
	// 总权益没填不判断；填了但不大于 0（亏光甚至穿仓）是最危险的情况，有合约持仓就要触发。
	if strings.TrimSpace(account.Snapshot.ExchangeEquity) == "" {
		return reading, false
	}
	notional := shared.Zero()
	for _, position := range positions {
		if position.MarketType != string(exchange.MarketTypeSwap) {
			continue
		}
		quantity := parseOrZero(position.SignedQuantity).Abs()
		if quantity.IsZero() {
			continue
		}
		price := parseOrZero(position.MarkPrice)
		if price.Cmp(shared.Zero()) <= 0 {
			price = parseOrZero(position.EntryPrice)
		}
		notional = notional.Add(quantity.Mul(price))
	}
	if notional.Cmp(shared.Zero()) <= 0 {
		return reading, false
	}
	reading.Value = equity.Div(notional)
	return reading, true
}

func parseOrZero(raw string) shared.Decimal {
	if raw == "" {
		return shared.Zero()
	}
	value, err := shared.ParseDecimal(raw)
	if err != nil {
		return shared.Zero()
	}
	return value
}
