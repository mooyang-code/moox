package execution

import (
	"context"
	"fmt"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
)

// 受管现货取不到新鲜报价时的估值规则，由统一权益公式（application/equity）使用；实盘和模拟盘的现货、股票持仓都只在那里估值：
//  1. 有不超龄的最后已知价就用它；
//  2. 否则只有三种情况按 0 计：标的表里没有这个标的、交易所确认标的不存在、标的已不在交易状态又在下架名单里——
//     这些资产已经卖不掉或很快归零；
//  3. 标的不在交易状态（BREAK、HALT、暂停、盘前等）但仍可能恢复：退回这个资产在本账户最近一笔成交的价格；
//  4. 仍然没有价，或者标的还在交易、只是这次取价失败（限流、网络、报价过期）：照旧报错，不把真实持仓按 0 计
//     （权益骤降会让目标换算去缩仓）。标的在下架名单里但还在交易时也是这样：下架之前它仍有市价。

// ValuationFailure 是取不到新鲜报价的原因。
type ValuationFailure int

const (
	// ValuationMissingInstrument：标的表里没有这个资产对结算币的现货标的。
	ValuationMissingInstrument ValuationFailure = iota + 1
	// ValuationDelisted：标的已不在交易状态，又在下架名单里。
	ValuationDelisted
	// ValuationInstrumentGone：交易所确认标的不存在（币安 -1121、OKX 51001）。
	ValuationInstrumentGone
	// ValuationNotTrading：标的状态不是可交易（BREAK、HALT、暂停、盘前等），不发取价请求。
	ValuationNotTrading
	// ValuationQuoteFailed：标的仍在交易，这次取价失败。
	ValuationQuoteFailed
)

// ZeroAllowed 报告这个原因下没有价格时能否按 0 计。
func (f ValuationFailure) ZeroAllowed() bool {
	return f == ValuationMissingInstrument || f == ValuationDelisted || f == ValuationInstrumentGone
}

// LastPrice 是最近一次取到的新鲜报价和取价时间。
type LastPrice struct {
	Price shared.Decimal
	At    time.Time
}

// usable 报告最后已知价现在还能不能用：fresh 按报价新鲜度的规则判断取价时间（见 QuoteFresh，A 股时段外用收盘价）。
func (p LastPrice) usable(fresh func(time.Time) bool) bool {
	if p.At.IsZero() || p.Price.Cmp(shared.Zero()) <= 0 {
		return false
	}
	return fresh(p.At)
}

// DegradedValue 是降级估值的结果；How 是给关注项和日志看的说法（“按最后已知价计”等）。
type DegradedValue struct {
	Price shared.Decimal
	How   string
	// Transient 为真表示标的仍在交易、只是这次取价失败，用不超龄的最后已知价顶上：权益几乎不受影响，
	// 调用方只记日志、不发关注项。A 股腾讯快照偶尔晚到 10 秒以上，按严重关注项上报一天要误报好几次
	// （2026-12-02～03 实测 5 次，每次 4 分钟后自动恢复）。持续取不到价时最后已知价超龄，照旧报错。
	Transient bool
	// Estimated 为真表示这个价不是市价：按 0 计或退回最近一笔成交价。权益点据此记降级，风控不按降级值自动清仓。
	Estimated bool
}

// LastFillPrice 返回这个资产在本账户最近一笔成交的价格；没有成交时 found 为假。
type LastFillPrice func(context.Context) (price shared.Decimal, found bool, err error)

// DegradedPrice 按文件开头的规则给一笔取不到新鲜报价的受管现货定价。fresh 判断最后已知价的取价时间还新不新鲜
// （时段内按权益的过期阈值，默认 90 秒，超过就不再沿用，免得一次长时间限流让旧价格冒充新鲜的权益；A 股时段外按收盘价规则）。
// cause 是取不到价的原因，报错时原样返回（标的仍在交易时就是取价错误本身，调用方可以按错误类型判断）。
func DegradedPrice(
	ctx context.Context,
	failure ValuationFailure,
	last LastPrice,
	fresh func(time.Time) bool,
	lastFill LastFillPrice,
	cause error,
) (DegradedValue, error) {
	if last.usable(fresh) {
		return DegradedValue{Price: last.Price, How: "按最后已知价计", Transient: failure == ValuationQuoteFailed}, nil
	}
	if failure.ZeroAllowed() {
		return DegradedValue{Price: shared.Zero(), How: "按 0 计", Estimated: true}, nil
	}
	if failure == ValuationNotTrading && lastFill != nil {
		price, found, err := lastFill(ctx)
		if err != nil {
			return DegradedValue{}, err
		}
		if found && price.Cmp(shared.Zero()) > 0 {
			return DegradedValue{Price: price, How: "按最近一笔成交价计", Estimated: true}, nil
		}
		return DegradedValue{}, fmt.Errorf("无法估值：%w，没有最后已知价，也没有成交记录", cause)
	}
	return DegradedValue{}, cause
}
