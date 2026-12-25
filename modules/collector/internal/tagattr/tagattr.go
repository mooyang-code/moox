// Package tagattr 读取 Collector 写在标签 attributes 里的业务含义：Storage 只把标签当成一组标的，
// 市场类型与标的同步配置由 Collector 定义并解释。
package tagattr

import (
	"strings"

	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
)

// 标签属性键。
const (
	// KeyMarketType 是标签覆盖的市场类型（spot、swap、equity 等）。
	KeyMarketType = "market_type"
	// KeySyncSource 是该标签采集时的行情源，也是标的同步使用的数据来源（指数成分另有来源时见 KeySyncIndexSource）。
	KeySyncSource = "sync.source"
	// KeySyncIndex 是指数代码：有它时标签同步该指数的成分股，而不是数据源的全部标的。
	KeySyncIndex = "sync.index"
	// KeySyncIndexSource 是指数成分的来源，可选：成分名单与行情不是同一家时才写（港股恒指的行情源是 eastmoney、
	// 成分来源是 tencent）；不写时等于 KeySyncSource。只在配置了 KeySyncIndex 时有意义。
	KeySyncIndexSource = "sync.index_source"
	// KeySyncFallbackSource 是全部标的快照的备用来源，可选：sync.source 重试后仍失败（含冷却中）时改用它取一次。
	// 备用来源须与主来源同一口径；结果只加不减，当前成员一个都不移出（见 subjectsync.TagRunner.fallbackSnapshot）。
	// 只对全部标的的标签有意义，指数成分标签不用。
	KeySyncFallbackSource = "sync.fallback_source"
	// KeySyncBoards 是同步 A 股标签快照时按板块筛选的列表（逗号分隔的板块名，如 sh_main,sz_main,chinext,star）；不写表示全部。
	KeySyncBoards = "sync.boards"
	// KeySyncExcludeCategories 是同步快照时要剔除的数据源产品分类（逗号分隔，如币安产品列表的 bStocks、stablecoin）；
	// 按标的的基础币匹配，不写表示不按分类剔除。配置了它的标签每次同步都要先取到分类，取不到按同步失败处理、成员不变。
	KeySyncExcludeCategories = "sync.exclude_categories"
	// KeySyncExcludeBases 是同步快照时要剔除的基础币（逗号分隔，如 EUR,PAXG），补数据源分类没有覆盖到的。
	KeySyncExcludeBases = "sync.exclude_bases"
	// KeySyncContractType 是永续标签收哪一类合约：ContractPerpetual（默认，普通永续）或 ContractTradFi（股票类永续）。
	// 不写时一律不收股票类永续：它们混进加密永续标签会改变所有按这个标签选币的策略。
	KeySyncContractType = "sync.contract_type"
	// KeySyncCron 是标的同步的 cron 表达式；KeySyncTimezone 是它的时区。
	KeySyncCron     = "sync.cron"
	KeySyncTimezone = "sync.timezone"
)

// sync.contract_type 的取值。
const (
	ContractPerpetual = "perpetual"
	ContractTradFi    = "tradfi"
)

// 同步配置缺省值。
const (
	DefaultCron     = "0 * * * *"
	DefaultTimezone = "UTC"
)

func lower(tag *storagepb.Tag, key string) string {
	return strings.ToLower(strings.TrimSpace(tag.GetAttributes()[key]))
}

// Source 返回标签采集用的行情源，也是全部标的的同步来源（小写）；未配置时为空。
func Source(tag *storagepb.Tag) string { return lower(tag, KeySyncSource) }

// IndexSource 返回标签的指数成分来源（小写）：配置了 sync.index_source 用它，否则等于 Source。
func IndexSource(tag *storagepb.Tag) string {
	if value := lower(tag, KeySyncIndexSource); value != "" {
		return value
	}
	return Source(tag)
}

// FallbackSource 返回全部标的快照的备用来源（小写）；未配置时为空。
func FallbackSource(tag *storagepb.Tag) string { return lower(tag, KeySyncFallbackSource) }

// Boards 返回标签配置的板块筛选列表（小写、去重、保序）；未配置时返回 nil。
// 逗号之间的空段会保留为空串，由调用方按非法配置拒绝，避免静默漏写。
func Boards(tag *storagepb.Tag) []string { return list(tag, KeySyncBoards, strings.ToLower) }

// ExcludeCategories 返回要剔除的产品分类（小写、去重、保序）；未配置时返回 nil。空段保留为空串，由调用方拒绝。
func ExcludeCategories(tag *storagepb.Tag) []string {
	return list(tag, KeySyncExcludeCategories, strings.ToLower)
}

// ExcludeBases 返回要剔除的基础币（大写、去重、保序）；未配置时返回 nil。空段保留为空串，由调用方拒绝。
func ExcludeBases(tag *storagepb.Tag) []string {
	return list(tag, KeySyncExcludeBases, strings.ToUpper)
}

// ContractType 返回标签收的合约类别（小写）；未配置时是 ContractPerpetual。取值由调用方校验。
func ContractType(tag *storagepb.Tag) string {
	if value := lower(tag, KeySyncContractType); value != "" {
		return value
	}
	return ContractPerpetual
}

// list 读逗号分隔的属性：每段去空白后按 normalize 归一、去重、保序；未配置时返回 nil。
func list(tag *storagepb.Tag, key string, normalize func(string) string) []string {
	raw := strings.TrimSpace(tag.GetAttributes()[key])
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, part := range parts {
		value := normalize(strings.TrimSpace(part))
		if seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

// Index 返回标签要同步成分股的指数代码；未配置时为空（同步数据源的全部标的）。
func Index(tag *storagepb.Tag) string { return strings.TrimSpace(tag.GetAttributes()[KeySyncIndex]) }

// MarketType 返回标签的市场类型（小写）；未配置时为空。
func MarketType(tag *storagepb.Tag) string { return lower(tag, KeyMarketType) }

// Cron 返回标签的同步 cron，未配置时取缺省值。
func Cron(tag *storagepb.Tag) string {
	if value := strings.TrimSpace(tag.GetAttributes()[KeySyncCron]); value != "" {
		return value
	}
	return DefaultCron
}

// Timezone 返回标签同步 cron 使用的时区，未配置时取缺省值。
func Timezone(tag *storagepb.Tag) string {
	if value := strings.TrimSpace(tag.GetAttributes()[KeySyncTimezone]); value != "" {
		return value
	}
	return DefaultTimezone
}
