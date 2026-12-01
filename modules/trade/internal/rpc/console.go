package rpc

import (
	"context"
	"errors"
	"time"

	cashflowapp "github.com/mooyang-code/moox/modules/trade/internal/application/cashflow"
	delistapp "github.com/mooyang-code/moox/modules/trade/internal/application/delist"
	digestapp "github.com/mooyang-code/moox/modules/trade/internal/application/digest"
	performanceapp "github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	portfolioapp "github.com/mooyang-code/moox/modules/trade/internal/application/portfolio"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"github.com/mooyang-code/moox/packages/lifecycle"
)

var (
	errServiceUnavailable = errors.New("交易服务未配置")
	errInvalidCurveTarget = errors.New("权益曲线要指定且只能指定一个账户或组合")
)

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

const (
	// 权益曲线默认只看最近 30 天；跨度超过 2 天按 15 分钟、超过 30 天按小时取每桶最后一点；最多返回 3000 点。
	equityCurveDefaultSpan  = 30 * 24 * time.Hour
	equityCurveFineSpan     = 2 * 24 * time.Hour
	equityCurveMinuteBucket = time.Minute
	equityCurveQuarterHour  = 15 * time.Minute
	equityCurveHourBucket   = time.Hour
	equityCurveMaxPoints    = 3000
)

// equityCurveRange 补全权益曲线的起止（毫秒），并按跨度定桶宽（毫秒）：起止为 0 时取到现在为止的最近 30 天。
// 净值点本来每分钟一个，所以 2 天内的桶宽取 1 分钟就是不降采样。跨度太长、按桶宽会超过 3000 点时，桶宽放宽到刚好装下。
func equityCurveRange(from, to int64, now time.Time) (int64, int64, int64) {
	if to <= 0 {
		to = now.UnixMilli()
	}
	if from <= 0 {
		from = to - equityCurveDefaultSpan.Milliseconds()
	}
	span := time.Duration(to-from) * time.Millisecond
	bucket := equityCurveMinuteBucket
	switch {
	case span > equityCurveDefaultSpan:
		bucket = equityCurveHourBucket
	case span > equityCurveFineSpan:
		bucket = equityCurveQuarterHour
	}
	// 桶按绝对时间对齐，范围首尾各可能落在不满的桶里，所以桶数最多 floor(span/桶宽) + 2，再加上单独保留的第一点，
	// 最多 floor(span/桶宽) + 3 个。桶宽向上取整到 span/桶宽 ≤ 最大点数 - 3，总点数就不会超过最大点数。
	const fitBuckets = equityCurveMaxPoints - 3
	if fit := ((to - from) + fitBuckets - 1) / fitBuckets; fit > bucket.Milliseconds() {
		return from, to, fit
	}
	return from, to, bucket.Milliseconds()
}

func (s *ConsoleServer) QueryEquityCurve(
	ctx context.Context,
	req *tradepb.QueryEquityCurveReq,
) (*tradepb.QueryEquityCurveRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.QueryEquityCurveRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	if s.Store == nil {
		return &tradepb.QueryEquityCurveRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	if (req.GetTradingAccountId() == "") == (req.GetLogicalAccountId() == "") {
		return &tradepb.QueryEquityCurveRsp{RetInfo: invalidInfo(errInvalidCurveTarget)}, nil
	}
	from, to, bucket := equityCurveRange(req.GetStartTime(), req.GetEndTime(), time.Now())
	var records []store.EquityPointRecord
	st := s.Store.ReadOnly()
	if req.GetTradingAccountId() != "" {
		records, err = st.QueryAccountEquityCurve(ctx, spaceID, req.GetTradingAccountId(), from, to, bucket)
	} else {
		records, err = st.QueryLogicalAccountEquityCurve(ctx, spaceID, req.GetLogicalAccountId(), from, to, bucket)
	}
	if err != nil {
		return &tradepb.QueryEquityCurveRsp{RetInfo: errorInfo(err)}, nil
	}
	points := make([]*tradepb.EquityPoint, 0, len(records))
	for _, record := range records {
		point := &tradepb.EquityPoint{BucketTime: record.BucketTime, Equity: record.Equity, AvailableFunds: record.AvailableFunds, UsedMargin: record.UsedMargin, SourceTime: record.SourceTime}
		if record.UnrealizedPnL != nil {
			value := *record.UnrealizedPnL
			point.UnrealizedPnl = &value
		}
		points = append(points, point)
	}
	return &tradepb.QueryEquityCurveRsp{RetInfo: success(), Points: points}, nil
}

func marketTypes(markets []string) []exchange.MarketType {
	result := make([]exchange.MarketType, len(markets))
	for i, market := range markets {
		result[i] = exchange.MarketType(market)
	}
	return result
}
