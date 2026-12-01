package command

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type avoidGatewayStub struct {
	spaces    []string
	instances map[string][]map[string]any
	targets   map[string]map[string]any
}

func (s avoidGatewayStub) Forward(_ context.Context, service, method string, _ int, body []byte) ([]byte, error) {
	var req map[string]any
	_ = json.Unmarshal(body, &req)
	switch service + "/" + method {
	case metadataSvc + "/ListSpaces":
		items := make([]map[string]any, 0, len(s.spaces))
		for _, id := range s.spaces {
			items = append(items, map[string]any{"space_id": id})
		}
		return json.Marshal(map[string]any{
			"ret_info": map[string]any{"code": 0},
			"spaces":   items,
		})
	case strategyMgr + "/ListStrategyInstances":
		spaceID, _ := req["space_id"].(string)
		return json.Marshal(map[string]any{
			"ret_info":  map[string]any{"code": 0},
			"instances": s.instances[spaceID],
		})
	case strategyMgr + "/ListStrategyTargets":
		instanceID, _ := req["instance_id"].(string)
		if rsp, ok := s.targets[instanceID]; ok {
			return json.Marshal(rsp)
		}
		return json.Marshal(map[string]any{
			"ret_info": map[string]any{"code": "NOT_FOUND", "msg": "not found"},
		})
	default:
		panic("unexpected call: " + service + "/" + method)
	}
}

func TestRunningAvoidReadsBarFieldDirectly(t *testing.T) {
	now := time.Date(2026, 12, 1, 1, 40, 0, 0, time.UTC)
	gw := avoidGatewayStub{
		spaces: []string{"crypto"},
		instances: map[string][]map[string]any{
			"crypto": {
				{"instance_id": "inst_5m", "bar": "5m", "resolved_json": `{"bar":"1m"}`},
				{"instance_id": "inst_only_resolved", "resolved_json": `{"bar":"1m"}`},
				{"instance_id": "inst_stale", "bar": "1h"},
			},
		},
		targets: map[string]map[string]any{
			"inst_5m": {
				"ret_info":     map[string]any{"code": 0},
				"bar_end_time": strconv.FormatInt(now.Add(-time.Minute).UnixMilli(), 10),
			},
			"inst_only_resolved": {
				"ret_info":     map[string]any{"code": 0},
				"bar_end_time": strconv.FormatInt(now.Add(-time.Minute).UnixMilli(), 10),
			},
			"inst_stale": {
				"ret_info":     map[string]any{"code": 0},
				"bar_end_time": strconv.FormatInt(now.Add(-10*24*time.Hour).UnixMilli(), 10),
			},
		},
	}

	spec, running, err := runningAvoid(context.Background(), gw, now)
	require.NoError(t, err)
	require.Equal(t, "5m", spec.String())
	require.Equal(t, []string{"inst_5m@5m"}, running)
}
