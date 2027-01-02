package marketdata

import (
	"fmt"
	"strings"
	"sync"

	"github.com/mooyang-code/moox/modules/collector/internal/httpclient"
)

// LocalState 保存单机常驻 local 模式（collector-stream 本地执行端）跨批次复用的数据源运行态实例
// （例如东财 K 线的独立限流冷却器与连接池）。SCF 无状态模式不设置它（nil），每次单测可新建独立实例互不污染。
type LocalState struct {
	mu     sync.Mutex
	values map[any]any
}

// NewLocalState 创建一个空的常驻状态容器。
func NewLocalState() *LocalState {
	return &LocalState{values: make(map[any]any)}
}

// GetOrCreate 按可比较键 key 获取或惰性创建常驻实例。
func (s *LocalState) GetOrCreate(key any, build func() (any, error)) (any, error) {
	if s == nil {
		return build()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.values == nil {
		s.values = make(map[any]any)
	}
	if existing, ok := s.values[key]; ok {
		return existing, nil
	}
	created, err := build()
	if err != nil {
		return nil, err
	}
	s.values[key] = created
	return created, nil
}

// SourceSettings 是数据源自身的运行参数（按路由分配的数据源由路由与数据源配置文件给出），没有配置的数据源取零值用默认。
type SourceSettings struct {
	BaseURL           string
	KlineEndpoint     string
	Hosts             []string
	MaxBarsPerRequest int
	RateLimit         RateLimitPolicy
	LocalRateLimit    *LocalRateLimitPolicy
}

// Deps 是构造数据源时由使用方注入的依赖：Collector（标的同步）、SCF 与本地执行端（取数）、
// collector-stream（接收）各自给出自己的 HTTP 客户端与配置，数据源的构造只在目录里写一处。
type Deps struct {
	HTTPClient *httpclient.HTTPClient
	// SourceID 为空时取登记的 source_id；按路由分配的数据源由路由配置给出。
	SourceID string
	Settings SourceSettings
	// Local 非空表示运行于单机常驻 local 模式（collector-stream 本地定时拉取与补采），
	// 数据源可在其中跨批次复用独立的限流器与连接池实例。
	Local *LocalState
}

// Factory 构造一个数据源实例。
type Factory func(Deps) (MarketProvider, error)

// CatalogEntry 是目录里的一个数据源：一个（市场, 品种, provider, source_id）对应一个工厂。
// 能力由实例实现的接口决定：InstrumentFetcher 用于标的同步，KlineFetcher 用于取数与补采，
// stream.Provider 用于 WS 接收，不另写能力清单。
type CatalogEntry struct {
	Key        SourceKey
	MarketID   MarketID
	Instrument InstrumentType
	// RouteSource 表示这个（市场，品种）的 K 线来源按路由文件分配，source_id 须与路由配置一致。
	RouteSource bool
	New         Factory
}

// Catalog 是全部数据源的登记表。
type Catalog struct {
	entries []CatalogEntry
}

func normalizeEntry(entry CatalogEntry) CatalogEntry {
	entry.Key.ProviderID = strings.ToLower(strings.TrimSpace(entry.Key.ProviderID))
	entry.Key.SourceID = strings.ToLower(strings.TrimSpace(entry.Key.SourceID))
	entry.MarketID = MarketID(strings.ToLower(strings.TrimSpace(string(entry.MarketID))))
	entry.Instrument = InstrumentType(strings.ToLower(strings.TrimSpace(string(entry.Instrument))))
	return entry
}

// Register 登记一个数据源；同一（市场, 品种, provider, source_id）只能登记一次。
func (c *Catalog) Register(entry CatalogEntry) error {
	entry = normalizeEntry(entry)
	if err := entry.Key.Validate(); err != nil {
		return err
	}
	if entry.MarketID == "" || entry.Instrument == "" || entry.New == nil {
		return fmt.Errorf("%w: catalog entry %s requires market, instrument and factory", ErrInvalidRequest, entry.Key)
	}
	for _, existing := range c.entries {
		if existing.Key == entry.Key && existing.MarketID == entry.MarketID && existing.Instrument == entry.Instrument {
			return fmt.Errorf("%w: %s %s/%s", ErrProviderAlreadyRegistered, entry.Key, entry.MarketID, entry.Instrument)
		}
	}
	c.entries = append(c.entries, entry)
	return nil
}

// MustRegister 登记一组数据源，失败即 panic（只用于进程内置的目录）。
func (c *Catalog) MustRegister(entries ...CatalogEntry) *Catalog {
	for _, entry := range entries {
		if err := c.Register(entry); err != nil {
			panic(err)
		}
	}
	return c
}

// Entries 返回登记的全部数据源（按登记顺序）。
func (c *Catalog) Entries() []CatalogEntry {
	return append([]CatalogEntry(nil), c.entries...)
}

// Lookup 按（市场, 品种, provider, source_id）找登记项；sourceID 为空时匹配登记的默认 source_id。
func (c *Catalog) Lookup(marketID MarketID, instrument InstrumentType, providerID, sourceID string) (CatalogEntry, error) {
	want := normalizeEntry(CatalogEntry{Key: SourceKey{ProviderID: providerID, SourceID: sourceID}, MarketID: marketID, Instrument: instrument})
	for _, entry := range c.entries {
		if entry.MarketID != want.MarketID || entry.Instrument != want.Instrument || entry.Key.ProviderID != want.Key.ProviderID {
			continue
		}
		if want.Key.SourceID == "" || entry.Key.SourceID == want.Key.SourceID {
			return entry, nil
		}
	}
	return CatalogEntry{}, fmt.Errorf("%w: %s/%s %s/%s", ErrProviderNotFound, want.MarketID, want.Instrument, want.Key.ProviderID, want.Key.SourceID)
}

// Has 报告目录里是否有这个市场与品种的数据源。
func (c *Catalog) Has(marketID MarketID, instrument InstrumentType) bool {
	want := normalizeEntry(CatalogEntry{MarketID: marketID, Instrument: instrument})
	for _, entry := range c.entries {
		if entry.MarketID == want.MarketID && entry.Instrument == want.Instrument {
			return true
		}
	}
	return false
}

// Provider 找到登记项并构造数据源实例。
func (c *Catalog) Provider(marketID MarketID, instrument InstrumentType, providerID, sourceID string, deps Deps) (MarketProvider, error) {
	entry, err := c.Lookup(marketID, instrument, providerID, sourceID)
	if err != nil {
		return nil, err
	}
	return entry.Build(deps)
}

// Build 用依赖构造这个数据源；Deps.SourceID 为空时取登记的 source_id。
func (e CatalogEntry) Build(deps Deps) (MarketProvider, error) {
	if strings.TrimSpace(deps.SourceID) == "" {
		deps.SourceID = e.Key.SourceID
	}
	provider, err := e.New(deps)
	if err != nil {
		return nil, fmt.Errorf("build %s: %w", e.Key, err)
	}
	return provider, nil
}

// Routed 报告这个市场与品种的 K 线来源是否按路由分配（目录里有 RouteSource 登记项）；否则是任务或标签指定的单一来源。
func (c *Catalog) Routed(marketID MarketID, instrument InstrumentType) bool {
	want := normalizeEntry(CatalogEntry{MarketID: marketID, Instrument: instrument})
	for _, entry := range c.entries {
		if entry.RouteSource && entry.MarketID == want.MarketID && entry.Instrument == want.Instrument {
			return true
		}
	}
	return false
}
