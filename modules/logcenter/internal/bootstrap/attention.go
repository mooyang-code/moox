package bootstrap

import (
	"sync/atomic"
	"time"

	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
	"github.com/mooyang-code/moox/packages/report"
)

// 日志中心的关注项种类。
const (
	attentionWriteRejected = "write_rejected"
	attentionMergeFailing  = "merge_failing"
)

var attentionKinds = []report.AttentionKind{
	{Kind: attentionWriteRejected, Name: "日志写满，暂停接收", Severity: report.AttentionCritical},
	{Kind: attentionMergeFailing, Name: "日志合并一直失败", Severity: report.AttentionCritical},
}

// mergeFailingLimit 是合并连续失败多少次才上报。
const mergeFailingLimit = 3

// storageAttention 按存储的当前状态给出关注项；rejectingSince 是开始拒收的时间（Unix 毫秒），0 表示没有在拒收。
func storageAttention(store *storage.Storage, rejectingSince *atomic.Int64) func(time.Time) map[string][]string {
	return func(time.Time) map[string][]string {
		items := map[string][]string{}
		if since := rejectingSince.Load(); since != 0 {
			items[attentionWriteRejected] = []string{"自 " + report.AttentionTime(time.UnixMilli(since)) + " 起只剩当天的日志仍超过磁盘上限，新日志全部丢弃"}
		}
		if stats := store.Stats(); stats.MergeFailing >= mergeFailingLimit {
			items[attentionMergeFailing] = []string{"自 " + report.AttentionTime(stats.MergeFailingSince) + " 起合并一直失败，小文件会越积越多，约半天后写日志、查日志都会失败"}
		}
		return items
	}
}
