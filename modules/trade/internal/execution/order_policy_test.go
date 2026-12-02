package execution

import (
	"testing"
	"time"
)

// 取价时间晚于调用方先取的 now（请求耗时）也算新鲜，晚出不超过 maxAge；早于 now 超过 maxAge 才算过期。
func TestQuoteWithinAgeAcceptsQuoteFetchedAfterNow(t *testing.T) {
	now := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	maxAge := 5 * time.Second
	for name, tc := range map[string]struct {
		at   time.Time
		want bool
	}{
		"刚取到、比 now 晚 200 毫秒": {now.Add(200 * time.Millisecond), true},
		"比 now 晚整 maxAge":    {now.Add(maxAge), true},
		"比 now 晚超过 maxAge":   {now.Add(maxAge + time.Millisecond), false},
		"等于 now":             {now, true},
		"早 maxAge 以内":        {now.Add(-maxAge), true},
		"早超过 maxAge":         {now.Add(-maxAge - time.Millisecond), false},
		"没有时间":               {time.Time{}, false},
	} {
		if got := QuoteWithinAge(MarketQuote{SourceTime: tc.at}, now, maxAge); got != tc.want {
			t.Errorf("%s：得到 %v，应为 %v", name, got, tc.want)
		}
	}
	// 不限年龄时仍不接受未来时间
	if QuoteWithinAge(MarketQuote{SourceTime: now.Add(time.Millisecond)}, now, 0) {
		t.Error("maxAge 为 0 时不应接受晚于 now 的报价")
	}
}
