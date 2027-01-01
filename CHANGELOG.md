# Changelog

## [v0.3.0]

No exported API changes. The minimum Go version remains 1.27. For deployments, use Go 1.27.5 or newer to include the standard-library fix for [GO-2026-7038](https://pkg.go.dev/vuln/GO-2026-7038).

**Behavior change:** filters and `Value.Equal` compare accepted JSON numbers by exact decimal value, including numbers nested in arrays and objects. For example, `$[?@ == 9007199254740992]` on `[9007199254740992,9007199254740993]` matched both elements in v0.2.0 and matches only the first in v0.3.0. Equivalent forms such as `1.0` and `1e0` still compare equal. The comparison change does not alter numeric range checks, conversions or original JSON text.

- `FromReader` and `FromDecoder` stream supported named descendant queries such as `$..id` and `$..items[*].id` instead of decoding the whole descendant subtree first. Matches can still wait behind an ancestor to preserve result order, and unsupported descendant shapes fall back to the in-memory walker.
- `FromJSON` descendant queries index large nested container boundaries during validation to avoid repeatedly scanning the same subtree on deeply nested inputs.
- Streaming filters can project nested object members. Simple scalar predicates with a static result path can test raw fields and locate the result in the same scan, avoiding materialization of rejected objects.
- Supported root-referencing filters can avoid decoding the whole document. Default `FromJSON` validates the document up front and retains only the root members the references observe. `FromReader` and `FromDecoder` can use sibling fields as inputs for a filter on a named root member. If the target comes first, the reader buffers its full JSON text until the dependencies arrive or the root object closes. Place small dependency fields first when you control the input layout. Unsupported queries still decode the whole document.

## [v0.2.0] — 2026-12-23

No public API changes. Existing queries need no migration. The minimum Go version remains 1.27.

- `FromJSON` now validates and evaluates common queries directly on the input bytes, including projections, positive-step slices, supported filters and name/index descendants. Other queries fall back to the existing execution paths.
- `ParseJSON` now validates and builds the document in a single pass by default. Explicit decoder options still use the general decoder.
- Streaming filters can reuse temporary storage for rejected candidates and avoid building entire objects for simple field comparisons.
- The benchmark suite now compares byte, reader and parsed-document queries and includes scale and peak-memory profiles.

## [v0.1.0] — 2026-12-05

Initial release with RFC 9535 JSONPath queries, streaming and in-memory inputs, value and raw JSON results, normalized paths, JSON Pointers and custom functions.

[v0.3.0]: https://github.com/jiangwei2514/jsonpath/compare/v0.2.0...v0.3.0
[v0.2.0]: https://github.com/jiangwei2514/jsonpath/compare/v0.1.0...v0.2.0
[v0.1.0]: https://github.com/jiangwei2514/jsonpath/releases/tag/v0.1.0
