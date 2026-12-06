package cninfonotice

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/packages/marketcalendar"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

var (
	sinaDateListStartRe = regexp.MustCompile(`(?i)<div\b[^>]*\bclass\s*=\s*["']?datelist["']?[^>]*>`)
	sinaDivTokenRe      = regexp.MustCompile(`(?i)</?div\b[^>]*>`)
	sinaBulletinEntryRe = regexp.MustCompile(`(?is)(\d{4}-\d{2}-\d{2})\s*(?:&nbsp;|\s)*<a\b[^>]*\bhref\s*=\s*['"]([^'"]*)['"][^>]*>([\s\S]*?)</a>`)
	sinaNextPageRe      = regexp.MustCompile(`(?i)Page=(\d+)[^>]*>\s*下一页\s*</a>`)
)

type sinaParsedPage struct {
	items       []sinaBulletinEntry
	hasNextPage bool
}

type sinaBulletinEntry struct {
	dedupKey string
	date     marketcalendar.CivilDate
	title    string
}

// fetchSinaFallback 从新浪财经公告列表页（vCB_AllBulletin，GB18030，每页 30 条）回落拉取公告。
// 翻页参数必须使用大写 Page=（小写 page= 会静默返回第 1 页）。
func (p *Provider) fetchSinaFallback(ctx context.Context, code string, windowStart, windowEnd marketcalendar.CivilDate) ([]noticeItem, error) {
	seen := make(map[string]struct{})
	var items []noticeItem
	for page := 1; page <= p.maxPages; page++ {
		endpoint := fmt.Sprintf("%s/corp/go.php/vCB_AllBulletin/stockid/%s.phtml", p.sinaBaseURL, code)
		if page > 1 {
			endpoint += fmt.Sprintf("?Page=%d", page)
		}
		body, found, err := p.sinaHTTP.Get(ctx, endpoint)
		if err != nil {
			return nil, fmt.Errorf("取新浪公告第 %d 页：%w", page, err)
		}
		if !found {
			return nil, fmt.Errorf("取新浪公告第 %d 页：%w", page, marketdata.HTTPStatusError(http.StatusNotFound))
		}
		parsed, err := parseSinaBulletinHTML(body)
		if err != nil {
			return nil, fmt.Errorf("%w: 解析新浪公告第 %d 页：%v", marketdata.ErrProtocol, page, err)
		}
		if len(parsed.items) == 0 {
			if page > 1 {
				return nil, fmt.Errorf("%w: 新浪公告第 %d 页为空，翻页未推进", marketdata.ErrProtocol, page)
			}
			break
		}
		var oldest marketcalendar.CivilDate
		newCount := 0
		for _, entry := range parsed.items {
			if oldest.IsZero() || entry.date.Before(oldest) {
				oldest = entry.date
			}
			if _, dup := seen[entry.dedupKey]; dup {
				continue
			}
			seen[entry.dedupKey] = struct{}{}
			newCount++
			if entry.date.Before(windowStart) || entry.date.After(windowEnd) {
				continue
			}
			items = append(items, noticeItem{date: entry.date, title: entry.title})
		}
		if oldest.Before(windowStart) {
			break
		}
		if newCount == 0 {
			return nil, fmt.Errorf("%w: 新浪公告第 %d 页内容全部重复，翻页未推进", marketdata.ErrProtocol, page)
		}
		if !parsed.hasNextPage {
			break
		}
		if page == p.maxPages {
			return nil, fmt.Errorf("%w: 新浪公告翻页超过上限 %d 页仍未覆盖到 %s", marketdata.ErrProtocol, p.maxPages, windowStart)
		}
	}
	return items, nil
}

func parseSinaBulletinHTML(raw []byte) (sinaParsedPage, error) {
	decoded, err := io.ReadAll(transform.NewReader(bytes.NewReader(raw), simplifiedchinese.GB18030.NewDecoder()))
	if err != nil {
		return sinaParsedPage{}, fmt.Errorf("GB18030 解码失败：%w", err)
	}
	text := string(decoded)
	if !strings.Contains(strings.ToLower(text), "</html>") {
		return sinaParsedPage{}, fmt.Errorf("新浪公告页缺少结束标签 </html>（响应可能被截断）")
	}
	listHTML, err := extractBalancedDateList(text)
	if err != nil {
		return sinaParsedPage{}, err
	}
	matches := sinaBulletinEntryRe.FindAllStringSubmatch(listHTML, -1)
	if len(matches) == 0 && strings.Contains(strings.ToLower(listHTML), "<a") {
		return sinaParsedPage{}, fmt.Errorf("新浪公告列表包含链接但未解析出任何条目，页面格式可能已变更")
	}
	items := make([]sinaBulletinEntry, 0, len(matches))
	for _, match := range matches {
		date, dateErr := marketcalendar.ParseCivilDate(match[1])
		if dateErr != nil {
			return sinaParsedPage{}, fmt.Errorf("公告日期 %q 无效：%w", match[1], dateErr)
		}
		title := cleanNoticeTitle(match[3])
		href := strings.TrimSpace(match[2])
		dedupKey := href
		if dedupKey == "" {
			dedupKey = match[1] + "\x00" + title
		}
		items = append(items, sinaBulletinEntry{dedupKey: dedupKey, date: date, title: title})
	}
	return sinaParsedPage{
		items:       items,
		hasNextPage: sinaNextPageRe.MatchString(text),
	}, nil
}

// extractBalancedDateList 按平衡 <div>/</div> 扫描提取 <div class="datelist"> 完整内部 HTML；
// 缺失或截断未闭合一律报错，避免静默产出半页公告。
func extractBalancedDateList(text string) (string, error) {
	startLoc := sinaDateListStartRe.FindStringIndex(text)
	if startLoc == nil {
		return "", fmt.Errorf("未找到公告列表容器 div.datelist")
	}
	innerStart := startLoc[1]
	depth := 1
	pos := innerStart
	for pos < len(text) {
		tok := sinaDivTokenRe.FindStringIndex(text[pos:])
		if tok == nil {
			break
		}
		token := strings.ToLower(text[pos+tok[0] : pos+tok[1]])
		if strings.HasPrefix(token, "</div") {
			depth--
			if depth == 0 {
				return text[innerStart : pos+tok[0]], nil
			}
		} else {
			depth++
		}
		pos += tok[1]
	}
	return "", fmt.Errorf("公告列表容器 div.datelist 未闭合（响应可能被截断）")
}
