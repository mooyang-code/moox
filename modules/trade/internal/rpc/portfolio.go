package rpc

import (
	"context"

	portfolioapp "github.com/mooyang-code/moox/modules/trade/internal/application/portfolio"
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
	return &portfolioapp.Service{Store: s.Store, Positions: posLister}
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
