# jsonpath

[![Go Reference](https://pkg.go.dev/badge/github.com/jiangwei2514/jsonpath.svg)](https://pkg.go.dev/github.com/jiangwei2514/jsonpath)
[![Go Version](https://img.shields.io/badge/go-1.27%2B-00ADD8?logo=go)](https://go.dev/)
[![RFC 9535](https://img.shields.io/badge/RFC-9535-blue)](https://www.rfc-editor.org/rfc/rfc9535)
[![CTS](https://img.shields.io/badge/CTS-passing-brightgreen)](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite)

A Go JSONPath library that implements [RFC 9535](https://www.rfc-editor.org/rfc/rfc9535) and can **evaluate queries on an `io.Reader` as a stream**.

```go
p := jsonpath.MustParse(`$.store.book[?@.price < 10].title`)

// Read straight from a file or an HTTP body. Results are emitted as they are
// found, and memory does not grow with the size of the document.
for n, err := range p.Stream(f) {
    if err != nil { return err }
    fmt.Println(n.NormalizedPath(), n.Value)
}
```

## Features

- **Complete RFC 9535**: name, wildcard, index, slice and filter selectors; child and descendant (`..`) segments; logical and comparison operators; the `length()`, `count()`, `match()`, `search()` and `value()` functions with their type system. Passes every case of the official [Compliance Test Suite](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite).
- **Streaming evaluation**: `Stream` and `StreamDecoder` run directly on the token stream of `encoding/json/jsontext`. Irrelevant input is skipped and no syntax tree is built, so logs, NDJSON and `http.Response.Body` larger than memory can be queried.
- **Location for every result**: Normalized Path (RFC 9535 §2.7) and JSON Pointer (RFC 6901).
- **Faithful value model**: `*Value` is immutable, keeps the order of object members and the original text of numbers, and implements the `encoding/json/v2` marshaling interfaces.
- **Raw JSON output**: `QueryJSONRaw` and `StreamRaw` return the JSON text of each result, ready to forward or to decode into a struct.
- **Extensible**: register custom functions with `Parser.Register`.
- **I-Regexp**: `match()` and `search()` use [RFC 9485](https://www.rfc-editor.org/rfc/rfc9485) I-Regexp, translated to Go's `regexp` syntax.

## Installation

Requires Go 1.27 or later (`encoding/json/jsontext` and `encoding/json/v2` are standard library packages since Go 1.27).

```bash
go get github.com/jiangwei2514/jsonpath
```

## Quick start

### Query a document in memory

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

### Stream a query

`Stream` takes an `io.Reader` and returns an `iter.Seq2[Node, error]`. Each node is yielded as soon as it is found, in the same order as `Query`.

```go
p, err := jsonpath.Parse(`$.store.book[?@.price < 10 && match(@.author, '.*Rees')].title`)
if err != nil { /* *jsonpath.SyntaxError */ }

for n, err := range p.Stream(r) { // r can be an *os.File, an http.Response.Body, ...
    if err != nil { /* JSON error; some results may have been yielded before it */ }
    fmt.Println(n.NormalizedPath(), n.Pointer(), n.Value)
}
```

If you only need values and not locations, use `StreamValues`. It skips building a location for every result:

```go
for v, err := range p.StreamValues(f) {
    if err != nil { return err }
    fmt.Println(v) // *jsonpath.Value
}
```

For NDJSON or any sequence of JSON values, read one value at a time from a shared `jsontext.Decoder` with `StreamDecoder`:

```go
p := jsonpath.MustParse(`$.user.name`)
dec := jsontext.NewDecoder(strings.NewReader(`{"user":{"name":"alice"}}
{"user":{"name":"bob"}}
{"other":1}
`))

for dec.PeekKind() != jsontext.KindInvalid {
    for n, err := range p.StreamDecoder(dec) { // breaking early still consumes the current value; dec stays usable
        if err != nil { return err }
        fmt.Println(n.NormalizedPath(), n.Value)
    }
}
```

```text
$['user']['name'] "alice"
$['user']['name'] "bob"
```

## API overview

| Use case | API | Notes |
| --- | --- | --- |
| Document already in memory, queried repeatedly | `ParseJSON` + `Query` | Decode once, query many times |
| Values only, no locations | `QueryValues` / `StreamValues` | No location tracking: faster, fewer allocations |
| A single result | `QueryOne` / `QueryFirst` | `QueryFirst` stops at the first match; `QueryOne` stops at the second and otherwise returns `ErrNoMatch` / `ErrMultipleMatches` |
| Query a `[]byte` directly | `QueryJSON` | Streams when the first segment allows it, otherwise calls `ParseJSON` first |
| Large document, few fields needed | `Stream(r)` | Does not build the whole `Value` tree |
| Results to decode into structs or forward as-is | `QueryJSONRaw` / `StreamRaw` | Returns JSON text, no `*Value` |
| Several consecutive values / NDJSON | `StreamDecoder` / `StreamDecoderRaw` | Share one `jsontext.Decoder` |

See [pkg.go.dev](https://pkg.go.dev/github.com/jiangwei2514/jsonpath) for the full documentation.

### Raw JSON text

RFC 9535 specifies which nodes are selected, not how results are delivered (§2.1.2). When results are going to be decoded into structs or forwarded unchanged, use the `*Raw` APIs:

```go
vals, err := p.QueryJSONRaw(data) // results reached directly are subslices of data: do not modify data while using them
for _, v := range vals {
    var b Book
    if err := json.Unmarshal(v, &b); err != nil { return err }
}

for raw, err := range p.StreamRaw(f) { // raw is only valid during the iteration; bytes.Clone it to keep it
    if err != nil { return err }
    fmt.Println(string(raw))
}
```

- Results and their order are the same as with `QueryValues` / `StreamValues`.
- A result reached directly by the stream is the input text (without surrounding whitespace). A result selected by a segment that runs in memory is already decoded, so its compact encoding is returned. Both represent the same JSON value.

### Custom functions

```go
p := jsonpath.NewParser()
p.Register(&jsonpath.Function{
    Name:   "upper",
    Params: []jsonpath.Type{jsonpath.ValueType},
    Result: jsonpath.ValueType,
    Call: func(args []any) any {
        v, _ := args[0].(*jsonpath.Value)
        s, ok := v.As[string]()
        if !ok { return nil } // Nothing
        return jsonpath.String(strings.ToUpper(s))
    },
})

path, _ := p.Parse(`$[?upper(@.name) == 'BOB']`)
for n, err := range path.Stream(strings.NewReader(`[{"name":"alice"},{"name":"bob"},{"name":42}]`)) {
    if err != nil { return err }
    fmt.Println(n.NormalizedPath(), n.Value)
}
```

```text
$[1] {"name":"bob"}
```

The return value of `Call` must match the declared `Result` type: `*Value` for `ValueType`, `bool` for `LogicalType`, `NodeList` for `NodesType` (`ValueType` and `NodesType` may also return `nil`). Otherwise it panics with a descriptive message. `Register` copies the `Function` it is given.

### The Value model

`*jsonpath.Value` is an immutable JSON value:

- It keeps the original order of object members and the original text of numbers.
- It implements `MarshalJSONTo` / `UnmarshalJSONFrom` of `encoding/json/v2`. Unmarshaling only writes into a zero `Value`; otherwise it returns `ErrNotZeroValue`.
- `Array` and `Object` copy the slices they are given. Any Go value can be converted with `jsonpath.ValueOf(x)`.

## How streaming works

A streamed query is split into a **streamed prefix** of segments and a **remaining part** that runs in memory. The prefix works directly on the token stream: values that do not match are skipped with `SkipValue` and never materialized. When the prefix ends, each selected value is decoded into a `*Value` and the remaining segments are evaluated on it.

`Path.StreamPrefix()` returns the number of streamed segments and the total number of segments. If the two are equal, the document is never parsed as a whole, but memory is not necessarily proportional to the results only: with a multi-selector, a value that matches before an earlier selector is decoded and kept until its turn, and the window of a negative index or bound also takes memory. How each segment is handled:

| Segment | Handling |
| --- | --- |
| `.name`, `['name']`, `*`, index `[3]`, multi-selectors `[0,1]` `['b','a']` `[-1,0]` | Streamed; parts that do not match are skipped. A multi-selector emits in selector order: a value that matches early but comes later in the order is fully decoded and kept until its turn |
| Positive-step slices `[1:10:2]`, `[-3:]`, `[:-1]`, `[1:-1:2]` | Streamed. A negative bound needs the array length, so only the window of elements it can reach is kept. For a negative start the window holds raw text and only the selected elements are decoded once the array has been read; for a negative end the window is mostly results and holds decoded values |
| Negative index `[-1]` | Same as a negative start: the tail of the array is kept as raw text and only the selected element is decoded at the end |
| Filter `[?...]` (referring to `@` only) | Candidates are streamed and only the current element is parsed. Only members that the filter and the following segments refer to by name are decoded, the rest are skipped. With `..`, `*`, a slice, a use of `@` as a whole, or a filter in the last segment, the whole candidate is parsed |
| `..`, negative-step slices `[::-1]`, multi-selectors mixed with wildcard / slice / filter | Only the current subtree is parsed into memory, then the remaining segments run on it |
| A filter that refers to `$` | The whole document is parsed into memory |

The benefit is largest when the prefix can be skipped by streaming (for example `$.a.b[*].c`, `$[0].name`, `$['b','a'].c`). Filters parse candidates one by one, and everything after `..` is parsed into memory as a subtree, so for these the gain is only that unrelated siblings are not parsed, which is less than a pure projection. Negative indexes and bounds need the whole array before the result is known, so they cannot stop early; their memory depends on the window size and the size of the elements in it, not on the length of the array.

### Comparison with other implementations

| | This library `Stream` | gjson | ojg / theory / ajson / PaesslerAG |
| --- | --- | --- | --- |
| Input | `io.Reader`, queried as it is read | Whole `[]byte` / `string` must be in memory | Must be decoded into a tree first |
| Extra memory | O(matched results + kept values) | O(1) (results alias the buffer) | O(whole document) |
| Documents larger than memory | Yes | No | No |
| Full RFC 9535 syntax | Yes | No (own syntax, no `$..`) | Yes |
| NormalizedPath / Pointer per result | Yes (`StreamValues` turns it off) | No (byte offset `Index` only) | Not all |
| Stop reading early | Yes | Yes (but the document is already in memory) | No (document already read) |

## Performance

Decoding is almost always the dominant cost. For a 2.25 MiB document of 20000 objects, `ParseJSON` takes about 22 ms, while a single query takes only 0.7 to 2.1 ms. The numbers below come from `go test -bench` (see `bench_test.go`) and measure the query only, on an already parsed document:

```text
$.items[*].id   Query 2.1 ms / 111 allocs / 3.7 MB  ->  QueryValues 0.7 ms / 21 allocs / 761 KB
```

Streaming gain (`BenchmarkFilter`, query `$.items[?@.price == 99].id`): `ParseJSON` followed by `Query` takes 22 ms / 10.9 MB, `Stream` only 13 ms / 3.5 MB, and the gap widens as the document grows.

Raw text paths (`BenchmarkRaw`):

```text
$.items[*]                QueryJSON 13.0 ms / 138k allocs  ->  QueryJSONRaw 5.6 ms / 43 allocs
                          StreamValues 12.8 ms / 3.4 MB    ->  StreamRaw 5.9 ms / 9.6 KB
$.skip (one large array)  QueryJSON 15.5 ms / 7.2 MB       ->  QueryJSONRaw 3.9 ms / 1.5 KB
```

Results depend on the hardware; run `go test -bench . -benchmem` to reproduce them on your machine.

### Comparison with similar libraries

The comparison code lives in [`benchmarks/`](benchmarks), a separate module so that the other libraries are not dependencies of this one. The document is 2.25 MiB and holds two arrays of 20000 objects each. Every case first checks that all libraries select the same number of nodes.

Environment: Intel i7-10700, Go 1.27.1, windows/amd64; median of `-count 8`, with a spread of 3% to 15%. Versions: ojg v1.28.9, theory/jsonpath v0.12.3, PaesslerAG/jsonpath v0.1.1. PaesslerAG does not implement RFC 9535, so the filter is rewritten in its syntax (`?(@.price == 99)`).

**End to end**: from `[]byte` to results, including decoding. Time / memory:

| Query | This library `StreamValues` | This library `StreamRaw` | This library `ParseJSON`+`QueryValues` | ojg | theory | PaesslerAG |
| --- | --- | --- | --- | --- | --- | --- |
| `$.items[*].id` (20000 results) | 9.6 ms / 1.0 MiB | **7.4 ms / 9 KiB** | 15.4 ms / 11 MiB | 21.6 ms / 22 MiB | 64.6 ms / 24 MiB | 68.6 ms / 25 MiB |
| `$.items[?@.price == 99].id` (200 results) | **14.1 ms / 3.5 MiB** | 15.9 ms / 3.5 MiB | 22.5 ms / 10 MiB | 23.7 ms / 19 MiB | 82.0 ms / 23 MiB | 72.8 ms / 24 MiB |
| `$.target` (1 result) | **6.4 ms / 9 KiB** | 6.6 ms / 9 KiB | 18.0 ms / 10 MiB | 20.9 ms / 18 MiB | 66.9 ms / 22 MiB | 68.5 ms / 22 MiB |
| `$..id` (40000 results) | 26.2 ms / 10.5 MiB | 26.7 ms / 10.5 MiB | **19.9 ms / 12 MiB** | 31.7 ms / 26 MiB | 84.6 ms / 31 MiB | 191 ms / 104 MiB |

**Query only**: the document is already decoded, only the query is timed. Time / allocations:

| Query | This library `QueryValues` | This library `Query` | ojg | theory | PaesslerAG |
| --- | --- | --- | --- | --- | --- |
| `$.items[*].id` | **0.57 ms / 21** | 1.66 ms / 111 | 1.54 ms / 36 | 1.78 ms / 40k | 5.09 ms / 100k |
| `$.items[?@.price == 99].id` | **0.47 ms / 9** | **0.45 ms / 21** | 1.79 ms / 20k | 2.02 ms / 60k | 5.22 ms / 80k |
| `$.target` | 54 ns / 1 | **43 ns / 1** | 400 ns / 2 | 110 ns / 4 | 1155 ns / 18 |
| `$..id` | **2.7 ms / 24** | 6.4 ms / 196 | 9.8 ms / 120k | 14.4 ms / 280k | 112 ms / 3M |

Conclusions and caveats:

- When the document is read once and few results are selected, streaming is clearly ahead in both time and memory (memory is one to three orders of magnitude lower than ojg and theory).
- Streaming is not always the fastest: after `$..id` the subtree is parsed into memory, and an in-memory `ParseJSON` + `QueryValues` is faster (19.9 ms vs 26.2 ms); streaming only keeps its advantage in memory.
- In the query-only table, `Query` (which tracks NormalizedPath / Pointer) is on par with ojg and theory on `$.items[*].id` and has no advantage there. It also uses more memory (3.5 MiB) than theory (1.5 MiB) and ojg (3.0 MiB). Use `QueryValues` when only values are needed.
- The libraries use different decoders (this library uses `jsontext`, theory and PaesslerAG use `encoding/json`, ojg has its own parser), so the end-to-end numbers reflect the whole pipeline, not the evaluation engine alone. The query-only table removes the decoding difference.
- Only one document shape was tested. With small documents (a few KB) the relative advantage of streaming is smaller.

## Differences from the specification

- In I-Regexp, `^` and `$` outside a character class are treated as anchors, consistent with the CTS and with the major implementations.
- `\p{Cn}` inside a character class is not supported, and `\p{C}` inside a character class does not match unassigned code points. Go's `unicode` package has no Cn table.
- Filter expressions can be nested at most 1000 levels deep (parentheses, `@[?...]` inside a filter and function arguments each count as one level); beyond that `Parse` returns a `*SyntaxError`. RFC 9535 sets no limit, but without one a malicious query could exhaust the stack and crash the process.
- An I-Regexp is limited like Go's `regexp`: at most 1000 nested groups and at most 1000 in a quantifier (`a{1000}` is accepted, `a{1001}` is not). RFC 9485 sets no limits, but the pattern is translated to Go's syntax, so a pattern beyond them is rejected instead of silently never matching. Patterns come from the query *and* from the document (`match(@, @.pattern)`), so both are bounded; without the bound a deeply nested pattern would overflow the stack, which cannot be recovered.
- A JSON number outside the range of `float64` (such as `1e400`) is reported as an error by `ParseJSON`, `ReadJSON`, `DecodeValue` and the `*JSON` query methods, instead of being silently rounded to `+Inf` (which would make two different numbers compare equal). RFC 9535 Section 2.1 requires an indication of overflow. A number that underflows to zero (`1e-400`) is accepted, as IEEE 754 arithmetic rounds it.

## Testing

```bash
go test ./...
go test -race ./...            # requires cgo
go test -bench . -benchmem     # benchmarks
```

`testdata/cts.json` comes from the official [JSONPath Compliance Test Suite](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite); all of its cases currently pass.

## Contributing

Issues and pull requests are welcome:

1. When you find a bug or a deviation from the specification, please include a minimal reproduction (query, input document, expected and actual result).
2. Before sending a PR, run `go vet ./...` and `go test ./...`, and add tests for new behavior.
3. For performance changes, include before and after results of `go test -bench`.

## References

- [RFC 9535: JSONPath: Query Expressions for JSON](https://www.rfc-editor.org/rfc/rfc9535)
- [RFC 9485: I-Regexp: An Interoperable Regular Expression Format](https://www.rfc-editor.org/rfc/rfc9485)
- [RFC 6901: JSON Pointer](https://www.rfc-editor.org/rfc/rfc6901)
- [JSONPath Compliance Test Suite](https://github.com/jsonpath-standard/jsonpath-compliance-test-suite)
