// Package domain contains Collector control-plane domain types.
package domain

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/mooyang-code/moox/packages/frequency"
)

const (
	// MaxNoticeGroups 是采集任务可配置的公告关键词分组上限（按序对应 notice_g1～notice_g4）。
	MaxNoticeGroups = 4
	// MaxNoticeGroupsJSONBytes 是 notice_groups 规范序列化后的字节上限（受云函数 4096 字节环境变量约束）。
	MaxNoticeGroupsJSONBytes = 400
)

// CollectParams 描述一条采集或合成任务的持久化参数。
// 任务与标签、结果数据集的关联保存在独立列与关联表中，不重复写进这里。
type CollectParams struct {
	OutputFields []string `json:"output_fields,omitempty"`
	Frequency    string   `json:"frequency,omitempty"`
	// SourceTaskID 是合成的源采集任务；source_dataset_id、source_frequency、source_series_tag 在创建时由源任务推导并定格保存：
	// 保证目标数据集的血缘不可变（源任务切换主来源后不会混入新 series_tag），且源任务被 --keep-result 删除后合成任务与结果清单仍可独立工作。
	SourceTaskID    string `json:"source_task_id,omitempty"`
	SourceDatasetID string `json:"source_dataset_id,omitempty"`
	SourceFrequency string `json:"source_frequency,omitempty"`
	SourceSeriesTag string `json:"source_series_tag,omitempty"`
	TargetFrequency string `json:"target_frequency,omitempty"`
	// SymbolsPerFunction 是定时模式下每个函数负责的标的数；0 表示使用默认值。
	SymbolsPerFunction int `json:"symbols_per_function,omitempty"`
	// AllowedLatenessSeconds 是结果数据集的允许迟到时间；0 表示使用市场 market.yaml 里的默认值。
	AllowedLatenessSeconds int `json:"allowed_lateness_seconds,omitempty"`
	// NoticeGroups 是公告关键词分组（最多 4 组，按序对应 notice_g1～notice_g4）；同空间最多一条任务配置。
	NoticeGroups [][]string `json:"notice_groups,omitempty"`
}

// ParseCollectParams 解析并规范化任务参数 JSON；未知字段与不匹配的字段组合直接报错。
func ParseCollectParams(raw string, dataType string) (*CollectParams, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = "{}"
	}
	var params CollectParams
	decoder := json.NewDecoder(bytes.NewBufferString(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&params); err != nil {
		return nil, fmt.Errorf("parse collect params: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("parse collect params: trailing JSON value")
	}
	if err := validateCollectParamsShape(raw, dataType); err != nil {
		return nil, err
	}
	normalizedGroups, err := ValidateNoticeGroups(params.NoticeGroups)
	if err != nil {
		return nil, fmt.Errorf("parse collect params: %w", err)
	}
	params.NoticeGroups = normalizedGroups
	if err := params.normalize(dataType); err != nil {
		return nil, err
	}
	if err := params.validatePlanOptions(); err != nil {
		return nil, err
	}
	return &params, nil
}

func (p *CollectParams) validatePlanOptions() error {
	if p.SymbolsPerFunction < 0 || p.SymbolsPerFunction > 200 {
		return fmt.Errorf("parse collect params: symbols_per_function must be between 0 and 200")
	}
	if p.AllowedLatenessSeconds != 0 && (p.AllowedLatenessSeconds < 5 || p.AllowedLatenessSeconds > 3600) {
		return fmt.Errorf("parse collect params: allowed_lateness_seconds must be 0 (default) or between 5 and 3600")
	}
	return nil
}

// normalize 规范化参数里的空白、大小写与频率写法：
//   - 合成任务：TargetFrequency 与非空 SourceFrequency 按 frequency.ParseBar 归一，解析失败直接报错；
//   - 直采任务：遇 "@" 拒绝并提示改为合成任务，普通频率沿用 frequency.Parse 归一（非规范值留给 ValidateKline 报错）。
func (p *CollectParams) normalize(dataType string) error {
	p.OutputFields = normalizeOutputFields(p.OutputFields)
	p.Frequency = strings.TrimSpace(p.Frequency)
	p.SourceTaskID = strings.TrimSpace(p.SourceTaskID)
	p.SourceDatasetID = strings.TrimSpace(p.SourceDatasetID)
	p.SourceFrequency = strings.TrimSpace(p.SourceFrequency)
	p.SourceSeriesTag = strings.TrimSpace(p.SourceSeriesTag)
	p.TargetFrequency = strings.TrimSpace(p.TargetFrequency)
	dt := strings.ToLower(strings.TrimSpace(dataType))
	switch dt {
	case "kline_resample":
		if p.SourceFrequency != "" {
			parsed, err := frequency.ParseBar(p.SourceFrequency)
			if err != nil {
				return fmt.Errorf("parse collect params: source_frequency: %w", err)
			}
			p.SourceFrequency = parsed.String()
		}
		parsedTarget, err := frequency.ParseBar(p.TargetFrequency)
		if err != nil {
			return fmt.Errorf("parse collect params: target_frequency: %w", err)
		}
		p.TargetFrequency = parsedTarget.String()
	case DataTypeKline:
		if strings.Contains(p.Frequency, "@") {
			return fmt.Errorf("parse collect params: frequency: %w", ErrOffsetKlineDirectOnly)
		}
		if p.Frequency != "" {
			if parsed, err := frequency.Parse(p.Frequency); err == nil {
				p.Frequency = string(parsed)
			}
		}
	}
	return nil
}

func validateCollectParamsShape(raw string, dataType string) error {
	var values map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil
	}
	resample := strings.EqualFold(strings.TrimSpace(dataType), "kline_resample")
	standardOnly := []string{"frequency", "notice_groups"}
	resampleOnly := []string{"source_task_id", "source_dataset_id", "source_frequency", "source_series_tag", "target_frequency"}
	for _, key := range standardOnly {
		if _, exists := values[key]; exists && resample {
			return fmt.Errorf("parse collect params: field %q is not valid for kline_resample", key)
		}
	}
	for _, key := range resampleOnly {
		if _, exists := values[key]; exists && !resample {
			return fmt.Errorf("parse collect params: field %q is only valid for kline_resample", key)
		}
	}
	return nil
}

// ValidateKline 校验 K 线采集任务的参数。
func (p *CollectParams) ValidateKline() error {
	if p == nil {
		return fmt.Errorf("collect params are required")
	}
	if p.Frequency == "" {
		return fmt.Errorf("frequency is required for kline")
	}
	if _, err := ParseScheduleInterval(p.Frequency); err != nil {
		return fmt.Errorf("frequency: %w", err)
	}
	return nil
}

func normalizeUniqueSorted(items []string) []string {
	seen := make(map[string]struct{}, len(items))
	result := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		result = append(result, item)
	}
	sort.Strings(result)
	return result
}

const (
	// FieldFundingRate 是可选输出字段“资金费率”：只在显式选中时采集与写入，输出字段为空（表示默认字段）时不包含。
	FieldFundingRate = "funding_rate"
	// FieldFundingCount 是可选输出字段“资金费结算次数”：统计本根 K 线 [开始, 收盘) 内有效资金费结算条数，只在显式选中时采集与写入。
	FieldFundingCount = "funding_count"
	// FieldPremiumIndex 是可选输出字段“永续溢价指数”：无量纲比率（可正可负），反映永续相对现货指数的溢价水平，fill=prev。
	FieldPremiumIndex = "premium_index"
	// FieldMarkBasis 是可选输出字段“标记基差”：(close - mark_close) / mark_close，无量纲比率（可正可负），fill=prev。
	FieldMarkBasis = "mark_basis"
	// FieldOpenInterest 是可选输出字段“持仓量（币）”：永续未平仓合约总量（基础币计价，非负），取本根收盘快照，fill=prev。
	FieldOpenInterest = "open_interest"
	// FieldOIValue 是可选输出字段“持仓价值（USD）”：永续未平仓合约名义价值（USD/USDT 计价，非负），取本根收盘快照，fill=prev。
	FieldOIValue = "oi_value"
	// FieldLSAccountRatio 是可选输出字段“全市场多空人数比”：合约全市场多头账户数 / 空头账户数（非负），取本根收盘快照，fill=prev。
	FieldLSAccountRatio = "ls_account_ratio"
	// FieldTopLSAccountRatio 是可选输出字段“大户多空人数比”：大户多头账户数 / 空头账户数（非负），取本根收盘快照，fill=prev。
	FieldTopLSAccountRatio = "top_ls_account_ratio"
	// FieldTopLSPositionRatio 是可选输出字段“大户多空持仓比”：大户多头持仓量 / 空头持仓量（非负），取本根收盘快照，fill=prev。
	FieldTopLSPositionRatio = "top_ls_position_ratio"
	// FieldTakerBuyVolume 是币安专属可选输出字段“主动买入成交量”：基础币数量（非负），随 K 线 REST/WS 内联返回，fill=zero。
	FieldTakerBuyVolume = "taker_buy_volume"
	// FieldTakerBuyQuoteVolume 是币安专属可选输出字段“主动买入成交额”：计价币金额（非负），随 K 线 REST/WS 内联返回，fill=zero。
	FieldTakerBuyQuoteVolume = "taker_buy_quote_volume"
)

// HasOutputField 判断输出字段里是否显式选了 field。
func HasOutputField(fields []string, field string) bool {
	for _, candidate := range fields {
		if strings.EqualFold(strings.TrimSpace(candidate), field) {
			return true
		}
	}
	return false
}

// HasFundingField 判断输出字段里是否显式选了任一资金费附加字段（funding_rate 或 funding_count）。
func HasFundingField(fields []string) bool {
	return HasOutputField(fields, FieldFundingRate) || HasOutputField(fields, FieldFundingCount)
}

// StreamUnsupportedExtraFields 返回输出字段中不支持推送采集（stream）的附加字段列表（按固定顺序）。
// collector-stream 的 WS 推送模式只处理 OHLCV 与资金费缓存，不调用通用 REST FieldSource。
func StreamUnsupportedExtraFields(fields []string) []string {
	var unsupported []string
	for _, field := range []string{
		FieldPremiumIndex, FieldMarkBasis,
		FieldOpenInterest, FieldOIValue,
		FieldLSAccountRatio, FieldTopLSAccountRatio, FieldTopLSPositionRatio,
	} {
		if HasOutputField(fields, field) {
			unsupported = append(unsupported, field)
		}
	}
	return unsupported
}

// SCFUnsupportedExtraFields 返回输出字段中不支持云函数定时拉取（scf）的附加字段列表（按固定顺序）。
// 资金费（无常驻缓存且共用 500/5m 配额）与持仓量/多空比（币安 1000/5m、OKX 5/2s 强 IP 限频）须固定由本地单进程拉取与补采。
func SCFUnsupportedExtraFields(fields []string) []string {
	var unsupported []string
	for _, field := range []string{
		FieldFundingRate, FieldFundingCount,
		FieldOpenInterest, FieldOIValue,
		FieldLSAccountRatio, FieldTopLSAccountRatio, FieldTopLSPositionRatio,
	} {
		if HasOutputField(fields, field) {
			unsupported = append(unsupported, field)
		}
	}
	return unsupported
}

func normalizeOutputFields(fields []string) []string {
	for i := range fields {
		fields[i] = strings.ToLower(strings.TrimSpace(fields[i]))
	}
	return normalizeUniqueSorted(fields)
}

// HasNoticeGroups 判断采集参数是否配置了公告关键词分组。
func (p *CollectParams) HasNoticeGroups() bool {
	return p != nil && len(p.NoticeGroups) > 0
}

// ValidateNoticeGroups 校验并规范化公告关键词分组：最多 4 组、每组至少 1 个非空关键词、规范序列化后不超过 400 字节。
// 保留分组顺序（对应 notice_g1～notice_g4），组内去重并保序。空输入返回 nil, nil。
func ValidateNoticeGroups(groups [][]string) ([][]string, error) {
	if len(groups) == 0 {
		return nil, nil
	}
	if len(groups) > MaxNoticeGroups {
		return nil, fmt.Errorf("notice_groups 最多配置 %d 组，当前 %d 组", MaxNoticeGroups, len(groups))
	}
	normalized := make([][]string, len(groups))
	for i, group := range groups {
		if len(group) == 0 {
			return nil, fmt.Errorf("notice_groups 第 %d 组不能为空", i+1)
		}
		seen := make(map[string]struct{}, len(group))
		clean := make([]string, 0, len(group))
		for _, keyword := range group {
			keyword = strings.TrimSpace(keyword)
			if keyword == "" {
				return nil, fmt.Errorf("notice_groups 第 %d 组包含空关键词", i+1)
			}
			if _, dup := seen[keyword]; dup {
				continue
			}
			seen[keyword] = struct{}{}
			clean = append(clean, keyword)
		}
		normalized[i] = clean
	}
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return nil, fmt.Errorf("marshal notice_groups: %w", err)
	}
	if len(encoded) > MaxNoticeGroupsJSONBytes {
		return nil, fmt.Errorf("notice_groups 序列化后为 %d 字节，超过上限 %d 字节", len(encoded), MaxNoticeGroupsJSONBytes)
	}
	return normalized, nil
}

// CloneNoticeGroups 深拷贝公告关键词分组，空输入返回 nil。
func CloneNoticeGroups(groups [][]string) [][]string {
	if len(groups) == 0 {
		return nil
	}
	cloned := make([][]string, len(groups))
	for i, group := range groups {
		cloned[i] = append([]string(nil), group...)
	}
	return cloned
}
