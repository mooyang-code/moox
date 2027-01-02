package avoidwindow

import (
	"context"
	"testing"
	"time"
)

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestParseFrequency(t *testing.T) {
	valid := []struct {
		raw  string
		want time.Duration
	}{
		{"30s", 30 * time.Second},
		{"30S", 30 * time.Second},
		{"1m", time.Minute},
		{" 5m ", 5 * time.Minute},
		{"15m", 15 * time.Minute},
		{"30m", 30 * time.Minute},
		{"45m", 45 * time.Minute},
		{"60m", time.Hour},
		{"1h", time.Hour},
		{"1H", time.Hour},
		{"1h@15m", time.Hour},
		{"1H@15m", time.Hour},
		{"1h@7m", time.Hour},
		{"3h@45m", 3 * time.Hour},
		{"4h", 4 * time.Hour},
		{"4h@120m", 4 * time.Hour},
		{"1440m", 24 * time.Hour},
		{"1d", 24 * time.Hour},
		{"1D", 24 * time.Hour},
		{"1w", 7 * 24 * time.Hour},
		{"1W", 7 * 24 * time.Hour},
	}
	for _, tc := range valid {
		got, err := ParseFrequency(tc.raw)
		if err != nil || got != tc.want {
			t.Errorf("ParseFrequency(%q) = (%v, %v), want (%v, nil)", tc.raw, got, err, tc.want)
		}
	}

	// 不再转小写、拒绝月线（1M/1mo 等 Duration()==0）以及不能整除一天的日内周期（如 7m）。
	invalid := []string{
		"",
		"   ",
		"1M",
		"1mo",
		"1MO",
		"1Mo",
		"5M",
		"7m",
		"5h",
		"2d",
		"2w",
		"0m",
		"-1m",
		"10s",
		"5x",
		"1h@60m",
		"1d@16h",
		"30s@10s",
		"1w@1h",
	}
	for _, raw := range invalid {
		if got, err := ParseFrequency(raw); err == nil {
			t.Errorf("ParseFrequency(%q) = %v, want error", raw, got)
		}
	}
}

func TestParse(t *testing.T) {
	for _, raw := range []string{"", "   ", "auto", "AUTO", "1M", "1mo", "5m,1M", "5m,1mo", "7m", "5x"} {
		if _, err := Parse(raw); err == nil {
			t.Errorf("Parse(%q) 应被拒绝", raw)
		}
	}
	for _, raw := range []string{"none", "NONE", " None "} {
		s, err := Parse(raw)
		if err != nil || !s.Empty() || s.String() != "none" {
			t.Fatalf("Parse(%q): %v %v %q", raw, err, s.Empty(), s.String())
		}
	}
	cases := []struct {
		raw  string
		want string
	}{
		{" 5m,1m,5m ", "1m,5m"},
		{"30S, 1m", "30s,1m"},
		{"1D, 60m, 1H, 30s", "30s,1h,1d"},
		{"1W, 5m", "5m,1w"},
		{"1H@15m, 1h@0m, 1h@15m", "1h,1h@15m"},
		{"4h@120m, 1h@7m, 3h@45m", "1h@7m,3h@45m,4h@2h"},
	}
	for _, tc := range cases {
		s, err := Parse(tc.raw)
		if err != nil || s.String() != tc.want {
			t.Errorf("Parse(%q) = (%q, %v), want (%q, nil)", tc.raw, s.String(), err, tc.want)
		}
	}
}

func TestFromFrequenciesCaseSensitivityAndCanonicalization(t *testing.T) {
	if _, err := FromFrequencies([]string{"1M"}); err == nil {
		t.Fatal("FromFrequencies 不应将 1M 转小写为 1m")
	}
	if _, err := FromFrequencies([]string{"1mo"}); err == nil {
		t.Fatal("FromFrequencies 应拒绝 1mo")
	}
	if _, err := FromFrequencies([]string{"7m"}); err == nil {
		t.Fatal("FromFrequencies 应拒绝不整除一天的 7m")
	}
	s, err := FromFrequencies([]string{"60m", "1H", "30S", "1m"})
	if err != nil || s.String() != "30s,1m,1h" {
		t.Fatalf("FromFrequencies 规范化失败: %v %q", err, s.String())
	}
}

func TestBlocked(t *testing.T) {
	s, err := Parse("1m,5m")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		now     string
		blocked bool
		until   string
	}{
		{"2026-12-01T01:31:10Z", true, "2026-12-01T01:31:20Z"}, // 1m 收线后 20 秒内
		{"2026-12-01T01:31:30Z", false, ""},                    // 空档
		{"2026-12-01T01:31:56Z", true, "2026-12-01T01:32:20Z"}, // 收线前 5 秒
		{"2026-12-01T01:35:30Z", true, "2026-12-01T01:36:20Z"}, // 5m 收线后 60 秒，紧接着 1m 收线窗口
		{"2026-12-01T01:34:58Z", true, "2026-12-01T01:36:20Z"}, // 5m 收线前
		{"2026-12-01T01:36:00Z", true, "2026-12-01T01:36:20Z"}, // 5m 窗口结束正好接上 1m 窗口
	}
	for _, c := range cases {
		blocked, until := s.Blocked(at(c.now))
		if blocked != c.blocked || (blocked && !until.Equal(at(c.until))) {
			t.Errorf("%s: got %v %s", c.now, blocked, until.Format(time.RFC3339))
		}
	}

	s30, err := Parse("30s")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		now     string
		blocked bool
		until   string
	}{
		{"2026-12-01T01:31:10Z", true, "2026-12-01T01:31:20Z"}, // 30s 收线后 20 秒内
		{"2026-12-01T01:31:22Z", false, ""},                    // 30s 周期空档 [20s, 25s)
		{"2026-12-01T01:31:26Z", true, "2026-12-01T01:31:50Z"}, // 下一个 30s 收线前 5 秒
		{"2026-12-01T01:31:52Z", false, ""},                    // 下半分钟空档 [50s, 55s)
	} {
		blocked, until := s30.Blocked(at(c.now))
		if blocked != c.blocked || (blocked && !until.Equal(at(c.until))) {
			t.Errorf("30s %s: got %v %s", c.now, blocked, until.Format(time.RFC3339))
		}
	}

	h, err := Parse("1h")
	if err != nil {
		t.Fatal(err)
	}
	if blocked, _ := h.Blocked(at("2026-12-01T02:30:30Z")); !blocked {
		t.Error("1h 按 30 分钟周期避让，半点也要挡")
	}
}

func TestContext(t *testing.T) {
	ctx := context.Background()
	if WithSpec(ctx, Spec{}) != ctx {
		t.Fatal("不避让时不应包装 ctx")
	}
	s, _ := Parse("1m")
	wrapped := WithSpec(ctx, s)
	stripped := Without(wrapped)
	done, cancel := context.WithTimeout(stripped, time.Millisecond)
	defer cancel()
	if err := WaitContext(done); err != nil {
		t.Fatalf("去掉 Spec 后不应等待: %v", err)
	}
}

func TestRunningSpec(t *testing.T) {
	now := at("2026-12-01T01:40:00Z")
	spec, err := RunningSpec([]Instance{
		{ID: "crypto_1m", Bar: "1m", LastBarEnd: at("2026-12-01T01:39:00Z")},
		{ID: "cn_5m_weekend", Bar: "5m", LastBarEnd: at("2026-11-28T07:00:00Z")},
		{ID: "seeding", Bar: "15m"},
		{ID: "stale", Bar: "1h", LastBarEnd: at("2026-11-20T00:00:00Z")},
		{ID: "empty_bar", Bar: "   ", LastBarEnd: at("2026-12-01T01:39:00Z")},
	}, now)
	if err != nil || spec.String() != "1m,5m" {
		t.Fatalf("got %v %q", err, spec.String())
	}
}

func TestBlockedOffsetFrequencies(t *testing.T) {
	// 1h@15m：仅在 xx:14:55～xx:16:00 避让，不在整点或半点避让。
	s15, err := Parse("1h@15m")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		now     string
		blocked bool
		until   string
	}{
		{"2026-12-01T01:00:00Z", false, ""},
		{"2026-12-01T01:30:00Z", false, ""},
		{"2026-12-01T01:14:54Z", false, ""},
		{"2026-12-01T01:14:55Z", true, "2026-12-01T01:16:00Z"},
		{"2026-12-01T01:15:00Z", true, "2026-12-01T01:16:00Z"},
		{"2026-12-01T01:15:59Z", true, "2026-12-01T01:16:00Z"},
		{"2026-12-01T01:16:00Z", false, ""},
		// 跨日 00:15 同样生效。
		{"2026-12-02T00:14:57Z", true, "2026-12-02T00:16:00Z"},
	} {
		blocked, until := s15.Blocked(at(c.now))
		if blocked != c.blocked || (blocked && !until.Equal(at(c.until))) {
			t.Errorf("1h@15m %s: got (%v, %s), want (%v, %s)", c.now, blocked, until.Format(time.RFC3339), c.blocked, c.until)
		}
	}

	// 互质偏移 1h@7m：保留 1h 周期与 7m 偏移，不退化为 1m、Blocked 不死循环，且准确覆盖 xx:06:55～xx:08:00。
	s7, err := Parse("1h@7m")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		now     string
		blocked bool
		until   string
	}{
		{"2026-12-01T01:06:54Z", false, ""},
		{"2026-12-01T01:06:55Z", true, "2026-12-01T01:08:00Z"},
		{"2026-12-01T01:07:30Z", true, "2026-12-01T01:08:00Z"},
		{"2026-12-01T01:08:00Z", false, ""},
		{"2026-12-01T01:09:00Z", false, ""},
	} {
		blocked, until := s7.Blocked(at(c.now))
		if blocked != c.blocked || (blocked && !until.Equal(at(c.until))) {
			t.Errorf("1h@7m %s: got (%v, %s), want (%v, %s)", c.now, blocked, until.Format(time.RFC3339), c.blocked, c.until)
		}
	}

	// 长周期偏移 3h@45m（偏移 > 30m 且周期 > 30m）：不封顶 30 分钟，收线在 00:45、03:45、06:45...
	s3h, err := Parse("3h@45m")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		now     string
		blocked bool
		until   string
	}{
		{"2026-12-01T00:44:55Z", true, "2026-12-01T00:46:00Z"},
		{"2026-12-01T00:45:30Z", true, "2026-12-01T00:46:00Z"},
		{"2026-12-01T00:46:00Z", false, ""},
		{"2026-12-01T01:45:00Z", false, ""}, // 3h 周期，01:45 不是收线时刻
		{"2026-12-01T02:45:00Z", false, ""},
		{"2026-12-01T03:44:58Z", true, "2026-12-01T03:46:00Z"},
		{"2026-12-01T03:45:59Z", true, "2026-12-01T03:46:00Z"},
		{"2026-12-01T03:46:00Z", false, ""},
	} {
		blocked, until := s3h.Blocked(at(c.now))
		if blocked != c.blocked || (blocked && !until.Equal(at(c.until))) {
			t.Errorf("3h@45m %s: got (%v, %s), want (%v, %s)", c.now, blocked, until.Format(time.RFC3339), c.blocked, c.until)
		}
	}

	// 与 1m 组合：1h@7m 窗口结束于 01:08:00，恰好衔接 1m 窗口至 01:08:20 后停止，不死循环。
	combo, err := Parse("1m,1h@7m,3h@45m")
	if err != nil {
		t.Fatal(err)
	}
	if blocked, until := combo.Blocked(at("2026-12-01T01:07:30Z")); !blocked || !until.Equal(at("2026-12-01T01:08:20Z")) {
		t.Errorf("combo 01:07:30: got (%v, %s), want (true, 01:08:20Z)", blocked, until.Format(time.RFC3339))
	}
	if blocked, until := combo.Blocked(at("2026-12-01T03:45:30Z")); !blocked || !until.Equal(at("2026-12-01T03:46:20Z")) {
		t.Errorf("combo 03:45:30: got (%v, %s), want (true, 03:46:20Z)", blocked, until.Format(time.RFC3339))
	}
}
