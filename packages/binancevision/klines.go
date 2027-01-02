package binancevision

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// KlineRow 是从 Binance Vision klines CSV 解析并归一化后的单根 K 线。
type KlineRow struct {
	BarStart            time.Time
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

// KlineScanner 流式逐行读取 Binance Vision klines CSV（自动兼容无表头现货 13 位毫秒/16 位微秒与带表头 U 本位永续 CSV）。
type KlineScanner struct {
	reader  *csv.Reader
	line    int
	started bool
}

// NewKlineScanner 创建流式 K 线 CSV 扫描器。
func NewKlineScanner(r io.Reader) *KlineScanner {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.ReuseRecord = true
	return &KlineScanner{reader: cr}
}

// Next 读取下一根 K 线；读尽时返回 io.EOF。
func (s *KlineScanner) Next() (KlineRow, error) {
	for {
		record, err := s.reader.Read()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return KlineRow{}, io.EOF
			}
			return KlineRow{}, fmt.Errorf("读取 klines CSV 第 %d 行失败: %w", s.line+1, err)
		}
		s.line++
		if isBlankRecord(record) {
			continue
		}
		if !s.started {
			s.started = true
			firstCell := strings.TrimSpace(strings.TrimPrefix(record[0], "\xef\xbb\xbf"))
			record[0] = firstCell
			if strings.EqualFold(firstCell, "open_time") {
				continue
			}
		}
		row, parseErr := parseKlineRecord(record)
		if parseErr != nil {
			return KlineRow{}, fmt.Errorf("klines CSV 第 %d 行: %w", s.line, parseErr)
		}
		return row, nil
	}
}

func parseKlineRecord(record []string) (KlineRow, error) {
	if len(record) < 11 {
		return KlineRow{}, fmt.Errorf("列数不足，期望至少 11 列，实际 %d 列", len(record))
	}
	openMS, err := NormalizeOpenTimeMS(record[0])
	if err != nil {
		return KlineRow{}, err
	}
	closeMS, err := NormalizeTimestampMS(record[6])
	if err != nil {
		return KlineRow{}, fmt.Errorf("close_time: %w", err)
	}
	if closeMS < openMS {
		return KlineRow{}, fmt.Errorf("close_time (%d) 早于 open_time (%d)", closeMS, openMS)
	}

	openVal, err := parsePositiveFloat("open", record[1])
	if err != nil {
		return KlineRow{}, err
	}
	highVal, err := parsePositiveFloat("high", record[2])
	if err != nil {
		return KlineRow{}, err
	}
	lowVal, err := parsePositiveFloat("low", record[3])
	if err != nil {
		return KlineRow{}, err
	}
	closeVal, err := parsePositiveFloat("close", record[4])
	if err != nil {
		return KlineRow{}, err
	}
	if highVal < max(openVal, closeVal, lowVal) {
		return KlineRow{}, fmt.Errorf("high (%g) 小于 open/close/low", highVal)
	}
	if lowVal > min(openVal, closeVal, highVal) {
		return KlineRow{}, fmt.Errorf("low (%g) 大于 open/close/high", lowVal)
	}

	vol, err := parseNonNegFloat("volume", record[5])
	if err != nil {
		return KlineRow{}, err
	}
	quoteVol, err := parseNonNegFloat("quote_volume", record[7])
	if err != nil {
		return KlineRow{}, err
	}
	trades, err := parseNonNegInt("trade_count", record[8])
	if err != nil {
		return KlineRow{}, err
	}
	takerVol, err := parseNonNegFloat("taker_buy_volume", record[9])
	if err != nil {
		return KlineRow{}, err
	}
	takerQuoteVol, err := parseNonNegFloat("taker_buy_quote_volume", record[10])
	if err != nil {
		return KlineRow{}, err
	}

	return KlineRow{
		BarStart:            time.UnixMilli(openMS).UTC(),
		CloseTime:           time.UnixMilli(closeMS).UTC(),
		Open:                openVal,
		High:                highVal,
		Low:                 lowVal,
		Close:               closeVal,
		Volume:              vol,
		QuoteVolume:         quoteVol,
		TradeCount:          trades,
		TakerBuyVolume:      takerVol,
		TakerBuyQuoteVolume: takerQuoteVol,
	}, nil
}

// ReadKlines 从 CSV 流读取全部 K 线并按 BarStart 升序去重（相同 BarStart 后出现的记录覆盖先出现的记录）。
func ReadKlines(r io.Reader) ([]KlineRow, error) {
	scanner := NewKlineScanner(r)
	var rows []KlineRow
	for {
		row, err := scanner.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return SortAndDedupKlines(rows), nil
}

// ReadKlinesZip 从本地 ZIP 文件（可选核验 checksumPath）流式读取全部 K 线。
func ReadKlinesZip(zipPath, checksumPath string) ([]KlineRow, error) {
	rc, err := OpenZipCSVFile(zipPath, checksumPath)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return ReadKlines(rc)
}

// SortAndDedupKlines 对 K 线切片按 BarStart 严格升序排列并去重（相同 BarStart 保留后出现的记录）。
func SortAndDedupKlines(rows []KlineRow) []KlineRow {
	if len(rows) <= 1 {
		return rows
	}
	byStart := make(map[int64]KlineRow, len(rows))
	for _, row := range rows {
		byStart[row.BarStart.UTC().UnixMilli()] = row
	}
	out := make([]KlineRow, 0, len(byStart))
	for _, row := range byStart {
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].BarStart.Before(out[j].BarStart)
	})
	return out
}

func isBlankRecord(record []string) bool {
	if len(record) == 0 {
		return true
	}
	if len(record) == 1 && strings.TrimSpace(strings.TrimPrefix(record[0], "\xef\xbb\xbf")) == "" {
		return true
	}
	return false
}

func parsePositiveFloat(label, raw string) (float64, error) {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || !(v > 0) {
		return 0, fmt.Errorf("字段 %s 非正或非法数值: %q", label, raw)
	}
	return v, nil
}

func parseNonNegFloat(label, raw string) (float64, error) {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, fmt.Errorf("字段 %s 负数或非法数值: %q", label, raw)
	}
	return v, nil
}

func parseNonNegInt(label, raw string) (int64, error) {
	text := strings.TrimSpace(raw)
	v, err := strconv.ParseInt(text, 10, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("字段 %s 负数或非法整数: %q", label, raw)
	}
	return v, nil
}

func parseFiniteFloat(label, raw string) (float64, error) {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("字段 %s 非有限数值: %q", label, raw)
	}
	return v, nil
}
