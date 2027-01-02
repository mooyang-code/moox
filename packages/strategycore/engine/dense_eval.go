package engine

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"unsafe"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
	"github.com/mooyang-code/moox/packages/strategycore/quant"
)

// EvaluateWithOptions 使用统一高速引擎对一帧输入求值；opts.Explain=false 时跳过展示用 Decision.Items，
// opts.Session 非空时复用跨 bar 工作区与缓存。
func EvaluateWithOptions(program *dsl.Program, frame Frame, previous State, opts EvaluateOptions) (Decision, error) {
	if program == nil {
		return Decision{}, errors.New("策略程序为空")
	}
	mode := program.Strategy.Market
	if mode.IsZero() {
		return Decision{}, errors.New("策略程序没有确定市场模式")
	}
	session := opts.Session
	if session == nil || session.Program != program {
		session = NewEvalSession(program)
	}
	df := session.LoadFrame(frame, previous)
	opts.Session = session
	return EvaluateDense(program, df, previous, opts)
}

// EvaluateDense 直接在高速列帧上执行策略求值（零 map 帧转换），供 MooLab 与回放热路径直接调用。
func EvaluateDense(program *dsl.Program, df *DenseFrame, previous State, opts EvaluateOptions) (Decision, error) {
	if program == nil {
		return Decision{}, errors.New("策略程序为空")
	}
	mode := program.Strategy.Market
	if mode.IsZero() {
		return Decision{}, errors.New("策略程序没有确定市场模式")
	}
	if df == nil {
		return Decision{}, errors.New("高速列帧为空")
	}
	session := opts.Session
	if session == nil || session.Program != program {
		session = NewEvalSession(program)
	}
	if program.Strategy.HasPairs() {
		if df.rawPairFrame == nil {
			return Decision{}, errors.New("配对策略缺少原始双腿帧数据")
		}
		return denseEvaluatePairs(program, *df.rawPairFrame, previous, session, opts.Explain), nil
	}

	syms := df.Symbols
	if syms == nil {
		syms = session.Symbols
	}
	schema := df.Schema
	if schema == nil {
		schema = session.Schema
	}
	session.resetBarScratch(syms.Len())

	if !opts.FastState && session.prevTargetsValid {
		session.MaterializeState(&previous)
	}
	var held, poolHeld heldIndex
	fastSingleHeld := mode.Single() && !program.Strategy.HasRuleMarket()
	if !fastSingleHeld {
		if session.prevTargetsValid {
			session.MaterializeState(&previous)
		}
		held = indexHeld(previous)
		poolHeld = unmarkedHeld(program, mode, previous, held)
	}
	ctx := &session.evalCtx
	*ctx = denseEvalCtx{
		program:   program,
		mode:      mode,
		df:        df,
		syms:      syms,
		schema:    schema,
		session:   session,
		explain:   opts.Explain,
		fastState: opts.FastState && fastSingleHeld,
		held:      held,
		poolHeld:  poolHeld,
	}
	ctx.prepareViews(previous)
	decision := ctx.evaluateFrame(previous)
	if opts.Explain {
		ctx.labelItems(decision.Items)
		sortItems(program, decision.Items)
	}
	return decision, nil
}

type denseEvalCtx struct {
	program   *dsl.Program
	mode      dsl.Market
	df        *DenseFrame
	syms      *SymbolIndex
	schema    *DenseSchema
	session   *EvalSession
	explain   bool
	fastState bool
	held      heldIndex
	poolHeld  heldIndex

	poolView   *DenseMarketView
	rowMarket  []uint8    // 0=无行, mIdx+1=所选市场
	availBits  [][]uint64 // [mktIdx] -> 可用位图
	shortNoRow [][]uint64 // [ruleIdx] -> 空头按无行处理的持仓位图

	// 经 ruleMarketViews / restrictShortCandidates 处理后的各规则视图、预期与年龄剔除集合
	ruleViewID   []int // 0=poolView, mIdx+1=df.Markets[mIdx]
	ruleView     []*DenseMarketView
	ruleExpected [][]uint32
	ruleAgedOut  [][]uint32
	// hasRuleMarketMkt[mIdx] 为真表示有规则显式写了该市场
	hasRuleMarketMkt []bool
}

func (c *denseEvalCtx) prepareViews(previous State) {
	numSyms := c.syms.Len()
	numMkts := c.syms.NumMarkets()
	numRules := len(c.schema.RulePlans)

	// 1. 构造选币池视图（单市场且无 AgedOut 时零拷贝直用 df.Markets[0]）
	c.buildSelectPool(previous)

	// 2. 准备各规则的视图与预期/年龄剔除集合
	if cap(c.session.ruleExpBuf) < numRules {
		c.session.ruleExpBuf = make([][]uint32, numRules)
		c.session.ruleAgedBuf = make([][]uint32, numRules)
		c.session.shortNoRow = make([][]uint64, numRules)
		c.session.ruleViewID = make([]int, numRules)
		c.session.ruleView = make([]*DenseMarketView, numRules)
	} else {
		c.session.ruleExpBuf = c.session.ruleExpBuf[:numRules]
		c.session.ruleAgedBuf = c.session.ruleAgedBuf[:numRules]
		c.session.shortNoRow = c.session.shortNoRow[:numRules]
		c.session.ruleViewID = c.session.ruleViewID[:numRules]
		c.session.ruleView = c.session.ruleView[:numRules]
	}
	if cap(c.session.hasRuleMkt) < numMkts {
		c.session.hasRuleMkt = make([]bool, numMkts)
	} else {
		c.session.hasRuleMkt = c.session.hasRuleMkt[:numMkts]
		clear(c.session.hasRuleMkt)
	}
	c.ruleViewID = c.session.ruleViewID
	c.ruleView = c.session.ruleView
	c.ruleExpected = c.session.ruleExpBuf
	c.ruleAgedOut = c.session.ruleAgedBuf
	c.shortNoRow = c.session.shortNoRow
	c.hasRuleMarketMkt = c.session.hasRuleMkt

	for i := 0; i < numRules; i++ {
		c.shortNoRow[i] = nil
		rp := &c.schema.RulePlans[i]
		if rp.ruleMarket != "" {
			mIdx, ok := c.syms.MarketIndex(rp.ruleMarket)
			if !ok {
				c.ruleViewID[i] = 0
				c.ruleView[i] = c.poolView
				c.ruleExpected[i] = nil
				c.ruleAgedOut[i] = nil
				continue
			}
			c.hasRuleMarketMkt[mIdx] = true
			mv := &c.df.Markets[mIdx]
			c.ruleViewID[i] = int(mIdx) + 1
			c.ruleView[i] = mv

			heldByRule := previous.Rules[rp.rule.Rule.ID].Held
			var heldBits []uint64
			if len(heldByRule) > 0 {
				heldBits = make([]uint64, bitWords(numSyms))
				for _, id := range heldByRule {
					if sym, ok := c.syms.Lookup(id); ok {
						setBit(heldBits, sym)
					}
				}
			}
			keptBits := make([]uint64, bitWords(numSyms))
			exp := c.ruleExpected[i][:0]
			for _, sym := range c.df.Expected[i] {
				if hasBit(mv.RowPresent, sym) || hasBit(mv.AnyFail, sym) || hasBit(heldBits, sym) {
					exp = append(exp, sym)
					setBit(keptBits, sym)
				}
			}
			c.ruleExpected[i] = exp
			aged := c.ruleAgedOut[i][:0]
			for _, sym := range c.df.AgedOut[i] {
				if hasBit(keptBits, sym) {
					aged = append(aged, sym)
				}
			}
			c.ruleAgedOut[i] = aged
		} else {
			c.ruleViewID[i] = 0
			c.ruleView[i] = c.poolView
			c.ruleExpected[i] = copyU32Slice(c.ruleExpected[i], c.df.Expected[i])
			c.ruleAgedOut[i] = copyU32Slice(c.ruleAgedOut[i], c.df.AgedOut[i])
		}
	}

	// 3. 多市场空头候选过滤（restrictShortCandidates）
	if !c.mode.Single() && c.mode.Has(dsl.MarketSwap) {
		swapIdx, hasSwap := c.syms.MarketIndex(dsl.MarketSwap)
		if hasSwap {
			swapView := &c.df.Markets[swapIdx]
			swapDown := swapView.HasMarketDown
			swapAvail := c.availBits[swapIdx]
			for i := 0; i < numRules; i++ {
				rp := &c.schema.RulePlans[i]
				if !filtersShortCandidates(c.mode, rp.rule.Rule) {
					continue
				}
				heldByRule := previous.Rules[rp.rule.Rule.ID].Held
				var heldBits []uint64
				if len(heldByRule) > 0 {
					heldBits = make([]uint64, bitWords(numSyms))
					for _, id := range heldByRule {
						if sym, ok := c.syms.Lookup(id); ok {
							setBit(heldBits, sym)
						}
					}
				}
				kept := make([]uint32, 0, len(c.ruleExpected[i]))
				keptBits := make([]uint64, bitWords(numSyms))
				for _, sym := range c.ruleExpected[i] {
					if hasBit(swapAvail, sym) || hasBit(heldBits, sym) {
						kept = append(kept, sym)
						setBit(keptBits, sym)
					}
				}
				c.ruleExpected[i] = kept
				if !swapDown && len(heldByRule) > 0 {
					var noRowBits []uint64
					for _, id := range heldByRule {
						sym, ok := c.syms.Lookup(id)
						if !ok {
							continue
						}
						if hasBit(swapAvail, sym) || !c.poolHeld.shortIn(id, dsl.MarketSwap) || hasBit(swapView.AnyFail, sym) {
							continue
						}
						if noRowBits == nil {
							noRowBits = make([]uint64, bitWords(numSyms))
						}
						setBit(noRowBits, sym)
					}
					c.shortNoRow[i] = noRowBits
				}
				aged := make([]uint32, 0, len(c.ruleAgedOut[i]))
				for _, sym := range c.ruleAgedOut[i] {
					if hasBit(keptBits, sym) {
						aged = append(aged, sym)
					}
				}
				c.ruleAgedOut[i] = aged
			}
		}
	}
}

func (c *denseEvalCtx) buildSelectPool(previous State) {
	numSyms := c.syms.Len()
	numMkts := c.syms.NumMarkets()

	if cap(c.session.availBits) < numMkts {
		c.session.availBits = make([][]uint64, numMkts)
	} else {
		c.session.availBits = c.session.availBits[:numMkts]
	}
	c.availBits = c.session.availBits
	c.rowMarket = ensureUint8Slice(c.session.rowMarket, numSyms)
	c.session.rowMarket = c.rowMarket

	// 收集需要选行的标的位图（Universe ∪ Expected）
	subjBits := ensureBits(c.session.subjBits, numSyms)
	c.session.subjBits = subjBits
	for _, sym := range c.df.Universe {
		setBit(subjBits, sym)
	}
	for _, exp := range c.df.Expected {
		for _, sym := range exp {
			setBit(subjBits, sym)
		}
	}

	usableRow := func(mIdx uint8, sym uint32) bool {
		mv := &c.df.Markets[mIdx]
		if !hasBit(mv.RowPresent, sym) {
			return false
		}
		if hasBit(mv.AgedOut, sym) && !c.poolHeld.holds(c.syms.ID(sym), c.syms.MarketName(mIdx)) {
			return false
		}
		return true
	}

	// 单市场快路径：无 AgedOut 且不存在基础集合/预期集合之外的多余行时，零拷贝直接借用 df.Markets[0]！
	if c.mode.Single() && numMkts == 1 {
		mv := &c.df.Markets[0]
		hasAged := false
		for _, w := range mv.AgedOut {
			if w != 0 {
				hasAged = true
				break
			}
		}
		hasExtra := false
		if !hasAged {
			for w, rp := range mv.RowPresent {
				if rp&^subjBits[w] != 0 {
					hasExtra = true
					break
				}
			}
		}
		c.availBits[0] = ensureBits(c.availBits[0], numSyms)
		if !hasAged && !hasExtra {
			copy(c.availBits[0], mv.RowPresent)
			for s := uint32(0); s < uint32(numSyms); s++ {
				if hasBit(subjBits, s) && hasBit(mv.RowPresent, s) {
					c.rowMarket[s] = 1
				}
			}
			c.poolView = mv
			return
		}
		// 单市场但有 AgedOut 或存在集合外多余行：复制到 session.poolView 并仅保留 subjBits 内可用行。
		if hasAged && c.poolHeld == nil && (len(previous.Targets) > 0 || c.session.prevTargetsValid) {
			if c.session.prevTargetsValid {
				previous.Targets = c.session.materializeTargetsMap()
			}
			c.held = indexHeld(previous)
			c.poolHeld = unmarkedHeld(c.program, c.mode, previous, c.held)
		}
		pv := &c.session.poolView
		pv.Reset(numSyms, len(c.schema.AllCols), len(c.schema.PrevCols), len(c.schema.ParamRefs))
		pv.HasMarketDown = mv.HasMarketDown
		for s := uint32(0); s < uint32(numSyms); s++ {
			if !hasBit(subjBits, s) {
				continue
			}
			if usableRow(0, s) {
				setBit(c.availBits[0], s)
				pv.SetRowPresent(s)
				c.rowMarket[s] = 1
				copySymbolRow(pv, mv, s, len(c.schema.AllCols), len(c.schema.PrevCols), len(c.schema.ParamRefs))
			}
			if hasBit(mv.AnyFail, s) {
				copySymbolFailsFirstWin(pv, mv, s, len(c.schema.AllCols))
			}
		}
		c.poolView = pv
		return
	}

	// 多市场路径：按粘住 / freezable 空头 / prefer 规则逐标的选行并合并失败证据
	for m := 0; m < numMkts; m++ {
		c.availBits[m] = ensureBits(c.availBits[m], numSyms)
	}
	numCols := len(c.schema.AllCols)
	numPrev := len(c.schema.PrevCols)
	numParams := len(c.schema.ParamRefs)
	pv := &c.session.poolView
	pv.Reset(numSyms, numCols, numPrev, numParams)

	freezable := func(mIdx uint8, sym uint32) bool {
		mv := &c.df.Markets[mIdx]
		if !hasBit(mv.HasFreezableFail, sym) || hasBit(mv.HasNonFreezableFail, sym) {
			return false
		}
		if usableRow(mIdx, sym) {
			return true
		}
		for col := 0; col < numCols; col++ {
			if mv.FailCode[col][sym] == FailNone {
				return false
			}
		}
		return true
	}

	var orderBuf [2]uint8
	orderOf := func(sym uint32) []uint8 {
		id := c.syms.ID(sym)
		for _, entry := range c.poolHeld[id] {
			if entry.weight.IsNegative() && c.mode.Has(entry.market) {
				if mIdx, ok := c.syms.MarketIndex(entry.market); ok && freezable(mIdx, sym) {
					orderBuf[0] = mIdx
					return orderBuf[:1]
				}
			}
		}
		if hold := c.poolHeld.positiveMarket(id, c.mode.Prefer); hold != "" && c.mode.Has(hold) {
			if mIdx, ok := c.syms.MarketIndex(hold); ok {
				orderBuf[0] = mIdx
				return orderBuf[:1]
			}
		}
		if c.mode.Select != dsl.MarketBoth {
			if mIdx, ok := c.syms.MarketIndex(c.mode.Select); ok {
				orderBuf[0] = mIdx
				return orderBuf[:1]
			}
			return nil
		}
		prefIdx, _ := c.syms.MarketIndex(c.mode.Prefer)
		otherIdx, _ := c.syms.MarketIndex(otherMarket(c.mode, c.mode.Prefer))
		orderBuf[0], orderBuf[1] = prefIdx, otherIdx
		return orderBuf[:2]
	}

	for s := uint32(0); s < uint32(numSyms); s++ {
		if !hasBit(subjBits, s) {
			continue
		}
		for m := 0; m < numMkts; m++ {
			if usableRow(uint8(m), s) {
				setBit(c.availBits[m], s)
			}
		}
		order := orderOf(s)
		picked := false
		var pickedMkt uint8
		for _, mIdx := range order {
			if hasBit(c.availBits[mIdx], s) {
				pv.SetRowPresent(s)
				c.rowMarket[s] = mIdx + 1
				copySymbolRow(pv, &c.df.Markets[mIdx], s, numCols, numPrev, numParams)
				picked = true
				pickedMkt = mIdx
				break
			}
		}
		if picked {
			if hasBit(c.df.Markets[pickedMkt].AnyFail, s) {
				copySymbolFailsFirstWin(pv, &c.df.Markets[pickedMkt], s, numCols)
			}
		} else {
			for _, mIdx := range order {
				if hasBit(c.df.Markets[mIdx].AnyFail, s) {
					copySymbolFailsFirstWin(pv, &c.df.Markets[mIdx], s, numCols)
				}
			}
		}
	}
	c.poolView = pv
}

func copySymbolRow(dst, src *DenseMarketView, sym uint32, numCols, numPrev, numParams int) {
	for col := 0; col < numCols; col++ {
		if hasBit(src.ColPresent[col], sym) {
			setBit(dst.ColPresent[col], sym)
			dst.ColValues[col][sym] = src.ColValues[col][sym]
		}
	}
	for pc := 0; pc < numPrev; pc++ {
		if hasBit(src.PrevColPresent[pc], sym) {
			setBit(dst.PrevColPresent[pc], sym)
			dst.PrevColValues[pc][sym] = src.PrevColValues[pc][sym]
		}
	}
	for p := 0; p < numParams; p++ {
		dst.ParamValues[p][sym] = src.ParamValues[p][sym]
	}
}

func copySymbolFailsFirstWin(dst, src *DenseMarketView, sym uint32, numCols int) {
	for col := 0; col < numCols; col++ {
		if dst.FailCode[col][sym] == FailNone {
			if code := src.FailCode[col][sym]; code != FailNone {
				dst.SetFail(int32(col), sym, code)
			}
		}
	}
}

func (c *denseEvalCtx) marketUnavailable(market string) bool {
	if mIdx, ok := c.syms.MarketIndex(market); ok {
		return c.df.Markets[mIdx].HasMarketDown
	}
	return false
}

// ---------- 高速缺失判定与冻结 ----------

type denseCauseFlags struct {
	any       bool
	other     bool
	market    bool
	suspended bool
	prevOnly  bool
}

func (c *denseEvalCtx) denseRuleCauseFlags(rp *ruleDensePlan, view *DenseMarketView, sym uint32, ruleHeld bool) denseCauseFlags {
	cols, prevCols, prevFailCols := rp.cols, rp.prevCols, rp.prevFailCols
	if ruleHeld {
		cols, prevCols, prevFailCols = rp.heldCols, rp.heldPrevCols, rp.heldPrevFailCols
	}
	hasRow := hasBit(view.RowPresent, sym)
	flags := scanDenseCauseFlags(view, sym, hasRow, cols, prevCols, prevFailCols)
	if !flags.any && !hasRow && rp.rule.Rule.Hold != nil {
		flags = scanDenseCauseFlags(view, sym, hasRow, rp.cols, rp.prevCols, rp.prevFailCols)
		if !flags.any {
			flags.any, flags.other = true, true
		}
	}
	if !flags.any && hasRow && rp.scale != nil {
		if _, valid := c.denseScaleOf(rp, view, sym); !valid {
			flags.any, flags.other = true, true
		}
	}
	return flags
}

func scanDenseCauseFlags(view *DenseMarketView, sym uint32, hasRow bool, cols, prevCols, prevFailCols []int32) denseCauseFlags {
	var flags denseCauseFlags
	classify := func(code uint8) {
		flags.any = true
		switch code {
		case FailMarket:
			flags.market = true
		case FailSuspended:
			flags.suspended = true
		default:
			flags.other = true
		}
	}
	for _, col := range cols {
		if col < 0 {
			flags.any, flags.other = true, true
			continue
		}
		if code := view.FailCode[col][sym]; code != FailNone {
			classify(code)
			continue
		}
		if !hasRow {
			flags.any, flags.other = true, true
			continue
		}
		if !hasBit(view.ColPresent[col], sym) {
			flags.any, flags.other = true, true
		}
	}
	for i, pc := range prevCols {
		fc := prevFailCols[i]
		if fc >= 0 {
			if code := view.FailCode[fc][sym]; code != FailNone {
				classify(code)
				continue
			}
		}
		if !hasRow {
			continue
		}
		if pc < 0 || !hasBit(view.PrevColPresent[pc], sym) {
			flags.any, flags.prevOnly = true, true
		}
	}
	return flags
}

// denseMissingReason 返回标的在检查列上的第一个缺失原因；needText=false 时仅判断是否存在缺失（零字符串分配）。
func (c *denseEvalCtx) denseMissingReason(view *DenseMarketView, sym uint32, cols, prevCols, prevFailCols []int32, needText bool) (string, bool) {
	for _, col := range cols {
		if col < 0 {
			if needText {
				return "missing:", true
			}
			return "", true
		}
		if code := view.FailCode[col][sym]; code != FailNone {
			if needText {
				return c.df.DecodeFail(code) + ":" + c.schema.AllCols[col], true
			}
			return "", true
		}
		if !hasBit(view.ColPresent[col], sym) {
			if needText {
				return "missing:" + c.schema.AllCols[col], true
			}
			return "", true
		}
	}
	for i, pc := range prevCols {
		fc := prevFailCols[i]
		if fc >= 0 {
			if code := view.FailCode[fc][sym]; code != FailNone {
				if needText {
					return c.df.DecodeFail(code) + ":bars[-1]." + c.schema.AllCols[fc], true
				}
				return "", true
			}
		}
		if pc < 0 || !hasBit(view.PrevColPresent[pc], sym) {
			if needText {
				return "missing:bars[-1]." + c.schema.PrevCols[pc], true
			}
			return "", true
		}
	}
	return "", false
}

func (c *denseEvalCtx) denseScaleOf(rp *ruleDensePlan, view *DenseMarketView, sym uint32) (float64, bool) {
	if rp.scale == nil {
		return 1, true
	}
	bind := &c.session.scaleBind
	if denseRowHas(view, rp.scale, sym) {
		bindExprView(view, rp.scale, nil, bind)
	} else {
		// 仅在行不存在或列缺失时（如延续批次中已超 max_age_bars 的持仓）走按指令按需检查慢路径，
		// 使直接主列按短路分支精准报错，同时保持 bars[0].col 与来源列缺键为 0.0。
		bindExprViewChecked(view, rp.scale, bind)
	}
	val, err := rp.scale.expr.EvalFloatAt(bind, sym, c.syms.ID(sym), 0)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return 0, false
	}
	return math.Min(math.Max(val, 0), rp.rule.Rule.Scale.Max), true
}

func (c *denseEvalCtx) denseFrozenSetSyms(previous State, candidates []uint32, scope string, view *DenseMarketView, dstBits []uint64) (frozenBits []uint64, holdReasons map[uint32]string, streaks map[string]map[string]int) {
	if len(candidates) == 0 {
		return nil, nil, nil
	}
	numSyms := c.syms.Len()
	frozenBits = ensureBits(dstBits, numSyms)
	hasOnMissing := c.program.Strategy.HasOnMissing()
	numRules := len(c.schema.RulePlans)

	if cap(c.session.frozenExpBits) < numRules {
		c.session.frozenExpBits = make([][]uint64, numRules)
		c.session.frozenAgedBits = make([][]uint64, numRules)
		c.session.frozenHeldBits = make([][]uint64, numRules)
	} else {
		c.session.frozenExpBits = c.session.frozenExpBits[:numRules]
		c.session.frozenAgedBits = c.session.frozenAgedBits[:numRules]
		c.session.frozenHeldBits = c.session.frozenHeldBits[:numRules]
	}
	expBits := c.session.frozenExpBits
	agedBits := c.session.frozenAgedBits
	heldBits := c.session.frozenHeldBits
	for i := 0; i < numRules; i++ {
		rp := &c.schema.RulePlans[i]
		if rp.ruleMarket != scope {
			expBits[i] = nil
			continue
		}
		eb := ensureBits(expBits[i], numSyms)
		for _, sym := range c.ruleExpected[i] {
			setBit(eb, sym)
		}
		expBits[i] = eb
		if len(c.ruleAgedOut[i]) > 0 {
			ab := ensureBits(agedBits[i], numSyms)
			for _, sym := range c.ruleAgedOut[i] {
				setBit(ab, sym)
			}
			agedBits[i] = ab
		} else if agedBits[i] != nil {
			clear(agedBits[i])
		}
		rs := previous.Rules[rp.rule.Rule.ID]
		if rs.heldDirty && rs.heldSymsIdx == c.syms {
			if len(rs.heldSyms) > 0 {
				hb := ensureBits(heldBits[i], numSyms)
				for _, sym := range rs.heldSyms {
					setBit(hb, sym)
				}
				heldBits[i] = hb
			} else if heldBits[i] != nil {
				clear(heldBits[i])
			}
		} else if len(rs.Held) > 0 {
			hb := ensureBits(heldBits[i], numSyms)
			for _, id := range rs.Held {
				if sym, ok := c.syms.Lookup(id); ok {
					setBit(hb, sym)
				}
			}
			heldBits[i] = hb
		} else if heldBits[i] != nil {
			clear(heldBits[i])
		}
	}

	if !hasOnMissing {
		for _, sym := range candidates {
			protectable, blocked, market, suspended := false, false, false, false
			for i := 0; i < numRules; i++ {
				if expBits[i] == nil || !hasBit(expBits[i], sym) {
					continue
				}
				ruleHeld := hasBit(heldBits[i], sym)
				if !ruleHeld && hasBit(agedBits[i], sym) {
					continue
				}
				if hasBit(c.shortNoRow[i], sym) {
					blocked = true
					continue
				}
				flags := c.denseRuleCauseFlags(&c.schema.RulePlans[i], view, sym, ruleHeld)
				if flags.other {
					blocked = true
				}
				if flags.market {
					protectable, market = true, true
				}
				if flags.suspended {
					protectable, suspended = true, true
				}
				if flags.prevOnly {
					protectable = true
				}
			}
			if protectable && !blocked {
				setBit(frozenBits, sym)
				if holdReasons == nil {
					holdReasons = make(map[uint32]string, 4)
				}
				holdReasons[sym] = holdReason(suspended, market, false)
			}
		}
		return frozenBits, holdReasons, nil
	}

	for _, sym := range candidates {
		id := c.syms.ID(sym)
		protectable, blocked, market, suspended, kept := false, false, false, false, false
		var next map[string]int
		for i := 0; i < numRules; i++ {
			if expBits[i] == nil || !hasBit(expBits[i], sym) {
				continue
			}
			rp := &c.schema.RulePlans[i]
			ruleID := rp.rule.Rule.ID
			ruleHeld := hasBit(heldBits[i], sym)
			if !ruleHeld && hasBit(agedBits[i], sym) {
				continue
			}
			if hasBit(c.shortNoRow[i], sym) {
				blocked = true
				continue
			}
			flags := c.denseRuleCauseFlags(rp, view, sym, ruleHeld)
			if flags.market {
				protectable, market = true, true
			}
			if flags.suspended {
				protectable, suspended = true, true
			}
			if flags.prevOnly {
				protectable = true
			}
			if !flags.other || !ruleHeld {
				continue
			}
			streak := previous.Rules[ruleID].MissingStreak[id] + 1
			if rp.rule.Rule.OnMissing == nil || streak > rp.rule.Rule.OnMissing.KeepBars {
				blocked = true
				continue
			}
			protectable, kept = true, true
			if next == nil {
				next = make(map[string]int, 2)
			}
			next[ruleID] = streak
		}
		if !protectable || blocked {
			continue
		}
		setBit(frozenBits, sym)
		if holdReasons == nil {
			holdReasons = make(map[uint32]string, 4)
		}
		holdReasons[sym] = holdReason(suspended, market, kept)
		for ruleID, streak := range next {
			if streaks == nil {
				streaks = make(map[string]map[string]int, 2)
			}
			if streaks[ruleID] == nil {
				streaks[ruleID] = make(map[string]int, 4)
			}
			streaks[ruleID][id] = streak
		}
	}
	return frozenBits, holdReasons, streaks
}

func (c *denseEvalCtx) denseFrozenSet(previous State, candidates []string, scope string, view *DenseMarketView, dstBits []uint64) (frozenBits []uint64, holdReasons map[uint32]string, streaks map[string]map[string]int) {
	if len(candidates) == 0 {
		return nil, nil, nil
	}
	syms := make([]uint32, 0, len(candidates))
	for _, id := range candidates {
		if sym, ok := c.syms.Lookup(id); ok {
			syms = append(syms, sym)
		}
	}
	return c.denseFrozenSetSyms(previous, syms, scope, view, dstBits)
}

// ---------- 高速集合划分（denseRuleSets） ----------

type denseRuleSets struct {
	expected      []uint32
	agedOutBits   []uint64
	agedOutCount  int
	agedOutReason map[uint32]string
	retired       []uint32
	retiredBits   []uint64
	available     []uint32
	missingBits   []uint64
	missingCount  int
	missingReason map[uint32]string // 仅 explain=true 时填充
	frozen        []uint32
	frozenBits    []uint64
	holdReason    map[uint32]string
	waived        bool
}

func (s *denseRuleSets) frozenExceptBits(reason string, numSyms int) []uint64 {
	if len(s.frozen) == 0 {
		return nil
	}
	out := make([]uint64, bitWords(numSyms))
	for _, sym := range s.frozen {
		if s.holdReason[sym] != reason {
			setBit(out, sym)
		}
	}
	return out
}

func (c *denseEvalCtx) densePartitionRule(dst *denseRuleSets, ruleIdx int, prevRule RuleState, frozenBits []uint64, holdReasons map[uint32]string) {
	numSyms := c.syms.Len()
	rp := &c.schema.RulePlans[ruleIdx]
	view := c.ruleView[ruleIdx]

	dst.expected = c.ruleExpected[ruleIdx]
	dst.agedOutBits = ensureBits(dst.agedOutBits, numSyms)
	dst.agedOutCount = 0
	dst.agedOutReason = c.df.AgedOutReasons[ruleIdx]
	dst.retired = dst.retired[:0]
	dst.retiredBits = ensureBits(dst.retiredBits, numSyms)
	dst.available = dst.available[:0]
	dst.missingBits = ensureBits(dst.missingBits, numSyms)
	dst.missingCount = 0
	dst.frozen = dst.frozen[:0]
	dst.frozenBits = ensureBits(dst.frozenBits, numSyms)
	dst.holdReason = holdReasons
	dst.waived = false
	if c.explain {
		if dst.missingReason == nil {
			dst.missingReason = make(map[uint32]string)
		} else {
			clear(dst.missingReason)
		}
	} else {
		dst.missingReason = nil
	}

	var heldBits []uint64
	if prevRule.heldDirty && prevRule.heldSymsIdx == c.syms {
		if len(prevRule.heldSyms) > 0 {
			heldBits = ensureBits(c.session.tmpBits1, numSyms)
			c.session.tmpBits1 = heldBits
			for _, sym := range prevRule.heldSyms {
				setBit(heldBits, sym)
			}
		}
	} else if len(prevRule.Held) > 0 {
		heldBits = ensureBits(c.session.tmpBits1, numSyms)
		c.session.tmpBits1 = heldBits
		for _, id := range prevRule.Held {
			if sym, ok := c.syms.Lookup(id); ok {
				setBit(heldBits, sym)
			}
		}
	}
	for _, sym := range c.ruleAgedOut[ruleIdx] {
		if hasBit(heldBits, sym) {
			if dst.agedOutReason[sym] != ReasonAgedOutMax {
				continue
			}
			if !hasBit(dst.retiredBits, sym) {
				setBit(dst.retiredBits, sym)
				dst.retired = append(dst.retired, sym)
			}
		}
		if !hasBit(dst.agedOutBits, sym) {
			setBit(dst.agedOutBits, sym)
			dst.agedOutCount++
		}
	}
	c.syms.sortByID(dst.retired)

	if cap(dst.available) < len(dst.expected) {
		dst.available = make([]uint32, 0, len(dst.expected))
	}
	noRowBits := c.shortNoRow[ruleIdx]
	for _, sym := range dst.expected {
		if hasBit(dst.agedOutBits, sym) {
			continue
		}
		if hasBit(frozenBits, sym) {
			if !hasBit(dst.frozenBits, sym) {
				setBit(dst.frozenBits, sym)
				dst.frozen = append(dst.frozen, sym)
			}
			continue
		}
		if !hasBit(view.RowPresent, sym) || hasBit(noRowBits, sym) {
			if !hasBit(dst.missingBits, sym) {
				setBit(dst.missingBits, sym)
				dst.missingCount++
			}
			if c.explain {
				dst.missingReason[sym] = "no_row"
			}
			continue
		}
		cols, pCols, pFailCols := rp.cols, rp.prevCols, rp.prevFailCols
		if hasBit(heldBits, sym) {
			cols, pCols, pFailCols = rp.heldCols, rp.heldPrevCols, rp.heldPrevFailCols
		}
		if reason, missing := c.denseMissingReason(view, sym, cols, pCols, pFailCols, c.explain); missing {
			if !hasBit(dst.missingBits, sym) {
				setBit(dst.missingBits, sym)
				dst.missingCount++
			}
			if c.explain {
				dst.missingReason[sym] = reason
			}
			continue
		}
		if rp.scale != nil {
			if _, valid := c.denseScaleOf(rp, view, sym); !valid {
				if !hasBit(dst.missingBits, sym) {
					setBit(dst.missingBits, sym)
					dst.missingCount++
				}
				if c.explain {
					dst.missingReason[sym] = reasonScaleInvalid
				}
				continue
			}
		}
		dst.available = append(dst.available, sym)
	}
}

func (s *denseRuleSets) items(ruleID string, syms *SymbolIndex) []Item {
	items := make([]Item, 0, s.agedOutCount+s.missingCount+len(s.frozen))
	for _, sym := range s.expected {
		if hasBit(s.retiredBits, sym) {
			continue
		}
		id := syms.ID(sym)
		if hasBit(s.agedOutBits, sym) {
			reason := "min_age_bars"
			if special, ok := s.agedOutReason[sym]; ok {
				reason = special
			}
			items = append(items, Item{RuleID: ruleID, InstrumentID: id, Stage: StageAgedOut, Reason: reason})
			continue
		}
		if hasBit(s.frozenBits, sym) {
			reason := s.holdReason[sym]
			if reason == "" {
				reason = reasonPrevHold
			}
			items = append(items, Item{RuleID: ruleID, InstrumentID: id, Stage: StageHeld, Reason: reason})
			continue
		}
		if hasBit(s.missingBits, sym) {
			items = append(items, Item{RuleID: ruleID, InstrumentID: id, Stage: StageMissing, Reason: s.missingReason[sym]})
		}
	}
	return items
}

func (s *denseRuleSets) unevaluated(ruleID string, syms *SymbolIndex) []Item {
	items := make([]Item, 0, len(s.available)+len(s.retired))
	for _, sym := range s.available {
		items = append(items, Item{RuleID: ruleID, InstrumentID: syms.ID(sym), Stage: StageIdle, Reason: reasonPeriodSkipped})
	}
	for _, sym := range s.retired {
		items = append(items, Item{RuleID: ruleID, InstrumentID: syms.ID(sym), Stage: StageAgedOut, Reason: ReasonAgedOutMax})
	}
	return items
}

func (s *denseRuleSets) notExpected(ruleID string, held []string, syms *SymbolIndex) []Item {
	if len(held) == 0 {
		return nil
	}
	expBits := make([]uint64, bitWords(syms.Len()))
	for _, sym := range s.expected {
		setBit(expBits, sym)
	}
	var items []Item
	for _, id := range held {
		if sym, ok := syms.Lookup(id); !ok || !hasBit(expBits, sym) {
			items = append(items, Item{RuleID: ruleID, InstrumentID: id, Stage: StageDropped, Reason: reasonNotExpected})
		}
	}
	return items
}

func (c *denseEvalCtx) guardedFrozen(sets *denseRuleSets, ruleHeld []string) int {
	if len(sets.frozen) == 0 {
		return 0
	}
	single := c.mode.Single()
	var heldBits []uint64
	if !single && len(ruleHeld) > 0 {
		heldBits = make([]uint64, bitWords(c.syms.Len()))
		for _, id := range ruleHeld {
			if sym, ok := c.syms.Lookup(id); ok {
				setBit(heldBits, sym)
			}
		}
	}
	count := 0
	for _, sym := range sets.frozen {
		reason := sets.holdReason[sym]
		switch {
		case reason == reasonSuspendedHold:
		case single || hasBit(heldBits, sym) || reason != reasonMarketHold:
			count++
		}
	}
	return count
}

func denseGuard(portfolio dsl.Portfolio, sets *denseRuleSets, frozen int) string {
	denominator := len(sets.expected) - sets.agedOutCount
	if denominator <= 0 || len(sets.available) < portfolio.MinUniverse {
		return SkipUniverseTooSmall
	}
	missing := sets.missingCount + frozen
	if denominator > 0 && missing > 0 {
		ratio := quant.FromInt64(int64(missing)).Div(quant.FromInt64(int64(denominator)))
		if ratio.Cmp(portfolio.MaxMissing) > 0 {
			return SkipTooManyMissing
		}
	}
	return ""
}

// ---------- 主求值流程（evaluateFrame） ----------

func (c *denseEvalCtx) evaluateFrame(previous State) Decision {
	numRules := len(c.schema.RulePlans)
	numSyms := c.syms.Len()
	var stateRules map[string]RuleState
	var summaryRules map[string]RuleSummary
	if c.fastState {
		p := c.session.fastParity
		if c.session.stateRulesBuf[p] == nil {
			c.session.stateRulesBuf[p] = make(map[string]RuleState, numRules)
		} else {
			clear(c.session.stateRulesBuf[p])
		}
		stateRules = c.session.stateRulesBuf[p]
		if c.session.summaryRulesBuf == nil {
			c.session.summaryRulesBuf = make(map[string]RuleSummary, numRules)
		} else {
			clear(c.session.summaryRulesBuf)
		}
		summaryRules = c.session.summaryRulesBuf
	} else {
		stateRules = make(map[string]RuleState, numRules)
		summaryRules = make(map[string]RuleSummary, numRules)
	}
	decision := Decision{
		Status:  StatusOK,
		State:   State{Rules: stateRules},
		Summary: Summary{Universe: len(c.df.Universe), Rules: summaryRules},
	}
	if !c.fastState {
		decision.State.Targets = map[string]quant.Decimal{}
	}

	var (
		frozenBits  []uint64
		holdReasons map[uint32]string
		streaks     map[string]map[string]int
	)
	if c.mode.Single() && !c.program.Strategy.HasRuleMarket() {
		if c.fastState && c.session.prevTargetsValid {
			if len(c.session.prevTargetSyms) > 0 {
				frozenBits, holdReasons, streaks = c.denseFrozenSetSyms(previous, c.session.prevTargetSyms, "", c.poolView, c.session.frozenBits)
			}
		} else if len(previous.Targets) > 0 {
			heldSyms := c.session.heldSyms[:0]
			seenBits := ensureBits(c.session.tmpBits1, numSyms)
			c.session.tmpBits1 = seenBits
			for key, w := range previous.Targets {
				if w.IsZero() {
					continue
				}
				id, _ := SplitTargetKey(key)
				if sym, ok := c.syms.Lookup(id); ok && !hasBit(seenBits, sym) {
					setBit(seenBits, sym)
					heldSyms = append(heldSyms, sym)
				}
			}
			c.session.heldSyms = heldSyms
			frozenBits, holdReasons, streaks = c.denseFrozenSetSyms(previous, heldSyms, "", c.poolView, c.session.frozenBits)
		}
	} else {
		frozenBits, holdReasons, streaks = c.denseFrozenSet(previous, c.poolHeld.subjects(), "", c.poolView, c.session.frozenBits)
	}
	if frozenBits != nil {
		c.session.frozenBits = frozenBits
	}
	var frozenSetMap map[string]struct{}
	if popCountBits(frozenBits) > 0 {
		frozenSetMap = make(map[string]struct{})
		for s := uint32(0); s < uint32(numSyms); s++ {
			if hasBit(frozenBits, s) {
				frozenSetMap[c.syms.ID(s)] = struct{}{}
			}
		}
	}

	var marketFrozenBits [][]uint64
	var marketReasons []map[uint32]string
	var frozenKeys map[string]struct{}
	for m := 0; m < c.syms.NumMarkets(); m++ {
		if !c.hasRuleMarketMkt[m] {
			continue
		}
		if marketFrozenBits == nil {
			marketFrozenBits = make([][]uint64, c.syms.NumMarkets())
			marketReasons = make([]map[uint32]string, c.syms.NumMarkets())
		}
		mktName := c.syms.MarketName(uint8(m))
		keyedBits, reasons, keyedStreaks := c.denseFrozenSet(previous, c.held.subjectsIn(mktName), mktName, &c.df.Markets[m], nil)
		mergedBits := make([]uint64, bitWords(numSyms))
		mergedReasons := make(map[uint32]string, len(holdReasons)+len(reasons))
		for s := uint32(0); s < uint32(numSyms); s++ {
			if hasBit(keyedBits, s) {
				setBit(mergedBits, s)
				mergedReasons[s] = reasons[s]
				if frozenKeys == nil {
					frozenKeys = make(map[string]struct{})
				}
				frozenKeys[TargetKey(c.syms.ID(s), mktName)] = struct{}{}
			}
			if hasBit(frozenBits, s) {
				setBit(mergedBits, s)
				mergedReasons[s] = holdReasons[s]
			}
		}
		marketFrozenBits[m] = mergedBits
		marketReasons[m] = mergedReasons
		for ruleID, streak := range keyedStreaks {
			if streaks == nil {
				streaks = make(map[string]map[string]int)
			}
			streaks[ruleID] = streak
		}
	}

	// 第一遍：集合划分与守门（复用 session.partitions）
	if cap(c.session.partitions) < numRules {
		c.session.partitions = make([]denseRuleSets, numRules)
	} else {
		c.session.partitions = c.session.partitions[:numRules]
	}
	partitions := c.session.partitions
	skipReason, skipNote := "", ""
	if len(c.df.Universe) == 0 {
		skipReason, skipNote = SkipNoData, "本期基础集合为空：没有任何标的的数据"
	}
	for i := 0; i < numRules; i++ {
		rp := &c.schema.RulePlans[i]
		ruleID := rp.rule.Rule.ID
		sets := &partitions[i]
		if rp.ruleMarket != "" {
			mIdx, _ := c.syms.MarketIndex(rp.ruleMarket)
			c.densePartitionRule(sets, i, previous.Rules[ruleID], marketFrozenBits[mIdx], marketReasons[mIdx])
			sets.waived = c.marketUnavailable(rp.ruleMarket)
		} else {
			c.densePartitionRule(sets, i, previous.Rules[ruleID], frozenBits, holdReasons)
			sets.waived = filtersShortCandidates(c.mode, rp.rule.Rule) && c.marketUnavailable(dsl.MarketSwap) && len(sets.available) == 0 && sets.missingCount == 0
		}
		decision.Summary.Rules[ruleID] = RuleSummary{
			Expected:  len(sets.expected),
			AgedOut:   sets.agedOutCount,
			Available: len(sets.available),
			Missing:   sets.missingCount,
			Held:      len(sets.frozen),
			Budget:    rp.budgetStr,
		}
		if c.explain {
			decision.Items = append(decision.Items, sets.items(ruleID, c.syms)...)
		}
		if skipReason != "" {
			continue
		}
		if sets.waived && rp.ruleMarket != "" {
			decision.Summary.Notes = append(decision.Summary.Notes, fmt.Sprintf("%s市场本期整体不可用，规则 %s（market: %s）不守门：冻结的持仓保持不动，不新开仓", rp.ruleMarket, ruleID, rp.ruleMarket))
			continue
		}
		if sets.waived {
			decision.Summary.Notes = append(decision.Summary.Notes, fmt.Sprintf("永续本期整体不可用，空头规则 %s 不守门：冻结的空头保持不动，不新开空头", ruleID))
			continue
		}
		if rp.rule.Rule.AllowEmpty {
			continue
		}
		if reason := denseGuard(c.program.Strategy.Portfolio, sets, c.guardedFrozen(sets, previous.Rules[ruleID].Held)); reason != "" {
			skipReason = reason
			skipNote = fmt.Sprintf("规则 %s：预期 %d、年龄剔除 %d、可用 %d、缺数 %d", ruleID, len(sets.expected), sets.agedOutCount, len(sets.available), sets.missingCount)
		}
	}
	if skipReason != "" {
		if c.explain {
			for i := 0; i < numRules; i++ {
				decision.Items = append(decision.Items, partitions[i].unevaluated(c.schema.RulePlans[i].rule.Rule.ID, c.syms)...)
			}
		}
		return skipped(decision, previous, skipReason, skipNote)
	}

	// 第二遍：逐规则求值
	tolerance := quantizationTolerance(c.program)
	useDenseSinglePortfolio := c.mode.Single() && c.program.Strategy.Portfolio.Limits == nil && len(frozenSetMap) == 0 && len(frozenKeys) == 0
	var contributions map[string]quant.Decimal
	var groups map[string]map[string]quant.Decimal
	if useDenseSinglePortfolio {
		s := c.session
		if cap(s.contribVals) < numSyms {
			s.contribVals = make([]quant.Decimal, numSyms)
			s.contribEpoch = make([]uint32, numSyms)
		} else {
			s.contribVals = s.contribVals[:numSyms]
			s.contribEpoch = s.contribEpoch[:numSyms]
		}
		s.contribBits = ensureBits(s.contribBits, numSyms)
		s.contribCurEpoch++
		if s.contribCurEpoch == 0 {
			clear(s.contribEpoch)
			s.contribCurEpoch = 1
		}
		s.contribSyms = s.contribSyms[:0]
	} else {
		contributions = make(map[string]quant.Decimal)
		if c.program.Strategy.Portfolio.Limits != nil {
			groups = make(map[string]map[string]quant.Decimal, numRules)
		}
	}
	for i := 0; i < numRules; i++ {
		rp := &c.schema.RulePlans[i]
		ruleID := rp.rule.Rule.ID
		result, err := c.denseEvaluateRank(i, &partitions[i], previous.Rules[ruleID], tolerance)
		if err != nil {
			c.session.rollbackPeakUndo()
			if c.explain {
				for j := i; j < numRules; j++ {
					decision.Items = append(decision.Items, partitions[j].unevaluated(c.schema.RulePlans[j].rule.Rule.ID, c.syms)...)
				}
			}
			return skipped(decision, previous, SkipConfigError, fmt.Sprintf("规则 %s：%v", ruleID, err))
		}
		c.denseApplyScale(rp, c.ruleView[i], &result, tolerance)
		if streak := streaks[ruleID]; len(streak) > 0 {
			result.state.MissingStreak = streak
		}
		allocated := quant.Zero()
		var group map[string]quant.Decimal
		if groups != nil {
			wLen := len(result.weights)
			if result.useDenseWeights {
				wLen = len(result.denseWeights)
			}
			group = make(map[string]quant.Decimal, wLen)
			groups[ruleID] = group
		}
		weightedCount := 0
		if useDenseSinglePortfolio {
			s := c.session
			ep := s.contribCurEpoch
			if result.useDenseWeights {
				if c.fastState {
					for _, dw := range result.denseWeights {
						sym, weight := dw.sym, dw.weight
						if s.contribEpoch[sym] != ep {
							s.contribEpoch[sym] = ep
							s.contribVals[sym] = weight
							setBit(s.contribBits, sym)
						} else {
							s.contribVals[sym] = s.contribVals[sym].Add(weight)
						}
					}
				} else {
					for _, dw := range result.denseWeights {
						sym, weight := dw.sym, dw.weight
						if s.contribEpoch[sym] != ep {
							s.contribEpoch[sym] = ep
							s.contribVals[sym] = weight
							setBit(s.contribBits, sym)
						} else {
							s.contribVals[sym] = s.contribVals[sym].Add(weight)
						}
						display := abs(truncateWeightWith(weight, tolerance))
						if !display.IsZero() {
							weightedCount++
						}
						allocated = allocated.Add(display)
					}
				}
			} else {
				for id, weight := range result.weights {
					if sym, ok := c.syms.Lookup(id); ok {
						if s.contribEpoch[sym] != ep {
							s.contribEpoch[sym] = ep
							s.contribVals[sym] = weight
							setBit(s.contribBits, sym)
						} else {
							s.contribVals[sym] = s.contribVals[sym].Add(weight)
						}
					}
					if !c.fastState {
						display := abs(truncateWeightWith(weight, tolerance))
						if !display.IsZero() {
							weightedCount++
						}
						allocated = allocated.Add(display)
					}
				}
			}
		} else if result.useDenseWeights {
			for _, dw := range result.denseWeights {
				id := c.syms.ID(dw.sym)
				weight := dw.weight
				market := rp.ruleMarket
				if market == "" {
					market = c.denseContributionMarket(id, weight.IsNegative())
				}
				key := c.syms.TargetKeyOf(dw.sym, market)
				contributions[key] = contributions[key].Add(weight)
				if group != nil {
					group[key] = group[key].Add(weight)
				}
				display := abs(truncateWeightWith(weight, tolerance))
				if !display.IsZero() {
					weightedCount++
				}
				allocated = allocated.Add(display)
			}
		} else {
			for id, weight := range result.weights {
				market := rp.ruleMarket
				if market == "" {
					market = c.denseContributionMarket(id, weight.IsNegative())
				}
				var key string
				if sym, ok := c.syms.Lookup(id); ok {
					key = c.syms.TargetKeyOf(sym, market)
				} else {
					key = TargetKey(id, market)
				}
				contributions[key] = contributions[key].Add(weight)
				if group != nil {
					group[key] = group[key].Add(weight)
				}
				display := abs(truncateWeightWith(weight, tolerance))
				if !display.IsZero() {
					weightedCount++
				}
				allocated = allocated.Add(display)
			}
		}
		if !c.fastState {
			summary := decision.Summary.Rules[ruleID]
			summary.Filtered, summary.Scored, summary.Selected, summary.Weighted = result.filtered, result.scored, result.selected, weightedCount
			summary.Allocated = allocated.String()
			summary.StopLoss, summary.TrailingStop, summary.TakeProfit = result.stops[reasonStopLoss], result.stops[reasonTrailingStop], result.stops[reasonTakeProfit]
			decision.Summary.Rules[ruleID] = summary
		}
		decision.State.Rules[ruleID] = result.state
		if !c.fastState && len(result.notes) > 0 {
			decision.Summary.Notes = append(decision.Summary.Notes, result.notes...)
		}
		if c.explain {
			decision.Items = append(decision.Items, partitions[i].notExpected(ruleID, previous.Rules[ruleID].Held, c.syms)...)
			decision.Items = mergeStopItems(decision.Items, result.items)
		}
	}
	if useDenseSinglePortfolio {
		if err := c.applyPortfolioDenseSingle(&decision, c.program.Strategy.Portfolio, previous, tolerance); err != nil {
			c.session.rollbackPeakUndo()
			return skipped(decision, previous, SkipConfigError, err.Error())
		}
		if c.fastState {
			c.session.fastParity ^= 1
		}
		return decision
	}
	if c.session.prevTargetsValid {
		previous.Targets = c.session.materializeTargetsMap()
	}
	if decision.State.Targets == nil {
		decision.State.Targets = map[string]quant.Decimal{}
	}
	if c.held == nil && len(previous.Targets) > 0 {
		c.held = indexHeld(previous)
	}
	if err := applyPortfolio(&decision, c.program.Strategy.Portfolio, c.mode, contributions, groups, frozenSetMap, frozenKeys, previous, c.held, tolerance); err != nil {
		c.session.rollbackPeakUndo()
		return skipped(decision, previous, SkipConfigError, err.Error())
	}
	// applyPortfolio 已把新一期目标直接写入 decision.State.Targets，此时安全关闭 prevTargetsValid。
	c.session.prevTargetsValid = false
	if c.fastState {
		c.session.fastParity ^= 1
	}
	return decision
}

// applyPortfolioDenseSingle 是单市场无 limits/frozen 的零 map 组合合成快路径，与 applyPortfolio 逐位等价。
func (c *denseEvalCtx) applyPortfolioDenseSingle(decision *Decision, portfolio dsl.Portfolio, previous State, tolerance quant.Decimal) error {
	s := c.session
	s.contribSyms = appendBitsToSlice(s.contribSyms, s.contribBits)
	c.syms.sortByID(s.contribSyms)
	mktName := c.mode.Select
	mIdx, hasMktIdx := c.syms.MarketIndex(mktName)
	spotLike := dsl.SpotLike(mktName)

	var targetsSlice []Target
	if c.fastState {
		if cap(s.targetsBuf) < len(s.contribSyms) {
			s.targetsBuf = make([]Target, 0, max(len(s.contribSyms), cap(s.targetsBuf)*2))
		}
		targetsSlice = s.targetsBuf[:0]
	} else {
		targetsSlice = make([]Target, 0, len(s.contribSyms))
	}
	quantized := quantizedTargets{
		gross:   quant.Zero(),
		net:     quant.Zero(),
		targets: targetsSlice,
	}
	s.targetSymsBuf = s.targetSymsBuf[:0]
	for _, sym := range s.contribSyms {
		weight := s.contribVals[sym]
		if weight.IsZero() {
			continue
		}
		id := c.syms.ID(sym)
		if portfolio.HasMaxWeight && abs(weight).Cmp(portfolio.MaxWeight) > 0 {
			capped := portfolio.MaxWeight
			if weight.IsNegative() {
				capped = capped.Neg()
			}
			if !c.fastState {
				quantized.notes = append(quantized.notes, fmt.Sprintf("%s 的合成权重 %s 超过 portfolio.max_weight，裁剪为 %s，超出部分留现金", id, weight.String(), capped.String()))
			}
			weight = capped
		}
		prevLen := len(quantized.targets)
		quantized.add(Target{InstrumentID: id, Market: mktName, Weight: truncateWeightWith(weight, tolerance)})
		if len(quantized.targets) > prevLen {
			s.targetSymsBuf = append(s.targetSymsBuf, sym)
		}
	}
	if !c.fastState && len(quantized.notes) > 0 {
		decision.Summary.Notes = append(decision.Summary.Notes, quantized.notes...)
	}
	quantized = fitBudget(quantized, nil, portfolio, c.mode, &decision.Summary)
	if c.fastState && cap(quantized.targets) > cap(s.targetsBuf) {
		s.targetsBuf = quantized.targets
	}
	if spotLike {
		for _, target := range quantized.targets {
			if target.Weight.IsNegative() {
				return fmt.Errorf("现货不允许负权重：%s = %s", target.InstrumentID, target.Weight.String())
			}
		}
	}
	decision.Targets = quantized.targets
	if c.fastState {
		numSyms := c.syms.Len()
		s.ensureTargetBuffers(numSyms)
		s.nextTargetCurEpoch++
		if s.nextTargetCurEpoch == 0 {
			clear(s.nextTargetEpoch)
			s.nextTargetCurEpoch = 1
		}
		newEp := s.nextTargetCurEpoch
		nextVals := s.nextTargetVals
		nextEpoch := s.nextTargetEpoch
		nextSyms := s.nextTargetSyms[:0]

		aligned := len(s.targetSymsBuf) == len(quantized.targets)
		for i, target := range quantized.targets {
			var sym uint32
			ok := false
			if aligned {
				cand := s.targetSymsBuf[i]
				if c.syms.ID(cand) == target.InstrumentID {
					sym, ok = cand, true
				}
			}
			if !ok {
				sym, ok = c.syms.Lookup(target.InstrumentID)
			}
			if !ok {
				continue
			}
			nextEpoch[sym] = newEp
			nextVals[sym] = target.Weight
			nextSyms = append(nextSyms, sym)
		}
		s.prevTargetVals, s.nextTargetVals = nextVals, s.prevTargetVals
		s.prevTargetEpoch, s.nextTargetEpoch = nextEpoch, s.prevTargetEpoch
		s.prevTargetCurEpoch, s.nextTargetCurEpoch = newEp, s.prevTargetCurEpoch
		s.prevTargetSyms, s.nextTargetSyms = nextSyms, s.prevTargetSyms[:0]
		s.prevTargetsMkt = mktName
		s.prevTargetsValid = true
		decision.State.Targets = nil
		return nil
	}
	decision.Summary.Gross = quantized.gross.String()
	decision.Summary.Net = quantized.net.String()
	decision.Summary.Cash = quant.One().Sub(quantized.net).String()

	stateTargets := make(map[string]quant.Decimal, len(quantized.targets))
	turnoverSum := quant.Zero()
	for _, target := range quantized.targets {
		var key string
		if hasMktIdx {
			if sym, ok := c.syms.Lookup(target.InstrumentID); ok {
				key = c.syms.TargetKey(sym, mIdx)
			}
		}
		if key == "" {
			key = TargetKey(target.InstrumentID, target.Market)
		}
		stateTargets[key] = target.Weight
		old := previous.Targets[key]
		turnoverSum = turnoverSum.Add(abs(target.Weight.Sub(old)))
	}
	for key, old := range previous.Targets {
		if _, exists := stateTargets[key]; !exists {
			turnoverSum = turnoverSum.Add(abs(old))
		}
	}
	decision.State.Targets = stateTargets
	decision.Summary.Turnover = turnoverSum.Div(quant.FromInt64(2)).RoundTo(WeightPlaces).String()
	return nil
}

func (c *denseEvalCtx) denseContributionMarket(id string, negative bool) string {
	if c.mode.Single() {
		return c.mode.Select
	}
	if negative {
		return dsl.MarketSwap
	}
	if hold := c.poolHeld.positiveMarket(id, c.mode.Prefer); hold != "" {
		return hold
	}
	if sym, ok := c.syms.Lookup(id); ok {
		if prefIdx, ok := c.syms.MarketIndex(c.mode.Prefer); ok && hasBit(c.availBits[prefIdx], sym) {
			return c.mode.Prefer
		}
	}
	return otherMarket(c.mode, c.mode.Prefer)
}

func (c *denseEvalCtx) labelItems(items []Item) {
	if len(items) == 0 {
		return
	}
	shortRules := make(map[string]bool, len(c.schema.RulePlans))
	ruleMarkets := make(map[string]string)
	ruleIndexByID := c.schema.RuleByID
	for i := range c.schema.RulePlans {
		rp := &c.schema.RulePlans[i]
		shortRules[rp.rule.Rule.ID] = rp.rule.Rule.Side == dsl.SideShort
		if rp.ruleMarket != "" {
			ruleMarkets[rp.rule.Rule.ID] = rp.ruleMarket
		}
	}
	rowMarketOf := func(id string) string {
		if sym, ok := c.syms.Lookup(id); ok {
			if m := c.rowMarket[sym]; m > 0 {
				return c.syms.MarketName(m - 1)
			}
		}
		return ""
	}
	for i := range items {
		item := &items[i]
		switch {
		case c.mode.Single():
			item.Market = c.mode.Select
		case ruleMarkets[item.RuleID] != "":
			item.Market = ruleMarkets[item.RuleID]
		case item.Stage == StageWeighted && item.Weight != "":
			item.Market = c.denseContributionMarket(item.InstrumentID, strings.HasPrefix(item.Weight, "-"))
		case item.Stage == StageHeld:
			item.Market = c.poolHeld.heldMarket(item.InstrumentID, shortRules[item.RuleID], c.mode.Prefer)
			if item.Market == "" {
				item.Market = rowMarketOf(item.InstrumentID)
			}
		default:
			item.Market = rowMarketOf(item.InstrumentID)
			if rIdx, ok := ruleIndexByID[item.RuleID]; ok {
				if sym, ok := c.syms.Lookup(item.InstrumentID); ok && hasBit(c.shortNoRow[rIdx], sym) {
					item.Market = dsl.MarketSwap
				}
			}
		}
	}
}

func (c *denseEvalCtx) denseApplyScale(rp *ruleDensePlan, view *DenseMarketView, result *ruleResult, tolerance quant.Decimal) {
	if rp.scale == nil {
		return
	}
	var at map[string]int
	if c.explain {
		at = make(map[string]int, len(result.items))
		for i, item := range result.items {
			_, wasTruncated := result.truncatedReasons[item.InstrumentID]
			if item.Stage == StageWeighted || (item.Stage == StageDropped && wasTruncated) {
				at[item.InstrumentID] = i
			}
		}
	}
	var scaleBuf [64]byte
	updateExplain := func(id string, weight quant.Decimal, scale float64) {
		if !c.explain {
			return
		}
		if i, ok := at[id]; ok {
			display := truncateWeightWith(weight, tolerance)
			if result.items[i].Stage == StageDropped && !display.IsZero() {
				restored := result.truncatedReasons[id]
				if suffix, ok := strings.CutPrefix(result.items[i].Reason, reasonWeightTruncatedZero+";"); ok && suffix != "" {
					if restored == "" {
						restored = suffix
					} else {
						restored = restored + ";" + suffix
					}
				}
				result.items[i].Stage = StageWeighted
				result.items[i].Reason = restored
			}
			if result.items[i].Stage == StageWeighted {
				result.items[i].Weight = display.String()
				result.items[i].Scale = formatScore(scale)
			}
		}
	}
	if result.useDenseWeights {
		out := result.denseWeights[:0]
		for _, dw := range result.denseWeights {
			scale, _ := c.denseScaleOf(rp, view, dw.sym)
			b := strconv.AppendFloat(scaleBuf[:0], scale, 'f', scaleDigits, 64)
			factor, err := quant.ParseLiteral(unsafe.String(unsafe.SliceData(b), len(b)))
			if err != nil {
				factor = quant.Zero()
			}
			weight := dw.weight.Mul(factor)
			if !weight.IsZero() {
				out = append(out, denseSymWeight{sym: dw.sym, weight: weight})
			}
			if c.explain {
				updateExplain(c.syms.ID(dw.sym), weight, scale)
			}
		}
		result.denseWeights = out
		return
	}
	applyOne := func(id string, weight quant.Decimal) {
		sym, ok := c.syms.Lookup(id)
		var scale float64
		if ok {
			scale, _ = c.denseScaleOf(rp, view, sym)
		}
		b := strconv.AppendFloat(scaleBuf[:0], scale, 'f', scaleDigits, 64)
		factor, err := quant.ParseLiteral(unsafe.String(unsafe.SliceData(b), len(b)))
		if err != nil {
			factor = quant.Zero()
		}
		weight = weight.Mul(factor)
		if weight.IsZero() {
			delete(result.weights, id)
		} else {
			result.weights[id] = weight
		}
		if c.explain {
			updateExplain(id, weight, scale)
		}
	}
	if c.explain {
		for _, id := range sortedIDs(result.weights) {
			applyOne(id, result.weights[id])
		}
	} else {
		for id, weight := range result.weights {
			applyOne(id, weight)
		}
	}
}

// ---------- 高速止损追踪器与分组名额 ----------

type denseStopTracker struct {
	stop     *dsl.Stop
	short    bool
	barIndex int64
	view     *DenseMarketView
	syms     *SymbolIndex
	closeCol int32
	highCol  int32
	lowCol   int32
	stopped  map[string]string
	units    map[string]int
	counts   map[string]int
	cooldown map[string]int64
}

func newDenseStopTracker(rp *ruleDensePlan, view *DenseMarketView, syms *SymbolIndex, barIndex int64, previous RuleState) *denseStopTracker {
	if rp.rule.Rule.Stop == nil {
		return nil
	}
	var cooldown map[string]int64
	if len(previous.Cooldown) > 0 {
		for id, until := range previous.Cooldown {
			if until >= barIndex {
				if cooldown == nil {
					cooldown = make(map[string]int64, len(previous.Cooldown))
				}
				cooldown[id] = until
			}
		}
	}
	return &denseStopTracker{
		stop:     rp.rule.Rule.Stop,
		short:    rp.rule.Rule.Side == dsl.SideShort,
		barIndex: barIndex,
		view:     view,
		syms:     syms,
		closeCol: rp.stopCloseCol,
		highCol:  rp.stopHighCol,
		lowCol:   rp.stopLowCol,
		cooldown: cooldown,
	}
}

func (t *denseStopTracker) readPrices(sym uint32, mode string) (stopPrices, bool) {
	if !hasBit(t.view.RowPresent, sym) || t.closeCol < 0 || !hasBit(t.view.ColPresent[t.closeCol], sym) {
		return stopPrices{}, false
	}
	closeVal := t.view.ColValues[t.closeCol][sym]
	if !validPrice(closeVal, true) {
		return stopPrices{}, false
	}
	prices := stopPrices{close: closeVal, adverse: closeVal, favorable: closeVal}
	if mode != dsl.StopPriceExtreme {
		return prices, true
	}
	if t.highCol < 0 || t.lowCol < 0 || !hasBit(t.view.ColPresent[t.highCol], sym) || !hasBit(t.view.ColPresent[t.lowCol], sym) {
		return stopPrices{}, false
	}
	highVal, lowVal := t.view.ColValues[t.highCol][sym], t.view.ColValues[t.lowCol][sym]
	if !validPrice(highVal, true) || !validPrice(lowVal, true) {
		return stopPrices{}, false
	}
	if t.short {
		prices.adverse, prices.favorable = highVal, lowVal
	} else {
		prices.adverse, prices.favorable = lowVal, highVal
	}
	return prices, true
}

func (t *denseStopTracker) checkNumeric(sym uint32, id string, price, peak float64) (newPeak float64, peakChanged bool, hit bool) {
	prices, ok := t.readPrices(sym, t.stop.Price)
	if !ok {
		return peak, false, false
	}
	if reason := evaluateStopValues(t.stop, price, peak, prices, t.short); reason != "" {
		if t.stopped == nil {
			t.stopped = make(map[string]string, 4)
			t.units = make(map[string]int, 4)
			t.counts = make(map[string]int, 3)
		}
		if t.cooldown == nil {
			t.cooldown = make(map[string]int64, 4)
		}
		t.stopped[id] = strongerStopReason(t.stopped[id], reason)
		t.units[id]++
		t.counts[reason]++
		t.cooldown[id] = t.barIndex + int64(t.stop.CooldownBars)
		return peak, false, true
	}
	effPeak := peak
	if effPeak <= 0 {
		effPeak = price
	}
	if (t.short && prices.favorable < effPeak) || (!t.short && prices.favorable > effPeak) {
		return prices.favorable, true, false
	}
	return peak, false, false
}

func (t *denseStopTracker) openPriceSym(sym uint32) (float64, bool) {
	prices, ok := t.readPrices(sym, dsl.StopPriceClose)
	if !ok {
		return 0, false
	}
	return prices.close, true
}

func (t *denseStopTracker) checkSym(sym uint32, id string, entry StopEntry) (StopEntry, bool) {
	prices, ok := t.readPrices(sym, t.stop.Price)
	if !ok {
		return entry, false
	}
	if reason := evaluateStop(t.stop, entry, prices, t.short); reason != "" {
		if t.stopped == nil {
			t.stopped = make(map[string]string, 4)
			t.units = make(map[string]int, 4)
			t.counts = make(map[string]int, 3)
		}
		if t.cooldown == nil {
			t.cooldown = make(map[string]int64, 4)
		}
		t.stopped[id] = strongerStopReason(t.stopped[id], reason)
		t.units[id]++
		t.counts[reason]++
		t.cooldown[id] = t.barIndex + int64(t.stop.CooldownBars)
		return entry, true
	}
	return advancePeak(entry, prices, t.short), false
}

func (t *denseStopTracker) check(id string, entry StopEntry) (StopEntry, bool) {
	sym, ok := t.syms.Lookup(id)
	if !ok {
		return entry, false
	}
	return t.checkSym(sym, id, entry)
}

func (t *denseStopTracker) justStopped(id string) bool {
	if t == nil {
		return false
	}
	_, ok := t.stopped[id]
	return ok
}

func (t *denseStopTracker) excluded(id string) bool {
	if t == nil {
		return false
	}
	if _, ok := t.stopped[id]; ok {
		return true
	}
	return inCooldown(t.cooldown, id, t.barIndex)
}

func (t *denseStopTracker) openSym(sym uint32) (StopEntry, bool) {
	prices, ok := t.readPrices(sym, dsl.StopPriceClose)
	if !ok {
		return StopEntry{}, false
	}
	return newStopEntry(prices.close, t.barIndex), true
}

func (t *denseStopTracker) open(id string) (StopEntry, bool) {
	sym, ok := t.syms.Lookup(id)
	if !ok {
		return StopEntry{}, false
	}
	return t.openSym(sym)
}

func (t *denseStopTracker) cooldownState() map[string]int64 {
	if len(t.cooldown) == 0 {
		return nil
	}
	var out map[string]int64
	for id, until := range t.cooldown {
		if until > t.barIndex {
			if out == nil {
				out = make(map[string]int64, len(t.cooldown))
			}
			out[id] = until
		}
	}
	return out
}

type denseGroupQuota struct {
	key   map[uint32]float64
	limit func(group float64) int
	used  map[float64]int
}

func newDenseGroupQuota(group *dsl.SelectGroup, groupCol int32, ordered []uint32, view *DenseMarketView, syms *SymbolIndex, known map[string]float64) *denseGroupQuota {
	if group == nil {
		return nil
	}
	quota := &denseGroupQuota{key: make(map[uint32]float64, len(ordered)), used: map[float64]int{}}
	order := map[float64]int{}
	for _, sym := range ordered {
		val, ok := denseGroupValue(groupCol, sym, view, syms, known)
		if !ok {
			continue
		}
		quota.key[sym] = val
		if _, seen := order[val]; !seen {
			order[val] = len(order)
		}
	}
	if group.Quotas == nil {
		quota.limit = func(float64) int { return group.Max }
	} else {
		quota.limit = func(value float64) int {
			if at := order[value]; at < len(group.Quotas) {
				return group.Quotas[at]
			}
			return group.Rest
		}
	}
	return quota
}

func denseGroupValue(groupCol int32, sym uint32, view *DenseMarketView, syms *SymbolIndex, known map[string]float64) (float64, bool) {
	if groupCol >= 0 && hasBit(view.RowPresent, sym) && hasBit(view.ColPresent[groupCol], sym) {
		val := view.ColValues[groupCol][sym]
		if !math.IsNaN(val) {
			return val, true
		}
	}
	if known != nil {
		val, ok := known[syms.ID(sym)]
		return val, ok
	}
	return 0, false
}

func (q *denseGroupQuota) admit(sym uint32) string {
	if q == nil {
		return ""
	}
	val, ok := q.key[sym]
	if !ok {
		return reasonGroupNone
	}
	if q.used[val] >= q.limit(val) {
		return reasonGroupFull
	}
	q.used[val]++
	return ""
}

// ---------- 配对策略高速求值 ----------

func denseEvaluatePairs(program *dsl.Program, frame Frame, previous State, session *EvalSession, explain bool) Decision {
	mode := program.Strategy.Market
	pairs := make(map[string]pairOf)
	synthetic := Frame{
		BarEnd: frame.BarEnd, BarIndex: frame.BarIndex,
		Markets:  map[string]MarketInput{dsl.MarketSwap: {Rows: map[string]Row{}, Failed: map[string]map[string]string{}}},
		Expected: map[string][]string{}, AgedOut: map[string][]string{},
	}
	synthMkt := synthetic.Markets[dsl.MarketSwap]
	before := State{Rules: previous.Rules, Targets: map[string]quant.Decimal{}}
	for i := range program.Rules {
		rule := &program.Rules[i]
		for _, pair := range pairCandidates(rule.Rule, mode, frame) {
			pairs[pair.id] = pair
			synthetic.Expected[rule.Rule.ID] = append(synthetic.Expected[rule.Rule.ID], pair.id)
			synthetic.Universe = append(synthetic.Universe, pair.id)
			addPairRowToMarket(rule, frame, pair, &synthMkt, &synthetic)
		}
		for _, id := range previous.Rules[rule.Rule.ID].Held {
			pair, ok := pairs[id]
			if !ok {
				if pair, ok = findPair(rule.Rule, mode, id); !ok {
					continue
				}
				pairs[id] = pair
				synthetic.Universe = append(synthetic.Universe, id)
			}
			if weight := pair.previousWeight(previous); !weight.IsZero() {
				before.Targets[TargetKey(id, dsl.MarketSwap)] = weight
			}
		}
	}
	synthetic.Markets[dsl.MarketSwap] = synthMkt
	if len(frame.Universe) == 0 {
		synthetic.Universe = nil
	}
	sort.Strings(synthetic.Universe)
	if len(frame.Universe) > 0 && len(synthetic.Universe) == 0 {
		return skipped(Decision{Summary: Summary{Universe: len(frame.Universe), Rules: map[string]RuleSummary{}}}, previous, SkipNoData, "没有两条腿都在架的配对")
	}

	// 复用挂在 session 上的合成单市场配对子会话与预编译列计划，避免每根重建 DenseSchema 与 SymbolIndex。
	if session.pairSession == nil || session.pairProgram == nil {
		synth := *program
		synth.Strategy.Market = dsl.SingleMarket(dsl.MarketSwap)
		session.pairProgram = &synth
		ps := &EvalSession{
			Program: &synth,
			Schema:  buildPairSynthSchema(&synth),
			Symbols: NewSymbolIndex([]string{dsl.MarketSwap}, nil),
			weights: newWeightMemo(),
		}
		session.pairSession = ps
	}
	synthProgram := session.pairProgram
	pairSession := session.pairSession
	pairDF := pairSession.loadFrameDirect(synthetic, before)
	pairSession.resetBarScratch(pairDF.Symbols.Len())
	held := indexHeld(before)
	ctx := &pairSession.evalCtx
	*ctx = denseEvalCtx{
		program:  synthProgram,
		mode:     dsl.SingleMarket(dsl.MarketSwap),
		df:       pairDF,
		syms:     pairDF.Symbols,
		schema:   pairDF.Schema,
		session:  pairSession,
		explain:  explain,
		held:     held,
		poolHeld: held,
	}
	ctx.prepareViews(before)
	decision := ctx.evaluateFrame(before)
	if explain {
		sortItems(program, decision.Items)
	}
	if decision.Status != StatusOK {
		decision.State = previous
		return decision
	}
	splitPairTargets(&decision, pairs, mode, previous, quantizationTolerance(program))
	return decision
}

func buildPairSynthSchema(program *dsl.Program) *DenseSchema {
	colSet := make(map[string]struct{})
	colSet["ratio"] = struct{}{}
	for i := range program.Rules {
		r := &program.Rules[i]
		for _, c := range r.Columns() {
			colSet[c] = struct{}{}
		}
		for _, l := range r.Let {
			colSet[l.Name] = struct{}{}
			for _, c := range l.Expression.AllColumns() {
				colSet[c] = struct{}{}
			}
		}
		for _, expr := range r.Expressions() {
			for _, c := range expr.AllColumns() {
				colSet[c] = struct{}{}
			}
		}
		for _, c := range r.Rule.DirectColumns() {
			colSet[c] = struct{}{}
		}
	}
	allCols := sortedSet(colSet)
	colByName := make(map[string]int32, len(allCols))
	for i, c := range allCols {
		colByName[c] = int32(i)
	}
	s := &DenseSchema{
		Program:   program,
		AllCols:   allCols,
		ColByName: colByName,
		RulePlans: make([]ruleDensePlan, len(program.Rules)),
		RuleByID:  make(map[string]int, len(program.Rules)),
	}
	for i := range program.Rules {
		r := &program.Rules[i]
		s.RuleByID[r.Rule.ID] = i
		cols := r.Columns()
		hCols, _ := heldColumns(r)
		rp := ruleDensePlan{
			ruleIdx:      i,
			rule:         r,
			budgetStr:    r.Rule.Weight.Total.String(),
			cols:         s.resolveCols(cols),
			heldCols:     s.resolveCols(hCols),
			groupCol:     -1,
			weightCol:    -1,
			stopCloseCol: -1,
			stopHighCol:  -1,
			stopLowCol:   -1,
			filter:       s.buildExprPlan(r.Filter),
			score:        s.buildExprPlan(r.Score),
			selectWhere:  s.buildExprPlan(r.SelectWhere),
			filterAfter:  s.buildExprPlan(r.FilterAfter),
			thenScore:    s.buildExprPlan(r.ThenScore),
			holdEntry:    s.buildExprPlan(r.HoldEntry),
			holdExit:     s.buildExprPlan(r.HoldExit),
			scale:        s.buildExprPlan(r.Scale),
		}
		if r.Rule.Holding != nil {
			batchKeys := r.Rule.Holding.BatchKeys()
			sortedOffsets := make([]int, len(batchKeys))
			copy(sortedOffsets, batchKeys)
			sort.Ints(sortedOffsets)
			rp.holdingOffsets = sortedOffsets
			rp.holdingBudgets = quant.DivideStableSlice(r.Rule.Weight.Total, len(sortedOffsets), nil)
		}
		if r.Rule.Weight.Method == dsl.WeightMethodColumn && r.Rule.Weight.Column != "" {
			if idx, ok := colByName[r.Rule.Weight.Column]; ok {
				rp.weightCol = idx
			}
		}
		s.RulePlans[i] = rp
	}
	return s
}

func addPairRowToMarket(rule *dsl.CompiledRule, frame Frame, pair pairOf, outMkt *MarketInput, out *Frame) {
	columns := rule.Columns()
	fail := func(column, reason string) {
		if outMkt.Failed[column] == nil {
			outMkt.Failed[column] = make(map[string]string)
		}
		outMkt.Failed[column][pair.id] = reason
	}
	if reason := pairDown(frame, pair); reason != "" {
		for _, column := range columns {
			fail(column, reason)
		}
		return
	}
	rows, aged := map[string]Row{}, false
	complete := true
	for leg, target := range map[string]Target{dsl.LegLong: pair.long, dsl.LegShort: pair.short} {
		market := frame.Markets[target.Market]
		row, ok := market.Rows[target.InstrumentID]
		complete = complete && ok
		rows[leg] = row
		_, young := market.AgedOut[target.InstrumentID]
		aged = aged || young
	}
	if aged {
		out.AgedOut[rule.Rule.ID] = append(out.AgedOut[rule.Rule.ID], pair.id)
	}
	values := map[string]float64{"ratio": decimalFloat(pair.ratio)}
	for _, name := range columns {
		leg, column := dsl.SplitSourceColumn(name)
		if leg == "" {
			continue
		}
		target := pair.long
		if leg == dsl.LegShort {
			target = pair.short
		}
		if reason, failed := frame.Markets[target.Market].Failed[column][target.InstrumentID]; failed {
			fail(name, reason)
			continue
		}
		if value, ok := rows[leg].Values[column]; ok {
			values[name] = value
		}
	}
	if !complete {
		return
	}
	for _, item := range rule.Let {
		if value, ok := letValue(item, pair.id, values); ok {
			values[item.Name] = value
		}
	}
	outMkt.Rows[pair.id] = Row{Values: values}
}
