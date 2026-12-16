package jsonpath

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
	mode streamMode
	// names and indexes hold the key selectors of a streamNames segment, in
	// selector order. Names select object members and indexes select array
	// elements: a segment with both selects by name on an object and by index
	// on an array.
	names   keySet[string]
	indexes keySet[int64]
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

// keySet holds the keys of a segment that selects children by key: object
// member names or array indexes. The keys are in selector order.
//
// A long key list is indexed: heads maps a key to the selector index plus one,
// links chains the selectors that select the same key, and zero marks the end
// of a chain. Short lists are scanned instead, which is faster than building a
// map for them.
type keySet[K comparable] struct {
	keys  []K
	heads map[K]int
	links []int
}

// streamKeyThreshold is the length from which a keySet is indexed.
const streamKeyThreshold = 16

// newKeySet returns the keySet of keys, indexed if there are enough of them.
func newKeySet[K comparable](keys []K) keySet[K] {
	k := keySet[K]{keys: keys}
	if len(keys) <= streamKeyThreshold {
		return k
	}
	k.heads = make(map[K]int, len(keys))
	k.links = make([]int, len(keys))
	for i := len(keys) - 1; i >= 0; i-- {
		k.links[i] = k.heads[keys[i]]
		k.heads[keys[i]] = i + 1
	}
	return k
}

// planFor returns the plan that evaluates s on the token stream, and reports
// whether s can be streamed at all.
func planFor(s *segment, segs []*segment, i int) (streamPlan, bool) {
	if s.descendant {
		return streamPlan{}, false
	}
	return selectorPlan(s, segs, i)
}

// bytePlanFor returns the plan that evaluates s in byteEvaluator, including
// descendant segments. Its selector capabilities are the same as planFor's;
// only the descendant flag is handled by the evaluator itself.
func bytePlanFor(s *segment, segs []*segment, i int) (streamPlan, bool) {
	return selectorPlan(s, segs, i)
}

// selectorPlan returns how the selectors of s select children. s.descendant is
// handled by the caller: the streamer refuses it, while byteEvaluator applies
// the same selector plan at every node of the descendant subtree.
func selectorPlan(s *segment, segs []*segment, i int) (streamPlan, bool) {
	if len(s.selectors) > 1 {
		return keyedPlan(s.selectors)
	}
	switch sel := s.selectors[0].(type) {
	case *nameSelector, *indexSelector:
		return keyedPlan(s.selectors)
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

// keyedPlan returns the plan of a segment that selects children by name or
// index, and reports whether all of its selectors are of those kinds. A
// wildcard, slice or filter would be able to select a child that another
// selector selects too, and the copy would have to be kept to be emitted again
// in selector order.
func keyedPlan(selectors []selector) (streamPlan, bool) {
	p := streamPlan{mode: streamNames}
	var names []string
	var indexes []int64
	for _, sel := range selectors {
		switch sel := sel.(type) {
		case *nameSelector:
			names = append(names, sel.name)
		case *indexSelector:
			indexes = append(indexes, sel.index)
			if sel.index < 0 {
				p.hold = max(p.hold, -sel.index)
			}
		default:
			return streamPlan{}, false
		}
	}
	p.names, p.indexes = newKeySet(names), newKeySet(indexes)
	return p, true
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
