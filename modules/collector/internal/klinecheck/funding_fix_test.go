package klinecheck

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/fetchplan"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	_ "github.com/mooyang-code/moox/modules/collector/internal/markets/crypto"
	"github.com/mooyang-code/moox/modules/collector/internal/resample"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/modules/collector/schema"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type fundingFixRouteMap struct {
	plans map[string]*marketfetch.Plan
}

func (r fundingFixRouteMap) BackfillRoute(_ context.Context, _, datasetID, frequency string) (*marketfetch.Plan, bool, error) {
	plan, ok := r.plans[DatasetKey(datasetID, frequency)]
	return plan, ok, nil
}

type multiRegionFunctions struct {
	regions []string
}

func (f multiRegionFunctions) BackfillRegion(string) (string, bool) {
	if len(f.regions) == 0 {
		return "", false
	}
	return f.regions[0], true
}

func (f multiRegionFunctions) BackfillRegions(string) []string { return f.regions }

func (f multiRegionFunctions) EnsureBackfillFunctionIn(_ context.Context, _ marketfetch.PlanMarket, region string) (string, error) {
	return "moox-crypto-binance-swap-" + region + "-backfill", nil
}

type fundingFixHarness struct {
	db          *store.Store
	backfiller  *Backfiller
	localInvoke *healingInvoker
	scfInvoke   *healingInvoker
	rows        *fakeRows
	now         time.Time
	publisher   *resample.NoticePublisher
	registry    *events.Registry
}

func newFundingFixHarness(t *testing.T, now time.Time, groups []fetchplan.TaskGroup, tasks []domain.CollectionTask) *fundingFixHarness {
	t.Helper()
	db, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	require.NoError(t, db.ApplySchema(schema.AllSQL()))
	t.Cleanup(func() { _ = db.Close() })

	ctx := context.Background()
	for _, task := range tasks {
		require.NoError(t, db.Tasks().Create(ctx, task))
	}

	effectiveFrom := now.Add(-72 * time.Hour).Truncate(24 * time.Hour)
	options := fetchplan.PlanOptions{
		SpaceID:          "crypto",
		Markets:          map[string][]string{"swap": {"ap-singapore"}, "spot": {"ap-singapore"}},
		DefaultLatenessS: 20,
		StreamLatenessS:  map[string]int{"5m": 5, "15m": 5, "30m": 5, "1h": 8, "1d": 8},
		Fetch:            marketfetch.PlanFetch{Concurrency: 5},
	}
	desired, err := fetchplan.BuildDesiredState(options, groups, nil)
	require.NoError(t, err)
	content, _, _, err := fetchplan.BuildPlanContent(nil, nil, desired, fetchplan.PlanTiming{Now: effectiveFrom})
	require.NoError(t, err)
	raw, err := json.Marshal(content)
	require.NoError(t, err)
	record, err := db.FetchPlans().Create(ctx, "crypto", string(raw), "{}")
	require.NoError(t, err)
	require.NoError(t, db.FetchPlans().Update(ctx, record.ID, store.FetchPlanApplied, "{}", "", appliedTimeline("crypto", string(raw))...))

	routes := fundingFixRouteMap{plans: map[string]*marketfetch.Plan{}}
	for _, g := range groups {
		exec := g.Ingest
		if exec == "" {
			exec = marketfetch.PlanExecutorSCF
		}
		routes.plans[DatasetKey(g.DatasetID, g.Frequency)] = &marketfetch.Plan{
			V:        1,
			Executor: exec,
			Fetch:    marketfetch.PlanFetch{Concurrency: 1},
			Market: marketfetch.PlanMarket{
				MarketID:       g.MarketID,
				InstrumentType: g.InstrumentType,
				Provider:       g.Provider,
				SourceID:       g.SourceID,
				MarketType:     g.MarketType,
			},
			Datasets: []marketfetch.PlanDataset{{
				DatasetID:    g.DatasetID,
				Frequency:    g.Frequency,
				OutputFields: append([]string(nil), g.OutputFields...),
			}},
		}
	}

	rows := &fakeRows{missing: map[string]map[int64]bool{}}
	localInvoke := &healingInvoker{rows: rows}
	scfInvoke := &healingInvoker{rows: rows}
	registry, err := events.DefaultRegistry()
	require.NoError(t, err)
	h := &fundingFixHarness{
		db:          db,
		localInvoke: localInvoke,
		scfInvoke:   scfInvoke,
		rows:        rows,
		now:         now,
		registry:    registry,
	}
	h.publisher = &resample.NoticePublisher{
		State:    db.Resample(),
		Registry: registry,
		Enabled:  true,
		Now:      func() time.Time { return h.now },
	}
	checker := &Checker{Timeline: db.SeriesTimeline(), Rows: rows, Absences: db.Backfill(), Now: func() time.Time { return h.now }}
	backfiller := &Backfiller{
		Checker: checker,
		Store:   db.Backfill(),
		Routes:  routes,
		Tasks:   db.Tasks(),
		Invoker: scfInvoke,
		Local:   localInvoke,
		BaseCtx: context.Background(),
		Now:     func() time.Time { return h.now },
		Functions: func(string) FunctionProvider {
			return multiRegionFunctions{regions: []string{"ap-singapore", "ap-tokyo"}}
		},
		FlushNotices: h.publisher.Flush,
	}
	var ticks atomic.Int64
	db.Backfill().Now = func() time.Time {
		return h.now.Add(time.Duration(ticks.Add(1)) * time.Millisecond)
	}
	h.backfiller = backfiller
	return h
}

func swapGroup(datasetID, freq, ingest string, fields []string, subjects ...string) fetchplan.TaskGroup {
	return fetchplan.TaskGroup{
		Provider:       "binance",
		SourceID:       "swap_http",
		MarketType:     "swap",
		MarketID:       "crypto",
		InstrumentType: "swap",
		DatasetID:      datasetID,
		Frequency:      freq,
		OutputFields:   fields,
		Subjects:       subjects,
		Ingest:         ingest,
	}
}

func swapTask(taskID, datasetID, freq, ingest string, enabled bool, fields []string) domain.CollectionTask {
	params, _ := json.Marshal(map[string]any{"frequency": freq, "output_fields": fields})
	return domain.CollectionTask{
		SpaceID:         "crypto",
		TaskID:          taskID,
		TaskName:        taskID,
		DataType:        domain.DataTypeKline,
		Ingest:          ingest,
		Enabled:         enabled,
		TagIDs:          []string{"binance_swap"},
		CollectParams:   string(params),
		ResultDatasetID: datasetID,
	}
}

// JobRequest.Subjects 透传给检查器且筛选集合统一转大写，精确匹配时间线中的大写标的。
func TestSubmitJobRequestSubjectsMatchesCaseInsensitively(t *testing.T) {
	now := time.Now().UTC().Add(time.Hour).Truncate(time.Hour)
	h := newFundingFixHarness(t, now,
		[]fetchplan.TaskGroup{swapGroup("ds_15m", "15m", domain.IngestStreaming, []string{"close", domain.FieldFundingRate}, "BTC-USDT", "ETH-USDT", "SOL-USDT")},
		[]domain.CollectionTask{swapTask("t_15m", "ds_15m", "15m", domain.IngestStreaming, true, []string{"close", domain.FieldFundingRate})},
	)
	barStart := now.Add(-time.Hour)
	jobID, chunks, err := h.backfiller.Submit(context.Background(), JobRequest{
		SpaceID:   "crypto",
		DatasetID: "ds_15m",
		Subjects:  []string{" btc-usdt ", "eth-usdt"},
		From:      barStart,
		To:        barStart.Add(15 * time.Minute),
		Force:     true,
	}, store.BackfillSourceFundingFix)
	require.NoError(t, err)
	require.NotEmpty(t, jobID)
	require.Equal(t, 2, chunks)

	job, storedChunks, err := h.db.Backfill().GetJob(context.Background(), jobID)
	require.NoError(t, err)
	require.Empty(t, job.SubjectID, "多标的作业的 SubjectID 为空")
	require.Equal(t, store.BackfillSourceFundingFix, job.Source)
	require.Equal(t, store.BackfillKindForce, job.Kind)
	require.Equal(t, []string{"BTC-USDT", "ETH-USDT"}, []string{storedChunks[0].SubjectID, storedChunks[1].SubjectID})
}

// 一条更正对 15m/1h/1d 三个任务：H+55m 时 15m 已提交建作业，1h 与 1d 未收盘不建；
// H+23h55m 时 1h 与 1d 也已过迟到容忍，均建作业。
func TestSubmitFundingFixesHonorsBarCloseAndLatenessAcrossFrequencies(t *testing.T) {
	// 选未来整点对齐，避免 SQLite 分块名额按真实时钟立即过期。
	hour := time.Now().UTC().Add(24 * time.Hour).Truncate(24 * time.Hour).Add(8 * time.Hour)
	updated55 := hour.Add(55 * time.Minute)
	fields := []string{"close", domain.FieldFundingRate}
	h := newFundingFixHarness(t, updated55.Add(time.Minute),
		[]fetchplan.TaskGroup{
			swapGroup("ds_15m", "15m", domain.IngestStreaming, fields, "BTC-USDT"),
			swapGroup("ds_1h", "1h", domain.IngestStreaming, fields, "BTC-USDT"),
			swapGroup("ds_1d", "1d", domain.IngestStreaming, fields, "BTC-USDT"),
		},
		[]domain.CollectionTask{
			swapTask("t_15m", "ds_15m", "15m", domain.IngestStreaming, true, fields),
			swapTask("t_1h", "ds_1h", "1h", domain.IngestStreaming, true, fields),
			swapTask("t_1d", "ds_1d", "1d", domain.IngestStreaming, true, fields),
		},
	)
	ctx := context.Background()

	// H+55m（08:55）：15m（08:00~08:15，lateness 5s -> 08:15:05 <= 08:55）建作业；1h（09:00:08 > 08:55）与 1d（次日 00:00:08 > 08:55）跳过。
	jobs, err := h.backfiller.SubmitFundingFixes(ctx, "crypto", []marketfetch.FundingFix{{
		Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: hour, UpdatedAt: updated55, OldValue: 0, NewValue: 0.0001,
	}})
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	job15m, chunks15m, err := h.db.Backfill().GetJob(ctx, jobs[0])
	require.NoError(t, err)
	require.Equal(t, "ds_15m", job15m.DatasetID)
	require.Equal(t, "15m", job15m.Frequency)
	require.Equal(t, "BTC-USDT", job15m.SubjectID, "单标的 funding_fix 作业应回填 SubjectID")
	require.Equal(t, store.BackfillSourceFundingFix, job15m.Source)
	require.Equal(t, store.BackfillKindForce, job15m.Kind)
	require.Empty(t, job15m.Avoid, "资金费更正单根作业不设避让")
	require.Equal(t, hour, job15m.From)
	require.Equal(t, hour.Add(15*time.Minute), job15m.To)
	require.Len(t, chunks15m, 1)
	require.Equal(t, "BTC-USDT", chunks15m[0].SubjectID)

	// 刚收盘但还在迟到容忍内（1h 收盘 09:00、lateness 8s -> 09:00:08 > 09:00:05）：仍跳过 1h。
	h.now = hour.Add(time.Hour + 5*time.Second)
	jobsTooEarly, err := h.backfiller.SubmitFundingFixes(ctx, "crypto", []marketfetch.FundingFix{{
		Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: hour, UpdatedAt: h.now, OldValue: 0, NewValue: 0.0001,
	}})
	require.NoError(t, err)
	require.Empty(t, jobsTooEarly, "15m 已在途去重，1h 仍在迟到容忍内跳过，1d 未收盘跳过")

	// H+23h55m（次日 07:55）：1h 与 1d 均已过收盘 + 迟到容忍（15m 仍在途被去重），各自建 1 个作业。
	updated24h := hour.Add(23*time.Hour + 55*time.Minute)
	h.now = updated24h.Add(time.Minute)
	jobs24h, err := h.backfiller.SubmitFundingFixes(ctx, "crypto", []marketfetch.FundingFix{{
		Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: hour, UpdatedAt: updated24h, OldValue: 0.0001, NewValue: 0.0002,
	}})
	require.NoError(t, err)
	require.Len(t, jobs24h, 2)
	byDS := map[string]store.BackfillJob{}
	for _, id := range jobs24h {
		job, _, getErr := h.db.Backfill().GetJob(ctx, id)
		require.NoError(t, getErr)
		byDS[job.DatasetID] = *job
	}
	require.Contains(t, byDS, "ds_1h")
	require.Equal(t, "BTC-USDT", byDS["ds_1h"].SubjectID)
	require.Equal(t, hour, byDS["ds_1h"].From)
	require.Equal(t, hour.Add(time.Hour), byDS["ds_1h"].To)
	require.Contains(t, byDS, "ds_1d")
	require.Equal(t, "BTC-USDT", byDS["ds_1d"].SubjectID)
	dayStart := hour.Truncate(24 * time.Hour)
	require.Equal(t, dayStart, byDS["ds_1d"].From)
	require.Equal(t, dayStart.Add(24*time.Hour), byDS["ds_1d"].To)
}

// 同一根 K 线上的多个合约合并为一个作业、一条补写事件（origin=funding_fix），
// 而手工强制补采的补写事件来源仍为 force。
func TestSubmitFundingFixesMergesSubjectsIntoOneJobAndEventAndKeepsManualForceOrigin(t *testing.T) {
	hour := time.Now().UTC().Add(24 * time.Hour).Truncate(24 * time.Hour).Add(8 * time.Hour)
	updatedAt := hour.Add(55 * time.Minute)
	fields := []string{"close", domain.FieldFundingRate}
	h := newFundingFixHarness(t, updatedAt.Add(time.Minute),
		[]fetchplan.TaskGroup{swapGroup("ds_15m", "15m", domain.IngestStreaming, fields, "BTC-USDT", "ETH-USDT", "SOL-USDT")},
		[]domain.CollectionTask{swapTask("t_15m", "ds_15m", "15m", domain.IngestStreaming, true, fields)},
	)
	ctx := context.Background()

	jobs, err := h.backfiller.SubmitFundingFixes(ctx, "crypto", []marketfetch.FundingFix{
		{Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: hour, UpdatedAt: updatedAt, OldValue: 0, NewValue: 0.0001},
		{Market: "binance-swap", ProviderSymbol: "ETHUSDT", Hour: hour, UpdatedAt: updatedAt, OldValue: 0, NewValue: 0.0002},
	})
	require.NoError(t, err)
	require.Len(t, jobs, 1, "同根多合约合并为一个作业")
	job, chunks, err := h.db.Backfill().GetJob(ctx, jobs[0])
	require.NoError(t, err)
	require.Empty(t, job.SubjectID)
	require.Len(t, chunks, 2)

	// 执行作业直到完成并封存补写事件。
	require.NoError(t, h.backfiller.Tick(ctx, "crypto"))
	h.backfiller.Wait()
	require.NoError(t, h.backfiller.Tick(ctx, "crypto"))
	status, err := h.backfiller.Status(ctx, jobs[0])
	require.NoError(t, err)
	require.Equal(t, store.BackfillSucceeded, status.Job.Status)
	require.Len(t, h.localInvoke.events, 2, "funding_rate 补采固定走本地执行端")
	require.Empty(t, h.scfInvoke.events, "不得走 SCF")

	pending, err := h.db.Resample().PendingEvents(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1, "同根多合约作业封存为一条补写事件")
	payload := decodeBackfilledPayload(t, h.registry, pending[0].Payload)
	require.Equal(t, store.BackfillSourceFundingFix, payload.GetOrigin())
	require.Equal(t, jobs[0], payload.GetJobId())
	require.Equal(t, []string{"BTC-USDT", "ETH-USDT"}, payload.GetSubjectIds())
	require.NoError(t, h.db.Resample().MarkPublished(ctx, pending[0].ID))

	// 手工强制补采：事件来源仍为 force。
	manualID, _, err := h.backfiller.Submit(ctx, JobRequest{
		SpaceID: "crypto", DatasetID: "ds_15m", SubjectID: "SOL-USDT",
		From: hour, To: hour.Add(15 * time.Minute), Force: true,
	}, store.BackfillSourceManual)
	require.NoError(t, err)
	require.NoError(t, h.backfiller.Tick(ctx, "crypto"))
	h.backfiller.Wait()
	require.NoError(t, h.backfiller.Tick(ctx, "crypto"))

	pendingManual, err := h.db.Resample().PendingEvents(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pendingManual, 1)
	manualPayload := decodeBackfilledPayload(t, h.registry, pendingManual[0].Payload)
	require.Equal(t, store.BackfillKindForce, manualPayload.GetOrigin())
	require.Equal(t, manualID, manualPayload.GetJobId())
}

func decodeBackfilledPayload(t *testing.T, registry *events.Registry, raw []byte) *eventpb.CollectorKlineBackfilled {
	t.Helper()
	msg, err := registry.UnmarshalMessage(raw)
	require.NoError(t, err)
	ev, err := registry.ValidateMessage(msg)
	require.NoError(t, err)
	payload := ev.NewPayload()
	require.NoError(t, proto.Unmarshal(msg.GetPayload(), payload))
	return payload.(*eventpb.CollectorKlineBackfilled)
}

// 落在同一根 1d 上的两个小时（及同批重复到达的更正）只建一个作业、一个分块。
func TestSubmitFundingFixesDeduplicatesMultipleHoursInSameDailyBar(t *testing.T) {
	day := time.Now().UTC().Add(24 * time.Hour).Truncate(24 * time.Hour)
	updatedAt := day.Add(31*time.Hour + 55*time.Minute) // 次日 07:55
	fields := []string{"close", domain.FieldFundingRate}
	h := newFundingFixHarness(t, updatedAt.Add(time.Minute),
		[]fetchplan.TaskGroup{swapGroup("ds_1d", "1d", domain.IngestLocal, fields, "BTC-USDT", "ETH-USDT")},
		[]domain.CollectionTask{swapTask("t_1d", "ds_1d", "1d", domain.IngestLocal, true, fields)},
	)
	ctx := context.Background()

	jobs, err := h.backfiller.SubmitFundingFixes(ctx, "crypto", []marketfetch.FundingFix{
		{Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: day.Add(8 * time.Hour), UpdatedAt: updatedAt, OldValue: 0, NewValue: 0.0001},
		{Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: day.Add(16 * time.Hour), UpdatedAt: updatedAt, OldValue: 0, NewValue: 0.0002},
		{Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: day.Add(8 * time.Hour), UpdatedAt: updatedAt.Add(time.Second), OldValue: 0.0001, NewValue: 0.0003},
	})
	require.NoError(t, err)
	require.Len(t, jobs, 1, "同一根 1d 的多个小时只建一个作业")
	job, chunks, err := h.db.Backfill().GetJob(ctx, jobs[0])
	require.NoError(t, err)
	require.Equal(t, "BTC-USDT", job.SubjectID)
	require.Equal(t, day, job.From)
	require.Equal(t, day.Add(24*time.Hour), job.To)
	require.Len(t, chunks, 1, "同一标的去重后只有一个分块")
	require.Equal(t, "BTC-USDT", chunks[0].SubjectID)
}

// 在途判重按（数据集，标的，分块起点）精确去重：
// 同数据集同根同标的跳过；同数据集同根其他合约不被挡；同数据集同合约另一根不被挡；
// 且在途 funding_fix 作业不阻塞恢复追赶 Catchup。
func TestSubmitFundingFixesInFlightDedupIsPerSubjectAndBar(t *testing.T) {
	hour1 := time.Now().UTC().Add(24 * time.Hour).Truncate(24 * time.Hour).Add(8 * time.Hour)
	hour2 := hour1.Add(time.Hour)
	updatedAt := hour2.Add(55 * time.Minute)
	fields := []string{"close", domain.FieldFundingRate}
	h := newFundingFixHarness(t, updatedAt.Add(time.Minute),
		[]fetchplan.TaskGroup{swapGroup("ds_15m", "15m", domain.IngestStreaming, fields, "BTC-USDT", "ETH-USDT")},
		[]domain.CollectionTask{swapTask("t_15m", "ds_15m", "15m", domain.IngestStreaming, true, fields)},
	)
	ctx := context.Background()

	// 先对 (ds_15m, BTC-USDT, hour1) 建在途作业（不执行，保持 queued）。
	first, err := h.backfiller.SubmitFundingFixes(ctx, "crypto", []marketfetch.FundingFix{
		{Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: hour1, UpdatedAt: updatedAt, OldValue: 0, NewValue: 0.0001},
	})
	require.NoError(t, err)
	require.Len(t, first, 1)
	firstJob, _, err := h.db.Backfill().GetJob(ctx, first[0])
	require.NoError(t, err)
	require.Equal(t, "BTC-USDT", firstJob.SubjectID, "单标的在途作业应记录 SubjectID")

	// 重复上报同一 (ds_15m, BTC-USDT, hour1) 被跳过。
	dup, err := h.backfiller.SubmitFundingFixes(ctx, "crypto", []marketfetch.FundingFix{
		{Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: hour1, UpdatedAt: updatedAt, OldValue: 0.0001, NewValue: 0.0002},
	})
	require.NoError(t, err)
	require.Empty(t, dup, "在途同根同标的跳过")

	// 同数据集别的合约（ETH-USDT, hour1）与别的 K 线（BTC-USDT, hour2）均不被挡掉。
	second, err := h.backfiller.SubmitFundingFixes(ctx, "crypto", []marketfetch.FundingFix{
		{Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: hour1, UpdatedAt: updatedAt, OldValue: 0, NewValue: 0.0001},
		{Market: "binance-swap", ProviderSymbol: "ETHUSDT", Hour: hour1, UpdatedAt: updatedAt, OldValue: 0, NewValue: 0.0002},
		{Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: hour2, UpdatedAt: updatedAt, OldValue: 0, NewValue: 0.0003},
	})
	require.NoError(t, err)
	require.Len(t, second, 2, "同根另一合约与另一根分别建作业")

	// 验证每个新作业只包含未在途的标的与起点，且单标的作业填写 SubjectID。
	type pair struct {
		jobSubject string
		subject    string
		from       time.Time
	}
	var got []pair
	for _, id := range second {
		job, chunks, getErr := h.db.Backfill().GetJob(ctx, id)
		require.NoError(t, getErr)
		require.Len(t, chunks, 1)
		got = append(got, pair{jobSubject: job.SubjectID, subject: chunks[0].SubjectID, from: chunks[0].From})
	}
	require.ElementsMatch(t, []pair{
		{jobSubject: "ETH-USDT", subject: "ETH-USDT", from: hour1},
		{jobSubject: "BTC-USDT", subject: "BTC-USDT", from: hour2},
	}, got)

	// 在途 funding_fix 作业不阻塞恢复追赶（Catchup 只跟踪 catchup 来源）。
	state, err := h.backfiller.Catchup(ctx, "crypto", hour1, hour2)
	require.NoError(t, err)
	require.Zero(t, state.ActiveJobs)
	require.True(t, state.CaughtUp())

	// 执行全部单标的在途作业并验证分块写入与 origin=funding_fix 补写事件均正常发出。
	require.NoError(t, h.backfiller.Tick(ctx, "crypto"))
	h.backfiller.Wait()
	require.NoError(t, h.backfiller.Tick(ctx, "crypto"))
	for _, id := range append(first, second...) {
		status, statusErr := h.backfiller.Status(ctx, id)
		require.NoError(t, statusErr)
		require.Equal(t, store.BackfillSucceeded, status.Job.Status)
	}
	pending, err := h.db.Resample().PendingEvents(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 3)
	for _, ev := range pending {
		payload := decodeBackfilledPayload(t, h.registry, ev.Payload)
		require.Equal(t, store.BackfillSourceFundingFix, payload.GetOrigin())
		require.Len(t, payload.GetSubjectIds(), 1)
		require.NoError(t, h.db.Resample().MarkPublished(ctx, ev.ID))
	}

	// 多标的作业在途时（Job.SubjectID == ""），随后到达的单标的重复更正同样被 ActiveChunkTargets 精确去重。
	hour3 := hour2.Add(time.Hour)
	h.now = hour3.Add(56 * time.Minute)
	multi, err := h.backfiller.SubmitFundingFixes(ctx, "crypto", []marketfetch.FundingFix{
		{Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: hour3, UpdatedAt: hour3.Add(55 * time.Minute), OldValue: 0, NewValue: 0.0001},
		{Market: "binance-swap", ProviderSymbol: "ETHUSDT", Hour: hour3, UpdatedAt: hour3.Add(55 * time.Minute), OldValue: 0, NewValue: 0.0002},
	})
	require.NoError(t, err)
	require.Len(t, multi, 1)
	multiJob, _, err := h.db.Backfill().GetJob(ctx, multi[0])
	require.NoError(t, err)
	require.Empty(t, multiJob.SubjectID, "多标的作业 SubjectID 保持为空")
	singleDup, err := h.backfiller.SubmitFundingFixes(ctx, "crypto", []marketfetch.FundingFix{
		{Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: hour3, UpdatedAt: hour3.Add(55 * time.Minute), OldValue: 0.0001, NewValue: 0.0003},
	})
	require.NoError(t, err)
	require.Empty(t, singleDup, "多标的在途作业中的单个标的再次上报必须被跳过")

	// 作业仍在运行、但某标的的分块已执行完：它读的可能是旧值，该标的再次更正必须另建作业，不能被挡掉。
	claimed, err := h.db.Backfill().ClaimChunks(ctx, multi[0], 1, h.now.Add(time.Minute), time.Time{})
	require.NoError(t, err)
	require.Len(t, claimed, 1)
	require.NoError(t, h.db.Backfill().SetJobStatus(ctx, multi[0], store.BackfillRunning, ""))
	require.NoError(t, h.db.Backfill().FinishChunk(ctx, claimed[0].ID, claimed[0].Attempts, store.BackfillSucceeded, 1, ""))
	doneSubject := claimed[0].SubjectID
	afterDone, err := h.backfiller.SubmitFundingFixes(ctx, "crypto", []marketfetch.FundingFix{
		{Market: "binance-swap", ProviderSymbol: strings.ReplaceAll(doneSubject, "-", ""), Hour: hour3, UpdatedAt: hour3.Add(55 * time.Minute), OldValue: 0.0001, NewValue: 0.0004},
	})
	require.NoError(t, err)
	require.Len(t, afterDone, 1, "已执行完的分块不再算在途，二次更正要另建作业")
	redoJob, _, err := h.db.Backfill().GetJob(ctx, afterDone[0])
	require.NoError(t, err)
	require.Equal(t, doneSubject, redoJob.SubjectID)
}

// 纯 local 任务能通过市场标的规则换算到标的并建作业；
// 停用任务、scf 任务、未选 funding_rate 的任务、不同市场任务以及暂停状态均不建作业。
func TestSubmitFundingFixesSupportsLocalTasksFiltersIneligibleAndRespectsPause(t *testing.T) {
	hour := time.Now().UTC().Add(24 * time.Hour).Truncate(24 * time.Hour).Add(8 * time.Hour)
	updatedAt := hour.Add(55 * time.Minute)
	withFunding := []string{"close", domain.FieldFundingRate}
	noFunding := []string{"close"}

	okxGroup := fetchplan.TaskGroup{
		Provider: "okx", SourceID: "okx", MarketType: "swap", MarketID: "crypto", InstrumentType: "swap",
		DatasetID: "ds_okx", Frequency: "15m", OutputFields: withFunding, Subjects: []string{"BTC-USDT"}, Ingest: domain.IngestLocal,
	}
	h := newFundingFixHarness(t, updatedAt.Add(time.Minute),
		[]fetchplan.TaskGroup{
			swapGroup("ds_local", "15m", domain.IngestLocal, withFunding, "BTC-USDT"),
			swapGroup("ds_disabled", "15m", domain.IngestLocal, withFunding, "BTC-USDT"),
			swapGroup("ds_scf", "15m", domain.IngestSCF, withFunding, "BTC-USDT"),
			swapGroup("ds_nofund", "15m", domain.IngestLocal, noFunding, "BTC-USDT"),
			okxGroup,
		},
		[]domain.CollectionTask{
			swapTask("t_local", "ds_local", "15m", domain.IngestLocal, true, withFunding),
			swapTask("t_disabled", "ds_disabled", "15m", domain.IngestLocal, false, withFunding),
			swapTask("t_scf", "ds_scf", "15m", domain.IngestSCF, true, withFunding),
			swapTask("t_nofund", "ds_nofund", "15m", domain.IngestLocal, true, noFunding),
			swapTask("t_okx", "ds_okx", "15m", domain.IngestLocal, true, withFunding),
		},
	)
	ctx := context.Background()
	fix := []marketfetch.FundingFix{{
		Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: hour, UpdatedAt: updatedAt, OldValue: 0, NewValue: 0.00015,
	}}

	// 模块暂停或空间手工暂停时不建作业。
	paused := true
	h.backfiller.Paused = func(context.Context, string) (bool, error) { return paused, nil }
	pausedJobs, err := h.backfiller.SubmitFundingFixes(ctx, "crypto", fix)
	require.NoError(t, err)
	require.Empty(t, pausedJobs, "暂停时不建作业")

	// 恢复后只有启用的、选了 funding_rate、local/stream、binance-swap 的 ds_local 建作业。
	paused = false
	jobs, err := h.backfiller.SubmitFundingFixes(ctx, "crypto", fix)
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	job, chunks, err := h.db.Backfill().GetJob(ctx, jobs[0])
	require.NoError(t, err)
	require.Equal(t, "ds_local", job.DatasetID)
	require.Len(t, chunks, 1)
	require.Equal(t, "BTC-USDT", chunks[0].SubjectID)
}

// 选了 funding_rate 的首次补历史（seed=true）与普通补采固定走本地执行端（PlanExecutorLocal），
// 即使配置了多个 SCF 补采地域也不得切到 SCF；未选 funding_rate 的首次补历史仍照常走 SCF。
func TestSeedAndBackfillWithFundingRatePinToLocalExecutor(t *testing.T) {
	now := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Hour)
	fieldsWithFunding := []string{"close", domain.FieldFundingRate}
	fieldsPlain := []string{"close"}

	h := newFundingFixHarness(t, now,
		[]fetchplan.TaskGroup{
			swapGroup("ds_funded", "15m", domain.IngestStreaming, fieldsWithFunding, "BTC-USDT"),
			swapGroup("ds_plain", "15m", domain.IngestStreaming, fieldsPlain, "BTC-USDT"),
		},
		[]domain.CollectionTask{
			swapTask("t_funded", "ds_funded", "15m", domain.IngestStreaming, true, fieldsWithFunding),
			swapTask("t_plain", "ds_plain", "15m", domain.IngestStreaming, true, fieldsPlain),
		},
	)
	// 显式注入返回 SCF 的 Executor，验证选了 funding_rate 仍强制覆盖为 Local，且 seed=true 也不切到 SCF。
	h.backfiller.Executor = func(context.Context, string, string) (string, error) {
		return marketfetch.PlanExecutorSCF, nil
	}
	ctx := context.Background()
	barStart := now.Add(-2 * time.Hour)
	barEnd := barStart.Add(15 * time.Minute)

	// 1. 选了 funding_rate 的 seed 作业：固定走 Local。
	require.NoError(t, h.db.Backfill().CreateJob(ctx, store.BackfillJob{
		JobID: "seed-funded", SpaceID: "crypto", Source: store.BackfillSourceSeed, Kind: store.BackfillKindGap,
		DatasetID: "ds_funded", Frequency: "15m", From: barStart, To: barEnd,
	}, []store.BackfillChunk{{
		DatasetID: "ds_funded", Frequency: "15m", SubjectID: "BTC-USDT",
		From: barStart, To: barEnd, ChunkID: "c-seed-funded",
	}}))
	// 2. 未选 funding_rate 的 seed 作业：配了 SCF 地域照常走 SCF。
	require.NoError(t, h.db.Backfill().CreateJob(ctx, store.BackfillJob{
		JobID: "seed-plain", SpaceID: "crypto", Source: store.BackfillSourceSeed, Kind: store.BackfillKindGap,
		DatasetID: "ds_plain", Frequency: "15m", From: barStart, To: barEnd,
	}, []store.BackfillChunk{{
		DatasetID: "ds_plain", Frequency: "15m", SubjectID: "BTC-USDT",
		From: barStart, To: barEnd, ChunkID: "c-seed-plain",
	}}))

	require.NoError(t, h.backfiller.Tick(ctx, "crypto"))
	h.backfiller.Wait()
	require.NoError(t, h.backfiller.Tick(ctx, "crypto"))

	require.Len(t, h.localInvoke.events, 1, "选了 funding_rate 的首次补历史必须走本地执行端")
	require.Equal(t, "ds_funded", h.localInvoke.events[0]["data"].(map[string]any)["dataset_id"])
	require.Len(t, h.scfInvoke.events, 1, "未选 funding_rate 的首次补历史仍走 SCF")
	require.Equal(t, "ds_plain", h.scfInvoke.events[0]["data"].(map[string]any)["dataset_id"])
}

// 仅选持仓量/多空比（未同选资金费）的首次补历史（seed=true）与普通补采同样固定走本地执行端，
// 即使配置了多个 SCF 地域且 b.Executor 返回 SCF，也不得切到云函数并发打满交易所 IP 配额。
func TestSeedAndBackfillWithOIAndLongShortPinToLocalExecutor(t *testing.T) {
	now := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Hour)
	fieldsOI := []string{"close", domain.FieldOpenInterest}
	fieldsLS := []string{"close", domain.FieldLSAccountRatio}
	fieldsPlain := []string{"close"}

	h := newFundingFixHarness(t, now,
		[]fetchplan.TaskGroup{
			swapGroup("ds_oi", "1h", domain.IngestLocal, fieldsOI, "BTC-USDT"),
			swapGroup("ds_ls", "1h", domain.IngestLocal, fieldsLS, "BTC-USDT"),
			swapGroup("ds_plain_oi_cmp", "1h", domain.IngestLocal, fieldsPlain, "BTC-USDT"),
		},
		[]domain.CollectionTask{
			swapTask("t_oi", "ds_oi", "1h", domain.IngestLocal, true, fieldsOI),
			swapTask("t_ls", "ds_ls", "1h", domain.IngestLocal, true, fieldsLS),
			swapTask("t_plain_oi_cmp", "ds_plain_oi_cmp", "1h", domain.IngestLocal, true, fieldsPlain),
		},
	)
	// 即使 b.Executor 返回 SCF（模拟配置偏差）且配有多 SCF 地域，OI/多空比的 seed 与补缺口都必须钉死在 Local。
	h.backfiller.Executor = func(context.Context, string, string) (string, error) {
		return marketfetch.PlanExecutorSCF, nil
	}
	ctx := context.Background()
	barStart := now.Add(-2 * time.Hour)
	barEnd := barStart.Add(time.Hour)

	require.NoError(t, h.db.Backfill().CreateJob(ctx, store.BackfillJob{
		JobID: "seed-oi", SpaceID: "crypto", Source: store.BackfillSourceSeed, Kind: store.BackfillKindGap,
		DatasetID: "ds_oi", Frequency: "1h", From: barStart, To: barEnd,
	}, []store.BackfillChunk{{
		DatasetID: "ds_oi", Frequency: "1h", SubjectID: "BTC-USDT",
		From: barStart, To: barEnd, ChunkID: "c-seed-oi",
	}}))
	require.NoError(t, h.db.Backfill().CreateJob(ctx, store.BackfillJob{
		JobID: "seed-ls", SpaceID: "crypto", Source: store.BackfillSourceSeed, Kind: store.BackfillKindGap,
		DatasetID: "ds_ls", Frequency: "1h", From: barStart, To: barEnd,
	}, []store.BackfillChunk{{
		DatasetID: "ds_ls", Frequency: "1h", SubjectID: "BTC-USDT",
		From: barStart, To: barEnd, ChunkID: "c-seed-ls",
	}}))
	require.NoError(t, h.db.Backfill().CreateJob(ctx, store.BackfillJob{
		JobID: "gap-oi", SpaceID: "crypto", Source: store.BackfillSourceAuto, Kind: store.BackfillKindGap,
		DatasetID: "ds_oi", Frequency: "1h", From: barStart.Add(-time.Hour), To: barStart,
	}, []store.BackfillChunk{{
		DatasetID: "ds_oi", Frequency: "1h", SubjectID: "BTC-USDT",
		From: barStart.Add(-time.Hour), To: barStart, ChunkID: "c-gap-oi",
	}}))
	require.NoError(t, h.db.Backfill().CreateJob(ctx, store.BackfillJob{
		JobID: "seed-plain-oi-cmp", SpaceID: "crypto", Source: store.BackfillSourceSeed, Kind: store.BackfillKindGap,
		DatasetID: "ds_plain_oi_cmp", Frequency: "1h", From: barStart, To: barEnd,
	}, []store.BackfillChunk{{
		DatasetID: "ds_plain_oi_cmp", Frequency: "1h", SubjectID: "BTC-USDT",
		From: barStart, To: barEnd, ChunkID: "c-seed-plain-oi-cmp",
	}}))

	require.NoError(t, h.backfiller.Tick(ctx, "crypto"))
	h.backfiller.Wait()
	require.NoError(t, h.backfiller.Tick(ctx, "crypto"))

	localDS := make([]string, 0, len(h.localInvoke.events))
	for _, ev := range h.localInvoke.events {
		localDS = append(localDS, ev["data"].(map[string]any)["dataset_id"].(string))
	}
	require.ElementsMatch(t, []string{"ds_oi", "ds_ls", "ds_oi"}, localDS, "OI/多空比的首次补历史与补缺口必须全部走本地执行端")
	require.Len(t, h.scfInvoke.events, 1, "只有未选强限频附加字段的普通任务才走多地域 SCF 首次补历史")
	require.Equal(t, "ds_plain_oi_cmp", h.scfInvoke.events[0]["data"].(map[string]any)["dataset_id"])
}

// 并发调用 SubmitFundingFixes 对同一批更正不会因为竞态创建重复作业。
func TestSubmitFundingFixesConcurrentCallsDoNotDuplicateJobs(t *testing.T) {
	hour := time.Now().UTC().Add(24 * time.Hour).Truncate(24 * time.Hour).Add(8 * time.Hour)
	updatedAt := hour.Add(55 * time.Minute)
	fields := []string{"close", domain.FieldFundingRate}
	h := newFundingFixHarness(t, updatedAt.Add(time.Minute),
		[]fetchplan.TaskGroup{swapGroup("ds_15m", "15m", domain.IngestStreaming, fields, "BTC-USDT", "ETH-USDT")},
		[]domain.CollectionTask{swapTask("t_15m", "ds_15m", "15m", domain.IngestStreaming, true, fields)},
	)
	fixes := []marketfetch.FundingFix{
		{Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: hour, UpdatedAt: updatedAt, OldValue: 0, NewValue: 0.0001},
		{Market: "binance-swap", ProviderSymbol: "ETHUSDT", Hour: hour, UpdatedAt: updatedAt, OldValue: 0, NewValue: 0.0002},
	}

	var wg sync.WaitGroup
	var totalCreated atomic.Int32
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids, err := h.backfiller.SubmitFundingFixes(context.Background(), "crypto", fixes)
			require.NoError(t, err)
			totalCreated.Add(int32(len(ids)))
		}()
	}
	wg.Wait()
	require.EqualValues(t, 1, totalCreated.Load())
}

// 仅选 funding_count 的任务同样触发资金费复核更正补采（含 Tasks 列表路径、planFundingFields 路径），
// 且首次补历史固定走本地执行端而非 SCF。
func TestSubmitFundingFixesSupportsFundingCountOnlyTaskAndPlan(t *testing.T) {
	hour := time.Now().UTC().Add(24 * time.Hour).Truncate(24 * time.Hour).Add(8 * time.Hour)
	updatedAt := hour.Add(55 * time.Minute)
	fields := []string{"close", domain.FieldFundingCount}
	h := newFundingFixHarness(t, updatedAt.Add(time.Minute),
		[]fetchplan.TaskGroup{swapGroup("ds_count_15m", "15m", domain.IngestStreaming, fields, "BTC-USDT")},
		[]domain.CollectionTask{swapTask("t_count_15m", "ds_count_15m", "15m", domain.IngestStreaming, true, fields)},
	)
	ctx := context.Background()

	// 1. 0 费率晚公布（OldValue=NewValue=0, OldCount=0->NewCount=1）通过 Tasks 路径命中并建作业。
	jobs, err := h.backfiller.SubmitFundingFixes(ctx, "crypto", []marketfetch.FundingFix{{
		Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: hour, UpdatedAt: updatedAt,
		OldValue: 0, NewValue: 0, OldCount: 0, NewCount: 1,
	}})
	require.NoError(t, err)
	require.Len(t, jobs, 1)

	// 2. Tasks 为 nil 时回落到 planFundingFields，同样能识别仅选 funding_count 的数据集。
	h.backfiller.Tasks = nil
	h.now = updatedAt.Add(time.Hour + time.Minute)
	jobs2, err := h.backfiller.SubmitFundingFixes(ctx, "crypto", []marketfetch.FundingFix{{
		Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: hour.Add(time.Hour), UpdatedAt: updatedAt.Add(time.Hour),
		OldValue: 0, NewValue: 0, OldCount: 0, NewCount: 1,
	}})
	require.NoError(t, err)
	require.Len(t, jobs2, 1)

	// 3. 仅选 funding_count 的 seed 作业必须走本地执行端，不得切到 SCF。
	barStart := hour.Add(-2 * time.Hour)
	barEnd := barStart.Add(15 * time.Minute)
	require.NoError(t, h.db.Backfill().CreateJob(ctx, store.BackfillJob{
		JobID: "seed-count-only", SpaceID: "crypto", Source: store.BackfillSourceSeed, Kind: store.BackfillKindGap,
		DatasetID: "ds_count_15m", Frequency: "15m", From: barStart, To: barEnd,
	}, []store.BackfillChunk{{
		DatasetID: "ds_count_15m", Frequency: "15m", SubjectID: "BTC-USDT",
		From: barStart, To: barEnd, ChunkID: "c-seed-count",
	}}))
	require.NoError(t, h.backfiller.Tick(ctx, "crypto"))
	h.backfiller.Wait()
	require.NoError(t, h.backfiller.Tick(ctx, "crypto"))
	require.NotEmpty(t, h.localInvoke.events, "仅选 funding_count 的补采必须走本地执行端")
	require.Empty(t, h.scfInvoke.events, "仅选 funding_count 的补采不得切到 SCF")
}

// P2-3 回归：只有结算次数变化（0 费率晚公布）时，只给选了 funding_count 的数据集建强制补采，
// 不给只选 funding_rate 的数据集浪费资金费查询配额；反之仅费率变化时也只触发选了 funding_rate 的数据集。
func TestSubmitFundingFixesMatchesChangedFieldOnly(t *testing.T) {
	hour := time.Now().UTC().Add(24 * time.Hour).Truncate(24 * time.Hour).Add(8 * time.Hour)
	updatedAt := hour.Add(55 * time.Minute)
	rateFields := []string{"close", domain.FieldFundingRate}
	countFields := []string{"close", domain.FieldFundingCount}
	h := newFundingFixHarness(t, updatedAt.Add(time.Minute),
		[]fetchplan.TaskGroup{
			swapGroup("ds_rate_only", "15m", domain.IngestStreaming, rateFields, "BTC-USDT"),
			swapGroup("ds_count_only", "15m", domain.IngestStreaming, countFields, "BTC-USDT"),
		},
		[]domain.CollectionTask{
			swapTask("t_rate_only", "ds_rate_only", "15m", domain.IngestStreaming, true, rateFields),
			swapTask("t_count_only", "ds_count_only", "15m", domain.IngestStreaming, true, countFields),
		},
	)
	ctx := context.Background()

	// 1. Tasks 路径：0 费率晚公布（仅 count 变，rate 不变）只命中 ds_count_only。
	jobsCount, err := h.backfiller.SubmitFundingFixes(ctx, "crypto", []marketfetch.FundingFix{{
		Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: hour, UpdatedAt: updatedAt,
		OldValue: 0, NewValue: 0, OldCount: 0, NewCount: 1,
	}})
	require.NoError(t, err)
	require.Len(t, jobsCount, 1)
	job1, _, err := h.db.Backfill().GetJob(ctx, jobsCount[0])
	require.NoError(t, err)
	require.Equal(t, "ds_count_only", job1.DatasetID)

	// 2. Tasks 路径：同次数费率修正（仅 rate 变，count 不变）只命中 ds_rate_only。
	jobsRate, err := h.backfiller.SubmitFundingFixes(ctx, "crypto", []marketfetch.FundingFix{{
		Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: hour, UpdatedAt: updatedAt,
		OldValue: 0.0001, NewValue: 0.0002, OldCount: 1, NewCount: 1,
	}})
	require.NoError(t, err)
	require.Len(t, jobsRate, 1)
	job2, _, err := h.db.Backfill().GetJob(ctx, jobsRate[0])
	require.NoError(t, err)
	require.Equal(t, "ds_rate_only", job2.DatasetID)

	// 3. Plan 回退路径（Tasks == nil）：同样按变化字段精确筛选。
	h.backfiller.Tasks = nil
	h.now = updatedAt.Add(time.Hour + time.Minute)
	jobsPlanCount, err := h.backfiller.SubmitFundingFixes(ctx, "crypto", []marketfetch.FundingFix{{
		Market: "binance-swap", ProviderSymbol: "BTCUSDT", Hour: hour.Add(time.Hour), UpdatedAt: updatedAt.Add(time.Hour),
		OldValue: 0, NewValue: 0, OldCount: 0, NewCount: 1,
	}})
	require.NoError(t, err)
	require.Len(t, jobsPlanCount, 1)
	job3, _, err := h.db.Backfill().GetJob(ctx, jobsPlanCount[0])
	require.NoError(t, err)
	require.Equal(t, "ds_count_only", job3.DatasetID)
}
