package binancevision

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

const (
	// 合法时间戳窗口收紧至 [2015-01-01T00:00:00Z, 2100-01-01T00:00:00Z)，拦截漏位或多余位数的损坏时间戳。
	minUnixMilli int64 = 1_420_070_400_000
	maxUnixMilli int64 = 4_102_444_800_000
	// 16 位 Unix 微秒范围：Binance Vision 现货自 2025-01-01 起切换为 16 位微秒（如 1735689600000000）。
	minUnixMicro int64 = 1_420_070_400_000_000
	maxUnixMicro int64 = 4_102_444_800_000_000
)

// NormalizeOpenTimeMS 将 Binance Vision K 线开盘时间戳（13 位毫秒或 16 位微秒）统一归一化为 Unix 毫秒。
// 开盘时刻若为微秒表示，尾数微秒必须整除 1000（对齐毫秒边界），防止损坏文本被静默截断。
func NormalizeOpenTimeMS(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("解析开盘时间戳 %q 失败: %w", raw, err)
	}
	switch {
	case v >= minUnixMilli && v < maxUnixMilli:
		return v, nil
	case v >= minUnixMicro && v < maxUnixMicro:
		if v%1000 != 0 {
			return 0, fmt.Errorf("微秒开盘时间戳 %d 未对齐毫秒边界", v)
		}
		return v / 1000, nil
	default:
		return 0, fmt.Errorf("不支持的开盘时间戳量级 %d（仅支持 13 位毫秒或 16 位微秒）", v)
	}
}

// NormalizeTimestampMS 将 Binance Vision 收盘时间或结算时间戳（13 位毫秒或 16 位微秒，如 close_time 1735689659999999）
// 归一化为 Unix 毫秒。
func NormalizeTimestampMS(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("解析时间戳 %q 失败: %w", raw, err)
	}
	switch {
	case v >= minUnixMilli && v < maxUnixMilli:
		return v, nil
	case v >= minUnixMicro && v < maxUnixMicro:
		return v / 1000, nil
	default:
		return 0, fmt.Errorf("不支持的时间戳量级 %d（仅支持 13 位毫秒或 16 位微秒）", v)
	}
}

// FuturesDataMaxJitterMS 返回币安合约统计快照（/futures/data/* 与 Vision metrics）允许的最大采样时钟抖动（毫秒）：
// min(step/10, 10s)，5m 周期下为 ±10000ms（10s）。
func FuturesDataMaxJitterMS(step time.Duration) int64 {
	stepMS := step.Milliseconds()
	if stepMS <= 0 {
		return 0
	}
	return min(stepMS/10, int64(10*time.Second/time.Millisecond))
}

// AlignFuturesDataBarEnd 将币安合约统计采样时间戳（如 REST timestamp 或 Vision metrics 的 create_time）
// 对齐到最近的周期收盘边界 barEnd：
//   - 统计快照在周期收盘时刻采样，对应 [barEnd - step, barEnd) 的收盘状态；
//   - 允许极小采样时钟抖动（FuturesDataMaxJitterMS(step)），超出容差返回 false 以防错挂相邻 K 线产生前视偏差。
func AlignFuturesDataBarEnd(ts time.Time, step time.Duration) (time.Time, bool) {
	stepMS := step.Milliseconds()
	if stepMS <= 0 {
		return time.Time{}, false
	}
	ms := ts.UTC().UnixMilli()
	if ms <= 0 {
		return time.Time{}, false
	}
	nearest := ((ms + stepMS/2) / stepMS) * stepMS
	diff := ms - nearest
	if diff < 0 {
		diff = -diff
	}
	if diff > FuturesDataMaxJitterMS(step) {
		return time.Time{}, false
	}
	return time.UnixMilli(nearest).UTC(), true
}
