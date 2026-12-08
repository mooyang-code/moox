package command

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	factorpb "github.com/mooyang-code/moox/modules/factor/proto/factorgen"
	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGatewayCallAllowsNoConsoleNameServicesWithoutSpaceAndDeniesSyncTopology(t *testing.T) {
	gateway := &rpcFakeGateway{response: `{"ret_info":{"code":0},"agent_id":"a"}`}
	useRPCGateway(t, gateway)
	run := func(args ...string) error {
		cmd := newGatewayCallCommand()
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs(args)
		cmd.SetContext(context.Background())
		return cmd.Execute()
	}

	require.NoError(t, run("trpc.moox.hostagent.HostAgentMgr", "GetStatus"))
	require.NoError(t, run("trpc.moox.eventbus.EventBusMgr", "GetOverview"))
	require.NoError(t, run("trpc.moox.factor.EngineControl", "GetLifecycle"))
	assert.Equal(t, 3, gateway.calls)

	err := run("trpc.moox.ops.SysDeploy", "SyncTopology", "--yes")
	require.ErrorContains(t, err, "不允许调用")
	assert.Equal(t, 3, gateway.calls, "SyncTopology 被禁用，不应发起请求")
}

func TestMetadataUpsertAndAddColumnMergeExistingAttributes(t *testing.T) {
	t.Run("tag upsert preserves existing attributes when renaming", func(t *testing.T) {
		gateway := &rpcFakeGateway{responses: map[string]string{
			"GetTag":    `{"ret_info":{"code":0},"tag":{"space_id":"crypto","tag_id":"okx_swap","tag_name":"旧名","description":"旧说明","mode":"auto","builtin":false,"active_count":290,"attributes":{"market_type":"swap","sync.source":"okx"}}}`,
			"UpsertTag": `{"ret_info":{"code":0}}`,
		}}
		useRPCGateway(t, gateway)
		_, _, err := runSpecCommand(t, specByPath(t, "metadata", "tag", "upsert"), "--space-id", "crypto", "--tag-id", "okx_swap", "--name", "新名")
		require.NoError(t, err)
		var req struct {
			Tag map[string]any `json:"tag"`
		}
		require.NoError(t, json.Unmarshal(gateway.bodies["UpsertTag"], &req))
		assert.Equal(t, "新名", req.Tag["tag_name"])
		assert.Equal(t, "auto", req.Tag["mode"])
		assert.Equal(t, map[string]any{"market_type": "swap", "sync.source": "okx"}, req.Tag["attributes"])
		assert.NotContains(t, req.Tag, "active_count")
	})

	t.Run("tag upsert creates directly when not found", func(t *testing.T) {
		gateway := &rpcFakeGateway{responses: map[string]string{
			"GetTag":    `{"ret_info":{"code":5,"msg":"not found"}}`,
			"UpsertTag": `{"ret_info":{"code":0}}`,
		}}
		useRPCGateway(t, gateway)
		_, _, err := runSpecCommand(t, specByPath(t, "metadata", "tag", "upsert"), "--space-id", "crypto", "--tag-id", "new_tag", "--name", "新标签", "--attribute", "market_type=spot")
		require.NoError(t, err)
		var req struct {
			Tag map[string]any `json:"tag"`
		}
		require.NoError(t, json.Unmarshal(gateway.bodies["UpsertTag"], &req))
		assert.Equal(t, map[string]any{"market_type": "spot"}, req.Tag["attributes"])
	})

	t.Run("subject upsert preserves existing name timezone attributes", func(t *testing.T) {
		gateway := &rpcFakeGateway{responses: map[string]string{
			"GetSubject":    `{"ret_info":{"code":0},"subject":{"space_id":"crypto","subject_id":"BTC-USDT","name":"比特币","timezone":"UTC","status":"active","attributes":{"base":"BTC"}}}`,
			"UpsertSubject": `{"ret_info":{"code":0}}`,
		}}
		useRPCGateway(t, gateway)
		_, _, err := runSpecCommand(t, specByPath(t, "metadata", "subject", "upsert"), "--space-id", "crypto", "--subject-id", "BTC-USDT", "--status", "disabled")
		require.NoError(t, err)
		var req struct {
			Subject map[string]any `json:"subject"`
		}
		require.NoError(t, json.Unmarshal(gateway.bodies["UpsertSubject"], &req))
		assert.Equal(t, "比特币", req.Subject["name"])
		assert.Equal(t, "UTC", req.Subject["timezone"])
		assert.Equal(t, "disabled", req.Subject["status"])
		assert.Equal(t, map[string]any{"base": "BTC"}, req.Subject["attributes"])
	})

	t.Run("dataset add-column merges existing column definition", func(t *testing.T) {
		gateway := &rpcFakeGateway{responses: map[string]string{
			"ListDatasetColumns":  `{"ret_info":{"code":0},"columns":[{"space_id":"crypto","dataset_id":"ds1","column_name":"close","value_type":"FIELD_VALUE_TYPE_FLOAT64","display_name":"收盘价","group":"价格","required":true,"aliases":["c"],"status":"active","attributes":{"fill":"ffill"}}]}`,
			"UpsertDatasetColumn": `{"ret_info":{"code":0}}`,
		}}
		useRPCGateway(t, gateway)
		_, _, err := runSpecCommand(t, specByPath(t, "metadata", "dataset", "add-column"), "--space-id", "crypto", "--dataset-id", "ds1", "--column-name", "close", "--status", "disabled")
		require.NoError(t, err)
		var req struct {
			Column map[string]any `json:"column"`
		}
		require.NoError(t, json.Unmarshal(gateway.bodies["UpsertDatasetColumn"], &req))
		assert.Equal(t, "FIELD_VALUE_TYPE_FLOAT64", req.Column["value_type"])
		assert.Equal(t, "收盘价", req.Column["display_name"])
		assert.Equal(t, "价格", req.Column["group"])
		assert.Equal(t, true, req.Column["required"])
		assert.Equal(t, []any{"c"}, req.Column["aliases"])
		assert.Equal(t, map[string]any{"fill": "ffill"}, req.Column["attributes"])
		assert.Equal(t, "disabled", req.Column["status"])
	})
}

func TestTradeUnblockTransferAndSettingsFlags(t *testing.T) {
	gateway := &rpcFakeGateway{
		response: `{"ret_info":{"code":0}}`,
		responses: map[string]string{
			"GetLogicalAccount": `{"ret_info":{"code":0},"logical_account":{"logical_account_id":"la-1","fund_settings":{"reserve_ratio":"0.05"},"order_settings":{"order_mode":"MARKET"}}}`,
		},
	}
	useRPCGateway(t, gateway)

	// trade blocked unblock 默认只预览，不需 --space-id。
	out, _, err := runSpecCommand(t, specByPath(t, "trade", "blocked", "unblock"), "--exchange", "binance", "--market-type", "spot", "--exchange-symbol", "FOOUSDT")
	require.NoError(t, err)
	assert.Equal(t, "UnblockInstrument", parsePreview(t, out)["method"])
	assert.Zero(t, gateway.calls)
	_, _, err = runSpecCommand(t, specByPath(t, "trade", "blocked", "unblock"), "--exchange", "binance", "--market-type", "spot", "--exchange-symbol", "FOOUSDT", "--yes")
	require.NoError(t, err)
	assert.JSONEq(t, `{"exchange":"binance","market_type":"spot","exchange_symbol":"FOOUSDT"}`, string(gateway.bodies["UnblockInstrument"]))

	// trade transfer resolve 默认只预览，需要 --space-id。
	out, _, err = runSpecCommand(t, specByPath(t, "trade", "transfer", "resolve"), "--space-id", "crypto", "--transfer-id", "tx-1", "--result", "COMPLETED", "--note", "已核对")
	require.NoError(t, err)
	assert.Equal(t, "ResolveWalletTransfer", parsePreview(t, out)["method"])
	_, _, err = runSpecCommand(t, specByPath(t, "trade", "transfer", "resolve"), "--space-id", "crypto", "--transfer-id", "tx-1", "--result", "COMPLETED", "--note", "已核对", "--yes")
	require.NoError(t, err)
	assert.JSONEq(t, `{"transfer_id":"tx-1","result":"COMPLETED","note":"已核对"}`, string(gateway.bodies["ResolveWalletTransfer"]))

	// trade logical fund-settings 保证金率监控新参数与 BNB 金额说明。
	fundSpec := specByPath(t, "trade", "logical", "fund-settings")
	bnbFlag := buildRPCCommand(fundSpec).Flags().Lookup("bnb-reserve-amount")
	require.NotNil(t, bnbFlag)
	assert.Contains(t, bnbFlag.Usage, "USDT")
	assert.Contains(t, bnbFlag.Usage, "10")
	_, _, err = runSpecCommand(t, fundSpec, "--space-id", "crypto", "--logical-account-id", "la-1",
		"--margin-ratio-threshold", "0.6", "--unified-mmr-threshold", "1.8", "--margin-reduce-ratio", "0.15",
		"--margin-monitor-disabled=false", "--dust-convert-interval-days", "7",
		"--stablecoin-margin", `{"USDT":"0.8","USDC":"0.2"}`, "--margin-coins", `{"WBETH":"3000"}`,
		"--arbitrage-base-assets", "BTC,ETH", "--yes")
	require.NoError(t, err)
	var fundReq struct {
		Settings map[string]any `json:"settings"`
	}
	require.NoError(t, json.Unmarshal(gateway.bodies["UpdateLogicalAccountFundSettings"], &fundReq))
	assert.Equal(t, "0.05", fundReq.Settings["reserve_ratio"])
	assert.Equal(t, "0.6", fundReq.Settings["margin_ratio_threshold"])
	assert.Equal(t, "1.8", fundReq.Settings["unified_mmr_threshold"])
	assert.Equal(t, "0.15", fundReq.Settings["margin_reduce_ratio"])
	assert.Equal(t, false, fundReq.Settings["margin_monitor_disabled"])
	assert.Equal(t, float64(7), fundReq.Settings["dust_convert_interval_days"])
	assert.Equal(t, []any{"BTC", "ETH"}, fundReq.Settings["arbitrage_base_assets"])

	// trade logical order-settings 新增 6 个参数。
	_, _, err = runSpecCommand(t, specByPath(t, "trade", "logical", "order-settings"), "--space-id", "crypto", "--logical-account-id", "la-1",
		"--hourly-cap-spot", `{"*":"50000"}`, "--hourly-cap-swap", `{"BTC-USDT-SWAP":"80000"}`,
		"--randomize-split", "--max-attempts", "6", "--resting-ratio", "0.3", "--resting-ttl-seconds", "120", "--yes")
	require.NoError(t, err)
	var orderReq struct {
		Settings map[string]any `json:"settings"`
	}
	require.NoError(t, json.Unmarshal(gateway.bodies["UpdateLogicalAccountOrderSettings"], &orderReq))
	assert.Equal(t, "MARKET", orderReq.Settings["order_mode"])
	assert.Equal(t, true, orderReq.Settings["randomize_split"])
	assert.Equal(t, float64(6), orderReq.Settings["max_attempts"])
	assert.Equal(t, "0.3", orderReq.Settings["resting_ratio"])
	assert.Equal(t, float64(120), orderReq.Settings["resting_ttl_seconds"])

	// trade fills 支持 --logical-account-id。
	_, _, err = runSpecCommand(t, specByPath(t, "trade", "fills"), "--space-id", "crypto", "--logical-account-id", "la-1")
	require.NoError(t, err)
	assert.Contains(t, string(gateway.bodies["ListFills"]), `"logical_account_id":"la-1"`)
}

func TestConditionalDestructiveAndStrategyInstanceMerge(t *testing.T) {
	gateway := &rpcFakeGateway{responses: map[string]string{
		"GetSpace":               `{"ret_info":{"code":0},"space":{"space_id":"crypto","name":"加密","status":"active"}}`,
		"UpdateSpace":            `{"ret_info":{"code":0}}`,
		"GetStrategyInstance":    `{"ret_info":{"code":0},"instance":{"instance_id":"ins-1","space_id":"crypto","strategy_id":"s-1","logical_account_id":"la-live","factor_tasks":{"spot":"ft-1"}}}`,
		"UpdateStrategyInstance": `{"ret_info":{"code":0}}`,
		"CreateStrategyInstance": `{"ret_info":{"code":0}}`,
		"GetTaskDetail":          `{"ret_info":{"code":0},"task":{"task_id":"t1","task_name":"A股日线","description":"d","enabled":true,"collect_params":{"frequency":"1d","output_fields":["open","close"]}}}`,
		"UpdateTask":             `{"ret_info":{"code":0}}`,
	}}
	useRPCGateway(t, gateway)

	// space update 停用时预览，改名时直接执行。
	out, _, err := runSpecCommand(t, specByPath(t, "space", "update"), "--space-id", "crypto", "--status", "disabled")
	require.NoError(t, err)
	assert.Equal(t, "UpdateSpace", parsePreview(t, out)["method"])
	assert.NotContains(t, gateway.methods, "UpdateSpace")

	// strategy instance create --enable 预览，不带 --enable 直接执行。
	out, _, err = runSpecCommand(t, specByPath(t, "strategy", "instance", "create"), "--space-id", "crypto", "--strategy-id", "s-1", "--enable")
	require.NoError(t, err)
	assert.Equal(t, "CreateStrategyInstance", parsePreview(t, out)["method"])
	assert.NotContains(t, gateway.methods, "CreateStrategyInstance")
	_, _, err = runSpecCommand(t, specByPath(t, "strategy", "instance", "create"), "--space-id", "crypto", "--strategy-id", "s-1")
	require.NoError(t, err)
	assert.Contains(t, gateway.methods, "CreateStrategyInstance")

	// strategy instance update 漏传 --logical-account-id 保留原实盘账户，且默认预览。
	out, _, err = runSpecCommand(t, specByPath(t, "strategy", "instance", "update"), "--space-id", "crypto", "--instance-id", "ins-1", "--strategy-id", "s-2")
	require.NoError(t, err)
	preview := parsePreview(t, out)
	reqPreview := preview["request"].(map[string]any)["instance"].(map[string]any)
	assert.Equal(t, "la-live", reqPreview["logical_account_id"], "未传 --logical-account-id 时必须保留原实盘账户")
	assert.Equal(t, "s-2", reqPreview["strategy_id"])

	// 显式传 --logical-account-id "" 才能解绑为观察实例。
	_, _, err = runSpecCommand(t, specByPath(t, "strategy", "instance", "update"), "--space-id", "crypto", "--instance-id", "ins-1", "--logical-account-id", "", "--yes")
	require.NoError(t, err)
	var updateReq struct {
		Instance map[string]any `json:"instance"`
	}
	require.NoError(t, json.Unmarshal(gateway.bodies["UpdateStrategyInstance"], &updateReq))
	assert.Equal(t, "", updateReq.Instance["logical_account_id"])
	assert.Equal(t, "s-1", updateReq.Instance["strategy_id"])

	// collector task update 改 notice-groups 时保留原 frequency 与 output_fields，序列化为服务端要求的二维数组 [][]string，且默认预览。
	out, _, err = runSpecCommand(t, specByPath(t, "collector", "task", "update"), "--space-id", "crypto", "--task-id", "t1", "--notice-groups", "分红|派息,回购")
	require.NoError(t, err)
	taskPreview := parsePreview(t, out)["request"].(map[string]any)["task"].(map[string]any)
	paramsPreview := taskPreview["collect_params"].(map[string]any)
	assert.Equal(t, "1d", paramsPreview["frequency"])
	assert.Equal(t, []any{"open", "close"}, paramsPreview["output_fields"])
	assert.Equal(t, []any{[]any{"分红", "派息"}, []any{"回购"}}, paramsPreview["notice_groups"])

	// 同时支持显式二维 JSON 数组输入、--data 原生 JSON 数组输入、'[]' 清空删除键以及 400 字节上限拦截。
	out, _, err = runSpecCommand(t, specByPath(t, "collector", "task", "update"), "--space-id", "crypto", "--task-id", "t1", "--notice-groups", `[["业绩预告"],["减持"]]`)
	require.NoError(t, err)
	jsonParamsPreview := parsePreview(t, out)["request"].(map[string]any)["task"].(map[string]any)["collect_params"].(map[string]any)
	assert.Equal(t, []any{[]any{"业绩预告"}, []any{"减持"}}, jsonParamsPreview["notice_groups"])

	out, _, err = runSpecCommand(t, specByPath(t, "collector", "task", "update"), "--space-id", "crypto", "--task-id", "t1", "--data", `{"task":{"collect_params":{"notice_groups":[["分红","派息"],["回购"]]}}}`)
	require.NoError(t, err)
	dataParamsPreview := parsePreview(t, out)["request"].(map[string]any)["task"].(map[string]any)["collect_params"].(map[string]any)
	assert.Equal(t, []any{[]any{"分红", "派息"}, []any{"回购"}}, dataParamsPreview["notice_groups"])

	out, _, err = runSpecCommand(t, specByPath(t, "collector", "task", "update"), "--space-id", "crypto", "--task-id", "t1", "--notice-groups", "[]")
	require.NoError(t, err)
	clearedParamsPreview := parsePreview(t, out)["request"].(map[string]any)["task"].(map[string]any)["collect_params"].(map[string]any)
	_, hasClearedKey := clearedParamsPreview["notice_groups"]
	assert.False(t, hasClearedKey, "传 '[]' 清空后应移除 notice_groups 键而不残留空切片")

	_, _, err = runSpecCommand(t, specByPath(t, "collector", "task", "update"), "--space-id", "crypto", "--task-id", "t1", "--notice-groups", strings.Repeat("超长公告关键词", 30))
	require.ErrorContains(t, err, "400 字节")
}

func TestSetupOperatorRegisterSyncsControlCATrustBeforeReplacingRemoteKey(t *testing.T) {
	physBase, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	opDir := filepath.Join(physBase, "operator")
	require.NoError(t, os.MkdirAll(opDir, 0o700))
	snapshot := testSetupSnapshot(t)
	var callOrder []string
	registeredID, registeredKey := "", ""
	syncedDir := ""
	cmd := newSetupCommand(setupDeps{
		load: func(string) (*setupSnapshot, error) { return snapshot, nil },
		registerIdentity: func(_ context.Context, _ *setupSnapshot, identity, publicKey string) error {
			callOrder = append(callOrder, "register")
			registeredID, registeredKey = identity, publicKey
			return nil
		},
		syncOperatorTrust: func(_ context.Context, _ *setupSnapshot, operatorDir string) (string, error) {
			callOrder = append(callOrder, "sync_ca")
			syncedDir = operatorDir
			return "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", nil
		},
	})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"operator", "--register", "--file", "moox.toml", "--operator-dir", opDir})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, []string{"sync_ca", "register"}, callOrder, "必须先验证并落盘根证书，再替换远端控制机登记的公钥")
	assert.Equal(t, "moox-cli", registeredID)
	assert.NotEmpty(t, registeredKey)
	assert.Equal(t, opDir, syncedDir)
	assert.Contains(t, out.String(), `"registered":true`)
	assert.Contains(t, out.String(), `"ca_sha256":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"`)
	assert.NotContains(t, out.String(), "setup deploy --host")

	// 当 syncOperatorTrust 失败（如跨集群 CA 冲突或目录含软链）时，绝不能调用 registerIdentity 踢掉原操作电脑。
	remoteCalled := false
	failCmd := newSetupCommand(setupDeps{
		load: func(string) (*setupSnapshot, error) { return snapshot, nil },
		registerIdentity: func(_ context.Context, _ *setupSnapshot, _, _ string) error {
			remoteCalled = true
			return nil
		},
		syncOperatorTrust: func(_ context.Context, _ *setupSnapshot, _ string) (string, error) {
			return "", fmt.Errorf("operator_trust_failed: installed operator identity belongs to another control CA")
		},
	})
	failCmd.SetArgs([]string{"operator", "--register", "--file", "moox.toml", "--operator-dir", opDir})
	require.ErrorContains(t, failCmd.Execute(), "operator_trust_failed")
	assert.False(t, remoteCalled, "根证书同步失败时不得改写控制机上的 moox-cli 公钥")
}

func TestStrategyInstanceDeleteIncludesSourceFactorTasks(t *testing.T) {
	gateway := &rpcFakeGateway{responses: map[string]string{
		"GetFactorTask": `{"ret_info":{"code":0},"factor_task":{"task_id":"ft","name":"测试","result_dataset_id":"ds","bound_instance_id":"ins-1"}}`,
	}}
	instance := &strategypb.StrategyInstance{
		InstanceId: "ins-1",
		FactorTasks: map[string]string{
			"spot":       "ft-spot",
			"daily:spot": "ft-daily-spot",
			"daily:swap": "ft-daily-swap",
		},
	}
	tasks, err := strategyDeleteTasks(context.Background(), gateway, instance)
	require.NoError(t, err)
	require.Len(t, tasks, 3)
	assert.Equal(t, "spot", tasks[0].Market)
	assert.Equal(t, "daily:spot", tasks[1].Market)
	assert.Equal(t, "daily:swap", tasks[2].Market)
}

func TestUdfPreviewParsesParamsJSON(t *testing.T) {
	g := &udfFakeGateway{rsp: &factorpb.PreviewFactorRsp{RetInfo: udfOK()}}
	useUdfGateway(t, g)
	specPath := filepath.Join(t.TempDir(), "f.yaml")
	require.NoError(t, os.WriteFile(specPath, []byte("name: f\n"), 0o600))
	err := runUdfPreview(context.Background(), &bytes.Buffer{}, udfPreviewOptions{
		SpaceID: "crypto",
		Ref:     "ts_mean_udf@" + testHash,
		Spec:    specPath,
		Task:    "ft-1",
		Params:  `{"window":{"default_value":20,"overrides":{"BTC-USDT":30}}}`,
	})
	require.NoError(t, err)
	req, ok := g.req.(*factorpb.PreviewFactorReq)
	require.True(t, ok)
	require.Contains(t, req.GetParams(), "window")
	assert.Equal(t, float64(20), req.GetParams()["window"].GetDefaultValue())
	assert.Equal(t, float64(30), req.GetParams()["window"].GetOverrides()["BTC-USDT"])
}
