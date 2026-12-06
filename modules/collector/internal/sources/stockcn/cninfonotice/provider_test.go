package cninfonotice

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/simplifiedchinese"
)

// shSubjects 是一批普通的沪深标的：PrepareBatch 据此判断这一批用不用得上本来源。
var shSubjects = []string{"600519.XSHG"}

func loadFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	return raw
}

func shanghaiMillis(t *testing.T, ymd string) int64 {
	t.Helper()
	parsed, err := time.ParseInLocation("2006-01-02", ymd, shanghaiLoc)
	require.NoError(t, err)
	return parsed.UnixMilli()
}

func encodeGB18030(t *testing.T, s string) []byte {
	t.Helper()
	out, err := simplifiedchinese.GB18030.NewEncoder().Bytes([]byte(s))
	require.NoError(t, err)
	return out
}

func TestFieldSpecsAndDescriptor(t *testing.T) {
	p := New(Config{})
	desc := p.Descriptor()
	require.Equal(t, "cninfo_notice", desc.ID)
	require.Equal(t, "notice_http", desc.SourceID)
	require.Equal(t, []string{"www.cninfo.com.cn", "vip.stock.finance.sina.com.cn"}, desc.Hosts)

	specs := p.FieldSpecs()
	require.Len(t, specs, 5)
	ids := make([]string, 0, len(specs))
	for _, spec := range specs {
		ids = append(ids, spec.ID)
		require.Equal(t, marketdata.GroupNotice, spec.Group)
		require.Equal(t, marketdata.FieldTypeInt, spec.Type)
		require.Equal(t, "zero", spec.Fill)
		require.Equal(t, []string{"1d"}, spec.Frequencies)
	}
	require.Equal(t, []string{FieldNoticeCount, FieldNoticeG1, FieldNoticeG2, FieldNoticeG3, FieldNoticeG4}, ids)
}

func TestFetchPrimaryRecordedSampleWeekendAndGroups(t *testing.T) {
	stockList := loadFixture(t, "cninfo_szse_stock.json")
	page1 := loadFixture(t, "cninfo_600519_p1.json")

	var stockListHits, queryHits atomic.Int32
	var gotColumn, gotStock, gotSeDate string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/new/data/szse_stock.json":
			stockListHits.Add(1)
			_, _ = w.Write(stockList)
		case "/new/hisAnnouncement/query":
			queryHits.Add(1)
			require.NoError(t, r.ParseForm())
			gotColumn = r.FormValue("column")
			gotStock = r.FormValue("stock")
			gotSeDate = r.FormValue("seDate")
			// 实采样例里 600519 有 hasMore=true，这里单日窗口只返回前 2 条（2026-11-28 周六披露）测试周末归属。
			var full map[string]any
			require.NoError(t, json.Unmarshal(page1, &full))
			full["hasMore"] = false
			raw, _ := json.Marshal(full)
			_, _ = w.Write(raw)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(Config{CNINFOBaseURL: srv.URL, SinaBaseURL: srv.URL})
	p.PrepareBatch(context.Background(), shSubjects) // 对照表由管线在批次开始时取一次
	// 2026-11-30 为周一，前一交易日为 2026-11-27（周五）；窗口应为 2026-11-28~2026-11-30，吸收周六 11-28 的两条公告。
	mon := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	tue := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	// 1. 不带关键词时：notice_count=2，notice_g1~g4 全为 0。
	gotNoKw, err := p.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "600519.XSHG",
		Frequency: "1d",
		Start:     mon,
		End:       tue,
	})
	require.NoError(t, err)
	require.Equal(t, "sse", gotColumn)
	require.Equal(t, "600519,gssh0600519", gotStock)
	require.Equal(t, "2026-11-28~2026-11-30", gotSeDate)
	require.Equal(t, int64(2), gotNoKw[mon][FieldNoticeCount].Int)
	require.Equal(t, int64(0), gotNoKw[mon][FieldNoticeG1].Int)
	require.Equal(t, int64(0), gotNoKw[mon][FieldNoticeG2].Int)

	// 2. 带两组关键词：标题“第五届董事会...决议公告”同时命中 g1 与 g2，两条中“利润分配”仅命中 g2。
	gotKw, err := p.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID:    "600519.XSHG",
		Frequency:    "1d",
		Start:        mon,
		End:          tue,
		NoticeGroups: [][]string{{"董事会", "决议"}, {"公告", "利润分配"}},
	})
	require.NoError(t, err)
	require.Equal(t, int64(2), gotKw[mon][FieldNoticeCount].Int)
	// 第一条同时含“董事会”和“决议”，同组只计一次 → g1=1；两条均含“公告”/“利润分配” → g2=2。
	require.Equal(t, int64(1), gotKw[mon][FieldNoticeG1].Int)
	require.Equal(t, int64(2), gotKw[mon][FieldNoticeG2].Int)
	require.Equal(t, int64(0), gotKw[mon][FieldNoticeG3].Int)
	require.Equal(t, int64(0), gotKw[mon][FieldNoticeG4].Int)

	// 3. 同一实例内对另一只非规则 orgId 股票（300750 -> GD165627）查表，不重复拉取 szse_stock.json。
	_, err = p.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "300750.XSHE",
		Frequency: "1d",
		Start:     mon,
		End:       tue,
	})
	require.NoError(t, err)
	require.Equal(t, "szse", gotColumn)
	require.Equal(t, "300750,GD165627", gotStock)
	require.Equal(t, int32(1), stockListHits.Load(), "szse_stock.json 同一实例只拉一次")
	require.Equal(t, int32(3), queryHits.Load())

	// 4. 对照表里查不到的股票按“来源没有这只股票”返回 nil, nil，不触发查询也不回落新浪。
	unknown, err := p.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "301999.XSHE",
		Frequency: "1d",
		Start:     mon,
		End:       tue,
	})
	require.NoError(t, err)
	require.Nil(t, unknown)
	require.Equal(t, int32(3), queryHits.Load())
}

func TestHolidayRolloverAndPaginationAndOverlap(t *testing.T) {
	stockList := loadFixture(t, "cninfo_szse_stock.json")
	var gotPages []string
	var gotSeDate string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/new/data/szse_stock.json":
			_, _ = w.Write(stockList)
		case "/new/hisAnnouncement/query":
			require.NoError(t, r.ParseForm())
			page := r.FormValue("pageNum")
			gotPages = append(gotPages, page)
			gotSeDate = r.FormValue("seDate")
			switch page {
			case "1":
				total := 4
				resp := map[string]any{
					"totalAnnouncement": total,
					"hasMore":           true,
					"announcements": []map[string]any{
						// 国庆假期内（10-03、10-07）应归到节后首个交易日 2026-10-08；10-08 当日也归到 10-08。
						{"announcementId": "a1", "announcementTitle": "关于涉嫌违规立案调查与退市风险警示公告", "announcementTime": shanghaiMillis(t, "2026-10-03")},
						{"announcementId": "a2", "announcementTitle": "股份回购进展公告", "announcementTime": shanghaiMillis(t, "2026-10-07")},
					},
				}
				_ = json.NewEncoder(w).Encode(resp)
			case "2":
				total := 4
				resp := map[string]any{
					"totalAnnouncement": total,
					"hasMore":           false,
					"announcements": []map[string]any{
						// 重复 announcementId a2 应去重；09-30 归入 09-30，不漏入 10-08。
						{"announcementId": "a2", "announcementTitle": "股份回购进展公告", "announcementTime": shanghaiMillis(t, "2026-10-07")},
						{"announcementId": "a3", "announcementTitle": "节前业绩预告", "announcementTime": shanghaiMillis(t, "2026-09-30")},
						{"announcementId": "a4", "announcementTitle": "节后首日增持计划", "announcementTime": shanghaiMillis(t, "2026-10-08")},
					},
				}
				_ = json.NewEncoder(w).Encode(resp)
			}
		}
	}))
	defer srv.Close()

	p := New(Config{CNINFOBaseURL: srv.URL, SinaBaseURL: srv.URL})
	p.PrepareBatch(context.Background(), shSubjects) // 对照表由管线在批次开始时取一次
	// 2026-09-30（节前最后交易日）到 2026-10-08（节后首交易日；2026 国庆 10-01~10-07 休市）。
	sep30 := time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)
	oct08 := time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC)
	got, err := p.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID:    "600519.XSHG",
		Frequency:    "1d",
		Start:        sep30,
		End:          time.Date(2026, 10, 9, 0, 0, 0, 0, time.UTC),
		NoticeGroups: [][]string{{"立案", "违规"}, {"退市"}, {"回购", "增持"}, {"业绩"}},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"1", "2"}, gotPages)
	require.Equal(t, "2026-09-30~2026-10-08", gotSeDate)
	require.Len(t, got, 2)

	// 09-30：只有 a3（业绩预告）
	require.Equal(t, int64(1), got[sep30][FieldNoticeCount].Int)
	require.Equal(t, int64(0), got[sep30][FieldNoticeG1].Int)
	require.Equal(t, int64(0), got[sep30][FieldNoticeG2].Int)
	require.Equal(t, int64(0), got[sep30][FieldNoticeG3].Int)
	require.Equal(t, int64(1), got[sep30][FieldNoticeG4].Int)

	// 10-08：a1（同时命中 g1 与 g2，且 g1 内立案+违规两词只计 1 次）、a2（回购→g3，去重后只计 1 次）、a4（增持→g3）
	require.Equal(t, int64(3), got[oct08][FieldNoticeCount].Int)
	require.Equal(t, int64(1), got[oct08][FieldNoticeG1].Int)
	require.Equal(t, int64(1), got[oct08][FieldNoticeG2].Int)
	require.Equal(t, int64(2), got[oct08][FieldNoticeG3].Int)
	require.Equal(t, int64(0), got[oct08][FieldNoticeG4].Int)
}

func TestSinaFallbackRecordedAndCapitalPagePagination(t *testing.T) {
	sinaPage1 := loadFixture(t, "sina_bulletin_600519.html")
	sinaPage2 := encodeGB18030(t, `<html><body>
<div class="datelist"><ul>
2026-05-20&nbsp;<a target='_blank' href='/corp/view/vCB_AllBulletinDetail.php?stockid=600519&id=10001'>贵州茅台：关于股份回购实施进展公告</a><br>
2026-05-15&nbsp;<a target='_blank' href='/corp/view/vCB_AllBulletinDetail.php?stockid=600519&id=10002'>贵州茅台：年度股东大会决议公告</a><br>
</ul></div>
<div>第2页</div>
</body></html>`)

	var sinaURLs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/new/data/szse_stock.json":
			// 模拟巨潮主源故障，触发回落新浪。
			w.WriteHeader(http.StatusInternalServerError)
		case r.URL.Path == "/corp/go.php/vCB_AllBulletin/stockid/600519.phtml":
			sinaURLs = append(sinaURLs, r.URL.RequestURI())
			// 确认翻页参数是大写 Page=2（不能是小写 page=2）。
			if r.URL.Query().Get("Page") == "2" {
				_, _ = w.Write(sinaPage2)
				return
			}
			_, _ = w.Write(sinaPage1)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(Config{CNINFOBaseURL: srv.URL, SinaBaseURL: srv.URL})
	p.PrepareBatch(context.Background(), shSubjects) // 对照表由管线在批次开始时取一次
	// 查 2026-05-20 到 2026-12-01，确保第一页（最早 2026-05-22）翻到第二页（Page=2，含 2026-05-20 与更早的 2026-05-15 后停止）。
	got, err := p.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID:    "600519.XSHG",
		Frequency:    "1d",
		Start:        time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC),
		End:          time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		NoticeGroups: [][]string{{"利润分配"}, {"回购"}},
	})
	require.NoError(t, err)
	require.Equal(t, []string{
		"/corp/go.php/vCB_AllBulletin/stockid/600519.phtml",
		"/corp/go.php/vCB_AllBulletin/stockid/600519.phtml?Page=2",
	}, sinaURLs)

	// 第 1 页 2026-11-28 周六两条公告归入周一 2026-11-30，其中 1 条命中“利润分配”。
	mon := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	require.Equal(t, int64(2), got[mon][FieldNoticeCount].Int)
	require.Equal(t, int64(1), got[mon][FieldNoticeG1].Int)
	require.Equal(t, int64(0), got[mon][FieldNoticeG2].Int)

	// 第 2 页 2026-05-20 命中“回购”。
	may20 := time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC)
	require.Equal(t, int64(1), got[may20][FieldNoticeCount].Int)
	require.Equal(t, int64(1), got[may20][FieldNoticeG2].Int)
}

func TestPaginationCapTruncationAndCancelIsolation(t *testing.T) {
	stockList := loadFixture(t, "cninfo_szse_stock.json")
	t.Run("CNINFO 超过翻页上限且主备同败报错", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/new/data/szse_stock.json":
				_, _ = w.Write(stockList)
			case "/new/hisAnnouncement/query":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"totalAnnouncement": 999,
					"hasMore":           true,
					"announcements": []map[string]any{
						{"announcementId": r.FormValue("pageNum"), "announcementTitle": "公告", "announcementTime": shanghaiMillis(t, "2026-11-30")},
					},
				})
			default:
				// 新浪备源返回被截断的 HTML（缺少 </html>）。
				_, _ = w.Write(encodeGB18030(t, `<html><body><div class="datelist"><ul>2026-11-30&nbsp;<a href='/x'>标题</a></ul></div>`))
			}
		}))
		defer srv.Close()

		p := New(Config{CNINFOBaseURL: srv.URL, SinaBaseURL: srv.URL, MaxPages: 2})
		p.PrepareBatch(context.Background(), shSubjects) // 对照表由管线在批次开始时取一次
		_, err := p.FetchFields(context.Background(), marketdata.FieldRequest{
			SubjectID: "600519.XSHG",
			Start:     time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
			End:       time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		})
		require.ErrorIs(t, err, marketdata.ErrProtocol)
	})

	t.Run("单标的 ctx 取消不影响这一批其他标的", func(t *testing.T) {
		var listHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/new/data/szse_stock.json":
				listHits.Add(1)
				_, _ = w.Write(stockList)
			case "/new/hisAnnouncement/query":
				_, _ = w.Write([]byte(`{"totalAnnouncement":0,"hasMore":false,"announcements":null}`))
			}
		}))
		defer srv.Close()

		p := New(Config{CNINFOBaseURL: srv.URL, SinaBaseURL: srv.URL})
		p.PrepareBatch(context.Background(), shSubjects)
		cancelledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := p.FetchFields(cancelledCtx, marketdata.FieldRequest{
			SubjectID: "600519.XSHG",
			Start:     time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
			End:       time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		})
		require.Error(t, err)

		// 下一个正常标的仍读批次开始时取好的对照表，成功返回 0 计数行（不重新请求对照表）。
		got, err := p.FetchFields(context.Background(), marketdata.FieldRequest{
			SubjectID: "600519.XSHG",
			Start:     time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
			End:       time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		})
		require.NoError(t, err)
		require.Equal(t, int32(1), listHits.Load())
		require.Equal(t, int64(0), got[time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)][FieldNoticeCount].Int)
	})

	t.Run("北交所与纯休市区间零请求返回空", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()
		p := New(Config{CNINFOBaseURL: srv.URL, SinaBaseURL: srv.URL})

		got, err := p.FetchFields(context.Background(), marketdata.FieldRequest{
			SubjectID: "920002.XBSE",
			Start:     time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
			End:       time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		})
		require.NoError(t, err)
		require.Nil(t, got)

		// 2026-11-28~11-29 周末非交易日。
		got, err = p.FetchFields(context.Background(), marketdata.FieldRequest{
			SubjectID: "600519.XSHG",
			Start:     time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC),
			End:       time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC),
		})
		require.NoError(t, err)
		require.Nil(t, got)
		require.Equal(t, int32(0), hits.Load())
	})

	t.Run("对照表成功但查询接口 500 时回落新浪", func(t *testing.T) {
		sinaPage := encodeGB18030(t, `<html><body><div class="datelist"><ul>
2026-11-30&nbsp;<a href='/a'>贵州茅台：利润分配公告</a><br>
2026-11-26&nbsp;<a href='/b'>旧公告</a><br>
</ul></div></body></html>`)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/new/data/szse_stock.json":
				_, _ = w.Write(stockList)
			case "/new/hisAnnouncement/query":
				w.WriteHeader(http.StatusInternalServerError)
			case "/corp/go.php/vCB_AllBulletin/stockid/600519.phtml":
				_, _ = w.Write(sinaPage)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		p := New(Config{CNINFOBaseURL: srv.URL, SinaBaseURL: srv.URL})
		p.PrepareBatch(context.Background(), shSubjects) // 对照表由管线在批次开始时取一次
		mon := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
		got, err := p.FetchFields(context.Background(), marketdata.FieldRequest{
			SubjectID:    "600519.XSHG",
			Start:        mon,
			End:          time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
			NoticeGroups: [][]string{{"利润分配"}},
		})
		require.NoError(t, err)
		require.Equal(t, int64(1), got[mon][FieldNoticeCount].Int)
		require.Equal(t, int64(1), got[mon][FieldNoticeG1].Int)
	})

	t.Run("巨潮异常响应与新浪停滞/截断/改版/超页上限均报 ErrProtocol", func(t *testing.T) {
		mon := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
		tue := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

		// 1. 巨潮返回 announcementTime=0、hasMore=true 空页、total>0 空页；新浪同步返回 500 检验主源报 ErrProtocol。
		for name, cnResp := range map[string]string{
			"zero_time":      `{"totalAnnouncement":1,"hasMore":false,"announcements":[{"announcementId":"1","announcementTitle":"公告","announcementTime":0}]}`,
			"hasmore_empty":  `{"totalAnnouncement":10,"hasMore":true,"announcements":[]}`,
			"total_gt0_zero": `{"totalAnnouncement":5,"hasMore":false,"announcements":[]}`,
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/new/data/szse_stock.json":
					_, _ = w.Write(stockList)
				case "/new/hisAnnouncement/query":
					_, _ = w.Write([]byte(cnResp))
				default:
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			p := New(Config{CNINFOBaseURL: srv.URL, SinaBaseURL: srv.URL})
			p.PrepareBatch(context.Background(), shSubjects) // 对照表由管线在批次开始时取一次
			_, err := p.FetchFields(context.Background(), marketdata.FieldRequest{SubjectID: "600519.XSHG", Start: mon, End: tue})
			srv.Close()
			require.ErrorIs(t, err, marketdata.ErrProtocol, name)
		}

		// 2. 新浪备源：div.datelist 未闭合、含 <a> 但改版未匹配、第 2 页重复停滞、超过 MaxPages 均报 ErrProtocol。
		sinaCases := map[string]http.HandlerFunc{
			"unclosed_datelist": func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(encodeGB18030(t, `<html><body><div class="datelist"><ul>2026-11-30&nbsp;<a href='/a'>公告</a></ul></body></html>`))
			},
			"layout_changed": func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(encodeGB18030(t, `<html><body><div class="datelist"><ul><a href='/a'>无日期链接</a></ul></div></body></html>`))
			},
			"page2_stagnant": func(w http.ResponseWriter, _ *http.Request) {
				// 无论 Page=1 还是 Page=2 都返回同一条 11-30，且声明有下一页，未覆盖到 11-28。
				_, _ = w.Write(encodeGB18030(t, `<html><body><div class="datelist"><ul>2026-11-30&nbsp;<a href='/same'>同页重复</a></ul></div><a href='?Page=2'>下一页</a></body></html>`))
			},
			"exceeds_max_pages": func(w http.ResponseWriter, r *http.Request) {
				pg := r.URL.Query().Get("Page")
				if pg == "" {
					pg = "1"
				}
				_, _ = w.Write(encodeGB18030(t, `<html><body><div class="datelist"><ul>2026-11-30&nbsp;<a href='/p`+pg+`'>公告`+pg+`</a></ul></div><a href='?Page=99'>下一页</a></body></html>`))
			},
		}
		for name, handler := range sinaCases {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/new/data/szse_stock.json" {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				handler(w, r)
			}))
			p := New(Config{CNINFOBaseURL: srv.URL, SinaBaseURL: srv.URL, MaxPages: 2})
			p.PrepareBatch(context.Background(), shSubjects) // 对照表由管线在批次开始时取一次
			_, err := p.FetchFields(context.Background(), marketdata.FieldRequest{SubjectID: "600519.XSHG", Start: mon, End: tue})
			srv.Close()
			require.ErrorIs(t, err, marketdata.ErrProtocol, name)
		}
	})
}

// 回归对抗审查 M2：跨多年历史补齐分块（如 4.1 年）按自然年拆分 seDate 顺序拉取并合并去重，
// 每自然年独立适用 maxPages，使高公告频率标的在长区间补历史时不再触顶总翻页上限。
func TestPrimarySplitsMultiYearBackfillIntoAnnualWindows(t *testing.T) {
	stockList := loadFixture(t, "cninfo_szse_stock.json")
	var seenRanges []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/new/data/szse_stock.json":
			_, _ = w.Write(stockList)
		case "/new/hisAnnouncement/query":
			seDate := r.FormValue("seDate")
			pageNum := r.FormValue("pageNum")
			if pageNum == "1" {
				seenRanges = append(seenRanges, seDate)
			}
			// 模拟每自然年各有 2 页（总计 6 页 > MaxPages=2），若不按年拆窗必触顶失败。
			year := seDate[:4]
			dayStr := year + "-06-15"
			if year == "2024" {
				dayStr = "2024-06-14" // 周五交易日
			} else if year == "2025" {
				dayStr = "2025-06-16" // 周一交易日
			} else {
				dayStr = "2026-06-15" // 周一交易日
			}
			hasMore := pageNum == "1"
			_ = json.NewEncoder(w).Encode(map[string]any{
				"totalAnnouncement": 2,
				"hasMore":           hasMore,
				"announcements": []map[string]any{
					{
						"announcementId":    year + "-p" + pageNum,
						"announcementTitle": "关于利润分配的公告-" + year + "-" + pageNum,
						"announcementTime":  shanghaiMillis(t, dayStr),
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(Config{CNINFOBaseURL: srv.URL, SinaBaseURL: srv.URL, MaxPages: 2})
	p.PrepareBatch(context.Background(), shSubjects) // 对照表由管线在批次开始时取一次
	got, err := p.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID:    "600519.XSHG",
		Frequency:    "1d",
		Start:        time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC),
		End:          time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC),
		NoticeGroups: [][]string{{"利润分配"}},
	})
	require.NoError(t, err)
	require.Equal(t, []string{
		"2024-03-01~2024-12-31",
		"2025-01-01~2025-12-31",
		"2026-01-01~2026-06-30",
	}, seenRanges)
	for _, day := range []time.Time{
		time.Date(2024, 6, 14, 0, 0, 0, 0, time.UTC),
		time.Date(2025, 6, 16, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC),
	} {
		require.Equal(t, int64(2), got[day][FieldNoticeCount].Int, day)
		require.Equal(t, int64(2), got[day][FieldNoticeG1].Int, day)
	}
}

// 巨潮查询接口整体失败时：连续失败到熔断阈值后，这一批后面的股票不再试主源、直接走新浪，
// 避免每只都先等满超时、实时批次只能走完一半。
// 两种失败都要算：HTTP 层失败（502），以及 200 但响应体不是能解的内容（熔断按整条主源腿的结果记，不只看状态码）。
func TestPrimaryIsSkippedAfterConsecutiveFailures(t *testing.T) {
	stockList := loadFixture(t, "cninfo_szse_stock.json")
	sinaPage := loadFixture(t, "sina_bulletin_600519.html")
	for name, respond := range map[string]http.HandlerFunc{
		"查询接口 502":   func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) },
		"200 但内容解不了": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("{bad")) },
	} {
		t.Run(name, func(t *testing.T) {
			var queries atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/new/data/szse_stock.json":
					_, _ = w.Write(stockList)
				case "/new/hisAnnouncement/query":
					queries.Add(1)
					respond(w, r)
				case "/corp/go.php/vCB_AllBulletin/stockid/600519.phtml":
					_, _ = w.Write(sinaPage)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			p := New(Config{CNINFOBaseURL: srv.URL, SinaBaseURL: srv.URL})
			fetch := func() {
				t.Helper()
				got, err := p.FetchFields(context.Background(), marketdata.FieldRequest{
					SubjectID: "600519.XSHG", Frequency: "1d",
					Start: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
				})
				require.NoError(t, err, "主源失败时由新浪备源取到")
				require.Positive(t, got[time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)][FieldNoticeCount].Int, "备源的公告数照常写出")
			}
			p.PrepareBatch(context.Background(), shSubjects)
			// 熔断阈值取并发名额（没配限速时是来源默认的 4）。
			for range 4 {
				fetch()
			}
			require.Positive(t, queries.Load())
			before := queries.Load()
			fetch()
			fetch()
			require.Equal(t, before, queries.Load(), "连续失败到上限后不再请求巨潮查询接口")
		})
	}
}

// 整批都是北交所：不下载约 0.6 MB 的巨潮股票对照表（补采是一块一只标的，否则每块都白下一次）。
// 万一还是有沪深股票问到这儿，照“没取到对照表”走新浪备源，不能当成“对照表里查不到”静默留空。
func TestPrepareBatchSkipsMappingWhenNoShenzhenShanghaiSubject(t *testing.T) {
	sinaPage := loadFixture(t, "sina_bulletin_600519.html")
	var mappings, queries, sinaPages atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/new/data/szse_stock.json":
			mappings.Add(1)
			_, _ = w.Write(loadFixture(t, "cninfo_szse_stock.json"))
		case "/new/hisAnnouncement/query":
			queries.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		case "/corp/go.php/vCB_AllBulletin/stockid/600519.phtml":
			sinaPages.Add(1)
			_, _ = w.Write(sinaPage)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := New(Config{CNINFOBaseURL: srv.URL, SinaBaseURL: srv.URL})
	p.PrepareBatch(context.Background(), []string{"830799.XBSE", "920992.XBSE"})
	require.Equal(t, int32(0), mappings.Load(), "整批没有沪深股票就不该下载对照表")

	// 北交所标的本来就没有这些字段：留空、不报错、不请求。
	got, err := p.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "830799.XBSE", Frequency: "1d",
		Start: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	require.Nil(t, got)
	require.Equal(t, int32(0), mappings.Load()+queries.Load()+sinaPages.Load())

	// 掺进来的沪深股票：没有对照表就直接走新浪备源，公告数照常写出。
	got, err = p.FetchFields(context.Background(), marketdata.FieldRequest{
		SubjectID: "600519.XSHG", Frequency: "1d",
		Start: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), End: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err)
	require.Positive(t, got[time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)][FieldNoticeCount].Int, "备源的公告数照常写出")
	require.Equal(t, int32(0), mappings.Load(), "补取对照表也不该发生")
	require.Equal(t, int32(0), queries.Load(), "没有对照表就不该去问巨潮查询接口")
	require.Equal(t, int32(1), sinaPages.Load())
}
