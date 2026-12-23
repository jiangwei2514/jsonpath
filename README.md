# jsonpath

[![CI](https://github.com/jiangwei2514/jsonpath/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/jiangwei2514/jsonpath/actions/workflows/ci.yml)
[![CTS](https://github.com/jiangwei2514/jsonpath/actions/workflows/cts.yml/badge.svg?branch=main)](https://github.com/jiangwei2514/jsonpath/actions/workflows/cts.yml)
[![codecov](https://codecov.io/gh/jiangwei2514/jsonpath/branch/main/graph/badge.svg)](https://codecov.io/gh/jiangwei2514/jsonpath)
[![Go Reference](https://pkg.go.dev/badge/github.com/jiangwei2514/jsonpath.svg)](https://pkg.go.dev/github.com/jiangwei2514/jsonpath)
[![Go Version](https://img.shields.io/badge/go-1.27%2B-00ADD8?logo=go)](https://go.dev/)
[![RFC 9535](https://img.shields.io/badge/RFC-9535-blue)](https://www.rfc-editor.org/rfc/rfc9535)

A **high-performance, low-memory** JSONPath library for Go, implementing [RFC 9535](https://www.rfc-editor.org/rfc/rfc9535) with **streaming queries** directly on an `io.Reader`. Unrelated values are skipped instead of decoded, so large files, HTTP bodies and NDJSON streams can be queried without building a full document tree.

## Features

- **Standards-based**: full RFC 9535 syntax — all selectors, child and descendant segments, filters and the five standard functions. Passes the official [Compliance Test Suite](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite) (see [Important limits](#important-limits)).
- **Fast streaming**: query any `io.Reader` via `encoding/json/jsontext`, skipping unrelated values.
- **Low allocation**: streamable queries can allocate kilobytes instead of megabytes; `Raw` output avoids decoding results at all.
- **Zero-copy bytes**: `FromJSON` queries a `[]byte` without copying it.
- **Result locations**: Normalized Paths (RFC 9535 §2.7) and JSON Pointers (RFC 6901), or values only when locations aren't needed.
- **Faithful values**: immutable `*Value` keeps object member order and original number text, and works with `encoding/json/v2`.
- **Extensible**: register custom functions; `match()` / `search()` support [RFC 9485](https://www.rfc-editor.org/rfc/rfc9485) I-Regexp.
- **Safe for concurrency**: compiled paths can be reused across goroutines.

## Installation

Requires Go 1.27+ (`encoding/json/jsontext` and `encoding/json/v2` are in the standard library).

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

Pick an input, an output and a delivery method — every combination works:

| Input | Output | Delivery |
| --- | --- | --- |
| `FromValue(v)` — decoded `*Value` tree | `p.Nodes(src)` — values with locations | `All()` — lazy `iter.Seq2[T, error]` |
| `FromJSON(data)` — `[]byte`, no copy | `p.Values(src)` — values only | `Collect()` — `([]T, error)` |
| `FromReader(r)` — one document | `p.Raw(src)` — `jsontext.Value` text | `One()` — exactly one match |
| `FromDecoder(dec)` — next value / NDJSON | | `First()` — first match, if any |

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
| Filters using only `@` | One candidate at a time, decoding only needed members |
| Descendants `..`, negative-step slices | Current subtree decoded; `FromJSON` name/index descendants scan validated bytes directly |
| Filters referring to `$` | Whole document decoded |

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

Benchmarked against popular Go JSONPath libraries on a 1.38 MiB document (two arrays of 20,000 objects). In this snapshot, streaming queries ran **1.4–3.4x faster than ojg** and **3–10x faster** than the other libraries tested, while `Raw` streaming allocated about **10 KiB instead of 18–25 MiB** for projection and single-value queries.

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
| This library `p.Values(FromReader(r)).All()` | 8.71 ms / 635.76 KiB | 9.16 ms / 1.17 MiB | 5.74 ms / 10.79 KiB | 21.35 ms / 8.83 MiB |
| This library `p.Raw(FromReader(r)).All()` | 7.47 ms / 10.78 KiB | 9.16 ms / 1.17 MiB | 5.75 ms / 10.78 KiB | 21.62 ms / 8.83 MiB |
| This library `ParseJSON` + `p.Values(FromValue(v)).Collect()` | 13.60 ms / 9.54 MiB | 13.61 ms / 8.82 MiB | 13.16 ms / 8.82 MiB | 15.96 ms / 10.42 MiB |
| ojg | 21.69 ms / 21.62 MiB | 21.84 ms / 18.74 MiB | 19.60 ms / 18.32 MiB | 30.09 ms / 26.29 MiB |
| theory | 62.31 ms / 23.76 MiB | 62.39 ms / 23.45 MiB | 60.48 ms / 22.21 MiB | 74.66 ms / 31.13 MiB |
| AsaiYusuke | 61.69 ms / 23.94 MiB | 61.16 ms / 22.54 MiB | 60.40 ms / 22.21 MiB | 66.14 ms / 25.18 MiB |
| PaesslerAG | 65.61 ms / 25.39 MiB | 65.36 ms / 24.32 MiB | 60.82 ms / 22.21 MiB | 167.29 ms / 104.23 MiB |
<!-- END BENCHMARK END-TO-END -->

<details>
<summary>Query-only results, environment and caveats</summary>

### Query only

Decoding excluded. Each cell is time / allocation count (`allocs/op`). PaesslerAG also parses the query in the timed loop:

<!-- BEGIN BENCHMARK QUERY-ONLY -->
| Implementation | Projection | Filter | Single | Descendant |
| --- | --- | --- | --- | --- |
| This library `p.Values(FromValue(v)).Collect()` | 527.91 µs / 21 | 405.55 µs / 9 | 27.20 ns / 1 | 2.56 ms / 24 |
| This library `p.Nodes(FromValue(v)).Collect()` | 1.28 ms / 109 | 416.63 µs / 19 | 31.15 ns / 1 | 5.82 ms / 191 |
| AsaiYusuke | 568.84 µs / 1 | 852.47 µs / 2 | 53.70 ns / 1 | 4.80 ms / 1 |
| ojg | 1.62 ms / 36 | 1.46 ms / 20421 | 358.45 ns / 2 | 9.59 ms / 120047 |
| theory | 1.62 ms / 40009 | 1.91 ms / 60410 | 100.65 ns / 4 | 13.61 ms / 280015 |
| PaesslerAG | 4.48 ms / 99952 | 4.57 ms / 80766 | 1.04 µs / 18 | 105.84 ms / 2999902 |
<!-- END BENCHMARK QUERY-ONLY -->

### Environment

<!-- BEGIN BENCHMARK METADATA -->
Measured on **2026-12-05** using revision `ab929bf`:

- **Environment**: Intel(R) Core(TM) i5-10400F CPU @ 2.90GHz, go1.27.4, linux/amd64, `GOMAXPROCS=12`.
- **Method**: 52 cases run serially with `-benchtime=1s -count=8`; each metric is the median of 8 samples. Time spread `(max - min) / median` was 0.7%–25.0%; small differences are not reliable rankings.
<!-- END BENCHMARK METADATA -->

<!-- BEGIN BENCHMARK VERSIONS -->
Versions: AsaiYusuke/jsonpath/v2 v2.2.0, ojg v1.28.9, theory/jsonpath v0.12.3, PaesslerAG/jsonpath v0.1.1.
<!-- END BENCHMARK VERSIONS -->

### Caveats

- This is a snapshot for the revision above, not a live ranking; later changes have not been remeasured.
- `B/op` is cumulative allocation, not peak memory; use the scale and peak-memory profiles below for sampled heap usage, RSS, GC cycles, first-result latency and throughput. File I/O is excluded. Only one input shape and size was tested in the comparison tables.
- Streaming rows consume results without retaining them; other rows collect slices. Libraries use different decoders (`jsontext` here, `encoding/json` for AsaiYusuke, theory and PaesslerAG, ojg's own parser).
- AsaiYusuke, ojg and PaesslerAG use the parenthesized filter `?(@.price == 99)`. Result counts and values are verified outside the timed loops.

### Reproducing

The comparison lives in the separate [`benchmarks/`](benchmarks) module:

```bash
cd benchmarks
go test -mod=readonly -run "^$" -bench "^(BenchmarkEndToEnd|BenchmarkQueryOnly)$" -benchmem -benchtime=1s -count=8
go run ./cmd/benchreadme   # regenerate the tables above
```

</details>

### Scales and peak memory

`BenchmarkScale` repeats parsing, projections, filters, negative windows and descendants at four sizes: Small (10), Medium (1,000), Large (20,000) and Huge (200,000). Alongside `ns/op`, `MB/s`, `B/op` and `allocs/op`, it reports `ns/elem` and `gc/op`, so fixed initialization cost, per-element cost, allocation growth, GC pressure and strategy crossovers are visible. It compares `QueryJSON`, token `Reader`, `ParseJSONAndQuery` and `RawReader` paths.

`scripts/peakmem.sh [OUTPUT.json]` runs each scenario in a fresh test process, consuming results with `All()` rather than retaining them with `Collect()`. Set `PEAKMEM_ELEMENTS` and `PEAKMEM_ITERATIONS` to adjust the workload. The report includes GC cycles per operation, median first-result latency (`n/a` or `-1` ns in JSON for no matches) and throughput in decimal MB/s.

- **Sampled Heap** is the highest observed Go heap object occupancy (`HeapAlloc`), including garbage not yet reclaimed. It depends on GC behavior and is not the peak live set.
- **Sampled RSS** uses Linux `VmRSS`. Heap and RSS deltas are measured from their respective pre-query baselines. **RSS HWM** (`VmHWM`) is the process lifetime high-water mark, including input construction; it is not used for the RSS delta.
- The sampler targets a 100 µs interval and also samples after every iteration, outside the timer. `Samples` excludes the baseline. Short-lived peaks may be missed, and profiling can affect timing.

## Important limits

- **Regexp anchors**: for compatibility with the CTS, `^` and `$` outside character classes act as anchors, unlike strict RFC 9485 where they are literals. Use `\^` and `[$]` to match them literally. Passing the CTS is therefore not a claim of unrestricted RFC conformance.
- **Numbers**: comparisons use `float64`, so distinct large integers may compare equal (`As[int64]` still converts the original text exactly). Overflow such as `1e400` returns `ErrNumberOutOfRange`; skipped and raw numbers are not range-checked.
- **Singular queries**: whitespace inside brackets (`@[ 0 ]`) is not a singular query in filters; write `@[0]` or `value(@[ 0 ])`.
- **Resource limits**: filter nesting is capped at 1000 levels (`*SyntaxError` beyond that). Regexps follow Go's `regexp` limits; invalid patterns make `match()` / `search()` return false rather than failing the query.
- **Errors**: use `errors.Is` / `errors.As`, not message text.

## Compatibility

This module is at v0.x (first release: v0.1.0), so exported APIs may still change in minor releases; breaking changes will be noted in release notes. Patch releases stay source-compatible. The minimum Go version is 1.27 and is never raised in a patch release. Linux/amd64 and Windows/amd64 are primary targets; others are best effort. Fixes for standards bugs may change affected behavior and will be noted in release notes. Execution plans, allocations and error wording are not guaranteed.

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
| Core | Every pull request | Parsing, decodes, common projections, filters, negative windows, `BenchmarkStreamFilter`, `BenchmarkStreamModes`, `BenchmarkStreamDescendant`, `BenchmarkDataset*` and Small/Medium/Large scale cases |
| Extended | Weekly schedule | Core plus wide objects, Unicode, escape-heavy data, window edge cases and the Huge scale |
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
