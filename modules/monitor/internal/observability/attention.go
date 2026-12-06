package observability

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/monitor/internal/domain"
	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/report"
)

// AttentionCheckKind 是关注项业务检查的种类：检查 ID 形如 attention:<服务名>:<kind>，名称与级别由生产者在指标标签里给出。
const AttentionCheckKind = "attention"

// attentionSeriesLimit 是一轮读取的关注项序列上限：每个服务每种一条（detail 变化时旧序列过期），超过时本轮报错。
const attentionSeriesLimit = 2000

// attentionFreshExtra 是关注项序列比服务判定多放的过期时间（一轮）：序列按样本时刻、服务按接收时刻记最后上报，
// 生产者刚停报时序列可能比“组件停止上报”早一轮过期；多放一轮，停报时先由组件检查失败把关注项冻结住，不推假恢复。
const attentionFreshExtra = 30 * time.Second

// AttentionCheckID 返回某个服务某种关注项的检查 ID。
func AttentionCheckID(service, kind string) string {
	return AttentionCheckKind + ":" + service + ":" + kind
}

// ParseAttentionCheckID 从检查 ID 里取出服务名与种类；不是关注项检查时 ok 为 false。
func ParseAttentionCheckID(checkID string) (service, kind string, ok bool) {
	parts := strings.Split(checkID, ":")
	if len(parts) != 3 || parts[0] != AttentionCheckKind || parts[1] == "" || parts[2] == "" {
		return "", "", false
	}
	return parts[1], parts[2], true
}

// buildAttentionStatuses 把各服务上报的 moox_attention_active 变成业务检查：只取未过期的序列，按（服务名, kind）分组，
// 组内取最近一次上报的那条。detail 标签带对象名和原因，内容变化后旧序列不再更新、随后过期。
// 值为 1 时失败（warning 级别显示“需关注”，告警级别 warning）；值为 0 是正常。组内没有未过期序列的不产出，
// 由调用方按“该服务是否停止上报”决定冻结还是删除。
func (b Builder) buildAttentionStatuses(ctx context.Context, now time.Time) ([]BusinessStatus, error) {
	if b.Metrics == nil || b.Metrics.Catalog() == nil {
		return nil, nil
	}
	series, err := b.Metrics.Catalog().ListFreshSeriesByMetricAt(ctx, report.AttentionMetric, now, attentionFreshExtra, attentionSeriesLimit)
	if err != nil {
		return nil, err
	}
	statuses := map[string]BusinessStatus{}
	for _, item := range series {
		kind := labelValue(item.LabelsJSON, "kind")
		if item.ServiceName == "" || kind == "" {
			continue
		}
		checkID := AttentionCheckID(item.ServiceName, kind)
		name := labelValue(item.LabelsJSON, "name")
		if name == "" {
			name = kind
		}
		severity := report.AttentionCritical
		if labelValue(item.LabelsJSON, "severity") == report.AttentionWarning {
			severity = report.AttentionWarning
		}
		status := BusinessStatus{
			SpaceID: events.SystemSpaceID, Kind: AttentionCheckKind, Module: item.ServiceName, CheckID: checkID, Name: name,
			Severity: severity, Status: "healthy", Reason: "正常", LastCheckedAt: domain.FromUnixMilli(item.LastSeenAt),
		}
		if item.Value > 0 {
			status.Status, status.Reason = "down", b.datasetNamesInDetail(ctx, labelValue(item.LabelsJSON, "detail"))
			if severity == report.AttentionWarning {
				status.Status = "degraded"
			}
		}
		if current, ok := statuses[checkID]; !ok || status.LastCheckedAt.After(current.LastCheckedAt) {
			statuses[checkID] = status
		}
	}
	out := make([]BusinessStatus, 0, len(statuses))
	for _, status := range statuses {
		out = append(out, status)
	}
	return out, nil
}

// datasetMention 匹配关注项 detail 里提到的数据集：ID 前面可能带 <空间>/ 前缀（归档、截止拒绝、View 跟随落后都这么写）。
var datasetMention = regexp.MustCompile(`(?:([a-z0-9_-]+)/)?(dataset_[a-z0-9_]+)`)

// datasetNamesInDetail 把 detail 里的数据集 ID 换成 Storage 里登记的名称，只换 ID、保留 <空间>/ 前缀与其余文字
// （数据集 ID 形如 dataset_dasftksvjhj2jom4vhd0，由任务 ID 派生，对人没有意义）。detail 是生产者打在指标标签上的，
// 不能在生产端换成名称：数据集改名会变成新序列。这里换完写进检查的原因，页面与站外推送读的都是它。
// 名称取按空间缓存 1 分钟的数据集清单（与概览判 View 存活共用），查不到就留原 ID；不带空间的 ID（归档的
// 「目录名已被占用」会写一个）按同一条 detail 里上一个出现过的空间查。
func (b Builder) datasetNamesInDetail(ctx context.Context, detail string) string {
	if b.Metrics == nil || !strings.Contains(detail, "dataset_") {
		return detail
	}
	lastSpaceID := ""
	return datasetMention.ReplaceAllStringFunc(detail, func(match string) string {
		groups := datasetMention.FindStringSubmatch(match)
		spaceID, datasetID := groups[1], groups[2]
		if spaceID != "" {
			lastSpaceID = spaceID
		} else {
			spaceID = lastSpaceID
		}
		name := b.Metrics.DatasetDisplayName(ctx, spaceID, datasetID)
		if name == "" {
			return match
		}
		return strings.TrimSuffix(match, datasetID) + name
	})
}

// labelValue 取序列标签里的一项；标签不是合法 JSON 时返回空。
func labelValue(labelsJSON, key string) string {
	var labels map[string]string
	if json.Unmarshal([]byte(labelsJSON), &labels) != nil {
		return ""
	}
	return labels[key]
}
