// Package marketwiring wires concrete data sources into common collection
// pipelines. Neither the scheduler nor marketfetch imports provider adapters.
package marketwiring

import (
	"fmt"
	"time"

	"github.com/mooyang-code/moox/modules/collector/internal/marketdata"
	"github.com/mooyang-code/moox/modules/collector/internal/marketfetch"
	"github.com/mooyang-code/moox/modules/collector/internal/markets"
	// 各市场的标的规则在包初始化时登记（markets.Register）。Collector、云函数、collector-stream 三个入口都经过本包装配，
	// 所以在这里显式引用；新增市场时加一行。
	_ "github.com/mooyang-code/moox/modules/collector/internal/markets/crypto"
	_ "github.com/mooyang-code/moox/modules/collector/internal/markets/stockcn"
	_ "github.com/mooyang-code/moox/modules/collector/internal/markets/stockhk"
	_ "github.com/mooyang-code/moox/modules/collector/internal/markets/stockus"
	"github.com/mooyang-code/moox/modules/collector/internal/sources/catalog"
)

func NewHandler() *marketfetch.Handler {
	h := marketfetch.NewHandler()
	h.NewKlinePipeline = NewKlinePipeline
	h.ResolveSymbol = ResolveSymbol
	h.PlanPeriodValid = planPeriodValid
	return h
}

// LocalRuntime 持有 collector-stream 本地常驻执行端（ingest=local）跨批次复用的独立限流器与连接池状态。
// 与 SCF 无状态入口（NewHandler）隔离，单测也可按需创建独立实例。
type LocalRuntime struct {
	state *marketdata.LocalState
}

// NewLocalRuntime 创建一套独立的本地常驻运行态。
func NewLocalRuntime() *LocalRuntime {
	return &LocalRuntime{state: marketdata.NewLocalState()}
}

// NewKlinePipeline 在当前本地常驻运行态下装配 K 线流水线，跨批次共享数据源的 local 独立限流器。
func (r *LocalRuntime) NewKlinePipeline(storage marketfetch.Storage, marketID string, instrumentType marketdata.InstrumentType, frequency, providerID string, limits *marketfetch.FeedLimits, backfill bool) (*marketfetch.KlinePipeline, error) {
	var state *marketdata.LocalState
	if r != nil {
		state = r.state
	}
	return newKlinePipeline(storage, marketID, instrumentType, frequency, providerID, limits, backfill, state)
}

// NewHandler 返回绑定了本地常驻运行态的采集处理器。
func (r *LocalRuntime) NewHandler() *marketfetch.Handler {
	h := marketfetch.NewHandler()
	h.NewKlinePipeline = r.NewKlinePipeline
	h.ResolveSymbol = ResolveSymbol
	h.PlanPeriodValid = planPeriodValid
	return h
}

// ResolveSymbol 按市场的标的规则把标的 ID 换成传给数据源的代码。来源由任务或标签指定的（市场，品种），
// 数据源必须在行情源目录里登记过；按路由分配来源的不看标签的数据源。
func ResolveSymbol(provider, marketID, marketType, subjectID string) (string, error) {
	rules, err := markets.RulesFor(marketID)
	if err != nil {
		return "", err
	}
	market, instrument := marketdata.MarketID(marketID), rules.DefaultInstrumentType(marketType)
	if !catalog.Default().Routed(market, instrument) {
		if _, err := catalog.Default().Lookup(market, instrument, provider, ""); err != nil {
			return "", fmt.Errorf("数据源 %q 没有登记 %s 的 %s", provider, marketID, instrument)
		}
	}
	return marketfetch.DefaultProviderSymbol(provider, marketID, marketType, subjectID)
}

// DefaultSourceID 返回（市场，数据源，品种）在行情源目录里登记的 source_id；没登记时为空。
func DefaultSourceID(marketID, provider, instrumentType string) string {
	entry, err := catalog.Default().Lookup(marketdata.MarketID(marketID), marketdata.InstrumentType(instrumentType), provider, "")
	if err != nil {
		return ""
	}
	return entry.Key.SourceID
}

// planPeriodValid 是采集计划的周期过滤：周期开始时刻必须是该市场此频率的一个交易桶。连续交易的市场每个周期都执行；
// 交易时段市场在午休、收盘后、非交易日不执行。交易日历判断不了（超出覆盖期）时也不执行，避免制造无意义的提交。
func planPeriodValid(market marketfetch.PlanMarket, frequency string, period time.Time) bool {
	trading, err := markets.TradingBar(market.MarketID, frequency, period)
	return err == nil && trading
}
