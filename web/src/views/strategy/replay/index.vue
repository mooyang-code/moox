<template>
  <div class="moox-page">
    <div class="moox-inner">
      <div class="result-toolbar">
        <span class="result-count">
          共 {{ replayTotal }} 个回放<span v-if="readAt">；状态读取：{{ readAt }}</span>
          <InfoTip
            text="基于计算任务的研究回放：持仓簿支持当期收盘价或次根开盘价（Delay 1）成交，用于比较策略版本，不承诺复现实时结果。"
          />
        </span>
        <a-space wrap
          ><a-button :loading="listLoading" aria-label="刷新回放" @click="manualRefresh"
            ><template #icon><icon-refresh /></template>刷新</a-button
          ><a-button type="primary" @click="openCreate"
            ><template #icon><icon-plus /></template>发起回放</a-button
          ></a-space
        >
      </div>
      <a-alert v-if="pollFailures >= 3" type="warning" show-icon class="top-alert"
        >后台暂时无法访问，页面上的回放状态可能不是最新；恢复后会自动刷新。</a-alert
      >
      <!-- 左侧回放记录固定窄列、单独滚动，右侧详情占满剩余宽度 -->
      <div class="replay-layout">
        <aside class="replay-side">
          <a-alert v-if="errors.list" type="error" show-icon class="top-alert"
            >{{ errors.list }}<template #action><a-button size="small" @click="loadReplays">重试</a-button></template></a-alert
          >
          <ReplayRecordList
            :replays="replays"
            :strategies="strategyStore.strategyCatalog"
            :selected-id="selectedId"
            :loading="listLoading"
            :page="replayPage"
            :page-size="replayPageSize"
            :total="replayTotal"
            :masked-replay-id="isOosMasked ? selectedId : ''"
            @select="pick"
            :comparing="compareList.map(item => item.replay_id)"
            @page-change="changeReplayPage"
            @create="openCreate"
            @toggle-compare="toggleCompare"
            @compare="compareVisible = true"
          />
        </aside>
        <section v-if="compareVisible" class="replay-main">
          <ReplayCompare
            :replays="compareList"
            :strategies="strategyStore.strategyCatalog"
            :zone="displayZone"
            :benchmark="isCryptoSpace(spaceStore.selectedSpaceId)"
            @close="compareVisible = false"
          />
        </section>
        <section v-else class="replay-main">
          <a-alert v-if="errors.detail" type="error" show-icon class="top-alert"
            >{{ errors.detail
            }}<template #action
              ><a-button size="small" :disabled="!selectedId" @click="retryDetail">重试</a-button></template
            ></a-alert
          >
          <div v-if="detailLoading" class="detail-loading"><a-spin tip="正在加载回放详情" /></div>
          <a-empty v-else-if="!selected" description="选择或发起一个回放" />
          <template v-else>
            <div class="detail-head">
              <div class="detail-title">
                <div class="detail-name">
                  <a-tag :color="replayStatusColor(selected.status)">{{ replayStatusLabel(selected.status) }}</a-tag>
                  <a-tag v-if="selected.pinned" color="gold">已固定基准</a-tag>
                  <a-link
                    v-if="selected.strategy_id"
                    class="detail-source"
                    @click="router.push(definitionsLink(selected.strategy_id))"
                    >{{ sourceLabel(selected) }}</a-link
                  >
                  <strong v-else>{{ sourceLabel(selected) }}</strong>
                </div>
                <div class="muted">
                  <span class="mono">{{ selected.replay_id }}</span>
                  <span :title="selected.dsl_hash"> · DSL {{ shortHash(selected.dsl_hash) }}</span>
                </div>
              </div>
              <a-space wrap>
                <a-button v-if="selected.replay_id === selectedId" size="small" :loading="pinning" @click="togglePin">{{
                  selected.pinned ? "取消固定" : "固定基准"
                }}</a-button>
                <a-button size="small" :disabled="!series.length" @click="exportSeriesCsv">导出周期 CSV</a-button>
                <a-button size="small" @click="rerunWithConfig">按此配置重新发起</a-button>
                <a-button
                  v-if="(selected.status === 'queued' || selected.status === 'running') && selected.replay_id === selectedId"
                  class="cancel-replay"
                  size="small"
                  status="warning"
                  :loading="cancelling"
                  @click="confirmCancel"
                  >取消回放</a-button
                >
              </a-space>
            </div>
            <!-- 回放配置按“名称：取值”分格列出，比一整行用点号串起来更好扫读 -->
            <dl class="detail-facts">
              <div v-if="selected.instance_id">
                <dt>实例 / 会话</dt>
                <dd>
                  <a-link class="mono" @click="router.push(detailLink(selected.instance_id))">{{ selected.instance_id }}</a-link>
                  <span class="mono"> / {{ selected.session_id }}</span>
                </dd>
              </div>
              <div>
                <dt>计算任务</dt>
                <dd class="mono">{{ replayTasksText(selected) }}</dd>
              </div>
              <div>
                <dt>因子数据来源</dt>
                <dd>{{ replayInputLabel(selected.input) }}</dd>
              </div>
              <div>
                <dt>成交价模式</dt>
                <dd>{{ replayFillModeLabel(selected.fill_mode) }}</dd>
              </div>
              <div v-if="selected.compact_bars">
                <dt>落盘模式</dt>
                <dd>紧凑落盘（未保存逐期目标与持仓快照）</dd>
              </div>
              <div>
                <dt>区间</dt>
                <dd>{{ replayRangeLabel(selected, displayZone) }}</dd>
              </div>
              <div>
                <dt>手续费</dt>
                <dd>{{ replayFeeText(selected) }}</dd>
              </div>
              <div>
                <dt>调仓阈值</dt>
                <dd>{{ replayThresholdText(selected.rebalance_threshold) }}</dd>
              </div>
              <div v-if="metrics?.first_bar_end">
                <dt>实际首根 / 末根</dt>
                <dd>
                  {{ formatInstant(metrics.first_bar_end, displayZone) }} /
                  {{ isOosMasked ? "（OOS 已遮盖）" : formatInstant(metrics.last_bar_end, displayZone) }}
                </dd>
              </div>
            </dl>
            <a-alert v-if="selected.status === 'failed'" type="error" show-icon class="top-alert"
              >回放失败：{{
                selected.error === "interrupted" ? "进程重启中断，已写入的周期保留，可重新发起" : selected.error
              }}</a-alert
            >
            <a-alert v-if="metrics && partialMetrics && !isOosMasked" type="warning" class="top-alert"
              >回放{{ selected.status === "cancelled" ? "已取消" : "失败" }}，以下是截至中断时的部分指标（共
              {{ metrics.bars }} 根）。</a-alert
            >
            <a-alert v-else-if="awaitingShown" type="info" class="top-alert">已取消，正在等待写入截至取消时的部分指标……</a-alert>
            <a-alert v-if="isOosMasked" type="info" show-icon class="top-alert oos-mask-banner">
              OOS 遮盖中（研究自律模式）：已隐藏切分点（{{
                formatInstant(splitTimeMs!, displayZone)
              }}）之后的样本外数据及全样本汇总指标（含分年/分季、多空归因、Beta/容量与 OOS
              列），图表、周期表与导出同步截断至样本内。确认策略定型后再展开核验。
              <template #action><a-button size="mini" type="primary" @click="oosMasked = false">展开 OOS</a-button></template>
            </a-alert>
            <div v-if="metrics && !isOosMasked" class="metrics">
              <div class="metric">
                <span>累计收益</span>
                <strong :class="metrics.total_return >= 0 ? 'up' : 'down'">{{ pct(metrics.total_return) }}</strong>
              </div>
              <div class="metric">
                <span>年化收益</span>
                <strong :title="metrics.annualized_return === null ? '区间不足一周或无法年化，见局限性' : undefined">{{
                  pct(metrics.annualized_return)
                }}</strong>
              </div>
              <div class="metric" :title="drawdownTooltip(metrics, displayZone) || undefined">
                <span>最大回撤</span>
                <strong class="down">{{ pct(metrics.max_drawdown) }}</strong>
                <small v-if="drawdownSubtext(metrics)" class="metric-sub">{{ drawdownSubtext(metrics) }}</small>
              </div>
              <div class="metric">
                <span>年化波动率</span>
                <strong :title="metrics.annualized_volatility === null ? '区间不足一周或有效样本不足' : undefined">{{
                  pct(metrics.annualized_volatility)
                }}</strong>
              </div>
              <div class="metric">
                <span>夏普比率</span>
                <strong :title="metrics.sharpe_ratio === null ? '区间不足一周、零波动或爆仓时省略' : undefined">{{
                  ratio(metrics.sharpe_ratio)
                }}</strong>
              </div>
              <div class="metric">
                <span>日频夏普</span>
                <strong
                  :title="
                    metrics.daily_sharpe_ratio === null
                      ? metrics.total_traded === null
                        ? '旧版本回放未计算'
                        : '按每日末权益重采样年化（加密 365 天 / 股票 244 天）；周期大于 1 天、区间不足一周、不足 2 日、零波动或爆仓时省略'
                      : '按每日末权益重采样年化（加密 365 天 / 股票 244 天），与实盘日频口径可比'
                  "
                  >{{ ratio(metrics.daily_sharpe_ratio) }}</strong
                >
                <small v-if="metrics.daily_annualized_volatility !== null" class="metric-sub"
                  >日频波动 {{ pct(metrics.daily_annualized_volatility) }}</small
                >
              </div>
              <div class="metric">
                <span>索提诺比率</span>
                <strong :title="metrics.sortino_ratio === null ? '区间不足一周、零亏损或爆仓时省略' : undefined">{{
                  ratio(metrics.sortino_ratio)
                }}</strong>
              </div>
              <div class="metric">
                <span>卡玛比率</span>
                <strong :title="metrics.calmar_ratio === null ? '无年化收益或零回撤时省略' : undefined">{{
                  ratio(metrics.calmar_ratio)
                }}</strong>
              </div>
              <div class="metric">
                <span>参考 Fitness</span>
                <strong
                  :title="
                    metrics.fitness === null && metrics.total_traded === null
                      ? '旧版本回放未计算'
                      : '按线性年化日收益与平均总敞口换算至 BRAIN 口径：日频夏普 × √(|2·线性年化日收益/G| / max(12.5%, 2·日单边换手/G))；仅作参考、不作硬准入，平均总敞口不足 1% 或缺少日频夏普时省略'
                  "
                  >{{ ratio(metrics.fitness) }}</strong
                >
                <small class="metric-sub">参考指标，不作硬准入</small>
              </div>
              <div class="metric">
                <span>周期胜率 / 盈亏比</span>
                <strong>{{ pct(metrics.bar_win_rate) }} / {{ ratio(metrics.bar_payoff_ratio) }}</strong>
                <small class="metric-sub">
                  正 {{ metrics.positive_bars }} / 负 {{ metrics.negative_bars }} / 平 {{ metrics.flat_bars }}
                </small>
              </div>
              <div class="metric">
                <span>平均单边换手</span>
                <strong>{{ pct(metrics.average_turnover) }}</strong>
              </div>
              <div class="metric">
                <span>平均持仓数</span>
                <strong>{{ metrics.average_holdings.toFixed(2) }}</strong>
              </div>
              <div class="metric">
                <span>总手续费</span>
                <strong>{{ pct(metrics.total_fee / (metrics.initial_equity || 1)) }}</strong>
              </div>
              <div v-if="(metrics.total_slippage ?? 0) > 0 || (selected.slippage_bps ?? 0) > 0" class="metric">
                <span>总滑点</span>
                <strong :title="metrics.total_slippage === null ? '旧版回放未记录累计滑点' : undefined">{{
                  metrics.total_slippage === null ? "-" : pct(metrics.total_slippage / (metrics.initial_equity || 1))
                }}</strong>
              </div>
              <div class="metric">
                <span>毛 / 净 Margin (bps)</span>
                <strong
                  :title="
                    metrics.total_traded === null
                      ? '旧版本回放未计算'
                      : '单位总成交额盈亏（基点）：净 Margin = 毛 Margin − 手续费 bps − 滑点 bps + 资金费净收入/总成交额 × 10000；实用参考为毛 Margin ≥ 2 × 单边总成本'
                  "
                  >{{ bps(metrics.gross_margin_bps) }} / {{ bps(metrics.net_margin_bps) }}</strong
                >
                <small
                  v-if="metrics.total_traded !== null && metrics.total_traded > 0"
                  class="metric-sub"
                  :title="`买卖名义金额绝对值之和 / 初始权益（原始累计成交额 ${formatPrecision(metrics.total_traded, 4, 8)}）`"
                  >总成交 {{ formatTradedMultiple(metrics.total_traded / (metrics.initial_equity || 1)) }} 倍初始权益</small
                >
              </div>
              <div v-if="replayFunding(selected)" class="metric">
                <span>资金费净收入</span>
                <strong>{{ pct(metrics.total_funding / (metrics.initial_equity || 1)) }}</strong>
              </div>
              <div class="metric">
                <span>周期（正常 / 跳过）</span>
                <strong>{{ metrics.ok_bars }} / {{ metrics.skipped_bars }}</strong>
                <small class="metric-sub">未达成 {{ metrics.unfilled_bars }} / 清算 {{ metrics.liquidations }}</small>
              </div>
            </div>
            <a-alert v-if="visibleBankruptAt" type="error" show-icon class="top-alert"
              >模拟爆仓：K 线结束于
              {{ formatInstant(visibleBankruptAt, displayZone) }}
              的这一期权益不为正，持仓已全部平掉，此后各期空仓、权益保持不变；之后的曲线不代表策略还能继续运行。</a-alert
            >
            <a-alert v-if="replayUsesSwap(selected) && replayFunding(selected)" type="warning" class="top-alert"
              >模拟曲线按
              {{ replayFunding(selected) }}
              列计资金费、未计强平：永续按收盘价逐期结算盈亏，{{
                selected.fill_mode === "next_open" ? "成交按次根开盘价" : "成交按收盘价"
              }}，不模拟实盘的最小下单额与拆单；它只用于比较策略，不代表实盘收益。</a-alert
            >
            <a-alert v-else-if="replayUsesSwap(selected)" type="warning" class="top-alert"
              >模拟曲线未计资金费与强平：永续按收盘价逐期结算盈亏，{{
                selected.fill_mode === "next_open" ? "成交按次根开盘价" : "成交按收盘价"
              }}，不模拟实盘的最小下单额与拆单；它只用于比较策略，不代表实盘收益。</a-alert
            >
            <ReplayCharts
              :replay-id="selected.replay_id"
              :bars="chartBars"
              :uses-swap="replayUsesSwap(selected)"
              :zone="displayZone"
              :initial-equity="metrics?.initial_equity"
              :bankrupt-at="visibleBankruptAt"
            />
            <ReplayStabilityCard v-if="metrics && !isOosMasked" :metrics="metrics" />
            <ReplayAttributionCard
              v-if="metrics && !isOosMasked"
              :metrics="metrics"
              :calendar="selected.calendar"
              :has-funding="Boolean(replayFunding(selected))"
              :has-slippage="(selected.slippage_bps ?? 0) > 0"
            />
            <ReplaySplitCard
              v-model:masked="oosMasked"
              v-model:split-time-ms="splitTimeMs"
              v-model:manual-split="manualSplit"
              :replay-id="selected.replay_id"
              :bars="series"
              :zone="displayZone"
            />
            <a-collapse
              v-if="metrics || replayVersions.programVersion || replayVersions.calendarVersion"
              :default-active-key="['evidence']"
              class="limits"
            >
              <a-collapse-item key="evidence" header="回放证据与局限性">
                <dl class="evidence-grid">
                  <div>
                    <dt>DSL 版本</dt>
                    <dd class="mono" :title="selected.dsl_hash">{{ shortHash(selected.dsl_hash) }}</dd>
                  </div>
                  <div>
                    <dt>交易日历</dt>
                    <dd>{{ replayCalendarLabel(selected.calendar, replayVersions.calendarVersion) }}</dd>
                  </div>
                  <div v-if="replayVersions.programVersion">
                    <dt>程序版本</dt>
                    <dd class="mono">{{ replayVersions.programVersion }}</dd>
                  </div>
                  <div>
                    <dt>成交假设</dt>
                    <dd>
                      {{ replayFillModeLabel(selected.fill_mode) }} · {{ replayFeeText(selected) }} ·
                      {{ replayThresholdText(selected.rebalance_threshold)
                      }}<template v-if="replayFunding(selected)"> · 资金费 {{ replayFunding(selected) }}</template>
                    </dd>
                  </div>
                  <div v-if="metrics && !isOosMasked">
                    <dt>运行覆盖</dt>
                    <dd>
                      共 {{ metrics.bars }} 期（正常 {{ metrics.ok_bars }} / 跳过 {{ metrics.skipped_bars }}，未达成
                      {{ metrics.unfilled_bars }} / 清算 {{ metrics.liquidations }}）
                    </dd>
                  </div>
                </dl>
                <div v-if="metrics && Object.keys(metrics.factors || {}).length" class="evidence-block muted">
                  因子定义指纹：<span v-for="(hash, factor) in metrics.factors" :key="factor" :title="hash"
                    >{{ factor }} {{ shortHash(hash) }}；</span
                  >
                </div>
                <div
                  v-if="metrics && !isOosMasked && Object.keys(metrics.skip_reasons || {}).length"
                  class="evidence-block muted"
                >
                  跳过原因：<span v-for="(count, reason) in metrics.skip_reasons" :key="reason"
                    >{{ skipReasonLabel(String(reason)) }} × {{ count }}；</span
                  >
                </div>
                <ul v-if="visibleLimitations.length" class="evidence-limitations">
                  <li v-for="note in visibleLimitations" :key="note">{{ note }}</li>
                </ul>
              </a-collapse-item>
            </a-collapse>
            <a-collapse v-if="selected.dsl_yaml" class="limits">
              <a-collapse-item key="dsl" :header="`被回放的 DSL（${shortHash(selected.dsl_hash)}）`">
                <pre class="dsl">{{ selected.dsl_yaml }}</pre>
              </a-collapse-item>
            </a-collapse>
            <PoolDetail v-if="poolPeriods.length" class="pool-detail" :periods="poolPeriods" source="周期表当前页" />
            <a-alert v-if="errors.table" type="error" show-icon class="top-alert"
              >{{ errors.table }}<template #action><a-button size="small" @click="retryTable">重试</a-button></template></a-alert
            >
            <a-table
              row-key="bar_end_time"
              size="small"
              :data="visibleTableRows"
              :loading="tableLoading"
              :pagination="visibleTablePagination"
              :scroll="{ x: replayUsesSwap(selected) ? 1420 : 1000 }"
              :expandable="{ title: '明细', width: 60 }"
              @page-change="changeTablePage"
            >
              <template #expand-row="{ record }">
                <div class="bar-detail">
                  <div>
                    <template v-if="!selected.compact_bars"
                      >现金 {{ pct(barDetail(record).cash) }}（占期末权益<template v-if="replayUsesSwap(selected)"
                        >，含永续已结算的盈亏</template
                      >）·
                    </template>
                    <template v-if="replayUsesSwap(selected)"
                      >现货市值 {{ record.spot_value.toFixed(4) }} · 永续净名义价值 {{ record.swap_value.toFixed(4) }} ·
                      永续总名义价值 {{ (record.swap_gross_value ?? 0).toFixed(4) }} ·
                    </template>
                    成交额 {{ formatPrecision(barDetail(record).traded, 4, 8) }} · 手续费 {{ barDetail(record).fee.toFixed(8)
                    }}<template v-if="barDetail(record).slippage > 0">
                      · 滑点 {{ barDetail(record).slippage.toFixed(8) }}</template
                    ><template v-if="barDetail(record).funding !== 0">
                      · 资金费净收入 {{ formatSignedDecimal(-barDetail(record).funding, 8) }}</template
                    >
                  </div>
                  <div v-if="selected.fill_mode === 'next_open'" class="muted">
                    次根开盘成交（Delay
                    1）：本期成交、持仓、换手与未达成对应上一期信号，本行信号列为本期新产出（将在次根开盘执行）
                  </div>
                  <div v-if="barDetail(record).buyScale !== null">
                    现金不足，买入按目标的 {{ pct(barDetail(record).buyScale) }} 成交
                  </div>
                  <div v-if="barDetail(record).unfilled.length">未达成目标：{{ barDetail(record).unfilled.join("、") }}</div>
                  <div v-if="barDetail(record).liquidated.length">缺价清算：{{ barDetail(record).liquidated.join("、") }}</div>
                  <div v-if="selected.input === 'compute'">
                    生效参数：{{ barDetail(record).params.join("；") || "按成员自己的参数（这一期没有逐期提交的参数）" }}
                  </div>
                  <div v-for="note in barDetail(record).notes" :key="note" class="muted">{{ note }}</div>
                  <div v-if="selected.compact_bars" class="muted">紧凑落盘模式：未保存逐期目标与持仓快照</div>
                  <a-table
                    v-else-if="barDetail(record).positions.length"
                    size="mini"
                    :data="barDetail(record).positions"
                    :pagination="false"
                    row-key="id"
                  >
                    <template #columns>
                      <a-table-column title="标的">
                        <template #cell="{ record: position }">
                          <button
                            type="button"
                            class="instrument-link"
                            :class="{ 'is-loading': replayKline.isLoadingTarget(position.instrument_id, position.market) }"
                            :aria-busy="replayKline.isLoadingTarget(position.instrument_id, position.market)"
                            :title="`点击查看 ${position.label} K 线与买卖信号`"
                            @click="replayKline.openInstrumentKline(position.instrument_id, position.market, record.bar_end_time)"
                          >
                            {{ position.label }}
                          </button>
                        </template>
                      </a-table-column>
                      <a-table-column title="数量"
                        ><template #cell="{ record: position }">{{ position.quantity.toPrecision(6) }}</template></a-table-column
                      >
                      <a-table-column title="估值价"
                        ><template #cell="{ record: position }">{{ position.last_price }}</template></a-table-column
                      >
                      <a-table-column :title="replayUsesSwap(selected) ? '市值 / 名义价值' : '市值'"
                        ><template #cell="{ record: position }">{{ position.value.toFixed(4) }}</template></a-table-column
                      >
                      <a-table-column title="仓位占比" :width="180">
                        <template #cell="{ record: position }">
                          <div class="weight-cell">
                            <div class="weight-track">
                              <div
                                class="weight-fill"
                                :class="position.weight >= 0 ? 'is-long' : 'is-short'"
                                :style="{
                                  width: `${Math.min(100, (Math.abs(position.weight) / barDetail(record).maxWeightScale) * 100)}%`
                                }"
                              />
                            </div>
                            <span class="weight-pct" :class="position.weight >= 0 ? 'up' : 'down'">{{
                              signedPct(position.weight)
                            }}</span>
                          </div>
                        </template>
                      </a-table-column>
                      <a-table-column title="状态"
                        ><template #cell="{ record: position }">{{
                          position.frozen ? `冻结（连续缺价 ${position.missing_bars} 期）` : "可成交"
                        }}</template></a-table-column
                      >
                    </template>
                  </a-table>
                  <div v-else class="muted">本期没有持仓</div>
                </div>
              </template>
              <template #columns>
                <a-table-column title="K 线结束" :width="190"
                  ><template #cell="{ record }">{{ formatInstant(record.bar_end_time, displayZone) }}</template></a-table-column
                >
                <a-table-column title="状态" :width="150"
                  ><template #cell="{ record }"
                    ><a-tag size="small" :color="record.status === 'ok' ? 'green' : 'orange'">{{
                      record.status === "ok" ? "正常" : skipReasonLabel(record.skip_reason)
                    }}</a-tag></template
                  ></a-table-column
                >
                <a-table-column title="权益" :width="110"
                  ><template #cell="{ record }">{{ record.equity.toFixed(4) }}</template></a-table-column
                >
                <a-table-column title="收益" :width="90"
                  ><template #cell="{ record }"
                    ><span :class="record.bar_return >= 0 ? 'up' : 'down'">{{ pct(record.bar_return) }}</span></template
                  ></a-table-column
                >
                <a-table-column title="单边换手" :width="90"
                  ><template #cell="{ record }">{{ pct(record.turnover) }}</template></a-table-column
                >
                <a-table-column v-if="replayUsesSwap(selected)" title="现货市值" :width="100"
                  ><template #cell="{ record }">{{ record.spot_value.toFixed(4) }}</template></a-table-column
                >
                <a-table-column v-if="replayUsesSwap(selected)" title="永续净名义价值" :width="120"
                  ><template #cell="{ record }">{{ record.swap_value.toFixed(4) }}</template></a-table-column
                >
                <a-table-column v-if="replayUsesSwap(selected)" title="永续总名义价值" :width="120"
                  ><template #cell="{ record }">{{ (record.swap_gross_value ?? 0).toFixed(4) }}</template></a-table-column
                >
                <a-table-column title="持仓（冻结）" :width="110"
                  ><template #cell="{ record }">{{ record.holdings }}（{{ record.frozen }}）</template></a-table-column
                >
                <a-table-column title="未达成 / 清算" :width="110"
                  ><template #cell="{ record }">{{ record.unfilled }} / {{ record.liquidated }}</template></a-table-column
                >
                <a-table-column :title="selected.fill_mode === 'next_open' ? '本期信号（次根开盘执行）' : '目标'">
                  <template #cell="{ record }">
                    <span v-if="record.targets.length" class="targets">
                      <template v-for="(target, idx) in record.targets" :key="`${target.instrument_id}|${target.market}|${idx}`">
                        <span v-if="idx > 0">、</span>
                        <button
                          type="button"
                          class="instrument-link"
                          :class="{ 'is-loading': replayKline.isLoadingTarget(target.instrument_id, target.market) }"
                          :aria-busy="replayKline.isLoadingTarget(target.instrument_id, target.market)"
                          :title="
                            target.market
                              ? `点击查看 ${target.instrument_id}（${marketLabel(target.market)}）K 线与买卖信号`
                              : `点击查看 ${target.instrument_id} K 线与买卖信号`
                          "
                          @click="replayKline.openInstrumentKline(target.instrument_id, target.market, record.bar_end_time)"
                        >
                          {{ target.instrument_id
                          }}{{ replayUsesSwap(selected) && target.market ? `（${marketLabel(target.market)}）` : "" }}
                          {{ percent(target.target_weight) }}
                        </button>
                      </template>
                    </span>
                    <span v-else-if="selected.compact_bars" class="targets muted">紧凑模式未存</span>
                    <span v-else class="targets">-</span>
                  </template>
                </a-table-column>
              </template>
            </a-table>
          </template>
        </section>
      </div>
      <!-- form 是页面持有的 reactive 草稿：只单向传入，子组件就地修改字段，不整体替换（const 不能被 v-model 赋值）。 -->
      <ReplayCreateDrawer
        :model-value="form"
        :visible="parsed.create"
        :strategies="strategyStore.strategyCatalog"
        :tasks="tasks"
        :tasks-loading="tasksLoading"
        :starting="starting"
        :errors="{ strategies: errors.strategies, tasks: errors.tasks, start: errors.start }"
        @close="closeCreate"
        @start="start"
        @retry-strategies="loadStrategies"
        @retry-tasks="loadTasks"
      />
      <KlineModal
        v-model:visible="replayKline.visible.value"
        :subject-id="replayKline.subjectId.value"
        :subtitle="replayKline.subtitle.value"
        :freq="replayKline.freq.value"
        :records="replayKline.records.value"
        :loading="replayKline.loading.value"
        :zone="displayZone"
        :markers="replayKline.markers.value"
        :notice="replayKline.notice.value"
        :focus-timestamp="replayKline.focusTimestamp.value"
        :hide-limit-controls="true"
      />
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, reactive, ref, watch } from "vue";
import { Message, Modal } from "@arco-design/web-vue";
import { useRoute, useRouter } from "vue-router";
import { cancelReplay, getInstance, getReplay, listReplayBars, listReplays, pinReplay, startReplay } from "@/api/strategy";
import type { PagedList } from "@/api/strategy";
import type { Replay, ReplayBar } from "@/api/strategy/types";
import { reportError, serverNow } from "@/api/http";
import { listAllFactorTasks } from "@/api/factor";
import type { FactorTask } from "@/api/factor/types";
import { useSpaceStore } from "@/store/modules/space";
import { useStrategyStore } from "@/store/modules/strategy";
import { percent, shortHash, skipReasonLabel } from "@/views/strategy/model";
import { sameQuery } from "@/views/strategy/query";
import InfoTip from "@/components/info-tip/index.vue";
import { STRATEGY_TASKS_ROUTE, definitionsLink, detailLink, normalizeTaskTab } from "@/views/strategy/links";
import ReplayCharts from "@/views/strategy/replay/replay-charts.vue";
import ReplayStabilityCard from "@/views/strategy/replay/replay-stability-card.vue";
import ReplayAttributionCard from "@/views/strategy/replay/replay-attribution-card.vue";
import ReplaySplitCard from "@/views/strategy/replay/replay-split-card.vue";
import ReplayCreateDrawer from "@/views/strategy/replay/replay-create-drawer.vue";
import { useReplayKline } from "@/views/strategy/replay/replay-kline";
import KlineModal from "@/views/data/view-browse/kline-modal.vue";
import { marketLabel, parseFactorTasks } from "@/views/strategy/market-mode";
import {
  type ReplayFormState,
  replayFactorTasks,
  replayFundingColumn,
  replaySourceOf,
  validateReplayForm
} from "@/views/strategy/replay/replay-form-model";
import { buildReplayQuery, parseReplayQuery, type ReplayQueryState } from "@/views/strategy/replay/replay-query";
import ReplayCompare from "@/views/strategy/replay/replay-compare.vue";
import { isCryptoSpace } from "@/views/trading/accounts/exposure-model";
import ReplayRecordList from "@/views/strategy/replay/replay-record-list.vue";
import PoolDetail from "@/views/strategy/components/strategy-pool-detail.vue";
import { saveBlob } from "@/utils/download";
import { createLatestRequestGuard, type LatestRequest } from "@/utils/latest-request";
import { createSubmitScope } from "@/utils/submit-scope";
import { formatInstant, toInstantMs } from "@/utils/time-zone";
import { useDisplayZone } from "@/hooks/useDisplayZone";
import { usePolling } from "@/hooks/usePolling";
import {
  buildReplaySeriesCsv,
  drawdownSubtext,
  drawdownTooltip,
  mergeBars,
  normalizeZero,
  parseBarDetail,
  parseMetrics,
  parseReplayVersions,
  recentRange,
  replayCalendarLabel,
  replayFeeText,
  replayFillModeLabel,
  replayThresholdText,
  replayFormFromReplay,
  replayFunding,
  replayInputLabel,
  replayPoolPeriods,
  replayRangeLabel,
  replaySourceLabel,
  replayStatusColor,
  replayStatusLabel,
  replayTasksText,
  replayUsesSwap
} from "@/views/strategy/replay/model";

defineOptions({ name: "StrategyReplay" });
const ROUTE_NAME = STRATEGY_TASKS_ROUTE;
/** 本 Tab 是否是当前页面：离开工作台或切到其它 Tab 后不再读写 URL。 */
function isCurrentTab() {
  return route.name === ROUTE_NAME && normalizeTaskTab(route.query.tab) === "replay";
}
const route = useRoute();
const router = useRouter();
// URL 保存分析对象、两处分页、创建抽屉及其预填；表单草稿与请求状态仍在页面内。
// 用户操作先写 URL 再读取，外部变化（深链接、前进后退）由下面的监听转成读取，二者用“与当前状态相同则不动”避免循环。
const parsed = computed(() => parseReplayQuery(route.query));
const spaceStore = useSpaceStore();
const strategyStore = useStrategyStore();
// 回放的时间按当前空间登记的时区显示和选择
const displayZone = useDisplayZone();
const replayPageSize = 20;
const tablePageSize = 50;
const seriesPageSize = 2000;
const replays = ref<Replay[]>([]);
const replayTotal = ref(0);
const replayPage = ref(parseReplayQuery(route.query).page);
const tasks = ref<FactorTask[]>([]);
// series 是 brief 周期记录（只有曲线与摘要字段），tableRows 是表格当前页的完整记录。
const series = ref<ReplayBar[]>([]);
const tableRows = ref<ReplayBar[]>([]);
// 策略池回放：表格当前页每期的池明细（成员净值、分配系数、约束与转移），不是池回放时为空。
const poolPeriods = computed(() => replayPoolPeriods(visibleTableRows.value, selected.value?.replay_id ?? ""));
const tableTotal = ref(0);
const tablePage = ref(1);
const tableLoading = ref(false);
const selectedId = ref("");
const selected = ref<Replay | null>(null);
const detailLoading = ref(false);
const oosMasked = ref(false);
const splitTimeMs = ref<number | null>(null);
const manualSplit = ref(false);
const isOosMasked = computed(() => oosMasked.value && splitTimeMs.value !== null);
watch(selectedId, () => {
  oosMasked.value = false;
  splitTimeMs.value = null;
  manualSplit.value = false;
});
const chartBars = computed(() => {
  if (!isOosMasked.value) return series.value;
  const cutoff = splitTimeMs.value!;
  return series.value.filter(bar => {
    const ms = toInstantMs(bar.bar_end_time);
    return ms !== null && ms <= cutoff;
  });
});
const visibleBankruptAt = computed(() => {
  const bankruptAt = metrics.value?.bankrupt_at ?? "";
  if (!bankruptAt) return "";
  if (!isOosMasked.value) return bankruptAt;
  const ms = toInstantMs(bankruptAt);
  return ms !== null && ms <= splitTimeMs.value! ? bankruptAt : "";
});
const visibleLimitations = computed(() => {
  const list = metrics.value?.limitations ?? [];
  if (!isOosMasked.value) return list;
  // 遮盖 OOS 时剔除依赖全样本终态或带后段时刻的动态运行说明，保留静态模型假设；若爆仓在样本内，由顶部 visibleBankruptAt 告警覆盖。
  return list.filter(
    note =>
      !note.includes("模拟爆仓") &&
      !note.includes("期末权益不为正") &&
      !note.includes("不给出年化收益") &&
      !note.includes("回放区间的终点按新索引截短") &&
      !note.includes("重建了")
  );
});
const visibleTableRows = computed(() => {
  if (!isOosMasked.value) return tableRows.value;
  const cutoff = splitTimeMs.value!;
  return tableRows.value.filter(bar => {
    const ms = toInstantMs(bar.bar_end_time);
    return ms !== null && ms <= cutoff;
  });
});
const visibleTablePagination = computed(() => ({
  current: tablePage.value,
  pageSize: tablePageSize,
  total: isOosMasked.value ? chartBars.value.length : tableTotal.value
}));
watch([isOosMasked, () => chartBars.value.length], ([masked, len]) => {
  if (!masked || len === 0) return;
  const maxPage = Math.max(1, Math.ceil(len / tablePageSize));
  if (tablePage.value > maxPage) {
    changeTablePage(maxPage);
  }
});
const replayKline = useReplayKline({
  spaceId: () => spaceStore.selectedSpaceId,
  selectedReplay: () => selected.value,
  series: () => chartBars.value,
  knownTasks: () => tasks.value,
  cutoffMs: () => (isOosMasked.value ? splitTimeMs.value : null)
});
watch([isOosMasked, splitTimeMs], ([masked, ms], [wasMasked, prevMs]) => {
  // 刚开启遮盖或切分点前移时立即重置（含作废在途 K 线请求）；切分点后移（如运行中轮询推进默认 70%）不放大泄露，无需打断当前弹窗。
  if (masked && (!wasMasked || prevMs === null || (ms !== null && ms < prevMs))) {
    replayKline.reset();
  }
});
const listLoading = ref(false);
// readAt 是回放列表最近一次成功读取的时间（轮询也算）。
const readAt = ref("");
const tasksLoading = ref(false);
const starting = ref(false);
const cancelling = ref(false);
const pinning = ref(false);
// 错误按来源分别记录：某一处成功只清除自己的错误，不会误清其它来源的提示；切换空间时全部清空。
const errors = reactive<Record<"strategies" | "tasks" | "list" | "detail" | "table" | "start", string>>({
  strategies: "",
  tasks: "",
  list: "",
  detail: "",
  table: "",
  start: ""
});
// pollFailures 是后台轮询连续失败的次数：轮询请求不弹全局错误，连续失败 3 次后页面给出一条提示。
const pollFailures = ref(0);
// awaitingMetrics 是刚取消、执行器还没写入部分指标的回放：继续轮询直到指标出现或超时。
// clock 随轮询更新，让“是否仍在等待”的判断按时间失效，而不依赖轮询里的副作用去清除。
const awaitingMetrics = ref<{ replayId: string; until: number } | null>(null);
const clock = ref(Date.now());
const form = reactive<ReplayFormState>({
  source: "definition",
  strategy_id: String(route.query.strategy_id || ""),
  dsl_yaml: "",
  instance_id: String(route.query.instance_id || ""),
  single_market: "",
  tasks: parseFactorTasks(String(route.query.factor_tasks || "")),
  range: recentRange(30),
  spot_fee_bps: 10,
  swap_fee_bps: 10,
  slippage_bps: 0,
  rebalance_threshold_pct: 5,
  funding_column: "",
  input: "view",
  fill_mode: "close",
  compact_bars: false
});
// 请求作废：被更晚发出的同类请求取代、或页面卸载（含切换空间整页重建）后，返回的结果与错误一律丢弃。
// 列表：手动加载、翻页与轮询共用 listGuard，只应用最后发出的一次；加载态只跟踪手动加载（listLoadingGuard），
// 手动加载进行中不发轮询（见 pollTick），所以轮询不会让手动加载的结果作废。
const listGuard = createLatestRequestGuard();
const listLoadingGuard = createLatestRequestGuard();
// 选择：每次选择开始一个新令牌（selection），表格翻页、重试与轮询刷新都挂在当前选择上，换选择后一并作废。
const selectGuard = createLatestRequestGuard();
let selection: LatestRequest = selectGuard.begin();
// 表格：只应用最后发出的表格请求；遮罩只跟踪手动加载（tableLoadingGuard）。
const tableGuard = createLatestRequestGuard();
const tableLoadingGuard = createLatestRequestGuard();
// 发起回放后等列表期间用户另选过回放（列表点选、前进后退），就不再切到新回放：另选时作废发起时拿到的令牌。
const autoSelectGuard = createLatestRequestGuard();
// 页面作用域：卸载后，计算任务、发起与取消的返回不再操作界面。
const pageScope = createSubmitScope();
// tableRefreshPending 是表格落后于服务端、需要再静默刷新一次的回放：手动请求在途时被跳过的后台刷新、失败的后台刷新
// 都记在这里；之后任何一次对它的表格请求发出时清除（读到的数据是此刻之后的），请求失败或又被跳过会重新记下。
let tableRefreshPending = "";
// tableLoadedPage 是表格当前显示的数据所属的页（0 表示还没有读到）：手动翻页失败时页码回到它。
let tableLoadedPage = 0;

// pending 是刚发出、路由还没生效的导航目标：连续两次写入（如先 push 再由 select 补写）以它为基准，
// 避免读到滞后的 route.query 而把 push 误变成 replace，或用旧的对象写回。
let pending: { state: ReplayQueryState; query: Record<string, string>; mode: "push" | "replace" } | null = null;

/** 把状态补丁写入 URL：只在回放页自己的路由上写，且与当前（或待生效）query 语义相同时不导航。 */
function writeQuery(patch: Partial<ReplayQueryState>, mode: "push" | "replace" = "replace") {
  if (!isCurrentTab()) return;
  const state = { ...(pending?.state ?? parsed.value), ...patch };
  const query = { tab: "replay", ...buildReplayQuery(state) };
  if (sameQuery(query, pending?.query ?? route.query)) return;
  // 上一次 push 还没生效就又来一次写入：后者会取消前者，必须沿用 push，否则这条历史记录就被替换掉了。
  if (pending?.mode === "push") mode = "push";
  const mine = { state, query, mode };
  pending = mine;
  const done = mode === "push" ? router.push({ name: ROUTE_NAME, query }) : router.replace({ name: ROUTE_NAME, query });
  void Promise.resolve(done).finally(() => {
    if (pending === mine) pending = null;
  });
}

const metrics = computed(() => parseMetrics(selected.value?.metrics_json));
const replayVersions = computed(() => parseReplayVersions(selected.value?.metrics_json));
const partialMetrics = computed(() => selected.value?.status === "cancelled" || selected.value?.status === "failed");
// 等待提示只针对正在显示、刚被取消、还没有指标的那个回放，超过等待期限即失效。
const awaitingShown = computed(() => {
  const waiting = awaitingMetrics.value;
  const current = selected.value;
  return Boolean(
    waiting &&
      current &&
      waiting.replayId === current.replay_id &&
      current.status === "cancelled" &&
      !metrics.value &&
      clock.value <= waiting.until
  );
});
const detailCache = new WeakMap<ReplayBar, ReturnType<typeof parseBarDetail>>();

/** 一期的持仓持仓簿与摘要（完整记录才有），按记录缓存解析结果。 */
function barDetail(bar: ReplayBar) {
  let detail = detailCache.get(bar);
  if (!detail) {
    detail = parseBarDetail(bar);
    detailCache.set(bar, detail);
  }
  return detail;
}

// ---- 对比：勾选 2～5 个，曲线画在一张图上、指标并排；换页后勾选保留 ----
const compareList = ref<Replay[]>([]);
const compareVisible = ref(false);
function toggleCompare(replay: Replay) {
  const kept = compareList.value.filter(item => item.replay_id !== replay.replay_id);
  compareList.value = kept.length === compareList.value.length ? [...kept, replay] : kept;
  if (compareList.value.length < 2) compareVisible.value = false;
}

/** 回放对象的说明：定义名称（或 ID），或未保存的 DSL 文本。 */
function sourceLabel(replay: Replay): string {
  return replaySourceLabel(replay, strategyStore.strategyCatalog);
}

function pct(value: number | null) {
  return value !== null && Number.isFinite(value) ? `${normalizeZero(value * 100, 2).toFixed(2)}%` : "-";
}

function signedPct(value: number) {
  if (!Number.isFinite(value)) return "-";
  const cleaned = normalizeZero(value * 100, 2);
  const sign = cleaned > 0 ? "+" : "";
  return `${sign}${cleaned.toFixed(2)}%`;
}

function ratio(value: number | null) {
  return value !== null && Number.isFinite(value) ? normalizeZero(value, 2).toFixed(2) : "-";
}

function bps(value: number | null) {
  return value !== null && Number.isFinite(value) ? normalizeZero(value, 2).toFixed(2) : "-";
}

function formatTradedMultiple(multiple: number) {
  if (!Number.isFinite(multiple) || multiple <= 0) return "0.00";
  if (multiple < 0.0001) return "<0.0001";
  if (multiple < 0.01) return multiple.toFixed(4);
  return multiple.toFixed(2);
}

function formatPrecision(value: number, minDigits: number, maxDigits: number) {
  if (!Number.isFinite(value)) return "-";
  const fixed = value.toFixed(maxDigits);
  const trimmed = fixed.replace(/0+$/, "");
  const dot = trimmed.indexOf(".");
  if (dot < 0) return value.toFixed(minDigits);
  const decimals = trimmed.length - dot - 1;
  return decimals < minDigits ? value.toFixed(minDigits) : trimmed;
}

function formatSignedDecimal(value: number, digits: number) {
  if (!Number.isFinite(value)) return "-";
  const cleaned = normalizeZero(value, digits);
  const sign = cleaned > 0 ? "+" : "";
  return `${sign}${cleaned.toFixed(digits)}`;
}

function exportSeriesCsv() {
  const current = selected.value;
  const exportBars = chartBars.value;
  if (!current || !exportBars.length) return;
  const csv = buildReplaySeriesCsv(exportBars, {
    zone: displayZone.value,
    usesSwap: replayUsesSwap(current),
    initialEquity: metrics.value?.initial_equity
  });
  saveBlob(new Blob([csv], { type: "text/csv;charset=utf-8" }), `replay_${current.replay_id}.csv`);
}

/** 手动刷新顺带重读策略目录，别处新建的定义也能出现在发起回放的下拉里。 */
function manualRefresh() {
  strategyStore.invalidateStrategyCatalog();
  void loadStrategies();
  void loadReplays();
}

async function loadStrategies() {
  try {
    await strategyStore.loadAllStrategies(200);
    errors.strategies = "";
  } catch (err) {
    errors.strategies = `策略定义加载失败：${err instanceof Error ? err.message : "未知错误"}`;
  }
}

/**
 * 应用一次列表响应：之后又发出过列表请求（手动加载、翻页；翻页必然发出新请求）或页面已卸载时丢弃，返回是否应用。
 * 还没有选中回放时选中第一条：手动加载与轮询哪个先应用都会触发，选择在后台进行，不拖住列表的加载态。
 */
function applyReplayList(request: LatestRequest, result: PagedList<Replay>): boolean {
  if (!request.isLatest()) return false;
  readAt.value = formatInstant(Date.now(), displayZone.value, "clock");
  replays.value = result.items;
  replayTotal.value = result.page.total;
  errors.list = "";
  if (!selectedId.value && !(pending?.state ?? parsed.value).replayId && result.items.length)
    void select(result.items[0].replay_id);
  return true;
}

async function loadReplays() {
  const request = listGuard.begin();
  const loading = listLoadingGuard.begin();
  listLoading.value = true;
  try {
    const result = await listReplays({ page: replayPage.value, size: replayPageSize });
    if (applyReplayList(request, result)) pollFailures.value = 0;
  } catch (err) {
    if (request.isLatest()) errors.list = `回放列表加载失败：${err instanceof Error ? err.message : "未知错误"}`;
  } finally {
    if (loading.isLatest()) listLoading.value = false;
  }
}

function changeReplayPage(page: number) {
  replayPage.value = page;
  writeQuery({ page });
  loadReplays();
}

async function loadTasks() {
  const spaceId = spaceStore.selectedSpaceId;
  if (!spaceId) return;
  const mounted = pageScope.begin();
  tasksLoading.value = true;
  try {
    const items = (await listAllFactorTasks()).map(info => info.factor_task);
    if (!mounted.isCurrent()) return;
    // 只列当前空间里已经建出结果数据集的任务（创建中的还没有结果 View）。
    tasks.value = items.filter(task => task.space_id === spaceId && task.status !== "pending");
    errors.tasks = "";
  } catch (err) {
    if (mounted.isCurrent()) errors.tasks = `计算任务列表加载失败：${err instanceof Error ? err.message : "未知错误"}`;
  } finally {
    if (mounted.isCurrent()) tasksLoading.value = false;
  }
}

/** 从已加载的 brief 记录之后增量读取；isCurrent 为假表示请求已被新选择取代或页面已卸载，返回 null。 */
async function fetchSeries(replayId: string, known: ReplayBar[], isCurrent: () => boolean): Promise<ReplayBar[] | null> {
  let merged = known;
  for (let page = Math.floor(known.length / seriesPageSize) + 1; ; page += 1) {
    const next = await listReplayBars(replayId, { page, size: seriesPageSize, brief: true });
    if (!isCurrent()) return null;
    merged = mergeBars(merged, next.items);
    if (next.items.length < seriesPageSize || merged.length >= next.page.total) return merged;
  }
}

/**
 * 读取表格当前页的完整记录（含目标与持仓）。被更新的表格请求或选择取代（含页面卸载）时丢弃结果与错误；
 * 成功时清除表格的错误。silent 用于后台轮询：失败交给轮询计数，不在页面上单独提示。
 */
async function loadTablePage(replayId: string, isCurrent: () => boolean, silent = false) {
  const request = tableGuard.begin();
  // 轮询刷新不显示加载遮罩：运行中的回放停在末页时，每 5 秒闪一次会很干扰。
  const loading = silent ? null : tableLoadingGuard.begin();
  const live = () => isCurrent() && request.isLatest();
  if (tableRefreshPending === replayId) tableRefreshPending = "";
  const page = tablePage.value;
  if (loading) tableLoading.value = true;
  try {
    const result = await listReplayBars(replayId, { page, size: tablePageSize });
    if (!live()) return;
    tableRows.value = result.items;
    tableTotal.value = result.page.total;
    tableLoadedPage = page;
    errors.table = "";
  } catch (err) {
    if (!live()) return;
    if (silent) {
      // 后台刷新失败：回放可能已是终态、轮询不再刷新表格，记下待刷新让轮询继续重试（连续失败由轮询计数提示）。
      tableRefreshPending = replayId;
      throw err;
    }
    // 手动翻页失败：页码回到上一次成功显示的页。Arco 的分页只在页码变化时触发翻页，页码停在失败的那一页就点不动了。
    // 还没有成功显示过任何页（首次加载失败）时回到第 1 页。
    tablePage.value = tableLoadedPage || 1;
    writeQuery({ barPage: tablePage.value });
    // 表格停在旧快照：记为待刷新，结尾补一次静默刷新，之后由轮询继续重试（回放已是终态时也一样）。
    tableRefreshPending = replayId;
    errors.table = `周期记录加载失败：${err instanceof Error ? err.message : "未知错误"}`;
  } finally {
    if (loading?.isLatest()) {
      tableLoading.value = false;
      // 手动请求在途时跳过了后台刷新：回放可能已经结束、轮询不会再刷新表格，这里补一次，免得表格停在手动请求读到的旧快照上。
      if (tableRefreshPending === replayId && isCurrent()) {
        void loadTablePage(replayId, isCurrent, true).catch(err => {
          errors.table = `周期记录加载失败：${err instanceof Error ? err.message : "未知错误"}`;
        });
      }
    }
  }
}

/**
 * 是否等待部分指标：已取消、已经有周期、还没有指标的回放，执行器读完当前分段才写入指标，继续轮询等它（最多 2 分钟，
 * 按浏览器时钟计时）。observedCancel 表示亲眼看到它被取消（本页取消成功，或轮询看到从排队、运行中变为已取消），
 * 直接等待；直接打开一个已取消的回放时才判断它是不是刚取消的，并且用服务端时间比较（浏览器时钟可能不准），
 * 读不到服务端时间就不等待。
 */
function maybeAwaitMetrics(replay: Replay, observedCancel: boolean) {
  if (replay.status !== "cancelled" || parseMetrics(replay.metrics_json) || !series.value.length) return;
  if (awaitingMetrics.value?.replayId === replay.replay_id) return;
  // 直接打开时等待期限从取消时刻（按服务端时间换算）算起，而不是从打开页面算起。
  let elapsed = 0;
  if (!observedCancel) {
    const now = serverNow();
    const updated = toInstantMs(replay.updated_at);
    if (now === null || updated === null || now - updated > 120_000) return;
    elapsed = Math.max(0, now - updated);
  }
  clock.value = Date.now();
  awaitingMetrics.value = { replayId: replay.replay_id, until: clock.value + 120_000 - elapsed };
}

/** 用户在列表里选择一个回放。 */
function pick(replayId: string) {
  compareVisible.value = false;
  autoSelectGuard.invalidate();
  writeQuery({ replayId, barPage: 1 }, "push");
  void select(replayId);
}

/**
 * 选择并加载一个回放。observedCancel 见 maybeAwaitMetrics；keepTablePage 为 true 且重读的是同一个回放时，表格停在
 * 当前页（取消后的整体重读）。
 */
async function select(replayId: string, options: { observedCancel?: boolean; keepTablePage?: boolean; tablePage?: number } = {}) {
  selection = selectGuard.begin();
  const isCurrent = selection.isLatest;
  // 换了回放（发起新的、前进后退）就回到单个回放的详情
  if (selectedId.value !== replayId) compareVisible.value = false;
  const page = options.tablePage ?? (options.keepTablePage && selectedId.value === replayId ? tablePage.value : 1);
  // 自动选择、发起后选择等没有经过 pick 的入口也要让 URL 指向当前对象（已指向时不动）。
  writeQuery({ replayId, barPage: page });
  // 立即清掉上一个回放的详情与错误：加载期间不能显示旧回放，取消等操作也不能作用在旧回放上。
  replayKline.reset();
  tableLoadedPage = 0;
  selectedId.value = replayId;
  selected.value = null;
  errors.detail = "";
  series.value = [];
  tableRows.value = [];
  tableTotal.value = 0;
  tablePage.value = page;
  errors.table = "";
  detailLoading.value = true;
  try {
    const replay = await getReplay(replayId);
    if (!isCurrent()) return;
    const all = await fetchSeries(replayId, [], isCurrent);
    if (all === null) return;
    selected.value = replay;
    series.value = all;
    errors.detail = "";
    pollFailures.value = 0;
    maybeAwaitMetrics(replay, Boolean(options.observedCancel));
    detailLoading.value = false;
    await loadTablePage(replayId, isCurrent);
  } catch (err) {
    if (isCurrent()) errors.detail = `回放详情加载失败：${err instanceof Error ? err.message : "未知错误"}`;
  } finally {
    if (isCurrent()) detailLoading.value = false;
  }
}

function changeTablePage(page: number) {
  tablePage.value = page;
  writeQuery({ barPage: page });
  void loadTablePage(selectedId.value, selection.isLatest);
}

function retryDetail() {
  if (selectedId.value) void select(selectedId.value, { tablePage: tablePage.value });
}

function retryTable() {
  if (selectedId.value) void loadTablePage(selectedId.value, selection.isLatest);
}

/** 所选回放是否还需要轮询：排队或运行中，或刚取消、部分指标尚未写入（最多等 2 分钟），或表格落后、待刷新。 */
function selectedNeedsRefresh(): boolean {
  const current = selected.value;
  if (!current || current.replay_id !== selectedId.value) return false;
  return (
    current.status === "queued" ||
    current.status === "running" ||
    awaitingShown.value ||
    tableRefreshPending === current.replay_id
  );
}

/** 轮询只刷新需要刷新的所选回放：曲线增量追加并就地更新，表格停在末页时一并刷新。 */
async function refreshSelected() {
  const current = selected.value;
  if (!current || !selectedNeedsRefresh()) return;
  const replayId = current.replay_id;
  const isCurrent = selection.isLatest;
  const replay = await getReplay(replayId);
  if (!isCurrent()) return;
  const all = await fetchSeries(replayId, series.value, isCurrent);
  if (all === null) return;
  selected.value = replay;
  if (all.length !== series.value.length) {
    series.value = all;
  }
  maybeAwaitMetrics(replay, current.status === "queued" || current.status === "running");
  const lastPage = Math.max(1, Math.ceil(all.length / tablePageSize));
  // 表格没有落后、停在较早的页、状态也没变化时不用刷新。
  if (tableRefreshPending !== replayId && tablePage.value < lastPage - 1 && replay.status === current.status) return;
  // 用户正在手动翻页（遮罩还在）时不做后台刷新：后台请求会把还没返回的手动请求作废，失败时表格就停在旧页的数据上。
  // 记下待刷新，由手动请求结束时补上。
  if (tableLoading.value) {
    tableRefreshPending = replayId;
    return;
  }
  await loadTablePage(replayId, isCurrent, true);
}

async function start() {
  errors.start = validateReplayForm(form);
  const source = replaySourceOf(form);
  if (errors.start || !source || !form.range) return;
  const [startTime, endTime] = form.range;
  const mounted = pageScope.begin();
  const autoSelect = autoSelectGuard.begin();
  const fundingColumn = replayFundingColumn(form);
  starting.value = true;
  try {
    const started = await startReplay({
      ...source,
      factor_tasks: replayFactorTasks(form),
      start_time: startTime,
      end_time: endTime,
      spot_fee_bps: Number(form.spot_fee_bps) || 0,
      swap_fee_bps: Number(form.swap_fee_bps) || 0,
      slippage_bps: Number(form.slippage_bps) || 0,
      rebalance_threshold: (Number(form.rebalance_threshold_pct) || 0) / 100,
      ...(fundingColumn ? { funding_column: fundingColumn } : {}),
      input: form.input,
      fill_mode: form.fill_mode,
      compact_bars: form.compact_bars
    });
    if (!mounted.isCurrent()) return;
    Message.success(
      `回放已排队：共 ${started.bar_count} 根，首根 ${formatInstant(started.first_bar_end, displayZone.value)}，末根 ${formatInstant(started.last_bar_end, displayZone.value)}`
    );
    closeCreate();
    replayPage.value = 1;
    writeQuery({ page: 1 });
    await loadReplays();
    // 等待期间用户在列表里另选了回放：尊重用户的选择，不再切到新回放。
    if (!mounted.isCurrent() || !autoSelect.isLatest()) return;
    // 列表原先为空时，列表加载会自动选中第一条（就是新回放），已经在加载，不必再选一次。
    if (selectedId.value !== started.replay.replay_id) await select(started.replay.replay_id);
  } catch (err) {
    if (mounted.isCurrent()) errors.start = `回放发起失败：${err instanceof Error ? err.message : "未知错误"}`;
  } finally {
    starting.value = false;
  }
}

function confirmCancel() {
  Modal.confirm({
    title: "取消这个回放？",
    content: "回放不支持续跑，取消后只保留已写入的周期记录。",
    okText: "取消回放",
    okButtonProps: { status: "warning" },
    cancelText: "继续运行",
    onOk: () => void cancel()
  });
}

async function cancel() {
  // 只能取消正在显示的回放：切换选择后详情尚未加载完成时不能作用在旧回放上。
  if (!selected.value || selected.value.replay_id !== selectedId.value) return;
  const mounted = pageScope.begin();
  const replayId = selected.value.replay_id;
  cancelling.value = true;
  try {
    await cancelReplay(replayId);
    if (!mounted.isCurrent()) return;
    await loadReplays();
    // 取消后整体重读：补上取消前写入的最后几根，表格停在当前页；本页取消成功即进入等待部分指标。
    if (mounted.isCurrent() && selectedId.value === replayId)
      await select(replayId, { observedCancel: true, keepTablePage: true });
  } catch (err) {
    // 页面卸载（含切换空间整页重建）后，旧页面的取消失败不再提示。
    if (mounted.isCurrent()) reportError(err);
  } finally {
    cancelling.value = false;
  }
}

async function togglePin() {
  if (!selected.value || selected.value.replay_id !== selectedId.value) return;
  const mounted = pageScope.begin();
  const replayId = selected.value.replay_id;
  const nextPinned = !selected.value.pinned;
  pinning.value = true;
  try {
    const updated = await pinReplay(replayId, nextPinned);
    if (!mounted.isCurrent()) return;
    if (selected.value?.replay_id === replayId) {
      selected.value = { ...selected.value, pinned: updated.pinned, updated_at: updated.updated_at };
    }
    Message.success(updated.pinned ? "已固定为基准（不受保留期与条数上限清理）" : "已取消固定基准");
    if (updated.pinned && replayPage.value !== 1) {
      replayPage.value = 1;
      writeQuery({ page: 1 });
    }
    await loadReplays();
  } catch (err) {
    if (mounted.isCurrent()) reportError(err);
  } finally {
    pinning.value = false;
  }
}

function openCreate() {
  if (!parsed.value.create) writeQuery({ create: true }, "push");
}

/** 按所选回放的配置重新发起：直接基于已加载的回放详情填充发起表单（DSL 用当时的原文），并显式清空实例来源。 */
function rerunWithConfig() {
  const current = selected.value;
  if (!current || current.replay_id !== selectedId.value) return;
  const next = replayFormFromReplay(current);
  const taskMarkets = Object.keys(next.tasks);
  Object.assign(form, {
    ...next,
    instance_strategy_id: "",
    single_market: taskMarkets.length === 1 ? taskMarkets[0] : ""
  });
  openCreate();
}
/** 关闭创建抽屉：预填一并从 URL 清除（它们只表示创建来源，不表示分析对象）。 */
function closeCreate() {
  writeQuery({ create: false });
}
/** 建立创建上下文时应用入口预填；之后的翻页、选择、轮询都不会覆盖正在编辑的草稿。 */
function applyPrefill() {
  const { strategyId, instanceId, factorTasks } = parsed.value.prefill;
  if (instanceId) {
    form.instance_id = instanceId;
    void loadInstanceStrategy(instanceId);
  } else if (strategyId) {
    form.instance_id = "";
    form.strategy_id = strategyId;
    form.source = "definition";
  }
  if (Object.keys(factorTasks).length) form.tasks = { ...factorTasks };
}
/**
 * 从实例发起时读回实例引用的策略定义，表单据此判断是不是策略池（池的资金费写在池 DSL 里，不显示资金费列）。
 * 读取失败时不提示，表单按不是池处理，提交后由后端校验；读回之前用户已改了来源时丢弃结果。
 */
async function loadInstanceStrategy(instanceId: string) {
  form.instance_strategy_id = "";
  try {
    const instance = await getInstance(instanceId);
    if (form.instance_id === instanceId) form.instance_strategy_id = instance.strategy_id;
  } catch {
    // 读不到实例时保持空值
  }
}
/** URL 里有显式 replay_id 时直接读取它（即使不在当前列表页），失败也不回退到第一条。 */
function applyRouteSelection() {
  const { replayId, barPage } = parsed.value;
  if (replayId && replayId !== selectedId.value) void select(replayId, { tablePage: barPage });
}

// 每 5 秒一轮（usePolling：页面隐藏时暂停、上一轮没结束不叠加）。
async function pollTick() {
  clock.value = Date.now();
  if (awaitingMetrics.value && clock.value > awaitingMetrics.value.until) awaitingMetrics.value = null;
  // 手动加载、翻页还没返回时这一轮不发：轮询作为更晚发出的请求会让翻页的结果作废，轮询再失败时页码已是新页、
  // 列表却还是旧页，翻页自己的错误也不显示。下一轮再刷新。
  if (listLoading.value) return;
  // 所选回放不在当前列表页时也要刷新：轮询条件看列表与所选回放两处。
  if (!replays.value.some(item => item.status === "queued" || item.status === "running") && !selectedNeedsRefresh()) return;
  const request = listGuard.begin();
  try {
    // 轮询请求不弹全局错误：失败由下面的计数在页面上统一提示，断网时不会每 5 秒弹出一串错误。
    const result = await listReplays({ page: replayPage.value, size: replayPageSize });
    // 之后又发出过列表请求（手动加载、翻页）或页面已卸载：这一轮作废，下一轮再刷新所选回放。
    if (!applyReplayList(request, result)) return;
    await refreshSelected();
    pollFailures.value = 0;
  } catch {
    if (request.isLatest()) pollFailures.value += 1;
  }
}
usePolling(pollTick, 5000);

onMounted(() => {
  // 空间内页面在空间初始化或切换时由主视图整页重建；无已选空间时不发起空间内请求。
  if (!spaceStore.selectedSpaceId) return;
  loadStrategies();
  applyRouteSelection();
  loadTasks();
  loadReplays();
});
watch(
  () => parsed.value.create,
  open => {
    if (open) applyPrefill();
  },
  { immediate: true }
);
// URL 的外部变化：前进后退、深链接。
watch(
  () => [parsed.value.replayId, parsed.value.barPage, parsed.value.page] as const,
  ([replayId, barPage, page]) => {
    if (!isCurrentTab()) return;
    if (page !== replayPage.value) {
      replayPage.value = page;
      void loadReplays();
    }
    if (!spaceStore.selectedSpaceId) return;
    // URL 去掉了 replay_id（例如再次点击菜单进入本页）：本地选择跟着回到默认——选中列表第一条并写回 URL。
    if (!replayId) {
      if (selectedId.value && !pending && replays.value.length) void select(replays.value[0].replay_id);
      return;
    }
    if (replayId !== selectedId.value) {
      // 外部导航（前进后退、深链接）等同用户另选：发起回放等待期间发生时，完成后不再抢选新回放。
      autoSelectGuard.invalidate();
      void select(replayId, { tablePage: barPage });
    } else if (barPage !== tablePage.value) changeTablePage(barPage);
  }
);

onBeforeUnmount(() => {
  // 作废进行中的请求：返回后不再写界面，也不再接着读取（列表自动选择、详情翻页、表格补刷新）。
  replayKline.reset();
  pageScope.invalidate();
  listGuard.invalidate();
  selectGuard.invalidate();
});
</script>

<style scoped lang="scss">
@use "../shared/strategy-page.scss";

.muted {
  color: var(--color-text-3);
  font-size: 12px;
}
.replay-layout {
  display: grid;
  grid-template-columns: 280px minmax(0, 1fr);
  align-items: start;
  gap: 20px;
}
.replay-side {
  position: sticky;
  top: 0;
  max-height: calc(100vh - 200px);
  overflow-y: auto;
}
.replay-main {
  min-width: 0;
}
.top-alert {
  margin-bottom: var(--moox-space-2);
}
.section-title {
  margin-bottom: 8px;
  font-weight: 600;
}
.mono {
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12px;
}
.detail-head {
  display: flex;
  flex-wrap: wrap;
  align-items: flex-start;
  justify-content: space-between;
  gap: 8px 16px;
  margin-bottom: 12px;
}
.detail-title {
  display: grid;
  gap: 4px;
  min-width: 0;
}
.detail-name {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: 16px;
}
.detail-source {
  font-size: 16px;
  font-weight: 600;
}
.detail-facts {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(220px, 1fr));
  gap: 10px 24px;
  margin: 0 0 16px;
  padding: 12px 0;
  border-top: 1px solid var(--color-border-2);
  border-bottom: 1px solid var(--color-border-2);
}
.detail-facts > div {
  min-width: 0;
}
.detail-facts dt {
  margin-bottom: 2px;
  color: var(--color-text-3);
  font-size: 12px;
}
.detail-facts dd {
  margin: 0;
  overflow-wrap: anywhere;
}
.metrics {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: 10px;
  margin-bottom: 12px;
}
.metric {
  display: grid;
  gap: 4px;
  padding: 10px;
  background: var(--color-fill-2);
}
.metric span {
  color: var(--color-text-3);
  font-size: 12px;
}
.metric strong {
  font-size: 16px;
  font-variant-numeric: tabular-nums;
}
.metric-sub {
  color: var(--color-text-3);
  font-size: 11px;
  line-height: 1.3;
}
.up {
  color: rgb(var(--moox-up));
}
.down {
  color: rgb(var(--moox-down));
}
.weight-cell {
  display: flex;
  align-items: center;
  gap: 8px;
}
.weight-track {
  flex: 1;
  height: 6px;
  border-radius: 3px;
  background: var(--color-fill-3);
  overflow: hidden;
}
.weight-fill {
  height: 100%;
  border-radius: 3px;
}
.weight-fill.is-long {
  background: rgb(var(--moox-up));
}
.weight-fill.is-short {
  background: rgb(var(--moox-down));
}
.weight-pct {
  min-width: 68px;
  text-align: right;
  font-variant-numeric: tabular-nums;
}
.limits {
  margin-bottom: 12px;
}
.evidence-grid {
  display: grid;
  grid-template-columns: repeat(auto-fill, minmax(220px, 1fr));
  gap: 8px 20px;
  margin: 0 0 10px;
}
.evidence-grid > div {
  min-width: 0;
}
.evidence-grid dt {
  margin-bottom: 2px;
  color: var(--color-text-3);
  font-size: 12px;
}
.evidence-grid dd {
  margin: 0;
  overflow-wrap: anywhere;
}
.evidence-block {
  margin-bottom: 6px;
}
.evidence-limitations {
  margin: 6px 0 0;
  padding-left: 18px;
}
.pool-detail {
  margin-bottom: 12px;
}
.limits ul {
  margin: 0;
  padding-left: 18px;
}
.targets {
  color: var(--color-text-2);
  font-size: 12px;
}
.instrument-link {
  padding: 0;
  border: 0;
  background: transparent;
  color: rgb(var(--arcoblue-6));
  font: inherit;
  cursor: pointer;
  text-decoration: none;
}
.instrument-link:hover {
  text-decoration: underline;
}
.instrument-link.is-loading {
  opacity: 0.65;
  cursor: wait;
}
.instrument-link:focus-visible {
  outline: 2px solid rgb(var(--arcoblue-6));
  outline-offset: 2px;
  border-radius: 2px;
}
.detail-loading {
  display: flex;
  justify-content: center;
  padding: 48px 0;
}
.dsl {
  margin: 0;
  white-space: pre-wrap;
  font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
  font-size: 12px;
}
.bar-detail {
  display: grid;
  gap: 6px;
  font-size: 12px;
}
@media (max-width: 900px) {
  .replay-layout {
    grid-template-columns: minmax(0, 1fr);
  }
  .replay-side {
    position: static;
    max-height: none;
  }
  .metrics {
    grid-template-columns: repeat(2, minmax(0, 1fr));
  }
}
</style>
