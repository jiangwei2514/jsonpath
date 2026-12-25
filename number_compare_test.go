package jsonpath

import (
	"encoding/json/jsontext"
	"math/big"
	"strconv"
	"strings"
	"testing"
)

func TestExactNumberComparison(t *testing.T) {
	zeros := strings.Repeat("0", 1000)
	for _, tc := range []struct {
		a, b string
		want int
	}{
		{"9007199254740992", "9007199254740993", -1},
		{"-9007199254740993", "-9007199254740992", -1},
		{"9007199254740993.0", "9.007199254740993e15", 0},
		{"18446744073709551615", "18446744073709551616", -1},
		{"0.1", "0.10000000000000001", -1},
		{"19.999999999999999999", "20", -1},
		{"-1.00000000000000001e100", "-1e100", -1},
		{"1.23e+02", "12300E-2", 0},
		{"-0.0", "0E100", 0},
		{"-1e-400", "-0", -1},
		{"1e-400", "0", 1},
		{"1e-400", "10e-401", 0},
		{"1e-400", "1e-401", 1},
		{"1." + zeros + "1", "1", 1},
		{"0." + zeros + "123", "123e-1003", 0},
		{"1e-1" + zeros, "1e-" + strings.Repeat("9", 1000), -1},
		{"10e-1" + zeros, "1e-" + strings.Repeat("9", 1000), 0},
		{"1e-1" + zeros, "0.1e-" + strings.Repeat("9", 1000), 0},
	} {
		a := mustParseJSON(t, []byte(tc.a))
		b := mustParseJSON(t, []byte(tc.b))
		if compareNumbers(a, b) != tc.want || compareNumbers(b, a) != -tc.want || a.Equal(b) != (tc.want == 0) {
			t.Errorf("compare(%s, %s) = %d, want %d", tc.a, tc.b, compareNumbers(a, b), tc.want)
		}
	}
	if Int(9007199254740993).Equal(Uint(9007199254740992)) || !Float(0.1).Equal(mustParseJSON(t, []byte("0.10"))) {
		t.Error("constructed numbers must compare by JSON text value")
	}
}

func TestNumberFilterSources(t *testing.T) {
	const data = `[{"id":1,"n":9007199254740992},{"id":2,"n":9007199254740993.0},{"id":3,"n":9007199254740994}]`
	for _, tc := range []struct{ op, ids string }{
		{"==", "2"}, {"!=", "13"}, {"<", "1"}, {"<=", "12"}, {">", "3"}, {">=", "23"},
	} {
		p := MustParse(`$[?@.n ` + tc.op + ` 9.007199254740993e15].id`)
		for name, src := range map[string]Source{
			"bytes": FromJSON([]byte(data)), "value": FromValue(mustParseJSON(t, []byte(data))),
			"reader": FromReader(strings.NewReader(data)), "decoder": FromDecoder(jsontext.NewDecoder(strings.NewReader(data))),
		} {
			var ids string
			for v, err := range p.Values(src).All() {
				if err != nil {
					t.Fatal(err)
				}
				ids += v.String()
			}
			if ids != tc.ids {
				t.Errorf("%s %s got IDs %s, want %s", name, tc.op, ids, tc.ids)
			}
		}
	}
	nested := FromJSON([]byte(`[{"a":[{"x":1e-400}],"b":[{"x":0}]},{"a":[{"x":1e-400}],"b":[{"x":10e-401}]}]`))
	if got := mustResult(MustParse(`$[?@.a == @.b]`).Nodes(nested).Collect()); len(got) != 1 || got[0].Pointer() != "/1" {
		t.Fatalf("unexpected nested matches: %v", got)
	}
}

func FuzzNumberCompare(f *testing.F) {
	f.Add("1.23e2", "123.00")
	f.Add("1e-400", "-0")
	f.Add("9007199254740992", "9007199254740993")
	f.Add("0.00123", "123e-5")
	f.Add("-1.00000000000000001", "-1")
	f.Fuzz(func(t *testing.T, x, y string) {
		// Bound only the reference calculation, never expand arbitrary exponents.
		for _, s := range []string{x, y} {
			if len(s) > 1024 || !isJSONNumber(s) {
				return
			}
			if i := strings.IndexAny(s, "eE"); i >= 0 {
				if _, err := strconv.ParseInt(s[i+1:], 10, 12); err != nil {
					return
				}
			}
		}
		a, okA := new(big.Rat).SetString(x)
		b, okB := new(big.Rat).SetString(y)
		if !okA || !okB {
			t.Fatalf("invalid reference: %s, %s", x, y)
		}
		want := a.Cmp(b)
		if compareDecimal(x, y) != want || compareDecimal(y, x) != -want {
			t.Fatalf("decimal(%s, %s) = %d, want %d", x, y, compareDecimal(x, y), want)
		}
		l, errL := Number(x)
		r, errR := Number(y)
		if errL == nil && errR == nil && compareNumbers(l, r) != want {
			t.Fatalf("compare(%s, %s) = %d, want %d", x, y, compareNumbers(l, r), want)
		}
	})
}

func BenchmarkNumberCompare(b *testing.B) {
	for _, tc := range []struct{ name, x, y string }{
		{"SmallInt", "10", "11"}, {"EqualInt", "99", "99"}, {"Decimal", "0.1", "0.2"},
		{"Collision", "9007199254740992", "9007199254740993"}, {"Equivalent", "1.23e-2", "0.01230"},
		{"Underflow", "1e-400", "1e-401"}, {"Long", "1." + strings.Repeat("0", 1000) + "1", "1"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			x, y := mustResult(Number(tc.x)), mustResult(Number(tc.y))
			b.ReportAllocs()
			for b.Loop() {
				compareNumbers(x, y)
			}
		})
	}
}
