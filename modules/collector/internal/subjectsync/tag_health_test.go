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

// tagAttentionRunner 造一个带关注项上报的运行器：标签都是每小时同步一次的内置标签，取数总是成功。
func tagAttentionRunner(now time.Time, tags ...*pb.Tag) (*TagRunner, *fakeTagStore, *fakeRunStore, *attention.Attention) {
	store := &fakeTagStore{tags: tags, applied: map[string]int{}}
	runs := newFakeRunStore()
	attn := attention.New(prometheus.NewRegistry())
	return &TagRunner{
		Store: store, Runs: runs, Attention: attn, AttentionKind: attention.KindSubjectTagUnhealthy, FetchTimeout: time.Second,
		Listers: Listers{{MarketID: "crypto", Source: "binance", InstrumentType: "spot"}: fakeSubjectLister{items: []marketdata.Instrument{{SubjectID: "BTC-USDT"}}}},
		Now:     func() time.Time { return now },
	}, store, runs, attn
}

// 没到同步时间的轮次（cron 每小时、上次 5 分钟前跑过，失败的也还没到重试时间）：按库里的最近一次结果上报，失败的报、成功且有成员的不报。
func TestRunOnceReportsTagAttention(t *testing.T) {
	now := time.Date(2026, 9, 25, 10, 30, 0, 0, time.UTC)
	runner, store, runs, attn := tagAttentionRunner(now,
		builtinTag("crypto", "binance_spot", 120), builtinTag("crypto", "binance_swap", 80))
	runs.runs["binance_spot"] = domain.TagSyncRun{SpaceID: "crypto", TagID: "binance_spot", LastRunAt: now.Add(-30 * time.Minute), LastStatus: domain.TagSyncSuccess}
	runs.runs["binance_swap"] = domain.TagSyncRun{SpaceID: "crypto", TagID: "binance_swap", LastRunAt: now.Add(-5 * time.Minute), LastStatus: domain.TagSyncFailed}

	require.NoError(t, runner.RunOnce(context.Background()))
	require.Empty(t, store.applied, "没到同步时间，本轮不同步")
	require.Equal(t, "最近一次刷新失败：crypto/binance_swap", attn.Active()[attention.KindSubjectTagUnhealthy])
}

// 全新安装的第一轮：开头读到的内置标签既没有成员也没有运行记录，同步成功后关注项必须是空的。
// 拿同步前的那份状态上报会推出一条假 critical（首轮跨过下一分钟的触发点时能挺过 Monitor 的 60 秒宽限）。
func TestRunOnceReportsStateAfterSyncing(t *testing.T) {
	now := time.Date(2026, 9, 25, 10, 0, 0, 0, time.UTC)
	runner, store, _, attn := tagAttentionRunner(now, builtinTag("crypto", "binance_spot", 0))

	require.NoError(t, runner.RunOnce(context.Background()))
	require.Equal(t, 1, store.applied["binance_spot"], "全新安装没有运行记录，本轮必须同步")
	require.Empty(t, attn.Active()[attention.KindSubjectTagUnhealthy], "同步成功了就不能再报同步前的空状态")
}

// 手动同步（moox-cli、管理台）之后也刷新一次：不用等下一轮定时同步才消除。
func TestSyncTagsRefreshesTagAttention(t *testing.T) {
	now := time.Date(2026, 9, 25, 10, 0, 0, 0, time.UTC)
	runner, _, runs, attn := tagAttentionRunner(now, builtinTag("crypto", "binance_spot", 0))
	runs.runs["binance_spot"] = domain.TagSyncRun{SpaceID: "crypto", TagID: "binance_spot", LastRunAt: now.Add(-30 * time.Minute), LastStatus: domain.TagSyncFailed}
	runner.Attention.Set("subject_tags", tagAttentionItems(attention.KindSubjectTagUnhealthy, []*pb.Tag{builtinTag("crypto", "binance_spot", 0)}, nil, now))
	require.NotEmpty(t, attn.Active()[attention.KindSubjectTagUnhealthy])

	results, err := runner.SyncTags(context.Background(), Filter{})
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, StatusSuccess, results[0].Status)
	require.Empty(t, attn.Active()[attention.KindSubjectTagUnhealthy])
}

// 没有启用采集任务的空间：标签不定时同步，也不报关注项（否则从不刷新的标签会一直挂“长时间没有刷新”）。
func TestRunOnceSkipsSpacesWithoutEnabledTasks(t *testing.T) {
	now := time.Date(2026, 9, 25, 10, 0, 0, 0, time.UTC)
	runner, store, _, attn := tagAttentionRunner(now, builtinTag("crypto", "binance_spot", 0), builtinTag("stockcn", "cn_hs300", 0))
	runner.ActiveSpaces = func(context.Context) ([]string, error) { return []string{"stockcn"}, nil }

	_ = runner.RunOnce(context.Background())
	require.Zero(t, store.applied["binance_spot"], "crypto 没有启用任务，不定时同步")
	require.NotContains(t, attn.Active()[attention.KindSubjectTagUnhealthy], "crypto/binance_spot")
}
