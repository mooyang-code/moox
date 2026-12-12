package stream

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"trpc.group/trpc-go/trpc-go/log"
)

// PlanItem 是计划内容里分给本进程的一项（一个市场）：执行端为 stream 的由运行时接收推送，local 的交给本地执行端定时拉取。
type PlanItem struct {
	Name     string
	Executor string
	Market   string
	Plan     *marketfetch.Plan
}

// Suspect 是疑似下架的标的。
type Suspect struct {
	Market    string
	SubjectID string
	Reason    string
}

// RuntimeConfig 是运行时的依赖。
type RuntimeConfig struct {
	SpaceID string
	// Providers 按 provider ID（如 binance）给出 WS 来源。
	Providers map[string]Provider
	// NewCommitter 为一个市场构造提交器（marketfetch.KlineCommitter，写入走本进程的网关客户端）。
	NewCommitter  func(marketfetch.PlanMarket) (PeriodCommitter, error)
	Clock         Clock
	CommitReserve time.Duration
	Manager       ManagerOptions
	Metrics       *Metrics
	Report        func(PeriodStat)
	Suspect       func(Suspect)
	FundingFix    func(marketfetch.FundingFix)
	// FundingFor 返回计划市场的行情源在本进程里的资金费率缓存；行情源没有这项能力时返回 nil。为空表示不支持资金费率。
	FundingFor func(marketfetch.PlanMarket) *marketfetch.FundingCache
}

// Runtime 按计划为每个市场维护来源、连接与各（数据集, 频率）的 Gate；所有 Gate 共用一个串行提交队列。
type Runtime struct {
	cfg   RuntimeConfig
	queue *CommitQueue
	ctx   context.Context
	wg    sync.WaitGroup
	mu    sync.RWMutex
	// markets 按计划项名字区分：一般一个市场键一项；计划项改名交接期间（例如项名格式变了）同一个市场键会有新旧两项，
	// 旧项采到交接点、新项从交接点起采，各自一套连接与提交，不能合成一个。
	markets map[string]*marketRuntime
	// funding 是当前启用了整点取数的资金费率缓存；fundingMissing 是选了资金费率但行情源不具备能力的计划项（只在变化时告警）。
	funding        map[*marketfetch.FundingCache]bool
	fundingMissing map[string]bool
	fundingFix     func(marketfetch.FundingFix)
}

type marketRuntime struct {
	// name 是计划项名字（运行时内部的键，用于日志）；对外的上报、指标与连接状态用 market.Key()。
	name      string
	market    marketfetch.PlanMarket
	source    Source
	manager   *ConnManager
	committer PeriodCommitter
	tracker   *delistTracker

	mu     sync.RWMutex
	plan   *marketfetch.Plan
	gates  map[string]*Gate
	byFreq map[string][]*Gate
}

// NewRuntime 构造运行时；Start 之后才处理计划。
func NewRuntime(cfg RuntimeConfig) *Runtime {
	if cfg.Clock == nil {
		cfg.Clock = SystemClock{}
	}
	return &Runtime{
		cfg: cfg, queue: NewCommitQueue(cfg.Clock),
		markets: map[string]*marketRuntime{}, funding: map[*marketfetch.FundingCache]bool{}, fundingMissing: map[string]bool{},
		fundingFix: cfg.FundingFix,
	}
}

// SetFundingFixHandler 注册资金费复核更正回调，并挂接到当前已启用的所有资金费缓存（冲刷此前暂存的更正）。
func (r *Runtime) SetFundingFixHandler(fn func(marketfetch.FundingFix)) {
	r.mu.Lock()
	r.fundingFix = fn
	caches := make([]*marketfetch.FundingCache, 0, len(r.funding))
	for cache := range r.funding {
		caches = append(caches, cache)
	}
	r.mu.Unlock()
	var cacheHandler func(marketfetch.FundingFix)
	if fn != nil {
		cacheHandler = r.emitFundingFix
	}
	for _, cache := range caches {
		cache.SetFixHandler(cacheHandler)
	}
}

func (r *Runtime) hasFundingFixHandler() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.fundingFix != nil
}

func (r *Runtime) emitFundingFix(fix marketfetch.FundingFix) {
	r.mu.RLock()
	fn := r.fundingFix
	r.mu.RUnlock()
	if fn != nil {
		fn(fix)
	}
}

// DrainFundingFixes 取出当前已启用的资金费缓存里尚未消费的更正记录（未注册回调时使用）。
func (r *Runtime) DrainFundingFixes() []marketfetch.FundingFix {
	r.mu.RLock()
	caches := make([]*marketfetch.FundingCache, 0, len(r.funding))
	for cache := range r.funding {
		caches = append(caches, cache)
	}
	r.mu.RUnlock()
	var out []marketfetch.FundingFix
	for _, cache := range caches {
		out = append(out, cache.DrainFixes()...)
	}
	return out
}

// Start 启动提交队列与订阅刷新（每分钟按各份的生效时间重算订阅：移除的标的在它最后负责的周期提交之后才退订）。
func (r *Runtime) Start(ctx context.Context) {
	r.ctx = ctx
	r.wg.Add(2)
	go func() {
		defer r.wg.Done()
		r.queue.Run(ctx)
	}()
	go func() {
		defer r.wg.Done()
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				r.mu.Lock()
				for _, market := range r.markets {
					market.manager.Close()
				}
				caches := make([]*marketfetch.FundingCache, 0, len(r.funding))
				for cache := range r.funding {
					caches = append(caches, cache)
					delete(r.funding, cache)
				}
				r.mu.Unlock()
				for _, cache := range caches {
					cache.Deactivate()
					cache.SetFixHandler(nil)
				}
				return
			case <-ticker.C:
				r.refreshAll()
			}
		}
	}()
}

// Wait 等待提交队列完成在途周期提交并等待各市场连接管理器关闭。
func (r *Runtime) Wait() { r.wg.Wait() }

// Apply 换成新的推送计划；不在计划里的计划项在它的订阅全部不再需要后关闭。
func (r *Runtime) Apply(items []PlanItem) error {
	r.applyFunding(items)
	wanted := map[string]PlanItem{}
	for _, item := range items {
		if item.Executor != marketfetch.PlanExecutorStreaming || item.Plan == nil {
			continue
		}
		wanted[item.Name] = item
	}
	r.mu.Lock()
	var firstErr error
	for name, item := range wanted {
		market := r.markets[name]
		if market == nil {
			created, err := r.newMarket(name, item.Plan)
			if err != nil {
				log.Errorf("stream runtime cannot start market %s: %v", name, err)
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			market = created
			r.markets[name] = market
		}
		market.setPlan(r, item.Plan)
	}
	for name, market := range r.markets {
		if _, ok := wanted[name]; !ok {
			market.setPlan(r, nil)
		}
	}
	r.mu.Unlock()
	r.refreshAll()
	return firstErr
}

// applyFunding 按全部计划项（推送与本地拉取）启停资金费率整点取数：只有计划里有数据集选了 funding_rate 时才启用，
// 取数节奏按其中最长的一根准备小时槽；并接通资金费复核更正回调，使纯 local 模式也能采集并上报更正。
func (r *Runtime) applyFunding(items []PlanItem) {
	if r.cfg.FundingFor == nil {
		return
	}
	type fundingWant struct {
		longest time.Duration
		market  string
	}
	wanted := map[*marketfetch.FundingCache]fundingWant{}
	missing := map[string]string{}
	for _, item := range items {
		if item.Plan == nil {
			continue
		}
		longest := time.Duration(0)
		for _, dataset := range item.Plan.Datasets {
			if !domain.HasOutputField(dataset.OutputFields, domain.FieldFundingRate) {
				continue
			}
			if frequency, err := marketdata.ParseFrequency(dataset.Frequency); err == nil {
				longest = max(longest, frequency.Duration())
			}
		}
		if longest == 0 {
			continue
		}
		if cache := r.cfg.FundingFor(item.Plan.Market); cache != nil {
			want := wanted[cache]
			want.longest = max(want.longest, longest)
			if want.market == "" {
				want.market = item.Plan.Market.Key()
			}
			wanted[cache] = want
		} else {
			missing[item.Name] = item.Plan.Market.Provider + "/" + item.Plan.Market.SourceID
		}
	}
	var attach []*marketfetch.FundingCache
	var detach []*marketfetch.FundingCache
	r.mu.Lock()
	for name, source := range missing {
		if !r.fundingMissing[name] {
			r.fundingMissing[name] = true
			log.Warnf("stream plan %s 选了资金费率，但行情源 %s 不具备这项能力", name, source)
		}
	}
	for name := range r.fundingMissing {
		if _, ok := missing[name]; !ok {
			delete(r.fundingMissing, name)
			log.Infof("stream plan %s 不再缺资金费率能力", name)
		}
	}
	hasHandler := r.fundingFix != nil
	for cache := range wanted {
		if !r.funding[cache] {
			r.funding[cache] = true
			if hasHandler {
				attach = append(attach, cache)
			}
		}
	}
	for cache := range r.funding {
		if _, ok := wanted[cache]; !ok {
			delete(r.funding, cache)
			detach = append(detach, cache)
		}
	}
	r.mu.Unlock()
	// 在释放 r.mu 后再配置市场键、挂接回调与启停缓存：SetFixHandler 会同步冲刷暂存更正，避免持锁回调死锁。
	for cache, want := range wanted {
		if cache.Market() == "" && want.market != "" {
			cache.SetMarket(want.market)
		}
	}
	for _, cache := range attach {
		cache.SetFixHandler(r.emitFundingFix)
	}
	for cache, want := range wanted {
		cache.Activate(want.longest)
	}
	for _, cache := range detach {
		cache.Deactivate()
		cache.SetFixHandler(nil)
	}
}

func (r *Runtime) newMarket(name string, plan *marketfetch.Plan) (*marketRuntime, error) {
	provider := r.cfg.Providers[strings.ToLower(plan.Market.Provider)]
	if provider == nil {
		return nil, fmt.Errorf("no stream provider for %s", plan.Market.Provider)
	}
	source, err := provider.StreamSource(plan.Market.MarketType)
	if err != nil {
		return nil, err
	}
	if key := source.Key(); !strings.EqualFold(key.SourceID, plan.Market.SourceID) || !strings.EqualFold(key.ProviderID, plan.Market.Provider) {
		return nil, fmt.Errorf("stream source %s does not match plan market %s/%s", key, plan.Market.Provider, plan.Market.SourceID)
	}
	committer, err := r.cfg.NewCommitter(plan.Market)
	if err != nil {
		return nil, err
	}
	market := &marketRuntime{name: name, market: plan.Market, source: source, committer: committer, gates: map[string]*Gate{}, byFreq: map[string][]*Gate{}}
	key := plan.Market.Key()
	market.tracker = newDelistTracker(key, r.cfg.Suspect)
	options := r.cfg.Manager
	options.OnReconnect = func(group string) { r.cfg.Metrics.observeReconnect(key, group) }
	market.manager = NewConnManager(source, market.onEvent, options)
	market.manager.Start(r.ctx)
	return market, nil
}

func (m *marketRuntime) onEvent(event Event) {
	switch event.Kind {
	case EventKlineFinal:
		m.mu.RLock()
		gates := m.byFreq[event.Kline.Frequency]
		m.mu.RUnlock()
		for _, gate := range gates {
			gate.Offer(event)
		}
	case EventStatus:
		if !event.Trading {
			m.mu.RLock()
			plan := m.plan
			m.mu.RUnlock()
			if subject := subjectOfSymbol(plan, event.Symbol); subject != "" {
				m.tracker.flag(subject, "交易所推送合约状态已不在交易")
			}
		}
	case EventError:
		log.Warnf("stream %s message error: %s", m.name, event.Err)
	}
}

func subjectOfSymbol(plan *marketfetch.Plan, symbol string) string {
	if plan == nil {
		return ""
	}
	for _, dataset := range plan.Datasets {
		for _, copy := range dataset.Copies {
			for _, subject := range copy.Subjects {
				if strings.EqualFold(subscribeSymbol(plan, subject.ID), symbol) {
					return subject.ID
				}
			}
		}
	}
	return ""
}

// providerSymbol 按计划所属市场的标的规则，把标的 ID 现算成交易所 symbol。
func providerSymbol(market marketfetch.PlanMarket, subjectID string) string {
	symbol, err := marketfetch.ProviderSymbol(market, subjectID)
	if err != nil {
		return ""
	}
	return symbol
}

// subscribeSymbol 返回推送侧订阅与事件匹配用的符号：计划里登记了独立交易对（Pair）时优先用它，否则按市场规则现算。
func subscribeSymbol(plan *marketfetch.Plan, subjectID string) string {
	if plan == nil {
		return ""
	}
	if pair, ok := plan.Pairs[subjectID]; ok && pair != "" {
		return pair
	}
	return providerSymbol(plan.Market, subjectID)
}

// setPlan 更新各 Gate：新数据集新建 Gate，已有的换计划，计划里没有的数据集让它的 Gate 只处理完已建立的周期。
func (m *marketRuntime) setPlan(r *Runtime, plan *marketfetch.Plan) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.plan = plan
	seen := map[string]bool{}
	if plan != nil {
		for index := range plan.Datasets {
			dataset := &plan.Datasets[index]
			key := marketfetch.PlanDatasetKeyOf(*dataset)
			seen[key] = true
			gate := m.gates[key]
			if gate == nil {
				frequency, err := marketdata.ParseFrequency(dataset.Frequency)
				if err != nil {
					log.Errorf("stream %s dataset %s: %v", m.name, key, err)
					continue
				}
				var funding *marketfetch.FundingCache
				if r.cfg.FundingFor != nil {
					funding = r.cfg.FundingFor(plan.Market)
				}
				gate, err = NewGate(GateConfig{SpaceID: r.cfg.SpaceID, Market: plan.Market, DatasetID: dataset.DatasetID, Frequency: frequency, Committer: m.committer,
					Queue: r.queue, Clock: r.cfg.Clock, CommitReserve: r.cfg.CommitReserve, Metrics: r.cfg.Metrics, Funding: funding, Report: func(stat PeriodStat) {
						m.tracker.observe(&stat)
						if r.cfg.Report != nil {
							r.cfg.Report(stat)
						}
					}})
				if err != nil {
					log.Errorf("stream %s dataset %s: %v", m.name, key, err)
					continue
				}
				gate.Start(r.ctx)
				m.gates[key] = gate
				m.byFreq[dataset.Frequency] = append(m.byFreq[dataset.Frequency], gate)
			}
			gate.SetPlan(plan, dataset)
		}
	}
	for key, gate := range m.gates {
		if !seen[key] {
			gate.SetPlan(nil, nil)
		}
	}
	m.tracker.setPlan(plan)
}

// SetCommitReserve 更新提交预留（随计划与心跳下发）：新建的 Gate 与已有 Gate 之后建立的周期都用新值。
func (r *Runtime) SetCommitReserve(reserve time.Duration) {
	if reserve <= 0 {
		return
	}
	r.mu.Lock()
	if r.cfg.CommitReserve == reserve {
		r.mu.Unlock()
		return
	}
	r.cfg.CommitReserve = reserve
	markets := make([]*marketRuntime, 0, len(r.markets))
	for _, market := range r.markets {
		markets = append(markets, market)
	}
	r.mu.Unlock()
	for _, market := range markets {
		market.mu.Lock()
		for _, gate := range market.gates {
			gate.SetCommitReserve(reserve)
		}
		market.mu.Unlock()
	}
}

func (r *Runtime) refreshAll() {
	r.mu.RLock()
	markets := make([]*marketRuntime, 0, len(r.markets))
	for _, market := range r.markets {
		markets = append(markets, market)
	}
	r.mu.RUnlock()
	now := r.cfg.Clock.Now()
	for _, market := range markets {
		desired := market.desiredStreams(now)
		market.manager.Apply(desired)
		r.cfg.Metrics.observeConns(market.market.Key(), market.manager.Status())
	}
}

// desiredStreams 计算此刻需要的订阅：每个数据集取"最近收盘那一期生效的份"与之后生效的各份里的标的。
// 新增的标的拿到计划就订阅（P 之前的定稿不计入、不提交）；移除的标的等它最后负责的那一期过去之后才退订。
func (m *marketRuntime) desiredStreams(now time.Time) map[string][]string {
	m.mu.RLock()
	plan := m.plan
	m.mu.RUnlock()
	result := map[string][]string{}
	if plan == nil {
		return result
	}
	seen := map[string]map[string]struct{}{}
	smallest := time.Duration(0)
	smallestGroup := ""
	for _, dataset := range plan.Datasets {
		frequency, err := marketdata.ParseFrequency(dataset.Frequency)
		if err != nil || frequency.Duration() <= 0 {
			continue
		}
		step := frequency.Duration()
		if smallest == 0 || step < smallest {
			smallest, smallestGroup = step, dataset.Frequency
		}
		lastClosed := now.Truncate(step).Add(-step)
		for _, copy := range dataset.Copies {
			if selected, ok := dataset.SelectCopy(lastClosed); ok && copy.From < selected.From {
				continue
			}
			for _, subject := range copy.Subjects {
				name, ok := m.source.Stream(subscribeSymbol(plan, subject.ID), frequency)
				if !ok {
					continue
				}
				if seen[dataset.Frequency] == nil {
					seen[dataset.Frequency] = map[string]struct{}{}
				}
				seen[dataset.Frequency][name] = struct{}{}
			}
		}
	}
	for group, streams := range seen {
		for name := range streams {
			result[group] = append(result[group], name)
		}
		sort.Strings(result[group])
	}
	if smallestGroup != "" && len(result[smallestGroup]) > 0 {
		result[smallestGroup] = append(result[smallestGroup], m.source.StatusStreams()...)
	}
	return result
}

// MarketStatus 是一个计划项的连接状态，Market 是它的市场键。
type MarketStatus struct {
	Market string
	Conns  []ConnStatus
}

// Status 返回各计划项的连接状态（按项名排序）。
func (r *Runtime) Status() []MarketStatus {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.markets))
	for name := range r.markets {
		names = append(names, name)
	}
	sort.Strings(names)
	result := make([]MarketStatus, 0, len(names))
	for _, name := range names {
		result = append(result, MarketStatus{Market: r.markets[name].market.Key(), Conns: r.markets[name].manager.Status()})
	}
	return result
}

// Ready 判断全部市场的连接都已订阅完成。
func (r *Runtime) Ready() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, market := range r.markets {
		if !market.manager.Ready() {
			return false
		}
	}
	return true
}
