package okx

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
)

var (
	_ marketdata.FieldSource  = (*MarketDataAdapter)(nil)
	_ marketdata.FieldDeriver = (*MarketDataAdapter)(nil)
)

const (
	// maxPricePageBars 是 OKX 标记价格与指数价格 K 线接口（mark-price-candles / history-mark-price-candles /
	// index-candles / history-index-candles）的单页上限，均为 100 根。
	maxPricePageBars = 100
	// defaultPriceRealtimeRetryDelay 是实时批次遇刚收盘未定稿（confirm=0 或暂未出现）时的基础退避间隔。
	defaultPriceRealtimeRetryDelay = 300 * time.Millisecond
	// maxPriceRealtimeRetries 是实时批次针对未定稿/未出现目标根的最多重查次数（总尝试 = 1 + 2 = 3 次）。
	maxPriceRealtimeRetries = 2
	// transientRetryDelay 是单页遇网络/5xx/服务忙时的单次重试间隔。
	transientRetryDelay = 150 * time.Millisecond
)

// FieldSpecs 按实例返回附加字段：OKX USDT 线性永续提供永续溢价指数、标记基差与持仓量/多空比，现货没有。
func (a *MarketDataAdapter) FieldSpecs() []marketdata.FieldSpec {
	if !a.swap() {
		return nil
	}
	specs := marketfetch.BasisFieldSpecs()
	return append(specs, marketfetch.OIFieldSpecs()...)
}

// DerivedFrom 实现 marketdata.FieldDeriver：
//   - mark_basis 由标记价格收盘价（__mark_close）与 K 线收盘价派生；
//   - premium_index 由现货指数收盘价（__index_close）与 K 线收盘价派生（OKX 无独立溢价指数 K 线端点）。
func (a *MarketDataAdapter) DerivedFrom(field string) []string {
	if !a.swap() {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(field)) {
	case domain.FieldMarkBasis:
		return []string{marketfetch.DerivedInputMarkClose}
	case domain.FieldPremiumIndex:
		return []string{marketfetch.DerivedInputIndexClose}
	default:
		return nil
	}
}

// DeriveField 实现 marketdata.FieldDeriver：
//   - mark_basis = (bar.Close - mark_close) / mark_close；
//   - premium_index = (bar.Close - index_close) / index_close（无量纲比率，符号与量级和币安溢价指数一致）。
func (a *MarketDataAdapter) DeriveField(field string, bar marketdata.NormalizedKline, values map[string]marketdata.FieldValue) (marketdata.FieldValue, bool) {
	if !a.swap() {
		return marketdata.FieldValue{}, false
	}
	var inputKey string
	switch strings.ToLower(strings.TrimSpace(field)) {
	case domain.FieldMarkBasis:
		inputKey = marketfetch.DerivedInputMarkClose
	case domain.FieldPremiumIndex:
		inputKey = marketfetch.DerivedInputIndexClose
	default:
		return marketdata.FieldValue{}, false
	}
	ref, ok := values[inputKey]
	if !ok || ref.Type != marketdata.FieldTypeDouble {
		return marketdata.FieldValue{}, false
	}
	return marketfetch.DeriveBasisRatio(bar.Close, ref.Double)
}

func (a *MarketDataAdapter) retryDelay() time.Duration {
	if a != nil && a.realtimeRetryDelay > 0 {
		return a.realtimeRetryDelay
	}
	return defaultPriceRealtimeRetryDelay
}

// FetchFields 拉取 OKX 永续的标记价格/现货指数（供 DeriveField 派生）以及持仓量/多空比统计。
func (a *MarketDataAdapter) FetchFields(ctx context.Context, req marketdata.FieldRequest) (map[time.Time]map[string]marketdata.FieldValue, error) {
	if !a.swap() {
		return nil, fmt.Errorf("%w: OKX %s 没有永续附加字段", marketdata.ErrInvalidRequest, a.instrument)
	}
	if a.cfgErr != nil {
		return nil, fmt.Errorf("%w: %v", marketdata.ErrInvalidRequest, a.cfgErr)
	}
	if err := validateRoute(req.MarketID, ""); err != nil {
		return nil, err
	}
	wantMark := domain.HasOutputField(req.Fields, marketfetch.DerivedInputMarkClose)
	wantIndex := domain.HasOutputField(req.Fields, marketfetch.DerivedInputIndexClose)
	wantOI := domain.HasOutputField(req.Fields, domain.FieldOpenInterest)
	wantOIVal := domain.HasOutputField(req.Fields, domain.FieldOIValue)
	wantLSAcc := domain.HasOutputField(req.Fields, domain.FieldLSAccountRatio)
	wantTopLSAcc := domain.HasOutputField(req.Fields, domain.FieldTopLSAccountRatio)
	wantTopLSPos := domain.HasOutputField(req.Fields, domain.FieldTopLSPositionRatio)
	wantAnyOI := wantOI || wantOIVal || wantLSAcc || wantTopLSAcc || wantTopLSPos
	if !wantMark && !wantIndex && !wantAnyOI {
		return map[time.Time]map[string]marketdata.FieldValue{}, nil
	}
	symbol := strings.ToUpper(strings.TrimSpace(req.ProviderSymbol))
	if symbol == "" {
		return nil, fmt.Errorf("%w: OKX 永续附加字段缺少标的代码", marketdata.ErrInvalidRequest)
	}
	var indexInst string
	if wantIndex {
		var err error
		if indexInst, err = okxIndexInstID(symbol); err != nil {
			return nil, err
		}
	}
	freq, err := marketdata.ParseFrequency(req.Frequency)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", marketdata.ErrUnsupportedFrequency, err)
	}
	if (wantMark || wantIndex) && !marketfetch.SupportsBasisFrequency(string(freq)) {
		return nil, fmt.Errorf("%w: OKX 永续溢价/基差不支持频率 %s", marketdata.ErrUnsupportedFrequency, req.Frequency)
	}
	if wantAnyOI && !marketfetch.SupportsOIFrequency(string(freq)) {
		return nil, fmt.Errorf("%w: OKX 永续持仓量/多空比不支持频率 %s", marketdata.ErrUnsupportedFrequency, req.Frequency)
	}
	start, end := req.Start.UTC(), req.End.UTC()
	if !end.After(start) {
		return nil, fmt.Errorf("%w: OKX 永续附加字段查询区间为空", marketdata.ErrInvalidRequest)
	}

	retryDelay := a.retryDelay()
	var (
		markSeries     map[time.Time]float64
		indexSeries    map[time.Time]float64
		oiSeries       map[time.Time]rubikOIPoint
		lsAccSeries    map[time.Time]float64
		topLSAccSeries map[time.Time]float64
		topLSPosSeries map[time.Time]float64
		firstErr       error
	)

	type fetchTask func(taskCtx context.Context) error
	tasks := make([]fetchTask, 0, 6)
	if wantMark {
		tasks = append(tasks, func(taskCtx context.Context) error {
			var callErr error
			markSeries, callErr = fetchPriceCandles(taskCtx, a.client, a.domain(), pathMarkPriceCandles, pathHistoryMarkPriceCandles, symbol, freq, start, end, req.Realtime, retryDelay)
			return callErr
		})
	}
	if wantIndex {
		tasks = append(tasks, func(taskCtx context.Context) error {
			var callErr error
			indexSeries, callErr = fetchPriceCandles(taskCtx, a.client, a.domain(), pathIndexCandles, pathHistoryIndexCandles, indexInst, freq, start, end, req.Realtime, retryDelay)
			return callErr
		})
	}
	if wantOI || wantOIVal {
		tasks = append(tasks, func(taskCtx context.Context) error {
			var callErr error
			oiSeries, callErr = fetchRubikOISeries(taskCtx, a.client, a.domain(), symbol, freq, start, end, a.now, req.Realtime, retryDelay)
			return callErr
		})
	}
	if wantLSAcc {
		tasks = append(tasks, func(taskCtx context.Context) error {
			var callErr error
			lsAccSeries, callErr = fetchRubikRatioSeries(taskCtx, a.client, a.domain(), pathRubikLSAccount, symbol, freq, start, end, a.now, req.Realtime, retryDelay)
			return callErr
		})
	}
	if wantTopLSAcc {
		tasks = append(tasks, func(taskCtx context.Context) error {
			var callErr error
			topLSAccSeries, callErr = fetchRubikRatioSeries(taskCtx, a.client, a.domain(), pathRubikTopLSAccount, symbol, freq, start, end, a.now, req.Realtime, retryDelay)
			return callErr
		})
	}
	if wantTopLSPos {
		tasks = append(tasks, func(taskCtx context.Context) error {
			var callErr error
			topLSPosSeries, callErr = fetchRubikRatioSeries(taskCtx, a.client, a.domain(), pathRubikTopLSPosition, symbol, freq, start, end, a.now, req.Realtime, retryDelay)
			return callErr
		})
	}

	if len(tasks) == 1 {
		firstErr = tasks[0](ctx)
	} else {
		// 各个端点持有独立令牌桶，多路并行缩短耗时；调用 cancel() 之前先用 sync.Once 锁住首个根因错误，
		// 避免被其余分支因 subCtx 取消产生的 context.Canceled 遮蔽。
		subCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		var errOnce sync.Once
		var wg sync.WaitGroup
		wg.Add(len(tasks))
		for _, fn := range tasks {
			fn := fn
			go func() {
				defer wg.Done()
				if callErr := fn(subCtx); callErr != nil {
					errOnce.Do(func() {
						firstErr = callErr
						cancel()
					})
				}
			}()
		}
		wg.Wait()
	}
	if firstErr != nil {
		return nil, firstErr
	}

	out := map[time.Time]map[string]marketdata.FieldValue{}
	put := func(barStart time.Time, key string, val float64) {
		if out[barStart] == nil {
			out[barStart] = map[string]marketdata.FieldValue{}
		}
		out[barStart][key] = marketdata.DoubleField(val)
	}
	for barStart, val := range markSeries {
		put(barStart, marketfetch.DerivedInputMarkClose, val)
	}
	for barStart, val := range indexSeries {
		put(barStart, marketfetch.DerivedInputIndexClose, val)
	}
	for barStart, pt := range oiSeries {
		if wantOI {
			put(barStart, domain.FieldOpenInterest, pt.openInterest)
		}
		if wantOIVal {
			put(barStart, domain.FieldOIValue, pt.oiValue)
		}
	}
	for barStart, val := range lsAccSeries {
		put(barStart, domain.FieldLSAccountRatio, val)
	}
	for barStart, val := range topLSAccSeries {
		put(barStart, domain.FieldTopLSAccountRatio, val)
	}
	for barStart, val := range topLSPosSeries {
		put(barStart, domain.FieldTopLSPositionRatio, val)
	}
	return out, nil
}

// okxIndexInstID 把 OKX 永续合约代码（例如 BTC-USDT-SWAP）转为指数代码（BTC-USDT）。
func okxIndexInstID(swapInstID string) (string, error) {
	upper := strings.ToUpper(strings.TrimSpace(swapInstID))
	if !strings.HasSuffix(upper, "-SWAP") {
		return "", fmt.Errorf("%w: OKX 永续代码 %q 缺少 -SWAP 后缀，无法推导指数代码", marketdata.ErrInvalidRequest, swapInstID)
	}
	basePair := strings.TrimSuffix(upper, "-SWAP")
	parts := strings.Split(basePair, "-")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", fmt.Errorf("%w: OKX 永续代码 %q 格式无效，无法推导指数代码", marketdata.ErrInvalidRequest, swapInstID)
	}
	return basePair, nil
}

// priceCandle 是 OKX 标记价格与指数价格 K 线的一行：[ts, o, h, l, c, confirm]（共 6 列）。
type priceCandle []string

func (c priceCandle) openTime() (int64, error) {
	if len(c) < 6 {
		return 0, fmt.Errorf("%w: OKX 价格 K 线行只有 %d 列（期望 6 列）", marketdata.ErrProtocol, len(c))
	}
	openMS, err := strconv.ParseInt(strings.TrimSpace(c[0]), 10, 64)
	if err != nil || openMS <= 0 {
		return 0, fmt.Errorf("%w: OKX 价格 K 线开盘时间无效：%q", marketdata.ErrProtocol, c[0])
	}
	return openMS, nil
}

func (c priceCandle) confirmed() bool {
	return len(c) >= 6 && strings.TrimSpace(c[5]) == "1"
}

func (c priceCandle) closePrice() (float64, error) {
	if len(c) < 6 {
		return 0, fmt.Errorf("%w: OKX 价格 K 线行只有 %d 列（期望 6 列）", marketdata.ErrProtocol, len(c))
	}
	val, err := strconv.ParseFloat(strings.TrimSpace(c[4]), 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || !(val > 0) {
		return 0, fmt.Errorf("%w: OKX 价格 K 线收盘价无效：%q", marketdata.ErrProtocol, c[4])
	}
	return val, nil
}

// fetchPriceCandles 拉取 [start, end) 内已定稿（confirm=1）的标记/指数价格 K 线收盘值：
//   - 实时批次（realtime=true）若目标根尚为 confirm=0 或暂未返回，在剩余预算内短暂重试；仍未定稿则返回 ErrNoClosedBar，
//     绝不把刚收盘未定稿的根当成“没有值”永久写成空列；
//   - 历史回补（realtime=false）遇区间内显式返回 confirm=0 同样返回 ErrNoClosedBar；历史上市前或确认缺失的根允许留空。
func fetchPriceCandles(ctx context.Context, client JSONGetter, domain, recentPath, historyPath, instID string, freq marketdata.Frequency, start, end time.Time, realtime bool, retryDelay time.Duration) (map[time.Time]float64, error) {
	maxAttempts := 1
	if realtime {
		maxAttempts = 1 + maxPriceRealtimeRetries
	}
	for attempt := 0; attempt < maxAttempts; attempt++ {
		out, err := fetchPriceCandlesOnce(ctx, client, domain, recentPath, historyPath, instID, freq, start, end, realtime, retryDelay)
		if err == nil {
			return out, nil
		}
		if !realtime || !errors.Is(err, marketdata.ErrNoClosedBar) || attempt+1 >= maxAttempts {
			return nil, err
		}
		wait := retryDelay * time.Duration(attempt+1)
		if !sleepWithinBudget(ctx, wait) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("%w: OKX %s %s 目标根尚未定稿", marketdata.ErrNoClosedBar, recentPath, instID)
}

// fetchPriceCandlesOnce 从区间终点按 after 往前分页拉取 [start, end) 内已定稿（confirm=1）的标记/指数价格 K 线收盘值：
// 每页上限 100 根；先走最近接口，不足一页或空页时从同一游标切到历史接口；历史接口返回空页表示到上市边界。
func fetchPriceCandlesOnce(ctx context.Context, client JSONGetter, domain, recentPath, historyPath, instID string, freq marketdata.Frequency, start, end time.Time, realtime bool, retryDelay time.Duration) (map[time.Time]float64, error) {
	bar, ok := restBars[freq]
	if !ok {
		return nil, fmt.Errorf("%w: OKX 不支持频率 %s", marketdata.ErrUnsupportedFrequency, freq)
	}
	step := freq.Duration()
	if step <= 0 {
		return nil, fmt.Errorf("%w: OKX 价格 K 线不支持不定长周期 %s", marketdata.ErrUnsupportedFrequency, freq)
	}
	first := start.Truncate(step)
	if first.Before(start) {
		first = first.Add(step)
	}
	lastCompleteEnd := end.Truncate(step)
	if !lastCompleteEnd.After(first) {
		return map[time.Time]float64{}, nil
	}

	stepMS := step.Milliseconds()
	firstMS := first.UnixMilli()
	cursor := lastCompleteEnd.UnixMilli()
	totalBars := int(lastCompleteEnd.Sub(first) / step)
	maxPages := totalBars/maxPricePageBars + 4
	pageRetryWait := min(retryDelay, transientRetryDelay)

	path := recentPath
	out := make(map[time.Time]float64, min(totalBars, maxPricePageBars))
	var unconfirmedAt time.Time
	for pages := 0; pages < maxPages; pages++ {
		want := min(max(int((cursor-firstMS+stepMS-1)/stepMS), 1), maxPricePageBars)
		rows, err := fetchPricePage(ctx, client, domain, path, instID, bar, cursor, want, pageRetryWait)
		if err != nil {
			return nil, err
		}
		if realtime && len(rows) == 0 {
			// 实时批次的刚收盘目标根只会在最近接口出现；空页直接判未就绪，避免白耗 history-index-candles 1 req/s 配额。
			return nil, fmt.Errorf("%w: OKX %s %s 实时目标根 %s 尚未返回", marketdata.ErrNoClosedBar, path, instID, first.Format(time.RFC3339))
		}
		oldest := int64(0)
		for _, row := range rows {
			openMS, parseErr := row.openTime()
			if parseErr != nil {
				return nil, parseErr
			}
			if oldest == 0 || openMS < oldest {
				oldest = openMS
			}
			bs := barStart(time.UnixMilli(openMS).UTC(), freq)
			be := freq.BarEnd(bs)
			if bs.Before(start) || be.After(end) {
				continue
			}
			if !row.confirmed() {
				unconfirmedAt = bs
				continue
			}
			closeVal, closeErr := row.closePrice()
			if closeErr != nil {
				return nil, closeErr
			}
			out[bs] = closeVal
		}
		reachedStart := oldest != 0 && oldest <= firstMS
		if reachedStart || (len(rows) == 0 && path == historyPath) {
			if !unconfirmedAt.IsZero() {
				return nil, fmt.Errorf("%w: OKX %s %s %s 尚未定稿（confirm=0）", marketdata.ErrNoClosedBar, path, instID, unconfirmedAt.Format(time.RFC3339))
			}
			if realtime {
				for ts := first; ts.Before(lastCompleteEnd); ts = ts.Add(step) {
					if _, present := out[ts]; !present {
						return nil, fmt.Errorf("%w: OKX %s %s 实时目标根 %s 尚未返回", marketdata.ErrNoClosedBar, recentPath, instID, ts.Format(time.RFC3339))
					}
				}
			}
			return out, nil
		}
		if oldest != 0 && oldest >= cursor {
			return nil, fmt.Errorf("%w: OKX %s 翻页没有往前（游标 %d，最早 %d）", marketdata.ErrProtocol, path, cursor, oldest)
		}
		if len(rows) < want {
			path = historyPath
		}
		if oldest != 0 {
			cursor = oldest
		}
	}
	return nil, fmt.Errorf("%w: OKX %s %s 翻了 %d 页还没取完", marketdata.ErrProtocol, instID, freq, maxPages)
}

// fetchPricePage 拉取单页标记/指数价格 K 线；遇到瞬时网络/5xx/服务忙且预算允许时重试一次，不重试限速/4xx/协议错误。
func fetchPricePage(ctx context.Context, client JSONGetter, domain, path, instID, bar string, after int64, limit int, retryWait time.Duration) ([]priceCandle, error) {
	query := url.Values{"instId": {instID}, "bar": {bar}, "limit": {strconv.Itoa(limit)}}
	if after > 0 {
		query.Set("after", strconv.FormatInt(after, 10))
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := admit(ctx, path); err != nil {
			return nil, err
		}
		pageCtx, cancel := context.WithTimeout(ctx, pageTimeout)
		var rows []priceCandle
		err := get(pageCtx, client, domain, path, query, &rows)
		cancel()
		if err == nil {
			return rows, nil
		}
		if attempt == 0 && ctx.Err() == nil && isTransientOKXError(err) && sleepWithinBudget(ctx, retryWait) {
			continue
		}
		return nil, err
	}
	return nil, nil
}

func isTransientOKXError(err error) bool {
	if errors.Is(err, marketdata.ErrTimeout) || errors.Is(err, marketdata.ErrRemoteBusy) {
		return true
	}
	var status *httpclient.StatusError
	return errors.As(err, &status) && status.StatusCode >= http.StatusInternalServerError
}

// sleepWithinBudget 在不超出 ctx 截止时间的前提下等待 wait；若等待本身已超过剩余预算或 ctx 被取消则返回 false。
func sleepWithinBudget(ctx context.Context, wait time.Duration) bool {
	if wait <= 0 {
		return ctx.Err() == nil
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= wait {
		return false
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
