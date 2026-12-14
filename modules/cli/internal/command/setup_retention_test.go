package command

import (
	"context"
	"strconv"
	"testing"

	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/storagepolicy"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func lookbackPlan(spaceID, freq string, window int) setupFactorPlan {
	// 定义的回看按参数上限推导，上限就是 window；固定成员按自己的参数，这里也取 window。
	spec := "params:\n  window: {type: int, min: 2, max: " + strconv.Itoa(window) + ", default: 2}\noutput: close / ts_mean(close, window)\n"
	taskID := "ftask_prices_" + freq
	return setupFactorPlan{
		Tasks: []setupFactorTask{{
			TaskID: taskID, Name: "行情因子", SpaceID: spaceID, SourceDatasetID: "dataset_prices", Freq: freq,
			Members: []setupFactorMember{{FactorID: "bias", Kind: "fixed", Params: map[string]float64{"window": float64(window)}, Status: "enabled"}},
		}},
		Definitions: []setupFactorDefinition{{FactorID: "bias", Name: "bias", Spec: spec}},
	}
}

// 保留期必须大于因子回看根数：crypto（7×24，精确）装不下报错并给出至少要调到多少；装得下无提示；永久保留不检查。
func TestFactorRetentionFindingsCrypto(t *testing.T) {
	policy := storagepolicy.Default() // crypto 1h = 420d = 10080 根

	errs, warnings := factorRetentionFindings(policy, lookbackPlan("crypto", "1h", 200))
	require.Empty(t, errs)
	require.Empty(t, warnings)

	policy.Retention.Spaces = map[string]map[string]string{"crypto": {"1h": "100h"}}
	errs, warnings = factorRetentionFindings(policy, lookbackPlan("crypto", "1h", 200))
	require.Empty(t, warnings)
	require.Len(t, errs, 1)
	require.Contains(t, errs[0], "ftask_prices_1h")
	require.Contains(t, errs[0], "回看 200 根")
	require.Contains(t, errs[0], "约 100 根")
	require.Contains(t, errs[0], "storage_retention.spaces.crypto.1h")
	require.Contains(t, errs[0], "至少调到 201h", "回看 200 根要装下 201 根")

	// 刚好相等也不够：窗口里还要有当前这一根。
	policy.Retention.Spaces = map[string]map[string]string{"crypto": {"1h": "200h"}}
	errs, _ = factorRetentionFindings(policy, lookbackPlan("crypto", "1h", 200))
	require.Len(t, errs, 1)

	policy.Retention.Spaces = map[string]map[string]string{"crypto": {"1h": "forever"}}
	errs, warnings = factorRetentionFindings(policy, lookbackPlan("crypto", "1h", 200))
	require.Empty(t, errs)
	require.Empty(t, warnings)
}

// 交易时段市场按日历估算，装不下只提醒不报错；停用的成员不参与；表达式不合法的由导入时报错，这里跳过。
func TestFactorRetentionFindingsDisabledMembersAndInvalidSpecAreIgnored(t *testing.T) {
	policy := storagepolicy.Default()
	policy.Retention.Spaces = map[string]map[string]string{"stockcn": {"1m": "24h"}}
	plan := lookbackPlan("stockcn", "1m", 500)
	plan.Tasks[0].Members[0].Status = "disabled"
	errs, warnings := factorRetentionFindings(policy, plan)
	require.Empty(t, errs)
	require.Empty(t, warnings)

	plan = lookbackPlan("crypto", "1h", 200)
	plan.Definitions[0].Spec = "outputs: {"
	policy.Retention.Spaces = map[string]map[string]string{"crypto": {"1h": "10h"}}
	errs, warnings = factorRetentionFindings(policy, plan)
	require.Empty(t, errs)
	require.Empty(t, warnings)
}

// 固定成员按自己的参数核对保留期，可变成员按定义的最坏情况：默认参数的固定成员回看 2 根，100h 装得下；可变成员按 200 根，装不下。
func TestFactorRetentionFindingsUsesFixedMemberParams(t *testing.T) {
	policy := storagepolicy.Default()
	policy.Retention.Spaces = map[string]map[string]string{"crypto": {"1h": "100h"}}
	plan := lookbackPlan("crypto", "1h", 200)
	plan.Tasks[0].Members[0].Params = nil
	errs, _ := factorRetentionFindings(policy, plan)
	require.Empty(t, errs)

	plan.Tasks[0].Members[0].Kind = "var"
	errs, _ = factorRetentionFindings(policy, plan)
	require.Len(t, errs, 1)
	require.Contains(t, errs[0], "回看 200 根")
}

// 偏移频率保留期预检：
// 1. 读不到源频率时按目标基础周期（1h）查保留期，报错提示的配置键写基础周期 1h，绝不写 1h@15m；
// 2. 能读到源频率（如 15m）时按目标与源两者保留期较小者判断；源更短时提示调大源基础周期（15m）。
func TestFactorRetentionFindingsOffsetAndSourceRetention(t *testing.T) {
	// 1. 无源频率：按基础周期 1h 查保留期。
	policy := storagepolicy.Default()
	policy.Retention.Spaces = map[string]map[string]string{"crypto": {"1h": "100h"}}
	plan := lookbackPlan("crypto", "1h@15m", 200)
	errs, warnings := factorRetentionFindings(policy, plan)
	require.Empty(t, warnings)
	require.Len(t, errs, 1)
	require.Contains(t, errs[0], "频率 1h@15m")
	require.Contains(t, errs[0], "storage_retention.spaces.crypto.1h")
	require.Contains(t, errs[0], "storage_retention.defaults.1h")
	require.Contains(t, errs[0], "至少调到 201h")
	require.NotContains(t, errs[0], "storage_retention.spaces.crypto.1h@15m")
	require.NotContains(t, errs[0], "storage_retention.defaults.1h@15m")

	// 2. 源频率 15m 保留期更短（默认 15m=105d=2520h < 1h=420d=10080h）：回看 3000 根 1h 需要 3001h，被 15m 卡住。
	defaultPolicy := storagepolicy.Default()
	withSource := lookbackPlan("crypto", "1h@15m", 3000)
	withSource.Tasks[0].SourceFreq = "15m"
	errs, _ = factorRetentionFindings(defaultPolicy, withSource)
	require.Len(t, errs, 1)
	require.Contains(t, errs[0], "受源频率 15m 保留期限制")
	require.Contains(t, errs[0], "约 2520 根")
	require.Contains(t, errs[0], "storage_retention.spaces.crypto.15m")
	require.Contains(t, errs[0], "storage_retention.defaults.15m")
	require.Contains(t, errs[0], "至少调到 3001h")
	require.NotContains(t, errs[0], "1h@15m（没有空间覆盖")
	require.NotContains(t, errs[0], "spaces.crypto.1h@15m")

	// 调大源 15m 到 400d 后通过。
	expanded := storagepolicy.Default()
	expanded.Retention.Spaces = map[string]map[string]string{"crypto": {"15m": "400d"}}
	errs, _ = factorRetentionFindings(expanded, withSource)
	require.Empty(t, errs)

	// 3. 源 15m 足够长（400d），但目标 1h 被调短到 100h：按较小者（目标 1h）报错，配置键写 1h。
	targetShorter := storagepolicy.Default()
	targetShorter.Retention.Spaces = map[string]map[string]string{"crypto": {"15m": "400d", "1h": "100h"}}
	shortPlan := lookbackPlan("crypto", "1h@15m", 200)
	shortPlan.Tasks[0].SourceFreq = "15m"
	errs, _ = factorRetentionFindings(targetShorter, shortPlan)
	require.Len(t, errs, 1)
	require.Contains(t, errs[0], "storage_retention.spaces.crypto.1h")
	require.NotContains(t, errs[0], "spaces.crypto.1h@15m")
}

type retentionMetadataGateway struct {
	datasets map[string]*storagepb.Dataset
}

func (g retentionMetadataGateway) Invoke(_ context.Context, service, method string, req, rsp any) error {
	if service != metadataServiceName || method != "GetDataset" {
		return nil
	}
	r := req.(*storagepb.GetDatasetReq)
	out := rsp.(*storagepb.GetDatasetRsp)
	out.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
	if ds, ok := g.datasets[r.GetSpaceId()+"/"+r.GetDatasetId()]; ok {
		out.Dataset = proto.Clone(ds).(*storagepb.Dataset)
	}
	return nil
}

// enrichFactorPlanSourceFreqs 从 Storage 元数据追溯合成链（支持多级串联合成），挑出保留期最短的上游源频率。
func TestEnrichFactorPlanSourceFreqsResolvesResampleChain(t *testing.T) {
	gw := retentionMetadataGateway{
		datasets: map[string]*storagepb.Dataset{
			"crypto/ds_1h_15m": {
				SpaceId: "crypto", DatasetId: "ds_1h_15m", Frequency: "1h@15m",
				Attributes: map[string]string{"source_dataset_id": "ds_15m", "source_freq": "15m"},
			},
			"crypto/ds_15m": {
				SpaceId: "crypto", DatasetId: "ds_15m", Frequency: "15m",
				Attributes: map[string]string{"source_dataset_id": "ds_5m", "source_freq": "5m"},
			},
			"crypto/ds_5m": {
				SpaceId: "crypto", DatasetId: "ds_5m", Frequency: "5m",
				Attributes: map[string]string{"dataset_role": "raw_collection"},
			},
		},
	}
	policy := storagepolicy.Default() // 5m=35d < 15m=105d < 1h=420d
	plan := lookbackPlan("crypto", "1h@15m", 1000)
	plan.Tasks[0].SourceDatasetID = "ds_1h_15m"

	require.True(t, enrichFactorPlanSourceFreqs(context.Background(), gw, policy, &plan))
	require.Equal(t, "5m", plan.Tasks[0].SourceFreq)

	errs, _ := factorRetentionFindings(policy, plan)
	require.Len(t, errs, 1)
	require.Contains(t, errs[0], "storage_retention.spaces.crypto.5m")
	require.Contains(t, errs[0], "约 840 根")
}
