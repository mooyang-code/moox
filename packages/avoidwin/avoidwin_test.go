package avoidwin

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
		{"4h", 4 * time.Hour},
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
