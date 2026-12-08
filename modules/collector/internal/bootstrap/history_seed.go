package bootstrap

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/fetchplan"
	"github.com/mooyang-code/moox/modules/collector/internal/klinecheck"
	"github.com/mooyang-code/moox/modules/collector/internal/marketwiring"
	"github.com/mooyang-code/moox/modules/collector/internal/planner/storagesource"
)

// seedRetentionMargin 是补齐深度比保留期少留的余量：免得补进去的最早那天马上被保留期清理删掉。
const seedRetentionMargin = 24 * time.Hour

// seedDefaultRowsPerSecond、seedDefaultLocalRowsPerSecond 是补齐写 Storage 的速率上限默认值。
const (
	seedDefaultRowsPerSecond      = 10000
	seedDefaultLocalRowsPerSecond = 1000
)

// datasetReader 读数据集的元数据（保留期）。
type datasetReader interface {
	GetDataset(ctx context.Context, spaceID, datasetID string) (storagesource.DatasetInfo, error)
}

// historySeedOptions 按配置装配历史补齐：深度取 min(保留期 − 1 天, max_depth)，行情源的回看上限按行情源目录的声明
// （Lookback，补齐另减 1 天余量）；
// 分块并发是各市场补采函数里最大的“地域数 ×（预留并发 − 1）”，没有云函数地域的市场（crypto 默认）走本地执行端，用空间的补采并发上限。
func historySeedOptions(cfg *Config, datasets datasetReader, reconcilers *fetchplan.Reconcilers) klinecheck.SeedOptions {
	seed := cfg.HistorySeed
	options := klinecheck.SeedOptions{
		Enabled:            seed.enabled(),
		SubjectsPerJob:     seed.SubjectsPerJob,
		ReleaseBars:        seed.releaseBars(),
		BackgroundDelay:    seed.backgroundDelay(),
		MergeSessions:      seed.mergeSessions(),
		RowsPerSecond:      seed.MaxRowsPerSecond,
		LocalRowsPerSecond: seed.LocalMaxRowsPerSecond,
	}
	if options.RowsPerSecond <= 0 {
		options.RowsPerSecond = seedDefaultRowsPerSecond
	}
	if options.LocalRowsPerSecond <= 0 {
		options.LocalRowsPerSecond = seedDefaultLocalRowsPerSecond
	}
	options.Depth = func(ctx context.Context, spaceID, datasetID, frequency string) (time.Duration, error) {
		depth := seed.maxDepth()
		info, err := datasets.GetDataset(ctx, spaceID, datasetID)
		if err != nil {
			return 0, err
		}
		if window, ok := info.RetentionWindow(); ok {
			depth = min(depth, window-seedRetentionMargin)
		}
		return depth, nil
	}
	options.Lookback = marketwiring.KlineLookback
	// 只用写入直达存储机的地域：入口路由的主机就是 scf_entry 的主机（存储机）。crypto 的地域常配在香港、入口是交易机，
	// 补齐几千万行经交易机转发会挤掉实时采集，这样的地域不算，crypto 补齐走本地执行端并受更严的限速。
	options.Regions = func(spaceID, marketType string) []string {
		reconciler := reconcilers.Get(spaceID)
		if reconciler == nil {
			return nil
		}
		var direct []string
		for _, region := range reconciler.BackfillRegions(marketType) {
			if route, err := cfg.scfPlanEntryEnvironmentRoute(region); err == nil && route.Host == cfg.SCFEntry.Host {
				direct = append(direct, region)
			}
		}
		return direct
	}
	// 配了 backfill_region（且是直达地域）的空间补齐先用它，不占定时函数那批出口；它冷却或名额满了才换到市场的其他直达地域。
	options.PreferredRegion = func(spaceID, marketType string) string {
		preferred := cfg.SCFPlan.Spaces[strings.ToLower(spaceID)].BackfillRegion
		if preferred != "" && slices.Contains(options.Regions(spaceID, marketType), preferred) {
			return preferred
		}
		return ""
	}
	options.Slots = func(ctx context.Context, spaceID string) int {
		reconciler := reconcilers.Get(spaceID)
		if reconciler == nil {
			return 0
		}
		// 取各市场里最大的一个：同一时刻的分块多半来自同一个数据集（同一个市场），认领超过它在补采函数上能占的并发，
		// 多出的分块拿不到函数名额，认领后马上退回。每个函数补齐只占预留并发 − 1，留 1 个给实时缺口的补采。
		perFunction := klinecheck.SeedFunctionLimit(reconciler.BackfillReservedConcurrency())
		slots := 0
		for market := range cfg.SCFMarkets[strings.ToLower(spaceID)] {
			regions := len(options.Regions(spaceID, market))
			if options.PreferredRegion(spaceID, market) != "" {
				// 有首选地域时按一个地域认领：平时只用它，冷却时这几块转到其他地域，不放大对行情源的并发。
				regions = min(regions, 1)
			}
			slots = max(slots, regions*perFunction)
		}
		return slots
	}
	return options
}
