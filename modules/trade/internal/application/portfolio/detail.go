package portfolio

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/application/portfolioscope"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

const (
	defaultAssetDetailDays = 7
	maxAssetDetailDays     = 90
	maxAssetDetailFills    = 2000
	dayMS                  = int64(24 * time.Hour / time.Millisecond)
)

// PositionAssetDetailQuery 是加密货币单标的 K 线持仓复盘查询入参（LogicalAccountID / TagID / Environment 三选一）。
type PositionAssetDetailQuery struct {
	SpaceID          string
	Asset            string
	LogicalAccountID string
	TagID            string
	Environment      string
	SettlementAsset  string
	Days             int32
}

// AssetLogicalHolding 表示单个组合/执行账户/市场在该标的上的当前持仓。
// 成本线严格遵循设计 5.2 节：仅永续合约与模拟盘返回 EntryPrice（ShowCostLine=true），实盘现货始终置空。
type AssetLogicalHolding struct {
	LogicalAccountID   string
	LogicalAccountName string
	TradingAccountID   string
	TradingAccountName string
	Exchange           string
	ExecutionMode      string
	MarketType         string
	InstrumentID       string
	SignedQuantity     shared.Decimal
	MarkPrice          *shared.Decimal
	MarketValue        *shared.Decimal
	EntryPrice         *shared.Decimal
	ShowCostLine       bool
	UnrealizedPnL      *shared.Decimal
}

// AssetFillMarker 表示复盘主图上叠加的一笔买卖成交点。
type AssetFillMarker struct {
	FillID             string
	OrderID            string
	LogicalAccountID   string
	LogicalAccountName string
	TradingAccountID   string
	MarketType         string
	InstrumentID       string
	Side               string
	Price              string
	Quantity           string
	Fee                string
	FeeAsset           string
	RealizedPnL        string
	TradedAt           int64
}

// PositionAssetDetailResult 是加密货币单标的复盘抽屉的完整返回结果。
type PositionAssetDetailResult struct {
	Asset                   string
	SettlementAsset         string
	KlineSymbol             string
	KlineMarketType         string
	StartTime               int64
	EndTime                 int64
	Klines                  []exchange.Kline
	Holdings                []AssetLogicalHolding
	Fills                   []AssetFillMarker
	FillsTruncated          bool
	FillRetentionBoundaryAt int64
	FillRetentionDays       int32
	FillRetentionNote       string
}

// GetPositionAssetDetail 按设计文档 5.2 节返回仅加密货币空间某标的近 N 天 1 小时公开 K 线、
// 范围内各组合持仓（实盘现货不给成本线）、窗口内买卖成交点以及模拟盘成交明细保留边界。
func (s *Service) GetPositionAssetDetail(
	ctx context.Context,
	q PositionAssetDetailQuery,
) (PositionAssetDetailResult, error) {
	if s == nil || s.Store == nil {
		return PositionAssetDetailResult{}, ErrServiceConfig
	}
	spaceID := strings.TrimSpace(q.SpaceID)
	if !strings.EqualFold(spaceID, "crypto") {
		return PositionAssetDetailResult{}, fmt.Errorf("%w: 仅加密货币空间支持持仓 K 线复盘", store.ErrInvalidRecord)
	}
	// 先转大写并过滤空白与非法分隔符（如 "-" / "-USDT" / "-usdt-spot"），防止绕过空校验直打公开行情源。
	rawAsset := strings.ToUpper(strings.TrimSpace(q.Asset))
	if rawAsset == "" || strings.ContainsAny(rawAsset, " \t\r\n") {
		return PositionAssetDetailResult{}, fmt.Errorf("%w: asset 不能为空且不能包含空白字符", store.ErrInvalidRecord)
	}
	asset := strings.TrimSpace(exchange.CoinOf(rawAsset))
	if asset == "" || strings.Contains(asset, "-") || strings.ContainsAny(asset, " \t\r\n") {
		return PositionAssetDetailResult{}, fmt.Errorf("%w: asset %q 格式无效", store.ErrInvalidRecord, q.Asset)
	}
	days := q.Days
	if days == 0 {
		days = defaultAssetDetailDays
	}
	if days < 1 || days > maxAssetDetailDays {
		return PositionAssetDetailResult{}, fmt.Errorf("%w: days 必须在 1～%d 之间", store.ErrInvalidRecord, maxAssetDetailDays)
	}
	if s.Klines == nil {
		return PositionAssetDetailResult{}, fmt.Errorf("%w: 公开 K 线行情源未配置", ErrPublicKlineUnavailable)
	}

	ro := s.Store.ReadOnly()
	scope, err := portfolioscope.Resolve(ctx, ro, portfolioscope.Query{
		SpaceID: spaceID, LogicalAccountID: q.LogicalAccountID, TagID: q.TagID,
		Environment: q.Environment, SettlementAsset: q.SettlementAsset,
		Accepts: []portfolioscope.Kind{portfolioscope.KindLogical, portfolioscope.KindTag, portfolioscope.KindEnvironment},
	})
	if err != nil {
		return PositionAssetDetailResult{}, err
	}

	endMS := s.now().UnixMilli()
	startMS := endMS - int64(days)*dayMS
	if startMS < 0 {
		startMS = 0
	}

	_, _, _, legs, err := s.collectManagedPositionLegs(ctx, ro, spaceID, scope)
	if err != nil {
		return PositionAssetDetailResult{}, err
	}

	zero := shared.Zero()
	holdings := make([]AssetLogicalHolding, 0)
	var (
		prefRank     int
		prefExchange exchange.Exchange
		prefMarket   exchange.MarketType
		prefSymbol   string
	)
	for _, leg := range legs {
		if leg.asset != asset {
			continue
		}
		h := AssetLogicalHolding{
			LogicalAccountID:   leg.logical.LogicalAccountID,
			LogicalAccountName: leg.logical.Name,
			TradingAccountID:   leg.pos.TradingAccountID,
			MarketType:         leg.pos.MarketType,
			InstrumentID:       leg.pos.InstrumentID,
			SignedQuantity:     leg.signedQty,
		}
		if leg.hasTradingAcct {
			h.TradingAccountName = leg.tradingAccount.Name
			h.Exchange = leg.tradingAccount.Exchange
			h.ExecutionMode = leg.tradingAccount.ExecutionMode
		}
		if leg.hasMarkPrice {
			mp := leg.markPrice
			mv := leg.signedQty.Mul(leg.markPrice)
			h.MarkPrice = &mp
			h.MarketValue = &mv
		}

		// 设计 5.2 节：成本线只对永续合约持仓和模拟盘画；实盘现货没有成本价，严格置空。
		allowCostLine := leg.pos.MarketType == string(exchange.MarketTypeSwap) ||
			(leg.hasTradingAcct && leg.tradingAccount.ExecutionMode == string(exchange.ExecutionModePaper))
		if allowCostLine {
			if ep, epErr := shared.ParseDecimal(leg.pos.EntryPrice); epErr == nil && ep.Cmp(zero) > 0 {
				h.EntryPrice = &ep
				h.ShowCostLine = true
			}
			if leg.pos.UnrealizedPnL != nil {
				if upnl, uErr := shared.ParseDecimal(*leg.pos.UnrealizedPnL); uErr == nil {
					h.UnrealizedPnL = &upnl
				}
			}
		}
		holdings = append(holdings, h)

		legMarket := exchange.MarketType(leg.pos.MarketType)
		rank := preferredMarketLegRank(legMarket, leg.hasMarkPrice)
		// 整体原子替换参考行情市场、交易所与代码，避免跨市场残留导致 KlineMarketType 与 KlineSymbol 矛盾。
		if rank > prefRank {
			prefRank = rank
			prefMarket = legMarket
			if leg.hasTradingAcct {
				prefExchange = exchange.Exchange(leg.tradingAccount.Exchange)
			} else {
				prefExchange = ""
			}
			prefSymbol = leg.pos.ExchangeSymbol
		}
	}

	slices.SortFunc(holdings, func(a, b AssetLogicalHolding) int {
		if c := cmp.Compare(a.LogicalAccountID, b.LogicalAccountID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.TradingAccountID, b.TradingAccountID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.MarketType, b.MarketType); c != 0 {
			return c
		}
		return cmp.Compare(a.InstrumentID, b.InstrumentID)
	})

	// 拉取 1 小时公开 K 线（即使当前已平仓无持仓，只要窗口内查看复盘也正常拉取）。
	if prefMarket != exchange.MarketTypeSpot && prefMarket != exchange.MarketTypeSwap {
		prefMarket = exchange.MarketTypeSpot
	}
	quoteAsset := scope.SettlementAsset
	if quoteAsset == "" {
		quoteAsset = "USDT"
	}
	klineSymbol := resolveCryptoKlineSymbol(prefSymbol, asset, quoteAsset)
	klines, err := s.Klines.FetchKlines(ctx, exchange.KlineQuery{
		Exchange:   prefExchange,
		MarketType: prefMarket,
		Symbol:     klineSymbol,
		Interval:   "1h",
		StartTime:  startMS,
		EndTime:    endMS,
	})
	if err != nil {
		return PositionAssetDetailResult{}, err
	}

	// 读取窗口内最新买卖成交打点，并按标的基础资产二次核对。
	rawFills, fillsTruncated, err := ro.ListFillsByLogicalAccounts(ctx, spaceID, scope.IDs, asset, startMS, endMS, maxAssetDetailFills)
	if err != nil {
		return PositionAssetDetailResult{}, err
	}
	fills := make([]AssetFillMarker, 0, len(rawFills))
	for _, f := range rawFills {
		if !strings.EqualFold(exchange.CoinOf(f.InstrumentID), asset) {
			continue
		}
		laName := ""
		if la, ok := scope.ByID[f.LogicalAccountID]; ok {
			laName = la.Name
		}
		fills = append(fills, AssetFillMarker{
			FillID:             f.FillID,
			OrderID:            f.OrderID,
			LogicalAccountID:   f.LogicalAccountID,
			LogicalAccountName: laName,
			TradingAccountID:   f.TradingAccountID,
			MarketType:         f.MarketType,
			InstrumentID:       f.InstrumentID,
			Side:               f.Side,
			Price:              f.Price,
			Quantity:           f.Quantity,
			Fee:                f.Fee,
			FeeAsset:           f.FeeAsset,
			RealizedPnL:        f.RealizedPnL,
			TradedAt:           f.TradedAt,
		})
	}

	// 批量读取范围内所有模拟盘成员的保留天数（无 N+1），取最短正保留期计算截断边界。
	retentionBoundaryAt, retentionDays, mixedRetention, err := computeFillRetentionBoundary(ctx, ro, spaceID, scope.IDs, endMS)
	if err != nil {
		return PositionAssetDetailResult{}, err
	}
	retentionNote := ""
	if retentionBoundaryAt > startMS && retentionDays > 0 {
		if mixedRetention {
			retentionNote = fmt.Sprintf("范围内模拟盘成交明细最短保留最近 %d 天，该时间点之前可能不完整或无成交明细", retentionDays)
		} else {
			retentionNote = fmt.Sprintf("模拟盘成交明细仅保留最近 %d 天，该时间点之前无成交明细", retentionDays)
		}
	}

	return PositionAssetDetailResult{
		Asset:                   asset,
		SettlementAsset:         scope.SettlementAsset,
		KlineSymbol:             klineSymbol,
		KlineMarketType:         string(prefMarket),
		StartTime:               startMS,
		EndTime:                 endMS,
		Klines:                  klines,
		Holdings:                holdings,
		Fills:                   fills,
		FillsTruncated:          fillsTruncated,
		FillRetentionBoundaryAt: retentionBoundaryAt,
		FillRetentionDays:       retentionDays,
		FillRetentionNote:       retentionNote,
	}, nil
}

func computeFillRetentionBoundary(
	ctx context.Context,
	ro *store.Store,
	spaceID string,
	logicalIDs []string,
	nowMS int64,
) (int64, int32, bool, error) {
	daysList, err := ro.BatchPaperOrderRetentionDays(ctx, spaceID, logicalIDs)
	if err != nil {
		return 0, 0, false, err
	}
	minPositiveDays := 0
	mixed := false
	for _, days := range daysList {
		if days <= 0 {
			if minPositiveDays > 0 {
				mixed = true
			}
			continue
		}
		if minPositiveDays == 0 {
			minPositiveDays = days
			continue
		}
		if days != minPositiveDays {
			mixed = true
		}
		if days < minPositiveDays {
			minPositiveDays = days
		}
	}
	if minPositiveDays <= 0 {
		return 0, 0, false, nil
	}
	// 同时存在 0（不清理）与正天数时，也属于混合保留期。
	if len(daysList) > 1 && !mixed {
		for _, days := range daysList {
			if days != minPositiveDays {
				mixed = true
				break
			}
		}
	}
	cutoff := nowMS - int64(minPositiveDays)*dayMS
	if cutoff < 0 {
		cutoff = 0
	}
	return cutoff, int32(minPositiveDays), mixed, nil
}
