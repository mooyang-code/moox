package trigger

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/modules/strategy/internal/period"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
)

const offsetDailySourceDSL = `name: offset_daily_source
bar: 1h@15m
sources:
  daily: {bar: 1d}
rules:
  - id: r
    type: rank
    filter: "daily.g > 0"
    score: "m"
    select: {top: 1}
    weight: {total: 1}
portfolio:
  max_missing: 1
`

const offset4hSourceDSL = `name: offset_4h_source
bar: 1h@15m
sources:
  h4: {bar: 4h}
rules:
  - id: r
    type: rank
    filter: "h4.g > 0"
    score: "m"
    select: {top: 1}
    weight: {total: 1}
portfolio:
  max_missing: 1
`

// offsetBarStart 返回相对于 bar0（2026-10-01T00:00:00Z）偏移 15m 的第 n 根主帧开盘时刻（如 n=23 为 23:15）。
func offsetBarStart(n int) time.Time {
	return bar0.Add(15*time.Minute + time.Duration(n)*time.Hour)
}

func newOffsetSourceHarness(t *testing.T, dslYaml, sourceName, sourceBar, sourceTaskID, sourceView string) *harness {
	t.Helper()
	resolved := input.Resolved{
		Market:   dsl.SingleMarket("spot"),
		Tasks:    map[string]input.TaskBinding{"spot": {FactorTaskID: "ftask_a", DatasetID: "dataset_factor_a"}},
		Bar:      "1h@15m",
		Calendar: period.DefaultCalendar,
		Columns:  map[string]input.ColumnBinding{"m": {Source: input.SourceFactor, Member: "f", FactorID: "f", DefinitionHash: "h1"}},
		Factors:  map[string]string{"f": "h1|fixed"},
		ViewColumns: []string{
			"close", "m",
		},
		Sources: map[string]input.SourceBinding{
			sourceName: {
				Bar:      sourceBar,
				Calendar: period.DefaultCalendar,
				Tasks:    map[string]input.TaskBinding{"spot": {FactorTaskID: sourceTaskID, DatasetID: sourceView}},
				Columns:  map[string]input.ColumnBinding{"g": {Source: input.SourceFactor, Member: "g", FactorID: "g", DefinitionHash: "h2"}},
				Factors:  map[string]string{"g": "h2|fixed"},
				ViewColumns: []string{
					"close", "g",
				},
			},
		},
	}
	h := newHarnessWith(t, dslYaml, nil, resolved)
	h.loader.sourceRevisions = map[string]uint64{sourceView: 42}
	return h
}

func setOffsetFrame(h *harness, n int, sourceName string) {
	start := offsetBarStart(n)
	col := dsl.SourceColumn(sourceName, "g")
	h.loader.frames[start.Unix()] = map[string]map[string]float64{
		"A": {"m": 3, col: 1},
		"B": {"m": 1, col: 1},
	}
}

func deliverOffsetMain(h *harness, n int) error {
	start := offsetBarStart(n)
	msg, payload := h.event(n, map[string]string{"f": "h1"}, "complete")
	payload.Frequency = "1h@15m"
	payload.PeriodTime = start.Unix()
	msg.EventId = fmt.Sprintf("main-%d", n)
	return h.handler.Handle(context.Background(), msg, payload)
}

func deliverSourceAt(h *harness, datasetID, freq string, sourceStart time.Time, eventID string) error {
	msg, payload := h.event(0, map[string]string{"g": "h2"}, "complete")
	payload.DatasetId = datasetID
	payload.Frequency = freq
	payload.PeriodTime = sourceStart.Unix()
	msg.EventId = eventID
	return h.handler.Handle(context.Background(), msg, payload)
}

func offsetResultAt(h *harness, n int) (store.Result, bool) {
	h.t.Helper()
	res, found, err := h.repo.ResultAtBar(context.Background(), "i1", h.session, offsetBarStart(n).Add(time.Hour))
	if err != nil {
		h.t.Fatal(err)
	}
	return res, found
}

// T7：1h@15m 主帧 + 1d 来源：
// - 22:15 主帧（23:15 收盘）不等日线，直接求值；
// - 23:15 主帧（次日 00:15 收盘）等到 D 日日线（次日 00:00 收盘）后汇合求值（主帧先到与日线先到两种顺序均覆盖）。
func TestOffsetMainWithDailySourceConvergence(t *testing.T) {
	// 1) 主帧 23:15 先到，等待 D 日日线到达后求值。
	h := newOffsetSourceHarness(t, offsetDailySourceDSL, "daily", "1d", "ftask_d", dailyView)
	setOffsetFrame(h, 22, "daily") // 22:15 ~ 23:15
	setOffsetFrame(h, 23, "daily") // 23:15 ~ 次日 00:15

	h.now = offsetBarStart(22).Add(time.Hour + time.Minute)
	expectAck(t, deliverOffsetMain(h, 22))
	res22, ok := offsetResultAt(h, 22)
	if !ok || res22.Status != store.StatusOK {
		t.Fatalf("22:15 主帧不等日线，应直接 ok：%+v ok=%v", res22, ok)
	}

	h.now = offsetBarStart(23).Add(time.Hour + time.Minute)
	expectAck(t, deliverOffsetMain(h, 23))
	if res, found := offsetResultAt(h, 23); found {
		t.Fatalf("23:15 主帧在 D 日日线未到前必须等待，不应产出结果：%+v", res)
	}
	expectAck(t, deliverSourceAt(h, dailyView, "1d", bar0, "daily-D"))
	res23, ok := offsetResultAt(h, 23)
	if !ok || res23.Status != store.StatusOK {
		t.Fatalf("D 日日线到达后 23:15 主帧应汇合求值 ok：%+v ok=%v", res23, ok)
	}
	var rec store.InputRecord
	if err := jsonUnmarshal(res23.InputJSON, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Views[dailyView].EventID != "daily-D" || rec.Views[dailyView].Factors["g"] != "h2|fixed" {
		t.Fatalf("汇合后的输入记录应带日线事件与指纹：%+v", rec.Views[dailyView])
	}

	// 2) 日线先到（贴近线上真实时序：00:00 收盘先于 00:15 收盘），23:15 主帧到达后立即汇合求值。
	h2 := newOffsetSourceHarness(t, offsetDailySourceDSL, "daily", "1d", "ftask_d", dailyView)
	setOffsetFrame(h2, 23, "daily")
	h2.now = bar0.Add(24*time.Hour + time.Minute) // 次日 00:01
	expectAck(t, deliverSourceAt(h2, dailyView, "1d", bar0, "daily-D-first"))
	if res, found := offsetResultAt(h2, 23); found {
		t.Fatalf("仅日线到达时不应提前求值：%+v", res)
	}
	h2.now = offsetBarStart(23).Add(time.Hour + time.Minute) // 次日 00:16
	expectAck(t, deliverOffsetMain(h2, 23))
	res23First, ok := offsetResultAt(h2, 23)
	if !ok || res23First.Status != store.StatusOK {
		t.Fatalf("日线先到、主帧后到应汇合求值 ok：%+v ok=%v", res23First, ok)
	}
}

// T7：1h@15m 主帧 + 1d 来源日线缺失时，下一根主帧（次日 00:15 开盘、01:15 收盘）到齐后，
// 将 23:15 那根（次日 00:15 收盘）补记为 skipped(market_missing)，且 00:15 那根照常求值；迟到日线忽略。
func TestOffsetMainWithMissingDailyMarksSkippedOnNextBar(t *testing.T) {
	h := newOffsetSourceHarness(t, offsetDailySourceDSL, "daily", "1d", "ftask_d", dailyView)
	setOffsetFrame(h, 23, "daily") // D 23:15 ~ D+1 00:15
	setOffsetFrame(h, 24, "daily") // D+1 00:15 ~ D+1 01:15

	h.now = offsetBarStart(23).Add(time.Hour + time.Minute)
	expectAck(t, deliverOffsetMain(h, 23))
	if _, found := offsetResultAt(h, 23); found {
		t.Fatal("日线未到时 23:15 主帧应等待")
	}

	// 下一根 00:15 主帧（01:15 收盘）到达：不需要等日线，到齐即触发 sweepStale 补记 23:15 为 skipped(market_missing)。
	h.now = offsetBarStart(24).Add(time.Hour + time.Minute)
	expectAck(t, deliverOffsetMain(h, 24))
	skipped, ok := offsetResultAt(h, 23)
	if !ok || skipped.Status != store.StatusSkipped || skipped.SkipReason != store.SkipMarketMissing {
		t.Fatalf("缺日线的 23:15 主帧应补记 skipped(market_missing)：%+v ok=%v", skipped, ok)
	}
	if !strings.Contains(string(skipped.InputJSON), "附加来源（daily）的数据未到") {
		t.Fatalf("跳过说明应写明缺失来源 daily：%s", skipped.InputJSON)
	}
	nextRes, ok := offsetResultAt(h, 24)
	if !ok || nextRes.Status != store.StatusOK {
		t.Fatalf("次日 00:15 主帧应照常求值 ok：%+v ok=%v", nextRes, ok)
	}

	// 迟到的 D 日日线事件不再触发重算。
	calls := h.loader.calls
	expectAck(t, deliverSourceAt(h, dailyView, "1d", bar0, "daily-late"))
	if h.loader.calls != calls {
		t.Fatalf("迟到日线不应重算已跳过的 23:15 主帧：calls %d → %d", calls, h.loader.calls)
	}
}

// T7：常规附加来源（4h 挂在 1h@15m 上）的实时汇合映射与缺漏补记：
// 00:00~04:00 的 4h 来源映射到 03:15~04:15 主帧；04:15~05:15 主帧不等 4h，到达即求值并补记缺失的 03:15。
func TestOffsetMainWith4hSourceConvergenceAndSweep(t *testing.T) {
	const h4View = "dataset_factor_h4"
	h := newOffsetSourceHarness(t, offset4hSourceDSL, "h4", "4h", "ftask_h4", h4View)
	setOffsetFrame(h, 3, "h4") // 03:15 ~ 04:15（包含 04:00）
	setOffsetFrame(h, 4, "h4") // 04:15 ~ 05:15（不含 4h 收盘）
	setOffsetFrame(h, 7, "h4") // 07:15 ~ 08:15（包含 08:00）
	setOffsetFrame(h, 8, "h4") // 08:15 ~ 09:15（不含 4h 收盘）

	// 1) 03:15 主帧等 00:00~04:00 的 4h 来源到达后汇合求值。
	h.now = offsetBarStart(3).Add(time.Hour + time.Minute)
	expectAck(t, deliverOffsetMain(h, 3))
	if _, found := offsetResultAt(h, 3); found {
		t.Fatal("03:15 主帧应等待 00:00~04:00 的 4h 来源")
	}
	expectAck(t, deliverSourceAt(h, h4View, "4h", bar0, "h4-00"))
	res3, ok := offsetResultAt(h, 3)
	if !ok || res3.Status != store.StatusOK {
		t.Fatalf("4h 来源到达后 03:15 主帧应求值 ok：%+v ok=%v", res3, ok)
	}

	// 2) 04:15 主帧不等 4h，到达即求值。
	h.now = offsetBarStart(4).Add(time.Hour + time.Minute)
	expectAck(t, deliverOffsetMain(h, 4))
	res4, ok := offsetResultAt(h, 4)
	if !ok || res4.Status != store.StatusOK {
		t.Fatalf("04:15 主帧不等 4h 应直接 ok：%+v ok=%v", res4, ok)
	}

	// 3) 07:15 主帧的 04:00~08:00 4h 来源缺失；08:15 主帧到齐后把 07:15 补记为 skipped(market_missing)。
	h.now = offsetBarStart(7).Add(time.Hour + time.Minute)
	expectAck(t, deliverOffsetMain(h, 7))
	if _, found := offsetResultAt(h, 7); found {
		t.Fatal("07:15 主帧应等待 04:00~08:00 的 4h 来源")
	}
	h.now = offsetBarStart(8).Add(time.Hour + time.Minute)
	expectAck(t, deliverOffsetMain(h, 8))
	skipped7, ok := offsetResultAt(h, 7)
	if !ok || skipped7.Status != store.StatusSkipped || skipped7.SkipReason != store.SkipMarketMissing ||
		!strings.Contains(string(skipped7.InputJSON), "附加来源（h4）的数据未到") {
		t.Fatalf("缺 4h 来源的 07:15 主帧应补记 market_missing：%+v ok=%v %s", skipped7, ok, skipped7.InputJSON)
	}
	res8, ok := offsetResultAt(h, 8)
	if !ok || res8.Status != store.StatusOK {
		t.Fatalf("08:15 主帧应照常 ok：%+v ok=%v", res8, ok)
	}
}
