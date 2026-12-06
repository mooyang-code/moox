package telemetry

import (
	"sync"
	"time"

	"github.com/mooyang-code/moox/packages/report"
)

// rebalanceForget 是最近一次失败之后多久没有新的失败就不再上报：组合解绑、策略停用之后不再有调仓可做，
// 最后一次失败不能一直告警。还在重试的组合每次失败都会刷新时间，照常一直上报。
const rebalanceForget = time.Hour

// RebalanceFailures 记下各组合账户最近一次调仓（目标收敛）运行出错的原因与时刻：下一次收敛成功即清掉。
// 进程内状态，重启后重新记。
type RebalanceFailures struct {
	mu    sync.Mutex
	items map[string]rebalanceFailure
}

type rebalanceFailure struct {
	reason string
	at     time.Time
}

// Rebalance 是调仓运行失败的记录，由目标工人写、关注项扫描读。
var Rebalance = &RebalanceFailures{}

// Failed 记下一次收敛出错；同一个组合只保留最近一次。
func (f *RebalanceFailures) Failed(logicalAccountID, reason string, at time.Time) {
	if f == nil || logicalAccountID == "" {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.items == nil {
		f.items = map[string]rebalanceFailure{}
	}
	f.items[logicalAccountID] = rebalanceFailure{reason: StableReason(reason), at: at.UTC()}
}

// Succeeded 清掉一个组合的失败记录：这一轮收敛跑完了。
func (f *RebalanceFailures) Succeeded(logicalAccountID string) {
	if f == nil || logicalAccountID == "" {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.items, logicalAccountID)
}

// Details 返回当前要上报的失败详情，并清掉 rebalanceForget 之前的记录。detail 只写组合与失败时刻，
// 不写“已经多久”这类随时间变化的量。
func (f *RebalanceFailures) Details(now time.Time) []string {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	details := make([]string, 0, len(f.items))
	for logicalAccountID, failure := range f.items {
		if now.Sub(failure.at) > rebalanceForget {
			delete(f.items, logicalAccountID)
			continue
		}
		details = append(details, logicalAccountID+"：调仓失败（"+report.AttentionTime(failure.at)+"）"+failure.reason)
	}
	return details
}
