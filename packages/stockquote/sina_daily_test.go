package stockquote

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// testdata/sina_daily_sz002653.json 是 2026-12-02 实际请求新浪日线接口的原始返回（含 12-02 当日 K 线）。
// 即使在开盘后接口已含 2026-12-02，PrevTradingDayClose 仍必须跳过当天，返回 2026-12-01 的不复权收盘价 60.260。
func TestSinaDailyPrevTradingDayCloseFromRecordedSample(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("testdata", "sina_daily_sz002653.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var gotSymbol, gotScale, gotMA, gotDataLen string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != sinaDailyPath {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		q := r.URL.Query()
		gotSymbol = q.Get("symbol")
		gotScale = q.Get("scale")
		gotMA = q.Get("ma")
		gotDataLen = q.Get("datalen")
		_, _ = w.Write(body)
	}))
	defer server.Close()

	client := SinaDailyClient{BaseURL: server.URL, HTTPClient: server.Client()}
	got, err := client.PrevTradingDayClose(context.Background(), "002653.XSHE", "2026-12-02")
	if err != nil {
		t.Fatalf("PrevTradingDayClose failed: %v", err)
	}
	if gotSymbol != "sz002653" || gotScale != "240" || gotMA != "no" || gotDataLen != "5" {
		t.Fatalf("unexpected query params: symbol=%s scale=%s ma=%s datalen=%s", gotSymbol, gotScale, gotMA, gotDataLen)
	}
	if got.TradeDate != "2026-12-01" || got.Close != "60.260" {
		t.Fatalf("got %+v, want {TradeDate:2026-12-01 Close:60.260}", got)
	}

	// 盘前场景（只返回到 12-01、尚无 12-02）与 12-03 查询场景同样精准返回上一交易日。
	gotNextDay, err := client.PrevTradingDayClose(context.Background(), "002653.XSHE", "2026-12-03")
	if err != nil {
		t.Fatalf("PrevTradingDayClose 12-03 failed: %v", err)
	}
	if gotNextDay.TradeDate != "2026-12-02" || gotNextDay.Close != "59.110" {
		t.Fatalf("got %+v, want {TradeDate:2026-12-02 Close:59.110}", gotNextDay)
	}
}

func TestSinaDailySupportsSHSZBJAndSuspendedResume(t *testing.T) {
	// 覆盖沪深北三市代码转换与停牌多日后在除权日复牌（返回停牌前最后一根收盘价）。
	for _, tc := range []struct {
		instrumentID string
		wantSymbol   string
		payload      string
		today        string
		wantDate     string
		wantClose    string
	}{
		{
			instrumentID: "600519.XSHG", wantSymbol: "sh600519", today: "2026-12-02",
			payload:  `[{"day":"2026-12-01","close":"1475.000"}]`,
			wantDate: "2026-12-01", wantClose: "1475.000",
		},
		{
			instrumentID: "920002.XBSE", wantSymbol: "bj920002", today: "2026-12-02",
			payload:  `[{"day":"2026-11-30","close":"46.100"},{"day":"2026-12-01","close":"46.870"},{"day":"2026-12-02","close":"47.050"}]`,
			wantDate: "2026-12-01", wantClose: "46.870",
		},
		{
			instrumentID: "000001.XSHE", wantSymbol: "sz000001", today: "2026-12-02",
			// 停牌两个月后于 2026-12-02 除权复牌，上一交易日为 2026-10-08。
			payload:  `[{"day":"2026-09-30","close":"12.100"},{"day":"2026-10-08","close":"12.500"},{"day":"2026-12-02","close":"11.800"}]`,
			wantDate: "2026-10-08", wantClose: "12.500",
		},
	} {
		var symbol string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			symbol = r.URL.Query().Get("symbol")
			_, _ = w.Write([]byte(tc.payload))
		}))
		client := SinaDailyClient{BaseURL: server.URL, HTTPClient: server.Client()}
		got, err := client.PrevTradingDayClose(context.Background(), tc.instrumentID, tc.today)
		server.Close()
		if err != nil {
			t.Fatalf("%s: unexpected err: %v", tc.instrumentID, err)
		}
		if symbol != tc.wantSymbol {
			t.Fatalf("%s: symbol=%s want %s", tc.instrumentID, symbol, tc.wantSymbol)
		}
		if got.TradeDate != tc.wantDate || got.Close != tc.wantClose {
			t.Fatalf("%s: got %+v want %s/%s", tc.instrumentID, got, tc.wantDate, tc.wantClose)
		}
	}
}

func TestParseSinaDailyCloseBeforeEdgeCases(t *testing.T) {
	// 当日集合竞价/开盘前的占位零价或空价 K 线必须先按日期过滤，不能误报 ErrProtocol 阻断昨日收盘价。
	got, err := ParseSinaDailyCloseBefore([]byte(`[{"day":"2026-12-01","close":"60.260"},{"day":"2026-12-02","close":"0.000"}]`), "2026-12-02")
	if err != nil {
		t.Fatalf("placeholder zero today bar should be skipped: %v", err)
	}
	if got.TradeDate != "2026-12-01" || got.Close != "60.260" {
		t.Fatalf("got %+v want 2026-12-01/60.260", got)
	}
	got, err = ParseSinaDailyCloseBefore([]byte(`[{"day":"2026-12-01","close":"60.260"},{"day":"2026-12-02","close":""}]`), "2026-12-02")
	if err != nil || got.Close != "60.260" {
		t.Fatalf("placeholder empty today bar should be skipped: got=%+v err=%v", got, err)
	}

	// 无早于今日的记录（null、空数组、仅有今日新股）返回 ErrNoDailyClose。
	for _, body := range []string{"", "null", "[]", `[{"day":"2026-12-02","close":"10.00"}]`} {
		_, err := ParseSinaDailyCloseBefore([]byte(body), "2026-12-02")
		if !errors.Is(err, ErrNoDailyClose) {
			t.Fatalf("body=%q: got err=%v want ErrNoDailyClose", body, err)
		}
	}
	// 非法 JSON、非法日期、非正/非十进制收盘价精确返回 ErrProtocol。
	for _, body := range []string{
		`not-json`,
		`[{"day":"20261201","close":"10.00"}]`,
		`[{"day":"2026-12-01","close":"0"}]`,
		`[{"day":"2026-12-01","close":"-1.5"}]`,
		`[{"day":"2026-12-01","close":"NaN"}]`,
		`[{"day":"2026-12-01","close":"1e2"}]`,
	} {
		_, err := ParseSinaDailyCloseBefore([]byte(body), "2026-12-02")
		if !errors.Is(err, ErrProtocol) {
			t.Fatalf("body=%q: got err=%v want ErrProtocol", body, err)
		}
	}
	// 非法 todayShanghai 日期与非法标的 ID 均在发请求前拒绝。
	client := SinaDailyClient{BaseURL: "http://127.0.0.1:1"}
	if _, err := client.PrevTradingDayClose(context.Background(), "002653.XSHE", "20261202"); !errors.Is(err, ErrProtocol) {
		t.Fatalf("invalid date got %v want ErrProtocol", err)
	}
	if _, err := client.PrevTradingDayClose(context.Background(), "INVALID", "2026-12-02"); !errors.Is(err, ErrInvalidCode) {
		t.Fatalf("invalid code got %v want ErrInvalidCode", err)
	}

	// HTTP 429 / 500 与上下文取消。
	for _, tc := range []struct {
		status int
		want   error
	}{
		{http.StatusTooManyRequests, ErrRateLimited},
		{http.StatusInternalServerError, ErrHTTPStatus},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
		}))
		_, err := (SinaDailyClient{BaseURL: srv.URL, HTTPClient: srv.Client()}).PrevTradingDayClose(context.Background(), "002653.XSHE", "2026-12-02")
		srv.Close()
		if !errors.Is(err, tc.want) {
			t.Fatalf("status=%d got %v want %v", tc.status, err, tc.want)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	}))
	_, err = (SinaDailyClient{BaseURL: srv.URL, HTTPClient: srv.Client()}).PrevTradingDayClose(ctx, "002653.XSHE", "2026-12-02")
	srv.Close()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx got %v want context.Canceled", err)
	}
}

// testdata/tencent_quote_exdiv.txt 是 2026-12-02 实际录制的 6 只当日除权股 + 1 只普通股的腾讯快照。
// 验证 PrevClose 精确解析出除权参考价，且 Quote.Time 转北京时间日期为 2026-12-02。
func TestParseTencentExDivRecordedSample(t *testing.T) {
	body, err := os.ReadFile(filepath.Join("testdata", "tencent_quote_exdiv.txt"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	quotes := ParseTencent(body)
	byID := make(map[string]Quote, len(quotes))
	for _, q := range quotes {
		byID[q.InstrumentID] = q
	}
	wantPrevClose := map[string]string{
		"301080.XSHE": "78.70",
		"301688.XSHE": "33.25",
		"002653.XSHE": "59.73",
		"601091.XSHG": "17.69",
		"300723.XSHE": "25.48",
		"688077.XSHG": "24.48",
		"600380.XSHG": "9.80",
	}
	for id, want := range wantPrevClose {
		q, ok := byID[id]
		if !ok {
			t.Fatalf("missing quote %s", id)
		}
		if q.PrevClose != want {
			t.Fatalf("%s PrevClose=%s want %s", id, q.PrevClose, want)
		}
		if gotDate := q.Time.In(shanghai).Format("2006-01-02"); gotDate != "2026-12-02" {
			t.Fatalf("%s date=%s want 2026-12-02", id, gotDate)
		}
	}
}
