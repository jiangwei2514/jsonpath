package jsonpath

import "encoding/json/jsontext"

// One trie serves both materialization and raw tests. full stops projection
// when building Values; raw extraction follows the slots even below full nodes.
// Node zero is the root and also the sentinel for absent edges.
type filterPlan struct {
	nodes  []projectionNode
	inline [5]projectionNode
	valid  bool // all observable top-level members are known
	isTest bool // final filter: project only for Raw, not a returned Value
	hasRaw bool
	leaves int
	result int // node of a fused static result, or zero
}

type projectionNode struct {
	name        string
	index       int // locNameIndex for a name
	first, next int32
	full        bool
	leaf        *streamPredicate // multiple comparisons can use the same path
}

func (p *filterPlan) child(parent int32, name []byte, index int) int32 {
	for i := p.nodes[parent].first; i != 0; i = p.nodes[i].next {
		if p.nodes[i].index == index && p.nodes[i].name == string(name) {
			return i
		}
	}
	return 0
}

func (p *filterPlan) add(parent int32, name string, index int) int32 {
	if i := p.child(parent, []byte(name), index); i != 0 {
		return i
	}
	i := int32(len(p.nodes))
	p.nodes = append(p.nodes, projectionNode{name: name, index: index, next: p.nodes[parent].first})
	p.nodes[parent].first = i
	return i
}

func newFilterPlan(expr logicalExpr, simple *streamPredicate, tail []*segment) *filterPlan {
	p := &filterPlan{isTest: len(tail) == 0}
	p.nodes = p.inline[:1]
	p.valid = p.collectExpr(expr) && (p.isTest || p.project(tail))
	p.hasRaw = simple != nil && p.addLeaves(simple)
	return p
}

// Unlike a candidate known to be an object, the root could be an array.
// Only name selectors can safely treat a non-object root as an empty object.
func (p *filterPlan) projectRoot(segs []*segment) bool {
	if len(segs) == 0 {
		return false
	}
	for _, sel := range segs[0].selectors {
		if _, ok := sel.(*nameSelector); !ok {
			return false
		}
	}
	return p.project(segs)
}

// Only objects are projected. A top-level index cannot select anything.
// Stop at a nested union rather than expanding the Cartesian product of
// selectors (exponential in the number of segments). Decode that subtree in full.
func (p *filterPlan) project(segs []*segment) bool {
	if len(segs) == 0 || segs[0].descendant {
		return false
	}
	for _, s := range segs[0].selectors {
		switch sel := s.(type) {
		case *indexSelector:
			continue
		case *nameSelector:
			node := p.add(0, sel.name, locNameIndex)
			for _, seg := range segs[1:] {
				if seg.descendant || len(seg.selectors) != 1 || p.nodes[node].full {
					break
				}
				name, ok := seg.selectors[0].(*nameSelector)
				if !ok {
					break
				}
				node = p.add(node, name.name, locNameIndex)
			}
			p.nodes[node].full = true
		default:
			return false
		}
	}
	return true
}

func (p *filterPlan) collectExpr(e logicalExpr) bool {
	switch e := e.(type) {
	case orExpr:
		for _, x := range e {
			if !p.collectExpr(x) {
				return false
			}
		}
		return true
	case andExpr:
		for _, x := range e {
			if !p.collectExpr(x) {
				return false
			}
		}
		return true
	case notExpr:
		return p.collectExpr(e.x)
	case existsExpr:
		return !e.q.relative || p.project(e.q.segments)
	case compareExpr:
		return p.collectValue(e.left) && p.collectValue(e.right)
	case funcLogicalExpr:
		return p.collectCall(e.call)
	case funcExistsExpr:
		return p.collectCall(e.call)
	}
	return false
}

func (p *filterPlan) collectValue(v valueExpr) bool {
	switch v := v.(type) {
	case literalExpr:
		return true
	case singularQueryExpr:
		return !v.q.relative || p.project(v.q.segments)
	case funcValueExpr:
		return p.collectCall(v.call)
	}
	return false
}

func (p *filterPlan) collectNodes(n nodesExpr) bool {
	switch n := n.(type) {
	case queryNodesExpr:
		return !n.q.relative || p.project(n.q.segments)
	case funcNodesExpr:
		return p.collectCall(n.call)
	}
	return false
}

func (p *filterPlan) collectCall(c *funcCall) bool {
	for _, a := range c.args {
		switch a.typ {
		case ValueType:
			if !p.collectValue(a.value) {
				return false
			}
		case LogicalType:
			if !p.collectExpr(a.logical) {
				return false
			}
		case NodesType:
			if !p.collectNodes(a.nodes) {
				return false
			}
		}
	}
	return true
}

// Project only the selected members. Check the range of the entire selected
// top-level member, as before nested projection, including discarded siblings.
func (d *valueDecoder) decodeProjection(dec *jsontext.Decoder, p *filterPlan, buffered bool) (*Value, error) {
	if buffered {
		raw, err := dec.ReadValue()
		if err != nil {
			return nil, err
		}
		return d.rawProjectedObject(raw, p)
	}
	return d.projectedMembers(dec, p, 0)
}

// projectedMembers reads an object at a projection node. Starting below
// node zero lets a root dependency skip unrelated siblings on the stream.
func (d *valueDecoder) projectedMembers(dec *jsontext.Decoder, p *filterPlan, parent int32) (*Value, error) {
	if _, err := dec.ReadToken(); err != nil {
		return nil, err
	}
	var s stage[Member]
	for dec.PeekKind() != jsontext.KindEndObject {
		q, err := dec.ReadValue()
		if err != nil {
			return nil, err
		}
		child := p.child(parent, d.unquote(q, true), locNameIndex)
		if child == 0 {
			if err := dec.SkipValue(); err != nil {
				return nil, err
			}
			continue
		}
		if !fitsLen(s.n + 1) {
			return nil, errValueTooLong
		}
		var val *Value
		if p.nodes[child].full {
			val, err = d.value(dec)
		} else {
			raw, rerr := dec.ReadValue()
			if rerr != nil {
				return nil, rerr
			}
			if !validateRawValueRange(raw, 0, len(raw)) {
				return nil, ErrNumberOutOfRange
			}
			val, _, err = d.rawProjectedValue(raw, 0, p, child)
		}
		if err != nil {
			return nil, err
		}
		s.add(&d.members, Member{Name: p.nodes[child].name, Value: val})
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, err
	}
	return d.endObject(&s), nil
}

func (d *valueDecoder) rawProjectedObject(raw []byte, p *filterPlan) (*Value, error) {
	v, _, err := d.rawProjectedValue(raw, 0, p, 0)
	return v, err
}

func (d *valueDecoder) rawProjectedValue(raw []byte, at int, p *filterPlan, node int32) (*Value, int, error) {
	if p.nodes[node].full {
		return d.rawValue(raw, at)
	}
	// Only named children are observable here; a non-object has none.
	if raw[at] != '{' {
		return emptyObject, rawValueEnd(raw, at), nil
	}
	var s stage[Member]
	i := rawSpace(raw, at+1)
	for ; raw[i] != '}'; i = rawNext(raw, i) {
		end, esc := rawStringEnd(raw, i)
		child := p.child(node, d.unquote(raw[i:end], esc), locNameIndex)
		i = rawSpace(raw, rawSpace(raw, end)+1)
		if child == 0 {
			i = rawValueEnd(raw, i)
			continue
		}
		if !fitsLen(s.n + 1) {
			return nil, 0, errValueTooLong
		}
		if node == 0 && !p.nodes[child].full && !validateRawValueRange(raw, i, len(raw)) {
			return nil, 0, ErrNumberOutOfRange
		}
		v, next, err := d.rawProjectedValue(raw, i, p, child)
		if err != nil {
			return nil, 0, err
		}
		// The decoder's unquote scratch may have been overwritten by recursion.
		s.add(&d.members, Member{Name: p.nodes[child].name, Value: v})
		i = next
	}
	return d.endObject(&s), i + 1, nil
}
