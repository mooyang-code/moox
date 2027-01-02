package pebble

import (
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	cpebble "github.com/cockroachdb/pebble"
	"github.com/mooyang-code/moox/modules/storage/internal/storeerr"
	pb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
)

// seriesSourcePrefix 持久化记录开启了数据源锁定（lock_series_source）的数据集上每个（数据集，序列标签）绑定的首个 source_id。
// 键布局：__series_source/{hex(空间)}/{hex(数据集)}/{hex(序列标签)} -> source_id。
const seriesSourcePrefix = "__series_source/"

func seriesSourceDatasetPrefix(spaceID, datasetID string) string {
	return seriesSourcePrefix + datasetScope(spaceID, datasetID)
}

func seriesSourceKey(spaceID, datasetID, seriesTag string) []byte {
	return []byte(seriesSourceDatasetPrefix(spaceID, datasetID) + hex.EncodeToString([]byte(seriesTag)))
}

// SeriesSourceConflictError 表示同一（数据集，序列标签）收到与已持久化锁定的 source_id 不一致的跨源混写请求。
type SeriesSourceConflictError struct {
	DatasetID    string
	SeriesTag    string
	LockedSource string
	GotSource    string
}

func (e SeriesSourceConflictError) Error() string {
	tag := strings.TrimSpace(e.SeriesTag)
	if tag == "" {
		tag = "default"
	}
	return fmt.Sprintf("数据集 %s（序列 %s）已锁定数据源 %q，拒绝混写另一数据源 %q；若需切换数据源，请新建独立数据集或清空重建该数据集",
		e.DatasetID, tag, e.LockedSource, e.GotSource)
}

func (SeriesSourceConflictError) StoreErrorKind() storeerr.Kind { return storeerr.Conflict }

// extractSeriesSources 从待写入的规整行中提取每个 series_tag 对应的 source_id，并在同批次内校验同一序列不得混杂多个数据源。
func extractSeriesSources(datasetID string, rows []*pb.Row) (map[string]string, error) {
	var sources map[string]string
	for _, row := range rows {
		ts := row.GetKey().GetTimeSeries()
		if ts == nil {
			continue
		}
		var sourceID string
		for _, field := range row.GetFields() {
			if field.GetFieldId() == "source_id" {
				sourceID = strings.TrimSpace(field.GetValue().GetStringValue())
				break
			}
		}
		if sourceID == "" {
			return nil, invalidf("数据集 %s 已开启数据源锁定，写入时序行必须携带非空 source_id", datasetID)
		}
		seriesTag := ts.GetSeriesTag()
		if sources == nil {
			sources = make(map[string]string)
		}
		if prev, exists := sources[seriesTag]; exists && prev != sourceID {
			return nil, SeriesSourceConflictError{
				DatasetID:    datasetID,
				SeriesTag:    seriesTag,
				LockedSource: prev,
				GotSource:    sourceID,
			}
		}
		sources[seriesTag] = sourceID
	}
	return sources, nil
}

// checkSeriesSourceLocks 只读校验待写入各 series_tag 的 source_id 是否与已落盘锁一致。
func (s *Store) checkSeriesSourceLocks(spaceID, datasetID string, sources map[string]string) error {
	for _, seriesTag := range sortedSourceTags(sources) {
		want := sources[seriesTag]
		raw, closer, err := s.db.Get(seriesSourceKey(spaceID, datasetID, seriesTag))
		if errors.Is(err, cpebble.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		locked := string(raw)
		if closeErr := closer.Close(); closeErr != nil {
			return closeErr
		}
		if locked != want {
			return SeriesSourceConflictError{
				DatasetID:    datasetID,
				SeriesTag:    seriesTag,
				LockedSource: locked,
				GotSource:    want,
			}
		}
	}
	return nil
}

// stageSeriesSourceLocksLocked 在持有 changeMu 时核对各 series_tag 的已锁定数据源，并对首次写入的序列在同一个 Pebble batch 内原子落盘锁定。
func (s *Store) stageSeriesSourceLocksLocked(batch *cpebble.Batch, spaceID, datasetID string, sources map[string]string) error {
	for _, seriesTag := range sortedSourceTags(sources) {
		want := sources[seriesTag]
		key := seriesSourceKey(spaceID, datasetID, seriesTag)
		raw, closer, err := s.db.Get(key)
		if errors.Is(err, cpebble.ErrNotFound) {
			if err := batch.Set(key, []byte(want), s.writeOptions); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		locked := string(raw)
		if closeErr := closer.Close(); closeErr != nil {
			return closeErr
		}
		if locked != want {
			return SeriesSourceConflictError{
				DatasetID:    datasetID,
				SeriesTag:    seriesTag,
				LockedSource: locked,
				GotSource:    want,
			}
		}
	}
	return nil
}

func sortedSourceTags(sources map[string]string) []string {
	if len(sources) == 0 {
		return nil
	}
	tags := make([]string, 0, len(sources))
	for tag := range sources {
		tags = append(tags, tag)
	}
	sort.Strings(tags)
	return tags
}
