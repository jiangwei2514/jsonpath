// Package jsonpath implements JSONPath as specified in RFC 9535
// (https://www.rfc-editor.org/rfc/rfc9535).
//
// JSON text is decoded and encoded with the standard library package
// encoding/json/jsontext (Go 1.27+). Decoded documents are
// represented by [*Value], an immutable JSON value that preserves the order of
// object members and the original text of numbers.
//
// # Usage
//
//	p, err := jsonpath.Parse(`$.store.book[?@.price < 10].title`)
//	if err != nil {
//		// handle syntax / well-typedness error
//	}
//	nodes, err := p.QueryJSON(data)
//	for _, n := range nodes {
//		fmt.Println(n.NormalizedPath(), n.Value)
//	}
//
// # Supported features
//
//   - root identifier "$" and current node identifier "@"
//   - child segments ("[...]", ".name", ".*") and descendant segments ("..")
//   - name, wildcard, index, array slice and filter selectors
//   - logical operators "||", "&&", "!", parentheses, comparison operators
//     "==", "!=", "<", "<=", ">", ">=" and existence tests
//   - the function extensions length(), count(), match(), search() and value(),
//     including the type system of RFC 9535 Section 2.4; match() and search()
//     use I-Regexp (RFC 9485) translated to Go's regexp syntax
//   - user-defined function extensions via [Parser.Register]
//   - Normalized Paths (RFC 9535 Section 2.7) and JSON Pointers (RFC 6901) for
//     every resulting node
//
// # Streaming
//
// [Path.Stream] and [Path.StreamDecoder] evaluate a query directly on a
// jsontext token stream and yield nodes as soon as they are found, in the same
// order as [Path.Query]. Parts of the input that cannot match are skipped
// without being materialized; see [Path.StreamPrefix] for which parts of a
// query are streamed.
package jsonpath
