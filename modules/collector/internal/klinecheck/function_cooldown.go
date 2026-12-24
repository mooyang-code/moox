package klinecheck

import (
	"context"
	"encoding/json"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"trpc.group/trpc-go/trpc-go/log"
)

// 补采函数遇行情源断连时整体暂停（冷却）。
//
// 2026-11-30 港股首次补历史时，东方财富对南京补采函数的请求约 0.1 秒就被断开；补齐分块失败后立即退回、补位，
// 170 块在半小时里各试满 5 次（约 2500 次请求），全部记失败、放行下游。东方财富拒绝时直接断连、不回 429，
// 继续打可能让封禁更久，而且南京出口还由 A 股、港股的实时采集共用。
//
// 做法：补齐与强制重拉的分块在同一个补采函数（空间|市场|地域）上连续 functionCooldownTrigger 次断连（条目结果是
// network_error 或 http_429）后，这个函数进入冷却：冷却未到期不再给补齐、强制重拉的分块名额（分块退回、不耗尝试次数）；
// 到期后名额临时按 1 计，只放一块探测。探测仍断连则冷却翻倍（最长 functionCooldownMax），其他任何结果都说明行情源通了，解除冷却；
// 冷却未到期时返回的结果（进入冷却前已在途的分块）不论成败都不改状态。
// 补缺口的分块不受影响：它能回落到备源（港股腾讯），失败一次就记失败、下一轮重新发现，量很小。
// 状态只在内存里，进程重启后清空，最多再撞 functionCooldownTrigger 块就重新进入冷却。

const (
	// functionCooldownTrigger 是连续多少块断连后进入冷却。
	functionCooldownTrigger = 3
	// functionCooldownInitial 是首次冷却时长，探测失败后翻倍，最长 functionCooldownMax。
	functionCooldownInitial = 10 * time.Minute
	functionCooldownMax     = 2 * time.Hour
)

type functionCooldown struct {
	// failures 是还没进入冷却时连续断连的块数。
	failures int
	// until 是冷却到期时刻，零值表示没在冷却；到期后到解除前处于探测阶段。
	until  time.Time
	period time.Duration
}

// functionGate 返回补齐、强制重拉的分块此刻在这个补采函数上的名额上限：冷却未到期时为 0（不放），
// 到期未解除时为 1（只放一块探测），否则原样返回 limit。cooling 为真表示受冷却影响，until 是到期时刻。
func (b *Backfiller) functionGate(key string, limit int) (gated int, cooling bool, until time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	state := b.functionCooldowns[key]
	if state == nil || state.until.IsZero() {
		return limit, false, time.Time{}
	}
	if b.now().Before(state.until) {
		return 0, true, state.until
	}
	return min(limit, 1), true, state.until
}

// noteFunctionOutcome 按补齐、强制重拉分块的执行结果更新补采函数的冷却状态；disconnected 表示条目结果是断连或 429。
func (b *Backfiller) noteFunctionOutcome(ctx context.Context, key string, disconnected bool) {
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	state := b.functionCooldowns[key]
	if state != nil && !state.until.IsZero() && now.Before(state.until) {
		// 冷却未到期时返回的结果都来自进入冷却前已在途的分块，成败都不改状态：只有到期后放进去的探测块说了算。
		// 2026-11-30 南京对东方财富时好时坏，在途分块的成功几毫秒后就把刚进入的冷却解除了。
		return
	}
	if !disconnected {
		if state != nil && !state.until.IsZero() {
			log.InfoContextf(ctx, "collector backfill function cooldown lifted key=%s: 行情源已恢复", key)
		}
		delete(b.functionCooldowns, key)
		return
	}
	if b.functionCooldowns == nil {
		b.functionCooldowns = map[string]*functionCooldown{}
	}
	if state == nil {
		state = &functionCooldown{}
		b.functionCooldowns[key] = state
	}
	switch {
	case state.until.IsZero():
		state.failures++
		if state.failures < functionCooldownTrigger {
			return
		}
		state.period = functionCooldownInitial
	default:
		// 探测仍断连。
		state.period = min(state.period*2, functionCooldownMax)
	}
	state.until = now.Add(state.period)
	log.WarnContextf(ctx, "collector backfill function cooling down key=%s period=%s until=%s: 行情源对补采函数连续断连，暂停补齐与强制重拉",
		key, state.period, state.until.Format(time.RFC3339))
}

// notePausedSeed 记下补齐因补采函数冷却而暂停、下次再试的时刻，供 SeedViews 拼进说明；until 为零值时清掉。
func (b *Backfiller) notePausedSeed(key string, until time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if until.IsZero() {
		delete(b.seedPausedUntil, key)
		return
	}
	if b.seedPausedUntil == nil {
		b.seedPausedUntil = map[string]time.Time{}
	}
	b.seedPausedUntil[key] = until
}

// seedPausedNote 返回补齐因补采函数冷却而暂停的说明；没有暂停或记录已过期太久时返回空串。
func (b *Backfiller) seedPausedNote(key string) string {
	b.mu.Lock()
	until, ok := b.seedPausedUntil[key]
	b.mu.Unlock()
	// 到期后探测块一分钟内就会被认领，再过一个冷却初始时长仍没有新的退回，说明已经恢复，不再显示。
	if !ok || b.now().After(until.Add(functionCooldownInitial)) {
		return ""
	}
	return "行情源对补采函数连续断连，补采暂停，" + until.In(noteZone).Format("15:04") + " 再试"
}

// noteZone 是说明里时刻的时区（运维按北京时间看）。
var noteZone = time.FixedZone("CST", 8*3600)

// resultDisconnected 判断补采函数的结果是不是行情源断连：分块只有一个条目，条目结果是 network_error 或 http_429。
// known 为假表示结果里没有条目（函数在取数前就失败等），说明不了行情源通不通，调用方不改冷却状态。
func resultDisconnected(result marketfetch.InvocationResult) (disconnected, known bool) {
	items := resultItems(result)
	if len(items) == 0 {
		return false, false
	}
	for _, item := range items {
		if item.Outcome != string(domain.ItemOutcomeNetworkError) && item.Outcome != string(domain.ItemOutcomeHTTP429) {
			return false, true
		}
	}
	return true, true
}

// resultItems 取出补采函数返回的逐条结果；取不出时为空。
func resultItems(result marketfetch.InvocationResult) []marketfetch.ItemResult {
	raw, err := json.Marshal(result.Result["data"])
	if err != nil {
		return nil
	}
	var data marketfetch.BatchCompleted
	if json.Unmarshal(raw, &data) != nil {
		return nil
	}
	return data.Items
}

// seedPreferredRegion 返回补齐优先用的地域（配置的 backfill_region），没有时为空。
func (b *Backfiller) seedPreferredRegion(spaceID, marketType string) string {
	if b.Seed.PreferredRegion == nil {
		return ""
	}
	return b.Seed.PreferredRegion(spaceID, marketType)
}

// preferRegion 把 preferred 挪到最前，其余保持原顺序；preferred 为空或不在其中时原样返回。
// 配了 backfill_region 的市场补齐先用它（不占定时函数那批出口），它冷却或名额满了才换到市场的其他地域。
func preferRegion(regions []string, preferred string) []string {
	if preferred == "" {
		return regions
	}
	for i, region := range regions {
		if region == preferred {
			ordered := append([]string{preferred}, regions[:i]...)
			return append(ordered, regions[i+1:]...)
		}
	}
	return regions
}
