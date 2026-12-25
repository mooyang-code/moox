import { flushPromises, mount, type VueWrapper } from "@vue/test-utils";
import ArcoVue from "@arco-design/web-vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { defineComponent, h, ref } from "vue";
import type { LogicalAccount, OperatorAction, Order, TradingAccount } from "@/api/trade";

const mocks = vi.hoisted(() => ({
  getExecutionCapabilities: vi.fn(),
  listTradableInstruments: vi.fn(),
  getInstrumentQuote: vi.fn(),
  submitOrder: vi.fn(),
  getOperatorAction: vi.fn(),
  getOrder: vi.fn()
}));
vi.mock("@/api/trade", async () => ({
  ...(await vi.importActual<typeof import("@/api/trade")>("@/api/trade")),
  ...mocks
}));
import { useActionTracker, type ActionTracker } from "./action-tracker";
import OrderDialog from "./order-dialog.vue";
import type { PositionSnapshot } from "../shared/position-snapshot";
import { RequestError } from "@/api/http";

// 交易服务的业务失败：消息就是 ret_info.msg，响应体原样带上
const tradeFailure = (response: { ret_info: { code: number; msg: string } } & Record<string, unknown>) =>
  new RequestError(response.ret_info.msg, response);

Object.defineProperty(window, "matchMedia", {
  writable: true,
  value: vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
});

interface DialogVM {
  manualForm: Record<string, unknown>;
  visible: boolean;
  openManual(accountId: string, instrumentId?: string): void;
  submitManual(): Promise<boolean>;
}

let wrapper: VueWrapper;
let tracker: ActionTracker;
let dialog: DialogVM;
let logicalRef = ref<LogicalAccount>();
let submitted = 0;
/** 账户 A 持有 0.6 个永续空仓。 */
const snapshot = {
  swapPositions: [
    { trading_account_id: "account", instrument_id: "BTC-USDT-SWAP", market_type: "swap", signed_quantity: "-0.6" }
  ],
  // 现货 BTC 有 0.5 被挂单占用、带卖不出的零头；SOL 全部不可卖
  spotHoldings: [
    {
      trading_account_id: "account",
      instrument_id: "BTC-USDT-SPOT",
      market_type: "spot",
      signed_quantity: "1.5004",
      sellable: "1.0004"
    },
    { trading_account_id: "account", instrument_id: "SOL-USDT-SPOT", market_type: "spot", signed_quantity: "3", sellable: "0" }
  ]
} as unknown as PositionSnapshot;

const accepted = () => ({
  ret_info: { code: 0, msg: "" },
  action: {
    action_id: "action",
    logical_account_id: "logical",
    action_type: "MANUAL_ORDER",
    status: "RUNNING",
    result: { order_id: "order" }
  } as OperatorAction,
  order: { order_id: "order", state: "PENDING" } as Order
});

function makeLogical(extra: Partial<LogicalAccount> = {}) {
  return {
    logical_account_id: "logical",
    name: "Paper",
    control_mode: 2,
    execution_mode: 1,
    markets: ["spot"],
    automation_state: "PAUSED",
    ready: true,
    members: [{ trading_account_id: "account", enabled: true, priority: 0 }],
    ...extra
  } as LogicalAccount;
}

async function openEntry(env: "paper" | "prod" = "paper", instrumentId = "BTC-USDT-SPOT") {
  const accounts = new Map([
    ["account", { trading_account_id: "account", name: "A", markets: ["spot", "swap"] } as TradingAccount]
  ]);
  const Harness = defineComponent({
    setup(_, { expose }) {
      tracker = useActionTracker({ logicalAccountId: () => logicalRef.value?.logical_account_id, onChanged: () => undefined });
      const inner = ref<DialogVM>();
      expose({ inner });
      return () =>
        h(OrderDialog as never, {
          ref: inner,
          logical: logicalRef.value,
          accounts,
          snapshot,
          env,
          tracker,
          onSubmitted: () => (submitted += 1)
        });
    }
  });
  wrapper = mount(Harness, { global: { plugins: [ArcoVue] } });
  await flushPromises();
  dialog = (wrapper.vm as unknown as { inner: DialogVM }).inner;
  dialog.openManual("account");
  await flushPromises();
  Object.assign(dialog.manualForm, {
    action_id: "action",
    client_order_id: "client",
    instrument_id: instrumentId,
    quantity: "0.01",
    reason: "test",
    // 选择器给的是毫秒时刻（已按空间时区换算）
    deadline_at: Date.parse("2030-01-01T12:00:00Z")
  });
  return dialog;
}

beforeEach(() => {
  vi.useFakeTimers();
  submitted = 0;
  mocks.getInstrumentQuote.mockReset().mockResolvedValue({ bid: "60000", ask: "60100", last: "60050", halted: false });
  logicalRef = ref(makeLogical());
  mocks.listTradableInstruments.mockReset().mockResolvedValue({ instruments: [] });
  mocks.getExecutionCapabilities
    .mockReset()
    .mockResolvedValue({ capabilities: { can_place_order: true, order_types: [1, 2], fill_policies: [1, 2, 3] } });
  mocks.submitOrder.mockReset().mockResolvedValue(accepted());
  mocks.getOperatorAction.mockReset().mockResolvedValue({ action: accepted().action });
  mocks.getOrder.mockReset().mockResolvedValue({ order: accepted().order });
});
afterEach(() => {
  wrapper?.unmount();
  vi.useRealTimers();
  document.body.innerHTML = "";
});

describe("下单对话框", () => {
  it("读取下单能力失败时在对话框里写明原因，重试成功后清掉", async () => {
    mocks.getExecutionCapabilities.mockRejectedValueOnce(new Error("交易服务不可用"));
    await openEntry();
    expect(document.body.textContent).toContain("读取这个执行账户的下单能力失败：交易服务不可用");
    const retry = [...document.querySelectorAll<HTMLButtonElement>("button")].find(item => item.textContent?.trim() === "重试");
    retry?.click();
    await flushPromises();
    expect(document.body.textContent).not.toContain("读取这个执行账户的下单能力失败");
  });

  it("自主下单带绝对截止时间，页面不提示接管；请求带组合和标的所在市场", async () => {
    const vm = await openEntry();
    expect(document.body.textContent).not.toContain("提交前会暂停整个组合账户");
    expect(await vm.submitManual()).toBe(true);
    expect(mocks.submitOrder).toHaveBeenCalledWith(
      expect.objectContaining({
        logical_account_id: "logical",
        action_id: "action",
        client_order_id: "client",
        market_type: "spot",
        deadline_at: String(Date.parse("2030-01-01T12:00:00Z"))
      })
    );
    expect(tracker.submittedOrder.value?.state).toBe("PENDING");
    expect(submitted).toBe(1);
  });

  it("策略驱动的接管下单要明说，永续订单带市场、不传冗余 position_side", async () => {
    logicalRef.value = makeLogical({ control_mode: 1, markets: ["spot", "swap"] });
    const vm = await openEntry("paper", "BTC-USDT-SWAP");
    expect(document.body.textContent).toContain("接管并下单");
    await vm.submitManual();
    // 和自主下单是同一个接口，要不要先暂停由后端按控制模式决定
    expect(mocks.submitOrder).toHaveBeenCalledWith(
      expect.objectContaining({ logical_account_id: "logical", market_type: "swap" })
    );
    expect(mocks.submitOrder.mock.calls[0][0]).not.toHaveProperty("position_side");
  });

  it("响应码非零时保留操作编号，查询暂时失败也继续轮询", async () => {
    const vm = await openEntry();
    mocks.submitOrder.mockRejectedValueOnce(tradeFailure({ ...accepted(), ret_info: { code: 9, msg: "price timeout" } }));
    mocks.getOperatorAction.mockRejectedValueOnce(new Error("query timeout"));
    expect(await vm.submitManual()).toBe(false);
    expect(tracker.action.value?.action_id).toBe("action");
    await vi.advanceTimersByTimeAsync(3100);
    expect(mocks.getOperatorAction.mock.calls.length).toBeGreaterThanOrEqual(2);
    expect(tracker.action.value?.status).toBe("RUNNING");
  });

  it("传输状态不明时冻结原请求，重新打开对话框后原样重试", async () => {
    const vm = await openEntry();
    mocks.submitOrder.mockRejectedValueOnce(new Error("network timeout"));
    expect(await vm.submitManual()).toBe(false);
    const first = mocks.submitOrder.mock.calls[0][0];
    vm.visible = false;
    vm.openManual("account");
    await flushPromises();
    expect(vm.manualForm.action_id).toBe("action");
    expect(vm.manualForm.client_order_id).toBe("client");
    await vm.submitManual();
    expect(mocks.submitOrder.mock.calls[1][0]).toEqual(first);
  });

  it("动作处理完成后继续查订单直到结束", async () => {
    const vm = await openEntry();
    const completed = { ...accepted().action, status: "COMPLETED" };
    mocks.submitOrder.mockResolvedValueOnce({ ...accepted(), action: completed, order: { order_id: "order", state: "OPEN" } });
    mocks.getOperatorAction.mockResolvedValue({ action: completed });
    mocks.getOrder
      .mockResolvedValueOnce({ order: { order_id: "order", state: "OPEN" } })
      .mockResolvedValue({ order: { order_id: "order", state: "FILLED" } });
    await vm.submitManual();
    await vi.advanceTimersByTimeAsync(3100);
    expect(mocks.getOrder).toHaveBeenCalledTimes(2);
    expect(tracker.submittedOrder.value?.state).toBe("FILLED");
    await vi.advanceTimersByTimeAsync(3100);
    expect(mocks.getOrder).toHaveBeenCalledTimes(2);
  });

  it("不会把上一笔人工订单挂到清仓动作上", async () => {
    const vm = await openEntry();
    await vm.submitManual();
    mocks.getOperatorAction.mockResolvedValue({
      action: { action_id: "flatten", action_type: "FLATTEN", status: "COMPLETED", result: { account_statuses: [] } }
    });
    tracker.start("flatten");
    await vi.advanceTimersByTimeAsync(1600);
    expect(mocks.getOrder).not.toHaveBeenCalled();
    expect(tracker.submittedOrder.value).toBeNull();
  });

  it.each([1, 2, 3, 5, 14, 15, 19])("明确被拒绝的请求可以修改后重填，不轮询（%s）", async code => {
    const vm = await openEntry();
    mocks.submitOrder.mockRejectedValueOnce(tradeFailure({ ret_info: { code, msg: "request rejected" } }));
    expect(await vm.submitManual()).toBe(false);
    await vi.advanceTimersByTimeAsync(1600);
    expect(mocks.getOperatorAction).not.toHaveBeenCalled();
    vm.manualForm.quantity = "0.02";
    await vm.submitManual();
    expect(mocks.submitOrder.mock.calls[1][0].quantity).toBe("0.02");
    expect(mocks.submitOrder.mock.calls[1][0].action_id).toBe("action");
  });

  it("切换到另一个组合后，迟到的失败响应不再影响页面", async () => {
    const vm = await openEntry();
    let reject!: (error: unknown) => void;
    mocks.submitOrder.mockImplementationOnce(
      () =>
        new Promise((_resolve, fail) => {
          reject = fail;
        })
    );
    const submitting = vm.submitManual();
    logicalRef.value = makeLogical({ logical_account_id: "another" });
    reject(tradeFailure({ ...accepted(), ret_info: { code: 4, msg: "late timeout" } }));
    await submitting;
    expect(tracker.action.value).toBeNull();
    await vi.advanceTimersByTimeAsync(1600);
    expect(mocks.getOperatorAction).not.toHaveBeenCalled();
  });

  it("策略驱动的接管下单还没有子订单时继续跟踪操作", async () => {
    logicalRef.value = makeLogical({ control_mode: 1 });
    const vm = await openEntry();
    const deferredAction = { ...accepted().action, action_type: "MANUAL_ORDER", result: undefined };
    mocks.submitOrder.mockResolvedValue({ ret_info: { code: 0 }, action: deferredAction });
    mocks.getOperatorAction.mockResolvedValue({ action: deferredAction });
    await vm.submitManual();
    await vi.advanceTimersByTimeAsync(1600);
    expect(tracker.action.value?.status).toBe("RUNNING");
    expect(tracker.submittedOrder.value).toBeNull();
    expect(mocks.getOrder).not.toHaveBeenCalled();
    expect(mocks.getOperatorAction).toHaveBeenCalledWith("action");
  });

  it("生产环境要输入组合名称才能提交", async () => {
    await openEntry("prod");
    expect(document.body.textContent).toContain("输入组合名称「Paper」确认");
    expect(document.body.textContent).toContain("真实资金");
  });

  it("生产环境在输入组合名称上方显示订单摘要，模拟盘不显示", async () => {
    await openEntry("prod", "BTC-USDT-SWAP");
    Object.assign(dialog.manualForm, { side: 2, order_type: 2, limit_price: "60000" });
    await flushPromises();
    expect(document.querySelector(".order-summary")?.textContent).toBe(
      "本次订单：卖出 BTC-USDT · 永续 0.01，限价 60000，执行账户 A"
    );
    wrapper.unmount();
    document.body.innerHTML = "";
    await openEntry("paper");
    expect(document.body.textContent).not.toContain("本次订单");
  });

  it("行内下单预填方向和数量", async () => {
    const accounts = new Map([
      ["account", { trading_account_id: "account", name: "A", markets: ["spot", "swap"] } as TradingAccount]
    ]);
    const Harness = defineComponent({
      setup(_, { expose }) {
        tracker = useActionTracker({ logicalAccountId: () => logicalRef.value?.logical_account_id, onChanged: () => undefined });
        const inner = ref<DialogVM & { open(instrumentId?: string, accountId?: string, prefill?: object): void }>();
        expose({ inner });
        return () =>
          h(OrderDialog as never, { ref: inner, logical: logicalRef.value, accounts, snapshot, env: "paper", tracker });
      }
    });
    wrapper = mount(Harness, { global: { plugins: [ArcoVue] } });
    await flushPromises();
    const vm = (
      wrapper.vm as unknown as {
        inner: { open: (a?: string, b?: string, c?: object) => void; manualForm: Record<string, unknown> };
      }
    ).inner;
    vm.open("BTC-USDT-SWAP", "account", { side: 2, quantity: "0.6" });
    await flushPromises();
    expect(vm.manualForm).toMatchObject({ instrument_id: "BTC-USDT-SWAP", side: 2, quantity: "0.6" });
  });

  it("平仓按所选账户的持仓填方向和数量；按金额填时换算成步长的整数倍，并写出占权益多少", async () => {
    mocks.listTradableInstruments.mockResolvedValue({
      instruments: [
        { instrument_id: "BTC-USDT-SWAP", quantity_step: "0.001", min_quantity: "0.001", min_notional: "5", price_tick: "0.1" }
      ]
    });
    logicalRef.value = makeLogical({ total_equity: "10000", settlement_asset: "USDT", control_mode: 2 });
    await openEntry("paper", "BTC-USDT-SWAP");
    await flushPromises();
    expect(document.body.textContent).toContain("当前持仓 -0.6");
    const link = (text: string) =>
      [...document.querySelectorAll<HTMLElement>(".arco-link")].find(item => item.textContent?.trim() === text);
    link("平仓")!.click();
    await flushPromises();
    expect(dialog.manualForm).toMatchObject({ side: 1, quantity: "0.6", reason: "test" });

    link("按金额")!.click();
    await flushPromises();
    const input = document.querySelector<HTMLInputElement>('input[aria-label="金额"], [aria-label="金额"] input')!;
    input.value = "1000";
    input.dispatchEvent(new Event("input"));
    await flushPromises();
    // 买入按卖一 60100 换算：1000 ÷ 60100 = 0.01663…，向下取到步长 0.001
    expect(dialog.manualForm.quantity).toBe("0.016");
    expect(document.body.textContent).toContain("数量 0.016，约 961.60 USDT，占权益 9.6%");
  });

  it("现货平仓只填可卖的部分并按步长去掉零头；没有可卖的留空并说明", async () => {
    mocks.listTradableInstruments.mockResolvedValue({
      instruments: ["BTC-USDT-SPOT", "SOL-USDT-SPOT"].map(id => ({
        instrument_id: id,
        quantity_step: "0.001",
        min_quantity: "0.001",
        min_notional: "5",
        price_tick: "0.1"
      }))
    });
    await openEntry("paper", "BTC-USDT-SPOT");
    await flushPromises();
    const close = () =>
      [...document.querySelectorAll<HTMLElement>(".arco-link")].find(item => item.textContent?.trim() === "平仓")!.click();
    close();
    expect(dialog.manualForm).toMatchObject({ side: 2, quantity: "1" });

    dialog.manualForm.instrument_id = "SOL-USDT-SPOT";
    await flushPromises();
    close();
    await flushPromises();
    expect(dialog.manualForm).toMatchObject({ side: 2, quantity: "" });
    expect(document.body.textContent).toContain("现在没有可以卖出的数量");
  });

  it("按金额下单结果不明后重开弹窗，报价变了也不改原请求的数量", async () => {
    mocks.listTradableInstruments.mockResolvedValue({
      instruments: [{ instrument_id: "BTC-USDT-SPOT", quantity_step: "0.001", min_quantity: "0.001" }]
    });
    const vm = await openEntry("paper", "BTC-USDT-SPOT");
    await flushPromises();
    [...document.querySelectorAll<HTMLElement>(".arco-link")].find(item => item.textContent?.trim() === "按金额")!.click();
    await flushPromises();
    const input = document.querySelector<HTMLInputElement>('input[aria-label="金额"], [aria-label="金额"] input')!;
    input.value = "1000";
    input.dispatchEvent(new Event("input"));
    await flushPromises();
    expect(vm.manualForm.quantity).toBe("0.016");
    mocks.submitOrder.mockRejectedValueOnce(new Error("network timeout"));
    expect(await vm.submitManual()).toBe(false);

    vm.visible = false;
    await flushPromises();
    mocks.getInstrumentQuote.mockResolvedValue({ bid: "50000", ask: "50000", last: "50000", halted: false });
    vm.openManual("account");
    await flushPromises();
    expect(vm.manualForm.quantity).toBe("0.016");
    await vm.submitManual();
    expect(mocks.submitOrder.mock.calls[1][0]).toEqual(mocks.submitOrder.mock.calls[0][0]);
  });

  it("换标的后不留上一个标的的限价和数量", async () => {
    mocks.listTradableInstruments.mockResolvedValue({
      instruments: ["BTC-USDT-SPOT", "SOL-USDT-SPOT"].map(id => ({ instrument_id: id, quantity_step: "0.001" }))
    });
    await openEntry("paper", "BTC-USDT-SPOT");
    Object.assign(dialog.manualForm, { order_type: 2, limit_price: "60000", quantity: "0.5" });
    await flushPromises();
    wrapper
      .findAllComponents({ name: "Select" })
      .find(item => item.props("placeholder") === "搜索交易标的")!
      .vm.$emit("change", "SOL-USDT-SPOT");
    await flushPromises();
    expect(dialog.manualForm).toMatchObject({ limit_price: "", quantity: "" });
  });
});
