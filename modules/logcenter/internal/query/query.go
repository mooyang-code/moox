// Package query 是日志中心的查询（设计 6.4、6.5）：结构化条件或 LogsQL 编译成“过滤树 + 管道列表”，按时间范围扫描存储；
// 纯过滤的查询按（时间、流、启动号、序号）排序与游标翻页，带管道的查询一次返回（见 pipeline.go）；
// 另有按时间分桶的级别计数（Hits）与各字段的常见取值（Facets）。
package query

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/logcenter/internal/query/logsql"
	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
	"github.com/prometheus/client_golang/prometheus"
)

// 查询的限制（设计 6.4）。
const (
	DefaultLimit = 100
	MaxLimit     = 1000
	// MaxPageBytes 是一页编码后的上限：错误日志带调用栈时一行可能很大，接口保持默认 4MB 包体上限。
	MaxPageBytes = 3 << 20
	// hitBuckets 是 Hits 大约分的桶数。
	hitBuckets = 60
	dayMillis  = 24 * 3600 * 1000
	// FutureHorizon 是查询时间范围上界比“现在”最多晚多少：写入只收晚于现在 10 分钟以内的行（ingest.FutureWindow），
	// 再晚不会有数据。
	FutureHorizon = 24 * time.Hour
)

var (
	// ErrInvalid 表示请求不合法（时间范围、条件、游标）。
	ErrInvalid = errors.New("查询条件不合法")
	// ErrTimeout 是查询超时的报错。
	ErrTimeout = errors.New("查询超时，请缩小时间范围或加条件")
	// ErrTooLarge 是查询占用内存超过上限的报错。
	ErrTooLarge = errors.New("结果太大，请缩小时间范围或加条件")
)

var (
	durationSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "moox_logcenter_query_duration_seconds",
		Help:    "Query, Hits and Facets execution time, including the wait for a query slot.",
		Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
	}, []string{"method"})
	failuresTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "moox_logcenter_query_failures_total",
		Help: "Queries that failed: reason=timeout or too_large.",
	}, []string{"method", "reason"})
)

func init() {
	prometheus.MustRegister(durationSeconds, failuresTotal)
}

// Options 是查询的参数（设计 6.1）。
type Options struct {
	Timeout       time.Duration // 单个查询的时限（含排队等待），默认 30 秒
	MemoryBytes   int64         // 单个查询暂存结果的内存上限，默认 64MiB
	MaxConcurrent int           // 同时执行的查询数，其余排队，默认 4
}

// Engine 执行查询。
type Engine struct {
	store *storage.Storage
	opts  Options
	slots chan struct{}
}

// New 创建查询引擎。
func New(store *storage.Storage, opts Options) *Engine {
	if opts.Timeout <= 0 {
		opts.Timeout = 30 * time.Second
	}
	if opts.MemoryBytes <= 0 {
		opts.MemoryBytes = 64 << 20
	}
	if opts.MaxConcurrent <= 0 {
		opts.MaxConcurrent = 4
	}
	return &Engine{store: store, opts: opts, slots: make(chan struct{}, opts.MaxConcurrent)}
}

// Request 是一次 Query。Filter 与 LogsQL 二选一，都没有就查全部。
type Request struct {
	Start, End int64 // [Start, End)，Unix 毫秒
	Filter     Filter
	LogsQL     string
	Limit      int    // 0 取默认 100，最多 1000；带管道的查询不用
	Cursor     string // 从这个游标之后接着取；带管道的查询不翻页，不能带
	Asc        bool   // 正序；默认倒序（新的在前）
}

// Row 是一行结果。
type Row struct {
	Time      int64
	Component string
	Host      string
	Boot      string
	Seq       uint64
	Level     string
	Caller    string
	Event     string
	TraceID   string
	Msg       string
	Fields    []storage.Field // 按键排序
	Cursor    string
	stream    string
}

// Page 是一页结果。带管道的查询一次返回：行结果在 Rows（不带游标），统计结果在 Columns 与 Table（值都是文本）。
type Page struct {
	Rows    []Row
	Next    string // 最后一行的游标；没有行时是请求的游标
	HasMore bool
	Columns []string
	Table   [][]string
	LogsQL  string
	Stats   storage.ScanStats // 各次扫描的合计（测试与排查用）
}

// key 是排序与翻页用的唯一键：时间、流、启动号、序号。
type key struct {
	time   int64
	stream string
	boot   string
	seq    uint64
}

func compareKey(a, b key) int {
	if c := cmp.Compare(a.time, b.time); c != 0 {
		return c
	}
	if c := strings.Compare(a.stream, b.stream); c != 0 {
		return c
	}
	if c := strings.Compare(a.boot, b.boot); c != 0 {
		return c
	}
	return cmp.Compare(a.seq, b.seq)
}

// encodeCursor 把键写成不透明的游标：时间、序号、流、启动号用 \x00 隔开，再 base64。
func encodeCursor(k key) string {
	raw := strconv.FormatInt(k.time, 10) + "\x00" + strconv.FormatUint(k.seq, 10) + "\x00" + k.stream + "\x00" + k.boot
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeCursor(s string) (key, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return key{}, fmt.Errorf("%w：游标不合法", ErrInvalid)
	}
	parts := strings.SplitN(string(raw), "\x00", 4)
	if len(parts) != 4 {
		return key{}, fmt.Errorf("%w：游标不合法", ErrInvalid)
	}
	t, err1 := strconv.ParseInt(parts[0], 10, 64)
	seq, err2 := strconv.ParseUint(parts[1], 10, 64)
	if err1 != nil || err2 != nil {
		return key{}, fmt.Errorf("%w：游标不合法", ErrInvalid)
	}
	return key{time: t, seq: seq, stream: parts[2], boot: parts[3]}, nil
}

// condition 是一次查询的条件：结构化条件或 LogsQL 文本（二选一）。
type condition struct {
	filter Filter
	logsql string
	// pipes 为假时只用 LogsQL 的过滤部分（Hits、Facets）。
	pipes bool
}

// prepare 校验时间范围、编译条件，取一个执行名额并设好时限。返回的 finish 要在结束时调用。
// 时间范围先截到存储里可能有数据的范围：保留期起点（与每小时检查删分区的口径一致）到“现在 + 1 天”，
// 误传的范围（微秒时间戳、MaxInt64）不会按跨度分配桶或逐日空转。截完为空时 c.empty() 为真，不取名额，finish 为空。
func (e *Engine) prepare(ctx context.Context, method string, start, end int64, cond condition) (*compiled, context.Context, func(error) error, error) {
	if start <= 0 || end <= 0 || start >= end {
		return nil, nil, nil, fmt.Errorf("%w：时间范围必填，且开始早于结束", ErrInvalid)
	}
	now := e.store.Now()
	lo, hi := e.store.RetainedFrom(now), now.UnixMilli()+FutureHorizon.Milliseconds()
	start, end = min(max(start, lo), hi), min(max(end, lo), hi)
	c, err := compile(start, end, now.UnixMilli(), cond)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%w：%v", ErrInvalid, err)
	}
	if c.empty() {
		return c, ctx, nil, nil
	}
	began := time.Now()
	ctx, cancel := context.WithTimeout(ctx, e.opts.Timeout)
	select {
	case e.slots <- struct{}{}:
	case <-ctx.Done():
		cancel()
		failuresTotal.WithLabelValues(method, "timeout").Inc()
		return nil, nil, nil, e.timeoutError()
	}
	// finish 可以重复调用，只有第一次生效：调用方 defer finish(nil) 兜底，查询中途 panic 时名额也会归还
	released := false
	finish := func(err error) error {
		if released {
			return err
		}
		released = true
		<-e.slots
		cancel()
		durationSeconds.WithLabelValues(method).Observe(time.Since(began).Seconds())
		switch {
		case err == nil:
			return nil
		case errors.Is(err, context.DeadlineExceeded):
			failuresTotal.WithLabelValues(method, "timeout").Inc()
			return e.timeoutError()
		case errors.Is(err, ErrTooLarge):
			failuresTotal.WithLabelValues(method, "too_large").Inc()
		}
		return err
	}
	return c, ctx, finish, nil
}

func (e *Engine) timeoutError() error {
	return fmt.Errorf("%w（超过 %s）", ErrTimeout, e.opts.Timeout)
}

// scanRequest 是一天之内的扫描：时间范围、流过滤、按块跳过的条件。
func (c *compiled) scanRequest(start, end int64) storage.ScanRequest {
	return storage.ScanRequest{Start: start, End: end, Conds: c.conds, StreamMatch: c.streamMatch()}
}

// days 把 [start, end) 按 UTC 日切开，asc 为假时从新到旧。
func days(start, end int64, asc bool) [][2]int64 {
	var out [][2]int64
	for day := floorDiv(start, dayMillis); day*dayMillis < end; day++ {
		out = append(out, [2]int64{max(start, day*dayMillis), min(end, (day+1)*dayMillis)})
	}
	if !asc {
		slices.Reverse(out)
	}
	return out
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b < 0 {
		q--
	}
	return q
}

type heapItem struct {
	row Row
	key key
}

// resultHeap 保留最好的 n 行：堆顶是其中最差的一行（倒序时最旧，正序时最新）。
type resultHeap struct {
	rows []Row
	keys []key
	asc  bool
}

func (h *resultHeap) Len() int { return len(h.rows) }
func (h *resultHeap) Less(i, j int) bool {
	c := compareKey(h.keys[i], h.keys[j])
	if h.asc {
		return c > 0
	}
	return c < 0
}
func (h *resultHeap) Swap(i, j int) {
	h.rows[i], h.rows[j] = h.rows[j], h.rows[i]
	h.keys[i], h.keys[j] = h.keys[j], h.keys[i]
}
func (h *resultHeap) Push(x any) {
	item := x.(heapItem)
	h.rows = append(h.rows, item.row)
	h.keys = append(h.keys, item.key)
}
func (h *resultHeap) Pop() any {
	n := len(h.rows) - 1
	h.rows, h.keys = h.rows[:n], h.keys[:n]
	return nil
}

// better 报告 k 是否排在 o 之前（按请求的方向）。
func better(k, o key, asc bool) bool {
	c := compareKey(k, o)
	if asc {
		return c < 0
	}
	return c > 0
}

// Query 按条件查询（设计 6.4）。纯过滤（可以带 fields）的查询按方向排序，从游标之后取最多 limit 行且编码后不超过 3MB：
// 按 UTC 日从近到远（倒序）或从远到近（正序）扫描，攒够一页（多取一行判断后面还有没有）就不再看更远的日子。
// 带其他管道的查询不翻页，整个结果一次返回（见 runPipes）。
// 时间范围截到保留期起点与“现在 + 1 天”之间，截完为空时没有行（游标原样带回）。
func (e *Engine) Query(ctx context.Context, req Request) (Page, error) {
	if req.LogsQL != "" && !isZeroFilter(req.Filter) {
		return Page{}, fmt.Errorf("%w：结构化条件与 LogsQL 只能二选一", ErrInvalid)
	}
	limit := req.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	limit = min(limit, MaxLimit)
	var after *key
	if req.Cursor != "" {
		k, err := decodeCursor(req.Cursor)
		if err != nil {
			return Page{}, err
		}
		after = &k
	}
	c, ctx, finish, err := e.prepare(ctx, "query", req.Start, req.End, condition{filter: req.Filter, logsql: req.LogsQL, pipes: true})
	if err != nil {
		return Page{}, err
	}
	if finish != nil {
		defer finish(nil)
	}
	paging := c.paging
	if !paging && req.Cursor != "" {
		if finish != nil {
			finish(nil)
		}
		return Page{}, fmt.Errorf("%w：带管道的查询不翻页，不能带游标", ErrInvalid)
	}
	page := Page{LogsQL: c.text, Next: req.Cursor}
	if !paging {
		page.Next = ""
		err = e.runPipes(ctx, c, req.Asc, &page)
	} else if !c.empty() {
		err = e.query(ctx, c, req.Asc, limit, after, &page)
	}
	if finish != nil {
		err = finish(err)
	}
	if err != nil {
		return Page{}, err
	}
	return page, nil
}

// query 取纯过滤查询的一页；有 fields 管道时只读投影里的列，结果行只留投影里的内容（行标识照旧）。
func (e *Engine) query(ctx context.Context, c *compiled, asc bool, limit int, after *key, page *Page) error {
	var proj projection
	for _, p := range c.pipes {
		proj = proj.narrow(p.(*logsql.FieldsPipe).Fields)
	}
	rs := &rowScan{all: proj == nil}
	if proj != nil {
		rs.columns = projectionColumns(proj, c.columns(nil))
	}
	h, err := e.collect(ctx, c, rs, asc, after, limit+1, page)
	if err != nil {
		return err
	}
	rows, keys := h.ordered()
	if len(rows) > limit {
		rows, page.HasMore = rows[:limit], true
	}
	size := 0
	for n := range rows {
		row := rows[n]
		projectRow(&row, proj)
		row.Cursor = encodeCursor(keys[n])
		size += rowWireSize(&row)
		if n > 0 && size > MaxPageBytes {
			page.HasMore = true
			break
		}
		page.Rows = append(page.Rows, row)
	}
	if len(page.Rows) > 0 {
		page.Next = page.Rows[len(page.Rows)-1].Cursor
	}
	return nil
}

// materialize 把块里第 i 行转成结果行，字符串都复制一份：块解码出的字符串共用整列的内存，留着会把整块留在内存里。
// 启动号用 k.boot（调用方已复制）。
func materialize(b *storage.BlockRows, i int, k key) Row {
	component, host, _ := strings.Cut(b.Stream, "@")
	row := Row{Time: k.time, Component: component, Host: host, Boot: k.boot, Seq: k.seq, stream: b.Stream}
	for _, name := range b.Columns() {
		v := b.Value(name, i)
		if v == "" {
			continue
		}
		v = strings.Clone(v)
		switch name {
		case storage.ColMsg:
			row.Msg = v
		case storage.ColLevel:
			row.Level = v
		case storage.ColCaller:
			row.Caller = v
		case storage.ColEvent:
			row.Event = v
		case storage.ColTraceID:
			row.TraceID = v
		case storage.ColBoot:
		default:
			row.Fields = append(row.Fields, storage.Field{Key: name, Value: v})
		}
	}
	return row
}

// rowMemory 估算一行结果占用的内存。
func rowMemory(r *Row) int64 {
	n := 256 + len(r.Boot) + len(r.Level) + len(r.Caller) + len(r.Event) + len(r.TraceID) + len(r.Msg)
	for _, f := range r.Fields {
		n += 32 + len(f.Key) + len(f.Value)
	}
	return int64(n)
}

// rowWireSize 估算一行编码成 protobuf 后的字节数（每个字段按 4 字节的标签与长度估算，偏大）。
func rowWireSize(r *Row) int {
	n := 40 + len(r.Component) + len(r.Host) + len(r.Boot) + len(r.Level) + len(r.Caller) + len(r.Event) +
		len(r.TraceID) + len(r.Msg) + len(r.Cursor) + 10*4
	for _, f := range r.Fields {
		n += 12 + len(f.Key) + len(f.Value)
	}
	return n
}

func addStats(dst *storage.ScanStats, st storage.ScanStats) {
	dst.Parts += st.Parts
	dst.Blocks += st.Blocks
	dst.SkippedByRange += st.SkippedByRange
	dst.SkippedByCond += st.SkippedByCond
	dst.BlocksRead += st.BlocksRead
	dst.ColumnsRead += st.ColumnsRead
	dst.Rows += st.Rows
}

// Bucket 是 Hits 的一个桶。
type Bucket struct {
	Start                    int64
	Info, Warn, Error, Fatal int
	Total                    int
}

// Hits 是按时间分桶、按级别的条数。
type Hits struct {
	Step    int64 // 桶宽，毫秒
	Buckets []Bucket
	Total   int
	LogsQL  string
	Stats   storage.ScanStats
}

// steps 是可选的桶宽，从小到大取第一个使桶数不超过 60 的。
var steps = []time.Duration{
	time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second, 15 * time.Second, 30 * time.Second,
	time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute, 15 * time.Minute, 30 * time.Minute,
	time.Hour, 2 * time.Hour, 3 * time.Hour, 6 * time.Hour, 12 * time.Hour, 24 * time.Hour,
}

// bucketLayout 选桶宽并按本地时区对齐第一个桶的起点（桶宽一天时从本地零点起）。
func bucketLayout(start, end int64) (step, first int64, n int) {
	_, offset := time.UnixMilli(start).In(time.Local).Zone()
	off := int64(offset) * 1000
	for _, d := range steps {
		step = d.Milliseconds()
		first = floorDiv(start+off, step)*step - off
		n = int((end - first + step - 1) / step)
		if n <= hitBuckets {
			return step, first, n
		}
	}
	return step, first, n
}

// Hits 按同一组条件统计 [start, end) 里各时间桶、各级别的条数（设计 6.6）。f 与 logsqlText 二选一，LogsQL 只用过滤部分。
// 各桶之和等于同条件、不带管道的 Query 翻完的总行数。
// 范围同 Query 截到保留期起点与“现在 + 1 天”之间，截完为空时返回空结果（没有桶）。
func (e *Engine) Hits(ctx context.Context, start, end int64, f Filter, logsqlText string) (Hits, error) {
	if logsqlText != "" && !isZeroFilter(f) {
		return Hits{}, fmt.Errorf("%w：结构化条件与 LogsQL 只能二选一", ErrInvalid)
	}
	c, ctx, finish, err := e.prepare(ctx, "hits", start, end, condition{filter: f, logsql: logsqlText})
	if err != nil {
		return Hits{}, err
	}
	if finish != nil {
		defer finish(nil)
	}
	if c.empty() {
		return Hits{LogsQL: c.text}, nil
	}
	hits, err := e.hits(ctx, c)
	return hits, finish(err)
}

func (e *Engine) hits(ctx context.Context, c *compiled) (Hits, error) {
	start, end := c.start, c.end
	step, first, n := bucketLayout(start, end)
	out := Hits{Step: step, Buckets: make([]Bucket, n), LogsQL: c.text}
	for i := range out.Buckets {
		out.Buckets[i].Start = first + int64(i)*step
	}
	columns := c.columns([]string{storage.ColLevel})
	var r blockRow
	for _, span := range days(start, end, true) {
		scan := c.scanRequest(span[0], span[1])
		scan.Columns = columns
		st, err := e.store.Scan(ctx, scan, func(b *storage.BlockRows, i int) bool {
			if r.set(b, i); !c.tree.Match(&r) {
				return true
			}
			bucket := &out.Buckets[(b.Times[i]-first)/step]
			switch b.Value(storage.ColLevel, i) {
			case "info":
				bucket.Info++
			case "warn":
				bucket.Warn++
			case "error":
				bucket.Error++
			case "fatal":
				bucket.Fatal++
			}
			bucket.Total++
			out.Total++
			return true
		})
		addStats(&out.Stats, st)
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return Hits{}, err
		}
	}
	return out, nil
}
