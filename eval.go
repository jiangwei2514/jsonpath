package jsonpath

import (
	"encoding/json/jsontext"
	"regexp"
)

// This file contains the compiled representation of a JSONPath query and its
// evaluation semantics (RFC 9535 Section 2).

// query is a jsonpath-query ($...) or a rel-query (@...).
type query struct {
	relative bool
	segments []*segment
}

// isSingular reports whether q is a singular query (RFC 9535 Section 2.3.5.1).
func (q *query) isSingular() bool {
	for _, s := range q.segments {
		if s.descendant || len(s.selectors) != 1 {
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

// start returns the value q is applied to: the root, or cur for a rel-query.
func (q *query) start(root, cur *Value) *Value {
	if q.relative {
		return cur
	}
	return root
}

// collect evaluates q and returns all the resulting nodes.
func (q *query) collect(root, cur *Value, loc *location) NodeList {
	if len(q.segments) == 0 {
		return NodeList{{Value: q.start(root, cur), loc: loc}}
	}
	w := walker{root: root, segs: q.segments}
	w.walk(0, Node{Value: q.start(root, cur), loc: loc})
	return w.out
}

// collectValues is like collect but returns only the values of the resulting
// nodes, without building an intermediate nodelist.
func (q *query) collectValues(root, cur *Value, limit int) []*Value {
	if len(q.segments) == 0 {
		return []*Value{q.start(root, cur)}
	}
	w := walker{root: root, segs: q.segments, limit: limit, mode: collectValueNodes}
	w.walk(0, Node{Value: q.start(root, cur)})
	return w.vals
}

// exists reports whether q selects at least one node. Evaluation stops at the
// first one, and no nodelist is built.
func (q *query) exists(root, cur *Value) bool {
	if len(q.segments) == 0 {
		return true
	}
	w := walker{root: root, segs: q.segments, mode: stopAtFirst}
	w.walk(0, Node{Value: q.start(root, cur)})
	return w.found
}

// countNodes returns the number of nodes q selects.
func (q *query) countNodes(root, cur *Value) int {
	if len(q.segments) == 0 {
		return 1
	}
	w := walker{root: root, segs: q.segments, mode: countOnly}
	w.walk(0, Node{Value: q.start(root, cur)})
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
type walker struct {
	root *Value // used by absolute queries inside filters
	segs []*segment
	// yield receives the result nodes and returns false to stop. If yield is
	// nil, the result nodes are collected according to mode.
	yield func(Node) bool
	out   NodeList
	vals  []*Value
	limit int // stop after this many results (0 means no limit)
	mode  walkMode
	found bool // a result node was reached (stopAtFirst)
	count int  // number of result nodes (countOnly)
}

// walkMode selects what a walker does with the nodes it reaches. The zero
// value appends them to the result nodelist.
type walkMode uint8

const (
	collectNodeList   walkMode = iota // append nodes to out
	collectValueNodes                 // append values to vals, skipping the nodelist
	stopAtFirst                       // report that a node was reached, then stop
	countOnly                         // count the nodes
)

// walk passes n, a node selected by segment i-1 (or the start node if i is
// 0), through segments i, i+1, ... It reports whether to continue.
//
// Result nodes are stored inline rather than in a helper: everything here runs
// once per result node, and an extra call costs more than the switch on the
// mode, which the compiler turns into a jump table.
func (w *walker) walk(i int, n Node) bool {
	if i < len(w.segs) {
		return w.segs[i].apply(w, i, n)
	}
	if w.yield != nil {
		return w.yield(n)
	}
	switch w.mode {
	case collectValueNodes:
		w.vals = append(w.vals, n.Value)
		return w.limit == 0 || len(w.vals) < w.limit
	case stopAtFirst:
		w.found = true
		return false
	case countOnly:
		w.count++
		return true
	}
	w.out = append(w.out, n)
	return w.limit == 0 || len(w.out) < w.limit
}

// evalSingular evaluates a singular query, returning nil for Nothing.
func (q *query) evalSingular(root, cur *Value) *Value {
	v := q.start(root, cur)
	for _, seg := range q.segments {
		switch s := seg.selectors[0].(type) {
		case *nameSelector:
			v = v.Get(s.name)
		case *indexSelector:
			v = s.lookup(v)
		}
		if v == nil {
			return nil
		}
	}
	return v
}

// segment is a child segment or a descendant segment.
type segment struct {
	descendant bool
	selectors  []selector
}

// apply applies segment i (s) to n and passes each selected node on to
// segment i+1. It reports whether to continue.
func (s *segment) apply(w *walker, i int, n Node) bool {
	if s.descendant {
		return s.descend(w, i, n)
	}
	return s.selectAll(w, i, n)
}

// selectAll applies the selectors of segment i (s) to n in order, so that the
// nodes are produced in selector order (RFC 9535 Section 2.5.1.2).
//
// Selectors are dispatched with a type switch rather than an interface call
// so that escape analysis can keep the walker on the stack: passing it to an
// interface method would move every walker, one per evaluated query, to the
// heap. The switch must list every selector type.
func (s *segment) selectAll(w *walker, i int, n Node) bool {
	for _, sel := range s.selectors {
		var ok bool
		switch sel := sel.(type) {
		case *nameSelector:
			ok = sel.apply(w, i, n)
		case wildcardSelector:
			ok = sel.apply(w, i, n)
		case *indexSelector:
			ok = sel.apply(w, i, n)
		case *sliceSelector:
			ok = sel.apply(w, i, n)
		case *filterSelector:
			ok = sel.apply(w, i, n)
		default:
			panic("jsonpath: unknown selector type")
		}
		if !ok {
			return false
		}
	}
	return true
}

// descend visits n and its descendants in document order, parents before
// children (RFC 9535 Section 2.5.2.2).
func (s *segment) descend(w *walker, i int, n Node) bool {
	if !s.selectAll(w, i, n) {
		return false
	}
	switch v := n.Value; v.kind {
	case jsontext.KindBeginArray:
		for j, e := range v.arr() {
			if !s.descend(w, i, Node{Value: e, loc: n.loc.elem(j)}) {
				return false
			}
		}
	case jsontext.KindBeginObject:
		for _, m := range v.obj().members {
			if !s.descend(w, i, Node{Value: m.Value, loc: n.loc.child(m.Name)}) {
				return false
			}
		}
	}
	return true
}

// selector is a selector of segment i. apply selects the children of n and
// passes them, in order, to w.walk(i+1, ...). It reports whether to continue.
// Selectors are called through segment.selectAll, which must list every
// implementation.
type selector interface {
	apply(w *walker, i int, n Node) bool
}

type nameSelector struct{ name string }

func (s *nameSelector) apply(w *walker, i int, n Node) bool {
	if v := n.Value.Get(s.name); v != nil {
		return w.walk(i+1, Node{Value: v, loc: n.loc.child(s.name)})
	}
	return true
}

type wildcardSelector struct{}

func (wildcardSelector) apply(w *walker, i int, n Node) bool {
	switch v := n.Value; v.kind {
	case jsontext.KindBeginArray:
		for j, e := range v.arr() {
			if !w.walk(i+1, Node{Value: e, loc: n.loc.elem(j)}) {
				return false
			}
		}
	case jsontext.KindBeginObject:
		for _, m := range v.obj().members {
			if !w.walk(i+1, Node{Value: m.Value, loc: n.loc.child(m.Name)}) {
				return false
			}
		}
	}
	return true
}

type indexSelector struct{ index int64 }

func (s *indexSelector) normalize(v *Value) (int, bool) {
	if v.Kind() != jsontext.KindBeginArray {
		return 0, false
	}
	i, n := s.index, int64(len(v.arr()))
	if i < 0 {
		i += n
	}
	if i < 0 || i >= n {
		return 0, false
	}
	return int(i), true
}

func (s *indexSelector) lookup(v *Value) *Value {
	if i, ok := s.normalize(v); ok {
		return v.arr()[i]
	}
	return nil
}

func (s *indexSelector) apply(w *walker, i int, n Node) bool {
	if j, ok := s.normalize(n.Value); ok {
		return w.walk(i+1, Node{Value: n.Value.arr()[j], loc: n.loc.elem(j)})
	}
	return true
}

type sliceSelector struct {
	start, end, step int64
	hasStart, hasEnd bool
}

// apply implements RFC 9535 Section 2.3.4.2.2.
func (s *sliceSelector) apply(w *walker, i int, n Node) bool {
	v := n.Value
	if v.kind != jsontext.KindBeginArray || s.step == 0 {
		return true
	}
	elems := v.arr()
	length := int64(len(elems))
	if s.step > 0 {
		lower, upper := s.bounds(length)
		for j := lower; j < upper; j += s.step {
			if !w.walk(i+1, Node{Value: elems[j], loc: n.loc.elem(int(j))}) {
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
		if !w.walk(i+1, Node{Value: elems[j], loc: n.loc.elem(int(j))}) {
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

func (s *filterSelector) apply(w *walker, i int, n Node) bool {
	switch v := n.Value; v.kind {
	case jsontext.KindBeginArray:
		for j, e := range v.arr() {
			if s.expr.test(w.root, e) && !w.walk(i+1, Node{Value: e, loc: n.loc.elem(j)}) {
				return false
			}
		}
	case jsontext.KindBeginObject:
		for _, m := range v.obj().members {
			if s.expr.test(w.root, m.Value) && !w.walk(i+1, Node{Value: m.Value, loc: n.loc.child(m.Name)}) {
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

func (e funcLogicalExpr) test(root, cur *Value) bool {
	b, _ := e.call.invoke(root, cur).(bool)
	return b
}

type funcExistsExpr struct{ call *funcCall }

func (e funcExistsExpr) test(root, cur *Value) bool {
	l, _ := e.call.invoke(root, cur).(NodeList)
	return len(l) > 0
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
	l, r := e.left.value(root, cur), e.right.value(root, cur)
	switch e.op {
	case opEq:
		return l.Equal(r)
	case opNe:
		return !l.Equal(r)
	case opLt:
		return less(l, r)
	case opLe:
		return less(l, r) || l.Equal(r)
	case opGt:
		return less(r, l)
	case opGe:
		return less(r, l) || l.Equal(r)
	}
	return false
}

func less(a, b *Value) bool {
	if a == nil || b == nil || a.kind != b.kind {
		return false
	}
	switch a.kind {
	case jsontext.KindNumber:
		return a.num() < b.num()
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

func (e funcValueExpr) value(root, cur *Value) *Value {
	v, _ := e.call.invoke(root, cur).(*Value)
	return v
}

// nodesExpr is an expression of NodesType.
type nodesExpr interface {
	nodes(root, cur *Value) NodeList
}

type queryNodesExpr struct{ q *query }

func (e queryNodesExpr) nodes(root, cur *Value) NodeList {
	return e.q.collect(root, cur, nil)
}

type funcNodesExpr struct{ call *funcCall }

func (e funcNodesExpr) nodes(root, cur *Value) NodeList {
	l, _ := e.call.invoke(root, cur).(NodeList)
	return l
}

// funcArg is a compiled function argument for a parameter of type typ.
type funcArg struct {
	typ     Type
	value   valueExpr
	logical logicalExpr
	nodes   nodesExpr
}

type funcCall struct {
	fn   *Function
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
	// query, resolved once by the parser so invoke can evaluate it directly
	// instead of through the NodesType argument machinery. It is nil if the
	// argument is not a query (e.g. a nested function call).
	valueQuery *query
	// valueQuerySingular reports whether valueQuery is a singular query,
	// letting invoke use evalSingular, which never builds a nodelist.
	valueQuerySingular bool
}

func (c *funcCall) invoke(root, cur *Value) any {
	// Built-in functions are evaluated without building the []any argument
	// list; they are the ones called once per candidate in filters.
	switch c.kind {
	case builtinLength:
		return lengthValue(c.args[0].value.value(root, cur))
	case builtinCount:
		// Counting a query needs no nodelist at all.
		if q, ok := c.args[0].nodes.(queryNodesExpr); ok {
			return Int(int64(q.q.countNodes(root, cur)))
		}
		return countValue(c.args[0].nodes.nodes(root, cur))
	case builtinMatch, builtinSearch:
		return c.match(root, cur)
	case builtinValue:
		if q := c.valueQuery; q != nil {
			// A singular query selects at most one node by construction, so
			// its value (or Nothing) can be read directly, with no nodelist
			// and no allocation at all.
			if c.valueQuerySingular {
				return q.evalSingular(root, cur)
			}
			// Otherwise value() only cares whether there is a second node,
			// so evaluation can stop as soon as one is found, without ever
			// building a full nodelist.
			if vals := q.collectValues(root, cur, 2); len(vals) == 1 {
				return vals[0]
			}
			return (*Value)(nil)
		}
		return soleValue(c.args[0].nodes.nodes(root, cur))
	}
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
	return c.fn.checkResult(c.fn.Call(args))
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
