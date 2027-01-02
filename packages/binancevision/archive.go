package binancevision

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

// DefaultBaseURL 是币安官方历史数据站根地址。
const DefaultBaseURL = "https://data.binance.vision"

// Market 表示 Binance Vision 的市场分类。
type Market string

const (
	MarketSpot Market = "spot"
	MarketUM   Market = "um"
)

// ParseMarket 解析市场标识（spot 或 um）。
func ParseMarket(raw string) (Market, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case string(MarketSpot):
		return MarketSpot, nil
	case string(MarketUM):
		return MarketUM, nil
	default:
		return "", fmt.Errorf("不支持的 Binance Vision 市场 %q（仅支持 spot 或 um）", raw)
	}
}

// DefaultSeriesTag 返回对应市场在 MooX Collector 中的标准 series_tag。
func (m Market) DefaultSeriesTag() string {
	if m == MarketUM {
		return "venue:binance|market:swap|source:swap_http"
	}
	return "venue:binance|market:spot|source:spot_http"
}

// DataKind 表示 Binance Vision 的归档数据类型。
type DataKind string

const (
	KindKlines      DataKind = "klines"
	KindFundingRate DataKind = "fundingRate"
	KindMetrics     DataKind = "metrics"
)

// SubjectPair 保存 MooX 规范标的 ID（如 BTC-USDT）与币安交易对代码（如 BTCUSDT）。
type SubjectPair struct {
	SubjectID  string
	WireSymbol string
}

// standardQuoteAssets 按后缀长度严格降序排列币安常见计价资产，用于将无连字符交易对（如 BTCUSDT、BTCAEUR、1000PEPEUSDT）
// 准确反推为 BASE-QUOTE，防止 AEUR/EURI/BIDR/IDRT 等 4 字符后缀被 EUR/IDR 等 3 字符短后缀提前抢配。
var standardQuoteAssets = []string{
	// 5 字符
	"FDUSD",
	// 4 字符
	"USDT", "USDC", "BUSD", "TUSD", "USDP", "USDS",
	"AEUR", "EURI", "BIDR", "IDRT", "BKRW", "BVND", "DOGE",
	// 3 字符
	"BTC", "ETH", "BNB", "XRP", "SOL", "TRX", "DOT",
	"DAI", "VAI", "UST", "PAX",
	"EUR", "GBP", "AUD", "TRY", "BRL", "JPY", "ARS", "ZAR",
	"RUB", "UAH", "NGN", "PLN", "RON", "MXN", "COP", "CZK", "IDR", "KRW",
}

// ParseSymbol 将用户传入的标的表示（"BTC-USDT" 或 "BTCUSDT"）解析为规范的 SubjectPair。
func ParseSymbol(raw string) (SubjectPair, error) {
	cleaned := strings.ToUpper(strings.TrimSpace(raw))
	if cleaned == "" {
		return SubjectPair{}, fmt.Errorf("标的代码不能为空")
	}
	if strings.Contains(cleaned, "-") {
		parts := strings.Split(cleaned, "-")
		if len(parts) != 2 || !isValidAssetToken(parts[0]) || !isValidAssetToken(parts[1]) {
			return SubjectPair{}, fmt.Errorf("标的代码 %q 格式非法（期望 BASE-QUOTE，例如 BTC-USDT）", raw)
		}
		return SubjectPair{
			SubjectID:  parts[0] + "-" + parts[1],
			WireSymbol: parts[0] + parts[1],
		}, nil
	}
	for _, quote := range standardQuoteAssets {
		if strings.HasSuffix(cleaned, quote) && len(cleaned) > len(quote) {
			base := cleaned[:len(cleaned)-len(quote)]
			if isValidAssetToken(base) {
				return SubjectPair{
					SubjectID:  base + "-" + quote,
					WireSymbol: base + quote,
				}, nil
			}
		}
	}
	return SubjectPair{}, fmt.Errorf("无法从 %q 自动拆分计价币，请使用 BASE-QUOTE 格式（例如 BTC-USDT）", raw)
}

func isValidAssetToken(token string) bool {
	if token == "" {
		return false
	}
	for _, r := range token {
		if (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !unicode.Is(unicode.Han, r) {
			return false
		}
	}
	return true
}

// ArchiveDescriptor 描述一个官方 Binance Vision ZIP 归档文件的元信息。
type ArchiveDescriptor struct {
	Kind       DataKind
	WireSymbol string
	Interval   string // 仅 KindKlines 有值，如 "1m"、"5m"、"1h"
	Monthly    bool   // true 为 YYYY-MM 月包，false 为 YYYY-MM-DD 日包
	Period     string // "2024-01" 或 "2024-01-15"
	StartUTC   time.Time
	EndUTC     time.Time // 半开区间上界 [StartUTC, EndUTC)
}

// ParseArchiveFilename 解析官方 ZIP 文件名，例如：
//   - BTCUSDT-5m-2024-01.zip / BTCUSDT-5m-2024-01-15.zip
//   - BTCUSDT-fundingRate-2024-01.zip
//   - BTCUSDT-metrics-2024-01-15.zip
func ParseArchiveFilename(filename string) (ArchiveDescriptor, bool) {
	base := strings.TrimSpace(filename)
	if !strings.HasSuffix(strings.ToLower(base), ".zip") {
		return ArchiveDescriptor{}, false
	}
	stem := base[:len(base)-4]
	parts := strings.Split(stem, "-")
	// 月包至少 4 段：<SYM>-<TAG>-<YYYY>-<MM>；日包至少 5 段：<SYM>-<TAG>-<YYYY>-<MM>-<DD>。
	if len(parts) != 4 && len(parts) != 5 {
		return ArchiveDescriptor{}, false
	}
	symbol := strings.ToUpper(strings.TrimSpace(parts[0]))
	tag := strings.TrimSpace(parts[1])
	if symbol == "" || tag == "" {
		return ArchiveDescriptor{}, false
	}

	var (
		monthly  bool
		period   string
		startUTC time.Time
		endUTC   time.Time
	)
	if len(parts) == 4 {
		period = parts[2] + "-" + parts[3]
		t, err := time.ParseInLocation("2006-01", period, time.UTC)
		if err != nil || t.Format("2006-01") != period {
			return ArchiveDescriptor{}, false
		}
		monthly = true
		startUTC = t.UTC()
		endUTC = startUTC.AddDate(0, 1, 0)
	} else {
		period = parts[2] + "-" + parts[3] + "-" + parts[4]
		t, err := time.ParseInLocation("2006-01-02", period, time.UTC)
		if err != nil || t.Format("2006-01-02") != period {
			return ArchiveDescriptor{}, false
		}
		monthly = false
		startUTC = t.UTC()
		endUTC = startUTC.AddDate(0, 0, 1)
	}

	desc := ArchiveDescriptor{
		WireSymbol: symbol,
		Monthly:    monthly,
		Period:     period,
		StartUTC:   startUTC,
		EndUTC:     endUTC,
	}
	switch {
	case strings.EqualFold(tag, string(KindFundingRate)):
		desc.Kind = KindFundingRate
	case strings.EqualFold(tag, string(KindMetrics)):
		desc.Kind = KindMetrics
	default:
		desc.Kind = KindKlines
		desc.Interval = tag
	}
	return desc, true
}

// ArchiveRelativePath 返回官方 Binance Vision 相对站点根的路径（不含前导斜杠），同时用于构造 URL 与本地缓存目录结构。
func ArchiveRelativePath(market Market, desc ArchiveDescriptor) (string, error) {
	granularity := "daily"
	if desc.Monthly {
		granularity = "monthly"
	}
	symbol := strings.ToUpper(strings.TrimSpace(desc.WireSymbol))
	if symbol == "" || desc.Period == "" {
		return "", fmt.Errorf("归档描述缺少交易对或日期周期")
	}
	switch desc.Kind {
	case KindKlines:
		if strings.TrimSpace(desc.Interval) == "" {
			return "", fmt.Errorf("klines 归档缺少周期 interval")
		}
		prefix := "data/spot"
		if market == MarketUM {
			prefix = "data/futures/um"
		}
		file := fmt.Sprintf("%s-%s-%s.zip", symbol, desc.Interval, desc.Period)
		return fmt.Sprintf("%s/%s/klines/%s/%s/%s", prefix, granularity, symbol, desc.Interval, file), nil
	case KindFundingRate:
		if market != MarketUM {
			return "", fmt.Errorf("spot 市场没有 fundingRate 归档")
		}
		file := fmt.Sprintf("%s-fundingRate-%s.zip", symbol, desc.Period)
		return fmt.Sprintf("data/futures/um/%s/fundingRate/%s/%s", granularity, symbol, file), nil
	case KindMetrics:
		if market != MarketUM {
			return "", fmt.Errorf("spot 市场没有 metrics 归档")
		}
		file := fmt.Sprintf("%s-metrics-%s.zip", symbol, desc.Period)
		return fmt.Sprintf("data/futures/um/%s/metrics/%s/%s", granularity, symbol, file), nil
	default:
		return "", fmt.Errorf("未知的归档类型 %q", desc.Kind)
	}
}

// IsNonTradeKlineDirSegment 判断目录段是否为币安非成交价 K 线归档目录（markPriceKlines / indexPriceKlines / premiumIndexKlines）。
// 这些目录下的 ZIP 文件名与成交价 klines 完全同名（如 BTCUSDT-5m-2024-01.zip），绝不能混入成交价 K 线导入。
func IsNonTradeKlineDirSegment(segment string) bool {
	switch strings.ToLower(strings.TrimSpace(segment)) {
	case "markpriceklines", "indexpriceklines", "premiumindexklines":
		return true
	default:
		return false
	}
}

// HasNonTradeKlineDirSegment 检查给定目录路径本身是否包含非成交价 K 线目录段，若是则返回命中的目录段名。
func HasNonTradeKlineDirSegment(dirPath string) (string, bool) {
	cleaned := filepath.ToSlash(filepath.Clean(dirPath))
	for _, seg := range strings.Split(cleaned, "/") {
		if IsNonTradeKlineDirSegment(seg) {
			return seg, true
		}
	}
	return "", false
}

// InspectSourceDirRoot 校验已解析为绝对真实路径（Abs + EvalSymlinks）的 --source-dir 根目录：
//  1. 拒绝指向 markPriceKlines / indexPriceKlines / premiumIndexKlines 等非成交价目录（含相对路径 "." 或软链接目标）；
//  2. 仅按官方连续路径段（data/spot、futures/um、futures/cm、data/option、data/eoptions）识别根目录所属市场，
//     与 --market 不符时报错拒绝，避免把现货目录当成 um 合约写入（不匹配单个 spot/um 目录名，防止误伤用户自定义路径）。
func InspectSourceDirRoot(resolvedDirPath string, market Market) error {
	if badSeg, hit := HasNonTradeKlineDirSegment(resolvedDirPath); hit {
		return fmt.Errorf("--source-dir %s 指向了非成交价目录 %s（仅支持成交价 klines）", resolvedDirPath, badSeg)
	}
	cleaned := filepath.ToSlash(filepath.Clean(resolvedDirPath))
	rawParts := strings.Split(cleaned, "/")
	segs := make([]string, 0, len(rawParts))
	for _, p := range rawParts {
		if s := strings.ToLower(strings.TrimSpace(p)); s != "" {
			segs = append(segs, s)
		}
	}
	for i := 0; i < len(segs); i++ {
		if segs[i] == "data" && i+1 < len(segs) {
			switch segs[i+1] {
			case "spot":
				if market != MarketSpot {
					return fmt.Errorf("--source-dir %s 指向现货官方目录 data/spot，与 --market %s 不符", resolvedDirPath, market)
				}
			case "option", "eoptions":
				return fmt.Errorf("--source-dir %s 指向期权官方目录 data/%s，暂不支持导入", resolvedDirPath, segs[i+1])
			}
		}
		if segs[i] == "futures" && i+1 < len(segs) {
			switch segs[i+1] {
			case "um":
				if market != MarketUM {
					return fmt.Errorf("--source-dir %s 指向 U 本位合约官方目录 futures/um，与 --market %s 不符", resolvedDirPath, market)
				}
			case "cm":
				return fmt.Errorf("--source-dir %s 指向币本位合约官方目录 futures/cm，暂不支持导入", resolvedDirPath)
			}
		}
	}
	return nil
}

// InspectArchiveRelPath 检查本地扫描时相对 --source-dir 的路径（正斜杠分隔）与目标市场及文件名解析出的 desc.Kind 是否匹配：
//   - 命中 markPriceKlines / indexPriceKlines / premiumIndexKlines 或非目标市场（spot/um/cm/option）或非支持类别目录时返回 keep=false, err=nil；
//   - 路径中显式包含官方归档类别目录段（klines / metrics / fundingRate）但与文件名类型 desc.Kind 不一致时返回明确错误。
func InspectArchiveRelPath(relSlashPath string, market Market, desc ArchiveDescriptor) (keep bool, err error) {
	parts := strings.Split(strings.Trim(relSlashPath, "/"), "/")
	if len(parts) <= 1 {
		return true, nil
	}
	dirSegments := parts[:len(parts)-1]
	for _, rawSeg := range dirSegments {
		seg := strings.ToLower(strings.TrimSpace(rawSeg))
		if seg == "" {
			continue
		}
		if IsNonTradeKlineDirSegment(seg) {
			return false, nil
		}
		switch market {
		case MarketUM:
			if seg == "spot" || seg == "cm" || seg == "option" || seg == "eoptions" {
				return false, nil
			}
		case MarketSpot:
			if seg == "futures" || seg == "um" || seg == "cm" || seg == "option" || seg == "eoptions" {
				return false, nil
			}
		}
		switch seg {
		case "klines":
			if desc.Kind != KindKlines {
				return false, fmt.Errorf("归档路径 %q 位于 klines 目录，但文件名解析类型为 %s", relSlashPath, desc.Kind)
			}
		case "metrics":
			if desc.Kind != KindMetrics {
				return false, fmt.Errorf("归档路径 %q 位于 metrics 目录，但文件名解析类型为 %s", relSlashPath, desc.Kind)
			}
		case "fundingrate":
			if desc.Kind != KindFundingRate {
				return false, fmt.Errorf("归档路径 %q 位于 fundingRate 目录，但文件名解析类型为 %s", relSlashPath, desc.Kind)
			}
		case "aggtrades", "trades", "bookdepth", "bookticker", "liquidationorders",
			"liquidationsnapshot", "indexpriceconstituents", "bvolindex":
			return false, nil
		}
	}
	return true, nil
}

// ArchiveURL 拼接 baseURL 与官方相对路径，返回 ZIP 下载地址及其 .CHECKSUM 地址。
func ArchiveURL(baseURL string, market Market, desc ArchiveDescriptor) (zipURL string, checksumURL string, err error) {
	rel, err := ArchiveRelativePath(market, desc)
	if err != nil {
		return "", "", err
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		base = DefaultBaseURL
	}
	zipURL = base + "/" + rel
	return zipURL, zipURL + ".CHECKSUM", nil
}
