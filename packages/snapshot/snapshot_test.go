package snapshot

import (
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
