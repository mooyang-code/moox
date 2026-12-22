package rpc

import (
	"context"
	"errors"

	cashflowapp "github.com/mooyang-code/moox/modules/trade/internal/application/cashflow"
	delistapp "github.com/mooyang-code/moox/modules/trade/internal/application/delist"
	digestapp "github.com/mooyang-code/moox/modules/trade/internal/application/digest"
	performanceapp "github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	portfolioapp "github.com/mooyang-code/moox/modules/trade/internal/application/portfolio"
	riskapp "github.com/mooyang-code/moox/modules/trade/internal/application/risk"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"github.com/mooyang-code/moox/packages/lifecycle"
)

var errServiceUnavailable = errors.New("交易服务未配置")

// ConsoleServer 是对外唯一的业务服务，内嵌账户、组合、执行三组处理器。
type ConsoleServer struct {
	*AccountServer
	*LogicalAccountServer
	*ExecutionServer
	Store              *store.Store
	LiveTradingEnabled bool
	MatcherReady       func() bool
	Exchanges          execution.ExchangeCatalog
	Adapters           AdapterSource
	FlattenAccount     FlattenTradingAccountFunc
	// Delist 是下架名单、下架记录与持有者查询。
	Delist *delistapp.Service
	// Cashflows 是组合现金流查询、手工补录与状态核对服务。
	Cashflows *cashflowapp.Service
	// Performance 是组合与标签的单位净值及绩效查询服务。
	Performance *performanceapp.Service
	// Portfolio 是组合标签管理与跨账户净敞口查询服务。
	Portfolio *portfolioapp.Service
	// Digest 是资产日报计划管理与推送服务。
	Digest *digestapp.Service
	// Lifecycle 是模块的生命周期控制器（GetLifecycle、ControlLifecycle 转给它，见 lifecycle.go）。
	Lifecycle *lifecycle.Controller
	// Risk 是亏损风控：设置、当前读数、触发记录与人工解除。
	Risk *riskapp.Service
}

func (s *ConsoleServer) GetExecutionCapabilities(
	ctx context.Context,
	req *tradepb.GetExecutionCapabilitiesReq,
) (*tradepb.GetExecutionCapabilitiesRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.GetExecutionCapabilitiesRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	if s.Store == nil {
		return &tradepb.GetExecutionCapabilitiesRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	accountRecord, err := s.Store.ReadOnly().GetTradingAccount(ctx, spaceID, req.GetTradingAccountId())
	if err != nil {
		return &tradepb.GetExecutionCapabilitiesRsp{RetInfo: errorInfo(err)}, nil
	}
	matcherReady := true
	if s.MatcherReady != nil {
		matcherReady = s.MatcherReady()
	}
	if s.Exchanges == nil {
		return &tradepb.GetExecutionCapabilitiesRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	descriptor, _ := s.Exchanges.Descriptor(exchange.Exchange(accountRecord.Exchange))
	value := ResolveExecutionCapabilities(accountRecord, descriptor, s.LiveTradingEnabled, matcherReady)
	capabilities := &tradepb.ExecutionCapabilities{
		CanPlaceOrder: value.CanPlaceOrder, UnavailableReason: value.UnavailableReason,
		CanClosePaperAccount: value.CanClosePaperAccount,
	}
	_, ledgerErr := s.ledgerSource(accountRecord.TradingAccountID)
	capabilities.Ledger = ledgerCapability(ledgerErr)
	for _, item := range value.OrderTypes {
		capabilities.OrderTypes = append(capabilities.OrderTypes, orderTypeToPB(string(item)))
	}
	for _, item := range value.FillPolicies {
		capabilities.FillPolicies = append(capabilities.FillPolicies, fillPolicyToPB(string(item)))
	}
	return &tradepb.GetExecutionCapabilitiesRsp{RetInfo: success(), Capabilities: capabilities}, nil
}

// ListTradableInstruments 返回账户当前可下单的标的和数量规则，供下单表单使用。
func (s *ConsoleServer) ListTradableInstruments(
	ctx context.Context,
	req *tradepb.ListTradableInstrumentsReq,
) (*tradepb.ListTradableInstrumentsRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.ListTradableInstrumentsRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	if s.Store == nil {
		return &tradepb.ListTradableInstrumentsRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	st := s.Store.ReadOnly()
	account, err := st.GetTradingAccount(ctx, spaceID, req.GetTradingAccountId())
	if err != nil {
		return &tradepb.ListTradableInstrumentsRsp{RetInfo: errorInfo(err)}, nil
	}
	records, err := st.ListInstrumentsForAccount(ctx, account.TradingAccountID)
	if err != nil {
		return &tradepb.ListTradableInstrumentsRsp{RetInfo: errorInfo(err)}, nil
	}
	rsp := &tradepb.ListTradableInstrumentsRsp{RetInfo: success()}
	for _, record := range records {
		if !exchange.StatusTradable(record.Status) {
			continue
		}
		if record.SettlementAsset != "" && record.SettlementAsset != account.SettlementAsset {
			continue
		}
		rsp.Instruments = append(rsp.Instruments, tradableInstrumentToPB(record))
	}
	return rsp, nil
}

func tradableInstrumentToPB(record store.InstrumentRecord) *tradepb.TradableInstrument {
	step := shared.MustDecimal(record.ExchangeQuantityStep)
	minimum := shared.MustDecimal(record.MinExchangeQuantity)
	if exchange.RuleFor(record.MarketType).ContractValue {
		contractValue := shared.MustDecimal(record.ContractValue)
		step, minimum = step.Mul(contractValue), minimum.Mul(contractValue)
	}
	return &tradepb.TradableInstrument{
		InstrumentId: record.InstrumentID, QuantityStep: step.String(), MinQuantity: minimum.String(),
		MinNotional: record.MinNotional, PriceTick: record.PriceTick,
	}
}

func marketTypes(markets []string) []exchange.MarketType {
	result := make([]exchange.MarketType, len(markets))
	for i, market := range markets {
		result[i] = exchange.MarketType(market)
	}
	return result
}
