import { flushPromises, mount } from "@vue/test-utils";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { reactive } from "vue";

const ctx = vi.hoisted(() => ({
  push: vi.fn(),
  space: null as any,
  overview: null as any,
  instances: [] as any[],
  targets: {} as Record<string, any>
}));
vi.mock("vue-router", () => ({ useRouter: () => ({ push: ctx.push }) }));
vi.mock("@/store/modules/space", () => ({
  useSpaceStore: () => ctx.space,
  isSystemSpace: (spaceId: string | undefined) => (spaceId || "").startsWith("mooxsys")
}));
vi.mock("@/store/modules/user-info", () => ({ useUserInfoStore: () => ({ account: { user: { userName: "admin123" } } }) }));
vi.mock("@/api/monitor", () => ({ monitorApi: { getOverview: vi.fn(async () => ({ overview: ctx.overview })) } }));
vi.mock("@/api/http", () => ({ call: vi.fn(async () => ({ page_result: { total: 4 } })), serverNow: () => null }));
vi.mock("@/api/logcenter", () => ({
  logCenterApi: {
    query: vi.fn(async () => ({
      rows: [
        {
          cursor: "c1",
          event: "collector_subject_change",
          level: "info",
          message: "dataset_abc 1h：新增 1 个",
          logged_at: String(Date.now())
        }
      ]
    }))
  }
}));
vi.mock("@/api/collector/runtime-status", () => ({
  getCollectorStatus: vi.fn(async () => ({
    functions: [{ executor: "scf" }, { executor: "scf" }, { executor: "scf" }, { executor: "stream" }, { executor: "local" }]
  })),
  listHistorySeeds: vi.fn(async () => ({ seeds: [] }))
}));
vi.mock("@/api/factor", () => ({
  listAllFactorTasks: vi.fn(async () => [
    {
      factor_task: {
        task_id: "f1",
        space_id: "crypto",
        name: "现货K线",
        source_dataset_id: "dataset_abc",
        frequency: "1m",
        status: "enabled"
      },
      members: [{ status: "enabled" }],
      last_run: {
        task_id: "f1",
        last_period_time: String(Math.floor(Date.now() / 1000) - 60),
        last_status: "ok",
        lag_seconds: "8"
      }
    }
  ])
}));
vi.mock("@/api/storage/metadata", () => ({
  listAllDatasets: vi.fn(async () => [{ dataset_id: "dataset_abc", name: "现货K线", attributes: {} }]),
  listDataSources: vi.fn(async () => ({ data_sources: [], page_result: { total: 3 } }))
}));
vi.mock("@/api/strategy", () => ({
  listAllInstances: vi.fn(async () => ctx.instances),
  listStrategyTargets: vi.fn(async (id: string) => ctx.targets[id])
}));
vi.mock("@/api/trade", async () => ({
  ...(await vi.importActual<typeof import("@/api/trade")>("@/api/trade")),
  listTradingAccounts: vi.fn(async () => ({ accounts: [], page_result: { total: 0 } })),
  listAllLogicalAccounts: vi.fn(async () => [
    { logical_account_id: "l1", environment: 3, settlement_asset: "USDT", total_equity: "1000.5", members: [{}] }
  ]),
  getPortfolioPerformance: vi.fn(async () => ({ period_returns: [{ period: "1d", return_rate: "0.012", net_pnl: "12" }] }))
}));

import Home from "./home.vue";
import { getCollectorStatus, listHistorySeeds } from "@/api/collector/runtime-status";
import { listAllFactorTasks } from "@/api/factor";
import { monitorApi } from "@/api/monitor";

const iconNames = [
  "icon-check-circle-fill",
  "icon-exclamation-circle-fill",
  "icon-close-circle-fill",
  "icon-minus-circle-fill",
  "icon-compass",
  "icon-experiment",
  "icon-storage",
  "icon-notification",
  "icon-bar-chart",
  "icon-history",
  "icon-safe",
  "icon-left",
  "icon-right"
];
const stubs = {
  "a-button": { template: "<button><slot /></button>" },
  ...Object.fromEntries(iconNames.map(name => [name, { template: `<i class="${name}" />` }]))
};

function instance(id: string, overrides: Record<string, unknown> = {}) {
  return {
    instance_id: id,
    strategy_id: "s1",
    strategy_name: "动量",
    space_id: "crypto",
    factor_tasks: {},
    logical_account_id: "",
    enabled: true,
    session_id: "sess",
    resolved_json: "{}",
    health: "ok",
    created_at: "",
    updated_at: "",
    confirmed_at: "0",
    last_bar_end_time: String(Date.now() - 60_000),
    target_valid_until: String(Date.now() + 60_000),
    target_count: 1,
    ...overrides
  };
}

async function render() {
  const wrapper = mount(Home, { global: { stubs } });
  await flushPromises();
  await flushPromises();
  return wrapper;
}

describe("home page", () => {
  beforeEach(() => {
    ctx.push.mockReset();
    vi.mocked(getCollectorStatus).mockClear();
    vi.mocked(listHistorySeeds).mockReset().mockResolvedValue({ seeds: [] });
    ctx.space = reactive({ selectedSpaceId: "crypto", selectedSpace: { name: "加密货币市场" }, setSelectedSpace: vi.fn() });
    ctx.overview = {
      topology_known: true,
      summary: { components: { healthy_count: 22 } },
      alerts: [],
      hosts: [{ host_id: "h1", hostname: "vm-1", status: "healthy", cpu_available: true, cpu_percent: 3 }],
      pipeline: [
        {
          name: "存储",
          datasets: [{ producer: "storage", dataset_id: "dataset_abc", frequency: "1m", status: "healthy" }]
        }
      ]
    };
    ctx.instances = [instance("i1")];
    ctx.targets = {
      i1: {
        targets: [{ instrument_id: "BTC-USDT", target_weight: "0.2" }],
        session_id: "sess",
        bar_end_time: String(Date.now() - 60_000),
        valid_until: String(Date.now() + 60_000),
        result_id: "r"
      }
    };
  });

  it("states that everything runs normally, with no slogan and an all-clear tile", async () => {
    const wrapper = await render();
    const text = wrapper.text();
    expect(text).toContain("全部正常");
    // 首页只回答“有没有问题、去哪处理”：没有问候语和日期、没有健康卡和横幅事实行、“一切正常”只用文字
    expect(wrapper.find(".health-card").exists()).toBe(false);
    expect(wrapper.find(".banner-facts").exists()).toBe(false);
    expect(text).not.toMatch(/早上好|下午好|晚上好|凌晨好|星期/);
    expect(wrapper.find(".tile-attention .all-clear").text()).toContain("一切正常");
    // 新鲜度、主机两格只列不正常的行：都正常时写一句
    expect(wrapper.find('[aria-label="数据新鲜度"]').text()).toContain("没有需要关注的数据链路");
    expect(wrapper.find('[aria-label="主机工作台"]').text()).toContain("没有需要关注的主机");
    expect(wrapper.find(".tile-attention .all-clear svg, .tile-attention .all-clear [class*='icon-']").exists()).toBe(false);
    expect(wrapper.findAll(".attention-line")).toHaveLength(0);
    expect(text).not.toMatch(/驾驶舱|Quant\.|Think\.|Pattern\./);
  });

  it("puts the quick links in the banner and links them to their pages", async () => {
    const wrapper = await render();
    const links = wrapper.findAll(".banner .quick");
    expect(links.map(link => link.text())).toEqual(["采集结果", "因子结果", "策略实例", "策略回放", "交易账户", "监控告警"]);
    await links[0].trigger("click");
    expect(ctx.push).toHaveBeenCalledWith("/collector/tasks?tab=results");
  });

  it("shows four KPI cards that jump to their pages", async () => {
    const wrapper = await render();
    const cards = wrapper.findAll(".kpi");
    expect(cards.map(card => card.find(".kpi-label").text())).toEqual(["策略目标", "组合权益 · 模拟账户", "数据", "当前告警"]);
    expect(cards[0].text()).toContain("1 / 1 有效");
    expect(cards[1].text()).toContain("1,000.50 USDT");
    expect(cards[1].text()).toContain("近 1 天 +12.00（+1.20%）");
    await cards[3].trigger("click");
    expect(ctx.push).toHaveBeenCalledWith("/ops/monitor");
  });

  it("shows what the strategy holds with weight bars and cash, plus factor progress and activity", async () => {
    const wrapper = await render();
    const text = wrapper.text();
    expect(text).toContain("动量");
    expect(text).toContain("BTC-USDT");
    expect(text).toContain("20.0%");
    expect(text).toContain("现金");
    expect(wrapper.findAll(".weights .meter")).toHaveLength(2);
    expect(text).toContain("现货K线 · 1m");
    expect(text).toContain("dataset_abc 1h：新增 1 个");
    expect(text).toContain("云函数 3");
  });

  it("lists problems in a fixed-size tile and links each one to where it is handled", async () => {
    ctx.overview.alerts = [
      { id: "a1", severity: "critical", title: "现货K线 延迟", object: { type: "dataset", producer: "storage" } }
    ];
    ctx.instances = [instance("i1", { health: "degraded" })];
    const wrapper = await render();
    expect(wrapper.text()).toContain("1 项告警进行中，1 项策略待处理");
    const rows = wrapper.findAll(".attention-line");
    expect(rows.map(row => row.find(".ellipsis").text())).toEqual([
      "现货K线 延迟",
      "动量 · i1 · 最近一期被跳过，查看历史结果中的跳过原因"
    ]);
    await rows[1].trigger("click");
    expect(ctx.push).toHaveBeenCalledWith({ name: "strategy-detail", params: { instanceId: "i1" } });
  });

  it("folds extra problems into a count instead of growing the tile", async () => {
    ctx.overview.alerts = Array.from({ length: 8 }, (_, i) => ({
      id: `a${i}`,
      severity: "warning",
      title: `告警 ${i}`,
      object: { type: "component", host_id: "h", component_id: "c" }
    }));
    const wrapper = await render();
    expect(wrapper.findAll(".attention-line")).toHaveLength(5);
    expect(wrapper.find(".tile-attention .tile-foot").text()).toContain("另有 3 项");
  });

  it("switches between several strategy instances inside one fixed tile", async () => {
    ctx.instances = [instance("i1"), instance("i2")];
    ctx.targets.i2 = { ...ctx.targets.i1, targets: [{ instrument_id: "ETH-USDT", target_weight: "0.3" }] };
    const wrapper = await render();
    expect(wrapper.find(".tile-strategy").text()).toContain("1 / 2");
    expect(wrapper.findAll(".tile-strategy .strategy-head")).toHaveLength(1);
    await wrapper.find('.tile-strategy [aria-label="下一个实例"]').trigger("click");
    await flushPromises();
    expect(wrapper.find(".tile-strategy").text()).toContain("2 / 2");
    expect(wrapper.find(".tile-strategy").text(), "目标明细切到哪个读哪个").toContain("ETH-USDT");
  });

  it("asks for a space before anything else", async () => {
    ctx.space.selectedSpaceId = "";
    const wrapper = await render();
    expect(wrapper.text()).toContain("还没有可用的空间");
  });

  it("reads the monitor overview for all spaces so the verdict matches the monitor page", async () => {
    await render();
    // 不带空间；后台读取不弹全局提示
    expect(monitorApi.getOverview).toHaveBeenLastCalledWith({});
  });

  it("does not claim everything is normal when a tile fails to load, and keeps the last update time", async () => {
    vi.mocked(listAllFactorTasks).mockRejectedValueOnce(new Error("因子服务不可用"));
    const wrapper = await render();
    expect(wrapper.text()).toContain("1 项读取失败");
    expect(wrapper.text()).not.toContain("全部正常更新于");
    expect(wrapper.find(".tile-attention .all-clear").text()).not.toContain("一切正常");
    expect(wrapper.find(".tile-attention .all-clear").text()).toContain("另有 1 项读取失败");
    expect(wrapper.text()).toContain("读取失败 · 重试");
    expect(wrapper.text()).toContain("更新于 —");
  });

  it("待处理里别的空间的告警，点开前先切到那个空间", async () => {
    ctx.overview.alerts = [
      {
        id: "a1",
        severity: "warning",
        title: "数据中断",
        triggered_at: String(Date.now()),
        object: { type: "dataset", producer: "collector", dataset_id: "ds_cn", frequency: "5m", space_id: "stockcn" }
      }
    ];
    const wrapper = await render();
    const order: string[] = [];
    (ctx.space.setSelectedSpace as ReturnType<typeof vi.fn>).mockImplementation(() => order.push("switch"));
    ctx.push.mockImplementation(() => order.push("push"));
    await wrapper.find(".tile-attention .attention-line").trigger("click");
    expect(ctx.space.setSelectedSpace).toHaveBeenCalledWith("stockcn");
    expect(order).toEqual(["switch", "push"]);
  });

  it("does not claim everything is normal while data is lagging", async () => {
    ctx.overview.pipeline = [
      {
        name: "存储",
        datasets: [
          {
            producer: "storage",
            dataset_id: "dataset_abc",
            display_name: "现货K线",
            frequency: "1m",
            status: "degraded",
            latest_bar_close_at: String(Date.now() - 52980_000),
            waiting_bars: 882,
            overdue_seconds: "52920"
          }
        ]
      }
    ];
    const wrapper = await render();
    // 没有告警时数据落后不进待处理（由 Monitor 判断是否告警），但顶部结论按 Monitor 的分层状态写“需要关注”
    expect(wrapper.text()).toContain("没有告警，1 项需要关注");
    expect(wrapper.find(".tile-attention .attention-line").exists()).toBe(false);
    expect(wrapper.find(".tile-attention .all-clear").text()).toContain("没有告警与策略待办");
    // 新鲜度磁贴只列不正常的行
    expect(wrapper.find('[aria-label="数据新鲜度"]').text()).toContain("现货K线");
    expect(wrapper.find('[aria-label="数据新鲜度"]').text()).toContain("14 小时 42 分");
    expect(wrapper.find('[aria-label="数据新鲜度"]').text()).not.toContain("都正常");
  });

  it("历史补齐进度改用单次轻量 listHistorySeeds 查全空间，不按空间循环调 GetCollectorStatus", async () => {
    ctx.space.spaces = [
      { space_id: "crypto", name: "加密货币市场" },
      { space_id: "stockcn", name: "A 股市场" },
      { space_id: "stockus", name: "美股市场" }
    ];
    vi.mocked(listHistorySeeds).mockResolvedValue({
      seeds: [
        { space_id: "crypto", dataset_id: "ds_1", status: "running", done_chunks: 2, total_chunks: 10, eta_seconds: "120" },
        { space_id: "stockcn", dataset_id: "ds_2", status: "running", done_chunks: 5, total_chunks: 8, eta_seconds: "60" },
        { space_id: "stockus", dataset_id: "ds_3", status: "backfilling", done_chunks: 1, total_chunks: 4, eta_seconds: "0" }
      ]
    });

    const wrapper = await render();

    expect(listHistorySeeds).toHaveBeenCalledTimes(1);
    expect(listHistorySeeds).toHaveBeenCalledWith({ only_running: true });
    // GetCollectorStatus 仅在首屏 loadSpaceScoped 里为当前空间调一次（用于云函数数量），不按空间循环
    expect(getCollectorStatus).toHaveBeenCalledTimes(1);
    expect(getCollectorStatus).toHaveBeenCalledWith("crypto");

    const seedLines = wrapper.findAll(".banner-seed");
    expect(seedLines).toHaveLength(3);
    expect(seedLines[0].text()).toContain("历史补齐中（不生效）");
    expect(seedLines[0].text()).toContain("近期历史已完成 20%");
    expect(seedLines[1].text()).toContain("A 股市场 ·");
    expect(seedLines[1].text()).toContain("近期历史已完成 62%");
    expect(seedLines[2].text()).toContain("已可用，更早历史后台补齐中");
    expect(seedLines[2].text()).toContain("已完成 25%");
  });

  it("首次成功加载后，后续刷新 Monitor 报错时，数据新鲜度与主机工作台磁贴显示不可用而非残留旧数据或正常文案", async () => {
    ctx.overview.hosts = Array.from({ length: 5 }, (_, i) => ({
      host_id: `h${i}`,
      hostname: `vm-${i}`,
      status: "degraded",
      cpu_available: true,
      cpu_percent: 90
    }));
    ctx.overview.pipeline = [
      {
        name: "存储",
        datasets: Array.from({ length: 6 }, (_, i) => ({
          producer: "storage",
          dataset_id: `ds_${i}`,
          display_name: `数据集 ${i}`,
          frequency: "1m",
          status: "degraded",
          waiting_bars: 5,
          overdue_seconds: "300"
        }))
      }
    ];
    const wrapper = await render();
    expect(wrapper.find('[aria-label="数据新鲜度"]').text()).toContain("数据集 0");
    expect(wrapper.find('[aria-label="数据新鲜度"]').text()).toContain("另有 2 项");
    expect(wrapper.find('[aria-label="主机工作台"]').text()).toContain("vm-0");
    expect(wrapper.find('[aria-label="主机工作台"]').text()).toContain("另有 2 台");

    // 后续刷新 Monitor 失败：overview 仍持有旧值，两张磁贴必须切到“监控数据暂不可用”且不残留旧行或折叠链接
    vi.mocked(monitorApi.getOverview).mockRejectedValueOnce(new Error("monitor timeout"));
    await wrapper.find(".banner .refresh").trigger("click");
    await flushPromises();
    await flushPromises();

    const freshnessTile = wrapper.find('[aria-label="数据新鲜度"]');
    const hostTile = wrapper.find('[aria-label="主机工作台"]');
    expect(freshnessTile.text()).toContain("监控数据暂不可用");
    expect(freshnessTile.text()).not.toContain("数据集 0");
    expect(freshnessTile.text()).not.toContain("没有需要关注的数据链路");
    expect(freshnessTile.text()).not.toContain("另有");
    expect(hostTile.text()).toContain("监控数据暂不可用");
    expect(hostTile.text()).not.toContain("vm-0");
    expect(hostTile.text()).not.toContain("没有需要关注的主机");
    expect(hostTile.text()).not.toContain("另有");

    // 再次刷新恢复正常：重新展示监控数据
    await wrapper.find(".banner .refresh").trigger("click");
    await flushPromises();
    await flushPromises();
    expect(wrapper.find('[aria-label="数据新鲜度"]').text()).toContain("数据集 0");
    expect(wrapper.find('[aria-label="主机工作台"]').text()).toContain("vm-0");
  });
});
