package input

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/frame"

	"github.com/mooyang-code/moox/modules/strategy/internal/readiness"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/period"
)

// T7：主帧 bar 与 View 频率按完整规范写法比对；主帧 1h@15m 绑 1h View（及反向、双市场不同偏移）报“周期相同但偏移不同”；
// 交易时段市场使用 1h@15m 拒绝。
func TestResolveOffsetViewBindingChecks(t *testing.T) {
	offsetDSL := `name: offset_demo
bar: 1h@15m
rules:
  - id: r
    type: rank
    score: "ma_20"
    select: {top: 1}
    weight: 1
portfolio: {max_missing: 1}
`
	// 1) 主帧 1h@15m 绑到 1h 的 View：明确报“周期相同但偏移不同”。
	client := newFakeClient("spot")
	_, _, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, parseStrategy(t, offsetDSL))
	if err == nil || !strings.Contains(err.Error(), "周期相同但偏移不同") {
		t.Fatalf("1h@15m 绑 1h View 应报周期相同但偏移不同，实际 %v", err)
	}

	// 2) 反向：主帧 1h 绑到 1h@15m 的 View 同样报“周期相同但偏移不同”。
	view := client.views["dataset_factor_1h"]
	view.Frequency = "1h@15m"
	client.views["dataset_factor_1h"] = view
	plain1hDSL := strings.Replace(offsetDSL, "bar: 1h@15m", "bar: 1h", 1)
	_, _, err = Resolve(context.Background(), client, "space", []string{"ftask_1h"}, parseStrategy(t, plain1hDSL))
	if err == nil || !strings.Contains(err.Error(), "周期相同但偏移不同") {
		t.Fatalf("1h 绑 1h@15m View 应报周期相同但偏移不同，实际 %v", err)
	}

	// 3) 偏移不同（1h@15m vs 1h@30m）同样报“周期相同但偏移不同”。
	view.Frequency = "1h@30m"
	client.views["dataset_factor_1h"] = view
	_, _, err = Resolve(context.Background(), client, "space", []string{"ftask_1h"}, parseStrategy(t, offsetDSL))
	if err == nil || !strings.Contains(err.Error(), "周期相同但偏移不同") {
		t.Fatalf("1h@15m 绑 1h@30m View 应报周期相同但偏移不同，实际 %v", err)
	}

	// 4) 匹配（含别名 1H@15m 归一）通过。
	view.Frequency = "1H@15m"
	client.views["dataset_factor_1h"] = view
	resolved, _, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, parseStrategy(t, offsetDSL))
	if err != nil {
		t.Fatalf("1h@15m 绑 1H@15m View 应通过：%v", err)
	}
	if resolved.Bar != "1h@15m" {
		t.Fatalf("resolved.Bar = %q，期望 1h@15m", resolved.Bar)
	}

	// 5) 双市场主帧（无 bar 断言）：一个 1h@15m、一个 1h 应报“周期相同但偏移不同”。
	dual := newDualClient()
	spotView := dual.views["dataset_factor_1h"]
	spotView.Frequency = "1h@15m"
	dual.views["dataset_factor_1h"] = spotView
	dualNoBar := `name: dual_offset_mismatch
market: {select: both, prefer: swap}
rules:
  - id: r
    type: rank
    score: "ma_20"
    select: {top: 1}
    weight: 1
`
	_, _, err = Resolve(context.Background(), dual, "space", []string{"ftask_1h", "ftask_swap1h"}, parseStrategy(t, dualNoBar))
	if err == nil || !strings.Contains(err.Error(), "周期相同但偏移不同") {
		t.Fatalf("双市场偏移不同应报错，实际 %v", err)
	}

	// 6) 交易时段市场（A 股 cn_stock）绑定 1h@15m View 应拒绝。
	stockClient := newFakeClient("spot")
	stockClient.datasets["ds_kline"] = upstream.DatasetInfo{
		DatasetID: "ds_kline", Status: "active", Frequency: "1h@15m", Retention: "forever",
		Attributes: map[string]string{"market_type": "equity", "calendar": "cn_stock"},
	}
	stockView := stockClient.views["dataset_factor_1h"]
	stockView.Frequency = "1h@15m"
	stockClient.views["dataset_factor_1h"] = stockView
	stockDS := stockClient.datasets["dataset_factor_1h"]
	stockDS.Attributes = map[string]string{"source_dataset_id": "ds_kline", "calendar": "cn_stock"}
	stockClient.datasets["dataset_factor_1h"] = stockDS
	_, _, err = Resolve(context.Background(), stockClient, "space", []string{"ftask_1h"}, parseStrategy(t, offsetDSL))
	if err == nil || !strings.Contains(err.Error(), "交易时段市场不支持 K 线偏移") {
		t.Fatalf("交易时段市场使用 1h@15m 应拒绝，实际 %v", err)
	}
}

// T7 & §6.2：附加来源 checkSourceBar 允许相位不同；ExpectedSources / ExpectedViews / SourceTargetBarEnd 严格互逆；
// 运行时 LoadBar 按 as-of 读最近一根已收盘来源行。
func TestOffsetSourcesBindingExpectedViewsAndAsOf(t *testing.T) {
	// checkSourceBar 允许相位不同，但基础周期须严格更长且整除。
	for _, tc := range []struct{ main, source string }{
		{"1h@15m", "1d"},
		{"1h@15m", "4h"},
		{"1h@15m", "4h@30m"},
		{"1h@15m", "4h@15m"},
		{"1h", "4h@15m"},
	} {
		if err := checkSourceBar("slow", period.DefaultCalendar, tc.main, tc.source); err != nil {
			t.Fatalf("checkSourceBar(%s, %s) 应通过：%v", tc.main, tc.source, err)
		}
	}
	for _, tc := range []struct{ main, source string }{
		{"1h@15m", "1h"},
		{"1h@15m", "1h@30m"},
		{"1h@15m", "90m"},
	} {
		if err := checkSourceBar("slow", period.DefaultCalendar, tc.main, tc.source); err == nil {
			t.Fatalf("checkSourceBar(%s, %s) 应拒绝", tc.main, tc.source)
		}
	}
	if err := checkSourceBar("daily", "cn_stock", "1h@15m", "1d"); err == nil || !strings.Contains(err.Error(), "交易时段市场不支持 K 线偏移") {
		t.Fatalf("A 股带偏移主帧应拒绝：%v", err)
	}
	if err := checkSourceBar("daily", "cn_stock", "1h", "4h@15m"); err == nil || !strings.Contains(err.Error(), "交易时段市场不支持 K 线偏移") {
		t.Fatalf("A 股带偏移来源应拒绝：%v", err)
	}

	// 1) 1h@15m 主帧 + 1d 来源：收盘在次日 00:15 的 23:15 主帧等 D 日日线（D+1 00:00 收盘）。
	client := newFakeClient("spot")
	mainView := client.views["dataset_factor_1h"]
	mainView.Frequency = "1h@15m"
	client.views["dataset_factor_1h"] = mainView
	withDailySource(client, "spot", "")
	offsetSourceDSL := strings.Replace(sourceDSL, "bar: 1h", "bar: 1h@15m", 1)
	resolved, program, err := ResolveTasks(context.Background(), client, "space", sourceTasks(), parseStrategy(t, offsetSourceDSL))
	if err != nil {
		t.Fatalf("1h@15m + 1d 来源绑定失败：%v", err)
	}

	dayD := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	dailyClose := time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)
	targetEnd, err := resolved.SourceTargetBarEnd(dailyClose)
	if err != nil || !targetEnd.Equal(time.Date(2026, 10, 2, 0, 15, 0, 0, time.UTC)) {
		t.Fatalf("D 日日线应映射到次日 00:15 主帧：got=%s err=%v", targetEnd, err)
	}
	for _, tc := range []struct {
		barEnd   time.Time
		wantWait bool
	}{
		{time.Date(2026, 10, 1, 23, 15, 0, 0, time.UTC), false}, // 22:15~23:15
		{time.Date(2026, 10, 2, 0, 15, 0, 0, time.UTC), true},   // 23:15~00:15（包含 00:00）
		{time.Date(2026, 10, 2, 1, 15, 0, 0, time.UTC), false},  // 00:15~01:15
	} {
		views, err := resolved.ExpectedViews(tc.barEnd)
		if err != nil {
			t.Fatalf("ExpectedViews(%s)：%v", tc.barEnd, err)
		}
		gotWait := strings.Contains(strings.Join(views, ","), "dataset_factor_d1d")
		if gotWait != tc.wantWait {
			t.Fatalf("barEnd=%s：等待日线=%v，期望 %v（views=%v）", tc.barEnd, gotWait, tc.wantWait, views)
		}
	}

	// as-of 读取：22:15 主帧读 D-1 日线，23:15 主帧和 00:15 主帧读 D 日日线。
	var readStarts []time.Time
	client.rows = func(query upstream.Query) ([]frame.Row, uint64, error) {
		if query.DatasetID == "dataset_factor_d1d" {
			readStarts = append(readStarts, query.Start)
			return rowsAt(query.Start, map[string]map[string]float64{"BTC-USDT": {"close": 10, "ma__20": 9}}), 7, nil
		}
		return rowsAt(query.End.Add(-time.Nanosecond), map[string]map[string]float64{"BTC-USDT": {"ma_20": 1}}), 1, nil
	}
	for _, tc := range []struct {
		mainStart time.Time
		wantDay   time.Time
	}{
		{time.Date(2026, 10, 1, 22, 15, 0, 0, time.UTC), dayD.Add(-24 * time.Hour)},
		{time.Date(2026, 10, 1, 23, 15, 0, 0, time.UTC), dayD},
		{time.Date(2026, 10, 2, 0, 15, 0, 0, time.UTC), dayD},
	} {
		readStarts = nil
		_, err := Loader{Client: client}.LoadBar(context.Background(), "space", resolved, program, Bar{BarStart: tc.mainStart, Readiness: map[string]readiness.Result{}})
		if err != nil {
			t.Fatalf("LoadBar(%s)：%v", tc.mainStart, err)
		}
		if len(readStarts) != 1 || !readStarts[0].Equal(tc.wantDay) {
			t.Fatalf("mainStart=%s 应读日线 %s，实际 %v", tc.mainStart, tc.wantDay, readStarts)
		}
	}

	// 2) 常规附加来源：4h、4h@30m、4h@15m 挂在 1h@15m 上的正向/反向汇合映射互逆。
	for _, tc := range []struct {
		sourceBar       string
		sourceClose     time.Time
		wantTargetEnd   time.Time
		notExpectedEnds []time.Time
	}{
		{
			sourceBar:       "4h",
			sourceClose:     time.Date(2026, 10, 1, 4, 0, 0, 0, time.UTC),
			wantTargetEnd:   time.Date(2026, 10, 1, 4, 15, 0, 0, time.UTC),
			notExpectedEnds: []time.Time{time.Date(2026, 10, 1, 3, 15, 0, 0, time.UTC), time.Date(2026, 10, 1, 5, 15, 0, 0, time.UTC)},
		},
		{
			sourceBar:       "4h@30m",
			sourceClose:     time.Date(2026, 10, 1, 4, 30, 0, 0, time.UTC),
			wantTargetEnd:   time.Date(2026, 10, 1, 5, 15, 0, 0, time.UTC),
			notExpectedEnds: []time.Time{time.Date(2026, 10, 1, 4, 15, 0, 0, time.UTC), time.Date(2026, 10, 1, 6, 15, 0, 0, time.UTC)},
		},
		{
			sourceBar:       "4h@15m",
			sourceClose:     time.Date(2026, 10, 1, 4, 15, 0, 0, time.UTC),
			wantTargetEnd:   time.Date(2026, 10, 1, 4, 15, 0, 0, time.UTC),
			notExpectedEnds: []time.Time{time.Date(2026, 10, 1, 3, 15, 0, 0, time.UTC), time.Date(2026, 10, 1, 5, 15, 0, 0, time.UTC)},
		},
	} {
		r := Resolved{
			Market:   dsl.SingleMarket("spot"),
			Tasks:    map[string]TaskBinding{"spot": {DatasetID: "main_v"}},
			Bar:      "1h@15m",
			Calendar: period.DefaultCalendar,
			Sources: map[string]SourceBinding{
				"h4": {
					Bar:      tc.sourceBar,
					Calendar: period.DefaultCalendar,
					Tasks:    map[string]TaskBinding{"spot": {DatasetID: "h4_v"}},
				},
			},
		}
		gotTarget, err := r.SourceTargetBarEnd(tc.sourceClose)
		if err != nil || !gotTarget.Equal(tc.wantTargetEnd) {
			t.Fatalf("source=%s close=%s：映射到 %s，期望 %s（err=%v）", tc.sourceBar, tc.sourceClose, gotTarget, tc.wantTargetEnd, err)
		}
		expected, err := r.ExpectedSources(tc.wantTargetEnd)
		if err != nil || strings.Join(expected, ",") != "h4" {
			t.Fatalf("source=%s targetEnd=%s：应等 h4，实际 %v err=%v", tc.sourceBar, tc.wantTargetEnd, expected, err)
		}
		for _, other := range tc.notExpectedEnds {
			got, err := r.ExpectedSources(other)
			if err != nil || len(got) != 0 {
				t.Fatalf("source=%s barEnd=%s：不应等 h4，实际 %v err=%v", tc.sourceBar, other, got, err)
			}
		}
	}
}
