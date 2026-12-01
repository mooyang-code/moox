package input

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
)

// MetaCache 是进程级的标的元数据缓存：按空间分别记录 Storage 的标的修订号
// （GetDataset 返回的 subjects_revision），仅在对应空间修订号变化时清空该空间的缓存。行数据不缓存，周期对齐不受影响。
type MetaCache struct {
	mu     sync.Mutex
	spaces map[string]*spaceMeta

	// ages 缓存已证明“年龄足够”的标的：上市时间只会越来越久，探针通过一次后不必每期重查。
	// 键是（View、min_age_bars、市场），槽里记着当时的活动索引，索引重建（换了活动索引）后自动作废。
	ages map[string]*ageSlot
	// Ages 非空时，年龄探针通过的标的会持久化，重启后第一期也不必重新探针；读写失败只影响缓存效果，不影响探针结果。
	Ages AgeStore
}

// spaceMeta 保存单个空间在某一 subjects_revision 下的标的绑定、标签与标签成员缓存。
type spaceMeta struct {
	revision uint64
	known    bool
	subjects map[string][]upstream.Subject
	members  map[string][]upstream.TagMember
	tags     map[string]upstream.TagInfo
}

func newSpaceMeta(revision uint64, known bool) *spaceMeta {
	return &spaceMeta{
		revision: revision,
		known:    known,
		subjects: map[string][]upstream.Subject{},
		members:  map[string][]upstream.TagMember{},
		tags:     map[string]upstream.TagInfo{},
	}
}

// ageSlot 是一个（View、min_age_bars、市场）下已证明年龄足够的标的，只对 indexID 这一代索引有效。
type ageSlot struct {
	indexID string
	ok      map[string]struct{}
}

// AgeKey 标识一组年龄探针结果：某个数据集 View 的某个活动索引、某个 min_age_bars、数据集所属的市场。
type AgeKey struct {
	SpaceID    string
	DatasetID  string
	IndexID    string
	MinAgeBars int
	Market     string
}

// AgeStore 持久化年龄探针通过的标的。
type AgeStore interface {
	LoadAgePassed(ctx context.Context, spaceID, datasetID, indexID string, minAgeBars int, market string) ([]string, error)
	SaveAgePassed(ctx context.Context, spaceID, datasetID, indexID string, minAgeBars int, market string, subjectIDs []string, at time.Time) error
}

// NewMetaCache 创建空缓存；Loader 不带缓存时每个事件使用一份新的，等同于事件内缓存。
func NewMetaCache() *MetaCache {
	return &MetaCache{spaces: map[string]*spaceMeta{}}
}

func (m *MetaCache) spaceLocked(spaceID string) *spaceMeta {
	if m.spaces == nil {
		m.spaces = map[string]*spaceMeta{}
	}
	sm := m.spaces[spaceID]
	if sm == nil {
		sm = newSpaceMeta(0, false)
		m.spaces[spaceID] = sm
	}
	return sm
}

// sync 登记指定空间的修订号；仅在该空间的修订号与已缓存的不一致时清空该空间缓存，不影响其他空间。
func (m *MetaCache) sync(spaceID string, revision uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.spaces == nil {
		m.spaces = map[string]*spaceMeta{}
	}
	if sm := m.spaces[spaceID]; sm != nil && sm.known && sm.revision == revision {
		return
	}
	m.spaces[spaceID] = newSpaceMeta(revision, true)
}

// ForEvent 返回在一次事件内共享元数据读取的装配器：多个实例绑定同一 View 时，View、覆盖统计每个事件只读一次；
// 标的绑定、标签与标签成员由 Loader.Meta 跨事件缓存，LoadBar 先按 subjects_revision 校验。
// 行查询不缓存；读取遇到 ErrStale 后调用 Invalidate 丢弃缓存的 View 与覆盖统计，再整体重读。
func (l Loader) ForEvent() Loader {
	if l.Client == nil {
		return l
	}
	if _, cached := l.Client.(*eventClient); cached {
		return l
	}
	meta := l.Meta
	if meta == nil {
		meta = NewMetaCache()
	}
	return Loader{Meta: meta, Client: &eventClient{Client: l.Client, meta: meta, views: map[string]upstream.ViewInfo{}, coverage: map[string]upstream.Coverage{}, checked: map[string]bool{}}}
}

// Invalidate 丢弃事件内缓存的 View 元数据。
func (l Loader) Invalidate() {
	if cache, ok := l.Client.(*eventClient); ok {
		cache.mu.Lock()
		cache.views = map[string]upstream.ViewInfo{}
		cache.coverage = map[string]upstream.Coverage{}
		cache.mu.Unlock()
	}
}

// eventClient 缓存一次事件内的 View 元数据，并经 MetaCache 跨事件缓存标的元数据；只缓存成功的结果。
type eventClient struct {
	upstream.Client
	meta     *MetaCache
	mu       sync.Mutex
	views    map[string]upstream.ViewInfo
	coverage map[string]upstream.Coverage
	checked  map[string]bool
}

// Revalidate 读取数据集所属空间的标的修订号并校验缓存，同一事件内同一数据集只查一次。
// 先于任何标的元数据读取调用：期间若有变化，缓存里是旧数据但修订号也是旧的，下个事件比较不等就会重读。
func (c *eventClient) Revalidate(ctx context.Context, spaceID, datasetID string) error {
	key := spaceID + "\x00" + datasetID
	c.mu.Lock()
	done := c.checked[key]
	c.mu.Unlock()
	if done {
		return nil
	}
	dataset, err := c.Client.GetDataset(ctx, spaceID, datasetID)
	if err != nil {
		return err
	}
	c.meta.sync(spaceID, dataset.SubjectsRevision)
	c.mu.Lock()
	c.checked[key] = true
	c.mu.Unlock()
	return nil
}

func (c *eventClient) ViewCoverage(ctx context.Context, spaceID string, view upstream.ViewInfo, exact bool) (upstream.Coverage, error) {
	key := spaceID + "\x00" + view.DatasetID + "\x00" + view.Generation
	c.mu.Lock()
	coverage, ok := c.coverage[key]
	c.mu.Unlock()
	if ok && (!exact || !coverage.IndexedFrom.IsZero()) {
		return coverage, nil
	}
	coverage, err := c.Client.ViewCoverage(ctx, spaceID, view, exact)
	if err != nil {
		return upstream.Coverage{}, err
	}
	c.mu.Lock()
	c.coverage[key] = coverage
	c.mu.Unlock()
	return coverage, nil
}

func (c *eventClient) GetTag(ctx context.Context, spaceID, tagID string) (upstream.TagInfo, error) {
	c.meta.mu.Lock()
	sm := c.meta.spaceLocked(spaceID)
	tag, ok := sm.tags[tagID]
	c.meta.mu.Unlock()
	if ok {
		return tag, nil
	}
	tag, err := c.Client.GetTag(ctx, spaceID, tagID)
	if err != nil {
		return upstream.TagInfo{}, err
	}
	c.meta.mu.Lock()
	if c.meta.spaces[spaceID] == sm {
		sm.tags[tagID] = tag
	}
	c.meta.mu.Unlock()
	return tag, nil
}

func (c *eventClient) GetView(ctx context.Context, spaceID, datasetID string) (upstream.ViewInfo, error) {
	key := spaceID + "\x00" + datasetID
	c.mu.Lock()
	view, ok := c.views[key]
	c.mu.Unlock()
	if ok {
		return view, nil
	}
	view, err := c.Client.GetView(ctx, spaceID, datasetID)
	if err != nil {
		return upstream.ViewInfo{}, err
	}
	c.mu.Lock()
	c.views[key] = view
	c.mu.Unlock()
	return view, nil
}

func (c *eventClient) ListDatasetSubjects(ctx context.Context, spaceID, datasetID string) ([]upstream.Subject, error) {
	c.meta.mu.Lock()
	sm := c.meta.spaceLocked(spaceID)
	subjects, ok := sm.subjects[datasetID]
	c.meta.mu.Unlock()
	if !ok {
		var err error
		if subjects, err = c.Client.ListDatasetSubjects(ctx, spaceID, datasetID); err != nil {
			return nil, err
		}
		c.meta.mu.Lock()
		if c.meta.spaces[spaceID] == sm {
			sm.subjects[datasetID] = subjects
		}
		c.meta.mu.Unlock()
	}
	return append([]upstream.Subject(nil), subjects...), nil
}

func (c *eventClient) ListTagMembers(ctx context.Context, spaceID, tagID string) ([]upstream.TagMember, error) {
	c.meta.mu.Lock()
	sm := c.meta.spaceLocked(spaceID)
	members, ok := sm.members[tagID]
	c.meta.mu.Unlock()
	if !ok {
		var err error
		if members, err = c.Client.ListTagMembers(ctx, spaceID, tagID); err != nil {
			return nil, err
		}
		c.meta.mu.Lock()
		if c.meta.spaces[spaceID] == sm {
			sm.members[tagID] = members
		}
		c.meta.mu.Unlock()
	}
	return append([]upstream.TagMember(nil), members...), nil
}

// ageSplit 把候选标的按是否已证明年龄足够拆成两组；键变化（换了活动索引或 min_age_bars）时换一份缓存，
// 并从持久化里读回这个键已通过的标的。
func (m *MetaCache) ageSplit(ctx context.Context, key AgeKey, ids []string) (hit, miss []string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	slot := m.ageSlotLocked(ctx, key)
	for _, id := range ids {
		if _, ok := slot.ok[id]; ok {
			hit = append(hit, id)
		} else {
			miss = append(miss, id)
		}
	}
	return hit, miss
}

// ageRecord 登记本期探针通过的标的，并写入持久化。
func (m *MetaCache) ageRecord(ctx context.Context, key AgeKey, ids []string) {
	if len(ids) == 0 {
		return
	}
	m.mu.Lock()
	slot := m.ageSlotLocked(ctx, key)
	for _, id := range ids {
		slot.ok[id] = struct{}{}
	}
	ages := m.Ages
	m.mu.Unlock()
	// 持久化不在全局锁里做：写库慢时不能挡住其他实例读缓存。
	if ages != nil {
		_ = ages.SaveAgePassed(ctx, key.SpaceID, key.DatasetID, key.IndexID, key.MinAgeBars, key.Market, ids, time.Now())
	}
}

// ageSlotLocked 返回键对应的槽；槽不存在或属于旧的活动索引时换一份新的，并从持久化里读回这个键已通过的标的。
func (m *MetaCache) ageSlotLocked(ctx context.Context, key AgeKey) *ageSlot {
	label := key.SpaceID + "\x00" + key.DatasetID + "\x00" + strconv.Itoa(key.MinAgeBars) + "\x00" + key.Market
	if slot := m.ages[label]; slot != nil && slot.indexID == key.IndexID {
		return slot
	}
	slot := &ageSlot{indexID: key.IndexID, ok: map[string]struct{}{}}
	if m.ages == nil {
		m.ages = map[string]*ageSlot{}
	}
	m.ages[label] = slot
	if m.Ages == nil {
		return slot
	}
	if ids, err := m.Ages.LoadAgePassed(ctx, key.SpaceID, key.DatasetID, key.IndexID, key.MinAgeBars, key.Market); err == nil {
		for _, id := range ids {
			slot.ok[id] = struct{}{}
		}
	}
	return slot
}
