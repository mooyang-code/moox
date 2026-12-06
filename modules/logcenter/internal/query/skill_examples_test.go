package query

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
)

// skill 参考 skills/moox/references/logs-query.md 里的 LogsQL 示例逐条在样本上执行（第二期执行计划 C.2）：
//   - logsql 代码块里的每一行、命令（logs query|hits|facets|tail '…'）里的 LogsQL：不报错且有结果（统计表至少一行、有非零的值）；
//   - 第 2 节速查表里的每个写法：不报错（时间写法等在样本上不一定有结果）。
// 样本覆盖参考里提到的组件、关键事件、字段与云函数的每种 log_type。

const skillDocPath = "../../../../skills/moox/references/logs-query.md"

const (
	skillTrace = "5f3a9c1e2b7d4a60"
	skillChunk = "bf|task_kline_5m|ds_kline_5m|5m|BTC-USDT|1796428800"
)

// skillPlaceholders 是示例里的占位符与样本里的取值。
var skillPlaceholders = map[string]string{"<追踪号>": skillTrace, "<块ID>": skillChunk, "<空间>": "crypto"}

// skillRows 生成样本：testNow 之前 50 分钟内（最后一段是最近 5 分钟），各流交替写入。
func skillRows() []storage.Row {
	var rows []storage.Row
	seqs := map[string]uint64{}
	at := testNow - 50*60_000
	add := func(stream, level, caller, event, trace, msg string, kv ...string) {
		seqs[stream]++
		r := storage.Row{Stream: stream, Boot: "boot-" + stream, Seq: seqs[stream], Time: at, Level: level, Caller: caller, Event: event, TraceID: trace, Msg: msg}
		for i := 0; i+1 < len(kv); i += 2 {
			if kv[i+1] != "" {
				r.Fields = append(r.Fields, storage.Field{Key: kv[i], Value: kv[i+1]})
			}
		}
		rows = append(rows, r)
	}
	tick := func(ms int64) { at += ms }

	// 常驻组件：启动、暂停事件，错误与告警，一次请求经过 admin → strategy → trade 的追踪号
	for _, s := range []string{"storage-view@storage", "trade@trading", "strategy@control", "admin@control", "collector@control"} {
		component, _, _ := strings.Cut(s, "@")
		add(s, "info", "logsink/logsink.go:265", "process_started", "", component+" 启动（版本 v0.0.7，启动号 boot-"+s+"）", "version", "v0.0.7")
		tick(1000)
	}
	add("strategy@control", "info", "lifecycle/command.go:52", "lifecycle_pause", "", `lifecycle_pause module=strategy kind=manual by=moox-cli reason="维护"`)
	tick(1000)
	add("collector@control", "info", "fetchplan/plan_advance.go:355", "collector_subject_change", "", "ds_kline_5m 5m：新增 3 个、移除 1 个标的，将于 2026-12-06 09:00 生效",
		"space_id", "crypto", "plan_id", "1024", "dataset_id", "ds_kline_5m", "frequency", "5m", "action", "append",
		"added", "3", "removed", "1", "added_subjects", "APT-USDT,ARB-USDT,SUI-USDT", "removed_subjects", "LUNA-USDT",
		"count", "501", "effective_period", "2026-12-06T09:00:00Z")
	add("collector@control", "info", "rpc/subject_exclusion.go:53", "collector_subject_change", "", "采集名单排除 2 个标的（永续）：公告下架",
		"space_id", "crypto", "action", "exclude", "market_type", "swap", "subjects", "BTC-USDT,ETH-USDT",
		"requested", "2", "reason", "公告下架", "operator", "moox-cli", "expires_at", "2026-12-09T00:00:00Z")
	add("collector@control", "info", "fetchplan/plan_advance.go:377", "collector_fetch_plan_applied", "", "采集计划 1024 已生效（空间 crypto）",
		"space_id", "crypto", "plan_id", "1024")
	add("admin@control", "info", "auth/service.go:120", "admin_login", "", "用户 admin 登录（来自 192.168.0.2）",
		"username", "admin", "ip", "192.168.0.2", "user_agent", "Mozilla/5.0")
	tick(1000)
	for i := range 20 {
		add("storage-view@storage", "info", "view/follow_apply.go:308", "", "", fmt.Sprintf("跟随应用行变更 view=v%d rows=%d", i%3, 100+i))
		add("storage-view@storage", "error", fmt.Sprintf("view/scan.go:%d", 40+i%2), "", "", fmt.Sprintf("关注项扫描失败 view=v%d：读取索引超时", i%3))
		add("trade@trading", "error", "trade/order.go:88", "", "", "下单被拒：余额不足 account=paper-swap")
		add("trade@trading", "warn", "trade/sync.go:120", "", "", "同步持仓 Timeout，下一轮重试", "event_id", fmt.Sprintf("msg-%d", i))
		add("collector@control", "warn", "klinecheck/scan.go:77", "", "", "fetch timeout from upstream")
		add("admin@control", "info", "console/console.go:90", "", "", "fetch ok")
		tick(60_000)
	}
	add("admin@control", "info", "console/console.go:120", "", skillTrace, "收到请求 POST /api/strategy/instance/enable")
	add("strategy@control", "warn", "trigger/handler.go:811", "", skillTrace, "策略求值偏慢，写结果", "result_id", "r-1")
	add("trade@trading", "error", "target/receive.go:64", "", skillTrace, "接收交易目标被拒绝：组合已暂停", "event_id", "msg-target-1")
	tick(60_000)

	// 补采一块：Collector 与云函数用块 ID 作追踪号
	add("collector@control", "info", "klinecheck/backfill.go:914", "", skillChunk, "补采分块开始")
	add("scf-collector@crypto", "info", "", "", skillChunk, "取数批次 ds_kline_5m 5m：1 项，失败 1 项，取数 2300ms",
		"log_type", "market_fetch_batch", "function", "moox-crypto-plan-1", "batch_kind", "backfill", "dataset_id", "ds_kline_5m", "frequency", "5m",
		"planned", "1", "failed", "1", "fetch_ms", "2300", "window_left_ms", "5000", "fail_total", "2")
	add("scf-collector@crypto", "warn", "", "", skillChunk, "取数失败 BTC-USDT（http_429，尝试 2 次）：429 Too Many Requests",
		"log_type", "market_fetch_item_failure", "function", "moox-crypto-plan-1", "batch_kind", "backfill", "dataset_id", "ds_kline_5m", "frequency", "5m",
		"subject_id", "BTC-USDT", "symbol", "BTCUSDT", "provider", "binance", "outcome", "http_429", "error_type", "http_429", "error", "429 Too Many Requests", "attempts", "2")
	add("collector@control", "warn", "klinecheck/backfill.go:960", "", skillChunk, "补采分块失败，稍后重试")
	tick(60_000)

	// 云函数：两个空间的冷启动、批次摘要、失败项、偏慢单项、提交，以及没有 log_type 的 Warn 程序日志
	for _, space := range []string{"crypto", "cn_a_share"} {
		stream := "scf-collector@" + space
		fn := "moox-" + space + "-plan-1"
		add(stream, "info", "", "", "req-cold-"+space, "云函数实例冷启动（函数 "+fn+"，版本 v0.0.7，代码包 pkg-1）",
			"log_type", "cold_start", "function", fn, "region", "ap-guangzhou", "version", "v0.0.7", "code_package_id", "pkg-1", "num_cpu", "1")
		for i := range 12 {
			req := fmt.Sprintf("req-%s-%d", space, i)
			common := []string{"function", fn, "batch_kind", "realtime", "dataset_id", "ds_kline_1m", "frequency", "1m"}
			failed, fail := "0", ""
			if i%4 == 0 {
				failed, fail = "2", "timeout=2,in_connect=2,p50_ms=900,max_ms=3000"
				add(stream, "warn", "", "", req, "取数失败 ETH-USDT（network_error，尝试 3 次）：dial tcp: i/o timeout", append([]string{
					"log_type", "market_fetch_item_failure", "subject_id", "ETH-USDT", "symbol", "ETHUSDT", "provider", "okx", "outcome", "network_error",
					"error_type", "network_error", "error", "dial tcp: i/o timeout", "attempts", "3", "fetch_ms", "3100",
					"window_start", "2026-12-05T09:00:00Z", "window_end", "2026-12-05T09:01:00Z"}, common...)...)
				add(stream, "warn", "", "", req, "取数失败 SOL-USDT（invalid_request，尝试 1 次）：provider symbol is required", append([]string{
					"log_type", "market_fetch_item_failure", "subject_id", "SOL-USDT", "provider", "okx", "outcome", "invalid_request",
					"error_type", "invalid_request", "error", "provider symbol is required", "attempts", "1"}, common...)...)
			}
			add(stream, "info", "", "", req, "取数偏慢 BTC-USDT：4200ms，尝试 2 次，HTTP 请求 2 次", append([]string{
				"log_type", "market_fetch_item_slow", "subject_id", "BTC-USDT", "symbol", "BTCUSDT", "provider", "binance",
				"endpoint", "api.binance.com", "remote_addr", "13.1.1.1", "outcome", "success", "http_status", "200", "attempts", "2",
				"http_requests", "2", "conn_new", "2", "conn_reused", "0", "fetch_ms", strconv.Itoa(1200 + i*300), "queue_ms", "3",
				"dns_ms", "12", "connect_ms", "80", "tls_ms", "95", "ttfb_ms", strconv.Itoa(300 + i*50),
				"attempt_trace", "api.binance.com:ttfb:timeout:3000:new|dns=12,c=80,t=95,w=1;api.binance.com:done:200:1200:new|f=300",
				"since_close_start_ms", "1500"}, common...)...)
			add(stream, "info", "", "", req, fmt.Sprintf("取数批次 ds_kline_1m 1m：30 项，失败 %s 项，取数 %dms", failed, 1800+i*100), append([]string{
				"log_type", "market_fetch_batch", "planned", "30", "failed", failed, "fetch_ms", strconv.Itoa(1800 + i*100), "window_left_ms", "20000",
				"since_close_start_ms", "1500", "since_close_fetch_end_ms", strconv.Itoa(3300 + i*120),
				"item_p50_ms", "400", "item_p90_ms", "1500", "item_max_ms", "4200", "queue_max_ms", "3", "connect_p90_ms", "80", "tls_p90_ms", "95",
				"ttfb_p50_ms", "300", "ttfb_p90_ms", "900", "timer_late_ms", "20", "entry_to_start_ms", "1400", "sched_lag_max_ms", "4",
				"used_weight", "120", "fail_total", failed, "phase_max", "dns=12,connect=80,tls=95,ttfb=300", "fail", fail,
				"http", "requests=32,attempts=32,retried=2,conn_new=4,conn_reused=28", "runtime", fmt.Sprintf("proc_age_ms=%d,invocation_seq=%d,goroutines_max=40", i*60_000, i+1),
			}, common...)...)
			level, msg, commitErr := "info", "写入 30 行（1 个数据集），用时 150ms", ""
			if i == 5 {
				level, commitErr = "warn", "storage unavailable"
				msg += "，出错：" + commitErr
			}
			add(stream, level, "", "", req, msg, append([]string{
				"log_type", "market_fetch_commit", "rows", "30", "datasets", "1", "commit_ms", strconv.Itoa(150 + i*10),
				"since_close_done_ms", strconv.Itoa(3500 + i*120), "error", commitErr}, common...)...)
			tick(30_000)
		}
		add(stream, "warn", "marketdata/eastmoney.go:227", "", "req-"+space+"-warn", "行情源返回空数据，改用备用来源")
		add(stream, "error", "market_data/handler.go:44", "", "req-"+space+"-panic", "market_data_scf_panic: runtime error: index out of range")
		tick(30_000)
	}
	// 最近 5 分钟里的错误（_time:5m 的示例）
	at = testNow - 2*60_000
	add("trade@trading", "error", "trade/order.go:88", "", "", "下单被拒：价格偏离过大")
	add("storage-view@storage", "error", "view/scan.go:40", "", "", "关注项扫描失败 view=v1：读取索引超时")
	return rows
}

// skillExample 是参考里的一条 LogsQL：kind 是 query、hits、facets、tail，或 table（速查表的写法，只要求不报错）。
type skillExample struct {
	kind string
	text string
	line int
}

var (
	skillCommandRe     = regexp.MustCompile(`logs (query|hits|facets|tail)\b[^']*'([^']*)'`)
	skillCodeSpanRe    = regexp.MustCompile("`([^`]+)`")
	skillPlaceholderRe = regexp.MustCompile(`<[^\s<>()]+>`)
)

// skillExamples 从参考里取出全部示例。
func skillExamples(t *testing.T) []skillExample {
	t.Helper()
	raw, err := os.ReadFile(skillDocPath)
	if err != nil {
		t.Fatalf("读 skill 参考：%v", err)
	}
	var out []skillExample
	fence, section := "", ""
	for i, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "```"):
			if fence == "" {
				fence = strings.TrimPrefix(trimmed, "```")
				if fence == "" {
					fence = "text"
				}
			} else {
				fence = ""
			}
			continue
		case fence == "" && strings.HasPrefix(line, "## "):
			section = line
		}
		switch {
		case fence == "logsql":
			if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
				out = append(out, skillExample{kind: "query", text: trimmed, line: i + 1})
			}
		case fence == "bash":
			if m := skillCommandRe.FindStringSubmatch(line); m != nil && !strings.HasPrefix(trimmed, "#") {
				out = append(out, skillExample{kind: m[1], text: m[2], line: i + 1})
			}
		case fence == "" && strings.HasPrefix(section, "## 2.") && strings.HasPrefix(line, "| ") && !strings.HasPrefix(line, "| 类别") && !strings.HasPrefix(line, "| ---"):
			// 表格里的代码不能写 \|：Agent 读到的是原文，会把反斜杠一起照抄进查询
			if strings.Contains(line, `\|`) {
				t.Fatalf("第 %d 行：第 2 节表格的写法里不能含 \\|，挪到表格下方的代码块里", i+1)
			}
			cells := strings.Split(line, "|")
			category, body := strings.TrimSpace(cells[1]), cells[2]
			for _, m := range skillCodeSpanRe.FindAllStringSubmatch(body, -1) {
				span := m[1]
				switch {
				case category == "管道":
					span = "* | " + span
				case category == "统计" && strings.HasPrefix(span, "stats "):
					span = "* | " + span
				case category == "统计":
					span = "* | stats " + span
				}
				out = append(out, skillExample{kind: "table", text: span, line: i + 1})
			}
		}
	}
	return out
}

// tableHasValue 报告统计表里是否有非空、非零的值（不带分组的 stats 没有输入行也会返回一行 0）。
func tableHasValue(table [][]string) bool {
	for _, row := range table {
		for _, v := range row {
			if v != "" && v != "0" && v != "NaN" {
				return true
			}
		}
	}
	return false
}

func TestSkillLogsQLExamples(t *testing.T) {
	start, end := testNow-2*3600_000, testNow
	rows := skillRows()
	for _, r := range rows {
		if r.Time < start || r.Time >= end {
			t.Fatalf("样本超出查询范围：%+v", r)
		}
	}
	s := openStore(t)
	writeRows(t, s, rows, 4)
	e := New(s, Options{})
	ctx := context.Background()

	examples := skillExamples(t)
	counts := map[string]int{}
	for _, ex := range examples {
		counts[ex.kind]++
		text := ex.text
		for k, v := range skillPlaceholders {
			text = strings.ReplaceAll(text, k, v)
		}
		label := fmt.Sprintf("第 %d 行 %s %q", ex.line, ex.kind, text)
		if left := skillPlaceholderRe.FindString(text); left != "" {
			t.Errorf("%s：占位符 %s 没有样本取值，请加进 skillPlaceholders", label, left)
			continue
		}
		switch ex.kind {
		case "hits":
			hits, err := e.Hits(ctx, start, end, Filter{}, text)
			if err != nil || hits.Total == 0 {
				t.Errorf("%s：条数 %d，错误 %v", label, hits.Total, err)
			}
		case "facets":
			facets, err := e.Facets(ctx, start, end, Filter{}, text)
			if err != nil || len(facets.Facets) == 0 || len(facets.Facets[0].Values) == 0 {
				t.Errorf("%s：%+v，错误 %v", label, facets.Facets, err)
			}
		default:
			page, err := e.Query(ctx, Request{Start: start, End: end, LogsQL: text, Limit: 1000})
			switch {
			case err != nil:
				t.Errorf("%s：%v", label, err)
			case ex.kind == "table":
			case page.Columns != nil:
				if !tableHasValue(page.Table) {
					t.Errorf("%s：统计结果为空 %v %v", label, page.Columns, page.Table)
				}
			case len(page.Rows) == 0:
				t.Errorf("%s：没有结果", label)
			}
		}
	}
	// 防止参考改了格式后什么都没取到
	if counts["query"] < 30 || counts["table"] < 40 || counts["hits"] == 0 || counts["facets"] == 0 || counts["tail"] == 0 {
		t.Fatalf("从参考里取到的示例太少：%v", counts)
	}
	t.Logf("执行了参考里的示例：%v", counts)
}
