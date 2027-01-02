// Package avoidwindow 是补采、补算避让正在运行的策略收线时刻的统一规则。
//
// 作业上只记要避让的策略频率（如 "1m,5m,1h@15m"），窗口由这里的规则算出：每个收线时刻前 5 秒到收线后 20 秒（频率 ≤1m）
// 或 60 秒（5m 及以上）。不带偏移的频率周期封顶 30 分钟、按 UTC 纪元对齐：各市场时区都是整小时偏移、开盘在整点或半点，
// 1m、5m 的收线在所有市场都对齐，1h、1d 等频率的收线都落在 30 分钟边界上（按 30 分钟避让偏保守但不会漏）。
// 偏移周期（如 1h@15m、1h@7m、3h@45m）保留原始基础周期与偏移，不封顶 30 分钟，按偏移后的真实收线时刻避让。
package avoidwindow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mooyang-code/moox/packages/frequency"
)

// None 表示没有正在运行的策略、不用避让（全速执行）。
const None = "none"

// Auto 表示由执行方现查正在运行的策略再算（首次接入的补历史用它：初始化时没有策略就全速补齐）。
const Auto = "auto"

const (
	maxPeriod   = 30 * time.Minute
	before      = 5 * time.Second
	afterShort  = 20 * time.Second
	afterLong   = 60 * time.Second
	shortCutoff = time.Minute
)

// Window 是一个周期性的避让窗口：每个偏移周期边界（Offset + k*Period）前 Before 到后 After。
type Window struct {
	Period time.Duration
	Offset time.Duration
	Before time.Duration
	After  time.Duration
}

// Spec 是一组避让频率与它们对应的窗口；零值表示不避让。
type Spec struct {
	freqs   []string
	windows []Window
}

type specKey struct{}

func parseBar(raw string) (frequency.Bar, time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	parsed, err := frequency.ParseBar(trimmed)
	if err != nil {
		return frequency.Bar{}, 0, fmt.Errorf("频率 %q 不合法：%w", trimmed, err)
	}
	duration := parsed.Base.Duration()
	if duration <= 0 {
		return frequency.Bar{}, 0, fmt.Errorf("频率 %q 不支持避让（月线无固定周期）", trimmed)
	}
	return parsed, duration, nil
}

// ParseFrequency 解析策略频率（如 30s、1m、5m、1h、1h@15m、1d、1w），复用 packages/frequency.ParseBar：
// 返回基础周期时长；不做全局小写转换（区分 1m 与 1M），拒绝月线（1M、1mo 等 Duration()==0）与非法周期/偏移。
func ParseFrequency(freq string) (time.Duration, error) {
	_, duration, err := parseBar(freq)
	return duration, err
}

// FromFrequencies 按频率列表生成 Spec；空列表表示不避让。
func FromFrequencies(freqs []string) (Spec, error) {
	type windowKey struct {
		period time.Duration
		offset time.Duration
	}
	byKey := map[windowKey]Window{}
	parsedByName := map[string]frequency.Bar{}
	var names []string
	for _, raw := range freqs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		bar, d, err := parseBar(trimmed)
		if err != nil {
			return Spec{}, err
		}
		name := bar.String()
		if _, exists := parsedByName[name]; exists {
			continue
		}
		parsedByName[name] = bar
		names = append(names, name)
		after := afterLong
		if d <= shortCutoff {
			after = afterShort
		}
		period, offset := min(d, maxPeriod), time.Duration(0)
		if bar.Offset > 0 {
			// 带偏移的频率保留基础周期与偏移，不封顶 30 分钟，也不用 gcd 折算，避免互质偏移退化为 1m 导致 Blocked 死循环。
			period, offset = d, bar.Offset
		}
		key := windowKey{period: period, offset: offset}
		if w, ok := byKey[key]; !ok || after > w.After {
			byKey[key] = Window{Period: period, Offset: offset, Before: before, After: after}
		}
	}
	slices.SortFunc(names, func(a, b string) int {
		ba, bb := parsedByName[a], parsedByName[b]
		return cmp.Or(
			cmp.Compare(ba.Base.Duration(), bb.Base.Duration()),
			cmp.Compare(ba.Offset, bb.Offset),
			cmp.Compare(a, b),
		)
	})
	spec := Spec{freqs: names}
	for _, w := range byKey {
		spec.windows = append(spec.windows, w)
	}
	slices.SortFunc(spec.windows, func(a, b Window) int {
		return cmp.Or(cmp.Compare(a.Period, b.Period), cmp.Compare(a.Offset, b.Offset))
	})
	return spec, nil
}

// Parse 解析作业上的 avoid 字段：逗号分隔的频率或 none。auto 与空串由调用方先处理，这里拒绝。
func Parse(value string) (Spec, error) {
	value = strings.TrimSpace(value)
	switch {
	case value == "":
		return Spec{}, errors.New("避让时刻（avoid）必填：填正在运行的策略频率（如 1m,5m），没有在运行的策略填 none")
	case strings.EqualFold(value, Auto):
		return Spec{}, errors.New("avoid=auto 要先换算成具体频率")
	case strings.EqualFold(value, None):
		return Spec{}, nil
	}
	return FromFrequencies(strings.Split(value, ","))
}

// String 返回规范写法：频率从小到大逗号分隔，不避让为 none。
func (s Spec) String() string {
	if len(s.freqs) == 0 {
		return None
	}
	return strings.Join(s.freqs, ",")
}

// Empty 报告是否不避让。
func (s Spec) Empty() bool { return len(s.windows) == 0 }

// Blocked 报告 now 是否在某个避让窗口内；在的话返回最早能继续的时刻（所有重叠窗口都结束之后）。
func (s Spec) Blocked(now time.Time) (bool, time.Time) {
	const maxAdvance = 24 * time.Hour
	until := now
	for moved := true; moved && until.Sub(now) < maxAdvance; {
		moved = false
		for _, w := range s.windows {
			if end, in := w.blocked(until); in && end.After(until) {
				until, moved = end, true
			}
		}
	}
	return until.After(now), until
}

func (w Window) blocked(t time.Time) (time.Time, bool) {
	if w.Period <= 0 {
		return time.Time{}, false
	}
	// 最近的边界：按数学向下取整求 Offset + floor((t - Offset) / Period) * Period；
	// t 之前的上一个边界在 After 之内，或 t 之后的下一个边界在 Before 之内。
	prev := frequency.FloorEpoch(t, w.Period, w.Offset)
	if t.Sub(prev) < w.After {
		return prev.Add(w.After), true
	}
	next := prev.Add(w.Period)
	if next.Sub(t) <= w.Before {
		return next.Add(w.After), true
	}
	return time.Time{}, false
}

// Wait 在避让窗口内时等到窗口结束；不在窗口内立即返回。
func (s Spec) Wait(ctx context.Context) error {
	for {
		blocked, until := s.Blocked(time.Now())
		if !blocked {
			return nil
		}
		timer := time.NewTimer(time.Until(until))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// WithSpec 把 Spec 放进 ctx：沿途的写入点（因子结果分批写入）据此等待；不避让时原样返回。
func WithSpec(ctx context.Context, s Spec) context.Context {
	if s.Empty() {
		return ctx
	}
	return context.WithValue(ctx, specKey{}, s)
}

// Without 去掉 ctx 里的 Spec（持有会挡住实时计算的锁时不能再等）。
func Without(ctx context.Context) context.Context {
	if _, ok := ctx.Value(specKey{}).(Spec); !ok {
		return ctx
	}
	return context.WithValue(ctx, specKey{}, Spec{})
}

// WaitContext 按 ctx 里的 Spec 等待；没有 Spec 立即返回。
func WaitContext(ctx context.Context) error {
	s, ok := ctx.Value(specKey{}).(Spec)
	if !ok || s.Empty() {
		return nil
	}
	return s.Wait(ctx)
}

// RunningSince 是“正在运行的策略”的判定：已启用、且最近一期目标的收线不早于这个时刻。
// 4 天盖住周末与长假前后（股票策略收盘后、周末也算在运行，开盘第一根就要避让）；新建实例在等上游补历史、一期都没出过时不算，
// 系统初始化时因此全速补齐。
func RunningSince(now time.Time) time.Time { return now.Add(-4 * 24 * time.Hour) }

// Instance 是判定“正在运行”所需的实例事实：频率与最近一期目标的收线时刻（零值表示还没出过目标）。
type Instance struct {
	ID         string
	Bar        string
	LastBarEnd time.Time
}

// RunningSpec 从已启用实例里挑出正在运行的（见 RunningSince），按它们的频率生成 Spec；没有就是不避让。
func RunningSpec(instances []Instance, now time.Time) (Spec, error) {
	since := RunningSince(now)
	var freqs []string
	for _, instance := range instances {
		bar := strings.TrimSpace(instance.Bar)
		if bar == "" || instance.LastBarEnd.IsZero() || instance.LastBarEnd.Before(since) {
			continue
		}
		freqs = append(freqs, bar)
	}
	return FromFrequencies(freqs)
}
