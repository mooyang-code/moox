package command

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/rpcclient"
	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	strategypb "github.com/mooyang-code/moox/modules/strategy/proto/strategygen"
	"github.com/mooyang-code/moox/packages/avoidwindow"
	"github.com/mooyang-code/moox/packages/commonpb"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"google.golang.org/protobuf/proto"
)

// avoidFlag 是补采、补算提交命令的避让参数（必填）。
func avoidFlag() rpcFlag {
	return reqFlag("avoid", "avoid", "避让正在运行的策略收线时刻：auto（列出各空间启用且最近 4 天出过目标的策略实例，按它们的频率算）、"+
		"频率列表（如 1m,5m,1h@15m）或 none（没有在运行的策略，全速执行）")
}

// resolveAvoidRequest 是提交补采、补算前的钩子：--avoid auto 时现查正在运行的策略，换成具体频率写回请求，并把依据打到 stderr。
func resolveAvoidRequest(ctx context.Context, inv rpcInvocation, request map[string]any) error {
	value, _ := request["avoid"].(string)
	if !strings.EqualFold(strings.TrimSpace(value), avoidwindow.Auto) {
		spec, err := avoidwindow.Parse(value)
		if err != nil {
			return err
		}
		request["avoid"] = spec.String()
		return nil
	}
	gateway, err := openCommandGateway(ctx, inv.File, nil)
	if err != nil {
		return err
	}
	defer gateway.Close()
	spec, running, err := runningAvoid(ctx, gateway, time.Now())
	if err != nil {
		return fmt.Errorf("--avoid auto 推算避让时段失败：%w", err)
	}
	request["avoid"] = spec.String()
	fmt.Fprintf(os.Stderr, "避让：%s（正在运行的策略实例：%s）\n", spec.String(), strings.Join(running, "、"))
	return nil
}

// runningAvoid 列出各空间启用的策略实例与它们最近一期目标，按正在运行的（avoidwindow.RunningSpec）算出避让；
// running 是参与计算的实例（实例 ID@频率），没有时为“无”。
func runningAvoid(ctx context.Context, gateway gatewayclient.Invoker, now time.Time) (avoidwindow.Spec, []string, error) {
	spaces := &storagepb.ListSpacesRsp{}
	if err := rpcclient.InvokeChecked(ctx, gateway, metadataSvc, "ListSpaces", &storagepb.ListSpacesReq{
		Page: &commonpb.Page{Page: 1, Size: 500},
	}, spaces); err != nil {
		return avoidwindow.Spec{}, nil, err
	}
	var instances []avoidwindow.Instance
	for _, space := range spaces.GetSpaces() {
		client := &rpcclient.Client{Gateway: gateway, SpaceID: space.GetSpaceId()}
		list := &strategypb.ListStrategyInstancesRsp{}
		if err := client.InvokeChecked(ctx, strategyMgr, "ListStrategyInstances", &strategypb.ListStrategyInstancesReq{
			Enabled: proto.Bool(true),
			Page:    &commonpb.Page{Page: 1, Size: 500},
		}, list); err != nil {
			return avoidwindow.Spec{}, nil, err
		}
		for _, instance := range list.GetInstances() {
			targets := &strategypb.ListStrategyTargetsRsp{}
			err := client.InvokeChecked(ctx, strategyMgr, "ListStrategyTargets", &strategypb.ListStrategyTargetsReq{
				InstanceId: instance.GetInstanceId(),
			}, targets)
			found := true
			if err != nil {
				if !rpcclient.HasRetCode(err, commonpb.ErrorCode_NOT_FOUND) {
					return avoidwindow.Spec{}, nil, err
				}
				found = false
			}
			item := avoidwindow.Instance{ID: instance.GetInstanceId(), Bar: strings.TrimSpace(instance.GetBar())}
			if found && targets.GetBarEndTime() > 0 {
				item.LastBarEnd = time.UnixMilli(targets.GetBarEndTime())
			}
			instances = append(instances, item)
		}
	}
	spec, err := avoidwindow.RunningSpec(instances, now)
	if err != nil {
		return avoidwindow.Spec{}, nil, err
	}
	since := avoidwindow.RunningSince(now)
	var running []string
	for _, instance := range instances {
		if instance.Bar != "" && !instance.LastBarEnd.IsZero() && !instance.LastBarEnd.Before(since) {
			running = append(running, instance.ID+"@"+instance.Bar)
		}
	}
	if len(running) == 0 {
		running = []string{"无"}
	}
	return spec, running, nil
}
