import { describe, expect, it } from "vitest";
import type { OrderSettings } from "@/api/trade/settings";
import { buildOrderSettingsRequest, orderSettingsToModel, validateOrderSettingsModel } from "./order-settings-form";

// Trade 返回的是补齐了默认值的有效设置，这里照它写一份夹具
const served: OrderSettings = {
  rebalance_threshold_mode: "TARGET_RATIO",
  rebalance_threshold_ratio: "0.05",
  min_notional_spot: "10",
  min_notional_swap: "5",
  max_child_notional: "100000",
  randomize_split: false,
  batch_interval_seconds: 0,
  order_mode: "PSEUDO_MARKET",
  slippage_step: "0.015",
  slippage_max: "0.06",
  max_attempts: 4,
  resting_ratio: "0",
  resting_ttl_seconds: 0
};

describe("order settings form", () => {
  it("shows what the server returns and keeps no defaults of its own", () => {
    expect(orderSettingsToModel(served)).toMatchObject({ rebalance_threshold_mode: "TARGET_RATIO", order_mode: "PSEUDO_MARKET" });
    // 没有设置（读取出错，此时禁止保存）时各项留空，不拿前端副本冒充默认值
    const empty = orderSettingsToModel();
    expect(empty).toMatchObject({ rebalance_threshold_mode: "", order_mode: "", max_attempts: 0, hourly_cap_spot: [] });
  });

  it("round-trips the served settings unchanged", () => {
    expect(buildOrderSettingsRequest(orderSettingsToModel(served))).toEqual({
      ...served,
      hourly_cap_spot: undefined,
      hourly_cap_swap: undefined
    });
  });

  it("turns cap rows into an upper-cased map and omits empty maps", () => {
    const model = orderSettingsToModel({ ...served, hourly_cap_swap: { "BTC-USDT-SWAP": "5000", "*": "1000" } });
    model.hourly_cap_swap.find(row => row.key === "BTC-USDT-SWAP")!.key = " btc-usdt-swap ";
    const request = buildOrderSettingsRequest(model);
    expect(request.hourly_cap_swap).toEqual({ "BTC-USDT-SWAP": "5000", "*": "1000" });
    expect(request.hourly_cap_spot).toBeUndefined();
  });

  it("only rejects duplicate cap keys; ranges are left to the server", () => {
    const base = orderSettingsToModel(served);
    expect(validateOrderSettingsModel({ ...base, resting_ratio: "1.5", max_attempts: 0 })).toBe("");
    const duplicated = [
      { key: "btc-usdt-swap", value: "1" },
      { key: "BTC-USDT-SWAP", value: "2" }
    ];
    expect(validateOrderSettingsModel({ ...base, hourly_cap_swap: duplicated })).toBe("合约每小时上限的标的 BTC-USDT-SWAP 重复");
    const stock = [
      { key: "600519.xshg", value: "1" },
      { key: "600519.XSHG", value: "2" }
    ];
    expect(validateOrderSettingsModel({ ...base, hourly_cap_spot: stock }, true)).toBe("每小时上限的标的 600519.XSHG 重复");
  });
});
