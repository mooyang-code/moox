package quant

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"math/bits"
	"strconv"
	"strings"
	"unsafe"
)

const (
	scaleDigits = 18
	scaleU64    = uint64(1_000_000_000_000_000_000) // 10^18 < 2^60

	signBit uint64 = 1 << 63

	// DSL 数字字面量的量级限制：权重、杠杆等取值远小于这个范围；不加限制时 1e999999 会展开成百万位整数拖垮进程。
	maxLiteralLength        = 64
	maxLiteralExponent      = 30
	maxLiteralIntegerDigits = 9

	// Parse 的量级上限：绝对值严格小于 10^18（即内部单位 < 10^36，远低于 127 位上限约 1.7014×10^38），
	// 保证任意两个合法 DSL 字面量（< 10^9）相乘结果（< 10^18）可无损往返 String() -> Parse()，同时给累加留足百倍以上裕度。
	maxParseIntegerDigits = 18
)

var pow10U64 = [scaleDigits + 1]uint64{
	1,
	10,
	100,
	1_000,
	10_000,
	100_000,
	1_000_000,
	10_000_000,
	100_000_000,
	1_000_000_000,
	10_000_000_000,
	100_000_000_000,
	1_000_000_000_000,
	10_000_000_000_000,
	100_000_000_000_000,
	1_000_000_000_000_000,
	10_000_000_000_000_000,
	100_000_000_000_000_000,
	1_000_000_000_000_000_000,
}

var scaleBig = new(big.Int).SetUint64(scaleU64)

var ErrInvalidDecimal = errors.New("无效的定点数")

// Decimal 是 18 位小数的 128 位符号-幅值定点数（16 字节值类型，零堆分配）。
// hi 的最高位（bit 63）表示符号（1 为负，0 为非负），其余 127 位 (hi &^ signBit, lo) 表示无符号幅值，
// 合法范围 [0, 2^127-1]（约 ±1.7014×10^20）。零值始终规范化为 hi=0, lo=0（无 -0），可直接用 == 比较。
type Decimal struct {
	hi uint64
	lo uint64
}

func fromMag(neg bool, hi, lo uint64) Decimal {
	if hi == 0 && lo == 0 {
		return Decimal{}
	}
	if hi&signBit != 0 {
		panic("quant: 定点数溢出")
	}
	if neg {
		hi |= signBit
	}
	return Decimal{hi: hi, lo: lo}
}

func (d Decimal) mag() (hi, lo uint64) {
	return d.hi &^ signBit, d.lo
}

// ParseLiteral 解析 DSL 中的数字字面量：除 Parse 接受的写法外，还接受 YAML 合法的 .5、+0.5、2e-1 等；
// 精度不能超过定点小数位数，绝对值必须小于 10^9。
func ParseLiteral(raw string) (Decimal, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) == 0 {
		return Decimal{}, ErrInvalidDecimal
	}
	if len(raw) > maxLiteralLength {
		return Decimal{}, fmt.Errorf("%w：数字写法不能超过 %d 个字符", ErrInvalidDecimal, maxLiteralLength)
	}
	pos := 0
	neg := false
	if raw[pos] == '+' || raw[pos] == '-' {
		neg = raw[pos] == '-'
		pos++
	}
	if pos >= len(raw) {
		return Decimal{}, ErrInvalidDecimal
	}

	// 扫描尾数：(\d+\.?\d*|\.\d+)
	var digits [maxLiteralLength]byte
	nDigits := 0
	intDigits := 0
	fracDigits := 0
	sawDot := false
	for pos < len(raw) {
		c := raw[pos]
		if c >= '0' && c <= '9' {
			digits[nDigits] = c
			nDigits++
			if sawDot {
				fracDigits++
			} else {
				intDigits++
			}
			pos++
			continue
		}
		if c == '.' && !sawDot {
			sawDot = true
			pos++
			continue
		}
		break
	}
	// 必须有至少一位数字；若以 '.' 开头则小数部分必须非空。
	if nDigits == 0 || (intDigits == 0 && fracDigits == 0) {
		return Decimal{}, ErrInvalidDecimal
	}

	// 可选指数：[eE]([+-]?\d+)
	exp := 0
	if pos < len(raw) {
		if raw[pos] != 'e' && raw[pos] != 'E' {
			return Decimal{}, ErrInvalidDecimal
		}
		pos++
		if pos >= len(raw) {
			return Decimal{}, ErrInvalidDecimal
		}
		expStart := pos
		if raw[pos] == '+' || raw[pos] == '-' {
			pos++
		}
		if pos >= len(raw) {
			return Decimal{}, ErrInvalidDecimal
		}
		for pos < len(raw) {
			if raw[pos] < '0' || raw[pos] > '9' {
				return Decimal{}, ErrInvalidDecimal
			}
			pos++
		}
		val, err := strconv.Atoi(raw[expStart:pos])
		if err != nil || val > maxLiteralExponent || val < -maxLiteralExponent {
			return Decimal{}, fmt.Errorf("%w：指数的绝对值不能超过 %d", ErrInvalidDecimal, maxLiteralExponent)
		}
		exp = val
	}

	// 去掉首尾零得到有效数字序列 M 与有效十进制指数 effExp（值 = M * 10^effExp）。
	start := 0
	for start < nDigits && digits[start] == '0' {
		start++
	}
	if start == nDigits {
		return Decimal{}, nil
	}
	end := nDigits
	for end > start && digits[end-1] == '0' {
		end--
	}
	sigLen := end - start
	effExp := exp - fracDigits + (nDigits - end)

	// 单位 = M * 10^(effExp + scaleDigits)；因 M 末位非零，仅当 effExp + scaleDigits >= 0 时为整数。
	shift := effExp + scaleDigits
	if shift < 0 {
		return Decimal{}, fmt.Errorf("%w：小数位数不能超过 %d 位", ErrInvalidDecimal, scaleDigits)
	}
	// 因 M 首位 >= '1'，M * 10^effExp < 10^9 当且仅当 sigLen + effExp <= 9。
	if sigLen+effExp > maxLiteralIntegerDigits {
		return Decimal{}, fmt.Errorf("%w：绝对值必须小于 10^%d", ErrInvalidDecimal, maxLiteralIntegerDigits)
	}

	// 此时 units < 10^27 < 2^90，完全装在 u128 内。
	var hi, lo uint64
	for i := start; i < end; i++ {
		hi, lo = mulAddU128By10(hi, lo, uint64(digits[i]-'0'))
	}
	for shift > 0 {
		step := shift
		if step > scaleDigits {
			step = scaleDigits
		}
		hi, lo = mulU128By64Exact(hi, lo, pow10U64[step])
		shift -= step
	}
	return fromMag(neg, hi, lo), nil
}

// Parse 解析规范十进制字符串（^-?(0|[1-9][0-9]*)(\.[0-9]+)?$），小数位不超过 18 位，绝对值小于 10^18。
func Parse(raw string) (Decimal, error) {
	if len(raw) == 0 {
		return Decimal{}, ErrInvalidDecimal
	}
	pos := 0
	neg := false
	if raw[pos] == '-' {
		neg = true
		pos++
		if pos >= len(raw) {
			return Decimal{}, ErrInvalidDecimal
		}
	}

	// 整数部分：(0|[1-9][0-9]*)
	wholeStart := pos
	if raw[pos] == '0' {
		pos++
		if pos < len(raw) && raw[pos] != '.' {
			return Decimal{}, ErrInvalidDecimal
		}
	} else if raw[pos] >= '1' && raw[pos] <= '9' {
		pos++
		for pos < len(raw) && raw[pos] >= '0' && raw[pos] <= '9' {
			pos++
		}
	} else {
		return Decimal{}, ErrInvalidDecimal
	}
	wholeLen := pos - wholeStart
	if wholeLen > maxParseIntegerDigits {
		// 先检查后面语法是否合法，语法非法仍返回裸 ErrInvalidDecimal，保持报错语义稳定。
		if pos < len(raw) {
			if raw[pos] != '.' || pos+1 >= len(raw) {
				return Decimal{}, ErrInvalidDecimal
			}
			for i := pos + 1; i < len(raw); i++ {
				if raw[i] < '0' || raw[i] > '9' {
					return Decimal{}, ErrInvalidDecimal
				}
			}
		}
		return Decimal{}, fmt.Errorf("%w：绝对值必须小于 10^%d", ErrInvalidDecimal, maxParseIntegerDigits)
	}

	var whole uint64
	for i := wholeStart; i < pos; i++ {
		whole = whole*10 + uint64(raw[i]-'0')
	}

	var frac uint64
	if pos < len(raw) {
		if raw[pos] != '.' {
			return Decimal{}, ErrInvalidDecimal
		}
		pos++
		fracLen := len(raw) - pos
		if fracLen == 0 || fracLen > scaleDigits {
			return Decimal{}, ErrInvalidDecimal
		}
		for i := pos; i < len(raw); i++ {
			c := raw[i]
			if c < '0' || c > '9' {
				return Decimal{}, ErrInvalidDecimal
			}
			frac = frac*10 + uint64(c-'0')
		}
		frac *= pow10U64[scaleDigits-fracLen]
	}

	hi, lo := bits.Mul64(whole, scaleU64)
	var carry uint64
	lo, carry = bits.Add64(lo, frac, 0)
	hi += carry
	return fromMag(neg, hi, lo), nil
}

func Must(raw string) Decimal {
	value, err := Parse(raw)
	if err != nil {
		panic(err)
	}
	return value
}

func Zero() Decimal { return Decimal{} }
func One() Decimal  { return Decimal{lo: scaleU64} }

// FromInt64 将任意 int64 整数无分配地转换为定点数（|int64| × 10^18 < 9.23×10^36 < 2^127，永不溢出）。
func FromInt64(n int64) Decimal {
	if n == 0 {
		return Decimal{}
	}
	neg := n < 0
	var mag uint64
	if neg {
		mag = uint64(-(n + 1)) + 1
	} else {
		mag = uint64(n)
	}
	hi, lo := bits.Mul64(mag, scaleU64)
	return fromMag(neg, hi, lo)
}

func (d Decimal) Add(other Decimal) Decimal {
	if other.IsZero() {
		return d
	}
	if d.IsZero() {
		return other
	}
	aNeg, bNeg := d.IsNegative(), other.IsNegative()
	aHi, aLo := d.mag()
	bHi, bLo := other.mag()
	if aNeg == bNeg {
		lo, c := bits.Add64(aLo, bLo, 0)
		hi, c2 := bits.Add64(aHi, bHi, c)
		if c2 != 0 || hi&signBit != 0 {
			panic("quant: 定点数加法溢出")
		}
		return fromMag(aNeg, hi, lo)
	}
	cmp := cmpU128(aHi, aLo, bHi, bLo)
	if cmp == 0 {
		return Decimal{}
	}
	if cmp > 0 {
		lo, b := bits.Sub64(aLo, bLo, 0)
		hi := aHi - bHi - b
		return fromMag(aNeg, hi, lo)
	}
	lo, b := bits.Sub64(bLo, aLo, 0)
	hi := bHi - aHi - b
	return fromMag(bNeg, hi, lo)
}

func (d Decimal) Sub(other Decimal) Decimal {
	return d.Add(other.Neg())
}

// Mul 计算两个定点数的乘积并向零截断回 18 位小数（栈上无分配 256 位中间算术）。
func (d Decimal) Mul(other Decimal) Decimal {
	if d.IsZero() || other.IsZero() {
		return Decimal{}
	}
	aHi, aLo := d.mag()
	bHi, bLo := other.mag()
	prod := mul128(aHi, aLo, bHi, bLo)
	q, _ := div256By64(prod, scaleU64)
	if q[3] != 0 || q[2] != 0 || q[1]&signBit != 0 {
		panic("quant: 定点数乘法溢出")
	}
	return fromMag(d.IsNegative() != other.IsNegative(), q[1], q[0])
}

// Div 计算两个定点数的商并向零截断（栈上无分配 256 位中间算术）；除数为 0 时返回 0，需要拒绝时由调用方先检查。
func (d Decimal) Div(other Decimal) Decimal {
	if d.IsZero() || other.IsZero() {
		return Decimal{}
	}
	aHi, aLo := d.mag()
	bHi, bLo := other.mag()
	num := mul128By64(aHi, aLo, scaleU64)
	q, _, _ := div256By128([4]uint64{num[0], num[1], num[2], 0}, bHi, bLo)
	if q[3] != 0 || q[2] != 0 || q[1]&signBit != 0 {
		panic("quant: 定点数除法溢出")
	}
	return fromMag(d.IsNegative() != other.IsNegative(), q[1], q[0])
}

func (d Decimal) Neg() Decimal {
	if d.IsZero() {
		return d
	}
	return Decimal{hi: d.hi ^ signBit, lo: d.lo}
}

// Abs 返回定点数的绝对值。
func (d Decimal) Abs() Decimal {
	return Decimal{hi: d.hi &^ signBit, lo: d.lo}
}

func (d Decimal) Cmp(other Decimal) int {
	aNeg, bNeg := d.IsNegative(), other.IsNegative()
	if aNeg != bNeg {
		if aNeg {
			return -1
		}
		return 1
	}
	cmp := cmpU128(d.hi&^signBit, d.lo, other.hi&^signBit, other.lo)
	if aNeg {
		return -cmp
	}
	return cmp
}

func (d Decimal) IsZero() bool     { return d.hi == 0 && d.lo == 0 }
func (d Decimal) IsNegative() bool { return d.hi&signBit != 0 }

func (d Decimal) String() string {
	if d.IsZero() {
		return "0"
	}
	var buf [64]byte
	return string(d.appendTo(buf[:0]))
}

func (d Decimal) appendTo(dst []byte) []byte {
	if d.IsZero() {
		return append(dst, '0')
	}
	if d.IsNegative() {
		dst = append(dst, '-')
	}
	hi, lo := d.mag()
	qHi, qLo, frac := div128By64(hi, lo, scaleU64)
	dst = appendU128(dst, qHi, qLo)
	if frac == 0 {
		return dst
	}
	var fbuf [scaleDigits]byte
	for i := scaleDigits - 1; i >= 0; i-- {
		fbuf[i] = byte('0' + frac%10)
		frac /= 10
	}
	end := scaleDigits
	for end > 0 && fbuf[end-1] == '0' {
		end--
	}
	dst = append(dst, '.')
	return append(dst, fbuf[:end]...)
}

// Float64 将定点数精确转换为 IEEE-754 最近偶数舍入的 float64（与 strconv.ParseFloat(d.String(), 64) 逐位一致，零堆分配）。
func (d Decimal) Float64() float64 {
	if d.IsZero() {
		return 0
	}
	var buf [64]byte
	out := d.appendTo(buf[:0])
	v, _ := strconv.ParseFloat(unsafe.String(unsafe.SliceData(out), len(out)), 64)
	return v
}

// MarshalJSON 将定点数编码为规范十进制 JSON 字符串（例如 "0.5"），与历史 map[string]string 持久化字节完全一致。
func (d Decimal) MarshalJSON() ([]byte, error) {
	var buf [66]byte
	buf[0] = '"'
	out := d.appendTo(buf[1:1])
	n := len(out)
	buf[1+n] = '"'
	res := make([]byte, n+2)
	copy(res, buf[:n+2])
	return res, nil
}

// UnmarshalJSON 将 JSON 字符串解析为定点数。
func (d *Decimal) UnmarshalJSON(data []byte) error {
	if bytes.Equal(data, []byte("null")) {
		*d = Decimal{}
		return nil
	}
	if len(data) >= 2 && data[0] == '"' && data[len(data)-1] == '"' && bytes.IndexByte(data[1:len(data)-1], '\\') < 0 {
		parsed, err := Parse(string(data[1 : len(data)-1]))
		if err != nil {
			return err
		}
		*d = parsed
		return nil
	}
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return ErrInvalidDecimal
	}
	parsed, err := Parse(raw)
	if err != nil {
		return err
	}
	*d = parsed
	return nil
}

// TruncateTo 向零截断到 places 位小数（0 到 scaleDigits）：绝对值只会变小。目标权重用它保存精度规范：截断不会让权重之和、
// 杠杆、单标的上限等约束从满足变成不满足，多出来的零头留作现金。
func (d Decimal) TruncateTo(places int) Decimal {
	if places < 0 || places >= scaleDigits || d.IsZero() {
		return d
	}
	step := pow10U64[scaleDigits-places]
	hi, lo := d.mag()
	_, _, rem := div128By64(hi, lo, step)
	resLo, b := bits.Sub64(lo, rem, 0)
	resHi := hi - b
	return fromMag(d.IsNegative(), resHi, resLo)
}

// CeilTo 向正无穷方向取整到 places 位小数（0 到 scaleDigits）：非负数存在被舍弃的非零尾数时进一（用于港元印花税向上取整到元、
// 美股 SEC 规费向上取整到美分），负数向零截断。
func (d Decimal) CeilTo(places int) Decimal {
	if places < 0 || places >= scaleDigits || d.IsZero() {
		return d
	}
	step := pow10U64[scaleDigits-places]
	hi, lo := d.mag()
	_, _, rem := div128By64(hi, lo, step)
	if rem == 0 {
		return d
	}
	if d.IsNegative() {
		resLo, b := bits.Sub64(lo, rem, 0)
		resHi := hi - b
		return fromMag(true, resHi, resLo)
	}
	add := step - rem
	resLo, c := bits.Add64(lo, add, 0)
	resHi, c2 := bits.Add64(hi, 0, c)
	if c2 != 0 || resHi&signBit != 0 {
		panic("quant: 定点数向上取整溢出")
	}
	return fromMag(false, resHi, resLo)
}

// FromFloat64 按 IEEE-754 最短精确十进制表示（Ryu 算法）将有限 float64 无分配地转换为定点数（超出 18 位小数的极小尾数向零截断，
// 绝对值须小于 10^18）：例如 0.07 精确转为十进制 0.07，避免二进制浮点近似值直接乘股数引起边界向上取整多算 1 港元/1 美分。
func FromFloat64(v float64) (Decimal, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return Decimal{}, ErrInvalidDecimal
	}
	if v == 0 {
		return Decimal{}, nil
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [64]byte
	raw := strconv.AppendFloat(buf[:0], v, 'e', -1, 64)
	eIdx := bytes.IndexByte(raw, 'e')
	if eIdx <= 0 {
		return Decimal{}, ErrInvalidDecimal
	}
	var digits [32]byte
	nDigits := 0
	fracDigits := 0
	sawDot := false
	for i := 0; i < eIdx; i++ {
		c := raw[i]
		if c == '.' {
			sawDot = true
			continue
		}
		if c < '0' || c > '9' || nDigits >= len(digits) {
			return Decimal{}, ErrInvalidDecimal
		}
		digits[nDigits] = c
		nDigits++
		if sawDot {
			fracDigits++
		}
	}
	exp, err := strconv.Atoi(unsafe.String(unsafe.SliceData(raw[eIdx+1:]), len(raw)-eIdx-1))
	if err != nil {
		return Decimal{}, ErrInvalidDecimal
	}
	// 值 = digits[0..nDigits) * 10^(exp - fracDigits)，整数位数 = exp + 1。
	if exp+1 > maxParseIntegerDigits {
		return Decimal{}, fmt.Errorf("%w：绝对值必须小于 10^%d", ErrInvalidDecimal, maxParseIntegerDigits)
	}
	shift := exp - fracDigits + scaleDigits
	keep := nDigits
	if shift < 0 {
		drop := -shift
		if drop >= keep {
			return Decimal{}, nil
		}
		keep -= drop
		shift = 0
	}
	var hi, lo uint64
	for i := 0; i < keep; i++ {
		hi, lo = mulAddU128By10(hi, lo, uint64(digits[i]-'0'))
	}
	for shift > 0 {
		step := shift
		if step > scaleDigits {
			step = scaleDigits
		}
		hi, lo = mulU128By64Exact(hi, lo, pow10U64[step])
		shift -= step
	}
	return fromMag(neg, hi, lo), nil
}

// RoundTo 四舍五入（远离零）到 places 位小数，用于不参与约束的展示量（例如换手）。
func (d Decimal) RoundTo(places int) Decimal {
	if places < 0 || places >= scaleDigits || d.IsZero() {
		return d
	}
	step := pow10U64[scaleDigits-places]
	half := step >> 1
	hi, lo := d.mag()
	sumLo, c := bits.Add64(lo, half, 0)
	sumHi := hi + c
	_, _, rem := div128By64(sumHi, sumLo, step)
	resLo, b := bits.Sub64(sumLo, rem, 0)
	resHi := sumHi - b
	return fromMag(d.IsNegative(), resHi, resLo)
}

// Rat 返回精确的有理数值，供需要连续多步运算而不想逐步截断的调用方使用。
func (d Decimal) Rat() *big.Rat {
	if d.IsZero() {
		return new(big.Rat)
	}
	return new(big.Rat).SetFrac(d.bigUnits(), scaleBig)
}

func (d Decimal) bigUnits() *big.Int {
	hi, lo := d.mag()
	u := new(big.Int).SetUint64(hi)
	u.Lsh(u, 64)
	u.Or(u, new(big.Int).SetUint64(lo))
	if d.IsNegative() {
		u.Neg(u)
	}
	return u
}

// FromRat 把有理数向零截断到定点精度；分子分母均在 128 位以内时走栈上无分配 256 位快路径。
func FromRat(value *big.Rat) Decimal {
	if value == nil || value.Sign() == 0 {
		return Decimal{}
	}
	num, den := value.Num(), value.Denom()
	neg := num.Sign() < 0
	if nHi, nLo, nOK := bigAbsU128(num); nOK {
		if dHi, dLo, dOK := bigAbsU128(den); dOK && (dHi != 0 || dLo != 0) {
			prod := mul128By64(nHi, nLo, scaleU64)
			q, _, _ := div256By128([4]uint64{prod[0], prod[1], prod[2], 0}, dHi, dLo)
			if q[3] != 0 || q[2] != 0 || q[1]&signBit != 0 {
				panic("quant: 有理数转定点数溢出")
			}
			return fromMag(neg, q[1], q[0])
		}
	}
	units := new(big.Int).Mul(num, scaleBig)
	units.Quo(units, den)
	return fromBigUnits(units)
}

func fromBigUnits(units *big.Int) Decimal {
	if units == nil || units.Sign() == 0 {
		return Decimal{}
	}
	neg := units.Sign() < 0
	hi, lo, ok := bigAbsU128(units)
	if !ok || hi&signBit != 0 {
		panic("quant: 定点数溢出")
	}
	return fromMag(neg, hi, lo)
}

func bigAbsU128(v *big.Int) (hi, lo uint64, ok bool) {
	words := v.Bits()
	switch bits.UintSize {
	case 64:
		switch len(words) {
		case 0:
			return 0, 0, true
		case 1:
			return 0, uint64(words[0]), true
		case 2:
			return uint64(words[1]), uint64(words[0]), true
		default:
			return 0, 0, false
		}
	default:
		if v.BitLen() > 128 {
			return 0, 0, false
		}
		abs := new(big.Int).Abs(v)
		lo = abs.Uint64()
		hi = new(big.Int).Rsh(abs, 64).Uint64()
		return hi, lo, true
	}
}

// DivideProportional 按整数份数 parts 把 total 分给 orderedKeys：每份先向零取整，剩下的最小单位按顺序逐个补给前面的键，
// 所以各份之和恰好等于 total（不会因为逐份截断而少掉零头）。parts 与 orderedKeys 等长且为正数。
func DivideProportional(total Decimal, orderedKeys []string, parts []int64) map[string]Decimal {
	result := make(map[string]Decimal, len(orderedKeys))
	if len(orderedKeys) == 0 || len(parts) != len(orderedKeys) {
		return result
	}
	shares := DivideProportionalSlice(total, parts, nil)
	if len(shares) != len(orderedKeys) {
		return result
	}
	for i, key := range orderedKeys {
		result[key] = shares[i]
	}
	return result
}

// DivideProportionalSlice 是 DivideProportional 的无 map 切片版本（栈上 256 位中间算术），
// dst 容量足够时原地复用，适合高速权重配权热路径。
func DivideProportionalSlice(total Decimal, parts []int64, dst []Decimal) []Decimal {
	n := len(parts)
	if n == 0 {
		return dst[:0]
	}
	// 用有符号 128 位累加 sum，防止大 parts 之和溢出 int64。
	var sumNeg bool
	var sumHi, sumLo uint64
	for _, part := range parts {
		if part == 0 {
			continue
		}
		pNeg := part < 0
		var pMag uint64
		if pNeg {
			pMag = uint64(-(part + 1)) + 1
		} else {
			pMag = uint64(part)
		}
		sumNeg, sumHi, sumLo = addSigned128(sumNeg, sumHi, sumLo, pNeg, 0, pMag)
	}
	if sumNeg || (sumHi == 0 && sumLo == 0) {
		return dst[:0]
	}

	if cap(dst) < n {
		dst = make([]Decimal, n)
	} else {
		dst = dst[:n]
	}
	totNeg := total.IsNegative()
	totHi, totLo := total.mag()

	var assignedNeg bool
	var assignedHi, assignedLo uint64
	for i, part := range parts {
		if part == 0 || total.IsZero() {
			dst[i] = Decimal{}
			continue
		}
		pNeg := part < 0
		var pMag uint64
		if pNeg {
			pMag = uint64(-(part + 1)) + 1
		} else {
			pMag = uint64(part)
		}
		prod := mul128By64(totHi, totLo, pMag)
		q, _, _ := div256By128([4]uint64{prod[0], prod[1], prod[2], 0}, sumHi, sumLo)
		if q[3] != 0 || q[2] != 0 || q[1]&signBit != 0 {
			panic("quant: DivideProportional 溢出")
		}
		sNeg := totNeg != pNeg
		dst[i] = fromMag(sNeg, q[1], q[0])
		assignedNeg, assignedHi, assignedLo = addSigned128(assignedNeg, assignedHi, assignedLo, sNeg, q[1], q[0])
	}

	// leftover = totalUnits - assigned（仅 leftover > 0 时按顺序逐个补 +1 最小单位，与历史行为完全一致）。
	leftNeg, leftHi, leftLo := addSigned128(totNeg, totHi, totLo, !assignedNeg, assignedHi, assignedLo)
	if !leftNeg && (leftHi != 0 || leftLo != 0) {
		one := Decimal{lo: 1}
		for i := 0; i < n && (leftHi != 0 || leftLo != 0); i++ {
			dst[i] = dst[i].Add(one)
			var b uint64
			leftLo, b = bits.Sub64(leftLo, 1, 0)
			leftHi -= b
		}
	}
	return dst
}

// DivideByWeights 按非负权重 weights 把 total 分给 orderedKeys：前面的键按比例取商，最后一个键取剩余，各份之和恰好等于 total；
// 权重都为 0 时平分（见 DivideStable）。weights 与 orderedKeys 等长。
func DivideByWeights(total Decimal, orderedKeys []string, weights []Decimal) map[string]Decimal {
	sum := Zero()
	for _, weight := range weights {
		sum = sum.Add(weight)
	}
	if len(orderedKeys) == 0 || len(weights) != len(orderedKeys) || sum.IsZero() {
		return DivideStable(total, orderedKeys)
	}
	result := make(map[string]Decimal, len(orderedKeys))
	assigned := Zero()
	for i, key := range orderedKeys[:len(orderedKeys)-1] {
		share := total.Mul(weights[i]).Div(sum)
		result[key] = share
		assigned = assigned.Add(share)
	}
	result[orderedKeys[len(orderedKeys)-1]] = total.Sub(assigned)
	return result
}

func DivideStable(total Decimal, orderedKeys []string) map[string]Decimal {
	result := make(map[string]Decimal, len(orderedKeys))
	if len(orderedKeys) == 0 {
		return result
	}
	shares := DivideStableSlice(total, len(orderedKeys), nil)
	for i, key := range orderedKeys {
		result[key] = shares[i]
	}
	return result
}

// DivideStableSlice 是 DivideStable 的无 map 切片版本，dst 容量足够时原地复用。
func DivideStableSlice(total Decimal, n int, dst []Decimal) []Decimal {
	if n <= 0 {
		return dst[:0]
	}
	if cap(dst) < n {
		dst = make([]Decimal, n)
	} else {
		dst = dst[:n]
	}
	if total.IsZero() {
		for i := range dst {
			dst[i] = Decimal{}
		}
		return dst
	}
	neg := total.IsNegative()
	hi, lo := total.mag()
	qHi, qLo, rem := div128By64(hi, lo, uint64(n))
	base := fromMag(neg, qHi, qLo)
	if neg || rem == 0 {
		// 负数向零取整余数为负，与历史 QuoRem 语义一致：不向任意键补 +1；余数为 0 时无需计算 base+1（避免最大值 n=1 溢出）。
		for i := range dst {
			dst[i] = base
		}
		return dst
	}
	plusLo, c := bits.Add64(qLo, 1, 0)
	plusOne := fromMag(false, qHi+c, plusLo)
	for i := range dst {
		if uint64(i) < rem {
			dst[i] = plusOne
		} else {
			dst[i] = base
		}
	}
	return dst
}

// ApplyCap 对一组非负定点数权重执行精确闭式封顶重分配（上限为 cap）：
// 超过 cap 的裁至 cap，超出部分按原始权重比例分给未封顶项，迭代至无新超限，最后一次性向零截断到 18 位小数；
// 与基于 *big.Rat 的逐轮重分配数学等价。常规量级走栈上 256 位快路径，零堆分配。
func ApplyCap(weights []Decimal, capVal Decimal, dst []Decimal) []Decimal {
	n := len(weights)
	if n == 0 {
		return dst[:0]
	}
	if cap(dst) < n {
		dst = make([]Decimal, n)
	} else {
		dst = dst[:n]
	}
	if capVal.IsNegative() || capVal.IsZero() {
		return applyCapRatFallback(weights, capVal.Rat(), dst)
	}
	cHi, cLo := capVal.mag()
	anyOver := false
	var sumHi, sumLo uint64
	for _, w := range weights {
		if w.IsNegative() {
			return applyCapRatFallback(weights, capVal.Rat(), dst)
		}
		wHi, wLo := w.mag()
		if cmpU128(wHi, wLo, cHi, cLo) > 0 {
			anyOver = true
		}
		var c1, c2 uint64
		sumLo, c1 = bits.Add64(sumLo, wLo, 0)
		sumHi, c2 = bits.Add64(sumHi, wHi, c1)
		if c2 != 0 {
			return applyCapRatFallback(weights, capVal.Rat(), dst)
		}
	}
	if !anyOver {
		copy(dst, weights)
		return dst
	}

	var stackCapped [64]bool
	var capped []bool
	if n <= len(stackCapped) {
		capped = stackCapped[:n]
	} else {
		capped = make([]bool, n)
	}

	remSumHi, remSumLo := sumHi, sumLo
	remBudgetHi, remBudgetLo := sumHi, sumLo
	var cappedCount uint64

	for iter := 0; iter < n+1; iter++ {
		if remSumHi == 0 && remSumLo == 0 {
			return applyCapRatFallback(weights, capVal.Rat(), dst)
		}
		rhs := mul128(cHi, cLo, remSumHi, remSumLo)
		newlyCapped := uint64(0)
		var subSumHi, subSumLo uint64
		for i, w := range weights {
			if capped[i] {
				continue
			}
			wHi, wLo := w.mag()
			lhs := mul128(wHi, wLo, remBudgetHi, remBudgetLo)
			if cmpU256(lhs, rhs) > 0 {
				capped[i] = true
				newlyCapped++
				var c1 uint64
				subSumLo, c1 = bits.Add64(subSumLo, wLo, 0)
				subSumHi += wHi + c1
			}
		}
		if newlyCapped == 0 {
			// 数学上未封顶项必满足 (w_i * remBudget) / remSum <= capVal < 2^127，商恒落入 127 位内，可安全原地写回 dst。
			for i, w := range weights {
				if capped[i] {
					dst[i] = capVal
					continue
				}
				wHi, wLo := w.mag()
				prod := mul128(wHi, wLo, remBudgetHi, remBudgetLo)
				q, _, _ := div256By128(prod, remSumHi, remSumLo)
				dst[i] = fromMag(false, q[1], q[0])
			}
			return dst
		}
		var b uint64
		remSumLo, b = bits.Sub64(remSumLo, subSumLo, 0)
		remSumHi -= subSumHi + b
		cappedCount += newlyCapped
		if int(cappedCount) == n {
			for i := range dst {
				dst[i] = capVal
			}
			return dst
		}
		kCap := mul128By64(cHi, cLo, cappedCount)
		if kCap[2] != 0 || cmpU128(sumHi, sumLo, kCap[1], kCap[0]) < 0 {
			return applyCapRatFallback(weights, capVal.Rat(), dst)
		}
		remBudgetLo, b = bits.Sub64(sumLo, kCap[0], 0)
		remBudgetHi = sumHi - kCap[1] - b
	}
	return applyCapRatFallback(weights, capVal.Rat(), dst)
}

// ApplyRatioCap 对一组非负定点数权重执行上限为精确有理数 capNum / capDen 的闭式封顶重分配（保留分子分母交叉相乘，
// 避免 cap/total 先截断再重分配引入尾差），与 applyCapRat(..., capNum.Rat()/capDen.Rat()) 逐位等价。
func ApplyRatioCap(weights []Decimal, capNum, capDen Decimal, dst []Decimal) []Decimal {
	n := len(weights)
	if n == 0 {
		return dst[:0]
	}
	if cap(dst) < n {
		dst = make([]Decimal, n)
	} else {
		dst = dst[:n]
	}
	if capNum.IsNegative() || capNum.IsZero() || capDen.IsNegative() || capDen.IsZero() {
		return applyCapRatFallback(weights, new(big.Rat).Quo(capNum.Rat(), capDen.Rat()), dst)
	}
	cHi, cLo := capNum.mag()
	tHi, tLo := capDen.mag()
	cScale3 := mul128By64(cHi, cLo, scaleU64)
	// 若 C * 10^18 超出 u128（cap >= ~3.4e20，现实不可能出现），回退 *big.Rat。
	if cScale3[2] != 0 {
		return applyCapRatFallback(weights, new(big.Rat).Quo(capNum.Rat(), capDen.Rat()), dst)
	}
	cScaleHi, cScaleLo := cScale3[1], cScale3[0]
	cScale256 := [4]uint64{cScaleLo, cScaleHi, 0, 0}

	anyOver := false
	var sumHi, sumLo uint64
	for _, w := range weights {
		if w.IsNegative() {
			return applyCapRatFallback(weights, new(big.Rat).Quo(capNum.Rat(), capDen.Rat()), dst)
		}
		wHi, wLo := w.mag()
		// 判定 W_i / 10^18 > C / T  <=>  W_i * T > C * 10^18
		if cmpU256(mul128(wHi, wLo, tHi, tLo), cScale256) > 0 {
			anyOver = true
		}
		var c1, c2 uint64
		sumLo, c1 = bits.Add64(sumLo, wLo, 0)
		sumHi, c2 = bits.Add64(sumHi, wHi, c1)
		if c2 != 0 {
			return applyCapRatFallback(weights, new(big.Rat).Quo(capNum.Rat(), capDen.Rat()), dst)
		}
	}
	if !anyOver {
		copy(dst, weights)
		return dst
	}

	// st = S * T，常规权重（S <= 10^18, T <= 10^19）下 st <= 10^37 < 2^123，稳装在 u128 内。
	st := mul128(sumHi, sumLo, tHi, tLo)
	if st[3] != 0 || st[2] != 0 {
		return applyCapRatFallback(weights, new(big.Rat).Quo(capNum.Rat(), capDen.Rat()), dst)
	}
	stHi, stLo := st[1], st[0]
	capDec := capNum.Div(capDen)

	var stackCapped [64]bool
	var capped []bool
	if n <= len(stackCapped) {
		capped = stackCapped[:n]
	} else {
		capped = make([]bool, n)
	}

	remSumHi, remSumLo := sumHi, sumLo
	bNumHi, bNumLo := stHi, stLo
	var cappedCount uint64

	for iter := 0; iter < n+1; iter++ {
		if remSumHi == 0 && remSumLo == 0 {
			return applyCapRatFallback(weights, new(big.Rat).Quo(capNum.Rat(), capDen.Rat()), dst)
		}
		// 判定 (W_i * bNum) / (T * 10^18 * remSum) > C / T  <=>  W_i * bNum > (C * 10^18) * remSum
		rhs := mul128(cScaleHi, cScaleLo, remSumHi, remSumLo)
		newlyCapped := uint64(0)
		var subSumHi, subSumLo uint64
		for i, w := range weights {
			if capped[i] {
				continue
			}
			wHi, wLo := w.mag()
			lhs := mul128(wHi, wLo, bNumHi, bNumLo)
			if cmpU256(lhs, rhs) > 0 {
				capped[i] = true
				newlyCapped++
				var c1 uint64
				subSumLo, c1 = bits.Add64(subSumLo, wLo, 0)
				subSumHi += wHi + c1
			}
		}
		if newlyCapped == 0 {
			// 未封顶项结果（单位 10^-18）= floor((W_i * bNum) / (T * remSum)) <= capDec < 2^127。
			// 先确认分母装入 u128 再写回 dst，保证原地别名回退时不破坏 weights。
			den := mul128(tHi, tLo, remSumHi, remSumLo)
			if den[3] != 0 || den[2] != 0 {
				return applyCapRatFallback(weights, new(big.Rat).Quo(capNum.Rat(), capDen.Rat()), dst)
			}
			denHi, denLo := den[1], den[0]
			for i, w := range weights {
				if capped[i] {
					dst[i] = capDec
					continue
				}
				wHi, wLo := w.mag()
				num := mul128(wHi, wLo, bNumHi, bNumLo)
				q, _, _ := div256By128(num, denHi, denLo)
				dst[i] = fromMag(false, q[1], q[0])
			}
			return dst
		}
		var b uint64
		remSumLo, b = bits.Sub64(remSumLo, subSumLo, 0)
		remSumHi -= subSumHi + b
		cappedCount += newlyCapped
		if int(cappedCount) == n {
			for i := range dst {
				dst[i] = capDec
			}
			return dst
		}
		kCScale := mul128By64(cScaleHi, cScaleLo, cappedCount)
		if kCScale[2] != 0 || cmpU128(stHi, stLo, kCScale[1], kCScale[0]) < 0 {
			return applyCapRatFallback(weights, new(big.Rat).Quo(capNum.Rat(), capDen.Rat()), dst)
		}
		bNumLo, b = bits.Sub64(stLo, kCScale[0], 0)
		bNumHi = stHi - kCScale[1] - b
	}
	return applyCapRatFallback(weights, new(big.Rat).Quo(capNum.Rat(), capDen.Rat()), dst)
}

// DistributeFloat64Weights 对严格正有限 float64 权重切片执行无 cap 的精确比例分配（指数对齐 128/256 位定宽整数快路径）。
// 每个正 float64 精确等于 mantissa * 2^exp，当全部正值二进制指数跨度 <= 60 且总和装入 u128 时，
// 直接用栈上 256 位整除算出 floor((total * w_i) / sum(w))，与 *big.Rat.SetFloat64 数学完全等价且零堆分配；
// 超宽或特殊情况返回 ok=false，由调用方回退到 *big.Rat。
func DistributeFloat64Weights(total Decimal, values []float64, dst []Decimal) ([]Decimal, bool) {
	n := len(values)
	if n == 0 {
		return dst[:0], true
	}

	minExp := math.MaxInt
	maxExp := math.MinInt
	for _, v := range values {
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			return nil, false
		}
		b := math.Float64bits(v)
		expBits := int((b >> 52) & 0x7ff)
		var exp int
		if expBits == 0 {
			exp = -1074
		} else {
			exp = expBits - 1075
		}
		if exp < minExp {
			minExp = exp
		}
		if exp > maxExp {
			maxExp = exp
		}
	}
	if total.IsNegative() || total.IsZero() {
		if cap(dst) < n {
			dst = make([]Decimal, n)
		} else {
			dst = dst[:n]
		}
		for i := range dst {
			dst[i] = Decimal{}
		}
		return dst, true
	}
	if maxExp-minExp > 60 {
		return nil, false
	}

	type u128 struct{ hi, lo uint64 }
	var stackW [64]u128
	var scaled []u128
	if n <= len(stackW) {
		scaled = stackW[:n]
	} else {
		scaled = make([]u128, n)
	}

	var sumHi, sumLo uint64
	for i, v := range values {
		b := math.Float64bits(v)
		expBits := int((b >> 52) & 0x7ff)
		var mant uint64
		var exp int
		if expBits == 0 {
			mant = b & ((1 << 52) - 1)
			exp = -1074
		} else {
			mant = (1 << 52) | (b & ((1 << 52) - 1))
			exp = expBits - 1075
		}
		shift := uint(exp - minExp)
		var wHi, wLo uint64
		if shift == 0 {
			wLo = mant
		} else if shift < 64 {
			wLo = mant << shift
			wHi = mant >> (64 - shift)
		} else {
			wHi = mant << (shift - 64)
		}
		scaled[i] = u128{hi: wHi, lo: wLo}
		var c1, c2 uint64
		sumLo, c1 = bits.Add64(sumLo, wLo, 0)
		sumHi, c2 = bits.Add64(sumHi, wHi, c1)
		if c2 != 0 {
			return nil, false
		}
	}
	if sumHi == 0 && sumLo == 0 {
		return nil, false
	}

	if cap(dst) < n {
		dst = make([]Decimal, n)
	} else {
		dst = dst[:n]
	}
	tHi, tLo := total.mag()
	for i, w := range scaled {
		prod := mul128(tHi, tLo, w.hi, w.lo)
		q, _, _ := div256By128(prod, sumHi, sumLo)
		if q[3] != 0 || q[2] != 0 || q[1]&signBit != 0 {
			return nil, false
		}
		dst[i] = fromMag(false, q[1], q[0])
	}
	return dst, true
}

// DistributeFloat64WeightsCapped 是带固定单标的上限 capVal 的无 *big.Rat 比例配权快路径：
// 按 values 正值比例分配预算 total，并将超过 capVal 的标的封顶后按剩余原始值比例重分配；
// 与 engine.distributeProportionalRat 数学等价。任一值非正/非有限、指数跨度 > 60 或中间值超出 128 位时返回 ok=false 回退 *big.Rat。
func DistributeFloat64WeightsCapped(total, capVal Decimal, values []float64, dst []Decimal) ([]Decimal, bool) {
	if total.IsNegative() || capVal.IsNegative() || capVal.IsZero() {
		return nil, false
	}
	return distributeFloat64WeightsCappedCore(total, capVal, Decimal{}, false, values, dst)
}

// DistributeFloat64WeightsRatioCapped 是批次份额模式（总预算为 1，上限为有理比值 capNum / capDen）的无 *big.Rat 比例配权快路径：
// 与 distributeProportionalRat(1, capNum/capDen) 数学等价，超宽时返回 ok=false 回退 *big.Rat。
func DistributeFloat64WeightsRatioCapped(capNum, capDen Decimal, values []float64, dst []Decimal) ([]Decimal, bool) {
	if capNum.IsNegative() || capNum.IsZero() || capDen.IsNegative() || capDen.IsZero() {
		return nil, false
	}
	return distributeFloat64WeightsCappedCore(One(), capNum, capDen, true, values, dst)
}

func distributeFloat64WeightsCappedCore(total, capNum, capDen Decimal, isRatio bool, values []float64, dst []Decimal) ([]Decimal, bool) {
	n := len(values)
	if n == 0 {
		return dst[:0], true
	}
	minExp := math.MaxInt
	maxExp := math.MinInt
	for _, v := range values {
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			return nil, false
		}
		b := math.Float64bits(v)
		expBits := int((b >> 52) & 0x7ff)
		var exp int
		if expBits == 0 {
			exp = -1074
		} else {
			exp = expBits - 1075
		}
		if exp < minExp {
			minExp = exp
		}
		if exp > maxExp {
			maxExp = exp
		}
	}
	if total.IsZero() {
		if cap(dst) < n {
			dst = make([]Decimal, n)
		} else {
			dst = dst[:n]
			clear(dst)
		}
		return dst, true
	}
	if maxExp-minExp > 60 {
		return nil, false
	}

	type u128 struct{ hi, lo uint64 }
	var stackScaled [64]u128
	var scaled []u128
	if n <= len(stackScaled) {
		scaled = stackScaled[:n]
	} else {
		scaled = make([]u128, n)
	}
	var sumHi, sumLo uint64
	for i, v := range values {
		b := math.Float64bits(v)
		expBits := int((b >> 52) & 0x7ff)
		var mant uint64
		var exp int
		if expBits == 0 {
			mant = b & ((1 << 52) - 1)
			exp = -1074
		} else {
			mant = (1 << 52) | (b & ((1 << 52) - 1))
			exp = expBits - 1075
		}
		shift := uint(exp - minExp)
		var wHi, wLo uint64
		if shift == 0 {
			wLo = mant
		} else if shift < 64 {
			wLo = mant << shift
			wHi = mant >> (64 - shift)
		} else {
			wHi = mant << (shift - 64)
		}
		scaled[i] = u128{hi: wHi, lo: wLo}
		var c1, c2 uint64
		sumLo, c1 = bits.Add64(sumLo, wLo, 0)
		sumHi, c2 = bits.Add64(sumHi, wHi, c1)
		if c2 != 0 {
			return nil, false
		}
	}
	if sumHi == 0 && sumLo == 0 {
		return nil, false
	}

	cHi, cLo := capNum.mag()
	var remHi, remLo uint64
	var dHi, dLo uint64
	var capShare Decimal
	if isRatio {
		remHi, remLo = capDen.mag()
		dHi, dLo = remHi, remLo
		capShare = capNum.Div(capDen)
	} else {
		remHi, remLo = total.mag()
		capShare = capNum
	}

	var stackCapped [64]bool
	var capped []bool
	if n <= len(stackCapped) {
		capped = stackCapped[:n]
	} else {
		capped = make([]bool, n)
	}
	remSumHi, remSumLo := sumHi, sumLo
	activeCount := n

	for iter := 0; iter < n+1 && activeCount > 0; iter++ {
		if remHi == 0 && remLo == 0 {
			// 预算耗尽且仍有未封顶项：回退 *big.Rat 以精确匹配 distributeProportionalRat 的键省略语义。
			return nil, false
		}
		if remSumHi == 0 && remSumLo == 0 {
			return nil, false
		}
		rhs := mul128(cHi, cLo, remSumHi, remSumLo)
		newlyCapped := uint64(0)
		var subSumHi, subSumLo uint64
		for i, w := range scaled {
			if capped[i] {
				continue
			}
			lhs := mul128(remHi, remLo, w.hi, w.lo)
			if cmpU256(lhs, rhs) > 0 {
				capped[i] = true
				newlyCapped++
				var c1 uint64
				subSumLo, c1 = bits.Add64(subSumLo, w.lo, 0)
				subSumHi += w.hi + c1
			}
		}
		if newlyCapped == 0 {
			if isRatio {
				den := mul128(dHi, dLo, remSumHi, remSumLo)
				if den[3] != 0 || den[2] != 0 {
					return nil, false
				}
				remScale := mul128By64(remHi, remLo, scaleU64)
				if remScale[2] != 0 {
					return nil, false
				}
				if cap(dst) < n {
					dst = make([]Decimal, n)
				} else {
					dst = dst[:n]
				}
				for i, w := range scaled {
					if capped[i] {
						dst[i] = capShare
						continue
					}
					num := mul128(remScale[1], remScale[0], w.hi, w.lo)
					q, _, _ := div256By128(num, den[1], den[0])
					if q[3] != 0 || q[2] != 0 || q[1]&signBit != 0 {
						return nil, false
					}
					dst[i] = fromMag(false, q[1], q[0])
				}
				return dst, true
			}
			if cap(dst) < n {
				dst = make([]Decimal, n)
			} else {
				dst = dst[:n]
			}
			for i, w := range scaled {
				if capped[i] {
					dst[i] = capShare
					continue
				}
				num := mul128(remHi, remLo, w.hi, w.lo)
				q, _, _ := div256By128(num, remSumHi, remSumLo)
				if q[3] != 0 || q[2] != 0 || q[1]&signBit != 0 {
					return nil, false
				}
				dst[i] = fromMag(false, q[1], q[0])
			}
			return dst, true
		}

		activeCount -= int(newlyCapped)
		var b uint64
		remSumLo, b = bits.Sub64(remSumLo, subSumLo, 0)
		remSumHi -= subSumHi + b

		deduct := mul128By64(cHi, cLo, newlyCapped)
		if deduct[2] != 0 || cmpU128(remHi, remLo, deduct[1], deduct[0]) < 0 {
			if activeCount == 0 {
				break
			}
			return nil, false
		}
		var b2 uint64
		remLo, b2 = bits.Sub64(remLo, deduct[0], 0)
		remHi -= deduct[1] + b2
	}

	if activeCount > 0 {
		return nil, false
	}
	if cap(dst) < n {
		dst = make([]Decimal, n)
	} else {
		dst = dst[:n]
	}
	for i := range dst {
		dst[i] = capShare
	}
	return dst, true
}

func applyCapRatFallback(weights []Decimal, capRat *big.Rat, dst []Decimal) []Decimal {
	n := len(weights)
	current := make([]*big.Rat, n)
	for i, w := range weights {
		current[i] = w.Rat()
	}
	capped := make([]bool, n)
	for iter := 0; iter < n+1; iter++ {
		excess := new(big.Rat)
		uncappedCount := 0
		for i := 0; i < n; i++ {
			if capped[i] {
				continue
			}
			if current[i].Cmp(capRat) > 0 {
				excess.Add(excess, new(big.Rat).Sub(current[i], capRat))
				current[i] = new(big.Rat).Set(capRat)
				capped[i] = true
				continue
			}
			uncappedCount++
		}
		if excess.Sign() == 0 || uncappedCount == 0 {
			break
		}
		sum := new(big.Rat)
		for i := 0; i < n; i++ {
			if !capped[i] {
				sum.Add(sum, current[i])
			}
		}
		if sum.Sign() == 0 {
			share := new(big.Rat).Quo(excess, new(big.Rat).SetInt64(int64(uncappedCount)))
			for i := 0; i < n; i++ {
				if !capped[i] {
					current[i] = new(big.Rat).Add(current[i], share)
				}
			}
			continue
		}
		for i := 0; i < n; i++ {
			if !capped[i] {
				added := new(big.Rat).Mul(excess, current[i])
				added.Quo(added, sum)
				current[i] = new(big.Rat).Add(current[i], added)
			}
		}
	}
	for i := 0; i < n; i++ {
		dst[i] = FromRat(current[i])
	}
	return dst
}

// ---------- 栈上无分配 128 位 / 256 位底层算术 ----------

func cmpU128(aHi, aLo, bHi, bLo uint64) int {
	if aHi != bHi {
		if aHi < bHi {
			return -1
		}
		return 1
	}
	if aLo != bLo {
		if aLo < bLo {
			return -1
		}
		return 1
	}
	return 0
}

func cmpU256(a, b [4]uint64) int {
	for i := 3; i >= 0; i-- {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

func addSigned128(aNeg bool, aHi, aLo uint64, bNeg bool, bHi, bLo uint64) (neg bool, hi, lo uint64) {
	if aHi == 0 && aLo == 0 {
		if bHi == 0 && bLo == 0 {
			return false, 0, 0
		}
		return bNeg, bHi, bLo
	}
	if bHi == 0 && bLo == 0 {
		return aNeg, aHi, aLo
	}
	if aNeg == bNeg {
		var c1, c2 uint64
		lo, c1 = bits.Add64(aLo, bLo, 0)
		hi, c2 = bits.Add64(aHi, bHi, c1)
		if c2 != 0 {
			panic("quant: 128 位有符号累加溢出")
		}
		return aNeg, hi, lo
	}
	cmp := cmpU128(aHi, aLo, bHi, bLo)
	if cmp == 0 {
		return false, 0, 0
	}
	if cmp > 0 {
		var b uint64
		lo, b = bits.Sub64(aLo, bLo, 0)
		hi = aHi - bHi - b
		return aNeg, hi, lo
	}
	var b uint64
	lo, b = bits.Sub64(bLo, aLo, 0)
	hi = bHi - aHi - b
	return bNeg, hi, lo
}

func mulAddU128By10(hi, lo, add uint64) (uint64, uint64) {
	p0Hi, p0Lo := bits.Mul64(lo, 10)
	_, p1Lo := bits.Mul64(hi, 10)
	newLo, c := bits.Add64(p0Lo, add, 0)
	newHi := p1Lo + p0Hi + c
	return newHi, newLo
}

func mulU128By64Exact(hi, lo, factor uint64) (uint64, uint64) {
	p0Hi, p0Lo := bits.Mul64(lo, factor)
	_, p1Lo := bits.Mul64(hi, factor)
	return p1Lo + p0Hi, p0Lo
}

// mul128 计算两个 128 位无符号整数的精确 256 位乘积（小端四字 w[0..3]）。
func mul128(aHi, aLo, bHi, bLo uint64) [4]uint64 {
	p0Hi, p0Lo := bits.Mul64(aLo, bLo)
	p1Hi, p1Lo := bits.Mul64(aLo, bHi)
	p2Hi, p2Lo := bits.Mul64(aHi, bLo)
	p3Hi, p3Lo := bits.Mul64(aHi, bHi)

	s1, c1 := bits.Add64(p0Hi, p1Lo, 0)
	w1, c2 := bits.Add64(s1, p2Lo, 0)

	t1, c3 := bits.Add64(p1Hi, p2Hi, c1)
	w2, c4 := bits.Add64(t1, p3Lo, c2)

	w3 := p3Hi + c3 + c4
	return [4]uint64{p0Lo, w1, w2, w3}
}

// mul128By64 计算 128 位 × 64 位无符号整数的精确 192 位乘积（小端三字）。
func mul128By64(aHi, aLo, b uint64) [3]uint64 {
	p0Hi, p0Lo := bits.Mul64(aLo, b)
	p1Hi, p1Lo := bits.Mul64(aHi, b)
	w1, c := bits.Add64(p0Hi, p1Lo, 0)
	w2 := p1Hi + c
	return [3]uint64{p0Lo, w1, w2}
}

// div128By64 计算 128 位 ÷ 64 位无符号整除。
func div128By64(hi, lo, v uint64) (qHi, qLo, rem uint64) {
	if hi == 0 {
		return 0, lo / v, lo % v
	}
	qHi, rem = bits.Div64(0, hi, v)
	qLo, rem = bits.Div64(rem, lo, v)
	return qHi, qLo, rem
}

// div256By64 计算 256 位 ÷ 64 位无符号整除。
func div256By64(u [4]uint64, v uint64) (q [4]uint64, rem uint64) {
	if u[3] != 0 {
		q[3], rem = bits.Div64(0, u[3], v)
	}
	if u[2] != 0 || rem != 0 {
		q[2], rem = bits.Div64(rem, u[2], v)
	}
	if u[1] != 0 || rem != 0 {
		q[1], rem = bits.Div64(rem, u[1], v)
	}
	q[0], rem = bits.Div64(rem, u[0], v)
	return q, rem
}

// div256By128 计算 256 位 ÷ 128 位无符号整除（Knuth Algorithm D，纯栈上无分配）。
func div256By128(u [4]uint64, vHi, vLo uint64) (q [4]uint64, rHi, rLo uint64) {
	if vHi == 0 {
		q, rLo = div256By64(u, vLo)
		return q, 0, rLo
	}
	// 快速路径：被除数小于除数。
	if u[3] == 0 && u[2] == 0 && cmpU128(u[1], u[0], vHi, vLo) < 0 {
		return [4]uint64{}, u[1], u[0]
	}

	s := uint(bits.LeadingZeros64(vHi))
	var vn1, vn0 uint64
	var un [5]uint64
	if s == 0 {
		vn1, vn0 = vHi, vLo
		un = [5]uint64{u[0], u[1], u[2], u[3], 0}
	} else {
		rs := 64 - s
		vn1 = (vHi << s) | (vLo >> rs)
		vn0 = vLo << s
		un[4] = u[3] >> rs
		un[3] = (u[3] << s) | (u[2] >> rs)
		un[2] = (u[2] << s) | (u[1] >> rs)
		un[1] = (u[1] << s) | (u[0] >> rs)
		un[0] = u[0] << s
	}

	// 除数 >= 2^64，被除数 < 2^256，商必 < 2^192，q[3] 恒为 0。
	for j := 2; j >= 0; j-- {
		var qhat, rhat, carry uint64
		if un[j+2] >= vn1 {
			qhat = ^uint64(0)
			rhat, carry = bits.Add64(un[j+1], vn1, 0)
		} else {
			qhat, rhat = bits.Div64(un[j+2], un[j+1], vn1)
		}
		for carry == 0 {
			pHi, pLo := bits.Mul64(qhat, vn0)
			if pHi < rhat || (pHi == rhat && pLo <= un[j]) {
				break
			}
			qhat--
			rhat, carry = bits.Add64(rhat, vn1, 0)
		}

		// un[j..j+2] -= qhat * (vn1, vn0)
		p0Hi, p0Lo := bits.Mul64(qhat, vn0)
		p1Hi, p1Lo := bits.Mul64(qhat, vn1)
		m1, c := bits.Add64(p0Hi, p1Lo, 0)
		m2 := p1Hi + c

		var b uint64
		un[j], b = bits.Sub64(un[j], p0Lo, 0)
		un[j+1], b = bits.Sub64(un[j+1], m1, b)
		un[j+2], b = bits.Sub64(un[j+2], m2, b)
		if b != 0 {
			// Knuth D6 极罕见修正：商减一并加回除数。
			qhat--
			var ac uint64
			un[j], ac = bits.Add64(un[j], vn0, 0)
			un[j+1], ac = bits.Add64(un[j+1], vn1, ac)
			un[j+2] += ac
		}
		q[j] = qhat
	}

	if s == 0 {
		return q, un[1], un[0]
	}
	rLo = (un[0] >> s) | (un[1] << (64 - s))
	rHi = un[1] >> s
	return q, rHi, rLo
}

func appendU128(dst []byte, hi, lo uint64) []byte {
	if hi == 0 {
		return strconv.AppendUint(dst, lo, 10)
	}
	// 128 位整数按 10^18 拆成至多 3 段（高/中/低，每段 < 10^18）。
	qHi, qLo, low := div128By64(hi, lo, scaleU64)
	if qHi == 0 && qLo < scaleU64 {
		dst = strconv.AppendUint(dst, qLo, 10)
		return appendZeroPadded18(dst, low)
	}
	_, top, mid := div128By64(qHi, qLo, scaleU64)
	dst = strconv.AppendUint(dst, top, 10)
	dst = appendZeroPadded18(dst, mid)
	return appendZeroPadded18(dst, low)
}

func appendZeroPadded18(dst []byte, v uint64) []byte {
	var buf [scaleDigits]byte
	for i := scaleDigits - 1; i >= 0; i-- {
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return append(dst, buf[:]...)
}
