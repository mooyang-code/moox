package command

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	archivepb "github.com/mooyang-code/moox/modules/archive/proto/archivegen"
	"github.com/mooyang-code/moox/modules/cli/internal/seriesformat"
	"github.com/mooyang-code/moox/modules/cli/internal/seriesimport/runner"
	"github.com/mooyang-code/moox/modules/cli/internal/setup/topology"
	factorpb "github.com/mooyang-code/moox/modules/factor/proto/factorgen"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/storagepolicy"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

func writeVisionZipAndChecksum(t *testing.T, dir, zipFileName, csvContent string) (zipPath, checksumPath string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	csvName := strings.TrimSuffix(zipFileName, ".zip") + ".csv"
	w, err := zw.Create(csvName)
	require.NoError(t, err)
	_, err = w.Write([]byte(csvContent))
	require.NoError(t, err)
	require.NoError(t, zw.Close())

	zipBytes := buf.Bytes()
	zipPath = filepath.Join(dir, zipFileName)
	require.NoError(t, os.WriteFile(zipPath, zipBytes, 0o644))

	sum := sha256.Sum256(zipBytes)
	checksumLine := fmt.Sprintf("%s  %s\n", hex.EncodeToString(sum[:]), zipFileName)
	checksumPath = zipPath + ".CHECKSUM"
	require.NoError(t, os.WriteFile(checksumPath, []byte(checksumLine), 0o644))
	return zipPath, checksumPath
}

func readGzipCSVRecords(t *testing.T, gzPath string) [][]string {
	t.Helper()
	f, err := os.Open(gzPath)
	require.NoError(t, err)
	defer f.Close()
	gr, err := gzip.NewReader(f)
	require.NoError(t, err)
	defer gr.Close()
	cr := csv.NewReader(gr)
	records, err := cr.ReadAll()
	require.NoError(t, err)
	return records
}

// TestBinanceVisionLocalDirSpotMsAndMicrosToImportPack 覆盖现货 2024（13 位毫秒）跨 2025（16 位微秒）无表头 klines 打包与 .CHECKSUM 校验。
func TestBinanceVisionLocalDirSpotMsAndMicrosToImportPack(t *testing.T) {
	srcDir := t.TempDir()
	spotDir := filepath.Join(srcDir, "data", "spot", "daily", "klines", "BTCUSDT", "5m")

	// 2024-12-31T23:55:00Z（13 位毫秒 1735689300000，close_time 1735689599999）
	writeVisionZipAndChecksum(t, spotDir, "BTCUSDT-5m-2024-12-31.zip",
		"1735689300000,93500.00,93600.00,93450.00,93550.00,12.500,1735689599999,1169375.00,420,7.250,678237.50,0\n")
	// 2025-01-01T00:00:00Z（16 位微秒 1735689600000000）与 00:05:00Z（1735689900000000）
	writeVisionZipAndChecksum(t, spotDir, "BTCUSDT-5m-2025-01-01.zip", strings.Join([]string{
		"1735689600000000,93550.00,93700.00,93500.00,93680.00,20.000,1735689899999999,1873600.00,610,11.400,1067952.00,0",
		"1735689900000000,93680.00,93800.00,93620.00,93750.00,15.000,1735690199999999,1406250.00,505,8.100,759375.00,0",
	}, "\n")+"\n")

	outDir := filepath.Join(t.TempDir(), "spot-pack")
	cmd := newImportBinanceVisionCommand()
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{
		"--market", "spot",
		"--space-id", "crypto",
		"--dataset-id", "dataset_spot_5m",
		"--frequency", "5m",
		"--source-dir", srcDir,
		"--output-dir", outDir,
	})
	require.NoError(t, cmd.Execute())

	var summary binanceVisionBuildSummary
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &summary))
	require.Equal(t, 3, summary.TotalRows)
	require.Equal(t, "venue:binance|market:spot|source:spot_http", summary.SeriesTag)
	require.Len(t, summary.Files, 1)
	require.Equal(t, "BTC-USDT", summary.Files[0].SubjectID)
	require.Equal(t, "2024-12-31T23:55:00Z", summary.Files[0].FirstUTC)
	require.Equal(t, "2025-01-01T00:05:00Z", summary.Files[0].LastUTC)

	records := readGzipCSVRecords(t, filepath.Join(outDir, "5m", "BTC-USDT.csv.gz"))
	require.Len(t, records, 4)
	require.Equal(t, []string{
		"data_time", "open", "high", "low", "close", "volume", "quote_volume",
		"trade_num", "taker_buy_volume", "taker_buy_quote_volume",
	}, records[0])
	require.Equal(t, "2024-12-31T23:55:00Z", records[1][0])
	require.Equal(t, "7.25", records[1][8])
	require.Equal(t, "678237.5", records[1][9])
	require.Equal(t, "2025-01-01T00:00:00Z", records[2][0])
	require.Equal(t, "11.4", records[2][8])
	require.Equal(t, "2025-01-01T00:05:00Z", records[3][0])

	// 生成的包必须能直接通过 loadImportPack + checkImportPackFiles + runner.Run DryRun 校验。
	pack, err := loadImportPack(outDir)
	require.NoError(t, err)
	validPaths, validEntries, problems := checkImportPackFiles(pack)
	require.Empty(t, problems)
	var fields []seriesformat.Field
	for _, col := range summary.Columns {
		ft := seriesformat.TypeDouble
		if col == "trade_num" {
			ft = seriesformat.TypeInt
		}
		fields = append(fields, seriesformat.Field{Name: col, Type: ft})
	}
	checked, err := runner.Run(t.Context(), runner.Request{
		Space: pack.SpaceID, Dataset: pack.DatasetID, Freq: pack.Freq, Paths: validPaths, Step: 5 * time.Minute, DryRun: true,
	}, runner.Meta{Fields: fields}, nil, nil)
	require.NoError(t, err)
	require.Empty(t, checkImportPack(pack, validEntries, checked, importPackLimits{
		Now: time.Date(2025, 1, 5, 0, 0, 0, 0, time.UTC), MinRows: 3,
	}))

	// --with-taker-buy=false 产出不含 taker_buy_* 的标准 7 列包，可直接匹配默认 7 列数据集。
	out7Dir := filepath.Join(t.TempDir(), "spot-7col-pack")
	cmd7 := newImportBinanceVisionCommand()
	cmd7.SetOut(io.Discard)
	cmd7.SetArgs([]string{
		"--market", "spot",
		"--dataset-id", "dataset_spot_7col",
		"--frequency", "5m",
		"--source-dir", srcDir,
		"--output-dir", out7Dir,
		"--with-taker-buy=false",
	})
	require.NoError(t, cmd7.Execute())
	rec7 := readGzipCSVRecords(t, filepath.Join(out7Dir, "5m", "BTC-USDT.csv.gz"))
	require.Equal(t, []string{"data_time", "open", "high", "low", "close", "volume", "quote_volume", "trade_num"}, rec7[0])

	// 现货不支持 --with-metrics 或 --with-funding。
	_, err = runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market: "spot", DatasetID: "dataset_spot_5m", Freq: "5m", SourceDir: srcDir, OutputDir: t.TempDir(), WithMetrics: true,
	}, io.Discard)
	require.ErrorContains(t, err, "不支持合并永续持仓量与多空比")

	// 篡改 .CHECKSUM 后必须拒绝。
	badChk := filepath.Join(spotDir, "BTCUSDT-5m-2025-01-01.zip.CHECKSUM")
	require.NoError(t, os.WriteFile(badChk, []byte(strings.Repeat("f", 64)+"  BTCUSDT-5m-2025-01-01.zip\n"), 0o644))
	_, err = runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market: "spot", DatasetID: "dataset_spot_5m", Freq: "5m", SourceDir: srcDir, OutputDir: t.TempDir(), VerifyChecksum: true,
	}, io.Discard)
	require.ErrorContains(t, err, "SHA-256")
}

// TestBinanceVisionLocalDirUMKlinesMetricsFundingAlignment 验证 U 本位永续带表头 klines + 乱序/重复/抖动 metrics（create_time - 5m -> bar_start）+ 月度 fundingRate 对齐 + 附加空列。
func TestBinanceVisionLocalDirUMKlinesMetricsFundingAlignment(t *testing.T) {
	srcDir := t.TempDir()
	klineDir := filepath.Join(srcDir, "data", "futures", "um", "daily", "klines", "BTCUSDT", "5m")
	metricsDir := filepath.Join(srcDir, "data", "futures", "um", "daily", "metrics", "BTCUSDT")
	fundingDir := filepath.Join(srcDir, "data", "futures", "um", "monthly", "fundingRate", "BTCUSDT")

	// 3 根 5m K 线：07:55、08:00、08:05（其中 08:00 触发一次资金费率结算）。
	writeVisionZipAndChecksum(t, klineDir, "BTCUSDT-5m-2024-06-01.zip", strings.Join([]string{
		"open_time,open,high,low,close,volume,close_time,quote_volume,count,taker_buy_volume,taker_buy_quote_volume,ignore",
		"1717228500000,67500,67600,67480,67550,100,1717228799999,6755000,1200,55,3715250,0",
		"1717228800000,67550,67700,67520,67680,150,1717229099999,10152000,1800,90,6091200,0",
		"1717229100000,67680,67720,67600,67650,120,1717229399999,8118000,1400,60,4059000,0",
	}, "\n")+"\n")

	// metrics 日包：故意乱序 + 重复行 + 采样时间抖动（08:05:04 在 ±10s 容差内对齐到 08:05:00 收盘 -> 对应 08:00:00 开盘那根 K 线！）。
	writeVisionZipAndChecksum(t, metricsDir, "BTCUSDT-metrics-2024-06-01.zip", strings.Join([]string{
		"create_time,symbol,sum_open_interest,sum_open_interest_value,count_toptrader_long_short_ratio,sum_toptrader_long_short_ratio,count_long_short_ratio,sum_taker_long_short_vol_ratio",
		"2024-06-01 08:10:00,BTCUSDT,82000.5,5547333825.0,1.92,,1.65,1.05",
		"2024-06-01 08:05:00,BTCUSDT,80000.0,5400000000.0,1.80,1.40,1.60,1.10",
		"2024-06-01 08:00:00,BTCUSDT,79500.25,5370241887.5,1.85,1.42,1.58,0.98",
		"2024-06-01 08:05:04,BTCUSDT,81234.5,5497950960.0,1.88,1.45,1.62,1.15",
	}, "\n")+"\n")

	// fundingRate 月包：2024-06-01 08:00:00.005Z。
	writeVisionZipAndChecksum(t, fundingDir, "BTCUSDT-fundingRate-2024-06.zip", strings.Join([]string{
		"calc_time,funding_interval_hours,last_funding_rate",
		"1717228800005,8,0.00012500",
	}, "\n")+"\n")

	outDir := filepath.Join(t.TempDir(), "um-pack")
	summary, err := runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market:         "um",
		SpaceID:        "crypto",
		DatasetID:      "dataset_um_5m",
		Freq:           "5m",
		Symbols:        []string{"BTC-USDT"},
		SourceDir:      srcDir,
		OutputDir:      outDir,
		WithTakerBuy:   true,
		WithMetrics:    true,
		WithFunding:    true,
		EmptyColumns:   []string{"premium_index,mark_basis"},
		VerifyChecksum: true,
	}, io.Discard)
	require.NoError(t, err)
	require.Equal(t, 3, summary.TotalRows)
	require.Equal(t, "venue:binance|market:swap|source:swap_http", summary.SeriesTag)
	require.Len(t, summary.Subjects, 1)
	require.Equal(t, 1, summary.Subjects[0].MetricsNullCounts["top_ls_position_ratio"])
	require.Equal(t, 0, summary.Subjects[0].MetricsNullCounts["open_interest"])

	records := readGzipCSVRecords(t, filepath.Join(outDir, "5m", "BTC-USDT.csv.gz"))
	require.Len(t, records, 4)
	colIdx := map[string]int{}
	for i, name := range records[0] {
		colIdx[name] = i
	}
	require.Contains(t, colIdx, "premium_index")
	require.Contains(t, colIdx, "mark_basis")

	// 第 1 根 07:55:00：拿到 create_time=08:00:00 的 metrics，无资金费结算（funding_rate=0, funding_count=0），基差占位列为空串。
	require.Equal(t, "2024-06-01T07:55:00Z", records[1][0])
	require.Equal(t, "0", records[1][colIdx["funding_rate"]])
	require.Equal(t, "0", records[1][colIdx["funding_count"]])
	require.Equal(t, "79500.25", records[1][colIdx["open_interest"]])
	require.Equal(t, "", records[1][colIdx["premium_index"]])
	require.Equal(t, "", records[1][colIdx["mark_basis"]])

	// 第 2 根 08:00:00：拿到 create_time=08:05:04 去重覆盖后的 metrics + 08:00 资金费率。
	require.Equal(t, "2024-06-01T08:00:00Z", records[2][0])
	require.Equal(t, "0.000125", records[2][colIdx["funding_rate"]])
	require.Equal(t, "1", records[2][colIdx["funding_count"]])
	require.Equal(t, "81234.5", records[2][colIdx["open_interest"]])

	// 第 3 根 08:05:00：拿到 create_time=08:10:00 的 metrics，缺失的 top_ls_position_ratio 保持空串（NULL）。
	require.Equal(t, "2024-06-01T08:05:00Z", records[3][0])
	require.Equal(t, "82000.5", records[3][colIdx["open_interest"]])
	require.Equal(t, "", records[3][colIdx["top_ls_position_ratio"]])

	// 1m 周期合并 5m metrics 必须拒绝，防止前视偏差。
	_, err = runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market: "um", DatasetID: "dataset_um_1m", Freq: "1m", Symbols: []string{"BTC-USDT"},
		SourceDir: srcDir, OutputDir: t.TempDir(), WithMetrics: true,
	}, io.Discard)
	require.ErrorContains(t, err, "5m 粒度")

	// 删除月度 fundingRate 后开启 --with-funding 必须报错，绝不静默写成 0。
	require.NoError(t, os.RemoveAll(fundingDir))
	_, err = runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market: "um", DatasetID: "dataset_um_5m", Freq: "5m", Symbols: []string{"BTC-USDT"},
		SourceDir: srcDir, OutputDir: t.TempDir(), WithFunding: true, VerifyChecksum: true,
	}, io.Discard)
	require.ErrorContains(t, err, "缺少对应的 fundingRate 归档")
}

// TestBinanceVisionTrimsDelistedTrailingZombieBarsPreservingInteriorZeroBars 覆盖 P1-1：
// 模拟真实退市合约 ALPACAUSDT（中间存在短暂零成交根，退市后连续尾随僵尸 K 线 + 0 值 metrics/fundingRate）：
// 默认自动截断尾部僵尸段并记录截断根数与真实 last_utc，严格保留中间零成交根；--keep-trailing-zero-bars 可显式保留。
func TestBinanceVisionTrimsDelistedTrailingZombieBarsPreservingInteriorZeroBars(t *testing.T) {
	srcDir := t.TempDir()
	klineDir := filepath.Join(srcDir, "data", "futures", "um", "daily", "klines", "ALPACAUSDT", "5m")
	metricsDir := filepath.Join(srcDir, "data", "futures", "um", "daily", "metrics", "ALPACAUSDT")
	fundingDir := filepath.Join(srcDir, "data", "futures", "um", "monthly", "fundingRate", "ALPACAUSDT")

	// 08:45 正常成交 -> 08:50 中间短暂零成交（必须保留！）-> 08:55 正常成交 -> 09:00 最后一笔真实成交 -> 09:05..09:20 共 4 根退市尾部僵尸 K 线
	t0 := time.Date(2025, 4, 30, 8, 45, 0, 0, time.UTC)
	type rowSpec struct {
		vol    float64
		trades int64
		close  float64
	}
	specs := []rowSpec{
		{1000, 85, 0.185},
		{0, 0, 0.185}, // 序列中间零成交根：在 09:00 真实成交之前，绝不能被误截断！
		{800, 62, 0.186},
		{1500, 110, 0.190}, // 09:00 UTC：最后一根真实成交 K 线
		{0, 0, 0.190},      // 09:05 尾部僵尸根 1
		{0, 0, 0.190},      // 09:10 尾部僵尸根 2
		{0, 0, 0.190},      // 09:15 尾部僵尸根 3
		{0, 0, 0.190},      // 09:20 尾部僵尸根 4
	}
	var kCSV, mCSV strings.Builder
	kCSV.WriteString("open_time,open,high,low,close,volume,close_time,quote_volume,count,taker_buy_volume,taker_buy_quote_volume,ignore\n")
	mCSV.WriteString("create_time,symbol,sum_open_interest,sum_open_interest_value,count_toptrader_long_short_ratio,sum_toptrader_long_short_ratio,count_long_short_ratio,sum_taker_long_short_vol_ratio\n")
	for i, sp := range specs {
		bs := t0.Add(time.Duration(i) * 5 * time.Minute)
		be := bs.Add(5 * time.Minute)
		fmt.Fprintf(&kCSV, "%d,%.3f,%.3f,%.3f,%.3f,%.1f,%d,%.2f,%d,%.1f,%.2f,0\n",
			bs.UnixMilli(), sp.close, sp.close, sp.close, sp.close, sp.vol, be.UnixMilli()-1, sp.vol*sp.close, sp.trades, sp.vol*0.5, sp.vol*sp.close*0.5)
		oi := 250000.0
		if i >= 4 {
			oi = 0 // 退市后僵尸 metrics 为 0
		}
		fmt.Fprintf(&mCSV, "%s,ALPACAUSDT,%.1f,%.1f,1.0,1.0,1.0,1.0\n", be.Format("2006-01-02 15:04:05"), oi, oi*sp.close)
	}
	writeVisionZipAndChecksum(t, klineDir, "ALPACAUSDT-5m-2025-04-30.zip", kCSV.String())
	writeVisionZipAndChecksum(t, metricsDir, "ALPACAUSDT-metrics-2025-04-30.zip", mCSV.String())
	// 包含退市后 16:00 的 0 资金费，截断后不应进入有效区间统计。
	writeVisionZipAndChecksum(t, fundingDir, "ALPACAUSDT-fundingRate-2025-04.zip", strings.Join([]string{
		"calc_time,funding_interval_hours,last_funding_rate",
		"1745999400000,4,-0.0015",
		"1746028800000,4,0",
	}, "\n")+"\n")

	outTrimmed := filepath.Join(t.TempDir(), "alpaca-trimmed")
	sumTrimmed, err := runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market: "um", DatasetID: "dataset_um_5m", Freq: "5m", SourceDir: srcDir, OutputDir: outTrimmed,
		WithTakerBuy: true, WithMetrics: true, WithFunding: true, VerifyChecksum: true,
	}, io.Discard)
	require.NoError(t, err)
	require.Equal(t, 4, sumTrimmed.TotalRows, "尾部 4 根僵尸 K 线应自动截断，前 4 根（含中间 08:50 零成交根）完整保留")
	require.Equal(t, 4, sumTrimmed.Files[0].TrimmedTrailingZeroBars)
	require.Equal(t, "2025-04-30T09:00:00Z", sumTrimmed.Files[0].LastUTC)
	require.Equal(t, 4, sumTrimmed.Subjects[0].TrimmedTrailingZeroBars)
	require.Equal(t, 0, sumTrimmed.Subjects[0].KlineGapBars)

	// manifest.json 中带 trimmed_trailing_zero_bars 仍能无损通过 loadImportPack 严格字段校验。
	loadedPack, err := loadImportPack(outTrimmed)
	require.NoError(t, err)
	require.Equal(t, 4, loadedPack.Files[0].TrimmedTrailingZeroBars)
	require.Equal(t, "2025-04-30T09:00:00Z", loadedPack.Files[0].LastUTC)

	recs := readGzipCSVRecords(t, filepath.Join(outTrimmed, "5m", "ALPACA-USDT.csv.gz"))
	require.Len(t, recs, 5) // 表头 + 4 行
	require.Equal(t, "2025-04-30T08:50:00Z", recs[2][0], "序列中间的零成交根必须保留")
	require.Equal(t, "0", recs[2][5])
	require.Equal(t, "2025-04-30T09:00:00Z", recs[4][0])

	// 显式开启 --keep-trailing-zero-bars 时保留全部 8 根。
	outKept := filepath.Join(t.TempDir(), "alpaca-kept")
	sumKept, err := runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market: "um", DatasetID: "dataset_um_5m", Freq: "5m", SourceDir: srcDir, OutputDir: outKept,
		WithTakerBuy: true, WithMetrics: true, WithFunding: true, KeepTrailingZeroBars: true, VerifyChecksum: true,
	}, io.Discard)
	require.NoError(t, err)
	require.Equal(t, 8, sumKept.TotalRows)
	require.Equal(t, 0, sumKept.Files[0].TrimmedTrailingZeroBars)
}

// TestBinanceVisionLocalDirSkipsMarkAndIndexPriceKlinesAndRejectsDuplicateArchives 覆盖 P1-2：
//  1. 同一 --source-dir 混放 klines/、markPriceKlines/、indexPriceKlines/、premiumIndexKlines/ 同名 ZIP 时，只读成交价 klines/；
//  2. 直接将 --source-dir 指向 markPriceKlines 目录时立即报错；
//  3. 同一 (Symbol, Kind, Period) 在两个不同子路径重复出现时直接报错拒绝，严禁静默覆盖。
func TestBinanceVisionLocalDirSkipsMarkAndIndexPriceKlinesAndRejectsDuplicateArchives(t *testing.T) {
	mirrorDir := t.TempDir()
	realKlineDir := filepath.Join(mirrorDir, "data", "futures", "um", "monthly", "klines", "BTCUSDT", "5m")
	markDir := filepath.Join(mirrorDir, "data", "futures", "um", "monthly", "markPriceKlines", "BTCUSDT", "5m")
	indexDir := filepath.Join(mirrorDir, "data", "futures", "um", "monthly", "indexPriceKlines", "BTCUSDT", "5m")
	premDir := filepath.Join(mirrorDir, "data", "futures", "um", "monthly", "premiumIndexKlines", "BTCUSDT", "5m")

	writeVisionZipAndChecksum(t, realKlineDir, "BTCUSDT-5m-2024-01.zip",
		"1704067200000,42200,42300,42100,42250,188.5,1704067499999,7964125,1500,95,4013750,0\n")
	// 同名文件写入截然不同的污染价格（99999 / 88888 / 0.001），若被误读将立刻覆盖成交价。
	writeVisionZipAndChecksum(t, markDir, "BTCUSDT-5m-2024-01.zip",
		"1704067200000,99999,99999,99999,99999,1,1704067499999,99999,1,0,0,0\n")
	writeVisionZipAndChecksum(t, indexDir, "BTCUSDT-5m-2024-01.zip",
		"1704067200000,88888,88888,88888,88888,1,1704067499999,88888,1,0,0,0\n")
	writeVisionZipAndChecksum(t, premDir, "BTCUSDT-5m-2024-01.zip",
		"1704067200000,1,1,1,1,1,1704067499999,1,1,0,0,0\n")

	outDir := filepath.Join(t.TempDir(), "clean-pack")
	_, err := runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market: "um", DatasetID: "dataset_um_5m", Freq: "5m", SourceDir: mirrorDir, OutputDir: outDir,
		WithTakerBuy: true, VerifyChecksum: true,
	}, io.Discard)
	require.NoError(t, err)
	recs := readGzipCSVRecords(t, filepath.Join(outDir, "5m", "BTC-USDT.csv.gz"))
	require.Len(t, recs, 2)
	require.Equal(t, "42250", recs[1][4], "必须只读取 klines/ 成交价，绝不能混入 markPriceKlines/indexPriceKlines")
	require.Equal(t, "188.5", recs[1][5])

	// 直接把 --source-dir 指到 markPriceKlines 目录必须直接报错。
	_, err = runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market: "um", DatasetID: "dataset_um_5m", Freq: "5m", SourceDir: markDir, OutputDir: t.TempDir(), VerifyChecksum: true,
	}, io.Discard)
	require.ErrorContains(t, err, "markPriceKlines")

	// 在另一合法子目录下放置同键 (BTCUSDT, klines, 2024-01) 副本 -> 必须报重复归档冲突！
	dupKlineDir := filepath.Join(mirrorDir, "backup", "klines", "BTCUSDT", "5m")
	writeVisionZipAndChecksum(t, dupKlineDir, "BTCUSDT-5m-2024-01.zip",
		"1704067200000,42200,42300,42100,42250,188.5,1704067499999,7964125,1500,95,4013750,0\n")
	_, err = runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market: "um", DatasetID: "dataset_um_5m", Freq: "5m", SourceDir: mirrorDir, OutputDir: t.TempDir(), VerifyChecksum: true,
	}, io.Discard)
	require.ErrorContains(t, err, "重复的归档文件冲突")
}

// TestBinanceVisionOnlineCrossDayMetricsRetryAndCache 覆盖 P1-3 与 P1-6d：
//  1. 单日 1d K 线 [2024-05-01, 2024-05-02) 的期末快照 create_time=2024-05-02 00:00:00 位于次日 2024-05-02 metrics 日包首行，在线下载自动跨日补齐；
//  2. HTTP 429（含 Retry-After）与 503 自动退避重试恢复；
//  3. 缓存校验命中与 --refresh-cache 强制重拉；
//  4. 次日 metrics 未发布（404）时安全跳过并写入 boundary_notes。
func TestBinanceVisionOnlineCrossDayMetricsRetryAndCache(t *testing.T) {
	prevBaseDelay := visionRetryBaseDelay
	visionRetryBaseDelay = time.Millisecond
	t.Cleanup(func() { visionRetryBaseDelay = prevBaseDelay })

	serveRoot := t.TempDir()
	klineDir := filepath.Join(serveRoot, "data", "futures", "um", "daily", "klines", "ETHUSDT", "1d")
	metricsDir := filepath.Join(serveRoot, "data", "futures", "um", "daily", "metrics", "ETHUSDT")
	fundingDir := filepath.Join(serveRoot, "data", "futures", "um", "monthly", "fundingRate", "ETHUSDT")

	// 2024-05-01 的 1d K 线：开盘 2024-05-01 00:00:00Z（1714521600000），收盘 2024-05-01 23:59:59.999Z（1714607999999）。
	writeVisionZipAndChecksum(t, klineDir, "ETHUSDT-1d-2024-05-01.zip",
		"1714521600000,3000,3120,2950,3080,150000,1714607999999,462000000,250000,78000,240240000,0\n")
	// 前一日 2024-04-30 metrics（用于验证首尾扩窗缓存全命中后离线零请求复用）。
	writeVisionZipAndChecksum(t, metricsDir, "ETHUSDT-metrics-2024-04-30.zip", strings.Join([]string{
		"create_time,symbol,sum_open_interest,sum_open_interest_value,count_toptrader_long_short_ratio,sum_toptrader_long_short_ratio,count_long_short_ratio,sum_taker_long_short_vol_ratio",
		"2024-04-30 23:55:00,ETHUSDT,105000,315000000,1.38,1.22,1.33,1.01",
	}, "\n")+"\n")
	// 2024-05-01 当日 metrics 只有 00:05..23:55（对应 BarStart 00:00..23:50），不含 23:55 那根！
	writeVisionZipAndChecksum(t, metricsDir, "ETHUSDT-metrics-2024-05-01.zip", strings.Join([]string{
		"create_time,symbol,sum_open_interest,sum_open_interest_value,count_toptrader_long_short_ratio,sum_toptrader_long_short_ratio,count_long_short_ratio,sum_taker_long_short_vol_ratio",
		"2024-05-01 23:55:00,ETHUSDT,110000,330000000,1.40,1.25,1.35,1.05",
	}, "\n")+"\n")
	// 2024-05-01 1d 期末快照（BarEnd=2024-05-02 00:00:00，对应 5m BarStart=2024-05-01 23:55:00）位于次日 2024-05-02 metrics 首行！
	writeVisionZipAndChecksum(t, metricsDir, "ETHUSDT-metrics-2024-05-02.zip", strings.Join([]string{
		"create_time,symbol,sum_open_interest,sum_open_interest_value,count_toptrader_long_short_ratio,sum_toptrader_long_short_ratio,count_long_short_ratio,sum_taker_long_short_vol_ratio",
		"2024-05-02 00:00:00,ETHUSDT,125678.5,387089780,1.55,1.38,1.44,1.12",
	}, "\n")+"\n")
	writeVisionZipAndChecksum(t, fundingDir, "ETHUSDT-fundingRate-2024-05.zip", strings.Join([]string{
		"calc_time,funding_interval_hours,last_funding_rate",
		"1714521600000,8,0.00010000",
		"1714550400000,8,0.00015000",
		"1714579200000,8,-0.00005000",
	}, "\n")+"\n")

	var hits int32
	var injected429, injected503 atomic.Bool
	fileServer := http.FileServer(http.Dir(serveRoot))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		if strings.HasSuffix(r.URL.Path, "ETHUSDT-1d-2024-05-01.zip") && injected429.CompareAndSwap(false, true) {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte("rate limited"))
			return
		}
		if strings.HasSuffix(r.URL.Path, "ETHUSDT-metrics-2024-05-02.zip") && injected503.CompareAndSwap(false, true) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("temporary unavailable"))
			return
		}
		fileServer.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	cacheDir := filepath.Join(t.TempDir(), "cache")
	outDir1 := filepath.Join(t.TempDir(), "out1")
	summary, err := runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market:         "um",
		SpaceID:        "crypto",
		DatasetID:      "dataset_um_1d",
		Freq:           "1d",
		Symbols:        []string{"ETHUSDT"},
		From:           "2024-05-01",
		To:             "2024-05-01",
		BaseURL:        srv.URL,
		CacheDir:       cacheDir,
		OutputDir:      outDir1,
		WithTakerBuy:   true,
		WithMetrics:    true,
		WithFunding:    true,
		VerifyChecksum: true,
	}, io.Discard)
	require.NoError(t, err)
	require.True(t, injected429.Load() && injected503.Load(), "应触发并从 429 与 503 重试中恢复")
	require.Equal(t, 1, summary.TotalRows)

	recs := readGzipCSVRecords(t, filepath.Join(outDir1, "1d", "ETH-USDT.csv.gz"))
	require.Len(t, recs, 2)
	colIdx := map[string]int{}
	for i, name := range recs[0] {
		colIdx[name] = i
	}
	require.Equal(t, "125678.5", recs[1][colIdx["open_interest"]], "1d 末根必须命中次日 2024-05-02 00:00:00 的跨日 metrics 快照")
	require.Equal(t, "0.0002", recs[1][colIdx["funding_rate"]], "1d 内 3 次结算应精确汇总")
	require.Equal(t, "3", recs[1][colIdx["funding_count"]])

	// 启用 --refresh-cache 时重新向服务端发请求。
	hitsBeforeRefresh := atomic.LoadInt32(&hits)
	_, err = runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market: "um", DatasetID: "dataset_um_1d", Freq: "1d", Symbols: []string{"ETH-USDT"},
		From: "2024-05-01", To: "2024-05-01", BaseURL: srv.URL, CacheDir: cacheDir, RefreshCache: true,
		OutputDir: filepath.Join(t.TempDir(), "out-refresh"), WithTakerBuy: true, WithMetrics: true, WithFunding: true, VerifyChecksum: true,
	}, io.Discard)
	require.NoError(t, err)
	require.Greater(t, atomic.LoadInt32(&hits), hitsBeforeRefresh, "--refresh-cache 应重新拉取远端文件")

	// 关闭服务端后，默认不带 --refresh-cache 直接命中本地 SHA-256 校验缓存（0 次新请求）。
	hitsBeforeOffline := atomic.LoadInt32(&hits)
	srv.Close()
	summary2, err := runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market: "um", DatasetID: "dataset_um_1d", Freq: "1d", Symbols: []string{"ETH-USDT"},
		From: "2024-05-01", To: "2024-05-01", BaseURL: srv.URL, CacheDir: cacheDir,
		OutputDir: filepath.Join(t.TempDir(), "out-cached"), WithTakerBuy: true, WithMetrics: true, WithFunding: true, VerifyChecksum: true,
	}, io.Discard)
	require.NoError(t, err)
	require.Equal(t, summary.Files[0].SHA256, summary2.Files[0].SHA256)
	require.Equal(t, hitsBeforeOffline, atomic.LoadInt32(&hits))

	// 若前一日 2024-04-30 与次日 2024-05-02 metrics 均为 404，安全跳过并在 boundary_notes 记录次日未发布提示（配合 --allow-empty-metrics）。
	require.NoError(t, os.Remove(filepath.Join(metricsDir, "ETHUSDT-metrics-2024-04-30.zip")))
	require.NoError(t, os.Remove(filepath.Join(metricsDir, "ETHUSDT-metrics-2024-04-30.zip.CHECKSUM")))
	require.NoError(t, os.Remove(filepath.Join(metricsDir, "ETHUSDT-metrics-2024-05-02.zip")))
	require.NoError(t, os.Remove(filepath.Join(metricsDir, "ETHUSDT-metrics-2024-05-02.zip.CHECKSUM")))
	srvNoNextDay := httptest.NewServer(http.FileServer(http.Dir(serveRoot)))
	t.Cleanup(srvNoNextDay.Close)
	sumNoNext, err := runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market: "um", DatasetID: "dataset_um_1d", Freq: "1d", Symbols: []string{"ETHUSDT"},
		From: "2024-05-01", To: "2024-05-01", BaseURL: srvNoNextDay.URL,
		OutputDir: filepath.Join(t.TempDir(), "out-nonext"), WithMetrics: true, AllowEmptyMetrics: true, VerifyChecksum: true,
	}, io.Discard)
	require.NoError(t, err)
	require.NotEmpty(t, sumNoNext.Subjects[0].BoundaryNotes)
	require.Contains(t, sumNoNext.Subjects[0].BoundaryNotes[0], "2024-05-02")
}

// TestBinanceVisionStockPerpSpecialDividendRateAndObservabilityGuards 覆盖 P1-4、P1-5、P1-6a/b：
//  1. 股票类永续 NVDAUSDT 同小时 01:00:00.012 常规结算 + 01:00:01.002 Special 分红调整自动剔除并记入统计；同小时其他异常多条报错；
//  2. BTCAEUR 自动拆分为 BTC-AEUR，无法拆分的归档在自动扫描模式下向 stderr 输出告警；
//  3. 本地单日 fundingRate（2024-06-01）绝不掩盖同月 2024-06-02 的缺失；
//  4. --with-metrics 全区间未命中任何有效指标时默认报错，--allow-empty-metrics 显式放行。
func TestBinanceVisionStockPerpSpecialDividendRateAndObservabilityGuards(t *testing.T) {
	// 1. NVDAUSDT Special 分红调整剔除
	nvdaSrc := t.TempDir()
	nvdaKlineDir := filepath.Join(nvdaSrc, "data", "futures", "um", "daily", "klines", "NVDAUSDT", "5m")
	nvdaFundingDir := filepath.Join(nvdaSrc, "data", "futures", "um", "monthly", "fundingRate", "NVDAUSDT")

	hour1 := time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC)
	writeVisionZipAndChecksum(t, nvdaKlineDir, "NVDAUSDT-5m-2026-12-02.zip", fmt.Sprintf(
		"open_time,open,high,low,close,volume,close_time,quote_volume,count,taker_buy_volume,taker_buy_quote_volume,ignore\n"+
			"%d,140,141,139.5,140.5,500,%d,70250,320,260,36530,0\n",
		hour1.UnixMilli(), hour1.Add(5*time.Minute).UnixMilli()-1,
	))
	// 同小时两条：+12ms 常规费率 0.00012，+1002ms Special 分红调整 -0.0068（必须被剔除，否则单根费率严重失真！）
	writeVisionZipAndChecksum(t, nvdaFundingDir, "NVDAUSDT-fundingRate-2026-12.zip", fmt.Sprintf(
		"calc_time,funding_interval_hours,last_funding_rate\n"+
			"%d,4,0.00012\n"+
			"%d,4,-0.00680\n",
		hour1.Add(12*time.Millisecond).UnixMilli(),
		hour1.Add(1002*time.Millisecond).UnixMilli(),
	))

	nvdaOut := filepath.Join(t.TempDir(), "nvda-pack")
	nvdaSum, err := runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market: "um", DatasetID: "dataset_um_5m", Freq: "5m", SourceDir: nvdaSrc, OutputDir: nvdaOut,
		WithTakerBuy: true, WithFunding: true, VerifyChecksum: true,
	}, io.Discard)
	require.NoError(t, err)
	require.Equal(t, 1, nvdaSum.Subjects[0].RemovedSpecialFundingCount)
	nvdaRecs := readGzipCSVRecords(t, filepath.Join(nvdaOut, "5m", "NVDA-USDT.csv.gz"))
	require.Equal(t, "0.00012", nvdaRecs[1][10], "Special 分红调整必须被剔除，仅保留常规费率")
	require.Equal(t, "1", nvdaRecs[1][11], "funding_count 仅计常规结算 1 次")

	// 若同小时出现两条常规区间记录（+12ms 与 +180ms），必须直接报错拒绝盲目累加。
	writeVisionZipAndChecksum(t, nvdaFundingDir, "NVDAUSDT-fundingRate-2026-12.zip", fmt.Sprintf(
		"calc_time,funding_interval_hours,last_funding_rate\n%d,4,0.00012\n%d,4,0.00020\n",
		hour1.Add(12*time.Millisecond).UnixMilli(),
		hour1.Add(180*time.Millisecond).UnixMilli(),
	))
	_, err = runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market: "um", DatasetID: "dataset_um_5m", Freq: "5m", SourceDir: nvdaSrc, OutputDir: t.TempDir(),
		WithFunding: true, VerifyChecksum: true,
	}, io.Discard)
	require.ErrorContains(t, err, "无法归类")

	// 2. BTCAEUR -> BTC-AEUR 自动发现，且未知后缀标的向 stderr 输出告警而不静默吞掉
	spotSrc := t.TempDir()
	aeurDir := filepath.Join(spotSrc, "data", "spot", "daily", "klines", "BTCAEUR", "5m")
	unknownDir := filepath.Join(spotSrc, "data", "spot", "daily", "klines", "FOOXYZQ", "5m")
	writeVisionZipAndChecksum(t, aeurDir, "BTCAEUR-5m-2025-01-01.zip",
		"1735689600000000,90000,90100,89950,90050,5.0,1735689899999999,450250,80,2.5,225125,0\n")
	writeVisionZipAndChecksum(t, unknownDir, "FOOXYZQ-5m-2025-01-01.zip",
		"1735689600000000,10,11,9,10.5,100,1735689899999999,1050,10,50,525,0\n")
	var stderrBuf bytes.Buffer
	aeurSum, err := runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market: "spot", DatasetID: "dataset_spot_5m", Freq: "5m", SourceDir: spotSrc,
		OutputDir: filepath.Join(t.TempDir(), "aeur-pack"), WithTakerBuy: true, VerifyChecksum: true,
	}, &stderrBuf)
	require.NoError(t, err)
	require.Len(t, aeurSum.Files, 1)
	require.Equal(t, "BTC-AEUR", aeurSum.Files[0].SubjectID)
	require.Contains(t, stderrBuf.String(), "FOOXYZQ", "无法自动拆分的归档必须输出告警")

	// 3. 单日日度 fundingRate（2024-06-01）绝不能掩盖同月 2024-06-02 的缺失 + --with-metrics 全空默认拦截
	dailyFundSrc := t.TempDir()
	dfKlineDir := filepath.Join(dailyFundSrc, "data", "futures", "um", "daily", "klines", "BTCUSDT", "5m")
	dfFundDir := filepath.Join(dailyFundSrc, "data", "futures", "um", "daily", "fundingRate", "BTCUSDT")
	writeVisionZipAndChecksum(t, dfKlineDir, "BTCUSDT-5m-2024-06-01.zip",
		"1717200000000,67000,67100,66900,67050,10,1717200299999,670500,100,5,335250,0\n")
	writeVisionZipAndChecksum(t, dfKlineDir, "BTCUSDT-5m-2024-06-02.zip",
		"1717286400000,67100,67200,67000,67150,12,1717286699999,805800,110,6,402900,0\n")
	// 仅提供 2024-06-01 单日 fundingRate，缺少 2024-06-02！
	writeVisionZipAndChecksum(t, dfFundDir, "BTCUSDT-fundingRate-2024-06-01.zip",
		"calc_time,funding_interval_hours,last_funding_rate\n1717200000000,8,0.0001\n")

	_, err = runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market: "um", DatasetID: "dataset_um_5m", Freq: "5m", SourceDir: dailyFundSrc,
		OutputDir: t.TempDir(), WithFunding: true, VerifyChecksum: true,
	}, io.Discard)
	require.ErrorContains(t, err, "2024-06-02", "单个日度 fundingRate 归档不得掩盖同月其余日期缺失")

	// --with-metrics 全空时默认报错，传 AllowEmptyMetrics=true 时放行并记录缺失日期。
	_, err = runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market: "um", DatasetID: "dataset_um_5m", Freq: "5m", SourceDir: dailyFundSrc,
		OutputDir: t.TempDir(), WithMetrics: true, VerifyChecksum: true,
	}, io.Discard)
	require.ErrorContains(t, err, "--allow-empty-metrics")

	emptyMetricsOut := filepath.Join(t.TempDir(), "empty-metrics-ok")
	emSum, err := runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market: "um", DatasetID: "dataset_um_5m", Freq: "5m", SourceDir: dailyFundSrc,
		OutputDir: emptyMetricsOut, WithMetrics: true, AllowEmptyMetrics: true, VerifyChecksum: true,
	}, io.Discard)
	require.NoError(t, err)
	require.Equal(t, []string{"2024-06-01", "2024-06-02"}, emSum.Subjects[0].MissingMetricsDates)
	require.Equal(t, 2, emSum.Subjects[0].MetricsNullCounts["open_interest"])
}

// delistedArchiveE2EGateway 同时模拟 Storage 元数据/写入、Factor EngineControl 与 ArchiveMgr，
// 用于端到端检验两年前退市合约在 --target archive 与 --target storage / storage,factor / storage,archive 下的行为差异。
type delistedArchiveE2EGateway struct {
	mu          sync.Mutex
	calls       []string
	columns     []*pb.DatasetColumn
	activeSubjs []*pb.DatasetSubject
	diskFree    uint64
	minFree     uint64
	workerID    string
	runStatuses []string
	storageRows int
	factorCalls int
}

func (g *delistedArchiveE2EGateway) Invoke(_ context.Context, _, method string, _ any, rsp any) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, method)
	storageOK := &pb.RetInfo{Code: pb.ErrorCode_SUCCESS}
	var out proto.Message
	switch method {
	case "GetDataset":
		out = &pb.GetDatasetRsp{
			RetInfo: storageOK,
			Dataset: &pb.Dataset{SpaceId: "crypto", DatasetId: "dataset_um_5m", Frequency: "5m", Status: "active"},
		}
	case "ListDatasetColumns":
		out = &pb.ListDatasetColumnsRsp{
			RetInfo:    storageOK,
			Columns:    g.columns,
			PageResult: &pb.PageResult{HasMore: false},
		}
	case "ListDatasetSubjects":
		out = &pb.ListDatasetSubjectsRsp{
			RetInfo:         storageOK,
			DatasetSubjects: g.activeSubjs,
			PageResult:      &pb.PageResult{HasMore: false},
		}
	case "UpsertFields":
		g.storageRows++
		out = &pb.PrimaryUpsertFieldsRsp{RetInfo: storageOK}
	case "WaitViewApplied":
		out = &pb.WaitViewAppliedRsp{RetInfo: storageOK, Applied: true}
	case "GetSeriesFields":
		var flds []*factorpb.SeriesField
		for _, c := range g.columns {
			t := "double"
			if c.GetValueType() == pb.FieldValueType_FIELD_VALUE_TYPE_INT {
				t = "int"
			}
			flds = append(flds, &factorpb.SeriesField{Name: c.GetColumnName(), Type: t})
		}
		out = &factorpb.GetSeriesFieldsRsp{RetInfo: ok(), Fields: flds}
	case "CheckSeriesSubject":
		out = &factorpb.CheckSeriesSubjectRsp{RetInfo: ok(), InScope: true}
	case "GetSeriesBounds":
		out = &factorpb.GetSeriesBoundsRsp{RetInfo: ok(), Exists: false}
	case "WriteSeries":
		g.factorCalls++
		out = &factorpb.WriteSeriesRsp{RetInfo: ok()}
	case "ListArchiveTasks":
		out = &archivepb.ListArchiveTasksRsp{
			RetInfo: ok(),
			Tasks: []*archivepb.ArchiveTask{
				{SpaceId: "crypto", DatasetId: "dataset_um_5m"},
				{SpaceId: "crypto", DatasetId: "dataset_x"},
			},
			PageResult: &commonpb.PageResult{HasMore: false},
		}
	case "GetArchiveOverview":
		out = &archivepb.GetArchiveOverviewRsp{
			RetInfo: ok(),
			Worker: &archivepb.ArchiveWorkerInfo{
				WorkerId:      g.workerID,
				Active:        true,
				DiskFreeBytes: g.diskFree,
				MinFreeBytes:  g.minFree,
			},
		}
	case "ListArchivePartitions":
		out = &archivepb.ListArchivePartitionsRsp{RetInfo: ok(), PageResult: &commonpb.PageResult{HasMore: false}}
	case "StartArchiveImport":
		out = &archivepb.StartArchiveImportRsp{
			RetInfo:  ok(),
			WorkerId: g.workerID,
			Run:      &archivepb.ArchiveRun{RunId: "run_1", Kind: "import", Status: "queued"},
		}
	case "GetArchiveRun":
		st := "succeeded"
		if len(g.runStatuses) > 0 {
			st = g.runStatuses[0]
			if len(g.runStatuses) > 1 {
				g.runStatuses = g.runStatuses[1:]
			}
		}
		out = &archivepb.GetArchiveRunRsp{
			RetInfo: ok(),
			Run:     &archivepb.ArchiveRun{RunId: "run_1", Kind: "import", Status: st, Message: "已归档退市合约"},
		}
	case "CancelArchiveRun":
		out = &archivepb.CancelArchiveRunRsp{RetInfo: ok()}
	default:
		return fmt.Errorf("未预期的网关 RPC 调用: %s", method)
	}
	proto.Merge(rsp.(proto.Message), out)
	return nil
}

func (g *delistedArchiveE2EGateway) Close() error { return nil }
func (g *delistedArchiveE2EGateway) Forward(context.Context, string, string, int, []byte) ([]byte, error) {
	return nil, nil
}
func (g *delistedArchiveE2EGateway) countCall(method string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.calls {
		if c == method {
			n++
		}
	}
	return n
}

// TestDelistedContractTwoYearsOldImportPackArchiveOnlyEndToEnd 端到端验证：
//  1. 最后一根真实成交在两年前、仅有 12 行且尾随退市僵尸 K 线的已退市合约，由 moox-cli import binance-vision 自动截断僵尸尾并生成 import-pack；
//  2. --target storage、--target storage,factor、--target storage,archive 均维持原 30 天缺口上限与 --min-rows 保护予以拒绝；
//  3. --target archive 未传 --min-rows 时默认放行成功导入归档，但若用户显式传入 --min-rows 100 则照常按最小行数拦截；
//  4. --target archive 完整保留 48 小时已定稿下限、checkArchiveDisk 磁盘预检与 importer.db 断点续导，且绝不触碰线上 t_subjects。
func TestDelistedContractTwoYearsOldImportPackArchiveOnlyEndToEnd(t *testing.T) {
	fixedNow := time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)
	prevNow := importNow
	importNow = func() time.Time { return fixedNow }
	t.Cleanup(func() { importNow = prevNow })

	prevRetention := loadImportRetention
	loadImportRetention = func(_, _, _ string) (storagepolicy.Period, bool) {
		return storagepolicy.Period{Duration: 35 * 24 * time.Hour}, true
	}
	t.Cleanup(func() { loadImportRetention = prevRetention })

	// 1. 构造两年前（2024-10-20）12 根有效 5m K 线 + 3 根退市尾部僵尸 K 线的已退市合约 LUNAUSDT。
	visionSrc := t.TempDir()
	klineDir := filepath.Join(visionSrc, "data", "futures", "um", "daily", "klines", "LUNAUSDT", "5m")
	metricsDir := filepath.Join(visionSrc, "data", "futures", "um", "daily", "metrics", "LUNAUSDT")
	fundingDir := filepath.Join(visionSrc, "data", "futures", "um", "monthly", "fundingRate", "LUNAUSDT")

	t0 := time.Date(2024, 10, 20, 0, 0, 0, 0, time.UTC)
	var klineCSV, metricsCSV strings.Builder
	klineCSV.WriteString("open_time,open,high,low,close,volume,close_time,quote_volume,count,taker_buy_volume,taker_buy_quote_volume,ignore\n")
	metricsCSV.WriteString("create_time,symbol,sum_open_interest,sum_open_interest_value,count_toptrader_long_short_ratio,sum_toptrader_long_short_ratio,count_long_short_ratio,sum_taker_long_short_vol_ratio\n")
	const rowCount = 12
	for i := 0; i < rowCount+3; i++ {
		barStart := t0.Add(time.Duration(i) * 5 * time.Minute)
		barEnd := barStart.Add(5 * time.Minute)
		if i < rowCount {
			fmt.Fprintf(&klineCSV, "%d,0.85,0.88,0.83,0.86,1000,%d,860,120,620,533.2,0\n",
				barStart.UnixMilli(), barEnd.UnixMilli()-1)
		} else {
			fmt.Fprintf(&klineCSV, "%d,0.86,0.86,0.86,0.86,0,%d,0,0,0,0,0\n",
				barStart.UnixMilli(), barEnd.UnixMilli()-1)
		}
		fmt.Fprintf(&metricsCSV, "%s,LUNAUSDT,50000,43000,1.35,1.28,1.42,1.10\n",
			barEnd.Format("2006-01-02 15:04:05"))
	}
	writeVisionZipAndChecksum(t, klineDir, "LUNAUSDT-5m-2024-10-20.zip", klineCSV.String())
	writeVisionZipAndChecksum(t, metricsDir, "LUNAUSDT-metrics-2024-10-20.zip", metricsCSV.String())
	writeVisionZipAndChecksum(t, fundingDir, "LUNAUSDT-fundingRate-2024-10.zip",
		"calc_time,funding_interval_hours,last_funding_rate\n1729382400000,8,-0.00025\n")

	packDir := filepath.Join(t.TempDir(), "delisted-pack")
	buildSummary, err := runBinanceVisionPack(t.Context(), binanceVisionOptions{
		Market:         "um",
		SpaceID:        "crypto",
		DatasetID:      "dataset_um_5m",
		Freq:           "5m",
		Symbols:        []string{"LUNAUSDT"},
		SourceDir:      visionSrc,
		OutputDir:      packDir,
		WithTakerBuy:   true,
		WithMetrics:    true,
		WithFunding:    true,
		EmptyColumns:   []string{"premium_index", "mark_basis"},
		VerifyChecksum: true,
	}, io.Discard)
	require.NoError(t, err)
	require.Equal(t, rowCount, buildSummary.TotalRows)
	require.Equal(t, 3, buildSummary.Files[0].TrimmedTrailingZeroBars)

	// 数据集全部 18 个业务列（9 K 线列含 taker_buy_* + 2 资金费列 + 5 metrics 列 + 2 基差空列）。
	var cols []*pb.DatasetColumn
	for _, name := range buildSummary.Columns {
		vt := pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE
		if name == "trade_num" || name == "funding_count" {
			vt = pb.FieldValueType_FIELD_VALUE_TYPE_INT
		}
		cols = append(cols, &pb.DatasetColumn{ColumnName: name, ValueType: vt, Status: "active"})
	}

	gw := &delistedArchiveE2EGateway{
		columns:     cols,
		activeSubjs: []*pb.DatasetSubject{{SubjectId: "BTC-USDT", Status: "active"}},
		diskFree:    500 << 20,
		minFree:     100 << 20,
		workerID:    "archive-worker@factor",
		runStatuses: []string{"running", "succeeded"},
	}
	workerFake := &archiveWorkerFake{}
	workerSrv := httptest.NewServer(workerFake.handler(t))
	t.Cleanup(workerSrv.Close)

	prevOpen := openCommandGateway
	prevDial := dialArchiveDataPort
	prevHost := archiveImportWorkerHost
	prevSleep := archiveSleep
	openCommandGateway = func(context.Context, string, *topology.Config) (commandGateway, error) { return gw, nil }
	dialArchiveDataPort = func(ctx context.Context, _ commandGateway, hostID string) (net.Conn, error) {
		require.Equal(t, "factor", hostID)
		var d net.Dialer
		return d.DialContext(ctx, "tcp", workerSrv.Listener.Addr().String())
	}
	archiveImportWorkerHost = func(string) (string, error) { return "factor", nil }
	archiveSleep = func(context.Context, time.Duration) error { return nil }
	t.Cleanup(func() {
		openCommandGateway = prevOpen
		dialArchiveDataPort = prevDial
		archiveImportWorkerHost = prevHost
		archiveSleep = prevSleep
	})

	// 2. --target storage / --target storage,factor / --target storage,archive 必须保留 --min-rows 与 30 天缺口上限保护。
	err = runImportCommand(t.Context(), importOptions{
		Pack: packDir, Targets: []string{"storage"}, TimeColumn: "data_time", BatchRows: 1000,
	})
	require.ErrorContains(t, err, "--min-rows", "--target storage 未给 --min-rows 必须拒绝")

	gw.activeSubjs = []*pb.DatasetSubject{{SubjectId: "BTC-USDT", Status: "active"}, {SubjectId: "LUNA-USDT", Status: "active"}}
	for _, nonArchiveOnlyTargets := range [][]string{
		{"storage"},
		{"storage", "factor"},
		{"storage", "archive"},
	} {
		err = runImportCommand(t.Context(), importOptions{
			Pack: packDir, Targets: nonArchiveOnlyTargets, MinRows: 5000,
			TimeColumn: "data_time", BatchRows: 1000, JobDB: filepath.Join(t.TempDir(), "importer.db"),
		})
		require.Error(t, err, "targets=%v 必须拒绝两年前短期合约", nonArchiveOnlyTargets)
		require.ErrorContains(t, err, "缺口上限")
		require.ErrorContains(t, err, "回看数量")
	}

	// 恢复线上标签仅含在市 BTC-USDT（LUNA-USDT 已退市不在在线范围）。
	gw.activeSubjs = []*pb.DatasetSubject{{SubjectId: "BTC-USDT", Status: "active"}}

	// 3a. --target archive 下若用户显式传入 --min-rows 100（12 < 100），照常按最小行数拦截！
	err = runImportCommand(t.Context(), importOptions{
		Pack: packDir, Targets: []string{"archive"}, MinRows: 100,
		TimeColumn: "data_time", BatchRows: 1000, JobDB: filepath.Join(t.TempDir(), "min100.db"),
	})
	require.ErrorContains(t, err, "回看数量 100", "--target archive 显式传入 --min-rows 100 时必须执行最小行数检查")
	require.Empty(t, workerFake.batches)

	// 3b. --target archive 未传 --min-rows（0）时默认放行，成功导入两年前退市的 12 行合约！
	jobDB := filepath.Join(t.TempDir(), "archive-importer.db")
	err = runImportCommand(t.Context(), importOptions{
		Pack: packDir, Targets: []string{"archive"},
		TimeColumn: "data_time", BatchRows: 1000, JobDB: jobDB,
	})
	require.NoError(t, err)
	require.Zero(t, gw.storageRows, "--target archive 绝不能写线上 Storage")
	require.Zero(t, gw.factorCalls, "--target archive 绝不能写因子本地存储")
	require.GreaterOrEqual(t, gw.countCall("ListArchivePartitions"), 1, "必须执行 checkArchiveDisk 磁盘空间预检")
	require.Equal(t, 1, gw.countCall("StartArchiveImport"))
	require.Equal(t, 1, workerFake.finished)
	require.Len(t, workerFake.batches, 1)
	require.Len(t, workerFake.batches[0].GetRows(), rowCount)

	firstRow := workerFake.batches[0].GetRows()[0]
	require.Equal(t, "LUNA-USDT", firstRow.GetKey().GetTimeSeries().GetSubjectId())
	require.Equal(t, "venue:binance|market:swap|source:swap_http", firstRow.GetKey().GetTimeSeries().GetSeriesTag())
	fieldMap := map[string]*pb.TypedValue{}
	for _, fv := range firstRow.GetFields() {
		fieldMap[fv.GetFieldId()] = fv.GetValue()
	}
	require.InDelta(t, 620.0, fieldMap["taker_buy_volume"].GetDoubleValue(), 1e-9)
	require.InDelta(t, 533.2, fieldMap["taker_buy_quote_volume"].GetDoubleValue(), 1e-9)
	require.InDelta(t, -0.00025, fieldMap["funding_rate"].GetDoubleValue(), 1e-12)
	require.Equal(t, int64(1), fieldMap["funding_count"].GetIntValue())
	require.InDelta(t, 50000.0, fieldMap["open_interest"].GetDoubleValue(), 1e-9)
	require.Equal(t, pb.NullValue_NULL_VALUE_NULL, fieldMap["premium_index"].GetNullValue(), "空占位列必须写成显式 NULL")
	require.Equal(t, pb.NullValue_NULL_VALUE_NULL, fieldMap["mark_basis"].GetNullValue(), "空占位列必须写成显式 NULL")

	// 核对没有调用任何修改线上 t_subjects / 元数据的 RPC。
	gw.mu.Lock()
	for _, called := range gw.calls {
		require.NotContains(t, strings.ToLower(called), "createsubject")
		require.NotContains(t, strings.ToLower(called), "updatesubject")
		require.NotContains(t, strings.ToLower(called), "upsertsubject")
		require.NotContains(t, strings.ToLower(called), "bind")
	}
	gw.mu.Unlock()

	// 断点续导验证：使用同一 importer.db 重跑同一命令，所有已写批次直接按断点跳过，不再新建归档运行。
	err = runImportCommand(t.Context(), importOptions{
		Pack: packDir, Targets: []string{"archive"},
		TimeColumn: "data_time", BatchRows: 1000, JobDB: jobDB,
	})
	require.NoError(t, err)
	require.Equal(t, 1, gw.countCall("StartArchiveImport"), "importer.db 断点续导命中后重跑不应再次启动归档运行")
	require.Len(t, workerFake.batches, 1)

	// 4. checkArchiveDisk 磁盘空间不足保护在 --target archive 下完整保留。
	gw.diskFree = 100<<20 + 100
	gw.minFree = 100 << 20
	err = runImportCommand(t.Context(), importOptions{
		Pack: packDir, Targets: []string{"archive"},
		TimeColumn: "data_time", BatchRows: 1000, JobDB: filepath.Join(t.TempDir(), "lowdisk.db"),
	})
	require.ErrorContains(t, err, "worker 可用", "磁盘空间不足时 --target archive 仍必须拒绝写入")
	gw.diskFree = 500 << 20

	// 5. 48 小时已定稿下限在 --target archive 下完整保留：距 fixedNow 仅 12 小时的未定稿导入包必须被拒绝。
	freshPackDir := writePack(t, map[string]int{"BTC-USDT": 12}, 12*time.Hour)
	gw.columns = []*pb.DatasetColumn{
		{ColumnName: "close", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, Status: "active"},
		{ColumnName: "volume", ValueType: pb.FieldValueType_FIELD_VALUE_TYPE_DOUBLE, Status: "active"},
	}
	err = runImportCommand(t.Context(), importOptions{
		Pack: freshPackDir, Targets: []string{"archive"},
		TimeColumn: "data_time", BatchRows: 1000, JobDB: filepath.Join(t.TempDir(), "fresh.db"),
	})
	require.ErrorContains(t, err, "不足 48h0m0s", "距今不足 48 小时的未定稿数据即使在 --target archive 下也必须拒绝")
}

// 回归验证 P1-2 与 P1-5 残留边界：
//  1. 相对路径（cd markPriceKlines && --source-dir .）必须解析真实绝对路径后拒绝非成交价目录；
//  2. 根目录指向官方市场目录（--market um --source-dir .../data/spot）必须拒绝；
//  3. --source-dir 为指向合法 klines 目录的软链接时，解析真实路径后可正常扫描；
//  4. 本地模式指定 --from / --to 但首尾缺归档时，摘要 missing_kline_periods 必须明确报告缺失日期。
func TestBinanceVisionLocalRootGuardsSymlinkAndHeadTailMissingPeriods(t *testing.T) {
	base := t.TempDir()
	day02 := time.Date(2024, 5, 2, 0, 0, 0, 0, time.UTC)
	var csvLines []string
	csvLines = append(csvLines, "open_time,open,high,low,close,volume,close_time,quote_volume,count,taker_buy_volume,taker_buy_quote_volume,ignore")
	for h := 0; h < 24; h++ {
		openMS := day02.Add(time.Duration(h) * time.Hour).UnixMilli()
		closeMS := openMS + int64(time.Hour/time.Millisecond) - 1
		csvLines = append(csvLines, fmt.Sprintf("%d,60000,60100,59900,60050,100,%d,6005000,250,55,3302750,0", openMS, closeMS))
	}
	klineCSV := strings.Join(csvLines, "\n") + "\n"

	// 1. 相对路径 cd markPriceKlines 后使用 --source-dir . 必须拒绝。
	markDir := filepath.Join(base, "data", "futures", "um", "daily", "markPriceKlines", "BTCUSDT", "1h")
	writeVisionZipAndChecksum(t, markDir, "BTCUSDT-1h-2024-05-02.zip", klineCSV)
	origWD, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(markDir))
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	cmdMark := newImportBinanceVisionCommand()
	var stdout, stderr bytes.Buffer
	cmdMark.SetOut(&stdout)
	cmdMark.SetErr(&stderr)
	cmdMark.SetArgs([]string{
		"--market", "um", "--space-id", "crypto", "--dataset-id", "ds_um_1h", "--frequency", "1h",
		"--source-dir", ".", "--output-dir", filepath.Join(t.TempDir(), "pack-mark"),
	})
	err = cmdMark.Execute()
	require.ErrorContains(t, err, "markPriceKlines", "相对路径 '.' 落在 markPriceKlines 内时必须拒绝")
	require.NoError(t, os.Chdir(origWD))

	// 2. --market um 但 --source-dir 指向 .../data/spot 必须拒绝。
	spotDir := filepath.Join(base, "data", "spot", "daily", "klines", "BTCUSDT", "1h")
	writeVisionZipAndChecksum(t, spotDir, "BTCUSDT-1h-2024-05-02.zip", klineCSV)
	cmdWrong := newImportBinanceVisionCommand()
	stdout.Reset()
	stderr.Reset()
	cmdWrong.SetOut(&stdout)
	cmdWrong.SetErr(&stderr)
	cmdWrong.SetArgs([]string{
		"--market", "um", "--space-id", "crypto", "--dataset-id", "ds_um_1h", "--frequency", "1h",
		"--source-dir", filepath.Join(base, "data", "spot"), "--output-dir", filepath.Join(t.TempDir(), "pack-wrong-market"),
	})
	err = cmdWrong.Execute()
	require.ErrorContains(t, err, "data/spot", "根目录市场与 --market 矛盾时必须报错")

	// 3 & 4. 软链接根目录 + 本地模式指定 --from 2024-05-01 --to 2024-05-05 但仅有 2024-05-02 一天：
	// 正常通过软链接扫描，且摘要 missing_kline_periods 必须明确报告首尾缺失日期 05-01、05-03、05-04、05-05。
	umDir := filepath.Join(base, "data", "futures", "um", "daily", "klines", "BTCUSDT", "1h")
	writeVisionZipAndChecksum(t, umDir, "BTCUSDT-1h-2024-05-02.zip", klineCSV)
	symRoot := filepath.Join(base, "um-link")
	require.NoError(t, os.Symlink(filepath.Join(base, "data", "futures", "um"), symRoot))

	cmdLink := newImportBinanceVisionCommand()
	stdout.Reset()
	stderr.Reset()
	cmdLink.SetOut(&stdout)
	cmdLink.SetErr(&stderr)
	cmdLink.SetArgs([]string{
		"--market", "um", "--space-id", "crypto", "--dataset-id", "ds_um_1h", "--frequency", "1h",
		"--from", "2024-05-01", "--to", "2024-05-05",
		"--source-dir", symRoot, "--output-dir", filepath.Join(t.TempDir(), "pack-head-tail"),
	})
	require.NoError(t, cmdLink.Execute(), "合法软链接根目录必须正常扫描")

	var summary binanceVisionBuildSummary
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &summary))
	require.Len(t, summary.Subjects, 1)
	require.Equal(t, 24, summary.Subjects[0].Rows)
	require.Equal(t, []string{"2024-05-01", "2024-05-03", "2024-05-04", "2024-05-05"}, summary.Subjects[0].MissingKlinePeriods,
		"本地模式请求区间首尾缺归档时必须在 missing_kline_periods 明确报告")
}
