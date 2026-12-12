package frequency

import (
	"testing"
	"time"
)

func TestParseBarAcceptsValidAndNormalizes(t *testing.T) {
	cases := []struct {
		raw       string
		wantBase  Frequency
		wantOff   time.Duration
		wantStr   string
		canonical bool
	}{
		// 普通频率（无偏移，含 30s / 1d / 1w / 1mo 与大小写/别名）
		{"30s", Second30, 0, "30s", true},
		{"30S", Second30, 0, "30s", false},
		{"1m", Minute1, 0, "1m", true},
		{"5m", Minute5, 0, "5m", true},
		{"45m", Frequency("45m"), 0, "45m", true},
		{"1h", Hour1, 0, "1h", true},
		{"1H", Hour1, 0, "1h", false},
		{"60m", Hour1, 0, "1h", false},
		{"4h", Hour4, 0, "4h", true},
		{"1d", Day1, 0, "1d", true},
		{"1D", Day1, 0, "1d", false},
		{"1440m", Day1, 0, "1d", false},
		{"24h", Day1, 0, "1d", false},
		{"1w", Week1, 0, "1w", true},
		{"1W", Week1, 0, "1w", false},
		{"1mo", Month1, 0, "1mo", true},
		{"1M", Month1, 0, "1mo", false},
		{"1MO", Month1, 0, "1mo", false},
		{"1Mo", Month1, 0, "1mo", false},

		// 带偏移（规范写法与归一）
		{"1h@15m", Hour1, 15 * time.Minute, "1h@15m", true},
		{"1H@15m", Hour1, 15 * time.Minute, "1h@15m", false},
		{" 1h@15m ", Hour1, 15 * time.Minute, "1h@15m", false},
		{"60m@15m", Hour1, 15 * time.Minute, "1h@15m", false},
		{"1h@0m", Hour1, 0, "1h", false},
		{"1h@0h", Hour1, 0, "1h", false},
		{"1H@0H", Hour1, 0, "1h", false},
		{"1m@0m", Minute1, 0, "1m", false},
		{"4h@120m", Hour4, 2 * time.Hour, "4h@2h", false},
		{"4h@2h", Hour4, 2 * time.Hour, "4h@2h", true},
		{"4H@2H", Hour4, 2 * time.Hour, "4h@2h", false},
		{"4h@90m", Hour4, 90 * time.Minute, "4h@90m", true},
		{"4h@1h", Hour4, time.Hour, "4h@1h", true},
		{"4h@60m", Hour4, time.Hour, "4h@1h", false},
		{"1h@7m", Hour1, 7 * time.Minute, "1h@7m", true},
		{"1h@55m", Hour1, 55 * time.Minute, "1h@55m", true},
		{"15m@5m", Minute15, 5 * time.Minute, "15m@5m", true},
		{"3h@45m", Frequency("3h"), 45 * time.Minute, "3h@45m", true},
		{"12h@11h", Frequency("12h"), 11 * time.Hour, "12h@11h", true},
		{"12h@719m", Frequency("12h"), 719 * time.Minute, "12h@719m", true},
	}

	for _, tc := range cases {
		got, err := ParseBar(tc.raw)
		if err != nil {
			t.Errorf("ParseBar(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if got.Base != tc.wantBase || got.Offset != tc.wantOff || got.String() != tc.wantStr {
			t.Errorf("ParseBar(%q) = {%q, %v} (String=%q); want {%q, %v} (String=%q)",
				tc.raw, got.Base, got.Offset, got.String(), tc.wantBase, tc.wantOff, tc.wantStr)
		}
		if IsCanonicalBar(tc.raw) != tc.canonical {
			t.Errorf("IsCanonicalBar(%q) = %v; want %v", tc.raw, IsCanonicalBar(tc.raw), tc.canonical)
		}
		if !IsCanonicalBar(got.String()) {
			t.Errorf("IsCanonicalBar(ParseBar(%q).String()=%q) = false; want true", tc.raw, got.String())
		}
	}
}

func TestParseBarRejectsInvalidInputs(t *testing.T) {
	invalid := []string{
		"",
		"   ",
		"7m",
		"7m@1m",
		"45M",
		"60M",
		// 偏移 >= 周期
		"1m@1m",
		"15m@15m",
		"15m@20m",
		"1h@60m",
		"1h@1h",
		"1h@75m",
		"4h@240m",
		"4h@4h",
		"4h@300m",
		"12h@720m",
		"12h@12h",
		// 非日内整分钟周期不支持 @（C8）
		"1d@16h",
		"1d@15m",
		"1d@0m",
		"1D@1h",
		"1440m@15m",
		"24h@1h",
		"1w@1h",
		"1w@0m",
		"1mo@1h",
		"1mo@0m",
		"1M@15m",
		"1M@0m",
		"30s@10s",
		"30s@0m",
		// 偏移语法错误：秒、大写 M、前导零、负号、缺单位、小数、空格、多个 @
		"1h@30s",
		"1h@0s",
		"1h@15M",
		"1h@05m",
		"1h@00m",
		"1h@00h",
		"1h@01h",
		"01h@15m",
		"1h@-15m",
		"1h@+15m",
		"1h@15",
		"1h@0",
		"1h@1.5h",
		"1h@",
		"@15m",
		"@",
		"1h@15m@5m",
		"1h @ 15m",
		"1h@ 15m",
		"1h @15m",
		"1h@999999m",
		"1h@1d",
	}

	for _, raw := range invalid {
		if got, err := ParseBar(raw); err == nil {
			t.Errorf("ParseBar(%q) = %+v; want error", raw, got)
		}
		if IsCanonicalBar(raw) {
			t.Errorf("IsCanonicalBar(%q) = true; want false", raw)
		}
	}
}

func TestLegacyFunctionsContinueToRejectOffset(t *testing.T) {
	for _, raw := range []string{"1h@15m", "1h@0m", "4h@2h", "1H@15m"} {
		if got, err := Parse(raw); err == nil {
			t.Errorf("Parse(%q) = %q; want error", raw, got)
		}
		if got, err := Normalize(raw); err == nil {
			t.Errorf("Normalize(%q) = %q; want error", raw, got)
		}
		if IsCanonical(raw) {
			t.Errorf("IsCanonical(%q) = true; want false", raw)
		}
		if got := Frequency(raw).Duration(); got != 0 {
			t.Errorf("Frequency(%q).Duration() = %v; want 0", raw, got)
		}
	}
}

func TestBarFloorAlignedAndEnd(t *testing.T) {
	mustUTC := func(s string) time.Time {
		t.Helper()
		parsed, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t.Fatalf("parse time %q: %v", s, err)
		}
		return parsed.UTC()
	}

	bar1h15, err := ParseBar("1h@15m")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		at      time.Time
		want    time.Time
		aligned bool
	}{
		// 日内常规与跨日边界
		{mustUTC("2026-10-21T00:00:00Z"), mustUTC("2026-10-20T23:15:00Z"), false},
		{mustUTC("2026-10-21T00:14:59.999999999Z"), mustUTC("2026-10-20T23:15:00Z"), false},
		{mustUTC("2026-10-21T00:15:00Z"), mustUTC("2026-10-21T00:15:00Z"), true},
		{mustUTC("2026-10-21T00:15:00.000000001Z"), mustUTC("2026-10-21T00:15:00Z"), false},
		{mustUTC("2026-10-21T10:30:00Z"), mustUTC("2026-10-21T10:15:00Z"), false},
		{mustUTC("2026-10-21T23:15:00Z"), mustUTC("2026-10-21T23:15:00Z"), true},
		{mustUTC("2026-10-21T23:59:59Z"), mustUTC("2026-10-21T23:15:00Z"), false},

		// Unix 零点附近与负时间戳（1970-01-01 之前，检验数学向下取整）
		{mustUTC("1970-01-01T00:15:00Z"), mustUTC("1970-01-01T00:15:00Z"), true},
		{mustUTC("1970-01-01T00:14:59.999999999Z"), mustUTC("1969-12-31T23:15:00Z"), false},
		{mustUTC("1970-01-01T00:00:00Z"), mustUTC("1969-12-31T23:15:00Z"), false},
		{mustUTC("1969-12-31T23:15:00Z"), mustUTC("1969-12-31T23:15:00Z"), true},
		{mustUTC("1969-12-31T23:15:00.000000001Z"), mustUTC("1969-12-31T23:15:00Z"), false},
		{mustUTC("1969-12-31T23:14:59.500Z"), mustUTC("1969-12-31T22:15:00Z"), false},
		{mustUTC("1969-12-31T22:15:00Z"), mustUTC("1969-12-31T22:15:00Z"), true},
	}

	for _, tc := range cases {
		got := bar1h15.Floor(tc.at)
		if !got.Equal(tc.want) || got.Location() != time.UTC {
			t.Errorf("1h@15m.Floor(%s) = %s; want %s", tc.at.Format(time.RFC3339Nano), got.Format(time.RFC3339Nano), tc.want.Format(time.RFC3339Nano))
		}
		if bar1h15.Aligned(tc.at) != tc.aligned {
			t.Errorf("1h@15m.Aligned(%s) = %v; want %v", tc.at.Format(time.RFC3339Nano), bar1h15.Aligned(tc.at), tc.aligned)
		}
	}

	// End 校验（含跨日最后一根 23:15 -> 次日 00:15）
	if got := bar1h15.End(mustUTC("2026-10-21T23:15:00Z")); !got.Equal(mustUTC("2026-10-22T00:15:00Z")) {
		t.Errorf("1h@15m.End(23:15) = %s; want next day 00:15", got)
	}

	// 非 UTC 时区输入
	shanghai := time.FixedZone("CST", 8*3600)
	localAligned := time.Date(2026, 10, 21, 8, 15, 0, 0, shanghai) // 00:15Z
	if !bar1h15.Aligned(localAligned) {
		t.Errorf("1h@15m.Aligned(08:15+08:00) = false; want true")
	}
	if got := bar1h15.Floor(localAligned); !got.Equal(mustUTC("2026-10-21T00:15:00Z")) {
		t.Errorf("1h@15m.Floor(08:15+08:00) = %s", got)
	}

	// 4h@90m（桶：01:30、05:30、09:30、13:30、17:30、21:30）
	bar4h90, err := ParseBar("4h@90m")
	if err != nil {
		t.Fatal(err)
	}
	if got := bar4h90.Floor(mustUTC("2026-10-21T01:29:59Z")); !got.Equal(mustUTC("2026-10-20T21:30:00Z")) {
		t.Errorf("4h@90m.Floor(01:29:59) = %s; want prev day 21:30", got)
	}
	if got := bar4h90.Floor(mustUTC("2026-10-21T05:30:00Z")); !got.Equal(mustUTC("2026-10-21T05:30:00Z")) || !bar4h90.Aligned(mustUTC("2026-10-21T05:30:00Z")) {
		t.Errorf("4h@90m at 05:30: floor=%s aligned=%v", got, bar4h90.Aligned(mustUTC("2026-10-21T05:30:00Z")))
	}
	if got := bar4h90.End(mustUTC("2026-10-21T21:30:00Z")); !got.Equal(mustUTC("2026-10-22T01:30:00Z")) {
		t.Errorf("4h@90m.End(21:30) = %s; want next day 01:30", got)
	}

	// 1d / 1w / 1mo / 30s（无偏移）
	bar1d, _ := ParseBar("1d")
	if got := bar1d.Floor(mustUTC("2026-10-21T15:30:00Z")); !got.Equal(mustUTC("2026-10-21T00:00:00Z")) {
		t.Errorf("1d.Floor = %s", got)
	}
	if !bar1d.Aligned(mustUTC("2026-10-21T00:00:00Z")) || bar1d.Aligned(mustUTC("2026-10-21T00:00:01Z")) {
		t.Errorf("1d.Aligned mismatch")
	}

	bar1w, _ := ParseBar("1w")
	// 2026-09-28 是周一
	if got := bar1w.Floor(mustUTC("2026-10-01T12:00:00Z")); !got.Equal(mustUTC("2026-09-28T00:00:00Z")) {
		t.Errorf("1w.Floor = %s; want 2026-09-28T00:00:00Z", got)
	}
	if !bar1w.Aligned(mustUTC("2026-09-28T00:00:00Z")) || bar1w.Aligned(mustUTC("2026-10-01T00:00:00Z")) {
		t.Errorf("1w.Aligned mismatch")
	}

	bar1mo, _ := ParseBar("1mo")
	if got := bar1mo.Floor(mustUTC("2026-03-15T12:00:00Z")); !got.Equal(mustUTC("2026-03-01T00:00:00Z")) {
		t.Errorf("1mo.Floor = %s", got)
	}
	if !bar1mo.Aligned(mustUTC("2026-03-01T00:00:00Z")) || bar1mo.Aligned(mustUTC("2026-03-02T00:00:00Z")) {
		t.Errorf("1mo.Aligned mismatch")
	}
	if got := bar1mo.End(mustUTC("2026-01-01T00:00:00Z")); !got.Equal(mustUTC("2026-02-01T00:00:00Z")) {
		t.Errorf("1mo.End = %s", got)
	}

	bar30s, _ := ParseBar("30s")
	if got := bar30s.Floor(mustUTC("1969-12-31T23:59:59Z")); !got.Equal(mustUTC("1969-12-31T23:59:30Z")) {
		t.Errorf("30s.Floor(pre-epoch) = %s", got)
	}

	// 零值或手动构造的非法 Bar 不 panic、Aligned 永不为真
	for _, bad := range []Bar{
		{},
		{Base: Day1, Offset: 15 * time.Minute},
		{Base: Hour1, Offset: -5 * time.Minute},
		{Base: Hour1, Offset: 60 * time.Minute},
		{Base: Hour1, Offset: 30 * time.Second},
		{Base: Week1, Offset: time.Hour},
		{Base: Month1, Offset: time.Hour},
	} {
		if !bad.Floor(mustUTC("2026-10-21T00:00:00Z")).IsZero() {
			t.Errorf("invalid Bar %+v Floor should be zero", bad)
		}
		if bad.Aligned(time.Time{}) || bad.Aligned(mustUTC("2026-10-21T00:00:00Z")) {
			t.Errorf("invalid Bar %+v Aligned should be false", bad)
		}
	}
}
