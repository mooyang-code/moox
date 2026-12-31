package fetchplan

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/packages/seriesset"
	"github.com/stretchr/testify/require"
)

func testPlanOptions() PlanOptions {
	return PlanOptions{
		SpaceID: "crypto", Markets: map[string][]string{"spot": {"ap-nanjing"}, "swap": {"ap-hongkong"}},
		SymbolsPerFunction: 50, DefaultLatenessS: 15,
		Fetch: marketfetch.PlanFetch{Concurrency: 5, RPS: 50, Burst: 50, FeedConcurrency: 10},
	}
}

func testGroups(count int, frequencies ...string) []TaskGroup {
	subjects := make([]string, 0, count)
	for i := 0; i < count; i++ {
		subjects = append(subjects, fmt.Sprintf("S%03d-USDT", i))
	}
	groups := make([]TaskGroup, 0, len(frequencies))
	for _, frequency := range frequencies {
		groups = append(groups, TaskGroup{
			Provider: "binance", SourceID: "binance", MarketType: "spot", MarketID: "crypto", InstrumentType: "spot",
			DatasetID: "ds_spot_" + frequency, Frequency: frequency, Subjects: append([]string(nil), subjects...),
		})
	}
	return groups
}

// timing 是测试里建计划用的时间：默认提前量 2 分钟，交接截止视为已改成功。
func timing(now time.Time) PlanTiming {
	return PlanTiming{Now: now, Lead: planLeadTime}
}

func TestBuildDesiredStateShardsAndIndexes(t *testing.T) {
	state, err := BuildDesiredState(testPlanOptions(), testGroups(120, "1m", "1h"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Functions) != 3 {
		t.Fatalf("functions=%d want 3", len(state.Functions))
	}
	seen := map[string]string{}
	for name, function := range state.Functions {
		if !strings.HasPrefix(name, "moox-crypto-binance-spot-nanjing-") || function.Region != "ap-nanjing" || function.Cron != "0 * * * * * *" {
			t.Fatalf("unexpected function %s %+v", name, function)
		}
		dataset := findPlanDataset(function.Plan, "ds_spot_1m|1m")
		if dataset == nil || len(dataset.Copies) != 1 || len(dataset.Copies[0].Subjects) > 50 {
			t.Fatalf("bad dataset in %s: %+v", name, dataset)
		}
		for _, subject := range dataset.Copies[0].Subjects {
			if previous, dup := seen[subject.ID]; dup {
				t.Fatalf("%s assigned to %s and %s", subject.ID, previous, name)
			}
			seen[subject.ID] = name
		}
		// 序号必须等于规范排序后的下标。
		for _, subject := range dataset.Copies[0].Subjects {
			if want, _ := state.Datasets["ds_spot_1m|1m"].seriesIndex(subject.ID, marketfetch.PlanSeriesTag("crypto", function.Plan.Market)); want != subject.Index {
				t.Fatalf("%s index=%d want %d", subject.ID, subject.Index, want)
			}
		}
	}
	if len(seen) != 120 {
		t.Fatalf("assigned %d subjects want 120", len(seen))
	}
	hourly, err := BuildDesiredState(testPlanOptions(), testGroups(10, "1h"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, function := range hourly.Functions {
		if function.Cron != "0 0 * * * * *" {
			t.Fatalf("hourly cron=%q", function.Cron)
		}
	}
}

func TestBuildDesiredStateHashMatchesSharedPackage(t *testing.T) {
	state, err := BuildDesiredState(testPlanOptions(), testGroups(5, "1m"), nil)
	if err != nil {
		t.Fatal(err)
	}
	dataset := state.Datasets["ds_spot_1m|1m"]
	series := make([]seriesset.Series, 0, 5)
	for i := 0; i < 5; i++ {
		series = append(series, seriesset.Series{SubjectID: fmt.Sprintf("S%03d-USDT", i), SeriesTag: marketfetch.PlanSeriesTag("crypto", marketfetch.PlanMarket{Provider: "binance", SourceID: "binance", MarketType: "spot"})})
	}
	set, err := seriesset.Canonicalize(series)
	if err != nil || set.Hash != dataset.Hash || dataset.Count != 5 {
		t.Fatalf("hash=%s want %s count=%d err=%v", dataset.Hash, set.Hash, dataset.Count, err)
	}
}

func TestBuildDesiredStateRequiresRegions(t *testing.T) {
	options := testPlanOptions()
	options.Markets = nil
	if _, err := BuildDesiredState(options, testGroups(3, "1m"), nil); err == nil {
		t.Fatal("expected a missing region error")
	}
}

func TestStableAssignmentKeepsSubjectsInPlace(t *testing.T) {
	options := testPlanOptions()
	first, err := BuildDesiredState(options, testGroups(120, "1m"), nil)
	if err != nil {
		t.Fatal(err)
	}
	previous := map[string]*PlanFunction{}
	for name, function := range first.Functions {
		previous[name] = function
	}
	groups := testGroups(121, "1m")
	groups[0].Subjects = append(groups[0].Subjects[:5], groups[0].Subjects[6:]...) // 去掉 S005，加上 S120
	second, err := BuildDesiredState(options, groups, previous)
	if err != nil {
		t.Fatal(err)
	}
	moved := 0
	for name, function := range second.Functions {
		before := map[string]struct{}{}
		if old := previous[name]; old != nil {
			for _, subject := range old.Plan.Datasets[0].Copies[0].Subjects {
				before[subject.ID] = struct{}{}
			}
		}
		for _, subject := range function.Plan.Datasets[0].Copies[0].Subjects {
			if _, ok := before[subject.ID]; !ok {
				moved++
			}
		}
	}
	if moved != 1 {
		t.Fatalf("%d subjects changed function, want only the new one", moved)
	}
}

func TestBuildPlanContentLifecycle(t *testing.T) {
	options := testPlanOptions()
	now := time.Date(2026, 10, 12, 8, 30, 20, 0, time.UTC)
	desired, err := BuildDesiredState(options, testGroups(60, "1m"), nil)
	require.NoError(t, err)
	first, changed, _, err := BuildPlanContent(nil, nil, desired, timing(now))
	require.NoError(t, err)
	require.True(t, changed)
	change := first.Datasets["ds_spot_1m|1m"]
	require.Equal(t, PlanActionAppend, change.Action)
	require.Equal(t, time.Date(2026, 10, 12, 8, 33, 0, 0, time.UTC).Unix(), change.P)
	require.True(t, change.Register)
	require.True(t, change.Timeline)
	require.Equal(t, change.P, change.TimelineFrom)
	for _, function := range first.Functions {
		require.True(t, function.Create && function.Push, "new function must be created and pushed: %+v", function)
		_, err := marketfetch.EncodePlan(function.Target)
		require.NoError(t, err)
		dataset := findPlanDataset(function.Target, "ds_spot_1m|1m")
		require.Len(t, dataset.Copies, 1)
		require.Equal(t, change.P, dataset.Copies[0].From)
		require.Equal(t, planCron(function.Target), function.Cron)
	}

	// 已生效后没有变化：不产生新计划。
	appliedFunctions, appliedDatasets := first.Applied()
	again, err := BuildDesiredState(options, testGroups(60, "1m"), appliedFunctions)
	require.NoError(t, err)
	_, changed, _, err = BuildPlanContent(appliedFunctions, appliedDatasets, again, timing(now.Add(time.Hour)))
	require.NoError(t, err)
	require.False(t, changed, "unchanged state produced a plan")

	// 去掉一个标的：头份已过，加一份；每个函数都带两份，旧份在前、新份从 P 起。
	groups := testGroups(60, "1m")
	groups[0].Subjects = groups[0].Subjects[1:]
	next, err := BuildDesiredState(options, groups, appliedFunctions)
	require.NoError(t, err)
	second, changed, _, err := BuildPlanContent(appliedFunctions, appliedDatasets, next, timing(now.Add(time.Hour)))
	require.NoError(t, err)
	require.True(t, changed)
	secondChange := second.Datasets["ds_spot_1m|1m"]
	require.Equal(t, PlanActionAppend, secondChange.Action)
	require.Equal(t, []string{"S000-USDT"}, secondChange.Removed)
	require.True(t, secondChange.Register)
	require.Len(t, secondChange.Copies, 2)
	for _, function := range second.Functions {
		dataset := findPlanDataset(function.Target, "ds_spot_1m|1m")
		require.Len(t, dataset.Copies, 2, function.Name)
		require.Equal(t, change.P, dataset.Copies[0].From)
		require.Equal(t, secondChange.P, dataset.Copies[1].From)
		_, ok := dataset.SelectCopy(time.Unix(secondChange.P-60, 0))
		require.True(t, ok, "old copy must serve periods before P")
		selected, _ := dataset.SelectCopy(time.Unix(secondChange.P, 0))
		require.Equal(t, secondChange.Hash, selected.Hash, "new copy must serve P itself")
	}

	// 旧份过了窗口（P + 截止 + 5 秒）：下一份计划只裁剪，函数只留新份。
	functions, datasets := second.Applied()
	unchanged, err := BuildDesiredState(options, groups, functions)
	require.NoError(t, err)
	_, changed, _, err = BuildPlanContent(functions, datasets, unchanged, timing(time.Unix(secondChange.P+15+4, 0)))
	require.NoError(t, err)
	require.False(t, changed, "旧份还在窗口里，不裁")
	third, changed, _, err := BuildPlanContent(functions, datasets, unchanged, timing(time.Unix(secondChange.P+15+5, 0)))
	require.NoError(t, err)
	require.True(t, changed)
	trimmed := third.Datasets["ds_spot_1m|1m"]
	require.Equal(t, PlanActionKeep, trimmed.Action)
	require.True(t, trimmed.Trimmed)
	require.Len(t, trimmed.Copies, 1)
	require.False(t, trimmed.Register)
	require.Empty(t, third.planCreatedTimeline("crypto"), "只裁剪的计划不写时间线")
	for _, function := range third.Functions {
		require.Len(t, findPlanDataset(function.Target, "ds_spot_1m|1m").Copies, 1)
	}
}

func TestBuildPlanContentRetiresFunctionsAndDatasets(t *testing.T) {
	options := testPlanOptions()
	now := time.Date(2026, 10, 12, 8, 30, 0, 0, time.UTC)
	desired, _ := BuildDesiredState(options, testGroups(120, "1m"), nil)
	first, _, _, err := BuildPlanContent(nil, nil, desired, timing(now))
	require.NoError(t, err)
	functions, datasets := first.Applied()
	small, err := BuildDesiredState(options, testGroups(20, "1m"), functions)
	require.NoError(t, err)
	later := now.Add(time.Hour)
	second, _, _, err := BuildPlanContent(functions, datasets, small, timing(later))
	require.NoError(t, err)
	retired := 0
	for _, function := range second.Functions {
		if function.New != nil {
			continue
		}
		retired++
		dataset := findPlanDataset(function.Target, "ds_spot_1m|1m")
		require.Len(t, dataset.Copies, 2, "旧份过窗口之前函数照常带旧份")
		require.Empty(t, dataset.Copies[1].Subjects, "retired function must stop after P")
		_, err := marketfetch.EncodePlan(function.Target)
		require.NoError(t, err)
		require.NotEmpty(t, function.Cron, "定时器开着，迟到的旧周期还能提交")
	}
	require.NotZero(t, retired, "expected retired functions")

	// 旧份过窗口后：这些函数没有数据集了，Target 为空、只停定时器。
	functions, datasets = second.Applied()
	p := second.Datasets["ds_spot_1m|1m"].P
	third, changed, _, err := BuildPlanContent(functions, datasets, small, timing(time.Unix(p+20, 0)))
	require.NoError(t, err)
	require.True(t, changed)
	stopped := 0
	for _, function := range third.Functions {
		if function.New == nil {
			require.Nil(t, function.Target)
			require.Empty(t, function.Cron)
			require.True(t, function.Push)
			stopped++
		}
	}
	require.Equal(t, retired, stopped)

	// 数据集整体不再采集：头份还没开始时原地换成停止份，保留它的 hash。
	firstFunctions, firstDatasets := first.Applied()
	head := first.Datasets["ds_spot_1m|1m"]
	gone, changed, _, err := BuildPlanContent(firstFunctions, firstDatasets, &DesiredState{Datasets: map[string]*DesiredDataset{}, Functions: map[string]*PlanFunction{}}, timing(now))
	require.NoError(t, err)
	require.True(t, changed)
	stop := gone.Datasets["ds_spot_1m|1m"]
	require.Equal(t, PlanActionReplace, stop.Action)
	require.True(t, stop.Stopped)
	require.Len(t, stop.Copies, 1)
	require.True(t, stop.Copies[0].Stop)
	require.Equal(t, head.Copies[0].Hash, stop.Copies[0].Hash)
	require.False(t, stop.Register)
	require.Len(t, gone.planCreatedTimeline("crypto"), 1, "停止行在建计划时写")
}

func TestNextBoundaryAlignsWithKlineGrid(t *testing.T) {
	cases := []struct {
		frequency string
		at        time.Time
		want      time.Time
	}{
		// 1h、1d 与原先按 Unix 秒取整的结果相同。
		{"1h", time.Date(2026, 10, 12, 9, 2, 0, 0, time.UTC), time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC)},
		{"1h", time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC), time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC)},
		{"1d", time.Date(2026, 10, 12, 0, 0, 1, 0, time.UTC), time.Date(2026, 10, 13, 0, 0, 0, 0, time.UTC)},
		{"1d", time.Date(2026, 10, 13, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 13, 0, 0, 0, 0, time.UTC)},
		// 1w 落在周一 UTC 零点，而不是 Unix 取模得到的周四。
		{"1w", time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC), time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)},
		{"1w", time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)},
		{"1w", time.Date(2026, 10, 19, 0, 0, 1, 0, time.UTC), time.Date(2026, 10, 26, 0, 0, 0, 0, time.UTC)},
		// 非 UTC 输入按同一时刻处理。
		{"1w", time.Date(2026, 10, 19, 7, 0, 0, 0, time.FixedZone("CST", 8*60*60)), time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)},
		{"1mo", time.Date(2026, 10, 1, 0, 0, 1, 0, time.UTC), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)},
	}
	for _, tc := range cases {
		frequency, err := marketdata.ParseFrequency(tc.frequency)
		if err != nil {
			t.Fatalf("parse %s: %v", tc.frequency, err)
		}
		got := nextBoundary("crypto", frequency, tc.at)
		if !got.Equal(tc.want) || got.Location() != time.UTC {
			t.Fatalf("%s at %s: got %s want %s", tc.frequency, tc.at, got, tc.want)
		}
		if frequency.Duration() > 0 {
			// 与采集触发（frequencyDue）、检查（alignUp）用的是同一张网格。
			if !got.Truncate(frequency.Duration()).Equal(got) {
				t.Fatalf("%s boundary %s is not on the Truncate grid", tc.frequency, got)
			}
		}
	}
	if weekday := nextBoundary("crypto", marketdata.FrequencyWeek, time.Date(2026, 10, 16, 0, 0, 0, 0, time.UTC)).Weekday(); weekday != time.Monday {
		t.Fatalf("1w boundary weekday=%s", weekday)
	}
}

// 任务选的资金费率要原样进到计划与计划构造的请求里，执行端才知道要取这一列。
// 请求里每一项实际选中的字段，由执行面 marketfetch 的 TestPlanCarriesFundingRateIntoRequests 验证。
func TestDesiredPlanCarriesFundingRateIntoRequests(t *testing.T) {
	groups := testGroups(3, "1h")
	groups[0].OutputFields = []string{"close", domain.FieldFundingRate}
	state, err := BuildDesiredState(testPlanOptions(), groups, nil)
	require.NoError(t, err)
	require.NotEmpty(t, state.Functions)
	scheduled := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	for name, function := range state.Functions {
		dataset := findPlanDataset(function.Plan, "ds_spot_1h|1h")
		require.NotNil(t, dataset)
		require.Contains(t, dataset.OutputFields, domain.FieldFundingRate)
		// 生效起点由对账选定，这里固定成 1，再用这份计划构造整点的请求。
		dataset.Copies[0].From = 1
		requests, err := function.Plan.BuildRequests("crypto", name, "r", scheduled)
		require.NoError(t, err)
		require.Len(t, requests, 1, name)
		require.Equal(t, "1h", requests[0].Frequency)
		require.NotEmpty(t, requests[0].Request.Items)
		raw, err := json.Marshal(requests[0].Request)
		require.NoError(t, err)
		require.Contains(t, string(raw), domain.FieldFundingRate, "%s 的请求没有带上资金费率", name)
	}
}

// 现货与合约函数拿到各自市场的拉取参数与 SCF 截止；未写覆盖的市场用空间值。
func TestBuildDesiredStateUsesPerMarketFetchAndLateness(t *testing.T) {
	options := testPlanOptions()
	options.MarketFetch = map[string]marketfetch.PlanFetch{"swap": {Concurrency: 5, RPS: 50, Burst: 50, FeedConcurrency: 10, NotBeforeMS: 8000}}
	options.MarketLatenessS = map[string]int{"swap": 20}
	groups := testGroups(10, "1m")
	swap := testGroups(10, "1m")[0]
	swap.MarketType, swap.InstrumentType, swap.DatasetID = "swap", "swap", "ds_swap_1m"
	groups = append(groups, swap)
	state, err := BuildDesiredState(options, groups, nil)
	require.NoError(t, err)
	for _, function := range state.Functions {
		switch function.Plan.Market.MarketType {
		case "swap":
			require.Equal(t, 8000, function.Plan.Fetch.NotBeforeMS)
			require.Equal(t, 20, function.Plan.Datasets[0].LatenessS)
		case "spot":
			require.Zero(t, function.Plan.Fetch.NotBeforeMS)
			require.Equal(t, 15, function.Plan.Datasets[0].LatenessS)
		}
	}
	require.Equal(t, 20, state.Datasets["ds_swap_1m|1m"].LatenessS)
}

// 拉取参数与允许迟到时间先找市场键 <数据源>-<品种>，没有再按品种，最后用空间默认：同品种的两家数据源可以各自覆盖。
func TestPerMarketOverridesMatchTheMarketKeyBeforeTheType(t *testing.T) {
	options := testPlanOptions()
	options.MarketFetch = map[string]marketfetch.PlanFetch{"swap": {Concurrency: 3}, "binance-swap": {Concurrency: 7}}
	options.MarketLatenessS = map[string]int{"swap": 20, "binance-swap": 30}
	require.Equal(t, 7, options.fetchFor("binance", "swap").Concurrency)
	require.Equal(t, 3, options.fetchFor("okx", "swap").Concurrency)
	require.Equal(t, options.Fetch, options.fetchFor("okx", "spot"))
	group := func(provider, marketType string) TaskGroup {
		return TaskGroup{Provider: provider, MarketType: marketType, Frequency: "1m"}
	}
	require.Equal(t, 30, options.latenessFor(group("binance", "swap"), ingestSCF))
	require.Equal(t, 20, options.latenessFor(group("okx", "swap"), ingestSCF))
	require.Equal(t, 15, options.latenessFor(group("okx", "spot"), ingestSCF))

	// OKX 永续持仓量/多空比：未设置时默认 480 秒，显式低于 270 秒抬升到 270 秒，>=270 秒保留用户值；币安不受此下限影响。
	okxOI := TaskGroup{Provider: "okx", MarketType: "swap", Frequency: "1h", OutputFields: []string{"close", "open_interest"}}
	require.Equal(t, marketfetch.OKXRubikDefaultLatenessSeconds, options.latenessFor(okxOI, marketfetch.PlanExecutorLocal))
	okxOI.AllowedLatenessSeconds = 120
	require.Equal(t, marketfetch.OKXRubikMinLatenessSeconds, options.latenessFor(okxOI, marketfetch.PlanExecutorLocal))
	okxOI.AllowedLatenessSeconds = 600
	require.Equal(t, 600, options.latenessFor(okxOI, marketfetch.PlanExecutorLocal))
	binanceOI := TaskGroup{Provider: "binance", MarketType: "swap", Frequency: "1h", OutputFields: []string{"close", "open_interest"}}
	require.Equal(t, 30, options.latenessFor(binanceOI, marketfetch.PlanExecutorLocal))
}

// writePlanMarketFile 在覆盖目录里写一个市场数据文件（name 形如 stockcn/route.yaml），并让 MOOX_MARKET_CONFIG_DIR 指向这个目录。
func writePlanMarketFile(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	t.Setenv(marketfetch.MarketConfigDirEnv, dir)
}

// 生成采集计划时校验实际生效的 not_before_ms 不小于路由的结算延迟：小了目标那根每期都被丢掉，直接报错。
// 路由文件漏写结算延迟时加载就报错，不会悄悄跳过这项校验。
// 来源不按路由分配的分组（指数、crypto）没有结算延迟，不校验。
func TestBuildDesiredStateRejectsNotBeforeShorterThanSettleDelay(t *testing.T) {
	options := func(notBeforeMS int) PlanOptions {
		return PlanOptions{SpaceID: "stockcn", Markets: map[string][]string{"equity": {"ap-nanjing"}, "index": {"ap-nanjing"}}, DefaultLatenessS: 90,
			Fetch: marketfetch.PlanFetch{Concurrency: 8, NotBeforeMS: notBeforeMS}}
	}
	equity := []TaskGroup{{Provider: "eastmoney", SourceID: "stockcn_http", MarketType: "equity", MarketID: "stockcn", InstrumentType: "equity",
		DatasetID: "ds_cn_5m", Frequency: "5m", Subjects: []string{"600000.XSHG"}}}
	_, err := BuildDesiredState(options(0), equity, nil)
	require.ErrorContains(t, err, "小于路由文件的结算延迟 800 毫秒")
	_, err = BuildDesiredState(options(800), equity, nil)
	require.NoError(t, err)
	_, err = BuildDesiredState(options(5000), equity, nil)
	require.NoError(t, err)

	// 本地执行端与云函数走同一个起跑等待，同样校验；推送不拉取，不校验。
	withIngest := func(ingest string) []TaskGroup {
		group := equity[0]
		group.Ingest = ingest
		return []TaskGroup{group}
	}
	_, err = BuildDesiredState(options(0), withIngest(ingestLocal), nil)
	require.ErrorContains(t, err, "小于路由文件的结算延迟 800 毫秒")
	_, err = BuildDesiredState(options(0), withIngest(ingestStream), nil)
	require.NoError(t, err)

	index := []TaskGroup{{Provider: "eastmoney", SourceID: "index_http", MarketType: "index", MarketID: "stockcn", InstrumentType: "index",
		DatasetID: "ds_cn_index", Frequency: "5m", Subjects: []string{"000300.XSHG"}}}
	_, err = BuildDesiredState(options(0), index, nil)
	require.NoError(t, err)

	// 路由文件把结算延迟调到 5 秒（港股的取值）后，原来的 0.8 秒就不够了。
	writePlanMarketFile(t, t.TempDir(), "stockcn/route.yaml", `market_id: stockcn
instrument_type: equity
settle_delay_ms: 5000
klines:
  - frequency: 5m
    providers:
      - {id: eastmoney, source_id: stockcn_http, weight: 1, role: primary}
`)
	_, err = BuildDesiredState(options(800), equity, nil)
	require.ErrorContains(t, err, "小于路由文件的结算延迟 5000 毫秒")
	_, err = BuildDesiredState(options(5000), equity, nil)
	require.NoError(t, err)

	writePlanMarketFile(t, t.TempDir(), "stockcn/route.yaml", "market_id: stockcn\ninstrument_type: equity\nklines:\n  - frequency: 5m\n    providers:\n      - {id: eastmoney, source_id: stockcn_http, weight: 1, role: primary}\n")
	_, err = BuildDesiredState(options(800), equity, nil)
	require.ErrorContains(t, err, "settle_delay_ms 必填")
}
