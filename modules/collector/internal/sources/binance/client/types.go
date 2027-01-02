package binance

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

// ErrMalformedResponse 表示币安接口返回了字段缺失或数值非法的响应行。
var ErrMalformedResponse = errors.New("币安响应格式异常")

// KlineRequest 是向币安请求 K 线的参数。
type KlineRequest struct {
	Symbol    string
	Interval  string
	Limit     int
	StartTime time.Time
	EndTime   time.Time
}

// Kline 是币安返回的单根原始 K 线（数值已解析为 float64）。
type Kline struct {
	OpenTime            time.Time
	CloseTime           time.Time
	Open                float64
	High                float64
	Low                 float64
	Close               float64
	Volume              float64
	QuoteVolume         float64
	TradeCount          int64
	TakerBuyVolume      float64
	TakerBuyQuoteVolume float64
}

// SymbolInfo 是币安 exchangeInfo 解码出的交易对元数据。
type SymbolInfo struct {
	Symbol     string
	BaseAsset  string
	QuoteAsset string
	Status     string
	MinQty     string
	MaxQty     string
	TickSize   string
	LotSize    string
	// Pair 是永续合约的标的交易对（推送按它订阅），现货为空。
	Pair string
	// ContractType 是合约类型原值（PERPETUAL、TRADIFI_PERPETUAL……），现货为空。
	ContractType string
	// TradingStatus 是交易所给的原始交易状态（TRADING、BREAK、HALT、DELIVERING……）；
	// 币安现货盘前交易对原始 status 为 TRADING 但 permissionSets 含 PRE_MARKET，转换时改记为 PRE_MARKET。
	// 不在 SymbolInfo 上保留原始 PermissionSets：线上现货每条含两百余个 TRD_GRP_* 字符串，保留会显著放大 SCF 内存。
	TradingStatus string
}

// 币安 U 本位合约里属于永续的合约类型：普通永续、股票类永续（股票、ETF、商品等传统资产），以及各自下架流程中的写法。
const (
	contractPerpetual       = "PERPETUAL"
	contractTradFiPerpetual = "TRADIFI_PERPETUAL"
	contractDelivering      = "_DELIVERING"
)

// IsPerpetual 报告合约类型是不是永续（含股票类永续与下架流程中的 *_DELIVERING）；季度合约不是。
func IsPerpetual(contractType string) bool {
	base := strings.TrimSuffix(contractType, contractDelivering)
	return base == contractPerpetual || base == contractTradFiPerpetual
}

// IsTradFiPerpetual 报告合约类型是不是股票类永续。
func IsTradFiPerpetual(contractType string) bool {
	return strings.TrimSuffix(contractType, contractDelivering) == contractTradFiPerpetual
}

const (
	tradingStatusTrading   = "TRADING"
	tradingStatusPreMarket = "PRE_MARKET"
)

// CandleStick 币安K线原始数据
// 币安返回的是数组格式：[openTime, open, high, low, close, volume, closeTime, quoteVolume, tradeCount, takerBuyVolume, takerBuyQuoteVolume, ignore]
type CandleStick struct {
	OpenTime            int64  // 开盘时间（毫秒）
	Open                string // 开盘价
	High                string // 最高价
	Low                 string // 最低价
	Close               string // 收盘价
	Volume              string // 成交量
	CloseTime           int64  // 收盘时间（毫秒）
	QuoteVolume         string // 成交额
	TradeCount          int64  // 成交笔数
	TakerBuyVolume      string // 主动买入成交量（第 9 列）
	TakerBuyQuoteVolume string // 主动买入成交额（第 10 列）
}

// UnmarshalJSON 自定义 JSON 解析（处理数组格式）
func (c *CandleStick) UnmarshalJSON(data []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("解析K线数组失败: %w", err)
	}

	if len(raw) < 11 {
		return fmt.Errorf("K线数据字段不足，期望至少11个，实际%d个", len(raw))
	}

	if err := json.Unmarshal(raw[0], &c.OpenTime); err != nil {
		return fmt.Errorf("解析 openTime 失败: %w", err)
	}
	if err := json.Unmarshal(raw[1], &c.Open); err != nil {
		return fmt.Errorf("解析 open 失败: %w", err)
	}
	if err := json.Unmarshal(raw[2], &c.High); err != nil {
		return fmt.Errorf("解析 high 失败: %w", err)
	}
	if err := json.Unmarshal(raw[3], &c.Low); err != nil {
		return fmt.Errorf("解析 low 失败: %w", err)
	}
	if err := json.Unmarshal(raw[4], &c.Close); err != nil {
		return fmt.Errorf("解析 close 失败: %w", err)
	}
	if err := json.Unmarshal(raw[5], &c.Volume); err != nil {
		return fmt.Errorf("解析 volume 失败: %w", err)
	}
	if err := json.Unmarshal(raw[6], &c.CloseTime); err != nil {
		return fmt.Errorf("解析 closeTime 失败: %w", err)
	}
	if err := json.Unmarshal(raw[7], &c.QuoteVolume); err != nil {
		return fmt.Errorf("解析 quoteVolume 失败: %w", err)
	}

	// tradeCount 可能是数字或字符串
	var tradeCount interface{}
	if err := json.Unmarshal(raw[8], &tradeCount); err != nil {
		return fmt.Errorf("解析 tradeCount 失败: %w", err)
	}
	switch v := tradeCount.(type) {
	case float64:
		c.TradeCount = int64(v)
	case string:
		tc, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return fmt.Errorf("转换 tradeCount 失败: %w", err)
		}
		c.TradeCount = tc
	default:
		return fmt.Errorf("未知的 tradeCount 类型: %T", tradeCount)
	}

	if err := json.Unmarshal(raw[9], &c.TakerBuyVolume); err != nil {
		return fmt.Errorf("解析 takerBuyVolume 失败: %w", err)
	}
	if err := json.Unmarshal(raw[10], &c.TakerBuyQuoteVolume); err != nil {
		return fmt.Errorf("解析 takerBuyQuoteVolume 失败: %w", err)
	}

	return nil
}

// ToKline 将原始数组行解析为强类型 Kline。
func (c *CandleStick) ToKline() (*Kline, error) {
	open, err := strconv.ParseFloat(strings.TrimSpace(c.Open), 64)
	if err != nil {
		return nil, fmt.Errorf("解析 open 数值失败: %w", err)
	}
	high, err := strconv.ParseFloat(strings.TrimSpace(c.High), 64)
	if err != nil {
		return nil, fmt.Errorf("解析 high 数值失败: %w", err)
	}
	low, err := strconv.ParseFloat(strings.TrimSpace(c.Low), 64)
	if err != nil {
		return nil, fmt.Errorf("解析 low 数值失败: %w", err)
	}
	closePrice, err := strconv.ParseFloat(strings.TrimSpace(c.Close), 64)
	if err != nil {
		return nil, fmt.Errorf("解析 close 数值失败: %w", err)
	}
	volume, err := strconv.ParseFloat(strings.TrimSpace(c.Volume), 64)
	if err != nil {
		return nil, fmt.Errorf("解析 volume 数值失败: %w", err)
	}
	quoteVolume, err := strconv.ParseFloat(strings.TrimSpace(c.QuoteVolume), 64)
	if err != nil {
		return nil, fmt.Errorf("解析 quoteVolume 数值失败: %w", err)
	}
	takerBuyVolume, err := parseNonNegativeFloat("takerBuyVolume", c.TakerBuyVolume)
	if err != nil {
		return nil, fmt.Errorf("解析 takerBuyVolume 数值失败: %w", err)
	}
	takerBuyQuoteVolume, err := parseNonNegativeFloat("takerBuyQuoteVolume", c.TakerBuyQuoteVolume)
	if err != nil {
		return nil, fmt.Errorf("解析 takerBuyQuoteVolume 数值失败: %w", err)
	}
	return &Kline{
		OpenTime:            time.UnixMilli(c.OpenTime),
		CloseTime:           time.UnixMilli(c.CloseTime),
		Open:                open,
		High:                high,
		Low:                 low,
		Close:               closePrice,
		Volume:              volume,
		QuoteVolume:         quoteVolume,
		TradeCount:          c.TradeCount,
		TakerBuyVolume:      takerBuyVolume,
		TakerBuyQuoteVolume: takerBuyQuoteVolume,
	}, nil
}

// IndexKline 是币安溢价指数或标记价格单根 K 线（无成交量与成交额）。
type IndexKline struct {
	OpenTime  time.Time
	CloseTime time.Time
	Open      float64
	High      float64
	Low       float64
	Close     float64
}

// IndexCandleStick 是币安 /fapi/v1/premiumIndexKlines 与 /fapi/v1/markPriceKlines 返回的数组行：
// [openTime, open, high, low, close, "0", closeTime, "0", 0, "0", "0", "0"]。
type IndexCandleStick struct {
	OpenTime  int64
	Open      string
	High      string
	Low       string
	Close     string
	CloseTime int64
}

// UnmarshalJSON 解析溢价指数/标记价格 K 线数组（至少包含到 closeTime 共 7 列）。
func (c *IndexCandleStick) UnmarshalJSON(data []byte) error {
	var raw []json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("%w: 解析指数 K 线数组失败: %v", ErrMalformedResponse, err)
	}
	if len(raw) < 7 {
		return fmt.Errorf("%w: 指数 K 线字段不足，期望至少 7 个，实际 %d 个", ErrMalformedResponse, len(raw))
	}
	if err := json.Unmarshal(raw[0], &c.OpenTime); err != nil {
		return fmt.Errorf("%w: 解析 openTime 失败: %v", ErrMalformedResponse, err)
	}
	if err := json.Unmarshal(raw[1], &c.Open); err != nil {
		return fmt.Errorf("%w: 解析 open 失败: %v", ErrMalformedResponse, err)
	}
	if err := json.Unmarshal(raw[2], &c.High); err != nil {
		return fmt.Errorf("%w: 解析 high 失败: %v", ErrMalformedResponse, err)
	}
	if err := json.Unmarshal(raw[3], &c.Low); err != nil {
		return fmt.Errorf("%w: 解析 low 失败: %v", ErrMalformedResponse, err)
	}
	if err := json.Unmarshal(raw[4], &c.Close); err != nil {
		return fmt.Errorf("%w: 解析 close 失败: %v", ErrMalformedResponse, err)
	}
	if err := json.Unmarshal(raw[6], &c.CloseTime); err != nil {
		return fmt.Errorf("%w: 解析 closeTime 失败: %v", ErrMalformedResponse, err)
	}
	return nil
}

// ToIndexKline 将原始数组行解析为强类型 IndexKline；requirePositiveClose 为真时要求收盘值严格为正（标记价格），
// 为假时允许负值与 0（溢价指数）。
func (c *IndexCandleStick) ToIndexKline(requirePositiveClose bool) (*IndexKline, error) {
	if c.OpenTime <= 0 || c.CloseTime < c.OpenTime {
		return nil, fmt.Errorf("%w: 指数 K 线时间戳无效（openTime=%d closeTime=%d）", ErrMalformedResponse, c.OpenTime, c.CloseTime)
	}
	parseFinite := func(label, raw string) (float64, error) {
		v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, fmt.Errorf("%w: 指数 K 线 %s 不是有限数值：%q", ErrMalformedResponse, label, raw)
		}
		return v, nil
	}
	open, err := parseFinite("open", c.Open)
	if err != nil {
		return nil, err
	}
	high, err := parseFinite("high", c.High)
	if err != nil {
		return nil, err
	}
	low, err := parseFinite("low", c.Low)
	if err != nil {
		return nil, err
	}
	closeVal, err := parseFinite("close", c.Close)
	if err != nil {
		return nil, err
	}
	if requirePositiveClose && !(closeVal > 0) {
		return nil, fmt.Errorf("%w: 标记价格 close 必须为正：%g", ErrMalformedResponse, closeVal)
	}
	return &IndexKline{
		OpenTime:  time.UnixMilli(c.OpenTime).UTC(),
		CloseTime: time.UnixMilli(c.CloseTime).UTC(),
		Open:      open,
		High:      high,
		Low:       low,
		Close:     closeVal,
	}, nil
}

// FuturesDataRequest 是币安 /futures/data/* 统计接口的查询参数。
type FuturesDataRequest struct {
	Symbol    string
	Period    string
	Limit     int
	StartTime time.Time
	EndTime   time.Time
}

// OpenInterestHistRecord 是 /futures/data/openInterestHist 返回的一条原始记录。
type OpenInterestHistRecord struct {
	Symbol               string `json:"symbol"`
	SumOpenInterest      string `json:"sumOpenInterest"`
	SumOpenInterestValue string `json:"sumOpenInterestValue"`
	Timestamp            int64  `json:"timestamp"`
}

// OpenInterestPoint 是解析校验后的单条持仓量记录（timestamp 为采样时刻，即所在周期收盘边界）。
type OpenInterestPoint struct {
	Timestamp    time.Time
	OpenInterest float64
	OIValue      float64
}

// ToPoint 将原始持仓量记录解析为强类型 OpenInterestPoint，拒绝非正时间戳或非法/负数数值。
func (r OpenInterestHistRecord) ToPoint() (OpenInterestPoint, error) {
	if r.Timestamp <= 0 {
		return OpenInterestPoint{}, fmt.Errorf("%w: 币安持仓量时间戳无效（timestamp=%d）", ErrMalformedResponse, r.Timestamp)
	}
	oi, err := parseNonNegativeFloat("sumOpenInterest", r.SumOpenInterest)
	if err != nil {
		return OpenInterestPoint{}, err
	}
	oiVal, err := parseNonNegativeFloat("sumOpenInterestValue", r.SumOpenInterestValue)
	if err != nil {
		return OpenInterestPoint{}, err
	}
	return OpenInterestPoint{
		Timestamp:    time.UnixMilli(r.Timestamp).UTC(),
		OpenInterest: oi,
		OIValue:      oiVal,
	}, nil
}

// LongShortRatioRecord 是 /futures/data/{global,top}LongShort*Ratio 返回的一条原始记录。
type LongShortRatioRecord struct {
	Symbol         string `json:"symbol"`
	LongShortRatio string `json:"longShortRatio"`
	Timestamp      int64  `json:"timestamp"`
}

// LongShortRatioPoint 是解析校验后的单条多空比记录（timestamp 为采样时刻，即所在周期收盘边界）。
type LongShortRatioPoint struct {
	Timestamp time.Time
	Ratio     float64
}

// ToPoint 将原始多空比记录解析为强类型 LongShortRatioPoint，拒绝非正时间戳或非法/负数数值。
func (r LongShortRatioRecord) ToPoint() (LongShortRatioPoint, error) {
	if r.Timestamp <= 0 {
		return LongShortRatioPoint{}, fmt.Errorf("%w: 币安多空比时间戳无效（timestamp=%d）", ErrMalformedResponse, r.Timestamp)
	}
	ratio, err := parseNonNegativeFloat("longShortRatio", r.LongShortRatio)
	if err != nil {
		return LongShortRatioPoint{}, err
	}
	return LongShortRatioPoint{
		Timestamp: time.UnixMilli(r.Timestamp).UTC(),
		Ratio:     ratio,
	}, nil
}

func parseNonNegativeFloat(label, raw string) (float64, error) {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, fmt.Errorf("%w: 币安合约统计字段 %s 非法：%q", ErrMalformedResponse, label, raw)
	}
	return v, nil
}

// APIError 币安 API 错误响应
type APIError struct {
	Code    int    `json:"code"`
	Message string `json:"msg"`
}

// ExchangeInfoResponse 交易所信息响应（现货和永续合约通用）
type ExchangeInfoResponse struct {
	Timezone   string          `json:"timezone"`
	ServerTime int64           `json:"serverTime"`
	Symbols    []SymbolInfoRaw `json:"symbols"`
}

// exchangeInfoSymbolRaw intentionally keeps only fields used by the symbol
// dataset. Binance's exchangeInfo response also contains large order-type,
// permission and filter arrays for every market. Decoding the symbols array
// one object at a time avoids retaining the complete response in a 64MB SCF.
type exchangeInfoSymbolRaw struct {
	Symbol         string         `json:"symbol"`
	Status         string         `json:"status"`
	BaseAsset      string         `json:"baseAsset"`
	QuoteAsset     string         `json:"quoteAsset"`
	ContractType   string         `json:"contractType"`
	Pair           string         `json:"pair"`
	Filters        []FilterInfo   `json:"filters"`
	PermissionSets PermissionSets `json:"permissionSets"`
}

func (s *exchangeInfoSymbolRaw) toSymbolInfo() *SymbolInfo {
	if s == nil {
		return nil
	}
	raw := SymbolInfoRaw{
		Symbol: s.Symbol, Status: s.Status, BaseAsset: s.BaseAsset,
		QuoteAsset: s.QuoteAsset, ContractType: s.ContractType,
		Pair: s.Pair, Filters: s.Filters, PermissionSets: s.PermissionSets,
	}
	return raw.ToSymbolInfo()
}

// countTrading 数正常交易（TRADING）的交易对，用于日志。
func countTrading(symbols []*SymbolInfo) int {
	n := 0
	for _, symbol := range symbols {
		if symbol != nil && symbol.TradingStatus == tradingStatusTrading {
			n++
		}
	}
	return n
}

// decodeExchangeInfo streams the large top-level symbols array. The callback
// decides which entries to retain; the raw entry, its filters, and its
// permissionSets become collectible before the next entry is decoded.
func decodeExchangeInfo(reader io.Reader, keep func(*exchangeInfoSymbolRaw) bool) (int, []*SymbolInfo, error) {
	decoder := json.NewDecoder(reader)
	start, err := decoder.Token()
	if err != nil {
		return 0, nil, fmt.Errorf("解析ExchangeInfo对象失败: %w", err)
	}
	if delimiter, ok := start.(json.Delim); !ok || delimiter != '{' {
		return 0, nil, fmt.Errorf("解析ExchangeInfo对象失败: 期望对象")
	}

	var total int
	var symbols []*SymbolInfo
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return total, nil, fmt.Errorf("解析ExchangeInfo字段失败: %w", err)
		}
		key, ok := keyToken.(string)
		if !ok {
			return total, nil, fmt.Errorf("解析ExchangeInfo字段失败: 字段名不是字符串")
		}
		if key != "symbols" {
			var ignored json.RawMessage
			if err := decoder.Decode(&ignored); err != nil {
				return total, nil, fmt.Errorf("跳过ExchangeInfo字段 %s 失败: %w", key, err)
			}
			continue
		}
		arrayStart, err := decoder.Token()
		if err != nil {
			return total, nil, fmt.Errorf("解析ExchangeInfo symbols 失败: %w", err)
		}
		if delimiter, ok := arrayStart.(json.Delim); !ok || delimiter != '[' {
			return total, nil, fmt.Errorf("解析ExchangeInfo symbols 失败: 期望数组")
		}
		for decoder.More() {
			var raw exchangeInfoSymbolRaw
			if err := decoder.Decode(&raw); err != nil {
				return total, nil, fmt.Errorf("解析ExchangeInfo symbol 失败: %w", err)
			}
			total++
			if keep != nil && !keep(&raw) {
				continue
			}
			if symbol := raw.toSymbolInfo(); symbol != nil {
				symbols = append(symbols, symbol)
			}
		}
		if _, err := decoder.Token(); err != nil {
			return total, nil, fmt.Errorf("结束ExchangeInfo symbols 失败: %w", err)
		}
	}
	if _, err := decoder.Token(); err != nil {
		return total, nil, fmt.Errorf("结束ExchangeInfo对象失败: %w", err)
	}
	return total, symbols, nil
}

// SymbolInfoRaw 交易对原始信息（币安格式）
type SymbolInfoRaw struct {
	Symbol             string         `json:"symbol"`
	Status             string         `json:"status"`
	BaseAsset          string         `json:"baseAsset"`
	BaseAssetPrecision int            `json:"baseAssetPrecision"`
	QuoteAsset         string         `json:"quoteAsset"`
	QuotePrecision     int            `json:"quotePrecision"`
	OrderTypes         []string       `json:"orderTypes"`
	Filters            []FilterInfo   `json:"filters"`
	Permissions        []string       `json:"permissions"`
	PermissionSets     PermissionSets `json:"permissionSets"`
	ContractType       string         `json:"contractType"`
	Pair               string         `json:"pair"`
}

// FilterInfo 交易规则过滤器
type FilterInfo struct {
	FilterType  string `json:"filterType"`
	MinPrice    string `json:"minPrice"`
	MaxPrice    string `json:"maxPrice"`
	TickSize    string `json:"tickSize"`
	MinQty      string `json:"minQty"`
	MaxQty      string `json:"maxQty"`
	StepSize    string `json:"stepSize"`
	MinNotional string `json:"minNotional"`
}

// PermissionSets 是币安交易对的权限组。现货返回二维数组 [["SPOT","PRE_MARKET"]]；
// 永续自 2026-12-18 起返回一维数组 ["GRID","COPY"]，一维时整体视为一组。
type PermissionSets [][]string

// UnmarshalJSON 同时接受二维与一维两种格式。
func (p *PermissionSets) UnmarshalJSON(data []byte) error {
	var groups [][]string
	if err := json.Unmarshal(data, &groups); err == nil {
		*p = groups
		return nil
	}
	var flat []string
	if err := json.Unmarshal(data, &flat); err != nil {
		return fmt.Errorf("permissionSets 既不是二维也不是一维字符串数组: %w", err)
	}
	if len(flat) == 0 {
		*p = nil
		return nil
	}
	*p = PermissionSets{flat}
	return nil
}

func hasPreMarketPermission(permissionSets PermissionSets) bool {
	for _, group := range permissionSets {
		for _, permission := range group {
			if strings.EqualFold(strings.TrimSpace(permission), tradingStatusPreMarket) {
				return true
			}
		}
	}
	return false
}

// ToSymbolInfo 转换为客户端 SymbolInfo 结构。
func (s *SymbolInfoRaw) ToSymbolInfo() *SymbolInfo {
	if s == nil {
		return nil
	}
	var minQty, maxQty, tickSize, lotSize string
	for _, filter := range s.Filters {
		switch filter.FilterType {
		case "LOT_SIZE":
			minQty = filter.MinQty
			maxQty = filter.MaxQty
			lotSize = filter.StepSize
		case "PRICE_FILTER":
			tickSize = filter.TickSize
		}
	}
	formattedSymbol := s.BaseAsset + "-" + s.QuoteAsset
	tradingStatus := strings.ToUpper(strings.TrimSpace(s.Status))
	if tradingStatus == tradingStatusTrading && hasPreMarketPermission(s.PermissionSets) {
		tradingStatus = tradingStatusPreMarket
	}
	status := "active"
	if tradingStatus != tradingStatusTrading {
		status = "inactive"
	}
	return &SymbolInfo{
		TradingStatus: tradingStatus,
		Symbol:        formattedSymbol,
		BaseAsset:     s.BaseAsset,
		QuoteAsset:    s.QuoteAsset,
		Status:        status,
		MinQty:        minQty,
		MaxQty:        maxQty,
		TickSize:      tickSize,
		LotSize:       lotSize,
		Pair:          strings.ToUpper(strings.TrimSpace(s.Pair)),
		ContractType:  strings.ToUpper(strings.TrimSpace(s.ContractType)),
	}
}
