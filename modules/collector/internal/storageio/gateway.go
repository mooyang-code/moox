// Package storageio adapts Collector's Storage capabilities to the shared gateway client.
package storageio

import (
	"context"
	"errors"

	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"trpc.group/trpc-go/trpc-go/client"
)

// Metadata is the Storage surface used by Collector's internal workers.
type Metadata interface {
	GetTag(context.Context, *storagepb.GetTagReq, ...client.Option) (*storagepb.GetTagRsp, error)
	GetDataset(context.Context, *storagepb.GetDatasetReq, ...client.Option) (*storagepb.GetDatasetRsp, error)
	UpsertDataset(context.Context, *storagepb.UpsertDatasetReq, ...client.Option) (*storagepb.UpsertDatasetRsp, error)
	DeleteDataset(context.Context, *storagepb.DeleteDatasetReq, ...client.Option) (*storagepb.DeleteDatasetRsp, error)
	UpsertDatasetColumn(context.Context, *storagepb.UpsertDatasetColumnReq, ...client.Option) (*storagepb.UpsertDatasetColumnRsp, error)
	ResolveSubjects(context.Context, *storagepb.ResolveSubjectsReq, ...client.Option) (*storagepb.ResolveSubjectsRsp, error)
	ListDatasetColumns(context.Context, *storagepb.ListDatasetColumnsReq, ...client.Option) (*storagepb.ListDatasetColumnsRsp, error)
	ListTags(context.Context, *storagepb.ListTagsReq, ...client.Option) (*storagepb.ListTagsRsp, error)
	ApplyTagSnapshot(context.Context, *storagepb.ApplyTagSnapshotReq, ...client.Option) (*storagepb.ApplyTagSnapshotRsp, error)
	UpdateSubjectAttributes(context.Context, *storagepb.UpdateSubjectAttributesReq, ...client.Option) (*storagepb.UpdateSubjectAttributesRsp, error)
	ListSubjects(context.Context, *storagepb.ListSubjectsReq, ...client.Option) (*storagepb.ListSubjectsRsp, error)
}

// Primary is the Storage surface used by Collector's internal workers.
type Primary interface {
	RegisterSeriesSnapshot(context.Context, *storagepb.PrimaryRegisterSeriesSnapshotReq, ...client.Option) (*storagepb.PrimaryRegisterSeriesSnapshotRsp, error)
	ReadTimeSeriesRows(context.Context, *storagepb.ReadTimeSeriesRowsReq, ...client.Option) (*storagepb.ReadTimeSeriesRowsRsp, error)
	CommitTimeSeriesBatch(context.Context, *storagepb.PrimaryCommitTimeSeriesBatchReq, ...client.Option) (*storagepb.PrimaryCommitTimeSeriesBatchRsp, error)
	UpsertFields(context.Context, *storagepb.PrimaryUpsertFieldsReq, ...client.Option) (*storagepb.PrimaryUpsertFieldsRsp, error)
	ReadRows(context.Context, *storagepb.PrimaryReadRowsReq, ...client.Option) (*storagepb.PrimaryReadRowsRsp, error)
	ReportDatasetPeriodCompleted(context.Context, *storagepb.ReportDatasetPeriodCompletedReq, ...client.Option) (*storagepb.ReportDatasetPeriodCompletedRsp, error)
	GetDatasetPeriodCompleted(context.Context, *storagepb.GetDatasetPeriodCompletedReq, ...client.Option) (*storagepb.GetDatasetPeriodCompletedRsp, error)
}

// View 是 Collector 用到的 DataView 方法：建合成目标时等查询索引的列建好，任务结果读查询索引的覆盖范围。
type View interface {
	GetViewState(context.Context, *storagepb.GetViewStateReq, ...client.Option) (*storagepb.GetViewStateRsp, error)
}

type Client struct{ gateway gatewayclient.Invoker }

// NewGatewayClient shares its caller-owned gateway; it never owns or closes it.
func NewGatewayClient(gateway gatewayclient.Invoker) *Client { return &Client{gateway: gateway} }

func invoke[T any](ctx context.Context, gateway gatewayclient.Invoker, service, method string, request any, options []client.Option) (*T, error) {
	if gateway == nil {
		return nil, errors.New("collector gateway client is required")
	}
	if len(options) != 0 {
		return nil, errors.New("collector gateway calls use context and catalog settings instead of tRPC client options")
	}
	response := new(T)
	if err := gateway.Invoke(ctx, service, method, request, response); err != nil {
		return nil, err
	}
	return response, nil
}

func (c *Client) ListSpaces(ctx context.Context, request *storagepb.ListSpacesReq, options ...client.Option) (*storagepb.ListSpacesRsp, error) {
	return invoke[storagepb.ListSpacesRsp](ctx, c.gateway, "trpc.moox.storage.Metadata", "ListSpaces", request, options)
}

func (c *Client) GetTag(ctx context.Context, request *storagepb.GetTagReq, options ...client.Option) (*storagepb.GetTagRsp, error) {
	return invoke[storagepb.GetTagRsp](ctx, c.gateway, "trpc.moox.storage.Metadata", "GetTag", request, options)
}

func (c *Client) GetDataset(ctx context.Context, request *storagepb.GetDatasetReq, options ...client.Option) (*storagepb.GetDatasetRsp, error) {
	return invoke[storagepb.GetDatasetRsp](ctx, c.gateway, "trpc.moox.storage.Metadata", "GetDataset", request, options)
}

func (c *Client) UpsertDataset(ctx context.Context, request *storagepb.UpsertDatasetReq, options ...client.Option) (*storagepb.UpsertDatasetRsp, error) {
	return invoke[storagepb.UpsertDatasetRsp](ctx, c.gateway, "trpc.moox.storage.Metadata", "UpsertDataset", request, options)
}

func (c *Client) DeleteDataset(ctx context.Context, request *storagepb.DeleteDatasetReq, options ...client.Option) (*storagepb.DeleteDatasetRsp, error) {
	return invoke[storagepb.DeleteDatasetRsp](ctx, c.gateway, "trpc.moox.storage.Metadata", "DeleteDataset", request, options)
}

func (c *Client) UpsertDatasetColumn(ctx context.Context, request *storagepb.UpsertDatasetColumnReq, options ...client.Option) (*storagepb.UpsertDatasetColumnRsp, error) {
	return invoke[storagepb.UpsertDatasetColumnRsp](ctx, c.gateway, "trpc.moox.storage.Metadata", "UpsertDatasetColumn", request, options)
}

func (c *Client) ResolveSubjects(ctx context.Context, request *storagepb.ResolveSubjectsReq, options ...client.Option) (*storagepb.ResolveSubjectsRsp, error) {
	return invoke[storagepb.ResolveSubjectsRsp](ctx, c.gateway, "trpc.moox.storage.Metadata", "ResolveSubjects", request, options)
}

func (c *Client) ListDatasetColumns(ctx context.Context, request *storagepb.ListDatasetColumnsReq, options ...client.Option) (*storagepb.ListDatasetColumnsRsp, error) {
	return invoke[storagepb.ListDatasetColumnsRsp](ctx, c.gateway, "trpc.moox.storage.Metadata", "ListDatasetColumns", request, options)
}

func (c *Client) ListTags(ctx context.Context, request *storagepb.ListTagsReq, options ...client.Option) (*storagepb.ListTagsRsp, error) {
	return invoke[storagepb.ListTagsRsp](ctx, c.gateway, "trpc.moox.storage.Metadata", "ListTags", request, options)
}

func (c *Client) ApplyTagSnapshot(ctx context.Context, request *storagepb.ApplyTagSnapshotReq, options ...client.Option) (*storagepb.ApplyTagSnapshotRsp, error) {
	return invoke[storagepb.ApplyTagSnapshotRsp](ctx, c.gateway, "trpc.moox.storage.Metadata", "ApplyTagSnapshot", request, options)
}

func (c *Client) UpdateSubjectAttributes(ctx context.Context, request *storagepb.UpdateSubjectAttributesReq, options ...client.Option) (*storagepb.UpdateSubjectAttributesRsp, error) {
	return invoke[storagepb.UpdateSubjectAttributesRsp](ctx, c.gateway, "trpc.moox.storage.Metadata", "UpdateSubjectAttributes", request, options)
}

func (c *Client) ListTagMembers(ctx context.Context, request *storagepb.ListTagMembersReq, options ...client.Option) (*storagepb.ListTagMembersRsp, error) {
	return invoke[storagepb.ListTagMembersRsp](ctx, c.gateway, "trpc.moox.storage.Metadata", "ListTagMembers", request, options)
}

func (c *Client) SetTagMemberTradingStatus(ctx context.Context, request *storagepb.SetTagMemberTradingStatusReq, options ...client.Option) (*storagepb.SetTagMemberTradingStatusRsp, error) {
	return invoke[storagepb.SetTagMemberTradingStatusRsp](ctx, c.gateway, "trpc.moox.storage.Metadata", "SetTagMemberTradingStatus", request, options)
}

func (c *Client) ListSubjects(ctx context.Context, request *storagepb.ListSubjectsReq, options ...client.Option) (*storagepb.ListSubjectsRsp, error) {
	return invoke[storagepb.ListSubjectsRsp](ctx, c.gateway, "trpc.moox.storage.Metadata", "ListSubjects", request, options)
}

func (c *Client) RegisterSeriesSnapshot(ctx context.Context, request *storagepb.PrimaryRegisterSeriesSnapshotReq, options ...client.Option) (*storagepb.PrimaryRegisterSeriesSnapshotRsp, error) {
	return invoke[storagepb.PrimaryRegisterSeriesSnapshotRsp](ctx, c.gateway, "trpc.moox.storage.PrimaryStore", "RegisterSeriesSnapshot", request, options)
}

// CountTimeSeriesRows 按标的统计时间范围内已存在的行数，只回传计数（完整性检查先比对根数用）。
func (c *Client) CountTimeSeriesRows(ctx context.Context, request *storagepb.CountTimeSeriesRowsReq, options ...client.Option) (*storagepb.CountTimeSeriesRowsRsp, error) {
	return invoke[storagepb.CountTimeSeriesRowsRsp](ctx, c.gateway, "trpc.moox.storage.PrimaryStore", "CountTimeSeriesRows", request, options)
}

func (c *Client) ReadTimeSeriesRows(ctx context.Context, request *storagepb.ReadTimeSeriesRowsReq, options ...client.Option) (*storagepb.ReadTimeSeriesRowsRsp, error) {
	return invoke[storagepb.ReadTimeSeriesRowsRsp](ctx, c.gateway, "trpc.moox.storage.PrimaryStore", "ReadTimeSeriesRows", request, options)
}

func (c *Client) CommitTimeSeriesBatch(ctx context.Context, request *storagepb.PrimaryCommitTimeSeriesBatchReq, options ...client.Option) (*storagepb.PrimaryCommitTimeSeriesBatchRsp, error) {
	return invoke[storagepb.PrimaryCommitTimeSeriesBatchRsp](ctx, c.gateway, "trpc.moox.storage.PrimaryStore", "CommitTimeSeriesBatch", request, options)
}

func (c *Client) UpsertFields(ctx context.Context, request *storagepb.PrimaryUpsertFieldsReq, options ...client.Option) (*storagepb.PrimaryUpsertFieldsRsp, error) {
	return invoke[storagepb.PrimaryUpsertFieldsRsp](ctx, c.gateway, "trpc.moox.storage.PrimaryStore", "UpsertFields", request, options)
}

func (c *Client) ReadRows(ctx context.Context, request *storagepb.PrimaryReadRowsReq, options ...client.Option) (*storagepb.PrimaryReadRowsRsp, error) {
	return invoke[storagepb.PrimaryReadRowsRsp](ctx, c.gateway, "trpc.moox.storage.PrimaryStore", "ReadRows", request, options)
}

// ReportDatasetPeriodCompleted 上报写入方的周期完成标记（K 线合成是目标数据集唯一的写入方）。
func (c *Client) ReportDatasetPeriodCompleted(ctx context.Context, request *storagepb.ReportDatasetPeriodCompletedReq, options ...client.Option) (*storagepb.ReportDatasetPeriodCompletedRsp, error) {
	return invoke[storagepb.ReportDatasetPeriodCompletedRsp](ctx, c.gateway, "trpc.moox.storage.PrimaryStore", "ReportDatasetPeriodCompleted", request, options)
}

// GetDatasetPeriodCompleted 读一期的写入方完成标记（合成的事件主路径与兜底检查据此判断这期是否已上报）。
func (c *Client) GetDatasetPeriodCompleted(ctx context.Context, request *storagepb.GetDatasetPeriodCompletedReq, options ...client.Option) (*storagepb.GetDatasetPeriodCompletedRsp, error) {
	return invoke[storagepb.GetDatasetPeriodCompletedRsp](ctx, c.gateway, "trpc.moox.storage.PrimaryStore", "GetDatasetPeriodCompleted", request, options)
}

func (c *Client) GetViewState(ctx context.Context, request *storagepb.GetViewStateReq, options ...client.Option) (*storagepb.GetViewStateRsp, error) {
	return invoke[storagepb.GetViewStateRsp](ctx, c.gateway, "trpc.moox.storage.DataView", "GetViewState", request, options)
}

var _ Metadata = (*Client)(nil)
var _ Primary = (*Client)(nil)
var _ View = (*Client)(nil)
