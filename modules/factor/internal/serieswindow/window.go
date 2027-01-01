// Package serieswindow 是因子引擎内存里的列式滑动窗口（设计第 4 节）：每个数据源一份，按序列（标的 × series_tag）
// 保存最近 Lookback 根的数值字段，本地数据连续，所以序列的时间轴由起点和步长隐含，不存时间数组，也没有缺行。
//
// 每个序列的数组容量 = Lookback + 余量：追加只写余量、最旧的一根自然移出可见范围；余量用尽时复制成新一代数组再切换，
// 旧一代留给仍在读取的租约，由 GC 回收。读租约（Acquire）只是在加锁时抓取各序列的切片头，之后无锁读取，
// 追加与换代都不会改动租约可见范围内的数据。
package serieswindow

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/seriesstore"
	"github.com/mooyang-code/moox/packages/factorexpr/panel"
)

// FilledColumn 是表达式里可以引用的虚拟列：该行是填充行时为 1，否则为 0（设计 3.4）。
const FilledColumn = panel.FilledColumn

var (
	// ErrDiscontinuous 表示追加的行与窗口末尾不连续，调用方应当重新载入该标的。
	ErrDiscontinuous = errors.New("追加的行与窗口末尾不连续")
	// ErrSchemaChanged 表示数据集字段变了，需要重新载入整个窗口。
	ErrSchemaChanged = errors.New("数据集字段已变化，窗口需要重新载入")
)

// Config 是一个数据源窗口的参数。
type Config struct {
	Source seriesstore.Source
	// Lookback 是窗口保留的根数（任务内各因子的最大回看根数）。
	Lookback int
	// Headroom 是数组余量的根数；0 取 max(Lookback/4, 16)。
	Headroom int
}

type seriesKey struct{ subject, tag string }

type series struct {
	cols   [][]float64
	filled []bool
	start  int   // 第一个可见行在数组里的下标
	n      int   // 可见行数
	end    int64 // 最后一个可见行的时间（UTC 秒）
}

// Window 是一个数据源的内存窗口。
type Window struct {
	cfg    Config
	step   int64
	cap    int
	fields []string // 窗口里的数值字段，顺序固定
	index  map[string]int

	mu        sync.RWMutex
	series    map[seriesKey]*series
	bySubject map[string][]string // 标的 -> 排好序的 tag

	// 读租约的观测（设计 4.1「读租约」）：租约只能覆盖单次计算，长期持有会让旧一代数组一直驻留。
	leases     atomic.Int64
	peakHeld   atomic.Int64 // 释放过的租约里持有最久的一次（纳秒）
	warnAfter  time.Duration
	onSlowHold func(held time.Duration)
}

// SetLeaseWarn 设置租约持有时长的告警：释放时持有超过 after 就调用 fn。窗口建好后、开始计算前调用一次。
func (w *Window) SetLeaseWarn(after time.Duration, fn func(held time.Duration)) {
	w.warnAfter, w.onSlowHold = after, fn
}

// New 创建窗口。fields 是要保留的数值字段（INT、BOOL 转成 float64）。
func New(cfg Config, stepSeconds int64, fields []string) (*Window, error) {
	if cfg.Lookback < 1 {
		return nil, fmt.Errorf("窗口回看根数必须为正数，得到 %d", cfg.Lookback)
	}
	if stepSeconds <= 0 {
		return nil, errors.New("窗口步长必须为正数")
	}
	if cfg.Headroom <= 0 {
		cfg.Headroom = max(cfg.Lookback/4, 16)
	}
	w := &Window{cfg: cfg, step: stepSeconds, cap: cfg.Lookback + cfg.Headroom, fields: append([]string(nil), fields...), index: map[string]int{},
		series: map[seriesKey]*series{}, bySubject: map[string][]string{}}
	for i, name := range fields {
		if _, dup := w.index[name]; dup {
			return nil, fmt.Errorf("窗口字段 %q 重复", name)
		}
		w.index[name] = i
	}
	return w, nil
}

// NumericFields 从数据集字段表里取出能放进窗口的数值字段名。
func NumericFields(fields []seriesstore.Field) []string {
	var out []string
	for _, f := range fields {
		switch f.Type {
		case seriesstore.TypeFloat64, seriesstore.TypeInt64, seriesstore.TypeBool:
			out = append(out, f.Name)
		}
	}
	return out
}

// Source 返回窗口对应的数据源。
func (w *Window) Source() seriesstore.Source { return w.cfg.Source }

// Lookback 返回窗口保留的根数。
func (w *Window) Lookback() int { return w.cfg.Lookback }

// Fields 返回窗口保留的数值字段。
func (w *Window) Fields() []string { return append([]string(nil), w.fields...) }

// BytesPerSeries 估算一个序列占用的内存：数值列 + 填充标记，按数组容量计。
func BytesPerSeries(lookback, headroom, numericFields int) int64 {
	if headroom <= 0 {
		headroom = max(lookback/4, 16)
	}
	return int64(lookback+headroom) * int64(numericFields*8+1)
}

// Stats 是窗口的实际占用。
type Stats struct {
	Series int
	Rows   int
	Bytes  int64
	// Leases 是现在还没释放的读租约数；PeakLeaseHeld 是释放过的租约里持有最久的一次。
	Leases        int
	PeakLeaseHeld time.Duration
}

// Stats 返回窗口当前的序列数、行数与占用字节数。
func (w *Window) Stats() Stats {
	w.mu.RLock()
	defer w.mu.RUnlock()
	st := Stats{Series: len(w.series), Leases: int(w.leases.Load()), PeakLeaseHeld: time.Duration(w.peakHeld.Load())}
	for _, s := range w.series {
		st.Rows += s.n
		st.Bytes += int64(cap(s.filled)) * int64(len(w.fields)*8+1)
	}
	return st
}

// FilledRuns 返回窗口内最长连续填充行不少于 minRows 的标的及其连续填充的根数（一个标的有多个 series_tag 时取最长的）。
// 用来发现长缺口：缺失行只在之后有真实数据时才写，所以长缺口出现在窗口中间，直到滚出窗口之前填充值一直参与计算（设计 3.4）。
func (w *Window) FilledRuns(minRows int) map[string]int {
	w.mu.RLock()
	defer w.mu.RUnlock()
	out := map[string]int{}
	for key, s := range w.series {
		run, longest := 0, 0
		for i := s.start; i < s.start+s.n; i++ {
			if s.filled[i] {
				run++
				longest = max(longest, run)
			} else {
				run = 0
			}
		}
		if longest >= minRows && longest > out[key.subject] {
			out[key.subject] = longest
		}
	}
	return out
}

// Subjects 返回窗口里有数据的标的（已排序）。
func (w *Window) Subjects() []string {
	w.mu.RLock()
	defer w.mu.RUnlock()
	out := make([]string, 0, len(w.bySubject))
	for subject := range w.bySubject {
		out = append(out, subject)
	}
	sort.Strings(out)
	return out
}

// Has 报告窗口里是否有该标的。
func (w *Window) Has(subject string) bool {
	w.mu.RLock()
	defer w.mu.RUnlock()
	_, ok := w.bySubject[subject]
	return ok
}

// Latest 返回标的在窗口里最新一根的时间（各序列取最大）。
func (w *Window) Latest(subject string) (time.Time, bool) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	tags, ok := w.bySubject[subject]
	if !ok {
		return time.Time{}, false
	}
	var end int64
	for _, tag := range tags {
		end = max(end, w.series[seriesKey{subject, tag}].end)
	}
	return time.Unix(end, 0).UTC(), true
}

// ---------------------------------------------------------------- 载入

// Retain 只保留名单里的标的，其余标的的序列从窗口里移除（标的被移出任务之后释放它们占的内存，设计 6.2）。返回移除的标的数。
// 已经抓到的读租约不受影响，数组由 GC 在租约释放后回收。
func (w *Window) Retain(subjects []string) int {
	keep := make(map[string]struct{}, len(subjects))
	for _, s := range subjects {
		keep[s] = struct{}{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	removed := 0
	for subject, tags := range w.bySubject {
		if _, ok := keep[subject]; ok {
			continue
		}
		for _, tag := range tags {
			delete(w.series, seriesKey{subject, tag})
		}
		delete(w.bySubject, subject)
		removed++
	}
	return removed
}

// Load 从本地存储载入标的各序列最近 Lookback 根；已有的序列整体替换。没有本地数据的标的不在窗口里。
func (w *Window) Load(ctx context.Context, store *seriesstore.Store, subjects []string) error {
	workers := min(max(runtime.GOMAXPROCS(0), 1), 8)
	type result struct {
		subject string
		built   map[string]*series
		err     error
	}
	jobs := make(chan string)
	results := make(chan result, len(subjects))
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for subject := range jobs {
				built, err := w.build(ctx, store, subject)
				results <- result{subject: subject, built: built, err: err}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for _, subject := range subjects {
			select {
			case jobs <- subject:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() { wg.Wait(); close(results) }()
	var firstErr error
	var done []result
	for r := range results {
		if r.err != nil && firstErr == nil {
			firstErr = r.err
		}
		done = append(done, r)
	}
	if firstErr != nil {
		return firstErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, r := range done {
		w.replaceSubjectLocked(r.subject, r.built)
	}
	return nil
}

// Reload 重新载入一个标的（修正覆盖了窗口里的区间之后）。
func (w *Window) Reload(ctx context.Context, store *seriesstore.Store, subject string) error {
	return w.Load(ctx, store, []string{subject})
}

// build 读出标的最近 Lookback 根并按序列放进数组。
func (w *Window) build(ctx context.Context, store *seriesstore.Store, subject string) (map[string]*series, error) {
	b, ok, err := store.Bounds(w.cfg.Source, subject)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	from := b.Latest.Add(-time.Duration(int64(w.cfg.Lookback-1)*w.step) * time.Second)
	if from.Before(b.Earliest) {
		from = b.Earliest
	}
	got, err := store.ReadRange(ctx, w.cfg.Source, []string{subject}, from, b.Latest.Add(time.Second))
	if err != nil {
		return nil, err
	}
	cols := got[subject]
	if cols == nil {
		return nil, nil
	}
	return w.fromColumns(subject, cols)
}

// fromColumns 把一批（按时间、标签排序的）行拆成各序列的数组。
func (w *Window) fromColumns(subject string, cols *seriesstore.Columns) (map[string]*series, error) {
	byTag := map[string][]int{}
	for i := 0; i < cols.Len(); i++ {
		byTag[cols.Tags[i]] = append(byTag[cols.Tags[i]], i)
	}
	out := make(map[string]*series, len(byTag))
	fieldIdx := make([]int, len(w.fields))
	for i, name := range w.fields {
		fieldIdx[i] = cols.FieldIndex(name)
	}
	for tag, rows := range byTag {
		if len(rows) > w.cfg.Lookback {
			rows = rows[len(rows)-w.cfg.Lookback:]
		}
		s := &series{cols: make([][]float64, len(w.fields)), filled: make([]bool, w.cap)}
		for i := range s.cols {
			s.cols[i] = make([]float64, w.cap)
		}
		for r, row := range rows {
			if r > 0 && cols.Times[row]-cols.Times[rows[r-1]] != w.step {
				return nil, fmt.Errorf("%s/%s 的本地数据在 %s 之后不连续", w.cfg.Source, subject, w.cfg.Source.Format(time.Unix(cols.Times[rows[r-1]], 0)))
			}
			w.putRow(s, r, cols, row, fieldIdx)
		}
		s.start, s.n, s.end = 0, len(rows), cols.Times[rows[len(rows)-1]]
		out[tag] = s
	}
	return out, nil
}

// putRow 把 cols 的第 row 行写到 s 的数组下标 at。
func (w *Window) putRow(s *series, at int, cols *seriesstore.Columns, row int, fieldIdx []int) {
	for i, fi := range fieldIdx {
		v := math.NaN()
		if fi >= 0 && !cols.Cols[fi].Null[row] {
			switch cols.Fields[fi].Type {
			case seriesstore.TypeFloat64:
				v = cols.Cols[fi].F[row]
			case seriesstore.TypeInt64, seriesstore.TypeBool:
				v = float64(cols.Cols[fi].I[row])
			}
		}
		s.cols[i][at] = v
	}
	s.filled[at] = cols.Filled[row]
}

func (w *Window) replaceSubjectLocked(subject string, built map[string]*series) {
	for _, tag := range w.bySubject[subject] {
		delete(w.series, seriesKey{subject, tag})
	}
	delete(w.bySubject, subject)
	if len(built) == 0 {
		return
	}
	tags := make([]string, 0, len(built))
	for tag, s := range built {
		w.series[seriesKey{subject, tag}] = s
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	w.bySubject[subject] = tags
}

// Drop 从窗口移除标的。
func (w *Window) Drop(subject string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.replaceSubjectLocked(subject, nil)
}

// ---------------------------------------------------------------- 追加

// Append 把紧接着窗口末尾的新行追加进标的各序列（同步器写盘之后调用）。rows 按（时间、标签）排序、各序列连续。
// 序列还不在窗口里、或第一行与末尾不连续时返回 ErrDiscontinuous，调用方改用 Reload。
func (w *Window) Append(subject string, rows *seriesstore.Columns) error {
	if rows.Len() == 0 {
		return nil
	}
	for _, name := range w.fields {
		if rows.FieldIndex(name) < 0 {
			return ErrSchemaChanged
		}
	}
	for _, f := range rows.Fields {
		numeric := f.Type == seriesstore.TypeFloat64 || f.Type == seriesstore.TypeInt64 || f.Type == seriesstore.TypeBool
		if _, known := w.index[f.Name]; numeric && !known {
			return ErrSchemaChanged
		}
	}
	fieldIdx := make([]int, len(w.fields))
	for i, name := range w.fields {
		fieldIdx[i] = rows.FieldIndex(name)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	// 先整体检查连续性，再写：失败时窗口保持原样。
	last := map[string]int64{}
	for i := 0; i < rows.Len(); i++ {
		tag := rows.Tags[i]
		s := w.series[seriesKey{subject, tag}]
		if s == nil {
			return ErrDiscontinuous
		}
		prev, seen := last[tag]
		if !seen {
			prev = s.end
		}
		if rows.Times[i] != prev+w.step {
			return ErrDiscontinuous
		}
		last[tag] = rows.Times[i]
	}
	for i := 0; i < rows.Len(); i++ {
		s := w.series[seriesKey{subject, rows.Tags[i]}]
		if s.start+s.n == w.cap {
			s = w.compactLocked(subject, rows.Tags[i], s)
		}
		w.putRow(s, s.start+s.n, rows, i, fieldIdx)
		if s.n < w.cfg.Lookback {
			s.n++
		} else {
			s.start++
		}
		s.end = rows.Times[i]
	}
	return nil
}

// compactLocked 余量用尽：把可见的行复制到新一代数组的开头并切换，旧一代留给仍在读取的租约。
func (w *Window) compactLocked(subject, tag string, old *series) *series {
	fresh := &series{cols: make([][]float64, len(old.cols)), filled: make([]bool, w.cap), n: old.n, end: old.end}
	for i := range old.cols {
		fresh.cols[i] = make([]float64, w.cap)
		copy(fresh.cols[i], old.cols[i][old.start:old.start+old.n])
	}
	copy(fresh.filled, old.filled[old.start:old.start+old.n])
	w.series[seriesKey{subject, tag}] = fresh
	return fresh
}

// ---------------------------------------------------------------- 读租约

// SeriesView 是一个序列在租约时刻的只读视图；切片指向窗口的数组，窗口之后的追加与换代不会改动其中的数据。
type SeriesView struct {
	Subject, Tag string
	Start        int64 // 第一个可见行的时间（UTC 秒）
	N            int
	Cols         [][]float64 // 与 View.Fields 一一对应，长度都是 N；null 是 NaN
	Filled       []bool
}

// End 返回最后一个可见行的时间。
func (s SeriesView) End(step int64) int64 { return s.Start + int64(s.N-1)*step }

// RealRowAt 报告序列在 atSec 那一根有没有真实的源行：有这一行、不是填充行、至少一个数值字段不是 NaN。
// 填充行是同步补上的缺失周期（OHLC 取上一根收盘、成交量为 0），不算这一期到了；真实行到达后会替换填充行。
// 回放与连续水位共用这一口径。
func (s SeriesView) RealRowAt(step, atSec int64) bool {
	if s.N == 0 || atSec < s.Start || atSec > s.End(step) || (atSec-s.Start)%step != 0 {
		return false
	}
	i := (atSec - s.Start) / step
	if int(i) < len(s.Filled) && s.Filled[i] {
		return false
	}
	for _, col := range s.Cols {
		if !math.IsNaN(col[i]) {
			return true
		}
	}
	return false
}

// View 是一次读租约抓到的列式数据：各标的的序列（已按标签排序）。
type View struct {
	Step      int64
	Fields    []string
	fieldIdx  map[string]int
	bySubject map[string][]SeriesView

	// win 与 acquired 只在来自窗口的租约上有值；Release 之后清空。
	win      *Window
	acquired time.Time
	released atomic.Bool
}

// Release 结束这次读租约，调用方在用完视图（本次计算结束）后调用，可重复调用。
// 持有超过 SetLeaseWarn 设置的时长会触发告警回调。来自磁盘读取的视图没有租约，调用无效果。
func (v *View) Release() {
	if v == nil || v.win == nil || !v.released.CompareAndSwap(false, true) {
		return
	}
	w := v.win
	held := time.Since(v.acquired)
	w.leases.Add(-1)
	for {
		peak := w.peakHeld.Load()
		if int64(held) <= peak || w.peakHeld.CompareAndSwap(peak, int64(held)) {
			break
		}
	}
	if w.warnAfter > 0 && held > w.warnAfter && w.onSlowHold != nil {
		w.onSlowHold(held)
	}
}

// Acquire 抓取标的各序列截至 endSec（含）的视图。窗口里没有的标的不在视图里。
func (w *Window) Acquire(subjects []string, endSec int64) *View {
	v := &View{Step: w.step, Fields: w.fields, fieldIdx: w.index, bySubject: make(map[string][]SeriesView, len(subjects)), win: w, acquired: time.Now()}
	w.leases.Add(1)
	w.mu.RLock()
	defer w.mu.RUnlock()
	for _, subject := range subjects {
		for _, tag := range w.bySubject[subject] {
			s := w.series[seriesKey{subject, tag}]
			n := s.n
			if s.end > endSec {
				n -= int((s.end - endSec) / w.step)
			}
			if n <= 0 {
				continue
			}
			sv := SeriesView{Subject: subject, Tag: tag, Start: s.end - int64(s.n-1)*w.step, N: n, Filled: s.filled[s.start : s.start+n]}
			sv.Cols = make([][]float64, len(s.cols))
			for i := range s.cols {
				sv.Cols[i] = s.cols[i][s.start : s.start+n]
			}
			v.bySubject[subject] = append(v.bySubject[subject], sv)
		}
	}
	return v
}

// FromColumns 用一次本地读取的结果构造视图（补算、重算、回放预热读磁盘区间时用）；每个标的的行按（时间、标签）排序，
// 各序列必须连续。fields 是要放进视图的数值字段。
func FromColumns(src seriesstore.Source, stepSeconds int64, fields []string, cols map[string]*seriesstore.Columns) (*View, error) {
	w := &Window{step: stepSeconds, fields: fields, index: map[string]int{}, cfg: Config{Source: src, Lookback: math.MaxInt32}}
	for i, name := range fields {
		w.index[name] = i
	}
	v := &View{Step: stepSeconds, Fields: fields, fieldIdx: w.index, bySubject: make(map[string][]SeriesView, len(cols))}
	fieldIdx := func(c *seriesstore.Columns) []int {
		idx := make([]int, len(fields))
		for i, name := range fields {
			idx[i] = c.FieldIndex(name)
		}
		return idx
	}
	for subject, c := range cols {
		byTag := map[string][]int{}
		for i := 0; i < c.Len(); i++ {
			byTag[c.Tags[i]] = append(byTag[c.Tags[i]], i)
		}
		tags := make([]string, 0, len(byTag))
		for tag := range byTag {
			tags = append(tags, tag)
		}
		sort.Strings(tags)
		idx := fieldIdx(c)
		for _, tag := range tags {
			rows := byTag[tag]
			s := &series{cols: make([][]float64, len(fields)), filled: make([]bool, len(rows))}
			for i := range s.cols {
				s.cols[i] = make([]float64, len(rows))
			}
			for r, row := range rows {
				if r > 0 && c.Times[row]-c.Times[rows[r-1]] != stepSeconds {
					return nil, fmt.Errorf("标的 %s 序列 %q 的本地数据在 %s 之后不连续", subject, tag, src.Format(time.Unix(c.Times[rows[r-1]], 0)))
				}
				w.putRow(s, r, c, row, idx)
			}
			sv := SeriesView{Subject: subject, Tag: tag, Start: c.Times[rows[0]], N: len(rows), Filled: s.filled, Cols: s.cols}
			v.bySubject[subject] = append(v.bySubject[subject], sv)
		}
	}
	return v, nil
}

// Subjects 返回视图里的标的（已排序）。
func (v *View) Subjects() []string {
	out := make([]string, 0, len(v.bySubject))
	for subject := range v.bySubject {
		out = append(out, subject)
	}
	sort.Strings(out)
	return out
}

// Series 返回标的的各序列（按标签排序）。
func (v *View) Series(subject string) []SeriesView { return v.bySubject[subject] }

// Len 是视图里的序列总数。
func (v *View) Len() int {
	n := 0
	for _, s := range v.bySubject {
		n += len(s)
	}
	return n
}

// FieldIndex 返回数值字段在 SeriesView.Cols 里的下标。
func (v *View) FieldIndex(name string) (int, bool) {
	i, ok := v.fieldIdx[name]
	return i, ok
}

// Latest 返回标的各序列最新一根的时间（取最大）。
func (v *View) Latest(subject string) (int64, bool) {
	series := v.bySubject[subject]
	if len(series) == 0 {
		return 0, false
	}
	end := series[0].End(v.Step)
	for _, s := range series[1:] {
		end = max(end, s.End(v.Step))
	}
	return end, true
}

// Truncate 返回截至 endSec（含）的视图，每个序列最多保留最后 keep 根（keep <= 0 不限）；切片共用原数组，不复制。
// 回放把整段快照做成一个视图，逐期用它截取当期的计算输入。
func (v *View) Truncate(endSec int64, keep int) *View {
	out := &View{Step: v.Step, Fields: v.Fields, fieldIdx: v.fieldIdx, bySubject: make(map[string][]SeriesView, len(v.bySubject))}
	for subject, list := range v.bySubject {
		for _, sv := range list {
			n := sv.N
			if sv.End(v.Step) > endSec {
				n -= int((sv.End(v.Step) - endSec) / v.Step)
			}
			if n <= 0 {
				continue
			}
			from := 0
			if keep > 0 && n > keep {
				from = n - keep
			}
			cut := SeriesView{Subject: sv.Subject, Tag: sv.Tag, Start: sv.Start + int64(from)*v.Step, N: n - from, Filled: sv.Filled[from:n]}
			cut.Cols = make([][]float64, len(sv.Cols))
			for i := range sv.Cols {
				cut.Cols[i] = sv.Cols[i][from:n]
			}
			out.bySubject[subject] = append(out.bySubject[subject], cut)
		}
	}
	return out
}

// ValueAt 返回标的某一序列在 atSec 那一根某个数值字段的值；没有这一根、值为 NaN 时 ok 为 false。
func (v *View) ValueAt(subject string, field string, atSec int64) (float64, bool) {
	idx, ok := v.fieldIdx[field]
	if !ok {
		return 0, false
	}
	for _, sv := range v.bySubject[subject] {
		if atSec < sv.Start || atSec > sv.End(v.Step) {
			continue
		}
		value := sv.Cols[idx][(atSec-sv.Start)/v.Step]
		if math.IsNaN(value) {
			return 0, false
		}
		return value, true
	}
	return 0, false
}
