package subjectsync

import (
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/tagattr"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/robfig/cron"
)

// AttentionReporter 上报关注项（packages/report 的 Attention 实现它）。这里只声明用到的方法、不直接引用那个包：
// 云函数入口会间接引入本包，不能带上常驻组件的指标上报包（见 internal/depcheck）。
type AttentionReporter interface {
	Set(source string, items map[string][]string)
}

// tagStaleFactor 是「长时间没有刷新」的宽容倍数：上次同步距今超过 3 个同步周期才算。
const tagStaleFactor = 3

// 标签的三种问题，同时也是关注项 detail 里的措辞。
const (
	tagReasonFailed   = "最近一次刷新失败"
	tagReasonNoActive = "标签下没有可用的采集对象"
	tagReasonStale    = "标签长时间没有刷新"
)

// tagProblems 评估一个标签的健康状况：成员数来自 Storage 的标签统计，上次运行结果来自 Collector 自己的库，
// 新鲜度按标签的 sync.cron 与 sync.timezone 推导。都正常时返回 nil。
func tagProblems(tag *pb.Tag, run *domain.TagSyncRun, now time.Time) []string {
	if tag == nil {
		return nil
	}
	var reasons []string
	if run != nil && run.LastStatus == domain.TagSyncFailed {
		reasons = append(reasons, tagReasonFailed)
	}
	if tag.GetActiveCount() == 0 {
		reasons = append(reasons, tagReasonNoActive)
	}
	if tagStale(tag, run, now) {
		reasons = append(reasons, tagReasonStale)
	}
	return reasons
}

// tagStale 判断标签距上次同步是否超过 tagStaleFactor 个同步周期；没有运行记录、cron 或时区无效时都算过期。
func tagStale(tag *pb.Tag, run *domain.TagSyncRun, now time.Time) bool {
	if run == nil || run.LastRunAt.IsZero() {
		return true
	}
	schedule, err := cron.ParseStandard(tagattr.Cron(tag))
	if err != nil {
		return true
	}
	loc, err := time.LoadLocation(tagattr.Timezone(tag))
	if err != nil {
		return true
	}
	next := schedule.Next(run.LastRunAt.In(loc))
	period := schedule.Next(next).Sub(next)
	return now.Sub(run.LastRunAt) > time.Duration(tagStaleFactor)*period
}

// tagAttentionItems 汇总内置标签（种子导入的 binance_spot、cn_hs300、hk_hsi 等）的问题，作为关注项 kind 上报。
// 不带 builtin 新建的标签（管理台、metadata tag upsert 默认）由人维护，不巡检。
// detail 按问题归类、每类列出标签：全新安装时 8 个种子标签会同时没刷新也没有成员，逐个标签写会超过 detail 的长度上限。
func tagAttentionItems(kind string, tags []*pb.Tag, runs map[string]*domain.TagSyncRun, now time.Time) map[string][]string {
	byReason := map[string][]string{}
	for _, tag := range tags {
		if tag == nil || !tag.GetBuiltin() {
			continue
		}
		for _, reason := range tagProblems(tag, runs[tagKey(tag.GetSpaceId(), tag.GetTagId())], now) {
			byReason[reason] = append(byReason[reason], tagKey(tag.GetSpaceId(), tag.GetTagId()))
		}
	}
	details := make([]string, 0, len(byReason))
	for reason, ids := range byReason {
		sort.Strings(ids)
		details = append(details, reason+"："+strings.Join(ids, "、"))
	}
	sort.Strings(details)
	return map[string][]string{kind: details}
}
