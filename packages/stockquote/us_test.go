package stockquote

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func usLine(symbol, status string) string {
	fields := make([]string, 73)
	fields[0], fields[2], fields[40] = "200", strings.TrimPrefix(symbol, "us")+".OQ", status
	return "v_" + symbol + `="` + strings.Join(fields, "~") + `";`
}

func TestUSTencentSymbol(t *testing.T) {
	for in, want := range map[string]string{"AAPL.XNAS": "usAAPL", "BRK.B.XNYS": "usBRK.B", "spy.XASE": "usSPY"} {
		got, err := USTencentSymbol(in)
		if err != nil || got != want {
			t.Fatalf("%s → %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "AAPL", ".XNAS", "AAPL."} {
		if _, err := USTencentSymbol(bad); err == nil {
			t.Fatalf("%q 应报错", bad)
		}
	}
}

// 第 40 个字段：S 停牌、D 退市、空正常；不在对照里的行和格式不对的行跳过。
func TestParseTencentUSStatus(t *testing.T) {
	body := usLine("usAAPL", "") + "\n" + usLine("usIPFX", "S") + "\n" + usLine("usGONE", "D") + "\n" +
		usLine("usOTHER", "S") + "\n" + `v_usSHORT="200~x";` + "\n" + `v_pv_none_match="1";`
	got := ParseTencentUSStatus([]byte(body), map[string]string{"usaapl": "AAPL.XNAS", "usipfx": "IPFX.XNAS", "usgone": "GONE.XNYS", "usshort": "SHORT.XNAS"})
	if len(got) != 3 {
		t.Fatalf("got %v", got)
	}
	if q := got["AAPL.XNAS"]; q.Halted || q.Delisted {
		t.Fatalf("AAPL 正常：%+v", q)
	}
	if q := got["IPFX.XNAS"]; !q.Halted || q.Delisted {
		t.Fatalf("IPFX 停牌：%+v", q)
	}
	if q := got["GONE.XNYS"]; q.Halted || !q.Delisted {
		t.Fatalf("GONE 退市：%+v", q)
	}
}

func usSampleServer(t *testing.T, body []byte, requested *[]string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requested = append(*requested, strings.TrimPrefix(r.URL.Path, "/q="))
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	return server
}

// 完整报价：用 2026-11-30 收盘后的真实样例。结果按请求时的标的 ID 回填（MIC 不在腾讯代码里）；交易状态非空（IPFX 是 C）一律停牌；
// 买一卖一不读（留空）；行情时间按纽约时间解析；不认识的代码不在结果里。
func TestSnapshotUSFromSample(t *testing.T) {
	body, err := os.ReadFile("testdata/tencent_us_20261130.txt")
	if err != nil {
		t.Fatal(err)
	}
	var requested []string
	server := usSampleServer(t, body, &requested)
	client := TencentClient{BaseURL: server.URL}
	got, err := client.SnapshotUS(context.Background(), []string{"AAPL.XNAS", "BRK.B.XNYS", "CBOE.XASE", "IPFX.XNAS", "NWS.XNAS", "ZZZZQ.XNAS"})
	if err != nil {
		t.Fatal(err)
	}
	if len(requested) != 1 || requested[0] != "usAAPL,usBRK.B,usCBOE,usIPFX,usNWS,usZZZZQ" {
		t.Fatalf("请求 %v", requested)
	}
	if len(got) != 5 {
		t.Fatalf("got %d 只：%v", len(got), got)
	}
	aapl := got["AAPL.XNAS"]
	if aapl.Last != "354.00" || aapl.PrevClose != "358.54" || aapl.Bid != "" || aapl.Ask != "" || aapl.Halted {
		t.Fatalf("AAPL %+v", aapl)
	}
	if want := time.Date(2026, 11, 30, 21, 0, 1, 0, time.UTC); !aapl.Time.Equal(want) {
		t.Fatalf("AAPL 时间 %v，应为 %v（纽约 16:00:01）", aapl.Time, want)
	}
	if brk := got["BRK.B.XNYS"]; brk.Bid != "" || brk.Ask != "" || brk.Last != "574.12" {
		t.Fatalf("BRK.B 盘后有买一卖一也不读：%+v", brk)
	}
	if ipfx := got["IPFX.XNAS"]; !ipfx.Halted || ipfx.Delisted {
		t.Fatalf("IPFX 状态 C 应按停牌：%+v", ipfx)
	}
	// 交易状态接口只认 S、D：C 不标。
	status, err := client.StatusUS(context.Background(), []string{"IPFX.XNAS"})
	if err != nil {
		t.Fatal(err)
	}
	if q := status["IPFX.XNAS"]; q.Halted || q.Delisted {
		t.Fatalf("StatusUS 不认 C：%+v", q)
	}
}

// 交易所后缀：第 2 个字段的后缀换成 MIC；代码对不上的行不收。
func TestUSExchangeCodesFromSample(t *testing.T) {
	body, err := os.ReadFile("testdata/tencent_us_20261130.txt")
	if err != nil {
		t.Fatal(err)
	}
	var requested []string
	server := usSampleServer(t, body, &requested)
	got, err := TencentClient{BaseURL: server.URL}.USExchangeCodes(context.Background(), []string{"AAPL", "brk.b", "CBOE", "ZZZZQ"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"AAPL": "AAPL.OQ", "BRK.B": "BRK.B.N", "CBOE": "CBOE.AM"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for code, raw := range want {
		if got[code] != raw {
			t.Fatalf("%s → %q，应为 %q", code, got[code], raw)
		}
	}
	for raw, id := range map[string]string{"AAPL.OQ": "AAPL.XNAS", "BRK.B.N": "BRK.B.XNYS", "CBOE.AM": "CBOE.XASE"} {
		if got, ok := USInstrumentIDFromTencent(raw); !ok || got != id {
			t.Fatalf("%s → %q %v", raw, got, ok)
		}
	}
	for _, raw := range []string{"AAPL", "AAPL.XX", ".OQ", ""} {
		if _, ok := USInstrumentIDFromTencent(raw); ok {
			t.Fatalf("%q 应换不了", raw)
		}
	}
}

func sp500CSV(codes ...string) []byte {
	var b strings.Builder
	b.WriteString("Symbol,Security,GICS Sector\n")
	for _, code := range codes {
		b.WriteString(code + ",Name,Sector\n")
	}
	return []byte(b.String())
}

func manyCodes(n int) []string {
	codes := make([]string, n)
	for i := range codes {
		codes[i] = fmt.Sprintf("C%03d", i)
	}
	return codes
}

// 成分名单：按表头找 Symbol 列；行数不在 495～515、代码重复或不合法都整份拒绝。
func TestParseSP500CSV(t *testing.T) {
	codes := append(manyCodes(500), "BRK.B", "BF.B", "AAPL")
	got, err := ParseSP500CSV(sp500CSV(codes...))
	if err != nil || len(got) != 503 || got[500] != "BRK.B" {
		t.Fatalf("got %d %v", len(got), err)
	}
	for name, body := range map[string][]byte{
		"太少":  sp500CSV(manyCodes(10)...),
		"重复":  sp500CSV(append(manyCodes(500), "C001")...),
		"不合法": sp500CSV(append(manyCodes(500), "brk-b")...),
		"没有列": []byte("Ticker\nAAPL\n"),
	} {
		if _, err := ParseSP500CSV(body); !errors.Is(err, ErrProtocol) {
			t.Fatalf("%s：应报 ErrProtocol，得到 %v", name, err)
		}
	}
}
