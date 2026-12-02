package domain

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseCollectParamsNoticeGroups(t *testing.T) {
	t.Run("合法分组保留顺序并去重去空白", func(t *testing.T) {
		params, err := ParseCollectParams(`{"frequency":"1d","notice_groups":[[" 处罚 ","立案","处罚"],["回购","增持"]]}`, DataTypeKline)
		require.NoError(t, err)
		require.True(t, params.HasNoticeGroups())
		require.Equal(t, [][]string{{"处罚", "立案"}, {"回购", "增持"}}, params.NoticeGroups)
	})

	t.Run("空数组规范化为 nil", func(t *testing.T) {
		params, err := ParseCollectParams(`{"frequency":"1d","notice_groups":[]}`, DataTypeKline)
		require.NoError(t, err)
		require.False(t, params.HasNoticeGroups())
		require.Nil(t, params.NoticeGroups)
	})

	t.Run("超过 4 组被拒绝", func(t *testing.T) {
		_, err := ParseCollectParams(`{"frequency":"1d","notice_groups":[["a"],["b"],["c"],["d"],["e"]]}`, DataTypeKline)
		require.ErrorContains(t, err, "最多配置 4 组")
	})

	t.Run("空分组或空关键词被拒绝", func(t *testing.T) {
		_, err := ParseCollectParams(`{"frequency":"1d","notice_groups":[[]]}`, DataTypeKline)
		require.ErrorContains(t, err, "不能为空")

		_, err = ParseCollectParams(`{"frequency":"1d","notice_groups":[["处罚","   "]]}`, DataTypeKline)
		require.ErrorContains(t, err, "空关键词")
	})

	t.Run("序列化超过 400 字节被拒绝，正好 400 字节通过", func(t *testing.T) {
		// [["aaa..."]] 结构开销为 6 字节，394 个 'a' 正好 400 字节。
		exact := [][]string{{strings.Repeat("a", 394)}}
		rawExact, err := json.Marshal(map[string]any{"frequency": "1d", "notice_groups": exact})
		require.NoError(t, err)
		parsed, err := ParseCollectParams(string(rawExact), DataTypeKline)
		require.NoError(t, err)
		require.Equal(t, exact, parsed.NoticeGroups)

		over := [][]string{{strings.Repeat("a", 395)}}
		rawOver, err := json.Marshal(map[string]any{"frequency": "1d", "notice_groups": over})
		require.NoError(t, err)
		_, err = ParseCollectParams(string(rawOver), DataTypeKline)
		require.ErrorContains(t, err, "超过上限 400 字节")
	})

	t.Run("重采样任务不能带 notice_groups", func(t *testing.T) {
		_, err := ParseCollectParams(`{"source_dataset_id":"ds1","source_frequency":"1m","target_frequency":"5m","source_series_tag":"t","notice_groups":[["处罚"]]}`, "kline_resample")
		require.ErrorContains(t, err, "not valid for kline_resample")
	})
}
