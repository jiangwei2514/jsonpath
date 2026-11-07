package jsonpath

import (
	"encoding/json/jsontext"
	"io"
	"iter"
)

// Streaming evaluation.
//
// A query is split into a streamable prefix and a remainder. The prefix is
// evaluated directly on the jsontext token stream: values that cannot match
// are skipped with Decoder.SkipValue and never materialized. Once the prefix
// has been consumed, the selected value is decoded into a *Value and the
// remainder is evaluated in memory.
//
// A segment is streamable if it is a child segment with exactly one selector
// whose results are in document order and do not depend on the size of the
// input:
//
//   - name selectors ($.a, $['a'])
//   - wildcard selectors ($.*, $[*])
//   - non-negative index selectors ($[3])
//   - slice selectors with a positive step and non-negative bounds ($[1:10:2])
//   - filter selectors ($[?@.price < 10]); each candidate child is
//     materialized on its own to evaluate the filter, keeping only the
//     members that the filter and the following segment can observe (see
//     projectableNames)
//
// Descendant segments, negative indexes, negative-step or negative-bound
// slices and segments with several selectors are evaluated in memory on the
// subtree they apply to. If a filter refers to the root ($), the whole
// document is materialized.

// streamPrefix returns the number of leading segments of q that can be
// evaluated on a token stream.
func streamPrefix(q *query, absRef bool) int {
	if absRef {
		return 0
	}
	for i, s := range q.segments {
		if !streamableSegment(s) {
			return i
		}
	}
	return len(q.segments)
}

func streamableSegment(s *segment) bool {
	if s.descendant || len(s.selectors) != 1 {
		return false
	}
	switch sel := s.selectors[0].(type) {
	case *nameSelector, wildcardSelector, *filterSelector:
		return true
	case *indexSelector:
		return sel.index >= 0
	case *sliceSelector:
		return sel.step > 0 && (!sel.hasStart || sel.start >= 0) && (!sel.hasEnd || sel.end >= 0)
	}
	return false
}

// StreamPrefix reports how many leading segments of the query are evaluated
// directly on the token stream by [Path.Stream] and [Path.StreamDecoder].
// If it equals the number of segments, only the selected values (or, for
// filters, the individual candidates) are ever held in memory.
func (p *Path) StreamPrefix() (streamed, total int) {
	return p.streamPrefix, len(p.q.segments)
}

// Stream reads a single JSON text from r and yields the resulting nodes as
// they are found, in the same order as [Path.Query]. Apart from whitespace, r
// must contain nothing but the JSON value.
//
// Nodes may be yielded before a syntax error later in the input is detected;
// in that case the error is yielded last. Iteration stops after an error.
func (p *Path) Stream(r io.Reader, opts ...jsontext.Options) iter.Seq2[Node, error] {
	return func(yield func(Node, error) bool) {
		dec := jsontext.NewDecoder(r, opts...)
		s := p.newStreamer(dec, yield, nil)
		if !s.run() {
			return
		}
		if _, err := dec.ReadToken(); err != io.EOF {
			if err == nil {
				err = ErrTrailingData
			}
			yield(Node{}, err)
		}
	}
}

// StreamValues is like [Path.Stream] but yields only the values of the nodes,
// in the same order as [Path.QueryValues]. No location is tracked, so it
// allocates about half as much as Stream on queries that return many nodes,
// and it is slightly faster; use it when the Normalized Path or the JSON
// Pointer of a node is not needed.
//
// Apart from whitespace, r must contain nothing but the JSON value.
func (p *Path) StreamValues(r io.Reader, opts ...jsontext.Options) iter.Seq2[*Value, error] {
	return func(yield func(*Value, error) bool) {
		dec := jsontext.NewDecoder(r, opts...)
		s := p.newStreamer(dec, nil, yield)
		if !s.run() {
			return
		}
		if _, err := dec.ReadToken(); err != io.EOF {
			if err == nil {
				err = ErrTrailingData
			}
			yield(nil, err)
		}
	}
}

// StreamDecoder reads the next JSON value from dec and yields the resulting
// nodes as they are found, in the same order as [Path.Query]. The value may be
// a top-level value or a value nested inside a document the caller is
// navigating with dec; node paths are relative to that value.
//
// If the caller stops the iteration early, the remainder of the value is
// skipped so that dec is positioned after it, ready for the next value. An
// error encountered while skipping cannot be delivered through the iterator
// (the caller has already stopped it); dec is then left as after any other
// error, so callers that keep using dec should check its next read.
// After an error the state of dec is unspecified.
func (p *Path) StreamDecoder(dec *jsontext.Decoder) iter.Seq2[Node, error] {
	return func(yield func(Node, error) bool) {
		depth := dec.StackDepth()
		s := p.newStreamer(dec, yield, nil)
		if s.run() || !s.stopped {
			return
		}
		skipToDepth(dec, depth)
	}
}

// StreamDecoderValues is like [Path.StreamDecoder] but yields only the values
// of the nodes; see [Path.StreamValues]. The value may be a top-level value or
// a value nested inside a document the caller is navigating with dec.
func (p *Path) StreamDecoderValues(dec *jsontext.Decoder) iter.Seq2[*Value, error] {
	return func(yield func(*Value, error) bool) {
		depth := dec.StackDepth()
		s := p.newStreamer(dec, nil, yield)
		if s.run() || !s.stopped {
			return
		}
		skipToDepth(dec, depth)
	}
}

// skipToDepth consumes the rest of the current value, after the consumer
// stopped the iteration early, so that dec is positioned after it.
func skipToDepth(dec *jsontext.Decoder, depth int) {
	for dec.StackDepth() > depth {
		var err error
		switch dec.PeekKind() {
		case jsontext.KindEndObject, jsontext.KindEndArray:
			_, err = dec.ReadToken()
		default:
			err = dec.SkipValue()
		}
		if err != nil {
			return
		}
	}
}

type streamer struct {
	dec    *jsontext.Decoder
	vd     valueDecoder // reused for every value materialized from dec
	segs   []*segment
	prefix int
	rest   walker // evaluates the segments after the prefix in memory
	yield  func(Node, error) bool
	// yieldValue is set instead of yield by the values-only entry points. It
	// also disables location tracking: with a nil root, child and elem return
	// nil, so no location is ever allocated.
	yieldValue func(*Value, error) bool
	start      *location // rootLocation, or nil when paths are not tracked
	stopped    bool      // the consumer stopped the iteration
	err        error
	// proj maps a segment index to the members a filter candidate must keep,
	// or nil when the candidate has to be decoded in full. See projectableNames.
	proj []map[string]struct{}
}

func (p *Path) newStreamer(dec *jsontext.Decoder, yield func(Node, error) bool, yieldValue func(*Value, error) bool) *streamer {
	s := &streamer{dec: dec, segs: p.q.segments, prefix: p.streamPrefix, yield: yield, yieldValue: yieldValue}
	s.rest = walker{segs: s.segs, yield: s.yieldNode}
	s.start = rootLocation
	if yieldValue != nil {
		s.start = nil
	}
	s.proj = make([]map[string]struct{}, s.prefix)
	for i, seg := range s.segs[:s.prefix] {
		if len(seg.selectors) == 1 {
			if f, ok := seg.selectors[0].(*filterSelector); ok {
				s.proj[i] = projectableNames(f, s.segs, i)
			}
		}
	}
	return s
}

// yieldNode passes a result node to the consumer.
func (s *streamer) yieldNode(n Node) bool {
	var ok bool
	if s.yieldValue != nil {
		ok = s.yieldValue(n.Value, nil)
	} else {
		ok = s.yield(n, nil)
	}
	if !ok {
		s.stopped = true
		return false
	}
	return true
}

// yieldErr passes an error to the consumer. Every error is yielded last.
func (s *streamer) yieldErr(err error) {
	if s.yieldValue != nil {
		s.yieldValue(nil, err)
	} else {
		s.yield(Node{}, err)
	}
}

// run evaluates the query on the next value of the decoder. It reports
// whether the evaluation completed; on error the error has been yielded.
func (s *streamer) run() bool {
	if s.dec.PeekKind() == jsontext.KindInvalid {
		if _, err := s.dec.ReadToken(); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			s.err = err
		}
	} else {
		s.value(0, s.start)
	}
	if s.err != nil {
		s.yieldErr(s.err)
		return false
	}
	return !s.stopped
}

func (s *streamer) fail(err error) bool {
	s.err = err
	return false
}

func (s *streamer) skip() bool {
	if err := s.dec.SkipValue(); err != nil {
		return s.fail(err)
	}
	return true
}

// emit passes v, located at loc, through the segments from index i on in
// memory and yields the results as they are found.
func (s *streamer) emit(v *Value, loc *location, i int) bool {
	return s.rest.walk(i, Node{Value: v, loc: loc})
}

// value processes the next value of the decoder, located at loc, as input
// of segment i. It returns false if processing must stop.
func (s *streamer) value(i int, loc *location) bool {
	if i == s.prefix {
		v, err := s.vd.decode(s.dec)
		if err != nil {
			return s.fail(err)
		}
		if i == 0 {
			s.rest.root = v
		}
		return s.emit(v, loc, i)
	}
	sel := s.segs[i].selectors[0]
	switch s.dec.PeekKind() {
	case jsontext.KindBeginObject:
		switch sel.(type) {
		case *nameSelector, wildcardSelector, *filterSelector:
			return s.object(i, sel, loc)
		}
	case jsontext.KindBeginArray:
		switch sel.(type) {
		case *indexSelector, *sliceSelector, wildcardSelector, *filterSelector:
			return s.array(i, sel, loc)
		}
	}
	return s.skip()
}

// child processes a selected child value, located at loc, of the current
// node for selector sel of segment i. Filter candidates are materialized and
// tested; the remaining segments are then evaluated in memory.
func (s *streamer) child(i int, sel selector, loc *location) bool {
	if f, ok := sel.(*filterSelector); ok {
		var v *Value
		var err error
		// Candidates are object members in practice, and only the members the
		// query can still observe need to be decoded; see projectableNames.
		if names := s.proj[i]; names != nil && s.dec.PeekKind() == jsontext.KindBeginObject {
			v, err = s.vd.decodeObject(s.dec, names)
		} else {
			v, err = s.vd.decode(s.dec)
		}
		if err != nil {
			return s.fail(err)
		}
		if !f.expr.test(s.rest.root, v) {
			return true
		}
		return s.emit(v, loc, i+1)
	}
	return s.value(i+1, loc)
}

func (s *streamer) object(i int, sel selector, loc *location) bool {
	if _, err := s.dec.ReadToken(); err != nil {
		return s.fail(err)
	}
	ns, isName := sel.(*nameSelector)
	matched := false
	for s.dec.PeekKind() != jsontext.KindEndObject {
		tok, err := s.dec.ReadToken()
		if err != nil {
			return s.fail(err)
		}
		var ok bool
		if isName {
			// With duplicate names allowed, select the first member like Value.Get.
			if !matched && tok.String() == ns.name {
				matched = true
				ok = s.value(i+1, loc.child(ns.name))
			} else {
				ok = s.skip()
			}
		} else {
			ok = s.child(i, sel, loc.child(tok.String()))
		}
		if !ok {
			return false
		}
	}
	if _, err := s.dec.ReadToken(); err != nil {
		return s.fail(err)
	}
	return true
}

func (s *streamer) array(i int, sel selector, loc *location) bool {
	if _, err := s.dec.ReadToken(); err != nil {
		return s.fail(err)
	}
	for j := 0; s.dec.PeekKind() != jsontext.KindEndArray; j++ {
		selected := true
		switch sel := sel.(type) {
		case *indexSelector:
			selected = int64(j) == sel.index
		case *sliceSelector:
			selected = inSlice(sel, int64(j))
		}
		var ok bool
		if selected {
			ok = s.child(i, sel, loc.elem(j))
		} else {
			ok = s.skip()
		}
		if !ok {
			return false
		}
	}
	if _, err := s.dec.ReadToken(); err != nil {
		return s.fail(err)
	}
	return true
}

// inSlice reports whether index j is selected by a slice with a positive
// step and non-negative bounds.
func inSlice(s *sliceSelector, j int64) bool {
	var start int64
	if s.hasStart {
		start = s.start
	}
	if j < start || s.hasEnd && j >= s.end {
		return false
	}
	return (j-start)%s.step == 0
}

// projectableNames returns the members of a filter candidate at segment i that
// the query can still observe, or nil if the candidate must be decoded in full.
//
// Projecting is sound only when every member such a candidate exposes is
// selected by name: the filter and the segments after it may then read the
// members they name, and cannot reach the ones that are dropped. Descendant,
// wildcard, slice and filter selectors would reach arbitrary members, and a
// bare "@" observes the candidate as a whole, so all of those fall back to a
// full decode.
//
// When the filter is the last segment the candidate itself is a result, so
// nothing may be dropped either.
func projectableNames(f *filterSelector, segs []*segment, i int) map[string]struct{} {
	if i+1 >= len(segs) {
		return nil
	}
	names := make(map[string]struct{}, 2)
	if !collectExprNames(f.expr, names) {
		return nil
	}
	// Only the first segment after the filter selects members of the candidate;
	// the ones after it run on values that are already decoded in full.
	next := segs[i+1]
	if next.descendant {
		return nil
	}
	for _, sel := range next.selectors {
		switch sel := sel.(type) {
		case *nameSelector:
			names[sel.name] = struct{}{}
		case *indexSelector:
			// An index selects nothing from an object, and only object
			// candidates are ever projected.
		default:
			return nil
		}
	}
	return names
}

// collectExprNames adds to names the members of the current node that a filter
// expression can observe. It reports whether the expression observes nothing
// else.
func collectExprNames(e logicalExpr, names map[string]struct{}) bool {
	switch e := e.(type) {
	case orExpr:
		for _, x := range e {
			if !collectExprNames(x, names) {
				return false
			}
		}
		return true
	case andExpr:
		for _, x := range e {
			if !collectExprNames(x, names) {
				return false
			}
		}
		return true
	case notExpr:
		return collectExprNames(e.x, names)
	case existsExpr:
		return collectQueryNames(e.q, names)
	case compareExpr:
		return collectValueNames(e.left, names) && collectValueNames(e.right, names)
	case funcLogicalExpr:
		return collectCallNames(e.call, names)
	case funcExistsExpr:
		return collectCallNames(e.call, names)
	}
	return false
}

func collectValueNames(v valueExpr, names map[string]struct{}) bool {
	switch v := v.(type) {
	case literalExpr:
		return true
	case singularQueryExpr:
		return collectQueryNames(v.q, names)
	case funcValueExpr:
		return collectCallNames(v.call, names)
	}
	return false
}

func collectNodesNames(n nodesExpr, names map[string]struct{}) bool {
	switch n := n.(type) {
	case queryNodesExpr:
		return collectQueryNames(n.q, names)
	case funcNodesExpr:
		return collectCallNames(n.call, names)
	}
	return false
}

func collectCallNames(c *funcCall, names map[string]struct{}) bool {
	for _, a := range c.args {
		switch a.typ {
		case ValueType:
			if !collectValueNames(a.value, names) {
				return false
			}
		case LogicalType:
			if !collectExprNames(a.logical, names) {
				return false
			}
		case NodesType:
			if !collectNodesNames(a.nodes, names) {
				return false
			}
		}
	}
	return true
}

// collectQueryNames adds to names the members of the current node that q
// selects. Only the first segment selects from the current node: whatever it
// selects is decoded in full, so deeper segments need no analysis.
func collectQueryNames(q *query, names map[string]struct{}) bool {
	if !q.relative || len(q.segments) == 0 {
		// An absolute query is not streamable, and a bare "@" observes the
		// candidate itself.
		return false
	}
	first := q.segments[0]
	if first.descendant {
		return false
	}
	for _, sel := range first.selectors {
		switch sel := sel.(type) {
		case *nameSelector:
			names[sel.name] = struct{}{}
		case *indexSelector:
			// An index selects nothing from an object.
		default:
			return false
		}
	}
	return true
}
