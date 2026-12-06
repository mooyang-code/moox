package bootstrap

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/engine"
	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
)

// counterByLabel 汇总某个指标族里带 result=<value> 标签的计数之和。
func counterByLabel(t *testing.T, registry *prometheus.Registry, name, result string) float64 {
	t.Helper()
	families, err := registry.Gather()
	require.NoError(t, err)
	total := 0.0
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			if hasLabel(metric.GetLabel(), "result", result) {
				total += metric.GetCounter().GetValue()
			}
		}
	}
	return total
}

func hasLabel(labels []*dto.LabelPair, name, value string) bool {
	for _, label := range labels {
		if label.GetName() == name && label.GetValue() == value {
			return true
		}
	}
	return false
}

// 数据积累期（历史不足，以及第一个 ok 之前的“本期没有可用的市场”）：数据集记 partial，不计模块失败；
// 超过积累期上限仍然不足就是真问题，回到 incomplete 并计模块失败；出现 ok 后重新计时；与积累无关的跳过原因不受影响。
func TestObserverTreatsHistoryAccumulationAsPartialWithinTheLimit(t *testing.T) {
	repo := openStore(t)
	seedEnabled(t, repo, "i1", nil, resolvedJSON)
	registry := prometheus.NewRegistry()
	observer, err := newInstanceObserver(repo, registry, t.Logf)
	require.NoError(t, err)
	require.NoError(t, observer.refresh(context.Background()))
	instance, err := repo.GetInstance(context.Background(), "i1")
	require.NoError(t, err)
	now := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	observer.now = func() time.Time { return now }
	barEnd := now

	observer.ObservePeriod(context.Background(), instance, "1h", barEnd.Add(-time.Hour), barEnd, store.StatusSkipped, "history_insufficient")
	observer.ObservePeriod(context.Background(), instance, "1h", barEnd.Add(time.Hour).Add(-time.Hour), barEnd.Add(time.Hour), store.StatusSkipped, upstream.SkipMarketFailed)
	require.EqualValues(t, 2, counterByLabel(t, registry, "moox_strategy_dataset_runs_total", "partial"))
	require.Zero(t, counterByLabel(t, registry, "moox_strategy_dataset_runs_total", "incomplete"))
	require.Zero(t, counterByLabel(t, registry, "moox_strategy_runs_total", "error"), "积累中不计模块失败")
	require.EqualValues(t, 2, counterByLabel(t, registry, "moox_strategy_runs_total", "success"), "积累中模块在正常处理事件，记成功，健康检查才不会因长时间没有成功而过期")

	now = now.Add(minAccumulationLimit)
	observer.ObservePeriod(context.Background(), instance, "1h", barEnd.Add(2*time.Hour).Add(-time.Hour), barEnd.Add(2*time.Hour), store.StatusSkipped, "history_insufficient")
	require.EqualValues(t, 3, counterByLabel(t, registry, "moox_strategy_dataset_runs_total", "partial"), "上限之内（72 小时，含一小时余量）")

	now = now.Add(2 * time.Hour)
	observer.ObservePeriod(context.Background(), instance, "1h", barEnd.Add(3*time.Hour).Add(-time.Hour), barEnd.Add(3*time.Hour), store.StatusSkipped, "history_insufficient")
	require.EqualValues(t, 1, counterByLabel(t, registry, "moox_strategy_dataset_runs_total", "incomplete"), "超过上限不再是积累")
	require.EqualValues(t, 1, counterByLabel(t, registry, "moox_strategy_runs_total", "error"), "回到模块失败")

	observer.ObservePeriod(context.Background(), instance, "1h", barEnd.Add(4*time.Hour).Add(-time.Hour), barEnd.Add(4*time.Hour), store.StatusOK, "")
	require.Empty(t, observer.accumulatingSince, "ok 之后清除计时")
	observer.ObservePeriod(context.Background(), instance, "1h", barEnd.Add(5*time.Hour).Add(-time.Hour), barEnd.Add(5*time.Hour), store.StatusSkipped, "history_insufficient")
	require.EqualValues(t, 4, counterByLabel(t, registry, "moox_strategy_dataset_runs_total", "partial"), "重新计时")

	observer.ObservePeriod(context.Background(), instance, "1h", barEnd.Add(6*time.Hour).Add(-time.Hour), barEnd.Add(6*time.Hour), store.StatusSkipped, "factor_missing")
	require.EqualValues(t, 2, counterByLabel(t, registry, "moox_strategy_dataset_runs_total", "incomplete"), "与积累无关的跳过原因照旧")
}

// 去掉 min_age_bars 之后，新实例前几根 ma__10 为空：第一个 ok 之前的 too_many_missing 算积累，有上限；有过 ok 之后恢复原样。
func TestObserverTreatsTooManyMissingAsWarmupUntilFirstOk(t *testing.T) {
	repo := openStore(t)
	seedEnabled(t, repo, "i1", nil, resolvedJSON)
	registry := prometheus.NewRegistry()
	observer, err := newInstanceObserver(repo, registry, t.Logf)
	require.NoError(t, err)
	require.NoError(t, observer.refresh(context.Background()))
	instance, err := repo.GetInstance(context.Background(), "i1")
	require.NoError(t, err)
	session := "session-1"
	instance.SessionID = &session
	now := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	observer.now = func() time.Time { return now }
	period := func() {
		observer.ObservePeriod(context.Background(), instance, "1m", now.Add(-time.Minute), now, store.StatusSkipped, engine.SkipTooManyMissing)
	}
	period()
	require.EqualValues(t, 1, counterByLabel(t, registry, "moox_strategy_dataset_runs_total", "partial"), "第一个 ok 之前算积累")
	require.Zero(t, counterByLabel(t, registry, "moox_strategy_dataset_runs_total", "incomplete"))

	now = now.Add(warmupMinimum + time.Minute)
	period()
	require.EqualValues(t, 1, counterByLabel(t, registry, "moox_strategy_dataset_runs_total", "incomplete"), "超过上限还缺数要告警")
}

// SG2 起本期没有可用的市场统一记 market_failed（因子被整体跳过也是它）：数据类原因，不计模块失败。
// 只在本次会话还没产出过 ok 之前才算积累期（与 too_many_missing 一个口径）：实例刚启用、前几根因子还是空的；
// 超过预热上限，或本会话已经出过 ok，再出现就是真的缺数，记 incomplete、走数据集新鲜度告警。
func TestObserverTreatsMarketFailedAsWarmupUntilFirstOk(t *testing.T) {
	repo := openStore(t)
	seedEnabled(t, repo, "i1", nil, resolvedJSON)
	registry := prometheus.NewRegistry()
	observer, err := newInstanceObserver(repo, registry, t.Logf)
	require.NoError(t, err)
	require.NoError(t, observer.refresh(context.Background()))
	instance, err := repo.GetInstance(context.Background(), "i1")
	require.NoError(t, err)
	now := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	observer.now = func() time.Time { return now }
	observer.ObservePeriod(context.Background(), instance, "1h", now.Add(-time.Hour), now, store.StatusSkipped, upstream.SkipMarketFailed)
	require.EqualValues(t, 1, counterByLabel(t, registry, "moox_strategy_dataset_runs_total", "partial"), "第一个 ok 之前算积累")
	require.Zero(t, counterByLabel(t, registry, "moox_strategy_dataset_runs_total", "incomplete"))
	require.Zero(t, counterByLabel(t, registry, "moox_strategy_runs_total", "error"), "数据类原因，不计模块失败")

	// 预热上限取 warmupMinimum 与 warmupPeriods 根（这里是 1h，共 20 小时）的较大者。
	now = now.Add(warmupPeriods*time.Hour + time.Hour)
	observer.ObservePeriod(context.Background(), instance, "1h", now.Add(-time.Hour), now, store.StatusSkipped, upstream.SkipMarketFailed)
	require.EqualValues(t, 1, counterByLabel(t, registry, "moox_strategy_dataset_runs_total", "incomplete"), "超过预热上限不再是积累，走数据集新鲜度告警")
	require.Zero(t, counterByLabel(t, registry, "moox_strategy_runs_total", "error"), "仍是数据类原因，不计模块失败")

	// 本会话已经出过 ok：同一个原因不再算积累（上游真的缺数了，要让数据集告警看见）。
	commitOkResult(t, repo, "i1", now.Add(time.Hour))
	now = now.Add(2 * time.Hour)
	observer.accumulatingSince = map[string]time.Time{}
	observer.ObservePeriod(context.Background(), instance, "1h", now.Add(-time.Hour), now, store.StatusSkipped, upstream.SkipMarketFailed)
	require.EqualValues(t, 2, counterByLabel(t, registry, "moox_strategy_dataset_runs_total", "incomplete"), "出过 ok 之后不再算积累")
	require.EqualValues(t, 1, counterByLabel(t, registry, "moox_strategy_dataset_runs_total", "partial"), "没有新的 partial")
}

// commitOkResult 给实例的当前会话写一条 ok 结果（会话取 seedEnabled 的约定）。
func commitOkResult(t *testing.T, repo *store.Store, instanceID string, barEnd time.Time) {
	t.Helper()
	result := store.Result{ResultID: instanceID + "-ok", InstanceID: instanceID, SessionID: instanceID + "-session", BarEndTime: barEnd, ValidUntil: barEnd.Add(time.Hour),
		Status: store.StatusOK, DSLHash: "sha256:demo", InputJSON: json.RawMessage(`{}`), TargetsJSON: json.RawMessage(`[]`), SummaryJSON: json.RawMessage(`{}`),
		PublishStatus: store.PublishNone, CreatedAt: barEnd}
	if _, _, err := repo.CommitResult(context.Background(), store.CommitRequest{Result: result, Now: barEnd}); err != nil {
		t.Fatal(err)
	}
}

// 实例停用后刷新观察器时，同步清理 accumulatingSince 中的残留条目。
func TestObserverClearsAccumulatingSinceWhenInstanceDisabled(t *testing.T) {
	repo := openStore(t)
	seedEnabled(t, repo, "i1", nil, resolvedJSON)
	registry := prometheus.NewRegistry()
	observer, err := newInstanceObserver(repo, registry, t.Logf)
	require.NoError(t, err)
	require.NoError(t, observer.refresh(context.Background()))
	instance, err := repo.GetInstance(context.Background(), "i1")
	require.NoError(t, err)
	now := time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	observer.now = func() time.Time { return now }

	observer.ObservePeriod(context.Background(), instance, "1h", now.Add(-time.Hour), now, store.StatusSkipped, "history_insufficient")
	require.Contains(t, observer.accumulatingSince, "i1")

	require.NoError(t, repo.DisableInstance(context.Background(), "i1", *instance.SessionID, now))
	require.NoError(t, observer.refresh(context.Background()))
	require.NotContains(t, observer.accumulatingSince, "i1", "停用实例后应清理 accumulatingSince")
}
