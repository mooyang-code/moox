package sysdeploy

import (
	"context"
	"errors"
	"testing"

	sshmodel "github.com/mooyang-code/moox/modules/admin/internal/service/ssh/model"
	pb "github.com/mooyang-code/moox/modules/admin/proto/admingen"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

const sshTestKey = "0123456789abcdef0123456789abcdef"

func sshTopologyDAO(t *testing.T) *TopologyDAO {
	t.Helper()
	return topologyDAO(t).WithEncryptionKey(sshTestKey)
}

func readHost(t *testing.T, dao *TopologyDAO, hostID string) HostRecord {
	t.Helper()
	hosts, _, err := dao.Read(context.Background())
	require.NoError(t, err)
	for _, h := range hosts {
		if h.HostID == hostID {
			return h
		}
	}
	t.Fatalf("host %s not found", hostID)
	return HostRecord{}
}

func openCredential(t *testing.T, host HostRecord) sshmodel.Credential {
	t.Helper()
	credential, err := sshmodel.OpenCredential(host.SSHCredential, sshTestKey)
	require.NoError(t, err)
	return credential
}

func TestSyncWritesLabelSSHColumnsAndEncryptedCredential(t *testing.T) {
	dao := sshTopologyDAO(t)
	spec := withSSH(topologySpecs()[1], 2222, "ubuntu", "private_key", "-----PRIVATE KEY-----", "phrase")
	spec.Label = "存储机"
	require.NoError(t, syncHost(dao, spec))

	host := readHost(t, dao, "storage")
	require.Equal(t, "存储机", host.Label)
	require.Equal(t, 2222, host.SSHPort)
	require.Equal(t, "ubuntu", host.SSHUser)
	require.NotContains(t, host.SSHCredential, "PRIVATE KEY", "凭据必须加密存储")
	require.NotContains(t, host.SSHCredential, "phrase", "凭据必须加密存储")
	require.Equal(t, sshmodel.Credential{PrivateKey: "-----PRIVATE KEY-----", Passphrase: "phrase"}, openCredential(t, host))

	// 换成密码：凭据整体替换，原来的私钥与口令不残留。
	spec = withSSH(topologySpecs()[1], 22, "ops", "password", "p4ss", "")
	spec.Label = "存储机"
	require.NoError(t, syncHost(dao, spec))
	host = readHost(t, dao, "storage")
	require.Equal(t, "ops", host.SSHUser)
	require.Equal(t, sshmodel.Credential{Password: "p4ss"}, openCredential(t, host))
}

func TestSyncWithoutSSHClearsPortUserAndCredentialButKeepsFingerprint(t *testing.T) {
	dao := sshTopologyDAO(t)
	require.NoError(t, syncHost(dao, withSSH(topologySpecs()[1], 22, "ubuntu", "password", "p4ss", "")))
	require.NoError(t, dao.db.Exec("UPDATE t_hosts SET c_ssh_fingerprint = '198.51.100.7:22 SHA256:abc' WHERE c_host_id = 'storage'").Error)

	require.NoError(t, syncHost(dao, topologySpecs()[1]))
	host := readHost(t, dao, "storage")
	require.Zero(t, host.SSHPort)
	require.Empty(t, host.SSHUser)
	require.Equal(t, "198.51.100.7:22 SHA256:abc", host.SSHFingerprint, "同步不改指纹；指纹按地址端口记录，换端点后自然失效")
	require.Empty(t, host.SSHCredential)
}

func TestSyncRejectsInvalidSSHAndLabel(t *testing.T) {
	dao := sshTopologyDAO(t)
	storage := topologySpecs()[1]
	outbound := &pb.SyncTopologyHost{HostId: "factor", Address: "192.168.0.103", Reachability: "outbound", ComponentIds: []string{"factor-engine"}}
	for name, spec := range map[string]*pb.SyncTopologyHost{
		"outbound with ssh":   withSSH(outbound, 22, "u", "password", "p", ""),
		"no credential":       withSSH(storage, 22, "u", "password", "", ""),
		"unknown auth type":   withSSH(storage, 22, "u", "other", "p", ""),
		"passphrase with pwd": withSSH(storage, 22, "u", "password", "p", "x"),
		"bad port":            withSSH(storage, 70000, "u", "password", "p", ""),
		"no user":             withSSH(storage, 22, "", "password", "p", ""),
	} {
		err := syncHost(dao, spec)
		require.ErrorIs(t, err, ErrInvalidTopology, name)
	}
	long := proto.Clone(storage).(*pb.SyncTopologyHost)
	long.Label = string(make([]rune, 65))
	require.ErrorIs(t, syncHost(dao, long), ErrInvalidTopology)
	require.Zero(t, readHost(t, dao, "storage").SSHPort)
}

func withSSH(base *pb.SyncTopologyHost, port int32, user, authType, secret, passphrase string) *pb.SyncTopologyHost {
	spec := proto.Clone(base).(*pb.SyncTopologyHost)
	spec.SshPort = port
	spec.SshUser = user
	spec.SshAuthType = authType
	spec.SshSecret = secret
	spec.SshPassphrase = passphrase
	return spec
}

func TestInvalidSSHRollsBackWholeSync(t *testing.T) {
	dao, ctx := sshTopologyDAO(t), context.Background()
	valid := withSSH(topologySpecs()[1], 22, "u", "password", "p", "")
	bad := withSSH(topologySpecs()[2], 22, "u", "password", "", "")
	_, err := dao.ReplaceTopology(ctx, &pb.SyncTopologyReq{Hosts: []*pb.SyncTopologyHost{topologySpecs()[0], valid, bad}})
	require.ErrorIs(t, err, ErrInvalidTopology)
	storage := readHost(t, dao, "storage")
	require.Zero(t, storage.SSHPort, "同一批里有非法 SSH 信息时，整批不写入")
	require.Empty(t, storage.SSHCredential)
}

// 凭据是主机行的一列：主机从声明里去掉，凭据随主机行一起删除。
func TestUndeclaredHostLosesSSHCredential(t *testing.T) {
	dao, ctx := sshTopologyDAO(t), context.Background()
	spec := withSSH(topologySpecs()[2], 22, "u", "password", "p", "")
	require.NoError(t, syncHost(dao, spec))
	require.NotEmpty(t, readHost(t, dao, "trading").SSHCredential)
	_, err := dao.ReplaceTopology(ctx, &pb.SyncTopologyReq{Hosts: topologySpecs()[:2]})
	require.NoError(t, err)
	var sealed int64
	require.NoError(t, dao.db.Table("t_hosts").Where("c_host_id = ? OR c_ssh_credential <> ''", "trading").Count(&sealed).Error)
	require.Zero(t, sealed)
}

func TestLazyEncryptionKeyIsNotRequestedWithoutCredentials(t *testing.T) {
	dao := topologyDAO(t)
	calls := 0
	dao.WithEncryptionKeyFunc(func() (string, error) { calls++; return sshTestKey, nil })
	require.NoError(t, syncHost(dao, topologySpecs()[1]))
	require.Zero(t, calls, "没有 SSH 凭据时不取主密钥")
	require.NoError(t, syncHost(dao, withSSH(topologySpecs()[1], 22, "u", "password", "p", "")))
	require.Equal(t, 1, calls)
	dao.WithEncryptionKeyFunc(func() (string, error) { return "", errors.New("no key") })
	require.Error(t, syncHost(dao, withSSH(topologySpecs()[1], 22, "u", "password", "p", "")))
}

type recordingCloser struct{ hosts []string }

func (r *recordingCloser) CloseHostSessions(hostID string) { r.hosts = append(r.hosts, hostID) }

func TestServiceClosesSessionsOfChangedHostsOnly(t *testing.T) {
	dao := sshTopologyDAO(t)
	service := &ServiceImpl{topology: dao, adminNodeID: "control"}
	closer := &recordingCloser{}
	service.SetSessionCloser(closer)
	ctx := context.Background()
	declared := func(trading *pb.SyncTopologyHost) *pb.SyncTopologyReq {
		return &pb.SyncTopologyReq{Hosts: []*pb.SyncTopologyHost{
			{HostId: "control", Enabled: true, Address: "control.example.test", ComponentIds: []string{"admin", "collector"}},
			{HostId: "storage", Enabled: true, Address: "storage.example.test", ComponentIds: []string{"storage-primary", "storage-view"}},
			trading,
		}}
	}
	trading := &pb.SyncTopologyHost{HostId: "trading", Enabled: true, Address: "compute.example.test", ComponentIds: []string{"trade", "egress-proxy"}, Label: "交易机", SshPort: 22, SshUser: "u", SshAuthType: "password", SshSecret: "p"}
	rsp, err := service.SyncTopology(ctx, declared(trading))
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
	require.Equal(t, []string{"trading"}, closer.hosts, "只有 SSH 信息变了的主机关会话")

	bad, err := service.SyncTopology(ctx, declared(&pb.SyncTopologyHost{HostId: "trading", Enabled: true, Address: "compute.example.test", ComponentIds: []string{"trade", "egress-proxy"}, SshPort: 22, SshUser: "u", SshAuthType: "password"}))
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, bad.GetRetInfo().GetCode())
	require.Len(t, closer.hosts, 1, "失败的同步不关闭会话")

	list, err := service.ListHosts(ctx, &pb.ListDeploymentHostsReq{HostId: "trading"})
	require.NoError(t, err)
	require.Len(t, list.GetHosts(), 1)
	require.Equal(t, "交易机", list.GetHosts()[0].GetLabel())
	require.EqualValues(t, 22, list.GetHosts()[0].GetSshPort())
	require.Equal(t, "u", list.GetHosts()[0].GetSshUser())
}
