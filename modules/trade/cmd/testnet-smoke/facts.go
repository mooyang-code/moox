package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/mooyang-code/moox/modules/trade/internal/application/marginmonitor"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/fundsettings"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/modules/trade/internal/execution"
	"github.com/mooyang-code/moox/modules/trade/internal/infra/store"
)

// runFactsPhase 只读核对交易所接口：标的、报价、账户、保证金读数、持仓、挂单、成交。不写库，不下单。
func runFactsPhase(ctx context.Context, options smokeOptions, credential exchange.Credential) error {
	markets := options.activeMarkets()
	mode := options.AccountMode
	if mode == exchange.AccountModeUnspecified {
		mode = exchange.AccountMode(smokeAccountMode(options.Exchange))
	}
	config := exchange.AccountConfig{
		TradingAccountID: "facts",
		Exchange:         options.Exchange,
		Markets:          markets,
		ExecutionMode:    exchange.ExecutionModeLive,
		AccountMode:      mode,
		Environment:      options.Environment,
		SettlementAsset:  "USDT",
	}
	if hasLeverageMarket(markets) {
		config.MarginMode = exchange.MarginModeCross
	}
	adapter, err := newSmokeRegistry().Bind(config, credential)
	if err != nil {
		return err
	}
	if options.Exchange == exchange.ExchangeOKX {
		if _, isMulti := adapter.(*execution.MultiMarket); isMulti {
			return errors.New("OKX must bind as single WholeAccount adapter, not MultiMarket")
		}
	}
	instruments, err := adapter.LoadInstruments(ctx)
	if err != nil {
		return fmt.Errorf("LoadInstruments: %w", err)
	}
	fmt.Printf("标的 %d 个\n", len(instruments))
	for _, market := range markets {
		symbol := exchange.NewSymbolKey(market, options.symbolFor(market))
		quote, err := adapter.GetQuote(ctx, symbol)
		if err != nil {
			return fmt.Errorf("GetQuote(%s): %w", symbol, err)
		}
		fmt.Printf("报价 %s 买 %s 卖 %s 时间 %s\n", symbol, quote.Bid, quote.Ask, quote.SourceTime.UTC().Format("15:04:05"))
	}
	snapshot, err := adapter.GetAccountSnapshot(ctx)
	if err != nil {
		return fmt.Errorf("GetAccountSnapshot: %w", err)
	}
	fmt.Printf("账户 余额 %d 项 equity=%s used_margin=%s maintenance_margin=%s uni_mmr=%s\n",
		len(snapshot.Balances), snapshot.ExchangeEquity, snapshot.UsedMargin, snapshot.MaintenanceMargin, snapshot.UniMMR)
	positions, err := adapter.ListPositionSnapshots(ctx)
	if err != nil {
		return fmt.Errorf("ListPositionSnapshots: %w", err)
	}
	fmt.Printf("持仓 %d 个\n", len(positions))
	storedAccount := store.TradingAccountRecord{
		Name:        "facts-" + string(options.Exchange),
		Exchange:    string(options.Exchange),
		AccountMode: string(mode),
		Snapshot:    store.SnapshotFromExchange(snapshot),
	}
	var storedPositions []store.PositionRecord
	for _, pos := range positions {
		storedPositions = append(storedPositions, store.PositionRecord{
			MarketType:     string(pos.Market),
			ExchangeSymbol: pos.ExchangeSymbol,
			SignedQuantity: pos.SignedQuantity.String(),
			EntryPrice:     pos.EntryPrice.String(),
			MarkPrice:      pos.MarkPrice.String(),
		})
	}
	settings, _, _ := fundsettings.ParseLenient("")
	if reading, ok := marginmonitor.Evaluate(storedAccount, storedPositions, settings); ok {
		fmt.Printf("保证金率读数 unified=%t value=%s from_exchange=%t computed=%s threshold=%s triggered=%t\n",
			reading.Unified, reading.Value, reading.FromUniMMR, reading.Computed, reading.Threshold, reading.Triggered)
	} else {
		fmt.Printf("保证金率读数 无有效读数（当前无持仓或维持保证金为零）\n")
	}
	orders, err := adapter.ListOpenOrders(ctx)
	if err != nil {
		return fmt.Errorf("ListOpenOrders: %w", err)
	}
	fmt.Printf("挂单 %d 个\n", len(orders))
	for _, market := range markets {
		symbol := exchange.NewSymbolKey(market, options.symbolFor(market))
		fills, cursor, err := adapter.ListRecentFills(ctx, symbol, "")
		if err != nil {
			return fmt.Errorf("ListRecentFills(%s): %w", symbol, err)
		}
		fmt.Printf("成交 %s %d 笔，游标 %s\n", symbol, len(fills), cursor)
	}
	return nil
}
