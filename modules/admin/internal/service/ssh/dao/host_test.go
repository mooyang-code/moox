package dao

import (
	"context"
	"sync"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/mooyang-code/moox/modules/admin/internal/service/ssh/model"
	"github.com/mooyang-code/moox/modules/admin/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const testKey = "0123456789abcdef0123456789abcdef"

func setupHostDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec(schema.AdminSQL()).Error)
	return db
}

var password = model.Credential{Password: "p"}

// insertHost 登记一台主机；端口不为 0 时带上加密的凭据（表约束要求两者同时有或同时没有）。
func insertHost(t *testing.T, db *gorm.DB, id, address, reachability string, port int, credential model.Credential) {
	t.Helper()
	sealed := ""
	if port != 0 {
		var err error
		sealed, err = credential.Seal(testKey)
		require.NoError(t, err)
	}
	require.NoError(t, db.Exec(`INSERT INTO t_hosts (c_host_id, c_address, c_reachability, c_ssh_port, c_ssh_user, c_ssh_credential) VALUES (?, ?, ?, ?, 'ubuntu', ?)`,
		id, address, reachability, port, sealed).Error)
}

func TestHostDAOTargetComposesRegistryAndCredential(t *testing.T) {
	db := setupHostDB(t)
	insertHost(t, db, "storage", "198.51.100.7", "direct", 2222, model.Credential{PrivateKey: "KEY", Passphrase: "phrase"})

	target, err := NewHostDAO(db, testKey).Target(context.Background(), "storage")
	require.NoError(t, err)
	assert.Equal(t, "storage", target.HostID)
	assert.Equal(t, "198.51.100.7:2222", target.Endpoint())
	assert.Equal(t, "ubuntu", target.User)
	assert.Equal(t, "KEY", target.Credential.PrivateKey)
	assert.Equal(t, "phrase", target.Credential.Passphrase)

	var stored hostRow
	require.NoError(t, db.Where("c_host_id = ?", "storage").First(&stored).Error)
	assert.NotContains(t, stored.SSHCredential, "KEY", "凭据必须加密存储")
	assert.NotContains(t, stored.SSHCredential, "phrase", "凭据必须加密存储")

	// 主密钥不对或没有配置时解不开，不会把密文当凭据用。
	_, err = NewHostDAO(db, "another-key-0123456789abcdef0123").Target(context.Background(), "storage")
	require.Error(t, err)
	_, err = NewHostDAO(db, "").Target(context.Background(), "storage")
	require.Error(t, err)
}

func TestHostDAOTargetRejectsUnregisteredAndUnavailableHosts(t *testing.T) {
	db := setupHostDB(t)
	d := NewHostDAO(db, testKey)
	_, err := d.Target(context.Background(), "missing")
	require.ErrorIs(t, err, ErrHostNotFound)

	insertHost(t, db, "noshell", "198.51.100.8", "direct", 0, model.Credential{})
	_, err = d.Target(context.Background(), "noshell")
	require.ErrorIs(t, err, ErrSSHUnavailable, "端口为 0 表示控制台不能 SSH")

	insertHost(t, db, "factor", "192.168.0.103", "outbound", 22, password)
	_, err = d.Target(context.Background(), "factor")
	require.ErrorIs(t, err, ErrSSHUnavailable, "只能出站的主机控制台连不上")

	// 端口与凭据必须同时有或同时没有，由表约束保证。
	require.Error(t, db.Exec(`INSERT INTO t_hosts (c_host_id, c_address, c_ssh_port, c_ssh_user) VALUES ('nocred', '198.51.100.9', 22, 'ubuntu')`).Error)
	require.Error(t, db.Exec(`INSERT INTO t_hosts (c_host_id, c_address, c_ssh_credential) VALUES ('noport', '198.51.100.10', 'sealed')`).Error)
}

func TestPinHostKeyTrustsFirstKeyPerEndpoint(t *testing.T) {
	db := setupHostDB(t)
	insertHost(t, db, "storage", "198.51.100.7", "direct", 22, password)
	d := NewHostDAO(db, testKey)

	pinned, err := d.PinHostKey("storage", "198.51.100.7:22", "SHA256:first")
	require.NoError(t, err)
	assert.Equal(t, "SHA256:first", pinned)
	pinned, err = d.PinHostKey("storage", "198.51.100.7:22", "SHA256:other")
	require.NoError(t, err)
	assert.Equal(t, "SHA256:first", pinned, "同一地址端口已有指纹时不被覆盖")

	// 只认登记的当前端点：端口还没改时，别的端点的连接直接失败，不写任何东西。
	_, err = d.PinHostKey("storage", "198.51.100.7:2222", "SHA256:early")
	require.ErrorIs(t, err, ErrHostChanged)

	// 同步把端口改成 2222：旧指纹自然失效，重新信任新端点上第一次看到的密钥。
	require.NoError(t, db.Exec("UPDATE t_hosts SET c_ssh_port = 2222 WHERE c_host_id = 'storage'").Error)
	pinned, err = d.PinHostKey("storage", "198.51.100.7:2222", "SHA256:moved")
	require.NoError(t, err)
	assert.Equal(t, "SHA256:moved", pinned)

	// 改端口之前发起的旧连接此时才到：它不能把旧指纹写回，新端点的指纹保持不变。
	_, err = d.PinHostKey("storage", "198.51.100.7:22", "SHA256:late")
	require.ErrorIs(t, err, ErrHostChanged)
	pinned, err = d.PinHostKey("storage", "198.51.100.7:2222", "SHA256:other")
	require.NoError(t, err)
	assert.Equal(t, "SHA256:moved", pinned)

	// 地址改变同理。
	require.NoError(t, db.Exec("UPDATE t_hosts SET c_address = '198.51.100.99' WHERE c_host_id = 'storage'").Error)
	_, err = d.PinHostKey("storage", "198.51.100.7:2222", "SHA256:stale-address")
	require.ErrorIs(t, err, ErrHostChanged)

	_, err = d.PinHostKey("missing", "198.51.100.7:22", "SHA256:x")
	require.ErrorIs(t, err, ErrHostNotFound)
}

func TestPinHostKeyConcurrentFirstConnectionsAgree(t *testing.T) {
	db := setupHostDB(t)
	insertHost(t, db, "storage", "198.51.100.7", "direct", 22, password)
	d := NewHostDAO(db, testKey)
	const workers = 8
	results := make(chan string, workers)
	var group sync.WaitGroup
	for i := range workers {
		group.Add(1)
		go func() {
			defer group.Done()
			pinned, err := d.PinHostKey("storage", "198.51.100.7:22", "SHA256:key"+string(rune('a'+i)))
			if err == nil {
				results <- pinned
			}
		}()
	}
	group.Wait()
	close(results)
	seen := map[string]bool{}
	for pinned := range results {
		seen[pinned] = true
	}
	assert.Len(t, seen, 1, "并发首次连接只信任一个指纹")
}
