package quant

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/rand"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestDecimalCanonicalArithmetic(t *testing.T) {
	a := Must("1.25")
	b := Must("0.75")
	require.Equal(t, "2", a.Add(b).String())
	require.Equal(t, "0.5", a.Sub(b).String())
	require.Equal(t, "-1.25", a.Neg().String())
	for _, raw := range []string{"", "-", "1e3", "+1", ".5", "1.", "01", "-01", "NaN", "Inf", "1.1234567890123456789", "1000000000000000000", "-1000000000000000000"} {
		_, err := Parse(raw)
		require.Error(t, err, raw)
	}
	// -0 与 -0.0 规范化为正零，且与 Zero() 值相等。
	for _, raw := range []string{"0", "-0", "0.0", "-0.000000000000000000"} {
		v, err := Parse(raw)
		require.NoError(t, err, raw)
		require.Equal(t, Zero(), v, raw)
		require.False(t, v.IsNegative(), raw)
		require.Equal(t, "0", v.String(), raw)
	}
}

// DSL 数字字面量限制长度、指数与量级：1e999999 这类写法不能展开成巨大的整数拖垮进程。
func TestParseLiteralBoundsMagnitude(t *testing.T) {
	for _, raw := range []string{".5", "+0.5", "5e-1", "999999999", "1e8", "1.", "-.25", "0.5000000000000000000000", "0.000000000000000000000", "999999999.999999999999999999", "1e-18", "100e-20"} {
		if _, err := ParseLiteral(raw); err != nil {
			t.Fatalf("%s 应可解析：%v", raw, err)
		}
	}
	started := time.Now()
	for _, raw := range []string{"1e999999", "1e31", "0e31", "1e-31", "1e9", "-1000000000", "1e-19", ".", "+.", "-.", "1..2", "1e", "1e+", strings.Repeat("9", 65)} {
		if _, err := ParseLiteral(raw); !errors.Is(err, ErrInvalidDecimal) || len(err.Error()) > 200 {
			t.Fatalf("%s 应以简短的错误拒绝：%v", raw, err)
		}
	}
	if elapsed := time.Since(started); elapsed > 100*time.Millisecond {
		t.Fatalf("拒绝超大字面量不应展开计算：耗时 %s", elapsed)
	}
}

// DivideProportional 的各份之和恰好等于 total：剩下的最小单位补给靠前的键，不因逐份截断而少掉零头。
func TestDivideProportionalSumsExactly(t *testing.T) {
	keys := []string{"a", "b", "c"}
	shares := DivideProportional(Must("1"), keys, []int64{3, 2, 1})
	sum := Zero()
	for _, key := range keys {
		sum = sum.Add(shares[key])
	}
	if sum.Cmp(Must("1")) != 0 {
		t.Fatalf("各份之和应恰好为 1：%s（%v）", sum.String(), shares)
	}
	if shares["a"].Cmp(shares["b"]) <= 0 || shares["b"].Cmp(shares["c"]) <= 0 {
		t.Fatalf("份数越大分得越多：%v", shares)
	}
	// 200 份时之和仍然精确。
	many := make([]string, 200)
	parts := make([]int64, 200)
	for i := range many {
		many[i], parts[i] = fmt.Sprintf("k%03d", i), int64(200-i)
	}
	total := Zero()
	for _, share := range DivideProportional(Must("0.9"), many, parts) {
		total = total.Add(share)
	}
	if total.Cmp(Must("0.9")) != 0 {
		t.Fatalf("200 份之和应恰好为 0.9：%s", total.String())
	}
}

func TestRatRoundTrip(t *testing.T) {
	for _, raw := range []string{"0", "0.4", "-0.333333333333333333", "123.000000000000000001", "999999999.999999999999999999", "-999999999999999999.999999999999999999"} {
		if got := FromRat(Must(raw).Rat()).String(); got != Must(raw).String() {
			t.Errorf("%s 经有理数往返后变成 %s", raw, got)
		}
	}
}

func TestJSONRoundTrip(t *testing.T) {
	type payload struct {
		Targets map[string]Decimal `json:"targets,omitempty"`
		Zero    Decimal            `json:"zero"`
	}
	in := payload{
		Targets: map[string]Decimal{
			"BTC|swap": Must("-0.3333"),
			"ETH|spot": Must("0.6667"),
		},
		Zero: Zero(),
	}
	raw, err := json.Marshal(in)
	require.NoError(t, err)
	require.Equal(t, `{"targets":{"BTC|swap":"-0.3333","ETH|spot":"0.6667"},"zero":"0"}`, string(raw))

	var out payload
	require.NoError(t, json.Unmarshal(raw, &out))
	require.Equal(t, in, out)

	// 转义 JSON 字符串也应正确解析，非法值报错。
	var esc Decimal
	require.NoError(t, json.Unmarshal([]byte(`"\u0030.5"`), &esc))
	require.Equal(t, Must("0.5"), esc)

	var bad Decimal
	require.Error(t, json.Unmarshal([]byte(`"not-a-number"`), &bad))
	require.Error(t, json.Unmarshal([]byte(`123`), &bad))
}

// 验证 256 位栈上乘除法与 math/big.Int 完全一致（覆盖 Knuth D6 回退、各类前导零与边界值）。
func TestU256MulDivAgainstBigInt(t *testing.T) {
	u256ToBig := func(w [4]uint64) *big.Int {
		out := new(big.Int)
		for i := 3; i >= 0; i-- {
			out.Lsh(out, 64)
			out.Or(out, new(big.Int).SetUint64(w[i]))
		}
		return out
	}
	u128ToBig := func(hi, lo uint64) *big.Int {
		out := new(big.Int).SetUint64(hi)
		out.Lsh(out, 64)
		return out.Or(out, new(big.Int).SetUint64(lo))
	}

	// 1. 显式对抗用例（含触发 Knuth Algorithm D D6 修正的构造）
	edgeDivs := []struct {
		u        [4]uint64
		vHi, vLo uint64
	}{
		{[4]uint64{0, 0, ^uint64(0), (1 << 63) - 1}, 1 << 63, ^uint64(0)},
		{[4]uint64{^uint64(0), ^uint64(0), ^uint64(0), ^uint64(0)}, ^uint64(0), ^uint64(0)},
		{[4]uint64{0, 0, 0, 1 << 63}, 1 << 63, 1},
		{[4]uint64{1, ^uint64(0) - 1, ^uint64(0), 0x7fffffffffffffff}, 0x8000000000000000, ^uint64(0)},
		{[4]uint64{0, 0, 1, 0}, 1, ^uint64(0)},
		{[4]uint64{0, 0, 0, 1}, 0, 1},
		{[4]uint64{12345, 0, 0, 0}, 1, 0},
		{[4]uint64{^uint64(0), ^uint64(0), 0, 0}, 1, 0},
		{[4]uint64{0, 1, 0, 0}, 1, 0},
	}
	for _, tc := range edgeDivs {
		q, rHi, rLo := div256By128(tc.u, tc.vHi, tc.vLo)
		wantQ, wantR := new(big.Int).QuoRem(u256ToBig(tc.u), u128ToBig(tc.vHi, tc.vLo), new(big.Int))
		require.Equal(t, wantQ.String(), u256ToBig(q).String(), "u=%x v=%x:%x", tc.u, tc.vHi, tc.vLo)
		require.Equal(t, wantR.String(), u128ToBig(rHi, rLo).String(), "u=%x v=%x:%x", tc.u, tc.vHi, tc.vLo)
	}

	// 2. 30,000 组随机 128×128 乘法与 256÷128 除法对拍
	rng := rand.New(rand.NewSource(20260417))
	for i := 0; i < 30_000; i++ {
		aHi, aLo := rng.Uint64(), rng.Uint64()
		bHi, bLo := rng.Uint64(), rng.Uint64()
		prod := mul128(aHi, aLo, bHi, bLo)
		wantProd := new(big.Int).Mul(u128ToBig(aHi, aLo), u128ToBig(bHi, bLo))
		if u256ToBig(prod).Cmp(wantProd) != 0 {
			t.Fatalf("mul128 不符：a=%x:%x b=%x:%x", aHi, aLo, bHi, bLo)
		}

		// 随机覆盖多种前导零位宽
		u := [4]uint64{rng.Uint64(), rng.Uint64(), rng.Uint64(), rng.Uint64()}
		switch i % 6 {
		case 0:
			u[3] = 0
		case 1:
			u[3], u[2] = 0, 0
		case 2:
			u[3] &= (1 << (rng.Intn(63) + 1)) - 1
		}
		vHi, vLo := rng.Uint64(), rng.Uint64()
		switch i % 5 {
		case 0:
			vHi = 0
			if vLo == 0 {
				vLo = 1
			}
		case 1:
			vHi |= 1 << 63 // s == 0
		case 2:
			vHi = 1 // s == 63
		case 3:
			vHi = 1 << uint(rng.Intn(64))
		}
		if vHi == 0 && vLo == 0 {
			vLo = 1
		}
		q, rHi, rLo := div256By128(u, vHi, vLo)
		wantQ, wantR := new(big.Int).QuoRem(u256ToBig(u), u128ToBig(vHi, vLo), new(big.Int))
		if u256ToBig(q).Cmp(wantQ) != 0 || u128ToBig(rHi, rLo).Cmp(wantR) != 0 {
			t.Fatalf("div256By128 不符：u=%x v=%x:%x gotQ=%s wantQ=%s gotR=%s wantR=%s",
				u, vHi, vLo, u256ToBig(q), wantQ, u128ToBig(rHi, rLo), wantR)
		}
	}
}

// 合法量级边界证明：所有合法 DSL 字面量（< 10^9）在 Mul、Div（商远大于 170）和 DivideProportional 下
// 256 位中间算术永不溢出，且与 *big.Int 逐位一致。
func TestLegalBoundsNoOverflowAndExactParity(t *testing.T) {
	maxLit := Must("999999999.999999999999999999")
	prod := maxLit.Mul(maxLit)
	wantProdBig := new(big.Int).Quo(new(big.Int).Mul(maxLit.bigUnits(), maxLit.bigUnits()), scaleBig)
	require.Equal(t, fromBigUnits(wantProdBig), prod)
	// 乘积 < 10^18，应可无损往返 String() -> Parse()
	roundTrip, err := Parse(prod.String())
	require.NoError(t, err)
	require.Equal(t, prod, roundTrip)

	// Div 商远超过 170（128 位中间值会溢出的阈值）
	divCases := [][2]string{
		{"999999999.999999999999999999", "0.000001"},
		{"-999999999", "0.000000001"},
		{"1000000", "3"},
		{"1", "0.000000000000000001"},
		{"170.5", "0.5"},
		{"999999999", "999999999.999999999999999999"},
	}
	for _, tc := range divCases {
		a, b := Must(tc[0]), Must(tc[1])
		got := a.Div(b)
		want := new(big.Int).Quo(new(big.Int).Mul(a.bigUnits(), scaleBig), b.bigUnits())
		require.Equal(t, fromBigUnits(want), got, "%s / %s", tc[0], tc[1])
	}

	// 大量随机四则运算、截断、舍入与 *big.Int 对拍
	rng := rand.New(rand.NewSource(987654321))
	randDec := func(maxWhole int64) Decimal {
		whole := rng.Int63n(maxWhole)
		frac := rng.Int63n(int64(scaleU64))
		neg := rng.Intn(2) == 0
		hi, lo := bitsMulAdd(uint64(whole), scaleU64, uint64(frac))
		return fromMag(neg, hi, lo)
	}
	for i := 0; i < 10_000; i++ {
		a := randDec(1_000_000_000)
		b := randDec(1_000_000_000)
		aB, bB := a.bigUnits(), b.bigUnits()

		require.Equal(t, fromBigUnits(new(big.Int).Add(aB, bB)), a.Add(b))
		require.Equal(t, fromBigUnits(new(big.Int).Sub(aB, bB)), a.Sub(b))
		require.Equal(t, fromBigUnits(new(big.Int).Quo(new(big.Int).Mul(aB, bB), scaleBig)), a.Mul(b))
		require.Equal(t, aB.Cmp(bB), a.Cmp(b))

		// 避免除以极小数导致 128 位结果溢出，限制 |b| >= 1e-6 时 |a/b| < 10^15
		if b.Abs().Cmp(Must("0.000001")) >= 0 {
			require.Equal(t, fromBigUnits(new(big.Int).Quo(new(big.Int).Mul(aB, scaleBig), bB)), a.Div(b))
		}

		// TruncateTo / RoundTo 对拍
		p := rng.Intn(scaleDigits + 2)
		if p < scaleDigits {
			step := new(big.Int).SetUint64(pow10U64[scaleDigits-p])
			wantTrunc := new(big.Int).Mul(new(big.Int).Quo(aB, step), step)
			require.Equal(t, fromBigUnits(wantTrunc), a.TruncateTo(p))

			half := new(big.Int).Rsh(step, 1)
			wantRound := new(big.Int).Abs(aB)
			wantRound.Add(wantRound, half)
			wantRound.Quo(wantRound, step)
			wantRound.Mul(wantRound, step)
			if aB.Sign() < 0 {
				wantRound.Neg(wantRound)
			}
			require.Equal(t, fromBigUnits(wantRound), a.RoundTo(p))
		}

		// String -> Parse 往返
		parsed, err := Parse(a.String())
		require.NoError(t, err)
		require.Equal(t, a, parsed)
	}
}

func bitsMulAdd(a, b, add uint64) (uint64, uint64) {
	hi, lo := mulU128By64Exact(0, a, b)
	return mulAddSimple(hi, lo, add)
}

func mulAddSimple(hi, lo, add uint64) (uint64, uint64) {
	sum := lo + add
	if sum < lo {
		hi++
	}
	return hi, sum
}

// 验证 ApplyCap 与 ApplyRatioCap 和精确 *big.Rat 逐轮封顶完全一致。
func TestApplyCapAndRatioCapParityWithBigRat(t *testing.T) {
	rng := rand.New(rand.NewSource(424242))
	for iter := 0; iter < 5_000; iter++ {
		n := 1 + rng.Intn(25)
		total := Must(fmt.Sprintf("%d.%04d", rng.Intn(5), 1+rng.Intn(9999)))
		if total.IsZero() {
			total = One()
		}
		var weights []Decimal
		if iter%3 == 0 {
			weights = DivideStableSlice(total, n, nil)
		} else if iter%3 == 1 {
			parts := make([]int64, n)
			for i := range parts {
				parts[i] = int64(n - i)
			}
			weights = DivideProportionalSlice(total, parts, nil)
		} else {
			weights = make([]Decimal, n)
			for i := range weights {
				if rng.Intn(10) == 0 {
					weights[i] = Zero()
				} else {
					weights[i] = Must(fmt.Sprintf("0.%06d", rng.Intn(300000)))
				}
			}
		}

		capVal := Must(fmt.Sprintf("0.%04d", 1+rng.Intn(5000)))
		gotCap := ApplyCap(weights, capVal, nil)
		wantCap := applyCapRatFallback(weights, capVal.Rat(), make([]Decimal, n))
		require.Equal(t, wantCap, gotCap, "ApplyCap iter=%d", iter)

		// ApplyRatioCap（模拟 holding / holdCalendar 批次份额上限 cap/total）
		shares := DivideStableSlice(One(), n, nil)
		if iter%2 == 1 {
			parts := make([]int64, n)
			for i := range parts {
				parts[i] = int64(n - i)
			}
			shares = DivideProportionalSlice(One(), parts, nil)
		}
		gotRatio := ApplyRatioCap(shares, capVal, total, nil)
		wantRatio := applyCapRatFallback(shares, new(big.Rat).Quo(capVal.Rat(), total.Rat()), make([]Decimal, n))
		require.Equal(t, wantRatio, gotRatio, "ApplyRatioCap iter=%d cap=%s total=%s", iter, capVal, total)
	}
	// 原地别名（dst == weights）叠加零权重回退路径：回退到 *big.Rat 时不得读取被覆写的 weights。
	aliasW := []Decimal{Must("0.8"), Zero(), Zero()}
	wantAliasCap := applyCapRatFallback(aliasW, Must("0.5").Rat(), make([]Decimal, 3))
	gotAliasCap := ApplyCap(append([]Decimal(nil), aliasW...), Must("0.5"), nil)
	inPlaceCap := append([]Decimal(nil), aliasW...)
	inPlaceCap = ApplyCap(inPlaceCap, Must("0.5"), inPlaceCap)
	require.Equal(t, wantAliasCap, gotAliasCap)
	require.Equal(t, wantAliasCap, inPlaceCap)

	wantAliasRatio := applyCapRatFallback(aliasW, new(big.Rat).Quo(Must("1").Rat(), Must("3").Rat()), make([]Decimal, 3))
	inPlaceRatio := append([]Decimal(nil), aliasW...)
	inPlaceRatio = ApplyRatioCap(inPlaceRatio, Must("1"), Must("3"), inPlaceRatio)
	require.Equal(t, wantAliasRatio, inPlaceRatio)
}

func TestZeroAllocHotPath(t *testing.T) {
	a := Must("123.456789012345678901")
	b := Must("0.333333333333333333")
	capVal := Must("0.2")
	total := Must("0.9")
	parts := []int64{5, 4, 3, 2, 1}
	buf := make([]Decimal, 5)
	bufCap := make([]Decimal, 5)
	shares := DivideProportionalSlice(One(), parts, make([]Decimal, 5))

	require.Zero(t, testing.AllocsPerRun(100, func() { _ = a.Add(b) }), "Add")
	require.Zero(t, testing.AllocsPerRun(100, func() { _ = a.Sub(b) }), "Sub")
	require.Zero(t, testing.AllocsPerRun(100, func() { _ = a.Mul(b) }), "Mul")
	require.Zero(t, testing.AllocsPerRun(100, func() { _ = a.Div(b) }), "Div")
	require.Zero(t, testing.AllocsPerRun(100, func() { _ = a.TruncateTo(4) }), "TruncateTo")
	require.Zero(t, testing.AllocsPerRun(100, func() { _ = a.RoundTo(4) }), "RoundTo")
	require.Zero(t, testing.AllocsPerRun(100, func() { _ = a.Float64() }), "Float64")
	require.Zero(t, testing.AllocsPerRun(100, func() { _, _ = Parse("123.456789012345678901") }), "Parse")
	require.Zero(t, testing.AllocsPerRun(100, func() { _, _ = ParseLiteral("1.25e-3") }), "ParseLiteral")
	require.Zero(t, testing.AllocsPerRun(100, func() { _ = DivideStableSlice(total, 5, buf) }), "DivideStableSlice")
	require.Zero(t, testing.AllocsPerRun(100, func() { _ = DivideProportionalSlice(total, parts, buf) }), "DivideProportionalSlice")
	require.Zero(t, testing.AllocsPerRun(100, func() { _ = ApplyCap(shares, capVal, bufCap) }), "ApplyCap")
	require.Zero(t, testing.AllocsPerRun(100, func() { _ = ApplyRatioCap(shares, capVal, total, bufCap) }), "ApplyRatioCap")
	fvals := []float64{1.25, 2.5, 0.75, 4.0, 3.125}
	require.Zero(t, testing.AllocsPerRun(100, func() { _, _ = DistributeFloat64Weights(total, fvals, buf) }), "DistributeFloat64Weights")
}

func TestDistributeFloat64WeightsParityWithBigRat(t *testing.T) {
	rng := rand.New(rand.NewSource(777888))
	for iter := 0; iter < 3_000; iter++ {
		n := 1 + rng.Intn(30)
		baseExp := rng.Intn(80) - 40
		vals := make([]float64, n)
		sumRat := new(big.Rat)
		rats := make([]*big.Rat, n)
		for i := range vals {
			scale := 1.0
			e := baseExp + rng.Intn(30)
			if e >= 0 {
				scale = float64(uint64(1) << uint(min(e, 50)))
			} else {
				scale = 1.0 / float64(uint64(1)<<uint(min(-e, 50)))
			}
			vals[i] = (0.1 + rng.Float64()*10.0) * scale
			rats[i] = new(big.Rat).SetFloat64(vals[i])
			sumRat.Add(sumRat, rats[i])
		}
		total := Must(fmt.Sprintf("%d.%04d", rng.Intn(4), 1+rng.Intn(9999)))
		got, ok := DistributeFloat64Weights(total, vals, nil)
		require.True(t, ok, "iter=%d", iter)
		totRat := total.Rat()
		for i := range vals {
			want := FromRat(new(big.Rat).Quo(new(big.Rat).Mul(totRat, rats[i]), sumRat))
			require.Equal(t, want, got[i], "iter=%d i=%d", iter, i)
		}
	}
	// 超宽指数跨度（> 60 bit）应返回 ok=false 触发 *big.Rat 回退。
	_, ok := DistributeFloat64Weights(One(), []float64{1e-20, 1e20}, nil)
	require.False(t, ok)
	// 即使 total <= 0，非法 values（NaN / Inf / <= 0）也必须返回 ok=false。
	_, ok = DistributeFloat64Weights(Zero(), []float64{math.NaN(), 1.0}, nil)
	require.False(t, ok)
	_, ok = DistributeFloat64Weights(Zero(), []float64{-1.0, 2.0}, nil)
	require.False(t, ok)

	// DivideStableSlice 在最大正 127 位定点数且 n=1 时不得因预计算 base+1 溢出 panic。
	maxPos := Decimal{hi: ^signBit, lo: ^uint64(0)}
	gotMax := DivideStableSlice(maxPos, 1, nil)
	require.Equal(t, []Decimal{maxPos}, gotMax)
}

func TestDecimalFloat64BitExactParityWithParseFloat(t *testing.T) {
	samples := []Decimal{
		Zero(),
		One(),
		One().Neg(),
		Must("0.05"),
		Must("0.1429"),
		Must("-0.0125"),
		Must("0.333333333333333333"),
		Must("123456789.987654321012345678"),
		Must("-0.000000000000000001"),
	}
	rng := rand.New(rand.NewSource(991122))
	for i := 0; i < 5_000; i++ {
		sign := ""
		if rng.Intn(2) == 1 {
			sign = "-"
		}
		raw := fmt.Sprintf("%s%d.%018d", sign, rng.Intn(10000), rng.Int63n(1_000_000_000_000_000_000))
		samples = append(samples, Must(raw))
	}
	for _, d := range samples {
		want, err := strconv.ParseFloat(d.String(), 64)
		require.NoError(t, err)
		got := d.Float64()
		require.Equal(t, math.Float64bits(want), math.Float64bits(got), "decimal=%s", d.String())
	}
}

func TestDistributeFloat64WeightsCappedParityWithBigRat(t *testing.T) {
	refCapped := func(totalRat, capRat *big.Rat, vals []float64) []Decimal {
		n := len(vals)
		raw := make([]*big.Rat, n)
		active := make([]int, n)
		for i, v := range vals {
			raw[i] = new(big.Rat).SetFloat64(v)
			active[i] = i
		}
		final := make([]*big.Rat, n)
		remBudget := new(big.Rat).Set(totalRat)
		for len(active) > 0 && remBudget.Sign() > 0 {
			remSum := new(big.Rat)
			for _, i := range active {
				remSum.Add(remSum, raw[i])
			}
			var next []int
			capCount := int64(0)
			for _, i := range active {
				lhs := new(big.Rat).Mul(remBudget, raw[i])
				rhs := new(big.Rat).Mul(capRat, remSum)
				if lhs.Cmp(rhs) > 0 {
					final[i] = new(big.Rat).Set(capRat)
					capCount++
				} else {
					next = append(next, i)
				}
			}
			if capCount == 0 {
				for _, i := range active {
					w := new(big.Rat).Mul(remBudget, raw[i])
					w.Quo(w, remSum)
					final[i] = w
				}
				break
			}
			remBudget.Sub(remBudget, new(big.Rat).Mul(capRat, new(big.Rat).SetInt64(capCount)))
			active = next
		}
		out := make([]Decimal, n)
		for i, w := range final {
			if w != nil {
				out[i] = FromRat(w)
			}
		}
		return out
	}

	rng := rand.New(rand.NewSource(20260711))
	buf := make([]Decimal, 64)
	for iter := 0; iter < 3_000; iter++ {
		n := 1 + rng.Intn(40)
		vals := make([]float64, n)
		for i := range vals {
			vals[i] = 0.001 + rng.Float64()*20.0
		}
		total := Must(fmt.Sprintf("0.%04d", 500+rng.Intn(9500)))
		capVal := Must(fmt.Sprintf("0.%04d", 50+rng.Intn(3000)))

		got, ok := DistributeFloat64WeightsCapped(total, capVal, vals, buf)
		if ok {
			want := refCapped(total.Rat(), capVal.Rat(), vals)
			require.Equal(t, want, got, "direct iter=%d", iter)
		}

		gotR, okR := DistributeFloat64WeightsRatioCapped(capVal, total, vals, buf)
		if okR {
			wantR := refCapped(big.NewRat(1, 1), new(big.Rat).Quo(capVal.Rat(), total.Rat()), vals)
			require.Equal(t, wantR, gotR, "ratio iter=%d", iter)
		}
	}

	fvals := []float64{1.25, 2.5, 0.75, 4.0, 3.125, 0.5, 1.8}
	require.Zero(t, testing.AllocsPerRun(100, func() {
		_, _ = DistributeFloat64WeightsCapped(Must("0.25"), Must("0.05"), fvals, buf)
	}), "DistributeFloat64WeightsCapped")
	require.Zero(t, testing.AllocsPerRun(100, func() {
		_, _ = DistributeFloat64WeightsRatioCapped(Must("0.0107"), Must("0.1429"), fvals, buf)
	}), "DistributeFloat64WeightsRatioCapped")
}
