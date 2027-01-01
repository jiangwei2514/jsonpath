package jsonpath

import (
	"bytes"
	"encoding/json/jsontext"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

func TestReaderDescendantOrder(t *testing.T) {
	for _, tc := range []struct{ query, doc string }{
		{`$..id`, `{"a":{"b":{"id":1},"id":2},"c":[{"id":3}],"id":{"id":4},"d":{"id":5}}`},
		// Reuse the same walker for blocked and unblocked containers.
		{`$..id`, `[{"child":{"id":{"id":1}},"id":{"id":2}},{"id":{"id":3},"child":{"id":{"id":4}}}]`},
		{`$..name`, `[{"a":{"name":1},"name":[{"name":2}]},{"na\u006de":3}]`},
		{`$..price`, `{"one":[{"price":0},{"price":false}],"two":{"price":null}}`},
		{`$.items..id`, `{"id":0,"items":[{"id":"a"},[{},1,{"id":2}]]}`},
		{`$..items[*].id`, `{"a":{"items":[{"id":1}]},"items":[{"items":[{"id":2}],"id":3},{"id":{"items":[{"id":4}]}},0,{"id":5}],"b":{"items":{"x":{"id":6}}}}`},
		{`$..items[*].id`, `{"items":{"items":{"id":{"id":1,"items":[{"id":2}]},"x":{"id":3}},"other":{"id":4}}}`},
		{`$..items[*].id`, `{"a":{"items":{"x":{"id":1}}},"items":null,"b":{"items":[{"id":2}]}}`},
		{`$..['']`, `{"":{"":1},"b":{"":2}}`},
		// Static tails after ..name and after ..name[*].field.
		{`$..a.b`, `{"a":{"b":1},"c":[{"a":{"b":2}},{"a":[{"b":3}]}]}`},
		{`$..a['b']`, `{"a":[1,{"b":2}],"b":{"a":{"b":3}}}`},
		{`$..a.x.y`, `{"a":{"x":{"y":1},"z":2},"q":{"a":[{"x":{"y":3}}]}}`},
		{`$..a[0]`, `{"a":[[1,2],{"a":[3]}],"b":{"a":{"0":4}}}`},
		// Nested matches inside a selected array element stay in document order.
		{`$..a[0]`, `{"a":[{"a":[1]},{"a":[2]}]}`},
		{`$..a[0].b`, `{"a":[{"b":1,"a":[{"b":2}]}]}`},
		{`$..a[1][0]`, `{"a":[[1,2],[3,4]],"b":{"a":[{"x":1}]}}`},
		{`$..a[1].b`, `{"x":{"a":[0,{"b":1}]},"a":[{"a":[0,{"b":2}]},{"b":3,"a":[0,{"b":4}]},{"a":[0,{"b":5}]}]}`},
		{`$..items[*]`, `{"items":[1,{"items":[2]},3],"x":{"items":{"a":4}}}`},
		{`$..items[*]`, `{"items":{"items":{"a":1},"b":2}}`},
		{`$..items[*]`, `{"items":null,"x":{"items":[{"items":{"items":1}}]}}`},
		{`$..a[*]`, `{"a":{"x":1,"a":[2,3]}}`},
		{`$..items[*].id.name`, `{"items":[{"id":{"name":1}},{"id":{"name":2}}],"x":{"items":[{"id":3}]}}`},
		{`$..items[*].id.name`, `{"items":{"items":{"id":{"id":{"name":1}},"name":2},"x":{"id":{"name":3}}}}`},
		{`$..items[*].id[0]`, `{"items":[{"id":[1,2]},{"id":[]},{"id":[3]}]}`},
		{`$..items[*].id.name.x`, `{"items":[{"id":{"name":{"x":1}}},{"id":{"name":{}}}],"other":{"items":[{"id":{"name":{"x":2}}}]}}`},
		// Unsupported tails use the tree walker.
		{`$..items[*].items`, `{"items":[{"items":[{"items":1}]}]}`},
		{`$..a.a`, `{"a":{"a":1,"b":{"a":2}}}`},
		{`$..items[::-1].id`, `{"items":[{"id":1},{"id":2}]}`},
	} {
		t.Run(tc.query, func(t *testing.T) {
			p := MustParse(tc.query)
			want := mustNodes(p.Nodes(FromValue(mustParseJSON(t, []byte(tc.doc)))).Collect())
			src := func() Source { return FromReader(iotest.OneByteReader(strings.NewReader(tc.doc))) }
			got, err := p.Nodes(src()).Collect()
			values := Array(nodeValues(want)...)
			if err != nil || !slices.Equal(nodePaths(got), nodePaths(want)) || !Array(nodeValues(got)...).Equal(values) {
				t.Fatalf("got %q, %v; want %q", nodePaths(got), err, nodePaths(want))
			}
			raw, err := collectRaw(p.Raw(src()).All())
			if err != nil || !Array(raw...).Equal(values) {
				t.Fatalf("got raw %v, %v; want %v", raw, err, values)
			}
		})
	}
}

func TestReaderDescendantSparseAllocs(t *testing.T) {
	p := MustParse(`$..target`)
	data := largeDocument(2000)
	allocs := testing.AllocsPerRun(5, func() {
		nodes, err := p.Nodes(FromReader(bytes.NewReader(data))).Collect()
		if err != nil || len(nodes) != 1 || nodes[0].NormalizedPath() != `$['target']` {
			t.Fatalf("got %v, %v", nodes, err)
		}
	})
	if allocs > 100 {
		t.Fatalf("sparse descendant allocated %.0f times; want no allocation per member or container", allocs)
	}
}

func TestReaderDescendantBlockedSingleAllocs(t *testing.T) {
	// Each intermediate object holds one decoded result before forwarding
	// it to the root. Forwarding a singleton must not allocate a batch.
	const count = 4000
	doc := `{"items":[` + strings.Repeat(`{"nested":{"id":true}},`, count-1) + `{"nested":{"id":true}}]}`
	p := MustParse(`$..id`)
	allocs := testing.AllocsPerRun(5, func() {
		seen := 0
		for v, err := range p.Values(FromReader(strings.NewReader(doc))).All() {
			if err != nil || v != Bool(true) {
				t.Fatalf("got %v, %v; want true", v, err)
			}
			seen++
		}
		if seen != count {
			t.Fatalf("got %d results; want %d", seen, count)
		}
	})
	if allocs > count/8 {
		t.Fatalf("allocated %.0f times for %d blocked booleans; want batched allocations", allocs, count)
	}
}

func TestReaderDescendantPendingBatches(t *testing.T) {
	// The nested object must release its own match before forwarding its
	// descendants. Multiple batches then wait for the outer match.
	const count = 512
	var b strings.Builder
	b.WriteString(`{"outer":[{"nested":[`)
	for i := range count {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":%d}`, i)
	}
	b.WriteString(`],"id":"\u0061"},{"id":{ "id": "\u0062" }},{"id":"\u0063"}],"id":-1}`)
	doc := b.String()
	p := MustParse(`$..id`)
	want := mustResult(p.Nodes(FromValue(mustParseJSON(t, []byte(doc)))).Collect())
	src := func() Source { return FromReader(iotest.OneByteReader(strings.NewReader(doc))) }
	checkResults(t, func() Results[Node] { return p.Nodes(src()) }, want)
	checkResults(t, func() Results[*Value] { return p.Values(src()) }, nodeValues(want))
	raw := mustResult(p.Raw(src()).Collect())
	if len(raw) != len(want) || string(raw[0]) != `-1` || string(raw[1]) != `"\u0061"` ||
		string(raw[count+2]) != `{"id":"b"}` || string(raw[count+3]) != `"b"` || string(raw[count+4]) != `"\u0063"` {
		t.Fatalf("unexpected Raw encodings: count=%d", len(raw))
	}
	for i := range count {
		if got := string(raw[i+2]); got != fmt.Sprint(i) {
			t.Fatalf("Raw number %d = %s", i, got)
		}
	}
	// Stop on a decoded Node still inside the queue; the Node is retainable,
	// and the shared decoder must be positioned at the following document.
	dec := jsontext.NewDecoder(strings.NewReader(doc + ` 42`))
	var kept Node
	for n, err := range p.Nodes(FromDecoder(dec)).All() {
		if err != nil {
			t.Fatal(err)
		}
		if n.Value.Equal(Int(256)) {
			kept = n
			break
		}
	}
	if next, err := dec.ReadValue(); err != nil || string(next) != `42` {
		t.Fatalf("next document = %s, %v", next, err)
	}
	if got := resultText(t, kept); got != resultText(t, want[258]) {
		t.Fatalf("retained Node = %s, want %s", got, resultText(t, want[258]))
	}
}

func TestReaderDescendantRawScalars(t *testing.T) {
	for _, tc := range []struct {
		query, doc string
		want       []string
	}{
		{`$..a`, `{"x":[{"a":"\u0061\n"},{"a":1e400},{"a":{"a":2}},{"a":false}],"a":null}`,
			[]string{`null`, `"\u0061\n"`, `1e400`, `{"a":2}`, `2`, `false`}},
		{`$..a[0]`, `{"x":{"a":[1e400]},"a":["\u0062"]}`, []string{`"\u0062"`, `1e400`}},
		{`$..a[*]`, `{"a":[1e400,"\u0061"]}`, []string{`1e400`, `"\u0061"`}},
		{`$..a[*].b`, `{"a":[{"b":1e400},{"b":"\u0061"}]}`, []string{`1e400`, `"\u0061"`}},
	} {
		p := MustParse(tc.query)
		got, err := p.Raw(FromReader(iotest.OneByteReader(strings.NewReader(tc.doc)))).Collect()
		if err != nil || !slices.EqualFunc(got, tc.want, func(v jsontext.Value, want string) bool { return string(v) == want }) {
			t.Errorf("%s: got %q, %v; want %q", tc.query, got, err, tc.want)
		}
	}
}

func TestDecoderDescendantRawBatches(t *testing.T) {
	// The outer object delays all matches, including a scalar larger than
	// a batch. Stopping in the first batch must still leave the next document.
	large := `"` + strings.Repeat("x", 8192) + `"`
	doc := `{"nested":[` + strings.Repeat(`{"a":1},`, 3000) + `{"a":` + large + `},{"a":2}]} 3`
	p := MustParse(`$..a`)
	for _, stop := range []bool{false, true} {
		dec := jsontext.NewDecoder(strings.NewReader(doc))
		seen := 0
		for raw, err := range p.Raw(FromDecoder(dec)).All() {
			want := "1"
			switch seen {
			case 3000:
				want = large
			case 3001:
				want = "2"
			}
			if err != nil || string(raw) != want {
				t.Fatalf("result %d = %s, %v", seen, raw, err)
			}
			seen++
			if stop {
				break
			}
		}
		if !stop && seen != 3002 || stop && seen != 1 {
			t.Fatalf("stop=%v: got %d results", stop, seen)
		}
		if next, err := dec.ReadValue(); err != nil || string(next) != "3" {
			t.Fatalf("next document = %s, %v", next, err)
		}
	}
}

func TestReaderDescendantDuplicates(t *testing.T) {
	opts := []jsontext.Options{jsontext.AllowDuplicateNames(true)}
	for _, tc := range []struct{ query, doc string }{
		{`$..a[0]`, `{"a":[{"a":[1]},{"a":[2]}],"a":[{"a":[3]}]}`},
		{`$..items[*]`, `{"items":{"items":[1],"items":[2]}}`},
		{`$..items[*].id`, `{"items":[{"id":1,"id":2},{"id":3}]}`},
	} {
		p := MustParse(tc.query)
		root, err := ParseJSON([]byte(tc.doc), opts...)
		if err != nil {
			t.Fatal(err)
		}
		want := mustNodes(p.Nodes(FromValue(root)).Collect())
		got, err := p.Nodes(FromReader(strings.NewReader(tc.doc), opts...)).Collect()
		if err != nil || !slices.Equal(nodePaths(got), nodePaths(want)) ||
			!Array(nodeValues(got)...).Equal(Array(nodeValues(want)...)) {
			t.Fatalf("%s: got %q, %v; want %q", tc.query, nodePaths(got), err, nodePaths(want))
		}
	}
}

func TestReaderDescendantFirst(t *testing.T) {
	// Truncated inputs: First must not wait for a closing delimiter once
	// the first result is determined, but full iteration must still fail.
	for _, tc := range []struct{ query, doc string }{
		{`$..id`, `{"early":{"id":0},"id":1,`},
		{`$..name`, `[{"name":1,`},
		{`$..price`, `[{"nested":{"price":1}},`},
		{`$.items..id`, `{"items":[{"id":1,`},
		{`$..items[*].id`, `{"items":[{"items":[{"id":0}],"id":1,`},
		{`$..items[*]`, `{"items":[1,`},
		{`$..a.b`, `{"a":{"b":1,`},
		{`$..a[0]`, `{"a":[1,`},
		{`$..a[0].b`, `{"a":[{"b":1,`},
		// Once a singular tail misses, later descendants no longer need
		// to wait for the matched array to close.
		{`$..a[0].b`, `{"a":[{}, {"a":[{"b":1,`},
		{`$..a[0].b`, `{"a":[0, {"a":[{"b":1,`},
		{`$..a[0].b`, `{"a":[[{"a":[{"b":1,`},
		{`$..a[0].b`, `{"early":{"a":[{"b":1}]},"a":[{},`},
		{`$..items[*].id.name`, `{"items":[{"id":{"name":1},`},
		{`$..items[*].id[0]`, `{"items":[{"id":[1]},`},
	} {
		p := MustParse(tc.query)
		first, ok, err := p.Values(FromReader(strings.NewReader(tc.doc))).First()
		if err != nil || !ok || first.text() != "1" {
			t.Fatalf("%s: First = %v, %v, %v", tc.query, first, ok, err)
		}
		if _, err := p.Values(FromReader(strings.NewReader(tc.doc))).Collect(); err == nil {
			t.Fatalf("%s: missing truncation error", tc.query)
		}
	}
}

func TestReaderDescendantPlans(t *testing.T) {
	for _, tc := range []struct {
		query string
		ok    bool
		kind  descKind
		tail  int
	}{
		{`$..id`, true, descName, 0},
		{`$..a.b`, true, descNameTail, 1},
		{`$..a[0].b`, true, descNameTail, 2},
		{`$..a[*]`, true, descNameWildcard, 0},
		{`$..a[*].b`, true, descWildcardField, 0},
		{`$..a[*].b.c[1]`, true, descWildcardField, 2},
		{`$..a.a`, false, 0, 0},
		{`$..a.a.b`, false, 0, 0},
		{`$..a[-1]`, false, 0, 0},
		{`$..a[*].a`, false, 0, 0},
		{`$..a[*].b[*]`, false, 0, 0},
	} {
		p := MustParse(tc.query)
		var plan *descendantPlan
		if i := p.plan.streamPrefix(); i < len(p.plan.segments) {
			boundary := &p.plan.segments[i]
			plan = boundary.descendant
			if boundary.descNameOnly {
				if plan != nil || !tc.ok || tc.kind != descName || tc.tail != 0 {
					t.Fatalf("%s: unexpected terminal-name-only plan", tc.query)
				}
				continue
			}
		}
		if (plan != nil) != tc.ok || (plan != nil && (plan.kind == descName || plan.kind != tc.kind || len(plan.tail) != tc.tail)) {
			t.Fatalf("%s: plan = %+v; want ok=%v kind=%v tail=%d", tc.query, plan, tc.ok, tc.kind, tc.tail)
		}
	}
}

func TestDecoderDescendant(t *testing.T) {
	p := MustParse(`$..id`)
	dec := jsontext.NewDecoder(strings.NewReader(`{"skip":1e400,"id":1,"id":{"id":2}} [1,{"id":3}]`), jsontext.AllowDuplicateNames(true))
	got, err := p.Values(FromDecoder(dec)).Collect()
	if err != nil || len(got) != 2 || got[0].text() != "1" || got[1].text() != "2" {
		t.Fatalf("duplicate names: %v, %v", got, err)
	}
	got, err = p.Values(FromDecoder(dec)).Collect()
	if err != nil || len(got) != 1 || got[0].text() != "3" {
		t.Fatalf("next document: %v, %v", got, err)
	}
}
