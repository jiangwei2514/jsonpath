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

The longest streamable prefix of a query is evaluated while reading; the rest runs in memory on the selected subtree. Streaming is an optimization, not a constant-memory guarantee — memory depends on what must be kept:

| Segment | Handling |
| --- | --- |
| Names, wildcards, non-negative indexes, positive-step slices | Fully streamed; unrelated values skipped |
| Multi-selectors such as `[0,1]`, `['b','a']` | Streamed; early matches buffered to keep selector order |
| Negative indexes / slice bounds such as `[-1]`, `[:-1]` | Bounded tail window of raw values |
| Filters using only `@` | One candidate at a time, decoding only needed members |
| Descendants `..`, negative-step slices | Current subtree decoded |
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

Benchmarked against popular Go JSONPath libraries on a 1.38 MiB document (two arrays of 20,000 objects). In this snapshot, streaming queries ran **1.3–3.4x faster than ojg** and **3–11x faster** than the other libraries tested, while `Raw` streaming allocated about **10 KiB instead of 18–25 MiB** for projection and single-value queries.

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
| This library `p.Values(FromReader(r)).All()` | 9.09 ms / 2.15 MiB | 10.95 ms / 2.70 MiB | 5.13 ms / 10.82 KiB | 19.71 ms / 8.83 MiB |
| This library `p.Raw(FromReader(r)).All()` | 6.94 ms / 10.73 KiB | 10.74 ms / 2.70 MiB | 5.11 ms / 10.73 KiB | 20.29 ms / 8.83 MiB |
| This library `ParseJSON` + `p.Values(FromValue(v)).Collect()` | 13.50 ms / 9.54 MiB | 13.04 ms / 8.82 MiB | 12.40 ms / 8.82 MiB | 14.93 ms / 10.42 MiB |
| ojg | 19.26 ms / 21.59 MiB | 19.44 ms / 18.74 MiB | 17.39 ms / 18.32 MiB | 26.47 ms / 26.28 MiB |
| theory | 57.16 ms / 23.76 MiB | 57.66 ms / 23.45 MiB | 55.43 ms / 22.21 MiB | 67.67 ms / 31.13 MiB |
| AsaiYusuke | 56.75 ms / 23.96 MiB | 56.26 ms / 22.54 MiB | 54.88 ms / 22.21 MiB | 60.64 ms / 25.26 MiB |
| PaesslerAG | 60.19 ms / 25.39 MiB | 59.81 ms / 24.32 MiB | 55.82 ms / 22.21 MiB | 152.48 ms / 104.23 MiB |
<!-- END BENCHMARK END-TO-END -->

<details>
<summary>Query-only results, environment and caveats</summary>

### Query only

Decoding excluded. Each cell is time / allocation count (`allocs/op`). PaesslerAG also parses the query in the timed loop:

<!-- BEGIN BENCHMARK QUERY-ONLY -->
| Implementation | Projection | Filter | Single | Descendant |
| --- | --- | --- | --- | --- |
| This library `p.Values(FromValue(v)).Collect()` | 463.89 µs / 21 | 338.59 µs / 9 | 22.26 ns / 1 | 2.12 ms / 24 |
| This library `p.Nodes(FromValue(v)).Collect()` | 1.39 ms / 109 | 349.76 µs / 19 | 25.84 ns / 1 | 5.52 ms / 191 |
| AsaiYusuke | 423.36 µs / 1 | 607.11 µs / 2 | 47.60 ns / 1 | 4.17 ms / 1 |
| ojg | 1.32 ms / 36 | 1.24 ms / 20421 | 319.75 ns / 2 | 8.48 ms / 120047 |
| theory | 1.35 ms / 40009 | 1.60 ms / 60410 | 86.09 ns / 4 | 11.91 ms / 280015 |
| PaesslerAG | 4.13 ms / 99952 | 4.24 ms / 80766 | 957.05 ns / 18 | 94.30 ms / 2999901 |
<!-- END BENCHMARK QUERY-ONLY -->

### Environment

<!-- BEGIN BENCHMARK METADATA -->
Measured on **2026-11-20** using revision `7c77dc7`:

- **Environment**: Intel(R) Core(TM) i7-10700 CPU @ 2.90GHz, go1.27.0, windows/amd64, `GOMAXPROCS=16`.
- **Method**: 52 cases run serially with `-benchtime=1s -count=8`; each metric is the median of 8 samples. Time spread `(max - min) / median` was 0.9%–32.6%; small differences are not reliable rankings.
<!-- END BENCHMARK METADATA -->

<!-- BEGIN BENCHMARK VERSIONS -->
Versions: AsaiYusuke/jsonpath/v2 v2.2.0, ojg v1.28.9, theory/jsonpath v0.12.3, PaesslerAG/jsonpath v0.1.1.
<!-- END BENCHMARK VERSIONS -->

### Caveats

- This is a snapshot for the revision above, not a live ranking; later changes have not been remeasured.
- `B/op` is cumulative allocation, not peak memory. File I/O is excluded. Only one input shape and size was tested.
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
