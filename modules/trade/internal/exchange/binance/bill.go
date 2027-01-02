package binance

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
)

const (
	// incomePageLimit 是 /fapi/v1/income 单次最多返回的条数（权重 30）。
	incomePageLimit = 1000
	// incomeMaxRequests 限制一次查询最多发几次请求，避免为展示耗掉权重。
	incomeMaxRequests = 8
)

type incomePayload struct {
	Symbol     string      `json:"symbol"`
	IncomeType string      `json:"incomeType"`
	Income     string      `json:"income"`
	Asset      string      `json:"asset"`
	Info       string      `json:"info"`
	Time       int64       `json:"time"`
	TranID     json.Number `json:"tranId"`
	TradeID    string      `json:"tradeId"`
}

// ListBills 返回 [Start, End] 内最新的至多 Limit 条资金流水，按时间倒序。
// income 接口一次最多返回 1000 条，从结束时间往前分段查：第一次查整个时间段（稀疏账户一次就够）；
// 满页说明这段装不下，按这一页覆盖的时间跨度估算密度，缩小窗口重查这段的末尾；不满页就整段收下再往前。
func (a *Adapter) ListBills(ctx context.Context, query exchange.BillQuery) (exchange.BillPage, error) {
	if !a.Supports(execution.CapabilityBills) {
		return exchange.BillPage{}, exchange.Rejected("该账户不支持资金流水", nil)
	}
	if query.Limit <= 0 || query.End.Before(query.Start) {
		return exchange.BillPage{}, exchange.Rejected("invalid bill query", nil)
	}
	var entries []exchange.BillEntry
	end := query.End.UnixMilli()
	start := query.Start.UnixMilli()
	window := end - start + 1
	for requests := 0; end >= start && len(entries) < query.Limit; requests++ {
		if requests >= incomeMaxRequests {
			return exchange.BillPage{Entries: newestBills(entries, query.Limit), HasMore: true}, nil
		}
		from := max(start, end-window+1)
		rows, err := a.incomePage(ctx, from, end)
		if err != nil {
			// 查询到点或翻到一半被限频：已取到的照样返回，标记还有更早的。
			if requests > 0 && (ctx.Err() != nil || exchange.NotAccepted(err)) {
				return exchange.BillPage{Entries: newestBills(entries, query.Limit), HasMore: true}, nil
			}
			return exchange.BillPage{}, err
		}
		if len(rows) >= incomePageLimit && window > 1 {
			// 这一段装不下：满页 1000 条覆盖的跨度大约就是能装下的窗口，取它的八成重查同一段的末尾。
			window = max(min((rows[len(rows)-1].Time-rows[0].Time)*4/5, window/2), 1)
			continue
		}
		for _, row := range rows {
			entry, err := incomeEntry(row)
			if err != nil {
				return exchange.BillPage{}, err
			}
			entries = append(entries, entry)
		}
		end = from - 1
		if len(rows) < incomePageLimit/4 {
			window *= 2
		}
	}
	return exchange.BillPage{Entries: newestBills(entries, query.Limit), HasMore: len(entries) > query.Limit || end >= start}, nil
}

func (a *Adapter) incomePage(ctx context.Context, from, to int64) ([]incomePayload, error) {
	raw, err := a.request(ctx, http.MethodGet, a.path("", "/fapi/v1/income"), url.Values{
		"startTime": []string{strconv.FormatInt(from, 10)},
		"endTime":   []string{strconv.FormatInt(to, 10)},
		"limit":     []string{strconv.Itoa(incomePageLimit)},
	})
	if err != nil {
		return nil, classifyAPIError(err, raw)
	}
	var rows []incomePayload
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, exchange.Rejected("decode income", err)
	}
	return rows, nil
}

func incomeEntry(row incomePayload) (exchange.BillEntry, error) {
	amount, err := exchange.DecimalOrZero(row.Income)
	if err != nil {
		return exchange.BillEntry{}, err
	}
	if row.Time <= 0 || row.TranID.String() == "" {
		return exchange.BillEntry{}, exchange.Rejected("income row lacks time or tranId", errors.New(row.IncomeType))
	}
	return exchange.BillEntry{
		// tranId 在同一笔成交的手续费和已实现盈亏之间可能相同，带上类型保证唯一。
		ID:   row.TranID.String() + ":" + row.IncomeType,
		Time: millis(row.Time), Type: incomeBillType(row.IncomeType), ExchangeType: row.IncomeType,
		Asset: row.Asset, Amount: amount, ExchangeSymbol: row.Symbol, TradeID: row.TradeID, Info: row.Info,
	}, nil
}

func incomeBillType(value string) exchange.BillType {
	switch value {
	case "REALIZED_PNL":
		return exchange.BillRealizedPnL
	case "FUNDING_FEE", "SPECIAL_FUNDING_FEE": // 后者是股票类永续除息日的分红调整
		return exchange.BillFundingFee
	case "COMMISSION":
		return exchange.BillFee
	case "TRANSFER", "INTERNAL_TRANSFER":
		return exchange.BillTransfer
	case "INSURANCE_CLEAR":
		return exchange.BillLiquidation
	default:
		return exchange.BillOther
	}
}

func newestBills(entries []exchange.BillEntry, limit int) []exchange.BillEntry {
	exchange.SortBillsNewestFirst(entries)
	if len(entries) > limit {
		entries = entries[:limit]
	}
	return entries
}
