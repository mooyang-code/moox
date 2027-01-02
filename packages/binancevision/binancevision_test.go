package binancevision

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func buildTestZip(t *testing.T, entries map[string][]byte) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range entries {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write(content)
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func writeZipAndChecksum(t *testing.T, dir, zipName, csvName, csvContent string) (string, string) {
	t.Helper()
	raw, digest := buildTestZip(t, map[string][]byte{csvName: []byte(csvContent)})
	zipPath := filepath.Join(dir, zipName)
	checksumPath := zipPath + ".CHECKSUM"
	require.NoError(t, os.WriteFile(zipPath, raw, 0o644))
	require.NoError(t, os.WriteFile(checksumPath, []byte(digest+"  "+zipName+"\n"), 0o644))
	return zipPath, checksumPath
}

// 覆盖现货 13 位毫秒无表头、2025+ 现货 16 位微秒无表头、U 本位永续带表头 klines 解析与归一化。
func TestReadKlinesSpot13MSAnd16MicroAndUMHeader(t *testing.T) {
	dir := t.TempDir()

	// 1. 2024 现货无表头 13 位毫秒 CSV
	spot2024CSV := "1704067200000,42283.58,42554.57,42261.02,42475.23,1271.68108,1704067499999,53957248.973789,35920,685.12345,29078123.456,0\n" +
		"1704067500000,42475.23,42600.00,42400.00,42520.10,980.50000,1704067799999,41680000.125000,24100,510.25000,21690000.500,0\n"
	zip1, chk1 := writeZipAndChecksum(t, dir, "BTCUSDT-5m-2024-01-01.zip", "BTCUSDT-5m-2024-01-01.csv", spot2024CSV)
	rows1, err := ReadKlinesZip(zip1, chk1)
	require.NoError(t, err)
	require.Len(t, rows1, 2)
	require.Equal(t, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), rows1[0].BarStart)
	require.Equal(t, time.UnixMilli(1704067499999).UTC(), rows1[0].CloseTime)
	require.InDelta(t, 42283.58, rows1[0].Open, 1e-9)
	require.InDelta(t, 42554.57, rows1[0].High, 1e-9)
	require.InDelta(t, 42261.02, rows1[0].Low, 1e-9)
	require.InDelta(t, 42475.23, rows1[0].Close, 1e-9)
	require.InDelta(t, 1271.68108, rows1[0].Volume, 1e-9)
	require.InDelta(t, 53957248.973789, rows1[0].QuoteVolume, 1e-6)
	require.Equal(t, int64(35920), rows1[0].TradeCount)
	require.InDelta(t, 685.12345, rows1[0].TakerBuyVolume, 1e-9)
	require.InDelta(t, 29078123.456, rows1[0].TakerBuyQuoteVolume, 1e-6)

	// 2. 2025-01-01 起现货无表头 16 位微秒 CSV -> 自动归一化为 Unix 毫秒 bar_start
	spot2025CSV := "1735689600000000,93576.00,93700.00,93500.00,93650.50,215.40000,1735689899999999,20165432.10,18500,112.30000,10512345.67,0\n"
	zip2, chk2 := writeZipAndChecksum(t, dir, "BTCUSDT-5m-2025-01-01.zip", "BTCUSDT-5m-2025-01-01.csv", spot2025CSV)
	rows2, err := ReadKlinesZip(zip2, chk2)
	require.NoError(t, err)
	require.Len(t, rows2, 1)
	require.Equal(t, time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC), rows2[0].BarStart)
	require.Equal(t, int64(1735689600000), rows2[0].BarStart.UnixMilli())
	require.Equal(t, int64(1735689899999), rows2[0].CloseTime.UnixMilli())
	require.InDelta(t, 112.3, rows2[0].TakerBuyVolume, 1e-9)
	require.InDelta(t, 10512345.67, rows2[0].TakerBuyQuoteVolume, 1e-6)

	// 未对齐毫秒边界的微秒开盘时间戳必须报错拒绝。
	_, err = ReadKlines(bytes.NewBufferString("1735689600000123,93576,93700,93500,93650,215,1735689899999999,20165432,18500,112,10512345,0\n"))
	require.ErrorContains(t, err, "未对齐毫秒边界")

	// 3. U 本位永续带表头 CSV（含乱序与重复行去重）
	umCSV := "\xef\xbb\xbfopen_time,open,high,low,close,volume,close_time,quote_volume,count,taker_buy_volume,taker_buy_quote_volume,ignore\n" +
		"1704067500000,42480.0,42610.0,42410.0,42530.0,3200.5,1704067799999,136050000.0,51200,1800.0,76530000.0,0\n" +
		"1704067200000,42290.0,42560.0,42270.0,42480.0,4100.0,1704067499999,173950000.0,64000,2000.0,84800000.0,0\n" +
		"1704067200000,42290.0,42560.0,42270.0,42480.0,4100.25,1704067499999,173960000.0,64001,2105.5,89310000.0,0\n"
	zip3, chk3 := writeZipAndChecksum(t, dir, "BTCUSDT-5m-2024-01.zip", "BTCUSDT-5m-2024-01.csv", umCSV)
	rows3, err := ReadKlinesZip(zip3, chk3)
	require.NoError(t, err)
	require.Len(t, rows3, 2)
	require.Equal(t, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), rows3[0].BarStart)
	require.Equal(t, time.Date(2024, 1, 1, 0, 5, 0, 0, time.UTC), rows3[1].BarStart)
	require.InDelta(t, 4100.25, rows3[0].Volume, 1e-9)
	require.InDelta(t, 2105.5, rows3[0].TakerBuyVolume, 1e-9)
	require.InDelta(t, 89310000.0, rows3[0].TakerBuyQuoteVolume, 1e-6)
}

// 覆盖 U 本位永续月包 fundingRate CSV/ZIP 解析、+1ms 结算抖动保留、乱序与重复行去重。
func TestReadFundingRatesMonthlyZip(t *testing.T) {
	dir := t.TempDir()
	csvBody := "calc_time,funding_interval_hours,last_funding_rate\n" +
		"1704096000001,8,0.00015000\n" +
		"1704067200000,8,0.00010000\n" +
		"1704124800000,8,-0.00005000\n" +
		"1704067200000,8,0.00012000\n" +
		"1704153600000,8,0.00000000\n"
	zipPath, chkPath := writeZipAndChecksum(t, dir, "BTCUSDT-fundingRate-2024-01.zip", "BTCUSDT-fundingRate-2024-01.csv", csvBody)
	rows, err := ReadFundingRatesZip(zipPath, chkPath)
	require.NoError(t, err)
	require.Len(t, rows, 4)
	require.Equal(t, int64(1704067200000), rows[0].FundingTime.UnixMilli())
	require.Equal(t, 8, rows[0].IntervalHours)
	require.InDelta(t, 0.00012, rows[0].Rate, 1e-12)
	require.Equal(t, int64(1704096000001), rows[1].FundingTime.UnixMilli(), "保留原始毫秒精度供 [bar_start, bar_end) 归属")
	require.InDelta(t, -0.00005, rows[2].Rate, 1e-12)
	require.InDelta(t, 0.0, rows[3].Rate, 1e-12)

	// 无表头 3 列 fundingRate 也应正常解析
	headerless, err := ReadFundingRates(bytes.NewBufferString("1704067200000,4,0.00025\n"))
	require.NoError(t, err)
	require.Len(t, headerless, 1)
	require.Equal(t, 4, headerless[0].IntervalHours)
	require.InDelta(t, 0.00025, headerless[0].Rate, 1e-12)
}

// 覆盖 U 本位永续日包 5m metrics CSV/ZIP：
//   - create_time - 5m -> bar_start 精确对齐（防止差一根 5m 产生前视偏差）；
//   - 乱序与重复行排序去重；
//   - ±10s 抖动容差边界（±10s 放行，±11s 与半周期点拒绝）；
//   - 空单元格解析为 nil（不伪造 0），symbol 不匹配拒绝。
func TestReadMetricsAlignmentJitterDedupAndNulls(t *testing.T) {
	dir := t.TempDir()
	csvBody := "create_time,symbol,sum_open_interest,sum_open_interest_value,count_toptrader_long_short_ratio,sum_toptrader_long_short_ratio,count_long_short_ratio,sum_taker_long_short_vol_ratio\n" +
		// 00:15:00 收盘快照 -> bar_start 必须是 00:10:00（带 -10s 边界抖动 00:14:50）
		"2024-01-01 00:14:50,BTCUSDT,73600.5,3115000000.0,1.48,1.40,1.55,1.02\n" +
		// 00:05:00 收盘快照（先给旧重复值，后面被同桶新行覆盖）
		"2024-01-01 00:05:00,BTCUSDT,73500.0,3100000000.0,1.40,1.30,1.50,0.95\n" +
		// 00:10:10 收盘快照（+10s 边界抖动）-> bar_end=00:10:00, bar_start=00:05:00，且部分多空比列为空
		"2024-01-01 00:10:10,BTCUSDT,73550.25,3108000000.5,,1.36,,0.99\n" +
		// 00:05:02 同桶重复行 -> bar_end=00:05:00, bar_start=00:00:00，覆盖前值
		"2024-01-01 00:05:02,BTCUSDT,73521.45,3108456123.45,1.4521,1.3890,1.5234,0.9812\n" +
		// 次日 00:00:00 跨日尾行 -> bar_end=2024-01-02 00:00:00, bar_start=2024-01-01 23:55:00
		"2024-01-02 00:00:00,BTCUSDT,74000.0,3150000000.0,1.60,1.50,1.70,1.10\n"

	zipPath, chkPath := writeZipAndChecksum(t, dir, "BTCUSDT-metrics-2024-01-01.zip", "BTCUSDT-metrics-2024-01-01.csv", csvBody)
	rows, err := ReadMetricsZip(zipPath, chkPath, "BTCUSDT")
	require.NoError(t, err)
	require.Len(t, rows, 4)

	// 第 0 根：create_time 00:05:02 -> BarEnd 00:05:00, BarStart 00:00:00
	require.Equal(t, time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), rows[0].BarStart)
	require.Equal(t, time.Date(2024, 1, 1, 0, 5, 0, 0, time.UTC), rows[0].BarEnd)
	require.NotNil(t, rows[0].OpenInterest)
	require.InDelta(t, 73521.45, *rows[0].OpenInterest, 1e-9)
	require.InDelta(t, 3108456123.45, *rows[0].OIValue, 1e-6)
	require.InDelta(t, 1.5234, *rows[0].LSAccountRatio, 1e-9)
	require.InDelta(t, 1.4521, *rows[0].TopLSAccountRatio, 1e-9)
	require.InDelta(t, 1.3890, *rows[0].TopLSPositionRatio, 1e-9)

	// 第 1 根：create_time 00:10:10 (+10s 容差边界) -> BarEnd 00:10:00, BarStart 00:05:00；空单元格为 nil
	require.Equal(t, time.Date(2024, 1, 1, 0, 5, 0, 0, time.UTC), rows[1].BarStart)
	require.Equal(t, time.Date(2024, 1, 1, 0, 10, 0, 0, time.UTC), rows[1].BarEnd)
	require.NotNil(t, rows[1].OpenInterest)
	require.InDelta(t, 73550.25, *rows[1].OpenInterest, 1e-9)
	require.Nil(t, rows[1].TopLSAccountRatio, "空列必须保持 nil，不能填 0")
	require.Nil(t, rows[1].LSAccountRatio, "空列必须保持 nil，不能填 0")
	require.NotNil(t, rows[1].TopLSPositionRatio)
	require.InDelta(t, 1.36, *rows[1].TopLSPositionRatio, 1e-9)

	// 第 2 根：create_time 00:14:50 (-10s 容差边界) -> BarEnd 00:15:00, BarStart 00:10:00
	require.Equal(t, time.Date(2024, 1, 1, 0, 10, 0, 0, time.UTC), rows[2].BarStart)
	require.Equal(t, time.Date(2024, 1, 1, 0, 15, 0, 0, time.UTC), rows[2].BarEnd)

	// 第 3 根：create_time 2024-01-02 00:00:00 -> BarStart 2024-01-01 23:55:00
	require.Equal(t, time.Date(2024, 1, 1, 23, 55, 0, 0, time.UTC), rows[3].BarStart)

	// 超出 ±10s 抖动容差的时间戳（+11s、-11s、半周期 00:02:30）必须全部拒绝
	fullHeader := "create_time,symbol,sum_open_interest,sum_open_interest_value,count_toptrader_long_short_ratio,sum_toptrader_long_short_ratio,count_long_short_ratio\n"
	for _, badTS := range []string{
		"2024-01-01 00:05:11",
		"2024-01-01 00:04:49",
		"2024-01-01 00:02:30",
	} {
		_, err := ReadMetrics(bytes.NewBufferString(fullHeader+badTS+",BTCUSDT,100,5000,1.2,1.1,1.3\n"), "BTCUSDT")
		require.ErrorContains(t, err, "抖动容差", badTS)
	}

	// symbol 不一致必须拒绝
	_, err = ReadMetrics(bytes.NewBufferString(fullHeader+"2024-01-01 00:05:00,ETHUSDT,100,5000,1.2,1.1,1.3\n"), "BTCUSDT")
	require.ErrorContains(t, err, "ETHUSDT")

	// 表头缺少 5 个标准 OI/多空比列中的任意一列必须直接报错，不得静默填 nil。
	incompleteHeader := "create_time,symbol,sum_open_interest,sum_open_interest_value\n"
	_, err = ReadMetrics(bytes.NewBufferString(incompleteHeader+"2024-01-01 00:05:00,BTCUSDT,100,5000\n"), "BTCUSDT")
	require.ErrorContains(t, err, "缺少必填 OI/多空比指标列")
}

// 覆盖 .CHECKSUM SHA-256 不匹配拒绝、非法 CHECKSUM 拒绝、文件名不匹配拒绝。
func TestChecksumVerificationRejectsMismatchAndMalformed(t *testing.T) {
	dir := t.TempDir()
	csvBody := "1704067200000,10,12,9,11,100,1704067499999,1100,5,60,660,0\n"
	zipPath, chkPath := writeZipAndChecksum(t, dir, "BTCUSDT-5m-2024-01-01.zip", "BTCUSDT-5m-2024-01-01.csv", csvBody)

	// 正常通过
	require.NoError(t, VerifyFileChecksum(zipPath, chkPath))
	rawZip, err := os.ReadFile(zipPath)
	require.NoError(t, err)
	rawChk, err := os.ReadFile(chkPath)
	require.NoError(t, err)
	rc, err := OpenZipCSVBytes(rawZip, string(rawChk), "BTCUSDT-5m-2024-01-01.zip")
	require.NoError(t, err)
	require.NoError(t, rc.Close())

	// 篡改 ZIP 1 个字节 -> SHA-256 不匹配必须报 ErrChecksumMismatch
	tamperedZip := filepath.Join(dir, "tampered.zip")
	tamperedBytes := append([]byte(nil), rawZip...)
	tamperedBytes[len(tamperedBytes)-1] ^= 0xff
	require.NoError(t, os.WriteFile(tamperedZip, tamperedBytes, 0o644))
	tamperedChk := tamperedZip + ".CHECKSUM"
	sum := sha256.Sum256(rawZip)
	require.NoError(t, os.WriteFile(tamperedChk, []byte(hex.EncodeToString(sum[:])+"  tampered.zip\n"), 0o644))
	_, err = ReadKlinesZip(tamperedZip, tamperedChk)
	require.ErrorIs(t, err, ErrChecksumMismatch)

	// CHECKSUM 声明了错误的文件名 -> 拒绝
	wrongNameChk := filepath.Join(dir, "wrongname.CHECKSUM")
	require.NoError(t, os.WriteFile(wrongNameChk, []byte(hex.EncodeToString(sum[:])+"  ETHUSDT-5m-2024-01-01.zip\n"), 0o644))
	err = VerifyFileChecksum(zipPath, wrongNameChk)
	require.ErrorIs(t, err, ErrChecksumMismatch)

	// 非法 CHECKSUM 文本 -> ErrInvalidChecksum
	for _, bad := range []string{"", "not_a_sha256  a.zip\n", "1234\n"} {
		_, _, err := ParseChecksum(bad)
		require.ErrorIs(t, err, ErrInvalidChecksum)
	}
}

// buildRawZipSingleEntry 手工构造无 Data Descriptor（Flags=0）的标准单文件 ZIP 归档，
// 允许测试同时构造：
//  1. 头部真实声明 > 512 MiB 的归档；
//  2. Local Header 与 Central Directory 均伪造 UncompressedSize=100、但实际 Deflate 流膨胀超过 512 MiB 的真实 zip bomb。
func buildRawZipSingleEntry(name string, compressed []byte, flags uint16, declaredUncompressed uint32) []byte {
	nameBytes := []byte(name)
	var buf bytes.Buffer
	// Local File Header (30 bytes + name)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0x04034b50)) // signature
	_ = binary.Write(&buf, binary.LittleEndian, uint16(20))         // version needed
	_ = binary.Write(&buf, binary.LittleEndian, flags)              // flags (0x08 = data descriptor streaming)
	_ = binary.Write(&buf, binary.LittleEndian, uint16(zip.Deflate))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0))               // mod time
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0))               // mod date
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0))               // crc32 (checked only at EOF)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(compressed))) // compressed size
	_ = binary.Write(&buf, binary.LittleEndian, declaredUncompressed)    // declared uncompressed size
	_ = binary.Write(&buf, binary.LittleEndian, uint16(len(nameBytes)))  // file name len
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0))               // extra len
	buf.Write(nameBytes)
	buf.Write(compressed)

	cdOffset := uint32(buf.Len())
	// Central Directory Header (46 bytes + name)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0x02014b50)) // signature
	_ = binary.Write(&buf, binary.LittleEndian, uint16(20))         // version made by
	_ = binary.Write(&buf, binary.LittleEndian, uint16(20))         // version needed
	_ = binary.Write(&buf, binary.LittleEndian, flags)              // flags
	_ = binary.Write(&buf, binary.LittleEndian, uint16(zip.Deflate))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(compressed)))
	_ = binary.Write(&buf, binary.LittleEndian, declaredUncompressed)
	_ = binary.Write(&buf, binary.LittleEndian, uint16(len(nameBytes)))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0)) // extra len
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0)) // comment len
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0)) // disk num
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0)) // internal attrs
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0)) // external attrs
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0)) // local header offset
	buf.Write(nameBytes)
	cdSize := uint32(buf.Len()) - cdOffset

	// End of Central Directory Record (22 bytes)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(0x06054b50))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, cdSize)
	_ = binary.Write(&buf, binary.LittleEndian, cdOffset)
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0))
	return buf.Bytes()
}

// buildFastDeflateZeroStream 利用单个字节对齐的 Flush 块重复拼接生成 528 MiB 合法 Deflate 压缩流（耗时 < 50ms）。
func buildFastDeflateZeroStream(t *testing.T, blocks16MiB int) []byte {
	t.Helper()
	var single bytes.Buffer
	fw, err := flate.NewWriter(&single, flate.BestSpeed)
	require.NoError(t, err)
	_, err = fw.Write(make([]byte, 16<<20))
	require.NoError(t, err)
	require.NoError(t, fw.Flush()) // Flush 以字节对齐的空存储块 (0x00 0x00 0xff 0xff) 结尾，可直接任意重复拼接！
	unit := append([]byte(nil), single.Bytes()...)
	require.NoError(t, fw.Close())
	tail := single.Bytes()[len(unit):]

	out := bytes.Repeat(unit, blocks16MiB)
	return append(out, tail...)
}

// 覆盖 > 512 MiB zip bomb 拦截：同时验证头部 UncompressedSize64 快速拦截，与流式 Flags=0x08 伪造 UncompressedSize=0 膨胀过 512 MiB 的实时流拦截！
func TestZipBombOver512MiBIsRejected(t *testing.T) {
	compressed := buildFastDeflateZeroStream(t, 33) // 33 * 16 MiB = 528 MiB > 512 MiB
	require.Less(t, len(compressed), 2<<20, "高压缩比载荷压缩后体积应小于 2 MiB")

	// 1. 头部诚实声明 528 MiB -> OpenZipCSV 直接快速拒绝
	honestBomb := buildRawZipSingleEntry("bomb.csv", compressed, 0, uint32(528<<20))
	_, err := OpenZipCSV(bytes.NewReader(honestBomb), int64(len(honestBomb)))
	require.ErrorIs(t, err, ErrDecompressedTooLarge)

	// 2. 伪造 Central Directory UncompressedSize=100、实际 Deflate 流 528 MiB -> 解压读取立即报错中止（绝不吐出超限数据）
	spoofedBomb := buildRawZipSingleEntry("bomb.csv", compressed, 0, 100)
	spoofRC, err := OpenZipCSV(bytes.NewReader(spoofedBomb), int64(len(spoofedBomb)))
	require.NoError(t, err)
	copied, err := io.Copy(io.Discard, spoofRC)
	require.Error(t, err)
	require.LessOrEqual(t, copied, int64(100))
	require.NoError(t, spoofRC.Close())

	// 3. 流式限流器 maxBytesReadCloser 直接包裹真实 528 MiB Deflate 解压流 -> 精确在 512 MiB 边界拦截并报 ErrDecompressedTooLarge！
	flateRC := flate.NewReader(bytes.NewReader(compressed))
	guarded := &maxBytesReadCloser{rc: flateRC, limit: MaxDecompressedBytes}
	copied, err = io.Copy(io.Discard, guarded)
	require.ErrorIs(t, err, ErrDecompressedTooLarge)
	require.LessOrEqual(t, copied, MaxDecompressedBytes)
	require.NoError(t, guarded.Close())
}

func TestSymbolArchiveFilenameAndURLBuilders(t *testing.T) {
	market, err := ParseMarket("um")
	require.NoError(t, err)
	require.Equal(t, "venue:binance|market:swap|source:swap_http", market.DefaultSeriesTag())
	spotMarket, err := ParseMarket("spot")
	require.NoError(t, err)
	require.Equal(t, "venue:binance|market:spot|source:spot_http", spotMarket.DefaultSeriesTag())
	_, err = ParseMarket("cm")
	require.Error(t, err)

	pair, err := ParseSymbol("BTC-USDT")
	require.NoError(t, err)
	require.Equal(t, SubjectPair{SubjectID: "BTC-USDT", WireSymbol: "BTCUSDT"}, pair)

	pair, err = ParseSymbol("1000pepeusdt")
	require.NoError(t, err)
	require.Equal(t, SubjectPair{SubjectID: "1000PEPE-USDT", WireSymbol: "1000PEPEUSDT"}, pair)

	desc, ok := ParseArchiveFilename("BTCUSDT-5m-2024-01.zip")
	require.True(t, ok)
	require.Equal(t, KindKlines, desc.Kind)
	require.True(t, desc.Monthly)
	require.Equal(t, "5m", desc.Interval)
	zipURL, chkURL, err := ArchiveURL("", MarketUM, desc)
	require.NoError(t, err)
	require.Equal(t, "https://data.binance.vision/data/futures/um/monthly/klines/BTCUSDT/5m/BTCUSDT-5m-2024-01.zip", zipURL)
	require.Equal(t, zipURL+".CHECKSUM", chkURL)

	mDesc, ok := ParseArchiveFilename("BTCUSDT-metrics-2024-01-15.zip")
	require.True(t, ok)
	require.Equal(t, KindMetrics, mDesc.Kind)
	require.False(t, mDesc.Monthly)
	mZipURL, _, err := ArchiveURL("https://mirror.example.com/", MarketUM, mDesc)
	require.NoError(t, err)
	require.Equal(t, "https://mirror.example.com/data/futures/um/daily/metrics/BTCUSDT/BTCUSDT-metrics-2024-01-15.zip", mZipURL)

	fDesc, ok := ParseArchiveFilename("ETHUSDT-fundingRate-2024-02.zip")
	require.True(t, ok)
	require.Equal(t, KindFundingRate, fDesc.Kind)
	fZipURL, _, err := ArchiveURL("", MarketUM, fDesc)
	require.NoError(t, err)
	require.Equal(t, "https://data.binance.vision/data/futures/um/monthly/fundingRate/ETHUSDT/ETHUSDT-fundingRate-2024-02.zip", fZipURL)

	// 验证长计价后缀（AEUR/EURI/BIDR/IDRT/FDUSD）排在短后缀（EUR/IDR）之前，确保 BTCAEUR -> BTC-AEUR。
	for i := 1; i < len(standardQuoteAssets); i++ {
		require.GreaterOrEqual(t, len(standardQuoteAssets[i-1]), len(standardQuoteAssets[i]),
			"standardQuoteAssets 必须按长度降序排列: %s vs %s", standardQuoteAssets[i-1], standardQuoteAssets[i])
	}
	for raw, want := range map[string]SubjectPair{
		"BTCAEUR":  {SubjectID: "BTC-AEUR", WireSymbol: "BTCAEUR"},
		"BTCEURI":  {SubjectID: "BTC-EURI", WireSymbol: "BTCEURI"},
		"BTCEUR":   {SubjectID: "BTC-EUR", WireSymbol: "BTCEUR"},
		"BTCBIDR":  {SubjectID: "BTC-BIDR", WireSymbol: "BTCBIDR"},
		"BTCIDRT":  {SubjectID: "BTC-IDRT", WireSymbol: "BTCIDRT"},
		"BTCFDUSD": {SubjectID: "BTC-FDUSD", WireSymbol: "BTCFDUSD"},
	} {
		got, parseErr := ParseSymbol(raw)
		require.NoError(t, parseErr, raw)
		require.Equal(t, want, got, raw)
	}

	// 验证时间戳窗口收紧至 [2015-01-01, 2100-01-01)（拦截漏 1 位或多余 1 位的损坏时间戳）。
	for _, badTS := range []string{
		"170406720000",      // 12 位（漏 1 位的毫秒时间戳 -> 1975 年）
		"17040672000000",    // 14 位（多 1 位的毫秒时间戳）
		"173568960000000",   // 15 位（漏 1 位的微秒时间戳）
		"17356896000000000", // 17 位（多 1 位的微秒时间戳）
		"1420070399999",     // 2014-12-31T23:59:59.999Z
		"4102444800000",     // 2100-01-01T00:00:00Z 上界外
	} {
		_, err := NormalizeOpenTimeMS(badTS)
		require.Error(t, err, badTS)
		_, err = NormalizeTimestampMS(badTS)
		require.Error(t, err, badTS)
	}

	// 验证 markPriceKlines / indexPriceKlines / premiumIndexKlines 路径过滤与目录类别一致性检查。
	seg, hit := HasNonTradeKlineDirSegment("/mirror/data/futures/um/monthly/markPriceKlines/BTCUSDT/5m")
	require.True(t, hit)
	require.Equal(t, "markPriceKlines", seg)

	keep, err := InspectArchiveRelPath("data/futures/um/monthly/klines/BTCUSDT/5m/BTCUSDT-5m-2024-01.zip", MarketUM, desc)
	require.NoError(t, err)
	require.True(t, keep)
	for _, skippedRel := range []string{
		"data/futures/um/monthly/markPriceKlines/BTCUSDT/5m/BTCUSDT-5m-2024-01.zip",
		"data/futures/um/monthly/indexPriceKlines/BTCUSDT/5m/BTCUSDT-5m-2024-01.zip",
		"data/futures/um/monthly/premiumIndexKlines/BTCUSDT/5m/BTCUSDT-5m-2024-01.zip",
		"data/futures/cm/monthly/klines/BTCUSD_PERP/5m/BTCUSD_PERP-5m-2024-01.zip",
		"data/futures/um/daily/aggTrades/BTCUSDT/BTCUSDT-aggTrades-2024-01-01.zip",
	} {
		keep, err = InspectArchiveRelPath(skippedRel, MarketUM, desc)
		require.NoError(t, err, skippedRel)
		require.False(t, keep, skippedRel)
	}
	_, err = InspectArchiveRelPath("data/futures/um/daily/metrics/BTCUSDT/BTCUSDT-5m-2024-01.zip", MarketUM, desc)
	require.ErrorContains(t, err, "metrics")
}

// TestFilterFundingSpecialRates 验证股票类永续（如 NVDAUSDT）同小时 +1001~1002ms Special 分红调整剔除与异常多条记录拦截。
func TestFilterFundingSpecialRates(t *testing.T) {
	t0 := time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC)
	rows := []FundingRateRow{
		{FundingTime: t0.Add(-time.Hour).Add(8 * time.Millisecond), IntervalHours: 4, Rate: 0.0001},
		{FundingTime: t0.Add(12 * time.Millisecond), IntervalHours: 4, Rate: 0.00015},   // 01:00:00.012 常规结算
		{FundingTime: t0.Add(1002 * time.Millisecond), IntervalHours: 4, Rate: -0.0048}, // 01:00:01.002 Special 分红调整
		{FundingTime: t0.Add(4 * time.Hour).Add(25 * time.Millisecond), IntervalHours: 4, Rate: 0.0002},
	}
	filtered, removed, err := FilterFundingSpecialRates(rows)
	require.NoError(t, err)
	require.Equal(t, 1, removed)
	require.Len(t, filtered, 3)
	require.Equal(t, t0.Add(12*time.Millisecond), filtered[1].FundingTime)
	require.InDelta(t, 0.00015, filtered[1].Rate, 1e-12)

	// 同小时两条常规结算（均 <= 500ms）必须报错拒绝。
	_, _, err = FilterFundingSpecialRates([]FundingRateRow{
		{FundingTime: t0.Add(10 * time.Millisecond), Rate: 0.0001},
		{FundingTime: t0.Add(200 * time.Millisecond), Rate: 0.0002},
	})
	require.ErrorContains(t, err, "无法归类")

	// 同小时第二条偏移 > 5000ms（如半点结算）必须报错拒绝。
	_, _, err = FilterFundingSpecialRates([]FundingRateRow{
		{FundingTime: t0.Add(10 * time.Millisecond), Rate: 0.0001},
		{FundingTime: t0.Add(30 * time.Minute), Rate: 0.0002},
	})
	require.ErrorContains(t, err, "无法归类")

	// 同小时 >= 3 条记录必须报错拒绝。
	_, _, err = FilterFundingSpecialRates([]FundingRateRow{
		{FundingTime: t0.Add(10 * time.Millisecond), Rate: 0.0001},
		{FundingTime: t0.Add(1001 * time.Millisecond), Rate: -0.003},
		{FundingTime: t0.Add(2000 * time.Millisecond), Rate: -0.001},
	})
	require.ErrorContains(t, err, "3 条")
}

func TestInspectSourceDirRoot(t *testing.T) {
	// 匹配市场或非官方目录名均放行。
	require.NoError(t, InspectSourceDirRoot("/mirror/data", MarketUM))
	require.NoError(t, InspectSourceDirRoot("/mirror/data/futures/um/daily/klines/BTCUSDT/1h", MarketUM))
	require.NoError(t, InspectSourceDirRoot("/mirror/data/spot/monthly/klines/BTCUSDT/1h", MarketSpot))
	// 用户自定义路径含独立 spot / um 目录名（非官方连续段）不误伤。
	require.NoError(t, InspectSourceDirRoot("/Users/alice/spot/my_um_exports", MarketUM))
	require.NoError(t, InspectSourceDirRoot("/Users/alice/um/my_spot_exports", MarketSpot))

	// 非成交价目录拒绝。
	require.ErrorContains(t, InspectSourceDirRoot("/mirror/data/futures/um/daily/markPriceKlines/BTCUSDT/1h", MarketUM), "markPriceKlines")
	require.ErrorContains(t, InspectSourceDirRoot("/mirror/indexPriceKlines", MarketUM), "indexPriceKlines")

	// 官方连续市场目录与 --market 冲突时拒绝。
	require.ErrorContains(t, InspectSourceDirRoot("/mirror/data/spot", MarketUM), "data/spot")
	require.ErrorContains(t, InspectSourceDirRoot("/mirror/data/spot/daily/klines", MarketUM), "data/spot")
	require.ErrorContains(t, InspectSourceDirRoot("/mirror/data/futures/um", MarketSpot), "futures/um")
	require.ErrorContains(t, InspectSourceDirRoot("/mirror/data/futures/cm/daily/klines", MarketUM), "futures/cm")
	require.ErrorContains(t, InspectSourceDirRoot("/mirror/data/option/daily", MarketUM), "data/option")
}
