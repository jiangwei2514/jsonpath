package jsonpath

import (
	"encoding/json/jsontext"
	"strings"
	"testing"
	"testing/iotest"
)

func TestStreamRootFilter(t *testing.T) {
	for _, tt := range []struct{ query, doc string }{
		{`$.items[?@.v >= $.cfg.min && @.v < $.max].id`, `{"cfg":{"min":1},"max":3,"items":[{"v":1,"id":"a"},{"v":3}]}`},
		{`$.items[?@.v >= $.cfg.min && @.v < $.max].id`, `{"max":3,"items":{"a":{"v":2,"id":1}},"c\u0066g":{"min":1}}`},
		{`$.items[?@.v == $.cfg.min]`, `{"items":[{ "v":1, "text":"\u0061" },{"v":0}],"cfg":{"min":1}}`},
		{`$.items[?!$.cfg.min]`, `{"items":[1,2],"cfg":null}`},
		{`$.items[?!$.missing]`, `{"items":[1,2]}`},
		{`$.items[?@.v == $.keys[-1]].sub[?@ < $.limit]`, `{"keys":[0,1],"items":[{"v":1,"sub":[1,2,3]}],"limit":2}`},
		{`$.items[?@ == $.items[0]]`, `{"items":[1,2,1]}`},
		{`$.items[?@ == $.v]`, `{"items":null,"v":1}`},
	} {
		p := MustParse(tt.query)
		root := mustParseJSON(t, []byte(tt.doc))
		for _, decoder := range []bool{false, true} {
			source := func() Source {
				r := iotest.OneByteReader(strings.NewReader(tt.doc))
				if decoder {
					return FromDecoder(jsontext.NewDecoder(r))
				}
				return FromReader(r)
			}
			checkResults(t, func() Results[Node] { return p.Nodes(source()) }, mustResult(p.Nodes(FromValue(root)).Collect()))
			checkResults(t, func() Results[*Value] { return p.Values(source()) }, mustResult(p.Values(FromValue(root)).Collect()))
			checkResults(t, func() Results[jsontext.Value] { return p.Raw(source()) }, mustResult(p.Raw(FromValue(root)).Collect()))
		}
	}
}

func TestRootReferenceDuringDescent(t *testing.T) {
	const doc = `{"groups":[{"limit":9,"items":[1,9],"sub":{"items":[2,1]}}],"limit":1}`
	for _, tt := range []struct {
		query           string
		bytes, siblings bool
	}{
		{`$..items[?@ == $.limit]`, true, false},
		{`$.groups[?@.items]..items[?@ == $.limit]`, true, true},
		{`$..[?@ == $.limit]`, false, false},
		{`$..items[?count($..limit) == 2]`, false, false},
	} {
		p := MustParse(tt.query)
		siblings := len(p.plan.segments) > 0 && p.plan.segments[0].rootInputs > 0
		if p.plan.byteEnabled() != tt.bytes || siblings != tt.siblings {
			t.Fatalf("%s: byte=%t sibling filter=%t", tt.query, p.plan.byteEnabled(), siblings)
		}
		want := mustResult(p.Nodes(FromValue(mustParseJSON(t, []byte(doc)))).Collect())
		for _, source := range []func() Source{
			func() Source { return FromJSON([]byte(doc)) },
			func() Source { return FromReader(strings.NewReader(doc)) },
			func() Source { return FromDecoder(jsontext.NewDecoder(strings.NewReader(doc))) },
		} {
			checkResults(t, func() Results[Node] { return p.Nodes(source()) }, want)
		}
	}
}

func TestStreamRootFilterEarlyStop(t *testing.T) {
	p := MustParse(`$.items[?@.v == $.cfg.limit].id`)
	pad := strings.Repeat("x", 1<<16)
	for _, doc := range []string{
		`{"cfg":{"limit":1},"items":[{"v":1,"id":42},"` + pad + `"]}`,
		`{"items":[{"v":1,"id":42}],"cfg":{"limit":1},"tail":"` + pad + `"}`,
	} {
		r := &countingReader{r: iotest.OneByteReader(strings.NewReader(doc))}
		v, ok, err := p.Values(FromReader(r)).First()
		if err != nil || !ok || v.String() != "42" || r.n >= 128 {
			t.Fatalf("First read %d bytes, got %v, %t, %v", r.n, v, ok, err)
		}
		dec := jsontext.NewDecoder(strings.NewReader(`[` + doc + `,123]`))
		if _, err := dec.ReadToken(); err != nil {
			t.Fatal(err)
		}
		v, ok, err = p.Values(FromDecoder(dec)).First()
		if err != nil || !ok || v.String() != "42" {
			t.Fatalf("decoder First: %v, %t, %v", v, ok, err)
		}
		if raw, err := dec.ReadValue(); err != nil || string(raw) != "123" {
			t.Fatalf("next value = %s, %v", raw, err)
		}
	}
}

func TestStreamRootFilterDuplicates(t *testing.T) {
	p := MustParse(`$.items[?@.v == $.target].id`)
	for _, doc := range []string{
		`{"items":[{"v":1,"v":2,"id":42}],"target":1,"target":2,"items":[]}`,
		`{"target":1,"target":2,"items":[{"v":1,"id":42}],"items":[]}`,
	} {
		v, err := p.Values(FromReader(strings.NewReader(doc), jsontext.AllowDuplicateNames(true))).One()
		if err != nil || v.String() != "42" {
			t.Fatalf("%s: got %v, %v", doc, v, err)
		}
	}
}

func BenchmarkStreamRootFilter(b *testing.B) {
	items := `"items":[` + strings.Repeat(`{"v":0,"other":[1,2,3]},`, 10000) + `{"v":1}]`
	p := MustParse(`$.items[?@.v == $.cfg.limit].v`)
	full := forceContractBackend(p, contractWholeDocument)
	for _, tc := range []struct {
		name, doc string
		path      *Path
	}{
		{"Before", `{"cfg":{"limit":1},` + items + `}`, p},
		{"After", `{` + items + `,"cfg":{"limit":1}}`, p},
		{"Full", `{` + items + `,"cfg":{"limit":1}}`, full},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := tc.path.Values(FromReader(strings.NewReader(tc.doc))).One(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
