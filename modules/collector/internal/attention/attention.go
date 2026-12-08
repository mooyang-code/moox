// Package attention 声明 Collector 需要人看的情况（关注项）：指标 moox_attention_active，由 report.Attention 上报。
// 下架检测、事件发件箱等多个来源各自报告自己的那部分，report.Attention 合并后一起上报。
package attention

import (
	"github.com/mooyang-code/moox/packages/report"
	"github.com/prometheus/client_golang/prometheus"
)

// 需要人看的情况。Monitor 按 kind 生成检查 attention:collector:<kind>，名称与级别在 Kinds 里，detail 是来源和原因。
const (
	// KindSourceFailed 是某个下架来源连续失败了几次。
	KindSourceFailed = "delist_source_failed"
	// KindReadonlyKeyMissing 是读不到币安只读 Key，币安现货来源本轮跳过。
	KindReadonlyKeyMissing = "delist_readonly_key_missing"
	// KindOutboxStuck 是事件发件箱里的事件积压过久没发布出去，或有无效事件被搁置。
	KindOutboxStuck = "event_outbox_stuck"
	// KindConsumerFailed 是连上 EventBus 之后的初始化（例如 K 线合成的消费者）连续失败，一直没有成功。
	KindConsumerFailed = "eventbus_consumer_failed"
	// KindResampleJobStuck 是历史 K 线合成作业连续失败多轮、仍在退避重试。
	KindResampleJobStuck = "resample_job_stuck"
	// KindEastMoneyCooling 是标的列表同步用到的东方财富主机（push2 与 push2test）都被限流、Collector 已主动冷却，同步暂缓；
	// push2 单独冷却时回退 push2test，同步照常，不上报。任一主机探测成功即恢复；冷却结束后若一直没有新请求，值会保持 1，直到下一次探测成功。
	KindEastMoneyCooling = "eastmoney_cooling_down"
	// KindStreamHeartbeatLost 是有启用推送数据集的空间，collector-stream 心跳不存在或超过 stream.heartbeat_timeout_seconds。
	KindStreamHeartbeatLost = "stream_heartbeat_lost"
	// KindStreamPeriodsMissing 是推送数据集连续 3 个周期有截止时仍缺的标的（疑似下架不计）。
	KindStreamPeriodsMissing = "stream_periods_missing"
	// KindCoordinationFailing 是采集计划协调失败，或最近一次对账成功超过 plan_health.stale_after。
	KindCoordinationFailing = "fetch_coordination_failing"
	// KindSubjectTagUnhealthy 是内置标的标签（种子导入的 binance_spot、cn_hs300、hk_hsi 等）同步失败、
	// 没有可用的采集对象，或上次同步距今超过 3 个同步周期。
	KindSubjectTagUnhealthy = "subject_tag_unhealthy"
)

// Kinds 是 Collector 声明的全部关注项。warning 只需提醒、不算故障：缺币安只读 Key 时只是现货下架改为手工登记；
// 东方财富冷却时只是标的列表同步暂缓（云函数采集不受影响），冷却结束探测成功后自动恢复。
var Kinds = []report.AttentionKind{
	{Kind: KindSourceFailed, Name: "下架检测来源连续失败", Severity: report.AttentionCritical},
	{Kind: KindReadonlyKeyMissing, Name: "下架检测缺少币安只读 Key", Severity: report.AttentionWarning},
	{Kind: KindOutboxStuck, Name: "Collector 事件发件箱积压", Severity: report.AttentionCritical},
	{Kind: KindConsumerFailed, Name: "Collector EventBus 消费者启动失败", Severity: report.AttentionCritical},
	{Kind: KindResampleJobStuck, Name: "K 线历史合成作业连续失败", Severity: report.AttentionCritical},
	{Kind: KindEastMoneyCooling, Name: "东方财富请求被限流，Collector 已暂停访问", Severity: report.AttentionWarning},
	{Kind: KindStreamHeartbeatLost, Name: "行情推送 collector-stream 心跳中断", Severity: report.AttentionCritical},
	{Kind: KindStreamPeriodsMissing, Name: "行情推送连续缺失", Severity: report.AttentionCritical},
	{Kind: KindCoordinationFailing, Name: "采集计划协调异常", Severity: report.AttentionCritical},
	{Kind: KindSubjectTagUnhealthy, Name: "内置采集对象标签异常", Severity: report.AttentionCritical},
}

// Attention 是 Collector 的关注项上报器。
type Attention = report.Attention

// New 注册关注项指标；同一个注册器上已注册过时返回已有的那份。
func New(registerer prometheus.Registerer) *Attention {
	attention, err := report.NewAttention(registerer, Kinds)
	if err != nil {
		// 只有声明本身写错才会失败，属于编程错误。
		panic(err)
	}
	return attention
}

// Value 返回某个种类、某条 detail 当前的值（测试用）：正在上报这条 detail 时为 1，否则为 0。
func Value(a *Attention, kind, detail string) float64 {
	if detail != "" && a.Active()[kind] == detail {
		return 1
	}
	return 0
}
