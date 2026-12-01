package rpc

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"
	"github.com/mooyang-code/moox/packages/commonpb"
	trpc "trpc.group/trpc-go/trpc-go"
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
