# jsonpath

[![CI](https://github.com/jiangwei2514/jsonpath/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/jiangwei2514/jsonpath/actions/workflows/ci.yml)
[![CTS](https://github.com/jiangwei2514/jsonpath/actions/workflows/cts.yml/badge.svg?branch=main)](https://github.com/jiangwei2514/jsonpath/actions/workflows/cts.yml)
[![codecov](https://codecov.io/gh/jiangwei2514/jsonpath/branch/main/graph/badge.svg)](https://codecov.io/gh/jiangwei2514/jsonpath)
[![Go Reference](https://pkg.go.dev/badge/github.com/jiangwei2514/jsonpath.svg)](https://pkg.go.dev/github.com/jiangwei2514/jsonpath)
[![Go Version](https://img.shields.io/badge/go-1.27%2B-00ADD8?logo=go)](https://go.dev/)
[![RFC 9535](https://img.shields.io/badge/RFC-9535-blue)](https://www.rfc-editor.org/rfc/rfc9535)

A **high-performance, low-memory** [RFC 9535](https://www.rfc-editor.org/rfc/rfc9535) JSONPath library for Go. Query JSON directly from `[]byte`, stream large documents from an `io.Reader`, or reuse an immutable parsed document. The same compiled path works with all three.

## Features

- **Standards-based**: full RFC 9535 syntax — all selectors, child and descendant segments, filters and the five standard functions. Passes the official [Compliance Test Suite](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite) (see [Important limits](#important-limits)).
- **Direct byte queries**: `FromJSON` borrows your `[]byte`. For supported queries, it validates and scans the bytes directly without building a document tree.
- **Streaming**: query files, HTTP bodies and NDJSON via `encoding/json/jsontext`, skipping unrelated values.
- **Low allocation**: use `All()` to process matches incrementally. `Raw` can return JSON text without decoding the matched values when the execution plan allows it.
- **Result locations**: Normalized Paths (RFC 9535 §2.7) and JSON Pointers (RFC 6901), or values only when locations aren't needed.
- **Faithful values**: immutable `*Value` keeps object member order and original number text, and works with `encoding/json/v2`.
- **Extensible**: register custom functions; `match()` / `search()` support [RFC 9485](https://www.rfc-editor.org/rfc/rfc9485) I-Regexp.
- **Safe for concurrency**: compiled paths can be reused across goroutines.

## Installation

Requires Go 1.27+ (`encoding/json/jsontext` and `encoding/json/v2` are in the standard library). Use the latest patch release of your Go version to pick up standard-library security fixes.

```bash
go get github.com/jiangwei2514/jsonpath
```

## Quick start

```go
package main

import (
    "fmt"

    "github.com/jiangwei2514/jsonpath"
)

func main() {
    data := []byte(`{"store":{"book":[
        {"title":"Sayings of the Century","price":8.95},
        {"title":"Sword of Honour","price":12.99},
        {"title":"Moby Dick","price":8.99}
    ]}}`)

    p := jsonpath.MustParse(`$.store.book[?@.price < 10].title`)
    nodes, err := p.Nodes(jsonpath.FromJSON(data)).Collect()
    if err != nil {
        panic(err)
    }
    for _, n := range nodes {
        fmt.Println(n.NormalizedPath(), n.Value)
    }
}
```

```text
$['store']['book'][0]['title'] "Sayings of the Century"
$['store']['book'][2]['title'] "Moby Dick"
```

### Streaming from a reader

`FromReader` accepts any `io.Reader`, such as a file or HTTP response body. `All()` returns an `iter.Seq2` that yields results incrementally:

```go
func printTitles(r io.Reader) error {
    p, err := jsonpath.Parse(`$.store.book[?@.price < 10].title`)
    if err != nil {
        return err
    }
    for n, err := range p.Nodes(jsonpath.FromReader(r)).All() {
        if err != nil {
            return err
        }
        fmt.Println(n.NormalizedPath(), n.Pointer(), n.Value)
    }
    return nil
}
```

<details>
<summary>NDJSON: query consecutive JSON values</summary>

Share one `jsontext.Decoder` across values with `FromDecoder`:

```go
func printUsers() error {
    p := jsonpath.MustParse(`$.user.name`)
    dec := jsontext.NewDecoder(strings.NewReader(`{"user":{"name":"alice"}}
{"user":{"name":"bob"}}
{"other":1}
`))
    for dec.PeekKind() != jsontext.KindInvalid {
        for n, err := range p.Nodes(jsonpath.FromDecoder(dec)).All() {
            if err != nil {
                return err
            }
            fmt.Println(n.NormalizedPath(), n.Value)
        }
    }
    _, err := dec.ReadToken()
    if err == io.EOF {
        return nil
    }
    return err
}
```

</details>

## API overview

### Choosing an input

| Use case | Start with |
| --- | --- |
| JSON bytes already in memory | `FromJSON(data)` — no input copy; keep the bytes unchanged during evaluation and while using borrowed `Raw` results |
| Large file or HTTP response | `FromReader(r)` — stream one document without reading it all into a byte slice first |
| NDJSON or consecutive JSON values | `FromDecoder(dec)` — reuse the decoder for the next value |
| Repeated queries over the same document | `ParseJSON(data)` once, then `FromValue(v)` to avoid rescanning the JSON text |

### Choosing results

Any input works with any output and delivery method:

| Output | Delivery |
| --- | --- |
| `p.Nodes(src)` — values with locations | `All()` — lazy `iter.Seq2[T, error]` |
| `p.Values(src)` — values only | `Collect()` — `([]T, error)` |
| `p.Raw(src)` — `jsontext.Value` text | `One()` — exactly one match |
| | `First()` — first match, if any |

```go
name, err := p.Values(jsonpath.FromJSON(data)).One()       // ErrNoMatch / ErrMultipleMatches
raws, err := p.Raw(jsonpath.FromReader(r)).Collect()       // JSON text, ready to json.Unmarshal
v, found, err := p.Values(jsonpath.FromValue(doc)).First() // check err, then found
```

Key rules:

- `Results` is lazy: each `Collect`/`One`/`First`/`All` call evaluates again. `FromValue` and `FromJSON` can be re-queried and shared concurrently; `FromReader` and `FromDecoder` consume input and must not be shared.
- `Raw` text yielded by `All()` is only valid inside the loop body — `bytes.Clone` it to keep it. `Collect`/`One`/`First` return retainable text; `FromJSON` results may borrow the input buffer.
- `*Value` and its slices are read-only. Use `Null()` for JSON null; a nil `*Value` means "missing".

Full documentation is on [pkg.go.dev](https://pkg.go.dev/github.com/jiangwei2514/jsonpath).

<details>
<summary>Custom functions</summary>

Register functions on a `Parser` before parsing queries that use them. The result type `T` is `*Value`, `bool` or `[]Node` (`ValueType`, `LogicalType`, `NodesType`). Callbacks must be safe for concurrent use.

```go
parser := jsonpath.NewParser()
if err := parser.Register(&jsonpath.Function[*jsonpath.Value]{
    Name:   "upper",
    Params: []jsonpath.Type{jsonpath.ValueType},
    Func: func(args jsonpath.Args) *jsonpath.Value {
        s, ok := args.Value(0).As[string]()
        if !ok {
            return nil
        }
        return jsonpath.String(strings.ToUpper(s))
    },
}); err != nil {
    return err
}
path := parser.MustParse(`$[?upper(@.name) == 'BOB']`)
```

Node slices passed to callbacks are read-only; `slices.Clone` them to retain. See [Function](https://pkg.go.dev/github.com/jiangwei2514/jsonpath#Function) for details.

</details>

## Streaming and memory

The longest streamable prefix of a query is evaluated while reading; the rest runs in memory on the selected subtree. For `FromJSON`, queries made of names and indexes (including negatives and multiple selectors), wildcards, positive-step slices, filters, and descendant segments with name/index selectors can instead use a fused byte evaluator: it validates and navigates the input directly, without constructing a token stream or tree. The default `ParseJSON` similarly validates and builds its tree in one pass; explicit decoder options retain the general decoder.

Streaming is an optimization, not a constant-memory guarantee — memory depends on what must be kept:

| Segment | Handling |
| --- | --- |
| Names, wildcards, non-negative indexes, positive-step slices | Fully streamed; unrelated values skipped |
| Multi-selectors such as `[0,1]`, `['b','a']` | Streamed; early matches buffered to keep selector order |
| Negative indexes / slice bounds such as `[-1]`, `[:-1]` | Bounded tail window of raw values |
| Filters using only `@` | One candidate at a time; projects nested member paths when possible. Simple predicates with a static result path can skip decoding rejected candidates |
| `..name` followed by zero or more static steps (names or non-negative indexes) | `FromReader` and `FromDecoder` follow the steps on tokens and decode the selected values |
| `..name[*]` or `..name[*].field` with optional static steps after `.field` | Readers and decoders decode each child for `[*]`, or each selected field for `[*].field` before applying any remaining steps |
| Other descendants, negative-step slices | Current subtree decoded; `FromJSON` name/index descendants can scan validated bytes directly |
| Filters referring to `$` | Default `FromJSON` can project named root fields; `FromReader` and `FromDecoder` support sibling-field references for a named array/object filter target; other sources and unsupported queries decode the whole document |

For `$.items[?@.price < $.config.limit].name`, the byte evaluator validates the entire document (including number ranges) before yielding results. It retains `config.limit` even if it comes after `items`, then revisits the input to test one item at a time. Each root reference must start with a child name or a union of names. More complex steps can require decoding the referenced subtree. References such as `$`, `$[0]`, and `$..limit` still require the full document.

For `FromReader` and `FromDecoder`, the filter must immediately follow a single named root member, and all root references must start at other members. In the example above, if `config` comes first, the filter tests each item as it arrives. If `items` comes first, the evaluator buffers its entire JSON text until `config` arrives or the root object ends, then replays it. This avoids building a tree for `items`, but the buffer grows with its size. If you control the producer, put small dependency fields such as `config` before large targets such as `items`. Unrelated fields are skipped.

For `$.items[?@.price < 100 && @.meta.stock > 0].meta.name`, the filter scans each object for `price`, `meta.stock`, and `meta.name`. It checks number ranges throughout `price` and `meta`, but only decodes `meta.name` as a result if the object passes. Readers may buffer the selected member text until the predicate is resolved. A filter returning the whole object as a `Value` decodes it once instead.

For example, `$..id` on `{"child":{"id":1},"id":2}` must yield `2` before `1` (RFC 9535 §2.5.2). The reader holds `1` until it finds the outer `id` or reaches the end of the object. An array of objects can yield matches as it is read, but an enclosing object without `id` can delay all of them.

For `$..items[*].id`, the direct projection can yield before `items` ends; nested projections wait their turn. `$..a[0].b` follows only the selected path inside each matched `a`, while `$..items[*]` yields the children of each matched `items` before matches inside those children.

A static tail directly after `..name` that repeats `name`, and a field of `..name[*]` that repeats `name`, use the in-memory walker. The stack grows with depth. For `Raw`, scalar results reached directly by the reader or decoder retain their original JSON text, even when buffered for ordering. Container results are decoded to find matches inside them and returned in compact form. Prefix steps that already materialize a value use the in-memory walker on that value.

Projections such as `$.a.b[*].c` benefit most. Documents larger than memory can be queried as long as the selected values and buffers fit.

### Validation and early stopping

| Source | Fully consumed | `First` / `One` stops early |
| --- | --- | --- |
| `FromValue` | No input errors | — |
| `FromJSON` | Validates whole text, including trailing input | Still validates whole text |
| `FromReader` | Validates through EOF | Unread input is not validated |
| `FromDecoder` | Consumes exactly one value | Skips the rest of the current value |

`All()` may yield results before a later input error, so check every yielded error. Readers are never closed by the library; use `FromDecoder` to read consecutive values.

## Performance

The end-to-end benchmarks start with a 1.38 MiB document (two arrays of 20,000 objects). **For a comparison that retains results**, use the `Values(FromJSON(data)).Collect()` row. If you process each match immediately, compare the `All()` rows instead. `Raw` returns JSON text rather than decoded values.

| Scenario | Query | Results |
| --- | --- | --- |
| Projection | `$.items[*].id` | 20000 |
| Filter | `$.items[?@.price == 99].id` | 200 |
| Single | `$.target` | 1 |
| Descendant | `$..id` | 40000 |

### End to end

From `[]byte` to results, including decoding. Each cell is time / allocated bytes (`B/op`):

<!-- BEGIN BENCHMARK END-TO-END -->
| Implementation | Projection | Filter | Single | Descendant |
| --- | --- | --- | --- | --- |
| This library `p.Raw(FromJSON(data)).All()` | 3.70 ms / 272 B | 5.76 ms / 9.24 KiB | 3.06 ms / 272 B | 12.60 ms / 1.52 MiB |
| This library `p.Values(FromJSON(data)).All()` | 4.46 ms / 628.16 KiB | 5.71 ms / 7.68 KiB | 3.06 ms / 384 B | 11.13 ms / 1.21 MiB |
| This library `p.Values(FromJSON(data)).Collect()` | 4.68 ms / 952.78 KiB | 5.72 ms / 11.94 KiB | 3.07 ms / 280 B | 11.56 ms / 1.84 MiB |
| This library `p.Values(FromReader(r)).All()` | 9.13 ms / 636.26 KiB | 9.29 ms / 18.67 KiB | 5.78 ms / 11.29 KiB | 15.45 ms / 1.94 MiB |
| This library `p.Raw(FromReader(r)).All()` | 7.49 ms / 11.28 KiB | 9.31 ms / 18.70 KiB | 5.80 ms / 11.28 KiB | 13.02 ms / 240.60 KiB |
| This library `ParseJSON` + `p.Values(FromValue(v)).Collect()` | 12.39 ms / 9.13 MiB | 12.33 ms / 8.82 MiB | 11.86 ms / 8.82 MiB | 14.17 ms / 9.45 MiB |
| ojg | 22.25 ms / 21.63 MiB | 22.36 ms / 18.85 MiB | 19.88 ms / 18.32 MiB | 31.06 ms / 26.31 MiB |
| theory | 64.07 ms / 23.76 MiB | 65.03 ms / 23.45 MiB | 61.71 ms / 22.21 MiB | 74.65 ms / 31.13 MiB |
| AsaiYusuke | 62.78 ms / 24.03 MiB | 62.76 ms / 22.54 MiB | 61.80 ms / 22.21 MiB | 67.02 ms / 25.31 MiB |
| PaesslerAG | 66.51 ms / 25.39 MiB | 67.06 ms / 24.32 MiB | 62.19 ms / 22.21 MiB | 166.40 ms / 104.23 MiB |
<!-- END BENCHMARK END-TO-END -->

<details>
<summary>Query-only results, environment and caveats</summary>

### Query only

Decoding excluded. Each cell is time / allocation count (`allocs/op`). PaesslerAG also parses the query in the timed loop:

<!-- BEGIN BENCHMARK QUERY-ONLY -->
| Implementation | Projection | Filter | Single | Descendant |
| --- | --- | --- | --- | --- |
| This library `p.Values(FromValue(v)).Collect()` | 495.49 µs / 20 | 454.46 µs / 9 | 28.13 ns / 1 | 2.74 ms / 26 |
| This library `p.Nodes(FromValue(v)).Collect()` | 1.12 ms / 108 | 458.59 µs / 19 | 31.89 ns / 1 | 5.74 ms / 193 |
| AsaiYusuke | 579.27 µs / 1 | 893.65 µs / 2 | 55.64 ns / 1 | 4.92 ms / 1 |
| ojg | 1.65 ms / 36 | 1.54 ms / 20421 | 372.15 ns / 2 | 9.82 ms / 120047 |
| theory | 1.67 ms / 40009 | 1.97 ms / 60410 | 94.16 ns / 4 | 14.11 ms / 280015 |
| PaesslerAG | 5.30 ms / 99952 | 5.12 ms / 80766 | 1.11 µs / 18 | 104.56 ms / 2999897 |
<!-- END BENCHMARK QUERY-ONLY -->

### Environment

<!-- BEGIN BENCHMARK METADATA -->
Measured on **2026-12-29** using revision `6b4898b` with uncommitted working-tree changes:

- **Environment**: Intel(R) Core(TM) i5-10400F CPU @ 2.90GHz, go1.27.5, linux/amd64, `GOMAXPROCS=12`.
- **Method**: 64 cases run serially with `-benchtime=150ms -count=8`; each metric is the median of 8 samples. Time spread `(max - min) / median` was 0.9%–30.7%; small differences are not reliable rankings.
<!-- END BENCHMARK METADATA -->

<!-- BEGIN BENCHMARK VERSIONS -->
Versions: AsaiYusuke/jsonpath/v2 v2.2.0, ojg v1.28.9, theory/jsonpath v0.12.3, PaesslerAG/jsonpath v0.1.1.
<!-- END BENCHMARK VERSIONS -->

### Caveats

- This is a snapshot for the revision above, not a live ranking; later changes have not been remeasured.
- `B/op` is cumulative allocation, not peak memory; use the scale and peak-memory profiles below for sampled heap usage, RSS, GC cycles, first-result latency and throughput. File I/O is excluded. Only one input shape and size was tested in the comparison tables.
- `All()` counts matches without retaining them. `Collect()` and the comparison libraries materialize results. The reader rows use `bytes.NewReader` over the same input. Decoders differ: this library uses direct byte evaluation or `jsontext`, AsaiYusuke, theory and PaesslerAG use `encoding/json`, and ojg uses its own parser.
- AsaiYusuke, ojg and PaesslerAG use the parenthesized filter `?(@.price == 99)`. Result counts and values are verified outside the timed loops.

### Reproducing

The comparison lives in the separate [`benchmarks/`](benchmarks) module:

```bash
cd benchmarks
go run ./cmd/benchreadme   # run all cases (1s × 8) and regenerate the tables above
```

</details>

### Scales and peak memory

`BenchmarkScale` repeats parsing, projections, filters, negative windows and descendants at four sizes: Small (10), Medium (1,000), Large (20,000) and Huge (200,000). Alongside `ns/op`, `MB/s`, `B/op` and `allocs/op`, it reports `ns/elem` and `gc/op`, so fixed initialization cost, per-element cost, allocation growth, GC pressure and strategy crossovers are visible. It compares `QueryJSON`, token `Reader`, `ParseJSONAndQuery` and `RawReader` paths.

`scripts/peakmem.sh [OUTPUT.json]` runs each scenario in a fresh test process, consuming results with `All()` rather than retaining them with `Collect()`. The Reader root-filter scenarios use the same candidates with the dependency before, after, or missing from the input, to show the cost of buffering and replay. Set `PEAKMEM_ELEMENTS` and `PEAKMEM_ITERATIONS` to adjust the workload. The report includes GC cycles per operation, median first-result latency (`n/a` or `-1` ns in JSON for no matches) and throughput in decimal MB/s.

- **Sampled Heap** is the highest observed Go heap object occupancy (`HeapAlloc`), including garbage not yet reclaimed. It depends on GC behavior and is not the peak live set.
- **Sampled RSS** uses Linux `VmRSS`. Heap and RSS deltas are measured from their respective pre-query baselines. **RSS HWM** (`VmHWM`) is the process lifetime high-water mark, including input construction; it is not used for the RSS delta.
- The sampler targets a 100 µs interval and also samples after every iteration, outside the timer. `Samples` excludes the baseline. Short-lived peaks may be missed, and profiling can affect timing.

## Important limits

- **Regexp anchors**: for compatibility with the CTS, `^` and `$` outside character classes act as anchors, unlike strict RFC 9485 where they are literals. Use `\^` and `[$]` to match them literally. Passing the CTS is therefore not a claim of unrestricted RFC conformance.
- **Numbers**: filters and `Value.Equal` compare the exact decimal values of accepted JSON numbers. For example, `1.0 == 1e0`, `9007199254740992 < 9007199254740993` and `1e-400 > 0`, even though `As[float64]` may round. Overflow such as `1e400` returns `ErrNumberOutOfRange`; skipped and raw numbers are not range-checked.
- **Singular queries**: whitespace inside brackets (`@[ 0 ]`) is not a singular query in filters; write `@[0]` or `value(@[ 0 ])`.
- **Resource limits**: filter nesting is capped at 1000 levels (`*SyntaxError` beyond that). Regexps follow Go's `regexp` limits; invalid patterns make `match()` / `search()` return false rather than failing the query.
- **Errors**: use `errors.Is` / `errors.As`, not message text.

## Compatibility

See the [changelog](CHANGELOG.md) for release highlights and compatibility notes.

This module is at v0.x, so exported APIs may still change in minor releases; breaking changes will be noted in release notes. Patch releases stay source-compatible. The minimum Go version is 1.27 and is never raised in a patch release. Linux/amd64 and Windows/amd64 are primary targets; others are best effort. Fixes for standards bugs may change affected behavior and will be noted in release notes. Execution plans, allocations and error wording are not guaranteed.

## Testing

```bash
go test ./...
go test -race ./...                                    # requires cgo
go test -bench . -benchmem
go test -run '^$' -fuzz '^FuzzStreamQuery$' -fuzztime=30s
```

`TestCompliance` runs the bundled official CTS. CI covers the minimum and latest Go on Linux and Windows (including 32-bit), race and pointer checks, `staticcheck`, `govulncheck` and all fuzz targets.

## Contributing

Issues and pull requests are welcome. Please include a minimal reproduction (query, input, expected and actual result), add tests for behavior changes, and attach before/after `-benchmem` results for performance changes.

Performance benchmarks are split into tiers so pull requests stay fast while wider coverage still runs regularly:

| Tier | When | Coverage |
| --- | --- | --- |
| Core | Every pull request | Parsing, decoding, common projections, filters (including root dependencies before and after the target), negative windows, representative descendants (including reader `Raw`), datasets and Small/Medium/Large scale cases |
| Extended | Weekly schedule | Core plus wide objects, Unicode, escape-heavy data, window edge cases, byte root projection, nested filters, exact number comparisons, the forced whole-document root-filter control and the Huge scale |
| Full | Before a release (manual dispatch) | Every root benchmark, the competitor `benchmarks` module and the peak-memory profile |

```bash
scripts/bench-smoke.sh  # verify tier coverage with one iteration per case
scripts/benchstat.sh run /tmp/jsonpath-core.txt core
BENCH_TIER=extended scripts/benchstat.sh run /tmp/jsonpath-extended.txt
scripts/benchstat.sh run /tmp/jsonpath-full.txt full
scripts/peakmem.sh /tmp/jsonpath-peak-memory.json
# Compare old and new results with the same tier.
scripts/benchstat.sh compare /tmp/jsonpath-old.txt /tmp/jsonpath-new.txt
```

The comparison uses benchstat significance testing and fails on time regressions over 20%, allocation-size regressions over 10%, or any allocation-count regression. Set `BENCHTIME`, `COUNT` and the `BENCH_MAX_*_REGRESSION` variables to adjust the run. Pull requests run the Core comparison against the base revision with a 25% time threshold for CI noise; scheduled Extended runs and manual Full runs live in `.github/workflows/benchmarks.yml`.

Before tagging a release, dispatch **Benchmark tiers** on the release candidate with `tier=full` and set `base_ref` to the previous release tag (for v0.3.0, `v0.2.0`), rather than comparing against the default `HEAD~1`. Review the benchmark and peak-memory artifacts along with CI and CTS. Cases not present in the previous release are new baselines, not measured speedups.

## References

- [RFC 9535: JSONPath](https://www.rfc-editor.org/rfc/rfc9535)
- [RFC 9485: I-Regexp](https://www.rfc-editor.org/rfc/rfc9485)
- [RFC 6901: JSON Pointer](https://www.rfc-editor.org/rfc/rfc6901)
- [JSONPath Compliance Test Suite](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite)

## License

Copyright 2026 Jiangwei. Released under the [BSD-2-Clause license](LICENSE).

## Third-party notices

`testdata/cts/cts.json` is an unmodified copy from the
[JSONPath Compliance Test Suite](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite),
Copyright 2020 VMware, Inc., licensed under BSD-2-Clause. Its notice and license are in
[`testdata/cts/NOTICE`](testdata/cts/NOTICE) and [`testdata/cts/LICENSE`](testdata/cts/LICENSE) and must
accompany the data file when redistributed. All three files match upstream commit
[`20ebdcce5008c8a777ee9c80ad853ecf606950b5`](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite/tree/20ebdcce5008c8a777ee9c80ad853ecf606950b5)
(`cts.json` SHA-256 `f4ab5e3d3c17b40bf59cb0fa94425790b1401eb30c35a54902a119c65c851d36`).
