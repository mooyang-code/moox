package replay

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	factorpb "github.com/mooyang-code/moox/modules/factor/proto/factorgen"
	"github.com/mooyang-code/moox/modules/strategy/internal/dsl"
	"github.com/mooyang-code/moox/modules/strategy/internal/engine"
	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/modules/strategy/internal/period"
	"github.com/mooyang-code/moox/modules/strategy/internal/pool"
	"github.com/mooyang-code/moox/modules/strategy/internal/quant"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
	"github.com/mooyang-code/moox/packages/commonpb"
	"trpc.group/trpc-go/trpc-go/client"
)

// ashareBarRow 描述 A 股日线单标的的一行数据。
type ashareBarRow struct {
	open      float64
	close     float64
	adjFactor float64
	limitPct  float64
	score     float64
}

// ashareClient 实现 upstream.Client，构造可精确控制每根 open/close/adj_factor/limit_pct/m 的 A 股日线 View。
type ashareClient struct {
	subjects       []string
	hasOpen        bool
	hasAdjFactor   bool
	hasLimitPct    bool
	days           []time.Time                       // 按升序排列的交易日 UTC 零点（storage_start）
	rows           map[int64]map[string]ashareBarRow // storage_start unix -> subject -> row
	activeIndex    string
	switchOnFirstQ bool
	queryCount     int
}

func (c *ashareClient) currentIdx() string {
	if c.activeIndex == "" {
		return "idx_cn"
	}
	return c.activeIndex
}

func (c *ashareClient) GetView(context.Context, string, string) (upstream.ViewInfo, error) {
	cols := []upstream.ViewColumn{
		{Name: "close", Attributes: map[string]string{}},
		{Name: "m", Attributes: map[string]string{"column_kind": "output", "member_key": "m", "factor_id": "m", "member_kind": "fixed", "output_name": "m"}},
	}
	if c.hasOpen {
		cols = append(cols, upstream.ViewColumn{Name: "open", Attributes: map[string]string{}})
	}
	if c.hasAdjFactor {
		cols = append(cols, upstream.ViewColumn{Name: "adj_factor", Attributes: map[string]string{}})
	}
	if c.hasLimitPct {
		cols = append(cols, upstream.ViewColumn{Name: "limit_pct", Attributes: map[string]string{}})
	}
	idx := c.currentIdx()
	return upstream.ViewInfo{
		DatasetID:     "dataset_factor_cn",
		Frequency:     "1d",
		Status:        "active",
		ActiveIndexID: idx,
		Generation:    idx,
		Columns:       cols,
	}, nil
}

func (c *ashareClient) ViewGeneration(ctx context.Context, spaceID, datasetID string) (string, error) {
	view, err := c.GetView(ctx, spaceID, datasetID)
	return view.Generation, err
}

func (c *ashareClient) ViewCoverage(context.Context, string, upstream.ViewInfo, bool) (upstream.Coverage, error) {
	return upstream.Coverage{IndexedFrom: c.days[0], IndexedTo: c.days[len(c.days)-1]}, nil
}

func (c *ashareClient) GetDataset(_ context.Context, _, datasetID string) (upstream.DatasetInfo, error) {
	return upstream.DatasetInfo{
		DatasetID:   datasetID,
		Status:      "active",
		Frequency:   "1d",
		Retention:   "forever",
		Alignment:   "session",
		Attributes:  map[string]string{"calendar": "cn_stock"},
		SubjectTags: []string{"cn_equity"},
	}, nil
}

func (c *ashareClient) GetTag(context.Context, string, string) (upstream.TagInfo, error) {
	return upstream.TagInfo{MarketType: "equity"}, nil
}

func (c *ashareClient) ListDatasetSubjects(context.Context, string, string) ([]upstream.Subject, error) {
	out := make([]upstream.Subject, 0, len(c.subjects))
	for _, id := range c.subjects {
		out = append(out, upstream.Subject{SubjectID: id, Active: true})
	}
	return out, nil
}

func (c *ashareClient) ListTagMembers(context.Context, string, string) ([]upstream.TagMember, error) {
	return nil, nil
}

func (c *ashareClient) GetFactor(context.Context, string) (upstream.FactorInfo, error) {
	return upstream.FactorInfo{FactorID: "m", DefinitionHash: "sha256:m"}, nil
}

func (c *ashareClient) QueryRows(_ context.Context, _ string, query upstream.Query) ([]upstream.Row, uint64, error) {
	c.queryCount++
	if c.switchOnFirstQ && c.queryCount == 1 {
		c.activeIndex = "idx_cn_v2"
		return nil, 0, upstream.ErrStale
	}
	if query.ExpectedIndexID != "" && query.ExpectedIndexID != c.currentIdx() {
		return nil, 0, upstream.ErrStale
	}
	want := make(map[string]bool, len(query.Columns))
	for _, col := range query.Columns {
		want[col] = true
	}
	var out []upstream.Row
	for _, day := range c.days {
		if day.Before(query.Start) || !day.Before(query.End) {
			continue
		}
		dayRows := c.rows[day.Unix()]
		for _, sub := range query.Subjects {
			r, ok := dayRows[sub.SubjectID]
			if !ok {
				continue
			}
			vals := map[string]float64{}
			if want["close"] && r.close > 0 {
				vals["close"] = r.close
			}
			if want["open"] && r.open > 0 {
				vals["open"] = r.open
			}
			if want["adj_factor"] && r.adjFactor > 0 {
				vals["adj_factor"] = r.adjFactor
			}
			if want["limit_pct"] && r.limitPct > 0 {
				vals["limit_pct"] = r.limitPct
			}
			if want["m"] {
				vals["m"] = r.score
			}
			out = append(out, upstream.Row{SubjectID: sub.SubjectID, DataTime: day, Values: vals})
		}
	}
	return out, 1, nil
}

func cnDay(year int, month time.Month, day int) time.Time {
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

// TestReplayAShareSplitDividendAndLimitsEndToEnd 端到端验证 A 股日线 10 送 10、现金分红、首根预热涨停禁买、除权日涨停、跨多日停牌复牌涨停与跌停禁卖。
func TestReplayAShareSplitDividendAndLimitsEndToEnd(t *testing.T) {
	// 2026-03-02..03-12 共 9 个交易日（03-02 预热，03-03..03-11 共 7 根回放，03-12 留在区间外）
	days := []time.Time{
		cnDay(2026, 3, 2),  // prev day (seed for Bar 0)
		cnDay(2026, 3, 3),  // Bar 0: 600001 涨停(11.00)不可买；策略选 600001(score=100)
		cnDay(2026, 3, 4),  // Bar 1: 600001 正常价(11.50)买入 100%，600002 收 10.00
		cnDay(2026, 3, 5),  // Bar 2: 600001 10 送 10 除权(close=5.75, adj=2.0) → 权益连续不变；600002 停牌
		cnDay(2026, 3, 6),  // Bar 3: 600001 现金分红(close=5.00, adj=divAdj) → 权益连续不变；600002 仍停牌
		cnDay(2026, 3, 9),  // Bar 4: 600001 跌停(4.50)不可卖，策略想换 600003(score=200) → 600001 持仓保留且报 limit_down
		cnDay(2026, 3, 10), // Bar 5: 600001 打开跌停卖出；600002 停牌 3 日后复牌涨停 11.00（较 03-04 前收 10.00），策略选 600002 → 被 limit_up 拦截！
		cnDay(2026, 3, 11), // Bar 6: 600002 正常价 11.20（未涨停），买入满仓
		cnDay(2026, 3, 12), // latest bar outside replay window
	}
	divAdj := 2.0 * 5.75 / 5.00
	client := &ashareClient{
		subjects:     []string{"600001.SH", "600002.SH", "600003.SH"},
		hasOpen:      true,
		hasAdjFactor: true,
		hasLimitPct:  true,
		days:         days,
		rows: map[int64]map[string]ashareBarRow{
			days[0].Unix(): {
				"600001.SH": {open: 10, close: 10, adjFactor: 1.0, limitPct: 0.10, score: 1},
				"600002.SH": {open: 10, close: 10, adjFactor: 1.0, limitPct: 0.10, score: 1},
				"600003.SH": {open: 10, close: 10, adjFactor: 1.0, limitPct: 0.10, score: 1},
			},
			days[1].Unix(): { // Bar 0: 600001 涨停 11.00（较 03-02 前收 10.00 涨 10%），无法买入
				"600001.SH": {open: 11, close: 11, adjFactor: 1.0, limitPct: 0.10, score: 100},
				"600002.SH": {open: 10, close: 10, adjFactor: 1.0, limitPct: 0.10, score: 1},
				"600003.SH": {open: 10, close: 10, adjFactor: 1.0, limitPct: 0.10, score: 1},
			},
			days[2].Unix(): { // Bar 1: 600001 正常价 11.50（未涨停，涨停价 12.10），买入满仓；600002 停牌前最后一收 10.00
				"600001.SH": {open: 11.5, close: 11.5, adjFactor: 1.0, limitPct: 0.10, score: 100},
				"600002.SH": {open: 10, close: 10, adjFactor: 1.0, limitPct: 0.10, score: 1},
				"600003.SH": {open: 10, close: 10, adjFactor: 1.0, limitPct: 0.10, score: 1},
			},
			days[3].Unix(): { // Bar 2: 600001 10 送 10 除权（close=5.75, adj=2.0），权益严格连续；600002 停牌（无行）
				"600001.SH": {open: 5.75, close: 5.75, adjFactor: 2.0, limitPct: 0.10, score: 100},
				"600003.SH": {open: 10, close: 10, adjFactor: 1.0, limitPct: 0.10, score: 1},
			},
			days[4].Unix(): { // Bar 3: 600001 派息除息（close=5.00, adj=divAdj），权益严格连续；600002 仍停牌
				"600001.SH": {open: 5.00, close: 5.00, adjFactor: divAdj, limitPct: 0.10, score: 100},
				"600003.SH": {open: 10, close: 10, adjFactor: 1.0, limitPct: 0.10, score: 1},
			},
			days[5].Unix(): { // Bar 4: 600001 跌停 4.50（前收 5.00 × 0.90 = 4.50），策略切到 600003 但 600001 卖不出；600002 仍停牌
				"600001.SH": {open: 4.50, close: 4.50, adjFactor: divAdj, limitPct: 0.10, score: 1},
				"600003.SH": {open: 10.5, close: 10.5, adjFactor: 1.0, limitPct: 0.10, score: 200},
			},
			days[6].Unix(): { // Bar 5: 600001 打开跌停（4.50）卖出；600002 跨 3 日停牌复牌涨停 11.00（较 03-04 前收 10.00）被策略选中且被 limit_up 拦截！
				"600001.SH": {open: 4.50, close: 4.50, adjFactor: divAdj, limitPct: 0.10, score: 1},
				"600002.SH": {open: 11.0, close: 11.0, adjFactor: 1.0, limitPct: 0.10, score: 300},
				"600003.SH": {open: 10.5, close: 10.5, adjFactor: 1.0, limitPct: 0.10, score: 1},
			},
			days[7].Unix(): { // Bar 6: 600002 正常价 11.20（前收 11.00，涨停价 12.10），成功买入
				"600001.SH": {open: 4.50, close: 4.50, adjFactor: divAdj, limitPct: 0.10, score: 1},
				"600002.SH": {open: 11.2, close: 11.2, adjFactor: 1.0, limitPct: 0.10, score: 300},
				"600003.SH": {open: 10.5, close: 10.5, adjFactor: 1.0, limitPct: 0.10, score: 1},
			},
			days[8].Unix(): {
				"600001.SH": {open: 4.50, close: 4.50, adjFactor: divAdj, limitPct: 0.10, score: 1},
				"600002.SH": {open: 11.2, close: 11.2, adjFactor: 1.0, limitPct: 0.10, score: 300},
				"600003.SH": {open: 10.5, close: 10.5, adjFactor: 1.0, limitPct: 0.10, score: 1},
			},
		},
	}

	repo := openStore(t)
	dslYAML := `name: cn_top1
rules:
  - id: r
    type: rank
    score: "m"
    select: {top: 1}
    weight: {total: 1}
`
	ctx := context.Background()
	now := time.Date(2026, 3, 13, 0, 0, 0, 0, time.UTC)
	job := store.Replay{
		ReplayID:  "cn_split_limit",
		DSLYaml:   dslYAML,
		DSLHash:   "h",
		Calendar:  "cn_stock",
		Bar:       "1d",
		SpaceID:   "space",
		Tasks:     map[string]store.ReplayTask{"equity": {FactorTaskID: "ftask_cn", DatasetID: "dataset_factor_cn", ViewGeneration: "idx_cn"}},
		StartTime: days[1],
		EndTime:   days[8],
		Factors:   map[string]string{"m": "sha256:m|fixed"},
		CreatedAt: now,
	}
	if err := repo.CreateReplay(ctx, job); err != nil {
		t.Fatal(err)
	}
	claimed, _, err := repo.ClaimNextReplay(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	(&Runner{Store: repo, Client: client, Now: func() time.Time { return now }}).Execute(ctx, claimed)

	got, err := repo.GetReplay(ctx, "cn_split_limit")
	if err != nil || got.Status != store.ReplaySucceeded {
		t.Fatalf("回放失败：status=%s err=%q getErr=%v", got.Status, got.Error, err)
	}
	var m Metrics
	if err := json.Unmarshal(got.MetricsJSON, &m); err != nil {
		t.Fatal(err)
	}
	if m.Bars != 7 || m.UnfilledBars != 3 {
		t.Fatalf("应有 7 根、3 根未达成（首根涨停 + Bar4 跌停 + Bar5 停牌复牌涨停）：%+v", m)
	}
	bars, _, err := repo.ListReplayBars(ctx, "cn_split_limit", 0, 10, false)
	if err != nil || len(bars) != 7 {
		t.Fatalf("bars=%d err=%v", len(bars), err)
	}
	// Bar 0：首根涨停不可买，空仓、权益 1.0，记录 limit_up
	if bars[0].Equity != 1 || bars[0].Holdings != 0 || !strings.Contains(string(bars[0].SummaryJSON), `"limit_up"`) {
		t.Fatalf("Bar 0 涨停未拦截：eq=%v holdings=%d summary=%s", bars[0].Equity, bars[0].Holdings, bars[0].SummaryJSON)
	}
	// Bar 1：买入 600001，权益 1.0
	if bars[1].Equity != 1 || bars[1].Holdings != 1 {
		t.Fatalf("Bar 1 应满仓 600001：%+v", bars[1])
	}
	// Bar 2（10 送 10 除权）与 Bar 3（现金分红）：权益必须连续为 1.0，零假亏损
	if bars[2].Equity != 1 || bars[2].Return != 0 {
		t.Fatalf("Bar 2 除权日出现假盈亏：eq=%v ret=%v", bars[2].Equity, bars[2].Return)
	}
	if bars[3].Equity != 1 || bars[3].Return != 0 {
		t.Fatalf("Bar 3 除息日出现假盈亏：eq=%v ret=%v", bars[3].Equity, bars[3].Return)
	}
	// Bar 4（跌停 4.50 → -10%）：权益 0.90，仍持有 600001（未换成 600003），记录 limit_down
	if math.Abs(bars[4].Equity-0.9) > 1e-8 || !strings.Contains(string(bars[4].SummaryJSON), `"limit_down"`) || !strings.Contains(string(bars[4].PositionsJSON), `"600001.SH|equity"`) {
		t.Fatalf("Bar 4 跌停未拦住卖出：eq=%v pos=%s summary=%s", bars[4].Equity, bars[4].PositionsJSON, bars[4].SummaryJSON)
	}
	// Bar 5：600001 打开跌停卖出，但跨停牌复牌涨停的 600002 被 limit_up 拦截（空仓、权益 0.90）
	if math.Abs(bars[5].Equity-0.9) > 1e-8 || bars[5].Holdings != 0 || !strings.Contains(string(bars[5].SummaryJSON), `"600002.SH|equity":"limit_up"`) {
		t.Fatalf("Bar 5 停牌复牌涨停的 600002 未被拦截：eq=%v holdings=%d summary=%s", bars[5].Equity, bars[5].Holdings, bars[5].SummaryJSON)
	}
	// Bar 6：600002 打开涨停后正常买入
	if math.Abs(bars[6].Equity-0.9) > 1e-8 || bars[6].Holdings != 1 || !strings.Contains(string(bars[6].PositionsJSON), `"600002.SH|equity"`) {
		t.Fatalf("Bar 6 应正常买入 600002：eq=%v pos=%s", bars[6].Equity, bars[6].PositionsJSON)
	}
	// 局限说明应声明已按 adj_factor 与 limit_pct 校验
	if !slices.ContainsFunc(m.Limitations, func(s string) bool { return strings.Contains(s, "adj_factor") }) ||
		!slices.ContainsFunc(m.Limitations, func(s string) bool { return strings.Contains(s, "limit_pct") }) {
		t.Fatalf("局限说明缺少复权或涨跌停说明：%v", m.Limitations)
	}
}

// TestReplayStockWithoutAdjFactorOrLimitPctWritesLimitations 验证无 adj_factor 与 limit_pct 列的股票数据集不报错，并在局限说明中明确写出局限。
func TestReplayStockWithoutAdjFactorOrLimitPctWritesLimitations(t *testing.T) {
	days := []time.Time{cnDay(2026, 3, 2), cnDay(2026, 3, 3), cnDay(2026, 3, 4)}
	client := &ashareClient{
		subjects:     []string{"600001.SH"},
		hasOpen:      false,
		hasAdjFactor: false,
		hasLimitPct:  false,
		days:         days,
		rows: map[int64]map[string]ashareBarRow{
			days[0].Unix(): {"600001.SH": {close: 10, score: 1}},
			days[1].Unix(): {"600001.SH": {close: 11, score: 1}},
			days[2].Unix(): {"600001.SH": {close: 12, score: 1}},
		},
	}
	repo := openStore(t)
	now := time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC)
	job := store.Replay{
		ReplayID:  "cn_no_adj",
		DSLYaml:   "name: cn_plain\nrules:\n  - id: r\n    type: rank\n    score: \"m\"\n    select: {top: 1}\n    weight: {total: 1}\n",
		DSLHash:   "h",
		Calendar:  "cn_stock",
		Bar:       "1d",
		SpaceID:   "space",
		Tasks:     map[string]store.ReplayTask{"equity": {FactorTaskID: "ftask_cn", DatasetID: "dataset_factor_cn", ViewGeneration: "idx_cn"}},
		StartTime: days[0],
		EndTime:   days[2],
		Factors:   map[string]string{"m": "sha256:m|fixed"},
		CreatedAt: now,
	}
	ctx := context.Background()
	if err := repo.CreateReplay(ctx, job); err != nil {
		t.Fatal(err)
	}
	claimed, _, _ := repo.ClaimNextReplay(ctx, now)
	(&Runner{Store: repo, Client: client, Now: func() time.Time { return now }}).Execute(ctx, claimed)

	got, err := repo.GetReplay(ctx, "cn_no_adj")
	if err != nil || got.Status != store.ReplaySucceeded {
		t.Fatalf("无 adj_factor 的股票数据集不应失败：status=%s err=%q", got.Status, got.Error)
	}
	var m Metrics
	if err := json.Unmarshal(got.MetricsJSON, &m); err != nil {
		t.Fatal(err)
	}
	hasMissingAdj := slices.ContainsFunc(m.Limitations, func(s string) bool { return strings.Contains(s, "不含复权因子列（adj_factor）") })
	hasMissingLim := slices.ContainsFunc(m.Limitations, func(s string) bool { return strings.Contains(s, "不含涨跌幅限制列（limit_pct）") })
	if !hasMissingAdj || !hasMissingLim {
		t.Fatalf("缺少缺失列局限提示：%v", m.Limitations)
	}
}

// TestReplayNextOpenDelay1EndToEnd 端到端验证 next_open Delay 1 成交时机、事件成交价、末根提示、跨期 skipped 换手归属与缺 open 列报错。
func TestReplayNextOpenDelay1EndToEnd(t *testing.T) {
	days := []time.Time{
		cnDay(2026, 3, 2), // Bar 0: 信号买 A（open=10, close=12），首根不成交
		cnDay(2026, 3, 3), // Bar 1: 开盘买 A（open=15, close=18，日内 +20%），本根信号切 B
		cnDay(2026, 3, 4), // Bar 2: 开盘卖 A(open=17 != close=19) 买 B(open=20)，收盘 B=22（+10%）；本根为末根，信号不执行
		cnDay(2026, 3, 5), // latest bar outside window
	}
	client := &ashareClient{
		subjects:     []string{"A", "B"},
		hasOpen:      true,
		hasAdjFactor: true,
		days:         days,
		rows: map[int64]map[string]ashareBarRow{
			days[0].Unix(): {
				"A": {open: 10, close: 12, adjFactor: 1, score: 100},
				"B": {open: 20, close: 20, adjFactor: 1, score: 1},
			},
			days[1].Unix(): {
				"A": {open: 15, close: 18, adjFactor: 1, score: 1},
				"B": {open: 20, close: 20, adjFactor: 1, score: 100},
			},
			days[2].Unix(): {
				"A": {open: 17, close: 19, adjFactor: 1, score: 100},
				"B": {open: 20, close: 22, adjFactor: 1, score: 1},
			},
			days[3].Unix(): {
				"A": {open: 18, close: 18, adjFactor: 1, score: 100},
				"B": {open: 20, close: 22, adjFactor: 1, score: 1},
			},
		},
	}
	repo := openStore(t)
	now := time.Date(2026, 3, 6, 0, 0, 0, 0, time.UTC)
	dslYAML := "name: next_open_demo\nrules:\n  - id: r\n    type: rank\n    score: \"m\"\n    select: {top: 1}\n    weight: {total: 1}\n"
	job := store.Replay{
		ReplayID:  "cn_next_open",
		DSLYaml:   dslYAML,
		DSLHash:   "h",
		Calendar:  "cn_stock",
		Bar:       "1d",
		SpaceID:   "space",
		Tasks:     map[string]store.ReplayTask{"equity": {FactorTaskID: "ftask_cn", DatasetID: "dataset_factor_cn", ViewGeneration: "idx_cn"}},
		FillMode:  store.ReplayFillNextOpen,
		StartTime: days[0],
		EndTime:   days[3],
		Factors:   map[string]string{"m": "sha256:m|fixed"},
		CreatedAt: now,
	}
	ctx := context.Background()
	if err := repo.CreateReplay(ctx, job); err != nil {
		t.Fatal(err)
	}
	claimed, _, _ := repo.ClaimNextReplay(ctx, now)
	(&Runner{Store: repo, Client: client, Now: func() time.Time { return now }}).Execute(ctx, claimed)

	got, err := repo.GetReplay(ctx, "cn_next_open")
	if err != nil || got.Status != store.ReplaySucceeded {
		t.Fatalf("next_open 回放失败：status=%s err=%q", got.Status, got.Error)
	}
	var m Metrics
	if err := json.Unmarshal(got.MetricsJSON, &m); err != nil {
		t.Fatal(err)
	}
	// Bar 0 不成交 → 权益 1.0；Bar 1 开盘 15 买 A、收盘 18 → 权益 1.20；Bar 2 开盘 17 卖 A（17/15）、20 买 B、收盘 22（+10%）→ 17/15 × 1.10
	wantFinal := (17.0 / 15.0) * 1.10
	if math.Abs(m.FinalEquity-wantFinal) > 1e-8 {
		t.Fatalf("next_open 期末权益不符：got=%v want=%v", m.FinalEquity, wantFinal)
	}
	// 平均单边换手按实际执行的 2 根算：(0.5 + 1.0) / 2 = 0.75（不含首根未调仓的 0）
	if math.Abs(m.AverageTurnover-0.75) > 1e-8 {
		t.Fatalf("next_open 平均单边换手不符：got=%v want=0.75", m.AverageTurnover)
	}
	bars, _, _ := repo.ListReplayBars(ctx, "cn_next_open", 0, 10, false)
	if bars[0].Turnover != 0 || bars[0].Equity != 1 || math.Abs(bars[1].Equity-1.2) > 1e-8 || math.Abs(bars[2].Equity-wantFinal) > 1e-8 {
		t.Fatalf("逐期曲线不符：b0=%+v b1=%+v b2=%+v", bars[0], bars[1], bars[2])
	}
	if !strings.Contains(string(bars[2].SummaryJSON), "目标权重因无次根开盘价未执行") {
		t.Fatalf("末根缺少未执行说明：%s", bars[2].SummaryJSON)
	}
	// 开平仓事件必须记录实际开盘成交价（A 开仓 15 而非收盘 18、A 平仓 17 而非收盘 19；B 开仓 20 而非收盘 22）
	aEvents, err := repo.ListReplayInstrumentEvents(ctx, "cn_next_open", "A", "equity")
	if err != nil || len(aEvents) != 2 || aEvents[0].Price != 15 || aEvents[1].Price != 17 {
		t.Fatalf("A 事件成交价应为开盘价 15/17（不能误用收盘价 18/19）：%+v err=%v", aEvents, err)
	}
	bEvents, err := repo.ListReplayInstrumentEvents(ctx, "cn_next_open", "B", "equity")
	if err != nil || len(bEvents) != 1 || bEvents[0].Price != 20 || math.Abs(bEvents[0].Value-17.0/15.0) > 1e-8 {
		t.Fatalf("B 事件成交价与市值应为开盘价 20 与 17/15：%+v err=%v", bEvents, err)
	}

	// View 缺少 open 列时 next_open 必须明确报错
	client.hasOpen = false
	jobNoOpen := job
	jobNoOpen.ReplayID = "cn_next_open_missing"
	if err := repo.CreateReplay(ctx, jobNoOpen); err != nil {
		t.Fatal(err)
	}
	claimed2, _, _ := repo.ClaimNextReplay(ctx, now)
	(&Runner{Store: repo, Client: client, Now: func() time.Time { return now }}).Execute(ctx, claimed2)
	got2, _ := repo.GetReplay(ctx, "cn_next_open_missing")
	if got2.Status != store.ReplayFailed || !strings.Contains(got2.Error, "open") {
		t.Fatalf("缺少 open 列时 next_open 应失败并提示 open：status=%s err=%q", got2.Status, got2.Error)
	}
}

// TestReplayNextOpenSkippedBarTurnoverAndExRightsLimitUp 验证：
// 1) next_open 下当期信号 skipped（无数据）但上一期信号 ok，次根开盘正常执行并计入平均换手；
// 2) 10 送 10 除权日按复权前参考价 prevRef = prevClose * (prevAdj / currAdj) 准确识别涨停不可买（防止用未折算前收漏判）。
func TestReplayNextOpenSkippedBarTurnoverAndExRightsLimitUp(t *testing.T) {
	days := []time.Time{
		cnDay(2026, 3, 2), // Bar 0: 信号买 A（close=20, adj=1.0），首根不成交
		cnDay(2026, 3, 3), // Bar 1: A 10 送 10 除权（prevRef=10.00, 涨停价 11.00），开盘即一字涨停 11.00 → 禁止买入！本根信号切 B
		cnDay(2026, 3, 4), // Bar 2: 开盘买入 B（open=10, close=12）；本根故意让 m 缺失导致当期信号 skipped，但开盘执行 Bar 1 的 ok 信号！
		cnDay(2026, 3, 5), // latest bar
	}
	client := &ashareClient{
		subjects:     []string{"A", "B"},
		hasOpen:      true,
		hasAdjFactor: true,
		hasLimitPct:  true,
		days:         days,
		rows: map[int64]map[string]ashareBarRow{
			days[0].Unix(): {
				"A": {open: 20, close: 20, adjFactor: 1.0, limitPct: 0.10, score: 100},
				"B": {open: 10, close: 10, adjFactor: 1.0, limitPct: 0.10, score: 1},
			},
			days[1].Unix(): { // 除权后 prevRef=10，开盘 11.00 触及涨停，若未折算前收(20)则会误判为下跌而买入
				"A": {open: 11.0, close: 11.0, adjFactor: 2.0, limitPct: 0.10, score: 1},
				"B": {open: 10.0, close: 10.0, adjFactor: 1.0, limitPct: 0.10, score: 100},
			},
			days[2].Unix(): { // B 开盘 10 正常买入，收盘 12（+20%）；用 NaN 分数让当期信号无候选（空仓），但开盘已执行 Bar 1 信号
				"A": {open: 11.0, close: 11.0, adjFactor: 2.0, limitPct: 0.10, score: math.NaN()},
				"B": {open: 10.0, close: 12.0, adjFactor: 1.0, limitPct: 0.10, score: math.NaN()},
			},
			days[3].Unix(): {
				"A": {open: 11.0, close: 11.0, adjFactor: 2.0, limitPct: 0.10, score: 1},
				"B": {open: 12.0, close: 12.0, adjFactor: 1.0, limitPct: 0.10, score: 1},
			},
		},
	}
	repo := openStore(t)
	now := time.Date(2026, 3, 6, 0, 0, 0, 0, time.UTC)
	dslYAML := "name: exrights_limit\nrules:\n  - id: r\n    type: rank\n    score: \"m\"\n    select: {top: 1}\n    weight: {total: 1}\n"
	job := store.Replay{
		ReplayID:  "cn_exrights_limit",
		DSLYaml:   dslYAML,
		DSLHash:   "h",
		Calendar:  "cn_stock",
		Bar:       "1d",
		SpaceID:   "space",
		Tasks:     map[string]store.ReplayTask{"equity": {FactorTaskID: "ftask_cn", DatasetID: "dataset_factor_cn", ViewGeneration: "idx_cn"}},
		FillMode:  store.ReplayFillNextOpen,
		StartTime: days[0],
		EndTime:   days[3],
		Factors:   map[string]string{"m": "sha256:m|fixed"},
		CreatedAt: now,
	}
	ctx := context.Background()
	if err := repo.CreateReplay(ctx, job); err != nil {
		t.Fatal(err)
	}
	claimed, _, _ := repo.ClaimNextReplay(ctx, now)
	(&Runner{Store: repo, Client: client, Now: func() time.Time { return now }}).Execute(ctx, claimed)

	got, err := repo.GetReplay(ctx, "cn_exrights_limit")
	if err != nil || got.Status != store.ReplaySucceeded {
		t.Fatalf("回放失败：status=%s err=%q", got.Status, got.Error)
	}
	var m Metrics
	if err := json.Unmarshal(got.MetricsJSON, &m); err != nil {
		t.Fatal(err)
	}
	bars, _, _ := repo.ListReplayBars(ctx, "cn_exrights_limit", 0, 10, false)
	// Bar 1：A 除权日开盘一字涨停 11.00，被 limit_up 拦截，持仓为 0
	if bars[1].Holdings != 0 || !strings.Contains(string(bars[1].SummaryJSON), `"limit_up"`) {
		t.Fatalf("除权日涨停未被复权参考价识别：holdings=%d summary=%s", bars[1].Holdings, bars[1].SummaryJSON)
	}
	// Bar 2：虽然当期评估因全缺 m 而 skipped，但开盘仍执行 Bar 1 的 ok 信号买入 B（10→12，权益 1.20，单边换手 0.50）
	if bars[2].Status != "skipped" || math.Abs(bars[2].Equity-1.2) > 1e-8 || math.Abs(bars[2].Turnover-0.5) > 1e-8 {
		t.Fatalf("Bar 2 应为 skipped 但执行上期信号买 B：status=%s eq=%v turn=%v", bars[2].Status, bars[2].Equity, bars[2].Turnover)
	}
	// 执行调仓的 2 根（Bar 1 换手 0，Bar 2 换手 0.5）平均换手为 0.25（绝不是丢掉 Bar 2 换手的 0）
	if math.Abs(m.AverageTurnover-0.25) > 1e-8 {
		t.Fatalf("skipped 期的上期执行换手未被计入平均换手：got=%v want=0.25", m.AverageTurnover)
	}
}

// TestReplayCompactBarsShrinksStorageAndPreservesMetrics 验证宽截面下 compact_bars 落盘体积下降 >90%，且指标与单标的事件完全一致。
func TestReplayCompactBarsShrinksStorageAndPreservesMetrics(t *testing.T) {
	const numSymbols = 60
	days := []time.Time{
		cnDay(2026, 3, 2), cnDay(2026, 3, 3), cnDay(2026, 3, 4),
		cnDay(2026, 3, 5), cnDay(2026, 3, 6), cnDay(2026, 3, 9),
		cnDay(2026, 3, 10), cnDay(2026, 3, 11),
	}
	subjects := make([]string, numSymbols)
	for i := range numSymbols {
		subjects[i] = fmt.Sprintf("60%04d.SH", i+1)
	}
	rows := make(map[int64]map[string]ashareBarRow, len(days))
	for d, day := range days {
		m := make(map[string]ashareBarRow, numSymbols)
		for i, sub := range subjects {
			m[sub] = ashareBarRow{
				open:      10 + float64(d)*0.2 + float64(i%7)*0.1,
				close:     10 + float64(d)*0.25 + float64((i+d)%7)*0.1,
				adjFactor: 1.0,
				score:     float64((i + d*3) % numSymbols),
			}
		}
		rows[day.Unix()] = m
	}
	client := &ashareClient{subjects: subjects, hasOpen: true, hasAdjFactor: true, days: days, rows: rows}
	dslYAML := "name: wide\nrules:\n  - id: r\n    type: rank\n    score: \"m\"\n    select: {top: 40}\n    weight: {total: 1}\n"

	repo := openStore(t)
	now := time.Date(2026, 3, 12, 0, 0, 0, 0, time.UTC)
	ctx := context.Background()

	runOne := func(id string, compact bool) (Metrics, int, []store.ReplayBar) {
		job := store.Replay{
			ReplayID:    id,
			DSLYaml:     dslYAML,
			DSLHash:     "h",
			Calendar:    "cn_stock",
			Bar:         "1d",
			SpaceID:     "space",
			Tasks:       map[string]store.ReplayTask{"equity": {FactorTaskID: "ftask_cn", DatasetID: "dataset_factor_cn", ViewGeneration: "idx_cn"}},
			CompactBars: compact,
			SpotFeeBps:  5,
			StartTime:   days[0],
			EndTime:     days[len(days)-1],
			Factors:     map[string]string{"m": "sha256:m|fixed"},
			CreatedAt:   now,
		}
		if err := repo.CreateReplay(ctx, job); err != nil {
			t.Fatal(err)
		}
		claimed, _, _ := repo.ClaimNextReplay(ctx, now)
		(&Runner{Store: repo, Client: client, Now: func() time.Time { return now }}).Execute(ctx, claimed)
		got, err := repo.GetReplay(ctx, id)
		if err != nil || got.Status != store.ReplaySucceeded {
			t.Fatalf("%s 失败：status=%s err=%q", id, got.Status, got.Error)
		}
		var m Metrics
		if err := json.Unmarshal(got.MetricsJSON, &m); err != nil {
			t.Fatal(err)
		}
		bars, _, err := repo.ListReplayBars(ctx, id, 0, 100, false)
		if err != nil {
			t.Fatal(err)
		}
		payloadBytes := 0
		for _, b := range bars {
			payloadBytes += len(b.TargetsJSON) + len(b.PositionsJSON)
		}
		return m, payloadBytes, bars
	}

	fullMetrics, fullBytes, fullBars := runOne("wide_full", false)
	compactMetrics, compactBytes, compactBars := runOne("wide_compact", true)

	// 1. 紧凑模式仅保留 "[]" 与 "{}"，落盘目标+持仓体积降低 >99%（远超 90% 目标）
	if compactBytes*10 >= fullBytes {
		t.Fatalf("compact_bars 体积缩减不足 90%%：full=%d compact=%d", fullBytes, compactBytes)
	}
	for i, b := range compactBars {
		if string(b.TargetsJSON) != "[]" || string(b.PositionsJSON) != "{}" {
			t.Fatalf("bar %d 紧凑落盘未清空快照：targets=%s pos=%s", i, b.TargetsJSON, b.PositionsJSON)
		}
		if b.Equity != fullBars[i].Equity || b.Return != fullBars[i].Return || b.Holdings != fullBars[i].Holdings {
			t.Fatalf("bar %d 曲线字段不一致：compact=%+v full=%+v", i, b, fullBars[i])
		}
	}
	// 2. 数值指标完全一致（仅局限说明多一条紧凑模式提示）
	if !slices.ContainsFunc(compactMetrics.Limitations, func(s string) bool { return strings.Contains(s, "紧凑落盘模式") }) {
		t.Fatalf("compact_bars 缺少局限说明：%v", compactMetrics.Limitations)
	}
	fullMetrics.Limitations, compactMetrics.Limitations = nil, nil
	fullJSON, _ := json.Marshal(fullMetrics)
	compactJSON, _ := json.Marshal(compactMetrics)
	if string(fullJSON) != string(compactJSON) {
		t.Fatalf("compact_bars 指标与全量不一致：\nfull=%s\ncompact=%s", fullJSON, compactJSON)
	}
	// 3. 单标的仓位事件完全保留且一致（subjects[59] 首日入选 top 40、次日轮出，含开仓与平仓事件）
	fullEv, _ := repo.ListReplayInstrumentEvents(ctx, "wide_full", subjects[numSymbols-1], "equity")
	compactEv, _ := repo.ListReplayInstrumentEvents(ctx, "wide_compact", subjects[numSymbols-1], "equity")
	if len(fullEv) == 0 || len(fullEv) != len(compactEv) {
		t.Fatalf("事件数量不一致：full=%d compact=%d", len(fullEv), len(compactEv))
	}
	for i := range fullEv {
		if fullEv[i].Action != compactEv[i].Action || fullEv[i].Price != compactEv[i].Price || fullEv[i].Quantity != compactEv[i].Quantity {
			t.Fatalf("事件 %d 不一致：full=%+v compact=%+v", i, fullEv[i], compactEv[i])
		}
	}
}

// TestPriceLimitTrackerTable 表驱动验证半分钱浮点舍入、0.005 容差上下界、A 股日内多根跨日滚动、停牌复牌保留与 seed NaN/Inf 防护。
func TestPriceLimitTrackerTable(t *testing.T) {
	shanghai := period.MarketLocation("cn_stock")
	day1Close := time.Date(2026, 3, 2, 15, 0, 0, 0, shanghai).UTC()
	day2Morning := time.Date(2026, 3, 3, 9, 35, 0, 0, shanghai).UTC()
	day2Afternoon := time.Date(2026, 3, 3, 14, 55, 0, 0, shanghai).UTC()
	day3Morning := time.Date(2026, 3, 4, 9, 35, 0, 0, shanghai).UTC()

	t.Run("half_cent_rounding_and_tolerance_bounds", func(t *testing.T) {
		cases := []struct {
			name      string
			prevClose float64
			limitPct  float64
			execPrice float64
			wantBuy   bool
			wantSell  bool
		}{
			// 半分钱舍入回归（跌停与涨停两侧）：4.35*0.9=3.915 → 3.92；2.65*0.9=2.385 → 2.39；3.35*0.7=2.345 → 2.35；10.05*1.1=11.055 → 11.06
			{"4.35_10pct_limit_down_3.92", 4.35, 0.10, 3.92, false, true},
			{"2.65_10pct_limit_down_2.39", 2.65, 0.10, 2.39, false, true},
			{"3.35_30pct_limit_down_2.35", 3.35, 0.30, 2.35, false, true},
			{"10.05_10pct_limit_up_11.05_allowed", 10.05, 0.10, 11.05, false, false},
			{"10.05_10pct_limit_up_11.06_blocked", 10.05, 0.10, 11.06, true, false},
			// 0.005 容差上下界（前收 10.00，涨停 11.00，跌停 9.00）
			{"tol_limit_up_inside", 10.00, 0.10, 10.996, true, false},
			{"tol_limit_up_outside", 10.00, 0.10, 10.994, false, false},
			{"tol_limit_down_inside", 10.00, 0.10, 9.004, false, true},
			{"tol_limit_down_outside", 10.00, 0.10, 9.006, false, false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tr := newPriceLimitTracker("cn_stock", "1d", 24*time.Hour)
				tr.seed(day1Close, day2Afternoon, map[string]float64{"A|equity": tc.prevClose}, nil)
				noBuy, noSell := tr.limitsFor(day2Afternoon, map[string]float64{"A|equity": tc.execPrice}, nil, map[string]float64{"A|equity": tc.limitPct})
				if noBuy["A|equity"] != tc.wantBuy || noSell["A|equity"] != tc.wantSell {
					t.Fatalf("got noBuy=%v noSell=%v want noBuy=%v noSell=%v", noBuy["A|equity"], noSell["A|equity"], tc.wantBuy, tc.wantSell)
				}
			})
		}
	})

	t.Run("intraday_same_day_keeps_prev_day_close_and_rolls_across_day", func(t *testing.T) {
		tr := newPriceLimitTracker("cn_stock", "5m", 5*time.Minute)
		tr.seed(day1Close, day2Morning, map[string]float64{"A|equity": 10.0, "B|equity": 10.0}, nil)
		// 同日早盘 A 收 10.8（不触发涨停）
		noBuy, _ := tr.limitsFor(day2Morning, map[string]float64{"A|equity": 10.8}, nil, map[string]float64{"A|equity": 0.10})
		if noBuy["A|equity"] {
			t.Fatal("10.8 不应触发涨停")
		}
		tr.recordClose(map[string]float64{"A|equity": 10.8}, nil) // B 当日停牌无行
		// 同日下午 A 触及 11.00：仍须对比前日收盘 10.00（不是同日早盘 10.8！），触发涨停！
		noBuy, _ = tr.limitsFor(day2Afternoon, map[string]float64{"A|equity": 11.0}, nil, map[string]float64{"A|equity": 0.10})
		if !noBuy["A|equity"] {
			t.Fatal("同日下午 11.00 应相对前交易日 10.00 判定涨停")
		}
		tr.recordClose(map[string]float64{"A|equity": 11.0}, nil)
		// 跨到第 3 日早盘：A 前收滚为 11.0（11.5 不涨停）；B 停牌 1 日后复牌 11.0 仍对比停牌前 10.0 触发涨停！
		noBuy, _ = tr.limitsFor(day3Morning, map[string]float64{"A|equity": 11.5, "B|equity": 11.0}, nil, map[string]float64{"A|equity": 0.10, "B|equity": 0.10})
		if noBuy["A|equity"] {
			t.Fatal("跨日后 A 前收应滚为 11.0，11.5 不应涨停")
		}
		if !noBuy["B|equity"] {
			t.Fatal("跨停牌日复牌的 B 应保留停牌前 10.0，11.0 必须判定涨停")
		}
	})

	t.Run("seed_ignores_nan_and_inf", func(t *testing.T) {
		tr := newPriceLimitTracker("cn_stock", "1d", 24*time.Hour)
		tr.seed(day1Close, day2Afternoon,
			map[string]float64{"A|equity": math.Inf(1), "B|equity": math.NaN(), "C|equity": 10},
			map[string]float64{"C|equity": math.Inf(1)},
		)
		if _, ok := tr.prevDayClose["A|equity"]; ok {
			t.Fatal("seed 不应接受 +Inf close")
		}
		if _, ok := tr.prevDayClose["B|equity"]; ok {
			t.Fatal("seed 不应接受 NaN close")
		}
		if _, ok := tr.prevDayAdj["C|equity"]; ok {
			t.Fatal("seed 不应接受 +Inf adj")
		}
	})
}

func mustDec(t *testing.T, text string) quant.Decimal {
	t.Helper()
	d, err := quant.Parse(text)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// TestReplayNextOpenLimitDownPairFreezeAndBankruptEvents 验证：
// 1) next_open 开盘跌停（NoSell）拦截卖出并记 limit_down；
// 2) next_open 配对单腿缺开盘价与单腿缺收盘价均冻结双腿，且不污染 priceLimitTracker 的存活腿前收；
// 3) next_open 同根开盘正常平仓 A + 日内收盘爆仓 B 时，A 平仓事件记开盘价、B 记收盘价，且开盘/前期爆仓收盘恢复平仓也记收盘价。
func TestReplayNextOpenLimitDownPairFreezeAndBankruptEvents(t *testing.T) {
	t.Run("next_open_limit_down_blocks_sell", func(t *testing.T) {
		days := []time.Time{
			cnDay(2026, 3, 2), // Bar 0: 信号买 A
			cnDay(2026, 3, 3), // Bar 1: 开盘买 A(10), 收盘 10；本根信号切 B
			cnDay(2026, 3, 4), // Bar 2: A 开盘跌停 9.00（不可卖），B 开盘 10 → 保留 A，记 limit_down
			cnDay(2026, 3, 5), // latest
		}
		client := &ashareClient{
			subjects:     []string{"A", "B"},
			hasOpen:      true,
			hasAdjFactor: true,
			hasLimitPct:  true,
			days:         days,
			rows: map[int64]map[string]ashareBarRow{
				days[0].Unix(): {
					"A": {open: 10, close: 10, adjFactor: 1, limitPct: 0.10, score: 100},
					"B": {open: 10, close: 10, adjFactor: 1, limitPct: 0.10, score: 1},
				},
				days[1].Unix(): {
					"A": {open: 10, close: 10, adjFactor: 1, limitPct: 0.10, score: 1},
					"B": {open: 10, close: 10, adjFactor: 1, limitPct: 0.10, score: 100},
				},
				days[2].Unix(): {
					"A": {open: 9.0, close: 9.0, adjFactor: 1, limitPct: 0.10, score: 1},
					"B": {open: 10, close: 10, adjFactor: 1, limitPct: 0.10, score: 100},
				},
				days[3].Unix(): {
					"A": {open: 9.0, close: 9.0, adjFactor: 1, limitPct: 0.10, score: 1},
					"B": {open: 10, close: 10, adjFactor: 1, limitPct: 0.10, score: 100},
				},
			},
		}
		repo := openStore(t)
		now := time.Date(2026, 3, 6, 0, 0, 0, 0, time.UTC)
		job := store.Replay{
			ReplayID:  "next_open_limit_down",
			DSLYaml:   "name: nld\nrules:\n  - id: r\n    type: rank\n    score: \"m\"\n    select: {top: 1}\n    weight: {total: 1}\n",
			DSLHash:   "h",
			Calendar:  "cn_stock",
			Bar:       "1d",
			SpaceID:   "space",
			Tasks:     map[string]store.ReplayTask{"equity": {FactorTaskID: "ftask_cn", DatasetID: "dataset_factor_cn", ViewGeneration: "idx_cn"}},
			FillMode:  store.ReplayFillNextOpen,
			StartTime: days[0],
			EndTime:   days[3],
			Factors:   map[string]string{"m": "sha256:m|fixed"},
			CreatedAt: now,
		}
		ctx := context.Background()
		if err := repo.CreateReplay(ctx, job); err != nil {
			t.Fatal(err)
		}
		claimed, _, _ := repo.ClaimNextReplay(ctx, now)
		(&Runner{Store: repo, Client: client, Now: func() time.Time { return now }}).Execute(ctx, claimed)
		bars, _, _ := repo.ListReplayBars(ctx, "next_open_limit_down", 0, 10, false)
		if len(bars) != 3 || !strings.Contains(string(bars[2].SummaryJSON), `"A|equity":"limit_down"`) || !strings.Contains(string(bars[2].PositionsJSON), `"A|equity"`) {
			t.Fatalf("next_open 跌停未拦截卖出：bars[2]=%+v summary=%s pos=%s", bars[2], bars[2].SummaryJSON, bars[2].PositionsJSON)
		}
	})

	t.Run("next_open_pair_freezing_open_and_close_and_raw_close_preserved", func(t *testing.T) {
		repo := openStore(t)
		now := origin.Add(10 * time.Hour)
		job := store.Replay{ReplayID: "pair_no", SpaceID: "space", Calendar: "crypto_24x7", Bar: "1h", FillMode: store.ReplayFillNextOpen, CreatedAt: now}
		resolved := input.Resolved{Calendar: "crypto_24x7", Bar: "1h"}
		acc := newAccumulatorForBar(1.0, "crypto_24x7", "1h", time.Hour, false)
		runner := &Runner{Store: repo, Now: func() time.Time { return now }}
		book := runner.newBook(job, resolved, time.Hour, acc, false, true)

		pairTargets := []engine.Target{
			{InstrumentID: "A", Market: dsl.MarketSpot, Weight: mustDec(t, "0.5"), PairID: "p1"},
			{InstrumentID: "A", Market: dsl.MarketSwap, Weight: mustDec(t, "-0.5"), PairID: "p1"},
		}
		decPair := engine.Decision{Status: engine.StatusOK, Targets: pairTargets}
		bar0, _ := period.FromStorageStart("crypto_24x7", "1h", origin)
		bar1, _ := period.FromStorageStart("crypto_24x7", "1h", origin.Add(time.Hour))
		bar2, _ := period.FromStorageStart("crypto_24x7", "1h", origin.Add(2*time.Hour))
		bar3, _ := period.FromStorageStart("crypto_24x7", "1h", origin.Add(3*time.Hour))

		// Bar 0: 产出配对信号（首根不成交）
		if err := book.settle(settleInput{bar: bar0, decision: decPair, openPrices: map[string]float64{"A|spot": 100, "A|swap": 100}, closePrices: map[string]float64{"A|spot": 100, "A|swap": 100}}); err != nil {
			t.Fatal(err)
		}
		// Bar 1: 单腿缺开盘价（A|swap 缺 open）→ 两条腿都不能在开盘建仓！
		if err := book.settle(settleInput{bar: bar1, decision: decPair, openPrices: map[string]float64{"A|spot": 100}, closePrices: map[string]float64{"A|spot": 105, "A|swap": 105}}); err != nil {
			t.Fatal(err)
		}
		if book.ledger.Holdings() != 0 {
			t.Fatalf("单腿缺开盘价时两条腿都不应建仓：pos=%+v", book.ledger.Positions)
		}
		// Bar 2: 两条腿开盘均有价（100）建仓；收盘时单腿缺收盘价（A|swap 缺 close），A|spot 收盘 150 → 两条腿在收盘同时冻结在 100（权益保持 1.0），且 raw closePrices 仍记入 priceLimitTracker！
		if err := book.settle(settleInput{bar: bar2, decision: decPair, openPrices: map[string]float64{"A|spot": 100, "A|swap": 100}, closePrices: map[string]float64{"A|spot": 150}}); err != nil {
			t.Fatal(err)
		}
		if book.ledger.Holdings() != 2 || math.Abs(book.ledger.Equity()-1.0) > 1e-12 {
			t.Fatalf("单腿缺收盘价时两条腿应同时冻结在开盘价（权益保持 1.0）：holdings=%d eq=%v", book.ledger.Holdings(), book.ledger.Equity())
		}
		// 存活腿 A|spot 的原始收盘价 150 未被 freezeHalfPricedPairs 抹掉，仍记入 tracker.currClose
		if book.limits.currClose["A|spot"] != 150 {
			t.Fatalf("freezeHalfPricedPairs 不应污染 priceLimitTracker 的存活腿收盘价：got=%v want=150", book.limits.currClose["A|spot"])
		}
		// Bar 3: 两条腿恢复有价（110），同步结算对冲净盈亏为 0
		if err := book.settle(settleInput{bar: bar3, decision: decPair, openPrices: map[string]float64{"A|spot": 110, "A|swap": 110}, closePrices: map[string]float64{"A|spot": 110, "A|swap": 110}}); err != nil {
			t.Fatal(err)
		}
		if math.Abs(book.ledger.Equity()-1.0) > 1e-12 {
			t.Fatalf("恢复后对冲净权益应仍为 1.0：got=%v", book.ledger.Equity())
		}
	})

	t.Run("next_open_bankrupt_close_event_prices_exact_per_key", func(t *testing.T) {
		repo := openStore(t)
		now := origin.Add(10 * time.Hour)
		job := store.Replay{ReplayID: "bk_ev", SpaceID: "space", Calendar: "crypto_24x7", Bar: "1h", FillMode: store.ReplayFillNextOpen, CreatedAt: now}
		resolved := input.Resolved{Calendar: "crypto_24x7", Bar: "1h"}
		acc := newAccumulatorForBar(100, "crypto_24x7", "1h", time.Hour, false)
		runner := &Runner{Store: repo, InitialEquity: 100, Now: func() time.Time { return now }}
		book := runner.newBook(job, resolved, time.Hour, acc, false, false)

		bar0, _ := period.FromStorageStart("crypto_24x7", "1h", origin)
		bar1, _ := period.FromStorageStart("crypto_24x7", "1h", origin.Add(time.Hour))
		bar2, _ := period.FromStorageStart("crypto_24x7", "1h", origin.Add(2*time.Hour))

		decOpen := engine.Decision{Status: engine.StatusOK, Targets: []engine.Target{
			{InstrumentID: "A", Market: dsl.MarketSpot, Weight: mustDec(t, "0.5")},
			{InstrumentID: "BTC", Market: dsl.MarketSwap, Weight: mustDec(t, "5")},
		}}
		decCloseA := engine.Decision{Status: engine.StatusOK, Targets: []engine.Target{
			{InstrumentID: "BTC", Market: dsl.MarketSwap, Weight: mustDec(t, "5")},
		}}
		// Bar 0 产出建仓信号；Bar 1 开盘建仓 A(10) 与 BTC(100)，并产出平仓 A 信号；Bar 2 开盘平仓 A(open=10, close=3)，日内 BTC 跌到 60 盘中爆仓
		_ = book.settle(settleInput{bar: bar0, decision: decOpen, openPrices: map[string]float64{"A|spot": 10, "BTC|swap": 100}, closePrices: map[string]float64{"A|spot": 10, "BTC|swap": 100}})
		_ = book.settle(settleInput{bar: bar1, decision: decCloseA, openPrices: map[string]float64{"A|spot": 10, "BTC|swap": 100}, closePrices: map[string]float64{"A|spot": 10, "BTC|swap": 100}})
		book.events = nil
		if err := book.settle(settleInput{bar: bar2, decision: decCloseA, openPrices: map[string]float64{"A|spot": 10, "BTC|swap": 100}, closePrices: map[string]float64{"A|spot": 3, "BTC|swap": 60}}); err != nil {
			t.Fatal(err)
		}
		pricesByKey := map[string]float64{}
		for _, ev := range book.events {
			pricesByKey[ev.InstrumentID+"|"+ev.Market] = ev.Price
		}
		if pricesByKey["A|spot"] != 10 {
			t.Fatalf("同根开盘正常平掉的 A 事件价应为开盘价 10（不能错记收盘价 3）：got=%v", pricesByKey["A|spot"])
		}
		if pricesByKey["BTC|swap"] != 60 {
			t.Fatalf("同根日内收盘爆仓强平的 BTC 事件价应为收盘价 60：got=%v", pricesByKey["BTC|swap"])
		}
	})
}

// TestReplayPoolNextOpenAdjLimitAndSharedReads 验证策略池回放对 next_open/adj_factor/limit_pct/seedPrev/compact_bars 的支持，
// 以及多市场策略池各成员 seedPrev 互不污染、sharedReads 命中缓存与 poolNote 动态文案。
func TestReplayPoolNextOpenAdjLimitAndSharedReads(t *testing.T) {
	t.Run("ashare_pool_next_open_adj_limit_seed_and_compact", func(t *testing.T) {
		days := []time.Time{
			cnDay(2026, 3, 2), // seed day (PreviousStart)
			cnDay(2026, 3, 3), // Bar 0: 信号买 600001，首根不调仓
			cnDay(2026, 3, 4), // Bar 1: 600001 开盘 11.00 涨停（较 03-03 前收 10.00）不可买！信号仍选 600001
			cnDay(2026, 3, 5), // Bar 2: 600001 开盘 11.50（未涨停）买入，收盘 11.50
			cnDay(2026, 3, 6), // Bar 3: 600001 10 送 10 除权（open=5.75, close=6.325, adj=2.0 → +10% 日内，无 -50% 假亏）
			cnDay(2026, 3, 9), // latest bar
		}
		client := &ashareClient{
			subjects:     []string{"600001.SH", "600002.SH"},
			hasOpen:      true,
			hasAdjFactor: true,
			hasLimitPct:  true,
			days:         days,
			rows: map[int64]map[string]ashareBarRow{
				days[0].Unix(): {
					"600001.SH": {open: 10, close: 10, adjFactor: 1, limitPct: 0.10, score: 100},
					"600002.SH": {open: 10, close: 10, adjFactor: 1, limitPct: 0.10, score: 1},
				},
				days[1].Unix(): {
					"600001.SH": {open: 10, close: 10, adjFactor: 1, limitPct: 0.10, score: 100},
					"600002.SH": {open: 10, close: 10, adjFactor: 1, limitPct: 0.10, score: 1},
				},
				days[2].Unix(): {
					"600001.SH": {open: 11.0, close: 11.0, adjFactor: 1, limitPct: 0.10, score: 100},
					"600002.SH": {open: 10, close: 10, adjFactor: 1, limitPct: 0.10, score: 1},
				},
				days[3].Unix(): {
					"600001.SH": {open: 11.5, close: 11.5, adjFactor: 1, limitPct: 0.10, score: 100},
					"600002.SH": {open: 10, close: 10, adjFactor: 1, limitPct: 0.10, score: 1},
				},
				days[4].Unix(): {
					"600001.SH": {open: 5.75, close: 6.325, adjFactor: 2.0, limitPct: 0.10, score: 100},
					"600002.SH": {open: 10, close: 10, adjFactor: 1, limitPct: 0.10, score: 1},
				},
				days[5].Unix(): {
					"600001.SH": {open: 6.325, close: 6.325, adjFactor: 2.0, limitPct: 0.10, score: 100},
					"600002.SH": {open: 10, close: 10, adjFactor: 1, limitPct: 0.10, score: 1},
				},
			},
		}
		memberYAML := "name: m_cn\nbar: 1d\nrules:\n  - id: r\n    type: rank\n    score: \"m\"\n    select: {top: 1}\n    weight: {total: 1}\n"
		memberStrat, err := dsl.Parse([]byte(memberYAML))
		if err != nil {
			t.Fatal(err)
		}
		members := []input.PoolMemberDef{{ID: "a", StrategyID: "s_a", DSLYaml: memberYAML, DSLHash: dsl.Hash([]byte(memberYAML)), Strategy: memberStrat}}
		poolYAML := "name: cn_pool\nbar: 1d\nstrategy_pool:\n  members:\n    - {id: a, strategy: s_a}\n  allocation: {method: fixed, ratios: {a: 1}}\n  fees: {equity_bps: 0}\n"
		poolStrat, err := dsl.Parse([]byte(poolYAML))
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		pooled, err := input.ResolvePool(ctx, client, "space", []string{"ftask_cn"}, poolStrat, members)
		if err != nil {
			t.Fatal(err)
		}
		membersJSON, err := pooled.MembersJSON()
		if err != nil {
			t.Fatal(err)
		}
		repo := openStore(t)
		now := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)
		// 从 Bar 0（days[1]，且改为开盘即涨停测试 seedPrev：这里单测两轮——先测 close 模式首根涨停锁死 seedPrev，再测 next_open + 除权 + 涨停 + compact）
		job := store.Replay{
			ReplayID:    "pool_cn_next",
			DSLYaml:     poolYAML,
			DSLHash:     dsl.Hash([]byte(poolYAML)),
			Calendar:    "cn_stock",
			Bar:         "1d",
			SpaceID:     "space",
			Tasks:       map[string]store.ReplayTask{"equity": {FactorTaskID: "ftask_cn", DatasetID: "dataset_factor_cn", ViewGeneration: "idx_cn"}},
			FillMode:    store.ReplayFillNextOpen,
			CompactBars: true,
			StartTime:   days[1],
			EndTime:     days[5],
			MembersJSON: membersJSON,
			Factors:     pooled.Resolved.Factors,
			CreatedAt:   now,
		}
		if err := repo.CreateReplay(ctx, job); err != nil {
			t.Fatal(err)
		}
		claimed, _, _ := repo.ClaimNextReplay(ctx, now)
		(&Runner{Store: repo, Client: client, Now: func() time.Time { return now }}).Execute(ctx, claimed)
		got, err := repo.GetReplay(ctx, "pool_cn_next")
		if err != nil || got.Status != store.ReplaySucceeded {
			t.Fatalf("策略池回放失败：status=%s err=%q", got.Status, got.Error)
		}
		var m Metrics
		if err := json.Unmarshal(got.MetricsJSON, &m); err != nil {
			t.Fatal(err)
		}
		if math.Abs(m.FinalEquity-1.10) > 1e-8 {
			t.Fatalf("策略池 next_open + 除权期末权益应为 1.10（Bar1 涨停拦住、Bar2 买入、Bar3 除权+10%%）：got=%v", m.FinalEquity)
		}
		bars, _, _ := repo.ListReplayBars(ctx, "pool_cn_next", 0, 10, false)
		if len(bars) != 4 || bars[1].Holdings != 0 || !strings.Contains(string(bars[1].SummaryJSON), `"limit_up"`) {
			t.Fatalf("策略池 Bar 1 涨停未拦截：bars=%+v", bars)
		}
		if string(bars[2].TargetsJSON) != "[]" || string(bars[2].PositionsJSON) != "{}" {
			t.Fatalf("策略池 compact_bars 未清空快照：%s / %s", bars[2].TargetsJSON, bars[2].PositionsJSON)
		}

		// 首根 seedPrev 专项校验（close 模式首根 03-03 开盘/收盘即相对 03-02 涨停 11.00）
		client.rows[days[1].Unix()]["600001.SH"] = ashareBarRow{open: 11.0, close: 11.0, adjFactor: 1, limitPct: 0.10, score: 100}
		jobSeed := job
		jobSeed.ReplayID = "pool_cn_seed"
		jobSeed.FillMode = store.ReplayFillClose
		if err := repo.CreateReplay(ctx, jobSeed); err != nil {
			t.Fatal(err)
		}
		claimedSeed, _, _ := repo.ClaimNextReplay(ctx, now)
		(&Runner{Store: repo, Client: client, Now: func() time.Time { return now }}).Execute(ctx, claimedSeed)
		seedBars, _, _ := repo.ListReplayBars(ctx, "pool_cn_seed", 0, 10, false)
		if len(seedBars) == 0 || seedBars[0].Holdings != 0 || !strings.Contains(string(seedBars[0].SummaryJSON), `"limit_up"`) {
			t.Fatalf("策略池首根 seedPrev 涨停未拦截：b0=%+v", seedBars[0])
		}
	})

	t.Run("multi_market_pool_seedPrev_isolated_and_sharedReads_hits_cache", func(t *testing.T) {
		spotView := upstream.ViewInfo{DatasetID: "ds_spot", ActiveIndexID: "idx", Generation: "idx", Columns: []upstream.ViewColumn{{Name: "close"}, {Name: "open"}, {Name: "mom"}}}
		swapView := upstream.ViewInfo{DatasetID: "ds_swap", ActiveIndexID: "idx", Generation: "idx", Columns: []upstream.ViewColumn{{Name: "close"}, {Name: "open"}, {Name: "mom"}, {Name: "limit_pct"}}}
		views := map[string]upstream.ViewInfo{"spot": spotView, "swap": swapView}
		subjects := map[string][]upstream.Subject{"spot": {{SubjectID: "A", Active: true}}, "swap": {{SubjectID: "A", Active: true}}}

		m0 := poolMember(t, "m0", "spot", "    select: {top: 1}\n")
		m1 := poolMember(t, "m1", "swap", "    select: {top: 1}\n")
		m2 := poolMember(t, "m2", "spot", "    select: {top: 2}\n")
		p0, _ := dsl.Compile(m0.Strategy, []string{"close", "mom"})
		p1, _ := dsl.Compile(m1.Strategy, []string{"close", "mom"})
		p2, _ := dsl.Compile(m2.Strategy, []string{"close", "mom"})

		resolved := input.Resolved{
			Market:   dsl.Market{Select: dsl.MarketBoth, Prefer: dsl.MarketSpot},
			Calendar: "crypto_24x7",
			Bar:      "1h",
			Tasks: map[string]input.TaskBinding{
				"spot": {FactorTaskID: "ft_spot", DatasetID: "ds_spot"},
				"swap": {FactorTaskID: "ft_swap", DatasetID: "ds_swap"},
			},
		}
		memberList := []input.PoolMember{
			{ID: "m0", Resolved: input.Resolved{Market: dsl.SingleMarket("spot"), Calendar: "crypto_24x7", Bar: "1h", Tasks: map[string]input.TaskBinding{"spot": resolved.Tasks["spot"]}}},
			{ID: "m1", Resolved: input.Resolved{Market: dsl.SingleMarket("swap"), Calendar: "crypto_24x7", Bar: "1h", Tasks: map[string]input.TaskBinding{"swap": resolved.Tasks["swap"]}}},
			{ID: "m2", Resolved: input.Resolved{Market: dsl.SingleMarket("spot"), Calendar: "crypto_24x7", Bar: "1h", Tasks: map[string]input.TaskBinding{"spot": resolved.Tasks["spot"]}}},
		}
		shared := &sharedReads{Client: &fakeClient{marketType: "spot"}}
		pass := newPoolPass(shared, "crypto", resolved, memberList, []*dsl.Program{p0, p1, p2}, pool.Config{}, views, subjects,
			store.Replay{FillMode: store.ReplayFillNextOpen, Tasks: map[string]store.ReplayTask{"spot": {DatasetID: "ds_spot"}, "swap": {DatasetID: "ds_swap"}}},
			&Runner{}, origin.Add(10*time.Hour), newAccumulator(1, 1, 1), nil, true)

		// m0 与 m2 只读无 limit_pct 的 spot，绝不能被 m1（swap 含 limit_pct）串扰！
		if pass.members[0].source.markets[0].seedPrev {
			t.Fatal("m0(spot) 不应置 seedPrev")
		}
		if !pass.members[1].source.markets[0].seedPrev {
			t.Fatal("m1(swap 含 limit_pct) 应置 seedPrev")
		}
		if pass.members[2].source.markets[0].seedPrev {
			t.Fatal("m2(spot) 被 m1 串扰置了 seedPrev，会破坏 sharedReads 缓存命中")
		}
		// 实际加载一段验证 m0 与 m2 对 spot 的行读取只发 1 次 Storage 查询（完全命中 sharedReads）
		bars, _ := period.ReplayBars("crypto_24x7", "1h", origin.Add(2*time.Hour), origin.Add(5*time.Hour), 10)
		if err := pass.load(context.Background(), bars); err != nil {
			t.Fatal(err)
		}
		// 2 个市场（spot + swap）各读 1 次主行，m2 复用了 m0 的 spot 缓存，故总读数严格为 2
		if shared.reads != 2 {
			t.Fatalf("m0 与 m2 应完全共享 spot 查询缓存（总 reads=2）：got=%d", shared.reads)
		}
	})
}

// openComputeEngine 模拟支持 open 列与 SourceFields 的因子引擎，供 compute + next_open 端到端测试。
type openComputeEngine struct {
	sourceFields []string
	openReq      *factorpb.OpenReplayReq
	rows         map[int64]map[string]map[string]float64
	periods      []int64
}

func (e *openComputeEngine) OpenReplay(_ context.Context, req *factorpb.OpenReplayReq, _ ...client.Option) (*factorpb.OpenReplayRsp, error) {
	e.openReq = req
	return &factorpb.OpenReplayRsp{
		RetInfo:      &commonpb.RetInfo{},
		ReplayId:     req.GetReplayId(),
		Subjects:     []string{"A", "B"},
		PeriodTimes:  e.periods,
		StepSeconds:  3600,
		Factors:      []*factorpb.ReplayFactor{{MemberKey: "mom", FactorId: "mom", Kind: "fixed", DefinitionHash: "sha256:mom", Outputs: []string{"mom"}}},
		SourceFields: e.sourceFields,
	}, nil
}

func (e *openComputeEngine) StepReplay(_ context.Context, req *factorpb.StepReplayReq, _ ...client.Option) (*factorpb.StepReplayRsp, error) {
	start := slices.Index(e.periods, req.GetPeriodTime())
	count := min(int(req.GetPeriods()), len(e.periods)-start)
	rsp := &factorpb.StepReplayRsp{RetInfo: &commonpb.RetInfo{}}
	for i := start; i < start+count; i++ {
		at := e.periods[i]
		p := &factorpb.ReplayPeriod{PeriodTime: at}
		for _, id := range []string{"A", "B"} {
			all := e.rows[at][id]
			picked := map[string]float64{}
			for _, col := range e.openReq.GetColumns() {
				if v, ok := all[col]; ok {
					picked[col] = v
				}
			}
			p.Rows = append(p.Rows, &factorpb.ReplayRow{SubjectId: id, SeriesTag: "venue:binance", Values: picked, AgeBars: 100})
		}
		rsp.Periods = append(rsp.Periods, p)
	}
	return rsp, nil
}

func (e *openComputeEngine) CloseReplay(_ context.Context, _ *factorpb.CloseReplayReq, _ ...client.Option) (*factorpb.CloseReplayRsp, error) {
	return &factorpb.CloseReplayRsp{RetInfo: &commonpb.RetInfo{}, Closed: true}, nil
}

// TestReplayComputeNextOpenAndMissingOpenRejection 验证因子现算 + next_open 请求 open 列、按 open 成交及源字段缺 open 时报错。
func TestReplayComputeNextOpenAndMissingOpenRejection(t *testing.T) {
	p0, p1, p2 := origin.Unix(), origin.Add(time.Hour).Unix(), origin.Add(2*time.Hour).Unix()
	eng := &openComputeEngine{
		sourceFields: []string{"open", "close"},
		periods:      []int64{p0, p1, p2},
		rows: map[int64]map[string]map[string]float64{
			p0: {"A": {"open": 100, "close": 105, "mom": 10}, "B": {"open": 50, "close": 50, "mom": 1}},
			p1: {"A": {"open": 110, "close": 121, "mom": 1}, "B": {"open": 50, "close": 50, "mom": 10}},
			p2: {"A": {"open": 121, "close": 121, "mom": 1}, "B": {"open": 50, "close": 55, "mom": 10}},
		},
	}
	repo := openStore(t)
	now := origin.Add(10 * time.Hour)
	client := &fakeClient{marketType: "spot"}
	job := store.Replay{
		ReplayID:  "compute_next_open",
		DSLYaml:   replayDSL,
		DSLHash:   "h",
		Calendar:  "crypto_24x7",
		Bar:       "1h",
		SpaceID:   "space",
		Tasks:     map[string]store.ReplayTask{"spot": {FactorTaskID: "ftask_a", DatasetID: "dataset_factor_a", ViewGeneration: "idx"}},
		Input:     store.ReplayInputCompute,
		FillMode:  store.ReplayFillNextOpen,
		StartTime: origin,
		EndTime:   origin.Add(3 * time.Hour),
		Factors:   map[string]string{"mom": "sha256:mom|fixed"},
		CreatedAt: now,
	}
	ctx := context.Background()
	if err := repo.CreateReplay(ctx, job); err != nil {
		t.Fatal(err)
	}
	claimed, _, _ := repo.ClaimNextReplay(ctx, now)
	(&Runner{Store: repo, Client: client, Engine: eng, Now: func() time.Time { return now }}).Execute(ctx, claimed)

	if eng.openReq == nil || !slices.Contains(eng.openReq.GetColumns(), "open") {
		t.Fatalf("compute + next_open 必须向引擎请求 open 列：cols=%v", eng.openReq.GetColumns())
	}
	got, _ := repo.GetReplay(ctx, "compute_next_open")
	if got.Status != store.ReplaySucceeded {
		t.Fatalf("compute + next_open 应成功：status=%s err=%q", got.Status, got.Error)
	}
	var m Metrics
	_ = json.Unmarshal(got.MetricsJSON, &m)
	// Bar 0 空仓 1.0 → Bar 1 开盘 110 买 A 收 121 (+10%) → Bar 2 开盘 121 卖 A 买 B(50) 收 55 (+10%) → 期末 1.21
	if math.Abs(m.FinalEquity-1.21) > 1e-8 {
		t.Fatalf("compute + next_open 期末权益不符：got=%v want=1.21", m.FinalEquity)
	}

	// 源字段缺 open 时必须在 adopt 拒绝
	eng.sourceFields = []string{"close"}
	jobBad := job
	jobBad.ReplayID = "compute_no_open"
	if err := repo.CreateReplay(ctx, jobBad); err != nil {
		t.Fatal(err)
	}
	claimedBad, _, _ := repo.ClaimNextReplay(ctx, now)
	(&Runner{Store: repo, Client: client, Engine: eng, Now: func() time.Time { return now }}).Execute(ctx, claimedBad)
	gotBad, _ := repo.GetReplay(ctx, "compute_no_open")
	if gotBad.Status != store.ReplayFailed || !strings.Contains(gotBad.Error, "open") {
		t.Fatalf("因子引擎缺 open 源字段应失败并提示 open：status=%s err=%q", gotBad.Status, gotBad.Error)
	}
}

// TestReplaySeedPrevSurvivesIndexSwitchOnFirstSegment 验证首段读取触发索引换代重读时，仍保留 seedPrev 并正确拦截首根涨停。
func TestReplaySeedPrevSurvivesIndexSwitchOnFirstSegment(t *testing.T) {
	days := []time.Time{
		cnDay(2026, 3, 2), // seed day
		cnDay(2026, 3, 3), // Bar 0: 涨停 11.00
		cnDay(2026, 3, 4), // latest
	}
	client := &ashareClient{
		subjects:       []string{"600001.SH"},
		hasOpen:        true,
		hasAdjFactor:   true,
		hasLimitPct:    true,
		switchOnFirstQ: true,
		days:           days,
		rows: map[int64]map[string]ashareBarRow{
			days[0].Unix(): {"600001.SH": {open: 10, close: 10, adjFactor: 1, limitPct: 0.10, score: 100}},
			days[1].Unix(): {"600001.SH": {open: 11, close: 11, adjFactor: 1, limitPct: 0.10, score: 100}},
			days[2].Unix(): {"600001.SH": {open: 11, close: 11, adjFactor: 1, limitPct: 0.10, score: 100}},
		},
	}
	repo := openStore(t)
	now := time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC)
	job := store.Replay{
		ReplayID:  "seed_switch",
		DSLYaml:   "name: s\nrules:\n  - id: r\n    type: rank\n    score: \"m\"\n    select: {top: 1}\n    weight: {total: 1}\n",
		DSLHash:   "h",
		Calendar:  "cn_stock",
		Bar:       "1d",
		SpaceID:   "space",
		Tasks:     map[string]store.ReplayTask{"equity": {FactorTaskID: "ftask_cn", DatasetID: "dataset_factor_cn", ViewGeneration: "idx_cn"}},
		StartTime: days[1],
		EndTime:   days[2],
		Factors:   map[string]string{"m": "sha256:m|fixed"},
		CreatedAt: now,
	}
	ctx := context.Background()
	if err := repo.CreateReplay(ctx, job); err != nil {
		t.Fatal(err)
	}
	claimed, _, _ := repo.ClaimNextReplay(ctx, now)
	(&Runner{Store: repo, Client: client, Now: func() time.Time { return now }}).Execute(ctx, claimed)
	got, _ := repo.GetReplay(ctx, "seed_switch")
	if got.Status != store.ReplaySucceeded {
		t.Fatalf("首段索引换代重读应成功：status=%s err=%q", got.Status, got.Error)
	}
	bars, _, _ := repo.ListReplayBars(ctx, "seed_switch", 0, 10, false)
	if len(bars) != 1 || bars[0].Holdings != 0 || !strings.Contains(string(bars[0].SummaryJSON), `"limit_up"`) {
		t.Fatalf("索引换代重读后首根 seedPrev 涨停仍须拦截：b0=%+v summary=%s", bars[0], bars[0].SummaryJSON)
	}
}
