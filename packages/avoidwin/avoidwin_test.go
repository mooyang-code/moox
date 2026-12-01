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

func TestParse(t *testing.T) {
	if _, err := Parse(""); err == nil {
		t.Fatal("空串应被拒绝")
	}
	if _, err := Parse("auto"); err == nil {
		t.Fatal("auto 应被拒绝")
	}
	s, err := Parse("none")
	if err != nil || !s.Empty() || s.String() != "none" {
		t.Fatalf("none: %v %v %q", err, s.Empty(), s.String())
	}
	s, err = Parse(" 5m,1M,5m ")
	if err != nil || s.String() != "1m,5m" {
		t.Fatalf("规范化: %v %q", err, s.String())
	}
	if _, err := Parse("5x"); err == nil {
		t.Fatal("非法单位应被拒绝")
	}
}

func TestBlocked(t *testing.T) {
	s, _ := Parse("1m,5m")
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
	h, _ := Parse("1h")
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
	}, now)
	if err != nil || spec.String() != "1m,5m" {
		t.Fatalf("got %v %q", err, spec.String())
	}
	if BarOf(`{"bar":"5m","calendar":"cn_stock"}`) != "5m" || BarOf("{}") != "" {
		t.Fatal("BarOf")
	}
}
