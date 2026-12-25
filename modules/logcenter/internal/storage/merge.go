package storage

import (
	"cmp"
	"container/heap"
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"time"
)

// mergeFanIn：同一代攒满这么多个就合成一个下一代的 part（设计 6.3）。
const mergeFanIn = 16

var errMergeStopped = errors.New("存储正在关闭，合并中止")

// MergeInfo 是一次合并的统计。
type MergeInfo struct {
	Day        string
	Full       bool // 过了当天的分区整体合成一个
	FromGen    int  // 按代合并时来源的代数；整体合成时为来源里最大的代数
	Gen        int  // 新 part 的代数
	Sources    int
	Rows       int
	ReadBytes  int64 // 来源 part 的总字节
	WriteBytes int64 // 新 part 的总字节
	Duration   time.Duration
	Err        error
}

type mergeTask struct {
	p       *partition
	parts   []*part
	fromGen int
	gen     int
	full    bool
}

// pickGenMerge 在一个分区的 part（按编号升序）里找出攒满 fanIn 个的最小一代，取这一代编号最小的 fanIn 个。
// 没有可合并的返回 nil。
func pickGenMerge(parts []*part, fanIn int) (gen int, picked []*part) {
	counts := map[int]int{}
	gen = -1
	for _, pt := range parts {
		g := pt.meta.Gen
		counts[g]++
		if counts[g] >= fanIn && (gen < 0 || g < gen) {
			gen = g
		}
	}
	if gen < 0 {
		return 0, nil
	}
	for _, pt := range parts {
		if pt.meta.Gen == gen {
			picked = append(picked, pt)
			if len(picked) == fanIn {
				break
			}
		}
	}
	return gen, picked
}

// pickMergeLocked 选下一个合并任务：先按代合并，代数小的优先；没有时再做每小时检查标记的整体合成。不改状态。
func (s *Storage) pickMergeLocked() *mergeTask {
	var best *mergeTask
	for _, day := range slices.Sorted(maps.Keys(s.partitions)) {
		p := s.partitions[day]
		gen, picked := pickGenMerge(p.parts, mergeFanIn)
		if picked != nil && (best == nil || gen < best.fromGen) {
			best = &mergeTask{p: p, parts: picked, fromGen: gen, gen: gen + 1}
		}
	}
	if best != nil {
		return best
	}
	for _, day := range slices.Sorted(maps.Keys(s.fullMerge)) {
		p := s.partitions[day]
		if p == nil || len(p.parts) < 2 {
			continue
		}
		maxGen := 0
		for _, pt := range p.parts {
			maxGen = max(maxGen, pt.meta.Gen)
		}
		return &mergeTask{p: p, parts: slices.Clone(p.parts), fromGen: maxGen, gen: maxGen + 1, full: true}
	}
	return nil
}

func (s *Storage) triggerMerge() {
	select {
	case s.mergeCh <- struct{}{}:
	default:
	}
}

// mergeLoop 是唯一的合并工作者：被落盘或每小时检查唤醒后，一直合并到没有任务为止。
func (s *Storage) mergeLoop() {
	defer close(s.done)
	for {
		select {
		case <-s.stopCh:
			return
		case <-s.mergeCh:
		}
		for {
			s.mu.Lock()
			var task *mergeTask
			if !s.closed {
				task = s.pickMergeLocked()
			}
			if task == nil {
				s.mu.Unlock()
				break
			}
			if task.full {
				delete(s.fullMerge, task.p.day)
			}
			s.merging = true
			for _, pt := range task.parts {
				pt.incRef()
			}
			s.mu.Unlock()

			err := s.runMerge(task)

			s.mu.Lock()
			s.merging = false
			switch {
			case err == nil:
				s.mergeFailing = 0
			case !errors.Is(err, errMergeStopped):
				s.mergeErrs++
				s.lastErr = err
				if s.mergeFailing == 0 {
					s.mergeFailingSince = time.Now()
				}
				s.mergeFailing++
			}
			s.mergeDone.Broadcast()
			s.mu.Unlock()
			for _, pt := range task.parts {
				pt.decRef()
			}
			if err != nil {
				// 出错后不在这一轮重试，等下一次落盘或每小时检查再唤醒，免得磁盘出问题时空转
				break
			}
		}
	}
}

// WaitMerges 等到合并工作者空闲且没有待做的合并，有还没报过的合并失败就返回那个错误。测试与回放用。
// 失败按“报过没有”算，不按“这次等待期间发生没有”算：合并是后台做的，可能在调用到这里之前就已经失败完了。
func (s *Storage) WaitMerges() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for !s.closed && s.mergeErrs == s.mergeSeen && (s.merging || s.pickMergeLocked() != nil) {
		s.triggerMerge()
		s.mergeDone.Wait()
	}
	if s.mergeErrs != s.mergeSeen {
		s.mergeSeen = s.mergeErrs
		return s.lastErr
	}
	return nil
}

// runMerge 把来源 part 合成一个新 part：按流逐条归并，每个来源一次只解码一个块，输出端一次只攒一个块。
// 新 part 改名进 parts/ 之后换进活跃列表，随即删除来源目录（设计 6.3）。
func (s *Storage) runMerge(task *mergeTask) (err error) {
	start := time.Now()
	info := MergeInfo{Day: task.p.name, Full: task.full, FromGen: task.fromGen, Gen: task.gen, Sources: len(task.parts)}
	defer func() {
		info.Duration = time.Since(start)
		info.Err = err
		if s.opts.OnMerge != nil {
			s.opts.OnMerge(info)
		}
	}()
	sources := make([]string, len(task.parts))
	for i, pt := range task.parts {
		sources[i] = pt.name
		info.ReadBytes += pt.size
	}

	id := s.allocID()
	tmp := filepath.Join(s.root, tmpDir, partName(id))
	w, err := newPartWriter(tmp, s.opts.NoSync)
	if err != nil {
		return err
	}
	if err := s.mergeRows(task.parts, w); err != nil {
		w.abort()
		return err
	}
	if _, _, err := w.finish(task.gen, sources); err != nil {
		w.abort()
		return err
	}
	pt, _, _, err := s.publish(tmp, task.p, id)
	if err != nil {
		// 改名之后出的错：删掉新 part，来源保持原样
		s.removeDirs(filepath.Join(task.p.dir, partsDir, partName(id)))
		return err
	}
	info.Rows = pt.meta.Rows
	info.WriteBytes = pt.size
	if err := s.hook("merge-before-replace"); err != nil {
		pt.decRef()
		return err
	}

	s.mu.Lock()
	ok := s.replacePartsLocked(task.p, task.parts, pt)
	s.mu.Unlock()
	if !ok {
		// 合并期间分区被保留期或磁盘上限删掉了
		pt.decRef()
		s.removeDirs(pt.dir)
		return nil
	}
	s.mergeBytes.Add(pt.size)
	s.merges.Add(1)

	dirs := make([]string, len(task.parts))
	for i, old := range task.parts {
		dirs[i] = old.dir
	}
	return s.removeDirs(dirs...)
}

// replacePartsLocked 把分区 p 里的来源 part 换成合并出的新 part，并放掉活跃列表对来源的引用。
// 分区已被删掉或来源已不在活跃列表时什么都不做，返回 false。
func (s *Storage) replacePartsLocked(p *partition, sources []*part, merged *part) bool {
	if s.partitions[p.day] != p {
		return false
	}
	for _, src := range sources {
		if !slices.Contains(p.parts, src) {
			return false
		}
	}
	p.parts = slices.DeleteFunc(p.parts, func(pt *part) bool { return slices.Contains(sources, pt) })
	i, _ := slices.BinarySearchFunc(p.parts, merged.id, func(a *part, id uint64) int { return cmp.Compare(a.id, id) })
	p.parts = slices.Insert(p.parts, i, merged)
	for _, src := range sources {
		src.decRef()
	}
	return true
}

// mergeSource 是归并时一个来源 part 在当前流上的位置。
type mergeSource struct {
	p    *part
	next int   // 下一个要解码的块
	rows []Row // 当前块解码出的行
	i    int   // 当前行
}

type mergeHeap []*mergeSource

func (h mergeHeap) Len() int { return len(h) }
func (h mergeHeap) Less(i, j int) bool {
	return compareRows(&h[i].rows[h[i].i], &h[j].rows[h[j].i]) < 0
}
func (h mergeHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *mergeHeap) Push(x any)   { *h = append(*h, x.(*mergeSource)) }
func (h *mergeHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// load 解码来源在 stream 上的下一个块；没有了返回 false。
func (src *mergeSource) load(stream string) (bool, error) {
	if src.next >= len(src.p.blocks) || src.p.blocks[src.next].stream != stream {
		return false, nil
	}
	rows, err := src.p.readRows(&src.p.blocks[src.next])
	if err != nil {
		return false, err
	}
	src.next++
	src.rows, src.i = rows, 0
	return true, nil
}

func (s *Storage) mergeRows(parts []*part, w *partWriter) error {
	streamSet := map[string]bool{}
	for _, pt := range parts {
		for i := range pt.blocks {
			streamSet[pt.blocks[i].stream] = true
		}
	}
	srcs := make([]*mergeSource, len(parts))
	for i, pt := range parts {
		srcs[i] = &mergeSource{p: pt}
	}
	for _, stream := range slices.Sorted(maps.Keys(streamSet)) {
		h := mergeHeap{}
		for _, src := range srcs {
			ok, err := src.load(stream)
			if err != nil {
				return err
			}
			if ok {
				h = append(h, src)
			}
		}
		heap.Init(&h)
		for len(h) > 0 {
			src := h[0]
			if err := w.add(&src.rows[src.i]); err != nil {
				return err
			}
			src.i++
			if src.i < len(src.rows) {
				heap.Fix(&h, 0)
				continue
			}
			if s.stopping.Load() {
				return errMergeStopped
			}
			ok, err := src.load(stream)
			if err != nil {
				return err
			}
			if ok {
				heap.Fix(&h, 0)
			} else {
				heap.Pop(&h)
			}
		}
	}
	return nil
}
