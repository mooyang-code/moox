package stockquote

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// 美股：标的 ID 与腾讯代码的互转、腾讯实时快照（交易状态、完整报价、交易所后缀）、标普 500 成分名单。
// Collector 用交易状态；Trade 的美股模拟盘用完整报价、交易所后缀和成分名单。
//
// 腾讯美股实时快照 qt.gtimg.cn/q=usAAPL,usMSFT,... 返回 GBK 文本，每只一行：v_usAAPL="200~苹果~AAPL.OQ~...";
// 字段用 ~ 分隔，共 73 个。美股不带 r_ 前缀就是实时行情（与港股不同）：2026-11-30 盘中 r_usAAPL 与 usAAPL 返回完全相同，
// 60 只与 CNBC 报价同时刻比，价格差中位数约 1 个基点。用到的字段（2026-11-30 纽约 11:22～11:30 盘中核对）：
//   - 第 2 个：代码加交易所后缀，AAPL.OQ（纳斯达克）、BRK.B.N（纽交所）、CBOE.AM（其他，含 Cboe 上市的 CBOE 和 ETF）；
//   - 第 3、4 个：现价、昨收；
//   - 第 9、19 个：买一、卖一，盘中抽查 60 只都是 0，盘后有的标的（BRK.B）又有值、偏离现价约 0.1%——不可靠，不读，
//     Quote 里买一卖一留空，由 Trade 按现价补；
//   - 第 30 个：行情时间，纽约时间 2006-01-02 15:04:05，比请求时刻落后约 8～13 秒，20 秒后再取全部刷新；
//   - 第 40 个：交易状态，空为正常。2026-11-24 纳斯达克上市的暂停股（IPFX、TJGC、HCHL）为 S，AMEX 上市的暂停股（DDC、TOVX）
//     为空、没有标出；2026-11-30 IPFX 变成 C（当天量 0、时间停在 09:30:00）。D 按 A 股的约定当退市处理，没有样例核对。
const (
	usTencentPrefix  = "us"
	usFieldCode      = 2
	usFieldLast      = 3
	usFieldPrevClose = 4
	usFieldTime      = 30
	usFieldStatus    = 40
	usMinFields      = 41
	usTimeLayout     = "2006-01-02 15:04:05"
)

// usSuffixMIC 是腾讯第 2 个字段的交易所后缀到 MIC 的对照，与采集按东方财富市场（105、106、107）给的 MIC 一致：
// 2026-11-30 用线上标普 500 共 503 只核对，全部对上（XNYS 342、XNAS 160、XASE 1）。
var usSuffixMIC = map[string]string{"OQ": "XNAS", "N": "XNYS", "AM": "XASE"}

// newYork 是美股快照行情时间的时区，第一次用到时加载；主机缺少时区数据时加载失败，行情时间留空，不影响其他字段。
var newYork = sync.OnceValues(func() (*time.Location, error) { return time.LoadLocation("America/New_York") })

// USTencentSymbol 把美股标的 ID 换成腾讯代码：AAPL.XNAS → usAAPL，BRK.B.XNYS → usBRK.B（去掉最后一段交易所 MIC）。
func USTencentSymbol(instrumentID string) (string, error) {
	instrumentID = strings.TrimSpace(instrumentID)
	cut := strings.LastIndex(instrumentID, ".")
	if cut <= 0 || cut == len(instrumentID)-1 {
		return "", fmt.Errorf("%w：美股标的 %q", ErrInvalidCode, instrumentID)
	}
	return usTencentPrefix + strings.ToUpper(instrumentID[:cut]), nil
}

// USInstrumentIDFromTencent 把腾讯第 2 个字段（代码加交易所后缀）换成标的 ID：AAPL.OQ → AAPL.XNAS，BRK.B.N → BRK.B.XNYS。
// 后缀不在对照里时 ok 为假。
func USInstrumentIDFromTencent(codeWithSuffix string) (string, bool) {
	codeWithSuffix = strings.TrimSpace(codeWithSuffix)
	cut := strings.LastIndex(codeWithSuffix, ".")
	if cut <= 0 {
		return "", false
	}
	mic, ok := usSuffixMIC[codeWithSuffix[cut+1:]]
	if !ok {
		return "", false
	}
	return strings.ToUpper(codeWithSuffix[:cut]) + "." + mic, true
}

// usBatches 把一批腾讯代码按 TencentBatchLimit 分批请求，逐行回调（腾讯代码小写、字段）；任一批请求失败就整体返回错误。
func (c TencentClient) usBatches(ctx context.Context, symbols []string, visit func(symbol string, fields []string)) error {
	for start := 0; start < len(symbols); start += TencentBatchLimit {
		end := min(start+TencentBatchLimit, len(symbols))
		body, err := c.fetch(ctx, symbols[start:end])
		if err != nil {
			return err
		}
		parseTencentUSLines(body, visit)
	}
	return nil
}

// parseTencentUSLines 逐行解析美股快照，字段数不够、格式不对、上游不认识的行跳过。
func parseTencentUSLines(body []byte, visit func(symbol string, fields []string)) {
	for _, line := range bytes.Split(body, []byte(";")) {
		line = bytes.TrimSpace(line)
		name, value, ok := bytes.Cut(line, []byte("="))
		if !ok || !bytes.HasPrefix(name, []byte("v_")) {
			continue
		}
		value = bytes.Trim(value, `"`)
		if len(value) <= 2 {
			continue
		}
		fields := splitGBK(value, '~')
		if len(fields) < usMinFields {
			continue
		}
		visit(strings.ToLower(string(bytes.TrimPrefix(name, []byte("v_")))), fields)
	}
}

// usSymbols 把标的 ID 换成腾讯代码，返回请求列表和“腾讯代码（小写）→ 标的 ID”的对照：结果必须按请求时的标的 ID 回填，
// 交易所 MIC 不在腾讯代码里。
func usSymbols(instrumentIDs []string) ([]string, map[string]string, error) {
	symbols := make([]string, 0, len(instrumentIDs))
	bySymbol := make(map[string]string, len(instrumentIDs))
	for _, instrumentID := range instrumentIDs {
		symbol, err := USTencentSymbol(instrumentID)
		if err != nil {
			return nil, nil, err
		}
		bySymbol[strings.ToLower(symbol)] = instrumentID
		symbols = append(symbols, symbol)
	}
	return symbols, bySymbol, nil
}

// StatusUS 取一批美股的交易状态（只填 InstrumentID、Halted、Delisted），超过 TencentBatchLimit 只时分批请求；
// 任一批请求失败就整体返回错误，需要逐批处理的调用方自己分批。上游不认识的代码不在结果里。
func (c TencentClient) StatusUS(ctx context.Context, instrumentIDs []string) (map[string]Quote, error) {
	result := make(map[string]Quote, len(instrumentIDs))
	for start := 0; start < len(instrumentIDs); start += TencentBatchLimit {
		end := min(start+TencentBatchLimit, len(instrumentIDs))
		symbols, bySymbol, err := usSymbols(instrumentIDs[start:end])
		if err != nil {
			return nil, err
		}
		body, err := c.fetch(ctx, symbols)
		if err != nil {
			return nil, err
		}
		for instrumentID, quote := range ParseTencentUSStatus(body, bySymbol) {
			result[instrumentID] = quote
		}
	}
	return result, nil
}

// ParseTencentUSStatus 解析美股快照里的交易状态：S 停牌、D 退市，其他值（含 C）都当正常——Collector 只按这两个值标状态。
// bySymbol 是请求时腾讯代码（小写）到标的 ID 的对照；不在对照里的行、格式不对的行跳过。
func ParseTencentUSStatus(body []byte, bySymbol map[string]string) map[string]Quote {
	out := map[string]Quote{}
	parseTencentUSLines(body, func(symbol string, fields []string) {
		instrumentID, known := bySymbol[symbol]
		if !known {
			return
		}
		status := strings.TrimSpace(fields[usFieldStatus])
		out[instrumentID] = Quote{
			InstrumentID: instrumentID,
			Halted:       status == tencentStatusHalted,
			Delisted:     status == tencentStatusDelisted,
		}
	})
	return out
}

// SnapshotUS 取一批美股的报价（现价、昨收、行情时间、停牌；买一卖一不读，见字段说明），超过 TencentBatchLimit 只时分批请求；
// 结果按请求时的标的 ID 索引，上游不认识的代码、价格字段读不出来的行不在结果里。
//
// 交易状态非空一律按停牌（不能交易）处理，不只认 S：实测出现过 C，含义不明。行情时间读不出来时留空，不丢这一行
// （Trade 的报价时间按取到快照的时刻算，不用这个字段）。
func (c TencentClient) SnapshotUS(ctx context.Context, instrumentIDs []string) (map[string]Quote, error) {
	symbols, bySymbol, err := usSymbols(instrumentIDs)
	if err != nil {
		return nil, err
	}
	result := make(map[string]Quote, len(instrumentIDs))
	err = c.usBatches(ctx, symbols, func(symbol string, fields []string) {
		instrumentID, known := bySymbol[symbol]
		if !known {
			return
		}
		if quote, ok := parseTencentUSQuote(instrumentID, fields); ok {
			result[instrumentID] = quote
		}
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func parseTencentUSQuote(instrumentID string, fields []string) (Quote, bool) {
	status := strings.TrimSpace(fields[usFieldStatus])
	quote := Quote{InstrumentID: instrumentID, Halted: status != "", Delisted: status == tencentStatusDelisted}
	if location, err := newYork(); err == nil {
		if at, err := time.ParseInLocation(usTimeLayout, strings.TrimSpace(fields[usFieldTime]), location); err == nil {
			quote.Time = at.UTC()
		}
	}
	for _, item := range []struct {
		target *string
		index  int
	}{
		{&quote.Last, usFieldLast}, {&quote.PrevClose, usFieldPrevClose},
	} {
		text, err := positiveDecimal(fields[item.index])
		if err != nil {
			return Quote{}, false
		}
		*item.target = text
	}
	return quote, true
}

// USExchangeCodes 用美股快照查一批代码（AAPL、BRK.B，不带交易所）的交易所后缀，返回“代码 → 第 2 个字段原文”（AAPL.OQ）；
// 上游不认识的代码不在结果里。原文用 USInstrumentIDFromTencent 换成标的 ID，换不了的由调用方处理（原文写进日志）。
func (c TencentClient) USExchangeCodes(ctx context.Context, codes []string) (map[string]string, error) {
	symbols := make([]string, 0, len(codes))
	byCode := make(map[string]string, len(codes))
	for _, code := range codes {
		code = strings.ToUpper(strings.TrimSpace(code))
		if code == "" {
			return nil, fmt.Errorf("%w：美股代码为空", ErrInvalidCode)
		}
		symbol := usTencentPrefix + code
		byCode[strings.ToLower(symbol)] = code
		symbols = append(symbols, symbol)
	}
	result := make(map[string]string, len(codes))
	err := c.usBatches(ctx, symbols, func(symbol string, fields []string) {
		code, known := byCode[symbol]
		raw := strings.TrimSpace(fields[usFieldCode])
		// 第 2 个字段必须是请求的代码加后缀，否则不是这只的行。
		if known && strings.HasPrefix(strings.ToUpper(raw), code+".") {
			result[code] = raw
		}
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// 标普 500 成分名单：开源数据集 datasets/s-and-p-500-companies 的 constituents.csv，经 jsdelivr 取，与 Collector 同步
// 美股标签 us_spx 用的是同一个来源（modules/collector/internal/sources/stockus/datahub）。
const (
	// DefaultSP500BaseURL 是 CDN 的地址（不含路径）。
	DefaultSP500BaseURL = "https://cdn.jsdelivr.net"
	sp500Path           = "/gh/datasets/s-and-p-500-companies@main/data/constituents.csv"
	// CSV 不报总数：标普 500 约 503 个代码，行数不在 495～515 之间说明读到的不是完整名单。
	sp500MinRows = 495
	sp500MaxRows = 515
)

// SP500Constituents 取标普 500 的成分代码（AAPL、BRK.B，不带交易所）。名单要满足：行数在 495～515 之间、代码无重复、
// 代码只含大写字母、数字和点。baseURL 为空用默认地址，client 为空用 30 秒超时。
func SP500Constituents(ctx context.Context, client *http.Client, baseURL string) ([]string, error) {
	base := strings.TrimRight(baseURL, "/")
	if base == "" {
		base = DefaultSP500BaseURL
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base+sp500Path, nil)
	if err != nil {
		return nil, err
	}
	// 与 Collector 取同一份名单时一样带 UA。
	request.Header.Set("User-Agent", "Mozilla/5.0")
	response, err := client.Do(request)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("%w：%v", ErrTimeout, err)
	}
	defer response.Body.Close()
	if err := statusError(response.StatusCode); err != nil {
		return nil, err
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("%w：读取响应：%v", ErrProtocol, err)
	}
	return ParseSP500CSV(body)
}

// ParseSP500CSV 解析成分 CSV：按表头名找 Symbol 列（不按位置），校验见 SP500Constituents。
func ParseSP500CSV(body []byte) ([]string, error) {
	rows, err := csv.NewReader(bytes.NewReader(body)).ReadAll()
	if err != nil {
		return nil, fmt.Errorf("%w：标普 500 成分 CSV：%v", ErrProtocol, err)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("%w：标普 500 成分 CSV 为空", ErrProtocol)
	}
	column := -1
	for i, name := range rows[0] {
		if strings.TrimSpace(name) == "Symbol" {
			column = i
		}
	}
	if column < 0 {
		return nil, fmt.Errorf("%w：标普 500 成分 CSV 没有 Symbol 列", ErrProtocol)
	}
	rows = rows[1:]
	if len(rows) < sp500MinRows || len(rows) > sp500MaxRows {
		return nil, fmt.Errorf("%w：标普 500 成分 CSV 有 %d 行，不在 %d～%d 之间", ErrProtocol, len(rows), sp500MinRows, sp500MaxRows)
	}
	seen := make(map[string]struct{}, len(rows))
	codes := make([]string, 0, len(rows))
	for _, row := range rows {
		if column >= len(row) {
			return nil, fmt.Errorf("%w：标普 500 成分 CSV 有一行缺 Symbol 列", ErrProtocol)
		}
		code := strings.TrimSpace(row[column])
		if !validUSCode(code) {
			return nil, fmt.Errorf("%w：标普 500 成分代码 %q 不合法", ErrProtocol, code)
		}
		if _, dup := seen[code]; dup {
			return nil, fmt.Errorf("%w：标普 500 成分里 %s 重复出现", ErrProtocol, code)
		}
		seen[code] = struct{}{}
		codes = append(codes, code)
	}
	return codes, nil
}

// validUSCode 校验美股代码：大写字母、数字和点，首尾不是点。
func validUSCode(code string) bool {
	if code == "" || code[0] == '.' || code[len(code)-1] == '.' {
		return false
	}
	for _, r := range code {
		if !(r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '.') {
			return false
		}
	}
	return true
}
