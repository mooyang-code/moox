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

// QueryCrossAccountExposure 按设计文档 5.1 节跨组合汇总启用成员的受管现货/股票余额与合约持仓，
// 多为正、空为负，按基础标的归并并标记净敞口占总权益比例超过阈值的标的（四个空间通用）。
// 口径与 equity.Service 受管权益一致：排除结算币现金、稳定币保证金、BNB 保留、保证金币与非受管持币，并扣减统一账户借币。
func (s *Service) QueryCrossAccountExposure(
	ctx context.Context,
	q CrossAccountExposureQuery,
) (CrossAccountExposureResult, error) {
	if s == nil || s.Store == nil {
		return CrossAccountExposureResult{}, ErrServiceConfig
	}
	spaceID := strings.TrimSpace(q.SpaceID)
	env := strings.ToUpper(strings.TrimSpace(q.Environment))
	tagID := strings.TrimSpace(q.TagID)
	settlementFilter := strings.ToUpper(strings.TrimSpace(q.SettlementAsset))
	if spaceID == "" {
		return CrossAccountExposureResult{}, fmt.Errorf("%w: space_id 不能为空", store.ErrInvalidRecord)
	}
	if (env == "") == (tagID == "") {
		return CrossAccountExposureResult{}, fmt.Errorf("%w: environment 与 tag_id 必须二选一", store.ErrInvalidRecord)
	}
	if env != "" && !validEnvironment(env) {
		return CrossAccountExposureResult{}, fmt.Errorf("%w: 无效的账户环境 %q", store.ErrInvalidRecord, q.Environment)
	}

	threshold := s.concentrationThreshold()
	ro := s.Store.ReadOnly()

	var (
		logicals      []store.LogicalAccountRecord
		resolvedEnv   string
		resolvedAsset string
	)
	if tagID != "" {
		if _, err := ro.GetPortfolioTag(ctx, spaceID, tagID); err != nil {
			return CrossAccountExposureResult{}, err
		}
		memberIDs, err := ro.ListPortfolioTagMembers(ctx, spaceID, tagID)
		if err != nil {
			return CrossAccountExposureResult{}, err
		}
		if len(memberIDs) == 0 {
			return CrossAccountExposureResult{
				SpaceID:                spaceID,
				TotalEquity:            shared.Zero(),
				ConcentrationThreshold: threshold,
				Items:                  []AssetExposure{},
			}, nil
		}
		allLogicals, err := ro.ListLogicalAccounts(ctx, spaceID)
		if err != nil {
			return CrossAccountExposureResult{}, err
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
	} else {
		resolvedEnv = env
		allLogicals, err := ro.ListLogicalAccounts(ctx, spaceID)
		if err != nil {
			return CrossAccountExposureResult{}, err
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
			return CrossAccountExposureResult{
				SpaceID:                spaceID,
				Environment:            resolvedEnv,
				SettlementAsset:        settlementFilter,
				TotalEquity:            shared.Zero(),
				ConcentrationThreshold: threshold,
				Items:                  []AssetExposure{},
			}, nil
		}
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
			return CrossAccountExposureResult{}, fmt.Errorf(
				"%w: 该环境下存在多种结算资产（%s），请指定 settlement_asset 或按标签查询",
				store.ErrInvalidRecord,
				strings.Join(assets, "/"),
			)
		}
		resolvedAsset = strings.ToUpper(strings.TrimSpace(logicals[0].SettlementAsset))
	}

	logicalByID := make(map[string]store.LogicalAccountRecord, len(logicals))
	logicalIDs := make([]string, 0, len(logicals))
	for _, la := range logicals {
		logicalByID[la.LogicalAccountID] = la
		logicalIDs = append(logicalIDs, la.LogicalAccountID)
	}
	slices.Sort(logicalIDs)

	equitySummaries, accountsByID, err := ro.BatchLogicalAccountEquities(ctx, spaceID, logicalIDs)
	if err != nil {
		return CrossAccountExposureResult{}, err
	}
	totalEquity := shared.Zero()
	totalEquityIncomplete := false
	enabledMembersByLogical := make(map[string]map[string]struct{}, len(logicalIDs))
	for _, id := range logicalIDs {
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
		// 仅当组合存在启用成员却尚未同步出有效总权益时标记分母不完整；无启用成员的空组合权益本就是 0。
		if len(summary.EnabledMemberIDs) > 0 {
			totalEquityIncomplete = true
		}
	}

	posLister := s.positionLister()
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

	ensureAcc := func(asset string) *accumulator {
		acc := byAsset[asset]
		if acc == nil {
			acc = &accumulator{
				asset:         asset,
				signedQty:     zero,
				netNotional:   zero,
				grossNotional: zero,
				longNotional:  zero,
				shortNotional: zero,
				logicalSet:    make(map[string]struct{}),
			}
			byAsset[asset] = acc
		}
		return acc
	}

	for _, id := range logicalIDs {
		la := logicalByID[id]
		settings, settingsErr := ro.ResolveFundSettings(la)
		if settingsErr != nil {
			return CrossAccountExposureResult{}, settingsErr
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
			return CrossAccountExposureResult{}, listErr
		}

		for _, pos := range positions {
			// 与受管总权益分母保持同一成员集合：停用成员持仓不混入跨组合净敞口。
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
				// 余额类持仓缺失本结算币现货标的时（如标的已下架但仍是受管资产或套利底仓），
				// 回退按基础资产名继续走受管校验与借币扣减，避免漏腿或借币兜底叠加错算方向。
				asset = rawAsset
			default:
				continue
			}
			if rawAsset == "" {
				rawAsset = asset
			}
			if asset == "" || strings.EqualFold(asset, resolvedAsset) || strings.EqualFold(rawAsset, resolvedAsset) {
				continue
			}
			// 多稳定币保证金视同结算币现金，不作为方向性敞口。
			if isStablecoinMargin(settings, asset, rawAsset) {
				continue
			}

			qty, parseErr := shared.ParseDecimal(pos.SignedQuantity)
			if parseErr != nil || qty.IsZero() {
				continue
			}

			// 余额类市场（现货/股票）严格对齐 equity.Service 受管口径，并扣减统一账户借币（Total - Borrowed）。
			if isBalance && pos.TradingAccountID != "" {
				managed, mErr := managedForAccount(pos.TradingAccountID)
				if mErr != nil {
					return CrossAccountExposureResult{}, mErr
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

			acc := ensureAcc(asset)
			acc.signedQty = acc.signedQty.Add(qty)
			acc.logicalSet[id] = struct{}{}

			mark, markErr := shared.ParseDecimal(pos.MarkPrice)
			if markErr != nil || mark.Cmp(zero) <= 0 {
				acc.valuationIncomplete = true
				continue
			}
			signedNotional := qty.Mul(mark)
			absNotional := signedNotional.Abs()
			acc.netNotional = acc.netNotional.Add(signedNotional)
			acc.grossNotional = acc.grossNotional.Add(absNotional)
			if signedNotional.IsNegative() {
				acc.shortNotional = acc.shortNotional.Add(absNotional)
			} else {
				acc.longNotional = acc.longNotional.Add(absNotional)
			}
		}

		// 兜底处理统一账户纯借币空头（Total == 0 且 Borrowed > 0，position.Query 跳过了 Total==0 的余额行）。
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
				return CrossAccountExposureResult{}, mErr
			}
			for rawAsset, borrowed := range borrowedMap {
				if borrowed.Cmp(zero) <= 0 || borrowedApplied[taID][rawAsset] {
					continue
				}
				if strings.EqualFold(rawAsset, resolvedAsset) || isStablecoinMargin(settings, rawAsset, rawAsset) {
					continue
				}
				_, isManaged := managed[rawAsset]
				if !isManaged && !settings.IsArbitrageBase(rawAsset) {
					continue
				}
				acc := ensureAcc(rawAsset)
				acc.signedQty = acc.signedQty.Sub(borrowed)
				acc.logicalSet[id] = struct{}{}
				acc.valuationIncomplete = true
			}
		}
	}

	// 按 6 位小数规整阈值，与 RPC 对外展示精度严格一致，消除极端小数下的展示与判定偏差。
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
		// 仅当分母总权益完整为正且该标的全部腿均取到有效报价时才计算占比与超阈值标记，避免残缺数据误报。
		if !totalEquityIncomplete && !acc.valuationIncomplete && totalEquity.Cmp(zero) > 0 {
			ratio := performanceapp.RoundHalfUp(acc.netNotional.Div(totalEquity), 8)
			item.EquityRatio = &ratio
			item.ExceedsThreshold = ratio.Abs().Cmp(thresholdDec) > 0
		}
		items = append(items, item)
	}

	// 按净敞口绝对值降序，其次按总名义敞口降序，最后按标的升序稳定排列。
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
		Environment:            resolvedEnv,
		SettlementAsset:        resolvedAsset,
		LogicalAccountCount:    int32(len(logicalIDs)),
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
