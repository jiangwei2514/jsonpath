// Package benchmarks compares github.com/jiangwei2514/jsonpath with other Go
// JSONPath libraries. It is a separate module so that the libraries compared
// are not dependencies of the main module.
package benchmarks

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"testing"

	asai "github.com/AsaiYusuke/jsonpath/v2"
	paessler "github.com/PaesslerAG/jsonpath"
	"github.com/jiangwei2514/jsonpath"
	"github.com/ohler55/ojg/jp"
	"github.com/ohler55/ojg/oj"
	theory "github.com/theory/jsonpath"
)

// document builds the document the benchmarks run on: two arrays of n objects
// ("skip" is only skipped by the queries, "items" is queried) and one scalar.
// For n = 20000 it is 1,444,702 bytes (about 1.38 MiB).
func document(n int) []byte {
	var b bytes.Buffer
	b.WriteString(`{"skip":[`)
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":%d,"name":"item-%d","tags":["a","b"]}`, i, i)
	}
	b.WriteString(`],"items":[`)
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":%d,"price":%d}`, i, i%100)
	}
	b.WriteString(`],"target":42}`)
	return b.Bytes()
}

const docSize = 20000

// bench is one query. The syntax differs a little between libraries: ojg,
// AsaiYusuke and PaesslerAG use parentheses around a filter. AsaiYusuke uses
// the ojg query text; want checks the number of selected nodes.
type bench struct {
	name    string
	rfc     string // RFC 9535 syntax: this module and theory/jsonpath
	ojg     string
	paessl  string
	want    int  // number of nodes selected
	noPaess bool // PaesslerAG cannot express the query
}

var benches = []bench{
	{
		name:   "Project",
		rfc:    `$.items[*].id`,
		ojg:    `$.items[*].id`,
		paessl: `$.items[*].id`,
		want:   docSize,
	},
	{
		name:   "Filter",
		rfc:    `$.items[?@.price == 99].id`,
		ojg:    `$.items[?(@.price == 99)].id`,
		paessl: `$.items[?(@.price == 99)].id`,
		want:   docSize / 100,
	},
	{
		name:   "Single",
		rfc:    `$.target`,
		ojg:    `$.target`,
		paessl: `$.target`,
		want:   1,
	},
	{
		name:   "Descendant",
		rfc:    `$..id`,
		ojg:    `$..id`,
		paessl: `$..id`,
		want:   2 * docSize,
	},
}

// impl runs one query on a document held in memory, decoding it as the library
// requires, and returns the number of nodes selected. Decoding is part of the
// measurement: not building a tree is what the streaming API is for.
type impl struct {
	name string
	// prepare compiles the query once, outside the measured loop.
	prepare func(b bench) (run func(data []byte) (int, error), err error)
}

var impls = []impl{
	{"this/BytesRaw", func(b bench) (func([]byte) (int, error), error) {
		p, err := jsonpath.Parse(b.rfc)
		if err != nil {
			return nil, err
		}
		return func(data []byte) (int, error) {
			n := 0
			for _, err := range p.Raw(jsonpath.FromJSON(data)).All() {
				if err != nil {
					return 0, err
				}
				n++
			}
			return n, nil
		}, nil
	}},
	{"this/BytesValues", func(b bench) (func([]byte) (int, error), error) {
		p, err := jsonpath.Parse(b.rfc)
		if err != nil {
			return nil, err
		}
		return func(data []byte) (int, error) {
			n := 0
			for _, err := range p.Values(jsonpath.FromJSON(data)).All() {
				if err != nil {
					return 0, err
				}
				n++
			}
			return n, nil
		}, nil
	}},
	{"this/BytesCollect", func(b bench) (func([]byte) (int, error), error) {
		p, err := jsonpath.Parse(b.rfc)
		if err != nil {
			return nil, err
		}
		return func(data []byte) (int, error) {
			values, err := p.Values(jsonpath.FromJSON(data)).Collect()
			return len(values), err
		}, nil
	}},
	{"this/Stream", func(b bench) (func([]byte) (int, error), error) {
		p, err := jsonpath.Parse(b.rfc)
		if err != nil {
			return nil, err
		}
		return func(data []byte) (int, error) {
			n := 0
			for _, err := range p.Values(jsonpath.FromReader(bytes.NewReader(data))).All() {
				if err != nil {
					return 0, err
				}
				n++
			}
			return n, nil
		}, nil
	}},
	{"this/StreamRaw", func(b bench) (func([]byte) (int, error), error) {
		p, err := jsonpath.Parse(b.rfc)
		if err != nil {
			return nil, err
		}
		return func(data []byte) (int, error) {
			n := 0
			for _, err := range p.Raw(jsonpath.FromReader(bytes.NewReader(data))).All() {
				if err != nil {
					return 0, err
				}
				n++
			}
			return n, nil
		}, nil
	}},
	{"this/ParseJSON+Query", func(b bench) (func([]byte) (int, error), error) {
		p, err := jsonpath.Parse(b.rfc)
		if err != nil {
			return nil, err
		}
		return func(data []byte) (int, error) {
			root, err := jsonpath.ParseJSON(data)
			if err != nil {
				return 0, err
			}
			values, err := p.Values(jsonpath.FromValue(root)).Collect()
			return len(values), err
		}, nil
	}},
	{"theory", func(b bench) (func([]byte) (int, error), error) {
		p, err := theory.Parse(b.rfc)
		if err != nil {
			return nil, err
		}
		return func(data []byte) (int, error) {
			var v any
			if err := json.Unmarshal(data, &v); err != nil {
				return 0, err
			}
			return len(p.Select(v)), nil
		}, nil
	}},
	{"ojg", func(b bench) (func([]byte) (int, error), error) {
		x, err := jp.ParseString(b.ojg)
		if err != nil {
			return nil, err
		}
		return func(data []byte) (int, error) {
			v, err := oj.Parse(data)
			if err != nil {
				return 0, err
			}
			return len(x.Get(v)), nil
		}, nil
	}},
	{"AsaiYusuke", func(b bench) (func([]byte) (int, error), error) {
		p, err := asai.Parse(b.ojg)
		if err != nil {
			return nil, err
		}
		return func(data []byte) (int, error) {
			var v any
			if err := json.Unmarshal(data, &v); err != nil {
				return 0, err
			}
			values, err := p(v)
			return len(values), err
		}, nil
	}},
	{"PaesslerAG", func(b bench) (func([]byte) (int, error), error) {
		if b.noPaess {
			return nil, nil
		}
		return func(data []byte) (int, error) {
			var v any
			if err := json.Unmarshal(data, &v); err != nil {
				return 0, err
			}
			r, err := paessler.Get(b.paessl, v)
			if err != nil {
				return 0, err
			}
			if s, ok := r.([]any); ok {
				return len(s), nil
			}
			return 1, nil // $.target selects a single value, not a slice
		}, nil
	}},
}

func decodeBenchmarkDocument(t testing.TB, data []byte) (*jsonpath.Value, any, any) {
	t.Helper()
	root, err := jsonpath.ParseJSON(data)
	if err != nil {
		t.Fatal(err)
	}
	var std any
	if err := json.Unmarshal(data, &std); err != nil {
		t.Fatal(err)
	}
	ojgDoc, err := oj.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	return root, std, ojgDoc
}

func verifyBenchmarkResults(t testing.TB, bc bench, data []byte) {
	t.Helper()
	var want []int64
	switch bc.name {
	case "Project":
		for i := range docSize {
			want = append(want, int64(i))
		}
	case "Filter":
		for i := 99; i < docSize; i += 100 {
			want = append(want, int64(i))
		}
	case "Single":
		want = []int64{42}
	case "Descendant":
		for range 2 {
			for i := range docSize {
				want = append(want, int64(i))
			}
		}
		slices.Sort(want)
	default:
		t.Fatalf("no expected values for benchmark %q", bc.name)
	}
	if len(want) != bc.want {
		t.Fatalf("%s expects %d values, benchmark declares %d", bc.name, len(want), bc.want)
	}
	root, std, ojgDoc := decodeBenchmarkDocument(t, data)
	p, err := jsonpath.Parse(bc.rfc)
	if err != nil {
		t.Fatal(err)
	}
	tp, err := theory.Parse(bc.rfc)
	if err != nil {
		t.Fatal(err)
	}
	x, err := jp.ParseString(bc.ojg)
	if err != nil {
		t.Fatal(err)
	}
	a, err := asai.Parse(bc.ojg)
	if err != nil {
		t.Fatal(err)
	}
	values, err := p.Values(jsonpath.FromValue(root)).Collect()
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := p.Nodes(jsonpath.FromValue(root)).Collect()
	if err != nil {
		t.Fatal(err)
	}
	src := jsonpath.FromJSON(data)
	collected, err := p.Values(src).Collect()
	if err != nil {
		t.Fatal(err)
	}
	var byteValues, byteRaw []*jsonpath.Value
	for v, err := range p.Values(src).All() {
		if err != nil {
			t.Fatal(err)
		}
		byteValues = append(byteValues, v)
	}
	for raw, err := range p.Raw(src).All() {
		if err != nil {
			t.Fatal(err)
		}
		v, err := jsonpath.ParseJSON(raw)
		if err != nil {
			t.Fatal(err)
		}
		byteRaw = append(byteRaw, v)
	}
	var nodeValues, streamed, rawValues []*jsonpath.Value
	for _, n := range nodes {
		nodeValues = append(nodeValues, n.Value)
	}
	for v, err := range p.Values(jsonpath.FromReader(bytes.NewReader(data))).All() {
		if err != nil {
			t.Fatal(err)
		}
		streamed = append(streamed, v)
	}
	for raw, err := range p.Raw(jsonpath.FromReader(bytes.NewReader(data))).All() {
		if err != nil {
			t.Fatal(err)
		}
		v, err := jsonpath.ParseJSON(raw)
		if err != nil {
			t.Fatal(err)
		}
		rawValues = append(rawValues, v)
	}
	asaiValues, err := a(std)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		values any
	}{
		{"this/QueryValues", values}, {"this/Query", nodeValues},
		{"this/BytesRaw", byteRaw}, {"this/BytesValues", byteValues}, {"this/BytesCollect", collected},
		{"this/Stream", streamed}, {"this/StreamRaw", rawValues},
		{"theory", tp.Select(std)}, {"ojg", x.Get(ojgDoc)}, {"AsaiYusuke", asaiValues},
	}
	if !bc.noPaess {
		v, err := paessler.Get(bc.paessl, std)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := v.([]any); !ok {
			v = []any{v}
		}
		cases = append(cases, struct {
			name   string
			values any
		}{"PaesslerAG", v})
	}
	for _, tc := range cases {
		encoded, err := json.Marshal(tc.values)
		if err != nil {
			t.Fatalf("%s/%s: %v", bc.name, tc.name, err)
		}
		array, err := jsonpath.ParseJSON(encoded)
		if err != nil || array.Kind() != jsontext.KindBeginArray {
			t.Fatalf("%s/%s returned a non-array: %v", bc.name, tc.name, err)
		}
		got := make([]int64, array.Len())
		for i, v := range array.Elems() {
			var ok bool
			if got[i], ok = v.As[int64](); !ok {
				t.Fatalf("%s/%s value %d is not an exact integer: %v", bc.name, tc.name, i, v)
			}
		}
		if bc.name == "Descendant" {
			slices.Sort(got)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s/%s values differ: got %d %v..., want %d %v...", bc.name, tc.name, len(got), got[:min(12, len(got))], len(want), want[:min(12, len(want))])
		}
	}
}

func TestBenchmarkResults(t *testing.T) {
	data := document(docSize)
	for _, bc := range benches {
		t.Run(bc.name, func(t *testing.T) {
			verifyBenchmarkResults(t, bc, data)
			for _, im := range impls {
				run, err := im.prepare(bc)
				if err != nil {
					t.Fatal(err)
				}
				if run == nil {
					continue
				}
				if n, err := run(data); err != nil || n != bc.want {
					t.Fatalf("%s returned %d nodes, %v; want %d", im.name, n, err, bc.want)
				}
			}
		})
	}
}

// BenchmarkEndToEnd measures the whole path from a []byte document to the
// selected nodes: decoding plus evaluation. Run with -benchmem.
func BenchmarkEndToEnd(b *testing.B) {
	data := document(docSize)
	for _, bc := range benches {
		verifyBenchmarkResults(b, bc, data)
		for _, im := range impls {
			run, err := im.prepare(bc)
			if err != nil {
				b.Fatalf("%s: %s: %v", bc.name, im.name, err)
			}
			if run == nil {
				continue
			}
			b.Run(bc.name+"/"+im.name, func(b *testing.B) {
				if n, err := run(data); err != nil || n != bc.want {
					b.Fatalf("got %d nodes, err %v; want %d", n, err, bc.want)
				}
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()
				for b.Loop() {
					if _, err := run(data); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// BenchmarkQueryOnly measures evaluation alone, on a document that was decoded
// beforehand. Streaming has no counterpart here, so it is not included.
func BenchmarkQueryOnly(b *testing.B) {
	data := document(docSize)
	root, std, ojgDoc := decodeBenchmarkDocument(b, data)

	for _, bc := range benches {
		verifyBenchmarkResults(b, bc, data)
		p, err := jsonpath.Parse(bc.rfc)
		if err != nil {
			b.Fatal(err)
		}
		t, err := theory.Parse(bc.rfc)
		if err != nil {
			b.Fatal(err)
		}
		x, err := jp.ParseString(bc.ojg)
		if err != nil {
			b.Fatal(err)
		}
		a, err := asai.Parse(bc.ojg)
		if err != nil {
			b.Fatal(err)
		}
		cases := []struct {
			name string
			run  func() int
		}{
			{"this/QueryValues", func() int {
				values, err := p.Values(jsonpath.FromValue(root)).Collect()
				if err != nil {
					b.Fatal(err)
				}
				return len(values)
			}},
			{"this/Query", func() int {
				nodes, err := p.Nodes(jsonpath.FromValue(root)).Collect()
				if err != nil {
					b.Fatal(err)
				}
				return len(nodes)
			}},
			{"theory", func() int { return len(t.Select(std)) }},
			{"ojg", func() int { return len(x.Get(ojgDoc)) }},
			{"AsaiYusuke", func() int {
				values, err := a(std)
				if err != nil {
					b.Fatal(err)
				}
				return len(values)
			}},
		}
		if !bc.noPaess {
			cases = append(cases, struct {
				name string
				run  func() int
			}{"PaesslerAG", func() int {
				r, err := paessler.Get(bc.paessl, std)
				if err != nil {
					return -1
				}
				if s, ok := r.([]any); ok {
					return len(s)
				}
				return 1
			}})
		}
		for _, c := range cases {
			b.Run(bc.name+"/"+c.name, func(b *testing.B) {
				if n := c.run(); n != bc.want {
					b.Fatalf("got %d nodes; want %d", n, bc.want)
				}
				b.ReportAllocs()
				for b.Loop() {
					c.run()
				}
			})
		}
	}
}
