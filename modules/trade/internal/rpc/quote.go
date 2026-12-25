package rpc

import (
	"context"
	"errors"

	accountapp "github.com/mooyang-code/moox/modules/trade/internal/application/account"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"gorm.io/gorm"
)

// GetInstrumentQuote 返回账户能交易的一个标的的最新报价，供下单表单换算金额。只读，不影响下单时另取的参考价。
func (s *ConsoleServer) GetInstrumentQuote(ctx context.Context, req *tradepb.GetInstrumentQuoteReq) (*tradepb.GetInstrumentQuoteRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.GetInstrumentQuoteRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	if s.Store == nil || s.Adapters == nil {
		return &tradepb.GetInstrumentQuoteRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	instrumentID, err := accountInstrumentID(ctx, s.Store.ReadOnly(), spaceID, req.GetTradingAccountId(), req.GetInstrumentId())
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = accountapp.ErrAccountNotFound
	}
	if err != nil {
		return &tradepb.GetInstrumentQuoteRsp{RetInfo: instrumentErrorInfo(err)}, nil
	}
	record, err := s.Store.ReadOnly().GetInstrumentByIDForAccount(ctx, spaceID, req.GetTradingAccountId(), instrumentID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		err = errInstrumentNotInAccount
	}
	if err != nil {
		return &tradepb.GetInstrumentQuoteRsp{RetInfo: errorInfo(err)}, nil
	}
	adapter, err := s.Adapters.Adapter(req.GetTradingAccountId())
	if err != nil {
		return &tradepb.GetInstrumentQuoteRsp{RetInfo: errorInfo(err)}, nil
	}
	quote, err := adapter.GetQuote(ctx, exchange.NewSymbolKey(record.MarketType, record.ExchangeSymbol))
	if err != nil {
		return &tradepb.GetInstrumentQuoteRsp{RetInfo: errorInfo(err)}, nil
	}
	// 没有的价写空串，页面据此知道“没有”，不会当成 0。
	price := func(value shared.Decimal) string {
		if value.IsZero() || value.IsNegative() {
			return ""
		}
		return value.String()
	}
	return &tradepb.GetInstrumentQuoteRsp{
		RetInfo: success(), Bid: price(quote.Bid), Ask: price(quote.Ask), Last: price(quote.Last),
		SourceTime: shared.UnixMilli(quote.SourceTime), Halted: quote.Halted,
	}, nil
}
