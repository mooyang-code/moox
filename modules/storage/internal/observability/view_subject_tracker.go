package observability

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	// maxViewSeriesObservations 是每个进程跟踪的序列（View 里的标的加 series_tag）上限，免得格式错误或失控的 View 让跟踪表无限增长。
	// 每个 View 里一个标的只有一条序列；按全部 K 线 View 合计约 2 万个标的、留一倍余量估算为 4 万条。
	maxViewSeriesObservations      = 40000
	maxViewDatasetMetricLabelBytes = 256
	// ViewLaggingSubjectsReported caps the named lagging subjects per View;
	// the count metric still covers all of them.
	ViewLaggingSubjectsReported = 200
	// viewSubjectLagTolerance is how far past one bar a subject may trail its
	// View's latest bar before it counts as lagging: a generic tolerance that
	// does not depend on what the data is.
	viewSubjectLagTolerance = 5 * time.Minute
	// viewTrackingStartSlack 与 3 根 K 线一起，是“实时写入”的判定窗口：View 还没开始跟踪时，只有数据时间离现在不超过
	// 3 根 K 线加这段余量的写入才开始跟踪（日线次日早上才写，也在窗口内）。
	viewTrackingStartSlack = time.Hour
)

// ViewDatasetObservation identifies the data watermark observed after a View
// successfully applies rows. Storage records this generic contract; Monitor
// decides whether a given View represents a K-line business stream.
type ViewDatasetObservation struct {
	SpaceID   string
	DatasetID string
	SubjectID string
	Frequency string
	SeriesTag string
	DataTime  time.Time
}

// ErrViewSeriesLimit 表示跟踪的序列已达上限，新序列不再跟踪。
var ErrViewSeriesLimit = errors.New("storage view series observation limit exceeded")

type viewSubjectScope struct {
	spaceID, datasetID, freq string
}

type viewSubjectState struct {
	bar time.Duration
	// trackedSince 是本进程里这个 View 第一根实时写入的时刻（见 observe）。View 前进到它之后，
	// 还没出现的标的才算没有数据；在那之前，没出现的标的可能只是重启后还没写过。
	trackedSince int64
	latest       int64
	// series 记录每条序列（标的加 series_tag）最新输出的一根。同一标的可能有
	// 多条序列，其中一条落后不能被另一条最新的掩盖。
	series map[viewSeries]int64
	// subjects counts the series of each distinct subject.
	subjects map[string]int
}

type viewSeries struct {
	subjectID, seriesTag string
}

// viewSubjectTracker keeps each View series' latest output bar in memory and
// reports a per-View summary when metrics are gathered: the View's latest bar,
// how many subjects it tracks, how many trail that bar, and the most lagging
// ones by name. A subject trails when any of its series trails, and is named
// with its oldest series' bar, so Monitor keeps judging by subject while a
// market that falls behind still shows. Updating it on the write path is a map
// write, not a metric series.
type viewSubjectTracker struct {
	mu       sync.Mutex
	scopes   map[viewSubjectScope]*viewSubjectState
	observed int
	// limit 是跟踪的序列上限，默认 maxViewSeriesObservations；测试可以调小。
	limit int
	// limitReported 表示这次超限已经返回过 ErrViewSeriesLimit：之后新序列静默丢弃，
	// 调用方不会每次写入、每条序列都打一条日志；retain 释放额度回到上限以下后重新计。
	limitReported bool
	// now 是墙钟，测试可以替换。
	now func() time.Time

	latestDesc         *prometheus.Desc
	trackedSinceDesc   *prometheus.Desc
	subjectsDesc       *prometheus.Desc
	laggingDesc        *prometheus.Desc
	laggingSubjectDesc *prometheus.Desc
}

func newViewSubjectTracker() *viewSubjectTracker {
	labels := []string{"space_id", "dataset_id", "freq"}
	return &viewSubjectTracker{
		scopes: make(map[viewSubjectScope]*viewSubjectState),
		limit:  maxViewSeriesObservations,
		now:    time.Now,
		latestDesc: prometheus.NewDesc("moox_storage_view_output_latest_data_time_seconds",
			"Latest output bar committed to an active View by any subject.", labels, nil),
		trackedSinceDesc: prometheus.NewDesc("moox_storage_view_output_tracked_since_data_time_seconds",
			"The View's latest output bar when this process started tracking its subjects.", labels, nil),
		subjectsDesc: prometheus.NewDesc("moox_storage_view_output_subjects",
			"Subjects with committed output in an active View since the process started.", labels, nil),
		laggingDesc: prometheus.NewDesc("moox_storage_view_output_lagging_subjects",
			"Subjects whose latest output trails the View's latest bar by more than one bar plus the lag tolerance.", labels, nil),
		laggingSubjectDesc: prometheus.NewDesc("moox_storage_view_output_lagging_subject_data_time_seconds",
			"Latest output bar of the most lagging subjects of a View.", append(labels, "subject_id"), nil),
	}
}

func (t *viewSubjectTracker) observe(observation ViewDatasetObservation) error {
	scope, subjectID, bar, err := canonicalViewSubject(observation)
	if err != nil {
		return err
	}
	dataTime := observation.DataTime.UTC().Unix()
	t.mu.Lock()
	defer t.mu.Unlock()
	state := t.scopes[scope]
	if state == nil {
		// View 只从实时写入开始跟踪：重启后先到的补历史、补采是几天、几个月前的旧行，用它们开始跟踪，
		// 跟踪起点就落在过去，下一批旧行一写就算“View 已前进”，重启前写好、重启后还没再写的标的全被当成没有数据
		// （12-02 美股补历史中途重启，67 个标的误报到开盘）。旧行不丢数据，只是不进这张跟踪表。
		if dataTime < t.now().Add(-3*bar-viewTrackingStartSlack).Unix() {
			return nil
		}
		state = &viewSubjectState{bar: bar, trackedSince: dataTime, series: make(map[viewSeries]int64), subjects: make(map[string]int)}
		t.scopes[scope] = state
	}
	key := viewSeries{subjectID: subjectID, seriesTag: strings.TrimSpace(observation.SeriesTag)}
	previous, known := state.series[key]
	if !known {
		if t.observed >= t.limit {
			if t.limitReported {
				return nil
			}
			t.limitReported = true
			return fmt.Errorf("%w: 已跟踪 %d 条序列，之后的新序列不再跟踪（不再逐条报告）", ErrViewSeriesLimit, t.limit)
		}
		t.observed++
		state.subjects[subjectID]++
	}
	if !known || dataTime > previous {
		state.series[key] = dataTime
	}
	if dataTime > state.latest {
		state.latest = dataTime
	}
	return nil
}

// retain removes the tracked scopes of Views that are not in active and
// releases their subject budget.
func (t *viewSubjectTracker) retain(active map[ViewKey]struct{}) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for scope, state := range t.scopes {
		if _, keep := active[ViewKey{SpaceID: scope.spaceID, DatasetID: scope.datasetID}]; keep {
			continue
		}
		t.observed -= len(state.series)
		delete(t.scopes, scope)
	}
	if t.observed < t.limit {
		t.limitReported = false
	}
}

func (t *viewSubjectTracker) Describe(ch chan<- *prometheus.Desc) {
	ch <- t.latestDesc
	ch <- t.trackedSinceDesc
	ch <- t.subjectsDesc
	ch <- t.laggingDesc
	ch <- t.laggingSubjectDesc
}

func (t *viewSubjectTracker) Collect(ch chan<- prometheus.Metric) {
	type lagging struct {
		subjectID string
		dataTime  int64
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for scope, state := range t.scopes {
		labels := []string{scope.spaceID, scope.datasetID, scope.freq}
		cutoff := state.latest - int64((state.bar+viewSubjectLagTolerance)/time.Second)
		// A subject trails when any of its series trails; it is named with the oldest bar among them.
		oldest := make(map[string]int64)
		for key, dataTime := range state.series {
			if dataTime >= cutoff {
				continue
			}
			if previous, ok := oldest[key.subjectID]; !ok || dataTime < previous {
				oldest[key.subjectID] = dataTime
			}
		}
		behind := make([]lagging, 0, len(oldest))
		for subjectID, dataTime := range oldest {
			behind = append(behind, lagging{subjectID: subjectID, dataTime: dataTime})
		}
		ch <- prometheus.MustNewConstMetric(t.latestDesc, prometheus.GaugeValue, float64(state.latest), labels...)
		ch <- prometheus.MustNewConstMetric(t.trackedSinceDesc, prometheus.GaugeValue, float64(state.trackedSince), labels...)
		ch <- prometheus.MustNewConstMetric(t.subjectsDesc, prometheus.GaugeValue, float64(len(state.subjects)), labels...)
		ch <- prometheus.MustNewConstMetric(t.laggingDesc, prometheus.GaugeValue, float64(len(behind)), labels...)
		sort.Slice(behind, func(i, j int) bool {
			if behind[i].dataTime != behind[j].dataTime {
				return behind[i].dataTime < behind[j].dataTime
			}
			return behind[i].subjectID < behind[j].subjectID
		})
		if len(behind) > ViewLaggingSubjectsReported {
			behind = behind[:ViewLaggingSubjectsReported]
		}
		for _, item := range behind {
			ch <- prometheus.MustNewConstMetric(t.laggingSubjectDesc, prometheus.GaugeValue, float64(item.dataTime), append(labels, item.subjectID)...)
		}
	}
}

func canonicalViewSubject(observation ViewDatasetObservation) (viewSubjectScope, string, time.Duration, error) {
	scope := viewSubjectScope{
		spaceID:   strings.TrimSpace(observation.SpaceID),
		datasetID: strings.TrimSpace(observation.DatasetID), freq: strings.TrimSpace(observation.Frequency),
	}
	subjectID := strings.TrimSpace(observation.SubjectID)
	for _, value := range []string{scope.spaceID, scope.datasetID, scope.freq, subjectID} {
		if value == "" {
			return viewSubjectScope{}, "", 0, fmt.Errorf("storage view dataset observation requires space_id, dataset_id, subject_id, and freq")
		}
		if len(value) > maxViewDatasetMetricLabelBytes {
			return viewSubjectScope{}, "", 0, fmt.Errorf("storage view dataset observation label exceeds %d bytes", maxViewDatasetMetricLabelBytes)
		}
	}
	bar, err := parseDatasetFrequency(scope.freq)
	if err != nil {
		return viewSubjectScope{}, "", 0, fmt.Errorf("storage view dataset observation freq %q is invalid", scope.freq)
	}
	if observation.DataTime.IsZero() {
		return viewSubjectScope{}, "", 0, fmt.Errorf("storage view dataset observation data_time is required")
	}
	return scope, subjectID, bar, nil
}
