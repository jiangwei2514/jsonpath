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
    nodes, err := p.QueryJSON(data)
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

`Stream` accepts an `io.Reader`, such as a file or HTTP response body, and returns an `iter.Seq2[Node, error]`. Results follow the same order as `Query`:

```go
func printTitles(r io.Reader) error {
    p, err := jsonpath.Parse(`$.store.book[?@.price < 10].title`)
    if err != nil {
        return err
    }
    for n, err := range p.Stream(r) {
        if err != nil {
            return err
        }
        fmt.Println(n.NormalizedPath(), n.Pointer(), n.Value)
    }
    return nil
}
```

Use `StreamValues` to return `*Value` results without location tracking. Streaming may emit results before an input error is detected; stopping early leaves the remaining input unvalidated.

### Query NDJSON

Use `StreamDecoder` to query consecutive JSON values through one `jsontext.Decoder`. Check the final decoder read to distinguish EOF from malformed input:

```go
func printUsers() error {
    p := jsonpath.MustParse(`$.user.name`)
    dec := jsontext.NewDecoder(strings.NewReader(`{"user":{"name":"alice"}}
{"user":{"name":"bob"}}
{"other":1}
`))
    for dec.PeekKind() != jsontext.KindInvalid {
        for n, err := range p.StreamDecoder(dec) {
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

## API overview

| Use case | API | Notes |
| --- | --- | --- |
| Repeated queries | `ParseJSON` + `Query` | Decode once; query the same tree many times |
| Values without locations | `QueryValues` / `StreamValues` | Skip location tracking |
| First match | `QueryFirst` | Returns a value and a boolean; stops at the first match |
| Exactly one match | `QueryOne` | Returns `ErrNoMatch` for none or `ErrMultipleMatches` at the second match |
| JSON bytes | `QueryJSON` | Uses a streamed prefix when available; otherwise decodes the document |
| Reader input | `Stream` | Skips unrelated values where the query permits |
| Raw result text | `QueryJSONRaw` / `StreamRaw` | Forward JSON or decode it into structs |
| NDJSON / consecutive values | `StreamDecoder` / `StreamDecoderRaw` | Query one value at a time with a shared decoder |

See [pkg.go.dev](https://pkg.go.dev/github.com/jiangwei2514/jsonpath) for the full documentation.

### Raw JSON text

The `*Raw` APIs select the same values, in the same order, as their decoded counterparts. Each result can be forwarded as JSON or passed directly to `json.Unmarshal`:

```go
func printRaw(p *jsonpath.Path, r io.Reader) error {
    for raw, err := range p.StreamRaw(r) {
        if err != nil {
            return err
        }
        fmt.Println(string(raw))
    }
    return nil
}
```

- `QueryJSONRaw` results reached directly may alias the input slice. Do not modify the input while using them.
- `StreamRaw` and `StreamDecoderRaw` results are read-only and valid until the next iteration. Use `bytes.Clone` to retain them.
- Direct results preserve the input text without surrounding whitespace. Results evaluated in memory are re-encoded as compact JSON; formatting may differ, but the value is unchanged.
- `QueryJSON` and `QueryJSONRaw` validate the full input and return no results on error; streaming iterators may have already emitted results.

### Custom functions

Register a function before parsing queries that use it:

```go
func printUpperMatches() error {
    parser := jsonpath.NewParser()
    if err := parser.Register(&jsonpath.Function{
        Name:   "upper",
        Params: []jsonpath.Type{jsonpath.ValueType},
        Result: jsonpath.ValueType,
        Call: func(args []any) any {
            v, _ := args[0].(*jsonpath.Value)
            s, ok := v.As[string]()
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
    for n, err := range path.Stream(strings.NewReader(`[{"name":"alice"},{"name":"bob"},{"name":42}]`)) {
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

`Call` must return the declared type: `*Value` for `ValueType`, `bool` for `LogicalType`, or `NodeList` for `NodesType`. `ValueType` and `NodesType` also accept `nil`; for `ValueType`, this means Nothing, not JSON null. A type mismatch panics. `Register` validates and copies the function.

### Value model

`*jsonpath.Value` preserves object member order and number text. `Array` and `Object` copy their input slices; `ValueOf` converts Go values into JSON values.

`Value` implements `MarshalJSONTo` and `UnmarshalJSONFrom` for `encoding/json/v2`. Unmarshaling requires a zero `Value`; otherwise it returns `ErrNotZeroValue`.

## How streaming works

A query uses a **streamed prefix** to navigate the token stream and skip unrelated values with `SkipValue`. Remaining segments run on decoded values. Filters and buffered selectors may also evaluate part of the prefix in memory.

`Path.StreamPrefix()` reports the streamable and total segment counts. It describes query capabilities, not a memory bound: selected values, filter candidates and buffered values may still need decoding, and selecting `$` requires the whole value.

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

Documents larger than memory can be queried when the input is streamed and the selected values, candidates, subtrees and buffers fit in memory. Retaining results adds to that cost.

Stopping `Stream` early leaves the unread input unvalidated. `StreamDecoder` instead attempts to skip the rest of the current value; check the next decoder read for errors.

## Performance

Measured on **2026-11-16** using revision `2f2e16f` plus the AsaiYusuke adapter:

- **Environment**: Intel Core i7-10700 (8 cores / 16 threads), Go 1.27.1, windows/amd64, `GOMAXPROCS=16`.
- **Method**: 52 cases run serially with `-benchtime=1s -count=8`; each metric is the median of eight samples. Time spread `(max - min) / median` was 3.3%–27.4%; small differences are not reliable rankings.
- **Input**: 1,444,702 bytes (1.38 MiB), containing two arrays of 20000 objects each and a scalar `target`. Input generation is not timed.
- **Metrics**: `B/op` is cumulative heap allocation per operation, not peak memory; `allocs/op` is the allocation count.

### Comparison with similar libraries

[`benchmarks/`](benchmarks) is a separate module, keeping comparison dependencies out of this library. Each case checks the expected result count, not values or order.

Versions: AsaiYusuke/jsonpath/v2 **v2.2.0**, ojg v1.28.9, theory/jsonpath v0.12.3, PaesslerAG/jsonpath v0.1.1. AsaiYusuke, ojg and PaesslerAG use the parenthesized filter `?(@.price == 99)`.

The tables use these four scenarios. Row order is for presentation, not a performance ranking:

| Scenario | Query | Results |
| --- | --- | --- |
| Projection | `$.items[*].id` | 20000 |
| Filter | `$.items[?@.price == 99].id` | 200 |
| Single | `$.target` | 1 |
| Descendant | `$..id` | 40000 |

#### End to end

From `[]byte` to results, including decoding. Each cell is time / allocated bytes (`B/op`):

| Implementation | Projection | Filter | Single | Descendant |
| --- | --- | --- | --- | --- |
| This library `StreamValues` | 9.39 ms / 2.15 MiB | 12.51 ms / 2.70 MiB | 5.74 ms / 10.70 KiB | 25.45 ms / 8.83 MiB |
| This library `StreamRaw` | 7.08 ms / 10.59 KiB | 11.35 ms / 2.70 MiB | 5.75 ms / 10.59 KiB | 25.52 ms / 8.83 MiB |
| This library `ParseJSON` + `QueryValues` | 13.60 ms / 9.54 MiB | 14.27 ms / 8.82 MiB | 14.11 ms / 8.82 MiB | 19.13 ms / 10.42 MiB |
| ojg | 21.61 ms / 21.61 MiB | 21.54 ms / 18.75 MiB | 18.69 ms / 18.32 MiB | 32.88 ms / 26.29 MiB |
| theory | 63.96 ms / 23.76 MiB | 63.23 ms / 23.45 MiB | 58.70 ms / 22.21 MiB | 87.46 ms / 31.13 MiB |
| AsaiYusuke | 59.58 ms / 23.99 MiB | 63.15 ms / 22.54 MiB | 61.18 ms / 22.21 MiB | 69.78 ms / 25.04 MiB |
| PaesslerAG | 66.38 ms / 25.39 MiB | 68.55 ms / 24.32 MiB | 58.03 ms / 22.21 MiB | 176.89 ms / 104.23 MiB |

#### Query only

Decoding is excluded. Each cell is time / allocation count (`allocs/op`); median counts can be fractional. PaesslerAG also parses the query in the timed loop (see caveats):

| Implementation | Projection | Filter | Single | Descendant |
| --- | --- | --- | --- | --- |
| This library `QueryValues` | 0.55 ms / 21 | 0.41 ms / 9 | 47.89 ns / 1 | 2.48 ms / 24 |
| This library `Query` | 1.58 ms / 109 | 0.41 ms / 19 | 26.88 ns / 1 | 5.87 ms / 194 |
| AsaiYusuke | 0.54 ms / 1 | 0.72 ms / 2 | 54.92 ns / 1 | 4.71 ms / 1 |
| ojg | 1.58 ms / 36 | 1.41 ms / 20421 | 360.95 ns / 2 | 9.03 ms / 120047 |
| theory | 1.74 ms / 40009 | 1.82 ms / 60410 | 93.82 ns / 4 | 12.81 ms / 280015 |
| PaesslerAG | 4.66 ms / 99952 | 4.62 ms / 80766 | 1012 ns / 18 | 100.53 ms / 2999901.5 |

### Findings and limitations

- Streaming reduces end-to-end time and allocations for projection, filter and single-result queries in this sample. For `$.target`, it allocates about 10.6 KiB, versus 18.32 MiB for ojg and 22.21 MiB for theory.
- Recursion can favor a decoded tree: `ParseJSON` + `QueryValues` takes 19.13 ms for `$..id`, versus 25.45 ms for `StreamValues`, which allocates less.
- Use `QueryValues` when locations are unnecessary. In pure projection, AsaiYusuke is close in time (0.54 ms vs 0.55 ms) and allocates fewer times (1 vs 21); the timing gap is within the observed variation. Its filter and descendant queries are slower in this sample.
- `Query` includes location tracking. Its projection allocates 3.55 MiB, versus 1.55 MiB for theory, 2.99 MiB for ojg and 320.02 KiB for AsaiYusuke.
- End-to-end results include different decoders: `jsontext` here, `encoding/json` for AsaiYusuke, theory and PaesslerAG, and ojg's own parser. Queries are precompiled except PaesslerAG's `Get`, which parses on each iteration. AsaiYusuke uses no caller-supplied reusable result buffer.
- Streaming consumes results without retaining them; other APIs collect slices. `StreamRaw` can also avoid result decoding. These are different output costs, not interchangeable workloads.
- Only one in-memory input shape and size was tested. The measurements exclude file I/O and peak memory, and establish neither scaling trends nor performance on documents larger than memory.

### Reproducing the results

From the repository root:

```bash
cd benchmarks
go test -mod=readonly -run "^$" -bench "^(BenchmarkEndToEnd|BenchmarkQueryOnly)$" -benchmem -benchtime=1s -count=8
```

## Specification notes and limits

- **Anchors**: I-Regexp treats `^` and `$` outside character classes as anchors, consistent with the bundled CTS.
- **Unicode classes**: inside character classes, `\p{Cn}` is unsupported and `\p{C}` excludes unassigned code points because Go has no Cn table.
- **Filter depth**: nesting is limited to 1000 levels, counting parentheses, nested filters and function arguments. Deeper queries return `*SyntaxError` to prevent stack exhaustion.
- **Regexp limits**: patterns allow at most 1000 nested groups and quantifier counts up to 1000, following Go's `regexp` limits. Larger patterns are rejected, whether they come from the query or the document.
- **Numbers**: `ParseJSON`, `ReadJSON` and `DecodeValue` reject numbers outside the `float64` range, such as `1e400`. Streaming checks decoded numbers, not skipped numbers or direct raw results. Underflow to zero, such as `1e-400`, is accepted.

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
