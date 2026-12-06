// Package gapledger 是因子引擎的跳过账本：实时周期里因窗口还没载入完成（reason=warming）、或本期数据取不到
// （reason=upstream_failed）而跳过的 (标的, 周期, 因子) 都追加一行到按 UTC 月份的 JSONL 文件，作为恢复的待办来源。
// 待办超过 give_up_after（默认 6 小时）就放弃，所以启动时只回放当月与上月的账本重建待恢复任务，更早的文件随即删除。
// 跳过的审计看日志中心：每次记账按 (任务, 周期, 原因) 写一行 factor_gap_recorded，恢复与放弃另有 factor_gap_repaired、
// factor_gap_gave_up；账本文件不长期保存，也不用备份。
package gapledger

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/factor/internal/pipeline"
	"trpc.group/trpc-go/trpc-go/log"
)

// 账本事件。
const (
	EventSkip      = "skip"      // 跳过：预热中（reason=warming）或本期数据取不到（reason=upstream_failed）
	EventRepaired  = "repaired"  // 已补齐并写入
	EventCancelled = "cancelled" // 因子定义已变更或因子、标的已不在范围，不再恢复
	EventGaveUp    = "gave_up"   // 超过期限仍补不上，交给人工
)

// FactorRef 是一行里的一个因子及其定义哈希。
type FactorRef struct {
	ID   string `json:"id"`
	Hash string `json:"hash"`
}

type line struct {
	Event   string      `json:"event"`
	At      time.Time   `json:"at"`
	Set     string      `json:"set"`
	Subject string      `json:"subject"`
	Period  time.Time   `json:"period"`
	Factors []FactorRef `json:"factors"`
	SkipID  string      `json:"skip_id"`
	Reason  string      `json:"reason,omitempty"`
}

type key struct {
	set, subject string
	period       int64
	member       string
	hash         string
}

// Entry 是一条待恢复项：一个标的、一个周期、一个成员（带定义哈希）。
type Entry struct {
	Set       string
	Subject   string
	Period    time.Time
	Member    string
	Hash      string
	SkipID    string
	FirstSeen time.Time
	// Reason 是跳过的原因：窗口还没载入完成为 pipeline.SkipReasonWarming，本期数据取不到为 pipeline.SkipReasonUpstream。
	Reason string
}

// Ref 精确指向一条待恢复项：确认时必须带上读取待办时的 SkipID，期间被再次失效（SkipID 已变）的项不会被移除。
type Ref struct {
	Set     string
	Subject string
	Period  time.Time
	Member  string
	Hash    string
	SkipID  string
}

func (e Entry) Ref() Ref {
	return Ref{Set: e.Set, Subject: e.Subject, Period: e.Period, Member: e.Member, Hash: e.Hash, SkipID: e.SkipID}
}

func refKey(ref Ref) key {
	return key{set: ref.Set, subject: ref.Subject, period: ref.Period.UTC().Unix(), member: ref.Member, hash: ref.Hash}
}

// Ledger 是账本。内存里的待恢复任务始终是权威：写盘失败只记错误并标记降级，不影响本进程内的恢复与判断。
type Ledger struct {
	dir  string
	now  func() time.Time
	mu   sync.Mutex
	file *os.File
	// month 是当前打开文件对应的月份（UTC，YYYYMM）。
	month   string
	pending map[key]*Entry
	// degraded 为 true 表示最近一次写盘失败：账本可能不完整，健康检查据此降级。
	degraded bool
	// skipped 是自启动以来因空洞跳过的条目数；ignored 是回放时无法解析而忽略的行数。
	skipped int64
	ignored int
}

// Reset 删除账本目录里的全部账本文件（factor-gap-*.jsonl），返回删除的文件数；目录不存在视为没有账本。
// 用于数据被整体清空之后：账本里的待恢复项指向已不存在的数据，留着只会让恢复一直白跑、超期后还会告警。
// 调用方必须保证没有引擎进程在使用该目录：引擎持有打开的文件，并在内存里维护待恢复任务。
func Reset(dir string) (int, error) {
	if strings.TrimSpace(dir) == "" {
		return 0, fmt.Errorf("gap ledger directory is required")
	}
	files, err := filepath.Glob(filepath.Join(dir, "factor-gap-*.jsonl"))
	if err != nil {
		return 0, err
	}
	removed := 0
	for _, file := range files {
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, fmt.Errorf("remove gap ledger %s: %w", file, err)
		}
		removed++
	}
	return removed, nil
}

// Open 打开账本目录：删掉早于上个月的账本文件，回放当月与上月的文件重建待恢复任务；giveUp > 0 时，已超过期限的待恢复项
// 立即追加 gave_up 并返回它们（停机期间超期的项不会无声消失，调用方应告警）。
// 已知差别：停机超过一个多月再启动时，更早月份里还没终结的待办随文件一起删掉，不再补报 gave_up。
func Open(dir string, now func() time.Time, giveUp time.Duration) (*Ledger, []Entry, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, nil, fmt.Errorf("gap ledger directory is required")
	}
	if now == nil {
		now = time.Now
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, nil, fmt.Errorf("create gap ledger directory: %w", err)
	}
	l := &Ledger{dir: dir, now: now, pending: make(map[key]*Entry)}
	if err := l.replay(); err != nil {
		return nil, nil, err
	}
	var expired []Entry
	if giveUp > 0 {
		var err error
		if expired, err = l.ExpireOverdue(giveUp); err != nil {
			log.Errorf("factor_gap_ledger_expire_failed error=%v", err)
		}
	}
	return l, expired, nil
}

// oldestKeptMonth 是启动时保留的最早账本月份：UTC 的上个月（YYYYMM）。从当月 1 日往回推一个月，
// 避免 3 月 31 日减一个月进位回 3 月、把上月的文件当成旧文件。
func oldestKeptMonth(now time.Time) string {
	now = now.UTC()
	return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -1, 0).Format("200601")
}

// replay 回放当月与上月的账本文件；更早的文件直接删除，删除失败只记日志，不挡启动。
func (l *Ledger) replay() error {
	files, err := filepath.Glob(filepath.Join(l.dir, "factor-gap-*.jsonl"))
	if err != nil {
		return err
	}
	sort.Strings(files)
	oldest := oldestKeptMonth(l.now())
	removed := 0
	for _, path := range files {
		month := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "factor-gap-"), ".jsonl")
		if month < oldest {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Errorf("factor_gap_ledger_remove_failed file=%s error=%v", path, err)
			} else {
				removed++
			}
			continue
		}
		file, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("open gap ledger %s: %w", path, err)
		}
		reader := bufio.NewReaderSize(file, 1<<20)
		for {
			raw, readErr := reader.ReadBytes('\n')
			// 末尾没有换行的是崩溃留下的半行，只有以换行结尾的完整行才有效。
			if len(raw) > 0 && raw[len(raw)-1] == '\n' {
				var entry line
				if json.Unmarshal(raw, &entry) != nil {
					l.ignored++
				} else {
					l.apply(entry)
				}
			} else if len(raw) > 0 {
				l.ignored++
			}
			if readErr != nil {
				break
			}
		}
		_ = file.Close()
	}
	if removed > 0 {
		log.Infof("factor_gap_ledger_old_removed dir=%s files=%d before=%s", l.dir, removed, oldest)
	}
	return nil
}

// apply 把一行应用到内存里的待恢复任务（回放与实时共用，保证两者一致）。
func (l *Ledger) apply(entry line) {
	for _, factor := range entry.Factors {
		k := key{set: entry.Set, subject: entry.Subject, period: entry.Period.UTC().Unix(), member: factor.ID, hash: factor.Hash}
		switch entry.Event {
		case EventSkip:
			if existing := l.pending[k]; existing != nil {
				// 同键重复：skipID 取最后一条（再次失效必须让它变化），发现时间取最早。
				existing.SkipID = entry.SkipID
				existing.Reason = entry.Reason
				continue
			}
			l.pending[k] = &Entry{
				Set: entry.Set, Subject: entry.Subject, Period: entry.Period.UTC(), Member: factor.ID, Hash: factor.Hash,
				SkipID: entry.SkipID, FirstSeen: entry.At.UTC(),
				Reason: entry.Reason,
			}
		case EventRepaired, EventCancelled, EventGaveUp:
			// 只移除 skipID 一致的项：期间再次失效（skipID 已变）的项保留，留待下一轮。
			if existing := l.pending[k]; existing != nil && existing.SkipID == entry.SkipID {
				delete(l.pending, k)
			}
		}
	}
}

// RecordGaps 实现 pipeline.GapSink：每个 (标的, 周期, 原因) 追加一行 skip（带新的 skipID，同一行的多个因子共用），
// 一次写入后 fsync。内存先更新，写盘失败返回错误并标记降级。
func (l *Ledger) RecordGaps(_ context.Context, entries []pipeline.GapEntry) error {
	if len(entries) == 0 {
		return nil
	}
	type groupKey struct {
		set, subject, reason string
		period               int64
	}
	groups := make(map[groupKey]*line)
	var order []groupKey
	now := l.now().UTC()
	for _, entry := range entries {
		gk := groupKey{set: entry.TaskID, subject: entry.Subject, reason: entry.Reason, period: entry.Period.UTC().Unix()}
		row := groups[gk]
		if row == nil {
			skipID, err := newSkipID()
			if err != nil {
				return err
			}
			row = &line{Event: EventSkip, At: now, Set: entry.TaskID, Subject: entry.Subject, Period: entry.Period.UTC(), SkipID: skipID, Reason: entry.Reason}
			groups[gk] = row
			order = append(order, gk)
		}
		row.Factors = append(row.Factors, FactorRef{ID: entry.Member, Hash: entry.DefinitionHash})
	}
	lines := make([]line, 0, len(order))
	for _, gk := range order {
		lines = append(lines, *groups[gk])
	}
	logRecorded(lines)
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, row := range lines {
		l.apply(row)
		if row.Reason == "" {
			l.skipped += int64(len(row.Factors))
		}
	}
	return l.appendLocked(lines)
}

// logRecorded 按 (任务, 周期, 原因) 各写一行汇总日志，带标的数、条目数和前几个标的：账本文件只留当月与上月，跳过的审计看日志中心。
func logRecorded(lines []line) {
	const sampleSize = 5
	type summary struct {
		row               line
		subjects, entries int
		sample            []string
	}
	var order []*summary
	index := make(map[string]*summary)
	for _, row := range lines {
		k := row.Set + "\x00" + row.Reason + "\x00" + row.Period.Format(time.RFC3339)
		s := index[k]
		if s == nil {
			s = &summary{row: row}
			index[k] = s
			order = append(order, s)
		}
		s.subjects++
		s.entries += len(row.Factors)
		if len(s.sample) < sampleSize {
			s.sample = append(s.sample, row.Subject)
		}
	}
	for _, s := range order {
		log.Infof("factor_gap_recorded task_id=%s period=%s reason=%s subjects=%d entries=%d sample=%s",
			s.row.Set, s.row.Period.Format(time.RFC3339), s.row.Reason, s.subjects, s.entries, strings.Join(s.sample, ","))
	}
}

// Pending 返回当前全部待恢复项的快照（按任务、标的、周期、因子排序）。
func (l *Ledger) Pending() []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pendingLocked(func(Entry) bool { return true })
}

// PendingFor 返回一个任务下若干标的的待恢复项；恢复在任务锁内用它重读待办，保证用到最新的 skipID。
func (l *Ledger) PendingFor(set string, subjects []string) []Entry {
	wanted := make(map[string]struct{}, len(subjects))
	for _, subject := range subjects {
		wanted[subject] = struct{}{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pendingLocked(func(e Entry) bool {
		_, ok := wanted[e.Subject]
		return ok && e.Set == set
	})
}

func (l *Ledger) pendingLocked(match func(Entry) bool) []Entry {
	out := make([]Entry, 0, len(l.pending))
	for _, entry := range l.pending {
		if match(*entry) {
			copied := *entry
			out = append(out, copied)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		switch {
		case a.Set != b.Set:
			return a.Set < b.Set
		case a.Subject != b.Subject:
			return a.Subject < b.Subject
		case !a.Period.Equal(b.Period):
			return a.Period.Before(b.Period)
		default:
			return a.Member < b.Member
		}
	})
	return out
}

// HasPendingIn 报告一个任务的某个周期是否还有待恢复项；补算据此判断这一期是否已经补齐。
func (l *Ledger) HasPendingIn(set string, period time.Time) bool {
	at := period.UTC().Unix()
	l.mu.Lock()
	defer l.mu.Unlock()
	for k := range l.pending {
		if k.set == set && k.period == at {
			return true
		}
	}
	return false
}

// PendingCount 是待恢复项的数量（指标用）。
func (l *Ledger) PendingCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.pending)
}

// Degraded 报告最近一次写盘是否失败。
func (l *Ledger) Degraded() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.degraded
}

// SkippedTotal 是自启动以来因空洞跳过的条目数（指标用）；预热跳过不计入。
func (l *Ledger) SkippedTotal() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.skipped
}

// Ignored 是回放时忽略的无法解析的行数。
func (l *Ledger) Ignored() int { return l.ignored }

// MarkRepaired 追加 repaired 并从待恢复任务移除（只移除 skipID 一致的项）。
func (l *Ledger) MarkRepaired(refs []Ref) error { return l.terminate(EventRepaired, "", refs) }

// MarkCancelled 追加 cancelled。
func (l *Ledger) MarkCancelled(refs []Ref, reason string) error {
	return l.terminate(EventCancelled, reason, refs)
}

// MarkGaveUp 追加 gave_up。
func (l *Ledger) MarkGaveUp(refs []Ref, reason string) error {
	return l.terminate(EventGaveUp, reason, refs)
}

// CancelTask 立即取消指定任务的全部待恢复项并追加 cancelled 落盘（任务被删除时使用，无需等待 Settle）。
// 返回本次取消的条目数。
func (l *Ledger) CancelTask(taskID, reason string) (int, error) {
	l.mu.Lock()
	entries := l.pendingLocked(func(e Entry) bool { return e.Set == taskID })
	l.mu.Unlock()
	if len(entries) == 0 {
		return 0, nil
	}
	refs := make([]Ref, 0, len(entries))
	for _, entry := range entries {
		refs = append(refs, entry.Ref())
	}
	if err := l.MarkCancelled(refs, reason); err != nil {
		return len(refs), err
	}
	return len(refs), nil
}

// CancelMissingTasks 立即取消所有不在 keep 中的任务的待恢复项并落盘，返回本次取消的条目数。
func (l *Ledger) CancelMissingTasks(keep map[string]struct{}, reason string) (int, error) {
	l.mu.Lock()
	entries := l.pendingLocked(func(e Entry) bool {
		_, ok := keep[e.Set]
		return !ok
	})
	l.mu.Unlock()
	if len(entries) == 0 {
		return 0, nil
	}
	refs := make([]Ref, 0, len(entries))
	for _, entry := range entries {
		refs = append(refs, entry.Ref())
	}
	if err := l.MarkCancelled(refs, reason); err != nil {
		return len(refs), err
	}
	return len(refs), nil
}

func (l *Ledger) terminate(event, reason string, refs []Ref) error {
	if len(refs) == 0 {
		return nil
	}
	type groupKey struct {
		set, subject, skipID string
		period               int64
	}
	groups := make(map[groupKey]*line)
	var order []groupKey
	now := l.now().UTC()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, ref := range refs {
		existing := l.pending[refKey(ref)]
		if existing == nil || existing.SkipID != ref.SkipID {
			continue // 已被终结，或期间再次失效：不重复写，也不移除新的待办
		}
		gk := groupKey{set: ref.Set, subject: ref.Subject, skipID: ref.SkipID, period: ref.Period.UTC().Unix()}
		row := groups[gk]
		if row == nil {
			row = &line{Event: event, At: now, Set: ref.Set, Subject: ref.Subject, Period: ref.Period.UTC(), SkipID: ref.SkipID, Reason: reason}
			groups[gk] = row
			order = append(order, gk)
		}
		row.Factors = append(row.Factors, FactorRef{ID: ref.Member, Hash: ref.Hash})
	}
	lines := make([]line, 0, len(order))
	for _, gk := range order {
		lines = append(lines, *groups[gk])
	}
	for _, row := range lines {
		l.apply(row)
	}
	return l.appendLocked(lines)
}

// ExpireOverdue 对发现时间已超过 giveUp 的待恢复项追加 gave_up 并返回它们（调用方告警）。
func (l *Ledger) ExpireOverdue(giveUp time.Duration) ([]Entry, error) {
	if giveUp <= 0 {
		return nil, nil
	}
	cutoff := l.now().UTC().Add(-giveUp)
	var overdue []Entry
	var refs []Ref
	for _, entry := range l.Pending() {
		if entry.FirstSeen.Before(cutoff) {
			overdue = append(overdue, entry)
			refs = append(refs, entry.Ref())
		}
	}
	return overdue, l.MarkGaveUp(refs, "timeout")
}

// appendLocked 追加若干行并 fsync；调用方持有 l.mu。写盘失败标记降级但不回滚内存。
func (l *Ledger) appendLocked(lines []line) error {
	if len(lines) == 0 {
		return nil
	}
	file, err := l.openLocked()
	if err != nil {
		l.degraded = true
		return err
	}
	var batch []byte
	for _, row := range lines {
		raw, err := json.Marshal(row)
		if err != nil {
			l.degraded = true
			return err
		}
		batch = append(batch, raw...)
		batch = append(batch, '\n')
	}
	if _, err := file.Write(batch); err != nil {
		l.degraded = true
		l.closeLocked()
		return fmt.Errorf("append gap ledger: %w", err)
	}
	if err := file.Sync(); err != nil {
		l.degraded = true
		return fmt.Errorf("sync gap ledger: %w", err)
	}
	l.degraded = false
	return nil
}

func (l *Ledger) openLocked() (*os.File, error) {
	month := l.now().UTC().Format("200601")
	if l.file != nil && l.month == month {
		return l.file, nil
	}
	l.closeLocked()
	path := filepath.Join(l.dir, "factor-gap-"+month+".jsonl")
	needNewline := false
	if info, err := os.Stat(path); err == nil && info.Size() > 0 {
		if f, err := os.Open(path); err == nil {
			buf := make([]byte, 1)
			if _, err := f.ReadAt(buf, info.Size()-1); err == nil && buf[0] != '\n' {
				needNewline = true // 崩溃留下的半行：先补一个换行，新行不会接在它后面
			}
			_ = f.Close()
		}
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o640)
	if err != nil {
		return nil, fmt.Errorf("open gap ledger: %w", err)
	}
	if needNewline {
		if _, err := file.Write([]byte("\n")); err != nil {
			_ = file.Close()
			return nil, err
		}
	}
	l.file, l.month = file, month
	return file, nil
}

func (l *Ledger) closeLocked() {
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}

// Close 关闭账本文件。
func (l *Ledger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closeLocked()
	return nil
}

func newSkipID() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate skip id: %w", err)
	}
	return hex.EncodeToString(buf), nil
}
