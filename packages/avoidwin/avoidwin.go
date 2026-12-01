// Package avoidwin 是补采、补算避让正在运行的策略收线时刻的统一规则。
//
// 作业上只记要避让的策略频率（如 "1m,5m"），窗口由这里的规则算出：每个收线时刻前 5 秒到收线后 20 秒（频率 ≤1m）
// 或 60 秒（5m 及以上）。周期封顶 30 分钟、按 UTC 纪元对齐：各市场时区都是整小时偏移、开盘在整点或半点，
// 1m、5m 的收线在所有市场都对齐，1h、1d 等频率的收线都落在 30 分钟边界上（按 30 分钟避让偏保守但不会漏）。
package avoidwin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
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

// Window 是一个周期性的避让窗口：每个周期边界前 Before 到后 After。
type Window struct {
	Period time.Duration
	Before time.Duration
	After  time.Duration
}

// Spec 是一组避让频率与它们对应的窗口；零值表示不避让。
type Spec struct {
	freqs   []string
	windows []Window
}

type specKey struct{}

// ParseFrequency 解析策略频率（如 1m、5m、1h、1d、1w）。
func ParseFrequency(freq string) (time.Duration, error) {
	freq = strings.ToLower(strings.TrimSpace(freq))
	if len(freq) < 2 {
		return 0, fmt.Errorf("频率 %q 不合法", freq)
	}
	n, err := strconv.Atoi(freq[:len(freq)-1])
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("频率 %q 不合法", freq)
	}
	unit := map[byte]time.Duration{'m': time.Minute, 'h': time.Hour, 'd': 24 * time.Hour, 'w': 7 * 24 * time.Hour}[freq[len(freq)-1]]
	if unit == 0 {
		return 0, fmt.Errorf("频率 %q 不合法（单位只能是 m、h、d、w）", freq)
	}
	return time.Duration(n) * unit, nil
}

// FromFrequencies 按频率列表生成 Spec；空列表表示不避让。
func FromFrequencies(freqs []string) (Spec, error) {
	byPeriod := map[time.Duration]Window{}
	seen := map[string]bool{}
	var names []string
	for _, raw := range freqs {
		freq := strings.ToLower(strings.TrimSpace(raw))
		if freq == "" || seen[freq] {
			continue
		}
		d, err := ParseFrequency(freq)
		if err != nil {
			return Spec{}, err
		}
		seen[freq] = true
		names = append(names, freq)
		after := afterLong
		if d <= shortCutoff {
			after = afterShort
		}
		period := min(d, maxPeriod)
		if w, ok := byPeriod[period]; !ok || after > w.After {
			byPeriod[period] = Window{Period: period, Before: before, After: after}
		}
	}
	slices.SortFunc(names, func(a, b string) int {
		da, _ := ParseFrequency(a)
		db, _ := ParseFrequency(b)
		return int(da - db)
	})
	spec := Spec{freqs: names}
	for _, w := range byPeriod {
		spec.windows = append(spec.windows, w)
	}
	slices.SortFunc(spec.windows, func(a, b Window) int { return int(a.Period - b.Period) })
	return spec, nil
}

// Parse 解析作业上的 avoid 字段：逗号分隔的频率或 none。auto 与空串由调用方先处理，这里拒绝。
func Parse(value string) (Spec, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "":
		return Spec{}, errors.New("避让时刻（avoid）必填：填正在运行的策略频率（如 1m,5m），没有在运行的策略填 none")
	case Auto:
		return Spec{}, errors.New("avoid=auto 要先换算成具体频率")
	case None:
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
	until := now
	for moved := true; moved; {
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
	// 最近的边界：t 之后的下一个边界在 Before 之内，或 t 之前的上一个边界在 After 之内。
	prev := t.Truncate(w.Period)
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
		if instance.Bar == "" || instance.LastBarEnd.IsZero() || instance.LastBarEnd.Before(since) {
			continue
		}
		freqs = append(freqs, instance.Bar)
	}
	return FromFrequencies(freqs)
}

// BarOf 从实例的 resolved_json 取策略频率；取不到返回空串。
func BarOf(resolvedJSON string) string {
	var resolved struct {
		Bar string `json:"bar"`
	}
	if json.Unmarshal([]byte(resolvedJSON), &resolved) != nil {
		return ""
	}
	return strings.TrimSpace(resolved.Bar)
}
