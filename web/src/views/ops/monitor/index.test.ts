import { defineComponent, reactive } from "vue";
import { Message, Modal } from "@arco-design/web-vue";
import { mount, flushPromises, type VueWrapper } from "@vue/test-utils";
import { createPinia, setActivePinia } from "pinia";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { call } from "@/api/http";
import { monitorApi, type HealthOverview } from "@/api/monitor";
import { listAllDatasets } from "@/api/storage/metadata";
import HealthMonitor from "./index.vue";

// Monitor 接口里的时刻是毫秒数字字符串。
const ms = (text: string) => String(Date.parse(text));

vi.mock("@/api/http", () => ({ call: vi.fn() }));
// 展开状态在 URL 里：路由换成可控的假实现
const nav = vi.hoisted(() => ({ route: { query: {} as Record<string, string> } }));
vi.mock("vue-router", () => ({
  useRoute: () => nav.route,
  useRouter: () => ({
    replace: ({ query }: { query: Record<string, string> }) => {
      nav.route.query = query;
    }
  })
}));
vi.mock("@visactor/vchart", () => ({
  default: class {
    renderSync() {
      return this;
    }
    release() {
      return undefined;
    }
  }
}));
vi.mock("@/api/storage/metadata", () => ({
  listAllDatasets: vi.fn(async () => [{ dataset_id: "dataset_abc", name: "现货分钟K线" }])
}));
const mockedCallControl = vi.mocked(call);
const box = defineComponent({ template: "<div><slot /></div>" });
const hidden = defineComponent({ props: ["visible"], template: '<div v-if="visible"><slot /></div>' });
let wrapper: VueWrapper | undefined;
function render(overview: HealthOverview) {
  mockedCallControl.mockResolvedValue({ overview });
  wrapper = mount(HealthMonitor, {
    global: {
      stubs: {
        "a-space": box,
        "a-button": { template: '<button class="refresh"><slot /></button>' },
        "a-drawer": hidden,
        "a-modal": hidden,
        "a-form": box,
        "a-form-item": box,
        "a-select": {
          props: ["modelValue"],
          emits: ["update:modelValue"],
          template: '<select :value="modelValue" @change="$emit(\'update:modelValue\', $event.target.value)"><slot /></select>'
        },
        "a-option": { props: ["value"], template: '<option :value="value"><slot /></option>' },
        "a-input": {
          props: ["modelValue"],
          emits: ["update:modelValue", "press-enter"],
          template: '<input :value="modelValue" @input="$emit(\'update:modelValue\', $event.target.value)" />'
        },
        "a-input-password": {
          props: ["modelValue"],
          emits: ["update:modelValue", "press-enter"],
          template: '<input type="password" :value="modelValue" @input="$emit(\'update:modelValue\', $event.target.value)" />'
        },
        "a-checkbox": box,
        "icon-arrow-right": true,
        "icon-check-circle-fill": true,
        "icon-exclamation-circle-fill": true,
        "icon-close-circle-fill": true,
        "icon-minus-circle-fill": true
      }
    }
  });
  return wrapper;
}
const generated = "2026-10-16T03:00:00Z";
const healthy: HealthOverview = {
  generated_at: ms(generated),
  topology_known: true,
  components: [{ host_id: "control", component_id: "admin", name: "管理后台", status: "healthy" }],
  hosts: [{ host_id: "control", status: "healthy", cpu_available: true, cpu_percent: 3, cpu_threshold: 80 }],
  incident_window_hours: 48
};
const refreshButton = (page: VueWrapper) => page.findAll("button.refresh")[0];

describe("monitor page", () => {
  beforeEach(() => {
    mockedCallControl.mockReset();
    setActivePinia(createPinia());
    nav.route = reactive({ query: {} });
  });
  afterEach(() => {
    vi.restoreAllMocks();
    wrapper?.unmount();
    wrapper = undefined;
  });

  it("states the conclusion first and only turns green with a known topology", async () => {
    const page = render({ ...healthy, topology_known: false });
    await flushPromises();
    expect(page.find(".verdict").text()).toContain("部署清单尚未同步");
    expect(page.find(".verdict").classes()).not.toContain("is-ok");
    mockedCallControl.mockResolvedValue({ overview: healthy });
    await refreshButton(page).trigger("click");
    await flushPromises();
    expect(page.find(".verdict").text()).toContain("全部正常");
    expect(page.find(".verdict").classes()).toContain("is-ok");
    expect(page.find('[aria-label="当前告警"]').exists()).toBe(false);
    expect(page.text()).toContain("最近 48 小时没有告警");
  });

  it("告警对象在别的空间时，点链接先切到那个空间；同一空间不切", async () => {
    const { useSpaceStore } = await import("@/store/modules/space");
    const store = useSpaceStore();
    store.selectedSpaceId = "crypto";
    const switchSpace = vi.spyOn(store, "setSelectedSpace").mockImplementation(() => undefined);
    const alert = (id: string, space_id: string) => ({
      id,
      severity: "warning",
      title: id,
      triggered_at: ms("2026-10-16T02:58:20Z"),
      object: { type: "dataset" as const, producer: "collector", dataset_id: `ds_${id}`, frequency: "5m", space_id }
    });
    const page = render({ ...healthy, alerts: [alert("a", "stockcn"), alert("b", "crypto")] });
    await flushPromises();
    const links = page.findAll("a.locator");
    await links[0].trigger("click");
    expect(switchSpace).toHaveBeenCalledWith("stockcn");
    switchSpace.mockClear();
    await links[1].trigger("click");
    expect(switchSpace).not.toHaveBeenCalled();
  });

  it("lists alerts grouped by trigger time and expands their evidence", async () => {
    const page = render({
      ...healthy,
      alerts: [
        {
          id: "fetch",
          severity: "critical",
          title: "行情采集 scf_timer 协调",
          reason: "采集计划指标已停止上报",
          raw_error: "metrics stale",
          triggered_at: ms("2026-10-16T02:58:20Z"),
          object: { type: "business", kind: "kline_freshness" }
        },
        {
          id: "reporter",
          severity: "warning",
          title: "行情采集服务（control 节点）· 运行指标上报",
          triggered_at: ms("2026-10-16T02:58:00Z"),
          object: { type: "component", host_id: "control", component_id: "collector" }
        }
      ]
    });
    await flushPromises();
    expect(page.find(".verdict").text()).toContain("2 项告警进行中");
    const group = page.find(".alert-group");
    expect(group.text()).toContain("2 项同一时间触发，可能是同一个原因");
    expect(group.findAll(".alert-line")).toHaveLength(2);
    expect(group.find(".locator").attributes("href")).toBe("#/collector/tasks?tab=results");
    await group.find(".alert-line__main").trigger("click");
    expect(group.find(".raw-error pre").text()).toBe("metrics stale");
  });

  it("shows the readonly-key note under the reason and links to the secrets page", async () => {
    const page = render({
      ...healthy,
      alerts: [
        {
          id: "readonly",
          severity: "warning",
          title: "下架检测缺少币安只读 Key",
          reason: "币安现货：没有读到只读 Key",
          triggered_at: ms("2026-10-16T02:58:20Z"),
          object: {
            type: "business",
            kind: "attention",
            component_id: "collector",
            attention_kind: "delist_readonly_key_missing"
          }
        }
      ]
    });
    await flushPromises();
    const line = page.find(".alert-line");
    const html = line.html();
    // 说明紧跟在原因下面，在底部的分层标签与链接之前
    expect(html.indexOf("alert-line__reason")).toBeLessThan(html.indexOf("alert-line__note"));
    expect(html.indexOf("alert-line__note")).toBeLessThan(html.indexOf("alert-line__foot"));
    expect(line.findAll(".alert-line__note p")).toHaveLength(3);
    expect(line.find(".locator").attributes("href")).toBe("#/settings/secrets");
  });

  it("folds flaps in the 48-hour timeline", async () => {
    const page = render({
      ...healthy,
      incidents: [
        {
          id: "flap",
          severity: "warning",
          title: "运行指标上报",
          triggered_at: ms("2026-10-16T02:30:00Z"),
          resolved_at: ms("2026-10-16T02:30:29Z")
        },
        {
          id: "long",
          severity: "critical",
          title: "策略结果",
          triggered_at: ms("2026-10-15T20:00:00Z"),
          resolved_at: ms("2026-10-15T23:09:00Z"),
          reminder_count: 37
        }
      ]
    });
    await flushPromises();
    const timeline = page.find(".timeline");
    expect(timeline.findAll(".incident")).toHaveLength(1);
    expect(timeline.text()).toContain("3 小时 9 分后恢复");
    expect(timeline.text()).toContain("提醒 37 次");
    await timeline.find(".link-button").trigger("click");
    expect(timeline.findAll(".incident")).toHaveLength(2);
    expect(timeline.text()).toContain("29 秒后恢复 · 闪断");
  });

  it("带 ?expand= 打开时数据链路是展开的；点展开写进 URL", async () => {
    nav.route.query = { expand: "pipeline" };
    const page = render({
      ...healthy,
      pipeline: [
        {
          id: "storage",
          status: "healthy",
          datasets: [
            {
              producer: "storage",
              space_id: "crypto",
              dataset_id: "dataset_abc",
              frequency: "1m",
              status: "healthy",
              timezone: "UTC"
            }
          ]
        }
      ]
    });
    await flushPromises();
    expect(page.find('[aria-label="数据链路"] .link-button').text()).toBe("只看需要关注的");
    await page.find('[aria-label="数据链路"] .link-button').trigger("click");
    expect(nav.route.query.expand).toBeUndefined();
  });

  it("shows only the latest incidents until expanded", async () => {
    const page = render({
      ...healthy,
      incidents: Array.from({ length: 12 }, (_, index) => ({
        id: `i${index}`,
        severity: "critical",
        title: `告警 ${index}`,
        triggered_at: String(Date.parse(generated) - (index + 1) * 3_600_000),
        resolved_at: String(Date.parse(generated) - (index + 1) * 3_600_000 + 600_000)
      }))
    });
    await flushPromises();
    const timeline = page.find(".timeline");
    expect(timeline.findAll(".incident")).toHaveLength(8);
    expect(timeline.find(".link-button").text()).toBe("展开其余 4 条");
    await timeline.find(".link-button").trigger("click");
    expect(timeline.findAll(".incident")).toHaveLength(12);
  });

  it("opens component details from the host dots and shows the reported not-ready reason", async () => {
    const raw = "x509: certificate expired";
    const page = render({
      ...healthy,
      components: [
        {
          host_id: "control",
          component_id: "monitor",
          name: "监控服务",
          status: "down",
          reason: "未就绪：证书已过期",
          reporter: { status: "healthy", reason: "监控上报正常" },
          readiness: "not_ready",
          not_ready_reason: raw
        },
        { host_id: "storage", component_id: "monitor", name: "监控服务", status: "healthy" }
      ],
      unregistered: [{ host_id: "control", component_id: "rogue", name: "rogue", reason: "进程在上报，但没有部署记录" }]
    });
    await flushPromises();
    expect(page.findAll(".host-row")).toHaveLength(2);
    expect(page.find(".issues").text()).toContain("监控服务（control）");
    expect(page.find(".issues").text()).toContain("未登记进程 rogue（control）");
    await page.find(".component-chip").trigger("click");
    expect(page.find(".detail").text()).toContain("control · monitor");
    expect(page.find(".detail").text()).toContain("就绪 · 未就绪");
    expect(page.find(".detail").text()).toContain(raw);
    expect(page.find(".detail").text()).not.toContain("探测");
  });

  it("shows dataset names and only the datasets that need attention", async () => {
    const page = render({
      ...healthy,
      pipeline: [
        {
          id: "storage",
          status: "healthy",
          datasets: [
            {
              producer: "storage",
              space_id: "crypto",
              dataset_id: "dataset_abc",
              frequency: "1m",
              status: "stale",
              reason: "最近成功结果已过期",
              output_watermark_at: "2026-10-16T02:40:00Z",
              expected_bar_at: "2026-10-16T02:59:00Z",
              expected_bar_close_at: ms("2026-10-16T03:00:00Z"),
              waiting_bars: 19,
              waiting_since: ms("2026-10-16T02:42:00Z"),
              late_confirmed: true,
              lateness_limit_seconds: "600"
            },
            {
              producer: "storage",
              space_id: "crypto",
              dataset_id: "dataset_def",
              frequency: "1h",
              status: "healthy",
              output_watermark_at: "2026-10-16T01:00:00Z",
              latest_bar_close_at: ms("2026-10-16T02:00:00Z"),
              arrived_at: ms("2026-10-16T02:00:04Z"),
              delay_known: true,
              delay_seconds: "4",
              lateness_limit_seconds: "3600"
            }
          ]
        }
      ]
    });
    await flushPromises();
    await flushPromises();
    const rows = page.findAll(".dataset-table tr.dataset-row");
    // 按环节分组：组标题写环节名与数量，收起时只列需要关注的行。
    expect(page.findAll(".dataset-table .group-row").map(row => row.text())).toEqual(["入库2 个数据集 · 1 个需要关注"]);
    expect(rows).toHaveLength(1);
    expect(rows[0].text()).toContain("现货分钟K线");
    expect(rows[0].text()).toContain("最近成功结果已过期");
    expect(rows[0].find(".lag").classes()).toContain("is-bad");
    expect(rows[0].find(".lag").text()).toBe("未到，已晚 18 分钟（缺 19 根）");
    expect(rows[0].find(".expected").classes()).toContain("is-bad");
    expect(rows[0].find(".expected").text()).toBe("02:59 UTC");
    expect(vi.mocked(listAllDatasets)).toHaveBeenCalledWith("crypto", { spaceId: "crypto" });
    await page.find('[aria-label="数据链路"] .link-button').trigger("click");
    expect(page.findAll(".dataset-table tr.dataset-row")).toHaveLength(2);
  });

  it("switches the pipeline between the table and the arrival curves", async () => {
    const page = render({
      ...healthy,
      pipeline: [
        {
          id: "storage",
          status: "healthy",
          datasets: [
            {
              producer: "storage",
              space_id: "crypto",
              dataset_id: "dataset_abc",
              frequency: "1m",
              status: "healthy",
              timezone: "UTC"
            }
          ]
        }
      ]
    });
    await flushPromises();
    expect(page.find(".arrival-chart").exists()).toBe(false);
    expect(page.find('[aria-label="数据链路"] .link-button').text()).toBe("展开全部 1 条");
    await page.findAll(".view-toggle button")[1].trigger("click");
    await flushPromises();
    expect(page.find(".arrival-chart").exists()).toBe(true);
    expect(page.find('[aria-label="数据链路"] .link-button').exists()).toBe(false);
    expect(mockedCallControl).toHaveBeenCalledWith(
      "monitor",
      "QueryPipelineArrivalHistory",
      expect.objectContaining({ space_id: "crypto", dataset_id: "dataset_abc", frequency: "1m" })
    );
    await page.findAll(".view-toggle button")[0].trigger("click");
    expect(page.find(".arrival-chart").exists()).toBe(false);
  });

  it("keeps the last data on errors and ignores a late older refresh", async () => {
    const page = render(healthy);
    await flushPromises();
    let finishOld!: (value: unknown) => void;
    mockedCallControl.mockImplementationOnce(
      () =>
        new Promise(resolve => {
          finishOld = resolve;
        })
    );
    await refreshButton(page).trigger("click");
    mockedCallControl.mockResolvedValueOnce({ overview: { ...healthy, hosts: [{ host_id: "control", status: "unknown" }] } });
    await refreshButton(page).trigger("click");
    await flushPromises();
    finishOld({ overview: healthy });
    await flushPromises();
    expect(page.find(".verdict").text()).toContain("1 项需要关注");
    mockedCallControl.mockRejectedValueOnce(new Error("加载失败"));
    await refreshButton(page).trigger("click");
    await flushPromises();
    expect(page.find(".verdict").text()).toContain("监控数据刷新失败");
    expect(page.find(".verdict").text()).toContain("加载失败");
    expect(page.find(".verdict").classes()).not.toContain("is-ok");
    expect(page.findAll(".host-card")).toHaveLength(1);
  });

  it("adds and deletes notification channels and shows full webhook URLs", async () => {
    vi.spyOn(Message, "success").mockImplementation(() => ({ close: () => undefined }));
    vi.spyOn(Modal, "warning").mockImplementation(config => {
      config.onOk?.();
      return { close: () => undefined, update: () => undefined };
    });
    const wecom = "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=0f6c3c1e-1234-4abc-9def-000000000000";
    const feishu = "https://open.feishu.cn/open-apis/bot/v2/hook/0f6c3c1e-1234-4abc-9def-111111111111";
    const page = render({ ...healthy, notification: { channel_count: 1, channel_types: ["wecom"] } });
    await flushPromises();
    expect(page.text()).toContain("告警推送：企业微信（已配置）");

    mockedCallControl.mockResolvedValueOnce({ channels: [{ channel_id: "nc_1", channel_type: "wecom", webhook_url: wecom }] });
    const settings = page.findAll("button").find(button => button.text() === "消息通知设置");
    await settings!.trigger("click");
    await flushPromises();
    expect(mockedCallControl).toHaveBeenLastCalledWith("monitor", "ListNotificationChannels", {});
    const list = () => page.find('[aria-label="通知渠道"]');
    expect(list().text()).toContain("企业微信");
    expect(list().find(".notification-list__url").text()).toBe(wecom);

    mockedCallControl.mockResolvedValueOnce({ channel: { channel_id: "nc_2", channel_type: "feishu", webhook_url: feishu } });
    await page.find('[aria-label="添加通知渠道"] input').setValue(` ${feishu} `);
    await page
      .findAll("button")
      .find(button => button.text() === "添加")!
      .trigger("click");
    await flushPromises();
    expect(mockedCallControl).toHaveBeenLastCalledWith("monitor", "AddNotificationChannel", {
      channel_type: "wecom",
      webhook_url: feishu,
      purpose: "all"
    });
    expect(
      list()
        .findAll(".notification-list__url")
        .map(item => item.text())
    ).toEqual([wecom, feishu]);
    expect(page.text()).toContain("告警推送：企业微信、飞书（2 个渠道）");
    expect((page.find('[aria-label="添加通知渠道"] input').element as HTMLInputElement).value).toBe("");

    mockedCallControl.mockResolvedValueOnce({});
    await list()
      .findAll("button")
      .find(button => button.text() === "删除")!
      .trigger("click");
    await flushPromises();
    expect(mockedCallControl).toHaveBeenLastCalledWith("monitor", "DeleteNotificationChannel", { channel_id: "nc_1" });
    expect(
      list()
        .findAll(".notification-list__url")
        .map(item => item.text())
    ).toEqual([feishu]);
    expect(page.text()).toContain("告警推送：飞书（已配置）");
  });

  it("adds a DingTalk channel with its signing secret and never shows the secret", async () => {
    vi.spyOn(Message, "success").mockImplementation(() => ({ close: () => undefined }));
    const dingtalk = "https://oapi.dingtalk.com/robot/send?access_token=0f6c3c1e";
    const page = render(healthy);
    await flushPromises();
    mockedCallControl.mockResolvedValueOnce({ channels: [] });
    await page
      .findAll("button")
      .find(button => button.text() === "消息通知设置")!
      .trigger("click");
    await flushPromises();
    const section = () => page.find('[aria-label="添加通知渠道"]');
    // 企业微信的群机器人没有密钥，输入框不出现。
    expect(section().find('input[type="password"]').exists()).toBe(false);

    await section().find("select").setValue("dingtalk");
    expect(section().text()).toContain("加签");
    await section().find('input:not([type="password"])').setValue(dingtalk);
    await section().find('input[type="password"]').setValue(" SECabc ");

    mockedCallControl.mockResolvedValueOnce({
      channel: { channel_id: "nc_3", channel_type: "dingtalk", webhook_url: dingtalk, has_secret: true }
    });
    await page
      .findAll("button")
      .find(button => button.text() === "添加")!
      .trigger("click");
    await flushPromises();
    expect(mockedCallControl).toHaveBeenLastCalledWith("monitor", "AddNotificationChannel", {
      channel_type: "dingtalk",
      webhook_url: dingtalk,
      purpose: "all",
      secret: "SECabc"
    });
    const list = page.find('[aria-label="通知渠道"]');
    expect(list.text()).toContain("钉钉");
    expect(list.text()).toContain("已设置密钥");
    expect(list.text()).not.toContain("SECabc");
    expect((section().find('input[type="password"]').element as HTMLInputElement).value).toBe("");
  });

  it("supports configuring and updating notification channel purpose and excludes digest-only channels from alert summary", async () => {
    vi.spyOn(Message, "success").mockImplementation(() => ({ close: () => undefined }));
    const wecom = "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=11111111";
    const digestHook = "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=22222222";
    const page = render({ ...healthy, notification: { channel_count: 1, channel_types: ["wecom"] } });
    await flushPromises();

    mockedCallControl.mockResolvedValueOnce({
      channels: [{ channel_id: "nc_1", channel_type: "wecom", webhook_url: wecom, purpose: "all" }]
    });
    await page
      .findAll("button")
      .find(button => button.text() === "消息通知设置")!
      .trigger("click");
    await flushPromises();

    // 新增一个仅日报渠道：页头告警推送仍只计 1 个
    const section = () => page.find('[aria-label="添加通知渠道"]');
    const purposeSelect = section().findAll("select")[1];
    await purposeSelect.setValue("digest");
    await section().find("input").setValue(digestHook);
    mockedCallControl.mockResolvedValueOnce({
      channel: { channel_id: "nc_2", channel_type: "wecom", webhook_url: digestHook, purpose: "digest" }
    });
    await page
      .findAll("button")
      .find(button => button.text() === "添加")!
      .trigger("click");
    await flushPromises();
    expect(mockedCallControl).toHaveBeenLastCalledWith("monitor", "AddNotificationChannel", {
      channel_type: "wecom",
      webhook_url: digestHook,
      purpose: "digest"
    });
    expect(page.text()).toContain("告警推送：企业微信（已配置）");

    // 把 nc_1 也改成 digest：告警推送变为未配置
    mockedCallControl.mockResolvedValueOnce({
      channel: { channel_id: "nc_1", channel_type: "wecom", webhook_url: wecom, purpose: "digest" }
    });
    const rowPurposeSelects = page.find('[aria-label="通知渠道"]').findAll("select");
    await rowPurposeSelects[0].setValue("digest");
    await flushPromises();
    expect(mockedCallControl).toHaveBeenLastCalledWith("monitor", "UpdateNotificationChannel", {
      channel_id: "nc_1",
      purpose: "digest"
    });
    expect(page.text()).toContain("告警推送：未配置");
  });

  it("keeps original channel purpose and alert summary when purpose update fails", async () => {
    const errorSpy = vi.spyOn(Message, "error").mockImplementation(() => ({ close: () => undefined }));
    const wecom = "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=33333333";
    const page = render({ ...healthy, notification: { channel_count: 1, channel_types: ["wecom"] } });
    await flushPromises();

    mockedCallControl.mockResolvedValueOnce({
      channels: [{ channel_id: "nc_1", channel_type: "wecom", webhook_url: wecom, purpose: "all" }]
    });
    await page
      .findAll("button")
      .find(button => button.text() === "消息通知设置")!
      .trigger("click");
    await flushPromises();

    mockedCallControl.mockRejectedValueOnce(new Error("渠道用途更新失败"));
    const rowSelect = page.find('[aria-label="通知渠道"] select');
    await rowSelect.setValue("digest");
    await flushPromises();

    expect(errorSpy).toHaveBeenCalledWith("渠道用途更新失败");
    expect((rowSelect.element as HTMLSelectElement).value).toBe("all");
    expect(page.text()).toContain("告警推送：企业微信（已配置）");
  });

  it("always labels component chips with their names", async () => {
    const page = render(healthy);
    await flushPromises();
    const chip = page.find('[aria-label="组件"] .component-chip');
    expect(chip.text()).toBe("管理后台");
    expect(page.find('[aria-label="组件"]').text()).not.toContain("只显示状态点");
  });

  it("always shows notification settings: the console has a single user with full access", async () => {
    const page = render(healthy);
    await flushPromises();
    expect(page.findAll("button").some(button => button.text() === "消息通知设置")).toBe(true);
  });

  it("stacks every health layer on its own row so no side-by-side gap appears", async () => {
    const page = render(healthy);
    await flushPromises();
    const labels = page.findAll(".layers > .layer").map(layer => layer.attributes("aria-label"));
    expect(labels).toEqual(["组件", "主机", "数据链路", "业务检查"]);
    expect(page.find(".layer--wide").exists()).toBe(false);
  });

  it("uses the structured overview endpoint", async () => {
    mockedCallControl.mockResolvedValue({ overview: healthy });
    await monitorApi.getOverview({ space_id: "crypto" });
    expect(mockedCallControl).toHaveBeenLastCalledWith("monitor", "GetHealthOverview", { space_id: "crypto" });
  });
});
