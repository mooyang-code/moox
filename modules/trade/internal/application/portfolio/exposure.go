package portfolio

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	performanceapp "github.com/mooyang-code/moox/modules/trade/internal/application/performance"
	"github.com/mooyang-code/moox/modules/trade/internal/application/position"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/fundsettings"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

// CrossAccountExposureQuery 是跨组合净敞口查询入参（Environment 与 TagID 二选一）。
type CrossAccountExposureQuery struct {
	SpaceID         string
	Environment     string
	TagID           string
	SettlementAsset string
}

// AssetExposure 是单个基础标的跨组合汇总后的敞口数据。
type AssetExposure struct {
	Asset               string
	SignedQuantity      shared.Decimal
	NetNotional         shared.Decimal
	GrossNotional       shared.Decimal
	LongNotional        shared.Decimal
	ShortNotional       shared.Decimal
	LogicalAccountCount int32
	LogicalAccountIDs   []string
	EquityRatio         *shared.Decimal
	ExceedsThreshold    bool
	ValuationIncomplete bool
}

// CrossAccountExposureResult 是跨组合净敞口的完整查询结果。
type CrossAccountExposureResult struct {
	SpaceID                string
	Environment            string
	SettlementAsset        string
	LogicalAccountCount    int32
	TotalEquity            shared.Decimal
	TotalEquityIncomplete  bool
	ConcentrationThreshold float64
	Items                  []AssetExposure
}

type resolvedPortfolioScope struct {
	logicals    []store.LogicalAccountRecord
	logicalByID map[string]store.LogicalAccountRecord
	logicalIDs  []string
	environment string
	settlement  string
}

type managedPositionLeg struct {
	logical        store.LogicalAccountRecord
	tradingAccount store.TradingAccountRecord
	hasTradingAcct bool
	pos            position.Position
	asset          string
	signedQty      shared.Decimal
	markPrice      shared.Decimal
	hasMarkPrice   bool
}

// resolvePortfolioScope 解析组合查询范围：
// allowLogical 为 false 时仅接受 Environment / TagID 二选一；为 true 时接受 LogicalAccountID / TagID / Environment 三选一。
func resolvePortfolioScope(
	ctx context.Context,
	ro *store.Store,
	spaceID string,
	logicalID string,
	tagID string,
	env string,
	settlementFilter string,
	allowLogical bool,
) (resolvedPortfolioScope, error) {
	spaceID = strings.TrimSpace(spaceID)
	logicalID = strings.TrimSpace(logicalID)
	tagID = strings.TrimSpace(tagID)
	env = strings.ToUpper(strings.TrimSpace(env))
	settlementFilter = strings.ToUpper(strings.TrimSpace(settlementFilter))
	if spaceID == "" {
		return resolvedPortfolioScope{}, fmt.Errorf("%w: space_id 不能为空", store.ErrInvalidRecord)
	}
	if !allowLogical {
		if (env == "") == (tagID == "") {
			return resolvedPortfolioScope{}, fmt.Errorf("%w: environment 与 tag_id 必须二选一", store.ErrInvalidRecord)
		}
	} else {
		specified := 0
		if logicalID != "" {
			specified++
		}
		if tagID != "" {
			specified++
		}
		if env != "" {
			specified++
		}
		if specified != 1 {
			return resolvedPortfolioScope{}, fmt.Errorf("%w: logical_account_id、tag_id 与 environment 必须三选一", store.ErrInvalidRecord)
		}
	}
	if env != "" && !validEnvironment(env) {
		return resolvedPortfolioScope{}, fmt.Errorf("%w: 无效的账户环境 %q", store.ErrInvalidRecord, env)
	}

	var (
		logicals      []store.LogicalAccountRecord
		resolvedEnv   string
		resolvedAsset string
	)
	switch {
	case logicalID != "":
		la, err := ro.GetLogicalAccount(ctx, spaceID, logicalID)
		if err != nil {
			return resolvedPortfolioScope{}, err
		}
		logicals = []store.LogicalAccountRecord{la}
		resolvedEnv = la.Environment
		resolvedAsset = strings.ToUpper(strings.TrimSpace(la.SettlementAsset))
	case tagID != "":
		if _, err := ro.GetPortfolioTag(ctx, spaceID, tagID); err != nil {
			return resolvedPortfolioScope{}, err
		}
		memberIDs, err := ro.ListPortfolioTagMembers(ctx, spaceID, tagID)
		if err != nil {
			return resolvedPortfolioScope{}, err
		}
		if len(memberIDs) > 0 {
			allLogicals, err := ro.ListLogicalAccounts(ctx, spaceID)
			if err != nil {
				return resolvedPortfolioScope{}, err
			}
			memberSet := make(map[string]struct{}, len(memberIDs))
			for _, id := range memberIDs {
				memberSet[id] = struct{}{}
			}
			for _, la := range allLogicals {
				if _, ok := memberSet[la.LogicalAccountID]; ok {
					logicals = append(logicals, la)
				}
			}
			if len(logicals) > 0 {
				resolvedEnv = logicals[0].Environment
				resolvedAsset = strings.ToUpper(strings.TrimSpace(logicals[0].SettlementAsset))
			}
		}
	default:
		resolvedEnv = env
		allLogicals, err := ro.ListLogicalAccounts(ctx, spaceID)
		if err != nil {
			return resolvedPortfolioScope{}, err
		}
		for _, la := range allLogicals {
			if la.Environment != env {
				continue
			}
			if settlementFilter != "" && !strings.EqualFold(strings.TrimSpace(la.SettlementAsset), settlementFilter) {
				continue
			}
			logicals = append(logicals, la)
		}
		if len(logicals) == 0 {
			resolvedAsset = settlementFilter
		} else {
			assetSet := make(map[string]struct{}, 2)
			for _, la := range logicals {
				assetSet[strings.ToUpper(strings.TrimSpace(la.SettlementAsset))] = struct{}{}
			}
			if len(assetSet) > 1 {
				assets := make([]string, 0, len(assetSet))
				for a := range assetSet {
					assets = append(assets, a)
				}
				slices.Sort(assets)
				return resolvedPortfolioScope{}, fmt.Errorf(
					"%w: 该环境下存在多种结算资产（%s），请指定 settlement_asset 或按标签查询",
					store.ErrInvalidRecord,
					strings.Join(assets, "/"),
				)
			}
			resolvedAsset = strings.ToUpper(strings.TrimSpace(logicals[0].SettlementAsset))
		}
	}

	logicalByID := make(map[string]store.LogicalAccountRecord, len(logicals))
	logicalIDs := make([]string, 0, len(logicals))
	for _, la := range logicals {
		logicalByID[la.LogicalAccountID] = la
		logicalIDs = append(logicalIDs, la.LogicalAccountID)
	}
	slices.Sort(logicalIDs)
	return resolvedPortfolioScope{
		logicals:    logicals,
		logicalByID: logicalByID,
		logicalIDs:  logicalIDs,
		environment: resolvedEnv,
		settlement:  resolvedAsset,
	}, nil
}

// collectManagedPositionLegs 按与 equity.Service 完全一致的受管口径收集范围内启用成员的现货/股票余额与合约持仓腿，
// 排除结算币现金、稳定币保证金、BNB 保留、保证金币、非受管持币与停用成员，并扣减统一账户借币。
func (s *Service) collectManagedPositionLegs(
	ctx context.Context,
	ro *store.Store,
	spaceID string,
	scope resolvedPortfolioScope,
) (shared.Decimal, bool, map[string]store.TradingAccountRecord, []managedPositionLeg, error) {
	zero := shared.Zero()
	if len(scope.logicalIDs) == 0 {
		return zero, false, map[string]store.TradingAccountRecord{}, nil, nil
	}

	equitySummaries, accountsByID, err := ro.BatchLogicalAccountEquities(ctx, spaceID, scope.logicalIDs)
	if err != nil {
		return zero, false, nil, nil, err
	}
	totalEquity := zero
	totalEquityIncomplete := false
	enabledMembersByLogical := make(map[string]map[string]struct{}, len(scope.logicalIDs))
	for _, id := range scope.logicalIDs {
		summary := equitySummaries[id]
		if len(summary.EnabledMemberIDs) > 0 {
			mset := make(map[string]struct{}, len(summary.EnabledMemberIDs))
			for _, taID := range summary.EnabledMemberIDs {
				mset[taID] = struct{}{}
			}
			enabledMembersByLogical[id] = mset
		}
		if summary.TotalEquity != nil {
			eq, parseErr := shared.ParseDecimal(*summary.TotalEquity)
			if parseErr == nil {
				totalEquity = totalEquity.Add(eq)
				continue
			}
		}
		if len(summary.EnabledMemberIDs) > 0 {
			totalEquityIncomplete = true
		}
	}

	posLister := s.positionLister()
	legs := make([]managedPositionLeg, 0)

	for _, id := range scope.logicalIDs {
		la := scope.logicalByID[id]
		settings, settingsErr := ro.ResolveFundSettings(la)
		if settingsErr != nil {
			return zero, false, nil, nil, settingsErr
		}
		enabledSet := enabledMembersByLogical[id]
		managedCache := make(map[string]map[string]struct{})
		borrowedByAccount := make(map[string]map[string]shared.Decimal)
		borrowedApplied := make(map[string]map[string]bool)

		managedForAccount := func(tradingAccountID string) (map[string]struct{}, error) {
			if cached, ok := managedCache[tradingAccountID]; ok {
				return cached, nil
			}
			rawManaged, mErr := ro.ManagedAssetsForLogical(ctx, spaceID, id, tradingAccountID, settings)
			if mErr != nil {
				return nil, mErr
			}
			upper := make(map[string]struct{}, len(rawManaged))
			for a := range rawManaged {
				upper[strings.ToUpper(strings.TrimSpace(a))] = struct{}{}
			}
			managedCache[tradingAccountID] = upper
			return upper, nil
		}

		borrowedForAccount := func(tradingAccountID string) map[string]shared.Decimal {
			if cached, ok := borrowedByAccount[tradingAccountID]; ok {
				return cached
			}
			m := make(map[string]shared.Decimal)
			if acct, ok := accountsByID[tradingAccountID]; ok {
				for _, bal := range acct.SpotBalances() {
					b, bErr := shared.ParseDecimal(bal.Borrowed)
					if bErr != nil || b.Cmp(zero) <= 0 {
						continue
					}
					key := strings.ToUpper(strings.TrimSpace(bal.Asset))
					if prev, exists := m[key]; exists {
						m[key] = prev.Add(b)
					} else {
						m[key] = b
					}
				}
			}
			borrowedByAccount[tradingAccountID] = m
			return m
		}

		positions, listErr := posLister.List(ctx, position.ListRequest{
			SpaceID:          spaceID,
			LogicalAccountID: id,
		})
		if listErr != nil {
			return zero, false, nil, nil, listErr
		}

		for _, pos := range positions {
			if pos.TradingAccountID != "" {
				if _, enabled := enabledSet[pos.TradingAccountID]; !enabled {
					continue
				}
			}
			isBalance := exchange.RuleFor(pos.MarketType).PositionFromBalance
			rawAsset := strings.ToUpper(strings.TrimSpace(pos.Asset))
			var asset string
			switch {
			case strings.TrimSpace(pos.InstrumentID) != "":
				asset = strings.ToUpper(strings.TrimSpace(exchange.CoinOf(pos.InstrumentID)))
			case isBalance && pos.TradingAccountID != "" && rawAsset != "":
				asset = rawAsset
			default:
				continue
			}
			if rawAsset == "" {
				rawAsset = asset
			}
			if asset == "" || strings.EqualFold(asset, scope.settlement) || strings.EqualFold(rawAsset, scope.settlement) {
				continue
			}
			if isStablecoinMargin(settings, asset, rawAsset) {
				continue
			}

			qty, parseErr := shared.ParseDecimal(pos.SignedQuantity)
			if parseErr != nil || qty.IsZero() {
				continue
			}

			if isBalance && pos.TradingAccountID != "" {
				managed, mErr := managedForAccount(pos.TradingAccountID)
				if mErr != nil {
					return zero, false, nil, nil, mErr
				}
				_, isManaged := managed[rawAsset]
				if !isManaged {
					_, isManaged = managed[asset]
				}
				if !isManaged && !settings.IsArbitrageBase(rawAsset) && !settings.IsArbitrageBase(asset) {
					continue
				}
				borrowedMap := borrowedForAccount(pos.TradingAccountID)
				if borrowed, hasBorrowed := borrowedMap[rawAsset]; hasBorrowed && borrowed.Cmp(zero) > 0 {
					if borrowedApplied[pos.TradingAccountID] == nil {
						borrowedApplied[pos.TradingAccountID] = make(map[string]bool)
					}
					if !borrowedApplied[pos.TradingAccountID][rawAsset] {
						qty = qty.Sub(borrowed)
						borrowedApplied[pos.TradingAccountID][rawAsset] = true
					}
				}
				if qty.IsZero() {
					continue
				}
			}

			acct, hasAcct := accountsByID[pos.TradingAccountID]
			mark, markErr := shared.ParseDecimal(pos.MarkPrice)
			hasMark := markErr == nil && mark.Cmp(zero) > 0
			legs = append(legs, managedPositionLeg{
				logical:        la,
				tradingAccount: acct,
				hasTradingAcct: hasAcct,
				pos:            pos,
				asset:          asset,
				signedQty:      qty,
				markPrice:      mark,
				hasMarkPrice:   hasMark,
			})
		}

		// 兜底处理统一账户纯借币空头（Total == 0 且 Borrowed > 0）。
		for taID := range enabledSet {
			acct, ok := accountsByID[taID]
			if !ok || !acct.HasBalanceMarket() {
				continue
			}
			borrowedMap := borrowedForAccount(taID)
			if len(borrowedMap) == 0 {
				continue
			}
			managed, mErr := managedForAccount(taID)
			if mErr != nil {
				return zero, false, nil, nil, mErr
			}
			for rawAsset, borrowed := range borrowedMap {
				if borrowed.Cmp(zero) <= 0 || borrowedApplied[taID][rawAsset] {
					continue
				}
				if strings.EqualFold(rawAsset, scope.settlement) || isStablecoinMargin(settings, rawAsset, rawAsset) {
					continue
				}
				_, isManaged := managed[rawAsset]
				if !isManaged && !settings.IsArbitrageBase(rawAsset) {
					continue
				}
				market := string(exchange.MarketTypeSpot)
				for _, m := range acct.Markets {
					if exchange.RuleFor(m).PositionFromBalance {
						market = m
						break
					}
				}
				legs = append(legs, managedPositionLeg{
					logical:        la,
					tradingAccount: acct,
					hasTradingAcct: true,
					pos: position.Position{
						MarketType:       market,
						TradingAccountID: taID,
						Asset:            rawAsset,
						SignedQuantity:   zero.Sub(borrowed).String(),
					},
					asset:        rawAsset,
					signedQty:    zero.Sub(borrowed),
					hasMarkPrice: false,
				})
			}
		}
	}

	return totalEquity, totalEquityIncomplete, accountsByID, legs, nil
}

// QueryCrossAccountExposure 按设计文档 5.1 节跨组合汇总启用成员的受管现货/股票余额与合约持仓，
// 多为正、空为负，按基础标的归并并标记净敞口占总权益比例超过阈值的标的（四个空间通用）。
func (s *Service) QueryCrossAccountExposure(
	ctx context.Context,
	q CrossAccountExposureQuery,
) (CrossAccountExposureResult, error) {
	if s == nil || s.Store == nil {
		return CrossAccountExposureResult{}, ErrServiceConfig
	}
	ro := s.Store.ReadOnly()
	scope, err := resolvePortfolioScope(ctx, ro, q.SpaceID, "", q.TagID, q.Environment, q.SettlementAsset, false)
	if err != nil {
		return CrossAccountExposureResult{}, err
	}
	return s.queryExposureWithScope(ctx, ro, strings.TrimSpace(q.SpaceID), scope)
}

// QueryLogicalAccountExposure 查询单个组合账户的净敞口与集中度阈值结果，供单组合资产日报使用。
func (s *Service) QueryLogicalAccountExposure(
	ctx context.Context,
	spaceID string,
	logicalAccountID string,
) (CrossAccountExposureResult, error) {
	if s == nil || s.Store == nil {
		return CrossAccountExposureResult{}, ErrServiceConfig
	}
	ro := s.Store.ReadOnly()
	scope, err := resolvePortfolioScope(ctx, ro, spaceID, logicalAccountID, "", "", "", true)
	if err != nil {
		return CrossAccountExposureResult{}, err
	}
	return s.queryExposureWithScope(ctx, ro, strings.TrimSpace(spaceID), scope)
}

func (s *Service) queryExposureWithScope(
	ctx context.Context,
	ro *store.Store,
	spaceID string,
	scope resolvedPortfolioScope,
) (CrossAccountExposureResult, error) {
	threshold := s.concentrationThreshold()
	if len(scope.logicalIDs) == 0 {
		return CrossAccountExposureResult{
			SpaceID:                spaceID,
			Environment:            scope.environment,
			SettlementAsset:        scope.settlement,
			TotalEquity:            shared.Zero(),
			ConcentrationThreshold: threshold,
			Items:                  []AssetExposure{},
		}, nil
	}

	totalEquity, totalEquityIncomplete, _, legs, err := s.collectManagedPositionLegs(ctx, ro, spaceID, scope)
	if err != nil {
		return CrossAccountExposureResult{}, err
	}

	type accumulator struct {
		asset               string
		signedQty           shared.Decimal
		netNotional         shared.Decimal
		grossNotional       shared.Decimal
		longNotional        shared.Decimal
		shortNotional       shared.Decimal
		logicalSet          map[string]struct{}
		valuationIncomplete bool
	}
	byAsset := make(map[string]*accumulator)
	zero := shared.Zero()
	for _, leg := range legs {
		acc := byAsset[leg.asset]
		if acc == nil {
			acc = &accumulator{
				asset:         leg.asset,
				signedQty:     zero,
				netNotional:   zero,
				grossNotional: zero,
				longNotional:  zero,
				shortNotional: zero,
				logicalSet:    make(map[string]struct{}),
			}
			byAsset[leg.asset] = acc
		}
		acc.signedQty = acc.signedQty.Add(leg.signedQty)
		acc.logicalSet[leg.logical.LogicalAccountID] = struct{}{}
		if !leg.hasMarkPrice {
			acc.valuationIncomplete = true
			continue
		}
		signedNotional := leg.signedQty.Mul(leg.markPrice)
		absNotional := signedNotional.Abs()
		acc.netNotional = acc.netNotional.Add(signedNotional)
		acc.grossNotional = acc.grossNotional.Add(absNotional)
		if signedNotional.IsNegative() {
			acc.shortNotional = acc.shortNotional.Add(absNotional)
		} else {
			acc.longNotional = acc.longNotional.Add(absNotional)
		}
	}

	rawThresholdDec, err := shared.ParseDecimal(strconv.FormatFloat(threshold, 'f', -1, 64))
	if err != nil {
		return CrossAccountExposureResult{}, err
	}
	thresholdDec := performanceapp.RoundHalfUp(rawThresholdDec, 6)

	items := make([]AssetExposure, 0, len(byAsset))
	for _, acc := range byAsset {
		ids := make([]string, 0, len(acc.logicalSet))
		for id := range acc.logicalSet {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		item := AssetExposure{
			Asset:               acc.asset,
			SignedQuantity:      acc.signedQty,
			NetNotional:         acc.netNotional,
			GrossNotional:       acc.grossNotional,
			LongNotional:        acc.longNotional,
			ShortNotional:       acc.shortNotional,
			LogicalAccountCount: int32(len(ids)),
			LogicalAccountIDs:   ids,
			ValuationIncomplete: acc.valuationIncomplete,
		}
		if !totalEquityIncomplete && !acc.valuationIncomplete && totalEquity.Cmp(zero) > 0 {
			ratio := performanceapp.RoundHalfUp(acc.netNotional.Div(totalEquity), 8)
			item.EquityRatio = &ratio
			item.ExceedsThreshold = ratio.Abs().Cmp(thresholdDec) > 0
		}
		items = append(items, item)
	}

	slices.SortFunc(items, func(a, b AssetExposure) int {
		if c := b.NetNotional.Abs().Cmp(a.NetNotional.Abs()); c != 0 {
			return c
		}
		if c := b.GrossNotional.Cmp(a.GrossNotional); c != 0 {
			return c
		}
		return cmp.Compare(a.Asset, b.Asset)
	})

	return CrossAccountExposureResult{
		SpaceID:                spaceID,
		Environment:            scope.environment,
		SettlementAsset:        scope.settlement,
		LogicalAccountCount:    int32(len(scope.logicalIDs)),
		TotalEquity:            totalEquity,
		TotalEquityIncomplete:  totalEquityIncomplete,
		ConcentrationThreshold: threshold,
		Items:                  items,
	}, nil
}

func isStablecoinMargin(settings fundsettings.Settings, asset, rawAsset string) bool {
	for _, s := range settings.StablecoinMargin {
		if strings.EqualFold(s, asset) || strings.EqualFold(s, rawAsset) {
			return true
		}
	}
	if _, ok := settings.StablecoinTargets[asset]; ok {
		return true
	}
	if _, ok := settings.StablecoinTargets[rawAsset]; ok {
		return true
	}
	return false
}

func validEnvironment(env string) bool {
	switch env {
	case string(exchange.AccountEnvironmentPaper),
		string(exchange.AccountEnvironmentTestnet),
		string(exchange.AccountEnvironmentProduction):
		return true
	default:
		return false
	}
}
