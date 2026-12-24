package trigger

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/packages/events/eventpb"
)

// 事件处理的随机对照：同一串行情，一遍顺利按序处理，一遍随机夹杂读取失败、重投乱序、重复投递和重启，结果应当逐期相同。

var randomDSLs = []string{
	"select: {top: 2, buffer: 1}\n    weight: {total: 1}",
	"select: {top: 2}\n    weight: {total: 1, method: rank}\n    stop: {loss: 0.03, trailing: 0.05, cooldown_bars: 2}",
	"select: {top: 2}\n    weight: {total: 1}\n    holding: {bars: 3, offsets: all}\n    stop: {profit: 0.03}",
	"select: {top: 2}\n    weight: {total: 1}\n    hold: {entry: \"m > 1\", exit: \"m < -1\", max_bars: 5, cooldown_bars: 1}",
}

type flakyLoader struct {
	*fakeLoader
	r    *rand.Rand
	fail map[int64]int // 周期 → 已经失败的次数
	rate int
}

func (l *flakyLoader) LoadBar(ctx context.Context, spaceID string, resolved input.Resolved, program *dsl.Program, bar input.Bar) (input.Loaded, error) {
	if l.rate > 0 && l.fail[bar.BarStart.Unix()] < 3 && l.r.Intn(100) < l.rate {
		l.fail[bar.BarStart.Unix()]++
		return input.Loaded{}, fmt.Errorf("读取超时")
	}
	return l.fakeLoader.LoadBar(ctx, spaceID, resolved, program, bar)
}

type randomEvent struct {
	n       int
	message *eventpb.EventMessage
	payload *eventpb.ViewDataReady
}

func TestHandleRandomFailuresMatchSmoothRun(t *testing.T) {
	seeds := 60
	if v := os.Getenv("MOOX_RANDOM_SEEDS"); v != "" {
		seeds, _ = strconv.Atoi(v)
	}
	bad, periods, retries, restarts := 0, 0, 0, 0
	for seed := 0; seed < seeds; seed++ {
		r := rand.New(rand.NewSource(int64(seed)))
		text := "name: random\nrules:\n  - id: r\n    type: rank\n    score: \"m\"\n    " + randomDSLs[seed%len(randomDSLs)] + "\nportfolio:\n  max_missing: 1\n"
		bars := 14
		frames := make([]map[string]map[string]float64, bars)
		price := map[string]float64{"A": 100, "B": 50, "C": 10, "D": 5}
		for i := range frames {
			frames[i] = map[string]map[string]float64{}
			for id := range price {
				price[id] *= 1 + (r.Float64()-0.5)*0.08
				if r.Intn(20) == 0 {
					continue
				}
				frames[i][id] = map[string]float64{"m": float64(r.Intn(9) - 3), "close": price[id]}
			}
		}
		run := func(chaos bool) (*harness, []string) {
			account := "acct-1"
			h := newHarness(t, text, &account)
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
			for i := 0; i < bars; i++ {
				h.now = barStart(i + 3).Add(time.Minute) // 收盘后一分钟；重投都在有效期（2 根）内处理完
				message, payload := h.event(i+2, map[string]string{"f": "h1"})
				event := randomEvent{i + 2, message, payload}
				deliver(event)
				if !chaos {
					continue
				}
				if r.Intn(6) == 0 {
					deliver(event) // 重复投递
				}
				if r.Intn(8) == 0 {
					attach() // 重启：内存里的计数与缓存都没了
					restarts++
				}
				// 重投：随机顺序；最多留到下一根再处理。
				for tries := 0; len(queue) > 0 && (tries < 40) && !(i+1 < bars && len(queue) <= 1 && r.Intn(3) == 0); tries++ {
					at := r.Intn(len(queue))
					e := queue[at]
					queue = append(append([]randomEvent(nil), queue[:at]...), queue[at+1:]...)
					deliver(e)
				}
			}
			for tries := 0; len(queue) > 0 && tries < 200; tries++ {
				e := queue[0]
				queue = queue[1:]
				deliver(e)
			}
			var out []string
			for i := 0; i < bars; i++ {
				result, found, err := h.repo.ResultAtBar(context.Background(), "i1", h.session, barStart(i+2).Add(time.Hour))
				if err != nil || !found {
					out = append(out, fmt.Sprintf("第 %d 期没有记录 err=%v", i, err))
					continue
				}
				out = append(out, fmt.Sprintf("%s|%s|%s", result.Status, result.SkipReason, string(result.TargetsJSON)))
			}
			state, _, _ := h.repo.GetState(context.Background(), "i1")
			out = append(out, string(state.StateJSON))
			return h, out
		}
		_, want := run(false)
		_, got := run(true)
		periods += bars
		for i := range want {
			if want[i] != got[i] {
				bad++
				if bad <= 5 {
					t.Errorf("seed=%d 第 %d 项不同\n顺利：%s\n故障：%s\nDSL：%s", seed, i, want[i], got[i], text)
				}
				break
			}
		}
	}
	t.Logf("%d 组对照、%d 期，重投 %d 次、重启 %d 次，不一致 %d 组", seeds, periods, retries, restarts, bad)
}
