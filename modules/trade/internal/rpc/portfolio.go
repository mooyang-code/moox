package rpc

import (
	"context"

	equityapp "github.com/mooyang-code/moox/modules/trade/internal/application/equity"
	portfolioapp "github.com/mooyang-code/moox/modules/trade/internal/application/portfolio"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
)

func (s *ConsoleServer) ListPortfolioTags(
	ctx context.Context,
	req *tradepb.ListPortfolioTagsReq,
) (*tradepb.ListPortfolioTagsRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.ListPortfolioTagsRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	svc := s.portfolioService()
	if svc == nil {
		return &tradepb.ListPortfolioTagsRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	tags, err := svc.ListTags(ctx, spaceID)
	if err != nil {
		return &tradepb.ListPortfolioTagsRsp{RetInfo: errorInfo(err)}, nil
	}
	out := make([]*tradepb.PortfolioTag, 0, len(tags))
	for _, tag := range tags {
		out = append(out, portfolioTagToPB(tag))
	}
	return &tradepb.ListPortfolioTagsRsp{RetInfo: success(), Tags: out}, nil
}

func (s *ConsoleServer) CreatePortfolioTag(
	ctx context.Context,
	req *tradepb.CreatePortfolioTagReq,
) (*tradepb.CreatePortfolioTagRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.CreatePortfolioTagRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	svc := s.portfolioService()
	if svc == nil {
		return &tradepb.CreatePortfolioTagRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	tag, err := svc.CreateTag(ctx, portfolioapp.CreateTagCommand{
		SpaceID:           spaceID,
		Name:              req.GetName(),
		Description:       req.GetDescription(),
		Color:             req.GetColor(),
		LogicalAccountIDs: req.GetLogicalAccountIds(),
	})
	if err != nil {
		return &tradepb.CreatePortfolioTagRsp{RetInfo: errorInfo(err)}, nil
	}
	return &tradepb.CreatePortfolioTagRsp{RetInfo: success(), Tag: portfolioTagToPB(tag)}, nil
}

func (s *ConsoleServer) UpdatePortfolioTag(
	ctx context.Context,
	req *tradepb.UpdatePortfolioTagReq,
) (*tradepb.UpdatePortfolioTagRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.UpdatePortfolioTagRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	svc := s.portfolioService()
	if svc == nil {
		return &tradepb.UpdatePortfolioTagRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	tag, err := svc.UpdateTag(ctx, portfolioapp.UpdateTagCommand{
		SpaceID:     spaceID,
		TagID:       req.GetTagId(),
		Name:        req.GetName(),
		Description: req.GetDescription(),
		Color:       req.GetColor(),
	})
	if err != nil {
		return &tradepb.UpdatePortfolioTagRsp{RetInfo: errorInfo(err)}, nil
	}
	return &tradepb.UpdatePortfolioTagRsp{RetInfo: success(), Tag: portfolioTagToPB(tag)}, nil
}

func (s *ConsoleServer) DeletePortfolioTag(
	ctx context.Context,
	req *tradepb.DeletePortfolioTagReq,
) (*tradepb.DeletePortfolioTagRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.DeletePortfolioTagRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	svc := s.portfolioService()
	if svc == nil {
		return &tradepb.DeletePortfolioTagRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	if err := svc.DeleteTag(ctx, spaceID, req.GetTagId()); err != nil {
		return &tradepb.DeletePortfolioTagRsp{RetInfo: errorInfo(err)}, nil
	}
	return &tradepb.DeletePortfolioTagRsp{RetInfo: success()}, nil
}

func (s *ConsoleServer) SetPortfolioTagMembers(
	ctx context.Context,
	req *tradepb.SetPortfolioTagMembersReq,
) (*tradepb.SetPortfolioTagMembersRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.SetPortfolioTagMembersRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	svc := s.portfolioService()
	if svc == nil {
		return &tradepb.SetPortfolioTagMembersRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	tag, err := svc.SetTagMembers(ctx, spaceID, req.GetTagId(), req.GetLogicalAccountIds())
	if err != nil {
		return &tradepb.SetPortfolioTagMembersRsp{RetInfo: errorInfo(err)}, nil
	}
	return &tradepb.SetPortfolioTagMembersRsp{RetInfo: success(), Tag: portfolioTagToPB(tag)}, nil
}

func (s *ConsoleServer) QueryCrossAccountExposure(
	ctx context.Context,
	req *tradepb.QueryCrossAccountExposureReq,
) (*tradepb.QueryCrossAccountExposureRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.QueryCrossAccountExposureRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	svc := s.portfolioService()
	if svc == nil {
		return &tradepb.QueryCrossAccountExposureRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	res, err := svc.QueryCrossAccountExposure(ctx, portfolioapp.CrossAccountExposureQuery{
		SpaceID:         spaceID,
		Environment:     string(environmentFromPB(req.GetEnvironment())),
		TagID:           req.GetTagId(),
		SettlementAsset: req.GetSettlementAsset(),
	})
	if err != nil {
		return &tradepb.QueryCrossAccountExposureRsp{RetInfo: errorInfo(err)}, nil
	}
	items := make([]*tradepb.CrossAccountExposureItem, 0, len(res.Items))
	for _, item := range res.Items {
		items = append(items, &tradepb.CrossAccountExposureItem{
			Asset:               item.Asset,
			SignedQuantity:      item.SignedQuantity.String(),
			NetNotional:         formatDecimal(item.NetNotional, 8),
			GrossNotional:       formatDecimal(item.GrossNotional, 8),
			LongNotional:        formatDecimal(item.LongNotional, 8),
			ShortNotional:       formatDecimal(item.ShortNotional, 8),
			LogicalAccountCount: item.LogicalAccountCount,
			LogicalAccountIds:   item.LogicalAccountIDs,
			EquityRatio:         formatOptionalDecimal(item.EquityRatio, 8),
			ExceedsThreshold:    item.ExceedsThreshold,
			ValuationIncomplete: item.ValuationIncomplete,
		})
	}
	return &tradepb.QueryCrossAccountExposureRsp{
		RetInfo:                success(),
		Environment:            environmentToPB(res.Environment),
		SettlementAsset:        res.SettlementAsset,
		LogicalAccountCount:    res.LogicalAccountCount,
		TotalEquity:            formatDecimal(res.TotalEquity, 8),
		TotalEquityIncomplete:  res.TotalEquityIncomplete,
		ConcentrationThreshold: formatFloat(res.ConcentrationThreshold, 6),
		Items:                  items,
	}, nil
}

func (s *ConsoleServer) QueryPositionPnlLeaders(
	ctx context.Context,
	req *tradepb.QueryPositionPnlLeadersReq,
) (*tradepb.QueryPositionPnlLeadersRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.QueryPositionPnlLeadersRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	svc := s.portfolioService()
	if svc == nil {
		return &tradepb.QueryPositionPnlLeadersRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	res, err := svc.QueryPositionPnlLeaders(ctx, portfolioapp.PositionPnlLeadersQuery{
		SpaceID:          spaceID,
		LogicalAccountID: req.GetLogicalAccountId(),
		TagID:            req.GetTagId(),
		Environment:      string(environmentFromPB(req.GetEnvironment())),
		SettlementAsset:  req.GetSettlementAsset(),
		WindowHours:      req.GetWindowHours(),
	})
	if err != nil {
		return &tradepb.QueryPositionPnlLeadersRsp{RetInfo: errorInfo(err)}, nil
	}
	return &tradepb.QueryPositionPnlLeadersRsp{
		RetInfo:         success(),
		Environment:     environmentToPB(res.Environment),
		SettlementAsset: res.SettlementAsset,
		WindowHours:     res.WindowHours,
		AsOf:            res.AsOf,
		Note:            res.Note,
		Gainers:         pnlLeadersToPB(res.Gainers),
		Losers:          pnlLeadersToPB(res.Losers),
		SkippedAssets:   res.SkippedAssets,
	}, nil
}

func (s *ConsoleServer) GetPositionAssetDetail(
	ctx context.Context,
	req *tradepb.GetPositionAssetDetailReq,
) (*tradepb.GetPositionAssetDetailRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.GetPositionAssetDetailRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	svc := s.portfolioService()
	if svc == nil {
		return &tradepb.GetPositionAssetDetailRsp{RetInfo: errorInfo(errServiceUnavailable)}, nil
	}
	res, err := svc.GetPositionAssetDetail(ctx, portfolioapp.PositionAssetDetailQuery{
		SpaceID:          spaceID,
		Asset:            req.GetAsset(),
		LogicalAccountID: req.GetLogicalAccountId(),
		TagID:            req.GetTagId(),
		Environment:      string(environmentFromPB(req.GetEnvironment())),
		SettlementAsset:  req.GetSettlementAsset(),
		Days:             req.GetDays(),
	})
	if err != nil {
		return &tradepb.GetPositionAssetDetailRsp{RetInfo: errorInfo(err)}, nil
	}
	klines := make([]*tradepb.PublicKline, 0, len(res.Klines))
	for _, k := range res.Klines {
		klines = append(klines, &tradepb.PublicKline{
			OpenTime:  k.OpenTime,
			CloseTime: k.CloseTime,
			Open:      k.Open,
			High:      k.High,
			Low:       k.Low,
			Close:     k.Close,
			Volume:    k.Volume,
		})
	}
	holdings := make([]*tradepb.AssetLogicalHolding, 0, len(res.Holdings))
	for _, h := range res.Holdings {
		holdings = append(holdings, &tradepb.AssetLogicalHolding{
			LogicalAccountId:   h.LogicalAccountID,
			LogicalAccountName: h.LogicalAccountName,
			TradingAccountId:   h.TradingAccountID,
			TradingAccountName: h.TradingAccountName,
			Exchange:           h.Exchange,
			ExecutionMode:      executionModeToPB(h.ExecutionMode),
			MarketType:         h.MarketType,
			InstrumentId:       h.InstrumentID,
			SignedQuantity:     h.SignedQuantity.String(),
			MarkPrice:          rawOptionalDecimal(h.MarkPrice),
			MarketValue:        formatOptionalDecimal(h.MarketValue, 8),
			EntryPrice:         rawOptionalDecimal(h.EntryPrice),
			ShowCostLine:       h.ShowCostLine,
			UnrealizedPnl:      formatOptionalDecimal(h.UnrealizedPnL, 8),
		})
	}
	fills := make([]*tradepb.AssetFillMarker, 0, len(res.Fills))
	for _, f := range res.Fills {
		fills = append(fills, &tradepb.AssetFillMarker{
			FillId:             f.FillID,
			OrderId:            f.OrderID,
			LogicalAccountId:   f.LogicalAccountID,
			LogicalAccountName: f.LogicalAccountName,
			TradingAccountId:   f.TradingAccountID,
			MarketType:         f.MarketType,
			InstrumentId:       f.InstrumentID,
			Side:               sideToPB(f.Side),
			Price:              f.Price,
			Quantity:           f.Quantity,
			Fee:                f.Fee,
			FeeAsset:           f.FeeAsset,
			RealizedPnl:        f.RealizedPnL,
			TradedAt:           f.TradedAt,
		})
	}
	return &tradepb.GetPositionAssetDetailRsp{
		RetInfo:                 success(),
		Asset:                   res.Asset,
		SettlementAsset:         res.SettlementAsset,
		KlineSymbol:             res.KlineSymbol,
		KlineMarketType:         res.KlineMarketType,
		StartTime:               res.StartTime,
		EndTime:                 res.EndTime,
		Klines:                  klines,
		Holdings:                holdings,
		Fills:                   fills,
		FillsTruncated:          res.FillsTruncated,
		FillRetentionBoundaryAt: res.FillRetentionBoundaryAt,
		FillRetentionDays:       res.FillRetentionDays,
		FillRetentionNote:       res.FillRetentionNote,
	}, nil
}

func pnlLeadersToPB(items []portfolioapp.PositionPnlLeader) []*tradepb.PositionPnlLeader {
	out := make([]*tradepb.PositionPnlLeader, 0, len(items))
	for _, item := range items {
		out = append(out, &tradepb.PositionPnlLeader{
			Asset:               item.Asset,
			SignedQuantity:      item.SignedQuantity.String(),
			CurrentPrice:        item.CurrentPrice.String(),
			PastPrice:           item.PastPrice.String(),
			PriceChangePct:      formatDecimal(item.PriceChangePct, 8),
			CurrentNotional:     formatDecimal(item.CurrentNotional, 8),
			EstimatedPnl:        formatDecimal(item.EstimatedPnL, 8),
			LogicalAccountCount: item.LogicalAccountCount,
			LogicalAccountIds:   item.LogicalAccountIDs,
		})
	}
	return out
}

// rawOptionalDecimal 保留价格字段的原始十进制精度，避免极低单价加密货币被截断为 "0"。
func rawOptionalDecimal(d *shared.Decimal) *string {
	if d == nil {
		return nil
	}
	s := d.String()
	return &s
}

func (s *ConsoleServer) portfolioService() *portfolioapp.Service {
	if s != nil && s.Portfolio != nil {
		return s.Portfolio
	}
	if s == nil || s.Store == nil {
		return nil
	}
	var posLister portfolioapp.PositionLister
	if s.ExecutionServer != nil && s.ExecutionServer.Positions != nil {
		posLister = s.ExecutionServer.Positions
	}
	// 净敞口占比的分母要调唯一的组合权益函数：少了它页面只会显示“暂无”，所以兜底构造也必须带上。
	// 权益走只读连接：管理台的查询不占写连接。
	return &portfolioapp.Service{
		Store:     s.Store,
		Positions: posLister,
		Equity: &equityapp.Service{
			Store: s.Store.ReadOnly(), Adapters: s.Adapters, Exchanges: s.Exchanges,
			SourceMaxAge: equityapp.DisplayQuoteMaxAge,
		},
	}
}

func portfolioTagToPB(tag portfolioapp.Tag) *tradepb.PortfolioTag {
	return &tradepb.PortfolioTag{
		TagId:             tag.TagID,
		SpaceId:           tag.SpaceID,
		Name:              tag.Name,
		Description:       tag.Description,
		Color:             tag.Color,
		LogicalAccountIds: tag.LogicalAccountIDs,
		Environment:       environmentToPB(tag.Environment),
		SettlementAsset:   tag.SettlementAsset,
		CreatedAt:         unixMilli(tag.CreatedAt),
		UpdatedAt:         unixMilli(tag.UpdatedAt),
	}
}
