package jsonpath

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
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
		{`$..a`, false},
		{`$.a[-1]`, false},
		{`$.a[0,1]`, false},
		{`$.a[0:1]`, false},
		{`$.a[?@.b]`, false},
	} {
		if got := MustParse(tt.query).byteSimple; got != tt.want {
			t.Errorf("%s: byteSimple = %t, want %t", tt.query, got, tt.want)
		}
	}
}

func TestByteSelectorCapabilityCoverage(t *testing.T) {
	// Keep this inventory and the type switch exhaustive when adding a selector.
	// Registering a type without updating either check fails this test.
	selectors := []selector{
		&nameSelector{}, wildcardSelector{}, &indexSelector{}, &sliceSelector{}, &filterSelector{},
	}
	if len(selectors) != len(byteSelectorCapabilities) {
		t.Fatalf("selector inventory has %d types, capability table has %d", len(selectors), len(byteSelectorCapabilities))
	}
	for _, sel := range selectors {
		typ := reflect.TypeOf(sel)
		got, registered := byteSelectorCapabilities[typ]
		if !registered {
			t.Errorf("%v is not registered", typ)
			continue
		}
		var want byteSelectorCapability
		switch sel.(type) {
		case *nameSelector:
			want = byteSelectorName
		case wildcardSelector:
			want = byteSelectorWildcard
		case *indexSelector:
			want = byteSelectorIndex
		case *sliceSelector, *filterSelector:
			want = byteSelectorUnsupported
		default:
			t.Fatalf("type switch does not cover %T", sel)
		}
		if got != want {
			t.Errorf("%v capability = %v, want %v", typ, got, want)
		}
	}
}

func TestByteSimpleAgainstStream(t *testing.T) {
	docs := []string{
		`{"a":[{"b":[0,"x"]},{"b":[]},null,{"b":[2]}],"other":{"a":true},"tail":42}`,
		`{"\u0061":[{"b":"first"},{"\u0062":"second"}],"é":{"~/":"value"},"":{"":0}}`,
		`[[0,1],[2,[3]],{"a":[4]},5]`,
	}
	queries := []string{
		`$.a[*].b[0]`, `$.a[*].missing.deep`, `$.other.a`, `$.tail`, `$.none`,
		`$['é']['~/']`, `$['']['']`, `$[0][1]`, `$[1][1][0]`, `$[*].a[0]`, `$.*`,
	}
	for _, doc := range docs {
		for _, query := range queries {
			p := MustParse(query)
			if !p.byteSimple {
				continue
			}
			fallback := *p
			fallback.byteSimple = false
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
	fallback.byteSimple = false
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
		fallback.byteSimple = false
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
	fallback.byteSimple = false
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
