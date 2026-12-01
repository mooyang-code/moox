package rpcclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"google.golang.org/protobuf/proto"
	"trpc.group/trpc-go/trpc-go/codec"
)

// GatewayForwarder is borrowed from the command-owned SSH gateway client for raw JSON forwarding
// (only used by generic `gateway call` and spec-driven CLI commands).
type GatewayForwarder interface {
	Forward(context.Context, string, string, int, []byte) ([]byte, error)
}

// ProtoResponse 是所有带 common.RetInfo 的 proto 响应消息。
type ProtoResponse interface {
	proto.Message
	GetRetInfo() *commonpb.RetInfo
}

// RetError 表示内部服务返回了非 SUCCESS 的业务返回码。
type RetError struct {
	Method string
	Code   commonpb.ErrorCode
	Msg    string
}

func (e *RetError) Error() string {
	msg := strings.TrimSpace(e.Msg)
	if msg == "" {
		return fmt.Sprintf("%s: %s (code %d)", e.Method, e.Code.String(), e.Code)
	}
	return fmt.Sprintf("%s: %s (code %d)", e.Method, msg, e.Code)
}

// HasRetCode 判断 err（含包装链）是否为指定业务错误码的 RetError。
func HasRetCode(err error, code commonpb.ErrorCode) bool {
	var retErr *RetError
	return errors.As(err, &retErr) && retErr.Code == code
}

// InvokeChecked 经网关以强类型 proto 发起调用并检查 ret_info：缺 ret_info 或返回码非 SUCCESS 均报错。
func InvokeChecked(ctx context.Context, gw gatewayclient.Invoker, service, method string, req proto.Message, rsp ProtoResponse) error {
	if gw == nil {
		return fmt.Errorf("%s requires the operator's SSH gateway client", service)
	}
	if rsp == nil || !rsp.ProtoReflect().IsValid() {
		return fmt.Errorf("%s: response message is nil", method)
	}
	if err := gw.Invoke(ctx, service, method, req, rsp); err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	info := rsp.GetRetInfo()
	if info == nil {
		return fmt.Errorf("%s: 响应缺少 ret_info", method)
	}
	if info.GetCode() != commonpb.ErrorCode_SUCCESS {
		return &RetError{Method: method, Code: info.GetCode(), Msg: info.GetMsg()}
	}
	return nil
}

// InvokeChecked 附加 Client 的 SpaceID/HostID 上下文元数据后调起强类型 RPC 并校验 ret_info。
func (c *Client) InvokeChecked(ctx context.Context, service, method string, req proto.Message, rsp ProtoResponse) error {
	if c == nil || c.Gateway == nil {
		return fmt.Errorf("%s requires the operator's SSH gateway client", service)
	}
	metadata := gatewayclient.CallMetadataFromContext(ctx)
	if c.SpaceID != "" {
		metadata.SpaceID = c.SpaceID
	}
	if c.HostID != "" {
		metadata.HostID = c.HostID
	}
	return InvokeChecked(gatewayclient.WithCallMetadata(ctx, metadata), c.Gateway, service, method, req, rsp)
}

// CallGatewayJSON forwards native JSON on the command-owned tunnel (for user-provided JSON commands).
func CallGatewayJSON(ctx context.Context, gw GatewayForwarder, spaceID, hostID, service, method string, body, response any) error {
	if gw == nil {
		return fmt.Errorf("%s requires the operator's SSH gateway client", service)
	}
	rawBody, err := json.Marshal(body)
	if err != nil {
		return err
	}
	metadata := gatewayclient.CallMetadataFromContext(ctx)
	metadata.SpaceID = spaceID
	metadata.HostID = hostID
	raw, err := gw.Forward(gatewayclient.WithCallMetadata(ctx, metadata), service, method, codec.SerializationTypeJSON, rawBody)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, response); err != nil {
		return fmt.Errorf("decode %s response: %w", service, err)
	}
	return nil
}
