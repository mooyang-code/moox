package stockquote

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
)

// 港股：标的 ID 与腾讯代码的互转、腾讯实时快照（含每手股数）。Collector 用它判交易状态；Trade 的港股模拟盘用它做行情和
// 每手股数（标的范围读采集标签 hk_hsi，不在这里）。

// ExchangeHongKong 是香港交易所的后缀，与采集、策略使用的标的 ID 一致（00700.XHKG）。
const ExchangeHongKong = "XHKG"

// hkCodeLength 是港股代码的位数（保留前导零，例如 00700）。
const hkCodeLength = 5

// HKInstrumentID 把五位港股代码换成标的 ID：00700 → 00700.XHKG。
func HKInstrumentID(code string) (string, error) {
	code = strings.TrimSpace(code)
	if len(code) != hkCodeLength {
		return "", fmt.Errorf("%w：港股代码 %q 不是五位数字", ErrInvalidCode, code)
	}
	for _, r := range code {
		if r < '0' || r > '9' {
			return "", fmt.Errorf("%w：港股代码 %q 不是五位数字", ErrInvalidCode, code)
		}
	}
	return code + "." + ExchangeHongKong, nil
}

// HKCode 把标的 ID 换成场所内的五位代码：00700.XHKG → 00700。
func HKCode(instrumentID string) (string, error) {
	code, exchange, ok := strings.Cut(strings.ToUpper(strings.TrimSpace(instrumentID)), ".")
	if !ok || exchange != ExchangeHongKong {
		return "", fmt.Errorf("%w：港股标的 ID %q 的交易所后缀必须是 %s", ErrInvalidCode, instrumentID, ExchangeHongKong)
	}
	if _, err := HKInstrumentID(code); err != nil {
		return "", err
	}
	return code, nil
}

// hkTencentPrefix 是腾讯港股实时行情的代码前缀。带 r_ 的是实时行情；不带的（hk00700）延迟 15 分钟以上，不能用来撮合。
const hkTencentPrefix = "r_hk"

// HKTencentSymbol 把标的 ID 换成腾讯实时行情代码：00700.XHKG → r_hk00700。
func HKTencentSymbol(instrumentID string) (string, error) {
	code, err := HKCode(instrumentID)
	if err != nil {
		return "", err
	}
	return hkTencentPrefix + code, nil
}

// 腾讯港股实时快照 qt.gtimg.cn/q=r_hk00700,r_hk00005,... 返回 GBK 文本，每只一行：v_r_hk00700="100~腾讯控股~00700~...";
// 字段用 ~ 分隔，共 78 个。下面是用到的字段位置，2026-11-17 收市后用 00700、00005、09988、02800、01810、00001、
// 00204（停牌）、00232（长期停牌）等真实响应核对（样例见 testdata/tencent_hk_20261117.txt）：
// 每手股数 00700 是 100、00005 是 400、02800 是 500、01810 是 200，与港交所公布的一致。
// 上游不认识或已退市的代码（例如 03333）不返回任何行。
// 2026-11-18 盘中实测（两次请求、各 9 只，相隔 22 秒）：第 30 字段是这只标的最后一笔成交的时间，不随快照刷新
// （00027 两次都是 09:42:43），所以 Trade 不拿它当报价时间；第 9、19 字段盘中都等于现价，第 10、20 字段（买量、卖量）为 0，
// 五档其余位置全是 0——r_hk 没有真实盘口，模拟撮合只能按现价。第 40 字段对正常交易的标的为空。
const (
	hkFieldCode      = 2
	hkFieldLast      = 3
	hkFieldPrevClose = 4
	hkFieldBid       = 9
	hkFieldAsk       = 19
	hkFieldTime      = 30 // 最后一笔成交的时间，2006/01/02 15:04:05，香港时间
	hkFieldStatus    = 40 // 空：正常；S：停牌
	hkFieldLotSize   = 60 // 每手股数
	hkMinFields      = 61
)

// hkTimeLayout 是腾讯港股快照的行情时间格式。香港时间与北京时间相同（UTC+8，没有夏令时）。
const hkTimeLayout = "2006/01/02 15:04:05"

// ParseTencentHK 解析一次港股快照响应，规则与 ParseTencent 相同：某一只的行格式不对时跳过这一行、记日志，其他照常返回。
// 每手股数读不出来（不是正整数）时 LotSize 为 0，由调用方按“取不到每手股数”处理，不猜。
func ParseTencentHK(body []byte) []Quote {
	var quotes []Quote
	for _, line := range bytes.Split(body, []byte(";")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		quote, ok, err := parseTencentHKLine(line)
		if err != nil {
			log.Printf("stockquote: 跳过一行腾讯港股快照：%v", err)
			continue
		}
		if ok {
			quotes = append(quotes, quote)
		}
	}
	return quotes
}

func parseTencentHKLine(line []byte) (Quote, bool, error) {
	name, value, ok := bytes.Cut(line, []byte("="))
	if !ok || !bytes.HasPrefix(name, []byte("v_")) {
		return Quote{}, false, fmt.Errorf("%w：腾讯港股快照行格式不对", ErrProtocol)
	}
	symbol := string(bytes.TrimPrefix(name, []byte("v_")))
	value = bytes.Trim(value, `"`)
	if strings.HasPrefix(symbol, "pv_none_match") || len(value) <= 2 {
		return Quote{}, false, nil
	}
	code, isHK := strings.CutPrefix(symbol, hkTencentPrefix)
	if !isHK {
		return Quote{}, false, fmt.Errorf("%w：腾讯港股快照的代码 %q 不是 %s 开头", ErrProtocol, symbol, hkTencentPrefix)
	}
	instrumentID, err := HKInstrumentID(code)
	if err != nil {
		return Quote{}, false, fmt.Errorf("%w：%v", ErrProtocol, err)
	}
	fields := splitGBK(value, '~')
	if len(fields) < hkMinFields {
		return Quote{}, false, fmt.Errorf("%w：腾讯港股快照 %s 只有 %d 个字段", ErrProtocol, symbol, len(fields))
	}
	if fields[hkFieldCode] != code {
		return Quote{}, false, fmt.Errorf("%w：腾讯港股快照 %s 的代码字段是 %q", ErrProtocol, symbol, fields[hkFieldCode])
	}
	at, err := time.ParseInLocation(hkTimeLayout, fields[hkFieldTime], shanghai)
	if err != nil {
		return Quote{}, false, fmt.Errorf("%w：腾讯港股快照 %s 的行情时间 %q", ErrProtocol, symbol, fields[hkFieldTime])
	}
	// 只核对过 S（停牌）；其他非空状态含义不明，同样按不能交易处理。
	quote := Quote{InstrumentID: instrumentID, Time: at.UTC(), Halted: strings.TrimSpace(fields[hkFieldStatus]) != ""}
	for _, item := range []struct {
		target *string
		index  int
	}{
		{&quote.Last, hkFieldLast}, {&quote.PrevClose, hkFieldPrevClose},
		{&quote.Bid, hkFieldBid}, {&quote.Ask, hkFieldAsk},
	} {
		text, err := positiveDecimal(fields[item.index])
		if err != nil {
			return Quote{}, false, fmt.Errorf("%w：腾讯港股快照 %s 第 %d 个字段：%v", ErrProtocol, symbol, item.index, err)
		}
		*item.target = text
	}
	if lot, err := strconv.ParseInt(strings.TrimSpace(fields[hkFieldLotSize]), 10, 64); err == nil && lot > 0 {
		quote.LotSize = lot
	}
	return quote, true, nil
}

// SnapshotHK 取一批港股的实时快照，超过 TencentBatchLimit 只时分批请求；规则与 Snapshot 相同。
func (c TencentClient) SnapshotHK(ctx context.Context, instrumentIDs []string) (map[string]Quote, error) {
	result := make(map[string]Quote, len(instrumentIDs))
	for start := 0; start < len(instrumentIDs); start += TencentBatchLimit {
		end := min(start+TencentBatchLimit, len(instrumentIDs))
		symbols := make([]string, 0, end-start)
		for _, instrumentID := range instrumentIDs[start:end] {
			symbol, err := HKTencentSymbol(instrumentID)
			if err != nil {
				return nil, err
			}
			symbols = append(symbols, symbol)
		}
		body, err := c.fetch(ctx, symbols)
		if err != nil {
			return nil, err
		}
		received := time.Now().UTC()
		for _, quote := range ParseTencentHK(body) {
			if quote.Time.After(received) {
				quote.Time = received
			}
			result[quote.InstrumentID] = quote
		}
	}
	return result, nil
}
