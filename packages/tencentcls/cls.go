// Package tencentcls 提供腾讯云 CLS 控制面（开通服务、日志集、主题与索引管理）客户端，
// 仅供 Collector 管理端与 CLI 使用，SCF 云函数入口严禁导入。
package tencentcls

import (
	"context"
	"fmt"
	"strings"

	"github.com/mooyang-code/moox/packages/tencentenv"
)

// API is the CLS resource-management subset required by MooX initialization.
type API interface {
	GetService(context.Context) (bool, error)
	OpenService(context.Context) (string, error)
	FindLogset(context.Context, string) (Logset, bool, error)
	CreateLogset(context.Context, string) (Logset, string, error)
	FindTopic(context.Context, string, string) (Topic, bool, error)
	CreateTopic(context.Context, CreateTopicOptions) (Topic, string, error)
	CreateIndex(context.Context, string) (string, error)
	// EnsureIndexFields 幂等地把键值索引字段补齐（保留主题上已有的全部索引配置），返回是否有改动与请求 ID。
	EnsureIndexFields(ctx context.Context, topicID string, fields []tencentenv.CLSIndexField) (bool, string, error)
}

type Logset struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Topic struct {
	ID           string `json:"id"`
	LogsetID     string `json:"logset_id"`
	Name         string `json:"name"`
	IndexEnabled bool   `json:"index_enabled"`
}

type CreateTopicOptions struct {
	LogsetID      string
	Name          string
	RetentionDays int64
	Partitions    int64
}

type BootstrapOptions struct {
	LogsetName    string
	TopicName     string
	RetentionDays int64
	Partitions    int64
	// IndexFields 非空时，主题就绪后补齐这些字段的键值索引，使日志可以按字段检索与 SQL 统计。
	IndexFields []tencentenv.CLSIndexField
}

type BootstrapResult struct {
	ServiceOpened bool `json:"service_opened"`
	LogsetCreated bool `json:"logset_created"`
	TopicCreated  bool `json:"topic_created"`
	IndexCreated  bool `json:"index_created"`
	// IndexFieldsChanged 表示这次补齐了键值索引字段。
	IndexFieldsChanged bool     `json:"index_fields_changed"`
	LogsetID           string   `json:"logset_id"`
	TopicID            string   `json:"topic_id"`
	RequestIDs         []string `json:"request_ids,omitempty"`
}

// ResolveExisting returns fixed CLS resources without creating or changing them.
func ResolveExisting(ctx context.Context, api API, logsetName, topicName string) (BootstrapResult, error) {
	if api == nil {
		return BootstrapResult{}, fmt.Errorf("cls api is required")
	}
	logsetName = strings.TrimSpace(logsetName)
	topicName = strings.TrimSpace(topicName)
	if logsetName == "" || topicName == "" {
		return BootstrapResult{}, fmt.Errorf("CLS logset and topic names are required")
	}

	opened, err := api.GetService(ctx)
	if err != nil {
		return BootstrapResult{}, fmt.Errorf("query CLS service: %w", err)
	}
	if !opened {
		return BootstrapResult{}, fmt.Errorf("CLS service is not open; use the moox skill to create fixed CLS resources before packaging")
	}
	logset, found, err := api.FindLogset(ctx, logsetName)
	if err != nil {
		return BootstrapResult{}, fmt.Errorf("find CLS logset: %w", err)
	}
	if !found || strings.TrimSpace(logset.ID) == "" {
		return BootstrapResult{}, fmt.Errorf("fixed CLS logset %q was not found; use the moox skill to create it before packaging", logsetName)
	}
	topic, found, err := api.FindTopic(ctx, logset.ID, topicName)
	if err != nil {
		return BootstrapResult{}, fmt.Errorf("find CLS topic: %w", err)
	}
	if !found || strings.TrimSpace(topic.ID) == "" {
		return BootstrapResult{}, fmt.Errorf("fixed CLS topic %q/%q was not found; use the moox skill to create it before packaging", logsetName, topicName)
	}
	if !topic.IndexEnabled {
		return BootstrapResult{}, fmt.Errorf("fixed CLS topic %q/%q has no enabled index; use the moox skill to repair it before packaging", logsetName, topicName)
	}
	return BootstrapResult{LogsetID: logset.ID, TopicID: topic.ID}, nil
}

// Bootstrap idempotently opens CLS and prepares one indexed log topic.
func Bootstrap(ctx context.Context, api API, opts BootstrapOptions) (BootstrapResult, error) {
	if api == nil {
		return BootstrapResult{}, fmt.Errorf("cls api is required")
	}
	opts.LogsetName = strings.TrimSpace(opts.LogsetName)
	opts.TopicName = strings.TrimSpace(opts.TopicName)
	if opts.LogsetName == "" || strings.Contains(opts.LogsetName, "|") {
		return BootstrapResult{}, fmt.Errorf("valid logset name is required")
	}
	if opts.TopicName == "" || strings.Contains(opts.TopicName, "|") {
		return BootstrapResult{}, fmt.Errorf("valid topic name is required")
	}
	if opts.RetentionDays < 1 || (opts.RetentionDays > 3600 && opts.RetentionDays != 3640) {
		return BootstrapResult{}, fmt.Errorf("retention days must be 1..3600 or 3640")
	}
	if opts.Partitions < 1 || opts.Partitions > 10 {
		return BootstrapResult{}, fmt.Errorf("partitions must be 1..10")
	}

	var result BootstrapResult
	opened, err := api.GetService(ctx)
	if err != nil {
		return result, fmt.Errorf("query CLS service: %w", err)
	}
	if !opened {
		requestID, err := api.OpenService(ctx)
		if err != nil {
			return result, fmt.Errorf("open CLS service: %w", err)
		}
		result.ServiceOpened = true
		appendRequestID(&result, requestID)
	}

	var requestID string
	logset, found, err := api.FindLogset(ctx, opts.LogsetName)
	if err != nil {
		return result, fmt.Errorf("find CLS logset: %w", err)
	}
	if !found {
		logset, requestID, err = api.CreateLogset(ctx, opts.LogsetName)
		if err != nil {
			return result, fmt.Errorf("create CLS logset: %w", err)
		}
		result.LogsetCreated = true
		appendRequestID(&result, requestID)
	}
	if strings.TrimSpace(logset.ID) == "" {
		return result, fmt.Errorf("CLS logset returned an empty id")
	}
	result.LogsetID = logset.ID

	topic, found, err := api.FindTopic(ctx, logset.ID, opts.TopicName)
	if err != nil {
		return result, fmt.Errorf("find CLS topic: %w", err)
	}
	if !found {
		topic, requestID, err = api.CreateTopic(ctx, CreateTopicOptions{
			LogsetID: logset.ID, Name: opts.TopicName,
			RetentionDays: opts.RetentionDays, Partitions: opts.Partitions,
		})
		if err != nil {
			return result, fmt.Errorf("create CLS topic: %w", err)
		}
		result.TopicCreated = true
		appendRequestID(&result, requestID)
	}
	if strings.TrimSpace(topic.ID) == "" {
		return result, fmt.Errorf("CLS topic returned an empty id")
	}
	result.TopicID = topic.ID
	if !topic.IndexEnabled {
		requestID, err := api.CreateIndex(ctx, topic.ID)
		if err != nil {
			return result, fmt.Errorf("create CLS index: %w", err)
		}
		result.IndexCreated = true
		appendRequestID(&result, requestID)
	}
	if len(opts.IndexFields) > 0 {
		changed, requestID, err := api.EnsureIndexFields(ctx, topic.ID, opts.IndexFields)
		if err != nil {
			return result, fmt.Errorf("ensure CLS index fields: %w", err)
		}
		result.IndexFieldsChanged = changed
		appendRequestID(&result, requestID)
	}
	return result, nil
}

func appendRequestID(result *BootstrapResult, requestID string) {
	if requestID = strings.TrimSpace(requestID); requestID != "" {
		result.RequestIDs = append(result.RequestIDs, requestID)
	}
}
