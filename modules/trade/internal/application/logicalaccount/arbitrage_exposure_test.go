package logicalaccount

import (
	"context"
	"testing"

	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

// hedgePosition 给账户写一笔 BTC 永续空单（套利底仓的对冲腿）。
func hedgePosition(t *testing.T, tradeStore *store.Store, accountID string) {
	t.Helper()
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.UpsertPosition(store.PositionRecord{
			SpaceID: "space-1", TradingAccountID: accountID, MarketType: "swap",
			ExchangeSymbol: "BTCUSDT", PositionSide: "NET", SignedQuantity: "-1",
			Leverage: "5", MarginMode: "CROSS", ExchangeUpdatedAt: 1_900,
		})
	}))
}

func setArbitrageBase(t *testing.T, tradeStore *store.Store) {
	t.Helper()
	require.NoError(t, tradeStore.DBForTest().Exec(`UPDATE t_logical_accounts
		SET c_fund_settings_json = '{"arbitrage_base_assets":["BTC"]}'
		WHERE c_logical_account_id = 'logical-1'`).Error)
}

// 套利底仓的对冲腿和清仓同一口径不算受管敞口：清仓后留下它，成员照样能移出。
func TestRemoveMemberIgnoresArbitrageHedge(t *testing.T) {
	service, tradeStore := logicalAccountServiceFixture(t)
	hedgePosition(t, tradeStore, "account-a")
	_, err := service.RemoveMember(context.Background(), "space-1", "logical-1", "account-a")
	require.ErrorIs(t, err, ErrRemovalHasExposure, "没设套利底仓时永续空单是受管持仓")

	setArbitrageBase(t, tradeStore)
	warning, err := service.RemoveMember(context.Background(), "space-1", "logical-1", "account-a")
	require.NoError(t, err)
	require.Empty(t, warning)
}

// 以停用状态新加入的成员还不在组合里，排除设置按要加入的组合读。
func TestAddDisabledMemberUsesTargetGroupSettings(t *testing.T) {
	service, tradeStore := logicalAccountServiceFixture(t)
	setArbitrageBase(t, tradeStore)
	hedgePosition(t, tradeStore, "account-b")
	require.NoError(t, addMember(context.Background(), service, AddMemberCommand{
		SpaceID: "space-1", LogicalAccountID: "logical-1", TradingAccountID: "account-b", Enabled: false, Priority: 2,
	}))
}
