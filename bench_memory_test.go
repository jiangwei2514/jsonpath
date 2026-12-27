package jsonpath

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Peak memory is not B/op: B/op is cumulative allocation. The profile runs one
// scenario per fresh test process so Linux VmHWM (the process peak RSS) is not
// contaminated by an earlier scenario. Heap objects are sampled during the
// query; this includes garbage not yet reclaimed by the GC. Run it through
// scripts/peakmem.sh.

type peakMemoryScenario struct {
	name       string
	query      string
	reader     bool
	raw        bool
	dataFor    func(elements int) []byte // defaults to largeDocument
	resultsFor func(elements int) int
}

var peakMemoryScenarios = []peakMemoryScenario{
	{
		name: "Reader/Projection/Values", query: `$.items[*].id`, reader: true,
		resultsFor: func(n int) int { return n },
	},
	{
		name: "JSON/Projection/Values", query: `$.items[*].id`,
		resultsFor: func(n int) int { return n },
	},
	{
		name: "Reader/Filter/Values", query: `$.items[?@.price < 50].id`, reader: true,
		resultsFor: func(n int) int { return (n/100)*50 + min(n%100, 50) },
	},
	{
		name: "Reader/NegativeIndex/Values", query: `$.items[-1].id`, reader: true,
		resultsFor: func(int) int { return 1 },
	},
	{
		name: "Reader/NegativeSliceStart/Values", query: `$.items[-100:].id`, reader: true,
		resultsFor: func(n int) int { return min(n, 100) },
	},
	{
		name: "Reader/NegativeSliceEnd/Values", query: `$.items[:-1].id`, reader: true,
		resultsFor: func(n int) int { return max(n-1, 0) },
	},
	{
		name: "Reader/DescendantRoot/Values", query: `$..id`, reader: true,
		resultsFor: func(n int) int { return 2 * n },
	},
	{
		name: "Reader/DescendantPerElement/Values", query: `$.items[*]..id`, reader: true,
		resultsFor: func(n int) int { return n },
	},
	{
		name: "JSON/DescendantRoot/Values", query: `$..id`,
		resultsFor: func(n int) int { return 2 * n },
	},
	{
		name: "Reader/Projection/Raw", query: `$.items[*].id`, reader: true, raw: true,
		resultsFor: func(n int) int { return n },
	},
	rootFilterMemoryScenario("Before", `{"cfg":{"limit":50},`, `}`),
	rootFilterMemoryScenario("After", `{`, `,"cfg":{"limit":50}}`),
	rootFilterMemoryScenario("Missing", `{`, `}`),
}

func rootFilterMemoryScenario(order, prefix, suffix string) peakMemoryScenario {
	return peakMemoryScenario{
		name: "Reader/RootFilter/" + order,
		// Keep the same result counts and candidate work even if cfg is
		// absent, so the profile isolates the cost of waiting for it.
		query:  `$.items[?@.price < $.cfg.limit || (!$.cfg.limit && @.price < 50)].id`,
		reader: true,
		dataFor: func(n int) []byte {
			var b bytes.Buffer
			b.WriteString(prefix)
			b.WriteString(`"items":[`)
			for i := range n {
				if i > 0 {
					b.WriteByte(',')
				}
				fmt.Fprintf(&b, `{"id":%d,"price":%d}`, i, i%100)
			}
			b.WriteByte(']')
			b.WriteString(suffix)
			return b.Bytes()
		},
		resultsFor: func(n int) int { return (n/100)*50 + min(n%100, 50) },
	}
}

type peakMemoryResult struct {
	Scenario          string  `json:"scenario"`
	Elements          int     `json:"elements"`
	InputBytes        int     `json:"input_bytes"`
	Iterations        int     `json:"iterations"`
	ResultsPerRun     int     `json:"results_per_run"`
	HeapObjectsPeak   uint64  `json:"heap_objects_peak_bytes"`
	HeapObjectsBase   uint64  `json:"heap_objects_baseline_bytes"`
	HeapObjectsGrowth uint64  `json:"heap_objects_growth_bytes"`
	Samples           int     `json:"samples"`
	SampledRSSPeak    uint64  `json:"sampled_rss_peak_bytes"`
	PeakRSSBytes      uint64  `json:"peak_rss_bytes"`
	BaselineRSSBytes  uint64  `json:"baseline_rss_bytes"`
	BaselineRSSHWM    uint64  `json:"baseline_rss_hwm_bytes"`
	RSSGrowthBytes    uint64  `json:"rss_growth_bytes"`
	RSSAvailable      bool    `json:"rss_available"`
	GCs               uint64  `json:"gc_cycles"`
	GCsPerOp          float64 `json:"gc_per_op"`
	FirstResultNs     int64   `json:"first_result_ns"`
	BytesPerSecond    float64 `json:"bytes_per_second"`
}

func envPositiveInt(name string, fallback int) int {
	text := os.Getenv(name)
	if text == "" {
		return fallback
	}
	n, err := strconv.Atoi(text)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

// Reuse the file and buffer: allocating a new copy of /proc/self/status on
// every tick would make the profiler itself a major source of heap growth.
func readProcessRSS(status *os.File, buf []byte) (current, peak uint64, ok bool) {
	if status == nil {
		return 0, 0, false
	}
	n, _ := status.ReadAt(buf, 0) // A short read is normal for procfs.
	for line := range bytes.SplitSeq(buf[:n], []byte("\n")) {
		key, value, _ := bytes.Cut(line, []byte(":"))
		switch string(key) {
		case "VmRSS":
			current = parseStatusKB(value)
		case "VmHWM":
			peak = parseStatusKB(value)
		}
		if current != 0 && peak != 0 {
			return current, peak, true
		}
	}
	return 0, 0, false
}

func parseStatusKB(value []byte) uint64 {
	digits, _ := bytes.CutSuffix(value, []byte(" kB"))
	kb, err := strconv.ParseUint(string(bytes.TrimSpace(digits)), 10, 64)
	if err != nil {
		return 0
	}
	return kb * 1024
}

// One goroutine owns all sampling state. It acknowledges each iteration only
// after a synchronous sample, even if no timer tick occurred.
func sampleMemory(r *peakMemoryResult, boundary <-chan struct{}, ready chan<- struct{}) {
	defer close(ready)
	status, err := os.Open("/proc/self/status")
	if err == nil {
		defer status.Close()
	}
	buf := make([]byte, 4096)
	samples := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(samples) // Initialize runtime metrics before the baseline.
	const period = 100 * time.Microsecond
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	runtime.GC()
	runtime.GC()
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	gcBefore := mem.NumGC
	r.HeapObjectsBase = mem.HeapAlloc
	r.HeapObjectsPeak = mem.HeapAlloc
	r.BaselineRSSBytes, r.BaselineRSSHWM, r.RSSAvailable = readProcessRSS(status, buf)
	r.SampledRSSPeak = r.BaselineRSSBytes
	r.PeakRSSBytes = r.BaselineRSSHWM
	ticker.Reset(period)
	ready <- struct{}{}

	for completed := 0; completed < r.Iterations; {
		var atBoundary bool
		select {
		case _, ok := <-boundary:
			if !ok {
				return // The query failed.
			}
			// Flush allocation counters outside the timed section. Periodic
			// samples alone can miss small allocations in per-P caches.
			runtime.ReadMemStats(&mem)
			r.HeapObjectsPeak = max(r.HeapObjectsPeak, mem.HeapAlloc)
			atBoundary = true
		case <-ticker.C:
			metrics.Read(samples)
			r.HeapObjectsPeak = max(r.HeapObjectsPeak, samples[0].Value.Uint64())
		}
		r.Samples++
		if r.RSSAvailable {
			current, hwm, ok := readProcessRSS(status, buf)
			r.RSSAvailable = ok
			r.SampledRSSPeak = max(r.SampledRSSPeak, current)
			r.PeakRSSBytes = max(r.PeakRSSBytes, hwm)
		}
		if atBoundary {
			completed++
			if completed < r.Iterations {
				ready <- struct{}{}
			}
		}
	}
	r.HeapObjectsGrowth = r.HeapObjectsPeak - r.HeapObjectsBase
	r.RSSGrowthBytes = r.SampledRSSPeak - r.BaselineRSSBytes
	r.GCs = uint64(mem.NumGC - gcBefore)
}

func findPeakMemoryScenario(name string) (peakMemoryScenario, bool) {
	for _, sc := range peakMemoryScenarios {
		if sc.name == name {
			return sc, true
		}
	}
	return peakMemoryScenario{}, false
}

func medianInt64(values []int64) int64 {
	slices.Sort(values)
	return values[len(values)/2]
}

// TestPeakMemoryScenario is the child process entry point. It is skipped in
// ordinary test runs and started by TestPeakMemory with one scenario selected.
func TestPeakMemoryScenario(t *testing.T) {
	name := os.Getenv("JSONPATH_MEMORY_SCENARIO")
	if name == "" {
		t.Skip("peak memory child scenario; run scripts/peakmem.sh")
	}
	sc, ok := findPeakMemoryScenario(name)
	if !ok {
		t.Fatalf("unknown peak memory scenario %q", name)
	}
	elements := envPositiveInt("JSONPATH_MEMORY_ELEMENTS", 20000)
	iterations := envPositiveInt("JSONPATH_MEMORY_ITERATIONS", 5)
	result := measurePeakMemory(t, sc, elements, iterations)
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("PEAKMEM_JSON %s\n", encoded)
}

func measurePeakMemory(t *testing.T, sc peakMemoryScenario, elements, iterations int) peakMemoryResult {
	t.Helper()
	dataFor := sc.dataFor
	if dataFor == nil {
		dataFor = largeDocument
	}
	data := dataFor(elements)
	p := MustParse(sc.query)
	want := sc.resultsFor(elements)
	result := peakMemoryResult{
		Scenario: sc.name, Elements: elements, InputBytes: len(data),
		Iterations: iterations, ResultsPerRun: want,
	}
	firstResults := make([]int64, 0, iterations)
	ready := make(chan struct{})
	boundary := make(chan struct{})
	defer close(boundary) // Also stop the sampler if a query fails.
	go sampleMemory(&result, boundary, ready)
	<-ready
	var totalNs int64
	var totalBytes int64
	for range iterations {
		start := time.Now()
		src := FromJSON(data)
		if sc.reader {
			src = FromReader(bytes.NewReader(data))
		}
		count := 0
		first := time.Duration(-1)
		if sc.raw {
			for _, err := range p.Raw(src).All() {
				if err != nil {
					t.Fatal(err)
				}
				if count == 0 {
					first = time.Since(start)
				}
				count++
			}
		} else {
			for _, err := range p.Values(src).All() {
				if err != nil {
					t.Fatal(err)
				}
				if count == 0 {
					first = time.Since(start)
				}
				count++
			}
		}
		elapsed := time.Since(start)
		boundary <- struct{}{}
		<-ready
		if count != want {
			t.Fatalf("selected %d results, want %d", count, want)
		}
		firstResults = append(firstResults, first.Nanoseconds())
		totalNs += elapsed.Nanoseconds()
		totalBytes += int64(len(data))
	}
	result.GCsPerOp = float64(result.GCs) / float64(iterations)
	result.FirstResultNs = medianInt64(firstResults)
	result.BytesPerSecond = float64(totalBytes) / time.Duration(totalNs).Seconds()
	return result
}

// A one-element input has no matches for [:-1]. Even very short iterations
// must have samples; do not depend on how often the OS scheduled the ticker.
func TestPeakMemoryShortRuns(t *testing.T) {
	sc, ok := findPeakMemoryScenario("Reader/NegativeSliceEnd/Values")
	if !ok {
		t.Fatal("missing negative slice scenario")
	}
	for _, n := range []int{1, 10} {
		r := measurePeakMemory(t, sc, n, 2)
		if r.ResultsPerRun != n-1 || (r.FirstResultNs < 0) != (n == 1) {
			t.Fatalf("unexpected results for %d elements: %+v", n, r)
		}
		if r.Samples < r.Iterations || r.HeapObjectsBase == 0 || r.HeapObjectsPeak != r.HeapObjectsBase+r.HeapObjectsGrowth {
			t.Fatalf("invalid heap samples: %+v", r)
		}
		if r.RSSAvailable && r.SampledRSSPeak != r.BaselineRSSBytes+r.RSSGrowthBytes {
			t.Fatalf("invalid RSS delta: %+v", r)
		}
	}
}

func formatMemory(bytes uint64) string {
	if bytes < 1024 {
		return fmt.Sprintf("%d B", bytes)
	}
	if bytes < 1024*1024 {
		return fmt.Sprintf("%.2f KiB", float64(bytes)/1024)
	}
	return fmt.Sprintf("%.2f MiB", float64(bytes)/(1024*1024))
}

func formatDuration(ns int64) string {
	if ns < 0 {
		return "n/a"
	}
	d := time.Duration(ns)
	if d < time.Millisecond {
		return fmt.Sprintf("%.1f µs", float64(d)/float64(time.Microsecond))
	}
	return fmt.Sprintf("%.2f ms", float64(d)/float64(time.Millisecond))
}

// TestPeakMemory runs every scenario in a fresh subprocess and prints a table
// with sampled heap-object high water mark, RSS high water mark, GC cycles,
// first-result latency and throughput. Ordinary test runs skip it;
// scripts/peakmem.sh sets JSONPATH_MEMORY_PROFILE.
func TestPeakMemory(t *testing.T) {
	if os.Getenv("JSONPATH_MEMORY_PROFILE") == "" {
		t.Skip("set JSONPATH_MEMORY_PROFILE=1 or run scripts/peakmem.sh")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	results := make([]peakMemoryResult, 0, len(peakMemoryScenarios))
	for _, sc := range peakMemoryScenarios {
		cmd := exec.Command(exe, "-test.run=^TestPeakMemoryScenario$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), "JSONPATH_MEMORY_SCENARIO="+sc.name)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("scenario %s failed: %v\n%s", sc.name, err, out)
		}
		var line string
		for text := range strings.SplitSeq(string(out), "\n") {
			if strings.HasPrefix(text, "PEAKMEM_JSON ") {
				line = strings.TrimPrefix(text, "PEAKMEM_JSON ")
				break
			}
		}
		if line == "" {
			t.Fatalf("scenario %s produced no metrics:\n%s", sc.name, out)
		}
		var result peakMemoryResult
		if err := json.Unmarshal([]byte(line), &result); err != nil {
			t.Fatalf("scenario %s: %v", sc.name, err)
		}
		results = append(results, result)
	}

	fmt.Printf("\n%-40s %13s %11s %11s %11s %11s %8s %8s %12s %12s\n",
		"Scenario", "Sampled Heap", "Heap Δ", "Sampled RSS", "RSS Δ", "RSS HWM", "Samples", "GC/op", "First Result", "Throughput")
	for _, r := range results {
		peakRSS := "n/a"
		rssGrowth := "n/a"
		sampledRSS := "n/a"
		if r.RSSAvailable {
			sampledRSS = formatMemory(r.SampledRSSPeak)
			peakRSS = formatMemory(r.PeakRSSBytes)
			rssGrowth = formatMemory(r.RSSGrowthBytes)
		}
		fmt.Printf("%-40s %13s %11s %11s %11s %11s %8d %8.2f %12s %9.2f MB/s\n",
			r.Scenario,
			formatMemory(r.HeapObjectsPeak),
			formatMemory(r.HeapObjectsGrowth),
			sampledRSS,
			rssGrowth,
			peakRSS,
			r.Samples,
			r.GCsPerOp,
			formatDuration(r.FirstResultNs),
			r.BytesPerSecond/1e6,
		)
	}
	fmt.Printf("\n%d elements per data set; %d iterations per scenario.\n", results[0].Elements, results[0].Iterations)
	if !results[0].RSSAvailable {
		fmt.Println("Peak RSS is only available on Linux (/proc/self/status VmHWM).")
	}

	if path := os.Getenv("JSONPATH_MEMORY_OUT"); path != "" {
		encoded, err := json.MarshalIndent(results, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(encoded, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		fmt.Printf("Wrote %s\n", path)
	}
}
