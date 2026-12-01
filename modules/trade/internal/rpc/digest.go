package rpc

import (
	"context"

	digestapp "github.com/mooyang-code/moox/modules/trade/internal/application/digest"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
)

// ListDigestSchedules 列出当前空间的全部资产日报计划。
func (s *ConsoleServer) ListDigestSchedules(
	ctx context.Context,
	req *tradepb.ListDigestSchedulesReq,
) (*tradepb.ListDigestSchedulesRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.ListDigestSchedulesRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	if s.Digest == nil {
		return &tradepb.ListDigestSchedulesRsp{RetInfo: errorInfo(digestapp.ErrServiceConfig)}, nil
	}
	records, err := s.Digest.ListSchedules(ctx, spaceID)
	if err != nil {
		return &tradepb.ListDigestSchedulesRsp{RetInfo: errorInfo(err)}, nil
	}
	items := make([]*tradepb.DigestSchedule, 0, len(records))
	for _, rec := range records {
		items = append(items, digestScheduleToPB(rec))
	}
	return &tradepb.ListDigestSchedulesRsp{
		RetInfo:   success(),
		Schedules: items,
	}, nil
}

// UpsertDigestSchedule 创建或更新一条资产日报计划。
func (s *ConsoleServer) UpsertDigestSchedule(
	ctx context.Context,
	req *tradepb.UpsertDigestScheduleReq,
) (*tradepb.UpsertDigestScheduleRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.UpsertDigestScheduleRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	if s.Digest == nil {
		return &tradepb.UpsertDigestScheduleRsp{RetInfo: errorInfo(digestapp.ErrServiceConfig)}, nil
	}
	saved, err := s.Digest.UpsertSchedule(ctx, digestapp.UpsertScheduleCommand{
		SpaceID:      spaceID,
		ScheduleID:   req.GetScheduleId(),
		ScopeType:    req.GetScopeType(),
		ScopeID:      req.GetScopeId(),
		Enabled:      req.GetEnabled(),
		Timezone:     req.GetTimezone(),
		SendTime:     req.GetSendTime(),
		RedactAmount: req.GetRedactAmount(),
	})
	if err != nil {
		return &tradepb.UpsertDigestScheduleRsp{RetInfo: errorInfo(err)}, nil
	}
	return &tradepb.UpsertDigestScheduleRsp{
		RetInfo:  success(),
		Schedule: digestScheduleToPB(saved),
	}, nil
}

// DeleteDigestSchedule 删除指定的资产日报计划。
func (s *ConsoleServer) DeleteDigestSchedule(
	ctx context.Context,
	req *tradepb.DeleteDigestScheduleReq,
) (*tradepb.DeleteDigestScheduleRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.DeleteDigestScheduleRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	if s.Digest == nil {
		return &tradepb.DeleteDigestScheduleRsp{RetInfo: errorInfo(digestapp.ErrServiceConfig)}, nil
	}
	if err := s.Digest.DeleteSchedule(ctx, spaceID, req.GetScheduleId()); err != nil {
		return &tradepb.DeleteDigestScheduleRsp{RetInfo: errorInfo(err)}, nil
	}
	return &tradepb.DeleteDigestScheduleRsp{RetInfo: success()}, nil
}

// TriggerDigestNow 立即按计划生成资产日报并推送到 Monitor 日报渠道（用于试发与验收）。
func (s *ConsoleServer) TriggerDigestNow(
	ctx context.Context,
	req *tradepb.TriggerDigestNowReq,
) (*tradepb.TriggerDigestNowRsp, error) {
	spaceID, err := requiredSpace(ctx)
	if err == nil {
		err = validatePB(req)
	}
	if err != nil {
		return &tradepb.TriggerDigestNowRsp{RetInfo: invalidOrErrorInfo(err)}, nil
	}
	if s.Digest == nil {
		return &tradepb.TriggerDigestNowRsp{RetInfo: errorInfo(digestapp.ErrServiceConfig)}, nil
	}
	res, err := s.Digest.TriggerNow(ctx, spaceID, req.GetScheduleId())
	targets := make([]*tradepb.DigestDeliveryTarget, 0, len(res.Delivery.Results))
	for _, r := range res.Delivery.Results {
		targets = append(targets, &tradepb.DigestDeliveryTarget{
			TargetId:     r.ChannelID,
			TargetType:   r.ChannelType,
			Success:      r.Success,
			ErrorMessage: r.ErrorMessage,
		})
	}
	rsp := &tradepb.TriggerDigestNowRsp{
		RetInfo:      success(),
		Title:        res.Title,
		MarkdownBody: res.MarkdownBody,
		Attempted:    res.Delivery.Attempted,
		Succeeded:    res.Delivery.Succeeded,
		Results:      targets,
	}
	if err != nil {
		rsp.RetInfo = errorInfo(err)
	}
	return rsp, nil
}

func digestScheduleToPB(rec store.DigestScheduleRecord) *tradepb.DigestSchedule {
	return &tradepb.DigestSchedule{
		ScheduleId:   rec.ScheduleID,
		SpaceId:      rec.SpaceID,
		ScopeType:    rec.ScopeType,
		ScopeId:      rec.ScopeID,
		Enabled:      rec.Enabled,
		Timezone:     rec.Timezone,
		SendTime:     rec.SendTime,
		RedactAmount: rec.RedactAmount,
		LastSentDate: rec.LastSentDate,
		LastError:    rec.LastError,
		CreatedAt:    rec.CreatedAt.UnixMilli(),
		UpdatedAt:    rec.UpdatedAt.UnixMilli(),
	}
}
