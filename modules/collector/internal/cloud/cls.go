package cloud

// 本文件让 Collector 在创建或更新 SCF 采集函数时自动带上日志服务（CLS）配置：
// 首次使用时幂等开通 CLS（服务、日志集、主题、采集日志字段索引），再把上报所需的环境变量补进函数环境。
// 整个过程对用户无感知，任何失败都只记日志，绝不阻断函数的创建与更新。

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mooyang-code/moox/packages/tencentcls"
	"github.com/mooyang-code/moox/packages/tencentenv"
	"trpc.group/trpc-go/trpc-go/log"
)

// CLSConfig 是 CLS 开通与下发的配置。
type CLSConfig struct {
	// Enabled 为 false 时完全不介入函数环境。
	Enabled bool `yaml:"enabled"`
	// Region 是 CLS 资源所在地域（日志集与主题固定在这里创建）。
	Region string `yaml:"region"`
	// APIEndpoint 是 CLS 管理接口地址。
	APIEndpoint string `yaml:"api_endpoint"`
	// IngestEndpoint 是函数上报日志用的写入地址（函数经公网出口访问）。
	IngestEndpoint string `yaml:"ingest_endpoint"`
	LogsetName     string `yaml:"logset_name"`
	TopicName      string `yaml:"topic_name"`
	RetentionDays  int64  `yaml:"retention_days"`
	Partitions     int64  `yaml:"partitions"`
	// TimeoutMS 是函数单次上报 CLS 的超时。
	TimeoutMS int `yaml:"timeout_ms"`
	// WriterSecretID 与 WriterSecretKeyFile 指定函数上报日志使用的专用凭证（建议是只有该主题写入权限的子账号密钥）。
	// 两者都为空时退回使用云账号的管理密钥（仍能工作，但函数环境泄露会扩大到云资源控制面），并记一次告警。
	WriterSecretID      string `yaml:"writer_secret_id"`
	WriterSecretKeyFile string `yaml:"writer_secret_key_file"`
}

// DefaultCLSConfig 返回默认配置：开启，沿用 moox-cli 初始化使用的固定日志集与主题名。
func DefaultCLSConfig() CLSConfig {
	return CLSConfig{
		Enabled: true, Region: "ap-guangzhou", APIEndpoint: "cls.tencentcloudapi.com", IngestEndpoint: "ap-guangzhou.cls.tencentcs.com",
		LogsetName: "moox", TopicName: "moox-application", RetentionDays: 2, Partitions: 1, TimeoutMS: 3000,
	}
}

// Validate 校验启用时的配置完整性。
func (c CLSConfig) Validate() error {
	if !c.Enabled {
		return nil
	}
	for name, value := range map[string]string{"region": c.Region, "api_endpoint": c.APIEndpoint, "ingest_endpoint": c.IngestEndpoint, "logset_name": c.LogsetName, "topic_name": c.TopicName} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("cls.%s is required when cls is enabled", name)
		}
	}
	if c.TimeoutMS < 100 || c.TimeoutMS > 3000 {
		return fmt.Errorf("cls.timeout_ms must be between 100 and 3000")
	}
	if (strings.TrimSpace(c.WriterSecretID) == "") != (strings.TrimSpace(c.WriterSecretKeyFile) == "") {
		return fmt.Errorf("cls.writer_secret_id and cls.writer_secret_key_file must be set together")
	}
	return nil
}

// writer 返回函数上报使用的凭证：配置了专用写入凭证就用它，否则退回云账号管理密钥。
func (p *CLSProvisioner) writer(management Credential) (Credential, error) {
	id, file := strings.TrimSpace(p.cfg.WriterSecretID), strings.TrimSpace(p.cfg.WriterSecretKeyFile)
	if id == "" {
		p.warnOnce.Do(func() {
			log.Warnf("collector cls: functions report with the cloud account management key; configure cls.writer_secret_id and cls.writer_secret_key_file with a CLS write-only key")
		})
		return management, nil
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return Credential{}, fmt.Errorf("read cls writer secret key file failed")
	}
	key := strings.TrimSpace(string(raw))
	if key == "" {
		return Credential{}, fmt.Errorf("cls writer secret key file is empty")
	}
	return Credential{SecretID: id, SecretKey: key}, nil
}

// CLSFactory 用云账号密钥创建 CLS 管理客户端。
type CLSFactory func(credential Credential, region, endpoint string) (tencentcls.API, error)

// DefaultCLSFactory 使用腾讯云 SDK。
func DefaultCLSFactory(credential Credential, region, endpoint string) (tencentcls.API, error) {
	return tencentcls.NewSDKAPI(tencentcls.SDKOptions{SecretID: credential.SecretID, SecretKey: credential.SecretKey, Region: region, Endpoint: endpoint})
}

type clsSettings struct {
	logsetID, topicID string
	resolvedAt        time.Time
}

// CLSProvisioner 缓存每个云账号的 CLS 资源，并把上报环境补进函数环境。
type CLSProvisioner struct {
	cfg     CLSConfig
	factory CLSFactory
	now     func() time.Time

	warnOnce sync.Once
	mu       sync.Mutex
	accounts map[string]*clsAccountEntry
}

// clsAccountEntry 让开通按云账号串行：同一账号的并发请求合并，不同账号互不等待。
type clsAccountEntry struct {
	// sem 是容量为 1 的信号量（可取消的互斥）：等待者可以随调用方的取消或超时退出，不会被慢开通拖住。
	sem   chan struct{}
	value clsSettings
	set   bool
}

const (
	clsCacheTTL         = 10 * time.Minute
	clsProvisionTimeout = 60 * time.Second
	// clsFailureBackoff 是开通失败后的退避：期间不再重试，避免每次创建函数都重复打云接口。
	clsFailureBackoff = 2 * time.Minute
)

// New 创建 CLSProvisioner；配置未启用时返回的实例对 Apply 恒为空操作。
func NewCLSProvisioner(cfg CLSConfig, factory CLSFactory) *CLSProvisioner {
	if factory == nil {
		factory = DefaultCLSFactory
	}
	return &CLSProvisioner{cfg: cfg, factory: factory, now: time.Now, accounts: map[string]*clsAccountEntry{}}
}

// Apply 在 environment 里补齐 CLS 上报环境，返回是否有改动。已声明 MOOX_CLS_ENABLED 的环境（运维手工指定）原样保留。
// 开通失败只记日志并返回 false。
func (p *CLSProvisioner) Apply(ctx context.Context, accountID string, credential Credential, environment map[string]string) bool {
	if p == nil || !p.cfg.Enabled || environment == nil {
		return false
	}
	if strings.TrimSpace(environment["MOOX_CLS_ENABLED"]) != "" {
		return false
	}
	resolved, err := p.resolve(ctx, accountID, credential)
	if err != nil {
		log.WarnContextf(ctx, "collector cls provision skipped account=%s: %v", accountID, err)
		return false
	}
	writer, err := p.writer(credential)
	if err != nil {
		log.WarnContextf(ctx, "collector cls skipped account=%s: %v", accountID, err)
		return false
	}
	environment["MOOX_CLS_ENABLED"] = "true"
	environment["MOOX_CLS_ENDPOINT"] = p.cfg.IngestEndpoint
	environment["MOOX_CLS_LOGSET_ID"] = resolved.logsetID
	environment["MOOX_CLS_TOPIC_ID"] = resolved.topicID
	environment["MOOX_CLS_SECRET_ID"] = writer.SecretID
	environment["MOOX_CLS_SECRET_KEY"] = writer.SecretKey
	environment["MOOX_CLS_TIMEOUT_MS"] = strconv.Itoa(p.cfg.TimeoutMS)
	return true
}

func (p *CLSProvisioner) entry(accountID string) *clsAccountEntry {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry, ok := p.accounts[accountID]
	if !ok {
		entry = &clsAccountEntry{sem: make(chan struct{}, 1)}
		p.accounts[accountID] = entry
	}
	return entry
}

func (p *CLSProvisioner) resolve(ctx context.Context, accountID string, credential Credential) (clsSettings, error) {
	entry := p.entry(accountID)
	select {
	case entry.sem <- struct{}{}:
		defer func() { <-entry.sem }()
	case <-ctx.Done():
		return clsSettings{}, fmt.Errorf("cls provisioning canceled while waiting")
	}
	if err := ctx.Err(); err != nil {
		return clsSettings{}, fmt.Errorf("cls provisioning canceled")
	}
	if entry.set && p.now().Sub(entry.value.resolvedAt) < clsCacheTTL {
		if entry.value.topicID == "" {
			return clsSettings{}, fmt.Errorf("cls provisioning failed recently; retrying later")
		}
		return entry.value, nil
	}
	// 开通尊重调用方的取消与截止时间（最长 clsProvisionTimeout）：调用方放弃后不再占着账号锁。
	provisionCtx, cancel := context.WithTimeout(ctx, clsProvisionTimeout)
	defer cancel()
	api, err := p.factory(credential, p.cfg.Region, p.cfg.APIEndpoint)
	if err != nil {
		return p.remember(entry, clsSettings{}, fmt.Errorf("create cls client failed"))
	}
	result, err := tencentcls.Bootstrap(provisionCtx, api, tencentcls.BootstrapOptions{
		LogsetName: p.cfg.LogsetName, TopicName: p.cfg.TopicName, RetentionDays: p.cfg.RetentionDays, Partitions: p.cfg.Partitions,
		IndexFields: tencentenv.MarketFetchLogIndexFields,
	})
	if err != nil {
		if ctx.Err() != nil {
			// 调用方取消不算开通失败，不进入退避。
			return clsSettings{}, fmt.Errorf("cls provisioning canceled")
		}
		// SDK 与 HTTP 错误可能带出密钥相关信息：只记录操作，不记录错误文本。
		return p.remember(entry, clsSettings{}, fmt.Errorf("prepare cls resources failed"))
	}
	if result.LogsetCreated || result.TopicCreated || result.IndexFieldsChanged {
		log.InfoContextf(ctx, "collector cls provisioned account=%s logset=%s topic=%s created_logset=%t created_topic=%t index_fields_changed=%t",
			accountID, result.LogsetID, result.TopicID, result.LogsetCreated, result.TopicCreated, result.IndexFieldsChanged)
	}
	return p.remember(entry, clsSettings{logsetID: result.LogsetID, topicID: result.TopicID}, nil)
}

// remember 缓存结果；失败时缓存一个空结果用于退避。
func (p *CLSProvisioner) remember(entry *clsAccountEntry, value clsSettings, err error) (clsSettings, error) {
	value.resolvedAt = p.now()
	if err != nil {
		// 退避：把时间戳提前，使空结果的有效期等于 clsFailureBackoff。
		value.resolvedAt = p.now().Add(clsFailureBackoff - clsCacheTTL)
	}
	entry.value, entry.set = value, true
	return value, err
}
