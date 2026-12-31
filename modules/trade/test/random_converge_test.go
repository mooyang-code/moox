package test

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	paperexec "github.com/mooyang-code/moox/modules/trade/internal/execution/paper"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/events/eventpb"
	"github.com/mooyang-code/moox/packages/jetstream"
	"github.com/mooyang-code/moox/packages/spacecontext"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// 目标收敛的随机测试：随机权重目标 → 换算 → 执行器分批下单 → 模拟撮合 → 对账，检查能不能收敛、会不会来回下单、资金与持仓是否对得上。

type randomWorld struct {
	now   time.Time
	price map[string]float64
	down  map[string]bool // 币 → 本轮取不到价
}

type randomMarket struct {
	w           *randomWorld
	name        exchange.Exchange
	instruments []exchange.Instrument
	base        map[string]string
	spread      float64
}

func (m *randomMarket) LoadInstruments(context.Context) ([]exchange.Instrument, error) {
	return m.instruments, nil
}
func (m *randomMarket) GetQuote(_ context.Context, key exchange.SymbolKey) (execution.MarketQuote, error) {
	coin, ok := m.base[key.Symbol]
	if !ok {
		return execution.MarketQuote{}, &exchange.Error{Kind: exchange.ErrorRejected, Code: "-1121"}
	}
	if m.w.down[coin] {
		return execution.MarketQuote{}, errors.New("行情暂时取不到")
	}
	p := m.w.price[coin]
	tick := func(v float64) shared.Decimal { return shared.MustDecimal(strconv.FormatFloat(v, 'f', 4, 64)) }
	return execution.MarketQuote{Bid: tick(p * (1 - m.spread)), Ask: tick(p * (1 + m.spread)), Last: tick(p), SourceTime: m.w.now}, nil
}
func (m *randomMarket) GetReferencePrice(ctx context.Context, key exchange.SymbolKey) (exchange.ReferencePrice, error) {
	q, err := m.GetQuote(ctx, key)
	if err != nil {
		return exchange.ReferencePrice{}, err
	}
	return exchange.ReferencePrice{Price: q.Last, UpdatedAt: q.SourceTime}, nil
}

type randomAdapters map[string]execution.ExecutionAdapter

func (a randomAdapters) Adapter(id string) (execution.ExecutionAdapter, error) {
	if adapter, ok := a[id]; ok {
		return adapter, nil
	}
	return nil, fmt.Errorf("没有账户 %s", id)
}

type randomTarget struct {
	coin, market string
	weight       float64
}

func TestRandomTargetsConverge(t *testing.T) {
	seeds, from := 20, 0
	if v := os.Getenv("MOOX_RANDOM_SEEDS"); v != "" {
		seeds, _ = strconv.Atoi(v)
	}
	if v := os.Getenv("MOOX_RANDOM_FROM"); v != "" {
		from, _ = strconv.Atoi(v)
	}
	verbose := os.Getenv("MOOX_RANDOM_VERBOSE") != ""
	stats, problems := map[string]int{}, map[string]int{}
	report := func(kind string, seed, step int, format string, args ...any) {
		problems[kind]++
		if problems[kind] <= 4 {
			t.Errorf("【"+kind+"】seed=%d step=%d "+format, append([]any{seed, step}, args...)...)
		}
	}
	coins := []string{"AAA", "BBB", "CCC", "DDD", "EEE", "FFF"}
	for seed := from; seed < from+seeds; seed++ {
		r := rand.New(rand.NewSource(int64(seed)))
		ctx := spacecontext.WithSpaceID(context.Background(), testSpace)
		w := &randomWorld{now: time.Now().UTC(), price: map[string]float64{}, down: map[string]bool{}}
		clock := func() time.Time { return w.now }
		for _, coin := range coins {
			w.price[coin] = math.Pow(10, r.Float64()*4-0.5)
		}
		path := filepath.Join(t.TempDir(), "trade.db")
		db, err := store.Open(path)
		require.NoError(t, err)
		registry := execution.NewRegistry()
		markets := map[exchange.Exchange]*randomMarket{}
		names := []exchange.Exchange{exchange.ExchangeBinance, exchange.ExchangeOKX}
		for _, name := range names {
			m := &randomMarket{w: w, name: name, base: map[string]string{}, spread: []float64{0, 0.0002, 0.002}[r.Intn(3)]}
			for _, coin := range coins {
				digits := max(0, int(math.Ceil(math.Log10(w.price[coin])))+r.Intn(3)-1) // 数量步长约合几毛到几十块
				step := strconv.FormatFloat(math.Pow(10, -float64(digits)), 'f', digits, 64)
				for _, market := range []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap} {
					symbol := coin + "USDT"
					if name == exchange.ExchangeOKX {
						symbol = coin + "-USDT"
						if market == exchange.MarketTypeSwap {
							symbol += "-SWAP"
						}
					}
					if name == exchange.ExchangeBinance && market == exchange.MarketTypeSwap {
						symbol = coin + "USDT"
					}
					instrument := exchange.Instrument{Exchange: name, MarketType: market, ExchangeSymbol: symbol,
						InstrumentID: coin + "-USDT-" + exchange.InstrumentSuffix(market), BaseAsset: coin, QuoteAsset: "USDT", SettlementAsset: "USDT",
						ExchangeQuantityStep: shared.MustDecimal(step), MinExchangeQuantity: shared.MustDecimal(step), PriceTick: shared.MustDecimal("0.0001"),
						MinNotional: shared.MustDecimal("5"), Status: "TRADING", ExchangeUpdatedAt: w.now}
					if market == exchange.MarketTypeSwap {
						instrument.Linear, instrument.ContractValue, instrument.ContractValueAsset = true, shared.MustDecimal("1"), coin
					}
					m.instruments = append(m.instruments, instrument)
					m.base[symbol] = coin
				}
			}
			markets[name] = m
			registry.Register(execution.ExchangeDescriptor{Exchange: name, OrderTypes: []exchange.OrderType{exchange.OrderTypeMarket, exchange.OrderTypeLimit},
				FillPolicies: []exchange.FillPolicy{exchange.FillPolicyGTC, exchange.FillPolicyIOC, exchange.FillPolicyFOK},
				Markets:      []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap}},
				func(exchange.AccountConfig) (execution.PublicMarketData, error) { return markets[name], nil }, nil)
			require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
				for _, i := range m.instruments {
					if err := tx.UpsertInstrument(store.InstrumentRecord{Exchange: string(i.Exchange), Environment: "PRODUCTION", MarketType: string(i.MarketType),
						ExchangeSymbol: i.ExchangeSymbol, InstrumentID: i.InstrumentID, BaseAsset: i.BaseAsset, QuoteAsset: i.QuoteAsset, SettlementAsset: i.SettlementAsset,
						Linear: i.Linear, ContractValue: i.ContractValue.String(), ContractValueAsset: i.ContractValueAsset, ExchangeQuantityStep: i.ExchangeQuantityStep.String(),
						MinExchangeQuantity: i.MinExchangeQuantity.String(), PriceTick: i.PriceTick.String(), MinNotional: i.MinNotional.String(), MaxBuyPriceRatio: "0", MinSellPriceRatio: "0",
						Status: i.Status, ExchangeUpdatedAt: w.now.UnixMilli()}); err != nil {
						return err
					}
				}
				return nil
			}))
		}
		leverage := []string{"1", "2", "5"}[r.Intn(3)]
		accounts := &accountapp.Service{Store: db, Exchanges: registry, SessionState: readySession(true)}
		adapters := randomAdapters{}
		var ids []string
		members := 1 + r.Intn(2)
		initial := []string{"1000", "20000", "300000"}[r.Intn(3)]
		for i := 0; i < members; i++ {
			name := names[i]
			created, err := accounts.CreatePaperAccount(ctx, accountapp.CreatePaperCommand{SpaceID: testSpace, AccountName: fmt.Sprintf("a%d", i), Exchange: name,
				Markets: []exchange.MarketType{exchange.MarketTypeSpot, exchange.MarketTypeSwap}, SettlementAsset: "USDT", InitialBalance: shared.MustDecimal(initial),
				MakerFeeRate: shared.MustDecimal("0.0002"), TakerFeeRate: shared.MustDecimal([]string{"0", "0.0005", "0.001"}[r.Intn(3)]), SlippageBPS: shared.MustDecimal([]string{"0", "2", "10"}[r.Intn(3)]), Leverage: shared.MustDecimal(leverage)})
			require.NoError(t, err)
			require.NoError(t, db.DBForTest().Exec("UPDATE t_trading_accounts SET c_ready = 1 WHERE c_trading_account_id = ?", created.TradingAccountID).Error)
			record, err := db.GetTradingAccountByID(ctx, created.TradingAccountID)
			require.NoError(t, err)
			adapter := &paperexec.Adapter{Store: db, Account: record, MarketData: markets[name], Exchanges: registry, Now: clock}
			_, err = adapter.LoadInstruments(ctx)
			require.NoError(t, err)
			adapters[created.TradingAccountID] = adapter
			ids = append(ids, created.TradingAccountID)
		}
		// 各项独立随机：挂单、拆单、市价、阈值会互相影响，必须交叉。
		settings := map[string]any{}
		if r.Intn(4) == 0 {
			settings["order_mode"] = "MARKET"
		}
		if r.Intn(3) == 0 {
			settings["resting_ratio"] = []string{"0.3", "1"}[r.Intn(2)]
			if r.Intn(2) == 0 {
				settings["resting_ttl_seconds"] = 15
				switch r.Intn(3) {
				case 0:
					settings["resting_allow_open"] = true
				case 1:
					settings["resting_allow_close"] = true
				case 2:
					settings["resting_allow_open"], settings["resting_allow_close"] = true, true
				}
			}
		}
		if r.Intn(4) == 0 {
			settings["rebalance_threshold_mode"], settings["rebalance_threshold_ratio"] = "EQUITY_RATIO", "0.01"
		}
		if r.Intn(3) == 0 {
			settings["randomize_split"], settings["max_child_notional"] = r.Intn(2) == 0, map[string]string{"1000": "200", "20000": "3000", "300000": "40000"}[initial]
		}
		settingsJSON, _ := json.Marshal(settings)
		logicalID := "logical-random"
		require.NoError(t, db.Transaction(ctx, func(tx *store.Tx) error {
			if err := tx.CreateLogicalAccount(store.LogicalAccountRecord{SpaceID: testSpace, LogicalAccountID: logicalID, Name: "随机组合", Environment: "PAPER", SettlementAsset: "USDT", OrderSettingsJSON: string(settingsJSON), PauseReason: "configure"}); err != nil {
				return err
			}
			for i, id := range ids {
				if err := tx.PutLogicalAccountMember(store.LogicalAccountMemberRecord{SpaceID: testSpace, LogicalAccountID: logicalID, TradingAccountID: id, Enabled: true, Priority: i + 1}); err != nil {
					return err
				}
			}
			return tx.ResumeLogicalAccount(testSpace, logicalID)
		}))
		reducer := &fillreduce.Reducer{Store: db, Now: clock}
		equity := &equityapp.Service{Store: db, Adapters: adapters, Exchanges: registry, Now: clock, SourceMaxAge: time.Minute}
		syncer := &accountsync.Service{Store: db, Adapters: adapters, SessionState: readySession(true), Fills: reducer, Now: clock, Equity: equity}
		orders := &orderapp.Service{Store: db, Validator: orderapp.Validator{Accounts: accounts, Instruments: instrumentSource{store: db}, Positions: positionSource{store: db}, Now: clock, Quotes: adapters,
			MaxReferenceAge: time.Minute, MaxChildNotional: shared.MustDecimal("1000000"), MaxLeverage: shared.MustDecimal("20"), FeeBufferRate: shared.MustDecimal("0.001")},
			Adapters: adapters, Syncer: syncBridge{service: syncer}, Now: clock, UnknownLookupWindow: time.Second}
		syncer.Orders = orders
		prices := targetapp.ExchangePriceSource{Adapters: adapters, Exchanges: registry, Now: clock}
		options := eventconsumer.TargetOptions{Store: db, Now: clock, Exchanges: registry, WeightResolver: &targetapp.WeightResolver{Store: db, Prices: prices, Equity: equity, Exchanges: registry, Now: clock}}
		executor := &targetapp.Executor{Store: db, Orders: orders, Prices: prices, Exchanges: registry, Now: clock, Equity: equity, MinBatchInterval: time.Second, PaperMinBatchInterval: 300 * time.Millisecond}
		matcher := &paperexec.Matcher{Store: db, Reducer: reducer, Exchanges: registry, Now: clock, Refresh: syncer.RefreshPaperSnapshot,
			DecideContext: (&paperexec.Decider{Store: db, Adapters: adapters, Exchanges: registry, Now: clock}).Decide}
		for _, id := range ids {
			if _, err := syncer.SyncAccount(ctx, id); err != nil {
				t.Fatalf("seed=%d 首次同步：%v", seed, err)
			}
		}
		// 组合权益与各标的的真实权重，按世界价格算。
		measure := func() (equityValue float64, weights map[string]float64, cash map[string]float64) {
			weights, cash = map[string]float64{}, map[string]float64{}
			for _, id := range ids {
				snapshot, err := db.GetPaperBalanceSnapshot(ctx, testSpace, id)
				require.NoError(t, err)
				for asset, total := range snapshot.Totals {
					value, _ := strconv.ParseFloat(total.String(), 64)
					if asset == "USDT" {
						equityValue += value
						cash[id] = value
						continue
					}
					if value < 0 {
						report("现货余额为负", seed, 0, "%s %v", asset, value)
					}
					equityValue += value * w.price[asset]
					weights[asset+"|spot"] += value * w.price[asset]
				}
				positions, err := db.ListPositions(ctx, testSpace, id, exchange.SymbolKey{})
				require.NoError(t, err)
				for _, p := range positions {
					quantity, _ := strconv.ParseFloat(p.SignedQuantity, 64)
					entry, _ := strconv.ParseFloat(p.EntryPrice, 64)
					coin := strings.TrimSuffix(p.InstrumentID, "-USDT-"+exchange.InstrumentSuffix(exchange.MarketTypeSwap))
					equityValue += quantity * (w.price[coin] - entry)
					weights[coin+"|swap"] += quantity * w.price[coin]
				}
			}
			for key := range weights {
				weights[key] /= equityValue
			}
			return
		}
		describe := func() string {
			var b strings.Builder
			list, _, _ := db.ListOrders(ctx, testSpace, store.OrderQuery{LogicalAccountID: logicalID, Limit: 60})
			for i := len(list) - 1; i >= 0; i-- {
				o := list[i]
				fmt.Fprintf(&b, "\n    %s %s %s %s 量=%s 成交=%s %s %s 原因=%s", o.OwnerID, o.Exchange, o.InstrumentID, o.Side, o.Quantity, o.FilledQuantity, o.State, o.TimeInForce, o.RejectReason)
			}
			return b.String()
		}
		lev, _ := strconv.ParseFloat(leverage, 64)
		dead := false
		for step := 1; step <= 6 && !dead; step++ {
			w.now = w.now.Add(5 * time.Minute)
			for _, coin := range coins {
				w.price[coin] *= 1 + (r.Float64()-0.5)*0.12
				w.down[coin] = false
			}
			for _, id := range ids {
				if _, err := syncer.SyncAccount(ctx, id); err != nil {
					stats["同步报错："+short(err)]++
				}
			}
			before, startWeights, _ := measure()
			if before <= 0 {
				stats["权益不为正，停止"]++
				break
			}
			// 随机目标：现货合计不超过 0.95，合约总敞口不超过 0.8 × 杠杆。
			var targets []randomTarget
			spotLeft, swapLeft := 0.95, 0.8*lev
			closing := step == 6 || r.Intn(8) == 0
			if !closing {
				for _, coin := range coins {
					if r.Intn(2) == 0 {
						continue
					}
					weight := math.Round(r.Float64()*40) / 100
					if r.Intn(2) == 0 {
						weight = math.Min(weight, spotLeft)
						spotLeft -= weight
						targets = append(targets, randomTarget{coin, "spot", weight})
					} else {
						weight = math.Min(weight, swapLeft)
						swapLeft -= weight
						if r.Intn(2) == 0 {
							weight = -weight
						}
						targets = append(targets, randomTarget{coin, "swap", weight})
					}
				}
				// 现货占用现金、合约占用保证金：合计不超过权益。
				spotSum, marginSum := 0.0, 0.0
				for _, target := range targets {
					if target.market == "spot" {
						spotSum += target.weight
					} else {
						marginSum += math.Abs(target.weight) / lev
					}
				}
				if total := spotSum + marginSum; total > 0.9 {
					for i := range targets {
						targets[i].weight = math.Floor(targets[i].weight*0.9/total*1000) / 1000
					}
				}
			}
			targetID := fmt.Sprintf("t-%d-%d", seed, step)
			accepted := eventconsumer.HandleTarget(ctx, randomDelivery(t, w.now, logicalID, targetID, targets), options)
			if accepted.Decision != jetstream.ACK {
				stats["目标没被接受："+short(accepted.Err)]++
				continue
			}
			stats["目标"]++
			if r.Intn(6) == 0 {
				w.down[coins[r.Intn(len(coins))]] = true
			}
			status, rounds := "", 0
			for ; rounds < 80; rounds++ {
				if rounds == 25 {
					for _, coin := range coins {
						w.down[coin] = false // 行情恢复
					}
				}
				if rounds%30 == 29 { // 会话每 30 秒同步一次：撤单后同步失败、账户变成未就绪时靠它恢复
					for _, id := range ids {
						if _, err := syncer.SyncAccount(ctx, id); err != nil {
							stats["同步报错："+maskAccounts(short(err), ids)]++
						}
					}
				}
				result, err := executor.Converge(ctx, testSpace, logicalID)
				if err != nil {
					stats["收敛返回错误："+maskAccounts(short(err), ids)]++
				}
				status = result.Status
				if status == targetapp.StatusConverged && rounds >= 25 || status == targetapp.StatusConverged && !anyDown(w.down) {
					break
				}
				if err := matcher.Scan(ctx); err != nil {
					stats["撮合报错："+short(err)]++
				}
				w.now = w.now.Add(time.Second)
				if r.Intn(4) == 0 {
					for _, coin := range coins {
						w.price[coin] *= 1 + (r.Float64()-0.5)*0.001
					}
				}
			}
			stats["状态 "+status]++
			record, err := db.GetLogicalAccountTarget(ctx, testSpace, logicalID)
			require.NoError(t, err)
			logical, err := db.GetLogicalAccount(ctx, testSpace, logicalID)
			require.NoError(t, err)
			if logical.PauseReason != "" {
				report("组合被自动暂停", seed, step, "%s：%s%s", logical.PauseSource, logical.PauseReason, describe())
				dead = true
			}
			if status != targetapp.StatusConverged {
				blocked, _ := json.Marshal(record.BlockedTargets)
				kind := "80 轮没有收敛"
				if status == targetapp.StatusBlocked {
					kind = "停在阻塞"
				}
				if settings["resting_ratio"] != nil && status == targetapp.StatusConverging {
					stats["有挂单比例：挂单还在等成交（正常）"]++
					continue
				}
				report(kind, seed, step, "状态=%s 最后错误=%s 阻塞=%s 杠杆=%s 设置=%s 初始=%s 目标=%v%s", status, record.LastError, blocked, leverage, settingsJSON, initial, targets, describe())
			}
			// 本目标的子单数。
			list, _, err := db.ListOrders(ctx, testSpace, store.OrderQuery{LogicalAccountID: logicalID, Limit: 500})
			require.NoError(t, err)
			// 建仓/清仓不挂：未开启对应开关时，目标开始无持仓（建仓）或目标数量为 0（清仓）的标的，这份目标里不应出现 GTC 单。
			targetQty := make(map[string]shared.Decimal, len(record.Targets))
			for _, item := range record.Targets {
				targetQty[item.InstrumentID] = decimal(item.Quantity)
			}
			allowOpen, _ := settings["resting_allow_open"].(bool)
			allowClose, _ := settings["resting_allow_close"].(bool)
			for _, o := range list {
				if o.OwnerID != targetID || o.TimeInForce != string(exchange.FillPolicyGTC) {
					continue
				}
				coin := strings.SplitN(o.InstrumentID, "-", 2)[0]
				if !allowOpen && math.Abs(startWeights[coin+"|"+o.MarketType])*before < 5 {
					report("建仓单被挂出去", seed, step, "%s 设置=%s 目标=%v%s", o.InstrumentID, settingsJSON, targets, describe())
				}
				if !allowClose && targetQty[o.InstrumentID].IsZero() {
					report("清仓单被挂出去", seed, step, "%s 设置=%s 目标=%v%s", o.InstrumentID, settingsJSON, targets, describe())
				}
			}
			perInstrument := map[string][2]int{}
			active := 0
			for _, o := range list {
				if !orderdomain.State(o.State).Terminal() {
					active++
				} else if !decimal(o.RemainingReservedQuantity).IsZero() {
					report("已结束订单还有冻结", seed, step, "%s %s", o.State, o.RemainingReservedQuantity)
				}
				if o.OwnerID == targetID && !decimal(o.FilledQuantity).IsZero() {
					count := perInstrument[o.InstrumentID]
					if o.Side == "BUY" {
						count[0]++
					} else {
						count[1]++
					}
					perInstrument[o.InstrumentID] = count
				}
			}
			for id, count := range perInstrument {
				if count[0] > 0 && count[1] > 0 {
					report("同一目标内又买又卖", seed, step, "%s 买 %d 卖 %d 目标=%v 设置=%s%s", id, count[0], count[1], targets, settingsJSON, describe())
				}
			}
			after, weights, cash := measure()
			if active == 0 {
				for _, id := range ids {
					snapshot, _ := db.GetPaperBalanceSnapshot(ctx, testSpace, id)
					for asset, amount := range snapshot.Reserved {
						if !amount.IsZero() {
							report("没有挂单却有冻结", seed, step, "%s %s", asset, amount)
						}
					}
				}
			}
			for id, value := range cash {
				if value < -1e-6*after {
					stats["结算币现金为负（合约亏损后可能出现）"]++
					if verbose {
						t.Logf("seed=%d step=%d 账户 %s 现金 %v 权益 %v", seed, step, id, value, after)
					}
				}
			}
			if status == targetapp.StatusConverged && active == 0 {
				want := map[string]float64{}
				for _, target := range targets {
					want[target.coin+"|"+target.market] = target.weight
				}
				keys := map[string]bool{}
				for key := range want {
					keys[key] = true
				}
				for key := range weights {
					keys[key] = true
				}
				for key := range keys {
					deviation := math.Abs(weights[key]-want[key]) * after
					// 允许：5% 调仓阈值（按目标数量）、1% 权益阈值、每个账户一个数量步长、最小下单额、价格漂移与费用。
					allow := 0.06*math.Abs(want[key])*after + 0.012*after + 12*float64(members) + 25*float64(members)
					if deviation > allow {
						report("已收敛但偏离目标", seed, step, "%s 目标权重 %.4f 实际 %.4f 偏离 %.2f USDT（允许 %.2f）权益 %.2f 设置=%s 杠杆=%s%s", key, want[key], weights[key], deviation, allow, after, settingsJSON, leverage, describe())
					}
				}
			}
			// 权益只会因为价格、手续费、价差、滑点变化；价格漂移每步最多约 1‰ × 敞口。
			if loss := before - after; loss > before*(0.03*lev+0.02) {
				report("一次调仓损失过大", seed, step, "前 %.2f 后 %.2f 目标=%v%s", before, after, targets, describe())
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

func maskAccounts(text string, ids []string) string {
	for _, id := range ids {
		text = strings.ReplaceAll(text, id, "<账户>")
	}
	return text
}

func anyDown(down map[string]bool) bool {
	for _, value := range down {
		if value {
			return true
		}
	}
	return false
}

func randomDelivery(t *testing.T, now time.Time, logicalID, targetID string, targets []randomTarget) *jetstream.Delivery {
	t.Helper()
	registry, err := events.DefaultRegistry()
	require.NoError(t, err)
	message := &eventpb.LogicalAccountTargetWeightRequested{TargetId: targetID, InstanceId: "random", SessionId: "session-random", SessionStartedAt: 1_000, StrategyId: "s-random",
		LogicalAccountId: logicalID, BarEndTime: now.UnixMilli() - 1, ValidUntil: now.Add(time.Hour).UnixMilli()}
	for _, target := range targets {
		if target.weight == 0 {
			continue
		}
		message.Targets = append(message.Targets, &eventpb.InstrumentWeightTarget{InstrumentId: target.coin + "-USDT", MarketType: target.market, TargetWeight: shared.MustDecimal(strconv.FormatFloat(target.weight, 'f', 4, 64)).String()})
	}
	encoded, err := registry.Encode(events.LogicalAccountTargetWeightRequested, message, events.PublishOptions{EventID: targetID, OccurredAt: now, SpaceID: testSpace, SubjectID: logicalID})
	require.NoError(t, err)
	raw, err := proto.Marshal(encoded.Message)
	require.NoError(t, err)
	return &jetstream.Delivery{RawData: raw, Subject: encoded.Subject, RawMessageID: targetID, ContentType: events.ContentType}
}
