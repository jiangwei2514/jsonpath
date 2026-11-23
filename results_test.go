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
	"sync"
	"testing"
	"testing/iotest"
)

func checkDuplicateNameError(t *testing.T, err error, want *jsontext.SyntacticError) {
	t.Helper()
	var got *jsontext.SyntacticError
	if !errors.Is(err, jsontext.ErrDuplicateName) || !errors.As(err, &got) {
		t.Fatalf("error = %v, want duplicate-name *jsontext.SyntacticError", err)
	}
	if got.JSONPointer != want.JSONPointer || got.ByteOffset != want.ByteOffset {
		t.Errorf("duplicate location = %q at %d, want %q at %d", got.JSONPointer, got.ByteOffset, want.JSONPointer, want.ByteOffset)
	}
}

func checkDuplicateNameResults[T Node | *Value | jsontext.Value](t *testing.T, makeResults func() Results[T], want *jsontext.SyntacticError) {
	t.Helper()
	_, err := makeResults().Collect()
	checkDuplicateNameError(t, err, want)
	_, err = makeResults().One()
	checkDuplicateNameError(t, err, want)
	_, _, err = makeResults().First()
	checkDuplicateNameError(t, err, want)
	var allErr error
	for _, err := range makeResults().All() {
		if err != nil {
			allErr = err
		}
	}
	checkDuplicateNameError(t, allErr, want)
}

func TestDuplicateNameLocations(t *testing.T) {
	for _, tc := range []struct {
		doc, pointer string
	}{
		{`{"outer":{"x":1,"x":2}}`, "/outer/x"},
		{`{"outer":[{"x":1,"x":2}]}`, "/outer/0/x"},
		{`{"~/":{"a/b":1,"a\u002fb":2}}`, "/~0~1/a~1b"},
		{`{"outer":[` + wideObject(68, true) + `]}`, "/outer/0/k0"},
		{" \n\t{\"previous\":0,\"é/~\":[0,{\"x\":1,\"\\u0078\":2}]}", "/é~1~0/1/x"},
		{`{"previous":"` + strings.Repeat("z", 8192) + `","outer":[{"a/b":1,"a\u002fb":2}]}`, "/outer/0/a~1b"},
		{`{"outer":{"\u0000":1,"\u0000":2}}`, "/outer/\x00"},
		{`{"outer":{"":1,"":2}}`, "/outer/"},
	} {
		t.Run(tc.pointer, func(t *testing.T) {
			data := []byte(tc.doc)
			_, err := jsontext.NewDecoder(bytes.NewReader(data)).ReadValue()
			var want *jsontext.SyntacticError
			if !errors.As(err, &want) || want.JSONPointer != jsontext.Pointer(tc.pointer) || want.ByteOffset <= 0 {
				t.Fatalf("reference duplicate error = %v", err)
			}
			for _, opts := range [][]jsontext.Options{nil, {jsontext.AllowDuplicateNames(false)}, {jsontext.AllowInvalidUTF8(true)}} {
				_, err := ParseJSON(data, opts...)
				checkDuplicateNameError(t, err, want)
				_, err = ReadJSON(bytes.NewReader(data), opts...)
				checkDuplicateNameError(t, err, want)
				_, err = ReadJSON(iotest.OneByteReader(bytes.NewReader(data)), opts...)
				checkDuplicateNameError(t, err, want)
				_, err = DecodeValue(jsontext.NewDecoder(iotest.OneByteReader(bytes.NewReader(data)), opts...))
				checkDuplicateNameError(t, err, want)
				p := MustParse(`$`)
				for _, source := range []struct {
					name string
					make func() Source
				}{
					{"JSON", func() Source { return FromJSON(data, opts...) }},
					{"Reader", func() Source { return FromReader(bytes.NewReader(data), opts...) }},
					{"Decoder", func() Source { return FromDecoder(jsontext.NewDecoder(bytes.NewReader(data), opts...)) }},
					{"OneByteReader", func() Source { return FromReader(iotest.OneByteReader(bytes.NewReader(data)), opts...) }},
				} {
					t.Run(source.name, func(t *testing.T) {
						checkDuplicateNameResults(t, func() Results[Node] { return p.Nodes(source.make()) }, want)
						checkDuplicateNameResults(t, func() Results[*Value] { return p.Values(source.make()) }, want)
						checkDuplicateNameResults(t, func() Results[jsontext.Value] { return p.Raw(source.make()) }, want)
					})
				}
			}
		})
	}
}

func TestDuplicateNameBufferedLocations(t *testing.T) {
	for _, tc := range []struct {
		name, doc      string
		values, tokens int
	}{
		{"Nested", " \n{\"before\":\"é\",\"~/\":[true,{\"outer\":{\"x\":1,\"\\u0078\":2}}],\"tail\":3}", 0, 6},
		{"Consecutive", "{\"before\":1} \n {\"outer\":{\"x\":1,\"x\":2}}", 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prefix := func(dec *jsontext.Decoder) {
				for range tc.values {
					if _, err := dec.ReadValue(); err != nil {
						t.Fatal(err)
					}
				}
				for range tc.tokens {
					if _, err := dec.ReadToken(); err != nil {
						t.Fatal(err)
					}
				}
			}
			ref := jsontext.NewDecoder(strings.NewReader(tc.doc))
			prefix(ref)
			_, err := ref.ReadValue()
			var want *jsontext.SyntacticError
			if !errors.As(err, &want) || !errors.Is(err, jsontext.ErrDuplicateName) {
				t.Fatalf("reference error = %v", err)
			}
			dec, checkNames := newDecoder(bytes.NewBufferString(tc.doc), nil)
			if !checkNames {
				t.Fatal("default decoder did not delegate duplicate name checking")
			}
			prefix(dec)
			_, err = decodeValue(dec, checkNames, true)
			checkDuplicateNameError(t, err, want)
		})
	}
}

func TestDecodeValueErrors(t *testing.T) {
	t.Run("Nil", func(t *testing.T) {
		if v, err := DecodeValue(nil); v != nil || !errors.Is(err, ErrNilInput) {
			t.Errorf("DecodeValue(nil) = %v, %v; want nil, ErrNilInput", v, err)
		}
	})
	for _, tc := range []struct {
		name, input string
		want        error
	}{
		{"Empty", "", io.EOF},
		{"Whitespace", " \n\t ", io.EOF},
		{"IncompleteArray", `[1,`, io.ErrUnexpectedEOF},
		{"IncompleteObject", `{"a":`, io.ErrUnexpectedEOF},
		{"IncompleteString", `"abc`, io.ErrUnexpectedEOF},
		{"IncompleteNumber", `1e`, io.ErrUnexpectedEOF},
		{"IncompleteLiteral", `tru`, io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dec := jsontext.NewDecoder(iotest.OneByteReader(strings.NewReader(tc.input)))
			if v, err := DecodeValue(dec); v != nil || !errors.Is(err, tc.want) {
				t.Fatalf("DecodeValue(%q) = %v, %v; want nil, %v", tc.input, v, err, tc.want)
			}
			if tc.want == io.EOF {
				if v, err := DecodeValue(dec); v != nil || err != io.EOF {
					t.Errorf("DecodeValue after EOF = %v, %v; want nil, io.EOF", v, err)
				}
				if _, err := ParseJSON([]byte(tc.input)); !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Errorf("ParseJSON(%q) error = %v; want io.ErrUnexpectedEOF", tc.input, err)
				}
				if _, err := ReadJSON(strings.NewReader(tc.input)); !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Errorf("ReadJSON(%q) error = %v; want io.ErrUnexpectedEOF", tc.input, err)
				}
			}
		})
	}
	t.Run("Syntax", func(t *testing.T) {
		v, err := DecodeValue(jsontext.NewDecoder(strings.NewReader(`?`)))
		var syntaxErr *jsontext.SyntacticError
		if v != nil || !errors.As(err, &syntaxErr) {
			t.Errorf("DecodeValue(?) = %v, %v; want nil, *jsontext.SyntacticError", v, err)
		}
	})
	t.Run("ReadError", func(t *testing.T) {
		want := errors.New("read failure")
		v, err := DecodeValue(jsontext.NewDecoder(iotest.ErrReader(want)))
		if v != nil || !errors.Is(err, want) {
			t.Errorf("DecodeValue = %v, %v; want nil, %v", v, err, want)
		}
	})
}

func TestDecodeValueConsecutive(t *testing.T) {
	want := []string{`{"a":[1]}`, `[2,"é"]`, `"text"`, `3`, `true`, `false`, `null`}
	input := strings.Join(want, " \n ") + " \n\t"
	for name, r := range map[string]io.Reader{
		"Buffer":        bytes.NewBufferString(input),
		"OneByteReader": iotest.OneByteReader(strings.NewReader(input)),
	} {
		t.Run(name, func(t *testing.T) {
			dec := jsontext.NewDecoder(r)
			var values []*Value
			for i, text := range want {
				v, err := DecodeValue(dec)
				if err != nil || v == nil || v.String() != text {
					t.Fatalf("value %d = %v, %v; want %s, nil", i, v, err, text)
				}
				values = append(values, v)
			}
			if v, err := DecodeValue(dec); v != nil || err != io.EOF {
				t.Errorf("DecodeValue after last value = %v, %v; want nil, io.EOF", v, err)
			}
			for i, v := range values {
				if v.String() != want[i] {
					t.Errorf("retained value %d changed to %s; want %s", i, v, want[i])
				}
			}
		})
	}
}

func TestDecodeValueNested(t *testing.T) {
	dec := jsontext.NewDecoder(iotest.OneByteReader(strings.NewReader(`[{"a":1},[2,3],null] {"tail":4}`)))
	if tok, err := dec.ReadToken(); err != nil || tok.Kind() != jsontext.KindBeginArray {
		t.Fatalf("opening token = %v, %v; want [, nil", tok, err)
	}
	for _, want := range []string{`{"a":1}`, `[2,3]`, `null`} {
		if v, err := DecodeValue(dec); err != nil || v == nil || v.String() != want {
			t.Fatalf("nested value = %v, %v; want %s, nil", v, err, want)
		}
	}
	if tok, err := dec.ReadToken(); err != nil || tok.Kind() != jsontext.KindEndArray {
		t.Fatalf("closing token = %v, %v; want ], nil", tok, err)
	}
	if v, err := DecodeValue(dec); err != nil || v == nil || v.String() != `{"tail":4}` {
		t.Fatalf("next value = %v, %v; want {\"tail\":4}, nil", v, err)
	}
	if v, err := DecodeValue(dec); v != nil || err != io.EOF {
		t.Errorf("DecodeValue after last value = %v, %v; want nil, io.EOF", v, err)
	}

	dec = jsontext.NewDecoder(strings.NewReader(`[`))
	if _, err := dec.ReadToken(); err != nil {
		t.Fatal(err)
	}
	if v, err := DecodeValue(dec); v != nil || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("DecodeValue in incomplete array = %v, %v; want nil, io.ErrUnexpectedEOF", v, err)
	}
}

func TestDecodeValueOptions(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		opts        jsontext.Options
		want        string
	}{
		{"DuplicateNames", `{"a":1,"a":2}`, jsontext.AllowDuplicateNames(true), `{"a":1,"a":2}`},
		{"InvalidUTF8", "\"\xff\"", jsontext.AllowInvalidUTF8(true), "\"\ufffd\""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dec := jsontext.NewDecoder(strings.NewReader(tc.input), tc.opts)
			if v, err := DecodeValue(dec); err != nil || v == nil || v.String() != tc.want {
				t.Errorf("DecodeValue = %v, %v; want %s, nil", v, err, tc.want)
			}
		})
	}
}

func TestReadJSONDuplicateStopsAtName(t *testing.T) {
	prefix := `{"outer":{"x":1,"x"`
	data := []byte(prefix + `:"` + strings.Repeat("z", 8192) + `"}}`)
	_, err := jsontext.NewDecoder(bytes.NewReader(data)).ReadValue()
	var want *jsontext.SyntacticError
	if !errors.As(err, &want) || !errors.Is(err, jsontext.ErrDuplicateName) {
		t.Fatalf("reference error = %v", err)
	}
	r := &countingReader{r: iotest.OneByteReader(bytes.NewReader(data))}
	_, err = ReadJSON(r)
	checkDuplicateNameError(t, err, want)
	if r.n > len(prefix)+1 {
		t.Fatalf("ReadJSON read %d bytes after detecting a duplicate at %d", r.n, len(prefix))
	}
}

func resultText[T Node | *Value | jsontext.Value](t *testing.T, result T) string {
	t.Helper()
	switch v := any(result).(type) {
	case Node:
		return v.NormalizedPath() + " " + string(v.Pointer()) + " " + v.Value.String()
	case *Value:
		return v.String()
	case jsontext.Value:
		return mustParseJSON(t, v).String()
	}
	panic("unreachable")
}

func checkResults[T Node | *Value | jsontext.Value](t *testing.T, makeResults func() Results[T], want []T) {
	t.Helper()
	got, err := makeResults().Collect()
	if err != nil || len(got) != len(want) {
		t.Fatalf("Collect: got %d results, %v; want %d", len(got), err, len(want))
	}
	for i := range got {
		if g, w := resultText(t, got[i]), resultText(t, want[i]); g != w {
			t.Fatalf("Collect[%d] = %s, want %s", i, g, w)
		}
	}
	n := 0
	for v, err := range makeResults().All() {
		if err != nil || n >= len(want) {
			t.Fatalf("All[%d]: error = %v, want %d results", n, err, len(want))
		}
		if g, w := resultText(t, v), resultText(t, want[n]); g != w {
			t.Fatalf("All[%d] = %s, want %s", n, g, w)
		}
		n++
	}
	if n != len(want) {
		t.Fatalf("All: got %d results, want %d", n, len(want))
	}
	v, ok, err := makeResults().First()
	if err != nil || ok != (len(want) > 0) {
		t.Fatalf("First: found = %t, error = %v", ok, err)
	}
	if ok {
		if g, w := resultText(t, v), resultText(t, want[0]); g != w {
			t.Fatalf("First = %s, want %s", g, w)
		}
	} else if !reflect.ValueOf(&v).Elem().IsZero() {
		t.Fatalf("First: nonzero absent result %v", v)
	}
	v, err = makeResults().One()
	var wantErr error
	switch len(want) {
	case 0:
		wantErr = ErrNoMatch
	case 1:
		if err == nil && resultText(t, v) != resultText(t, want[0]) {
			t.Fatalf("One = %v, want %v", v, want[0])
		}
	default:
		wantErr = ErrMultipleMatches
	}
	if err != wantErr {
		t.Fatalf("One: error = %v, want %v", err, wantErr)
	}
	if err != nil && !reflect.ValueOf(&v).Elem().IsZero() {
		t.Fatalf("One: nonzero error result %v", v)
	}
}

func checkResultMatrix(t *testing.T, p *Path, data []byte, root *Value) {
	t.Helper()
	nodes := mustResult(p.Nodes(FromValue(root)).Collect())
	values := mustResult(p.Values(FromValue(root)).Collect())
	raw := mustResult(p.Raw(FromValue(root)).Collect())
	for _, input := range []struct {
		name string
		make func() Source
	}{
		{"Value", func() Source { return FromValue(root) }},
		{"JSON", func() Source { return FromJSON(data) }},
		{"Reader", func() Source { return FromReader(iotest.OneByteReader(bytes.NewReader(data))) }},
		{"Decoder", func() Source { return FromDecoder(jsontext.NewDecoder(iotest.OneByteReader(bytes.NewReader(data)))) }},
	} {
		t.Run(input.name, func(t *testing.T) {
			checkResults(t, func() Results[Node] { return p.Nodes(input.make()) }, nodes)
			checkResults(t, func() Results[*Value] { return p.Values(input.make()) }, values)
			checkResults(t, func() Results[jsontext.Value] { return p.Raw(input.make()) }, raw)
		})
	}
}

func TestResultsNilSource(t *testing.T) {
	p := MustParse(`$`)
	for _, src := range []Source{{}, FromValue(nil)} {
		checkResults(t, func() Results[Node] { return p.Nodes(src) }, nil)
		checkResults(t, func() Results[*Value] { return p.Values(src) }, nil)
		checkResults(t, func() Results[jsontext.Value] { return p.Raw(src) }, nil)
	}
}

func checkResultErrors[T Node | *Value | jsontext.Value](t *testing.T, selectResults func(Source) Results[T]) {
	t.Helper()
	const malformed = `{"a":[1,2],"tail":}`
	for _, input := range []struct {
		name string
		make func() Source
	}{
		{"JSON", func() Source { return FromJSON([]byte(malformed)) }},
		{"Reader", func() Source { return FromReader(strings.NewReader(malformed)) }},
		{"Decoder", func() Source { return FromDecoder(jsontext.NewDecoder(strings.NewReader(malformed))) }},
	} {
		t.Run(input.name, func(t *testing.T) {
			got, err := selectResults(input.make()).Collect()
			if got != nil || err == nil {
				t.Fatalf("Collect = %v, %v; want nil and input error", got, err)
			}
			var syntax *jsontext.SyntacticError
			if !errors.As(err, &syntax) || !strings.HasPrefix(err.Error(), "jsonpath: invalid JSON document: ") {
				t.Fatalf("Collect error = %v; want wrapped syntax error", err)
			}
			count, errorsSeen := 0, 0
			for v, err := range selectResults(input.make()).All() {
				if errorsSeen > 0 {
					t.Fatal("All yielded after an error")
				}
				if err != nil {
					errorsSeen++
					if !reflect.ValueOf(&v).Elem().IsZero() {
						t.Fatal("All yielded nonzero error result")
					}
				} else {
					count++
				}
			}
			if count != 2 || errorsSeen != 1 {
				t.Fatalf("All: %d results, %d errors", count, errorsSeen)
			}
			v, ok, err := selectResults(input.make()).First()
			if input.name == "Reader" {
				if !ok || err != nil {
					t.Fatalf("Reader First: %v, %v", ok, err)
				}
			} else if ok || !errors.As(err, &syntax) || !reflect.ValueOf(&v).Elem().IsZero() {
				t.Fatalf("First did not report cleanup error: %v, %v, %v", v, ok, err)
			}
			v, err = selectResults(input.make()).One()
			if input.name == "Reader" {
				if err != ErrMultipleMatches {
					t.Fatalf("Reader One: %v", err)
				}
			} else if !errors.As(err, &syntax) {
				t.Fatalf("One did not prioritize input error: %v", err)
			}
			if !reflect.ValueOf(&v).Elem().IsZero() {
				t.Fatal("One returned nonzero error result")
			}
		})
	}
	for _, data := range []string{`{"a":[],"tail":}`, `{"a":[1],"tail":}`, `{"a":[1,],"tail":true}`} {
		for _, src := range []Source{
			FromJSON([]byte(data)),
			FromReader(iotest.OneByteReader(strings.NewReader(data))),
			FromDecoder(jsontext.NewDecoder(iotest.OneByteReader(strings.NewReader(data)))),
		} {
			v, err := selectResults(src).One()
			var syntax *jsontext.SyntacticError
			if !errors.As(err, &syntax) || !reflect.ValueOf(&v).Elem().IsZero() {
				t.Fatalf("One(%s) = %v, %v; want zero and input error", data, v, err)
			}
		}
	}
	for _, data := range []string{`{"a":[1]} {}`, `{"a":[1,2]} {}`, `{"a":[] } {}`} {
		if _, _, err := selectResults(FromJSON([]byte(data))).First(); !errors.Is(err, ErrTrailingData) {
			t.Fatalf("First(%s): %v, want trailing input error", data, err)
		}
		if _, err := selectResults(FromJSON([]byte(data))).One(); !errors.Is(err, ErrTrailingData) {
			t.Fatalf("One(%s): %v, want trailing input error", data, err)
		}
	}
	injected := errors.New("reader failed")
	src := FromReader(io.MultiReader(strings.NewReader(`{"a":[1],"tail":`), iotest.ErrReader(injected)))
	if _, err := selectResults(src).Collect(); !errors.Is(err, injected) {
		t.Fatalf("lost reader error: %v", err)
	}
	calls := 0
	selectResults(FromJSON([]byte(malformed))).All()(func(T, error) bool {
		calls++
		return false
	})
	if calls != 1 {
		t.Fatalf("All ignored early stop: %d calls", calls)
	}
}

func TestResultsErrors(t *testing.T) {
	p := MustParse(`$.a[*]`)
	t.Run("Nodes", func(t *testing.T) { checkResultErrors(t, p.Nodes) })
	t.Run("Values", func(t *testing.T) { checkResultErrors(t, p.Values) })
	t.Run("Raw", func(t *testing.T) { checkResultErrors(t, p.Raw) })
}

func TestResultsRawRetention(t *testing.T) {
	first := `"first\u0020value"`
	data := []byte(`[` + first + `,"` + strings.Repeat("x", 1<<16) + `",{"last":true}]`)
	p := MustParse(`$[*]`)
	for _, decoder := range []bool{false, true} {
		makeSource := func() (Source, *jsontext.Decoder) {
			r := iotest.OneByteReader(bytes.NewReader(data))
			if decoder {
				dec := jsontext.NewDecoder(io.MultiReader(r, strings.NewReader(` {"next":true}`)))
				return FromDecoder(dec), dec
			}
			return FromReader(r), nil
		}
		for _, terminal := range []string{"Collect", "First", "One"} {
			t.Run(fmt.Sprintf("decoder=%t/%s", decoder, terminal), func(t *testing.T) {
				src, dec := makeSource()
				var raw jsontext.Value
				switch terminal {
				case "Collect":
					vals := mustResult(p.Raw(src).Collect())
					if len(vals) != 3 {
						t.Fatalf("got %d results", len(vals))
					}
					raw = vals[0]
				case "First":
					var ok bool
					var err error
					raw, ok, err = p.Raw(src).First()
					if !ok || err != nil {
						t.Fatalf("First: %v, %v", ok, err)
					}
				case "One":
					raw = mustResult(MustParse(`$[0]`).Raw(src).One())
				}
				if dec != nil {
					if next, err := dec.ReadValue(); err != nil || string(next) != `{"next":true}` {
						t.Fatalf("next value = %s, %v", next, err)
					}
				}
				if string(raw) != first {
					t.Fatalf("retained raw = %s, want %s", raw, first)
				}
			})
		}
	}
	for _, query := range []string{`$[0]`, `$[-3]`} {
		for _, terminal := range []string{"Collect", "One", "First"} {
			t.Run("JSON/"+query+"/"+terminal, func(t *testing.T) {
				results := MustParse(query).Raw(FromJSON(data))
				var raw jsontext.Value
				switch terminal {
				case "Collect":
					values := mustResult(results.Collect())
					if len(values) != 1 {
						t.Fatalf("Collect returned %d results, want 1", len(values))
					}
					raw = values[0]
				case "One":
					raw = mustResult(results.One())
				case "First":
					var ok bool
					var err error
					raw, ok, err = results.First()
					if !ok || err != nil {
						t.Fatalf("First: %v, %v", ok, err)
					}
				}
				if string(raw) != first || &raw[0] != &data[1] || cap(raw) != len(raw) {
					t.Fatalf("JSON %s did not preserve borrowed text: %s", terminal, raw)
				}
				detached := bytes.Clone(raw)
				detached[1] = 'F'
				if string(raw) != first {
					t.Fatal("cloned Raw result still shares input storage")
				}
			})
		}
	}
}

func TestResultsSourceReuse(t *testing.T) {
	p := MustParse(`$[*]`)
	r := &countingReader{r: strings.NewReader(`[1,2]`)}
	results := p.Values(FromReader(r))
	if r.n != 0 {
		t.Fatal("constructing Results consumed input")
	}
	if got := mustResult(results.Collect()); len(got) != 2 {
		t.Fatal(got)
	}
	if _, err := results.Collect(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal(err)
	}

	dec := jsontext.NewDecoder(strings.NewReader(`[1,2] [3] []`))
	results = p.Values(FromDecoder(dec))
	copied := results
	if _, ok, err := results.First(); !ok || err != nil {
		t.Fatalf("First: %v, %v", ok, err)
	}
	if v, err := copied.One(); err != nil || v.String() != "3" {
		t.Fatalf("copied One: %v, %v", v, err)
	}
	if _, err := results.One(); err != ErrNoMatch {
		t.Fatal(err)
	}

	data := []byte(`[1,2]`)
	for _, src := range []Source{FromValue(mustParseJSON(t, data)), FromJSON(data)} {
		results := p.Values(src)
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() {
				got, err := results.Collect()
				if err != nil || Array(got...).String() != "[1,2]" {
					t.Errorf("replay: %v, %v", got, err)
				}
			})
		}
		wg.Wait()
	}
}

func TestResultsSourceOptions(t *testing.T) {
	data := []byte(`{"a":1,"a":2}`)
	for _, reader := range []bool{false, true} {
		opts := []jsontext.Options{jsontext.AllowDuplicateNames(true)}
		src := FromJSON(data, opts...)
		if reader {
			src = FromReader(bytes.NewReader(data), opts...)
		}
		opts[0] = jsontext.AllowDuplicateNames(false)
		if v, err := MustParse(`$.a`).Values(src).One(); err != nil || v.String() != "1" {
			t.Fatalf("options were not copied: %v, %v", v, err)
		}
	}
	for _, query := range []string{`$.keep`, `$.keep[*]`} {
		data := []byte(`{"keep":[1,2],"drop":1e400}`)
		if _, _, err := MustParse(query).Values(FromJSON(data)).First(); err != nil {
			t.Fatal(err)
		}
	}
	if raw, err := MustParse(`$`).Raw(FromJSON([]byte(`1e400`))).One(); err != nil || string(raw) != "1e400" {
		t.Fatalf("direct raw number: %s, %v", raw, err)
	}
}

func TestResultsEarlyStop(t *testing.T) {
	calls := 0
	parser := NewParser()
	if err := parser.Register(&Function[bool]{Name: "seen", Params: []Type{ValueType}, Func: func(Args) bool { calls++; return true }}); err != nil {
		t.Fatal(err)
	}
	p := parser.MustParse(`$[?seen(@)]`)
	data := []byte(`[1,2,3,4]`)
	root := mustParseJSON(t, data)
	for _, src := range []Source{FromValue(root), FromJSON(data)} {
		for _, output := range []string{"Nodes", "Values", "Raw"} {
			for _, one := range []bool{false, true} {
				calls = 0
				switch output {
				case "Nodes":
					if one {
						p.Nodes(src).One()
					} else {
						p.Nodes(src).First()
					}
				case "Values":
					if one {
						p.Values(src).One()
					} else {
						p.Values(src).First()
					}
				case "Raw":
					if one {
						p.Raw(src).One()
					} else {
						p.Raw(src).First()
					}
				}
				want := 1
				if one {
					want = 2
				}
				if calls != want {
					t.Fatalf("%s/One=%t: calls = %d, want %d", output, one, calls, want)
				}
			}
		}
	}
	for _, one := range []bool{false, true} {
		r := &countingReader{r: strings.NewReader(`{"a":[1,2],"pad":"` + strings.Repeat("x", 1<<20) + `"}`)}
		results := MustParse(`$.a[*]`).Values(FromReader(r))
		if one {
			results.One()
		} else {
			results.First()
		}
		if r.n > 1<<16 {
			t.Fatalf("early stop read %d bytes", r.n)
		}
	}
}

func TestResultsDecoderNestedTerminals(t *testing.T) {
	for _, terminal := range []string{"Collect", "First", "One"} {
		dec := jsontext.NewDecoder(strings.NewReader(`{"data":[1,2],"tail":true}`))
		dec.ReadToken()
		dec.ReadToken()
		results := MustParse(`$[*]`).Nodes(FromDecoder(dec))
		switch terminal {
		case "Collect":
			nodes, err := results.Collect()
			if err != nil || len(nodes) != 2 || nodes[1].NormalizedPath() != "$[1]" {
				t.Fatalf("Collect: %v, %v", nodes, err)
			}
		case "First":
			n, ok, err := results.First()
			if !ok || err != nil || n.NormalizedPath() != "$[0]" {
				t.Fatalf("First: %v, %v, %v", n, ok, err)
			}
		case "One":
			if _, err := results.One(); err != ErrMultipleMatches {
				t.Fatal(err)
			}
		}
		if tok, err := dec.ReadToken(); err != nil || tok.String() != "tail" {
			t.Fatalf("%s: next token = %v, %v", terminal, tok, err)
		}
		if raw, err := dec.ReadValue(); err != nil || string(raw) != "true" {
			t.Fatalf("%s: next value = %s, %v", terminal, raw, err)
		}
	}
}

func TestResultsValueFirstAllocs(t *testing.T) {
	root := Array(Int(1), Int(2))
	p := MustParse(`$[0]`)
	for _, one := range []bool{false, true} {
		allocs := testing.AllocsPerRun(100, func() {
			if one {
				if v, err := p.Values(FromValue(root)).One(); err != nil || v == nil {
					t.Fatal(err)
				}
			} else if v, ok, err := p.Values(FromValue(root)).First(); err != nil || !ok || v == nil {
				t.Fatal(err)
			}
		})
		if allocs != 0 {
			t.Fatalf("One=%t: %v allocations, want zero", one, allocs)
		}
	}
}

func TestResultsRawRoot(t *testing.T) {
	data := []byte(`{"number":1e400, "text":"a\u0020b"}`)
	p := MustParse(`$`)
	for _, input := range []struct {
		name string
		make func() Source
	}{
		{"JSON", func() Source { return FromJSON(data) }},
		{"Reader", func() Source { return FromReader(iotest.OneByteReader(bytes.NewReader(data))) }},
		{"Decoder", func() Source { return FromDecoder(jsontext.NewDecoder(iotest.OneByteReader(bytes.NewReader(data)))) }},
	} {
		t.Run(input.name, func(t *testing.T) {
			for _, terminal := range []string{"Collect", "One", "First", "All"} {
				t.Run(terminal, func(t *testing.T) {
					results := p.Raw(input.make())
					var raw jsontext.Value
					switch terminal {
					case "Collect":
						values, err := results.Collect()
						if err != nil || len(values) != 1 {
							t.Fatalf("Collect = %v, %v", values, err)
						}
						raw = values[0]
					case "One":
						raw = mustResult(results.One())
					case "First":
						var ok bool
						var err error
						raw, ok, err = results.First()
						if !ok || err != nil {
							t.Fatalf("First: %v, %v", ok, err)
						}
					case "All":
						count := 0
						for value, err := range results.All() {
							if err != nil {
								t.Fatal(err)
							}
							raw = bytes.Clone(value)
							count++
						}
						if count != 1 {
							t.Fatalf("All yielded %d results, want 1", count)
						}
					}
					if !bytes.Equal(raw, data) {
						t.Fatalf("Raw did not preserve root text: %s", raw)
					}
				})
			}
			if _, err := p.Values(input.make()).One(); !errors.Is(err, ErrNumberOutOfRange) {
				t.Fatalf("Values One error = %v, want ErrNumberOutOfRange", err)
			}
			if _, err := p.Nodes(input.make()).One(); !errors.Is(err, ErrNumberOutOfRange) {
				t.Fatalf("Nodes One error = %v, want ErrNumberOutOfRange", err)
			}
		})
	}
}

func TestResultsRawAllRetention(t *testing.T) {
	first := `"first\u0020value"`
	data := []byte(`[{"v":` + first + `},{"v":"` + strings.Repeat("x", 1<<16) + `"}]`)
	for _, query := range []string{`$[*].v`, `$..v`} {
		for _, stop := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stop=%t", query, stop), func(t *testing.T) {
				dec := jsontext.NewDecoder(io.MultiReader(
					iotest.OneByteReader(bytes.NewReader(data)),
					strings.NewReader(` {"next":true}`),
				))
				var retained []jsontext.Value
				for raw, err := range MustParse(query).Raw(FromDecoder(dec)).All() {
					if err != nil {
						t.Fatal(err)
					}
					retained = append(retained, bytes.Clone(raw))
					if stop {
						break
					}
				}
				want := 2
				if stop {
					want = 1
				}
				if len(retained) != want {
					t.Fatalf("All yielded %d results, want %d", len(retained), want)
				}
				if next, err := dec.ReadValue(); err != nil || string(next) != `{"next":true}` {
					t.Fatalf("next value = %s, %v", next, err)
				}
				wantFirst := first
				if query == `$..v` {
					wantFirst = `"first value"`
				}
				if string(retained[0]) != wantFirst {
					t.Fatalf("retained Raw = %s, want %s", retained[0], wantFirst)
				}
			})
		}
	}
}

func TestResultsPathAPI(t *testing.T) {
	typ := reflect.TypeFor[*Path]()
	var names []string
	for i := range typ.NumMethod() {
		names = append(names, typ.Method(i).Name)
	}
	if want := []string{"IsSingular", "Nodes", "Raw", "String", "Values"}; !slices.Equal(names, want) {
		t.Fatalf("Path methods = %v, want %v", names, want)
	}
}
