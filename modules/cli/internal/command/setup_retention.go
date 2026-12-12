package command

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/packages/factorexpr"
	"github.com/mooyang-code/moox/packages/frequency"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/storagepolicy"
)

// 保留期与因子回看根数是关联的配置：因子引擎启动、预载、补算时要从 Storage 读回「最大回看根数」那么多历史，
// 数据集的保留期（moox.toml 的 [storage_retention]）装不下，历史就读不全，因子要么算不出来、要么窗口里缺根。
// 导入因子任务（setup start-space / factor task apply）时在这里核对：保留期必须大于这个集合里启用成员的最大回看根数。
// 与引擎一致：固定成员按自己的参数推导回看，可变成员的参数逐期变化，按定义的最坏情况。
// 按自然时间估算：交易时段市场实际根数更少，配置时自行留余量。

// factorRetentionFindings 返回因子回看根数超过保留期的错误与提醒。
func factorRetentionFindings(policy storagepolicy.Policy, plan setupFactorPlan) (errs, warnings []string) {
	compiled := map[string]*factorexpr.Factor{} // factor_id → 编译结果
	for _, def := range plan.Definitions {
		factor, err := factorexpr.Compile(def.Spec)
		if err != nil {
			// 表达式本身不合法由因子导入时校验并报错，这里不重复。
			continue
		}
		compiled[def.FactorID] = factor
	}
	type worst struct {
		factor   string
		lookback int
	}
	byTask := map[string]worst{}
	sets := map[string]setupFactorTask{}
	for _, task := range plan.Tasks {
		sets[task.TaskID] = task
		for _, member := range task.Members {
			if member.Status != "enabled" {
				continue
			}
			factor, ok := compiled[member.FactorID]
			if !ok {
				continue
			}
			lookback := factor.Lookback
			if member.Kind != "var" {
				lookback = factor.LookbackWith(member.Params)
			}
			if current, seen := byTask[task.TaskID]; !seen || lookback > current.lookback {
				byTask[task.TaskID] = worst{factor: member.FactorID, lookback: lookback}
			}
		}
	}
	setIDs := make([]string, 0, len(byTask))
	for id := range byTask {
		setIDs = append(setIDs, id)
	}
	sort.Strings(setIDs)
	for _, id := range setIDs {
		set, ok := sets[id]
		if !ok {
			continue
		}
		w := byTask[id]
		targetBar, targetBase, ok := storagePolicyBaseFreq(set.Freq)
		if !ok {
			continue
		}
		targetPeriod, _, err := policy.Retention.Resolve(set.SpaceID, targetBase)
		if err != nil {
			continue
		}
		effectivePeriod := targetPeriod
		limitingFreq := targetBase
		limitedBySource := false
		if srcFreq := strings.TrimSpace(set.SourceFreq); srcFreq != "" {
			if _, srcBase, srcOK := storagePolicyBaseFreq(srcFreq); srcOK {
				if srcPeriod, _, srcErr := policy.Retention.Resolve(set.SpaceID, srcBase); srcErr == nil &&
					!srcPeriod.Forever && (effectivePeriod.Forever || srcPeriod.Duration < effectivePeriod.Duration) {
					effectivePeriod = srcPeriod
					limitingFreq = srcBase
					limitedBySource = true
				}
			}
		}
		if effectivePeriod.Forever {
			continue
		}
		bars := barsForRetention(effectivePeriod, targetBar.Base)
		if bars > float64(w.lookback) {
			continue
		}
		// 调用 storagepolicy 统一传入基础周期，配置键提示同样只写基础周期（不写如 1h@15m）。
		need := storagepolicy.MinRetentionFor(targetBase, w.lookback+1)
		var message string
		if limitedBySource {
			message = fmt.Sprintf(
				"因子任务 %s（空间 %s，频率 %s，受源频率 %s 保留期限制）里因子 %s 回看 %d 根，而 [storage_retention] 对源频率 %s 的保留期只能装下约 %.0f 根：保留期必须大于因子回看根数，否则合成历史与引擎预载读不到足够的历史。"+
					"请把 storage_retention.spaces.%s.%s（没有空间覆盖时是 storage_retention.defaults.%s）至少调到 %s",
				set.TaskID, set.SpaceID, set.Freq, set.SourceFreq, w.factor, w.lookback, limitingFreq, bars, set.SpaceID, limitingFreq, limitingFreq, need.String())
			if !targetPeriod.Forever && targetPeriod.Duration < need.Duration && targetBase != limitingFreq {
				message += fmt.Sprintf("（同时确保 storage_retention.spaces.%s.%s 或 storage_retention.defaults.%s 也不低于 %s）",
					set.SpaceID, targetBase, targetBase, need.String())
			}
		} else {
			message = fmt.Sprintf(
				"因子任务 %s（空间 %s，频率 %s）里因子 %s 回看 %d 根，而 [storage_retention] 的保留期只能装下约 %.0f 根：保留期必须大于因子回看根数，否则引擎预载和补算读不到足够的历史。"+
					"请把 storage_retention.spaces.%s.%s（没有空间覆盖时是 storage_retention.defaults.%s）至少调到 %s",
				set.TaskID, set.SpaceID, set.Freq, w.factor, w.lookback, bars, set.SpaceID, targetBase, targetBase, need.String())
		}
		errs = append(errs, message)
	}
	return errs, warnings
}

func storagePolicyBaseFreq(raw string) (frequency.Bar, string, bool) {
	bar, err := frequency.ParseBar(raw)
	if err != nil {
		return frequency.Bar{}, "", false
	}
	return bar, bar.Base.String(), true
}

func barsForRetention(period storagepolicy.Period, base frequency.Frequency) float64 {
	barLength := base.Duration()
	if barLength == 0 {
		barLength = 31 * 24 * time.Hour
	}
	return float64(period.Duration) / float64(barLength)
}

const maxResampleSourceHops = 8

// enrichFactorPlanSourceFreqs 对带分钟偏移的因子任务，从 Storage 元数据查询源数据集的合成源频率
// （支持多级串联合成，取当前策略下保留期最短的上游源频率），供保留期预检按“目标与源保留期较小者”判断。
// 读不到元数据或非合成数据集时静默跳过，不阻断导入。
func enrichFactorPlanSourceFreqs(ctx context.Context, gateway gatewayclient.Invoker, policy storagepolicy.Policy, plan *setupFactorPlan) bool {
	if gateway == nil || plan == nil {
		return false
	}
	metaClient := gatewayStorageImportMetadataClient{Gateway: gateway}
	enriched := false
	for i := range plan.Tasks {
		task := &plan.Tasks[i]
		if strings.TrimSpace(task.SourceFreq) != "" || strings.TrimSpace(task.SourceDatasetID) == "" {
			continue
		}
		bar, err := frequency.ParseBar(task.Freq)
		if err != nil || bar.Offset == 0 {
			continue
		}
		if srcFreq := resolveShortestSourceFreq(ctx, metaClient, policy, task.SpaceID, task.SourceDatasetID); srcFreq != "" {
			task.SourceFreq = srcFreq
			enriched = true
		}
	}
	return enriched
}

func resolveShortestSourceFreq(ctx context.Context, metaClient gatewayStorageImportMetadataClient, policy storagepolicy.Policy, spaceID, datasetID string) string {
	visited := map[string]bool{}
	current := strings.TrimSpace(datasetID)
	bestFreq := ""
	var bestPeriod storagepolicy.Period
	haveBest := false
	for hop := 0; hop < maxResampleSourceHops && current != "" && !visited[current]; hop++ {
		visited[current] = true
		ds, err := metaClient.GetDataset(ctx, spaceID, current)
		if err != nil || ds == nil {
			break
		}
		attrs := ds.GetAttributes()
		srcFreq := strings.TrimSpace(attrs["source_freq"])
		if srcFreq == "" {
			break
		}
		if _, srcBase, ok := storagePolicyBaseFreq(srcFreq); ok {
			if p, _, err := policy.Retention.Resolve(spaceID, srcBase); err == nil {
				if !haveBest || (!p.Forever && (bestPeriod.Forever || p.Duration < bestPeriod.Duration)) {
					bestFreq, bestPeriod, haveBest = srcFreq, p, true
				}
			}
		} else if !haveBest {
			bestFreq = srcFreq
		}
		current = strings.TrimSpace(attrs["source_dataset_id"])
	}
	return bestFreq
}

func joinFindings(findings []string) string { return strings.Join(findings, "；") }

// reportFactorWarnings 把配置关联的提醒打到 stderr（同时进入 JSON 摘要的 warnings，Agent 也能看到）。
func reportFactorWarnings(warnings []string) {
	for _, warning := range warnings {
		fmt.Fprintln(os.Stderr, "提醒："+warning)
	}
}
