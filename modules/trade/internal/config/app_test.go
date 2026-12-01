package config

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDefaultConfigContainsOnlyRuntimeInputs(t *testing.T) {
	cfg := DefaultConfig()
	assert.False(t, cfg.Runtime.LiveTradingEnabled)
	assert.Equal(t, "./data/moox_trade.db", cfg.Database.Path)
	assert.Equal(t, "trade", cfg.GatewayClient.Caller)
	assert.True(t, cfg.EventBus.Enabled)
	assert.Equal(t, 0.15, cfg.Portfolio.DrawdownWarningThreshold)
	assert.Equal(t, 0.30, cfg.Portfolio.ConcentrationWarningThreshold)
}

func TestValidate_PortfolioThresholds(t *testing.T) {
	for _, tc := range []struct {
		name string
		dd   float64
		conc float64
		ok   bool
	}{
		{"valid defaults", 0.15, 0.30, true},
		{"valid upper bounds", 1.0, 10.0, true},
		{"valid leveraged concentration", 0.50, 2.0, true},
		{"zero drawdown", 0, 0.30, false},
		{"negative drawdown", -0.1, 0.30, false},
		{"drawdown over 1", 1.1, 0.30, false},
		{"NaN drawdown", math.NaN(), 0.30, false},
		{"Inf drawdown", math.Inf(1), 0.30, false},
		{"zero concentration", 0.15, 0, false},
		{"negative concentration", 0.15, -0.5, false},
		{"concentration over 10", 0.15, 10.1, false},
		{"NaN concentration", 0.15, math.NaN(), false},
		{"Inf concentration", 0.15, math.Inf(1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Database.Path = filepath.Join(t.TempDir(), "trade.db")
			cfg.EventBus.Enabled = false
			cfg.Portfolio.DrawdownWarningThreshold = tc.dd
			cfg.Portfolio.ConcentrationWarningThreshold = tc.conc
			err := cfg.Validate()
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}

	// 局部覆盖 portfolio 字段时，未指定的另一阈值应保持默认值。
	dir := t.TempDir()
	path := filepath.Join(dir, "app.yaml")
	require.NoError(t, os.WriteFile(path, []byte("database:\n  path: "+filepath.Join(dir, "t.db")+"\neventbus:\n  enabled: false\nportfolio:\n  drawdown_warning_threshold: 0.25\n"), 0o644))
	loaded, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, 0.25, loaded.Portfolio.DrawdownWarningThreshold)
	assert.Equal(t, 0.30, loaded.Portfolio.ConcentrationWarningThreshold)
}

func TestLoad_FromValidYAML_ShouldApplyAndValidate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
database:
  path: `+filepath.Join(dir, "data", "trade.db")+`
eventbus:
  enabled: false
`), 0o644))

	cfg, err := Load(path)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "data", "trade.db"), cfg.Database.Path)
}

func TestLoadRequiresExistingConfiguration(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "missing.yaml"))
	require.Error(t, err)
	_, err = DefaultConfig().OpenGateway(nil)
	require.Error(t, err)
}

func TestValidate_EventBusEnabledWithoutURLs_ShouldFail(t *testing.T) {
	cfg := DefaultConfig()
	cfg.EventBus.URLs = nil
	err := cfg.Validate()
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "eventbus urls are required")
}

func TestValidate_EventBusDisabled_ShouldPass(t *testing.T) {
	cfg := DefaultConfig()
	cfg.EventBus.Enabled = false
	require.NoError(t, cfg.Validate())
}

func TestApplyEnv_OverridesBusinessFields(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "env.db")
	t.Setenv("MOOX_TRADE_DB_PATH", dbPath)
	t.Setenv("MOOX_TRADE_LIVE_TRADING_ENABLED", "true")
	t.Setenv("MOOX_TRADE_ADMIN_URL", "http://127.0.0.1:18080")
	t.Setenv("MOOX_GATEWAY_SERVICE_KEY_ID", "env-ak")
	t.Setenv("MOOX_GATEWAY_SERVICE_SECRET_KEY", "env-sk")
	t.Setenv("MOOX_GATEWAY_NODE_ID", "gateway-gz-122")

	cfg := DefaultConfig()
	require.NoError(t, cfg.applyEnv())

	assert.Equal(t, dbPath, cfg.Database.Path)
	assert.True(t, cfg.Runtime.LiveTradingEnabled)
	assert.Equal(t, "trade", cfg.GatewayClient.Caller)
}

func TestLoad_InvalidYAML_ShouldReturnParseError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.yaml")
	require.NoError(t, os.WriteFile(path, []byte("database: ["), 0o644))

	_, err := Load(path)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to parse config file")
}

func TestLoad_UnknownLegacyField_ShouldFail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.yaml")
	require.NoError(t, os.WriteFile(path, []byte("sync:\n  enabled: true\n"), 0o644))

	_, err := Load(path)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "field sync not found")
}

func TestLoadRejectsInvalidLiveTradingEnvironment(t *testing.T) {
	t.Setenv("MOOX_TRADE_LIVE_TRADING_ENABLED", "sometimes")
	path := filepath.Join(t.TempDir(), "app.yaml")
	require.NoError(t, os.WriteFile(path, []byte("{}\n"), 0o600))
	_, err := Load(path)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "MOOX_TRADE_LIVE_TRADING_ENABLED")
}

func TestValidate_WithoutDatabasePath_ShouldFail(t *testing.T) {
	cfg := DefaultConfig()
	cfg.EventBus.Enabled = false
	cfg.Database.Path = ""

	err := cfg.Validate()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "database path is required")
}

func TestValidate_EventBusEnabledWithoutConsumer_ShouldFail(t *testing.T) {
	cfg := DefaultConfig()
	cfg.EventBus.TargetConsumer = ""

	err := cfg.Validate()

	require.Error(t, err)
	assert.Contains(t, err.Error(), "eventbus target consumer is required")
}

func TestGatewayIdentityAndStrictConfiguration(t *testing.T) {
	for _, body := range []string{
		"gateway_client:\n  caller: admin\n",
		"gateway_client:\n  caller: trade\n  caller: admin\n",
		"gateway_client:\n  unknown: true\n",
		"{}\n---\n{}\n",
		"service_auth:\n  caller: old\n",
	} {
		t.Run(body, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "app.yaml")
			require.NoError(t, os.WriteFile(path, []byte(body), 0600))
			_, err := Load(path)
			require.Error(t, err)
		})
	}
	cfg := DefaultConfig()
	_, err := cfg.OpenGateway(nil)
	require.Error(t, err)
}

func TestLoadRejectsRetiredDNSResolverConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.yaml")
	require.NoError(t, os.WriteFile(path, []byte("dns_resolver: {enabled: true}\n"), 0600))
	_, err := Load(path)
	require.ErrorContains(t, err, "dns_resolver")
}
