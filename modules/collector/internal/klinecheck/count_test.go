package klinecheck

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/store"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-go/client"
)

// countingRows 在 fakeRows 之上提供按标的计数，并记录哪些标的真的被读了行。
type countingRows struct {
	*fakeRows
	countCalls int
	readSubs   map[string]int
	countErr   error
}

func newCountingRows(missing map[string]map[int64]bool) *countingRows {
	return &countingRows{fakeRows: &fakeRows{missing: missing}, readSubs: map[string]int{}}
}

func (c *countingRows) CountTimeSeriesRows(_ context.Context, req *storagepb.CountTimeSeriesRowsReq, _ ...client.Option) (*storagepb.CountTimeSeriesRowsRsp, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.countCalls++
	if c.countErr != nil {
		return nil, c.countErr
	}
	start, _ := time.Parse(time.RFC3339, req.GetTimeRange().GetStartTime())
	end, _ := time.Parse(time.RFC3339, req.GetTimeRange().GetEndTime())
	// 夹具只造了范围前几天的数据：从很早开始的计数（例如“范围之前有没有数据”）只数最近 7 天，不逐分钟走到 1970 年。
	if horizon := end.Add(-7 * 24 * time.Hour); start.Before(horizon) {
		start = horizon
	}
	rsp := &storagepb.CountTimeSeriesRowsRsp{RetInfo: &storagepb.RetInfo{Code: storagepb.ErrorCode_SUCCESS}}
	for _, selector := range req.GetSelectors() {
		rows := 0
		for t := start; t.Before(end); t = t.Add(time.Minute) {
			if c.has(selector.GetSubjectId(), t) {
				rows++
			}
		}
		if rows > 0 {
			rsp.Counts = append(rsp.Counts, &storagepb.SubjectRowCount{SubjectId: selector.GetSubjectId(), Rows: uint32(rows)})
		}
	}
	return rsp, nil
}

func (c *countingRows) ReadTimeSeriesRows(ctx context.Context, req *storagepb.ReadTimeSeriesRowsReq, opts ...client.Option) (*storagepb.ReadTimeSeriesRowsRsp, error) {
	c.mu.Lock()
	for _, selector := range req.GetSelectors() {
		c.readSubs[selector.GetSubjectId()]++
	}
	c.mu.Unlock()
	return c.fakeRows.ReadTimeSeriesRows(ctx, req, opts...)
}

func (c *countingRows) readSubjects() []string {
	out := make([]string, 0, len(c.readSubs))
	for subject := range c.readSubs {
		out = append(out, subject)
	}
	sort.Strings(out)
	return out
}

// 先比对根数：只有根数对不上的标的读行，结果与逐行比对一致。
func TestCheckCountsFirstAndReadsOnlySubjectsWithMissingBars(t *testing.T) {
	base := time.Date(2026, 10, 12, 8, 0, 0, 0, time.UTC)
	records := []*store.FetchPlanRecord{record(t, 1, store.FetchPlanApplied, base.Unix(), "BTC-USDT", "ETH-USDT", "SOL-USDT")}
	missing := map[string]map[int64]bool{}
	markMissingIn(missing, "ETH-USDT", base.Add(3*time.Minute), base.Add(5*time.Minute))
	request := Request{SpaceID: "crypto", From: base, To: base.Add(20 * time.Minute)}
	now := func() time.Time { return base.Add(time.Hour) }

	counted := newCountingRows(missing)
	result, err := (&Checker{Timeline: fakePlans{records}, Rows: counted, Now: now}).Check(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, []string{"ETH-USDT"}, counted.readSubjects(), "根数齐全的标的不读行")
	require.Equal(t, 1, counted.countCalls, "三个标的合成一次计数")

	rows := &fakeRows{missing: missing}
	expected, err := (&Checker{Timeline: fakePlans{records}, Rows: rows, Now: now}).Check(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, expected, result, "与逐行比对的结果一致")
	require.Equal(t, 2, result.Missing)
	require.Equal(t, 60, result.Expected)
}

// 区间内有已确认行情源缺失的标的不走计数快路径，读行后扣除确实缺失的已确认 K 线，只报其余缺口。
func TestCheckSubtractsConfirmedAbsencesAfterReadingRows(t *testing.T) {
	base := time.Date(2026, 10, 12, 8, 0, 0, 0, time.UTC)
	records := []*store.FetchPlanRecord{record(t, 1, store.FetchPlanApplied, base.Unix(), "BTC-USDT", "ETH-USDT")}
	missing := map[string]map[int64]bool{}
	markMissingIn(missing, "BTC-USDT", base.Add(2*time.Minute), base.Add(3*time.Minute))
	markMissingIn(missing, "ETH-USDT", base.Add(2*time.Minute), base.Add(4*time.Minute))
	repo := openBackfillStore(t)
	require.NoError(t, repo.AddAbsences(context.Background(), []store.SourceAbsence{
		{SpaceID: "crypto", DatasetID: "ds", Frequency: "1m", SubjectID: "BTC-USDT", From: base.Add(2 * time.Minute), To: base.Add(3 * time.Minute), Bars: 1},
		{SpaceID: "crypto", DatasetID: "ds", Frequency: "1m", SubjectID: "ETH-USDT", From: base.Add(2 * time.Minute), To: base.Add(3 * time.Minute), Bars: 1},
	}))
	counted := newCountingRows(missing)
	result, err := (&Checker{Timeline: fakePlans{records}, Rows: counted, Absences: repo, Now: func() time.Time { return base.Add(time.Hour) }}).Check(context.Background(),
		Request{SpaceID: "crypto", From: base, To: base.Add(10 * time.Minute)})
	require.NoError(t, err)
	require.Equal(t, []string{"BTC-USDT", "ETH-USDT"}, counted.readSubjects(), "两个标的都有已确认缺失，都读行")
	require.Equal(t, 2, result.Absent)
	require.Equal(t, 1, result.Missing)
	require.Len(t, result.Gaps, 1)
	require.True(t, result.Gaps[0].From.Equal(base.Add(3*time.Minute)))
}

// 已确认缺失的那根后来补上了（收市后整天重取、强制重拉），同一标的另一根真的缺：根数恰好等于“应有 - 已确认缺失”。
// 有已确认缺失的标的一律读行，不能按根数判齐全，否则这处真实缺口被漏掉，自动补采随即推进水位、以后再也发现不了。
func TestCheckReadsRowsWhenConfirmedAbsenceWasRefilled(t *testing.T) {
	base := time.Date(2026, 10, 12, 8, 0, 0, 0, time.UTC)
	records := []*store.FetchPlanRecord{record(t, 1, store.FetchPlanApplied, base.Unix(), "BTC-USDT")}
	missing := map[string]map[int64]bool{}
	markMissingIn(missing, "BTC-USDT", base.Add(5*time.Minute), base.Add(6*time.Minute))
	repo := openBackfillStore(t)
	require.NoError(t, repo.AddAbsences(context.Background(), []store.SourceAbsence{
		{SpaceID: "crypto", DatasetID: "ds", Frequency: "1m", SubjectID: "BTC-USDT", From: base.Add(2 * time.Minute), To: base.Add(3 * time.Minute), Bars: 1},
	}))
	request := Request{SpaceID: "crypto", From: base, To: base.Add(10 * time.Minute)}
	now := func() time.Time { return base.Add(time.Hour) }

	counted := newCountingRows(missing)
	result, err := (&Checker{Timeline: fakePlans{records}, Rows: counted, Absences: repo, Now: now}).Check(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, []string{"BTC-USDT"}, counted.readSubjects(), "有已确认缺失的标的读行")
	require.Equal(t, 1, result.Missing)
	require.Zero(t, result.Absent, "补上的那根不再算已确认缺失")
	require.Len(t, result.Gaps, 1)
	require.True(t, result.Gaps[0].From.Equal(base.Add(5*time.Minute)))

	expected, err := (&Checker{Timeline: fakePlans{records}, Rows: &fakeRows{missing: missing}, Absences: repo, Now: now}).Check(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, expected, result, "与逐行比对的结果一致")
}

// 计数失败（例如 Storage 还没升级）时退回逐行比对，检查照常完成。
func TestCheckFallsBackToRowReadsWhenCountingFails(t *testing.T) {
	base := time.Date(2026, 10, 12, 8, 0, 0, 0, time.UTC)
	records := []*store.FetchPlanRecord{record(t, 1, store.FetchPlanApplied, base.Unix(), "BTC-USDT", "ETH-USDT")}
	missing := map[string]map[int64]bool{}
	markMissingIn(missing, "ETH-USDT", base.Add(3*time.Minute), base.Add(4*time.Minute))
	counted := newCountingRows(missing)
	counted.countErr = errors.New("unknown method CountTimeSeriesRows")
	result, err := (&Checker{Timeline: fakePlans{records}, Rows: counted, Now: func() time.Time { return base.Add(time.Hour) }}).Check(context.Background(),
		Request{SpaceID: "crypto", From: base, To: base.Add(10 * time.Minute)})
	require.NoError(t, err)
	require.Equal(t, []string{"BTC-USDT", "ETH-USDT"}, counted.readSubjects())
	require.Equal(t, 1, result.Missing)

	// 深度检查要校验字段，不走计数。
	deep := newCountingRows(missing)
	_, err = (&Checker{Timeline: fakePlans{records}, Rows: deep, Now: func() time.Time { return base.Add(time.Hour) }}).Check(context.Background(),
		Request{SpaceID: "crypto", From: base, To: base.Add(10 * time.Minute), Deep: true})
	require.NoError(t, err)
	require.Zero(t, deep.countCalls)
}

func markMissingIn(missing map[string]map[int64]bool, subject string, from, to time.Time) {
	if missing[subject] == nil {
		missing[subject] = map[int64]bool{}
	}
	for t := from; t.Before(to); t = t.Add(time.Minute) {
		missing[subject][t.Unix()] = true
	}
}
