package jsonpath

import (
	"encoding/binary"
	"encoding/json/jsontext"
	"errors"
	"math/bits"
	"strings"
	"unicode/utf8"
	"unsafe"
)

// Byte-slice evaluation.
//
// A simple query is evaluated while its input is validated, without a
// jsontext.Decoder or an intermediate token stream. Every input byte is scanned
// once on the usual path: unselected subtrees are only validated, Raw results
// borrow their input text, and only Values and Nodes results are materialized.
// This is the byte-oriented counterpart of streaming evaluation, not a third
// representation of JSON values. Queries outside byteSimpleQuery keep using the
// token stream or the in-memory walker.

// byteSelectorCapability describes how one selector can be evaluated on JSON
// bytes. Every selector implementation has a case in
// byteSelectorCapabilityOf, so adding a selector is an explicit execution-plan
// decision.
type byteSelectorCapability uint8

const (
	byteSelectorUnsupported byteSelectorCapability = iota
	byteSelectorName
	byteSelectorWildcard
	byteSelectorIndex
	byteSelectorSlice
	byteSelectorFilter
)

// byteSelectorCapabilityOf returns how sel can be evaluated on JSON bytes, or
// byteSelectorUnsupported if it cannot.
func byteSelectorCapabilityOf(sel selector) byteSelectorCapability {
	switch sel.(type) {
	case *nameSelector:
		return byteSelectorName
	case wildcardSelector:
		return byteSelectorWildcard
	case *indexSelector:
		return byteSelectorIndex
	case *sliceSelector:
		return byteSelectorSlice
	case *filterSelector:
		return byteSelectorFilter
	default:
		return byteSelectorUnsupported
	}
}

// byteSimpleQuery reports whether q can be evaluated by byteEvaluator. A
// child segment may contain names and indexes (including negatives and
// multiple selectors), wildcards, positive-step slices and filters that do not
// refer to the root. A descendant segment is evaluated directly for name and
// index selectors, the selective case that benefits from walking validated
// bytes; wildcard, slice and filter descendants are slower on bytes than
// materializing the subtree once, so they retain the general streamer.
func byteSimpleQuery(q *query) bool {
	if q.relative || len(q.segments) == 0 {
		return false
	}
	for _, seg := range q.segments {
		for _, sel := range seg.selectors {
			switch capability := byteSelectorCapabilityOf(sel); capability {
			case byteSelectorName, byteSelectorWildcard, byteSelectorFilter:
				if seg.descendant && capability != byteSelectorName {
					return false
				}
			case byteSelectorIndex:
				index := sel.(*indexSelector).index
				if int64(int(index)) != index {
					return false
				}
			case byteSelectorSlice:
				if seg.descendant || sel.(*sliceSelector).step <= 0 {
					return false
				}
			default:
				return false
			}
		}
		// Mixed selections are evaluated by a keyed plan only when every
		// selector is a name or an index.
		if len(seg.selectors) > 1 {
			for _, sel := range seg.selectors {
				switch sel.(type) {
				case *nameSelector, *indexSelector:
				default:
					return false
				}
			}
		}
	}
	return true
}

// maxDepth matches jsontext's maximum nesting depth.
const maxDepth = 10000

// errByteSyntax asks for the canonical error from jsontext. The fast scanner
// only classifies invalid input; on that cold path the general decoder reports
// the precise error and location instead of duplicating its diagnostics.
var errByteSyntax = errors.New("jsonpath: invalid JSON bytes")

// byteEvaluator validates and evaluates a simple query directly on data.
type byteEvaluator struct {
	data  []byte
	at    int
	segs  []*segment
	plans []streamPlan
	// prefix is the number of leading segments the streamer would evaluate on
	// the token stream. Plans below it keep their direct flags, which decide
	// how a kept value is decoded or yielded as raw text.
	prefix int

	vd       valueDecoder
	names    []string // shared spill stack of per-object duplicate-name stages
	locs     locArena
	static   *location // precomputed path of a wholly static query, if any
	tail     int       // first static tail segment, whose location is built on a match
	complete bool      // the terminal operation requires validation after an early stop
	draining bool      // validating after an early stop, without producing results
	stopped  bool
	err      error
	produced int // results yielded before an error or early stop

	yield      func(Node, error) bool
	yieldValue func(*Value, error) bool
	yieldRaw   func(jsontext.Value, error) bool

	// tested is the scratch slice of observed members a simple filter tests,
	// reused across candidates so that testing allocates nothing per one.
	tested []Member
	// compactRaw is set while evaluating the remaining segments of a value
	// that a selector kept and therefore decoded on the way. Raw results from
	// that subtree are yielded as compact encodings, not borrowed input text.
	compactRaw bool
	// inDesc reports that evaluation is inside a descendant segment, whose
	// whole subtree was validated up front (see descendSegment).
	inDesc bool
	// descFrames is the path from the node a descendant segment started at to
	// the node currently being visited. Locations are materialized only when a
	// result below them needs one, like walker.frames.
	descFrames []descFrame
	// checkRange makes skipValue check the range of every number as well as
	// validating the subtree of a descendant segment. rangeErr records the
	// first out-of-range number and validation continues, so that a syntax
	// error later in the input still takes precedence, as it does when the
	// fallback path decodes the subtree.
	checkRange bool
	rangeErr   bool
}

// run evaluates one document. If a terminal operation stops at a result but
// still requires complete validation, result switches to draining at that exact
// position and the current parser stack continues. No input is scanned twice.
func (e *byteEvaluator) run(complete bool) error {
	e.complete = complete
	start := e.startLocation()
	e.eval(0, start, 0)
	if e.err == nil && (!e.stopped || e.draining) {
		e.at = rawSpace(e.data, e.at)
		if e.at != len(e.data) {
			e.err = errByteSyntax
		}
	}
	return e.err
}

func (e *byteEvaluator) startLocation() *location {
	if e.yield == nil || e.static != nil {
		return nil
	}
	return rootLocation
}

func (e *byteEvaluator) fail(err error) bool {
	e.err = err
	return false
}

// eval applies segment i to the value at e.at. loc is its location, or nil
// when paths are not tracked. depth is the number of open containers.
func (e *byteEvaluator) eval(i int, loc *location, depth int) bool {
	e.at = rawSpace(e.data, e.at)
	if e.at >= len(e.data) {
		return e.fail(errByteSyntax)
	}
	if e.draining {
		// A complete terminal operation that stopped at a result only needs
		// to validate the remaining input.
		return e.skipValue(depth)
	}
	if i == len(e.segs) {
		return e.result(loc, depth)
	}
	if e.segs[i].descendant {
		return e.descendSegment(i, loc, depth)
	}
	p := &e.plans[i]
	switch p.mode {
	case streamWildcard:
		switch e.data[e.at] {
		case '{':
			return e.objectWildcard(i, loc, depth)
		case '[':
			return e.arrayWildcard(i, loc, depth)
		default:
			return e.skipValue(depth)
		}
	case streamNames:
		switch e.data[e.at] {
		case '{':
			if len(p.names.keys) == 0 {
				return e.skipValue(depth)
			}
			if len(p.names.keys) == 1 {
				return e.objectName(i, p.names.keys[0], loc, depth)
			}
			return e.objectNames(i, p, loc, depth)
		case '[':
			if len(p.indexes.keys) == 0 {
				return e.skipValue(depth)
			}
			if len(p.indexes.keys) == 1 {
				return e.arrayIndex(i, p.indexes.keys[0], loc, depth)
			}
			return e.arrayIndexes(i, p, loc, depth)
		default:
			return e.skipValue(depth)
		}
	case streamFilter:
		switch e.data[e.at] {
		case '{':
			return e.filterObject(i, p, loc, depth)
		case '[':
			return e.filterArray(i, p, loc, depth)
		default:
			return e.skipValue(depth)
		}
	case streamSlice:
		if e.data[e.at] != '[' {
			return e.skipValue(depth)
		}
		return e.arraySlice(i, p, loc, depth)
	}
	panic("jsonpath: invalid byte plan")
}

// evalAt evaluates segment i on the already validated value at start, then
// restores e.at to the position it had on entry. It is used when a selected
// child was buffered in selector order or in a slice window.
func (e *byteEvaluator) evalAt(start, i int, loc *location, depth int, parent int) bool {
	e.at = start
	ok := e.eval(i, loc, depth)
	e.at = parent
	return ok
}

// evalKept is evalAt for a value selected through a kept window or in
// selector order. When the value has further segments to evaluate, the stream
// path decodes it, so Raw results below it are compact encodings.
func (e *byteEvaluator) evalKept(start, i int, loc *location, depth int, parent int) bool {
	old := e.compactRaw
	if i < len(e.segs) {
		e.compactRaw = true
	}
	ok := e.evalAt(start, i, loc, depth, parent)
	e.compactRaw = old
	return ok
}

// result validates and returns the value at e.at. Raw results are borrowed;
// the other outputs are decoded in the same pass that validates the value.
func (e *byteEvaluator) result(loc *location, depth int) bool {
	start := e.at
	if e.draining || (e.yieldRaw != nil && !e.compactRaw) {
		if !e.skipValue(depth) {
			return false
		}
		if e.draining {
			return true
		}
		return e.yieldText(e.data[start:e.at:e.at])
	}
	v, ok := e.decodeValue(depth)
	if !ok {
		if e.err != errByteSyntax {
			// ReadValue used to validate the whole selected value before its
			// numbers were converted. Revalidate it on this cold path so that a
			// later syntax error in the same value keeps that error precedence.
			semantic := e.err
			e.at, e.err = start, nil
			if e.skipValue(depth) {
				// The value must also end at a valid JSON delimiter, as it
				// does for the decoder's ReadValue.
				e.at = rawSpace(e.data, e.at)
				if e.at < len(e.data) {
					switch e.data[e.at] {
					case ',', '}', ']':
						e.err = semantic
					default:
						e.err = errByteSyntax
					}
				} else {
					e.err = semantic
				}
			}
		}
		return false
	}
	if e.static != nil {
		loc = e.static
	} else {
		for k := e.tail; k < len(e.segs); k++ {
			step, _ := staticStep(e.segs[k])
			if step.index == locNameIndex {
				loc = loc.child(&e.locs, step.text)
			} else {
				loc = loc.elem(&e.locs, step.index)
			}
		}
	}
	switch {
	case e.yieldRaw != nil:
		e.produced++
		if !e.yieldRaw(v.AppendJSON(nil), nil) {
			return e.stop()
		}
	case e.yieldValue != nil:
		e.produced++
		if !e.yieldValue(v, nil) {
			return e.stop()
		}
	default:
		e.produced++
		if !e.yield(Node{Value: v, loc: loc}, nil) {
			return e.stop()
		}
	}
	return true
}

// stop handles a consumer that stopped at a result. Complete terminal
// operations continue from the current parser stack with results disabled;
// All can stop immediately because its unread input need not be validated.
func (e *byteEvaluator) stop() bool {
	e.stopped = true
	if e.complete {
		e.draining = true
		return true
	}
	return false
}

func (e *byteEvaluator) yieldText(raw []byte) bool {
	e.produced++
	if !e.yieldRaw(raw, nil) {
		return e.stop()
	}
	return true
}

// yieldResult yields an already decoded result directly, as result does after
// decoding a value.
func (e *byteEvaluator) yieldResult(v *Value, loc *location) bool {
	e.produced++
	var ok bool
	switch {
	case e.yieldValue != nil:
		ok = e.yieldValue(v, nil)
	default:
		ok = e.yield(Node{Value: v, loc: loc}, nil)
	}
	if !ok {
		return e.stop()
	}
	return true
}

// locChild returns the location of the child selected from loc, or loc itself
// when no location is being built. It only creates a location before the
// static tail, which result appends once.
func (e *byteEvaluator) locChild(loc *location, i int, name string, elem int) *location {
	if loc == nil || e.draining || i >= e.tail {
		return loc
	}
	if name == "" && elem >= 0 {
		return loc.elem(&e.locs, elem)
	}
	return loc.child(&e.locs, name)
}

// objectWildcard evaluates a wildcard segment on the object at e.at.
func (e *byteEvaluator) objectWildcard(i int, loc *location, depth int) bool {
	if depth >= maxDepth {
		return e.fail(errByteSyntax)
	}
	e.at++ // '{'
	first := true
	var stage stage[string]
	var seen map[string]struct{}
	var bloom uint64
	for {
		e.at = rawSpace(e.data, e.at)
		if e.at < len(e.data) && e.data[e.at] == '}' {
			if !first {
				return e.fail(errByteSyntax)
			}
			e.at++
			e.popNames(&stage)
			return true
		}
		first = false
		key, ok := e.readName()
		if !ok {
			return false
		}
		if duplicateStrings(stage.entries(e.names), key, &seen, &bloom) {
			return e.fail(errByteSyntax)
		}
		stage.add(&e.names, key)
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) || e.data[e.at] != ':' {
			return e.fail(errByteSyntax)
		}
		e.at++
		e.at = rawSpace(e.data, e.at)

		cl := loc
		if loc != nil && !e.draining && i < e.tail {
			cl = loc.child(&e.locs, strings.Clone(key))
		}
		if !e.eval(i+1, cl, depth+1) {
			return false
		}

		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			return e.fail(errByteSyntax)
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case '}':
			e.at++
			e.popNames(&stage)
			return true
		default:
			return e.fail(errByteSyntax)
		}
	}
}

// objectName evaluates a single name selector on the object at e.at.
func (e *byteEvaluator) objectName(i int, name string, loc *location, depth int) bool {
	if depth >= maxDepth {
		return e.fail(errByteSyntax)
	}
	e.at++ // '{'
	first := true
	var stage stage[string]
	var seen map[string]struct{}
	var bloom uint64
	for {
		e.at = rawSpace(e.data, e.at)
		if e.at < len(e.data) && e.data[e.at] == '}' {
			if !first {
				return e.fail(errByteSyntax)
			}
			e.at++
			e.popNames(&stage)
			return true
		}
		first = false
		key, ok := e.readName()
		if !ok {
			return false
		}
		if duplicateStrings(stage.entries(e.names), key, &seen, &bloom) {
			return e.fail(errByteSyntax)
		}
		stage.add(&e.names, key)
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) || e.data[e.at] != ':' {
			return e.fail(errByteSyntax)
		}
		e.at++
		e.at = rawSpace(e.data, e.at)

		if key == name {
			cl := e.locChild(loc, i, name, -1)
			if !e.eval(i+1, cl, depth+1) {
				return false
			}
		} else if !e.skipValue(depth + 1) {
			return false
		}

		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			return e.fail(errByteSyntax)
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case '}':
			e.at++
			e.popNames(&stage)
			return true
		default:
			return e.fail(errByteSyntax)
		}
	}
}

// valueSpan is the range in e.data of a validated value.
type valueSpan struct {
	start, end int
}

// selectorSpan is the state of one selector of a keyed segment while a
// container is scanned.
type selectorSpan struct {
	span    valueSpan
	matched bool
}

// keyedState is the state of one selector of a keyed segment while its
// container is streamed in document order. matched reports that the selector
// resolved to span; its result waits for its turn in selector order.
type keyedState struct {
	span    valueSpan
	matched bool
	tail    bool // span is the descendant selected by a direct tail
	index   int  // element index of span in an array
}

// emitStored yields a kept value at span as input of segment j. When the value
// is the last result of a Raw query and the streamer would yield its text
// without decoding, the input text is borrowed; otherwise the remaining
// segments are evaluated on the value, with Raw results encoded compactly as
// the streamer does for a decoded value.
func (e *byteEvaluator) emitStored(j int, span valueSpan, loc *location, depth int) bool {
	if e.yieldRaw != nil && j == len(e.segs) && !e.compactRaw {
		e.produced++
		if !e.yieldRaw(e.data[span.start:span.end:span.end], nil) {
			return e.stop()
		}
		return true
	}
	parent := e.at
	return e.evalKept(span.start, j, loc, depth, parent)
}

// emitDecoded yields a value the streamer decoded before resuming at segment
// seg, so Raw results from it are encoded compactly.
func (e *byteEvaluator) emitDecoded(span valueSpan, seg int, loc *location, depth int) bool {
	old := e.compactRaw
	e.compactRaw = true
	parent := e.at
	ok := e.evalAt(span.start, seg, loc, depth, parent)
	e.compactRaw = old
	return ok
}

// rangeAt checks the numbers of the validated value starting at i and returns
// the index right after it, reporting whether all numbers fit in a float64.
// Unlike skipping or decoding, it does not revalidate syntax.
func (e *byteEvaluator) rangeAt(i, end int) (int, bool) {
	b := e.data
	switch b[i] {
	case '"':
		s, _ := rawStringEnd(b, i)
		return s, true
	case 'n', 't', 'f':
		return rawValueEnd(b, i), true
	case '[':
		i = rawSpace(b, i+1)
		if b[i] == ']' {
			return i + 1, true
		}
		for {
			next, ok := e.rangeAt(i, end)
			if !ok {
				return 0, false
			}
			i = rawSpace(b, next)
			if b[i] == ',' {
				i = rawSpace(b, i+1)
				continue
			}
			return i + 1, true
		}
	case '{':
		i = rawSpace(b, i+1)
		if b[i] == '}' {
			return i + 1, true
		}
		for {
			nameEnd, _ := rawStringEnd(b, i)
			i = rawSpace(b, rawSpace(b, nameEnd)+1)
			next, ok := e.rangeAt(i, end)
			if !ok {
				return 0, false
			}
			i = rawSpace(b, next)
			if b[i] == ',' {
				i = rawSpace(b, i+1)
				continue
			}
			return i + 1, true
		}
	default:
		// An integer of at most 15 digits denotes an exact finite float64, so
		// it can be accepted without parsing it again.
		j := i
		if b[j] == '-' {
			j++
		}
		digits := j
		for j < end && b[j] >= '0' && b[j] <= '9' {
			j++
		}
		if j-digits <= 15 {
			if j >= end {
				return j, true
			}
			switch b[j] {
			case ' ', '\t', '\r', '\n', ',', '}', ']':
				return j, true
			}
		}
		j = i
		for j < end {
			switch c := b[j]; {
			case '0' <= c && c <= '9', c == '-', c == '+', c == '.', c == 'e', c == 'E':
				j++
			default:
				goto numberDone
			}
		}
	numberDone:
		if _, ok := numberValue(unsafe.String(&b[i], j-i)); !ok {
			e.err = ErrNumberOutOfRange
			return 0, false
		}
		return j, true
	}
}

// validateSpanRange checks the number ranges of the validated value at span,
// as decoding it would.
func (e *byteEvaluator) validateSpanRange(span valueSpan, depth int) bool {
	if e.inDesc {
		return true
	}
	switch e.data[span.start] {
	case '"', 'n', 't', 'f':
		return true
	}
	_, ok := e.rangeAt(span.start, span.end)
	return ok
}

// directTail reports whether the streamer would decode a kept value at segment
// j through its direct singular tail (see streamer.keptIndex).
func (e *byteEvaluator) directTail(j int) bool {
	return j < e.prefix && j < len(e.plans) && e.plans[j].direct
}

// locateDirectTail returns the span of the descendant selected by the direct
// singular tail starting at segment j within span, or reports that the tail
// selects nothing.
func (e *byteEvaluator) locateDirectTail(j int, span valueSpan) (valueSpan, bool) {
	raw := e.data[span.start:span.end]
	at := 0
	for k := j; k < e.prefix; k++ {
		p := &e.plans[k]
		if p.names.keys != nil {
			if raw[at] != '{' {
				return valueSpan{}, false
			}
			next, ok := e.vd.findMember(raw, at, p.names.keys[0])
			if !ok {
				return valueSpan{}, false
			}
			at = next
		} else {
			if raw[at] != '[' || len(p.indexes.keys) == 0 {
				return valueSpan{}, false
			}
			next, ok := findElem(raw, at, p.indexes.keys[0])
			if !ok {
				return valueSpan{}, false
			}
			at = next
		}
	}
	end := rawValueEnd(raw, at)
	return valueSpan{span.start + at, span.start + end}, true
}

// advanceLoc advances loc through the direct singular step of segment k when
// the walker builds that step itself (k < e.tail).
func (e *byteEvaluator) advanceLoc(loc *location, k int, p *streamPlan) *location {
	if loc == nil || e.draining || k >= e.tail {
		return loc
	}
	if p.names.keys != nil {
		return loc.child(&e.locs, p.names.keys[0])
	}
	if len(p.indexes.keys) > 0 {
		return loc.elem(&e.locs, int(p.indexes.keys[0]))
	}
	return loc
}

// prepareKept decodes (conceptually) a kept child value at span as input of
// segment j, mirroring the streamer: a Raw result at the end is kept as text,
// a direct singular tail selects and decodes only its descendant, and anything
// else decodes the whole value. It returns the span to evaluate and whether it
// is the descendant of a direct tail (in which case a zero span means the tail
// selected nothing).
func (e *byteEvaluator) prepareKept(j int, span valueSpan, depth int) (valueSpan, bool, bool) {
	if e.inDesc {
		return span, false, true
	}
	if e.yieldRaw != nil && j == len(e.segs) {
		return span, false, true
	}
	if e.directTail(j) {
		ts, found := e.locateDirectTail(j, span)
		if !found {
			return valueSpan{}, true, true
		}
		if !e.validateSpanRange(ts, depth) {
			return valueSpan{}, false, false
		}
		return ts, true, true
	}
	if !e.validateSpanRange(span, depth) {
		return valueSpan{}, false, false
	}
	return span, false, true
}

// emitKeyed emits the prepared span of a kept child whose remaining segments
// start at j, located at cl. depth is the depth of the child value.
func (e *byteEvaluator) emitKeyed(j int, st *keyedState, cl *location, depth int) bool {
	if st.tail {
		if st.span.end == 0 {
			return true
		}
		tl := cl
		for k := j; k < e.prefix; k++ {
			tl = e.advanceLoc(tl, k, &e.plans[k])
		}
		return e.emitDecoded(st.span, e.prefix, tl, depth+(e.prefix-j))
	}
	if st.span.end == 0 {
		return true
	}
	return e.emitStored(j, st.span, cl, depth)
}

// objectNames evaluates a keyed segment with several name selectors on the
// object at e.at, mirroring the streamer's keyed traversal: a member whose
// selector is the next pending one is streamed directly, the others are kept
// until their turn in selector order comes.
func (e *byteEvaluator) objectNames(i int, p *streamPlan, loc *location, depth int) bool {
	if depth >= maxDepth {
		return e.fail(errByteSyntax)
	}
	n := len(p.names.keys)
	var small [8]keyedState
	var states []keyedState
	if n <= len(small) {
		states = small[:n]
	} else {
		states = make([]keyedState, n)
	}
	e.at++ // '{'
	first := true
	pending := 0
	j := i + 1
	var stage stage[string]
	var seen map[string]struct{}
	var bloom uint64
	for {
		e.at = rawSpace(e.data, e.at)
		if e.at < len(e.data) && e.data[e.at] == '}' {
			if !first {
				return e.fail(errByteSyntax)
			}
			e.at++
			e.popNames(&stage)
			break
		}
		first = false
		key, ok := e.readName()
		if !ok {
			return false
		}
		if duplicateStrings(stage.entries(e.names), key, &seen, &bloom) {
			return e.fail(errByteSyntax)
		}
		stage.add(&e.names, key)
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) || e.data[e.at] != ':' {
			return e.fail(errByteSyntax)
		}
		e.at++
		e.at = rawSpace(e.data, e.at)

		if e.draining {
			if !e.skipValue(depth + 1) {
				return false
			}
		} else {
			firstSel, count := -1, 0
			if idx := p.names.index; idx != nil {
				for h := idx.heads[key]; h != 0; h = idx.links[h-1] {
					k := h - 1
					if k >= pending && !states[k].matched {
						if firstSel < 0 {
							firstSel = k
						}
						count++
					}
				}
			} else {
				for k := pending; k < n; k++ {
					if !states[k].matched && p.names.keys[k] == key {
						if firstSel < 0 {
							firstSel = k
						}
						count++
					}
				}
			}
			switch {
			case count == 0:
				if !e.skipValue(depth + 1) {
					return false
				}
			case count == 1 && firstSel == pending:
				cl := e.locChild(loc, i, p.names.keys[firstSel], -1)
				if !e.eval(j, cl, depth+1) {
					return false
				}
				pending++
				for pending < n && states[pending].matched && !e.draining {
					k := pending
					pending++
					st := &states[k]
					cl := e.locChild(loc, i, p.names.keys[k], -1)
					if !e.emitKeyed(j, st, cl, depth+1) {
						return false
					}
					st.matched = false
				}
			default:
				start := e.at
				if !e.skipValue(depth + 1) {
					return false
				}
				span := valueSpan{start, e.at}
				evalSpan, tail, ok := e.prepareKept(j, span, depth+1)
				if !ok {
					return false
				}
				if idx := p.names.index; idx != nil {
					for h := idx.heads[key]; h != 0; h = idx.links[h-1] {
						k := h - 1
						if k >= pending && !states[k].matched {
							states[k] = keyedState{span: evalSpan, matched: true, tail: tail}
						}
					}
				} else {
					for k := pending; k < n; k++ {
						if !states[k].matched && p.names.keys[k] == key {
							states[k] = keyedState{span: evalSpan, matched: true, tail: tail}
						}
					}
				}
				for pending < n && states[pending].matched && !e.draining {
					k := pending
					pending++
					st := &states[k]
					cl := e.locChild(loc, i, p.names.keys[k], -1)
					if !e.emitKeyed(j, st, cl, depth+1) {
						return false
					}
					st.matched = false
				}
			}
		}

		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			return e.fail(errByteSyntax)
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case '}':
			e.at++
			e.popNames(&stage)
			goto objectDone
		default:
			return e.fail(errByteSyntax)
		}
	}
objectDone:
	if e.draining {
		return true
	}
	for k := pending; k < n; k++ {
		if !states[k].matched {
			continue
		}
		cl := e.locChild(loc, i, p.names.keys[k], -1)
		if !e.emitKeyed(j, &states[k], cl, depth+1) {
			return false
		}
		if e.draining {
			return true
		}
	}
	return true
}

// arrayWildcard evaluates a wildcard segment on the array at e.at.
func (e *byteEvaluator) arrayWildcard(i int, loc *location, depth int) bool {
	if depth >= maxDepth {
		return e.fail(errByteSyntax)
	}
	e.at++ // '['
	e.at = rawSpace(e.data, e.at)
	if e.at < len(e.data) && e.data[e.at] == ']' {
		e.at++
		return true
	}
	for j := int64(0); ; j++ {
		e.at = rawSpace(e.data, e.at)
		cl := e.locChild(loc, i, "", int(j))
		if !e.eval(i+1, cl, depth+1) {
			return false
		}
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			return e.fail(errByteSyntax)
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case ']':
			e.at++
			return true
		default:
			return e.fail(errByteSyntax)
		}
	}
}

// arrayIndex evaluates a single index selector, which may be negative, on the
// array at e.at.
func (e *byteEvaluator) arrayIndex(i int, idx int64, loc *location, depth int) bool {
	if depth >= maxDepth {
		return e.fail(errByteSyntax)
	}
	if idx >= 0 {
		e.at++ // '['
		e.at = rawSpace(e.data, e.at)
		if e.at < len(e.data) && e.data[e.at] == ']' {
			e.at++
			return true
		}
		for j := int64(0); ; j++ {
			e.at = rawSpace(e.data, e.at)
			if j == idx {
				cl := e.locChild(loc, i, "", int(j))
				if !e.eval(i+1, cl, depth+1) {
					return false
				}
			} else if !e.skipValue(depth + 1) {
				return false
			}
			e.at = rawSpace(e.data, e.at)
			if e.at >= len(e.data) {
				return e.fail(errByteSyntax)
			}
			switch e.data[e.at] {
			case ',':
				e.at++
			case ']':
				e.at++
				return true
			default:
				return e.fail(errByteSyntax)
			}
		}
	}
	// A negative index needs the length of the array. Validate every element
	// and keep a window of the trailing element spans; only the selected one
	// is evaluated once the length is known.
	hold := -idx
	e.at++ // '['
	e.at = rawSpace(e.data, e.at)
	if e.at < len(e.data) && e.data[e.at] == ']' {
		e.at++
		return true
	}
	var ring []valueSpan
	length := int64(0)
	for {
		e.at = rawSpace(e.data, e.at)
		start := e.at
		if !e.skipValue(depth + 1) {
			return false
		}
		end := e.at
		span := valueSpan{start, end}
		if int64(len(ring)) < hold {
			ring = append(ring, span)
		} else {
			ring[length%hold] = span
		}
		length++
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			return e.fail(errByteSyntax)
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case ']':
			e.at++
			goto arrayIndexDone
		default:
			return e.fail(errByteSyntax)
		}
	}
arrayIndexDone:
	if at := length + idx; at >= 0 {
		var span valueSpan
		if int64(len(ring)) < hold {
			span = ring[at]
		} else {
			span = ring[at%hold]
		}
		evalSpan, tail, ok := e.prepareKept(i+1, span, depth+1)
		if !ok {
			return false
		}
		cl := e.locChild(loc, i, "", int(at))
		st := keyedState{span: evalSpan, tail: tail}
		if !e.emitKeyed(i+1, &st, cl, depth+1) {
			return false
		}
	}
	return true
}

// arrayIndexes evaluates a keyed segment with several index selectors on the
// array at e.at, mirroring the streamer's keyed traversal: positive matches are
// streamed or kept in document order, and negative indexes are resolved
// against the length from a trailing window of spans.
func (e *byteEvaluator) arrayIndexes(i int, p *streamPlan, loc *location, depth int) bool {
	if depth >= maxDepth {
		return e.fail(errByteSyntax)
	}
	n := len(p.indexes.keys)
	var small [8]keyedState
	var states []keyedState
	if n <= len(small) {
		states = small[:n]
	} else {
		states = make([]keyedState, n)
	}
	hold := p.hold
	jnext := i + 1
	e.at++ // '['
	e.at = rawSpace(e.data, e.at)
	if e.at < len(e.data) && e.data[e.at] == ']' {
		e.at++
		return true
	}
	var ring []valueSpan
	length := int64(0)
	pending := 0
	emitPending := func() bool {
		for pending < n && states[pending].matched && !e.draining {
			k := pending
			pending++
			st := &states[k]
			cl := e.locChild(loc, i, "", st.index)
			if !e.emitKeyed(jnext, st, cl, depth+1) {
				return false
			}
			st.matched = false
		}
		return true
	}
	for {
		e.at = rawSpace(e.data, e.at)
		if e.draining {
			if !e.skipValue(depth + 1) {
				return false
			}
		} else {
			firstSel, count := -1, 0
			if hold == 0 {
				if idx := p.indexes.index; idx != nil {
					for h := idx.heads[length]; h != 0; h = idx.links[h-1] {
						k := h - 1
						if k >= pending && !states[k].matched && p.indexes.keys[k] == length {
							if firstSel < 0 {
								firstSel = k
							}
							count++
						}
					}
				} else {
					for k := pending; k < n; k++ {
						if !states[k].matched && p.indexes.keys[k] == length {
							if firstSel < 0 {
								firstSel = k
							}
							count++
						}
					}
				}
				if count == 1 && firstSel == pending {
					cl := e.locChild(loc, i, "", int(length))
					if !e.eval(jnext, cl, depth+1) {
						return false
					}
					pending++
					if !emitPending() {
						return false
					}
					goto arrayElementDone
				}
				if count == 0 {
					if !e.skipValue(depth + 1) {
						return false
					}
					goto arrayElementDone
				}
			}
			{
				start := e.at
				if !e.skipValue(depth + 1) {
					return false
				}
				span := valueSpan{start, e.at}
				if hold > 0 {
					if int64(len(ring)) < hold {
						ring = append(ring, span)
					} else {
						ring[length%hold] = span
					}
					if idx := p.indexes.index; idx != nil {
						for h := idx.heads[length]; h != 0; h = idx.links[h-1] {
							k := h - 1
							if k >= pending && !states[k].matched && p.indexes.keys[k] == length {
								if firstSel < 0 {
									firstSel = k
								}
								count++
							}
						}
					} else {
						for k := pending; k < n; k++ {
							if !states[k].matched && p.indexes.keys[k] == length {
								if firstSel < 0 {
									firstSel = k
								}
								count++
							}
						}
					}
					if count == 0 {
						goto arrayElementDone
					}
				}
				evalSpan, tail, ok := e.prepareKept(jnext, span, depth+1)
				if !ok {
					return false
				}
				if idx := p.indexes.index; idx != nil {
					for h := idx.heads[length]; h != 0; h = idx.links[h-1] {
						k := h - 1
						if k >= pending && !states[k].matched && p.indexes.keys[k] == length {
							states[k] = keyedState{span: evalSpan, matched: true, tail: tail, index: int(length)}
						}
					}
				} else {
					for k := pending; k < n; k++ {
						if !states[k].matched && p.indexes.keys[k] == length {
							states[k] = keyedState{span: evalSpan, matched: true, tail: tail, index: int(length)}
						}
					}
				}
				if !emitPending() {
					return false
				}
			}
		}
	arrayElementDone:
		length++
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			return e.fail(errByteSyntax)
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case ']':
			e.at++
			goto arrayIndexesDone
		default:
			return e.fail(errByteSyntax)
		}
	}
arrayIndexesDone:
	if e.draining {
		return true
	}
	if hold > 0 {
		for k := pending; k < n; k++ {
			if states[k].matched {
				continue
			}
			idx := p.indexes.keys[k]
			if idx >= 0 {
				continue
			}
			at := length + idx
			if at < 0 {
				continue
			}
			var span valueSpan
			if int64(len(ring)) < hold {
				span = ring[at]
			} else {
				span = ring[at%hold]
			}
			evalSpan, tail, ok := e.prepareKept(jnext, span, depth+1)
			if !ok {
				return false
			}
			if ki := p.indexes.index; ki != nil {
				for h := ki.heads[idx]; h != 0; h = ki.links[h-1] {
					t := h - 1
					if t >= pending && !states[t].matched && p.indexes.keys[t] == idx {
						states[t] = keyedState{span: evalSpan, matched: true, tail: tail, index: int(at)}
					}
				}
			} else {
				for t := pending; t < n; t++ {
					if !states[t].matched && p.indexes.keys[t] == idx {
						states[t] = keyedState{span: evalSpan, matched: true, tail: tail, index: int(at)}
					}
				}
			}
		}
	}
	for k := pending; k < n; k++ {
		if !states[k].matched {
			continue
		}
		st := &states[k]
		cl := e.locChild(loc, i, "", st.index)
		if !e.emitKeyed(jnext, st, cl, depth+1) {
			return false
		}
		if e.draining {
			return true
		}
	}
	return true
}

// arraySlice evaluates a positive-step slice selector on the array at e.at.
func (e *byteEvaluator) arraySlice(i int, p *streamPlan, loc *location, depth int) bool {
	if depth >= maxDepth {
		return e.fail(errByteSyntax)
	}
	if p.hold == 0 && !p.resolveAtEnd {
		return e.arraySliceDirect(i, p, loc, depth)
	}
	if p.resolveAtEnd {
		return e.arraySliceStart(i, p, loc, depth)
	}
	return e.arraySliceEnd(i, p, loc, depth)
}

// arraySliceDirect evaluates a slice with non-negative bounds while scanning.
func (e *byteEvaluator) arraySliceDirect(i int, p *streamPlan, loc *location, depth int) bool {
	e.at++ // '['
	e.at = rawSpace(e.data, e.at)
	if e.at < len(e.data) && e.data[e.at] == ']' {
		e.at++
		return true
	}
	for j := int64(0); ; j++ {
		e.at = rawSpace(e.data, e.at)
		if !e.draining && inSlice(p.slice, j) {
			cl := e.locChild(loc, i, "", int(j))
			if !e.eval(i+1, cl, depth+1) {
				return false
			}
		} else if !e.skipValue(depth + 1) {
			return false
		}
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			return e.fail(errByteSyntax)
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case ']':
			e.at++
			return true
		default:
			return e.fail(errByteSyntax)
		}
	}
}

// arraySliceStart evaluates a slice with a negative start, whose selected
// elements are among the trailing window kept as spans.
func (e *byteEvaluator) arraySliceStart(i int, p *streamPlan, loc *location, depth int) bool {
	hold := p.hold
	e.at++ // '['
	e.at = rawSpace(e.data, e.at)
	if e.at < len(e.data) && e.data[e.at] == ']' {
		e.at++
		return true
	}
	var ring []valueSpan
	length := int64(0)
	for {
		e.at = rawSpace(e.data, e.at)
		start := e.at
		if !e.skipValue(depth + 1) {
			return false
		}
		end := e.at
		span := valueSpan{start, end}
		if int64(len(ring)) < hold {
			ring = append(ring, span)
		} else {
			ring[length%hold] = span
		}
		length++
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			return e.fail(errByteSyntax)
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case ']':
			e.at++
			goto sliceStartDone
		default:
			return e.fail(errByteSyntax)
		}
	}
sliceStartDone:
	lower, upper := p.slice.bounds(length)
	for k := lower; k < upper; k += p.slice.step {
		if e.draining {
			return true
		}
		var span valueSpan
		if int64(len(ring)) < hold {
			span = ring[k]
		} else {
			span = ring[k%hold]
		}
		evalSpan, tail, ok := e.prepareKept(i+1, span, depth+1)
		if !ok {
			return false
		}
		cl := loc
		if loc != nil && i < e.tail {
			cl = loc.elem(&e.locs, int(k))
		}
		st := keyedState{span: evalSpan, tail: tail}
		if !e.emitKeyed(i+1, &st, cl, depth+1) {
			return false
		}
	}
	return true
}

// arraySliceEnd evaluates a slice with a non-negative start and negative end.
// An element is selected once the window has seen the elements that follow it,
// so it is evaluated before the next element is read.
func (e *byteEvaluator) arraySliceEnd(i int, p *streamPlan, loc *location, depth int) bool {
	hold := p.hold
	e.at++ // '['
	e.at = rawSpace(e.data, e.at)
	if e.at < len(e.data) && e.data[e.at] == ']' {
		e.at++
		return true
	}
	jnext := i + 1
	finalRaw := e.yieldRaw != nil && jnext == len(e.segs)
	tail := e.directTail(jnext)
	var ring []valueSpan
	length := int64(0)
	for {
		e.at = rawSpace(e.data, e.at)
		// Once hold elements follow an element, it is known to be before
		// the negative end and can be evaluated in array order.
		if int64(len(ring)) == hold {
			oldIdx := length - hold
			if !e.draining && inSliceFrom(p.slice, oldIdx) {
				old := ring[oldIdx%hold]
				cl := e.locChild(loc, i, "", int(oldIdx))
				st := keyedState{span: old, tail: tail}
				if !e.emitKeyed(jnext, &st, cl, depth+1) {
					return false
				}
			}
		}
		start := e.at
		if !e.skipValue(depth + 1) {
			return false
		}
		end := e.at
		span := valueSpan{start, end}
		if !e.draining && !finalRaw && inSliceFrom(p.slice, length) {
			evalSpan, _, ok := e.prepareKept(jnext, span, depth+1)
			if !ok {
				return false
			}
			span = evalSpan
		}
		if int64(len(ring)) < hold {
			ring = append(ring, span)
		} else {
			ring[length%hold] = span
		}
		length++
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			return e.fail(errByteSyntax)
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case ']':
			e.at++
			return true
		default:
			return e.fail(errByteSyntax)
		}
	}
}

// simpleTail reports whether the segment after filter i is a single name that
// the streamer reads directly on the kept object, testing only the observed
// members and that name (see streamer.simpleTail).
func (e *byteEvaluator) simpleTail(i int, p *streamPlan) bool {
	j := i + 1
	return p.simple != nil && p.proj != nil && j < e.prefix &&
		j < len(e.plans) && e.plans[j].direct && e.plans[j].names.keys != nil
}

// filterProjected scans the object text raw and decodes the observed members
// needed by a simple predicate. The other members named in proj (or every
// member when proj is nil) are only range-checked, since that is the only error
// decoding them would report.
func (e *byteEvaluator) filterProjected(raw []byte, base int, proj map[string]struct{}, observed observedNames, ms []Member) ([]Member, error) {
	ms = ms[:0]
	for i := rawSpace(raw, 1); raw[i] != '}'; i = rawNext(raw, i) {
		end, esc := rawStringEnd(raw, i)
		name := e.vd.unquote(raw[i:end], esc)
		i = rawSpace(raw, rawSpace(raw, end)+1)
		if proj != nil {
			if _, keep := proj[string(name)]; !keep {
				i = rawValueEnd(raw, i)
				continue
			}
		}
		if !observed.has(name) {
			if e.inDesc || raw[i] == '"' || raw[i] == 'n' || raw[i] == 't' || raw[i] == 'f' {
				i = rawValueEnd(raw, i)
				continue
			}
			next, ok := e.rangeAt(base+i, base+len(raw))
			if !ok {
				return nil, e.err
			}
			i = next - base
			continue
		}
		key := e.vd.filterName(name, observed)
		v, next, err := e.vd.rawValue(raw, i)
		if err != nil {
			return nil, err
		}
		ms = append(ms, Member{Name: key, Value: v})
		i = next
	}
	return ms, nil
}

// filterSimpleFields is filterProjected for a simple predicate that decodes
// only the observed members and the out member of a direct tail, the latter
// only range-checked when the predicate does not observe it. It reports
// whether the out member is present.
func (e *byteEvaluator) filterSimpleFields(raw []byte, base int, observed observedNames, outName string, ms []Member) ([]Member, bool, error) {
	ms = ms[:0]
	outPresent := false
	for i := rawSpace(raw, 1); raw[i] != '}'; i = rawNext(raw, i) {
		end, esc := rawStringEnd(raw, i)
		name := e.vd.unquote(raw[i:end], esc)
		i = rawSpace(raw, rawSpace(raw, end)+1)
		test := observed.has(name)
		keep := string(name) == outName
		if !test && !keep {
			i = rawValueEnd(raw, i)
			continue
		}
		if keep {
			outPresent = true
		}
		if !test {
			if e.inDesc || raw[i] == '"' || raw[i] == 'n' || raw[i] == 't' || raw[i] == 'f' {
				i = rawValueEnd(raw, i)
				continue
			}
			next, ok := e.rangeAt(base+i, base+len(raw))
			if !ok {
				return nil, false, e.err
			}
			i = next - base
			continue
		}
		key := e.vd.filterName(name, observed)
		v, next, err := e.vd.rawValue(raw, i)
		if err != nil {
			return nil, false, err
		}
		ms = append(ms, Member{Name: key, Value: v})
		i = next
	}
	return ms, outPresent, nil
}

// filterCandidate evaluates the filter predicate of segment i and p against
// the validated candidate occupying e.data[start:end]. It mirrors the decoding
// the streamer performs for the same output: a kept candidate is decoded in
// full or projected to the members the query can observe, while a Raw result
// at the end of the query is read as text and only the values the predicate
// tests are decoded.
func (e *byteEvaluator) filterCandidate(i int, p *streamPlan, start, end, depth int) (*Value, bool) {
	raw := e.data[start:end]
	j := i + 1
	finalRaw := e.yieldRaw != nil && j == len(e.segs)
	if p.simple != nil {
		if finalRaw {
			if raw[0] == '{' {
				ms, _, err := e.filterSimpleFields(raw, start, p.simple.observed, p.simple.name, e.tested)
				if err != nil {
					e.err = err
					return nil, false
				}
				e.tested = ms
				return nil, p.simple.testMembers(ms)
			}
			if !e.inDesc {
				if _, ok := e.rangeAt(start, end); !ok {
					return nil, false
				}
			}
			return nil, p.simple.testMembers(nil)
		}
		if e.simpleTail(i, p) && raw[0] == '{' {
			outName := e.plans[j].names.keys[0]
			ms, out, err := e.filterSimpleFields(raw, start, p.simple.observed, outName, e.tested)
			if err != nil {
				e.err = err
				return nil, false
			}
			e.tested = ms
			if !p.simple.testMembers(ms) {
				return nil, false
			}
			return nil, out
		}
		if raw[0] == '{' {
			ms, err := e.filterProjected(raw, start, p.proj, p.simple.observed, e.tested)
			if err != nil {
				e.err = err
				return nil, false
			}
			e.tested = ms
			return nil, p.simple.testMembers(ms)
		}
		if !e.validateSpanRange(valueSpan{start, end}, depth) {
			return nil, false
		}
		return nil, p.simple.testMembers(nil)
	}
	var v *Value
	var err error
	if finalRaw {
		if p.testProj != nil && raw[0] == '{' {
			v, _, err = e.vd.rawObject(raw, 0, p.testProj)
		} else {
			v, _, err = e.vd.rawValue(raw, 0)
		}
	} else if p.proj != nil && raw[0] == '{' {
		v, _, err = e.vd.rawObject(raw, 0, p.proj)
	} else {
		v, _, err = e.vd.rawValue(raw, 0)
	}
	if err != nil {
		e.err = err
		return nil, false
	}
	if p.filter.expr.test(nil, v) {
		if !finalRaw && j == len(e.segs) {
			// The decoded candidate is the result itself, as the streamer
			// emits the value it decoded for the test.
			return v, true
		}
		return nil, true
	}
	return nil, false
}

// filterObject applies a filter segment to the members of the object at e.at.
func (e *byteEvaluator) filterObject(i int, p *streamPlan, loc *location, depth int) bool {
	if depth >= maxDepth {
		return e.fail(errByteSyntax)
	}
	e.at++ // '{'
	first := true
	var stage stage[string]
	var seen map[string]struct{}
	var bloom uint64
	for {
		e.at = rawSpace(e.data, e.at)
		if e.at < len(e.data) && e.data[e.at] == '}' {
			if !first {
				return e.fail(errByteSyntax)
			}
			e.at++
			e.popNames(&stage)
			return true
		}
		first = false
		key, ok := e.readName()
		if !ok {
			return false
		}
		if duplicateStrings(stage.entries(e.names), key, &seen, &bloom) {
			return e.fail(errByteSyntax)
		}
		stage.add(&e.names, key)
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) || e.data[e.at] != ':' {
			return e.fail(errByteSyntax)
		}
		e.at++
		e.at = rawSpace(e.data, e.at)

		start := e.at
		if !e.skipValue(depth + 1) {
			return false
		}
		end := e.at
		if !e.draining {
			v, pass := e.filterCandidate(i, p, start, end, depth+1)
			if e.err != nil {
				return false
			}
			if pass {
				cl := loc
				if loc != nil && i < e.tail {
					cl = loc.child(&e.locs, strings.Clone(key))
				}
				if v != nil {
					if !e.yieldResult(v, cl) {
						return false
					}
				} else if !e.emitStored(i+1, valueSpan{start, end}, cl, depth+1) {
					return false
				}
			}
		}
		e.at = end
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			return e.fail(errByteSyntax)
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case '}':
			e.at++
			e.popNames(&stage)
			return true
		default:
			return e.fail(errByteSyntax)
		}
	}
}

// filterArray applies a filter segment to the elements of the array at e.at.
func (e *byteEvaluator) filterArray(i int, p *streamPlan, loc *location, depth int) bool {
	if depth >= maxDepth {
		return e.fail(errByteSyntax)
	}
	e.at++ // '['
	e.at = rawSpace(e.data, e.at)
	if e.at < len(e.data) && e.data[e.at] == ']' {
		e.at++
		return true
	}
	for j := int64(0); ; j++ {
		e.at = rawSpace(e.data, e.at)
		start := e.at
		if !e.skipValue(depth + 1) {
			return false
		}
		end := e.at
		if !e.draining {
			v, pass := e.filterCandidate(i, p, start, end, depth+1)
			if e.err != nil {
				return false
			}
			if pass {
				cl := loc
				if loc != nil && i < e.tail {
					cl = loc.elem(&e.locs, int(j))
				}
				if v != nil {
					if !e.yieldResult(v, cl) {
						return false
					}
				} else if !e.emitStored(i+1, valueSpan{start, end}, cl, depth+1) {
					return false
				}
			}
		}
		e.at = end
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			return e.fail(errByteSyntax)
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case ']':
			e.at++
			return true
		default:
			return e.fail(errByteSyntax)
		}
	}
}

// descFrame is one step of the path being descended by a descendant segment.
// Its location is created when a result below it needs one.
type descFrame struct {
	loc    *location
	name   string
	index  int
	isName bool
}

// descendCtx is the anchor path of one descendant segment evaluation. The
// frames from base on in e.descFrames lead from the anchor node to the node
// currently being visited.
type descendCtx struct {
	anchor *location
	base   int
}

// descendSegment evaluates descendant segment i at the value e.at. The subtree
// is validated once up front, matching the streamer, which decodes the whole
// subtree before the in-memory walker applies a descendant segment. The
// traversal then uses raw validated offsets. Fallback decoding applies to the
// whole subtree, so Raw results below it are compact encodings.
func (e *byteEvaluator) descendSegment(i int, loc *location, depth int) bool {
	start := e.at
	oldCheck, oldRange := e.checkRange, e.rangeErr
	e.checkRange, e.rangeErr = true, false
	ok := e.skipValue(depth)
	rangeErr := e.rangeErr
	e.checkRange, e.rangeErr = oldCheck, oldRange
	if !ok {
		return false
	}
	if rangeErr {
		e.err = ErrNumberOutOfRange
		return false
	}
	end := e.at
	base := len(e.descFrames)
	oldCompact, oldIn := e.compactRaw, e.inDesc
	e.compactRaw, e.inDesc = true, true
	_, ok = e.descendApply(start, i, descendCtx{anchor: loc, base: base}, depth)
	e.descFrames = e.descFrames[:base]
	e.compactRaw, e.inDesc = oldCompact, oldIn
	e.at = end
	return ok
}

func (e *byteEvaluator) descendApply(start, i int, ctx descendCtx, depth int) (end int, ok bool) {
	switch e.data[start] {
	case '{':
		return e.descendObject(start, i, ctx, depth)
	case '[':
		return e.descendArray(start, i, ctx, depth)
	}
	return rawValueEnd(e.data, start), true
}

// descLoc materializes the location of the node currently being descended to,
// creating the frames that lead to it when they have no location yet.
func (e *byteEvaluator) descLoc(ctx descendCtx) *location {
	l := ctx.anchor
	if l == nil {
		return nil
	}
	for k := ctx.base; k < len(e.descFrames); k++ {
		f := &e.descFrames[k]
		if f.loc != nil {
			l = f.loc
			continue
		}
		if f.isName {
			l = l.child(&e.locs, f.name)
		} else {
			l = l.elem(&e.locs, f.index)
		}
		f.loc = l
	}
	return l
}

func (e *byteEvaluator) descendChildName(ctx descendCtx, i int, name string) *location {
	l := e.descLoc(ctx)
	if l == nil || e.draining || i >= e.tail {
		return l
	}
	return l.child(&e.locs, name)
}

func (e *byteEvaluator) descendChildElem(ctx descendCtx, i, index int) *location {
	l := e.descLoc(ctx)
	if l == nil || e.draining || i >= e.tail {
		return l
	}
	return l.elem(&e.locs, index)
}

func (e *byteEvaluator) descendObject(start, i int, ctx descendCtx, depth int) (int, bool) {
	p := &e.plans[i]
	if len(p.names.keys) > 0 && !e.descendSelectObjectNames(start, i, p, ctx, depth) {
		return 0, false
	}
	if e.draining {
		return 0, true
	}
	return e.descendWalkObject(start, i, ctx, depth)
}

func (e *byteEvaluator) descendSelectObjectNames(start, i int, p *streamPlan, ctx descendCtx, depth int) bool {
	n := len(p.names.keys)
	var small [8]selectorSpan
	var states []selectorSpan
	if n <= len(small) {
		states = small[:n]
	} else {
		states = make([]selectorSpan, n)
	}
	b := e.data
	remaining := n
	for pos := rawSpace(b, start+1); b[pos] != '}'; {
		nameEnd, esc := rawStringEnd(b, pos)
		key := e.vd.unquote(b[pos:nameEnd], esc)
		childStart := rawSpace(b, rawSpace(b, nameEnd)+1)
		childEnd := rawValueEnd(b, childStart)
		if idx := p.names.index; idx != nil {
			for h := idx.heads[string(key)]; h != 0; h = idx.links[h-1] {
				k := h - 1
				if !states[k].matched {
					states[k] = selectorSpan{span: valueSpan{childStart, childEnd}, matched: true}
					remaining--
				}
			}
		} else {
			for k, want := range p.names.keys {
				if !states[k].matched && string(key) == want {
					states[k] = selectorSpan{span: valueSpan{childStart, childEnd}, matched: true}
					remaining--
				}
			}
		}
		if remaining == 0 {
			break
		}
		pos = rawNext(b, childEnd)
	}
	for k := range n {
		st := &states[k]
		if !st.matched {
			continue
		}
		cl := e.descendChildName(ctx, i, p.names.keys[k])
		if !e.evalAt(st.span.start, i+1, cl, depth+1, e.at) {
			return false
		}
		if e.draining {
			return true
		}
	}
	return true
}

func (e *byteEvaluator) descendArray(start, i int, ctx descendCtx, depth int) (int, bool) {
	p := &e.plans[i]
	if len(p.indexes.keys) > 0 && !e.descendSelectArrayIndexes(start, i, p, ctx, depth) {
		return 0, false
	}
	if e.draining {
		return 0, true
	}
	return e.descendWalkArray(start, i, ctx, depth)
}

func (e *byteEvaluator) descendSelectArrayIndexes(start, i int, p *streamPlan, ctx descendCtx, depth int) bool {
	n := len(p.indexes.keys)
	var small [8]selectorSpan
	var states []selectorSpan
	if n <= len(small) {
		states = small[:n]
	} else {
		states = make([]selectorSpan, n)
	}
	b := e.data
	var ring []valueSpan
	hold := p.hold
	length := int64(0)
	remaining := n
	for _, idx := range p.indexes.keys {
		if idx < 0 {
			remaining = -1 // negative indexes are resolved after the length is known
			break
		}
	}
	for pos := rawSpace(b, start+1); b[pos] != ']'; length++ {
		childEnd := rawValueEnd(b, pos)
		span := valueSpan{pos, childEnd}
		for k, idx := range p.indexes.keys {
			if idx >= 0 && idx == length && !states[k].matched {
				states[k] = selectorSpan{span: span, matched: true}
				remaining--
			}
		}
		if hold > 0 {
			if int64(len(ring)) < hold {
				ring = append(ring, span)
			} else {
				ring[length%hold] = span
			}
		}
		if hold == 0 && remaining == 0 {
			break
		}
		pos = rawNext(b, childEnd)
	}
	for k, idx := range p.indexes.keys {
		if idx >= 0 || states[k].matched {
			continue
		}
		at := length + idx
		if at < 0 {
			continue
		}
		var span valueSpan
		if int64(len(ring)) < hold {
			span = ring[at]
		} else {
			span = ring[at%hold]
		}
		states[k] = selectorSpan{span: span, matched: true}
	}
	for k, idx := range p.indexes.keys {
		st := &states[k]
		if !st.matched {
			continue
		}
		at := idx
		if at < 0 {
			at = length + idx
		}
		cl := e.descendChildElem(ctx, i, int(at))
		if !e.evalAt(st.span.start, i+1, cl, depth+1, e.at) {
			return false
		}
		if e.draining {
			return true
		}
	}
	return true
}

func (e *byteEvaluator) descendWalkObject(start, i int, ctx descendCtx, depth int) (int, bool) {
	b := e.data
	pos := rawSpace(b, start+1)
	for b[pos] != '}' {
		nameEnd, esc := rawStringEnd(b, pos)
		childStart := rawSpace(b, rawSpace(b, nameEnd)+1)
		if b[childStart] == '{' || b[childStart] == '[' {
			pushed := false
			if ctx.anchor != nil {
				e.descFrames = append(e.descFrames, descFrame{name: string(e.vd.unquote(b[pos:nameEnd], esc)), isName: true})
				pushed = true
			}
			end, ok := e.descendApply(childStart, i, ctx, depth+1)
			if pushed {
				e.descFrames = e.descFrames[:len(e.descFrames)-1]
			}
			if !ok {
				return 0, false
			}
			if e.draining {
				return 0, true
			}
			pos = rawNext(b, end)
		} else {
			pos = rawNext(b, rawValueEnd(b, childStart))
		}
	}
	return pos + 1, true
}

func (e *byteEvaluator) descendWalkArray(start, i int, ctx descendCtx, depth int) (int, bool) {
	b := e.data
	pos := rawSpace(b, start+1)
	j := 0
	for b[pos] != ']' {
		if b[pos] == '{' || b[pos] == '[' {
			pushed := false
			if ctx.anchor != nil {
				e.descFrames = append(e.descFrames, descFrame{index: j})
				pushed = true
			}
			end, ok := e.descendApply(pos, i, ctx, depth+1)
			if pushed {
				e.descFrames = e.descFrames[:len(e.descFrames)-1]
			}
			if !ok {
				return 0, false
			}
			if e.draining {
				return 0, true
			}
			pos = rawNext(b, end)
		} else {
			pos = rawNext(b, rawValueEnd(b, pos))
		}
		j++
	}
	return pos + 1, true
}

// skipValue validates the value at e.at without materializing it.
func (e *byteEvaluator) skipValue(depth int) bool {
	e.at = rawSpace(e.data, e.at)
	if e.at >= len(e.data) {
		return e.fail(errByteSyntax)
	}
	switch e.data[e.at] {
	case 'n':
		return e.literal("null")
	case 't':
		return e.literal("true")
	case 'f':
		return e.literal("false")
	case '"':
		end, _, ok := scanJSONString(e.data, e.at)
		if !ok {
			return e.fail(errByteSyntax)
		}
		e.at = end
		return true
	case '{':
		return e.skipObject(depth)
	case '[':
		return e.skipArray(depth)
	default:
		start := e.at
		end, ok := scanJSONNumber(e.data, start)
		if !ok {
			return e.fail(errByteSyntax)
		}
		if e.checkRange && !e.rangeErr {
			if _, ok := numberValue(unsafe.String(&e.data[start], end-start)); !ok {
				e.rangeErr = true
			}
		}
		e.at = end
		return true
	}
}

func (e *byteEvaluator) literal(text string) bool {
	if len(e.data)-e.at < len(text) || string(e.data[e.at:e.at+len(text)]) != text {
		return e.fail(errByteSyntax)
	}
	e.at += len(text)
	return true
}

func (e *byteEvaluator) skipObject(depth int) bool {
	if depth >= maxDepth {
		return e.fail(errByteSyntax)
	}
	e.at++ // '{'
	first := true
	var stage stage[string]
	var seen map[string]struct{}
	var bloom uint64
	for {
		e.at = rawSpace(e.data, e.at)
		if e.at < len(e.data) && e.data[e.at] == '}' {
			if !first {
				return e.fail(errByteSyntax)
			}
			e.at++
			e.popNames(&stage)
			return true
		}
		first = false
		key, ok := e.readName()
		if !ok {
			return false
		}
		if duplicateStrings(stage.entries(e.names), key, &seen, &bloom) {
			return e.fail(errByteSyntax)
		}
		stage.add(&e.names, key)
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) || e.data[e.at] != ':' {
			return e.fail(errByteSyntax)
		}
		e.at++
		if !e.skipValue(depth + 1) {
			return false
		}
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			return e.fail(errByteSyntax)
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case '}':
			e.at++
			e.popNames(&stage)
			return true
		default:
			return e.fail(errByteSyntax)
		}
	}
}

func (e *byteEvaluator) skipArray(depth int) bool {
	if depth >= maxDepth {
		return e.fail(errByteSyntax)
	}
	e.at++ // '['
	e.at = rawSpace(e.data, e.at)
	if e.at < len(e.data) && e.data[e.at] == ']' {
		e.at++
		return true
	}
	for {
		if !e.skipValue(depth + 1) {
			return false
		}
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			return e.fail(errByteSyntax)
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case ']':
			e.at++
			return true
		default:
			return e.fail(errByteSyntax)
		}
	}
}

// decodeValue validates and materializes the value at e.at.
func (e *byteEvaluator) decodeValue(depth int) (*Value, bool) {
	e.at = rawSpace(e.data, e.at)
	if e.at >= len(e.data) {
		e.fail(errByteSyntax)
		return nil, false
	}
	switch e.data[e.at] {
	case 'n':
		if !e.literal("null") {
			return nil, false
		}
		return nullValue, true
	case 't':
		if !e.literal("true") {
			return nil, false
		}
		return trueValue, true
	case 'f':
		if !e.literal("false") {
			return nil, false
		}
		return falseValue, true
	case '"':
		end, esc, ok := scanJSONString(e.data, e.at)
		if !ok {
			e.fail(errByteSyntax)
			return nil, false
		}
		v, err := e.vd.leafText(jsontext.KindString, e.vd.unquote(e.data[e.at:end], esc))
		e.at = end
		if err != nil {
			e.fail(err)
			return nil, false
		}
		return v, true
	case '[':
		return e.decodeArray(depth)
	case '{':
		return e.decodeObject(depth)
	default:
		end, ok := scanJSONNumber(e.data, e.at)
		if !ok {
			e.fail(errByteSyntax)
			return nil, false
		}
		v, err := e.vd.leafText(jsontext.KindNumber, e.data[e.at:end])
		e.at = end
		if err != nil {
			e.fail(err)
			return nil, false
		}
		return v, true
	}
}

func (e *byteEvaluator) decodeArray(depth int) (*Value, bool) {
	if depth >= maxDepth {
		e.fail(errByteSyntax)
		return nil, false
	}
	e.at++ // '['
	var stage stage[*Value]
	e.at = rawSpace(e.data, e.at)
	if e.at < len(e.data) && e.data[e.at] == ']' {
		e.at++
		return e.vd.endArray(&stage), true
	}
	for {
		if !fitsLen(stage.n + 1) {
			e.fail(errValueTooLong)
			return nil, false
		}
		v, ok := e.decodeValue(depth + 1)
		if !ok {
			return nil, false
		}
		stage.add(&e.vd.elems, v)
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			e.fail(errByteSyntax)
			return nil, false
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case ']':
			e.at++
			return e.vd.endArray(&stage), true
		default:
			e.fail(errByteSyntax)
			return nil, false
		}
	}
}

func (e *byteEvaluator) decodeObject(depth int) (*Value, bool) {
	if depth >= maxDepth {
		e.fail(errByteSyntax)
		return nil, false
	}
	e.at++ // '{'
	first := true
	var stage stage[Member]
	var seen map[string]struct{}
	var bloom uint64
	for {
		e.at = rawSpace(e.data, e.at)
		if e.at < len(e.data) && e.data[e.at] == '}' {
			if !first {
				e.fail(errByteSyntax)
				return nil, false
			}
			e.at++
			return e.vd.endObject(&stage), true
		}
		first = false
		end, esc, ok := scanJSONString(e.data, e.at)
		if !ok {
			e.fail(errByteSyntax)
			return nil, false
		}
		key := e.vd.nameOf(e.vd.unquote(e.data[e.at:end], esc))
		e.at = end
		if duplicateName(stage.entries(e.vd.members), key, &seen, &bloom) {
			e.fail(errByteSyntax)
			return nil, false
		}
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) || e.data[e.at] != ':' {
			e.fail(errByteSyntax)
			return nil, false
		}
		e.at++
		if !fitsLen(stage.n + 1) {
			e.fail(errValueTooLong)
			return nil, false
		}
		v, ok := e.decodeValue(depth + 1)
		if !ok {
			return nil, false
		}
		stage.add(&e.vd.members, Member{Name: key, Value: v})
		e.at = rawSpace(e.data, e.at)
		if e.at >= len(e.data) {
			e.fail(errByteSyntax)
			return nil, false
		}
		switch e.data[e.at] {
		case ',':
			e.at++
		case '}':
			e.at++
			return e.vd.endObject(&stage), true
		default:
			e.fail(errByteSyntax)
			return nil, false
		}
	}
}

// readName reads and validates an object name. Unescaped names borrow data for
// the duration of the object scan; escaped names are unquoted into their own
// allocation. Result locations clone the name before retaining it.
func (e *byteEvaluator) readName() (string, bool) {
	start := e.at
	end, esc, ok := scanJSONString(e.data, start)
	if !ok {
		e.fail(errByteSyntax)
		return "", false
	}
	e.at = end
	q := e.data[start:end]
	if !esc {
		body := q[1 : len(q)-1]
		if len(body) == 0 {
			return "", true
		}
		return unsafe.String(&body[0], len(body)), true
	}
	name, err := jsontext.AppendUnquote(nil, q)
	if err != nil {
		e.fail(errByteSyntax)
		return "", false
	}
	if len(name) == 0 {
		return "", true
	}
	return unsafe.String(&name[0], len(name)), true
}

func (e *byteEvaluator) popNames(stage *stage[string]) {
	if stage.n > len(stage.small) {
		clear(e.names[stage.start:])
		e.names = e.names[:stage.start]
	}
}

// SWAR (SIMD within a register) helpers. They examine eight input bytes at a
// time, which is what makes validating a document with long strings and names
// cheap: the per-byte work of scanJSONString then only happens for the bytes
// that need it.
const (
	swarOne    = 0x0101010101010101
	swarHigh   = 0x8080808080808080
	swarQuote  = 0x2222222222222222 // '"'
	swarEscape = 0x5c5c5c5c5c5c5c5c // '\\'
	swarSpace  = 0x2020202020202020 // 0x20
)

// stringSpecial returns a word whose byte i has its high bit set when byte i of
// w is one of the bytes scanJSONString handles one by one: a quote, a
// backslash, a control byte, or a non-ASCII byte. The lowest set bit, divided
// by eight, is the offset in w of the first such byte.
//
// Each test is exact for the bytes it targets, and a borrow only propagates to
// higher bytes, so no bit is ever set below the first special byte.
func stringSpecial(w uint64) uint64 {
	quote := w ^ swarQuote
	escape := w ^ swarEscape
	// Bytes below 0x20 borrow when 0x20 is subtracted from them. Non-ASCII
	// bytes already have their high bit set in w, so the two can be combined.
	return (quote-swarOne)&^quote&swarHigh |
		(escape-swarOne)&^escape&swarHigh |
		(w|(w-swarSpace))&swarHigh
}

// scanJSONString returns the end of the string at start and whether it has an
// escape. It validates JSON escapes, control characters and UTF-8, unlike
// rawStringEnd, whose input was already validated by jsontext.
func scanJSONString(data []byte, start int) (end int, escaped, ok bool) {
	if start >= len(data) || data[start] != '"' {
		return start, false, false
	}
	n := len(data)
	i := start + 1
	for i < n {
		// Skip the ordinary ASCII bytes eight at a time. When the word holds a
		// special byte, jump straight to the first one instead of walking to
		// it.
		if i+8 <= n {
			m := stringSpecial(binary.LittleEndian.Uint64(data[i:]))
			if m == 0 {
				i += 8
				continue
			}
			i += bits.TrailingZeros64(m) >> 3
		}
		c := data[i]
		switch {
		case c == '"':
			return i + 1, escaped, true
		case c == '\\':
			escaped = true
			i++
			if i >= n {
				return start, false, false
			}
			switch data[i] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			case 'u':
				value, valid := scanHex4(data, i+1)
				if !valid {
					return start, false, false
				}
				switch {
				case value >= 0xd800 && value <= 0xdbff:
					// A high surrogate must be immediately followed by an
					// escaped low surrogate, as required by jsontext.
					if i+10 >= n || data[i+5] != '\\' || data[i+6] != 'u' {
						return start, false, false
					}
					low, valid := scanHex4(data, i+7)
					if !valid || low < 0xdc00 || low > 0xdfff {
						return start, false, false
					}
					i += 10
				case value >= 0xdc00 && value <= 0xdfff:
					return start, false, false
				default:
					i += 4
				}
			default:
				return start, false, false
			}
		case c < 0x20:
			return start, false, false
		case c >= utf8.RuneSelf:
			// Validate the run of non-ASCII bytes on its own: ASCII bytes
			// cannot be part of a multi-byte rune, so this avoids validating
			// the whole string again at the closing quote.
			runStart := i
			for i+1 < n && data[i+1] >= utf8.RuneSelf {
				i++
			}
			if !utf8.Valid(data[runStart : i+1]) {
				return start, false, false
			}
		}
		i++
	}
	return start, false, false
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

func scanHex4(data []byte, start int) (uint16, bool) {
	if start < 0 || start+4 > len(data) {
		return 0, false
	}
	var value uint16
	for _, c := range data[start : start+4] {
		if !isHex(c) {
			return 0, false
		}
		value <<= 4
		switch {
		case c <= '9':
			value |= uint16(c - '0')
		case c <= 'F':
			value |= uint16(c-'A') + 10
		default:
			value |= uint16(c-'a') + 10
		}
	}
	return value, true
}

// scanJSONNumber returns the end of the JSON number at start. Its caller
// checks the following delimiter, so a non-number suffix is rejected there.
func scanJSONNumber(data []byte, start int) (int, bool) {
	i := start
	if i < len(data) && data[i] == '-' {
		i++
	}
	if i >= len(data) {
		return start, false
	}
	switch c := data[i]; {
	case c == '0':
		i++
	case c >= '1' && c <= '9':
		for i++; i < len(data) && data[i] >= '0' && data[i] <= '9'; i++ {
		}
	default:
		return start, false
	}
	if i < len(data) && data[i] == '.' {
		i++
		first := i
		for ; i < len(data) && data[i] >= '0' && data[i] <= '9'; i++ {
		}
		if i == first {
			return start, false
		}
	}
	if i < len(data) && (data[i] == 'e' || data[i] == 'E') {
		i++
		if i < len(data) && (data[i] == '+' || data[i] == '-') {
			i++
		}
		first := i
		for ; i < len(data) && data[i] >= '0' && data[i] <= '9'; i++ {
		}
		if i == first {
			return start, false
		}
	}
	return i, true
}
