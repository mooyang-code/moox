package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/checks"
)

// buildMonitorInspection 返回常驻巡检域每轮的评估，零配置常驻执行：
// 1. checks.CalendarExpiryFacts 检查 barclock 中所有交易时段市场的内嵌日历覆盖截止日；
// 2. checks.SubjectTagFacts 巡检所有空间的内置标的标签同步状态与有效成员。
// 当 Storage 标签列表或 Collector 标签同步状态暂时不可达时，仅冻结 subject_tag: 前缀（保持原状态、不误删），
// 同域的 calendar_expiry: 检查仍照常推进。
func buildMonitorInspection(
	applier *checks.Applier,
	tags checks.SubjectTagLister,
	tagRuns checks.TagSyncStatusSource,
) (func(context.Context) error, error) {
	if applier == nil {
		return nil, fmt.Errorf("monitor inspection requires applier")
	}
	return func(runCtx context.Context) error {
		now := time.Now().UTC()
		round := checks.Round{
			Domain: checks.DomainInspection,
			Facts:  checks.CalendarExpiryFacts(now),
		}
		var tagErr error
		if tags != nil && tagRuns != nil {
			tagFacts, available, err := checks.SubjectTagFacts(runCtx, tags, tagRuns, now)
			if err != nil {
				tagErr = err
				round.FrozenPrefixes = append(round.FrozenPrefixes, checks.SubjectTagPrefix)
			} else if !available {
				round.FrozenPrefixes = append(round.FrozenPrefixes, checks.SubjectTagPrefix)
			} else {
				round.Facts = append(round.Facts, tagFacts...)
			}
		} else {
			round.FrozenPrefixes = append(round.FrozenPrefixes, checks.SubjectTagPrefix)
		}
		return errors.Join(tagErr, applier.Apply(runCtx, round))
	}, nil
}
