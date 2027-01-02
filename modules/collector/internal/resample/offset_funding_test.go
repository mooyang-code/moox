package resample

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/storagesource"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/taskresult"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/stretchr/testify/require"
)

func cryptoFundingSourceInfo() storagesource.DatasetInfo {
	cols := cryptoColumnTypes()
	cols["funding_rate"] = storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE
	return storagesource.DatasetInfo{
		DataSourceID:     "binance",
		Alignment:        "epoch_utc",
		ColumnTypes:      cols,
		ColumnAttributes: map[string]map[string]string{"funding_rate": {"fill": "zero"}},
		Attributes:       map[string]string{"market_type": "swap"},
		SubjectTags:      []string{"binance_swap"},
	}
}

func (f *fakeStorage) putFundingSource(space, dataset, subject, freq, tag string, at time.Time, open, high, low, closeValue, volume, quote float64, trades int64, funding *float64) {
	fields := []*storagepb.FieldValue{
		doubleField("open", open),
		doubleField("high", high),
		doubleField("low", low),
		doubleField("close", closeValue),
		doubleField("volume", volume),
		doubleField("quote_volume", quote),
		intField("trade_num", trades),
	}
	if funding != nil {
		fields = append(fields, doubleField("funding_rate", *funding))
	} else {
		fields = append(fields, nullField("funding_rate"))
	}
	row := &storagepb.Row{
		Key:    rowKey(space, dataset, subject, freq, at, tag),
		Fields: fields,
	}
	f.rows[keyText(row.GetKey())] = row
}

func doubleFieldOf(row *storagepb.Row, name string) (float64, bool) {
	for _, field := range row.GetFields() {
		if field.GetFieldId() == name {
			if _, isNull := field.GetValue().GetValue().(*storagepb.TypedValue_NullValue); isNull {
				return 0, false
			}
			return field.GetValue().GetDoubleValue(), true
		}
	}
	return 0, false
}

func ptrFloat64(v float64) *float64 { return &v }

// 带偏移的 SourceTimes 测试：15m -> 1h@15m 的 08:15~09:15 桶应返回 08:15、08:30、08:45、09:00 四根。
func TestOffsetTaskSourceTimes(t *testing.T) {
	task := makeTaskWithSource(t, "crypto", "15m", "1h@15m", cryptoFundingSourceInfo())
	bucket, ok, err := task.Clock.BucketAt(utc("2026-10-21T08:40:00Z"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, utc("2026-10-21T08:15:00Z"), bucket.Start)
	require.Equal(t, utc("2026-10-21T09:15:00Z"), bucket.End)

	times, err := task.Clock.SourceTimes(bucket, task.Source.Duration)
	require.NoError(t, err)
	require.Equal(t, []time.Time{
		utc("2026-10-21T08:15:00Z"),
		utc("2026-10-21T08:30:00Z"),
		utc("2026-10-21T08:45:00Z"),
		utc("2026-10-21T09:00:00Z"),
	}, times)
}

// 端到端 15m -> 1h@15m（3 天历史作业 + Catalog 建列）：
//   - 目标列带 fill=zero，频率为 1h@15m；
//   - 3 天每个标的每天 24 根（共 72 根），开盘分钟全为 15；
//   - OHLCV 精确等于主窗口 [start, start+1h) 四根 15m 的聚合；
//   - funding_rate 精确等于平移窗口 [start-15m, start+45m)（同序号整点桶）四根 15m 之和（含正负结算）；
//   - 补历史首根缺更早 00:00 行时，仅 funding_rate 为 NULL、OHLCV 照常写出。
func TestEndToEnd15mTo1hAt15mThreeDaysWithShiftedFundingAndFillZero(t *testing.T) {
	ctx := context.Background()
	mgr := openState(t)
	storage := newFakeStorage()
	sourceInfo := cryptoFundingSourceInfo()

	// 1. Catalog 建目标数据集并验证 funding_rate 带 fill=zero。
	meta := newCatalogMetadataFake("")
	catalog := &Catalog{Metadata: meta, View: catalogViewStateFake{metadata: meta}}
	taskRow := domain.CollectionTask{
		SpaceID:         "crypto",
		TaskID:          "task-offset-1h15",
		TaskName:        "永续 1h@15m",
		DataType:        "kline_resample",
		CollectParams:   `{"source_dataset_id":"dataset_src","source_frequency":"15m","source_series_tag":"venue:binance","target_frequency":"1h@15m"}`,
		Enabled:         true,
		PrepareState:    domain.PrepareStateReady,
		ResultDatasetID: taskresult.ResultIDs("task-offset-1h15").DatasetID,
	}
	parsedParams, err := domain.ParseCollectParams(taskRow.CollectParams, taskRow.DataType)
	require.NoError(t, err)
	require.NoError(t, catalog.PrepareTarget(ctx, taskRow, parsedParams, sourceInfo))
	require.Equal(t, "1h@15m", meta.datasets[taskRow.ResultDatasetID].GetFrequency())
	var fundingCol *storagepb.DatasetColumn
	for _, col := range meta.datasetColumns[taskRow.ResultDatasetID] {
		if col.GetColumnName() == "funding_rate" {
			fundingCol = col
		}
	}
	require.NotNil(t, fundingCol)
	require.Equal(t, map[string]string{"fill": "zero"}, fundingCol.GetAttributes())

	require.NoError(t, mgr.Tasks().Create(ctx, taskRow))

	// 2. 铺设 3 天 15m 源数据：[day0 00:00, day3 00:15)，额外留出无 00:00 的标的 ETH-NO-HEAD 测试首根缺更早行。
	day0 := utc("2026-10-01T00:00:00Z")
	day3 := day0.Add(72 * time.Hour)
	subjects := []string{"BTC-USDT", "ETH-USDT"}
	// 整点结算值函数：00:00 正值、08:00 负值、16:00 正值，其余小时为 0，便于逐根反算验证。
	settlementAt := func(subject string, at time.Time) float64 {
		if at.Minute() != 0 {
			return 0
		}
		sign := 1.0
		if subject == "ETH-USDT" {
			sign = 2.0
		}
		switch at.Hour() {
		case 0:
			return 0.0001 * sign
		case 8:
			return -0.00025 * sign
		case 16:
			return 0.00015 * sign
		default:
			return 0
		}
	}
	for at := day0; at.Before(day3.Add(15 * time.Minute)); at = at.Add(15 * time.Minute) {
		step := int(at.Sub(day0) / (15 * time.Minute))
		for _, subject := range subjects {
			// ETH-USDT 故意不放 day0 00:00，验证第一根 00:15 缺平移窗口首行时仅 funding_rate 为 NULL。
			if subject == "ETH-USDT" && at.Equal(day0) {
				continue
			}
			base := 100.0 + float64(step)
			fr := settlementAt(subject, at)
			storage.putFundingSource("crypto", "dataset_src", subject, "15m", "venue:binance", at,
				base, base+2, base-1, base+0.5, 10, 100, 5, &fr)
		}
	}

	// 3. 提交 3 天历史作业 [day0 00:15, day3 00:15) 并推进至完成。
	rt, err := NewTaskForSource(taskRow, sourceInfo)
	require.NoError(t, err)
	now := day3.Add(time.Hour)
	job, created, err := SubmitJob(ctx, mgr.Resample(), rt, SubmitJobRequest{
		SpaceID: "crypto", TaskID: taskRow.TaskID, RequestID: "e2e-3days",
		Start: day0.Add(15 * time.Minute), End: day3.Add(15 * time.Minute),
	}, func() string { return "job-3days" }, now)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, 72, job.TotalBuckets, "3 天应恰好 72 个 1h@15m 桶")

	engine := &Engine{Primary: storage, Markers: storage, State: mgr.Resample(), Now: func() time.Time { return now }}
	runner := &JobRunner{
		State: mgr.Resample(), Tasks: mgr.Tasks(),
		Source: fakeSource{subjects: subjects, info: sourceInfo},
		Engine: engine,
		Config: JobRunnerConfig{BucketsPerRound: 24, MaxJobsPerRound: 4},
	}
	for round := 0; round < 5; round++ {
		require.NoError(t, runner.Tick(ctx, now))
	}
	finishedJob, err := mgr.Resample().GetJob(ctx, "crypto", job.JobID)
	require.NoError(t, err)
	require.Equal(t, store.ResampleJobSucceeded, finishedJob.Status)
	require.Equal(t, 72, finishedJob.DoneBuckets)

	// 4. 逐天逐根验证：每天 24 根、开盘全在 xx:15、OHLCV 与平移资金费逐根一致。
	for _, subject := range subjects {
		perDay := map[string]int{}
		for h := 0; h < 72; h++ {
			barStart := day0.Add(time.Duration(h)*time.Hour + 15*time.Minute)
			require.Equal(t, 15, barStart.Minute())
			row := storage.target("crypto", taskRow.ResultDatasetID, subject, "1h@15m", "venue:binance", barStart)
			require.NotNil(t, row, "%s %s", subject, barStart)
			perDay[barStart.Format("2006-01-02")]++

			firstStep := int(barStart.Sub(day0) / (15 * time.Minute))
			lastStep := firstStep + 3
			openVal, ok := doubleFieldOf(row, "open")
			require.True(t, ok)
			require.InDelta(t, 100.0+float64(firstStep), openVal, 1e-9)
			highVal, ok := doubleFieldOf(row, "high")
			require.True(t, ok)
			require.InDelta(t, 100.0+float64(lastStep)+2, highVal, 1e-9)
			lowVal, ok := doubleFieldOf(row, "low")
			require.True(t, ok)
			require.InDelta(t, 100.0+float64(firstStep)-1, lowVal, 1e-9)
			closeVal, ok := doubleFieldOf(row, "close")
			require.True(t, ok)
			require.InDelta(t, 100.0+float64(lastStep)+0.5, closeVal, 1e-9)
			volVal, ok := doubleFieldOf(row, "volume")
			require.True(t, ok)
			require.InDelta(t, 40.0, volVal, 1e-9)

			frVal, frPresent := doubleFieldOf(row, "funding_rate")
			if subject == "ETH-USDT" && h == 0 {
				require.False(t, frPresent, "首根缺 00:00 更早行时仅 funding_rate 为 NULL")
				continue
			}
			require.True(t, frPresent, "%s %s funding_rate 应有值", subject, barStart)
			// 同序号整点桶：barStart = xx:15 -> 对应整点 xx:00 的结算。
			wantFunding := settlementAt(subject, barStart.Add(-15*time.Minute))
			require.InDelta(t, wantFunding, frVal, 1e-12, "%s %s", subject, barStart)
		}
		require.Equal(t, map[string]int{"2026-10-01": 24, "2026-10-02": 24, "2026-10-03": 24}, perDay)
	}
}

// 逐级合成 1h@15m -> 4h@15m（Δ = 0）：资金费等于桶内四根源 1h@15m 之和。
func TestChainedOffset1hAt15mTo4hAt15mSumsFundingWithZeroDelta(t *testing.T) {
	storage := newFakeStorage()
	sourceInfo := cryptoFundingSourceInfo()
	task := makeTaskWithSource(t, "crypto", "1h@15m", "4h@15m", sourceInfo)
	require.Equal(t, time.Duration(0), task.Spec.ShiftDelta())

	bucket, ok, err := task.Clock.BucketAt(utc("2026-10-21T08:15:00Z"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, utc("2026-10-21T08:15:00Z"), bucket.Start)
	require.Equal(t, utc("2026-10-21T12:15:00Z"), bucket.End)

	rates := []float64{0.0001, -0.00025, 0.0, 0.00005}
	for i, rate := range rates {
		at := bucket.Start.Add(time.Duration(i) * time.Hour)
		storage.putFundingSource("crypto", "dataset_src", "BTC", "1h@15m", "venue:binance", at,
			100+float64(i), 110+float64(i), 90+float64(i), 105+float64(i), 10, 1000, 50, ptrFloat64(rate))
	}

	engine := &Engine{Primary: storage}
	res, err := engine.RunBucket(context.Background(), task, bucket, []string{"BTC"})
	require.NoError(t, err)
	require.Equal(t, 1, res.Written)

	row := storage.target("crypto", "dataset_task", "BTC", "4h@15m", "venue:binance", bucket.Key)
	require.NotNil(t, row)
	fr, ok := doubleFieldOf(row, "funding_rate")
	require.True(t, ok)
	require.InDelta(t, -0.0001, fr, 1e-12)
}

// 源行 funding_rate 为空、平移窗口缺行、平移窗口含 SourceAbsence（仅平移区缺失或重叠区缺失）以及无偏移含 SourceAbsence 时，
// 仅 funding_rate 输出 NULL，OHLCV 等其余列照常写出。
func TestShiftedFundingOutputsNullOnMissingNullOrAbsentSourceRows(t *testing.T) {
	ctx := context.Background()
	sourceInfo := cryptoFundingSourceInfo()
	task := makeTaskWithSource(t, "crypto", "15m", "1h@15m", sourceInfo)
	bucket, _, err := task.Clock.BucketAt(utc("2026-10-21T08:15:00Z"))
	require.NoError(t, err)

	seedAllFive := func(s *fakeStorage, subject string, funding [5]*float64) {
		// 08:00, 08:15, 08:30, 08:45, 09:00
		for i := 0; i < 5; i++ {
			at := utc("2026-10-21T08:00:00Z").Add(time.Duration(i) * 15 * time.Minute)
			s.putFundingSource("crypto", "dataset_src", subject, "15m", "venue:binance", at,
				100+float64(i), 105+float64(i), 95+float64(i), 101+float64(i), 10, 100, 2, funding[i])
		}
	}

	t.Run("null funding_rate in source row", func(t *testing.T) {
		storage := newFakeStorage()
		seedAllFive(storage, "BTC", [5]*float64{nil, ptrFloat64(0), ptrFloat64(0), ptrFloat64(0), ptrFloat64(0)})
		res, err := (&Engine{Primary: storage}).RunBucket(ctx, task, bucket, []string{"BTC"})
		require.NoError(t, err)
		require.Equal(t, 1, res.Written)
		row := storage.target("crypto", "dataset_task", "BTC", "1h@15m", "venue:binance", bucket.Key)
		require.NotNil(t, row)
		require.InDelta(t, 105.0, closeOf(row), 1e-9, "OHLCV 照常写出")
		_, ok := doubleFieldOf(row, "funding_rate")
		require.False(t, ok, "任一源行 funding_rate 为 NULL 时目标 funding_rate 必须为 NULL")
	})

	t.Run("missing earlier shifted bar (no 08:00)", func(t *testing.T) {
		storage := newFakeStorage()
		seedAllFive(storage, "BTC", [5]*float64{ptrFloat64(0.0001), ptrFloat64(0), ptrFloat64(0), ptrFloat64(0), ptrFloat64(0)})
		delete(storage.rows, keyText(rowKey("crypto", "dataset_src", "BTC", "15m", utc("2026-10-21T08:00:00Z"), "venue:binance")))
		res, err := (&Engine{Primary: storage}).RunBucket(ctx, task, bucket, []string{"BTC"})
		require.NoError(t, err)
		require.Equal(t, 1, res.Written)
		row := storage.target("crypto", "dataset_task", "BTC", "1h@15m", "venue:binance", bucket.Key)
		require.NotNil(t, row)
		require.InDelta(t, 105.0, closeOf(row), 1e-9)
		_, ok := doubleFieldOf(row, "funding_rate")
		require.False(t, ok)
	})

	t.Run("confirmed SourceAbsence on shifted-only bar 08:00", func(t *testing.T) {
		storage := newFakeStorage()
		seedAllFive(storage, "BTC", [5]*float64{ptrFloat64(0.0001), ptrFloat64(0), ptrFloat64(0), ptrFloat64(0), ptrFloat64(0)})
		delete(storage.rows, keyText(rowKey("crypto", "dataset_src", "BTC", "15m", utc("2026-10-21T08:00:00Z"), "venue:binance")))
		absences := fakeAbsences{absences: []store.SourceAbsence{
			{SubjectID: "BTC", From: utc("2026-10-21T08:00:00Z"), To: utc("2026-10-21T08:15:00Z")},
		}}
		res, err := (&Engine{Primary: storage, Absences: absences}).RunBucket(ctx, task, bucket, []string{"BTC"})
		require.NoError(t, err)
		require.Equal(t, 1, res.Written)
		row := storage.target("crypto", "dataset_task", "BTC", "1h@15m", "venue:binance", bucket.Key)
		require.NotNil(t, row)
		require.InDelta(t, 105.0, closeOf(row), 1e-9)
		_, ok := doubleFieldOf(row, "funding_rate")
		require.False(t, ok, "08:00 确认缺失时不得把其余三根的 0 加成 0")
	})

	t.Run("confirmed SourceAbsence on overlapping bar 08:30 (len(rows)==len(expected) trap)", func(t *testing.T) {
		storage := newFakeStorage()
		// 读出 08:00、08:15、08:45、09:00 共 4 行（与 len(expected)==4 相同！），但主窗口缺 08:30（确认缺失）。
		// 必须靠 hasAllTimes 识别主窗口不全并查询 Absences，用主窗口其余 3 根写出 OHLCV，同时 funding_rate 为 NULL。
		seedAllFive(storage, "BTC", [5]*float64{ptrFloat64(0.0001), ptrFloat64(0), ptrFloat64(0), ptrFloat64(0), ptrFloat64(0)})
		delete(storage.rows, keyText(rowKey("crypto", "dataset_src", "BTC", "15m", utc("2026-10-21T08:30:00Z"), "venue:binance")))
		absences := fakeAbsences{absences: []store.SourceAbsence{
			{SubjectID: "BTC", From: utc("2026-10-21T08:30:00Z"), To: utc("2026-10-21T08:45:00Z")},
		}}
		res, err := (&Engine{Primary: storage, Absences: absences}).RunBucket(ctx, task, bucket, []string{"BTC"})
		require.NoError(t, err)
		require.Equal(t, 1, res.Written)
		row := storage.target("crypto", "dataset_task", "BTC", "1h@15m", "venue:binance", bucket.Key)
		require.NotNil(t, row)
		vol, ok := doubleFieldOf(row, "volume")
		require.True(t, ok)
		require.InDelta(t, 30.0, vol, 1e-9, "主窗口剔除确认缺失 08:30 后用其余 3 根合成")
		_, frOk := doubleFieldOf(row, "funding_rate")
		require.False(t, frOk, "平移窗口缺确认缺失的 08:30 时 funding_rate 必须为 NULL")
	})

	t.Run("unshifted 15m -> 1h with SourceAbsence on 08:00 outputs NULL funding_rate", func(t *testing.T) {
		storage := newFakeStorage()
		unshifted := makeTaskWithSource(t, "crypto", "15m", "1h", sourceInfo)
		b, _, err := unshifted.Clock.BucketAt(utc("2026-10-21T08:00:00Z"))
		require.NoError(t, err)
		for i := 1; i < 4; i++ {
			at := utc("2026-10-21T08:00:00Z").Add(time.Duration(i) * 15 * time.Minute)
			storage.putFundingSource("crypto", "dataset_src", "BTC", "15m", "venue:binance", at,
				100, 105, 95, 101, 10, 100, 2, ptrFloat64(0))
		}
		absences := fakeAbsences{absences: []store.SourceAbsence{
			{SubjectID: "BTC", From: utc("2026-10-21T08:00:00Z"), To: utc("2026-10-21T08:15:00Z")},
		}}
		res, err := (&Engine{Primary: storage, Absences: absences}).RunBucket(ctx, unshifted, b, []string{"BTC"})
		require.NoError(t, err)
		require.Equal(t, 1, res.Written)
		row := storage.target("crypto", "dataset_task", "BTC", "1h", "venue:binance", b.Key)
		require.NotNil(t, row)
		_, frOk := doubleFieldOf(row, "funding_rate")
		require.False(t, frOk, "无偏移目标缺 08:00 确认缺失源行时 funding_rate 亦须为 NULL")
	})
}

// 补写跟随：源 15m 的 08:00 那根补写（例如 funding_fix 更正资金费）后，
// 带 funding_rate 的 1h@15m 任务会把查桶区间扩为 [08:00, 08:30)，重合成 07:15 与 08:15 两根并更新 08:15 的 funding_rate；
// 不带 funding_rate 的 1h@15m 任务不扩区间，只重算 07:15 一根。
func TestBackfillTriggerFollowsShiftedFundingBarAndRecomputes0815(t *testing.T) {
	ctx := context.Background()
	mgr := openState(t)
	storage := newFakeStorage()
	sourceInfo := cryptoFundingSourceInfo()

	taskWithFunding := domain.CollectionTask{
		SpaceID: "crypto", TaskID: "rs-with-funding", TaskName: "1h@15m with funding", DataType: "kline_resample",
		CollectParams: `{"source_dataset_id":"dataset_src","source_frequency":"15m","source_series_tag":"venue:binance","target_frequency":"1h@15m"}`,
		Enabled:       true, PrepareState: domain.PrepareStateReady, ResultDatasetID: "dataset_rs_funding",
	}
	taskNoFunding := domain.CollectionTask{
		SpaceID: "crypto", TaskID: "rs-no-funding", TaskName: "1h@15m no funding", DataType: "kline_resample",
		CollectParams: `{"source_dataset_id":"dataset_src","source_frequency":"15m","source_series_tag":"venue:binance","target_frequency":"1h@15m","output_fields":["open","high","low","close","volume"]}`,
		Enabled:       true, PrepareState: domain.PrepareStateReady, ResultDatasetID: "dataset_rs_plain",
	}
	require.NoError(t, mgr.Tasks().Create(ctx, taskWithFunding))
	require.NoError(t, mgr.Tasks().Create(ctx, taskNoFunding))

	// 先铺设 07:00~09:15 的 15m 源数据（08:00 资金费旧值为 0），先合成出 08:15 的旧结果（funding_rate=0）。
	for at := utc("2026-10-21T07:00:00Z"); at.Before(utc("2026-10-21T09:15:00Z")); at = at.Add(15 * time.Minute) {
		storage.putFundingSource("crypto", "dataset_src", "BTC", "15m", "venue:binance", at, 100, 105, 95, 102, 10, 100, 3, ptrFloat64(0))
	}
	rt, err := NewTaskForSource(taskWithFunding, sourceInfo)
	require.NoError(t, err)
	engine := &Engine{Primary: storage, Markers: storage, State: mgr.Resample()}
	b0815, _, err := rt.Clock.BucketAt(utc("2026-10-21T08:15:00Z"))
	require.NoError(t, err)
	_, err = engine.RunBucket(ctx, rt, b0815, []string{"BTC"})
	require.NoError(t, err)
	oldFR, ok := doubleFieldOf(storage.target("crypto", "dataset_rs_funding", "BTC", "1h@15m", "venue:binance", utc("2026-10-21T08:15:00Z")), "funding_rate")
	require.True(t, ok)
	require.InDelta(t, 0.0, oldFR, 1e-12)

	// 模拟资金费更正：更新 08:00 这根 15m 的 funding_rate 为 0.00035 并投递 [08:00, 08:15) 补写事件（来源 funding_fix）。
	storage.putFundingSource("crypto", "dataset_src", "BTC", "15m", "venue:binance", utc("2026-10-21T08:00:00Z"), 100, 105, 95, 102, 10, 100, 3, ptrFloat64(0.00035))
	confirmed := utc("2026-10-21T09:56:00Z")
	src := fakeSource{subjects: []string{"BTC"}, info: sourceInfo}
	trigger := &BackfillTrigger{
		Index:       &TaskIndex{Tasks: mgr.Tasks(), Source: src},
		State:       mgr.Resample(),
		SettleAfter: time.Minute,
		Now:         func() time.Time { return confirmed },
	}
	require.NoError(t, trigger.OnBackfilled(ctx, "crypto", "kbf-funding-fix-1", &eventpb.CollectorKlineBackfilled{
		DatasetId: "dataset_src", Frequency: "15m", SubjectIds: []string{"BTC"},
		Start: utc("2026-10-21T08:00:00Z").Unix(), End: utc("2026-10-21T08:15:00Z").Unix(),
		Origin: "funding_fix", ConfirmedAt: confirmed.UnixMilli(),
	}))

	// 校验含 funding_rate 任务的作业覆盖 07:15 与 08:15 两桶（[07:15, 09:15)）。
	fundingJobs, err := mgr.Resample().ListJobs(ctx, "crypto", taskWithFunding.TaskID, "", 10)
	require.NoError(t, err)
	require.Len(t, fundingJobs, 1)
	require.Equal(t, utc("2026-10-21T07:15:00Z"), fundingJobs[0].Start)
	require.Equal(t, utc("2026-10-21T09:15:00Z"), fundingJobs[0].End)
	require.Equal(t, 2, fundingJobs[0].TotalBuckets)

	// 校验不含 funding_rate 任务的作业仅覆盖 07:15 一桶（[07:15, 08:15)）。
	plainJobs, err := mgr.Resample().ListJobs(ctx, "crypto", taskNoFunding.TaskID, "", 10)
	require.NoError(t, err)
	require.Len(t, plainJobs, 1)
	require.Equal(t, utc("2026-10-21T07:15:00Z"), plainJobs[0].Start)
	require.Equal(t, utc("2026-10-21T08:15:00Z"), plainJobs[0].End)
	require.Equal(t, 1, plainJobs[0].TotalBuckets)

	// 执行历史作业，验证 08:15 的 funding_rate 被重合成更新为 0.00035。
	runNow := confirmed.Add(2 * time.Minute)
	runner := &JobRunner{State: mgr.Resample(), Tasks: mgr.Tasks(), Source: src, Engine: engine}
	require.NoError(t, runner.Tick(ctx, runNow))
	newFR, ok := doubleFieldOf(storage.target("crypto", "dataset_rs_funding", "BTC", "1h@15m", "venue:binance", utc("2026-10-21T08:15:00Z")), "funding_rate")
	require.True(t, ok)
	require.InDelta(t, 0.00035, newFR, 1e-12, "08:00 补写后 08:15 目标根必须重合成并更新 funding_rate")
}

// 实时事件主路径与兜底检查：1h@15m 目标桶在 xx:15 收盘（收到源 09:00 15m 完成事件）时立即合成并上报完成标记，
// 且兜底检查同样按 xx:15 收盘口径补齐并上报完成标记。
func TestRealtimePeriodTriggerAndFallbackCloseAtMinute15(t *testing.T) {
	ctx := context.Background()
	mgr := openState(t)
	storage := newFakeStorage()
	sourceInfo := cryptoFundingSourceInfo()
	src := fakeSource{subjects: []string{"BTC"}, info: sourceInfo}

	taskRow := domain.CollectionTask{
		SpaceID: "crypto", TaskID: "task-rt-1h15", TaskName: "realtime 1h@15m", DataType: "kline_resample",
		CollectParams: `{"source_dataset_id":"dataset_src","source_frequency":"15m","source_series_tag":"venue:binance","target_frequency":"1h@15m"}`,
		Enabled:       true, PrepareState: domain.PrepareStateReady, ResultDatasetID: "dataset_rt_1h15",
	}
	require.NoError(t, mgr.Tasks().Create(ctx, taskRow))

	// 铺设 08:00 ~ 10:15 的 15m 源数据，08:00 结算 0.0002，09:00 结算 -0.0001。
	for at := utc("2026-10-21T08:00:00Z"); at.Before(utc("2026-10-21T10:15:00Z")); at = at.Add(15 * time.Minute) {
		fr := 0.0
		if at.Equal(utc("2026-10-21T08:00:00Z")) {
			fr = 0.0002
		} else if at.Equal(utc("2026-10-21T09:00:00Z")) {
			fr = -0.0001
		}
		storage.putFundingSource("crypto", "dataset_src", "BTC", "15m", "venue:binance", at, 100, 110, 90, 105, 10, 1000, 5, &fr)
	}

	reportedAt := utc("2026-10-21T09:15:02Z")
	engine := &Engine{Primary: storage, Markers: storage, State: mgr.Resample(), Now: func() time.Time { return reportedAt }}
	trigger := &PeriodTrigger{Index: &TaskIndex{Tasks: mgr.Tasks(), Source: src}, Engine: engine}

	emit := func(period time.Time) {
		require.NoError(t, trigger.OnPeriod(ctx, "crypto", &eventpb.DatasetPeriodCompleted{
			DatasetId: "dataset_src", Frequency: "15m", PeriodTime: period.Unix(), Status: "complete",
			UniverseSubjectIds: []string{"BTC"}, Source: "tracker", SnapshotRef: "snap",
			CompletedAt: period.Add(15*time.Minute + 2*time.Second).UnixMilli(),
		}))
	}

	// 08:15、08:30、08:45 三根源 15m 收盘均不触发 08:15 桶。
	emit(utc("2026-10-21T08:15:00Z"))
	emit(utc("2026-10-21T08:30:00Z"))
	emit(utc("2026-10-21T08:45:00Z"))
	require.Empty(t, storage.reported)
	require.Nil(t, storage.target("crypto", "dataset_rt_1h15", "BTC", "1h@15m", "venue:binance", utc("2026-10-21T08:15:00Z")))

	// 09:00 这根 15m 在 09:15 收盘：立即触发 08:15~09:15 桶合成并上报完成标记。
	emit(utc("2026-10-21T09:00:00Z"))
	row := storage.target("crypto", "dataset_rt_1h15", "BTC", "1h@15m", "venue:binance", utc("2026-10-21T08:15:00Z"))
	require.NotNil(t, row)
	fr, ok := doubleFieldOf(row, "funding_rate")
	require.True(t, ok)
	require.InDelta(t, 0.0002, fr, 1e-12)
	require.Len(t, storage.reported, 1)
	require.Equal(t, "1h@15m", storage.reported[0].GetFrequency())
	require.Equal(t, utc("2026-10-21T08:15:00Z").Unix(), storage.reported[0].GetPeriodTime())
	require.Equal(t, "complete", storage.reported[0].GetStatus())

	// 09:15~10:15 桶事件未到，兜底检查在 10:17:01（收盘后过 120s 迟到容忍）将其补齐并上报完成标记。
	fallback := &Fallback{Tasks: mgr.Tasks(), Source: src, Engine: engine, Config: FallbackConfig{SpaceID: "crypto", LookbackBars: 2}}
	require.NoError(t, fallback.Tick(ctx, utc("2026-10-21T10:17:01Z")))
	row2 := storage.target("crypto", "dataset_rt_1h15", "BTC", "1h@15m", "venue:binance", utc("2026-10-21T09:15:00Z"))
	require.NotNil(t, row2)
	fr2, ok := doubleFieldOf(row2, "funding_rate")
	require.True(t, ok)
	require.InDelta(t, -0.0001, fr2, 1e-12)
	require.Len(t, storage.reported, 2)
	require.Equal(t, utc("2026-10-21T09:15:00Z").Unix(), storage.reported[1].GetPeriodTime())
}

func intFieldOf(row *storagepb.Row, name string) (int64, bool) {
	for _, field := range row.GetFields() {
		if field.GetFieldId() == name {
			if _, isNull := field.GetValue().GetValue().(*storagepb.TypedValue_NullValue); isNull {
				return 0, false
			}
			return field.GetValue().GetIntValue(), true
		}
	}
	return 0, false
}

// funding_count 重采样验证：
//   - 无偏移（15m -> 1h）按 ReduceSumInt 累加；
//   - 带偏移（15m -> 1h@15m）按 AlignEpochBucket 取同序号整点桶累加，首根缺更早行时仅 funding_count 为 NULL；
//   - Catalog 建列保留 fill=zero 属性，类型为 INT。
func TestResampleFundingCountOffsetAndZeroFill(t *testing.T) {
	ctx := context.Background()
	cols := cryptoColumnTypes()
	cols[domain.FieldFundingRate] = storagepb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE
	cols[domain.FieldFundingCount] = storagepb.FieldValueType_FIELD_VALUE_TYPE_INT
	sourceInfo := storagesource.DatasetInfo{
		DataSourceID:     "binance",
		Alignment:        "epoch_utc",
		ColumnTypes:      cols,
		ColumnAttributes: map[string]map[string]string{domain.FieldFundingRate: {"fill": "zero"}, domain.FieldFundingCount: {"fill": "zero"}},
		Attributes:       map[string]string{"market_type": "swap"},
		SubjectTags:      []string{"binance_swap"},
	}

	meta := newCatalogMetadataFake("")
	catalog := &Catalog{Metadata: meta, View: catalogViewStateFake{metadata: meta}}
	taskRow := domain.CollectionTask{
		SpaceID:         "crypto",
		TaskID:          "task-fc-1h15",
		TaskName:        "永续含结算次数 1h@15m",
		DataType:        "kline_resample",
		CollectParams:   `{"source_dataset_id":"dataset_src","source_frequency":"15m","source_series_tag":"venue:binance","target_frequency":"1h@15m","output_fields":["open","high","low","close","volume","funding_count"]}`,
		Enabled:         true,
		PrepareState:    domain.PrepareStateReady,
		ResultDatasetID: taskresult.ResultIDs("task-fc-1h15").DatasetID,
	}
	parsedParams, err := domain.ParseCollectParams(taskRow.CollectParams, taskRow.DataType)
	require.NoError(t, err)
	require.NoError(t, catalog.PrepareTarget(ctx, taskRow, parsedParams, sourceInfo))
	var fcCol *storagepb.DatasetColumn
	for _, col := range meta.datasetColumns[taskRow.ResultDatasetID] {
		if col.GetColumnName() == domain.FieldFundingCount {
			fcCol = col
		}
	}
	require.NotNil(t, fcCol)
	require.Equal(t, storagepb.FieldValueType_FIELD_VALUE_TYPE_INT, fcCol.GetValueType())
	require.Equal(t, map[string]string{"fill": "zero"}, fcCol.GetAttributes())

	storage := newFakeStorage()
	mgr := openState(t)
	base := utc("2026-10-21T08:00:00Z")
	// 放 08:00..10:00 共 9 根 15m，其中 08:00 计 1 次、09:00 计 2 次，其余为 0。
	for i := 0; i < 9; i++ {
		at := base.Add(time.Duration(i) * 15 * time.Minute)
		var cnt int64
		if at.Equal(base) {
			cnt = 1
		} else if at.Equal(base.Add(time.Hour)) {
			cnt = 2
		}
		for _, sym := range []string{"BTC", "ETH"} {
			if sym == "ETH" && at.Equal(base) {
				continue // ETH 缺 08:00，测试 08:15 桶平移窗口缺头行
			}
			row := &storagepb.Row{
				Key: rowKey("crypto", "dataset_src", sym, "15m", at, "venue:binance"),
				Fields: []*storagepb.FieldValue{
					doubleField("open", 100), doubleField("high", 110), doubleField("low", 90),
					doubleField("close", 105), doubleField("volume", 10),
					intField(domain.FieldFundingCount, cnt),
				},
			}
			storage.rows[keyText(row.GetKey())] = row
		}
	}

	rt, err := NewTaskForSource(taskRow, sourceInfo)
	require.NoError(t, err)
	eng := &Engine{Primary: storage, Markers: storage, State: mgr.Resample(), Now: func() time.Time { return base.Add(3 * time.Hour) }}

	// 08:15 桶（平移窗口 08:00~09:00）：BTC=1，ETH 缺 08:00 -> NULL。
	b1 := barclock.Bucket{Key: base.Add(15 * time.Minute), Start: base.Add(15 * time.Minute), End: base.Add(75 * time.Minute)}
	res1, err := eng.RunBucket(ctx, rt, b1, []string{"BTC", "ETH"})
	require.NoError(t, err)
	require.Equal(t, 2, res1.Written)
	rowBTC1 := storage.target("crypto", taskRow.ResultDatasetID, "BTC", "1h@15m", "venue:binance", b1.Start)
	require.NotNil(t, rowBTC1)
	gotBTC1, ok := intFieldOf(rowBTC1, domain.FieldFundingCount)
	require.True(t, ok)
	require.Equal(t, int64(1), gotBTC1)

	rowETH1 := storage.target("crypto", taskRow.ResultDatasetID, "ETH", "1h@15m", "venue:binance", b1.Start)
	require.NotNil(t, rowETH1)
	_, ok = intFieldOf(rowETH1, domain.FieldFundingCount)
	require.False(t, ok, "平移窗口缺头行时 funding_count 应为 NULL")

	// 09:15 桶（平移窗口 09:00~10:00）：BTC=2，ETH=2。
	b2 := barclock.Bucket{Key: base.Add(75 * time.Minute), Start: base.Add(75 * time.Minute), End: base.Add(135 * time.Minute)}
	res2, err := eng.RunBucket(ctx, rt, b2, []string{"BTC", "ETH"})
	require.NoError(t, err)
	require.Equal(t, 2, res2.Written)
	for _, sym := range []string{"BTC", "ETH"} {
		row := storage.target("crypto", taskRow.ResultDatasetID, sym, "1h@15m", "venue:binance", b2.Start)
		require.NotNil(t, row)
		got, has := intFieldOf(row, domain.FieldFundingCount)
		require.True(t, has)
		require.Equal(t, int64(2), got)
	}

	// 无偏移 15m -> 1h：09:00~10:00 桶 BTC=2。
	plainTask := taskRow
	plainTask.TaskID = "task-fc-1h"
	plainTask.CollectParams = `{"source_dataset_id":"dataset_src","source_frequency":"15m","source_series_tag":"venue:binance","target_frequency":"1h","output_fields":["open","high","low","close","volume","funding_count"]}`
	plainTask.ResultDatasetID = taskresult.ResultIDs("task-fc-1h").DatasetID
	rtPlain, err := NewTaskForSource(plainTask, sourceInfo)
	require.NoError(t, err)
	bPlain := barclock.Bucket{Key: base.Add(time.Hour), Start: base.Add(time.Hour), End: base.Add(2 * time.Hour)}
	resPlain, err := eng.RunBucket(ctx, rtPlain, bPlain, []string{"BTC"})
	require.NoError(t, err)
	require.Equal(t, 1, resPlain.Written)
	rowPlain := storage.target("crypto", plainTask.ResultDatasetID, "BTC", "1h", "venue:binance", bPlain.Start)
	require.NotNil(t, rowPlain)
	gotCnt, ok := intFieldOf(rowPlain, domain.FieldFundingCount)
	require.True(t, ok)
	require.Equal(t, int64(2), gotCnt)
}
