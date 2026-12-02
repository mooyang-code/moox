package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
)

// ErrPaperCorporateActionReserved 表示反向拆股/缩股会导致持仓余额低于活跃卖单冻结量，暂不调整。
var ErrPaperCorporateActionReserved = errors.New("模拟盘除权除息缩股受活跃卖单冻结限制")

var shanghaiTZ = time.FixedZone("CST", 8*3600)

// PaperCorporateActionRecord 是模拟盘一只股票在某个除权除息交易日的持仓调整记录。
type PaperCorporateActionRecord struct {
	SpaceID          string
	TradingAccountID string
	InstrumentID     string
	// TradeDate 是上海交易日（YYYY-MM-DD）。
	TradeDate      string
	PrevClose      string
	ExRefPrice     string
	BeforeQuantity string
	AfterQuantity  string
	// AdjustedAt 是执行调整的 Unix 毫秒时间戳。
	AdjustedAt int64
}

// PaperCorporateActionApply 描述一次待原子执行的模拟盘除权除息调整请求。
type PaperCorporateActionApply struct {
	SpaceID          string
	TradingAccountID string
	InstrumentID     string
	TradeDate        string
	// PrevCloseDate 是前收盘价 P0 对应的不复权日线上海交易日（YYYY-MM-DD），必须严格早于 TradeDate。
	PrevCloseDate string
	PrevClose     shared.Decimal
	ExRefPrice    shared.Decimal
	AdjustedAt    time.Time
}

// LatestPaperCorporateActionDates 返回该账户各标的已落表的最大除权除息交易日（YYYY-MM-DD）。
func (s *Store) LatestPaperCorporateActionDates(ctx context.Context, spaceID, tradingAccountID string) (map[string]string, error) {
	var rows []struct {
		InstrumentID string `gorm:"column:c_instrument_id"`
		TradeDate    string `gorm:"column:c_trade_date"`
	}
	if err := s.db.WithContext(ctx).Raw(queryLatestPaperCorporateActionDates, spaceID, tradingAccountID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, row := range rows {
		out[row.InstrumentID] = row.TradeDate
	}
	return out, nil
}

// PaperOpeningEquityHoldings 还原账户在 tradeDate（YYYY-MM-DD，北京时间）开盘前的股票过夜持仓：
// openingQty = currentTotal - todayBought + todaySold。
// 即使盘中兜底前已将某只股票部分卖出甚至清仓，也能还原其开盘前应享除权红利的股数；当日除权后新买股数则自动排除。
func (s *Store) PaperOpeningEquityHoldings(ctx context.Context, spaceID, tradingAccountID, tradeDate string) (map[string]shared.Decimal, error) {
	dayStartMS, err := shanghaiDayStartMilli(tradeDate)
	if err != nil {
		return nil, err
	}
	var holdings map[string]shared.Decimal
	err = s.Transaction(ctx, func(tx *Tx) error {
		account, err := tx.GetTradingAccount(spaceID, tradingAccountID)
		if err != nil {
			return err
		}
		snap, err := tx.GetPaperBalanceSnapshot(spaceID, tradingAccountID)
		if err != nil {
			return err
		}
		bought, sold, err := tx.paperEquityTodayFillDeltas(spaceID, tradingAccountID, dayStartMS)
		if err != nil {
			return err
		}
		holdings = make(map[string]shared.Decimal)
		seen := make(map[string]struct{}, len(snap.Totals)+len(sold))
		for asset := range snap.Totals {
			if asset != account.SettlementAsset {
				seen[asset] = struct{}{}
			}
		}
		for symbol := range sold {
			if symbol != account.SettlementAsset {
				seen[symbol] = struct{}{}
			}
		}
		for symbol := range seen {
			opening := snap.Totals[symbol].Sub(bought[symbol]).Add(sold[symbol])
			if opening.Cmp(shared.Zero()) > 0 {
				holdings[symbol] = opening
			}
		}
		return nil
	})
	return holdings, err
}

// ApplyPaperCorporateAction 在单个事务里执行一只 A 股模拟盘持仓的除权除息调整：
//   - 校验 TradeDate、PrevCloseDate（YYYY-MM-DD 且 PrevCloseDate < TradeDate）；
//   - 核对表内该标的最大已调交易日 lastTradeDate：若 TradeDate <= lastTradeDate（同日防重复）
//     或 PrevCloseDate < lastTradeDate（停牌间隙或日线接口滞后返回了上次除权前的旧日线），幂等返回 applied=false；
//   - 按 openingQty = currentTotal - todayBought + todaySold 精确还原开盘前过夜持仓，
//     计算 delta = floor(openingQty * PrevClose / ExRefPrice) - openingQty；delta 为 0 时不落表；
//   - 缩股（delta < 0）时严守 afterTotal >= reserved（活跃卖单冻结量），避免产生负余额；
//   - 同一事务内插入 t_paper_corporate_actions、更新 t_paper_asset_balances.c_total，
//     并按实际生效变动量同步更新 t_account_instrument_summaries.c_quantity（总成本 c_cost 不动）。
func (s *Store) ApplyPaperCorporateAction(ctx context.Context, req PaperCorporateActionApply) (PaperCorporateActionRecord, bool, error) {
	if req.SpaceID == "" || req.TradingAccountID == "" || req.InstrumentID == "" {
		return PaperCorporateActionRecord{}, false, fmt.Errorf("%w: paper corporate action key", ErrInvalidRecord)
	}
	dayStartMS, err := shanghaiDayStartMilli(req.TradeDate)
	if err != nil {
		return PaperCorporateActionRecord{}, false, err
	}
	if _, err := shanghaiDayStartMilli(req.PrevCloseDate); err != nil {
		return PaperCorporateActionRecord{}, false, fmt.Errorf("%w: paper corporate action prev_close_date", ErrInvalidRecord)
	}
	if req.PrevCloseDate >= req.TradeDate {
		return PaperCorporateActionRecord{}, false, fmt.Errorf("%w: paper corporate action prev_close_date must be before trade_date", ErrInvalidRecord)
	}
	if req.PrevClose.Cmp(shared.Zero()) <= 0 || req.ExRefPrice.Cmp(shared.Zero()) <= 0 {
		return PaperCorporateActionRecord{}, false, fmt.Errorf("%w: paper corporate action price", ErrInvalidRecord)
	}
	adjustedAtMS := req.AdjustedAt.UTC().UnixMilli()
	if adjustedAtMS <= 0 {
		return PaperCorporateActionRecord{}, false, fmt.Errorf("%w: paper corporate action timestamp", ErrInvalidRecord)
	}
	var record PaperCorporateActionRecord
	applied := false
	err = s.Transaction(ctx, func(tx *Tx) error {
		applied = false
		account, err := tx.GetTradingAccount(req.SpaceID, req.TradingAccountID)
		if err != nil {
			return err
		}
		if account.ExecutionMode != string(exchange.ExecutionModePaper) || account.Exchange != string(exchange.ExchangeAShare) {
			return fmt.Errorf("%w: paper corporate action account", ErrInvalidRecord)
		}
		var lastTradeDate string
		if err := tx.db.Raw(queryLatestPaperCorporateActionDateForInstrument, req.SpaceID, req.TradingAccountID, req.InstrumentID).Scan(&lastTradeDate).Error; err != nil {
			return err
		}
		// 同日已调或前收日线早于上次除权日（停牌间隙/接口滞后）一律拒绝重复调整。
		if lastTradeDate != "" && (req.TradeDate <= lastTradeDate || req.PrevCloseDate < lastTradeDate) {
			return nil
		}
		snap, err := tx.GetPaperBalanceSnapshot(req.SpaceID, req.TradingAccountID)
		if err != nil {
			return err
		}
		currentTotal := snap.Totals[req.InstrumentID]
		reserved := snap.Reserved[req.InstrumentID]
		bought, sold, err := tx.paperEquityTodayFillDeltas(req.SpaceID, req.TradingAccountID, dayStartMS)
		if err != nil {
			return err
		}
		openingQty := currentTotal.Sub(bought[req.InstrumentID]).Add(sold[req.InstrumentID])
		if openingQty.Cmp(shared.Zero()) <= 0 {
			return nil
		}
		adjustedOpening := shared.FloorToStep(openingQty.Mul(req.PrevClose).Div(req.ExRefPrice), shared.MustDecimal("1"))
		delta := adjustedOpening.Sub(openingQty)
		if delta.IsZero() {
			return nil
		}
		afterTotal := currentTotal.Add(delta)
		if delta.IsNegative() && afterTotal.Cmp(reserved) < 0 {
			return fmt.Errorf("%w: symbol=%s after=%s reserved=%s", ErrPaperCorporateActionReserved, req.InstrumentID, afterTotal.String(), reserved.String())
		}
		if afterTotal.IsNegative() {
			return fmt.Errorf("%w: symbol=%s after=%s", ErrPaperCorporateActionReserved, req.InstrumentID, afterTotal.String())
		}
		effectiveDelta := afterTotal.Sub(currentTotal)
		candidate := PaperCorporateActionRecord{
			SpaceID:          req.SpaceID,
			TradingAccountID: req.TradingAccountID,
			InstrumentID:     req.InstrumentID,
			TradeDate:        req.TradeDate,
			PrevClose:        req.PrevClose.String(),
			ExRefPrice:       req.ExRefPrice.String(),
			BeforeQuantity:   currentTotal.String(),
			AfterQuantity:    afterTotal.String(),
			AdjustedAt:       adjustedAtMS,
		}
		insertRes := tx.db.Exec(execInsertPaperCorporateAction,
			candidate.SpaceID, candidate.TradingAccountID, candidate.InstrumentID, candidate.TradeDate,
			candidate.PrevClose, candidate.ExRefPrice, candidate.BeforeQuantity, candidate.AfterQuantity,
			candidate.AdjustedAt,
		)
		if insertRes.Error != nil {
			return writeError(insertRes.Error)
		}
		if insertRes.RowsAffected == 0 {
			return nil
		}
		if err := writeError(tx.db.Exec(execUpsertPaperAssetBalance, req.SpaceID, req.TradingAccountID, req.InstrumentID, afterTotal.String()).Error); err != nil {
			return err
		}
		var summaries []instrumentSummaryRow
		if err := tx.db.Raw(queryInstrumentSummary, req.SpaceID, req.TradingAccountID, string(exchange.MarketTypeEquity), req.InstrumentID).Scan(&summaries).Error; err != nil {
			return err
		}
		if len(summaries) > 0 {
			summaryQty, err := shared.ParseDecimal(summaries[0].Quantity)
			if err != nil {
				return fmt.Errorf("%w: 标的汇总的数量 %q", ErrInvalidRecord, summaries[0].Quantity)
			}
			nextSummaryQty := summaryQty.Add(effectiveDelta)
			if nextSummaryQty.IsNegative() {
				nextSummaryQty = shared.Zero()
			}
			nextCost := summaries[0].Cost
			if nextSummaryQty.IsZero() {
				nextCost = "0"
			}
			if err := writeError(tx.db.Exec(execUpdateInstrumentSummaryQuantity, nextSummaryQty.String(), nextCost,
				req.SpaceID, req.TradingAccountID, string(exchange.MarketTypeEquity), req.InstrumentID).Error); err != nil {
				return err
			}
		}
		record = candidate
		applied = true
		return nil
	})
	if err != nil {
		return PaperCorporateActionRecord{}, false, err
	}
	return record, applied, nil
}

// paperEquityTodayFillDeltas 汇总该账户从 dayStartMS 起（含）的全部股票成交买入与卖出股数。
func (tx *Tx) paperEquityTodayFillDeltas(spaceID, tradingAccountID string, dayStartMS int64) (bought, sold map[string]shared.Decimal, err error) {
	bought = make(map[string]shared.Decimal)
	sold = make(map[string]shared.Decimal)
	var rows []struct {
		Symbol   string `gorm:"column:c_exchange_symbol"`
		Side     string `gorm:"column:c_side"`
		Quantity string `gorm:"column:c_quantity"`
	}
	if err := tx.db.Raw(queryPaperEquityFillsSince, spaceID, tradingAccountID, string(exchange.MarketTypeEquity), dayStartMS).Scan(&rows).Error; err != nil {
		return nil, nil, err
	}
	for _, row := range rows {
		qty, parseErr := shared.ParseDecimal(row.Quantity)
		if parseErr != nil || row.Symbol == "" {
			return nil, nil, fmt.Errorf("%w: paper equity fill quantity", ErrInvalidRecord)
		}
		switch strings.ToUpper(row.Side) {
		case string(exchange.SideBuy):
			bought[row.Symbol] = bought[row.Symbol].Add(qty)
		case string(exchange.SideSell):
			sold[row.Symbol] = sold[row.Symbol].Add(qty)
		default:
			return nil, nil, fmt.Errorf("%w: paper equity fill side", ErrInvalidRecord)
		}
	}
	return bought, sold, nil
}

func shanghaiDayStartMilli(tradeDate string) (int64, error) {
	tradeDate = strings.TrimSpace(tradeDate)
	parsed, err := time.ParseInLocation("2006-01-02", tradeDate, shanghaiTZ)
	if err != nil || parsed.Format("2006-01-02") != tradeDate {
		return 0, fmt.Errorf("%w: paper corporate action trade_date %q", ErrInvalidRecord, tradeDate)
	}
	return parsed.UTC().UnixMilli(), nil
}

// ListPaperCorporateActions 返回 [start, end] 内最新的至多 limit 条除权除息调整记录（按调整时间倒序）和区间内总条数。
func (s *Store) ListPaperCorporateActions(ctx context.Context, spaceID, tradingAccountID string, start, end int64, limit int) ([]PaperCorporateActionRecord, int64, error) {
	var total int64
	if err := s.db.WithContext(ctx).Raw(queryCountPaperCorporateActions, spaceID, tradingAccountID, start, end).Scan(&total).Error; err != nil {
		return nil, 0, err
	}
	var rows []struct {
		SpaceID          string `gorm:"column:c_space_id"`
		TradingAccountID string `gorm:"column:c_trading_account_id"`
		InstrumentID     string `gorm:"column:c_instrument_id"`
		TradeDate        string `gorm:"column:c_trade_date"`
		PrevClose        string `gorm:"column:c_prev_close"`
		ExRefPrice       string `gorm:"column:c_ex_ref_price"`
		BeforeQuantity   string `gorm:"column:c_before_quantity"`
		AfterQuantity    string `gorm:"column:c_after_quantity"`
		AdjustedAt       int64  `gorm:"column:c_adjusted_at"`
	}
	if err := s.db.WithContext(ctx).Raw(queryListPaperCorporateActions, spaceID, tradingAccountID, start, end, limit).Scan(&rows).Error; err != nil {
		return nil, 0, err
	}
	records := make([]PaperCorporateActionRecord, 0, len(rows))
	for _, row := range rows {
		records = append(records, PaperCorporateActionRecord{
			SpaceID: row.SpaceID, TradingAccountID: row.TradingAccountID, InstrumentID: row.InstrumentID,
			TradeDate: row.TradeDate, PrevClose: row.PrevClose, ExRefPrice: row.ExRefPrice,
			BeforeQuantity: row.BeforeQuantity, AfterQuantity: row.AfterQuantity, AdjustedAt: row.AdjustedAt,
		})
	}
	return records, total, nil
}

const (
	queryLatestPaperCorporateActionDates = `SELECT c_instrument_id, MAX(c_trade_date) AS c_trade_date
		FROM t_paper_corporate_actions
		WHERE c_space_id = ? AND c_trading_account_id = ?
		GROUP BY c_instrument_id`
	queryLatestPaperCorporateActionDateForInstrument = `SELECT COALESCE(MAX(c_trade_date), '')
		FROM t_paper_corporate_actions
		WHERE c_space_id = ? AND c_trading_account_id = ? AND c_instrument_id = ?`
	queryPaperEquityFillsSince = `SELECT c_exchange_symbol, c_side, c_quantity
		FROM t_order_fills
		WHERE c_space_id = ? AND c_trading_account_id = ? AND c_market_type = ? AND c_traded_at >= ?`
	execInsertPaperCorporateAction = `INSERT INTO t_paper_corporate_actions (
			c_space_id, c_trading_account_id, c_instrument_id, c_trade_date,
			c_prev_close, c_ex_ref_price, c_before_quantity, c_after_quantity, c_adjusted_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (c_space_id, c_trading_account_id, c_instrument_id, c_trade_date) DO NOTHING`
	execUpdateInstrumentSummaryQuantity = `UPDATE t_account_instrument_summaries
		SET c_quantity = ?, c_cost = ?
		WHERE c_space_id = ? AND c_trading_account_id = ? AND c_market_type = ? AND c_exchange_symbol = ?`
	queryCountPaperCorporateActions = `SELECT COUNT(*) FROM t_paper_corporate_actions
		WHERE c_space_id = ? AND c_trading_account_id = ? AND c_adjusted_at >= ? AND c_adjusted_at <= ?`
	queryListPaperCorporateActions = `SELECT c_space_id, c_trading_account_id, c_instrument_id, c_trade_date,
			c_prev_close, c_ex_ref_price, c_before_quantity, c_after_quantity, c_adjusted_at
		FROM t_paper_corporate_actions
		WHERE c_space_id = ? AND c_trading_account_id = ? AND c_adjusted_at >= ? AND c_adjusted_at <= ?
		ORDER BY c_adjusted_at DESC, c_instrument_id DESC
		LIMIT ?`
)
