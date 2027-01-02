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

// MetricsStep 是 Binance Vision U 本位永续日度 metrics 文件固定的采样粒度（5 分钟）。
const MetricsStep = 5 * time.Minute

// MetricsRow 是从 Binance Vision U 本位永续日度 metrics CSV 解析并对齐后的 5m 持仓量与多空比记录。
//
// 字段语义严格对齐 MooX 线上币安合约附加列（modules/collector/internal/sources/binance/oi.go）：
//   - create_time 是该 5m 周期收盘采样时刻（barEnd），允许 ±10s 系统时钟抖动；
//   - BarStart = BarEnd - 5m，对应 K 线开盘时刻 data_time，严禁不减 5m 挂到下一根导致前视偏差；
//   - 单列为空单元格时指针为 nil（落库/导出留空缺失，绝不伪造 0）。
type MetricsRow struct {
	BarStart           time.Time
	BarEnd             time.Time
	RawCreateTime      time.Time
	Symbol             string
	OpenInterest       *float64 // open_interest <- sum_open_interest
	OIValue            *float64 // oi_value <- sum_open_interest_value
	LSAccountRatio     *float64 // ls_account_ratio <- count_long_short_ratio
	TopLSAccountRatio  *float64 // top_ls_account_ratio <- count_toptrader_long_short_ratio
	TopLSPositionRatio *float64 // top_ls_position_ratio <- sum_toptrader_long_short_ratio
}

type metricsColumns struct {
	createTime  int
	symbol      int
	oi          int
	oiValue     int
	lsAccount   int
	topAccount  int
	topPosition int
}

// ReadMetrics 解析 Binance Vision 日度 metrics CSV，对乱序行按对齐后的 BarStart 升序排列并去重。
// expectedSymbol 非空时严格校验每行 symbol 列与期望交易对（如 BTCUSDT）一致。
func ReadMetrics(r io.Reader, expectedSymbol string) ([]MetricsRow, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.ReuseRecord = true

	expectedSymbol = strings.ToUpper(strings.TrimSpace(expectedSymbol))
	var cols metricsColumns
	hasHeader := false
	line := 0
	var rows []MetricsRow

	for {
		record, err := cr.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("读取 metrics CSV 第 %d 行失败: %w", line+1, err)
		}
		line++
		if isBlankRecord(record) {
			continue
		}
		if !hasHeader {
			parsedCols, hdrErr := parseMetricsHeader(record)
			if hdrErr != nil {
				return nil, fmt.Errorf("metrics CSV 表头非法: %w", hdrErr)
			}
			cols = parsedCols
			hasHeader = true
			continue
		}
		row, parseErr := parseMetricsRecord(record, cols, expectedSymbol)
		if parseErr != nil {
			return nil, fmt.Errorf("metrics CSV 第 %d 行: %w", line, parseErr)
		}
		rows = append(rows, row)
	}
	if !hasHeader {
		return nil, errors.New("metrics CSV 为空（缺少表头）")
	}
	return SortAndDedupMetrics(rows), nil
}

// ReadMetricsZip 从本地 metrics 日度 ZIP 文件（可选核验 checksumPath）流式读取并对齐 5m OI 与多空比记录。
func ReadMetricsZip(zipPath, checksumPath, expectedSymbol string) ([]MetricsRow, error) {
	rc, err := OpenZipCSVFile(zipPath, checksumPath)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return ReadMetrics(rc, expectedSymbol)
}

func parseMetricsHeader(header []string) (metricsColumns, error) {
	cols := metricsColumns{
		createTime:  -1,
		symbol:      -1,
		oi:          -1,
		oiValue:     -1,
		lsAccount:   -1,
		topAccount:  -1,
		topPosition: -1,
	}
	for idx, raw := range header {
		name := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(raw, "\xef\xbb\xbf")))
		switch name {
		case "create_time":
			cols.createTime = idx
		case "symbol":
			cols.symbol = idx
		case "sum_open_interest":
			cols.oi = idx
		case "sum_open_interest_value":
			cols.oiValue = idx
		case "count_long_short_ratio":
			cols.lsAccount = idx
		case "count_toptrader_long_short_ratio":
			cols.topAccount = idx
		case "sum_toptrader_long_short_ratio":
			cols.topPosition = idx
		}
	}
	if cols.createTime < 0 {
		return cols, fmt.Errorf("缺少 create_time 列（表头 %v）", header)
	}
	var missing []string
	for _, req := range []struct {
		name string
		idx  int
	}{
		{"sum_open_interest", cols.oi},
		{"sum_open_interest_value", cols.oiValue},
		{"count_long_short_ratio", cols.lsAccount},
		{"count_toptrader_long_short_ratio", cols.topAccount},
		{"sum_toptrader_long_short_ratio", cols.topPosition},
	} {
		if req.idx < 0 {
			missing = append(missing, req.name)
		}
	}
	if len(missing) > 0 {
		return cols, fmt.Errorf("缺少必填 OI/多空比指标列 %s（表头 %v）", strings.Join(missing, ", "), header)
	}
	return cols, nil
}

func parseMetricsRecord(record []string, cols metricsColumns, expectedSymbol string) (MetricsRow, error) {
	if cols.createTime >= len(record) {
		return MetricsRow{}, errors.New("缺少 create_time 字段值")
	}
	rawTS, err := parseMetricsTime(record[cols.createTime])
	if err != nil {
		return MetricsRow{}, fmt.Errorf("create_time %q: %w", record[cols.createTime], err)
	}
	barEnd, ok := AlignFuturesDataBarEnd(rawTS, MetricsStep)
	if !ok {
		return MetricsRow{}, fmt.Errorf("create_time %s 偏离 5m 周期网格超过抖动容差 ±%dms",
			rawTS.UTC().Format(time.RFC3339Nano), FuturesDataMaxJitterMS(MetricsStep))
	}
	barStart := barEnd.Add(-MetricsStep)

	symbol := ""
	if cols.symbol >= 0 && cols.symbol < len(record) {
		symbol = strings.ToUpper(strings.TrimSpace(record[cols.symbol]))
	}
	if expectedSymbol != "" && symbol != "" && symbol != expectedSymbol {
		return MetricsRow{}, fmt.Errorf("symbol 列 %q 与期望合约 %q 不一致", symbol, expectedSymbol)
	}

	readOptionalNonNeg := func(idx int, label string) (*float64, error) {
		if idx < 0 || idx >= len(record) {
			return nil, nil
		}
		cell := strings.TrimSpace(record[idx])
		if cell == "" {
			return nil, nil
		}
		val, parseErr := parseNonNegFloat(label, cell)
		if parseErr != nil {
			return nil, parseErr
		}
		return &val, nil
	}

	oi, err := readOptionalNonNeg(cols.oi, "sum_open_interest")
	if err != nil {
		return MetricsRow{}, err
	}
	oiVal, err := readOptionalNonNeg(cols.oiValue, "sum_open_interest_value")
	if err != nil {
		return MetricsRow{}, err
	}
	lsAcc, err := readOptionalNonNeg(cols.lsAccount, "count_long_short_ratio")
	if err != nil {
		return MetricsRow{}, err
	}
	topAcc, err := readOptionalNonNeg(cols.topAccount, "count_toptrader_long_short_ratio")
	if err != nil {
		return MetricsRow{}, err
	}
	topPos, err := readOptionalNonNeg(cols.topPosition, "sum_toptrader_long_short_ratio")
	if err != nil {
		return MetricsRow{}, err
	}

	return MetricsRow{
		BarStart:           barStart,
		BarEnd:             barEnd,
		RawCreateTime:      rawTS,
		Symbol:             symbol,
		OpenInterest:       oi,
		OIValue:            oiVal,
		LSAccountRatio:     lsAcc,
		TopLSAccountRatio:  topAcc,
		TopLSPositionRatio: topPos,
	}, nil
}

func parseMetricsTime(raw string) (time.Time, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return time.Time{}, errors.New("时间为空")
	}
	if _, intErr := strconv.ParseInt(text, 10, 64); intErr == nil {
		ms, err := NormalizeTimestampMS(text)
		if err != nil {
			return time.Time{}, err
		}
		return time.UnixMilli(ms).UTC(), nil
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		time.RFC3339Nano,
		time.RFC3339,
	} {
		if strings.HasPrefix(layout, "2006-01-02 15:04:05") {
			if ts, err := time.ParseInLocation(layout, text, time.UTC); err == nil {
				return ts.UTC(), nil
			}
			continue
		}
		if ts, err := time.Parse(layout, text); err == nil {
			return ts.UTC(), nil
		}
	}
	return time.Time{}, errors.New("无法识别的 create_time 时间格式")
}

// SortAndDedupMetrics 对乱序与重复的 metrics 行按对齐后的开盘时刻 BarStart 严格升序排序并去重
// （同一 BarStart 出现多次时保留后出现的记录，与线上采集覆盖语义一致）。
func SortAndDedupMetrics(rows []MetricsRow) []MetricsRow {
	if len(rows) <= 1 {
		return rows
	}
	byStart := make(map[int64]MetricsRow, len(rows))
	for _, row := range rows {
		byStart[row.BarStart.UTC().UnixMilli()] = row
	}
	out := make([]MetricsRow, 0, len(byStart))
	for _, row := range byStart {
		out = append(out, row)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].BarStart.Before(out[j].BarStart)
	})
	return out
}
