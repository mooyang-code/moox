package bootstrap

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/packages/report"
)

func TestDatasetKeyDerivation(t *testing.T) {
	expectation, ok := datasetKey(store.Instance{InstanceID: "3f2a6c1e-0b7d-4a51-9c2e-111111111111", SpaceID: "crypto"}, "1h")
	if !ok || expectation.Key.DatasetID != "strategy_3f2a6c1e-0b7d-4a51-9c2e-111111111111" || expectation.Key.Freq != "1h" || expectation.Interval != time.Hour {
		t.Fatalf("数据集标识不符：%+v ok=%v", expectation, ok)
	}
	hashed, ok := datasetKey(store.Instance{InstanceID: "My Instance/with spaces and a very long name that exceeds limits", SpaceID: "crypto"}, "4h")
	if !ok || !strings.HasPrefix(hashed.Key.DatasetID, "strategy_") || len(hashed.Key.DatasetID) != len("strategy_")+16 || hashed.Interval != 4*time.Hour {
		t.Fatalf("不合法的实例 ID 应改用哈希：%+v", hashed)
	}
	if _, ok := datasetKey(store.Instance{InstanceID: "i1", SpaceID: "Bad Space"}, "1h"); ok {
		t.Fatal("不合法的空间 ID 应跳过")
	}
	if _, ok := datasetKey(store.Instance{InstanceID: "i1", SpaceID: "crypto"}, "7x"); ok {
		t.Fatal("不合法的周期应跳过")
	}
	offset, ok := datasetKey(store.Instance{InstanceID: "i1", SpaceID: "crypto"}, "1H@15m")
	if !ok || offset.Key.Freq != "1h@15m" || offset.Interval != time.Hour {
		t.Fatalf("偏移周期应保留规范写法与基础间隔：%+v ok=%v", offset, ok)
	}
	offsetHour, ok := datasetKey(store.Instance{InstanceID: "i1", SpaceID: "crypto"}, "4h@120m")
	if !ok || offsetHour.Key.Freq != "4h@2h" || offsetHour.Interval != 4*time.Hour {
		t.Fatalf("4h@120m 应归一为 4h@2h 且间隔为 4h：%+v ok=%v", offsetHour, ok)
	}
	if _, ok := datasetKey(store.Instance{InstanceID: "i1", SpaceID: "crypto"}, "1d@15m"); ok {
		t.Fatal("1d@15m 非法偏移应跳过")
	}
}

func TestInstanceDisplayName(t *testing.T) {
	if got := instanceDisplayName("动量轮动", "26d51f7e-4c40-4e33-b637-4ec72d4cd7e6"); got != "动量轮动（26d51f7e）" {
		t.Fatalf("实例名 %q，应为「定义名称（实例 ID 前 8 位）」", got)
	}
	if got := instanceDisplayName(" 短 ", "i1"); got != "短（i1）" {
		t.Fatalf("短实例 ID 应完整保留：%q", got)
	}
	if got := instanceDisplayName("  ", "i1"); got != "" {
		t.Fatalf("定义名称未知时应返回空：%q", got)
	}
	long := instanceDisplayName(strings.Repeat("策", maxDefinitionNameRunes+10), "i1")
	if want := strings.Repeat("策", maxDefinitionNameRunes-1) + "…（i1）"; long != want {
		t.Fatalf("过长的定义名称应截断：%q", long)
	}
}

// 期望清单带上实例名「定义名称（实例 ID 前 8 位）」，Monitor 用它命名策略数据集检查。
func TestInstanceObserverPublishesInstanceDisplayName(t *testing.T) {
	repo := openStore(t)
	seedEnabled(t, repo, "i1", nil, resolvedJSON)
	registry := prometheus.NewRegistry()
	observer, err := newInstanceObserver(repo, registry, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if err := observer.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := observer.expected["i1"].Name; got != "demo（i1）" {
		t.Fatalf("期望数据集名称 %q，应为 demo（i1）", got)
	}
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "moox_strategy_dataset_info" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "name" && label.GetValue() == "demo（i1）" {
					return
				}
			}
		}
	}
	t.Fatal("没有上报实例名称序列")
}

func TestInstanceObserverRegistersEnabledInstancesAndCountsPeriods(t *testing.T) {
	repo := openStore(t)
	seedEnabled(t, repo, "i1", nil, resolvedJSON)
	registry := prometheus.NewRegistry()
	observer, err := newInstanceObserver(repo, registry, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if err := observer.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(observer.expected) != 1 {
		t.Fatalf("应登记 1 个启用实例：%+v", observer.expected)
	}
	instance, err := repo.GetInstance(context.Background(), "i1")
	if err != nil {
		t.Fatal(err)
	}
	barEnd := time.Date(2026, 10, 1, 1, 0, 0, 0, time.UTC)
	observer.ObservePeriod(context.Background(), instance, "1h", barEnd.Add(-time.Hour), barEnd, store.StatusOK, "")
	observer.ObservePeriod(context.Background(), instance, "1h", barEnd.Add(time.Hour).Add(-time.Hour), barEnd.Add(time.Hour), store.StatusSkipped, "factor_missing")
	if got := testutil.ToFloat64(observer.periods.WithLabelValues("i1", "ok", "")); got != 1 {
		t.Fatalf("ok 计数不符：%v", got)
	}
	if got := testutil.ToFloat64(observer.periods.WithLabelValues("i1", "skipped", "factor_missing")); got != 1 {
		t.Fatalf("skipped 计数不符：%v", got)
	}
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, family := range families {
		found[family.GetName()] = true
	}
	for _, name := range []string{"moox_strategy_dataset_enabled", "moox_strategy_dataset_info", "moox_strategy_dataset_last_success_timestamp_seconds", "moox_strategy_dataset_output_watermark_timestamp_seconds", "moox_strategy_dataset_output_arrival_timestamp_seconds", "moox_strategy_period_total"} {
		if !found[name] {
			t.Fatalf("缺少指标 %s", name)
		}
	}
	// 输出水位是这根 K 线在存储里的开盘时间，与 Storage、因子同一口径。
	for _, family := range families {
		if family.GetName() == "moox_strategy_dataset_output_watermark_timestamp_seconds" {
			if got := family.GetMetric()[0].GetGauge().GetValue(); got != float64(barEnd.Add(-time.Hour).Unix()) {
				t.Fatalf("输出水位应为开盘时间：%v", got)
			}
		}
	}
	// 新启用、尚未刷新清单的实例在首次观测时自动登记。
	seedEnabled(t, repo, "i2", nil, resolvedJSON)
	second, err := repo.GetInstance(context.Background(), "i2")
	if err != nil {
		t.Fatal(err)
	}
	observer.ObservePeriod(context.Background(), second, "1h", barEnd.Add(-time.Hour), barEnd, store.StatusOK, "")
	if len(observer.expected) != 2 {
		t.Fatalf("首次观测应登记新实例：%+v", observer.expected)
	}
	// 停用后刷新清单即移出。
	session := "i1-session"
	if err := repo.DisableInstance(context.Background(), "i1", session, seedTime); err != nil {
		t.Fatal(err)
	}
	if err := observer.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := observer.expected["i1"]; ok || len(observer.expected) != 1 {
		t.Fatalf("停用实例应移出清单：%+v", observer.expected)
	}
}

// 新启用、从未处理过周期的实例登记后立即有一次“空”运行，起点是启用（会话创建）时刻：Monitor 不会在首个事件到达之前把它判为
// “尚未上报”，输出水位不推进，首期没有结果时仍会在容忍的间隔数之后告警；进程重启后重新登记不会把宽限重新开始。
func TestInstanceObserverGivesNewInstanceFirstPeriodGrace(t *testing.T) {
	repo := openStore(t)
	seedEnabled(t, repo, "i1", nil, resolvedJSON)
	instance, err := repo.GetInstance(context.Background(), "i1")
	if err != nil || instance.SessionID == nil {
		t.Fatalf("读取实例失败：%+v %v", instance, err)
	}
	session, err := repo.GetSession(context.Background(), *instance.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	enabledAt := session.CreatedAt.UTC().Unix()
	registerAt := func(now time.Time) func(string) (float64, bool) {
		registry := prometheus.NewRegistry()
		observer, err := newInstanceObserver(repo, registry, t.Logf)
		if err != nil {
			t.Fatal(err)
		}
		observer.now = func() time.Time { return now }
		if err := observer.refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		return func(name string) (float64, bool) {
			families, err := registry.Gather()
			if err != nil {
				t.Fatal(err)
			}
			for _, family := range families {
				if family.GetName() == name && len(family.GetMetric()) > 0 {
					return family.GetMetric()[0].GetGauge().GetValue(), true
				}
			}
			return 0, false
		}
	}
	value := registerAt(session.CreatedAt.Add(5 * time.Minute))
	if got, ok := value("moox_strategy_dataset_last_success_timestamp_seconds"); !ok || int64(got) != enabledAt {
		t.Fatalf("登记后应有首期宽限（最近成功=启用时刻）：%v ok=%v", got, ok)
	}
	if got, ok := value("moox_strategy_dataset_output_watermark_timestamp_seconds"); ok && got != 0 {
		t.Fatalf("宽限不能推进输出水位：%v", got)
	}
	// 实例久未产出、进程重启后重新登记：起点仍是启用时刻，不会重新开始等待。
	restarted := registerAt(session.CreatedAt.Add(30 * time.Hour))
	if got, _ := restarted("moox_strategy_dataset_last_success_timestamp_seconds"); int64(got) != enabledAt {
		t.Fatalf("重启后宽限起点不应后移：%v，期望 %d", got, enabledAt)
	}
}

// 模块暂停（含恢复追赶）时期望清单带暂停标记：实例的 enabled 序列为 0，Monitor 不报“运行过期”；放行后恢复为 1。
func TestInstanceObserverMarksExpectationsPausedWhileHalted(t *testing.T) {
	repo := openStore(t)
	seedEnabled(t, repo, "i1", nil, resolvedJSON)
	registry := prometheus.NewRegistry()
	observer, err := newInstanceObserver(repo, registry, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	halted := true
	observer.SetHalted(func() bool { return halted })
	enabled := func() float64 {
		t.Helper()
		if err := observer.refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		families, err := registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, family := range families {
			if family.GetName() == "moox_strategy_dataset_enabled" && len(family.GetMetric()) == 1 {
				return family.GetMetric()[0].GetGauge().GetValue()
			}
		}
		t.Fatal("没有上报实例的 enabled 序列")
		return -1
	}
	if got := enabled(); got != 0 || !observer.expected["i1"].Paused {
		t.Fatalf("暂停时应带暂停标记、enabled=0，实际 enabled=%v paused=%t", got, observer.expected["i1"].Paused)
	}
	halted = false
	if got := enabled(); got != 1 || observer.expected["i1"].Paused {
		t.Fatalf("放行后应恢复 enabled=1，实际 enabled=%v paused=%t", got, observer.expected["i1"].Paused)
	}
}

// 上游历史补齐中：实例期望带暂停标记与原因“历史补齐中”（enabled=-1，Monitor 显示“待生效”）；
// 模块暂停的优先级更高（enabled=0，无原因）；补齐结束后恢复为 1。
func TestInstanceObserverMarksExpectationsPausedWhileSeeding(t *testing.T) {
	repo := openStore(t)
	seedEnabled(t, repo, "i1", nil, resolvedJSON)
	registry := prometheus.NewRegistry()
	observer, err := newInstanceObserver(repo, registry, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	seeding, halted := true, false
	observer.SetSeeding(func(string, input.Resolved) bool { return seeding })
	observer.SetHalted(func() bool { return halted })
	enabled := func() float64 {
		t.Helper()
		if err := observer.refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		families, err := registry.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, family := range families {
			if family.GetName() == "moox_strategy_dataset_enabled" && len(family.GetMetric()) == 1 {
				return family.GetMetric()[0].GetGauge().GetValue()
			}
		}
		t.Fatal("没有上报实例的 enabled 序列")
		return 99
	}
	if got := enabled(); got != -1 || observer.expected["i1"].PauseReason != report.PauseHistorySeeding {
		t.Fatalf("补齐中应 enabled=-1 且带原因，实际 enabled=%v expectation=%+v", got, observer.expected["i1"])
	}
	halted = true
	if got := enabled(); got != 0 || observer.expected["i1"].PauseReason != "" {
		t.Fatalf("模块暂停优先：应 enabled=0 且无原因，实际 enabled=%v expectation=%+v", got, observer.expected["i1"])
	}
	halted, seeding = false, false
	if got := enabled(); got != 1 || observer.expected["i1"].Paused {
		t.Fatalf("补齐结束后应恢复 enabled=1，实际 enabled=%v paused=%t", got, observer.expected["i1"].Paused)
	}
}
