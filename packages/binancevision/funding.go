package binancevision

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"
)

// FundingRateRow 是从 Binance Vision U 本位永续月度 fundingRate CSV 解析出的单条资金费率结算记录。
type FundingRateRow struct {
	FundingTime   time.Time
	IntervalHours int
	Rate          float64
}

// ReadFundingRates 解析 Binance Vision fundingRate CSV（支持官方表头 calc_time,funding_interval_hours,last_funding_rate 或无表头 3 列格式），
// 返回按结算时刻升序去重后的记录列表。
func ReadFundingRates(r io.Reader) ([]FundingRateRow, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.ReuseRecord = true

	timeIdx := 0
	intervalIdx := 1
	rateIdx := 2
	started := false
	line := 0
	var rows []FundingRateRow

	for {
		record, err := cr.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("读取 fundingRate CSV 第 %d 行失败: %w", line+1, err)
		}
		line++
		if isBlankRecord(record) {
			continue
		}
		if !started {
			started = true
			firstCell := strings.TrimSpace(strings.TrimPrefix(record[0], "\xef\xbb\xbf"))
			record[0] = firstCell
			if _, tsErr := strconv.ParseInt(firstCell, 10, 64); tsErr != nil {
				tPos, iPos, rPos, hdrErr := parseFundingHeader(record)
				if hdrErr != nil {
					return nil, fmt.Errorf("fundingRate CSV 表头非法: %w", hdrErr)
				}
				timeIdx, intervalIdx, rateIdx = tPos, iPos, rPos
				continue
			}
		}
		row, parseErr := parseFundingRecord(record, timeIdx, intervalIdx, rateIdx)
		if parseErr != nil {
			return nil, fmt.Errorf("fundingRate CSV 第 %d 行: %w", line, parseErr)
		}
		rows = append(rows, row)
	}
	return SortAndDedupFundingRates(rows), nil
}

// ReadFundingRatesZip 从本地 fundingRate 月度 ZIP 文件（可选核验 checksumPath）流式读取资金费率记录。
func ReadFundingRatesZip(zipPath, checksumPath string) ([]FundingRateRow, error) {
	rc, err := OpenZipCSVFile(zipPath, checksumPath)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return ReadFundingRates(rc)
}

func parseFundingHeader(header []string) (timeIdx, intervalIdx, rateIdx int, err error) {
	timeIdx, intervalIdx, rateIdx = -1, -1, -1
	for idx, raw := range header {
		col := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(raw, "\xef\xbb\xbf")))
		switch col {
		case "calc_time", "funding_time":
			timeIdx = idx
		case "funding_interval_hours":
			intervalIdx = idx
		case "last_funding_rate", "funding_rate":
			rateIdx = idx
		}
	}
	if timeIdx < 0 || rateIdx < 0 {
		return 0, 0, 0, fmt.Errorf("缺少必填列 calc_time 或 last_funding_rate（实际表头 %v）", header)
	}
	return timeIdx, intervalIdx, rateIdx, nil
}

func parseFundingRecord(record []string, timeIdx, intervalIdx, rateIdx int) (FundingRateRow, error) {
	needMax := max(timeIdx, rateIdx, intervalIdx)
	if len(record) <= needMax {
		return FundingRateRow{}, fmt.Errorf("列数不足，期望至少 %d 列，实际 %d 列", needMax+1, len(record))
	}
	ms, err := NormalizeTimestampMS(record[timeIdx])
	if err != nil {
		return FundingRateRow{}, fmt.Errorf("calc_time: %w", err)
	}
	rate, err := parseFiniteFloat("last_funding_rate", record[rateIdx])
	if err != nil {
		return FundingRateRow{}, err
	}
	intervalHours := 0
	if intervalIdx >= 0 {
		rawInterval := strings.TrimSpace(record[intervalIdx])
		if rawInterval != "" {
			v, parseErr := strconv.Atoi(rawInterval)
			if parseErr != nil || v <= 0 {
				return FundingRateRow{}, fmt.Errorf("字段 funding_interval_hours 非正或非法整数: %q", rawInterval)
			}
			intervalHours = v
		}
	}
	return FundingRateRow{
		FundingTime:   time.UnixMilli(ms).UTC(),
		IntervalHours: intervalHours,
		Rate:          rate,
	}, nil
}

// SortAndDedupFundingRates 按结算毫秒时间戳严格升序排列并去重（相同结算毫秒保留后出现的记录）。
func SortAndDedupFundingRates(rows []FundingRateRow) []FundingRateRow {
	if len(rows) <= 1 {
		return rows
	}
	byMS := make(map[int64]FundingRateRow, len(rows))
	for _, row := range rows {
		byMS[row.FundingTime.UTC().UnixMilli()] = row
	}
	out := make([]FundingRateRow, 0, len(byMS))
	for _, row := range byMS {
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].FundingTime.Before(out[j].FundingTime)
	})
	return out
}

const (
	// fundingRegularMaxOffsetMS 是常规资金费结算相对整点的最大毫秒偏移（实测币安常规结算尾数 <= 50ms，留 500ms 容差）。
	fundingRegularMaxOffsetMS int64 = 500
	// fundingSpecialMaxOffsetMS 是股票类永续合约（如 NVDAUSDT/AAPLUSDT/SPYUSDT）分红调整（rateType=Special）
	// 相对同小时整点的最大毫秒偏移（实测落在整点后 +1001~1002ms，取 (500ms, 5000ms] 窗口）。
	fundingSpecialMaxOffsetMS int64 = 5000
)

// FilterFundingSpecialRates 过滤股票类永续合约在 Binance Vision 无 rateType 列 CSV 中混入的分红调整（Special Rate）记录：
//   - 与现网 sources/binance/funding.go 跳过 rateType=Special 保持一致；
//   - 同一 UTC 小时内仅 1 条记录时原样保留；
//   - 同一 UTC 小时内存在 2 条记录，且第 1 条落在整点附近 [0, 500ms]（常规结算）、第 2 条落在 (500ms, 5000ms]（延迟约 1 秒的分红调整）时，
//     自动剔除该 Special 分红调整记录并计入 removedSpecial；
//   - 同一 UTC 小时内若出现其他无法归类的多条结算记录，直接返回错误，绝不盲目累加污染因子。
func FilterFundingSpecialRates(rows []FundingRateRow) (filtered []FundingRateRow, removedSpecial int, err error) {
	sorted := SortAndDedupFundingRates(rows)
	if len(sorted) <= 1 {
		return sorted, 0, nil
	}
	filtered = make([]FundingRateRow, 0, len(sorted))
	for i := 0; i < len(sorted); {
		hourStart := sorted[i].FundingTime.UTC().Truncate(time.Hour)
		j := i + 1
		for j < len(sorted) && sorted[j].FundingTime.UTC().Truncate(time.Hour).Equal(hourStart) {
			j++
		}
		bucket := sorted[i:j]
		i = j
		if len(bucket) == 1 {
			filtered = append(filtered, bucket[0])
			continue
		}
		if len(bucket) == 2 {
			off0 := bucket[0].FundingTime.UTC().Sub(hourStart).Milliseconds()
			off1 := bucket[1].FundingTime.UTC().Sub(hourStart).Milliseconds()
			if off0 >= 0 && off0 <= fundingRegularMaxOffsetMS &&
				off1 > fundingRegularMaxOffsetMS && off1 <= fundingSpecialMaxOffsetMS {
				filtered = append(filtered, bucket[0])
				removedSpecial++
				continue
			}
			return nil, 0, fmt.Errorf(
				"同一 UTC 小时 %s 出现多条无法归类的资金费率记录（%s 偏移 +%dms，%s 偏移 +%dms），拒绝盲目累加",
				hourStart.Format(time.RFC3339),
				bucket[0].FundingTime.UTC().Format(time.RFC3339Nano), off0,
				bucket[1].FundingTime.UTC().Format(time.RFC3339Nano), off1,
			)
		}
		return nil, 0, fmt.Errorf(
			"同一 UTC 小时 %s 出现 %d 条资金费率记录，拒绝盲目累加",
			hourStart.Format(time.RFC3339), len(bucket),
		)
	}
	return filtered, removedSpecial, nil
}
