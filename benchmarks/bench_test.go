// Package benchmarks compares github.com/jiangwei2514/jsonpath with other Go
// JSONPath libraries. It is a separate module so that the libraries compared
// are not dependencies of the main module.
package benchmarks

import (
	"bytes"
	"encoding/json"
	"fmt"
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

// BenchmarkEndToEnd measures the whole path from a []byte document to the
// selected nodes: decoding plus evaluation. Run with -benchmem.
func BenchmarkEndToEnd(b *testing.B) {
	data := document(docSize)
	for _, bc := range benches {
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
	root, err := jsonpath.ParseJSON(data)
	if err != nil {
		b.Fatal(err)
	}
	var std any
	if err := json.Unmarshal(data, &std); err != nil {
		b.Fatal(err)
	}
	ojgDoc, err := oj.Parse(data)
	if err != nil {
		b.Fatal(err)
	}

	for _, bc := range benches {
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
