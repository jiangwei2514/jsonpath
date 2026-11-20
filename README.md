# jsonpath

[![Go Reference](https://pkg.go.dev/badge/github.com/jiangwei2514/jsonpath.svg)](https://pkg.go.dev/github.com/jiangwei2514/jsonpath)
[![Go Version](https://img.shields.io/badge/go-1.27%2B-00ADD8?logo=go)](https://go.dev/)
[![RFC 9535](https://img.shields.io/badge/RFC-9535-blue)](https://www.rfc-editor.org/rfc/rfc9535)
[![CTS](https://img.shields.io/badge/CTS-suite-blue)](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite)

A Go JSONPath library implementing [RFC 9535](https://www.rfc-editor.org/rfc/rfc9535), with efficient streaming queries on an `io.Reader`. Unrelated values are skipped to reduce decoding and memory allocation overhead.

## Features

- **RFC 9535**: all selectors, child and descendant segments, logical and comparison operators, and the five standard functions. Passes the bundled [Compliance Test Suite](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite).
- **Streaming**: query files, HTTP bodies and NDJSON through `encoding/json/jsontext`. Streamable queries avoid decoding unrelated values; memory use depends on selected values, candidates and buffering.
- **Result locations**: Normalized Paths (RFC 9535 §2.7) and JSON Pointers (RFC 6901), with values-only APIs when locations are not needed.
- **Immutable values**: `*Value` preserves object member order and number text, and supports `encoding/json/v2` marshaling.
- **Raw JSON**: return result text for forwarding or decoding into structs.
- **Custom functions**: extend the query language with `Parser.Register`.
- **I-Regexp**: `match()` and `search()` support [RFC 9485](https://www.rfc-editor.org/rfc/rfc9485), using Go's `regexp` engine.

## Installation

Requires Go 1.27 or later (`encoding/json/jsontext` and `encoding/json/v2` are standard library packages since Go 1.27).

```bash
go get github.com/jiangwei2514/jsonpath
```

## Quick start

The first example is a complete program. Later examples are function snippets; add the imports used by each snippet.

### Query JSON bytes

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

### Stream from a reader

`FromReader` accepts an `io.Reader`, such as a file or HTTP response body. Choose `Nodes` and `All` to obtain an `iter.Seq2[Node, error]`, in the same order as querying decoded values:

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

Use `p.Values(src).All()` to return `*Value` results without location tracking. Iteration may emit results before an input error is detected; stopping early on a Reader leaves the remaining input unvalidated.

<details>
<summary>NDJSON example: query consecutive JSON values</summary>

Use `FromDecoder` with a shared `jsontext.Decoder`. Check the final decoder read to distinguish EOF from malformed input:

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

```text
$['user']['name'] "alice"
$['user']['name'] "bob"
```

</details>

## API overview

Compose input, output and delivery independently:

| Dimension | API | Meaning |
| --- | --- | --- |
| Input | `FromValue(v)` | Reuse an immutable, decoded tree; nil selects nothing |
| Input | `FromJSON(data, opts...)` | Query JSON bytes without copying the input |
| Input | `FromReader(r, opts...)` | Consume a single JSON document from a reader |
| Input | `FromDecoder(dec)` | Consume the next value, including nested values or NDJSON |
| Output | `p.Nodes(src)` | `Results[Node]`, with Normalized Paths and JSON Pointers |
| Output | `p.Values(src)` | `Results[*Value]`, without location tracking |
| Output | `p.Raw(src)` | `Results[jsontext.Value]`, avoiding result decoding where possible |
| Delivery | `All()` | `iter.Seq2[T, error]`; lazy, incremental iteration |
| Delivery | `Collect()` | `([]T, error)`; no partial results on error |
| Delivery | `One()` | `(T, error)`; `ErrNoMatch` or `ErrMultipleMatches` for wrong cardinality |
| Delivery | `First()` | `(T, bool, error)`; the first match, if any |

For example, `p.Values(jsonpath.FromJSON(data)).One()` selects exactly one value from JSON bytes. `p.Raw(jsonpath.FromReader(r)).Collect()` collects retainable JSON texts from a reader. Constructing a `Source` or `Results` does not start evaluation.

All four inputs work with all three outputs and all four delivery operations. `FromValue` never returns an input error. Convert `[]Node` to `jsonpath.NodeList` to use its `Values()` and `NormalizedPaths()` helpers.

This is a breaking API change: the former `Query*` and `Stream*` methods have been removed. Choose a source, an output and a delivery operation instead.

See [pkg.go.dev](https://pkg.go.dev/github.com/jiangwei2514/jsonpath) for the full documentation.

### Raw JSON text

`p.Raw(src)` returns JSON text for forwarding or decoding with `json.Unmarshal`, in the same result order as decoded outputs.

- `All()` yields read-only text valid only until the next iteration; use `bytes.Clone` to retain it.
- `Collect()`, `One()` and `First()` return retainable text. Reader and Decoder results are copied; direct `FromJSON` results may borrow the input buffer. Keep borrowed results and their input read-only, or clone the results to detach them.
- Direct results preserve input formatting; results selected in memory, including all `FromValue` results, are re-encoded as compact JSON.
- `FromJSON` with `Collect()`, `One()` or `First()` validates the full input, even after enough matches have been found. Input errors take precedence over cardinality errors. `All()` may emit results before reporting an error.

<details>
<summary>Custom function example</summary>

Register functions before parsing queries that use them. Use `Function[T]` with a non-nil `Func` callback; `T` must be `*Value`, `bool` or `NodeList`, corresponding to `ValueType`, `LogicalType` or `NodesType`. `Register` infers `T` from the function. Callbacks must be safe for concurrent use:

```go
func printUpperMatches() error {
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
    path, err := parser.Parse(`$[?upper(@.name) == 'BOB']`)
    if err != nil {
        return err
    }
    for n, err := range path.Nodes(jsonpath.FromReader(strings.NewReader(`[{"name":"alice"},{"name":"bob"},{"name":42}]`))).All() {
        if err != nil {
            return err
        }
        fmt.Println(n.NormalizedPath(), n.Value)
    }
    return nil
}
```

```text
$[1] {"name":"bob"}
```

See the [Function](https://pkg.go.dev/github.com/jiangwei2514/jsonpath#Function) and [Parser.Register](https://pkg.go.dev/github.com/jiangwei2514/jsonpath#Parser.Register) documentation for callback ownership, types and registration rules.

</details>

### Values and reuse

- Values preserve object member order and number text. `Array` and `Object` copy input slices but share child values; `Int`, `Uint`, `Float` and `Number` build numbers; `ValueOf` converts Go values into JSON.
- Values and the internal slices returned by `Elems` and `Members` are read-only. Query results may share values with the input tree. Use `Null()` for JSON null; a nil `*Value` means a missing value.
- Create reusable paths with `Parse` or `MustParse`; they can be queried concurrently against immutable values. Do not share Reader/Decoder inputs concurrently.

See [Value](https://pkg.go.dev/github.com/jiangwei2514/jsonpath#Value) for scalar conversion, zero-value behavior and `encoding/json/v2` integration.

## Streaming behavior

Queries stream a prefix to skip unrelated values, then evaluate remaining segments in memory. Memory use depends on selected values, filter candidates and buffering; selecting `$` or using a root-dependent filter requires the whole decoded value. How a query is split between streaming and in-memory evaluation is an implementation detail and may change between versions.

Stopping early with `FromReader` leaves unread input unvalidated. `FromDecoder` instead attempts to skip the rest of the current value, which may perform more I/O. `One()` and `First()` report cleanup errors; after breaking out of `All()`, check the next decoder read for them. Recovery after an error is not guaranteed. `FromJSON` validates the whole document for terminal operations other than an early-stopped `All()`.

Reader sources consume their input and are not replayable. Each evaluation of a Decoder source consumes the next JSON value. Value and JSON sources can be evaluated repeatedly and concurrently while their inputs remain immutable. Copying a Source or Results does not copy the underlying input or reset its position. Decoded results may be retained; raw results follow the ownership rules above.

<details>
<summary>How selectors are streamed and buffered</summary>

| Segment | Handling |
| --- | --- |
| Names, wildcards and non-negative indexes | Stream directly; skip unrelated values |
| Multi-selectors such as `[0,1]`, `['b','a']`, `[-1,0]` | Preserve selector order; buffer early matches until their turn |
| Positive-step slices such as `[1:10:2]` | Stream selected elements |
| Negative indexes and slice starts, such as `[-1]`, `[-3:]` | Keep a tail window of raw values; resolve positions at the end of the array |
| Negative slice ends, such as `[:-1]`, `[1:-1:2]` | Buffer a trailing window; emit eligible results as later elements arrive |
| Filters using only `@` | Evaluate candidates one at a time; decode only needed top-level object members when possible |
| Descendants `..`, negative-step slices, or mixed wildcard/slice/filter selectors | Decode the current subtree and evaluate the rest in memory |
| Filters referring to `$` | Decode the whole document |

Projections such as `$.a.b[*].c` benefit most from skipping unrelated values. Filters may need whole candidates; descendants may need whole subtrees. Tail-window memory depends on the window size and element sizes, and a large window can cover the entire array.

Documents larger than memory can be queried when selected values, candidates, subtrees and buffers fit in memory. Retaining results adds to that cost.

</details>

## Performance

These tables are a historical snapshot, not a live ranking. Streaming consumes results without retaining them, while other APIs collect them; measurements exclude file I/O and peak memory. See the details below before comparing implementations.

Historical `Query*` / `Stream*` benchmark identifiers and table labels are retained for revision comparisons. The benchmark code now uses the equivalent `Source` and `Results` combinations described above. The figures below have not been remeasured for this API refactor.

<details>
<summary>Measurement environment, library versions and scenarios</summary>

<!-- BEGIN BENCHMARK METADATA -->
Measured on **2026-11-20** using revision `f602ca5` with uncommitted working-tree changes:

- **Environment**: Intel(R) Core(TM) i7-10700 CPU @ 2.90GHz, go1.27.0, windows/amd64, `GOMAXPROCS=16`.
- **Method**: 52 cases run serially with `-benchtime=1s -count=8`; each metric is the median of 8 samples. Time spread `(max - min) / median` was 1.9%–49.3%; small differences are not reliable rankings.
<!-- END BENCHMARK METADATA -->

- **Input**: 1,444,702 bytes (1.38 MiB), containing two arrays of 20000 objects each and a scalar `target`. Input generation is not timed.
- **Metrics**: `B/op` is cumulative heap allocation per operation, not peak memory; `allocs/op` is the allocation count.

### Comparison with similar libraries

[`benchmarks/`](benchmarks) is a separate module, keeping comparison dependencies out of this library. Each case checks the expected result count, not values or order.

<!-- BEGIN BENCHMARK VERSIONS -->
Versions: AsaiYusuke/jsonpath/v2 v2.2.0, ojg v1.28.9, theory/jsonpath v0.12.3, PaesslerAG/jsonpath v0.1.1.
<!-- END BENCHMARK VERSIONS -->

AsaiYusuke, ojg and PaesslerAG use the parenthesized filter `?(@.price == 99)`.

The tables use these four scenarios. Row order is for presentation, not a performance ranking:

| Scenario | Query | Results |
| --- | --- | --- |
| Projection | `$.items[*].id` | 20000 |
| Filter | `$.items[?@.price == 99].id` | 200 |
| Single | `$.target` | 1 |
| Descendant | `$..id` | 40000 |

</details>

### End to end

From `[]byte` to results, including decoding. Each cell is time / allocated bytes (`B/op`):

<!-- BEGIN BENCHMARK END-TO-END -->
| Implementation | Projection | Filter | Single | Descendant |
| --- | --- | --- | --- | --- |
| This library `StreamValues` | 9.28 ms / 2.15 MiB | 10.92 ms / 2.70 MiB | 5.61 ms / 10.70 KiB | 20.60 ms / 8.83 MiB |
| This library `StreamRaw` | 7.02 ms / 10.59 KiB | 11.11 ms / 2.70 MiB | 5.35 ms / 10.59 KiB | 20.65 ms / 8.83 MiB |
| This library `ParseJSON` + `QueryValues` | 13.49 ms / 9.54 MiB | 13.57 ms / 8.82 MiB | 13.05 ms / 8.82 MiB | 14.99 ms / 10.42 MiB |
| ojg | 20.63 ms / 21.59 MiB | 20.29 ms / 18.75 MiB | 18.10 ms / 18.32 MiB | 27.54 ms / 26.23 MiB |
| theory | 59.77 ms / 23.76 MiB | 60.68 ms / 23.46 MiB | 57.82 ms / 22.21 MiB | 70.96 ms / 31.13 MiB |
| AsaiYusuke | 59.03 ms / 24.03 MiB | 58.44 ms / 22.54 MiB | 58.06 ms / 22.21 MiB | 63.77 ms / 25.29 MiB |
| PaesslerAG | 61.95 ms / 25.39 MiB | 62.59 ms / 24.32 MiB | 58.00 ms / 22.21 MiB | 158.94 ms / 104.23 MiB |
<!-- END BENCHMARK END-TO-END -->

<details>
<summary>Query-only results, detailed caveats and reproduction</summary>

### Query only

Decoding is excluded. Each cell is time / allocation count (`allocs/op`); median counts can be fractional. PaesslerAG also parses the query in the timed loop (see caveats):

<!-- BEGIN BENCHMARK QUERY-ONLY -->
| Implementation | Projection | Filter | Single | Descendant |
| --- | --- | --- | --- | --- |
| This library `QueryValues` | 473.93 µs / 21 | 371.90 µs / 9 | 22.27 ns / 1 | 2.27 ms / 24 |
| This library `Query` | 1.45 ms / 109 | 381.88 µs / 19 | 26.41 ns / 1 | 5.88 ms / 194 |
| AsaiYusuke | 484.13 µs / 1 | 704.04 µs / 2 | 53.03 ns / 1 | 4.47 ms / 1 |
| ojg | 1.46 ms / 36 | 1.32 ms / 20421 | 337.20 ns / 2 | 9.20 ms / 120047 |
| theory | 1.45 ms / 40009 | 1.72 ms / 60410 | 94.65 ns / 4 | 13.31 ms / 280015 |
| PaesslerAG | 4.40 ms / 99952 | 4.66 ms / 80766 | 1.01 µs / 18 | 105.23 ms / 2999903 |
<!-- END BENCHMARK QUERY-ONLY -->

### Findings and limitations

- Streaming can skip unrelated values without building a complete decoded tree. Its benefit depends on the query and input; descendant queries can require decoding subtrees.
- Use `Values` when locations are unnecessary. `Nodes` also tracks locations, so its output costs differ.
- Treat the tables as a versioned snapshot, not a live ranking. Compare revisions on the same machine and toolchain; timing differences within the observed variation are inconclusive.
- End-to-end results include different decoders: `jsontext` here, `encoding/json` for AsaiYusuke, theory and PaesslerAG, and ojg's own parser. Queries are precompiled except PaesslerAG's `Get`, which parses on each iteration. AsaiYusuke uses no caller-supplied reusable result buffer.
- Streaming consumes results without retaining them; other APIs collect slices. `Raw(...).All()` can also avoid result decoding. These are different output costs, not interchangeable workloads.
- Only one in-memory input shape and size was tested. The measurements exclude file I/O and peak memory, and establish neither scaling trends nor performance on documents larger than memory.

### Reproducing the results

From the repository root:

```bash
cd benchmarks
go test -mod=readonly -run "^$" -bench "^(BenchmarkEndToEnd|BenchmarkQueryOnly)$" -benchmem -benchtime=1s -count=8
```

To regenerate the performance tables, run `go run ./cmd/benchreadme` from `benchmarks/`. Use `-h` to see the available options.

</details>

## Important limits

- **Numbers**: comparisons and `Equal` use `float64`; distinct large integers may compare equal, even though `As[int64]` can convert their original text exactly. Decoding rejects overflow such as `1e400` with `ErrNumberOutOfRange` but accepts underflow to zero. Streaming range-checks decoded numbers, not skipped numbers or direct raw results.
- **Errors**: single-document APIs reject trailing input. Use `errors.Is` and `errors.As` to identify errors; see the API documentation for specific types.

<details>
<summary>RFC and parser limits</summary>

- **Anchors**: I-Regexp treats `^` and `$` outside character classes as anchors, consistent with the bundled CTS.
- **Unicode classes**: inside character classes, `\p{Cn}` is unsupported and `\p{C}` excludes unassigned code points because Go has no Cn table.
- **Filter depth**: nesting is limited to 1000 levels, counting parentheses, nested filters and function arguments. Deeper queries return `*SyntaxError` to prevent stack exhaustion.
- **Regexp limits**: patterns allow at most 1000 nested groups and quantifier counts up to 1000, following Go's `regexp` limits. Larger patterns are rejected, whether they come from the query or the document.

</details>

## Testing

```bash
go test ./...
go test -race ./...            # requires cgo
go test -bench . -benchmem     # benchmarks
```

`TestCompliance` runs the bundled `testdata/cts/cts.json` from the official [Compliance Test Suite](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite). It fails if the file cannot be read. The CTS badge links to the suite; it is not a live CI status.

## Contributing

Issues and pull requests are welcome.

1. Include a minimal reproduction: query, input, expected result and actual result.
2. Add tests for changed behavior and run `go vet ./...` and `go test ./...` before submitting.
3. For performance changes, include before-and-after benchmarks with `-benchmem`.

## References

- [RFC 9535: JSONPath: Query Expressions for JSON](https://www.rfc-editor.org/rfc/rfc9535)
- [RFC 9485: I-Regexp: An Interoperable Regular Expression Format](https://www.rfc-editor.org/rfc/rfc9485)
- [RFC 6901: JSON Pointer](https://www.rfc-editor.org/rfc/rfc6901)
- [JSONPath Compliance Test Suite](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite)

## License

Copyright 2026 Jiangwei. Released under the [BSD-2-Clause license](LICENSE). Redistributions must
retain the copyright notice, the conditions and the disclaimer in [`LICENSE`](LICENSE).

## Third-party notices

`testdata/cts/cts.json` is an unmodified copy of `cts.json` from the
[JSONPath Compliance Test Suite](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite),
Copyright 2020 VMware, Inc., licensed under the BSD-2-Clause license. The copyright notice and the
license text are reproduced verbatim in [`testdata/cts/NOTICE`](testdata/cts/NOTICE) and
[`testdata/cts/LICENSE`](testdata/cts/LICENSE); they must stay next to the data file when it is
redistributed.

All three files are byte-identical to upstream commit
[`20ebdcce5008c8a777ee9c80ad853ecf606950b5`](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite/tree/20ebdcce5008c8a777ee9c80ad853ecf606950b5)
(`cts.json` SHA-256 `f4ab5e3d3c17b40bf59cb0fa94425790b1401eb30c35a54902a119c65c851d36`).
`.gitattributes` disables line-ending conversion for them. To update, replace `cts.json` and the
two notice files together and update the commit and the hash above.
