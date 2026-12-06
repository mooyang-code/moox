package portfolioscope

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

func newScopeStore(t *testing.T) *store.Store {
	t.Helper()
	tradeStore, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tradeStore.Close()) })
	return tradeStore
}

func seedLogical(t *testing.T, tradeStore *store.Store, id, env, asset string) {
	t.Helper()
	require.NoError(t, tradeStore.Transaction(context.Background(), func(tx *store.Tx) error {
		return tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "space-1", LogicalAccountID: id, Name: id,
			Environment: env, SettlementAsset: asset, ControlMode: string(store.ControlStrategy),
		})
	}))
}

// 范围写法的互斥提示按这次查询接受的写法拼：现金流只接受组合与标签，跨组合敞口只接受环境与标签。
func TestResolveRequiresExactlyOneAcceptedKind(t *testing.T) {
	ctx := context.Background()
	tradeStore := newScopeStore(t)
	for _, test := range []struct {
		name  string
		query Query
		want  string
	}{
		{
			"三选一都没给",
			Query{SpaceID: "space-1", Accepts: []Kind{KindLogical, KindTag, KindEnvironment}},
			"logical_account_id、tag_id 与 environment 必须三选一",
		},
		{
			"三选一给了两个",
			Query{
				SpaceID: "space-1", LogicalAccountID: "logical-1", TagID: "tag-1",
				Accepts: []Kind{KindLogical, KindTag, KindEnvironment},
			},
			"logical_account_id、tag_id 与 environment 必须三选一",
		},
		{
			"二选一都没给（环境与标签）",
			Query{SpaceID: "space-1", Accepts: []Kind{KindEnvironment, KindTag}},
			"environment 与 tag_id 必须二选一",
		},
		{
			"二选一都没给（组合与标签）",
			Query{SpaceID: "space-1", Accepts: []Kind{KindLogical, KindTag}},
			"logical_account_id 与 tag_id 必须二选一",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := Resolve(ctx, tradeStore, test.query)
			require.ErrorIs(t, err, store.ErrInvalidRecord)
			require.Contains(t, err.Error(), test.want)
		})
	}

	_, err := Resolve(ctx, tradeStore, Query{SpaceID: "", Accepts: []Kind{KindLogical}})
	require.ErrorContains(t, err, "space_id 不能为空")

	_, err = Resolve(ctx, tradeStore, Query{SpaceID: "space-1", Environment: "nowhere", Accepts: []Kind{KindEnvironment}})
	require.ErrorContains(t, err, "无效的账户环境")
}

// 只接受一种写法时提示“不能为空”，不拼成“一选一”。
func TestResolveSingleAcceptedKindReportsEmptyField(t *testing.T) {
	_, err := Resolve(context.Background(), newScopeStore(t), Query{
		SpaceID: "space-1", Accepts: []Kind{KindLogical},
	})
	require.ErrorIs(t, err, store.ErrInvalidRecord)
	require.ErrorContains(t, err, "logical_account_id 不能为空")
}

// 这次查询不接受的写法填了就报错，不能默默忽略——否则调用方以为按它过滤过了，拿到的却是别的范围。
func TestResolveRejectsUnacceptedKind(t *testing.T) {
	ctx := context.Background()
	tradeStore := newScopeStore(t)
	seedLogical(t, tradeStore, "logical-1", "PAPER", "USDT")

	_, err := Resolve(ctx, tradeStore, Query{
		SpaceID: "space-1", LogicalAccountID: "logical-1", TagID: "tag-1",
		Accepts: []Kind{KindLogical},
	})
	require.ErrorIs(t, err, store.ErrInvalidRecord)
	require.ErrorContains(t, err, "这里不支持按 tag_id 查询")

	_, err = Resolve(ctx, tradeStore, Query{
		SpaceID: "space-1", TagID: "tag-1", Environment: "PAPER",
		Accepts: []Kind{KindLogical, KindTag},
	})
	require.ErrorContains(t, err, "这里不支持按 environment 查询")
}

func TestResolveByEnvironmentNeedsSettlementAssetWhenMixed(t *testing.T) {
	ctx := context.Background()
	tradeStore := newScopeStore(t)
	seedLogical(t, tradeStore, "logical-usdt", "PAPER", "USDT")
	seedLogical(t, tradeStore, "logical-cny", "PAPER", "CNY")
	seedLogical(t, tradeStore, "logical-prod", "PRODUCTION", "USDT")

	_, err := Resolve(ctx, tradeStore, Query{
		SpaceID: "space-1", Environment: "PAPER", Accepts: []Kind{KindEnvironment},
	})
	require.ErrorIs(t, err, store.ErrInvalidRecord)
	require.ErrorContains(t, err, "CNY/USDT")

	scope, err := Resolve(ctx, tradeStore, Query{
		SpaceID: "space-1", Environment: "PAPER", SettlementAsset: "usdt", Accepts: []Kind{KindEnvironment},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"logical-usdt"}, scope.IDs)
	require.Equal(t, "PAPER", scope.Environment)
	require.Equal(t, "USDT", scope.SettlementAsset)

	// 环境里只有一种结算币时不必指定。
	scope, err = Resolve(ctx, tradeStore, Query{
		SpaceID: "space-1", Environment: "PRODUCTION", Accepts: []Kind{KindEnvironment},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"logical-prod"}, scope.IDs)
	require.Equal(t, "USDT", scope.SettlementAsset)
}

// 按标签解析：成员按组合 ID 升序，环境与结算币取第一个成员的。
func TestResolveByTag(t *testing.T) {
	ctx := context.Background()
	tradeStore := newScopeStore(t)
	seedLogical(t, tradeStore, "logical-b", "PAPER", "USDT")
	seedLogical(t, tradeStore, "logical-a", "PAPER", "USDT")
	require.NoError(t, tradeStore.Transaction(ctx, func(tx *store.Tx) error {
		if err := tx.CreatePortfolioTag(store.PortfolioTagRecord{
			SpaceID: "space-1", TagID: "tag-1", Name: "组合标签",
		}); err != nil {
			return err
		}
		return tx.SetPortfolioTagMembers("space-1", "tag-1", []string{"logical-b", "logical-a"})
	}))

	scope, err := Resolve(ctx, tradeStore, Query{
		SpaceID: "space-1", TagID: "tag-1", Accepts: []Kind{KindLogical, KindTag},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"logical-a", "logical-b"}, scope.IDs, "按组合 ID 升序")
	require.Len(t, scope.ByID, 2)
	require.Equal(t, "PAPER", scope.Environment)
	require.Equal(t, "USDT", scope.SettlementAsset)
}
