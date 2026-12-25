package trigger

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/modules/strategy/internal/period"
)

// 现货、永续两个任务的随机对照：永续的事件晚 0～1 根到，夹杂读取失败、重投、重复与重启，结果应与两边同时到齐时逐期相同。
// 永续晚到、又反复失败，等到有效期已过的期记 skipped(expired)，这是对的，之后各期的状态也随之不同，不再对照。
func TestHandleRandomDualMarketsMatchSmoothRun(t *testing.T) {
	bad, retries, expired := 0, 0, 0
	kinds := map[string]int{}
	const seeds = 60
	for seed := 0; seed < seeds; seed++ {
		r := rand.New(rand.NewSource(int64(seed)))
		text := "name: random\nmarket: {select: both, prefer: swap}\nrules:\n  - id: r\n    type: rank\n    score: \"m\"\n    " + randomDSLs[seed%len(randomDSLs)] + "\nportfolio:\n  max_missing: 1\n"
		bars := 12
		frames := make([]map[string]map[string]float64, bars)
		price := map[string]float64{"A": 100, "B": 50, "C": 10, "D": 5}
		for i := range frames {
			frames[i] = map[string]map[string]float64{}
			for id := range price {
				price[id] *= 1 + (r.Float64()-0.5)*0.08
				frames[i][id] = map[string]float64{"m": float64(r.Intn(9) - 3), "close": price[id]}
			}
		}
		lag := r.Intn(2) == 0
		run := func(chaos bool) []string {
			resolved := input.Resolved{Market: dsl.Market{Select: dsl.MarketBoth, Prefer: dsl.MarketSwap}, Tasks: map[string]input.TaskBinding{
				"spot": {FactorTaskID: "ftask_a", DatasetID: spotView}, "swap": {FactorTaskID: "ftask_b", DatasetID: swapView}},
				Bar: "1h", Calendar: period.DefaultCalendar, Columns: map[string]input.ColumnBinding{"m": {Source: input.SourceFactor, Member: "f", FactorID: "f", DefinitionHash: "h1"}},
				Factors: map[string]string{"f": "h1|fixed"}, ViewColumns: []string{"close", "m"}}
			h := newHarnessWith(t, text, nil, resolved)
			loader := &flakyLoader{fakeLoader: h.loader, r: rand.New(rand.NewSource(int64(seed) + 7)), fail: map[int64]int{}}
			if chaos {
				loader.rate = 35
			}
			attach := func() {
				h.handler = h.newHandler()
				h.handler.AttemptBudget = 50
				h.handler.Loader = loader
			}
			attach()
			for i, rows := range frames {
				h.frame(i+2, rows)
			}
			var queue []randomEvent
			deliver := func(e randomEvent) {
				if err := h.handler.Handle(context.Background(), e.message, e.payload); err != nil {
					queue = append(queue, e)
					retries++
				}
			}
			event := func(view string, n int) randomEvent {
				message, payload := h.viewEvent(view, n, "complete", "h1")
				return randomEvent{n, message, payload}
			}
			drain := func(limit int) {
				for tries := 0; len(queue) > 0 && tries < limit; tries++ {
					at := r.Intn(len(queue))
					e := queue[at]
					queue = append(append([]randomEvent(nil), queue[:at]...), queue[at+1:]...)
					deliver(e)
				}
			}
			pendingSwap := -1
			for i := 0; i < bars; i++ {
				h.now = barStart(i + 3).Add(time.Minute)
				if chaos && pendingSwap >= 0 && r.Intn(2) == 0 {
					deliver(event(swapView, pendingSwap))
					pendingSwap = -1
				}
				deliver(event(spotView, i+2))
				if pendingSwap >= 0 {
					deliver(event(swapView, pendingSwap))
					pendingSwap = -1
				}
				if chaos && lag && i+1 < bars && r.Intn(2) == 0 {
					pendingSwap = i + 2 // 永续晚一根
				} else {
					deliver(event(swapView, i+2))
				}
				if chaos {
					if r.Intn(8) == 0 {
						attach()
					}
					if r.Intn(3) > 0 {
						drain(30)
					}
				}
			}
			for guard := 0; len(queue) > 0 && guard < 20; guard++ {
				drain(100)
			}
			var out []string
			for i := 0; i < bars; i++ {
				result, found, err := h.repo.ResultAtBar(context.Background(), "i1", h.session, barStart(i+2).Add(time.Hour))
				if err != nil || !found {
					out = append(out, fmt.Sprintf("没有记录 err=%v", err))
					continue
				}
				out = append(out, fmt.Sprintf("%s|%s|%s", result.Status, result.SkipReason, string(result.TargetsJSON)))
			}
			return out
		}
		want, got := run(false), run(true)
		for i := range want {
			if want[i] != got[i] {
				if strings.HasPrefix(got[i], "skipped|expired|") {
					expired++
					break
				}
				bad++
				kinds[got[i][:min(len(got[i]), 24)]]++
				if bad <= 4 {
					t.Errorf("seed=%d 第 %d 期不同（永续晚到=%t）\n顺利：%s\n故障：%s", seed, i, lag, want[i], got[i])
				}
				break
			}
		}
	}
	t.Logf("%d 组，重投 %d 次，不一致 %d 组 %v，等到过期 %d 组", seeds, retries, bad, kinds, expired)
}
