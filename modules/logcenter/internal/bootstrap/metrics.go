package bootstrap

import (
	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
	"github.com/prometheus/client_golang/prometheus"
)

// 存储的指标（设计 6.7）：各分区大小与总大小、part 数、合并耗时、拒收状态。写入与查询的指标在 ingest、query 包里。
var (
	diskBytesDesc = prometheus.NewDesc("moox_logcenter_disk_bytes",
		"Total size of all log parts on disk.", nil, nil)
	partitionBytesDesc = prometheus.NewDesc("moox_logcenter_partition_bytes",
		"Size of the log parts in one UTC-day partition.", []string{"day"}, nil)
	partitionPartsDesc = prometheus.NewDesc("moox_logcenter_partition_parts",
		"Number of parts in one UTC-day partition.", []string{"day"}, nil)
	partitionRowsDesc = prometheus.NewDesc("moox_logcenter_partition_rows",
		"Number of log rows in one UTC-day partition.", []string{"day"}, nil)
	rejectingDesc = prometheus.NewDesc("moox_logcenter_rejecting",
		"1 while writes are rejected because today's partition alone exceeds the disk limit.", nil, nil)
	mergeFailuresDesc = prometheus.NewDesc("moox_logcenter_merge_failures_total",
		"Merges that failed and will be retried.", nil, nil)

	mergeSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "moox_logcenter_merge_duration_seconds",
		Help:    "Duration of part merges: kind=gen merges one generation, kind=full merges a past day into one part.",
		Buckets: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60},
	}, []string{"kind"})
)

// storageCollector 在每次采集时读取存储的当前状态。
type storageCollector struct{ store *storage.Storage }

func (c storageCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{diskBytesDesc, partitionBytesDesc, partitionPartsDesc, partitionRowsDesc, rejectingDesc, mergeFailuresDesc} {
		ch <- d
	}
}

func (c storageCollector) Collect(ch chan<- prometheus.Metric) {
	st := c.store.Stats()
	ch <- prometheus.MustNewConstMetric(diskBytesDesc, prometheus.GaugeValue, float64(st.Size))
	for _, p := range st.Partitions {
		ch <- prometheus.MustNewConstMetric(partitionBytesDesc, prometheus.GaugeValue, float64(p.Size), p.Day)
		ch <- prometheus.MustNewConstMetric(partitionPartsDesc, prometheus.GaugeValue, float64(p.Parts), p.Day)
		ch <- prometheus.MustNewConstMetric(partitionRowsDesc, prometheus.GaugeValue, float64(p.Rows), p.Day)
	}
	rejecting := 0.0
	if st.Rejecting {
		rejecting = 1
	}
	ch <- prometheus.MustNewConstMetric(rejectingDesc, prometheus.GaugeValue, rejecting)
	ch <- prometheus.MustNewConstMetric(mergeFailuresDesc, prometheus.CounterValue, float64(st.MergeErrors))
}

// observeMerge 是存储的 OnMerge 回调。
func observeMerge(info storage.MergeInfo) {
	kind := "gen"
	if info.Full {
		kind = "full"
	}
	mergeSeconds.WithLabelValues(kind).Observe(info.Duration.Seconds())
}

// registerMetrics 把存储的指标登记到 reg。
func registerMetrics(reg prometheus.Registerer, store *storage.Storage) error {
	for _, c := range []prometheus.Collector{storageCollector{store: store}, mergeSeconds} {
		if err := reg.Register(c); err != nil {
			return err
		}
	}
	return nil
}
