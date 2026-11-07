package jsonpath

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
)

func collect(t *testing.T, seq func(func(Node, error) bool)) (NodeList, error) {
	t.Helper()
	var nodes NodeList
	for n, err := range seq {
		if err != nil {
			return nodes, err
		}
		nodes = append(nodes, n)
	}
	return nodes, nil
}

// TestStreamCompliance checks that streaming produces exactly the same
// nodelist (values, order and paths) as in-memory evaluation for every valid
// query of the compliance test suite.
func TestStreamCompliance(t *testing.T) {
	data, err := os.ReadFile("testdata/cts.json")
	if err != nil {
		t.Skipf("compliance test suite not available: %v", err)
	}
	var suite struct {
		Tests []ctsCase `json:"tests"`
	}
	if err := json.Unmarshal(data, &suite); err != nil {
		t.Fatal(err)
	}
	for _, tc := range suite.Tests {
		if tc.InvalidSelector {
			continue
		}
		t.Run(tc.Name, func(t *testing.T) {
			p := MustParse(tc.Selector)
			doc := mustParseJSON(t, tc.Document)
			want := p.Query(doc)
			got, err := collect(t, p.Stream(bytes.NewReader(tc.Document)))
			if err != nil {
				t.Fatalf("Stream(%q): %v", tc.Selector, err)
			}
			if !Array(got.Values()...).Equal(Array(want.Values()...)) || !slices.Equal(got.NormalizedPaths(), want.NormalizedPaths()) {
				t.Errorf("Stream(%q)\n got: %v %q\nwant: %v %q", tc.Selector,
					Array(got.Values()...), got.NormalizedPaths(), Array(want.Values()...), want.NormalizedPaths())
			}
		})
	}
}

func TestStreamPrefix(t *testing.T) {
	tests := []struct {
		query           string
		streamed, total int
	}{
		{`$`, 0, 0},
		{`$.a.b[0][1:5:2].*`, 5, 5},
		{`$.items[?@.price > 10].name`, 3, 3},
		{`$.a[-1].b`, 1, 3},
		{`$.a[::-1]`, 1, 2},
		{`$.a[0,1]`, 1, 2},
		{`$.a..b`, 1, 2},
		{`$.a[?@.x == $.y]`, 0, 2},
	}
	for _, tt := range tests {
		s, n := MustParse(tt.query).StreamPrefix()
		if s != tt.streamed || n != tt.total {
			t.Errorf("%s: StreamPrefix() = %d, %d; want %d, %d", tt.query, s, n, tt.streamed, tt.total)
		}
	}
}

func TestStreamErrors(t *testing.T) {
	p := MustParse(`$.a`)

	nodes, err := collect(t, p.Stream(strings.NewReader(`{"a":1,"b":}`)))
	if err == nil || len(nodes) != 1 || nodes[0].Value.Text() != "1" {
		t.Errorf("syntax error after match: nodes=%v err=%v", nodes.Values(), err)
	}
	if _, err := collect(t, p.Stream(strings.NewReader(`{"a":1} {}`))); err == nil {
		t.Error("trailing data: want error")
	}
	if _, err := collect(t, p.Stream(strings.NewReader(``))); err == nil {
		t.Error("empty input: want error")
	}
	if _, err := collect(t, p.Stream(strings.NewReader(`{"a":1,"a":2}`))); err == nil {
		t.Error("duplicate names: want error")
	}
	nodes, err = collect(t, p.Stream(strings.NewReader(`{"a":1,"a":2}`), jsontext.AllowDuplicateNames(true)))
	if err != nil || len(nodes) != 1 || nodes[0].Value.Text() != "1" {
		t.Errorf("duplicate names allowed: nodes=%v err=%v", nodes.Values(), err)
	}
}

// TestStreamDecoderNDJSON queries a stream of JSON values, stopping early
// within the first value.
func TestStreamDecoderNDJSON(t *testing.T) {
	const input = `{"items":[{"id":1},{"id":2},{"id":3}],"tail":[1,2,3]}
{"items":[{"id":4}]}
{"items":[]}
`
	p := MustParse(`$.items[*].id`)
	dec := jsontext.NewDecoder(strings.NewReader(input))
	var got []string
	for first := true; dec.PeekKind() != jsontext.KindInvalid; first = false {
		for n, err := range p.StreamDecoder(dec) {
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, n.NormalizedPath()+"="+n.Value.String())
			if first {
				break
			}
		}
	}
	if _, err := dec.ReadToken(); err != io.EOF {
		t.Fatalf("expected EOF, got %v", err)
	}
	want := []string{`$['items'][0]['id']=1`, `$['items'][0]['id']=4`}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestStreamDecoderNested streams a value nested in a document the caller
// navigates with the decoder.
func TestStreamDecoderNested(t *testing.T) {
	dec := jsontext.NewDecoder(strings.NewReader(`{"meta":{"n":2},"data":[{"v":1},{"v":2}],"end":true}`))
	p := MustParse(`$[?@.v > 1]`)
	dec.ReadToken() // {
	var got []string
	for dec.PeekKind() == jsontext.KindString {
		tok, _ := dec.ReadToken()
		if tok.String() != "data" {
			dec.SkipValue()
			continue
		}
		for n, err := range p.StreamDecoder(dec) {
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, n.NormalizedPath()+"="+n.Value.String())
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		t.Fatal(err)
	}
	if want := []string{`$[1]={"v":2}`}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func largeDocument(n int) []byte {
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

// TestStreamSkipsUnselected verifies that values outside the selected paths
// are not materialized.
func TestStreamSkipsUnselected(t *testing.T) {
	data := largeDocument(2000)
	p := MustParse(`$.target`)
	streamAllocs := testing.AllocsPerRun(5, func() {
		for _, err := range p.Stream(bytes.NewReader(data)) {
			if err != nil {
				t.Fatal(err)
			}
		}
	})
	queryAllocs := testing.AllocsPerRun(5, func() {
		if _, err := p.QueryJSON(data); err != nil {
			t.Fatal(err)
		}
	})
	if streamAllocs > 100 || streamAllocs*50 > queryAllocs {
		t.Errorf("Stream allocs = %v, QueryJSON allocs = %v", streamAllocs, queryAllocs)
	}
}

// TestStreamFilterProjection checks that a filter candidate keeps exactly the
// members the query can observe, and that streaming still matches Query.
func TestStreamFilterProjection(t *testing.T) {
	names := func(selector string) map[string]struct{} {
		p := MustParse(selector)
		for i, seg := range p.q.segments {
			if len(seg.selectors) == 1 {
				if f, ok := seg.selectors[0].(*filterSelector); ok {
					return projectableNames(f, p.q.segments, i)
				}
			}
		}
		t.Fatalf("%q: no streamed filter", selector)
		return nil
	}
	check := func(selector string, want ...string) {
		t.Helper()
		got := names(selector)
		if len(got) != len(want) {
			t.Fatalf("%q: got %v, want %v", selector, got, want)
		}
		for _, name := range want {
			if _, ok := got[name]; !ok {
				t.Fatalf("%q: got %v, want %v", selector, got, want)
			}
		}
	}

	// The filter and the segment after it are the only observable members.
	check(`$.a[?@.p < 2].t`, "p", "t")
	// Deeper segments run on a member that is decoded in full anyway.
	check(`$.a[?@.p < 2].o.d`, "p", "o")
	check(`$.a[?@.p < 2].o[*]`, "p", "o")
	// An index selects nothing from an object.
	check(`$.a[?@.p < 2][0]`, "p")

	// Candidates that must be decoded in full.
	for _, selector := range []string{
		`$.a[?@.p < 2]`,           // the candidate itself is a result
		`$.a[?@.p < 2][*]`,        // a wildcard could select a dropped member
		`$.a[?@.p < 2][1:2]`,      // likewise for a slice
		`$.a[?@.p < 2]..x`,        // likewise for a descendant segment
		`$.a[?@.p < 2][?@.q]`,     // a filter could select a dropped member
		`$.a[?@]`,                 // a bare @ observes the candidate itself
		`$.a[?length(@) > 2].t`,   // likewise via a function argument
		`$.a[?@.*].t`,             // a wildcard inside the filter
		`$.a[?count(@..p) > 0].t`, // a descendant inside the filter
	} {
		if got := names(selector); got != nil {
			t.Errorf("%q: got %v, want full decode", selector, got)
		}
	}

	// Streaming must still agree with in-memory evaluation.
	doc := `{"a":[{"p":1,"t":"x","o":{"d":1},"skip":[1,2]},{"p":9,"t":"y"},{"p":1,"o":{"d":2}}]}`
	for _, selector := range []string{
		`$.a[?@.p < 2].t`,
		`$.a[?@.p < 2].o.d`,
		`$.a[?@.p < 2][0]`,
		`$.a[?@.p < 2]`,
		`$.a[?@.p < 2][*]`,
		`$.a[?@.p < 2][?@.t]`,
		`$.a[?length(@) > 2].t`,
	} {
		p := MustParse(selector)
		want := p.Query(mustParseJSON(t, []byte(doc)))
		got, err := collect(t, p.Stream(strings.NewReader(doc)))
		if err != nil {
			t.Fatalf("Stream(%q): %v", selector, err)
		}
		if !Array(got.Values()...).Equal(Array(want.Values()...)) || !slices.Equal(got.NormalizedPaths(), want.NormalizedPaths()) {
			t.Errorf("Stream(%q)\n got: %v %q\nwant: %v %q", selector,
				Array(got.Values()...), got.NormalizedPaths(), Array(want.Values()...), want.NormalizedPaths())
		}
	}
}

// TestStreamValues checks that the values-only entry points yield the same
// values as the node-based ones, and that errors are still reported last.
func TestStreamValues(t *testing.T) {
	doc := `{"store":{"book":[{"author":"a","price":1},{"author":"b","price":9},{"author":"c","price":20}]}}`
	for _, selector := range []string{
		`$.store.book[*].author`,
		`$.store.book[?@.price < 10].author`,
		`$.store.book[?@.price < 10]`,
		`$..author`,
		`$.store.book[0].author`,
		`$.nope`,
	} {
		p := MustParse(selector)
		want := p.QueryValues(mustParseJSON(t, []byte(doc)))
		var got []*Value
		for v, err := range p.StreamValues(strings.NewReader(doc)) {
			if err != nil {
				t.Fatalf("StreamValues(%q): %v", selector, err)
			}
			got = append(got, v)
		}
		if !Array(got...).Equal(Array(want...)) {
			t.Errorf("StreamValues(%q)\n got: %v\nwant: %v", selector, Array(got...), Array(want...))
		}
	}

	for _, doc := range []string{`{"a":}`, `{"a":1} {}`, ``} {
		p := MustParse(`$.a`)
		var last error
		for _, err := range p.StreamValues(strings.NewReader(doc)) {
			last = err
		}
		if last == nil {
			t.Errorf("StreamValues(%q): no error", doc)
		}
	}
}

// TestStreamDecoderValues checks the decoder-based values-only entry point,
// including that stopping early leaves dec positioned after the value.
func TestStreamDecoderValues(t *testing.T) {
	p := MustParse(`$.user.name`)
	in := "{\"user\":{\"name\":\"alice\"}}\n{\"user\":{\"name\":\"bob\"}}\n{\"other\":1}\n"
	dec := jsontext.NewDecoder(strings.NewReader(in))
	var names []string
	for dec.PeekKind() != jsontext.KindInvalid {
		for v, err := range p.StreamDecoderValues(dec) {
			if err != nil {
				t.Fatal(err)
			}
			names = append(names, v.Text())
		}
	}
	if !slices.Equal(names, []string{"alice", "bob"}) {
		t.Errorf("names = %v, want [alice bob]", names)
	}

	dec = jsontext.NewDecoder(strings.NewReader(`{"a":1,"b":2} {"c":3}`))
	for range p.StreamDecoderValues(dec) {
		break
	}
	if kind := dec.PeekKind(); kind != jsontext.KindBeginObject {
		t.Fatalf("after early stop: next kind = %v, want %v", kind, jsontext.KindBeginObject)
	}
	if _, err := dec.ReadValue(); err != nil {
		t.Fatalf("second value: %v", err)
	}
}

// TestStreamValuesAllocs checks that not tracking locations halves the
// allocations of a query with many results.
func TestStreamValuesAllocs(t *testing.T) {
	data := largeDocument(2000)
	p := MustParse(`$.items[*].price`)
	nodeAllocs := testing.AllocsPerRun(5, func() {
		for range p.Stream(bytes.NewReader(data)) {
		}
	})
	valueAllocs := testing.AllocsPerRun(5, func() {
		for range p.StreamValues(bytes.NewReader(data)) {
		}
	})
	if valueAllocs*2 > nodeAllocs {
		t.Errorf("StreamValues allocs = %v, Stream allocs = %v", valueAllocs, nodeAllocs)
	}
}

func BenchmarkParseJSON(b *testing.B) {
	data := largeDocument(20000)
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ParseJSON(data); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFilter(b *testing.B) {
	data := largeDocument(20000)
	p := MustParse(`$.items[?@.price == 99].id`)
	b.Run("QueryJSON", func(b *testing.B) {
		b.SetBytes(int64(len(data)))
		b.ReportAllocs()
		for b.Loop() {
			if _, err := p.QueryJSON(data); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Stream", func(b *testing.B) {
		b.SetBytes(int64(len(data)))
		b.ReportAllocs()
		for b.Loop() {
			for _, err := range p.Stream(bytes.NewReader(data)) {
				if err != nil {
					b.Fatal(err)
				}
			}
		}
	})
}
