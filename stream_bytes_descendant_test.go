package jsonpath

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func nestedByteDescendant(depth int, open, leaf, close string) string {
	return strings.Repeat(open, depth) + leaf + strings.Repeat(close, depth)
}

func TestByteDescendantLargeSpans(t *testing.T) {
	objects := nestedByteDescendant(160, `{"inner":`, `{"\u0069d":{ "n":1 }}`, `}`)
	arrays := nestedByteDescendant(160, `[`, `{"id":3}`, `,0]`)
	data := []byte(`{"groups":[{"child":` + objects + `,"branch":{"id":2},"id":4},` +
		`{"branch":` + objects + `,"child":` + arrays + `,"id":5}]}`)
	source := func() Source { return FromJSON(data) }
	parsed := FromValue(mustParseJSON(t, data))
	for _, query := range []string{
		`$.groups[*]..id`,
		`$.groups[*]..['branch','id','branch']..id`,
		`$.groups[*]..[-1,0,0].id`,
		`$..[0,'branch'].inner..id`,
	} {
		t.Run(query, func(t *testing.T) {
			p := MustParse(query)
			if !p.plan.byteEnabled() {
				t.Fatal("query must use the byte evaluator")
			}
			checkResults(t, func() Results[Node] { return p.Nodes(source()) }, mustResult(p.Nodes(parsed).Collect()))
			checkResults(t, func() Results[*Value] { return p.Values(source()) }, mustResult(p.Values(parsed).Collect()))
			checkResults(t, func() Results[jsontext.Value] { return p.Raw(source()) }, mustResult(p.Raw(parsed).Collect()))
		})
	}
	p := MustParse(`$..id`)
	raw := mustResult(p.Raw(source()).Collect())
	if len(raw) < 2 || string(raw[1]) != `{"n":1}` {
		t.Fatalf("descendant Raw must keep its compact encoding: %s", raw)
	}
}

func TestByteDescendantValidatesLargeSpansBeforeYield(t *testing.T) {
	p := MustParse(`$..id`)
	for _, tc := range []struct {
		name, leaf string
		want       error
	}{
		{"Range", `1e400`, ErrNumberOutOfRange},
		{"SyntaxBeforeRange", `[1e400,{"a":0,"\u0061":1}]`, jsontext.ErrDuplicateName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(`{"id":0,"later":` + nestedByteDescendant(160, `{"inner":`, tc.leaf, `}`) + `}`)
			gotError := false
			for v, err := range p.Raw(FromJSON(data)).All() {
				if !errors.Is(err, tc.want) || v != nil {
					t.Fatalf("got %s, %v; want no result and %v", v, err, tc.want)
				}
				gotError = true
			}
			if !gotError {
				t.Fatal("missing validation error")
			}
		})
	}
}

func TestByteDescendantCompletionAfterLargeSpan(t *testing.T) {
	p := MustParse(`$.target..id`)
	data := []byte(`{"target":` + nestedByteDescendant(160, `{"inner":`, `{"id":1}`, `}`) + `,"invalid":}`)
	results := p.Values(FromJSON(data))
	yielded := false
	for v, err := range results.All() {
		if err != nil || !v.Equal(Int(1)) {
			t.Fatalf("All got %v, %v before the consumer stopped", v, err)
		}
		yielded = true
		break
	}
	if !yielded {
		t.Fatal("All did not yield the result")
	}
	if v, ok, err := results.First(); err == nil || ok || v != nil {
		t.Fatalf("First got %v, %t, %v; want an error in the unread input", v, ok, err)
	}
}

func BenchmarkByteDescendant(b *testing.B) {
	for _, shape := range []struct {
		name, query, open, leaf, close string
	}{
		{"Object", `$..id`, `{"x":`, `{"id":1}`, `}`},
		{"Array", `$..[0].id`, `[`, `{"id":1}`, `,0]`},
	} {
		p := MustParse(shape.query)
		for _, depth := range []int{128, 512, 2048} {
			b.Run(fmt.Sprintf("%s/%d", shape.name, depth), func(b *testing.B) {
				data := []byte(nestedByteDescendant(depth, shape.open, shape.leaf, shape.close))
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()
				for b.Loop() {
					n := 0
					for _, err := range p.Values(FromJSON(data)).All() {
						if err != nil {
							b.Fatal(err)
						}
						n++
					}
					if n != 1 {
						b.Fatalf("selected %d values, want 1", n)
					}
				}
			})
		}
	}
}
