package bootstrap

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config 是 app.yaml（日志中心设计 6.1）。部署渲染改写 data_dir，其余是拍板的默认值，手工调整用 moox.toml 的 [overrides]。
type Config struct {
	// DataDir 是数据目录：partitions/ 放日志，data-format 是部署预检比对的格式记录。
	DataDir string `yaml:"data_dir"`
	// RetentionDays 是保留天数。
	RetentionDays int `yaml:"retention_days"`
	// MaxDiskBytes 是磁盘上限（字节）。
	MaxDiskBytes int64 `yaml:"max_disk_bytes"`
	// FlushInterval 是落盘间隔。
	FlushInterval time.Duration `yaml:"flush_interval"`
	// QueryTimeout 是单个查询的时限（含排队等待）。
	QueryTimeout time.Duration `yaml:"query_timeout"`
	// QueryMemoryBytes 是单个查询暂存结果的内存上限（字节）。
	QueryMemoryBytes int64 `yaml:"query_memory_bytes"`
	// MaxConcurrentQueries 是同时执行的查询数。
	MaxConcurrentQueries int `yaml:"max_concurrent_queries"`
}

// maxFlushInterval 是落盘间隔的上限：Ingest 的调用时限是 10 秒（服务目录 timeout_ms），落盘之后才回成功，间隔要远小于它。
const maxFlushInterval = 5 * time.Second

// LoadConfig 读取并校验 app.yaml：未知字段、多个 YAML 文档、缺项都拒绝（参数都写在模板里，[overrides] 只能改已有的键）。
func LoadConfig(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("读取配置 %s 失败：%w", path, err)
	}
	var cfg Config
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("解析配置 %s 失败：%w", path, err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("配置 %s 只能有一个 YAML 文档", path)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, fmt.Errorf("配置 %s 不合法：%w", path, err)
	}
	return cfg, nil
}

// Validate 校验各参数都已填写且在合理范围内。
func (c Config) Validate() error {
	var errs []error
	if strings.TrimSpace(c.DataDir) == "" {
		errs = append(errs, errors.New("data_dir 必填"))
	}
	if c.RetentionDays < 1 {
		errs = append(errs, errors.New("retention_days 至少为 1"))
	}
	if c.MaxDiskBytes <= 0 {
		errs = append(errs, errors.New("max_disk_bytes 必须大于 0"))
	}
	if c.FlushInterval <= 0 || c.FlushInterval > maxFlushInterval {
		errs = append(errs, fmt.Errorf("flush_interval 必须大于 0 且不超过 %s", maxFlushInterval))
	}
	if c.QueryTimeout <= 0 {
		errs = append(errs, errors.New("query_timeout 必须大于 0"))
	}
	if c.QueryMemoryBytes <= 0 {
		errs = append(errs, errors.New("query_memory_bytes 必须大于 0"))
	}
	if c.MaxConcurrentQueries < 1 {
		errs = append(errs, errors.New("max_concurrent_queries 至少为 1"))
	}
	return errors.Join(errs...)
}
