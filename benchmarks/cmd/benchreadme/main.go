package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type row struct {
	key   string
	label string
}

var scenarios = []string{"Project", "Filter", "Single", "Descendant"}
var endToEndRows = []row{
	{"this/BytesRaw", "This library `p.Raw(FromJSON(data)).All()`"},
	{"this/BytesValues", "This library `p.Values(FromJSON(data)).All()`"},
	{"this/BytesCollect", "This library `p.Values(FromJSON(data)).Collect()`"},
	{"this/Stream", "This library `p.Values(FromReader(r)).All()`"},
	{"this/StreamRaw", "This library `p.Raw(FromReader(r)).All()`"},
	{"this/ParseJSON+Query", "This library `ParseJSON` + `p.Values(FromValue(v)).Collect()`"},
	{"ojg", "ojg"},
	{"theory", "theory"},
	{"AsaiYusuke", "AsaiYusuke"},
	{"PaesslerAG", "PaesslerAG"},
}
var queryOnlyRows = []row{
	{"this/QueryValues", "This library `p.Values(FromValue(v)).Collect()`"},
	{"this/Query", "This library `p.Nodes(FromValue(v)).Collect()`"},
	{"AsaiYusuke", "AsaiYusuke"},
	{"ojg", "ojg"},
	{"theory", "theory"},
	{"PaesslerAG", "PaesslerAG"},
}
var dependencies = []row{
	{"github.com/AsaiYusuke/jsonpath/v2", "AsaiYusuke/jsonpath/v2"},
	{"github.com/ohler55/ojg", "ojg"},
	{"github.com/theory/jsonpath", "theory/jsonpath"},
	{"github.com/PaesslerAG/jsonpath", "PaesslerAG/jsonpath"},
}

type sample struct {
	ns     float64
	bytes  float64
	allocs float64
}

type report struct {
	cases map[string][]sample
	os    string
	arch  string
	cpu   string
	procs int
}

type metadata struct {
	MeasuredAt       string            `json:"measured_at"`
	Revision         string            `json:"revision"`
	WorkingTreeDirty bool              `json:"working_tree_dirty"`
	GoVersion        string            `json:"go_version"`
	Benchtime        string            `json:"benchtime"`
	Count            int               `json:"count"`
	OS               string            `json:"os"`
	Arch             string            `json:"arch"`
	CPU              string            `json:"cpu"`
	GOMAXPROCS       int               `json:"gomaxprocs"`
	Dependencies     map[string]string `json:"dependencies"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "benchreadme:", err)
		os.Exit(1)
	}
}

func run() error {
	readme := flag.String("readme", "../README.md", "README to update (run from benchmarks/)")
	outDir := flag.String("outdir", "results", "directory for raw output and metadata")
	input := flag.String("input", "", "reuse saved benchmark output instead of running benchmarks")
	metaFile := flag.String("metadata", "", "metadata for -input (defaults to the same name with .json)")
	benchtime := flag.String("benchtime", "1s", "Go benchmark duration or iteration count")
	count := flag.Int("count", 8, "samples per case; at least 2")
	flag.Parse()
	if flag.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments")
	}
	original, err := os.ReadFile(*readme)
	if err != nil {
		return err
	}
	if _, err := replaceSections(original, emptySections()); err != nil {
		return err
	}

	var raw []byte
	var m metadata
	if *input != "" {
		raw, err = os.ReadFile(*input)
		if err != nil {
			return err
		}
		path := *metaFile
		if path == "" {
			path = strings.TrimSuffix(*input, filepath.Ext(*input)) + ".json"
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read saved metadata: %w", err)
		}
		if err := json.Unmarshal(data, &m); err != nil {
			return err
		}
	} else {
		if *metaFile != "" {
			return fmt.Errorf("-metadata requires -input")
		}
		if *count < 2 {
			return fmt.Errorf("-count must be at least 2")
		}
		if _, err := time.ParseDuration(*benchtime); err != nil {
			n, parseErr := strconv.ParseUint(strings.TrimSuffix(*benchtime, "x"), 10, 64)
			if !strings.HasSuffix(*benchtime, "x") || parseErr != nil || n == 0 {
				return fmt.Errorf("invalid -benchtime %q", *benchtime)
			}
		} else if d, _ := time.ParseDuration(*benchtime); d <= 0 {
			return fmt.Errorf("-benchtime must be positive")
		}
		m, err = collectMetadata(*benchtime, *count)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(*outDir, 0755); err != nil {
			return err
		}
		f, err := os.CreateTemp(*outDir, time.Now().UTC().Format("20060102T150405Z")+"-*.txt")
		if err != nil {
			return err
		}
		var output bytes.Buffer
		cmd := exec.Command("go", "test", "-mod=readonly", "-run", "^$", "-bench", "^(BenchmarkEndToEnd|BenchmarkQueryOnly)$", "-benchmem", "-benchtime="+*benchtime, "-count="+strconv.Itoa(*count))
		cmd.Stdout = io.MultiWriter(os.Stdout, &output, f)
		cmd.Stderr = cmd.Stdout
		runErr := cmd.Run()
		closeErr := f.Close()
		fmt.Fprintln(os.Stdout, "Raw results:", f.Name())
		if runErr != nil {
			return fmt.Errorf("benchmark failed; README unchanged: %w", runErr)
		}
		if closeErr != nil {
			return closeErr
		}
		raw = output.Bytes()
		r, err := parseReport(raw)
		if err != nil {
			return err
		}
		m.OS, m.Arch, m.CPU, m.GOMAXPROCS = r.os, r.arch, r.cpu, r.procs
		if err := validateReport(r, m); err != nil {
			return err
		}
		data, err := json.MarshalIndent(m, "", "  ")
		if err != nil {
			return err
		}
		path := strings.TrimSuffix(f.Name(), ".txt") + ".json"
		if err := os.WriteFile(path, append(data, '\n'), 0644); err != nil {
			return err
		}
		fmt.Fprintln(os.Stdout, "Metadata:", path)
	}

	r, err := parseReport(raw)
	if err != nil {
		return err
	}
	if err := validateReport(r, m); err != nil {
		return err
	}
	sections := renderSections(r, m)
	updated, err := replaceSections(original, sections)
	if err != nil {
		return err
	}
	current, err := os.ReadFile(*readme)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, original) {
		return fmt.Errorf("README changed during the run; reuse saved results with -input")
	}
	if err := os.WriteFile(*readme, updated, 0644); err != nil {
		return err
	}
	fmt.Fprintln(os.Stdout, "Updated:", *readme)
	return nil
}

func commandOutput(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	data, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(data)))
	}
	return strings.TrimSpace(string(data)), nil
}

func collectMetadata(benchtime string, count int) (metadata, error) {
	m := metadata{MeasuredAt: time.Now().UTC().Format(time.RFC3339), Benchtime: benchtime, Count: count}
	var err error
	m.Revision, err = commandOutput("git", "rev-parse", "--short", "HEAD")
	if err != nil {
		return m, err
	}
	status, err := commandOutput("git", "status", "--porcelain")
	if err != nil {
		return m, err
	}
	m.WorkingTreeDirty = status != ""
	m.GoVersion, err = commandOutput("go", "env", "GOVERSION")
	if err != nil {
		return m, err
	}
	args := []string{"list", "-mod=readonly", "-m", "-json"}
	for _, dep := range dependencies {
		args = append(args, dep.key)
	}
	output, err := commandOutput("go", args...)
	if err != nil {
		return m, err
	}
	m.Dependencies = make(map[string]string)
	decoder := json.NewDecoder(strings.NewReader(output))
	for decoder.More() {
		var module struct {
			Path    string
			Version string
			Replace *struct{ Path, Version string }
		}
		if err := decoder.Decode(&module); err != nil {
			return m, err
		}
		version := module.Version
		if module.Replace != nil {
			return m, fmt.Errorf("comparison dependency %s is replaced; pinned-version reporting is not supported", module.Path)
		}
		m.Dependencies[module.Path] = version
	}
	return m, nil
}

var benchmarkName = regexp.MustCompile(`^Benchmark(EndToEnd|QueryOnly)/([^/]+)/(.*?)(?:-([0-9]+))?$`)

func parseReport(raw []byte) (report, error) {
	r := report{cases: make(map[string][]sample)}
	passed := false
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		for prefix, value := range map[string]*string{"goos: ": &r.os, "goarch: ": &r.arch, "cpu: ": &r.cpu} {
			if strings.HasPrefix(line, prefix) {
				text := strings.TrimPrefix(line, prefix)
				if *value != "" && *value != text {
					return r, fmt.Errorf("mixed benchmark environments")
				}
				*value = text
			}
		}
		if line == "PASS" {
			passed = true
		}
		if strings.HasPrefix(line, "FAIL") || strings.HasPrefix(line, "--- FAIL") {
			return r, fmt.Errorf("failed benchmark output")
		}
		if !strings.HasPrefix(line, "Benchmark") {
			continue
		}
		fields := strings.Fields(line)
		name := benchmarkName.FindStringSubmatch(fields[0])
		if name == nil || len(fields) < 8 || len(fields)%2 != 0 {
			return r, fmt.Errorf("malformed benchmark line: %s", line)
		}
		iterations, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil || iterations == 0 {
			return r, fmt.Errorf("invalid iteration count: %s", line)
		}
		procs := 1
		if name[4] != "" {
			procs, err = strconv.Atoi(name[4])
			if err != nil {
				return r, fmt.Errorf("invalid GOMAXPROCS: %w", err)
			}
		}
		if procs < 1 || (r.procs != 0 && r.procs != procs) {
			return r, fmt.Errorf("invalid or mixed GOMAXPROCS")
		}
		r.procs = procs
		metrics := make(map[string]float64)
		for i := 2; i < len(fields); i += 2 {
			value, err := strconv.ParseFloat(fields[i], 64)
			if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
				return r, fmt.Errorf("invalid benchmark metric: %s", line)
			}
			if _, exists := metrics[fields[i+1]]; exists {
				return r, fmt.Errorf("duplicate metric: %s", line)
			}
			metrics[fields[i+1]] = value
		}
		for _, unit := range []string{"ns/op", "B/op", "allocs/op"} {
			if _, ok := metrics[unit]; !ok {
				return r, fmt.Errorf("missing %s: %s", unit, line)
			}
		}
		if metrics["ns/op"] == 0 {
			return r, fmt.Errorf("zero benchmark time: %s", line)
		}
		key := name[1] + "/" + name[2] + "/" + name[3]
		r.cases[key] = append(r.cases[key], sample{metrics["ns/op"], metrics["B/op"], metrics["allocs/op"]})
	}
	if err := scanner.Err(); err != nil {
		return r, err
	}
	if !passed {
		return r, fmt.Errorf("benchmark output has no PASS; README unchanged")
	}
	return r, nil
}

func validateReport(r report, m metadata) error {
	if _, err := time.Parse(time.RFC3339, m.MeasuredAt); err != nil {
		return fmt.Errorf("invalid measurement date: %w", err)
	}
	if m.Count < 2 || m.Revision == "" || m.GoVersion == "" || m.Benchtime == "" {
		return fmt.Errorf("incomplete measurement metadata")
	}
	if r.os == "" || r.arch == "" || r.cpu == "" || r.procs < 1 || r.os != m.OS || r.arch != m.Arch || r.cpu != m.CPU || r.procs != m.GOMAXPROCS {
		return fmt.Errorf("missing environment or metadata does not match raw output")
	}
	for _, dep := range dependencies {
		if m.Dependencies[dep.key] == "" {
			return fmt.Errorf("missing version for %s", dep.key)
		}
	}
	expected := make(map[string]bool)
	for group, rows := range map[string][]row{"EndToEnd": endToEndRows, "QueryOnly": queryOnlyRows} {
		for _, scenario := range scenarios {
			for _, row := range rows {
				key := group + "/" + scenario + "/" + row.key
				expected[key] = true
				if len(r.cases[key]) != m.Count {
					return fmt.Errorf("%s: got %d samples, want %d", key, len(r.cases[key]), m.Count)
				}
			}
		}
	}
	for key := range r.cases {
		if !expected[key] {
			return fmt.Errorf("unexpected benchmark case %s; update the table mapping", key)
		}
	}
	return nil
}

func median(values []float64) float64 {
	values = append([]float64(nil), values...)
	sort.Float64s(values)
	n := len(values)
	if n%2 == 1 {
		return values[n/2]
	}
	return (values[n/2-1] + values[n/2]) / 2
}

func formatTime(ns float64) string {
	for _, unit := range []struct {
		scale float64
		name  string
	}{{1e9, "s"}, {1e6, "ms"}, {1e3, "µs"}, {1, "ns"}} {
		if ns >= unit.scale {
			return fmt.Sprintf("%.2f %s", ns/unit.scale, unit.name)
		}
	}
	return fmt.Sprintf("%.2f ns", ns)
}

func formatBytes(n float64) string {
	if n >= 1024*1024 {
		return fmt.Sprintf("%.2f MiB", n/(1024*1024))
	}
	if n >= 1024 {
		return fmt.Sprintf("%.2f KiB", n/1024)
	}
	return strconv.FormatFloat(n, 'f', -1, 64) + " B"
}

func renderTable(r report, group string, rows []row) string {
	var b strings.Builder
	b.WriteString("| Implementation | Projection | Filter | Single | Descendant |\n| --- | --- | --- | --- | --- |\n")
	for _, row := range rows {
		fmt.Fprintf(&b, "| %s |", row.label)
		for _, scenario := range scenarios {
			var times, allocations []float64
			for _, s := range r.cases[group+"/"+scenario+"/"+row.key] {
				times = append(times, s.ns)
				if group == "EndToEnd" {
					allocations = append(allocations, s.bytes)
				} else {
					allocations = append(allocations, s.allocs)
				}
			}
			allocation := strconv.FormatFloat(median(allocations), 'f', -1, 64)
			if group == "EndToEnd" {
				allocation = formatBytes(median(allocations))
			}
			fmt.Fprintf(&b, " %s / %s |", formatTime(median(times)), allocation)
		}
		b.WriteByte('\n')
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func emptySections() map[string]string {
	return map[string]string{"METADATA": "", "VERSIONS": "", "END-TO-END": "", "QUERY-ONLY": ""}
}

func renderSections(r report, m metadata) map[string]string {
	minSpread, maxSpread := math.Inf(1), 0.0
	for _, samples := range r.cases {
		var times []float64
		for _, s := range samples {
			times = append(times, s.ns)
		}
		sort.Float64s(times)
		spread := 100 * (times[len(times)-1] - times[0]) / median(times)
		minSpread, maxSpread = math.Min(minSpread, spread), math.Max(maxSpread, spread)
	}
	date, _ := time.Parse(time.RFC3339, m.MeasuredAt)
	dirty := ""
	if m.WorkingTreeDirty {
		dirty = " with uncommitted working-tree changes"
	}
	sections := emptySections()
	sections["METADATA"] = fmt.Sprintf("Measured on **%s** using revision `%s`%s:\n\n- **Environment**: %s, %s, %s/%s, `GOMAXPROCS=%d`.\n- **Method**: %d cases run serially with `-benchtime=%s -count=%d`; each metric is the median of %d samples. Time spread `(max - min) / median` was %.1f%%–%.1f%%; small differences are not reliable rankings.", date.Format("2006-01-02"), m.Revision, dirty, m.CPU, m.GoVersion, m.OS, m.Arch, m.GOMAXPROCS, len(r.cases), m.Benchtime, m.Count, m.Count, minSpread, maxSpread)
	var versions []string
	for _, dep := range dependencies {
		versions = append(versions, dep.label+" "+m.Dependencies[dep.key])
	}
	sections["VERSIONS"] = "Versions: " + strings.Join(versions, ", ") + "."
	sections["END-TO-END"] = renderTable(r, "EndToEnd", endToEndRows)
	sections["QUERY-ONLY"] = renderTable(r, "QueryOnly", queryOnlyRows)
	return sections
}

func replaceSections(original []byte, sections map[string]string) ([]byte, error) {
	newline := "\n"
	if bytes.Contains(original, []byte("\r\n")) {
		newline = "\r\n"
	}
	text := string(original)
	for _, name := range []string{"METADATA", "VERSIONS", "END-TO-END", "QUERY-ONLY"} {
		begin := "<!-- BEGIN BENCHMARK " + name + " -->"
		end := "<!-- END BENCHMARK " + name + " -->"
		if strings.Count(text, begin) != 1 || strings.Count(text, end) != 1 {
			return nil, fmt.Errorf("README needs exactly one pair of %s markers", name)
		}
		start, finish := strings.Index(text, begin)+len(begin), strings.Index(text, end)
		if finish < start {
			return nil, fmt.Errorf("reversed %s markers", name)
		}
		content := strings.ReplaceAll(sections[name], "\n", newline)
		text = text[:start] + newline + content + newline + text[finish:]
	}
	return []byte(text), nil
}
