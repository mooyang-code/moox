package input

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"

	"github.com/mooyang-code/moox/modules/strategy/internal/period"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
)

func TestResolveExampleStrategy(t *testing.T) {
	client := newFakeClient("spot")
	resolved, program, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, parseStrategy(t, exampleDSL))
	if err != nil {
		t.Fatalf("解析失败：%v", err)
	}
	if resolved.Bar != "1h" || resolved.Calendar != period.DefaultCalendar || resolved.Market != dsl.SingleMarket("spot") || resolved.Primary().SourceDatasetID != "ds_kline" {
		t.Fatalf("解析结果不符：%+v", resolved)
	}
	if resolved.Factors["ma"] != "sha256:ma|fixed" || resolved.Factors["bias"] != "sha256:bias|fixed" || resolved.Factors["qv"] != "sha256:qv|fixed" || len(resolved.Factors) != 3 {
		t.Fatalf("因子指纹不符：%v", resolved.Factors)
	}
	if binding := resolved.Columns["ma_20"]; binding.Source != SourceFactor || binding.FactorID != "ma" || binding.DefinitionHash != "sha256:ma" {
		t.Fatalf("ma_20 的绑定不符：%+v", binding)
	}
	if binding := resolved.Columns["close"]; binding.Source != SourceDataset || binding.FactorID != "" {
		t.Fatalf("close 的绑定不符：%+v", binding)
	}
	if !program.UsesPreviousBar {
		t.Fatal("示例使用了 bars[-1]，应标记 UsesPreviousBar")
	}
	if got := resolved.ColumnsOfFactor("qv"); len(got) != 2 || got[0] != "quote_volume_mean_20" {
		t.Fatalf("因子 qv 的列不符：%v", got)
	}
	raw, err := json.Marshal(resolved)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseResolved(raw)
	if err != nil || parsed.Primary().DatasetID != "dataset_factor_1h" || len(parsed.ViewColumns) != 11 {
		t.Fatalf("resolved_json 往返失败：%+v err=%v", parsed, err)
	}
	if len(parsed.PreviousFactors) != 0 {
		t.Fatalf("经 bars[-1] 读取的因子是派生字段，不应进入快照：%v", parsed.PreviousFactors)
	}
	recompiled, _, err := Compile(parsed, exampleDSL)
	if err != nil {
		t.Fatalf("按固化列重新编译失败：%v", err)
	}
	if len(recompiled.PreviousFactors) != 1 || recompiled.PreviousFactors[0] != "ma" {
		t.Fatalf("重新编译应按程序重算经 bars[-1] 读取的因子：%v", recompiled.PreviousFactors)
	}
	binding := resolved.ReadinessBinding(resolved.Markets()[0])
	if len(binding.PreviousFactors) != 1 || binding.PreviousFactors[0] != "ma" || binding.Factors["ma"] != "sha256:ma|fixed" {
		t.Fatalf("就绪绑定不符：%+v", binding)
	}
}

// 验收项 4：引用不存在的列时返回明确的列名错误并列出可用列。
func TestResolveReportsMissingColumns(t *testing.T) {
	client := newFakeClient("spot")
	strategy := parseStrategy(t, `name: missing
rules:
  - id: r
    type: rank
    score: "rank(momentum_99)"
    select: {top: 1}
    weight: {total: 1}
`)
	_, _, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, strategy)
	if err == nil || !strings.Contains(err.Error(), "momentum_99") || !strings.Contains(err.Error(), "可用列") || !strings.Contains(err.Error(), "ma_20") {
		t.Fatalf("应报告缺失列并列出可用列：%v", err)
	}
}

func TestResolveRejectsBarAssertionMismatch(t *testing.T) {
	client := newFakeClient("spot")
	strategy := parseStrategy(t, strings.Replace(exampleDSL, "bar: 1h", "bar: 4h", 1))
	if _, _, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, strategy); err == nil || !strings.Contains(err.Error(), "bar 断言") {
		t.Fatalf("bar 断言不符应拒绝：%v", err)
	}
}

// S21（启用部分）：现货 View 拒绝 leverage > 1 与做空；合约 View 允许。
func TestResolveSpotRejectsLeverageAndShort(t *testing.T) {
	levered := parseStrategy(t, `name: levered
rules:
  - id: a
    type: rank
    score: "close"
    select: {top: 1}
    weight: {total: 0.6}
  - id: b
    type: rank
    score: "volume"
    select: {top: 1}
    weight: {total: 0.6}
portfolio:
  leverage: 1.2
`)
	if _, _, err := Resolve(context.Background(), newFakeClient("spot"), "space", []string{"ftask_1h"}, levered); err == nil || !strings.Contains(err.Error(), "leverage") {
		t.Fatalf("现货应拒绝杠杆：%v", err)
	}
	if resolved, _, err := Resolve(context.Background(), newFakeClient("swap"), "space", []string{"ftask_1h"}, levered); err != nil || resolved.Market.Select != "swap" {
		t.Fatalf("合约应允许杠杆：%+v err=%v", resolved, err)
	}
	short := parseStrategy(t, `name: short
rules:
  - id: s
    type: rank
    score: "close"
    select: {bottom: 1}
    weight: {total: 0.5}
    side: short
`)
	if _, _, err := Resolve(context.Background(), newFakeClient("spot"), "space", []string{"ftask_1h"}, short); err == nil || !strings.Contains(err.Error(), "做空") {
		t.Fatalf("现货应拒绝做空：%v", err)
	}
	if _, _, err := Resolve(context.Background(), newFakeClient("swap"), "space", []string{"ftask_1h"}, short); err != nil {
		t.Fatalf("合约应允许做空：%v", err)
	}
}

func TestResolveRejectsMinAgeBeyondRetentionAndMissingHash(t *testing.T) {
	client := newFakeClient("spot")
	tooOld := parseStrategy(t, strings.Replace(exampleDSL, "universe:\n", "universe:\n  min_age_bars: 800\n", 1))
	if _, _, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, tooOld); err == nil || !strings.Contains(err.Error(), "保留根数") {
		t.Fatalf("min_age_bars 超过保留根数应拒绝：%v", err)
	}
	client.factors["ma"] = upstream.FactorInfo{FactorID: "ma"}
	if _, _, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, parseStrategy(t, exampleDSL)); err == nil || !strings.Contains(err.Error(), "definition_hash") {
		t.Fatalf("缺少指纹应拒绝：%v", err)
	}
	client = newFakeClient("spot")
	view := client.views["dataset_factor_1h"]
	view.Status = "building"
	client.views["dataset_factor_1h"] = view
	if _, _, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, parseStrategy(t, exampleDSL)); err == nil || !strings.Contains(err.Error(), "active") {
		t.Fatalf("非 active 的 View 应拒绝：%v", err)
	}
}

// 市场类型：数据集属性优先，否则由源数据集标签判定；标签不一致或未知时拒绝。
func TestResolveMarketTypeFromAttributesOrTags(t *testing.T) {
	client := newFakeClient("swap")
	resolved, _, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, parseStrategy(t, exampleDSL))
	if err != nil || resolved.Market.Select != "swap" {
		t.Fatalf("binance_swap 标签应判定为合约：%+v err=%v", resolved, err)
	}
	source := client.datasets["ds_kline"]
	source.Attributes = map[string]string{"market_type": "spot"}
	client.datasets["ds_kline"] = source
	if resolved, _, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, parseStrategy(t, exampleDSL)); err != nil || resolved.Market != dsl.SingleMarket("spot") {
		t.Fatalf("数据集属性应优先：%+v err=%v", resolved, err)
	}
	source.Attributes = map[string]string{}
	source.SubjectTags = []string{"binance_spot", "binance_swap"}
	client.datasets["ds_kline"] = source
	if _, _, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, parseStrategy(t, exampleDSL)); err == nil || !strings.Contains(err.Error(), "无法确定市场类型") {
		t.Fatalf("标签不一致应拒绝：%v", err)
	}
	source.SubjectTags = nil
	client.datasets["ds_kline"] = source
	if _, _, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, parseStrategy(t, exampleDSL)); err == nil || !strings.Contains(err.Error(), "无法确定市场类型") {
		t.Fatalf("没有标签与属性应拒绝：%v", err)
	}
	source.SubjectTags = []string{"mixed_bad"}
	client.datasets["ds_kline"] = source
	if _, _, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, parseStrategy(t, exampleDSL)); err == nil || !strings.Contains(err.Error(), "不受支持") {
		t.Fatalf("未知市场类型应拒绝：%v", err)
	}
}

func TestRetentionBars(t *testing.T) {
	for _, tc := range []struct {
		retention, bar string
		bars           int
		ok             bool
	}{
		{"720h", "1h", 720, true}, {"720h", "4h", 180, true}, {"48h", "1d", 2, true}, {"forever", "1h", 0, false}, {"", "1h", 0, false}, {"abc", "1h", 0, false},
	} {
		bars, ok := period.RetentionBars(tc.retention, period.DefaultCalendar, tc.bar)
		if bars != tc.bars || ok != tc.ok {
			t.Fatalf("RetentionBars(%s, %s) = %d、%v，不符", tc.retention, tc.bar, bars, ok)
		}
	}
	// A 股日线按交易日折算：30 个自然日约 20 个交易日。
	if bars, ok := period.RetentionBars("720h", "cn_stock", "1d"); !ok || bars != 20 {
		t.Fatalf("A 股日线应按交易日折算：%d、%v", bars, ok)
	}
}

// min_age_bars 需要 View 提供 close 列，且 View 当前覆盖的历史要足够长；只按数据集保留期校验不够。
// Resolve 只做静态解析（回放与校验也用它，不读取覆盖统计）；启用时由 CheckCoverage 精确读取覆盖统计，
// 覆盖不足、统计未知、N 超过每个序列保留的根数都拒绝启用。
func TestResolveChecksAgeProbeColumnAndCoverage(t *testing.T) {
	strategy := parseStrategy(t, strings.Replace(exampleDSL, "universe:\n", "universe:\n  min_age_bars: 240\n", 1))
	client := newFakeClient("spot")
	view := client.views["dataset_factor_1h"]
	view.IndexedTo = barStart
	view.IndexedFrom = barStart.Add(-100 * time.Hour)
	client.views["dataset_factor_1h"] = view
	resolved, _, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, strategy)
	if err != nil {
		t.Fatalf("Resolve 不应读取覆盖统计：%v", err)
	}
	if err := CheckCoverage(context.Background(), client, "space", resolved, testNow); err == nil || !strings.Contains(err.Error(), "当前只覆盖") {
		t.Fatalf("View 覆盖不足时应拒绝启用：%v", err)
	}
	view.IndexedFrom = barStart.Add(-300 * time.Hour)
	client.views["dataset_factor_1h"] = view
	if err := CheckCoverage(context.Background(), client, "space", resolved, testNow); err != nil {
		t.Fatalf("覆盖足够时应允许启用：%v", err)
	}
	view.SeriesBars = 200
	client.views["dataset_factor_1h"] = view
	if err := CheckCoverage(context.Background(), client, "space", resolved, testNow); err == nil || !strings.Contains(err.Error(), "永远无法满足") {
		t.Fatalf("N 超过每个序列保留的根数应拒绝启用：%v", err)
	}
	view.SeriesBars, view.IndexedFrom, view.IndexedTo = 0, time.Time{}, time.Time{}
	client.views["dataset_factor_1h"] = view
	if err := CheckCoverage(context.Background(), client, "space", resolved, testNow); err == nil || !strings.Contains(err.Error(), "覆盖范围未知") {
		t.Fatalf("覆盖统计未知时应拒绝启用：%v", err)
	}
	client.errors["coverage"] = errors.New("覆盖统计读取失败")
	if err := CheckCoverage(context.Background(), client, "space", resolved, testNow); err == nil || !strings.Contains(err.Error(), "覆盖统计读取失败") {
		t.Fatalf("覆盖统计读取失败应返回错误：%v", err)
	}
	delete(client.errors, "coverage")
	noClose := newFakeClient("spot")
	view = noClose.views["dataset_factor_1h"]
	view.Columns = append([]upstream.ViewColumn{}, view.Columns[4:]...)
	noClose.views["dataset_factor_1h"] = view
	plain := parseStrategy(t, `name: no_close
universe:
  min_age_bars: 2
rules:
  - id: r
    type: rank
    score: "bias_q_20"
    select: {top: 1}
    weight: {total: 1}
`)
	if _, _, err := Resolve(context.Background(), noClose, "space", []string{"ftask_1h"}, plain); err == nil || !strings.Contains(err.Error(), "close") {
		t.Fatalf("没有 close 列时不能使用 min_age_bars：%v", err)
	}
}

// 启用时校验 DSL 引用的标签存在、固定写出的标的在数据集中（区分大小写），避免池悄悄变空或排除失效。
func TestResolveChecksTagsAndInstruments(t *testing.T) {
	client := newFakeClient("spot")
	typoTag := parseStrategy(t, strings.Replace(exampleDSL, "exclude_tags: [stablecoins]", "exclude_tags: [stablecoin]", 1))
	if _, _, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, typoTag); err == nil || !strings.Contains(err.Error(), "stablecoin") {
		t.Fatalf("不存在的标签应拒绝：%v", err)
	}
	lowercase := parseStrategy(t, strings.Replace(exampleDSL, "pool: [BTC-USDT]", "pool: [btc-usdt]", 1))
	if _, _, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, lowercase); err == nil || !strings.Contains(err.Error(), "btc-usdt") {
		t.Fatalf("大小写不符的标的应拒绝：%v", err)
	}
	if _, _, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, parseStrategy(t, exampleDSL)); err != nil {
		t.Fatalf("正确的引用应通过：%v", err)
	}
}

// min_age_bars 的覆盖检查按关联任务的结果 View 判断：历史要先由因子计算或补算写进结果数据集，
// 刚建立的结果 View 没有任何行时覆盖范围未知，拒绝启用；补算出足够的历史后才允许。
func TestCheckCoverageUsesTheTaskResultView(t *testing.T) {
	strategy := parseStrategy(t, strings.Replace(exampleDSL, "universe:\n", "universe:\n  min_age_bars: 240\n", 1))
	client := newFakeClient("spot")
	// 结果 View 刚建立，还没有任何行。
	empty := client.views["dataset_factor_1h"]
	empty.IndexedFrom, empty.IndexedTo = time.Time{}, time.Time{}
	client.views["dataset_factor_1h"] = empty
	resolved, _, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, strategy)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckCoverage(context.Background(), client, "space", resolved, testNow); err == nil || !strings.Contains(err.Error(), "覆盖范围未知") {
		t.Fatalf("空的结果 View 应拒绝：%v", err)
	}
	covered := client.views["dataset_factor_1h"]
	covered.IndexedFrom, covered.IndexedTo = barStart.Add(-300*time.Hour), barStart
	client.views["dataset_factor_1h"] = covered
	if err := CheckCoverage(context.Background(), client, "space", resolved, testNow); err != nil {
		t.Fatalf("结果 View 覆盖足够时应允许启用：%v", err)
	}
	covered.IndexedFrom = barStart.Add(-100 * time.Hour)
	client.views["dataset_factor_1h"] = covered
	if err := CheckCoverage(context.Background(), client, "space", resolved, testNow); err == nil || !strings.Contains(err.Error(), "当前只覆盖") || !strings.Contains(err.Error(), "dataset_factor_1h") {
		t.Fatalf("结果 View 覆盖不足时应拒绝，并指明 View：%v", err)
	}
}

// 列名写错时，报错给出最接近的列名和这个任务的全部列名，不能只说“列不存在”。
func TestResolveMissingColumnSuggestsTheClosestNames(t *testing.T) {
	client := newFakeClient("spot")
	strategy := parseStrategy(t, strings.Replace(exampleDSL, "bias_q_20", "bias_q_2o", 1))
	_, _, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, strategy)
	if err == nil {
		t.Fatal("引用不存在的列应拒绝")
	}
	for _, want := range []string{"bias_q_2o", "最接近的列名", "bias_q_20", "可用列（该任务的全部列）", "quote_volume_mean_20"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("报错应包含 %q：%v", want, err)
		}
	}
	if got := nearestNames("zzzz", []string{"close", "volume"}, 3); got != nil {
		t.Fatalf("没有接近的列名时不给提示：%v", got)
	}
	if got := nearestNames("clos", []string{"close", "closing_price", "volume", "close2"}, 2); len(got) != 2 || got[0] != "close" {
		t.Fatalf("应按距离给出最接近的列名：%v", got)
	}
}
