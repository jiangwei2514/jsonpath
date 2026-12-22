package jsonpath

import (
	"bytes"
	"encoding/json/jsontext"
	"fmt"
	"strings"
	"testing"
)

// TestFilterArenaCheckpointRollback checks the checkpointable result arena
// directly: a rolled-back candidate reuses its slots without touching the
// result slabs, a committed candidate keeps its storage as a result, and later
// allocations never overwrite it.
func TestFilterArenaCheckpointRollback(t *testing.T) {
	var d valueDecoder
	raw := []byte(`{"a":1.50e2,"b":"x","c":[true,null,{"d":"y"}]}`)

	d.beginScope()
	v1, _, err := d.rawValue(raw, 0)
	d.endScope(false)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.leaves) != 0 || d.slab != 0 || len(d.text) != 0 || d.textSlab != 0 || d.namesUsed {
		t.Fatalf("scoped decode used result slabs: leaves=%d slab=%d text=%d textSlab=%d names=%t",
			len(d.leaves), d.slab, len(d.text), d.textSlab, d.namesUsed)
	}
	if got := string(v1.AppendJSON(nil)); got != `{"a":1.50e2,"b":"x","c":[true,null,{"d":"y"}]}` {
		t.Fatalf("scoped value = %s", got)
	}
	if got := v1.Get("a").str(); got != "1.50e2" {
		t.Fatalf("scoped number text = %q, want 1.50e2", got)
	}
	if got := v1.Get("a").num(); got != 150 {
		t.Fatalf("scoped number value = %v, want 150", got)
	}
	if got := v1.Get("b").str(); got != "x" {
		t.Fatalf("scoped string = %q, want x", got)
	}
	if got := v1.Get("c").arr()[2].Get("d").str(); got != "y" {
		t.Fatalf("nested scoped string = %q, want y", got)
	}
	leaf1 := v1.Get("a")

	// A rolled-back candidate returns its slots: decoding the same shape again
	// reuses the same pointers and still does not touch the result slabs.
	d.beginScope()
	v2, _, err := d.rawValue(raw, 0)
	d.endScope(false)
	if err != nil {
		t.Fatal(err)
	}
	if v2 != v1 {
		t.Fatalf("rolled-back container pointer changed on reuse: %p -> %p", v1, v2)
	}
	if leaf2 := v2.Get("a"); leaf2 != leaf1 {
		t.Fatalf("rolled-back leaf pointer changed on reuse: %p -> %p", leaf1, leaf2)
	}
	if got := string(v2.AppendJSON(nil)); got != `{"a":1.50e2,"b":"x","c":[true,null,{"d":"y"}]}` {
		t.Fatalf("reused scoped value = %s", got)
	}
	if len(d.leaves) != 0 || len(d.text) != 0 {
		t.Fatalf("reuse wrote result slabs: leaves=%d text=%d", len(d.leaves), len(d.text))
	}

	// A committed candidate stays in the arena and remains intact while later
	// candidates are decoded and rolled back after it.
	d.beginScope()
	kept, _, err := d.rawValue([]byte(`{"k":"first","n":1}`), 0)
	if err != nil {
		t.Fatal(err)
	}
	d.endScope(true)
	for range 3 {
		d.beginScope()
		if _, _, err := d.rawValue([]byte(`{"k":"other","n":2,"pad":[1,2,3]}`), 0); err != nil {
			t.Fatal(err)
		}
		d.endScope(false)
	}
	if got := string(kept.AppendJSON(nil)); got != `{"k":"first","n":1}` {
		t.Fatalf("committed value changed after later rollbacks: %s", got)
	}

	// Escaped strings are copied into arena text storage rather than keeping
	// the decoder scratch buffer, which the next unquote overwrites.
	d.beginScope()
	v3, _, err := d.rawValue([]byte(`["\u00e9","\u00e9x"]`), 0)
	d.endScope(true)
	if err != nil {
		t.Fatal(err)
	}
	if got := v3.arr()[0].str(); got != "é" {
		t.Fatalf("escaped scoped string = %q, want é", got)
	}
	if got := v3.arr()[1].str(); got != "éx" {
		t.Fatalf("second escaped scoped string = %q, want éx", got)
	}

	// A scoped object wider than indexThreshold keeps a working name index
	// slot, and a rolled-back reuse clears the previous index.
	var wide strings.Builder
	wide.WriteByte('{')
	for i := range 40 {
		if i > 0 {
			wide.WriteByte(',')
		}
		fmt.Fprintf(&wide, `"m%d":%d`, i, i)
	}
	wide.WriteByte('}')
	d.beginScope()
	wideV, _, err := d.rawValue([]byte(wide.String()), 0)
	d.endScope(false)
	if err != nil {
		t.Fatal(err)
	}
	if got := wideV.Get("m39"); got == nil || got.str() != "39" {
		t.Fatalf("wide scoped object lookup = %v", got)
	}
	d.beginScope()
	wideV2, _, err := d.rawValue([]byte(wide.String()), 0)
	d.endScope(true)
	if err != nil {
		t.Fatal(err)
	}
	if wideV2.Get("m0") == nil || wideV2.Get("missing") != nil {
		t.Fatalf("wide scoped object reuse lookup failed")
	}
}

func TestFilterScopePredicateSelection(t *testing.T) {
	for _, tt := range []struct {
		query string
		temp  bool
	}{
		{`$[?@.a == 1]`, true},
		{`$[?length(@.a) > 0]`, true},
		{`$[?match(@.s, 'a.*')]`, true},
		{`$[?match(@.s, @.p)]`, false}, // non-literal pattern must stay persistent
		{`$[?search(@.s, @.p)]`, false},
		{`$[?value(@.a) == 1]`, true},
	} {
		p := MustParse(tt.query)
		plan := p.plan.segments[0]
		if plan.mode != selectFilter {
			t.Fatalf("%s: mode = %v, want selectFilter", tt.query, plan.mode)
		}
		if plan.tempPred != tt.temp {
			t.Errorf("%s: tempPred = %t, want %t", tt.query, plan.tempPred, tt.temp)
		}
	}

	parser := NewParser()
	if err := parser.Register(&Function[bool]{
		Name:   "always",
		Params: []Type{ValueType},
		Func:   func(Args) bool { return true },
	}); err != nil {
		t.Fatal(err)
	}
	p := parser.MustParse(`$[?always(@.a)]`)
	if p.plan.segments[0].tempPred {
		t.Error("expression with a custom function must not use scoped result storage")
	}
}

// TestFilterScopeDoesNotEscapeResults retains a result pointer from each filter
// form, keeps iterating over many later candidates that reuse the scoped
// storage, and checks that every retained result still has its original value.
func TestFilterScopeDoesNotEscapeResults(t *testing.T) {
	const doc = `{"items":[
		{"id":1,"v":1,"tag":"a","out":{"x":"first","n":1}},
		{"id":2,"v":2,"tag":"","out":{"x":"second","n":2}},
		{"id":3,"v":3,"tag":"c","out":{"x":"third","n":3}},
		{"id":4,"v":4,"tag":"d","out":{"x":"fourth","n":4}},
		{"id":5,"v":1,"tag":"e","out":{"x":"fifth","n":5}}
	]}`
	queries := []struct {
		query string
		want  []string
	}{
		{`$.items[?@.v == 1].out`, []string{`{"x":"first","n":1}`, `{"x":"fifth","n":5}`}},
		{`$.items[?@.v == 1].out.x`, []string{`"first"`, `"fifth"`}},
		{`$.items[?@.v == 1]`, []string{`{"id":1,"v":1,"tag":"a","out":{"x":"first","n":1}}`, `{"id":5,"v":1,"tag":"e","out":{"x":"fifth","n":5}}`}},
		{`$.items[?length(@.tag) >= 1 && @.v == 1].out.x`, []string{`"first"`, `"fifth"`}},
		{`$.items[?length(@.tag) == 1 && @.v == 1].out`, []string{`{"x":"first","n":1}`, `{"x":"fifth","n":5}`}},
	}
	for _, tt := range queries {
		path := MustParse(tt.query)
		for _, source := range []struct {
			name string
			make func() Source
		}{
			{"JSON", func() Source { return FromJSON([]byte(doc)) }},
			{"Reader", func() Source { return FromReader(strings.NewReader(doc)) }},
			{"Decoder", func() Source { return FromDecoder(jsontext.NewDecoder(strings.NewReader(doc))) }},
		} {
			var kept []*Value
			for v, err := range path.Values(source.make()).All() {
				if err != nil {
					t.Fatalf("%s/%s: %v", tt.query, source.name, err)
				}
				kept = append(kept, v)
			}
			if len(kept) != len(tt.want) {
				t.Fatalf("%s/%s: got %d values, want %d", tt.query, source.name, len(kept), len(tt.want))
			}
			for i, v := range kept {
				if got := string(v.AppendJSON(nil)); got != tt.want[i] {
					t.Errorf("%s/%s: retained result %d = %s, want %s", tt.query, source.name, i, got, tt.want[i])
				}
			}
			// Nodes and Values must retain the same values, and One/First must
			// not hand out scoped storage either.
			first, ok, err := path.Values(source.make()).First()
			if err != nil || !ok {
				t.Fatalf("%s/%s: First = %v, %t, %v", tt.query, source.name, first, ok, err)
			}
			if got := string(first.AppendJSON(nil)); got != tt.want[0] {
				t.Errorf("%s/%s: First = %s, want %s", tt.query, source.name, got, tt.want[0])
			}
		}
	}
}

// TestFilterScopeDoesNotEscapeCustomFunctions captures argument Values and
// Nodes from function extensions during filter evaluation and checks that they
// are persistent Values which stay valid after later candidates are evaluated.
func TestFilterScopeDoesNotEscapeCustomFunctions(t *testing.T) {
	const doc = `[{"v":0},{"v":1},{"v":2},{"v":3},{"v":4}]`
	parser := NewParser()
	var values []*Value
	if err := parser.Register(&Function[bool]{
		Name:   "capture",
		Params: []Type{ValueType},
		Func: func(args Args) bool {
			values = append(values, args.Value(0))
			return true
		},
	}); err != nil {
		t.Fatal(err)
	}
	var nodes []*Value
	if err := parser.Register(&Function[bool]{
		Name:   "capture_nodes",
		Params: []Type{NodesType},
		Func: func(args Args) bool {
			for _, n := range args.Nodes(0) {
				nodes = append(nodes, n.Value)
			}
			return true
		},
	}); err != nil {
		t.Fatal(err)
	}
	var returned []*Value
	if err := parser.Register(&Function[*Value]{
		Name:   "identity",
		Params: []Type{ValueType},
		Func: func(args Args) *Value {
			v := args.Value(0)
			returned = append(returned, v)
			return v
		},
	}); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		query string
		make  func() Source
		name  string
	}{
		{`$[?capture(@.v) && @.v == 0]`, func() Source { return FromJSON([]byte(doc)) }, "JSON"},
		{`$[?capture(@.v) && @.v == 0]`, func() Source { return FromReader(strings.NewReader(doc)) }, "Reader"},
		{`$[?capture(@.v) && @.v == 0]`, func() Source { return FromDecoder(jsontext.NewDecoder(strings.NewReader(doc))) }, "Decoder"},
		{`$[?capture_nodes(@.v) && @.v == 0]`, func() Source { return FromJSON([]byte(doc)) }, "JSON-nodes"},
		{`$[?capture_nodes(@.v) && @.v == 0]`, func() Source { return FromReader(strings.NewReader(doc)) }, "Reader-nodes"},
		{`$[?identity(@.v) == @.v && @.v == 0]`, func() Source { return FromJSON([]byte(doc)) }, "JSON-value"},
		{`$[?identity(@.v) == @.v && @.v == 0]`, func() Source { return FromReader(strings.NewReader(doc)) }, "Reader-value"},
	} {
		values, nodes, returned = values[:0], nodes[:0], returned[:0]
		path := parser.MustParse(tt.query)
		var results int
		for v, err := range path.Values(tt.make()).All() {
			if err != nil {
				t.Fatalf("%s/%s: %v", tt.query, tt.name, err)
			}
			if got := string(v.AppendJSON(nil)); got != `{"v":0}` {
				t.Fatalf("%s/%s: result = %s, want {\"v\":0}", tt.query, tt.name, got)
			}
			results++
		}
		if results != 1 {
			t.Fatalf("%s/%s: got %d results, want 1", tt.query, tt.name, results)
		}
		want := []string{"0", "1", "2", "3", "4"}
		switch {
		case strings.Contains(tt.name, "nodes"):
			if len(nodes) != len(want) {
				t.Fatalf("%s/%s: captured %d nodes, want %d", tt.query, tt.name, len(nodes), len(want))
			}
			for i, v := range nodes {
				if v == nil || v.str() != want[i] {
					t.Errorf("%s/%s: captured node %d = %v, want %s", tt.query, tt.name, i, v, want[i])
				}
			}
		case strings.Contains(tt.name, "value"):
			if len(returned) != len(want) {
				t.Fatalf("%s/%s: captured %d values, want %d", tt.query, tt.name, len(returned), len(want))
			}
			for i, v := range returned {
				if v == nil || v.str() != want[i] {
					t.Errorf("%s/%s: captured value %d = %v, want %s", tt.query, tt.name, i, v, want[i])
				}
			}
		default:
			if len(values) != len(want) {
				t.Fatalf("%s/%s: captured %d values, want %d", tt.query, tt.name, len(values), len(want))
			}
			for i, v := range values {
				if v == nil || v.str() != want[i] {
					t.Errorf("%s/%s: captured value %d = %v, want %s", tt.query, tt.name, i, v, want[i])
				}
			}
		}
	}
}

// TestFilterScopeParity adds nested, escaped and numeric filter candidates to
// the backend matrix so scoped decoding agrees across all paths.
func TestFilterScopeParity(t *testing.T) {
	const doc = `[{"id":1,"v":{"n":1.0,"s":"\u00e9","a":[10,20]},"keep":true},{"id":2,"v":{"n":2.0,"s":"b","a":[30]},"keep":false},{"id":3,"v":{"n":1.0,"s":"c","a":[10,20]},"keep":true}]`
	data := []byte(doc)
	root, err := ParseJSON(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`$[?@.v.n == 1]`,
		`$[?@.v.a[0] == 10 && @.v.s == 'é']`,
		`$[?@.v.a[-1] == 20]`,
		`$[?@.keep && length(@.v.s) == 1]`,
		`$[?@.v.n < 2]`,
	} {
		p := MustParse(query)
		want, err := p.Values(FromValue(root)).Collect()
		if err != nil {
			t.Fatalf("%s reference: %v", query, err)
		}
		wantRaw := make([]string, len(want))
		for i, v := range want {
			wantRaw[i] = string(v.AppendJSON(nil))
		}
		for _, source := range []struct {
			name string
			make func() Source
		}{
			{"JSON", func() Source { return FromJSON(data) }},
			{"Reader", func() Source { return FromReader(bytes.NewReader(data)) }},
			{"Decoder", func() Source { return FromDecoder(jsontext.NewDecoder(bytes.NewReader(data))) }},
		} {
			got, err := p.Values(source.make()).Collect()
			if err != nil {
				t.Fatalf("%s/%s: %v", query, source.name, err)
			}
			if len(got) != len(want) {
				t.Fatalf("%s/%s: got %d values, want %d", query, source.name, len(got), len(want))
			}
			for i, v := range got {
				if raw := string(v.AppendJSON(nil)); raw != wantRaw[i] {
					t.Errorf("%s/%s: value %d = %s, want %s", query, source.name, i, raw, wantRaw[i])
				}
			}
			// Raw results must also agree with the Values encoding.
			raws, err := p.Raw(source.make()).Collect()
			if err != nil {
				t.Fatalf("%s/%s Raw: %v", query, source.name, err)
			}
			if len(raws) != len(wantRaw) {
				t.Fatalf("%s/%s Raw: got %d, want %d", query, source.name, len(raws), len(wantRaw))
			}
			for i, raw := range raws {
				v, err := ParseJSON([]byte(raw))
				if err != nil || !v.Equal(want[i]) {
					t.Errorf("%s/%s Raw[%d] = %s (%v), want %s", query, source.name, i, raw, err, wantRaw[i])
				}
			}
		}
	}
}

// TestFilterScopeNestedFilterCustomFunction checks that a custom function
// inside a nested filter blocks scoped decoding of the outer candidate.
// The outer filter references the nested query through exists/query forms, and
// the custom function retains its argument Values across later candidates.
func TestFilterScopeNestedFilterCustomFunction(t *testing.T) {
	const doc = `[{"child":{"v":0}},{"child":{"v":1}},{"child":{"v":2}},{"child":{"v":3}},{"child":{"v":4}}]`
	parser := NewParser()
	var captured []*Value
	if err := parser.Register(&Function[bool]{
		Name:   "capture",
		Params: []Type{ValueType},
		Func: func(args Args) bool {
			captured = append(captured, args.Value(0))
			return true
		},
	}); err != nil {
		t.Fatal(err)
	}
	queries := []string{
		`$[?@[?capture(@.v)]]`,
		`$[?count(@[?capture(@.v)]) > 0]`,
		`$[?value(@[?capture(@.v)]) != null]`,
	}
	for _, query := range queries {
		p := parser.MustParse(query)
		plan := p.plan.segments[0]
		if plan.mode != selectFilter {
			t.Fatalf("%s: mode = %v, want selectFilter", query, plan.mode)
		}
		if plan.tempPred {
			t.Errorf("%s: nested custom function did not block scoped result storage", query)
		}
		for _, source := range []struct {
			name string
			make func() Source
		}{
			{"JSON", func() Source { return FromJSON([]byte(doc)) }},
			{"Reader", func() Source { return FromReader(strings.NewReader(doc)) }},
			{"Decoder", func() Source { return FromDecoder(jsontext.NewDecoder(strings.NewReader(doc))) }},
		} {
			captured = captured[:0]
			got, err := p.Values(source.make()).Collect()
			if err != nil {
				t.Fatalf("%s/%s: %v", query, source.name, err)
			}
			if len(got) != 5 {
				t.Fatalf("%s/%s: got %d values, want 5", query, source.name, len(got))
			}
			if len(captured) != 5 {
				t.Fatalf("%s/%s: captured %d values, want 5", query, source.name, len(captured))
			}
			for i, v := range captured {
				if v == nil || v.str() != fmt.Sprint(i) {
					t.Errorf("%s/%s: captured value %d = %v, want %d", query, source.name, i, v, i)
				}
			}
		}
	}
}
