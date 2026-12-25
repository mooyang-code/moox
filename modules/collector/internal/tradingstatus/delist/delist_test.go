package delist

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/attention"
	"github.com/mooyang-code/moox/modules/collector/internal/store"
	"github.com/mooyang-code/moox/modules/collector/schema"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

var testNow = time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)

func readSample(t *testing.T, name string, target any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, target))
}

// 币安现货：官方样例（delistTime 是毫秒时间戳）。只保留 USDT 计价、下架时间在未来的条目。
func TestParseBinanceSpotScheduleOfficialSample(t *testing.T) {
	var schedule binanceDelistSchedule
	readSample(t, "binance_spot_delist_schedule.json", &schedule)

	before := time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC)
	notices := parseBinanceSpotSchedule(schedule, before)
	require.Len(t, notices, 2, "BNBBUSD 不是 USDT 计价")
	require.Equal(t, Notice{Exchange: "binance", Market: events.DelistMarketSpot, Symbol: "ADAUSDT", DelistAt: time.UnixMilli(1686161202000).UTC(), Source: events.DelistSourceBinanceSpotSchedule}, notices[0])
	require.Equal(t, "BNBUSDT", notices[1].Symbol)

	require.Empty(t, parseBinanceSpotSchedule(schedule, testNow), "下架时间已过的条目忽略")
}

// 币安 U 本位合约：永续合约的交割时间正常是占位的远期值（官方样例 4133404800000），出现近期的真实时间才是下架。
func TestParseBinanceSwapExchangeInfoOnlyPerpetualUSDTWithRealDeliveryDate(t *testing.T) {
	var info binanceSwapExchangeInfo
	readSample(t, "binance_fapi_exchange_info.json", &info)

	notices := parseBinanceSwapExchangeInfo(info, testNow)
	require.Equal(t, []Notice{
		{Exchange: "binance", Market: events.DelistMarketSwap, Symbol: "FOOUSDT", DelistAt: time.UnixMilli(1793865600000).UTC(), Source: events.DelistSourceBinanceSwapExchangeInfo},
		{Exchange: "binance", Market: events.DelistMarketSwap, Symbol: "DELIVUSDT", DelistAt: time.UnixMilli(1793952000000).UTC(), Source: events.DelistSourceBinanceSwapExchangeInfo},
		{Exchange: "binance", Market: events.DelistMarketSwap, Symbol: "ETFUSDT", DelistAt: time.UnixMilli(1793952000000).UTC(), Source: events.DelistSourceBinanceSwapExchangeInfo},
	}, notices, "PERPETUAL、下架流程中的 PERPETUAL_DELIVERING 与股票类永续 TRADIFI_PERPETUAL 都算；占位远期值、季度合约、非 USDT 计价、已经过去的交割时间都不算")
}

// OKX 现货、永续：expTime 为空是正常的产品；有值、而且在未来才是计划下架。现货只要 USDT 计价，永续只要 USDT 本位。
func TestParseOKXInstrumentsOnlyUSDTWithExpTime(t *testing.T) {
	var swap okxInstruments
	readSample(t, "okx_instruments_swap.json", &swap)
	require.Equal(t, []Notice{{Exchange: "okx", Market: events.DelistMarketSwap, Symbol: "FOO-USDT-SWAP", DelistAt: time.UnixMilli(1793865600000).UTC(), Source: events.DelistSourceOKXSwapInstruments}},
		parseOKXInstruments(swap, events.DelistMarketSwap, testNow))

	var spot okxInstruments
	readSample(t, "okx_instruments_spot.json", &spot)
	require.Equal(t, []Notice{{Exchange: "okx", Market: events.DelistMarketSpot, Symbol: "FOO-USDT", DelistAt: time.UnixMilli(1793865600000).UTC(), Source: events.DelistSourceOKXSpotInstruments}},
		parseOKXInstruments(spot, events.DelistMarketSpot, testNow), "USDC 计价、下架时间已过的不算")
}

// OKX 现货有计划下架时间时，检测一轮就登记并发布现货的下架事件（请求的是 SPOT 产品列表）。
func TestOKXSpotExpTimePublishesADelistEvent(t *testing.T) {
	var spot okxInstruments
	readSample(t, "okx_instruments_spot.json", &spot)
	getter := &fakeGetter{body: spot}
	source := &OKX{Client: getter, Market: events.DelistMarketSpot, Now: func() time.Time { return testNow }}
	require.Equal(t, "OKX 现货产品信息", source.Name())
	db := openStore(t)
	registrar, _ := newRegistrar(t, db)
	(&Detector{Sources: []Source{source}, Registrar: registrar}).RunOnce(context.Background())
	require.Equal(t, "openapi.okx.com", getter.domain)
	require.Equal(t, "/api/v5/public/instruments", getter.path)
	require.Equal(t, "SPOT", getter.query.Get("instType"))

	pending, err := db.Resample().PendingEvents(context.Background(), 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	registry, err := events.DefaultRegistry()
	require.NoError(t, err)
	message, err := registry.UnmarshalMessage(pending[0].Payload)
	require.NoError(t, err)
	require.Equal(t, "okx:spot:FOO-USDT", message.GetSubjectId())
	_, err = registry.ValidateMessage(message)
	require.NoError(t, err, "新来源值能通过事件校验")
	var payload eventpb.InstrumentDelistScheduled
	require.NoError(t, proto.Unmarshal(message.GetPayload(), &payload))
	require.Equal(t, events.DelistSourceOKXSpotInstruments, payload.GetSource())
	require.Equal(t, int64(1793865600000), payload.GetDelistAt())
}

type fakeGetter struct {
	body    any
	err     error
	headers http.Header
	domain  string
	path    string
	query   url.Values
}

func (f *fakeGetter) GetDirectWithHeaders(_ context.Context, domain, path string, query url.Values, headers http.Header, result interface{}) error {
	f.domain, f.path, f.query, f.headers = domain, path, query, headers
	return f.fill(result)
}

func (f *fakeGetter) Get(_ context.Context, domain, path string, query url.Values, result interface{}) error {
	f.domain, f.path, f.query = domain, path, query
	return f.fill(result)
}

func (f *fakeGetter) fill(result interface{}) error {
	if f.err != nil {
		return f.err
	}
	raw, _ := json.Marshal(f.body)
	return json.Unmarshal(raw, result)
}

type fakeKeys struct {
	key string
	err error
}

func (f fakeKeys) ReadonlyKey(context.Context) (string, error) { return f.key, f.err }

func TestBinanceSpotSendsOnlyTheAPIKeyHeaderWithoutSignature(t *testing.T) {
	var schedule binanceDelistSchedule
	readSample(t, "binance_spot_delist_schedule.json", &schedule)
	getter := &fakeGetter{body: schedule}
	source := &BinanceSpot{Client: getter, Keys: fakeKeys{key: "readonly-api-key"}, Now: func() time.Time { return time.Date(2023, 6, 1, 0, 0, 0, 0, time.UTC) }}
	notices, err := source.Fetch(context.Background())
	require.NoError(t, err)
	require.Len(t, notices, 2)
	require.Equal(t, "api.binance.com", getter.domain)
	require.Equal(t, "/sapi/v1/spot/delist-schedule", getter.path)
	require.Equal(t, "readonly-api-key", getter.headers.Get("X-MBX-APIKEY"))
	require.Empty(t, getter.query.Get("signature"), "行情数据类接口不签名")

	missing := &BinanceSpot{Client: getter, Keys: fakeKeys{err: ErrReadonlyKeyMissing}}
	_, err = missing.Fetch(context.Background())
	require.ErrorIs(t, err, ErrReadonlyKeyMissing)
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := store.Open(&store.Options{Path: filepath.Join(t.TempDir(), "collector.db")})
	require.NoError(t, err)
	require.NoError(t, db.ApplySchema(schema.AllSQL()))
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newRegistrar(t *testing.T, db *store.Store) (*Registrar, *int) {
	t.Helper()
	registry, err := events.DefaultRegistry()
	require.NoError(t, err)
	wakes := 0
	return &Registrar{Repo: db.DelistNotices(), Registry: registry, Wake: func() { wakes++ }, Now: func() time.Time { return testNow }}, &wakes
}

func TestRegisterPublishesEachNoticeOnlyOnce(t *testing.T) {
	ctx := tracecontext.Start(context.Background(), "detect-round-1")
	db := openStore(t)
	registrar, wakes := newRegistrar(t, db)
	notice := Notice{Exchange: "binance", Market: events.DelistMarketSpot, Symbol: "FOOUSDT", DelistAt: time.UnixMilli(1793865600000).UTC(), Source: events.DelistSourceBinanceSpotSchedule}

	created, eventID, err := registrar.Register(ctx, notice)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, events.InstrumentDelistEventID("binance", events.DelistMarketSpot, "FOOUSDT", events.DelistScopeAll, notice.DelistAt), eventID)
	require.Equal(t, 1, *wakes)

	pending, err := db.Resample().PendingEvents(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	registry, _ := events.DefaultRegistry()
	message, err := registry.UnmarshalMessage(pending[0].Payload)
	require.NoError(t, err)
	require.Equal(t, events.SystemSpaceID, message.GetSpaceId())
	require.Equal(t, "binance:spot:FOOUSDT", message.GetSubjectId())
	require.Equal(t, eventID, message.GetEventId())
	require.Equal(t, "detect-round-1", message.GetTraceId(), "outbox 里存的是登记时这一轮的链路号")
	event, err := registry.ValidateMessage(message)
	require.NoError(t, err)
	require.Equal(t, events.InstrumentDelistScheduled.Name(), event.Name())
	var payload eventpb.InstrumentDelistScheduled
	require.NoError(t, proto.Unmarshal(message.GetPayload(), &payload))
	require.Equal(t, events.DelistScopeAll, payload.GetScope())
	require.Equal(t, notice.DelistAt, time.UnixMilli(payload.GetDelistAt()).UTC())

	// 同一条（来源换了也一样）再次被报告：只更新最后报告时间，不再发布；换了一轮、链路号不同也一样。
	again := notice
	again.Source = events.DelistSourceManual
	created, _, err = registrar.Register(tracecontext.Start(ctx, "detect-round-2"), again)
	require.NoError(t, err)
	require.False(t, created)
	pending, err = db.Resample().PendingEvents(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, 1, *wakes)

	// 下架时间变了就是新条目，发布新事件。
	changed := notice
	changed.DelistAt = notice.DelistAt.Add(24 * time.Hour)
	created, changedID, err := registrar.Register(ctx, changed)
	require.NoError(t, err)
	require.True(t, created)
	require.NotEqual(t, eventID, changedID)

	// 下架时间改了又改回以前出现过的值：与最近一次发布的时间不同，所以要再发布一次（序号不同，事件 ID 不会和以前的重复）。
	back := notice
	created, backID, err := registrar.Register(ctx, back)
	require.NoError(t, err)
	require.True(t, created, "与最近一次发布的下架时间（+1 天）不同")
	require.NotEqual(t, eventID, backID)
	require.Contains(t, backID, "-r2")
	created, sameID, err := registrar.Register(ctx, back)
	require.NoError(t, err)
	require.False(t, created, "与最近一次发布的下架时间相同")
	require.Equal(t, backID, sameID, "已经登记过的返回已有的事件 ID")

	// 仅模拟盘的演练登记不会挡住同标的同时间的真实下架。
	paper := notice
	paper.Scope = events.DelistScopePaperOnly
	created, paperID, err := registrar.Register(ctx, paper)
	require.NoError(t, err)
	require.True(t, created)
	require.NotEqual(t, eventID, paperID)
}

func TestRegisterValidatesNotice(t *testing.T) {
	registrar, _ := newRegistrar(t, openStore(t))
	valid := Notice{Exchange: "binance", Market: events.DelistMarketSwap, Symbol: "FOOUSDT", DelistAt: testNow.Add(time.Hour), Source: events.DelistSourceManual}
	for name, mutate := range map[string]func(*Notice){
		"大写交易所":  func(n *Notice) { n.Exchange = "BINANCE" },
		"市场不对":   func(n *Notice) { n.Market = "FUTURES" },
		"代码为空":   func(n *Notice) { n.Symbol = "" },
		"代码带冒号":  func(n *Notice) { n.Symbol = "A:B" },
		"没有下架时间": func(n *Notice) { n.DelistAt = time.Time{} },
		"范围不对":   func(n *Notice) { n.Scope = "SOME" },
	} {
		broken := valid
		mutate(&broken)
		_, _, err := registrar.Register(context.Background(), broken)
		require.Error(t, err, name)
	}
	// 手工登记可以补录过去的下架时间。
	past := valid
	past.DelistAt = testNow.Add(-48 * time.Hour)
	created, _, err := registrar.Register(context.Background(), past)
	require.NoError(t, err)
	require.True(t, created)
}

type scriptedSource struct {
	name    string
	results []sourceResult
	calls   int
}

type sourceResult struct {
	notices []Notice
	err     error
}

func (s *scriptedSource) Name() string { return s.name }
func (s *scriptedSource) Fetch(context.Context) ([]Notice, error) {
	result := s.results[min(s.calls, len(s.results)-1)]
	s.calls++
	return result.notices, result.err
}

func TestDetectorPublishesOncePerNoticeAndRaisesAttention(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	registrar, _ := newRegistrar(t, db)
	attn := attention.New(prometheus.NewRegistry())
	notice := Notice{Exchange: "okx", Market: events.DelistMarketSwap, Symbol: "FOO-USDT-SWAP", DelistAt: testNow.Add(72 * time.Hour), Source: events.DelistSourceOKXSwapInstruments}
	flaky := &scriptedSource{name: "OKX", results: []sourceResult{{notices: []Notice{notice}}, {err: errors.New("超时")}, {err: errors.New("超时")}, {err: errors.New("超时")}, {notices: []Notice{notice}}}}
	keyless := &scriptedSource{name: "币安现货", results: []sourceResult{{err: ErrReadonlyKeyMissing}, {notices: nil}}}
	detector := &Detector{Sources: []Source{flaky, keyless}, Registrar: registrar, Attention: attn}

	detector.RunOnce(ctx) // OKX 发现一条；币安现货缺 Key
	pending, err := db.Resample().PendingEvents(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, 1.0, attention.Value(attn, attention.KindReadonlyKeyMissing, "币安现货"+readonlyKeyMissingDetail))
	require.Less(t, len("币安现货"+readonlyKeyMissingDetail), 480, "detail 超过 Collector 关注项的字节上限会被截断")
	require.Equal(t, 0.0, attention.Value(attn, attention.KindSourceFailed, ""))

	detector.RunOnce(ctx) // 币安现货补上 Key 后恢复；OKX 第 1 次失败
	detector.RunOnce(ctx) // 第 2 次失败
	require.Equal(t, 0.0, attention.Value(attn, attention.KindReadonlyKeyMissing, ""))
	require.Equal(t, 0.0, attention.Value(attn, attention.KindSourceFailed, ""), "连续失败不到 3 次不告警")
	detector.RunOnce(ctx) // 第 3 次失败
	require.Equal(t, 1.0, attention.Value(attn, attention.KindSourceFailed, "OKX 连续 3 次以上失败：超时"))

	detector.RunOnce(ctx) // 恢复，同一条下架不再重复发布
	require.Equal(t, 0.0, attention.Value(attn, attention.KindSourceFailed, ""))
	pending, err = db.Resample().PendingEvents(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1, "同一条只发布一次")
}

// 币安现货计划里同一个代码出现在两个下架时间组：只取最早的，多轮轮询也只发布一次。
func TestDetectorKeepsEarliestWhenSameSymbolHasTwoDelistTimes(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	registrar, _ := newRegistrar(t, db)
	early := Notice{Exchange: "binance", Market: events.DelistMarketSpot, Symbol: "FOOUSDT", DelistAt: testNow.Add(72 * time.Hour), Source: events.DelistSourceBinanceSpotSchedule}
	late := early
	late.DelistAt = testNow.Add(96 * time.Hour)
	other := Notice{Exchange: "binance", Market: events.DelistMarketSpot, Symbol: "BARUSDT", DelistAt: testNow.Add(96 * time.Hour), Source: events.DelistSourceBinanceSpotSchedule}
	// 两轮的顺序不同：不管谁先出现，结果一样。
	source := &scriptedSource{name: "币安现货", results: []sourceResult{{notices: []Notice{early, other, late}}, {notices: []Notice{late, early, other}}}}
	detector := &Detector{Sources: []Source{source}, Registrar: registrar}

	detector.RunOnce(ctx)
	detector.RunOnce(ctx)
	pending, err := db.Resample().PendingEvents(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 2, "FOOUSDT 与 BARUSDT 各发布一次，不在两个时间之间来回发布")

	got := earliestPerInstrument([]Notice{late, early})
	require.Len(t, got, 1)
	require.True(t, got[0].DelistAt.Equal(early.DelistAt))
	paper := early
	paper.Scope = events.DelistScopePaperOnly
	require.Len(t, earliestPerInstrument([]Notice{early, paper}), 2, "范围不同不合并")
}

// 通知校验：交易所只放行 binance、okx，交易所代码必须是大写。
func TestNoticeValidateRequiresKnownExchangeAndUpperSymbol(t *testing.T) {
	base := Notice{Exchange: "binance", Market: events.DelistMarketSpot, Symbol: "FOOUSDT", DelistAt: time.Now()}
	require.NoError(t, base.Validate())
	for name, mutate := range map[string]func(*Notice){
		"未知交易所": func(n *Notice) { n.Exchange = "kraken" },
		"大写交易所": func(n *Notice) { n.Exchange = "BINANCE" },
		"小写代码":  func(n *Notice) { n.Symbol = "foousdt" },
		"带空格":   func(n *Notice) { n.Symbol = " FOOUSDT" },
	} {
		notice := base
		mutate(&notice)
		require.Error(t, notice.Validate(), name)
	}
}

// 来源返回小写或大小写混用的代码：Register 统一成大写再校验，照常发布，不漏报。
func TestRegisterUppercasesSymbolBeforeValidating(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	registrar, _ := newRegistrar(t, db)
	notice := Notice{Exchange: "okx", Market: events.DelistMarketSwap, Symbol: " foo-USDT-SWAP ", DelistAt: testNow.Add(72 * time.Hour), Source: events.DelistSourceOKXSwapInstruments}
	created, _, err := registrar.Register(ctx, notice)
	require.NoError(t, err)
	require.True(t, created)
	pending, err := db.Resample().PendingEvents(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, "okx:swap:FOO-USDT-SWAP", pending[0].SubjectToken)
}

// 来源返回的条目被校验拒绝（交易所、市场不对，代码带冒号等）：这一条没有发布，等于漏报，要按来源故障关注项报出来，下一轮不再被拒就恢复。
func TestDetectorReportsRejectedNotices(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	registrar, _ := newRegistrar(t, db)
	attn := attention.New(prometheus.NewRegistry())
	bad := Notice{Exchange: "okx", Market: events.DelistMarketSwap, Symbol: "FOO:USDT", DelistAt: testNow.Add(72 * time.Hour), Source: events.DelistSourceOKXSwapInstruments}
	good := Notice{Exchange: "okx", Market: events.DelistMarketSwap, Symbol: "BAR-USDT-SWAP", DelistAt: testNow.Add(72 * time.Hour), Source: events.DelistSourceOKXSwapInstruments}
	source := &scriptedSource{name: "OKX", results: []sourceResult{{notices: []Notice{bad, good}}, {notices: []Notice{good}}}}
	detector := &Detector{Sources: []Source{source}, Registrar: registrar, Attention: attn}

	detector.RunOnce(ctx)
	pending, err := db.Resample().PendingEvents(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1, "合法的照常发布，不因一条被拒绝而整批失败")
	require.Equal(t, 1.0, attention.Value(attn, attention.KindSourceFailed, "OKX 有下架条目被校验拒绝、没有发布（可能漏报），详见 Collector 日志"))

	detector.RunOnce(ctx)
	require.Equal(t, 0.0, attention.Value(attn, attention.KindSourceFailed, ""), "下一轮不再被拒就恢复")
}

// 被拒条目的关注项 detail 是每个来源一段固定文字：被拒条数、来源返回顺序变化都不会换成新的指标序列。
func TestRejectedAttentionDetailIsStable(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	registrar, _ := newRegistrar(t, db)
	attn := attention.New(prometheus.NewRegistry())
	bad1 := Notice{Exchange: "okx", Market: events.DelistMarketSwap, Symbol: "AAA:USDT", DelistAt: testNow.Add(72 * time.Hour), Source: events.DelistSourceOKXSwapInstruments}
	bad2 := Notice{Exchange: "okx", Market: events.DelistMarketSwap, Symbol: "BBB:USDT", DelistAt: testNow.Add(72 * time.Hour), Source: events.DelistSourceOKXSwapInstruments}
	source := &scriptedSource{name: "OKX", results: []sourceResult{{notices: []Notice{bad1}}, {notices: []Notice{bad1, bad2}}, {notices: []Notice{bad2, bad1}}}}
	detector := &Detector{Sources: []Source{source}, Registrar: registrar, Attention: attn}
	const detail = "OKX 有下架条目被校验拒绝、没有发布（可能漏报），详见 Collector 日志"
	for i := 0; i < 3; i++ {
		detector.RunOnce(ctx)
		require.Equal(t, 1.0, attention.Value(attn, attention.KindSourceFailed, detail), "第 %d 轮", i)
	}
}

// 去重在转大写之前会漏掉大小写不同的同一个币：同一来源一轮返回 fooUSDT 与 FOOUSDT、下架时间不同时，只登记下架时间最早的一条，
// 多跑几轮也不会积出多条待发布事件、不会来回改期。
func TestCaseVariantsAreDedupedToEarliest(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	registrar, _ := newRegistrar(t, db)
	early := Notice{Exchange: "binance", Market: events.DelistMarketSpot, Symbol: "fooUSDT", DelistAt: testNow.Add(48 * time.Hour), Source: events.DelistSourceBinanceSpotSchedule}
	late := Notice{Exchange: "binance", Market: events.DelistMarketSpot, Symbol: "FOOUSDT", DelistAt: testNow.Add(96 * time.Hour), Source: events.DelistSourceBinanceSpotSchedule}
	source := &scriptedSource{name: "币安现货", results: []sourceResult{{notices: []Notice{early, late}}, {notices: []Notice{late, early}}}}
	detector := &Detector{Sources: []Source{source}, Registrar: registrar}
	for i := 0; i < 4; i++ {
		detector.RunOnce(ctx)
	}
	pending, err := db.Resample().PendingEvents(ctx, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1, "只发布下架时间最早的一条")
}

// crypto 空间没有启用的采集任务时不检测：不请求来源，之前的失败关注项也清掉。
func TestDetectorSkipsWhenInactive(t *testing.T) {
	ctx := context.Background()
	db := openStore(t)
	registrar, _ := newRegistrar(t, db)
	attn := attention.New(prometheus.NewRegistry())
	failing := &scriptedSource{name: "OKX", results: []sourceResult{{err: errors.New("超时")}, {err: errors.New("超时")}, {err: errors.New("超时")}}}
	active := true
	detector := &Detector{Sources: []Source{failing}, Registrar: registrar, Attention: attn,
		Active: func(context.Context) (bool, error) { return active, nil }}
	for range 3 {
		detector.RunOnce(ctx)
	}
	require.Equal(t, 1.0, attention.Value(attn, attention.KindSourceFailed, "OKX 连续 3 次以上失败：超时"))

	active = false
	detector.RunOnce(ctx)
	require.Equal(t, 3, failing.calls, "不检测的轮次不请求来源")
	require.Equal(t, 0.0, attention.Value(attn, attention.KindSourceFailed, ""), "不检测的轮次清掉之前的失败")
}
