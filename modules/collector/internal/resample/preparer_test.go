package resample

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/storagesource"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/taskresult"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
)

type countingSubjectSource struct {
	getDatasetCalls      atomic.Int32
	resolveSubjectsCalls atomic.Int32
	info                 storagesource.DatasetInfo
	subjects             []domain.Subject
}

func (s *countingSubjectSource) GetDataset(context.Context, string, string) (storagesource.DatasetInfo, error) {
	s.getDatasetCalls.Add(1)
	return s.info, nil
}

func (s *countingSubjectSource) ResolveSubjects(context.Context, string, []string) ([]domain.Subject, error) {
	s.resolveSubjectsCalls.Add(1)
	return s.subjects, nil
}

type countingViewState struct {
	inner catalogViewStateFake
	calls atomic.Int32
}

func (v *countingViewState) GetViewState(ctx context.Context, req *storagepb.GetViewStateReq) (*storagepb.GetViewStateRsp, error) {
	v.calls.Add(1)
	return v.inner.GetViewState(ctx, req)
}

// Preparer.RunOnce 不对已 Ready 的重采样任务发任何空转 RPC；
// 新建任务、待视图任务、失败重试任务以及状态回退为非 Ready 时仍能正常准备并切回 Ready。
func TestPreparerSkipsReadyTasksAndPreparesNonReadyTasks(t *testing.T) {
	ctx := context.Background()
	mgr := openState(t)
	metadata := newCatalogMetadataFake("")
	view := &countingViewState{inner: catalogViewStateFake{metadata: metadata}}
	source := &countingSubjectSource{
		info:     storagesource.DatasetInfo{DataSourceID: "binance", Alignment: "epoch_utc", ColumnTypes: cryptoColumnTypes(), SubjectTags: []string{"binance_spot"}},
		subjects: []domain.Subject{{SubjectID: "BTC-USDT", Status: "active"}},
	}
	preparer := &Preparer{
		Tasks:   mgr.Tasks(),
		Source:  source,
		Catalog: &Catalog{Metadata: metadata, View: view},
		Limit:   50,
	}

	makeParams := func() string {
		return `{"source_dataset_id":"dataset_src","source_frequency":"1m","source_series_tag":"venue:binance","target_frequency":"5m"}`
	}

	// 1. 仅存在已 Ready 任务：RunOnce 必须零次调用 Source / Metadata / View RPC。
	readyIDs := taskresult.ResultIDs("task-ready")
	require.NoError(t, mgr.Tasks().Create(ctx, domain.CollectionTask{
		SpaceID: "crypto", TaskID: "task-ready", TaskName: "已就绪合成", DataType: "kline_resample",
		CollectParams: makeParams(), Enabled: true,
		PrepareState: domain.PrepareStateReady, ResultDatasetID: readyIDs.DatasetID,
	}))
	require.NoError(t, preparer.RunOnce(ctx))
	require.Zero(t, source.getDatasetCalls.Load(), "已 Ready 任务不应触发 GetDataset RPC")
	require.Zero(t, source.resolveSubjectsCalls.Load(), "已 Ready 任务不应触发 ResolveSubjects RPC")
	require.Zero(t, view.calls.Load(), "已 Ready 任务不应触发 GetViewState RPC")
	require.Zero(t, metadata.upsertColumns)

	// 2. 新建/失败的非 Ready 任务会被正常准备并推进至 Ready。
	for _, tc := range []struct {
		id    string
		state domain.CollectionTaskPrepareState
	}{
		{id: "task-pending", state: domain.PrepareStatePending},
		{id: "task-waiting", state: domain.PrepareStateWaitingView},
		{id: "task-error", state: domain.PrepareStateError},
	} {
		ids := taskresult.ResultIDs(tc.id)
		require.NoError(t, mgr.Tasks().Create(ctx, domain.CollectionTask{
			SpaceID: "crypto", TaskID: tc.id, TaskName: tc.id, DataType: "kline_resample",
			CollectParams: makeParams(), Enabled: true,
			PrepareState: tc.state, ResultDatasetID: ids.DatasetID,
		}))
	}
	require.NoError(t, preparer.RunOnce(ctx))
	require.EqualValues(t, 3, source.getDatasetCalls.Load(), "3 个非 Ready 任务各准备一次，跳过已 Ready 任务")
	for _, id := range []string{"task-pending", "task-waiting", "task-error"} {
		stored, err := mgr.Tasks().GetByTaskID(ctx, "crypto", id)
		require.NoError(t, err)
		require.Equal(t, domain.PrepareStateReady, stored.PrepareState)
	}

	// 3. 全部 Ready 后再次 RunOnce：零新增 RPC。
	beforeGet := source.getDatasetCalls.Load()
	beforeView := view.calls.Load()
	require.NoError(t, preparer.RunOnce(ctx))
	require.Equal(t, beforeGet, source.getDatasetCalls.Load())
	require.Equal(t, beforeView, view.calls.Load())

	// 4. 任务状态回到非 Ready（例如出错重试或重新准备）后再次 RunOnce：恢复准备并重新切回 Ready。
	require.NoError(t, mgr.Tasks().SetPrepareState(ctx, "crypto", "task-waiting", domain.PrepareStateWaitingView, "recheck"))
	require.NoError(t, preparer.RunOnce(ctx))
	require.Equal(t, beforeGet+1, source.getDatasetCalls.Load())
	stored, err := mgr.Tasks().GetByTaskID(ctx, "crypto", "task-waiting")
	require.NoError(t, err)
	require.Equal(t, domain.PrepareStateReady, stored.PrepareState)
}

// Preparer.RunOnce 必须调用 ValidateTaskParamsForSource：
// 离线种子或非法参数（如 session 市场带偏移、偏移不是源周期倍数、或请求源不存在的列）必须标记 error 且不创建目标数据集。
func TestPreparerValidatesTaskParamsForSourceBeforeCreatingTarget(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name      string
		spaceID   string
		params    string
		source    storagesource.DatasetInfo
		wantError string
	}{
		{
			name:    "session market rejects minute offset",
			spaceID: "stockcn",
			params:  `{"source_dataset_id":"dataset_src","source_frequency":"15m","source_series_tag":"default","target_frequency":"1h@15m"}`,
			source: storagesource.DatasetInfo{
				DataSourceID: "eastmoney", Alignment: "session", Attributes: map[string]string{"calendar": "cn_stock"},
				ColumnTypes: stockColumnTypes(), SubjectTags: []string{"cn_hs300"},
			},
			wantError: "交易时段市场不支持 K 线偏移",
		},
		{
			name:    "offset not multiple of source period",
			spaceID: "crypto",
			params:  `{"source_dataset_id":"dataset_src","source_frequency":"30m","source_series_tag":"venue:binance","target_frequency":"1h@15m"}`,
			source: storagesource.DatasetInfo{
				DataSourceID: "binance", Alignment: "epoch_utc",
				ColumnTypes: cryptoColumnTypes(), SubjectTags: []string{"binance_swap"},
			},
			wantError: "偏移 15 分不是源周期 30m 的整数倍",
		},
		{
			name:    "requested funding_rate missing from source dataset",
			spaceID: "crypto",
			params:  `{"source_dataset_id":"dataset_src","source_frequency":"15m","source_series_tag":"venue:binance","target_frequency":"1h@15m","output_fields":["open","high","low","close","volume","funding_rate"]}`,
			source: storagesource.DatasetInfo{
				DataSourceID: "binance", Alignment: "epoch_utc",
				ColumnTypes: cryptoColumnTypes(), SubjectTags: []string{"binance_swap"},
			},
			wantError: "funding_rate",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mgr := openState(t)
			metadata := newCatalogMetadataFake("")
			view := &countingViewState{inner: catalogViewStateFake{metadata: metadata}}
			source := &countingSubjectSource{info: tc.source, subjects: []domain.Subject{{SubjectID: "BTC-USDT", Status: "active"}}}
			preparer := &Preparer{Tasks: mgr.Tasks(), Source: source, Catalog: &Catalog{Metadata: metadata, View: view}}

			ids := taskresult.ResultIDs("bad-task")
			require.NoError(t, mgr.Tasks().Create(ctx, domain.CollectionTask{
				SpaceID: tc.spaceID, TaskID: "bad-task", TaskName: "bad-task", DataType: "kline_resample",
				CollectParams: tc.params, Enabled: true, PrepareState: domain.PrepareStatePending, ResultDatasetID: ids.DatasetID,
			}))

			require.NoError(t, preparer.RunOnce(ctx))
			stored, err := mgr.Tasks().GetByTaskID(ctx, tc.spaceID, "bad-task")
			require.NoError(t, err)
			require.Equal(t, domain.PrepareStateError, stored.PrepareState)
			require.Contains(t, stored.LastError, tc.wantError)
			require.Empty(t, metadata.datasets, "校验失败时不得创建目标数据集")
		})
	}
}
