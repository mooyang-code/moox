// Package verify 判断一次安装是否真的有数据：K 线入库、因子前进、策略在运行。只做判断，数据由调用方读取。
package verify

import (
	"fmt"
	"strings"
	"time"
)

// 检查结果。
const (
	Pass = "pass"
	Wait = "wait"
	Fail = "fail"
	Skip = "skip"
)

// 失败时的错误码，install.md 的处理表要逐项对应。
const (
	CodeCollectionNotStarted = "collection_not_started"
	CodeNoCollectionTasks    = "no_collection_tasks"
	CodeReadFailed           = "verify_read_failed"
	CodeKlineNotArrived      = "kline_not_arrived"
	CodeFactorNotAdvancing   = "factor_not_advancing"
	CodeStrategyNotRunning   = "strategy_not_running"
	CodeMonitorUnhealthy     = "monitor_unhealthy"
	CodeMonitorUnreadable    = "monitor_unreadable"
)

// maxMissingRatio 是允许的 K 线缺失比例：到截止时间就带缺口结算，缺口靠之后补采，要求零缺失可能永远走不完。
const maxMissingRatio = 0.05

// maxAlertsShown 是报错里最多列出的告警数，全部内容看 doctor alerts。
const maxAlertsShown = 5

// firstBarWait 是生效周期之后等第一根 K 线的时间：超过它 expected 仍是 0，说明这段时间本来就没有 K 线（休市）。
const firstBarWait = 3 * time.Minute

// Dataset 是一个启用任务的结果数据集。Registered 表示已进入采集计划，Frequency、EffectiveFrom 只在这时有值。
type Dataset struct {
	ID            string
	Registered    bool
	Frequency     string
	EffectiveFrom time.Time
	Expected      int
	Missing       int
}

// Factor 是一个启用的因子任务。Baseline 是本次验收开始时的最后一期，SourceEnabled 表示源数据集在采集。
// SourceSeeding 表示源数据集（按任务的频率）正在首次接入的历史补齐：补齐期间任务不计算（下游待生效），本来就不会前进。
type Factor struct {
	TaskID        string
	Frequency     string
	LastPeriod    int64
	Baseline      int64
	LastStatus    string
	SourceEnabled bool
	SourceSeeding bool
}

// Instance 是一个策略实例。
type Instance struct {
	ID        string
	Enabled   bool
	SessionID string
	// MissingFactorTasks 是停用实例引用的、已不存在的因子任务（删除实例没做完，或任务被另外删掉）。
	MissingFactorTasks []string
}

// Input 是一轮验收读到的数据。
type Input struct {
	Now      time.Time
	Datasets []Dataset
	// TasksDisabled 表示空间有采集任务但全部停用：还没有运行 setup start-space。
	TasksDisabled  bool
	HasPlan        bool
	NeedsStream    bool
	StreamOnline   bool
	PlanIssue      string
	FactorDeployed bool
	Factors        []Factor
	Instances      []Instance
	// CriticalAlerts 是这个空间和各组件、主机 critical 级别的问题，来源和 doctor alerts --space 相同。
	CriticalAlerts []string
	// MonitorError 是读不到 Monitor 的原因：Monitor 可能还在启动，不影响其他检查。
	MonitorError string
}

// Check 是一项检查的结果。
type Check struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Code   string `json:"code,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// Evaluate 判断这一轮的结果。这里只给 pass、wait、skip：等到超时才算失败，由 Finish 转换。
func Evaluate(in Input) []Check {
	kline := klines(in)
	return []Check{plan(in), kline, factors(in, kline.Status == Skip), strategies(in), monitor(in)}
}

// monitor 只看 critical：新装后要等首轮探测和新数据，所以先等，到时限还在才算失败。
func monitor(in Input) Check {
	check := Check{Name: "monitor", Code: CodeMonitorUnhealthy, Status: Wait}
	switch count := len(in.CriticalAlerts); {
	case in.MonitorError != "":
		check.Code, check.Detail = CodeMonitorUnreadable, "读不到 Monitor："+in.MonitorError
	case count == 0:
		return Check{Name: "monitor", Status: Pass}
	case count > maxAlertsShown:
		check.Detail = fmt.Sprintf("共 %d 项，前 %d 项：%s", count, maxAlertsShown, strings.Join(in.CriticalAlerts[:maxAlertsShown], "；"))
	default:
		check.Detail = strings.Join(in.CriticalAlerts, "；")
	}
	return check
}

func plan(in Input) Check {
	check := Check{Name: "plan", Code: CodeCollectionNotStarted}
	switch {
	case len(in.Datasets) == 0 && in.TasksDisabled:
		// 任务默认停用，全停用就是还没启动，不能算通过。
		check.Status, check.Detail = Fail, "这个空间的采集任务都停用了，先运行 setup start-space --space-id <空间>"
	case len(in.Datasets) == 0:
		// 没有任务就没有数据，空间写错或种子没写入时不能算通过。
		check.Status, check.Code, check.Detail = Fail, CodeNoCollectionTasks, "这个空间没有启用的 K 线任务"
	case !in.HasPlan:
		check.Status, check.Detail = Wait, "还没有采集计划"
		if in.PlanIssue != "" {
			check.Detail += "：" + in.PlanIssue
		}
	case in.NeedsStream && !in.StreamOnline:
		check.Status, check.Detail = Wait, "collector-stream 不在线"
	default:
		check.Status, check.Code = Pass, ""
	}
	return check
}

func klines(in Input) Check {
	check := Check{Name: "kline", Code: CodeKlineNotArrived}
	if len(in.Datasets) == 0 {
		check.Status, check.Code, check.Detail = Skip, "", "这个空间没有启用的 K 线任务"
		return check
	}
	expected, missing, settled := 0, 0, 0
	for _, dataset := range in.Datasets {
		if !dataset.Registered {
			check.Status, check.Detail = Wait, "数据集 "+dataset.ID+" 还没进入采集计划"
			return check
		}
		if dataset.Expected == 0 {
			if dataset.Frequency == "1m" && in.Now.Before(dataset.EffectiveFrom.Add(firstBarWait)) {
				check.Status, check.Detail = Wait, "数据集 "+dataset.ID+" 的第一根 K 线还没收盘"
				return check
			}
			// 休市，或刚生效、第一根还没收盘（只有 1m 等第一根：5m 等的话休市时装好也要白等，日线要等到次日）。
			continue
		}
		// 逐个数据集判断，小数据集全缺不能被大数据集稀释。
		if float64(dataset.Missing) > float64(dataset.Expected)*maxMissingRatio {
			check.Status, check.Detail = Wait, fmt.Sprintf("数据集 %s 缺失 %d/%d 根", dataset.ID, dataset.Missing, dataset.Expected)
			return check
		}
		expected += dataset.Expected
		missing += dataset.Missing
		settled++
	}
	if settled == 0 {
		check.Status, check.Code, check.Detail = Skip, "", "最近几根没有应有的 K 线（休市，或刚生效、第一根还没收盘），这次没有检查 K 线"
		return check
	}
	check.Status, check.Code, check.Detail = Pass, "", fmt.Sprintf("缺失 %d/%d 根", missing, expected)
	return check
}

// factors 判断因子任务。marketClosed 时 1m 任务本来就不前进，只看最近一期没有失败。
// 源数据集在补历史中的任务不计算，算通过并在说明里写明，补齐结束（或 history-seed skip 放行）后才开始前进。
func factors(in Input, marketClosed bool) Check {
	check := Check{Name: "factor", Code: CodeFactorNotAdvancing}
	if !in.FactorDeployed {
		check.Status, check.Code, check.Detail = Skip, "", "没有部署因子引擎"
		return check
	}
	checked := 0
	var seeding []string
	for _, factor := range in.Factors {
		if !factor.SourceEnabled {
			continue // 源数据集没在采集，这个任务本来就不会前进。
		}
		checked++
		if factor.SourceSeeding {
			seeding = append(seeding, factor.TaskID)
			continue
		}
		// degraded 算通过：预热期状态就是它。
		if factor.LastStatus == "failed" {
			check.Status, check.Detail = Wait, "因子任务 "+factor.TaskID+" 最近一期失败"
			return check
		}
		if factor.Frequency == "1m" && !marketClosed && factor.LastPeriod <= factor.Baseline {
			check.Status, check.Detail = Wait, "因子任务 "+factor.TaskID+" 还没有前进"
			return check
		}
	}
	if checked == 0 {
		check.Status, check.Code, check.Detail = Skip, "", "没有读在采集数据的因子任务"
		return check
	}
	check.Status, check.Code = Pass, ""
	if len(seeding) > 0 {
		check.Detail = "因子任务 " + strings.Join(seeding, "、") + " 补历史中，下游待生效（进度看 collector status，不想等用 collector history-seed skip 放行）"
	}
	return check
}

func strategies(in Input) Check {
	check := Check{Name: "strategy", Code: CodeStrategyNotRunning}
	enabled := 0
	var incomplete []string
	for _, instance := range in.Instances {
		if len(instance.MissingFactorTasks) > 0 {
			incomplete = append(incomplete, instance.ID)
		}
		if !instance.Enabled {
			continue
		}
		enabled++
		if instance.SessionID == "" {
			check.Status, check.Detail = Wait, "策略实例 "+instance.ID+" 还没有运行会话"
			return check
		}
	}
	// 只标注，不影响验收结果：这些实例已停用，删除实例即可清理。
	note := ""
	if len(incomplete) > 0 {
		note = "；策略实例 " + strings.Join(incomplete, "、") + " 引用的因子任务已不存在，用 strategy instance delete 删除实例即可清理"
	}
	if enabled == 0 {
		check.Status, check.Code, check.Detail = Skip, "", "没有启用的策略实例"+note
		return check
	}
	check.Status, check.Code, check.Detail = Pass, "", strings.TrimPrefix(note, "；")
	return check
}

// Settled 报告这一轮是否不用再等：已有失败项，或没有还在等的项。
func Settled(checks []Check) bool {
	waiting := false
	for _, check := range checks {
		if check.Status == Fail {
			return true
		}
		waiting = waiting || check.Status == Wait
	}
	return !waiting
}

// Finish 在超时后把还在等的项改成失败。
func Finish(checks []Check) []Check {
	out := make([]Check, len(checks))
	copy(out, checks)
	for i := range out {
		if out[i].Status == Wait {
			out[i].Status = Fail
		}
	}
	return out
}
