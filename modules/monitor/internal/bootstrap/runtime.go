package bootstrap

import (
	"context"
	"errors"
	"github.com/mooyang-code/moox/packages/lifecycle"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/checks"
	"github.com/mooyang-code/moox/modules/monitor/internal/hostmetrics"
	monmetrics "github.com/mooyang-code/moox/modules/monitor/internal/metrics"
	"github.com/mooyang-code/moox/modules/monitor/internal/storagegateway"
	"github.com/mooyang-code/moox/modules/monitor/internal/store"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/mooyang-code/moox/packages/report"
)

// Runtime owns monitor's process-scoped resources and shutdown ordering.
type Runtime struct {
	Gateway        *gatewayclient.Client
	StorageGateway *storagegateway.Client
	StartedAt      time.Time
	cancel         context.CancelFunc
	workers        sync.WaitGroup
	closeOnce      sync.Once
	closeErr       error
	Store          *store.Store
	Repositories   *store.Repositories
	MetricStores   *monmetrics.Stores
	HostSamples    *hostmetrics.SampleStore
	// checkRoundAt 是检查定时器最近一次完整成功一轮的时刻（Unix 纳秒，0 表示还没有成功过），见 checkRound。
	checkRoundAt atomic.Int64
	// businessEvaluation 为 true 表示有业务评估在跑；businessEvaluatedAt 是它最近一次成功结束的时刻（Unix 纳秒，0 表示还没有成功过）。
	businessEvaluation  bool
	businessEvaluatedAt atomic.Int64
	// readiness 是 Monitor 自己 /readyz 用的就绪判断（健康检查注册时设置），随指标上报带给 Monitor。
	readiness func(context.Context) (bool, string)
	// life 是 Monitor 的生命周期控制器（在健康检查注册时创建，创建之前为空）：暂停时告警静默，只记录、不推送。
	life atomic.Pointer[lifecycle.Controller]
	// mutes 记录进入静默的时间，静默结束时据此补发汇总。
	mutes checks.MuteTracker

	MetricsReporterReady     atomic.Bool
	observabilityWriteError  atomic.Value
	writeStateSequence       atomic.Int64
	observabilityWriteFailed atomic.Int64
	observabilityWriteOK     atomic.Int64
	hostWriteError           atomic.Value
	hostWriteFailed          atomic.Int64
	hostWriteOK              atomic.Int64
	metricsReporterError     atomic.Value
	ModuleMetrics            *report.ModuleMetrics
}

// recordObservabilityWriteFailure 记录服务指标写入失败；reason 指明失败的环节。
func (r *Runtime) recordObservabilityWriteFailure(reason string, err error) {
	if r == nil || err == nil {
		return
	}
	sequence := r.writeStateSequence.Add(1)
	r.observabilityWriteError.Store(failureReason(reason, err))
	storeWriteStateSequence(&r.observabilityWriteFailed, sequence)
}

func (r *Runtime) recordObservabilityWriteSuccess() {
	if r == nil {
		return
	}
	storeWriteStateSequence(&r.observabilityWriteOK, r.writeStateSequence.Add(1))
}

func (r *Runtime) recordHostWriteFailure(err error) {
	if r == nil || err == nil {
		return
	}
	sequence := r.writeStateSequence.Add(1)
	r.hostWriteError.Store(failureReason(reasonHostMetrics, err))
	storeWriteStateSequence(&r.hostWriteFailed, sequence)
}

func (r *Runtime) recordHostWriteSuccess() {
	if r == nil {
		return
	}
	storeWriteStateSequence(&r.hostWriteOK, r.writeStateSequence.Add(1))
}

func storeWriteStateSequence(target *atomic.Int64, sequence int64) {
	for {
		current := target.Load()
		if current >= sequence || target.CompareAndSwap(current, sequence) {
			return
		}
	}
}

func (r *Runtime) observabilityWriteReady(now time.Time) (bool, string) {
	if r == nil {
		return false, "observability runtime is unavailable"
	}
	if ready, reason := writeStateReady(r.observabilityWriteFailed.Load(), r.observabilityWriteOK.Load(), &r.observabilityWriteError); !ready {
		return false, reason
	}
	return writeStateReady(r.hostWriteFailed.Load(), r.hostWriteOK.Load(), &r.hostWriteError)
}

func writeStateReady(failedSequence, succeededSequence int64, messageValue *atomic.Value) (bool, string) {
	if failedSequence == 0 || succeededSequence > failedSequence {
		return true, ""
	}
	message, _ := messageValue.Load().(string)
	return false, message
}

func (r *Runtime) setMetricsReporterState(ready bool, err error) {
	if r == nil {
		return
	}
	r.MetricsReporterReady.Store(ready)
	message := ""
	if err != nil {
		message = failureReason(reasonReport, err)
	}
	r.metricsReporterError.Store(message)
}

// startupFreeze 是 Monitor 启动后冻结主机类与业务检查的时长。库里各上报方的最后上报时间都是停机前的旧值，
// 停机稍久一点，一启动就会把所有主机判成失联、所有组件判成停止上报；要等它们重新报过（服务指标每 30 秒、
// 主机快照每分钟一次）再判定。3 分钟够每个上报方报上几轮，也与主机失联的判定时长相同。
const startupFreeze = 3 * time.Minute

// startupFrozen 报告 now 是否还在启动冻结期内。
func (r *Runtime) startupFrozen(now time.Time) bool {
	return r != nil && now.Sub(r.StartedAt) < startupFreeze
}

func (r *Runtime) metricsReporterErrorMessage() string {
	if r == nil {
		return ""
	}
	message, _ := r.metricsReporterError.Load().(string)
	return message
}

func (r *Runtime) Close() error {
	if r == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		if r.cancel != nil {
			r.cancel()
		}
		r.workers.Wait()
		if r.Gateway != nil {
			r.closeErr = r.Gateway.Close()
		}
		if r.Store != nil {
			r.closeErr = errors.Join(r.closeErr, r.Store.Close())
		}
	})
	return r.closeErr
}

func (r *Runtime) Go(fn func()) {
	if r == nil || fn == nil {
		return
	}
	r.workers.Add(1)
	go func() {
		defer r.workers.Done()
		fn()
	}()
}
