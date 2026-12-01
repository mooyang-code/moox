package input

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
)

// datasetCountingClient 在 countingClient 之上统计 GetDataset 与 GetTag 的读取次数。
type datasetCountingClient struct {
	*countingClient
	datasets, tags int
}

func (c *datasetCountingClient) GetDataset(ctx context.Context, spaceID, datasetID string) (upstream.DatasetInfo, error) {
	c.datasets++
	return c.countingClient.GetDataset(ctx, spaceID, datasetID)
}

func (c *datasetCountingClient) GetTag(ctx context.Context, spaceID, tagID string) (upstream.TagInfo, error) {
	c.tags++
	return c.countingClient.GetTag(ctx, spaceID, tagID)
}

func readEventMetadata(t *testing.T, loader Loader) []upstream.Subject {
	t.Helper()
	event := loader.ForEvent()
	revalidator := event.Client.(interface {
		Revalidate(ctx context.Context, spaceID, datasetID string) error
	})
	for i := 0; i < 2; i++ { // 同一事件内多个实例：只校验一次
		if err := revalidator.Revalidate(context.Background(), "space", "dataset_factor_1h"); err != nil {
			t.Fatal(err)
		}
	}
	subjects, err := event.Client.ListDatasetSubjects(context.Background(), "space", "dataset_factor_1h")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := event.Client.ListTagMembers(context.Background(), "space", "majors"); err != nil {
		t.Fatal(err)
	}
	if _, err := event.Client.GetTag(context.Background(), "space", "binance_spot"); err != nil {
		t.Fatal(err)
	}
	return subjects
}

// 修订号不变时跨事件复用标的元数据，变化后重读；每个事件只查一次修订号。
func TestMetaCacheReusesAcrossEventsUntilRevisionChanges(t *testing.T) {
	fake := newFakeClient("spot")
	dataset := fake.datasets["dataset_factor_1h"]
	dataset.SubjectsRevision = 7
	fake.datasets["dataset_factor_1h"] = dataset
	client := &datasetCountingClient{countingClient: &countingClient{fakeClient: fake}}
	loader := Loader{Client: client, Meta: NewMetaCache()}

	for i := 0; i < 3; i++ {
		readEventMetadata(t, loader)
	}
	if client.datasets != 3 || client.subjects != 1 || client.members != 1 || client.tags != 1 {
		t.Fatalf("修订号不变时应只在首个事件读取：datasets=%d subjects=%d members=%d tags=%d", client.datasets, client.subjects, client.members, client.tags)
	}

	// 标的集合变化：修订号递增后，下一事件重读且看到新数据。
	fake.subjects["dataset_factor_1h"] = append(fake.subjects["dataset_factor_1h"], subject("NEW-USDT", true))
	dataset.SubjectsRevision = 8
	fake.datasets["dataset_factor_1h"] = dataset
	subjects := readEventMetadata(t, loader)
	if client.subjects != 2 || client.members != 2 || client.tags != 2 {
		t.Fatalf("修订号变化后应重读：subjects=%d members=%d tags=%d", client.subjects, client.members, client.tags)
	}
	found := false
	for _, s := range subjects {
		found = found || s.SubjectID == "NEW-USDT"
	}
	if !found {
		t.Fatal("重读后应包含新增标的")
	}

	// 修订号回到旧值也视为变化（只要与缓存的不相等）。
	dataset.SubjectsRevision = 7
	fake.datasets["dataset_factor_1h"] = dataset
	readEventMetadata(t, loader)
	if client.subjects != 3 {
		t.Fatalf("修订号不相等就应重读：subjects=%d", client.subjects)
	}
}

// 读取修订号失败时错误原样返回，调用方按基础设施错误处理，不使用缓存。
func TestMetaCacheRevalidateFailureIsReturned(t *testing.T) {
	fake := newFakeClient("spot")
	loader := Loader{Client: &countingClient{fakeClient: fake}, Meta: NewMetaCache()}
	event := loader.ForEvent()
	err := event.Client.(interface {
		Revalidate(ctx context.Context, spaceID, datasetID string) error
	}).Revalidate(context.Background(), "space", "ds_missing")
	if err == nil || errors.Is(err, upstream.ErrStale) {
		t.Fatalf("数据集不存在应返回读取错误：%v", err)
	}
}

// 经真实 LoadBar 连续处理多个事件：标的元数据跨事件复用，修订号变化后重读，修订号读取失败时返回错误。
func TestLoadBarUsesMetaCacheAcrossEvents(t *testing.T) {
	fake := newFakeClient("spot")
	resolved, program, err := Resolve(context.Background(), fake, "space", []string{"ftask_1h"}, parseStrategy(t, exampleDSL))
	if err != nil {
		t.Fatal(err)
	}
	fake.rows = func(query upstream.Query) ([]upstream.Row, uint64, error) {
		return rowsAt(query.Start, map[string]map[string]float64{"ETH-USDT": {"close": 10, "ma_20": 9, "bias_q_20": 0.5, "quote_volume_mean_20": 3e6, "quote_volume_mean_q_20": 0.4}}), 9, nil
	}
	client := &datasetCountingClient{countingClient: &countingClient{fakeClient: fake}}
	loader := Loader{Client: client, Meta: NewMetaCache()}
	loadEvent := func() error {
		_, err := loader.ForEvent().LoadBar(context.Background(), "space", resolved, program, Bar{BarStart: barStart})
		return err
	}

	for i := 0; i < 3; i++ {
		if err := loadEvent(); err != nil {
			t.Fatal(err)
		}
	}
	if client.subjects != 1 || client.members != 1 {
		t.Fatalf("三个事件应只读一次标的元数据：subjects=%d members=%d", client.subjects, client.members)
	}
	if client.datasets != 3 {
		t.Fatalf("每个事件应校验一次修订号：datasets=%d", client.datasets)
	}

	dataset := fake.datasets["dataset_factor_1h"]
	dataset.SubjectsRevision++
	fake.datasets["dataset_factor_1h"] = dataset
	if err := loadEvent(); err != nil {
		t.Fatal(err)
	}
	if client.subjects != 2 || client.members != 2 {
		t.Fatalf("修订号变化后应重读：subjects=%d members=%d", client.subjects, client.members)
	}

	delete(fake.datasets, "dataset_factor_1h")
	subjectsBefore := client.subjects
	if err := loadEvent(); err == nil {
		t.Fatal("修订号读取失败时 LoadBar 应返回错误，而不是使用缓存")
	}
	if client.subjects != subjectsBefore {
		t.Fatal("修订号读取失败后不应继续读取标的元数据")
	}
}

// 年龄探针通过的标的跨周期缓存：第二期不再发探针查询；活动索引变化后重新探针。
func TestAgeProbeCacheSkipsQueryUntilIndexChanges(t *testing.T) {
	client := newFakeClient("spot")
	strategy := parseStrategy(t, strings.Replace(exampleDSL, "universe:\n", "universe:\n  min_age_bars: 24\n", 1))
	resolved, program, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, strategy)
	if err != nil {
		t.Fatal(err)
	}
	client.rows = func(query upstream.Query) ([]upstream.Row, uint64, error) {
		if len(query.Columns) == 1 && query.Columns[0] == ageProbeColumn {
			// 探针查询：全部候选都有窗口内的行。
			return rowsAt(query.Start, map[string]map[string]float64{"BTC-USDT": {"close": 1}, "ETH-USDT": {"close": 1}, "SOL-USDT": {"close": 1}}), 11, nil
		}
		return rowsAt(query.Start, map[string]map[string]float64{"ETH-USDT": {"close": 10, "ma_20": 9, "bias_q_20": 0.5, "quote_volume_mean_20": 3e6, "quote_volume_mean_q_20": 0.4}}), 11, nil
	}
	loader := Loader{Client: client, Meta: NewMetaCache()}
	probes := func() int {
		count := 0
		for _, query := range client.queries {
			if len(query.Columns) == 1 && query.Columns[0] == ageProbeColumn {
				count++
			}
		}
		return count
	}
	load := func() {
		t.Helper()
		if _, err := loader.ForEvent().LoadBar(context.Background(), "space", resolved, program, Bar{BarStart: barStart}); err != nil {
			t.Fatalf("装配失败：%v", err)
		}
	}
	load()
	if probes() != 1 {
		t.Fatalf("第一期应发 1 次探针查询：%d", probes())
	}
	load()
	if probes() != 1 {
		t.Fatalf("已证明年龄足够的标的不应再探针：%d", probes())
	}
	view := client.views["dataset_factor_1h"]
	view.ActiveIndexID = "idx_b"
	client.views["dataset_factor_1h"] = view
	load()
	if probes() != 2 {
		t.Fatalf("活动索引变化后应重新探针：%d", probes())
	}
}

// memoryAgeStore 是内存里的 AgeStore，用来模拟跨重启的持久化。
type memoryAgeStore struct{ saved map[string][]string }

func (m *memoryAgeStore) LoadAgePassed(_ context.Context, spaceID, datasetID, indexID string, minAgeBars int, market string) ([]string, error) {
	return m.saved[fmt.Sprintf("%s|%s|%s|%d|%s", spaceID, datasetID, indexID, minAgeBars, market)], nil
}

func (m *memoryAgeStore) SaveAgePassed(_ context.Context, spaceID, datasetID, indexID string, minAgeBars int, market string, ids []string, _ time.Time) error {
	key := fmt.Sprintf("%s|%s|%s|%d|%s", spaceID, datasetID, indexID, minAgeBars, market)
	m.saved[key] = append(m.saved[key], ids...)
	return nil
}

// 持久化后“重启”（新的 MetaCache）第一期也不再探针。
func TestAgeProbePersistsAcrossRestart(t *testing.T) {
	client := newFakeClient("spot")
	strategy := parseStrategy(t, strings.Replace(exampleDSL, "universe:\n", "universe:\n  min_age_bars: 24\n", 1))
	resolved, program, err := Resolve(context.Background(), client, "space", []string{"ftask_1h"}, strategy)
	if err != nil {
		t.Fatal(err)
	}
	client.rows = func(query upstream.Query) ([]upstream.Row, uint64, error) {
		if len(query.Columns) == 1 && query.Columns[0] == ageProbeColumn {
			return rowsAt(query.Start, map[string]map[string]float64{"BTC-USDT": {"close": 1}, "ETH-USDT": {"close": 1}, "SOL-USDT": {"close": 1}}), 11, nil
		}
		return rowsAt(query.Start, map[string]map[string]float64{"ETH-USDT": {"close": 10, "ma_20": 9, "bias_q_20": 0.5, "quote_volume_mean_20": 3e6, "quote_volume_mean_q_20": 0.4}}), 11, nil
	}
	store := &memoryAgeStore{saved: map[string][]string{}}
	probes := func() int {
		count := 0
		for _, query := range client.queries {
			if len(query.Columns) == 1 && query.Columns[0] == ageProbeColumn {
				count++
			}
		}
		return count
	}
	load := func(meta *MetaCache) {
		t.Helper()
		if _, err := (Loader{Client: client, Meta: meta}).ForEvent().LoadBar(context.Background(), "space", resolved, program, Bar{BarStart: barStart}); err != nil {
			t.Fatalf("装配失败：%v", err)
		}
	}
	first := NewMetaCache()
	first.Ages = store
	load(first)
	if probes() != 1 || len(store.saved) != 1 {
		t.Fatalf("第一期应探针一次并持久化：probes=%d saved=%v", probes(), store.saved)
	}
	restarted := NewMetaCache()
	restarted.Ages = store
	load(restarted)
	if probes() != 1 {
		t.Fatalf("重启后应从持久化读回，不再探针：%d", probes())
	}
}

// 多空间共用同一个 MetaCache：按 spaceID 独立维护修订号与缓存，切换空间或另一个空间修订号变化不会清空本空间缓存。
func TestMetaCacheIsolatesRevisionsBySpace(t *testing.T) {
	fake := newFakeClient("spot")
	dsCrypto := fake.datasets["dataset_factor_1h"]
	dsCrypto.SubjectsRevision = 10
	fake.datasets["dataset_factor_1h"] = dsCrypto
	dsStock := dsCrypto
	dsStock.DatasetID = "dataset_stock_1d"
	dsStock.SubjectsRevision = 20
	fake.datasets["dataset_stock_1d"] = dsStock
	fake.subjects["dataset_stock_1d"] = []upstream.Subject{subject("000001.SZ", true)}
	fake.tags["cn_main"] = []string{"000001.SZ"}
	fake.tagMarkets["cn_main"] = "equity"

	client := &datasetCountingClient{countingClient: &countingClient{fakeClient: fake}}
	loader := Loader{Client: client, Meta: NewMetaCache()}
	read := func(spaceID, datasetID, tagID string) {
		t.Helper()
		event := loader.ForEvent()
		revalidator := event.Client.(interface {
			Revalidate(ctx context.Context, spaceID, datasetID string) error
		})
		if err := revalidator.Revalidate(context.Background(), spaceID, datasetID); err != nil {
			t.Fatal(err)
		}
		if _, err := event.Client.ListDatasetSubjects(context.Background(), spaceID, datasetID); err != nil {
			t.Fatal(err)
		}
		if _, err := event.Client.ListTagMembers(context.Background(), spaceID, tagID); err != nil {
			t.Fatal(err)
		}
		if _, err := event.Client.GetTag(context.Background(), spaceID, tagID); err != nil {
			t.Fatal(err)
		}
	}

	// 交替读取两个空间各两轮：每个空间只读一次上游元数据，不互相清空。
	for i := 0; i < 2; i++ {
		read("crypto", "dataset_factor_1h", "majors")
		read("stockcn", "dataset_stock_1d", "cn_main")
	}
	if client.subjects != 2 || client.members != 2 || client.tags != 2 {
		t.Fatalf("两空间交替读取不应互相清空缓存：subjects=%d members=%d tags=%d", client.subjects, client.members, client.tags)
	}

	// 只递增 stockcn 的修订号：stockcn 重读，crypto 仍命中缓存。
	dsStock.SubjectsRevision = 21
	fake.datasets["dataset_stock_1d"] = dsStock
	read("stockcn", "dataset_stock_1d", "cn_main")
	read("crypto", "dataset_factor_1h", "majors")
	if client.subjects != 3 || client.members != 3 || client.tags != 3 {
		t.Fatalf("仅修订号变化的空间应重读：subjects=%d members=%d tags=%d", client.subjects, client.members, client.tags)
	}
}
