package marketdata

import (
	"context"
	"strings"
	"time"
)

// FieldValueType 是附加字段的值类型。
type FieldValueType string

const (
	FieldTypeDouble FieldValueType = "double"
	FieldTypeInt    FieldValueType = "int"
)

// FieldValue 是一根 K 线上一个附加字段的值；按 Type 取 Double 或 Int。
type FieldValue struct {
	Type   FieldValueType
	Double float64
	Int    int64
}

// DoubleField 构造浮点值。
func DoubleField(value float64) FieldValue {
	return FieldValue{Type: FieldTypeDouble, Double: value}
}

// IntField 构造整数值。
func IntField(value int64) FieldValue {
	return FieldValue{Type: FieldTypeInt, Int: value}
}

// 附加字段的分组：一级中文名，与基础 K 线字段（taskresult.KlineOutputFields）共用一套。
const (
	GroupTrading     = "成交估值"
	GroupFinance     = "财务数据"
	GroupIndustry    = "行业"
	GroupAdjust      = "复权"
	GroupDerivatives = "合约指标"
	GroupMarketFlow  = "市场资金"
	GroupStockFlow   = "个股资金"
	GroupMacro       = "宏观经济"
	GroupNotice      = "公司公告"
)

// FieldSpec 描述一个附加字段：采集任务可以在输出字段里选它，默认不选。
// 字段的中文名与分组只在这里登记，建结果数据集的列时原样写进列上。
type FieldSpec struct {
	// ID 是输出字段名，同一市场内唯一，例如 adj_factor。
	ID string
	// Name 是结果数据集这一列的中文显示名。
	Name string
	// Group 是这一列在管理台上的中文分组名（一级）。
	Group string
	Type  FieldValueType
	// Fill 写进数据集列属性的 fill：prev 或 zero。
	Fill string
	// Frequencies 是适用的 K 线频率。
	Frequencies []string
}

// SupportsFrequency 判断字段是否适用于这个 K 线频率。
func (s FieldSpec) SupportsFrequency(frequency string) bool {
	want, err := ParseFrequency(frequency)
	if err != nil {
		return false
	}
	for _, candidate := range s.Frequencies {
		if parsed, err := ParseFrequency(candidate); err == nil && parsed == want {
			return true
		}
	}
	return false
}

// FieldRequest 是一次附加字段取数：一个标的、一段时间。
type FieldRequest struct {
	MarketID       MarketID
	InstrumentType InstrumentType
	SubjectID      string
	// ProviderSymbol 是这个标的在 K 线行情源上的代码。
	ProviderSymbol string
	Frequency      string
	// Fields 是本次要取的字段 ID（这个来源提供、且被写入目标选中的，或选中的派生字段要用的输入）。
	Fields []string
	// Start、End 是要写的 K 线覆盖的时间范围：[最早一根的开始, 最晚一根的收盘)。
	Start time.Time
	End   time.Time
	// Realtime 表示来自实时批次：来源可以读进程内缓存，限速时排在补采前面。
	Realtime bool
	// NoticeGroups 是公告关键词分组（最多 4 组，按序对应 notice_g1～notice_g4），来自采集任务参数。
	NoticeGroups [][]string
}

// FieldSource 是能给 K 线补充附加字段的来源才实现的可选能力。
// 只提供附加字段的来源用独立的提供方 ID 登记进行情源目录，不进路由配置。
type FieldSource interface {
	MarketProvider
	// FieldSpecs 返回这个实例提供的字段；同一类型的适配器服务的市场没有这些字段时（例如现货没有资金费率）返回空。
	FieldSpecs() []FieldSpec
	// FetchFields 返回 [Start, End) 内各根 K 线上各字段的值，键是 K 线的开始时刻。每个值都是这根 K 线收盘时已经能知道的最新值。
	// 来源确实没有值的根、字段不出现在结果里（照常写行，这一列留空）；取数失败返回错误，不能返回部分结果。
	FetchFields(ctx context.Context, req FieldRequest) (map[time.Time]map[string]FieldValue, error)
}

// BatchFieldSource 是 FieldSource 的可选能力：来源的数据是全市场一份、与标的无关（大盘资金流、货币供应量、行业分类、
// 巨潮的股票对照表）。管线在每个批次开始时调一次 PrepareBatch 把它取下来，批次里各标的只读这一份，不再每个来源自己
// 加锁做“第一次用到时取、取完缓存”。
type BatchFieldSource interface {
	FieldSource
	// PrepareBatch 取这一批要用的全市场数据，由管线在批次开始时调一次，调完才会有并发的 FetchFields。
	// subjects 是这一批的全部标的：一个都用不上本来源时（例如整批都是北交所）不要请求，补采是一块一只标的，
	// 否则每块都白取一次全市场数据。
	// 不返回错误：取不到也只记在来源自己身上，由 FetchFields 在判过这只标的本来有没有值之后再报，
	// 免得本来该留空的标的被记成取数失败。
	PrepareBatch(ctx context.Context, subjects []string)
}

// FieldDeriver 是 FieldSource 的可选能力：来源的某些字段不单独取数，而是用这一根 K 线与本来源取到的其他字段算出
// （例如 A 股换手率 = 成交量 ÷ 流通股本）。管线向来源取输入字段（没被选中的输入算完即丢、不写），取完 K 线后逐根算。
type FieldDeriver interface {
	// DerivedFrom 返回算出 field 要向本来源取的字段；field 不是派生字段时返回空。
	DerivedFrom(field string) []string
	// DeriveField 用这一根 K 线与这一根上取到的附加字段算出 field；算不出时返回 false，这一列留空。
	DeriveField(field string, bar NormalizedKline, values map[string]FieldValue) (FieldValue, bool)
}

// FieldOffer 是目录里一个来源在某个（市场, 品种）下提供的一个附加字段。
type FieldOffer struct {
	MarketID     MarketID
	Instrument   InstrumentType
	ProviderID   string
	ProviderName string
	// KlineSource 表示提供这个字段的来源本身也是 K 线来源（币安的资金费率）：只给数据源相同的任务用，
	// 别家交易所的任务拿自己的符号去查它会查错。只提供附加字段的独立来源（股票的资金流、财务等）给全部任务用。
	KlineSource bool
	Spec        FieldSpec
}

// FieldOffers 是目录里全部可用的附加字段，供建任务校验、结果数据集建列、任务表单使用。
type FieldOffers []FieldOffer

// Find 返回（市场, 品种）下数据源 provider 的任务能用的这个字段的来源（K 线来源提供的字段只给同一数据源，见 KlineSource）。
func (o FieldOffers) Find(marketID, instrument, provider, fieldID string) (FieldOffer, bool) {
	for _, offer := range o {
		if foldEqual(string(offer.MarketID), marketID) && foldEqual(string(offer.Instrument), instrument) && foldEqual(offer.Spec.ID, fieldID) &&
			(!offer.KlineSource || foldEqual(offer.ProviderID, provider)) {
			return offer, true
		}
	}
	return FieldOffer{}, false
}

// Spec 返回市场内这个字段的定义（不限品种）；不是附加字段时返回 false。
func (o FieldOffers) Spec(marketID, fieldID string) (FieldSpec, bool) {
	for _, offer := range o {
		if foldEqual(string(offer.MarketID), marketID) && foldEqual(offer.Spec.ID, fieldID) {
			return offer.Spec, true
		}
	}
	return FieldSpec{}, false
}

// Specs 返回市场内全部附加字段的定义（按登记顺序，同名只取第一个）。
func (o FieldOffers) Specs(marketID string) []FieldSpec {
	var specs []FieldSpec
	seen := map[string]struct{}{}
	for _, offer := range o {
		id := strings.ToLower(strings.TrimSpace(offer.Spec.ID))
		if _, dup := seen[id]; dup || !foldEqual(string(offer.MarketID), marketID) {
			continue
		}
		seen[id] = struct{}{}
		specs = append(specs, offer.Spec)
	}
	return specs
}

func foldEqual(left, right string) bool {
	return strings.EqualFold(strings.TrimSpace(left), strings.TrimSpace(right))
}

// FieldSources 构造（市场, 品种）下数据源 provider 的管线能用的提供附加字段的来源；deps 给出每个登记项的依赖（运行参数按提供方 ID 加载）。
// 只提供附加字段的来源都在这里；K 线适配器自己提供的字段（资金费率）只在 provider 是它自己时才在（见 FieldOffer.KlineSource）。
func (c *Catalog) FieldSources(marketID MarketID, instrument InstrumentType, provider string, deps func(CatalogEntry) (Deps, error)) ([]FieldSource, error) {
	want := normalizeEntry(CatalogEntry{MarketID: marketID, Instrument: instrument})
	var out []FieldSource
	for _, entry := range c.entries {
		if entry.MarketID != want.MarketID || entry.Instrument != want.Instrument {
			continue
		}
		values, err := deps(entry)
		if err != nil {
			return nil, err
		}
		built, err := entry.Build(values)
		if err != nil {
			return nil, err
		}
		if _, kline := built.(KlineFetcher); kline && !foldEqual(entry.Key.ProviderID, provider) {
			continue
		}
		if source, ok := built.(FieldSource); ok && len(source.FieldSpecs()) > 0 {
			out = append(out, source)
		}
	}
	return out, nil
}

// FieldOffers 列出目录里全部可用的附加字段（用默认依赖构造实例，只读取字段定义，不发请求）。
func (c *Catalog) FieldOffers() (FieldOffers, error) {
	var offers FieldOffers
	for _, entry := range c.entries {
		provider, err := entry.Build(Deps{})
		if err != nil {
			return nil, err
		}
		source, ok := provider.(FieldSource)
		if !ok {
			continue
		}
		providerName := strings.TrimSpace(source.Descriptor().DisplayName)
		_, kline := provider.(KlineFetcher)
		for _, spec := range source.FieldSpecs() {
			offers = append(offers, FieldOffer{
				MarketID:     entry.MarketID,
				Instrument:   entry.Instrument,
				ProviderID:   entry.Key.ProviderID,
				ProviderName: providerName,
				KlineSource:  kline,
				Spec:         spec,
			})
		}
	}
	return offers, nil
}

// FindFieldSource 在一组来源里按字段 ID 找提供它的来源。
func FindFieldSource(sources []FieldSource, fieldID string) (FieldSource, bool) {
	for _, source := range sources {
		for _, spec := range source.FieldSpecs() {
			if foldEqual(spec.ID, fieldID) {
				return source, true
			}
		}
	}
	return nil, false
}
