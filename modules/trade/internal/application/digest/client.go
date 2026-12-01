package digest

import (
	"context"
	"fmt"
	"strings"

	monitorpb "github.com/mooyang-code/moox/modules/monitor/proto/monitorgen"
	"github.com/mooyang-code/moox/packages/commonpb"
	"google.golang.org/protobuf/encoding/protojson"
	"trpc.group/trpc-go/trpc-go/codec"
)

const (
	monitorServiceName = "trpc.moox.monitor.MonitorMgr"
	sendDigestMethod   = "SendDigest"
)

// Gateway 是进程级网关客户端接口（与 secretclient 相同），用于跨机/同机转发调用 MonitorMgr。
type Gateway interface {
	Forward(context.Context, string, string, int, []byte) ([]byte, error)
}

// ChannelDeliveryResult 记录单个通知渠道的日报投递结果。
type ChannelDeliveryResult struct {
	ChannelID    string
	ChannelType  string
	Success      bool
	ErrorMessage string
}

// DeliveryResult 是 MonitorMgr.SendDigest 返回的整体投递结果。
type DeliveryResult struct {
	Attempted int32
	Succeeded int32
	Results   []ChannelDeliveryResult
}

// MonitorDigestSender 抽象向 Monitor 投递资产日报的能力，便于单测注入桩实现。
type MonitorDigestSender interface {
	SendDigest(ctx context.Context, spaceID, title, markdownBody string) (DeliveryResult, error)
}

// GatewayMonitorClient 通过进程网关调用 trpc.moox.monitor.MonitorMgr/SendDigest。
type GatewayMonitorClient struct {
	gateway Gateway
}

// NewGatewayMonitorClient 构造基于进程网关的 Monitor 日报发送客户端。
func NewGatewayMonitorClient(gateway Gateway) *GatewayMonitorClient {
	return &GatewayMonitorClient{gateway: gateway}
}

// SendDigest 将标题与 Markdown 正文发送给 Monitor，由 Monitor 按 digest/all 渠道用途分发。
func (c *GatewayMonitorClient) SendDigest(
	ctx context.Context,
	spaceID string,
	title string,
	markdownBody string,
) (DeliveryResult, error) {
	if c == nil || c.gateway == nil {
		return DeliveryResult{}, fmt.Errorf("%w: Monitor 网关客户端未配置", ErrServiceConfig)
	}
	req := &monitorpb.SendDigestReq{
		Title:        strings.TrimSpace(title),
		MarkdownBody: strings.TrimSpace(markdownBody),
		SpaceId:      strings.TrimSpace(spaceID),
	}
	body, err := (protojson.MarshalOptions{UseProtoNames: true}).Marshal(req)
	if err != nil {
		return DeliveryResult{}, fmt.Errorf("编码日报请求失败：%w", err)
	}
	raw, err := c.gateway.Forward(ctx, monitorServiceName, sendDigestMethod, codec.SerializationTypeJSON, body)
	if err != nil {
		return DeliveryResult{}, fmt.Errorf("调用 Monitor 发送日报失败：%w", err)
	}
	var rsp monitorpb.SendDigestRsp
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, &rsp); err != nil {
		return DeliveryResult{}, fmt.Errorf("解析 Monitor 日报响应失败：%w", err)
	}
	if rsp.GetRetInfo() == nil || rsp.GetRetInfo().GetCode() != commonpb.ErrorCode_SUCCESS {
		msg := strings.TrimSpace(rsp.GetRetInfo().GetMsg())
		if msg == "" {
			msg = "Monitor 返回错误"
		}
		return DeliveryResult{}, fmt.Errorf("Monitor 发送日报失败：%s", msg)
	}
	results := make([]ChannelDeliveryResult, 0, len(rsp.GetResults()))
	for _, item := range rsp.GetResults() {
		results = append(results, ChannelDeliveryResult{
			ChannelID:    item.GetChannelId(),
			ChannelType:  item.GetChannelType(),
			Success:      item.GetSuccess(),
			ErrorMessage: item.GetErrorMessage(),
		})
	}
	return DeliveryResult{
		Attempted: rsp.GetAttempted(),
		Succeeded: rsp.GetSucceeded(),
		Results:   results,
	}, nil
}
