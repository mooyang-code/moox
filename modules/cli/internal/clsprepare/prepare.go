package clsprepare

import (
	"context"
	"fmt"
	"strings"

	adminpb "github.com/mooyang-code/moox/modules/admin/proto/admingen"
	collectorpb "github.com/mooyang-code/moox/modules/collector/proto/collectorgen"
	"github.com/mooyang-code/moox/packages/tencentcls"
	"github.com/mooyang-code/moox/packages/tencentenv"
)

const (
	Region              = "ap-guangzhou"
	LogsetName          = "moox"
	TopicName           = "moox-application"
	Host                = Region + ".cls.tencentyun.com"
	RetentionDays int64 = 2
	Partitions    int64 = 1
)

type AccountSource interface {
	ListCloudAccounts(context.Context, string) ([]*collectorpb.CloudAccount, error)
	GetSecretValue(context.Context, string) (*adminpb.SecretMaterial, error)
}

type Factory func(secretID, secretKey string) (tencentcls.API, error)

type Result struct {
	AccountID     string `json:"account_id"`
	Region        string `json:"region"`
	Host          string `json:"host"`
	LogsetID      string `json:"logset_id"`
	TopicID       string `json:"topic_id"`
	ServiceOpened bool   `json:"service_opened"`
	LogsetCreated bool   `json:"logset_created"`
	TopicCreated  bool   `json:"topic_created"`
	IndexCreated  bool   `json:"index_created"`
	// IndexFieldsChanged 表示这次补齐了采集日志字段的键值索引。
	IndexFieldsChanged bool `json:"index_fields_changed"`
}

// Provision 幂等开通 CLS（服务、日志集、主题、索引字段），不写任何凭证文件：系统初始化用它保证日志服务开箱可用。
// retentionDays 是新建日志主题时的保留天数（来自配置的 [logging] retention_days），不大于 0 时用默认值。
func Provision(ctx context.Context, source AccountSource, factory Factory, cloudAccountID string, retentionDays int64) (Result, error) {
	if retentionDays <= 0 {
		retentionDays = RetentionDays
	}
	if source == nil {
		return Result{}, fmt.Errorf("account source is required")
	}
	if factory == nil {
		return Result{}, fmt.Errorf("CLS factory is required")
	}

	accounts, err := source.ListCloudAccounts(ctx, "tencent")
	if err != nil {
		return Result{}, fmt.Errorf("list Tencent cloud accounts: %w", err)
	}
	account, err := selectAccount(accounts, cloudAccountID)
	if err != nil {
		return Result{}, err
	}
	secret, err := source.GetSecretValue(ctx, account.GetCredentialSecretId())
	if err != nil {
		return Result{}, fmt.Errorf("reveal cloud account %q: %w", account.GetAccountId(), err)
	}
	if secret == nil || account.GetCredentialSecretId() == "" {
		return Result{}, fmt.Errorf("cloud account %q returned incomplete Tencent credentials", account.GetAccountId())
	}
	if secret.GetProvider() != "tencent" || secret.GetCategory() != "cloud" || secret.GetStatus() != "active" ||
		strings.TrimSpace(secret.GetKeyId()) == "" || strings.TrimSpace(secret.GetSecretValue()) == "" {
		return Result{}, fmt.Errorf("cloud account %q returned incomplete Tencent credentials", account.GetAccountId())
	}

	api, err := factory(secret.GetKeyId(), secret.GetSecretValue())
	if err != nil {
		return Result{}, fmt.Errorf("create CLS client: %w", err)
	}
	resources, err := tencentcls.Bootstrap(ctx, api, tencentcls.BootstrapOptions{
		LogsetName: LogsetName, TopicName: TopicName, RetentionDays: retentionDays, Partitions: Partitions,
		IndexFields: tencentenv.MarketFetchLogIndexFields,
	})
	if err != nil {
		return Result{}, fmt.Errorf("prepare fixed CLS resources: %w", err)
	}
	return Result{
		AccountID: account.GetAccountId(), Region: Region, Host: Host,
		LogsetID: resources.LogsetID, TopicID: resources.TopicID,
		ServiceOpened: resources.ServiceOpened, LogsetCreated: resources.LogsetCreated,
		TopicCreated: resources.TopicCreated, IndexCreated: resources.IndexCreated, IndexFieldsChanged: resources.IndexFieldsChanged,
	}, nil
}

func selectAccount(accounts []*collectorpb.CloudAccount, requested string) (*collectorpb.CloudAccount, error) {
	requested = strings.TrimSpace(requested)
	for _, account := range accounts {
		if account.GetProvider() != "tencent" {
			continue
		}
		if requested == "" || account.GetAccountId() == requested {
			return account, nil
		}
	}
	if requested != "" {
		return nil, fmt.Errorf("cloud account %q not found", requested)
	}
	return nil, fmt.Errorf("no Tencent cloud account is configured")
}
