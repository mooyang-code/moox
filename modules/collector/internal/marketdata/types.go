package marketdata

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
)

type MarketID string
type ProviderID string
type SourceID string
type ExchangeID string
type InstrumentType string

type SourceKey struct {
	ProviderID string
	SourceID   string
}

func (key SourceKey) String() string {
	providerID := strings.TrimSpace(key.ProviderID)
	sourceID := strings.TrimSpace(key.SourceID)
	if sourceID == "" {
		return providerID
	}
	return providerID + "/" + sourceID
}

func (key SourceKey) Validate() error {
	if !providerIDPattern.MatchString(strings.ToLower(strings.TrimSpace(key.ProviderID))) {
		return fmt.Errorf("invalid provider id %q", key.ProviderID)
	}
	if sourceID := strings.TrimSpace(key.SourceID); sourceID != "" && !providerIDPattern.MatchString(strings.ToLower(sourceID)) {
		return fmt.Errorf("invalid source id %q", key.SourceID)
	}
	return nil
}

const (
	InstrumentEquity InstrumentType = "equity"
	InstrumentSpot   InstrumentType = "spot"
	InstrumentSwap   InstrumentType = "swap"
)

// HasTradeCount 报告这个品种的 K 线是否带报价成交量（quote_volume）和成交笔数（trade_num）：现货、永续带，
// 其余品种（股票、指数、可转债）只有成交额 amount。写入行、合成、列校验都按它决定字段。
func (t InstrumentType) HasTradeCount() bool {
	return t == InstrumentSpot || t == InstrumentSwap
}

type TimestampMode string

const (
	TimestampModeOpen  TimestampMode = "open"
	TimestampModeClose TimestampMode = "close"
)

type RateLimitPolicy struct {
	RequestsPerSecond float64
	Burst             int
	MaxConcurrent     int
	Cooldown          time.Duration
	RequestTimeout    time.Duration
}

// WithDefaults 返回按 defaults 补齐空项的限速参数：数据源配置文件里没写的项取来源自己写死的默认值。
// defaults 完整时结果一定通过 Validate。
//
// 补默认值只会把参数改得更紧：配置文件把每秒请求数调小、突发和并发留空时，补上的那两项压到每秒请求数之内，
// 不会把运维刚收紧的限频重新放宽（配置文件自己写了的值不动，那是运维自己的决定）。
func (p RateLimitPolicy) WithDefaults(defaults RateLimitPolicy) RateLimitPolicy {
	if p.RequestsPerSecond <= 0 || math.IsNaN(p.RequestsPerSecond) || math.IsInf(p.RequestsPerSecond, 0) {
		p.RequestsPerSecond = defaults.RequestsPerSecond
	}
	if p.Burst <= 0 {
		p.Burst = capByRate(defaults.Burst, p.RequestsPerSecond)
	}
	if p.MaxConcurrent <= 0 {
		p.MaxConcurrent = capByRate(defaults.MaxConcurrent, p.RequestsPerSecond)
	}
	if p.Cooldown <= 0 {
		p.Cooldown = defaults.Cooldown
	}
	if p.RequestTimeout <= 0 {
		p.RequestTimeout = defaults.RequestTimeout
	}
	return p
}

// capByRate 把补上的突发、并发压到每秒请求数之内（向上取整，至少 1）：每秒只许 1 次请求时这两项也只能是 1。
func capByRate(value int, requestsPerSecond float64) int {
	ceiling := math.Ceil(requestsPerSecond)
	if !(ceiling >= 1) { // NaN、非正数都退到 1
		ceiling = 1
	}
	if float64(value) > ceiling {
		return int(ceiling)
	}
	return value
}

func (p RateLimitPolicy) Validate() error {
	switch {
	case math.IsNaN(p.RequestsPerSecond), math.IsInf(p.RequestsPerSecond, 0), p.RequestsPerSecond <= 0:
		return fmt.Errorf("requests_per_second must be a finite positive number")
	case p.Burst <= 0:
		return fmt.Errorf("burst must be positive")
	case p.MaxConcurrent <= 0:
		return fmt.Errorf("max_concurrent must be positive")
	case p.Cooldown <= 0:
		return fmt.Errorf("cooldown must be positive")
	case p.RequestTimeout <= 0:
		return fmt.Errorf("request_timeout must be positive")
	default:
		return nil
	}
}

const (
	MaxLocalRateLimitRPS              = 500
	MaxLocalRateLimitBurst            = 500
	MaxLocalRateLimitConcurrent       = 64
	MaxLocalRateLimitCooldownFailures = 100
	MaxLocalRateLimitCooldownCeiling  = 24 * time.Hour
)

// LocalRateLimitPolicy 是单机常驻 local 模式（collector-stream 本地拉取与补采）下数据源独立限流与按主机冷却的参数。
type LocalRateLimitPolicy struct {
	RequestsPerSecond float64
	Burst             int
	MaxConcurrent     int
	CooldownFailures  int
	CooldownInitial   time.Duration
	CooldownMax       time.Duration
	RequestTimeout    time.Duration
}

func (p LocalRateLimitPolicy) Validate() error {
	switch {
	case !(p.RequestsPerSecond > 0) || math.IsNaN(p.RequestsPerSecond) || math.IsInf(p.RequestsPerSecond, 0) || p.RequestsPerSecond > MaxLocalRateLimitRPS:
		return fmt.Errorf("requests_per_second 必须在 (0, %d] 之间", MaxLocalRateLimitRPS)
	case p.Burst < 1 || p.Burst > MaxLocalRateLimitBurst:
		return fmt.Errorf("burst 必须在 1～%d 之间", MaxLocalRateLimitBurst)
	case p.MaxConcurrent < 1 || p.MaxConcurrent > MaxLocalRateLimitConcurrent:
		return fmt.Errorf("max_concurrent 必须在 1～%d 之间", MaxLocalRateLimitConcurrent)
	case p.CooldownFailures < 1 || p.CooldownFailures > MaxLocalRateLimitCooldownFailures:
		return fmt.Errorf("cooldown_failures 必须在 1～%d 之间", MaxLocalRateLimitCooldownFailures)
	case p.CooldownInitial <= 0 || p.CooldownInitial > MaxLocalRateLimitCooldownCeiling:
		return fmt.Errorf("cooldown_initial 必须在 (0, %s] 之间", MaxLocalRateLimitCooldownCeiling)
	case p.CooldownMax < p.CooldownInitial || p.CooldownMax > MaxLocalRateLimitCooldownCeiling:
		return fmt.Errorf("cooldown_max 必须在 [%s, %s] 之间", p.CooldownInitial, MaxLocalRateLimitCooldownCeiling)
	case p.RequestTimeout <= 0:
		return fmt.Errorf("request_timeout 必须大于 0")
	default:
		return nil
	}
}

type KlineSpec struct {
	Markets           []string
	Exchanges         []string
	Instruments       []InstrumentType
	Frequencies       []string
	CompleteOHLCV     bool
	HasAmount         bool
	MaxBarsPerRequest int
	SupportsBatch     bool
	TimestampMode     TimestampMode
	RateLimit         RateLimitPolicy
	// SelfManagedCooldown 为真表示数据源自身持有快速失败冷却器（如 local 模式下的东财按主机冷却器），
	// 外层 FeedGuard 收到 ErrRateLimited 时不再原地睡眠等待，而是立即向上返回错误以便路由快速切换备源。
	SelfManagedCooldown bool
	// History 是默认的历史回看能力；HistoryByFrequency 按频率覆盖它（同一数据源不同频率的回看深度不同）。
	History            KlineHistoryCapability
	HistoryByFrequency map[string]KlineHistoryCapability
}

// HistoryFor 返回该频率的历史回看能力：按频率声明过的取声明值，否则取默认值。
func (s KlineSpec) HistoryFor(frequency string) KlineHistoryCapability {
	if parsed, err := ParseFrequency(frequency); err == nil {
		if history, ok := s.HistoryByFrequency[string(parsed)]; ok {
			return history
		}
	}
	return s.History
}

// SupportsRequest reports whether the static feed contract can serve the
// request without making an HTTP call. An empty request dimension is treated
// as unspecified so crypto callers that do not carry an exchange remain
// compatible with the common router.
func (s KlineSpec) SupportsRequest(req KlineRequest) bool {
	if market := strings.TrimSpace(string(req.MarketID)); market != "" && !containsFold(s.Markets, market) {
		return false
	}
	if frequency := strings.TrimSpace(req.Frequency); frequency != "" && !containsFold(s.Frequencies, frequency) {
		return false
	}
	if strings.TrimSpace(string(req.ExchangeID)) != "" && !containsFold(s.Exchanges, string(req.ExchangeID)) {
		return false
	}
	if instrument := strings.TrimSpace(string(req.InstrumentType)); instrument != "" && len(s.Instruments) > 0 {
		matched := false
		for _, candidate := range s.Instruments {
			if strings.EqualFold(strings.TrimSpace(string(candidate)), instrument) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func containsFold(values []string, want string) bool {
	want = strings.TrimSpace(want)
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), want) {
			return true
		}
	}
	return false
}

// KlineHistoryCapability 描述数据源能取哪段时间的 K 线。不支持任意区间的数据源，只有起点在 MaxLookback 之内、
// 且返回的数据能证明覆盖到起点时才能用。
type KlineHistoryCapability struct {
	SupportsArbitraryRange bool
	MaxLookback            time.Duration
	// Delay 是这家数据源给出的最新数据比实时晚多久（延迟行情）。为正时，终点为空或晚于“此刻 − Delay”的请求不交给它：
	// 最近一段它只能给出前半截，正在形成的那一根从数据上也看不出还没收完。为 0 表示没有延迟。
	Delay time.Duration
}

// ValidateRange 检查这家数据源能不能取 [start, end] 这段：起点为空表示取最新一段，不查起点；否则起点不能晚于此刻，
// 不支持任意区间时还不能早于“此刻 − MaxLookback”。Delay 为正时再查终点（见 Delay）。不满足时返回 ErrHistoryOutOfRange，
// 取数沿候选链换下一家。
func (c KlineHistoryCapability) ValidateRange(now, start, end time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if !start.IsZero() {
		if start.After(now) {
			return fmt.Errorf("%w: 历史起点 %s 晚于参考时刻 %s", ErrHistoryOutOfRange, start.UTC().Format(time.RFC3339Nano), now.UTC().Format(time.RFC3339Nano))
		}
		if !c.SupportsArbitraryRange {
			if c.MaxLookback <= 0 {
				return fmt.Errorf("%w: 数据源没有声明可取的历史范围", ErrHistoryOutOfRange)
			}
			if start.Before(now.Add(-c.MaxLookback)) {
				return fmt.Errorf("%w: 历史起点 %s 超出数据源的回看上限 %s", ErrHistoryOutOfRange, start.UTC().Format(time.RFC3339Nano), c.MaxLookback)
			}
		}
	}
	if c.Delay > 0 && (end.IsZero() || end.After(now.Add(-c.Delay))) {
		return fmt.Errorf("%w: 数据源延迟 %s，取不到 %s 之后的数据（请求终点 %s）", ErrHistoryOutOfRange, c.Delay, now.Add(-c.Delay).UTC().Format(time.RFC3339), formatOptionalTime(end))
	}
	return nil
}

// formatOptionalTime 把可能为空的时刻写成日志里的样子：空的写“最新”。
func formatOptionalTime(value time.Time) string {
	if value.IsZero() {
		return "最新"
	}
	return value.UTC().Format(time.RFC3339)
}

func (c KlineHistoryCapability) ValidateCoverage(rows []NormalizedKline, start time.Time) error {
	if start.IsZero() || c.SupportsArbitraryRange {
		return nil
	}
	if len(rows) == 0 {
		return fmt.Errorf("%w: provider returned no rows to prove bounded history coverage", ErrHistoryCoverage)
	}
	oldest, newest := rows[0].BarStart, rows[0].BarStart
	for _, row := range rows[1:] {
		if row.BarStart.Before(oldest) {
			oldest = row.BarStart
		}
		if row.BarStart.After(newest) {
			newest = row.BarStart
		}
	}
	if oldest.After(start) || newest.Before(start) {
		return fmt.Errorf("%w: provider response does not prove coverage at %s (range %s..%s)", ErrHistoryCoverage, start.UTC().Format(time.RFC3339Nano), oldest.UTC().Format(time.RFC3339Nano), newest.UTC().Format(time.RFC3339Nano))
	}
	return nil
}

func (s KlineSpec) Validate() error {
	if len(s.Markets) == 0 || len(s.Exchanges) == 0 || len(s.Frequencies) == 0 {
		return fmt.Errorf("markets, exchanges and frequencies are required")
	}
	for _, freq := range s.Frequencies {
		if _, err := ParseFrequency(freq); err != nil {
			return err
		}
	}
	if s.MaxBarsPerRequest <= 0 {
		return fmt.Errorf("max_bars_per_request must be positive")
	}
	switch s.TimestampMode {
	case TimestampModeOpen, TimestampModeClose:
	default:
		return fmt.Errorf("unsupported timestamp mode %q", s.TimestampMode)
	}
	return s.RateLimit.Validate()
}

type InstrumentSpec struct {
	Markets                []string
	Exchanges              []string
	FullSnapshot           bool
	PageSize               int
	SupportsDelistedStatus bool
	RateLimit              RateLimitPolicy
}

func (s InstrumentSpec) Validate() error {
	if len(s.Markets) == 0 || len(s.Exchanges) == 0 {
		return fmt.Errorf("markets and exchanges are required")
	}
	if !s.FullSnapshot {
		return fmt.Errorf("instrument feeds must return a complete snapshot")
	}
	if s.PageSize <= 0 {
		return fmt.Errorf("page_size must be positive")
	}
	return s.RateLimit.Validate()
}

type ProviderDescriptor struct {
	ID              string
	SourceID        string
	DisplayName     string
	Hosts           []string
	ProtocolVariant string
	Transport       string
	Port            int
}

var providerIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

func (d ProviderDescriptor) Validate() error {
	if !providerIDPattern.MatchString(strings.TrimSpace(d.ID)) {
		return fmt.Errorf("invalid provider id %q", d.ID)
	}
	if sourceID := strings.TrimSpace(d.SourceID); sourceID != "" && !providerIDPattern.MatchString(sourceID) {
		return fmt.Errorf("invalid source id %q", d.SourceID)
	}
	if strings.TrimSpace(d.DisplayName) == "" {
		return fmt.Errorf("display_name is required")
	}
	if len(d.Hosts) == 0 {
		return fmt.Errorf("hosts are required")
	}
	if d.Transport != "" && (d.Port < 1 || d.Port > 65535) {
		return fmt.Errorf("invalid source port %d", d.Port)
	}
	for _, host := range d.Hosts {
		if strings.TrimSpace(host) == "" || strings.Contains(host, " ") {
			return fmt.Errorf("invalid host %q", host)
		}
	}
	return nil
}

func (d ProviderDescriptor) SourceKey() SourceKey {
	return SourceKey{ProviderID: strings.TrimSpace(d.ID), SourceID: strings.TrimSpace(d.SourceID)}
}

type MarketProvider interface {
	Descriptor() ProviderDescriptor
}

type KlineRequest struct {
	MarketID       MarketID
	ExchangeID     ExchangeID
	InstrumentType InstrumentType
	SubjectID      string
	ProviderSymbol string
	SourceID       string
	Frequency      string
	Limit          int
	StartTime      time.Time
	EndTime        time.Time
	Now            time.Time
	RequestID      string
	// Adaptive 为真时，该行情源的每秒请求数按压力信号自适应调节（补采、追赶、缺口修复用），配置里的每秒上限是最大值。
	Adaptive bool
}

func (r KlineRequest) FrequencyValue() (Frequency, error) {
	return ParseFrequency(r.Frequency)
}

func (r KlineRequest) Validate() error {
	if strings.TrimSpace(r.SubjectID) == "" {
		return fmt.Errorf("%w: subject_id is required", ErrInvalidRequest)
	}
	if strings.TrimSpace(r.ProviderSymbol) == "" {
		return fmt.Errorf("%w: provider_symbol is required", ErrInvalidRequest)
	}
	if _, err := r.FrequencyValue(); err != nil {
		return fmt.Errorf("%w: %v", ErrUnsupportedFrequency, err)
	}
	if r.Limit <= 0 {
		return fmt.Errorf("%w: limit must be positive", ErrInvalidRequest)
	}
	if strings.TrimSpace(r.RequestID) == "" {
		return fmt.Errorf("%w: request_id is required", ErrInvalidRequest)
	}
	return nil
}

type KlineFetcher interface {
	MarketProvider
	KlineSpec() KlineSpec
	FetchKlines(context.Context, KlineRequest) ([]NormalizedKline, error)
}

type InstrumentRequest struct {
	MarketID   MarketID
	ExchangeID ExchangeID
	SnapshotAt time.Time
	RequestID  string
}

type InstrumentFetcher interface {
	MarketProvider
	InstrumentSpec() InstrumentSpec
	FetchInstrumentSnapshot(context.Context, InstrumentRequest) (InstrumentSnapshot, error)
}

// IndexConstituentFetcher 取指数的全部成分股（例如沪深 300 的 indexCode 是 "000300"）。
// 返回的快照必须完整：条数与上游自报的总数一致，否则报错，不能用残缺名单更新成员。
type IndexConstituentFetcher interface {
	MarketProvider
	// IndexCodes 返回能取成分股的指数代码。
	IndexCodes() []string
	FetchIndexConstituents(ctx context.Context, indexCode string) (InstrumentSnapshot, error)
}

type Instrument struct {
	SubjectID      string
	ProviderSymbol string
	Exchange       string
	Name           string
	Status         string
	BaseAsset      string
	QuoteAsset     string
	// Pair 是可选的交易所交易对（币安永续合约的 pair，推送按它订阅；股票类永续带 _TRADIFI 后缀）；为空表示与 ProviderSymbol 相同。
	Pair string
	// TradingStatus 是交易所给的交易状态：正常交易统一写 InstrumentTrading，其余保留交易所原值（币安 BREAK、HALT……）。
	// 为空表示来源不带这个字段（股票），标签同步的“只保留可交易与现有成员”过滤对它不适用。
	TradingStatus string
	// TradFi 为真表示股票类永续（币安 TRADIFI_PERPETUAL，标的是股票、ETF、商品等）。自动标签默认不收它们，见标签属性 sync.contract_type。
	TradFi bool
	// LotSize 是可选的每手股数（港股逐只不同，如 100/200/400/500，取自实时快照；<= 0 表示未提供）。
	LotSize int64
	// LotSizeAsOf 记录采集到 LotSize 的 UTC 日期（YYYY-MM-DD），随标的属性落库以便快照标注静态取值时间。
	LotSizeAsOf string
}

// InstrumentTrading 是标的快照里“正常交易”的统一状态值（Instrument.TradingStatus）：币安的原始值就是它，
// 其他交易所的适配器把自己的正常状态（如 OKX 的 live）换成它，其余状态保留原值。
const InstrumentTrading = "TRADING"

type InstrumentSnapshot struct {
	SnapshotID     string
	SourceProvider string
	MarketID       string
	FetchedAt      time.Time
	Complete       bool
	PageCount      int
	ExchangeCounts map[string]int
	Instruments    []Instrument
}
