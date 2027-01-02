package markets

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/stretchr/testify/require"
)

var shanghai = time.FixedZone("CST", 8*3600)

func cst(day, clock string) time.Time {
	parsed, err := time.ParseInLocation("2006-01-02 15:04", day+" "+clock, shanghai)
	if err != nil {
		panic(err)
	}
	return parsed.UTC()
}

func TestTradingBarStockCN5mFollowsSessions(t *testing.T) {
	cases := []struct {
		at   time.Time
		want bool
		note string
	}{
		{cst("2026-10-12", "09:25"), false, "开盘集合竞价不是桶"},
		{cst("2026-10-12", "09:30"), true, "开盘第一根"},
		{cst("2026-10-12", "09:32"), false, "不是 5m 桶起点"},
		{cst("2026-10-12", "11:25"), true, "上午最后一根"},
		{cst("2026-10-12", "11:30"), false, "午休"},
		{cst("2026-10-12", "12:55"), false, "13:00 触发对应的 12:55 不是交易桶"},
		{cst("2026-10-12", "13:00"), true, "下午第一根"},
		{cst("2026-10-12", "14:55"), true, "收盘前最后一根"},
		{cst("2026-10-12", "15:00"), false, "收盘后"},
		{cst("2026-10-11", "10:00"), false, "周日"},
		{cst("2026-10-01", "10:00"), false, "国庆休市"},
	}
	for _, tc := range cases {
		got, err := TradingBar("stockcn", "5m", tc.at)
		require.NoError(t, err, tc.note)
		require.Equal(t, tc.want, got, tc.note)
	}
}

func TestTradingBarStockCN1mAndCrypto(t *testing.T) {
	for at, want := range map[time.Time]bool{
		cst("2026-10-12", "09:30"): true, cst("2026-10-12", "11:29"): true, cst("2026-10-12", "11:30"): false,
		cst("2026-10-12", "13:00"): true, cst("2026-10-12", "14:59"): true, cst("2026-10-12", "15:00"): false,
	} {
		got, err := TradingBar("stockcn", "1m", at)
		require.NoError(t, err)
		require.Equal(t, want, got, at)
	}
	// 连续交易的市场每根都是交易桶。
	got, err := TradingBar("crypto", "5m", cst("2026-10-11", "12:55"))
	require.NoError(t, err)
	require.True(t, got)
}

// 未登记的市场一律报错，不当成连续交易。
func TestUnknownMarketIsAnError(t *testing.T) {
	at := cst("2026-10-11", "12:55")
	_, err := TradingBar("unknown", "5m", at)
	require.ErrorIs(t, err, barclock.ErrUnknownMarket)
	_, err = Clock("unknown", "5m")
	require.ErrorIs(t, err, barclock.ErrUnknownMarket)
	_, err = Location("unknown")
	require.ErrorIs(t, err, barclock.ErrUnknownMarket)
	require.ErrorIs(t, CheckCalendarHorizon("unknown", at, 14), barclock.ErrUnknownMarket)
	_, err = ConfigFor("unknown")
	require.ErrorIs(t, err, ErrUnknownMarket)
	_, err = RulesFor("unknown")
	require.ErrorIs(t, err, ErrUnknownMarket)
}

// 现有两个市场的参数：允许迟到时间与序列标签是线上行为，不能变。
func TestMarketConfigs(t *testing.T) {
	require.Equal(t, []string{"crypto", "stockcn", "stockhk", "stockus"}, IDs())

	crypto, err := ConfigFor("crypto")
	require.NoError(t, err)
	require.Equal(t, 15, crypto.AllowedLatenessSeconds)
	require.Empty(t, crypto.SeriesTag, "crypto 的序列标签按数据源生成")
	require.Empty(t, crypto.Currency)
	require.False(t, crypto.RealtimeBatchNoCap)
	require.Equal(t, "binance", crypto.EgressProbe)
	require.Equal(t, SubjectEgressProxy, crypto.SubjectEgress)
	require.Equal(t, &SubjectSync{Sources: []string{"binance"}, InstrumentType: "spot", Cron: "10 8 * * *", Timezone: "Asia/Shanghai"}, crypto.SubjectSync)

	stockcn, err := ConfigFor(" StockCN ")
	require.NoError(t, err)
	require.Equal(t, 90, stockcn.AllowedLatenessSeconds)
	require.Equal(t, "default", stockcn.SeriesTag)
	require.Equal(t, "cny", stockcn.AmountUnit())
	require.True(t, stockcn.RealtimeBatchNoCap)
	require.Equal(t, EgressProbePublicIP, stockcn.EgressProbe)
	require.Equal(t, SubjectEgressDirect, stockcn.SubjectEgress)
	require.Equal(t, &SubjectSync{Sources: []string{"eastmoney"}, InstrumentType: "equity", Cron: "10 8 * * *", Timezone: "Asia/Shanghai"}, stockcn.SubjectSync)

	stockhk, err := ConfigFor("stockhk")
	require.NoError(t, err)
	require.Equal(t, EgressProbePublicIP, stockhk.EgressProbe, "港股与 A 股共用南京出口，探测方式相同")
}

func TestParseConfigRejectsIncompleteFiles(t *testing.T) {
	for name, raw := range map[string]string{
		"市场不符":     "market_id: other\ningest: scf\nallowed_lateness_seconds: 60\nsubject_egress: direct\n",
		"缺允许迟到时间":  "market_id: demo\ningest: scf\nsubject_egress: direct\n",
		"缺出口方式":    "market_id: demo\ningest: scf\nallowed_lateness_seconds: 60\n",
		"缺采集方式":    "market_id: demo\nallowed_lateness_seconds: 60\nsubject_egress: direct\n",
		"采集方式取值不对": "market_id: demo\ningest: pull\nallowed_lateness_seconds: 60\nsubject_egress: direct\n",
		"未知字段":     "market_id: demo\ningest: scf\nallowed_lateness_seconds: 60\nsubject_egress: direct\ntimezone: UTC\n",
		"标的同步没有来源": "market_id: demo\ningest: scf\nallowed_lateness_seconds: 60\nsubject_egress: direct\nsubject_sync: {cron: \"0 8 * * *\"}\n",
	} {
		_, err := parseConfig("demo", []byte(raw))
		require.Error(t, err, name)
	}
	// subject_sync、scf_plan 都可以不写。
	config, err := parseConfig("demo", []byte("market_id: demo\ningest: scf\nallowed_lateness_seconds: 60\nsubject_egress: direct\n"))
	require.NoError(t, err)
	require.Nil(t, config.SubjectSync)
	require.True(t, config.SCFPlan.IsZero())
}

func TestTradingBarReportsCalendarCoverageErrors(t *testing.T) {
	_, err := TradingBar("stockcn", "5m", cst("2028-01-05", "10:00"))
	require.Error(t, err, "超出覆盖期必须报错，不能当作非交易")
}

func TestCheckCalendarHorizon(t *testing.T) {
	// 内嵌日历覆盖到 2027-12-31。
	require.NoError(t, CheckCalendarHorizon("stockcn", cst("2026-11-04", "10:00"), 14))
	require.ErrorIs(t, CheckCalendarHorizon("stockcn", cst("2027-11-04", "10:00"), 60), ErrCalendarExpiringSoon)
	require.ErrorIs(t, CheckCalendarHorizon("stockcn", cst("2027-12-31", "14:59"), 14), ErrCalendarExpiringSoon)
	require.ErrorIs(t, CheckCalendarHorizon("stockcn", cst("2028-01-01", "00:00"), 14), ErrCalendarExpired)
	require.NoError(t, CheckCalendarHorizon("crypto", cst("2030-01-01", "00:00"), 14), "连续交易的市场没有日历")
}

// 日线的桶键是交易日期的 UTC 零点：只有交易日才有桶，上海零点（前一日 16:00 UTC）不是桶键。
func TestTradingBarStockCN1dUsesDateKeys(t *testing.T) {
	day := func(month time.Month, d int) time.Time { return time.Date(2026, month, d, 0, 0, 0, 0, time.UTC) }
	cases := []struct {
		at   time.Time
		want bool
		note string
	}{
		{day(10, 12), true, "周一"},
		{day(10, 8), true, "国庆后第一个交易日"},
		{day(10, 7), false, "国庆休市最后一天"},
		{day(10, 10), false, "周六"},
		{day(10, 11), false, "周日"},
		{day(10, 1), false, "国庆休市"},
		{day(10, 12).Add(-8 * time.Hour), false, "上海零点不是日线的键"},
		{cst("2026-10-12", "09:30"), false, "开盘时刻不是日线的键"},
	}
	for _, tc := range cases {
		got, err := TradingBar("stockcn", "1d", tc.at)
		require.NoError(t, err, tc.note)
		require.Equal(t, tc.want, got, tc.note)
	}
}

// 交易时段日内频率的 AlignUp/AlignDown/LastBarCloseBefore/SessionIntradayBars 边界测试：
// 覆盖开盘前、日历首日（valid_from）开盘前、交易时段内、午休、收盘后、周末、国庆长假、跨年、港股半日市与美股夏冬令时切换。
func TestSessionIntradayAlignAndBounds(t *testing.T) {
	// 1. AlignUp 边界（含日历首日 valid_from 开盘前正向定位，不触发 ErrOutOfCoverage 回退）。
	alignUpCases := []struct {
		name   string
		market string
		freq   marketdata.Frequency
		at     time.Time
		want   time.Time
	}{
		{"A股1h开盘前", "stockcn", marketdata.FrequencyHour, cst("2026-10-12", "09:15"), cst("2026-10-12", "09:30")},
		{"A股1h桶起点本身", "stockcn", marketdata.FrequencyHour, cst("2026-10-12", "09:30"), cst("2026-10-12", "09:30")},
		{"A股1h桶内推到下一根", "stockcn", marketdata.FrequencyHour, cst("2026-10-12", "09:31"), cst("2026-10-12", "10:30")},
		{"A股1h午休推到13:00", "stockcn", marketdata.FrequencyHour, cst("2026-10-12", "12:00"), cst("2026-10-12", "13:00")},
		{"A股1h收盘后推到次日09:30", "stockcn", marketdata.FrequencyHour, cst("2026-10-12", "15:05"), cst("2026-10-13", "09:30")},
		{"A股1h国庆长假推到节后首日", "stockcn", marketdata.FrequencyHour, cst("2026-10-01", "10:00"), cst("2026-10-08", "09:30")},
		{"A股1h跨年周末推到2027首交易日", "stockcn", marketdata.FrequencyHour, cst("2026-12-31", "15:05"), cst("2027-01-04", "09:30")},
		{"美股5m日历首日valid_from开盘前正向命中", "stockus", marketdata.Frequency5Min, time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC), time.Date(2026, 1, 2, 14, 30, 0, 0, time.UTC)},
		{"港股5m日历首日valid_from开盘前正向命中", "stockhk", marketdata.Frequency5Min, time.Date(2026, 1, 2, 1, 0, 0, 0, time.UTC), time.Date(2026, 1, 2, 1, 30, 0, 0, time.UTC)},
		{"港股5m圣诞前夕半日市下午休市推到节后", "stockhk", marketdata.Frequency5Min, cst("2026-12-24", "12:05"), cst("2026-12-28", "09:30")},
		{"美股5m冬令时切换后开盘14:30Z", "stockus", marketdata.Frequency5Min, time.Date(2026, 11, 2, 14, 0, 0, 0, time.UTC), time.Date(2026, 11, 2, 14, 30, 0, 0, time.UTC)},
		{"美股5m夏令时切换后开盘13:30Z", "stockus", marketdata.Frequency5Min, time.Date(2026, 3, 9, 13, 0, 0, 0, time.UTC), time.Date(2026, 3, 9, 13, 30, 0, 0, time.UTC)},
	}
	for _, tc := range alignUpCases {
		require.Equal(t, tc.want, AlignUp(tc.market, tc.freq, tc.at), tc.name)
	}

	// 2. AlignDown 边界：桶内取桶起点；午休/收盘后/周末取 max(最近收盘时刻, UTC向下截断)。
	require.Equal(t, cst("2026-10-12", "09:30"), AlignDown("stockcn", marketdata.FrequencyHour, cst("2026-10-12", "10:15")))
	require.Equal(t, cst("2026-10-12", "11:30"), AlignDown("stockcn", marketdata.FrequencyHour, cst("2026-10-12", "11:45")), "刚午休时覆盖上午最后一根 10:30-11:30")
	require.Equal(t, cst("2026-10-12", "12:00"), AlignDown("stockcn", marketdata.FrequencyHour, cst("2026-10-12", "12:30")), "午休后半段水位平滑推进到 UTC 整点")
	require.Equal(t, cst("2026-10-12", "15:00"), AlignDown("stockcn", marketdata.FrequencyHour, cst("2026-10-12", "15:10")), "收盘后覆盖最后一根 14:00-15:00")

	// 3. LastBarCloseBefore 边界：开盘前返回前一交易日收盘 15:00；午休后返回上午收盘 11:30；桶内返回该桶收盘。
	prevClose, ok := LastBarCloseBefore("stockcn", marketdata.FrequencyHour, cst("2026-10-12", "09:30"))
	require.True(t, ok)
	require.Equal(t, cst("2026-10-09", "15:00"), prevClose, "周一开盘前上一根是周五 14:00-15:00")

	morningClose, ok := LastBarCloseBefore("stockcn", marketdata.FrequencyHour, cst("2026-10-12", "13:00"))
	require.True(t, ok)
	require.Equal(t, cst("2026-10-12", "11:30"), morningClose)

	inBarClose, ok := LastBarCloseBefore("stockcn", marketdata.FrequencyHour, cst("2026-10-12", "10:00"))
	require.True(t, ok)
	require.Equal(t, cst("2026-10-12", "10:30"), inBarClose)

	_, ok = LastBarCloseBefore("crypto", marketdata.FrequencyHour, cst("2026-10-12", "10:00"))
	require.False(t, ok, "连续交易市场不走交易时段分支")

	// 4. SessionIntradayBars 跨港股半日市（2026-12-24 只有上午 09:30-12:00 共 30 根 5m）。
	hkClock, ok, err := SessionIntradayClock("stockhk", marketdata.Frequency5Min)
	require.NoError(t, err)
	require.True(t, ok)
	halfDayBars, err := SessionIntradayBars(hkClock, time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 25, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Len(t, halfDayBars, 30)
}

// 局部按市场覆盖（如极速体验 MOOX_MARKET_CONFIG_DIR 仅含 stockus/ 子目录）时，
// 未创建子目录的市场（如 stockcn、stockhk、crypto）静默回退内置文件，不记入 missingOverrides 刷 WARN；
// 仅当覆盖目录下存在该市场的子目录却缺少对应文件时记录一次提示。
func TestReadFilePartialMarketOverrideSuppressesSpuriousWarnings(t *testing.T) {
	overrideDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(overrideDir, "stockus"), 0o755))
	customRoute := []byte("market_id: stockus\ninstrument_type: equity\nklines: []\n")
	require.NoError(t, os.WriteFile(filepath.Join(overrideDir, "stockus", "route.yaml"), customRoute, 0o600))
	t.Setenv(ConfigDirEnv, overrideDir)

	// 1. 已覆盖的 stockus/route.yaml 命中覆盖文件。
	gotRoute, err := ReadFile("stockus", "route.yaml")
	require.NoError(t, err)
	require.Equal(t, customRoute, gotRoute)

	// 2. 未创建子目录的 stockcn 回退内置文件，且不记 missingOverrides。
	cnOverridePath := filepath.Join(overrideDir, "stockcn", "route.yaml")
	cnRaw, err := ReadFile("stockcn", "route.yaml")
	require.NoError(t, err)
	require.NotEmpty(t, cnRaw)
	_, warnedCN := missingOverrides.Load(cnOverridePath)
	require.False(t, warnedCN, "局部按市场覆盖时未创建子目录的市场不应触发缺失警告")

	// 3. 已创建 stockus/ 子目录但缺少 sources/cnbc.yaml 时回退内置文件，并记录一次 missingOverrides。
	usMissingSource := filepath.Join(overrideDir, "stockus", "sources", "cnbc.yaml")
	usSourceRaw, err := ReadFile("stockus", "sources/cnbc.yaml")
	require.NoError(t, err)
	require.NotEmpty(t, usSourceRaw)
	_, warnedUS := missingOverrides.Load(usMissingSource)
	require.True(t, warnedUS, "已创建市场覆盖子目录却缺少预期文件时应记录一次警告")
}
