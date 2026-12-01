package test

import (
	"context"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	accountapp "github.com/mooyang-code/moox/modules/trade/internal/application/account"
	equityapp "github.com/mooyang-code/moox/modules/trade/internal/application/equity"
	logicalapp "github.com/mooyang-code/moox/modules/trade/internal/application/logicalaccount"
	targetapp "github.com/mooyang-code/moox/modules/trade/internal/application/target"
	"github.com/mooyang-code/moox/modules/trade/internal/eventconsumer"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/stockfeed"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/usstock"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	paperexec "github.com/mooyang-code/moox/modules/trade/internal/execution/paper"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/rpc"
	tradepb "github.com/mooyang-code/moox/modules/trade/proto/tradegen"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/jetstream"
	"github.com/mooyang-code/moox/packages/spacecontext"
	"github.com/mooyang-code/moox/packages/stockquote"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// usTargetDelivery 编码一份策略发给组合 logicalID 的权重目标（生产里由 Strategy 经 EventBus 发来），weights 是“标的 ID → 权重”。
func usTargetDelivery(t *testing.T, now time.Time, logicalID, targetID string, sequence int64, weights map[string]string) *jetstream.Delivery {
	t.Helper()
	registry, err := events.DefaultRegistry()
	require.NoError(t, err)
	bar := now.Add(time.Duration(sequence-10) * time.Millisecond)
	ids := make([]string, 0, len(weights))
	for id := range weights {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	targets := make([]*eventpb.InstrumentWeightTarget, 0, len(ids))
	for _, id := range ids {
		targets = append(targets, &eventpb.InstrumentWeightTarget{InstrumentId: id, MarketType: "equity", TargetWeight: weights[id]})
	}
	encoded, err := registry.Encode(
		events.LogicalAccountTargetWeightRequested,
		&eventpb.LogicalAccountTargetWeightRequested{
			TargetId: targetID, InstanceId: "dual_ma_us_5m", SessionId: "session-us", SessionStartedAt: 1_000, StrategyId: "default_dual_ma_us_5m",
			LogicalAccountId: logicalID,
			Targets:          targets,
			BarEndTime:       bar.UnixMilli(), ValidUntil: bar.Add(time.Hour).UnixMilli(),
		},
		events.PublishOptions{EventID: targetID, OccurredAt: now, SpaceID: testSpace, SubjectID: logicalID},
	)
	require.NoError(t, err)
	raw, err := proto.Marshal(encoded.Message)
	require.NoError(t, err)
	return &jetstream.Delivery{RawData: raw, Subject: encoded.Subject, RawMessageID: targetID, ContentType: events.ContentType}
}

// 美股模拟盘从头到尾：建账户（场所 USSTOCK、按 USD 结算）→ 策略的权重目标 → 换算成整股数量（买不起一股的不买）→ 模拟订单
// → 按现价成交（腾讯没有盘口）→ 美股费用（佣金最低 1 美元、卖出加 SEC 费）→ 持仓 → 流水；当日买入当日可卖（T+0）；
// 时段外的目标留到开盘；不在标的表里的标的拒绝并写明原因。
func TestUSPaperTargetToOrderFillPositionLedger(t *testing.T) {
	ctx := spacecontext.WithSpaceID(context.Background(), testSpace)
	now := time.Now().UTC()
	clock := func() time.Time { return now }

	// 行情与标的：腾讯快照的替身，买一卖一为空（腾讯美股没有盘口），行情时间落后 13 秒（按取价时刻算，不判过期）。
	// NVR 一股 7000 多美元，10 万美元的 5% 买不起一股；ODD 腾讯不认识，不进标的表。
	quotes := func(_ context.Context, ids []string) (map[string]stockquote.Quote, error) {
		all := map[string]stockquote.Quote{
			"AAPL.XNAS": {InstrumentID: "AAPL.XNAS", Last: "354.67", PrevClose: "358.54", Time: now.Add(-13 * time.Second)},
			"NVR.XNYS":  {InstrumentID: "NVR.XNYS", Last: "7012.50", PrevClose: "7100.00", Time: now.Add(-13 * time.Second)},
		}
		result := map[string]stockquote.Quote{}
		for _, id := range ids {
			if quote, ok := all[id]; ok {
				result[id] = quote
			}
		}
		return result, nil
	}
	market := usstock.NewMarketFrom(quotes,
		func(context.Context, []string) (map[string]string, error) {
			return map[string]string{"AAPL": "AAPL.OQ", "NVR": "NVR.N"}, nil
		},
		func(context.Context) ([]string, error) { return []string{"AAPL", "NVR", "ODD"}, nil }, nil)
	market.Now = clock
	require.NoError(t, market.RefreshList(ctx))

	// 场所登记：与 bootstrap 的美股一项相同，只是交易时段换成可控的开关。
	var open atomic.Bool
	registry := execution.NewRegistry()
	registry.Register(execution.ExchangeDescriptor{
		Exchange:         exchange.ExchangeUSStock,
		OrderTypes:       []exchange.OrderType{exchange.OrderTypeLimit},
		FillPolicies:     []exchange.FillPolicy{exchange.FillPolicyGTC, exchange.FillPolicyIOC},
		Markets:          []exchange.MarketType{exchange.MarketTypeEquity},
		SettlementAssets: []string{usstock.SettlementAsset},
		LiveUnavailable:  "美股只支持模拟盘，没有实盘下单通道",
		Session:          fakeSession{open: &open},
		SessionHours:     usstock.SessionHours,
		InstrumentScope:  usstock.InstrumentScope,
	}, func(exchange.AccountConfig) (execution.PublicMarketData, error) {
		return stockfeed.NewAdapter(market), nil
	}, nil)

	path := filepathForTest(t)
	db, err := store.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	// 建账户：美股只开股票、按 USD 结算；结算资产不对在建账户时就拒绝。
	logicalSrv := &rpc.LogicalAccountServer{Store: db, LogicalAccounts: &logicalapp.Service{Store: db}}
	console := &rpc.ConsoleServer{
		Store:                db,
		AccountServer:        &rpc.AccountServer{Store: db, Accounts: &accountapp.Service{Store: db, Exchanges: registry}},
		LogicalAccountServer: logicalSrv,
	}
	request := &tradepb.CreateTradingAccountReq{
		Name: "美股模拟", Exchange: "usstock",
		Markets: []string{"equity"}, SettlementAsset: "USDT",
		Paper: &tradepb.PaperConfig{InitialBalance: "100000", MakerFeeRate: "0.0001", TakerFeeRate: "0.0001", SlippageBps: "0"},
	}
	rejected, err := console.CreateTradingAccount(ctx, request)
	require.NoError(t, err)
	require.NotEqual(t, tradepb.ErrorCode_SUCCESS, rejected.GetRetInfo().GetCode())
	require.Contains(t, rejected.GetRetInfo().GetMsg(), "结算资产只能是 USD")
	request.SettlementAsset = "USD"
	created, err := console.CreateTradingAccount(ctx, request)
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, created.GetRetInfo().GetCode(), created.GetRetInfo())
	require.Equal(t, "usstock", created.GetAccount().GetExchange())
	accountID := created.GetAccount().GetTradingAccountId()
	createdLogical, err := console.CreateLogicalAccount(ctx, &tradepb.CreateLogicalAccountReq{
		Name: "美股模拟组合", Environment: tradepb.AccountEnvironment_ACCOUNT_ENVIRONMENT_PAPER,
		SettlementAsset: "USD", ControlMode: tradepb.ControlMode_CONTROL_MODE_STRATEGY,
	})
	require.NoError(t, err)
	require.Equal(t, tradepb.ErrorCode_SUCCESS, createdLogical.GetRetInfo().GetCode(), createdLogical.GetRetInfo())
	logicalID := createdLogical.GetLogicalAccount().GetLogicalAccountId()
	require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
		return tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{
			SpaceID: testSpace, LogicalAccountID: logicalID, TradingAccountID: accountID, Enabled: true, Priority: 1,
		})
	}))

	// 标的入库（生产里由会话启动时写入）。
	instruments, err := market.LoadInstruments(ctx)
	require.NoError(t, err)
	require.Len(t, instruments, 2, "ODD 对不上交易所，不收录")
	require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
		for _, instrument := range instruments {
			if err := tx.UpsertInstrument(store.InstrumentRecord{
				Exchange: string(instrument.Exchange), Environment: "PRODUCTION", MarketType: string(instrument.MarketType),
				ExchangeSymbol: instrument.ExchangeSymbol, InstrumentID: instrument.InstrumentID,
				BaseAsset: instrument.BaseAsset, QuoteAsset: instrument.QuoteAsset, SettlementAsset: instrument.SettlementAsset,
				ContractValue: "0", ExchangeQuantityStep: instrument.ExchangeQuantityStep.String(),
				MinExchangeQuantity: instrument.MinExchangeQuantity.String(), PriceTick: instrument.PriceTick.String(),
				MinNotional: "0", MaxBuyPriceRatio: "0", MinSellPriceRatio: "0", Status: instrument.Status, ExchangeUpdatedAt: now.UnixMilli(),
			}); err != nil {
				return err
			}
		}
		return nil
	}))

	accountRecord, err := db.GetTradingAccount(ctx, testSpace, accountID)
	require.NoError(t, err)
	adapter := &paperexec.Adapter{Store: db, Account: accountRecord, MarketData: stockfeed.NewAdapter(market), Exchanges: registry, Now: clock}
	_, err = adapter.LoadInstruments(ctx)
	require.NoError(t, err)
	f := buildFixture(db, path, newFakeExchange(exchange.MarketTypeEquity), adapter)
	f.orders.Now, f.orders.Validator.Now = clock, clock
	f.orders.Validator.Quotes = adapterSource{adapter: adapter}
	f.reducer.Now = clock
	f.sync.Now = func() time.Time { return now.Add(time.Second) }
	syncAccount := func() store.TradingAccountRecord {
		_, err := f.sync.SyncAccount(ctx, accountID)
		require.NoError(t, err)
		account, err := db.GetTradingAccountByID(ctx, accountID)
		require.NoError(t, err)
		return account
	}
	syncAccount()
	require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
		return tx.ResumeLogicalAccount(testSpace, logicalID)
	}))

	prices := targetapp.ExchangePriceSource{Adapters: adapterSource{adapter: adapter}, Exchanges: registry, Now: clock}
	equity := &equityapp.Service{Store: db, Adapters: adapterSource{adapter: adapter}, Exchanges: registry, Now: clock, SourceMaxAge: time.Minute}
	require.NoError(t, equity.SampleAccount(ctx, accountID))
	options := eventconsumer.TargetOptions{Store: db, Now: clock, Exchanges: registry,
		WeightResolver: &targetapp.WeightResolver{Store: db, Prices: prices, Equity: equity, Exchanges: registry, Now: clock}}
	executor := &targetapp.Executor{Store: db, Orders: f.orders, Prices: prices, Exchanges: registry, Now: clock}
	converge := func() store.LogicalAccountTargetRecord {
		_, err := executor.Converge(ctx, testSpace, logicalID)
		require.NoError(t, err)
		current, err := db.GetLogicalAccountTarget(ctx, testSpace, logicalID)
		require.NoError(t, err)
		return current
	}
	match := func() {
		matcher := &paperexec.Matcher{
			Store: db, Reducer: f.reducer, Exchanges: registry, Now: clock,
			Refresh: func(ctx context.Context, id string) error {
				_, err := f.sync.SyncAccount(ctx, id)
				return err
			},
			DecideContext: (&paperexec.Decider{Store: db, Adapters: adapterSource{adapter: adapter}, Exchanges: registry, Now: clock}).Decide,
		}
		require.NoError(t, matcher.Scan(ctx))
	}
	orders := func() []store.OrderRecord {
		records, _, err := db.ListOrders(ctx, testSpace, store.OrderQuery{TradingAccountID: accountID, Limit: 10})
		require.NoError(t, err)
		return records
	}
	balance := func(account store.TradingAccountRecord, asset string) store.AssetBalance {
		for _, item := range account.Snapshot.Balances {
			if item.Asset == asset {
				return item
			}
		}
		return store.AssetBalance{Asset: asset, Available: "0", Total: "0"}
	}

	// 不在标的表里的标的：目标被拒，原因写明标的范围。
	unknown := eventconsumer.HandleTarget(ctx, usTargetDelivery(t, now, logicalID, "target-unknown", 1, map[string]string{"ODD.XNAS": "0.1"}), options)
	require.NotEqual(t, jetstream.ACK, unknown.Decision)
	require.ErrorContains(t, unknown.Err, "没有启用的成员支持标的 ODD.XNAS")
	require.ErrorContains(t, unknown.Err, "美股模拟盘只收录标普 500 成分")

	// 策略目标：AAPL 占权益 10%、NVR 占 5%。权益 10 万美元：AAPL 现价 354.67 → 28.19 股，向下取整到 28 股；
	// NVR 5000 美元买不起一股（7012.5），不下单。
	accepted := eventconsumer.HandleTarget(ctx, usTargetDelivery(t, now, logicalID, "target-buy", 2, map[string]string{"AAPL.XNAS": "0.1", "NVR.XNYS": "0.05"}), options)
	require.Equal(t, jetstream.ACK, accepted.Decision, accepted.Err)

	// 时段外：目标保持等待，不下单；开盘后再下。
	current := converge()
	require.Equal(t, targetapp.StatusPending, current.Status)
	require.Equal(t, execution.ReasonOutOfSession, current.LastError)
	require.Empty(t, orders())

	open.Store(true)
	converge()
	placed := orders()
	require.Len(t, placed, 1, "NVR 买不起一股，只下 AAPL")
	buy := placed[0]
	require.Equal(t, "usstock", buy.Exchange)
	require.Equal(t, "equity", buy.MarketType)
	require.Equal(t, "AAPL.XNAS", buy.ExchangeSymbol)
	require.Equal(t, "BUY", buy.Side)
	require.Equal(t, "28", buy.Quantity)
	require.Equal(t, "LIMIT", buy.OrderType)
	require.Equal(t, "IOC", buy.TimeInForce)
	require.NotNil(t, buy.LimitPrice)
	limit := decimal(*buy.LimitPrice)
	require.True(t, limit.Cmp(decimal("354.67")) >= 0)
	require.True(t, limit.Div(decimal("0.01")).IsInteger(), "限价 %s 要落在 0.01 上", limit)

	// 成交：没有盘口，按现价 354.67 成交 28 股，成交额 9930.76；佣金 0.993076 按最低 1 美元，买入不收 SEC 费。
	match()
	buy = orders()[0]
	require.Equal(t, "FILLED", buy.State)
	require.Equal(t, "28", buy.FilledQuantity)
	fills, _, err := db.ListFills(ctx, testSpace, store.FillQuery{TradingAccountID: accountID, Limit: 10})
	require.NoError(t, err)
	require.Len(t, fills, 1)
	require.Equal(t, "354.67", decimal(fills[0].Price).String())
	require.Equal(t, "1", decimal(fills[0].Fee).String())
	require.Equal(t, "USD", fills[0].FeeAsset)

	// 持仓与现金：28 股当日就可卖（T+0）；现金 = 100000 − 9930.76 − 1。NVR 不足一股视为已满足，目标收敛。
	account := syncAccount()
	holding := balance(account, "AAPL.XNAS")
	require.Equal(t, "28", decimal(holding.Total).String())
	require.Equal(t, "28", decimal(holding.Available).String(), "美股 T+0：当日买入可卖")
	require.Equal(t, "90068.24", decimal(balance(account, "USD").Total).String())
	current = converge()
	require.Equal(t, targetapp.StatusConverged, current.Status, "不足一股的差额视为已满足")
	require.Len(t, orders(), 1)

	// 当日卖出：目标权重 0，同一天直接卖出 28 股，不顺延。
	sold := eventconsumer.HandleTarget(ctx, usTargetDelivery(t, now, logicalID, "target-sell", 3, map[string]string{"AAPL.XNAS": "0", "NVR.XNYS": "0"}), options)
	require.Equal(t, jetstream.ACK, sold.Decision, sold.Err)
	current = converge()
	require.Empty(t, current.BlockedTargets, "T+0 没有“当日买入，次日可卖”的顺延")
	placed = orders()
	require.Len(t, placed, 2)
	var sell store.OrderRecord
	for _, order := range placed {
		if order.Side == "SELL" {
			sell = order
		}
	}
	require.Equal(t, "28", sell.Quantity)
	match()
	account = syncAccount()
	require.True(t, decimal(balance(account, "AAPL.XNAS").Total).IsZero())
	// 卖出按现价 354.67 成交：成交额 9930.76，费用 = 最低佣金 1 + SEC 费 0.20457… 向上取整到 0.21 = 1.21。
	require.Equal(t, "99997.79", decimal(balance(account, "USD").Total).String())

	// 流水：两笔成交各一条手续费，币种 USD。
	page, err := adapter.ListLedger(ctx, exchange.LedgerQuery{Start: now.Add(-time.Hour), End: now.Add(time.Hour), Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Entries, 2)
	fees := map[string]bool{}
	for _, entry := range page.Entries {
		require.Equal(t, exchange.LedgerFee, entry.Type)
		require.Equal(t, "USD", entry.Asset)
		require.Equal(t, exchange.MarketTypeEquity, entry.Market)
		require.Equal(t, "AAPL.XNAS", entry.ExchangeSymbol)
		fees[entry.Amount.String()] = true
	}
	require.Equal(t, map[string]bool{"-1": true, "-1.21": true}, fees)
}
