package jsonpath

import (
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

// BenchmarkFilterExpr exercises the filter itself: a comparison, the built-in
// match() with a literal pattern, a non-singular existence test and count().
func BenchmarkFilterExpr(b *testing.B) {
	for _, tt := range []struct {
		name, query string
	}{
		{"Compare", `$.items[?@.price < 10].id`},
		{"Match", `$.skip[?match(@.name, 'item-1.*')].id`},
		{"Search", `$.skip[?search(@.name, 'item-1')].id`},
		{"Exists", `$.skip[?@.tags[*]].id`},
		{"Count", `$.skip[?count(@.*) == 3].id`},
		{"Length", `$.skip[?length(@.name) > 10].id`},
		{"Value", `$.skip[?value(@.id) > 10000].id`},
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
			members = append(members, Member{fmt.Sprintf("k%d", i), Int(int64(i))})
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
