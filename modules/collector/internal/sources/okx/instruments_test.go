package okx

import (
	"context"
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/subjectsync"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
)

// 产品样例取自 2026-12-05 的真实产品列表（字段都是字符串）。
func spotItem(instID, base, quote, state, category, group string) instrument {
	return instrument{InstType: "SPOT", InstID: instID, BaseCcy: base, QuoteCcy: quote, RuleType: "normal", State: state, InstCategory: category, GroupID: group}
}

func swapItem(instID, valueCcy, settle, ctType, ruleType, state, category string) instrument {
	return instrument{InstType: "SWAP", InstID: instID, CtValCcy: valueCcy, SettleCcy: settle, CtType: ctType, RuleType: ruleType, State: state, InstCategory: category, GroupID: "1"}
}

func instrumentsHandler(spot, swap []instrument) func(string, url.Values) okxReply {
	return func(path string, query url.Values) okxReply {
		if path != pathInstruments {
			return okxReply{Code: "50000"}
		}
		if query.Get("instType") == "SWAP" {
			return okxReply{Data: swap}
		}
		return okxReply{Data: spot}
	}
}

func subjectIDs(snapshot marketdata.InstrumentSnapshot) map[string]marketdata.Instrument {
	out := map[string]marketdata.Instrument{}
	for _, item := range snapshot.Instruments {
		out[item.SubjectID] = item
	}
	return out
}

// 现货只要 USDT 计价，永续只要 USDT 结算的线性普通合约；测试与预上线的不要；live 换成统一的正常交易值，其余状态原样保留。
func TestInstrumentSnapshotKeepsTheCollectedScope(t *testing.T) {
	spot := []instrument{
		spotItem("BTC-USDT", "BTC", "USDT", "live", "1", "12"),
		spotItem("XAAPL-USDT", "XAAPL", "USDT", "live", "3", "12"),
		spotItem("OLD-USDT", "OLD", "USDT", "suspend", "1", "12"),
		spotItem("BTC-USDC", "BTC", "USDC", "live", "1", "12"),
		spotItem("BTC-EUR", "BTC", "EUR", "live", "1", "18"),
		spotItem("NEW-USDT", "NEW", "USDT", "preopen", "1", "12"),
		spotItem("TST-USDT", "TST", "USDT", "test", "1", "12"),
	}
	swap := []instrument{
		swapItem("BTC-USDT-SWAP", "BTC", "USDT", "linear", "normal", "live", "1"),
		swapItem("BTC-USD-SWAP", "USD", "BTC", "inverse", "normal", "live", "1"),
		swapItem("ETH-USDC-SWAP", "ETH", "USDC", "linear", "normal", "live", "1"),
		swapItem("PRE-USDT-SWAP", "PRE", "USDT", "linear", "pre_market", "live", "1"),
	}
	fake := &fakeOKX{handle: instrumentsHandler(spot, swap)}
	at := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)

	snapshot, err := testAdapter(marketdata.InstrumentSpot, fake, at).FetchInstrumentSnapshot(context.Background(), marketdata.InstrumentRequest{MarketID: "crypto", ExchangeID: "okx"})
	require.NoError(t, err)
	require.Equal(t, "okx", snapshot.SourceProvider)
	require.Equal(t, at, snapshot.FetchedAt)
	items := subjectIDs(snapshot)
	require.Len(t, items, 3)
	require.Equal(t, marketdata.Instrument{SubjectID: "BTC-USDT", ProviderSymbol: "BTC-USDT", Exchange: "okx", Name: "BTC/USDT", Status: "live",
		BaseAsset: "BTC", QuoteAsset: "USDT", TradingStatus: marketdata.InstrumentTrading}, items["BTC-USDT"])
	require.Equal(t, "suspend", items["OLD-USDT"].TradingStatus, "其余状态原样保留")
	require.Contains(t, items, "XAAPL-USDT", "非加密产品照样是标的，由标签按分类剔除")
	require.Equal(t, url.Values{"instType": {"SPOT"}}, fake.log()[0].query)

	snapshot, err = testAdapter(marketdata.InstrumentSwap, fake, at).FetchInstrumentSnapshot(context.Background(), marketdata.InstrumentRequest{})
	require.NoError(t, err)
	items = subjectIDs(snapshot)
	require.Len(t, items, 1)
	require.Equal(t, "BTC-USDT-SWAP", items["BTC-USDT"].ProviderSymbol)
	require.Equal(t, "BTC", items["BTC-USDT"].BaseAsset, "永续的基础币取合约面值币种")

	_, err = testAdapter(marketdata.InstrumentSpot, fake, at).FetchInstrumentSnapshot(context.Background(), marketdata.InstrumentRequest{ExchangeID: "binance"})
	require.ErrorIs(t, err, marketdata.ErrInvalidRequest)
}

// 交易所代码与按标的算出的写法不一致的跳过（订阅、取数用的是后者）；同一标的出现两次时留正常交易的那条，都是或都不是就都丢；
// 范围内一个也没有时报错（本轮同步失败、成员不变）。
func TestSnapshotInstrumentsSkipsMismatchesAndDuplicates(t *testing.T) {
	at := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
	preopenDup := swapItem("ADA-USDT-SWAP", "ADA", "USDT", "linear", "normal", "live", "1")
	preopenDup.ContTdSwTime = strconv.FormatInt(at.Add(time.Hour).UnixMilli(), 10)
	liveDup := swapItem("ada-usdt-swap", "ADA", "USDT", "linear", "normal", "live", "1")
	items := []instrument{
		swapItem("XBT-USDT-SWAP", "BTC", "USDT", "linear", "normal", "live", "1"),
		swapItem("ETH-USDT-SWAP", "ETH", "USDT", "linear", "normal", "live", "1"),
		swapItem("eth-usdt-swap", "ETH", "USDT", "linear", "normal", "suspend", "1"),
		preopenDup,
		liveDup,
		swapItem("SOL-USDT-SWAP", "SOL", "USDT", "linear", "normal", "live", "1"),
		swapItem("SOL-USDT-SWAP", "SOL", "USDT", "linear", "normal", "live", "1"),
	}
	instruments, err := snapshotInstruments(context.Background(), items, marketdata.InstrumentSwap, at)
	require.NoError(t, err)
	require.Len(t, instruments, 2)
	require.Equal(t, "ETH-USDT", instruments[0].SubjectID)
	require.Equal(t, marketdata.InstrumentTrading, instruments[0].TradingStatus)
	require.Equal(t, "ADA-USDT", instruments[1].SubjectID)
	require.Equal(t, marketdata.InstrumentTrading, instruments[1].TradingStatus)

	_, err = snapshotInstruments(context.Background(), items[:1], marketdata.InstrumentSwap, at)
	require.ErrorIs(t, err, marketdata.ErrProtocol)
	fake := &fakeOKX{handle: func(string, url.Values) okxReply { return okxReply{} }}
	_, err = fetchInstruments(context.Background(), fake, defaultDomain, "SPOT")
	require.ErrorIs(t, err, marketdata.ErrProtocol, "空列表按协议错误")
}

// live 但 listTime 或 contTdSwTime 晚于取快照时刻的产品记为 preopen，仍在采集范围内（由标签同步剔除）；
// 已到点（<= fetchedAt）、为空或非法字符串按正常交易处理；非 live 状态保留原值。
func TestInstrumentTradingStatusLaunchTime(t *testing.T) {
	// 故意选远早于真实墙钟的时刻，确保实现用的是传入的 fetchedAt 而不是 time.Now()。
	at := time.Date(2020, 1, 1, 8, 0, 0, 0, time.UTC)
	ms := func(t time.Time) string { return strconv.FormatInt(t.UnixMilli(), 10) }

	cases := []struct {
		name       string
		item       instrument
		fetchedAt  time.Time
		wantScope  bool
		wantStatus string
	}{
		{
			name:       "live 且 contTdSwTime 在未来（+1ms）",
			item:       instrument{InstType: "SPOT", InstID: "NEW-USDT", BaseCcy: "NEW", QuoteCcy: "USDT", State: "live", ListTime: ms(at.Add(-time.Hour)), ContTdSwTime: ms(at.Add(time.Millisecond))},
			fetchedAt:  at,
			wantScope:  true,
			wantStatus: "preopen",
		},
		{
			name:       "live 且只有 listTime 在未来（contTdSwTime 为空）",
			item:       instrument{InstType: "SPOT", InstID: "NEW-USDT", BaseCcy: "NEW", QuoteCcy: "USDT", State: "live", ListTime: ms(at.Add(time.Minute)), ContTdSwTime: ""},
			fetchedAt:  at,
			wantScope:  true,
			wantStatus: "preopen",
		},
		{
			name:       "live 且只有 listTime 在未来（contTdSwTime 已过）",
			item:       instrument{InstType: "SPOT", InstID: "NEW-USDT", BaseCcy: "NEW", QuoteCcy: "USDT", State: "live", ListTime: ms(at.Add(time.Minute)), ContTdSwTime: ms(at.Add(-time.Minute))},
			fetchedAt:  at,
			wantScope:  true,
			wantStatus: "preopen",
		},
		{
			name:       "live 且 listTime 与 contTdSwTime 都在未来",
			item:       instrument{InstType: "SWAP", InstID: "NEW-USDT-SWAP", CtValCcy: "NEW", SettleCcy: "USDT", CtType: "linear", RuleType: "normal", State: "live", ListTime: ms(at.Add(time.Minute)), ContTdSwTime: ms(at.Add(time.Hour))},
			fetchedAt:  at,
			wantScope:  true,
			wantStatus: "preopen",
		},
		{
			name:       "live 且时间恰好等于 fetchedAt",
			item:       instrument{InstType: "SPOT", InstID: "BTC-USDT", BaseCcy: "BTC", QuoteCcy: "USDT", State: "live", ListTime: ms(at), ContTdSwTime: ms(at)},
			fetchedAt:  at,
			wantScope:  true,
			wantStatus: marketdata.InstrumentTrading,
		},
		{
			name:       "live 且时间已过（-1ms）",
			item:       instrument{InstType: "SPOT", InstID: "BTC-USDT", BaseCcy: "BTC", QuoteCcy: "USDT", State: "live", ListTime: ms(at.Add(-time.Hour)), ContTdSwTime: ms(at.Add(-time.Millisecond))},
			fetchedAt:  at,
			wantScope:  true,
			wantStatus: marketdata.InstrumentTrading,
		},
		{
			name:       "live 且时间字段均为空或空白",
			item:       instrument{InstType: "SPOT", InstID: "BTC-USDT", BaseCcy: "BTC", QuoteCcy: "USDT", State: "live", ListTime: "", ContTdSwTime: "   "},
			fetchedAt:  at,
			wantScope:  true,
			wantStatus: marketdata.InstrumentTrading,
		},
		{
			name:       "live 且时间含首尾空白仍在未来",
			item:       instrument{InstType: "SPOT", InstID: "NEW-USDT", BaseCcy: "NEW", QuoteCcy: "USDT", State: "live", ContTdSwTime: " " + ms(at.Add(time.Second)) + " "},
			fetchedAt:  at,
			wantScope:  true,
			wantStatus: "preopen",
		},
		{
			name:       "live 且 fetchedAt 带亚毫秒：同毫秒已过",
			item:       instrument{InstType: "SPOT", InstID: "BTC-USDT", BaseCcy: "BTC", QuoteCcy: "USDT", State: "live", ContTdSwTime: ms(at)},
			fetchedAt:  at.Add(500 * time.Microsecond),
			wantScope:  true,
			wantStatus: marketdata.InstrumentTrading,
		},
		{
			name:       "live 且 fetchedAt 带亚毫秒：下一毫秒仍在未来",
			item:       instrument{InstType: "SPOT", InstID: "NEW-USDT", BaseCcy: "NEW", QuoteCcy: "USDT", State: "live", ContTdSwTime: ms(at.Add(time.Millisecond))},
			fetchedAt:  at.Add(500 * time.Microsecond),
			wantScope:  true,
			wantStatus: "preopen",
		},
		{
			name:       "live 且非 UTC 时区 fetchedAt 按同一时刻比较",
			item:       instrument{InstType: "SPOT", InstID: "BTC-USDT", BaseCcy: "BTC", QuoteCcy: "USDT", State: "live", ContTdSwTime: ms(at)},
			fetchedAt:  at.In(time.FixedZone("UTC+8", 8*3600)),
			wantScope:  true,
			wantStatus: marketdata.InstrumentTrading,
		},
		{
			name:       "live 且 fetchedAt 为零值时不误判为 preopen",
			item:       instrument{InstType: "SPOT", InstID: "BTC-USDT", BaseCcy: "BTC", QuoteCcy: "USDT", State: "live", ListTime: ms(at)},
			fetchedAt:  time.Time{},
			wantScope:  true,
			wantStatus: marketdata.InstrumentTrading,
		},
		{
			name:       "live 且非法/非正/溢出时间字符串按正常交易处理",
			item:       instrument{InstType: "SPOT", InstID: "BTC-USDT", BaseCcy: "BTC", QuoteCcy: "USDT", State: "live", ListTime: "not-a-timestamp", ContTdSwTime: "0"},
			fetchedAt:  at,
			wantScope:  true,
			wantStatus: marketdata.InstrumentTrading,
		},
		{
			name:       "live 且负数与溢出时间字符串按正常交易处理",
			item:       instrument{InstType: "SPOT", InstID: "BTC-USDT", BaseCcy: "BTC", QuoteCcy: "USDT", State: "live", ListTime: "-1000", ContTdSwTime: "99999999999999999999999999"},
			fetchedAt:  at,
			wantScope:  true,
			wantStatus: marketdata.InstrumentTrading,
		},
		{
			name:       "live 且一个时间非法而另一个在未来仍判 preopen",
			item:       instrument{InstType: "SPOT", InstID: "NEW-USDT", BaseCcy: "NEW", QuoteCcy: "USDT", State: "live", ListTime: "bad", ContTdSwTime: ms(at.Add(time.Minute))},
			fetchedAt:  at,
			wantScope:  true,
			wantStatus: "preopen",
		},
		{
			name:       "suspend 状态即使时间在未来仍保留原状态",
			item:       instrument{InstType: "SPOT", InstID: "SUS-USDT", BaseCcy: "SUS", QuoteCcy: "USDT", State: "suspend", ListTime: ms(at.Add(time.Hour)), ContTdSwTime: ms(at.Add(time.Hour))},
			fetchedAt:  at,
			wantScope:  true,
			wantStatus: "suspend",
		},
		{
			name:       "原始 preopen 状态不在采集范围并保留原状态",
			item:       instrument{InstType: "SPOT", InstID: "PRE-USDT", BaseCcy: "PRE", QuoteCcy: "USDT", State: "preopen", ListTime: ms(at.Add(-time.Hour))},
			fetchedAt:  at,
			wantScope:  false,
			wantStatus: "preopen",
		},
		{
			name:       "原始 test 状态不在采集范围并保留原状态",
			item:       instrument{InstType: "SPOT", InstID: "TST-USDT", BaseCcy: "TST", QuoteCcy: "USDT", State: "test", ContTdSwTime: ms(at.Add(time.Hour))},
			fetchedAt:  at,
			wantScope:  false,
			wantStatus: "test",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.wantScope, tc.item.inScope())
			require.Equal(t, tc.wantStatus, tc.item.tradingStatus(tc.fetchedAt))
		})
	}
}

type okxListerFunc func(context.Context) ([]marketdata.Instrument, error)

func (f okxListerFunc) List(ctx context.Context) ([]marketdata.Instrument, error) { return f(ctx) }

type memoryTagStore struct {
	tags    []*pb.Tag
	applied map[string][]string
}

func (*memoryTagStore) UpdateSubjectAttributes(context.Context, string, []*pb.SubjectAttributes) (int, int, error) {
	return 0, 0, nil
}

func (s *memoryTagStore) ListTags(context.Context) ([]*pb.Tag, error) { return s.tags, nil }

func (s *memoryTagStore) ApplyTagSnapshot(_ context.Context, _, tagID string, items []*pb.TagSnapshotItem) error {
	if s.applied == nil {
		s.applied = map[string][]string{}
	}
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.GetSubjectId())
	}
	sort.Strings(ids)
	s.applied[tagID] = ids
	return nil
}

func (s *memoryTagStore) ListTagMembers(context.Context, string, string, string) ([]*pb.TagMember, error) {
	return nil, nil
}

// 端到端验证原始 JSON 字段名（listTime、contTdSwTime）解析、SnapshotAt 透传，以及经标签同步（keepTradable）后
// 未到上线时间的新币不进标签、到点后自动加入。
func TestFetchInstrumentSnapshotLaunchTimeJSONAndTagSync(t *testing.T) {
	at := time.Date(2020, 1, 1, 8, 0, 0, 0, time.UTC)
	ms := func(d time.Duration) string { return strconv.FormatInt(at.Add(d).UnixMilli(), 10) }

	spotJSON := json.RawMessage(`[
		{"instType":"SPOT","instId":"BTC-USDT","baseCcy":"BTC","quoteCcy":"USDT","state":"live","instCategory":"1","groupId":"12","listTime":"` + ms(-24*time.Hour) + `","contTdSwTime":""},
		{"instType":"SPOT","instId":"EXACT-USDT","baseCcy":"EXACT","quoteCcy":"USDT","state":"live","instCategory":"1","groupId":"12","listTime":"` + ms(-time.Hour) + `","contTdSwTime":"` + ms(0) + `"},
		{"instType":"SPOT","instId":"AUCTION-USDT","baseCcy":"AUCTION","quoteCcy":"USDT","state":"live","instCategory":"1","groupId":"12","listTime":"` + ms(-time.Minute) + `","contTdSwTime":"` + ms(time.Hour) + `"},
		{"instType":"SPOT","instId":"UPCOMING-USDT","baseCcy":"UPCOMING","quoteCcy":"USDT","state":"live","instCategory":"1","groupId":"12","listTime":"` + ms(30*time.Minute) + `","contTdSwTime":""},
		{"instType":"SPOT","instId":"BOTH-USDT","baseCcy":"BOTH","quoteCcy":"USDT","state":"live","instCategory":"1","groupId":"12","listTime":"` + ms(10*time.Minute) + `","contTdSwTime":"` + ms(2*time.Hour) + `"}
	]`)
	swapJSON := json.RawMessage(`[
		{"instType":"SWAP","instId":"BTC-USDT-SWAP","ctValCcy":"BTC","settleCcy":"USDT","ctType":"linear","ruleType":"normal","state":"live","instCategory":"1","groupId":"1","listTime":"` + ms(-24*time.Hour) + `","contTdSwTime":""},
		{"instType":"SWAP","instId":"NEW-USDT-SWAP","ctValCcy":"NEW","settleCcy":"USDT","ctType":"linear","ruleType":"normal","state":"live","instCategory":"1","groupId":"1","listTime":"` + ms(time.Hour) + `","contTdSwTime":""}
	]`)

	fake := &fakeOKX{handle: func(path string, query url.Values) okxReply {
		if path != pathInstruments {
			return okxReply{Code: "50000"}
		}
		if query.Get("instType") == "SWAP" {
			return okxReply{Data: swapJSON}
		}
		return okxReply{Data: spotJSON}
	}}

	// 传入 SnapshotAt（adapter.now 故意设在很晚的时刻，确认优先使用 req.SnapshotAt）。
	spotAdapter := testAdapter(marketdata.InstrumentSpot, fake, at.Add(48*time.Hour))
	snapshot, err := spotAdapter.FetchInstrumentSnapshot(context.Background(), marketdata.InstrumentRequest{MarketID: "crypto", ExchangeID: "okx", SnapshotAt: at})
	require.NoError(t, err)
	require.Equal(t, at, snapshot.FetchedAt)
	items := subjectIDs(snapshot)
	require.Len(t, items, 5, "inScope 不剔除 live 新币，全部保留在快照里")
	require.Equal(t, marketdata.InstrumentTrading, items["BTC-USDT"].TradingStatus)
	require.Equal(t, marketdata.InstrumentTrading, items["EXACT-USDT"].TradingStatus)
	require.Equal(t, "preopen", items["AUCTION-USDT"].TradingStatus)
	require.Equal(t, "live", items["AUCTION-USDT"].Status)
	require.Equal(t, "preopen", items["UPCOMING-USDT"].TradingStatus)
	require.Equal(t, "preopen", items["BOTH-USDT"].TradingStatus)

	// 永续同样按 listTime / contTdSwTime 过滤。
	swapAdapter := testAdapter(marketdata.InstrumentSwap, fake, at)
	swapSnapshot, err := swapAdapter.FetchInstrumentSnapshot(context.Background(), marketdata.InstrumentRequest{})
	require.NoError(t, err)
	swapItems := subjectIDs(swapSnapshot)
	require.Len(t, swapItems, 2)
	require.Equal(t, marketdata.InstrumentTrading, swapItems["BTC-USDT"].TradingStatus)
	require.Equal(t, "preopen", swapItems["NEW-USDT"].TradingStatus)

	// 经标签同步（keepTradable）：未到点的新币不进标签，到点后的下一次同步自动加入。
	now := at
	clockedSpot := NewMarketDataAdapter(AdapterConfig{InstrumentType: marketdata.InstrumentSpot, Config: testConfig(), Now: func() time.Time { return now }})
	clockedSpot.client = fake
	store := &memoryTagStore{tags: []*pb.Tag{{
		SpaceId: "crypto", TagId: "okx_spot", Mode: "auto",
		Attributes: map[string]string{"sync.source": "okx", "market_type": "spot"},
	}}}
	runner := &subjectsync.TagRunner{
		Store: store,
		Listers: subjectsync.Listers{
			{MarketID: "crypto", Source: "okx", InstrumentType: "spot"}: okxListerFunc(func(ctx context.Context) ([]marketdata.Instrument, error) {
				snap, snapErr := clockedSpot.FetchInstrumentSnapshot(ctx, marketdata.InstrumentRequest{MarketID: "crypto", ExchangeID: "okx"})
				if snapErr != nil {
					return nil, snapErr
				}
				return snap.Instruments, nil
			}),
		},
		FetchTimeout:      time.Second,
		KeepHaltedMembers: true,
		RetryDelays:       []time.Duration{},
	}

	results, err := runner.SyncTags(context.Background(), subjectsync.Filter{SpaceID: "crypto", TagID: "okx_spot"})
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, subjectsync.StatusSuccess, results[0].Status)
	require.Equal(t, []string{"BTC-USDT", "EXACT-USDT"}, store.applied["okx_spot"], "未到 listTime 或 contTdSwTime 的新币不进标签")

	now = at.Add(time.Hour)
	results, err = runner.SyncTags(context.Background(), subjectsync.Filter{SpaceID: "crypto", TagID: "okx_spot"})
	require.NoError(t, err)
	require.Equal(t, subjectsync.StatusSuccess, results[0].Status)
	require.Equal(t, []string{"AUCTION-USDT", "BTC-USDT", "EXACT-USDT", "UPCOMING-USDT"}, store.applied["okx_spot"], "到点后自动加入，contTdSwTime 未到的仍排除")

	now = at.Add(2 * time.Hour)
	results, err = runner.SyncTags(context.Background(), subjectsync.Filter{SpaceID: "crypto", TagID: "okx_spot"})
	require.NoError(t, err)
	require.Equal(t, subjectsync.StatusSuccess, results[0].Status)
	require.Equal(t, []string{"AUCTION-USDT", "BOTH-USDT", "BTC-USDT", "EXACT-USDT", "UPCOMING-USDT"}, store.applied["okx_spot"], "contTdSwTime 到点后加入")
}

// 分类：instCategory 3～6 记细分类并都记 non_crypto（以后新增的类别也记 non_crypto）；现货稳定币分组（11、17）记 stablecoin；
// 只看采集范围内的产品，现货与永续的分类取并集。
func TestProductCategories(t *testing.T) {
	spot := []instrument{
		spotItem("BTC-USDT", "BTC", "USDT", "live", "1", "12"),
		spotItem("XAAPL-USDT", "XAAPL", "USDT", "live", "3", "12"),
		spotItem("PAXG-USDT", "PAXG", "USDT", "live", "4", "12"),
		spotItem("USDC-USDT", "USDC", "USDT", "live", "1", "11"),
		spotItem("RLUSD-USDT", "RLUSD", "USDT", "live", "1", "17"),
		spotItem("USD1-USDT", "USD1", "USDT", "live", "1", "12"),
		spotItem("FUT-USDT", "FUT", "USDT", "live", "9", "12"),
		spotItem("EMPTY-USDT", "EMPTY", "USDT", "live", "", "12"),
		spotItem("XTSLA-USDC", "XTSLA", "USDC", "live", "3", "12"),
		spotItem("USDT-USD", "USDT", "USD", "live", "1", "17"),
	}
	swap := []instrument{
		swapItem("XAU-USDT-SWAP", "XAU", "USDT", "linear", "normal", "live", "4"),
		swapItem("EURUSD-USDT-SWAP", "EURUSD", "USDT", "linear", "normal", "live", "5"),
		swapItem("USDC-USDT-SWAP", "USDC", "USDT", "linear", "normal", "live", "1"),
		swapItem("XAAPL-USDT-SWAP", "XAAPL", "USDT", "linear", "normal", "live", "3"),
	}
	swap[2].GroupID = "11"
	categories, err := (&ProductCategories{Client: &fakeOKX{handle: instrumentsHandler(spot, swap)}, Domain: defaultDomain}).BaseCategories(context.Background())
	require.NoError(t, err)
	require.Equal(t, map[string][]string{
		"XAAPL":  {"stocks", "non_crypto"},
		"PAXG":   {"commodities", "non_crypto"},
		"USDC":   {"stablecoin"},
		"RLUSD":  {"stablecoin"},
		"FUT":    {"non_crypto"},
		"XAU":    {"commodities", "non_crypto"},
		"EURUSD": {"forex", "non_crypto"},
	}, categories, "BTC、空类别、普通费率组的稳定币（USD1）没有分类；USDC 计价、USD 计价的现货不在范围；永续不看稳定币分组")

	failing := &fakeOKX{handle: func(path string, query url.Values) okxReply {
		if query.Get("instType") == "SWAP" {
			return okxReply{Code: "50001", Msg: "busy"}
		}
		return okxReply{Data: spot}
	}}
	_, err = (&ProductCategories{Client: failing, Domain: defaultDomain}).BaseCategories(context.Background())
	require.ErrorIs(t, err, marketdata.ErrRemoteBusy, "任一列表读不到就整轮失败")
}
