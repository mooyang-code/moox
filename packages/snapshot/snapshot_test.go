package snapshot

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mooyang-code/moox/packages/factorexpr/panel"
)

func ptrInt64(v int64) *int64 { return &v }

func TestParquetDeterministicRoundTripAndEmptyTables(t *testing.T) {
	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	t1 := time.Date(2025, 1, 1, 1, 0, 0, 0, time.UTC).UnixMilli()
	t2 := time.Date(2025, 1, 1, 2, 0, 0, 0, time.UTC).UnixMilli()

	writeOnce := func(dir string) map[string]FileDigest {
		digests := map[string]FileDigest{}

		cols := []ColumnSchema{
			{Name: "open", Type: ColumnTypeDouble, Fill: panel.FillPrevClose},
			{Name: "close", Type: ColumnTypeDouble, Fill: panel.FillPrevClose},
			{Name: "volume", Type: ColumnTypeDouble, Fill: panel.FillZero},
			{Name: "funding_count", Type: ColumnTypeInt, Fill: panel.FillZero},
			{Name: "is_st", Type: ColumnTypeBool, Fill: panel.FillPrev},
			{Name: "note", Type: ColumnTypeString, Fill: panel.FillPrev},
		}
		bw, err := NewBarsWriter(filepath.Join(dir, "bars_ds1_1h.parquet"), cols, 0o644)
		require.NoError(t, err)
		ordered := bw.Columns()
		require.Equal(t, []string{"close", "funding_count", "is_st", "note", "open", "volume"}, []string{
			ordered[0].Name, ordered[1].Name, ordered[2].Name, ordered[3].Name, ordered[4].Name, ordered[5].Name,
		})
		require.NoError(t, bw.WriteRow(BarRow{
			BarStart: t0, SubjectID: "BTC-USDT", SeriesTag: "spot",
			Values: []BarValue{
				{Float: 100.5},
				{Int: 3},
				{Bool: false},
				{Str: "ok"},
				{Float: 99.5},
				{Float: 1234.5},
			},
		}))
		// 测试 NULL / NaN 往返一致。
		require.NoError(t, bw.WriteRow(BarRow{
			BarStart: t1, SubjectID: "BTC-USDT", SeriesTag: "spot",
			Values: []BarValue{
				{Float: math.NaN()},
				{Null: true},
				{Null: true},
				{Null: true},
				{Null: true},
				{Float: 0},
			},
		}))
		require.NoError(t, bw.WriteRow(BarRow{
			BarStart: t2, SubjectID: "ETH-USDT", SeriesTag: "",
			Values: []BarValue{
				{Float: 2000.25},
				{Int: 0},
				{Bool: true},
				{Str: ""},
				{Float: 1990.0},
				{Float: 500.0},
			},
		}))
		bd, err := bw.Close()
		require.NoError(t, err)
		digests["bars"] = bd

		ud, err := WriteUniverse(filepath.Join(dir, UniverseFileName), []UniverseRow{
			{SubjectID: "ETH-USDT", Market: "swap", ListedAt: ptrInt64(t0), DelistedAt: ptrInt64(t2), FirstBarStart: ptrInt64(t2)},
			{SubjectID: "BTC-USDT", Market: "spot", ListedAt: ptrInt64(t0), FirstBarStart: ptrInt64(t0)},
		}, 0o644)
		require.NoError(t, err)
		digests["universe"] = ud

		td, err := WriteTradable(filepath.Join(dir, TradableFileName), []TradableRow{
			{Market: "spot", SubjectID: "BTC-USDT", EffectiveFrom: t0, Tradable: true, MarketAvailable: true, TradingStatus: "trading", Source: "tag_history"},
		}, 0o644)
		require.NoError(t, err)
		digests["tradable"] = td

		// 验证空表也能正常写出并确定性读取。
		pd, err := WriteTagsPIT(filepath.Join(dir, TagsPITFileName), nil, 0o644)
		require.NoError(t, err)
		digests["tags_pit"] = pd

		return digests
	}

	dir1 := t.TempDir()
	dir2 := t.TempDir()
	d1 := writeOnce(dir1)
	d2 := writeOnce(dir2)
	require.Equal(t, d1, d2, "两次写入所有 Parquet 文件的 SHA-256、字节数与行数必须完全一致")

	// 校验数据往返精度与 NULL 语义。
	var gotBars []BarRow
	gotCols, err := ReadBars(filepath.Join(dir1, "bars_ds1_1h.parquet"), nil, func(row BarRow) error {
		gotBars = append(gotBars, row)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, gotCols, 6)
	require.Equal(t, panel.FillPrevClose, gotCols[0].Fill)
	require.Len(t, gotBars, 3)
	require.Equal(t, t0, gotBars[0].BarStart)
	require.Equal(t, 100.5, gotBars[0].Values[0].Float)
	require.Equal(t, int64(3), gotBars[0].Values[1].Int)
	require.Equal(t, "ok", gotBars[0].Values[3].Str)
	// 第 2 行 NaN/Null 全部还原为 Null。
	for i := 0; i < 5; i++ {
		require.True(t, gotBars[1].Values[i].Null, "col %d should be null", i)
	}
	require.False(t, gotBars[1].Values[5].Null)
	require.Equal(t, 0.0, gotBars[1].Values[5].Float)
	// 第 3 行空字符串与 NULL 区分保留。
	require.False(t, gotBars[2].Values[3].Null)
	require.Equal(t, "", gotBars[2].Values[3].Str)

	gotUni, err := ReadUniverse(filepath.Join(dir1, UniverseFileName))
	require.NoError(t, err)
	require.Len(t, gotUni, 2)
	require.Equal(t, "BTC-USDT", gotUni[0].SubjectID)
	require.Nil(t, gotUni[0].DelistedAt)
	require.Equal(t, "ETH-USDT", gotUni[1].SubjectID)
	require.NotNil(t, gotUni[1].DelistedAt)
	require.Equal(t, t2, *gotUni[1].DelistedAt)

	gotTrad, err := ReadTradable(filepath.Join(dir1, TradableFileName))
	require.NoError(t, err)
	require.Len(t, gotTrad, 1)
	require.Nil(t, gotTrad[0].EffectiveTo)

	gotTags, err := ReadTagsPIT(filepath.Join(dir1, TagsPITFileName))
	require.NoError(t, err)
	require.Empty(t, gotTags)
}

func TestBarsWriterRejectsUnsortedAndDuplicate(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bars_dup_1h.parquet")
	bw, err := NewBarsWriter(p, []ColumnSchema{{Name: "close", Type: ColumnTypeDouble}}, 0o644)
	require.NoError(t, err)
	defer bw.Abort()
	require.NoError(t, bw.WriteRow(BarRow{BarStart: 2000, SubjectID: "B", Values: []BarValue{{Float: 1}}}))
	require.ErrorContains(t, bw.WriteRow(BarRow{BarStart: 2000, SubjectID: "B", Values: []BarValue{{Float: 2}}}), "主键重复")
	require.ErrorContains(t, bw.WriteRow(BarRow{BarStart: 1000, SubjectID: "A", Values: []BarValue{{Float: 2}}}), "升序")
}

func TestPITStatusReconstructTradableAndFinalClip(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	t1 := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	finalAt := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	tPost := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC).UnixMilli()

	events := []TagPITRow{
		// swap 标签有早于 t0 的 derived 锚点 + 后续 baseline 锚点与 live 停牌/下架事件。
		{CID: 1, TagID: "binance_swap", SubjectID: "", EffectiveAt: t0, EventType: "anchor", Source: "derived", EvidenceHash: "sha256:aaa"},
		{CID: 2, TagID: "binance_swap", SubjectID: "BTC-USDT", EffectiveAt: t0, EventType: "active", TradingStatus: "trading", Source: "derived", EvidenceHash: "sha256:aaa"},
		{CID: 3, TagID: "binance_swap", SubjectID: "LUNA-USDT", EffectiveAt: t0, EventType: "active", TradingStatus: "trading", Source: "derived", EvidenceHash: "sha256:aaa"},
		{CID: 4, TagID: "binance_swap", SubjectID: "LUNA-USDT", EffectiveAt: t1, EventType: "active", TradingStatus: "suspended", Source: "live_trigger"},
		// 终审起点之后发生的退市与新币上市。
		{CID: 5, TagID: "binance_swap", SubjectID: "LUNA-USDT", EffectiveAt: tPost, EventType: "inactive", TradingStatus: "delisted", Source: "live_trigger"},
		{CID: 6, TagID: "binance_swap", SubjectID: "NEW-USDT", EffectiveAt: tPost, EventType: "active", TradingStatus: "trading", Source: "live_trigger"},
		// 另一个手动标签的锚点晚于 t0：不应污染 binance_swap 的 PIT 结论。
		{CID: 7, TagID: "manual_watch", SubjectID: "", EffectiveAt: t1, EventType: "anchor", Source: "baseline"},
	}

	status := EvaluateTagPITStatus([]string{"binance_swap", "manual_watch", "empty_tag"}, events, t0, true)
	require.True(t, status["binance_swap"].PointInTimeComplete)
	require.False(t, status["binance_swap"].SurvivorshipBias)
	require.Equal(t, "sha256:aaa", status["binance_swap"].EvidenceHash)

	require.False(t, status["manual_watch"].PointInTimeComplete)
	require.True(t, status["manual_watch"].SurvivorshipBias)
	require.Equal(t, "anchor_after_snapshot_from", status["manual_watch"].Reason)

	require.False(t, status["empty_tag"].PointInTimeComplete)
	require.True(t, status["empty_tag"].SurvivorshipBias)
	require.Equal(t, "no_anchor", status["empty_tag"].Reason)

	// 验证同毫秒多事件与 baseline 重置语义。
	memT1 := ReconstructTagMembership(events, "binance_swap", t1)
	require.Equal(t, "suspended", memT1["LUNA-USDT"].TradingStatus)
	require.True(t, memT1["LUNA-USDT"].Active)
	require.NotContains(t, memT1, "NEW-USDT")

	tagMarkets := map[string]string{"binance_swap": "swap"}
	tradableFull := BuildTradableIntervals(tagMarkets, events, map[MarketSubject]int64{
		{Market: "swap", SubjectID: "BTC-USDT"}: t0,
	})
	tradableResearch := ClipTradableForResearch(tradableFull, finalAt)
	for _, r := range tradableResearch {
		require.Less(t, r.EffectiveFrom, finalAt)
		require.NotEqual(t, "NEW-USDT", r.SubjectID)
		if r.SubjectID == "LUNA-USDT" && r.TradingStatus == "suspended" {
			require.Nil(t, r.EffectiveTo, "跨越终审起点的区间终点必须置空，避免泄漏终审期退市时间")
		}
	}

	tagsResearch := ClipTagsPITForResearch(events, finalAt)
	for _, ev := range tagsResearch {
		require.Less(t, ev.EffectiveAt, finalAt)
	}

	uniFull := []UniverseRow{
		{SubjectID: "BTC-USDT", Market: "swap", ListedAt: ptrInt64(t0), FirstBarStart: ptrInt64(t0)},
		{SubjectID: "LUNA-USDT", Market: "swap", ListedAt: ptrInt64(t0), DelistedAt: ptrInt64(tPost), FirstBarStart: ptrInt64(t0)},
		{SubjectID: "NEW-USDT", Market: "swap", ListedAt: ptrInt64(tPost), FirstBarStart: ptrInt64(tPost)},
	}
	uniResearch := ClipUniverseForResearch(uniFull, finalAt, map[MarketSubject]int64{
		{Market: "swap", SubjectID: "BTC-USDT"}:  t0,
		{Market: "swap", SubjectID: "LUNA-USDT"}: t0,
	}, tagsResearch, tagMarkets)
	require.Len(t, uniResearch, 2)
	require.Equal(t, "BTC-USDT", uniResearch[0].SubjectID)
	require.Equal(t, "LUNA-USDT", uniResearch[1].SubjectID)
	require.Nil(t, uniResearch[1].DelistedAt, "delisted_at >= final-from 必须置空")
}

func TestVerifyDirDetectsTampering(t *testing.T) {
	dir := t.TempDir()
	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)

	bw, err := NewBarsWriter(filepath.Join(dir, "bars_ds_1h.parquet"), []ColumnSchema{{Name: "close", Type: ColumnTypeDouble, Fill: panel.FillPrevClose}}, 0o644)
	require.NoError(t, err)
	require.NoError(t, bw.WriteRow(BarRow{BarStart: t0.UnixMilli(), SubjectID: "BTC", Values: []BarValue{{Float: 100}}}))
	bd, err := bw.Close()
	require.NoError(t, err)

	ud, err := WriteUniverse(filepath.Join(dir, UniverseFileName), []UniverseRow{{SubjectID: "BTC", Market: "spot", FirstBarStart: ptrInt64(t0.UnixMilli())}}, 0o644)
	require.NoError(t, err)
	td, err := WriteTradable(filepath.Join(dir, TradableFileName), nil, 0o644)
	require.NoError(t, err)
	pd, err := WriteTagsPIT(filepath.Join(dir, TagsPITFileName), nil, 0o644)
	require.NoError(t, err)

	files := []FileDigest{bd, ud, td, pd}
	m := Manifest{
		SchemaVersion: SchemaVersion,
		MooXTag:       "v1.0.0",
		MooXCommitSHA: "abcdef",
		SpaceID:       "crypto",
		From:          t0.Format(time.RFC3339),
		To:            t1.Format(time.RFC3339),
		ContentSHA256: ComputeContentSHA256(files),
		Datasets: []DatasetManifest{{
			DatasetID:      "ds",
			Bar:            "1h",
			File:           bd.Path,
			HasCloseColumn: true,
			Columns:        []ColumnSchema{{Name: "close", Type: ColumnTypeDouble, Fill: panel.FillPrevClose}},
			Rows:           bd.Rows,
		}},
		Files: files,
	}
	require.NoError(t, WriteManifest(filepath.Join(dir, ManifestFileName), m, 0o644))

	res, err := VerifyDir(dir)
	require.NoError(t, err)
	require.Equal(t, 4, res.FilesVerified)
	require.Equal(t, int64(2), res.TotalRows)

	// 篡改 Parquet 文件任意一个字节，VerifyDir 必须报错。
	target := filepath.Join(dir, bd.Path)
	raw, err := os.ReadFile(target)
	require.NoError(t, err)
	raw[len(raw)/2] ^= 0xff
	require.NoError(t, os.WriteFile(target, raw, 0o644))

	_, err = VerifyDir(dir)
	require.Error(t, err)
}

func TestVerifyDirFinalIDAndContentSHA256Invariants(t *testing.T) {
	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	finalFrom := t0.Format(time.RFC3339)

	// ComputeFinalID 仅依赖 (space_id, final_from)，不随文件内容或 --to 漂移。
	id1 := ComputeFinalID("crypto", finalFrom)
	id2 := ComputeFinalID("crypto", finalFrom)
	require.Equal(t, id1, id2)
	require.NotEqual(t, id1, ComputeFinalID("stockcn", finalFrom))
	require.NotEqual(t, id1, ComputeFinalID("crypto", t1.Format(time.RFC3339)))

	makeDir := func(mutate func(*Manifest)) string {
		dir := t.TempDir()
		bw, err := NewBarsWriter(filepath.Join(dir, "bars_ds_1h.parquet"), []ColumnSchema{{Name: "close", Type: ColumnTypeDouble, Fill: panel.FillPrevClose}}, 0o644)
		require.NoError(t, err)
		require.NoError(t, bw.WriteRow(BarRow{BarStart: t0.UnixMilli(), SubjectID: "BTC", Values: []BarValue{{Float: 100}}}))
		bd, err := bw.Close()
		require.NoError(t, err)
		ud, err := WriteUniverse(filepath.Join(dir, UniverseFileName), nil, 0o644)
		require.NoError(t, err)
		td, err := WriteTradable(filepath.Join(dir, TradableFileName), nil, 0o644)
		require.NoError(t, err)
		pd, err := WriteTagsPIT(filepath.Join(dir, TagsPITFileName), nil, 0o644)
		require.NoError(t, err)
		files := []FileDigest{bd, ud, td, pd}
		m := Manifest{
			SchemaVersion: SchemaVersion,
			MooXTag:       "v1.0.0",
			MooXCommitSHA: "abc",
			SpaceID:       "crypto",
			From:          t0.Format(time.RFC3339),
			To:            t1.Format(time.RFC3339),
			ContentSHA256: ComputeContentSHA256(files),
			Datasets: []DatasetManifest{{
				DatasetID:      "ds",
				Bar:            "1h",
				File:           bd.Path,
				HasCloseColumn: true,
				Columns:        []ColumnSchema{{Name: "close", Type: ColumnTypeDouble, Fill: panel.FillPrevClose}},
				Rows:           bd.Rows,
			}},
			Files: files,
		}
		if mutate != nil {
			mutate(&m)
		}
		require.NoError(t, WriteManifest(filepath.Join(dir, ManifestFileName), m, 0o644))
		return dir
	}

	// 非终审快照不得携带 final_id。
	_, err := VerifyDir(makeDir(func(m *Manifest) {
		m.Final = false
		m.FinalID = id1
	}))
	require.ErrorContains(t, err, "不得携带 final_id")

	// 终审快照篡改 final_id 必须报错。
	_, err = VerifyDir(makeDir(func(m *Manifest) {
		m.Final = true
		m.FinalFrom = finalFrom
		m.FinalID = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	}))
	require.ErrorContains(t, err, "final_id 不匹配")

	// 篡改 content_sha256 或删除 content_sha256 必须报错。
	_, err = VerifyDir(makeDir(func(m *Manifest) {
		m.ContentSHA256 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	}))
	require.ErrorContains(t, err, "content_sha256 不匹配")

	_, err = VerifyDir(makeDir(func(m *Manifest) {
		m.ContentSHA256 = ""
	}))
	require.ErrorContains(t, err, "缺少 content_sha256")

	// 非规范 UTC final_from（如 +00:00）必须报错。
	_, err = VerifyDir(makeDir(func(m *Manifest) {
		m.Final = true
		m.FinalFrom = "2025-01-01T00:00:00+00:00"
		m.FinalID = ComputeFinalID("crypto", m.FinalFrom)
	}))
	require.ErrorContains(t, err, "规范 UTC RFC3339")

	// 合法终审快照通过。
	res, err := VerifyDir(makeDir(func(m *Manifest) {
		m.Final = true
		m.FinalFrom = finalFrom
		m.FinalID = id1
	}))
	require.NoError(t, err)
	require.True(t, res.Final)
	require.Equal(t, id1, res.FinalID)
}

func TestBuildTradablePreBaselinePrefixTagRemovalVsDelistedAndClipRelist(t *testing.T) {
	t0 := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	tBase := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	tDrop := time.Date(2024, 7, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	tDelist := time.Date(2024, 8, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	tFinal := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	tPost := time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC).UnixMilli()

	tagMarkets := map[string]string{"idx": "equity"}
	events := []TagPITRow{
		{CID: 1, TagID: "idx", SubjectID: "", EffectiveAt: tBase, EventType: "anchor", Source: "baseline"},
		{CID: 2, TagID: "idx", SubjectID: "A", EffectiveAt: tBase, EventType: "active", TradingStatus: "trading", Source: "baseline"},
		{CID: 3, TagID: "idx", SubjectID: "B", EffectiveAt: tBase, EventType: "active", TradingStatus: "trading", Source: "baseline"},
		// A 被调出指数成分（非退市）
		{CID: 4, TagID: "idx", SubjectID: "A", EffectiveAt: tDrop, EventType: "removed", TradingStatus: "trading", Source: "live_trigger"},
		// B 处于 active+delisted（未先置 inactive）
		{CID: 5, TagID: "idx", SubjectID: "B", EffectiveAt: tDelist, EventType: "active", TradingStatus: "delisted", Source: "live_trigger"},
	}

	trad := BuildTradableIntervals(tagMarkets, events, map[MarketSubject]int64{
		{Market: "equity", SubjectID: "A"}: t0,
		{Market: "equity", SubjectID: "B"}: t0,
	})

	bySubj := map[string][]TradableRow{}
	for _, r := range trad {
		bySubj[r.SubjectID] = append(bySubj[r.SubjectID], r)
	}
	// A 应有 3 段：[t0, tBase) bars_inferred -> [tBase, tDrop) trading -> [tDrop, nil) inactive (market_available=true!)
	require.Len(t, bySubj["A"], 3)
	require.Equal(t, "bars_inferred", bySubj["A"][0].Source)
	require.Equal(t, t0, bySubj["A"][0].EffectiveFrom)
	require.NotNil(t, bySubj["A"][0].EffectiveTo)
	require.Equal(t, tBase, *bySubj["A"][0].EffectiveTo)
	require.Equal(t, "trading", bySubj["A"][1].TradingStatus)
	require.False(t, bySubj["A"][2].Tradable)
	require.True(t, bySubj["A"][2].MarketAvailable, "非退市标签移出不应标为市场不可用")
	require.Equal(t, "inactive", bySubj["A"][2].TradingStatus)

	// B 的 active+delisted 必须置 market_available=false 与 trading_status="delisted"。
	require.Len(t, bySubj["B"], 3)
	require.False(t, bySubj["B"][2].Tradable)
	require.False(t, bySubj["B"][2].MarketAvailable)
	require.Equal(t, "delisted", bySubj["B"][2].TradingStatus)

	// ClipUniverseForResearch：
	//  - OLD_ADDED 虽 listed_at < tFinal 但终审前既无行情也无 PIT 事件 -> 必须排除；
	//  - RELIST 终审前有行情但重上市后 listed_at >= tFinal -> 必须保留且 listed_at 回退到终审前首根行情。
	uniFull := []UniverseRow{
		{SubjectID: "OLD_ADDED", Market: "equity", ListedAt: ptrInt64(t0)},
		{SubjectID: "RELIST", Market: "equity", ListedAt: ptrInt64(tPost), FirstBarStart: ptrInt64(t0)},
	}
	clipped := ClipUniverseForResearch(uniFull, tFinal, map[MarketSubject]int64{
		{Market: "equity", SubjectID: "RELIST"}: t0,
	}, nil, tagMarkets)
	require.Len(t, clipped, 1)
	require.Equal(t, "RELIST", clipped[0].SubjectID)
	require.NotNil(t, clipped[0].ListedAt)
	require.Equal(t, t0, *clipped[0].ListedAt)

	// 验证 derived inactive+delisted 后遇到 baseline anchor（且基线不含该退市标的）时绝不复活为 market_available=true。
	delistAcrossBaseline := []TagPITRow{
		{CID: 1, TagID: "idx", SubjectID: "", EffectiveAt: t0, EventType: "anchor", Source: "derived"},
		{CID: 2, TagID: "idx", SubjectID: "LUNA", EffectiveAt: t0, EventType: "active", TradingStatus: "trading", Source: "derived"},
		{CID: 3, TagID: "idx", SubjectID: "BTC", EffectiveAt: t0, EventType: "active", TradingStatus: "trading", Source: "derived"},
		{CID: 4, TagID: "idx", SubjectID: "LUNA", EffectiveAt: tDrop, EventType: "inactive", TradingStatus: "delisted", Source: "derived"},
		{CID: 5, TagID: "idx", SubjectID: "", EffectiveAt: tDelist, EventType: "anchor", Source: "baseline"},
		{CID: 6, TagID: "idx", SubjectID: "BTC", EffectiveAt: tDelist, EventType: "active", TradingStatus: "trading", Source: "baseline"},
	}
	trad2 := BuildTradableIntervals(tagMarkets, delistAcrossBaseline, nil)
	var lunaRows []TradableRow
	for _, r := range trad2 {
		if r.SubjectID == "LUNA" {
			lunaRows = append(lunaRows, r)
		}
	}
	require.Len(t, lunaRows, 2, "退市标的跨 baseline anchor 不得被拆段或复活")
	require.Equal(t, "trading", lunaRows[0].TradingStatus)
	require.Equal(t, tDrop, lunaRows[1].EffectiveFrom)
	require.Nil(t, lunaRows[1].EffectiveTo)
	require.False(t, lunaRows[1].MarketAvailable)
	require.Equal(t, "delisted", lunaRows[1].TradingStatus)
}

func TestLoadDatasetPanelRejectsNonNumericAndSupportsMonthlyGrid(t *testing.T) {
	dir := t.TempDir()
	jan := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	mar := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	apr := time.Date(2025, 4, 1, 0, 0, 0, 0, time.UTC)

	cols := []ColumnSchema{
		{Name: "close", Type: ColumnTypeDouble, Fill: panel.FillPrevClose},
		{Name: "note", Type: ColumnTypeString, Fill: panel.FillPrev},
	}
	bw, err := NewBarsWriter(filepath.Join(dir, "bars_m_1mo.parquet"), cols, 0o644)
	require.NoError(t, err)
	require.NoError(t, bw.WriteRow(BarRow{BarStart: jan.UnixMilli(), SubjectID: "BTC", Values: []BarValue{{Float: 100}, {Str: "a"}}}))
	require.NoError(t, bw.WriteRow(BarRow{BarStart: mar.UnixMilli(), SubjectID: "BTC", Values: []BarValue{{Float: 120}, {Str: "c"}}}))
	bd, err := bw.Close()
	require.NoError(t, err)
	ud, err := WriteUniverse(filepath.Join(dir, UniverseFileName), nil, 0o644)
	require.NoError(t, err)
	td, err := WriteTradable(filepath.Join(dir, TradableFileName), nil, 0o644)
	require.NoError(t, err)
	pd, err := WriteTagsPIT(filepath.Join(dir, TagsPITFileName), nil, 0o644)
	require.NoError(t, err)
	require.NoError(t, WriteManifest(filepath.Join(dir, ManifestFileName), Manifest{
		SchemaVersion: SchemaVersion,
		MooXTag:       "dev",
		MooXCommitSHA: "dev",
		SpaceID:       "crypto",
		From:          jan.Format(time.RFC3339),
		To:            apr.Format(time.RFC3339),
		Datasets: []DatasetManifest{{
			DatasetID:      "m",
			Bar:            "1mo",
			File:           bd.Path,
			HasCloseColumn: true,
			Columns:        cols,
			Rows:           bd.Rows,
		}},
		Files: []FileDigest{bd, ud, td, pd},
	}, 0o644))

	// 非数值列必须显式拒绝。
	_, err = LoadDatasetPanel(dir, "m", "1mo", PanelLoadOptions{Columns: []string{"note"}})
	require.ErrorContains(t, err, "只有数值字段")

	// 月线按真实日历步进建网，并正确填充 2025-02-01 内部缺口。
	loaded, err := LoadDatasetPanel(dir, "m", "1mo", PanelLoadOptions{
		Columns:  []string{"close", panel.FilledColumn},
		FillGaps: true,
	})
	require.NoError(t, err)
	require.Len(t, loaded.Times, 3)
	require.Equal(t, time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC), loaded.Times[1])
	require.True(t, loaded.Built.IsReal(0, 0))
	require.False(t, loaded.Built.IsReal(0, 1))
	require.True(t, loaded.Built.Panel.Present(0, 1))
	require.True(t, loaded.Built.IsReal(0, 2))
}

func buildMultiDatasetPlainSnapshot(t *testing.T, dir string) Manifest {
	t.Helper()
	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	tEnd := t0.Add(24 * time.Hour)

	cols := []ColumnSchema{
		{Name: "close", Type: ColumnTypeDouble, Fill: panel.FillPrevClose},
		{Name: "volume", Type: ColumnTypeDouble, Fill: panel.FillZero},
	}

	writeBars := func(name string, rows []BarRow) FileDigest {
		bw, err := NewBarsWriter(filepath.Join(dir, name), cols, 0o644)
		require.NoError(t, err)
		for _, r := range rows {
			require.NoError(t, bw.WriteRow(r))
		}
		d, err := bw.Close()
		require.NoError(t, err)
		return d
	}

	b1 := writeBars("bars_swap_1h.parquet", []BarRow{
		{BarStart: t0.UnixMilli(), SubjectID: "BTC-USDT", SeriesTag: "swap", Values: []BarValue{{Float: 100}, {Float: 10}}},
		{BarStart: t1.UnixMilli(), SubjectID: "BTC-USDT", SeriesTag: "swap", Values: []BarValue{{Float: 101}, {Float: 20}}},
	})
	b2 := writeBars("bars_swap_1d.parquet", []BarRow{
		{BarStart: t0.UnixMilli(), SubjectID: "BTC-USDT", SeriesTag: "swap", Values: []BarValue{{Float: 101}, {Float: 30}}},
	})
	b3 := writeBars("bars_spot_5m.parquet", []BarRow{
		{BarStart: t0.UnixMilli(), SubjectID: "BTC-USDT", SeriesTag: "spot", Values: []BarValue{{Float: 99.5}, {Float: 5}}},
	})

	ud, err := WriteUniverse(filepath.Join(dir, UniverseFileName), []UniverseRow{
		{SubjectID: "BTC-USDT", Market: "spot", ListedAt: ptrInt64(t0.UnixMilli()), FirstBarStart: ptrInt64(t0.UnixMilli())},
		{SubjectID: "BTC-USDT", Market: "swap", ListedAt: ptrInt64(t0.UnixMilli()), FirstBarStart: ptrInt64(t0.UnixMilli())},
	}, 0o644)
	require.NoError(t, err)
	td, err := WriteTradable(filepath.Join(dir, TradableFileName), []TradableRow{
		{Market: "swap", SubjectID: "BTC-USDT", EffectiveFrom: t0.UnixMilli(), Tradable: true, MarketAvailable: true, TradingStatus: "trading", Source: "tag_history"},
	}, 0o644)
	require.NoError(t, err)
	pd, err := WriteTagsPIT(filepath.Join(dir, TagsPITFileName), []TagPITRow{
		{CID: 1, TagID: "binance_swap", EffectiveAt: t0.UnixMilli(), EventType: "anchor", Source: "derived", EvidenceHash: "sha256:1111111111111111111111111111111111111111111111111111111111111111"},
		{CID: 2, TagID: "binance_swap", SubjectID: "BTC-USDT", EffectiveAt: t0.UnixMilli(), EventType: "active", TradingStatus: "trading", Source: "derived", EvidenceHash: "sha256:1111111111111111111111111111111111111111111111111111111111111111"},
	}, 0o644)
	require.NoError(t, err)

	files := []FileDigest{b1, b2, b3, ud, td, pd}
	m := Manifest{
		SchemaVersion: SchemaVersion,
		MooXTag:       "v1.3.0",
		MooXCommitSHA: "deadbeef",
		SpaceID:       "crypto",
		From:          t0.Format(time.RFC3339),
		To:            tEnd.Format(time.RFC3339),
		ContentSHA256: ComputeContentSHA256(files),
		Datasets: []DatasetManifest{
			{DatasetID: "swap", Bar: "1h", File: b1.Path, MarketType: "swap", Alignment: "epoch_utc", SubjectTags: []string{"binance_swap"}, HasCloseColumn: true, Columns: cols, Rows: b1.Rows, FirstBarStart: t0.Format(time.RFC3339), LastBarStart: t1.Format(time.RFC3339)},
			{DatasetID: "swap", Bar: "1d", File: b2.Path, MarketType: "swap", Alignment: "epoch_utc", SubjectTags: []string{"binance_swap"}, HasCloseColumn: true, Columns: cols, Rows: b2.Rows, FirstBarStart: t0.Format(time.RFC3339), LastBarStart: t0.Format(time.RFC3339)},
			{DatasetID: "spot", Bar: "5m", File: b3.Path, MarketType: "spot", Alignment: "epoch_utc", HasCloseColumn: true, Columns: cols, Rows: b3.Rows, FirstBarStart: t0.Format(time.RFC3339), LastBarStart: t0.Format(time.RFC3339)},
		},
		TagPITStatus: EvaluateTagPITStatus([]string{"binance_swap"}, []TagPITRow{
			{CID: 1, TagID: "binance_swap", EffectiveAt: t0.UnixMilli(), EventType: "anchor", Source: "derived", EvidenceHash: "sha256:1111111111111111111111111111111111111111111111111111111111111111"},
		}, t0.UnixMilli(), true),
		Files: files,
	}
	require.NoError(t, WriteManifest(filepath.Join(dir, ManifestFileName), m, 0o644))
	return m
}

func TestReadManifestWithDigestLocksSchemaFillAndPIT(t *testing.T) {
	dir := t.TempDir()
	m := buildMultiDatasetPlainSnapshot(t, dir)

	got, digest1, err := ReadManifestWithDigest(dir)
	require.NoError(t, err)
	require.Equal(t, m.SpaceID, got.SpaceID)

	raw, err := os.ReadFile(filepath.Join(dir, ManifestFileName))
	require.NoError(t, err)
	sum := sha256.Sum256(raw)
	require.Equal(t, "sha256:"+hex.EncodeToString(sum[:]), digest1)

	// 修改列 fill 规则（文件 SHA-256 与 content_sha256 不变），manifest 完整摘要必须变化。
	mutated := got
	mutated.Datasets = append([]DatasetManifest(nil), got.Datasets...)
	mutated.Datasets[0].Columns = append([]ColumnSchema(nil), got.Datasets[0].Columns...)
	mutated.Datasets[0].Columns[0].Fill = panel.FillZero
	require.NoError(t, WriteManifest(filepath.Join(dir, ManifestFileName), mutated, 0o644))

	_, digest2, err := ReadManifestWithDigest(dir)
	require.NoError(t, err)
	require.NotEqual(t, digest1, digest2, "修改列 fill 规则必须改变 ReadManifestWithDigest 返回的身份摘要")

	// 破坏语义完整性（缺少 content_sha256）必须拒绝。
	bad := got
	bad.ContentSHA256 = ""
	require.NoError(t, WriteManifest(filepath.Join(dir, ManifestFileName), bad, 0o644))
	_, _, err = ReadManifestWithDigest(dir)
	require.ErrorContains(t, err, "content_sha256")
}

func TestVerifySubsetPartialOptionalStagingAndRejections(t *testing.T) {
	dir := t.TempDir()
	buildMultiDatasetPlainSnapshot(t, dir)
	_, wantManifestSHA, err := ReadManifestWithDigest(dir)
	require.NoError(t, err)

	// 移除未订阅的 spot 5m 行情，并写入下载暂存 .part 与 .moolab_subset.json。
	require.NoError(t, os.Remove(filepath.Join(dir, "bars_spot_5m.parquet")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bars_spot_5m.parquet.part"), []byte("downloading"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".moolab_subset.json"), []byte(`{"datasets":["swap:1h"]}`), 0o644))

	res, err := VerifySubset(dir, []DatasetKey{
		{DatasetID: "swap", Bar: "1h"},
		{DatasetID: "swap", Bar: "1h"}, // 重复项安全去重
	})
	require.NoError(t, err)
	require.Equal(t, wantManifestSHA, res.ManifestSHA256)
	require.Equal(t, 5, res.FilesVerified) // 3 核心文件 + 已落盘的 swap 1d、swap 1h
	require.Equal(t, []DatasetKey{
		{DatasetID: "swap", Bar: "1d"},
		{DatasetID: "swap", Bar: "1h"},
	}, res.VerifiedSets)
	require.Equal(t, []DatasetKey{
		{DatasetID: "spot", Bar: "5m"},
	}, res.MissingOptional)

	// 再移除未列入 required 的 swap 1d，仅保留 swap 1h。
	require.NoError(t, os.Remove(filepath.Join(dir, "bars_swap_1d.parquet")))
	res2, err := VerifySubset(dir, []DatasetKey{{DatasetID: "swap", Bar: "1h"}})
	require.NoError(t, err)
	require.Equal(t, 4, res2.FilesVerified)
	require.Equal(t, []DatasetKey{{DatasetID: "swap", Bar: "1h"}}, res2.VerifiedSets)
	require.Equal(t, []DatasetKey{
		{DatasetID: "spot", Bar: "5m"},
		{DatasetID: "swap", Bar: "1d"},
	}, res2.MissingOptional)

	// required 为空时仅强校验三大核心文件，已落盘的可选行情一并校验。
	resEmptyReq, err := VerifySubset(dir, nil)
	require.NoError(t, err)
	require.Equal(t, 4, resEmptyReq.FilesVerified)

	// 1. 所需行情缺席 -> 必须失败。
	_, err = VerifySubset(dir, []DatasetKey{{DatasetID: "spot", Bar: "5m"}})
	require.Error(t, err)

	// 2. 清单中不存在的数据集 / 空字段 -> 必须失败。
	_, err = VerifySubset(dir, []DatasetKey{{DatasetID: "missing", Bar: "1h"}})
	require.ErrorContains(t, err, "不存在所需数据集")
	_, err = VerifySubset(dir, []DatasetKey{{DatasetID: "", Bar: "1h"}})
	require.ErrorContains(t, err, "不能为空")

	// 3. 目录混入未在 manifest.Files 登记的陌生 .parquet 文件 -> 严格拒绝。
	roguePath := filepath.Join(dir, "bars_rogue_1h.parquet")
	require.NoError(t, os.WriteFile(roguePath, []byte("fake"), 0o644))
	_, err = VerifySubset(dir, []DatasetKey{{DatasetID: "swap", Bar: "1h"}})
	require.ErrorContains(t, err, "未登记的 Parquet 文件")
	require.NoError(t, os.Remove(roguePath))

	// 4. 篡改已落盘行情文件任意字节 -> 失败。
	barPath := filepath.Join(dir, "bars_swap_1h.parquet")
	origBar, err := os.ReadFile(barPath)
	require.NoError(t, err)
	tamperedBar := append([]byte(nil), origBar...)
	tamperedBar[len(tamperedBar)/2] ^= 0x55
	require.NoError(t, os.WriteFile(barPath, tamperedBar, 0o644))
	_, err = VerifySubset(dir, []DatasetKey{{DatasetID: "swap", Bar: "1h"}})
	require.Error(t, err)
	require.NoError(t, os.WriteFile(barPath, origBar, 0o644))

	// 4.5 目录白名单与符号链接防护（P1-3 回归）：
	// - 悬空符号链接拒绝；
	brokenLink := filepath.Join(dir, "bars_spot_5m.parquet")
	require.NoError(t, os.Symlink(filepath.Join(t.TempDir(), "nonexistent.parquet"), brokenLink))
	_, err = VerifySubset(dir, []DatasetKey{{DatasetID: "swap", Bar: "1h"}})
	require.ErrorContains(t, err, "符号链接")
	require.NoError(t, os.Remove(brokenLink))

	// - 指向目录外合法文件的符号链接（即使哈希一致）必须被 VerifySubset 与 VerifyDir 拒绝；
	outsideCopy := filepath.Join(t.TempDir(), "outside_swap_1h.parquet")
	require.NoError(t, os.WriteFile(outsideCopy, origBar, 0o644))
	require.NoError(t, os.Remove(barPath))
	require.NoError(t, os.Symlink(outsideCopy, barPath))
	_, err = VerifySubset(dir, []DatasetKey{{DatasetID: "swap", Bar: "1h"}})
	require.ErrorContains(t, err, "符号链接")
	require.NoError(t, os.Remove(barPath))
	require.NoError(t, os.WriteFile(barPath, origBar, 0o644))

	fullSymDir := t.TempDir()
	buildMultiDatasetPlainSnapshot(t, fullSymDir)
	fullSwapPath := filepath.Join(fullSymDir, "bars_swap_1h.parquet")
	fullSwapRaw, err := os.ReadFile(fullSwapPath)
	require.NoError(t, err)
	fullOutside := filepath.Join(t.TempDir(), "outside_full_swap.parquet")
	require.NoError(t, os.WriteFile(fullOutside, fullSwapRaw, 0o644))
	require.NoError(t, os.Remove(fullSwapPath))
	require.NoError(t, os.Symlink(fullOutside, fullSwapPath))
	_, err = VerifyDir(fullSymDir)
	require.ErrorContains(t, err, "符号链接")

	// - 指向目录外的 .part 符号链接必须拒绝；
	symPart := filepath.Join(dir, "bars_spot_5m.parquet.part")
	require.NoError(t, os.Remove(symPart))
	require.NoError(t, os.Symlink(outsideCopy, symPart))
	_, err = VerifySubset(dir, []DatasetKey{{DatasetID: "swap", Bar: "1h"}})
	require.ErrorContains(t, err, "符号链接")
	require.NoError(t, os.Remove(symPart))
	require.NoError(t, os.WriteFile(symPart, []byte("downloading"), 0o644))

	// - 子目录、未知非 .parquet 文件、未登记的 .part 均必须拒绝；
	subDir := filepath.Join(dir, "nested")
	require.NoError(t, os.Mkdir(subDir, 0o755))
	_, err = VerifySubset(dir, []DatasetKey{{DatasetID: "swap", Bar: "1h"}})
	require.ErrorContains(t, err, "子目录")
	require.NoError(t, os.Remove(subDir))

	unknownFile := filepath.Join(dir, "leak.csv")
	require.NoError(t, os.WriteFile(unknownFile, []byte("x"), 0o644))
	_, err = VerifySubset(dir, []DatasetKey{{DatasetID: "swap", Bar: "1h"}})
	require.ErrorContains(t, err, "未登记文件")
	require.NoError(t, os.Remove(unknownFile))

	unknownPart := filepath.Join(dir, "rogue.part")
	require.NoError(t, os.WriteFile(unknownPart, []byte("x"), 0o644))
	_, err = VerifySubset(dir, []DatasetKey{{DatasetID: "swap", Bar: "1h"}})
	require.ErrorContains(t, err, "未登记的暂存文件")
	require.NoError(t, os.Remove(unknownPart))

	// - 合法的 .moolab_subset.json.part 暂存文件允许通过；
	subPart := filepath.Join(dir, ".moolab_subset.json.part")
	require.NoError(t, os.WriteFile(subPart, []byte("{}"), 0o644))
	_, err = VerifySubset(dir, []DatasetKey{{DatasetID: "swap", Bar: "1h"}})
	require.NoError(t, err)
	require.NoError(t, os.Remove(subPart))

	// 5. 核心元数据文件缺失 -> 失败。
	require.NoError(t, os.Remove(filepath.Join(dir, TradableFileName)))
	_, err = VerifySubset(dir, []DatasetKey{{DatasetID: "swap", Bar: "1h"}})
	require.Error(t, err)
}

func TestClipDirBeforeDeterministicZeroLeakAndGuardrails(t *testing.T) {
	srcDir := t.TempDir()
	tFrom := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	tPreDelist := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	tSuspend := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	cutoff := time.Date(2025, 1, 2, 12, 0, 0, 0, time.UTC)
	tPost := time.Date(2025, 1, 3, 12, 0, 0, 0, time.UTC)
	tTo := time.Date(2025, 1, 5, 0, 0, 0, 0, time.UTC)

	cols := []ColumnSchema{
		{Name: "close", Type: ColumnTypeDouble, Fill: panel.FillPrevClose},
		{Name: "volume", Type: ColumnTypeDouble, Fill: panel.FillZero},
	}

	// 1h 行情：含截止前内部缺口、截止时刻边界与截止后新币行情。
	bw1h, err := NewBarsWriter(filepath.Join(srcDir, "bars_swap_1h.parquet"), cols, 0o644)
	require.NoError(t, err)
	for _, r := range []BarRow{
		{BarStart: tFrom.UnixMilli(), SubjectID: "BTC-USDT", SeriesTag: "swap", Values: []BarValue{{Float: 100}, {Float: 10}}},
		{BarStart: tFrom.UnixMilli(), SubjectID: "LUNA-USDT", SeriesTag: "swap", Values: []BarValue{{Float: 50}, {Float: 5}}},
		{BarStart: tFrom.UnixMilli(), SubjectID: "OLD-DEAD", SeriesTag: "swap", Values: []BarValue{{Float: 20}, {Float: 2}}},
		// 跳过 01:00 制造 1 根内部缺口，检验 GapsSummary 重算。
		{BarStart: tFrom.Add(2 * time.Hour).UnixMilli(), SubjectID: "BTC-USDT", SeriesTag: "swap", Values: []BarValue{{Float: 102}, {Float: 12}}},
		// 11:00 起点、12:00 收盘（bar_end == cutoff）-> 允许保留。
		{BarStart: cutoff.Add(-time.Hour).UnixMilli(), SubjectID: "BTC-USDT", SeriesTag: "swap", Values: []BarValue{{Float: 111}, {Float: 11}}},
		// 12:00 起点（bar_start == cutoff）-> 必须排除。
		{BarStart: cutoff.UnixMilli(), SubjectID: "BTC-USDT", SeriesTag: "swap", Values: []BarValue{{Float: 999}, {Float: 99}}},
		// 截止后新币行情 -> 必须排除。
		{BarStart: tPost.UnixMilli(), SubjectID: "NEW-COIN", SeriesTag: "swap", Values: []BarValue{{Float: 1}, {Float: 1}}},
	} {
		require.NoError(t, bw1h.WriteRow(r))
	}
	d1h, err := bw1h.Close()
	require.NoError(t, err)

	// 1d 行情：Jan 1 [Jan 1 00:00, Jan 2 00:00) 完整早于 cutoff(Jan 2 12:00) -> 保留；
	// Jan 2 [Jan 2 00:00, Jan 3 00:00) 虽 bar_start < cutoff 但 bar_end > cutoff -> 必须剔除防跨边界泄漏！
	bw1d, err := NewBarsWriter(filepath.Join(srcDir, "bars_swap_1d.parquet"), cols, 0o644)
	require.NoError(t, err)
	for _, r := range []BarRow{
		{BarStart: tFrom.UnixMilli(), SubjectID: "BTC-USDT", SeriesTag: "swap", Values: []BarValue{{Float: 105}, {Float: 100}}},
		{BarStart: tFrom.Add(24 * time.Hour).UnixMilli(), SubjectID: "BTC-USDT", SeriesTag: "swap", Values: []BarValue{{Float: 777}, {Float: 700}}},
		{BarStart: tFrom.Add(24 * time.Hour).UnixMilli(), SubjectID: "CROSS-ONLY", SeriesTag: "swap", Values: []BarValue{{Float: 666}, {Float: 600}}},
		{BarStart: tFrom.Add(48 * time.Hour).UnixMilli(), SubjectID: "NEW-COIN", SeriesTag: "swap", Values: []BarValue{{Float: 888}, {Float: 800}}},
	} {
		require.NoError(t, bw1d.WriteRow(r))
	}
	d1d, err := bw1d.Close()
	require.NoError(t, err)

	// 1mo 行情：整根跨越 cutoff -> 裁剪后 0 行，仍须正常生成空 Parquet 并通过 VerifyDir。
	bw1mo, err := NewBarsWriter(filepath.Join(srcDir, "bars_swap_1mo.parquet"), cols, 0o644)
	require.NoError(t, err)
	require.NoError(t, bw1mo.WriteRow(BarRow{
		BarStart: tFrom.UnixMilli(), SubjectID: "BTC-USDT", SeriesTag: "swap", Values: []BarValue{{Float: 555}, {Float: 500}},
	}))
	d1mo, err := bw1mo.Close()
	require.NoError(t, err)

	srcPIT := []TagPITRow{
		{CID: 1, TagID: "binance_swap", EffectiveAt: tFrom.UnixMilli(), EventType: "anchor", Source: "derived", EvidenceHash: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{CID: 2, TagID: "binance_swap", SubjectID: "BTC-USDT", EffectiveAt: tFrom.UnixMilli(), EventType: "active", TradingStatus: "trading", Source: "derived", EvidenceHash: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{CID: 3, TagID: "binance_swap", SubjectID: "LUNA-USDT", EffectiveAt: tFrom.UnixMilli(), EventType: "active", TradingStatus: "trading", Source: "derived", EvidenceHash: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{CID: 4, TagID: "binance_swap", SubjectID: "OLD-DEAD", EffectiveAt: tFrom.UnixMilli(), EventType: "active", TradingStatus: "trading", Source: "derived", EvidenceHash: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
		{CID: 5, TagID: "binance_swap", SubjectID: "OLD-DEAD", EffectiveAt: tPreDelist.UnixMilli(), EventType: "inactive", TradingStatus: "delisted", Source: "live_trigger"},
		{CID: 6, TagID: "binance_swap", SubjectID: "LUNA-USDT", EffectiveAt: tSuspend.UnixMilli(), EventType: "active", TradingStatus: "suspended", Source: "live_trigger"},
		// cutoff 之后事件：LUNA 退市、NEW-COIN 上市、新建未来标签。
		{CID: 7, TagID: "binance_swap", SubjectID: "LUNA-USDT", EffectiveAt: tPost.UnixMilli(), EventType: "inactive", TradingStatus: "delisted", Source: "live_trigger"},
		{CID: 8, TagID: "binance_swap", SubjectID: "NEW-COIN", EffectiveAt: tPost.UnixMilli(), EventType: "active", TradingStatus: "trading", Source: "live_trigger"},
		{CID: 9, TagID: "future_only_tag", EffectiveAt: tPost.UnixMilli(), EventType: "anchor", Source: "baseline"},
		{CID: 10, TagID: "future_only_tag", SubjectID: "NEW-COIN", EffectiveAt: tPost.UnixMilli(), EventType: "active", TradingStatus: "trading", Source: "baseline"},
	}

	tagMarkets := map[string]string{"binance_swap": "swap"}
	srcTrad := BuildTradableIntervals(tagMarkets, srcPIT, map[MarketSubject]int64{
		{Market: "swap", SubjectID: "BTC-USDT"}:   tFrom.UnixMilli(),
		{Market: "swap", SubjectID: "LUNA-USDT"}:  tFrom.UnixMilli(),
		{Market: "swap", SubjectID: "OLD-DEAD"}:   tFrom.UnixMilli(),
		{Market: "swap", SubjectID: "CROSS-ONLY"}: tFrom.Add(24 * time.Hour).UnixMilli(),
		{Market: "swap", SubjectID: "NEW-COIN"}:   tPost.UnixMilli(),
	})
	// 模拟 ApplyMemberDelistedFallback 为跨界标的生成的 tag_member_inactive_at 区间（P1-2 回归）。
	srcTrad = append(srcTrad, TradableRow{
		Market: "swap", SubjectID: "CROSS-ONLY",
		EffectiveFrom: tFrom.Add(30 * time.Hour).UnixMilli(), EffectiveTo: nil,
		Tradable: false, MarketAvailable: false, TradingStatus: "delisted", Source: "tag_member_inactive_at",
	})

	srcUni := []UniverseRow{
		{SubjectID: "BTC-USDT", Market: "swap", ListedAt: ptrInt64(tFrom.UnixMilli()), FirstBarStart: ptrInt64(tFrom.UnixMilli()), LotSize: ptrInt64(100)},
		{SubjectID: "LUNA-USDT", Market: "swap", ListedAt: ptrInt64(tFrom.UnixMilli()), DelistedAt: ptrInt64(tPost.UnixMilli()), FirstBarStart: ptrInt64(tFrom.UnixMilli())},
		{SubjectID: "OLD-DEAD", Market: "swap", ListedAt: ptrInt64(tFrom.UnixMilli()), DelistedAt: ptrInt64(tPreDelist.UnixMilli()), FirstBarStart: ptrInt64(tFrom.UnixMilli())},
		{SubjectID: "CROSS-ONLY", Market: "swap", ListedAt: ptrInt64(tFrom.Add(24 * time.Hour).UnixMilli()), FirstBarStart: ptrInt64(tFrom.Add(24 * time.Hour).UnixMilli())},
		{SubjectID: "NEW-COIN", Market: "swap", ListedAt: ptrInt64(tPost.UnixMilli()), FirstBarStart: ptrInt64(tPost.UnixMilli())},
	}

	ud, err := WriteUniverse(filepath.Join(srcDir, UniverseFileName), srcUni, 0o644)
	require.NoError(t, err)
	td, err := WriteTradable(filepath.Join(srcDir, TradableFileName), srcTrad, 0o644)
	require.NoError(t, err)
	pd, err := WriteTagsPIT(filepath.Join(srcDir, TagsPITFileName), srcPIT, 0o644)
	require.NoError(t, err)

	files := []FileDigest{d1h, d1d, d1mo, ud, td, pd}
	srcManifest := Manifest{
		SchemaVersion: SchemaVersion,
		MooXTag:       "v1.3.0",
		MooXCommitSHA: "abc1234",
		SpaceID:       "crypto",
		Final:         false,
		FinalFrom:     tTo.Format(time.RFC3339), // 模拟 --final-from 产出的研究段快照
		LotSizeSource: "storage_metadata",
		LotSizeAsOf:   "2025-01-01",
		From:          tFrom.Format(time.RFC3339),
		To:            tTo.Format(time.RFC3339),
		ContentSHA256: ComputeContentSHA256(files),
		Datasets: []DatasetManifest{
			{DatasetID: "swap", Bar: "1h", File: d1h.Path, MarketType: "swap", Alignment: "epoch_utc", SubjectTags: []string{"binance_swap", "future_only_tag"}, HasCloseColumn: true, Columns: cols, Rows: d1h.Rows, FirstBarStart: tFrom.Format(time.RFC3339), LastBarStart: tPost.Format(time.RFC3339)},
			{DatasetID: "swap", Bar: "1d", File: d1d.Path, MarketType: "swap", Alignment: "epoch_utc", SubjectTags: []string{"binance_swap"}, HasCloseColumn: true, Columns: cols, Rows: d1d.Rows, FirstBarStart: tFrom.Format(time.RFC3339), LastBarStart: tFrom.Add(48 * time.Hour).Format(time.RFC3339)},
			{DatasetID: "swap", Bar: "1mo", File: d1mo.Path, MarketType: "swap", Alignment: "epoch_utc", SubjectTags: []string{"binance_swap"}, HasCloseColumn: true, Columns: cols, Rows: d1mo.Rows, FirstBarStart: tFrom.Format(time.RFC3339), LastBarStart: tFrom.Format(time.RFC3339)},
		},
		TaskBindings: []TaskBinding{
			{TaskID: "t1", SourceDatasetID: "swap", Frequency: "1h", Market: "swap"},
		},
		TagPITStatus: EvaluateTagPITStatus([]string{"binance_swap", "future_only_tag"}, srcPIT, tFrom.UnixMilli(), true),
		GapsSummary: GapsSummary{
			Unrecoverable: []UnrecoverableGap{
				{DatasetID: "swap", SubjectID: "BTC-USDT", StartTime: tFrom.Add(6 * time.Hour).Format(time.RFC3339), EndTime: tPost.Format(time.RFC3339)},
				{DatasetID: "swap", SubjectID: "NEW-COIN", StartTime: tPost.Format(time.RFC3339), EndTime: tTo.Format(time.RFC3339)},
			},
		},
		Files: files,
	}
	require.NoError(t, WriteManifest(filepath.Join(srcDir, ManifestFileName), srcManifest, 0o644))
	_, err = VerifyDir(srcDir)
	require.NoError(t, err)

	// 连续两次裁剪同一源目录，检验逐字节确定性与零未来信息泄漏（传入非 UTC 时区测试规范 UTC 输出）。
	dst1 := filepath.Join(t.TempDir(), "explore_1")
	dst2 := filepath.Join(t.TempDir(), "explore_2")
	cutoffCST := cutoff.In(time.FixedZone("CST", 8*3600))
	m1, err := ClipDirBefore(context.Background(), srcDir, dst1, cutoffCST)
	require.NoError(t, err)
	m2, err := ClipDirBefore(context.Background(), srcDir, dst2, cutoff)
	require.NoError(t, err)

	_, sha1, err := ReadManifestWithDigest(dst1)
	require.NoError(t, err)
	_, sha2, err := ReadManifestWithDigest(dst2)
	require.NoError(t, err)
	require.Equal(t, sha1, sha2, "相同输入重复裁剪必须产出逐字节一致的 manifest.json")
	require.Equal(t, m1.ContentSHA256, m2.ContentSHA256)
	require.Equal(t, m1.Files, m2.Files)

	vRes, err := VerifyDir(dst1)
	require.NoError(t, err)
	require.False(t, vRes.Final)
	require.Equal(t, cutoff.Format(time.RFC3339), m1.To)
	require.Empty(t, m1.FinalFrom, "派生探索快照不得泄露原研究段的 final_from")
	require.Empty(t, m1.FinalID)
	require.Equal(t, "storage_metadata", m1.LotSizeSource)
	require.Equal(t, "2025-01-01", m1.LotSizeAsOf)
	require.Equal(t, srcManifest.TaskBindings, m1.TaskBindings)

	// 核验 1h 行情：保留 5 行（bar_end <= cutoff），排除 12:00 与 NEW-COIN。
	var rows1h []BarRow
	_, err = ReadBars(filepath.Join(dst1, "bars_swap_1h.parquet"), nil, func(row BarRow) error {
		rows1h = append(rows1h, row)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, rows1h, 5)
	for _, r := range rows1h {
		require.Less(t, r.BarStart, cutoff.UnixMilli())
		require.LessOrEqual(t, r.BarStart+time.Hour.Milliseconds(), cutoff.UnixMilli())
		require.NotEqual(t, "NEW-COIN", r.SubjectID)
	}

	// 核验 1d 行情：仅保留 Jan 1（1 行），跨越 cutoff 的 Jan 2 日线被彻底过滤。
	var rows1d []BarRow
	_, err = ReadBars(filepath.Join(dst1, "bars_swap_1d.parquet"), nil, func(row BarRow) error {
		rows1d = append(rows1d, row)
		return nil
	})
	require.NoError(t, err)
	require.Len(t, rows1d, 1)
	require.Equal(t, tFrom.UnixMilli(), rows1d[0].BarStart)

	// 核验 1mo 行情：0 行且 FirstBarStart/LastBarStart 清空。
	var rows1mo []BarRow
	_, err = ReadBars(filepath.Join(dst1, "bars_swap_1mo.parquet"), nil, func(row BarRow) error {
		rows1mo = append(rows1mo, row)
		return nil
	})
	require.NoError(t, err)
	require.Empty(t, rows1mo)
	for _, ds := range m1.Datasets {
		if ds.Bar == "1mo" {
			require.Equal(t, int64(0), ds.Rows)
			require.Empty(t, ds.FirstBarStart)
			require.Empty(t, ds.LastBarStart)
		}
	}

	// 核验元数据零泄漏：NEW-COIN 排除，LUNA delisted_at 置空且停牌区间终点置空，OLD-DEAD 保留早于 cutoff 的退市时刻，future_only_tag 排除。
	gotUni, err := ReadUniverse(filepath.Join(dst1, UniverseFileName))
	require.NoError(t, err)
	uniBySubj := map[string]UniverseRow{}
	for _, u := range gotUni {
		uniBySubj[u.SubjectID] = u
	}
	require.Len(t, uniBySubj, 3)
	require.NotContains(t, uniBySubj, "NEW-COIN")
	require.NotContains(t, uniBySubj, "CROSS-ONLY")
	require.NotNil(t, uniBySubj["BTC-USDT"].LotSize)
	require.Equal(t, int64(100), *uniBySubj["BTC-USDT"].LotSize)
	require.Nil(t, uniBySubj["LUNA-USDT"].DelistedAt)
	require.NotNil(t, uniBySubj["OLD-DEAD"].DelistedAt)
	require.Equal(t, tPreDelist.UnixMilli(), *uniBySubj["OLD-DEAD"].DelistedAt)

	gotTrad, err := ReadTradable(filepath.Join(dst1, TradableFileName))
	require.NoError(t, err)
	for _, tr := range gotTrad {
		require.Less(t, tr.EffectiveFrom, cutoff.UnixMilli())
		require.NotEqual(t, "NEW-COIN", tr.SubjectID)
		require.NotEqual(t, "CROSS-ONLY", tr.SubjectID, "仅含跨界 K 线的标的不得残留 bars_inferred 可交易区间")
		if tr.SubjectID == "LUNA-USDT" && tr.TradingStatus == "suspended" {
			require.Nil(t, tr.EffectiveTo)
		}
	}

	gotPIT, err := ReadTagsPIT(filepath.Join(dst1, TagsPITFileName))
	require.NoError(t, err)
	for _, ev := range gotPIT {
		require.Less(t, ev.EffectiveAt, cutoff.UnixMilli())
		require.NotEqual(t, "future_only_tag", ev.TagID)
	}
	require.Contains(t, m1.TagPITStatus, "binance_swap")
	require.True(t, m1.TagPITStatus["binance_swap"].PointInTimeComplete)
	require.NotContains(t, m1.TagPITStatus, "future_only_tag")
	for _, ds := range m1.Datasets {
		require.NotContains(t, ds.SubjectTags, "future_only_tag", "未来新建标签必须同步从 datasets.subject_tags 剔除")
	}

	// 不可恢复缺口裁剪到 [from, cutoff)。
	require.Len(t, m1.GapsSummary.Unrecoverable, 1)
	require.Equal(t, cutoff.Format(time.RFC3339), m1.GapsSummary.Unrecoverable[0].EndTime)

	// 防护边界校验：
	// 1. 拒绝非有效区间的 cutoff 与亚秒精度。
	_, err = ClipDirBefore(context.Background(), srcDir, filepath.Join(t.TempDir(), "bad1"), tFrom)
	require.ErrorContains(t, err, "严格落在源快照范围")
	_, err = ClipDirBefore(context.Background(), srcDir, filepath.Join(t.TempDir(), "bad2"), tTo)
	require.ErrorContains(t, err, "严格落在源快照范围")
	_, err = ClipDirBefore(context.Background(), srcDir, filepath.Join(t.TempDir(), "bad3"), cutoff.Add(500*time.Millisecond))
	require.ErrorContains(t, err, "亚秒")

	// 2. 拒绝目标目录相同、互相包含或非空。
	_, err = ClipDirBefore(context.Background(), srcDir, srcDir, cutoff)
	require.ErrorContains(t, err, "相同或互相包含")
	_, err = ClipDirBefore(context.Background(), srcDir, filepath.Join(srcDir, "nested"), cutoff)
	require.ErrorContains(t, err, "相同或互相包含")
	_, err = ClipDirBefore(context.Background(), srcDir, dst1, cutoff)
	require.ErrorContains(t, err, "非空")

	// 3. 拒绝 Final == true 明文终审目录。
	finalPlainDir := t.TempDir()
	buildMultiDatasetPlainSnapshot(t, finalPlainDir)
	fm, err := ReadManifest(finalPlainDir)
	require.NoError(t, err)
	fm.Final = true
	fm.FinalFrom = fm.From
	fm.FinalID = ComputeFinalID(fm.SpaceID, fm.FinalFrom)
	require.NoError(t, WriteManifest(filepath.Join(finalPlainDir, ManifestFileName), fm, 0o644))
	_, err = ClipDirBefore(context.Background(), finalPlainDir, filepath.Join(t.TempDir(), "out"), tFrom.Add(time.Hour))
	require.ErrorContains(t, err, "终审快照")

	// 4. 已取消 ctx 立即返回且不留暂存目录。
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	cancelParent := t.TempDir()
	_, err = ClipDirBefore(cancelCtx, srcDir, filepath.Join(cancelParent, "out"), cutoff)
	require.ErrorIs(t, err, context.Canceled)
	leftovers, err := os.ReadDir(cancelParent)
	require.NoError(t, err)
	require.Empty(t, leftovers)
}

func TestClipDirBeforeFutureCrossMarketRelistAndEmptyLotSizeRegressions(t *testing.T) {
	// 回归 P0-2（未来跨市场新上市不得抹除 cutoff 前已交易标的）、
	// P1-1（cutoff 前退市、cutoff 后重上市或二次退市时 universe.DelistedAt 须与 clippedTradable 严格一致）、
	// P1-2（裁剪后无任何 LotSize > 0 时清空 LotSizeSource/LotSizeAsOf）。
	srcDir := t.TempDir()
	tFrom := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	tDelist1 := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	cutoff := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	tRelist := time.Date(2025, 9, 1, 0, 0, 0, 0, time.UTC)
	tDelist2 := time.Date(2025, 11, 1, 0, 0, 0, 0, time.UTC)
	tTo := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	cols := []ColumnSchema{{Name: "close", Type: ColumnTypeDouble, Fill: panel.FillPrevClose}}
	bw, err := NewBarsWriter(filepath.Join(srcDir, "bars_spot_1d.parquet"), cols, 0o644)
	require.NoError(t, err)
	for _, r := range []BarRow{
		{BarStart: tFrom.UnixMilli(), SubjectID: "BTC-USDT", SeriesTag: "spot", Values: []BarValue{{Float: 100}}},
		{BarStart: tFrom.UnixMilli(), SubjectID: "TOKEN-A", SeriesTag: "spot", Values: []BarValue{{Float: 10}}},
		{BarStart: tFrom.UnixMilli(), SubjectID: "TOKEN-B", SeriesTag: "spot", Values: []BarValue{{Float: 20}}},
		{BarStart: tRelist.UnixMilli(), SubjectID: "BTC-USDT", SeriesTag: "spot", Values: []BarValue{{Float: 150}}},
		{BarStart: tRelist.UnixMilli(), SubjectID: "TOKEN-A", SeriesTag: "spot", Values: []BarValue{{Float: 15}}},
		{BarStart: tRelist.UnixMilli(), SubjectID: "TOKEN-B", SeriesTag: "spot", Values: []BarValue{{Float: 25}}},
	} {
		require.NoError(t, bw.WriteRow(r))
	}
	bd, err := bw.Close()
	require.NoError(t, err)

	pitRows := []TagPITRow{
		{CID: 1, TagID: "spot_tag", EffectiveAt: tFrom.UnixMilli(), EventType: "anchor", Source: "derived", EvidenceHash: "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"},
		{CID: 2, TagID: "spot_tag", SubjectID: "BTC-USDT", EffectiveAt: tFrom.UnixMilli(), EventType: "active", TradingStatus: "trading", Source: "derived", EvidenceHash: "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"},
		{CID: 3, TagID: "spot_tag", SubjectID: "TOKEN-A", EffectiveAt: tFrom.UnixMilli(), EventType: "active", TradingStatus: "trading", Source: "derived", EvidenceHash: "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"},
		{CID: 4, TagID: "spot_tag", SubjectID: "TOKEN-B", EffectiveAt: tFrom.UnixMilli(), EventType: "active", TradingStatus: "trading", Source: "derived", EvidenceHash: "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"},
		// TOKEN-A 与 TOKEN-B 均在 cutoff 前退市。
		{CID: 5, TagID: "spot_tag", SubjectID: "TOKEN-A", EffectiveAt: tDelist1.UnixMilli(), EventType: "inactive", TradingStatus: "delisted", Source: "live_trigger"},
		{CID: 6, TagID: "spot_tag", SubjectID: "TOKEN-B", EffectiveAt: tDelist1.UnixMilli(), EventType: "inactive", TradingStatus: "delisted", Source: "live_trigger"},
		// cutoff 之后：TOKEN-A 重上市后保持交易；TOKEN-B 重上市后再次退市。
		{CID: 7, TagID: "spot_tag", SubjectID: "TOKEN-A", EffectiveAt: tRelist.UnixMilli(), EventType: "active", TradingStatus: "trading", Source: "live_trigger"},
		{CID: 8, TagID: "spot_tag", SubjectID: "TOKEN-B", EffectiveAt: tRelist.UnixMilli(), EventType: "active", TradingStatus: "trading", Source: "live_trigger"},
		{CID: 9, TagID: "spot_tag", SubjectID: "TOKEN-B", EffectiveAt: tDelist2.UnixMilli(), EventType: "inactive", TradingStatus: "delisted", Source: "live_trigger"},
	}

	tradRows := BuildTradableIntervals(map[string]string{"spot_tag": "spot"}, pitRows, map[MarketSubject]int64{
		{Market: "spot", SubjectID: "BTC-USDT"}: tFrom.UnixMilli(),
		{Market: "spot", SubjectID: "TOKEN-A"}:  tFrom.UnixMilli(),
		{Market: "spot", SubjectID: "TOKEN-B"}:  tFrom.UnixMilli(),
	})

	// 源 universe 含未来（>= cutoff）新上线的 ("swap", "BTC-USDT") 且仅它带 LotSize，而数据集刻意省略 MarketType="" 复现 P0-2！
	uniRows := []UniverseRow{
		{SubjectID: "BTC-USDT", Market: "spot", ListedAt: ptrInt64(tFrom.UnixMilli()), FirstBarStart: ptrInt64(tFrom.UnixMilli())},
		{SubjectID: "BTC-USDT", Market: "swap", ListedAt: ptrInt64(tRelist.UnixMilli()), FirstBarStart: ptrInt64(tRelist.UnixMilli()), LotSize: ptrInt64(100)},
		{SubjectID: "TOKEN-A", Market: "spot", ListedAt: ptrInt64(tFrom.UnixMilli()), DelistedAt: nil, FirstBarStart: ptrInt64(tFrom.UnixMilli())},
		{SubjectID: "TOKEN-B", Market: "spot", ListedAt: ptrInt64(tFrom.UnixMilli()), DelistedAt: ptrInt64(tDelist2.UnixMilli()), FirstBarStart: ptrInt64(tFrom.UnixMilli())},
	}

	ud, err := WriteUniverse(filepath.Join(srcDir, UniverseFileName), uniRows, 0o644)
	require.NoError(t, err)
	td, err := WriteTradable(filepath.Join(srcDir, TradableFileName), tradRows, 0o644)
	require.NoError(t, err)
	pd, err := WriteTagsPIT(filepath.Join(srcDir, TagsPITFileName), pitRows, 0o644)
	require.NoError(t, err)

	files := []FileDigest{bd, ud, td, pd}
	srcManifest := Manifest{
		SchemaVersion: SchemaVersion,
		MooXTag:       "v1.3.0",
		MooXCommitSHA: "abc",
		SpaceID:       "crypto",
		LotSizeSource: "external_file",
		LotSizeAsOf:   "2025-12-31",
		From:          tFrom.Format(time.RFC3339),
		To:            tTo.Format(time.RFC3339),
		ContentSHA256: ComputeContentSHA256(files),
		Datasets: []DatasetManifest{{
			DatasetID:      "spot",
			Bar:            "1d",
			File:           bd.Path,
			MarketType:     "", // 刻意留空验证不因未来 swap 市场上市抹除 spot 标的
			Alignment:      "epoch_utc",
			SubjectTags:    []string{"spot_tag"},
			HasCloseColumn: true,
			Columns:        cols,
			Rows:           bd.Rows,
			FirstBarStart:  tFrom.Format(time.RFC3339),
			LastBarStart:   tRelist.Format(time.RFC3339),
		}},
		TagPITStatus: EvaluateTagPITStatus([]string{"spot_tag"}, pitRows, tFrom.UnixMilli(), true),
		Files:        files,
	}
	require.NoError(t, WriteManifest(filepath.Join(srcDir, ManifestFileName), srcManifest, 0o644))

	dstDir := filepath.Join(t.TempDir(), "explore_reg")
	dstManifest, err := ClipDirBefore(context.Background(), srcDir, dstDir, cutoff)
	require.NoError(t, err)

	// 裁剪后无任何 LotSize > 0 的标的，LotSizeSource/LotSizeAsOf 必须清空。
	require.Empty(t, dstManifest.LotSizeSource)
	require.Empty(t, dstManifest.LotSizeAsOf)

	gotUni, err := ReadUniverse(filepath.Join(dstDir, UniverseFileName))
	require.NoError(t, err)
	uniMap := map[MarketSubject]UniverseRow{}
	for _, u := range gotUni {
		uniMap[MarketSubject{Market: u.Market, SubjectID: u.SubjectID}] = u
	}
	require.Len(t, uniMap, 3)
	require.Contains(t, uniMap, MarketSubject{Market: "spot", SubjectID: "BTC-USDT"}, "未来 swap 上市不得抹除 cutoff 前的 spot BTC-USDT")
	require.NotContains(t, uniMap, MarketSubject{Market: "swap", SubjectID: "BTC-USDT"})

	// TOKEN-A 与 TOKEN-B 在 cutoff 时均处于退市段，universe.DelistedAt 必须精确等于 tDelist1。
	tokenA := uniMap[MarketSubject{Market: "spot", SubjectID: "TOKEN-A"}]
	require.NotNil(t, tokenA.DelistedAt, "cutoff 前退市、cutoff 后重上市的标的不得令 delisted_at 变 nil 泄露未来复活")
	require.Equal(t, tDelist1.UnixMilli(), *tokenA.DelistedAt)

	tokenB := uniMap[MarketSubject{Market: "spot", SubjectID: "TOKEN-B"}]
	require.NotNil(t, tokenB.DelistedAt)
	require.Equal(t, tDelist1.UnixMilli(), *tokenB.DelistedAt)
}
