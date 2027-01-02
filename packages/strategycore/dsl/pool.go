package dsl

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	frequencypkg "github.com/mooyang-code/moox/packages/frequency"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

// 策略池（设计 3.5）：一个策略要么写 rules，要么写 strategy_pool，两者互斥。池由若干成员策略组成，
// 每个成员独立求值并在持仓簿里维护自己的净值，池按固定比例、净值轮动、逆波动率风险平价或漂移分配资金（fixed、rotation、inv_vol 可再叠加择时与步长限制）。

const (
	// AllocationFixed 按 allocation.ratios 的固定比例分配。
	AllocationFixed = "fixed"
	// AllocationRotation 按成员净值序列上的轮动因子排名，取前 top 名平分。
	AllocationRotation = "rotation"
	// AllocationInvVol 按成员净值滚动简单收益率波动率的倒数分配资金（逆波动率风险平价）。
	AllocationInvVol = "inv_vol"

	// 轮动因子（都作用在成员净值序列上）。
	FactorReturn   = "return"   // 区间收益：净值 ÷ window 期之前的净值 − 1
	FactorMARatio  = "ma_ratio" // 净值 ÷ window 期均线 − 1
	FactorDrawdown = "drawdown" // window 期区间的最大回撤，越小越好

	// OrderAsc、OrderDesc 是轮动因子的排序方向：降序时因子值大的名次靠前。
	OrderAsc  = "asc"
	OrderDesc = "desc"

	// MaxPoolMembers 是策略池成员数的上限：每个成员每期各自求值并各自维护持仓簿。
	MaxPoolMembers = 20
	// MinInvVolWindow 是逆波动率滚动波动率窗口的下限（bar 数）。
	MinInvVolWindow = 10
	// MaxPoolWindow 是轮动因子、逆波动率与择时窗口的上限（预热要把它们读满）。
	MaxPoolWindow = 2016
	// MaxPoolFeeBps 是成员持仓簿手续费的上限（基点）。
	MaxPoolFeeBps = 1000

	// 成员持仓簿手续费的默认值（基点），与研究回放界面的默认值一致。
	DefaultPoolSpotFeeBps   = 10
	DefaultPoolSwapFeeBps   = 5
	DefaultPoolEquityFeeBps = 3
)

var (
	// DefaultInvVolFloor 是 inv_vol 未显式写 vol_floor 时的默认单期波动率下限（0.1%）。
	DefaultInvVolFloor = quant.Must("0.001")
	// MaxInvVolFloor 是 inv_vol.vol_floor 的取值上限（单期 1000% 波动率）。
	MaxInvVolFloor = quant.Must("10")
)

// StrategyPool 是策略池的定义。
type StrategyPool struct {
	Members    []PoolMember
	Allocation PoolAllocation
	// Timing 非空时，成员净值在 window 期均线之上取 1，否则取 0。
	Timing *PoolTiming
	// Step 是每期每个成员的比例变化上限；HasStep 为假表示不限制。
	Step    quant.Decimal
	HasStep bool
	// Fees 是成员持仓簿的手续费。
	Fees PoolFees
	// Exposure 与 Gross 是净敞口区间与总杠杆区间（见 pool_constraints.go），没写时为空。
	Exposure *PoolExposure
	Gross    *PoolGross
	// Freeze 是波动冻结（只用于 drift，见 pool_drift.go），没写时为空。
	Freeze *PoolFreeze
}

// PoolMember 是池的一个成员：引用已有策略定义，启用时固化其 DSL 与版本。
type PoolMember struct {
	ID         string
	StrategyID string
}

// PoolAllocation 是资金分配方式。
type PoolAllocation struct {
	Method string
	// Ratios 是 fixed 用的固定比例（成员 id → 比例），可以不归一，总敞口受 portfolio.leverage 约束。
	Ratios   map[string]quant.Decimal
	Rotation *PoolRotation
	InvVol   *PoolInvVol
	// Switch 是条件转移（按顺序判断，第一个成立的生效），只用于 fixed 与 drift。
	Switch []PoolSwitch
	// Sides 是 drift 两侧（键是 long、short）的侧内再平衡；Start 与 Initial 是漂移起点，二选一（见 pool_drift.go）。
	Sides   map[string]*PoolSide
	Start   string
	Initial *PoolInitial
}

// PoolInvVol 是 inv_vol（逆波动率风险平价）的参数：用截至上一期末的成员净值序列计算最近 Window 期简单收益率样本标准差 σ_i，
// 取有效波动率 max(σ_i, VolFloor)，按 1/σ̃_i 归一化到 Total，并可选按 Cap 迭代封顶。
type PoolInvVol struct {
	Window   int
	Total    quant.Decimal
	VolFloor quant.Decimal
	Cap      quant.Decimal
	HasCap   bool
}

// PoolRotation 是 rotation 的参数：多个因子在成员之间排名，按因子权重加权，取前 Top 名（并列的平分）平分 1。
type PoolRotation struct {
	Factors []RotationFactor
	Top     int
}

// RotationFactor 是一个轮动因子。
type RotationFactor struct {
	Name   string
	Window int
	Weight quant.Decimal
	// Order 是排序方向（asc、desc）；没写时 return 与 ma_ratio 取 desc，drawdown 取 asc。
	Order string
}

// PoolTiming 是择时参数。
type PoolTiming struct {
	Window int
}

// PoolFees 是成员持仓簿的单边手续费（基点）与资金费列。股票成员的持仓簿用 EquityBps；FundingColumn 非空时永续持仓按这一列
// （本根累计的资金费率）结算资金费。
type PoolFees struct {
	SpotBps       float64
	SwapBps       float64
	EquityBps     float64
	FundingColumn string
}

// defaultPoolFees 是没写 fees 或只写了一部分时的取值。
func defaultPoolFees() PoolFees {
	return PoolFees{SpotBps: DefaultPoolSpotFeeBps, SwapBps: DefaultPoolSwapFeeBps, EquityBps: DefaultPoolEquityFeeBps}
}

// IsPool 报告策略是策略池。
func (s Strategy) IsPool() bool { return s.Pool != nil }

// MemberIDs 返回成员 id（按定义顺序）。
func (p StrategyPool) MemberIDs() []string {
	ids := make([]string, 0, len(p.Members))
	for _, member := range p.Members {
		ids = append(ids, member.ID)
	}
	return ids
}

// MaxWindow 返回轮动因子、逆波动率（window+1，计算 window 期简单收益率需 window+1 个净值）、择时与波动冻结里最长的窗口（都没有时为 0）。
func (p StrategyPool) MaxWindow() int {
	longest := 0
	if p.Allocation.Rotation != nil {
		for _, factor := range p.Allocation.Rotation.Factors {
			longest = max(longest, factor.Window)
		}
	}
	if p.Allocation.InvVol != nil {
		longest = max(longest, p.Allocation.InvVol.Window+1)
	}
	if p.Timing != nil {
		longest = max(longest, p.Timing.Window)
	}
	if p.Freeze != nil {
		longest = max(longest, p.Freeze.WindowBars)
	}
	return longest
}

// BarClock 是换算日历周期用的每日根数：PerDay 是一个交易日的 bar 数，Stock 为真表示 A 股交易日历（周、月按交易日估算）。
type BarClock struct {
	PerDay int
	Stock  bool
}

// 一个日历周期内最多的交易日数（估算预热期数用）：A 股一周 5 个、一月 23 个交易日，加密一周 7 天、一月 31 天。
const (
	stockWeekDays  = 5
	stockMonthDays = 23
	cryptoWeekDays = 7
	cryptoMonthDay = 31
)

// MaxHoldBars 返回策略里最长的持有期（bar 数）：规则的 holding.bars、hold.max_bars，
// 以及日历换仓一个周期内最多的 bar 数（clock 换算，见 BarClock）；没有持有期时为 0。
func (s Strategy) MaxHoldBars(clock BarClock) int {
	longest := 0
	perDay := max(clock.PerDay, 1)
	for _, rule := range s.Rules {
		if rule.Holding != nil {
			longest = max(longest, rule.Holding.Bars)
			if rule.Holding.IsCalendar() {
				longest = max(longest, calendarPeriodDays(rule.Holding, clock.Stock)*perDay)
			}
		}
		if rule.Hold != nil {
			longest = max(longest, rule.Hold.MaxBars)
		}
	}
	return longest
}

// calendarPeriodDays 是日历换仓一个周期内最多的交易日数。
func calendarPeriodDays(holding *Holding, stock bool) int {
	switch holding.Calendar {
	case CalendarTradingDays:
		return holding.Every
	case CalendarWeek:
		if stock {
			return stockWeekDays
		}
		return cryptoWeekDays
	default:
		if stock {
			return stockMonthDays
		}
		return cryptoMonthDay
	}
}

// PoolWarmBars 是策略池预热需要推进的期数：轮动因子、逆波动率（window+1）与择时里最长的窗口、成员里最长的持有期（含 hold.max_bars 与日历周期），
// 取大者再加 1。窗口决定成员净值序列要读满多少期；持有期决定长持有期的成员从空仓起步时前段净值的偏差要多久才消化，所以也要算进去。
func PoolWarmBars(pool Strategy, members []Strategy, clock BarClock) int {
	longest := pool.Pool.MaxWindow()
	for _, member := range members {
		longest = max(longest, member.MaxHoldBars(clock))
	}
	return longest + 1
}

// EffectiveOrder 返回因子的排序方向：写了用写的，没写按因子取默认（drawdown 越小越好，其余越大越好）。
func (f RotationFactor) EffectiveOrder() string {
	if f.Order != "" {
		return f.Order
	}
	if f.Name == FactorDrawdown {
		return OrderAsc
	}
	return OrderDesc
}

func decodeStrategyPool(node *yaml.Node) (*StrategyPool, error) {
	fields, err := mappingFields(node, "strategy_pool")
	if err != nil {
		return nil, err
	}
	pool := &StrategyPool{Fees: defaultPoolFees()}
	for _, f := range fields {
		path := "strategy_pool." + f.key
		switch f.key {
		case "members":
			pool.Members, err = decodePoolMembers(f.value, path)
		case "allocation":
			pool.Allocation, err = decodePoolAllocation(f.value, path)
		case "timing":
			pool.Timing, err = decodePoolTiming(f.value, path)
		case "step":
			pool.Step, err = scalarDecimal(f.value, path)
			pool.HasStep = err == nil
		case "fees":
			pool.Fees, err = decodePoolFees(f.value, path)
		case "exposure":
			pool.Exposure, err = decodePoolExposure(f.value, path)
		case "gross":
			pool.Gross, err = decodePoolGross(f.value, path)
		case "freeze":
			pool.Freeze, err = decodePoolFreeze(f.value, path)
		default:
			return nil, fmt.Errorf("strategy_pool 包含未知字段 %q", f.key)
		}
		if err != nil {
			return nil, err
		}
	}
	return pool, nil
}

func decodePoolMembers(node *yaml.Node, path string) ([]PoolMember, error) {
	if node == nil || node.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("%s 必须是成员列表，每个成员写 id 与 strategy", path)
	}
	members := make([]PoolMember, 0, len(node.Content))
	for i, item := range node.Content {
		itemPath := fmt.Sprintf("%s[%d]", path, i)
		fields, err := mappingFields(item, itemPath)
		if err != nil {
			return nil, err
		}
		var member PoolMember
		for _, f := range fields {
			switch f.key {
			case "id":
				member.ID, err = scalarRequiredText(f.value, itemPath+".id")
			case "strategy":
				member.StrategyID, err = scalarRequiredText(f.value, itemPath+".strategy")
			default:
				return nil, fmt.Errorf("%s 包含未知字段 %q", itemPath, f.key)
			}
			if err != nil {
				return nil, err
			}
		}
		members = append(members, member)
	}
	return members, nil
}

func decodePoolAllocation(node *yaml.Node, path string) (PoolAllocation, error) {
	fields, err := mappingFields(node, path)
	if err != nil {
		return PoolAllocation{}, err
	}
	var allocation PoolAllocation
	for _, f := range fields {
		fieldPath := path + "." + f.key
		switch f.key {
		case "method":
			allocation.Method, err = scalarRequiredText(f.value, fieldPath)
		case "ratios":
			allocation.Ratios, err = decodePoolRatios(f.value, fieldPath)
		case "rotation":
			allocation.Rotation, err = decodePoolRotation(f.value, fieldPath)
		case "inv_vol":
			allocation.InvVol, err = decodePoolInvVol(f.value, fieldPath)
		case "switch":
			allocation.Switch, err = decodePoolSwitch(f.value, fieldPath)
		case "sides":
			allocation.Sides, err = decodePoolSides(f.value, fieldPath)
		case "start":
			allocation.Start, err = scalarRequiredText(f.value, fieldPath)
		case "initial":
			allocation.Initial, err = decodePoolInitial(f.value, fieldPath)
		default:
			return PoolAllocation{}, fmt.Errorf("%s 包含未知字段 %q", path, f.key)
		}
		if err != nil {
			return PoolAllocation{}, err
		}
	}
	return allocation, nil
}

func decodePoolRatios(node *yaml.Node, path string) (map[string]quant.Decimal, error) {
	fields, err := mappingFields(node, path)
	if err != nil {
		return nil, err
	}
	ratios := make(map[string]quant.Decimal, len(fields))
	for _, f := range fields {
		ratios[f.key], err = scalarDecimal(f.value, path+"."+f.key)
		if err != nil {
			return nil, err
		}
	}
	return ratios, nil
}

func decodePoolRotation(node *yaml.Node, path string) (*PoolRotation, error) {
	fields, err := mappingFields(node, path)
	if err != nil {
		return nil, err
	}
	rotation := &PoolRotation{}
	for _, f := range fields {
		fieldPath := path + "." + f.key
		switch f.key {
		case "factors":
			rotation.Factors, err = decodeRotationFactors(f.value, fieldPath)
		case "top":
			rotation.Top, err = scalarInt(f.value, fieldPath)
		default:
			return nil, fmt.Errorf("%s 包含未知字段 %q", path, f.key)
		}
		if err != nil {
			return nil, err
		}
	}
	return rotation, nil
}

func decodeRotationFactors(node *yaml.Node, path string) ([]RotationFactor, error) {
	if node == nil || node.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("%s 必须是因子列表，每个因子写 name、window，可选 weight、order", path)
	}
	factors := make([]RotationFactor, 0, len(node.Content))
	for i, item := range node.Content {
		itemPath := fmt.Sprintf("%s[%d]", path, i)
		fields, err := mappingFields(item, itemPath)
		if err != nil {
			return nil, err
		}
		factor := RotationFactor{Weight: quant.One()}
		for _, f := range fields {
			switch f.key {
			case "name":
				factor.Name, err = scalarRequiredText(f.value, itemPath+".name")
			case "window":
				factor.Window, err = scalarInt(f.value, itemPath+".window")
			case "weight":
				factor.Weight, err = scalarDecimal(f.value, itemPath+".weight")
			case "order":
				factor.Order, err = scalarRequiredText(f.value, itemPath+".order")
			default:
				return nil, fmt.Errorf("%s 包含未知字段 %q", itemPath, f.key)
			}
			if err != nil {
				return nil, err
			}
		}
		factors = append(factors, factor)
	}
	return factors, nil
}

func decodePoolInvVol(node *yaml.Node, path string) (*PoolInvVol, error) {
	fields, err := mappingFields(node, path)
	if err != nil {
		return nil, err
	}
	inv := &PoolInvVol{
		Total:    quant.One(),
		VolFloor: DefaultInvVolFloor,
	}
	for _, f := range fields {
		fieldPath := path + "." + f.key
		switch f.key {
		case "window":
			inv.Window, err = scalarInt(f.value, fieldPath)
		case "total":
			inv.Total, err = scalarDecimal(f.value, fieldPath)
		case "vol_floor":
			inv.VolFloor, err = scalarDecimal(f.value, fieldPath)
		case "cap":
			inv.Cap, err = scalarDecimal(f.value, fieldPath)
			inv.HasCap = err == nil
		default:
			return nil, fmt.Errorf("%s 包含未知字段 %q", path, f.key)
		}
		if err != nil {
			return nil, err
		}
	}
	return inv, nil
}

func decodePoolTiming(node *yaml.Node, path string) (*PoolTiming, error) {
	fields, err := mappingFields(node, path)
	if err != nil {
		return nil, err
	}
	timing := &PoolTiming{}
	for _, f := range fields {
		if f.key != "window" {
			return nil, fmt.Errorf("%s 包含未知字段 %q", path, f.key)
		}
		if timing.Window, err = scalarInt(f.value, path+".window"); err != nil {
			return nil, err
		}
	}
	return timing, nil
}

func decodePoolFees(node *yaml.Node, path string) (PoolFees, error) {
	fields, err := mappingFields(node, path)
	if err != nil {
		return PoolFees{}, err
	}
	fees := defaultPoolFees()
	for _, f := range fields {
		if f.key == "funding_column" {
			if fees.FundingColumn, err = scalarRequiredText(f.value, path+"."+f.key); err != nil {
				return PoolFees{}, err
			}
			continue
		}
		var value quant.Decimal
		switch f.key {
		case "spot_bps", "swap_bps", "equity_bps":
			value, err = scalarDecimal(f.value, path+"."+f.key)
		default:
			return PoolFees{}, fmt.Errorf("%s 包含未知字段 %q", path, f.key)
		}
		if err != nil {
			return PoolFees{}, err
		}
		bps, _ := strconv.ParseFloat(value.String(), 64)
		switch f.key {
		case "spot_bps":
			fees.SpotBps = bps
		case "swap_bps":
			fees.SwapBps = bps
		default:
			fees.EquityBps = bps
		}
	}
	return fees, nil
}

// validatePool 校验策略池自身的结构（不查成员：成员存在与否、成员的市场与周期由 ValidatePoolMembers 与启用时的解析检查）。
func validatePool(s *Strategy) error {
	if len(s.Rules) > 0 {
		return errors.New("rules 与 strategy_pool 只能写一个：策略池的逻辑都在成员策略里")
	}
	if s.MarketDeclared {
		return errors.New("策略池不写 market：现货、永续成员各自写 market（股票成员不写），池要绑定的因子任务是成员所需市场的并集")
	}
	if s.Bar == "" {
		return errors.New("策略池必须写 bar：成员的周期要与池一致")
	}
	if len(s.FactorParams) > 0 {
		return errors.New("策略池不支持 factor_params：多个成员可能给同一个可变成员写参数，会冲突")
	}
	if len(s.Sources) > 0 {
		return errors.New("策略池不写 sources：附加列来源属于成员策略，而池成员第一版不能使用 sources")
	}
	if len(s.Universe.Tags)+len(s.Universe.ExcludeTags)+len(s.Universe.Include)+len(s.Universe.Exclude) > 0 || s.Universe.MinAgeBars != 0 || s.Universe.MaxAgeBars != 0 || s.Universe.AgeMarkets != "" {
		return errors.New("策略池不写 universe：标的范围由各成员自己的 universe 决定")
	}
	pool := s.Pool
	if len(pool.Members) == 0 {
		return errors.New("strategy_pool.members 至少需要一个成员")
	}
	if len(pool.Members) > MaxPoolMembers {
		return fmt.Errorf("strategy_pool.members 不能超过 %d 个", MaxPoolMembers)
	}
	ids := make(map[string]struct{}, len(pool.Members))
	for i := range pool.Members {
		member := &pool.Members[i]
		member.ID, member.StrategyID = strings.TrimSpace(member.ID), strings.TrimSpace(member.StrategyID)
		if !ruleIDPattern.MatchString(member.ID) {
			return fmt.Errorf("成员 id %q 必须是小写字母开头的 snake_case", member.ID)
		}
		if member.StrategyID == "" {
			return fmt.Errorf("成员 %s 缺少 strategy", member.ID)
		}
		if _, dup := ids[member.ID]; dup {
			return fmt.Errorf("成员 id %q 重复", member.ID)
		}
		ids[member.ID] = struct{}{}
	}
	if err := validatePoolAllocation(pool, ids, s.Portfolio.Leverage); err != nil {
		return err
	}
	if err := validatePoolDrift(pool, ids); err != nil {
		return err
	}
	if pool.Timing != nil && (pool.Timing.Window < 1 || pool.Timing.Window > MaxPoolWindow) {
		return fmt.Errorf("strategy_pool.timing.window 必须在 1 到 %d 之间", MaxPoolWindow)
	}
	if pool.HasStep && (pool.Step.IsZero() || pool.Step.IsNegative() || pool.Step.Cmp(MaxLeverage) > 0) {
		return fmt.Errorf("strategy_pool.step 必须大于 0 且不超过 %s", MaxLeverage.String())
	}
	for name, fee := range map[string]float64{"spot_bps": pool.Fees.SpotBps, "swap_bps": pool.Fees.SwapBps, "equity_bps": pool.Fees.EquityBps} {
		if fee < 0 || fee > MaxPoolFeeBps {
			return fmt.Errorf("strategy_pool.fees.%s 必须在 0 到 %d 之间", name, MaxPoolFeeBps)
		}
	}
	if column := pool.Fees.FundingColumn; column != "" && !ValidColumnName(column) {
		return fmt.Errorf("strategy_pool.fees.funding_column %q 必须是 View 里的列名", column)
	}
	leverage, _ := strconv.ParseFloat(s.Portfolio.Leverage.String(), 64)
	if err := validatePoolConstraints(pool, ids, leverage); err != nil {
		return err
	}
	return validateLimitsTarget(s.Portfolio, ids, "池的成员 id")
}

func validatePoolAllocation(pool *StrategyPool, ids map[string]struct{}, portfolioLeverage quant.Decimal) error {
	allocation := &pool.Allocation
	switch allocation.Method {
	case AllocationFixed, AllocationDrift:
		if allocation.Rotation != nil {
			return fmt.Errorf("strategy_pool.allocation.method 是 %s，不能写 rotation", allocation.Method)
		}
		if allocation.InvVol != nil {
			return fmt.Errorf("strategy_pool.allocation.method 是 %s，不能写 inv_vol", allocation.Method)
		}
		if len(allocation.Ratios) == 0 {
			return fmt.Errorf("strategy_pool.allocation.method 是 %s，需要写 ratios（成员 id → 比例）", allocation.Method)
		}
		return validatePoolRatios("allocation.ratios", allocation.Ratios, pool, ids)
	case AllocationRotation:
		if allocation.Ratios != nil {
			return errors.New("strategy_pool.allocation.method 是 rotation，不能写 ratios")
		}
		if allocation.InvVol != nil {
			return errors.New("strategy_pool.allocation.method 是 rotation，不能写 inv_vol")
		}
		return validatePoolRotation(allocation.Rotation, len(pool.Members))
	case AllocationInvVol:
		if allocation.Ratios != nil {
			return errors.New("strategy_pool.allocation.method 是 inv_vol，不能写 ratios")
		}
		if allocation.Rotation != nil {
			return errors.New("strategy_pool.allocation.method 是 inv_vol，不能写 rotation")
		}
		return validatePoolInvVol(allocation.InvVol, len(pool.Members), portfolioLeverage)
	case "":
		return errors.New("strategy_pool.allocation.method 必须写 fixed、rotation、inv_vol 或 drift")
	default:
		return fmt.Errorf("strategy_pool.allocation.method %q 不受支持，只能是 fixed、rotation、inv_vol 或 drift", allocation.Method)
	}
}

func validatePoolInvVol(inv *PoolInvVol, members int, portfolioLeverage quant.Decimal) error {
	if inv == nil {
		return errors.New("strategy_pool.allocation.method 是 inv_vol，需要写 inv_vol（至少包含 window）")
	}
	if inv.Window < MinInvVolWindow || inv.Window > MaxPoolWindow {
		return fmt.Errorf("strategy_pool.allocation.inv_vol.window 必须在 %d 到 %d 之间", MinInvVolWindow, MaxPoolWindow)
	}
	if inv.Total.IsZero() || inv.Total.IsNegative() {
		return errors.New("strategy_pool.allocation.inv_vol.total 必须大于 0")
	}
	if inv.Total.Cmp(MaxLeverage) > 0 {
		return fmt.Errorf("strategy_pool.allocation.inv_vol.total 不能超过 %s", MaxLeverage.String())
	}
	if !portfolioLeverage.IsZero() && !portfolioLeverage.IsNegative() && inv.Total.Cmp(portfolioLeverage) > 0 {
		return fmt.Errorf("strategy_pool.allocation.inv_vol.total（未写时默认 1）不能超过 portfolio.leverage（%s）", portfolioLeverage.String())
	}
	if inv.VolFloor.IsZero() || inv.VolFloor.IsNegative() || inv.VolFloor.Cmp(MaxInvVolFloor) > 0 {
		return fmt.Errorf("strategy_pool.allocation.inv_vol.vol_floor 必须大于 0 且不超过 %s", MaxInvVolFloor.String())
	}
	if inv.HasCap {
		if inv.Cap.IsZero() || inv.Cap.IsNegative() {
			return errors.New("strategy_pool.allocation.inv_vol.cap 必须大于 0")
		}
		if inv.Cap.Cmp(inv.Total) > 0 {
			return errors.New("strategy_pool.allocation.inv_vol.cap 不能超过 inv_vol.total")
		}
		if inv.Cap.Mul(quant.Must(strconv.Itoa(members))).Cmp(inv.Total) < 0 {
			return errors.New("strategy_pool.allocation.inv_vol.cap 乘以成员数小于 inv_vol.total，预算永远分不完")
		}
	}
	return nil
}

func validatePoolRotation(rotation *PoolRotation, members int) error {
	if rotation == nil || len(rotation.Factors) == 0 {
		return errors.New("strategy_pool.allocation.method 是 rotation，需要写 rotation.factors")
	}
	if rotation.Top < 1 || rotation.Top > members {
		return fmt.Errorf("rotation.top 必须在 1 到成员数 %d 之间", members)
	}
	for i := range rotation.Factors {
		factor := &rotation.Factors[i]
		prefix := fmt.Sprintf("rotation.factors[%d]", i)
		switch factor.Name {
		case FactorReturn, FactorMARatio, FactorDrawdown:
		default:
			return fmt.Errorf("%s 的 name %q 不受支持，可选：%s、%s、%s", prefix, factor.Name, FactorReturn, FactorMARatio, FactorDrawdown)
		}
		if factor.Window < 1 || factor.Window > MaxPoolWindow {
			return fmt.Errorf("%s 的 window 必须在 1 到 %d 之间", prefix, MaxPoolWindow)
		}
		if factor.Weight.IsZero() || factor.Weight.IsNegative() {
			return fmt.Errorf("%s 的 weight 必须大于 0", prefix)
		}
		if factor.Order != "" && factor.Order != OrderAsc && factor.Order != OrderDesc {
			return fmt.Errorf("%s 的 order 只能是 asc 或 desc", prefix)
		}
	}
	return nil
}

// ValidatePoolMember 校验一个成员策略能不能进池：不能是池（不嵌套）、不能用 factor_params、写了 bar 的要与池一致；
// 成员省略 bar 继承池周期时，按池周期校验成员规则的 holding.anchor 对齐（带偏移或成员显式声明加密 market 时立即校验）。
// 加密成员必须显式写 market；股票策略不允许写 market，保存时分不出来，没写 market 的成员一律放行，启用时按池绑定的任务判断
// （绑的是 equity 任务就按股票成员处理，否则拒绝，见 InferPoolMemberMarkets）。
func ValidatePoolMember(pool Strategy, id string, member Strategy) error {
	switch {
	case member.IsPool():
		return fmt.Errorf("成员 %s 引用的策略本身是策略池，策略池不能嵌套", id)
	case len(member.FactorParams) > 0:
		return fmt.Errorf("成员 %s 引用的策略用了 factor_params：多个成员可能给同一个可变成员写参数，池成员不能用", id)
	case member.HasPairs():
		return fmt.Errorf("成员 %s 引用的是配对策略：池按单个标的合成与缩放，会破坏两条腿的比例，配对策略不能进池", id)
	case len(member.Sources) > 0:
		return fmt.Errorf("成员 %s 引用的策略写了 sources：池成员第一版不能使用附加列来源", id)
	case member.Bar != "" && member.Bar != pool.Bar:
		return fmt.Errorf("成员 %s 的 bar 是 %s，与池的 bar %s 不一致", id, member.Bar, pool.Bar)
	}
	if member.Bar == "" && pool.Bar != "" {
		poolBar, err := frequencypkg.ParseBar(pool.Bar)
		if err != nil {
			return fmt.Errorf("成员 %s：池的 bar %q 无效：%w", id, pool.Bar, err)
		}
		if poolBar.Offset != 0 || member.MarketDeclared {
			if err := validateRuleAnchorAlignment(member.Rules, poolBar); err != nil {
				return fmt.Errorf("成员 %s：%w", id, err)
			}
		}
	}
	return nil
}

// UnionMarket 返回策略池的有效市场模式：成员市场的并集。只涉及一个市场时就是该市场的单市场模式，涉及现货与永续时是
// select=both、prefer=spot（只用来表示“两个市场都涉及”：决定要绑定的因子任务、账户要求的可交易市场与组合约束的口径，
// 成员各自的选币与下单仍按成员自己的模式）。成员是股票时为股票模式（股票与加密成员不能混用，由 ValidatePoolMembers 拒绝）；
// 还没确定市场的成员（没写 market，保存时）不参与。
func UnionMarket(modes []Market) Market {
	spot, swap, equity := false, false, false
	for _, mode := range modes {
		spot = spot || mode.Has(MarketSpot)
		swap = swap || mode.Has(MarketSwap)
		equity = equity || mode.Has(MarketEquity)
	}
	switch {
	case equity:
		return SingleMarket(MarketEquity)
	case spot && swap:
		return Market{Select: MarketBoth, Prefer: MarketSpot}
	case swap:
		return SingleMarket(MarketSwap)
	default:
		return SingleMarket(MarketSpot)
	}
}

// ValidatePoolMembers 在成员定义都取到之后校验整个池：每个成员都能进池，池的 portfolio 与成员市场的并集相容。
// members 的键是成员 id，必须覆盖池的全部成员。
func ValidatePoolMembers(pool Strategy, members map[string]Strategy) (Market, error) {
	if !pool.IsPool() {
		return Market{}, errors.New("不是策略池")
	}
	modes := make([]Market, 0, len(pool.Pool.Members))
	equity, crypto := "", ""
	for _, member := range pool.Pool.Members {
		strategy, ok := members[member.ID]
		if !ok {
			return Market{}, fmt.Errorf("成员 %s 引用的策略 %s 不存在", member.ID, member.StrategyID)
		}
		if err := ValidatePoolMember(pool, member.ID, strategy); err != nil {
			return Market{}, err
		}
		switch {
		case strategy.Market.Has(MarketEquity):
			equity = member.ID
		case !strategy.Market.IsZero():
			crypto = member.ID
		}
		modes = append(modes, strategy.Market)
	}
	if equity != "" && crypto != "" {
		return Market{}, fmt.Errorf("股票成员 %s 与现货、永续成员 %s 不能放在同一个池里", equity, crypto)
	}
	union := UnionMarket(modes)
	if !union.Has(MarketSwap) && pool.Portfolio.Leverage.Cmp(quant.One()) > 0 {
		if union.Has(MarketEquity) {
			return Market{}, fmt.Errorf("股票池只做多，不允许 portfolio.leverage 大于 1（当前 %s）", pool.Portfolio.Leverage.String())
		}
		return Market{}, fmt.Errorf("成员只涉及现货，不允许 portfolio.leverage 大于 1（当前 %s），加杠杆需要永续市场", pool.Portfolio.Leverage.String())
	}
	if pool.Pool.Fees.FundingColumn != "" && !union.Has(MarketSwap) {
		return Market{}, errors.New("成员都不涉及永续，strategy_pool.fees.funding_column 不起作用，请删掉")
	}
	if err := validatePoolSides(*pool.Pool, members); err != nil {
		return Market{}, err
	}
	return union, nil
}

// InferPoolMemberMarkets 在启用时按池绑定的任务确定没写 market 的成员的市场：绑的是 equity 任务就是股票成员，否则拒绝
// （加密成员必须显式写 market）。返回填好市场的成员副本，members 不变。
func InferPoolMemberMarkets(members map[string]Strategy, boundEquity bool) (map[string]Strategy, error) {
	out := make(map[string]Strategy, len(members))
	ids := make([]string, 0, len(members))
	for id := range members {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		strategy := members[id]
		if !strategy.MarketDeclared {
			if !boundEquity {
				return nil, fmt.Errorf("成员 %s 引用的策略没有显式写 market：现货、永续成员必须写 market，只有股票成员（池绑定 equity 任务）可以不写", id)
			}
			strategy.Market = SingleMarket(MarketEquity)
		}
		out[id] = strategy
	}
	return out, nil
}
