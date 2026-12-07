package trigger

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/engine"
	"github.com/mooyang-code/moox/modules/strategy/internal/readiness"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
)

// skipDetail 取一条 skipped 记录里的说明（写在输入记录的 detail 里）。
func skipDetail(t *testing.T, result store.Result) string {
	t.Helper()
	var record store.InputRecord
	if err := json.Unmarshal(result.InputJSON, &record); err != nil {
		t.Fatalf("输入记录无法解析：%v", err)
	}
	return record.Detail
}

// 跳过的期不写状态行：状态内容与状态行所在的期都停在最后一次真正求值的那一期。
// 状态行的期被跳过的期推后时，停用重开的续预热会从那一期之后起算，直接漏跑中间 View 里已经补齐的真实周期。
func TestSkippedPeriodKeepsStateRowAtLastEvaluatedBar(t *testing.T) {
	h := newHarness(t, rankDSL, nil)
	h.frame(2, map[string]map[string]float64{"A": {"m": 3}, "B": {"m": 2}, "C": {"m": 1}})
	expectAck(t, h.deliver(2))
	if got := h.resultAt(2); got.Status != store.StatusOK {
		t.Fatalf("首期应为 ok：%+v", got)
	}
	evaluated := h.stateAt(2)
	// 第 3 期求值出整期跳过（没给帧，基础集合为空）：决策带的是原样沿用的上期状态。
	h.now = barStart(3).Add(time.Hour)
	expectAck(t, h.deliver(3))
	if got := h.resultAt(3); got.Status != store.StatusSkipped || got.SkipReason != engine.SkipNoData {
		t.Fatalf("第 3 期应为 skipped(no_data)：%+v", got)
	}
	// stateAt 顺带断言状态行仍正好停在第 2 期。
	if got := h.stateAt(2); got != evaluated {
		t.Fatalf("求值出的跳过不应改写状态行：\n got  %s\n want %s", got, evaluated)
	}
	// 第 4 期上游因子被跳过：唯一的市场不可用，整期 market_failed，同样不动状态行。
	h.now = barStart(4).Add(time.Hour)
	message, payload := h.event(4, map[string]string{"f": "h1"}, "skipped")
	expectAck(t, h.handler.Handle(context.Background(), message, payload))
	if got := h.resultAt(4); got.Status != store.StatusSkipped || got.SkipReason != upstream.SkipMarketFailed {
		t.Fatalf("第 4 期应为 skipped(market_failed)：%+v", got)
	}
	if got := h.stateAt(2); got != evaluated {
		t.Fatalf("没有可用市场的期不应改写状态行：\n got  %s\n want %s", got, evaluated)
	}
	// 因子补齐后恢复：从第 2 期的状态接着算（buffer 里仍是上次 ok 决策持有的 A、B）。
	h.now = barStart(5).Add(time.Hour)
	h.frame(5, map[string]map[string]float64{"A": {"m": 2}, "B": {"m": 2.5}, "C": {"m": 3}})
	expectAck(t, h.deliver(5))
	if got := targetsOf(t, h.resultAt(5)); got["A"] != "0.5" || got["B"] != "0.5" || len(got) != 2 {
		t.Fatalf("恢复后的第一期应从第 2 期的状态接着算：%v", got)
	}
	h.stateAt(5)
}

// 追赶中的周期遇上“本期没有可用的市场”时，原因码仍按 catchup 记（输入层的原因附在说明里）：
// 普通策略与策略池一个口径，不会一边记 catchup、一边记 market_failed。
func TestCatchupPeriodWithoutUsableMarketRecordsCatchup(t *testing.T) {
	h := newHarness(t, rankDSL, nil)
	h.handler.Gate = func(string) Mode { return ModeCatchup }
	h.now = barStart(2).Add(time.Hour)
	message, payload := h.event(2, map[string]string{"f": "h1"}, "skipped")
	expectAck(t, h.handler.Handle(context.Background(), message, payload))
	got := h.resultAt(2)
	if got.Status != store.StatusSkipped || got.SkipReason != store.SkipCatchup {
		t.Fatalf("追赶期应记 skipped(catchup)：%+v", got)
	}
	if detail := skipDetail(t, got); !strings.Contains(detail, upstream.SkipMarketFailed) {
		t.Fatalf("说明里要带输入层给出的原因：%q", detail)
	}
}

// 追赶期求值出的跳过：原因码记 catchup，说明里带上求值给出的原因与摘要说明（不然只看到“只推进规则状态”，
// 但这一期其实什么都没推进）。
func TestCatchupPeriodGateSkipDetailCarriesDecisionReason(t *testing.T) {
	h := newHarness(t, rankDSL, nil)
	h.handler.Gate = func(string) Mode { return ModeCatchup }
	h.now = barStart(2).Add(time.Hour)
	// 没给帧：引擎整期跳过（no_data）。
	expectAck(t, h.deliver(2))
	got := h.resultAt(2)
	if got.Status != store.StatusSkipped || got.SkipReason != store.SkipCatchup {
		t.Fatalf("追赶期应记 skipped(catchup)：%+v", got)
	}
	detail := skipDetail(t, got)
	if !strings.Contains(detail, engine.SkipNoData) || !strings.Contains(detail, "本期基础集合为空") {
		t.Fatalf("说明里要带求值给出的原因与摘要说明：%q", detail)
	}
}

// 要人工处理的原因不被 catchup 吞掉：配置错误、历史不足这类记成 catchup 就看不到实例 degraded 与模块失败了，
// 所以它们在追赶期仍按自己的原因码落库。
func TestCatchupPeriodKeepsReasonsThatNeedAttention(t *testing.T) {
	for _, reason := range []string{upstream.SkipConfigError, upstream.SkipHistoryInsufficient} {
		h := newHarness(t, rankDSL, nil)
		h.handler.Gate = func(string) Mode { return ModeCatchup }
		h.loader.errs = []error{&upstream.SkipError{Reason: reason, Detail: "测试"}}
		h.now = barStart(2).Add(time.Hour)
		expectAck(t, h.deliver(2))
		if got := h.resultAt(2); got.Status != store.StatusSkipped || got.SkipReason != reason {
			t.Fatalf("追赶期的 %s 应按自己的原因落库：%+v", reason, got)
		}
		if instance, _ := h.repo.GetInstance(context.Background(), "i1"); instance.Health != store.HealthDegraded {
			t.Fatalf("追赶期的 %s 仍要标记 degraded：%s", reason, instance.Health)
		}
	}
}

// 有效期已过的迟到周期同样如此：原因码记 expired，输入层的 market_failed 只出现在说明里。
func TestExpiredPeriodWithoutUsableMarketRecordsExpired(t *testing.T) {
	h := newHarness(t, rankDSL, nil)
	h.now = barStart(2).Add(10 * time.Hour) // 远超有效期
	message, payload := h.event(2, map[string]string{"f": "h1"}, "skipped")
	expectAck(t, h.handler.Handle(context.Background(), message, payload))
	got := h.resultAt(2)
	if got.Status != store.StatusSkipped || got.SkipReason != store.SkipExpired {
		t.Fatalf("迟到周期应记 skipped(expired)：%+v", got)
	}
	if detail := skipDetail(t, got); !strings.Contains(detail, upstream.SkipMarketFailed) {
		t.Fatalf("说明里要带输入层给出的原因：%q", detail)
	}
}

// S6：迟到周期在就绪判断阶段失败时与求值阶段共用 lateSkipReason 口径：
// 需要人工处理的原因（factor_changed）保留自己的原因码并标 degraded；非人工处理的原因记 expired 并把原原因写进说明。
func TestExpiredPeriodReadinessFailureUsesLateSkipReason(t *testing.T) {
	// 1. factor_changed 不能被 expired 吞掉，实例必须标 degraded。
	h := newHarness(t, rankDSL, nil)
	h.frame(1, map[string]map[string]float64{"A": {"m": 1}})
	h.now = barStart(1).Add(10 * time.Hour) // 远超有效期
	message, payload := h.event(1, map[string]string{"f": "h_changed"})
	expectAck(t, h.handler.Handle(context.Background(), message, payload))
	changed := h.resultAt(1)
	if changed.Status != store.StatusSkipped || changed.SkipReason != readiness.ReasonFactorChanged {
		t.Fatalf("迟到周期的 factor_changed 应保留原因码：%+v", changed)
	}
	if instance, _ := h.repo.GetInstance(context.Background(), "i1"); instance.Health != store.HealthDegraded {
		t.Fatalf("迟到周期的 factor_changed 应标记 degraded：%s", instance.Health)
	}

	// 2. previous_version_unknown 属于非人工处理原因：原因码记 expired，说明里带原始原因。
	prev := newHarness(t, previousBarDSL, nil)
	prev.frame(1, map[string]map[string]float64{"A": {"m": 2, "prev_m": 1}})
	prev.now = barStart(1).Add(10 * time.Hour)
	expectAck(t, prev.deliver(1))
	unknown := prev.resultAt(1)
	if unknown.Status != store.StatusSkipped || unknown.SkipReason != store.SkipExpired {
		t.Fatalf("迟到周期的 previous_version_unknown 应记 expired：%+v", unknown)
	}
	if detail := skipDetail(t, unknown); !strings.Contains(detail, readiness.ReasonPreviousVersionUnknown) {
		t.Fatalf("迟到周期的说明应包含就绪失败原因：%q", detail)
	}
	if instance, _ := prev.repo.GetInstance(context.Background(), "i1"); instance.Health != store.HealthOK {
		t.Fatalf("非人工处理原因不应标 degraded：%s", instance.Health)
	}
}
