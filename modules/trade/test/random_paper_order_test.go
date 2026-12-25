package test

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"

	orderapp "github.com/mooyang-code/moox/modules/trade/internal/application/order"
	orderdomain "github.com/mooyang-code/moox/modules/trade/internal/domain/order"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
	"github.com/stretchr/testify/require"
)

// 模拟下单的随机测试：随机下单、撤单、撮合、同步和涨跌，用逐笔成交重算的影子账本核对余额、持仓与冻结。
func TestRandomPaperOrders(t *testing.T) {
	seeds, from := 60, 0
	if v := os.Getenv("MOOX_RANDOM_SEEDS"); v != "" {
		seeds, _ = strconv.Atoi(v)
	}
	if v := os.Getenv("MOOX_RANDOM_FROM"); v != "" {
		from, _ = strconv.Atoi(v)
	}
	problems := map[string]int{}
	stats := map[string]int{}
	report := func(kind string, seed, step int, format string, args ...any) {
		problems[kind]++
		if problems[kind] <= 3 {
			t.Errorf("【"+kind+"】seed=%d step=%d "+format, append([]any{seed, step}, args...)...)
		}
	}
	ctx := context.Background()
	zero := shared.Zero()
	for seed := from; seed < from+seeds; seed++ {
		r := rand.New(rand.NewSource(int64(seed)))
		f := newProfitPoolFixture(t)
		taker := []string{"0", "0.0005", "0.001", "0.005"}[r.Intn(4)]
		maker := []string{"0", "0.0002", "0.001"}[r.Intn(3)]
		slip := []string{"0", "5", "50"}[r.Intn(3)]
		leverage := []string{"1", "3", "10", "20"}[r.Intn(4)]
		db := f.store.DBForTest()
		require.NoError(t, db.Exec("UPDATE t_paper_account_configs SET c_taker_fee_rate=?, c_maker_fee_rate=?, c_slippage_bps=?", taker, maker, slip).Error)
		require.NoError(t, db.Exec("UPDATE t_trading_accounts SET c_leverage_settings_json=?", `{"`+testInstrumentID(exchange.MarketTypeSwap)+`":"`+leverage+`"}`).Error)
		price := 50000.0
		setPrice := func() {
			f.fake.mu.Lock()
			f.fake.reference = exchange.ReferencePrice{Price: shared.MustDecimal(strconv.FormatFloat(price, 'f', 1, 64)), UpdatedAt: testNow}
			f.fake.mu.Unlock()
		}
		setPrice()
		initial, err := f.store.GetPaperBalanceSnapshot(ctx, testSpace, testAccount)
		require.NoError(t, err)
		cfgText := fmt.Sprintf("taker=%s maker=%s slip=%s lev=%s", taker, maker, slip, leverage)
		check := func(step int, op string) bool {
			// 影子账本：按成交顺序重算。
			var fills []store.FillRecord
			for offset := 0; ; offset += 500 {
				page, _, err := f.store.ListFills(ctx, testSpace, store.FillQuery{TradingAccountID: testAccount, Limit: 500, Offset: offset})
				require.NoError(t, err)
				fills = append(fills, page...)
				if len(page) < 500 {
					break
				}
			}
			totals := map[string]shared.Decimal{"USDT": initial.Totals["USDT"], "BTC": initial.Totals["BTC"]}
			position, realized, fees := zero, zero, zero
			swapCash := zero // Σ −带符号数量 × 价：最终权益 = swapCash + 持仓 × 价
			for _, fill := range fills {
				quantity, p, fee := shared.MustDecimal(fill.Quantity), shared.MustDecimal(fill.Price), shared.MustDecimal(fill.Fee)
				signed := quantity
				if fill.Side == "SELL" {
					signed = quantity.Neg()
				}
				fees = fees.Add(fee)
				if fill.MarketType == "spot" {
					totals["BTC"] = totals["BTC"].Add(signed)
					totals["USDT"] = totals["USDT"].Sub(signed.Mul(p)).Sub(fee)
				} else {
					// 合约面值 0.001 BTC：数量在库里按币计还是按张计，由下面的比对验证。
					position = position.Add(signed)
					swapCash = swapCash.Sub(signed.Mul(p))
					pnl := zero
					if fill.RealizedPnL != "" {
						pnl = shared.MustDecimal(fill.RealizedPnL)
					}
					realized = realized.Add(pnl)
					totals["USDT"] = totals["USDT"].Sub(fee).Add(pnl)
				}
			}
			snapshot, err := f.store.GetPaperBalanceSnapshot(ctx, testSpace, testAccount)
			require.NoError(t, err)
			for asset, want := range totals {
				if got := snapshot.Totals[asset]; got.Sub(want).Abs().Cmp(shared.MustDecimal("0.000001")) > 0 {
					report("余额与逐笔成交重算不一致", seed, step, "%s %s：库里 %s，重算 %s（%s）", op, asset, got, want, cfgText)
				}
				if snapshot.Totals[asset].IsNegative() && asset == "BTC" {
					report("现货余额为负（卖空）", seed, step, "%s %s", op, snapshot.Totals[asset])
				}
			}
			// 持仓：带符号数量要等于成交累计；开仓均价的误差换成盈亏。
			record, found, err := f.store.GetPosition(ctx, testSpace, testAccount, exchange.NewSymbolKey("swap", testSymbol), string(exchange.PositionSideNet))
			require.NoError(t, err)
			held, entry := zero, zero
			if found {
				held, entry = decimal(record.SignedQuantity), decimal(record.EntryPrice)
			}
			if held.Cmp(position) != 0 {
				report("持仓数量与成交累计不一致", seed, step, "%s 库里 %s，重算 %s", op, held, position)
			}
			mark := shared.MustDecimal(strconv.FormatFloat(price, 'f', 1, 64))
			trueEquity := swapCash.Add(position.Mul(mark))        // 合约部分的真实盈亏
			bookEquity := realized.Add(held.Mul(mark.Sub(entry))) // 库里口径
			if drift := bookEquity.Sub(trueEquity).Abs(); drift.Cmp(shared.MustDecimal("5")) > 0 {
				report("合约盈亏与成交现金流差超过 5 USDT", seed, step, "%s 差 %s（%s）", op, bookEquity.Sub(trueEquity), cfgText)
			} else if drift.Cmp(shared.MustDecimal("0.5")) > 0 {
				stats["均价取整误差超过 0.5 USDT 的检查次数"]++
			}
			// 冻结：未结束订单的剩余冻结不为负、不超过原冻结；现货卖单冻结合计不超过持币；已结束订单冻结为 0。
			var orders []store.OrderRecord
			for offset := 0; ; offset += 500 {
				page, _, err := f.store.ListOrders(ctx, testSpace, store.OrderQuery{TradingAccountID: testAccount, Limit: 500, Offset: offset})
				require.NoError(t, err)
				orders = append(orders, page...)
				if len(page) < 500 {
					break
				}
			}
			active := 0
			for _, o := range orders {
				remaining := decimal(o.RemainingReservedQuantity)
				terminal := orderdomain.State(o.State).Terminal()
				if terminal && !remaining.IsZero() {
					report("已结束的订单还有冻结", seed, step, "%s %s %s 冻结 %s", op, o.State, o.ClientOrderID, remaining)
				}
				if remaining.IsNegative() || remaining.Cmp(decimal(o.ReservedQuantity)) > 0 {
					report("剩余冻结不合理", seed, step, "%s %s 剩余 %s 原 %s", op, o.State, remaining, o.ReservedQuantity)
				}
				if decimal(o.FilledQuantity).Cmp(decimal(o.Quantity)) > 0 {
					report("成交超过下单数量", seed, step, "%s %s %s > %s", op, o.ClientOrderID, o.FilledQuantity, o.Quantity)
				}
				if !terminal {
					active++
				}
			}
			if btc := snapshot.Reserved["BTC"]; btc.Cmp(snapshot.Totals["BTC"]) > 0 {
				report("现货卖单冻结超过持币", seed, step, "%s 冻结 %s 持有 %s", op, btc, snapshot.Totals["BTC"])
			}
			if active == 0 {
				for asset, amount := range snapshot.Reserved {
					if !amount.IsZero() {
						report("没有未结束订单却有冻结", seed, step, "%s %s %s", op, asset, amount)
					}
				}
			}
			// 只做现货、没有合约持仓历史时，结算币现金不能为负。
			if swapCash.IsZero() && position.IsZero() && snapshot.Totals["USDT"].IsNegative() {
				report("只做现货却透支", seed, step, "%s USDT=%s", op, snapshot.Totals["USDT"])
			}
			return true
		}
		var known []string
		for step := 0; step < 45; step++ {
			op := ""
			switch r.Intn(10) {
			case 0, 1:
				price *= 1 + (r.Float64()-0.5)*0.12
				setPrice()
				op = "变价"
			case 2:
				op = "撮合"
				productionPaperMatch(t, f)
			case 3:
				op = "同步"
				if _, err := f.sync.SyncAccount(ctx, testAccount); err != nil {
					stats["同步报错："+short(err)]++
				}
			case 4:
				op = "撤单"
				if len(known) > 0 {
					id := known[r.Intn(len(known))]
					if _, err := f.orders.Cancel(ctx, testSpace, id); err != nil {
						stats["撤单报错："+short(err)]++
					}
				}
			default:
				market := exchange.MarketTypeSpot
				if r.Intn(5) < 3 {
					market = exchange.MarketTypeSwap
				}
				side := exchange.SideBuy
				if r.Intn(2) == 0 {
					side = exchange.SideSell
				}
				lots := 1 + r.Intn(3000)
				var spec orderdomain.OrderSpec
				if market == exchange.MarketTypeSpot {
					spec = marketSpec(fmt.Sprintf("s%d-%d", seed, step), side, strconv.FormatFloat(float64(1+r.Intn(1500))/1000, 'f', 3, 64))
				} else {
					spec = swapSpec(fmt.Sprintf("w%d-%d", seed, step), side, strconv.FormatFloat(float64(lots)/1000, 'f', 3, 64), r.Intn(4) == 0)
				}
				ref := strconv.FormatFloat(price, 'f', 1, 64)
				spec.ReferencePrice = shared.MustDecimal(ref)
				if r.Intn(2) == 0 {
					spec.Type = exchange.OrderTypeLimit
					limit := shared.MustDecimal(strconv.FormatFloat(price*(1+(r.Float64()-0.5)*0.06), 'f', 1, 64))
					spec.LimitPrice = &limit
					spec.FillPolicy = []exchange.FillPolicy{exchange.FillPolicyGTC, exchange.FillPolicyGTC, exchange.FillPolicyIOC, exchange.FillPolicyFOK}[r.Intn(4)]
				}
				op = fmt.Sprintf("下单 %s %s %s %s %s 减仓=%t", market, spec.Side, spec.Type, spec.FillPolicy, spec.Quantity, spec.ReducePositionOnly)
				placed, err := f.orders.Place(ctx, testSpace, spec)
				if err != nil {
					stats["下单被拒："+short(err)]++
					break
				}
				stats["下单成功"]++
				known = append(known, string(placed.ID))
				if r.Intn(6) > 0 {
					if _, err := f.orders.Submit(ctx, testSpace, string(placed.ID)); err != nil {
						stats["提交报错："+short(err)]++
					}
					if r.Intn(3) > 0 {
						productionPaperMatch(t, f)
						op += "＋撮合"
					}
				}
			}
			check(step, op)
		}
		// 收尾：全部撤掉、撮合、同步后不应再有冻结与未结束订单。
		for _, id := range known {
			_, _ = f.orders.Cancel(ctx, testSpace, id)
		}
		productionPaperMatch(t, f)
		if _, err := f.sync.SyncAccount(ctx, testAccount); err != nil {
			stats["收尾同步报错："+short(err)]++
		}
		check(999, "收尾")
		active, err := f.store.ListActiveOrdersForAccount(ctx, testSpace, testAccount)
		require.NoError(t, err)
		for _, o := range active {
			if o.State == "PENDING" {
				stats["收尾时从未提交的待提交单（由执行器丢弃）"]++
				continue
			}
			report("收尾后还有未结束的订单", seed, 999, "%s %s %s", o.ClientOrderID, o.State, o.RejectReason)
		}
		f.close(t)
	}
	keys := make([]string, 0)
	for k, v := range stats {
		keys = append(keys, fmt.Sprintf("%6d  %s", v, k))
	}
	for k, v := range problems {
		keys = append(keys, fmt.Sprintf("%6d  !!! %s", v, k))
	}
	sort.Strings(keys)
	t.Log("\n" + strings.Join(keys, "\n"))
	_ = errors.Is
	_ = orderapp.ErrInsufficientFunds
}

func short(err error) string {
	runes := []rune(err.Error())
	if len(runes) > 60 {
		runes = runes[:60]
	}
	return string(runes)
}
