package fetchplan

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
)

func TestNoticeGroupsPropagateAndTriggerPlanPush(t *testing.T) {
	opts := PlanOptions{
		SpaceID:            "stockcn",
		Markets:            map[string][]string{"equity": {"ap-nanjing"}},
		SymbolsPerFunction: 50,
		Fetch:              marketfetch.PlanFetch{Concurrency: 4, NotBeforeMS: 800},
		DefaultLatenessS:   90,
	}
	baseGroup := TaskGroup{
		Provider: "tdx", MarketType: "equity", MarketID: "stockcn", InstrumentType: "equity", SourceID: "normal_7709",
		DatasetID: "ds_daily", Frequency: "1d",
		OutputFields: []string{"close", "notice_count", "notice_g1"},
		NoticeGroups: [][]string{{"处罚", "立案"}},
		Subjects:     []string{"600519.XSHG", "000001.XSHE"},
		Ingest:       marketfetch.PlanExecutorSCF,
	}

	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	desired1, err := BuildDesiredState(opts, []TaskGroup{baseGroup}, nil)
	require.NoError(t, err)
	content1, changed1, _, err := BuildPlanContent(nil, nil, desired1, PlanTiming{Now: now, Lead: 2 * time.Minute})
	require.NoError(t, err)
	require.True(t, changed1)
	prevFuncs, prevDatasets := content1.Applied()
	require.Equal(t, [][]string{{"处罚", "立案"}}, prevDatasets["ds_daily|1d"].NoticeGroups)
	require.Len(t, prevFuncs, 1)
	for _, fn := range prevFuncs {
		require.Equal(t, [][]string{{"处罚", "立案"}}, fn.Plan.Datasets[0].NoticeGroups)
	}

	// 修改 notice_groups（标的与输出字段不变）：应自动产出新计划、标记函数 Push，但无需重新向 Storage 登记序列 hash。
	updatedGroup := baseGroup
	updatedGroup.NoticeGroups = [][]string{{"处罚", "立案"}, {"回购"}}
	desired2, err := BuildDesiredState(opts, []TaskGroup{updatedGroup}, prevFuncs)
	require.NoError(t, err)
	content2, changed2, _, err := BuildPlanContent(prevFuncs, prevDatasets, desired2, PlanTiming{Now: now.Add(time.Minute), Lead: 2 * time.Minute})
	require.NoError(t, err)
	require.True(t, changed2, "修改 notice_groups 必须自动触发新计划")
	require.Equal(t, PlanActionKeep, content2.Datasets["ds_daily|1d"].Action)
	require.False(t, content2.Datasets["ds_daily|1d"].Register, "只改关键词不改变标的集合，无需重登记序列")
	require.Equal(t, [][]string{{"处罚", "立案"}, {"回购"}}, content2.Datasets["ds_daily|1d"].NoticeGroups)
	for _, fn := range content2.Functions {
		require.True(t, fn.Push)
		require.Equal(t, [][]string{{"处罚", "立案"}, {"回购"}}, fn.Target.Datasets[0].NoticeGroups)
	}

	// 删旧建新交接：ds_daily 停止并由新任务 ds_daily_v2（带新 notice_groups）在下一边界接力时，
	// 函数计划同时含 ds_daily 停止份与 ds_daily_v2 新份，但活跃区间不重叠，必须通过 EncodePlan / Plan.Validate()。
	prevFuncs2, prevDatasets2 := content2.Applied()
	newTaskGroup := updatedGroup
	newTaskGroup.DatasetID = "ds_daily_v2"
	newTaskGroup.NoticeGroups = [][]string{{"增持"}}
	desired3, err := BuildDesiredState(opts, []TaskGroup{newTaskGroup}, prevFuncs2)
	require.NoError(t, err)
	content3, changed3, _, err := BuildPlanContent(prevFuncs2, prevDatasets2, desired3, PlanTiming{Now: now.Add(2 * time.Minute), Lead: 2 * time.Minute})
	require.NoError(t, err)
	require.True(t, changed3)
	for _, fn := range content3.Functions {
		require.NotNil(t, fn.Target)
		_, encodeErr := marketfetch.EncodePlan(fn.Target)
		require.NoError(t, encodeErr, "旧公告任务停止份与新公告任务接力份不得被 Plan.Validate() 误拒")
	}
}

type fakeBackfillTasks struct{ tasks []domain.CollectionTask }

func (f fakeBackfillTasks) ListKline(context.Context, string, string) ([]domain.CollectionTask, error) {
	return f.tasks, nil
}

type fakeTagRoute struct{ tag *storagepb.Tag }

func (f fakeTagRoute) GetTag(context.Context, string, string) (*storagepb.Tag, error) {
	return f.tag, nil
}

func TestBackfillRoutePropagatesNoticeGroups(t *testing.T) {
	routes := &BackfillRoutes{
		Tasks: fakeBackfillTasks{tasks: []domain.CollectionTask{{
			SpaceID: "stockcn", TaskID: "t1", DataType: "kline", Ingest: "scf", TagIDs: []string{"cn_a_sh_sz"},
			CollectParams: `{"frequency":"1d","output_fields":["close","notice_count","notice_g1"],"notice_groups":[["立案"],["回购"]]}`,
		}}},
		Tags: fakeTagRoute{tag: &storagepb.Tag{TagId: "cn_a_sh_sz", Attributes: map[string]string{"sync.source": "tdx", "market_type": "equity"}}},
		Options: func(string) (PlanOptions, error) {
			return PlanOptions{SpaceID: "stockcn", Fetch: marketfetch.PlanFetch{Concurrency: 4}}, nil
		},
	}
	plan, found, err := routes.BackfillRoute(context.Background(), "stockcn", "ds_daily", "1d")
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, plan.Datasets, 1)
	require.Equal(t, [][]string{{"立案"}, {"回购"}}, plan.Datasets[0].NoticeGroups)
}
