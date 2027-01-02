package engine

import (
	"math"
	"slices"

	"github.com/mooyang-code/moox/packages/strategycore/dsl"
)

// ---------- 截面 rank/zscore 单 bar 精确缓存 ----------
// 缓存键 = (viewID, kind, innerExprKey, nested?ids:nil, sample)：
//   - sample 是同层所有 sibling normalizer 联合有效之后的有序样本列表；
//   - 命中时做 slices.Equal 精确比对，杜绝哈希碰撞误命中；
//   - 仅保留单 bar 生命周期，每 bar 开始时清空并复用底层切片。

const (
	normKindRank        uint8 = 1
	normKindZScore      uint8 = 2
	normKindExpr        uint8 = 3
	normCacheBucketSize       = 64
	normCacheBucketMask       = normCacheBucketSize - 1
)

type normCacheEntry struct {
	hash    uint64
	next    int
	viewID  int
	kind    uint8
	exprKey string
	nested  bool
	ids     []uint32 // 仅 nested==true 时保存外层输入 ids
	sample  []uint32
	values  []float64 // 按 sample 下标存储：values[k] 对应 sample[k] 的归一化结果
}

type normCache struct {
	buckets [normCacheBucketSize]int
	inited  bool
	entries []normCacheEntry
	used    int
}

func (c *normCache) reset() {
	if !c.inited || c.used > 0 {
		for i := range c.buckets {
			c.buckets[i] = -1
		}
		c.inited = true
		c.used = 0
	}
}

func hashNormKey(viewID int, kind uint8, exprKey string, nested bool, ids, sample []uint32) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	h = (h ^ uint64(viewID)) * prime64
	h = (h ^ uint64(kind)) * prime64
	for i := 0; i < len(exprKey); i++ {
		h = (h ^ uint64(exprKey[i])) * prime64
	}
	h = (h ^ uint64(len(sample))) * prime64
	for _, sym := range sample {
		h = (h ^ uint64(sym)) * prime64
	}
	if nested {
		h = (h ^ 0x9e3779b97f4a7c15) * prime64
		h = (h ^ uint64(len(ids))) * prime64
		for _, sym := range ids {
			h = (h ^ uint64(sym)) * prime64
		}
	}
	return h
}

func (c *normCache) lookup(viewID int, kind uint8, exprKey string, nested bool, ids, sample []uint32) ([]float64, uint64, bool) {
	h := hashNormKey(viewID, kind, exprKey, nested, ids, sample)
	if !c.inited || c.used == 0 {
		return nil, h, false
	}
	for idx := c.buckets[h&normCacheBucketMask]; idx >= 0; idx = c.entries[idx].next {
		e := &c.entries[idx]
		if e.hash == h && e.viewID == viewID && e.kind == kind && e.exprKey == exprKey && e.nested == nested &&
			slices.Equal(e.sample, sample) && (!nested || slices.Equal(e.ids, ids)) {
			return e.values, h, true
		}
	}
	return nil, h, false
}

func (c *normCache) store(h uint64, viewID int, kind uint8, exprKey string, nested bool, ids, sample []uint32, src []float64) {
	if !c.inited {
		c.reset()
	}
	idx := c.used
	if idx >= len(c.entries) {
		c.entries = append(c.entries, normCacheEntry{})
	}
	c.used++
	b := h & normCacheBucketMask
	e := &c.entries[idx]
	e.hash = h
	e.next = c.buckets[b]
	e.viewID = viewID
	e.kind = kind
	e.exprKey = exprKey
	e.nested = nested
	if nested {
		e.ids = copyU32Slice(e.ids, ids)
	} else {
		e.ids = e.ids[:0]
	}
	e.sample = copyU32Slice(e.sample, sample)
	e.values = ensureFloatSlice(e.values, len(sample))
	for i, sym := range sample {
		e.values[i] = src[sym]
	}
	c.buckets[b] = idx
}

// ---------- 基数排序 / 小规模比较排序（确保 -0.0 == +0.0）与截面运算 ----------

type symFloat struct {
	key   uint64
	sym   uint32
	order uint32 // 稳定打破同分序号
}

// floatToSortableUint64 将有限 float64 映射为保序 uint64，并规范化 -0.0 == +0.0。
func floatToSortableUint64(v float64) uint64 {
	if v == 0 {
		v = 0 // 消除 -0.0 符号位，确保 -0.0 与 +0.0 键值严格相等
	}
	u := math.Float64bits(v)
	if u&(1<<63) != 0 {
		return ^u
	}
	return u ^ (1 << 63)
}

// sortSymFloat 按 key 升序排序（n <= 32 插入排序，其余走稳定 LSD 8-bit 基数排序；零闭包/零间接调用开销）。
func sortSymFloat(items []symFloat, tmp []symFloat, tieBreakOrder bool) []symFloat {
	n := len(items)
	if n <= 1 {
		return items
	}
	if n <= 32 {
		for i := 1; i < n; i++ {
			cur := items[i]
			j := i - 1
			for j >= 0 && (items[j].key > cur.key || (tieBreakOrder && items[j].key == cur.key && items[j].order > cur.order)) {
				items[j+1] = items[j]
				j--
			}
			items[j+1] = cur
		}
		return items
	}
	return radixSortSymFloat(items, tmp)
}

// radixSortSymFloat 对 symFloat 切片按 key 升序做稳定 LSD 8-bit 基数排序（零堆分配，自动跳过全同字节轮次）。
func radixSortSymFloat(items []symFloat, tmp []symFloat) []symFloat {
	n := len(items)
	if n <= 1 {
		return items
	}
	if cap(tmp) < n {
		tmp = make([]symFloat, n)
	} else {
		tmp = tmp[:n]
	}
	src, dst := items, tmp
	for shift := uint(0); shift < 64; shift += 8 {
		var count [256]int
		firstByte := byte(src[0].key >> shift)
		allSame := true
		for i := 0; i < n; i++ {
			b := byte(src[i].key >> shift)
			count[b]++
			if b != firstByte {
				allSame = false
			}
		}
		if allSame {
			continue
		}
		sum := 0
		for i := 0; i < 256; i++ {
			c := count[i]
			count[i] = sum
			sum += c
		}
		for i := 0; i < n; i++ {
			b := byte(src[i].key >> shift)
			dst[count[b]] = src[i]
			count[b]++
		}
		src, dst = dst, src
	}
	if &src[0] != &items[0] {
		copy(items, src)
	}
	return items
}

// densePercentileRank 计算截面百分位名次 [0, 1]（同分取平均名次、单样本记 0.5），-0.0 == +0.0。
func densePercentileRank(sample []uint32, values []float64, out []float64, session *EvalSession) {
	n := len(sample)
	if n == 0 {
		return
	}
	if n == 1 {
		out[sample[0]] = 0.5
		return
	}
	if cap(session.sortPairs) < n {
		session.sortPairs = make([]symFloat, n)
	} else {
		session.sortPairs = session.sortPairs[:n]
	}
	if n > 32 && cap(session.sortTmp) < n {
		session.sortTmp = make([]symFloat, n)
	}
	pairs := session.sortPairs
	for i, sym := range sample {
		pairs[i] = symFloat{key: floatToSortableUint64(values[sym]), sym: sym}
	}
	sortSymFloat(pairs, session.sortTmp, false)
	denom := float64(n - 1)
	for i := 0; i < n; {
		j := i + 1
		for j < n && pairs[j].key == pairs[i].key {
			j++
		}
		rank := float64((float64(i+1) + float64(j)) * 0.5)
		res := (rank - 1) / denom
		for k := i; k < j; k++ {
			out[pairs[k].sym] = res
		}
		i = j
	}
}

// denseZScore 按 sample 传入顺序做截面标准化（严格保持 select.then 累加顺序，避免 FMA）。
func denseZScore(sample []uint32, values []float64, out []float64) {
	n := len(sample)
	if n == 0 {
		return
	}
	scale := 0.0
	for _, sym := range sample {
		scale = math.Max(scale, math.Abs(values[sym]))
	}
	if scale == 0 || math.IsInf(scale, 0) || math.IsNaN(scale) {
		fill := 0.0
		if math.IsInf(scale, 0) || math.IsNaN(scale) {
			fill = math.NaN()
		}
		for _, sym := range sample {
			out[sym] = fill
		}
		return
	}
	invN := float64(n)
	mean := 0.0
	for _, sym := range sample {
		mean += values[sym] / scale
	}
	mean /= invN
	variance := 0.0
	for _, sym := range sample {
		delta := values[sym]/scale - mean
		variance += float64(delta * delta)
	}
	variance /= invN
	deviation := math.Sqrt(variance)
	flat := deviation <= zeroVarianceTolerance
	for _, sym := range sample {
		if flat {
			out[sym] = 0
			continue
		}
		out[sym] = (values[sym]/scale - mean) / deviation
	}
}

// denseOrderByRank 将 live 标的按分数排序（bottom=true 升序、false 降序），同分按标的 ID 升序（-0.0 == +0.0）。
// inputAlphaSorted 为 true 表示 live 已按标的 ID 升序，稳定基数排序天然保持同分次序；否则对同分连续段按 alphaRank 排序。
func denseOrderByRank(live []uint32, scores []float64, bottom bool, syms *SymbolIndex, session *EvalSession, inputAlphaSorted bool, dst []uint32) []uint32 {
	n := len(live)
	if cap(dst) < n {
		dst = make([]uint32, n)
	} else {
		dst = dst[:n]
	}
	if n == 0 {
		return dst
	}
	if n == 1 {
		dst[0] = live[0]
		return dst
	}
	if cap(session.sortPairs) < n {
		session.sortPairs = make([]symFloat, n)
	} else {
		session.sortPairs = session.sortPairs[:n]
	}
	if n > 32 && cap(session.sortTmp) < n {
		session.sortTmp = make([]symFloat, n)
	}
	pairs := session.sortPairs
	if inputAlphaSorted {
		for i, sym := range live {
			key := floatToSortableUint64(scores[sym])
			if !bottom {
				key = ^key
			}
			pairs[i] = symFloat{key: key, sym: sym, order: uint32(i)}
		}
	} else {
		for i, sym := range live {
			key := floatToSortableUint64(scores[sym])
			if !bottom {
				key = ^key
			}
			pairs[i] = symFloat{key: key, sym: sym, order: syms.AlphaRank(sym)}
		}
	}
	sortSymFloat(pairs, session.sortTmp, true)
	if n > 32 && !inputAlphaSorted {
		// 基数排序后对同分段按 order（alphaRank）升序打破平分
		for i := 0; i < n; {
			j := i + 1
			for j < n && pairs[j].key == pairs[i].key {
				j++
			}
			if j-i > 1 {
				for a := i + 1; a < j; a++ {
					cur := pairs[a]
					b := a - 1
					for b >= i && pairs[b].order > cur.order {
						pairs[b+1] = pairs[b]
						b--
					}
					pairs[b+1] = cur
				}
			}
			i = j
		}
	}
	for i := 0; i < n; i++ {
		dst[i] = pairs[i].sym
	}
	return dst
}

// denseSelectTopK 在 live（已按标的 ID 升序）上用大小为 k 的最大堆选出前 k 名并按严格排名顺序返回，
// 与 denseOrderByRank(live, scores, bottom, ...)[:k] 逐位等价，无需对全部 N 个标的排序。
func denseSelectTopK(live []uint32, scores []float64, bottom bool, k int, session *EvalSession, dst []uint32) []uint32 {
	if k <= 0 || len(live) == 0 {
		return dst[:0]
	}
	if k > len(live) {
		k = len(live)
	}
	if cap(session.sortPairs) < k {
		session.sortPairs = make([]symFloat, k)
	}
	heap := session.sortPairs[:0]
	worse := func(a, b symFloat) bool {
		return a.key > b.key || (a.key == b.key && a.order > b.order)
	}
	for i, sym := range live {
		key := floatToSortableUint64(scores[sym])
		if !bottom {
			key = ^key
		}
		item := symFloat{key: key, sym: sym, order: uint32(i)}
		if len(heap) < k {
			heap = append(heap, item)
			idx := len(heap) - 1
			for idx > 0 {
				parent := (idx - 1) >> 1
				if !worse(heap[idx], heap[parent]) {
					break
				}
				heap[idx], heap[parent] = heap[parent], heap[idx]
				idx = parent
			}
			continue
		}
		// 仅当 item 严格优于堆顶（当前 top-k 里最差的那个）时入堆下沉
		if !worse(heap[0], item) {
			continue
		}
		heap[0] = item
		idx := 0
		for {
			left := idx*2 + 1
			if left >= k {
				break
			}
			worst := left
			if right := left + 1; right < k && worse(heap[right], heap[left]) {
				worst = right
			}
			if !worse(heap[worst], heap[idx]) {
				break
			}
			heap[idx], heap[worst] = heap[worst], heap[idx]
			idx = worst
		}
	}
	// 对选出的 k 个胜者按 (key, order) 升序排列
	for i := 1; i < len(heap); i++ {
		cur := heap[i]
		j := i - 1
		for j >= 0 && worse(heap[j], cur) {
			heap[j+1] = heap[j]
			j--
		}
		heap[j+1] = cur
	}
	if cap(dst) < len(heap) {
		dst = make([]uint32, len(heap))
	} else {
		dst = dst[:len(heap)]
	}
	for i, it := range heap {
		dst[i] = it.sym
	}
	return dst
}

// ---------- 高速字节码绑定与表达式求值 ----------

func bindExprView(view *DenseMarketView, plan *exprPlan, normCols [][]float64, out *dsl.DenseBindings) {
	out.RowPresent = nil
	out.CurPresent = nil
	if n := len(plan.curCols); n > 0 {
		if cap(out.CurCols) < n {
			out.CurCols = make([][]float64, n)
		} else {
			out.CurCols = out.CurCols[:n]
		}
		for i, c := range plan.curCols {
			out.CurCols[i] = view.ColValues[c]
		}
	} else {
		out.CurCols = out.CurCols[:0]
	}
	if n := len(plan.prevCols); n > 0 {
		if cap(out.PrevCols) < n {
			out.PrevCols = make([][]float64, n)
		} else {
			out.PrevCols = out.PrevCols[:n]
		}
		for i, pc := range plan.prevCols {
			out.PrevCols[i] = view.PrevColValues[pc]
		}
	} else {
		out.PrevCols = out.PrevCols[:0]
	}
	out.NormCols = normCols
	if n := len(plan.paramCols); n > 0 {
		if cap(out.ParamCols) < n {
			out.ParamCols = make([][]float64, n)
		} else {
			out.ParamCols = out.ParamCols[:n]
		}
		for i, pi := range plan.paramCols {
			if pi >= 0 && int(pi) < len(view.ParamValues) {
				out.ParamCols[i] = view.ParamValues[pi]
			} else {
				out.ParamCols[i] = nil
			}
		}
	} else {
		out.ParamCols = out.ParamCols[:0]
	}
}

// bindExprViewChecked 在可能缺行/缺列的慢路径上附加 RowPresent 与 CurPresent 位图，
// 让字节码 VM 在执行 opLoadCol 时按短路控制流即时判定主列存在，同时保持 opLoadBar0 / opLoadSrcCol 缺键为 0.0。
func bindExprViewChecked(view *DenseMarketView, plan *exprPlan, out *dsl.DenseBindings) {
	bindExprView(view, plan, nil, out)
	out.RowPresent = view.RowPresent
	n := len(plan.curCols)
	if n == 0 {
		out.CurPresent = nil
		return
	}
	if cap(out.CurPresent) < n {
		out.CurPresent = make([][]uint64, n)
	} else {
		out.CurPresent = out.CurPresent[:n]
	}
	for i, c := range plan.curCols {
		if c >= 0 {
			out.CurPresent[i] = view.ColPresent[c]
		} else {
			out.CurPresent[i] = nil
		}
	}
}

// denseRowHas 在 O(len(curCols)+len(prevCols)) 位测试内判断标的 sym 是否具备表达式直接引用的全部当期与上一根列。
func denseRowHas(view *DenseMarketView, plan *exprPlan, sym uint32) bool {
	if !hasBit(view.RowPresent, sym) {
		return len(plan.curCols) == 0 && len(plan.prevCols) == 0
	}
	for _, c := range plan.curCols {
		if c < 0 || !hasBit(view.ColPresent[c], sym) {
			return false
		}
	}
	for _, pc := range plan.prevCols {
		if pc < 0 || !hasBit(view.PrevColPresent[pc], sym) {
			return false
		}
	}
	return true
}

func denseRunBool(plan *exprPlan, bind *dsl.DenseBindings, sym uint32, id string, score float64) (bool, error) {
	ok, err := plan.expr.EvalBoolAt(bind, sym, id, score)
	if err != nil {
		return false, errExprRuntime
	}
	return ok, nil
}

type denseNumericResult struct {
	values  []float64 // 按 symIdx 索引（由 session.allocNormCol 分配，生命周期至下一次 resetBarScratch）
	failed  []string  // 仅当 failedBit 置位时有效（按 symIdx 索引）
	failBit []uint64
}

// denseEvaluateNumeric 在有序样本 ids 上执行数值表达式（支持任意层嵌套 rank/zscore 与跨规则精确缓存）。
func denseEvaluateNumeric(viewID int, view *DenseMarketView, plan *exprPlan, ids []uint32, syms *SymbolIndex, session *EvalSession, needReason bool) denseNumericResult {
	numSyms := syms.Len()
	values := session.allocNormCol(numSyms)
	failBit := session.allocBitset(numSyms)
	var failed []string
	if needReason {
		failed = make([]string, numSyms)
	}

	// 同 bar 跨规则完整数值表达式精确缓存（仅在无失败样本且无需失败明细文本时命中/写入，如多空对称规则共享同一 score）。
	var exprCacheHash uint64
	tryExprCache := !needReason && len(plan.normalizers) > 0 && len(ids) > 0
	if tryExprCache {
		if cached, h, hit := session.normCache.lookup(viewID, normKindExpr, plan.expr.Source, false, nil, ids); hit {
			for k, sym := range ids {
				values[sym] = cached[k]
			}
			return denseNumericResult{values: values, failBit: failBit}
		} else {
			exprCacheHash = h
		}
	}

	numNorms := len(plan.normalizers)
	var sample []uint32
	var normCols [][]float64
	var innersStack [8]denseNumericResult
	anyFailed := false
	if numNorms == 0 {
		sample = ids
	} else {
		var inners []denseNumericResult
		if numNorms <= len(innersStack) {
			inners = innersStack[:numNorms]
		} else {
			inners = make([]denseNumericResult, numNorms)
		}
		for i, innerPlan := range plan.normalizers {
			inners[i] = denseEvaluateNumeric(viewID, view, innerPlan, ids, syms, session, needReason)
			for _, sym := range ids {
				if hasBit(inners[i].failBit, sym) && !hasBit(failBit, sym) {
					setBit(failBit, sym)
					if needReason {
						failed[sym] = inners[i].failed[sym]
					}
					anyFailed = true
				}
			}
		}
		if !anyFailed {
			sample = ids
		} else {
			sample = make([]uint32, 0, len(ids))
			for _, sym := range ids {
				if !hasBit(failBit, sym) {
					sample = append(sample, sym)
				}
			}
		}
		normCols = session.allocNormCols(numNorms)
		for i, norm := range plan.expr.Normalizers {
			col := session.allocNormCol(numSyms)
			normCols[i] = col
			if len(sample) == 0 {
				continue
			}
			kind := normKindZScore
			if norm.Kind == "rank" {
				kind = normKindRank
			}
			nested := len(norm.Inner.Normalizers) > 0
			exprKey := norm.Inner.Source
			cached, h, hit := session.normCache.lookup(viewID, kind, exprKey, nested, ids, sample)
			if hit {
				for k, sym := range sample {
					col[sym] = cached[k]
				}
				continue
			}
			if kind == normKindRank {
				densePercentileRank(sample, inners[i].values, col, session)
			} else {
				denseZScore(sample, inners[i].values, col)
			}
			session.normCache.store(h, viewID, kind, exprKey, nested, ids, sample, col)
		}
	}

	bind := &session.evalBind
	bindExprView(view, plan, normCols, bind)
	expr := plan.expr
	for _, sym := range sample {
		if !denseRowHas(view, plan, sym) {
			setBit(failBit, sym)
			anyFailed = true
			if needReason {
				failed[sym] = scoreRuntimeReason
			}
			continue
		}
		number, err := expr.EvalFloatAt(bind, sym, syms.ID(sym), 0)
		if err != nil {
			setBit(failBit, sym)
			anyFailed = true
			if needReason {
				failed[sym] = scoreRuntimeReason
			}
			continue
		}
		if math.IsNaN(number) || math.IsInf(number, 0) {
			setBit(failBit, sym)
			anyFailed = true
			if needReason {
				failed[sym] = "score_invalid"
			}
			continue
		}
		values[sym] = number
	}
	if tryExprCache && !anyFailed {
		session.normCache.store(exprCacheHash, viewID, normKindExpr, plan.expr.Source, false, nil, ids, values)
	}
	return denseNumericResult{values: values, failed: failed, failBit: failBit}
}
