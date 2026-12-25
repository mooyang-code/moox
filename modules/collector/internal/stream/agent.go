package stream

import (
	"context"
	"sync"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"trpc.group/trpc-go/trpc-go/log"
)

const (
	heartbeatInterval       = 10 * time.Second
	reportInterval          = 5 * time.Second
	maxBufferedStats        = 2000
	maxBufferedFundingFixes = 1000
)

// LocalSink 接收分给本地执行端（定时拉取）的计划项。
type LocalSink interface {
	Apply(items []PlanItem)
}

// Agent 把运行时与 Collector 连起来：每 10 秒心跳，计划版本变化时拉取并应用，再在心跳里回报已应用的版本；
// 周期统计、疑似下架与资金费复核更正攒批上报。
type Agent struct {
	Client  *PlanClient
	Runtime *Runtime
	Local   LocalSink

	mu       sync.Mutex
	applied  PlanVersion
	latest   PlanVersion
	stats    []PeriodStat
	suspects []Suspect
	fixes    []marketfetch.FundingFix
	lastBeat time.Time
	wake     chan struct{}
}

// NewAgent 构造代理；运行时的统计与疑似下架回调应指向 Agent.Collect 与 Agent.Flag；
// 若 runtime 尚未设置资金费更正回调，自动将其接到 Agent.CollectFundingFix（覆盖纯 local 模式）。
func NewAgent(client *PlanClient, runtime *Runtime, local LocalSink) *Agent {
	agent := &Agent{Client: client, Runtime: runtime, Local: local, wake: make(chan struct{}, 1)}
	if runtime != nil && !runtime.hasFundingFixHandler() {
		runtime.SetFundingFixHandler(agent.CollectFundingFix)
	}
	return agent
}

// Collect 收集一期统计等待上报。
func (a *Agent) Collect(stat PeriodStat) {
	a.mu.Lock()
	if len(a.stats) < maxBufferedStats {
		a.stats = append(a.stats, stat)
	}
	a.mu.Unlock()
}

// CollectFundingFix 收集一条资金费复核更正等待攒批上报；超出上限时丢弃最旧记录并记告警日志。
// 不立即唤醒上报，让同一次 :55 复核发现的多条更正留在同一批里上报，便于 Collector 按根合并建作业。
func (a *Agent) CollectFundingFix(fix marketfetch.FundingFix) {
	a.mu.Lock()
	a.fixes = append(a.fixes, fix)
	if overflow := len(a.fixes) - maxBufferedFundingFixes; overflow > 0 {
		a.fixes = append([]marketfetch.FundingFix(nil), a.fixes[overflow:]...)
		log.Warnf("collector-stream funding fixes buffer exceeded %d, dropped %d oldest", maxBufferedFundingFixes, overflow)
	}
	a.mu.Unlock()
}

// Flag 收集一个疑似下架的标的并尽快上报（Collector 收到后立即同步标签）。
func (a *Agent) Flag(suspect Suspect) {
	a.mu.Lock()
	a.suspects = append(a.suspects, suspect)
	a.mu.Unlock()
	notify(a.wake)
}

// Synced 判断已应用 Collector 要求的最新计划版本（就绪检查用）。
func (a *Agent) Synced() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.lastBeat.IsZero() && a.applied == a.latest
}

// Applied 返回已应用的计划版本。
func (a *Agent) Applied() PlanVersion {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.applied
}

// Run 运行到 ctx 结束。心跳、定时上报、唤醒上报与退出前的上报各算一轮，各有一个链路号。
func (a *Agent) Run(ctx context.Context) {
	heartbeat := time.NewTicker(heartbeatInterval)
	report := time.NewTicker(reportInterval)
	defer heartbeat.Stop()
	defer report.Stop()
	a.beat(tracecontext.Start(ctx, ""))
	for {
		select {
		case <-ctx.Done():
			a.flush(tracecontext.Start(context.WithoutCancel(ctx), ""))
			return
		case <-heartbeat.C:
			a.beat(tracecontext.Start(ctx, ""))
		case <-report.C:
			a.flush(tracecontext.Start(ctx, ""))
		case <-a.wake:
			a.flush(tracecontext.Start(ctx, ""))
		}
	}
}

func (a *Agent) beat(ctx context.Context) {
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	latest, err := a.Client.Heartbeat(callCtx, a.Applied(), a.Runtime.Status())
	if err != nil {
		log.WarnContextf(ctx, "collector-stream heartbeat failed: %v", err)
		return
	}
	// 提交预留随心跳下发：配置变化不改计划版本，也要让已有的 Gate 用上新值。
	a.Runtime.SetCommitReserve(a.Client.CommitReserve())
	a.mu.Lock()
	a.latest, a.lastBeat = latest, time.Now()
	changed := latest != a.applied
	a.mu.Unlock()
	if !changed {
		return
	}
	pullCtx, cancelPull := context.WithTimeout(ctx, 10*time.Second)
	version, items, reserve, err := a.Client.Pull(pullCtx)
	cancelPull()
	if err != nil {
		log.WarnContextf(ctx, "collector-stream pull plan failed: %v", err)
		return
	}
	a.Runtime.SetCommitReserve(reserve)
	applyErr := a.Runtime.Apply(items)
	// 本地拉取的计划照常换新，不受推送市场起不来的影响。
	if a.Local != nil {
		a.Local.Apply(items)
	}
	if applyErr != nil {
		// 有市场起不来：不确认这个版本，下一次心跳重试。
		log.ErrorContextf(ctx, "collector-stream apply plan %d failed: %v", version.ID, applyErr)
		return
	}
	a.mu.Lock()
	a.applied = version
	a.mu.Unlock()
	log.InfoContextf(ctx, "collector-stream applied plan %d items=%d", version.ID, len(items))
	// 立即回报，Collector 看到确认才算下发完成。
	confirmCtx, cancelConfirm := context.WithTimeout(ctx, 5*time.Second)
	defer cancelConfirm()
	if latest, err := a.Client.Heartbeat(confirmCtx, version, a.Runtime.Status()); err == nil {
		a.mu.Lock()
		a.latest = latest
		a.mu.Unlock()
	}
}

func (a *Agent) flush(ctx context.Context) {
	var drained []marketfetch.FundingFix
	if a.Runtime != nil {
		drained = a.Runtime.DrainFundingFixes()
	}
	a.mu.Lock()
	stats, suspects, fixes := a.stats, a.suspects, a.fixes
	a.stats, a.suspects, a.fixes = nil, nil, nil
	a.mu.Unlock()
	if len(drained) > 0 {
		fixes = append(fixes, drained...)
		if overflow := len(fixes) - maxBufferedFundingFixes; overflow > 0 {
			fixes = append([]marketfetch.FundingFix(nil), fixes[overflow:]...)
			log.WarnContextf(ctx, "collector-stream funding fixes buffer exceeded %d, dropped %d oldest", maxBufferedFundingFixes, overflow)
		}
	}
	if len(stats) == 0 && len(suspects) == 0 && len(fixes) == 0 {
		return
	}
	callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := a.Client.Report(callCtx, stats, suspects, fixes); err != nil {
		log.WarnContextf(ctx, "collector-stream report failed: %v", err)
		a.mu.Lock()
		// 失败时放回，下次再报；统计与资金费更正有上限（超出丢弃最旧），疑似下架不丢。
		a.stats = append(stats[max(0, len(stats)+len(a.stats)-maxBufferedStats):], a.stats...)
		a.suspects = append(suspects, a.suspects...)
		if len(fixes) > 0 {
			combined := append(fixes, a.fixes...)
			if overflow := len(combined) - maxBufferedFundingFixes; overflow > 0 {
				combined = append([]marketfetch.FundingFix(nil), combined[overflow:]...)
				log.WarnContextf(ctx, "collector-stream funding fixes buffer exceeded %d, dropped %d oldest", maxBufferedFundingFixes, overflow)
			}
			a.fixes = combined
		}
		a.mu.Unlock()
	}
}
