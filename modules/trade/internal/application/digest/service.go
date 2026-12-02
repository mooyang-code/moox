package digest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	performanceapp "github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	portfolioapp "github.com/mooyang-code/moox/modules/trade/internal/application/portfolio"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

var (
	// ErrServiceConfig 表示资产日报服务或其关键依赖未装配。
	ErrServiceConfig = errors.New("资产日报服务未配置")
	// ErrNoDigestChannels 表示 Monitor 当前未配置用途为 digest 或 all 的通知渠道。
	ErrNoDigestChannels = errors.New("未配置用途为日报或全部的通知渠道")
	// ErrDigestDeliveryFailed 表示日报投递调用失败或全部日报渠道发送失败。
	ErrDigestDeliveryFailed = errors.New("资产日报推送失败")
)

// UpsertScheduleCommand 是新增或更新资产日报计划的入参。
type UpsertScheduleCommand struct {
	SpaceID      string
	ScheduleID   string
	ScopeType    string
	ScopeID      string
	Enabled      bool
	Timezone     string
	SendTime     string
	RedactAmount bool
}

// TriggerResult 是手动立即试发资产日报的结果（含预览正文与逐渠道投递状态）。
type TriggerResult struct {
	Title        string
	MarkdownBody string
	Delivery     DeliveryResult
}

// Service 管理资产日报计划、构建 Markdown 正文、支持立即试发并驱动每分钟后台调度。
type Service struct {
	Store       *store.Store
	Performance *performanceapp.Service
	Portfolio   *portfolioapp.Service
	Monitor     MonitorDigestSender
	Now         func() time.Time

	tickMu sync.Mutex
}

func (s *Service) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// ListSchedules 列出指定空间内的全部资产日报计划。
func (s *Service) ListSchedules(ctx context.Context, spaceID string) ([]store.DigestScheduleRecord, error) {
	if s == nil || s.Store == nil {
		return nil, ErrServiceConfig
	}
	return s.Store.ReadOnly().ListDigestSchedules(ctx, spaceID)
}

// UpsertSchedule 新建或更新资产日报计划；未传 schedule_id 且该范围不存在计划时自动生成唯一 ID。
func (s *Service) UpsertSchedule(ctx context.Context, cmd UpsertScheduleCommand) (store.DigestScheduleRecord, error) {
	if s == nil || s.Store == nil {
		return store.DigestScheduleRecord{}, ErrServiceConfig
	}
	scheduleID := strings.TrimSpace(cmd.ScheduleID)
	if scheduleID == "" {
		generated, err := newDigestScheduleID()
		if err != nil {
			return store.DigestScheduleRecord{}, err
		}
		scheduleID = generated
	}
	var saved store.DigestScheduleRecord
	err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		rec, upsertErr := tx.UpsertDigestSchedule(store.DigestScheduleRecord{
			SpaceID:      cmd.SpaceID,
			ScheduleID:   scheduleID,
			ScopeType:    cmd.ScopeType,
			ScopeID:      cmd.ScopeID,
			Enabled:      cmd.Enabled,
			Timezone:     cmd.Timezone,
			SendTime:     cmd.SendTime,
			RedactAmount: cmd.RedactAmount,
		})
		if upsertErr != nil {
			return upsertErr
		}
		saved = rec
		// 保存时已经过了当天的发送时刻，就从明天开始发：新建、换范围、重新启用、把时刻改早都不会在一分钟内补发一份。
		// 想马上看效果用立即试发；Trade 重启后的当天补发不走这里，不受影响。
		if today, passed := sendTimePassed(rec, s.now()); passed && rec.LastSentDate < today {
			if markErr := tx.MarkDigestScheduleSent(rec.SpaceID, rec.ScheduleID, today); markErr != nil {
				return markErr
			}
			refreshed, getErr := tx.GetDigestSchedule(rec.SpaceID, rec.ScheduleID)
			if getErr != nil {
				return getErr
			}
			saved = refreshed
		}
		return nil
	})
	if err != nil {
		return store.DigestScheduleRecord{}, err
	}
	return saved, nil
}

// DeleteSchedule 删除指定的资产日报计划。
func (s *Service) DeleteSchedule(ctx context.Context, spaceID, scheduleID string) error {
	if s == nil || s.Store == nil {
		return ErrServiceConfig
	}
	return s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.DeleteDigestSchedule(spaceID, scheduleID)
	})
}

// TriggerNow 立即按指定计划生成资产日报并通过 Monitor 推送（不修改 c_last_sent_date，避免误跳过当日定时发送）。
func (s *Service) TriggerNow(ctx context.Context, spaceID, scheduleID string) (TriggerResult, error) {
	if s == nil || s.Store == nil || s.Performance == nil || s.Portfolio == nil || s.Monitor == nil {
		return TriggerResult{}, ErrServiceConfig
	}
	spaceID = strings.TrimSpace(spaceID)
	scheduleID = strings.TrimSpace(scheduleID)
	if spaceID == "" || scheduleID == "" {
		return TriggerResult{}, fmt.Errorf("%w: space_id 与 schedule_id 不能为空", store.ErrInvalidRecord)
	}
	sched, err := s.Store.ReadOnly().GetDigestSchedule(ctx, spaceID, scheduleID)
	if err != nil {
		return TriggerResult{}, err
	}
	title, body, err := s.BuildDigest(ctx, sched, s.now())
	if err != nil {
		return TriggerResult{}, err
	}
	delivery, err := s.Monitor.SendDigest(ctx, spaceID, title, body)
	if err != nil {
		return TriggerResult{Title: title, MarkdownBody: body}, fmt.Errorf("%w：%v", ErrDigestDeliveryFailed, err)
	}
	res := TriggerResult{
		Title:        title,
		MarkdownBody: body,
		Delivery:     delivery,
	}
	if delivery.Attempted == 0 {
		return res, ErrNoDigestChannels
	}
	if delivery.Succeeded == 0 {
		return res, fmt.Errorf("%w：%s", ErrDigestDeliveryFailed, summarizeChannelFailures(delivery.Results))
	}
	return res, nil
}

func newDigestScheduleID() (string, error) {
	var raw [6]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("生成日报计划 ID 失败：%w", err)
	}
	return "ds_" + hex.EncodeToString(raw[:]), nil
}

func summarizeChannelFailures(results []ChannelDeliveryResult) string {
	var parts []string
	for _, r := range results {
		if r.Success {
			continue
		}
		msg := strings.TrimSpace(r.ErrorMessage)
		if msg == "" {
			msg = "未知失败"
		}
		// 保留中文标识，避免经过 RPC userFacingLayers 时被误判为纯英文内部原因剥离。
		parts = append(parts, fmt.Sprintf("渠道 %s(%s) 失败：%s", r.ChannelType, r.ChannelID, msg))
	}
	if len(parts) == 0 {
		return "全部日报渠道推送失败"
	}
	return strings.Join(parts, "；")
}

// sendTimePassed 按计划的时区判断现在是否已过当天的发送时刻，同时返回当地的今天日期。计划停用或时区无效时返回 false。
func sendTimePassed(sched store.DigestScheduleRecord, now time.Time) (string, bool) {
	if !sched.Enabled {
		return "", false
	}
	loc, err := time.LoadLocation(strings.TrimSpace(sched.Timezone))
	if err != nil {
		return "", false
	}
	localNow := now.In(loc)
	return localNow.Format("2006-01-02"), localNow.Format("15:04") >= sched.SendTime
}
