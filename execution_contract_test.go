package jsonpath

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unsafe"
)

// contractBackend forces a Path through one internal execution backend. It is
// test-only: backend selection is intentionally not part of the public API.
type contractBackend uint8

const (
	contractAuto contractBackend = iota
	// contractWholeDocument disables token streaming and byte evaluation.
	// Collect takes the ParseJSON + memory-walker branch; lazy terminals
	// decode the whole document through the prefix-0 streamer and then run the
	// in-memory walker. The Value source is the true decoded-memory case.
	contractWholeDocument
	contractToken
	contractByte
)

func forceContractBackend(p *Path, backend contractBackend) *Path {
	forced := *p
	switch backend {
	case contractWholeDocument:
		forced.plan = pathPlan{}
	case contractToken:
		forced.plan.disableByte()
	case contractByte:
		// Keep the compiled byte capability; callers skip this variant when the
		// query is not byte-simple.
	}
	return &forced
}

type contractOps struct {
	collect func() ([]*Value, []string, error)
	all     func() ([]*Value, []string, error)
	one     func() (*Value, string, error)
	first   func() (*Value, string, bool, error)
}

func makeContractOps[T Node | *Value | jsontext.Value](
	newResults func() Results[T],
	conv func(T) (*Value, string, error),
) contractOps {
	return contractOps{
		collect: func() ([]*Value, []string, error) {
			results, err := newResults().Collect()
			if err != nil {
				return nil, nil, err
			}
			return convertContractSlice(results, conv)
		},
		all: func() ([]*Value, []string, error) {
			var values []*Value
			var paths []string
			for item, err := range newResults().All() {
				if err != nil {
					return values, paths, err
				}
				v, path, err := conv(item)
				if err != nil {
					return values, paths, err
				}
				values = append(values, v)
				if path != "" {
					paths = append(paths, path)
				}
			}
			return values, paths, nil
		},
		one: func() (*Value, string, error) {
			item, err := newResults().One()
			if err != nil {
				return nil, "", err
			}
			return conv(item)
		},
		first: func() (*Value, string, bool, error) {
			item, ok, err := newResults().First()
			if err != nil || !ok {
				return nil, "", ok, err
			}
			v, path, err := conv(item)
			return v, path, err == nil, err
		},
	}
}

func convertContractSlice[T any](items []T, conv func(T) (*Value, string, error)) ([]*Value, []string, error) {
	values := make([]*Value, 0, len(items))
	paths := make([]string, 0, len(items))
	for _, item := range items {
		v, path, err := conv(item)
		if err != nil {
			return nil, nil, err
		}
		values = append(values, v)
		if path != "" {
			paths = append(paths, path)
		}
	}
	return values, paths, nil
}

func contractOpsFor(p *Path, makeSource func() Source, output string) contractOps {
	nodeConv := func(n Node) (*Value, string, error) { return n.Value, n.NormalizedPath(), nil }
	valueConv := func(v *Value) (*Value, string, error) { return v, "", nil }
	rawConv := func(raw jsontext.Value) (*Value, string, error) {
		v, err := ParseJSON(raw)
		return v, "", err
	}
	switch output {
	case "Nodes":
		return makeContractOps(func() Results[Node] { return p.Nodes(makeSource()) }, nodeConv)
	case "Values":
		return makeContractOps(func() Results[*Value] { return p.Values(makeSource()) }, valueConv)
	default:
		return makeContractOps(func() Results[jsontext.Value] { return p.Raw(makeSource()) }, rawConv)
	}
}

// TestPathPlanContract guards the compact Path layout, the shared direct-tail
// boundary, and the capability/plan invariant used by byte evaluation.
func TestPathPlanContract(t *testing.T) {
	if strconv.IntSize == 64 {
		if got := unsafe.Sizeof(Path{}); got != 96 {
			t.Errorf("unsafe.Sizeof(Path{}) = %d, want 96", got)
		}
	}

	for _, tt := range []struct {
		query             string
		startPlusOne, end uint32
		byteEnabled       bool
	}{
		{`$..b.c`, 0, 0, true},
		{`$.a..b.c`, 0, 0, true},
		{`$.a[2:5].b`, 2 + 1, 3, true},
		{`$.a[2:5].b.c`, 2 + 1, 4, true},
		{`$.a[?@.price < 10].b.c`, 2 + 1, 4, true},
		{`$..[?@.a]`, 0, 0, false},
	} {
		p := MustParse(tt.query)
		tail := p.plan.keptTail()
		if tail.startPlusOne != tt.startPlusOne || tail.end != tt.end {
			t.Errorf("%s keptTail = %+v, want startPlusOne=%d end=%d", tt.query, tail, tt.startPlusOne, tt.end)
		}
		if got := p.plan.byteEnabled(); got != tt.byteEnabled {
			t.Errorf("%s byteEnabled = %t, want %t", tt.query, got, tt.byteEnabled)
		}
	}

	queries := []string{
		`$.a`, `$..a`, `$..[0,1]`, `$..['a',0]`, `$.a[0,1]`, `$.a[-1]`,
		`$.a[::2]`, `$.a[0:1]`, `$.*`, `$[?@.a]`, `$.a[?@.b].c`,
	}
	byteQueries := 0
	for _, query := range queries {
		p := MustParse(query)
		if !p.plan.byteEnabled() {
			continue
		}
		byteQueries++
		if len(p.plan.segments) != len(p.q.segments) {
			t.Errorf("%s has %d byte plans for %d segments", query, len(p.plan.segments), len(p.q.segments))
			continue
		}
		for i, seg := range p.q.segments {
			mode, byteOK := classifySegment(seg)
			if !byteOK || p.plan.segments[i].mode != mode {
				t.Errorf("%s: byte-enabled segment %d has mode %v; classification = %v, %t", query, i, p.plan.segments[i].mode, mode, byteOK)
			}
		}
	}
	if byteQueries == 0 {
		t.Fatal("no query exercised the byte-plan invariant")
	}
}

// TestPathBackendSelection records which specialized executors are planned,
// including queries whose byte and token capabilities deliberately differ.
func TestPathBackendSelection(t *testing.T) {
	for _, tc := range []struct {
		query      string
		prefix     int
		byte       bool
		descendant bool
		rootInputs int32
	}{
		{`$`, 0, false, false, 0},
		{`$.items[*].id`, 3, true, false, 0},
		{`$.items[::-1].id`, 1, false, false, 0},
		{`$.items[0,*].id`, 1, false, false, 0},
		{`$.items[-1]..id`, 2, true, true, 0},
		{`$.items[2147483648]..id`, 2, strconv.IntSize == 64, strconv.IntSize == 64, 0},
		{`$.items[*]..id`, 2, true, true, 0},
		{`$.items..id[0]`, 1, true, true, 0},
		{`$.items..id.id`, 1, true, false, 0},
		{`$.items..[0]`, 1, true, false, 0},
		{`$.items..[?@.id]`, 1, false, false, 0},
		{`$.items[?@.id == $.target].id`, 0, true, false, 1},
		{`$.items[?@.id >= $.min && @.id < $.max].id`, 0, true, false, 2},
		{`$.items[?@.id == $.items[0].id].id`, 0, true, false, 0},
		{`$.items[?@.id == $.target][::-1]`, 0, false, false, 0},
		{`$..items[?@.id == $.target].id`, 0, true, false, 0},
		{`$.items[?@ == $].id`, 0, false, false, 0},
	} {
		t.Run(tc.query, func(t *testing.T) {
			p := MustParse(tc.query).plan
			for _, wantByte := range []bool{tc.byte, false} {
				prefix := p.streamPrefix()
				var descendant bool
				var rootInputs int32
				if prefix < len(p.segments) {
					descendant = p.segments[prefix].descNameOnly || p.segments[prefix].descendant != nil
					rootInputs = p.segments[prefix].rootInputs
				}
				if prefix != tc.prefix || p.byteEnabled() != wantByte || descendant != tc.descendant || rootInputs != tc.rootInputs {
					t.Fatalf("prefix=%d byte=%t descendant=%t root inputs=%d; want %d, %t, %t, %d",
						prefix, p.byteEnabled(), descendant, rootInputs, tc.prefix, wantByte, tc.descendant, tc.rootInputs)
				}
				p.disableByte() // disabling byte execution must not disable Reader planning
			}
		})
	}
}

// TestExecutionContractMatrix exercises Source × Backend × Output × Terminal.
// Each public terminal must agree on values, order and paths regardless of which
// internal backend evaluates the query.
func TestExecutionContractMatrix(t *testing.T) {
	const doc = `{"items":[{"id":1,"price":5,"name":"a","x":true},{"id":2,"price":15,"name":"b","x":false},{"id":3,"price":8,"name":"c","x":true}],"other":{"id":4},"target":2}`
	queries := []string{
		`$.items[?@.price < 10].name`,
		`$..id`,
		`$..items[*].id`,
		`$.items[*]..id`,
		`$..['id','items','id']`,
		`$.items[-2:].id`,
		`$.items[1,0].id`,
		`$.items[?@.x].*`,
		`$.items[?@.id == $.target].name`, // projected root, with target replay on tokens
	}
	outputs := []string{"Nodes", "Values", "Raw"}
	root := mustParseJSON(t, []byte(doc))
	data := []byte(doc)

	for _, query := range queries {
		path := MustParse(query)
		wantNodes, err := path.Nodes(FromValue(root)).Collect()
		if err != nil {
			t.Fatalf("%s reference: %v", query, err)
		}
		wantValues := nodeValues(wantNodes)
		wantPaths := nodePaths(wantNodes)

		for _, output := range outputs {
			for _, source := range []struct {
				name     string
				backends []contractBackend
				make     func() Source
			}{
				{"Value", []contractBackend{contractAuto}, func() Source { return FromValue(root) }},
				{"JSON", []contractBackend{contractAuto, contractWholeDocument, contractToken, contractByte}, func() Source { return FromJSON(data) }},
				{"Reader", []contractBackend{contractAuto}, func() Source { return FromReader(bytes.NewReader(data)) }},
				{"Decoder", []contractBackend{contractAuto}, func() Source { return FromDecoder(jsontext.NewDecoder(bytes.NewReader(data))) }},
			} {
				for _, backend := range source.backends {
					if backend == contractByte && !path.plan.byteEnabled() {
						continue
					}
					name := query + "/" + output + "/" + source.name + "/" + contractBackendName(backend)
					t.Run(name, func(t *testing.T) {
						p := forceContractBackend(path, backend)

						ops := contractOpsFor(p, source.make, output)
						got, paths, err := ops.collect()
						if err != nil {
							t.Fatalf("Collect: %v", err)
						}
						checkContractValues(t, "Collect", got, wantValues, paths, wantPaths, output == "Nodes")

						got, paths, err = ops.all()
						if err != nil {
							t.Fatalf("All: %v", err)
						}
						checkContractValues(t, "All", got, wantValues, paths, wantPaths, output == "Nodes")

						// The ops construct a fresh one-shot Source for each terminal.
						gotOne, pathOne, err := ops.one()
						switch len(wantValues) {
						case 0:
							if !errors.Is(err, ErrNoMatch) {
								t.Fatalf("One error = %v, want ErrNoMatch", err)
							}
						case 1:
							if err != nil {
								t.Fatalf("One: %v", err)
							}
							checkContractValues(t, "One", []*Value{gotOne}, wantValues, []string{pathOne}, wantPaths, output == "Nodes")
						default:
							if !errors.Is(err, ErrMultipleMatches) {
								t.Fatalf("One error = %v, want ErrMultipleMatches", err)
							}
						}

						gotFirst, pathFirst, found, err := ops.first()
						if err != nil {
							t.Fatalf("First: %v", err)
						}
						if found != (len(wantValues) > 0) {
							t.Fatalf("First found = %t, want %t", found, len(wantValues) > 0)
						}
						if found {
							checkContractValues(t, "First", []*Value{gotFirst}, wantValues[:1], []string{pathFirst}, wantPaths[:1], output == "Nodes")
						}
					})
				}
			}
		}
	}
}

func contractBackendName(backend contractBackend) string {
	switch backend {
	case contractWholeDocument:
		return "whole-document"
	case contractToken:
		return "token"
	case contractByte:
		return "byte"
	default:
		return "auto"
	}
}

func checkContractValues(t *testing.T, op string, got, want []*Value, gotPaths, wantPaths []string, checkPaths bool) {
	t.Helper()
	if len(got) != len(want) || !Array(got...).Equal(Array(want...)) {
		t.Fatalf("%s values = %v, want %v", op, Array(got...), Array(want...))
	}
	if checkPaths && len(gotPaths) != len(wantPaths) {
		t.Fatalf("%s paths = %q, want %q", op, gotPaths, wantPaths)
	}
	if checkPaths {
		for i := range wantPaths {
			if gotPaths[i] != wantPaths[i] {
				t.Fatalf("%s path %d = %q, want %q", op, i, gotPaths[i], wantPaths[i])
			}
		}
	}
}

// TestExecutionCompletionPolicy locks the Source-specific completion rules in
// one place. The invalid tail is after two valid results, so early-stop
// behavior and complete-validation behavior can be distinguished.
func TestExecutionCompletionPolicy(t *testing.T) {
	const bad = `{"items":[{"id":1},{"id":2}],"tail":}`
	path := MustParse(`$.items[*].id`)

	collectValues := func(p *Path, src Source) ([]*Value, error) {
		return p.Values(src).Collect()
	}
	allValues := func(p *Path, src Source) ([]*Value, bool) {
		var values []*Value
		sawErr := false
		for v, err := range p.Values(src).All() {
			if err != nil {
				sawErr = true
				break
			}
			values = append(values, v)
		}
		return values, sawErr
	}
	allStopEarly := func(p *Path, src Source) (sawErr bool) {
		for _, err := range p.Values(src).All() {
			if err != nil {
				return true
			}
			break
		}
		return false
	}

	for _, backend := range []contractBackend{contractToken, contractByte} {
		if backend == contractByte && !path.plan.byteEnabled() {
			t.Fatalf("test query is not byte-simple")
		}
		p := forceContractBackend(path, backend)
		t.Run("JSON/"+contractBackendName(backend), func(t *testing.T) {
			if vals, err := collectValues(p, FromJSON([]byte(bad))); err == nil || vals != nil {
				t.Fatalf("Collect values/error = %v, %v; want error", Array(vals...), err)
			}
			if vals, sawErr := allValues(p, FromJSON([]byte(bad))); !sawErr || len(vals) != 2 {
				t.Fatalf("All = %d values, sawErr=%t; want 2 values and an error", len(vals), sawErr)
			}
			if sawErr := allStopEarly(p, FromJSON([]byte(bad))); sawErr {
				t.Fatal("All reported unread malformed input after the consumer stopped")
			}
			if _, _, err := p.Values(FromJSON([]byte(bad))).First(); err == nil {
				t.Fatal("First succeeded; FromJSON must validate the whole text")
			}
			if _, err := p.Values(FromJSON([]byte(bad))).One(); err == nil {
				t.Fatal("One succeeded; FromJSON must validate the whole text")
			}
		})
	}

	t.Run("Reader", func(t *testing.T) {
		if _, err := collectValues(path, FromReader(bytes.NewReader([]byte(bad)))); err == nil {
			t.Fatal("Collect succeeded on malformed input")
		}
		if vals, sawErr := allValues(path, FromReader(bytes.NewReader([]byte(bad)))); !sawErr || len(vals) != 2 {
			t.Fatalf("All = %d values, sawErr=%t; want 2 values and an error", len(vals), sawErr)
		}
		if sawErr := allStopEarly(path, FromReader(bytes.NewReader([]byte(bad)))); sawErr {
			t.Fatal("All reported unread malformed input after the consumer stopped")
		}
		v, ok, err := path.Values(FromReader(bytes.NewReader([]byte(bad)))).First()
		if err != nil || !ok || v.String() != "1" {
			t.Fatalf("First = %v, %t, %v; want 1, true, nil", v, ok, err)
		}
		if _, err := path.Values(FromReader(bytes.NewReader([]byte(bad)))).One(); !errors.Is(err, ErrMultipleMatches) {
			t.Fatalf("One error = %v, want ErrMultipleMatches", err)
		}
	})

	t.Run("Decoder", func(t *testing.T) {
		makeDecoder := func() Source {
			return FromDecoder(jsontext.NewDecoder(bytes.NewReader([]byte(bad))))
		}
		if _, err := collectValues(path, makeDecoder()); err == nil {
			t.Fatal("Collect succeeded on malformed input")
		}
		if vals, sawErr := allValues(path, makeDecoder()); !sawErr || len(vals) != 2 {
			t.Fatalf("All = %d values, sawErr=%t; want 2 values and an error", len(vals), sawErr)
		}
		if sawErr := allStopEarly(path, makeDecoder()); sawErr {
			t.Fatal("All reported a skip error after the consumer stopped")
		}
		if _, _, err := path.Values(makeDecoder()).First(); err == nil {
			t.Fatal("First succeeded; FromDecoder must report skip errors")
		}
		if _, err := path.Values(makeDecoder()).One(); err == nil || errors.Is(err, ErrMultipleMatches) {
			t.Fatalf("One error = %v; skip error must take precedence over cardinality", err)
		}
	})
}

// A byte descendant validates its whole input subtree before yielding. Token
// sources can produce its ordered matches first, but only Reader.First may
// ignore malformed input later in the current document.
func TestDescendantCompletionAtBoundary(t *testing.T) {
	p := MustParse(`$..id`)
	const bad = `{"inside":[{"id":"\u0061"}],"id":"\u0062","broken":}`
	for _, tc := range []struct {
		name  string
		src   func() Source
		all   []string
		first string
	}{
		{"JSON", func() Source { return FromJSON([]byte(bad)) }, nil, ""},
		{"Reader", func() Source { return FromReader(strings.NewReader(bad)) }, []string{`"\u0062"`, `"\u0061"`}, `"\u0062"`},
		{"Decoder", func() Source { return FromDecoder(jsontext.NewDecoder(strings.NewReader(bad))) }, []string{`"\u0062"`, `"\u0061"`}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := p.Raw(tc.src()).Collect(); err == nil || got != nil {
				t.Fatalf("Collect = %q, %v; want nil and an input error", got, err)
			}
			var prefix []string
			var allErr error
			for raw, err := range p.Raw(tc.src()).All() {
				if err != nil {
					allErr = err
				} else {
					prefix = append(prefix, string(raw))
				}
			}
			if allErr == nil || !slices.Equal(prefix, tc.all) {
				t.Fatalf("All = %q, %v; want %q then an input error", prefix, allErr, tc.all)
			}
			raw, found, err := p.Raw(tc.src()).First()
			if tc.first == "" {
				if err == nil || found || raw != nil {
					t.Fatalf("First = %s, %t, %v; want an input error", raw, found, err)
				}
			} else if err != nil || !found || string(raw) != tc.first {
				t.Fatalf("First = %s, %t, %v; want %s", raw, found, err, tc.first)
			}
		})
	}
}

// Stop while a descendant queue or a root filter (including replay) is still
// active. The shared decoder must leave the next value alone, and text that the
// caller retains must survive reads on that decoder.
func TestTokenBoundaryDecoderCompletion(t *testing.T) {
	for _, tc := range []struct{ name, query, doc, first string }{
		{"Descendant", `$..id`, `{"inside":[{"id":"\u0061"}],"id":"\u0062","tail":0}`, `"\u0062"`},
		{"RootFilter/Before", `$.items[?@.n < $.limit].id`, `{"limit":2,"items":[{"id":"\u0061","n":1},{"id":"next","n":0}],"tail":0}`, `"a"`},
		{"RootFilter/Replay", `$.items[?@.n < $.limit].id`, `{"items":[{"id":"\u0061","n":1},{"id":"next","n":0}],"limit":2,"tail":0}`, `"a"`},
		{"RootFilter/Missing", `$.items[?!$.limit].id`, `{"items":[{"id":"\u0061"},{"id":"next"}],"tail":0}`, `"a"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := MustParse(tc.query)
			for _, stop := range []string{"First", "All"} {
				t.Run(stop, func(t *testing.T) {
					dec := jsontext.NewDecoder(strings.NewReader(`[` + tc.doc + `,42]`))
					if _, err := dec.ReadToken(); err != nil {
						t.Fatal(err)
					}
					results := p.Raw(FromDecoder(dec))
					var retained jsontext.Value
					if stop == "First" {
						raw, found, err := results.First()
						if err != nil || !found {
							t.Fatalf("First: found=%t, %v", found, err)
						}
						retained = raw
					} else {
						for raw, err := range results.All() {
							if err != nil {
								t.Fatal(err)
							}
							retained = bytes.Clone(raw)
							break
						}
					}
					if next, err := dec.ReadValue(); err != nil || string(next) != `42` {
						t.Fatalf("next value = %s, %v; want 42", next, err)
					}
					if string(retained) != tc.first {
						t.Fatalf("retained Raw = %s; want %s", retained, tc.first)
					}
				})
			}
		})
	}
}
