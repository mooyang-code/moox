package performance

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/packages/perfmetrics"
	"trpc.group/trpc-go/trpc-go/log"
)

var (
	ErrServiceConfig        = errors.New("组合绩效服务未配置")
	ErrBTCPricesUnavailable = errors.New("BTC 历史行情不可用")
)

// BTCPriceSource 为加密货币空间提供指定时间范围的 BTC/USDT 公开 K 线收盘价（在 1A-6 接入交易所公开 K 线客户端）。
type BTCPriceSource interface {
	BTCPrices(ctx context.Context, startMS, endMS int64) ([]BTCPricePoint, error)
}

const DefaultDrawdownWarningThreshold = 0.15

// sparklineDays 是列表走势小图取的交易日个数。
const sparklineDays = 30

// Service 提供组合与标签的净值绩效查询和列表摘要批量计算（全部走只读连接池）。
type Service struct {
	Store                    *store.Store
	BTCPrices                BTCPriceSource
	DrawdownWarningThreshold float64
}

func (s *Service) drawdownThreshold() float64 {
	if s != nil && !math.IsNaN(s.DrawdownWarningThreshold) && !math.IsInf(s.DrawdownWarningThreshold, 0) &&
		s.DrawdownWarningThreshold > 0 && s.DrawdownWarningThreshold <= 1 {
		return s.DrawdownWarningThreshold
	}
	return DefaultDrawdownWarningThreshold
}

// Query 是 GetPortfolioPerformance 的查询入参。
type Query struct {
	SpaceID          string
	LogicalAccountID string
	TagID            string
	// Environment 非空时汇总这个环境里结算币为 SettlementAsset 的全部组合（环境里只有一种结算币时 SettlementAsset 可以为空）。
	Environment     string
	SettlementAsset string
	StartTime       int64
	EndTime         int64
	BTCDenominated  bool
}

// Result 是单个组合或标签的完整绩效查询结果。
type Result struct {
	SettlementAsset          string
	Environment              string
	BTCDenominated           bool
	CurrentEquity            *shared.Decimal
	CurrentNAV               *shared.Decimal
	WindowReturn             *shared.Decimal
	WindowNetPnL             *shared.Decimal
	Curve                    []NAVPoint
	PeriodReturns            []PeriodReturn
	Metrics                  Metrics
	Underwater               []perfmetrics.DrawdownPoint
	Cashflows                []store.CashflowRecord
	PendingCashflowCount     int32
	DrawdownWarningThreshold float64
	DrawdownExceedsThreshold bool
}

// ListSummary 是组合列表与详情上轻量展示的净值与多周期收益率摘要。
type ListSummary struct {
	CurrentNAV           *shared.Decimal
	Return1D             *shared.Decimal
	Return7D             *shared.Decimal
	Return30D            *shared.Decimal
	ReturnAll            *shared.Decimal
	TagIDs               []string
	PendingCashflowCount int32
	// NavSparkline 是最近 30 个交易日的收盘单位净值（升序），列表画走势小图用。
	NavSparkline []float64
	// CurrentDrawdown 是距成立以来历史高点的当前回撤（非负），与 GetPerformance 的指标同一口径。
	CurrentDrawdown *float64
}

// GetPerformance 查询单个组合账户或标签的净值曲线、多周期收益、日频绩效指标、水下回撤与窗口现金流。
func (s *Service) GetPerformance(ctx context.Context, q Query) (Result, error) {
	if s == nil || s.Store == nil {
		return Result{}, ErrServiceConfig
	}
	spaceID := strings.TrimSpace(q.SpaceID)
	logicalID := strings.TrimSpace(q.LogicalAccountID)
	tagID := strings.TrimSpace(q.TagID)
	envScope := strings.ToUpper(strings.TrimSpace(q.Environment))
	if spaceID == "" {
		return Result{}, fmt.Errorf("%w: space_id 不能为空", store.ErrInvalidRecord)
	}
	scopes := 0
	for _, v := range []string{logicalID, tagID, envScope} {
		if v != "" {
			scopes++
		}
	}
	if scopes != 1 {
		return Result{}, fmt.Errorf("%w: logical_account_id、tag_id 与 environment 必须三选一", store.ErrInvalidRecord)
	}
	if q.StartTime < 0 || q.EndTime < 0 {
		return Result{}, fmt.Errorf("%w: 时间范围不能为负", store.ErrInvalidRecord)
	}
	if q.StartTime > 0 && q.EndTime > 0 && q.StartTime > q.EndTime {
		return Result{}, fmt.Errorf("%w: 起始时间不能晚于结束时间", store.ErrInvalidRecord)
	}
	if q.BTCDenominated && !strings.EqualFold(spaceID, "crypto") {
		return Result{}, fmt.Errorf("%w: 仅加密货币空间支持 BTC 本位净值", store.ErrInvalidRecord)
	}

	ro := s.Store.ReadOnly()
	var (
		memberIDs       []string
		settlementAsset string
		environment     string
	)

	switch {
	case envScope != "":
		ids, asset, err := environmentMembers(ctx, ro, spaceID, envScope, q.SettlementAsset)
		if err != nil {
			return Result{}, err
		}
		memberIDs, settlementAsset, environment = ids, asset, envScope
	case logicalID != "":
		logical, err := ro.GetLogicalAccount(ctx, spaceID, logicalID)
		if err != nil {
			return Result{}, err
		}
		settlementAsset = logical.SettlementAsset
		environment = logical.Environment
		memberIDs = []string{logicalID}
	default:
		if _, err := ro.GetPortfolioTag(ctx, spaceID, tagID); err != nil {
			return Result{}, err
		}
		ids, err := ro.ListPortfolioTagMembers(ctx, spaceID, tagID)
		if err != nil {
			return Result{}, err
		}
		memberIDs = ids
		if len(memberIDs) > 0 {
			first, err := ro.GetLogicalAccount(ctx, spaceID, memberIDs[0])
			if err != nil {
				return Result{}, err
			}
			settlementAsset = first.SettlementAsset
			environment = first.Environment
		}
	}

	return s.EvaluateAccounts(ctx, spaceID, memberIDs, environment, settlementAsset, q.StartTime, q.EndTime, q.BTCDenominated)
}

// environmentMembers 列出某个环境里结算币为 settlementAsset 的全部组合；settlementAsset 为空且环境里只有一种结算币时取那一种。
func environmentMembers(ctx context.Context, ro *store.Store, spaceID, environment, settlementAsset string) ([]string, string, error) {
	all, err := ro.ListLogicalAccounts(ctx, spaceID)
	if err != nil {
		return nil, "", err
	}
	byAsset := make(map[string][]string)
	for _, la := range all {
		if !strings.EqualFold(la.Environment, environment) {
			continue
		}
		asset := strings.ToUpper(strings.TrimSpace(la.SettlementAsset))
		byAsset[asset] = append(byAsset[asset], la.LogicalAccountID)
	}
	asset := strings.ToUpper(strings.TrimSpace(settlementAsset))
	if asset == "" {
		switch len(byAsset) {
		case 0:
			return nil, "", nil
		case 1:
			for only := range byAsset {
				asset = only
			}
		default:
			return nil, "", fmt.Errorf("%w: 这个环境里有多种结算币，请指定 settlement_asset", store.ErrInvalidRecord)
		}
	}
	ids := byAsset[asset]
	slices.Sort(ids)
	return ids, asset, nil
}

// EvaluateAccounts 对同环境、同结算币的一组组合账户计算聚合净值曲线、多周期收益、日频指标与当前回撤，
// 供 GetPerformance（单组合/标签）与资产日报（单组合/标签/空间环境分组）共用同一口径。
func (s *Service) EvaluateAccounts(
	ctx context.Context,
	spaceID string,
	memberIDs []string,
	environment string,
	settlementAsset string,
	startTime int64,
	endTime int64,
	btcDenominated bool,
) (Result, error) {
	if s == nil || s.Store == nil {
		return Result{}, ErrServiceConfig
	}
	spaceID = strings.TrimSpace(spaceID)
	if spaceID == "" {
		return Result{}, fmt.Errorf("%w: space_id 不能为空", store.ErrInvalidRecord)
	}
	if startTime < 0 || endTime < 0 {
		return Result{}, fmt.Errorf("%w: 时间范围不能为负", store.ErrInvalidRecord)
	}
	if startTime > 0 && endTime > 0 && startTime > endTime {
		return Result{}, fmt.Errorf("%w: 起始时间不能晚于结束时间", store.ErrInvalidRecord)
	}
	if btcDenominated && !strings.EqualFold(spaceID, "crypto") {
		return Result{}, fmt.Errorf("%w: 仅加密货币空间支持 BTC 本位净值", store.ErrInvalidRecord)
	}

	ro := s.Store.ReadOnly()
	var mergedPoints []EquitySample
	// memberLastBucket 只在多个组合合并时使用：每个成员最后一个权益点的分钟桶。
	var memberLastBucket map[string]int64
	switch len(memberIDs) {
	case 0:
	case 1:
		rawPts, err := ro.ListLogicalAccountEquityPoints(ctx, spaceID, memberIDs[0], 0, 0)
		if err != nil {
			return Result{}, err
		}
		mergedPoints = toEquitySamples(rawPts)
	default:
		batchPts, err := ro.ListLogicalAccountEquityPointsBatch(ctx, spaceID, memberIDs, 0, 0)
		if err != nil {
			return Result{}, err
		}
		converted := make(map[string][]EquitySample, len(batchPts))
		memberLastBucket = make(map[string]int64, len(batchPts))
		for id, pts := range batchPts {
			converted[id] = toEquitySamples(pts)
			for _, pt := range converted[id] {
				if pt.BucketTime > memberLastBucket[id] {
					memberLastBucket[id] = pt.BucketTime
				}
			}
		}
		mergedPoints = MergeMemberSeries(converted)
	}

	pendingMap, err := ro.CountPendingCashflowsByLogicalAccounts(ctx, spaceID, memberIDs)
	if err != nil {
		return Result{}, err
	}
	var pendingTotal int32
	for _, cnt := range pendingMap {
		pendingTotal += int32(cnt)
	}

	confirmedCFs, err := ro.ListConfirmedCashflows(ctx, spaceID, memberIDs)
	if err != nil {
		return Result{}, err
	}
	if memberLastBucket != nil {
		// 合并后的时间轴由仍在更新的成员推进。某个成员停止更新（未就绪）后才发生的现金流还没有反映在它的权益里，
		// 先不计入，等它有了新的权益点再算；否则标签净值会出现假跳变。没有任何权益点的成员同理。
		kept := confirmedCFs[:0:0]
		for _, cf := range confirmedCFs {
			last, ok := memberLastBucket[cf.LogicalAccountID]
			if ok && cf.OccurredAt < last+minuteBucketMS {
				kept = append(kept, cf)
			}
		}
		confirmedCFs = kept
	}
	cfSamples := toCashflowSamples(confirmedCFs)

	ddThreshold := s.drawdownThreshold()
	fullSeries := ComputeNAVSeries(mergedPoints, cfSamples)
	if len(fullSeries) == 0 {
		emptyDaily, periodsPerYear := DailyClosePoints(nil, spaceID)
		emptyMetrics, emptyUW := ComputeMetrics(emptyDaily, periodsPerYear)
		return Result{
			SettlementAsset:          settlementAsset,
			Environment:              environment,
			BTCDenominated:           btcDenominated,
			PeriodReturns:            ComputePeriodReturns(nil),
			Metrics:                  emptyMetrics,
			Underwater:               emptyUW,
			PendingCashflowCount:     pendingTotal,
			DrawdownWarningThreshold: ddThreshold,
		}, nil
	}

	if btcDenominated {
		if s.BTCPrices == nil {
			return Result{}, fmt.Errorf("%w: BTC 历史行情源未配置", ErrBTCPricesUnavailable)
		}
		// 只换算建仓点之后的部分，BTC 价格以建仓时刻为基准；建仓之前（权益为 0）的点净值保持 1。
		if start := inceptionIndex(fullSeries); start >= 0 {
			// 向前多取 24 小时，确保建仓点能对齐到不晚于它的最近一个价格。
			priceStart := fullSeries[start].BucketTime - int64(24*time.Hour/time.Millisecond)
			if priceStart < 0 {
				priceStart = 0
			}
			prices, priceErr := s.BTCPrices.BTCPrices(ctx, priceStart, fullSeries[len(fullSeries)-1].BucketTime)
			if priceErr != nil {
				log.Warnf("拉取 BTC 历史 K 线失败：%v", priceErr)
				return Result{}, fmt.Errorf("%w: 获取 BTC 历史 K 线失败", ErrBTCPricesUnavailable)
			}
			converted, convErr := ApplyBTCDenomination(fullSeries[start:], prices)
			if convErr != nil {
				return Result{}, convErr
			}
			fullSeries = append(append([]NAVPoint(nil), fullSeries[:start]...), converted...)
		}
	}

	periodReturns := ComputePeriodReturns(fullSeries)
	if btcDenominated {
		// BTC 本位仅衡量相对 BTC 的净值收益率，结算币金额口径的净盈亏不再返回以免混淆。
		for i := range periodReturns {
			periodReturns[i].NetPnL = nil
		}
	}
	last := fullSeries[len(fullSeries)-1]
	curEquity := last.Equity
	curNAV := last.NAV

	// 截取展示时间窗（基于全历史递推后的精确净值，不破坏起止净值连续性）。
	windowStartIdx, windowEndIdx := sliceWindowIndices(fullSeries, startTime, endTime)
	var (
		windowSeries []NAVPoint
		windowRet    *shared.Decimal
		windowPnL    *shared.Decimal
		windowCFs    []store.CashflowRecord
	)
	if windowStartIdx <= windowEndIdx && windowStartIdx >= 0 && windowEndIdx < len(fullSeries) {
		windowSeries = fullSeries[windowStartIdx : windowEndIdx+1]
		var (
			ret shared.Decimal
			pnl shared.Decimal
			ok  bool
		)
		if windowStartIdx == 0 {
			ret, pnl, ok = FullHistoryStats(fullSeries, windowEndIdx)
		} else {
			ret, pnl, ok = WindowStats(fullSeries, windowStartIdx, windowEndIdx)
		}
		if ok {
			r := ret
			windowRet = &r
			if !btcDenominated {
				p := pnl
				windowPnL = &p
			}
		}
		// 严格按 2.3 节归属区间筛出归属到 windowSeries 的已确认现金流，既不漏首桶也不纳入尾后未生效的现金流。
		cfUpperExcl := windowSeries[len(windowSeries)-1].BucketTime + minuteBucketMS
		hasLower := windowStartIdx > 0
		var cfLowerIncl int64
		if hasLower {
			cfLowerIncl = fullSeries[windowStartIdx-1].BucketTime + minuteBucketMS
		}
		for _, cf := range confirmedCFs {
			if cf.OccurredAt >= cfUpperExcl {
				continue
			}
			if hasLower && cf.OccurredAt < cfLowerIncl {
				continue
			}
			windowCFs = append(windowCFs, cf)
		}
	}

	// 指标与“是否超阈值”固定按全历史计算，时间范围只决定曲线、窗口收益和水下回撤图展示哪一段：
	// 按窗口算的话“当前回撤”只相对窗口内的高点，会比距历史高点的回撤小，也和日报对不上。
	metrics, fullUnderwater := InceptionMetrics(fullSeries, spaceID)
	underwater := make([]perfmetrics.DrawdownPoint, 0, len(fullUnderwater))
	for _, p := range fullUnderwater {
		at := p.Time.UnixMilli()
		if (startTime > 0 && at < startTime) || (endTime > 0 && at > endTime) {
			continue
		}
		underwater = append(underwater, p)
	}

	var curve []NAVPoint
	if len(windowSeries) > 0 {
		bucketMS := ChartBucketMS(windowSeries[0].BucketTime, windowSeries[len(windowSeries)-1].BucketTime)
		curve = DownsampleCurve(windowSeries, bucketMS)
	}

	// 比较时按 6 位小数向偶数舍入规整回撤与阈值，与 RPC strconv.FormatFloat 的展示精度严格一致。
	ddExceeded := math.RoundToEven(math.Abs(metrics.CurrentDrawdown)*1e6) > math.RoundToEven(ddThreshold*1e6)

	return Result{
		SettlementAsset:          settlementAsset,
		Environment:              environment,
		BTCDenominated:           btcDenominated,
		CurrentEquity:            &curEquity,
		CurrentNAV:               &curNAV,
		WindowReturn:             windowRet,
		WindowNetPnL:             windowPnL,
		Curve:                    curve,
		PeriodReturns:            periodReturns,
		Metrics:                  metrics,
		Underwater:               underwater,
		Cashflows:                windowCFs,
		PendingCashflowCount:     pendingTotal,
		DrawdownWarningThreshold: ddThreshold,
		DrawdownExceedsThreshold: ddExceeded,
	}, nil
}

// BatchLogicalLabels 只取各组合所属标签与待核对现金流条数（两条索引查询），不读权益点、不算净值。
// 组合详情每 5 秒轮询一次，用这个；净值与多周期收益只在列表和绩效接口里算。
func (s *Service) BatchLogicalLabels(ctx context.Context, spaceID string, logicalIDs []string) (map[string]ListSummary, error) {
	result := make(map[string]ListSummary, len(logicalIDs))
	if s == nil || s.Store == nil || len(logicalIDs) == 0 {
		return result, nil
	}
	ro := s.Store.ReadOnly()
	tagsByID, err := ro.ListTagIDsByLogicalAccounts(ctx, spaceID, logicalIDs)
	if err != nil {
		return nil, err
	}
	pendingByID, err := ro.CountPendingCashflowsByLogicalAccounts(ctx, spaceID, logicalIDs)
	if err != nil {
		return nil, err
	}
	for _, id := range logicalIDs {
		result[id] = ListSummary{TagIDs: tagsByID[id], PendingCashflowCount: int32(pendingByID[id])}
	}
	return result, nil
}

// BatchLogicalSummaries 批量计算组合列表所需的摘要（当前净值、1d/7d/30d/all 收益率、所属标签与待核对现金流条数），
// 不计算回撤与比率类指标，全程走只读连接。每个组合都要读全部权益点并递推一遍，只给列表用。
func (s *Service) BatchLogicalSummaries(ctx context.Context, spaceID string, logicalIDs []string) (map[string]ListSummary, error) {
	result, err := s.BatchLogicalLabels(ctx, spaceID, logicalIDs)
	if err != nil {
		return nil, err
	}
	if s == nil || s.Store == nil || len(logicalIDs) == 0 {
		return result, nil
	}
	ro := s.Store.ReadOnly()
	ptsByID, err := ro.ListLogicalAccountEquityPointsBatch(ctx, spaceID, logicalIDs, 0, 0)
	if err != nil {
		return nil, err
	}
	cfs, err := ro.ListConfirmedCashflows(ctx, spaceID, logicalIDs)
	if err != nil {
		return nil, err
	}
	cfsByID := make(map[string][]CashflowSample, len(logicalIDs))
	for _, cf := range cfs {
		val, parseErr := shared.ParseDecimal(cf.Value)
		if parseErr != nil {
			continue
		}
		cfsByID[cf.LogicalAccountID] = append(cfsByID[cf.LogicalAccountID], CashflowSample{
			OccurredAt: cf.OccurredAt,
			Value:      val,
		})
	}

	for _, id := range logicalIDs {
		item := result[id]
		series := ComputeNAVSeries(toEquitySamples(ptsByID[id]), cfsByID[id])
		if len(series) > 0 {
			nav := series[len(series)-1].NAV
			item.CurrentNAV = &nav
			if start := inceptionIndex(series); start >= 0 {
				metrics, _ := InceptionMetrics(series, spaceID)
				drawdown := metrics.CurrentDrawdown
				item.CurrentDrawdown = &drawdown
				daily, _ := DailyClosePoints(series[start:], spaceID)
				if len(daily) > sparklineDays {
					daily = daily[len(daily)-sparklineDays:]
				}
				item.NavSparkline = make([]float64, 0, len(daily))
				for _, p := range daily {
					item.NavSparkline = append(item.NavSparkline, p.Value)
				}
			}
			for _, pr := range ComputePeriodReturns(series) {
				switch pr.Period {
				case "1d":
					item.Return1D = pr.ReturnRate
				case "7d":
					item.Return7D = pr.ReturnRate
				case "30d":
					item.Return30D = pr.ReturnRate
				case "all":
					item.ReturnAll = pr.ReturnRate
				}
			}
		}
		result[id] = item
	}
	return result, nil
}

func sliceWindowIndices(series []NAVPoint, startTime, endTime int64) (int, int) {
	if len(series) == 0 {
		return 1, 0
	}
	startIdx := 0
	if startTime > 0 {
		// 找到第一个 BucketTime >= startTime 的点。
		idx, _ := slices.BinarySearchFunc(series, startTime, func(p NAVPoint, target int64) int {
			return cmp.Compare(p.BucketTime, target)
		})
		startIdx = idx
	}
	endIdx := len(series) - 1
	if endTime > 0 {
		endIdx = lastIndexAtOrBefore(series, endTime)
	}
	return startIdx, endIdx
}

func toEquitySamples(records []store.EquityPointRecord) []EquitySample {
	out := make([]EquitySample, 0, len(records))
	for _, r := range records {
		eq, err := shared.ParseDecimal(r.Equity)
		if err != nil {
			continue
		}
		out = append(out, EquitySample{BucketTime: r.BucketTime, Equity: eq})
	}
	return out
}

func toCashflowSamples(records []store.CashflowRecord) []CashflowSample {
	out := make([]CashflowSample, 0, len(records))
	for _, r := range records {
		v, err := shared.ParseDecimal(r.Value)
		if err != nil {
			continue
		}
		out = append(out, CashflowSample{OccurredAt: r.OccurredAt, Value: v})
	}
	return out
}
