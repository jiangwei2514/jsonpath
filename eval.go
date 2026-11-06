package jsonpath

import "encoding/json/jsontext"

// This file contains the compiled representation of a JSONPath query and its
// evaluation semantics (RFC 9535 Section 2).

type evalCtx struct {
	root *Value
}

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
func (q *query) start(ctx *evalCtx, cur *Value) *Value {
	if q.relative {
		return cur
	}
	return ctx.root
}

// collect evaluates q and returns the first limit result nodes, or all of
// them if limit is 0. Evaluation stops as soon as limit nodes are found.
func (q *query) collect(ctx *evalCtx, cur *Value, loc *location, limit int) NodeList {
	if len(q.segments) == 0 {
		return NodeList{{Value: q.start(ctx, cur), loc: loc}}
	}
	w := walker{ctx: ctx, segs: q.segments, limit: limit}
	w.walk(0, Node{Value: q.start(ctx, cur), loc: loc})
	return w.out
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
	ctx  *evalCtx
	segs []*segment
	// yield receives the result nodes and returns false to stop. If yield is
	// nil, result nodes are appended to out until it holds limit nodes (0
	// means no limit).
	yield func(Node) bool
	out   NodeList
	limit int
}

// walk passes n, a node selected by segment i-1 (or the start node if i is
// 0), through segments i, i+1, ... It reports whether to continue.
func (w *walker) walk(i int, n Node) bool {
	if i == len(w.segs) {
		if w.yield != nil {
			return w.yield(n)
		}
		w.out = append(w.out, n)
		return w.limit == 0 || len(w.out) < w.limit
	}
	return w.segs[i].apply(w, i, n)
}

// evalSingular evaluates a singular query, returning nil for Nothing.
func (q *query) evalSingular(ctx *evalCtx, cur *Value) *Value {
	v := q.start(ctx, cur)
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

// selectAll applies the selectors of segment i (s) to n in order.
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
	normalize := func(i int64) int64 {
		if i >= 0 {
			return i
		}
		return length + i
	}
	var start, end int64
	if s.step > 0 {
		start, end = 0, length
	} else {
		start, end = length-1, -length-1
	}
	if s.hasStart {
		start = s.start
	}
	if s.hasEnd {
		end = s.end
	}
	nStart, nEnd := normalize(start), normalize(end)
	if s.step > 0 {
		lower := min(max(nStart, 0), length)
		upper := min(max(nEnd, 0), length)
		for j := lower; j < upper; j += s.step {
			if !w.walk(i+1, Node{Value: elems[j], loc: n.loc.elem(int(j))}) {
				return false
			}
		}
	} else {
		upper := min(max(nStart, -1), length-1)
		lower := min(max(nEnd, -1), length-1)
		for j := upper; lower < j; j += s.step {
			if !w.walk(i+1, Node{Value: elems[j], loc: n.loc.elem(int(j))}) {
				return false
			}
		}
	}
	return true
}

type filterSelector struct{ expr logicalExpr }

func (s *filterSelector) apply(w *walker, i int, n Node) bool {
	switch v := n.Value; v.kind {
	case jsontext.KindBeginArray:
		for j, e := range v.arr() {
			if s.expr.test(w.ctx, e) && !w.walk(i+1, Node{Value: e, loc: n.loc.elem(j)}) {
				return false
			}
		}
	case jsontext.KindBeginObject:
		for _, m := range v.obj().members {
			if s.expr.test(w.ctx, m.Value) && !w.walk(i+1, Node{Value: m.Value, loc: n.loc.child(m.Name)}) {
				return false
			}
		}
	}
	return true
}

// logicalExpr is an expression of LogicalType.
type logicalExpr interface {
	test(ctx *evalCtx, cur *Value) bool
}

type orExpr []logicalExpr

func (e orExpr) test(ctx *evalCtx, cur *Value) bool {
	for _, x := range e {
		if x.test(ctx, cur) {
			return true
		}
	}
	return false
}

type andExpr []logicalExpr

func (e andExpr) test(ctx *evalCtx, cur *Value) bool {
	for _, x := range e {
		if !x.test(ctx, cur) {
			return false
		}
	}
	return true
}

type notExpr struct{ x logicalExpr }

func (e notExpr) test(ctx *evalCtx, cur *Value) bool { return !e.x.test(ctx, cur) }

// existsExpr is a test expression on a filter query: true iff the resulting
// nodelist is non-empty. Evaluation stops at the first node.
type existsExpr struct {
	q        *query
	singular bool
}

func (e existsExpr) test(ctx *evalCtx, cur *Value) bool {
	if e.singular {
		return e.q.evalSingular(ctx, cur) != nil
	}
	return len(e.q.collect(ctx, cur, nil, 1)) > 0
}

type funcLogicalExpr struct{ call *funcCall }

func (e funcLogicalExpr) test(ctx *evalCtx, cur *Value) bool {
	b, _ := e.call.invoke(ctx, cur).(bool)
	return b
}

type funcExistsExpr struct{ call *funcCall }

func (e funcExistsExpr) test(ctx *evalCtx, cur *Value) bool {
	l, _ := e.call.invoke(ctx, cur).(NodeList)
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
func (e compareExpr) test(ctx *evalCtx, cur *Value) bool {
	l, r := e.left.value(ctx, cur), e.right.value(ctx, cur)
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
	value(ctx *evalCtx, cur *Value) *Value
}

type literalExpr struct{ v *Value }

func (e literalExpr) value(*evalCtx, *Value) *Value { return e.v }

type singularQueryExpr struct{ q *query }

func (e singularQueryExpr) value(ctx *evalCtx, cur *Value) *Value {
	return e.q.evalSingular(ctx, cur)
}

type funcValueExpr struct{ call *funcCall }

func (e funcValueExpr) value(ctx *evalCtx, cur *Value) *Value {
	v, _ := e.call.invoke(ctx, cur).(*Value)
	return v
}

// nodesExpr is an expression of NodesType.
type nodesExpr interface {
	nodes(ctx *evalCtx, cur *Value) NodeList
}

type queryNodesExpr struct{ q *query }

func (e queryNodesExpr) nodes(ctx *evalCtx, cur *Value) NodeList {
	return e.q.collect(ctx, cur, nil, 0)
}

type funcNodesExpr struct{ call *funcCall }

func (e funcNodesExpr) nodes(ctx *evalCtx, cur *Value) NodeList {
	l, _ := e.call.invoke(ctx, cur).(NodeList)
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
}

func (c *funcCall) invoke(ctx *evalCtx, cur *Value) any {
	args := make([]any, len(c.args))
	for i, a := range c.args {
		switch a.typ {
		case ValueType:
			args[i] = a.value.value(ctx, cur)
		case LogicalType:
			args[i] = a.logical.test(ctx, cur)
		case NodesType:
			args[i] = a.nodes.nodes(ctx, cur)
		}
	}
	return c.fn.checkResult(c.fn.Call(args))
}
