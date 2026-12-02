package sinamoneyflow

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/stretchr/testify/require"
)

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	return raw
}

func TestFieldSpecsAndDescriptor(t *testing.T) {
	p := New(Config{})
	desc := p.Descriptor()
	require.Equal(t, "sina_money_flow", desc.ID)
	require.Equal(t, "money_flow_http", desc.SourceID)
	require.Equal(t, []string{"vip.stock.finance.sina.com.cn"}, desc.Hosts)

	specs := p.FieldSpecs()
	require.Len(t, specs, 5)
	ids := make([]string, 0, len(specs))
	for _, spec := range specs {
		ids = append(ids, spec.ID)
		require.Equal(t, marketdata.GroupStockFlow, spec.Group)
		require.Equal(t, marketdata.FieldTypeDouble, spec.Type)
		require.Equal(t, "zero", spec.Fill)
		require.Equal(t, []string{"1d"}, spec.Frequencies)
	}
	require.Equal(t, []string{FieldNet, FieldR0Net, FieldR1Net, FieldR2Net, FieldR3Net}, ids)
}

func TestFetchFieldsFromRecordedSample(t *testing.T) {
	fixture := loadFixture(t, "sina_moneyflow_sh600519.json")
	var gotNum, gotDaima string
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		gotNum = r.URL.Query().Get("num")
		gotDaima = r.URL.Query().Get("daima")
		_, _ = w.Write(fixture)
	}))
	defer srv.Close()

	p := New(Config{
		BaseURL: srv.URL,
		Now:     func() time.Time { return time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC) },
	})
	start := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	got, err := p.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "600519.XSHG",
		Frequency: "1d",
		Start:     start,
		End:       end,
		Realtime:  true,
	})
	require.NoError(t, err)
	require.Equal(t, int32(1), hits.Load())
	require.Equal(t, "sh600519", gotDaima)
	require.Equal(t, "10", gotNum)
	require.Len(t, got, 3)

	// 逐字段核对 2026-12-02 实采值，且确认 ff_net == 四档之和。
	d1202 := got[time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)]
	require.InDelta(t, 1228954357.15, d1202[FieldNet].Double, 1e-4)
	require.InDelta(t, 1206736007.97, d1202[FieldR0Net].Double, 1e-4)
	require.InDelta(t, 24796118.18, d1202[FieldR1Net].Double, 1e-4)
	require.InDelta(t, -2577769.0, d1202[FieldR2Net].Double, 1e-4)
	require.InDelta(t, 0.0, d1202[FieldR3Net].Double, 1e-4)

	for day, row := range got {
		sum := row[FieldR0Net].Double + row[FieldR1Net].Double + row[FieldR2Net].Double + row[FieldR3Net].Double
		require.True(t, math.Abs(row[FieldNet].Double-sum) < 1e-2, "day=%s net=%v sum=%v", day.Format("2006-01-02"), row[FieldNet].Double, sum)
	}
}

func TestFetchFieldsHistoricalSizingAndPagination(t *testing.T) {
	var requestedNums []int
	var requestedPages []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		num, _ := strconv.Atoi(r.URL.Query().Get("num"))
		requestedPages = append(requestedPages, page)
		requestedNums = append(requestedNums, num)
		switch page {
		case 1:
			_, _ = w.Write([]byte(`[
				{"opendate":"2026-12-02","netamount":"100","r0_net":"60","r1_net":"30","r2_net":"10","r3_net":"0"},
				{"opendate":"2026-12-01","netamount":"-50","r0_net":"-20","r1_net":"-20","r2_net":"-10","r3_net":"0"}
			]`))
		case 2:
			_, _ = w.Write([]byte(`[
				{"opendate":"2026-11-30","netamount":"20","r0_net":"10","r1_net":"5","r2_net":"5","r3_net":"0"},
				{"opendate":"2026-11-27","netamount":"10","r0_net":"10","r1_net":"0","r2_net":"0","r3_net":"0"}
			]`))
		default:
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()

	p := New(Config{
		BaseURL:  srv.URL,
		Now:      func() time.Time { return time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC) },
		PageSize: 2,
		MaxPages: 3,
	})
	got, err := p.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "000001.XSHE",
		Frequency: "1d",
		Start:     time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC),
		End:       time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		Realtime:  false,
	})
	require.NoError(t, err)
	require.Equal(t, []int{1, 2}, requestedPages)
	require.Equal(t, []int{2, 2}, requestedNums)
	require.Len(t, got, 2)
	require.InDelta(t, 20.0, got[time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)][FieldNet].Double, 1e-6)
	require.InDelta(t, 10.0, got[time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)][FieldNet].Double, 1e-6)
}

func TestInitialNumCoversOldBackfillChunkFromNow(t *testing.T) {
	p := New(Config{Now: func() time.Time { return time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC) }})
	// 补 5 年前的 1 个月历史块：必须按距今跨度估算 num，而不是按 End-Start 的 30 天。
	num := p.initialNum(
		time.Date(2021, 12, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC),
		false,
	)
	require.Greater(t, num, 1300)
	require.LessOrEqual(t, num, defaultPageSize)
}

func TestFetchFieldsEdgeAndErrors(t *testing.T) {
	var hits atomic.Int32
	var status int
	var payload string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(payload))
	}))
	defer srv.Close()

	p := New(Config{BaseURL: srv.URL, Now: func() time.Time { return time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC) }})
	start := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)

	// 北交所零请求返回空。
	got, err := p.FetchFields(context.Background(), marketdata.FieldRequest{SubjectID: "920002.XBSE", Start: start, End: end})
	require.NoError(t, err)
	require.Nil(t, got)
	require.Equal(t, int32(0), hits.Load())

	// null / [] 响应按无数据返回 nil。
	for _, empty := range []string{"null", "[]"} {
		status, payload = http.StatusOK, empty
		got, err = p.FetchFields(context.Background(), marketdata.FieldRequest{SubjectID: "600519.XSHG", Start: start, End: end})
		require.NoError(t, err)
		require.Nil(t, got)
	}

	// 404 返回 ErrHTTPStatus。
	status, payload = http.StatusNotFound, "not found"
	_, err = p.FetchFields(context.Background(), marketdata.FieldRequest{SubjectID: "600519.XSHG", Start: start, End: end})
	require.ErrorIs(t, err, marketdata.ErrHTTPStatus)

	// 非法 JSON / 缺字段 / NaN / 非法日期均返回 ErrProtocol。
	for _, bad := range []string{
		`<html>error</html>`,
		`[{"opendate":"2026-12-02","netamount":"NaN","r0_net":"0","r1_net":"0","r2_net":"0","r3_net":"0"}]`,
		`[{"opendate":"2026-12-02","netamount":"10","r0_net":"10"}]`,
		`[{"opendate":"bad-date","netamount":"10","r0_net":"10","r1_net":"0","r2_net":"0","r3_net":"0"}]`,
	} {
		status, payload = http.StatusOK, bad
		_, err = p.FetchFields(context.Background(), marketdata.FieldRequest{SubjectID: "600519.XSHG", Start: start, End: end})
		require.ErrorIs(t, err, marketdata.ErrProtocol, bad)
	}
}

func TestSmallInitialNumUpgradesWithoutSkippingRows(t *testing.T) {
	// 实时首请求用 num=10 未覆盖 start 时，升级为 pageSize 并从 page=1 重取，不得切到 page=2&num=pageSize 跳行。
	var calls [][2]int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		num, _ := strconv.Atoi(r.URL.Query().Get("num"))
		calls = append(calls, [2]int{page, num})
		if num == 10 {
			// 返回 10 条仅到 2026-12-01，未覆盖 2026-11-30。
			_, _ = w.Write([]byte(`[
				{"opendate":"2026-12-02","netamount":"10","r0_net":"10","r1_net":"0","r2_net":"0","r3_net":"0"},
				{"opendate":"2026-12-02","netamount":"10","r0_net":"10","r1_net":"0","r2_net":"0","r3_net":"0"},
				{"opendate":"2026-12-02","netamount":"10","r0_net":"10","r1_net":"0","r2_net":"0","r3_net":"0"},
				{"opendate":"2026-12-02","netamount":"10","r0_net":"10","r1_net":"0","r2_net":"0","r3_net":"0"},
				{"opendate":"2026-12-02","netamount":"10","r0_net":"10","r1_net":"0","r2_net":"0","r3_net":"0"},
				{"opendate":"2026-12-02","netamount":"10","r0_net":"10","r1_net":"0","r2_net":"0","r3_net":"0"},
				{"opendate":"2026-12-02","netamount":"10","r0_net":"10","r1_net":"0","r2_net":"0","r3_net":"0"},
				{"opendate":"2026-12-02","netamount":"10","r0_net":"10","r1_net":"0","r2_net":"0","r3_net":"0"},
				{"opendate":"2026-12-02","netamount":"10","r0_net":"10","r1_net":"0","r2_net":"0","r3_net":"0"},
				{"opendate":"2026-12-01","netamount":"20","r0_net":"20","r1_net":"0","r2_net":"0","r3_net":"0"}
			]`))
			return
		}
		// 升级后从 page=1&num=50 取全，不丢 11-30。
		_, _ = w.Write([]byte(`[
			{"opendate":"2026-12-02","netamount":"10","r0_net":"10","r1_net":"0","r2_net":"0","r3_net":"0"},
			{"opendate":"2026-12-01","netamount":"20","r0_net":"20","r1_net":"0","r2_net":"0","r3_net":"0"},
			{"opendate":"2026-11-30","netamount":"30","r0_net":"30","r1_net":"0","r2_net":"0","r3_net":"0"}
		]`))
	}))
	defer srv.Close()

	p := New(Config{
		BaseURL:  srv.URL,
		Now:      func() time.Time { return time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC) },
		PageSize: 50,
		MaxPages: 2,
	})
	got, err := p.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "600519.XSHG",
		Start:     time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
		End:       time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC),
		Realtime:  true,
	})
	require.NoError(t, err)
	require.Equal(t, [][2]int{{1, 10}, {1, 50}}, calls)
	require.InDelta(t, 30.0, got[time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)][FieldNet].Double, 1e-6)
}

func TestMoneyFlowPaginationStagnationAndCapError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[
			{"opendate":"2026-12-02","netamount":"10","r0_net":"10","r1_net":"0","r2_net":"0","r3_net":"0"},
			{"opendate":"2026-12-01","netamount":"20","r0_net":"20","r1_net":"0","r2_net":"0","r3_net":"0"}
		]`))
	}))
	defer srv.Close()

	p := New(Config{
		BaseURL:  srv.URL,
		Now:      func() time.Time { return time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC) },
		PageSize: 2,
		MaxPages: 3,
	})
	_, err := p.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "600519.XSHG",
		Start:     time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC),
		End:       time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC),
	})
	require.ErrorIs(t, err, marketdata.ErrProtocol)
}

// 回归对抗审查 M3：实时采集时新浪资金流已有历史但尚未更新到目标交易日，必须返回普通错误阻断写入缺列行；
// 非实时补采及完全无记录的新股/退市股仍返回 nil, nil。
func TestRealtimeLaggedMoneyFlowReturnsErrorInsteadOfSilentEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[
			{"opendate":"2026-12-01","netamount":"20","r0_net":"20","r1_net":"0","r2_net":"0","r3_net":"0"}
		]`))
	}))
	defer srv.Close()

	p := New(Config{BaseURL: srv.URL, Now: func() time.Time { return time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC) }})
	start := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)

	// 实时批次：滞后停在 12-01，必须报普通错误（非 ErrNoClosedBar）阻止写入空列行。
	_, err := p.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "600519.XSHG", Start: start, End: end, Realtime: true,
	})
	require.Error(t, err)
	require.NotErrorIs(t, err, marketdata.ErrNoClosedBar)
	require.Contains(t, err.Error(), "还停在 2026-12-01")

	// 非实时补采批次：保持返回 nil, nil（历史缺失或停牌区间不阻断）。
	got, err := p.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "600519.XSHG", Start: start, End: end, Realtime: false,
	})
	require.NoError(t, err)
	require.Nil(t, got)
}
