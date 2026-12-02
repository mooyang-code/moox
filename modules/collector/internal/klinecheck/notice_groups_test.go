package klinecheck

import (
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/stretchr/testify/require"
)

func TestChunkRequestPropagatesNoticeGroups(t *testing.T) {
	plan := &marketfetch.Plan{
		V:        1,
		Executor: marketfetch.PlanExecutorSCF,
		Market:   marketfetch.PlanMarket{MarketID: "stockcn", InstrumentType: "equity", Provider: "tdx", SourceID: "normal_7709", MarketType: "equity"},
		Fetch:    marketfetch.PlanFetch{Concurrency: 4},
		Datasets: []marketfetch.PlanDataset{{
			DatasetID:    "ds_daily",
			Frequency:    "1d",
			OutputFields: []string{"close", "notice_count", "notice_g1"},
			NoticeGroups: [][]string{{"处罚", "立案"}, {"回购"}},
		}},
	}
	chunk := store.BackfillChunk{
		ChunkID:   "chk-1",
		DatasetID: "ds_daily",
		Frequency: "1d",
		SubjectID: "600519.XSHG",
		From:      time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC),
		To:        time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC),
	}
	for _, force := range []bool{false, true} {
		req, err := chunkRequest("stockcn", "moox-backfill", plan, chunk, force, 5)
		require.NoError(t, err)
		require.Equal(t, force, req.CompleteOnly)
		require.Len(t, req.Items, 1)
		require.Len(t, req.Targets, 1)
		require.Equal(t, [][]string{{"处罚", "立案"}, {"回购"}}, req.Items[0].NoticeGroups)
		require.Equal(t, [][]string{{"处罚", "立案"}, {"回购"}}, req.Targets[0].NoticeGroups)
	}
}
