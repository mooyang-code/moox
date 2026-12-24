package storage

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 目录结构（设计 6.3）：<根>/partitions/<YYYYMMDD>/parts/<part 编号>/，<根>/tmp/ 放写到一半的 part。
const (
	partitionsDir = "partitions"
	partsDir      = "parts"
	tmpDir        = "tmp"
)

var (
	// ErrRejected 表示只剩今天的分区仍超过磁盘上限，暂停接收写入，直到下一次每小时检查（设计 6.3）。
	ErrRejected = errors.New("日志存储超过磁盘上限，暂停接收写入")
	// ErrClosed 表示存储已关闭。
	ErrClosed = errors.New("日志存储已关闭")
)

// Options 是存储的参数。零值取默认。
type Options struct {
	Now           func() time.Time // 时钟，决定“今天”；默认 time.Now。测试与回放用假时钟
	RetentionDays int              // 保留天数，默认 7
	MaxDiskBytes  int64            // 磁盘上限，默认 2GiB
	NoSync        bool             // 不 fsync，只给回放的 C 模式用
	OnFlush       func(FlushInfo)  // 每写成一个落盘 part 调用一次（在 Write 的调用方协程里）
	OnMerge       func(MergeInfo)  // 每次合并结束调用一次（在合并工作者里）
}

// FlushInfo 是一次落盘写成一个 part 的统计。
type FlushInfo struct {
	Day    string
	Rows   int
	Blocks int
	Bytes  int64         // part 四个文件的总字节
	Write  time.Duration // 编码并写文件
	Sync   time.Duration // fsync 各文件、part 目录与改名后的父目录
	Rename time.Duration // 改名进 parts/
}

// Storage 是日志存储。Write、Scan、Maintain 可以并发调用；合并在后台的单个合并工作者里做。
type Storage struct {
	root string
	opts Options

	writeMu sync.Mutex // 落盘与删除分区互斥，免得删分区目录时正好有 part 改名进去

	mu         sync.Mutex
	mergeDone  *sync.Cond // 每次合并结束时广播
	partitions map[int64]*partition
	nextID     uint64
	fullMerge  map[int64]bool // 每小时检查标记的、等着整体合成一个的过去分区
	merging    bool
	mergeErrs  int64 // 合并失败次数
	mergeSeen  int64 // WaitMerges 已经报出去的失败次数：两者不等就说明还有没报过的失败
	lastErr    error
	// mergeFailing、mergeFailingSince 是合并连续失败的次数与第一次失败的时间，成功一次即清零。
	mergeFailing      int
	mergeFailingSince time.Time
	rejecting         bool
	closed            bool

	mergeCh  chan struct{}
	stopCh   chan struct{}
	stopping atomic.Bool
	done     chan struct{}

	flushBytes atomic.Int64
	mergeBytes atomic.Int64
	merges     atomic.Int64
	delSeq     atomic.Uint64 // removeDirs 在 tmp/ 里取名用

	testHook func(step string) error
}

// partition 是一个 UTC 日的分区，parts 按编号升序。
type partition struct {
	day   int64
	name  string
	dir   string
	parts []*part
}

func dayName(day int64) string {
	return time.UnixMilli(day * dayMillis).UTC().Format("20060102")
}

// Open 打开或新建 root 下的存储：清空 tmp/，删掉“合并后、删除来源前”崩溃留下的来源 part，
// part 编号从已有最大值加一开始，然后启动合并工作者。
func Open(root string, opts Options) (*Storage, error) {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.RetentionDays <= 0 {
		opts.RetentionDays = 7
	}
	if opts.MaxDiskBytes <= 0 {
		opts.MaxDiskBytes = 2 << 30
	}
	s := &Storage{
		root:       root,
		opts:       opts,
		partitions: make(map[int64]*partition),
		fullMerge:  make(map[int64]bool),
		mergeCh:    make(chan struct{}, 1),
		stopCh:     make(chan struct{}),
		done:       make(chan struct{}),
	}
	s.mergeDone = sync.NewCond(&s.mu)
	if err := os.RemoveAll(filepath.Join(root, tmpDir)); err != nil {
		return nil, err
	}
	for _, dir := range []string{root, filepath.Join(root, partitionsDir), filepath.Join(root, tmpDir)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	if err := s.load(); err != nil {
		s.closeParts()
		return nil, err
	}
	go s.mergeLoop()
	s.triggerMerge()
	return s, nil
}

func (s *Storage) load() error {
	entries, err := os.ReadDir(filepath.Join(s.root, partitionsDir))
	if err != nil {
		return err
	}
	type found struct {
		p   *partition
		dir string
	}
	var all []found
	sources := map[string]bool{}
	for _, e := range entries {
		t, err := time.Parse("20060102", e.Name())
		if !e.IsDir() || err != nil {
			continue
		}
		p := &partition{day: dayNumber(t.UnixMilli()), name: e.Name(), dir: filepath.Join(s.root, partitionsDir, e.Name())}
		partEntries, err := os.ReadDir(filepath.Join(p.dir, partsDir))
		if errors.Is(err, os.ErrNotExist) {
			continue // 建分区目录时中断：不登记，下次写这一天时 ensurePartition 会补建 parts/
		}
		if err != nil {
			return err
		}
		s.partitions[p.day] = p
		for _, pe := range partEntries {
			id, ok := parsePartName(pe.Name())
			if !ok || !pe.IsDir() {
				continue
			}
			dir := filepath.Join(p.dir, partsDir, pe.Name())
			meta, _, err := readPartMeta(dir)
			if err != nil {
				return err
			}
			all = append(all, found{p: p, dir: dir})
			for _, src := range meta.Sources {
				sources[p.name+"/"+src] = true
			}
			s.nextID = max(s.nextID, id+1)
		}
	}
	for _, f := range all {
		if sources[f.p.name+"/"+filepath.Base(f.dir)] {
			// 合并后的新 part 已经改名进来，来源却没来得及删：删掉来源，免得查询读到重复行
			if err := s.removeDirs(f.dir); err != nil {
				return err
			}
			continue
		}
		pt, err := openPart(f.dir)
		if err != nil {
			return err
		}
		f.p.parts = append(f.p.parts, pt)
	}
	for _, p := range s.partitions {
		slices.SortFunc(p.parts, func(a, b *part) int { return cmp.Compare(a.id, b.id) })
	}
	return nil
}

// Close 停止合并工作者（进行中的合并在下一个块处中止）并关闭全部 part。
func (s *Storage) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mergeDone.Broadcast()
	s.mu.Unlock()
	s.stopping.Store(true)
	close(s.stopCh)
	<-s.done
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeParts()
	return nil
}

func (s *Storage) closeParts() {
	for _, p := range s.partitions {
		for _, pt := range p.parts {
			pt.decRef()
		}
		p.parts = nil
	}
}

func (s *Storage) allocID() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.nextID
	s.nextID++
	return id
}

// Write 把 rows 落盘：按 UTC 日拆开，每个日子写成所属分区的一个新 part（第 0 代）。
// 数据与目录都 fsync 之后才返回，返回 nil 即已持久化（阶段 2 的成组提交靠它）。rows 为空时什么都不写。
// rows 会被就地排序。出错时这一批可能已有部分日子写成；调用方按设计 6.2 退出进程，不重试。
func (s *Storage) Write(rows []Row) error {
	if len(rows) == 0 {
		return nil
	}
	slices.SortFunc(rows, func(a, b Row) int {
		if c := cmp.Compare(dayNumber(a.Time), dayNumber(b.Time)); c != 0 {
			return c
		}
		if c := strings.Compare(a.Stream, b.Stream); c != 0 {
			return c
		}
		return compareRows(&a, &b)
	})
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	// 拿到 writeMu 之后再看：Close 置 closed 后才去拿 writeMu，这样不会在 Close 关完 part 之后再写出一个没人关的 part
	s.mu.Lock()
	closed, rejecting := s.closed, s.rejecting
	s.mu.Unlock()
	if closed {
		return ErrClosed
	}
	if rejecting {
		return ErrRejected
	}
	for start := 0; start < len(rows); {
		day := dayNumber(rows[start].Time)
		end := start + 1
		for end < len(rows) && dayNumber(rows[end].Time) == day {
			end++
		}
		if err := s.writeDay(day, rows[start:end]); err != nil {
			return err
		}
		start = end
	}
	return nil
}

func (s *Storage) writeDay(day int64, rows []Row) error {
	p, err := s.ensurePartition(day)
	if err != nil {
		return err
	}
	id := s.allocID()
	tmp := filepath.Join(s.root, tmpDir, partName(id))
	w, err := newPartWriter(tmp, s.opts.NoSync)
	if err != nil {
		return err
	}
	for i := range rows {
		if err := w.add(&rows[i]); err != nil {
			w.abort()
			return err
		}
	}
	writeDur, syncDur, err := w.finish(0, nil)
	if err != nil {
		w.abort()
		return err
	}
	if err := s.hook("flush-before-rename"); err != nil {
		return err
	}
	pt, renameDur, dirSyncDur, err := s.publish(tmp, p, id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	insertPartLocked(p, pt)
	s.mu.Unlock()
	s.flushBytes.Add(pt.size)
	s.triggerMerge()
	if s.opts.OnFlush != nil {
		s.opts.OnFlush(FlushInfo{
			Day: p.name, Rows: pt.meta.Rows, Blocks: pt.meta.Blocks, Bytes: pt.size,
			Write: writeDur, Sync: syncDur + dirSyncDur, Rename: renameDur,
		})
	}
	return nil
}

// hook 在落盘与合并的几个步骤之间调用 testHook，测试用它模拟进程在这一步之后崩溃；生产环境 testHook 为空。
func (s *Storage) hook(step string) error {
	if s.testHook == nil {
		return nil
	}
	return s.testHook(step)
}

// insertPartLocked 按编号把 pt 插进 p.parts。落盘先分到编号、后插入，期间合并可能已插入编号更大的 part，
// 所以不能直接追加到末尾。
func insertPartLocked(p *partition, pt *part) {
	i, _ := slices.BinarySearchFunc(p.parts, pt.id, func(a *part, id uint64) int { return cmp.Compare(a.id, id) })
	p.parts = slices.Insert(p.parts, i, pt)
}

// removeDirs 删除 partitions/ 下的 part 目录或分区目录：先逐个改名进 tmp/（同一文件系统，改名是原子的），
// fsync 原父目录，再删。进程停在删除中途时，残骸只留在 tmp/，下次 Open 会清空；
// 不会在 partitions/ 下留下缺文件的 part 而让 Open 失败。已经不在的目录跳过。
func (s *Storage) removeDirs(dirs ...string) error {
	var errs error
	var moved []string
	parents := map[string]bool{}
	for _, dir := range dirs {
		dst := filepath.Join(s.root, tmpDir, fmt.Sprintf("del-%d-%s", s.delSeq.Add(1), filepath.Base(dir)))
		if err := os.Rename(dir, dst); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = errors.Join(errs, err)
			}
			continue
		}
		moved = append(moved, dst)
		parents[filepath.Dir(dir)] = true
	}
	if !s.opts.NoSync {
		for parent := range parents {
			if err := syncPath(parent); err != nil && !errors.Is(err, os.ErrNotExist) {
				errs = errors.Join(errs, err)
			}
		}
	}
	if err := s.hook("remove-after-rename"); err != nil {
		return errors.Join(errs, err)
	}
	for _, dst := range moved {
		errs = errors.Join(errs, os.RemoveAll(dst))
	}
	return errs
}

// publish 把临时目录里写好的 part 改名进分区的 parts/，fsync 父目录，再打开它。
func (s *Storage) publish(tmp string, p *partition, id uint64) (pt *part, renameDur, syncDur time.Duration, err error) {
	final := filepath.Join(p.dir, partsDir, partName(id))
	start := time.Now()
	if err := os.Rename(tmp, final); err != nil {
		os.RemoveAll(tmp)
		return nil, 0, 0, err
	}
	renameDur = time.Since(start)
	if err := s.hook("after-rename"); err != nil {
		return nil, 0, 0, err
	}
	start = time.Now()
	if !s.opts.NoSync {
		if err := syncPath(filepath.Join(p.dir, partsDir)); err != nil {
			return nil, 0, 0, err
		}
	}
	syncDur = time.Since(start)
	pt, err = openPart(final)
	return pt, renameDur, syncDur, err
}

// ensurePartition 取某天的分区，没有就建目录（并 fsync 上两级目录）。调用方持有 writeMu。
func (s *Storage) ensurePartition(day int64) (*partition, error) {
	s.mu.Lock()
	p := s.partitions[day]
	s.mu.Unlock()
	if p != nil {
		return p, nil
	}
	name := dayName(day)
	p = &partition{day: day, name: name, dir: filepath.Join(s.root, partitionsDir, name)}
	if err := os.MkdirAll(filepath.Join(p.dir, partsDir), 0o755); err != nil {
		return nil, err
	}
	if !s.opts.NoSync {
		if err := errors.Join(syncPath(filepath.Join(s.root, partitionsDir)), syncPath(p.dir)); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	s.partitions[day] = p
	s.mu.Unlock()
	return p, nil
}

// Stats 是存储的当前状态与累计数字。
type Stats struct {
	Partitions  []PartitionStats // 按日期升序
	Size        int64            // 全部 part 的总字节
	Rejecting   bool
	FlushBytes  int64 // 累计落盘写入的字节
	MergeBytes  int64 // 累计合并写入的字节
	Merges      int64
	MergeErrors int64
	// MergeFailing、MergeFailingSince 是合并连续失败的次数与第一次失败的时间。
	MergeFailing      int
	MergeFailingSince time.Time
	LastError         error // 最近一次后台（合并、删除）出错
}

// PartitionStats 是一个分区的状态。
type PartitionStats struct {
	Day    string
	Parts  int
	Rows   int64
	Size   int64
	MaxGen int
}

// Stats 返回当前状态。
func (s *Storage) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Stats{
		Rejecting:    s.rejecting,
		FlushBytes:   s.flushBytes.Load(),
		MergeBytes:   s.mergeBytes.Load(),
		Merges:       s.merges.Load(),
		MergeErrors:  s.mergeErrs,
		LastError:    s.lastErr,
		MergeFailing: s.mergeFailing, MergeFailingSince: s.mergeFailingSince,
	}
	for _, day := range slices.Sorted(maps.Keys(s.partitions)) {
		p := s.partitions[day]
		ps := PartitionStats{Day: p.name, Parts: len(p.parts)}
		for _, pt := range p.parts {
			ps.Rows += int64(pt.meta.Rows)
			ps.Size += pt.size
			ps.MaxGen = max(ps.MaxGen, pt.meta.Gen)
		}
		st.Size += ps.Size
		st.Partitions = append(st.Partitions, ps)
	}
	return st
}
