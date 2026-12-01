import { describe, expect, it } from "vitest";
import { ExecutionMode, OrderSide, type AssetFillMarker, type AssetLogicalHolding, type PublicKline } from "@/api/trade/types";
import { alignFillsToBars, buildRetentionBoundary, extractCostLines, toKlineBars } from "./asset-review-model";

const h0 = 1_700_000_000_000;
const hour = 3_600_000;

const sampleKlines: PublicKline[] = [
  {
    open_time: String(h0 + hour),
    close_time: String(h0 + 2 * hour - 1),
    open: "102",
    high: "108",
    low: "101",
    close: "106",
    volume: "20"
  },
  {
    open_time: String(h0),
    close_time: String(h0 + hour - 1),
    open: "100",
    high: "105",
    low: "99",
    close: "102",
    volume: "10"
  },
  {
    open_time: String(h0 + 2 * hour),
    close_time: String(h0 + 3 * hour - 1),
    open: "106",
    high: "110",
    low: "104",
    close: "109",
    volume: "15"
  }
];

describe("asset-review-model", () => {
  it("sorts klines ascending and aligns fills to their 1h bar with aggregation", () => {
    const bars = toKlineBars(sampleKlines);
    expect(bars.map(b => b.timestamp)).toEqual([h0, h0 + hour, h0 + 2 * hour]);

    const fills: AssetFillMarker[] = [
      {
        fill_id: "f1",
        order_id: "o1",
        logical_account_id: "la1",
        logical_account_name: "组合A",
        trading_account_id: "ta1",
        market_type: "spot",
        instrument_id: "BTC-USDT-SPOT",
        side: OrderSide.BUY,
        price: "101",
        quantity: "0.5",
        traded_at: String(h0 + 10 * 60_000)
      },
      {
        fill_id: "f2",
        order_id: "o2",
        logical_account_id: "la1",
        logical_account_name: "组合A",
        trading_account_id: "ta1",
        market_type: "spot",
        instrument_id: "BTC-USDT-SPOT",
        side: OrderSide.BUY,
        price: "102",
        quantity: "0.5",
        traded_at: String(h0 + 40 * 60_000)
      },
      {
        fill_id: "f3",
        order_id: "o3",
        logical_account_id: "la1",
        logical_account_name: "组合A",
        trading_account_id: "ta1",
        market_type: "swap",
        instrument_id: "BTC-USDT-SWAP",
        side: OrderSide.SELL,
        price: "109",
        quantity: "1",
        traded_at: String(h0 + 2 * hour + 5 * 60_000)
      }
    ];

    const markers = alignFillsToBars(fills, bars);
    expect(markers).toHaveLength(2);
    expect(markers[0]).toMatchObject({ timestamp: h0, side: "buy", label: "买×2", count: 2, value: 99 });
    expect(markers[1]).toMatchObject({ timestamp: h0 + 2 * hour, side: "sell", label: "卖", count: 1, value: 110 });
  });

  it("draws cost lines strictly when show_cost_line is true and never for live spot", () => {
    const holdings: AssetLogicalHolding[] = [
      {
        logical_account_id: "la_live",
        logical_account_name: "实盘组合",
        trading_account_id: "ta_live",
        trading_account_name: "币安实盘",
        exchange: "binance",
        execution_mode: ExecutionMode.LIVE,
        market_type: "spot",
        instrument_id: "BTC-USDT-SPOT",
        signed_quantity: "1",
        entry_price: "50000",
        show_cost_line: false
      },
      {
        logical_account_id: "la_swap",
        logical_account_name: "永续组合",
        trading_account_id: "ta_swap",
        trading_account_name: "币安合约",
        exchange: "binance",
        execution_mode: ExecutionMode.LIVE,
        market_type: "swap",
        instrument_id: "BTC-USDT-SWAP",
        signed_quantity: "2",
        entry_price: "61200",
        show_cost_line: true
      },
      {
        logical_account_id: "la_paper",
        logical_account_name: "模拟组合",
        trading_account_id: "ta_paper",
        trading_account_name: "模拟现货",
        exchange: "binance",
        execution_mode: ExecutionMode.PAPER,
        market_type: "spot",
        instrument_id: "BTC-USDT-SPOT",
        signed_quantity: "0.5",
        entry_price: "60000",
        show_cost_line: true
      }
    ];

    const lines = extractCostLines(holdings);
    expect(lines).toHaveLength(2);
    expect(lines.map(l => l.price)).toEqual([61200, 60000]);
  });

  it("computes retention boundary modes correctly", () => {
    const bars = toKlineBars(sampleKlines);
    expect(buildRetentionBoundary("0", bars).showLine).toBe(false);
    expect(buildRetentionBoundary(String(h0 - hour), bars).showLine).toBe(false);

    const mid = buildRetentionBoundary(String(h0 + 30 * 60_000), bars);
    expect(mid.showLine).toBe(true);
    expect(mid.timestamp).toBe(h0 + hour);

    const allBefore = buildRetentionBoundary(String(h0 + 5 * hour), bars);
    expect(allBefore.showLine).toBe(false);
    expect(allBefore.allBeforeBoundary).toBe(true);
  });
});
