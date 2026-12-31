package klinecheck

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/taskresult"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"trpc.group/trpc-go/trpc-go/log"
)

type fundingFixCandidate struct {
	datasetID string
	frequency string
	market    marketfetch.PlanMarket
	marketKey string
	hasRate   bool
	hasCount  bool
}

type fundingFixGroupKey struct {
	datasetID string
	barStart  int64
}

type fundingFixGroup struct {
	datasetID string
	frequency string
	barStart  time.Time
	barEnd    time.Time
	subjects  map[string]struct{}
}

type chunkTargetKey struct {
	datasetID string
	subjectID string
	fromMS    int64
}

// planFundingFields 返回补采路由计划里的指定数据集分别是否显式选了 funding_rate 与 funding_count。
func planFundingFields(plan *marketfetch.Plan, datasetID, frequency string) (hasRate, hasCount bool) {
	if plan == nil {
		return false, false
	}
	wantKey := DatasetKey(datasetID, frequency)
	for _, dataset := range plan.Datasets {
		if marketfetch.PlanDatasetKeyOf(dataset) == wantKey {
			return domain.HasOutputField(dataset.OutputFields, domain.FieldFundingRate),
				domain.HasOutputField(dataset.OutputFields, domain.FieldFundingCount)
		}
	}
	return false, false
}

// planHasSCFUnsupportedExtraField 判断补采路由计划里的指定数据集是否显式选了不支持云函数执行的附加字段
// （资金费、持仓量与多空比等强 IP 限频字段，须固定走本地单进程执行端）。
func planHasSCFUnsupportedExtraField(plan *marketfetch.Plan, datasetID, frequency string) bool {
	if plan == nil {
		return false
	}
	wantKey := DatasetKey(datasetID, frequency)
	for _, dataset := range plan.Datasets {
		if marketfetch.PlanDatasetKeyOf(dataset) == wantKey {
			return len(domain.SCFUnsupportedExtraFields(dataset.OutputFields)) > 0
		}
	}
	return false
}

// SubmitFundingFixes 处理 collector-stream 上报的一批资金费复核更正：
// 对空间内每个启用的、选了 funding_rate 或 funding_count、采集方式为 stream 或 local、行情市场相同的 K 线任务，
// 用执行端同一套市场标的规则反查受影响标的并定位覆盖该小时的 K 线 [bar_start, bar_end)，
// 跳过 bar_end + 迟到容忍 > updated_at 的未提交 K 线；对其余按（数据集，bar_start）合并去重，
// 剔除未结束 funding_fix 作业里仍在排队（queued）的（数据集，标的，分块起点）后建强制补采作业（不设避让）；
// 执行中或已完成的分块可能读的是旧值，不挡新的更正。
// 模块暂停或空间手工暂停时不建作业。返回本次新建的作业 ID 列表。
func (b *Backfiller) SubmitFundingFixes(ctx context.Context, spaceID string, fixes []marketfetch.FundingFix) ([]string, error) {
	if b == nil || b.Checker == nil || b.Store == nil || b.Routes == nil {
		return nil, fmt.Errorf("backfiller is not initialized")
	}
	spaceID = strings.TrimSpace(spaceID)
	if spaceID == "" || len(fixes) == 0 {
		return nil, nil
	}
	if b.Paused != nil {
		paused, err := b.Paused(ctx, spaceID)
		if err != nil {
			return nil, err
		}
		if paused {
			return nil, nil
		}
	}
	byMarket := make(map[string][]marketfetch.FundingFix)
	for _, fix := range fixes {
		market := strings.ToLower(strings.TrimSpace(fix.Market))
		symbol := strings.ToUpper(strings.TrimSpace(fix.ProviderSymbol))
		if market == "" || symbol == "" || fix.Hour.IsZero() || fix.UpdatedAt.IsZero() {
			continue
		}
		byMarket[market] = append(byMarket[market], marketfetch.FundingFix{
			Market:         market,
			ProviderSymbol: symbol,
			Hour:           fix.Hour.UTC(),
			UpdatedAt:      fix.UpdatedAt.UTC(),
			OldValue:       fix.OldValue,
			NewValue:       fix.NewValue,
			OldCount:       fix.OldCount,
			NewCount:       fix.NewCount,
		})
	}
	if len(byMarket) == 0 {
		return nil, nil
	}

	b.fundingFixMu.Lock()
	defer b.fundingFixMu.Unlock()

	timeline, err := b.loadTimeline(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	if len(timeline) == 0 {
		return nil, nil
	}
	candidates, candidateErr := b.fundingFixCandidates(ctx, spaceID, timeline, byMarket)
	if len(candidates) == 0 {
		return nil, candidateErr
	}

	groups := make(map[fundingFixGroupKey]*fundingFixGroup)
	for _, candidate := range candidates {
		freq, parseErr := marketdata.ParseFrequency(candidate.frequency)
		if parseErr != nil {
			continue
		}
		segments := timeline[DatasetKey(candidate.datasetID, candidate.frequency)]
		if len(segments) == 0 {
			continue
		}
		segSymbols := make(map[int]map[string][]string)
		for _, fix := range byMarket[candidate.marketKey] {
			if !(candidate.hasRate && fix.RateChanged()) && !(candidate.hasCount && fix.CountChanged()) {
				continue
			}
			barStart := alignDown(spaceID, freq, fix.Hour)
			barEnd := freq.BarEnd(barStart)
			if !barStart.Before(barEnd) {
				continue
			}
			segIdx := segmentIndexAt(segments, barStart.Unix())
			if segIdx < 0 {
				continue
			}
			segment := segments[segIdx]
			lateness := time.Duration(segment.LatenessS) * time.Second
			if barEnd.Add(lateness).After(fix.UpdatedAt) {
				continue
			}
			symbols, ok := segSymbols[segIdx]
			if !ok {
				symbols = make(map[string][]string, len(segment.Subjects))
				for _, subject := range segment.Subjects {
					providerSym, symErr := marketfetch.ProviderSymbol(candidate.market, subject)
					if symErr != nil {
						continue
					}
					providerSym = strings.ToUpper(strings.TrimSpace(providerSym))
					if providerSym != "" {
						symbols[providerSym] = append(symbols[providerSym], subject)
					}
				}
				segSymbols[segIdx] = symbols
			}
			matched := symbols[fix.ProviderSymbol]
			if len(matched) == 0 {
				continue
			}
			key := fundingFixGroupKey{datasetID: candidate.datasetID, barStart: barStart.UnixMilli()}
			group := groups[key]
			if group == nil {
				group = &fundingFixGroup{
					datasetID: candidate.datasetID,
					frequency: candidate.frequency,
					barStart:  barStart,
					barEnd:    barEnd,
					subjects:  make(map[string]struct{}, len(matched)),
				}
				groups[key] = group
			}
			for _, subject := range matched {
				group.subjects[subject] = struct{}{}
			}
		}
	}
	if len(groups) == 0 {
		return nil, candidateErr
	}

	activeTargets, err := b.Store.ActiveChunkTargets(ctx, spaceID, store.BackfillSourceFundingFix)
	if err != nil {
		return nil, errors.Join(candidateErr, err)
	}
	inFlight := make(map[chunkTargetKey]bool, len(activeTargets))
	for _, target := range activeTargets {
		inFlight[chunkTargetKey{
			datasetID: target.DatasetID,
			subjectID: strings.ToUpper(target.SubjectID),
			fromMS:    target.From.UTC().UnixMilli(),
		}] = true
	}

	ordered := make([]*fundingFixGroup, 0, len(groups))
	for _, group := range groups {
		ordered = append(ordered, group)
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].datasetID != ordered[j].datasetID {
			return ordered[i].datasetID < ordered[j].datasetID
		}
		return ordered[i].barStart.Before(ordered[j].barStart)
	})

	var created []string
	var errs []error
	if candidateErr != nil {
		errs = append(errs, candidateErr)
	}
	for _, group := range ordered {
		subjects := make([]string, 0, len(group.subjects))
		fromMS := group.barStart.UTC().UnixMilli()
		for subject := range group.subjects {
			if inFlight[chunkTargetKey{datasetID: group.datasetID, subjectID: strings.ToUpper(subject), fromMS: fromMS}] {
				continue
			}
			subjects = append(subjects, subject)
		}
		if len(subjects) == 0 {
			continue
		}
		sort.Strings(subjects)
		subjectID := ""
		if len(subjects) == 1 {
			subjectID = subjects[0]
		}
		jobID, chunks, submitErr := b.Submit(ctx, JobRequest{
			SpaceID:   spaceID,
			DatasetID: group.datasetID,
			SubjectID: subjectID,
			Subjects:  subjects,
			From:      group.barStart,
			To:        group.barEnd,
			Force:     true,
		}, store.BackfillSourceFundingFix)
		if submitErr != nil {
			errs = append(errs, fmt.Errorf("submit funding_fix %s %s: %w", group.datasetID, group.barStart.Format(time.RFC3339), submitErr))
			continue
		}
		if jobID == "" {
			continue
		}
		created = append(created, jobID)
		for _, subject := range subjects {
			inFlight[chunkTargetKey{datasetID: group.datasetID, subjectID: strings.ToUpper(subject), fromMS: fromMS}] = true
		}
		log.InfoContextf(ctx, "collector funding fix job created space=%s dataset=%s|%s from=%s to=%s subjects=%d job=%s chunks=%d",
			spaceID, group.datasetID, group.frequency, group.barStart.Format(time.RFC3339), group.barEnd.Format(time.RFC3339), len(subjects), jobID, chunks)
	}
	return created, errors.Join(errs...)
}

// fundingFixCandidates 返回该空间符合资金费更正条件的 K 线数据集候选：
// 启用、选了 funding_rate 或 funding_count、采集方式为 stream 或 local、且行情市场在本次上报的更正集合里。
func (b *Backfiller) fundingFixCandidates(ctx context.Context, spaceID string, timeline Timeline, byMarket map[string][]marketfetch.FundingFix) ([]fundingFixCandidate, error) {
	var candidates []fundingFixCandidate
	var errs []error
	if b.Tasks != nil {
		tasks, err := b.Tasks.ListKline(ctx, spaceID, "")
		if err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		for _, task := range tasks {
			if !task.Enabled {
				continue
			}
			if task.Ingest != domain.IngestStreaming && task.Ingest != domain.IngestLocal {
				continue
			}
			params, parseErr := domain.ParseCollectParams(task.CollectParams, task.DataType)
			if parseErr != nil {
				errs = append(errs, fmt.Errorf("parse task %s: %w", task.TaskID, parseErr))
				continue
			}
			hasRate := domain.HasOutputField(params.OutputFields, domain.FieldFundingRate)
			hasCount := domain.HasOutputField(params.OutputFields, domain.FieldFundingCount)
			if !hasRate && !hasCount {
				continue
			}
			datasetID := taskresult.PersistedResultIDs(task.TaskID, task.ResultDatasetID).DatasetID
			key := DatasetKey(datasetID, params.Frequency)
			if seen[key] || len(timeline[key]) == 0 {
				continue
			}
			plan, found, routeErr := b.Routes.BackfillRoute(ctx, spaceID, datasetID, params.Frequency)
			if routeErr != nil {
				errs = append(errs, routeErr)
				continue
			}
			if !found || plan == nil {
				continue
			}
			marketKey := strings.ToLower(strings.TrimSpace(plan.Market.Key()))
			if len(byMarket[marketKey]) == 0 {
				continue
			}
			seen[key] = true
			candidates = append(candidates, fundingFixCandidate{
				datasetID: datasetID,
				frequency: params.Frequency,
				market:    plan.Market,
				marketKey: marketKey,
				hasRate:   hasRate,
				hasCount:  hasCount,
			})
		}
		return candidates, errors.Join(errs...)
	}

	keys := make([]string, 0, len(timeline))
	for key := range timeline {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if !timeline.Active(key) {
			continue
		}
		datasetID, frequency, _ := strings.Cut(key, "|")
		plan, found, routeErr := b.Routes.BackfillRoute(ctx, spaceID, datasetID, frequency)
		if routeErr != nil {
			errs = append(errs, routeErr)
			continue
		}
		if !found || plan == nil {
			continue
		}
		if plan.Executor != marketfetch.PlanExecutorStreaming && plan.Executor != marketfetch.PlanExecutorLocal {
			continue
		}
		hasRate, hasCount := planFundingFields(plan, datasetID, frequency)
		if !hasRate && !hasCount {
			continue
		}
		marketKey := strings.ToLower(strings.TrimSpace(plan.Market.Key()))
		if len(byMarket[marketKey]) == 0 {
			continue
		}
		candidates = append(candidates, fundingFixCandidate{
			datasetID: datasetID,
			frequency: frequency,
			market:    plan.Market,
			marketKey: marketKey,
			hasRate:   hasRate,
			hasCount:  hasCount,
		})
	}
	return candidates, errors.Join(errs...)
}

// segmentIndexAt 返回时间线上覆盖时刻 at（Unix 秒）的段下标；早于最早段起点的归入首段（与 extendEarliestSegments 一致）。
func segmentIndexAt(segments []Segment, at int64) int {
	if len(segments) == 0 {
		return -1
	}
	if at < segments[0].From {
		return 0
	}
	for i, seg := range segments {
		if at >= seg.From && (seg.To == 0 || at < seg.To) {
			return i
		}
	}
	return -1
}
