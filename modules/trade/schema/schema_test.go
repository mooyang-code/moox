package schema

import (
	"fmt"
	"sort"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestAllSQLCreatesLogicalAccountTargetAndOperatorTablesWithoutLedger(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec(AllSQL()).Error)

	var tables []string
	require.NoError(t, db.Raw(`
		SELECT name
		FROM sqlite_master
		WHERE type = 'table' AND name NOT LIKE 'sqlite_%'
		ORDER BY name
	`).Scan(&tables).Error)

	want := []string{
		"t_trading_accounts",
		"t_trade_instruments",
		"t_trading_position_tombstones",
		"t_trading_positions",
		"t_logical_account_members",
		"t_logical_account_targets",
		"t_logical_accounts",
		"t_operator_actions",
		"t_order_fills",
		"t_order_fill_hourly_summaries",
		"t_account_instrument_summaries",
		"t_trade_orders",
		"t_paper_account_configs",
		"t_paper_asset_balances",
		"t_paper_corporate_actions",
		"t_paper_funding_fees",
		"t_logical_account_equity_points",
		"t_logical_account_target_history",
		"t_trade_wallet_transfers",
		"t_trade_blocked_instruments",
		"t_trade_delists",
		"t_trade_delist_flattens",
		"t_cashflows",
		"t_portfolio_tags",
		"t_portfolio_tag_members",
		"t_portfolio_digest_schedules",
		"t_risk_settings",
		"t_risk_events",
		"t_risk_total_settings",
		"t_risk_total_events",
	}
	sort.Strings(want)
	require.Equal(t, want, tables)
}

func TestEachSQLLoadsIntoEmptyDatabase(t *testing.T) {
	for name, sql := range map[string]string{
		"account.sql": accountSQL, "instrument.sql": instrumentSQL,
		"logical_account.sql": logicalAccountSQL, "paper.sql": paperSQL, "equity.sql": equitySQL,
		"target_history.sql": targetHistorySQL, "execution.sql": executionSQL,
		"wallet_transfer.sql": walletTransferSQL, "delist.sql": delistSQL,
		"cashflow.sql": cashflowSQL, "portfolio.sql": portfolioSQL, "risk.sql": riskSQL,
	} {
		t.Run(name, func(t *testing.T) {
			db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			defer sqlDB.Close()
			require.NoError(t, db.Exec(sql).Error)
		})
	}
}

func TestAllSQLHasNoRetiredTables(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec(AllSQL()).Error)

	retired := []string{
		"t_trade_channels",
		"t_account_api_keys",
		"t_exchange_account_leverage",
		"t_exchange_account_snapshots",
		"t_target_positions",
		"t_trade_reservations",
		"t_trade_command_offsets",
		"t_trade_inbox",
		"t_execution_plans",
		"t_execution_slices",
		"t_trade_sagas",
		"t_rebalance_runs",
		"t_rebalance_legs",
		"t_trade_sync_cursors",
		"t_target_executions",
		"t_ledger_transactions",
		"t_ledger_entries",
		"t_trade_balance_projections",
		"t_paper_balance_projections",
	}
	for _, table := range retired {
		var count int64
		require.NoError(t, db.Raw(
			`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`,
			table,
		).Scan(&count).Error)
		require.Zero(t, count, table)
	}
}

func TestAllSQLForeignKeysAndIndexesAreValid(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec(`PRAGMA foreign_keys = ON`).Error)
	require.NoError(t, db.Exec(AllSQL()).Error)

	var violations []struct {
		Table string
		RowID int64
	}
	require.NoError(t, db.Raw(`PRAGMA foreign_key_check`).Scan(&violations).Error)
	require.Empty(t, violations)

	var indexCount int64
	require.NoError(t, db.Raw(`
		SELECT COUNT(*)
		FROM sqlite_master
		WHERE type = 'index' AND sql IS NOT NULL
	`).Scan(&indexCount).Error)
	require.GreaterOrEqual(t, indexCount, int64(10))
}

func TestAllSQLDefinesApprovedIdentityScopes(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec(AllSQL()).Error)

	tests := []struct {
		table   string
		columns []string
	}{
		{"t_trading_accounts", []string{"c_space_id", "c_trading_account_id"}},
		{"t_trading_accounts", []string{"c_space_id", "c_name"}},
		{"t_trade_instruments", []string{"c_exchange", "c_environment", "c_market_type", "c_exchange_symbol"}},
		{"t_trade_orders", []string{"c_space_id", "c_order_id"}},
		{"t_trade_orders", []string{"c_space_id", "c_trading_account_id", "c_market_type", "c_client_order_id"}},
		{"t_trade_orders", []string{"c_space_id", "c_trading_account_id", "c_exchange_cloid"}},
		{"t_order_fills", []string{"c_space_id", "c_trading_account_id", "c_market_type", "c_exchange_symbol", "c_exchange_trade_id"}},
		{"t_trading_positions", []string{"c_space_id", "c_trading_account_id", "c_market_type", "c_exchange_symbol", "c_position_side"}},
		{"t_trading_position_tombstones", []string{"c_space_id", "c_trading_account_id", "c_market_type", "c_exchange_symbol", "c_position_side"}},
		{"t_trade_wallet_transfers", []string{"c_space_id", "c_transfer_id"}},
		{"t_trade_wallet_transfers", []string{"c_space_id", "c_trading_account_id", "c_client_ref"}},
		{"t_trade_blocked_instruments", []string{"c_exchange", "c_market_type", "c_exchange_symbol"}},
		{"t_trading_accounts", []string{"c_exchange", "c_live_environment", "c_credential_secret_id"}},
		{"t_logical_accounts", []string{"c_space_id", "c_logical_account_id"}},
		{"t_logical_accounts", []string{"c_space_id", "c_name"}},
		{"t_logical_account_members", []string{"c_space_id", "c_logical_account_id", "c_trading_account_id"}},
		{"t_logical_account_members", []string{"c_space_id", "c_trading_account_id"}},
		{"t_logical_account_targets", []string{"c_space_id", "c_logical_account_id"}},
		{"t_paper_corporate_actions", []string{"c_space_id", "c_trading_account_id", "c_instrument_id", "c_trade_date"}},
		{"t_logical_account_targets", []string{"c_space_id", "c_target_id"}},
		{"t_operator_actions", []string{"c_space_id", "c_action_id"}},
		{"t_paper_asset_balances", []string{"c_space_id", "c_trading_account_id", "c_asset"}},
		{"t_cashflows", []string{"c_space_id", "c_cashflow_id"}},
		{"t_cashflows", []string{"c_space_id", "c_trading_account_id", "c_source", "c_exchange_ref_id"}},
		{"t_portfolio_tags", []string{"c_space_id", "c_tag_id"}},
		{"t_portfolio_tags", []string{"c_space_id", "c_name"}},
		{"t_portfolio_tag_members", []string{"c_space_id", "c_tag_id", "c_logical_account_id"}},
		{"t_portfolio_digest_schedules", []string{"c_space_id", "c_schedule_id"}},
		{"t_portfolio_digest_schedules", []string{"c_space_id", "c_scope_type", "c_scope_id"}},
	}
	for _, tt := range tests {
		require.True(t, hasUniqueIndex(t, db, tt.table, tt.columns),
			"%s must have unique identity %v", tt.table, tt.columns)
	}
}

func TestInstrumentSchemaUsesApprovedSwapQuantityFields(t *testing.T) {
	sql := AllSQL()
	for _, column := range []string{
		"c_linear",
		"c_contract_value",
		"c_contract_value_asset",
		"c_exchange_quantity_step",
		"c_min_exchange_quantity",
	} {
		require.Contains(t, sql, column)
	}
	for _, retired := range []string{
		"c_contract_size",
		"c_quantity_step",
		"c_min_quantity",
	} {
		require.NotContains(t, sql, "\n    "+retired+" ")
	}
}

func TestLogicalAccountSchemaKeepsSettlementAssetAndEnvironmentWithoutAutomationColumn(t *testing.T) {
	sql := AllSQL()
	require.Contains(t, sql, "c_settlement_asset TEXT NOT NULL")
	require.Contains(t, sql, "c_live_environment TEXT NOT NULL")
	require.Contains(t, sql, "c_environment TEXT NOT NULL")
	require.Contains(t, sql, "c_execution_mode = 'PAPER'")
	require.NotContains(t, sql, "c_automation_state")
	require.NotContains(t, sql, "c_resumed_at")
	require.NotContains(t, sql, "c_control_state")
	require.NotContains(t, sql, "c_control_revision")
	require.NotContains(t, sql, "c_paused INTEGER")
	require.Contains(t, sql, "'REDUCE'")
	require.Contains(t, sql, "'DELIST_FLATTEN'")
	require.NotContains(t, sql, "c_market_type TEXT NOT NULL,\n    c_settlement_asset")
	// 实例与组合账户的归属只记在 Strategy：组合账户表不存归属与切换令牌。
	for _, retired := range []string{"c_owner_instance_id", "c_owner_session_id", "c_auth_fence"} {
		require.NotContains(t, sql, retired)
	}
}

func TestTradingAccountSchemaRestrictsMarketsAndCredentialUse(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec(AllSQL()).Error)

	insert := func(id, markets, mode, status string) error {
		return db.Exec(`
			INSERT INTO t_trading_accounts (
				c_space_id, c_trading_account_id, c_name, c_exchange, c_markets,
				c_execution_mode, c_live_environment, c_credential_secret_id,
				c_settlement_asset, c_account_mode, c_status
			) VALUES ('space', ?, ?, 'binance', ?, 'LIVE', 'PRODUCTION', 'secret-1', 'USDT', ?, ?)
		`, id, id, markets, mode, status).Error
	}
	require.NoError(t, insert("a1", "spot,swap", "BINANCE_STANDARD", "ENABLED"))
	// 同一把密钥只能有一个启用的实盘账户，跨空间也一样；停用的账户不占用。
	require.Error(t, insert("a2", "spot", "", "ENABLED"))
	require.NoError(t, insert("a3", "spot", "", "DISABLED"))
	require.Error(t, db.Exec(`UPDATE t_trading_accounts SET c_status = 'ENABLED' WHERE c_trading_account_id = 'a3'`).Error)
	require.Error(t, db.Exec(`
		INSERT INTO t_trading_accounts (
			c_space_id, c_trading_account_id, c_name, c_exchange, c_markets,
			c_execution_mode, c_live_environment, c_credential_secret_id,
			c_settlement_asset, c_status
		) VALUES ('other-space', 'a4', 'a4', 'binance', 'spot', 'LIVE', 'PRODUCTION', 'secret-1', 'USDT', 'ENABLED')
	`).Error)
	// 市场集合必须是有序的合法写法，账户类型只给加密货币实盘账户。
	require.Error(t, insert("a5", "SWAP,SPOT", "", "DISABLED"))
	require.Error(t, insert("a6", "equity", "OKX_UNIFIED", "DISABLED"))
	require.Error(t, insert("a7", "spot", "UNKNOWN_MODE", "DISABLED"))
}

func TestExecutionSchemaKeysIncludeMarket(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec(AllSQL()).Error)
	require.NoError(t, db.Exec(`PRAGMA foreign_keys = OFF`).Error)

	// 币安现货和合约的代码同名，订单号、成交号是两套独立序列：不同市场的记录必须能共存，同市场重复仍被拒绝。
	for _, market := range []string{"spot", "swap"} {
		require.NoError(t, db.Exec(`
			INSERT INTO t_trade_orders (
				c_space_id, c_order_id, c_trading_account_id, c_client_order_id, c_exchange_order_id,
				c_exchange, c_market_type, c_instrument_id, c_exchange_symbol, c_order_type, c_side,
				c_quantity, c_reference_price, c_reference_price_at, c_owner_type, c_owner_id, c_state
			) VALUES ('s', ?, 'a', ?, '100', 'binance', ?, 'BTC-USDT', 'BTCUSDT', 'MARKET', 'BUY',
				'1', '1', 1, 'EXTERNAL', 'x', 'OPEN')
		`, "order-"+market, "client-"+market, market).Error)
		require.NoError(t, db.Exec(`
			INSERT INTO t_order_fills (
				c_space_id, c_fill_id, c_exchange_trade_id, c_order_id, c_trading_account_id,
				c_exchange, c_market_type, c_instrument_id, c_exchange_symbol, c_side, c_price,
				c_quantity, c_traded_at
			) VALUES ('s', ?, '7', ?, 'a', 'binance', ?, 'BTC-USDT', 'BTCUSDT', 'BUY', '1', '1', 1)
		`, "fill-"+market, "order-"+market, market).Error)
		require.NoError(t, db.Exec(`
			INSERT INTO t_trading_positions (c_space_id, c_trading_account_id, c_market_type, c_instrument_id, c_exchange_symbol, c_position_side)
			VALUES ('s', 'a', ?, 'BTC-USDT', 'BTCUSDT', 'NET')
		`, market).Error)
		require.NoError(t, db.Exec(`
			INSERT INTO t_trading_position_tombstones (c_space_id, c_trading_account_id, c_market_type, c_exchange_symbol, c_position_side)
			VALUES ('s', 'a', ?, 'BTCUSDT', 'NET')
		`, market).Error)
	}
	require.Error(t, db.Exec(`
		INSERT INTO t_trade_orders (
			c_space_id, c_order_id, c_trading_account_id, c_client_order_id, c_exchange_order_id,
			c_exchange, c_market_type, c_instrument_id, c_exchange_symbol, c_order_type, c_side,
			c_quantity, c_reference_price, c_reference_price_at, c_owner_type, c_owner_id, c_state
		) VALUES ('s', 'order-dup', 'a', 'client-dup', '100', 'binance', 'spot', 'BTC-USDT', 'BTCUSDT',
			'MARKET', 'BUY', '1', '1', 1, 'EXTERNAL', 'x', 'OPEN')
	`).Error)
	require.Error(t, db.Exec(`
		INSERT INTO t_order_fills (
			c_space_id, c_fill_id, c_exchange_trade_id, c_order_id, c_trading_account_id,
			c_exchange, c_market_type, c_instrument_id, c_exchange_symbol, c_side, c_price,
			c_quantity, c_traded_at
		) VALUES ('s', 'fill-dup', '7', 'order-SPOT', 'a', 'binance', 'spot', 'BTC-USDT', 'BTCUSDT', 'BUY', '1', '1', 1)
	`).Error)
}

func TestOrderSchemaAcceptsSystemOwnerOnlyWithLogicalAccount(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec(AllSQL()).Error)
	require.NoError(t, db.Exec(`PRAGMA foreign_keys = OFF`).Error)

	insert := func(logicalAccountID any, instanceID any) error {
		return db.Exec(`
			INSERT INTO t_trade_orders (
				c_space_id, c_order_id, c_trading_account_id, c_client_order_id, c_exchange,
				c_market_type, c_instrument_id, c_exchange_symbol, c_order_type, c_side, c_quantity,
				c_reference_price, c_reference_price_at, c_owner_type, c_owner_id,
				c_logical_account_id, c_instance_id, c_state
			) VALUES ('s', lower(hex(randomblob(4))), 'a', lower(hex(randomblob(4))), 'binance',
				'spot', 'BNB-USDT', 'BNBUSDT', 'MARKET', 'BUY', '1', '1', 1, 'SYSTEM', 'bnb-topup', ?, ?, 'OPEN')
		`, logicalAccountID, instanceID).Error
	}
	require.NoError(t, insert("logical-1", nil))
	require.Error(t, insert(nil, nil))
	require.Error(t, insert("logical-1", "runner-1"))
}

func TestNewTablesRejectInvalidRows(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec(AllSQL()).Error)
	require.NoError(t, db.Exec(`PRAGMA foreign_keys = OFF`).Error)

	require.NoError(t, db.Exec(`
		INSERT INTO t_trade_blocked_instruments (c_exchange, c_market_type, c_exchange_symbol, c_scope, c_reason, c_delist_id, c_blocked_at)
		VALUES ('binance', 'spot', 'FOOUSDT', 'ALL', '交易所公告下架', 'd1', 1)
	`).Error)
	require.Error(t, db.Exec(`
		INSERT INTO t_trade_blocked_instruments (c_exchange, c_market_type, c_exchange_symbol, c_scope, c_reason, c_delist_id, c_blocked_at)
		VALUES ('binance', 'spot', 'FOOUSDT', 'ALL', '重复', 'd2', 2)
	`).Error)
	// 同名代码在另一个市场是另一条记录。
	require.NoError(t, db.Exec(`
		INSERT INTO t_trade_blocked_instruments (c_exchange, c_market_type, c_exchange_symbol, c_scope, c_reason, c_delist_id, c_blocked_at)
		VALUES ('binance', 'swap', 'FOOUSDT', 'PAPER_ONLY', '永续下架', 'd3', 3)
	`).Error)

	transfer := func(id, direction, state string) error {
		return db.Exec(`
			INSERT INTO t_trade_wallet_transfers (
				c_space_id, c_transfer_id, c_trading_account_id, c_logical_account_id, c_target_id,
				c_direction, c_asset, c_amount, c_client_ref, c_state, c_requested_at
			) VALUES ('s', ?, 'a', 'l', 'target-1', ?, 'USDT', '100', ?, ?, 1)
		`, id, direction, "ref-"+id, state).Error
	}
	require.NoError(t, transfer("t1", "TO_SPOT", "PENDING"))
	require.NoError(t, transfer("t2", "TO_FUTURES", "COMPLETED"))
	require.Error(t, transfer("t3", "WITHDRAW", "PENDING"))
	require.Error(t, transfer("t4", "TO_SPOT", "UNKNOWN"))
	require.Error(t, db.Exec(`
		INSERT INTO t_trade_wallet_transfers (
			c_space_id, c_transfer_id, c_trading_account_id, c_logical_account_id, c_target_id,
			c_direction, c_asset, c_amount, c_client_ref, c_capped, c_state, c_requested_at
		) VALUES ('s', 't5', 'a', 'l', 'target-1', 'TO_SPOT', 'USDT', '100', 'ref-t5', 2, 'PENDING', 1)
	`).Error, "封顶标记只能是 0 或 1")
	require.NoError(t, db.Exec(`
		INSERT INTO t_trade_wallet_transfers (
			c_space_id, c_transfer_id, c_trading_account_id, c_logical_account_id, c_target_id,
			c_direction, c_asset, c_amount, c_client_ref, c_state, c_failure_kind, c_requested_at
		) VALUES ('s', 't6', 'a', 'l', 'target-1', 'TO_SPOT', 'USDT', '100', 'ref-t6', 'FAILED', 'NOT_SENT', 1)
	`).Error)
	require.Error(t, db.Exec(`
		INSERT INTO t_trade_wallet_transfers (
			c_space_id, c_transfer_id, c_trading_account_id, c_logical_account_id, c_target_id,
			c_direction, c_asset, c_amount, c_client_ref, c_state, c_failure_kind, c_requested_at
		) VALUES ('s', 't7', 'a', 'l', 'target-1', 'TO_SPOT', 'USDT', '100', 'ref-t7', 'PENDING', 'NOT_SENT', 1)
	`).Error, "非失败状态不能写 failure_kind")
}

func TestAllSQLDefinesMtimeTriggersAndNewIndexes(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec(AllSQL()).Error)

	var triggers []string
	require.NoError(t, db.Raw(`
		SELECT name
		FROM sqlite_master
		WHERE type = 'trigger'
		ORDER BY name
	`).Scan(&triggers).Error)
	wantTriggers := []string{
		"trg_t_cashflows_mtime",
		"trg_t_logical_account_equity_points_mtime",
		"trg_t_logical_account_members_mtime",
		"trg_t_logical_account_targets_mtime",
		"trg_t_logical_accounts_mtime",
		"trg_t_portfolio_digest_schedules_mtime",
		"trg_t_portfolio_tags_mtime",
		"trg_t_risk_events_mtime",
		"trg_t_risk_settings_mtime",
		"trg_t_risk_total_events_mtime",
		"trg_t_risk_total_settings_mtime",
		"trg_t_trade_instruments_mtime",
		"trg_t_trade_orders_mtime",
		"trg_t_trade_wallet_transfers_mtime",
		"trg_t_trading_accounts_mtime",
		"trg_t_trading_positions_mtime",
	}
	require.Equal(t, wantTriggers, triggers)

	var indexes []string
	require.NoError(t, db.Raw(`
		SELECT name
		FROM sqlite_master
		WHERE type = 'index' AND name IN (
			'idx_target_history_valid_until',
			'idx_operator_actions_logical_source',
			'idx_cashflows_logical_time',
			'uk_cashflows_exchange_ref',
			'idx_portfolio_tag_members_logical',
			'ux_t_risk_events_active',
			'idx_t_risk_events_account',
			'ux_t_risk_total_events_active',
			'idx_t_risk_total_events_scope',
			'ux_t_trade_orders_exchange_cloid'
		)
		ORDER BY name
	`).Scan(&indexes).Error)
	require.Equal(t, []string{
		"idx_cashflows_logical_time",
		"idx_operator_actions_logical_source",
		"idx_portfolio_tag_members_logical",
		"idx_t_risk_events_account",
		"idx_t_risk_total_events_scope",
		"idx_target_history_valid_until",
		"uk_cashflows_exchange_ref",
		"ux_t_risk_events_active",
		"ux_t_risk_total_events_active",
		"ux_t_trade_orders_exchange_cloid",
	}, indexes)

	sql := AllSQL()
	require.NotContains(t, sql, "DATETIME")
	require.NotContains(t, sql, "CURRENT_TIMESTAMP")
	require.Contains(t, sql, "c_created_at INTEGER NOT NULL")
	require.Contains(t, sql, "c_updated_at INTEGER NOT NULL")
	require.Contains(t, sql, "c_acked_margin_action_id TEXT NOT NULL DEFAULT ''")
	require.Contains(t, sql, "c_reject_code TEXT NOT NULL DEFAULT ''")
	require.Contains(t, sql, "c_failure_kind TEXT NOT NULL DEFAULT ''")
}

func TestCashflowAndPortfolioSchemaConstraints(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec(`PRAGMA foreign_keys = ON`).Error)
	require.NoError(t, db.Exec(AllSQL()).Error)

	require.NoError(t, db.Exec(`
		INSERT INTO t_logical_accounts (c_space_id, c_logical_account_id, c_name, c_environment, c_settlement_asset)
		VALUES ('crypto', 'la-1', '组合一', 'PAPER', 'USDT')
	`).Error)

	// 两条非交易所现金流（c_exchange_ref_id 为空串）可以共存；非空流水号在同 (space, account, source, ref) 下去重。
	for _, id := range []string{"cf-1", "cf-2"} {
		require.NoError(t, db.Exec(`
			INSERT INTO t_cashflows (
				c_space_id, c_cashflow_id, c_logical_account_id, c_source,
				c_asset, c_amount, c_value, c_valuation_source, c_occurred_at
			) VALUES ('crypto', ?, 'la-1', 'MANUAL', 'USDT', '100', '100', 'MANUAL_INPUT', 1700000000000)
		`, id).Error)
	}
	require.NoError(t, db.Exec(`
		INSERT INTO t_cashflows (
			c_space_id, c_cashflow_id, c_logical_account_id, c_trading_account_id, c_source,
			c_asset, c_amount, c_value, c_valuation_source, c_exchange_ref_id, c_occurred_at
		) VALUES ('crypto', 'cf-ex-1', 'la-1', 'ta-1', 'EXCHANGE_DEPOSIT', 'USDT', '50', '50', 'SETTLEMENT_PARITY', 'tx-1', 1700000001000)
	`).Error)
	require.Error(t, db.Exec(`
		INSERT INTO t_cashflows (
			c_space_id, c_cashflow_id, c_logical_account_id, c_trading_account_id, c_source,
			c_asset, c_amount, c_value, c_valuation_source, c_exchange_ref_id, c_occurred_at
		) VALUES ('crypto', 'cf-ex-2', 'la-1', 'ta-1', 'EXCHANGE_DEPOSIT', 'USDT', '50', '50', 'SETTLEMENT_PARITY', 'tx-1', 1700000002000)
	`).Error, "相同交易所流水号必须去重")

	// 非法来源、非法估值来源、非法状态、非正发生时间、空资产与不存在的组合均应被拒绝。
	require.Error(t, db.Exec(`
		INSERT INTO t_cashflows (
			c_space_id, c_cashflow_id, c_logical_account_id, c_source,
			c_asset, c_amount, c_value, c_valuation_source, c_occurred_at
		) VALUES ('crypto', 'cf-bad-src', 'la-1', 'UNKNOWN', 'USDT', '10', '10', 'MANUAL_INPUT', 1)
	`).Error)
	require.Error(t, db.Exec(`
		INSERT INTO t_cashflows (
			c_space_id, c_cashflow_id, c_logical_account_id, c_source,
			c_asset, c_amount, c_value, c_valuation_source, c_occurred_at
		) VALUES ('crypto', 'cf-bad-val', 'la-1', 'MANUAL', 'USDT', '10', '10', 'BAD', 1)
	`).Error)
	require.Error(t, db.Exec(`
		INSERT INTO t_cashflows (
			c_space_id, c_cashflow_id, c_logical_account_id, c_source,
			c_asset, c_amount, c_value, c_valuation_source, c_occurred_at, c_status
		) VALUES ('crypto', 'cf-bad-st', 'la-1', 'MANUAL', 'USDT', '10', '10', 'MANUAL_INPUT', 1, 'DELETED')
	`).Error)
	require.Error(t, db.Exec(`
		INSERT INTO t_cashflows (
			c_space_id, c_cashflow_id, c_logical_account_id, c_source,
			c_asset, c_amount, c_value, c_valuation_source, c_occurred_at
		) VALUES ('crypto', 'cf-bad-ts', 'la-1', 'MANUAL', 'USDT', '10', '10', 'MANUAL_INPUT', 0)
	`).Error)
	require.Error(t, db.Exec(`
		INSERT INTO t_cashflows (
			c_space_id, c_cashflow_id, c_logical_account_id, c_source,
			c_asset, c_amount, c_value, c_valuation_source, c_occurred_at
		) VALUES ('crypto', 'cf-empty-asset', 'la-1', 'MANUAL', '', '10', '10', 'MANUAL_INPUT', 1)
	`).Error)
	require.Error(t, db.Exec(`
		INSERT INTO t_cashflows (
			c_space_id, c_cashflow_id, c_logical_account_id, c_source,
			c_asset, c_amount, c_value, c_valuation_source, c_occurred_at
		) VALUES ('crypto', 'cf-empty-amount', 'la-1', 'MANUAL', 'USDT', '', '10', 'MANUAL_INPUT', 1)
	`).Error)
	require.Error(t, db.Exec(`
		INSERT INTO t_cashflows (
			c_space_id, c_cashflow_id, c_logical_account_id, c_source,
			c_asset, c_amount, c_value, c_valuation_source, c_occurred_at
		) VALUES ('crypto', 'cf-empty-value', 'la-1', 'MANUAL', 'USDT', '10', '', 'MANUAL_INPUT', 1)
	`).Error)
	require.Error(t, db.Exec(`
		INSERT INTO t_cashflows (
			c_space_id, c_cashflow_id, c_logical_account_id, c_source,
			c_asset, c_amount, c_value, c_valuation_source, c_occurred_at
		) VALUES ('crypto', 'cf-bad-fk', 'missing-la', 'MANUAL', 'USDT', '10', '10', 'MANUAL_INPUT', 1)
	`).Error)

	// 标签、标签成员级联删除与日报计划约束。
	require.NoError(t, db.Exec(`INSERT INTO t_portfolio_tags (c_space_id, c_tag_id, c_name) VALUES ('crypto', 'tag-1', '趋势组')`).Error)
	require.Error(t, db.Exec(`INSERT INTO t_portfolio_tags (c_space_id, c_tag_id, c_name) VALUES ('crypto', 'tag-2', '趋势组')`).Error, "同空间标签名唯一")
	require.Error(t, db.Exec(`INSERT INTO t_portfolio_tags (c_space_id, c_tag_id, c_name) VALUES ('crypto', 'tag-3', '')`).Error, "标签名不能为空")
	require.NoError(t, db.Exec(`INSERT INTO t_portfolio_tag_members (c_space_id, c_tag_id, c_logical_account_id) VALUES ('crypto', 'tag-1', 'la-1')`).Error)
	require.NoError(t, db.Exec(`DELETE FROM t_portfolio_tags WHERE c_space_id = 'crypto' AND c_tag_id = 'tag-1'`).Error)
	var remaining int64
	require.NoError(t, db.Raw(`SELECT COUNT(*) FROM t_portfolio_tag_members`).Scan(&remaining).Error)
	require.Zero(t, remaining, "删标签应级联删除成员")

	require.NoError(t, db.Exec(`
		INSERT INTO t_portfolio_digest_schedules (c_space_id, c_schedule_id, c_scope_type, c_scope_id, c_send_time)
		VALUES ('crypto', 'sch-1', 'SPACE', 'PAPER', '08:00')
	`).Error)
	require.Error(t, db.Exec(`
		INSERT INTO t_portfolio_digest_schedules (c_space_id, c_schedule_id, c_scope_type, c_scope_id, c_send_time)
		VALUES ('crypto', 'sch-2', 'SPACE', 'PAPER', '09:00')
	`).Error, "同空间同范围唯一")
	require.Error(t, db.Exec(`
		INSERT INTO t_portfolio_digest_schedules (c_space_id, c_schedule_id, c_scope_type, c_scope_id, c_send_time)
		VALUES ('crypto', 'sch-3', 'INVALID', 'PAPER', '08:00')
	`).Error)
	require.Error(t, db.Exec(`
		INSERT INTO t_portfolio_digest_schedules (c_space_id, c_schedule_id, c_scope_type, c_scope_id, c_send_time)
		VALUES ('crypto', 'sch-4', 'TAG', 'tag-1', '8:00')
	`).Error, "send_time 必须长度 5")
}

func hasUniqueIndex(t *testing.T, db *gorm.DB, table string, want []string) bool {
	t.Helper()
	var indexes []struct {
		Name   string `gorm:"column:name"`
		Unique int    `gorm:"column:unique"`
	}
	require.NoError(t, db.Raw(fmt.Sprintf(`PRAGMA index_list(%q)`, table)).Scan(&indexes).Error)
	for _, index := range indexes {
		if index.Unique != 1 {
			continue
		}
		var columns []struct {
			Name string `gorm:"column:name"`
		}
		require.NoError(t,
			db.Raw(fmt.Sprintf(`PRAGMA index_info(%q)`, index.Name)).Scan(&columns).Error)
		got := make([]string, 0, len(columns))
		for _, column := range columns {
			got = append(got, column.Name)
		}
		if fmt.Sprint(got) == fmt.Sprint(want) {
			return true
		}
	}
	return false
}

// 风控触发记录：同一组合同一规则最多一条未解除记录；解除时间与来源必须成对出现。
func TestRiskSchemaConstraints(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec(`PRAGMA foreign_keys = ON`).Error)
	require.NoError(t, db.Exec(AllSQL()).Error)
	require.NoError(t, db.Exec(`
		INSERT INTO t_logical_accounts (c_space_id, c_logical_account_id, c_name, c_environment, c_settlement_asset)
		VALUES ('crypto', 'la-1', '组合一', 'PAPER', 'USDT')
	`).Error)
	insert := func(id, rule, action string) error {
		return db.Exec(`
			INSERT INTO t_risk_events (
				c_space_id, c_event_id, c_logical_account_id, c_rule, c_action, c_limit, c_observed,
				c_base_time, c_base_equity, c_net_cashflow, c_equity, c_triggered_at
			) VALUES ('crypto', ?, 'la-1', ?, ?, '0.05', '0.06', 1, '100', '0', '94', 2)
		`, id, rule, action).Error
	}
	require.NoError(t, insert("e1", "daily_loss_ratio", "PAUSE"))
	require.Error(t, insert("e2", "daily_loss_ratio", "ALERT"), "同一规则只能有一条未解除记录")
	require.NoError(t, insert("e3", "drawdown", "PAUSE_FLATTEN"), "其他规则不受影响")
	require.Error(t, insert("e4", "daily_loss_amount", "STOP"), "动作不在取值范围内")
	require.Error(t, db.Exec(`UPDATE t_risk_events SET c_released_at = 3 WHERE c_event_id = 'e1'`).Error, "解除时间与来源要成对")
	require.NoError(t, db.Exec(`UPDATE t_risk_events SET c_released_at = 3, c_release_source = 'USER' WHERE c_event_id = 'e1'`).Error)
	require.NoError(t, insert("e5", "daily_loss_ratio", "ALERT"), "解除后可以再记一条")
	require.Error(t, db.Exec(`
		INSERT INTO t_risk_events (
			c_space_id, c_event_id, c_logical_account_id, c_rule, c_action, c_limit, c_observed,
			c_base_time, c_base_equity, c_net_cashflow, c_equity, c_triggered_at
		) VALUES ('crypto', 'e6', 'missing', 'drawdown', 'PAUSE', '0.2', '0.3', 1, '100', '0', '70', 2)
	`).Error, "组合必须存在")
	require.Error(t, db.Exec(`INSERT INTO t_risk_settings (c_space_id, c_rules_json) VALUES ('crypto', '[]')`).Error)
	require.NoError(t, db.Exec(`INSERT INTO t_risk_settings (c_space_id, c_rules_json) VALUES ('crypto', '{}')`).Error)

	// 全部组合风控设置与触发记录按（空间，环境，结算币）分桶独立。
	require.NoError(t, db.Exec(`
		INSERT INTO t_risk_total_settings (c_space_id, c_environment, c_settlement_asset, c_rules_json)
		VALUES ('crypto', 'PRODUCTION', 'USDT', '{}'), ('crypto', 'PRODUCTION', 'USDC', '{}')
	`).Error)
	require.Error(t, db.Exec(`
		INSERT INTO t_risk_total_settings (c_space_id, c_environment, c_settlement_asset, c_rules_json)
		VALUES ('crypto', 'PRODUCTION', '', '{}')
	`).Error, "结算币不能为空")
	require.Error(t, db.Exec(`
		INSERT INTO t_risk_total_settings (c_space_id, c_environment, c_settlement_asset, c_rules_json)
		VALUES ('crypto', 'PRODUCTION', 'usdc', '{}')
	`).Error, "结算币必须大写规范化")
	require.Error(t, db.Exec(`
		INSERT INTO t_risk_total_settings (c_space_id, c_environment, c_settlement_asset, c_rules_json)
		VALUES ('crypto', 'PRODUCTION', ' USDC ', '{}')
	`).Error, "结算币不能包含首尾空白")

	insertTotal := func(id, asset, rule string) error {
		return db.Exec(`
			INSERT INTO t_risk_total_events (
				c_space_id, c_event_id, c_environment, c_settlement_asset, c_rule, c_action,
				c_limit, c_observed, c_base_time, c_base_equity, c_net_cashflow, c_equity, c_triggered_at
			) VALUES ('crypto', ?, 'PRODUCTION', ?, ?, 'PAUSE', '0.05', '0.06', 1, '100', '0', '94', 2)
		`, id, asset, rule).Error
	}
	require.NoError(t, insertTotal("te-usdt", "USDT", "daily_loss_ratio"))
	require.NoError(t, insertTotal("te-usdc", "USDC", "daily_loss_ratio"), "不同结算币分桶同规则可并存")
	require.Error(t, insertTotal("te-usdt-dup", "USDT", "daily_loss_ratio"), "同一结算币分桶同规则最多一条未解除记录")
	require.Error(t, insertTotal("te-empty", "", "daily_loss_ratio"), "结算币不能为空")
	require.Error(t, insertTotal("te-lower", "usdt", "daily_loss_ratio"), "总风控事件结算币必须大写规范化")
	require.Error(t, insertTotal("te-padded", " USDT ", "daily_loss_ratio"), "总风控事件结算币不能含首尾空白")

	// t_trading_accounts 与 t_logical_accounts 同样约束 c_settlement_asset 大写且无首尾空白。
	require.Error(t, db.Exec(`
		INSERT INTO t_logical_accounts (c_space_id, c_logical_account_id, c_name, c_environment, c_settlement_asset)
		VALUES ('crypto', 'la-lower', '小写组合', 'PAPER', 'usdc')
	`).Error, "组合表结算币必须大写")
	require.Error(t, db.Exec(`
		INSERT INTO t_logical_accounts (c_space_id, c_logical_account_id, c_name, c_environment, c_settlement_asset)
		VALUES ('crypto', 'la-padded', '空白组合', 'PAPER', ' USDC ')
	`).Error, "组合表结算币不能含空白")
	require.Error(t, db.Exec(`
		INSERT INTO t_trading_accounts (
			c_space_id, c_trading_account_id, c_name, c_exchange, c_markets,
			c_execution_mode, c_live_environment, c_credential_secret_id,
			c_settlement_asset, c_status
		) VALUES ('crypto', 'ta-lower', '小写账户', 'hyperliquid', 'swap', 'PAPER', '', '', 'usdc', 'ENABLED')
	`).Error, "交易账户表结算币必须大写")
	require.Error(t, db.Exec(`
		INSERT INTO t_trading_accounts (
			c_space_id, c_trading_account_id, c_name, c_exchange, c_markets,
			c_execution_mode, c_live_environment, c_credential_secret_id,
			c_settlement_asset, c_status
		) VALUES ('crypto', 'ta-padded', '空白账户', 'hyperliquid', 'swap', 'PAPER', '', '', ' USDC ', 'ENABLED')
	`).Error, "交易账户表结算币不能含空白")
}

func TestExecutionSchemaCloidConstraints(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec(AllSQL()).Error)
	require.NoError(t, db.Exec(`PRAGMA foreign_keys = OFF`).Error)

	insertOrder := func(orderID, clientID, cloid string) error {
		return db.Exec(`
			INSERT INTO t_trade_orders (
				c_space_id, c_order_id, c_trading_account_id, c_client_order_id, c_exchange_cloid,
				c_exchange, c_market_type, c_instrument_id, c_exchange_symbol, c_order_type, c_side,
				c_quantity, c_reference_price, c_reference_price_at, c_owner_type, c_owner_id, c_state
			) VALUES ('crypto', ?, 'hl-1', ?, ?, 'hyperliquid', 'swap', 'BTC-USDC-SWAP', 'BTC', 'LIMIT', 'BUY',
				'1', '100000', 1, 'EXTERNAL', 'x', 'OPEN')
		`, orderID, clientID, cloid).Error
	}
	validCloid := "0x0123456789abcdef0123456789abcdef"
	require.NoError(t, insertOrder("o1", "c1", validCloid))
	require.Error(t, insertOrder("o2", "c2", validCloid), "同账户相同非空 cloid 必须被唯一索引拦截")
	require.NoError(t, insertOrder("o3", "c3", ""), "空 cloid 允许共存")
	require.NoError(t, insertOrder("o4", "c4", ""), "多条空 cloid 允许共存")
	require.Error(t, insertOrder("o5", "c5", "0x0123456789ABCDEF0123456789ABCDEF"), "大写十六进制必须拒绝")
	require.Error(t, insertOrder("o5b", "c5b", "0xA123456789abcdef0123456789abcdef"), "单个大写十六进制字符必须拒绝")
	require.Error(t, insertOrder("o5c", "c5c", "0xzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"), "非十六进制小写字符必须拒绝")
	require.Error(t, insertOrder("o6", "c6", "0x1234"), "非 34 字符必须拒绝")
	require.Error(t, insertOrder("o7", "c7", "110123456789abcdef0123456789abcdef"), "非 0x 前缀必须拒绝")
}
