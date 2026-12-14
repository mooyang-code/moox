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
	err := InvokeChecked(context.Background(), nil, collectMgrService, "ListFunctionPackages", &collectorpb.ListFunctionPackagesReq{}, &collectorpb.ListFunctionPackagesRsp{})
	require.ErrorContains(t, err, "SSH gateway")

	var gotMeta gatewayclient.CallMetadata
	gw := stubInvoker(func(ctx context.Context, service, method string, _ any, rsp any) error {
		gotMeta = gatewayclient.CallMetadataFromContext(ctx)
		out := rsp.(*collectorpb.ListFunctionPackagesRsp)
		switch method {
		case "ok":
			out.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_SUCCESS}
		case "missing":
			out.RetInfo = nil
		case "not_found":
			out.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_NOT_FOUND, Msg: "missing"}
		case "blank_msg":
			out.RetInfo = &commonpb.RetInfo{Code: commonpb.ErrorCode_CONFLICT, Msg: "   "}
		case "transport":
			return errors.New("connection refused")
		}
		return nil
	})
	client := &Client{Gateway: gw, SpaceID: "crypto", HostID: "control"}

	var invoked bool
	guardGW := stubInvoker(func(context.Context, string, string, any, any) error {
		invoked = true
		return nil
	})
	err = InvokeChecked(context.Background(), guardGW, collectMgrService, "nil_rsp", &collectorpb.ListFunctionPackagesReq{}, nil)
	require.ErrorContains(t, err, "response message is nil")
	assert.False(t, invoked, "nil rsp 必须在调用底层网关前拦截")

	var typedNilRsp *collectorpb.ListFunctionPackagesRsp
	err = InvokeChecked(context.Background(), guardGW, collectMgrService, "typed_nil_rsp", &collectorpb.ListFunctionPackagesReq{}, typedNilRsp)
	require.ErrorContains(t, err, "response message is nil")
	assert.False(t, invoked, "typed-nil rsp 必须在调用底层网关前拦截")

	require.NoError(t, client.InvokeChecked(context.Background(), collectMgrService, "ok", &collectorpb.ListFunctionPackagesReq{}, &collectorpb.ListFunctionPackagesRsp{}))
	assert.Equal(t, "crypto", gotMeta.SpaceID)
	assert.Equal(t, "control", gotMeta.HostID)

	err = client.InvokeChecked(context.Background(), collectMgrService, "missing", &collectorpb.ListFunctionPackagesReq{}, &collectorpb.ListFunctionPackagesRsp{})
	require.ErrorContains(t, err, "ret_info")

	err = client.InvokeChecked(context.Background(), collectMgrService, "not_found", &collectorpb.ListFunctionPackagesReq{}, &collectorpb.ListFunctionPackagesRsp{})
	require.True(t, HasRetCode(err, commonpb.ErrorCode_NOT_FOUND))
	require.True(t, HasRetCode(fmt.Errorf("wrapped: %w", err), commonpb.ErrorCode_NOT_FOUND))
	require.False(t, HasRetCode(err, commonpb.ErrorCode_CONFLICT))

	err = client.InvokeChecked(context.Background(), collectMgrService, "blank_msg", &collectorpb.ListFunctionPackagesReq{}, &collectorpb.ListFunctionPackagesRsp{})
	require.True(t, HasRetCode(err, commonpb.ErrorCode_CONFLICT))
	require.Equal(t, "blank_msg: CONFLICT (code 14)", err.Error())

	err = client.InvokeChecked(context.Background(), collectMgrService, "transport", &collectorpb.ListFunctionPackagesReq{}, &collectorpb.ListFunctionPackagesRsp{})
	require.ErrorContains(t, err, "connection refused")
	require.False(t, HasRetCode(err, commonpb.ErrorCode_INNER_ERR))
}
