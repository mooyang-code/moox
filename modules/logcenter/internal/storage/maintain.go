package storage

import (
	"maps"
	"slices"
	"time"
)

// Now 是存储的时钟（Options.Now），决定“今天”。
func (s *Storage) Now() time.Time { return s.opts.Now() }

// RetainedFrom 返回 now 时保留期的起点（Unix 毫秒）：“今天 − 保留天数”那天的 UTC 0 点。
// 每小时检查删的就是早于它的分区；查询按它截掉时间范围的下界。
func (s *Storage) RetainedFrom(now time.Time) int64 {
	return (dayNumber(now.UnixMilli()) - int64(s.opts.RetentionDays)) * dayMillis
}

// Maintain 是每小时一次的检查（设计 6.3），由调用方按时调用（阶段 2 的服务进程每小时一次，测试与回放按假时钟）：
//   - 删早于“今天 − 保留天数”的分区；
//   - 总大小超过上限时从最旧的一天删起，今天和日期在今天之后的分区都不删；
//   - 删完只剩今天（及以后）仍超上限时拒收写入，否则恢复接收；
//   - 过了当天、part 多于一个的分区交给合并工作者整体合成一个（迟到的数据也会被并进去）。
func (s *Storage) Maintain() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	now := s.opts.Now()
	today, oldest := dayNumber(now.UnixMilli()), dayNumber(s.RetainedFrom(now))
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	var dropped []*partition
	drop := func(p *partition) {
		delete(s.partitions, p.day)
		delete(s.fullMerge, p.day)
		for _, pt := range p.parts {
			pt.decRef()
		}
		dropped = append(dropped, p)
	}
	total := int64(0)
	sizes := map[int64]int64{}
	for day, p := range s.partitions {
		for _, pt := range p.parts {
			sizes[day] += pt.size
		}
		total += sizes[day]
	}
	for _, day := range slices.Sorted(maps.Keys(s.partitions)) {
		p := s.partitions[day]
		switch {
		case day < oldest:
			drop(p)
			total -= sizes[day]
		case total > s.opts.MaxDiskBytes && day < today:
			drop(p)
			total -= sizes[day]
		}
	}
	s.rejecting = total > s.opts.MaxDiskBytes
	clear(s.fullMerge)
	for day, p := range s.partitions {
		if day < today && len(p.parts) > 1 {
			s.fullMerge[day] = true
		}
	}
	s.mu.Unlock()
	s.triggerMerge()

	dirs := make([]string, len(dropped))
	for i, p := range dropped {
		dirs[i] = p.dir
	}
	err := s.removeDirs(dirs...)
	if err != nil {
		s.mu.Lock()
		s.lastErr = err
		s.mu.Unlock()
	}
	return err
}
