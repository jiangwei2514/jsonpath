package jsonpath

import (
	"bytes"
	"encoding/json/jsontext"
	"io"
	"unicode/utf8"
)

// Streaming evaluation.
//
// A query is split into a streamable prefix and a remainder. The prefix is
// evaluated directly on the jsontext token stream: values that cannot match
// are skipped with Decoder.SkipValue and never materialized. Once the prefix
// has been consumed, the selected value is decoded into a *Value and the
// remainder is evaluated in memory.
//
// A child segment is streamable if all of its selectors are
//
//   - name selectors ($.a, $['a']) or index selectors ($[3], $[0,1], $[-1]);
//     they are evaluated in selector order, so a value that a later selector
//     matches before an earlier one is kept until its turn comes
//   - a wildcard selector ($.*, $[*]), or a filter selector
//     ($[?@.price < 10]) that does not refer to the root; each filter candidate
//     is materialized on its own, keeping only the members that the filter and
//     the following segment can observe (see projectableNames)
//   - a slice selector with a positive step ($[1:10:2], $[-3:], $[:-1]);
//     negative bounds are resolved against the length of the array, so each
//     element is either emitted as soon as it is known to be selected, or
//     kept in a window of the size the bound needs
//
// Negative indexes work the same way: only the last elements of the array,
// the ones a negative index can reach, are kept while it is read.
//
// The window of a negative index or slice start keeps the raw JSON text of
// its elements, and decodes only the ones that are selected once the length
// of the array is known. The window of a negative slice end keeps its
// elements decoded, since most of them are results, and skips the elements
// that are not on the step.
//
// The results are in RFC 9535 order: the results of a child segment are those
// of its selectors concatenated in selector order (Section 2.5.1.2), and the
// results of a segment are concatenated in input nodelist order (Section
// 2.1.2). Selector order is the order of the children in the document only
// when the selectors happen to name them in that order, so a child that a
// later selector matches before an earlier one has to be kept until its turn
// comes. The children of an object are visited in document order, which is one
// of the orders that Sections 2.3.2.2 and 2.3.5.2 allow for wildcard and
// filter selectors, since the order of the members of an object is not
// stipulated; the children of an array are visited in array order, as those
// sections require.
//
// A buffered value kept in selector order or in a window can be followed by
// a singular tail that is evaluated directly on its validated text; only the
// selected descendant is decoded. Other kept values are decoded in full and
// the remaining segments are evaluated on them in memory.
//
// [Path.Raw] yields the JSON text of the values.
// A value that is a result when the stream reaches it, as input of the end of
// the query, is read as text and never decoded (see streamer.final); the
// values kept in selector order or in a window are kept as text too, and a
// filter of the last segment decodes only what it tests.
//
// Descendant segments, negative-step slices and segments that mix a wildcard,
// slice or filter with other selectors are evaluated in memory on the subtree
// they apply to. If a filter refers to the root ($), the whole document is
// materialized.

// streamMode is how a streamed segment selects children from the token stream.
type streamMode uint8

const (
	// streamNames selects object members by name and array elements by index.
	streamNames streamMode = iota
	// streamWildcard selects every child.
	streamWildcard
	// streamFilter selects the children that satisfy a filter expression.
	streamFilter
	// streamSlice selects array elements by a slice with a positive step.
	streamSlice
)

// streamPlan is the compiled form of a segment evaluated directly on the
// token stream.
type streamPlan struct {
	mode    streamMode
	names   []string // streamNames: the name selectors, in selector order
	indexes []int64  // streamNames: the index selectors, in selector order
	// Long selector lists map keys to chains in selector order. Heads and links
	// store the selector index plus one, with zero marking the end of a chain.
	nameKeys   map[string]int
	nameLinks  []int
	indexKeys  map[int64]int
	indexLinks []int
	// hold is the number of trailing array elements that must be kept before
	// the length of the array is known: the largest -index over the index
	// selectors, or the window a negative slice bound needs.
	hold int64
	// resolveAtEnd is set for a slice whose start is negative: its first
	// selected index depends on the length of the array, so the window is
	// resolved when the array ends.
	resolveAtEnd bool
	slice        *sliceSelector
	filter       *filterSelector
	proj         map[string]struct{} // streamFilter: see projectableNames
	// testProj is set for a filter of the last segment to the members of a
	// candidate that the filter observes, or nil if it observes the candidate
	// as a whole. When the results are yielded as text, the decoded candidate
	// only serves the filter, so the other members are skipped; see filterRaw.
	testProj map[string]struct{}
	// direct is set for the first plan of the singular segments that end the
	// streamed ones, when a segment before them can visit many values; see
	// markDirect. On a buffered stream the value is then read as text and the
	// descendant the chain selects is found in it by bytes, see direct.
	direct bool
	simple *streamPredicate
}

// streamPredicate tests one named member without constructing its parent object.
// Function calls and expressions that observe the whole candidate stay generic.
type streamPredicate struct {
	name    string
	tail    []*segment
	literal *Value
	op      cmpOp
	exists  bool
	reverse bool
	negate  bool
}

func simplePredicate(e logicalExpr) *streamPredicate {
	var p *streamPredicate
	var q *query
	switch e := e.(type) {
	case notExpr:
		p = simplePredicate(e.x)
		if p != nil {
			p.negate = !p.negate
		}
		return p
	case andExpr:
		if len(e) == 1 {
			return simplePredicate(e[0])
		}
		return nil
	case orExpr:
		if len(e) == 1 {
			return simplePredicate(e[0])
		}
		return nil
	case existsExpr:
		if !e.singular {
			return nil
		}
		q = e.q
		p = &streamPredicate{exists: true}
	case compareExpr:
		if left, ok := e.left.(singularQueryExpr); ok {
			if right, ok := e.right.(literalExpr); ok {
				q = left.q
				p = &streamPredicate{op: e.op, literal: right.v}
			}
		} else if left, ok := e.left.(literalExpr); ok {
			if right, ok := e.right.(singularQueryExpr); ok {
				q = right.q
				p = &streamPredicate{op: e.op, literal: left.v, reverse: true}
			}
		}
	}
	if p == nil || !q.relative || len(q.segments) == 0 {
		return nil
	}
	first := q.segments[0]
	if first.descendant || len(first.selectors) != 1 {
		return nil
	}
	name, ok := first.selectors[0].(*nameSelector)
	if !ok {
		return nil
	}
	p.name, p.tail = name.name, q.segments[1:]
	return p
}

func (p *streamPredicate) test(v *Value) bool {
	v = evalSegments(v, p.tail)
	var ok bool
	if p.exists {
		ok = v != nil
	} else {
		l, r := v, p.literal
		if p.reverse {
			l, r = r, l
		}
		switch p.op {
		case opEq:
			ok = l.Equal(r)
		case opNe:
			ok = !l.Equal(r)
		case opLt:
			ok = less(l, r)
		case opLe:
			ok = lessEq(l, r)
		case opGt:
			ok = less(r, l)
		case opGe:
			ok = lessEq(r, l)
		}
	}
	return ok != p.negate
}

const streamKeyThreshold = 16

func compileStreamKeys[K comparable](keys []K) (map[K]int, []int) {
	if len(keys) <= streamKeyThreshold {
		return nil, nil
	}
	heads := make(map[K]int, len(keys))
	links := make([]int, len(keys))
	for k := len(keys) - 1; k >= 0; k-- {
		links[k] = heads[keys[k]]
		heads[keys[k]] = k + 1
	}
	return heads, links
}

// planFor returns the plan that evaluates s on the token stream, and reports
// whether s can be streamed at all.
func planFor(s *segment, segs []*segment, i int) (streamPlan, bool) {
	if s.descendant {
		return streamPlan{}, false
	}
	if len(s.selectors) > 1 {
		// A wildcard, slice or filter would be able to select a child that
		// another selector selects too, and the copy would have to be kept to
		// be emitted again in selector order.
		p := streamPlan{mode: streamNames}
		for _, sel := range s.selectors {
			switch sel := sel.(type) {
			case *nameSelector:
				p.names = append(p.names, sel.name)
			case *indexSelector:
				p.indexes = append(p.indexes, sel.index)
				if sel.index < 0 && -sel.index > p.hold {
					p.hold = -sel.index
				}
			default:
				return streamPlan{}, false
			}
		}
		p.nameKeys, p.nameLinks = compileStreamKeys(p.names)
		p.indexKeys, p.indexLinks = compileStreamKeys(p.indexes)
		return p, true
	}
	switch sel := s.selectors[0].(type) {
	case *nameSelector:
		return streamPlan{mode: streamNames, names: []string{sel.name}}, true
	case *indexSelector:
		p := streamPlan{mode: streamNames, indexes: []int64{sel.index}}
		if sel.index < 0 {
			p.hold = -sel.index
		}
		return p, true
	case wildcardSelector:
		return streamPlan{mode: streamWildcard}, true
	case *filterSelector:
		p := streamPlan{mode: streamFilter, filter: sel, proj: projectableNames(sel, segs, i), simple: simplePredicate(sel.expr)}
		if i+1 == len(segs) {
			p.testProj = filterNames(sel)
		}
		return p, true
	case *sliceSelector:
		if sel.step <= 0 {
			return streamPlan{}, false
		}
		p := streamPlan{mode: streamSlice, slice: sel}
		switch {
		case sel.hasStart && sel.start < 0:
			// The first selected index depends on the array length.
			p.hold = -sel.start
			p.resolveAtEnd = true
		case sel.hasEnd && sel.end < 0:
			// The last selected index depends on the array length: an
			// element can be emitted once enough elements follow it.
			p.hold = -sel.end
		}
		return p, true
	}
	return streamPlan{}, false
}

// streamPrefix returns the number of leading segments of q that can be
// evaluated on a token stream, together with their plans.
func streamPrefix(q *query, absRef bool) (int, []streamPlan) {
	if absRef {
		return 0, nil
	}
	var plans []streamPlan
	for i, s := range q.segments {
		p, ok := planFor(s, q.segments, i)
		if !ok {
			markDirect(q.segments[:i], plans)
			return i, plans
		}
		plans = append(plans, p)
	}
	markDirect(q.segments, plans)
	return len(q.segments), plans
}

// markDirect sets streamPlan.direct on the first plan of the static segments
// (see staticStep) that end the streamed ones, as in $.a[*].b.c[3] or
// $.a[2:5].b, where the chain is .b.c[3] or .b: the value it starts from is
// read as text, and the descendant the chain selects is found in that text
// without decoding the rest. segs are the streamed segments, and plans their
// plans.
//
// The chain must be preceded by a segment, since the value that a query starts
// from, such as $.a.b, is visited once, so that reading it as text would only
// scan it twice. Whatever the segment before the chain is, it reaches the chain
// once per value it selects.
func markDirect(segs []*segment, plans []streamPlan) {
	k := staticTail(segs)
	if k == 0 || k == len(segs) {
		return
	}
	plans[k].direct = true
}

// streamedSegments reports how many leading segments of the query are
// evaluated directly on the token stream, and the number of segments. The
// segments after them are evaluated in memory on each value the streamed ones
// select. It is internal: the split is an implementation detail that may
// change between versions.
func (p *Path) streamedSegments() (streamed, total int) {
	return p.streamPrefix, len(p.q.segments)
}

// newBufferedDecoder returns a decoder of data. A *bytes.Buffer lets jsontext
// decode straight out of data, see ParseJSON.
func newBufferedDecoder(data []byte, opts []jsontext.Options) *jsontext.Decoder {
	return jsontext.NewDecoder(bytes.NewBuffer(data), opts...)
}

// skipToDepth consumes the rest of the current value, after the consumer
// stopped the iteration early, so that dec is positioned after it.
func skipToDepth(dec *jsontext.Decoder, depth int, buffered bool) error {
	for dec.StackDepth() > depth {
		var err error
		switch dec.PeekKind() {
		case jsontext.KindEndObject, jsontext.KindEndArray:
			_, err = dec.ReadToken()
		default:
			if buffered {
				_, err = dec.ReadValue()
			} else {
				err = dec.SkipValue()
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

type streamer struct {
	dec    *jsontext.Decoder
	vd     valueDecoder // reused for every value materialized from dec
	segs   []*segment
	plans  []streamPlan
	prefix int
	rest   walker // evaluates the segments after the prefix in memory
	// locs allocates the locations of the nodes of the streamed prefix; rest
	// has its own arena for the locations of the segments after it.
	locs  locArena
	yield func(Node, error) bool
	// yieldValue is set instead of yield by the values-only entry points. It
	// also disables location tracking: with a nil root, child and elem return
	// nil, so no location is ever allocated.
	yieldValue func(*Value, error) bool
	// yieldRaw is set instead of yield by the raw entry points, which yield
	// the JSON text of the values; it disables location tracking too. The
	// values that are results when the stream reaches them are never decoded,
	// see final, and the others are encoded, see encode.
	yieldRaw func(jsontext.Value, error) bool
	// out holds the encoding of the last value yielded by encode.
	out   []byte
	start *location // rootLocation, or nil when paths are not tracked
	// buffered reports that dec reads from a FromJSON byte slice that outlives
	// the stream. Decoded values then share leaf slabs (see
	// valueDecoder.decodeShared), avoiding a slab allocation for each small
	// value. Retaining a result can therefore retain its slab siblings.
	//
	// A skipped or decoded value is also read with
	// [jsontext.Decoder.ReadValue], which validates it with a byte scan and
	// aliases that slice, instead of the token loop of
	// [jsontext.Decoder.SkipValue] or ReadToken; see valueDecoder.buffered.
	// Neither holds for a stream over an io.Reader: a yielded value must not
	// keep a slab of its siblings alive, and ReadValue would have to hold each
	// skipped or decoded value in memory.
	buffered bool
	// input is the FromJSON byte slice a buffered dec reads, or nil for other
	// sources. Raw text is taken from it (see readRaw) and outlives the stream.
	input   []byte
	stopped bool // the consumer stopped the iteration
	err     error
	bufs    []streamBuf // per streamed segment, allocated on demand
	// name holds the name of the member a filter tests, see objectFilter.
	name []byte
}

// streamBuf holds what a streamed segment must keep while it cannot emit it
// yet: the values of selectors whose turn has not come in selector order, and
// the trailing elements of an array that a negative index or bound reaches.
//
// The trailing elements are kept either decoded, in ring, when most of them
// are results (a negative slice end), or as raw JSON text, in raw, when only
// a few of them will be selected once the length of the array is known (a
// negative index or slice start). Raw text aliases a buffered input, or is
// copied out of a streaming decoder, and is decoded only for the elements that
// are finally selected.
type streamBuf struct {
	sels []selState // per selector of the segment
	next int        // first selector whose turn has not come
	ring []*Value   // trailing decoded elements, see ringPush
	raw  [][]byte   // trailing raw elements, see rawPush
	hold int64      // size of the trailing window, see streamPlan.hold
}

// selState is the state of a selector of a segment that streamBuf keeps in
// selector order.
type selState struct {
	done bool      // matched, or known to select nothing
	v    *Value    // the value it matched, until its turn comes
	loc  *location // the location of v
	// raw is the text of the value it matched instead of v when that value is
	// a result yielded as text, see streamer.final.
	raw []byte
}

// reset prepares b for a new container with n selectors and a window of hold
// trailing elements.
func (b *streamBuf) reset(n int, hold int64) {
	if cap(b.sels) < n {
		b.sels = make([]selState, n)
	} else {
		b.sels = b.sels[:n]
		clear(b.sels)
	}
	b.next = 0
	clear(b.ring)
	b.ring = b.ring[:0]
	// The raw buffers are kept, so that the slots of the next array reuse
	// them; they hold no reference to any Value.
	b.raw = b.raw[:0]
	b.hold = hold
}

// ringPush stores v, the array element at index j, in the trailing window and
// returns the element that leaves the window, together with its index.
//
// Elements are appended until the window holds hold of them and are then
// overwritten in place, so the window always holds the last min(j+1, hold)
// elements.
func (b *streamBuf) ringPush(j int64, v *Value) (*Value, int64) {
	if int64(len(b.ring)) < b.hold {
		b.ring = append(b.ring, v)
		return nil, 0
	}
	slot := j % b.hold
	old := b.ring[slot]
	b.ring[slot] = v
	return old, j - b.hold
}

// rawPush is like ringPush for the raw window: it stores raw, the text of the
// element at index j, into its slot and returns it. When alias is set, raw
// aliases the input of a buffered decoder, which outlives the stream, so it is
// stored as is; otherwise it is copied, and the slot's buffer is reused, so the
// window allocates only while its elements grow. An index that is still in the
// window can be read with rawAt.
func (b *streamBuf) rawPush(j int64, raw []byte, alias bool) []byte {
	var slot *[]byte
	if n := len(b.raw); int64(n) < b.hold {
		if n < cap(b.raw) {
			b.raw = b.raw[:n+1]
		} else {
			b.raw = append(b.raw, nil)
		}
		slot = &b.raw[n]
	} else {
		slot = &b.raw[j%b.hold]
	}
	if alias {
		*slot = raw
	} else {
		*slot = append((*slot)[:0], raw...)
	}
	return *slot
}

// rawAt returns the text of the element at index j, which must still be in
// the raw window.
func (b *streamBuf) rawAt(j int64) []byte {
	return b.raw[j%int64(len(b.raw))]
}

// matchKey returns the first selector, from b.next on, that has not matched
// yet and selects key, and the number of such selectors.
func matchKey[K comparable](keys []K, b *streamBuf, key K) (first, n int) {
	first = -1
	for k := b.next; k < len(keys); k++ {
		if !b.sels[k].done && keys[k] == key {
			if first < 0 {
				first = k
			}
			n++
		}
	}
	return first, n
}

// keepKey records st, the matched state of a child, as the state of every
// selector from first on that has not matched yet and selects key. The value
// is shared when several selectors select the same child.
func keepKey[K comparable](keys []K, b *streamBuf, key K, first int, st selState) {
	for k := first; k < len(keys); k++ {
		if !b.sels[k].done && keys[k] == key {
			b.sels[k] = st
		}
	}
}

func matchChain(links []int, b *streamBuf, head int) (first, n int) {
	first = -1
	for k := head; k != 0; k = links[k-1] {
		at := k - 1
		if at >= b.next && !b.sels[at].done {
			if first < 0 {
				first = at
			}
			n++
		}
	}
	return first, n
}

func keepChain(links []int, b *streamBuf, head int, st selState) {
	for k := head; k != 0; k = links[k-1] {
		if !b.sels[k-1].done {
			b.sels[k-1] = st
		}
	}
}

func (p *streamPlan) keepName(b *streamBuf, name string, first int, st selState) {
	if p.nameKeys != nil {
		keepChain(p.nameLinks, b, p.nameKeys[name], st)
	} else {
		keepKey(p.names, b, name, first, st)
	}
}

func (p *streamPlan) keepIndex(b *streamBuf, index int64, first int, st selState) {
	if p.indexKeys != nil {
		keepChain(p.indexLinks, b, p.indexKeys[index], st)
	} else {
		keepKey(p.indexes, b, index, first, st)
	}
}

// resolve marks the selector at index k as matched by the value that was
// just streamed through the rest of the query, which was its turn.
func (b *streamBuf) resolve(k int) {
	b.sels[k].done = true
	b.next++
}

// resolveRest marks the selectors that have not matched by the end of the
// container as selecting nothing.
func (b *streamBuf) resolveRest() {
	for k := b.next; k < len(b.sels); k++ {
		b.sels[k].done = true
	}
}

func (p *Path) newStreamer(dec *jsontext.Decoder, yield func(Node, error) bool, yieldValue func(*Value, error) bool) *streamer {
	s := &streamer{
		dec:        dec,
		segs:       p.q.segments,
		plans:      p.streamPlans,
		prefix:     p.streamPrefix,
		yield:      yield,
		yieldValue: yieldValue,
	}
	s.rest = walker{segs: s.segs, yield: s.yieldNode, lazy: p.q.lazy}
	s.start = rootLocation
	if yieldValue != nil {
		s.start = nil
	}
	return s
}

// newRawStreamer returns a streamer for the raw entry points, which yield the
// JSON text of the values.
func (p *Path) newRawStreamer(dec *jsontext.Decoder, yield func(jsontext.Value, error) bool) *streamer {
	s := p.newStreamer(dec, nil, nil)
	s.yieldRaw = yield
	s.start = nil
	return s
}

// final reports whether a value that is input to segment i is a result that
// is yielded as text, so that it is never decoded: the query ends at i and the
// consumer takes the JSON text of the values.
func (s *streamer) final(i int) bool {
	return s.yieldRaw != nil && i == len(s.segs)
}

// buf returns the scratch buffers of segment i, allocating them on first use.
func (s *streamer) buf(i int) *streamBuf {
	if s.bufs == nil {
		s.bufs = make([]streamBuf, len(s.plans))
	}
	return &s.bufs[i]
}

// yieldNode passes a result node to the consumer.
func (s *streamer) yieldNode(n Node) bool {
	var ok bool
	switch {
	case s.yieldRaw != nil:
		return s.yieldText(s.encode(n.Value))
	case s.yieldValue != nil:
		ok = s.yieldValue(n.Value, nil)
	default:
		ok = s.yield(n, nil)
	}
	if !ok {
		s.stopped = true
		return false
	}
	return true
}

// yieldText passes the JSON text of a result to the consumer of yieldRaw.
func (s *streamer) yieldText(raw []byte) bool {
	if !s.yieldRaw(raw, nil) {
		s.stopped = true
		return false
	}
	return true
}

// encode returns the JSON text of v, a result that was decoded, for yieldRaw.
// FromJSON results are encoded independently for retention. Other sources
// reuse the buffer until the next result; Results clones it when retaining
// results for Collect, One or First.
func (s *streamer) encode(v *Value) []byte {
	if s.input != nil {
		return v.AppendJSON(nil)
	}
	s.out = v.AppendJSON(s.out[:0])
	return s.out
}

// yieldErr passes an error to the consumer. Every error is yielded last.
func (s *streamer) yieldErr(err error) {
	switch {
	case s.yieldRaw != nil:
		s.yieldRaw(nil, err)
	case s.yieldValue != nil:
		s.yieldValue(nil, err)
	default:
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

// skip consumes the next value of the decoder without keeping it.
//
// With a buffered decoder, ReadValue validates the value with a byte scan and
// aliases the input, which is faster than the token loop of SkipValue, whose
// per-token bookkeeping costs about 40% more. On a stream, ReadValue would
// have to hold the whole value in memory instead of reading past it, so
// SkipValue is used.
func (s *streamer) skip() bool {
	var err error
	if s.buffered {
		_, err = s.dec.ReadValue()
	} else {
		err = s.dec.SkipValue()
	}
	if err != nil {
		return s.fail(err)
	}
	return true
}

// delim reads the next token of the decoder, which is the start or the end of
// the container being streamed.
func (s *streamer) delim() bool {
	if _, err := s.dec.ReadToken(); err != nil {
		return s.fail(err)
	}
	return true
}

// childLoc returns the location of the member named by tok, which must be the
// last token read, without materializing the name when no location is tracked.
func (s *streamer) childLoc(loc *location, tok jsontext.Token) *location {
	if loc == nil {
		return nil
	}
	return loc.child(&s.locs, tok.String())
}

// emit passes v, located at loc, through the segments from index i on in
// memory and yields the results as they are found.
//
// The location the streamed value was reached at is the start of the rest of
// the path: the segments evaluated in memory then add their own steps, and only
// for the nodes they emit.
func (s *streamer) emit(v *Value, loc *location, i int) bool {
	s.rest.start(loc)
	return s.rest.walk(i, v)
}

// emitPending emits the values kept for segment i whose turn has come in
// selector order (RFC 9535 Section 2.5.1.2); the ones that a later selector
// matched stay in memory.
func (s *streamer) emitPending(i int, b *streamBuf) bool {
	next := s.keptIndex(i + 1)
	for b.next < len(b.sels) && b.sels[b.next].done {
		st := &b.sels[b.next]
		if v := st.v; v != nil {
			st.v = nil
			if !s.emit(v, st.loc, next) {
				return false
			}
		} else if raw := st.raw; raw != nil {
			st.raw = nil
			if !s.yieldText(raw) {
				return false
			}
		}
		b.next++
	}
	return true
}

// keptIndex returns the resume segment index: the segment after any tail
// evaluated while preparing a kept value, not the tail's length. i is the next
// segment for the original, unprojected value.
//
// Returning s.prefix requires preparation to apply [i, s.prefix), keep only
// its selected descendant, and advance the location through that same tail.
// Emission must resume at s.prefix: a non-streamable suffix must still run;
// s.prefix == len(s.segs) means the descendant is already a query result.
//
// Returning i keeps the original value and location, with evaluation starting
// at i. This helper applies no selectors itself. Preparation and emission must
// use the same decision, or the tail is skipped or evaluated twice.
func (s *streamer) keptIndex(i int) int {
	if s.buffered && i < s.prefix && s.plans[i].direct {
		return s.prefix
	}
	return i
}

// decode reads the next value of the decoder, which goes on to be evaluated.
func (s *streamer) decode() (*Value, error) {
	if s.buffered {
		return s.vd.decodeShared(s.dec)
	}
	return s.vd.decode(s.dec)
}

// readRaw reads the next value of the decoder as raw text.
//
// The text ReadValue returns is valid only until the next read, unless the
// decoder reads s.input: ReadValue returns the exact bytes of the input, which
// end at InputOffset, so the same text is then taken from s.input, which
// outlives the stream.
func (s *streamer) readRaw() ([]byte, error) {
	raw, err := s.dec.ReadValue()
	if err != nil {
		return nil, err
	}
	if s.input != nil {
		end := s.dec.InputOffset()
		return s.input[end-int64(len(raw)) : end : end], nil
	}
	return raw, nil
}

// keepRaw returns text read by readRaw, or kept in a raw window, in a form
// that stays valid while it is kept for its turn in selector order: text taken
// from s.input is valid as it is, and other text is copied.
func (s *streamer) keepRaw(raw []byte) []byte {
	if s.input != nil {
		return raw
	}
	return bytes.Clone(raw)
}

// keepNext reads the next value of the decoder, which a selector matched
// before its turn, located at loc, as input of segment i, and returns the state
// it is kept in until then: its text when it is a result yielded as text (see
// final), or else the decoded value.
func (s *streamer) keepNext(i int, loc *location) (selState, error) {
	if s.final(i) {
		raw, err := s.readRaw()
		if err != nil {
			return selState{}, err
		}
		return selState{done: true, raw: s.keepRaw(raw)}, nil
	}
	if s.keptIndex(i) != i {
		raw, err := s.readRaw()
		if err != nil {
			return selState{}, err
		}
		return s.windowed(i, raw, loc)
	}
	v, err := s.decode()
	if err != nil {
		return selState{}, err
	}
	return selState{done: true, v: v, loc: loc}, nil
}

// windowed returns the state of a selector that matched raw, an element kept
// in a raw window, located at loc, as input of segment i: the text itself when
// it is a result yielded as text (see final), or else the decoded element. The
// text is valid until its slot is reused, see keepRaw.
func (s *streamer) windowed(i int, raw []byte, loc *location) (selState, error) {
	if s.final(i) {
		return selState{done: true, raw: raw}, nil
	}
	var v *Value
	var err error
	if s.keptIndex(i) != i {
		tail := s.plans[i:]
		at, ok := s.vd.findTail(raw, tail)
		if !ok {
			return selState{done: true}, nil
		}
		v, _, err = s.vd.rawValue(raw, at)
		loc = s.tailLoc(tail, loc)
	} else {
		v, err = s.vd.decodeText(raw)
	}
	if err != nil {
		return selState{}, err
	}
	return selState{done: true, v: v, loc: loc}, nil
}

// rawPush reads the next value of the decoder as raw text and keeps it in the
// raw window of b as the element at index j. The returned text is valid until
// the slot is reused: it is copied into the slot, unless it is taken from
// s.input (see readRaw), which outlives the stream, and kept without copying.
func (s *streamer) rawPush(b *streamBuf, j int64) ([]byte, error) {
	raw, err := s.readRaw()
	if err != nil {
		return nil, err
	}
	return b.rawPush(j, raw, s.input != nil), nil
}

// value processes the next value of the decoder, located at loc, as input
// of segment i. It returns false if processing must stop.
func (s *streamer) value(i int, loc *location) bool {
	if s.final(i) {
		// The value is a result that is yielded as text: it is read past
		// like a skipped value, and never decoded.
		raw, err := s.readRaw()
		if err != nil {
			return s.fail(err)
		}
		return s.yieldText(raw)
	}
	if i == s.prefix {
		v, err := s.decode()
		if err != nil {
			return s.fail(err)
		}
		if i == 0 {
			s.rest.root = v
		}
		return s.emit(v, loc, i)
	}
	p := &s.plans[i]
	if p.direct && s.buffered {
		return s.direct(s.plans[i:], loc)
	}
	switch s.dec.PeekKind() {
	case jsontext.KindBeginObject:
		switch p.mode {
		case streamNames:
			if len(p.names) > 0 {
				return s.objectNames(i, p, loc)
			}
		case streamWildcard:
			return s.objectEach(i, loc)
		case streamFilter:
			return s.objectFilter(i, p, loc)
		}
	case jsontext.KindBeginArray:
		switch p.mode {
		case streamNames:
			if len(p.indexes) > 0 {
				return s.arrayIndexes(i, p, loc)
			}
		case streamWildcard:
			return s.arrayEach(i, loc, nil)
		case streamFilter:
			return s.arrayFilter(i, p, loc)
		case streamSlice:
			return s.arraySlice(i, p, loc)
		}
	}
	return s.skip()
}

// objectEach applies the wildcard selector of segment i to an object. Members
// are visited in document order, which is one of the orders RFC 9535 Section
// 2.3.2.2 allows, since the order of the children of an object is not
// stipulated.
func (s *streamer) objectEach(i int, loc *location) bool {
	if !s.delim() {
		return false
	}
	for s.dec.PeekKind() != jsontext.KindEndObject {
		tok, err := s.dec.ReadToken()
		if err != nil {
			return s.fail(err)
		}
		if !s.value(i+1, s.childLoc(loc, tok)) {
			return false
		}
	}
	return s.delim()
}

// arrayEach streams the elements of an array that sel selects through the
// segments from i+1 on, and skips the others. A nil sel selects every element,
// as the wildcard selector of segment i does. Elements are visited in array
// order, as RFC 9535 Sections 2.3.2.2 and 2.3.4.2.2 require.
func (s *streamer) arrayEach(i int, loc *location, sel func(j int64) bool) bool {
	if !s.delim() {
		return false
	}
	for j := int64(0); s.dec.PeekKind() != jsontext.KindEndArray; j++ {
		var ok bool
		if sel == nil || sel(j) {
			ok = s.value(i+1, loc.elem(&s.locs, int(j)))
		} else {
			ok = s.skip()
		}
		if !ok {
			return false
		}
	}
	return s.delim()
}

// direct applies the singular segments tail, which end the streamed segments,
// to the next value of a buffered decoder, which is located at loc.
//
// The value is read as text, which the decoder validates with a byte scan, and
// the descendant the chain selects is found in that text by bytes. Neither the
// value nor its other members are decoded, and the selected descendant is
// decoded only when it is not yielded as text (see final).
func (s *streamer) direct(tail []streamPlan, loc *location) bool {
	if k := s.dec.PeekKind(); k != tail[0].kind() {
		// The first selector selects nothing from this value.
		return s.skip()
	}
	raw, err := s.dec.ReadValue()
	if err != nil {
		return s.fail(err)
	}
	at, ok := s.vd.findTail(raw, tail)
	if !ok {
		return true
	}
	loc = s.tailLoc(tail, loc)
	if s.final(len(s.plans)) {
		// raw is valid only until the next read, so the text of the result is
		// taken from the input, see readRaw.
		end := rawValueEnd(raw, at)
		off := s.dec.InputOffset() - int64(len(raw))
		return s.yieldText(s.input[off+int64(at) : off+int64(end) : off+int64(end)])
	}
	v, _, err := s.vd.rawValue(raw, at)
	if err != nil {
		return s.fail(err)
	}
	return s.emit(v, loc, len(s.plans))
}

// findTail locates the descendant selected by a singular tail in validated raw.
func (d *valueDecoder) findTail(raw []byte, tail []streamPlan) (int, bool) {
	at := 0
	for k := range tail {
		p := &tail[k]
		var ok bool
		if p.names != nil {
			if raw[at] != '{' {
				return 0, false
			}
			at, ok = d.findMember(raw, at, p.names[0])
		} else {
			if raw[at] != '[' {
				return 0, false
			}
			at, ok = findElem(raw, at, p.indexes[0])
		}
		if !ok {
			return 0, false
		}
	}
	return at, true
}

func (s *streamer) tailLoc(tail []streamPlan, loc *location) *location {
	if loc == nil {
		return nil
	}
	for k := range tail {
		if p := &tail[k]; p.names != nil {
			loc = loc.child(&s.locs, p.names[0])
		} else {
			loc = loc.elem(&s.locs, int(p.indexes[0]))
		}
	}
	return loc
}

// kind returns the kind of value that the singular plan p selects from.
func (p *streamPlan) kind() jsontext.Kind {
	if p.names != nil {
		return jsontext.KindBeginObject
	}
	return jsontext.KindBeginArray
}

// findMember returns the index in raw, the validated text of an object that
// starts at raw[at], of the value of its first member named name.
func (d *valueDecoder) findMember(raw []byte, at int, name string) (int, bool) {
	for i := rawSpace(raw, at+1); raw[i] != '}'; i = rawNext(raw, i) {
		nameEnd, esc := rawStringEnd(raw, i)
		n := d.unquote(raw[i:nameEnd], esc)
		i = rawSpace(raw, rawSpace(raw, nameEnd)+1) // past the colon
		if string(n) == name {
			return i, true
		}
		i = rawValueEnd(raw, i)
	}
	return 0, false
}

// findElem returns the index in raw, the validated text of an array that
// starts at raw[at], of its element at index idx.
func findElem(raw []byte, at int, idx int64) (int, bool) {
	i := rawSpace(raw, at+1)
	for j := int64(0); raw[i] != ']'; j++ {
		if j == idx {
			return i, true
		}
		i = rawNext(raw, rawValueEnd(raw, i))
	}
	return 0, false
}

// objectFilter applies the filter selector of segment i to an object. Members
// are visited in document order, which is one of the orders RFC 9535 Section
// 2.3.5.2 allows, since the order of the children of an object is not
// stipulated.
//
// The name of a member is copied to s.name, which decoding the candidate
// overwrites, and only made a string for the members that pass the filter.
func (s *streamer) objectFilter(i int, p *streamPlan, loc *location) bool {
	if !s.delim() {
		return false
	}
	simple := s.simpleTail(i, p)
	for s.dec.PeekKind() != jsontext.KindEndObject {
		tok, err := s.dec.ReadToken()
		if err != nil {
			return s.fail(err)
		}
		if s.final(i + 1) {
			if !s.filterRaw(p) {
				return false
			}
			continue
		}
		if loc != nil {
			s.name = append(s.name[:0], tok.String()...)
		}
		if simple && s.dec.PeekKind() == jsontext.KindBeginObject {
			v, err := s.filteredTail(i, p)
			if err != nil {
				return s.fail(err)
			}
			if v != nil {
				var cl *location
				if loc != nil {
					cl = loc.child(&s.locs, string(s.name))
				}
				if !s.emit(v, s.tailLoc(s.plans[i+1:], cl), s.prefix) {
					return false
				}
			}
			continue
		}
		v, err := s.candidate(p)
		if err != nil {
			return s.fail(err)
		}
		if !p.filter.expr.test(s.rest.root, v) {
			continue
		}
		var cl *location
		if loc != nil {
			cl = loc.child(&s.locs, string(s.name))
		}
		if !s.emit(v, cl, i+1) {
			return false
		}
	}
	return s.delim()
}

// arrayFilter applies the filter selector of segment i to an array. Elements
// are visited in array order, as RFC 9535 Section 2.3.5.2 requires.
func (s *streamer) arrayFilter(i int, p *streamPlan, loc *location) bool {
	if !s.delim() {
		return false
	}
	final := s.final(i + 1)
	simple := s.simpleTail(i, p)
	for j := 0; s.dec.PeekKind() != jsontext.KindEndArray; j++ {
		if final {
			if !s.filterRaw(p) {
				return false
			}
			continue
		}
		if simple && s.dec.PeekKind() == jsontext.KindBeginObject {
			v, err := s.filteredTail(i, p)
			if err != nil {
				return s.fail(err)
			}
			if v != nil && !s.emit(v, s.tailLoc(s.plans[i+1:], loc.elem(&s.locs, j)), s.prefix) {
				return false
			}
			continue
		}
		v, err := s.candidate(p)
		if err != nil {
			return s.fail(err)
		}
		if p.filter.expr.test(s.rest.root, v) && !s.emit(v, loc.elem(&s.locs, j), i+1) {
			return false
		}
	}
	return s.delim()
}

func (s *streamer) simpleTail(i int, p *streamPlan) bool {
	return p.simple != nil && p.proj != nil && i+1 < s.prefix &&
		s.plans[i+1].direct && s.plans[i+1].names != nil
}

func (s *streamer) filteredTail(i int, p *streamPlan) (*Value, error) {
	tested, out, err := s.vd.filterFields(s.dec, p.simple.name, s.plans[i+1].names[0], s.buffered)
	if err != nil || !p.simple.test(tested) {
		return nil, err
	}
	return evalSegments(out, s.segs[i+2:s.prefix]), nil
}

// filterFields decodes the observable fields but not their parent object.
// Repeated observable fields are still decoded for errors; only the first wins.
func (d *valueDecoder) filterFields(dec *jsontext.Decoder, testName, outName string, buffered bool) (*Value, *Value, error) {
	if buffered {
		raw, err := dec.ReadValue()
		if err != nil {
			return nil, nil, err
		}
		return d.rawFilterFields(raw, testName, outName)
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, nil, err
	}
	var tested, out *Value
	for dec.PeekKind() != jsontext.KindEndObject {
		raw, err := dec.ReadValue()
		if err != nil {
			return nil, nil, err
		}
		name := d.unquote(raw, true)
		test, keep := string(name) == testName, string(name) == outName
		if !test && !keep {
			if err := dec.SkipValue(); err != nil {
				return nil, nil, err
			}
			continue
		}
		v, err := d.value(dec)
		if err != nil {
			return nil, nil, err
		}
		if test && tested == nil {
			tested = v
		}
		if keep && out == nil {
			out = v
		}
	}
	_, err := dec.ReadToken()
	return tested, out, err
}

func (d *valueDecoder) rawFilterFields(raw []byte, testName, outName string) (*Value, *Value, error) {
	var tested, out *Value
	for i := rawSpace(raw, 1); raw[i] != '}'; i = rawNext(raw, i) {
		end, esc := rawStringEnd(raw, i)
		name := d.unquote(raw[i:end], esc)
		i = rawSpace(raw, rawSpace(raw, end)+1)
		test, keep := string(name) == testName, string(name) == outName
		if !test && !keep {
			i = rawValueEnd(raw, i)
			continue
		}
		v, end, err := d.rawValue(raw, i)
		if err != nil {
			return nil, nil, err
		}
		if test && tested == nil {
			tested = v
		}
		if keep && out == nil {
			out = v
		}
		i = end
	}
	return tested, out, nil
}

// filterRaw applies the filter of p to the next candidate, a result that is
// yielded as text if it passes (see final).
//
// The candidate is read as text, which the decoder validates with a byte
// scan, and the value the filter tests is then taken out of that text by
// valueDecoder.rawValue, which needs no validation and skips the members the
// filter does not observe (see streamPlan.testProj) by bytes. Decoding the
// text again with a jsontext.Decoder instead would cost about as much as
// decoding the candidate in the first place.
func (s *streamer) filterRaw(p *streamPlan) bool {
	raw, err := s.readRaw()
	if err != nil {
		return s.fail(err)
	}
	if p.simple != nil && raw[0] == '{' {
		v, _, err := s.vd.rawFilterFields(raw, p.simple.name, p.simple.name)
		if err != nil {
			return s.fail(err)
		}
		return !p.simple.test(v) || s.yieldText(raw)
	}
	var v *Value
	if p.testProj != nil && raw[0] == '{' {
		v, _, err = s.vd.rawObject(raw, 0, p.testProj)
	} else {
		v, _, err = s.vd.rawValue(raw, 0)
	}
	if err != nil {
		return s.fail(err)
	}
	if !p.filter.expr.test(s.rest.root, v) {
		return true
	}
	return s.yieldText(raw)
}

// rawSpace returns the index of the first byte of b from i on that is not
// JSON whitespace.
func rawSpace(b []byte, i int) int {
	for ; i < len(b); i++ {
		switch b[i] {
		case ' ', '\t', '\r', '\n':
		default:
			return i
		}
	}
	return i
}

// rawNext returns the index of the next element or member after a value of a
// container that ends at b[i], or of the end of the container: the comma
// between them and the whitespace around it are skipped.
func rawNext(b []byte, i int) int {
	if i = rawSpace(b, i); b[i] == ',' {
		i = rawSpace(b, i+1)
	}
	return i
}

// shortString is the number of bytes of a string that rawStringEnd scans
// byte by byte before falling back to IndexByte.
const shortString = 32

// rawStringEnd returns the index right after the validated JSON string that
// starts at b[i], and reports whether its content may differ from its text
// (see valueDecoder.unquote): it may when the string has an escape sequence,
// or a non-ASCII byte, which is invalid UTF-8 if the decoder allows that.
//
// Most strings are short, and a byte loop finds their end faster than the
// calls of IndexByte, which only pay off on longer strings. Those are
// reported as possibly different, which only costs unquote a check.
func rawStringEnd(b []byte, i int) (int, bool) {
	esc := false
	for j, n := i+1, min(len(b), i+1+shortString); j < n; j++ {
		switch c := b[j]; {
		case c == '"':
			return j + 1, esc
		case c == '\\':
			esc = true
			j++ // the escaped byte
		case c >= utf8.RuneSelf:
			esc = true
		}
	}
	for i++; ; {
		j := i + bytes.IndexByte(b[i:], '"')
		// The quote ends the string unless an odd number of backslashes
		// escapes it. The run cannot extend before i, which follows a quote.
		k := j
		for k > i && b[k-1] == '\\' {
			k--
		}
		if (j-k)%2 == 0 {
			return j + 1, true
		}
		i = j + 1
	}
}

// rawNumberEnd returns the index right after the validated JSON number that
// starts at b[i].
func rawNumberEnd(b []byte, i int) int {
	for ; i < len(b); i++ {
		switch c := b[i]; {
		case '0' <= c && c <= '9', c == '-', c == '+', c == '.', c == 'e', c == 'E':
		default:
			return i
		}
	}
	return i
}

// rawValueEnd returns the index right after the validated JSON value that
// starts at b[i], without decoding it.
func rawValueEnd(b []byte, i int) int {
	switch b[i] {
	case 'n', 't':
		return i + 4
	case 'f':
		return i + 5
	case '"':
		end, _ := rawStringEnd(b, i)
		return end
	case '[', '{':
		depth := 0
		for {
			switch b[i] {
			case '"':
				i, _ = rawStringEnd(b, i)
				continue
			case '[', '{':
				depth++
			case ']', '}':
				if depth--; depth == 0 {
					return i + 1
				}
			}
			i++
		}
	}
	return rawNumberEnd(b, i)
}

// candidate reads the next filter candidate. Candidates are objects in
// practice, and only the members the query can still observe need to be
// decoded; see projectableNames.
func (s *streamer) candidate(p *streamPlan) (*Value, error) {
	if p.proj != nil && s.dec.PeekKind() == jsontext.KindBeginObject {
		return s.vd.decodeObject(s.dec, p.proj, s.buffered)
	}
	return s.decode()
}

// objectNames applies the name selectors of segment i to an object. The first
// member with a given name is selected, like Value.Get.
//
// The results are those of the selectors in selector order, not in the order
// the members appear in the object (RFC 9535 Section 2.5.1.2): a member that a
// later selector matches before an earlier one is kept in b until the
// selectors before it are resolved, see emitPending.
func (s *streamer) objectNames(i int, p *streamPlan, loc *location) bool {
	if len(p.names) == 1 {
		return s.objectName(i, p.names[0], loc)
	}
	b := s.buf(i)
	b.reset(len(p.names), 0)
	if !s.delim() {
		return false
	}
	for s.dec.PeekKind() != jsontext.KindEndObject {
		tok, err := s.dec.ReadToken()
		if err != nil {
			return s.fail(err)
		}
		if b.next == len(p.names) {
			// Every selector is resolved: nothing left in the object can be
			// observed.
			if !s.skip() {
				return false
			}
			continue
		}
		var first, n int
		if p.nameKeys != nil {
			first, n = matchChain(p.nameLinks, b, p.nameKeys[tok.String()])
		} else {
			first, n = matchKey(p.names, b, tok.String())
		}
		switch {
		case n == 0:
			if !s.skip() {
				return false
			}
		case n == 1 && first == b.next:
			// This member is the next result in selector order, so it goes
			// through the rest of the query straight from the token stream.
			if !s.value(i+1, s.childLoc(loc, tok)) {
				return false
			}
			b.resolve(first)
		default:
			// A later selector matched before an earlier one, so the value is
			// kept until its turn comes. The member is read once even when
			// several selectors name it. The name is taken before reading,
			// which invalidates tok.
			name := tok.String()
			st, err := s.keepNext(i+1, loc.child(&s.locs, name))
			if err != nil {
				return s.fail(err)
			}
			p.keepName(b, name, first, st)
		}
		if !s.emitPending(i, b) {
			return false
		}
	}
	if !s.delim() {
		return false
	}
	b.resolveRest()
	return s.emitPending(i, b)
}

// objectName applies a single name selector, which is by far the common case.
func (s *streamer) objectName(i int, name string, loc *location) bool {
	if !s.delim() {
		return false
	}
	matched := false
	for s.dec.PeekKind() != jsontext.KindEndObject {
		tok, err := s.dec.ReadToken()
		if err != nil {
			return s.fail(err)
		}
		var ok bool
		if !matched && tok.String() == name {
			matched = true
			ok = s.value(i+1, loc.child(&s.locs, name))
		} else {
			ok = s.skip()
		}
		if !ok {
			return false
		}
	}
	return s.delim()
}

// arrayIndexes applies the index selectors of segment i to an array, in
// selector order (RFC 9535 Section 2.5.1.2). A negative index needs the length
// of the array, so the last elements are kept as raw text in a window until it
// ends, and only the ones that are selected are decoded.
func (s *streamer) arrayIndexes(i int, p *streamPlan, loc *location) bool {
	if len(p.indexes) == 1 && p.hold == 0 {
		idx := p.indexes[0]
		return s.arrayEach(i, loc, func(j int64) bool { return j == idx })
	}
	b := s.buf(i)
	b.reset(len(p.indexes), p.hold)
	if !s.delim() {
		return false
	}
	var j int64
	for s.dec.PeekKind() != jsontext.KindEndArray {
		var first, n int
		if p.indexKeys != nil && b.next < len(p.indexes) {
			first, n = matchChain(p.indexLinks, b, p.indexKeys[j])
		} else {
			first, n = matchKey(p.indexes, b, j)
		}
		switch {
		case p.hold > 0:
			// The element may be one of the last ones that a negative index
			// reaches, so its text is kept whether or not a selector matched.
			raw, err := s.rawPush(b, j)
			if err != nil {
				return s.fail(err)
			}
			if n > 0 {
				st, err := s.windowed(i+1, raw, loc.elem(&s.locs, int(j)))
				if err != nil {
					return s.fail(err)
				}
				if st.raw != nil {
					// The slot may be reused before the turn of the element.
					st.raw = s.keepRaw(st.raw)
				}
				p.keepIndex(b, j, first, st)
			}
		case n == 0:
			if !s.skip() {
				return false
			}
		case n == 1 && first == b.next:
			if !s.value(i+1, loc.elem(&s.locs, int(j))) {
				return false
			}
			b.resolve(first)
		default:
			// A later selector matched before an earlier one.
			st, err := s.keepNext(i+1, loc.elem(&s.locs, int(j)))
			if err != nil {
				return s.fail(err)
			}
			p.keepIndex(b, j, first, st)
		}
		j++
		if !s.emitPending(i, b) {
			return false
		}
	}
	if !s.delim() {
		return false
	}
	// Resolve the negative indexes against the length of the array.
	for k := b.next; k < len(p.indexes); k++ {
		if idx := p.indexes[k]; !b.sels[k].done && idx < 0 {
			if at := j + idx; at >= 0 {
				// No slot is reused before these are emitted below.
				st, err := s.windowed(i+1, b.rawAt(at), loc.elem(&s.locs, int(at)))
				if err != nil {
					return s.fail(err)
				}
				if p.indexKeys != nil {
					keepChain(p.indexLinks, b, p.indexKeys[idx], st)
				} else {
					b.sels[k] = st
				}
			}
		}
	}
	b.resolveRest()
	return s.emitPending(i, b)
}

// arraySlice applies the slice selector of segment i to an array.
func (s *streamer) arraySlice(i int, p *streamPlan, loc *location) bool {
	if p.hold == 0 {
		return s.arrayEach(i, loc, func(j int64) bool { return inSlice(p.slice, j) })
	}
	b := s.buf(i)
	b.reset(0, p.hold)
	if !s.delim() {
		return false
	}
	var j int64
	if p.resolveAtEnd {
		// A negative start: the selected elements are among the last ones,
		// and which of them depends on the length of the array. Their text is
		// kept, and only the selected ones are decoded once the array ends.
		for ; s.dec.PeekKind() != jsontext.KindEndArray; j++ {
			if _, err := s.rawPush(b, j); err != nil {
				return s.fail(err)
			}
		}
		if !s.delim() {
			return false
		}
		lower, upper := p.slice.bounds(j)
		final := s.final(i + 1)
		for k := lower; k < upper; k += p.slice.step {
			if final {
				if !s.yieldText(b.rawAt(k)) {
					return false
				}
				continue
			}
			st, err := s.windowed(i+1, b.rawAt(k), loc.elem(&s.locs, int(k)))
			if err != nil {
				return s.fail(err)
			}
			if st.v != nil && !s.emit(st.v, st.loc, s.keptIndex(i+1)) {
				return false
			}
		}
		return true
	}
	if s.final(i + 1) {
		// A negative end whose results are yielded as text: the window keeps
		// the text of the elements on the step, like the one of a negative
		// start, and an element is yielded once enough elements follow it,
		// before its slot is reused. Elements off the step leave an empty slot.
		for ; s.dec.PeekKind() != jsontext.KindEndArray; j++ {
			if ej := j - p.hold; ej >= 0 && inSliceFrom(p.slice, ej) {
				if !s.yieldText(b.rawAt(ej)) {
					return false
				}
			}
			if !inSliceFrom(p.slice, j) {
				if !s.skip() {
					return false
				}
				b.rawPush(j, nil, false)
			} else if _, err := s.rawPush(b, j); err != nil {
				return s.fail(err)
			}
		}
		return s.delim()
	}
	// A negative end: an element on the step is selected once enough elements
	// follow it, so most of the window are results and it is kept decoded.
	// Elements off the step are skipped and leave an empty slot.
	next := s.keptIndex(i + 1)
	for ; s.dec.PeekKind() != jsontext.KindEndArray; j++ {
		var v *Value
		if inSliceFrom(p.slice, j) {
			var err error
			if next != i+1 {
				raw, readErr := s.readRaw()
				if readErr != nil {
					return s.fail(readErr)
				}
				if at, ok := s.vd.findTail(raw, s.plans[i+1:]); ok {
					v, _, err = s.vd.rawValue(raw, at)
				}
			} else {
				v, err = s.vd.decodeShared(s.dec)
			}
			if err != nil {
				return s.fail(err)
			}
		} else if !s.skip() {
			return false
		}
		if old, ej := b.ringPush(j, v); old != nil {
			cl := loc.elem(&s.locs, int(ej))
			if next != i+1 {
				cl = s.tailLoc(s.plans[i+1:], cl)
			}
			if !s.emit(old, cl, next) {
				return false
			}
		}
	}
	// The elements still in the window are the last ones of the array and
	// are excluded by the negative end.
	return s.delim()
}

// inSlice reports whether index j is selected by a slice with a positive
// step and non-negative bounds.
func inSlice(s *sliceSelector, j int64) bool {
	return inSliceFrom(s, j) && !(s.hasEnd && j >= s.end)
}

// inSliceFrom reports whether index j is selected by a slice with a positive
// step whose end is negative, i.e. one that selects every j that has enough
// elements after it.
func inSliceFrom(s *sliceSelector, j int64) bool {
	var start int64
	if s.hasStart {
		start = s.start
	}
	return j >= start && (j-start)%s.step == 0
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
	names := filterNames(f)
	if names == nil {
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

// filterNames returns the members of a candidate that f observes, or nil if
// it observes the candidate as a whole; see projectableNames.
func filterNames(f *filterSelector) map[string]struct{} {
	names := make(map[string]struct{}, 2)
	if !collectExprNames(f.expr, names) {
		return nil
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
