package paper

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

type ledgerFills struct {
	FactStore
	fills []store.FillRecord
	query store.FillQuery
}

func (s *ledgerFills) ListFills(_ context.Context, _ string, query store.FillQuery) ([]store.FillRecord, int64, error) {
	s.query = query
	out := s.fills
	if len(out) > query.Limit {
		out = out[:query.Limit]
	}
	return out, int64(len(s.fills)), nil
}

func TestPaperLedgerFromFills(t *testing.T) {
	facts := &ledgerFills{fills: []store.FillRecord{
		{FillID: "f2", ExchangeTradeID: "t2", MarketType: "swap", ExchangeSymbol: "BTCUSDT", Fee: "0.02", FeeAsset: "USDT", SettlementAsset: "USDT", RealizedPnL: "1.5", TradedAt: 2_000},
		{FillID: "f1", ExchangeTradeID: "t1", MarketType: "spot", ExchangeSymbol: "BTCUSDT", Fee: "0.01", FeeAsset: "USDT", SettlementAsset: "USDT", RealizedPnL: "0", TradedAt: 1_000},
	}}
	adapter := &Adapter{Account: store.TradingAccountRecord{SpaceID: "s", TradingAccountID: "paper-1"}, Store: facts}
	page, err := adapter.ListLedger(context.Background(), exchange.LedgerQuery{Market: exchange.MarketTypeSwap, Start: time.UnixMilli(0), End: time.UnixMilli(10_000), Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if facts.query.TradingAccountID != "paper-1" || facts.query.EndTime != 10_000 || facts.query.Market != "swap" {
		t.Fatalf("query = %+v", facts.query)
	}
	// 两笔成交生成 3 条流水（第二笔没有盈亏），只要 2 条，标记还有更多。
	if len(page.Entries) != 2 || !page.HasMore {
		t.Fatalf("page = %+v", page)
	}
	if page.Entries[0].Type != exchange.LedgerRealizedPnL || page.Entries[0].Amount.String() != "1.5" ||
		page.Entries[1].Type != exchange.LedgerFee || page.Entries[1].Amount.String() != "-0.02" ||
		page.Entries[0].Market != exchange.MarketTypeSwap || page.Entries[1].Market != exchange.MarketTypeSwap {
		t.Fatalf("entries = %+v", page.Entries)
	}
}

// ledgerFillsAndFunding 在成交之外还有资金费记录。
type ledgerFillsAndFunding struct {
	ledgerFills
	fees []store.PaperFundingFeeRecord
}

func (s *ledgerFillsAndFunding) ListPaperFundingFees(_ context.Context, _, _ string, start, end int64, limit int) ([]store.PaperFundingFeeRecord, int64, error) {
	var matched []store.PaperFundingFeeRecord
	for _, fee := range s.fees {
		if fee.SettledAt >= start && fee.SettledAt <= end {
			matched = append(matched, fee)
		}
	}
	total := int64(len(matched))
	if len(matched) > limit {
		matched = matched[:limit]
	}
	return matched, total, nil
}

func TestPaperLedgerIncludesFundingFees(t *testing.T) {
	facts := &ledgerFillsAndFunding{
		ledgerFills: ledgerFills{fills: []store.FillRecord{
			{FillID: "f1", ExchangeTradeID: "t1", MarketType: "swap", ExchangeSymbol: "BTCUSDT", Fee: "0.02", FeeAsset: "USDT", SettlementAsset: "USDT", RealizedPnL: "0", TradedAt: 2_000},
		}},
		fees: []store.PaperFundingFeeRecord{
			{ExchangeSymbol: "BTCUSDT", SettledAt: 3_000, FundingRate: "0.0001", MarkPrice: "50000", Quantity: "2", Amount: "-10", Asset: "USDT"},
			{ExchangeSymbol: "ETHUSDT", SettledAt: 1_000, FundingRate: "0.0002", MarkPrice: "2000", Quantity: "-3", Amount: "1.2", Asset: "USDT"},
		},
	}
	adapter := &Adapter{Account: store.TradingAccountRecord{SpaceID: "s", TradingAccountID: "paper-1"}, Store: facts}
	page, err := adapter.ListLedger(context.Background(), exchange.LedgerQuery{Market: exchange.MarketTypeSwap, Start: time.UnixMilli(0), End: time.UnixMilli(10_000), Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if page.HasMore || len(page.Entries) != 3 {
		t.Fatalf("page = %+v", page)
	}
	first, last := page.Entries[0], page.Entries[2]
	if first.Type != exchange.LedgerFundingFee || first.Amount.String() != "-10" || first.Market != exchange.MarketTypeSwap ||
		first.ExchangeSymbol != "BTCUSDT" || first.ExchangeType != "PAPER_FUNDING_FEE" || first.Info != "费率 0.0001，标记价格 50000，持仓 2" {
		t.Fatalf("first = %+v", first)
	}
	if page.Entries[1].Type != exchange.LedgerFee || last.Type != exchange.LedgerFundingFee || last.Amount.String() != "1.2" || first.ID == last.ID {
		t.Fatalf("entries = %+v", page.Entries)
	}
	// 只查现货：没有资金费。
	spot, err := adapter.ListLedger(context.Background(), exchange.LedgerQuery{Market: exchange.MarketTypeSpot, Start: time.UnixMilli(0), End: time.UnixMilli(10_000), Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range spot.Entries {
		if entry.Type == exchange.LedgerFundingFee {
			t.Fatalf("现货流水里出现了资金费：%+v", entry)
		}
	}
}

// 资金费没取完时，只保留不早于已取到的最老资金费的流水，翻页才不会漏掉中间的资金费。
func TestPaperLedgerCutsAtTheOldestFetchedFundingFee(t *testing.T) {
	facts := &ledgerFillsAndFunding{
		ledgerFills: ledgerFills{fills: []store.FillRecord{
			{FillID: "f1", ExchangeTradeID: "t1", MarketType: "swap", ExchangeSymbol: "BTCUSDT", Fee: "0.02", FeeAsset: "USDT", SettlementAsset: "USDT", RealizedPnL: "0", TradedAt: 1_000},
		}},
		fees: []store.PaperFundingFeeRecord{
			{ExchangeSymbol: "BTCUSDT", SettledAt: 5_000, Amount: "-1", Asset: "USDT"},
			{ExchangeSymbol: "BTCUSDT", SettledAt: 4_000, Amount: "-1", Asset: "USDT"},
			{ExchangeSymbol: "BTCUSDT", SettledAt: 3_000, Amount: "-1", Asset: "USDT"},
		},
	}
	adapter := &Adapter{Account: store.TradingAccountRecord{SpaceID: "s", TradingAccountID: "paper-1"}, Store: facts}
	page, err := adapter.ListLedger(context.Background(), exchange.LedgerQuery{Start: time.UnixMilli(0), End: time.UnixMilli(10_000), Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !page.HasMore || len(page.Entries) != 2 || page.Entries[1].Time.UnixMilli() != 4_000 {
		t.Fatalf("page = %+v", page)
	}
}

func swapFill(id string, at int64, fee string) store.FillRecord {
	return store.FillRecord{FillID: id, ExchangeTradeID: "t" + id, MarketType: "swap", ExchangeSymbol: "BTCUSDT", Fee: fee, FeeAsset: "USDT", SettlementAsset: "USDT", RealizedPnL: "0", TradedAt: at}
}

func fundingFee(at int64) store.PaperFundingFeeRecord {
	return store.PaperFundingFeeRecord{ExchangeSymbol: "BTCUSDT", SettledAt: at, Amount: "-1", Asset: "USDT"}
}

// 只有成交没取完：早于已取到的最老成交的资金费不能返回，否则下一页从它往前翻，会漏掉中间没取到的成交。
func TestPaperLedgerCutsAtTheOldestFetchedFillWhenOnlyFillsAreTruncated(t *testing.T) {
	facts := &ledgerFillsAndFunding{
		ledgerFills: ledgerFills{fills: []store.FillRecord{
			swapFill("4", 4_000, "0"), swapFill("3", 3_000, "0"), swapFill("2", 2_000, "0"), swapFill("1", 1_000, "0.01"),
		}},
		fees: []store.PaperFundingFeeRecord{fundingFee(2_500), fundingFee(500)},
	}
	adapter := &Adapter{Account: store.TradingAccountRecord{SpaceID: "s", TradingAccountID: "paper-1"}, Store: facts}
	page, err := adapter.ListLedger(context.Background(), exchange.LedgerQuery{Start: time.UnixMilli(0), End: time.UnixMilli(10_000), Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if !page.HasMore || len(page.Entries) != 1 || page.Entries[0].Time.UnixMilli() != 2_500 {
		t.Fatalf("page = %+v", page)
	}
}

// 两路都没取完、各自最老的时间不同：按较晚的那个截断，返回的流水都不早于它。
func TestPaperLedgerCutsAtTheLaterOldestWhenBothAreTruncated(t *testing.T) {
	facts := &ledgerFillsAndFunding{
		ledgerFills: ledgerFills{fills: []store.FillRecord{
			swapFill("5", 5_000, "0"), swapFill("4", 4_900, "0"), swapFill("1", 1_000, "0.01"), swapFill("0", 900, "0.01"),
		}},
		fees: []store.PaperFundingFeeRecord{fundingFee(4_500), fundingFee(4_000), fundingFee(3_500), fundingFee(3_000)},
	}
	adapter := &Adapter{Account: store.TradingAccountRecord{SpaceID: "s", TradingAccountID: "paper-1"}, Store: facts}
	page, err := adapter.ListLedger(context.Background(), exchange.LedgerQuery{Start: time.UnixMilli(0), End: time.UnixMilli(10_000), Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if !page.HasMore || len(page.Entries) != 3 {
		t.Fatalf("page = %+v", page)
	}
	for index, want := range []int64{4_500, 4_000, 3_500} {
		if page.Entries[index].Time.UnixMilli() != want || page.Entries[index].Type != exchange.LedgerFundingFee {
			t.Fatalf("entries = %+v", page.Entries)
		}
	}
}

type ledgerFillsAndCorporateActions struct {
	ledgerFills
	actions []store.PaperCorporateActionRecord
}

func (s *ledgerFillsAndCorporateActions) ListPaperCorporateActions(_ context.Context, _, _ string, start, end int64, limit int) ([]store.PaperCorporateActionRecord, int64, error) {
	var matched []store.PaperCorporateActionRecord
	for _, action := range s.actions {
		if action.AdjustedAt >= start && action.AdjustedAt <= end {
			matched = append(matched, action)
		}
	}
	total := int64(len(matched))
	if len(matched) > limit {
		matched = matched[:limit]
	}
	return matched, total, nil
}

// 成交与除权除息两路合并分页：当除权除息那一路被截断时按较晚的 cutoff 截断，翻页不会漏掉中间记录。
func TestPaperLedgerMergesFillsAndCorporateActionsWithCutoff(t *testing.T) {
	facts := &ledgerFillsAndCorporateActions{
		ledgerFills: ledgerFills{fills: []store.FillRecord{
			{FillID: "f2", ExchangeTradeID: "t2", MarketType: "equity", ExchangeSymbol: "002653.XSHE", Fee: "5", FeeAsset: "CNY", SettlementAsset: "CNY", RealizedPnL: "0", TradedAt: 3_500},
			{FillID: "f1", ExchangeTradeID: "t1", MarketType: "equity", ExchangeSymbol: "002653.XSHE", Fee: "5", FeeAsset: "CNY", SettlementAsset: "CNY", RealizedPnL: "0", TradedAt: 1_500},
		}},
		actions: []store.PaperCorporateActionRecord{
			{InstrumentID: "002653.XSHE", TradeDate: "2026-12-03", PrevClose: "60.26", ExRefPrice: "59.73", BeforeQuantity: "1000", AfterQuantity: "1008", AdjustedAt: 4_000},
			{InstrumentID: "301688.XSHE", TradeDate: "2026-12-02", PrevClose: "40.00", ExRefPrice: "20.00", BeforeQuantity: "500", AfterQuantity: "1000", AdjustedAt: 3_000},
			{InstrumentID: "601091.XSHG", TradeDate: "2026-12-01", PrevClose: "17.73", ExRefPrice: "17.69", BeforeQuantity: "1000", AfterQuantity: "1002", AdjustedAt: 2_000},
		},
	}
	adapter := &Adapter{Account: store.TradingAccountRecord{SpaceID: "stockcn", TradingAccountID: "paper-cn-1"}, Store: facts}
	page, err := adapter.ListLedger(context.Background(), exchange.LedgerQuery{
		Market: exchange.MarketTypeEquity, Start: time.UnixMilli(0), End: time.UnixMilli(10_000), Limit: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !page.HasMore || len(page.Entries) != 2 {
		t.Fatalf("page = %+v", page)
	}
	// actions 取了 [4000, 3000]（被截断，cutoff=3000）；fills 取了 [3500, 1500]；合并后保留 >= 3000 按倒序取前 2 条：4000(除权)、3500(手续费)。
	if page.Entries[0].Time.UnixMilli() != 4_000 || page.Entries[0].Type != exchange.LedgerOther || page.Entries[0].ExchangeType != "CORPORATE_ACTION" {
		t.Fatalf("entry[0] = %+v", page.Entries[0])
	}
	if page.Entries[1].Time.UnixMilli() != 3_500 || page.Entries[1].Type != exchange.LedgerFee {
		t.Fatalf("entry[1] = %+v", page.Entries[1])
	}
}
