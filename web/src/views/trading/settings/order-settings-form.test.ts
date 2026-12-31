import { describe, expect, it } from "vitest";
import type { OrderSettings } from "@/api/trade/settings";
import { buildOrderSettingsRequest, orderSettingsToModel } from "./order-settings-form";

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
  resting_ttl_seconds: 0,
  resting_allow_open: false,
  resting_allow_close: false
};

describe("order settings form", () => {
  it("shows what the server returns and keeps no defaults of its own", () => {
    expect(orderSettingsToModel(served)).toMatchObject({
      rebalance_threshold_mode: "TARGET_RATIO",
      order_mode: "PSEUDO_MARKET",
      resting_allow_open: false,
      resting_allow_close: false
    });
    // 没有设置（读取出错，此时禁止保存）时各项留空，不拿前端副本冒充默认值
    const empty = orderSettingsToModel();
    expect(empty).toMatchObject({
      rebalance_threshold_mode: "",
      order_mode: "",
      max_attempts: 0,
      resting_allow_open: false,
      resting_allow_close: false
    });
  });

  it("round-trips the served settings unchanged", () => {
    expect(buildOrderSettingsRequest(orderSettingsToModel(served))).toEqual(served);
    const openClose: OrderSettings = {
      ...served,
      resting_ratio: "0.8",
      resting_ttl_seconds: 300,
      resting_allow_open: true,
      resting_allow_close: true
    };
    expect(buildOrderSettingsRequest(orderSettingsToModel(openClose))).toEqual(openClose);
  });
});
