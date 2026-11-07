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
// order as [Path.Query]. That order is one of the orders RFC 9535 allows: the
// results of a segment are concatenated in selector order (Section 2.5.1.2),
// and the children of an object are visited in document order, as Sections
// 2.3.2.2 and 2.3.5.2 permit, since the order of the members of an object is
// not stipulated. Parts of the input that cannot match are skipped without
// being materialized; see [Path.StreamPrefix] for which parts of a query are
// streamed.
//
// Name and index selectors (including several in one segment, such as
// $[0,1], $['b','a'] or $[-1]), wildcards, filters that do not refer to the
// root, and slices with a positive step are all streamed. Negative indexes and
// negative slice bounds need the length of the array, so only a window of its
// last elements is kept instead of the whole array; for a negative index or
// slice start the window holds raw JSON text, and only the selected elements
// are decoded. When a selector matches
// before an earlier selector of the same segment, as in $['b','a'] on a
// document where "a" comes first, its value is kept until its turn comes.
// Kept values are decoded in full, so they cost their whole size.
package jsonpath
