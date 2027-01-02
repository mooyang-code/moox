package localdata

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/modules/factor/internal/memadmit"
	"github.com/mooyang-code/moox/modules/factor/internal/periodclock"
	"github.com/mooyang-code/moox/modules/factor/internal/pipeline"
	"github.com/mooyang-code/moox/modules/factor/internal/seriesstore"
	"github.com/mooyang-code/moox/modules/factor/internal/storageio"
	"github.com/stretchr/testify/require"
)

var t0 = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)

func at(m int) time.Time { return t0.Add(time.Duration(m) * time.Minute) }

type bar struct {
	at            time.Time
	close, volume float64
	// tag 是行的 series_tag：测试一般用 plainTag，改 tag 的测试用 putTag 写另一个 tag。
	tag string
}

// fakeStorage 是内存里的 Storage：保存行、变更日志与列定义，同时充当管线写结果的 Store。
type fakeStorage struct {
	mu      sync.Mutex
	rows    map[string][]bar
	changes []storageio.Change
	results map[string]storageio.ResultRow
	markers []storageio.PeriodMarker
	// retention 是源数据集的保留期（如 "8d"）；空表示 forever。
	retention string
	// readErr 不为空时 ReadWindow 一律失败。
	readErr error
	// earliestCalls 是 EarliestPeriod 被调用的次数（覆盖检查查首根的次数）。
	earliestCalls int
}

func newFakeStorage() *fakeStorage {
	return &fakeStorage{rows: map[string][]bar{}, results: map[string]storageio.ResultRow{}}
}

// plainTag 是只有一个 series_tag 的测试数据集用的 tag（Storage 不接受空 tag）。
const plainTag = "venue:binance"

func (f *fakeStorage) put(subject string, base float64, minutes ...int) {
	f.putTag(subject, plainTag, base, minutes...)
}

func (f *fakeStorage) putTag(subject, tag string, base float64, minutes ...int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	lo, hi := at(minutes[0]), at(minutes[0])
	for _, m := range minutes {
		b := bar{at: at(m), close: base + float64(m), volume: 10, tag: tag}
		replaced := false
		for i, r := range f.rows[subject] {
			if r.at.Equal(b.at) && r.tag == tag {
				f.rows[subject][i], replaced = b, true
			}
		}
		if !replaced {
			f.rows[subject] = append(f.rows[subject], b)
		}
		if b.at.Before(lo) {
			lo = b.at
		}
		if b.at.After(hi) {
			hi = b.at
		}
	}
	f.changes = append(f.changes, storageio.Change{Sequence: uint64(len(f.changes)) + 1, DatasetID: "spot",
		Ranges: []storageio.ChangeRange{{Subject: subject, Freq: "1m", Start: lo, End: hi}}})
}

func (f *fakeStorage) ListColumns(context.Context, string, string) ([]storageio.ColumnInfo, error) {
	return []storageio.ColumnInfo{
		{ColumnName: "close", ValueType: storageio.ColumnTypeDouble},
		{ColumnName: "volume", ValueType: storageio.ColumnTypeDouble},
	}, nil
}

// GetDataset 返回源数据集信息；retention 为空时按 forever（保留期不限制）。
func (f *fakeStorage) GetDataset(context.Context, string, string) (storageio.DatasetInfo, error) {
	retention := f.retention
	if retention == "" {
		retention = "forever"
	}
	return storageio.DatasetInfo{Retention: retention, Attributes: map[string]string{}}, nil
}

func (f *fakeStorage) ReadWindow(_ context.Context, req storageio.ReadRequest) (map[string]*storageio.Frame, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return nil, f.readErr
	}
	out := map[string]*storageio.Frame{}
	for _, subject := range req.Subjects {
		frame := &storageio.Frame{SubjectID: subject, Columns: append([]string{"data_time", "series_tag"}, req.Columns...)}
		rows := append([]bar(nil), f.rows[subject]...)
		sort.Slice(rows, func(i, j int) bool {
			if !rows[i].at.Equal(rows[j].at) {
				return rows[i].at.Before(rows[j].at)
			}
			return rows[i].tag < rows[j].tag
		})
		for _, r := range rows {
			if r.at.Before(req.Start) || !r.at.Before(req.End) {
				continue
			}
			row := []any{r.at, r.tag}
			for _, c := range req.Columns {
				if c == "close" {
					row = append(row, r.close)
				} else {
					row = append(row, r.volume)
				}
			}
			frame.Rows = append(frame.Rows, row)
		}
		out[subject] = frame
	}
	return out, nil
}

func (f *fakeStorage) ReadDatasetChanges(_ context.Context, _, _ string, cursor *storageio.ChangeCursor, fromHead bool, _ int) (storageio.Changes, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	head := storageio.ChangeCursor{StoreID: "s1", Sequence: uint64(len(f.changes))}
	if fromHead {
		return storageio.Changes{Next: head}, nil
	}
	if cursor.StoreID != "s1" {
		return storageio.Changes{Gap: true, Next: head}, nil
	}
	out := storageio.Changes{Next: *cursor}
	for _, c := range f.changes {
		if c.Sequence > cursor.Sequence {
			out.Changes = append(out.Changes, c)
			out.Next.Sequence = c.Sequence
		}
	}
	return out, nil
}

func (f *fakeStorage) EarliestPeriod(_ context.Context, _, _, _ string, subjects, _ []string) (time.Time, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.earliestCalls++
	var best time.Time
	for _, s := range subjects {
		for _, r := range f.rows[s] {
			if best.IsZero() || r.at.Before(best) {
				best = r.at
			}
		}
	}
	return best, !best.IsZero(), nil
}

func (f *fakeStorage) DatasetColumns(context.Context, string, string) ([]string, error) {
	return []string{"close", "volume"}, nil
}
func (f *fakeStorage) WriteRows(_ context.Context, _, _ string, rows []storageio.ResultRow) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range rows {
		key := r.SubjectID + r.DataTime.Format(time.RFC3339) + r.SeriesTag
		// 与 UpsertFields 一致：只更新请求带的字段，没带的字段保留已有的值。
		if old, ok := f.results[key]; ok {
			merged := make(map[string]any, len(old.Fields)+len(r.Fields))
			for name, value := range old.Fields {
				merged[name] = value
			}
			for name, value := range r.Fields {
				merged[name] = value
			}
			r.Fields = merged
		}
		f.results[key] = r
	}
	return nil
}
func (f *fakeStorage) ReportComputed(_ context.Context, m storageio.PeriodMarker) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.markers = append(f.markers, m)
	return nil
}
func (f *fakeStorage) ComputedExists(context.Context, string, string, int64) (bool, error) {
	return false, nil
}

type fixture struct {
	st     *fakeStorage
	data   *Data
	runner *pipeline.Runner
	set    domain.EngineTask
	now    time.Time
}

func newFixture(t *testing.T, factors ...domain.FactorDef) *fixture {
	t.Helper()
	store, err := seriesstore.Open(seriesstore.Options{Dir: t.TempDir(), BlockCacheBytes: 8 << 20, DisableSync: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	st := newFakeStorage()
	fx := &fixture{st: st, now: at(10)}
	fx.data = New(Config{Store: store, Storage: st, Admit: memadmit.New(0), Workers: 2, BatchSubjects: 2, Now: func() time.Time { return fx.now }})
	fx.runner = pipeline.NewRunner(st, fx.data, periodclock.Continuous{}, pipeline.Config{ComputeWorkers: 1})
	fx.set = domain.EngineTask{
		Task: domain.FactorTask{TaskID: "set1", SpaceID: "crypto", SourceDatasetID: "spot", Freq: "1m",
			ResultDatasetID: "factor_spot", Status: domain.TaskStatusEnabled},
		Members: domain.AsMembers(factors...),
	}
	return fx
}

func (fx *fixture) live(t *testing.T, target time.Time, subjects []string) pipeline.Outcome {
	t.Helper()
	plan, err := pipeline.BuildLivePlan(periodclock.Continuous{}, pipeline.LiveInput{
		Task: fx.set.Task, Members: fx.set.Members, PeriodTime: target, UniverseSubjects: subjects, CarryColumns: []string{"close", "volume"},
	})
	require.NoError(t, err)
	outcome, err := fx.runner.Run(context.Background(), plan)
	require.NoError(t, err)
	fx.data.Drain() // 热路径的写盘与计算并行，断言磁盘内容之前先等它落完
	return outcome
}

func mean3() domain.FactorDef {
	return domain.MustDefinition("mean", "mean", "output: ts_mean(close, 3)\n")
}

// meanN 返回回看为 n 根的因子：窗口长度取成员的最大回看，测试要多大的窗口就给多长的回看。
func meanN(n int) domain.FactorDef {
	return domain.MustDefinition("mean", "mean", fmt.Sprintf("output: ts_mean(close, %d)\n", n))
}

func (fx *fixture) result(subject string, m int) storageio.ResultRow {
	fx.st.mu.Lock()
	defer fx.st.mu.Unlock()
	return fx.st.results[subject+at(m).Format(time.RFC3339)+plainTag]
}

type sink struct {
	mu      sync.Mutex
	entries []pipeline.GapEntry
}

func (s *sink) RecordGaps(_ context.Context, e []pipeline.GapEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, e...)
	return nil
}

func mean5() domain.FactorDef {
	return domain.MustDefinition("mean5", "mean5", "output: ts_mean(close, 5)\n")
}

func isFilled() domain.FactorDef {
	return domain.MustDefinition("isf", "isf", "output: is_filled + 0\n")
}

// 窗口载入完成之前：实时周期不算、标的按预热处理；Prepare 之后补齐本地并载入窗口，之后每期只拉增量。
func TestLivePeriodsWarmThenIncrementalSync(t *testing.T) {
	fx := newFixture(t, mean3())
	subjects := []string{"BTC", "ETH"}
	for _, s := range subjects {
		fx.st.put(s, 100, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9)
	}

	outcome := fx.live(t, at(9), subjects)
	require.Equal(t, 2, outcome.Warming, "还没有预载：整个任务预热中")
	require.Empty(t, fx.data.WindowStatuses())

	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, subjects))
	status := fx.data.WindowStatuses()
	require.Len(t, status, 1)
	require.Equal(t, pipeline.WarmupStatus{TaskID: "set1", State: pipeline.WarmupReady, WarmSubjects: 2, ExpectedSubjects: 2}, status[0])
	// 本地只拉了回看窗口（3 根），不是全部历史。
	b, ok, err := fx.data.Store().Bounds(seriesstore.Source{SpaceID: "crypto", DatasetID: "spot", Freq: "1m"}, "BTC")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, at(7), b.Earliest)
	require.Equal(t, at(9), b.Latest)

	outcome = fx.live(t, at(9), subjects)
	require.Equal(t, "complete", outcome.Status)
	require.Equal(t, 0, outcome.Warming)
	require.InDelta(t, (107+108+109)/3.0, fx.result("BTC", 9).Fields["mean"], 1e-9)
	require.InDelta(t, 109.0, fx.result("BTC", 9).Fields["close"], 1e-9, "携带列从本地行写出")

	// 下一期：Storage 来了新的一根，同步只拉增量，窗口追加。
	for _, s := range subjects {
		fx.st.put(s, 100, 10)
	}
	outcome = fx.live(t, at(10), subjects)
	require.Equal(t, "complete", outcome.Status)
	require.InDelta(t, (108+109+110)/3.0, fx.result("ETH", 10).Fields["mean"], 1e-9)
	b, _, _ = fx.data.Store().Bounds(seriesstore.Source{SpaceID: "crypto", DatasetID: "spot", Freq: "1m"}, "ETH")
	require.Equal(t, at(10), b.Latest)
}

// 目标周期的数据还没到：该标的本期按失败处理并记入缺口日志，其他标的照常；数据补上之后下一期自然追平。
func TestLiveSubjectWithoutTargetBarFailsAndRecordsGapLog(t *testing.T) {
	fx := newFixture(t, mean3())
	gapLog := &sink{}
	fx.runner = pipeline.NewRunner(fx.st, fx.data, periodclock.Continuous{}, pipeline.Config{ComputeWorkers: 1, GapSink: gapLog})
	subjects := []string{"BTC", "ETH"}
	for _, s := range subjects {
		fx.st.put(s, 100, 5, 6, 7, 8, 9)
	}
	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, subjects))

	fx.st.put("BTC", 100, 10) // ETH 的第 10 根还没到
	outcome := fx.live(t, at(10), subjects)
	require.Equal(t, "degraded", outcome.Status)
	require.Equal(t, []string{"ETH"}, outcome.FailedSubjects)
	require.NotZero(t, fx.result("BTC", 10).Fields["mean"])
	require.Len(t, gapLog.entries, 1)
	require.Equal(t, "ETH", gapLog.entries[0].Subject)
	require.Equal(t, pipeline.SkipReasonUpstream, gapLog.entries[0].Reason)

	// 第 11 根两个标的都到了：ETH 缺的第 10 根按规则填充，本期正常。
	for _, s := range subjects {
		fx.st.put(s, 100, 11)
	}
	outcome = fx.live(t, at(11), subjects)
	require.Equal(t, "complete", outcome.Status)
	require.InDelta(t, (109+109+111)/3.0, fx.result("ETH", 11).Fields["mean"], 1e-9, "t10 被填充成上一期 close")
}

// 交易所缺的周期写成缺失行并带标记：因子默认把填充值当正常值，用 is_filled 可以区分。
func TestFilledRowsAreMarkedAndUsableInFactors(t *testing.T) {
	fx := newFixture(t, mean3(), isFilled())
	subjects := []string{"BTC"}
	fx.st.put("BTC", 100, 5, 6, 7, 8, 9, 11) // 缺第 10 根，之后的第 11 根到了
	fx.now = at(10)
	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, subjects))
	// Prepare 只拉到最新已收盘的一根（第 9 根）；第 11 根在实时周期里补进来，t10 被填充。
	outcome := fx.live(t, at(11), subjects)
	require.Equal(t, "complete", outcome.Status)
	require.InDelta(t, (109+109+111)/3.0, fx.result("BTC", 11).Fields["mean"], 1e-9)
	require.Equal(t, 0.0, fx.result("BTC", 11).Fields["isf"])

	plan := pipeline.Plan{Mode: pipeline.ModeRecalc, Task: fx.set.Task, Members: fx.set.Members, TargetStart: at(10), TargetEnd: at(11),
		Expected: subjects, Available: subjects, CarryColumns: []string{"close", "volume"}, WriteCarry: true}
	_, err := fx.runner.Run(context.Background(), plan)
	require.NoError(t, err)
	require.Equal(t, 1.0, fx.result("BTC", 10).Fields["isf"], "填充行的 is_filled 为 1")
	require.InDelta(t, 109.0, fx.result("BTC", 10).Fields["close"], 1e-9, "close 取上一期 close")
	require.InDelta(t, 0.0, fx.result("BTC", 10).Fields["volume"], 1e-9, "量类字段填 0")
}

// 补算只读本地存储，不碰 Storage：回看窗口完整的周期正常算出。
func TestRecalcReadsLocalStoreOnly(t *testing.T) {
	fx := newFixture(t, mean5())
	subjects := []string{"BTC"}
	fx.st.put("BTC", 100, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9)
	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, subjects))

	fx.st.mu.Lock()
	fx.st.rows = map[string][]bar{} // Storage 里的数据没了：补算仍然能算（读本地）
	fx.st.mu.Unlock()
	plan := pipeline.Plan{Mode: pipeline.ModeRecalc, Task: fx.set.Task, Members: fx.set.Members, TargetStart: at(9), TargetEnd: at(10),
		Expected: subjects, Available: subjects, CarryColumns: []string{"close", "volume"}, WriteCarry: true}
	outcome, err := fx.runner.Run(context.Background(), plan)
	require.NoError(t, err)
	require.Equal(t, "complete", outcome.Status)
	require.InDelta(t, 107.0, fx.result("BTC", 9).Fields["mean5"], 1e-9)

	// 本地没有的标的：失败，不去 Storage 补。
	plan.Expected, plan.Available = []string{"BTC", "SOL"}, []string{"BTC", "SOL"}
	outcome, err = fx.runner.Run(context.Background(), plan)
	require.NoError(t, err)
	require.Equal(t, []string{"SOL"}, outcome.FailedSubjects)
}

// Storage 修正了历史数据：Follow 整段替换本地并重新载入窗口，同时记下失效重算待办；内容相同的变更不重复记。
func TestFollowAppliesCorrectionAndRecordsPending(t *testing.T) {
	fx := newFixture(t, mean3())
	subjects := []string{"BTC"}
	fx.st.put("BTC", 100, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9)
	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, subjects))
	src := seriesstore.Source{SpaceID: "crypto", DatasetID: "spot", Freq: "1m"}

	fx.st.put("BTC", 500, 8) // 历史修正
	res, err := fx.data.Follow(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, res.Changed)
	require.Empty(t, res.Gapped)
	pending, err := fx.data.Store().Pending(src)
	require.NoError(t, err)
	require.Equal(t, []seriesstore.PendingSpan{{Subject: "BTC", From: at(8), To: at(9), Reason: "storage_change"}}, pending)

	// 窗口已经是修正后的值：下一期用它计算（t9 的均值含修正后的 t8=508）。
	fx.st.put("BTC", 100, 10)
	outcome := fx.live(t, at(10), subjects)
	require.Equal(t, "complete", outcome.Status)
	require.InDelta(t, (508+109+110)/3.0, fx.result("BTC", 10).Fields["mean"], 1e-9)

	// 同样内容再被写一次：不改变本地、不新增待办。
	require.NoError(t, fx.data.Store().ClearPending(src, pending))
	fx.st.put("BTC", 100, 10)
	res, err = fx.data.Follow(context.Background())
	require.NoError(t, err)
	require.Zero(t, res.Changed)
	pending, _ = fx.data.Store().Pending(src)
	require.Empty(t, pending)
}

// 变更日志断档：Prepare 把数据源判为未就绪并给出明确错误，实时周期继续按预热处理；对账之后恢复。
func TestChangeGapBlocksSourceUntilReconciled(t *testing.T) {
	fx := newFixture(t, mean3())
	subjects := []string{"BTC"}
	fx.st.put("BTC", 100, 5, 6, 7, 8, 9)
	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, subjects))
	src := seriesstore.Source{SpaceID: "crypto", DatasetID: "spot", Freq: "1m"}

	// 位点的存储身份对不上（Storage 重建）。
	require.NoError(t, fx.data.Store().SetSyncCursor(src, []byte("other-store\x005")))
	require.ErrorIs(t, fx.data.Prepare(context.Background(), fx.set, subjects), ErrChangeGap)
	require.ErrorIs(t, fx.data.Blocked(src), ErrChangeGap)
	require.Equal(t, pipeline.WarmupWarming, fx.data.WindowStatuses()[0].State)
	outcome := fx.live(t, at(9), subjects)
	require.Equal(t, 1, outcome.Warming)

	// Follow 也报告断档。
	res, err := fx.data.Follow(context.Background())
	require.NoError(t, err)
	require.Equal(t, []seriesstore.Source{src}, res.Gapped)

	// 对账：重建基线，窗口重新载入，数据源恢复就绪。
	summary, err := fx.data.Reconcile(context.Background(), src, nil, nil)
	require.NoError(t, err)
	require.Equal(t, 1, summary.Subjects)
	require.NoError(t, fx.data.Blocked(src))
	require.Equal(t, pipeline.WarmupReady, fx.data.WindowStatuses()[0].State)
	outcome = fx.live(t, at(9), subjects)
	require.Equal(t, 0, outcome.Warming)
}

// 窗口内存超出 window.max_memory：拒绝启用并给出明确原因。
func TestPrepareRejectsWindowOverMemoryLimit(t *testing.T) {
	fx := newFixture(t, mean3())
	fx.data.cfg.WindowMax = 100
	fx.st.put("BTC", 100, 7, 8, 9)
	err := fx.data.Prepare(context.Background(), fx.set, []string{"BTC"})
	require.ErrorContains(t, err, "window.max_memory")
	require.Equal(t, pipeline.WarmupWarming, fx.data.WindowStatuses()[0].State, "没有就绪")
}

// 同一数据源上新加的任务回看更长、把窗口拉长后超出 window.max_memory：只拒绝这个任务，原来的任务照常计算。
func TestLongerTaskOverMemoryLimitDoesNotStallOthers(t *testing.T) {
	fx := newFixture(t, mean3())
	fx.st.put("BTC", 100, minutesBetween(0, 10)...)
	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, []string{"BTC"}))
	src := seriesstore.Source{SpaceID: "crypto", DatasetID: "spot", Freq: "1m"}
	require.Equal(t, "complete", fx.live(t, at(9), []string{"BTC"}).Status)

	// 窗口上限只够 3 根的窗口：回看 8 根的新任务超限。
	fx.data.cfg.WindowMax = fx.data.windowBytesExcept(seriesstore.Source{}) + 1
	long := fx.set
	long.Task.TaskID = "ftask_long"
	long.Members = domain.AsMembers(meanN(8))
	require.ErrorContains(t, fx.data.Prepare(context.Background(), long, []string{"BTC"}), "window.max_memory")

	require.NoError(t, fx.data.Blocked(src), "原来的任务的数据源仍然就绪")
	require.Equal(t, 3, fx.data.st(src).win.Load().Lookback(), "窗口没有被拉长")
	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, []string{"BTC"}), "被拒绝的任务已撤掉登记，原来的任务重新准备不受它影响")
}

// 导入写本地：数据源已准备好时窗口随之更新。
func TestWriteLocalReloadsWindow(t *testing.T) {
	fx := newFixture(t, mean3())
	fx.st.put("BTC", 100, 7, 8, 9)
	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, []string{"BTC"}))
	src := seriesstore.Source{SpaceID: "crypto", DatasetID: "spot", Freq: "1m"}
	fields, _, _ := fx.data.Store().Schema(src)

	rows := seriesstore.NewColumns(fields, 1)
	rows.AppendRow(at(8), plainTag, false, seriesstore.Float(900), seriesstore.Float(10))
	_, err := fx.data.WriteLocal(context.Background(), src, []seriesstore.SubjectWrite{{Subject: "BTC", From: at(8), To: at(9), Rows: rows}}, seriesstore.WriteOptions{FillGaps: true})
	require.NoError(t, err)
	fx.st.put("BTC", 100, 10)
	// 窗口里 t8 已经是导入的值（本地写入的是 close 与 volume，Storage 上的 t8 不同也不会被覆盖，除非有变更日志）。
	view := fx.data.st(src).win.Load().Acquire([]string{"BTC"}, at(9).Unix())
	idx, _ := view.FieldIndex("close")
	require.Equal(t, 900.0, view.Series("BTC")[0].Cols[idx][1])
}

// 追赶一个早于窗口最新一根的周期：窗口只保留到最新为止的回看根数，截止该周期的回看不全，要改读本地磁盘，
// 不能用不完整的窗口算出看似正常的值（mean3 在 t8 需要 t6、t7、t8）。
func TestLiveCatchUpOlderPeriodReadsDiskNotTruncatedWindow(t *testing.T) {
	fx := newFixture(t, mean3())
	subjects := []string{"BTC"}
	fx.st.put("BTC", 100, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10)
	fx.now = at(11)
	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, subjects))
	// 本地磁盘里有更早的历史（例如导入的），窗口里没有。
	src := seriesstore.Source{SpaceID: "crypto", DatasetID: "spot", Freq: "1m"}
	fields, ok, err := fx.data.Store().Schema(src)
	require.NoError(t, err)
	require.True(t, ok)
	hist := seriesstore.NewColumns(fields, 8)
	for m := 0; m < 8; m++ {
		values := make([]seriesstore.Value, len(fields))
		for i, f := range fields {
			values[i] = seriesstore.Float(100 + float64(m))
			if f.Name == "volume" {
				values[i] = seriesstore.Float(10)
			}
		}
		hist.AppendRow(at(m), plainTag, false, values...)
	}
	_, err = fx.data.Store().WriteRange(context.Background(), src, seriesstore.SubjectWrite{Subject: "BTC", From: at(0), To: at(8), Rows: hist}, seriesstore.WriteOptions{})
	require.NoError(t, err)

	outcome := fx.live(t, at(8), subjects)
	require.Equal(t, "complete", outcome.Status)
	require.InDelta(t, (106+107+108)/3.0, fx.result("BTC", 8).Fields["mean"], 1e-9)
}

// 回看变长后，本地不足的标的在 Prepare 时从 Storage 往前补齐（设计 5.2 启动加载，决定 24）；
// 新上市的标的（本地最早一根就是 Storage 首根）不需要补，覆盖检查也放行。
func TestPrepareBackfillsShortSubjectsAndCoverageAllowsNewListings(t *testing.T) {
	fx := newFixture(t, mean3())
	subjects := []string{"BTC", "NEW"}
	fx.st.put("BTC", 100, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9)
	fx.st.put("NEW", 100, 7, 8, 9)
	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, subjects))
	src := seriesstore.Source{SpaceID: "crypto", DatasetID: "spot", Freq: "1m"}
	short, err := fx.data.Coverage(context.Background(), src)
	require.NoError(t, err)
	require.Empty(t, short, "回看 3 根，本地各有 3 根")

	fx.set.Members = domain.AsMembers(mean5()) // 回看变长，本地原来只有 3 根
	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, subjects))
	short, err = fx.data.Coverage(context.Background(), src)
	require.NoError(t, err)
	require.Empty(t, short, "BTC 已从 Storage 补到 5 根，NEW 是新上市")
	b, ok, err := fx.data.Store().Bounds(src, "BTC")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, at(5), b.Earliest, "往前补到 5 根")
	n, ok, err := fx.data.Store().Bounds(src, "NEW")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, at(7), n.Earliest, "新上市的标的 Storage 里也只有这些，没有可补的")
}

// 窗口回看超过数据集保留期能容纳的根数时，Storage 的首根可能是被保留期截断的，新上市豁免不成立（设计 6.2）：
// 根数不足直接判不足，不再逐个标的查 Storage 首根（结果反正用不上）。
func TestCoverageDoesNotExemptWhenLookbackExceedsRetention(t *testing.T) {
	fx := newFixture(t, mean3())
	fx.st.retention = "1h" // 1m 频率下只能容纳 60 根
	fx.set.Members = domain.AsMembers(meanN(100))
	fx.st.put("NEW", 100, 7, 8, 9)
	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, []string{"NEW"}))
	src := seriesstore.Source{SpaceID: "crypto", DatasetID: "spot", Freq: "1m"}
	// 预载自己也会查首根（往前补历史），只数覆盖检查查的次数。
	prepared := fx.st.earliestCalls
	for range 2 {
		short, err := fx.data.Coverage(context.Background(), src)
		require.NoError(t, err)
		require.Len(t, short, 1, "N=100 超过保留期容量 60 根，不能把不足 N 根当作新上市")
		require.Equal(t, 100, short[0].Want)
	}
	require.Equal(t, prepared, fx.st.earliestCalls, "豁免没开时不查 Storage 首根")

	// 保留期放宽到能容纳 N 之后豁免成立：查一次首根确认是新上市，之后走缓存。
	fx.st.retention = "7d"
	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, []string{"NEW"}))
	prepared = fx.st.earliestCalls
	short, err := fx.data.Coverage(context.Background(), src)
	require.NoError(t, err)
	require.Empty(t, short)
	require.Equal(t, prepared+1, fx.st.earliestCalls)
	short, err = fx.data.Coverage(context.Background(), src)
	require.NoError(t, err)
	require.Empty(t, short)
	require.Equal(t, prepared+1, fx.st.earliestCalls, "已确认的新上市标的不再重复查首根")
}

// 强制补采把比本地最新一根更晚的周期写进了 Storage（不发实时事件）：补算只读本地，不先拉一次就读不到这些周期。
// CatchUp 把本地拉到补算区间的终点（不超过最新已收盘的一根），并同时反映到内存窗口。
func TestCatchUpPullsNewerBarsForRecalcAndKeepsWindowInSync(t *testing.T) {
	fx := newFixture(t, mean5())
	subjects := []string{"BTC"}
	fx.st.put("BTC", 100, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9)
	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, subjects))

	// Storage 里多了第 10、11、12 根；现在是第 12 根收盘之后。
	fx.st.put("BTC", 100, 10, 11, 12)
	fx.now = at(13)
	recalc := func(m int) pipeline.Outcome {
		plan := pipeline.Plan{Mode: pipeline.ModeRecalc, Task: fx.set.Task, Members: fx.set.Members, TargetStart: at(m), TargetEnd: at(m + 1),
			Expected: subjects, Available: subjects, CarryColumns: []string{"close", "volume"}, WriteCarry: true}
		outcome, err := fx.runner.Run(context.Background(), plan)
		require.NoError(t, err)
		return outcome
	}
	// 不拉：本地没有第 10 根，补算写不出这一期。
	require.Zero(t, recalc(10).RowsWritten)

	// 拉到补算区间的终点（第 11 根的起点，不含）：只多出第 10 根。
	pulled, err := fx.data.CatchUp(context.Background(), fx.set, subjects, at(11))
	require.NoError(t, err)
	require.Equal(t, 1, pulled)
	require.Equal(t, 1, recalc(10).RowsWritten)
	require.InDelta(t, 108.0, fx.result("BTC", 10).Fields["mean5"], 1e-9)
	require.Zero(t, recalc(11).RowsWritten, "终点之后的周期不拉")

	// 终点晚于现在时只拉到最新已收盘的一根；已经拉过的不重复写。
	pulled, err = fx.data.CatchUp(context.Background(), fx.set, nil, at(100))
	require.NoError(t, err)
	require.Equal(t, 1, pulled)
	require.Equal(t, 1, recalc(12).RowsWritten)
	pulled, err = fx.data.CatchUp(context.Background(), fx.set, subjects, at(100))
	require.NoError(t, err)
	require.Zero(t, pulled)

	// 窗口与本地存储一致：下一期实时计算用到了补算时拉进来的第 10～12 根，而且新的一根能直接追加进窗口（走热路径）。
	// 窗口没有跟上的话，这一根接不上窗口里的第 9 根，只能退回从磁盘重载。
	fx.st.put("BTC", 100, 13)
	fx.now = at(14)
	hotBefore := fx.data.hotWrites.Load()
	outcome := fx.live(t, at(13), subjects)
	require.Equal(t, "complete", outcome.Status)
	require.Equal(t, int64(1), fx.data.hotWrites.Load()-hotBefore, "窗口已经有第 10～12 根")
	require.InDelta(t, 111.0, fx.result("BTC", 13).Fields["mean5"], 1e-9)
}

// 数据源还没有准备过时 CatchUp 不拉：补算读不到没准备的数据源，而同步基线还没取，先写数据会漏掉之后的修正。
func TestCatchUpSkipsUnpreparedSource(t *testing.T) {
	fx := newFixture(t, mean5())
	fx.st.put("BTC", 100, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9)
	pulled, err := fx.data.CatchUp(context.Background(), fx.set, []string{"BTC"}, at(8))
	require.NoError(t, err)
	require.Zero(t, pulled)
	local, err := fx.data.Store().Subjects(seriesstore.Source{SpaceID: "crypto", DatasetID: "spot", Freq: "1m"})
	require.NoError(t, err)
	require.Empty(t, local)
}

// 终点晚于现在时只拉到最新已收盘的一根：还没收盘的那一根不进本地。
func TestCatchUpStopsAtTheLatestClosedBar(t *testing.T) {
	fx := newFixture(t, mean5())
	subjects := []string{"BTC"}
	fx.st.put("BTC", 100, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9)
	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, subjects))
	fx.st.put("BTC", 100, 10, 11)
	fx.now = at(11).Add(30 * time.Second) // 第 11 根还没收盘
	pulled, err := fx.data.CatchUp(context.Background(), fx.set, subjects, at(100))
	require.NoError(t, err)
	require.Equal(t, 1, pulled)
	require.Equal(t, at(10), fx.latest(t, "BTC"))
}

// 有标的从 Storage 读取失败时要报出来：否则补算照样写出 0 行、作业成功，而且没有任何日志。
func TestCatchUpReportsReadFailures(t *testing.T) {
	fx := newFixture(t, mean5())
	subjects := []string{"BTC"}
	fx.st.put("BTC", 100, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9)
	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, subjects))
	fx.st.put("BTC", 100, 10)
	fx.now = at(11)
	fx.st.mu.Lock()
	fx.st.readErr = errors.New("storage unavailable")
	fx.st.mu.Unlock()
	pulled, err := fx.data.CatchUp(context.Background(), fx.set, subjects, at(11))
	require.ErrorIs(t, err, storageio.ErrInfra)
	require.Zero(t, pulled)
	require.Equal(t, at(9), fx.latest(t, "BTC"))
}

// 只拉任务范围内的标的：任务收窄之后，本地还留着的其他标的不拉，也不会被加回窗口。
func TestCatchUpPullsOnlySubjectsInTheTask(t *testing.T) {
	fx := newFixture(t, mean5())
	for _, s := range []string{"BTC", "ETH"} {
		fx.st.put(s, 100, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9)
	}
	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, []string{"BTC", "ETH"}))
	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, []string{"BTC"}))
	for _, s := range []string{"BTC", "ETH"} {
		fx.st.put(s, 100, 10)
	}
	fx.now = at(11)
	pulled, err := fx.data.CatchUp(context.Background(), fx.set, nil, at(11))
	require.NoError(t, err)
	require.Equal(t, 1, pulled)
	require.Equal(t, at(10), fx.latest(t, "BTC"))
	require.Equal(t, at(9), fx.latest(t, "ETH"))
	// 显式给出的标的同样限定在任务范围内。
	pulled, err = fx.data.CatchUp(context.Background(), fx.set, []string{"ETH", "SOL"}, at(11))
	require.NoError(t, err)
	require.Zero(t, pulled)
}

// 第一次准备在取同步基线之前就失败（这里是窗口内存超限）：数据源已经登记，但本地没有数据、也没有同步位点。
// CatchUp 只拉本地已有数据的标的，所以这时什么都不拉，不会在没有基线的情况下把数据写进本地。
func TestCatchUpPullsNothingWhenFirstPrepareFailedBeforeBaseline(t *testing.T) {
	fx := newFixture(t, mean3())
	fx.data.cfg.WindowMax = 100
	fx.st.put("BTC", 100, 7, 8, 9)
	require.Error(t, fx.data.Prepare(context.Background(), fx.set, []string{"BTC"}))
	src := seriesstore.Source{SpaceID: "crypto", DatasetID: "spot", Freq: "1m"}
	pulled, err := fx.data.CatchUp(context.Background(), fx.set, []string{"BTC"}, at(10))
	require.NoError(t, err)
	require.Zero(t, pulled)
	local, err := fx.data.Store().Subjects(src)
	require.NoError(t, err)
	require.Empty(t, local)
	_, hasCursor, err := fx.data.Syncer().Cursor(src)
	require.NoError(t, err)
	require.False(t, hasCursor)
}

// 数据源锁被长操作（准备窗口、补本地历史）占着时，Blocked 不等锁：心跳与任务检查调用它，等锁会让引擎被判离线
// （2026-11-30 预载经公网补 5 万根历史，心跳等这把锁 20 多分钟）。
func TestBlockedDoesNotWaitForTheSourceLock(t *testing.T) {
	fx := newFixture(t, mean3())
	subjects := []string{"BTC"}
	fx.st.put("BTC", 100, 5, 6, 7, 8, 9)
	require.NoError(t, fx.data.Prepare(context.Background(), fx.set, subjects))
	src := seriesstore.Source{SpaceID: "crypto", DatasetID: "spot", Freq: "1m"}
	require.NoError(t, fx.data.Store().SetSyncCursor(src, []byte("other-store\x005")))
	require.ErrorIs(t, fx.data.Prepare(context.Background(), fx.set, subjects), ErrChangeGap)

	st := fx.data.st(src)
	st.mu.Lock()
	defer st.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- fx.data.Blocked(src) }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrChangeGap)
	case <-time.After(2 * time.Second):
		t.Fatal("Blocked 在等数据源锁")
	}
}
