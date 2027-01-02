package replay

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/mooyang-code/moox/packages/strategycore/sim"

	"github.com/mooyang-code/moox/modules/strategy/internal/store"
)

// 两条腿同价的一对收益应为 0。永续连续缺 10 根再恢复：配对保持不动，持仓簿也不能提前把缺价的腿清掉，否则会算出假收益。
func TestReplayPairGapDoesNotLiquidateOneLeg(t *testing.T) {
	client := newDualClient()
	client.swap.priceFn = price
	client.swap.missing = map[string]map[int]bool{"A": {}}
	for hour := 6; hour < 16; hour++ {
		client.swap.missing["A"][hour] = true
	}
	repo := openStore(t)
	job := startMarketReplay(t, repo, client, "p1", `name: p
market: {select: both, prefer: swap}
rules:
  - id: carry
    type: pair
    pairs: [{id: a, long: A, short: A}]
    score: "1"
    weight: {total: 1}
`, 30, map[string]store.ReplayTask{"spot": spotTask, "swap": swapTask}, 0, 0)
	(&Runner{Store: repo, Client: client, ChunkBars: 7, MissingPriceLiquidateBars: 3, InitialEquity: 10000}).Execute(context.Background(), job)
	done, err := repo.GetReplay(context.Background(), "p1")
	if err != nil || done.Status != store.ReplaySucceeded {
		t.Fatalf("回放失败：%+v err=%v", done, err)
	}
	var metrics sim.Metrics
	if err := json.Unmarshal(done.MetricsJSON, &metrics); err != nil {
		t.Fatal(err)
	}
	if metrics.Liquidations != 0 || metrics.OKBars != 30 || math.Abs(metrics.TotalReturn) > 5e-4 {
		t.Fatalf("同价的一对应没有收益、没有清算：%s", done.MetricsJSON)
	}
	for i, bar := range barsOf(t, repo, "p1") {
		if len(decodeTargets(t, bar)) != 2 {
			t.Fatalf("第 %d 根应有两条腿：%s", i, bar.TargetsJSON)
		}
	}
}

// runPairGap 跑一对“现货多、永续空”的回放，missing 是现货腿没有行的小时；返回指标与逐期明细。
func runPairGap(t *testing.T, onMissing string, bars int, threshold float64, missing func(hour int) bool) (sim.Metrics, []store.ReplayBar) {
	t.Helper()
	client := newDualClient()
	client.swap.priceFn = price
	client.spot.missing = map[string]map[int]bool{"A": {}}
	for hour := range bars + 2 {
		client.spot.missing["A"][hour] = missing(hour)
	}
	repo := openStore(t)
	job := startMarketReplay(t, repo, client, "p1", `name: p
market: {select: both, prefer: swap}
rules:
  - id: carry
    type: pair
    pairs: [{id: a, long: A, short: A}]
    score: "1"
    weight: {total: 1}
`+onMissing, bars, map[string]store.ReplayTask{"spot": spotTask, "swap": swapTask}, 0, 0, func(job *store.Replay) { job.RebalanceThreshold = threshold })
	if job.RebalanceThreshold != threshold {
		t.Fatalf("认领回来的任务应带上调仓阈值：%v", job.RebalanceThreshold)
	}
	(&Runner{Store: repo, Client: client, ChunkBars: 7, InitialEquity: 10000}).Execute(context.Background(), job)
	done, err := repo.GetReplay(context.Background(), "p1")
	if err != nil || done.Status != store.ReplaySucceeded {
		t.Fatalf("回放失败：%+v err=%v", done, err)
	}
	var metrics sim.Metrics
	if err := json.Unmarshal(done.MetricsJSON, &metrics); err != nil {
		t.Fatal(err)
	}
	return metrics, barsOf(t, repo, "p1")
}

// 两条腿同价，任何时候都不该有盈亏。现货腿缺价期间永续从 106 涨到 115（或一直涨）：另一条腿必须一起停住。
func TestReplayPairFreezesBothLegsWhenOneHasNoPrice(t *testing.T) {
	flat := func(t *testing.T, bars []store.ReplayBar) {
		t.Helper()
		for _, bar := range bars {
			if math.Abs(bar.Equity/10000-1) > 5e-4 {
				t.Fatalf("%s 权益 %v，同价的一对不该有盈亏", bar.BarEndTime, bar.Equity)
			}
		}
	}
	t.Run("恢复后一起结算", func(t *testing.T) {
		metrics, bars := runPairGap(t, "", 30, 0, func(hour int) bool { return hour >= 6 && hour < 16 })
		flat(t, bars)
		if metrics.Liquidations != 0 || len(decodePositions(t, bars[len(bars)-1])) != 2 {
			t.Fatalf("恢复后应仍持有两条腿：%+v", metrics)
		}
	})
	t.Run("一直不恢复时同一根一起清算", func(t *testing.T) {
		metrics, bars := runPairGap(t, "", 45, 0, func(hour int) bool { return hour >= 6 })
		flat(t, bars)
		if metrics.Liquidations != 2 {
			t.Fatalf("两条腿都应清算：%+v", metrics)
		}
		for _, bar := range bars {
			if n := len(decodePositions(t, bar)); n == 1 {
				t.Fatalf("%s 只剩一条腿", bar.BarEndTime)
			}
		}
		if len(decodePositions(t, bars[len(bars)-1])) != 0 {
			t.Fatal("最后应空仓")
		}
	})
	// 规则比持仓簿先放弃这一对：目标里没有它了，两条腿仍要一起停到清算。
	t.Run("规则先放弃", func(t *testing.T) {
		metrics, bars := runPairGap(t, "    on_missing: {keep_bars: 1}\n", 20, 0, func(hour int) bool { return hour >= 6 })
		flat(t, bars)
		if metrics.Liquidations != 2 {
			t.Fatalf("两条腿都应清算：%+v", metrics)
		}
	})
}

// 调仓阈值从回放任务传到持仓簿，并写进局限说明。
func TestReplayRebalanceThreshold(t *testing.T) {
	never := func(int) bool { return false }
	exact, _ := runPairGap(t, "", 30, 0, never)
	loose, _ := runPairGap(t, "", 30, 0.05, never)
	if !(loose.AverageTurnover < exact.AverageTurnover) {
		t.Fatalf("设了阈值换手应更低：%v / %v", loose.AverageTurnover, exact.AverageTurnover)
	}
	if text := strings.Join(loose.Limitations, "；"); !strings.Contains(text, "差额不超过目标金额的 5% 时不调仓") {
		t.Fatal(text)
	}
	if text := strings.Join(exact.Limitations, "；"); !strings.Contains(text, "每根都精确调到目标金额") {
		t.Fatal(text)
	}
}

// 两条腿涨跌不同（永续价是另一条走势）：现货腿缺 10 根后恢复，最终权益与没有缺口时一致，缺价期间权益不变。
func TestReplayPairGapSettlesRealSpread(t *testing.T) {
	run := func(missing map[int]bool) []store.ReplayBar {
		client := newDualClient()
		client.swap.priceFn = func(id string, hour int) float64 { return 100 + 0.4*float64(hour) }
		client.spot.missing = map[string]map[int]bool{"A": missing}
		repo := openStore(t)
		// 阈值放到最大：两次都不调仓，差别只来自缺价的处理。
		job := startMarketReplay(t, repo, client, "p1", `name: p
market: {select: both, prefer: swap}
rules:
  - id: carry
    type: pair
    pairs: [{id: a, long: A, short: A}]
    score: "1"
    weight: {total: 1}
`, 30, map[string]store.ReplayTask{"spot": spotTask, "swap": swapTask}, 0, 0, func(job *store.Replay) { job.RebalanceThreshold = 0.5 })
		(&Runner{Store: repo, Client: client, ChunkBars: 7, InitialEquity: 10000}).Execute(context.Background(), job)
		return barsOf(t, repo, "p1")
	}
	gap := map[int]bool{}
	for hour := 6; hour < 16; hour++ {
		gap[hour] = true
	}
	whole, broken := run(nil), run(gap)
	last := len(whole) - 1
	if whole[last].Equity < 10100 || math.Abs(whole[last].Equity-broken[last].Equity) > 1e-3 {
		t.Fatalf("恢复后应与没有缺口一致：%v / %v", whole[last].Equity, broken[last].Equity)
	}
	for _, bar := range broken {
		if hour := hourOf(bar); hour >= 6 && hour < 16 && bar.Equity != whole[3].Equity {
			t.Fatalf("第 %d 小时缺价，权益应停在 %v：%v", hour, whole[3].Equity, bar.Equity)
		}
	}
}

// 建仓那一根有行但没有收盘价：规则没引用 close 时引擎照样选出这一对，两条腿都不能开，下一根有价再一起开。
func TestReplayPairDoesNotOpenOneLeg(t *testing.T) {
	client := newDualClient()
	client.spot.priceFn = func(id string, hour int) float64 {
		if hour <= 4 {
			return 0
		}
		return price(id, hour)
	}
	repo := openStore(t)
	job := startMarketReplay(t, repo, client, "p1", `name: p
market: {select: both, prefer: swap}
rules:
  - id: carry
    type: pair
    pairs: [{id: a, long: A, short: A}]
    score: "1"
    weight: {total: 1}
`, 6, map[string]store.ReplayTask{"spot": spotTask, "swap": swapTask}, 0, 0)
	(&Runner{Store: repo, Client: client, ChunkBars: 7, InitialEquity: 10000}).Execute(context.Background(), job)
	bars := barsOf(t, repo, "p1")
	for _, bar := range bars {
		want := 0
		if hourOf(bar) > 4 {
			want = 2
		}
		if n := len(decodePositions(t, bar)); n != want {
			t.Fatalf("第 %d 小时应有 %d 条腿：%d", hourOf(bar), want, n)
		}
	}
}
