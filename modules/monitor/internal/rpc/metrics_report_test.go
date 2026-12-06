package rpc

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/metricspb"
	"github.com/stretchr/testify/require"
)

// ReportMetrics 把上报交给入库：上报本身不合法按参数错误返回，写库失败按内部错误返回；没有接入库时收下即丢弃。
func TestReportMetricsMapsIngestErrors(t *testing.T) {
	var ingestErr error
	var received []*metricspb.MetricReport
	service := New(nil, Options{MetricReports: func(_ context.Context, report *metricspb.MetricReport) error {
		received = append(received, report)
		return ingestErr
	}})
	report := &metricspb.MetricReport{ServiceName: "collector", InstanceId: "collector@control"}

	rsp, err := service.ReportMetrics(t.Context(), report)
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode())
	require.Equal(t, []*metricspb.MetricReport{report}, received)

	ingestErr = fmt.Errorf("%w：checksum mismatch", ErrInvalidReport)
	rsp, err = service.ReportMetrics(t.Context(), report)
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode())
	require.Contains(t, rsp.GetRetInfo().GetMsg(), "checksum mismatch")

	ingestErr = errors.New("database is locked")
	rsp, err = service.ReportMetrics(t.Context(), report)
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_INNER_ERR, rsp.GetRetInfo().GetCode())

	rsp, err = New(nil, Options{}).ReportMetrics(t.Context(), report)
	require.NoError(t, err)
	require.Equal(t, commonpb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode())
}
