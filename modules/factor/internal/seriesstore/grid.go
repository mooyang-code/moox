package seriesstore

import (
	"fmt"
	"time"

	"github.com/mooyang-code/moox/packages/frequency"
)

// grid 是一个频率在轴上的时间网格：固定步长、锚定轴上 Unix 零点，和因子时钟 periodclock.Continuous 一致。
// 偏移周期（如 1h@15m）已在边界换到轴上，此处按基础周期匹配网格与切块规则；
// 有交易时段的市场由调用方在写入时用 FillGaps 把非交易时段写成填充行前自行决定是否允许缺期。
type grid struct {
	base frequency.Frequency
	step int64 // 秒
}

func gridFor(freq string) (grid, error) {
	bar, err := frequency.ParseBar(freq)
	if err != nil || bar.String() != freq {
		return grid{}, fmt.Errorf("本地时序存储不支持频率 %q（支持 1m 5m 15m 30m 1h 4h 1d 及其日内 K 线偏移）", freq)
	}
	var step time.Duration
	switch bar.Base {
	case frequency.Minute1:
		step = time.Minute
	case frequency.Minute5:
		step = 5 * time.Minute
	case frequency.Minute15:
		step = 15 * time.Minute
	case frequency.Minute30:
		step = 30 * time.Minute
	case frequency.Hour1:
		step = time.Hour
	case frequency.Hour4:
		step = 4 * time.Hour
	case frequency.Day1:
		step = 24 * time.Hour
	default:
		return grid{}, fmt.Errorf("本地时序存储不支持频率 %q（支持 1m 5m 15m 30m 1h 4h 1d 及其日内 K 线偏移）", freq)
	}
	return grid{base: bar.Base, step: int64(step / time.Second)}, nil
}

// Step 返回频率对应的周期时长。
func Step(freq string) (time.Duration, error) {
	g, err := gridFor(freq)
	if err != nil {
		return 0, err
	}
	return time.Duration(g.step) * time.Second, nil
}

func (g grid) aligned(sec int64) bool { return sec%g.step == 0 }

// blockStart 返回包含 sec 的块的起点（轴上 UTC 秒）：1m 按小时，5m 按 6 小时，15m 与 30m 按天，
// 1h 按周（锚定轴上零点），4h 按月，1d 按年。
func (g grid) blockStart(sec int64) int64 {
	switch g.base {
	case frequency.Minute1:
		return floorDiv(sec, 3600) * 3600
	case frequency.Minute5:
		return floorDiv(sec, 6*3600) * 6 * 3600
	case frequency.Minute15, frequency.Minute30:
		return floorDiv(sec, 86400) * 86400
	case frequency.Hour1:
		return floorDiv(sec, 7*86400) * 7 * 86400
	case frequency.Hour4:
		t := time.Unix(sec, 0).UTC()
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC).Unix()
	default: // 1d
		t := time.Unix(sec, 0).UTC()
		return time.Date(t.Year(), 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	}
}

// nextBlock 返回 start 之后的下一个块的起点。
func (g grid) nextBlock(start int64) int64 {
	switch g.base {
	case frequency.Minute1:
		return start + 3600
	case frequency.Minute5:
		return start + 6*3600
	case frequency.Minute15, frequency.Minute30:
		return start + 86400
	case frequency.Hour1:
		return start + 7*86400
	case frequency.Hour4:
		return time.Unix(start, 0).UTC().AddDate(0, 1, 0).Unix()
	default:
		return time.Unix(start, 0).UTC().AddDate(1, 0, 0).Unix()
	}
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}
