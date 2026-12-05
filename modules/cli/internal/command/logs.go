package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/rpcclient"
	logcenterpb "github.com/mooyang-code/moox/modules/logcenter/proto/logcentergen"
	"github.com/spf13/cobra"
)

// 程序日志命令（日志中心设计 8.2）：logs query、logs tail、logs hits、logs facets 调日志中心的 Query、Hits、Facets，
// 条件参数与结构化条件一一对应，默认输出 JSON。logcenter 不可用时用 setup logs 直接读主机上的文件与 journald。

const logCenterSvc = "trpc.moox.logcenter.LogCenter"

const (
	// logsDefaultSince 是只给条件、不给时间时查的范围。
	logsDefaultSince = time.Hour
	// logsTailInterval 是 tail 轮询的间隔。
	logsTailInterval = 2 * time.Second
	// logsTailLag：tail 只取这么久以前的日志。各组件攒批最长 2 秒、日志中心每秒落盘，给晚到的留出时间，免得游标越过它们。
	logsTailLag = 5 * time.Second
	// logsTailPageSize 是 tail 每次请求最多取的行数；一页取不完（has_more）立即接着取。
	logsTailPageSize = 1000
)

// logsFilterFlags 是三个命令共用的条件参数。
type logsFilterFlags struct {
	File       string
	Components []string
	Hosts      []string
	Levels     []string
	Important  bool
	Keyword    string
	Caller     string
	Event      string
	Trace      string
	Fields     []string
}

// logsRangeFlags 是时间范围参数：--since 与 --start 二选一，--end 默认现在。
type logsRangeFlags struct {
	Since time.Duration
	// SinceSet 表示 --since 是显式给的（与 --start 一起给时报错）。
	SinceSet bool
	Start    string
	End      string
}

type logsQueryFlags struct {
	logsFilterFlags
	logsRangeFlags
	Limit  uint32
	Order  string
	Cursor string
}

type logsTailFlags struct {
	logsFilterFlags
	Since time.Duration
	Limit uint32
}

// logsHitsFlags 是 logs hits 与 logs facets 的参数。
type logsHitsFlags struct {
	logsFilterFlags
	logsRangeFlags
}

// logsClock 是命令用到的时间：测试里换成假时钟。
type logsClock struct {
	now  func() time.Time
	wait func(ctx context.Context, d time.Duration) error
}

var logsTime = logsClock{
	now: time.Now,
	wait: func(ctx context.Context, d time.Duration) error {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			return nil
		}
	},
}

func init() {
	rootCmd.AddCommand(newLogsCommand())
}

// newLogsCommand 建 logs 命令组；每次新建各自的参数，测试里可以反复解析。
func newLogsCommand() *cobra.Command {
	logs := &cobra.Command{
		Use:   "logs",
		Short: "日志中心：按条件检索各组件上报的日志（调用 LogCenter，只读；日志中心不可用时用 setup logs）",
	}
	logs.AddCommand(newLogsQueryCommand(), newLogsTailCommand(), newLogsHitsCommand(), newLogsFacetsCommand())
	return logs
}

func newLogsQueryCommand() *cobra.Command {
	var flags logsQueryFlags
	cmd := &cobra.Command{
		Use:   "query",
		Short: "按条件查日志：默认最近 1 小时、新的在前，输出 JSON；结果里的 next_cursor 传给 --cursor 接着翻页",
		Long: `按条件查日志中心里的日志，调用 LogCenter.Query，输出 JSON（start、end、logsql、rows、next_cursor、has_more）。

条件之间是 AND，--component、--host、--level 可重复或逗号分隔（同一项里是 OR）。
时间范围：--since（默认 1h）或 --start/--end（RFC3339，或 UTC 的 2026-12-04、2026-12-04T08:00 简写），--end 默认现在。
输出里的 start、end 是这次实际用的范围（UTC，到毫秒）。
翻页：has_more 为真时，把上一次输出的 start、end 原样传给 --start/--end，next_cursor 传给 --cursor，其余条件不变；
--cursor 不能和 --since 一起用（--since 按每次运行的时刻算，范围会移动，翻页会漏行）。
按追踪号查：moox-cli logs query --trace <追踪号> --since 2h --order asc（报错里的“追踪号：…”），
接着翻页：moox-cli logs query --trace <追踪号> --order asc --start <start> --end <end> --cursor <next_cursor>。`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags.SinceSet = cmd.Flags().Changed("since")
			return runLogsQuery(cmd.Context(), cmd.OutOrStdout(), flags, logsTime.now())
		},
	}
	addLogsFilterFlags(cmd, &flags.logsFilterFlags)
	addLogsRangeFlags(cmd, &flags.logsRangeFlags)
	cmd.Flags().Uint32Var(&flags.Limit, "limit", 100, "最多返回多少行（最多 1000）")
	cmd.Flags().StringVar(&flags.Order, "order", "desc", "方向：desc 新的在前，asc 旧的在前（按追踪号查时用）")
	cmd.Flags().StringVar(&flags.Cursor, "cursor", "", "上一次结果的 next_cursor（或某一行的 cursor）：从它之后接着取；要配 --start/--end（取上一次输出里的 start、end）")
	return cmd
}

func newLogsTailCommand() *cobra.Command {
	var flags logsTailFlags
	cmd := &cobra.Command{
		Use:   "tail",
		Short: "持续输出新日志：先打印最近的 --limit 行，之后每 2 秒按游标取一次，每行一个 JSON 对象，Ctrl-C 结束",
		Long: `持续输出日志中心里的新日志，条件参数同 logs query。

先打印 --since（默认 1h）以内最近的 --limit 行（默认 20，0 表示不打印），之后每 2 秒按游标取一次更新的日志，
按时间正序每行输出一个 JSON 对象（JSON Lines）。只取 5 秒以前的日志，给各组件攒批与日志中心落盘留出时间；
晚到超过这个时间的日志（重发补上的、时钟偏慢主机的）不会输出，用 logs query 查。`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return runLogsTail(ctx, cmd.OutOrStdout(), cmd.ErrOrStderr(), flags, logsTime)
		},
	}
	addLogsFilterFlags(cmd, &flags.logsFilterFlags)
	cmd.Flags().DurationVar(&flags.Since, "since", logsDefaultSince, "开头打印的最近几行从多久以前找起")
	cmd.Flags().Uint32Var(&flags.Limit, "limit", 20, "开头先打印最近的多少行（0 表示不打印，最多 1000）")
	return cmd
}

func newLogsHitsCommand() *cobra.Command {
	var flags logsHitsFlags
	cmd := &cobra.Command{
		Use:   "hits",
		Short: "按时间分桶统计各级别的日志条数（约 60 个桶，管理台的柱状图），输出 JSON",
		Long: `按条件统计日志中心里的日志条数，调用 LogCenter.Hits：时间范围自动分成约 60 个桶，每桶按级别计数。
条件与时间范围参数同 logs query，输出里的 start、end 是这次实际用的范围。`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags.SinceSet = cmd.Flags().Changed("since")
			return runLogsHits(cmd.Context(), cmd.OutOrStdout(), flags, logsTime.now())
		},
	}
	addLogsFilterFlags(cmd, &flags.logsFilterFlags)
	addLogsRangeFlags(cmd, &flags.logsRangeFlags)
	return cmd
}

func newLogsFacetsCommand() *cobra.Command {
	var flags logsHitsFlags
	cmd := &cobra.Command{
		Use:   "facets",
		Short: "统计 component、host、level、caller、event 各自最常见的 10 个取值与条数（管理台的字段侧栏），输出 JSON",
		Long: `按条件统计日志中心里各字段的常见取值，调用 LogCenter.Facets：component、host、level、caller、event 各取条数最多的 10 个，
条数相同按取值升序，空值不算。条件与时间范围参数同 logs hits，输出里的 start、end 是这次实际用的范围。`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			flags.SinceSet = cmd.Flags().Changed("since")
			return runLogsFacets(cmd.Context(), cmd.OutOrStdout(), flags, logsTime.now())
		},
	}
	addLogsFilterFlags(cmd, &flags.logsFilterFlags)
	addLogsRangeFlags(cmd, &flags.logsRangeFlags)
	return cmd
}

func addLogsFilterFlags(cmd *cobra.Command, f *logsFilterFlags) {
	flags := cmd.Flags()
	flags.StringVar(&f.File, "file", "./moox.toml", "部署配置文件；用于解析操作员 SSH 网关")
	flags.StringSliceVar(&f.Components, "component", nil, "组件，如 storage-primary（可重复或逗号分隔）")
	flags.StringSliceVar(&f.Hosts, "host", nil, "主机 ID，如 storage（可重复或逗号分隔）")
	flags.StringSliceVar(&f.Levels, "level", nil, "级别 info、warn、error、fatal（可重复或逗号分隔）")
	flags.BoolVar(&f.Important, "important", false, "只看错误与关键事件：级别为 error、fatal，或带事件名")
	flags.StringVar(&f.Keyword, "keyword", "", "消息里的子串，区分大小写")
	flags.StringVar(&f.Caller, "caller", "", "调用位置的子串，如 view/follow_apply.go")
	flags.StringVar(&f.Event, "event", "", "事件名，完整匹配")
	flags.StringVar(&f.Trace, "trace", "", "追踪号，完整匹配")
	flags.StringArrayVar(&f.Fields, "field", nil, "字段等于，写成 键=值（可重复，各项之间是 AND）")
}

func addLogsRangeFlags(cmd *cobra.Command, f *logsRangeFlags) {
	flags := cmd.Flags()
	flags.DurationVar(&f.Since, "since", logsDefaultSince, "查最近多久（与 --start 二选一）")
	flags.StringVar(&f.Start, "start", "", "起点（含），RFC3339，或 UTC 的 2026-12-04、2026-12-04T08:00 简写")
	flags.StringVar(&f.End, "end", "", "终点（不含），格式同 --start；默认现在")
}

// filter 把条件参数换成结构化条件：去掉空白与空项。
func (f logsFilterFlags) filter() (*logcenterpb.Filter, error) {
	out := &logcenterpb.Filter{
		Components: cleanList(f.Components),
		Hosts:      cleanList(f.Hosts),
		Levels:     cleanList(f.Levels),
		Important:  f.Important,
		Keyword:    strings.TrimSpace(f.Keyword),
		Caller:     strings.TrimSpace(f.Caller),
		Event:      strings.TrimSpace(f.Event),
		TraceId:    strings.TrimSpace(f.Trace),
	}
	for _, item := range f.Fields {
		key, value, ok := strings.Cut(item, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			return nil, fmt.Errorf("--field %q 要写成 键=值", item)
		}
		if out.Fields == nil {
			out.Fields = map[string]string{}
		}
		out.Fields[key] = value
	}
	return out, nil
}

func cleanList(values []string) []string {
	var out []string
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" && !slices.Contains(out, value) {
			out = append(out, value)
		}
	}
	return out
}

// window 算出时间范围 [start, end)（Unix 毫秒）：--start 与 --since 只能给一个；只给 --end 时往前推 --since。
func (f logsRangeFlags) window(now time.Time) (int64, int64, error) {
	if f.Start != "" && f.SinceSet {
		return 0, 0, errors.New("--since 与 --start 只能给一个")
	}
	end := now.UnixMilli()
	if f.End != "" {
		at, err := logsInstant("end", f.End)
		if err != nil {
			return 0, 0, err
		}
		end = at
	}
	var start int64
	if f.Start != "" {
		at, err := logsInstant("start", f.Start)
		if err != nil {
			return 0, 0, err
		}
		start = at
	} else {
		if f.Since <= 0 {
			return 0, 0, errors.New("--since 要大于 0，例如 30m、2h")
		}
		start = end - f.Since.Milliseconds()
	}
	if end <= start {
		return 0, 0, errors.New("时间范围为空：终点要晚于起点")
	}
	return start, end, nil
}

func logsInstant(name, value string) (int64, error) {
	text, err := parseRPCTime(name, value)
	if err != nil {
		return 0, err
	}
	at, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return 0, fmt.Errorf("--%s 需要 RFC3339 时间，例如 2026-12-04T08:00:00+08:00", name)
	}
	return at.UnixMilli(), nil
}

// logsRow 是输出的一行：time 是便于阅读的 UTC 时间（到毫秒），其余同接口。
type logsRow struct {
	Time      string            `json:"time"`
	LoggedAt  int64             `json:"logged_at"`
	Level     string            `json:"level"`
	Component string            `json:"component"`
	Host      string            `json:"host"`
	Boot      string            `json:"boot"`
	Seq       uint64            `json:"seq"`
	TraceID   string            `json:"trace_id,omitempty"`
	Caller    string            `json:"caller,omitempty"`
	Event     string            `json:"event,omitempty"`
	Message   string            `json:"message"`
	Fields    map[string]string `json:"fields,omitempty"`
	Cursor    string            `json:"cursor"`
}

func logsRowOf(row *logcenterpb.LogRow) logsRow {
	return logsRow{
		Time:      logsTimeText(row.GetLoggedAt()),
		LoggedAt:  row.GetLoggedAt(),
		Level:     row.GetLevel(),
		Component: row.GetComponent(),
		Host:      row.GetHost(),
		Boot:      row.GetBoot(),
		Seq:       row.GetSeq(),
		TraceID:   row.GetTraceId(),
		Caller:    row.GetCaller(),
		Event:     row.GetEvent(),
		Message:   row.GetMessage(),
		Fields:    row.GetFields(),
		Cursor:    row.GetCursor(),
	}
}

// logsTimeText 把毫秒时刻写成 UTC 的 RFC3339（到毫秒）；输出里的 start、end 可以原样传回 --start、--end。
func logsTimeText(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

func logsQuery(ctx context.Context, gateway commandGateway, req *logcenterpb.QueryReq) (*logcenterpb.QueryRsp, error) {
	rsp := &logcenterpb.QueryRsp{}
	if err := rpcclient.InvokeChecked(ctx, gateway, logCenterSvc, "Query", req, rsp); err != nil {
		return nil, fmt.Errorf("查询日志中心：%w", err)
	}
	return rsp, nil
}

func runLogsQuery(ctx context.Context, out io.Writer, flags logsQueryFlags, now time.Time) error {
	filter, err := flags.filter()
	if err != nil {
		return err
	}
	order := strings.TrimSpace(flags.Order)
	if order != "desc" && order != "asc" {
		return fmt.Errorf("--order 只能是 desc 或 asc，收到 %q", flags.Order)
	}
	cursor := strings.TrimSpace(flags.Cursor)
	if cursor != "" && flags.Start == "" {
		// --since（含没写 --start 时默认的 1h）按每次运行的时刻算：两次运行之间范围往后移，正序会跳过游标到新起点之间的行，
		// 倒序翻到底时最旧的一段会消失。
		return errors.New("--cursor 不能和 --since 一起用（含默认的 --since 1h）：请把上一次输出里的 start、end 原样传给 --start、--end")
	}
	start, end, err := flags.window(now)
	if err != nil {
		return err
	}
	gateway, err := openCommandGateway(ctx, flags.File, nil)
	if err != nil {
		return err
	}
	defer gateway.Close()
	rsp, err := logsQuery(ctx, gateway, &logcenterpb.QueryReq{
		StartAt: start, EndAt: end, Filter: filter, Limit: flags.Limit, Cursor: cursor, Order: order,
	})
	if err != nil {
		return err
	}
	rows := make([]logsRow, 0, len(rsp.GetRows()))
	for _, row := range rsp.GetRows() {
		rows = append(rows, logsRowOf(row))
	}
	return printJSON(out, map[string]any{
		"start":       logsTimeText(start),
		"end":         logsTimeText(end),
		"logsql":      rsp.GetLogsql(),
		"rows":        rows,
		"next_cursor": rsp.GetNextCursor(),
		"has_more":    rsp.GetHasMore(),
	})
}

func runLogsHits(ctx context.Context, out io.Writer, flags logsHitsFlags, now time.Time) error {
	filter, err := flags.filter()
	if err != nil {
		return err
	}
	start, end, err := flags.window(now)
	if err != nil {
		return err
	}
	gateway, err := openCommandGateway(ctx, flags.File, nil)
	if err != nil {
		return err
	}
	defer gateway.Close()
	rsp := &logcenterpb.HitsRsp{}
	if err := rpcclient.InvokeChecked(ctx, gateway, logCenterSvc, "Hits", &logcenterpb.HitsReq{StartAt: start, EndAt: end, Filter: filter}, rsp); err != nil {
		return fmt.Errorf("统计日志条数：%w", err)
	}
	buckets := make([]map[string]any, 0, len(rsp.GetBuckets()))
	for _, bucket := range rsp.GetBuckets() {
		buckets = append(buckets, map[string]any{
			"time": logsTimeText(bucket.GetStartAt()), "start_at": bucket.GetStartAt(),
			"info": bucket.GetInfo(), "warn": bucket.GetWarn(), "error": bucket.GetError(), "fatal": bucket.GetFatal(), "total": bucket.GetTotal(),
		})
	}
	return printJSON(out, map[string]any{
		"start": logsTimeText(start), "end": logsTimeText(end),
		"logsql": rsp.GetLogsql(), "step": rsp.GetStep(), "total": rsp.GetTotal(), "buckets": buckets,
	})
}

func runLogsFacets(ctx context.Context, out io.Writer, flags logsHitsFlags, now time.Time) error {
	filter, err := flags.filter()
	if err != nil {
		return err
	}
	start, end, err := flags.window(now)
	if err != nil {
		return err
	}
	gateway, err := openCommandGateway(ctx, flags.File, nil)
	if err != nil {
		return err
	}
	defer gateway.Close()
	rsp := &logcenterpb.FacetsRsp{}
	if err := rpcclient.InvokeChecked(ctx, gateway, logCenterSvc, "Facets", &logcenterpb.FacetsReq{StartAt: start, EndAt: end, Filter: filter}, rsp); err != nil {
		return fmt.Errorf("统计字段取值：%w", err)
	}
	facets := make([]map[string]any, 0, len(rsp.GetFacets()))
	for _, facet := range rsp.GetFacets() {
		values := make([]map[string]any, 0, len(facet.GetValues()))
		for _, v := range facet.GetValues() {
			values = append(values, map[string]any{"value": v.GetValue(), "hits": v.GetHits()})
		}
		facets = append(facets, map[string]any{"field": facet.GetField(), "values": values})
	}
	return printJSON(out, map[string]any{
		"start": logsTimeText(start), "end": logsTimeText(end), "logsql": rsp.GetLogsql(), "facets": facets,
	})
}

// runLogsTail 先打印最近的几行，之后按游标正序轮询：每一轮取 [上次最新一行, 现在 − logsTailLag) 里游标之后的行，
// 一页取不完立即接着取。轮询中的请求失败只往标准错误写一行，下一轮重试；ctx 结束（Ctrl-C）时正常返回。
func runLogsTail(ctx context.Context, out, errOut io.Writer, flags logsTailFlags, clock logsClock) error {
	filter, err := flags.filter()
	if err != nil {
		return err
	}
	if flags.Since <= 0 {
		return errors.New("--since 要大于 0，例如 30m、2h")
	}
	gateway, err := openCommandGateway(ctx, flags.File, nil)
	if err != nil {
		return err
	}
	defer gateway.Close()
	encoder := json.NewEncoder(out)
	emit := func(row *logcenterpb.LogRow) error { return encoder.Encode(logsRowOf(row)) }

	now := clock.now()
	// from 与 cursor 是已经输出到哪里：之后只取比它新的行。
	from := now.Add(-logsTailLag).UnixMilli()
	cursor := ""
	if flags.Limit > 0 {
		rsp, err := logsQuery(ctx, gateway, &logcenterpb.QueryReq{
			StartAt: now.Add(-flags.Since).UnixMilli(), EndAt: from, Filter: filter, Limit: flags.Limit, Order: "desc",
		})
		if err != nil {
			return err
		}
		rows := rsp.GetRows()
		for i := len(rows) - 1; i >= 0; i-- {
			if err := emit(rows[i]); err != nil {
				return err
			}
		}
		if len(rows) > 0 {
			from, cursor = rows[0].GetLoggedAt(), rows[0].GetCursor()
		}
	}
	for {
		if err := clock.wait(ctx, logsTailInterval); err != nil {
			return nil
		}
		to := clock.now().Add(-logsTailLag).UnixMilli()
		for to > from {
			rsp, err := logsQuery(ctx, gateway, &logcenterpb.QueryReq{
				StartAt: from, EndAt: to, Filter: filter, Limit: logsTailPageSize, Order: "asc", Cursor: cursor,
			})
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				fmt.Fprintf(errOut, "取新日志失败，%s 后重试：%v\n", logsTailInterval, err)
				break
			}
			for _, row := range rsp.GetRows() {
				if err := emit(row); err != nil {
					return err
				}
				from, cursor = row.GetLoggedAt(), row.GetCursor()
			}
			if !rsp.GetHasMore() || len(rsp.GetRows()) == 0 {
				break
			}
		}
	}
}
