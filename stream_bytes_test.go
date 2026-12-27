package jsonpath

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestByteSimpleQuery(t *testing.T) {
	for _, tt := range []struct {
		query string
		want  bool
	}{
		{`$.a`, true},
		{`$['']`, true},
		{`$.a[0].b[*].c`, true},
		{`$.*`, true},
		{`$[ 0 ]`, true},
		{`$`, false},
		{`$..a`, true},
		{`$..a.b`, true},
		{`$..[0,1]`, true},
		{`$..[0,*]`, false},
		{`$..[0:1]`, false},
		{`$..*`, false},
		{`$..[?@.a]`, false},
		{`$..['a',1]`, true},
		{`$.a[-1]`, true},
		{`$.a[0,1]`, true},
		{`$.a[0:1]`, true},
		{`$.a[?@.b]`, true},
		{`$.a[?@.b == $.config.b]`, true},
		{`$.a[?@.b == $]`, false},
		{`$[?@ == $[0]]`, false},
		{`$.a[?$.x && $..b]`, false},
		{`$.a[?count($['b',0]) > 0]`, false},
		{`$.a[?@.b].c`, true},
		{`$.a[::0]`, false},
	} {
		if got := MustParse(tt.query).plan.byteEnabled(); got != tt.want {
			t.Errorf("%s: byte evaluator = %t, want %t", tt.query, got, tt.want)
		}
	}
}

type unknownSelector struct{}

func (unknownSelector) apply(*walker, int, *Value) bool { return true }

func TestSegmentClassification(t *testing.T) {
	for _, tt := range []struct {
		sels       []selector
		descendant bool
		want       planMode
		byteOK     bool
	}{
		{[]selector{&nameSelector{}}, false, selectNames, true},
		{[]selector{&nameSelector{}, &indexSelector{index: -1}}, true, selectNames, true},
		{[]selector{&indexSelector{index: 1 << 40}}, false, selectNames, strconv.IntSize == 64},
		{[]selector{&nameSelector{}, &indexSelector{index: 1 << 40}}, false, selectNames, strconv.IntSize == 64},
		{[]selector{wildcardSelector{}}, false, selectWildcard, true},
		{[]selector{wildcardSelector{}}, true, selectWildcard, false},
		{[]selector{&sliceSelector{step: 1}}, false, selectSlice, true},
		{[]selector{&sliceSelector{step: 1}}, true, selectSlice, false},
		{[]selector{&sliceSelector{step: -1}}, false, selectUnsupported, false},
		{[]selector{&filterSelector{}}, false, selectFilter, true},
		{[]selector{&filterSelector{}}, true, selectFilter, false},
		{[]selector{wildcardSelector{}, &indexSelector{}}, false, selectUnsupported, false},
		{[]selector{unknownSelector{}}, false, selectUnsupported, false},
	} {
		if mode, byteOK := classifySegment(&segment{selectors: tt.sels, descendant: tt.descendant}); mode != tt.want || byteOK != tt.byteOK {
			t.Errorf("selectors %v, descendant=%t: mode=%v byte=%t; want %v, %t", tt.sels, tt.descendant, mode, byteOK, tt.want, tt.byteOK)
		}
	}
}

func TestByteSimpleAgainstStream(t *testing.T) {
	docs := []string{
		`{"a":[{"b":[0,"x"]},{"b":[]},null,{"b":[2]}],"other":{"a":true},"tail":42}`,
		`{"\u0061":[{"b":"first"},{"\u0062":"second"}],"é":{"~/":"value"},"":{"":0}}`,
		`[[0,1],[2,[3]],{"a":[4]},5]`,
		`  {"a":[{"b":1,"out":{ "s":"\u0061" }},{"b":2},{"b":3}],"cfg":{"\u006din":1,"max":2,"unused":4},"keys":[2,1]} `,
		`{"cfg":42,"a":[{}, {"b":null}]}`,
	}
	queries := []string{
		`$.a[*].b[0]`, `$.a[*].missing.deep`, `$.other.a`, `$.tail`, `$.none`,
		`$['é']['~/']`, `$['']['']`, `$[0][1]`, `$[1][1][0]`, `$[*].a[0]`, `$.*`,
		`$.a[?@.b >= $.cfg.min && @.b <= $.cfg.max].out`,
		`$.a[?@.b == $.keys[-1]]`, `$.a[?@.b == $.cfg.min].b`,
		`$.a[?$.cfg.min && length($.cfg) == 3].b`, `$[?!$.cfg.min]`,
		`$.a[?count($.keys[?@ == $.cfg.max]) == 1].b`,
		`$..a[?@.b == $.cfg.min].out`,
	}
	for _, doc := range docs {
		for _, query := range queries {
			p := MustParse(query)
			if !p.plan.byteEnabled() {
				continue
			}
			fallback := *p
			fallback.plan.disableByte()
			source := func() Source { return FromJSON([]byte(doc)) }
			wantNodes := mustResult(fallback.Nodes(source()).Collect())
			wantValues := mustResult(fallback.Values(source()).Collect())
			wantRaw := mustResult(fallback.Raw(source()).Collect())
			checkResults(t, func() Results[Node] { return p.Nodes(source()) }, wantNodes)
			checkResults(t, func() Results[*Value] { return p.Values(source()) }, wantValues)
			checkResults(t, func() Results[jsontext.Value] { return p.Raw(source()) }, wantRaw)
		}
	}
}

func TestByteRootProjection(t *testing.T) {
	p := MustParse(`$.items[?@.v > $.cfg.min && @.v < $.cfg.max].name`)
	if !p.plan.byteEnabled() || p.plan.streamPrefix() != 0 {
		t.Fatal("expected byte evaluation with whole-document token fallback")
	}
	data := []byte(`{"items":[{"v":2}],"cfg":{"min":1,"extra":[1,2,3],"max":3},"unused":true}`)
	e := byteEvaluator{jsonDecoder: jsonDecoder{data: data}}
	if err := e.prepareRoot(p.plan.segments[0].root); err != nil {
		t.Fatal(err)
	}
	if got := string(e.root.AppendJSON(nil)); got != `{"cfg":{"min":1,"max":3}}` {
		t.Fatalf("projected root = %s", got)
	}
}

func TestByteRootValidatesBeforeYield(t *testing.T) {
	p := MustParse(`$.a[?@ == $.target]`)
	for _, suffix := range []string{`"bad":1e999}`, `"bad":]}`, `"target":2}`, `"b":1} true`} {
		data := []byte(`{"target":1,"a":[1],` + suffix)
		var got error
		for v, err := range p.Values(FromJSON(data)).All() {
			if err == nil {
				t.Fatalf("%s: yielded %v before validation", suffix, v)
			}
			got = err
		}
		if got == nil || (strings.Contains(suffix, "1e999") && !errors.Is(got, ErrNumberOutOfRange)) {
			t.Errorf("%s: unexpected error %v", suffix, got)
		}
	}
}

func BenchmarkByteRootProjection(b *testing.B) {
	data := []byte(`{"a":[` + strings.Repeat(`{"x":0,"other":[1,2,3]},`, 10000) + `{"x":1}],"config":{"target":1}}`)
	p := MustParse(`$.a[?@.x == $.config.target].x`)
	fallback := *p
	fallback.plan.disableByte()
	for name, path := range map[string]*Path{"Projected": p, "Full": &fallback} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := path.Values(FromJSON(data)).Collect(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestByteSimpleWideObject(t *testing.T) {
	var doc strings.Builder
	doc.WriteString(`{"wide":{`)
	for i := range 80 {
		if i > 0 {
			doc.WriteByte(',')
		}
		fmt.Fprintf(&doc, `"k%d":%d`, i, i)
	}
	doc.WriteString(`}}`)
	p := MustParse(`$.wide.k79`)
	v, err := p.Values(FromJSON([]byte(doc.String()))).One()
	if err != nil || v.String() != "79" {
		t.Fatalf("wide object lookup = %v, %v", v, err)
	}
}

func TestByteSimpleInvalidMatchesStream(t *testing.T) {
	invalidUTF8 := []byte(`{"a":"`)
	invalidUTF8 = append(invalidUTF8, 0xff)
	invalidUTF8 = append(invalidUTF8, '"', '}')
	docs := [][]byte{
		{}, []byte(` `), []byte(`{`), []byte(`{f`), []byte(`[`), []byte(`{"a":}`),
		[]byte(`{"a":1,}`), []byte(`[1,]`), []byte(`{"a" 1}`), []byte(`{"a":1 "b":2}`),
		[]byte(`{"a":01}`), []byte(`{"a":1.}`), []byte(`{"a":1e+}`), []byte(`{"a":--1}`),
		[]byte(`{"a":tru}`), []byte(`{"a":nul}`), []byte(`{"a":"\x"}`),
		[]byte(`{"a":"\u12x4"}`), []byte(`{"a":"\u12"}`), []byte("{\"a\":\"x\n\"}"),
		[]byte(`{"a":"\ud800"}`), []byte(`{"a":"\udc00"}`), []byte(`{"a":"\ud800x"}`),
		[]byte(`{"z":{"x":1,"\u0078":2},"a":1}`), []byte(`{"a":1,"a":2}`),
		[]byte(`{"a":1} {}`), []byte(`{"a":1}x`), invalidUTF8,
	}
	p := MustParse(`$.a[*]`)
	fallback := *p
	fallback.plan.disableByte()
	for _, data := range docs {
		t.Run(fmt.Sprintf("%q", data), func(t *testing.T) {
			for _, output := range []string{"Nodes", "Values", "Raw"} {
				run := func(path *Path) error {
					switch output {
					case "Nodes":
						_, err := path.Nodes(FromJSON(data)).Collect()
						return err
					case "Values":
						_, err := path.Values(FromJSON(data)).Collect()
						return err
					default:
						_, err := path.Raw(FromJSON(data)).Collect()
						return err
					}
				}
				got, want := run(p), run(&fallback)
				if got == nil || want == nil {
					t.Fatalf("%s errors = %v, %v; want both to reject input", output, got, want)
				}
				if errors.Is(want, jsontext.ErrDuplicateName) && !errors.Is(got, jsontext.ErrDuplicateName) ||
					errors.Is(want, ErrTrailingData) && !errors.Is(got, ErrTrailingData) ||
					errors.Is(want, io.ErrUnexpectedEOF) && !errors.Is(got, io.ErrUnexpectedEOF) {
					t.Errorf("%s error = %v, stream error = %v", output, got, want)
				}
			}
		})
	}
}

func TestByteSimpleResultsDoNotBorrowNamesOrValues(t *testing.T) {
	data := []byte(`{"a":[{"\u0062":"first"},{"b":"second"}]}`)
	nodes, err := MustParse(`$.a[*].b`).Nodes(FromJSON(data)).Collect()
	if err != nil || len(nodes) != 2 {
		t.Fatalf("Collect = %v, %v", nodes, err)
	}
	clear(data)
	for i, want := range []string{"first", "second"} {
		if got := nodes[i].Value.text(); got != want {
			t.Errorf("value %d = %q after clearing input, want %q", i, got, want)
		}
		if got := nodes[i].NormalizedPath(); !strings.HasSuffix(got, `['b']`) {
			t.Errorf("path %d = %q after clearing input", i, got)
		}
	}
}

func TestByteScannerSurrogates(t *testing.T) {
	v, err := ParseJSON([]byte(`"\ud83d\ude00"`))
	if err != nil || v.text() != "😀" {
		t.Fatalf("valid surrogate pair = %q, %v", v.text(), err)
	}
	for _, doc := range []string{
		`"\ud800"`, `"\udc00"`, `"\ud800x"`, `"\ud800\ud800"`, `"\ud800\u0041"`,
	} {
		if _, err := ParseJSON([]byte(doc)); err == nil {
			t.Errorf("ParseJSON(%s) accepted an invalid surrogate pair", doc)
		}
	}
}

func TestByteScannerDepth(t *testing.T) {
	for _, tt := range []struct {
		depth int
		valid bool
	}{
		{maxDepth - 1, true},
		{maxDepth, true},
		{maxDepth + 1, false},
	} {
		data := []byte(strings.Repeat("[", tt.depth) + "0" + strings.Repeat("]", tt.depth))
		_, err := ParseJSON(data)
		if (err == nil) != tt.valid {
			t.Errorf("ParseJSON depth %d: error = %v, want valid = %t", tt.depth, err, tt.valid)
		}
		_, err = MustParse(`$[0]`).Raw(FromJSON(data)).Collect()
		if tt.valid {
			// The query selects a nested array, whose Raw text is valid.
			if err != nil {
				t.Errorf("query depth %d: %v", tt.depth, err)
			}
		} else if !errors.As(err, new(*jsontext.SyntacticError)) {
			t.Errorf("query depth %d: error = %v, want syntax error", tt.depth, err)
		}
	}
}

func TestParseJSONErrorPrecedence(t *testing.T) {
	for _, data := range [][]byte{
		[]byte(`{"a":1e400,"tail":}`),
		[]byte(`{"a":1e400,"x":1,"x":2}`),
		[]byte(`{"a":1e400} {}`),
		[]byte(`{"a":1e400}`),
	} {
		_, got := ParseJSON(data)
		_, want := readJSON(bytes.NewBuffer(data), true, nil)
		if got == nil || want == nil || got.Error() != want.Error() {
			t.Errorf("ParseJSON(%s) error = %v, validating decoder error = %v", data, got, want)
		}
	}
}

func TestByteSimpleSyntaxErrorReplay(t *testing.T) {
	for _, tt := range []struct {
		query, doc string
	}{
		{`$.A`, `{f`},
		{`$.a[*]`, `{"a":[1,2],"tail":}`},
	} {
		p := MustParse(tt.query)
		fallback := *p
		fallback.plan.disableByte()
		data := []byte(tt.doc)
		_, gotFirst, gotErr := p.Values(FromJSON(data)).First()
		_, wantFirst, wantErr := fallback.Values(FromJSON(data)).First()
		if gotFirst != wantFirst || gotErr == nil || wantErr == nil || gotErr.Error() != wantErr.Error() {
			t.Errorf("%s First: found/error = %t/%v, stream = %t/%v", tt.query, gotFirst, gotErr, wantFirst, wantErr)
		}
		_, gotErr = p.Values(FromJSON(data)).One()
		_, wantErr = fallback.Values(FromJSON(data)).One()
		if gotErr == nil || wantErr == nil || gotErr.Error() != wantErr.Error() {
			t.Errorf("%s One: error = %v, stream = %v", tt.query, gotErr, wantErr)
		}
		var gotValues, wantValues []string
		for v, err := range p.Values(FromJSON(data)).All() {
			if err != nil {
				gotErr = err
				break
			}
			gotValues = append(gotValues, v.String())
		}
		for v, err := range fallback.Values(FromJSON(data)).All() {
			if err != nil {
				wantErr = err
				break
			}
			wantValues = append(wantValues, v.String())
		}
		if !slices.Equal(gotValues, wantValues) || gotErr == nil || wantErr == nil || gotErr.Error() != wantErr.Error() {
			t.Errorf("%s All: values/error = %v/%v, stream = %v/%v", tt.query, gotValues, gotErr, wantValues, wantErr)
		}
	}
}

func TestByteSimpleErrorPrecedence(t *testing.T) {
	p := MustParse(`$.a`)
	fallback := *p
	fallback.plan.disableByte()
	for _, data := range [][]byte{
		[]byte(`{"a":{"n":1e400,"tail":}}`),
		[]byte(`{"a":{"n":1e400},"tail":}`),
		[]byte(`{"a":{"n":1e400,"x":1,"x":2}}`),
		[]byte(`{"a":{"n":1e400}}`),
	} {
		_, got := p.Values(FromJSON(data)).Collect()
		_, want := fallback.Values(FromJSON(data)).Collect()
		if got == nil || want == nil || got.Error() != want.Error() {
			t.Errorf("Values(%s) error = %v, stream error = %v", data, got, want)
		}
	}
}

func TestByteSimpleRawBorrowsInput(t *testing.T) {
	data := []byte(`{"a":[ 1 , {"b":2} ]}`)
	raw, err := MustParse(`$.a[1]`).Raw(FromJSON(data)).One()
	if err != nil {
		t.Fatal(err)
	}
	at := bytes.Index(data, raw)
	if at < 0 || &data[at] != &raw[0] || cap(raw) != len(raw) || string(raw) != `{"b":2}` {
		t.Fatalf("Raw = %q, offset %d, cap %d; want borrowed object text", raw, at, cap(raw))
	}
}

// TestByteSimpleExtendedAgainstStream checks the byte evaluator's extended
// selectors against the general token-stream path: filters, positive and
// negative slices, multiple and negative indexes, and name/index descendants.
func TestByteSimpleExtendedAgainstStream(t *testing.T) {
	docs := []string{
		`{"a":[{"id":1,"price":10,"tags":["x","y"]},{"id":2,"price":20,"tags":[]},null,3],"b":{"id":4,"price":5},"target":2,"":{"":0}}`,
		`[[{"id":"a"},{"id":"b"}],{"id":"c","nested":{"id":"d"}},"x"]`,
		`{"a":{"k1":{"v":1},"k2":{"v":2}},"a2":[0,1,2,3,4]}`,
		`{"\u0061":[{"\u0062":"first"},{"b":"second"}]}`,
	}
	queries := []string{
		`$.a[?@.price < 15].id`,
		`$.a[?@.price < 15 && @.id >= 1].id`,
		`$.a[?@.price >= 100 || @.id == 2].id`,
		`$.a[?!(@.id == 1)].id`,
		`$.a[?@.tags[*]].id`,
		`$.a[?length(@.tags) == 2].id`,
		`$.a[?@ == null]`,
		`$.b[?@.price == 5].id`,
		`$..id`,
		`$..[0]`,
		`$['a','b'].id`,
		`$['b','a'].id`,
		`$.a[*].tags[0]`,
		`$.a[*].tags[-1]`,
		`$.a[0:3].id`,
		`$.a[-2:].id`,
		`$.a[:-1].id`,
		`$.a[::2].id`,
		`$.a[-2].id`,
		`$.a[-1,0].id`,
		`$.a[0,-1]`,
		`$.a[2,1,0]`,
		`$.a[-5:-1:2].id`,
		`$.a[?@.tags[-1] == 'y'].id`,
		`$.a[?@.tags[0:1]].id`,
		`$..['id','nested']`,
		`$..[0,1]`,
		`$.a..id`,
	}
	tested := 0
	for _, doc := range docs {
		for _, query := range queries {
			p := MustParse(query)
			if !p.plan.byteEnabled() {
				continue
			}
			tested++
			fallback := *p
			fallback.plan.disableByte()
			source := func() Source { return FromJSON([]byte(doc)) }
			wantNodes := mustResult(fallback.Nodes(source()).Collect())
			wantValues := mustResult(fallback.Values(source()).Collect())
			wantRaw := mustResult(fallback.Raw(source()).Collect())
			checkResults(t, func() Results[Node] { return p.Nodes(source()) }, wantNodes)
			checkResults(t, func() Results[*Value] { return p.Values(source()) }, wantValues)
			checkResults(t, func() Results[jsontext.Value] { return p.Raw(source()) }, wantRaw)
		}
	}
	if tested == 0 {
		t.Fatal("no query exercised the byte evaluator")
	}
}

// TestByteSimpleTerminals checks early stopping on the extended byte path.
func TestByteSimpleTerminals(t *testing.T) {
	const doc = `{"a":[{"id":1},{"id":2},{"id":3}],"b":{"id":4}}`
	queries := []string{`$.a[?@.id > 0].id`, `$.a[-3:].id`, `$.a[1,0].id`, `$..id`, `$.a[0:2].id`}
	for _, query := range queries {
		p := MustParse(query)
		if !p.plan.byteEnabled() {
			t.Fatalf("%s did not use the byte path", query)
		}
		fallback := *p
		fallback.plan.disableByte()
		source := func() Source { return FromJSON([]byte(doc)) }
		for _, tt := range []struct {
			name string
			run  func(*Path) (any, error)
		}{
			{"FirstValues", func(p *Path) (any, error) {
				v, ok, err := p.Values(source()).First()
				return []any{v, ok}, err
			}},
			{"FirstRaw", func(p *Path) (any, error) {
				v, ok, err := p.Raw(source()).First()
				return []any{v, ok}, err
			}},
			{"OneValues", func(p *Path) (any, error) {
				v, err := p.Values(source()).One()
				return []any{v}, err
			}},
		} {
			got, gotErr := tt.run(p)
			want, wantErr := tt.run(&fallback)
			if (gotErr == nil) != (wantErr == nil) || gotErr != nil && gotErr.Error() != wantErr.Error() {
				t.Errorf("%s/%s error = %v, want %v", query, tt.name, gotErr, wantErr)
				continue
			}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("%s/%s = %v, want %v", query, tt.name, got, want)
			}
		}
	}
}

// TestByteSimpleKeptDecodingParity checks that the byte evaluator keeps,
// decodes and validates filter candidates and kept values exactly as the
// general streamer does: the same results, Raw text, and errors are expected
// for Nodes, Values and Raw, including errors in malformed or out-of-range
// numbers that only one path might decode.
func TestByteSimpleKeptDecodingParity(t *testing.T) {
	cases := []struct{ doc, query string }{
		// Raw text and borrowing of kept values followed by a direct tail.
		{`{"a":[{"id":"\u0061"},{"id":"\u0062"},{"id":"\u0063"}]}`, `$.a[0,1].id`},
		{`{"a":[{"id":"\u0061"},{"id":"\u0062"},{"id":"\u0063"}]}`, `$.a[1,0].id`},
		{`{"a":{"id":"\u0061"},"b":{"id":"\u0062"}}`, `$['b','a'].id`},
		{`{"a":[{"b":{"id":"\u0061"}},{"b":{"id":"\u0062"}}]}`, `$.a[0,1].b.id`},
		{`{"a":[{"id":1},{"id":2}]}`, `$.a[0,1]`},
		// Filter candidates are decoded like the streamer's projected or full
		// candidate, and a predicate error is reported as the streamer reports it.
		{`[1e400]`, `$[?@.v]`},
		{`[{"v":1},1e400]`, `$[?@.v]`},
		{`{"a":[{"ok":1,"bad":1e400}]}`, `$.a[?@.ok == 2]`},
		{`{"a":[{"ok":1,"bad":1e400}]}`, `$.a[?@.ok == 2].bad`},
		{`{"a":[{"ok":1,"bad":1e400}]}`, `$.a[?@.ok == 1].bad`},
		{`{"a":[{"ok":1,"":1e400}]}`, `$.a[?@.ok && @.ok].bad`},
		{`{"a":[{"ok":1,"v":1e400}]}`, `$.a[?@.ok == 2].v`},
		{`{"a":[{"ok":1,"v":"\u0061"}]}`, `$.a[?@.ok == 1].v`},
		{`{"a":[{"ok":1,"v":{"x":1e400,"y":2}}]}`, `$.a[?@.ok == 1].v.y`},
		{`{"a":[{"ok":1,"v":{"x":"\u0061","y":"\u0062"}}]}`, `$.a[?@.ok && @.ok].v.y`},
		// Negative-end slices and windows decode the same elements.
		{`{"a":[{"id":1},{"id":2},null,1e4003]}`, `$.a[:-1]`},
		{`{"a":[{"id":1,"x":1e400},{"id":2}]}`, `$.a[:-1].id`},
		{`{"a":[{"x":1e400,"v":2}]}`, `$.a[-1:]['v','w']`},
		{`{"a":[{"x":1e400,"v":2}]}`, `$.a[-1]['v','w']`},
		{`{"a":[{"bad":1e400},{"ok":1}]}`, `$.a[2,1,0]`},
		// Descendant subtrees are decoded and encoded compactly.
		{`{"a":{"id":"\u0061"},"b":{"id":"\u0062"}}`, `$..id`},
		{`{"a":{"id":"\u0061"},"b":{"id":"\u0062"}}`, `$['b','a']..id`},
		// Completion diagnostics match the general streamer.
		{`{"b":{"id":1},"t":}`, `$['b','a'].id`},
		{`{"a":{"x":1e400,"y":2}}`, `$.a.b`},
		{`{"a":[{"id":1,"v":"x"},{"id":2,"v":1e400[1,2]}]}`, `$.a[*].v`},
		{`{"a":[{"id":1,"v":"x"},{"id":2,"v":1e400[1,2]}]}`, `$.a[1].v`},
		{`{"a":[{"id":1,"v":"x"},{"id":2,"v":1e400+1}]}`, `$.a[1].v`},
	}
	for _, tc := range cases {
		p := MustParse(tc.query)
		if !p.plan.byteEnabled() {
			t.Fatalf("%s: query is not on the byte path", tc.query)
		}
		fallback := *p
		fallback.plan.disableByte()
		for _, kind := range []string{"nodes", "values", "raw", "first", "one", "all"} {
			run := func(pp *Path) (string, error) {
				source := func() Source { return FromJSON([]byte(tc.doc)) }
				var b strings.Builder
				switch kind {
				case "nodes":
					ns, err := pp.Nodes(source()).Collect()
					for _, n := range ns {
						fmt.Fprintf(&b, "%s@%s|", n.Value.AppendJSON(nil), nodePaths([]Node{n})[0])
					}
					return b.String(), err
				case "values":
					vs, err := pp.Values(source()).Collect()
					for _, v := range vs {
						fmt.Fprintf(&b, "%s|", v.AppendJSON(nil))
					}
					return b.String(), err
				case "raw":
					vs, err := pp.Raw(source()).Collect()
					for _, v := range vs {
						fmt.Fprintf(&b, "%s|", bytes.Clone(v))
					}
					return b.String(), err
				case "first":
					n, ok, err := pp.Nodes(source()).First()
					return fmt.Sprintf("%t:%s@%s", ok, n.Value.AppendJSON(nil), nodePaths([]Node{n})[0]), err
				case "one":
					v, err := pp.Values(source()).One()
					if err != nil {
						return "", err
					}
					return string(v.AppendJSON(nil)), nil
				default:
					var err error
					for v, e := range pp.Raw(source()).All() {
						if e != nil {
							err = e
							break
						}
						fmt.Fprintf(&b, "%s|", bytes.Clone(v))
					}
					return b.String(), err
				}
			}
			got, gotErr := run(p)
			want, wantErr := run(&fallback)
			if fuzzErrorClass(gotErr) != fuzzErrorClass(wantErr) ||
				gotErr != nil && wantErr != nil && gotErr.Error() != wantErr.Error() {
				t.Errorf("%s on %s %s: error = %v, stream error = %v", tc.query, tc.doc, kind, gotErr, wantErr)
				continue
			}
			if gotErr == nil && got != want {
				t.Errorf("%s on %s %s:\n got %s\nwant %s", tc.query, tc.doc, kind, got, want)
			}
		}
	}
}

// TestByteSimpleAllEarlyStopKept checks that a kept selector does not scan
// past the first result when All stops early: a malformed member after that
// result must not be observed, as with the general streamer.
func TestByteSimpleAllEarlyStopKept(t *testing.T) {
	for _, tc := range []struct{ doc, query string }{
		{`{"b":{"id":1},"t":}`, `$['b','a'].id`},
		{`{"a":[{"id":1}],"t":}`, `$.a[0,1].id`},
		{`{"a":[{"id":1}],"t":}`, `$.a[0].id`},
	} {
		first := func(byteEnabled bool) (string, error) {
			p := MustParse(tc.query)
			if byteEnabled {
				p.plan.prefix |= planByteEnabled
			} else {
				p.plan.disableByte()
			}
			for v, err := range p.Nodes(FromJSON([]byte(tc.doc))).All() {
				if err != nil {
					return "", err
				}
				return v.Value.String(), nil
			}
			return "", nil
		}
		got, gotErr := first(true)
		want, wantErr := first(false)
		if got != want || gotErr != wantErr || (gotErr != nil && gotErr.Error() != wantErr.Error()) {
			t.Errorf("%s on %s: All early stop = %q, %v; want %q, %v", tc.query, tc.doc, got, gotErr, want, wantErr)
		}
	}
}
