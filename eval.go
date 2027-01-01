package jsonpath

import (
	"encoding/json/jsontext"
	"regexp"
)

// This file contains the compiled representation of a JSONPath query and its
// evaluation semantics (RFC 9535 Section 2).

// query is a jsonpath-query ($...) or a rel-query (@...).
type query struct {
	segments []*segment
	// loc holds the parse-time location built once by the parser (see
	// staticLocations). When prefixLen is zero it is the location of the node q
	// selects if every segment of q has a path known at parse time (see
	// staticStep), and nil otherwise. When prefixLen is positive it is the
	// location of the leading static segments, and nil is impossible. It is
	// always nil for a rel-query, whose path depends on the node it is evaluated
	// at.
	loc *location
	// prefixLen is the number of leading segments of an absolute query whose
	// path is known at parse time when q is not entirely made of them. collect
	// evaluates them directly when paths are tracked, so that they cost neither
	// a location nor a walker step.
	prefixLen int
	// tail is the index of the first of the trailing segments of q for which
	// staticStep holds, computed once by the parser for the byte evaluator.
	tail uint32
	// relative reports that q starts at the current node instead of the root.
	relative bool
	// lazy reports that the locations of the nodes are created when a node is
	// emitted instead of when it is visited; see walker.lazy. It is set when a
	// segment of q is a descendant segment.
	lazy bool
	// singular reports whether q is a singular query, as computed once by
	// the parser (see isSingularQuery).
	singular bool
}

// staticLoc returns the parse-time location of the node q selects when every
// segment of q has a path known at parse time, or nil otherwise.
func (q *query) staticLoc() *location {
	if q.prefixLen == 0 {
		return q.loc
	}
	return nil
}

// prefixLoc returns the parse-time location of the leading static segments when
// q is not wholly static, or nil otherwise.
func (q *query) prefixLoc() *location {
	if q.prefixLen > 0 {
		return q.loc
	}
	return nil
}

// isSingularQuery reports whether a query made of segs is a singular query
// (RFC 9535 Section 2.3.5.1).
func isSingularQuery(segs []*segment) bool {
	for _, s := range segs {
		if s.descendant || s.bracketSpace || len(s.selectors) != 1 {
			return false
		}
		switch s.selectors[0].(type) {
		case *nameSelector, *indexSelector:
		default:
			return false
		}
	}
	return true
}

// isSingular reports whether q is a singular query (RFC 9535 Section 2.3.5.1).
func (q *query) isSingular() bool { return q.singular }

// start returns the value q is applied to: the root, or cur for a rel-query.
func (q *query) start(root, cur *Value) *Value {
	if q.relative {
		return cur
	}
	return root
}

// collect evaluates q and returns all the resulting nodes.
func (q *query) collect(root, cur *Value, loc *location) []Node {
	if len(q.segments) == 0 {
		return []Node{{Value: q.start(root, cur), loc: loc}}
	}
	if static := q.staticLoc(); static != nil && loc != nil {
		// The path of the node is known at parse time, and q is singular, so
		// evaluating it directly finds the node without a walker and without
		// allocating a location per segment. loc is non-nil only when paths
		// are tracked, and then an absolute query starts at the root, which is
		// the node q.loc is relative to.
		if v := q.evalSingular(root, cur); v != nil {
			return []Node{{Value: v, loc: static}}
		}
		return nil
	}
	w := walker{root: root, segs: q.segments, lazy: q.lazy}
	w.out.initial = minNodesCap
	start := q.start(root, cur)
	if q.prefixLen > 0 && loc != nil {
		// As above, a non-nil loc means an absolute query at the root: the
		// leading segments whose path is known at parse time are evaluated
		// directly, and the walk starts below them with their location.
		if start = evalSegments(start, q.segments[:q.prefixLen]); start == nil {
			return nil
		}
		w.segs = q.segments[q.prefixLen:]
		loc = q.prefixLoc()
	}
	w.start(loc)
	w.walk(0, start)
	return w.out.finish()
}

// collectValues is like collect but returns only the values of the resulting
// nodes, without building an intermediate nodelist.
func (q *query) collectValues(root, cur *Value, limit int) []*Value {
	if len(q.segments) == 0 {
		return []*Value{q.start(root, cur)}
	}
	if q.singular {
		if v := q.evalSingular(root, cur); v != nil {
			return []*Value{v}
		}
		return nil
	}
	w := walker{root: root, segs: q.segments, limit: limit, mode: collectValueNodes}
	w.walk(0, q.start(root, cur))
	return w.vals.finish()
}

// firstValue evaluates q until it finds limit nodes, which must be at least 1,
// and returns the value of the first one and the number of nodes found. Unlike
// collectValues it builds no slice, which is what value(), Results.One and
// Results.First need: they only look at the first node and at whether there is
// a second one.
func (q *query) firstValue(root, cur *Value, limit int) (*Value, int) {
	if q.singular {
		if v := q.evalSingular(root, cur); v != nil {
			return v, 1
		}
		return nil, 0
	}
	w := walker{root: root, segs: q.segments, limit: limit, mode: firstValues}
	w.walk(0, q.start(root, cur))
	return w.first, w.count
}

// firstNode is like firstValue but returns the first node with its location.
// q must be an absolute query evaluated at root.
//
// The walk tracks locations as collect does: eagerly, unless q has a
// descendant segment. Building them only for the first result would save the
// locations of the other visited nodes, but without a descendant segment a
// walk visits few nodes that are not results, and the frame stack that lazy
// tracking pushes on every step costs more than the locations it saves.
func (q *query) firstNode(root *Value, limit int) (Node, int) {
	if len(q.segments) == 0 {
		return Node{Value: root, loc: rootLocation}, 1
	}
	if static := q.staticLoc(); static != nil {
		if v := q.evalSingular(root, root); v != nil {
			return Node{Value: v, loc: static}, 1
		}
		return Node{}, 0
	}
	w := walker{root: root, segs: q.segments, lazy: q.lazy, limit: limit, mode: firstNodes}
	start, loc := root, rootLocation
	if q.prefixLen > 0 {
		if start = evalSegments(root, q.segments[:q.prefixLen]); start == nil {
			return Node{}, 0
		}
		w.segs = q.segments[q.prefixLen:]
		loc = q.prefixLoc()
	}
	w.start(loc)
	w.walk(0, start)
	return Node{Value: w.first, loc: w.firstLoc}, w.count
}

// exists reports whether q selects at least one node. Evaluation stops at the
// first one, and no nodelist is built.
func (q *query) exists(root, cur *Value) bool {
	if len(q.segments) == 0 {
		return true
	}
	w := walker{root: root, segs: q.segments, mode: stopAtFirst}
	w.walk(0, q.start(root, cur))
	return w.found
}

// countNodes returns the number of nodes q selects.
func (q *query) countNodes(root, cur *Value) int {
	if len(q.segments) == 0 {
		return 1
	}
	w := walker{root: root, segs: q.segments, mode: countOnly}
	w.walk(0, q.start(root, cur))
	return w.count
}

// walker evaluates segments depth-first: each node selected by segment i
// goes through segments i+1, i+2, ... before segment i selects the next node.
//
// A segment applied to a nodelist yields the concatenation of its results on
// each node (RFC 9535 Section 2.1.2), so this produces the same nodes in the
// same order as applying each segment to the whole output of the previous
// one. It avoids materializing intermediate nodelists, and evaluation can
// stop as soon as enough results are found.
//
// When the walk starts with a location (see start), the walker also builds the
// paths of the nodes it emits: either a location per visited node, or, for a
// query with a descendant segment, a location per step of the paths of the
// results (see lazy).
type walker struct {
	root *Value // used by absolute queries inside filters
	segs []*segment
	// cur is the location of the node being visited when track is
	// trackEager: the locations are created as the nodes are visited, which
	// is what a query without a descendant segment wants, since every node it
	// visits may be a result.
	cur *location
	// frames is the path from the start node down to the node being visited
	// when track is trackLazy (see frame). Its backing array is kept across
	// calls to start, so that a walker that is started once per streamed
	// value does not allocate a stack each time.
	frames []frame
	// locs allocates the locations of the nodes.
	locs locArena
	// stream receives continuation results without allocating a bound method.
	stream *streamer
	// yield receives the result nodes for FromValue iteration.
	yield func(Node) bool
	out   sliceBuilder[Node]
	vals  sliceBuilder[*Value]
	limit int    // stop after this many results (0 means no limit)
	count int    // number of result nodes (countOnly, firstValues, firstNodes)
	first *Value // value of the first result node (firstValues, firstNodes)
	// firstLoc is the location of the first result node (firstNodes).
	firstLoc *location

	// Pack these together to keep a standalone continuation in its size class.
	mode  walkMode
	found bool // a result node was reached (stopAtFirst)
	// track is set by start and is trackNone unless locations are requested.
	track trackMode
	// lazy defers building locations until emission for descendant queries,
	// which can visit many more nodes than they select. A tracked walk that
	// reaches segment.descend is always in trackLazy mode.
	lazy bool
}

// frame is one step of the path of the node being visited: the name of the
// member, or the index of the element, that leads from the node of the previous
// frame to the node of this one. The frames of a walker form a stack, from the
// start node down to the node being visited.
//
// loc is created the first time the path of the frame's node is needed, and is
// then shared by every result below it, so the locations a query allocates are
// those of the paths of its results, not those of the nodes it visits.
type frame struct {
	loc    *location
	name   string
	index  int
	isName bool
}

// trackMode is how a walker builds the locations of the nodes it emits.
type trackMode uint8

const (
	trackNone  trackMode = iota // no location is built
	trackEager                  // a location per visited node, in walker.cur
	trackLazy                   // a frame per visited node, in walker.frames
)

// start sets the node the walk starts at, whose location is loc. A nil location
// means that the paths are not tracked, and then no frame is pushed at all.
//
// The backing array of the frame stack is kept: a walker that is started again,
// such as the streamer's walker started once per streamed value, reuses it. The
// frames above the first one are always pushed before they are read, so the
// stale ones left by a previous walk are never seen.
func (w *walker) start(loc *location) {
	w.cur, w.frames = nil, w.frames[:0]
	switch {
	case loc == nil:
		w.track = trackNone
	case w.lazy:
		w.track = trackLazy
		if w.frames == nil {
			// A frame stack grown from nil reallocates at every power of
			// two, which costs a query that emits a single node more than
			// the locations of its path.
			w.frames = make([]frame, 0, minFrames)
		}
		w.frames = append(w.frames, frame{loc: loc})
	default:
		w.track = trackEager
		w.cur = loc
	}
}

// tracked reports whether the walk builds the locations of the nodes it emits.
//
// Selectors branch on it and call walk directly when it is false, so that the
// walks that track nothing, such as Path.Values, keep exactly the call depth
// they have always had: they run once per visited node of every query.
func (w *walker) tracked() bool { return w.track != trackNone }

// walkStep walks v, the child the frame f leads to, through segments i, i+1,
// ... It must only be called when the walk is tracked.
func (w *walker) walkStep(i int, v *Value, f frame) bool {
	if w.track == trackLazy {
		w.frames = append(w.frames, f)
		ok := w.walk(i, v)
		w.frames = w.frames[:len(w.frames)-1]
		return ok
	}
	prev := w.cur
	if f.isName {
		w.cur = prev.child(&w.locs, f.name)
	} else {
		w.cur = prev.elem(&w.locs, f.index)
	}
	ok := w.walk(i, v)
	w.cur = prev
	return ok
}

// loc returns the location of the node being visited. It returns nil when the
// paths are not tracked, and, in lazy mode, creates the locations of the steps
// that follow the nearest frame that already has one. The first frame always
// has one (see start), so the search below stops there at the latest.
func (w *walker) loc() *location {
	if w.track != trackLazy {
		return w.cur
	}
	k := len(w.frames) - 1
	for k > 0 && w.frames[k].loc == nil {
		k--
	}
	l := w.frames[k].loc
	for k++; k < len(w.frames); k++ {
		f := &w.frames[k]
		if f.isName {
			l = l.child(&w.locs, f.name)
		} else {
			l = l.elem(&w.locs, f.index)
		}
		f.loc = l
	}
	return l
}

// walkMode selects what a walker does with the nodes it reaches. The zero
// value appends them to the result nodelist.
type walkMode uint8

const (
	collectNodes      walkMode = iota // append nodes to out
	collectValueNodes                 // append values to vals, skipping the nodelist
	stopAtFirst                       // report that a node was reached, then stop
	countOnly                         // count the nodes
	firstValues                       // keep the first value, count up to limit
	firstNodes                        // keep the first value and location, count up to limit
	streamNodes                       // emit to a stream or its blocked descendant queue
)

// walk visits v, the node at the top of the frame stack, through segments i,
// i+1, ... It reports whether to continue.
//
// Result nodes are stored inline rather than in a helper: everything here runs
// once per result node, and an extra call costs more than the switch on the
// mode, which the compiler turns into a jump table.
func (w *walker) walk(i int, v *Value) bool {
	if i < len(w.segs) {
		return w.segs[i].apply(w, i, v)
	}
	if w.yield != nil {
		return w.yield(Node{Value: v, loc: w.loc()})
	}
	switch w.mode {
	case collectValueNodes:
		w.vals.add(v)
		return w.limit == 0 || w.vals.len() < w.limit
	case stopAtFirst:
		w.found = true
		return false
	case countOnly:
		w.count++
		return true
	case firstValues:
		if w.count == 0 {
			w.first = v
		}
		w.count++
		return w.count < w.limit
	case firstNodes:
		if w.count == 0 {
			w.first, w.firstLoc = v, w.loc()
		}
		w.count++
		return w.count < w.limit
	case streamNodes:
		n := Node{Value: v, loc: w.loc()}
		s := w.stream
		if q := s.rest.pending; q != nil {
			q.add(n)
			return true
		}
		return s.yieldNode(n)
	}
	w.out.add(Node{Value: v, loc: w.loc()})
	return w.limit == 0 || w.out.len() < w.limit
}

// minNodesCap is the capacity of the nodelist a walker allocates for its
// first result node.
const minNodesCap = 4

// minFrames is the capacity of the frame stack a lazy walker allocates when it
// starts, which covers the depth of most documents.
const minFrames = 8

// evalSingular evaluates a singular query, returning nil for Nothing.
func (q *query) evalSingular(root, cur *Value) *Value {
	return evalSegments(q.start(root, cur), q.segments)
}

// evalSegments applies segs, which must each be made of a single name selector
// or index selector, to v, returning nil for Nothing.
func evalSegments(v *Value, segs []*segment) *Value {
	for _, seg := range segs {
		switch s := seg.selectors[0].(type) {
		case *nameSelector:
			v = v.Get(s.name)
		case *indexSelector:
			j, ok := arrayIndex(v, s.index)
			if !ok {
				return nil
			}
			v = v.arr()[j]
		}
		if v == nil {
			return nil
		}
	}
	return v
}

// segment is a child segment or a descendant segment.
type segment struct {
	descendant   bool
	bracketSpace bool
	selectors    []selector
}

// apply applies segment i (s) to v and passes each selected node on to
// segment i+1. It reports whether to continue.
func (s *segment) apply(w *walker, i int, v *Value) bool {
	if s.descendant {
		return s.descend(w, i, v)
	}
	return s.selectAll(w, i, v)
}

// selectAll applies the selectors of segment i (s) to v in order, so that the
// nodes are produced in selector order (RFC 9535 Section 2.5.1.2).
//
// Selectors are dispatched with a type switch rather than an interface call
// so that escape analysis can keep the walker on the stack: passing it to an
// interface method would move every walker, one per evaluated query, to the
// heap. The switch must list every selector type.
func (s *segment) selectAll(w *walker, i int, v *Value) bool {
	for _, sel := range s.selectors {
		var ok bool
		switch sel := sel.(type) {
		case *nameSelector:
			ok = sel.apply(w, i, v)
		case wildcardSelector:
			ok = sel.apply(w, i, v)
		case *indexSelector:
			ok = sel.apply(w, i, v)
		case *sliceSelector:
			ok = sel.apply(w, i, v)
		case *filterSelector:
			ok = sel.apply(w, i, v)
		default:
			panic("jsonpath: unknown selector type")
		}
		if !ok {
			return false
		}
	}
	return true
}

// descend visits v and its descendants in document order, parents before
// children (RFC 9535 Section 2.5.2.2).
func (s *segment) descend(w *walker, i int, v *Value) bool {
	if !s.selectAll(w, i, v) {
		return false
	}
	// The descent is the part of a query that visits the most nodes, so the
	// check for tracked paths is hoisted out of the loops: a walk that tracks
	// nothing recurses directly.
	tracked := w.tracked()
	switch v.kind {
	case jsontext.KindBeginArray:
		for j, e := range v.arr() {
			var ok bool
			if tracked {
				ok = s.descendStep(w, i, e, frame{index: j})
			} else {
				ok = s.descend(w, i, e)
			}
			if !ok {
				return false
			}
		}
	case jsontext.KindBeginObject:
		for _, m := range v.members() {
			var ok bool
			if tracked {
				ok = s.descendStep(w, i, m.Value, frame{name: m.Name, isName: true})
			} else {
				ok = s.descend(w, i, m.Value)
			}
			if !ok {
				return false
			}
		}
	}
	return true
}

// descendStep descends into v, the child the frame f leads to. The step only
// goes on the frame stack, and a location is created only if a node is emitted.
//
// A tracked walk that descends is always in trackLazy mode, since walker.lazy
// is set exactly for the queries that have a descendant segment, so there is
// no eager case here.
func (s *segment) descendStep(w *walker, i int, v *Value, f frame) bool {
	w.frames = append(w.frames, f)
	ok := s.descend(w, i, v)
	w.frames = w.frames[:len(w.frames)-1]
	return ok
}

// selector is a selector of segment i. apply selects the children of v and
// passes them, in order, to w.walk(i+1, ...). It reports whether to continue.
// Selectors are called through segment.selectAll, which must list every
// implementation.
type selector interface {
	apply(w *walker, i int, v *Value) bool
}

type nameSelector struct{ name string }

func (s *nameSelector) apply(w *walker, i int, v *Value) bool {
	c := v.Get(s.name)
	if c == nil {
		return true
	}
	if !w.tracked() {
		return w.walk(i+1, c)
	}
	return w.walkStep(i+1, c, frame{name: s.name, isName: true})
}

type wildcardSelector struct{}

func (wildcardSelector) apply(w *walker, i int, v *Value) bool {
	tracked := w.tracked()
	switch v.kind {
	case jsontext.KindBeginArray:
		for j, e := range v.arr() {
			var ok bool
			if tracked {
				ok = w.walkStep(i+1, e, frame{index: j})
			} else {
				ok = w.walk(i+1, e)
			}
			if !ok {
				return false
			}
		}
	case jsontext.KindBeginObject:
		for _, m := range v.members() {
			var ok bool
			if tracked {
				ok = w.walkStep(i+1, m.Value, frame{name: m.Name, isName: true})
			} else {
				ok = w.walk(i+1, m.Value)
			}
			if !ok {
				return false
			}
		}
	}
	return true
}

type indexSelector struct{ index int64 }

// arrayIndex returns the position in v of the element at index i, which counts
// from the end of the array if negative, and reports whether v is an array
// that has such an element.
func arrayIndex(v *Value, i int64) (int, bool) {
	if v.Kind() != jsontext.KindBeginArray {
		return 0, false
	}
	n := int64(len(v.arr()))
	if i < 0 {
		i += n
	}
	if i < 0 || i >= n {
		return 0, false
	}
	return int(i), true
}

func (s *indexSelector) apply(w *walker, i int, v *Value) bool {
	j, ok := arrayIndex(v, s.index)
	if !ok {
		return true
	}
	if !w.tracked() {
		return w.walk(i+1, v.arr()[j])
	}
	return w.walkStep(i+1, v.arr()[j], frame{index: j})
}

type sliceSelector struct {
	start, end, step int64
	hasStart, hasEnd bool
}

// apply implements RFC 9535 Section 2.3.4.2.2.
func (s *sliceSelector) apply(w *walker, i int, v *Value) bool {
	if v.kind != jsontext.KindBeginArray || s.step == 0 {
		return true
	}
	elems := v.arr()
	length := int64(len(elems))
	tracked := w.tracked()
	if s.step > 0 {
		lower, upper := s.bounds(length)
		for j := lower; j < upper; j += s.step {
			var ok bool
			if tracked {
				ok = w.walkStep(i+1, elems[j], frame{index: int(j)})
			} else {
				ok = w.walk(i+1, elems[j])
			}
			if !ok {
				return false
			}
		}
		return true
	}
	normalize := func(i int64) int64 {
		if i >= 0 {
			return i
		}
		return length + i
	}
	start, end := length-1, -length-1
	if s.hasStart {
		start = s.start
	}
	if s.hasEnd {
		end = s.end
	}
	nStart, nEnd := normalize(start), normalize(end)
	upper := min(max(nStart, -1), length-1)
	lower := min(max(nEnd, -1), length-1)
	for j := upper; lower < j; j += s.step {
		var ok bool
		if tracked {
			ok = w.walkStep(i+1, elems[j], frame{index: int(j)})
		} else {
			ok = w.walk(i+1, elems[j])
		}
		if !ok {
			return false
		}
	}
	return true
}

// bounds returns the first index a slice with a positive step selects from an
// array of the given length, and one past the last one.
func (s *sliceSelector) bounds(length int64) (lower, upper int64) {
	start, end := int64(0), length
	if s.hasStart {
		start = s.start
	}
	if s.hasEnd {
		end = s.end
	}
	if start < 0 {
		start += length
	}
	if end < 0 {
		end += length
	}
	return min(max(start, 0), length), min(max(end, 0), length)
}

type filterSelector struct{ expr logicalExpr }

func (s *filterSelector) apply(w *walker, i int, v *Value) bool {
	tracked := w.tracked()
	switch v.kind {
	case jsontext.KindBeginArray:
		for j, e := range v.arr() {
			if !s.expr.test(w.root, e) {
				continue
			}
			var ok bool
			if tracked {
				ok = w.walkStep(i+1, e, frame{index: j})
			} else {
				ok = w.walk(i+1, e)
			}
			if !ok {
				return false
			}
		}
	case jsontext.KindBeginObject:
		for _, m := range v.members() {
			if !s.expr.test(w.root, m.Value) {
				continue
			}
			var ok bool
			if tracked {
				ok = w.walkStep(i+1, m.Value, frame{name: m.Name, isName: true})
			} else {
				ok = w.walk(i+1, m.Value)
			}
			if !ok {
				return false
			}
		}
	}
	return true
}

// logicalExpr is an expression of LogicalType.
type logicalExpr interface {
	test(root, cur *Value) bool
}

type orExpr []logicalExpr

func (e orExpr) test(root, cur *Value) bool {
	for _, x := range e {
		if x.test(root, cur) {
			return true
		}
	}
	return false
}

type andExpr []logicalExpr

func (e andExpr) test(root, cur *Value) bool {
	for _, x := range e {
		if !x.test(root, cur) {
			return false
		}
	}
	return true
}

type notExpr struct{ x logicalExpr }

func (e notExpr) test(root, cur *Value) bool { return !e.x.test(root, cur) }

// existsExpr is a test expression on a filter query: true iff the resulting
// nodelist is non-empty. Evaluation stops at the first node.
type existsExpr struct {
	q        *query
	singular bool
}

func (e existsExpr) test(root, cur *Value) bool {
	if e.singular {
		return e.q.evalSingular(root, cur) != nil
	}
	return e.q.exists(root, cur)
}

type funcLogicalExpr struct{ call *funcCall }

func (e funcLogicalExpr) test(root, cur *Value) bool { return e.call.logical(root, cur) }

type funcExistsExpr struct{ call *funcCall }

func (e funcExistsExpr) test(root, cur *Value) bool {
	return len(e.call.nodes(root, cur)) > 0
}

type cmpOp uint8

const (
	opEq cmpOp = iota
	opNe
	opLt
	opLe
	opGt
	opGe
)

type compareExpr struct {
	op          cmpOp
	left, right valueExpr
}

// test implements RFC 9535 Section 2.3.5.2.2.
func (e compareExpr) test(root, cur *Value) bool {
	return compare(e.op, e.left.value(root, cur), e.right.value(root, cur))
}

// compare applies op to l and r as RFC 9535 Section 2.3.5.2.2 does. A nil
// operand is a missing value, which only compares equal to a nil one.
func compare(op cmpOp, l, r *Value) bool {
	switch op {
	case opEq, opNe:
		// Avoid the recursive Equal dispatch for numeric filters.
		var equal bool
		if l != nil && r != nil && l.kind == jsontext.KindNumber && r.kind == jsontext.KindNumber {
			if shortNumbers(l, r) && l.num() != r.num() {
				return op == opNe
			}
			equal = compareNumberText(l.str(), r.str()) == 0
		} else {
			equal = l.Equal(r)
		}
		return equal == (op == opEq)
	case opLt:
		return less(l, r)
	case opLe:
		return lessEq(l, r)
	case opGt:
		return less(r, l)
	case opGe:
		return lessEq(r, l)
	}
	return false
}

// lessEq is less(a, b) || a.Equal(b), comparing numbers and strings once.
func lessEq(a, b *Value) bool {
	if a != nil && b != nil && a.kind == b.kind {
		switch a.kind {
		case jsontext.KindNumber:
			return compareNumbers(a, b) <= 0
		case jsontext.KindString:
			return a.str() <= b.str()
		}
	}
	return a.Equal(b)
}

func less(a, b *Value) bool {
	if a == nil || b == nil || a.kind != b.kind {
		return false
	}
	switch a.kind {
	case jsontext.KindNumber:
		return compareNumbers(a, b) < 0
	case jsontext.KindString:
		// Byte-wise comparison of UTF-8 equals comparison of Unicode scalar values.
		return a.str() < b.str()
	}
	return false
}

// valueExpr is an expression of ValueType; nil denotes Nothing.
type valueExpr interface {
	value(root, cur *Value) *Value
}

type literalExpr struct{ v *Value }

func (e literalExpr) value(_, _ *Value) *Value { return e.v }

type singularQueryExpr struct{ q *query }

func (e singularQueryExpr) value(root, cur *Value) *Value {
	return e.q.evalSingular(root, cur)
}

type funcValueExpr struct{ call *funcCall }

func (e funcValueExpr) value(root, cur *Value) *Value { return e.call.value(root, cur) }

// nodesExpr is an expression of NodesType.
type nodesExpr interface {
	nodes(root, cur *Value) []Node
}

type queryNodesExpr struct{ q *query }

func (e queryNodesExpr) nodes(root, cur *Value) []Node {
	return e.q.collect(root, cur, nil)
}

type funcNodesExpr struct{ call *funcCall }

func (e funcNodesExpr) nodes(root, cur *Value) []Node { return e.call.nodes(root, cur) }

// funcArg is a compiled function argument for a parameter of type typ.
type funcArg struct {
	typ     Type
	value   valueExpr
	logical logicalExpr
	nodes   nodesExpr
}

type funcCall struct {
	fn   *function
	args []funcArg
	// kind is the built-in function fn was compiled from, or notBuiltin.
	kind builtinKind
	// re is the pattern of a match() or search() call whose pattern argument
	// is a string literal, compiled once by the parser. It is nil either when
	// there is no literal pattern, or when reLiteral is set and the literal
	// is not a valid I-Regexp (in which case the call never matches).
	re        *regexp.Regexp
	reLiteral bool
	// valueQuery is the argument of a value() call whose argument is a
	// query, resolved once by the parser so value can evaluate it directly
	// instead of through the NodesType argument machinery. It is nil if the
	// argument is not a query (e.g. a nested function call).
	valueQuery *query
}

// value evaluates a call of a function with a ValueType result.
func (c *funcCall) value(root, cur *Value) *Value {
	// Built-in functions are evaluated without building the argument list;
	// they are the ones called once per candidate in filters.
	switch c.kind {
	case builtinLength:
		return lengthValue(c.args[0].value.value(root, cur))
	case builtinCount:
		// Counting a query needs no nodelist at all.
		if q, ok := c.args[0].nodes.(queryNodesExpr); ok {
			return newInt(int64(q.q.countNodes(root, cur)))
		}
		return countValue(c.args[0].nodes.nodes(root, cur))
	case builtinValue:
		if q := c.valueQuery; q != nil {
			// A singular query selects at most one node by construction, so
			// its value (or Nothing) is read directly.
			if q.singular {
				return q.evalSingular(root, cur)
			}
			// Otherwise value() only cares whether there is a second node,
			// so evaluation stops there, without building a nodelist or even
			// a slice of values.
			if v, n := q.firstValue(root, cur, 2); n == 1 {
				return v
			}
			return nil
		}
		return soleValue(c.args[0].nodes.nodes(root, cur))
	}
	return c.fn.Value(c.evalArgs(root, cur))
}

// logical evaluates a call of a function with a LogicalType result.
func (c *funcCall) logical(root, cur *Value) bool {
	if k := c.kind; k == builtinMatch || k == builtinSearch {
		return c.match(root, cur)
	}
	return c.fn.Logical(c.evalArgs(root, cur))
}

// nodes evaluates a call of a function with a NodesType result.
func (c *funcCall) nodes(root, cur *Value) []Node {
	return c.fn.Nodes(c.evalArgs(root, cur))
}

// evalArgs evaluates the arguments of a call of a function extension.
func (c *funcCall) evalArgs(root, cur *Value) Args {
	args := make([]any, len(c.args))
	for i, a := range c.args {
		switch a.typ {
		case ValueType:
			args[i] = a.value.value(root, cur)
		case LogicalType:
			args[i] = a.logical.test(root, cur)
		case NodesType:
			args[i] = a.nodes.nodes(root, cur)
		}
	}
	return Args{args}
}

// match evaluates a built-in match() or search() call.
func (c *funcCall) match(root, cur *Value) bool {
	s := c.args[0].value.value(root, cur)
	if !c.reLiteral {
		return regexpMatch(s, c.args[1].value.value(root, cur), c.kind == builtinMatch)
	}
	if c.re == nil || s.Kind() != jsontext.KindString {
		return false
	}
	return c.re.MatchString(s.str())
}
