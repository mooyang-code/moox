package deployenv

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEnvValidate(t *testing.T) {
	t.Setenv("MOOX_SERVICE_NAME", "trade")
	t.Setenv("MOOX_NODE_ID", "trading")
	t.Setenv("MOOX_HOST_KEY_FILE", "/srv/moox/secrets/host.key")
	t.Setenv("MOOX_CA_FILE", "")
	t.Setenv("MOOX_GATEWAY_LOCAL_ADDRESS", "127.0.0.1:11002")
	env := EnvFromOS()
	require.Equal(t, Env{Component: "trade", Host: "trading", HostKeyFile: "/srv/moox/secrets/host.key", LocalAddress: "127.0.0.1:11002"}, env)
	require.EqualError(t, env.Validate(), "缺少环境变量 MOOX_CA_FILE")
	require.EqualError(t, Env{}.Validate(), "缺少环境变量 MOOX_SERVICE_NAME、MOOX_NODE_ID、MOOX_HOST_KEY_FILE、MOOX_CA_FILE")
	env.CAFile = "/srv/moox/secrets/moox-ca.crt"
	require.NoError(t, env.Validate())
}

// 读不到密钥时 Dial 返回错误（不会让进程退出，由调用方重试）。
func TestDialFailsWithoutKey(t *testing.T) {
	dir := t.TempDir()
	_, err := Dial(Env{Component: "trade", Host: "trading", HostKeyFile: filepath.Join(dir, "missing.key"), CAFile: filepath.Join(dir, "ca.crt")})
	require.ErrorContains(t, err, "读本机签名私钥")
}
