package rpc

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/storagesource"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	pb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	collectorschema "github.com/mooyang-code/moox/modules/collector/schema"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

func noticeGroupsStruct(t *testing.T, freq string, outputFields []string, groups [][]string) *structpb.Struct {
	t.Helper()
	m := map[string]any{"frequency": freq}
	if len(outputFields) > 0 {
		arr := make([]any, len(outputFields))
		for i, f := range outputFields {
			arr[i] = f
		}
		m["output_fields"] = arr
	}
	if groups != nil {
		outer := make([]any, len(groups))
		for i, g := range groups {
			inner := make([]any, len(g))
			for j, kw := range g {
				inner[j] = kw
			}
			outer[i] = inner
		}
		m["notice_groups"] = outer
	}
	st, err := structpb.NewStruct(m)
	require.NoError(t, err)
	return st
}

func TestNoticeGroupsCreateAndUpdateValidation(t *testing.T) {
	db, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db"), DefaultIngest: markets.DefaultIngest})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.ApplySchema(collectorschema.AllSQL()))

	// 预置三条任务：stockcn 下的 task-1（停用但带 notice_groups）和 task-2（不带 notice_groups），以及另一空间 crypto 下的 task-3。
	require.NoError(t, db.Tasks().Create(context.Background(), domain.CollectionTask{
		SpaceID: "stockcn", TaskID: "task-1", TaskName: "A股日线1", DataType: "kline", Ingest: "scf",
		TagIDs: []string{"cn_a_sh_sz"}, CollectParams: `{"frequency":"1d","output_fields":["close","notice_count","notice_g1"],"notice_groups":[["处罚","立案"]]}`,
		Enabled: false, PrepareState: domain.PrepareStateReady, ResultDatasetID: "dataset-1",
	}))
	require.NoError(t, db.Tasks().Create(context.Background(), domain.CollectionTask{
		SpaceID: "stockcn", TaskID: "task-2", TaskName: "A股日线2", DataType: "kline", Ingest: "scf",
		TagIDs: []string{"cn_hs300"}, CollectParams: `{"frequency":"1d","output_fields":["close","notice_count","notice_g1"]}`,
		Enabled: true, PrepareState: domain.PrepareStateReady, ResultDatasetID: "dataset-2",
	}))
	require.NoError(t, db.Tasks().Create(context.Background(), domain.CollectionTask{
		SpaceID: "crypto", TaskID: "task-3", TaskName: "加密日线", DataType: "kline", Ingest: "scf",
		TagIDs: []string{"binance_spot"}, CollectParams: `{"frequency":"1d","output_fields":["close"]}`,
		Enabled: true, PrepareState: domain.PrepareStateReady, ResultDatasetID: "dataset-3",
	}))

	service := &Service{
		taskRepo: db.Tasks(),
		datasetSrc: validationDatasetSource{
			"dataset-1": storagesource.DatasetInfo{DataSourceID: "tdx", DataKind: storagepb.DataKind_DATA_KIND_TIME_SERIES, Status: "active", Freq: "1d", SubjectTags: []string{"cn_a_sh_sz"}},
			"dataset-2": storagesource.DatasetInfo{DataSourceID: "tdx", DataKind: storagepb.DataKind_DATA_KIND_TIME_SERIES, Status: "active", Freq: "1d", SubjectTags: []string{"cn_hs300"}},
			"dataset-3": storagesource.DatasetInfo{DataSourceID: "binance", DataKind: storagepb.DataKind_DATA_KIND_TIME_SERIES, Status: "active", Freq: "1d", SubjectTags: []string{"binance_spot"}},
		},
	}

	// 1. CreateTask：超 4 组 / 空关键词 / 超 400 字节 均被拒绝。
	for name, groups := range map[string][][]string{
		"over_4_groups":  {{"a"}, {"b"}, {"c"}, {"d"}, {"e"}},
		"empty_keyword":  {{"处罚", ""}},
		"over_400_bytes": {{strings.Repeat("字", 150)}},
	} {
		rsp, callErr := service.CreateTask(context.Background(), &pb.CreateTaskReq{
			Task: &pb.CollectionTask{
				SpaceId: "stockcn", TaskName: "bad_" + name, DataType: "kline", TagIds: []string{"cn_a_sh_sz"},
				CollectParams: noticeGroupsStruct(t, "1d", []string{"close"}, groups),
			},
		})
		require.NoError(t, callErr)
		require.Equal(t, pb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode(), name)
	}

	// 2. CreateTask：同一空间已有带 notice_groups 的任务（即便停用）时，第二条带 notice_groups 的任务被拒绝。
	rspCreate, err := service.CreateTask(context.Background(), &pb.CreateTaskReq{
		Task: &pb.CollectionTask{
			SpaceId: "stockcn", TaskName: "第二条公告任务", DataType: "kline", TagIds: []string{"cn_hs300"},
			CollectParams: noticeGroupsStruct(t, "1d", []string{"close"}, [][]string{{"回购"}}),
		},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, rspCreate.GetRetInfo().GetCode())
	require.Contains(t, rspCreate.GetRetInfo().GetMsg(), "同一空间只允许一条任务带公告关键词")

	// 3. 另一空间 crypto 独立配置 notice_groups 不受 stockcn 约束。
	rspCrossSpace, err := service.UpdateTask(context.Background(), &pb.UpdateTaskReq{
		SpaceId: "crypto", TaskId: "task-3",
		Task: &pb.CollectionTask{
			SpaceId: "crypto", TaskId: "task-3", TaskName: "加密日线", DataType: "kline",
			CollectParams: noticeGroupsStruct(t, "1d", []string{"close"}, [][]string{{"维护"}}),
		},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rspCrossSpace.GetRetInfo().GetCode())

	// 4. UpdateTask：给同空间第二条任务加 notice_groups 被拒绝。
	rspUpdateConflict, err := service.UpdateTask(context.Background(), &pb.UpdateTaskReq{
		SpaceId: "stockcn", TaskId: "task-2",
		Task: &pb.CollectionTask{
			SpaceId: "stockcn", TaskId: "task-2", TaskName: "A股日线2", DataType: "kline",
			CollectParams: noticeGroupsStruct(t, "1d", []string{"close", "notice_count", "notice_g1"}, [][]string{{"回购"}}),
		},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, rspUpdateConflict.GetRetInfo().GetCode())
	require.Contains(t, rspUpdateConflict.GetRetInfo().GetMsg(), "同一空间只允许一条任务带公告关键词")

	// 4. UpdateTask：原拥有者 task-1 可以修改 notice_groups，也可以清空后再由 task-2 接手。
	rspUpdateSelf, err := service.UpdateTask(context.Background(), &pb.UpdateTaskReq{
		SpaceId: "stockcn", TaskId: "task-1",
		Task: &pb.CollectionTask{
			SpaceId: "stockcn", TaskId: "task-1", TaskName: "A股日线1", DataType: "kline",
			CollectParams: noticeGroupsStruct(t, "1d", []string{"close", "notice_count", "notice_g1"}, [][]string{{"退市", "ST"}, {"增持"}}),
		},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rspUpdateSelf.GetRetInfo().GetCode())
	reloaded, err := db.Tasks().GetByTaskID(context.Background(), "stockcn", "task-1")
	require.NoError(t, err)
	parsed, err := domain.ParseCollectParams(reloaded.CollectParams, reloaded.DataType)
	require.NoError(t, err)
	require.Equal(t, [][]string{{"退市", "ST"}, {"增持"}}, parsed.NoticeGroups)

	// 清空 task-1 的 notice_groups。
	rspClear, err := service.UpdateTask(context.Background(), &pb.UpdateTaskReq{
		SpaceId: "stockcn", TaskId: "task-1",
		Task: &pb.CollectionTask{
			SpaceId: "stockcn", TaskId: "task-1", TaskName: "A股日线1", DataType: "kline",
			CollectParams: noticeGroupsStruct(t, "1d", []string{"close", "notice_count", "notice_g1"}, nil),
		},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rspClear.GetRetInfo().GetCode())

	// 此时 task-2 可以配置 notice_groups。
	rspTakeOver, err := service.UpdateTask(context.Background(), &pb.UpdateTaskReq{
		SpaceId: "stockcn", TaskId: "task-2",
		Task: &pb.CollectionTask{
			SpaceId: "stockcn", TaskId: "task-2", TaskName: "A股日线2", DataType: "kline",
			CollectParams: noticeGroupsStruct(t, "1d", []string{"close", "notice_count", "notice_g1"}, [][]string{{"回购"}}),
		},
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rspTakeOver.GetRetInfo().GetCode())
}
