import { describe, expect, it } from "vitest";
import { limitDraftOf, limitsOfDraft } from "./limit-model";

describe("下单前上限表单", () => {
  it("股票组合不提交合约每小时上限", () => {
    const draft = limitDraftOf({ hourly_cap_spot: { "*": "1000" }, hourly_cap_swap: { "*": "500" } });
    expect(limitsOfDraft(draft, true).limits).toEqual({ hourly_cap_spot: { "*": "1000" } });
    expect(limitsOfDraft(draft).limits).toEqual({ hourly_cap_spot: { "*": "1000" }, hourly_cap_swap: { "*": "500" } });
  });

  it("每小时上限只填一项或金额不大于 0 时提示，两项都空忽略", () => {
    for (const row of [
      { key: "BTC-USDT-SPOT", value: "" },
      { key: "", value: "100" },
      { key: "*", value: "0" }
    ]) {
      expect(limitsOfDraft({ ...limitDraftOf(), hourly_cap_spot: [row] }).error).toContain("大于 0 的金额");
    }
    expect(limitsOfDraft({ ...limitDraftOf(), hourly_cap_spot: [{ key: " ", value: "" }] })).toEqual({ limits: {} });
  });
});
