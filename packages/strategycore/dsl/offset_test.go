package dsl

import (
	"strings"
	"testing"
)

// T7：bar 接受偏移写法与归一，拒绝不合法偏移与非支持周期（含区分 1M 与 1m）。
func TestValidateOffsetBarNormalizationAndRejections(t *testing.T) {
	baseYAML := func(bar string) string {
		return "name: offset_demo\nbar: " + bar + "\nmarket: {select: swap}\nrules:\n  - id: r\n    type: rank\n    score: m\n    select: {top: 1}\n    weight: 1\n"
	}
	for raw, want := range map[string]string{
		"1h@15m":  "1h@15m",
		"1H@15m":  "1h@15m",
		"1h@0m":   "1h",
		"4h@120m": "4h@2h",
		"4h@90m":  "4h@90m",
	} {
		strategy, err := Parse([]byte(baseYAML(raw)))
		if err != nil {
			t.Fatalf("bar=%s 应通过：%v", raw, err)
		}
		if strategy.Bar != want {
			t.Fatalf("bar=%s 归一后为 %q，期望 %q", raw, strategy.Bar, want)
		}
	}
	for _, bad := range []string{"1h@60m", "1h@75m", "1d@15m", "1w@1h", "30s@10s", "1M", "1h@05m"} {
		if _, err := Parse([]byte(baseYAML(bad))); err == nil {
			t.Fatalf("bar=%s 应被拒绝", bad)
		}
	}
}

// T7 & §6.1：holding.anchor 对齐检查覆盖显式声明 market 的普通策略与单市场省略 market 的偏移策略：
// 1h@15m 下 07:15 通过、07:00 拒绝，交易日期 YYYY-MM-DD 通过。
func TestValidateOffsetHoldingAnchorAlignment(t *testing.T) {
	withMarket := func(anchor string) string {
		return "name: offset_anchor\nbar: 1h@15m\nmarket: {select: swap}\nrules:\n  - id: r\n    type: rank\n    score: m\n    select: {top: 1}\n    weight: 1\n    holding: {bars: 4, offsets: [0], anchor: \"" + anchor + "\"}\n"
	}
	withoutMarket := func(anchor string) string {
		return "name: offset_anchor_no_market\nbar: 1h@15m\nrules:\n  - id: r\n    type: rank\n    score: m\n    select: {top: 1}\n    weight: 1\n    holding: {bars: 4, offsets: [0], anchor: \"" + anchor + "\"}\n"
	}
	tradingDaysNoMarket := func(anchor string) string {
		return "name: offset_cal_anchor\nbar: 1h@15m\nrules:\n  - id: r\n    type: rank\n    score: m\n    select: {top: 1}\n    weight: 1\n    holding: {calendar: trading_days, every: 2, days: [1], anchor: \"" + anchor + "\"}\n"
	}

	for name, src := range map[string]string{
		"显式 market 07:15":       withMarket("2026-10-01T07:15:00Z"),
		"显式 market 日期":          withMarket("2026-10-01"),
		"省略 market 07:15":       withoutMarket("2026-10-01T07:15:00Z"),
		"省略 market 日期":          withoutMarket("2026-10-01"),
		"trading_days 07:15":    tradingDaysNoMarket("2026-10-01T07:15:00Z"),
		"显式 market 东八区等值 07:15": withMarket("2026-10-01T15:15:00+08:00"),
	} {
		if _, err := Parse([]byte(src)); err != nil {
			t.Fatalf("%s 应通过：%v", name, err)
		}
	}

	for name, src := range map[string]string{
		"显式 market 07:00":    withMarket("2026-10-01T07:00:00Z"),
		"省略 market 07:00":    withoutMarket("2026-10-01T07:00:00Z"),
		"trading_days 07:00": tradingDaysNoMarket("2026-10-01T07:00:00Z"),
		"省略 market 07:30":    withoutMarket("2026-10-01T07:30:00Z"),
	} {
		if _, err := Parse([]byte(src)); err == nil || !strings.Contains(err.Error(), "不是 1h@15m 周期的 bar 起点") {
			t.Fatalf("%s 应拒绝未对齐锚点，实际 %v", name, err)
		}
	}
}

// T7 & §6.2：漂移池 bar 带偏移时，Validate 统一校验 allocation.start、allocation.initial.at、sides.*.anchor 的 Bar.Aligned。
func TestValidateOffsetDriftPoolAnchorAlignment(t *testing.T) {
	poolYAML := func(allocExtra string) string {
		return "name: drift_offset\nbar: 1h@15m\nstrategy_pool:\n  members:\n    - {id: a, strategy: s1}\n    - {id: b, strategy: s2}\n  allocation:\n    method: drift\n    ratios: {a: 0.5, b: 0.5}\n" + allocExtra + "portfolio: {leverage: 1}\n"
	}

	okCases := map[string]string{
		"start 07:15":       "    start: \"2026-10-01T07:15:00Z\"\n",
		"start 日期":          "    start: \"2026-10-01\"\n",
		"initial.at 07:15":  "    initial: {at: \"2026-10-01T07:15:00Z\", ratios: {a: 0.5, b: 0.5}}\n",
		"sides.long 07:15":  "    sides:\n      long: {rebalance: periodic, period_bars: 4, anchor: \"2026-10-01T07:15:00Z\"}\n",
		"sides.short 07:15": "    sides:\n      short: {rebalance: both, period_bars: 4, threshold: 0.1, anchor: \"2026-10-01T07:15:00Z\"}\n",
	}
	for name, extra := range okCases {
		if _, err := Parse([]byte(poolYAML(extra))); err != nil {
			t.Fatalf("漂移池 %s 应通过：%v", name, err)
		}
	}

	badCases := map[string]struct {
		extra string
		field string
	}{
		"start 07:00":       {"    start: \"2026-10-01T07:00:00Z\"\n", "strategy_pool.allocation.start"},
		"initial.at 07:00":  {"    initial: {at: \"2026-10-01T07:00:00Z\", ratios: {a: 0.5, b: 0.5}}\n", "strategy_pool.allocation.initial.at"},
		"sides.long 07:00":  {"    sides:\n      long: {rebalance: periodic, period_bars: 4, anchor: \"2026-10-01T07:00:00Z\"}\n", "strategy_pool.allocation.sides.long.anchor"},
		"sides.short 07:00": {"    sides:\n      short: {rebalance: periodic, period_bars: 4, anchor: \"2026-10-01T07:00:00Z\"}\n", "strategy_pool.allocation.sides.short.anchor"},
	}
	for name, tc := range badCases {
		_, err := Parse([]byte(poolYAML(tc.extra)))
		if err == nil || !strings.Contains(err.Error(), tc.field) || !strings.Contains(err.Error(), "不是 1h@15m 周期的 bar 起点") {
			t.Fatalf("漂移池 %s 应报错含 %q 与对齐提示，实际 %v", name, tc.field, err)
		}
	}

	// 成员策略 bar 归一后与池一致通过，偏移不同拒绝。
	pool, err := Parse([]byte(poolYAML("")))
	if err != nil {
		t.Fatal(err)
	}
	sameMember, err := Parse([]byte("name: m\nbar: 1H@15m\nmarket: {select: swap}\nrules:\n  - {id: r, type: rank, score: m, select: {top: 1}, weight: 1}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidatePoolMember(pool, "a", sameMember); err != nil {
		t.Fatalf("1H@15m 归一后应与 1h@15m 池一致：%v", err)
	}
	diffMember, err := Parse([]byte("name: m\nbar: 1h\nmarket: {select: swap}\nrules:\n  - {id: r, type: rank, score: m, select: {top: 1}, weight: 1}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidatePoolMember(pool, "a", diffMember); err == nil {
		t.Fatal("1h 成员与 1h@15m 池不一致，应拒绝")
	}
}

// 策略池声明偏移 bar 且成员省略 bar 继承池周期时，ValidatePoolMember / ValidatePoolMembers 在保存阶段即校验成员 holding.anchor 对齐。
func TestValidatePoolMemberInheritedBarAnchorAlignment(t *testing.T) {
	offsetPool, err := Parse([]byte("name: offset_pool\nbar: 1h@15m\nstrategy_pool:\n  members:\n    - {id: a, strategy: s1}\n    - {id: b, strategy: s2}\n  allocation:\n    method: fixed\n    ratios: {a: 0.5, b: 0.5}\nportfolio: {leverage: 1}\n"))
	if err != nil {
		t.Fatal(err)
	}
	plainPool, err := Parse([]byte("name: plain_pool\nbar: 1h\nstrategy_pool:\n  members:\n    - {id: a, strategy: s1}\n    - {id: b, strategy: s2}\n  allocation:\n    method: fixed\n    ratios: {a: 0.5, b: 0.5}\nportfolio: {leverage: 1}\n"))
	if err != nil {
		t.Fatal(err)
	}
	makeMember := func(marketLine, anchor string) Strategy {
		src := "name: m\n" + marketLine + "rules:\n  - id: r\n    type: rank\n    score: m\n    select: {top: 1}\n    weight: 1\n    holding: {bars: 4, offsets: [0], anchor: \"" + anchor + "\"}\n"
		s, parseErr := Parse([]byte(src))
		if parseErr != nil {
			t.Fatalf("parse member failed: %v", parseErr)
		}
		return s
	}

	// 1. 偏移池 1h@15m：成员省略 bar 且 anchor 未对齐到 15m 相位（无论是否写 market）均在保存阶段拒绝。
	for name, m := range map[string]Strategy{
		"显式 market 00:00": makeMember("market: {select: swap}\n", "2026-10-01T00:00:00Z"),
		"省略 market 00:00": makeMember("", "2026-10-01T00:00:00Z"),
	} {
		err := ValidatePoolMember(offsetPool, "a", m)
		if err == nil || !strings.Contains(err.Error(), "成员 a：") || !strings.Contains(err.Error(), "不是 1h@15m 周期的 bar 起点") {
			t.Fatalf("%s 应拒绝未对齐锚点，实际 %v", name, err)
		}
	}

	// 2. 偏移池 1h@15m：成员省略 bar 且 anchor 对齐（00:15 UTC / 08:15+08:00）或写交易日期 YYYY-MM-DD 均通过。
	alignedMember := makeMember("market: {select: swap}\n", "2026-10-01T00:15:00Z")
	dateMember := makeMember("market: {select: swap}\n", "2026-10-01")
	if _, err := ValidatePoolMembers(offsetPool, map[string]Strategy{"a": alignedMember, "b": dateMember}); err != nil {
		t.Fatalf("偏移池成员对齐锚点应通过：%v", err)
	}
	if err := ValidatePoolMember(offsetPool, "a", makeMember("market: {select: swap}\n", "2026-10-01T08:15:00+08:00")); err != nil {
		t.Fatalf("东八区等值 00:15 UTC 应通过：%v", err)
	}

	// 3. 无偏移池 1h：股票成员省略 bar 与 market 时保留到启用期按交易日历校验（如 A 股 09:30+08:00 不误拒）；
	// 显式声明加密 market 的成员在保存期即按 epoch_utc 校验。
	stockLike := makeMember("", "2026-10-01T09:30:00+08:00")
	if err := ValidatePoolMember(plainPool, "a", stockLike); err != nil {
		t.Fatalf("无偏移池省略 market 的成员应延迟到启用期校验：%v", err)
	}
	cryptoBad := makeMember("market: {select: swap}\n", "2026-10-01T00:15:00Z")
	if err := ValidatePoolMember(plainPool, "a", cryptoBad); err == nil || !strings.Contains(err.Error(), "不是 1h 周期的 bar 起点") {
		t.Fatalf("无偏移池显式加密成员未对齐锚点应拒绝，实际 %v", err)
	}
}

// §6.1：sources 校验不再静默跳过带偏移的主帧或来源周期，按基础周期时长严格比较。
func TestValidateSourcesWithOffsetBars(t *testing.T) {
	makeDSL := func(mainBar, sourceBar string) string {
		return "name: src_offset\nbar: " + mainBar + "\nsources:\n  slow: {bar: " + sourceBar + "}\nrules:\n  - id: r\n    type: rank\n    filter: \"slow.x > 0\"\n    score: m\n    select: {top: 1}\n    weight: 1\n"
	}
	for _, tc := range []struct{ main, source, wantSource string }{
		{"1h@15m", "1d", "1d"},
		{"1h@15m", "4h", "4h"},
		{"1h@15m", "4H@30m", "4h@30m"},
		{"1h", "4h@15m", "4h@15m"},
		{"15m@5m", "1h@15m", "1h@15m"},
	} {
		strategy, err := Parse([]byte(makeDSL(tc.main, tc.source)))
		if err != nil {
			t.Fatalf("main=%s source=%s 应通过：%v", tc.main, tc.source, err)
		}
		if strategy.Sources[0].Bar != tc.wantSource {
			t.Fatalf("main=%s source=%s 归一后为 %q，期望 %q", tc.main, tc.source, strategy.Sources[0].Bar, tc.wantSource)
		}
	}
	for _, tc := range []struct{ main, source string }{
		{"1h@15m", "1h"},
		{"1h@15m", "1h@30m"},
		{"1h@15m", "15m"},
		{"1h", "1h@15m"},
		{"1h@15m", "1d@15m"},
	} {
		if _, err := Parse([]byte(makeDSL(tc.main, tc.source))); err == nil {
			t.Fatalf("main=%s source=%s 应被拒绝", tc.main, tc.source)
		}
	}
}
