package metrics

import (
	"time"

	"github.com/mooyang-code/moox/packages/report"
	"github.com/prometheus/client_golang/prometheus"
)

var (
	ingestTotal        = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "moox_monitor_metrics_ingest_total", Help: "Metric snapshot ingestion outcomes; reason is set only for rejected snapshots."}, []string{"result", "reason"})
	samplesFiltered    = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "moox_monitor_metrics_samples_filtered_total", Help: "Samples dropped because their metric family is not in the health allow-list."}, []string{"service"})
	seriesDropped      = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "moox_monitor_metrics_series_dropped_total", Help: "New series dropped because the new-series limit was reached."}, []string{"service"})
	seriesLimitCurrent = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "moox_monitor_metrics_series_limit_current", Help: "Series created in the window, as seen by the last ingest."}, []string{"window"})
	seriesLimitMax     = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "moox_monitor_metrics_series_limit_max", Help: "Configured new-series limit of the window; absent when unlimited."}, []string{"window"})
	ingestLastSuccess  = prometheus.NewGauge(prometheus.GaugeOpts{Name: "moox_monitor_metrics_ingest_last_success_timestamp_seconds", Help: "Last successful metric snapshot ingestion."})
)

func init() {
	prometheus.MustRegister(ingestTotal, samplesFiltered, seriesDropped, seriesLimitCurrent, seriesLimitMax, ingestLastSuccess)
}

func recordIngest(moduleMetrics *report.ModuleMetrics, result, reason string) {
	now := time.Now().UTC()
	ingestTotal.WithLabelValues(result, reason).Inc()
	if moduleMetrics != nil {
		_ = moduleMetrics.ObserveRun("ingest", result, "monitor-metrics", now)
	}
	if result == "success" {
		ingestLastSuccess.Set(float64(now.Unix()))
	}
}

// RecordIngest 记录一份收下入库的快照。
func RecordIngest(moduleMetrics *report.ModuleMetrics) {
	recordIngest(moduleMetrics, "success", "")
}

// RecordIngestRejected 记录一份被拒收的快照（按原因计数）。
func RecordIngestRejected(moduleMetrics *report.ModuleMetrics, reason string) {
	recordIngest(moduleMetrics, "rejected", reason)
}

// RecordSamplesFiltered 记录按白名单被丢弃的样本数。生产者改了指标名而白名单没跟上时，靠它看出来。
func RecordSamplesFiltered(service string, count int) {
	if count > 0 {
		samplesFiltered.WithLabelValues(service).Add(float64(count))
	}
}

// publishSeriesLimit 把配置的限额写成 gauge；限额为 0（不限）的窗口不输出。
func publishSeriesLimit(limits SeriesLimits) {
	seriesLimitMax.Reset()
	if limits.MaxNewPerHour > 0 {
		seriesLimitMax.WithLabelValues("hour").Set(float64(limits.MaxNewPerHour))
	}
	if limits.MaxNewPerDay > 0 {
		seriesLimitMax.WithLabelValues("day").Set(float64(limits.MaxNewPerDay))
	}
}
