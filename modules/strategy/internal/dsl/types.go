// Package dsl 定义策略 DSL 的数据结构、严格解析、校验与表达式编译。
//
// DSL 只描述截面上的选股与配权逻辑：规则是列表，每条规则有稳定的 id、展示用的 name 和
// 固定词表的 type（rank 截面选股、pair 配对）。时序计算一律在因子层完成，
// 策略表达式只在当期一帧数据上求值，可选地引用上一根（bars[-1]）。
package dsl

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/mooyang-code/moox/modules/strategy/internal/quant"
)

const (
	// RuleTypeRank 是截面选股规则：filter → score → select → weight → filter_after。
	RuleTypeRank = "rank"

	SideLong  = "long"
	SideShort = "short"

	// WeightMethodEqual 让选中标的平分规则预算。
	WeightMethodEqual = "equal"
	// WeightMethodRank 按名次线性配权：最优 N 份、最差 1 份，方向与 select 一致。
	WeightMethodRank = "rank"
	// WeightMethodColumn 按指定数值列的正值比例配权。
	WeightMethodColumn = "column"
	// WeightMethodSignal 按规则 score 的方向化正信号强度比例配权（long 取 score，short 取 -score；非正值前置剔除）。
	WeightMethodSignal = "signal"

	// DefaultMaxMissing 是缺数守门的默认阈值：缺数标的占预期集合的比例超过它则整期跳过。
	DefaultMaxMissing = "0.2"
)

// Strategy 是解析并校验后的策略定义。
type Strategy struct {
	Name string
	Bar  string // 可选断言，规范频率；实际周期由绑定的 View 决定
	// Market 是市场模式；DSL 没写 market 时为零值，由绑定的因子任务的市场填入默认值（见 Market）。
	Market Market
	// MarketDeclared 为真表示 DSL 里显式写了 market。
	MarketDeclared bool
	Universe       Universe
	Rules          []Rule
	// Pool 非空表示策略池：与 Rules 互斥（见 pool.go）。
	Pool      *StrategyPool
	Portfolio Portfolio
	// FactorParams 是可变成员的成员键 → 参数名 → 下一期参数的输出表达式（见 factors.go）。
	FactorParams map[string]map[string]ParamExpr
	// Sources 是附加列来源（见 sources.go），按声明顺序。
	Sources []Source
}

// Universe 是策略级默认标的池：省略即 all。规则可以写规则级 universe 逐项覆盖（见 universe.go）。
// MinAgeBars、MaxAgeBars 是年龄下限与上限（只保留年龄小于上限的新标的）；AgeMarkets 为 all 时要求在全部绑定市场上判断年龄。
type Universe struct {
	Tags        []string
	ExcludeTags []string
	Include     []string
	Exclude     []string
	MinAgeBars  int
	MaxAgeBars  int
	AgeMarkets  string
}

// Select 描述选择阶段（见 select.go）：top、bottom、range 三选一；top/bottom 是正整数个数或 (0, 1) 的比例，比例按
// CountRound 取整后与 CountMin 取大；Range 是名次闭区间（未写时为零值）；Group 限制每组入选个数；Then 在第一段的结果上二次排序。
// where 可选，buffer 是排名缓冲区。
type Select struct {
	Top        float64
	Bottom     float64
	CountRound string
	CountMin   int
	Range      [2]int
	Group      *SelectGroup
	Then       *SelectThen
	Where      string
	Buffer     int
}

// Weight 描述配权：Total 是规则预算上限，Cap 是规则内单标的上限（HasCap 为 false 表示不限）。
// Method 为 column 时，Column 指定按正值比例配权的列名（支持主帧列、来源名.列名，以及配对规则的 let/long.*/short.*/ratio）。
type Weight struct {
	Total  quant.Decimal
	Method string
	Column string
	Cap    quant.Decimal
	HasCap bool
}

// Holding 是 rank 规则的分批换仓（见 holding.go）：每 Bars 根为一个周期，在 Offsets 指定的偏移处重建对应批次；
// 写了 Calendar 时改按交易日历换仓，Days 的每个值是一个批次。Anchor 是相位锚点（某根 bar 的 bar_start）。
type Holding struct {
	Bars     int
	Offsets  []int
	Anchor   string
	Calendar string
	Every    int
	Days     []int
	At       string
}

// Rule 是一条规则：rank 截面选股，或 pair 配对（见 pair.go）。
type Rule struct {
	ID   string
	Name string
	Type string
	// Universe 是规则级 universe（见 universe.go）；DSL 里的规则级 pool 简写在解析时改写为这里的标的范围覆盖。
	// AllowEmpty 为真时这条规则不参与整期守门，候选为空或缺数时只是不出目标。
	Universe    *RuleUniverse
	AllowEmpty  bool
	Filter      string
	Score       string
	Select      Select
	HasSelect   bool
	Weight      Weight
	Side        string
	FilterAfter string
	Holding     *Holding
	// Hold 是 rank 规则的进出场持有（见 hold.go）。
	Hold *Hold
	// Scale 是规则输出权重上的仓位系数；OnMissing 是持有标的缺数时的冻结保持（见 scale.go）。
	Scale     *Scale
	OnMissing *OnMissing
	// Stop 是规则的止损止盈（见 stop.go）。
	Stop *Stop
	// Market 是规则级市场（spot 或 swap，见 market.go）：策略涉及两个市场时，这条规则只从该市场的序列选择，目标也落在该市场；
	// 空串表示沿用策略的选币池与定市场。
	Market string
	// Pairs 是配对规则的配对列表；PairsAuto 为真表示写的是 pairs: spot_swap。Let 是配对规则的中间量，按书写顺序。
	Pairs     []Pair
	PairsAuto bool
	Let       []LetItem
}

// Portfolio 是组合级约束与守门参数。
type Portfolio struct {
	Leverage     quant.Decimal
	MaxWeight    quant.Decimal
	HasMaxWeight bool
	MinUniverse  int
	MaxMissing   quant.Decimal
	// Limits 是单标的分方向上限与超限转移（见 limits.go），没写时为空。
	Limits *PortfolioLimits
}

// Hash 返回 DSL 文本的内容哈希，作为定义版本标识。
func Hash(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}
