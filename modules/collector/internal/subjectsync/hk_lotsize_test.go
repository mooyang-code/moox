package subjectsync

import (
	"context"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	_ "github.com/mooyang-code/moox/modules/collector/internal/markets/stockhk"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/stockquote"
)

type fixedIndexLister struct {
	items []marketdata.Instrument
}

func (f fixedIndexLister) List(context.Context) ([]marketdata.Instrument, error) {
	return append([]marketdata.Instrument(nil), f.items...), nil
}

func TestTagRunnerPersistsHKLotSizeAttributesWithoutOverwritingMissing(t *testing.T) {
	hkTag := autoTag("stockhk", "hk_hsi", "auto", "tencent", "equity")
	hkTag.Attributes["sync.index"] = "HSI"
	store := &fakeTagStore{
		tags:    []*pb.Tag{hkTag},
		applied: map[string]int{},
		attributes: map[string]map[string]string{
			"00204.XHKG": {"lot_size": "2000", "lot_size_as_of": "2026-01-01"},
		},
	}
	runner := &TagRunner{
		Store: store,
		Runs:  newFakeRunStore(),
		Now:   func() time.Time { return time.Date(2026, 11, 18, 9, 0, 0, 0, time.UTC) },
		IndexListers: IndexListers{
			{MarketID: "stockhk", Source: "tencent", Index: "HSI"}: fixedIndexLister{items: []marketdata.Instrument{
				{SubjectID: "00700.XHKG", Name: "腾讯控股"},
				{SubjectID: "00005.XHKG", Name: "汇丰控股"},
				{SubjectID: "00204.XHKG", Name: "停牌港股"},
			}},
		},
		HKQuotes: func(_ context.Context, ids []string) (map[string]stockquote.Quote, error) {
			return map[string]stockquote.Quote{
				"00700.XHKG": {InstrumentID: "00700.XHKG", LotSize: 100},
				"00005.XHKG": {InstrumentID: "00005.XHKG", LotSize: 400},
				"00204.XHKG": {InstrumentID: "00204.XHKG", Halted: true, LotSize: 0},
			}, nil
		},
	}

	if err := runner.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce failed: %v", err)
	}
	if store.applied["hk_hsi"] != 3 {
		t.Fatalf("expected 3 applied hk_hsi members, got %d", store.applied["hk_hsi"])
	}
	if got := store.attributes["00700.XHKG"]["lot_size"]; got != "100" {
		t.Fatalf("00700.XHKG lot_size = %q, want 100", got)
	}
	if got := store.attributes["00700.XHKG"]["lot_size_as_of"]; got != "2026-11-18" {
		t.Fatalf("00700.XHKG lot_size_as_of = %q, want 2026-11-18", got)
	}
	if got := store.attributes["00005.XHKG"]["lot_size"]; got != "400" {
		t.Fatalf("00005.XHKG lot_size = %q, want 400", got)
	}
	// 停牌无手数返回的 00204.XHKG 不得被空手数覆盖旧值 2000
	if got := store.attributes["00204.XHKG"]["lot_size"]; got != "2000" {
		t.Fatalf("00204.XHKG existing lot_size overwritten: got %q, want 2000", got)
	}

	// 次日再次同步且手数未变：不得重复刷新 lot_size_as_of 递增 subjects_revision
	runner.Now = func() time.Time { return time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC) }
	runner.Runs = newFakeRunStore()
	if err := runner.RunOnce(context.Background()); err != nil {
		t.Fatalf("second RunOnce failed: %v", err)
	}
	if got := store.attributes["00700.XHKG"]["lot_size_as_of"]; got != "2026-11-18" {
		t.Fatalf("unchanged lot_size should keep original lot_size_as_of 2026-11-18, got %q", got)
	}
}
