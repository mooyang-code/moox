package rpc

import (
	"testing"
	"time"

	trpc "trpc.group/trpc-go/trpc-go"

	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"
)

func TestStartReplayFillModeCompactBarsAndPinReplayRPC(t *testing.T) {
	h := newHarness(t)
	h.resolver.columns = []string{"close"}

	startMs := ms("2026-09-20T00:00:00Z")
	endMs := ms("2026-09-21T00:00:00Z")

	// 1. 非法 fill_mode 拒绝
	rsp, err := h.service.StartReplay(h.ctx, &strategypb.StartReplayReq{
		DslYaml:     demoDSL,
		FactorTasks: map[string]string{"spot": "ftask_a"},
		StartTime:   startMs,
		EndTime:     endMs,
		FillMode:    "open",
	})
	if err != nil {
		t.Fatal(err)
	}
	requireFail(t, int32(rsp.GetRetInfo().GetCode()), rsp.GetRetInfo().GetMsg(), "fill_mode")

	// 2. View 缺少 open 列时 next_open 拒绝
	rsp, err = h.service.StartReplay(h.ctx, &strategypb.StartReplayReq{
		DslYaml:     demoDSL,
		FactorTasks: map[string]string{"spot": "ftask_a"},
		StartTime:   startMs,
		EndTime:     endMs,
		FillMode:    "next_open",
	})
	if err != nil {
		t.Fatal(err)
	}
	requireFail(t, int32(rsp.GetRetInfo().GetCode()), rsp.GetRetInfo().GetMsg(), "open")

	// 2b. input=compute 时不按 ViewColumns 检查 open（由因子引擎源字段决定）
	computeRsp, err := h.service.StartReplay(h.ctx, &strategypb.StartReplayReq{
		DslYaml:     demoDSL,
		FactorTasks: map[string]string{"spot": "ftask_a"},
		StartTime:   startMs,
		EndTime:     endMs,
		Input:       "compute",
		FillMode:    "next_open",
	})
	if err != nil {
		t.Fatal(err)
	}
	requireOK(t, int32(computeRsp.GetRetInfo().GetCode()), computeRsp.GetRetInfo().GetMsg())
	if computeRsp.GetReplay().GetInput() != "compute" || computeRsp.GetReplay().GetFillMode() != "next_open" {
		t.Fatalf("compute + next_open 字段不符：%+v", computeRsp.GetReplay())
	}

	// 3. View 含 open 列时 next_open + compact_bars 成功持久化并返回
	h.resolver.columns = []string{"close", "open"}
	rsp, err = h.service.StartReplay(h.ctx, &strategypb.StartReplayReq{
		DslYaml:     demoDSL,
		FactorTasks: map[string]string{"spot": "ftask_a"},
		StartTime:   startMs,
		EndTime:     endMs,
		FillMode:    "next_open",
		CompactBars: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	requireOK(t, int32(rsp.GetRetInfo().GetCode()), rsp.GetRetInfo().GetMsg())
	created := rsp.GetReplay()
	if created.GetFillMode() != "next_open" || !created.GetCompactBars() || created.GetPinned() {
		t.Fatalf("返回字段不符：%+v", created)
	}

	// 4. PinReplay：固定、列表排序置顶、取消固定、跨空间/空请求校验
	pinRsp, err := h.service.PinReplay(h.ctx, &strategypb.PinReplayReq{ReplayId: created.GetReplayId(), Pinned: true})
	if err != nil {
		t.Fatal(err)
	}
	requireOK(t, int32(pinRsp.GetRetInfo().GetCode()), pinRsp.GetRetInfo().GetMsg())
	if !pinRsp.GetReplay().GetPinned() {
		t.Fatalf("PinReplay(true) 后 pinned 应为 true：%+v", pinRsp.GetReplay())
	}

	// 再建一条默认回放（创建时间更晚），ListReplays 仍应把固定回放排第一
	h.now = h.now.Add(time.Minute)
	rsp2, err := h.service.StartReplay(h.ctx, &strategypb.StartReplayReq{
		DslYaml:     demoDSL,
		FactorTasks: map[string]string{"spot": "ftask_a"},
		StartTime:   startMs,
		EndTime:     endMs,
	})
	if err != nil {
		t.Fatal(err)
	}
	requireOK(t, int32(rsp2.GetRetInfo().GetCode()), rsp2.GetRetInfo().GetMsg())
	if rsp2.GetReplay().GetFillMode() != "close" || rsp2.GetReplay().GetCompactBars() || rsp2.GetReplay().GetPinned() {
		t.Fatalf("第二条默认回放字段不符：%+v", rsp2.GetReplay())
	}
	listRsp, err := h.service.ListReplays(h.ctx, &strategypb.ListReplaysReq{})
	if err != nil {
		t.Fatal(err)
	}
	requireOK(t, int32(listRsp.GetRetInfo().GetCode()), listRsp.GetRetInfo().GetMsg())
	if len(listRsp.GetReplays()) != 3 || listRsp.GetReplays()[0].GetReplayId() != created.GetReplayId() || !listRsp.GetReplays()[0].GetPinned() {
		t.Fatalf("固定回放应排在列表首位：%+v", listRsp.GetReplays())
	}

	// 取消固定
	unpinRsp, err := h.service.PinReplay(h.ctx, &strategypb.PinReplayReq{ReplayId: created.GetReplayId(), Pinned: false})
	if err != nil {
		t.Fatal(err)
	}
	requireOK(t, int32(unpinRsp.GetRetInfo().GetCode()), unpinRsp.GetRetInfo().GetMsg())
	if unpinRsp.GetReplay().GetPinned() {
		t.Fatalf("PinReplay(false) 后 pinned 应为 false：%+v", unpinRsp.GetReplay())
	}

	// 跨空间拒绝、空请求拒绝
	otherCtx := trpc.BackgroundContext()
	trpc.SetMetaData(otherCtx, "x-space-id", []byte("other"))
	otherRsp, err := h.service.PinReplay(otherCtx, &strategypb.PinReplayReq{ReplayId: created.GetReplayId(), Pinned: true})
	if err != nil {
		t.Fatal(err)
	}
	requireFail(t, int32(otherRsp.GetRetInfo().GetCode()), otherRsp.GetRetInfo().GetMsg(), "当前空间")

	nilRsp, err := h.service.PinReplay(h.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	requireFail(t, int32(nilRsp.GetRetInfo().GetCode()), nilRsp.GetRetInfo().GetMsg(), "不能为空")
}
