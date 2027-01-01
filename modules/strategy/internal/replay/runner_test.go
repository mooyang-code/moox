package replay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/input"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/internal/trigger"
	"github.com/mooyang-code/moox/modules/strategy/schema"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/engine"

	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
	"github.com/mooyang-code/moox/packages/strategycore/frame"
	"github.com/mooyang-code/moox/packages/strategycore/period"
	"github.com/mooyang-code/moox/packages/strategycore/sim"
)

var origin = time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)

func near(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-6 {
		t.Fatalf("%s = %.9f，期望 %.9f", label, got, want)
	}
}

// fakeClient 生成 1h 现货 View：A、B、C 三个标的，close 按标的与小时确定。
type fakeClient struct {
	marketType  string
	indexedFrom time.Time
	indexedTo   time.Time
	missing     map[string]map[int]bool // 标的 → 小时 → 无行
	nullMom     map[string]map[int]bool // 标的 → 小时 → 有行但 mom 为空
	ambiguous   map[int]bool            // 小时 → 标的 A 在该小时有两个序列
	panicOnRows bool
	queries     int
	// revision 是服务端当前的索引修订号（零按 1）；bumpBeforeProbe 为真时，第一次年龄探针读取之前修订号升到 2（模拟两次读取之间的原地补算）。
	revision        uint64
	bumpBeforeProbe bool
	onQuery         func(query upstream.Query)
	// failQuery 返回非空错误时本次读取失败；unknownCoverage 模拟索引统计暂时未知。
	failQuery       func(query upstream.Query) error
	unknownCoverage bool
	// activeIndex 是 View 当前的活动索引，为空时是 idx；build 是索引建成序号（为空时代次只有活动索引）；
	// coverageCalls 统计读取覆盖统计的次数。
	activeIndex   string
	build         string
	coverageCalls int
	// switchAtQuery 大于 0 时，第 switchAtQuery 次读取行之前活动索引换成新一代（idx2@b2），覆盖起点改为 switchedFrom；
	// 之后按旧索引发出的读取返回 ErrStale。
	switchAtQuery int
	switchedFrom  time.Time
	// switchedTo 非零时换代后的最新一根改为它（新一代可能截短终点）；coverageStale 是读取覆盖统计依次返回 ErrStale 的次数。
	switchedTo    time.Time
	coverageStale int
	// coverageTransport 是读取覆盖统计依次遇到传输失败的次数；viewTransport 是 GetView 依次遇到传输失败的次数，viewCalls 统计 GetView 的调用次数。
	coverageTransport int
	viewTransport     int
	viewCalls         int
	// viewDeleted 模拟 View 已被删除。
	viewDeleted bool
	// datasetName 是这个 View 所属的结果数据集（为空时是 dataset_factor_a）；priceFn 是收盘价（为空时是 price）。
	datasetName string
	priceFn     func(id string, hour int) float64
	// fundingRate 非零时 View 有 funding_rate 列，每行的值都是它（请求了这一列才返回）。
	fundingRate float64
}

func (f *fakeClient) dataset() string {
	if f.datasetName != "" {
		return f.datasetName
	}
	return "dataset_factor_a"
}

func (f *fakeClient) priceAt(id string, hour int) float64 {
	if f.priceFn != nil {
		return f.priceFn(id, hour)
	}
	return price(id, hour)
}

func price(id string, hour int) float64 {
	switch id {
	case "A":
		return 100 + float64(hour)
	case "B":
		return 50 + float64(hour%5)*2
	default:
		return 10 + float64(hour%3)
	}
}

func (f *fakeClient) ViewCoverage(context.Context, string, upstream.ViewInfo, bool) (upstream.Coverage, error) {
	f.coverageCalls++
	if f.coverageTransport > 0 {
		f.coverageTransport--
		return upstream.Coverage{}, &upstream.TransportError{Operation: "读取 View 覆盖统计", Err: errors.New("connection refused")}
	}
	if f.coverageStale > 0 {
		f.coverageStale--
		return upstream.Coverage{}, upstream.ErrStale
	}
	if f.unknownCoverage {
		return upstream.Coverage{}, nil
	}
	indexedFrom, indexedTo := f.indexedFrom, f.indexedTo
	if indexedFrom.IsZero() {
		indexedFrom = origin
	}
	if indexedTo.IsZero() {
		indexedTo = origin.Add(1000 * time.Hour)
	}
	return upstream.Coverage{IndexedFrom: indexedFrom, IndexedTo: indexedTo}, nil
}

func (f *fakeClient) currentIndex() string {
	if f.activeIndex == "" {
		return "idx"
	}
	return f.activeIndex
}

// GetView 与生产一致：View 元数据不带覆盖统计，需要时由 ViewCoverage 单独读取。
func (f *fakeClient) GetView(context.Context, string, string) (upstream.ViewInfo, error) {
	f.viewCalls++
	if f.viewTransport > 0 {
		f.viewTransport--
		return upstream.ViewInfo{}, &upstream.TransportError{Operation: "读取 View", Err: errors.New("connection refused")}
	}
	if f.viewDeleted {
		return upstream.ViewInfo{}, &frame.SkipError{Reason: frame.SkipConfigError, Detail: "View " + f.dataset() + " 已不存在", Cause: upstream.ErrViewNotFound}
	}
	index := f.currentIndex()
	generation := index
	if f.build != "" {
		generation += "@" + f.build
	}
	columns := []upstream.ViewColumn{{Name: "close", Attributes: map[string]string{}}, {Name: "mom", Attributes: map[string]string{"column_kind": "output", "member_key": "mom", "factor_id": "mom", "member_kind": "fixed", "output_name": "mom"}}}
	if f.fundingRate != 0 {
		columns = append(columns, upstream.ViewColumn{Name: "funding_rate", Attributes: map[string]string{}})
	}
	return upstream.ViewInfo{DatasetID: f.dataset(), Frequency: "1h", Status: "active", ActiveIndexID: index, Generation: generation, Columns: columns}, nil
}

func (f *fakeClient) ViewGeneration(ctx context.Context, spaceID, datasetID string) (string, error) {
	view, err := f.GetView(ctx, spaceID, datasetID)
	return view.Generation, err
}

func (f *fakeClient) GetDataset(_ context.Context, _, datasetID string) (upstream.DatasetInfo, error) {
	return upstream.DatasetInfo{DatasetID: datasetID, Status: "active", Frequency: "1h", Retention: "forever", Attributes: map[string]string{}, SubjectTags: []string{"binance_" + f.marketType}}, nil
}

func (f *fakeClient) GetTag(_ context.Context, _, tagID string) (upstream.TagInfo, error) {
	return upstream.TagInfo{MarketType: strings.TrimPrefix(tagID, "binance_")}, nil
}

func (f *fakeClient) ListDatasetSubjects(context.Context, string, string) ([]frame.Subject, error) {
	return []frame.Subject{{SubjectID: "A", Active: true}, {SubjectID: "B", Active: true}, {SubjectID: "C", Active: false}}, nil
}

func (f *fakeClient) ListTagMembers(context.Context, string, string) ([]upstream.TagMember, error) {
	return nil, nil
}

func (f *fakeClient) QueryRows(_ context.Context, _ string, query upstream.Query) ([]frame.Row, uint64, error) {
	f.queries++
	if f.panicOnRows {
		panic("测试：读取行时崩溃")
	}
	if f.switchAtQuery > 0 && f.queries >= f.switchAtQuery && f.activeIndex != "idx2" {
		f.activeIndex, f.build, f.indexedFrom = "idx2", "b2", f.switchedFrom
		if !f.switchedTo.IsZero() {
			f.indexedTo = f.switchedTo
		}
	}
	if query.ExpectedIndexID != "" && query.ExpectedIndexID != f.currentIndex() {
		return nil, 0, upstream.ErrStale
	}
	if f.bumpBeforeProbe && len(query.Columns) == 1 && query.Columns[0] == "close" {
		f.bumpBeforeProbe, f.revision = false, 2
	}
	served := f.revision
	if served == 0 {
		served = 1
	}
	if query.ExpectedRevision != 0 && query.ExpectedRevision != served {
		return nil, 0, upstream.ErrStale
	}
	if f.onQuery != nil {
		f.onQuery(query)
	}
	if f.failQuery != nil {
		if err := f.failQuery(query); err != nil {
			return nil, 0, err
		}
	}
	rows := make([]frame.Row, 0)
	for at := query.Start.Truncate(time.Hour); at.Before(query.End); at = at.Add(time.Hour) {
		if at.Before(query.Start) {
			continue
		}
		hour := int(at.Sub(origin) / time.Hour)
		for _, subject := range query.Subjects {
			if f.missing[subject.SubjectID][hour] || hour < 0 {
				continue
			}
			value := f.priceAt(subject.SubjectID, hour)
			values := map[string]float64{"close": value, "mom": value - f.priceAt(subject.SubjectID, hour-1)}
			if f.nullMom[subject.SubjectID][hour] {
				delete(values, "mom")
			}
			if f.fundingRate != 0 && slices.Contains(query.Columns, "funding_rate") {
				values["funding_rate"] = f.fundingRate
			}
			rows = append(rows, frame.Row{SubjectID: subject.SubjectID, DataTime: at, SeriesTag: "venue:binance", Values: values})
			if subject.SubjectID == "A" && f.ambiguous[hour] {
				rows = append(rows, frame.Row{SubjectID: "A", DataTime: at, SeriesTag: "venue:other", Values: map[string]float64{"close": value * 2, "mom": 0}})
			}
		}
	}
	return rows, served, nil
}

func (f *fakeClient) GetFactor(context.Context, string) (upstream.FactorInfo, error) {
	return upstream.FactorInfo{FactorID: "mom", DefinitionHash: "sha256:mom"}, nil
}

const replayDSL = `name: replay_demo
rules:
  - id: r
    type: rank
    score: "mom"
    select: {top: 1}
    weight: {total: 1}
portfolio:
  max_missing: 1
`

const previousDSL = `name: replay_prev
rules:
  - id: r
    type: rank
    score: "close - bars[-1].close"
    select: {top: 1}
    weight: {total: 1}
portfolio:
  max_missing: 1
`

func openStore(t *testing.T) *store.Store {
	t.Helper()
	repo, err := store.Open(filepath.Join(t.TempDir(), "strategy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	if err := repo.ApplySchema(schema.AllSQL()); err != nil {
		t.Fatal(err)
	}
	return repo
}

// pinnedFactors 按 StartReplay 的做法解析 DSL，得到发起回放时固化的因子指纹。
func pinnedFactors(t *testing.T, dslYaml string) map[string]string {
	t.Helper()
	strategy, err := dsl.Parse([]byte(dslYaml))
	if err != nil {
		t.Fatal(err)
	}
	resolved, _, err := input.Resolve(context.Background(), &fakeClient{marketType: "spot"}, "crypto", []string{"ftask_a"}, strategy)
	if err != nil {
		t.Fatal(err)
	}
	return resolved.Factors
}

func startReplay(t *testing.T, repo *store.Store, id, dslYaml string, hours int) store.Replay {
	t.Helper()
	job := store.Replay{ReplayID: id, DSLYaml: dslYaml, DSLHash: dsl.Hash([]byte(dslYaml)), Calendar: "crypto_24x7", Bar: "1h", SpaceID: "crypto", Tasks: map[string]store.ReplayTask{"spot": {FactorTaskID: "ftask_a", DatasetID: "dataset_factor_a", ViewGeneration: "idx"}}, StartTime: origin.Add(2 * time.Hour), EndTime: origin.Add(time.Duration(2+hours) * time.Hour), SpotFeeBps: 10, Factors: pinnedFactors(t, dslYaml), CreatedAt: origin}
	if err := repo.CreateReplay(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	claimed, found, err := repo.ClaimNextReplay(context.Background(), origin)
	if err != nil || !found || claimed.ReplayID != id {
		t.Fatalf("认领回放失败：%+v found=%v err=%v", claimed, found, err)
	}
	return claimed
}

func barsOf(t *testing.T, repo *store.Store, id string) []store.ReplayBar {
	t.Helper()
	bars, _, err := repo.ListReplayBars(context.Background(), id, 0, 1000, false)
	if err != nil {
		t.Fatal(err)
	}
	return bars
}

func TestReplayRunsEndToEnd(t *testing.T) {
	repo := openStore(t)
	client := &fakeClient{marketType: "spot"}
	runner := &Runner{Store: repo, Client: client, ChunkBars: 4, InitialEquity: 100}
	job := startReplay(t, repo, "p1", replayDSL, 10)
	runner.Execute(context.Background(), job)
	done, err := repo.GetReplay(context.Background(), "p1")
	if err != nil || done.Status != store.ReplaySucceeded || done.ProgressTime == nil {
		t.Fatalf("回放应完成：%+v err=%v", done, err)
	}
	var metrics sim.Metrics
	if err := json.Unmarshal(done.MetricsJSON, &metrics); err != nil {
		t.Fatal(err)
	}
	if metrics.Bars != 10 || metrics.OKBars != 10 || metrics.InitialEquity != 100 || metrics.Factors["mom"] != "sha256:mom|fixed" || len(metrics.Limitations) < 4 || metrics.TotalFee <= 0 {
		t.Fatalf("绩效不符：%+v", metrics)
	}
	bars := barsOf(t, repo, "p1")
	if len(bars) != 10 || !bars[0].BarEndTime.Equal(origin.Add(3*time.Hour)) {
		t.Fatalf("回放周期不符：%d 个，首个 %v", len(bars), bars[0].BarEndTime)
	}
	// A 的动量恒为 +1，B 在 0、2、2、2、-8 之间循环：两者交替领先。
	for _, bar := range bars {
		var items []map[string]string
		if err := json.Unmarshal(bar.TargetsJSON, &items); err != nil {
			t.Fatal(err)
		}
		if len(items) != 1 {
			t.Fatalf("每期应只选一个标的：%s", bar.TargetsJSON)
		}
		if bar.Equity <= 0 {
			t.Fatalf("权益应为正：%+v", bar)
		}
	}
	if !strings.Contains(string(bars[0].PositionsJSON), "cash") {
		t.Fatalf("持仓账本应包含现金：%s", bars[0].PositionsJSON)
	}
	near(t, "最终权益与绩效一致", metrics.FinalEquity, bars[len(bars)-1].Equity)
}

// S24：回放进行中进程退出：任务保持 running，重启后变为 failed(interrupted)，已写入的 bars 保留，可重新发起。
func TestS24InterruptedReplayKeepsBars(t *testing.T) {
	repo := openStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	client := &fakeClient{marketType: "spot"}
	calls := 0
	client.onQuery = func(upstream.Query) {
		calls++
		if calls == 2 {
			cancel()
		}
	}
	runner := &Runner{Store: repo, Client: client, ChunkBars: 3}
	job := startReplay(t, repo, "p1", replayDSL, 9)
	runner.Execute(ctx, job)
	running, _ := repo.GetReplay(context.Background(), "p1")
	if running.Status != store.ReplayRunning {
		t.Fatalf("进程退出时任务应保持 running：%+v", running)
	}
	written := len(barsOf(t, repo, "p1"))
	if written == 0 || written >= 9 {
		t.Fatalf("应只写入部分周期：%d", written)
	}
	if affected, err := repo.MarkRunningReplaysInterrupted(context.Background(), origin); err != nil || affected != 1 {
		t.Fatalf("重启应标记中断：affected=%d err=%v", affected, err)
	}
	interrupted, _ := repo.GetReplay(context.Background(), "p1")
	if interrupted.Status != store.ReplayFailed || interrupted.Error != "interrupted" || len(barsOf(t, repo, "p1")) != written {
		t.Fatalf("中断后的状态或 bars 不符：%+v", interrupted)
	}
	again := startReplay(t, repo, "p2", replayDSL, 9)
	(&Runner{Store: repo, Client: &fakeClient{marketType: "spot"}, ChunkBars: 3}).Execute(context.Background(), again)
	if done, _ := repo.GetReplay(context.Background(), "p2"); done.Status != store.ReplaySucceeded {
		t.Fatalf("可以重新发起：%+v", done)
	}
}

func TestReplayCancellationKeepsWrittenBars(t *testing.T) {
	repo := openStore(t)
	client := &fakeClient{marketType: "spot"}
	calls := 0
	client.onQuery = func(upstream.Query) {
		calls++
		if calls == 2 {
			if err := repo.CancelReplay(context.Background(), "p1", origin); err != nil {
				t.Fatal(err)
			}
		}
	}
	job := startReplay(t, repo, "p1", replayDSL, 9)
	(&Runner{Store: repo, Client: client, ChunkBars: 3}).Execute(context.Background(), job)
	cancelled, _ := repo.GetReplay(context.Background(), "p1")
	if cancelled.Status != store.ReplayCancelled {
		t.Fatalf("取消后状态应为 cancelled：%+v", cancelled)
	}
	if written := len(barsOf(t, repo, "p1")); written != 3 {
		t.Fatalf("已写入的 bars 应保留：%d", written)
	}
	var metrics sim.Metrics
	if err := json.Unmarshal(cancelled.MetricsJSON, &metrics); err != nil || metrics.Bars != 3 {
		t.Fatalf("取消后应保留截至取消时的指标：%s err=%v", cancelled.MetricsJSON, err)
	}
}

// 分段边界处 bars[-1] 正确：不同的 chunk_bars 产生逐期相同的结果。
func TestReplayChunkBoundaryPreviousBar(t *testing.T) {
	results := make([][]store.ReplayBar, 0, 2)
	for i, chunk := range []int{2, 100} {
		repo := openStore(t)
		job := startReplay(t, repo, fmt.Sprintf("p%d", i), previousDSL, 8)
		(&Runner{Store: repo, Client: &fakeClient{marketType: "spot"}, ChunkBars: chunk}).Execute(context.Background(), job)
		if done, _ := repo.GetReplay(context.Background(), job.ReplayID); done.Status != store.ReplaySucceeded {
			t.Fatalf("回放应完成：%+v", done)
		}
		results = append(results, barsOf(t, repo, job.ReplayID))
	}
	for i := range results[0] {
		a, b := results[0][i], results[1][i]
		if a.Status != "ok" || string(a.TargetsJSON) != string(b.TargetsJSON) || a.Equity != b.Equity {
			t.Fatalf("第 %d 期在不同分段下结果不同：%s / %s", i, a.TargetsJSON, b.TargetsJSON)
		}
	}
}

// 清算与缺价只依赖截至当期的数据：改变结束时间不改变前面各期的结果。
func TestReplayPrefixIsIndependentOfEndTime(t *testing.T) {
	missing := map[string]map[int]bool{"A": {5: true, 6: true, 7: true, 8: true}}
	var short, long []store.ReplayBar
	for i, hours := range []int{6, 10} {
		repo := openStore(t)
		job := startReplay(t, repo, fmt.Sprintf("p%d", i), replayDSL, hours)
		(&Runner{Store: repo, Client: &fakeClient{marketType: "spot", missing: missing}, ChunkBars: 3, MissingPriceLiquidateBars: 2}).Execute(context.Background(), job)
		bars := barsOf(t, repo, job.ReplayID)
		if i == 0 {
			short = bars
		} else {
			long = bars
		}
	}
	for i := range short {
		if string(short[i].PositionsJSON) != string(long[i].PositionsJSON) || short[i].Equity != long[i].Equity {
			t.Fatalf("第 %d 期结果随结束时间变化：%s / %s", i, short[i].PositionsJSON, long[i].PositionsJSON)
		}
	}
}

func TestReplayRejectsMarketMismatchAndEarlyStart(t *testing.T) {
	repo := openStore(t)
	job := startReplay(t, repo, "p1", replayDSL, 4)
	// 回放登记的是现货任务，但任务的源数据集已是永续：执行时按登记的市场核对，不静默按永续回放。
	(&Runner{Store: repo, Client: &fakeClient{marketType: "swap"}}).Execute(context.Background(), job)
	failed, _ := repo.GetReplay(context.Background(), "p1")
	if failed.Status != store.ReplayFailed || !strings.Contains(failed.Error, "登记为 spot 市场，但它的源数据集是 swap 市场") {
		t.Fatalf("市场对不上的回放应失败：%+v", failed)
	}
	early := startReplay(t, repo, "p2", previousDSL, 4)
	// 排队期间换了一代索引，执行时按新索引复查起点。
	(&Runner{Store: repo, Client: &fakeClient{marketType: "spot", indexedFrom: origin.Add(2 * time.Hour), build: "b2"}}).Execute(context.Background(), early)
	rejected, _ := repo.GetReplay(context.Background(), "p2")
	if rejected.Status != store.ReplayFailed || !strings.Contains(rejected.Error, "可用起点为 2026-09-01T03:00:00Z") {
		t.Fatalf("起点早于保留起点应给出可用起点：%+v", rejected)
	}
}

func TestRunnerDrainsQueueAndWakes(t *testing.T) {
	repo := openStore(t)
	for _, id := range []string{"p1", "p2"} {
		if err := repo.CreateReplay(context.Background(), store.Replay{ReplayID: id, DSLYaml: replayDSL, DSLHash: dsl.Hash([]byte(replayDSL)), Calendar: "crypto_24x7", Bar: "1h", SpaceID: "crypto", Tasks: map[string]store.ReplayTask{"spot": {FactorTaskID: "ftask_a", DatasetID: "dataset_factor_a", ViewGeneration: "idx"}}, StartTime: origin.Add(2 * time.Hour), EndTime: origin.Add(5 * time.Hour), Factors: pinnedFactors(t, replayDSL), CreatedAt: origin}); err != nil {
			t.Fatal(err)
		}
	}
	runner := &Runner{Store: repo, Client: &fakeClient{marketType: "spot"}}
	runner.Wake()
	runner.Wake()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go runner.Run(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		first, _ := repo.GetReplay(context.Background(), "p1")
		second, _ := repo.GetReplay(context.Background(), "p2")
		if first.Status == store.ReplaySucceeded && second.Status == store.ReplaySucceeded {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("执行器应依次完成排队的回放")
}

// 整根 bar 没有任何行（数据缺口）记 skipped(no_data)：持仓只估值、不清算，规则状态保留。
func TestReplayEmptyBarsAreSkippedWithoutLiquidation(t *testing.T) {
	repo := openStore(t)
	gap := map[int]bool{5: true, 6: true, 7: true}
	client := &fakeClient{marketType: "spot", missing: map[string]map[int]bool{"A": gap, "B": gap, "C": gap}}
	runner := &Runner{Store: repo, Client: client, ChunkBars: 4, MissingPriceLiquidateBars: 2}
	job := startReplay(t, repo, "p1", replayDSL, 10)
	runner.Execute(context.Background(), job)
	done, _ := repo.GetReplay(context.Background(), "p1")
	var metrics sim.Metrics
	if err := json.Unmarshal(done.MetricsJSON, &metrics); err != nil {
		t.Fatal(err)
	}
	if metrics.SkipReasons["no_data"] != 3 || metrics.Liquidations != 0 {
		t.Fatalf("数据缺口应记 3 期 no_data 且不清算：%+v", metrics)
	}
	for _, bar := range barsOf(t, repo, "p1") {
		hour := int(bar.BarEndTime.Sub(origin)/time.Hour) - 1
		if gap[hour] && bar.Status != "skipped" {
			t.Fatalf("缺口中的周期应跳过：%+v", bar)
		}
	}
}

// 回放终点截到 View 最新一根之前：更晚的 bar 没有数据，最新一根也可能还没写完，都不能当作完整的 bar 回放。
// 排队期间换了一代索引时，执行时按新索引的最新一根重新截断。
func TestReplayClampsEndToLatestData(t *testing.T) {
	repo := openStore(t)
	client := &fakeClient{marketType: "spot", indexedTo: origin.Add(6 * time.Hour), build: "b2"}
	job := startReplay(t, repo, "p1", replayDSL, 10)
	(&Runner{Store: repo, Client: client, ChunkBars: 4}).Execute(context.Background(), job)
	done, _ := repo.GetReplay(context.Background(), "p1")
	bars := barsOf(t, repo, "p1")
	if done.Status != store.ReplaySucceeded || len(bars) != 4 || !bars[len(bars)-1].BarEndTime.Equal(origin.Add(6*time.Hour)) {
		t.Fatalf("应只回放到最新一根（bar_start 06:00）之前：status=%s bars=%d", done.Status, len(bars))
	}
}

// 年龄判定按段只读所需窗口 [首根 − (N+1), 末根 − (N−1)]，不一次读入全部历史。
func TestReplayAgeWindowsPerSegment(t *testing.T) {
	repo := openStore(t)
	var windows [][2]int
	client := &fakeClient{marketType: "spot"}
	client.onQuery = func(query upstream.Query) {
		if len(query.Columns) == 1 && query.Columns[0] == "close" {
			windows = append(windows, [2]int{int(query.Start.Sub(origin) / time.Hour), int(query.End.Add(-time.Nanosecond).Sub(origin) / time.Hour)})
		}
	}
	aged := strings.Replace(replayDSL, "rules:", "universe:\n  min_age_bars: 3\nrules:", 1)
	job := startReplay(t, repo, "p1", aged, 10)
	(&Runner{Store: repo, Client: client, ChunkBars: 4}).Execute(context.Background(), job)
	if done, _ := repo.GetReplay(context.Background(), "p1"); done.Status != store.ReplaySucceeded {
		t.Fatalf("回放应完成：%+v", done)
	}
	want := [][2]int{{-2, 3}, {2, 7}, {6, 9}}
	if fmt.Sprint(windows) != fmt.Sprint(want) {
		t.Fatalf("年龄窗口不符：%v，期望 %v", windows, want)
	}
}

// 用到 bars[-1] 时，上一根的同一标的多个序列同样让本期跳过（与实时一致）；歧义周期的价格不用于估值。
func TestReplayPreviousBarAmbiguitySkips(t *testing.T) {
	repo := openStore(t)
	client := &fakeClient{marketType: "spot", ambiguous: map[int]bool{4: true}}
	job := startReplay(t, repo, "p1", previousDSL, 6)
	(&Runner{Store: repo, Client: client, ChunkBars: 10}).Execute(context.Background(), job)
	bars := barsOf(t, repo, "p1")
	reasons := map[int]string{}
	for _, bar := range bars {
		reasons[int(bar.BarEndTime.Sub(origin)/time.Hour)-1] = bar.SkipReason
	}
	if reasons[4] != "ambiguous_series" || reasons[5] != "ambiguous_series" || reasons[6] != "" {
		t.Fatalf("当期与下一根（bars[-1] 指向歧义周期）都应跳过：%v", reasons)
	}
}

// 发起时固化的因子指纹与执行时不一致：拒绝执行，提示重新发起。
func TestReplayRejectsFactorDrift(t *testing.T) {
	repo := openStore(t)
	job := store.Replay{ReplayID: "p1", DSLYaml: replayDSL, DSLHash: dsl.Hash([]byte(replayDSL)), Calendar: "crypto_24x7", Bar: "1h", SpaceID: "crypto", Tasks: map[string]store.ReplayTask{"spot": {FactorTaskID: "ftask_a", DatasetID: "dataset_factor_a", ViewGeneration: "idx"}}, StartTime: origin.Add(2 * time.Hour), EndTime: origin.Add(6 * time.Hour), Factors: map[string]string{"mom": "sha256:old"}, CreatedAt: origin}
	if err := repo.CreateReplay(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	claimed, _, err := repo.ClaimNextReplay(context.Background(), origin)
	if err != nil {
		t.Fatal(err)
	}
	(&Runner{Store: repo, Client: &fakeClient{marketType: "spot"}}).Execute(context.Background(), claimed)
	failed, _ := repo.GetReplay(context.Background(), "p1")
	if failed.Status != store.ReplayFailed || !strings.Contains(failed.Error, "排队期间发生变化") {
		t.Fatalf("因子定义变化应拒绝执行：%+v", failed)
	}
}

// 回放路径上的 panic 只让这个回放失败，不会传出去拖垮进程。
func TestReplayPanicIsContained(t *testing.T) {
	repo := openStore(t)
	job := startReplay(t, repo, "p1", replayDSL, 4)
	(&Runner{Store: repo, Client: &fakeClient{marketType: "spot", panicOnRows: true}}).Execute(context.Background(), job)
	failed, _ := repo.GetReplay(context.Background(), "p1")
	if failed.Status != store.ReplayFailed || !strings.Contains(failed.Error, "执行异常") {
		t.Fatalf("panic 应记为 failed：%+v", failed)
	}
}

// 年龄窗口内整个数据集都没有数据是历史缺口：这些周期记 history_insufficient 跳过，不清仓。
func TestReplayAgeGapSkipsInsteadOfAgingOut(t *testing.T) {
	repo := openStore(t)
	gap := map[int]bool{0: true, 1: true, 2: true}
	client := &fakeClient{marketType: "spot", missing: map[string]map[int]bool{"A": gap, "B": gap, "C": gap}}
	aged := strings.Replace(replayDSL, "rules:", "universe:\n  min_age_bars: 3\nrules:", 1)
	job := startReplay(t, repo, "p1", aged, 6)
	(&Runner{Store: repo, Client: client, ChunkBars: 10}).Execute(context.Background(), job)
	done, _ := repo.GetReplay(context.Background(), "p1")
	var metrics sim.Metrics
	if err := json.Unmarshal(done.MetricsJSON, &metrics); err != nil {
		t.Fatal(err)
	}
	if metrics.SkipReasons["history_insufficient"] == 0 || metrics.Liquidations != 0 {
		t.Fatalf("历史缺口应记 history_insufficient 且不清算：%+v", metrics)
	}
}

const poolDSL = `name: replay_pool
rules:
  - id: r
    type: rank
    pool: [B]
    score: "mom"
    select: {top: 1}
    weight: {total: 1}
portfolio:
  max_missing: 1
`

// 与实时一致：只有策略涉及的标的出现多个序列才整期跳过；无关标的 A 的歧义不影响只看 B 的策略。
func TestReplayIgnoresAmbiguityOfUninvolvedSubjects(t *testing.T) {
	repo := openStore(t)
	client := &fakeClient{marketType: "spot", ambiguous: map[int]bool{4: true}}
	job := startReplay(t, repo, "p1", poolDSL, 6)
	(&Runner{Store: repo, Client: client, ChunkBars: 10}).Execute(context.Background(), job)
	if done, _ := repo.GetReplay(context.Background(), "p1"); done.Status != store.ReplaySucceeded {
		t.Fatalf("回放应完成：%+v", done)
	}
	for _, bar := range barsOf(t, repo, "p1") {
		if bar.Status != "ok" {
			t.Fatalf("无关标的的歧义不应让本期跳过：%+v", bar)
		}
	}
}

// 取消后读取又失败：任务保持 cancelled，并保留截至取消时已算出的部分指标。
func TestReplayKeepsPartialMetricsWhenReadFailsAfterCancel(t *testing.T) {
	repo := openStore(t)
	client := &fakeClient{marketType: "spot"}
	calls := 0
	client.failQuery = func(upstream.Query) error {
		calls++
		if calls == 3 {
			if err := repo.CancelReplay(context.Background(), "p1", origin); err != nil {
				t.Fatal(err)
			}
			return errors.New("连接中断")
		}
		return nil
	}
	job := startReplay(t, repo, "p1", replayDSL, 9)
	(&Runner{Store: repo, Client: client, ChunkBars: 3}).Execute(context.Background(), job)
	cancelled, _ := repo.GetReplay(context.Background(), "p1")
	if cancelled.Status != store.ReplayCancelled {
		t.Fatalf("取消后状态应为 cancelled：%+v", cancelled)
	}
	var metrics sim.Metrics
	written := len(barsOf(t, repo, "p1"))
	if err := json.Unmarshal(cancelled.MetricsJSON, &metrics); err != nil || written == 0 || metrics.Bars != written {
		t.Fatalf("应保留取消前的部分指标：bars=%d written=%d err=%v", metrics.Bars, written, err)
	}
}

// 发起时没有引用因子、排队期间引用的列变成了因子列，也算定义变化。
func TestFactorDriftComparesEmptyPin(t *testing.T) {
	if drift := factorDrift(map[string]string{}, map[string]string{"mom": "sha256:mom"}); drift == "" {
		t.Fatal("排队期间新引用的因子应视为变化")
	}
	if drift := factorDrift(map[string]string{}, map[string]string{}); drift != "" {
		t.Fatalf("都没有因子时不应报告变化：%s", drift)
	}
}

// 执行时索引统计暂时未知（Storage 刚重启或索引刚切换）：沿用提交时校验过的区间执行，不让排队的任务失败。
func TestReplayRunsWithUnknownCoverageAtExecution(t *testing.T) {
	repo := openStore(t)
	job := startReplay(t, repo, "p1", replayDSL, 4)
	(&Runner{Store: repo, Client: &fakeClient{marketType: "spot", unknownCoverage: true}, ChunkBars: 10}).Execute(context.Background(), job)
	done, _ := repo.GetReplay(context.Background(), "p1")
	if done.Status != store.ReplaySucceeded || len(barsOf(t, repo, "p1")) != 4 {
		t.Fatalf("覆盖范围暂时未知时应按保存的区间执行：%+v", done)
	}
}

// D1：终态写入遇到临时错误（数据库暂时只读）时要退避重试，恢复后任务落到终态，不能永久停在 running。
func TestReplayFinishRetriesTransientWriteErrors(t *testing.T) {
	repo := openStore(t)
	job := startReplay(t, repo, "p1", replayDSL, 4)
	if err := repo.DBForTest().Exec(`PRAGMA query_only = ON;`).Error; err != nil {
		t.Fatal(err)
	}
	restored := make(chan struct{})
	go func() {
		defer close(restored)
		time.Sleep(60 * time.Millisecond)
		if err := repo.DBForTest().Exec(`PRAGMA query_only = OFF;`).Error; err != nil {
			t.Error(err)
		}
	}()
	runner := &Runner{Store: repo, Client: &fakeClient{marketType: "spot", panicOnRows: true}, FinishRetryDelay: 20 * time.Millisecond}
	runner.Execute(context.Background(), job)
	<-restored
	failed, err := repo.GetReplay(context.Background(), "p1")
	if err != nil || failed.Status != store.ReplayFailed || !strings.Contains(failed.Error, "执行异常") {
		t.Fatalf("终态写入应在数据库恢复后成功：%+v err=%v", failed, err)
	}
}

// D2：年龄探针固定到主数据读到的修订号。两次读取之间同一代索引发生原地补算时，丢弃整段后连同主数据一起重读，
// 不能让主数据来自旧修订号、年龄集合来自新修订号。
func TestReplayAgeProbeSharesRevisionWithMainRead(t *testing.T) {
	repo := openStore(t)
	client := &fakeClient{marketType: "spot", bumpBeforeProbe: true}
	probeRevisions, mainRevisions := []uint64{}, []uint64{}
	client.onQuery = func(query upstream.Query) {
		if len(query.Columns) == 1 && query.Columns[0] == "close" {
			probeRevisions = append(probeRevisions, query.ExpectedRevision)
		} else {
			mainRevisions = append(mainRevisions, query.ExpectedRevision)
		}
	}
	aged := strings.Replace(replayDSL, "rules:", "universe:\n  min_age_bars: 3\nrules:", 1)
	job := startReplay(t, repo, "p1", aged, 4)
	(&Runner{Store: repo, Client: client, ChunkBars: 4}).Execute(context.Background(), job)
	if done, _ := repo.GetReplay(context.Background(), "p1"); done.Status != store.ReplaySucceeded {
		t.Fatalf("回放应完成：%+v", done)
	}
	if len(probeRevisions) == 0 {
		t.Fatal("应有年龄探针读取")
	}
	for _, revision := range probeRevisions {
		if revision == 0 {
			t.Fatalf("年龄探针必须固定修订号：%v", probeRevisions)
		}
	}
	// 修订号在第一次探针前升到 2：第一次主读取读到 1，探针固定 1 后被拒；整段重读，第二次主读取读到 2，探针固定 2。
	if len(mainRevisions) < 2 || probeRevisions[len(probeRevisions)-1] != 2 {
		t.Fatalf("应整段重读到新修订号：main=%v probe=%v", mainRevisions, probeRevisions)
	}
}

// D1：终态写入连续失败的次数超过任何固定重试次数后数据库才恢复，任务仍要落到终态。
func TestReplayFinishKeepsRetryingUntilDatabaseRecovers(t *testing.T) {
	repo := openStore(t)
	job := startReplay(t, repo, "p1", replayDSL, 4)
	if err := repo.DBForTest().Exec(`PRAGMA query_only = ON;`).Error; err != nil {
		t.Fatal(err)
	}
	restored := make(chan struct{})
	go func() {
		defer close(restored)
		time.Sleep(600 * time.Millisecond)
		if err := repo.DBForTest().Exec(`PRAGMA query_only = OFF;`).Error; err != nil {
			t.Error(err)
		}
	}()
	runner := &Runner{Store: repo, Client: &fakeClient{marketType: "spot", panicOnRows: true}, FinishRetryDelay: 5 * time.Millisecond}
	runner.Execute(context.Background(), job)
	<-restored
	failed, err := repo.GetReplay(context.Background(), "p1")
	if err != nil || failed.Status != store.ReplayFailed {
		t.Fatalf("数据库恢复后终态应落库：%+v err=%v", failed, err)
	}
}

// 进程退出（ctx 结束）时终态重试停止，任务保持 running，留给下次启动标记为 interrupted。
func TestReplayFinishStopsRetryingWhenContextEnds(t *testing.T) {
	repo := openStore(t)
	job := startReplay(t, repo, "p1", replayDSL, 4)
	if err := repo.DBForTest().Exec(`PRAGMA query_only = ON;`).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.DBForTest().Exec(`PRAGMA query_only = OFF;`).Error })
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	runner := &Runner{Store: repo, Client: &fakeClient{marketType: "spot"}, FinishRetryDelay: 5 * time.Millisecond}
	finished := make(chan error, 1)
	go func() { finished <- runner.finish(ctx, job.ReplayID, store.ReplaySucceeded, nil, "") }()
	select {
	case err := <-finished:
		if err == nil {
			t.Fatal("数据库只读时终态写入不应成功")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ctx 结束后终态重试应停止")
	}
}

// 设计 4.5 / 计划 D：同一份数据、同一周期，回放的目标必须与实时装配 + 同一引擎得到的目标逐字节一致。
func TestReplayTargetsMatchLiveAssembly(t *testing.T) {
	for name, dslYaml := range map[string]string{"当期因子": replayDSL, "bars[-1]": previousDSL} {
		t.Run(name, func(t *testing.T) {
			repo := openStore(t)
			client := &fakeClient{marketType: "spot"}
			job := startReplay(t, repo, "p1", dslYaml, 10)
			(&Runner{Store: repo, Client: client, ChunkBars: 4, InitialEquity: 100}).Execute(context.Background(), job)
			if done, _ := repo.GetReplay(context.Background(), "p1"); done.Status != store.ReplaySucceeded {
				t.Fatalf("回放应完成：%+v", done)
			}
			strategy, err := dsl.Parse([]byte(dslYaml))
			if err != nil {
				t.Fatal(err)
			}
			resolved, program, err := input.Resolve(context.Background(), client, "crypto", []string{"ftask_a"}, strategy)
			if err != nil {
				t.Fatal(err)
			}
			compared := 0
			for _, replayed := range barsOf(t, repo, "p1") {
				if replayed.Status != store.StatusOK {
					continue
				}
				boundary, err := period.FromBarEnd(resolved.Calendar, resolved.Bar, replayed.BarEndTime)
				if err != nil {
					t.Fatal(err)
				}
				loaded, err := (input.Loader{Client: client}).LoadBar(context.Background(), "crypto", resolved, program, input.Bar{BarStart: boundary.StorageStart, EventUniverse: map[string][]string{resolved.Market.Select: []string{"A", "B"}}})
				if err != nil {
					t.Fatalf("实时装配 %v 失败：%v", replayed.BarEndTime, err)
				}
				decision, err := engine.Evaluate(program, loaded.Frame, engine.State{})
				if err != nil || decision.Status != engine.StatusOK {
					t.Fatalf("实时求值 %v：status=%s err=%v", replayed.BarEndTime, decision.Status, err)
				}
				_, live, err := trigger.EncodeTargets(decision.Targets)
				if err != nil {
					t.Fatal(err)
				}
				if string(live) != string(replayed.TargetsJSON) {
					t.Fatalf("%v 的目标不一致：实时 %s，回放 %s", replayed.BarEndTime, live, replayed.TargetsJSON)
				}
				compared++
			}
			if compared == 0 {
				t.Fatal("没有可比较的 ok 周期")
			}
		})
	}
}

// 输出精度规范：回放写入的逐期金额/占比与持仓数量最多 8 位小数（单位初始权益下的小额手续费/滑点不被抹成 0），
// 汇总比率类指标与 Margin（bps）最多 4 位小数；内部账本仍用全精度（见 TestReplayRunsEndToEnd）。
func TestReplayOutputsFollowPrecisionRules(t *testing.T) {
	repo := openStore(t)
	job := startReplay(t, repo, "p1", replayDSL, 10)
	(&Runner{Store: repo, Client: &fakeClient{marketType: "spot"}, ChunkBars: 4, InitialEquity: 100}).Execute(context.Background(), job)
	done, err := repo.GetReplay(context.Background(), "p1")
	if err != nil || done.Status != store.ReplaySucceeded {
		t.Fatalf("回放应完成：%+v err=%v", done, err)
	}
	places := func(label string, value float64, max int) {
		t.Helper()
		text := strconv.FormatFloat(value, 'f', -1, 64)
		if i := strings.IndexByte(text, '.'); i >= 0 && len(text)-i-1 > max {
			t.Errorf("%s 的小数位超过 %d 位：%s", label, max, text)
		}
	}
	var metrics sim.Metrics
	if err := json.Unmarshal(done.MetricsJSON, &metrics); err != nil {
		t.Fatal(err)
	}
	for label, value := range map[string]float64{"initial": metrics.InitialEquity, "final": metrics.FinalEquity, "total_return": metrics.TotalReturn, "turnover": metrics.AverageTurnover, "traded": metrics.TotalTraded, "fee": metrics.TotalFee} {
		places("指标(8位) "+label, value, 8)
	}
	for label, value := range map[string]float64{"drawdown": metrics.MaxDrawdown, "holdings": metrics.AverageHoldings} {
		places("指标(4位) "+label, value, 4)
	}
	if metrics.GrossMarginBps != nil {
		places("指标(4位) gross_margin_bps", *metrics.GrossMarginBps, 4)
	}
	if metrics.NetMarginBps != nil {
		places("指标(4位) net_margin_bps", *metrics.NetMarginBps, 4)
	}
	for _, bar := range barsOf(t, repo, "p1") {
		places("equity", bar.Equity, 8)
		places("return", bar.Return, 8)
		places("turnover", bar.Turnover, 8)
		places("fee", bar.Fee, 8)
		var snapshot struct {
			Cash      float64 `json:"cash"`
			Positions map[string]struct {
				Quantity float64 `json:"quantity"`
				Value    float64 `json:"value"`
			} `json:"positions"`
		}
		if err := json.Unmarshal(bar.PositionsJSON, &snapshot); err != nil {
			t.Fatal(err)
		}
		places("cash", snapshot.Cash, 8)
		for id, position := range snapshot.Positions {
			places(id+" quantity", position.Quantity, 8)
			places(id+" value", position.Value, 8)
		}
	}

	// 初始权益为 1、5 bps 手续费 + 2 bps 滑点的小额调仓，落库手续费与滑点不得因 4 位取整被抹成 0。
	smallRepo := openStore(t)
	smallDSL := `name: tiny_fee
rules:
  - id: r
    type: rank
    score: "mom"
    select: {top: 1}
    weight: {total: 0.02}
portfolio:
  max_missing: 1
`
	smallJob := startMarketReplay(t, smallRepo, &fakeClient{marketType: "spot"}, "p_small", smallDSL, 4, map[string]store.ReplayTask{"spot": spotTask}, 5, 0)
	smallJob.SlippageBps = 2
	(&Runner{Store: smallRepo, Client: &fakeClient{marketType: "spot"}, ChunkBars: 4, InitialEquity: 1}).Execute(context.Background(), smallJob)
	smallDone, err := smallRepo.GetReplay(context.Background(), "p_small")
	if err != nil || smallDone.Status != store.ReplaySucceeded {
		t.Fatalf("小额回放应完成：%+v err=%v", smallDone, err)
	}
	smallBars := barsOf(t, smallRepo, "p_small")
	if len(smallBars) == 0 || smallBars[0].Fee <= 0 {
		t.Fatalf("首根 2%% 成交 × 5bps 手续费（约 0.00001）落库后不得归零：%+v", smallBars)
	}
	var firstSummary struct {
		Ledger struct {
			Fee      float64 `json:"fee"`
			Slippage float64 `json:"slippage"`
		} `json:"ledger"`
	}
	if err := json.Unmarshal(smallBars[0].SummaryJSON, &firstSummary); err != nil {
		t.Fatal(err)
	}
	if firstSummary.Ledger.Fee <= 0 || firstSummary.Ledger.Slippage <= 0 {
		t.Fatalf("首根 summary_json 的微额费用与滑点（2%% × 2bps = 0.000004）落库后不得归零：%+v", firstSummary.Ledger)
	}
	var smallMetrics sim.Metrics
	if err := json.Unmarshal(smallDone.MetricsJSON, &smallMetrics); err != nil {
		t.Fatal(err)
	}
	if smallMetrics.TotalFee <= 0 || smallMetrics.TotalSlippage <= 0 || smallMetrics.GrossMarginBps == nil || smallMetrics.NetMarginBps == nil {
		t.Fatalf("小额回放应保留总手续费、总滑点与 Margin：%+v", smallMetrics)
	}
}

// 取消后的指标写入遇到临时错误要退避重试：任务已经是 cancelled，不会再被认领，启动恢复也只处理 running，
// 只记日志的话 metrics_json 会永久停留在 {}。
func TestReplayCancelledMetricsRetryUntilDatabaseRecovers(t *testing.T) {
	repo := openStore(t)
	startReplay(t, repo, "p1", replayDSL, 4)
	if err := repo.CancelReplay(context.Background(), "p1", origin); err != nil {
		t.Fatal(err)
	}
	if err := repo.DBForTest().Exec(`PRAGMA query_only = ON;`).Error; err != nil {
		t.Fatal(err)
	}
	restored := make(chan struct{})
	go func() {
		defer close(restored)
		time.Sleep(300 * time.Millisecond)
		if err := repo.DBForTest().Exec(`PRAGMA query_only = OFF;`).Error; err != nil {
			t.Error(err)
		}
	}()
	runner := &Runner{Store: repo, FinishRetryDelay: 5 * time.Millisecond}
	if err := runner.recordCancelledMetrics(context.Background(), "p1", []byte(`{"bars":3}`)); err != nil {
		t.Fatalf("数据库恢复后应写入成功：%v", err)
	}
	<-restored
	cancelled, err := repo.GetReplay(context.Background(), "p1")
	if err != nil || cancelled.Status != store.ReplayCancelled || !strings.Contains(string(cancelled.MetricsJSON), `"bars":3`) {
		t.Fatalf("取消前的指标应已保存：%+v err=%v", cancelled, err)
	}
}
