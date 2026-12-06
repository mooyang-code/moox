package rpc

import (
	"context"
	"errors"

	"github.com/mooyang-code/moox/packages/metricspb"
)

// ErrInvalidReport 标出“这份上报本身不合法”的错误（缺上报方身份、快照解析失败）：ReportMetrics 按参数错误返回，
// 上报方重发同一份也不会成功；其余错误（写库失败等）按内部错误返回。
var ErrInvalidReport = errors.New("指标上报不合法")

// ReportMetrics 收下各常驻组件经 packages/report 每 30 秒一次的指标上报（经网关，调用方见服务目录），只保存目录与最新值。
// 写入都是按键 upsert，网关超时后重发同一份不会多出数据。
func (s *Service) ReportMetrics(ctx context.Context, req *metricspb.MetricReport) (*metricspb.ReportMetricsRsp, error) {
	if s.metricReports == nil {
		return &metricspb.ReportMetricsRsp{RetInfo: success()}, nil
	}
	if err := s.metricReports(ctx, req); err != nil {
		if errors.Is(err, ErrInvalidReport) {
			return &metricspb.ReportMetricsRsp{RetInfo: invalid(err)}, nil
		}
		return &metricspb.ReportMetricsRsp{RetInfo: inner(err)}, nil
	}
	return &metricspb.ReportMetricsRsp{RetInfo: success()}, nil
}
