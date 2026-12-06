package eastmoneyselect

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"io"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	commonsrc "github.com/mooyang-code/moox/modules/collector/internal/sources/stockcn"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

const (
	defaultSinaBaseURL = "https://vip.stock.finance.sina.com.cn"
	sinaStockTypeTotal = "TotalStock"
	sinaStockTypeFloat = "LiuTongA"
	sharesPerWan       = 10000.0
)

type shareChange struct {
	date   int
	shares float64
}

var (
	reMainTableOpen    = regexp.MustCompile(`(?i)<table\b[^>]*\bid=["']StockStructureHistoryTable["'][^>]*>`)
	reTableTag         = regexp.MustCompile(`(?i)<table\b|</table\s*>`)
	reHistoryTableOpen = regexp.MustCompile(`(?i)<table\b[^>]*\bid=["']historyTable\d+["'][^>]*>`)
	reTableClose       = regexp.MustCompile(`(?i)</table\s*>`)
	reNestedTableOpen  = regexp.MustCompile(`(?i)<table\b`)
	reTRBlock          = regexp.MustCompile(`(?is)<tr\b[^>]*>(.*?)</tr\s*>`)
	reTDBlock          = regexp.MustCompile(`(?is)<td\b[^>]*>(.*?)</td\s*>`)
	reTDOpen           = regexp.MustCompile(`(?i)<td\b`)
	reHTMLTag          = regexp.MustCompile(`<[^>]*>`)
)

// extractMainHistoryTable 提取平衡闭合的 <table id="StockStructureHistoryTable">...</table> 内容；
// 若主表缺失或未闭合（含响应在多张 historyTable 之间被截断），返回错误避免写出半截数据。
func extractMainHistoryTable(text string) (string, error) {
	openLoc := reMainTableOpen.FindStringIndex(text)
	if openLoc == nil {
		return "", fmt.Errorf("页面缺少股本变动历史主表")
	}
	rest := text[openLoc[1]:]
	depth := 1
	for _, loc := range reTableTag.FindAllStringIndex(rest, -1) {
		if strings.HasPrefix(rest[loc[0]:loc[1]], "</") {
			depth--
			if depth == 0 {
				return rest[:loc[0]], nil
			}
		} else {
			depth++
		}
	}
	return "", fmt.Errorf("股本变动历史主表未闭合")
}

func (p *Provider) fetchSinaShareHistory(ctx context.Context, code, stockType string) ([]shareChange, error) {
	url := fmt.Sprintf("%s/corp/go.php/vCI_StockStructureHistory/stockid/%s/stocktype/%s.phtml", p.sinaBaseURL, code, stockType)
	body, found, err := p.sinaHTTP.Get(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("取 %s 历史股本（%s）：%w", code, stockType, err)
	}
	if !found {
		return nil, fmt.Errorf("取 %s 历史股本（%s）：%w", code, stockType, marketdata.HTTPStatusError(http.StatusNotFound))
	}
	changes, err := parseSinaShareHistory(body)
	if err != nil {
		return nil, fmt.Errorf("%w: 解析 %s 历史股本（%s）：%v", marketdata.ErrProtocol, code, stockType, err)
	}
	return changes, nil
}

// parseSinaShareHistory 严格解析新浪股本变动历史页（GB18030 HTML）：
// 必须找到平衡闭合的主表 StockStructureHistoryTable 与至少一个闭合的 historyTable 子表；每个含 <td> 的行必须恰好有日期与“<数字>万股”两列。
// 表格存在但没有数据行（来源未收录该股票）返回空切片；表格缺失、截断或任一行解析失败都返回错误，不写出半截数据。
func parseSinaShareHistory(body []byte) ([]shareChange, error) {
	decoded, err := io.ReadAll(transform.NewReader(bytes.NewReader(body), simplifiedchinese.GB18030.NewDecoder()))
	if err != nil {
		return nil, fmt.Errorf("解码页面失败：%v", err)
	}
	mainBody, err := extractMainHistoryTable(string(decoded))
	if err != nil {
		return nil, err
	}

	opens := reHistoryTableOpen.FindAllStringIndex(mainBody, -1)
	if len(opens) == 0 {
		return nil, fmt.Errorf("页面缺少 historyTable 表格")
	}

	var records []shareChange
	for _, openLoc := range opens {
		rest := mainBody[openLoc[1]:]
		closeLoc := reTableClose.FindStringIndex(rest)
		if closeLoc == nil {
			return nil, fmt.Errorf("historyTable 表格未闭合")
		}
		tableBody := rest[:closeLoc[0]]
		if reNestedTableOpen.MatchString(tableBody) {
			return nil, fmt.Errorf("historyTable 内出现未预期的嵌套表格")
		}
		// 检查表内是否存在未闭合的 <tr>/<td>：先统计整表 <td> 开标签数量，再核对解析到的单元格数。
		totalTDOpens := len(reTDOpen.FindAllStringIndex(tableBody, -1))
		matchedTDs := 0
		for _, trMatch := range reTRBlock.FindAllStringSubmatch(tableBody, -1) {
			rowHTML := trMatch[1]
			tdMatches := reTDBlock.FindAllStringSubmatch(rowHTML, -1)
			if len(tdMatches) == 0 {
				// 跳过仅含 <th> 的表头行；若出现未闭合的 <td> 会由下方的 totalTDOpens 校验捕获。
				continue
			}
			matchedTDs += len(tdMatches)
			if len(tdMatches) != 2 {
				return nil, fmt.Errorf("股本变动行有 %d 列，期望 2 列", len(tdMatches))
			}
			dateText := cleanCell(tdMatches[0][1])
			valText := cleanCell(tdMatches[1][1])
			day, err := time.Parse("2006-01-02", dateText)
			if err != nil {
				return nil, fmt.Errorf("变动日期 %q 无效", dateText)
			}
			shares, err := parseWanShares(valText)
			if err != nil {
				return nil, fmt.Errorf("%s 的股数 %q 无效：%v", dateText, valText, err)
			}
			records = append(records, shareChange{date: commonsrc.DateInt(day), shares: shares})
		}
		if matchedTDs != totalTDOpens {
			return nil, fmt.Errorf("historyTable 存在未闭合的单元格（td 开标签 %d，闭合 %d）", totalTDOpens, matchedTDs)
		}
	}

	sort.SliceStable(records, func(i, j int) bool { return records[i].date < records[j].date })
	return records, nil
}

func cleanCell(raw string) string {
	stripped := reHTMLTag.ReplaceAllString(raw, "")
	unescaped := html.UnescapeString(stripped)
	unescaped = strings.ReplaceAll(unescaped, "\u00a0", " ")
	return strings.TrimSpace(unescaped)
}

func parseWanShares(text string) (float64, error) {
	if !strings.HasSuffix(text, "万股") {
		return 0, fmt.Errorf("缺少单位“万股”")
	}
	numText := strings.TrimSpace(strings.TrimSuffix(text, "万股"))
	numText = strings.ReplaceAll(numText, ",", "")
	if numText == "" {
		return 0, fmt.Errorf("数值为空")
	}
	wan, err := strconv.ParseFloat(numText, 64)
	if err != nil || math.IsNaN(wan) || math.IsInf(wan, 0) || wan < 0 {
		return 0, fmt.Errorf("不是合法非负数")
	}
	shares := wan * sharesPerWan
	if math.IsNaN(shares) || math.IsInf(shares, 0) {
		return 0, fmt.Errorf("换算后溢出")
	}
	return shares, nil
}

// shareOn 返回变动日期不晚于 date 的最近一条正股本值；早于首条变动记录或值为 0（如尚未流通）时返回 false。
func shareOn(records []shareChange, date int) (float64, bool) {
	index := sort.Search(len(records), func(i int) bool { return records[i].date > date })
	if index == 0 {
		return 0, false
	}
	val := records[index-1].shares
	if val <= 0 {
		return 0, false
	}
	return val, true
}
