package store

import (
	"context"
	"strings"

	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
)

// BatchLogicalAccountMembers 按分片批量读取一组组合账户的启用成员集合与对应的执行账户记录（含快照）。
// 无启用成员的组合在返回的 map 里没有条目。
func (s *Store) BatchLogicalAccountMembers(
	ctx context.Context,
	spaceID string,
	logicalIDs []string,
) (map[string]map[string]struct{}, map[string]TradingAccountRecord, error) {
	members := make(map[string]map[string]struct{}, len(logicalIDs))
	accounts := make(map[string]TradingAccountRecord)
	if len(logicalIDs) == 0 {
		return members, accounts, nil
	}
	ids := dedupeNonEmptyStrings(logicalIDs)

	type memberRow struct {
		LogicalAccountID string `gorm:"column:c_logical_account_id"`
		TradingAccountID string `gorm:"column:c_trading_account_id"`
	}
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
			set := members[row.LogicalAccountID]
			if set == nil {
				set = make(map[string]struct{})
				members[row.LogicalAccountID] = set
			}
			set[row.TradingAccountID] = struct{}{}
			accountIDs = append(accountIDs, row.TradingAccountID)
		}
	}
	if len(accountIDs) == 0 {
		return members, accounts, nil
	}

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
		}
	}
	return members, accounts, nil
}

// BatchLogicalAccountPositionCounts 批量计算一组组合账户的持仓标的数（去重后的基础资产/股票代码数，
// 现货/股票余额与永续持仓口径一致，不发外部交易所请求）。没有持仓的组合计 0。
// 组合权益不在这里求和：权益只有一个算法本体（application/equity 的组合权益函数），列表与详情都调它。
func (s *Store) BatchLogicalAccountPositionCounts(
	ctx context.Context,
	spaceID string,
	logicalIDs []string,
) (map[string]int32, error) {
	result := make(map[string]int32, len(logicalIDs))
	if len(logicalIDs) == 0 {
		return result, nil
	}
	for _, id := range logicalIDs {
		result[id] = 0
	}
	counts, err := s.batchLogicalPositionCounts(ctx, spaceID, logicalIDs)
	if err != nil {
		return nil, err
	}
	for id, count := range counts {
		result[id] = count
	}
	return result, nil
}

func (s *Store) batchLogicalPositionCounts(
	ctx context.Context,
	spaceID string,
	logicalIDs []string,
) (map[string]int32, error) {
	var members []struct {
		LogicalAccountID string `gorm:"column:c_logical_account_id"`
		TradingAccountID string `gorm:"column:c_trading_account_id"`
	}
	if err := s.db.WithContext(ctx).Table("t_logical_account_members").
		Select("c_logical_account_id, c_trading_account_id").
		Where("c_space_id = ? AND c_logical_account_id IN ? AND c_enabled = 1", spaceID, logicalIDs).
		Scan(&members).Error; err != nil {
		return nil, err
	}
	if len(members) == 0 {
		return map[string]int32{}, nil
	}

	memberToLogical := make(map[string]string, len(members))
	accountIDs := make([]string, 0, len(members))
	for _, m := range members {
		memberToLogical[m.TradingAccountID] = m.LogicalAccountID
		accountIDs = append(accountIDs, m.TradingAccountID)
	}

	var accountRows []tradingAccountRow
	if err := s.db.WithContext(ctx).Table("t_trading_accounts").
		Where("c_space_id = ? AND c_trading_account_id IN ?", spaceID, accountIDs).
		Find(&accountRows).Error; err != nil {
		return nil, err
	}
	swapAccountIDs := make([]string, 0, len(accountRows))
	balanceAccounts := make([]TradingAccountRecord, 0, len(accountRows))
	for _, row := range accountRows {
		account, err := decodeAccountRow(row)
		if err != nil {
			return nil, err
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
			return nil, err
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
			return nil, err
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
	return counts, nil
}
