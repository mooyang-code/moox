package bootstrap

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	collectorpb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	"github.com/mooyang-code/moox/modules/monitor/internal/checks"
	"github.com/mooyang-code/moox/modules/monitor/internal/domain"
	"github.com/mooyang-code/moox/modules/monitor/internal/store"
	"github.com/mooyang-code/moox/modules/monitor/schema"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/stretchr/testify/require"
)

type stubTagLister struct {
	tags []*storagepb.Tag
	err  error
}

func (s *stubTagLister) ListTags(context.Context, string) ([]*storagepb.Tag, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.tags, nil
}

type stubTagSyncStatus struct {
	items []*collectorpb.TagSyncStatus
	err   error
}

func (s *stubTagSyncStatus) ListTagSyncStatus(context.Context, string) ([]*collectorpb.TagSyncStatus, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.items, nil
}

// 常驻巡检零配置执行内置标签巡检与交易日历到期检查；Storage 或 Collector 不可达时冻结标签检查而不误删，日历检查照常推进。
func TestMonitorInspectionRunsSubjectTagsAndCalendarExpiry(t *testing.T) {
	manager, err := store.Open(filepath.Join(t.TempDir(), "monitor.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = manager.Close() })
	require.NoError(t, manager.ApplySchema(schema.SQL()))
	repositories := manager.Repositories()
	applier := &checks.Applier{Checks: repositories.Checks}

	now := time.Now().UTC()
	attrs := map[string]string{"sync.cron": "0 * * * *", "sync.timezone": "UTC"}
	tags := &stubTagLister{tags: []*storagepb.Tag{
		{SpaceId: "crypto", TagId: "binance_spot", TagName: "币安现货", Builtin: true, ActiveCount: 100, Attributes: attrs},
		{SpaceId: "stockcn", TagId: "cn_hs300", TagName: "沪深300", Builtin: true, ActiveCount: 0, Attributes: attrs},
	}}
	runs := &stubTagSyncStatus{items: []*collectorpb.TagSyncStatus{
		{SpaceId: "crypto", TagId: "binance_spot", LastRunAt: now.Add(-10 * time.Minute).UnixMilli(), LastStatus: "success"},
		{SpaceId: "stockcn", TagId: "cn_hs300", LastRunAt: now.Add(-10 * time.Minute).UnixMilli(), LastStatus: "success"},
	}}

	run, err := buildMonitorInspection(applier, tags, runs)
	require.NoError(t, err)
	require.NoError(t, run(t.Context()))

	// 1. 内置标签巡检产出所有空间内置标签检查。
	spotRow, err := repositories.Checks.Get(t.Context(), "crypto", checks.SubjectTagCheckID("crypto", "binance_spot"))
	require.NoError(t, err)
	require.Equal(t, domain.CheckStatusOK, spotRow.Status)
	require.Equal(t, "采集对象标签 · 币安现货", spotRow.Name)

	hs300Row, err := repositories.Checks.Get(t.Context(), "stockcn", checks.SubjectTagCheckID("stockcn", "cn_hs300"))
	require.NoError(t, err)
	require.Equal(t, domain.CheckStatusDown, hs300Row.Status)
	require.Equal(t, 1, hs300Row.FailureCount)

	// 2. 零配置交易日历到期检查覆盖全部交易时段市场（A/港/美股），归属 mooxsys。
	for _, marketID := range []string{"stockcn", "stockhk", "stockus"} {
		calRow, err := repositories.Checks.Get(t.Context(), events.SystemSpaceID, checks.CalendarExpiryCheckID(marketID))
		require.NoError(t, err, marketID)
		require.Equal(t, domain.CheckStatusOK, calRow.Status, marketID)
	}

	// 3. Storage 读标签失败时：返回错误，冻结已有 subject_tag: 行（不删、不推进失败计数），日历检查照常存在。
	tags.err = errors.New("storage unavailable")
	require.ErrorContains(t, run(t.Context()), "storage unavailable")
	hs300Frozen, err := repositories.Checks.Get(t.Context(), "stockcn", checks.SubjectTagCheckID("stockcn", "cn_hs300"))
	require.NoError(t, err)
	require.Equal(t, 1, hs300Frozen.FailureCount, "Storage 不可达时标签检查冻结不推进")

	// 4. Collector 同步状态读不到时：不报错，冻结 subject_tag: 行，日历检查照常推进。
	tags.err = nil
	runs.err = errors.New("collector unavailable")
	require.NoError(t, run(t.Context()))
	hs300Frozen, err = repositories.Checks.Get(t.Context(), "stockcn", checks.SubjectTagCheckID("stockcn", "cn_hs300"))
	require.NoError(t, err)
	require.Equal(t, 1, hs300Frozen.FailureCount, "Collector 状态不可达时标签检查冻结不推进")
}
