package shared

import "time"

// UnixMilli 把时间转为 Unix 毫秒；零值返回 0，避免 time.Time{}.UnixMilli() 产出负哨兵值。
func UnixMilli(value time.Time) int64 {
	if value.IsZero() {
		return 0
	}
	return value.UnixMilli()
}

// UnixMilliTime 把 Unix 毫秒转为 UTC 时间；<= 0 返回零值 time.Time{}，避免 0 被还原成 1970-01-01。
func UnixMilliTime(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}
