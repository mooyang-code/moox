package command

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	collectorpb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
	"trpc.group/trpc-go/trpc-go/client"
)

type fakeKlineGateway struct {
	readReq   *pb.ReadTimeSeriesRowsReq
	readCtx   context.Context
	readRsp   *pb.ReadTimeSeriesRowsRsp
	readErr   error
	readWait  bool
	taskReqs  []*collectorpb.GetTaskListReq
	taskPages []*collectorpb.GetTaskListRsp
	taskErr   error
}

type klineTestCloser func() error

func (f klineTestCloser) Close() error { return f() }

func (f *fakeKlineGateway) ReadTimeSeriesRows(ctx context.Context, req *pb.ReadTimeSeriesRowsReq, _ ...client.Option) (*pb.ReadTimeSeriesRowsRsp, error) {
	f.readCtx = ctx
	f.readReq = req
	if f.readWait {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return f.readRsp, f.readErr
}

func (f *fakeKlineGateway) ListCollectionTasks(_ context.Context, req *collectorpb.GetTaskListReq) (*collectorpb.GetTaskListRsp, error) {
	f.taskReqs = append(f.taskReqs, req)
	if f.taskErr != nil {
		return nil, f.taskErr
	}
	page := int(req.GetPage().GetPage())
	if page <= 0 {
		page = 1
	}
	if page > len(f.taskPages) {
		return &collectorpb.GetTaskListRsp{RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}}, nil
	}
	return f.taskPages[page-1], nil
}

func makeTestKlineTask(spaceID, taskID, name, freq, datasetID string, tags []string, enabled bool) *collectorpb.CollectionTask {
	params, err := structpb.NewStruct(map[string]any{"frequency": freq})
	if err != nil {
		panic(err)
	}
	en := enabled
	return &collectorpb.CollectionTask{
		SpaceId:       spaceID,
		TaskId:        taskID,
		TaskName:      name,
		DataType:      "kline",
		TagIds:        tags,
		CollectParams: params,
		Enabled:       &en,
		Result:        &collectorpb.TaskResult{DatasetId: datasetID},
	}
}

// makeTestResampleTask 按 Collector 实际返回的合成任务结构构造：data_type 为 kline_resample，周期在 target_frequency。
func makeTestResampleTask(spaceID, taskID, name, sourceTaskID, targetFreq, datasetID string, tags []string, enabled bool) *collectorpb.CollectionTask {
	params, err := structpb.NewStruct(map[string]any{"source_task_id": sourceTaskID, "target_frequency": targetFreq})
	if err != nil {
		panic(err)
	}
	en := enabled
	return &collectorpb.CollectionTask{
		SpaceId:       spaceID,
		TaskId:        taskID,
		TaskName:      name,
		DataType:      "kline_resample",
		TagIds:        tags,
		CollectParams: params,
		Enabled:       &en,
		Result:        &collectorpb.TaskResult{DatasetId: datasetID},
	}
}

func newTestDataKlineCommand(t *testing.T, gw *fakeKlineGateway) (*bytes.Buffer, *bytes.Buffer, *cobra.Command) {
	t.Helper()
	cmd := newDataKlineGetCmd(dataKlineDeps{
		open: func(context.Context, string) (klineGateway, io.Closer, error) {
			return gw, nil, nil
		},
	})
	stdout, stderr := &bytes.Buffer{}, &bytes.Buffer{}
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	return stdout, stderr, cmd
}

func TestDataKlineOwnsGatewayUntilRequestFinishes(t *testing.T) {
	for _, rpcError := range []error{nil, errors.New("RPC failed")} {
		t.Run(fmt.Sprint(rpcError), func(t *testing.T) {
			closed := false
			gw := &fakeKlineGateway{readRsp: &pb.ReadTimeSeriesRowsRsp{RetInfo: &pb.RetInfo{}}, readErr: rpcError}
			cmd := newDataKlineGetCmd(dataKlineDeps{
				open: func(ctx context.Context, file string) (klineGateway, io.Closer, error) {
					require.Equal(t, "operator.toml", file)
					_, bounded := ctx.Deadline()
					require.True(t, bounded)
					return gw, klineTestCloser(func() error { closed = true; return nil }), nil
				},
			})
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs([]string{"--file", "operator.toml", "--space-id", "crypto", "--dataset-id", "dataset_binance_kline_1m", "--symbol", "BTC-USDT"})
			if rpcError == nil {
				require.NoError(t, cmd.Execute())
			} else {
				require.ErrorContains(t, cmd.Execute(), rpcError.Error())
			}
			require.True(t, closed)
		})
	}
}

func TestDataKlineDirectDatasetIDBuildsRequest(t *testing.T) {
	gw := &fakeKlineGateway{readRsp: &pb.ReadTimeSeriesRowsRsp{RetInfo: &pb.RetInfo{Code: pb.ErrorCode_SUCCESS}}}
	stdout, _, cmd := newTestDataKlineCommand(t, gw)
	cmd.SetArgs([]string{
		"--space-id", "crypto",
		"--dataset-id", "dataset_binance_kline_1m",
		"--symbol", "BTC-USDT",
		"--from", "2026-08-28T00:00:00Z",
		"--to", "2026-08-28T01:00:00Z",
		"--limit", "5",
	})
	require.NoError(t, cmd.Execute())
	require.Empty(t, gw.taskReqs, "直接传 --dataset-id 时不需要查询 Collector 任务")
	require.NotNil(t, gw.readReq)
	assert.Equal(t, uint32(5), gw.readReq.GetPage().GetSize())
	assert.Equal(t, uint32(0), gw.readReq.GetLatestPerSeries(), "给了时间范围时按区间读取")
	assert.Equal(t, "2026-08-28T00:00:00Z", gw.readReq.GetTimeRange().GetStartTime())
	assert.Equal(t, []string{"open", "high", "low", "close", "volume"}, gw.readReq.GetColumnNames())
	assert.Equal(t, "crypto", gw.readReq.GetSpaceId())
	assert.Equal(t, "dataset_binance_kline_1m", gw.readReq.GetDatasetId())
	require.Len(t, gw.readReq.GetSelectors(), 1)
	selector := gw.readReq.GetSelectors()[0]
	assert.Equal(t, "BTC-USDT", selector.GetSubjectId())
	assert.Equal(t, "1m", selector.GetFrequency())
	assert.Nil(t, selector.SeriesTag, "未传 --series-tag 时不限制序列标签")
	assert.Contains(t, stdout.String(), "ret_info")
	deadline, ok := gw.readCtx.Deadline()
	require.True(t, ok)
	assert.WithinDuration(t, time.Now().Add(15*time.Second), deadline, time.Second)
}

func TestDataKlineExplicitSeriesTagAndLatestQuery(t *testing.T) {
	gw := &fakeKlineGateway{readRsp: &pb.ReadTimeSeriesRowsRsp{RetInfo: &pb.RetInfo{Code: pb.ErrorCode_SUCCESS}}}
	_, _, cmd := newTestDataKlineCommand(t, gw)
	cmd.SetArgs([]string{
		"--space-id", "stockcn",
		"--dataset-id", "dataset_stockcn_equity_kline_5m",
		"--symbol", "600519.SH",
		"--interval", "5m",
		"--series-tag", "default",
	})
	require.NoError(t, cmd.Execute())
	require.NotNil(t, gw.readReq)
	assert.Equal(t, "stockcn", gw.readReq.GetSpaceId())
	assert.Equal(t, "dataset_stockcn_equity_kline_5m", gw.readReq.GetDatasetId())
	require.Len(t, gw.readReq.GetSelectors(), 1)
	selector := gw.readReq.GetSelectors()[0]
	assert.Equal(t, "600519.SH", selector.GetSubjectId())
	assert.Equal(t, "5m", selector.GetFrequency())
	require.NotNil(t, selector.SeriesTag)
	assert.Equal(t, "default", *selector.SeriesTag)
	assert.Equal(t, uint32(100), gw.readReq.GetLatestPerSeries(), "没有时间范围时取最新的 limit 根")
	assert.Nil(t, gw.readReq.GetTimeRange())
}

func TestDataKlineResolvesDatasetByTagAndIntervalAcrossPages(t *testing.T) {
	gw := &fakeKlineGateway{
		readRsp: &pb.ReadTimeSeriesRowsRsp{RetInfo: &pb.RetInfo{Code: pb.ErrorCode_SUCCESS}},
		taskPages: []*collectorpb.GetTaskListRsp{
			{
				RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
				Tasks: []*collectorpb.CollectionTask{
					makeTestKlineTask("crypto", "t_swap", "合约 1h", "1h", "dataset_swap_1h", []string{"binance_swap"}, true),
				},
				PageResult: &commonpb.PageResult{Page: 1, Size: 100, HasMore: true},
			},
			{
				RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
				Tasks: []*collectorpb.CollectionTask{
					makeTestKlineTask("crypto", "t_spot", "现货 1h", "1h", "dataset_spot_1h", []string{"binance_spot"}, true),
				},
				PageResult: &commonpb.PageResult{Page: 2, Size: 100, HasMore: false},
			},
		},
	}
	_, _, cmd := newTestDataKlineCommand(t, gw)
	cmd.SetArgs([]string{"--space-id", "crypto", "--tag-id", "binance_spot", "--interval", "1H", "--symbol", "BTC-USDT"})
	require.NoError(t, cmd.Execute())
	require.Len(t, gw.taskReqs, 2)
	assert.Equal(t, "crypto", gw.taskReqs[0].GetSpaceId())
	assert.Empty(t, gw.taskReqs[0].GetDataType(), "直采与合成任务都要查，不能按 data_type 过滤")
	require.NotNil(t, gw.readReq)
	assert.Equal(t, "dataset_spot_1h", gw.readReq.GetDatasetId())
	assert.Equal(t, "1h", gw.readReq.GetSelectors()[0].GetFrequency())
}

func TestDataKlineCanonicalizesIntervalAndDistinguishesMonthFromMinute(t *testing.T) {
	t.Run("dataset-id 下规整月线与偏移别名", func(t *testing.T) {
		cases := []struct {
			input string
			want  string
		}{
			{input: "1M", want: "1mo"},
			{input: "1m", want: "1m"},
			{input: "4h@120m", want: "4h@2h"},
			{input: "1h@0m", want: "1h"},
			{input: "1H@15m", want: "1h@15m"},
		}
		for _, tc := range cases {
			t.Run(tc.input, func(t *testing.T) {
				gw := &fakeKlineGateway{readRsp: &pb.ReadTimeSeriesRowsRsp{RetInfo: &pb.RetInfo{Code: pb.ErrorCode_SUCCESS}}}
				_, _, cmd := newTestDataKlineCommand(t, gw)
				cmd.SetArgs([]string{
					"--space-id", "crypto",
					"--dataset-id", "dataset_test",
					"--symbol", "BTC-USDT",
					"--interval", tc.input,
				})
				require.NoError(t, cmd.Execute())
				require.NotNil(t, gw.readReq)
				require.Len(t, gw.readReq.GetSelectors(), 1)
				assert.Equal(t, tc.want, gw.readReq.GetSelectors()[0].GetFrequency())
			})
		}
	})

	t.Run("tag-id 下 1M 仅匹配月线而不误匹配 1m 任务", func(t *testing.T) {
		gw := &fakeKlineGateway{
			readRsp: &pb.ReadTimeSeriesRowsRsp{RetInfo: &pb.RetInfo{Code: pb.ErrorCode_SUCCESS}},
			taskPages: []*collectorpb.GetTaskListRsp{{
				RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
				Tasks: []*collectorpb.CollectionTask{
					makeTestKlineTask("crypto", "t_spot_1m", "现货 1m", "1m", "dataset_spot_1m", []string{"binance_spot"}, true),
					makeTestKlineTask("crypto", "t_spot_1mo", "现货月线", "1mo", "dataset_spot_1mo", []string{"binance_spot"}, true),
				},
			}},
		}
		_, _, cmd := newTestDataKlineCommand(t, gw)
		cmd.SetArgs([]string{"--space-id", "crypto", "--tag-id", "binance_spot", "--interval", "1M", "--symbol", "BTC-USDT"})
		require.NoError(t, cmd.Execute())
		require.NotNil(t, gw.readReq)
		assert.Equal(t, "dataset_spot_1mo", gw.readReq.GetDatasetId())
		assert.Equal(t, "1mo", gw.readReq.GetSelectors()[0].GetFrequency())

		// 若空间内仅有 1m 任务，传 1M 不得误匹配 1m。
		gwOnlyMinute := &fakeKlineGateway{
			taskPages: []*collectorpb.GetTaskListRsp{{
				RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
				Tasks: []*collectorpb.CollectionTask{
					makeTestKlineTask("crypto", "t_spot_1m", "现货 1m", "1m", "dataset_spot_1m", []string{"binance_spot"}, true),
				},
			}},
		}
		_, _, cmdOnlyMinute := newTestDataKlineCommand(t, gwOnlyMinute)
		cmdOnlyMinute.SetArgs([]string{"--space-id", "crypto", "--tag-id", "binance_spot", "--interval", "1M", "--symbol", "BTC-USDT"})
		err := cmdOnlyMinute.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "1mo")
		assert.Nil(t, gwOnlyMinute.readReq)
	})

	t.Run("tag-id 下偏移别名匹配规范偏移的合成任务", func(t *testing.T) {
		gw := &fakeKlineGateway{
			readRsp: &pb.ReadTimeSeriesRowsRsp{RetInfo: &pb.RetInfo{Code: pb.ErrorCode_SUCCESS}},
			taskPages: []*collectorpb.GetTaskListRsp{{
				RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
				Tasks: []*collectorpb.CollectionTask{
					makeTestKlineTask("crypto", "t_spot_1h", "现货 1h", "1h", "dataset_spot_1h", []string{"binance_spot"}, true),
					makeTestResampleTask("crypto", "t_spot_4h2h", "现货 4h@2h", "t_spot_1h", "4h@2h", "dataset_spot_4h2h", []string{"binance_spot"}, true),
				},
			}},
		}
		_, _, cmd := newTestDataKlineCommand(t, gw)
		cmd.SetArgs([]string{"--space-id", "crypto", "--tag-id", "binance_spot", "--interval", "4h@120m", "--symbol", "BTC-USDT"})
		require.NoError(t, cmd.Execute())
		require.NotNil(t, gw.readReq)
		assert.Equal(t, "dataset_spot_4h2h", gw.readReq.GetDatasetId())
		assert.Equal(t, "4h@2h", gw.readReq.GetSelectors()[0].GetFrequency())
	})
}

func TestDataKlineResolveByTagMatchesResampleTargetFrequency(t *testing.T) {
	tasks := []*collectorpb.CollectionTask{
		makeTestKlineTask("crypto", "t_swap_1h", "合约 1h", "1h", "dataset_swap_1h", []string{"binance_swap"}, true),
		makeTestResampleTask("crypto", "t_swap_1h15", "合约 1h@15m", "t_swap_1m", "1h@15m", "dataset_swap_1h15", []string{"binance_swap"}, true),
	}
	cases := []struct {
		interval    string
		wantDataset string
	}{
		{interval: "1h@15m", wantDataset: "dataset_swap_1h15"},
		{interval: "1h", wantDataset: "dataset_swap_1h"},
	}
	for _, tc := range cases {
		t.Run(tc.interval, func(t *testing.T) {
			gw := &fakeKlineGateway{
				readRsp: &pb.ReadTimeSeriesRowsRsp{RetInfo: &pb.RetInfo{Code: pb.ErrorCode_SUCCESS}},
				taskPages: []*collectorpb.GetTaskListRsp{{
					RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
					Tasks:   tasks,
				}},
			}
			_, _, cmd := newTestDataKlineCommand(t, gw)
			cmd.SetArgs([]string{"--space-id", "crypto", "--tag-id", "binance_swap", "--interval", tc.interval, "--symbol", "BTC-USDT"})
			require.NoError(t, cmd.Execute())
			require.NotNil(t, gw.readReq)
			assert.Equal(t, tc.wantDataset, gw.readReq.GetDatasetId())
			assert.Equal(t, tc.interval, gw.readReq.GetSelectors()[0].GetFrequency())
		})
	}
}

func TestDataKlineResolveByTagHandlesDisambiguationAndErrors(t *testing.T) {
	t.Run("仅一条启用任务时优先选中", func(t *testing.T) {
		gw := &fakeKlineGateway{
			readRsp: &pb.ReadTimeSeriesRowsRsp{RetInfo: &pb.RetInfo{Code: pb.ErrorCode_SUCCESS}},
			taskPages: []*collectorpb.GetTaskListRsp{{
				RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
				Tasks: []*collectorpb.CollectionTask{
					makeTestKlineTask("stockcn", "t_plain", "纯日线", "1d", "dataset_plain", []string{"cn_hs300"}, false),
					makeTestKlineTask("stockcn", "t_extra", "全字段日线", "1d", "dataset_extra", []string{"cn_hs300"}, true),
				},
			}},
		}
		_, _, cmd := newTestDataKlineCommand(t, gw)
		cmd.SetArgs([]string{"--space-id", "stockcn", "--tag-id", "cn_hs300", "--interval", "1d", "--symbol", "600519.SH"})
		require.NoError(t, cmd.Execute())
		require.NotNil(t, gw.readReq)
		assert.Equal(t, "dataset_extra", gw.readReq.GetDatasetId())
	})

	t.Run("多条同态匹配时列出候选并要求传dataset-id", func(t *testing.T) {
		gw := &fakeKlineGateway{
			taskPages: []*collectorpb.GetTaskListRsp{{
				RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
				Tasks: []*collectorpb.CollectionTask{
					makeTestKlineTask("stockcn", "t_b", "全字段日线", "1d", "dataset_b", []string{"cn_hs300"}, true),
					makeTestKlineTask("stockcn", "t_a", "纯日线", "1d", "dataset_a", []string{"cn_hs300"}, true),
				},
			}},
		}
		_, _, cmd := newTestDataKlineCommand(t, gw)
		cmd.SetArgs([]string{"--space-id", "stockcn", "--tag-id", "cn_hs300", "--interval", "1d", "--symbol", "600519.SH"})
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "匹配到多个 K 线采集任务")
		assert.Contains(t, err.Error(), "dataset_a")
		assert.Contains(t, err.Error(), "dataset_b")
		assert.Contains(t, err.Error(), "--dataset-id")
		assert.Nil(t, gw.readReq)
	})

	t.Run("未找到匹配任务时提示查看任务列表", func(t *testing.T) {
		gw := &fakeKlineGateway{
			taskPages: []*collectorpb.GetTaskListRsp{{
				RetInfo: &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS},
			}},
		}
		_, _, cmd := newTestDataKlineCommand(t, gw)
		cmd.SetArgs([]string{"--space-id", "crypto", "--tag-id", "missing_tag", "--interval", "5m", "--symbol", "BTC-USDT"})
		err := cmd.Execute()
		require.Error(t, err)
		assert.Contains(t, err.Error(), "未找到标签")
		assert.Contains(t, err.Error(), "collector task list")
		assert.Nil(t, gw.readReq)
	})
}

func TestDataKlineValidatesRequiredFlagsAndRange(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "缺少 space-id", args: []string{"--dataset-id", "d1", "--symbol", "BTC-USDT"}, want: "space-id"},
		{name: "缺少 symbol", args: []string{"--space-id", "crypto", "--dataset-id", "d1"}, want: "symbol"},
		{name: "dataset-id 和 tag-id 都未传", args: []string{"--space-id", "crypto", "--symbol", "BTC-USDT"}, want: "--dataset-id 或 --tag-id"},
		{name: "dataset-id 和 tag-id 同时传", args: []string{"--space-id", "crypto", "--dataset-id", "d1", "--tag-id", "t1", "--symbol", "BTC-USDT"}, want: "不能同时指定"},
		{name: "空 interval", args: []string{"--space-id", "crypto", "--dataset-id", "d1", "--symbol", "BTC-USDT", "--interval", " "}, want: "--interval"},
		{name: "非法大写偏移单位", args: []string{"--space-id", "crypto", "--dataset-id", "d1", "--symbol", "BTC-USDT", "--interval", "1h@15M"}, want: "--interval"},
		{name: "非法周期", args: []string{"--space-id", "crypto", "--dataset-id", "d1", "--symbol", "BTC-USDT", "--interval", "7m"}, want: "--interval"},
		{name: "日线不支持偏移", args: []string{"--space-id", "crypto", "--dataset-id", "d1", "--symbol", "BTC-USDT", "--interval", "1d@15m"}, want: "--interval"},
		{name: "limit 为 0", args: []string{"--space-id", "crypto", "--dataset-id", "d1", "--symbol", "BTC-USDT", "--limit", "0"}, want: "1..1000"},
		{name: "limit 超上限", args: []string{"--space-id", "crypto", "--dataset-id", "d1", "--symbol", "BTC-USDT", "--limit", "1001"}, want: "1..1000"},
		{name: "timeout 为 0", args: []string{"--space-id", "crypto", "--dataset-id", "d1", "--symbol", "BTC-USDT", "--timeout", "0s"}, want: "--timeout"},
		{name: "负 timeout", args: []string{"--space-id", "crypto", "--dataset-id", "d1", "--symbol", "BTC-USDT", "--timeout", "-1s"}, want: "--timeout"},
		{name: "非法起始时间", args: []string{"--space-id", "crypto", "--dataset-id", "d1", "--symbol", "BTC-USDT", "--from", "today"}, want: "RFC3339"},
		{name: "起止时间倒挂", args: []string{"--space-id", "crypto", "--dataset-id", "d1", "--symbol", "BTC-USDT", "--from", "2026-08-28T02:00:00Z", "--to", "2026-08-28T01:00:00Z"}, want: "--from"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			gw := &fakeKlineGateway{}
			_, _, cmd := newTestDataKlineCommand(t, gw)
			cmd.SetArgs(test.args)
			err := cmd.Execute()
			require.Error(t, err)
			assert.Contains(t, err.Error(), test.want)
			assert.Nil(t, gw.readReq)
		})
	}
}

func TestDataKlineRPCTimeout(t *testing.T) {
	gw := &fakeKlineGateway{readWait: true}
	_, _, cmd := newTestDataKlineCommand(t, gw)
	cmd.SetArgs([]string{"--space-id", "crypto", "--dataset-id", "d1", "--symbol", "BTC-USDT", "--timeout", "10ms"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), "deadline exceeded")
}

func TestDataKlineRejectsBusinessAndRPCFailures(t *testing.T) {
	gw := &fakeKlineGateway{readErr: errors.New("rpc unavailable")}
	_, _, cmd := newTestDataKlineCommand(t, gw)
	cmd.SetArgs([]string{"--space-id", "crypto", "--dataset-id", "d1", "--symbol", "BTC-USDT"})
	err := cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rpc unavailable")

	gw = &fakeKlineGateway{readRsp: &pb.ReadTimeSeriesRowsRsp{RetInfo: &pb.RetInfo{Code: pb.ErrorCode_INVALID_PARAM, Msg: "bad selector"}}}
	_, _, cmd = newTestDataKlineCommand(t, gw)
	cmd.SetArgs([]string{"--space-id", "crypto", "--dataset-id", "d1", "--symbol", "BTC-USDT"})
	err = cmd.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bad selector")
}

func TestDataKlineWritesAtomic0600Output(t *testing.T) {
	gw := &fakeKlineGateway{readRsp: &pb.ReadTimeSeriesRowsRsp{RetInfo: &pb.RetInfo{Code: pb.ErrorCode_SUCCESS}}}
	stdout, _, cmd := newTestDataKlineCommand(t, gw)
	output := filepath.Join(t.TempDir(), "rows.json")
	cmd.SetArgs([]string{"--space-id", "crypto", "--dataset-id", "d1", "--symbol", "BTC-USDT", "--interval", " 1H ", "--output", output})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, "1h", gw.readReq.GetSelectors()[0].GetFrequency())
	assert.Empty(t, stdout.String())
	info, err := os.Stat(output)
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
	raw, err := os.ReadFile(output)
	require.NoError(t, err)
	assert.Contains(t, string(raw), "ret_info")
	var rsp pb.ReadTimeSeriesRowsRsp
	require.NoError(t, protojson.Unmarshal(raw, &rsp))
}

func TestDataKlineRejectsInputFileAsOutput(t *testing.T) {
	gw := &fakeKlineGateway{readRsp: &pb.ReadTimeSeriesRowsRsp{RetInfo: &pb.RetInfo{Code: pb.ErrorCode_SUCCESS}}}
	manifest := filepath.Join(t.TempDir(), "moox.toml")
	original := "hosts = {}\n"
	require.NoError(t, os.WriteFile(manifest, []byte(original), 0o600))
	_, _, cmd := newTestDataKlineCommand(t, gw)
	cmd.SetArgs([]string{"--file", manifest, "--space-id", "crypto", "--dataset-id", "d1", "--symbol", "BTC-USDT", "--output", manifest})
	err := cmd.Execute()
	require.ErrorContains(t, err, "不能是同一个文件")
	assert.Nil(t, gw.readReq)
	raw, readErr := os.ReadFile(manifest)
	require.NoError(t, readErr)
	assert.Equal(t, original, string(raw))
}

func TestDataCommandRemovesSkillSubcommand(t *testing.T) {
	for _, sub := range dataCmd.Commands() {
		assert.NotEqual(t, "skill", sub.Name(), "data skill 子命令已删除")
	}
}
