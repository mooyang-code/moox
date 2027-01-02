package tdxkline

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	_ "github.com/mooyang-code/moox/modules/collector/internal/markets/stockcn"
	tdxwire "github.com/mooyang-code/moox/modules/collector/internal/tdx"
	"github.com/mooyang-code/moox/packages/barclock"
	"github.com/stretchr/testify/require"
)

var testShanghai = time.FixedZone("Asia/Shanghai", 8*3600)

func cstTime(day, clock string) time.Time {
	parsed, err := time.ParseInLocation("2006-01-02 15:04", day+" "+clock, testShanghai)
	if err != nil {
		panic(err)
	}
	return parsed
}

type simulatedTDXServer struct {
	bars     []tdxwire.Bar
	requests [][2]int
	dials    int
	reuse    bool
	onFetch  func(callIndex int, offset, count int) error
}

func newSimulated5mServer(t *testing.T, from, to time.Time, suspended func(barStartCST time.Time) bool) *simulatedTDXServer {
	t.Helper()
	clock, err := markets.Clock("stockcn", "5m")
	require.NoError(t, err)
	buckets, err := clock.Between(from.UTC(), to.UTC(), 50000)
	require.NoError(t, err)
	s := &simulatedTDXServer{}
	for i, b := range buckets {
		if suspended != nil && suspended(b.Start.In(testShanghai)) {
			continue
		}
		price := 20 + float64(i%100)*0.1
		s.bars = append(s.bars, tdxwire.Bar{
			Time:   b.End.In(testShanghai),
			Open:   price,
			High:   price + 0.5,
			Low:    price - 0.5,
			Close:  price + 0.2,
			Volume: 1000,
			Amount: price * 1000,
		})
	}
	return s
}

func (s *simulatedTDXServer) source(t *testing.T, now time.Time, pageSize int) Source {
	t.Helper()
	clock, err := markets.Clock("stockcn", "5m")
	require.NoError(t, err)
	loc, err := markets.Location("stockcn")
	require.NoError(t, err)
	connected := false
	return Source{
		Symbol:   "sh600519",
		Ordinals: clock,
		PageSize: pageSize,
		FetchPage: func(ctx context.Context, offset, count int) ([]tdxwire.Bar, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			s.requests = append(s.requests, [2]int{offset, count})
			if !s.reuse || !connected {
				s.dials++
				connected = true
			}
			if s.onFetch != nil {
				if hookErr := s.onFetch(len(s.requests), offset, count); hookErr != nil {
					return nil, hookErr
				}
			}
			end := len(s.bars) - offset
			if end <= 0 {
				return nil, nil
			}
			return append([]tdxwire.Bar(nil), s.bars[max(end-count, 0):end]...), nil
		},
		Normalize: func(bars []tdxwire.Bar) ([]marketdata.NormalizedKline, error) {
			return normalize5mForTest(clock, loc, bars, now.UTC())
		},
	}
}

func normalize5mForTest(clock barclock.Clock, loc *time.Location, bars []tdxwire.Bar, nowUTC time.Time) ([]marketdata.NormalizedKline, error) {
	out := make([]marketdata.NormalizedKline, 0, len(bars))
	for _, bar := range bars {
		start, err := IntradayBarStart(clock, loc, bar.Time)
		if err != nil {
			return nil, err
		}
		end := start.Add(5 * time.Minute)
		if end.After(nowUTC) {
			continue
		}
		out = append(out, marketdata.NormalizedKline{
			SubjectID:         "600519.XSHG",
			ProviderID:        "tdx",
			SourceID:          "normal_7709",
			ProviderSymbol:    "sh600519",
			Frequency:         "5m",
			BarStart:          start,
			BarEnd:            end,
			Open:              bar.Open,
			High:              bar.High,
			Low:               bar.Low,
			Close:             bar.Close,
			Volume:            bar.Volume,
			Amount:            bar.Amount,
			ProviderTimestamp: bar.Time.UTC(),
			FetchedAt:         nowUTC,
			RequestID:         "test",
		})
	}
	return out, nil
}

// 多段分散长停牌样本：
//  1. 证明前 1 + maxWindowShiftRetries（共 4 次）线性窗口平移请求因多段停牌非线性偏离在目标区间两侧过冲震荡，均未能覆盖目标区间；
//  2. 证明接入有界二分寻页兜底后，二分探针次数严格 <= 5 次，单次 Fetch 总请求数与总建连数严格 <= 9 次（复用连接时建连数为 1），
//     精确命中并完整返回目标窗口全部 48 根 5m K 线（同时覆盖常规单页 800、小页 80 多步二分与跨页目标窗口）。
func TestFetchMultiSegmentSuspensionsConvergesViaBoundedBinarySearch(t *testing.T) {
	now := cstTime("2026-12-03", "16:00")
	// 4 段不等长分散长停牌：
	// 段 1: 2026-02-09 ~ 2026-03-04
	// 段 2: 2026-04-20 ~ 2026-05-22
	// 段 3: 2026-07-06 ~ 2026-08-21
	// 段 4: 2026-09-21 ~ 2026-11-13
	isSuspended := func(ts time.Time) bool {
		day := ts.Format(time.DateOnly)
		return (day >= "2026-02-09" && day <= "2026-03-04") ||
			(day >= "2026-04-20" && day <= "2026-05-22") ||
			(day >= "2026-07-06" && day <= "2026-08-21") ||
			(day >= "2026-09-21" && day <= "2026-11-13")
	}

	// 默认单日目标区间取第 2 段与第 3 段停牌之间的 2026-06-15 全天（48 根 5m）。
	dayStart := cstTime("2026-06-15", "09:30").UTC()
	dayEnd := cstTime("2026-06-16", "00:00").UTC()
	// 跨页补采分块目标区间取 2026-05-25 ~ 2026-06-19（20 个交易日共 960 根 5m，跨 2 个 800 根标准页）。
	chunkStart := cstTime("2026-05-25", "09:30").UTC()
	chunkEnd := cstTime("2026-06-20", "00:00").UTC()

	clock, err := markets.Clock("stockcn", "5m")
	require.NoError(t, err)
	chunkBuckets, err := clock.Between(chunkStart, chunkEnd, 5000)
	require.NoError(t, err)
	require.Greater(t, len(chunkBuckets), 800, "跨页分块样本必须超过单页 800 根上限")

	for _, tc := range []struct {
		name      string
		pageSize  int
		reuse     bool
		start     time.Time
		end       time.Time
		wantCount int
		lastStart time.Time
	}{
		{name: "A股常规页800_每页独立建连", pageSize: 800, reuse: false, start: dayStart, end: dayEnd, wantCount: 48, lastStart: cstTime("2026-06-15", "14:55").UTC()},
		{name: "小页80_多步二分独立建连", pageSize: 80, reuse: false, start: dayStart, end: dayEnd, wantCount: 48, lastStart: cstTime("2026-06-15", "14:55").UTC()},
		{name: "A股跨两页补采分块_页800取20日", pageSize: 800, reuse: false, start: chunkStart, end: chunkEnd, wantCount: len(chunkBuckets), lastStart: chunkBuckets[len(chunkBuckets)-1].Start},
		{name: "港股模式_复用单连接", pageSize: 700, reuse: true, start: dayStart, end: dayEnd, wantCount: 48, lastStart: cstTime("2026-06-15", "14:55").UTC()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newSimulated5mServer(t, cstTime("2026-01-05", "09:30"), now, isSuspended)
			server.reuse = tc.reuse
			src := server.source(t, now, tc.pageSize)
			req := marketdata.KlineRequest{
				SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG",
				Frequency: "5m", Limit: tc.wantCount, StartTime: tc.start, EndTime: tc.end, RequestID: tc.name,
			}

			rows, err := Fetch(context.Background(), req, now.UTC(), src)
			require.NoError(t, err)

			// 校验搜索过程无重复同偏移整页请求，且总请求数与总建连数严格 <= 9。
			seenReq := make(map[[2]int]bool, len(server.requests))
			for _, reqPair := range server.requests {
				require.False(t, seenReq[reqPair], "不应重复发出相同 (offset, count) 请求：%v", server.requests)
				seenReq[reqPair] = true
			}
			if tc.pageSize <= 80 {
				require.Greater(t, len(server.requests), 1+maxWindowShiftRetries, "小页多段停牌样本应触发有界二分兜底：%v", server.requests)
			}

			require.LessOrEqual(t, len(server.requests), maxTotalPageRequests, "单次 Fetch 总请求次数必须严格 <= 9：%v", server.requests)
			require.LessOrEqual(t, server.dials, maxTotalPageRequests, "单次 Fetch 总建连次数必须严格 <= 9")
			if tc.reuse {
				require.Equal(t, 1, server.dials, "复用连接模式下仅建连 1 次")
			}

			// 核对目标区间内全部 5m K 线一根不缺且首尾精确对齐。
			var gotInRange []marketdata.NormalizedKline
			for _, row := range rows {
				if !row.BarStart.Before(tc.start) && row.BarStart.Before(tc.end) {
					gotInRange = append(gotInRange, row)
				}
			}
			require.Len(t, gotInRange, tc.wantCount)
			require.Equal(t, tc.start, gotInRange[0].BarStart)
			require.Equal(t, tc.lastStart, gotInRange[len(gotInRange)-1].BarStart)
		})
	}
}

// 严格区分错误语义：
//  1. 整段请求区间早于服务端最早可用历史（如新股上市前分块，无论远近跨度）统一返回 ErrNoClosedBar（供补采两次确认后收敛为行情源缺失），
//     绝不能近端报 ErrNoClosedBar、远端报 ErrHistoryCoverage 导致历史补齐反复失败；
//  2. 请求区间跨越服务端最早可用历史起点（前半段缺失、后半段有数据）必须返回 ErrHistoryCoverage（拒绝写半段），
//     且总请求/建连次数严格 <= 9。
func TestFetchPreIPOAndAcrossEarliestBoundaryErrorSemantics(t *testing.T) {
	now := cstTime("2026-12-03", "16:00")
	// 服务端仅保留了 2026-09-01 起的历史（模拟 2026-09-01 上市的新股或服务端最早历史）。
	server := newSimulated5mServer(t, cstTime("2026-09-01", "09:30"), now, nil)

	// 1a. 2026-09-01 上市股票请求远端上市前 2026-01-12 全天（超出 9 页全拉范围，经有界二分探明 reachedOldest 且区间内无根）：
	//     统一返回 ErrNoClosedBar。
	src1 := server.source(t, now, 800)
	_, err := Fetch(context.Background(), marketdata.KlineRequest{
		SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG",
		Frequency: "5m", Limit: 48,
		StartTime: cstTime("2026-01-12", "09:30").UTC(),
		EndTime:   cstTime("2026-01-13", "00:00").UTC(),
		RequestID: "before-earliest-far",
	}, now.UTC(), src1)
	require.ErrorIs(t, err, marketdata.ErrNoClosedBar)
	require.NotErrorIs(t, err, marketdata.ErrHistoryCoverage)
	require.LessOrEqual(t, len(server.requests), maxTotalPageRequests)
	require.LessOrEqual(t, server.dials, maxTotalPageRequests)

	// 1b. 2026-12-01 刚上市的新股（仅 144 根），无论补采远端（01-12/02-09/05-11）还是近端（06-08/08-10）上市前分块，
	//     均一致返回 ErrNoClosedBar。
	ipoServer := newSimulated5mServer(t, cstTime("2026-12-01", "09:30"), now, nil)
	for _, day := range []string{"2026-01-12", "2026-02-09", "2026-05-11", "2026-06-08", "2026-08-10"} {
		ipoServer.requests, ipoServer.dials = nil, 0
		_, ipoErr := Fetch(context.Background(), marketdata.KlineRequest{
			SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG",
			Frequency: "5m", Limit: 48,
			StartTime: cstTime(day, "09:30").UTC(),
			EndTime:   cstTime(day, "15:00").UTC(),
			RequestID: "ipo-pre-" + day,
		}, now.UTC(), ipoServer.source(t, now, 800))
		require.ErrorIs(t, ipoErr, marketdata.ErrNoClosedBar, "上市前分块 %s 必须一致报 ErrNoClosedBar", day)
		require.LessOrEqual(t, len(ipoServer.requests), maxTotalPageRequests)
	}

	// 2. 请求区间跨越服务端最早可用历史起点（2026-08-31 ~ 2026-09-02，起点 08-31 早于 09-01，区间内已有 09-01/09-02 数据）：
	//    必须返回 ErrHistoryCoverage 拒绝写入半段。
	server.requests, server.dials = nil, 0
	src2 := server.source(t, now, 800)
	_, err = Fetch(context.Background(), marketdata.KlineRequest{
		SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG",
		Frequency: "5m", Limit: 96,
		StartTime: cstTime("2026-08-31", "09:30").UTC(),
		EndTime:   cstTime("2026-09-03", "00:00").UTC(),
		RequestID: "across-earliest-boundary",
	}, now.UTC(), src2)
	require.ErrorIs(t, err, marketdata.ErrHistoryCoverage)
	require.NotErrorIs(t, err, marketdata.ErrNoClosedBar)
	require.LessOrEqual(t, server.dials, maxTotalPageRequests)
}

// 严格区分错误语义：最新一根尚未收盘 / 请求未来时段必须返回 ErrNoClosedBar（绝不能误返回 ErrHistoryCoverage）。
func TestFetchUnclosedOrFutureTargetReturnsNoClosedBar(t *testing.T) {
	// 盘中 10:02：10:00~10:05 这一根正在形成、尚未收盘。
	now := cstTime("2026-11-04", "10:02")
	server := newSimulated5mServer(t, cstTime("2026-11-02", "09:30"), cstTime("2026-11-04", "10:05"), nil)

	cases := []struct {
		name  string
		start time.Time
		end   time.Time
	}{
		{name: "盘中正在形成的当前根", start: cstTime("2026-11-04", "10:00").UTC(), end: cstTime("2026-11-04", "10:05").UTC()},
		{name: "当天未来交易时段", start: cstTime("2026-11-04", "13:00").UTC(), end: cstTime("2026-11-04", "13:05").UTC()},
		{name: "未来交易日", start: cstTime("2026-11-05", "09:30").UTC(), end: cstTime("2026-11-05", "09:35").UTC()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server.requests, server.dials = nil, 0
			src := server.source(t, now, 800)
			_, err := Fetch(context.Background(), marketdata.KlineRequest{
				SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG",
				Frequency: "5m", Limit: 1, StartTime: tc.start, EndTime: tc.end, RequestID: tc.name,
			}, now.UTC(), src)
			require.ErrorIs(t, err, marketdata.ErrNoClosedBar)
			require.NotErrorIs(t, err, marketdata.ErrHistoryCoverage, "未收盘或未来时段不得混淆为 ErrHistoryCoverage")
		})
	}

	// 刚过 10:05:01 收盘时刻，但服务端最新一根仍停留在 09:55~10:00（10:00 那根尚未生成）：同样返回 ErrNoClosedBar。
	lagNow := cstTime("2026-11-04", "10:05").Add(time.Second)
	lagServer := newSimulated5mServer(t, cstTime("2026-11-03", "09:30"), cstTime("2026-11-04", "10:00"), nil)
	_, lagErr := Fetch(context.Background(), marketdata.KlineRequest{
		SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG",
		Frequency: "5m", Limit: 1,
		StartTime: cstTime("2026-11-04", "10:00").UTC(),
		EndTime:   cstTime("2026-11-04", "10:05").UTC(),
		RequestID: "server-lagging-latest",
	}, lagNow.UTC(), lagServer.source(t, lagNow, 800))
	require.ErrorIs(t, lagErr, marketdata.ErrNoClosedBar)
	require.NotErrorIs(t, lagErr, marketdata.ErrHistoryCoverage)
}

// 验证二分寻页途中触发 ctx 超时 / 取消时立即提前中止，原样返回 ctx.Err()，不再继续后续探针。
func TestFetchAbortsImmediatelyOnContextTimeoutDuringBinarySearch(t *testing.T) {
	now := cstTime("2026-12-03", "16:00")
	isSuspended := func(ts time.Time) bool {
		day := ts.Format(time.DateOnly)
		return (day >= "2026-02-09" && day <= "2026-03-04") ||
			(day >= "2026-04-20" && day <= "2026-05-22") ||
			(day >= "2026-07-06" && day <= "2026-08-21") ||
			(day >= "2026-09-21" && day <= "2026-11-13")
	}

	t.Run("deadline_exceeded", func(t *testing.T) {
		server := newSimulated5mServer(t, cstTime("2026-01-05", "09:30"), now, isSuspended)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		// 在进入第 1 次二分探针（即第 5 次 FetchPage 调用）时等待超时到期。
		server.onFetch = func(callIndex int, _, _ int) error {
			if callIndex == 5 {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}
		src := server.source(t, now, 80)
		_, err := Fetch(ctx, marketdata.KlineRequest{
			SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG",
			Frequency: "5m", Limit: 48,
			StartTime: cstTime("2026-06-15", "09:30").UTC(),
			EndTime:   cstTime("2026-06-16", "00:00").UTC(),
			RequestID: "ctx-deadline",
		}, now.UTC(), src)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 5, len(server.requests), "超时后必须立即中止，不得继续后续二分探针")
		require.Equal(t, 5, server.dials)
	})

	t.Run("canceled_before_next_probe", func(t *testing.T) {
		server := newSimulated5mServer(t, cstTime("2026-01-05", "09:30"), now, isSuspended)
		ctx, cancel := context.WithCancel(context.Background())
		// 第 5 次调用返回后立即取消，验证下一步二分探针发包前立即感知 ctx.Err() 中止。
		server.onFetch = func(callIndex int, _, _ int) error {
			if callIndex == 5 {
				cancel()
			}
			return nil
		}
		src := server.source(t, now, 80)
		_, err := Fetch(ctx, marketdata.KlineRequest{
			SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG",
			Frequency: "5m", Limit: 48,
			StartTime: cstTime("2026-06-15", "09:30").UTC(),
			EndTime:   cstTime("2026-06-16", "00:00").UTC(),
			RequestID: "ctx-canceled",
		}, now.UTC(), src)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 5, len(server.requests), "取消后下一轮探针不得再发出请求")
		require.Equal(t, 5, server.dials)
	})
}

// 回归单测 [P1-2] & [P2-3]：
//  1. 跨多页目标窗口在首轮取空、attempt=1 回探 probeOffset=0（最新 800 根仍远晚于目标右端）时，不会误从 olderOffset=800 连拉多页近端无关历史，
//     而是通过有界二分精准收敛，且总请求数严格 <= 9；
//  2. 跨多页目标窗口遇到服务端最早历史截断或单次请求跨度超过 9 页上限时，动态预算守卫确保总请求数严格 <= 9。
func TestFetchMultiPageProbeAtZeroAndDynamicBudgetNeverExceedNineRequests(t *testing.T) {
	now := cstTime("2026-12-03", "16:00")
	clock, err := markets.Clock("stockcn", "5m")
	require.NoError(t, err)

	// 场景 1：远端 20 个交易日（960 根 > 800 单页）跨页目标区间 2026-01-12 ~ 2026-02-06，
	// 其后存在长达数月的多段停牌，使首轮 offset 超出服务端总根数返回空，attempt=1 在 probeOffset=0 探测最新 800 根。
	isHeavySuspended := func(ts time.Time) bool {
		day := ts.Format(time.DateOnly)
		return (day >= "2026-02-16" && day <= "2026-06-30") ||
			(day >= "2026-08-01" && day <= "2026-10-30")
	}
	farStart := cstTime("2026-01-12", "09:30").UTC()
	farEnd := cstTime("2026-02-07", "00:00").UTC()
	farBuckets, err := clock.Between(farStart, farEnd, 5000)
	require.NoError(t, err)
	require.Greater(t, len(farBuckets), 800)

	server1 := newSimulated5mServer(t, cstTime("2026-01-05", "09:30"), now, isHeavySuspended)
	rows, err := Fetch(context.Background(), marketdata.KlineRequest{
		SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG",
		Frequency: "5m", Limit: len(farBuckets), StartTime: farStart, EndTime: farEnd, RequestID: "multipage-probe-zero",
	}, now.UTC(), server1.source(t, now, 800))
	require.NoError(t, err)
	require.LessOrEqual(t, len(server1.requests), maxTotalPageRequests, "总页请求数必须严格 <= 9：%v", server1.requests)
	require.LessOrEqual(t, server1.dials, maxTotalPageRequests)
	var gotFar int
	for _, row := range rows {
		if !row.BarStart.Before(farStart) && row.BarStart.Before(farEnd) {
			gotFar++
		}
	}
	require.Equal(t, len(farBuckets), gotFar)

	// 场景 2：跨多页目标窗口跨越服务端最早历史边界（服务端最早仅到 2026-01-26，请求 2026-01-12 ~ 2026-02-06），总请求严格 <= 9 且报 ErrHistoryCoverage。
	server2 := newSimulated5mServer(t, cstTime("2026-01-26", "09:30"), now, isHeavySuspended)
	_, err = Fetch(context.Background(), marketdata.KlineRequest{
		SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG",
		Frequency: "5m", Limit: len(farBuckets), StartTime: farStart, EndTime: farEnd, RequestID: "multipage-truncated-history",
	}, now.UTC(), server2.source(t, now, 800))
	require.ErrorIs(t, err, marketdata.ErrHistoryCoverage)
	require.LessOrEqual(t, len(server2.requests), maxTotalPageRequests, "动态预算守卫下总请求数必须严格 <= 9：%v", server2.requests)

	// 场景 3：单次请求超大跨度（跨越 > 9 页）时首轮即受硬上限保护，仅探测 1 页返回 ErrHistoryCoverage（绝不连发十几页）。
	server3 := newSimulated5mServer(t, cstTime("2026-01-05", "09:30"), now, nil)
	_, err = Fetch(context.Background(), marketdata.KlineRequest{
		SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG",
		Frequency: "5m", Limit: 9000, StartTime: cstTime("2026-01-05", "09:30").UTC(), EndTime: now.UTC(), RequestID: "oversized-span",
	}, now.UTC(), server3.source(t, now, 800))
	require.ErrorIs(t, err, marketdata.ErrHistoryCoverage)
	require.LessOrEqual(t, len(server3.requests), maxTotalPageRequests)
	require.Equal(t, 1, len(server3.requests))
}

// 回归单测 [P1-4] & [P2-3]：
//  1. 1d 日线桶的 Bucket.Start 为 01:30Z、Bucket.Key 为 00:00Z，NormalizedKline.BarStart 为 00:00Z，
//     buildWindowPlan 统一使用 Bucket.Key 比较最早历史边界，精确对齐不发生 1.5 小时错位；
//  2. 请求未来任意区间（含未来午休或未来周末等无交易桶区间）统一优先返回 ErrNoClosedBar，不误报 ErrHistoryCoverage。
func TestFetchDailyUsesBucketKeyAndFutureStartAlwaysReturnsNoClosedBar(t *testing.T) {
	now := cstTime("2026-11-13", "16:00")
	dailyClock, err := markets.Clock("stockcn", "1d")
	require.NoError(t, err)
	dailyBuckets, err := dailyClock.Between(
		time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC),
		100,
	)
	require.NoError(t, err)
	require.NotEmpty(t, dailyBuckets)

	bars := make([]tdxwire.Bar, 0, len(dailyBuckets))
	for i, b := range dailyBuckets {
		p := 100 + float64(i)
		bars = append(bars, tdxwire.Bar{
			Time: b.End.In(testShanghai), Open: p, High: p + 1, Low: p - 1, Close: p + 0.5, Volume: 1000, Amount: 100000,
		})
	}

	makeDailySource := func(serverBars []tdxwire.Bar) Source {
		return Source{
			Symbol:   "sh600519",
			Ordinals: dailyClock,
			PageSize: 800,
			FetchPage: func(_ context.Context, offset, count int) ([]tdxwire.Bar, error) {
				end := len(serverBars) - offset
				if end <= 0 {
					return nil, nil
				}
				return append([]tdxwire.Bar(nil), serverBars[max(end-count, 0):end]...), nil
			},
			Normalize: func(raw []tdxwire.Bar) ([]marketdata.NormalizedKline, error) {
				out := make([]marketdata.NormalizedKline, 0, len(raw))
				for _, bar := range raw {
					dayKey := time.Date(bar.Time.In(testShanghai).Year(), bar.Time.In(testShanghai).Month(), bar.Time.In(testShanghai).Day(), 0, 0, 0, 0, time.UTC)
					out = append(out, marketdata.NormalizedKline{
						SubjectID: "600519.XSHG", ProviderID: "tdx", SourceID: "normal_7709", ProviderSymbol: "sh600519",
						Frequency: "1d", BarStart: dayKey, BarEnd: dayKey.Add(24 * time.Hour),
						Open: bar.Open, High: bar.High, Low: bar.Low, Close: bar.Close, Volume: bar.Volume, Amount: bar.Amount,
						ProviderTimestamp: bar.Time.UTC(), FetchedAt: now.UTC(), RequestID: "daily-key",
					})
				}
				return out, nil
			},
		}
	}

	// 服务端最早日线恰为 2026-11-10T00:00:00Z（reachedOldest=true）：请求起点 2026-11-10T00:00:00Z 正常通过。
	rows, err := Fetch(context.Background(), marketdata.KlineRequest{
		SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG",
		Frequency: "1d", Limit: 4,
		StartTime: time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC),
		EndTime:   time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC),
		RequestID: "daily-exact-oldest",
	}, now.UTC(), makeDailySource(bars))
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC), rows[0].BarStart)

	// 请求起点 2026-11-09T00:00:00Z 早于服务端最早日线 2026-11-10T00:00:00Z：准确报 ErrHistoryCoverage 且文案时间为 00:00:00Z。
	_, err = Fetch(context.Background(), marketdata.KlineRequest{
		SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG",
		Frequency: "1d", Limit: 5,
		StartTime: time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC),
		EndTime:   time.Date(2026, 11, 14, 0, 0, 0, 0, time.UTC),
		RequestID: "daily-before-oldest",
	}, now.UTC(), makeDailySource(bars))
	require.ErrorIs(t, err, marketdata.ErrHistoryCoverage)
	require.Contains(t, err.Error(), "2026-11-09T00:00:00Z")

	// 未来午休时段与未来周末（区间内无交易桶，但 StartTime > now）：均优先返回 ErrNoClosedBar。
	intradayServer := newSimulated5mServer(t, cstTime("2026-11-10", "09:30"), now, nil)
	for _, futureCase := range []struct {
		name  string
		start time.Time
		end   time.Time
	}{
		{name: "未来午休", start: cstTime("2026-11-16", "12:00").UTC(), end: cstTime("2026-11-16", "12:30").UTC()},
		{name: "未来周末", start: cstTime("2026-11-14", "10:00").UTC(), end: cstTime("2026-11-14", "11:00").UTC()},
	} {
		t.Run(futureCase.name, func(t *testing.T) {
			_, futureErr := Fetch(context.Background(), marketdata.KlineRequest{
				SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG",
				Frequency: "5m", Limit: 1, StartTime: futureCase.start, EndTime: futureCase.end, RequestID: futureCase.name,
			}, now.UTC(), intradayServer.source(t, now, 800))
			require.ErrorIs(t, futureErr, marketdata.ErrNoClosedBar)
			require.NotErrorIs(t, futureErr, marketdata.ErrHistoryCoverage)
		})
	}
}

// 回归单测 [P1-2]：2～6 段分散停牌（总计 400～2000+ 根缺口，含约 529 根 11 日窗口与 800/700/80 页大小）差分测试，
// 验证线性阶段不再跨出 [low, high] 来回震荡重复请求相同页，全部组合均精确取齐目标区间且总请求数严格 <= 9。
func TestFetchMultiSuspensionDifferentialZeroOscillation(t *testing.T) {
	now := cstTime("2026-12-03", "16:00")
	clock, err := markets.Clock("stockcn", "5m")
	require.NoError(t, err)

	type daySpan struct{ from, to string }
	patterns := []struct {
		name     string
		spans    []daySpan
		start    time.Time
		end      time.Time
		pageSize int
	}{
		{
			name: "2段停牌_约480根_11日529根窗",
			spans: []daySpan{
				{"2026-05-11", "2026-05-15"},
				{"2026-08-10", "2026-08-14"},
			},
			start:    cstTime("2026-03-02", "09:30").UTC(),
			end:      cstTime("2026-03-17", "00:00").UTC(),
			pageSize: 800,
		},
		{
			name: "3段停牌_约800根_11日529根窗",
			spans: []daySpan{
				{"2026-04-07", "2026-04-13"},
				{"2026-06-22", "2026-06-29"},
				{"2026-10-12", "2026-10-19"},
			},
			start:    cstTime("2026-03-09", "09:30").UTC(),
			end:      cstTime("2026-03-24", "00:00").UTC(),
			pageSize: 800,
		},
		{
			name: "5段停牌_约1100根_中间窗口",
			spans: []daySpan{
				{"2026-02-02", "2026-02-06"},
				{"2026-04-01", "2026-04-08"},
				{"2026-06-08", "2026-06-12"},
				{"2026-08-17", "2026-08-21"},
				{"2026-10-26", "2026-11-02"},
			},
			start:    cstTime("2026-04-20", "09:30").UTC(),
			end:      cstTime("2026-05-08", "00:00").UTC(),
			pageSize: 800,
		},
		{
			name: "6段停牌_含窗口内部分停牌_11日窗",
			spans: []daySpan{
				{"2026-02-09", "2026-02-13"},
				{"2026-03-16", "2026-03-20"},
				{"2026-05-06", "2026-05-07"},
				{"2026-07-01", "2026-07-08"},
				{"2026-09-07", "2026-09-14"},
				{"2026-11-09", "2026-11-16"},
			},
			start:    cstTime("2026-05-04", "09:30").UTC(),
			end:      cstTime("2026-05-20", "00:00").UTC(),
			pageSize: 700,
		},
		{
			name: "6段停牌_小页80_多步二分收敛",
			spans: []daySpan{
				{"2026-02-02", "2026-02-10"},
				{"2026-03-23", "2026-03-31"},
				{"2026-05-18", "2026-05-26"},
				{"2026-07-13", "2026-07-21"},
				{"2026-09-01", "2026-09-09"},
				{"2026-11-02", "2026-11-10"},
			},
			start:    cstTime("2026-06-15", "09:30").UTC(),
			end:      cstTime("2026-06-16", "00:00").UTC(),
			pageSize: 80,
		},
	}

	for _, tc := range patterns {
		t.Run(tc.name, func(t *testing.T) {
			isSusp := func(ts time.Time) bool {
				day := ts.Format(time.DateOnly)
				for _, sp := range tc.spans {
					if day >= sp.from && day <= sp.to {
						return true
					}
				}
				return false
			}
			server := newSimulated5mServer(t, cstTime("2026-01-05", "09:30"), now, isSusp)
			src := server.source(t, now, tc.pageSize)
			allNorm, normErr := src.Normalize(server.bars)
			require.NoError(t, normErr)
			var want []marketdata.NormalizedKline
			for _, row := range allNorm {
				if !row.BarStart.Before(tc.start) && row.BarStart.Before(tc.end) {
					want = append(want, row)
				}
			}
			require.NotEmpty(t, want)

			buckets, bErr := clock.Between(tc.start, tc.end, 5000)
			require.NoError(t, bErr)
			got, err := Fetch(context.Background(), marketdata.KlineRequest{
				SubjectID: "600519.XSHG", ProviderSymbol: "sh600519", ExchangeID: "XSHG",
				Frequency: "5m", Limit: len(buckets), StartTime: tc.start, EndTime: tc.end, RequestID: tc.name,
			}, now.UTC(), src)
			require.NoError(t, err, "请求序列：%v", server.requests)
			require.LessOrEqual(t, len(server.requests), maxTotalPageRequests, "总请求必须 <= 9：%v", server.requests)

			// 验证绝不重复发出相同 (offset, count) 页请求（杜绝震荡）。
			seen := make(map[[2]int]bool, len(server.requests))
			for _, reqPair := range server.requests {
				require.False(t, seen[reqPair], "出现重复请求震荡：%v", server.requests)
				seen[reqPair] = true
			}

			var gotInRange []marketdata.NormalizedKline
			for _, row := range got {
				if !row.BarStart.Before(tc.start) && row.BarStart.Before(tc.end) {
					gotInRange = append(gotInRange, row)
				}
			}
			require.Equal(t, len(want), len(gotInRange))
			for i := range want {
				require.Equal(t, want[i].BarStart, gotInRange[i].BarStart)
			}
		})
	}
}
