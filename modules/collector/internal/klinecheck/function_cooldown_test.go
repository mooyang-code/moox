package klinecheck

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/stretchr/testify/require"
)

// testClock 是可前进的假时钟。
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// 冷却的状态变化：连续 3 次断连进入冷却（10 分钟）；冷却未到期时不放、迟到的断连不翻倍；
// 到期后只放一块探测，探测断连则翻倍（最长 2 小时），任何非断连结果都解除冷却。
func TestFunctionCooldownStateMachine(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)}
	b := &Backfiller{Now: clock.Now}
	ctx := context.Background()
	key := functionKey("stockhk", "eastmoney-equity", "ap-nanjing")

	gate := func() (int, bool) {
		limit, cooling, _ := b.functionGate(key, 4)
		return limit, cooling
	}
	b.noteFunctionOutcome(ctx, key, true)
	b.noteFunctionOutcome(ctx, key, true)
	limit, cooling := gate()
	require.Equal(t, 4, limit, "不到 3 次不冷却")
	require.False(t, cooling)

	// 中间一次非断连清零。
	b.noteFunctionOutcome(ctx, key, false)
	b.noteFunctionOutcome(ctx, key, true)
	b.noteFunctionOutcome(ctx, key, true)
	limit, _ = gate()
	require.Equal(t, 4, limit, "清零后重新计数")
	b.noteFunctionOutcome(ctx, key, true)
	limit, cooling = gate()
	require.Zero(t, limit, "连续 3 次断连进入冷却")
	require.True(t, cooling)
	otherLimit, otherCooling, _ := b.functionGate(functionKey("stockhk", "tencent-equity", "ap-nanjing"), 4)
	require.Equal(t, 4, otherLimit, "同品种同地域的另一家数据源是另一个补采函数，不受这家冷却影响")
	require.False(t, otherCooling)
	_, _, until := b.functionGate(key, 4)
	require.Equal(t, clock.Now().Add(functionCooldownInitial), until)

	// 冷却未到期时返回的结果来自进入冷却前已在途的分块：断连不翻倍，成功也不解除。
	clock.Advance(time.Minute)
	b.noteFunctionOutcome(ctx, key, true)
	_, _, again := b.functionGate(key, 4)
	require.Equal(t, until, again)
	b.noteFunctionOutcome(ctx, key, false)
	limit, cooling = gate()
	require.Zero(t, limit, "在途分块的成功不解除冷却")
	require.True(t, cooling)

	// 到期后只放一块探测；探测断连则翻倍，直到上限。
	periods := []time.Duration{20 * time.Minute, 40 * time.Minute, 80 * time.Minute, 2 * time.Hour, 2 * time.Hour}
	for _, period := range periods {
		clock.now = until
		limit, cooling = gate()
		require.Equal(t, 1, limit, "到期后只放一块")
		require.True(t, cooling)
		b.noteFunctionOutcome(ctx, key, true)
		_, _, until = b.functionGate(key, 4)
		require.Equal(t, clock.Now().Add(period), until)
	}

	// 探测非断连：解除冷却，名额恢复。
	clock.now = until
	b.noteFunctionOutcome(ctx, key, false)
	limit, cooling = gate()
	require.Equal(t, 4, limit)
	require.False(t, cooling)
	require.Empty(t, b.functionCooldowns)
}

// 条目结果是 network_error 或 http_429 才算断连；没有条目时说明不了行情源通不通（known 为假）。
func TestResultDisconnected(t *testing.T) {
	withOutcome := func(outcomes ...string) marketfetch.InvocationResult {
		items := make([]any, 0, len(outcomes))
		for _, outcome := range outcomes {
			items = append(items, map[string]any{"outcome": outcome})
		}
		return marketfetch.InvocationResult{Result: map[string]any{"success": false, "data": map[string]any{"items": items}}}
	}
	check := func(result marketfetch.InvocationResult, disconnected, known bool) {
		t.Helper()
		gotDisconnected, gotKnown := resultDisconnected(result)
		require.Equal(t, disconnected, gotDisconnected)
		require.Equal(t, known, gotKnown)
	}
	check(withOutcome("network_error"), true, true)
	check(withOutcome("http_429"), true, true)
	check(withOutcome("storage_error"), false, true)
	check(withOutcome("provider_error"), false, true)
	check(withOutcome("network_error", "success"), false, true)
	check(withOutcome(), false, false)
	check(marketfetch.InvocationResult{Result: map[string]any{"success": false, "message": "provider error"}}, false, false)
}

// totalAttempts 是作业全部分块的尝试次数之和。
func totalAttempts(t *testing.T, b *Backfiller, jobID string) int {
	t.Helper()
	_, chunks, err := b.Store.GetJob(context.Background(), jobID)
	require.NoError(t, err)
	total := 0
	for _, chunk := range chunks {
		total += chunk.Attempts
	}
	return total
}

// 补齐遇到行情源成片断连：3 块断连后补采函数冷却，其余分块退回、不耗尝试次数、不记失败，补齐说明写明暂停；
// 冷却到期后探测成功，补齐自动补完。
func TestSeedPausesWhileFunctionIsCooling(t *testing.T) {
	b, invoker, rows, _ := seedFixture(t, 2*time.Hour, 3, 7, 11, 15, 19, 23)
	clock := &testClock{now: b.now()}
	b.Now = clock.Now
	b.Checker.Now = clock.Now
	b.MaxInFlight = 1 // 一次一块，计数确定
	invoker.disconnect = true
	ctx := context.Background()
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	seed := seedOf(t, b)
	require.Equal(t, store.SeedRunning, seed.Status)

	step(t, b, 8)
	invoker.mu.Lock()
	calls := len(invoker.events)
	invoker.mu.Unlock()
	require.Equal(t, functionCooldownTrigger, calls, "进入冷却后不再调用补采函数")

	status, err := b.Status(ctx, seed.JobIDs[0])
	require.NoError(t, err)
	require.Zero(t, status.Counts[store.BackfillFailed], "冷却中退回的分块不记失败")
	require.Equal(t, functionCooldownTrigger, totalAttempts(t, b, seed.JobIDs[0]), "冷却中退回的分块不耗尝试次数")
	views, err := b.SeedViews(ctx, "crypto", true)
	require.NoError(t, err)
	require.Len(t, views, 1)
	require.Contains(t, views[0].Note, "补采暂停")

	// 冷却到期、行情源恢复：探测成功后解除冷却，补齐补完。
	invoker.mu.Lock()
	invoker.disconnect = false
	invoker.mu.Unlock()
	clock.Advance(functionCooldownInitial)
	step(t, b, 12)
	require.NoError(t, b.Tick(ctx, "crypto"))
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	require.Equal(t, store.SeedDone, seedOf(t, b).Status)
	require.Empty(t, rows.missing["BTC-USDT"], "缺口已补上")
	require.Empty(t, b.functionCooldowns, "冷却已解除")
	views, err = b.SeedViews(ctx, "crypto", false)
	require.NoError(t, err)
	require.NotContains(t, views[0].Note, "补采暂停")
}

// 补缺口的分块不受冷却影响：照常调用补采函数，它的断连也不计入。
func TestGapChunksIgnoreFunctionCooldown(t *testing.T) {
	b, invoker, _, base := newBackfillFixture(t)
	ctx := context.Background()
	key := functionKey("crypto", "binance-spot", "ap-nanjing")
	for range functionCooldownTrigger {
		b.noteFunctionOutcome(ctx, key, true)
	}
	limit, cooling, _ := b.functionGate(key, 4)
	require.Zero(t, limit)
	require.True(t, cooling)

	_, chunks, err := b.Submit(ctx, JobRequest{SpaceID: "crypto", From: base, To: base.Add(time.Hour)}, "manual")
	require.NoError(t, err)
	step(t, b, 2)
	invoker.mu.Lock()
	calls := len(invoker.events)
	invoker.mu.Unlock()
	require.Equal(t, chunks, calls, "补缺口照常执行")
	_, _, until := b.functionGate(key, 4)
	require.False(t, until.IsZero(), "补缺口的成功不解除冷却")
}

// 配了首选地域（backfill_region）：补齐先用它；它连续断连冷却后，分块转到其他地域补完，补齐不显示暂停。
func TestSeedFailsOverToAnotherRegionWhilePreferredIsCooling(t *testing.T) {
	b, healing, rows, _ := seedFixture(t, 2*time.Hour, 3, 7, 11, 15, 19, 23)
	b.MaxInFlight = 1
	provider := &regionFunctions{regions: []string{"ap-nanjing", "ap-shanghai"}}
	b.Functions = func(string) FunctionProvider { return provider }
	b.Seed.PreferredRegion = func(string, string) string { return "ap-nanjing" }
	var mu sync.Mutex
	used := map[string]int{}
	b.Invoker = &funcInvoker{fn: func(ctx context.Context, spaceID, functionName string, event map[string]any) (marketfetch.InvocationResult, error) {
		mu.Lock()
		used[functionName]++
		mu.Unlock()
		if strings.Contains(functionName, "-ap-nanjing-") {
			return marketfetch.InvocationResult{Result: map[string]any{"success": false, "data": map[string]any{"items": []any{map[string]any{"outcome": "network_error"}}}}}, nil
		}
		return healing.Invoke(ctx, spaceID, functionName, event)
	}}
	ctx := context.Background()
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	b.Wait()
	step(t, b, 15)
	require.NoError(t, b.Tick(ctx, "crypto"))
	require.NoError(t, b.SeedTick(ctx, "crypto"))
	require.Equal(t, store.SeedDone, seedOf(t, b).Status)
	require.Empty(t, rows.missing["BTC-USDT"], "缺口已补上")
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, functionCooldownTrigger, used["moox-crypto-binance-spot-ap-nanjing-backfill"], "首选地域撞 3 块后冷却，不再调用")
	require.Positive(t, used["moox-crypto-binance-spot-ap-shanghai-backfill"], "其余分块转到其他地域")
}

// 首选地域挪到最前，其余保持原顺序。
func TestPreferRegion(t *testing.T) {
	require.Equal(t, []string{"b", "c", "a"}, preferRegion([]string{"c", "a", "b"}, "b"))
	require.Equal(t, []string{"c", "a"}, preferRegion([]string{"c", "a"}, ""))
	require.Equal(t, []string{"c", "a"}, preferRegion([]string{"c", "a"}, "x"))
}

// 强制重拉：市场的补采地域连续断连冷却后，其余分块换到市场的其他地域补完；补缺口仍只用补采地域。
func TestForcedChunksFailOverToAnotherRegionWhileBackfillRegionIsCooling(t *testing.T) {
	b, healing, _, base := newBackfillFixture(t)
	b.MaxInFlight = 1
	provider := &regionFunctions{regions: []string{"ap-shanghai", "ap-nanjing"}}
	b.Functions = func(string) FunctionProvider { return provider }
	var mu sync.Mutex
	used := map[string]int{}
	b.Invoker = &funcInvoker{fn: func(ctx context.Context, spaceID, functionName string, event map[string]any) (marketfetch.InvocationResult, error) {
		mu.Lock()
		used[functionName]++
		mu.Unlock()
		if strings.Contains(functionName, "-ap-nanjing-") {
			return marketfetch.InvocationResult{Result: map[string]any{"success": false, "data": map[string]any{"items": []any{map[string]any{"outcome": "network_error"}}}}}, nil
		}
		return healing.Invoke(ctx, spaceID, functionName, event)
	}}
	ctx := context.Background()
	jobID, chunks, err := b.Submit(ctx, JobRequest{SpaceID: "crypto", From: base, To: base.Add(5000 * time.Minute), Force: true}, "manual")
	require.NoError(t, err)
	require.Greater(t, chunks, functionCooldownTrigger, "分块要多于触发冷却的块数，才有分块轮到其他地域")
	step(t, b, 12)
	status, err := b.Status(ctx, jobID)
	require.NoError(t, err)
	require.Equal(t, store.BackfillSucceeded, status.Job.Status, "补采地域冷却后其余分块在其他地域补完")
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, functionCooldownTrigger, used["moox-crypto-binance-spot-ap-nanjing-backfill"], "补采地域撞 3 块后冷却，不再调用")
	require.Positive(t, used["moox-crypto-binance-spot-ap-shanghai-backfill"])
}
