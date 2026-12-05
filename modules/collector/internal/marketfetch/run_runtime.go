package marketfetch

import (
	"fmt"
	"runtime"
	"strconv"
	"sync/atomic"
	"time"
)

// 函数进程自身的运行状态：整点取数变慢时要区分慢在行情源还是函数进程（冷启动、CPU 被占满导致调度迟滞）。
var (
	processStart  = time.Now()
	invocationSeq atomic.Int64
)

// schedProbe 在取数期间每 10 毫秒让出一次调度并记录实际唤醒比预期晚多少：函数 CPU 吃紧（128MB 规格份额很小）时，
// 握手、读响应都会被拖慢，最大迟滞会明显变大；正常时只有几毫秒。
type schedProbe struct {
	stop       chan struct{}
	done       chan struct{}
	maxLag     time.Duration
	goroutines int
}

func startSchedProbe() *schedProbe {
	probe := &schedProbe{stop: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(probe.done)
		const step = 10 * time.Millisecond
		next := time.Now().Add(step)
		timer := time.NewTimer(step)
		defer timer.Stop()
		for {
			select {
			case <-probe.stop:
				return
			case now := <-timer.C:
				if lag := now.Sub(next); lag > probe.maxLag {
					probe.maxLag = lag
				}
				if n := runtime.NumGoroutine(); n > probe.goroutines {
					probe.goroutines = n
				}
				next = now.Add(step)
				timer.Reset(step)
			}
		}
	}()
	return probe
}

// probeResult 是一次调度探测的结果：最大调度迟滞与最多的协程数。
type probeResult struct {
	maxLag     time.Duration
	goroutines int
}

// finish 停止探测并返回结果。
func (p *schedProbe) finish() probeResult {
	close(p.stop)
	<-p.done
	return probeResult{maxLag: p.maxLag, goroutines: p.goroutines}
}

// runtimeFields 是批次摘要里函数进程与触发的字段：定时事件迟到、从入口到开始取数的时间（含等待收盘后的取数时刻）、
// 最大调度迟滞，以及合成文本 runtime（进程已存活多久，冷启动时很小；第几次调用；最多的协程数）。CPU 数在冷启动记录里。
func runtimeFields(req Request, started time.Time, probe probeResult) map[string]string {
	fields := map[string]string{
		"sched_lag_max_ms": strconv.FormatInt(probe.maxLag.Milliseconds(), 10),
		"runtime": fmt.Sprintf("proc_age_ms=%d,invocation_seq=%d,goroutines_max=%d",
			started.Sub(processStart).Milliseconds(), invocationSeq.Load(), probe.goroutines),
	}
	if req.TimerLateMS != 0 {
		fields["timer_late_ms"] = strconv.Itoa(req.TimerLateMS)
	}
	if !req.EntryAt.IsZero() {
		fields["entry_to_start_ms"] = strconv.FormatInt(started.Sub(req.EntryAt).Milliseconds(), 10)
	}
	return fields
}
