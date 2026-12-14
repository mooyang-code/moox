package subjectsync

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/tagattr"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
)

type fakeCategories struct {
	byBase map[string][]string
	err    error
	calls  *int
}

func (f fakeCategories) BaseCategories(context.Context) (map[string][]string, error) {
	if f.calls != nil {
		*f.calls++
	}
	return f.byBase, f.err
}

// 按产品分类与基础币剔除：股票代币、稳定币、补充的基础币都不进快照；没有配置剔除的标签不取分类。
// 取分类失败、配置的分类在产品列表里一个都没有、来源不提供分类、配置有空段、把快照剔空时都按失败处理，成员不变。
func TestTagSyncExcludesCategoriesAndBases(t *testing.T) {
	items := []marketdata.Instrument{
		{SubjectID: "BTC-USDT", BaseAsset: "BTC"},
		{SubjectID: "AAPLB-USDT", BaseAsset: "AAPLB"},
		{SubjectID: "USDC-USDT", BaseAsset: "USDC"},
		{SubjectID: "PAXG-USDT", BaseAsset: "PAXG"},
		{SubjectID: "ARB-USDT", BaseAsset: "ARB"},
	}
	categories := map[string][]string{"AAPLB": {"bstocks"}, "USDC": {"stablecoin"}, "ARB": {"layer1_layer2"}}
	tagWith := func(attrs map[string]string) *pb.Tag {
		tag := autoTag("crypto", "binance_spot", "auto", "binance", "spot")
		for k, v := range attrs {
			tag.Attributes[k] = v
		}
		return tag
	}
	run := func(tag *pb.Tag, lister CategoryLister, snapshot []marketdata.Instrument) (*fakeTagStore, error) {
		store := &fakeTagStore{applied: map[string]int{}}
		runner := &TagRunner{
			Store: store, Runs: newFakeRunStore(), FetchTimeout: time.Second, RetryDelays: []time.Duration{},
			Listers: Listers{{MarketID: "crypto", Source: "binance", InstrumentType: "spot"}: fakeSubjectLister{items: snapshot}},
		}
		if lister != nil {
			runner.Categories = CategoryListers{"binance": lister}
		}
		_, err := runner.runTag(context.Background(), tag, time.Now())
		return store, err
	}
	excludeBoth := map[string]string{tagattr.KeySyncExcludeCategories: "bStocks, stablecoin", tagattr.KeySyncExcludeBases: "paxg"}

	store, err := run(tagWith(excludeBoth), fakeCategories{byBase: categories}, items)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(store.lastItems["binance_spot"], ","); got != "ARB-USDT,BTC-USDT" {
		t.Fatalf("剔除后的快照 = %s", got)
	}

	// 只配基础币：不需要分类来源。
	store, err = run(tagWith(map[string]string{tagattr.KeySyncExcludeBases: "PAXG,USDC"}), nil, items)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(store.lastItems["binance_spot"], ","); got != "AAPLB-USDT,ARB-USDT,BTC-USDT" {
		t.Fatalf("只按基础币剔除 = %s", got)
	}

	// 没有配置剔除：不取分类，快照原样。
	calls := 0
	store, err = run(tagWith(nil), fakeCategories{byBase: categories, calls: &calls}, items)
	if err != nil || calls != 0 || store.applied["binance_spot"] != len(items) {
		t.Fatalf("未配置剔除：err=%v calls=%d applied=%d", err, calls, store.applied["binance_spot"])
	}

	failures := map[string]struct {
		tag      *pb.Tag
		lister   CategoryLister
		snapshot []marketdata.Instrument
	}{
		"取分类失败":   {tagWith(excludeBoth), fakeCategories{err: errors.New("timeout")}, items},
		"来源不提供分类": {tagWith(excludeBoth), nil, items},
		"配置有空段":   {tagWith(map[string]string{tagattr.KeySyncExcludeBases: "PAXG,"}), nil, items},
		"分类整体缺失":  {tagWith(excludeBoth), fakeCategories{byBase: map[string][]string{"AAPLB": {"bstocks"}}}, items},
		"把快照剔空":   {tagWith(excludeBoth), fakeCategories{byBase: categories}, items[1:3]},
	}
	for name, tc := range failures {
		store, err := run(tc.tag, tc.lister, tc.snapshot)
		if err == nil {
			t.Fatalf("%s：应当失败", name)
		}
		if _, applied := store.applied["binance_spot"]; applied {
			t.Fatalf("%s：失败时不能更新成员", name)
		}
	}
}
