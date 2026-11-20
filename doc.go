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
//	nodes, err := p.Nodes(jsonpath.FromJSON(data)).Collect()
//	if err != nil {
//		panic(err)
//	}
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
// [Source] chooses the input; [Path.Nodes], [Path.Values] and [Path.Raw]
// choose the output; [Results] chooses iteration, collection or a single match.
// [FromReader] and [FromDecoder] evaluate directly on a jsontext token stream.
// Results.All yields matches as soon as they are found, in the same order as
// evaluation on [FromValue]. That order is one of the orders RFC 9535 allows: the
// results of a segment are concatenated in selector order (Section 2.5.1.2),
// and the children of an object are visited in document order, as Sections
// 2.3.2.2 and 2.3.5.2 permit, since the order of the members of an object is
// not stipulated.
//
// Parts of the input that the query cannot select are skipped without being
// decoded. Some selectors have to keep part of the input until they can
// produce their results:
//
//   - a selector that matches before an earlier selector of the same
//     segment, as in $['b','a'] on a document where "a" comes first, keeps
//     its value until its turn comes
//   - negative indexes and slice bounds, as in $[-1] or $[:-2], keep the
//     trailing elements of the array that they can reach
//   - a filter keeps each candidate while it is tested
//
// Some segments, such as descendant segments and slices with a negative step,
// are evaluated in memory, together with the segments after them, on the
// value they apply to, and a filter that refers to the root ($) decodes the
// whole document. How a query is split between streaming and in-memory
// evaluation is not part of the API and may change; it affects memory use and
// speed, not which values are selected.
package jsonpath
