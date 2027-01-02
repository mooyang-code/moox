// Package marketfetch 是采集的执行面：Plan 的结构与编解码、取数流水线、周期提交、路由与单次调用的上报，
// 云函数程序与 collector-stream 里跑的就是这一包。它不得引入控制面（fetchplan、调腾讯云的 cloud）与 Collector 的库（store）。
package marketfetch

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/domain"
	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	"github.com/mooyang-code/moox/packages/wirecompress"
)

// PlanEnvName 是承载采集计划的 SCF 环境变量：zstd 字典压缩后再 base64 的 JSON。
const PlanEnvName = "MOOX_MARKET_FETCH_PLAN"

const (
	maxPlanEncodedBytes = 64 << 10
	maxPlanJSONBytes    = 1 << 20
)

// Plan 是 Collector 下发给一个函数的采集计划。函数只认“市场 + 标的 + 频率”，
// 以及结果写到哪些数据集；不知道数据集的规则。
type Plan struct {
	V int `json:"v"`
	// Executor 是计划的执行端：scf 是云函数，stream 是 WS 推送，local 是本地执行端（见 PlanExecutor*）。
	Executor string     `json:"executor"`
	Market   PlanMarket `json:"market"`
	Fetch    PlanFetch  `json:"fetch"`
	// Pairs 是交易对与交易所 symbol 不同的标的（币安永续合约的 pair）：WS 按 pair 订阅、按 symbol 写入。只出现在推送执行端的计划里。
	Pairs    map[string]string `json:"pairs,omitempty"`
	Datasets []PlanDataset     `json:"datasets"`
}

// PlanMarket 描述这个函数服务的市场（现货与合约是不同市场）。
type PlanMarket struct {
	MarketID       string `json:"market_id"`
	InstrumentType string `json:"instrument_type"`
	Provider       string `json:"provider"`
	SourceID       string `json:"source_id"`
	MarketType     string `json:"market_type"`
}

// Key 返回行情市场键 <数据源>-<品种>（如 binance-swap、okx-swap）：计划项名、collector-stream 与本地执行端、
// 指标、连接状态、云函数名都用它区分同一空间里品种相同的不同数据源。
func (m PlanMarket) Key() string { return MarketKey(m.Provider, m.MarketType) }

// MarketKey 拼行情市场键。不用 /：它会进链路号、写入来源与云函数名。数据源与品种都是不含 - 的小写标识。
func MarketKey(provider, marketType string) string {
	return strings.ToLower(strings.TrimSpace(provider)) + "-" + strings.ToLower(strings.TrimSpace(marketType))
}

// ParseMarketKey 把行情市场键拆回数据源与品种（按最后一个 - 拆）；不是这个形式时 ok 为假。
func ParseMarketKey(key string) (provider, marketType string, ok bool) {
	key = strings.ToLower(strings.TrimSpace(key))
	cut := strings.LastIndex(key, "-")
	if cut <= 0 || cut == len(key)-1 {
		return "", "", false
	}
	return key[:cut], key[cut+1:], true
}

// RequestSource 返回计划请求绑定的行情来源。K 线来源按路由分配的（市场，品种）由路由（route.yaml）按标的固定分配到 primary，
// 失败再按候选链回落，请求里不写来源；其余的固定用标签的同步来源。计划本身仍按标签的来源分组，
// 计划内容与哈希不随分配变化。路由文件读不出来时按标签的来源返回，装配流水线时会报出同一个错误。
func (m PlanMarket) RequestSource() (provider, sourceID string) {
	instrumentType := marketdata.InstrumentType(strings.ToLower(strings.TrimSpace(m.InstrumentType)))
	if _, routed, err := RouteFor(m.MarketID, instrumentType); err == nil && routed {
		return "", ""
	}
	return m.Provider, m.SourceID
}

// PlanFetch 是拉取参数，按数据源下发。
type PlanFetch struct {
	Concurrency      int `json:"concurrency"`
	RPS              int `json:"rps"`
	Burst            int `json:"burst"`
	FeedConcurrency  int `json:"feed_concurrency"`
	RequestTimeoutMS int `json:"request_timeout_ms"`
	StorageTimeoutMS int `json:"storage_timeout_ms,omitempty"`
	// NotBeforeMS 是相对收盘的最早取数时刻（毫秒）：函数要等到收盘 + NotBeforeMS 才开始取数（定时器晚到时不再多等），0 表示不等待。
	NotBeforeMS int `json:"not_before_ms,omitempty"`
}

// FeedLimits 是一次取数的限流与超时（计划的 fetch 段），零值字段用数据源默认配置。
type FeedLimits struct {
	RPS              int `json:"rps,omitempty"`
	Burst            int `json:"burst,omitempty"`
	FeedConcurrency  int `json:"feed_concurrency,omitempty"`
	RequestTimeoutMS int `json:"request_timeout_ms,omitempty"`
	StorageTimeoutMS int `json:"storage_timeout_ms,omitempty"`
}

// Limits 返回计划的限流与超时。
func (f PlanFetch) Limits() *FeedLimits {
	return &FeedLimits{RPS: f.RPS, Burst: f.Burst, FeedConcurrency: f.FeedConcurrency, RequestTimeoutMS: f.RequestTimeoutMS, StorageTimeoutMS: f.StorageTimeoutMS}
}

// MinNotBeforeMS、MaxNotBeforeMS 是最早取数时刻的取值范围：小于 0.8 秒没有意义（A 股三个主源收盘后 0.1～0.5 秒就出定稿值），超过 12 秒就挤占了提交与重试的时间。
const (
	MinNotBeforeMS = 800
	MaxNotBeforeMS = 12000
)

// 计划执行端。三种执行端均显式写出，不再用空串表示 SCF。
const (
	PlanExecutorSCF       = "scf"
	PlanExecutorStreaming = "stream"
	PlanExecutorLocal     = "local"
)

// PlanDataset 是一个结果数据集：每个数据集 1～2 份（生效起点、hash、总数、本函数标的与序号）。
type PlanDataset struct {
	DatasetID    string     `json:"dataset_id"`
	Frequency    string     `json:"frequency"`
	LatenessS    int        `json:"lateness_s"`
	OutputFields []string   `json:"output_fields,omitempty"`
	NoticeGroups [][]string `json:"notice_groups,omitempty"`
	Copies       []PlanCopy `json:"copies"`
}

// PlanCopy 是一份完整的数据集快照视图。序号是该标的在整个数据集快照中的连续序号。
type PlanCopy struct {
	From     int64         `json:"from"`
	Hash     string        `json:"hash"`
	Count    uint32        `json:"count"`
	Subjects []PlanSubject `json:"subjects"`
}

// PlanSubject 是函数负责的一个标的及其在数据集快照中的序号。
type PlanSubject struct {
	ID    string `json:"id"`
	Index uint32 `json:"i"`
}

// planDecoder 解压环境变量里的计划：1MB 与计划 JSON 的解码上限一致，在解压过程中生效。
var planDecoder = wirecompress.NewDecoder(wirecompress.UsePlan, maxPlanJSONBytes)

// EncodePlan 把计划编码为环境变量值：JSON 经 zstd 字典压缩再 base64。
func EncodePlan(plan *Plan) (string, error) {
	if err := plan.Validate(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		return "", err
	}
	encoded := base64.StdEncoding.EncodeToString(wirecompress.Encode(wirecompress.UsePlan, raw))
	if len(encoded) > maxPlanEncodedBytes {
		return "", fmt.Errorf("encoded plan is %d bytes, limit %d", len(encoded), maxPlanEncodedBytes)
	}
	return encoded, nil
}

// DecodePlan 解码并校验环境变量值。解码不需要空间：帧头里的字典 ID 决定用哪本字典。
func DecodePlan(encoded string) (*Plan, error) {
	encoded = strings.TrimSpace(encoded)
	if encoded == "" {
		return nil, errors.New("market fetch plan is empty")
	}
	if len(encoded) > maxPlanEncodedBytes {
		return nil, errors.New("market fetch plan exceeds the encoded size limit")
	}
	compressed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("market fetch plan is not valid base64: %w", err)
	}
	raw, err := planDecoder.Decode(compressed)
	if err != nil {
		if errors.Is(err, wirecompress.ErrTooLarge) {
			return nil, errors.New("market fetch plan exceeds the decoded size limit")
		}
		return nil, fmt.Errorf("market fetch plan is not valid zstd: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var plan Plan
	if err := decoder.Decode(&plan); err != nil {
		return nil, fmt.Errorf("decode market fetch plan: %w", err)
	}
	if err := plan.Validate(); err != nil {
		return nil, err
	}
	return &plan, nil
}

// Validate 检查计划的结构与取值范围。
func (p *Plan) Validate() error {
	if p == nil {
		return errors.New("market fetch plan is required")
	}
	if p.V != 1 {
		return fmt.Errorf("unsupported market fetch plan version %d", p.V)
	}
	m := p.Market
	if strings.TrimSpace(m.Provider) == "" || strings.TrimSpace(m.SourceID) == "" || strings.TrimSpace(m.MarketType) == "" || strings.TrimSpace(m.MarketID) == "" {
		return errors.New("plan market requires market_id, provider, source_id and market_type")
	}
	f := p.Fetch
	if f.Concurrency < 1 || f.Concurrency > MaxConcurrency {
		return fmt.Errorf("plan fetch.concurrency must be between 1 and %d", MaxConcurrency)
	}
	if f.RPS < 0 || f.Burst < 0 || f.FeedConcurrency < 0 || f.RequestTimeoutMS < 0 || f.StorageTimeoutMS < 0 {
		return errors.New("plan fetch limits are out of range")
	}
	if f.NotBeforeMS != 0 && (f.NotBeforeMS < MinNotBeforeMS || f.NotBeforeMS > MaxNotBeforeMS) {
		return fmt.Errorf("plan fetch.not_before_ms must be 0 or between %d and %d", MinNotBeforeMS, MaxNotBeforeMS)
	}
	if len(p.Datasets) == 0 {
		return errors.New("plan requires at least one dataset")
	}
	maxItems := MaxPlanItems
	switch p.Executor {
	case PlanExecutorSCF:
	case PlanExecutorStreaming, PlanExecutorLocal:
		maxItems = MaxStreamPlanItems
	default:
		return fmt.Errorf("unsupported plan executor %q", p.Executor)
	}
	seen := make(map[string]struct{}, len(p.Datasets))
	var noticeWindows []noticeGroupWindow
	for index, dataset := range p.Datasets {
		if strings.TrimSpace(dataset.DatasetID) == "" {
			return fmt.Errorf("plan datasets[%d].dataset_id is required", index)
		}
		frequency, err := marketdata.ParseFrequency(dataset.Frequency)
		if err != nil || string(frequency) != dataset.Frequency {
			return fmt.Errorf("plan datasets[%d].frequency must be canonical", index)
		}
		if _, err := domain.ValidateNoticeGroups(dataset.NoticeGroups); err != nil {
			return fmt.Errorf("plan datasets[%d].notice_groups: %w", index, err)
		}
		identity := dataset.DatasetID + "\x00" + dataset.Frequency
		if _, dup := seen[identity]; dup {
			return fmt.Errorf("plan datasets[%d] is duplicated", index)
		}
		seen[identity] = struct{}{}
		// 下限给提交与日志预留时间：拉取只能用到“截止 − 提交预留”之前。
		if dataset.LatenessS < 5 || dataset.LatenessS > 24*3600 {
			return fmt.Errorf("plan datasets[%d].lateness_s must be between 5 and 86400", index)
		}
		if len(dataset.Copies) == 0 || len(dataset.Copies) > 2 {
			return fmt.Errorf("plan datasets[%d] requires one or two copies", index)
		}
		var previous int64
		for copyIndex, copy := range dataset.Copies {
			if copy.From <= 0 || (copyIndex > 0 && copy.From <= previous) {
				return fmt.Errorf("plan datasets[%d].copies must have strictly increasing positive from", index)
			}
			previous = copy.From
			// 后一份允许没有标的：标的移到别的函数、或数据集不再采集时，从该份起本函数不再抓取。
			if len(copy.Subjects) > maxItems {
				return fmt.Errorf("plan datasets[%d].copies[%d] has more than %d subjects", index, copyIndex, maxItems)
			}
			if strings.TrimSpace(copy.Hash) == "" || copy.Count == 0 || (copyIndex == 0 && len(copy.Subjects) == 0) {
				return fmt.Errorf("plan datasets[%d].copies[%d] requires hash, count and subjects", index, copyIndex)
			}
			subjects := make(map[string]struct{}, len(copy.Subjects))
			for _, subject := range copy.Subjects {
				if strings.TrimSpace(subject.ID) == "" || subject.Index >= copy.Count {
					return fmt.Errorf("plan datasets[%d].copies[%d] has an invalid subject", index, copyIndex)
				}
				if _, dup := subjects[subject.ID]; dup {
					return fmt.Errorf("plan datasets[%d].copies[%d] has a duplicated subject", index, copyIndex)
				}
				subjects[subject.ID] = struct{}{}
			}
		}
		if len(dataset.NoticeGroups) > 0 {
			win := noticeGroupWindow{datasetID: dataset.DatasetID, start: dataset.Copies[0].From}
			if len(dataset.Copies) == 2 && len(dataset.Copies[1].Subjects) == 0 {
				win.hasEnd = true
				win.end = dataset.Copies[1].From
			}
			for _, other := range noticeWindows {
				if noticeWindowsOverlap(win, other) {
					return fmt.Errorf("plan datasets[%d].notice_groups: active window overlaps with dataset %s; at most one active dataset per plan may carry notice_groups", index, other.datasetID)
				}
			}
			noticeWindows = append(noticeWindows, win)
		}
	}
	return nil
}

type noticeGroupWindow struct {
	datasetID string
	start     int64
	end       int64
	hasEnd    bool
}

func noticeWindowsOverlap(a, b noticeGroupWindow) bool {
	return (!a.hasEnd || b.start < a.end) && (!b.hasEnd || a.start < b.end)
}

// SelectCopy 返回目标周期应使用的那份：生效起点 ≤ 周期且起点最晚；没有则返回 false。
func (d PlanDataset) SelectCopy(period time.Time) (PlanCopy, bool) {
	var selected PlanCopy
	found := false
	for _, candidate := range d.Copies {
		if candidate.From <= period.Unix() {
			selected, found = candidate, true
		}
	}
	return selected, found
}

// PlannedRequest 是由计划与触发时间构造的一次执行。
type PlannedRequest struct {
	Request   Request
	Frequency string
	Period    time.Time
	// StorageDeadline 是 Storage 为该周期设定的截止时间（收盘 + 最小允许迟到时间）。
	StorageDeadline time.Time
	// EarliestStart 是本请求允许开始取数的最早时刻（零值表示仅按 Plan.Fetch.NotBeforeMS 等待）：
	// 例如 OKX 持仓量/多空比在收盘后需等待 4 分钟定稿，单独拆批并在收盘 + 4 分钟后起取，不阻塞同市场普通 K 线任务。
	EarliestStart time.Time
	// IsOI 标识本请求为持仓量/多空比附加字段拆出的独立批次：
	// 起取时刻相同时（如币安整点同时到期 5m 与 1h），普通 K 线批次一律先于 OI 批次执行，避免慢速 OI 挤占同刻普通周期的截止预算。
	IsOI bool
}

// frequencyDue 判断触发时刻是否是该频率的 K 线边界，并返回刚收盘那根 K 线的开始时间。
// 有交易时段的市场的日内频率按交易时钟判断（例如 A 股 1h 在 02:30Z、03:30Z、06:00Z、07:00Z 到期）；
// 日线及以上周期与连续交易市场（crypto）保持 UTC 边界不变。
func frequencyDue(marketID string, frequency marketdata.Frequency, scheduled time.Time) (time.Time, bool) {
	clock, ok, err := markets.SessionIntradayClock(marketID, frequency)
	if err != nil {
		return time.Time{}, false
	}
	if ok {
		latest, err := clock.LatestClosed(scheduled)
		if err != nil || !latest.End.Equal(scheduled) {
			return time.Time{}, false
		}
		return latest.Start.UTC(), true
	}
	if frequency.Duration() == 0 {
		// 月线：每月 1 日 00:00 UTC。
		if scheduled.Day() != 1 || scheduled.Hour() != 0 || scheduled.Minute() != 0 {
			return time.Time{}, false
		}
		return scheduled.AddDate(0, -1, 0), true
	}
	// 用 Truncate（以零时刻为基准）对齐，周线落在周一，与 Binance 周线及 alignDown 一致；Unix 取模会落在周四。
	step := frequency.Duration()
	if step <= 0 || !scheduled.Truncate(step).Equal(scheduled) {
		return time.Time{}, false
	}
	return scheduled.Add(-step), true
}

// PlanSeriesTag 返回写入行使用的 series_tag；Collector 登记快照时必须使用同一个函数。
func PlanSeriesTag(spaceID string, market PlanMarket) string {
	return CollectionItemSeriesTag(spaceID, domain.CollectionItem{Provider: market.Provider, SourceID: market.SourceID, MarketType: market.MarketType})
}

// BuildRequests 按触发时间选出到期的频率与各数据集生效的那份，构造每个频率一次的采集请求。
func (p *Plan) BuildRequests(spaceID, functionName, requestID string, scheduled time.Time) ([]PlannedRequest, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	spaceID = strings.TrimSpace(spaceID)
	if spaceID == "" || strings.TrimSpace(functionName) == "" {
		return nil, errors.New("space and function identity are required")
	}
	scheduled = scheduled.UTC().Truncate(time.Minute)
	frequencies := make([]string, 0, len(p.Datasets))
	seenFrequency := make(map[string]struct{}, len(p.Datasets))
	for _, dataset := range p.Datasets {
		if _, ok := seenFrequency[dataset.Frequency]; !ok {
			seenFrequency[dataset.Frequency] = struct{}{}
			frequencies = append(frequencies, dataset.Frequency)
		}
	}
	sort.Strings(frequencies)
	var requests []PlannedRequest
	for _, frequencyName := range frequencies {
		frequency, err := marketdata.ParseFrequency(frequencyName)
		if err != nil {
			return nil, err
		}
		period, due := frequencyDue(p.Market.MarketID, frequency, scheduled)
		if !due {
			continue
		}
		var regularDatasets, oiDatasets []PlanDataset
		for _, dataset := range p.Datasets {
			if dataset.Frequency != frequencyName {
				continue
			}
			if HasOIFields(dataset.OutputFields) {
				oiDatasets = append(oiDatasets, dataset)
			} else {
				regularDatasets = append(regularDatasets, dataset)
			}
		}
		// 选了持仓量/多空比的数据集独立拆批：既避免同频率低延迟普通任务拉低其 StorageDeadline，
		// 也允许 OKX 持仓量/多空比单独延后至收盘 + 4 分钟定稿后再拉取，不拖慢普通 K 线任务。
		if len(regularDatasets) > 0 {
			planned, ok, err := p.buildDatasetsRequest(spaceID, functionName, requestID, frequencyName, frequency, period, regularDatasets, "", time.Time{}, false)
			if err != nil {
				return nil, err
			}
			if ok {
				requests = append(requests, planned)
			}
		}
		if len(oiDatasets) > 0 {
			var earliest time.Time
			if strings.EqualFold(p.Market.Provider, "okx") {
				earliest = frequency.BarEnd(period.UTC()).Add(OKXRubikSettleDelay)
			}
			planned, ok, err := p.buildDatasetsRequest(spaceID, functionName, requestID, frequencyName, frequency, period, oiDatasets, "|oi", earliest, true)
			if err != nil {
				return nil, err
			}
			if ok {
				requests = append(requests, planned)
			}
		}
	}
	return requests, nil
}

func (p *Plan) buildFrequencyRequest(spaceID, functionName, requestID, frequencyName string, frequency marketdata.Frequency, period time.Time) (PlannedRequest, bool, error) {
	return p.buildDatasetsRequest(spaceID, functionName, requestID, frequencyName, frequency, period, p.Datasets, "", time.Time{}, false)
}

func (p *Plan) buildDatasetsRequest(spaceID, functionName, requestID, frequencyName string, frequency marketdata.Frequency, period time.Time, datasets []PlanDataset, batchSuffix string, earliestStart time.Time, isOI bool) (PlannedRequest, bool, error) {
	periodText := period.UTC().Format(time.RFC3339Nano)
	var targets []domain.WriteTarget
	subjects := make(map[string]struct{})
	subjectNoticeGroups := make(map[string][][]string)
	lateness := 0
	firstDataset := ""
	for _, dataset := range datasets {
		if dataset.Frequency != frequencyName {
			continue
		}
		selected, ok := dataset.SelectCopy(period)
		if !ok {
			continue
		}
		if firstDataset == "" {
			firstDataset = dataset.DatasetID
		}
		if lateness == 0 || dataset.LatenessS < lateness {
			lateness = dataset.LatenessS
		}
		outputFields := ""
		if len(dataset.OutputFields) > 0 {
			raw, err := json.Marshal(dataset.OutputFields)
			if err != nil {
				return PlannedRequest{}, false, err
			}
			outputFields = string(raw)
		}
		for _, subject := range selected.Subjects {
			subjects[subject.ID] = struct{}{}
			if len(dataset.NoticeGroups) > 0 {
				subjectNoticeGroups[subject.ID] = dataset.NoticeGroups
			}
			instanceID := planInstanceID(frequencyName, subject.ID)
			targets = append(targets, domain.WriteTarget{
				ID: dataset.DatasetID + "|" + frequencyName + "|" + subject.ID, SpaceID: spaceID, InstanceID: instanceID, TaskID: dataset.DatasetID,
				DatasetID: dataset.DatasetID, OutputFields: outputFields, NoticeGroups: domain.CloneNoticeGroups(dataset.NoticeGroups),
				SeriesIndex: subject.Index, SeriesHash: selected.Hash, ExpectedCount: selected.Count,
				Frequency: frequencyName, TargetDataTime: periodText,
			})
		}
	}
	if len(targets) == 0 {
		return PlannedRequest{}, false, nil
	}
	ids := make([]string, 0, len(subjects))
	for id := range subjects {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	provider, sourceID := p.Market.RequestSource()
	items := make([]domain.CollectionItem, 0, len(ids))
	for _, id := range ids {
		items = append(items, domain.CollectionItem{
			InstanceID: planInstanceID(frequencyName, id), SubjectID: id, TargetDataTime: periodText, BarLimit: 1,
			Provider: provider, SourceID: sourceID, MarketID: p.Market.MarketID,
			InstrumentType: p.Market.InstrumentType, MarketType: p.Market.MarketType, DataType: "kline", DatasetID: firstDataset, Frequency: frequencyName,
			NoticeGroups: domain.CloneNoticeGroups(subjectNoticeGroups[id]),
		})
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].ID < targets[j].ID })
	request := Request{
		BatchID: fmt.Sprintf("%s|%s|%d%s", functionName, frequencyName, period.Unix(), batchSuffix), BatchKind: domain.BatchKindRealtime, SpaceID: spaceID,
		MarketID: p.Market.MarketID, InstrumentType: p.Market.InstrumentType, DatasetID: firstDataset, Frequency: frequencyName,
		Provider: provider, SourceID: sourceID, MarketType: p.Market.MarketType, FunctionName: functionName,
		RequestID: requestID, RequirePeriodCommit: true, Concurrency: p.Fetch.Concurrency, Items: items, Targets: targets,
	}
	bindRequestTargetPeriodIdentity(&request)
	deadline := frequency.BarEnd(period.UTC()).Add(time.Duration(lateness) * time.Second)
	return PlannedRequest{Request: request, Frequency: frequencyName, Period: period.UTC(), StorageDeadline: deadline, EarliestStart: earliestStart, IsOI: isOI}, true, nil
}

func planInstanceID(frequency, subjectID string) string { return frequency + "|" + subjectID }

// StartDelay 返回从函数入口 entry 起到开始取数的等待时间：保证不早于收盘（scheduled）+ NotBeforeMS。
// 定时器本身会晚到，所以“收盘后多少秒”必须按 scheduled 而不是入口时间算。
func (p *Plan) StartDelay(entry, scheduled time.Time) time.Duration {
	if p.Fetch.NotBeforeMS <= 0 {
		return 0
	}
	return max(scheduled.Add(time.Duration(p.Fetch.NotBeforeMS)*time.Millisecond).Sub(entry), 0)
}

// PlanDatasetKey 返回采集计划里数据集的键“数据集|频率”。键的写法只在这里定义。
func PlanDatasetKey(datasetID, frequency string) string { return datasetID + "|" + frequency }

// PlanDatasetKeyOf 返回计划中数据集的“数据集|频率”键。
func PlanDatasetKeyOf(dataset PlanDataset) string {
	return PlanDatasetKey(dataset.DatasetID, dataset.Frequency)
}

// SymbolsOrNil 返回计划里出现过的标的集合；计划为空返回 nil。
func (p *Plan) SymbolsOrNil() map[string]struct{} {
	if p == nil {
		return nil
	}
	subjects := map[string]struct{}{}
	for _, dataset := range p.Datasets {
		for _, copy := range dataset.Copies {
			for _, subject := range copy.Subjects {
				subjects[subject.ID] = struct{}{}
			}
		}
	}
	return subjects
}

// HasSubject 判断标的是否出现在计划的任何一份里。
func (p *Plan) HasSubject(id string) bool {
	_, ok := p.SymbolsOrNil()[id]
	return ok
}

// PrunePairs 去掉不再出现在任何份里的标的的交易对映射。
func (p *Plan) PrunePairs() {
	if len(p.Pairs) == 0 {
		return
	}
	subjects := p.SymbolsOrNil()
	for key := range p.Pairs {
		if _, ok := subjects[key]; !ok {
			delete(p.Pairs, key)
		}
	}
	if len(p.Pairs) == 0 {
		p.Pairs = nil
	}
}
