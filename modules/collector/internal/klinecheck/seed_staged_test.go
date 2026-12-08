package klinecheck

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/stretchr/testify/require"
)

// 分两段补齐：先只建放行段作业，补完记放行时间；过了延后时间才建更早部分的作业，全部结束记 done。
func TestSeedReleasesNewestBarsBeforeBackfillingOlder(t *testing.T) {
	b, invoker, rows, _ := seedFixture(t, 2*time.Hour, 5, 20)
	b.Seed.ReleaseBars, b.Seed.BackgroundDelay = 10, 5*time.Minute
	ctx := context.Background()
	clock := time.Now().UTC()
	b.Now = func() time.Time { return clock }
	b.Checker.Now = b.Now
	step := func() {
		require.NoError(t, b.SeedTick(ctx, "crypto"))
		b.Wait()
	}
	runChunks := func() {
		require.NoError(t, b.Tick(ctx, "crypto"))
		b.Wait()
		require.NoError(t, b.Tick(ctx, "crypto"))
	}

	step()
	seed := seedOf(t, b)
	require.Equal(t, store.SeedRunning, seed.Status)
	require.True(t, seed.Staged())
	require.Equal(t, 10*time.Minute, seed.EffectiveFrom.Sub(seed.ReleaseFrom), "放行段恰好 10 根")
	require.Len(t, seed.JobIDs, 1)
	require.Equal(t, seed.JobIDs, seed.ReleaseJobIDs)
	require.False(t, seed.BackgroundReady)
	require.Nil(t, seed.ReleasedAt)

	runChunks()
	require.Len(t, invoker.events, 1, "只补放行段")
	step()
	seed = seedOf(t, b)
	require.True(t, seed.Released())
	require.Equal(t, store.SeedRunning, seed.Status)
	require.True(t, rows.missing["BTC-USDT"] != nil && len(rows.missing["BTC-USDT"]) == 1, "更早的缺口还在")
	views, err := b.SeedViews(ctx, "crypto", true)
	require.NoError(t, err)
	require.Equal(t, 10, views[0].ReleasedBars)
	require.Equal(t, 1, views[0].ReleaseTotalChunks)
	require.Equal(t, 1, views[0].ReleaseDoneChunks)

	step()
	require.Len(t, seedOf(t, b).JobIDs, 1, "延后时间内不建后台段")

	clock = clock.Add(6 * time.Minute)
	step()
	seed = seedOf(t, b)
	require.True(t, seed.BackgroundReady)
	require.Len(t, seed.JobIDs, 2)
	require.Len(t, seed.ReleaseJobIDs, 1)
	tiers, err := b.seedTiers(ctx, "crypto", []store.BackfillJob{{JobID: seed.JobIDs[1]}, {JobID: seed.JobIDs[0]}})
	require.NoError(t, err)
	require.Equal(t, seed.JobIDs[0], tiers[0][0].JobID, "放行段排在前面")
	require.Equal(t, seed.JobIDs[1], tiers[1][0].JobID)

	runChunks()
	step()
	seed = seedOf(t, b)
	require.Equal(t, store.SeedDone, seed.Status)
	require.NotNil(t, seed.ReleasedAt)
	require.Empty(t, rows.missing["BTC-USDT"])
}

// 放行段没有缺口时直接放行；补齐深度不超过放行根数时只有一段。
func TestSeedStagingEdges(t *testing.T) {
	ctx := context.Background()
	b, _, _, _ := seedFixture(t, 2*time.Hour, 20)
	b.Seed.ReleaseBars, b.Seed.BackgroundDelay = 10, time.Hour
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	require.Empty(t, seedOf(t, b).JobIDs)
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	require.True(t, seedOf(t, b).Released(), "放行段没有缺口直接放行")

	short, _, _, _ := seedFixture(t, 2*time.Hour, 5)
	short.Seed.ReleaseBars = 1000
	require.NoError(t, short.SeedTick(ctx, "crypto"))
	short.Wait()
	seed := seedOf(t, short)
	require.False(t, seed.Staged())
	require.True(t, seed.BackgroundReady)
	require.Equal(t, seed.JobIDs, seed.ReleaseJobIDs, "只有一段时整个补齐都按放行段认领")
}

// 手动放行对分两段的补齐同样生效。
func TestSkipSeedAfterRelease(t *testing.T) {
	ctx := context.Background()
	b, _, _, _ := seedFixture(t, 2*time.Hour, 20)
	b.Seed.ReleaseBars, b.Seed.BackgroundDelay = 10, time.Hour
	for range 2 {
		require.NoError(t, b.SeedTick(ctx, "crypto"))
		b.Wait()
	}
	skipped, err := b.SkipSeeds(ctx, "crypto", "")
	require.NoError(t, err)
	require.Equal(t, 1, skipped)
	require.Equal(t, store.SeedSkipped, seedOf(t, b).Status)
}

// 交易时段市场的放行段按交易日历往回数根数，跨过夜间与周末。
func TestReleaseFromCountsTradingBars(t *testing.T) {
	b, _, _, _ := seedFixture(t, time.Hour)
	b.Seed.ReleaseBars = 100
	b.Checker.Calendar = nil
	frequency, err := marketdata.ParseFrequency("5m")
	require.NoError(t, err)
	effective := time.Date(2026, 10, 12, 7, 0, 0, 0, time.UTC) // 周一收盘
	target := effective.Add(-60 * 24 * time.Hour)
	from, err := b.releaseFrom("stockcn", frequency, "5m", target, effective)
	require.NoError(t, err)
	bars, _, err := b.Checker.tradingBars("stockcn", frequency, "5m", from, effective)
	require.NoError(t, err)
	require.Equal(t, 100, bars)

	from, err = b.releaseFrom("stockcn", frequency, "5m", effective.Add(-2*time.Hour), effective)
	require.NoError(t, err)
	require.Equal(t, effective.Add(-2*time.Hour), from, "整个范围不足时从目标起点开始")
}
