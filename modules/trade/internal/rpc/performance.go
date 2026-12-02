package rpc

import (
	"context"
	"math"
	"strconv"
	"strings"

	cashflowapp "github.com/mooyang-code/moox/modules/trade/internal/application/cashflow"
	performanceapp "github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
)

func (s *ConsoleServer) GetPortfolioPerformance(
	ctx context.Context,
	req *tradepb.GetPortfolioPerformanceReq,
) (*tradepb.GetPortfolioPerformanceRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.GetPortfolioPerformanceRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	svc := s.performanceService()
	if svc == nil {
		return &tradepb.GetPortfolioPerformanceRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	res, err := svc.GetPerformance(ctx, performanceapp.Query{
		SpaceID:          spaceID,
		LogicalAccountID: req.GetLogicalAccountId(),
		TagID:            req.GetTagId(),
		StartTime:        req.GetStartTime(),
		EndTime:          req.GetEndTime(),
		BTCDenominated:   req.GetBtcDenominated(),
		Environment:      string(environmentFromPB(req.GetEnvironment())),
		SettlementAsset:  req.GetSettlementAsset(),
	})
	if err != nil {
		return &tradepb.GetPortfolioPerformanceRsp{RetInfo: errorInfo(err)}, nil
	}

	curve := make([]*tradepb.PortfolioNavPoint, 0, len(res.Curve))
	for _, pt := range res.Curve {
		curve = append(curve, &tradepb.PortfolioNavPoint{
			BucketTime: pt.BucketTime,
			Equity:     formatDecimal(pt.Equity, 8),
			Nav:        formatDecimal(pt.NAV, 8),
			BasisReset: pt.Reset,
		})
	}
	periodReturns := make([]*tradepb.PortfolioPeriodReturn, 0, len(res.PeriodReturns))
	for _, pr := range res.PeriodReturns {
		periodReturns = append(periodReturns, &tradepb.PortfolioPeriodReturn{
			Period:     pr.Period,
			ReturnRate: formatOptionalDecimal(pr.ReturnRate, 8),
			NetPnl:     formatOptionalDecimal(pr.NetPnL, 8),
		})
	}
	underwater := make([]*tradepb.PortfolioDrawdownPoint, 0, len(res.Underwater))
	for _, u := range res.Underwater {
		underwater = append(underwater, &tradepb.PortfolioDrawdownPoint{
			Time:     u.Time.UnixMilli(),
			Drawdown: formatFloat(u.Drawdown, 6),
		})
	}
	cashflows := make([]*tradepb.Cashflow, 0, len(res.Cashflows))
	for _, cf := range res.Cashflows {
		cashflows = append(cashflows, cashflowToPB(cf))
	}

	return &tradepb.GetPortfolioPerformanceRsp{
		RetInfo:                  success(),
		SettlementAsset:          res.SettlementAsset,
		Environment:              environmentToPB(res.Environment),
		BtcDenominated:           res.BTCDenominated,
		CurrentEquity:            formatOptionalDecimal(res.CurrentEquity, 8),
		CurrentNav:               formatOptionalDecimal(res.CurrentNAV, 6),
		WindowReturn:             formatOptionalDecimal(res.WindowReturn, 8),
		WindowNetPnl:             formatOptionalDecimal(res.WindowNetPnL, 8),
		Curve:                    curve,
		PeriodReturns:            periodReturns,
		Metrics:                  portfolioMetricsToPB(res.Metrics),
		Underwater:               underwater,
		Cashflows:                cashflows,
		PendingCashflowCount:     res.PendingCashflowCount,
		DrawdownWarningThreshold: formatFloat(res.DrawdownWarningThreshold, 6),
		DrawdownExceedsThreshold: res.DrawdownExceedsThreshold,
	}, nil
}

func (s *ConsoleServer) ListCashflows(
	ctx context.Context,
	req *tradepb.ListCashflowsReq,
) (*tradepb.ListCashflowsRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.ListCashflowsRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	svc := s.cashflowService()
	if svc == nil {
		return &tradepb.ListCashflowsRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	records, err := svc.List(ctx, cashflowapp.ListQuery{
		SpaceID:          spaceID,
		LogicalAccountID: req.GetLogicalAccountId(),
		TagID:            req.GetTagId(),
		Status:           req.GetStatus(),
		FromMS:           req.GetStartTime(),
		ToMS:             req.GetEndTime(),
		Limit:            int(req.GetLimit()),
	})
	if err != nil {
		return &tradepb.ListCashflowsRsp{RetInfo: errorInfo(err)}, nil
	}
	out := make([]*tradepb.Cashflow, 0, len(records))
	for _, r := range records {
		out = append(out, cashflowToPB(r))
	}
	return &tradepb.ListCashflowsRsp{RetInfo: success(), Cashflows: out}, nil
}

func (s *ConsoleServer) CreateManualCashflow(
	ctx context.Context,
	req *tradepb.CreateManualCashflowReq,
) (*tradepb.CreateManualCashflowRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.CreateManualCashflowRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	svc := s.cashflowService()
	if svc == nil {
		return &tradepb.CreateManualCashflowRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	record, err := svc.CreateManual(ctx, cashflowapp.CreateManualCommand{
		SpaceID:          spaceID,
		LogicalAccountID: req.GetLogicalAccountId(),
		TradingAccountID: req.GetTradingAccountId(),
		Asset:            req.GetAsset(),
		Amount:           req.GetAmount(),
		Value:            req.GetValue(),
		OccurredAt:       req.GetOccurredAt(),
		Note:             req.GetNote(),
	})
	if err != nil {
		return &tradepb.CreateManualCashflowRsp{RetInfo: errorInfo(err)}, nil
	}
	return &tradepb.CreateManualCashflowRsp{RetInfo: success(), Cashflow: cashflowToPB(record)}, nil
}

func (s *ConsoleServer) UpdateCashflow(
	ctx context.Context,
	req *tradepb.UpdateCashflowReq,
) (*tradepb.UpdateCashflowRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.UpdateCashflowRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	svc := s.cashflowService()
	if svc == nil {
		return &tradepb.UpdateCashflowRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	record, err := svc.Update(ctx, cashflowapp.UpdateCommand{
		SpaceID:    spaceID,
		CashflowID: req.GetCashflowId(),
		Status:     req.Status,
		Note:       req.Note,
	})
	if err != nil {
		return &tradepb.UpdateCashflowRsp{RetInfo: errorInfo(err)}, nil
	}
	return &tradepb.UpdateCashflowRsp{RetInfo: success(), Cashflow: cashflowToPB(record)}, nil
}

func (s *ConsoleServer) cashflowService() *cashflowapp.Service {
	if s != nil && s.Cashflows != nil {
		return s.Cashflows
	}
	if s == nil || s.Store == nil {
		return nil
	}
	return &cashflowapp.Service{Store: s.Store}
}

func (s *ConsoleServer) performanceService() *performanceapp.Service {
	if s != nil && s.Performance != nil {
		return s.Performance
	}
	if s == nil || s.Store == nil {
		return nil
	}
	return &performanceapp.Service{Store: s.Store}
}

func cashflowToPB(record store.CashflowRecord) *tradepb.Cashflow {
	return &tradepb.Cashflow{
		CashflowId:       record.CashflowID,
		SpaceId:          record.SpaceID,
		LogicalAccountId: record.LogicalAccountID,
		TradingAccountId: record.TradingAccountID,
		CashflowSource:   record.Source,
		Asset:            record.Asset,
		Amount:           record.Amount,
		Value:            record.Value,
		ValuationSource:  record.ValuationSource,
		ExchangeRefId:    record.ExchangeRefID,
		OccurredAt:       record.OccurredAt,
		Status:           record.Status,
		Note:             record.Note,
		CreatedAt:        unixMilli(record.CreatedAt),
		UpdatedAt:        unixMilli(record.UpdatedAt),
	}
}

func portfolioMetricsToPB(m performanceapp.Metrics) *tradepb.PortfolioMetrics {
	return &tradepb.PortfolioMetrics{
		MaxDrawdown:              formatFloat(m.MaxDrawdown, 6),
		CurrentDrawdown:          formatFloat(m.CurrentDrawdown, 6),
		MaxDrawdownPeakAt:        m.MaxDrawdownPeakAt,
		MaxDrawdownTroughAt:      m.MaxDrawdownTroughAt,
		MaxDrawdownRecoveredAt:   m.MaxDrawdownRecoveredAt,
		MaxDrawdownDays:          m.MaxDrawdownDays,
		MaxDrawdownRecoveryDays:  m.MaxDrawdownRecoveryDays,
		AnnualizedReturn:         formatOptionalFloat(m.AnnualizedReturn, 6),
		AnnualizedVolatility:     formatOptionalFloat(m.AnnualizedVolatility, 6),
		SharpeRatio:              formatOptionalFloat(m.SharpeRatio, 4),
		SortinoRatio:             formatOptionalFloat(m.SortinoRatio, 4),
		CalmarRatio:              formatOptionalFloat(m.CalmarRatio, 4),
		ProfitDays:               m.ProfitDays,
		LossDays:                 m.LossDays,
		FlatDays:                 m.FlatDays,
		DailyWinRate:             formatOptionalFloat(m.DailyWinRate, 6),
		DailyPayoffRatio:         formatOptionalFloat(m.DailyPayoffRatio, 4),
		TradingDays:              m.TradingDays,
		DailyReturnSamples:       m.DailyReturnSamples,
		InsufficientSampleReason: m.InsufficientReason,
	}
}

func formatDecimal(d shared.Decimal, scale int) string {
	return performanceapp.RoundHalfUp(d, scale).String()
}

func formatOptionalDecimal(d *shared.Decimal, scale int) *string {
	if d == nil {
		return nil
	}
	v := formatDecimal(*d, scale)
	return &v
}

func formatFloat(v float64, places int) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "0"
	}
	if places < 0 {
		places = 0
	}
	s := strconv.FormatFloat(v, 'f', places, 64)
	if places > 0 && strings.Contains(s, ".") {
		s = strings.TrimRight(s, "0")
		s = strings.TrimRight(s, ".")
	}
	if s == "-0" || s == "" {
		return "0"
	}
	return s
}

func formatOptionalFloat(v *float64, places int) *string {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
		return nil
	}
	s := formatFloat(*v, places)
	return &s
}
