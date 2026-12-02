package paper

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

// readOnlySource 是能给出只读视图的事实存储（*store.Store 实现）。流水只有管理台查，经只读视图读，
// 不占交易执行用的读写连接；测试替身没有实现时直接读 a.Store。
type readOnlySource interface {
	ReadOnly() *store.Store
}

// fundingLedgerStore 是能读模拟盘资金费记录的事实存储（*store.Store 实现）；测试替身没有实现时流水里没有资金费。
type fundingLedgerStore interface {
	ListPaperFundingFees(ctx context.Context, spaceID, tradingAccountID string, start, end int64, limit int) ([]store.PaperFundingFeeRecord, int64, error)
}

// corporateActionLedgerStore 是能读模拟盘除权除息调整记录的事实存储（*store.Store 实现）。
type corporateActionLedgerStore interface {
	ListPaperCorporateActions(ctx context.Context, spaceID, tradingAccountID string, start, end int64, limit int) ([]store.PaperCorporateActionRecord, int64, error)
}

// ListLedger 返回 [Start, End] 内最新的至多 Limit 条流水，按时间倒序。每笔成交至多生成手续费和已实现盈亏两条，
// 每条资金费记录生成一条资金费，每条除权除息调整生成一条 OTHER（CORPORATE_ACTION）流水；每条都带所属市场
// （现货、永续同名标的靠它区分）。查现货/股票时没有资金费，查永续时没有除权除息调整。
// 成交、资金费与除权除息各取至多 Limit 条再合并：哪一路没取完，就只保留不早于这一路已取到的最老时间的流水，翻页时不会漏掉中间的记录。
func (a *Adapter) ListLedger(ctx context.Context, query exchange.LedgerQuery) (exchange.LedgerPage, error) {
	if a == nil || a.Store == nil {
		return exchange.LedgerPage{}, errors.New("paper adapter: store is not configured")
	}
	if query.Limit <= 0 || query.End.Before(query.Start) {
		return exchange.LedgerPage{}, errors.New("paper adapter: invalid ledger query")
	}
	facts := a.Store
	if source, ok := a.Store.(readOnlySource); ok {
		facts = source.ReadOnly()
	}
	fills, total, err := facts.ListFills(ctx, a.Account.SpaceID, store.FillQuery{
		TradingAccountID: a.Account.TradingAccountID, Market: string(query.Market),
		StartTime: query.Start.UnixMilli(), EndTime: query.End.UnixMilli(), Limit: query.Limit,
	})
	if err != nil {
		return exchange.LedgerPage{}, err
	}
	entries := make([]exchange.LedgerEntry, 0, len(fills))
	var cutoff time.Time
	truncated := false
	if total > int64(len(fills)) && len(fills) > 0 {
		truncated = true
		cutoff = time.UnixMilli(fills[len(fills)-1].TradedAt).UTC()
	}
	for _, fill := range fills {
		at := time.UnixMilli(fill.TradedAt).UTC()
		if fee, err := shared.ParseDecimal(fill.Fee); err == nil && !fee.IsZero() {
			entries = append(entries, exchange.LedgerEntry{
				ID: fill.FillID + ":fee", Time: at, Type: exchange.LedgerFee, ExchangeType: "PAPER_FEE",
				Asset: fill.FeeAsset, Amount: fee.Neg(), Market: exchange.MarketType(fill.MarketType),
				ExchangeSymbol: fill.ExchangeSymbol, TradeID: fill.ExchangeTradeID,
			})
		}
		if pnl, err := shared.ParseDecimal(fill.RealizedPnL); err == nil && !pnl.IsZero() {
			entries = append(entries, exchange.LedgerEntry{
				ID: fill.FillID + ":pnl", Time: at, Type: exchange.LedgerRealizedPnL, ExchangeType: "PAPER_REALIZED_PNL",
				Asset: fill.SettlementAsset, Amount: pnl, Market: exchange.MarketType(fill.MarketType),
				ExchangeSymbol: fill.ExchangeSymbol, TradeID: fill.ExchangeTradeID,
			})
		}
	}
	if source, ok := facts.(fundingLedgerStore); ok && (query.Market == exchange.MarketTypeUnspecified || query.Market == exchange.MarketTypeSwap) {
		fees, feeTotal, err := source.ListPaperFundingFees(ctx, a.Account.SpaceID, a.Account.TradingAccountID, query.Start.UnixMilli(), query.End.UnixMilli(), query.Limit)
		if err != nil {
			return exchange.LedgerPage{}, err
		}
		if feeTotal > int64(len(fees)) && len(fees) > 0 {
			truncated = true
			if oldest := time.UnixMilli(fees[len(fees)-1].SettledAt).UTC(); oldest.After(cutoff) {
				cutoff = oldest
			}
		}
		for _, fee := range fees {
			entry, err := fundingLedgerEntry(fee)
			if err != nil {
				return exchange.LedgerPage{}, err
			}
			entries = append(entries, entry)
		}
	}
	if source, ok := facts.(corporateActionLedgerStore); ok && (query.Market == exchange.MarketTypeUnspecified || query.Market == exchange.MarketTypeEquity) {
		actions, actionTotal, err := source.ListPaperCorporateActions(ctx, a.Account.SpaceID, a.Account.TradingAccountID, query.Start.UnixMilli(), query.End.UnixMilli(), query.Limit)
		if err != nil {
			return exchange.LedgerPage{}, err
		}
		if actionTotal > int64(len(actions)) && len(actions) > 0 {
			truncated = true
			if oldest := time.UnixMilli(actions[len(actions)-1].AdjustedAt).UTC(); oldest.After(cutoff) {
				cutoff = oldest
			}
		}
		for _, action := range actions {
			entry, err := corporateActionLedgerEntry(action)
			if err != nil {
				return exchange.LedgerPage{}, err
			}
			entries = append(entries, entry)
		}
	}
	if !cutoff.IsZero() {
		kept := entries[:0]
		for _, entry := range entries {
			if !entry.Time.Before(cutoff) {
				kept = append(kept, entry)
			}
		}
		entries = kept
	}
	exchange.SortLedgerNewestFirst(entries)
	hasMore := truncated || len(entries) > query.Limit
	if len(entries) > query.Limit {
		entries = entries[:query.Limit]
	}
	return exchange.LedgerPage{Entries: entries, HasMore: hasMore}, nil
}

// fundingLedgerEntry 把一条资金费记录换成流水，说明里写上算金额用的费率、标记价格和持仓。
func fundingLedgerEntry(fee store.PaperFundingFeeRecord) (exchange.LedgerEntry, error) {
	amount, err := shared.ParseDecimal(fee.Amount)
	if err != nil {
		return exchange.LedgerEntry{}, fmt.Errorf("%w: paper funding amount", store.ErrInvalidRecord)
	}
	return exchange.LedgerEntry{
		ID:   fmt.Sprintf("funding:%s:%d", fee.ExchangeSymbol, fee.SettledAt),
		Time: time.UnixMilli(fee.SettledAt).UTC(), Type: exchange.LedgerFundingFee, ExchangeType: "PAPER_FUNDING_FEE",
		Asset: fee.Asset, Amount: amount, Market: exchange.MarketTypeSwap, ExchangeSymbol: fee.ExchangeSymbol,
		Info: fmt.Sprintf("费率 %s，标记价格 %s，持仓 %s", fee.FundingRate, fee.MarkPrice, fee.Quantity),
	}, nil
}

// corporateActionLedgerEntry 把一条模拟盘除权除息记录换成流水（类型 OTHER、exchange_type 记 CORPORATE_ACTION，不改协议）。
func corporateActionLedgerEntry(rec store.PaperCorporateActionRecord) (exchange.LedgerEntry, error) {
	before, err := shared.ParseDecimal(rec.BeforeQuantity)
	if err != nil {
		return exchange.LedgerEntry{}, fmt.Errorf("%w: paper corporate action before_quantity", store.ErrInvalidRecord)
	}
	after, err := shared.ParseDecimal(rec.AfterQuantity)
	if err != nil {
		return exchange.LedgerEntry{}, fmt.Errorf("%w: paper corporate action after_quantity", store.ErrInvalidRecord)
	}
	return exchange.LedgerEntry{
		ID:             fmt.Sprintf("corporate_action:%s:%s", rec.InstrumentID, rec.TradeDate),
		Time:           time.UnixMilli(rec.AdjustedAt).UTC(),
		Type:           exchange.LedgerOther,
		ExchangeType:   "CORPORATE_ACTION",
		Asset:          rec.InstrumentID,
		Amount:         after.Sub(before),
		Market:         exchange.MarketTypeEquity,
		ExchangeSymbol: rec.InstrumentID,
		Info:           fmt.Sprintf("除权除息调整（%s）：前收 %s → 除权参考价 %s，持仓 %s → %s", rec.TradeDate, rec.PrevClose, rec.ExRefPrice, rec.BeforeQuantity, rec.AfterQuantity),
	}, nil
}
