package replay

import (
	"context"
	"encoding/json"
	"math"
	"testing"

	"github.com/mooyang-code/moox/modules/strategy/internal/store"
)

// 两条腿同价的一对收益应为 0。永续连续缺 10 根再恢复：配对保持不动，账本也不能提前把缺价的腿清掉，否则会算出假收益。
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
	var metrics Metrics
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
