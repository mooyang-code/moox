package client

import (
	"testing"

	pb "github.com/mooyang-code/moox/modules/admin/proto/admingen"
	"github.com/mooyang-code/moox/packages/servicecatalog"
	"github.com/stretchr/testify/require"
)

func registryFixture() (*pb.SyncTopologyReq, *Registry) {
	declared := &pb.SyncTopologyReq{Hosts: []*pb.SyncTopologyHost{{
		HostId: "trading", Label: "交易机", Address: "203.0.113.4", Region: "ap-hongkong", Enabled: true,
		ExternalEntry: true, SshPort: 22, SshUser: "ubuntu", ComponentIds: []string{"trade"},
	}}}
	registry := &Registry{
		Hosts: []*pb.DeploymentHost{{
			HostId: "trading", Label: "交易机", Address: "203.0.113.4", Region: "ap-hongkong", Status: servicecatalog.Enabled,
			Reachability: servicecatalog.ReachabilityName(""), ExternalEntry: true, SshPort: 22, SshUser: "ubuntu",
		}},
		Deployments: []*pb.ComponentDeployment{
			{HostId: "trading", ComponentId: "trade", Status: servicecatalog.Enabled},
			// 主机级组件由 Admin 自动补上，声明里没有也不算差异。
			{HostId: "trading", ComponentId: "host-gateway", Status: servicecatalog.Enabled},
		},
	}
	return declared, registry
}

func TestDiffRegistry(t *testing.T) {
	catalog, err := servicecatalog.LoadEmbedded()
	require.NoError(t, err)

	declared, registry := registryFixture()
	require.Empty(t, DiffRegistry(declared, registry, catalog).Changes)

	declared, registry = registryFixture()
	declared.Hosts[0].PrivateAddress = "10.0.0.4"
	diff := DiffRegistry(declared, registry, catalog)
	require.Equal(t, []string{`主机 trading 的私网地址："" → "10.0.0.4"`}, diff.Changes)
	require.Equal(t, []string{"trading"}, diff.CertificateHosts)

	declared, registry = registryFixture()
	declared.Hosts[0].ComponentIds = []string{"collector-stream"}
	declared.Hosts = append(declared.Hosts, &pb.SyncTopologyHost{HostId: "factor", Address: "192.0.2.9"})
	registry.Hosts = append(registry.Hosts, &pb.DeploymentHost{HostId: "old", Address: "192.0.2.1"})
	diff = DiffRegistry(declared, registry, catalog)
	require.Equal(t, []string{
		"主机 trading 新增组件 collector-stream",
		"主机 trading 删除组件 trade",
		"新增主机 factor（192.0.2.9）",
		"删除主机 old（192.0.2.1）",
	}, diff.Changes)
	require.Empty(t, diff.CertificateHosts)

	declared, registry = registryFixture()
	declared.Hosts[0].DisabledComponentIds = []string{"trade"}
	require.Equal(t, []string{"主机 trading 的组件 trade 启用：true → false"}, DiffRegistry(declared, registry, catalog).Changes)
}
