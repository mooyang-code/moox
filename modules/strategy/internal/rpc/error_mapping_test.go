package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	trpc "trpc.group/trpc-go/trpc-go"

	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/internal/tradeowner"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"
	"github.com/mooyang-code/moox/packages/commonpb"
)

// 1E-1：统一 lookupError / writeError 映射：区分记录不存在（NOT_FOUND）、冲突（CONFLICT）、
// 请求与业务校验拒绝（INVALID_PARAM）以及底层数据库错误（INNER_ERR，不得折成 INVALID_PARAM）。
func TestStrategyRPCUnifiedLookupAndWriteErrors(t *testing.T) {
	h := newHarness(t)
	h.createStrategy("s1", demoDSL)
	h.createStrategy("member_spot", spotMemberDSL)
	h.createStrategy("member_swap", swapMemberDSL)
	h.createStrategy("pool_1", poolDefDSL)

	createdEnabled := h.createInstance("i1", "s1", "ftask_a", "", true)
	requireOK(t, int32(createdEnabled.GetRetInfo().GetCode()), createdEnabled.GetRetInfo().GetMsg())
	sessionID := createdEnabled.GetInstance().GetSessionId()
	createdDisabled := h.createInstance("i2", "s1", "ftask_a", "", false)
	requireOK(t, int32(createdDisabled.GetRetInfo().GetCode()), createdDisabled.GetRetInfo().GetMsg())

	barEnd := h.now.Add(-time.Hour)
	if _, _, err := h.service.Store.CommitResult(h.ctx, store.CommitRequest{
		Result: store.Result{
			ResultID: "res_1", InstanceID: "i1", SessionID: sessionID,
			BarEndTime: barEnd, ValidUntil: barEnd.Add(2 * time.Hour), Status: store.StatusOK,
			DSLHash: createdEnabled.GetInstance().GetSessionId(), InputJSON: json.RawMessage(`{}`),
			TargetsJSON: json.RawMessage(`[]`), SummaryJSON: json.RawMessage(`{}`),
			PublishStatus: store.PublishNone, CreatedAt: barEnd,
		},
		Now: h.now,
	}); err != nil {
		t.Fatal(err)
	}

	// NOT_FOUND
	for name, code := range map[string]commonpb.ErrorCode{
		"UpdateStrategy":             mustCode(h.service.UpdateStrategy(h.ctx, &strategypb.UpdateStrategyReq{StrategyId: "missing", DslYaml: demoDSL})),
		"DeleteStrategy":             mustCode(h.service.DeleteStrategy(h.ctx, &strategypb.DeleteStrategyReq{StrategyId: "missing"})),
		"ListStrategyResults":        mustCode(h.service.ListStrategyResults(h.ctx, &strategypb.ListStrategyResultsReq{InstanceId: "missing"})),
		"GetStrategyResult":          mustCode(h.service.GetStrategyResult(h.ctx, &strategypb.GetStrategyResultReq{ResultId: "missing"})),
		"ListStrategyTargets":        mustCode(h.service.ListStrategyTargets(h.ctx, &strategypb.ListStrategyTargetsReq{InstanceId: "missing"})),
		"GetStrategyDisplaySettings": mustCode(h.service.GetStrategyDisplaySettings(h.ctx, &strategypb.GetStrategyDisplaySettingsReq{InstanceId: "missing"})),
		"SetStrategyDisplaySettings": mustCode(h.service.SetStrategyDisplaySettings(h.ctx, &strategypb.SetStrategyDisplaySettingsReq{InstanceId: "missing", Hidden: &strategypb.DisplayHidden{}})),
		"ConfirmStrategyInstance":    mustCode(h.service.ConfirmStrategyInstance(h.ctx, &strategypb.ConfirmStrategyInstanceReq{InstanceId: "missing"})),
	} {
		if code != commonpb.ErrorCode_NOT_FOUND {
			t.Fatalf("%s 不存在的资源应返回 NOT_FOUND，实际 %v", name, code)
		}
	}

	// CONFLICT
	if code := mustCode(h.service.CreateStrategy(h.ctx, &strategypb.CreateStrategyReq{Strategy: &strategypb.Strategy{StrategyId: "s1", DslYaml: demoDSL}})); code != commonpb.ErrorCode_CONFLICT {
		t.Fatalf("重复创建策略定义应返回 CONFLICT，实际 %v", code)
	}

	// INVALID_PARAM（业务拒绝与跨空间）
	other := trpc.BackgroundContext()
	trpc.SetMetaData(other, "x-space-id", []byte("stockcn"))
	for name, code := range map[string]commonpb.ErrorCode{
		"UpdateStrategy(enabled)":          mustCode(h.service.UpdateStrategy(h.ctx, &strategypb.UpdateStrategyReq{StrategyId: "s1", DslYaml: demoDSL})),
		"DeleteStrategy(by_instance)":      mustCode(h.service.DeleteStrategy(h.ctx, &strategypb.DeleteStrategyReq{StrategyId: "s1"})),
		"DeleteStrategy(by_pool)":          mustCode(h.service.DeleteStrategy(h.ctx, &strategypb.DeleteStrategyReq{StrategyId: "member_spot"})),
		"CreateInstance(missing_strategy)": mustCode(h.service.CreateStrategyInstance(h.ctx, &strategypb.CreateStrategyInstanceReq{Instance: &strategypb.StrategyInstance{InstanceId: "i3", StrategyId: "missing", FactorTasks: map[string]string{"spot": "ftask_a"}}})),
		"UpdateInstance(missing_strategy)": mustCode(h.service.UpdateStrategyInstance(h.ctx, &strategypb.UpdateStrategyInstanceReq{Instance: &strategypb.StrategyInstance{InstanceId: "i2", StrategyId: "missing"}})),
		"ConfirmInstance(no_account)":      mustCode(h.service.ConfirmStrategyInstance(h.ctx, &strategypb.ConfirmStrategyInstanceReq{InstanceId: "i1"})),
		"ConfirmInstance(disabled)":        mustCode(h.service.ConfirmStrategyInstance(h.ctx, &strategypb.ConfirmStrategyInstanceReq{InstanceId: "i2"})),
		"ConfirmInstance(other_space)":     mustCode(h.service.ConfirmStrategyInstance(other, &strategypb.ConfirmStrategyInstanceReq{InstanceId: "i1"})),
		"ListStrategyResults(other_space)": mustCode(h.service.ListStrategyResults(other, &strategypb.ListStrategyResultsReq{InstanceId: "i1"})),
		"GetStrategyResult(other_space)":   mustCode(h.service.GetStrategyResult(other, &strategypb.GetStrategyResultReq{ResultId: "res_1"})),
		"ListStrategyTargets(other_space)": mustCode(h.service.ListStrategyTargets(other, &strategypb.ListStrategyTargetsReq{InstanceId: "i1"})),
		"GetDisplaySettings(other_space)":  mustCode(h.service.GetStrategyDisplaySettings(other, &strategypb.GetStrategyDisplaySettingsReq{InstanceId: "i1"})),
		"SetDisplaySettings(other_space)":  mustCode(h.service.SetStrategyDisplaySettings(other, &strategypb.SetStrategyDisplaySettingsReq{InstanceId: "i1", Hidden: &strategypb.DisplayHidden{}})),
	} {
		if code != commonpb.ErrorCode_INVALID_PARAM {
			t.Fatalf("%s 业务拒绝或跨空间应返回 INVALID_PARAM，实际 %v", name, code)
		}
	}

	// INNER_ERR（关闭数据库后模拟底层存储错误，全部必须返回 INNER_ERR 而非 INVALID_PARAM）
	if err := h.service.Store.Close(); err != nil {
		t.Fatal(err)
	}
	for name, code := range map[string]commonpb.ErrorCode{
		"CreateStrategy":             mustCode(h.service.CreateStrategy(h.ctx, &strategypb.CreateStrategyReq{Strategy: &strategypb.Strategy{StrategyId: "s_new", DslYaml: demoDSL}})),
		"CreatePoolStrategy":         mustCode(h.service.CreateStrategy(h.ctx, &strategypb.CreateStrategyReq{Strategy: &strategypb.Strategy{StrategyId: "pool_new", DslYaml: poolDefDSL}})),
		"UpdateStrategy":             mustCode(h.service.UpdateStrategy(h.ctx, &strategypb.UpdateStrategyReq{StrategyId: "s1", DslYaml: demoDSL})),
		"DeleteStrategy":             mustCode(h.service.DeleteStrategy(h.ctx, &strategypb.DeleteStrategyReq{StrategyId: "s1"})),
		"CreateStrategyInstance":     mustCode(h.service.CreateStrategyInstance(h.ctx, &strategypb.CreateStrategyInstanceReq{Instance: &strategypb.StrategyInstance{InstanceId: "i_new", StrategyId: "s1", FactorTasks: map[string]string{"spot": "ftask_a"}}})),
		"UpdateStrategyInstance":     mustCode(h.service.UpdateStrategyInstance(h.ctx, &strategypb.UpdateStrategyInstanceReq{Instance: &strategypb.StrategyInstance{InstanceId: "i2", StrategyId: "s1"}})),
		"ConfirmStrategyInstance":    mustCode(h.service.ConfirmStrategyInstance(h.ctx, &strategypb.ConfirmStrategyInstanceReq{InstanceId: "i1"})),
		"ListStrategyResults":        mustCode(h.service.ListStrategyResults(h.ctx, &strategypb.ListStrategyResultsReq{InstanceId: "i1"})),
		"GetStrategyResult":          mustCode(h.service.GetStrategyResult(h.ctx, &strategypb.GetStrategyResultReq{ResultId: "res_1"})),
		"ListStrategyTargets":        mustCode(h.service.ListStrategyTargets(h.ctx, &strategypb.ListStrategyTargetsReq{InstanceId: "i1"})),
		"GetStrategyDisplaySettings": mustCode(h.service.GetStrategyDisplaySettings(h.ctx, &strategypb.GetStrategyDisplaySettingsReq{InstanceId: "i1"})),
		"SetStrategyDisplaySettings": mustCode(h.service.SetStrategyDisplaySettings(h.ctx, &strategypb.SetStrategyDisplaySettingsReq{InstanceId: "i1", Hidden: &strategypb.DisplayHidden{}})),
	} {
		if code != commonpb.ErrorCode_INNER_ERR {
			t.Fatalf("%s 底层存储错误应返回 INNER_ERR，实际 %v", name, code)
		}
	}
}

// ConfirmStrategyInstance 在 confirmable 阶段读取会话遇到数据库错误时必须返回 INNER_ERR，
// 业务前置拒绝（如 session_id 不匹配）则返回 INVALID_PARAM。
func TestConfirmStrategyInstanceMapsConfirmableStoreErrorToInnerErr(t *testing.T) {
	h := newHarness(t)
	h.createStrategy("s1", demoDSL)
	created := h.createInstance("i_acct", "s1", "ftask_a", "acct-1", true)
	requireOK(t, int32(created.GetRetInfo().GetCode()), created.GetRetInfo().GetMsg())

	if code := mustCode(h.service.ConfirmStrategyInstance(h.ctx, &strategypb.ConfirmStrategyInstanceReq{
		InstanceId: "i_acct", SessionId: "stale-session",
	})); code != commonpb.ErrorCode_INVALID_PARAM {
		t.Fatalf("会话不匹配应返回 INVALID_PARAM，实际 %v", code)
	}

	// 破坏 t_strategy_sessions 的 c_members_json 列：lockInstance 里的 GetInstance 仍可成功，
	// 但 confirmable 里的 GetSession 会返回底层 SQLite 错误，必须映射为 INNER_ERR。
	if err := h.service.Store.ExecForTest(`ALTER TABLE t_strategy_sessions RENAME COLUMN c_members_json TO c_members_json_broken;`); err != nil {
		t.Fatal(err)
	}
	if code := mustCode(h.service.ConfirmStrategyInstance(h.ctx, &strategypb.ConfirmStrategyInstanceReq{
		InstanceId: "i_acct",
	})); code != commonpb.ErrorCode_INNER_ERR {
		t.Fatalf("confirmable 读取会话的底层 DB 错误应返回 INNER_ERR，实际 %v", code)
	}
}

// 1E-2：InstrumentWeight.hold 透传覆盖目标列表、结果列表/详情以及回放逐期列表。
func TestInstrumentWeightHoldPassthrough(t *testing.T) {
	h := newHarness(t)
	h.createStrategy("s1", demoDSL)
	created := h.createInstance("i1", "s1", "ftask_a", "", true)
	requireOK(t, int32(created.GetRetInfo().GetCode()), created.GetRetInfo().GetMsg())
	sessionID := created.GetInstance().GetSessionId()

	targetsJSON := json.RawMessage(`[{"instrument_id":"BTC-USDT","target_weight":"0.6","market":"spot","hold":true},{"instrument_id":"ETH-USDT","target_weight":"0.4","market":"spot"}]`)
	barEnd := h.now.Add(-time.Hour)
	if _, _, err := h.service.Store.CommitResult(h.ctx, store.CommitRequest{
		Result: store.Result{
			ResultID: "res_hold", InstanceID: "i1", SessionID: sessionID,
			BarEndTime: barEnd, ValidUntil: barEnd.Add(2 * time.Hour), Status: store.StatusOK,
			DSLHash: "h1", InputJSON: json.RawMessage(`{}`), TargetsJSON: targetsJSON,
			SummaryJSON: json.RawMessage(`{}`), PublishStatus: store.PublishNone, CreatedAt: barEnd,
		},
		Now: h.now,
	}); err != nil {
		t.Fatal(err)
	}

	assertTargets := func(label string, targets []*strategypb.InstrumentWeight) {
		t.Helper()
		if len(targets) != 2 {
			t.Fatalf("%s 目标数量不符：%+v", label, targets)
		}
		if targets[0].GetInstrumentId() != "BTC-USDT" || !targets[0].GetHold() {
			t.Fatalf("%s 第一条目标应透传 hold=true：%+v", label, targets[0])
		}
		if targets[1].GetInstrumentId() != "ETH-USDT" || targets[1].GetHold() {
			t.Fatalf("%s 第二条目标应为 hold=false：%+v", label, targets[1])
		}
	}

	targetsRsp, _ := h.service.ListStrategyTargets(h.ctx, &strategypb.ListStrategyTargetsReq{InstanceId: "i1"})
	requireOK(t, int32(targetsRsp.GetRetInfo().GetCode()), targetsRsp.GetRetInfo().GetMsg())
	assertTargets("ListStrategyTargets", targetsRsp.GetTargets())

	listRsp, _ := h.service.ListStrategyResults(h.ctx, &strategypb.ListStrategyResultsReq{InstanceId: "i1"})
	requireOK(t, int32(listRsp.GetRetInfo().GetCode()), listRsp.GetRetInfo().GetMsg())
	if len(listRsp.GetResults()) != 1 {
		t.Fatalf("应返回 1 条结果：%+v", listRsp.GetResults())
	}
	assertTargets("ListStrategyResults", listRsp.GetResults()[0].GetTargets())

	getRsp, _ := h.service.GetStrategyResult(h.ctx, &strategypb.GetStrategyResultReq{ResultId: "res_hold"})
	requireOK(t, int32(getRsp.GetRetInfo().GetCode()), getRsp.GetRetInfo().GetMsg())
	assertTargets("GetStrategyResult", getRsp.GetResult().GetTargets())

	// 回放逐期列表同样透传 hold。
	started, _ := h.service.StartReplay(h.ctx, &strategypb.StartReplayReq{StrategyId: "s1", FactorTasks: map[string]string{"spot": "ftask_a"}, StartTime: ms("2026-09-02"), EndTime: ms("2026-09-03")})
	requireOK(t, int32(started.GetRetInfo().GetCode()), started.GetRetInfo().GetMsg())
	replayID := started.GetReplay().GetReplayId()
	if err := h.service.Store.AppendReplayChunk(h.ctx, replayID, []store.ReplayBar{{
		ReplayID:      replayID,
		BarEndTime:    barEnd,
		Status:        store.StatusOK,
		TargetsJSON:   targetsJSON,
		PositionsJSON: json.RawMessage(`{}`),
		SummaryJSON:   json.RawMessage(`{}`),
		ParamsJSON:    json.RawMessage(`{}`),
	}}, nil, h.now); err != nil {
		t.Fatal(err)
	}
	barsRsp, _ := h.service.ListReplayBars(h.ctx, &strategypb.ListReplayBarsReq{ReplayId: replayID})
	requireOK(t, int32(barsRsp.GetRetInfo().GetCode()), barsRsp.GetRetInfo().GetMsg())
	if len(barsRsp.GetBars()) != 1 {
		t.Fatalf("应返回 1 条回放 bar：%+v", barsRsp.GetBars())
	}
	assertTargets("ListReplayBars", barsRsp.GetBars()[0].GetTargets())
}

// operationError 只把故障判成内部错误，其余按参数错误返回；外面再包一层说明后分类不变。
func TestOperationErrorClassification(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want commonpb.ErrorCode
	}{
		{"普通业务拒绝", errors.New("组合账户 acct-1 已被启用实例 i1 绑定，请先停用该实例"), commonpb.ErrorCode_INVALID_PARAM},
		{"请求问题", &badRequestError{errors.New("策略定义 s1 不存在")}, commonpb.ErrorCode_INVALID_PARAM},
		{"库层业务拒绝", internalErr(fmt.Errorf("%w：实例已处于启用状态", store.ErrInvalid)), commonpb.ErrorCode_INVALID_PARAM},
		{"上游参数错误", &upstream.ServiceError{Operation: "读取 View", Code: commonpb.ErrorCode_INVALID_PARAM}, commonpb.ErrorCode_INVALID_PARAM},
		{"上游冲突", &upstream.ServiceError{Operation: "关联因子任务", Code: commonpb.ErrorCode_CONFLICT}, commonpb.ErrorCode_INVALID_PARAM},
		{"Trade 业务拒绝", &tradeowner.ResponseError{Operation: "读取", Code: commonpb.ErrorCode_INVALID_PARAM}, commonpb.ErrorCode_INVALID_PARAM},
		{"超时", context.DeadlineExceeded, commonpb.ErrorCode_INNER_ERR},
		{"取消", context.Canceled, commonpb.ErrorCode_INNER_ERR},
		{"库故障", internalErr(errors.New("sql: database is closed")), commonpb.ErrorCode_INNER_ERR},
		{"上游通信失败", &upstream.TransportError{Operation: "读取 View", Err: errors.New("dial tcp")}, commonpb.ErrorCode_INNER_ERR},
		{"Trade 通信失败", &tradeowner.TransportError{Operation: "关闭会话", Err: errors.New("dial tcp")}, commonpb.ErrorCode_INNER_ERR},
		{"上游内部错误", &upstream.ServiceError{Operation: "读取 View", Code: commonpb.ErrorCode_INNER_ERR}, commonpb.ErrorCode_INNER_ERR},
		{"Trade 内部错误", &tradeowner.ResponseError{Operation: "读取", Code: commonpb.ErrorCode_INNER_ERR}, commonpb.ErrorCode_INNER_ERR},
		{"记录不存在", store.ErrNotFound, commonpb.ErrorCode_NOT_FOUND},
	} {
		if got := operationError(tc.err).GetCode(); got != tc.want {
			t.Errorf("%s：应返回 %v，实际 %v", tc.name, tc.want, got)
		}
		if got := operationError(fmt.Errorf("实例已停用，但没有做完（%w）：稍后重试", tc.err)).GetCode(); got != tc.want {
			t.Errorf("%s 包一层后：应返回 %v，实际 %v", tc.name, tc.want, got)
		}
	}
}

// 启用：业务拒绝回 INVALID_PARAM；定义不存在的文案不变；读定义、写会话遇库故障回 INNER_ERR，不能说成“不存在”。
func TestSetStrategyInstanceEnabledMapsEnableErrors(t *testing.T) {
	h := newHarness(t)
	h.createStrategy("s1", demoDSL)
	h.createStrategy("s2", demoDSL)
	requireOK(t, int32(h.createInstance("i1", "s1", "ftask_a", "acct-1", true).GetRetInfo().GetCode()), "")
	requireOK(t, int32(h.createInstance("i2", "s1", "ftask_b", "acct-1", false).GetRetInfo().GetCode()), "")
	requireOK(t, int32(h.createInstance("i3", "s2", "ftask_c", "", false).GetRetInfo().GetCode()), "")
	requireOK(t, int32(h.createInstance("i4", "s1", "ftask_d", "", false).GetRetInfo().GetCode()), "")

	occupied := h.setEnabled("i2", true)
	if occupied.GetRetInfo().GetCode() != commonpb.ErrorCode_INVALID_PARAM || !strings.Contains(occupied.GetRetInfo().GetMsg(), "已被启用实例 i1 绑定") {
		t.Fatalf("组合账户已被占用应返回 INVALID_PARAM：%+v", occupied.GetRetInfo())
	}

	// 有实例引用的定义删不掉，直接在库里标成已删除。
	if err := h.service.Store.ExecForTest(`UPDATE t_strategy_defs SET c_deleted_at = 1 WHERE c_strategy_id = 's2';`); err != nil {
		t.Fatal(err)
	}
	missing := h.setEnabled("i3", true)
	if missing.GetRetInfo().GetCode() != commonpb.ErrorCode_INVALID_PARAM || !strings.Contains(missing.GetRetInfo().GetMsg(), "策略定义 s2 不存在") {
		t.Fatalf("定义不存在应返回 INVALID_PARAM 并说明不存在：%+v", missing.GetRetInfo())
	}

	// 写会话时库故障（触发器中止）：INNER_ERR。
	if err := h.service.Store.ExecForTest(`CREATE TRIGGER trg_test_session_insert_fails BEFORE INSERT ON t_strategy_sessions BEGIN SELECT RAISE(ABORT, 'injected failure'); END;`); err != nil {
		t.Fatal(err)
	}
	if rsp := h.setEnabled("i4", true); rsp.GetRetInfo().GetCode() != commonpb.ErrorCode_INNER_ERR {
		t.Fatalf("写会话的库故障应返回 INNER_ERR：%+v", rsp.GetRetInfo())
	}

	// 读定义时库故障：实例仍读得出，但定义表少了一列。
	if err := h.service.Store.ExecForTest(`ALTER TABLE t_strategy_defs RENAME COLUMN c_dsl_hash TO c_dsl_hash_broken;`); err != nil {
		t.Fatal(err)
	}
	broken := h.setEnabled("i4", true)
	if broken.GetRetInfo().GetCode() != commonpb.ErrorCode_INNER_ERR || strings.Contains(broken.GetRetInfo().GetMsg(), "不存在") {
		t.Fatalf("读定义的库故障应返回 INNER_ERR，且不能说成不存在：%+v", broken.GetRetInfo())
	}
}

// 停用：Trade 通信失败回 INNER_ERR，带指引的文案不变；Trade 明确拒绝仍回 INVALID_PARAM。
func TestSetStrategyInstanceEnabledMapsDisableErrors(t *testing.T) {
	h := newHarness(t)
	h.createStrategy("s1", demoDSL)
	requireOK(t, int32(h.createInstance("i1", "s1", "ftask_a", "acct-1", true).GetRetInfo().GetCode()), "")

	h.trade.closeErr = &tradeowner.TransportError{Operation: "关闭会话", Err: errors.New("dial tcp 10.0.0.1:1: connect: connection refused")}
	rsp := h.setEnabled("i1", false)
	if rsp.GetRetInfo().GetCode() != commonpb.ErrorCode_INNER_ERR || !strings.Contains(rsp.GetRetInfo().GetMsg(), "再点一次停用重试") {
		t.Fatalf("Trade 通信失败应返回 INNER_ERR 并保留重试指引：%+v", rsp.GetRetInfo())
	}
	if rsp.GetInstance().GetInstanceId() != "i1" || rsp.GetInstance().GetEnabled() {
		t.Fatalf("响应里仍带上已停用的实例：%+v", rsp.GetInstance())
	}

	h.trade.closeErr = &tradeowner.ResponseError{Operation: "关闭会话", Code: commonpb.ErrorCode_INVALID_PARAM}
	if rsp := h.setEnabled("i1", false); rsp.GetRetInfo().GetCode() != commonpb.ErrorCode_INVALID_PARAM || !strings.Contains(rsp.GetRetInfo().GetMsg(), "再点一次停用重试") {
		t.Fatalf("Trade 明确拒绝应返回 INVALID_PARAM：%+v", rsp.GetRetInfo())
	}
}

// 创建实例：核对任务市场时上游不可达、启用时上游不可达都回 INNER_ERR；创建后读不回实例回 INNER_ERR，且不说“未启用”。
func TestCreateStrategyInstanceMapsFailures(t *testing.T) {
	h := newHarness(t)
	h.createStrategy("s1", demoDSL)

	h.resolver.taskMarketErr = &upstream.TransportError{Operation: "读取因子任务", Err: errors.New("dial tcp")}
	if rsp := h.createInstance("i1", "s1", "ftask_a", "", false); rsp.GetRetInfo().GetCode() != commonpb.ErrorCode_INNER_ERR {
		t.Fatalf("核对任务市场时上游不可达应返回 INNER_ERR：%+v", rsp.GetRetInfo())
	}
	h.resolver.taskMarketErr = nil

	h.trade.checkErr = &tradeowner.TransportError{Operation: "读取", Timeout: true, Err: context.DeadlineExceeded}
	failed := h.createInstance("i2", "s1", "ftask_b", "acct-1", true)
	if failed.GetRetInfo().GetCode() != commonpb.ErrorCode_INNER_ERR || !strings.Contains(failed.GetRetInfo().GetMsg(), "已创建但未启用") {
		t.Fatalf("启用时 Trade 超时应返回 INNER_ERR 并说明已创建但未启用：%+v", failed.GetRetInfo())
	}
	h.trade.checkErr = nil

	// 新建的实例行一写入就把创建时间改成读不出的值：创建成功，随后的重读失败。
	if err := h.service.Store.ExecForTest(`CREATE TRIGGER trg_test_instance_unreadable AFTER INSERT ON t_strategy_instances BEGIN UPDATE t_strategy_instances SET c_ctime = 'unreadable' WHERE c_instance_id = NEW.c_instance_id; END;`); err != nil {
		t.Fatal(err)
	}
	reread := h.createInstance("i3", "s1", "ftask_c", "", false)
	if reread.GetRetInfo().GetCode() != commonpb.ErrorCode_INNER_ERR || strings.Contains(reread.GetRetInfo().GetMsg(), "未启用") || !strings.Contains(reread.GetRetInfo().GetMsg(), "已创建") {
		t.Fatalf("创建后重读失败应返回 INNER_ERR，文案不说未启用：%+v", reread.GetRetInfo())
	}
	if reread.GetInstance().GetInstanceId() != "i3" {
		t.Fatalf("响应里仍带上已创建实例的身份：%+v", reread.GetInstance())
	}
}

// 回放与校验：来源不存在仍是参数错误；读来源、写回放、读策略池成员遇库故障回 INNER_ERR。
func TestReplayAndValidateMapStoreFailures(t *testing.T) {
	h := newHarness(t)
	h.createStrategy("s1", demoDSL)
	h.createStrategy("member_spot", spotMemberDSL)
	h.createStrategy("member_swap", swapMemberDSL)
	replayReq := func(strategyID string) *strategypb.StartReplayReq {
		return &strategypb.StartReplayReq{StrategyId: strategyID, FactorTasks: map[string]string{"spot": "ftask_a"}, StartTime: ms("2026-09-02"), EndTime: ms("2026-09-03")}
	}

	missing, _ := h.service.StartReplay(h.ctx, replayReq("missing"))
	if missing.GetRetInfo().GetCode() != commonpb.ErrorCode_INVALID_PARAM || !strings.Contains(missing.GetRetInfo().GetMsg(), "策略定义 missing 不存在") {
		t.Fatalf("回放的定义不存在应返回 INVALID_PARAM：%+v", missing.GetRetInfo())
	}
	if code := mustCode(h.service.StartReplay(h.ctx, &strategypb.StartReplayReq{InstanceId: "missing", StartTime: ms("2026-09-02"), EndTime: ms("2026-09-03")})); code != commonpb.ErrorCode_INVALID_PARAM {
		t.Fatalf("回放的实例不存在应返回 INVALID_PARAM，实际 %v", code)
	}

	if err := h.service.Store.ExecForTest(`CREATE TRIGGER trg_test_replay_insert_fails BEFORE INSERT ON t_strategy_replays BEGIN SELECT RAISE(ABORT, 'injected failure'); END;`); err != nil {
		t.Fatal(err)
	}
	if code := mustCode(h.service.StartReplay(h.ctx, replayReq("s1"))); code != commonpb.ErrorCode_INNER_ERR {
		t.Fatalf("写回放的库故障应返回 INNER_ERR，实际 %v", code)
	}

	if err := h.service.Store.ExecForTest(`ALTER TABLE t_strategy_defs RENAME COLUMN c_dsl_hash TO c_dsl_hash_broken;`); err != nil {
		t.Fatal(err)
	}
	source, _ := h.service.StartReplay(h.ctx, replayReq("s1"))
	if source.GetRetInfo().GetCode() != commonpb.ErrorCode_INNER_ERR || strings.Contains(source.GetRetInfo().GetMsg(), "不存在") {
		t.Fatalf("读回放来源的库故障应返回 INNER_ERR，且不能说成不存在：%+v", source.GetRetInfo())
	}
	if code := mustCode(h.service.ValidateStrategy(h.ctx, &strategypb.ValidateStrategyReq{DslYaml: poolDefDSL})); code != commonpb.ErrorCode_INNER_ERR {
		t.Fatalf("校验策略池时读成员的库故障应返回 INNER_ERR，实际 %v", code)
	}
}
