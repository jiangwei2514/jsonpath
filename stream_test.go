package jsonpath

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"iter"
	"math/rand/v2"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"unsafe"
)

func collect(t *testing.T, seq func(func(Node, error) bool)) ([]Node, error) {
	t.Helper()
	var nodes []Node
	for n, err := range seq {
		if err != nil {
			return nodes, err
		}
		nodes = append(nodes, n)
	}
	return nodes, nil
}

// collectRaw decodes, with opts, the JSON texts that a raw entry point yields.
// Each text is decoded before the next iteration, since it is valid until
// then only.
func collectRaw(seq iter.Seq2[jsontext.Value, error], opts ...jsontext.Options) ([]*Value, error) {
	var vals []*Value
	for raw, err := range seq {
		if err != nil {
			return vals, err
		}
		v, err := DecodeValue(jsontext.NewDecoder(bytes.NewReader(raw), opts...))
		if err != nil {
			return vals, fmt.Errorf("yielded %q: %w", raw, err)
		}
		vals = append(vals, v)
	}
	return vals, nil
}

// queryJSONRaw decodes, with opts, the JSON texts that QueryJSONRaw returns,
// once all of them have been collected.
func queryJSONRaw(p *Path, data []byte, opts ...jsontext.Options) ([]*Value, error) {
	raws, err := p.Raw(FromJSON(data, opts...)).Collect()
	if err != nil {
		return nil, err
	}
	return collectRaw(func(yield func(jsontext.Value, error) bool) {
		for _, raw := range raws {
			if !yield(raw, nil) {
				return
			}
		}
	}, opts...)
}

// TestStreamCompliance checks that streaming produces exactly the same
// nodelist (values, order and paths) as in-memory evaluation for every valid
// query of the compliance test suite.
func TestStreamCompliance(t *testing.T) {
	data, err := os.ReadFile("testdata/cts/cts.json")
	if err != nil {
		t.Fatalf("read compliance test suite: %v", err)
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
			want := mustNodes(p.Nodes(FromValue(doc)).Collect())
			got, err := collect(t, p.Nodes(FromReader(bytes.NewReader(tc.Document))).All())
			if err != nil {
				t.Fatalf("Stream(%q): %v", tc.Selector, err)
			}
			if !Array(nodeValues(got)...).Equal(Array(nodeValues(want)...)) || !slices.Equal(nodePaths(got), nodePaths(want)) {
				t.Errorf("Stream(%q)\n got: %v %q\nwant: %v %q", tc.Selector,
					Array(nodeValues(got)...), nodePaths(got), Array(nodeValues(want)...), nodePaths(want))
			}
			raw, err := collectRaw(p.Raw(FromReader(bytes.NewReader(tc.Document))).All())
			if err != nil || !Array(raw...).Equal(Array(nodeValues(want)...)) {
				t.Errorf("StreamRaw(%q)\n got: %v, %v\nwant: %v", tc.Selector, Array(raw...), err, Array(nodeValues(want)...))
			}
			raw, err = queryJSONRaw(p, tc.Document)
			if err != nil || !Array(raw...).Equal(Array(nodeValues(want)...)) {
				t.Errorf("QueryJSONRaw(%q)\n got: %v, %v\nwant: %v", tc.Selector, Array(raw...), err, Array(nodeValues(want)...))
			}
		})
	}
}

func TestStreamedSegments(t *testing.T) {
	tests := []struct {
		query           string
		streamed, total int
	}{
		{`$`, 0, 0},
		{`$.a.b[0][1:5:2].*`, 5, 5},
		{`$.items[?@.price > 10].name`, 3, 3},
		// Negative indexes and bounds are resolved against the array length
		// with a window, so the segment is still streamed.
		{`$.a[-1].b`, 3, 3},
		{`$.a[-3:-1]`, 2, 2},
		{`$.a[:-1]`, 2, 2},
		{`$.a[::-1]`, 1, 2},
		// Segments with several selectors are streamed when all of them are
		// names or indexes.
		{`$.a[0,1]`, 2, 2},
		{`$['b','a'].c`, 2, 2},
		{`$[0,'a',-1]`, 1, 1},
		{`$.a[0,1:2]`, 1, 2},
		{`$.a[0,'x'][0]`, 3, 3},
		{`$.a[*,'x']`, 1, 2},
		{`$.a[?@.b,0]`, 1, 2},
		// The ordinary child prefix ends before a descendant, even when
		// the reader has a token executor for the remaining segments.
		{`$.a..b`, 1, 2},
		{`$.a[?@.x == $.y]`, 0, 2},
		{`$.a.b[?@.x == $.y]`, 0, 3},
		{`$..a[?@.x == $.y]`, 0, 2},
	}
	for _, tt := range tests {
		s, n := MustParse(tt.query).streamedSegments()
		if s != tt.streamed || n != tt.total {
			t.Errorf("%s: streamedSegments() = %d, %d; want %d, %d", tt.query, s, n, tt.streamed, tt.total)
		}
	}
}

func TestStreamErrors(t *testing.T) {
	p := MustParse(`$.a`)

	nodes, err := collect(t, p.Nodes(FromReader(strings.NewReader(`{"a":1,"b":}`))).All())
	if err == nil || len(nodes) != 1 || nodes[0].Value.text() != "1" {
		t.Errorf("syntax error after match: nodes=%v err=%v", nodeValues(nodes), err)
	}
	if _, err := collect(t, p.Nodes(FromReader(strings.NewReader(`{"a":1} {}`))).All()); err == nil {
		t.Error("trailing data: want error")
	}
	if _, err := collect(t, p.Nodes(FromReader(strings.NewReader(``))).All()); err == nil {
		t.Error("empty input: want error")
	}
	if _, err := collect(t, p.Nodes(FromReader(strings.NewReader(`{"a":1,"a":2}`))).All()); err == nil {
		t.Error("duplicate names: want error")
	}
	nodes, err = collect(t, p.Nodes(FromReader(strings.NewReader(`{"a":1,"a":2}`), jsontext.AllowDuplicateNames(true))).All())
	if err != nil || len(nodes) != 1 || nodes[0].Value.text() != "1" {
		t.Errorf("duplicate names allowed: nodes=%v err=%v", nodeValues(nodes), err)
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
		for n, err := range p.Nodes(FromDecoder(dec)).All() {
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
		for n, err := range p.Nodes(FromDecoder(dec)).All() {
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
		for _, err := range p.Nodes(FromReader(bytes.NewReader(data))).All() {
			if err != nil {
				t.Fatal(err)
			}
		}
	})
	parseAllocs := testing.AllocsPerRun(5, func() {
		root, err := ParseJSON(data)
		if err != nil {
			t.Fatal(err)
		}
		p.Nodes(FromValue(root)).Collect()
	})
	if streamAllocs > 100 || streamAllocs*50 > parseAllocs {
		t.Errorf("Stream allocs = %v, ParseJSON and Query allocs = %v", streamAllocs, parseAllocs)
	}
	queryAllocs := testing.AllocsPerRun(5, func() {
		if _, err := p.Nodes(FromJSON(data)).Collect(); err != nil {
			t.Fatal(err)
		}
	})
	if queryAllocs > 100 || queryAllocs*50 > parseAllocs {
		t.Errorf("QueryJSON allocs = %v, ParseJSON and Query allocs = %v", queryAllocs, parseAllocs)
	}
}

// TestQueryJSONStrategies checks which queries QueryJSON streams, and that
// both strategies report the same errors, wrapped, and return no partial
// result.
func TestQueryJSONStrategies(t *testing.T) {
	for _, tt := range []struct {
		query    string
		streamed bool
	}{
		{`$.a`, true},
		{`$.a..b`, true},
		{`$`, false},
		{`$..a`, false},
		{`$.a[?@.x == $.y]`, false},
	} {
		s, _ := MustParse(tt.query).streamedSegments()
		if got := s > 0; got != tt.streamed {
			t.Errorf("%s: streamed = %v, want %v", tt.query, got, tt.streamed)
		}
		p := MustParse(tt.query)
		for _, bad := range []struct {
			doc  string
			want error
		}{
			{`{"a":1} {}`, ErrTrailingData},
			{``, io.ErrUnexpectedEOF},
			{`  `, io.ErrUnexpectedEOF},
			{`{"a":1,"b":{"c":1,"c":2}}`, jsontext.ErrDuplicateName},
		} {
			nodes, err := p.Nodes(FromJSON([]byte(bad.doc))).Collect()
			if nodes != nil || !errors.Is(err, bad.want) || !strings.HasPrefix(err.Error(), "jsonpath: invalid JSON document: ") {
				t.Errorf("%s on %q: nodes = %v, err = %v; want no nodes and %v", tt.query, bad.doc, nodeValues(nodes), err, bad.want)
			}
		}
		if nodes, err := p.Nodes(FromJSON([]byte(`{"a":1,"b":}`))).Collect(); nodes != nil || err == nil {
			t.Errorf("%s: syntax error after match: nodes = %v, err = %v", tt.query, nodeValues(nodes), err)
		}
	}
}

// TestQueryJSONDoesNotModifyInput checks that data, which jsontext decodes in
// place, is left as it was and that the results do not alias it.
func TestQueryJSONDoesNotModifyInput(t *testing.T) {
	const doc = `{"a":[{"b":"x"},{"b":"y"}],"c":"z"}`
	data := []byte(doc)
	nodes, err := MustParse(`$.a[*].b`).Nodes(FromJSON(data)).Collect()
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != doc {
		t.Errorf("data = %s", data)
	}
	clear(data)
	if got := Array(nodeValues(nodes)...).String(); got != `["x","y"]` {
		t.Errorf("results after clearing data = %s", got)
	}
}

// TestQueryJSONRawWindow checks the raw window of a buffered stream, whose
// elements are taken from data by offset instead of being copied: the results
// match Query, also with whitespace around the elements and once the window
// has wrapped, data is left as it was and the results do not alias it.
func TestQueryJSONRawWindow(t *testing.T) {
	const doc = `{"a":[ 0 , "s\"\u00e9" ,` + "\n\t" + `{"b":[1,{"c":"x"}]} , [ 2 , 3 ] , null , "end" ]}`
	root, err := ParseJSON([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`$.a[-1]`,
		`$.a[-3]`,
		`$.a[-6]`,
		`$.a[-4].b[-1].c`,
		`$.a[-2:]`,
		`$.a[-5:-1]`,
		`$.a[-4,-2,0]`,
	} {
		p := MustParse(query)
		data := []byte(doc)
		nodes, err := p.Nodes(FromJSON(data)).Collect()
		if err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		if string(data) != doc {
			t.Errorf("%s: data = %s", query, data)
		}
		clear(data)
		want := mustNodes(p.Nodes(FromValue(root)).Collect())
		if got, w := Array(nodeValues(nodes)...).String(), Array(nodeValues(want)...).String(); got != w {
			t.Errorf("%s: values = %s, want %s", query, got, w)
		}
		if got, w := fmt.Sprint(nodePaths(nodes)), fmt.Sprint(nodePaths(want)); got != w {
			t.Errorf("%s: paths = %s, want %s", query, got, w)
		}
	}
}

// TestStreamRaw checks the text that the raw entry points yield: the exact
// input text of a value that the stream reaches as a result, whatever kept it
// (a window, selector order or a filter of the last segment), and the compact
// encoding of a value that was decoded on the way. QueryJSONRaw takes the
// exact text out of data without copying it.
func TestStreamRaw(t *testing.T) {
	const doc = `{"a": [ {"s": "\u00e9", "n": 1.50E1, "t": [ 1 ] } , 2 , "x\/y" ],
	  "o": {"k" : "v" , "j": 3} }`
	const obj = `{"s": "\u00e9", "n": 1.50E1, "t": [ 1 ] }`
	for _, tt := range []struct {
		query string
		want  []string
	}{
		{`$`, []string{doc}},
		{`$.a[0]`, []string{obj}},
		{`$.a[*]`, []string{obj, `2`, `"x\/y"`}},
		{`$.o.*`, []string{`"v"`, `3`}},
		{`$.a[1:]`, []string{`2`, `"x\/y"`}},
		{`$.a[?@.n > 10]`, []string{obj}},   // the filter observes n only
		{`$.a[?@ == 2]`, []string{`2`}},     // the filter observes the candidate
		{`$.o[?@ == 'v']`, []string{`"v"`}}, // object filter
		{`$.a[-1]`, []string{`"x\/y"`}},
		{`$.a[-1,0]`, []string{`"x\/y"`, obj}}, // 0 is kept while the window moves on
		{`$.a[-2:]`, []string{`2`, `"x\/y"`}},
		{`$.a[:-1]`, []string{obj, `2`}},
		{`$.a[::2]`, []string{obj, `"x\/y"`}},
		{`$.a[:-1:2]`, []string{obj}},
		{`$.a[2,1]`, []string{`"x\/y"`, `2`}},  // 1 is kept for its turn
		{`$.o['j','k']`, []string{`3`, `"v"`}}, // k is kept for its turn
		{`$..n`, []string{`1.50E1`}},
		{`$..s`, []string{`"\u00e9"`}},
		// Values decoded on the way are yielded as their compact encoding.
		{`$['o','a'][0]`, []string{`{"s":"é","n":1.50E1,"t":[1]}`}},
		{`$.a[-3].t`, []string{`[1]`}},
	} {
		p := MustParse(tt.query)
		var got []string
		for raw, err := range p.Raw(FromReader(iotest.OneByteReader(strings.NewReader(doc)))).All() {
			if err != nil {
				t.Fatalf("StreamRaw(%s): %v", tt.query, err)
			}
			got = append(got, string(raw))
		}
		if !slices.Equal(got, tt.want) {
			t.Errorf("StreamRaw(%s) = %q, want %q", tt.query, got, tt.want)
		}
		data := []byte(doc)
		vals, err := p.Raw(FromJSON(data)).Collect()
		if err != nil {
			t.Fatalf("QueryJSONRaw(%s): %v", tt.query, err)
		}
		got = got[:0]
		for _, v := range vals {
			got = append(got, string(v))
		}
		want := tt.want
		if tt.query == `$..s` {
			// The byte evaluator still decodes descendant matches.
			want = []string{`"é"`}
		}
		if !slices.Equal(got, want) {
			t.Errorf("QueryJSONRaw(%s) = %q, want %q", tt.query, got, want)
		}
	}

	data := []byte(doc)
	vals, err := MustParse(`$.a[-1,0]`).Raw(FromJSON(data)).Collect()
	if err != nil || len(vals) != 2 {
		t.Fatalf("QueryJSONRaw: %q, %v", vals, err)
	}
	for _, v := range vals {
		if off := bytes.Index(data, v); off < 0 || &data[off] != &v[0] || cap(v) != len(v) {
			t.Errorf("QueryJSONRaw: %q is not a subslice of data that ends at the value", v)
		}
	}
}

// TestRawValue checks that rawValue, which decodes validated text without a
// jsontext.Decoder for the filters of StreamRaw, decodes the same value as
// DecodeValue, also on the corners of the text it scans by hand: escapes,
// backslashes before a quote, whitespace, numbers, non-ASCII and invalid UTF-8,
// and duplicate names. rawObject with names must keep the members decodeObject
// keeps.
func TestRawValue(t *testing.T) {
	dup := jsontext.AllowDuplicateNames(true)
	bad := jsontext.AllowInvalidUTF8(true)
	for _, tt := range []struct {
		doc  string
		opts []jsontext.Options
	}{
		{`null`, nil},
		{`true`, nil},
		{`false`, nil},
		{`0`, nil},
		{`-0.0E-0`, nil},
		{`12345678901234567890`, nil},
		{`""`, nil},
		{`"x\\"`, nil},
		{`"\\\""`, nil},
		{`"a\"b\\\\\"c"`, nil},
		{`"\u00e9\ud83d\ude00\n"`, nil},
		{`"é😀"`, nil},
		{`[]`, nil},
		{`[ ]`, nil},
		{"[ 1 ,\n\t2 , [ ] , { } ]", nil},
		{`{}`, nil},
		{`{ "a" : 1 , "b" : [ "]" , "}" , "\"]" ] }`, nil},
		{`{"a\"b":1,"c\\":"x\\\"y","\u0061":2,"é":"ü","n":-1.5e+3,"o":{"a":{"a":[1]}}}`, nil},
		{`{"a":1,"b":2,"a":{"x":3}}`, []jsontext.Options{dup}},
		{"{\"\xff\":\"\xfe\",\"a\":\"\xff\"}", []jsontext.Options{bad}},
	} {
		want, err := DecodeValue(jsontext.NewDecoder(strings.NewReader(tt.doc), tt.opts...))
		if err != nil {
			t.Fatalf("%s: %v", tt.doc, err)
		}
		var s streamer
		got, end, err := s.vd.rawValue([]byte(tt.doc+" ,"), 0)
		if err != nil || end != len(tt.doc) || got.String() != want.String() {
			t.Errorf("rawValue(%s) = %s, %d, %v; want %s, %d", tt.doc, got, end, err, want, len(tt.doc))
		}
		if tt.doc[0] != '{' {
			continue
		}
		for _, names := range []map[string]struct{}{{}, {"a": {}}, {"a": {}, "n": {}, "é": {}, `a"b`: {}}} {
			dec := jsontext.NewDecoder(strings.NewReader(tt.doc), tt.opts...)
			want, err := s.vd.decodeObject(dec, names, false)
			if err != nil {
				t.Fatalf("%s: %v", tt.doc, err)
			}
			got, end, err := s.vd.rawObject([]byte(tt.doc), 0, names)
			if err != nil || end != len(tt.doc) || got.String() != want.String() {
				t.Errorf("rawObject(%s, %v) = %s, %d, %v; want %s", tt.doc, names, got, end, err, want)
			}
		}
	}

	// The same corners through the filters of the raw entry points.
	const doc = `[{"a\"b":1,"k":"x\\\"y"} , {"\u0061":2,"k":"z"},{"a":3,"é":true}]`
	root := mustParseJSON(t, []byte(doc))
	for _, query := range []string{
		`$[?@['a"b'] == 1]`,
		`$[?@.a == 2]`,
		`$[?@.k == 'x\\"y']`,
		`$[?@['é']]`,
		`$[?length(@) == 2]`,
		`$[?@.a == 3 && @['é'] == true]`,
	} {
		p := MustParse(query)
		want := mustResult(p.Values(FromValue(root)).Collect())
		if len(want) == 0 {
			t.Fatalf("%s selects nothing", query)
		}
		raw, err := collectRaw(p.Raw(FromReader(iotest.OneByteReader(strings.NewReader(doc)))).All())
		if err != nil || !Array(raw...).Equal(Array(want...)) {
			t.Errorf("StreamRaw(%s) = %v, %v; want %v", query, Array(raw...), err, Array(want...))
		}
		if raw, err = queryJSONRaw(p, []byte(doc)); err != nil || !Array(raw...).Equal(Array(want...)) {
			t.Errorf("QueryJSONRaw(%s) = %v, %v; want %v", query, Array(raw...), err, Array(want...))
		}
	}
}

// TestStreamFilterProjection checks that a filter candidate keeps exactly the
// members the query can observe, and that streaming still matches Query.
func TestStreamFilterProjection(t *testing.T) {
	names := func(selector string) map[string]struct{} {
		p := MustParse(selector)
		for _, seg := range p.plan.segments {
			if fp := seg.fp; fp != nil {
				if !fp.valid || fp.isTest {
					return nil
				}
				names := make(map[string]struct{})
				for i := fp.nodes[0].first; i != 0; i = fp.nodes[i].next {
					names[fp.nodes[i].name] = struct{}{}
				}
				return names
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
	// Deeper segments do not change the set of top-level members.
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
		want := mustNodes(p.Nodes(FromValue(mustParseJSON(t, []byte(doc)))).Collect())
		got, err := collect(t, p.Nodes(FromReader(strings.NewReader(doc))).All())
		if err != nil {
			t.Fatalf("Stream(%q): %v", selector, err)
		}
		if !Array(nodeValues(got)...).Equal(Array(nodeValues(want)...)) || !slices.Equal(nodePaths(got), nodePaths(want)) {
			t.Errorf("Stream(%q)\n got: %v %q\nwant: %v %q", selector,
				Array(nodeValues(got)...), nodePaths(got), Array(nodeValues(want)...), nodePaths(want))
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
		want := mustResult(p.Values(FromValue(mustParseJSON(t, []byte(doc)))).Collect())
		var got []*Value
		for v, err := range p.Values(FromReader(strings.NewReader(doc))).All() {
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
		for _, err := range p.Values(FromReader(strings.NewReader(doc))).All() {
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
		for v, err := range p.Values(FromDecoder(dec)).All() {
			if err != nil {
				t.Fatal(err)
			}
			names = append(names, v.text())
		}
	}
	if !slices.Equal(names, []string{"alice", "bob"}) {
		t.Errorf("names = %v, want [alice bob]", names)
	}

	p = MustParse(`$.a[*]`)
	dec = jsontext.NewDecoder(strings.NewReader(`{"a":[1,2],"tail":3} {"next":true}`))
	count := 0
	for v, err := range p.Values(FromDecoder(dec)).All() {
		if err != nil {
			t.Fatal(err)
		}
		if v.String() != "1" {
			t.Fatalf("first value = %v, want 1", v)
		}
		count++
		break
	}
	if count != 1 {
		t.Fatalf("yield count = %d, want 1", count)
	}
	if next, err := dec.ReadValue(); err != nil || string(next) != `{"next":true}` {
		t.Fatalf("second value = %s, %v", next, err)
	}
}

func TestStreamDecoderStopOnError(t *testing.T) {
	p := MustParse(`$.a[*]`)
	readerErr := errors.New("injected reader failure")
	for _, stream := range []struct {
		name string
		run  func(*jsontext.Decoder) iter.Seq2[string, error]
	}{
		{"nodes", func(dec *jsontext.Decoder) iter.Seq2[string, error] {
			return func(yield func(string, error) bool) {
				for n, err := range p.Nodes(FromDecoder(dec)).All() {
					if !yield(n.Value.String(), err) {
						return
					}
				}
			}
		}},
		{"values", func(dec *jsontext.Decoder) iter.Seq2[string, error] {
			return func(yield func(string, error) bool) {
				for v, err := range p.Values(FromDecoder(dec)).All() {
					if !yield(v.String(), err) {
						return
					}
				}
			}
		}},
		{"raw", func(dec *jsontext.Decoder) iter.Seq2[string, error] {
			return func(yield func(string, error) bool) {
				for raw, err := range p.Raw(FromDecoder(dec)).All() {
					if !yield(string(raw), err) {
						return
					}
				}
			}
		}},
	} {
		for _, tt := range []struct {
			name, input string
			err         error
		}{
			{"truncated", `{"a":[1,{"b":2`, nil},
			{"malformed", `{"a":[1,{"b":}]}`, nil},
			{"reader", `{"a":[1,{"b":`, readerErr},
		} {
			for _, stop := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stop=%t", stream.name, tt.name, stop), func(t *testing.T) {
					var input io.Reader = iotest.OneByteReader(strings.NewReader(tt.input))
					if tt.err != nil {
						input = io.MultiReader(input, iotest.ErrReader(tt.err))
					}
					r := &countingReader{r: input}
					dec := jsontext.NewDecoder(r)
					count, readBeforeStop := 0, 0
					var last error
					for value, err := range stream.run(dec) {
						if err != nil {
							last = err
							break
						}
						if value != "1" {
							t.Fatalf("value = %s, want 1", value)
						}
						count++
						if stop {
							readBeforeStop = r.n
							break
						}
					}
					if count != 1 {
						t.Fatalf("yield count = %d, want 1", count)
					}
					if stop {
						if r.n <= readBeforeStop {
							t.Error("early stop did not attempt to consume the remainder")
						}
					} else if last == nil || tt.err != nil && !errors.Is(last, tt.err) {
						t.Errorf("error = %v, want a syntax error or %v", last, tt.err)
					}
				})
			}
		}
	}
}

// TestStreamValuesAllocs checks that tracking the locations of the nodes does
// not cost an allocation per node: they are allocated by chunk (see locArena),
// so the difference between the two entry points stays small however many nodes
// the query selects.
func TestStreamValuesAllocs(t *testing.T) {
	data := largeDocument(2000)
	p := MustParse(`$.items[*].price`)
	nodeAllocs := testing.AllocsPerRun(5, func() {
		for range p.Nodes(FromReader(bytes.NewReader(data))).All() {
		}
	})
	valueAllocs := testing.AllocsPerRun(5, func() {
		for range p.Values(FromReader(bytes.NewReader(data))).All() {
		}
	})
	// Selecting 2000 items and their prices allocates 4000 locations. Allowing
	// one allocation per 100 of them fails a per-node allocation, which would
	// add 4000, while leaving room for the arena to tune its chunks.
	if extra := nodeAllocs - valueAllocs; extra > 40 {
		t.Errorf("Stream allocs = %v, StreamValues allocs = %v: want a few chunk allocations, not one per node",
			nodeAllocs, valueAllocs)
	}
}

func TestStreamNameAllocs(t *testing.T) {
	const count = 2000
	names := MustParse(`$[*]['id','price']`)
	wildcard := MustParse(`$[*][*]`)
	want := []*Value{Int(1), Int(99)}
	wantRaw := [][]byte{[]byte("1"), []byte("99")}
	for _, tt := range []struct {
		name, item    string
		unquoteAllocs int
	}{
		{"Plain", `{"id":1,"price":99}`, 0},
		{"Escaped", `{"\u0069d":1,"pr\u0069ce":99}`, 1},
	} {
		data := []byte("[" + strings.Repeat(tt.item+",", count-1) + tt.item + "]")
		for _, input := range []struct {
			name string
			make func() Source
		}{
			{"JSON", func() Source { return FromJSON(data) }},
			{"Reader", func() Source { return FromReader(bytes.NewReader(data)) }},
			{"Decoder", func() Source { return FromDecoder(jsontext.NewDecoder(bytes.NewReader(data))) }},
		} {
			for _, output := range []string{"Values", "Raw"} {
				t.Run(tt.name+"/"+input.name+"/"+output, func(t *testing.T) {
					allocs := func(p *Path) float64 {
						return testing.AllocsPerRun(5, func() {
							n := 0
							if output == "Values" {
								for v, err := range p.Values(input.make()).All() {
									if err != nil {
										t.Fatal(err)
									}
									if !v.Equal(want[n%len(want)]) {
										t.Fatalf("value %d = %v, want %v", n, v, want[n%len(want)])
									}
									n++
								}
							} else {
								for raw, err := range p.Raw(input.make()).All() {
									if err != nil {
										t.Fatal(err)
									}
									if !bytes.Equal(raw, wantRaw[n%len(wantRaw)]) {
										t.Fatalf("raw value %d = %s, want %s", n, raw, wantRaw[n%len(wantRaw)])
									}
									n++
								}
							}
							if n != count*len(want) {
								t.Fatalf("got %d results, want %d", n, count*len(want))
							}
						})
					}
					legacy := *wildcard
					legacy.plan.disableByte()
					reference, selected := allocs(&legacy), allocs(names)
					// Escaped tokens allocate once while decoding their names, but
					// matched names need no additional decoding or copying.
					limit := reference + 10 + float64(tt.unquoteAllocs*count*len(want))
					if selected > limit {
						t.Errorf("name selectors: %v allocs, wildcard: %v; want at most %v without matched-name copies", selected, reference, limit)
					}
				})
			}
		}
	}
}

func TestStreamTailMissAllocs(t *testing.T) {
	const count = 2000
	const item = `{"a":{"b":{"c":{"d":{}}}}}`
	data := []byte("[" + strings.Repeat(item+",", count-1) + item + "]")
	allocs := func(query string) float64 {
		p := MustParse(query)
		return testing.AllocsPerRun(5, func() {
			for _, err := range p.Nodes(FromJSON(data)).All() {
				if err != nil {
					t.Fatal(err)
				}
				t.Fatal("missing tail yielded a node")
			}
		})
	}
	early, late := allocs(`$[*].missing.a.b.c.d`), allocs(`$[*].a.b.c.d.missing`)
	if late > early+4 {
		t.Errorf("late miss: %v allocs, early miss: %v; want no locations for an unmatched tail", late, early)
	}
}

// TestStreamSelectors checks the segments that select children by several
// names or indexes, or by a negative index or bound, against in-memory
// evaluation. All of these segments are streamed, so streamedSegments covers
// the whole query, but the segments after a value they keep run on it in memory.
func TestStreamSelectors(t *testing.T) {
	const doc = `{
	  "a": [0,1,2,3,4,5,6,7,8,9],
	  "o": {"x":{"v":1},"y":{"v":2},"z":{"v":3}},
	  "n": [{"v":10},{"v":11},{"v":12}]
	}`
	selectors := []string{
		`$.a[0,2,4]`,
		`$.a[4,2,0]`,
		`$.a[1,1]`,
		`$.a[-1]`,
		`$.a[-11]`,
		`$.a[-3:-1]`,
		`$.a[-30:3]`,
		`$.a[-30:-28]`,
		`$.a[-30:]`,
		`$.a[-3:]`,
		`$.a[:-2]`,
		`$.a[:-30]`,
		`$.a[:-1:3]`,
		`$.a[-5::2]`,
		`$.a[-5:-1:2]`,
		`$.a[1:-1]`,
		`$.a[1:8:3]`,
		`$.a[::2]`,
		`$.a[0,2,-1]`,
		`$.a[-1,0]`,
		`$.a[0,-1]`,
		`$.n[-1,0].v`,
		`$.o['z','x']`,
		`$.o['x','z']`,
		`$.o['x','x']`,
		`$.o['z']`,
		`$.n[0,2].v`,
		`$.n[2,0].v`,
		`$.n[-1].v`,
		`$.n[-2:].v`,
		`$['o','n']['x','y']`,
		`$.a[0]['nope']`,
	}
	for _, selector := range selectors {
		p := MustParse(selector)
		if streamed, total := p.streamedSegments(); streamed != total {
			t.Errorf("%q: streamedSegments() = %d, %d; want the whole query streamed", selector, streamed, total)
		}
		want := mustNodes(p.Nodes(FromValue(mustParseJSON(t, []byte(doc)))).Collect())
		got, err := collect(t, p.Nodes(FromReader(strings.NewReader(doc))).All())
		if err != nil {
			t.Fatalf("Stream(%q): %v", selector, err)
		}
		if !Array(nodeValues(got)...).Equal(Array(nodeValues(want)...)) || !slices.Equal(nodePaths(got), nodePaths(want)) {
			t.Errorf("Stream(%q)\n got: %v %q\nwant: %v %q", selector,
				Array(nodeValues(got)...), nodePaths(got), Array(nodeValues(want)...), nodePaths(want))
		}
		var vals []*Value
		for v, err := range p.Values(FromReader(strings.NewReader(doc))).All() {
			if err != nil {
				t.Fatalf("StreamValues(%q): %v", selector, err)
			}
			vals = append(vals, v)
		}
		if !Array(vals...).Equal(Array(nodeValues(want)...)) {
			t.Errorf("StreamValues(%q)\n got: %v\nwant: %v", selector, Array(vals...), Array(nodeValues(want)...))
		}
		// One byte at a time, so that the decoder refills its buffer within
		// the values that the raw text of the results is read from.
		raw, err := collectRaw(p.Raw(FromReader(iotest.OneByteReader(strings.NewReader(doc)))).All())
		if err != nil || !Array(raw...).Equal(Array(nodeValues(want)...)) {
			t.Errorf("StreamRaw(%q)\n got: %v, %v\nwant: %v", selector, Array(raw...), err, Array(nodeValues(want)...))
		}
		raw, err = queryJSONRaw(p, []byte(doc))
		if err != nil || !Array(raw...).Equal(Array(nodeValues(want)...)) {
			t.Errorf("QueryJSONRaw(%q)\n got: %v, %v\nwant: %v", selector, Array(raw...), err, Array(nodeValues(want)...))
		}
	}
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// TestStreamSelectorsIncremental checks that a selector which is already in
// document order emits its results before the rest of the document is read,
// so that stopping the iteration early also stops reading.
func TestStreamSelectorsIncremental(t *testing.T) {
	doc := `{"a":[{"v":1},{"v":2}],"pad":"` + strings.Repeat("x", 1<<20) + `"}`
	for _, selector := range []string{`$.a[0,1].v`, `$.a[:-1].v`, `$.a[-1:].v`, `$['a'][0].v`} {
		p := MustParse(selector)
		r := &countingReader{r: strings.NewReader(doc)}
		var first *Value
		for n, err := range p.Nodes(FromReader(r)).All() {
			if err != nil {
				t.Fatalf("Stream(%q): %v", selector, err)
			}
			first = n.Value
			break
		}
		if first == nil {
			t.Fatalf("Stream(%q): no result", selector)
		}
		if r.n > 1<<16 {
			t.Errorf("Stream(%q) read %d bytes before the first result, want far less", selector, r.n)
		}
	}
}

func TestStreamRawWindow(t *testing.T) {
	for _, tt := range []struct {
		name, doc string
		count     int64
		want      []string
	}{
		{"Empty", `[]`, 0, nil},
		{"Short", `[["only"]]`, 1, []string{`["only"]`}},
		{"Wrapped", `[{"v":0},["one"],{"v":2},["three"]]`, 4, []string{`{"v":2}`, `["three"]`}},
		{"RawNumber", `[0,1e400,null]`, 3, []string{`1e400`, `null`}},
	} {
		for _, buffered := range []bool{false, true} {
			for _, nested := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/buffered=%t/nested=%t", tt.name, buffered, nested), func(t *testing.T) {
					data := []byte(tt.doc + ` {"next":true}`)
					if nested {
						data = []byte("[" + tt.doc + `,{"next":true}]`)
					}
					dec := newBufferedDecoder(data, nil)
					if !buffered {
						dec = jsontext.NewDecoder(iotest.OneByteReader(bytes.NewReader(data)))
					}
					depth := 0
					if nested {
						if _, err := dec.ReadToken(); err != nil {
							t.Fatal(err)
						}
						depth = 1
					}
					s := streamer{dec: dec, buffered: buffered}
					if buffered {
						s.input = data
					}
					var b streamBuf
					b.reset(0, 2)
					count, ok := s.readWindow(&b)
					if !ok || s.err != nil || count != tt.count || dec.StackDepth() != depth {
						t.Fatalf("readWindow: count=%d, depth=%d, ok=%t, error=%v", count, dec.StackDepth(), ok, s.err)
					}
					for i, want := range tt.want {
						at := count - int64(len(tt.want)) + int64(i)
						if got := b.rawAt(at); string(got) != want {
							t.Fatalf("element %d = %s, want %s", at, got, want)
						}
					}
					if next, err := dec.ReadValue(); err != nil || string(next) != `{"next":true}` {
						t.Fatalf("next value = %s, %v", next, err)
					}
				})
			}
		}
	}
	for _, doc := range []string{`[0,]`, `[0,1`} {
		s := streamer{dec: newBufferedDecoder([]byte(doc), nil)}
		var b streamBuf
		b.reset(0, 2)
		if _, ok := s.readWindow(&b); ok || s.err == nil {
			t.Errorf("readWindow(%s) did not report invalid input", doc)
		}
	}
}

// TestStreamWindowAllocs checks that the window of a negative index or slice
// start keeps raw text instead of decoding the elements it does not select:
// the allocations must not grow with the length of the array. A negative end
// decodes only the elements on its step.
func TestStreamWindowAllocs(t *testing.T) {
	allocs := func(selector string, n int) float64 {
		data := largeDocument(n)
		p := MustParse(selector)
		return testing.AllocsPerRun(5, func() {
			for _, err := range p.Nodes(FromReader(bytes.NewReader(data))).All() {
				if err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	for _, selector := range []string{`$.items[-1]`, `$.items[-1].id`, `$.items[-3:]`, `$.items[-1,0].id`, `$.items[-2:-1]`} {
		small, large := allocs(selector, 200), allocs(selector, 20000)
		if large > small+20 {
			t.Errorf("%s: %v allocs for 200 elements, %v for 20000; want about the same", selector, small, large)
		}
	}
	if stepped, all := allocs(`$.items[:-1:1000]`, 20000), allocs(`$.items[:-1]`, 20000); stepped*50 > all {
		t.Errorf("$.items[:-1:1000]: %v allocs, $.items[:-1]: %v; want the elements off the step skipped", stepped, all)
	}
}

// TestStreamDirect checks the evaluation of a wildcard followed by singular
// segments on the text of each child (see pathPlan.keptTail) against
// evaluation in memory, for nodes, values and raw text.
func TestStreamDirect(t *testing.T) {
	docs := []string{
		`{"a":{"b":{"c":1,"d":[1,2,{"e":"x"}]},"x":null},"b":[1,{"b":2}],"c":{"b":{"c":"y\"z"},"x":{"c":3}},"d":7,"e":{"b":[]}}`,
		" [ { \"a\" : [ 1 , { \"b\" : [ true , \"s\\u00e9\" ] } ] } , [ 5 , [ 6 ] ] , { \"a\" : 3 } , 4 , \"a\" , { } , [ ] ] ",
		`[{"a":{"b":{"c":1}}},{"a":{"b":[0]}},{"a":[{"b":2}]},{"a":{}},{"x":{"b":{"c":2}}}]`,
		`[[[1,2],[3]],[[4]],[],[[]],{"0":[1]}]`,
	}
	queries := []string{
		`$[*].a`, `$[*].b`, `$[*][0]`, `$[*][1]`, `$[*].a.b`, `$[*].a.b.c`, `$[*].a[1].b`, `$[*][0][0]`,
		`$[*][1][0]`, `$[*].a.b[0]`, `$[*].a.b..c`, `$[*].a[*]`, `$.a[*].b`, `$.a[*].b.c`, `$.a[*].b.d[2].e`,
		`$[*][*].b`, `$[*][*][0]`, `$.c[*].c`, `$[*]['b'][0]`, `$[*]['a']['b']['c']`, `$[*][1000]`, `$[*].a.*`,
		`$[0:3].a`, `$[1:].a.b`, `$[-2:].a`, `$[:-1][0]`, `$[0,2].a.b`, `$['a','b'].b`, `$['b','a'][1].b`,
		`$[-1].a`, `$[-1][0]`, `$[0,-1].a`, `$.a['b','x'].c`, `$['a','c'].b.c`, `$.a[?@.c].d`, `$[?@.a][0]`,
		`$.a.b.c`, `$.a.b.d[2].e`, `$[0].a.b`, `$[1][0]`,
	}
	for _, doc := range docs {
		v, err := ParseJSON([]byte(doc))
		if err != nil {
			t.Fatalf("document %s: %v", doc, err)
		}
		for _, query := range queries {
			p := MustParse(query)
			want := mustNodes(p.Nodes(FromValue(v)).Collect())
			got, err := p.Nodes(FromJSON([]byte(doc))).Collect()
			if err != nil || !Array(nodeValues(got)...).Equal(Array(nodeValues(want)...)) || !slices.Equal(nodePaths(got), nodePaths(want)) {
				t.Errorf("Nodes(%s) on %s\n got: %v %q, %v\nwant: %v %q", query, doc,
					Array(nodeValues(got)...), nodePaths(got), err, Array(nodeValues(want)...), nodePaths(want))
			}
			vals, err := p.Values(FromJSON([]byte(doc))).Collect()
			if err != nil || !Array(vals...).Equal(Array(nodeValues(want)...)) {
				t.Errorf("Values(%s) on %s = %v, %v; want %v", query, doc, Array(vals...), err, Array(nodeValues(want)...))
			}
			raws, err := queryJSONRaw(p, []byte(doc))
			if err != nil || !Array(raws...).Equal(Array(nodeValues(want)...)) {
				t.Errorf("Raw(%s) on %s = %v, %v; want %v", query, doc, Array(raws...), err, Array(nodeValues(want)...))
			}
		}
	}
}

func TestBufferedStopValidation(t *testing.T) {
	for _, doc := range []string{
		`{"a":[{"v":1},{"v":2}],"b":{"c":[3,4]}}`,
		`{"a":[{"v":1},{"v":1e10000}],"b":0}`,
		`{"a":[{"v":1},{"v":2,"v":3}],"b":0}`,
		"{\"a\":[{\"v\":1},{\"v\":\"\xff\"}]}",
		`{"a":[{"v":1},{"v":2}]`,
	} {
		run := func(buffered bool) (*jsontext.Decoder, error) {
			dec := newBufferedDecoder([]byte(doc+" 99"), nil)
			for range 3 {
				if _, err := dec.ReadToken(); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := dec.ReadValue(); err != nil {
				t.Fatal(err)
			}
			return dec, skipToDepth(dec, 0, buffered)
		}
		legacy, wantErr := run(false)
		fast, gotErr := run(true)
		if (wantErr == nil) != (gotErr == nil) {
			t.Fatalf("%s: token error=%v, byte error=%v", doc, wantErr, gotErr)
		}
		if gotErr != nil {
			var want, got *jsontext.SyntacticError
			if errors.As(wantErr, &want) != errors.As(gotErr, &got) {
				t.Fatalf("error types differ: %v, %v", wantErr, gotErr)
			}
			if want != nil && (want.ByteOffset != got.ByteOffset || want.JSONPointer != got.JSONPointer) {
				t.Fatalf("error locations differ: %v, %v", wantErr, gotErr)
			}
			if errors.Is(wantErr, jsontext.ErrDuplicateName) != errors.Is(gotErr, jsontext.ErrDuplicateName) {
				t.Fatalf("duplicate errors differ: %v, %v", wantErr, gotErr)
			}
			continue
		}
		if legacy.InputOffset() != fast.InputOffset() {
			t.Fatalf("offsets differ: %d, %d", legacy.InputOffset(), fast.InputOffset())
		}
		if next, err := fast.ReadValue(); err != nil || string(next) != "99" {
			t.Fatalf("next value=%s, error=%v", next, err)
		}
	}
}

func TestStreamIndexedSelectors(t *testing.T) {
	var elems []*Value
	var members []Member
	for i := range 12 {
		v := Object(Member{"v", Int(int64(i))})
		elems = append(elems, v)
		members = append(members, Member{fmt.Sprintf("k%d", i), v})
	}
	members = append(members, Member{"k1", Object(Member{"v", Int(999)})})
	for _, root := range []*Value{Array(elems...), Object(members...)} {
		data := root.AppendJSON(nil)
		for _, n := range []int{8, 16, 17, 64} {
			names, indexes, mixed := []string{`'missing'`}, []string{"99"}, []string{`'missing'`, "99"}
			for i := range n {
				name := fmt.Sprintf("'k%d'", (n-i)%12)
				index := fmt.Sprint((n - i) % 12)
				if i%3 == 0 {
					index = "-1"
				}
				names = append(names, name)
				indexes = append(indexes, index)
				mixed = append(mixed, name, index)
			}
			for _, keys := range [][]string{names, indexes, mixed} {
				p := MustParse("$[" + strings.Join(keys, ",") + "].v")
				fallback := *p
				fallback.plan.segments = slices.Clone(p.plan.segments)
				for i := range fallback.plan.segments {
					fallback.plan.segments[i].names.index = nil
					fallback.plan.segments[i].indexes.index = nil
				}
				for _, input := range []string{"JSON", "Reader", "Decoder"} {
					source := func() Source {
						switch input {
						case "Reader":
							return FromReader(iotest.OneByteReader(bytes.NewReader(data)), jsontext.AllowDuplicateNames(true))
						case "Decoder":
							return FromDecoder(jsontext.NewDecoder(bytes.NewReader(data), jsontext.AllowDuplicateNames(true)))
						default:
							return FromJSON(data, jsontext.AllowDuplicateNames(true))
						}
					}
					want, err := fallback.Nodes(source()).Collect()
					if err != nil {
						t.Fatal(err)
					}
					got, err := p.Nodes(source()).Collect()
					if err != nil || !Array(nodeValues(got)...).Equal(Array(nodeValues(want)...)) || !slices.Equal(nodePaths(got), nodePaths(want)) {
						t.Fatalf("%s: indexed nodes differ from linear nodes", input)
					}
					vals, err := p.Values(source()).Collect()
					if err != nil || !Array(vals...).Equal(Array(nodeValues(want)...)) {
						t.Fatalf("%s: indexed values differ from linear values", input)
					}
					wantRaw, err := fallback.Raw(source()).Collect()
					if err != nil {
						t.Fatal(err)
					}
					gotRaw, err := p.Raw(source()).Collect()
					if err != nil || !slices.EqualFunc(gotRaw, wantRaw, func(a, b jsontext.Value) bool { return bytes.Equal(a, b) }) {
						t.Fatalf("%s: indexed raw differs from linear raw", input)
					}
				}
			}
		}
	}
}

func TestStreamSimpleFilter(t *testing.T) {
	docs := []string{
		`[{"id":0,"v":0},{"id":1,"v":null},{"id":2},{"id":3,"v":"a"},{"id":4,"v":[1,2]},{"id":5,"v":{"a":2}},7,null]`,
		`{"a":{"id":0,"v":1},"b":{"id":1,"v":null},"c":{"id":2},"d":7}`,
		`[{"id":0,"v":1,"v":2},{"id":1,"v":null},{"id":2,"v":false}]`,
		"[{\"id\":0,\"v\":\"\xff\"},{\"id\":1,\"v\":\"a\"}]",
	}
	filters := []string{`@.v`, `!@.v`, `@.v == 0`, `@.v != null`, `@.v < 2`, `@.v <= null`, `0 > @.v`, `0 >= @.v`, `@.v == 'a'`, `@.v[0] == 1`, `@.v[-1] > 1`, `@.v.a == 2`, `@.missing == null`, `@.v == @.id`, `@.v || @.id`}
	opts := []jsontext.Options{jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true)}
	for _, doc := range docs {
		for _, filter := range filters {
			for _, tail := range []string{"", `.id`, `.v[0]`, `..id`} {
				query := `$[?` + filter + `]` + tail
				p := MustParse(query)
				fallback := *p
				fallback.plan.segments = slices.Clone(p.plan.segments)
				for i := range fallback.plan.segments {
					fallback.plan.segments[i].simple = nil
				}
				for _, reader := range []bool{false, true} {
					source := func() Source {
						if reader {
							return FromReader(iotest.OneByteReader(strings.NewReader(doc)), opts...)
						}
						return FromJSON([]byte(doc), opts...)
					}
					want, err := fallback.Nodes(source()).Collect()
					if err != nil {
						t.Fatal(err)
					}
					got, err := p.Nodes(source()).Collect()
					if err != nil || !Array(nodeValues(got)...).Equal(Array(nodeValues(want)...)) || !slices.Equal(nodePaths(got), nodePaths(want)) {
						t.Fatalf("Nodes(%s), Reader=%t: %v %q, %v; want %v %q", query, reader, Array(nodeValues(got)...), nodePaths(got), err, Array(nodeValues(want)...), nodePaths(want))
					}
					vals, err := p.Values(source()).Collect()
					if err != nil || !Array(vals...).Equal(Array(nodeValues(want)...)) {
						t.Fatalf("Values(%s), Reader=%t: %v, %v", query, reader, Array(vals...), err)
					}
					wantRaw, err := fallback.Raw(source()).Collect()
					if err != nil {
						t.Fatal(err)
					}
					gotRaw, err := p.Raw(source()).Collect()
					if err != nil || !slices.EqualFunc(gotRaw, wantRaw, func(a, b jsontext.Value) bool { return bytes.Equal(a, b) }) {
						t.Fatalf("Raw(%s), Reader=%t: %q, %v; want %q", query, reader, gotRaw, err, wantRaw)
					}
				}
			}
		}
	}
	for _, doc := range []string{`[{"v":1,"v":1e10000,"id":0}]`, `[1e10000]`, `[{"v":0,"id":1e10000}]`} {
		for _, query := range []string{`$[?@.v == 1]`, `$[?@.v == 1].id`} {
			for _, reader := range []bool{false, true} {
				src := FromJSON([]byte(doc), opts...)
				if reader {
					src = FromReader(strings.NewReader(doc), opts...)
				}
				_, err := MustParse(query).Values(src).Collect()
				if !errors.Is(err, ErrNumberOutOfRange) {
					t.Fatalf("%s on %s, Reader=%t: %v", query, doc, reader, err)
				}
			}
		}
	}
}

func TestStreamStandaloneLeaves(t *testing.T) {
	texts := []string{`0`, `-0`, `1.50E1`, `9007199254740993`, `"\u00e9\/\n"`, `""`}
	for _, n := range []int{1, 8, 9, 16, 17, 32, 33, 64, 65, 4097} {
		text, err := json.Marshal(strings.Repeat("x", n))
		if err != nil {
			t.Fatal(err)
		}
		texts = append(texts, string(text))
	}
	data := []byte("[" + strings.Join(texts, ",") + "]")
	want, err := ParseJSON(data)
	if err != nil {
		t.Fatal(err)
	}
	vals, err := MustParse(`$[*]`).Values(FromReader(iotest.OneByteReader(bytes.NewReader(data)))).Collect()
	if err != nil {
		t.Fatal(err)
	}
	clear(data)
	if !Array(vals...).Equal(want) {
		t.Fatalf("retained leaves = %v; want %v", Array(vals...), want)
	}
	for i, v := range vals {
		if !bytes.Equal(v.AppendJSON(nil), want.Elems()[i].AppendJSON(nil)) {
			t.Fatalf("leaf %d changed its encoding", i)
		}
	}
}

func TestStreamKeptTail(t *testing.T) {
	docs := []string{
		`[{"v":{"s":"\u00e9","a":[0,{"s":"x\/y"}]}},{"v":null},{"v":{"s":"last","a":[1,2]}}]`,
		`{"a":{"v":{"s":"\u00e9"}},"z":{"v":{"s":"last"}}}`,
		`[{"v":{"s":"first","s":"second"}},{"v":{"s":"last"}}]`,
		"[{\"v\":{\"s\":\"first\"}},{\"v\":{\"s\":\"\xff\"}}]",
	}
	opts := []jsontext.Options{jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true)}
	for _, doc := range docs {
		for _, head := range []string{`$[-1]`, `$[-4:]`, `$[:-1]`, `$[:-1:2]`, `$[2,0,2]`, `$[-1,0,-1]`, `$['z','a','z']`} {
			for _, tail := range []string{`.v.s`, `.v.a[1]`, `.v.missing`, `.v..s`} {
				query := head + tail
				p := MustParse(query)
				fallback := *p
				fallback.plan.tailStartPlusOne = 0
				src := FromJSON([]byte(doc), opts...)
				want, err := fallback.Nodes(src).Collect()
				if err != nil {
					t.Fatalf("fallback Nodes(%s): %v", query, err)
				}
				got, err := p.Nodes(src).Collect()
				if err != nil || !Array(nodeValues(got)...).Equal(Array(nodeValues(want)...)) || !slices.Equal(nodePaths(got), nodePaths(want)) {
					t.Fatalf("Nodes(%s): %v %q, %v; want %v %q", query, Array(nodeValues(got)...), nodePaths(got), err, Array(nodeValues(want)...), nodePaths(want))
				}
				vals, err := p.Values(src).Collect()
				if err != nil || !Array(vals...).Equal(Array(nodeValues(want)...)) {
					t.Fatalf("Values(%s): %v, %v", query, Array(vals...), err)
				}
				wantRaw, err := fallback.Raw(src).Collect()
				if err != nil {
					t.Fatalf("fallback Raw(%s): %v", query, err)
				}
				gotRaw, err := p.Raw(src).Collect()
				if err != nil || !slices.EqualFunc(gotRaw, wantRaw, func(a, b jsontext.Value) bool { return bytes.Equal(a, b) }) {
					t.Fatalf("Raw(%s): %q, %v; want %q", query, gotRaw, err, wantRaw)
				}
				if len(got) > 0 {
					var first Node
					for n, err := range p.Nodes(src).All() {
						if err != nil {
							t.Fatal(err)
						}
						first = n
						break
					}
					if !first.Value.Equal(got[0].Value) || first.NormalizedPath() != got[0].NormalizedPath() {
						t.Fatalf("All(%s) stopped at %v", query, first)
					}
				}
			}
		}
	}
}

// TestStreamDuplicateNames checks that, with duplicate names allowed, several
// name selectors select the first member with each name, like Value.Get.
func TestStreamDuplicateNames(t *testing.T) {
	const doc = `{"a":{"v":1},"b":2,"a":{"v":3},"c":[4],"b":5}`
	opts := jsontext.AllowDuplicateNames(true)
	v, err := DecodeValue(jsontext.NewDecoder(strings.NewReader(doc), opts))
	if err != nil {
		t.Fatal(err)
	}
	for _, selector := range []string{`$['b','a']`, `$['a','b']`, `$['a','a'].v`, `$['c','b','a']`, `$['b','x','b']`} {
		p := MustParse(selector)
		want := mustNodes(p.Nodes(FromValue(v)).Collect())
		got, err := collect(t, p.Nodes(FromReader(strings.NewReader(doc), opts)).All())
		if err != nil {
			t.Fatalf("Stream(%q): %v", selector, err)
		}
		if !Array(nodeValues(got)...).Equal(Array(nodeValues(want)...)) || !slices.Equal(nodePaths(got), nodePaths(want)) {
			t.Errorf("Stream(%q)\n got: %v %q\nwant: %v %q", selector,
				Array(nodeValues(got)...), nodePaths(got), Array(nodeValues(want)...), nodePaths(want))
		}
	}
}

// TestStreamWindowDuplicateNames checks that the elements kept as raw text in
// the window of a negative index or slice start are still checked for
// duplicate names: valueDecoder.decodeText relies on the decoder that read them for that.
func TestStreamWindowDuplicateNames(t *testing.T) {
	const doc = `[0,{"a":1,"a":2}]`
	for _, selector := range []string{`$[-1]`, `$[0,-1]`, `$[-1:]`} {
		_, err := collect(t, MustParse(selector).Nodes(FromReader(strings.NewReader(doc))).All())
		if !errors.Is(err, jsontext.ErrDuplicateName) {
			t.Errorf("Stream(%q) error = %v, want %v", selector, err, jsontext.ErrDuplicateName)
		}
		got, err := collect(t, MustParse(selector).Nodes(FromReader(strings.NewReader(doc), jsontext.AllowDuplicateNames(true))).All())
		if err != nil || len(got) == 0 {
			t.Errorf("Stream(%q) with duplicate names allowed: %v, %v", selector, nodeValues(got), err)
		}
	}
}

// TestStreamDecoderStopWhilePending stops the iteration while a segment still
// keeps values for later selectors or a window, and checks that the decoder
// is positioned after the value.
func TestStreamDecoderStopWhilePending(t *testing.T) {
	const doc = `{"a":{"x":[1,2]},"b":[{"v":1},{"v":2},{"v":3}],"c":3}`
	for _, tt := range []struct {
		selector string
		stopAt   int
	}{
		{`$['c','a','b']`, 1},
		{`$['c','a','b']`, 2},
		{`$['b','a'][0]`, 1},
		{`$.b[2,0,-1].v`, 1},
		{`$.b[2,0,-1].v`, 2},
		{`$.b[-2:].v`, 1},
		{`$.b[:-1].v`, 1},
	} {
		dec := jsontext.NewDecoder(strings.NewReader(doc + ` {"next":true}`))
		n := 0
		for _, err := range MustParse(tt.selector).Nodes(FromDecoder(dec)).All() {
			if err != nil {
				t.Fatalf("%s: %v", tt.selector, err)
			}
			if n++; n == tt.stopAt {
				break
			}
		}
		if n != tt.stopAt {
			t.Fatalf("%s: got %d results, want at least %d", tt.selector, n, tt.stopAt)
		}
		if next, err := dec.ReadValue(); err != nil || string(next) != `{"next":true}` {
			t.Errorf("%s, stopped after %d: next value = %s, %v", tt.selector, tt.stopAt, next, err)
		}
	}
}

// streamGen generates random documents and queries for
// TestStreamDifferential. The documents are small and use few names and
// indexes, so that the queries select something often.
type streamGen struct {
	r   *rand.Rand
	dup bool // generate objects with duplicate names
}

var streamGenNames = []string{"a", "b", "c", "d"}

func (g streamGen) doc(depth int) string {
	k := g.r.IntN(10)
	if depth >= 3 || depth >= 1 && g.r.IntN(2) == 0 {
		k = 6 + g.r.IntN(4)
	}
	if depth <= 0 && k >= 6 {
		k = g.r.IntN(6)
	}
	var b strings.Builder
	switch {
	case k == 0:
		return "null"
	case k == 1:
		return "true"
	case k <= 3:
		return fmt.Sprint(g.r.IntN(9))
	case k <= 5:
		return fmt.Sprintf("%q", string(rune('w'+g.r.IntN(3))))
	case k <= 7:
		b.WriteByte('[')
		for i := range g.r.IntN(8) {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(g.doc(depth - 1))
		}
		b.WriteByte(']')
		return b.String()
	}
	var names []string
	if g.dup {
		for range g.r.IntN(6) {
			names = append(names, streamGenNames[g.r.IntN(len(streamGenNames))])
		}
	} else {
		names = slices.Clone(streamGenNames)
		g.r.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
		names = names[:g.r.IntN(len(names)+1)]
	}
	b.WriteByte('{')
	for i, name := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%q:%s", name, g.doc(depth-1))
	}
	b.WriteByte('}')
	return b.String()
}

func (g streamGen) index() int64 {
	switch g.r.IntN(20) {
	case 0:
		return 1<<53 - 1
	case 1:
		return -(1<<53 - 1)
	}
	return int64(g.r.IntN(13) - 6)
}

func (g streamGen) name() string {
	return fmt.Sprintf("'%s'", streamGenNames[g.r.IntN(len(streamGenNames))])
}

func (g streamGen) selector() string {
	switch g.r.IntN(8) {
	case 0, 1, 2:
		return g.name()
	case 3, 4:
		return fmt.Sprint(g.index())
	case 5:
		var s string
		if g.r.IntN(3) > 0 {
			s = fmt.Sprint(g.index())
		}
		s += ":"
		if g.r.IntN(3) > 0 {
			s += fmt.Sprint(g.index())
		}
		if g.r.IntN(2) > 0 {
			s += ":" + fmt.Sprint(g.r.IntN(5)-1)
		}
		return s
	case 6:
		return "*"
	}
	filters := []string{`?@.a`, `?@.a > 1`, `?@.b == 'x'`, `?length(@) > 1`, `?@`, `?@[0]`, `?@.a.b`}
	return filters[g.r.IntN(len(filters))]
}

func (g streamGen) query() string {
	var b strings.Builder
	b.WriteByte('$')
	for range 1 + g.r.IntN(4) {
		if g.r.IntN(8) == 0 {
			b.WriteString("..")
		}
		b.WriteByte('[')
		n := 1
		if g.r.IntN(2) == 0 {
			n += 1 + g.r.IntN(3)
		}
		// Segments with several selectors are mostly names and indexes, which
		// are streamed; the others are evaluated in memory.
		mixed := g.r.IntN(4) == 0
		for i := range n {
			if i > 0 {
				b.WriteByte(',')
			}
			switch {
			case n == 1 || mixed:
				b.WriteString(g.selector())
			case g.r.IntN(2) == 0:
				b.WriteString(g.name())
			default:
				fmt.Fprint(&b, g.index())
			}
		}
		b.WriteByte(']')
	}
	return b.String()
}

type fuzzChunkReader struct {
	r     io.Reader
	chunk int
}

func (r *fuzzChunkReader) Read(p []byte) (int, error) {
	if len(p) > r.chunk {
		p = p[:r.chunk]
	}
	return r.r.Read(p)
}

func fuzzResultPrefix[T Node | *Value | jsontext.Value](t *testing.T, r Results[T]) []T {
	t.Helper()
	var got []T
	for v, err := range r.All() {
		if err != nil {
			t.Fatal(err)
		}
		if raw, ok := any(v).(jsontext.Value); ok {
			v = any(jsontext.Value(bytes.Clone(raw))).(T)
		}
		got = append(got, v)
		if len(got) == 256 {
			break
		}
	}
	return got
}

func fuzzErrorClass(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, ErrTrailingData):
		return "trailing-data"
	case errors.Is(err, ErrNumberOutOfRange):
		return "number-out-of-range"
	case errors.Is(err, jsontext.ErrDuplicateName):
		return "duplicate-name"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected-eof"
	}
	var syntax *jsontext.SyntacticError
	if errors.As(err, &syntax) {
		return "syntax"
	}
	return fmt.Sprintf("%T: %v", err, err)
}

// fuzzByteEvaluatorDiff compares the byte evaluator on and off when no
// in-memory root is available. In particular, malformed input must not be
// skipped merely because ParseJSON failed. requireReject distinguishes
// malformed JSON from valid JSON containing an out-of-range number, which Raw
// and unselected Values may accept.
func fuzzByteEvaluatorDiff(t *testing.T, p *Path, data []byte, requireReject bool) {
	t.Helper()
	fallback := *p
	fallback.plan.disableByte()
	for _, output := range []string{"Nodes", "Values", "Raw"} {
		var gotErr, wantErr error
		switch output {
		case "Nodes":
			got, err := p.Nodes(FromJSON(data)).Collect()
			gotErr = err
			want, err := fallback.Nodes(FromJSON(data)).Collect()
			wantErr = err
			if gotErr == nil && wantErr == nil {
				if len(got) != len(want) {
					t.Fatalf("%s/Nodes returned %d nodes, byte eval disabled returned %d", p.src, len(got), len(want))
				}
				for i := range got {
					if !got[i].Value.Equal(want[i].Value) || got[i].NormalizedPath() != want[i].NormalizedPath() || got[i].Pointer() != want[i].Pointer() {
						t.Fatalf("%s/Nodes node %d differs from byte eval disabled", p.src, i)
					}
				}
			}
		case "Values":
			got, err := p.Values(FromJSON(data)).Collect()
			gotErr = err
			want, err := fallback.Values(FromJSON(data)).Collect()
			wantErr = err
			if gotErr == nil && wantErr == nil && !Array(got...).Equal(Array(want...)) {
				t.Fatalf("%s/Values differ from byte eval disabled", p.src)
			}
		default:
			got, err := p.Raw(FromJSON(data)).Collect()
			gotErr = err
			want, err := fallback.Raw(FromJSON(data)).Collect()
			wantErr = err
			if gotErr == nil && wantErr == nil && !slices.EqualFunc(got, want, func(a, b jsontext.Value) bool { return bytes.Equal(a, b) }) {
				t.Fatalf("%s/Raw differs from byte eval disabled", p.src)
			}
		}
		if gotClass, wantClass := fuzzErrorClass(gotErr), fuzzErrorClass(wantErr); gotClass != wantClass {
			t.Fatalf("%s/%s error class = %q (%v), byte eval disabled = %q (%v)", p.src, output, gotClass, gotErr, wantClass, wantErr)
		}
		if requireReject && (gotErr == nil || wantErr == nil) {
			t.Fatalf("%s/%s on malformed JSON: byte eval error = %v, byte eval disabled error = %v", p.src, output, gotErr, wantErr)
		}
	}
}

func FuzzStreamQuery(f *testing.F) {
	for _, tc := range []struct{ query, doc string }{
		{`$`, `{"a":[1,2,3],"b":true}`},
		{`$.a[-2:]`, `{"a":[1,2,3,4],"tail":{"x":1}}`},
		{`$.a[-1,0,2,0]`, `{"a":[1,2,3,4]}`},
		{`$.a[ : : -1 ]`, `{"a":[1,2,3,4]}`},
		{`$..*`, `{"a":[{"x":1},{"x":2}],"b":{"x":3}}`},
		{`$.a[?@.x == $.target].x`, `{"a":[{"x":1},{"x":2}],"target":2}`},
		{`$.items[?match(@.s, @.p)].s`, `{"items":[{"s":"a","p":"a{01}"},{"s":"\u0378","p":"[\\p{Cn}]"}]}`},
		{`$.a[*]`, `{"a":[1,2],"tail":}`},
		{`$.a`, `{"a":1e400}`},
		{`$.missing`, `{"a":1e400}`},
		{`$.a`, `{"a":1,"a":2}`},
		{`$.A`, `{f`},
		{`$`, `"\ud800"`},
	} {
		f.Add(tc.query, []byte(tc.doc), uint8(1))
	}
	r := rand.New(rand.NewPCG(2026, 100))
	g := streamGen{r: r}
	for range 30 {
		f.Add(g.query(), []byte(g.doc(3)), uint8(1+r.IntN(64)))
	}
	f.Fuzz(func(t *testing.T, query string, data []byte, chunk uint8) {
		if len(query) > 512 || len(data) > 4096 {
			t.Skip()
		}
		p, err := Parse(query)
		if err != nil {
			return
		}
		root, err := ParseJSON(data)
		if err != nil {
			// ParseJSON also rejects out-of-range numbers in otherwise valid
			// JSON. Validate syntax independently so only malformed input is
			// required to fail on both execution paths.
			dec := newBufferedDecoder(data, nil)
			_, syntaxErr := dec.ReadValue()
			if syntaxErr == nil {
				syntaxErr = expectEOF(dec)
			}
			fuzzByteEvaluatorDiff(t, p, data, syntaxErr != nil)
			return
		}
		byteOff := *p
		byteOff.plan.disableByte()
		reader := func() io.Reader { return &fuzzChunkReader{r: bytes.NewReader(data), chunk: 1 + int(chunk)%64} }
		want := fuzzResultPrefix(t, p.Nodes(FromValue(root)))
		for _, source := range []struct {
			name string
			path *Path
			make func() Source
		}{
			{"JSON", p, func() Source { return FromJSON(data) }},
			{"JSON/byte=false", &byteOff, func() Source { return FromJSON(data) }},
			{"Reader", p, func() Source { return FromReader(reader()) }},
			{"Decoder", p, func() Source { return FromDecoder(jsontext.NewDecoder(reader())) }},
		} {
			got := fuzzResultPrefix(t, source.path.Nodes(source.make()))
			if len(got) != len(want) {
				t.Fatalf("%s/%s returned %d nodes, want %d", query, source.name, len(got), len(want))
			}
			for i, n := range got {
				if !n.Value.Equal(want[i].Value) || n.NormalizedPath() != want[i].NormalizedPath() || n.Pointer() != want[i].Pointer() {
					t.Fatalf("%s/%s node %d differs from in-memory evaluation", query, source.name, i)
				}
			}
			values := fuzzResultPrefix(t, source.path.Values(source.make()))
			if !Array(values...).Equal(Array(nodeValues(want)...)) {
				t.Fatalf("%s/%s values differ from in-memory evaluation", query, source.name)
			}
			raw := fuzzResultPrefix(t, source.path.Raw(source.make()))
			if len(raw) != len(want) {
				t.Fatalf("%s/%s returned %d raw values, want %d", query, source.name, len(raw), len(want))
			}
			for i, v := range raw {
				if !mustParseJSON(t, v).Equal(want[i].Value) {
					t.Fatalf("%s/%s raw value %d differs from in-memory evaluation", query, source.name, i)
				}
			}
		}
		dec := jsontext.NewDecoder(&fuzzChunkReader{r: io.MultiReader(bytes.NewReader(data), strings.NewReader(` {"next":1}`)), chunk: 1 + int(chunk)%64})
		fuzzResultPrefix(t, p.Nodes(FromDecoder(dec)))
		next, err := DecodeValue(dec)
		if err != nil || !next.Equal(Object(Member{"next", Int(1)})) {
			t.Fatalf("%s left the decoder at the wrong position: %v, %v", query, next, err)
		}
	})
}

// TestStreamDifferential compares streaming with in-memory evaluation on
// random documents and queries: the full result, the results before stopping
// early (and the position of the decoder after it), and the results before a
// syntax error in truncated input.
func TestStreamDifferential(t *testing.T) {
	iters := 30000
	if testing.Short() {
		iters = 3000
	}
	r := rand.New(rand.NewPCG(2026, 11))
	same := func(a, b []Node) bool {
		return Array(nodeValues(a)...).Equal(Array(nodeValues(b)...)) && slices.Equal(nodePaths(a), nodePaths(b))
	}
	failures := 0
	fail := func(format string, args ...any) {
		t.Helper()
		if failures++; failures <= 10 {
			t.Errorf(format, args...)
		}
	}
	for it := range iters {
		g := streamGen{r: r, dup: it%5 == 0}
		selector := g.query()
		p, err := Parse(selector)
		if err != nil {
			continue
		}
		doc := g.doc(4)
		var opts []jsontext.Options
		if g.dup {
			opts = append(opts, jsontext.AllowDuplicateNames(true))
		}
		v, err := DecodeValue(jsontext.NewDecoder(strings.NewReader(doc), opts...))
		if err != nil {
			t.Fatalf("document %s: %v", doc, err)
		}
		want := mustNodes(p.Nodes(FromValue(v)).Collect())

		if got, err := p.Nodes(FromJSON([]byte(doc), opts...)).Collect(); err != nil || !same(got, want) {
			fail("QueryJSON(%s) on %s\n got: %v %q, %v\nwant: %v %q", selector, doc,
				Array(nodeValues(got)...), nodePaths(got), err, Array(nodeValues(want)...), nodePaths(want))
		}

		got, err := collect(t, p.Nodes(FromReader(strings.NewReader(doc), opts...)).All())
		if err != nil || !same(got, want) {
			fail("Stream(%s) on %s\n got: %v %q, %v\nwant: %v %q", selector, doc,
				Array(nodeValues(got)...), nodePaths(got), err, Array(nodeValues(want)...), nodePaths(want))
			continue
		}
		var vals []*Value
		for v, err := range p.Values(FromReader(strings.NewReader(doc), opts...)).All() {
			if err != nil {
				fail("StreamValues(%s) on %s: %v", selector, doc, err)
			}
			vals = append(vals, v)
		}
		if !Array(vals...).Equal(Array(nodeValues(want)...)) {
			fail("StreamValues(%s) on %s\n got: %v\nwant: %v", selector, doc, Array(vals...), Array(nodeValues(want)...))
		}
		raw, err := collectRaw(p.Raw(FromReader(iotest.OneByteReader(strings.NewReader(doc)), opts...)).All(), opts...)
		if err != nil || !Array(raw...).Equal(Array(nodeValues(want)...)) {
			fail("StreamRaw(%s) on %s\n got: %v, %v\nwant: %v", selector, doc, Array(raw...), err, Array(nodeValues(want)...))
		}
		raw, err = queryJSONRaw(p, []byte(doc), opts...)
		if err != nil || !Array(raw...).Equal(Array(nodeValues(want)...)) {
			fail("QueryJSONRaw(%s) on %s\n got: %v, %v\nwant: %v", selector, doc, Array(raw...), err, Array(nodeValues(want)...))
		}

		if len(want) > 0 {
			stop := 1 + r.IntN(len(want))
			dec := jsontext.NewDecoder(strings.NewReader(doc+` {"next":1}`), opts...)
			var part []Node
			for n, err := range p.Nodes(FromDecoder(dec)).All() {
				if err != nil {
					fail("StreamDecoder(%s) on %s: %v", selector, doc, err)
					break
				}
				if part = append(part, n); len(part) == stop {
					break
				}
			}
			if !same(part, want[:stop]) {
				fail("StreamDecoder(%s) on %s, stopped after %d: got %v", selector, doc, stop, Array(nodeValues(part)...))
			}
			if next, err := dec.ReadValue(); err != nil || string(next) != `{"next":1}` {
				fail("StreamDecoder(%s) on %s, stopped after %d: next value = %s, %v", selector, doc, stop, next, err)
			}

			dec = jsontext.NewDecoder(strings.NewReader(doc+` {"next":1}`), opts...)
			var rawPart []*Value
			for raw, err := range p.Raw(FromDecoder(dec)).All() {
				if err != nil {
					fail("StreamDecoderRaw(%s) on %s: %v", selector, doc, err)
					break
				}
				v, err := DecodeValue(jsontext.NewDecoder(bytes.NewReader(raw), opts...))
				if err != nil {
					fail("StreamDecoderRaw(%s) on %s: yielded %q: %v", selector, doc, raw, err)
					break
				}
				if rawPart = append(rawPart, v); len(rawPart) == stop {
					break
				}
			}
			if !Array(rawPart...).Equal(Array(nodeValues(want[:stop])...)) {
				fail("StreamDecoderRaw(%s) on %s, stopped after %d: got %v", selector, doc, stop, Array(rawPart...))
			}
			if next, err := dec.ReadValue(); err != nil || string(next) != `{"next":1}` {
				fail("StreamDecoderRaw(%s) on %s, stopped after %d: next value = %s, %v", selector, doc, stop, next, err)
			}
		}

		if doc[0] == '{' || doc[0] == '[' {
			cut := doc[:r.IntN(len(doc))]
			if nodes, err := p.Nodes(FromJSON([]byte(cut), opts...)).Collect(); err == nil || nodes != nil {
				fail("QueryJSON(%s) on truncated %s: nodes = %v, err = %v", selector, cut, Array(nodeValues(nodes)...), err)
			}
			var part []Node
			var last error
			for n, err := range p.Nodes(FromReader(strings.NewReader(cut), opts...)).All() {
				if err != nil {
					last = err
					break
				}
				part = append(part, n)
			}
			if last == nil || len(part) > len(want) || !same(part, want[:len(part)]) {
				fail("Stream(%s) on truncated %s: got %v %q, %v; want a prefix of %v and an error", selector, cut,
					Array(nodeValues(part)...), nodePaths(part), last, Array(nodeValues(want)...))
			}
			if vals, err := p.Raw(FromJSON([]byte(cut), opts...)).Collect(); err == nil || vals != nil {
				fail("QueryJSONRaw(%s) on truncated %s: values = %q, err = %v", selector, cut, vals, err)
			}
			raw, err := collectRaw(p.Raw(FromReader(strings.NewReader(cut), opts...)).All(), opts...)
			if err == nil || len(raw) > len(want) || !Array(raw...).Equal(Array(nodeValues(want[:len(raw)])...)) {
				fail("StreamRaw(%s) on truncated %s: got %v, %v; want a prefix of %v and an error", selector, cut,
					Array(raw...), err, Array(nodeValues(want)...))
			}
		}
	}
}

func BenchmarkStreamKeys(b *testing.B) {
	var obj, arr strings.Builder
	obj.WriteByte('{')
	for i := range 10000 {
		if i > 0 {
			obj.WriteByte(',')
		}
		fmt.Fprintf(&obj, `"k%d":%d`, i, i)
	}
	obj.WriteByte('}')
	arr.WriteByte('[')
	for i := range 20000 {
		if i > 0 {
			arr.WriteByte(',')
		}
		fmt.Fprint(&arr, i)
	}
	arr.WriteByte(']')
	names, indexes, mixed := []string{`'missing'`}, []string{"20001"}, []string{"-1"}
	for i := range 128 {
		names = append(names, fmt.Sprintf("'k%d'", i))
		indexes = append(indexes, fmt.Sprint(i))
		mixed = append(mixed, fmt.Sprint(i))
	}
	for _, tt := range []struct {
		name, query string
		data        []byte
	}{
		{"Names", "$[" + strings.Join(names, ",") + "]", []byte(obj.String())},
		{"Indexes", "$[" + strings.Join(indexes, ",") + "]", []byte(arr.String())},
		{"Mixed", "$[" + strings.Join(mixed, ",") + "]", []byte(arr.String())},
	} {
		indexed := MustParse(tt.query)
		linear := *indexed
		linear.plan.segments = slices.Clone(indexed.plan.segments)
		for i := range linear.plan.segments {
			linear.plan.segments[i].names.index = nil
			linear.plan.segments[i].indexes.index = nil
		}
		for _, v := range []struct {
			name string
			p    *Path
		}{{"indexed", indexed}, {"linear", &linear}} {
			b.Run(tt.name+"/"+v.name, func(b *testing.B) {
				b.SetBytes(int64(len(tt.data)))
				b.ReportAllocs()
				for b.Loop() {
					for _, err := range v.p.Values(FromReader(bytes.NewReader(tt.data))).All() {
						if err != nil {
							b.Fatal(err)
						}
					}
				}
			})
		}
	}
}

func BenchmarkBufferedStop(b *testing.B) {
	data := largeDocument(20000)
	for _, tt := range []struct {
		name, query string
	}{{"Name", `$.skip[*].name`}, {"Items", `$.items[*].id`}} {
		p := MustParse(tt.query)
		for _, buffered := range []bool{false, true} {
			name := "tokens"
			if buffered {
				name = "bytes"
			}
			b.Run(tt.name+"/"+name, func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()
				for b.Loop() {
					dec := newBufferedDecoder(data, nil)
					s := p.newStreamer(dec, nil, func(*Value, error) bool { return false })
					s.buffered, s.vd.buffered, s.input = true, true, data
					if s.run() || !s.stopped || s.err != nil {
						b.Fatalf("stop=%t, error=%v", s.stopped, s.err)
					}
					if err := skipToDepth(dec, 0, buffered); err != nil {
						b.Fatal(err)
					}
					if err := expectEOF(dec); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func BenchmarkJSONTerminals(b *testing.B) {
	data := largeDocument(20000)
	for _, tt := range []struct {
		name, query string
	}{
		{"Name", `$.skip[*].name`},
		{"Items", `$.items[*].id`},
	} {
		p := MustParse(tt.query)
		for _, one := range []bool{false, true} {
			name := "First"
			if one {
				name = "One"
			}
			b.Run(tt.name+"/"+name, func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()
				for b.Loop() {
					results := p.Values(FromJSON(data))
					if one {
						if _, err := results.One(); err != ErrMultipleMatches {
							b.Fatal(err)
						}
					} else if _, ok, err := results.First(); err != nil || !ok {
						b.Fatalf("First: %t, %v", ok, err)
					}
				}
			})
		}
	}
}

func BenchmarkStreamFilter(b *testing.B) {
	data := largeDocument(20000)
	for _, tt := range []struct {
		name, query string
		raw         bool
	}{
		{"Projection", `$.items[?@.price == 99].id`, false},
		{"Wide", `$.skip[?@.id < 10000].name`, false},
		{"Raw", `$.items[?@.price < 50]`, true},
		{"Compound", `$.items[?@.price == 99 && @.id >= 0].id`, false},
	} {
		compiled := MustParse(tt.query)
		generic := *compiled
		generic.plan.segments = slices.Clone(compiled.plan.segments)
		for i := range generic.plan.segments {
			generic.plan.segments[i].simple = nil
		}
		for _, buffered := range []bool{false, true} {
			input := "Reader"
			if buffered {
				input = "JSON"
			}
			for _, v := range []struct {
				name string
				p    *Path
			}{{"compiled", compiled}, {"generic", &generic}} {
				b.Run(tt.name+"/"+input+"/"+v.name, func(b *testing.B) {
					b.SetBytes(int64(len(data)))
					b.ReportAllocs()
					for b.Loop() {
						src := FromJSON(data)
						if !buffered {
							src = FromReader(bytes.NewReader(data))
						}
						if tt.raw {
							for _, err := range v.p.Raw(src).All() {
								if err != nil {
									b.Fatal(err)
								}
							}
						} else {
							for _, err := range v.p.Values(src).All() {
								if err != nil {
									b.Fatal(err)
								}
							}
						}
					}
				})
			}
		}
	}
}

func BenchmarkStandaloneLeaves(b *testing.B) {
	for _, tt := range []struct {
		name, text string
	}{
		{"Number", `12345`},
		{"String", `"short-string"`},
	} {
		data := []byte("[" + strings.Repeat(tt.text+",", 19999) + tt.text + "]")
		for _, standalone := range []bool{false, true} {
			name := "slab"
			if standalone {
				name = "standalone"
			}
			b.Run(tt.name+"/"+name, func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()
				for b.Loop() {
					dec := jsontext.NewDecoder(bytes.NewReader(data))
					if _, err := dec.ReadToken(); err != nil {
						b.Fatal(err)
					}
					var d valueDecoder
					for dec.PeekKind() != jsontext.KindEndArray {
						var err error
						if standalone {
							_, err = d.decode(dec)
						} else {
							d.reset()
							_, err = d.value(dec)
						}
						if err != nil {
							b.Fatal(err)
						}
					}
					if _, err := dec.ReadToken(); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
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
	b.Run("ParseJSON", func(b *testing.B) {
		b.SetBytes(int64(len(data)))
		b.ReportAllocs()
		for b.Loop() {
			root, err := ParseJSON(data)
			if err != nil {
				b.Fatal(err)
			}
			p.Nodes(FromValue(root)).Collect()
		}
	})
	b.Run("QueryJSON", func(b *testing.B) {
		b.SetBytes(int64(len(data)))
		b.ReportAllocs()
		for b.Loop() {
			if _, err := p.Nodes(FromJSON(data)).Collect(); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Stream", func(b *testing.B) {
		b.SetBytes(int64(len(data)))
		b.ReportAllocs()
		for b.Loop() {
			for _, err := range p.Nodes(FromReader(bytes.NewReader(data))).All() {
				if err != nil {
					b.Fatal(err)
				}
			}
		}
	})
}

// BenchmarkStreamModes measures each streamed selector mode on the 20000-element
// items array, with (Stream) and without (StreamValues) path tracking. It is a
// baseline for tuning the hot paths of each mode: the wildcard and positive
// index/slice skip unselected elements, the filter materializes candidates, and
// the negative index and negative slice bounds keep a trailing window of raw or
// decoded elements.
func BenchmarkStreamModes(b *testing.B) {
	data := largeDocument(20000)
	for _, tt := range []struct {
		name, query string
	}{
		{"Wildcard", `$.items[*].id`},            // selectWildcard, every element
		{"Index", `$.items[5000].id`},            // selectNames, single non-negative index
		{"Indexes", `$.items[0,1].id`},           // selectNames, several indexes
		{"NegativeIndex", `$.items[-1].id`},      // raw window, hold=1
		{"Slice", `$.items[100:200].id`},         // selectSlice, non-negative bounds
		{"SliceEnd", `$.items[:-1].id`},          // negative end, decoded window
		{"SliceStart", `$.items[-100:].id`},      // negative start, raw window
		{"Filter", `$.items[?@.price == 99].id`}, // selectFilter, projected candidates
	} {
		p := MustParse(tt.query)
		b.Run(tt.name+"/Stream", func(b *testing.B) {
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			for b.Loop() {
				for _, err := range p.Nodes(FromReader(bytes.NewReader(data))).All() {
					if err != nil {
						b.Fatal(err)
					}
				}
			}
		})
		b.Run(tt.name+"/StreamValues", func(b *testing.B) {
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			for b.Loop() {
				for _, err := range p.Values(FromReader(bytes.NewReader(data))).All() {
					if err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

// BenchmarkStreamDescendant covers token traversal and tree fallback.
func BenchmarkStreamDescendant(b *testing.B) {
	data := largeDocument(20000)
	for _, tt := range []struct {
		name, query string
	}{
		{"Sparse", `$..target`},
		{"Root", `$..id`},
		{"Items", `$.items..id`},
		{"Projection", `$..items[*].id`},
		{"PerElement", `$.items[*]..id`},
		{"PerElementDeep", `$.skip[*]..*`},             // one walk per element, nested arrays
		{"PerElementFilter", `$.items[*]..[?@ == 99]`}, // few results per walk
	} {
		p := MustParse(tt.query)
		b.Run(tt.name+"/Stream", func(b *testing.B) {
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			for b.Loop() {
				for _, err := range p.Nodes(FromReader(bytes.NewReader(data))).All() {
					if err != nil {
						b.Fatal(err)
					}
				}
			}
		})
		b.Run(tt.name+"/StreamValues", func(b *testing.B) {
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			for b.Loop() {
				for _, err := range p.Values(FromReader(bytes.NewReader(data))).All() {
					if err != nil {
						b.Fatal(err)
					}
				}
			}
		})
		b.Run(tt.name+"/Raw", func(b *testing.B) {
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			for b.Loop() {
				for _, err := range p.Raw(FromReader(bytes.NewReader(data))).All() {
					if err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

// BenchmarkRaw compares the raw entry points, which never decode the results,
// with the ones that decode them, also when the results are then decoded into
// a struct: through AppendJSON for a *Value, straight from the text otherwise.
func BenchmarkRaw(b *testing.B) {
	data := largeDocument(20000)
	type item struct {
		ID    int `json:"id"`
		Price int `json:"price"`
	}
	for _, tt := range []struct {
		name, query string
	}{
		{"Wildcard", `$.items[*]`},
		{"Filter", `$.items[?@.price < 50]`},
		{"FilterWide", `$.skip[?@.id < 10000]`},     // name and tags are not tested
		{"FilterWhole", `$.items[?length(@) == 2]`}, // the whole candidate is tested
		{"Large", `$.skip`},
	} {
		p := MustParse(tt.query)
		bench := func(name string, f func() error) {
			b.Run(tt.name+"/"+name, func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()
				for b.Loop() {
					if err := f(); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
		bench("QueryJSON", func() error { _, err := p.Nodes(FromJSON(data)).Collect(); return err })
		bench("QueryJSONRaw", func() error { _, err := p.Raw(FromJSON(data)).Collect(); return err })
		bench("StreamValues", func() error {
			for _, err := range p.Values(FromReader(bytes.NewReader(data))).All() {
				if err != nil {
					return err
				}
			}
			return nil
		})
		bench("StreamRaw", func() error {
			for _, err := range p.Raw(FromReader(bytes.NewReader(data))).All() {
				if err != nil {
					return err
				}
			}
			return nil
		})
		if tt.name == "Large" {
			continue
		}
		var buf []byte
		bench("QueryJSON+Unmarshal", func() error {
			nodes, err := p.Nodes(FromJSON(data)).Collect()
			if err != nil {
				return err
			}
			out := make([]item, len(nodes))
			for i, n := range nodes {
				buf = n.Value.AppendJSON(buf[:0])
				if err := json.Unmarshal(buf, &out[i]); err != nil {
					return err
				}
			}
			return nil
		})
		bench("QueryJSONRaw+Unmarshal", func() error {
			vals, err := p.Raw(FromJSON(data)).Collect()
			if err != nil {
				return err
			}
			out := make([]item, len(vals))
			for i, v := range vals {
				if err := json.Unmarshal(v, &out[i]); err != nil {
					return err
				}
			}
			return nil
		})
	}
}

// BenchmarkStreamQueryJSON measures the buffered path QueryJSON takes for the
// negative index and slice windows, where the raw text aliases the input
// instead of being copied into the window; see streamer.buffered.
func BenchmarkStreamQueryJSON(b *testing.B) {
	data := largeDocument(20000)
	for _, tt := range []struct {
		name, query string
	}{
		{"NegativeIndex", `$.items[-1].id`},
		{"SliceStart", `$.items[-100:].id`},
	} {
		p := MustParse(tt.query)
		b.Run(tt.name, func(b *testing.B) {
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			for b.Loop() {
				if _, err := p.Nodes(FromJSON(data)).Collect(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkStreamKeptTail isolates keptIndex: every selected value is held for
// selector order or an array bound, so no result uses the ordinary direct path.
// Both variants scan the same input; full disables only the kept-tail plans.
func BenchmarkStreamKeptTail(b *testing.B) {
	var numbers, doc strings.Builder
	for i := range 128 {
		if i > 0 {
			numbers.WriteByte(',')
		}
		fmt.Fprint(&numbers, i)
	}
	padding := strings.Repeat("x", 512)
	doc.WriteByte('[')
	for i := range 64 {
		if i > 0 {
			doc.WriteByte(',')
		}
		fmt.Fprintf(&doc, `{"values":[%s],"padding":%q,"meta":{"id":%d}}`, numbers.String(), padding, i)
	}
	doc.WriteByte(']')
	data := []byte(doc.String())
	root, err := ParseJSON(data)
	if err != nil {
		b.Fatal(err)
	}
	pending := []string{"1000"}
	for i := 15; i >= 0; i-- {
		pending = append(pending, fmt.Sprint(i))
	}
	pending = append(pending, "15", "0")
	for _, tt := range []struct {
		name, query string
	}{
		{"Pending", "$[" + strings.Join(pending, ",") + "].meta.id"},
		{"NegativeIndex", `$[-1].meta.id`},
		{"SliceStart", `$[-16:].meta.id`},
		{"SliceEnd", `$[:-1].meta.id`},
		{"Suffix", `$[-16:].meta..id`},
	} {
		tail := MustParse(tt.query)
		if tail.plan.streamPrefix() <= 1 || !tail.plan.keptTail().activeAt(1) {
			b.Fatalf("%s has no kept tail", tt.query)
		}
		full := *tail
		full.plan.tailStartPlusOne = 0
		want, err := tail.Nodes(FromValue(root)).Collect()
		if err != nil || len(want) == 0 {
			b.Fatalf("reference %s: %d results, %v", tt.query, len(want), err)
		}
		for _, v := range []struct {
			name   string
			p      *Path
			resume int
		}{{"tail", tail, tail.plan.streamPrefix()}, {"full", &full, 1}} {
			s := streamer{
				buffered: true, segs: v.p.q.segments, plans: v.p.plan.segments,
				prefix: v.p.plan.streamPrefix(), keptTail: v.p.plan.keptTail(),
			}
			if next := s.keptIndex(1); next != v.resume {
				b.Fatalf("%s/%s resumes at %d, want %d", tt.name, v.name, next, v.resume)
			}
			got, err := v.p.Nodes(FromJSON(data)).Collect()
			if err != nil || !slices.EqualFunc(got, want, func(a, b Node) bool {
				return a.Value.Equal(b.Value) && a.NormalizedPath() == b.NormalizedPath()
			}) {
				b.Fatalf("%s/%s changes results, order or locations: %v", tt.name, v.name, err)
			}
			b.Run(tt.name+"/Values/"+v.name, func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()
				for b.Loop() {
					if got, err := v.p.Values(FromJSON(data)).Collect(); err != nil || len(got) != len(want) {
						b.Fatalf("%d results, %v; want %d", len(got), err, len(want))
					}
				}
			})
			b.Run(tt.name+"/Nodes/"+v.name, func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()
				for b.Loop() {
					if got, err := v.p.Nodes(FromJSON(data)).Collect(); err != nil || len(got) != len(want) {
						b.Fatalf("%d results, %v; want %d", len(got), err, len(want))
					}
				}
			})
		}
	}
}

// BenchmarkStreamDirect compares fused byte evaluation (byte), singular tails
// evaluated on buffered values (direct), and the general token stream (token).
func BenchmarkStreamDirect(b *testing.B) {
	data := largeDocument(20000)
	for _, tt := range []struct {
		name, query string
	}{
		{"Name", `$.skip[*].name`},
		{"NameLast", `$.skip[*].tags`},
		{"Chain", `$.skip[*].tags[1]`},
		{"Missing", `$.skip[*].nothing`},
		{"Items", `$.items[*].price`},
		{"Slice", `$.skip[100:19000].name`},
		{"SliceStep", `$.skip[::2].tags[1]`},
		{"SliceNegEnd", `$.skip[:-1].name`},
		{"SliceNegStart", `$.skip[-1000:].name`},
		{"NegativeIndex", `$.skip[-1].tags[1]`},
		{"Pending", `$.skip[1,0].tags[1]`},
		{"WindowMissing", `$.skip[:-1].nothing`},
		{"Indexes", `$.skip[1,5,9].name`},
		{"One", `$.skip[5000].name`},
		{"Root", `$.target`},
	} {
		direct := MustParse(tt.query)
		stream := *direct
		stream.plan.disableByte()
		token := stream
		token.plan.tailStartPlusOne = 0
		variants := []struct {
			name string
			p    *Path
		}{{"byte", direct}, {"direct", &stream}, {"token", &token}}
		if !direct.plan.byteEnabled() {
			variants = variants[1:]
		}
		for _, v := range variants {
			b.Run(tt.name+"/Nodes/"+v.name, func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()
				for b.Loop() {
					if _, err := v.p.Nodes(FromJSON(data)).Collect(); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run(tt.name+"/Values/"+v.name, func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()
				for b.Loop() {
					if _, err := v.p.Values(FromJSON(data)).Collect(); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run(tt.name+"/Raw/"+v.name, func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()
				for b.Loop() {
					if _, err := v.p.Raw(FromJSON(data)).Collect(); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

// BenchmarkStreamName measures name selectors on a wide object, the common case
// objectName is optimized for: a single name that scans the object (worst case
// is the last member), and several names that keep results in selector order.
func BenchmarkStreamName(b *testing.B) {
	const width = 10000
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i := range width {
		if i > 0 {
			buf.WriteByte(',')
		}
		fmt.Fprintf(&buf, `"k%d":%d`, i, i)
	}
	buf.WriteByte('}')
	data := buf.Bytes()
	for _, tt := range []struct {
		name, query string
	}{
		{"Name", `$.k9999`},          // single name, last member
		{"Names", `$['k0','k9999']`}, // several names, selector order
	} {
		p := MustParse(tt.query)
		b.Run(tt.name+"/Stream", func(b *testing.B) {
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			for b.Loop() {
				for _, err := range p.Nodes(FromReader(bytes.NewReader(data))).All() {
					if err != nil {
						b.Fatal(err)
					}
				}
			}
		})
		b.Run(tt.name+"/StreamValues", func(b *testing.B) {
			b.SetBytes(int64(len(data)))
			b.ReportAllocs()
			for b.Loop() {
				for _, err := range p.Values(FromReader(bytes.NewReader(data))).All() {
					if err != nil {
						b.Fatal(err)
					}
				}
			}
		})
	}
}

// The Reader can continue in memory after taking a value out of a negative
// window even when every segment has a token plan. The first such value
// should allocate at most the walker, not a separate result callback.
func TestStreamTailWalkerAllocs(t *testing.T) {
	p := MustParse(`$[-1].id`)
	v := mustParseJSON(t, []byte(`{"id":42}`))
	want := v.Get("id")
	var got *Value
	s := p.newStreamer(nil, nil, func(v *Value, _ error) bool {
		got = v
		return true
	})
	allocs := testing.AllocsPerRun(10, func() {
		s.rest.w = nil
		got = nil
		s.emit(v, nil, 1)
	})
	if got != want {
		t.Fatalf("tail result = %v, want %v", got, want)
	}
	if allocs > 1 {
		t.Fatalf("first in-memory continuation allocated %g times, want at most 1", allocs)
	}
}

// Go 1.27 on amd64 adds an 8-byte malloc header to a pointer-containing
// object this large. Guard the token-only and both tree fallback allocations.
func TestStreamerSizeClass(t *testing.T) {
	if runtime.GOARCH != "amd64" || runtime.Compiler != "gc" {
		t.Skip("size budget is specific to gc on amd64")
	}
	const header = 8
	if n := unsafe.Sizeof(streamer{}); n+header > 1792 {
		t.Fatalf("streamer is %d bytes plus header, exceeding the 1792-byte class", n)
	}
	if n := unsafe.Sizeof(streamerWithWalker{}); n+header > 2304 {
		t.Fatalf("streamer with walker is %d bytes plus header, exceeding the 2304-byte class", n)
	}
	if n := unsafe.Sizeof(walker{}); n+header > 576 {
		t.Fatalf("standalone walker is %d bytes plus header, exceeding the 576-byte class", n)
	}
}

// BenchmarkStreamEmit isolates per-match overhead for direct results and for
// a non-streamable tail that needs a walker for every element.
func BenchmarkStreamEmit(b *testing.B) {
	const count = 20000
	for _, tc := range []struct{ name, elem, query string }{
		{"Direct", `null`, `$[*]`},
		{"Reverse", `[null]`, `$[*][::-1]`},
	} {
		b.Run(tc.name, func(b *testing.B) {
			data := []byte("[" + strings.Repeat(tc.elem+",", count-1) + tc.elem + "]")
			p := MustParse(tc.query)
			run := func() int {
				n := 0
				for _, err := range p.Values(FromReader(bytes.NewReader(data))).All() {
					if err != nil {
						b.Fatal(err)
					}
					n++
				}
				return n
			}
			if n := run(); n != count {
				b.Fatalf("got %d matches, want %d", n, count)
			}
			b.ReportAllocs()
			for b.Loop() {
				run()
			}
		})
	}
}
