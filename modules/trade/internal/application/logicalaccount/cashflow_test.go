package logicalaccount

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	equityapp "github.com/mooyang-code/moox/modules/trade/internal/application/equity"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/fundsettings"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

type refreshSyncer struct {
	store          *store.Store
	now            func() time.Time
	keepOldAccount map[string]bool
}

func (r refreshSyncer) SyncAccount(ctx context.Context, accountID string) error {
	if r.keepOldAccount[accountID] {
		return nil
	}
	acc, err := r.store.GetTradingAccountByID(ctx, accountID)
	if err != nil {
		return err
	}
	ts := r.now().UnixMilli()
	snap := acc.Snapshot
	snap.ExchangeUpdatedAt = ts
	return r.store.Transaction(ctx, func(tx *store.Tx) error {
		return tx.UpdateTradingAccountFacts(acc.SpaceID, acc.TradingAccountID, acc.FillCursors, snap, ts, ts)
	})
}

func TestStructuralCashflowsAndSameTransactionEquityRefresh(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	currentTime := time.Date(2026, 12, 1, 10, 0, 50, 0, time.UTC)
	nowFn := func() time.Time { return currentTime }

	// ta-2 的快照时间刻意设为比 ta-1 旧 20 秒，且 syncer 对 ta-2 保持其旧时间戳，用于验证同桶覆盖写入后来源时间取成员快照里最旧的那个。
	ta1Sync := currentTime.Add(-10 * time.Second).UnixMilli()
	ta2Sync := currentTime.Add(-30 * time.Second).UnixMilli()

	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		require.NoError(t, tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "crypto", TradingAccountID: "ta-1", Name: "账号一",
			Exchange: "binance", Markets: []string{"swap"}, ExecutionMode: "PAPER",
			SettlementAsset: "USDT", Status: "ENABLED", Ready: true,
			LastSyncAt: ta1Sync,
			Snapshot: store.TradingAccountSnapshot{
				Balances:          []store.AssetBalance{{Wallet: "UNIFIED", Asset: "USDT", Available: "10000", Total: "10000", Borrowed: "0"}},
				Equity:            "10000",
				AvailableFunds:    "10000",
				UsedMargin:        "0",
				UnrealizedPnL:     "0",
				ExchangeUpdatedAt: ta1Sync,
			},
		}))
		require.NoError(t, tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "crypto", TradingAccountID: "ta-2", Name: "账号二",
			Exchange: "binance", Markets: []string{"swap"}, ExecutionMode: "PAPER",
			SettlementAsset: "USDT", Status: "ENABLED", Ready: true,
			LastSyncAt: ta2Sync,
			Snapshot: store.TradingAccountSnapshot{
				Balances:          []store.AssetBalance{{Wallet: "UNIFIED", Asset: "USDT", Available: "5000", Total: "5000", Borrowed: "0"}},
				Equity:            "5000",
				AvailableFunds:    "5000",
				UsedMargin:        "0",
				UnrealizedPnL:     "0",
				ExchangeUpdatedAt: ta2Sync,
			},
		}))
		return tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", Name: "组合一",
			Environment: "PAPER", SettlementAsset: "USDT", PauseSource: store.PauseSourceUser, PauseReason: "测试暂停",
		})
	}))

	syncer := refreshSyncer{store: s, now: nowFn, keepOldAccount: map[string]bool{"ta-2": true}}
	eqSvc := &equityapp.Service{Store: s, Now: nowFn}
	svc := &Service{Store: s, Syncer: syncer, Equity: eqSvc, Now: nowFn}

	// 1. 首个成员以启用状态加入：记 MEMBER_JOIN +10000，同桶权益点刷新为 10000，ResolveLogicalAccountEquity 通过。
	_, err = svc.AddMember(ctx, AddMemberCommand{SpaceID: "crypto", LogicalAccountID: "la-1", TradingAccountID: "ta-1", Enabled: true, Priority: 1})
	require.NoError(t, err)

	cfs, err := s.ReadOnly().ListConfirmedCashflows(ctx, "crypto", []string{"la-1"})
	require.NoError(t, err)
	require.Len(t, cfs, 1)
	require.Equal(t, store.CashflowSourceMemberJoin, cfs[0].Source)
	require.Equal(t, "ta-1", cfs[0].TradingAccountID)
	require.Equal(t, "10000", cfs[0].Value)
	require.Equal(t, currentTime.UnixMilli(), cfs[0].OccurredAt)

	latest := latestLogicalEquityPoint(t, s)
	require.Equal(t, equityapp.MinuteBucket(currentTime), latest.BucketTime)
	require.Equal(t, "10000", latest.Equity)
	resolvedEq, _, err := eqSvc.ResolveLogicalAccountEquity(ctx, "crypto", "la-1")
	require.NoError(t, err)
	require.Equal(t, "10000", resolvedEq.String())

	// 2. 启用成员只调整优先级：不产生现金流。
	_, err = svc.AddMember(ctx, AddMemberCommand{SpaceID: "crypto", LogicalAccountID: "la-1", TradingAccountID: "ta-1", Enabled: true, Priority: 5})
	require.NoError(t, err)
	cfs, err = s.ReadOnly().ListConfirmedCashflows(ctx, "crypto", []string{"la-1"})
	require.NoError(t, err)
	require.Len(t, cfs, 1)

	// 3. 在同一分钟最后一次采样之后加入 ta-2：同一分钟桶的权益点必须刷新到 15000，
	// 来源时间写这次估值用的成员快照时间（取最旧的那个）。
	currentTime = currentTime.Add(5 * time.Second) // 10:00:55，仍在同一分钟桶
	_, err = svc.AddMember(ctx, AddMemberCommand{SpaceID: "crypto", LogicalAccountID: "la-1", TradingAccountID: "ta-2", Enabled: true, Priority: 2})
	require.NoError(t, err)

	cfs, err = s.ReadOnly().ListConfirmedCashflows(ctx, "crypto", []string{"la-1"})
	require.NoError(t, err)
	require.Len(t, cfs, 2)
	require.Equal(t, store.CashflowSourceMemberJoin, cfs[1].Source)
	require.Equal(t, "5000", cfs[1].Value)

	latest = latestLogicalEquityPoint(t, s)
	require.Equal(t, equityapp.MinuteBucket(currentTime), latest.BucketTime)
	require.Equal(t, "15000", latest.Equity)
	require.Equal(t, ta2Sync, latest.SourceTime, "来源时间取成员快照里最旧的那个")

	// 之后允许 ta-2 正常刷新同步时间。
	delete(syncer.keepOldAccount, "ta-2")

	// 4. 修改资金设置：加保证金币固定值 2000 -> 记 SETTINGS_ADJUST +2000，权益点刷新为 17000。
	currentTime = currentTime.Add(time.Minute) // 10:01:55
	_, err = svc.UpdateFundSettings(ctx, "crypto", "la-1", fundsettings.Document{
		MarginCoins: map[string]string{"BTC": "2000"},
	})
	require.NoError(t, err)
	cfs, err = s.ReadOnly().ListConfirmedCashflows(ctx, "crypto", []string{"la-1"})
	require.NoError(t, err)
	require.Len(t, cfs, 3)
	require.Equal(t, store.CashflowSourceSettingsAdjust, cfs[2].Source)
	require.Equal(t, "", cfs[2].TradingAccountID)
	require.Equal(t, "2000", cfs[2].Value)

	latest = latestLogicalEquityPoint(t, s)
	require.Equal(t, "17000", latest.Equity)

	// 5. 修改不影响受管权益的资金设置（仅改 ReserveRatio）：跳过估值，不记现金流。
	_, err = svc.UpdateFundSettings(ctx, "crypto", "la-1", fundsettings.Document{
		ReserveRatio: "0.05",
		MarginCoins:  map[string]string{"BTC": "2000"},
	})
	require.NoError(t, err)
	cfs, err = s.ReadOnly().ListConfirmedCashflows(ctx, "crypto", []string{"la-1"})
	require.NoError(t, err)
	require.Len(t, cfs, 3)

	// 6. 停用成员 ta-2 -> MEMBER_DISABLE -5000，权益点刷新为 12000。
	currentTime = currentTime.Add(time.Minute)
	_, err = svc.AddMember(ctx, AddMemberCommand{SpaceID: "crypto", LogicalAccountID: "la-1", TradingAccountID: "ta-2", Enabled: false, Priority: 2})
	require.NoError(t, err)
	cfs, err = s.ReadOnly().ListConfirmedCashflows(ctx, "crypto", []string{"la-1"})
	require.NoError(t, err)
	require.Len(t, cfs, 4)
	require.Equal(t, store.CashflowSourceMemberDisable, cfs[3].Source)
	require.Equal(t, "-5000", cfs[3].Value)
	latest = latestLogicalEquityPoint(t, s)
	require.Equal(t, "12000", latest.Equity)

	// 7. 移除已停用的成员 ta-2 -> 不重复记现金流。
	_, err = svc.RemoveMember(ctx, "crypto", "la-1", "ta-2")
	require.NoError(t, err)
	cfs, err = s.ReadOnly().ListConfirmedCashflows(ctx, "crypto", []string{"la-1"})
	require.NoError(t, err)
	require.Len(t, cfs, 4)

	// 8. 以停用状态重新加入 ta-2 再启用 -> 停用加入不记，启用时记 MEMBER_ENABLE +5000。
	_, err = svc.AddMember(ctx, AddMemberCommand{SpaceID: "crypto", LogicalAccountID: "la-1", TradingAccountID: "ta-2", Enabled: false, Priority: 2})
	require.NoError(t, err)
	cfs, err = s.ReadOnly().ListConfirmedCashflows(ctx, "crypto", []string{"la-1"})
	require.NoError(t, err)
	require.Len(t, cfs, 4)

	currentTime = currentTime.Add(time.Minute)
	_, err = svc.AddMember(ctx, AddMemberCommand{SpaceID: "crypto", LogicalAccountID: "la-1", TradingAccountID: "ta-2", Enabled: true, Priority: 2})
	require.NoError(t, err)
	cfs, err = s.ReadOnly().ListConfirmedCashflows(ctx, "crypto", []string{"la-1"})
	require.NoError(t, err)
	require.Len(t, cfs, 5)
	require.Equal(t, store.CashflowSourceMemberEnable, cfs[4].Source)
	require.Equal(t, "5000", cfs[4].Value)

	// 9. 依次移除 ta-2、ta-1；移除最后一个启用成员时组合受管权益归零（含 2000 保证金币），记 -12000 并把当前分钟桶刷新为 0，ResolveLogicalAccountEquity 拒绝。
	currentTime = currentTime.Add(time.Minute)
	_, err = svc.RemoveMember(ctx, "crypto", "la-1", "ta-2")
	require.NoError(t, err)
	currentTime = currentTime.Add(time.Minute)
	_, err = svc.RemoveMember(ctx, "crypto", "la-1", "ta-1")
	require.NoError(t, err)

	cfs, err = s.ReadOnly().ListConfirmedCashflows(ctx, "crypto", []string{"la-1"})
	require.NoError(t, err)
	require.Len(t, cfs, 7)
	require.Equal(t, store.CashflowSourceMemberLeave, cfs[5].Source)
	require.Equal(t, "-5000", cfs[5].Value)
	require.Equal(t, store.CashflowSourceMemberLeave, cfs[6].Source)
	require.Equal(t, "-12000", cfs[6].Value)

	latest = latestLogicalEquityPoint(t, s)
	require.Equal(t, equityapp.MinuteBucket(currentTime), latest.BucketTime)
	require.Equal(t, "0", latest.Equity)
	_, _, err = eqSvc.ResolveLogicalAccountEquity(ctx, "crypto", "la-1")
	require.Error(t, err, "无启用成员归零后目标换算必须拒绝")
}

func TestStructuralRefreshWritesPointAndRollsBackOnFailure(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	now := time.Date(2026, 12, 1, 10, 5, 30, 0, time.UTC)
	nowFn := func() time.Time { return now }

	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		// ta-ready 就绪，ta-unready 未就绪（Ready=false），ta-prod 实盘异构账号。
		require.NoError(t, tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "crypto", TradingAccountID: "ta-ready", Name: "就绪账号",
			Exchange: "binance", Markets: []string{"swap"}, ExecutionMode: "PAPER",
			SettlementAsset: "USDT", Status: "ENABLED", Ready: true, LastSyncAt: now.UnixMilli(),
			Snapshot: store.TradingAccountSnapshot{
				Balances:          []store.AssetBalance{{Wallet: "UNIFIED", Asset: "USDT", Available: "10000", Total: "10000"}},
				Equity:            "10000",
				AvailableFunds:    "10000",
				ExchangeUpdatedAt: now.UnixMilli(),
			},
		}))
		require.NoError(t, tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "crypto", TradingAccountID: "ta-unready", Name: "未就绪账号",
			Exchange: "binance", Markets: []string{"swap"}, ExecutionMode: "PAPER",
			SettlementAsset: "USDT", Status: "ENABLED", Ready: false, LastSyncAt: now.UnixMilli(),
			Snapshot: store.TradingAccountSnapshot{
				Balances:          []store.AssetBalance{{Wallet: "UNIFIED", Asset: "USDT", Available: "2000", Total: "2000"}},
				Equity:            "2000",
				AvailableFunds:    "2000",
				ExchangeUpdatedAt: now.UnixMilli(),
			},
		}))
		require.NoError(t, tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "crypto", TradingAccountID: "ta-prod", Name: "实盘异构",
			Exchange: "binance", Markets: []string{"swap"}, ExecutionMode: "LIVE", Environment: "PRODUCTION",
			CredentialSecretID: "sec-prod", SettlementAsset: "USDT", Status: "ENABLED", Ready: true, LastSyncAt: now.UnixMilli(),
		}))
		require.NoError(t, tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", Name: "组合一",
			Environment: "PAPER", SettlementAsset: "USDT", PauseSource: store.PauseSourceUser, PauseReason: "暂停",
		}))
		require.NoError(t, tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", TradingAccountID: "ta-ready", Enabled: true, Priority: 1,
		}))
		return tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", TradingAccountID: "ta-unready", Enabled: true, Priority: 2,
		})
	}))

	eqSvc := &equityapp.Service{Store: s, Now: nowFn}
	svc := &Service{Store: s, Syncer: noopAccountSyncer{}, Equity: eqSvc, Now: nowFn}

	// 1. 组合含未就绪成员 ta-unready：修改保证金币设置照常写现金流并刷新权益点；
	// 换算目标不读这张表，它自己重算并要求所有成员就绪，所以仍然拒绝。
	_, err = svc.UpdateFundSettings(ctx, "crypto", "la-1", fundsettings.Document{
		MarginCoins: map[string]string{"BTC": "1000"},
	})
	require.NoError(t, err)
	pt := latestLogicalEquityPoint(t, s)
	require.Equal(t, "13000", pt.Equity)
	require.Equal(t, now.UnixMilli(), pt.SourceTime, "来源时间写估值用的成员快照时间")
	_, _, err = eqSvc.ResolveLogicalAccountEquity(ctx, "crypto", "la-1")
	require.ErrorIs(t, err, equityapp.ErrLogicalEquityIncomplete, "含未就绪成员时换算目标必须拒绝")

	// 2. 异构成员入组失败：不写现金流也不改权益点。
	_, err = svc.AddMember(ctx, AddMemberCommand{SpaceID: "crypto", LogicalAccountID: "la-1", TradingAccountID: "ta-prod", Enabled: true})
	require.ErrorIs(t, err, store.ErrInvalidRecord)
	cfs, err := s.ReadOnly().ListConfirmedCashflows(ctx, "crypto", []string{"la-1"})
	require.NoError(t, err)
	require.Len(t, cfs, 1)

	// 3. 运行中的策略组合拒绝移出成员：不写现金流也不改权益点。
	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		return tx.ResumeLogicalAccount("crypto", "la-1")
	}))
	_, err = svc.RemoveMember(ctx, "crypto", "la-1", "ta-ready")
	require.ErrorContains(t, err, store.ErrMembershipChange.Error())
	cfs, err = s.ReadOnly().ListConfirmedCashflows(ctx, "crypto", []string{"la-1"})
	require.NoError(t, err)
	require.Len(t, cfs, 1)
	ptAfter := latestLogicalEquityPoint(t, s)
	require.Equal(t, "13000", ptAfter.Equity)
}

// latestLogicalEquityPoint 取组合 la-1 最后一个净值点（列表按桶时间升序）。
func latestLogicalEquityPoint(t *testing.T, s *store.Store) store.EquityPointRecord {
	t.Helper()
	points, err := s.ReadOnly().ListLogicalAccountEquityPoints(context.Background(), "crypto", "la-1", 0, 0)
	require.NoError(t, err)
	require.NotEmpty(t, points)
	return points[len(points)-1]
}

// 同一分钟桶里已经有一个来源时间更大的点（交易所时间戳领先本机，或采样先一步落了点）时，
// 结构性变更仍然必须把这个桶刷成变更后的权益：现金流已经提交，权益点静默写不进去会让净值和回撤算错。
func TestStructuralRefreshOverwritesBucketWithNewerSourceTime(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })

	now := time.Date(2026, 12, 1, 10, 7, 20, 0, time.UTC)
	nowFn := func() time.Time { return now }
	syncedAt := now.UnixMilli()

	require.NoError(t, s.Transaction(ctx, func(tx *store.Tx) error {
		require.NoError(t, tx.CreateTradingAccount(store.TradingAccountRecord{
			SpaceID: "crypto", TradingAccountID: "ta-1", Name: "账号一",
			Exchange: "binance", Markets: []string{"swap"}, ExecutionMode: "PAPER",
			SettlementAsset: "USDT", Status: "ENABLED", Ready: true, LastSyncAt: syncedAt,
			Snapshot: store.TradingAccountSnapshot{
				Balances:          []store.AssetBalance{{Wallet: "UNIFIED", Asset: "USDT", Available: "8000", Total: "8000"}},
				Equity:            "8000",
				AvailableFunds:    "8000",
				ExchangeUpdatedAt: syncedAt,
			},
		}))
		require.NoError(t, tx.CreateLogicalAccount(store.LogicalAccountRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", Name: "组合一",
			Environment: "PAPER", SettlementAsset: "USDT", PauseSource: store.PauseSourceUser, PauseReason: "暂停",
		}))
		require.NoError(t, tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", TradingAccountID: "ta-1", Enabled: true, Priority: 1,
		}))
		// 这一分钟桶里先落一个来源时间比变更时刻晚一小时的点。
		return tx.UpsertLogicalAccountEquityPoint(store.EquityPointRecord{
			SpaceID: "crypto", LogicalAccountID: "la-1", BucketTime: equityapp.MinuteBucket(now),
			Equity: "8000", AvailableFunds: "8000", UsedMargin: "0",
			SourceTime: now.Add(time.Hour).UnixMilli(),
		})
	}))

	eqSvc := &equityapp.Service{Store: s, Now: nowFn}
	svc := &Service{Store: s, Syncer: noopAccountSyncer{}, Equity: eqSvc, Now: nowFn}

	// 加 1500 保证金币固定值：现金流 +1500，同一分钟桶的权益必须变成 9500。
	_, err = svc.UpdateFundSettings(ctx, "crypto", "la-1", fundsettings.Document{
		MarginCoins: map[string]string{"BTC": "1500"},
	})
	require.NoError(t, err)

	cfs, err := s.ReadOnly().ListConfirmedCashflows(ctx, "crypto", []string{"la-1"})
	require.NoError(t, err)
	require.Len(t, cfs, 1)
	require.Equal(t, "1500", cfs[0].Value)

	pt := latestLogicalEquityPoint(t, s)
	require.Equal(t, equityapp.MinuteBucket(now), pt.BucketTime)
	require.Equal(t, "9500", pt.Equity, "来源时间更大的旧点不能挡住结构性变更的写入")
	require.Equal(t, syncedAt, pt.SourceTime, "覆盖后来源时间换成这次估值用的成员快照时间")
}
