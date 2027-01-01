package jsonpath

import (
	"cmp"
	"strings"
)

// shortNumbers reports when float64 rounding is monotone and unequal floats
// settle the comparison. Ties (including underflow) need the original text.
// Compare long literals directly so even extreme mantissa/exponent cancellation
// never depends on the float parser's internal precision or exponent bounds.
func shortNumbers(a, b *Value) bool {
	return a.l <= 64 && b.l <= 64
}

// compareNumbers compares the decimal values of two JSON numbers.
func compareNumbers(a, b *Value) int {
	if shortNumbers(a, b) {
		if a.num() < b.num() {
			return -1
		}
		if a.num() > b.num() {
			return 1
		}
	}
	return compareNumberText(a.str(), b.str())
}

func compareNumberText(x, y string) int {
	if x == y {
		return 0
	}
	return compareDecimal(x, y)
}

// decimalView borrows a validated number's significant digits (possibly
// containing a point) and exponent. The first digit has weight 10^(exp+shift).
// An empty digit string denotes zero, regardless of its original sign.
type decimalView struct {
	digits, exp   string
	shift         int64
	sign, expSign int
}

func viewDecimal(s string) decimalView {
	d := decimalView{sign: 1, expSign: 1}
	if s[0] == '-' {
		d.sign, s = -1, s[1:]
	}
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		d.exp, s = s[i+1:], s[:i]
		switch d.exp[0] {
		case '-':
			d.expSign, d.exp = -1, d.exp[1:]
		case '+':
			d.exp = d.exp[1:]
		}
	}
	if s[0] == '0' {
		// A JSON integer part starting with zero is exactly "0".
		if len(s) == 1 {
			return decimalView{}
		}
		d.digits = strings.TrimLeft(s[2:], "0")
		if d.digits == "" {
			return decimalView{}
		}
		d.shift = -1 - int64(len(s[2:])-len(d.digits))
	} else {
		integer, _, _ := strings.Cut(s, ".")
		d.shift = int64(len(integer) - 1)
		d.digits = s
	}
	return d
}

// compareWeights subtracts signed exponents from right to left, starting
// with the difference in point positions (bounded by the two uint32 text
// lengths). Go's signed remainders are in [-9,9], so the most significant
// nonzero remainder determines the sign. No exponent ever needs to fit in
// an integer, and no powers of ten are materialized.
func compareWeights(a, b decimalView) int {
	carry := a.shift - b.shift
	order := 0
	for i, j := len(a.exp), len(b.exp); i > 0 || j > 0; {
		if i > 0 {
			i--
			carry += int64(a.expSign * int(a.exp[i]-'0'))
		}
		if j > 0 {
			j--
			carry -= int64(b.expSign * int(b.exp[j]-'0'))
		}
		if r := carry % 10; r != 0 {
			order = cmp.Compare(r, 0)
		}
		carry /= 10
	}
	if carry != 0 {
		return cmp.Compare(carry, 0)
	}
	return order
}

func (d *decimalView) nextDigit() byte {
	if len(d.digits) == 0 {
		return '0'
	}
	if d.digits[0] == '.' {
		d.digits = d.digits[1:]
	}
	c := d.digits[0]
	d.digits = d.digits[1:]
	return c
}

func compareDecimal(x, y string) int {
	a, b := viewDecimal(x), viewDecimal(y)
	if a.sign != b.sign {
		return cmp.Compare(a.sign, b.sign)
	}
	if order := compareWeights(a, b); order != 0 {
		return a.sign * order
	}
	for len(a.digits) > 0 || len(b.digits) > 0 {
		if order := cmp.Compare(a.nextDigit(), b.nextDigit()); order != 0 {
			return a.sign * order
		}
	}
	return 0
}
