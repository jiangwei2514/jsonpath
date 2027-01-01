package jsonpath

import (
	"bytes"
	"encoding/json/jsontext"
	"fmt"
	"strings"
	"testing"
)

// The query benchmarks use largeDocument (see stream_test.go), a 1.38 MiB
// document with two arrays of 20000 objects each, parsed once before evaluation.

func benchParsed(b *testing.B, query string) (*Path, *Value) {
	b.Helper()
	doc, err := ParseJSON(largeDocument(20000))
	if err != nil {
		b.Fatal(err)
	}
	return MustParse(query), doc
}

// BenchmarkParse measures compiling queries with different shapes into a Path.
func BenchmarkParse(b *testing.B) {
	long := strings.Builder{}
	for i := range 24 {
		if i > 0 {
			long.WriteByte(',')
		}
		fmt.Fprintf(&long, "'k%d'", i)
	}
	for _, tt := range []struct {
		name, query string
	}{
		{"Root", `$`},
		{"Singular", `$.store.book[0].title`},
		{"Streamed", `$.items[*].id`},
		{"Descendant", `$..id`},
		{"Filter", `$.store.book[?@.price < 10].title`},
		{"WideKeys", `$[` + long.String() + `].v`},
	} {
		b.Run(tt.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := Parse(tt.query); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkDecode measures decoding largeDocument into a Value, from a byte
// slice (ParseJSON) and from a reader (ReadJSON).
func BenchmarkDecode(b *testing.B) {
	data := largeDocument(20000)
	b.Run("ParseJSON", func(b *testing.B) {
		b.SetBytes(int64(len(data)))
		b.ReportAllocs()
		for b.Loop() {
			if _, err := ParseJSON(data); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("ReadJSON", func(b *testing.B) {
		b.SetBytes(int64(len(data)))
		b.ReportAllocs()
		for b.Loop() {
			if _, err := ReadJSON(bytes.NewReader(data)); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkDuplicateNameChecks compares the default Member-based check with
// jsontext's check on the same valid input. Explicit false changes the checking
// strategy, not whether duplicate names are rejected.
func BenchmarkDuplicateNameChecks(b *testing.B) {
	data := largeDocument(20000)
	p := MustParse(`$..id`)
	for _, check := range []struct {
		name string
		opts []jsontext.Options
	}{
		{"Default", nil},
		{"Decoder", []jsontext.Options{jsontext.AllowDuplicateNames(false)}},
	} {
		for _, tc := range []struct {
			name string
			run  func() error
		}{
			{"ParseJSON", func() error { _, err := ParseJSON(data, check.opts...); return err }},
			{"ReadJSON", func() error { _, err := ReadJSON(bytes.NewReader(data), check.opts...); return err }},
			{"QueryJSON", func() error {
				values, err := p.Values(FromJSON(data, check.opts...)).Collect()
				if err == nil && len(values) != 40000 {
					return fmt.Errorf("selected %d values, want 40000", len(values))
				}
				return err
			}},
		} {
			b.Run(tc.name+"/"+check.name, func(b *testing.B) {
				if err := tc.run(); err != nil {
					b.Fatal(err)
				}
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()
				for b.Loop() {
					if err := tc.run(); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// BenchmarkQuery compares the cost of tracking node locations (Query) with
// collecting values only (QueryValues).
func BenchmarkQuery(b *testing.B) {
	p, doc := benchParsed(b, `$.items[*].id`)
	b.Run("Query", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			p.Nodes(FromValue(doc)).Collect()
		}
	})
	b.Run("QueryValues", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			p.Values(FromValue(doc)).Collect()
		}
	})
}

// BenchmarkDescendant compares the cost of tracking node locations (Query)
// with collecting values only (QueryValues) on queries whose descendant segment
// visits many nodes but selects few of them: those are the queries that a
// lazily created path helps, since a location is then only created for the
// nodes on the path of a result.
func BenchmarkDescendant(b *testing.B) {
	for _, tt := range []struct {
		name, query string
	}{
		{"Filter", `$..[?@.price == 99].id`}, // few results out of every visited node
		{"Name", `$..id`},                    // every visited node can have a result below it
		{"Wildcard", `$..*`},                 // every visited node is a result
	} {
		p, doc := benchParsed(b, tt.query)
		b.Run(tt.name+"/Query", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				p.Nodes(FromValue(doc)).Collect()
			}
		})
		b.Run(tt.name+"/QueryValues", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				p.Values(FromValue(doc)).Collect()
			}
		})
	}
}

// BenchmarkQueryFew measures a query that selects a few nodes, which is the
// common case of a query with a limit or a narrow filter. It guards against the
// path tracking reserving a whole chunk of locations (see locArena) for a
// handful of nodes.
func BenchmarkQueryFew(b *testing.B) {
	p, doc := benchParsed(b, `$.items[0:10].id`)
	b.ReportAllocs()
	for b.Loop() {
		p.Nodes(FromValue(doc)).Collect()
	}
}

// BenchmarkQuerySingular measures a singular query of names and indexes, whose
// path the parser builds once: no location is allocated per node.
func BenchmarkQuerySingular(b *testing.B) {
	p, doc := benchParsed(b, `$.items[1000].id`)
	b.Run("Query", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			p.Nodes(FromValue(doc)).Collect()
		}
	})
	b.Run("QueryValues", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			p.Values(FromValue(doc)).Collect()
		}
	})
	b.Run("NormalizedPath", func(b *testing.B) {
		nodes := mustNodes(p.Nodes(FromValue(doc)).Collect())
		b.ReportAllocs()
		for b.Loop() {
			for _, n := range nodes {
				_ = n.NormalizedPath()
			}
		}
	})
}

// BenchmarkQueryOne measures QueryOne and QueryFirst, which only look at the
// first nodes of the result.
func BenchmarkQueryOne(b *testing.B) {
	p, doc := benchParsed(b, `$.items[1000].id`)
	b.Run("QueryOne", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := p.Values(FromValue(doc)).One(); err != nil {
				b.Fatal(err)
			}
		}
	})
	p = MustParse(`$.items[*].id`)
	b.Run("QueryFirst", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, ok, err := p.Values(FromValue(doc)).First(); err != nil || !ok {
				b.Fatalf("no node, error = %v", err)
			}
		}
	})
}

// BenchmarkFilterExpr exercises the filter itself: a comparison, the built-in
// match() with a literal pattern, a non-singular existence test and count().
func BenchmarkFilterExpr(b *testing.B) {
	for _, tt := range []struct {
		name, query string
	}{
		{"Compare", `$.items[?@.price < 10].id`},
		{"CompareLe", `$.items[?@.price <= 10].id`},
		{"Match", `$.skip[?match(@.name, 'item-1.*')].id`},
		{"Search", `$.skip[?search(@.name, 'item-1')].id`},
		{"Exists", `$.skip[?@.tags[*]].id`},
		{"Count", `$.skip[?count(@.*) == 3].id`},
		{"Length", `$.skip[?length(@.name) > 10].id`},
		{"Value", `$.skip[?value(@.id) > 10000].id`},
		{"ValueNonSingular", `$.skip[?value(@.tags[1:]) == 'b'].id`},
	} {
		b.Run(tt.name, func(b *testing.B) {
			p, doc := benchParsed(b, tt.query)
			b.ReportAllocs()
			for b.Loop() {
				p.Values(FromValue(doc)).Collect()
			}
		})
	}
}

// BenchmarkNumberFilter varies the hit rate without varying the input or
// retaining the results. Each hundred elements contains a single 1.
func BenchmarkNumberFilter(b *testing.B) {
	values := make([]*Value, 20000)
	for i := range values {
		values[i] = Int(0)
		if i%100 == 0 {
			values[i] = Int(1)
		}
	}
	src := FromValue(Array(values...))
	for _, tc := range []struct {
		name, query string
		want        int
	}{
		{"EqSparse", `$[?@ == 1]`, 200},
		{"EqDense", `$[?@ == 0]`, 19800},
		{"NeSparse", `$[?@ != 0]`, 200},
		{"NeDense", `$[?@ != 1]`, 19800},
	} {
		b.Run(tc.name, func(b *testing.B) {
			p := MustParse(tc.query)
			if got, err := p.Values(src).Collect(); err != nil || len(got) != tc.want {
				b.Fatalf("got %d matches, %v; want %d", len(got), err, tc.want)
			}
			b.ReportAllocs()
			for b.Loop() {
				for _, err := range p.Values(src).All() {
					if err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

// BenchmarkStoreFilter measures Query with a filter on the small document of
// RFC 9535 Section 1.5, where the fixed cost of a query dominates: the
// locations of the leading name segments are built by the parser (see
// staticLocations) rather than for each evaluation.
func BenchmarkStoreFilter(b *testing.B) {
	doc, err := ParseJSON([]byte(`{"store":{"book":[
		{"category":"reference","author":"Nigel Rees","title":"Sayings of the Century","price":8.95},
		{"category":"fiction","author":"Evelyn Waugh","title":"Sword of Honour","price":12.99},
		{"category":"fiction","author":"Herman Melville","title":"Moby Dick","isbn":"0-553-21311-3","price":8.99},
		{"category":"fiction","author":"J. R. R. Tolkien","title":"The Lord of the Rings","isbn":"0-395-19395-8","price":22.99}],
		"bicycle":{"color":"red","price":399}}}`))
	if err != nil {
		b.Fatal(err)
	}
	for _, tt := range []struct {
		name, query string
	}{
		{"filter-eq", `$.store.book[?@.category == 'fiction'].title`},
		{"filter-num", `$.store.book[?@.price < 10].title`},
	} {
		p := MustParse(tt.query)
		b.Run(tt.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				p.Nodes(FromValue(doc)).Collect()
			}
		})
	}
}

// BenchmarkPaths measures the cost of the paths of 20000 results.
func BenchmarkPaths(b *testing.B) {
	p, doc := benchParsed(b, `$.items[*].id`)
	nodes := mustNodes(p.Nodes(FromValue(doc)).Collect())
	b.Run("NormalizedPath", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, n := range nodes {
				_ = n.NormalizedPath()
			}
		}
	})
	b.Run("Pointer", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			for _, n := range nodes {
				_ = n.Pointer()
			}
		}
	})
}

func BenchmarkPathShapes(b *testing.B) {
	longName := strings.Repeat("member", 64)
	for _, tt := range []struct {
		name, key, query string
		depth            int
		arrays           bool
	}{
		{"Short", "id", `$.a.*`, 1, false},
		{"DeepPrefix", "id", "$" + strings.Repeat(".a", 32) + ".*", 32, false},
		{"DeepDynamic", "id", `$..id`, 32, false},
		{"LongPlain", longName, `$.*`, 0, false},
		{"LongEscaped", strings.Repeat("it's~/\n𝄞", 32), `$.*`, 0, false},
		{"DeepLongPlain", longName, "$.." + string(appendNormalizedName(nil, longName)), 32, false},
		{"VeryDeep", "id", `$..id`, 256, false},
		{"DeepArrays", "id", `$..id`, 32, true},
	} {
		doc := Object(Member{tt.key, Int(1)})
		for range tt.depth {
			if tt.arrays {
				doc = Object(Member{"a", Array(doc)})
			} else {
				doc = Object(Member{"a", doc})
			}
		}
		nodes := mustNodes(MustParse(tt.query).Nodes(FromValue(doc)).Collect())
		if len(nodes) != 1 {
			b.Fatalf("%s: got %d nodes, want 1", tt.name, len(nodes))
		}
		n := nodes[0]
		b.Run(tt.name+"/NormalizedPath", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = n.NormalizedPath()
			}
		})
		b.Run(tt.name+"/Pointer", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = n.Pointer()
			}
		})
	}
}

// BenchmarkGet measures member lookup on objects of different widths, which
// decides where object.lookupIndex should start building an index.
func BenchmarkGet(b *testing.B) {
	for _, width := range []int{indexThreshold, indexThreshold + 1, 64, 128} {
		var members []Member
		for i := range width {
			members = append(members, Member{fmt.Sprintf("k%d", i), newInt(int64(i))})
		}
		obj := Object(members...)
		name := fmt.Sprintf("k%d", width-1) // the last member: the worst case
		b.Run(fmt.Sprint(width), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				obj.Get(name)
			}
		})
	}
}

func BenchmarkAsNumber(b *testing.B) {
	for _, tt := range []struct {
		name, text string
	}{
		{"SmallInt", `42`},
		{"MaxInt64", `9223372036854775807`},
		{"MinInt64Overflow", `-9223372036854775809`},
		{"LongOverflow", strings.Repeat("9", 300)},
		{"ScaledInteger", "1" + strings.Repeat("0", 10000) + "e-10000"},
		{"MaxUint64", `18446744073709551615`},
		{"DecimalInteger", `9007199254740993.0`},
		{"ExponentInteger", `9.007199254740993e15`},
		{"Fraction", `3.14`},
		{"Underflow", `1e-400`},
		{"Float32Overflow", `1e39`},
		{"LongFraction", "1." + strings.Repeat("0", 1<<20) + "1"},
		{"LongInteger", "1." + strings.Repeat("0", 1<<20)},
	} {
		v, err := ParseJSON([]byte(tt.text))
		if err != nil {
			b.Fatal(err)
		}
		b.Run(tt.name+"/Int64", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				v.As[int64]()
			}
		})
		b.Run(tt.name+"/Uint64", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				v.As[uint64]()
			}
		})
		b.Run(tt.name+"/Float64", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				v.As[float64]()
			}
		})
		b.Run(tt.name+"/Float32", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				v.As[float32]()
			}
		})
	}
}
