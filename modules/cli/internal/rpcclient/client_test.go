package rpcclient

import (
	"context"
	"errors"
	"fmt"
	"testing"

	collectorpb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubInvoker func(ctx context.Context, service, method string, req, rsp any) error

func (f stubInvoker) Invoke(ctx context.Context, service, method string, req, rsp any) error {
	return f(ctx, service, method, req, rsp)
}

func TestInvokeCheckedAndHasRetCode(t *testing.T) {
	err := InvokeChecked(context.Background(), nil, collectMgrService, "ListCloudAccounts", &collectorpb.ListCloudAccountsReq{}, &collectorpb.ListCloudAccountsRsp{})
	require.ErrorContains(t, err, "SSH gateway")

	var gotMeta gatewayclient.CallMetadata
	gw := stubInvoker(func(ctx context.Context, service, method string, _ any, rsp any) error {
		gotMeta = gatewayclient.CallMetadataFromContext(ctx)
		out := rsp.(*collectorpb.ListCloudAccountsRsp)
		switch method {
		case "ok":
			out.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
		case "missing":
			out.RetInfo = nil
		case "not_found":
			out.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_NOT_FOUND, Msg: "missing"}
		case "transport":
			return errors.New("connection refused")
		}
		return nil
	})
	client := &Client{Gateway: gw, SpaceID: "crypto", HostID: "control"}

	require.NoError(t, client.InvokeChecked(context.Background(), collectMgrService, "ok", &collectorpb.ListCloudAccountsReq{}, &collectorpb.ListCloudAccountsRsp{}))
	assert.Equal(t, "crypto", gotMeta.SpaceID)
	assert.Equal(t, "control", gotMeta.HostID)

	err = client.InvokeChecked(context.Background(), collectMgrService, "missing", &collectorpb.ListCloudAccountsReq{}, &collectorpb.ListCloudAccountsRsp{})
	require.ErrorContains(t, err, "ret_info")

	err = client.InvokeChecked(context.Background(), collectMgrService, "not_found", &collectorpb.ListCloudAccountsReq{}, &collectorpb.ListCloudAccountsRsp{})
	require.True(t, HasRetCode(err, commonpb.ErrorCode_NOT_FOUND))
	require.True(t, HasRetCode(fmt.Errorf("wrapped: %w", err), commonpb.ErrorCode_NOT_FOUND))
	require.False(t, HasRetCode(err, commonpb.ErrorCode_CONFLICT))

	err = client.InvokeChecked(context.Background(), collectMgrService, "transport", &collectorpb.ListCloudAccountsReq{}, &collectorpb.ListCloudAccountsRsp{})
	require.ErrorContains(t, err, "connection refused")
	require.False(t, HasRetCode(err, commonpb.ErrorCode_INNER_ERR))
}
