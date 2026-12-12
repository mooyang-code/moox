package seriesstore

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOffsetFrequencyGridAndStorage(t *testing.T) {
	step, err := Step("1h@15m")
	require.NoError(t, err)
	require.Equal(t, time.Hour, step)

	step4h, err := Step("4h@2h")
	require.NoError(t, err)
	require.Equal(t, 4*time.Hour, step4h)

	for _, invalid := range []string{"1H@15m", "1h@0m", "4h@120m", "1h@60m", "1d@1h", "3m@1m"} {
		_, err := Step(invalid)
		require.Error(t, err, invalid)
	}

	// 网格按基础周期在轴上切块：1h@15m 按 1h 的周块（7*86400）从轴上零点切。
	g1h, err := gridFor("1h")
	require.NoError(t, err)
	gOff, err := gridFor("1h@15m")
	require.NoError(t, err)
	sampleSec := time.Date(2026, 10, 8, 7, 0, 0, 0, time.UTC).Unix()
	require.Equal(t, g1h.blockStart(sampleSec), gOff.blockStart(sampleSec))
	require.Equal(t, g1h.nextBlock(g1h.blockStart(sampleSec)), gOff.nextBlock(gOff.blockStart(sampleSec)))

	// 1h@15m 与 1h 在同一个数据集下用完整 Freq 隔离存储，轴上时间按基础周期读写、跨周与填充均正常。
	s := openTest(t, t.TempDir())
	ctx := context.Background()
	srcOff := Source{SpaceID: "crypto", DatasetID: "swap_kline", Freq: "1h@15m"}
	srcPlain := Source{SpaceID: "crypto", DatasetID: "swap_kline", Freq: "1h"}

	fields := []Field{{Name: "close", Type: TypeFloat64, Fill: FillPrevClose}}
	base := time.Date(2026, 10, 7, 22, 0, 0, 0, time.UTC) // 跨周边界（2026-10-08 00:00 是周四整周边界）
	makeCols := func(prices map[int]float64) *Columns {
		c := NewColumns(fields, len(prices))
		for h := 0; h < 6; h++ {
			if p, ok := prices[h]; ok {
				c.AppendRow(base.Add(time.Duration(h)*time.Hour), "", false, Float(p))
			}
		}
		return c
	}

	// 写 1h@15m（轴上 22:00, 23:00, 次日 01:00，缺 00:00 允许填充）与 1h（不同值）
	res, err := s.WriteRange(ctx, srcOff, SubjectWrite{
		Subject: "BTC", From: base, To: base.Add(4 * time.Hour),
		Rows: makeCols(map[int]float64{0: 100, 1: 110, 3: 130}),
	}, WriteOptions{FillGaps: true})
	require.NoError(t, err)
	require.Equal(t, 3, res.Written)
	require.Equal(t, 1, res.Filled)

	_, err = s.WriteRange(ctx, srcPlain, SubjectWrite{
		Subject: "BTC", From: base, To: base.Add(2 * time.Hour),
		Rows: makeCols(map[int]float64{0: 999, 1: 998}),
	}, WriteOptions{})
	require.NoError(t, err)

	gotOff, err := s.ReadRange(ctx, srcOff, []string{"BTC"}, base, base.Add(4*time.Hour))
	require.NoError(t, err)
	require.Equal(t, 4, gotOff["BTC"].Len())
	require.Equal(t, 110.0, gotOff["BTC"].ValueAt(0, 2).F, "缺的一期按前值填充")
	require.True(t, gotOff["BTC"].Filled[2])
	require.Equal(t, 130.0, gotOff["BTC"].ValueAt(0, 3).F)

	gotPlain, err := s.ReadRange(ctx, srcPlain, []string{"BTC"}, base, base.Add(2*time.Hour))
	require.NoError(t, err)
	require.Equal(t, 999.0, gotPlain["BTC"].ValueAt(0, 0).F, "1h 与 1h@15m 键完全隔离")
}
