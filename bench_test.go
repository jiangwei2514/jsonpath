package jsonpath

import (
	"bytes"
	"fmt"
	"testing"
)

// The benchmarks use largeDocument (see stream_test.go), a 2.25 MiB document
// of 20000 objects, parsed once so that they measure query evaluation only.

func benchParsed(b *testing.B, query string) (*Path, *Value) {
	b.Helper()
	doc, err := ParseJSON(largeDocument(20000))
	if err != nil {
		b.Fatal(err)
	}
	return MustParse(query), doc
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

// BenchmarkQuery compares the cost of tracking node locations (Query) with
// collecting values only (QueryValues).
func BenchmarkQuery(b *testing.B) {
	p, doc := benchParsed(b, `$.items[*].id`)
	b.Run("Query", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			p.Query(doc)
		}
	})
	b.Run("QueryValues", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			p.QueryValues(doc)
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
				p.Query(doc)
			}
		})
		b.Run(tt.name+"/QueryValues", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				p.QueryValues(doc)
			}
		})
	}
}

// BenchmarkQueryInto measures reusing one nodelist buffer, which removes the
// growth of the nodelist from what a query that selects many nodes allocates.
// The buffer is sized like the result, as a caller that runs the query in a
// loop would end up with after the first evaluation.
func BenchmarkQueryInto(b *testing.B) {
	p, doc := benchParsed(b, `$.items[*].id`)
	buf := make(NodeList, 0, 20000)
	b.ReportAllocs()
	for b.Loop() {
		buf = p.QueryInto(doc, buf[:0])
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
		p.Query(doc)
	}
}

// BenchmarkQuerySingular measures a singular query of names and indexes, whose
// path the parser builds once: no location is allocated per node.
func BenchmarkQuerySingular(b *testing.B) {
	p, doc := benchParsed(b, `$.items[1000].id`)
	b.Run("Query", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			p.Query(doc)
		}
	})
	b.Run("NormalizedPath", func(b *testing.B) {
		nodes := p.Query(doc)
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
			if _, err := p.QueryOne(doc); err != nil {
				b.Fatal(err)
			}
		}
	})
	p = MustParse(`$.items[*].id`)
	b.Run("QueryFirst", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, ok := p.QueryFirst(doc); !ok {
				b.Fatal("no node")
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
				p.QueryValues(doc)
			}
		})
	}
}

// BenchmarkPaths measures the cost of the paths of 20000 results.
func BenchmarkPaths(b *testing.B) {
	p, doc := benchParsed(b, `$.items[*].id`)
	nodes := p.Query(doc)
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
