package periodclock

import (
	"fmt"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/domain"
	"github.com/mooyang-code/moox/packages/barclock"
)

// Axis 是一个空间、一个频率上真实时间与轴上时间的换算，供引擎的换算边界使用；轴上的周期数学一律用 Continuous。
// 对带偏移的 7×24 频率（如 1h@15m），轴上时间 = 真实时间 − 偏移；真实时间 = 轴上时间 + 偏移。
type Axis struct {
	clock  Clock
	freq   string
	step   time.Duration
	offset time.Duration
	// session 是有交易时段的市场这个频率的 barclock 时钟（7×24 市场为 nil）：换算直接用它，不再按频率查缓存。
	session barclock.Clock
}

// AxisFor 返回空间 spaceID、频率 freq 的换算。
func AxisFor(spaceID, freq string) (Axis, error) {
	clock, err := ForSpace(spaceID)
	if err != nil {
		return Axis{}, err
	}
	bar, err := domain.ParseFrequency(freq)
	if err != nil {
		return Axis{}, fmt.Errorf("%w: %q: %v", ErrUnsupportedFrequency, freq, err)
	}
	step, err := clock.Duration(freq)
	if err != nil {
		return Axis{}, err
	}
	axis := Axis{clock: clock, freq: freq, step: step, offset: bar.Offset}
	if s, ok := clock.(*Session); ok {
		if axis.session, err = s.clock(freq); err != nil {
			return Axis{}, err
		}
	}
	return axis, nil
}

// Step 是周期时长（轴上相邻两期的间隔）。
func (a Axis) Step() time.Duration { return a.step }

// Identity 报告换算是否恒等（无交易时段且偏移为 0）。
func (a Axis) Identity() bool { return a.session == nil && a.offset == 0 }

// ToAxis 把真实的桶起点换成轴上时间。
func (a Axis) ToAxis(t time.Time) (time.Time, error) {
	if a.session != nil {
		return sessionToAxis(a.session, t)
	}
	if a.step <= 0 {
		return a.clock.ToAxis(t, a.freq)
	}
	utc := t.UTC()
	shifted := utc.Add(-a.offset)
	periodSeconds := int64(a.step / time.Second)
	if shifted.Nanosecond() != 0 || shifted.Unix()%periodSeconds != 0 {
		return time.Time{}, fmt.Errorf("time %s is not aligned to %s", utc.Format(time.RFC3339Nano), a.freq)
	}
	return shifted, nil
}

// FromAxis 把轴上时间换回真实的桶起点。
func (a Axis) FromAxis(x time.Time) (time.Time, error) {
	if a.session != nil {
		return sessionFromAxis(a.session, x)
	}
	if a.step <= 0 {
		return a.clock.FromAxis(x, a.freq)
	}
	utc := x.UTC()
	periodSeconds := int64(a.step / time.Second)
	if utc.Nanosecond() != 0 || utc.Unix()%periodSeconds != 0 {
		return time.Time{}, fmt.Errorf("time %s is not aligned to %s", utc.Format(time.RFC3339Nano), a.freq)
	}
	return utc.Add(a.offset), nil
}

// CloseOf 返回轴上一期 x 这根 K 线的真实收盘时刻：有交易时段的日线是当天收盘（遇半日市为提前收盘的时刻），不是起点 + 24h。
func (a Axis) CloseOf(x time.Time) (time.Time, error) {
	if a.session == nil {
		start, err := a.FromAxis(x)
		return start.Add(a.step), err
	}
	bucket, err := sessionBucket(a.session, x)
	return bucket.End, err
}

// AxisEnd 返回真实时刻 t 在轴上的排他终点（收盘不晚于 t 的最新一根 + 周期）。
func (a Axis) AxisEnd(t time.Time) (time.Time, error) {
	if a.session != nil {
		return sessionAxisEnd(a.session, t)
	}
	if a.step <= 0 {
		return a.clock.AxisEnd(t, a.freq)
	}
	step := int64(a.step / time.Second)
	seconds := t.UTC().Add(-a.offset).Unix()
	rem := seconds % step
	if rem < 0 {
		rem += step
	}
	return time.Unix(seconds-rem, 0).UTC(), nil
}

// FromAxisEnd 把轴上的排他终点换回真实的排他终点：最后一根的真实起点 + 周期（日内桶就是它的收盘时刻）。
// 不取“下一根的起点”：那可能跨到下一个交易日，超出交易日历的覆盖范围。
func (a Axis) FromAxisEnd(x time.Time) (time.Time, error) {
	last, err := a.FromAxis(x.Add(-a.step))
	if err != nil {
		return time.Time{}, err
	}
	return last.Add(a.step), nil
}

// EndToAxis 把真实的排他终点换到轴上：t 必须是某个桶的起点或 FromAxisEnd 给出的终点（7×24 市场即按周期对齐）。
// 有交易时段的日线，终点是桶起点 Key + 24h，不是 barclock 的真实收盘时刻；不改成真实收盘：CLI 导入里以周五结尾的一批会因此报错。
func (a Axis) EndToAxis(t time.Time) (time.Time, error) {
	t = t.UTC()
	if x, err := a.ToAxis(t); err == nil {
		return x, nil
	}
	x, err := a.AxisEnd(t)
	if err != nil {
		return time.Time{}, err
	}
	if end, err := a.FromAxisEnd(x); err == nil && end.Equal(t) {
		return x, nil
	}
	return time.Time{}, fmt.Errorf("时间 %s 不是 %s 的周期边界", t.Format(time.RFC3339), a.freq)
}

// Format 把轴上时间换回真实时间并格式化（日志与报错用）；换不回时标出轴上的原值。
func (a Axis) Format(x time.Time) string {
	if x.IsZero() {
		return ""
	}
	if a.Identity() {
		return x.UTC().Format(time.RFC3339)
	}
	at, err := a.FromAxis(x)
	if err != nil {
		return x.UTC().Format(time.RFC3339) + "（轴上）"
	}
	return at.Format(time.RFC3339)
}

// FormatPeriod 按空间与频率把轴上时间格式化成真实时间（日志与报错用）。
func FormatPeriod(spaceID, freq string, x time.Time) string {
	axis, err := AxisFor(spaceID, freq)
	if err != nil {
		return x.UTC().Format(time.RFC3339)
	}
	return axis.Format(x)
}
