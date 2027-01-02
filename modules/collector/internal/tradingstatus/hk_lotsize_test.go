package tradingstatus

import (
	"context"
	"testing"
	"time"

	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
)

type attrCapturingStore struct {
	*fakeStore
	attrCalls int
	attrs     map[string]map[string]string
}

func (s *attrCapturingStore) UpdateSubjectAttributes(_ context.Context, _ string, items []*pb.SubjectAttributes) (int, int, error) {
	s.attrCalls++
	if s.attrs == nil {
		s.attrs = map[string]map[string]string{}
	}
	for _, item := range items {
		cp := map[string]string{}
		for k, v := range item.GetAttributes() {
			cp[k] = v
		}
		s.attrs[item.GetSubjectId()] = cp
	}
	return len(items), 0, nil
}

type fakeLotSource struct {
	statuses map[string]string
	lots     map[string]int64
}

func (f fakeLotSource) Check(context.Context, []string) (map[string]string, error) {
	return f.statuses, nil
}

func (f fakeLotSource) CheckWithLotSizes(context.Context, []string) (map[string]string, map[string]int64, error) {
	return f.statuses, f.lots, nil
}

// TestRunnerHKLotSizePersistenceAndDeduplication 验证港股交易状态检测顺带落库正整数 lot_size 与 lot_size_as_of，
// 停牌缺失手数的标的不覆盖旧值，且手数未变化时不重复写 Storage。
func TestRunnerHKLotSizePersistenceAndDeduplication(t *testing.T) {
	base := &fakeStore{
		tags: []*pb.Tag{tag("stockhk", "hk_hsi", "equity")},
		members: map[string][]*pb.TagMember{
			"hk_hsi": members("00700.XHKG", "trading", "00005.XHKG", "trading", "00204.XHKG", "suspended"),
		},
	}
	store := &attrCapturingStore{fakeStore: base}
	src := fakeLotSource{
		statuses: map[string]string{
			"00700.XHKG": "trading",
			"00005.XHKG": "trading",
			"00204.XHKG": "suspended",
		},
		lots: map[string]int64{
			"00700.XHKG": 100,
			"00005.XHKG": 400,
			"00204.XHKG": 0, // 停牌行无有效手数，不得写入空/0 属性覆盖旧值
		},
	}
	runner := &Runner{
		Store: store,
		Now:   func() time.Time { return time.Date(2026, 11, 17, 8, 30, 0, 0, time.UTC) },
		Jobs:  []Job{{SpaceID: "stockhk", MarketType: "equity", Cron: "5 9 * * *", Timezone: "Asia/Hong_Kong", Source: src}},
	}

	require.NoError(t, runner.Run(context.Background(), "stockhk", "", ""))
	require.Equal(t, 1, store.attrCalls)
	require.Equal(t, map[string]string{"lot_size": "100", "lot_size_as_of": "2026-11-17"}, store.attrs["00700.XHKG"])
	require.Equal(t, map[string]string{"lot_size": "400", "lot_size_as_of": "2026-11-17"}, store.attrs["00005.XHKG"])
	require.NotContains(t, store.attrs, "00204.XHKG")

	// 第二轮手数未变化：不重复调用 UpdateSubjectAttributes
	require.NoError(t, runner.Run(context.Background(), "stockhk", "", ""))
	require.Equal(t, 1, store.attrCalls)

	// 第三轮 00005.XHKG 改手为 200：仅更新变更标的
	src.lots["00005.XHKG"] = 200
	runner.Jobs[0].Source = src
	require.NoError(t, runner.Run(context.Background(), "stockhk", "", ""))
	require.Equal(t, 2, store.attrCalls)
	require.Equal(t, "200", store.attrs["00005.XHKG"]["lot_size"])
}
