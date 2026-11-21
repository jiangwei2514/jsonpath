# jsonpath

[![Go Reference](https://pkg.go.dev/badge/github.com/jiangwei2514/jsonpath.svg)](https://pkg.go.dev/github.com/jiangwei2514/jsonpath)
[![Go Version](https://img.shields.io/badge/go-1.27%2B-00ADD8?logo=go)](https://go.dev/)
[![RFC 9535](https://img.shields.io/badge/RFC-9535-blue)](https://www.rfc-editor.org/rfc/rfc9535)
[![CTS](https://img.shields.io/badge/CTS-suite-blue)](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite)

A Go JSONPath library based on [RFC 9535](https://www.rfc-editor.org/rfc/rfc9535), with efficient streaming queries on an `io.Reader`. Unrelated values are skipped to reduce decoding and memory allocation overhead. See [Important limits](#important-limits) for the standards profile, including the CTS-compatible regexp anchor behavior; passing the bundled CTS is not a claim of unrestricted RFC conformance.

## Features

- **RFC 9535**: all selectors, child and descendant segments, logical and comparison operators, and the five standard functions. Passes the bundled [Compliance Test Suite](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite), subject to the documented standards profile.
- **Streaming**: query files, HTTP bodies and NDJSON through `encoding/json/jsontext`. Streamable queries avoid decoding unrelated values; memory use depends on selected values, candidates and buffering.
- **Result locations**: Normalized Paths (RFC 9535 §2.7) and JSON Pointers (RFC 6901), with values-only APIs when locations are not needed.
- **Immutable values**: `*Value` preserves object member order and number text, and supports `encoding/json/v2` marshaling.
- **Raw JSON**: return result text for forwarding or decoding into structs.
- **Custom functions**: extend the query language with `Parser.Register`.
- **I-Regexp**: `match()` and `search()` support [RFC 9485](https://www.rfc-editor.org/rfc/rfc9485) syntax and Unicode properties through Go's `regexp` engine, with the anchor behavior and resource limits documented below.

## Installation

Requires Go 1.27 or later (`encoding/json/jsontext` and `encoding/json/v2` are standard library packages since Go 1.27).

```bash
go get github.com/jiangwei2514/jsonpath
```

## Compatibility policy for 1.x

- **Go API**: exported names, signatures and documented behavior for supported inputs remain source-compatible within 1.x. This includes result ordering, ownership, input-consumption rules and `errors.Is` classifications. Deprecated APIs remain available throughout 1.x, with replacements documented before removal in a major release.
- **Toolchains**: the current minimum is Go 1.27. CI tests the minimum and latest stable Go releases without experimental flags. Patch releases will not raise the minimum; a minor release may raise it, with the requirement and migration impact recorded in its release notes.
- **Platforms**: Linux/amd64 and Windows/amd64 are the primary supported targets. Other Go OS/architecture combinations are best effort; successful cross-compilation is not a runtime-test guarantee. No ABI, struct layout or `unsafe` representation is promised.
- **Standards corrections**: fixes for incorrect results, accepted invalid queries or RFC errata may change affected behavior in patch or minor releases and will be called out in release notes. Code must not rely on behavior outside the documented standards profile.
- **Unicode**: regexp categories follow the Unicode version in the selected Go toolchain. Category membership can change with a Go upgrade; pin the toolchain if identical Unicode-dependent results are required.
- **Implementation details**: execution plans, the exact `Streamable()` answer, allocations, timing and error-message wording are not stability guarantees. Error locations describe the failing operation but may vary with the decoder's read strategy; use error types and `errors.Is`, not string matching.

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
| Output | `p.Nodes(src)` | `Results[Node]`; collect as `[]Node` when locations are needed |
| Output | `p.Values(src)` | `Results[*Value]`; collect as `[]*Value` without tracking locations |
| Output | `p.Raw(src)` | `Results[jsontext.Value]`; collect as `[]jsontext.Value`, avoiding result decoding where possible |
| Delivery | `All()` | `iter.Seq2[T, error]`; lazy, incremental iteration |
| Delivery | `Collect()` | `([]T, error)`; no partial results on error |
| Delivery | `One()` | `(T, error)`; require exactly one match |
| Delivery | `First()` | `(T, bool, error)`; take the first match without requiring uniqueness |

Choose `Nodes` for values with Normalized Paths and JSON Pointers, `Values` when only decoded values are needed, or `Raw` for JSON text to forward or decode into Go structs. Use `All` to process results incrementally, `Collect` to retain them all, `One` to enforce uniqueness, or `First` when later matches are irrelevant.

All four inputs work with all three outputs and all four delivery operations. For example, `p.Values(jsonpath.FromJSON(data)).One()` selects exactly one value from JSON bytes, and `p.Raw(jsonpath.FromReader(r)).Collect()` collects retainable JSON texts from a reader. `FromValue` never returns an input error; the error return is kept consistent across sources.

`Results` is a lazy query, not a cached result set. Constructing or copying a `Source` or `Results` does not start evaluation, copy the input or reset its position. Each call to `Collect`, `One` or `First`, and each iteration of `All`, evaluates the query anew:

| Source | Repeated evaluation | Concurrent evaluation |
| --- | --- | --- |
| `FromValue` | Query the same immutable tree again | Safe while the input remains immutable |
| `FromJSON` | Query the same JSON bytes from the beginning | Safe while the input remains immutable |
| `FromReader` | Consume the reader at its current position; no replay | Do not share the reader between consumers |
| `FromDecoder` | Consume the next JSON value | Do not share the decoder between consumers |

Copies share the underlying input. In particular, calling `First()` and then `Collect()` on the same Reader or Decoder query does not collect the results of the first evaluation. To reuse query results, retain the output of `Collect()` instead.

`Nodes(...).Collect()` returns `[]Node`, matching the generic `Collect() ([]T, error)` signature and the `NodesType` representation used by function extensions. Iterate over the slice to read each node's `Value`, `NormalizedPath()` or `Pointer()`; no conversion is needed.

See [pkg.go.dev](https://pkg.go.dev/github.com/jiangwei2514/jsonpath) for the full documentation.

### Single matches

`One()` returns `ErrNoMatch` for zero matches and `ErrMultipleMatches` for more than one. Check input errors as well as cardinality errors:

```go
func printUniqueName(data []byte) error {
    p := jsonpath.MustParse(`$.users[*].name`)
    value, err := p.Values(jsonpath.FromJSON(data)).One()
    switch {
    case errors.Is(err, jsonpath.ErrNoMatch):
        fmt.Println("no name found")
        return nil
    case errors.Is(err, jsonpath.ErrMultipleMatches):
        return err
    case err != nil:
        return err
    }
    fmt.Println(value)
    return nil
}
```

`First()` returns `(result, found, err)` instead: check `err` before `found`; zero matches are not an error, and multiple matches are allowed. A nil or zero `Path` or `Results` yields `ErrInvalidPath`, and `FromReader(nil)` or `FromDecoder(nil)` yields `ErrNilInput`, from every terminal operation (`All` yields it as its only item); the library does not panic for these. `Nodes(src).One()` and `Nodes(src).First()` return a `Node`; the corresponding `Raw` calls return `jsontext.Value`. `IsSingular()` classifies the query grammar, not whether the input contains a match. See [validation and early stopping](#validation-and-early-stopping) for source-specific completion rules.

### Raw JSON text

`p.Raw(src)` returns JSON text for forwarding or decoding with `json.Unmarshal`, in the same result order as decoded outputs.

- All Raw text is read-only. `All()` guarantees validity only during the yield call or range-loop body. Use `bytes.Clone(raw)` inside that body before retaining a result, breaking early or passing it to another goroutine.
- `Collect()`, `One()` and `First()` return retainable text, not necessarily independently owned text. Reader and Decoder results are copied; direct `FromJSON` results may borrow the input buffer. Keep borrowed results and their input read-only, or clone the results to detach them. Even a small borrowed result can keep the whole input buffer alive.
- Direct results preserve input formatting; results selected in memory, including all `FromValue` results, are re-encoded as compact JSON.
- Whole-input validation checks JSON syntax, not whether every number can be represented as a `Value`. Raw selections and skipped values need not decode numbers; `ErrNumberOutOfRange` is reported only for numbers that evaluation decodes.

<details>
<summary>Custom functions: values and node slices</summary>

Register functions before parsing queries that use them. Use `Function[T]` with a non-nil `Func` callback; `T` must be `*Value`, `bool` or `[]Node`, corresponding to `ValueType`, `LogicalType` or `NodesType`. Aliases of these types are supported, but newly defined types with the same underlying type are not. `Register` infers `T` from the function. Read parameters using `Args.Value`, `Args.Logical` or `Args.Nodes`, according to the declared parameter type. Callbacks must be safe for concurrent use:

#### Value-returning function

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

#### Node-returning function

`NodesType` uses `[]Node` both for arguments and return values. This extension selects the first node of its argument; a nil slice means an empty nodelist:

```go
func printFirstTagMatches() error {
    parser := jsonpath.NewParser()
    if err := parser.Register(&jsonpath.Function[[]jsonpath.Node]{
        Name:   "first",
        Params: []jsonpath.Type{jsonpath.NodesType},
        Func: func(args jsonpath.Args) []jsonpath.Node {
            nodes := args.Nodes(0)
            if len(nodes) == 0 {
                return nil
            }
            return nodes[:1]
        },
    }); err != nil {
        return err
    }
    path := parser.MustParse(`$[?value(first(@.tags[*])) == 'go'].name`)
    data := []byte(`[{"name":"alice","tags":["go","json"]},{"name":"bob","tags":[]}]`)
    nodes, err := path.Nodes(jsonpath.FromJSON(data)).Collect()
    if err != nil {
        return err
    }
    for _, node := range nodes {
        fmt.Println(node.Value)
    }
    return nil
}
```

```text
"alice"
```

Argument node slices are read-only and must be copied with `slices.Clone` to retain them after the callback returns. Their nodes and immutable values may be retained. A returned slice may reuse an argument slice, as above, but must not be modified after return.

See the [Function](https://pkg.go.dev/github.com/jiangwei2514/jsonpath#Function) and [Parser.Register](https://pkg.go.dev/github.com/jiangwei2514/jsonpath#Parser.Register) documentation for callback ownership, types and registration rules.

</details>

### Values and reuse

- Values preserve object member order and number text. `Array` and `Object` copy input slices but share child values; `Int`, `Uint`, `Float` and `Number` build numbers; `ValueOf` converts Go values into JSON.
- `String` and `Object` replace each byte that is not part of valid UTF-8 (in string content and member names) with U+FFFD, the same as decoding with `jsontext.AllowInvalidUTF8(true)`; names are not otherwise normalized. Duplicate names are permitted with first-match lookup semantics, but use unique names for unambiguous node locations. JSON decoding rejects invalid UTF-8 and duplicate names by default; `jsontext.AllowInvalidUTF8(true)` explicitly enables replacement of malformed UTF-8.
- Values and the internal slices returned by `Elems` and `Members` are read-only. Query results may share values with the input tree. Use `Null()` for JSON null; a nil `*Value` means a missing value.
- Create reusable paths with `Parse` or `MustParse`; they can be queried concurrently against immutable values. Do not share Reader/Decoder inputs concurrently.

See [Value](https://pkg.go.dev/github.com/jiangwei2514/jsonpath#Value) for scalar conversion, zero-value behavior and `encoding/json/v2` integration.

## Streaming behavior

Queries stream a prefix to skip unrelated values, then evaluate remaining segments in memory. Streaming is an execution strategy, not a constant-memory guarantee. Memory use depends on selected values, filter candidates, decoded subtrees and buffering. Selecting `$` with `Nodes` or `Values` requires the whole decoded value; `Raw` can return the whole JSON text without constructing a `Value` tree, but still holds that entire text in memory. A root-dependent filter requires the whole decoded document. `Collect()` additionally retains all results. How a query is split between streaming and in-memory evaluation is an implementation detail and may change between versions.

### Validation and early stopping

| Source | Complete consumption (`Collect` or fully consumed `All`) | `First` or `One` stopping early |
| --- | --- | --- |
| `FromValue` | No input error | No input validation needed |
| `FromJSON` | Validate the whole text, including trailing input | Validate the whole text, even after enough matches are found |
| `FromReader` | Validate the single document through EOF | Stop after the first match (`First`) or second match (`One`); unread input is not validated |
| `FromDecoder` | Consume one value, not following values | Attempt to skip the remainder of the current value; report skip errors |

`One()` gives input errors encountered during evaluation or required completion checks precedence over cardinality errors. This does not promise validation of unread Reader input: querying `$.a[*]` in `{"a":[1,2],"tail":}` returns `ErrMultipleMatches` with `FromReader`, but an input error with `FromJSON` or `FromDecoder`.

`All()` may yield successful results before a final input error; check every yielded error. Stopping `All()` early leaves remaining `FromJSON` and `FromReader` input unvalidated. A Reader's decoder may read ahead, so its position is not guaranteed to support resuming the document or reading the next one; use `FromDecoder` for consecutive values. Reader sources do not close the reader.

Stopping `All()` early with `FromDecoder` still attempts to skip the rest of the current value, which may perform more I/O. Cleanup errors cannot be delivered after the consumer has stopped; check the next decoder read if continuing to use it. `One()` and `First()` report cleanup errors. Recovery after a decoder error is not guaranteed.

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

Table labels show the `Source` and `Results` calls: `p` is a compiled path, `r` is an `io.Reader`, and `v` is a decoded `*Value`. Historical benchmark identifiers are retained internally to read saved results. The figures apply only to the revision recorded below, not to a tagged v1.0.0 release. Changes after that revision, including the release-hardening fixes, have not been remeasured; the tables do not establish performance equivalence with the current working tree.

<details>
<summary>Measurement environment, library versions and scenarios</summary>

<!-- BEGIN BENCHMARK METADATA -->
Measured on **2026-11-20** using revision `7c77dc7`:

- **Environment**: Intel(R) Core(TM) i7-10700 CPU @ 2.90GHz, go1.27.0, windows/amd64, `GOMAXPROCS=16`.
- **Method**: 52 cases run serially with `-benchtime=1s -count=8`; each metric is the median of 8 samples. Time spread `(max - min) / median` was 0.9%–32.6%; small differences are not reliable rankings.
<!-- END BENCHMARK METADATA -->

- **Input**: 1,444,702 bytes (1.38 MiB), containing two arrays of 20000 objects each and a scalar `target`. Input generation is not timed.
- **Metrics**: `B/op` is cumulative heap allocation per operation, not peak memory; `allocs/op` is the allocation count.

### Comparison with similar libraries

[`benchmarks/`](benchmarks) is a separate module, keeping comparison dependencies out of this library. The current tooling and `TestBenchmarkResults` check counts, selected integer values and projection/filter order outside the timed loops. Descendant results are compared as multisets with duplicates, because map-backed libraries may traverse object members in different orders. The historical snapshot below predates this strengthened value validation.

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
| This library `p.Values(FromReader(r)).All()` | 9.09 ms / 2.15 MiB | 10.95 ms / 2.70 MiB | 5.13 ms / 10.82 KiB | 19.71 ms / 8.83 MiB |
| This library `p.Raw(FromReader(r)).All()` | 6.94 ms / 10.73 KiB | 10.74 ms / 2.70 MiB | 5.11 ms / 10.73 KiB | 20.29 ms / 8.83 MiB |
| This library `ParseJSON` + `p.Values(FromValue(v)).Collect()` | 13.50 ms / 9.54 MiB | 13.04 ms / 8.82 MiB | 12.40 ms / 8.82 MiB | 14.93 ms / 10.42 MiB |
| ojg | 19.26 ms / 21.59 MiB | 19.44 ms / 18.74 MiB | 17.39 ms / 18.32 MiB | 26.47 ms / 26.28 MiB |
| theory | 57.16 ms / 23.76 MiB | 57.66 ms / 23.45 MiB | 55.43 ms / 22.21 MiB | 67.67 ms / 31.13 MiB |
| AsaiYusuke | 56.75 ms / 23.96 MiB | 56.26 ms / 22.54 MiB | 54.88 ms / 22.21 MiB | 60.64 ms / 25.26 MiB |
| PaesslerAG | 60.19 ms / 25.39 MiB | 59.81 ms / 24.32 MiB | 55.82 ms / 22.21 MiB | 152.48 ms / 104.23 MiB |
<!-- END BENCHMARK END-TO-END -->

<details>
<summary>Query-only results, detailed caveats and reproduction</summary>

### Query only

Decoding is excluded. Each cell is time / allocation count (`allocs/op`); median counts can be fractional. PaesslerAG also parses the query in the timed loop (see caveats):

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
- **Errors**: `FromJSON` and `FromReader` reject trailing input when the document is fully consumed; early stopping follows the [source-specific validation rules](#validation-and-early-stopping). `FromDecoder` consumes only the next value, allowing consecutive documents. Use `errors.Is` and `errors.As` to identify errors.
- **Duplicate names**: default `ParseJSON` and `ReadJSON` check names already stored in decoded members rather than maintaining a second name set in `jsontext`. Duplicate errors include the full JSON Pointer and the repeated name's byte offset. Byte-slice input is re-scanned for that diagnostic only after a duplicate is found; Reader input obtains the location from its decoder without re-reading or retaining the whole document. Explicit decoding options leave name checking to `jsontext`.

<details>
<summary>RFC and parser limits</summary>

- **Anchors**: for compatibility with the bundled CTS, `^` and `$` outside character classes are anchors. This intentionally differs from strict RFC 9485 I-Regexp, where those characters are literals; use `\^` and `[$]` for literal matching. This is a standards-profile deviation, not a resource limit.
- **Unicode classes**: `\p{Cn}`, `\P{Cn}`, `\p{C}` and their complements work both inside and outside character classes, including unions and negated classes. They use the Unicode category tables in the selected Go toolchain; `C` includes unassigned code points.
- **Singular queries**: RFC 9535 singular-query syntax does not allow whitespace immediately inside name/index brackets. `$[ 0 ]` is a valid general query but `IsSingular()` is false; in a filter, `@[ 0 ] == 1` is rejected. Use `@[0] == 1`, or explicitly convert with `value(@[ 0 ])`.
- **Filter depth**: nesting is limited to 1000 levels, counting parentheses, nested filters and function arguments. Deeper queries return `*SyntaxError` to prevent stack exhaustion.
- **Regexp limits**: patterns allow at most 1000 nested groups and quantifier counts up to 1000, following Go's `regexp` limits, including limits on compositions of repetitions. Zero-padded counts such as `{01}` are accepted and normalized. Invalid or resource-limited patterns make `match()` and `search()` return false, whether the pattern comes from the query or the document; they are not JSONPath syntax errors.

</details>

## Testing

```bash
go test ./...
go test -race ./...            # requires cgo
go test -gcflags=all=-d=checkptr=2 ./...
go test -bench . -benchmem     # library benchmarks
go test -run '^$' -fuzz '^FuzzParse$' -fuzztime=30s
go test -run '^$' -fuzz '^FuzzIRegexp$' -fuzztime=30s
go test -run '^$' -fuzz '^FuzzStreamQuery$' -fuzztime=30s
```

`TestCompliance` runs the bundled `testdata/cts/cts.json` from the official [Compliance Test Suite](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite). It fails if the file cannot be read. The CTS badge links to the suite; it is not a live CI status.

CI runs the minimum and latest stable Go versions on Linux and Windows, including 32-bit tests, plus race/pointer checks, `gofmt`, `go mod tidy -diff`, `staticcheck -checks all`, `govulncheck` and all five fuzz targets. In addition to `FuzzValue` and `FuzzAsIntegers`, `FuzzParse` mutates query text, `FuzzIRegexp` checks constant/dynamic patterns, and `FuzzStreamQuery` jointly mutates queries, documents and reader chunk sizes. The streaming fuzz compares bounded result prefixes and verifies the decoder position after completion or early stopping; its input/result caps are test resource bounds, not library limits.

From `benchmarks/`, also run `go test ./...` to validate all compared implementations' selected values and the README generator. Benchmark correctness checks run outside timed loops.

The library's `BenchmarkDuplicateNameChecks` compares default member-based checking with explicit `jsontext.AllowDuplicateNames(false)` on the same input, covering byte-slice parsing, Reader parsing and a JSON query requiring a decoded tree. Use repeated `-benchmem` runs to evaluate the tradeoff rather than assuming either strategy is performance-neutral.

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
