import { flushPromises, mount } from "@vue/test-utils";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { defineComponent, ref } from "vue";
import type { LogQueryReq, LogQueryRsp } from "@/api/logcenter";
import { LIVE_LAG_MS } from "./logs-model";

const mocks = vi.hoisted(() => ({
  query: vi.fn(),
  hits: vi.fn(),
  facets: vi.fn(),
  listAllDeployments: vi.fn(),
  nowMs: 1_700_000_000_000
}));

vi.mock("vue-router", () => ({
  useRoute: () => ({ path: "/ops/logs", query: {} }),
  useRouter: () => ({ replace: vi.fn() })
}));
vi.mock("@/api/admin/sysdeploy", () => ({ listAllDeployments: mocks.listAllDeployments }));
vi.mock("@/api/http", () => ({
  errorMessage: (err: unknown, fallback: string) => (err instanceof Error ? err.message : fallback),
  serverNow: () => mocks.nowMs
}));
vi.mock("@/api/logcenter", () => ({
  logCenterApi: {
    query: mocks.query,
    hits: mocks.hits,
    facets: mocks.facets
  }
}));
vi.mock("@/hooks/useDisplayZone", () => ({ useDisplayZone: () => ref("UTC") }));

import SearchTab from "./search-tab.vue";

const SwitchStub = defineComponent({
  props: ["modelValue", "disabled"],
  emits: ["update:modelValue", "change"],
  template:
    '<input type="checkbox" :checked="modelValue" :disabled="disabled" @change="$emit(\'update:modelValue\', $event.target.checked); $emit(\'change\', $event.target.checked)" />'
});

const stubs = {
  FacetsPanel: { template: "<div />" },
  ZonedRangePicker: { template: "<div />" },
  "a-select": { props: ["modelValue"], template: "<div><slot /></div>" },
  "a-option": { template: "<span />" },
  "a-switch": SwitchStub,
  "a-button": { template: "<button><slot /></button>" },
  "a-input": { template: "<input />" },
  "a-textarea": { template: "<textarea />" },
  "a-alert": { template: "<div class='alert'><slot /></div>" },
  "a-drawer": { template: "<div />" }
};

describe("SearchTab live polling watermark", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    mocks.nowMs = 1_700_000_000_000;
    mocks.listAllDeployments.mockReset().mockResolvedValue([]);
    mocks.hits.mockReset().mockResolvedValue({ buckets: [], total: 0 });
    mocks.facets.mockReset().mockResolvedValue({ facets: [] });
    mocks.query.mockReset().mockResolvedValue({ rows: [], has_more: false } as LogQueryRsp);
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it("大窗口开启实时：无新匹配行时按 !has_more 推进扫描起点且不重扫历史；has_more 为真时不跳过未取完日志，取完后清空旧游标", async () => {
    const wrapper = mount(SearchTab, { global: { stubs } });
    await flushPromises();

    // 打开“实时”开关：重新查询首屏（窗口终点为 t0 - LIVE_LAG_MS），首屏返回 0 行
    const t0 = mocks.nowMs;
    const switches = wrapper.findAll('input[type="checkbox"]');
    const liveSwitch = switches[switches.length - 1];
    mocks.query.mockClear();
    mocks.query.mockResolvedValueOnce({ rows: [], has_more: false } as LogQueryRsp);
    await liveSwitch.setValue(true);
    await flushPromises();

    expect(mocks.query).toHaveBeenCalledTimes(1);
    const initialReq = mocks.query.mock.calls[0][0] as LogQueryReq;
    const initialEnd = t0 - LIVE_LAG_MS;
    expect(initialReq.end_at).toBe(String(initialEnd));
    expect(Number(initialReq.start_at)).toBe(initialEnd - 60 * 60_000);

    // 第 1 次实时轮询（t0 + 2s）：只扫 [initialEnd, initialEnd + 2000)，返回 0 行且 !has_more -> 水位推进到 initialEnd + 2000
    mocks.nowMs = t0 + 2000;
    mocks.query.mockResolvedValueOnce({ rows: [], has_more: false } as LogQueryRsp);
    await vi.advanceTimersByTimeAsync(2000);
    await flushPromises();

    const poll1 = mocks.query.mock.calls[1][0] as LogQueryReq;
    expect(poll1.start_at).toBe(String(initialEnd));
    expect(poll1.end_at).toBe(String(initialEnd + 2000));
    expect(poll1.order).toBe("asc");
    expect(poll1.cursor).toBeUndefined();

    // 第 2 次实时轮询（t0 + 4s）：扫描起点应已推进到 initialEnd + 2000（不重扫 1h 历史！）
    // 本次模拟突发返回 2 行且 has_more: true
    mocks.nowMs = t0 + 4000;
    const burstAt = initialEnd + 2500;
    mocks.query.mockResolvedValueOnce({
      rows: [
        { cursor: "c1", logged_at: String(burstAt), level: "error", message: "burst-1" },
        { cursor: "c2", logged_at: String(burstAt), level: "error", message: "burst-2" }
      ],
      has_more: true
    } as LogQueryRsp);
    await vi.advanceTimersByTimeAsync(2000);
    await flushPromises();

    const poll2 = mocks.query.mock.calls[2][0] as LogQueryReq;
    expect(poll2.start_at).toBe(String(initialEnd + 2000));
    expect(poll2.end_at).toBe(String(initialEnd + 4000));
    expect(poll2.cursor).toBeUndefined();

    // 第 3 次实时轮询（t0 + 6s）：上次 has_more=true，绝不跳过到 initialEnd+4000，应从 burstAt + cursor="c2" 续扫
    mocks.nowMs = t0 + 6000;
    mocks.query.mockResolvedValueOnce({
      rows: [{ cursor: "c3", logged_at: String(burstAt + 100), level: "error", message: "burst-3" }],
      has_more: false
    } as LogQueryRsp);
    await vi.advanceTimersByTimeAsync(2000);
    await flushPromises();

    const poll3 = mocks.query.mock.calls[3][0] as LogQueryReq;
    expect(poll3.start_at).toBe(String(burstAt));
    expect(poll3.end_at).toBe(String(initialEnd + 6000));
    expect(poll3.cursor).toBe("c2");

    // 第 4 次实时轮询（t0 + 8s）：上次 !has_more，起点推进到 initialEnd + 6000 且旧游标已清空
    mocks.nowMs = t0 + 8000;
    mocks.query.mockResolvedValueOnce({ rows: [], has_more: false } as LogQueryRsp);
    await vi.advanceTimersByTimeAsync(2000);
    await flushPromises();

    const poll4 = mocks.query.mock.calls[4][0] as LogQueryReq;
    expect(poll4.start_at).toBe(String(initialEnd + 6000));
    expect(poll4.end_at).toBe(String(initialEnd + 8000));
    expect(poll4.cursor).toBeUndefined();

    // 列表顺序为最新在前，且无重复无遗漏
    const rowTexts = wrapper.findAll("tbody tr.logs-row").map(tr => tr.text());
    expect(rowTexts).toHaveLength(3);
    expect(rowTexts[0]).toContain("burst-3");
    expect(rowTexts[1]).toContain("burst-2");
    expect(rowTexts[2]).toContain("burst-1");

    wrapper.unmount();
  });
});
