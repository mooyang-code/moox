package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/cli/internal/rpcclient"
	"github.com/mooyang-code/moox/packages/avoidwin"
)

// avoidFlag 是补采、补算提交命令的避让参数（必填）。
func avoidFlag() rpcFlag {
	return reqFlag("avoid", "avoid", "避让正在运行的策略收线时刻：auto（列出各空间启用且最近 4 天出过目标的策略实例，按它们的频率算）、"+
		"频率列表（如 1m,5m）或 none（没有在运行的策略，全速执行）")
}

// resolveAvoidRequest 是提交补采、补算前的钩子：--avoid auto 时现查正在运行的策略，换成具体频率写回请求，并把依据打到 stderr。
func resolveAvoidRequest(ctx context.Context, inv rpcInvocation, request map[string]any) error {
	value, _ := request["avoid"].(string)
	if !strings.EqualFold(strings.TrimSpace(value), avoidwin.Auto) {
		spec, err := avoidwin.Parse(value)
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
		return fmt.Errorf("--avoid auto：%w", err)
	}
	request["avoid"] = spec.String()
	fmt.Fprintf(os.Stderr, "避让：%s（正在运行的策略实例：%s）\n", spec.String(), strings.Join(running, "、"))
	return nil
}

// runningAvoid 列出各空间启用的策略实例与它们最近一期目标，按正在运行的（avoidwin.RunningSpec）算出避让；
// running 是参与计算的实例（实例 ID@频率），没有时为“无”。
func runningAvoid(ctx context.Context, gateway rpcclient.GatewayForwarder, now time.Time) (avoidwin.Spec, []string, error) {
	call := func(spaceID, service, method string, request, response any) (bool, error) {
		var raw json.RawMessage
		client := &rpcclient.Client{Gateway: gateway, SpaceID: spaceID}
		if err := client.CallGatewayJSON(ctx, service, method, request, &raw); err != nil {
			return false, fmt.Errorf("%s: %w", method, err)
		}
		if err := rpcRetError(raw); err != nil {
			var business *rpcBusinessError
			if errors.As(err, &business) && (business.Code == "5" || business.Code == "NOT_FOUND") {
				return false, nil
			}
			return false, fmt.Errorf("%s: %w", method, err)
		}
		return true, json.Unmarshal(raw, response)
	}
	var spaces struct {
		Spaces []struct {
			SpaceID string `json:"space_id"`
		} `json:"spaces"`
	}
	if _, err := call("", metadataSvc, "ListSpaces", map[string]any{"page": map[string]any{"page": 1, "size": 500}}, &spaces); err != nil {
		return avoidwin.Spec{}, nil, err
	}
	var instances []avoidwin.Instance
	for _, space := range spaces.Spaces {
		var list struct {
			Instances []struct {
				InstanceID   string `json:"instance_id"`
				ResolvedJSON string `json:"resolved_json"`
			} `json:"instances"`
		}
		if _, err := call(space.SpaceID, strategyMgr, "ListStrategyInstances", map[string]any{"space_id": space.SpaceID, "enabled": true, "page": map[string]any{"page": 1, "size": 500}}, &list); err != nil {
			return avoidwin.Spec{}, nil, err
		}
		for _, instance := range list.Instances {
			var targets struct {
				BarEndTime json.RawMessage `json:"bar_end_time"`
			}
			found, err := call(space.SpaceID, strategyMgr, "ListStrategyTargets", map[string]any{"instance_id": instance.InstanceID}, &targets)
			if err != nil {
				return avoidwin.Spec{}, nil, err
			}
			item := avoidwin.Instance{ID: instance.InstanceID, Bar: avoidwin.BarOf(instance.ResolvedJSON)}
			if ms, _ := strconv.ParseInt(strings.Trim(string(targets.BarEndTime), `"`), 10, 64); found && ms > 0 {
				item.LastBarEnd = time.UnixMilli(ms)
			}
			instances = append(instances, item)
		}
	}
	spec, err := avoidwin.RunningSpec(instances, now)
	if err != nil {
		return avoidwin.Spec{}, nil, err
	}
	since := avoidwin.RunningSince(now)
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
