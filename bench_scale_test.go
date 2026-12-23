package jsonpath

import (
	"bytes"
	"runtime"
	"strconv"
	"testing"
)

// benchScales are the document sizes used to observe fixed initialization
// cost, per-element cost, allocation growth and GC pressure. They are nested
// under each benchmark so a tier can select one scale (for example, Huge only
// in the Extended tier) without running the others.
var benchScales = []struct {
	name     string
	elements int
}{
	{"Small", 10},
	{"Medium", 1000},
	{"Large", 20000},
	{"Huge", 200000},
}

type scaleQuery struct {
	name     string
	query    string
	variants []string
}

var scaleQueries = []scaleQuery{
	{"Projection", `$.items[*].id`, []string{"QueryJSON", "Reader", "ParseJSONAndQuery", "RawReader"}},
	{"Filter", `$.items[?@.price < 50].id`, []string{"QueryJSON", "Reader", "ParseJSONAndQuery", "RawReader"}},
	{"NegativeSlice", `$.items[-100:].id`, []string{"QueryJSON", "Reader"}},
	{"NegativeSliceEnd", `$.items[:-1].id`, []string{"QueryJSON", "Reader"}},
	{"Descendant", `$..id`, []string{"QueryJSON", "Reader", "ParseJSONAndQuery"}},
}

func gcCycles() uint32 {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	return mem.NumGC
}

// reportScaleMetrics adds per-element time and GC-cycle metrics to the standard
// ns/op, B/op and allocs/op output. Comparing scales makes the fixed and
// per-element parts visible, while gc/op shows allocation pressure.
func reportScaleMetrics(b *testing.B, elements int, gcBefore uint32) {
	b.Helper()
	if elapsed := b.Elapsed().Seconds(); elapsed > 0 && b.N > 0 {
		b.ReportMetric(elapsed*1e9/float64(b.N*elements), "ns/elem")
	}
	b.ReportMetric(float64(gcCycles()-gcBefore)/float64(b.N), "gc/op")
}

// BenchmarkScale measures decoding, projection, filtering, negative windows
// and descendants across Small (10), Medium (1,000), Large (20,000) and Huge
// (200,000) documents. Each case reports ns/op, MB/s, B/op, allocs/op, ns/elem
// and gc/op. The ParseJSONAndQuery and Reader/QueryJSON/RawReader variants
// expose where whole-document decoding, byte evaluation and token streaming
// cross over as the input grows.
func BenchmarkScale(b *testing.B) {
	for _, scale := range benchScales {
		b.Run(scale.name, func(b *testing.B) {
			data := largeDocument(scale.elements)
			b.Run("ParseJSON/Decode", func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				b.ReportAllocs()
				gcBefore := gcCycles()
				for b.Loop() {
					if _, err := ParseJSON(data); err != nil {
						b.Fatal(err)
					}
				}
				reportScaleMetrics(b, scale.elements, gcBefore)
			})

			for _, q := range scaleQueries {
				p := MustParse(q.query)
				for _, variant := range q.variants {
					b.Run(q.name+"/"+variant, func(b *testing.B) {
						b.SetBytes(int64(len(data)))
						b.ReportAllocs()
						gcBefore := gcCycles()
						for b.Loop() {
							switch variant {
							case "QueryJSON":
								for _, err := range p.Values(FromJSON(data)).All() {
									if err != nil {
										b.Fatal(err)
									}
								}
							case "Reader":
								for _, err := range p.Values(FromReader(bytes.NewReader(data))).All() {
									if err != nil {
										b.Fatal(err)
									}
								}
							case "ParseJSONAndQuery":
								root, err := ParseJSON(data)
								if err != nil {
									b.Fatal(err)
								}
								for _, err := range p.Values(FromValue(root)).All() {
									if err != nil {
										b.Fatal(err)
									}
								}
							case "RawReader":
								for _, err := range p.Raw(FromReader(bytes.NewReader(data))).All() {
									if err != nil {
										b.Fatal(err)
									}
								}
							default:
								b.Fatalf("unknown variant %q", variant)
							}
						}
						reportScaleMetrics(b, scale.elements, gcBefore)
					})
				}
			}
		})
	}
}

// Build the expected IDs from largeDocument's layout, independently of any
// query engine. Descendant visits skip before items, both numbered from zero.
func scaleExpectedIDs(name string, n int) []int {
	var ids []int
	for i := range n {
		switch name {
		case "Filter":
			if i%100 >= 50 {
				continue
			}
		case "NegativeSlice":
			if i < n-100 {
				continue
			}
		case "NegativeSliceEnd":
			if i == n-1 {
				continue
			}
		case "Projection", "Descendant":
		default:
			panic("unknown scale query: " + name)
		}
		ids = append(ids, i)
	}
	if name == "Descendant" {
		ids = append(ids, ids...)
	}
	return ids
}

func scaleVariantIDs(t *testing.T, p *Path, data []byte, variant string) []string {
	t.Helper()
	var ids []string
	var src Source
	switch variant {
	case "QueryJSON":
		src = FromJSON(data)
	case "Reader":
		src = FromReader(bytes.NewReader(data))
	case "ParseJSONAndQuery":
		root, err := ParseJSON(data)
		if err != nil {
			t.Fatal(err)
		}
		src = FromValue(root)
	case "RawReader":
		for v, err := range p.Raw(FromReader(bytes.NewReader(data))).All() {
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, string(v))
		}
		return ids
	default:
		t.Fatalf("unknown variant %q", variant)
	}
	for v, err := range p.Values(src).All() {
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, string(v.AppendJSON(nil)))
	}
	return ids
}

// Check every benchmark variant outside the timed loop, including result order.
func TestBenchmarkScaleQueries(t *testing.T) {
	for _, scale := range benchScales[:2] {
		data := largeDocument(scale.elements)
		for _, q := range scaleQueries {
			p := MustParse(q.query)
			want := scaleExpectedIDs(q.name, scale.elements)
			for _, variant := range q.variants {
				t.Run(scale.name+"/"+q.name+"/"+variant, func(t *testing.T) {
					got := scaleVariantIDs(t, p, data, variant)
					if len(got) != len(want) {
						t.Fatalf("selected %d values, want %d", len(got), len(want))
					}
					for i, id := range got {
						if id != strconv.Itoa(want[i]) {
							t.Fatalf("result %d: got %s, want %d", i, id, want[i])
						}
					}
				})
			}
		}
	}
}
