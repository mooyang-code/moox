package shared

import (
	"errors"
	"math/big"
	"regexp"
	"strings"
)

var decimalPattern = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?$`)

var ErrInvalidDecimal = errors.New("数值格式不合法")

// Decimal is an exact base-10 value. Its zero value is numeric zero.
type Decimal struct{ v *big.Rat }

func ParseDecimal(raw string) (Decimal, error) {
	if !decimalPattern.MatchString(raw) {
		return Decimal{}, ErrInvalidDecimal
	}
	r := new(big.Rat)
	if _, ok := r.SetString(raw); !ok {
		return Decimal{}, ErrInvalidDecimal
	}
	return Decimal{v: r}, nil
}

func MustDecimal(raw string) Decimal {
	v, err := ParseDecimal(raw)
	if err != nil {
		panic(err)
	}
	return v
}

func Zero() Decimal { return MustDecimal("0") }

func (d Decimal) rat() *big.Rat {
	if d.v == nil {
		return new(big.Rat)
	}
	return new(big.Rat).Set(d.v)
}

func (d Decimal) Add(o Decimal) Decimal { return Decimal{v: new(big.Rat).Add(d.rat(), o.rat())} }
func (d Decimal) Sub(o Decimal) Decimal { return Decimal{v: new(big.Rat).Sub(d.rat(), o.rat())} }
func (d Decimal) Mul(o Decimal) Decimal { return Decimal{v: new(big.Rat).Mul(d.rat(), o.rat())} }
func (d Decimal) Div(o Decimal) Decimal { return Decimal{v: new(big.Rat).Quo(d.rat(), o.rat())} }
func (d Decimal) Neg() Decimal          { return Decimal{v: new(big.Rat).Neg(d.rat())} }
func (d Decimal) Abs() Decimal          { return Decimal{v: new(big.Rat).Abs(d.rat())} }
func (d Decimal) Cmp(o Decimal) int     { return d.rat().Cmp(o.rat()) }
func (d Decimal) IsZero() bool          { return d.v == nil || d.v.Sign() == 0 }
func (d Decimal) IsNegative() bool      { return d.v != nil && d.v.Sign() < 0 }
func (d Decimal) IsInteger() bool       { return d.rat().IsInt() }

// Float64 返回近似浮点值，只用于指标和告警，不能参与资金计算。
func (d Decimal) Float64() float64 {
	value, _ := d.rat().Float64()
	return value
}

func (d Decimal) String() string {
	r := d.rat()
	if r.IsInt() {
		return r.Num().String()
	}
	// Domain values are finite base-10 decimals by construction. Find the
	// shortest exact representation rather than emitting a rounded float.
	for scale := 1; scale <= 36; scale++ {
		s := r.FloatString(scale)
		p, err := ParseDecimal(s)
		if err == nil && p.Cmp(d) == 0 {
			return strings.TrimRight(strings.TrimRight(s, "0"), ".")
		}
	}
	// 除不尽的值（例如名义金额 ÷ 3 倍杠杆）没有有限小数表示：向零截断到固定位数，保证输出始终能被 ParseDecimal 读回、能写入库。
	// 不能输出 a/b 形式的分数，存储层与交易所接口都只认十进制小数。
	return strings.TrimRight(strings.TrimRight(d.RoundDown(nonTerminatingScale).rat().FloatString(nonTerminatingScale), "0"), ".")
}

// nonTerminatingScale 是除不尽的值转成字符串时保留的小数位数，远小于任何资产的最小计量单位。
const nonTerminatingScale = 18

func (d Decimal) Scale() int {
	s := d.String()
	if i := strings.IndexByte(s, '.'); i >= 0 {
		return len(s) - i - 1
	}
	return 0
}

func (d Decimal) Validate(maxScale int, allowNegative bool) error {
	if (!allowNegative && d.IsNegative()) || d.Scale() > maxScale {
		return ErrInvalidDecimal
	}
	return nil
}

// RoundDown 向零截断到 scale 位小数（数量按精度取整、除法结果收敛为有限小数时用）。
func (d Decimal) RoundDown(scale int) Decimal {
	if scale < 0 {
		scale = 0
	}
	factor := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)
	scaled := new(big.Rat).Mul(d.rat(), new(big.Rat).SetInt(factor))
	// big.Int.Quo 向零取整。
	whole := new(big.Int).Quo(scaled.Num(), scaled.Denom())
	return Decimal{v: new(big.Rat).SetFrac(whole, factor)}
}

// FloorToStep 把正数向下取整到步长的整数倍；值或步长不为正时返回 0。
func FloorToStep(value, step Decimal) Decimal {
	if value.Cmp(Zero()) <= 0 || step.Cmp(Zero()) <= 0 {
		return Zero()
	}
	units := new(big.Rat).Quo(value.rat(), step.rat())
	whole := new(big.Int).Quo(units.Num(), units.Denom())
	return Decimal{v: new(big.Rat).Mul(new(big.Rat).SetInt(whole), step.rat())}
}
