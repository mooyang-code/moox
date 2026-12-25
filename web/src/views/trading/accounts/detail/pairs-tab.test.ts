import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import ArcoVue from "@arco-design/web-vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { computed, defineComponent, h, provide, ref } from "vue";
import { PairState, type LogicalAccount, type Pair } from "@/api/trade";

const mocks = vi.hoisted(() => ({ listPairs: vi.fn() }));
vi.mock("@/api/trade", async () => ({
  ...(await vi.importActual<typeof import("@/api/trade")>("@/api/trade")),
  ...mocks
}));
vi.mock("@/hooks/useDisplayZone", () => ({ useDisplayZone: () => computed(() => "Asia/Shanghai") }));
import { detailContextKey, type DetailContext } from "./context";
import { feeText, pairNote, pairStateView, ratioGap, ratioText } from "./pairs-model";
import PairsTab from "./pairs-tab.vue";

Object.defineProperty(window, "matchMedia", {
  writable: true,
  value: vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
});

const pair = (patch: Partial<Pair> = {}): Pair => ({
  pair_id: "anuu",
  long: { instrument_id: "ANUU-USDT-SWAP", position: "118.03", price: "42.74", notional: "5044.6" },
  short: { instrument_id: "ANT-USDT-SWAP", position: "-63.35", price: "158.42", notional: "-10035.9" },
  state: PairState.NORMAL,
  target_ratio: "2",
  actual_ratio: "1.989434",
  since: "1798182003000",
  funding: "3.2",
  spread: "-1.05",
  fee: "7.5",
  net: "-5.35",
  ...patch
});

let wrapper: VueWrapper;
async function mountTab(pairs: Pair[] | Error, env = "paper") {
  if (pairs instanceof Error) mocks.listPairs.mockRejectedValue(pairs);
  else mocks.listPairs.mockResolvedValue({ ret_info: { code: 0, msg: "" }, pairs, settlement_asset: "USDT" });
  const logical = ref({ logical_account_id: "l-1", settlement_asset: "USDT" } as LogicalAccount);
  wrapper = mount(
    defineComponent({
      setup() {
        provide(detailContextKey, {
          logical: computed(() => logical.value),
          dataVersion: ref(0),
          env: computed(() => env)
        } as unknown as DetailContext);
        return () => h(PairsTab);
      }
    }),
    { global: { plugins: [ArcoVue] } }
  );
  await flushPromises();
  return wrapper.text();
}

describe("配对的展示", () => {
  it("状态、比例偏差与说明", () => {
    const cooling = pairStateView(pair({ state: PairState.COOLING, cooling_until: "1798268400000" }), "Asia/Shanghai");
    expect(cooling.text).toBe("已退回，暂不加仓");
    expect(cooling.hint).toContain("到 ");
    expect(pairStateView(pair({ state: undefined }), "UTC").text).toBe("取不到报价");
    expect(ratioText("1.989434")).toBe("1.989");
    expect(ratioText(undefined)).toBe("—");
    expect([feeText("7.5"), feeText("0"), feeText(undefined)]).toEqual(["-7.50", "0.00", "—"]);
    expect(ratioGap(pair())).toBeCloseTo(-0.0053, 4);
    expect(ratioGap(pair({ actual_ratio: undefined }))).toBeNull();
    expect(pairNote(pair({ other_fees: [{ asset: "BNB", amount: "0.01" }], note: "取不到现价" }))).toBe(
      "另有手续费 0.01 BNB，没有折算；取不到现价"
    );
  });
});

describe("配对页签", () => {
  beforeEach(() => {
    mocks.listPairs.mockReset();
  });
  afterEach(() => wrapper?.unmount());

  it("列出两条腿、比例和收益拆分，手续费显示成支出", async () => {
    const text = await mountTab([pair()]);
    expect(mocks.listPairs).toHaveBeenCalledWith("l-1");
    for (const part of [
      "ANUU-USDT",
      "ANT-USDT",
      "118.03",
      "-63.35",
      "正常",
      "1.989",
      "目标 2，差 -0.5%",
      "+3.20",
      "-1.05",
      "-7.50",
      "-5.35"
    ])
      expect(text).toContain(part);
  });

  it("算不出来的写“—”并说明原因，不能显示成 0", async () => {
    const text = await mountTab([pair({ spread: undefined, net: undefined, note: "ANUU-USDT-SWAP 取不到现价" })]);
    expect(text).toContain("—");
    expect(text).toContain("ANUU-USDT / ANT-USDT：ANUU-USDT-SWAP 取不到现价");
  });

  it("现货腿标出来；实盘不自动刷新，模拟盘每 30 秒刷新", async () => {
    vi.useFakeTimers();
    try {
      const spot = pair({ long: { instrument_id: "BTC-USDT-SPOT", position: "1", notional: "100" } });
      expect(await mountTab([spot], "prod")).toContain("BTC-USDT 现货");
      expect(wrapper.text()).toContain("不自动刷新");
      const opened = mocks.listPairs.mock.calls.length;
      await vi.advanceTimersByTimeAsync(120_000);
      expect(mocks.listPairs.mock.calls.length).toBe(opened);
      wrapper.unmount();
      await mountTab([spot], "paper");
      const paper = mocks.listPairs.mock.calls.length;
      await vi.advanceTimersByTimeAsync(60_000);
      expect(mocks.listPairs.mock.calls.length).toBeGreaterThan(paper);
    } finally {
      vi.useRealTimers();
    }
  });

  it("读取失败时说明", async () => {
    expect(await mountTab(new Error("超时"))).toContain("配对读取失败：超时");
  });
});
