package tdx

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	commonsrc "github.com/mooyang-code/moox/modules/collector/internal/sources/stockcn"
	tdxwire "github.com/mooyang-code/moox/modules/collector/internal/tdx"
	"github.com/mooyang-code/moox/packages/barclock"
)

type Config struct {
	Host              string
	Port              int
	Timeout           time.Duration
	Dial              tdxwire.DialFunc
	Now               func() time.Time
	RateLimit         marketdata.RateLimitPolicy
	MaxBarsPerRequest int
}

type Provider struct {
	host              string
	port              int
	timeout           time.Duration
	dial              tdxwire.DialFunc
	now               func() time.Time
	rateLimit         marketdata.RateLimitPolicy
	maxBarsPerRequest int
	// fetchPage 取一页 K 线（start 是从服务端最新一根往前数的偏移）；测试里替换成伪造的服务端。
	fetchPage func(ctx context.Context, market tdxwire.Market, code string, category tdxwire.KlineCategory, start, count int) ([]tdxwire.Bar, error)
}

const (
	// tdxMaxBarsPerPage 是协议允许的单页上限。
	tdxMaxBarsPerPage = 800
	stockCNMarket     = "stockcn"
	// dailyMaxLookback 是日线声明的回看深度，见 KlineSpec 的说明。
	dailyMaxLookback = 3650 * 24 * time.Hour
)

func New(cfg Config) *Provider {
	if strings.TrimSpace(cfg.Host) == "" {
		// 2026-11-04 实测 jstdx.gtjas.com 返回的分钟线解码失败（minute datetime is truncated），shtdx.gtjas.com 正常。
		cfg.Host = "shtdx.gtjas.com"
	}
	if cfg.Port <= 0 {
		cfg.Port = 7709
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 5 * time.Second
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.RateLimit.RequestsPerSecond <= 0 {
		cfg.RateLimit = marketdata.RateLimitPolicy{
			RequestsPerSecond: 5,
			Burst:             2,
			MaxConcurrent:     1,
			Cooldown:          time.Second,
			RequestTimeout:    cfg.Timeout,
		}
	}
	if cfg.MaxBarsPerRequest <= 0 || cfg.MaxBarsPerRequest > tdxMaxBarsPerPage {
		cfg.MaxBarsPerRequest = tdxMaxBarsPerPage
	}
	provider := &Provider{
		host:              strings.TrimSpace(cfg.Host),
		port:              cfg.Port,
		timeout:           cfg.Timeout,
		dial:              cfg.Dial,
		now:               cfg.Now,
		rateLimit:         cfg.RateLimit,
		maxBarsPerRequest: cfg.MaxBarsPerRequest,
	}
	provider.fetchPage = provider.fetchPageOverNetwork
	return provider
}

func (p *Provider) Descriptor() marketdata.ProviderDescriptor {
	return marketdata.ProviderDescriptor{
		ID:              "tdx",
		SourceID:        "normal_7709",
		DisplayName:     "TDX normal 7709",
		Hosts:           []string{p.host},
		ProtocolVariant: "tdx_normal",
		Transport:       "tcp",
		Port:            p.port,
	}
}

func (p *Provider) KlineSpec() marketdata.KlineSpec {
	return marketdata.KlineSpec{
		Markets:           []string{"stockcn"},
		Exchanges:         []string{"XSHG", "XSHE", "XBSE"},
		Frequencies:       []string{"1m", "5m", "15m", "30m", "1h", "1d", "1w"},
		CompleteOHLCV:     true,
		HasAmount:         true,
		MaxBarsPerRequest: p.maxBarsPerRequest,
		// 日内 K 线的时间标签是收盘时刻（见 intradayBarStart）；日线及以上按交易日期取开盘日。
		TimestampMode: marketdata.TimestampModeClose,
		// 按偏移分页往回取。2026-11-04 实测 600519：5m 偏移 16000 根仍有数据（2025-05），1m 偏移 16000 根到 2026-07、
		// 40000 根已无数据。声明 5m 及更长周期 365 天、1m 90 天。
		// 日线从最新一根往回取：2026-11-11 实测 600519 偏移 5000 根（2005-12）仍有数据，声明 10 年。
		History: marketdata.KlineHistoryCapability{MaxLookback: 365 * 24 * time.Hour},
		HistoryByFrequency: map[string]marketdata.KlineHistoryCapability{
			"1m": {MaxLookback: 90 * 24 * time.Hour},
			"1d": {MaxLookback: dailyMaxLookback},
		},
		RateLimit: p.rateLimit,
	}
}

func (p *Provider) FetchKlines(ctx context.Context, req marketdata.KlineRequest) ([]marketdata.NormalizedKline, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	if req.SourceID != "" && !strings.EqualFold(strings.TrimSpace(req.SourceID), "normal_7709") {
		return nil, fmt.Errorf("%w: tdx source_id %q is not normal_7709", marketdata.ErrUnsupportedSymbol, req.SourceID)
	}
	category, err := categoryForFrequency(req.Frequency)
	if err != nil {
		return nil, err
	}
	market, err := marketForExchange(req.ExchangeID)
	if err != nil {
		return nil, err
	}
	providerSymbol, err := commonsrc.ProviderSymbol(req.SubjectID)
	if err != nil {
		return nil, err
	}
	code := providerSymbol[2:]
	now := p.now().UTC()
	offset, count, err := barWindow(req, now)
	if err != nil {
		return nil, err
	}
	var rows []marketdata.NormalizedKline
	// fromNewest 表示第一次窗口取回为空、已改为从最新一根取起（见 windowShift）。
	fromNewest := false
	for attempt := 0; ; attempt++ {
		bars, err := p.fetchRange(ctx, market, code, category, offset, count)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, fmt.Errorf("%w: fetch %s: %v", marketdata.ErrProtocol, providerSymbol, err)
		}
		if rows, err = normalizeBars(req.SubjectID, providerSymbol, req.Frequency, bars, now, req.RequestID); err != nil {
			return nil, err
		}
		shift, err := windowShift(req, offset, rows)
		if err != nil {
			return nil, err
		}
		if shift == 0 {
			break
		}
		if attempt == maxWindowShiftRetries {
			// 报覆盖错误让这一块失败（管线会换备源），不能当成成功写入半段、再被补采记成“行情源没有”。
			return nil, fmt.Errorf("%w: %s 的取数窗口修正 %d 次后仍早于区间终点 %s", marketdata.ErrHistoryCoverage, providerSymbol, attempt, req.EndTime.UTC().Format(time.RFC3339))
		}
		// 区间之后停过牌：标的自己的根数比市场少，窗口整体偏旧 shift 根。往新的方向挪 shift 根，最旧一端不动。
		fromNewest = fromNewest || len(rows) == 0
		next := max(offset-shift, 0)
		offset, count = next, count+(offset-next)
	}
	// 从最新一根取起拿到的是这只股票的全部历史；其中没有一根落在区间内（区间整段在上市之前、或整段在停牌里），行情源确实没有。
	inRange := func(row marketdata.NormalizedKline) bool {
		return !row.BarStart.Before(req.StartTime) && row.BarStart.Before(req.EndTime)
	}
	if len(rows) == 0 || (fromNewest && !slices.ContainsFunc(rows, inRange)) {
		return nil, marketdata.ErrNoClosedBar
	}
	return rows, nil
}

// barWindow 把请求换成通达信的取数窗口：offset 是从服务端最新一根往前数的偏移，count 是根数。
//
// 服务端最新一根：交易时段内是正在形成的那根，休市时是最近收盘的那根（午休时即上午最后一根）。
// 有起始时间时按 barclock 交易序号算出目标区间离最新一根有多远，多取一根较新的，以容忍服务端还没生成新一根；
// 没有起始时间时取最新 Limit 根，也多取一根（可能是未收盘那根）。
// 日线不按区间终点算偏移：固定从最新一根取起，一直取到区间起点，多出来的较新部分由管线按 [start, end) 截掉。
// 停牌的标的缺少中间的 K 线，市场的交易日数不少于标的自身的根数，这样取的窗口一定覆盖到起点；
// 若按终点算偏移，区间之后停过牌时窗口会整体偏旧、缺末尾几根且不报错。周线、月线只取最新 Limit 根。
// 日内仍按交易序号算偏移（一年的 5m 有一万多根，不能每次都从最新取起）；区间之后停过牌造成的偏旧由 windowShift 发现、修正后重取。
func barWindow(req marketdata.KlineRequest, now time.Time) (int, int, error) {
	frequency, _ := req.FrequencyValue()
	if req.StartTime.IsZero() || frequency.Duration() <= 0 || frequency.Duration() > 24*time.Hour {
		return 0, req.Limit + 1, nil
	}
	clock, err := markets.Clock(stockCNMarket, req.Frequency)
	if err != nil {
		return 0, 0, fmt.Errorf("%w: %v", marketdata.ErrUnsupportedFrequency, err)
	}
	ordinalAt := func(b barclock.Bucket, err error) (int64, error) {
		if err != nil {
			return 0, err
		}
		return clock.Ordinal(b)
	}
	newest, err := ordinalAt(clock.LatestClosed(now))
	if err != nil {
		return 0, 0, err
	}
	if _, forming, err := clock.BucketAt(now); err != nil {
		return 0, 0, err
	} else if forming {
		newest++
	}
	end := newest
	if !req.EndTime.IsZero() && req.EndTime.Before(now) {
		if end, err = ordinalAt(clock.LatestClosed(req.EndTime)); err != nil {
			return 0, 0, err
		}
	}
	before, err := clock.LatestClosed(req.StartTime)
	if err != nil {
		return 0, 0, err
	}
	start, err := ordinalAt(clock.Next(before))
	if err != nil {
		return 0, 0, err
	}
	if end < start {
		return 0, 0, fmt.Errorf("%w: [%s, %s) 内没有交易时段的 K 线", marketdata.ErrHistoryCoverage, req.StartTime.UTC().Format(time.RFC3339), req.EndTime.UTC().Format(time.RFC3339))
	}
	if frequency.Duration() == 24*time.Hour {
		return 0, int(newest-start) + 2, nil
	}
	offset := max(newest-end-1, 0)
	return int(offset), int(newest-offset-start) + 1, nil
}

// maxWindowShiftRetries 是日内窗口偏旧时修正重取的次数上限：一次修正通常就够，区间之后停牌分散在多处时可能要多一两次。
const maxWindowShiftRetries = 3

// windowShift 返回日内取数窗口比应有位置偏旧了几根（按市场交易序号），0 表示区间末尾已取到。
//
// barWindow 按市场交易序号算偏移：offset > 0 时，窗口最新一根应当是区间之后的第一根（多取的那一根）。
// 标的在区间之后停过牌时，它自己的根数比市场少，同样的偏移落到更旧的位置：窗口最新一根落在区间内，区间末尾缺根，
// 而覆盖校验只看最旧一根，照样通过。只要窗口最新一根不早于区间内最后一根，区间就取全了（服务端恰好还没生成
// 正在形成的那根时就是这样，不必重取）；更旧时偏旧的根数 = 区间内最后一根的序号 − 实际最新一根的序号。
// offset 为 0（已经从最新取起）时不判断：标的从区间末尾一直停牌到现在，区间之后本来就没有 K 线。
// 最新一根不在交易桶上（换算不出序号）时也不判断，交给写入边界过滤。
//
// 取回为空时返回 offset（改为从最新一根取起）：偏移超过了标的自己的总根数（例如新股上市不久就长期停牌，停牌的根数多于
// 区间终点前它已有的根数），窗口整体落在它的历史之前。不能直接报“没有已收盘的 K 线”，补采会把它当成行情源确认没有、
// 记成永久缺失。真没有数据的标的（已退市等）多取的页数有限：1h 一年约 2 页，日线本来就从最新取起，5m 只有沪深 300。
func windowShift(req marketdata.KlineRequest, offset int, rows []marketdata.NormalizedKline) (int, error) {
	if offset == 0 || req.EndTime.IsZero() {
		return 0, nil
	}
	if len(rows) == 0 {
		return offset, nil
	}
	newest := rows[len(rows)-1].BarStart
	if !newest.Before(req.EndTime) {
		return 0, nil
	}
	clock, err := markets.Clock(stockCNMarket, req.Frequency)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", marketdata.ErrUnsupportedFrequency, err)
	}
	last, err := clock.LatestClosed(req.EndTime)
	if err != nil {
		return 0, err
	}
	want, err := clock.Ordinal(last)
	if err != nil {
		return 0, err
	}
	got, err := clock.Ordinal(barclock.Bucket{Key: newest})
	if err != nil {
		return 0, nil
	}
	if shift := want - got; shift > 0 {
		return int(shift), nil
	}
	return 0, nil
}

// fetchRange 从偏移 offset 起往前取 count 根，超过单页上限时分页，按时间升序返回。
func (p *Provider) fetchRange(ctx context.Context, market tdxwire.Market, code string, category tdxwire.KlineCategory, offset, count int) ([]tdxwire.Bar, error) {
	if count <= 0 {
		return nil, fmt.Errorf("%w: tdx bar count must be positive", marketdata.ErrInvalidRequest)
	}
	pages := (count + p.maxBarsPerRequest - 1) / p.maxBarsPerRequest
	var out []tdxwire.Bar
	// 从最旧的一页取起，拼起来就是升序；页与页之间服务端若生成了新的一根，偏移会错开一根，按时间去重。
	for page := pages - 1; page >= 0; page-- {
		size := min(p.maxBarsPerRequest, count-page*p.maxBarsPerRequest)
		bars, err := p.fetchPage(ctx, market, code, category, offset+page*p.maxBarsPerRequest, size)
		if err != nil {
			return nil, err
		}
		for _, bar := range bars {
			if len(out) == 0 || bar.Time.After(out[len(out)-1].Time) {
				out = append(out, bar)
			}
		}
	}
	return out, nil
}

// fetchPageOverNetwork 每页单独建连：实测 shtdx.gtjas.com 一个连接只回应一次 K 线请求，同一连接上的第二次请求读超时。
func (p *Provider) fetchPageOverNetwork(ctx context.Context, market tdxwire.Market, code string, category tdxwire.KlineCategory, start, count int) ([]tdxwire.Bar, error) {
	client, err := tdxwire.NewClient(tdxwire.ClientOptions{
		Host: p.host, Port: p.port, Variant: tdxwire.ProtocolNormal,
		Timeout: p.timeout, Dial: p.dial,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: create tdx client: %v", marketdata.ErrTCP, err)
	}
	if err := client.Connect(ctx); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("%w: %v", marketdata.ErrTCP, err)
	}
	defer client.Close()
	return (&tdxwire.NormalClient{Client: client}).SecurityBars(ctx, market, code, category, start, count, false)
}

func categoryForFrequency(raw string) (tdxwire.KlineCategory, error) {
	parsed, err := marketdata.ParseFrequency(raw)
	if err != nil {
		return 0, fmt.Errorf("%w: tdx frequency %q", marketdata.ErrUnsupportedFrequency, raw)
	}
	switch parsed {
	case marketdata.FrequencyMinute:
		return tdxwire.Category1Min, nil
	case marketdata.Frequency5Min:
		return tdxwire.Category5Min, nil
	case marketdata.Frequency15Min:
		return tdxwire.Category15Min, nil
	case marketdata.Frequency30Min:
		return tdxwire.Category30Min, nil
	case marketdata.FrequencyHour:
		return tdxwire.Category60Min, nil
	case marketdata.FrequencyDay:
		return tdxwire.CategoryDay, nil
	case marketdata.FrequencyWeek:
		return tdxwire.CategoryWeek, nil
	case marketdata.FrequencyMonth:
		return tdxwire.CategoryMonth, nil
	default:
		return 0, fmt.Errorf("%w: tdx frequency %q", marketdata.ErrUnsupportedFrequency, raw)
	}
}

func marketForExchange(exchange marketdata.ExchangeID) (tdxwire.Market, error) {
	switch strings.ToUpper(strings.TrimSpace(string(exchange))) {
	case "XSHG":
		return tdxwire.MarketSH, nil
	case "XSHE":
		return tdxwire.MarketSZ, nil
	case "XBSE":
		return tdxwire.MarketBJ, nil
	default:
		return 0, fmt.Errorf("%w: tdx exchange %q", marketdata.ErrUnsupportedSymbol, exchange)
	}
}

func normalizeBars(subjectID, providerSymbol, frequency string, bars []tdxwire.Bar, fetchedAt time.Time, requestID string) ([]marketdata.NormalizedKline, error) {
	parsedFrequency, err := marketdata.ParseFrequency(frequency)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", marketdata.ErrUnsupportedFrequency, err)
	}
	if parsedFrequency.Duration() <= 0 && parsedFrequency != marketdata.FrequencyMonth {
		return nil, fmt.Errorf("%w: tdx frequency %q has no duration", marketdata.ErrUnsupportedFrequency, frequency)
	}
	daily := parsedFrequency == marketdata.FrequencyDay || parsedFrequency == marketdata.FrequencyWeek || parsedFrequency == marketdata.FrequencyMonth
	location, err := markets.Location(stockCNMarket)
	if err != nil {
		return nil, err
	}
	var clock barclock.Clock
	if !daily {
		if clock, err = markets.Clock(stockCNMarket, frequency); err != nil {
			return nil, fmt.Errorf("%w: %v", marketdata.ErrUnsupportedFrequency, err)
		}
	}
	rows := make([]marketdata.NormalizedKline, 0, len(bars))
	var previous time.Time
	for index, bar := range bars {
		var barStart time.Time
		if daily {
			barStart = dateKey(parsedFrequency, bar.Time.In(location))
		} else if barStart, err = intradayBarStart(clock, location, bar.Time); err != nil {
			return nil, fmt.Errorf("tdx bar %d: %w", index, err)
		}
		barStart = barStart.UTC()
		if !previous.IsZero() && !barStart.After(previous) {
			return nil, fmt.Errorf("%w: tdx bars are not strictly increasing at index %d", marketdata.ErrProtocol, index)
		}
		row := marketdata.NormalizedKline{
			SubjectID:         subjectID,
			ProviderID:        "tdx",
			SourceID:          "normal_7709",
			ProviderSymbol:    providerSymbol,
			Frequency:         string(parsedFrequency),
			BarStart:          barStart,
			BarEnd:            parsedFrequency.BarEnd(barStart),
			Open:              bar.Open,
			High:              bar.High,
			Low:               bar.Low,
			Close:             bar.Close,
			Volume:            bar.Volume,
			Amount:            bar.Amount,
			ProviderTimestamp: bar.Time.UTC(),
			FetchedAt:         fetchedAt,
			RequestID:         requestID,
		}
		previous = barStart
		// 还没收盘的根不返回，也不校验：交易时段内最新一根是正在形成的那根；开盘前服务端可能在最新位置给一根价格为 0 的当天占位根，
		// 先校验会让整次取数报错。
		if row.BarEnd.After(fetchedAt) {
			continue
		}
		if err := marketdata.ValidateNormalizedKline(row); err != nil {
			return nil, fmt.Errorf("tdx bar %d: %w", index, err)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// dateKey 返回日线及以上 K 线的键：日线是交易日期的 UTC 零点，周线是所在周周一的 UTC 零点，月线是当月 1 日的 UTC 零点
// （与 barclock 的 1d 键、采集的统一校验一致）。local 是通达信的时间标签换到上海时区后的时刻，标签的日期就是交易日期
// （周线、月线是期内最后一个交易日）。
func dateKey(frequency marketdata.Frequency, local time.Time) time.Time {
	day := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
	switch frequency {
	case marketdata.FrequencyWeek:
		// Truncate 以零时刻（周一）为基准，落在周一。
		return day.Truncate(7 * 24 * time.Hour)
	case marketdata.FrequencyMonth:
		return time.Date(local.Year(), local.Month(), 1, 0, 0, 0, 0, time.UTC)
	}
	return day
}

// intradayBarStart 把通达信日内 K 线的时间标签换成开盘时刻。
//
// 标签是收盘时刻：2026-11-04 实测 600519 的 5m，首根 09:35、上午末根 11:30、下午首根 13:05、末根 15:00，
// 与东方财富同一根逐根一致（成交量单位都是股，首根都含 09:25 开盘集合竞价）。
// 例外：午休期间上午最后一根被标成下午开盘的 13:00（同日实测：11:25 之后紧跟 13:00，其 OHLCV 与东方财富 11:30 那根一致）。
// 标签恰好是某个交易时段的开盘时刻时，它表示同一交易日里前一根，而不是落在休市里的桶。
func intradayBarStart(clock barclock.Clock, location *time.Location, label time.Time) (time.Time, error) {
	start := label.Add(-clock.Period()).UTC()
	if bucket, ok, err := clock.BucketAt(start); err != nil {
		return time.Time{}, err
	} else if ok && bucket.Start.Equal(start) {
		return start, nil
	}
	bucket, ok, err := clock.BucketAt(label)
	if err != nil || !ok || !bucket.Start.Equal(label.UTC()) {
		// 不是交易桶：原样换算，交给公共写入边界按请求区间过滤。
		return start, err
	}
	previous, err := clock.Prev(bucket)
	if err != nil {
		return time.Time{}, err
	}
	if previous.Start.In(location).Format(time.DateOnly) != label.In(location).Format(time.DateOnly) {
		return start, nil
	}
	return previous.Start, nil
}
