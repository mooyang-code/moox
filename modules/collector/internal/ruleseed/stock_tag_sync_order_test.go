package ruleseed

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/robfig/cron"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// Trade 的三个股票场所每天当地 08:30 刷新标的表，读的是采集标签的启用成员（cn_a_share、hk_hsi、us_spx）：
// 种子里这几个标签当天的成员同步要排在 08:30 之前，否则成分调整那天 Trade 的名单比策略目标晚一天，含新成分的目标被拒。
// 按标签自己的 sync.cron、sync.timezone 解析（与 Collector 标签同步同一个解析器），时区要和 Trade 刷新所在的时区一致。
func TestStockTagsSyncBeforeTradeRefresh(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "config", "setup", "metadata.yaml"))
	require.NoError(t, err)
	var seed struct {
		Tags []struct {
			SpaceID    string            `yaml:"space_id"`
			TagID      string            `yaml:"tag_id"`
			Attributes map[string]string `yaml:"attributes"`
		} `yaml:"tags"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &seed))
	// Trade 刷新所在的时区：A 股、港股按北京时间（香港同为 UTC+8、没有夏令时），美股按纽约时间。
	zones := map[string]string{
		"stockcn/cn_a_share": "Asia/Shanghai",
		"stockhk/hk_hsi":     "Asia/Hong_Kong",
		"stockus/us_spx":     "America/New_York",
	}
	checked := 0
	for _, tag := range seed.Tags {
		key := tag.SpaceID + "/" + tag.TagID
		zone, ok := zones[key]
		if !ok {
			continue
		}
		checked++
		require.Equal(t, zone, tag.Attributes["sync.timezone"], "%s 的同步时区", key)
		schedule, err := cron.ParseStandard(tag.Attributes["sync.cron"])
		require.NoError(t, err, "%s 的 sync.cron", key)
		location, err := time.LoadLocation(zone)
		require.NoError(t, err)
		// 取一个周一（美股只在周一到周五同步）：当天第一次同步要早于 08:30。
		midnight := time.Date(2026, 12, 7, 0, 0, 0, 0, location)
		refresh := time.Date(2026, 12, 7, 8, 30, 0, 0, location)
		first := schedule.Next(midnight)
		require.True(t, first.Before(refresh), "%s 当天第一次同步在 %s，要早于 Trade 08:30 刷新标的表", key, first.Format("15:04"))
	}
	require.Equal(t, len(zones), checked, "种子里要有这几个股票标签")
}
