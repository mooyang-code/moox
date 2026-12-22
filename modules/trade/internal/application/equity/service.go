package equity

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/application/exposure"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/fundsettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/tradingaccount"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/telemetry"
	"gorm.io/gorm"
	"trpc.group/trpc-go/trpc-go/log"
)

// ErrMemberValuationFailed 表示组合结构变更期间某成员受管资产行情暂不可用，无法精确计算结构性现金流。
var ErrMemberValuationFailed = errors.New("成员受管资产估值失败")

// DisplayQuoteMaxAge 是展示口径（组合列表与详情、持仓集中度、资产日报）能接受的报价缓存的最长时间。
// 和持仓页“是否到位”取同一个量级：页面要的是一个能看的数，缓存里的价够用，不值得为它向交易所发请求。
// 展示用的 Service 把 SourceMaxAge 也设成它，余额快照与报价的有效期才对得上。
const DisplayQuoteMaxAge = 5 * time.Minute

// ErrLogicalEquityIncomplete 表示组合受管权益现在算不出来：没有启用成员，或有成员还没同步出有效权益；
// 换算目标与净值曲线采样这两个口径还要求成员已启用、已就绪且余额快照未过期。
// 换算目标据此拒绝，采样据此跳过不写，展示据此不显示占比，都不退回不完整的权益。
var ErrLogicalEquityIncomplete = errors.New("组合受管权益暂时算不出来")

type memberValuationError struct {
	label string
	cause error
}

func (e *memberValuationError) Error() string {
	return fmt.Sprintf("成员 %s 的受管现货暂时无法估值，请先让该账户恢复同步就绪后再试", e.label)
}

func (e *memberValuationError) Unwrap() []error {
	return []error{ErrMemberValuationFailed, e.cause}
}

type Service struct {
	Store    *store.Store
	Adapters interface {
		Adapter(string) (execution.ExecutionAdapter, error)
	}
	Now          func() time.Time
	SourceMaxAge time.Duration
	// Exchanges 提供场所的交易时段：A 股时段外报价按收盘价判断新鲜度；为空时全天按时段内处理。
	Exchanges execution.ExchangeCatalog

	// missingSettlementWarned 记录缺结算币明细告警的时间（执行账户 -> 毫秒），同一个账户一小时只告警一次。
	// degradedWarned 记录受管资产估值降级告警的时间（执行账户 + 资产 -> 毫秒），同样一小时一次。
	// lastPrices 是受管现货最近一次取到的新鲜报价和取价时间（执行账户 + 资产 -> 价格），取不到价时在保留时间内用它估值。
	warnMu                  sync.Mutex
	missingSettlementWarned map[string]int64
	degradedWarned          map[string]int64
	lastPrices              map[string]execution.LastPrice
}

func (s *Service) ListSampleAccounts(ctx context.Context) ([]string, error) {
	if s == nil || s.Store == nil {
		return nil, fmt.Errorf("equity: store is not configured")
	}
	accounts, err := s.Store.ListAllTradingAccounts(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(accounts))
	for _, account := range accounts {
		if account.Status == "ENABLED" && account.Ready {
			ids = append(ids, account.TradingAccountID)
		}
	}
	return ids, nil
}

func (s *Service) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

func (s *Service) sourceMaxAge() time.Duration {
	if s != nil && s.SourceMaxAge > 0 {
		return s.SourceMaxAge
	}
	// 完整同步间隔默认 30s、权益采样每 20s：有效期必须覆盖“同步间隔 + 采样间隔”并留出执行余量，
	// 否则健康账户会在两次采样之间出现策略目标因权益过期而无法转换的固定空档。
	return 90 * time.Second
}

// confirmedSnapshot 把余额快照的新鲜度来源换成“最近一次被确认的完整余额同步”的时间：
// 交易所给的余额时间（如 Binance 的资产 updateTime）是最后变更时间，余额长期不变时会很旧，
// 但完整同步持续成功就说明余额仍然准确。LastSyncAt 只在被采用且覆盖待确认水位的快照上推进。
func confirmedSnapshot(account store.TradingAccountRecord) store.TradingAccountSnapshot {
	snapshot := account.Snapshot
	if account.LastSyncAt > snapshot.ExchangeUpdatedAt {
		snapshot.ExchangeUpdatedAt = account.LastSyncAt
	}
	return snapshot
}

func (s *Service) sourceFresh(sourceMillis int64) bool {
	if sourceMillis <= 0 {
		return false
	}
	age := s.now().Sub(time.UnixMilli(sourceMillis).UTC())
	return age <= s.sourceMaxAge() && age >= -s.sourceMaxAge()
}

// quoteFresh 是报价时间的新鲜度判断：时段内同 sourceFresh；A 股时段外用收盘价（execution.QuoteFresh）。
// 只用于报价；余额、持仓的同步时间仍按 sourceFresh（夜里同步一直失败不能算新鲜）。
func (s *Service) quoteFresh(account store.TradingAccountRecord) func(time.Time) bool {
	return func(at time.Time) bool {
		return execution.QuoteFresh(s.Exchanges, account.Exchange, at, s.now(), s.sourceMaxAge())
	}
}

func MinuteBucket(at time.Time) int64 { return at.UTC().Truncate(time.Minute).UnixMilli() }

// LogicalAccountEquity 是组合受管权益在**展示**场景（持仓集中度占比、资产日报）的入口：
// 调唯一的组合权益算法，但不要求输入新鲜——某成员一时取不到价就沿用它最后确认快照里的权益，
// 只有成员还没同步出有效权益时才返回 ErrLogicalEquityIncomplete（区分“还没同步”和“权益为零”）。
// 页面与日报要的是一个能看的数，交易所抖一下不该让整屏权益变成“暂无”；要拿它去换算下单量的走 ResolveLogicalAccountEquity。
func (s *Service) LogicalAccountEquity(ctx context.Context, spaceID, logicalAccountID string) (LogicalValuation, error) {
	if s == nil || s.Store == nil {
		return LogicalValuation{}, fmt.Errorf("equity: store is not configured")
	}
	// 展示口径只读已有的报价缓存，不向交易所发请求：组合列表和详情页每 5 秒刷一次，
	// 不能为一次页面刷新占交易所的限频额度（和持仓页的“是否到位”同一个做法）。缓存里没有就按取不到价降级。
	ctx = exchange.WithCachedQuotes(ctx, DisplayQuoteMaxAge)
	logical, err := s.Store.GetLogicalAccount(ctx, spaceID, logicalAccountID)
	if err != nil {
		return LogicalValuation{}, err
	}
	valuation, _, err := s.logicalAccountEquity(ctx, logical, true)
	return valuation, err
}

// logicalAccountEquity 是组合受管权益的唯一算法本体：按库里当前的启用成员与资金设置，逐个成员用统一公式重算权益后求和，
// 再加一次组合层的保证金币固定值（保证金币是组合层的数，不在每个成员里各加一遍）。
// 另外返回这次求和用到的启用成员（供采样复核用）。allowDegradedFallback 区分两种调用口径：
//
//	false（换算目标、净值曲线采样）：要求每个启用成员都已启用、已就绪、完成过首次同步，余额快照未过期，
//	  取价失败直接报错——宁可不给数，也不拿一个不准的权益去换算下单量或写进曲线。
//	true（展示）：不要求新鲜，取价失败时沿用成员最后确认快照里的权益。
func (s *Service) logicalAccountEquity(
	ctx context.Context,
	logical store.LogicalAccountRecord,
	allowDegradedFallback bool,
) (LogicalValuation, []string, error) {
	// 停用成员不可执行，不能为组合提供资金，一律不计入。
	members, err := s.Store.ListLogicalAccountMembers(ctx, logical.SpaceID, logical.LogicalAccountID, false)
	if err != nil {
		return LogicalValuation{}, nil, err
	}
	if len(members) == 0 {
		return LogicalValuation{}, nil, fmt.Errorf("%w：组合 %s 没有启用的成员", ErrLogicalEquityIncomplete, logical.LogicalAccountID)
	}
	settings, err := s.Store.ResolveFundSettings(logical)
	if err != nil {
		return LogicalValuation{}, nil, err
	}
	memberIDs := sortedMemberIDs(members)
	accounts, priceCaches, err := s.freezeMembers(ctx, memberIDs)
	if err != nil {
		return LogicalValuation{}, nil, err
	}
	for _, accountID := range memberIDs {
		account := accounts[accountID]
		if allowDegradedFallback {
			// 展示口径：降级要沿用快照里的权益，成员从未同步出有效权益时沿用不了，总权益就是不完整的。
			if _, parseErr := shared.ParseDecimal(strings.TrimSpace(account.Snapshot.Equity)); parseErr != nil {
				return LogicalValuation{}, nil, fmt.Errorf("%w：成员 %s 尚未同步出有效权益", ErrLogicalEquityIncomplete, accountLabelOrID(account))
			}
			continue
		}
		if account.Status != string(exchange.AccountStatusEnabled) || !account.Ready {
			return LogicalValuation{}, nil, fmt.Errorf("%w：成员 %s 未启用或未就绪", ErrLogicalEquityIncomplete, accountLabelOrID(account))
		}
		if confirmedSnapshot(account).ExchangeUpdatedAt <= 0 {
			return LogicalValuation{}, nil, fmt.Errorf("%w：成员 %s 尚未完成首次同步", ErrLogicalEquityIncomplete, accountLabelOrID(account))
		}
	}
	valuation, err := s.sumMembers(ctx, logical.SpaceID, logical.LogicalAccountID, memberIDs, settings, accounts, priceCaches, allowDegradedFallback)
	if err != nil {
		return LogicalValuation{}, nil, err
	}
	// 新鲜度取最旧的输入：有一个成员的余额快照过期，整个组合的权益就不能拿去换算或写进曲线。
	if !allowDegradedFallback && !s.sourceFresh(valuation.SourceTime) {
		return LogicalValuation{}, nil, fmt.Errorf("%w：成员余额快照已过期", ErrLogicalEquityIncomplete)
	}
	return valuation, memberIDs, nil
}

// ResolveLogicalAccountEquity 是策略目标换算的权益入口：调同一个组合权益算法，并要求所有输入都新鲜，
// 还要求权益为正——账户里只有不受管的币、没有结算资产时权益为 0，要先准备结算资产。
func (s *Service) ResolveLogicalAccountEquity(ctx context.Context, spaceID, logicalAccountID string) (shared.Decimal, int64, error) {
	if s == nil || s.Store == nil {
		return shared.Zero(), 0, fmt.Errorf("equity: store is not configured")
	}
	logical, err := s.Store.GetLogicalAccount(ctx, spaceID, logicalAccountID)
	if err != nil {
		return shared.Zero(), 0, err
	}
	valuation, _, err := s.logicalAccountEquity(ctx, logical, false)
	if err != nil {
		return shared.Zero(), 0, err
	}
	if valuation.Equity.Cmp(shared.Zero()) <= 0 {
		return shared.Zero(), valuation.SourceTime, fmt.Errorf("equity: 组合账户权益为 0，请先准备结算资产")
	}
	return valuation.Equity, valuation.SourceTime, nil
}

// SampleAccount 为执行账户所属的组合写一个分钟净值点。执行账户不在任何组合里时什么都不做。
func (s *Service) SampleAccount(ctx context.Context, accountID string) error {
	if s == nil || s.Store == nil {
		return fmt.Errorf("equity: store is not configured")
	}
	account, err := s.Store.GetTradingAccountByID(ctx, accountID)
	if err != nil {
		return err
	}
	logical, _, err := s.Store.FindLogicalAccountByTradingAccount(ctx, account.SpaceID, accountID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.sampleLogicalAccount(ctx, logical)
}

// shouldWarnMissingSettlement 限频：同一个账户一小时只告警一次（权益采样每 20 秒一次，不能刷屏）。
func (s *Service) shouldWarnMissingSettlement(accountID string) bool {
	s.warnMu.Lock()
	defer s.warnMu.Unlock()
	if s.missingSettlementWarned == nil {
		s.missingSettlementWarned = make(map[string]int64)
	}
	return s.hourlyLocked(s.missingSettlementWarned, accountID)
}

// hourlyLocked 在 warnMu 内判断某个键这一小时是否已经告警过，没有就记下现在。
func (s *Service) hourlyLocked(seen map[string]int64, key string) bool {
	now := s.now().UnixMilli()
	if last, ok := seen[key]; ok && now-last < int64(time.Hour/time.Millisecond) {
		return false
	}
	seen[key] = now
	return true
}

func priceKey(accountID, asset string) string { return accountID + "\x00" + strings.ToUpper(asset) }

func (s *Service) rememberPrice(accountID, asset string, price shared.Decimal, at time.Time) {
	s.warnMu.Lock()
	defer s.warnMu.Unlock()
	if s.lastPrices == nil {
		s.lastPrices = make(map[string]execution.LastPrice)
	}
	s.lastPrices[priceKey(accountID, asset)] = execution.LastPrice{Price: price, At: at}
}

func (s *Service) lastPrice(accountID, asset string) execution.LastPrice {
	s.warnMu.Lock()
	defer s.warnMu.Unlock()
	return s.lastPrices[priceKey(accountID, asset)]
}

// noteDegraded 记一条估值降级的关注项并限频写日志。关注项标签只带账户和资产，不带数量和价格（带变化的数字会让指标序列不断增长）。
// 暂时取价失败、用最后已知价顶上的（value.Transient）只写日志。
// 展示口径只读报价缓存，缓存里没有价是设计内的常态（cause 是 exchange.ErrQuoteNotCached），既不记关注项也不写日志。
func (s *Service) noteDegraded(
	ctx context.Context,
	account store.TradingAccountRecord,
	asset, reason string,
	value execution.DegradedValue,
	cause error,
) {
	if errors.Is(cause, exchange.ErrQuoteNotCached) {
		return
	}
	how := value.How
	if !value.Transient {
		telemetry.Note(telemetry.AttentionValuationDegraded, account.Name+"："+strings.ToUpper(asset)+" 取不到价，权益"+how, s.now())
	}
	s.warnMu.Lock()
	if s.degradedWarned == nil {
		s.degradedWarned = make(map[string]int64)
	}
	warn := s.hourlyLocked(s.degradedWarned, priceKey(account.TradingAccountID, asset))
	s.warnMu.Unlock()
	if warn {
		log.WarnContextf(ctx, "交易关注项：执行账户 %s 的受管资产 %s %s，权益里这部分%s，不阻断采样", account.TradingAccountID, asset, reason, how)
	}
}

// fundSettings 读取执行账户所属组合的资金设置；不在任何组合里时取默认值。
func (s *Service) fundSettings(ctx context.Context, account store.TradingAccountRecord) (fundsettings.Settings, error) {
	logical, _, err := s.Store.FindLogicalAccountByTradingAccount(ctx, account.SpaceID, account.TradingAccountID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		settings, _, _ := fundsettings.ParseLenient("")
		return settings, nil
	}
	if err != nil {
		return fundsettings.Settings{}, err
	}
	// 与执行器同一个读取入口（宽松解析）：设置里个别数值坏了不让权益采样中断。
	return s.Store.ResolveFundSettings(logical)
}

// ValueEquity 按统一公式算执行账户快照的权益，给账户同步写库用：不做新鲜度检查（币安现货余额的时间是最后变更时间，
// 可能很旧），只返回权益，快照的时间和可用资金由同步自己决定。prices 为空时按执行账户取适配器。
func (s *Service) ValueEquity(ctx context.Context, account store.TradingAccountRecord, snapshot store.TradingAccountSnapshot, prices execution.ReferencePriceSource) (string, error) {
	if s == nil || s.Store == nil {
		return "", fmt.Errorf("equity: store is not configured")
	}
	valued, err := s.unifiedSnapshot(ctx, account, snapshot, prices)
	if err != nil {
		return "", err
	}
	return valued.Equity, nil
}

// LogicalValuation 描述在给定启用成员集合与资金设置下的组合受管权益估值（在数据库事务外完成）。
// SourceTime 是最旧的那个输入的时间（成员余额快照、受管现货报价），没有启用成员时为 0。
type LogicalValuation struct {
	Equity         shared.Decimal
	AvailableFunds shared.Decimal
	UsedMargin     shared.Decimal
	UnrealizedPnL  *shared.Decimal
	SourceTime     int64
	// Degraded 表示这次估值里有持仓取不到价、按 0 或最近一笔成交价计。
	Degraded bool
}

// ChangeValuationRequest 描述一次结构性变更（成员变更或资金设置变更）前后的成对估值参数。
// Before 与 After 共享同一份冻结的成员快照与同一轮报价缓存，避免并发同步或行情抖动串入现金流。
type ChangeValuationRequest struct {
	SpaceID               string
	LogicalAccountID      string
	BeforeMemberIDs       []string
	BeforeSettings        fundsettings.Settings
	AfterMemberIDs        []string
	AfterSettings         fundsettings.Settings
	AllowDegradedFallback bool
}

// EvaluateLogicalAccountChange 在单次调用内冻结所有涉及成员的余额快照与现货报价，分别算出变更前与变更后的组合受管权益。
func (s *Service) EvaluateLogicalAccountChange(
	ctx context.Context,
	req ChangeValuationRequest,
) (LogicalValuation, LogicalValuation, error) {
	if s == nil || s.Store == nil {
		return LogicalValuation{}, LogicalValuation{}, fmt.Errorf("equity: store is not configured")
	}
	beforeIDs := dedupeIDs(req.BeforeMemberIDs)
	afterIDs := dedupeIDs(req.AfterMemberIDs)
	accounts, priceCaches, err := s.freezeMembers(ctx, dedupeIDs(append(append([]string(nil), beforeIDs...), afterIDs...)))
	if err != nil {
		return LogicalValuation{}, LogicalValuation{}, err
	}
	before, err := s.sumMembers(ctx, req.SpaceID, req.LogicalAccountID, beforeIDs, req.BeforeSettings, accounts, priceCaches, req.AllowDegradedFallback)
	if err != nil {
		return LogicalValuation{}, LogicalValuation{}, err
	}
	after, err := s.sumMembers(ctx, req.SpaceID, req.LogicalAccountID, afterIDs, req.AfterSettings, accounts, priceCaches, req.AllowDegradedFallback)
	if err != nil {
		return LogicalValuation{}, LogicalValuation{}, err
	}
	return before, after, nil
}

// freezeMembers 一次性读出这些执行账户的记录，并给每个账户建一轮报价缓存：
// 同一次计算里前后两种成员集合、各个成员共享同一份余额快照与同一轮报价，不让并发同步或行情抖动串进结果。
func (s *Service) freezeMembers(
	ctx context.Context,
	accountIDs []string,
) (map[string]store.TradingAccountRecord, map[string]*cachedPriceSource, error) {
	accounts := make(map[string]store.TradingAccountRecord, len(accountIDs))
	priceCaches := make(map[string]*cachedPriceSource, len(accountIDs))
	for _, accountID := range accountIDs {
		account, err := s.Store.GetTradingAccountByID(ctx, accountID)
		if err != nil {
			return nil, nil, err
		}
		accounts[accountID] = account
		if s.Adapters != nil {
			if adapter, adapterErr := s.Adapters.Adapter(accountID); adapterErr == nil && adapter != nil {
				priceCaches[accountID] = &cachedPriceSource{inner: adapter}
			}
		}
	}
	return accounts, priceCaches, nil
}

// sumMembers 是组合受管权益的求和本体：成员逐个按统一公式重算权益后相加，再加一次组合层的保证金币固定值。
// allowDegradedFallback 为真时（展示，以及移除成员、停用成员这类必须做成的变更）某成员估值失败就沿用它最后确认的
// 快照权益，否则直接报错。调用方负责新鲜度要求：严格口径（logicalAccountEquity(..., false)，也就是
// ResolveLogicalAccountEquity 与净值曲线采样）要求全部新鲜，展示与结构变更估值只要求算得出来。
func (s *Service) sumMembers(
	ctx context.Context,
	spaceID string,
	logicalAccountID string,
	memberIDs []string,
	settings fundsettings.Settings,
	accounts map[string]store.TradingAccountRecord,
	priceCaches map[string]*cachedPriceSource,
	allowDegradedFallback bool,
) (LogicalValuation, error) {
	if len(memberIDs) == 0 {
		return LogicalValuation{
			Equity:         shared.Zero(),
			AvailableFunds: shared.Zero(),
			UsedMargin:     shared.Zero(),
		}, nil
	}

	equitySum := shared.Zero()
	availableSum := shared.Zero()
	usedSum := shared.Zero()
	unrealizedSum := shared.Zero()
	allPnl := true
	degraded := false
	var sourceTime int64

	for _, accountID := range memberIDs {
		account := accounts[accountID]
		snap := confirmedSnapshot(account)
		managed, managedErr := s.Store.ManagedAssetsForLogical(ctx, spaceID, logicalAccountID, accountID, settings)
		if managedErr != nil {
			return LogicalValuation{}, managedErr
		}
		var prices execution.ReferencePriceSource
		if cached := priceCaches[accountID]; cached != nil {
			prices = cached
		}
		valued, estimated, valueErr := s.unifiedSnapshotCore(ctx, account, snap, settings, managed, prices)
		if valueErr != nil {
			if !allowDegradedFallback {
				// 只读缓存的查询（持仓页的“是否到位”）也走严格口径，报价不在缓存里一样是常态，不刷 WARN。
				if errors.Is(valueErr, exchange.ErrQuoteNotCached) {
					log.DebugContextf(ctx, "组合权益算不出来：组合 %s 成员 %s 的报价不在缓存里", logicalAccountID, accountID)
				} else {
					log.WarnContextf(ctx, "组合权益估值失败：组合 %s 成员 %s（%s）受管资产估值失败：%v", logicalAccountID, accountLabelOrID(account), accountID, valueErr)
				}
				return LogicalValuation{}, &memberValuationError{label: accountLabelOrID(account), cause: valueErr}
			}
			if _, parseErr := shared.ParseDecimal(strings.TrimSpace(snap.Equity)); parseErr == nil {
				// 报价不在缓存里是展示口径的设计内常态（页面每 5 秒刷一次，不向交易所发请求），不当关注项刷屏。
				if errors.Is(valueErr, exchange.ErrQuoteNotCached) {
					log.DebugContextf(ctx, "组合权益沿用快照：组合 %s 成员 %s 的报价不在缓存里", logicalAccountID, accountID)
				} else {
					log.WarnContextf(ctx, "组合权益估值降级：组合 %s 成员 %s 现货估值失败，沿用最后确认快照权益：%v", logicalAccountID, accountID, valueErr)
				}
				valued = snap
				// 沿用的是以前算出来的权益，这一分钟没有按现价估值
				estimated = true
			} else {
				// 快照尚无已确认权益（如 OKX/币安现货首次 ValueEquity 未成功，或停用/移除凭证失效账户）时绝不报错，
				// 改用快照内的结算币净额 + 稳定币余额 + 未实现盈亏计算退化估值。
				valued = s.degradedSnapshot(ctx, account, snap, settings, prices)
				estimated = true
				log.WarnContextf(ctx, "组合权益触发快照退化估值：组合 %s 成员 %s 现货估值失败且无已确认快照权益，按结算币净额、稳定币余额与未实现盈亏估算为 %s：%v",
					logicalAccountID, accountID, valued.Equity, valueErr)
			}
		}
		degraded = degraded || estimated
		equitySum = equitySum.Add(decimal(valued.Equity))
		availableSum = availableSum.Add(decimal(valued.AvailableFunds))
		usedSum = usedSum.Add(decimal(valued.UsedMargin))
		unrealizedSum = unrealizedSum.Add(decimal(valued.UnrealizedPnL))
		if strings.TrimSpace(valued.UnrealizedPnL) == "" {
			allPnl = false
		}
		if valued.ExchangeUpdatedAt > 0 && (sourceTime == 0 || valued.ExchangeUpdatedAt < sourceTime) {
			sourceTime = valued.ExchangeUpdatedAt
		}
	}

	// 保证金币的配置值是组合层的数，在组合层只加一次。
	equitySum = equitySum.Add(settings.MarginCoinValue())
	out := LogicalValuation{
		Equity:         equitySum,
		AvailableFunds: availableSum,
		UsedMargin:     usedSum,
		SourceTime:     sourceTime,
		Degraded:       degraded,
	}
	if allPnl {
		pnl := unrealizedSum
		out.UnrealizedPnL = &pnl
	}
	return out, nil
}

type cachedPriceSource struct {
	inner execution.ReferencePriceSource
	cache map[exchange.SymbolKey]cachedQuoteResult
}

type cachedQuoteResult struct {
	quote exchange.ReferencePrice
	err   error
}

func (c *cachedPriceSource) PrefetchQuotes(ctx context.Context, keys []exchange.SymbolKey) error {
	if c.inner == nil || len(keys) == 0 {
		return nil
	}
	missing := make([]exchange.SymbolKey, 0, len(keys))
	for _, key := range keys {
		if _, ok := c.cache[key]; !ok {
			missing = append(missing, key)
		}
	}
	if len(missing) > 0 {
		execution.PrefetchQuotes(ctx, c.inner, missing)
	}
	return nil
}

func (c *cachedPriceSource) GetReferencePrice(ctx context.Context, key exchange.SymbolKey) (exchange.ReferencePrice, error) {
	if c.cache == nil {
		c.cache = make(map[exchange.SymbolKey]cachedQuoteResult)
	}
	if hit, ok := c.cache[key]; ok {
		return hit.quote, hit.err
	}
	q, err := c.inner.GetReferencePrice(ctx, key)
	c.cache[key] = cachedQuoteResult{quote: q, err: err}
	return q, err
}

func dedupeIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func accountLabelOrID(account store.TradingAccountRecord) string {
	if name := strings.TrimSpace(account.Name); name != "" {
		return name
	}
	return account.TradingAccountID
}

// unifiedSnapshot 是统一权益公式本身（按资金设置筛受管资产、取价、求和），不检查余额新鲜度。
func (s *Service) unifiedSnapshot(ctx context.Context, account store.TradingAccountRecord, snapshot store.TradingAccountSnapshot, prices execution.ReferencePriceSource) (store.TradingAccountSnapshot, error) {
	settings, err := s.fundSettings(ctx, account)
	if err != nil {
		return store.TradingAccountSnapshot{}, err
	}
	managed, err := s.Store.ManagedAssets(ctx, account.SpaceID, account.TradingAccountID)
	if err != nil {
		return store.TradingAccountSnapshot{}, err
	}
	valued, _, err := s.unifiedSnapshotCore(ctx, account, snapshot, settings, managed, prices)
	return valued, err
}

type snapshotBalanceSummary struct {
	settlementNet       shared.Decimal
	settlementAvailable shared.Decimal
	settlementSeen      bool
	stableValue         shared.Decimal
	held                []store.AssetBalance
}

// scanSnapshotBalances 按统一权益公式口径汇总快照里的结算币净额、稳定币折算值，并筛出需取价的受管现货持仓。
func (s *Service) scanSnapshotBalances(
	ctx context.Context,
	account store.TradingAccountRecord,
	snapshot store.TradingAccountSnapshot,
	settings fundsettings.Settings,
	managed map[string]struct{},
	prices execution.ReferencePriceSource,
) snapshotBalanceSummary {
	summary := snapshotBalanceSummary{
		settlementNet:       shared.Zero(),
		settlementAvailable: shared.Zero(),
		stableValue:         shared.Zero(),
	}
	settlement := account.SettlementAsset
	for _, balance := range snapshot.Balances {
		quantity := decimal(balance.Total).Sub(decimal(balance.Borrowed))
		if strings.EqualFold(balance.Asset, settlement) {
			summary.settlementNet = summary.settlementNet.Add(quantity)
			summary.settlementAvailable = summary.settlementAvailable.Add(decimal(balance.Available))
			summary.settlementSeen = true
			continue
		}
		// 多稳定币保证金：除结算币外的稳定币按市价折成结算币计入权益，不然调平时权益会凭空少一块。
		if _, isStable := settings.StablecoinTargets[strings.ToUpper(balance.Asset)]; isStable {
			if !quantity.IsZero() {
				summary.stableValue = summary.stableValue.Add(quantity.Mul(s.stablecoinPrice(ctx, account, balance.Asset, prices)))
			}
			continue
		}
		_, isManaged := managed[balance.Asset]
		if (isManaged || settings.IsArbitrageBase(balance.Asset)) && !quantity.IsZero() && account.IsSpotWallet(balance.Wallet) {
			balance.Total = quantity.String()
			summary.held = append(summary.held, balance)
		}
	}
	return summary
}

// degradedSnapshot 在 AllowDegradedFallback 开启且快照尚无已确认 Equity 时，
// 基于快照内的结算币净额 + 稳定币余额 + 未实现盈亏计算退化估值（跳过无法取价的受管现货），不返回错误。
func (s *Service) degradedSnapshot(
	ctx context.Context,
	account store.TradingAccountRecord,
	snapshot store.TradingAccountSnapshot,
	settings fundsettings.Settings,
	prices execution.ReferencePriceSource,
) store.TradingAccountSnapshot {
	summary := s.scanSnapshotBalances(ctx, account, snapshot, settings, nil, prices)
	equity := tradingaccount.ComputeAccountEquity(tradingaccount.AccountEquityInput{
		SettlementNet: summary.settlementNet,
		UnrealizedPnL: decimal(snapshot.UnrealizedPnL),
		StableValue:   summary.stableValue,
	})
	snapshot.Equity = equity.String()
	if !account.HasPositionMarket() {
		snapshot.AvailableFunds = summary.settlementAvailable.String()
	}
	return snapshot
}

func (s *Service) unifiedSnapshotCore(
	ctx context.Context,
	account store.TradingAccountRecord,
	snapshot store.TradingAccountSnapshot,
	settings fundsettings.Settings,
	managed map[string]struct{},
	prices execution.ReferencePriceSource,
) (store.TradingAccountSnapshot, bool, error) {
	settlement := account.SettlementAsset
	unrealized := decimal(snapshot.UnrealizedPnL)
	summary := s.scanSnapshotBalances(ctx, account, snapshot, settings, managed, prices)
	if !summary.settlementSeen {
		// 快照里没有结算币明细时，不能退回交易所给的总权益（它含未实现盈亏和其他币，会重复计入）：结算资产净额按 0 处理并告警。
		if s.shouldWarnMissingSettlement(account.TradingAccountID) {
			log.WarnContextf(ctx, "交易关注项：执行账户 %s 的余额快照里没有结算币 %s 的明细，权益里的结算资产净额按 0 计", account.TradingAccountID, settlement)
		}
	}
	// 保证金币的配置值是组合层的数，在组合层只加一次，不在每个成员里各加一遍。
	heldValues := shared.Zero()
	degraded := false
	if len(summary.held) > 0 {
		if prices == nil {
			if s.Adapters == nil {
				return store.TradingAccountSnapshot{}, false, fmt.Errorf("equity: spot quote adapter is not configured")
			}
			adapter, err := s.Adapters.Adapter(account.TradingAccountID)
			if err != nil {
				return store.TradingAccountSnapshot{}, false, err
			}
			prices = adapter
		}
		instruments, err := s.Store.ListInstrumentsForAccount(ctx, account.TradingAccountID)
		if err != nil {
			return store.TradingAccountSnapshot{}, false, err
		}
		// 资产卖哪个标的（也就是按哪个标的的报价估值）与执行器、清仓同一份口径：只有现货标的给持有的币估值，
		// 同名的合约标的有自己的报价，不能顶替现货价。
		index := exposure.Index(instruments, settlement)
		inSession := execution.InSession(s.Exchanges, account.Exchange, s.now())
		keys := make([]exchange.SymbolKey, 0, len(summary.held))
		for _, balance := range summary.held {
			if instrument, ok := index.Spot(balance.Asset); ok {
				keys = append(keys, exchange.NewSymbolKey(instrument.MarketType, instrument.ExchangeSymbol))
			}
		}
		execution.PrefetchQuotes(ctx, prices, keys)
		for _, balance := range summary.held {
			price, quoteTime, estimated, err := s.heldPrice(ctx, prices, account, index, balance.Asset)
			if err != nil {
				return store.TradingAccountSnapshot{}, false, err
			}
			degraded = degraded || estimated
			heldValues = heldValues.Add(decimal(balance.Total).Mul(price))
			// 新鲜度取决于最旧的输入：新报价不能让旧余额看起来是最新的。降级估值（quoteTime 为 0）不参与，
			// 否则一个下架零头会让整个组合的权益一直判为过期。时段外（A 股夜里、午休、周末）有效的收盘价也不参与：
			// 它本来就早于余额同步时间，拉低后整个组合的权益会判为过期，账户整夜未就绪。
			if quoteTime > 0 && inSession && (snapshot.ExchangeUpdatedAt <= 0 || quoteTime < snapshot.ExchangeUpdatedAt) {
				snapshot.ExchangeUpdatedAt = quoteTime
			}
		}
	}
	equity := tradingaccount.ComputeAccountEquity(tradingaccount.AccountEquityInput{
		SettlementNet: summary.settlementNet,
		UnrealizedPnL: unrealized,
		StableValue:   summary.stableValue,
		HeldValues:    heldValues,
	})
	snapshot.Equity = equity.String()
	if !account.HasPositionMarket() {
		snapshot.AvailableFunds = summary.settlementAvailable.String()
	}
	return snapshot, degraded, nil
}

// heldPrice 给一笔受管现货余额取估值价格，quoteTime 是报价时间（降级估值时为 0），estimated 表示价格不是市价。
//
// 取不到新鲜报价时按 execution.DegradedPrice 的统一规则降级：不超龄的最后已知价；标的表里没有、在下架名单里、
// 交易所确认不存在的按 0 计；其余不在交易状态的退回最近一笔成交价；标的仍在交易只是暂时取价失败的照旧报错。
// 降级估值不拉低权益的来源时间：一个下架零头不能让整个组合的权益一直判为过期；最后已知价超过保留时间（SourceMaxAge）就不再使用。
func (s *Service) heldPrice(
	ctx context.Context,
	prices execution.ReferencePriceSource,
	account store.TradingAccountRecord,
	index exposure.Instruments,
	asset string,
) (shared.Decimal, int64, bool, error) {
	instrument, found := index.Spot(asset)
	if !found {
		return s.degradedPrice(ctx, account, asset, nil, execution.ValuationMissingInstrument,
			fmt.Errorf("没有 %s/%s 现货标的", asset, account.SettlementAsset))
	}
	if instrument.Status == exchange.StatusDelisted {
		return s.degradedPrice(ctx, account, asset, &instrument, execution.ValuationInstrumentGone,
			fmt.Errorf("所在标的 %s 已确认下架", instrument.ExchangeSymbol))
	}
	if instrument.Status != "" && !exchange.StatusTradable(instrument.Status) {
		return s.degradedPrice(ctx, account, asset, &instrument, execution.ValuationNotTrading,
			fmt.Errorf("所在标的 %s 状态为 %s", instrument.ExchangeSymbol, instrument.Status))
	}
	symbol := instrument.ExchangeSymbol
	quote, quoteErr := prices.GetReferencePrice(ctx, exchange.NewSymbolKey(instrument.MarketType, symbol))
	if quoteErr == nil && !s.quoteFresh(account)(quote.UpdatedAt) {
		quoteErr = fmt.Errorf("equity: stale Spot quote for %s", symbol)
	}
	if quoteErr == nil && quote.Price.Cmp(shared.Zero()) <= 0 {
		quoteErr = fmt.Errorf("equity: empty Spot quote for %s", symbol)
	}
	if quoteErr != nil {
		failure := execution.ValuationQuoteFailed
		if exchange.IsInstrumentNotFound(quoteErr) {
			failure = execution.ValuationInstrumentGone
		}
		return s.degradedPrice(ctx, account, asset, &instrument, failure, quoteErr)
	}
	s.rememberPrice(account.TradingAccountID, asset, quote.Price, quote.UpdatedAt)
	return quote.Price, quote.UpdatedAt.UnixMilli(), false, nil
}

// degradedPrice 按统一规则给取不到新鲜报价的受管现货定价，用上降级估值时记关注项。标的已经不可交易（状态不是 TRADING）
// 又在下架名单里时按“下架”处理（可以按 0 计）；仍在交易、只是这次取价失败的，在名单里也照旧报错（valuation.go 第 4 条）。
func (s *Service) degradedPrice(
	ctx context.Context,
	account store.TradingAccountRecord,
	asset string,
	instrument *store.InstrumentRecord,
	failure execution.ValuationFailure,
	cause error,
) (shared.Decimal, int64, bool, error) {
	reason := degradeReason(cause)
	if instrument != nil && failure == execution.ValuationNotTrading {
		blocked, err := s.Store.LoadBlockedSet(ctx)
		if err != nil {
			return shared.Zero(), 0, false, err
		}
		if blocked.ContainsInstrument(account, *instrument) {
			failure, reason = execution.ValuationDelisted, "所在标的 "+instrument.ExchangeSymbol+" 在下架名单里"
		}
	}
	var lastFill execution.LastFillPrice
	if instrument != nil {
		lastFill = func(ctx context.Context) (shared.Decimal, bool, error) {
			return latestFillPrice(ctx, s.Store, account, *instrument)
		}
	}
	value, err := execution.DegradedPrice(ctx, failure, s.lastPrice(account.TradingAccountID, asset), s.quoteFresh(account), lastFill, cause)
	if err != nil {
		return shared.Zero(), 0, false, err
	}
	s.noteDegraded(ctx, account, asset, reason, value, cause)
	return value.Price, 0, value.Estimated, nil
}

// degradeReason 是写进日志的取不到价的原因：交易所错误只给类别和错误码（原文可能带请求串），本地的原因原样给出。
func degradeReason(err error) string {
	var typed *exchange.Error
	if errors.As(err, &typed) {
		if exchange.IsInstrumentNotFound(err) {
			return "交易所确认标的不存在"
		}
		return "取价失败：" + exchange.FailureSummary(err)
	}
	return err.Error()
}

// latestFillPrice 取这个标的在本账户最近一笔成交的价格（标的汇总里记的，订单与成交清理后仍在）。
func latestFillPrice(ctx context.Context, summaries interface {
	GetInstrumentSummary(context.Context, string, string, exchange.SymbolKey) (store.InstrumentSummaryRecord, bool, error)
}, account store.TradingAccountRecord, instrument store.InstrumentRecord) (shared.Decimal, bool, error) {
	summary, found, err := summaries.GetInstrumentSummary(ctx, account.SpaceID, account.TradingAccountID,
		exchange.NewSymbolKey(exchange.MarketType(instrument.MarketType), instrument.ExchangeSymbol))
	if err != nil || !found || summary.LastPrice.IsZero() {
		return shared.Zero(), false, err
	}
	return summary.LastPrice, true, nil
}

// stablecoinPrice 返回稳定币折成结算币的价格：取它对结算币的现货标的参考价；
// 没有标的、取不到报价时按 1 计（稳定币锚定结算币，估值不能因为一时没有报价就中断权益采样）。
// prices 非空时直接用它取价（同步路径传入读快照的适配器，不再经 Manager 取适配器）。
func (s *Service) stablecoinPrice(ctx context.Context, account store.TradingAccountRecord, asset string, prices execution.ReferencePriceSource) shared.Decimal {
	one := shared.MustDecimal("1")
	if prices == nil && s.Adapters == nil {
		return one
	}
	instruments, err := s.Store.ListInstrumentsForAccount(ctx, account.TradingAccountID)
	if err != nil {
		return one
	}
	// 稳定币折价读哪个标的与估值、清仓同一份口径。
	instrument, found := exposure.Index(instruments, account.SettlementAsset).Spot(asset)
	if !found {
		return one
	}
	if prices == nil {
		adapter, adapterErr := s.Adapters.Adapter(account.TradingAccountID)
		if adapterErr != nil {
			return one
		}
		prices = adapter
	}
	quote, quoteErr := prices.GetReferencePrice(ctx, exchange.NewSymbolKey(instrument.MarketType, instrument.ExchangeSymbol))
	if quoteErr != nil || quote.Price.Cmp(shared.Zero()) <= 0 || !s.sourceFresh(quote.UpdatedAt.UnixMilli()) {
		return one
	}
	return quote.Price
}

// sampleLogicalAccount 把组合当前的受管权益写成这一分钟的净值点。算不出来（没有启用成员、成员未就绪或余额快照过期）
// 时不写：净值曲线上宁可留空，也不写不完整的点。
func (s *Service) sampleLogicalAccount(ctx context.Context, logical store.LogicalAccountRecord) error {
	// 曲线是一条时间序列：输入不新鲜时这一分钟没有可信的权益，跳过不写，不往新桶里塞旧数。
	valuation, memberIDs, err := s.logicalAccountEquity(ctx, logical, false)
	if errors.Is(err, ErrLogicalEquityIncomplete) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("equity: logical account %s: %w", logical.LogicalAccountID, err)
	}
	var pnl *string
	if valuation.UnrealizedPnL != nil {
		value := valuation.UnrealizedPnL.String()
		pnl = &value
	}
	point := store.EquityPointRecord{
		SpaceID: logical.SpaceID, LogicalAccountID: logical.LogicalAccountID, BucketTime: MinuteBucket(s.now()),
		Equity: valuation.Equity.String(), AvailableFunds: valuation.AvailableFunds.String(),
		UsedMargin: valuation.UsedMargin.String(), UnrealizedPnL: pnl, SourceTime: valuation.SourceTime,
		Degraded: valuation.Degraded,
	}
	return s.Store.Transaction(ctx, func(tx *store.Tx) error {
		// 事务内复核启用成员与资金设置没在取价期间变过：变更自己已经把这一分钟桶刷成了变更后的权益，
		// 旧口径的采样不能覆盖回去（同桶里现金流与权益必须对得上，否则净值会留下一个假跳变）。
		currentLogical, getErr := tx.GetLogicalAccount(logical.SpaceID, logical.LogicalAccountID)
		if getErr != nil {
			if errors.Is(getErr, gorm.ErrRecordNotFound) {
				return nil
			}
			return getErr
		}
		if currentLogical.FundSettingsJSON != logical.FundSettingsJSON {
			return nil
		}
		currentMembers, listErr := tx.ListLogicalAccountMembers(logical.SpaceID, logical.LogicalAccountID, false)
		if listErr != nil {
			return listErr
		}
		if !slices.Equal(sortedMemberIDs(currentMembers), memberIDs) {
			return nil
		}
		return tx.UpsertLogicalAccountEquityPoint(point)
	})
}

func sortedMemberIDs(members []store.LogicalAccountMemberRecord) []string {
	ids := make([]string, 0, len(members))
	for _, m := range members {
		ids = append(ids, m.TradingAccountID)
	}
	slices.Sort(ids)
	return ids
}

func decimal(raw string) shared.Decimal {
	value, err := shared.ParseDecimal(raw)
	if err != nil {
		return shared.Zero()
	}
	return value
}
