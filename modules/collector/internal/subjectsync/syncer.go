package subjectsync

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/tagattr"

	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
)

// Result statuses reported by a manual sync.
const (
	StatusSuccess = "success"
	StatusFailed  = "failed"
	StatusSkipped = "skipped"
)

// ErrBusy means another sync (scheduled or manual) is already running.
var ErrBusy = errors.New("subject sync is already running")

// Filter limits a manual sync. Empty fields select everything.
type Filter struct {
	SpaceID string
	TagID   string
	// MarketType、Source 只选该品种、该来源（sync.source）的标签（推送侧发现疑似下架时按行情市场同步）。
	MarketType string
	Source     string
}

func (f Filter) matchTag(tag *pb.Tag) bool {
	return tag != nil && (f.SpaceID == "" || f.SpaceID == tag.GetSpaceId()) && (f.TagID == "" || f.TagID == tag.GetTagId()) &&
		(f.MarketType == "" || strings.EqualFold(f.MarketType, tagattr.MarketType(tag))) &&
		(f.Source == "" || strings.EqualFold(f.Source, tagattr.Source(tag)))
}

// TagResult is the outcome for one tag.
type TagResult struct {
	SpaceID  string
	TagID    string
	Status   string
	Subjects int
	Message  string
}

// AttributeResult is the outcome for one attribute job.
type AttributeResult struct {
	SpaceID string
	Status  string
	Message string
}

// Report is the outcome of a manual sync.
type Report struct {
	Tags       []TagResult
	Attributes []AttributeResult
}

// Failed reports whether any selected tag or job failed.
func (r Report) Failed() bool {
	for _, tag := range r.Tags {
		if tag.Status == StatusFailed {
			return true
		}
	}
	for _, attribute := range r.Attributes {
		if attribute.Status == StatusFailed {
			return true
		}
	}
	return false
}

// Syncer serializes the scheduled timers and manual syncs, so two runs never
// write the same tag snapshot at once.
type Syncer struct {
	Tags       *TagRunner
	Attributes *AttributeRunner
	mu         sync.Mutex
}

// RunDueTags is the scheduled entry point: it waits for a running manual sync.
func (s *Syncer) RunDueTags(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Tags.RunOnce(ctx)
}

// RunDueAttributes is the scheduled entry point for attribute jobs.
func (s *Syncer) RunDueAttributes(ctx context.Context) error {
	// 触发时间在等待锁之前固定：等待手动同步期间跨过计划分钟时仍按触发时刻判断到期
	return s.RunDueAttributesAt(ctx, s.Attributes.Current())
}

// RunDueAttributesAt 以调用方固定的触发时间运行到期的属性任务（定时回调里与交易状态检测共用同一个触发时间）。
// 没有到期的任务时不拿锁：标签同步可能要几分钟，等在锁上会让这个回调里的交易状态检测漏掉后面几分钟的触发。
func (s *Syncer) RunDueAttributesAt(ctx context.Context, triggeredAt time.Time) error {
	if !s.Attributes.AnyDueAt(triggeredAt) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Attributes.RunOnceAt(ctx, triggeredAt)
}

// SupportedListers 返回各数据来源能提供标的快照的市场类型。
func (s *Syncer) SupportedListers() map[string][]string {
	if s == nil || s.Tags == nil {
		return map[string][]string{}
	}
	return s.Tags.Listers.Supported()
}

// SyncNow runs the selected tags (and optionally attribute jobs) immediately.
// It refuses with ErrBusy instead of queueing behind a running sync.
func (s *Syncer) SyncNow(ctx context.Context, filter Filter, includeAttributes bool) (Report, error) {
	if !s.mu.TryLock() {
		return Report{}, ErrBusy
	}
	defer s.mu.Unlock()
	var report Report
	tags, err := s.Tags.SyncTags(ctx, filter)
	if err != nil {
		return Report{}, err
	}
	report.Tags = tags
	if includeAttributes {
		report.Attributes = s.Attributes.SyncAttributes(ctx, filter)
	}
	return report, nil
}
