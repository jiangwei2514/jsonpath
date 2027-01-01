package jsonpath

// Execution planning is split into two layers:
//
//   - segmentPlan is backend-neutral. It records the compiled selector facts
//     that every evaluator needs: selection mode, key sets, length-dependent
//     windows, filter predicates and what a filter may project away.
//   - pathPlan holds the shared segmentPlans plus compact execution metadata:
//     the ordinary token prefix and its optional specialized boundary, byte
//     dispatch eligibility, and the singular tail shared by both evaluators.
//
// This keeps selector semantics in one place while letting the memory walker,
// token streamer and byte evaluator remain specialized for their input model.

// planMode is how a segment selects children. It is backend-neutral.
type planMode uint8

const (
	selectNames planMode = iota
	selectWildcard
	selectFilter
	selectSlice
	selectUnsupported // no compiled selector plan; use the walker
)

// tailPlan describes a trailing singular tail that can be followed directly in
// validated raw text without decoding the whole kept value. startPlusOne is
// the first segment of the tail plus one, and end is the first segment after
// it. Encoding start+1 makes the zero value mean no tail and lets activeAt be a
// single comparison; callers only pass non-negative segment indices.
type tailPlan struct {
	startPlusOne uint32
	end          uint32
}

func (t tailPlan) activeAt(i int) bool {
	return uint32(i)+1 == t.startPlusOne
}

// segmentPlan is the compiled, backend-neutral form of one segment's
// selectors. Token and byte execution both consume this representation.
type segmentPlan struct {
	mode planMode
	// resolveAtEnd is set for a slice whose start is negative: its first
	// selected index depends on the length of the array, so the window is
	// resolved when the array ends.
	resolveAtEnd bool
	// tempPred reports that the filter expression cannot call a custom
	// function or cache candidate text, so its candidate may be decoded into
	// the reusable checkpointable result arena and rolled back on a miss.
	tempPred bool
	// descNameOnly selects the terminal named descendant executor without
	// allocating a separate plan. The member name is already in names.
	descNameOnly bool
	// rootInputs is the number of distinct sibling fields needed by the
	// token root filter, or zero if this optimization does not apply.
	rootInputs int32
	// The token-only descendant executor lives at the prefix boundary
	// without growing Path.
	descendant *descendantPlan
	// root is the root projection shared by both executors on segment zero.
	root *filterPlan
	// names and indexes hold the key selectors of a selectNames segment, in
	// selector order. Names select object members and indexes select array
	// elements: a segment with both selects by name on an object and by index
	// on an array.
	names   keySet[string]
	indexes keySet[int64]
	// hold is the number of trailing array elements that must be kept before
	// the length of the array is known: the largest -index over the index
	// selectors, or the window a negative slice bound needs.
	hold   int64
	slice  *sliceSelector
	filter *filterSelector
	simple *streamPredicate
	// fp holds the compiled raw predicate and nested member projection of a
	// filter segment, or nil when the filter has no compiled plan.
	fp *filterPlan
}

// keySet holds the keys of a segment that selects children by key: object
// member names or array indexes. The keys are in selector order.
//
// A long key list is indexed: index (when non-nil) maps a key to the selector
// index plus one and chains the selectors that select the same key. Short lists
// are scanned instead, which is faster than building a map for them.
type keySet[K comparable] struct {
	keys  []K
	index *keyIndex[K]
}

// keyIndex chains the selectors of a long keySet that select the same key:
// heads maps a key to the selector index plus one, links chains them, and zero
// marks the end of a chain.
type keyIndex[K comparable] struct {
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
	idx := &keyIndex[K]{
		heads: make(map[K]int, len(keys)),
		links: make([]int, len(keys)),
	}
	for i := len(keys) - 1; i >= 0; i-- {
		idx.links[i] = idx.heads[keys[i]]
		idx.heads[keys[i]] = i + 1
	}
	k.index = idx
	return k
}

// pathPlan packs its execution metadata to keep Path small: parse performance
// is sensitive to its size, while the segment slice accounts for most of the
// state. Prefixes and tail starts beyond 31 bits are not streamed or byte-evaluated;
// the in-memory walker still evaluates every segment correctly.
const (
	planByteEnabled  = uint32(1) << 31
	planPrefixMask   = planByteEnabled - 1
	planSegmentLimit = int(planPrefixMask)
)

type pathPlan struct {
	segments []segmentPlan
	// prefix holds the token-stream prefix length in its low 31 bits and the
	// byte-evaluator capability in its high bit.
	prefix uint32
	// tailStartPlusOne is the direct singular-tail start plus one, or zero
	// when there is no direct tail. Its end is always the stream prefix.
	tailStartPlusOne uint32
}

func (p *pathPlan) streamPrefix() int {
	return int(p.prefix & planPrefixMask)
}

func (p *pathPlan) byteEnabled() bool {
	return p.prefix&planByteEnabled != 0
}

func (p *pathPlan) keptTail() tailPlan {
	if p.tailStartPlusOne == 0 {
		return tailPlan{}
	}
	return tailPlan{
		startPlusOne: p.tailStartPlusOne,
		end:          p.prefix & planPrefixMask,
	}
}

// disableByte changes dispatch only. A Reader or Decoder can still use
// the planned token prefix and boundary on the same Path.
func (p *pathPlan) disableByte() {
	p.prefix &^= planByteEnabled
}

// classifySegment reports the shared selector mode and whether the byte
// evaluator can run the segment. Token prefix execution uses the mode only,
// and stops at descendants; large indexes can still stream on 32-bit Go.
func classifySegment(s *segment) (planMode, bool) {
	if len(s.selectors) > 1 {
		byteOK := true
		for _, sel := range s.selectors {
			switch sel := sel.(type) {
			case *nameSelector:
			case *indexSelector:
				byteOK = byteOK && int64(int(sel.index)) == sel.index
			default:
				// A wildcard, slice or filter could select the same child
				// as another selector. Leave ordering and duplicates to the walker.
				return selectUnsupported, false
			}
		}
		return selectNames, byteOK
	}
	switch sel := s.selectors[0].(type) {
	case *nameSelector:
		return selectNames, true
	case *indexSelector:
		return selectNames, int64(int(sel.index)) == sel.index
	case wildcardSelector:
		return selectWildcard, !s.descendant
	case *filterSelector:
		return selectFilter, !s.descendant
	case *sliceSelector:
		if sel.step > 0 {
			return selectSlice, !s.descendant
		}
	}
	return selectUnsupported, false
}

// compileSegmentPlan materializes selector state for a segment classified as
// supported. Filter planning also inspects the suffix after the segment.
func compileSegmentPlan(s *segment, mode planMode, suffix []*segment) segmentPlan {
	switch mode {
	case selectNames:
		return keyedPlan(s.selectors)
	case selectWildcard:
		return segmentPlan{mode: mode}
	case selectFilter:
		sel := s.selectors[0].(*filterSelector)
		simple := simplePredicate(sel.expr)
		fp := newFilterPlan(sel.expr, simple, suffix)
		return segmentPlan{
			mode:     mode,
			filter:   sel,
			simple:   simple,
			tempPred: !exprBlocksTemp(sel.expr),
			fp:       fp,
		}
	case selectSlice:
		sel := s.selectors[0].(*sliceSelector)
		p := segmentPlan{mode: mode, slice: sel}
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
		return p
	}
	panic("jsonpath: cannot compile unsupported segment")
}

// keyedPlan returns the plan for a segment already classified as selecting
// only by name or index.
func keyedPlan(selectors []selector) segmentPlan {
	p := segmentPlan{mode: selectNames}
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
		}
	}
	p.names, p.indexes = newKeySet(names), newKeySet(indexes)
	return p
}

// planCoverage computes the ordinary token prefix and whether the whole query
// can use compiled direct plans. These decisions use the same selector facts,
// but a token prefix can survive an unsupported byte segment.
func planCoverage(q *query, root *filterPlan) (prefix int, full bool) {
	segs := q.segments
	prefixOpen := root == nil
	full = !q.relative && len(segs) <= planSegmentLimit && (root == nil || root.valid)
	for i, s := range segs {
		if !prefixOpen && !full {
			break
		}
		mode, byteOK := classifySegment(s)
		prefixOpen = prefixOpen && i < planSegmentLimit && !s.descendant && mode != selectUnsupported
		if prefixOpen {
			prefix = i + 1
		}
		full = full && byteOK
	}
	return prefix, full
}

// compileTokenBoundary chooses a token executor where the ordinary prefix
// ends. These executors are still scoped to queries with direct plans for all
// segments: letting them accept new fallback suffixes could change when errors
// and matches appear. This is a planning restriction, not a byte dispatch
// requirement. Buffered FromJSON continues to use the walker at the boundary.
func compileTokenBoundary(segs []*segment, plans []segmentPlan, prefix int) {
	if prefix >= len(plans) || len(plans) != len(segs) {
		return
	}
	if root := plans[0].root; root != nil {
		plans[0].rootInputs = planRootFilter(segs, plans, root)
	} else if segs[prefix].descendant {
		if plan, ok := planDescendant(segs[prefix:]); ok {
			if plan.kind == descName {
				plans[prefix].descNameOnly = true
			} else {
				// Taking &plan would make it escape even on the descName path.
				// Copy here so only the branch that stores a plan allocates.
				copy := plan
				plans[prefix].descendant = &copy
			}
		}
	}
}

// compilePathPlan builds the shared semantic plans and execution metadata. The
// direct tail is shared by both evaluators and is deliberately limited to the
// streamable prefix: inside a descendant segment it would need a separate
// descendant-tree implementation, so it is not planned there.
func compilePathPlan(q *query, root *filterPlan) pathPlan {
	segs := q.segments
	if len(segs) == 0 {
		return pathPlan{}
	}
	prefix, full := planCoverage(q, root)
	count := prefix
	if full {
		count = len(segs)
	}
	var plans []segmentPlan
	if count > 0 {
		plans = make([]segmentPlan, count)
		for i, s := range segs[:count] {
			mode, _ := classifySegment(s)
			plans[i] = compileSegmentPlan(s, mode, segs[i+1:])
		}
		plans[0].root = root
		compileTokenBoundary(segs, plans, prefix)
	}

	// Compile the trailing static chain within the streamable prefix. A chain
	// that covers the whole prefix or starts at segment zero is not a separate
	// kept-value tail.
	var tailStartPlusOne uint32
	if prefix > 0 {
		if k := staticTail(segs[:prefix]); k != 0 && k != prefix {
			tailStartPlusOne = uint32(k + 1)
			// Fuse the filter predicate with the static result tail: the same
			// candidate scan extracts both the predicate fields and the result
			// path. A result path is only built when the whole tail stays within
			// the streamable prefix; segment i must be the filter right before it.
			if fp := plans[k-1].fp; fp != nil && fp.hasRaw {
				if first, _ := staticStep(segs[k]); first.index == locNameIndex {
					fp.result = int(fp.addStatic(0, segs[k:prefix]))
				}
			}
		}
	}

	packedPrefix := uint32(prefix)
	if full {
		packedPrefix |= planByteEnabled
	}
	return pathPlan{
		segments:         plans,
		prefix:           packedPrefix,
		tailStartPlusOne: tailStartPlusOne,
	}
}

// streamedSegments reports how many leading segments of the query are
// evaluated directly by the ordinary token prefix, and the total number of
// segments. A specialized boundary executor may run after the prefix;
// otherwise the remaining segments use the walker. This is internal: the
// split is an implementation detail that may change between versions.
func (p *Path) streamedSegments() (streamed, total int) {
	return p.plan.streamPrefix(), len(p.q.segments)
}
