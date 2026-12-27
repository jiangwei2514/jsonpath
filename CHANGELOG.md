# Changelog

## Unreleased

- `FromJSON` descendant queries index large nested container boundaries during validation to avoid repeatedly scanning the same subtree on deeply nested inputs.
- Reader and Decoder descendant queries batch results waiting for an ancestor's match, reducing allocation without changing result order.
- Behavior change: filters and `Value.Equal` (including nested arrays and objects) compare JSON numbers by exact decimal value. Distinct numbers that round to the same `float64` no longer compare equal. Numeric range checks, conversions and original JSON text are unchanged.
- Streaming filters can project nested object members. Simple scalar predicates with a static result path can test raw fields and locate the result in the same scan, avoiding materialization of rejected objects.
- Filters referring to the root (`$`) no longer decode the whole document. `FromJSON` validates the input up front and retains only the root members the references observe. `FromReader` and `FromDecoder` stream a filter placed directly on a named root member, using sibling fields as inputs and buffering only that member's text when it appears before them. Other layouts still decode the whole document.

## [v0.2.0] — 2026-12-23

No public API changes. Existing queries need no migration. The minimum Go version remains 1.27.

- `FromJSON` now validates and evaluates common queries directly on the input bytes, including projections, positive-step slices, supported filters and name/index descendants. Other queries fall back to the existing execution paths.
- `ParseJSON` now validates and builds the document in a single pass by default. Explicit decoder options still use the general decoder.
- Streaming filters can reuse temporary storage for rejected candidates and avoid building entire objects for simple field comparisons.
- The benchmark suite now compares byte, reader and parsed-document queries and includes scale and peak-memory profiles.

## [v0.1.0] — 2026-12-05

Initial release with RFC 9535 JSONPath queries, streaming and in-memory inputs, value and raw JSON results, normalized paths, JSON Pointers and custom functions.

[v0.2.0]: https://github.com/jiangwei2514/jsonpath/compare/v0.1.0...v0.2.0
[v0.1.0]: https://github.com/jiangwei2514/jsonpath/releases/tag/v0.1.0
