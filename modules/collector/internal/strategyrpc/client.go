// Package strategyrpc 是 Collector 经网关读策略实例，算出补历史要避让的策略收线时刻。
package strategyrpc

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"
	"github.com/mooyang-code/moox/packages/avoidwindow"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"google.golang.org/protobuf/proto"
)

const (
	service = "trpc.moox.strategy.StrategyMgr"
	// pageSize 是列实例的每页条数（服务端上限 500）：一页列完，不漏频率。
	pageSize = 500
)

// Client 借用进程的网关客户端调 StrategyMgr。
type Client struct {
	gateway gatewayclient.Invoker
}

// New 用进程的网关客户端构造策略客户端。
func New(gateway gatewayclient.Invoker) *Client {
	return &Client{gateway: gateway}
}

// RunningAvoid 列出各空间启用的策略实例与它们最近一期目标，按正在运行的（avoidwindow.RunningSpec）算出避让。
func (c *Client) RunningAvoid(ctx context.Context, spaces []string, now time.Time) (avoidwindow.Spec, error) {
	var instances []avoidwindow.Instance
	for _, spaceID := range spaces {
		enabled := true
		var list strategypb.ListStrategyInstancesRsp
		if err := c.invoke(ctx, spaceID, "ListStrategyInstances", &strategypb.ListStrategyInstancesReq{
			Page: &commonpb.Page{Page: 1, Size: pageSize}, Enabled: &enabled,
		}, &list, list.GetRetInfo); err != nil {
			return avoidwindow.Spec{}, fmt.Errorf("列出空间 %s 的策略实例：%w", spaceID, err)
		}
		for _, instance := range list.GetInstances() {
			var targets strategypb.ListStrategyTargetsRsp
			err := c.invoke(ctx, spaceID, "ListStrategyTargets", &strategypb.ListStrategyTargetsReq{InstanceId: instance.GetInstanceId()}, &targets, targets.GetRetInfo)
			var lastBarEnd time.Time
			switch {
			case err == nil && targets.GetBarEndTime() > 0:
				lastBarEnd = time.UnixMilli(targets.GetBarEndTime())
			case err != nil && !errors.Is(err, errNotFound):
				return avoidwindow.Spec{}, fmt.Errorf("读取策略实例 %s 的目标：%w", instance.GetInstanceId(), err)
			}
			instances = append(instances, avoidwindow.Instance{ID: instance.GetInstanceId(), Bar: strings.TrimSpace(instance.GetBar()), LastBarEnd: lastBarEnd})
		}
	}
	return avoidwindow.RunningSpec(instances, now)
}

// errNotFound 表示实例还没出过目标。
var errNotFound = errors.New("not found")

func (c *Client) invoke(ctx context.Context, spaceID, method string, request, response proto.Message, ret func() *commonpb.RetInfo) error {
	if c == nil || c.gateway == nil {
		return errors.New("调 StrategyMgr 需要进程的网关客户端")
	}
	metadata := gatewayclient.CallMetadataFromContext(ctx)
	metadata.SpaceID = spaceID
	if err := c.gateway.Invoke(gatewayclient.WithCallMetadata(ctx, metadata), service, method, request, response); err != nil {
		return err
	}
	switch info := ret(); info.GetCode() {
	case commonpb.ErrorCode_SUCCESS:
		return nil
	case commonpb.ErrorCode_NOT_FOUND:
		return errNotFound
	default:
		return fmt.Errorf("%s: %s（code %d）", method, info.GetMsg(), info.GetCode())
	}
}
