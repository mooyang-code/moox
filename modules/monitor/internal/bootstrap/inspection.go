package bootstrap

import (
	"context"
	"fmt"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/checks"
)

// buildMonitorInspection 返回常驻巡检域每轮的评估，零配置常驻执行：checks.CalendarExpiryFacts 检查 barclock 中
// 所有交易时段市场的内嵌日历覆盖截止日。内置标的标签的同步状态由 Collector 自己判断后上报关注项，不在这里巡检。
func buildMonitorInspection(applier *checks.Applier) (func(context.Context) error, error) {
	if applier == nil {
		return nil, fmt.Errorf("monitor inspection requires applier")
	}
	return func(runCtx context.Context) error {
		return applier.Apply(runCtx, checks.Round{
			Domain: checks.DomainInspection,
			Facts:  checks.CalendarExpiryFacts(time.Now().UTC()),
		})
	}, nil
}
