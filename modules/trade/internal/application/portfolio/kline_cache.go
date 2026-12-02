package portfolio

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	performanceapp "github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"trpc.group/trpc-go/trpc-go/log"
)

const (
	defaultKlineCacheMaxEntries = 512
	liveKlineCacheTTL           = time.Minute
	historicalKlineCacheTTL     = 30 * time.Minute
	btcDailySwitchSpanMS        = int64(30 * 24 * time.Hour / time.Millisecond)
	// 单个行情源一次多页拉取的总上限；每一页另有 exchange.PublicKlinePageTimeout 的单页超时。
	defaultPerSourceTimeout = 12 * time.Second
)

// ErrPublicKlineUnavailable 表示公开 K 线行情源未配置或上游交易所不可用。
var ErrPublicKlineUnavailable = errors.New("交易所公开 K 线行情暂不可用")

type klineCacheKey struct {
	exchange   exchange.Exchange
	marketType exchange.MarketType
	symbol     string
	interval   string
	startMS    int64
	endMS      int64
	limit      int
}

type klineCacheEntry struct {
	klines    []exchange.Kline
	expiresAt time.Time
	lastUsed  int64
}

type inflightKlineCall struct {
	done   chan struct{}
	klines []exchange.Kline
	err    error
}

// PublicKlineService 封装币安与 OKX 公开 K 线查询，提供主备回退、进程内有界 TTL 缓存与并发防击穿合并，
// 同时实现 exchange.PublicKlineClient 与 performance.BTCPriceSource。
type PublicKlineService struct {
	Binance          exchange.PublicKlineClient
	OKX              exchange.PublicKlineClient
	MaxEntries       int
	PerSourceTimeout time.Duration
	Now              func() time.Time

	mu       sync.Mutex
	cache    map[klineCacheKey]klineCacheEntry
	inflight map[klineCacheKey]*inflightKlineCall
	seq      int64
}

var (
	_ exchange.PublicKlineClient    = (*PublicKlineService)(nil)
	_ performanceapp.BTCPriceSource = (*PublicKlineService)(nil)
)

// NewPublicKlineService 构造带主备回退和内存缓存的公开 K 线服务。
func NewPublicKlineService(binanceClient, okxClient exchange.PublicKlineClient) *PublicKlineService {
	return &PublicKlineService{
		Binance:          binanceClient,
		OKX:              okxClient,
		MaxEntries:       defaultKlineCacheMaxEntries,
		PerSourceTimeout: defaultPerSourceTimeout,
		cache:            make(map[klineCacheKey]klineCacheEntry),
		inflight:         make(map[klineCacheKey]*inflightKlineCall),
	}
}

func (s *PublicKlineService) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *PublicKlineService) maxEntries() int {
	if s != nil && s.MaxEntries > 0 {
		return s.MaxEntries
	}
	return defaultKlineCacheMaxEntries
}

func (s *PublicKlineService) perSourceTimeout() time.Duration {
	if s != nil && s.PerSourceTimeout > 0 {
		return s.PerSourceTimeout
	}
	return defaultPerSourceTimeout
}

// FetchKlines 按主备顺序查询公开 K 线并走有界内存缓存与并发合并；返回切片为副本，调用方修改不影响缓存。
// 领头与跟随调用方均响应各自的 ctx 取消，单源超时后仍保留充足预算回退备源，并带 panic 保护防止 inflight 死锁。
func (s *PublicKlineService) FetchKlines(ctx context.Context, q exchange.KlineQuery) ([]exchange.Kline, error) {
	if s == nil || (s.Binance == nil && s.OKX == nil) {
		return nil, fmt.Errorf("%w: 未配置币安或 OKX 公开行情客户端", ErrPublicKlineUnavailable)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if q.StartTime < 0 || q.EndTime < 0 {
		return nil, fmt.Errorf("%w: K 线时间范围不能为负", store.ErrInvalidRecord)
	}
	if q.StartTime > 0 && q.EndTime > 0 && q.StartTime > q.EndTime {
		return nil, fmt.Errorf("%w: K 线起始时间不能晚于结束时间", store.ErrInvalidRecord)
	}
	interval := strings.TrimSpace(q.Interval)
	intervalDur, err := exchange.KlineIntervalDuration(interval)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", store.ErrInvalidRecord, err)
	}
	market := exchange.MarketType(strings.ToLower(strings.TrimSpace(string(q.MarketType))))
	if market == "" {
		market = exchange.MarketTypeSpot
	}
	if market != exchange.MarketTypeSpot && market != exchange.MarketTypeSwap {
		return nil, fmt.Errorf("%w: 不支持的市场类型 %q", store.ErrInvalidRecord, q.MarketType)
	}
	cacheSymbol, querySymbol := canonicalKlineSymbols(q.Symbol)
	if cacheSymbol == "" {
		return nil, fmt.Errorf("%w: 标的格式无效", store.ErrInvalidRecord)
	}

	// 归一化主交易所（统一小写并归并到实际可用的主源）与标的写法，
	// 使 BTCPrices（Exchange=""）与组合详情（Exchange="binance" / "BTC-USDT"）共享缓存，同时对含 "-" 的非常规计价对保留 BASE-QUOTE 供 OKX 解析。
	reqExch := exchange.Exchange(strings.ToLower(strings.TrimSpace(string(q.Exchange))))
	primaryExch := exchange.ExchangeBinance
	if reqExch == exchange.ExchangeOKX && s.OKX != nil {
		primaryExch = exchange.ExchangeOKX
	} else if s.Binance == nil {
		primaryExch = exchange.ExchangeOKX
	}

	// 将起止时间向下对齐到周期桶起点作为缓存键，既覆盖包含 EndTime 的那根 K 线，又不越界拉取未来 K 线。
	intervalMS := intervalDur.Milliseconds()
	alignedStart := q.StartTime
	alignedEnd := q.EndTime
	if alignedStart > 0 {
		alignedStart = (alignedStart / intervalMS) * intervalMS
		if alignedStart == 0 {
			alignedStart = q.StartTime
		}
	}
	if alignedEnd > 0 {
		alignedEnd = (alignedEnd / intervalMS) * intervalMS
		if alignedEnd == 0 {
			alignedEnd = q.EndTime
		}
		if alignedStart > 0 && alignedEnd < alignedStart {
			alignedEnd = alignedStart
		}
	}

	normalized := exchange.KlineQuery{
		Exchange:   primaryExch,
		MarketType: market,
		Symbol:     querySymbol,
		Interval:   interval,
		StartTime:  alignedStart,
		EndTime:    alignedEnd,
		Limit:      q.Limit,
	}
	key := klineCacheKey{
		exchange:   primaryExch,
		marketType: market,
		symbol:     cacheSymbol,
		interval:   interval,
		startMS:    alignedStart,
		endMS:      alignedEnd,
		limit:      q.Limit,
	}

	now := s.now()
	s.mu.Lock()
	if s.cache == nil {
		s.cache = make(map[klineCacheKey]klineCacheEntry)
	}
	if s.inflight == nil {
		s.inflight = make(map[klineCacheKey]*inflightKlineCall)
	}
	if entry, ok := s.cache[key]; ok && now.Before(entry.expiresAt) {
		s.seq++
		entry.lastUsed = s.seq
		s.cache[key] = entry
		klines := cloneKlines(entry.klines)
		s.mu.Unlock()
		return klines, nil
	}
	call, joining := s.inflight[key]
	if !joining {
		call = &inflightKlineCall{done: make(chan struct{})}
		s.inflight[key] = call
		go s.runInflightFetch(key, normalized, intervalMS, alignedEnd, call)
	}
	s.mu.Unlock()

	// 领头方与跟随方统一响应各自的 ctx 取消，绝不被慢上游卡死在调用方 goroutine。
	select {
	case <-call.done:
		if call.err != nil {
			return nil, call.err
		}
		return cloneKlines(call.klines), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *PublicKlineService) runInflightFetch(
	key klineCacheKey,
	normalized exchange.KlineQuery,
	intervalMS int64,
	alignedEnd int64,
	call *inflightKlineCall,
) {
	var (
		klines   []exchange.Kline
		fetchErr error
	)
	defer func() {
		if r := recover(); r != nil {
			log.Errorf("拉取公开 K 线发生意外异常（%s %s）：%v", normalized.Symbol, normalized.Interval, r)
			fetchErr = fmt.Errorf("%w（标的 %s，周期 %s）", ErrPublicKlineUnavailable, normalized.Symbol, normalized.Interval)
			klines = nil
		}
		s.mu.Lock()
		delete(s.inflight, key)
		if fetchErr == nil {
			ttl := liveKlineCacheTTL
			if alignedEnd > 0 && s.now().UnixMilli()-alignedEnd > 2*intervalMS {
				ttl = historicalKlineCacheTTL
			}
			s.seq++
			s.cache[key] = klineCacheEntry{
				klines:    cloneKlines(klines),
				expiresAt: s.now().Add(ttl),
				lastUsed:  s.seq,
			}
			s.evictIfNeededLocked(s.now())
		}
		call.klines = klines
		call.err = fetchErr
		close(call.done)
		s.mu.Unlock()
	}()

	klines, fetchErr = s.fetchWithFallback(normalized)
}

// BTCPrices 实现 performance.BTCPriceSource，返回按时间升序的 BTC/USDT 价格点。
// 跨度不超过 30 天用 1 小时线；超过 30 天时全程用日线，最近 30 天再换成 1 小时线，近期窗口保持小时精度。
// 每根 K 线的收盘价记在它的收盘时刻（不是开盘时刻），调用方按“不晚于某时刻的最近价格”取价时不会用到未来的价格。
func (s *PublicKlineService) BTCPrices(ctx context.Context, startMS, endMS int64) ([]performanceapp.BTCPricePoint, error) {
	if s == nil || (s.Binance == nil && s.OKX == nil) {
		return nil, fmt.Errorf("%w: 未配置公开 K 线客户端", ErrPublicKlineUnavailable)
	}
	const (
		hourMS = int64(time.Hour / time.Millisecond)
		dayMS  = 24 * hourMS
	)
	nowMS := s.now().UnixMilli()
	fetch := func(interval string, intervalMS, from int64) ([]performanceapp.BTCPricePoint, error) {
		klines, err := s.FetchKlines(ctx, exchange.KlineQuery{
			MarketType: exchange.MarketTypeSpot,
			Symbol:     "BTCUSDT",
			Interval:   interval,
			StartTime:  from,
			EndTime:    endMS,
		})
		if err != nil {
			return nil, err
		}
		return btcPricePoints(klines, intervalMS, endMS, nowMS), nil
	}
	if endMS <= startMS || endMS-startMS <= btcDailySwitchSpanMS {
		return fetch("1h", hourMS, startMS)
	}
	daily, err := fetch("1d", dayMS, startMS)
	if err != nil {
		return nil, err
	}
	hourly, hourlyErr := fetch("1h", hourMS, endMS-btcDailySwitchSpanMS)
	if hourlyErr != nil || len(hourly) == 0 {
		// 近期小时线取不到时退回全程日线，精度下降但仍可用。
		return daily, nil
	}
	merged := make([]performanceapp.BTCPricePoint, 0, len(daily)+len(hourly))
	for _, p := range daily {
		if p.Time < hourly[0].Time {
			merged = append(merged, p)
		}
	}
	return append(merged, hourly...), nil
}

// btcPricePoints 把 K 线转成价格点：最前面是（首根开盘时刻，首根开盘价），之后每根是（收盘时刻，收盘价）。
// 还没收盘的最后一根，交易所给的收盘价其实是当前价，时间记为 endMS 与当前时间中较早的一个。
func btcPricePoints(klines []exchange.Kline, intervalMS, endMS, nowMS int64) []performanceapp.BTCPricePoint {
	parse := func(raw string) (float64, bool) {
		v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil || v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, false
		}
		return v, true
	}
	points := make([]performanceapp.BTCPricePoint, 0, len(klines)+1)
	for i, k := range klines {
		if i == 0 {
			if open, ok := parse(k.Open); ok {
				points = append(points, performanceapp.BTCPricePoint{Time: k.OpenTime, Close: open})
			}
		}
		closeVal, ok := parse(k.Close)
		if !ok {
			continue
		}
		at := k.OpenTime + intervalMS
		if at > nowMS {
			at = min(endMS, nowMS)
			if at <= k.OpenTime {
				continue
			}
		}
		points = append(points, performanceapp.BTCPricePoint{Time: at, Close: closeVal})
	}
	return points
}

func (s *PublicKlineService) fetchWithFallback(q exchange.KlineQuery) ([]exchange.Kline, error) {
	type candidate struct {
		name   exchange.Exchange
		client exchange.PublicKlineClient
	}
	var order []candidate
	if q.Exchange == exchange.ExchangeOKX {
		if s.OKX != nil {
			order = append(order, candidate{name: exchange.ExchangeOKX, client: s.OKX})
		}
		if s.Binance != nil {
			order = append(order, candidate{name: exchange.ExchangeBinance, client: s.Binance})
		}
	} else {
		if s.Binance != nil {
			order = append(order, candidate{name: exchange.ExchangeBinance, client: s.Binance})
		}
		if s.OKX != nil {
			order = append(order, candidate{name: exchange.ExchangeOKX, client: s.OKX})
		}
	}

	perSource := s.perSourceTimeout()
	var errSummaries []string
	for _, cand := range order {
		candQuery := q
		candQuery.Exchange = cand.name
		// 每个候选交易所独立超时，确保主源挂起超时后备源仍有完整请求预算。
		srcCtx, cancel := context.WithTimeout(context.Background(), perSource)
		klines, err := cand.client.FetchKlines(srcCtx, candQuery)
		cancel()
		if err == nil && len(klines) > 0 {
			return klines, nil
		}
		if err != nil {
			log.Warnf("拉取 %s 公开 K 线（%s %s %s）失败：%v", cand.name, q.MarketType, q.Symbol, q.Interval, err)
			errSummaries = append(errSummaries, fmt.Sprintf("%s:%v", cand.name, err))
		} else {
			errSummaries = append(errSummaries, fmt.Sprintf("%s:空数据", cand.name))
		}
	}
	log.Warnf("全部交易所公开 K 线拉取失败（%s %s %s）：%s", q.MarketType, q.Symbol, q.Interval, strings.Join(errSummaries, "; "))
	// 对外不透出交易所 JSON/HTTP/DNS 原文，仅返回含中文标识的可读说明（同时避免被 RPC 文案清洗器剥离）。
	return nil, fmt.Errorf("%w（标的 %s，周期 %s）", ErrPublicKlineUnavailable, q.Symbol, q.Interval)
}

// canonicalKlineSymbols 同时返回缓存键符号（去分隔符归一）与下游查询符号（含 "-" 时保留 BASE-QUOTE 供 OKX 解析）。
func canonicalKlineSymbols(raw string) (cacheSymbol, querySymbol string) {
	s := strings.ToUpper(strings.TrimSpace(raw))
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return "", ""
	}
	if strings.HasSuffix(s, "-SPOT") {
		s = strings.TrimSuffix(s, "-SPOT")
	} else if strings.HasSuffix(s, "-SWAP") {
		s = strings.TrimSuffix(s, "-SWAP")
	}
	if s == "" {
		return "", ""
	}
	if strings.Contains(s, "-") {
		parts := strings.Split(s, "-")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return "", ""
		}
		return parts[0] + parts[1], parts[0] + "-" + parts[1]
	}
	return s, s
}

func (s *PublicKlineService) evictIfNeededLocked(now time.Time) {
	maxSize := s.maxEntries()
	if len(s.cache) <= maxSize {
		return
	}
	for k, v := range s.cache {
		if !now.Before(v.expiresAt) {
			delete(s.cache, k)
		}
	}
	for len(s.cache) > maxSize {
		var oldestKey klineCacheKey
		var oldestSeq int64 = math.MaxInt64
		for k, v := range s.cache {
			if v.lastUsed < oldestSeq {
				oldestSeq = v.lastUsed
				oldestKey = k
			}
		}
		delete(s.cache, oldestKey)
	}
}

func cloneKlines(in []exchange.Kline) []exchange.Kline {
	if len(in) == 0 {
		return nil
	}
	out := make([]exchange.Kline, len(in))
	copy(out, in)
	return out
}
