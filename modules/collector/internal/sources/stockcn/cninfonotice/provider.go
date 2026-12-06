// Package cninfonotice 从巨潮资讯公告查询接口取 A 股上市公司公告标题（主源失败时回落新浪公告列表页），
// 按任务参数传入的最多 4 组关键词计数，输出固定的 5 个日线附加字段（notice_count、notice_g1～notice_g4）。
//
// 归属规则：按内嵌 A 股交易日历，公告披露日期落在 (上一个交易日, T] 的计入交易日 T，
// 周末与节假日披露的公告自动归入之后第一个交易日；标题原文不落库。
package cninfonotice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	commonsrc "github.com/mooyang-code/moox/modules/collector/internal/sources/stockcn"
	"github.com/mooyang-code/moox/packages/marketcalendar"
	"github.com/mooyang-code/moox/packages/stockquote"
)

const (
	FieldNoticeCount = "notice_count"
	FieldNoticeG1    = "notice_g1"
	FieldNoticeG2    = "notice_g2"
	FieldNoticeG3    = "notice_g3"
	FieldNoticeG4    = "notice_g4"

	defaultPageSize = 30
	defaultMaxPages = 50
)

var (
	shanghaiLoc     = mustLoadShanghai()
	htmlTagStripper = regexp.MustCompile(`<[^>]+>`)
)

func mustLoadShanghai() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}

type Config struct {
	CNINFOBaseURL string
	SinaBaseURL   string
	HTTPClient    *http.Client
	RateLimit     marketdata.RateLimitPolicy
	MaxPages      int
}

type Provider struct {
	cninfoBaseURL string
	sinaBaseURL   string
	cninfoHTTP    *commonsrc.FieldHTTP
	sinaHTTP      *commonsrc.FieldHTTP
	maxPages      int

	// 巨潮股票列表对照是全市场一份：由 PrepareBatch 在批次开始时取一次，之后只读（并发的 FetchFields 都在它之后）。
	// 取不到也记下来：这一批后面的股票直接走新浪备源，不再每只各等一次超时。
	orgByCode map[string]string
	orgErr    error

	// primaryBreaker 是主源（巨潮）这条腿的熔断：连续失败到阈值后这一批不再试主源，直接走新浪。
	// 巨潮整体无响应时每只都先等满超时再回落，60 秒的实时批次只能走完一半，其余整行不写。
	// 不只看 HTTP 结果：巨潮限流时会回 200 加一段非 JSON，失败落在解析上，所以在 fetchPrimary 这一层上报结果。
	primaryBreaker *marketdata.InvocationBreakerSession
}

// primaryLeg 是熔断里主源这条腿的名字。
const primaryLeg = "cninfo"

// errPrimarySkipped 表示巨潮已连续失败、这一批不再试主源，直接走新浪备源。
var errPrimarySkipped = errors.New("巨潮已连续失败，本批次直接用新浪备源")

// errBatchNotPrepared 表示这一批没有沪深股票、批次开始时没取巨潮股票对照表（见 PrepareBatch）。
var errBatchNotPrepared = errors.New("本批次没有沪深股票，未取巨潮股票对照表")

func New(cfg Config) *Provider {
	if cfg.CNINFOBaseURL == "" {
		cfg.CNINFOBaseURL = "https://www.cninfo.com.cn"
	}
	if cfg.SinaBaseURL == "" {
		cfg.SinaBaseURL = "https://vip.stock.finance.sina.com.cn"
	}
	fallback := marketdata.RateLimitPolicy{RequestsPerSecond: 15, Burst: 6, MaxConcurrent: 4, Cooldown: time.Second, RequestTimeout: 3 * time.Second}
	cninfoHeaders := map[string]string{
		"User-Agent": stockquote.BrowserUserAgent,
		"Referer":    "https://www.cninfo.com.cn/new/commonUrl/pageOfSearch?url=disclosure/list/search",
		"Accept":     "application/json, text/plain, */*",
	}
	maxPages := cfg.MaxPages
	if maxPages <= 0 {
		maxPages = defaultMaxPages
	}
	// 熔断阈值取并发名额（不低于 3）：阈值同时是在途上限，比并发还小会白白把巨潮的并发压下来。
	policy := cfg.RateLimit.WithDefaults(fallback)
	return &Provider{
		cninfoBaseURL: strings.TrimRight(cfg.CNINFOBaseURL, "/"),
		sinaBaseURL:   strings.TrimRight(cfg.SinaBaseURL, "/"),
		cninfoHTTP:    commonsrc.NewFieldHTTP(cfg.HTTPClient, cfg.RateLimit, fallback, 8<<20).WithHeaders(cninfoHeaders),
		// 新浪公告页的地址里带股票代码：404 是“新浪没有这只股票”，这只股票取不到公告（照旧报错、不写零），但这条腿不算故障。
		sinaHTTP:       commonsrc.NewFieldHTTP(cfg.HTTPClient, cfg.RateLimit, fallback, 4<<20).WithHeaders(commonsrc.SinaHeaders()).WithSubjectNotFound(),
		maxPages:       maxPages,
		primaryBreaker: marketdata.NewInvocationBreaker(max(3, policy.MaxConcurrent)).NewSession(),
	}
}

// 装配时按这个能力认出全市场一份的来源（见 marketwiring.FieldSources）：接口没实现上，管线就不会在批次开始时取。
var _ marketdata.BatchFieldSource = (*Provider)(nil)

func (p *Provider) Descriptor() marketdata.ProviderDescriptor {
	return marketdata.ProviderDescriptor{
		ID:              "cninfo_notice",
		SourceID:        "notice_http",
		DisplayName:     "巨潮公告（新浪备源）",
		Hosts:           []string{"www.cninfo.com.cn", "vip.stock.finance.sina.com.cn"},
		ProtocolVariant: "http",
		Transport:       "https",
		Port:            443,
	}
}

// FieldSpecs：公告条数与命中数为当日离散计数，停牌日补出的行填 0（fill=zero）。
func (p *Provider) FieldSpecs() []marketdata.FieldSpec {
	spec := func(id, name string) marketdata.FieldSpec {
		return marketdata.FieldSpec{ID: id, Name: name, Group: marketdata.GroupNotice, Type: marketdata.FieldTypeInt, Fill: "zero", Frequencies: []string{"1d"}}
	}
	return []marketdata.FieldSpec{
		spec(FieldNoticeCount, "公告条数"),
		spec(FieldNoticeG1, "公告分组1命中数"),
		spec(FieldNoticeG2, "公告分组2命中数"),
		spec(FieldNoticeG3, "公告分组3命中数"),
		spec(FieldNoticeG4, "公告分组4命中数"),
	}
}

type tradingDaySlot struct {
	date   marketcalendar.CivilDate
	barKey time.Time
}

type noticeItem struct {
	date  marketcalendar.CivilDate
	title string
}

// FetchFields 返回 [Start, End) 内各交易日的公告条数与关键词分组命中数。
// 北交所、无交易日或巨潮对照表确认不存在的股票返回 nil, nil；主源失败时自动回落新浪公告列表页。
func (p *Provider) FetchFields(ctx context.Context, req marketdata.FieldRequest) (map[time.Time]map[string]marketdata.FieldValue, error) {
	symbol, ok := commonsrc.FieldSymbol(req.SubjectID)
	if !ok || !req.End.After(req.Start) {
		return nil, nil
	}
	slots, windowStart, windowEnd, err := noticeWindow(req.Start, req.End)
	if err != nil {
		return nil, fmt.Errorf("计算 %s 公告日期区间：%w", req.SubjectID, err)
	}
	if len(slots) == 0 {
		return nil, nil
	}
	code := symbol[2:]
	primaryErr := errPrimarySkipped
	if p.primaryBreaker.Admit(ctx, primaryLeg) {
		var (
			items      []noticeItem
			stockKnown bool
		)
		items, stockKnown, primaryErr = p.fetchPrimary(ctx, symbol, code, windowStart, windowEnd)
		// 主源这条腿按“本次拿到没有”计失败（不分状态码）：它本来就有新浪备源，403、404 这种接口变了、
		// 出口被拒的情况也该停下换备源，不要每只股票都先往巨潮打一次。
		p.primaryBreaker.ObserveFailure(ctx, primaryLeg, primaryErr)
		if primaryErr == nil {
			if !stockKnown {
				// 对照表已成功加载但查无此股：按“来源没有这只股票”处理，不报错、不回落。
				return nil, nil
			}
			return aggregateNotices(slots, items, req.NoticeGroups), nil
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("取 %s 公告：%w", req.SubjectID, primaryErr)
		}
	} else if last := p.primaryBreaker.LastError(primaryLeg); last != nil {
		primaryErr = last
	}
	// 主源失败时回落新浪公告列表页。
	fallbackItems, fallbackErr := p.fetchSinaFallback(ctx, code, windowStart, windowEnd)
	if fallbackErr != nil {
		return nil, fmt.Errorf("取 %s 公告失败（主源：%w；备源：%w）", req.SubjectID, primaryErr, fallbackErr)
	}
	return aggregateNotices(slots, fallbackItems, req.NoticeGroups), nil
}

// noticeWindow 按内嵌 cn_stock 交易日历计算 [start, end) 内的交易日列表及对应的公告披露窗口 [windowStart, windowEnd]。
// 第一个交易日 T0 吸收 (prev(T0), T0] 内的公告，因此 windowStart = prev(T0) + 1 天、windowEnd = 最后一个交易日。
func noticeWindow(start, end time.Time) (slots []tradingDaySlot, windowStart, windowEnd marketcalendar.CivilDate, err error) {
	cal, err := marketcalendar.Load("cn_stock")
	if err != nil {
		return nil, marketcalendar.CivilDate{}, marketcalendar.CivilDate{}, err
	}
	for _, day := range commonsrc.DayKeys(start, end) {
		cd, dateErr := marketcalendar.NewCivilDate(day.Year(), day.Month(), day.Day())
		if dateErr != nil {
			return nil, marketcalendar.CivilDate{}, marketcalendar.CivilDate{}, dateErr
		}
		status, statusErr := cal.Status(cd)
		if statusErr != nil {
			return nil, marketcalendar.CivilDate{}, marketcalendar.CivilDate{}, statusErr
		}
		if status == marketcalendar.TradingDay {
			slots = append(slots, tradingDaySlot{date: cd, barKey: day})
		}
	}
	if len(slots) == 0 {
		return nil, marketcalendar.CivilDate{}, marketcalendar.CivilDate{}, nil
	}
	prevDay, prevErr := cal.PrevTradingDay(slots[0].date)
	if prevErr != nil {
		if errors.Is(prevErr, marketcalendar.ErrNoPreviousTradingDay) {
			windowStart = slots[0].date
		} else {
			return nil, marketcalendar.CivilDate{}, marketcalendar.CivilDate{}, prevErr
		}
	} else {
		next := time.Date(prevDay.Year(), prevDay.Month(), prevDay.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1)
		windowStart, err = marketcalendar.NewCivilDate(next.Year(), next.Month(), next.Day())
		if err != nil {
			return nil, marketcalendar.CivilDate{}, marketcalendar.CivilDate{}, err
		}
	}
	windowEnd = slots[len(slots)-1].date
	return slots, windowStart, windowEnd, nil
}

// PrepareBatch 取这一批用的巨潮股票对照表（见 marketdata.BatchFieldSource）：全市场一份，一个批次只请求一次。
// 这一批没有沪深股票时不请求；取不到也只记在自己身上，由 FetchFields 决定怎么走（这个来源自己能回落到新浪备源）。
func (p *Provider) PrepareBatch(ctx context.Context, subjects []string) {
	if !commonsrc.AnyFieldSymbol(subjects) {
		// 对照表用不上。万一还是有股票问到这儿，按“没取到”走新浪备源，不能被当成“已加载但查无此股”而静默留空。
		p.orgErr = errBatchNotPrepared
		return
	}
	p.orgByCode, p.orgErr = p.downloadOrgIDs(ctx)
}

func (p *Provider) downloadOrgIDs(ctx context.Context) (map[string]string, error) {
	body, err := p.cninfoHTTP.Get(ctx, p.cninfoBaseURL+"/new/data/szse_stock.json")
	if err != nil {
		return nil, fmt.Errorf("拉取巨潮股票对照表：%w", err)
	}
	var payload struct {
		StockList []struct {
			Code  string `json:"code"`
			OrgID string `json:"orgId"`
		} `json:"stockList"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("%w: 解析巨潮股票对照表：%v", marketdata.ErrProtocol, err)
	}
	if len(payload.StockList) == 0 {
		return nil, fmt.Errorf("%w: 巨潮股票对照表为空", marketdata.ErrProtocol)
	}
	mapping := make(map[string]string, len(payload.StockList))
	for _, entry := range payload.StockList {
		code := strings.TrimSpace(entry.Code)
		orgID := strings.TrimSpace(entry.OrgID)
		if code != "" && orgID != "" {
			mapping[code] = orgID
		}
	}
	if len(mapping) == 0 {
		return nil, fmt.Errorf("%w: 巨潮股票对照表没有有效代码映射", marketdata.ErrProtocol)
	}
	return mapping, nil
}

func (p *Provider) fetchPrimary(ctx context.Context, symbol, code string, windowStart, windowEnd marketcalendar.CivilDate) ([]noticeItem, bool, error) {
	if p.orgErr != nil {
		return nil, false, p.orgErr
	}
	if p.orgByCode == nil {
		return nil, false, fmt.Errorf("批次开始时没有取到巨潮股票对照表")
	}
	orgID, ok := p.orgByCode[code]
	if !ok {
		return nil, false, nil
	}
	column := "szse"
	if strings.HasPrefix(symbol, "sh") {
		column = "sse"
	}
	seenIDs := make(map[string]struct{})
	var items []noticeItem
	for _, seg := range splitAnnualNoticeWindows(windowStart, windowEnd) {
		seDate := seg[0].String() + "~" + seg[1].String()
		for page := 1; page <= p.maxPages; page++ {
			form := url.Values{
				"pageNum":   {strconv.Itoa(page)},
				"pageSize":  {strconv.Itoa(defaultPageSize)},
				"column":    {column},
				"tabName":   {"fulltext"},
				"stock":     {code + "," + orgID},
				"seDate":    {seDate},
				"isHLtitle": {"false"},
			}
			body, reqErr := p.cninfoHTTP.PostForm(ctx, p.cninfoBaseURL+"/new/hisAnnouncement/query", form)
			if reqErr != nil {
				return nil, true, fmt.Errorf("查询巨潮公告 %s 第 %d 页：%w", seDate, page, reqErr)
			}
			resp, parseErr := parseCNINFOQueryResp(body)
			if parseErr != nil {
				return nil, true, fmt.Errorf("%w: 解析巨潮公告 %s 第 %d 页：%v", marketdata.ErrProtocol, seDate, page, parseErr)
			}
			if len(resp.Announcements) == 0 {
				if resp.HasMore {
					return nil, true, fmt.Errorf("%w: 巨潮公告 %s 第 %d 页返回空列表但 hasMore=true", marketdata.ErrProtocol, seDate, page)
				}
				if page == 1 && *resp.TotalAnnouncement > 0 {
					return nil, true, fmt.Errorf("%w: 巨潮公告 %s 第 1 页 totalAnnouncement=%d 但 announcements 为空", marketdata.ErrProtocol, seDate, *resp.TotalAnnouncement)
				}
				break
			}
			newCount := 0
			for _, ann := range resp.Announcements {
				if ann.AnnouncementID != "" {
					if _, dup := seenIDs[ann.AnnouncementID]; dup {
						continue
					}
					seenIDs[ann.AnnouncementID] = struct{}{}
				}
				newCount++
				if ann.AnnouncementTime <= 0 {
					return nil, true, fmt.Errorf("%w: 巨潮公告时间 %d 无效", marketdata.ErrProtocol, ann.AnnouncementTime)
				}
				t := time.UnixMilli(ann.AnnouncementTime).In(shanghaiLoc)
				date, dateErr := marketcalendar.NewCivilDate(t.Year(), t.Month(), t.Day())
				if dateErr != nil {
					return nil, true, fmt.Errorf("%w: 巨潮公告时间 %d 无效", marketdata.ErrProtocol, ann.AnnouncementTime)
				}
				if date.Before(windowStart) || date.After(windowEnd) {
					continue
				}
				items = append(items, noticeItem{date: date, title: cleanNoticeTitle(ann.AnnouncementTitle)})
			}
			if !resp.HasMore {
				break
			}
			if newCount == 0 {
				return nil, true, fmt.Errorf("%w: 巨潮公告 %s 第 %d 页翻页未推进（全部重复）", marketdata.ErrProtocol, seDate, page)
			}
			if page == p.maxPages {
				return nil, true, fmt.Errorf("%w: 巨潮公告 %s 翻页超过上限 %d 页", marketdata.ErrProtocol, seDate, p.maxPages)
			}
		}
	}
	return items, true, nil
}

// splitAnnualNoticeWindows 将跨多年的查询窗口按自然年拆成互不重叠的子区间，
// 避免 4～5 年历史补齐分块在高公告频率标的（如大行、券商）上触顶单次 50 页（1500 条）翻页上限及上游深翻页限制；
// 单日实时与同年区间保持单一窗口不变。
func splitAnnualNoticeWindows(start, end marketcalendar.CivilDate) [][2]marketcalendar.CivilDate {
	if start.After(end) {
		return nil
	}
	if start.Year() == end.Year() {
		return [][2]marketcalendar.CivilDate{{start, end}}
	}
	out := make([][2]marketcalendar.CivilDate, 0, end.Year()-start.Year()+1)
	for year := start.Year(); year <= end.Year(); year++ {
		segStart := start
		if year > start.Year() {
			segStart, _ = marketcalendar.NewCivilDate(year, time.January, 1)
		}
		segEnd := end
		if year < end.Year() {
			segEnd, _ = marketcalendar.NewCivilDate(year, time.December, 31)
		}
		out = append(out, [2]marketcalendar.CivilDate{segStart, segEnd})
	}
	return out
}

type cninfoAnnouncement struct {
	AnnouncementID    string `json:"announcementId"`
	AnnouncementTitle string `json:"announcementTitle"`
	AnnouncementTime  int64  `json:"announcementTime"`
}

type cninfoQueryResp struct {
	TotalAnnouncement *int                 `json:"totalAnnouncement"`
	HasMore           bool                 `json:"hasMore"`
	Announcements     []cninfoAnnouncement `json:"announcements"`
}

func parseCNINFOQueryResp(body []byte) (cninfoQueryResp, error) {
	var resp cninfoQueryResp
	if err := json.Unmarshal(body, &resp); err != nil {
		return cninfoQueryResp{}, err
	}
	if resp.TotalAnnouncement == nil {
		return cninfoQueryResp{}, fmt.Errorf("缺少 totalAnnouncement 字段")
	}
	if *resp.TotalAnnouncement < 0 {
		return cninfoQueryResp{}, fmt.Errorf("totalAnnouncement=%d 非法", *resp.TotalAnnouncement)
	}
	return resp, nil
}

func cleanNoticeTitle(raw string) string {
	stripped := htmlTagStripper.ReplaceAllString(raw, "")
	return strings.TrimSpace(html.UnescapeString(stripped))
}

func aggregateNotices(slots []tradingDaySlot, items []noticeItem, noticeGroups [][]string) map[time.Time]map[string]marketdata.FieldValue {
	groupCount := min(len(noticeGroups), 4)
	lowerGroups := make([][]string, groupCount)
	for g := 0; g < groupCount; g++ {
		for _, kw := range noticeGroups[g] {
			kw = strings.ToLower(strings.TrimSpace(kw))
			if kw != "" {
				lowerGroups[g] = append(lowerGroups[g], kw)
			}
		}
	}
	counts := make([][5]int64, len(slots))
	for _, item := range items {
		// slots 覆盖 [firstT, lastT] 全部连续交易日；找到首个满足 T >= item.date 的交易日，即对应 (prev(T), T]。
		idx := sort.Search(len(slots), func(i int) bool {
			return !slots[i].date.Before(item.date)
		})
		if idx >= len(slots) {
			continue
		}
		counts[idx][0]++
		if groupCount == 0 {
			continue
		}
		lowerTitle := strings.ToLower(item.title)
		for g := 0; g < groupCount; g++ {
			for _, kw := range lowerGroups[g] {
				if strings.Contains(lowerTitle, kw) {
					counts[idx][1+g]++
					break
				}
			}
		}
	}
	out := make(map[time.Time]map[string]marketdata.FieldValue, len(slots))
	for i, slot := range slots {
		out[slot.barKey] = map[string]marketdata.FieldValue{
			FieldNoticeCount: marketdata.IntField(counts[i][0]),
			FieldNoticeG1:    marketdata.IntField(counts[i][1]),
			FieldNoticeG2:    marketdata.IntField(counts[i][2]),
			FieldNoticeG3:    marketdata.IntField(counts[i][3]),
			FieldNoticeG4:    marketdata.IntField(counts[i][4]),
		}
	}
	return out
}
