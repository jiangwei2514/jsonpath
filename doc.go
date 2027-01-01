// Package jsonpath provides JSONPath queries based on RFC 9535
// (https://www.rfc-editor.org/rfc/rfc9535) and passes the bundled Compliance
// Test Suite. Its standards profile includes exact decimal number comparisons and
// bounded filter and regexp nesting. For compatibility with that suite, regexp
// ^ and $ outside character classes are anchors, rather than literal characters
// as in strict RFC 9485 I-Regexp. See the README's Important limits section.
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
// # Query lifecycle and errors
//
// [Source] chooses the input; [Path.Nodes], [Path.Values] and [Path.Raw] choose
// the output; [Results] chooses iteration, collection or a single match.
// Results is a lazy query, not a cache. Each terminal operation evaluates anew.
// [FromValue] and [FromJSON] can be evaluated repeatedly and concurrently while
// their inputs remain immutable. [FromReader] consumes its reader without replay;
// [FromDecoder] consumes the next JSON value on each evaluation. Copying a Source
// or Results shares the input and does not reset its position.
//
// Collect returns no partial results on error. All may yield successful results
// before a final input error; consumers must check each yielded error. One reports
// [ErrNoMatch] or [ErrMultipleMatches] for wrong cardinality, unless an input error
// is encountered during evaluation or required completion checks.
// FromJSON validates the whole text for Collect, One and First. FromReader stops
// reading when First finds a match or One finds a second match; unread input is
// not validated, and decoder read-ahead prevents reliable resumption. FromDecoder
// instead attempts to skip the rest of the current value; One and First report
// skip errors, but All cannot report them after its consumer has stopped. After
// a decoder error, recovery is not guaranteed.
//
// Misuse is reported by the terminal operations rather than by panics: a nil or
// zero Path yields [ErrInvalidPath], and a nil reader or decoder yields [ErrNilInput].
//
// # Result ownership
//
// Nodes and Values may be retained but their Values remain immutable and may be
// shared with the input. Collect returns []Node for node results; read each
// Node's Value, NormalizedPath or Pointer directly.
//
// Raw text is read-only. All guarantees its validity only during the yield call
// or range-loop body; use bytes.Clone there before retaining it, including before
// an early break. Collect, One and First return retainable Raw text: Reader and
// Decoder results are copied, but directly selected JSON results may borrow the
// input buffer. Clone borrowed text to detach it; a small result can otherwise
// keep the whole input alive. Direct selections preserve input formatting;
// values evaluated in memory are encoded as compact JSON.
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
// Named descendant queries such as $..id and $..items[*].id can stream
// directly from a reader or decoder. Matches inside an object may still wait
// for the object's own match or closing delimiter to preserve result order.
// Unsupported descendant shapes and slices with a negative step are evaluated
// in memory on the current subtree, together with the segments after them.
//
// For filters referring to the root ($), [FromJSON] with default options can
// retain just the referenced fields when each reference starts with a child
// name and the query supports byte evaluation. [FromReader] and [FromDecoder]
// also support sibling references for a named filter target. If the target
// appears first, its full JSON text is buffered until the dependencies arrive
// or the root object closes. Other root-referencing queries decode the whole
// document.
//
// Selecting $ with Nodes or Values requires the whole decoded value; Raw can
// return the whole input text without decoding a Value tree, but still retains
// that entire text in memory. Streaming does not guarantee constant memory:
// selected values, candidates, subtrees and buffers must fit in memory, and
// Collect additionally retains all results.
//
// How a query is split between streaming and in-memory evaluation is not part of
// the API and may change. Whole-input validation does not decode every number:
// Raw selections and skipped values may succeed for numbers that cannot be
// represented as a Value. [ErrNumberOutOfRange] is reported only for numbers that
// evaluation decodes.
package jsonpath
