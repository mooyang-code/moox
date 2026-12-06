import { flushPromises, mount } from "@vue/test-utils";
import ArcoVue from "@arco-design/web-vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { SUBJECT_CHANGE_EVENTS, eventSpaceId, keyEventLabel, keyEventsLogsQL } from "./key-events";

const api = vi.hoisted(() => ({ logCenterApi: { query: vi.fn() } }));
vi.mock("@/api/logcenter", () => api);
vi.mock("@/api/http", () => ({ serverNow: () => null }));
vi.mock("vue-router", () => ({ useRouter: () => ({ push: vi.fn() }) }));
import KeyEvents from "./index.vue";

Object.defineProperty(window, "matchMedia", {
  writable: true,
  value: vi.fn(() => ({ matches: false, addEventListener: vi.fn(), removeEventListener: vi.fn() }))
});

describe("关键事件的 LogsQL", () => {
  it("一个事件名用精确匹配，多个用 in，不给事件名查全部带事件名的日志", () => {
    expect(keyEventsLogsQL(["admin_login"])).toBe('event:="admin_login"');
    expect(keyEventsLogsQL(SUBJECT_CHANGE_EVENTS)).toBe('event:in("collector_subject_change", "collector_fetch_plan_applied")');
    expect(keyEventsLogsQL([])).toBe("event:*");
  });

  it("空间写成顶层的精确匹配；系统事件查空间字段为空的", () => {
    expect(keyEventsLogsQL(["collector_subject_change"], { spaceId: "crypto" })).toBe(
      'event:="collector_subject_change" space_id:="crypto"'
    );
    expect(keyEventsLogsQL([], { global: true })).toBe('event:* space_id:""');
    // 空间为空字符串时不加条件（不限空间）
    expect(keyEventsLogsQL([], { spaceId: "" })).toBe("event:*");
  });
});

describe("关键事件的显示", () => {
  it("事件名写中文，没有登记的原样显示；空间取字段 space_id", () => {
    expect(keyEventLabel("collector_subject_change")).toBe("标的变更");
    expect(keyEventLabel("admin_login")).toBe("登录");
    expect(keyEventLabel("trade_custom")).toBe("trade_custom");
    expect(eventSpaceId({ fields: { space_id: "crypto" } })).toBe("crypto");
    expect(eventSpaceId({})).toBe("");
  });
});

const page = (rows: unknown[], more = false) => ({ rows, has_more: more, next_cursor: rows.length ? "c-last" : "" });

describe("关键事件列表", () => {
  beforeEach(() => {
    api.logCenterApi.query.mockReset().mockResolvedValue(page([]));
    vi.useFakeTimers({ now: Date.UTC(2026, 11, 6, 10, 0, 0), toFake: ["Date"] });
  });
  afterEach(() => vi.useRealTimers());

  const mountEvents = (props: Record<string, unknown> = {}) =>
    mount(KeyEvents, { props: { spaceId: "crypto", ...props }, global: { plugins: [ArcoVue] } });

  it("不给时间范围时查最近 7 天，终点每次重新算（页签被缓存着也查得到新事件）", async () => {
    const wrapper = mountEvents({ events: SUBJECT_CHANGE_EVENTS });
    await flushPromises();
    const first = api.logCenterApi.query.mock.lastCall?.[0];
    expect(first).toMatchObject({
      start_at: String(Date.UTC(2026, 11, 6, 10, 0, 0) - 7 * 24 * 3600_000),
      end_at: String(Date.UTC(2026, 11, 6, 10, 0, 0)),
      logsql: 'event:in("collector_subject_change", "collector_fetch_plan_applied") space_id:="crypto"',
      order: "desc"
    });

    // 时间往后走 10 分钟再查：终点必须跟着走，否则这 10 分钟里的事件永远查不到。
    vi.setSystemTime(Date.UTC(2026, 11, 6, 10, 10, 0));
    await (wrapper.vm as unknown as { reload: () => Promise<void> }).reload();
    await flushPromises();
    expect(api.logCenterApi.query.mock.lastCall?.[0]).toMatchObject({
      start_at: String(Date.UTC(2026, 11, 6, 10, 10, 0) - 7 * 24 * 3600_000),
      end_at: String(Date.UTC(2026, 11, 6, 10, 10, 0))
    });
    wrapper.unmount();
  });

  it("选事件名、选时间范围各只发一次请求，时间范围按选择的区间传", async () => {
    const wrapper = mountEvents({ showFilters: true });
    await flushPromises();
    const base = api.logCenterApi.query.mock.calls.length;

    const select = wrapper.findComponent({ name: "Select" });
    select.vm.$emit("update:modelValue", "admin_login");
    select.vm.$emit("change", "admin_login");
    await flushPromises();
    expect(api.logCenterApi.query.mock.calls.length).toBe(base + 1);
    expect(api.logCenterApi.query.mock.lastCall?.[0]).toMatchObject({ logsql: 'event:="admin_login" space_id:="crypto"' });

    wrapper
      .findComponent({ name: "ZonedRangePicker" })
      .vm.$emit("update:modelValue", [Date.UTC(2026, 9, 1), Date.UTC(2026, 9, 2)]);
    await flushPromises();
    expect(api.logCenterApi.query.mock.calls.length).toBe(base + 2);
    expect(api.logCenterApi.query.mock.lastCall?.[0]).toMatchObject({
      start_at: String(Date.UTC(2026, 9, 1)),
      end_at: String(Date.UTC(2026, 9, 2))
    });
    wrapper.unmount();
  });

  it("读取失败时显示原因和重试，重试成功后清掉", async () => {
    api.logCenterApi.query.mockRejectedValueOnce(new Error("日志中心不可用"));
    const wrapper = mountEvents();
    await flushPromises();
    expect(wrapper.text()).toContain("关键事件读取失败：日志中心不可用");

    await wrapper
      .findAll("button")
      .find(item => item.text() === "重试")!
      .trigger("click");
    await flushPromises();
    expect(wrapper.text()).not.toContain("关键事件读取失败");
    wrapper.unmount();
  });

  it("翻页接着用当次查询的条件与时间范围，成功后清掉上一次的报错", async () => {
    api.logCenterApi.query
      .mockReset()
      .mockResolvedValueOnce(page([{ cursor: "c1", event: "admin_login", message: "登录" }], true));
    const wrapper = mountEvents({ events: ["admin_login"] });
    await flushPromises();
    const firstCall = api.logCenterApi.query.mock.lastCall?.[0];

    // 翻页期间时间已经往后走，但翻页必须沿用当次查询的区间，否则与游标接不上。
    vi.setSystemTime(Date.UTC(2026, 11, 6, 10, 30, 0));
    api.logCenterApi.query.mockRejectedValueOnce(new Error("超时"));
    const more = wrapper.findAll("button").find(item => item.text() === "加载更早的事件")!;
    await more.trigger("click");
    await flushPromises();
    expect(wrapper.text()).toContain("关键事件读取失败：超时");
    expect(api.logCenterApi.query.mock.lastCall?.[0]).toMatchObject({
      start_at: firstCall?.start_at,
      end_at: firstCall?.end_at,
      logsql: firstCall?.logsql,
      cursor: "c-last"
    });

    api.logCenterApi.query.mockResolvedValueOnce(page([{ cursor: "c2", event: "admin_login", message: "登录" }]));
    await wrapper
      .findAll("button")
      .find(item => item.text() === "加载更早的事件")!
      .trigger("click");
    await flushPromises();
    expect(wrapper.text()).not.toContain("关键事件读取失败");
    wrapper.unmount();
  });
});
