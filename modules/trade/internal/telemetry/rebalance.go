package telemetry

import (
	"sync"
	"time"

	"github.com/mooyang-code/moox/packages/report"
)

// rebalanceForget 是最近一次失败之后多久没有新的失败就不再上报：组合解绑、策略停用之后不再有调仓可做，
// 最后一次失败不能一直告警。还在重试的组合每次失败都会刷新时间，照常一直上报。
const rebalanceForget = time.Hour

// RebalanceFailures 记下各组合账户最近一次调仓（目标收敛）运行出错的情况：下一次收敛跑完即清掉。
// 进程内状态，重启后重新记。
type RebalanceFailures struct {
	mu    sync.Mutex
	items map[string]rebalanceFailure
}

// rebalanceFailure 是一个组合这一次持续失败的情况。detail 是指标标签，同一次异常内必须不变：
// 目标工人每秒就会重试一次未收敛的目标，首次时刻与原因都按第一次失败记下、后续不再改写，
// 否则 detail 每分钟换一条新序列，触及 Monitor 的序列上限后仍在失败的关注项会被当成已恢复推出假告警。
type rebalanceFailure struct {
	reason string
	// since 是这一次持续失败的首次时刻，写进 detail。
	since time.Time
	// lastAt 是最近一次失败的时刻，只用来判断是否该按 rebalanceForget 淘汰，不进 detail。
	lastAt time.Time
}

// Rebalance 是调仓运行失败的记录，由目标工人写、关注项扫描读。
var Rebalance = &RebalanceFailures{}

// Failed 记下一次收敛出错。同一个组合连续失败时保留首次时刻与首次原因，只更新最近失败时刻。
func (f *RebalanceFailures) Failed(logicalAccountID, reason string, at time.Time) {
	if f == nil || logicalAccountID == "" {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.items == nil {
		f.items = map[string]rebalanceFailure{}
	}
	failure := rebalanceFailure{reason: StableReason(reason), since: at.UTC(), lastAt: at.UTC()}
	if previous, ok := f.items[logicalAccountID]; ok {
		failure.reason, failure.since = previous.reason, previous.since
	}
	f.items[logicalAccountID] = failure
}

// Succeeded 清掉一个组合的失败记录：这一轮收敛跑完了，或者已经没有调仓可做（目标被删、组合暂停、会话授权变化）。
func (f *RebalanceFailures) Succeeded(logicalAccountID string) {
	if f == nil || logicalAccountID == "" {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.items, logicalAccountID)
}

// Details 返回当前要上报的失败详情，并清掉 rebalanceForget 之前的记录。names 把组合 ID 换成组合名（没有就用 ID）。
func (f *RebalanceFailures) Details(now time.Time, names map[string]string) []string {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	details := make([]string, 0, len(f.items))
	for logicalAccountID, failure := range f.items {
		if now.Sub(failure.lastAt) > rebalanceForget {
			delete(f.items, logicalAccountID)
			continue
		}
		name := names[logicalAccountID]
		if name == "" {
			name = logicalAccountID
		}
		details = append(details, name+"：自 "+report.AttentionTime(failure.since)+" 起调仓运行失败，"+failure.reason)
	}
	return details
}
