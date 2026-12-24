<template>
  <div class="moox-page health-monitor-page">
    <div class="moox-inner monitor">
      <header class="monitor-head">
        <div>
          <h2>监控告警</h2>
          <p class="muted">先看结论和进行中的告警；正常的部分自动收起</p>
        </div>
        <a-space>
          <span class="muted">告警推送：{{ notificationLabel }}</span>
          <a-button :loading="loading" @click="refresh()">刷新</a-button>
          <a-button type="outline" @click="openNotification">消息通知设置</a-button>
        </a-space>
      </header>

      <section class="verdict" :class="`is-${conclusion.tone}`" role="status" aria-live="polite">
        <span class="verdict-icon"><component :is="toneIcon(conclusion.tone)" /></span>
        <div class="verdict-main">
          <h3>{{ conclusion.title }}</h3>
          <p v-if="conclusion.detail">{{ conclusion.detail }}</p>
          <p v-if="loaded && !overview.topology_known && groups.length">部署清单尚未完成同步，组件健康状态可能不完整</p>
        </div>
        <div class="verdict-meta">
          <span :title="loadedAt ? fullTime(loadedAt) : undefined">{{
            loadedAt ? `${relativeTime(loadedAt, clockMs)}更新` : "尚未读取"
          }}</span>
          <span>每 30 秒刷新</span>
        </div>
      </section>

      <section v-if="groups.length" class="health-section" aria-label="当前告警">
        <h3 class="section-title">当前告警<small>持续最久的在前；同一分钟内触发的合并为一组</small></h3>
        <div class="alert-list">
          <article v-for="group in groups" :key="group.key" class="tile alert-group">
            <header v-if="group.lines.length > 1" class="alert-group__head" :class="`is-${group.tone}`">
              <span>{{ group.lines.length }} 项同一时间触发，可能是同一个原因</span>
              <span class="duration">{{ group.duration }}</span>
            </header>
            <div v-for="line in group.lines" :key="line.key" class="alert-line" :class="`is-${line.tone}`">
              <button
                type="button"
                class="alert-line__main"
                :aria-expanded="expandedAlert === line.key"
                @click="toggleAlert(line.key)"
              >
                <span class="dot" />
                <span class="alert-line__title">{{ line.title }}</span>
                <span class="tag">{{ line.severity }}</span>
                <span v-if="line.recovering" class="tag tag--ok">已恢复，确认中</span>
                <span v-if="group.lines.length === 1" class="duration">{{ line.duration }}</span>
              </button>
              <p class="alert-line__reason">{{ line.reason }}</p>
              <div v-if="line.note.length" class="alert-line__note">
                <p v-for="text in line.note" :key="text">{{ text }}</p>
              </div>
              <div class="alert-line__foot">
                <span class="chip">{{ line.layer }}</span>
                <a class="locator" :href="line.link.href" @click="switchSpaceFor(line.link)">{{ line.link.label }} →</a>
              </div>
              <div v-if="expandedAlert === line.key" class="alert-line__detail">
                <dl class="facts">
                  <template v-for="fact in line.facts" :key="fact.label">
                    <dt>{{ fact.label }}</dt>
                    <dd :title="fact.title">{{ fact.value }}</dd>
                  </template>
                </dl>
                <RawError :value="line.rawError" />
              </div>
            </div>
          </article>
        </div>
      </section>

      <section v-if="loaded" class="health-section" aria-label="告警经过">
        <h3 class="section-title">
          最近 {{ timeline.windowHours }} 小时<small>{{ timelineSummary }}</small>
        </h3>
        <div class="tile timeline">
          <p v-if="!timeline.rows.length" class="empty">最近 {{ timeline.windowHours }} 小时没有告警</p>
          <div v-for="row in visibleIncidents" :key="row.key" class="incident" :class="`is-${row.tone}`">
            <span class="incident__time">{{ row.time }}</span>
            <span class="dot" />
            <span class="incident__title" :title="row.reason || row.title"
              >{{ row.title }}<em v-if="row.others.length"> + {{ othersText(row.others) }}</em></span
            >
            <span class="incident__flags">
              <span v-if="row.notifyFailed" class="chip chip--bad">推送失败</span>
              <span v-if="row.reminders" class="chip">提醒 {{ row.reminders }} 次</span>
            </span>
            <span class="incident__outcome" :class="{ 'is-active': row.active }"
              >{{ row.outcome }}<template v-if="row.flap"> · 闪断</template></span
            >
            <p v-for="(text, index) in row.processes" :key="index" class="incident__processes">{{ text }}</p>
          </div>
          <button
            v-if="showAllIncidents || hiddenIncidents"
            type="button"
            class="link-button"
            @click="showAllIncidents = !showAllIncidents"
          >
            {{ showAllIncidents ? "收起" : hiddenIncidentsText }}
          </button>
        </div>
      </section>

      <section v-if="loaded" class="health-section" aria-label="分层健康">
        <h3 class="section-title">分层健康<small>只列出需要关注的项，点“展开”看全部</small></h3>
        <div class="layers">
          <article class="tile layer" aria-label="组件" :class="`is-${layers.components.tone}`">
            <header class="tile-head">
              <h4><span class="dot" />组件</h4>
              <span class="muted">{{ layerCountText(layers.components) }}</span>
            </header>
            <div class="host-rows">
              <div v-for="host in componentHosts" :key="host.hostId" class="host-row">
                <span class="host-row__name">{{ host.hostId }}</span>
                <span class="chips">
                  <button
                    v-for="chip in host.chips"
                    :key="chip.key"
                    type="button"
                    class="component-chip"
                    :class="`is-${chip.tone}`"
                    :title="`${chip.name} · ${chip.status}`"
                    :aria-label="`${chip.name}（${host.hostId}）：${chip.status}`"
                    @click="openComponent(chip.item)"
                  >
                    <span class="dot" /><span>{{ chip.name }}</span>
                  </button>
                </span>
              </div>
              <p v-if="!componentHosts.length" class="empty">暂无组件部署</p>
            </div>
            <ul v-if="componentIssues.length || unregistered.length" class="issues">
              <li v-for="chip in componentIssues" :key="chip.key" :class="`is-${chip.tone}`">
                <button type="button" @click="openComponent(chip.item)">
                  <span class="dot" />{{ chip.name }}（{{ chip.item.host_id }}）<em>{{ chip.reason || chip.status }}</em>
                </button>
              </li>
              <li v-for="item in unregistered" :key="`${item.host_id}/${item.component_id}`" class="is-warn">
                <button type="button" @click="openComponent(item)">
                  <span class="dot" />未登记进程 {{ item.name || item.component_id }}（{{ item.host_id }}）<em>{{
                    item.reason
                  }}</em>
                </button>
              </li>
            </ul>
          </article>

          <article class="tile layer" aria-label="主机" :class="`is-${layers.hosts.tone}`">
            <header class="tile-head">
              <h4><span class="dot" />主机</h4>
              <span class="muted">{{ layerCountText(layers.hosts) }}</span>
            </header>
            <div class="host-cards">
              <div v-for="host in hosts" :key="host.key" class="host-card" :class="`is-${host.tone}`">
                <div class="host-card__head">
                  <span class="dot" /><strong>{{ host.title }}</strong
                  ><span class="muted">{{ host.subtitle }}</span>
                  <a class="host-card__link" :href="host.href">主机监控 →</a>
                </div>
                <div class="meters">
                  <div v-for="item in host.meters" :key="item.label" class="meter-row" :class="`is-${item.tone}`">
                    <span class="meter-row__label">{{ item.label }}</span>
                    <span class="meter" :title="item.threshold ? `告警阈值 ${item.threshold}%` : '没有告警阈值'">
                      <i :style="{ width: `${Math.min(100, item.value ?? 0)}%` }" />
                      <b v-if="item.threshold" :style="{ left: `${item.threshold}%` }" />
                    </span>
                    <span class="meter-row__value">{{ item.value === null ? "暂无" : `${item.value.toFixed(1)}%` }}</span>
                    <span class="meter-row__capacity" :title="item.capacityTitle">{{ item.capacity }}</span>
                  </div>
                </div>
                <p v-if="host.tone !== 'ok'" class="host-card__reason">{{ host.reason }}</p>
                <small class="muted" :title="host.lastReportedTitle">最后上报 {{ host.lastReported }}</small>
              </div>
              <p v-if="!hosts.length" class="empty">暂无主机</p>
            </div>
          </article>

          <article class="tile layer" aria-label="数据链路" :class="`is-${layers.pipeline.tone}`">
            <header class="tile-head">
              <h4><span class="dot" />数据链路</h4>
              <span class="tile-head__side">
                <span class="muted">{{ layerCountText(layers.pipeline) }}</span>
                <span class="view-toggle" role="group" aria-label="数据链路视图">
                  <button type="button" :class="{ active: pipelineView === 'table' }" @click="pipelineView = 'table'">
                    表格
                  </button>
                  <button type="button" :class="{ active: pipelineView === 'chart' }" @click="pipelineView = 'chart'">
                    曲线
                  </button>
                </span>
              </span>
            </header>
            <div class="stages">
              <template v-for="(stage, index) in stages" :key="stage.id">
                <icon-arrow-right v-if="index" class="stage-arrow" />
                <span class="stage" :class="`is-${stage.tone}`" :title="stage.note">
                  <span class="dot" />{{ stage.label }}
                  <em>{{ stage.total ? `${stage.healthy}/${stage.total}` : stage.note }}</em>
                </span>
              </template>
            </div>
            <arrival-chart v-if="pipelineView === 'chart'" :overview="overview" :now-ms="nowMs" />
            <div v-else-if="datasetGroups.length" class="table-scroll">
              <table class="dataset-table">
                <thead>
                  <tr>
                    <th>数据集</th>
                    <th>周期</th>
                    <th>最新K线</th>
                    <th title="此刻按交易日历应已收线的最新一根">预期K线</th>
                    <th>到达延迟</th>
                    <th>允许迟到</th>
                    <th>状态</th>
                  </tr>
                </thead>
                <tbody v-for="group in datasetGroups" :key="group.id" :aria-label="group.label">
                  <tr class="group-row">
                    <th colspan="7">
                      {{ group.label }}<small>{{ group.summary }}</small>
                    </th>
                  </tr>
                  <tr v-for="row in group.rows" :key="row.key" class="dataset-row" :class="`is-${row.tone}`">
                    <td>
                      <span class="dot" />{{ row.name }}<small>{{ row.spaceId }}</small>
                    </td>
                    <td>{{ formatBar(row.freq) }}</td>
                    <td>{{ row.latest }}</td>
                    <td class="expected" :class="`is-${row.expectedTone}`" :title="row.expectedTitle">{{ row.expected }}</td>
                    <td class="lag" :class="`is-${row.delayTone}`" :title="row.delayTitle">{{ row.delay }}</td>
                    <td>{{ row.limit }}</td>
                    <td class="status-cell">{{ row.attention ? row.reason || row.status : row.status }}</td>
                  </tr>
                </tbody>
              </table>
            </div>
            <footer v-if="pipelineView === 'table'" class="tile-foot">
              <span v-if="!datasetGroups.length" class="muted">{{ pipelineQuiet }}</span>
              <button v-if="allDatasetRows.length" type="button" class="link-button" @click="toggleExpand('pipeline')">
                {{ expanded.pipeline ? "只看需要关注的" : `展开全部 ${allDatasetRows.length} 条` }}
              </button>
            </footer>
          </article>

          <article class="tile layer" aria-label="业务检查" :class="`is-${layers.business.tone}`">
            <header class="tile-head">
              <h4><span class="dot" />业务检查</h4>
              <span class="muted">{{ layerCountText(layers.business) }}</span>
            </header>
            <div class="kinds">
              <span v-for="kind in business" :key="kind.kind" class="stage" :class="`is-${kind.tone}`">
                <span class="dot" />{{ kind.label
                }}<em
                  >{{ kind.healthy }}/{{ kind.total - kind.inactive
                  }}<template v-if="kind.inactive"> · {{ kind.inactive }} 停用</template></em
                >
              </span>
            </div>
            <ul v-if="businessRows.length" class="issues issues--detail">
              <li v-for="item in businessRows" :key="item.key" :class="`is-${item.tone}`">
                <div>
                  <span class="dot" />{{ item.title }}<em>{{ item.attention ? item.reason : item.status }}</em>
                  <small class="muted" :title="item.checkedAtTitle">{{ item.spaceId }} · {{ item.checkedAt }}</small>
                </div>
                <RawError v-if="item.attention" :value="item.rawError" />
              </li>
            </ul>
            <footer class="tile-foot">
              <span v-if="!businessRows.length" class="muted">{{ businessQuiet }}</span>
              <button v-if="businessCount" type="button" class="link-button" @click="toggleExpand('business')">
                {{ expanded.business ? "只看需要关注的" : `展开全部 ${businessCount} 项` }}
              </button>
            </footer>
          </article>
        </div>
      </section>
    </div>

    <a-modal v-model:visible="notificationVisible" title="消息通知设置" width="min(780px, 100vw)" :footer="false">
      <p class="muted notification-intro">
        按渠道用途分流推送：故障告警发往「仅告警 / 全部」渠道，资产日报发往「仅日报 / 全部」渠道；全部删除后不再推送到站外。
      </p>
      <ul class="notification-list" aria-label="通知渠道">
        <li v-for="channel in channels" :key="channel.channel_id">
          <span class="notification-list__type">{{ channelName(channel.channel_type) }}</span>
          <span class="notification-list__url">{{ channel.webhook_url }}</span>
          <a-select
            :model-value="channel.purpose || 'all'"
            size="mini"
            class="notification-list__purpose"
            aria-label="渠道用途"
            :disabled="isChannelBusy(channel.channel_id)"
            @update:model-value="(value: unknown) => changeChannelPurpose(channel, value as NotificationPurpose)"
          >
            <a-option value="all">全部</a-option>
            <a-option value="alert">仅告警</a-option>
            <a-option value="digest">仅日报</a-option>
          </a-select>
          <span v-if="channel.has_secret" class="muted notification-list__secret">已设置密钥</span>
          <a-button
            size="mini"
            type="text"
            :disabled="isChannelBusy(channel.channel_id)"
            :loading="testing.has(channel.channel_id || '')"
            @click="testChannel(channel)"
            >发送测试</a-button
          >
          <a-button
            size="mini"
            type="text"
            status="danger"
            :disabled="isChannelBusy(channel.channel_id)"
            :loading="removing.has(channel.channel_id || '')"
            @click="removeChannel(channel)"
            >删除</a-button
          >
          <p
            v-if="testResults[channel.channel_id || '']"
            class="notification-list__result"
            :class="{ 'is-failed': !testResults[channel.channel_id || ''].ok }"
          >
            {{ testResults[channel.channel_id || ""].text }}
          </p>
        </li>
        <li v-if="!channels.length" class="notification-list__empty muted">还没有通知渠道，告警与日报不会推送到站外平台</li>
      </ul>
      <section class="notification-add" aria-label="添加通知渠道">
        <h4>添加通知渠道</h4>
        <div class="notification-add__row">
          <a-select v-model="draft.channel_type" class="notification-add__type" aria-label="通知平台"
            ><a-option value="wecom">企业微信</a-option><a-option value="feishu">飞书</a-option
            ><a-option value="dingtalk">钉钉</a-option><a-option value="webhook">通用 Webhook</a-option></a-select
          >
          <a-select v-model="draft.purpose" class="notification-add__purpose" aria-label="新增渠道用途">
            <a-option value="all">全部</a-option>
            <a-option value="alert">仅告警</a-option>
            <a-option value="digest">仅日报</a-option>
          </a-select>
          <a-input
            v-model="draft.webhook_url"
            aria-label="Webhook URL"
            :placeholder="draft.channel_type === 'webhook' ? '接收推送的公网 HTTPS 地址' : '群机器人的 HTTPS Webhook URL'"
            allow-clear
            @press-enter="addChannel"
          />
          <a-button type="primary" status="success" :loading="adding" @click="addChannel">添加</a-button>
        </div>
        <div v-if="draftSecretAllowed" class="notification-add__secret">
          <a-input-password
            v-model="draft.secret"
            aria-label="密钥"
            placeholder="密钥（选填）"
            allow-clear
            @press-enter="addChannel"
          />
          <p class="muted">{{ draftSecretHint }}</p>
        </div>
      </section>
    </a-modal>

    <a-drawer v-model:visible="detailVisible" title="组件详情" width="min(760px, 100vw)" :footer="false">
      <div v-if="selected" class="detail">
        <h3>
          {{ selected.name || selected.component_id }}<small>{{ selected.host_id }} · {{ selected.component_id }}</small>
        </h3>
        <p>{{ selected.reason }}</p>
        <dl class="facts">
          <dt>当前状态</dt>
          <dd>{{ statusLabel(selected.status) }}</dd>
          <dt>状态开始</dt>
          <dd>{{ formatInstant(selected.status_since, displayZone) }}</dd>
        </dl>
        <h4>指标上报 · {{ statusLabel(selected.reporter?.status) }}</h4>
        <p>
          {{ selected.reporter?.reason
          }}<small> · 最后上报 {{ formatInstant(selected.reporter?.checked_at, displayZone) }}</small>
        </p>
        <template v-if="selected.readiness">
          <h4>就绪 · {{ selected.readiness === "ready" ? "已就绪" : "未就绪" }}</h4>
          <p v-if="selected.readiness === 'not_ready'">{{ selected.not_ready_reason || "组件报告未就绪，没有说明原因" }}</p>
        </template>
        <div v-if="selected.instances?.length" class="table-scroll">
          <table>
            <thead>
              <tr>
                <th>实例</th>
                <th>版本</th>
                <th>状态</th>
                <th>最后上报</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="item in selected.instances" :key="`${item.instance_id}:${item.boot_id}`">
                <td>
                  {{ item.instance_id }}<small>{{ item.boot_id }}</small>
                </td>
                <td>{{ item.version }}</td>
                <td>{{ statusLabel(item.status) }}</td>
                <td>{{ formatInstant(item.last_reported_at, displayZone) }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </a-drawer>
  </div>
</template>

<script setup lang="ts">
import { useSpaceStore } from "@/store/modules/space";
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from "vue";
import { Message, Modal } from "@arco-design/web-vue";
import { useRoute, useRouter } from "vue-router";
import {
  monitorApi,
  type HealthComponent,
  type HealthOverview,
  type NotificationChannel,
  type NotificationPurpose
} from "@/api/monitor";
import { usePolling } from "@/hooks/usePolling";
import { createLatestRequestGuard } from "@/utils/latest-request";
import { createSubmitScope } from "@/utils/submit-scope";
import { statusLabel, toneIcon } from "./health-display";
import { formatInstant, fullTime, relativeTime } from "@/utils/time-zone";
import {
  alertGroups,
  businessKinds,
  componentsByHost,
  hostCards,
  incidentTimeline,
  layerCountText,
  layerSummaries,
  pipelineStages,
  serverNow,
  verdict,
  type LayerKey,
  type LayerSummary
} from "./monitor-model";
import ArrivalChart from "./arrival-chart.vue";
import RawError from "./raw-error.vue";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { formatBar } from "@/utils/frequency";

// 页面时间按 UTC显示
const displayZone = useDisplayZone("global");

const overview = ref<HealthOverview>({});
const loading = ref(false);
const loaded = ref(false);
const error = ref("");
const loadedAt = ref("");
const clockMs = ref(Date.now());
// 展开状态写进 URL（?expand=pipeline,business&alert=<key>）：切到别的标签页再回来、刷新后仍是展开的
const route = useRoute();
const router = useRouter();
const firstQuery = (value: unknown) => String((Array.isArray(value) ? value[0] : value) ?? "");
const expandSet = computed(() => new Set(firstQuery(route.query.expand).split(",").filter(Boolean)));
const expandedAlert = computed(() => firstQuery(route.query.alert));
function writeQuery(patch: Record<string, string | undefined>) {
  const next = Object.fromEntries(
    Object.entries({ ...route.query, ...patch }).filter(([, value]) => value !== undefined && value !== "")
  );
  void router.replace({ query: next });
}
function toggleExpand(key: "pipeline" | "business") {
  const set = new Set(expandSet.value);
  if (set.has(key)) set.delete(key);
  else set.add(key);
  writeQuery({ expand: [...set].sort().join(",") || undefined });
}
function toggleAlert(key: string) {
  writeQuery({ alert: expandedAlert.value === key ? undefined : key });
}
const showAllIncidents = ref(false);
const expanded = computed(() => ({ pipeline: expandSet.value.has("pipeline"), business: expandSet.value.has("business") }));
/** 数据链路的视图：表格（各数据集当前状态）或曲线（一条链路某一天逐根 K 线的到达延迟）。 */
const pipelineView = ref<"table" | "chart">("table");
const detailVisible = ref(false);
const selected = ref<HealthComponent | null>(null);
const notificationVisible = ref(false);
const channels = ref<NotificationChannel[]>([]);
const draft = reactive<{ channel_type: string; webhook_url: string; secret: string; purpose: NotificationPurpose }>({
  channel_type: "wecom",
  webhook_url: "",
  secret: "",
  purpose: "all"
});
// 飞书（签名校验）、钉钉（加签）、通用 Webhook（签名请求头）可以带密钥，企业微信没有；密钥只写不读，要改就删掉渠道重加。
const draftSecretAllowed = computed(() => draft.channel_type !== "wecom");
const draftSecretHint = computed(() => {
  if (draft.channel_type === "feishu") return "机器人的安全设置开了“签名校验”就填它的密钥；没开就留空。";
  if (draft.channel_type === "dingtalk")
    return "机器人的安全设置选了“加签”就填它的密钥（SEC 开头）；选的是“自定义关键词”不用填，把关键词设成 MooX。";
  return "推送的是固定格式的 JSON，地址必须是公网 HTTPS。填了密钥，请求会带 X-MooX-Timestamp 和 X-MooX-Signature 两个请求头，接收方可以据此校验来源。";
});
const adding = ref(false);
const updatingPurpose = ref<Set<string>>(new Set());
const removing = ref<Set<string>>(new Set());
const testing = ref<Set<string>>(new Set());
// 每个渠道最近一次测试的结果，关掉弹窗即清
const testResults = ref<Record<string, { ok: boolean; text: string }>>({});
const isChannelBusy = (id: string | undefined) =>
  Boolean(id && (updatingPurpose.value.has(id) || removing.value.has(id) || testing.value.has(id)));
const setBusy = (bucket: typeof updatingPurpose, id: string, busy: boolean) => {
  const next = new Set(bucket.value);
  if (busy) next.add(id);
  else next.delete(id);
  bucket.value = next;
};
// 弹窗打开/关闭/卸载会话号：允许同一弹窗内多行渠道并发更新，同时在关闭、重开或卸载后忽略一切迟到响应。
let notificationSession = 0;
const refreshGuard = createLatestRequestGuard();

const nowMs = computed(() => serverNow(overview.value, clockMs.value));
const groups = computed(() => alertGroups(overview.value, nowMs.value));
const layerList = computed(() => layerSummaries(overview.value));
const layers = computed(
  () => Object.fromEntries(layerList.value.map(item => [item.key, item])) as Record<LayerKey, LayerSummary>
);
const conclusion = computed(() =>
  verdict({
    overview: overview.value,
    loaded: loaded.value,
    error: error.value,
    nowMs: clockMs.value
  })
);
const timeline = computed(() => incidentTimeline(overview.value, nowMs.value));
// 默认只看最近几条非闪断的经过；其余（含 1 分钟内自愈的闪断）收起，避免长列表把分层健康挤到很远。
const INCIDENT_PREVIEW_ROWS = 8;
const visibleIncidents = computed(() =>
  showAllIncidents.value ? timeline.value.rows : timeline.value.rows.filter(row => !row.flap).slice(0, INCIDENT_PREVIEW_ROWS)
);
const hiddenIncidents = computed(() => timeline.value.rows.length - visibleIncidents.value.length);
const hiddenIncidentsText = computed(() => {
  const flaps = timeline.value.flaps;
  return `展开其余 ${hiddenIncidents.value} 条${flaps ? `（含 ${flaps} 条 1 分钟内自愈的闪断）` : ""}`;
});
const timelineSummary = computed(() => {
  const { total, rows, flaps, active } = timeline.value;
  if (!total) return "没有告警";
  const parts = [`${total} 次告警`];
  if (rows.length < total) parts.push(`同一时间触发的合并为 ${rows.length} 条`);
  if (flaps) parts.push(`${flaps} 条 1 分钟内自愈`);
  if (active) parts.push(`${active} 条进行中`);
  return parts.join(" · ");
});
const componentHosts = computed(() => componentsByHost(overview.value));
const componentIssues = computed(() => componentHosts.value.flatMap(host => host.chips.filter(chip => chip.attention)));
const unregistered = computed(() => overview.value.unregistered || []);
const hosts = computed(() => hostCards(overview.value, nowMs.value));
const stages = computed(() => pipelineStages(overview.value, nowMs.value));
const allDatasetRows = computed(() => stages.value.flatMap(stage => stage.rows));
// 数据集按环节分组：展开时列出全部，收起时只列需要关注的行，没有需要关注的环节不出现。
const datasetGroups = computed(() =>
  stages.value
    .map(stage => {
      const attention = stage.rows.filter(row => row.attention).length;
      return {
        id: stage.id,
        label: stage.label,
        summary: `${stage.rows.length} 个数据集${attention ? ` · ${attention} 个需要关注` : ""}`,
        rows: expanded.value.pipeline ? stage.rows : stage.rows.filter(row => row.attention)
      };
    })
    .filter(group => group.rows.length)
);
const pipelineQuiet = computed(() =>
  allDatasetRows.value.length ? `${allDatasetRows.value.length} 条数据链路都在按时更新` : "暂无数据集观测"
);
const business = computed(() => businessKinds(overview.value, nowMs.value));
const businessCount = computed(() => business.value.reduce((sum, kind) => sum + kind.total, 0));
const businessRows = computed(() =>
  business.value.flatMap(kind => (expanded.value.business ? kind.items : kind.items.filter(item => item.attention)))
);
const businessQuiet = computed(() => (businessCount.value ? "没有需要关注的业务检查" : "暂无业务检查"));
const notificationLabel = computed(() => {
  const summary = overview.value.notification;
  const count = summary?.channel_count || 0;
  if (!count) return "未配置";
  const platforms = [...new Set((summary?.channel_types || []).map(type => channelName(type)))].join("、");
  return count > 1 ? `${platforms}（${count} 个渠道）` : `${platforms}（已配置）`;
});

function channelName(type?: string) {
  return (
    ({ wecom: "企业微信", feishu: "飞书", dingtalk: "钉钉", webhook: "通用 Webhook" } as Record<string, string>)[type || ""] ||
    type ||
    ""
  );
}

function othersText(titles: string[]) {
  return titles.length > 2 ? `${titles.slice(0, 2).join("、")} 等 ${titles.length} 项` : titles.join("、");
}

/** 30 秒的后台刷新与手动刷新共用：失败写在页面上（保留上次的数据）。 */
async function refresh() {
  const request = refreshGuard.begin();
  loading.value = true;
  try {
    const rsp = await monitorApi.getOverview({});
    if (!rsp.overview) throw new Error("健康概览响应缺失");
    if (request.isLatest()) {
      overview.value = rsp.overview;
      loaded.value = true;
      error.value = "";
      loadedAt.value = new Date().toISOString();
    }
  } catch (err) {
    if (request.isLatest()) error.value = err instanceof Error ? err.message : "健康数据加载失败";
  } finally {
    if (request.isLatest()) loading.value = false;
  }
}

function openComponent(item: HealthComponent) {
  selected.value = item;
  detailVisible.value = true;
}

async function openNotification() {
  try {
    const rsp = await monitorApi.listNotificationChannels();
    channels.value = rsp.channels || [];
    syncNotificationSummary();
    draft.webhook_url = "";
    draft.secret = "";
    draft.purpose = "all";
    notificationVisible.value = true;
  } catch (err) {
    Message.error(err instanceof Error ? err.message : "通知渠道加载失败");
  }
}
// 页头的“告警推送”只统计接收故障告警的渠道（alert / all），与后端 GetHealthOverview 口径一致。
function syncNotificationSummary() {
  const alertChannels = channels.value.filter(channel => (channel.purpose || "all") !== "digest");
  overview.value.notification = {
    channel_count: alertChannels.length,
    channel_types: alertChannels.map(channel => channel.channel_type || "")
  };
}
async function addChannel() {
  const url = draft.webhook_url.trim();
  if (!url) {
    Message.warning("请填写 Webhook URL");
    return;
  }
  const session = notificationSession;
  const submission = notificationScope.begin();
  adding.value = true;
  try {
    const secret = draftSecretAllowed.value ? draft.secret.trim() : "";
    const rsp = await monitorApi.addNotificationChannel({
      channel_type: draft.channel_type,
      webhook_url: url,
      purpose: draft.purpose,
      ...(secret ? { secret } : {})
    });
    if (session !== notificationSession || !submission.isCurrent()) return;
    if (rsp.channel) channels.value = [...channels.value, rsp.channel];
    syncNotificationSummary();
    draft.webhook_url = "";
    draft.secret = "";
    draft.purpose = "all";
    Message.success("已添加通知渠道");
    if (rsp.channel) void testChannel(rsp.channel);
  } catch (err) {
    if (session === notificationSession && submission.isCurrent()) {
      Message.error(err instanceof Error ? err.message : "添加通知渠道失败");
    }
  } finally {
    if (session === notificationSession && submission.isCurrent()) adding.value = false;
  }
}
// 令牌、签名、关键词填错只有真发一次才知道：新增后自动发一条，之后可以手动再发
async function testChannel(channel: NotificationChannel) {
  const id = channel.channel_id || "";
  if (!id || isChannelBusy(id)) return;
  const session = notificationSession;
  setBusy(testing, id, true);
  try {
    await monitorApi.testNotificationChannel({ channel_id: id });
    if (session === notificationSession) {
      testResults.value = { ...testResults.value, [id]: { ok: true, text: "测试消息已送达，请到群里确认" } };
    }
  } catch (err) {
    if (session === notificationSession) {
      const text = err instanceof Error ? err.message : "测试消息没有送达";
      testResults.value = { ...testResults.value, [id]: { ok: false, text } };
    }
  } finally {
    if (session === notificationSession) setBusy(testing, id, false);
  }
}
async function changeChannelPurpose(channel: NotificationChannel, nextPurpose: NotificationPurpose) {
  const id = channel.channel_id || "";
  if (!id || (channel.purpose || "all") === nextPurpose || isChannelBusy(id)) return;
  const session = notificationSession;
  setBusy(updatingPurpose, id, true);
  try {
    const rsp = await monitorApi.updateNotificationChannel({ channel_id: id, purpose: nextPurpose });
    if (session !== notificationSession) return;
    const updated = rsp.channel || { ...channel, purpose: nextPurpose };
    channels.value = channels.value.map(item => (item.channel_id === id ? updated : item));
    syncNotificationSummary();
    Message.success("已更新渠道用途");
  } catch (err) {
    if (session === notificationSession) {
      Message.error(err instanceof Error ? err.message : "更新渠道用途失败");
    }
  } finally {
    if (session === notificationSession) setBusy(updatingPurpose, id, false);
  }
}
let activeDeleteModal: { close: () => void } | null = null;
function closeDeleteModal() {
  activeDeleteModal?.close();
  activeDeleteModal = null;
}

function removeChannel(channel: NotificationChannel) {
  if (isChannelBusy(channel.channel_id)) return;
  const session = notificationSession;
  const last = channels.value.length === 1;
  closeDeleteModal();
  let handle: { close: () => void } | null = null;
  handle = Modal.warning({
    title: "删除通知渠道",
    content: last
      ? "这是最后一个渠道，删除后告警和日报都将不再推送到站外。是否继续？"
      : `删除后不再向这个${channelName(channel.channel_type)}渠道推送消息，是否继续？`,
    hideCancel: false,
    onClose: () => {
      if (activeDeleteModal === handle) activeDeleteModal = null;
    },
    onOk: () => {
      if (session !== notificationSession) return;
      void deleteChannel(channel, session);
    }
  });
  activeDeleteModal = handle;
}
async function deleteChannel(channel: NotificationChannel, session = notificationSession) {
  const id = channel.channel_id || "";
  if (session !== notificationSession || !id || isChannelBusy(id)) return;
  setBusy(removing, id, true);
  try {
    await monitorApi.deleteNotificationChannel({ channel_id: id });
    if (session !== notificationSession) return;
    channels.value = channels.value.filter(item => item.channel_id !== id);
    syncNotificationSummary();
    Message.success("已删除通知渠道");
  } catch (err) {
    if (session === notificationSession) {
      Message.error(err instanceof Error ? err.message : "删除通知渠道失败");
    }
  } finally {
    if (session === notificationSession) setBusy(removing, id, false);
  }
}

// 提交作用域：弹窗关闭或重新打开后，迟到的响应不能再改动重新加载的渠道列表
const notificationScope = createSubmitScope();
watch(notificationVisible, () => {
  notificationSession += 1;
  closeDeleteModal();
  notificationScope.invalidate();
  adding.value = false;
  updatingPurpose.value = new Set();
  removing.value = new Set();
  testing.value = new Set();
  testResults.value = {};
});

// 编辑通知设置时暂停轮询，避免刷新打断表单。
usePolling(
  () => refresh(),
  30000,
  () => !notificationVisible.value
);
let clock: number | undefined;
onMounted(() => {
  void refresh();
  clock = window.setInterval(() => (clockMs.value = Date.now()), 5000);
});
onBeforeUnmount(() => {
  if (clock !== undefined) window.clearInterval(clock);
  refreshGuard.invalidate();
  notificationSession += 1;
  closeDeleteModal();
  notificationScope.invalidate();
});

// 告警对象属于别的空间时（例如别的空间的数据集），先切到那个空间再打开链接
const spaceStoreForLinks = useSpaceStore();
function switchSpaceFor(link: { href: string; spaceId?: string }) {
  if (link.spaceId && link.spaceId !== spaceStoreForLinks.selectedSpaceId) spaceStoreForLinks.setSelectedSpace(link.spaceId);
}
</script>

<style scoped lang="scss">
// 状态色：正常绿、需关注橙、异常红、无观测灰；与首页一致，层次靠底色与留白。
.is-ok {
  --tone: rgb(var(--green-6));
  --tone-bg: rgb(var(--green-1));
}
.is-warn {
  --tone: rgb(var(--orange-6));
  --tone-bg: rgb(var(--orange-1));
}
.is-bad {
  --tone: rgb(var(--red-6));
  --tone-bg: rgb(var(--red-1));
}
.is-idle {
  --tone: var(--color-text-3);
  --tone-bg: var(--color-fill-2);
}

.health-monitor-page {
  height: 100%;
  overflow: auto;
}
.monitor {
  font-variant-numeric: tabular-nums;
}
h2,
h3,
h4,
p {
  margin: 0;
}
.muted,
small {
  color: var(--color-text-3);
}
small {
  font-size: 12px;
}
a {
  color: rgb(var(--primary-6));
}
.dot {
  display: inline-block;
  flex: none;
  width: 7px;
  height: 7px;
  margin-right: 6px;
  border-radius: 50%;
  background: var(--tone, var(--color-text-4));
  vertical-align: 1px;
}
.chip {
  padding: 0 6px;
  border-radius: 4px;
  background: var(--color-fill-2);
  color: var(--color-text-2);
  font-size: 12px;
  white-space: nowrap;
}
.chip--bad {
  background: rgb(var(--red-1));
  color: rgb(var(--red-6));
}
.link-button {
  padding: 0;
  border: 0;
  background: none;
  color: rgb(var(--primary-6));
  font-size: 12px;
  cursor: pointer;
}
.empty {
  padding: 8px 0;
  color: var(--color-text-3);
}
.tile {
  border-radius: 8px;
  background: var(--color-bg-2);
  box-shadow: 0 0 0 1px var(--color-neutral-3);
}

.monitor-head {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 16px;
  margin-bottom: var(--moox-space-4);
}
.monitor-head p {
  margin-top: 4px;
}

.verdict {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-start;
  gap: 12px;
  padding: var(--moox-space-4);
  border-radius: 8px;
  background: var(--tone-bg);
}
.verdict-icon {
  display: inline-flex;
  font-size: 24px;
  color: var(--tone);
}
.verdict-main {
  display: grid;
  flex: 1;
  min-width: 240px;
  gap: 4px;
}
.verdict-main h3 {
  color: var(--tone);
  font-size: 20px;
  font-weight: 600;
}
.verdict-main p {
  color: var(--color-text-2);
}
.verdict-meta {
  display: grid;
  gap: 2px;
  color: var(--color-text-3);
  font-size: 12px;
  text-align: right;
}

.health-section {
  margin-top: 24px;
}
.section-title {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  gap: 8px;
  margin-bottom: var(--moox-space-2);
  font-size: 15px;
  font-weight: 600;
}
.section-title small {
  font-weight: 400;
}

.alert-list {
  display: grid;
  gap: var(--moox-space-2);
}
.alert-group__head {
  display: flex;
  justify-content: space-between;
  padding: 8px 14px;
  border-radius: 8px 8px 0 0;
  background: var(--tone-bg);
  color: var(--tone);
  font-size: 12px;
}
.alert-line {
  padding: 10px 14px;
}
.alert-line + .alert-line {
  border-top: 1px solid var(--color-neutral-3);
}
.alert-line__main {
  display: flex;
  width: 100%;
  align-items: center;
  gap: 8px;
  padding: 0;
  border: 0;
  background: none;
  color: var(--color-text-1);
  text-align: left;
  cursor: pointer;
}
.alert-line__main:focus-visible {
  outline: 2px solid rgb(var(--primary-6));
  outline-offset: 2px;
}
.alert-line__title {
  overflow: hidden;
  font-weight: 600;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.tag {
  flex: none;
  padding: 0 6px;
  border-radius: 4px;
  background: var(--tone-bg);
  color: var(--tone);
  font-size: 12px;
}
.tag--ok {
  background: rgb(var(--green-1));
  color: rgb(var(--green-6));
}
.duration {
  flex: none;
  margin-left: auto;
  color: var(--tone);
  font-weight: 600;
}
.alert-line__reason {
  margin: 4px 0 0 13px;
  color: var(--color-text-2);
  overflow-wrap: anywhere;
}
.alert-line__foot {
  display: flex;
  justify-content: space-between;
  gap: 12px;
  margin: 6px 0 0 13px;
  font-size: 12px;
}
.alert-line__note {
  margin: 4px 0 0 13px;
  color: var(--color-text-2);
  font-size: 12px;
  text-align: left;
  overflow-wrap: anywhere;
}
.alert-line__note p {
  margin: 2px 0 0;
}
.alert-line__detail {
  margin: 8px 0 0 13px;
}
.facts {
  display: grid;
  grid-template-columns: max-content 1fr;
  gap: 4px 16px;
  margin: 0;
  font-size: 13px;
}
.facts dt {
  color: var(--color-text-3);
}
.facts dd {
  margin: 0;
  overflow-wrap: anywhere;
}
.notification-intro {
  margin-bottom: 12px;
  font-size: 13px;
}
.notification-list {
  display: grid;
  gap: 6px;
  margin: 0;
  padding: 0;
  list-style: none;
}
.notification-list li {
  display: grid;
  /* 平台、地址、用途、（可选）已设置密钥、发送测试、删除；测试结果另起一行 */
  grid-template-columns: 96px minmax(0, 1fr) 104px auto auto auto;
  align-items: center;
  gap: 10px;
  padding: 8px 10px;
  border-radius: 6px;
  background: var(--color-fill-1);
  font-size: 13px;
}
.notification-list .notification-list__empty {
  display: block;
}
.notification-list__type {
  color: var(--color-text-2);
  font-weight: 600;
}
.notification-list__url {
  font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace;
  word-break: break-all;
  user-select: all;
}
.notification-list__purpose {
  width: 104px;
}
.notification-add {
  margin-top: 16px;
}
.notification-add h4 {
  margin-bottom: 8px;
  color: var(--color-text-2);
  font-size: 13px;
  font-weight: 600;
}
.notification-add__row {
  display: grid;
  grid-template-columns: 136px 104px minmax(0, 1fr) auto;
  gap: 8px;
}
.notification-add__secret {
  margin-top: 8px;
}
.notification-add__secret p {
  margin: 6px 0 0;
  font-size: 12px;
  line-height: 1.6;
}
.notification-list__secret {
  font-size: 12px;
  white-space: nowrap;
}
/* 没有设置密钥的行少一个单元格，两个按钮固定在最后两列，各行对齐 */
.notification-list li > .arco-btn {
  grid-column: 5;
}
.notification-list li > .arco-btn + .arco-btn {
  grid-column: 6;
}
.notification-list__result {
  grid-column: 2 / -1;
  margin: 0;
  color: var(--color-text-3);
  font-size: 12px;
}
.notification-list__result.is-failed {
  color: rgb(var(--danger-6));
}
@media (max-width: 520px) {
  .notification-add__row {
    grid-template-columns: minmax(0, 1fr);
  }
}

.timeline {
  padding: 6px 14px;
}
.incident {
  display: grid;
  grid-template-columns: 86px auto minmax(0, 1fr) auto auto;
  align-items: center;
  gap: 8px;
  padding: 6px 0;
}
.incident + .incident {
  border-top: 1px solid var(--color-neutral-2);
}
.incident__time {
  color: var(--color-text-3);
  font-size: 12px;
}
.incident__title {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.incident__title em {
  color: var(--color-text-3);
  font-style: normal;
}
.incident__flags {
  display: inline-flex;
  gap: 4px;
}
.incident__outcome {
  color: var(--color-text-3);
  font-size: 12px;
  white-space: nowrap;
}
.incident__processes {
  grid-column: 3 / -1;
  margin: 0;
  color: var(--color-text-3);
  font-size: 12px;
  overflow-wrap: anywhere;
}
.incident__outcome.is-active {
  color: var(--tone);
  font-weight: 600;
}
.timeline .link-button {
  margin: 6px 0;
}

/* 各层整行排列：并排时两张卡片高度相差很大（主机卡片随主机数变高），较矮的一侧会留下大块空白。 */
.layers {
  display: grid;
  grid-template-columns: minmax(0, 1fr);
  gap: var(--moox-space-3);
}
.layer {
  display: flex;
  min-width: 0;
  flex-direction: column;
  padding: 12px 14px;
}
.tile-head {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  gap: 8px;
  margin-bottom: 10px;
  font-size: 12px;
}
.tile-head h4 {
  font-size: 14px;
  font-weight: 600;
}
.tile-head__side {
  display: inline-flex;
  align-items: center;
  gap: 10px;
}
// 表格 / 曲线切换要醒目：按钮加大，选中的用实心主色。
.view-toggle {
  display: inline-flex;
  overflow: hidden;
  border: 1px solid rgb(var(--primary-6));
  border-radius: 6px;
}
.view-toggle button {
  min-width: 64px;
  padding: 5px 16px;
  border: 0;
  background: var(--color-bg-2);
  color: rgb(var(--primary-6));
  font-size: 13px;
  font-weight: 500;
  line-height: 20px;
  cursor: pointer;
}
.view-toggle button + button {
  border-left: 1px solid rgb(var(--primary-6));
}
.view-toggle button:hover:not(.active) {
  background: rgb(var(--primary-1));
}
.view-toggle button.active {
  background: rgb(var(--primary-6));
  color: #fff;
}
.tile-foot {
  display: flex;
  justify-content: space-between;
  gap: 8px;
  margin-top: auto;
  padding-top: 10px;
  font-size: 12px;
}

.host-rows {
  display: grid;
  gap: 8px;
}
.host-row {
  display: grid;
  grid-template-columns: 80px minmax(0, 1fr);
  align-items: center;
  gap: 8px;
}
.host-row__name {
  color: var(--color-text-3);
  font-size: 12px;
}
.chips {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
}
.component-chip {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  padding: 2px 8px;
  border: 0;
  border-radius: 4px;
  background: var(--color-fill-1);
  color: var(--color-text-1);
  font-size: 12px;
  cursor: pointer;
}
.component-chip .dot {
  width: 8px;
  height: 8px;
  margin: 0;
}
.component-chip:hover,
.component-chip:focus-visible {
  outline: none;
  background: var(--color-fill-3);
}
.issues {
  display: grid;
  gap: 4px;
  margin: 10px 0 0;
  padding: 0;
  list-style: none;
}
.issues button {
  padding: 0;
  border: 0;
  background: none;
  color: var(--color-text-1);
  text-align: left;
  cursor: pointer;
}
.issues em {
  margin-left: 8px;
  color: var(--tone);
  font-style: normal;
}
.issues--detail li {
  padding: 4px 0;
}
.issues--detail small {
  margin-left: 8px;
}

/* 主机卡片在卡内横向平分整行，主机多时自动换行。 */
.host-cards {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(min(300px, 100%), 1fr));
  gap: 10px;
}
.host-card {
  padding: 8px 12px;
  border-radius: 6px;
  background: var(--color-fill-1);
}
/* 主机名、地址、链接各自不拆开，放不下时整段换到下一行；只有比整行还长的主机名才断开。 */
.host-card__head {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  gap: 2px 6px;
}
.host-card__head strong {
  min-width: 0;
  overflow-wrap: anywhere;
}
.host-card__link {
  margin-left: auto;
  font-size: 12px;
  white-space: nowrap;
}
.meters {
  display: grid;
  gap: 4px;
  margin: 6px 0 4px 13px;
}
.meter-row {
  display: grid;
  grid-template-columns: 32px minmax(0, 1fr) 46px 96px;
  align-items: center;
  gap: 8px;
  font-size: 12px;
}
.meter-row__label {
  color: var(--color-text-3);
}
.meter-row__value {
  text-align: right;
}
.meter-row__capacity {
  overflow: hidden;
  color: var(--color-text-3);
  text-align: right;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.meter {
  position: relative;
  height: 6px;
  border-radius: 3px;
  background: var(--color-fill-2);
}
.meter i {
  position: absolute;
  inset: 0 auto 0 0;
  border-radius: 3px;
  background: var(--tone);
}
.meter b {
  position: absolute;
  top: -3px;
  bottom: -3px;
  width: 2px;
  background: rgb(var(--red-6));
}
.host-card__reason {
  margin-left: 13px;
  color: var(--tone);
  font-size: 12px;
}
.host-card small {
  margin-left: 13px;
}

.stages,
.kinds {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
}
.stage {
  display: inline-flex;
  align-items: center;
  padding: 2px 8px;
  border-radius: 4px;
  background: var(--color-fill-1);
  font-size: 12px;
}
.stage em {
  margin-left: 6px;
  color: var(--color-text-3);
  font-style: normal;
}
.stage-arrow {
  color: var(--color-text-4);
}
.table-scroll {
  overflow: auto;
  margin-top: 10px;
}
table {
  width: 100%;
  border-collapse: collapse;
  font-size: 13px;
}
th,
td {
  padding: 6px 8px;
  border-bottom: 1px solid var(--color-neutral-2);
  text-align: left;
  white-space: nowrap;
}
th {
  color: var(--color-text-3);
  font-weight: 400;
}
td small {
  margin-left: 8px;
}
// 预期K线与到达情况：正常、待上报用正文色，迟到或过期用状态色加粗。
.dataset-table .lag.is-ok,
.dataset-table .lag.is-idle,
.dataset-table .expected.is-ok,
.dataset-table .expected.is-idle {
  color: var(--color-text-1);
}
.dataset-table .lag.is-warn,
.dataset-table .lag.is-bad,
.dataset-table .expected.is-warn,
.dataset-table .expected.is-bad {
  color: var(--tone);
  font-weight: 600;
}
.status-cell {
  white-space: normal;
}
.dataset-table .group-row th {
  padding-top: 12px;
  color: var(--color-text-1);
  font-weight: 600;
}
.dataset-table .group-row small {
  margin-left: 8px;
  color: var(--color-text-3);
  font-weight: 400;
}
.dataset-table tbody:first-of-type .group-row th {
  padding-top: 6px;
}

.detail {
  display: grid;
  gap: 10px;
}
.detail h3 small {
  margin-left: 8px;
  font-weight: 400;
}
.detail h4 {
  margin-top: 8px;
}
@media (max-width: 760px) {
  .incident {
    grid-template-columns: 70px auto minmax(0, 1fr);
  }
  .incident__flags,
  .incident__outcome {
    grid-column: 3;
  }
  .verdict-meta {
    text-align: left;
  }
}
</style>
