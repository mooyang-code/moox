package topology

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNeedsTencentCloud(t *testing.T) {
	parse := func(text string) Config {
		t.Helper()
		cfg, err := Parse([]byte(text))
		require.NoError(t, err)
		return cfg
	}
	single := `[hosts.control]
address = "192.168.1.20"
ssh = { port = 22, username = "ubuntu" }

[deployments]
control = ["admin", "eventbus", "collector", "factor-mgr", "archive-mgr", "storage-primary", "storage-view"]
`
	cfg := parse(single)
	assert.False(t, cfg.NeedsTencentCloud(), "只有一台自备机器、没开云函数：不需要腾讯云")

	tencent := parse(`[hosts.control]
address = "203.0.113.8"
provider = "tencent"
ssh = { port = 22, username = "ubuntu" }

[deployments]
control = ["admin", "eventbus", "collector", "factor-mgr", "archive-mgr", "storage-primary", "storage-view"]
`)
	assert.True(t, tencent.NeedsTencentCloud(), "有腾讯云主机")

	disabled := parse(`[hosts.control]
address = "192.168.1.20"
ssh = { port = 22, username = "ubuntu" }

[hosts.old]
address = "203.0.113.9"
provider = "tencent"
enabled = false
ssh = { port = 22, username = "ubuntu" }

[deployments]
control = ["admin", "eventbus", "collector", "factor-mgr", "archive-mgr", "storage-primary", "storage-view"]
old = []
`)
	assert.False(t, disabled.NeedsTencentCloud(), "停用的腾讯云主机不算")
}

func TestParseSecretsTencentCloudPairOptional(t *testing.T) {
	admin := "[admin]\nusername = \"admin\"\npassword = \"admin-test-password\"\n"

	secrets, err := ParseSecrets([]byte(admin))
	require.NoError(t, err, "腾讯云密钥整对留空可以")
	assert.False(t, secrets.HasTencentCloud())

	secrets, err = ParseSecrets([]byte(admin + "\n[tencent_cloud]\nsecret_id = \"\"\nsecret_key = \"\"\n"))
	require.NoError(t, err)
	assert.False(t, secrets.HasTencentCloud())

	_, err = ParseSecrets([]byte(admin + "\n[tencent_cloud]\nsecret_id = \"AKID-x\"\nsecret_key = \"\"\n"))
	require.ErrorContains(t, err, "tencent_cloud.secret_key is required")
	_, err = ParseSecrets([]byte(admin + "\n[tencent_cloud]\nsecret_id = \"\"\nsecret_key = \"sk\"\n"))
	require.ErrorContains(t, err, "tencent_cloud.secret_id is required")

	secrets, err = ParseSecrets([]byte(admin + "\n[tencent_cloud]\nsecret_id = \"AKID-x\"\nsecret_key = \"sk\"\n"))
	require.NoError(t, err)
	assert.True(t, secrets.HasTencentCloud())
}
