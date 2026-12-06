package subjectsync

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/attention"
	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
)

// builtinTag 构造一个每小时同步一次的内置标签。
func builtinTag(spaceID, tagID string, active uint32) *pb.Tag {
	tag := autoTag(spaceID, tagID, "auto", "binance", "spot")
	tag.Builtin = true
	tag.ActiveCount = active
	tag.Attributes["sync.cron"] = "0 * * * *"
	tag.Attributes["sync.timezone"] = "UTC"
	return tag
}

// 内置标签的三种问题各报一条，按问题归类列出标签；非内置标签不巡检。
func TestTagAttentionItemsGroupsProblemsByReason(t *testing.T) {
	now := time.Date(2026, 9, 25, 10, 30, 0, 0, time.UTC)
	external := builtinTag("crypto", "watchlist", 0)
	external.Builtin = false
	tags := []*pb.Tag{
		builtinTag("crypto", "binance_spot", 120),
		builtinTag("crypto", "binance_swap", 0),
		builtinTag("stockcn", "cn_hs300", 300),
		external,
	}
	runs := map[string]*domain.TagSyncRun{
		"crypto/binance_spot": {LastRunAt: now.Add(-10 * time.Minute), LastStatus: domain.TagSyncFailed},
		"crypto/binance_swap": {LastRunAt: now.Add(-10 * time.Minute), LastStatus: domain.TagSyncSuccess},
		"stockcn/cn_hs300":    {LastRunAt: now.Add(-4 * time.Hour), LastStatus: domain.TagSyncSuccess},
	}
	require.Equal(t, map[string][]string{attention.KindSubjectTagUnhealthy: {
		"最近一次刷新失败：crypto/binance_spot",
		"标签下没有可用的采集对象：crypto/binance_swap",
		"标签长时间没有刷新：stockcn/cn_hs300",
	}}, tagAttentionItems(attention.KindSubjectTagUnhealthy, tags, runs, now))
}

// 刚同步过、有成员的内置标签不报；没有运行记录的算过期。
func TestTagAttentionItemsHealthyAndNeverRun(t *testing.T) {
	now := time.Date(2026, 9, 25, 10, 30, 0, 0, time.UTC)
	tags := []*pb.Tag{builtinTag("crypto", "binance_spot", 120)}
	runs := map[string]*domain.TagSyncRun{"crypto/binance_spot": {LastRunAt: now.Add(-10 * time.Minute), LastStatus: domain.TagSyncSuccess}}
	require.Equal(t, map[string][]string{attention.KindSubjectTagUnhealthy: {}}, tagAttentionItems(attention.KindSubjectTagUnhealthy, tags, runs, now))
	require.Equal(t, map[string][]string{attention.KindSubjectTagUnhealthy: {
		"标签长时间没有刷新：crypto/binance_spot",
	}}, tagAttentionItems(attention.KindSubjectTagUnhealthy, tags, nil, now))
}

// 每轮同步之后上报关注项：同步失败的标签报，成功且有成员的不报。
func TestRunOnceReportsTagAttention(t *testing.T) {
	now := time.Date(2026, 9, 25, 10, 0, 0, 0, time.UTC)
	store := &fakeTagStore{
		tags:    []*pb.Tag{builtinTag("crypto", "binance_spot", 120), builtinTag("crypto", "binance_swap", 80)},
		applied: map[string]int{},
	}
	runs := newFakeRunStore()
	runs.runs["binance_spot"] = domain.TagSyncRun{SpaceID: "crypto", TagID: "binance_spot", LastRunAt: now.Add(-10 * time.Minute), LastStatus: domain.TagSyncSuccess}
	runs.runs["binance_swap"] = domain.TagSyncRun{SpaceID: "crypto", TagID: "binance_swap", LastRunAt: now.Add(-10 * time.Minute), LastStatus: domain.TagSyncFailed}
	attn := attention.New(prometheus.NewRegistry())
	runner := &TagRunner{
		Store: store, Runs: runs, Attention: attn, AttentionKind: attention.KindSubjectTagUnhealthy, FetchTimeout: time.Second,
		Listers: Listers{{MarketID: "crypto", Source: "binance", InstrumentType: "spot"}: fakeSubjectLister{items: []marketdata.Instrument{{SubjectID: "BTC-USDT"}}}},
		Now:     func() time.Time { return now },
	}
	_ = runner.RunOnce(context.Background())
	require.Equal(t, "最近一次刷新失败：crypto/binance_swap", attn.Active()[attention.KindSubjectTagUnhealthy])
}
