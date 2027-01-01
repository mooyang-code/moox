package replay

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/mooyang-code/moox/packages/strategycore/sim"

	"github.com/mooyang-code/moox/modules/strategy/internal/store"
	"github.com/mooyang-code/moox/modules/strategy/internal/upstream"
	"github.com/mooyang-code/moox/packages/marketcalendar"
	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/period"
)

func TestReplayRecordsProgramAndCalendarEvidenceVersions(t *testing.T) {
	t.Setenv("MOOX_VERSION", "v1.2.3-test")

	t.Run("crypto replay records program_version and omits calendar_version", func(t *testing.T) {
		repo := openStore(t)
		job := startReplay(t, repo, "ev_crypto", replayDSL, 6)
		(&Runner{Store: repo, Client: &fakeClient{marketType: "spot"}, ChunkBars: 4, InitialEquity: 100}).Execute(context.Background(), job)

		done, err := repo.GetReplay(context.Background(), "ev_crypto")
		if err != nil {
			t.Fatal(err)
		}
		if done.Status != store.ReplaySucceeded {
			t.Fatalf("回放状态 = %q，期望 succeeded（error=%q）", done.Status, done.Error)
		}
		var got sim.Metrics
		if err := json.Unmarshal(done.MetricsJSON, &got); err != nil {
			t.Fatalf("解析 metrics_json 失败：%v", err)
		}
		if got.ProgramVersion != "v1.2.3-test" {
			t.Fatalf("program_version = %q，期望 v1.2.3-test", got.ProgramVersion)
		}
		if got.CalendarVersion != "" {
			t.Fatalf("crypto 回放的 calendar_version = %q，期望空串", got.CalendarVersion)
		}
	})

	t.Run("session calendar replay records embedded calendar data_version even on early failure", func(t *testing.T) {
		cnCal, err := marketcalendar.Load("cn_stock")
		if err != nil {
			t.Fatal(err)
		}
		if got := period.CalendarDataVersion("cn_stock"); got != cnCal.DataVersion() || got == "" {
			t.Fatalf("CalendarDataVersion(cn_stock) = %q，期望 %q", got, cnCal.DataVersion())
		}
		if got := period.CalendarDataVersion("crypto_24x7"); got != "" {
			t.Fatalf("CalendarDataVersion(crypto_24x7) = %q，期望空串", got)
		}

		repo := openStore(t)
		start := time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC)
		job := store.Replay{
			ReplayID:  "ev_cn_fail",
			DSLYaml:   replayDSL,
			DSLHash:   dsl.Hash([]byte(replayDSL)),
			Calendar:  "cn_stock",
			Bar:       "1d",
			SpaceID:   "stockcn",
			Tasks:     map[string]store.ReplayTask{"equity": {FactorTaskID: "ftask_cn", DatasetID: "dataset_factor_cn", ViewGeneration: "idx"}},
			StartTime: start,
			EndTime:   start.Add(48 * time.Hour),
			Factors:   map[string]string{},
			CreatedAt: start,
		}
		if err := repo.CreateReplay(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		claimed, found, err := repo.ClaimNextReplay(context.Background(), start)
		if err != nil || !found {
			t.Fatalf("认领失败：found=%v err=%v", found, err)
		}
		// Client 为 nil 触发提前失败，验证失败回放同样记录日历与程序版本证据。
		(&Runner{Store: repo, InitialEquity: 100}).Execute(context.Background(), claimed)

		done, err := repo.GetReplay(context.Background(), "ev_cn_fail")
		if err != nil {
			t.Fatal(err)
		}
		if done.Status != store.ReplayFailed {
			t.Fatalf("回放状态 = %q，期望 failed", done.Status)
		}
		var got sim.Metrics
		if err := json.Unmarshal(done.MetricsJSON, &got); err != nil {
			t.Fatalf("解析 metrics_json 失败：%v", err)
		}
		if got.CalendarVersion != cnCal.DataVersion() {
			t.Fatalf("calendar_version = %q，期望 %q", got.CalendarVersion, cnCal.DataVersion())
		}
		if got.ProgramVersion != "v1.2.3-test" {
			t.Fatalf("program_version = %q，期望 v1.2.3-test", got.ProgramVersion)
		}
	})

	t.Run("panic recovery preserves calendar_version and program_version", func(t *testing.T) {
		cnCal, err := marketcalendar.Load("cn_stock")
		if err != nil {
			t.Fatal(err)
		}
		repo := openStore(t)
		start := time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC)
		job := store.Replay{
			ReplayID:  "ev_cn_panic",
			DSLYaml:   replayDSL,
			DSLHash:   dsl.Hash([]byte(replayDSL)),
			Calendar:  "cn_stock",
			Bar:       "1d",
			SpaceID:   "stockcn",
			Tasks:     map[string]store.ReplayTask{"equity": {FactorTaskID: "ftask_cn", DatasetID: "dataset_factor_cn", ViewGeneration: "idx"}},
			StartTime: start,
			EndTime:   start.Add(48 * time.Hour),
			Factors:   map[string]string{},
			CreatedAt: start,
		}
		if err := repo.CreateReplay(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		claimed, found, err := repo.ClaimNextReplay(context.Background(), start)
		if err != nil || !found {
			t.Fatalf("认领失败：found=%v err=%v", found, err)
		}
		// 注入会触发 panic 的客户端，验证 defer recover 同样保留日历与程序版本证据。
		(&Runner{Store: repo, Client: &panicViewClient{}, InitialEquity: 100}).Execute(context.Background(), claimed)

		done, err := repo.GetReplay(context.Background(), "ev_cn_panic")
		if err != nil {
			t.Fatal(err)
		}
		if done.Status != store.ReplayFailed {
			t.Fatalf("回放状态 = %q，期望 failed", done.Status)
		}
		var got sim.Metrics
		if err := json.Unmarshal(done.MetricsJSON, &got); err != nil {
			t.Fatalf("解析 metrics_json 失败：%v", err)
		}
		if got.CalendarVersion != cnCal.DataVersion() {
			t.Fatalf("calendar_version = %q，期望 %q", got.CalendarVersion, cnCal.DataVersion())
		}
		if got.ProgramVersion != "v1.2.3-test" {
			t.Fatalf("program_version = %q，期望 v1.2.3-test", got.ProgramVersion)
		}
	})
}

type panicViewClient struct{ fakeClient }

func (panicViewClient) GetView(context.Context, string, string) (upstream.ViewInfo, error) {
	panic("simulated view panic")
}
