import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { ReplayBar } from "@/api/strategy/types";

const chartMocks = vi.hoisted(() => ({
  specs: [] as any[],
  instances: [] as any[],
  nextUpdatePromise: null as Promise<void> | null,
  failNextImport: false,
  failNextUpdate: false,
  failNextRender: false
}));

vi.mock("@visactor/vchart", () => ({
  get default() {
    if (chartMocks.failNextImport) {
      chartMocks.failNextImport = false;
      throw new Error("chunk load failed");
    }
    return class {
      constructor(spec: any) {
        chartMocks.specs.push(spec);
        chartMocks.instances.push(this);
      }
      renderSync = vi.fn(() => {
        if (chartMocks.failNextRender) {
          chartMocks.failNextRender = false;
          throw new Error("render boom");
        }
      });
      updateData = vi.fn(() => {
        if (chartMocks.failNextUpdate) {
          chartMocks.failNextUpdate = false;
          return Promise.reject(new Error("update boom"));
        }
        if (chartMocks.nextUpdatePromise) {
          const pending = chartMocks.nextUpdatePromise;
          chartMocks.nextUpdatePromise = null;
          return pending;
        }
        return Promise.resolve();
      });
      release = vi.fn();
    };
  }
}));

import ReplayCharts from "./replay-charts.vue";

function makeBar(ts: string, equity: number, barReturn: number, spot = 0.5, swap = 0, swapGross = 0): ReplayBar {
  return {
    bar_end_time: ts,
    status: "ok",
    targets: [],
    positions_json: "{}",
    summary_json: "{}",
    params_json: "{}",
    bar_return: barReturn,
    equity,
    turnover: 0.1,
    fee: 0.001,
    spot_value: spot,
    swap_value: swap,
    swap_gross_value: swapGross,
    holdings: 1,
    frozen: 0,
    skip_reason: "",
    unfilled: 0,
    liquidated: 0
  };
}

describe("ReplayCharts 多维诊断图表", () => {
  beforeEach(() => {
    chartMocks.specs.length = 0;
    chartMocks.instances.length = 0;
    chartMocks.nextUpdatePromise = null;
    chartMocks.failNextImport = false;
    chartMocks.failNextUpdate = false;
    chartMocks.failNextRender = false;
  });

  it("默认渲染双轴权益与仓位图（图例名“权益”），轮询追加数据时增量 updateData 不重建，切换 replayId 时重建", async () => {
    const initial = [
      makeBar("2026-09-01T01:00:00Z", 1.0, 0.0, 0.5, -0.2, 1.4),
      makeBar("2026-09-01T02:00:00Z", 1.1, 0.1, 0.55, 0.1, 1.8)
    ];
    const wrapper = mount(ReplayCharts, {
      props: { replayId: "r1", bars: initial, usesSwap: true, zone: "UTC", initialEquity: 1 },
      global: { stubs: { "a-empty": true } }
    });
    await flushPromises();

    expect(chartMocks.instances).toHaveLength(1);
    expect(chartMocks.specs[0].type).toBe("common");
    expect(chartMocks.specs[0].series[0].name).toBe("权益");
    expect(chartMocks.specs[0].axes[2].title.text).toBe("敞口率");

    await wrapper.setProps({
      bars: [...initial, makeBar("2026-09-01T03:00:00Z", 1.05, -0.0455, 0.5, 0, 1.6)]
    });
    await flushPromises();

    expect(chartMocks.instances).toHaveLength(1);
    expect(chartMocks.instances[0].updateData).toHaveBeenCalledWith("equity", expect.any(Array));
    expect(chartMocks.instances[0].updateData).toHaveBeenCalledWith("exposure", expect.any(Array));

    // 切换回放 ID 时释放旧实例并重建
    await wrapper.setProps({ replayId: "r2", usesSwap: false });
    await flushPromises();
    expect(chartMocks.instances[0].release).toHaveBeenCalled();
    expect(chartMocks.instances).toHaveLength(2);
    expect(chartMocks.specs[1].axes[2].title.text).toBe("仓位利用率");

    wrapper.unmount();
    expect(chartMocks.instances[1].release).toHaveBeenCalled();
  });

  it("支持切换水下回撤与收益分布 Tab、dimension tooltip、越界标线裁切、爆仓截断与过滤空态", async () => {
    const sample = [
      makeBar("2026-09-01T01:00:00Z", 1.0, 0.0),
      makeBar("2026-09-01T02:00:00Z", 1.2, 0.2),
      makeBar("2026-09-01T03:00:00Z", 0.9, -0.25),
      makeBar("2026-09-01T04:00:00Z", 0.0, -1.0),
      makeBar("2026-09-01T05:00:00Z", 0.0, 0.0)
    ];
    const wrapper = mount(ReplayCharts, {
      props: {
        replayId: "r1",
        bars: sample,
        usesSwap: false,
        zone: "UTC",
        initialEquity: 1,
        bankruptAt: "2026-09-01T04:00:00Z"
      },
      global: { stubs: { "a-empty": { props: ["description"], template: "<div class='empty'>{{ description }}</div>" } } }
    });
    await flushPromises();

    const tabButtons = wrapper.findAll("button.chart-tab");
    await tabButtons[1].trigger("click");
    await flushPromises();
    expect(chartMocks.specs[chartMocks.specs.length - 1].type).toBe("area");
    expect(wrapper.find(".chart").attributes("aria-label")).toContain("最大回撤 100.00%");

    await tabButtons[2].trigger("click");
    await flushPromises();
    const histSpec = chartMocks.specs[chartMocks.specs.length - 1];
    expect(histSpec.type).toBe("histogram");
    expect(histSpec.tooltip.dimension.title.value({ start: -0.01, end: 0.01 })).toBe("-1.00% ~ 1.00%");
    expect(histSpec.tooltip.dimension.content[0].value({ count: 3 })).toBe("3");
    for (const line of histSpec.markLine) {
      expect(line.clip).toBe(true);
      expect(line.label.confine).toBe(true);
    }
    // 第 5 根在 bankruptAt 之后被截断，因此总样本为 4 期（平 1 期）
    expect(wrapper.text()).toContain("样本 4 期");

    await wrapper.find("input[type='checkbox']").setValue(true);
    await flushPromises();
    expect(wrapper.text()).toContain("样本 3 期");

    // 全零收益开启过滤后展示空态并释放图表
    await wrapper.setProps({ bars: [makeBar("2026-09-01T01:00:00Z", 1.0, 0.0)], bankruptAt: "" });
    await flushPromises();
    expect(wrapper.find(".empty").text()).toContain("过滤零收益/空仓期后暂无样本");
    wrapper.unmount();
  });

  it("双轴增量 updateData 挂起期间卸载不会向空实例继续写 exposure", async () => {
    const initial = [makeBar("2026-09-01T01:00:00Z", 1.0, 0.0)];
    const wrapper = mount(ReplayCharts, {
      props: { replayId: "r1", bars: initial, usesSwap: false, zone: "UTC" },
      global: { stubs: { "a-empty": true } }
    });
    await flushPromises();

    let resolveFirst!: () => void;
    chartMocks.nextUpdatePromise = new Promise<void>(resolve => {
      resolveFirst = resolve;
    });

    await wrapper.setProps({ bars: [...initial, makeBar("2026-09-01T02:00:00Z", 1.1, 0.1)] });
    await Promise.resolve();
    wrapper.unmount();
    resolveFirst();
    await flushPromises();

    // 第一次 updateData("equity") 调用后即卸载，不再调用 updateData("exposure")
    expect(chartMocks.instances[0].updateData).toHaveBeenCalledTimes(1);
    expect(chartMocks.instances[0].updateData).toHaveBeenCalledWith("equity", expect.any(Array));
  });

  it("图表库首次加载失败后清空缓存并允许重试成功，updateData 与 renderSync 异常时释放实例并恢复", async () => {
    const errorSpy = vi.spyOn(console, "error").mockImplementation(() => undefined);
    try {
      // 1) 独立模块实例验证首次加载失败不锁死后续重试
      vi.resetModules();
      chartMocks.failNextImport = true;
      const { default: FreshReplayCharts } = await import("./replay-charts.vue");
      const initial = [makeBar("2026-09-01T01:00:00Z", 1.0, 0.0)];
      const wrapper = mount(FreshReplayCharts, {
        props: { replayId: "r-retry", bars: initial, usesSwap: false, zone: "UTC" },
        global: { stubs: { "a-empty": true } }
      });
      await flushPromises();
      expect(chartMocks.instances).toHaveLength(0);

      // 切换 Tab 触发重试，加载恢复成功
      await wrapper.findAll("button.chart-tab")[1].trigger("click");
      await flushPromises();
      expect(chartMocks.instances).toHaveLength(1);
      expect(chartMocks.specs[0].type).toBe("area");

      // 2) updateData 失败时释放旧实例并自动完整重建恢复
      chartMocks.failNextUpdate = true;
      await wrapper.setProps({ bars: [...initial, makeBar("2026-09-01T02:00:00Z", 1.1, 0.1)] });
      await flushPromises();
      expect(chartMocks.instances[0].release).toHaveBeenCalled();
      expect(chartMocks.instances).toHaveLength(2);

      // 3) renderSync 抛错时释放半初始化实例，不遗留脏实例且后续切换仍可正常渲染
      chartMocks.failNextRender = true;
      await wrapper.findAll("button.chart-tab")[0].trigger("click");
      await flushPromises();
      expect(chartMocks.instances).toHaveLength(3);
      expect(chartMocks.instances[2].release).toHaveBeenCalled();

      await wrapper.findAll("button.chart-tab")[1].trigger("click");
      await flushPromises();
      expect(chartMocks.instances).toHaveLength(4);
      expect(chartMocks.specs[3].type).toBe("area");

      wrapper.unmount();
    } finally {
      errorSpy.mockRestore();
    }
  });
});
