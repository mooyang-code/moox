// Package rpc registers the HostAgentMgr tRPC service.
package rpc

import (
	"fmt"

	"github.com/mooyang-code/moox/modules/hostagent/internal/app"
	hostagentpb "github.com/mooyang-code/moox/modules/hostagent/proto/hostagentgen"
	_ "github.com/mooyang-code/moox/packages/healthz/trpcrecovery"
	_ "github.com/mooyang-code/moox/packages/tracecontext"
	_ "trpc.group/trpc-go/trpc-filter/validation"
	"trpc.group/trpc-go/trpc-go/server"
	_ "trpc.group/trpc-go/trpc-metrics-prometheus"
)

const HostAgentMgrServiceName = "trpc.moox.hostagent.HostAgentMgr"

// Register wires HostAgentMgr onto the configured tRPC service.
func Register(s *server.Server, a *app.Agent) error {
	if s == nil || a == nil {
		return fmt.Errorf("缺少 server、agent")
	}
	svc := s.Service(HostAgentMgrServiceName)
	if svc == nil {
		return fmt.Errorf("没有配置主机代理服务")
	}
	hostagentpb.RegisterHostAgentMgrService(svc, a)
	return nil
}

var _ hostagentpb.HostAgentMgrService = (*app.Agent)(nil)
