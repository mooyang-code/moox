package rpc

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"
)

// 列表与详情带最近一期和当前目标：最近一期被跳过时，当前目标仍是上一期 ok 的；停用的实例没有当前会话，全部留空。
func TestInstancesCarryLatestPeriodAndTarget(t *testing.T) {
	h := newHarness(t)
	h.createStrategy("s1", demoDSL)
	created := h.createInstance("i1", "s1", "ftask_a", "", true)
	requireOK(t, int32(created.GetRetInfo().GetCode()), created.GetRetInfo().GetMsg())
	h.createInstance("i2", "s1", "ftask_a", "", false)
	session := created.GetInstance().GetSessionId()
	first := h.now.Add(-2 * time.Hour)
	commit := func(id, status, reason, targets string, bar time.Time) {
		t.Helper()
		if _, _, err := h.service.Store.CommitResult(h.ctx, store.CommitRequest{Now: h.now, Result: store.Result{
			ResultID: id, InstanceID: "i1", SessionID: session, BarEndTime: bar, ValidUntil: bar.Add(3 * time.Hour),
			Status: status, SkipReason: reason, DSLHash: session, InputJSON: json.RawMessage(`{}`),
			TargetsJSON: json.RawMessage(targets), SummaryJSON: json.RawMessage(`{}`), PublishStatus: store.PublishNone, CreatedAt: bar,
		}}); err != nil {
			t.Fatal(err)
		}
	}
	commit("r1", store.StatusOK, "", `[{"instrument_id":"BTC","target_weight":"0.5","market":"spot"}]`, first)
	commit("r2", store.StatusSkipped, "market_failed", `[]`, first.Add(time.Hour))

	listed, err := h.service.ListStrategyInstances(h.ctx, &strategypb.ListStrategyInstancesReq{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := h.service.GetStrategyInstance(h.ctx, &strategypb.GetStrategyInstanceReq{InstanceId: "i1"})
	if err != nil {
		t.Fatal(err)
	}
	items := append(listed.GetInstances(), got.GetInstance())
	if len(items) != 3 {
		t.Fatalf("实例数不符：%d", len(items))
	}
	for _, item := range items {
		if item.GetInstanceId() == "i2" {
			if item.GetLastBarEndTime() != 0 || item.GetTargetCount() != 0 {
				t.Fatalf("停用的实例应留空：%+v", item)
			}
			continue
		}
		if item.GetLastBarEndTime() != first.Add(time.Hour).UnixMilli() || item.GetLastStatus() != "skipped" || item.GetLastSkipReason() != "market_failed" {
			t.Fatalf("最近一期不符：%+v", item)
		}
		if item.GetTargetBarEndTime() != first.UnixMilli() || item.GetTargetValidUntil() != first.Add(3*time.Hour).UnixMilli() || item.GetTargetCount() != 1 {
			t.Fatalf("当前目标不符：%+v", item)
		}
	}
}
