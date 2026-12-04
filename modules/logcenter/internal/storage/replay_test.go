package storage

// 回放工具（计划 1.9、1.10）：把线上一天的 tRPC 文件日志写进存储，量压缩比、写入与扫描耗时、合并与落盘的开销。
// 只在设了下列环境变量时运行，未设置时跳过：
//
//	LOGCENTER_REPLAY_SAMPLE   样本目录，<主机>/<组件>.log.zst，流即“组件@主机”
//	LOGCENTER_REPLAY_WORKDIR  工作目录，存储写在其下的 replay-<模式>/，跑完删除（设 LOGCENTER_REPLAY_KEEP=1 保留）
//	LOGCENTER_REPLAY_MODE     A：一次写完；B：样本时间平移到当前时刻、原速回放、每秒落盘；C：60 倍速、关 fsync、假时钟
//
// 可选：
//
//	LOGCENTER_REPLAY_DURATION B、C 回放多长的样本（Go 时长写法），默认 B 为 2h、C 为 24h
//	LOGCENTER_REPLAY_FROM     从样本开头往后多久开始回放，默认 0
//	LOGCENTER_REPLAY_SEED     合成启动号与追踪号的随机种子，默认 1
//	LOGCENTER_REPLAY_OUT      摘要另写一份到这个文件（追加）
//
// 例：LOGCENTER_REPLAY_SAMPLE=… LOGCENTER_REPLAY_WORKDIR=… LOGCENTER_REPLAY_MODE=A \
//	go test -run TestReplay -timeout 0 -v ./modules/logcenter/internal/storage/

import (
	"bufio"
	"cmp"
	"container/heap"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

// 样本时间是主机本地时间（东八区），不带时区；固定时区，不依赖机器上的时区数据。
var sampleZone = time.FixedZone("CST", 8*3600)

const (
	sampleTimeLayout = "2006-01-02 15:04:05.000"
	traceFieldBytes  = len(`"trace_id":"0123456789abcdef"`) // 合成的追踪号按这么多字节计入原文
	replayASCII      = "enabled memb"                       // ASCII 子串：故意不是完整的词，结果不靠布隆过滤器
	replayHanRare    = "关注项扫描失败"                            // 两字以上的汉字子串（少见）
	replayHanHot     = "跟随应用"                               // 两字以上的汉字子串（几乎每块都有）
	replayEvent      = "process_started"
)

// sampleRecord 是解析出的一条记录及它在原文里占的字节。
type sampleRecord struct {
	Row
	orig   int64 // 原文字节：原始行（含续行与换行）加合成追踪号
	noSvc  int64 // 同上，但去掉第三阶段会删掉的 service_name 字段
	newRun bool  // 这一条开始了一段新的追踪号
}

// sampleStats 是解析与合成的计数：前一段由各组件的读取器在读样本时记，后一段在记录交给存储时记。
type sampleStats struct {
	fileBytes     int64 // 读过的样本解压后的字节（含 DEBUG 行）
	lines         int
	debugDropped  int
	unparsed      int // 有时间戳但解析不了，整行当消息
	continuations int // 并入上一条的续行
	orphans       int // 文件开头没有上一条可并的续行，丢弃

	records    int
	traced     int
	origBytes  int64
	noSvcBytes int64
	events     int // event = process_started
	ascii      int
	hanRare    int
	hanHot     int
}

// add 累加读取器的计数。
func (st *sampleStats) add(o *sampleStats) {
	st.fileBytes += o.fileBytes
	st.lines += o.lines
	st.debugDropped += o.debugDropped
	st.unparsed += o.unparsed
	st.continuations += o.continuations
	st.orphans += o.orphans
}

// sampleReader 逐条读一个组件的样本文件：解析行、合并续行、丢掉 DEBUG，按计划 1.9 合成启动号、序号与追踪号。
type sampleReader struct {
	stream string
	file   *os.File
	dec    *zstd.Decoder
	r      *bufio.Reader
	cur    *sampleRecord // 已读到首行、还在等续行的记录
	eof    bool

	rng     *rand.Rand
	boot    string
	seq     uint64
	runLeft int
	trace   string
	st      sampleStats
}

func openSampleReader(path, stream string, seed uint64) (*sampleReader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true))
	if err != nil {
		f.Close()
		return nil, err
	}
	h := fnv.New64a()
	h.Write([]byte(stream))
	sr := &sampleReader{stream: stream, file: f, dec: dec, r: bufio.NewReaderSize(dec, 256<<10), rng: rand.New(rand.NewPCG(seed, h.Sum64()))}
	sr.boot = sr.randomHex(16)
	return sr, nil
}

func (sr *sampleReader) close() {
	sr.dec.Close()
	sr.file.Close()
}

func (sr *sampleReader) randomHex(n int) string {
	var b strings.Builder
	for b.Len() < 2*n {
		fmt.Fprintf(&b, "%016x", sr.rng.Uint64())
	}
	return b.String()[:2*n]
}

// next 返回下一条要上报的记录（不含 DEBUG），读完返回 nil。
func (sr *sampleReader) next() (*sampleRecord, error) {
	for {
		rec, err := sr.readRecord()
		if rec == nil || err != nil {
			return nil, err
		}
		if rec.Level == "" { // DEBUG 只留本地文件，不上报
			sr.st.debugDropped++
			continue
		}
		sr.synthesize(rec)
		return rec, nil
	}
}

// synthesize 合成启动号、序号与追踪号：遇到 process_started 换新的启动号；同一组件连续 1～20 行（随机）共用一个号，约六成的行带号。
func (sr *sampleReader) synthesize(rec *sampleRecord) {
	if rec.Event == replayEvent {
		sr.boot = sr.randomHex(16)
		sr.seq = 0
	}
	sr.seq++
	rec.Boot, rec.Seq = sr.boot, sr.seq
	if sr.runLeft == 0 {
		sr.runLeft = 1 + sr.rng.IntN(20)
		sr.trace = ""
		if sr.rng.IntN(10) < 6 {
			sr.trace = sr.randomHex(8)
		}
		rec.newRun = true
	}
	sr.runLeft--
	rec.TraceID = sr.trace
	if rec.TraceID != "" {
		rec.orig += int64(traceFieldBytes)
		rec.noSvc += int64(traceFieldBytes)
	}
}

// count 计入一条交给存储的记录。
func (st *sampleStats) count(rec *sampleRecord) {
	st.records++
	if rec.TraceID != "" {
		st.traced++
	}
	st.origBytes += rec.orig
	st.noSvcBytes += rec.noSvc
	if rec.Event == replayEvent {
		st.events++
	}
	if strings.Contains(rec.Msg, replayASCII) {
		st.ascii++
	}
	if strings.Contains(rec.Msg, replayHanRare) {
		st.hanRare++
	}
	if strings.Contains(rec.Msg, replayHanHot) {
		st.hanHot++
	}
}

// readRecord 读一条完整记录（首行加续行）。DEBUG 记录的 Level 为空。
func (sr *sampleReader) readRecord() (*sampleRecord, error) {
	for !sr.eof {
		line, err := sr.r.ReadString('\n')
		if err == io.EOF {
			sr.eof = true
		} else if err != nil {
			return nil, err
		}
		if line == "" {
			break
		}
		raw := int64(len(line))
		sr.st.fileBytes += raw
		sr.st.lines++
		line = strings.TrimRight(line, "\r\n")
		if ts, ok := parseSampleTime(line); ok {
			prev := sr.cur
			sr.cur = sr.parseLine(line, ts, raw)
			if prev != nil {
				return prev, nil
			}
			continue
		}
		if sr.cur == nil {
			sr.st.orphans++
			continue
		}
		sr.st.continuations++
		sr.cur.Msg += "\n" + line
		sr.cur.orig += raw
		sr.cur.noSvc += raw
	}
	rec := sr.cur
	sr.cur = nil
	return rec, nil
}

func parseSampleTime(line string) (int64, bool) {
	if len(line) < len(sampleTimeLayout) || line[4] != '-' || line[10] != ' ' {
		return 0, false
	}
	t, err := time.ParseInLocation(sampleTimeLayout, line[:len(sampleTimeLayout)], sampleZone)
	if err != nil {
		return 0, false
	}
	return t.UnixMilli(), true
}

var sampleLevels = map[string]string{
	"INFO": "info", "WARN": "warn", "ERROR": "error", "FATAL": "fatal", "DPANIC": "fatal", "PANIC": "fatal", "DEBUG": "",
}

// parseLine 解析首行：时间\t级别\t调用位置\t消息[\t行尾 JSON 字段]；解析不了的整行当消息。
func (sr *sampleReader) parseLine(line string, ts, raw int64) *sampleRecord {
	rec := &sampleRecord{Row: Row{Stream: sr.stream, Time: ts}, orig: raw, noSvc: raw}
	parts := strings.SplitN(line[len(sampleTimeLayout):], "\t", 4)
	level, ok := "", false
	if len(parts) == 4 && parts[0] == "" {
		level, ok = sampleLevels[parts[1]]
	}
	if !ok {
		sr.st.unparsed++
		rec.Level, rec.Msg = "info", line
		return rec
	}
	rec.Level, rec.Caller, rec.Msg = level, parts[2], parts[3]
	if i := strings.LastIndexByte(rec.Msg, '\t'); i >= 0 {
		if fields, ok := parseTailFields(rec.Msg[i+1:]); ok {
			tail := rec.Msg[i+1:]
			rec.Msg = rec.Msg[:i]
			kept := map[string]string{}
			for k, v := range fields {
				switch k {
				case "service_name": // 第三阶段删掉 InstallServiceName 后就没有这个字段了
				case "moox_event":
					rec.Event = v
					kept[k] = v
				default:
					rec.Fields = append(rec.Fields, Field{Key: k, Value: v})
					kept[k] = v
				}
			}
			slices.SortFunc(rec.Fields, func(a, b Field) int { return cmp.Compare(a.Key, b.Key) })
			if _, has := fields["service_name"]; has {
				if len(kept) == 0 {
					rec.noSvc -= int64(len(tail) + 1)
				} else {
					data, _ := json.Marshal(kept)
					rec.noSvc -= int64(len(tail) - len(data))
				}
			}
		}
	}
	return rec
}

// parseTailFields 解析行尾的 JSON 对象，值一律转成字符串（数字保留原文，对象与数组保留 JSON）。
func parseTailFields(s string) (map[string]string, bool) {
	if len(s) < 2 || s[0] != '{' || s[len(s)-1] != '}' {
		return nil, false
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &raw); err != nil {
		return nil, false
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		var str string
		if json.Unmarshal(v, &str) == nil {
			out[k] = str
		} else {
			out[k] = string(v)
		}
	}
	return out, true
}

// sampleSet 把各组件的样本按时间多路归并，边读边产出，不把整天读进内存。
type sampleSet struct {
	readers  []*sampleReader
	heads    sampleHeap
	probe    *traceProbe
	consumed sampleStats // 已经交出去的记录
}

type sampleHead struct {
	rec *sampleRecord
	r   *sampleReader
}

type sampleHeap []sampleHead

func (h sampleHeap) Len() int           { return len(h) }
func (h sampleHeap) Less(i, j int) bool { return h[i].rec.Time < h[j].rec.Time }
func (h sampleHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *sampleHeap) Push(x any)        { *h = append(*h, x.(sampleHead)) }
func (h *sampleHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// traceProbe 选一个用来按精确值查的追踪号：storage-view 在 after 之后开始的第一段带号的记录，并数出它的行数。
type traceProbe struct {
	after int64
	id    string
	count int
}

func (p *traceProbe) observe(rec *sampleRecord) {
	if p.id == "" && rec.newRun && rec.TraceID != "" && rec.Time >= p.after && strings.HasPrefix(rec.Stream, "storage-view@") {
		p.id = rec.TraceID
	}
	if p.id != "" && rec.TraceID == p.id {
		p.count++
	}
}

func openSampleSet(t *testing.T, dir string, seed uint64) *sampleSet {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*", "*.log.zst"))
	if err != nil || len(files) == 0 {
		t.Fatalf("样本目录 %s 下没有 <主机>/<组件>.log.zst：%v", dir, err)
	}
	set := &sampleSet{}
	for _, f := range files {
		host := filepath.Base(filepath.Dir(f))
		component := strings.TrimSuffix(filepath.Base(f), ".log.zst")
		r, err := openSampleReader(f, component+"@"+host, seed)
		if err != nil {
			t.Fatal(err)
		}
		set.readers = append(set.readers, r)
		rec, err := r.next()
		if err != nil {
			t.Fatal(err)
		}
		if rec != nil {
			set.heads = append(set.heads, sampleHead{rec: rec, r: r})
		}
	}
	heap.Init(&set.heads)
	t.Cleanup(func() {
		for _, r := range set.readers {
			r.close()
		}
	})
	return set
}

// peekTime 返回下一条记录的时间；读完时返回 false。
func (set *sampleSet) peekTime() (int64, bool) {
	if len(set.heads) == 0 {
		return 0, false
	}
	return set.heads[0].rec.Time, true
}

// next 按时间顺序返回下一条记录，读完返回 nil。
func (set *sampleSet) next() (*sampleRecord, error) {
	if len(set.heads) == 0 {
		return nil, nil
	}
	head := set.heads[0]
	rec, err := head.r.next()
	if err != nil {
		return nil, err
	}
	if rec != nil {
		set.heads[0].rec = rec
		heap.Fix(&set.heads, 0)
	} else {
		heap.Pop(&set.heads)
	}
	set.consumed.count(head.rec)
	if set.probe != nil {
		set.probe.observe(head.rec)
	}
	return head.rec, nil
}

// stats 返回读样本的计数（含为归并多读的一条）与已经交出去的记录的计数。
func (set *sampleSet) stats() sampleStats {
	st := set.consumed
	for _, r := range set.readers {
		st.add(&r.st)
	}
	return st
}

// replayEnv 是回放的环境变量。
type replayEnv struct {
	sample, workdir, mode, out string
	duration, from             time.Duration
	seed                       uint64
	keep                       bool
}

func loadReplayEnv(t *testing.T) replayEnv {
	env := replayEnv{
		sample:  os.Getenv("LOGCENTER_REPLAY_SAMPLE"),
		workdir: os.Getenv("LOGCENTER_REPLAY_WORKDIR"),
		mode:    strings.ToUpper(os.Getenv("LOGCENTER_REPLAY_MODE")),
		out:     os.Getenv("LOGCENTER_REPLAY_OUT"),
		keep:    os.Getenv("LOGCENTER_REPLAY_KEEP") == "1",
		seed:    1,
	}
	if env.sample == "" || env.workdir == "" || env.mode == "" {
		t.Skip("设 LOGCENTER_REPLAY_SAMPLE、LOGCENTER_REPLAY_WORKDIR、LOGCENTER_REPLAY_MODE 才运行回放")
	}
	parseDur := func(name string, def time.Duration) time.Duration {
		v := os.Getenv(name)
		if v == "" {
			return def
		}
		d, err := time.ParseDuration(v)
		if err != nil {
			t.Fatalf("%s 不是时长：%v", name, err)
		}
		return d
	}
	switch env.mode {
	case "A":
	case "B":
		env.duration = parseDur("LOGCENTER_REPLAY_DURATION", 2*time.Hour)
	case "C":
		env.duration = parseDur("LOGCENTER_REPLAY_DURATION", 24*time.Hour)
	default:
		t.Fatalf("LOGCENTER_REPLAY_MODE 只能是 A、B、C：%q", env.mode)
	}
	env.from = parseDur("LOGCENTER_REPLAY_FROM", 0)
	if v := os.Getenv("LOGCENTER_REPLAY_SEED"); v != "" {
		seed, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			t.Fatalf("LOGCENTER_REPLAY_SEED 不是整数：%v", err)
		}
		env.seed = seed
	}
	return env
}

func TestReplay(t *testing.T) {
	env := loadReplayEnv(t)
	root := filepath.Join(env.workdir, "replay-"+env.mode)
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if !env.keep {
		t.Cleanup(func() { os.RemoveAll(root) })
	}
	var report strings.Builder
	host, _ := os.Hostname()
	fmt.Fprintf(&report, "\n### %s 模式（%s，%s/%s，%d 核，Go %s，%s）\n\n", env.mode, host, runtime.GOOS, runtime.GOARCH,
		runtime.NumCPU(), runtime.Version(), time.Now().Format("2006-01-02 15:04 MST"))
	if _, err := os.Stat("/proc/self/statm"); err != nil && env.mode != "A" {
		fmt.Fprintf(&report, "注意：本机没有 /proc，下面逐次采样的 RSS 用 Go 运行时占用且未归还系统的内存估算，比真实 RSS 偏高；“进程 RSS 峰值（全程）”取自 getrusage，是真实值。\n\n")
	}
	switch env.mode {
	case "A":
		replayA(t, env, root, &report)
	case "B":
		replayB(t, env, root, &report)
	case "C":
		replayC(t, env, root, &report)
	}
	fmt.Print(report.String())
	if env.out != "" {
		f, err := os.OpenFile(env.out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.WriteString(report.String()); err != nil {
			t.Fatal(err)
		}
	}
}

func writeSampleSummary(w io.Writer, env replayEnv, st sampleStats, probe *traceProbe) {
	fmt.Fprintf(w, "样本：%d 行（解压后 %.1f MB），上报 %d 条；丢弃 DEBUG %d 条，续行 %d，解析不了整行当消息 %d，孤立续行 %d。"+
		"合成追踪号（种子 %d）：%d 条带号（%.1f%%）。按精确值查的号 `%s`（%d 行）。\n\n",
		st.lines, mb(st.fileBytes), st.records, st.debugDropped, st.continuations, st.unparsed, st.orphans,
		env.seed, st.traced, 100*float64(st.traced)/float64(max(st.records, 1)), probe.id, probe.count)
}

// benchScan 是 A、C 模式的单日扫描。
type benchScan struct {
	name   string
	conds  []Cond
	col    string
	accept func(string) bool
	want   int
}

func benchScans(st sampleStats, probe *traceProbe) []benchScan {
	contains := func(sub string) func(string) bool { return func(v string) bool { return strings.Contains(v, sub) } }
	return []benchScan{
		{name: "追踪号精确值", conds: []Cond{{Column: ColTraceID, Tokens: Tokens(probe.id)}}, col: ColTraceID,
			accept: func(v string) bool { return v == probe.id }, want: probe.count},
		{name: "event:=process_started", conds: []Cond{{Column: ColEvent, Tokens: Tokens(replayEvent)}}, col: ColEvent,
			accept: func(v string) bool { return v == replayEvent }, want: st.events},
		{name: "ASCII 子串 *" + replayASCII + "*", col: ColMsg, accept: contains(replayASCII), want: st.ascii},
		{name: "汉字子串 *" + replayHanRare + "*（少见）", conds: []Cond{{Column: ColMsg, Tokens: HanBigrams(replayHanRare)}}, col: ColMsg,
			accept: contains(replayHanRare), want: st.hanRare},
		{name: "汉字子串 *" + replayHanHot + "*（高频）", conds: []Cond{{Column: ColMsg, Tokens: HanBigrams(replayHanHot)}}, col: ColMsg,
			accept: contains(replayHanHot), want: st.hanHot},
	}
}

// runBenchScans 对一天跑各种扫描：先跑一遍预热并核对行数，再量 3 遍取中位数与最大值（热缓存）。
func runBenchScans(t *testing.T, w io.Writer, s *Storage, dayStart int64, scans []benchScan, title string) {
	t.Helper()
	fmt.Fprintf(w, "%s\n\n| 扫描 | 命中行 | 期望 | 耗时中位数 | 最长 | 块：共/读/按范围跳过/按条件跳过 | 目标 |\n| --- | --- | --- | --- | --- | --- | --- |\n", title)
	for _, sc := range scans {
		var durs []time.Duration
		var st ScanStats
		hits := 0
		for round := range 4 {
			hits = 0
			start := time.Now()
			var err error
			st, err = s.Scan(context.Background(), ScanRequest{Start: dayStart, End: dayStart + dayMillis, Conds: sc.conds, Columns: []string{sc.col}},
				func(b *BlockRows, i int) bool {
					if sc.accept(b.Value(sc.col, i)) {
						hits++
					}
					return true
				})
			if err != nil {
				t.Fatal(err)
			}
			if round > 0 {
				durs = append(durs, time.Since(start))
			}
		}
		if hits != sc.want {
			t.Errorf("%s：命中 %d 行，期望 %d 行", sc.name, hits, sc.want)
		}
		slices.Sort(durs)
		target := "≤ 3 秒"
		if len(sc.conds) > 0 && !strings.Contains(sc.name, "汉字") {
			target = "≤ 1 秒"
		}
		fmt.Fprintf(w, "| %s | %d | %d | %s | %s | %d/%d/%d/%d | %s |\n", sc.name, hits, sc.want, ms(durs[len(durs)/2]), ms(durs[len(durs)-1]),
			st.Blocks, st.BlocksRead, st.SkippedByRange, st.SkippedByCond, target)
	}
	fmt.Fprintln(w)
}

// writeLayout 写出 part 文件里各部分的字节，供调格式时参考。
func writeLayout(w io.Writer, s *Storage) {
	s.mu.Lock()
	var parts []*part
	for _, p := range s.partitions {
		parts = append(parts, p.parts...)
	}
	s.mu.Unlock()
	cols := map[string]int64{}
	kinds := map[string][3]int{}
	var blooms, timeSeq, index, meta, blocks int64
	for _, pt := range parts {
		var data int64
		for i := range pt.blocks {
			bh := &pt.blocks[i]
			blocks++
			timeSeq += int64(bh.timeSize + bh.seqSize)
			data += int64(bh.timeSize + bh.seqSize)
			for _, ch := range bh.cols {
				cols[ch.name] += int64(ch.size)
				data += int64(ch.size + ch.bloomSize)
				blooms += int64(ch.bloomSize)
				k := kinds[ch.name]
				k[ch.kind-1]++
				kinds[ch.name] = k
			}
		}
		index += pt.meta.Size - data
		meta += pt.size - pt.meta.Size
	}
	fmt.Fprintf(w, "part 的构成（%d 个 part、%d 个块）：布隆过滤器 %.2f MB，时间与序号列 %.2f MB，index.bin %.2f MB，meta.json %.3f MB；各列数据：\n\n",
		len(parts), blocks, mb(blooms), mb(timeSeq), mb(index), mb(meta))
	fmt.Fprintf(w, "| 列 | 数据 MB | 常量/字典/字符串 块数 |\n| --- | --- | --- |\n")
	names := slices.SortedFunc(func(yield func(string) bool) {
		for k := range kinds {
			if !yield(k) {
				return
			}
		}
	}, func(a, b string) int { return cmp.Compare(cols[b], cols[a]) })
	for _, name := range names {
		k := kinds[name]
		fmt.Fprintf(w, "| %s | %.2f | %d/%d/%d |\n", name, mb(cols[name]), k[0], k[1], k[2])
	}
	fmt.Fprintln(w)
}

// replayA：一次写完一整天，量压缩比、写入耗时（单核）与四种单日扫描。
func replayA(t *testing.T, env replayEnv, root string, w io.Writer) {
	set := openSampleSet(t, env.sample, env.seed)
	first, _ := set.peekTime()
	dayStart := dayNumber(first) * dayMillis
	set.probe = &traceProbe{after: dayStart + dayMillis/2}
	var rows []Row
	for {
		rec, err := set.next()
		if err != nil {
			t.Fatal(err)
		}
		if rec == nil {
			break
		}
		rows = append(rows, rec.Row)
	}
	st := set.stats()
	writeSampleSummary(w, env, st, set.probe)

	now := dayStart + dayMillis/2
	s, err := Open(root, Options{Now: func() time.Time { return time.UnixMilli(now) }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	prev := runtime.GOMAXPROCS(1)
	runtime.GC()
	cpu0 := cpuTime()
	start := time.Now()
	if err := s.Write(rows); err != nil {
		t.Fatal(err)
	}
	wall := time.Since(start)
	cpu := cpuTime() - cpu0
	rows = nil
	now = dayStart + dayMillis + 60_000
	if err := s.Maintain(); err != nil {
		t.Fatal(err)
	}
	if err := s.WaitMerges(); err != nil {
		t.Fatal(err)
	}
	ss := s.Stats()
	fmt.Fprintf(w, "| 指标 | 结果 | 目标 |\n| --- | --- | --- |\n")
	fmt.Fprintf(w, "| 写成 part 的耗时（GOMAXPROCS=1，编码、写文件、fsync） | 墙钟 %s，CPU %s | ≤ 60 秒 |\n", wall.Round(time.Millisecond), cpu.Round(time.Millisecond))
	fmt.Fprintf(w, "| part 总字节 | %.2f MB（%d 个 part） | — |\n", mb(ss.Size), len(ss.Partitions))
	fmt.Fprintf(w, "| 压缩比（原文去掉 service_name、加追踪号：%.1f MB） | %.2f 倍 | ≥ 5 倍 |\n", mb(st.noSvcBytes), float64(st.noSvcBytes)/float64(ss.Size))
	fmt.Fprintf(w, "| 压缩比（原文含 service_name、加追踪号：%.1f MB） | %.2f 倍 | — |\n\n", mb(st.origBytes), float64(st.origBytes)/float64(ss.Size))
	writeLayout(w, s)
	runBenchScans(t, w, s, dayStart, benchScans(st, set.probe), "单日扫描（合成一个 part 之后，GOMAXPROCS=1）：")
	runtime.GOMAXPROCS(prev)
}

// flushSample 是 B 模式一次落盘的耗时。
type flushSample struct {
	total, write, sync, rename time.Duration
}

// replayB：样本时间整体平移到当前时刻，按样本里的间隔原速回放，每 1 秒落盘，后台照常合并；每分钟记一次。
func replayB(t *testing.T, env replayEnv, root string, w io.Writer) {
	set := openSampleSet(t, env.sample, env.seed)
	first, _ := set.peekTime()
	from := dayNumber(first)*dayMillis + env.from.Milliseconds()
	skipBefore(t, set, from)

	var mu sync.Mutex
	var flushes []flushSample
	var merges []MergeInfo
	var pending FlushInfo
	s, err := Open(root, Options{
		OnFlush: func(f FlushInfo) {
			mu.Lock()
			pending.Write += f.Write
			pending.Sync += f.Sync
			pending.Rename += f.Rename
			mu.Unlock()
		},
		OnMerge: func(m MergeInfo) {
			mu.Lock()
			merges = append(merges, m)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	rss0 := rssNow()
	startReal := time.Now()
	shift := startReal.UnixMilli() - from
	fmt.Fprintf(w, "回放样本 [%s, %s)（东八区），时间整体平移 %s 到当前时刻；开始时进程 RSS %.1f MiB（含读样本的解码器）。\n\n",
		time.UnixMilli(from).In(sampleZone).Format("01-02 15:04"), time.UnixMilli(from+env.duration.Milliseconds()).In(sampleZone).Format("01-02 15:04"),
		time.Duration(shift)*time.Millisecond, mib(rss0))
	fmt.Fprintf(w, "| 分钟 | 活跃 part 峰值（最大分区，每次落盘后取） | 合并次数 | 合并最长 | 落盘次数 | 落盘总耗时 p50/p99/最长 | 写入 p99 | fsync p99 | 改名 p99 | CPU | RSS |\n")
	fmt.Fprintf(w, "| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |\n")

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var buf []Row
	var allFlushes []flushSample
	peakParts, minuteParts, minute, mergeSeen := 0, 0, 0, 0
	cpuMinute, cpuStart := cpuTime(), cpuTime()
	for range ticker.C {
		now := time.Now().UnixMilli()
		for {
			ts, ok := set.peekTime()
			if !ok || ts+shift > now || ts >= from+env.duration.Milliseconds() {
				break
			}
			rec, err := set.next()
			if err != nil {
				t.Fatal(err)
			}
			r := rec.Row
			r.Time += shift
			buf = append(buf, r)
		}
		if len(buf) > 0 {
			start := time.Now()
			if err := s.Write(buf); err != nil {
				t.Fatal(err)
			}
			total := time.Since(start)
			buf = buf[:0]
			mu.Lock()
			flushes = append(flushes, flushSample{total: total, write: pending.Write, sync: pending.Sync, rename: pending.Rename})
			pending = FlushInfo{}
			mu.Unlock()
			for _, p := range s.Stats().Partitions {
				minuteParts = max(minuteParts, p.Parts)
			}
			peakParts = max(peakParts, minuteParts)
		}
		elapsed := time.Since(startReal)
		if int(elapsed/time.Minute) > minute || elapsed >= env.duration {
			minute++
			mu.Lock()
			fl := flushes
			flushes = nil
			newMerges := merges[mergeSeen:]
			mergeSeen = len(merges)
			mu.Unlock()
			allFlushes = append(allFlushes, fl...)
			maxMerge := time.Duration(0)
			for _, m := range newMerges {
				maxMerge = max(maxMerge, m.Duration)
			}
			cpu := cpuTime()
			fmt.Fprintf(w, "| %d | %d | %d | %s | %d | %s/%s/%s | %s | %s | %s | %.2f%% | %.1f MiB |\n", minute, minuteParts, len(newMerges), ms(maxMerge), len(fl),
				ms(pct(fl, 50, func(f flushSample) time.Duration { return f.total })), ms(pct(fl, 99, func(f flushSample) time.Duration { return f.total })),
				ms(pct(fl, 100, func(f flushSample) time.Duration { return f.total })), ms(pct(fl, 99, func(f flushSample) time.Duration { return f.write })),
				ms(pct(fl, 99, func(f flushSample) time.Duration { return f.sync })), ms(pct(fl, 99, func(f flushSample) time.Duration { return f.rename })),
				100*float64(cpu-cpuMinute)/float64(time.Minute), mib(rssNow()))
			cpuMinute, minuteParts = cpu, 0
			if minute%60 == 0 {
				if err := s.Maintain(); err != nil {
					t.Fatal(err)
				}
			}
		}
		if elapsed >= env.duration {
			break
		}
	}
	elapsed := time.Since(startReal)
	cpuAvg := float64(cpuTime()-cpuStart) / float64(elapsed)
	mu.Lock()
	allMerges := slices.Clone(merges)
	mu.Unlock()
	mergeDur := make([]time.Duration, 0, len(allMerges))
	maxGen := 0
	for _, m := range allMerges {
		mergeDur = append(mergeDur, m.Duration)
		maxGen = max(maxGen, m.Gen)
	}
	slices.Sort(mergeDur)
	totals := make([]time.Duration, len(allFlushes))
	for i, f := range allFlushes {
		totals[i] = f.total
	}
	slices.Sort(totals)
	ss := s.Stats()
	fmt.Fprintf(w, "\n| 指标 | 结果 | 目标 |\n| --- | --- | --- |\n")
	fmt.Fprintf(w, "| 单个分区活跃 part 数的峰值（每次落盘后取） | %d | ≤ 64 |\n", peakParts)
	fmt.Fprintf(w, "| 单次合并耗时 p99（%d 次，最高到第 %d 代） | %s（最长 %s） | ≤ 2 秒 |\n", len(mergeDur), maxGen, ms(quantile(mergeDur, 99)), ms(quantile(mergeDur, 100)))
	fmt.Fprintf(w, "| 每次落盘的总耗时 p99（%d 次） | %s（p50 %s，最长 %s） | ≤ 200 毫秒 |\n", len(totals), ms(quantile(totals, 99)), ms(quantile(totals, 50)), ms(quantile(totals, 100)))
	fmt.Fprintf(w, "| 进程平均 CPU（单核的百分比，含读样本） | %.2f%% | ≤ 5%% |\n", 100*cpuAvg)
	fmt.Fprintf(w, "| 进程 RSS 峰值 | %.1f MiB | ≤ 256 MiB |\n", mib(rssPeak()))
	fmt.Fprintf(w, "| 写放大（合并写入 ÷ 落盘写入） | %.2f（%.2f MB ÷ %.2f MB） | — |\n\n", float64(ss.MergeBytes)/float64(max(ss.FlushBytes, 1)), mb(ss.MergeBytes), mb(ss.FlushBytes))
	st := set.stats()
	fmt.Fprintf(w, "回放了 %d 条记录（实际用时 %s）。\n\n", st.records, elapsed.Round(time.Second))
}

// skipBefore 丢掉时间早于 from 的记录。
func skipBefore(t *testing.T, set *sampleSet, from int64) {
	t.Helper()
	for {
		ts, ok := set.peekTime()
		if !ok || ts >= from {
			return
		}
		if _, err := set.next(); err != nil {
			t.Fatal(err)
		}
	}
}

// rssSampler 每 50 毫秒记一次进程 RSS，用来算每次合并期间的 RSS 峰值。
type rssSampler struct {
	mu      sync.Mutex
	samples []rssPoint
	stop    chan struct{}
	done    chan struct{}
}

type rssPoint struct {
	at  time.Time
	rss int64
}

func startRSSSampler() *rssSampler {
	r := &rssSampler{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(r.done)
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.stop:
				return
			case at := <-ticker.C:
				v := rssNow()
				r.mu.Lock()
				r.samples = append(r.samples, rssPoint{at: at, rss: v})
				r.mu.Unlock()
			}
		}
	}()
	return r
}

func (r *rssSampler) close() {
	close(r.stop)
	<-r.done
}

// peak 返回 [from, to] 之间采到的最大 RSS。
func (r *rssSampler) peak(from, to time.Time) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	peak := int64(0)
	for _, p := range r.samples {
		if !p.at.Before(from) && !p.at.After(to) {
			peak = max(peak, p.rss)
		}
	}
	return peak
}

type mergeRecord struct {
	MergeInfo
	end time.Time
	rss int64
}

// replayC：60 倍速回放，关 fsync，假时钟跟着样本时间走（每小时检查与零点合成都跟着加速），合并按真实时间尽快执行。
func replayC(t *testing.T, env replayEnv, root string, w io.Writer) {
	set := openSampleSet(t, env.sample, env.seed)
	first, _ := set.peekTime()
	dayStart := dayNumber(first) * dayMillis
	from := dayStart + env.from.Milliseconds()
	until := from + env.duration.Milliseconds()
	set.probe = &traceProbe{after: from + (until-from)/2}
	skipBefore(t, set, from)

	var fake atomic.Int64
	fake.Store(from)
	var mu sync.Mutex
	var merges []mergeRecord
	s, err := Open(root, Options{
		Now:    func() time.Time { return time.UnixMilli(fake.Load()) },
		NoSync: true,
		OnMerge: func(m MergeInfo) {
			mu.Lock()
			merges = append(merges, mergeRecord{MergeInfo: m, end: time.Now()})
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	sampler := startRSSSampler()
	defer sampler.close()

	rss0 := rssNow()
	fmt.Fprintf(w, "回放样本 [%s, %s)（东八区），60 倍速，关 fsync，假时钟；开始时进程 RSS %.1f MiB（含读样本的解码器）。\n\n",
		time.UnixMilli(from).In(sampleZone).Format("01-02 15:04"), time.UnixMilli(until).In(sampleZone).Format("01-02 15:04"), mib(rss0))

	type hourStat struct{ peak, merges int }
	hours := map[int64]*hourStat{}
	startReal := time.Now()
	var buf []Row
	for ts := from; ts < until; ts += 1000 {
		for {
			next, ok := set.peekTime()
			if !ok || next >= ts+1000 {
				break
			}
			rec, err := set.next()
			if err != nil {
				t.Fatal(err)
			}
			buf = append(buf, rec.Row)
		}
		fake.Store(ts + 1000)
		if len(buf) > 0 {
			if err := s.Write(buf); err != nil {
				t.Fatal(err)
			}
			buf = buf[:0]
		}
		hour := (ts - dayStart) / 3600_000
		hs := hours[hour]
		if hs == nil {
			hs = &hourStat{}
			hours[hour] = hs
		}
		for _, p := range s.Stats().Partitions {
			hs.peak = max(hs.peak, p.Parts)
		}
		// 跨进第二天的那次每小时检查留到循环之后显式做：在这里做会把当天整体合成掉，“零点合成之前”的扫描就量不到多 part 的形态
		if (ts+1000-dayStart)%3600_000 == 0 && ts+1000 < dayStart+dayMillis {
			if err := s.Maintain(); err != nil {
				t.Fatal(err)
			}
		}
		if ahead := time.Duration(ts+1000-from)*time.Millisecond/60 - time.Since(startReal); ahead > 0 {
			time.Sleep(ahead)
		}
	}
	replayElapsed := time.Since(startReal)
	if err := s.WaitMerges(); err != nil {
		t.Fatal(err)
	}
	beforeMidnight := s.Stats()
	st := set.stats()
	writeSampleSummary(w, env, st, set.probe)
	ssBefore := beforeMidnight
	dayParts := 0
	for _, p := range ssBefore.Partitions {
		dayParts = max(dayParts, p.Parts)
	}
	scans := benchScans(st, set.probe)
	runBenchScans(t, w, s, dayStart, scans, fmt.Sprintf("零点合成之前（当天的真实形态：%d 个 part）的单日扫描：", dayParts))

	// 跨零点：每小时检查把这一天整体合成一个。先把上面扫描占的内存还给系统，免得算进合成期间的 RSS
	debug.FreeOSMemory()
	fake.Store(dayStart + dayMillis + 30_000)
	midnight := time.Now()
	if err := s.Maintain(); err != nil {
		t.Fatal(err)
	}
	if err := s.WaitMerges(); err != nil {
		t.Fatal(err)
	}
	midnightDur := time.Since(midnight)
	ss := s.Stats()
	runBenchScans(t, w, s, dayStart, scans, "零点合成之后（1 个 part）的单日扫描：")

	mu.Lock()
	all := slices.Clone(merges)
	mu.Unlock()
	for i := range all {
		m := &all[i]
		// 采样间隔 50 毫秒，前后各放宽 60 毫秒，短合并也能取到样本
		m.rss = sampler.peak(m.end.Add(-m.Duration-60*time.Millisecond), m.end.Add(60*time.Millisecond))
	}
	fmt.Fprintf(w, "全天 part 数变化（每个假时钟小时内、每次落盘后的最大分区 part 数）与合并：\n\n| 小时（UTC） | 活跃 part 峰值 | 合并次数 | 合并写入 MB | 最长合并 |\n| --- | --- | --- | --- | --- |\n")
	for _, h := range slices.Sorted(func(yield func(int64) bool) {
		for k := range hours {
			if !yield(k) {
				return
			}
		}
	}) {
		var n int
		var bytes int64
		var longest time.Duration
		hourStart := startReal.Add(time.Duration(h*3600_000-(from-dayStart)) * time.Millisecond / 60)
		hourEnd := hourStart.Add(time.Minute)
		for _, m := range all {
			if !m.end.Before(hourStart) && m.end.Before(hourEnd) {
				n++
				bytes += m.WriteBytes
				longest = max(longest, m.Duration)
			}
		}
		fmt.Fprintf(w, "| %02d | %d | %d | %.2f | %s |\n", h, hours[h].peak, n, mb(bytes), ms(longest))
	}
	fmt.Fprintf(w, "\n各代合并汇总：\n\n| 来源代 → 新代 | 次数 | 合并写入 MB | 耗时中位数 | 最长 | 期间 RSS 峰值 |\n| --- | --- | --- | --- | --- | --- |\n")
	type genKey struct {
		from, to int
		full     bool
	}
	groups := map[genKey][]mergeRecord{}
	for _, m := range all {
		k := genKey{m.FromGen, m.Gen, m.Full}
		groups[k] = append(groups[k], m)
	}
	keys := slices.SortedFunc(func(yield func(genKey) bool) {
		for k := range groups {
			if !yield(k) {
				return
			}
		}
	}, func(a, b genKey) int {
		if a.full != b.full {
			if a.full {
				return 1
			}
			return -1
		}
		return cmp.Compare(a.from, b.from)
	})
	var mergeTotal, fullBytes int64
	for _, k := range keys {
		g := groups[k]
		var bytes, rss int64
		durs := make([]time.Duration, 0, len(g))
		for _, m := range g {
			bytes += m.WriteBytes
			rss = max(rss, m.rss)
			durs = append(durs, m.Duration)
		}
		slices.Sort(durs)
		name := fmt.Sprintf("%d → %d", k.from, k.to)
		if k.full {
			name = fmt.Sprintf("零点整天合成（最大来源代 %d → %d）", k.from, k.to)
			fullBytes += bytes
		}
		mergeTotal += bytes
		fmt.Fprintf(w, "| %s | %d | %.2f | %s | %s | %.1f MiB |\n", name, len(g), mb(bytes), ms(quantile(durs, 50)), ms(quantile(durs, 100)), mib(rss))
	}
	fmt.Fprintf(w, "\n较大的合并（第 2 代起与整天合成）：\n\n| 结束时间 | 类型 | 来源数 | 行数 | 读 MB | 写 MB | 耗时 | 期间 RSS 峰值 |\n| --- | --- | --- | --- | --- | --- | --- | --- |\n")
	var biggest, full *mergeRecord // 当天最大的一次按代合并（来源代最高、写得最多的那次）与零点整天合成
	for i := range all {
		m := &all[i]
		if m.Full {
			full = m
		} else if biggest == nil || m.FromGen > biggest.FromGen || (m.FromGen == biggest.FromGen && m.WriteBytes > biggest.WriteBytes) {
			biggest = m
		}
		if m.FromGen < 2 && !m.Full {
			continue
		}
		kind := fmt.Sprintf("%d → %d", m.FromGen, m.Gen)
		if m.Full {
			kind = "零点整天合成"
		}
		fmt.Fprintf(w, "| +%s | %s | %d | %d | %.2f | %.2f | %s | %.1f MiB |\n", m.end.Sub(startReal).Round(time.Second), kind, m.Sources, m.Rows,
			mb(m.ReadBytes), mb(m.WriteBytes), ms(m.Duration), mib(m.rss))
	}
	describe := func(m *mergeRecord) string {
		if m == nil {
			return "没有"
		}
		return fmt.Sprintf("第 %d → %d 代，%d 行，%s，%.1f MiB", m.FromGen, m.Gen, m.Rows, ms(m.Duration), mib(m.rss))
	}
	flushBytes := ss.FlushBytes
	fmt.Fprintf(w, "\n| 指标 | 结果 | 目标 |\n| --- | --- | --- |\n")
	fmt.Fprintf(w, "| 写放大（全天合并写入 ÷ 落盘写入，含零点合成） | %.2f（%.2f MB ÷ %.2f MB） | ≤ 10 |\n", float64(mergeTotal)/float64(max(flushBytes, 1)), mb(mergeTotal), mb(flushBytes))
	fmt.Fprintf(w, "| 写放大（不含零点合成） | %.2f | — |\n", float64(mergeTotal-fullBytes)/float64(max(flushBytes, 1)))
	fmt.Fprintf(w, "| 当天最大一次按代合并的耗时与期间 RSS 峰值 | %s | ≤ 30 秒，≤ 256 MiB |\n", describe(biggest))
	fmt.Fprintf(w, "| 零点整天合成的耗时与期间 RSS 峰值 | %s | ≤ 30 秒，≤ 256 MiB |\n", describe(full))
	fmt.Fprintf(w, "| 零点前分区 part 数 → 合成后 | %d → %d | 合成后 1 个 |\n", dayParts, ss.Partitions[0].Parts)
	fmt.Fprintf(w, "| 合成后 part 总字节、压缩比（去掉 service_name 的口径） | %.2f MB，%.2f 倍 | ≥ 5 倍 |\n", mb(ss.Size), float64(st.noSvcBytes)/float64(ss.Size))
	fmt.Fprintf(w, "| 进程 RSS 峰值（全程） | %.1f MiB | — |\n\n", mib(rssPeak()))
	fmt.Fprintf(w, "回放用时 %s（%d 条记录），零点合成用时 %s。\n\n", replayElapsed.Round(time.Second), st.records, midnightDur.Round(time.Millisecond))
}

func mb(n int64) float64  { return float64(n) / 1e6 }
func mib(n int64) float64 { return float64(n) / (1 << 20) }

func ms(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%.1f ms", float64(d)/float64(time.Millisecond))
	}
	return fmt.Sprintf("%.2f s", d.Seconds())
}

// quantile 取已排序 durs 的 q 分位（q=100 为最大值）。
func quantile(durs []time.Duration, q int) time.Duration {
	if len(durs) == 0 {
		return 0
	}
	i := (len(durs)*q + 99) / 100
	return durs[min(max(i-1, 0), len(durs)-1)]
}

func pct(fl []flushSample, q int, get func(flushSample) time.Duration) time.Duration {
	durs := make([]time.Duration, len(fl))
	for i, f := range fl {
		durs[i] = get(f)
	}
	slices.Sort(durs)
	return quantile(durs, q)
}

// cpuTime 返回进程累计的用户态加内核态 CPU 时间。
func cpuTime() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// rssNow 返回进程当前的 RSS：Linux 读 /proc/self/statm；其他系统用 Go 运行时向系统要的内存减去已归还的部分近似。
func rssNow() int64 {
	if data, err := os.ReadFile("/proc/self/statm"); err == nil {
		fields := strings.Fields(string(data))
		if len(fields) > 1 {
			if pages, err := strconv.ParseInt(fields[1], 10, 64); err == nil {
				return pages * int64(os.Getpagesize())
			}
		}
	}
	samples := []metrics.Sample{{Name: "/memory/classes/total:bytes"}, {Name: "/memory/classes/heap/released:bytes"}}
	metrics.Read(samples)
	return int64(samples[0].Value.Uint64() - samples[1].Value.Uint64())
}

// rssPeak 返回进程 RSS 的峰值（getrusage 的 maxrss：Linux 以 KB 计，macOS 以字节计）。
func rssPeak() int64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	if runtime.GOOS == "linux" {
		return ru.Maxrss * 1024
	}
	return ru.Maxrss
}
