package telemetry

import (
	"regexp"
	"sync"
	"time"

	"github.com/mooyang-code/moox/packages/report"
	"github.com/prometheus/client_golang/prometheus"
)

// 需要人看的情况。Monitor 按 kind 生成检查，detail 是账户名和原因。
const (
	AttentionTargetRejected  = "target_rejected"
	AttentionAutoPaused      = "auto_paused"
	AttentionTargetBlocked   = "target_blocked"
	AttentionAccountNotReady = "account_not_ready"
	AttentionTargetExpired   = "target_expired"
	// AttentionTargetReversal 是同一目标内同一账户同一标的出现反向子单：说明下多了。
	AttentionTargetReversal = "target_reversal"
	// AttentionRateLimited 是交易所接口限流或封禁暂停。
	AttentionRateLimited = "rate_limited"
	// AttentionTurnoverHigh 是组合账户 1 小时成交额异常偏高。
	AttentionTurnoverHigh = "turnover_high"
	// AttentionUnknownResults 是 1 分钟内下单结果未知偏多。
	AttentionUnknownResults = "unknown_results"
	// AttentionInspectionBlocked 是交易账户的密钥检测发现阻断项（提现权限、疑似统一账户旧密钥等）。
	AttentionInspectionBlocked = "inspection_blocked"
	// AttentionInspectionFailing 是密钥复查连续多次没有检测成功。
	AttentionInspectionFailing = "inspection_failing"
	// AttentionTransferShortfall 是普通账户合约钱包可划转的资金不够，现货买入被按比例缩小。
	AttentionTransferShortfall = "transfer_shortfall"
	// AttentionTransferFailing 是钱包划转、归集出了问题：连续失败、查询持续失败、未结划转迟迟没确认。
	AttentionTransferFailing = "transfer_failing"
	// AttentionMarginRatioLow 是实盘账户保证金率跌到阈值以下，风控已暂停组合并减仓，等用户确认安全后手动恢复。
	AttentionMarginRatioLow = "margin_ratio_low"
	// AttentionValuationDegraded 是受管资产取不到价（已下架、停止交易、交易所确认标的不存在或暂时取价失败），
	// 权益按最后已知价或 0 计，没有阻断采样。
	AttentionValuationDegraded = "valuation_degraded"
	// AttentionFlattenOrdersUnsettled 是清仓、减仓、下架清仓结束时有子单没收拾掉（收尾满 30 分钟仍解析不出结果、
	// 交易所确认标的不存在），动作照常结束，这些子单要人工到交易所核对。
	AttentionFlattenOrdersUnsettled = "flatten_orders_unsettled"
	// AttentionReleaseOrdersStuck 是过期目标（含停用策略后关闭会话缩短了有效期的目标）的挂单连续撤不下来超过 10 分钟
	// （例如交易账户会话一直建不起来、凭证失效）：执行器的过期路径仍在重试，撤下来即消除。
	AttentionReleaseOrdersStuck = "release_orders_stuck"
	// AttentionOrdersInstrumentGone 是账户同步发现订单的标的已下架、交易所查不到（币安 -1121、OKX 51001）：未结束的单
	// 已按过期结束并释放资金预留；订单（含已结束的单）的累计成交领先已入账成交明细的，缺口已按已入账值收掉（成交明细缺失）。
	// 这些单实际成交了多少要人工到交易所核对，持仓、余额以同步结果为准。
	AttentionOrdersInstrumentGone = "orders_instrument_gone"
	// AttentionFillIngestFailed 是一笔成交没能记进本地账本（订单状态不允许、数量超量等）：账户保持未就绪，
	// 每轮同步都会卡在同一笔，详情写明订单号和原因，要人工核对订单与成交。
	AttentionFillIngestFailed = "fill_ingest_failed"
	// AttentionClockSkew 是下单或查询遇到时间戳超窗（币安 -1021、OKX 50102）：本机时钟与交易所相差过大，请检查 NTP。
	AttentionClockSkew = "clock_skew"
	// AttentionIsolatedPosition 是交易所账户里有逐仓持仓：moox 只支持全仓单向，该持仓不入投影，所在组合已暂停（已暂停的不改原因）。
	AttentionIsolatedPosition = "isolated_position"
	// AttentionBalanceSyncFailing 是交易账户余额同步异常：连续失败 3 次、超过 15 分钟没成功，或本地与交易所余额差异超过 runtime.balance_difference_threshold。
	AttentionBalanceSyncFailing = "balance_sync_failing"
	// AttentionDelistDetected 是收到新的下架记录，且有组合持有或有账户没能判断是否持有（3 分钟窗口）。
	AttentionDelistDetected = "delist_detected"
	// AttentionRebalanceFailed 是调仓（目标收敛）运行本身出错：取价、下单、落库等环节报错，目标停在未收敛，
	// 工人下一轮重试；再次跑完即消除。目标被拒绝、持续阻塞、组合自动暂停各有自己的关注项。
	AttentionRebalanceFailed = "rebalance_failed"
	// AttentionDelistFailed 是下架处理需要人看：当前轮清仓失败或只平了一部分、30 分钟还没能发起、
	// 下架事件消费者没有运行、核对失败的记录在结束后 24 小时内。
	AttentionDelistFailed = "delist_failed"
	// AttentionPairUnbalanced 是配对的两条腿没配平：已退回并冷却、实际名义比例持续偏离目标，或整对平仓后还有持仓没平掉。
	AttentionPairUnbalanced = "pair_unbalanced"
	// AttentionRiskLimitBreached 是组合触发了风控规则（含只告警），解除后消除。
	AttentionRiskLimitBreached = "risk_limit_breached"
	// AttentionRiskUnreadable 是开着风控规则的组合超过 10 分钟没有新的权益数据，或风控设置读不出来。
	AttentionRiskUnreadable = "risk_unreadable"
)

// attentionKinds 是 Trade 声明的全部关注项：名称是告警标题。每种都要上报，恢复后 Monitor 才能看到值回到 0。
var attentionKinds = []report.AttentionKind{
	{Kind: AttentionTargetRejected, Name: "交易目标被拒绝", Severity: report.AttentionCritical},
	{Kind: AttentionAutoPaused, Name: "组合账户自动暂停", Severity: report.AttentionCritical},
	{Kind: AttentionTargetBlocked, Name: "交易目标持续阻塞", Severity: report.AttentionWarning},
	{Kind: AttentionAccountNotReady, Name: "执行账户持续未就绪", Severity: report.AttentionCritical},
	{Kind: AttentionTargetExpired, Name: "交易目标连续过期", Severity: report.AttentionWarning},
	{Kind: AttentionTargetReversal, Name: "同一目标内反向下单", Severity: report.AttentionWarning},
	{Kind: AttentionRateLimited, Name: "交易所接口限流", Severity: report.AttentionWarning},
	{Kind: AttentionTurnoverHigh, Name: "组合账户成交额异常偏高", Severity: report.AttentionWarning},
	{Kind: AttentionUnknownResults, Name: "下单结果未知偏多", Severity: report.AttentionCritical},
	{Kind: AttentionInspectionBlocked, Name: "交易账户密钥检测发现阻断项", Severity: report.AttentionCritical},
	{Kind: AttentionInspectionFailing, Name: "交易账户密钥检测连续失败", Severity: report.AttentionWarning},
	{Kind: AttentionTransferShortfall, Name: "合约钱包可划转资金不足，现货买入被缩小", Severity: report.AttentionWarning},
	{Kind: AttentionTransferFailing, Name: "钱包划转或归集出问题", Severity: report.AttentionCritical},
	{Kind: AttentionMarginRatioLow, Name: "合约保证金率过低", Severity: report.AttentionCritical},
	{Kind: AttentionValuationDegraded, Name: "估值降级（有持仓取不到价）", Severity: report.AttentionWarning},
	{Kind: AttentionFlattenOrdersUnsettled, Name: "清仓结束时有子单没收拾掉，需人工核对", Severity: report.AttentionCritical},
	{Kind: AttentionReleaseOrdersStuck, Name: "过期目标的挂单持续撤不下来", Severity: report.AttentionCritical},
	{Kind: AttentionOrdersInstrumentGone, Name: "标的已下架的订单需人工核对成交", Severity: report.AttentionCritical},
	{Kind: AttentionFillIngestFailed, Name: "成交没能记进账本，账户卡在同一笔", Severity: report.AttentionCritical},
	{Kind: AttentionClockSkew, Name: "本机时钟与交易所相差过大，请检查 NTP", Severity: report.AttentionCritical},
	{Kind: AttentionIsolatedPosition, Name: "交易所账户里有逐仓持仓，moox 只支持全仓单向", Severity: report.AttentionCritical},
	{Kind: AttentionBalanceSyncFailing, Name: "账户余额同步异常", Severity: report.AttentionCritical},
	{Kind: AttentionDelistDetected, Name: "发现标的即将下架", Severity: report.AttentionWarning},
	{Kind: AttentionDelistFailed, Name: "下架处理需人工处理", Severity: report.AttentionCritical},
	{Kind: AttentionRebalanceFailed, Name: "调仓运行失败", Severity: report.AttentionCritical},
	{Kind: AttentionPairUnbalanced, Name: "配对的两条腿没有配平", Severity: report.AttentionWarning},
	{Kind: AttentionRiskLimitBreached, Name: "组合触发风控上限", Severity: report.AttentionCritical},
	{Kind: AttentionRiskUnreadable, Name: "风控读不到数据", Severity: report.AttentionCritical},
}

// Attention 是 Trade 的关注项指标（moox_attention_active）。
var Attention = mustNewAttention()

func mustNewAttention() *report.Attention {
	attention, err := report.NewAttention(prometheus.DefaultRegisterer, attentionKinds)
	if err != nil {
		panic(err)
	}
	return attention
}

var urlPattern = regexp.MustCompile(`"?https?://[^\s"]+"?:?`)

// StableReason 去掉错误里的地址和时间戳：错误原文可能带签名参数，每次都不同，会让指标序列不断增长。
func StableReason(reason string) string {
	reason = urlPattern.ReplaceAllString(reason, "")
	if runes := []rune(reason); len(runes) > 96 {
		reason = string(runes[:96])
	}
	return reason
}

// 没有落库状态的关注项（目标被拒绝、反向下单、接口限流）在这里记下来，在保留窗口内持续上报。
var (
	notesMu sync.Mutex
	notes   = map[string]map[string]time.Time{}
)

// Note 记录一条关注项，detail 相同的只保留最近一次时间。
func Note(kind, detail string, at time.Time) {
	notesMu.Lock()
	defer notesMu.Unlock()
	if notes[kind] == nil {
		notes[kind] = map[string]time.Time{}
	}
	notes[kind][detail] = at
}

// Forget 删掉一条关注项：情况已经解除，不必等保留窗口过去。
func Forget(kind, detail string) {
	notesMu.Lock()
	defer notesMu.Unlock()
	delete(notes[kind], detail)
}

// NoteTargetRejection 记录一次被拒绝的目标。
func NoteTargetRejection(logicalAccountID, code string, at time.Time) {
	Note(AttentionTargetRejected, logicalAccountID+"："+code, at)
}

// Recent 返回窗口内的关注项，并清掉已过窗口的。
func Recent(kind string, now time.Time, window time.Duration) []string {
	notesMu.Lock()
	defer notesMu.Unlock()
	details := make([]string, 0, len(notes[kind]))
	for detail, at := range notes[kind] {
		if now.Sub(at) > window {
			delete(notes[kind], detail)
			continue
		}
		details = append(details, detail)
	}
	return details
}

// 下单结果未知按账户记时间，扫描时数 1 分钟内的笔数。
var (
	unknownMu      sync.Mutex
	unknownResults = map[string][]time.Time{}
)

// NoteUnknownResult 记录一笔结果未知的下单。
func NoteUnknownResult(account string, at time.Time) {
	unknownMu.Lock()
	defer unknownMu.Unlock()
	unknownResults[account] = append(unknownResults[account], at)
}

// UnknownResultsSince 返回每个账户在 since 之后结果未知的笔数，并清掉更早的记录。
func UnknownResultsSince(since time.Time) map[string]int {
	unknownMu.Lock()
	defer unknownMu.Unlock()
	counts := make(map[string]int, len(unknownResults))
	for account, times := range unknownResults {
		kept := times[:0]
		for _, at := range times {
			if at.After(since) {
				kept = append(kept, at)
			}
		}
		if len(kept) == 0 {
			delete(unknownResults, account)
			continue
		}
		unknownResults[account] = kept
		counts[account] = len(kept)
	}
	return counts
}
