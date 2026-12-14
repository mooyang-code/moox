package portfolio

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	performanceapp "github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	"github.com/mooyang-code/moox/modules/trade/internal/application/portfolioscope"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

const (
	// PnlLeadersDisclaimer 是设计文档 5.2 节规定的盈亏贡献榜估算口径说明。
	PnlLeadersDisclaimer  = "按当前持仓估算，不含窗口内已平掉的部分"
	defaultPnlWindowHours = 24
	maxPnlWindowHours     = 720
	pnlLeadersTopN        = 10
	pnlLeadersMaxWorkers  = 5
	klineHourMS           = int64(time.Hour / time.Millisecond)
)

var pnlLeadersDustThreshold = shared.MustDecimal("10")

// PositionPnlLeadersQuery 是加密货币持仓盈亏贡献榜查询入参（LogicalAccountID / TagID / Environment 三选一）。
type PositionPnlLeadersQuery struct {
	SpaceID          string
	LogicalAccountID string
	TagID            string
	Environment      string
	SettlementAsset  string
	WindowHours      int32
}

// PositionPnlLeader 表示单个标的过去 X 小时按当前持仓估算的盈亏贡献。
type PositionPnlLeader struct {
	Asset               string
	SignedQuantity      shared.Decimal
	CurrentPrice        shared.Decimal
	PastPrice           shared.Decimal
	PriceChangePct      shared.Decimal
	CurrentNotional     shared.Decimal
	EstimatedPnL        shared.Decimal
	LogicalAccountCount int32
	LogicalAccountIDs   []string
}

// PositionPnlLeadersResult 是盈亏贡献榜查询结果（盈利前十、亏损前十与口径说明）。
type PositionPnlLeadersResult struct {
	Environment     string
	SettlementAsset string
	WindowHours     int32
	AsOf            int64
	Note            string
	Gainers         []PositionPnlLeader
	Losers          []PositionPnlLeader
	SkippedAssets   []string
}

// QueryPositionPnlLeaders 按设计文档 5.2 节仅在加密货币空间估算过去 X 小时各标的盈亏贡献：
// 估算盈亏 = 带符号数量 × (现价 − X 小时前价格)，低于 10 个结算币的零头不计，返回盈利前十和亏损前十。
func (s *Service) QueryPositionPnlLeaders(
	ctx context.Context,
	q PositionPnlLeadersQuery,
) (PositionPnlLeadersResult, error) {
	if s == nil || s.Store == nil {
		return PositionPnlLeadersResult{}, ErrServiceConfig
	}
	spaceID := strings.TrimSpace(q.SpaceID)
	if !strings.EqualFold(spaceID, "crypto") {
		return PositionPnlLeadersResult{}, fmt.Errorf("%w: 仅加密货币空间支持持仓盈亏贡献榜", store.ErrInvalidRecord)
	}
	windowHours := q.WindowHours
	if windowHours == 0 {
		windowHours = defaultPnlWindowHours
	}
	if windowHours < 1 || windowHours > maxPnlWindowHours {
		return PositionPnlLeadersResult{}, fmt.Errorf("%w: window_hours 必须在 1～%d 之间", store.ErrInvalidRecord, maxPnlWindowHours)
	}
	if s.Klines == nil {
		return PositionPnlLeadersResult{}, fmt.Errorf("%w: 公开 K 线行情源未配置", ErrPublicKlineUnavailable)
	}

	ro := s.Store.ReadOnly()
	scope, err := portfolioscope.Resolve(ctx, ro, portfolioscope.Query{
		SpaceID: spaceID, LogicalAccountID: q.LogicalAccountID, TagID: q.TagID,
		Environment: q.Environment, SettlementAsset: q.SettlementAsset,
		Accepts: []portfolioscope.Kind{portfolioscope.KindLogical, portfolioscope.KindTag, portfolioscope.KindEnvironment},
	})
	if err != nil {
		return PositionPnlLeadersResult{}, err
	}
	nowMS := s.now().UnixMilli()
	if len(scope.IDs) == 0 {
		return PositionPnlLeadersResult{
			Environment:     scope.Environment,
			SettlementAsset: scope.SettlementAsset,
			WindowHours:     windowHours,
			AsOf:            nowMS,
			Note:            PnlLeadersDisclaimer,
			Gainers:         []PositionPnlLeader{},
			Losers:          []PositionPnlLeader{},
		}, nil
	}

	_, _, _, legs, err := s.collectManagedPositionLegs(ctx, ro, spaceID, scope)
	if err != nil {
		return PositionPnlLeadersResult{}, err
	}

	type assetSummary struct {
		asset        string
		signedQty    shared.Decimal
		logicalSet   map[string]struct{}
		prefRank     int
		prefExchange exchange.Exchange
		prefMarket   exchange.MarketType
		prefSymbol   string
		currentPrice shared.Decimal
		hasCurPrice  bool
	}
	zero := shared.Zero()
	byAsset := make(map[string]*assetSummary)
	for _, leg := range legs {
		a := byAsset[leg.asset]
		if a == nil {
			a = &assetSummary{
				asset:      leg.asset,
				signedQty:  zero,
				logicalSet: make(map[string]struct{}),
			}
			byAsset[leg.asset] = a
		}
		a.signedQty = a.signedQty.Add(leg.signedQty)
		a.logicalSet[leg.logical.LogicalAccountID] = struct{}{}

		legMarket := exchange.MarketType(leg.pos.MarketType)
		rank := preferredMarketLegRank(legMarket, leg.hasMarkPrice)
		// 整体原子替换参考行情来源四元组，确保 currentPrice、prefMarket、prefSymbol 严格同源，不跨市场串场。
		if rank > a.prefRank {
			a.prefRank = rank
			a.prefMarket = legMarket
			if leg.hasTradingAcct {
				a.prefExchange = exchange.Exchange(leg.tradingAccount.Exchange)
			} else {
				a.prefExchange = ""
			}
			a.prefSymbol = leg.pos.ExchangeSymbol
			a.currentPrice = leg.markPrice
			a.hasCurPrice = leg.hasMarkPrice
		}
	}

	// 测试网的标记价与正式环境的公开 K 线不是同一个市场，不能相减：测试网组合的现价也取公开 K 线，两端同源。
	if strings.EqualFold(scope.Environment, string(exchange.AccountEnvironmentTestnet)) {
		for _, a := range byAsset {
			a.hasCurPrice = false
		}
	}

	quoteAsset := scope.SettlementAsset
	if quoteAsset == "" {
		quoteAsset = "USDT"
	}
	candidates := make([]*assetSummary, 0, len(byAsset))
	for _, a := range byAsset {
		if a.signedQty.IsZero() {
			continue
		}
		// 若已有实时参考价，直接过滤低于 10 个结算币的零头，避免浪费公开 K 线请求。
		if a.hasCurPrice && a.signedQty.Abs().Mul(a.currentPrice).Cmp(pnlLeadersDustThreshold) < 0 {
			continue
		}
		candidates = append(candidates, a)
	}
	if len(candidates) == 0 {
		return PositionPnlLeadersResult{
			Environment:     scope.Environment,
			SettlementAsset: scope.SettlementAsset,
			WindowHours:     windowHours,
			AsOf:            nowMS,
			Note:            PnlLeadersDisclaimer,
			Gainers:         []PositionPnlLeader{},
			Losers:          []PositionPnlLeader{},
		}, nil
	}

	targetMS := nowMS - int64(windowHours)*klineHourMS
	pastStart := targetMS - 2*klineHourMS
	if pastStart < 0 {
		pastStart = 0
	}
	// 上界严格取 targetMS：既覆盖包含 targetMS 的 K 线，又不拉取多余的未来/当前未收盘 K 线，保持历史缓存长 TTL。
	pastEnd := targetMS

	type evalOutcome struct {
		leader  *PositionPnlLeader
		skipped string
	}
	outcomes := make([]evalOutcome, len(candidates))
	sem := make(chan struct{}, pnlLeadersMaxWorkers)
	var wg sync.WaitGroup

	for idx, cand := range candidates {
		wg.Add(1)
		go func(i int, a *assetSummary) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}

			market := a.prefMarket
			if market != exchange.MarketTypeSpot && market != exchange.MarketTypeSwap {
				market = exchange.MarketTypeSpot
			}
			symbol := resolveCryptoKlineSymbol(a.prefSymbol, a.asset, quoteAsset)
			pastKlines, kErr := s.Klines.FetchKlines(ctx, exchange.KlineQuery{
				Exchange:   a.prefExchange,
				MarketType: market,
				Symbol:     symbol,
				Interval:   "1h",
				StartTime:  pastStart,
				EndTime:    pastEnd,
				Limit:      10,
			})
			if ctx.Err() != nil {
				return
			}
			if kErr != nil || len(pastKlines) == 0 {
				outcomes[i] = evalOutcome{skipped: a.asset}
				return
			}
			pastPrice, ok := priceAtTimestamp(pastKlines, targetMS)
			if !ok {
				outcomes[i] = evalOutcome{skipped: a.asset}
				return
			}

			curPrice := a.currentPrice
			if !a.hasCurPrice {
				nowKlines, nErr := s.Klines.FetchKlines(ctx, exchange.KlineQuery{
					Exchange:   a.prefExchange,
					MarketType: market,
					Symbol:     symbol,
					Interval:   "1h",
					StartTime:  maxInt64(0, nowMS-2*klineHourMS),
					EndTime:    nowMS,
					Limit:      4,
				})
				if ctx.Err() != nil {
					return
				}
				if nErr != nil || len(nowKlines) == 0 {
					outcomes[i] = evalOutcome{skipped: a.asset}
					return
				}
				parsed, pErr := shared.ParseDecimal(nowKlines[len(nowKlines)-1].Close)
				if pErr != nil || parsed.Cmp(zero) <= 0 {
					outcomes[i] = evalOutcome{skipped: a.asset}
					return
				}
				curPrice = parsed
			}

			curNotional := a.signedQty.Mul(curPrice)
			if curNotional.Abs().Cmp(pnlLeadersDustThreshold) < 0 {
				return
			}
			estPnL := a.signedQty.Mul(curPrice.Sub(pastPrice))
			changePct := performanceapp.RoundHalfUp(curPrice.Sub(pastPrice).Div(pastPrice), 8)
			ids := make([]string, 0, len(a.logicalSet))
			for id := range a.logicalSet {
				ids = append(ids, id)
			}
			slices.Sort(ids)

			outcomes[i] = evalOutcome{
				leader: &PositionPnlLeader{
					Asset:               a.asset,
					SignedQuantity:      a.signedQty,
					CurrentPrice:        curPrice,
					PastPrice:           pastPrice,
					PriceChangePct:      changePct,
					CurrentNotional:     curNotional,
					EstimatedPnL:        estPnL,
					LogicalAccountCount: int32(len(ids)),
					LogicalAccountIDs:   ids,
				},
			}
		}(idx, cand)
	}
	wg.Wait()
	// 外层上下文已取消或超时时直接报错，绝不返回空/残缺榜单伪装 SUCCESS。
	if err := ctx.Err(); err != nil {
		return PositionPnlLeadersResult{}, err
	}

	var gainers, losers []PositionPnlLeader
	var skipped []string
	for _, out := range outcomes {
		if out.skipped != "" {
			skipped = append(skipped, out.skipped)
			continue
		}
		if out.leader == nil {
			continue
		}
		if out.leader.EstimatedPnL.Cmp(zero) > 0 {
			gainers = append(gainers, *out.leader)
		} else if out.leader.EstimatedPnL.Cmp(zero) < 0 {
			losers = append(losers, *out.leader)
		}
	}

	slices.SortFunc(gainers, func(a, b PositionPnlLeader) int {
		if c := b.EstimatedPnL.Cmp(a.EstimatedPnL); c != 0 {
			return c
		}
		return cmp.Compare(a.Asset, b.Asset)
	})
	if len(gainers) > pnlLeadersTopN {
		gainers = gainers[:pnlLeadersTopN]
	}

	slices.SortFunc(losers, func(a, b PositionPnlLeader) int {
		if c := a.EstimatedPnL.Cmp(b.EstimatedPnL); c != 0 {
			return c
		}
		return cmp.Compare(a.Asset, b.Asset)
	})
	if len(losers) > pnlLeadersTopN {
		losers = losers[:pnlLeadersTopN]
	}
	slices.Sort(skipped)

	return PositionPnlLeadersResult{
		Environment:     scope.Environment,
		SettlementAsset: scope.SettlementAsset,
		WindowHours:     windowHours,
		AsOf:            nowMS,
		Note:            PnlLeadersDisclaimer,
		Gainers:         gainers,
		Losers:          losers,
		SkippedAssets:   skipped,
	}, nil
}

// preferredMarketLegRank 排序同标的参考行情优先级：有现价的现货(4) > 有现价的永续(3) > 无现价的现货(2) > 无现价的永续(1)。
func preferredMarketLegRank(market exchange.MarketType, hasMarkPrice bool) int {
	switch market {
	case exchange.MarketTypeSpot:
		if hasMarkPrice {
			return 4
		}
		return 2
	case exchange.MarketTypeSwap:
		if hasMarkPrice {
			return 3
		}
		return 1
	default:
		return 0
	}
}

func resolveCryptoKlineSymbol(prefSymbol, asset, quoteAsset string) string {
	if s := strings.TrimSpace(prefSymbol); s != "" {
		return s
	}
	if quoteAsset == "" {
		quoteAsset = "USDT"
	}
	return strings.ToUpper(strings.TrimSpace(asset)) + strings.ToUpper(strings.TrimSpace(quoteAsset))
}

// priceAtTimestamp 从升序 K 线中选取最贴近 targetMS 的价格（严格不看超过 targetMS 的未来 K 线）。
func priceAtTimestamp(klines []exchange.Kline, targetMS int64) (shared.Decimal, bool) {
	zero := shared.Zero()
	idx := -1
	for i, k := range klines {
		if k.OpenTime <= targetMS {
			idx = i
		} else {
			break
		}
	}
	if idx < 0 {
		return zero, false
	}
	k := klines[idx]
	if targetMS-k.CloseTime > 2*klineHourMS {
		return zero, false
	}
	raw := k.Close
	if targetMS <= k.CloseTime && (targetMS-k.OpenTime) < (k.CloseTime-targetMS) {
		raw = k.Open
	}
	price, err := shared.ParseDecimal(raw)
	if err != nil || price.Cmp(zero) <= 0 {
		return zero, false
	}
	return price, true
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
