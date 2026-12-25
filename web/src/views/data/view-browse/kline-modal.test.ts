import { mount, type VueWrapper } from "@vue/test-utils";
import { nextTick } from "vue";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { KLINE_INDICATOR_STORAGE_KEY } from "./kline-indicators";

const mocks = vi.hoisted(() => {
  let paneSeq = 0;
  const overlays: string[] = [];
  const chart = {
    setPriceVolumePrecision: vi.fn(),
    setBarSpace: vi.fn(),
    applyNewData: vi.fn(),
    updateData: vi.fn(),
    createIndicator: vi.fn((_val: unknown, _stack?: boolean, paneOptions?: { id?: string }) =>
      paneOptions?.id ? paneOptions.id : `pane_${++paneSeq}`
    ),
    removeIndicator: vi.fn(),
    createOverlay: vi.fn(),
    removeOverlay: vi.fn(),
    scrollToTimestamp: vi.fn(),
    resize: vi.fn()
  };
  return {
    resetPaneSeq: () => {
      paneSeq = 0;
      overlays.length = 0;
    },
    chart,
    init: vi.fn(() => chart),
    dispose: vi.fn(),
    getSupportedOverlays: vi.fn(() => overlays),
    registerOverlay: vi.fn((tpl: { name: string }) => {
      if (!overlays.includes(tpl.name)) overlays.push(tpl.name);
    }),
    warning: vi.fn(),
    error: vi.fn()
  };
});

vi.mock("klinecharts", () => ({
  TooltipShowRule: { Always: "always", FollowCross: "follow_cross", None: "none" },
  TooltipShowType: { Standard: "standard", Rect: "rect" },
  PolygonType: { Fill: "fill", Stroke: "stroke", StrokeFill: "stroke_fill" },
  init: mocks.init,
  dispose: mocks.dispose,
  getSupportedOverlays: mocks.getSupportedOverlays,
  registerOverlay: mocks.registerOverlay
}));

vi.mock("@arco-design/web-vue", () => ({
  Message: { warning: mocks.warning, error: mocks.error }
}));

import KlineModal from "./kline-modal.vue";

const sampleRecords = [
  { timestamp: 1700000000000, open: 10, high: 12, low: 9, close: 11.25, volume: 100 },
  { timestamp: 1700000300000, open: 11.25, high: 13, low: 10, close: 12, volume: 150 },
  { timestamp: 1700000600000, open: 12, high: 14, low: 11, close: 13.5, volume: 200 }
];

class ResizeObserverStub {
  observe = vi.fn();
  disconnect = vi.fn();
}

const wrappers: VueWrapper[] = [];

function mountModal(props: Record<string, unknown> = {}) {
  const wrapper = mount(KlineModal, {
    props: {
      visible: false,
      subjectId: "600519.XSHG",
      freq: "1d",
      records: sampleRecords,
      loading: false,
      zone: "Asia/Shanghai",
      limit: 200,
      ...props
    },
    global: {
      stubs: {
        "a-modal": { props: ["visible"], template: "<div v-if='visible'><slot /></div>" },
        "a-spin": { template: "<div><slot /></div>" },
        "a-tooltip": {
          props: ["content", "disabled"],
          template: "<span :data-tooltip='disabled ? \"\" : content'><slot /></span>"
        },
        "a-button": {
          props: ["disabled"],
          emits: ["click"],
          template: "<button :disabled='disabled' @click=\"$emit('click')\"><slot /></button>"
        },
        "a-input-number": true,
        "a-empty": true,
        "icon-pause": true,
        "icon-play-arrow": true,
        "icon-refresh": true
      }
    }
  });
  wrappers.push(wrapper);
  return wrapper;
}

async function flushRender() {
  await nextTick();
  await nextTick();
}

describe("KlineModal 指标切换与生命周期", () => {
  beforeEach(() => {
    vi.stubGlobal("ResizeObserver", ResizeObserverStub);
    window.localStorage.clear();
    mocks.resetPaneSeq();
    mocks.init.mockClear();
    mocks.dispose.mockClear();
    mocks.warning.mockClear();
    mocks.error.mockClear();
    mocks.chart.setPriceVolumePrecision.mockClear();
    mocks.chart.setBarSpace.mockClear();
    mocks.chart.applyNewData.mockClear();
    mocks.chart.updateData.mockClear();
    mocks.chart.createIndicator.mockClear();
    mocks.chart.removeIndicator.mockClear();
    mocks.chart.createOverlay.mockClear();
    mocks.chart.removeOverlay.mockClear();
    mocks.chart.scrollToTimestamp.mockClear();
    mocks.chart.resize.mockClear();
    mocks.registerOverlay.mockClear();
  });

  afterEach(() => {
    while (wrappers.length > 0) wrappers.pop()?.unmount();
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it("初始 visible=true 挂载时即渲染图表，开启含涨跌幅的 Tooltip、跟随市场的涨跌配色与动态精度", async () => {
    mountModal({ visible: true });
    await flushRender();

    expect(mocks.init).toHaveBeenCalledTimes(1);
    const options = mocks.init.mock.calls[0]?.[1];
    // 日线的行键只表示交易日期，按 UTC 显示
    expect(options.timezone).toBe("UTC");
    expect(options.styles.candle.tooltip.showRule).toBe("follow_cross");
    expect(options.styles.candle.tooltip.custom).toEqual(expect.arrayContaining([{ title: "change", value: "{change}" }]));
    expect(options.styles.candle.priceMark.last).toEqual({
      upColor: "#00b42a",
      downColor: "#f53f3f",
      noChangeColor: "#9ba8b7"
    });
    expect(options.styles.indicator.bars[0].upColor).toBe("#00b42ab8");
    expect(options.styles.indicator.bars[0].downColor).toBe("#f53f3fb8");
    expect(options.styles.indicator.tooltip.showRule).toBe("always");
    expect(mocks.chart.setPriceVolumePrecision).toHaveBeenCalledWith(2, 0);
    expect(mocks.chart.createIndicator).toHaveBeenCalledWith({ name: "VOL" }, false, { height: 112, minHeight: 84 });

    // 高价币小额小数成交量按动态精度渲染，避免截断成 0.00
    mocks.chart.setPriceVolumePrecision.mockClear();
    mountModal({
      visible: true,
      subjectId: "BTC-USDT",
      records: [{ timestamp: 1700000000000, open: 95000.1, high: 95200.5, low: 94900, close: 95100.25, volume: 0.0025 }]
    });
    await flushRender();
    expect(mocks.chart.setPriceVolumePrecision).toHaveBeenCalledWith(2, 4);
  });

  it("实时切换主图与副图指标、超限时保留 Tooltip 并点击告警、同步高度与 resize", async () => {
    const wrapper = mountModal();
    await wrapper.setProps({ visible: true });
    await flushRender();
    mocks.chart.createIndicator.mockClear();
    mocks.chart.resize.mockClear();

    const chip = (name: string) => wrapper.findAll("button.kline-indicator-chip").find(btn => btn.text() === name)!;

    // 主图叠加 MA 与取消
    await chip("MA").trigger("click");
    expect(mocks.chart.createIndicator).toHaveBeenLastCalledWith({ name: "MA", calcParams: [5, 10, 20, 60] }, true, {
      id: "candle_pane"
    });
    await chip("MA").trigger("click");
    expect(mocks.chart.removeIndicator).toHaveBeenLastCalledWith("candle_pane", "MA");

    // 副图开启 MACD 与 RSI 后，KDJ 为 aria-disabled（不用原生 disabled，保证 tooltip 与点击告警生效）
    await chip("MA").trigger("click");
    await chip("MACD").trigger("click");
    await chip("RSI").trigger("click");
    await nextTick();

    expect(chip("KDJ").attributes("disabled")).toBeUndefined();
    expect(chip("KDJ").attributes("aria-disabled")).toBe("true");
    expect(chip("KDJ").element.parentElement?.getAttribute("data-tooltip")).toContain("最多同时开启 2 个");
    expect(chip("VOL").element.parentElement?.getAttribute("data-tooltip")).toBe("");
    expect(chip("MACD").element.parentElement?.getAttribute("data-tooltip")).toBe("");
    expect(chip("RSI").element.parentElement?.getAttribute("data-tooltip")).toBe("");
    expect(wrapper.find(".kline-chart-host").attributes("style")).toContain("--kline-chart-min-height: 600px");
    expect(mocks.chart.resize).toHaveBeenCalled();

    // 点击已达上限的 KDJ 弹警告且不改写 localStorage
    await chip("KDJ").trigger("click");
    expect(mocks.warning).toHaveBeenCalledTimes(1);
    expect(JSON.parse(window.localStorage.getItem(KLINE_INDICATOR_STORAGE_KEY) || "{}")).toEqual({
      main: ["MA"],
      sub: ["VOL", "MACD", "RSI"]
    });

    // 关闭 MACD 时按记录的 paneId 移除，随后 KDJ 恢复可选且禁用提示消失
    await chip("MACD").trigger("click");
    expect(mocks.chart.removeIndicator).toHaveBeenCalledWith("pane_2", "MACD");
    expect(chip("KDJ").attributes("aria-disabled")).toBe("false");
    expect(chip("KDJ").element.parentElement?.getAttribute("data-tooltip")).toBe("");

    // 重拉数据后按已选指标恢复
    mocks.chart.createIndicator.mockClear();
    await wrapper.setProps({
      records: [...sampleRecords, { timestamp: 1700000900000, open: 13.5, high: 14.2, low: 13.1, close: 14, volume: 180 }]
    });
    await flushRender();

    expect(mocks.dispose).toHaveBeenCalled();
    expect(mocks.chart.createIndicator).toHaveBeenCalledWith({ name: "MA", calcParams: [5, 10, 20, 60] }, true, {
      id: "candle_pane"
    });
    expect(mocks.chart.createIndicator).toHaveBeenCalledWith({ name: "VOL" }, false, { height: 112, minHeight: 84 });
    expect(mocks.chart.createIndicator).toHaveBeenCalledWith({ name: "RSI" }, false, { height: 104, minHeight: 80 });
  });

  it("支持 records 变空释放与恢复、zone 切换重建、重开弹窗同步最新 localStorage 偏好及播放动画联动", async () => {
    vi.useFakeTimers();
    const wrapper = mountModal({ visible: true });
    await flushRender();

    // records 变空时释放旧图表并清理 paneId，再次有数据时正常恢复
    mocks.dispose.mockClear();
    await wrapper.setProps({ records: [] });
    await flushRender();
    expect(mocks.dispose).toHaveBeenCalledTimes(1);

    mocks.init.mockClear();
    await wrapper.setProps({ records: sampleRecords });
    await flushRender();
    expect(mocks.init).toHaveBeenCalledTimes(1);

    // 切换时区触发重建并传入新时区；日内周期按调用方给的时区
    mocks.init.mockClear();
    await wrapper.setProps({ zone: "America/New_York", freq: "5m" });
    await flushRender();
    expect(mocks.init).toHaveBeenCalledTimes(1);
    expect(mocks.init.mock.calls[0]?.[1].timezone).toBe("America/New_York");

    // 关闭弹窗 -> 外部更新 localStorage -> 重开弹窗，同步新偏好并用新 paneId 移除
    await wrapper.setProps({ visible: false });
    await flushRender();
    window.localStorage.setItem(KLINE_INDICATOR_STORAGE_KEY, JSON.stringify({ main: ["EMA"], sub: ["VOL", "KDJ"] }));

    mocks.chart.createIndicator.mockClear();
    mocks.chart.removeIndicator.mockClear();
    await wrapper.setProps({ visible: true });
    await flushRender();

    expect(mocks.chart.createIndicator).toHaveBeenCalledWith({ name: "EMA", calcParams: [12, 26] }, true, { id: "candle_pane" });
    const kdjCallIndex = mocks.chart.createIndicator.mock.calls.findIndex(call => (call[0] as { name?: string })?.name === "KDJ");
    expect(kdjCallIndex).toBeGreaterThanOrEqual(0);
    const expectedKdjPaneId = mocks.chart.createIndicator.mock.results[kdjCallIndex]?.value;

    const kdjChip = wrapper.findAll("button.kline-indicator-chip").find(btn => btn.text() === "KDJ")!;
    await kdjChip.trigger("click");
    expect(mocks.chart.removeIndicator).toHaveBeenCalledWith(expectedKdjPaneId, "KDJ");

    // 播放动画：首次起播用 applyNewData 重置到第 1 根，后续逐帧递增改用 updateData，暂停/继续不重绘全量
    mocks.chart.applyNewData.mockClear();
    mocks.chart.updateData.mockClear();
    const playButton = wrapper.find(".kline-play-button");
    await playButton.trigger("click");
    expect(mocks.chart.applyNewData).toHaveBeenCalledTimes(1);
    expect(mocks.chart.applyNewData).toHaveBeenLastCalledWith(sampleRecords.slice(0, 1));
    expect(mocks.chart.updateData).not.toHaveBeenCalled();

    vi.advanceTimersByTime(320);
    expect(mocks.chart.applyNewData).toHaveBeenCalledTimes(1);
    expect(mocks.chart.updateData).toHaveBeenCalledTimes(1);
    expect(mocks.chart.updateData).toHaveBeenLastCalledWith(sampleRecords[1]);

    // 暂停后不再推进；恢复播放直接从当前进度增量推进，不重新调 applyNewData
    await playButton.trigger("click");
    vi.advanceTimersByTime(640);
    expect(mocks.chart.updateData).toHaveBeenCalledTimes(1);

    await playButton.trigger("click");
    expect(mocks.chart.applyNewData).toHaveBeenCalledTimes(1);
    vi.advanceTimersByTime(320);
    expect(mocks.chart.updateData).toHaveBeenCalledTimes(2);
    expect(mocks.chart.updateData).toHaveBeenLastCalledWith(sampleRecords[2]);
    // 已到末根后自动停止，再次点击重新从第 1 根起播
    await playButton.trigger("click");
    expect(mocks.chart.applyNewData).toHaveBeenCalledTimes(2);
    expect(mocks.chart.applyNewData).toHaveBeenLastCalledWith(sampleRecords.slice(0, 1));
  });

  it("弹窗在 nextTick 渲染完成前卸载时不会初始化孤儿图表", async () => {
    const wrapper = mountModal({ visible: false });
    void wrapper.setProps({ visible: true });
    wrapper.unmount();
    await flushRender();
    expect(mocks.init).not.toHaveBeenCalled();
  });

  it("支持回放信号 Overlay 叠加、开关切换、播放逐根浮现、提示条、定位滚动与隐藏数量控件", async () => {
    vi.useFakeTimers();
    const markers = [
      {
        timestamp: sampleRecords[0].timestamp,
        label: "开多",
        action: "open_long",
        position: "below" as const,
        color: "#ef5350",
        value: sampleRecords[0].low
      },
      {
        timestamp: sampleRecords[2].timestamp,
        label: "平多",
        action: "close_long",
        position: "above" as const,
        color: "#26a69a",
        value: sampleRecords[2].high
      }
    ];
    const wrapper = mountModal({
      visible: true,
      subtitle: "永续",
      markers,
      notice: "已截取 5000 根窗口",
      hideLimitControls: true,
      focusTimestamp: sampleRecords[1].timestamp
    });
    await flushRender();

    expect(wrapper.find(".kline-subtitle").text()).toBe("永续");
    expect(wrapper.find(".kline-notice").text()).toContain("已截取 5000 根窗口");
    expect(wrapper.find(".kline-limit-input").exists()).toBe(false);
    expect(mocks.registerOverlay).toHaveBeenCalledTimes(1);
    expect(mocks.chart.createOverlay).toHaveBeenCalledWith(
      expect.arrayContaining([expect.objectContaining({ name: "mooxReplaySignal" })]),
      "candle_pane"
    );
    expect((mocks.chart.createOverlay.mock.calls[0]?.[0] as unknown[]).length).toBe(2);
    expect(mocks.chart.scrollToTimestamp).toHaveBeenCalledWith(sampleRecords[1].timestamp);

    // 播放动画：第 1 根只显示第 1 根的开多信号；暂停态切换信号开关仍保持截断、不泄露未播放的未来信号
    mocks.chart.createOverlay.mockClear();
    mocks.chart.removeOverlay.mockClear();
    await wrapper.find(".kline-play-button").trigger("click");
    expect(mocks.chart.removeOverlay).toHaveBeenCalledWith({ groupId: "moox_replay_signals" });
    expect((mocks.chart.createOverlay.mock.calls[0]?.[0] as unknown[]).length).toBe(1);

    // 暂停在第 1 根，关闭再开启信号开关仍只渲染第 1 根的信号
    await wrapper.find(".kline-play-button").trigger("click");
    mocks.chart.removeOverlay.mockClear();
    mocks.chart.createOverlay.mockClear();
    await wrapper.find(".kline-signal-toggle").trigger("click");
    await nextTick();
    expect(mocks.chart.removeOverlay).toHaveBeenCalledWith({ groupId: "moox_replay_signals" });
    expect(mocks.chart.createOverlay).not.toHaveBeenCalled();

    await wrapper.find(".kline-signal-toggle").trigger("click");
    await nextTick();
    expect((mocks.chart.createOverlay.mock.calls[0]?.[0] as unknown[]).length).toBe(1);

    // 继续播放到第 3 根：第 2 根无信号不重挂，第 3 根仅增量挂载当根新增的 1 个信号且不清旧 Overlay
    mocks.chart.removeOverlay.mockClear();
    mocks.chart.createOverlay.mockClear();
    await wrapper.find(".kline-play-button").trigger("click");
    vi.advanceTimersByTime(320);
    expect(mocks.chart.updateData).toHaveBeenLastCalledWith(sampleRecords[1]);
    expect(mocks.chart.createOverlay).not.toHaveBeenCalled();
    expect(mocks.chart.removeOverlay).not.toHaveBeenCalled();

    vi.advanceTimersByTime(320);
    expect(mocks.chart.updateData).toHaveBeenLastCalledWith(sampleRecords[2]);
    expect(mocks.chart.removeOverlay).not.toHaveBeenCalled();
    expect(mocks.chart.createOverlay).toHaveBeenCalledTimes(1);
    const incrementalBatch = mocks.chart.createOverlay.mock.calls[0]?.[0] as Array<{ extendData?: { action?: string } }>;
    expect(incrementalBatch).toHaveLength(1);
    expect(incrementalBatch[0]?.extendData?.action).toBe("close_long");

    // 播放结束后关闭与重开信号开关正常恢复全部 2 个信号
    mocks.chart.removeOverlay.mockClear();
    mocks.chart.createOverlay.mockClear();
    await wrapper.find(".kline-signal-toggle").trigger("click");
    await nextTick();
    expect(mocks.chart.removeOverlay).toHaveBeenCalledWith({ groupId: "moox_replay_signals" });
    expect(mocks.chart.createOverlay).not.toHaveBeenCalled();

    await wrapper.find(".kline-signal-toggle").trigger("click");
    await nextTick();
    expect((mocks.chart.createOverlay.mock.calls[0]?.[0] as unknown[]).length).toBe(2);
  });

  it("首根无信号、后续帧增量挂载信号后，播放中途关闭信号开关仍能正确移除已挂箭头", async () => {
    vi.useFakeTimers();
    const markers = [
      {
        timestamp: sampleRecords[1].timestamp,
        label: "开多",
        action: "open_long",
        position: "below" as const,
        color: "#ef5350",
        value: sampleRecords[1].low
      }
    ];
    const wrapper = mountModal({ visible: true, markers });
    await flushRender();

    // 起播重置到第 1 根（无信号 -> 清掉旧标记，当前已挂标记为空）
    mocks.chart.removeOverlay.mockClear();
    mocks.chart.createOverlay.mockClear();
    await wrapper.find(".kline-play-button").trigger("click");
    expect(mocks.chart.removeOverlay).toHaveBeenCalledWith({ groupId: "moox_replay_signals" });
    expect(mocks.chart.createOverlay).not.toHaveBeenCalled();

    // 推进到第 2 根：增量挂载第 2 根的开多信号
    mocks.chart.removeOverlay.mockClear();
    vi.advanceTimersByTime(320);
    expect(mocks.chart.createOverlay).toHaveBeenCalledTimes(1);
    expect((mocks.chart.createOverlay.mock.calls[0]?.[0] as unknown[]).length).toBe(1);

    // 播放中途关闭信号开关：必须调用 removeOverlay 清除增量挂载的箭头
    await wrapper.find(".kline-signal-toggle").trigger("click");
    await nextTick();
    expect(mocks.chart.removeOverlay).toHaveBeenCalledWith({ groupId: "moox_replay_signals" });
  });
});
