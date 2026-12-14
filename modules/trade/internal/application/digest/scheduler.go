package digest

import (
	"context"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"trpc.group/trpc-go/trpc-go/log"
)

const (
	digestTickInterval     = time.Minute
	digestScheduleTimeout  = 30 * time.Second
	maxStoredDigestErrRune = 500
)

// Run 以每分钟一次的频率巡检启用中的资产日报计划；ctx 取消时退出。
func (s *Service) Run(ctx context.Context) error {
	if s == nil {
		return nil
	}
	ticker := time.NewTicker(digestTickInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			// 每次巡检是一轮，各有一个链路号。
			roundCtx := tracecontext.Start(ctx, "")
			if err := s.RunTick(roundCtx); err != nil && ctx.Err() == nil {
				log.WarnContextf(roundCtx, "资产日报巡检失败：%v", err)
			}
		}
	}
}

// RunTick 执行一轮资产日报到期检查与投递：
// 对每条启用的计划，若按其时区当天时间已到 send_time 且 last_sent_date 早于今天，则生成正文并推送；
// 至少一个渠道送达即写入今天日期并清空 last_error；失败则写 last_error 并在当天后续分钟继续重试。
func (s *Service) RunTick(ctx context.Context) error {
	if s == nil || s.Store == nil || s.Performance == nil || s.Portfolio == nil || s.Monitor == nil {
		return ErrServiceConfig
	}
	if !s.tickMu.TryLock() {
		return nil
	}
	defer s.tickMu.Unlock()

	schedules, err := s.Store.ReadOnly().ListEnabledDigestSchedules(ctx)
	if err != nil {
		return err
	}
	now := s.now()
	for _, sched := range schedules {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.processSchedule(ctx, sched, now)
	}
	return nil
}

func (s *Service) processSchedule(ctx context.Context, sched store.DigestScheduleRecord, now time.Time) {
	loc, err := time.LoadLocation(strings.TrimSpace(sched.Timezone))
	if err != nil {
		s.recordError(ctx, sched, "资产日报计划配置有误", "无效的时区配置："+sched.Timezone)
		return
	}
	localNow := now.In(loc)
	today := localNow.Format("2006-01-02")
	hhmm := localNow.Format("15:04")

	// 当天已发送成功则跳过（一天只发一次）。
	if sched.LastSentDate >= today {
		return
	}
	// 尚未到达当天发送时刻。
	if hhmm < sched.SendTime {
		return
	}

	runCtx, cancel := context.WithTimeout(ctx, digestScheduleTimeout)
	defer cancel()

	title, body, buildErr := s.BuildDigest(runCtx, sched, now)
	if buildErr != nil {
		if ctx.Err() != nil {
			return
		}
		s.recordError(ctx, sched, "生成资产日报失败", buildErr.Error())
		return
	}

	delivery, sendErr := s.Monitor.SendDigest(runCtx, sched.SpaceID, title, body)
	if sendErr != nil {
		if ctx.Err() != nil {
			return
		}
		s.recordError(ctx, sched, "发送资产日报失败", sendErr.Error())
		return
	}
	if delivery.Attempted == 0 {
		s.recordError(ctx, sched, "资产日报没有可用渠道", ErrNoDigestChannels.Error())
		return
	}
	if delivery.Succeeded == 0 {
		s.recordError(ctx, sched, "资产日报全部渠道投递失败", summarizeChannelFailures(delivery.Results))
		return
	}
	if delivery.Succeeded < delivery.Attempted {
		log.WarnContextf(ctx, "资产日报部分渠道投递失败（space=%s schedule=%s，成功 %d/%d）：%s",
			sched.SpaceID, sched.ScheduleID, delivery.Succeeded, delivery.Attempted, summarizeChannelFailures(delivery.Results))
	}

	// 至少一个渠道送达即记当日已发并清错，避免重复轰炸已送达的群。
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.MarkDigestScheduleSent(sched.SpaceID, sched.ScheduleID, today)
	}); err != nil {
		log.WarnContextf(ctx, "写入资产日报发送日期失败（space=%s schedule=%s）：%v", sched.SpaceID, sched.ScheduleID, err)
	}
}

// recordError 记下这次失败的原因并打一条警告。失败的计划当天每分钟重试一次，原因与上次相同时不再写库、不再打日志：
// 没有日报渠道、Monitor 长时间不可达这类状态会持续很久，不能每分钟刷一条。
func (s *Service) recordError(ctx context.Context, sched store.DigestScheduleRecord, what, rawErr string) {
	msg := strings.TrimSpace(rawErr)
	if utf8.RuneCountInString(msg) > maxStoredDigestErrRune {
		msg = string([]rune(msg)[:maxStoredDigestErrRune])
	}
	if msg == sched.LastError {
		return
	}
	log.WarnContextf(ctx, "%s（space=%s schedule=%s）：%s", what, sched.SpaceID, sched.ScheduleID, msg)
	if err := s.Store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.MarkDigestScheduleError(sched.SpaceID, sched.ScheduleID, msg)
	}); err != nil {
		log.WarnContextf(ctx, "写入资产日报失败原因失败（space=%s schedule=%s）：%v", sched.SpaceID, sched.ScheduleID, err)
	}
}
