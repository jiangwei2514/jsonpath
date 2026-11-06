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
//     materialized on its own to evaluate the filter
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
		s := p.newStreamer(dec, yield)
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
		s := p.newStreamer(dec, yield)
		if s.run() || !s.stopped {
			return
		}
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
}

type streamer struct {
	dec     *jsontext.Decoder
	vd      valueDecoder // reused for every value materialized from dec
	segs    []*segment
	prefix  int
	ctx     evalCtx
	rest    walker // evaluates the segments after the prefix in memory
	yield   func(Node, error) bool
	stopped bool // the consumer stopped the iteration
	err     error
}

func (p *Path) newStreamer(dec *jsontext.Decoder, yield func(Node, error) bool) *streamer {
	s := &streamer{dec: dec, segs: p.q.segments, prefix: p.streamPrefix, yield: yield}
	s.rest = walker{ctx: &s.ctx, segs: s.segs, yield: s.yieldNode}
	return s
}

// yieldNode passes a result node to the consumer.
func (s *streamer) yieldNode(n Node) bool {
	if !s.yield(n, nil) {
		s.stopped = true
		return false
	}
	return true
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
		s.value(0, rootLocation)
	}
	if s.err != nil {
		s.yield(Node{}, s.err)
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
			s.ctx.root = v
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
		v, err := s.vd.decode(s.dec)
		if err != nil {
			return s.fail(err)
		}
		if !f.expr.test(&s.ctx, v) {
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
