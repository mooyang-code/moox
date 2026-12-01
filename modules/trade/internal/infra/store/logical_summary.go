package store

import (
	"context"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
)

// LogicalAccountEquitySummary 是组合账户启用成员的受管权益合计（不扫描权益曲线表或持仓表，供净敞口等路径使用）。
type LogicalAccountEquitySummary struct {
	EnabledMemberIDs []string
	TotalEquity      *string
}

// BatchLogicalAccountEquities 按分片批量读取组合启用成员集合、对应执行账户快照及启用成员受管权益合计（含保证金币固定值）。
// 无启用成员的组合 EnabledMemberIDs 为空且 TotalEquity 为 nil；有启用成员但任一成员缺有效权益时 TotalEquity 为 nil。
func (s *Store) BatchLogicalAccountEquities(
	ctx context.Context,
	spaceID string,
	logicalIDs []string,
) (map[string]LogicalAccountEquitySummary, map[string]TradingAccountRecord, error) {
	result := make(map[string]LogicalAccountEquitySummary, len(logicalIDs))
	accounts := make(map[string]TradingAccountRecord)
	if len(logicalIDs) == 0 {
		return result, accounts, nil
	}
	ids := dedupeNonEmptyStrings(logicalIDs)
	for _, id := range ids {
		result[id] = LogicalAccountEquitySummary{}
	}

	type memberRow struct {
		LogicalAccountID string `gorm:"column:c_logical_account_id"`
		TradingAccountID string `gorm:"column:c_trading_account_id"`
	}
	memberToLogical := make(map[string]string)
	accountIDs := make([]string, 0)
	for _, chunk := range chunkStrings(ids, inClauseChunkSize) {
		var rows []memberRow
		if err := s.db.WithContext(ctx).Table("t_logical_account_members").
			Select("c_logical_account_id, c_trading_account_id").
			Where("c_space_id = ? AND c_logical_account_id IN ? AND c_enabled = 1", spaceID, chunk).
			Order("c_logical_account_id ASC, c_trading_account_id ASC").
			Scan(&rows).Error; err != nil {
			return nil, nil, err
		}
		for _, row := range rows {
			summary := result[row.LogicalAccountID]
			summary.EnabledMemberIDs = append(summary.EnabledMemberIDs, row.TradingAccountID)
			result[row.LogicalAccountID] = summary
			memberToLogical[row.TradingAccountID] = row.LogicalAccountID
			accountIDs = append(accountIDs, row.TradingAccountID)
		}
	}
	if len(accountIDs) == 0 {
		return result, accounts, nil
	}

	equitySums := make(map[string]shared.Decimal, len(ids))
	syncedMembers := make(map[string]int, len(ids))
	for _, chunk := range chunkStrings(dedupeNonEmptyStrings(accountIDs), inClauseChunkSize) {
		var accountRows []tradingAccountRow
		if err := s.db.WithContext(ctx).Table("t_trading_accounts").
			Where("c_space_id = ? AND c_trading_account_id IN ?", spaceID, chunk).
			Find(&accountRows).Error; err != nil {
			return nil, nil, err
		}
		for _, row := range accountRows {
			account, err := decodeAccountRow(row)
			if err != nil {
				return nil, nil, err
			}
			accounts[account.TradingAccountID] = account
			if logicalID, ok := memberToLogical[account.TradingAccountID]; ok {
				if raw := strings.TrimSpace(account.Snapshot.Equity); raw != "" {
					if val, parseErr := shared.ParseDecimal(raw); parseErr == nil {
						if syncedMembers[logicalID] > 0 {
							equitySums[logicalID] = equitySums[logicalID].Add(val)
						} else {
							equitySums[logicalID] = val
						}
						syncedMembers[logicalID]++
					}
				}
			}
		}
	}

	marginCoinByLogical := make(map[string]shared.Decimal)
	for _, chunk := range chunkStrings(ids, inClauseChunkSize) {
		var logicalRows []struct {
			LogicalAccountID string `gorm:"column:c_logical_account_id"`
			FundSettingsJSON string `gorm:"column:c_fund_settings_json"`
		}
		if err := s.db.WithContext(ctx).Table("t_logical_accounts").
			Select("c_logical_account_id, c_fund_settings_json").
			Where("c_space_id = ? AND c_logical_account_id IN ?", spaceID, chunk).
			Scan(&logicalRows).Error; err != nil {
			return nil, nil, err
		}
		for _, row := range logicalRows {
			settings, err := s.ResolveFundSettings(LogicalAccountRecord{
				SpaceID:          spaceID,
				LogicalAccountID: row.LogicalAccountID,
				FundSettingsJSON: row.FundSettingsJSON,
			})
			if err != nil {
				continue
			}
			if v := settings.MarginCoinValue(); !v.IsZero() {
				marginCoinByLogical[row.LogicalAccountID] = v
			}
		}
	}

	for id, summary := range result {
		total := len(summary.EnabledMemberIDs)
		if total > 0 && syncedMembers[id] == total {
			sum := equitySums[id]
			if marginCoin, ok := marginCoinByLogical[id]; ok {
				sum = sum.Add(marginCoin)
			}
			str := sum.String()
			summary.TotalEquity = &str
			result[id] = summary
		}
	}
	return result, accounts, nil
}

// LogicalAccountSummary 是组合账户列表与详情直接携带的聚合摘要：持仓标的数、成员权益合计与近 24 小时净值变化。
type LogicalAccountSummary struct {
	PositionCount int32
	// TotalEquity 是启用成员的权益合计；没有启用成员，或存在任一启用成员尚未同步有效权益时为 nil，以区分“还没同步”与“权益为零”。
	TotalEquity        *string
	EquityChange24h    *string
	EquityChangePct24h *string
}

// BatchLogicalAccountSummaries 批量计算一组组合账户的持仓标的数（去重后的基础资产/股票代码数，
// 现货/股票余额与永续持仓口径一致，不发外部交易所请求）、启用成员权益合计，以及 [now-24h, now] 窗口内的净值绝对变化与涨跌幅。
func (s *Store) BatchLogicalAccountSummaries(
	ctx context.Context,
	spaceID string,
	logicalIDs []string,
	now time.Time,
) (map[string]LogicalAccountSummary, error) {
	result := make(map[string]LogicalAccountSummary, len(logicalIDs))
	if len(logicalIDs) == 0 {
		return result, nil
	}
	for _, id := range logicalIDs {
		result[id] = LogicalAccountSummary{}
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	counts, equities, err := s.batchLogicalMemberStats(ctx, spaceID, logicalIDs)
	if err != nil {
		return nil, err
	}
	for id, count := range counts {
		summary := result[id]
		summary.PositionCount = count
		result[id] = summary
	}
	for id, equity := range equities {
		summary := result[id]
		summary.TotalEquity = equity
		result[id] = summary
	}

	changes, err := s.batchLogicalEquityChange24h(ctx, spaceID, logicalIDs, now.Add(-24*time.Hour).UnixMilli(), now.UnixMilli())
	if err != nil {
		return nil, err
	}
	for id, change := range changes {
		summary := result[id]
		summary.EquityChange24h = change.change
		summary.EquityChangePct24h = change.pct
		result[id] = summary
	}
	return result, nil
}

func (s *Store) batchLogicalMemberStats(
	ctx context.Context,
	spaceID string,
	logicalIDs []string,
) (map[string]int32, map[string]*string, error) {
	var members []struct {
		LogicalAccountID string `gorm:"column:c_logical_account_id"`
		TradingAccountID string `gorm:"column:c_trading_account_id"`
	}
	if err := s.db.WithContext(ctx).Table("t_logical_account_members").
		Select("c_logical_account_id, c_trading_account_id").
		Where("c_space_id = ? AND c_logical_account_id IN ? AND c_enabled = 1", spaceID, logicalIDs).
		Scan(&members).Error; err != nil {
		return nil, nil, err
	}
	if len(members) == 0 {
		return map[string]int32{}, map[string]*string{}, nil
	}

	memberToLogical := make(map[string]string, len(members))
	expectedMembers := make(map[string]int, len(logicalIDs))
	accountIDs := make([]string, 0, len(members))
	for _, m := range members {
		memberToLogical[m.TradingAccountID] = m.LogicalAccountID
		expectedMembers[m.LogicalAccountID]++
		accountIDs = append(accountIDs, m.TradingAccountID)
	}

	var accountRows []tradingAccountRow
	if err := s.db.WithContext(ctx).Table("t_trading_accounts").
		Where("c_space_id = ? AND c_trading_account_id IN ?", spaceID, accountIDs).
		Find(&accountRows).Error; err != nil {
		return nil, nil, err
	}
	swapAccountIDs := make([]string, 0, len(accountRows))
	balanceAccounts := make([]TradingAccountRecord, 0, len(accountRows))
	equitySums := make(map[string]shared.Decimal, len(logicalIDs))
	syncedMembers := make(map[string]int, len(logicalIDs))
	for _, row := range accountRows {
		account, err := decodeAccountRow(row)
		if err != nil {
			return nil, nil, err
		}
		if logicalID, ok := memberToLogical[account.TradingAccountID]; ok {
			if raw := strings.TrimSpace(account.Snapshot.Equity); raw != "" {
				if val, parseErr := shared.ParseDecimal(raw); parseErr == nil {
					if syncedMembers[logicalID] > 0 {
						equitySums[logicalID] = equitySums[logicalID].Add(val)
					} else {
						equitySums[logicalID] = val
					}
					syncedMembers[logicalID]++
				}
			}
		}
		if account.SupportsMarket(string(exchange.MarketTypeSwap)) {
			swapAccountIDs = append(swapAccountIDs, account.TradingAccountID)
		}
		if account.HasBalanceMarket() {
			balanceAccounts = append(balanceAccounts, account)
		}
	}

	coinsByLogical := make(map[string]map[string]struct{}, len(logicalIDs))
	addCoin := func(logicalID, instrumentID string) {
		coin := exchange.CoinOf(instrumentID)
		if coin == "" {
			return
		}
		set := coinsByLogical[logicalID]
		if set == nil {
			set = make(map[string]struct{})
			coinsByLogical[logicalID] = set
		}
		set[coin] = struct{}{}
	}

	if len(swapAccountIDs) > 0 {
		var positions []struct {
			TradingAccountID string `gorm:"column:c_trading_account_id"`
			InstrumentID     string `gorm:"column:c_instrument_id"`
			SignedQuantity   string `gorm:"column:c_signed_quantity"`
		}
		if err := s.db.WithContext(ctx).Table("t_trading_positions").
			Select("c_trading_account_id, c_instrument_id, c_signed_quantity").
			Where("c_space_id = ? AND c_trading_account_id IN ? AND c_market_type = ?", spaceID, swapAccountIDs, string(exchange.MarketTypeSwap)).
			Scan(&positions).Error; err != nil {
			return nil, nil, err
		}
		for _, pos := range positions {
			qty, err := shared.ParseDecimal(pos.SignedQuantity)
			if err != nil || qty.IsZero() {
				continue
			}
			if logicalID, ok := memberToLogical[pos.TradingAccountID]; ok {
				addCoin(logicalID, pos.InstrumentID)
			}
		}
	}

	if len(balanceAccounts) > 0 {
		// 按（交易所、环境）批量查一次余额市场标的，避免按账户 N+1 查询。
		exchangesSet := make(map[string]struct{})
		for _, account := range balanceAccounts {
			exchangesSet[account.Exchange] = struct{}{}
		}
		exchanges := make([]string, 0, len(exchangesSet))
		for ex := range exchangesSet {
			exchanges = append(exchanges, ex)
		}
		var instruments []struct {
			Exchange     string `gorm:"column:c_exchange"`
			Environment  string `gorm:"column:c_environment"`
			MarketType   string `gorm:"column:c_market_type"`
			InstrumentID string `gorm:"column:c_instrument_id"`
			BaseAsset    string `gorm:"column:c_base_asset"`
			QuoteAsset   string `gorm:"column:c_quote_asset"`
		}
		if err := s.db.WithContext(ctx).Table("t_trade_instruments").
			Select("c_exchange, c_environment, c_market_type, c_instrument_id, c_base_asset, c_quote_asset").
			Where("c_exchange IN ? AND c_market_type IN ?", exchanges, []string{string(exchange.MarketTypeSpot), string(exchange.MarketTypeEquity)}).
			Scan(&instruments).Error; err != nil {
			return nil, nil, err
		}
		type scopeKey struct {
			exchange string
			env      string
			market   string
		}
		type lookupKey struct {
			exchange   string
			env        string
			market     string
			quoteAsset string
			baseAsset  string
		}
		hasScope := make(map[scopeKey]bool)
		index := make(map[lookupKey]string, len(instruments))
		for _, inst := range instruments {
			hasScope[scopeKey{exchange: inst.Exchange, env: inst.Environment, market: inst.MarketType}] = true
			if inst.InstrumentID == "" {
				continue
			}
			key := lookupKey{
				exchange:   inst.Exchange,
				env:        inst.Environment,
				market:     inst.MarketType,
				quoteAsset: strings.ToUpper(inst.QuoteAsset),
				baseAsset:  strings.ToUpper(inst.BaseAsset),
			}
			index[key] = inst.InstrumentID
		}

		for _, account := range balanceAccounts {
			logicalID := memberToLogical[account.TradingAccountID]
			env := account.Environment
			if account.ExecutionMode == string(exchange.ExecutionModePaper) || env == "" {
				env = string(exchange.AccountEnvironmentProduction)
			}
			settlementUpper := strings.ToUpper(account.SettlementAsset)
			for _, balance := range account.SpotBalances() {
				if strings.EqualFold(balance.Asset, account.SettlementAsset) {
					continue
				}
				qty, err := shared.ParseDecimal(balance.Total)
				if err != nil || qty.IsZero() {
					continue
				}
				assetUpper := strings.ToUpper(balance.Asset)
				for _, market := range account.Markets {
					if !exchange.RuleFor(market).PositionFromBalance {
						continue
					}
					lookupEnv := env
					// 与 ListInstrumentsForAccount 对齐：非生产环境在该（交易所、环境、市场）下无标的时回退查 PRODUCTION。
					if lookupEnv != string(exchange.AccountEnvironmentProduction) &&
						!hasScope[scopeKey{exchange: account.Exchange, env: lookupEnv, market: market}] {
						lookupEnv = string(exchange.AccountEnvironmentProduction)
					}
					if instID, ok := index[lookupKey{
						exchange:   account.Exchange,
						env:        lookupEnv,
						market:     market,
						quoteAsset: settlementUpper,
						baseAsset:  assetUpper,
					}]; ok {
						addCoin(logicalID, instID)
						break
					}
				}
			}
		}
	}

	counts := make(map[string]int32, len(coinsByLogical))
	for logicalID, coins := range coinsByLogical {
		counts[logicalID] = int32(len(coins))
	}
	var logicalRows []struct {
		LogicalAccountID string `gorm:"column:c_logical_account_id"`
		FundSettingsJSON string `gorm:"column:c_fund_settings_json"`
	}
	if err := s.db.WithContext(ctx).Table("t_logical_accounts").
		Select("c_logical_account_id, c_fund_settings_json").
		Where("c_space_id = ? AND c_logical_account_id IN ?", spaceID, logicalIDs).
		Scan(&logicalRows).Error; err != nil {
		return nil, nil, err
	}
	marginCoinByLogical := make(map[string]shared.Decimal, len(logicalRows))
	for _, row := range logicalRows {
		settings, err := s.ResolveFundSettings(LogicalAccountRecord{
			SpaceID:          spaceID,
			LogicalAccountID: row.LogicalAccountID,
			FundSettingsJSON: row.FundSettingsJSON,
		})
		if err != nil {
			continue
		}
		if v := settings.MarginCoinValue(); !v.IsZero() {
			marginCoinByLogical[row.LogicalAccountID] = v
		}
	}
	equities := make(map[string]*string, len(expectedMembers))
	for logicalID, total := range expectedMembers {
		if total > 0 && syncedMembers[logicalID] == total {
			sum := equitySums[logicalID]
			if marginCoin, ok := marginCoinByLogical[logicalID]; ok {
				sum = sum.Add(marginCoin)
			}
			str := sum.String()
			equities[logicalID] = &str
		}
	}
	return counts, equities, nil
}

type equityChangeResult struct {
	change *string
	pct    *string
}

func (s *Store) batchLogicalEquityChange24h(
	ctx context.Context,
	spaceID string,
	logicalIDs []string,
	fromMS, toMS int64,
) (map[string]equityChangeResult, error) {
	var rows []struct {
		LogicalAccountID string `gorm:"column:c_logical_account_id"`
		Equity           string `gorm:"column:c_equity"`
		RNAsc            int    `gorm:"column:rn_asc"`
		RNDesc           int    `gorm:"column:rn_desc"`
	}
	if err := s.db.WithContext(ctx).Raw(sqlBatchLogicalEquityEndpoints, spaceID, logicalIDs, fromMS, toMS).Scan(&rows).Error; err != nil {
		return nil, err
	}
	type pair struct {
		first    shared.Decimal
		hasFirst bool
		last     shared.Decimal
		hasLast  bool
	}
	pairs := make(map[string]*pair, len(logicalIDs))
	for _, row := range rows {
		val, err := shared.ParseDecimal(row.Equity)
		if err != nil {
			continue
		}
		p := pairs[row.LogicalAccountID]
		if p == nil {
			p = &pair{}
			pairs[row.LogicalAccountID] = p
		}
		if row.RNAsc == 1 {
			p.first, p.hasFirst = val, true
		}
		if row.RNDesc == 1 {
			p.last, p.hasLast = val, true
		}
	}
	result := make(map[string]equityChangeResult, len(pairs))
	for logicalID, p := range pairs {
		if !p.hasFirst || !p.hasLast {
			continue
		}
		delta := p.last.Sub(p.first)
		changeStr := delta.String()
		item := equityChangeResult{change: &changeStr}
		if !p.first.IsZero() {
			pctStr := delta.Div(p.first).RoundDown(8).String()
			item.pct = &pctStr
		}
		result[logicalID] = item
	}
	return result, nil
}

const sqlBatchLogicalEquityEndpoints = `
	WITH ranged AS (
		SELECT c_logical_account_id,
			c_equity,
			ROW_NUMBER() OVER (PARTITION BY c_logical_account_id ORDER BY c_bucket_time ASC) AS rn_asc,
			ROW_NUMBER() OVER (PARTITION BY c_logical_account_id ORDER BY c_bucket_time DESC) AS rn_desc,
			COUNT(*) OVER (PARTITION BY c_logical_account_id) AS cnt
		FROM t_logical_account_equity_points
		WHERE c_space_id = ? AND c_logical_account_id IN ? AND c_bucket_time >= ? AND c_bucket_time <= ?
	)
	SELECT c_logical_account_id, c_equity, rn_asc, rn_desc
	FROM ranged
	WHERE cnt >= 2 AND (rn_asc = 1 OR rn_desc = 1)
`
