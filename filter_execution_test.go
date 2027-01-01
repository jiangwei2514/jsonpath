package jsonpath

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

// runFilterCase evaluates query on every source and output and compares it to
// the same plan with the simple-predicate fast path disabled (and to the
// in-memory reference when the document has no decode error).
func runFilterCase(t *testing.T, doc, query string, opts ...jsontext.Options) {
	t.Helper()
	p := MustParse(query)
	root, parseErr := DecodeValue(jsontext.NewDecoder(strings.NewReader(doc), opts...))

	fallback := *p
	fallback.plan.segments = slices.Clone(p.plan.segments)
	for i := range fallback.plan.segments {
		fallback.plan.segments[i].simple = nil
	}

	var refNodes []Node
	var refErr error
	if parseErr == nil {
		refNodes, refErr = p.Nodes(FromValue(root)).Collect()
	}

	run := func(path *Path, makeSource func() Source) (nodes, vals, raws []string, errs []string) {
		gotNodes, err := path.Nodes(makeSource()).Collect()
		if err != nil {
			errs = append(errs, "nodes:"+err.Error())
		} else {
			for _, n := range gotNodes {
				nodes = append(nodes, n.Value.String()+"@"+n.NormalizedPath())
			}
		}
		gotVals, err := path.Values(makeSource()).Collect()
		if err != nil {
			errs = append(errs, "vals:"+err.Error())
		} else {
			for _, v := range gotVals {
				vals = append(vals, v.String())
			}
		}
		gotRaw, err := path.Raw(makeSource()).Collect()
		if err != nil {
			errs = append(errs, "raw:"+err.Error())
		} else {
			for _, r := range gotRaw {
				v, perr := DecodeValue(jsontext.NewDecoder(bytes.NewReader(r), opts...))
				if perr != nil {
					errs = append(errs, "rawval:"+perr.Error())
				} else {
					raws = append(raws, v.String())
				}
			}
		}
		return
	}

	for _, src := range []struct {
		name string
		make func() Source
	}{
		{"JSON", func() Source { return FromJSON([]byte(doc), opts...) }},
		{"Reader", func() Source { return FromReader(iotest.OneByteReader(strings.NewReader(doc)), opts...) }},
		{"Decoder", func() Source {
			return FromDecoder(jsontext.NewDecoder(iotest.OneByteReader(bytes.NewReader([]byte(doc))), opts...))
		}},
	} {
		gotN, gotV, gotR, gotE := run(p, src.make)
		wantN, wantV, wantR, wantE := run(&fallback, src.make)
		if !slices.Equal(gotN, wantN) || !slices.Equal(gotV, wantV) || !slices.Equal(gotR, wantR) || !slices.Equal(gotE, wantE) {
			t.Errorf("%s/%s mismatch\n got: nodes=%v vals=%v raw=%v errs=%v\nwant: nodes=%v vals=%v raw=%v errs=%v",
				query, src.name, gotN, gotV, gotR, gotE, wantN, wantV, wantR, wantE)
		}
		if parseErr == nil {
			if refErr != nil {
				if len(gotE) == 0 {
					t.Errorf("%s/%s: expected error %v, got none", query, src.name, refErr)
				}
			} else if len(gotE) != 0 {
				t.Errorf("%s/%s: unexpected error %v", query, src.name, gotE)
			} else {
				var refV, refN []string
				for _, n := range refNodes {
					refV = append(refV, n.Value.String())
					refN = append(refN, n.Value.String()+"@"+n.NormalizedPath())
				}
				if !slices.Equal(gotN, refN) || !slices.Equal(gotV, refV) || !slices.Equal(gotR, refV) {
					t.Errorf("%s/%s: nodes=%v values=%v raw=%v, reference=%v", query, src.name, gotN, gotV, gotR, refN)
				}
			}
		}
	}
}

func TestFilterProjectionBranches(t *testing.T) {
	const doc = `[{"ok":1,"a":{"x":1,"y":2},"b":{"x":3,"y":4}}]`
	runFilterCase(t, doc, `$[?@.ok]['a','b']['x','y']`)
	runFilterCase(t, doc, `$[?count(@['a','b']['x','y']) == 4].ok`)
	runFilterCase(t, `[{"\u0061":{"\u0078":"\u007a"},"id":1}]`, `$[?length(@.a.x) == 1].id`)
	runFilterCase(t, `[{"ok":0,"out":[1e400]}]`, `$[?@.ok == 1].out[*]`)
	// A long chain of unions must not expand to a tree of 2^32 paths.
	runFilterCase(t, doc, `$[?@.ok]`+strings.Repeat(`['a','b']`, 32))
}

func TestFilterNestedProjectionAndFusion(t *testing.T) {
	const doc = `{"items":[
		{"id":1,"price":99,"stock":5,"meta":{"price":40,"name":"alpha","tags":["x","y"]},"out":{"name":"A","n":1}},
		{"id":2,"price":150,"stock":5,"meta":{"price":90,"name":"beta","tags":["y"]},"out":{"name":"B","n":2}},
		{"id":3,"price":50,"stock":0,"meta":{"price":50,"name":"gamma","tags":["z","x"]},"out":{"name":"C","n":3}},
		{"id":4,"price":50,"stock":2,"meta":{"price":50,"name":"delta","tags":["x","y","z"]},"out":{"name":"D","n":4}},
		{"id":5,"price":100,"stock":1,"meta":{"name":"~","tags":[]},"out":{"name":"E","n":5}}
	]}`
	queries := []string{
		`$.items[?@.price < 100 && @.stock > 0].id`,
		`$.items[?@.price < 100 && @.stock > 0].meta.name`,
		`$.items[?@.meta.price < 100].id`,
		`$.items[?@.meta.price >= 50 && @.meta.tags[0] == 'x'].meta.name`,
		`$.items[?@.meta.tags[0] == 'x'].id`,
		`$.items[?@.meta.name == 'alpha' || @.stock == 2].out.name`,
		`$.items[?@.missing != 'x'].id`,
		`$.items[?@.price <= 100].meta.tags[1]`,
		`$.items[?@.price <= 100].meta.tags[-1]`,
		`$.items[?@.meta.tags[-1] == 'z'].id`,
		`$.items[?length(@.meta.name) > 4].meta.name`,
		`$.items[?match(@.meta.name, 'a.*')].id`,
		`$.items[?@.meta.tags[*]].id`,
		`$.items[?count(@.meta.tags[*]) > 1].id`,
		`$.items[?@.meta.name].*`,
		`$.items[?@.meta.price == @.price].id`,
		`$.items[?@.price < 100].meta.tags[*]`,
		`$.items[?@.price < 100].out`,
		`$.items[?@.price < 100]`,
	}
	for _, q := range queries {
		runFilterCase(t, doc, q)
	}
}

func TestFilterRawComparisonSemantics(t *testing.T) {
	docs := []string{
		`[{"id":1,"n":1,"s":"a","b":true,"v":null,"arr":[1],"obj":{"a":1}},` +
			`{"id":2,"n":1.0,"s":"\u00e9","b":false,"v":null,"arr":[],"obj":{}},` +
			`{"id":3,"n":9007199254740992,"s":"é","b":true},` +
			`{"id":4,"n":9007199254740993,"s":"a\"b","b":false},` +
			`{"id":5,"n":1e-400,"s":"z"},` +
			`{"id":6,"n":-0,"s":""},` +
			`{"id":7,"n":1e0,"s":"\u0061"},` +
			`{"id":8}` + `]`,
	}
	filters := []string{
		`@.n == 1`,
		`@.n == 1e0`,
		`@.n == 0`,
		`@.n < 9007199254740993`,
		`@.n > 9007199254740992`,
		`@.n == 9007199254740993`,
		`@.n > 0`,
		`@.n <= 1`,
		`@.n >= 1.0`,
		`@.n != 1`,
		`@.s == 'a'`,
		`@.s == 'é'`,
		`@.s == 'a"b'`,
		`@.s < 'b'`,
		`@.s >= 'z'`,
		`@.s == ''`,
		`@.s != 'a'`,
		`@.b == true`,
		`@.b != true`,
		`@.b <= true`,
		`@.b >= false`,
		`@.b < true`,
		`true == @.b`,
		`false != @.b`,
		`@.v == null`,
		`@.v <= null`,
		`@.v >= null`,
		`@.v`,
		`!@.v`,
		`@.missing == null`,
		`@.missing != null`,
		`@.missing <= null`,
		`@.missing`,
		`@.arr == 1`,
		`@.arr != 1`,
		`@.arr <= 1`,
		`@.obj == 1`,
		`@.obj != 1`,
		`100 > @.n`,
		`'b' > @.s`,
		`@.n == 0 || @.s == 'a'`,
		`@.n == 1 && @.s == 'a'`,
		`!(@.n == 1 && @.s == 'a')`,
	}
	for _, doc := range docs {
		for _, f := range filters {
			runFilterCase(t, doc, `$[?`+f+`].id`)
			runFilterCase(t, doc, `$[?`+f+`]`)
			runFilterCase(t, doc, `$[?`+f+`].s`)
		}
	}
}

func TestFilterNestedErrorParity(t *testing.T) {
	cases := []struct {
		doc, query string
	}{
		{`{"items":[{"ok":1,"meta":{"price":1e400,"name":"x"}}]}`, `$.items[?@.meta.price < 100].id`},
		{`{"items":[{"ok":1,"meta":{"price":1,"bad":1e400}}]}`, `$.items[?@.meta.price < 100].id`},
		{`{"items":[{"ok":1,"out":{"bad":1e400,"name":"x"}}]}`, `$.items[?@.ok == 1].out.name`},
		{`{"items":[{"ok":0,"out":{"bad":1e400,"name":"x"}}]}`, `$.items[?@.ok == 1].out.name`},
		{`{"items":[{"price":200,"stock":1e400}]}`, `$.items[?@.price < 100 && @.stock > 0].id`},
		{`{"items":[{"price":1,"stock":1e400}]}`, `$.items[?@.price > 100 && @.stock > 0].id`},
		{`{"items":[{"ok":0,"v":1e400}]}`, `$.items[?@.ok == 1]`},
		{`{"items":[{"ok":1,"v":1e400}]}`, `$.items[?@.ok == 1]`},
		{`{"items":[{"a":{"b":1},"a":{"b":1e400}}]}`, `$.items[?@.a.b == 1].a.b`},
		{`{"items":[{"ok":1,"v":{"x":1e400,"y":2}}]}`, `$.items[?@.ok == 1].v.y`},
	}
	for _, tc := range cases {
		runFilterCase(t, tc.doc, tc.query)
	}

	// Duplicate names are allowed only with opts; the streamer projection must
	// keep the first nested value while still validating every observed member.
	dup := []jsontext.Options{jsontext.AllowDuplicateNames(true)}
	const dupDoc = `{"items":[{"a":{"b":1},"a":{"b":2},"id":1},{"a":{"b":2},"id":2}]}`
	for _, q := range []string{`$.items[?@.a.b == 1].id`, `$.items[?@.a.b == 2].id`, `$.items[?@.a.b == 1].a.b`} {
		runFilterCase(t, dupDoc, q, dup...)
	}
	badDup := `{"items":[{"ok":1,"a":{"b":1},"a":{"b":1e400}}]}`
	runFilterCase(t, badDup, `$.items[?@.a.b == 1].a.b`, dup...)
}

func TestFilterNestedProjectionPlanQueries(t *testing.T) {
	// Ensure the nested projection tree is actually built for these query
	// shapes and agrees with a full decode.
	root := mustParseJSON(t, []byte(`{"items":[{"p":1,"meta":{"price":2,"name":"n"},"out":{"name":"o"}}]}`))
	for _, q := range []string{
		`$.items[?@.meta.price == 2].out.name`,
		`$.items[?@.meta.price == 2].meta.name`,
		`$.items[?length(@.meta.name) == 1].out.name`,
	} {
		p := MustParse(q)
		plan := p.plan.segments[1]
		if plan.mode != selectFilter {
			t.Fatalf("%s: segment 1 is not a filter", q)
		}
		if plan.fp == nil || !plan.fp.valid || plan.fp.isTest {
			t.Fatalf("%s: missing candidate projection", q)
		}
		if plan.fp.hasRaw == strings.Contains(q, "length") {
			t.Errorf("%s: unexpected raw predicate plan", q)
		}
		want := mustResult(MustParse(q).Nodes(FromValue(root)).Collect())
		got := mustResult(p.Nodes(FromJSON([]byte(root.String()))).Collect())
		if !Array(nodeValues(got)...).Equal(Array(nodeValues(want)...)) || !slices.Equal(nodePaths(got), nodePaths(want)) {
			t.Errorf("%s: got %v %v, want %v %v", q, Array(nodeValues(got)...), nodePaths(got), Array(nodeValues(want)...), nodePaths(want))
		}
	}
}

func TestFilterCustomFunctionNestedProjection(t *testing.T) {
	parser := NewParser()
	var seen []*Value
	if err := parser.Register(&Function[bool]{
		Name:   "check",
		Params: []Type{ValueType},
		Func: func(args Args) bool {
			v := args.Value(0)
			seen = append(seen, v)
			s, ok := v.As[string]()
			return ok && s == "hit"
		},
	}); err != nil {
		t.Fatal(err)
	}
	const doc = `{"items":[{"id":1,"meta":{"name":"miss","pad":1}},{"id":2,"meta":{"name":"hit","pad":2}},{"id":3}]}`
	p := parser.MustParse(`$.items[?check(@.meta.name)].id`)
	got := mustResult(p.Values(FromJSON([]byte(doc))).Collect())
	if len(got) != 1 || got[0].String() != "2" {
		t.Fatalf("JSON = %v", Array(got...))
	}
	got = mustResult(p.Values(FromReader(iotest.OneByteReader(strings.NewReader(doc)))).Collect())
	if len(got) != 1 || got[0].String() != "2" {
		t.Fatalf("Reader = %v", Array(got...))
	}
	if len(seen) == 0 {
		t.Fatal("custom function was not called")
	}
}

func TestFilterCompositeResultLifetime(t *testing.T) {
	// The result precedes the predicate and survives reuse of decoder scratch.
	const doc = `[{"out":{"a":[1]},"ok":true},{"out":{"a":[2]},"ok":false},{"out":{"a":[3]},"ok":true}]`
	for _, q := range []string{`$[?@.ok == true].out`, `$[?@.ok == true].out.a`, `$[?@.out.a[0] >= 1 && @.out.a[0] < 3].out`} {
		runFilterCase(t, doc, q)
	}
}

func TestFilterFinalCandidateRaw(t *testing.T) {
	const doc = `{"items":[{"id":1,"v":1},{"id":2,"v":2},{"id":3,"v":1}]}`
	for _, query := range []string{
		`$.items[?@.v == 1]`,
		`$.items[?@.v == 1].id`,
	} {
		runFilterCase(t, doc, query)
	}
	// A final filter candidate is returned as raw input text when it passes.
	raw, err := MustParse(`$.items[?@.v == 1]`).Raw(FromJSON([]byte(doc))).Collect()
	if err != nil || len(raw) != 2 {
		t.Fatalf("Raw = %q, %v", raw, err)
	}
	for _, r := range raw {
		if string(r) != `{"id":1,"v":1}` && string(r) != `{"id":3,"v":1}` {
			t.Errorf("raw = %s", r)
		}
	}
}

func TestFilterStrictOptions(t *testing.T) {
	const doc = `[{"s":"\u00e9","v":1},{"s":"é","v":2},{"s":"a","v":3}]`
	for _, opts := range [][]jsontext.Options{
		nil,
		{jsontext.AllowDuplicateNames(true)},
		{jsontext.AllowInvalidUTF8(true)},
	} {
		for _, q := range []string{
			`$[?@.s == 'é'].v`,
			`$[?@.s < 'b'].v`,
			`$[?@.v == 1 || @.v == 3].s`,
		} {
			runFilterCase(t, doc, q, opts...)
		}
	}
}

func TestFilterRawReaderErrors(t *testing.T) {
	// The token and raw filter paths must report malformed/out-of-range input
	// consistently on a reader.
	cases := []struct {
		doc, query string
		wantErr    error
	}{
		{`[{"ok":1,"meta":{"x":1e400}}]`, `$[?@.ok == 1].meta`, ErrNumberOutOfRange},
		{`[{"ok":1,"meta":{"x":1e400}}]`, `$[?@.ok == 1]`, ErrNumberOutOfRange},
		{`[{"ok":1,"meta":{"x":1}}`, `$[?@.ok == 1].meta`, io.ErrUnexpectedEOF},
	}
	for _, tc := range cases {
		var gotErr error
		for _, err := range MustParse(tc.query).Values(FromReader(iotest.OneByteReader(strings.NewReader(tc.doc)))).All() {
			if err != nil {
				gotErr = err
				break
			}
		}
		if tc.wantErr == io.ErrUnexpectedEOF {
			if gotErr == nil {
				t.Errorf("%s/%s: no error", tc.query, tc.doc)
			}
			continue
		}
		if !errors.Is(gotErr, tc.wantErr) {
			t.Errorf("%s/%s: error = %v, want %v", tc.query, tc.doc, gotErr, tc.wantErr)
		}
	}
}

func TestFilterRawValueTooLong(t *testing.T) {
	defer func(old uint64) { maxValueLen = old }(maxValueLen)
	maxValueLen = 3

	for _, tc := range []struct {
		name, doc, query string
	}{
		{"string", `[{"s":"abcd"}]`, `$[?@.s == 'x']`},
		{"number", `[{"n":1234}]`, `$[?@.n == 1]`},
		{"tail", `{"items":[{"ok":1,"id":"abcd"}]}`, `$.items[?@.ok == 1].id`},
	} {
		p := MustParse(tc.query)
		for _, src := range []struct {
			name string
			make func() Source
		}{
			{"Reader", func() Source { return FromReader(strings.NewReader(tc.doc)) }},
			{"Decoder", func() Source { return FromDecoder(jsontext.NewDecoder(strings.NewReader(tc.doc))) }},
		} {
			if _, err := p.Raw(src.make()).Collect(); !errors.Is(err, errValueTooLong) {
				t.Errorf("%s/%s Raw: error = %v, want errValueTooLong", tc.name, src.name, err)
			}
			if _, err := p.Values(src.make()).Collect(); !errors.Is(err, errValueTooLong) {
				t.Errorf("%s/%s Values: error = %v, want errValueTooLong", tc.name, src.name, err)
			}
		}
	}

	// An escaped string whose decoded text fits is accepted even when the raw
	// text exceeds the limit.
	const doc = `[{"s":"a\u0062c"}]`
	got, err := MustParse(`$[?@.s == 'abc']`).Raw(FromReader(strings.NewReader(doc))).Collect()
	if err != nil || len(got) != 1 || string(got[0]) != `{"s":"a\u0062c"}` {
		t.Errorf("escaped Raw = %q, %v", got, err)
	}
}

func TestFilterRawProjectionAllocs(t *testing.T) {
	const count = 2000
	var b strings.Builder
	b.WriteString(`{"items":[`)
	for i := range count {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":%d,"price":%d,"stock":0,"meta":{"price":%d,"name":"item-%d"}}`, i, i%100, i%200, i)
	}
	b.WriteString(`]}`)
	data := []byte(b.String())
	queries := []string{
		`$.items[?@.price < 50 && @.stock > 0].id`,
		`$.items[?@.meta.price < 50 && @.meta.name == 'missing'].meta.name`,
		`$.items[?@.meta.price < 50].meta.name`,
	}
	for _, query := range queries {
		p := MustParse(query)
		for _, src := range []struct {
			name string
			make func() Source
		}{
			{"JSON", func() Source { return FromJSON(data) }},
			{"Reader", func() Source { return FromReader(bytes.NewReader(data)) }},
		} {
			allocs := testing.AllocsPerRun(5, func() {
				if _, err := p.Values(src.make()).Collect(); err != nil {
					t.Fatal(err)
				}
			})
			if allocs > 100 {
				t.Errorf("%s/%s: %v allocs, want constant per-query storage without per-candidate Values", query, src.name, allocs)
			}
		}
	}
}

func TestFilterPlanOverflowAndIndexPaths(t *testing.T) {
	const doc = `{"items":[
		{"a":1,"b":2,"c":3,"d":4,"e":{"x":5},"f":{"y":{"z":"hit"}},"arr":[10,20,30],"out":{"tags":[{"v":"t0"},{"v":"t1"}]}},
		{"a":1,"b":2,"c":3,"d":4,"e":{"x":6},"f":{"y":{"z":"miss"}},"arr":[40],"out":{"tags":[]}}
	]}`
	for _, q := range []string{
		`$.items[?@.a == 1 && @.b == 2 && @.c == 3 && @.d == 4 && @.e.x == 5].f.y.z`,
		`$.items[?@.arr[1] == 20 && @.b == 2].out.tags[1].v`,
		`$.items[?@.a == 1 && @.b == 2 && @.c == 3 && @.d == 4 && @.e.x == 5]`,
		`$.items[?length(@.f.y.z) == 3 && @.arr[0] == 10].f.y.z`,
	} {
		runFilterCase(t, doc, q)
	}
}
