package test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	accountapp "github.com/mooyang-code/moox/modules/trade/internal/application/account"
	"github.com/mooyang-code/moox/modules/trade/internal/application/accountsync"
	equityapp "github.com/mooyang-code/moox/modules/trade/internal/application/equity"
	"github.com/mooyang-code/moox/modules/trade/internal/application/fillreduce"
	orderapp "github.com/mooyang-code/moox/modules/trade/internal/application/order"
	targetapp "github.com/mooyang-code/moox/modules/trade/internal/application/target"
	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/eventconsumer"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/hkex"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/stockfeed"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange/usstock"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	paperexec "github.com/mooyang-code/moox/modules/trade/internal/execution/paper"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/modules/trade/internal/wiring"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/mooyang-code/moox/packages/jetstream"
	"github.com/mooyang-code/moox/packages/spacecontext"
	"github.com/mooyang-code/moox/packages/stockquote"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// 股票模拟盘的随机测试：A 股（T+1、涨跌停、停牌、整手）、港股（每手股数、价位表）、美股，按真实交易时段逐日推进。

type stockState struct {
	price, prev float64
	lot, min    int64
	halted      bool
	limit       int // 1 涨停、-1 跌停
}

func TestRandomStockPaper(t *testing.T) {
	seeds, from := 30, 0
	if v := os.Getenv("MOOX_RANDOM_SEEDS"); v != "" {
		seeds, _ = strconv.Atoi(v)
	}
	if v := os.Getenv("MOOX_RANDOM_FROM"); v != "" {
		from, _ = strconv.Atoi(v)
	}
	stats, problems := map[string]int{}, map[string]int{}
	report := func(kind string, seed int, at time.Time, format string, args ...any) {
		problems[kind]++
		if problems[kind] <= 3 {
			t.Errorf("【"+kind+"】seed=%d %s "+format, append([]any{seed, at.Format("01-02 15:04:05")}, args...)...)
		}
	}
	for seed := from; seed < from+seeds; seed++ {
		r := rand.New(rand.NewSource(int64(seed)))
		ctx := spacecontext.WithSpaceID(context.Background(), testSpace)
		venue := []exchange.Exchange{exchange.ExchangeAShare, exchange.ExchangeHKEX, exchange.ExchangeUSStock}[seed%3]
		zone, currency, capital, taker := "Asia/Shanghai", "CNY", "1000000", "0.00025"
		ids := []string{"600519.XSHG", "000001.XSHE", "300750.XSHE", "688981.XSHG", "601318.XSHG", "920001.XBSE"}
		if venue == exchange.ExchangeHKEX {
			zone, currency, taker = "Asia/Hong_Kong", "HKD", "0.0003"
			ids = []string{"00700.XHKG", "00005.XHKG", "09988.XHKG", "01810.XHKG", "02318.XHKG"}
		} else if venue == exchange.ExchangeUSStock {
			zone, currency, capital, taker = "America/New_York", "USD", "100000", "0.0001"
			ids = []string{"AAPL.XNAS", "MSFT.XNAS", "JPM.XNYS", "XOM.XNYS", "KO.XNYS"}
		}
		loc, err := time.LoadLocation(zone)
		require.NoError(t, err)
		day := time.Date(2027, 1, 4, 0, 0, 0, 0, loc)
		now := day.Add(10 * time.Hour)
		clock := func() time.Time { return now.UTC() }
		states := map[string]*stockState{}
		tickOf := func(p float64) float64 {
			if venue == exchange.ExchangeHKEX {
				v, _ := strconv.ParseFloat(exchange.HKPriceTick(shared.MustDecimal(strconv.FormatFloat(p, 'f', 3, 64))).String(), 64)
				return v
			}
			return 0.01
		}
		round := func(p float64) float64 { tick := tickOf(p); return math.Round(p/tick) * tick }
		for _, id := range ids {
			s := &stockState{lot: 100, min: 100, price: math.Pow(10, 0.6+r.Float64()*1.8)}
			if strings.HasPrefix(id, "688") {
				s.lot, s.min = 1, 200
			} else if strings.HasPrefix(id, "920") {
				s.lot, s.min = 1, 100
			}
			if venue == exchange.ExchangeHKEX {
				s.lot = []int64{100, 200, 400, 500}[r.Intn(4)]
				s.min = s.lot
			}
			if venue == exchange.ExchangeUSStock {
				s.lot, s.min, s.price = 1, 1, 30+r.Float64()*400
			}
			s.price = round(s.price)
			s.prev = s.price
			states[id] = s
		}
		f2 := func(v float64) string { return strconv.FormatFloat(v, 'f', 3, 64) }
		quotes := func(_ context.Context, want []string) (map[string]stockquote.Quote, error) {
			out := map[string]stockquote.Quote{}
			for _, id := range want {
				s, ok := states[id]
				if !ok {
					continue
				}
				q := stockquote.Quote{InstrumentID: id, Last: f2(s.price), PrevClose: f2(s.prev), Time: now.UTC(), LotSize: s.lot, Halted: s.halted}
				tick := tickOf(s.price)
				q.Bid, q.Ask = f2(s.price-tick), f2(s.price)
				if venue == exchange.ExchangeAShare {
					q.LimitUp, q.LimitDown = f2(math.Round(s.prev*1.1*100)/100), f2(math.Round(s.prev*0.9*100)/100)
					if s.limit > 0 {
						q.Last, q.Bid, q.Ask = q.LimitUp, q.LimitUp, ""
					} else if s.limit < 0 {
						q.Last, q.Ask, q.Bid = q.LimitDown, q.LimitDown, ""
					}
				}
				out[id] = q
			}
			return out, nil
		}
		members := func(context.Context) ([]string, error) { return ids, nil }
		ashareMarket := &stockfeed.Market{Exchange: exchange.ExchangeAShare, Label: "A 股", Quotes: quotes, Now: clock}
		ashareMarket.List = func(ctx context.Context) ([]exchange.Instrument, error) {
			return stockfeed.MemberInstruments(ctx, members, nil, func(id string) (exchange.Instrument, error) {
				s := states[id]
				return exchange.Instrument{Exchange: exchange.ExchangeAShare, MarketType: exchange.MarketTypeEquity, ExchangeSymbol: id, InstrumentID: id, BaseAsset: id, QuoteAsset: "CNY", SettlementAsset: "CNY",
					ExchangeQuantityStep: shared.MustDecimal(fmt.Sprint(s.lot)), MinExchangeQuantity: shared.MustDecimal(fmt.Sprint(s.min)), PriceTick: shared.MustDecimal("0.01"), MinNotional: shared.Zero(),
					MaxBuyPriceRatio: shared.MustDecimal("1.02"), MinSellPriceRatio: shared.MustDecimal("0.98"), Status: "TRADING", ExchangeUpdatedAt: now.UTC()}, nil
			})
		}
		hkMarket, usMarket := hkex.NewMarketFrom(quotes, members, nil), usstock.NewMarketFrom(quotes, members, nil)
		hkMarket.Now, usMarket.Now = clock, clock
		markets := wiring.StockMarkets{AShare: ashareMarket, HKEX: hkMarket, USStock: usMarket}
		market := map[exchange.Exchange]*stockfeed.Market{exchange.ExchangeAShare: ashareMarket, exchange.ExchangeHKEX: hkMarket, exchange.ExchangeUSStock: usMarket}[venue]
		registry := execution.NewRegistry()
		require.NoError(t, wiring.RegisterBuiltins(registry, markets))
		require.NoError(t, market.RefreshList(ctx))
		db, err := store.Open(filepath.Join(t.TempDir(), "trade.db"))
		require.NoError(t, err)
		accounts := &accountapp.Service{Store: db, Exchanges: registry, SessionState: readySession(true)}
		created, err := accounts.CreatePaperAccount(ctx, accountapp.CreatePaperCommand{SpaceID: testSpace, AccountName: "股票", Exchange: venue, Markets: []exchange.MarketType{exchange.MarketTypeEquity}, SettlementAsset: currency,
			InitialBalance: shared.MustDecimal(capital), MakerFeeRate: shared.MustDecimal(taker), TakerFeeRate: shared.MustDecimal(taker), SlippageBPS: shared.MustDecimal([]string{"0", "5"}[r.Intn(2)])})
		require.NoError(t, err)
		accountID := created.TradingAccountID
		instruments, err := market.LoadInstruments(ctx)
		require.NoError(t, err)
		settings := map[string]any{}
		if r.Intn(3) == 0 {
			settings["resting_ratio"] = "0.3"
		}
		settingsJSON, _ := json.Marshal(settings)
		require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
			for _, i := range instruments {
				if err := tx.UpsertInstrument(store.InstrumentRecord{Exchange: string(i.Exchange), Environment: "PRODUCTION", MarketType: string(i.MarketType), ExchangeSymbol: i.ExchangeSymbol, InstrumentID: i.InstrumentID,
					BaseAsset: i.BaseAsset, QuoteAsset: i.QuoteAsset, SettlementAsset: i.SettlementAsset, ContractValue: "0", ExchangeQuantityStep: i.ExchangeQuantityStep.String(), MinExchangeQuantity: i.MinExchangeQuantity.String(),
					PriceTick: i.PriceTick.String(), MinNotional: "0", MaxBuyPriceRatio: i.MaxBuyPriceRatio.String(), MinSellPriceRatio: i.MinSellPriceRatio.String(), Status: i.Status, ExchangeUpdatedAt: now.UnixMilli()}); err != nil {
					return err
				}
			}
			if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{SpaceID: testSpace, LogicalAccountID: "stock", Name: "股票组合", Environment: "PAPER", SettlementAsset: currency, OrderSettingsJSON: string(settingsJSON), PauseReason: "configure"}); err != nil {
				return err
			}
			if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{SpaceID: testSpace, LogicalAccountID: "stock", TradingAccountID: accountID, Enabled: true, Priority: 1}); err != nil {
				return err
			}
			return tx.ResumeLogicalAccount(testSpace, "stock")
		}))
		require.NoError(t, db.DBForTest().Exec("UPDATE t_trading_accounts SET c_ready = 1").Error)
		record, err := db.GetTradingAccountByID(ctx, accountID)
		require.NoError(t, err)
		adapter := &paperexec.Adapter{Store: db, Account: record, MarketData: stockfeed.NewAdapter(market), Exchanges: registry, Now: clock}
		_, err = adapter.LoadInstruments(ctx)
		require.NoError(t, err)
		adapters := randomAdapters{accountID: adapter}
		reducer := &fillreduce.Reducer{Store: db, Now: clock}
		equity := &equityapp.Service{Store: db, Adapters: adapters, Exchanges: registry, Now: clock, SourceMaxAge: time.Minute}
		syncer := &accountsync.Service{Store: db, Adapters: adapters, SessionState: readySession(true), Fills: reducer, Now: clock, Equity: equity}
		orders := &orderapp.Service{Store: db, Validator: orderapp.Validator{Accounts: accounts, Instruments: instrumentSource{store: db}, Positions: positionSource{store: db}, Now: clock, Quotes: adapters,
			MaxReferenceAge: time.Minute, MaxChildNotional: shared.MustDecimal("1000000"), MaxLeverage: shared.MustDecimal("20"), FeeBufferRate: shared.MustDecimal("0.001")},
			Adapters: adapters, Syncer: syncBridge{service: syncer}, Now: clock, UnknownLookupWindow: time.Second}
		syncer.Orders = orders
		prices := targetapp.ExchangePriceSource{Adapters: adapters, Exchanges: registry, Now: clock}
		options := eventconsumer.TargetOptions{Store: db, Now: clock, Exchanges: registry, WeightResolver: &targetapp.WeightResolver{Store: db, Prices: prices, Equity: equity, Exchanges: registry, Now: clock}}
		executor := &targetapp.Executor{Store: db, Orders: orders, Prices: prices, Exchanges: registry, Now: clock, Equity: equity, PaperMinBatchInterval: 300 * time.Millisecond}
		matcher := &paperexec.Matcher{Store: db, Reducer: reducer, Exchanges: registry, Now: clock, Refresh: syncer.RefreshPaperSnapshot,
			DecideContext: (&paperexec.Decider{Store: db, Adapters: adapters, Exchanges: registry, Now: clock}).Decide}
		closer := &orderapp.SessionCloser{Store: db, Exchanges: registry, Now: clock, Sync: func(ctx context.Context, id string) error { _, err := syncer.SyncAccountFull(ctx, id); return err }}
		sync := func() {
			if _, err := syncer.SyncAccount(ctx, accountID); err != nil {
				stats["同步报错："+maskAccounts(short(err), []string{accountID})]++
			}
		}
		holdings := func() (map[string]float64, float64) {
			snapshot, err := db.GetPaperBalanceSnapshot(ctx, testSpace, accountID)
			require.NoError(t, err)
			out := map[string]float64{}
			cash := 0.0
			for asset, total := range snapshot.Totals {
				v, _ := strconv.ParseFloat(total.String(), 64)
				if asset == currency {
					cash = v
				} else {
					out[asset] = v
				}
			}
			return out, cash
		}
		describe := func() string {
			var b strings.Builder
			list, _, _ := db.ListOrders(ctx, testSpace, store.OrderQuery{TradingAccountID: accountID, Limit: 25})
			for i := len(list) - 1; i >= 0; i-- {
				o := list[i]
				limit := ""
				if o.LimitPrice != nil {
					limit = *o.LimitPrice
				}
				fmt.Fprintf(&b, "\n    %s %s %s 量=%s 成=%s 限价=%s %s %s %s 原因=%s", time.UnixMilli(o.SubmittedAt).In(loc).Format("01-02 15:04:05"), o.InstrumentID, o.Side, o.Quantity, o.FilledQuantity, limit, o.TimeInForce, o.State, o.OwnerID, o.RejectReason)
			}
			return b.String()
		}
		session, _ := registry.Descriptor(venue)
		sequence := 0
		var targets []randomTarget
		seenOrders := map[string]bool{}
		times := []time.Duration{10 * time.Hour, 11*time.Hour + 20*time.Minute, 13*time.Hour + 30*time.Minute, 14*time.Hour + 50*time.Minute}
		if venue == exchange.ExchangeUSStock {
			times = []time.Duration{10 * time.Hour, 12 * time.Hour, 15*time.Hour + 55*time.Minute}
		}
		for d := 0; d < 7; d++ {
			today := day.AddDate(0, 0, d)
			now = today.Add(times[0])
			if !session.Session.InSession(now) {
				continue
			}
			for _, id := range ids {
				s := states[id]
				s.prev = s.price
				s.limit = 0
				s.halted = venue != exchange.ExchangeUSStock && r.Intn(20) == 0
			}
			startHoldings, _ := holdings()
			soldToday, boughtToday := map[string]float64{}, map[string]float64{}
			for _, at := range times {
				now = today.Add(at)
				for _, id := range ids {
					s := states[id]
					move := 1 + (r.Float64()-0.5)*0.05
					s.price = round(s.price * move)
					if venue == exchange.ExchangeAShare {
						s.price = math.Min(math.Max(s.price, math.Round(s.prev*0.9*100)/100+0.02), math.Round(s.prev*1.1*100)/100-0.02)
						s.limit = 0
						if r.Intn(15) == 0 {
							s.limit = []int{1, -1}[r.Intn(2)]
						}
					}
				}
				now = now.Add(3 * time.Second) // 越过 2 秒行情缓存
				sync()
				if len(targets) == 0 || r.Intn(3) > 0 {
					sequence++
					targets = nil
					left := 0.95
					if r.Intn(7) > 0 {
						for _, id := range ids {
							if r.Intn(3) == 0 {
								continue
							}
							w := math.Min(left, math.Round(r.Float64()*35)/100)
							left -= w
							targets = append(targets, randomTarget{id, "equity", w})
						}
					}
					result := eventconsumer.HandleTarget(ctx, stockDelivery(t, now.UTC(), fmt.Sprintf("s-%d-%d", seed, sequence), targets), options)
					if result.Decision != jetstream.ACK {
						stats["目标没被接受："+short(result.Err)]++
						targets = nil
						continue
					}
					stats["目标"]++
				}
				status := ""
				for i := 0; i < 60; i++ {
					result, err := executor.Converge(ctx, testSpace, "stock")
					if err != nil {
						stats["收敛返回错误："+maskAccounts(short(err), []string{accountID})]++
					}
					status = result.Status
					if err := matcher.Scan(ctx); err != nil {
						stats["撮合报错："+short(err)]++
					}
					now = now.Add(3 * time.Second)
					if status == targetapp.StatusConverged || status == targetapp.StatusBlocked || status == targetapp.StatusExpired {
						break
					}
				}
				stats["状态 "+status]++
				held, cash := holdings()
				if cash < -1e-6 {
					report("现金为负", seed, now, "%s 现金 %.4f%s", venue, cash, describe())
				}
				// 逐笔成交：当天买卖累计、T+1、价位、整手。
				var fills []store.FillRecord
				for offset := 0; ; offset += 500 {
					page, _, err := db.ListFills(ctx, testSpace, store.FillQuery{TradingAccountID: accountID, Limit: 500, Offset: offset})
					require.NoError(t, err)
					fills = append(fills, page...)
					if len(page) < 500 {
						break
					}
				}
				for id := range states {
					soldToday[id], boughtToday[id] = 0, 0
				}
				total := map[string]float64{}
				for _, fill := range fills {
					q, _ := strconv.ParseFloat(fill.Quantity, 64)
					traded := time.UnixMilli(fill.TradedAt).In(loc)
					if !session.Session.InSession(traded) {
						report("时段外成交", seed, traded, "%s %s", venue, fill.InstrumentID)
					}
					sameDay := traded.Year() == today.Year() && traded.YearDay() == today.YearDay()
					if fill.Side == "SELL" {
						total[fill.InstrumentID] -= q
						if sameDay {
							soldToday[fill.InstrumentID] += q
						}
					} else {
						total[fill.InstrumentID] += q
						if sameDay {
							boughtToday[fill.InstrumentID] += q
						}
					}
				}
				for id, s := range states {
					if math.Abs(total[id]-held[id]) > 1e-9 {
						report("持仓与成交累计不一致", seed, now, "%s 库 %v 重算 %v", id, held[id], total[id])
					}
					if held[id] < 0 {
						report("持仓为负", seed, now, "%s %v%s", id, held[id], describe())
					}
					if venue == exchange.ExchangeAShare && soldToday[id] > startHoldings[id]+1e-9 {
						report("违反 T+1", seed, now, "%s 今日卖出 %v，昨日持仓 %v%s", id, soldToday[id], startHoldings[id], describe())
					}
					_ = s
				}
				list, _, err := db.ListOrders(ctx, testSpace, store.OrderQuery{TradingAccountID: accountID, Limit: 1000})
				require.NoError(t, err)
				active := 0
				for _, o := range list {
					if !orderdomain.State(o.State).Terminal() {
						active++
					} else if !decimal(o.RemainingReservedQuantity).IsZero() {
						report("已结束订单还有冻结", seed, now, "%s %s", o.State, o.RemainingReservedQuantity)
					}
					if seenOrders[o.OrderID] || o.SubmittedAt == 0 {
						continue
					}
					seenOrders[o.OrderID] = true
					s := states[o.InstrumentID]
					q, _ := strconv.ParseInt(strings.Split(o.Quantity, ".")[0], 10, 64)
					if o.Side == "BUY" && (q < s.min || (q-s.min)%s.lot != 0) {
						report("买单不是整手", seed, now, "%s 量=%s 每手 %d 最少 %d", o.InstrumentID, o.Quantity, s.lot, s.min)
					}
					if o.LimitPrice != nil {
						p, _ := strconv.ParseFloat(*o.LimitPrice, 64)
						if tick := tickOf(p); math.Abs(p/tick-math.Round(p/tick)) > 1e-6 {
							report("限价不在价位上", seed, now, "%s %s 价位 %v", o.InstrumentID, *o.LimitPrice, tick)
						}
						if venue == exchange.ExchangeAShare && (p > math.Round(s.prev*1.1*100)/100+1e-9 || p < math.Round(s.prev*0.9*100)/100-1e-9) {
							report("限价超出涨跌停", seed, now, "%s %s 昨收 %v", o.InstrumentID, *o.LimitPrice, s.prev)
						}
					}
				}
				value := cash
				for id, q := range held {
					value += q * states[id].price
				}
				row, err := db.GetLogicalAccountTarget(ctx, testSpace, "stock")
				if err != nil {
					continue // 还没有接受过目标
				}
				if status == targetapp.StatusConverged && active == 0 && len(row.BlockedTargets) == 0 {
					want := map[string]float64{}
					for _, target := range targets {
						want[target.coin] = target.weight
					}
					for id, s := range states {
						deviation := math.Abs(held[id]*states[id].price - want[id]*value)
						allow := 0.08*want[id]*value + 0.02*value + float64(s.lot+s.min)*s.price*1.02
						if deviation > allow && !s.halted && s.limit == 0 {
							report("已收敛但偏离目标", seed, now, "%s 目标 %.3f 实际 %.3f 权益 %.0f 每手 %d 价 %v 今日买 %v%s", id, want[id], held[id]*s.price/value, value, s.lot, s.price, boughtToday[id], describe())
						}
					}
				}
				if status == targetapp.StatusBlocked {
					raw, _ := json.Marshal(row.BlockedTargets)
					codes := []string{}
					for _, b := range row.BlockedTargets {
						codes = append(codes, b.ReasonCode)
					}
					sort.Strings(codes)
					stats["阻塞原因 "+strings.Join(codes, ",")]++
					if !strings.Contains(strings.Join(codes, ","), "MARKET_DEFERRED") {
						stats["没有顺延却阻塞 "+string(venue)]++
						if os.Getenv("MOOX_RANDOM_VERBOSE") != "" {
							t.Logf("seed=%d %s %s 目标=%v 现金=%.0f 权益=%.0f 阻塞=%s 设置=%s%s", seed, venue, now.Format("01-02 15:04:05"), targets, cash, value, raw, settingsJSON, describe())
						}
					}
				}
			}
			// 收盘后：撤掉在途单，之后不应还有未结束的单。
			now = today.Add(15*time.Hour + 30*time.Minute)
			if venue != exchange.ExchangeAShare {
				now = today.Add(16*time.Hour + 40*time.Minute)
			}
			if err := closer.Run(ctx); err != nil {
				stats["收盘撤单报错："+short(err)]++
			}
			activeOrders, err := db.ListActiveOrdersForAccount(ctx, testSpace, accountID)
			require.NoError(t, err)
			for _, o := range activeOrders {
				if o.State != "PENDING" {
					report("收盘后还有在途单", seed, now, "%s %s %s", o.InstrumentID, o.State, o.TimeInForce)
				}
			}
		}
		_ = db.Close()
	}
	var lines []string
	for k, v := range stats {
		lines = append(lines, fmt.Sprintf("%6d  %s", v, k))
	}
	for k, v := range problems {
		lines = append(lines, fmt.Sprintf("%6d  !!! %s", v, k))
	}
	sort.Strings(lines)
	t.Log("\n" + strings.Join(lines, "\n"))
}

func stockDelivery(t *testing.T, now time.Time, targetID string, targets []randomTarget) *jetstream.Delivery {
	t.Helper()
	registry, err := events.DefaultRegistry()
	require.NoError(t, err)
	message := &eventpb.LogicalAccountTargetWeightRequested{TargetId: targetID, InstanceId: "random", SessionId: "session-random", SessionStartedAt: 1_000, StrategyId: "s-random",
		LogicalAccountId: "stock", BarEndTime: now.UnixMilli() - 1, ValidUntil: now.Add(48 * time.Hour).UnixMilli()}
	for _, target := range targets {
		if target.weight == 0 {
			continue
		}
		message.Targets = append(message.Targets, &eventpb.InstrumentWeightTarget{InstrumentId: target.coin, MarketType: target.market, TargetWeight: shared.MustDecimal(strconv.FormatFloat(target.weight, 'f', 4, 64)).String()})
	}
	encoded, err := registry.Encode(events.LogicalAccountTargetWeightRequested, message, events.PublishOptions{EventID: targetID, OccurredAt: now, SpaceID: testSpace, SubjectID: "stock"})
	require.NoError(t, err)
	raw, err := proto.Marshal(encoded.Message)
	require.NoError(t, err)
	return &jetstream.Delivery{RawData: raw, Subject: encoded.Subject, RawMessageID: targetID, ContentType: events.ContentType}
}
