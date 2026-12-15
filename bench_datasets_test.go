package jsonpath

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

// benchDataset is one synthetic JSON input used by BenchmarkDatasetParseJSON
// and BenchmarkDatasetQueryJSON. The documents cover shapes that stress
// different parts of the byte scanner and duplicate-name handling.
type benchDataset struct {
	name  string
	data  []byte
	query string
	want  int
}

// benchmarkDatasets returns a fresh set of documents covering long ASCII
// strings, mixed Unicode text, frequent escapes, wide objects with colliding
// names, wide objects with varied names, and pretty-printed whitespace.
func benchmarkDatasets() []benchDataset {
	var datasets []benchDataset

	// Long ASCII strings exercise the eight-byte SWAR scan without any
	// escapes or non-ASCII runs.
	{
		longASCII := strings.Repeat("abcdefghij", 410)
		var b bytes.Buffer
		b.WriteString(`{"items":[`)
		const n = 256
		for i := range n {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"id":%d,"text":"%s","note":"tail-%d"}`, i, longASCII, i)
		}
		b.WriteString(`]}`)
		datasets = append(datasets, benchDataset{
			name:  "long_ascii",
			data:  b.Bytes(),
			query: "$..id",
			want:  n,
		})
	}

	// Mixed ASCII and non-ASCII text exercises per-run UTF-8 validation.
	{
		text := strings.Repeat("abc", 300) +
			strings.Repeat("中文😀é", 120) +
			strings.Repeat("xyz", 300)
		var b bytes.Buffer
		b.WriteString(`{"items":[`)
		const n = 256
		for i := range n {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"id":%d,"text":"%s"}`, i, text)
		}
		b.WriteString(`]}`)
		datasets = append(datasets, benchDataset{
			name:  "unicode_mixed",
			data:  b.Bytes(),
			query: "$..id",
			want:  n,
		})
	}

	// Escape-heavy strings keep scanJSONString in its per-escape path.
	{
		escaped := strings.Repeat(`abc\"def\\ghi\njkl\u4e2dmno\/pqr\ud83d\ude00`, 16)
		var b bytes.Buffer
		b.WriteString(`{"items":[`)
		const n = 1024
		for i := range n {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"id":%d,"text":"%s"}`, i, escaped)
		}
		b.WriteString(`]}`)
		datasets = append(datasets, benchDataset{
			name:  "escape_heavy",
			data:  b.Bytes(),
			query: "$..id",
			want:  n,
		})
	}

	// Wide objects with equal-length, equal-prefix names stress bloom-filter
	// collisions below dupNameThreshold.
	{
		var b bytes.Buffer
		b.WriteString(`{"items":[`)
		const n = 512
		for i := range n {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"id":%d`, i)
			for j := range 60 {
				fmt.Fprintf(&b, `,"item%03d":%d`, j, j)
			}
			b.WriteByte('}')
		}
		b.WriteString(`]}`)
		datasets = append(datasets, benchDataset{
			name:  "wide_sameprefix",
			data:  b.Bytes(),
			query: "$..id",
			want:  n,
		})
	}

	// Wide objects with names spread across lengths, first bytes and last
	// bytes give the bloom filter a well-distributed workload.
	{
		keys := make([]string, 60)
		for j := range keys {
			keys[j] = fmt.Sprintf("%c_%d_%s", 'a'+j%26, j, strings.Repeat("k", j%7))
		}
		var b bytes.Buffer
		b.WriteString(`{"items":[`)
		const n = 512
		for i := range n {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"id":%d`, i)
			for j, key := range keys {
				fmt.Fprintf(&b, `,%q:%d`, key, j)
			}
			b.WriteByte('}')
		}
		b.WriteString(`]}`)
		datasets = append(datasets, benchDataset{
			name:  "wide_varied",
			data:  b.Bytes(),
			query: "$..id",
			want:  n,
		})
	}

	// Pretty-printed objects exercise whitespace skipping and short names and
	// strings with indentation between every token.
	{
		text := strings.Repeat("indented text ", 12)
		var b bytes.Buffer
		b.WriteString("{\n  \"items\": [\n")
		const n = 1024
		for i := range n {
			if i > 0 {
				b.WriteString(",\n")
			}
			fmt.Fprintf(&b,
				"    {\n      \"id\": %d,\n      \"name\": \"item-%d\",\n      \"tags\": [\n        \"alpha\",\n        \"beta\"\n      ],\n      \"text\": \"%s\"\n    }",
				i, i, text)
		}
		b.WriteString("\n  ]\n}\n")
		datasets = append(datasets, benchDataset{
			name:  "pretty_whitespace",
			data:  b.Bytes(),
			query: "$..id",
			want:  n,
		})
	}

	return datasets
}

// TestBenchmarkDatasets checks that every benchmark document is valid and
// that its query returns the expected number of values.
func TestBenchmarkDatasets(t *testing.T) {
	for _, ds := range benchmarkDatasets() {
		t.Run(ds.name, func(t *testing.T) {
			if _, err := ParseJSON(ds.data); err != nil {
				t.Fatalf("ParseJSON: %v", err)
			}
			values, err := MustParse(ds.query).Values(FromJSON(ds.data)).Collect()
			if err != nil {
				t.Fatalf("QueryJSON: %v", err)
			}
			if len(values) != ds.want {
				t.Fatalf("selected %d values, want %d", len(values), ds.want)
			}
		})
	}
}

// BenchmarkDatasetParseJSON measures full decoding of the varied benchmark
// documents.
func BenchmarkDatasetParseJSON(b *testing.B) {
	for _, ds := range benchmarkDatasets() {
		b.Run(ds.name, func(b *testing.B) {
			b.SetBytes(int64(len(ds.data)))
			b.ReportAllocs()
			for b.Loop() {
				if _, err := ParseJSON(ds.data); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkDatasetQueryJSON measures the byte-streaming query path on the same
// documents: every value outside the selected names must be scanned and
// skipped without materializing it.
func BenchmarkDatasetQueryJSON(b *testing.B) {
	for _, ds := range benchmarkDatasets() {
		p := MustParse(ds.query)
		b.Run(ds.name, func(b *testing.B) {
			b.SetBytes(int64(len(ds.data)))
			b.ReportAllocs()
			for b.Loop() {
				values, err := p.Values(FromJSON(ds.data)).Collect()
				if err != nil {
					b.Fatal(err)
				}
				if len(values) != ds.want {
					b.Fatalf("selected %d values, want %d", len(values), ds.want)
				}
			}
		})
	}
}
