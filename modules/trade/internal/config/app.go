// Package config 提供 Trade 模块的应用配置加载。
//
// Trade 模块使用独立的 SQLite 库（账户域 + 交易域同库）。
// trpc_go.yaml 由 trpc-go 运行时自动加载，本包只加载业务侧 app.yaml。
package config

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"

	"github.com/mooyang-code/moox/packages/events"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"gopkg.in/yaml.v3"
)

// AppConfig Trade 应用配置。
type AppConfig struct {
	Database      DatabaseConfig           `yaml:"database"`
	GatewayClient gatewayclient.FileConfig `yaml:"gateway_client"`
	sourcePath    string                   `yaml:"-"`
	EventBus      EventBusConfig           `yaml:"eventbus"`
	Runtime       RuntimeConfig            `yaml:"runtime"`
	Portfolio     PortfolioConfig          `yaml:"portfolio"`
}

// PortfolioConfig 保存组合绩效与日报的全局标记阈值（设计 5.4 节，全局各一个值）。
type PortfolioConfig struct {
	// DrawdownWarningThreshold 是当前回撤超过该比例时在页面与资产日报中标出的阈值，默认 0.15，取值 (0, 1]。
	DrawdownWarningThreshold float64 `yaml:"drawdown_warning_threshold"`
	// ConcentrationWarningThreshold 是单个标的净敞口绝对值占总权益超过该比例时的集中度标记阈值，默认 0.30，取值 (0, 10]。
	ConcentrationWarningThreshold float64 `yaml:"concentration_warning_threshold"`
}

// DatabaseConfig 数据库配置（当前仅支持 sqlite）。
type DatabaseConfig struct {
	Path string `yaml:"path"`
}

// RuntimeConfig contains process-local execution settings.
type RuntimeConfig struct {
	LiveTradingEnabled bool `yaml:"live_trading_enabled"`
	// BalanceDifferenceThreshold 是余额同步时本地与交易所余额允许的最大相对差异（默认 0.05），超过就上报关注项 balance_sync_failing。
	BalanceDifferenceThreshold float64 `yaml:"balance_difference_threshold"`
}

type EventBusConfig struct {
	Enabled        bool     `yaml:"enabled"`
	URLs           []string `yaml:"urls"`
	CredentialFile string   `yaml:"credential_file"`
	TargetConsumer string   `yaml:"-"`
	DelistConsumer string   `yaml:"-"`
}

var (
	TargetConsumer = events.TradeTargetConsumer.Name()
	DelistConsumer = events.TradeDelistConsumer.Name()
)

// DefaultConfig 返回默认配置。
func DefaultConfig() *AppConfig {
	return &AppConfig{
		Database: DatabaseConfig{
			Path: "./data/moox_trade.db",
		},
		Runtime: RuntimeConfig{BalanceDifferenceThreshold: 0.05},
		Portfolio: PortfolioConfig{
			DrawdownWarningThreshold:      0.15,
			ConcentrationWarningThreshold: 0.30,
		},
		GatewayClient: gatewayclient.FileConfig{Caller: "trade", KeyFile: "../../secrets/host.key"},
		EventBus:      EventBusConfig{Enabled: true, URLs: []string{"nats://127.0.0.1:4222"}, TargetConsumer: TargetConsumer, DelistConsumer: DelistConsumer},
	}
}

// Load 从文件加载配置，叠加默认值与环境变量覆盖。
func Load(configPath string) (*AppConfig, error) {
	cfg := DefaultConfig()
	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}
	cfg.sourcePath = configPath
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config file: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("trade config must contain exactly one YAML document")
	}
	if err := cfg.applyEnv(); err != nil {
		return nil, fmt.Errorf("invalid environment: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	return cfg, nil
}

func (c *AppConfig) applyEnv() error {
	if v := os.Getenv("MOOX_TRADE_DB_PATH"); v != "" {
		c.Database.Path = v
	}
	if v := os.Getenv("MOOX_TRADE_LIVE_TRADING_ENABLED"); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf(
				"MOOX_TRADE_LIVE_TRADING_ENABLED must be true or false: %w",
				err,
			)
		}
		c.Runtime.LiveTradingEnabled = enabled
	}
	return nil
}

// Validate 校验配置并创建所需目录。
func (c *AppConfig) Validate() error {
	if c == nil {
		return fmt.Errorf("trade config is required")
	}
	if c.GatewayClient.Caller != "trade" {
		return fmt.Errorf("gateway_client.caller must be trade")
	}
	if err := c.GatewayClient.Validate(); err != nil {
		return err
	}
	if c.Runtime.BalanceDifferenceThreshold <= 0 || c.Runtime.BalanceDifferenceThreshold > 1 {
		return fmt.Errorf("runtime.balance_difference_threshold 必须在 (0, 1] 之间")
	}
	if math.IsNaN(c.Portfolio.DrawdownWarningThreshold) || math.IsInf(c.Portfolio.DrawdownWarningThreshold, 0) ||
		c.Portfolio.DrawdownWarningThreshold <= 0 || c.Portfolio.DrawdownWarningThreshold > 1 {
		return fmt.Errorf("portfolio.drawdown_warning_threshold 必须在 (0, 1] 之间")
	}
	if math.IsNaN(c.Portfolio.ConcentrationWarningThreshold) || math.IsInf(c.Portfolio.ConcentrationWarningThreshold, 0) ||
		c.Portfolio.ConcentrationWarningThreshold <= 0 || c.Portfolio.ConcentrationWarningThreshold > 10 {
		return fmt.Errorf("portfolio.concentration_warning_threshold 必须在 (0, 10] 之间")
	}
	if c.Database.Path == "" {
		return fmt.Errorf("database path is required")
	}
	dir := filepath.Dir(c.Database.Path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("failed to create database directory: %w", err)
	}
	if c.EventBus.Enabled {
		if len(c.EventBus.URLs) == 0 {
			return fmt.Errorf("eventbus urls are required")
		}
		if c.EventBus.TargetConsumer == "" {
			return fmt.Errorf("eventbus target consumer is required")
		}
		if c.EventBus.DelistConsumer == "" {
			return fmt.Errorf("eventbus delist consumer is required")
		}
	}
	return nil
}

// OpenGateway 创建进程级网关客户端：读交易所密钥（SecretMgr）、发资产日报（MonitorMgr）、读三个股票场所的标签成员（Storage Metadata）。
func (c *AppConfig) OpenGateway(onRefreshError func(error)) (*gatewayclient.Client, error) {
	if c == nil || c.sourcePath == "" {
		return nil, fmt.Errorf("trade gateway client requires a loaded module configuration")
	}
	if c.GatewayClient.Caller != "trade" {
		return nil, fmt.Errorf("gateway_client.caller must be trade")
	}
	return c.GatewayClient.OpenInternal(c.sourcePath, filepath.Dir(c.Database.Path), onRefreshError)
}
