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

func (q *query) eval(ctx *evalCtx, cur *Value, loc *location) NodeList {
	start := ctx.root
	if q.relative {
		start = cur
	}
	return applySegments(ctx, q.segments, NodeList{{Value: start, loc: loc}})
}

// applySegments applies segs in turn, starting from nodes.
func applySegments(ctx *evalCtx, segs []*segment, nodes NodeList) NodeList {
	for _, seg := range segs {
		var out NodeList
		for _, n := range nodes {
			out = seg.apply(ctx, n, out)
		}
		nodes = out
		if len(nodes) == 0 {
			break
		}
	}
	return nodes
}

// evalSingular evaluates a singular query, returning nil for Nothing.
func (q *query) evalSingular(ctx *evalCtx, cur *Value) *Value {
	v := ctx.root
	if q.relative {
		v = cur
	}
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

func (s *segment) apply(ctx *evalCtx, n Node, out NodeList) NodeList {
	if s.descendant {
		return s.descend(ctx, n, out)
	}
	return s.selectAll(ctx, n, out)
}

func (s *segment) selectAll(ctx *evalCtx, n Node, out NodeList) NodeList {
	for _, sel := range s.selectors {
		out = sel.apply(ctx, n, out)
	}
	return out
}

// descend visits n and its descendants in document order, parents before
// children (RFC 9535 Section 2.5.2.2).
func (s *segment) descend(ctx *evalCtx, n Node, out NodeList) NodeList {
	out = s.selectAll(ctx, n, out)
	switch v := n.Value; v.kind {
	case jsontext.KindBeginArray:
		for i, e := range v.arr() {
			out = s.descend(ctx, Node{Value: e, loc: n.loc.elem(i)}, out)
		}
	case jsontext.KindBeginObject:
		for _, m := range v.obj().members {
			out = s.descend(ctx, Node{Value: m.Value, loc: n.loc.child(m.Name)}, out)
		}
	}
	return out
}

type selector interface {
	apply(ctx *evalCtx, n Node, out NodeList) NodeList
}

type nameSelector struct{ name string }

func (s *nameSelector) apply(_ *evalCtx, n Node, out NodeList) NodeList {
	if v := n.Value.Get(s.name); v != nil {
		out = append(out, Node{Value: v, loc: n.loc.child(s.name)})
	}
	return out
}

type wildcardSelector struct{}

func (wildcardSelector) apply(_ *evalCtx, n Node, out NodeList) NodeList {
	switch v := n.Value; v.kind {
	case jsontext.KindBeginArray:
		for i, e := range v.arr() {
			out = append(out, Node{Value: e, loc: n.loc.elem(i)})
		}
	case jsontext.KindBeginObject:
		for _, m := range v.obj().members {
			out = append(out, Node{Value: m.Value, loc: n.loc.child(m.Name)})
		}
	}
	return out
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

func (s *indexSelector) apply(_ *evalCtx, n Node, out NodeList) NodeList {
	if i, ok := s.normalize(n.Value); ok {
		out = append(out, Node{Value: n.Value.arr()[i], loc: n.loc.elem(i)})
	}
	return out
}

type sliceSelector struct {
	start, end, step int64
	hasStart, hasEnd bool
}

// apply implements RFC 9535 Section 2.3.4.2.2.
func (s *sliceSelector) apply(_ *evalCtx, n Node, out NodeList) NodeList {
	v := n.Value
	if v.kind != jsontext.KindBeginArray || s.step == 0 {
		return out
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
		for i := lower; i < upper; i += s.step {
			out = append(out, Node{Value: elems[i], loc: n.loc.elem(int(i))})
		}
	} else {
		upper := min(max(nStart, -1), length-1)
		lower := min(max(nEnd, -1), length-1)
		for i := upper; lower < i; i += s.step {
			out = append(out, Node{Value: elems[i], loc: n.loc.elem(int(i))})
		}
	}
	return out
}

type filterSelector struct{ expr logicalExpr }

func (s *filterSelector) apply(ctx *evalCtx, n Node, out NodeList) NodeList {
	switch v := n.Value; v.kind {
	case jsontext.KindBeginArray:
		for i, e := range v.arr() {
			if s.expr.test(ctx, e) {
				out = append(out, Node{Value: e, loc: n.loc.elem(i)})
			}
		}
	case jsontext.KindBeginObject:
		for _, m := range v.obj().members {
			if s.expr.test(ctx, m.Value) {
				out = append(out, Node{Value: m.Value, loc: n.loc.child(m.Name)})
			}
		}
	}
	return out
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
// nodelist is non-empty.
type existsExpr struct {
	q        *query
	singular bool
}

func (e existsExpr) test(ctx *evalCtx, cur *Value) bool {
	if e.singular {
		return e.q.evalSingular(ctx, cur) != nil
	}
	return len(e.q.eval(ctx, cur, nil)) > 0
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
	return e.q.eval(ctx, cur, nil)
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
