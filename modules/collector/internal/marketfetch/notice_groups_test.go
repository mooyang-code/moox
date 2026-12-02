package marketfetch

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/stretchr/testify/require"
)

func TestPlanAndPipelinePropagateNoticeGroups(t *testing.T) {
	groups := [][]string{{"处罚", "立案"}, {"回购"}}
	plan := &Plan{
		V:        1,
		Executor: PlanExecutorSCF,
		Market:   PlanMarket{MarketID: "crypto", InstrumentType: "swap", Provider: "binance", SourceID: "swap_http", MarketType: "swap"},
		Fetch:    PlanFetch{Concurrency: 4},
		Datasets: []PlanDataset{{
			DatasetID:    "ds_notice",
			Frequency:    "1h",
			LatenessS:    60,
			OutputFields: []string{"close", "notice_count", "notice_g1"},
			NoticeGroups: groups,
			Copies: []PlanCopy{{
				From:     fundingBarBase.Add(-time.Hour).Unix(),
				Hash:     "hash1",
				Count:    1,
				Subjects: []PlanSubject{{ID: "BTC-USDT", Index: 0}},
			}},
		}},
	}

	// 1. EncodePlan / DecodePlan 往返保留 notice_groups，且校验非法配置。
	encoded, err := EncodePlan(plan)
	require.NoError(t, err)
	decoded, err := DecodePlan(encoded)
	require.NoError(t, err)
	require.Equal(t, groups, decoded.Datasets[0].NoticeGroups)

	badPlan := *plan
	badPlan.Datasets = []PlanDataset{plan.Datasets[0], {
		DatasetID: "ds_notice_2", Frequency: "1h", LatenessS: 60, NoticeGroups: groups,
		Copies: plan.Datasets[0].Copies,
	}}
	require.ErrorContains(t, badPlan.Validate(), "overlaps with dataset ds_notice")

	// 旧任务停止份 [T0, q) 与新任务接力份 [q, +∞) 活跃区间不重叠，必须放行。
	handoffAt := fundingBarBase.Add(24 * time.Hour).Unix()
	handoffPlan := *plan
	handoffPlan.Datasets = []PlanDataset{
		{
			DatasetID: "ds_old", Frequency: "1h", LatenessS: 60, NoticeGroups: groups,
			Copies: []PlanCopy{
				{From: fundingBarBase.Unix(), Hash: "h1", Count: 1, Subjects: []PlanSubject{{ID: "BTC-USDT", Index: 0}}},
				{From: handoffAt, Hash: "h1", Count: 1, Subjects: nil},
			},
		},
		{
			DatasetID: "ds_new", Frequency: "1h", LatenessS: 60, NoticeGroups: [][]string{{"增持"}},
			Copies: []PlanCopy{
				{From: handoffAt, Hash: "h2", Count: 1, Subjects: []PlanSubject{{ID: "BTC-USDT", Index: 0}}},
			},
		},
	}
	require.NoError(t, handoffPlan.Validate())
	// 若新任务提前于旧任务停止点生效（重叠），仍被拒绝。
	overlapPlan := handoffPlan
	overlapPlan.Datasets = []PlanDataset{
		handoffPlan.Datasets[0],
		{
			DatasetID: "ds_new", Frequency: "1h", LatenessS: 60, NoticeGroups: [][]string{{"增持"}},
			Copies: []PlanCopy{
				{From: handoffAt - 3600, Hash: "h2", Count: 1, Subjects: []PlanSubject{{ID: "BTC-USDT", Index: 0}}},
			},
		},
	}
	require.ErrorContains(t, overlapPlan.Validate(), "overlaps with dataset ds_old")

	// 2. Plan.BuildRequests（实时 SCF 与 localexec 共用）把 notice_groups 写入 item 与 target，且管线透传至 FieldRequest。
	planned, err := decoded.BuildRequests("crypto", "fn-1", "req-1", fundingBarBase.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, planned, 1)
	require.Equal(t, groups, planned[0].Request.Items[0].NoticeGroups)
	require.Equal(t, groups, planned[0].Request.Targets[0].NoticeGroups)

	noticeSrc := &fakeFieldSource{
		id: "fake_notice",
		specs: []marketdata.FieldSpec{
			{ID: "notice_count", Type: marketdata.FieldTypeInt, Fill: "zero", Frequencies: []string{"1h"}},
			{ID: "notice_g1", Type: marketdata.FieldTypeInt, Fill: "zero", Frequencies: []string{"1h"}},
		},
		values: func(req marketdata.FieldRequest) map[time.Time]map[string]marketdata.FieldValue {
			out := map[time.Time]map[string]marketdata.FieldValue{}
			for at := req.Start; at.Before(req.End); at = at.Add(time.Hour) {
				out[at] = map[string]marketdata.FieldValue{
					"notice_count": marketdata.IntField(2),
					"notice_g1":    marketdata.IntField(int64(len(req.NoticeGroups))),
				}
			}
			return out
		},
	}

	storage := &datasetStorage{}
	pipeline := fundingPipeline(t, swapHourBars(3), nil, storage)
	pipeline.Fields = []marketdata.FieldSource{noticeSrc}
	pipeline.ExtraFieldIDs = []string{"notice_count", "notice_g1"}
	pipeline.DatasetID = "ds_notice"
	pipeline.Now = func() time.Time { return fundingBarBase.Add(2 * time.Hour) }

	// 实时路径验证。
	payload, err := pipeline.Execute(context.Background(), planned[0].Request)
	require.NoError(t, err)
	require.Equal(t, "succeeded", payload.Status)
	reqs := noticeSrc.requested()
	require.Len(t, reqs, 1)
	require.True(t, reqs[0].Realtime)
	require.Equal(t, groups, reqs[0].NoticeGroups)
	require.Equal(t, int64(2), findField(storage.rows["ds_notice"][0], "notice_g1").GetIntValue())

	// 3. 补采路径验证。
	backfillReq := fieldsRequest(map[string]string{"ds_notice": `["close","notice_count","notice_g1"]`})
	backfillReq.DatasetID = "ds_notice"
	backfillReq.Items[0].NoticeGroups = groups
	backfillReq.Targets[0].NoticeGroups = groups
	payload, err = pipeline.Execute(context.Background(), backfillReq)
	require.NoError(t, err)
	require.Equal(t, "succeeded", payload.Status)
	reqs = noticeSrc.requested()
	require.Len(t, reqs, 2)
	require.False(t, reqs[1].Realtime)
	require.Equal(t, groups, reqs[1].NoticeGroups)
}
