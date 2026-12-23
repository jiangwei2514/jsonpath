package main

import (
	"fmt"
	"math"
	"strings"
	"testing"
)

func fixture(count, procs int) ([]byte, metadata) {
	var b strings.Builder
	b.WriteString("goos: windows\ngoarch: amd64\npkg: github.com/jiangwei2514/jsonpath/benchmarks\ncpu: Test CPU\n")
	suffix := ""
	if procs != 1 {
		suffix = fmt.Sprintf("-%d", procs)
	}
	for _, group := range []struct {
		name string
		rows []row
	}{{"EndToEnd", endToEndRows}, {"QueryOnly", queryOnlyRows}} {
		for _, scenario := range scenarios {
			for _, row := range group.rows {
				for i := range count {
					fmt.Fprintf(&b, "Benchmark%s/%s/%s%s 10 %d ns/op 123.45 MB/s %d B/op %d allocs/op\n", group.name, scenario, row.key, suffix, 1000+i*200, 1024+i*1024, 1+i)
				}
			}
		}
	}
	b.WriteString("PASS\nok github.com/jiangwei2514/jsonpath/benchmarks 1.234s\n")
	m := metadata{
		MeasuredAt: "2026-11-20T12:00:00Z", Revision: "abc1234", GoVersion: "go1.27.1", Benchtime: "1s", Count: count,
		OS: "windows", Arch: "amd64", CPU: "Test CPU", GOMAXPROCS: procs, Dependencies: make(map[string]string),
	}
	for _, dep := range dependencies {
		m.Dependencies[dep.key] = "v1.2.3"
	}
	return []byte(b.String()), m
}

func TestParseAndRender(t *testing.T) {
	for _, procs := range []int{1, 16} {
		t.Run(fmt.Sprint(procs), func(t *testing.T) {
			raw, m := fixture(2, procs)
			r, err := parseReport(raw)
			if err != nil {
				t.Fatal(err)
			}
			if err := validateReport(r, m); err != nil {
				t.Fatal(err)
			}
			if len(r.cases) != 64 {
				t.Fatalf("got %d cases", len(r.cases))
			}
			sections := renderSections(r, m)
			for _, want := range []string{"**2026-11-20**", "`abc1234`", "64 cases", "-count=2", "18.2%–18.2%", fmt.Sprintf("GOMAXPROCS=%d", procs)} {
				if !strings.Contains(sections["METADATA"], want) {
					t.Errorf("metadata missing %q: %s", want, sections["METADATA"])
				}
			}
			if !strings.Contains(sections["END-TO-END"], "1.10 µs / 1.50 KiB") {
				t.Error("wrong end-to-end medians")
			}
			if !strings.Contains(sections["QUERY-ONLY"], "1.10 µs / 1.5") {
				t.Error("wrong query-only medians")
			}
			if strings.Count(sections["END-TO-END"], "\n") != 11 || strings.Count(sections["QUERY-ONLY"], "\n") != 7 {
				t.Error("wrong table row count")
			}
			if !strings.Contains(sections["VERSIONS"], "ojg v1.2.3") {
				t.Error("missing dependency version")
			}
			m.WorkingTreeDirty = true
			if !strings.Contains(renderSections(r, m)["METADATA"], "uncommitted working-tree changes") {
				t.Error("dirty revision not disclosed")
			}
		})
	}
}

func TestTableAPILabels(t *testing.T) {
	raw, m := fixture(2, 16)
	r, err := parseReport(raw)
	if err != nil {
		t.Fatal(err)
	}
	sections := renderSections(r, m)
	for _, group := range []struct {
		section string
		rows    []row
		want    []row
	}{
		{
			section: "END-TO-END",
			rows:    endToEndRows,
			want: []row{
				{"this/BytesRaw", "This library `p.Raw(FromJSON(data)).All()`"},
				{"this/BytesValues", "This library `p.Values(FromJSON(data)).All()`"},
				{"this/BytesCollect", "This library `p.Values(FromJSON(data)).Collect()`"},
				{"this/Stream", "This library `p.Values(FromReader(r)).All()`"},
				{"this/StreamRaw", "This library `p.Raw(FromReader(r)).All()`"},
				{"this/ParseJSON+Query", "This library `ParseJSON` + `p.Values(FromValue(v)).Collect()`"},
			},
		},
		{
			section: "QUERY-ONLY",
			rows:    queryOnlyRows,
			want: []row{
				{"this/QueryValues", "This library `p.Values(FromValue(v)).Collect()`"},
				{"this/Query", "This library `p.Nodes(FromValue(v)).Collect()`"},
			},
		},
	} {
		t.Run(group.section, func(t *testing.T) {
			if len(group.rows) < len(group.want) {
				t.Fatalf("got %d rows, want at least %d", len(group.rows), len(group.want))
			}
			for i, want := range group.want {
				if got := group.rows[i]; got != want {
					t.Errorf("row %d = %+v, want %+v", i, got, want)
				}
				if !strings.Contains(sections[group.section], "| "+want.label+" |") {
					t.Errorf("table missing current API label %q", want.label)
				}
			}
		})
	}
}

func TestRejectInvalidReports(t *testing.T) {
	raw, m := fixture(2, 16)
	text := string(raw)
	first := "BenchmarkEndToEnd/Project/this/Stream-16 10 1000 ns/op 123.45 MB/s 1024 B/op 1 allocs/op\n"
	cases := map[string]string{
		"missing sample": strings.Replace(text, first, "", 1),
		"missing pass":   strings.Replace(text, "PASS\n", "", 1),
		"failed":         text + "FAIL\n",
		"nan":            strings.Replace(text, "1000 ns/op", "NaN ns/op", 1),
		"infinity":       strings.Replace(text, "1000 ns/op", "+Inf ns/op", 1),
		"zero time":      strings.Replace(text, "1000 ns/op", "0 ns/op", 1),
		"negative":       strings.Replace(text, "1024 B/op", "-1 B/op", 1),
		"missing allocs": strings.Replace(text, " 1 allocs/op", "", 1),
		"zero loops":     strings.Replace(text, " 10 1000 ns/op", " 0 1000 ns/op", 1),
		"mixed procs":    strings.Replace(text, "Stream-16", "Stream-8", 1),
		"unknown case":   strings.Replace(text, "/this/Stream-16", "/unknown-16", 1),
		"extra sample":   first + text,
		"mixed CPU":      text + "cpu: Other CPU\n",
	}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			r, err := parseReport([]byte(text))
			if err == nil {
				err = validateReport(r, m)
			}
			if err == nil {
				t.Fatal("invalid results accepted")
			}
		})
	}
	r, err := parseReport(raw)
	if err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*metadata){
		func(m *metadata) { m.Count = 8 },
		func(m *metadata) { m.CPU = "Other CPU" },
		func(m *metadata) { m.MeasuredAt = "invalid" },
		func(m *metadata) { m.Dependencies = nil },
		func(m *metadata) { m.GoVersion = "" },
	} {
		changed := m
		mutate(&changed)
		if err := validateReport(r, changed); err == nil {
			t.Error("invalid metadata accepted")
		}
	}
}

func markerDocument(newline string) []byte {
	var b strings.Builder
	b.WriteString("unchanged prefix" + newline)
	for _, name := range []string{"METADATA", "VERSIONS", "END-TO-END", "QUERY-ONLY"} {
		fmt.Fprintf(&b, "<!-- BEGIN BENCHMARK %s -->%sold%s<!-- END BENCHMARK %s -->%s", name, newline, newline, name, newline)
		b.WriteString("unchanged between " + name + newline)
	}
	b.WriteString("unchanged suffix" + newline)
	return []byte(b.String())
}

func TestReplaceSections(t *testing.T) {
	for _, newline := range []string{"\n", "\r\n"} {
		original := markerDocument(newline)
		sections := emptySections()
		for key := range sections {
			sections[key] = "new " + key + "\nsecond line"
		}
		updated, err := replaceSections(original, sections)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"unchanged prefix", "unchanged between METADATA", "unchanged suffix", "new QUERY-ONLY" + newline + "second line"} {
			if !strings.Contains(string(updated), want) {
				t.Errorf("missing %q", want)
			}
		}
		if strings.Contains(string(updated), "old") {
			t.Error("old generated content survived")
		}
		if newline == "\r\n" && strings.Contains(strings.ReplaceAll(string(updated), "\r\n", ""), "\n") {
			t.Error("CRLF not preserved")
		}
		again, err := replaceSections(updated, sections)
		if err != nil || string(again) != string(updated) {
			t.Error("replacement is not idempotent")
		}
	}
	original := string(markerDocument("\n"))
	for _, text := range []string{
		strings.Replace(original, "<!-- BEGIN BENCHMARK METADATA -->", "", 1),
		original + "<!-- END BENCHMARK QUERY-ONLY -->",
		strings.ReplaceAll(strings.ReplaceAll(original, "BEGIN BENCHMARK METADATA", "TEMP"), "END BENCHMARK METADATA", "BEGIN BENCHMARK METADATA"),
	} {
		if _, err := replaceSections([]byte(text), emptySections()); err == nil {
			t.Error("invalid markers accepted")
		}
	}
}

func TestMedianAndUnits(t *testing.T) {
	for _, values := range [][]float64{{3, 1, 2}, {4, 1, 3, 2}} {
		got := median(values)
		want := 2.0
		if len(values) == 4 {
			want = 2.5
		}
		if math.Abs(got-want) > 1e-9 {
			t.Errorf("median(%v) = %v", values, got)
		}
		if values[0] == 1 {
			t.Error("median mutated input")
		}
	}
	for value, want := range map[float64]string{0.5: "0.50 ns", 42: "42.00 ns", 1200: "1.20 µs", 2e6: "2.00 ms", 3e9: "3.00 s"} {
		if got := formatTime(value); got != want {
			t.Errorf("formatTime(%v) = %q, want %q", value, got, want)
		}
	}
	for value, want := range map[float64]string{0: "0 B", 12.5: "12.5 B", 1024: "1.00 KiB", 1048576: "1.00 MiB"} {
		if got := formatBytes(value); got != want {
			t.Errorf("formatBytes(%v) = %q, want %q", value, got, want)
		}
	}
}
