package domain

import "time"

// ToUnixMilli 把非零时间转成 Unix 毫秒；零时间得 0。
func ToUnixMilli(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UTC().UnixMilli()
}

// FromUnixMilli 把 Unix 毫秒转成 UTC 时间；0 得零时间。
func FromUnixMilli(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

// NowUnixMilli 返回当前时刻的 Unix 毫秒。
func NowUnixMilli() int64 {
	return time.Now().UTC().UnixMilli()
}
