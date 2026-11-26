package jsonpath

import "encoding/json/jsontext"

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
	switch e := e.(type) {
	case notExpr:
		if p := simplePredicate(e.x); p != nil {
			p.negate = !p.negate
			return p
		}
	case andExpr:
		if len(e) == 1 {
			return simplePredicate(e[0])
		}
	case orExpr:
		if len(e) == 1 {
			return simplePredicate(e[0])
		}
	case existsExpr:
		if e.singular {
			return simpleQuery(e.q, &streamPredicate{exists: true})
		}
	case compareExpr:
		if left, ok := e.left.(singularQueryExpr); ok {
			if right, ok := e.right.(literalExpr); ok {
				return simpleQuery(left.q, &streamPredicate{op: e.op, literal: right.v})
			}
		} else if left, ok := e.left.(literalExpr); ok {
			if right, ok := e.right.(singularQueryExpr); ok {
				return simpleQuery(right.q, &streamPredicate{op: e.op, literal: left.v, reverse: true})
			}
		}
	}
	return nil
}

// simpleQuery gives p the name and tail of q, which must be relative and start
// with a single name selector, or reports nil.
func simpleQuery(q *query, p *streamPredicate) *streamPredicate {
	if !q.relative || len(q.segments) == 0 {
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
		ok = compare(p.op, l, r)
	}
	return ok != p.negate
}

// filter applies the filter selector of segment i to the object or array being
// streamed. Members of an object are visited in document order, which is one of
// the orders RFC 9535 Section 2.3.5.2 allows, since the order of the children of
// an object is not stipulated; the elements of an array are visited in array
// order, as that section requires.
//
// The name of a member is copied to s.name, which decoding the candidate
// overwrites, and only made a string for the members that pass the filter.
func (s *streamer) filter(i int, p *streamPlan, loc *location) bool {
	final := s.final(i + 1)
	_, ok := s.eachChild(func(tok jsontext.Token, j int64) bool {
		if final {
			return s.filterRaw(p)
		}
		if loc != nil && j < 0 {
			s.name = append(s.name[:0], tok.String()...)
		}
		v, next, err := s.filterNext(i, p)
		if err != nil {
			return s.fail(err)
		}
		if v == nil {
			return true
		}
		var cl *location
		if j >= 0 {
			cl = loc.elem(&s.locs, int(j))
		} else if loc != nil {
			cl = loc.child(&s.locs, string(s.name))
		}
		return s.emitKept(i, v, cl, next)
	})
	return ok
}

// filterNext reads the next filter candidate and tests it. It returns the value
// to emit, and the segment index to resume at: i+1 for the candidate itself,
// or s.prefix when it is the descendant selected by the kept tail. A nil value
// with no error means that the filter rejects the candidate.
func (s *streamer) filterNext(i int, p *streamPlan) (v *Value, next int, err error) {
	if s.simpleTail(i, p) && s.dec.PeekKind() == jsontext.KindBeginObject {
		v, err = s.filteredTail(i, p)
		return v, s.prefix, err
	}
	v, err = s.candidate(p)
	if err != nil || !p.filter.expr.test(s.rest.root, v) {
		return nil, 0, err
	}
	return v, i + 1, nil
}

func (s *streamer) simpleTail(i int, p *streamPlan) bool {
	return p.simple != nil && p.proj != nil && i+1 < s.prefix &&
		s.plans[i+1].direct && s.plans[i+1].names.keys != nil
}

func (s *streamer) filteredTail(i int, p *streamPlan) (*Value, error) {
	tested, out, err := s.vd.filterFields(s.dec, p.simple.name, s.plans[i+1].names.keys[0], s.buffered)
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

// candidate reads the next filter candidate. Candidates are objects in
// practice, and only the members the query can still observe need to be
// decoded; see projectableNames.
func (s *streamer) candidate(p *streamPlan) (*Value, error) {
	if p.proj != nil && s.dec.PeekKind() == jsontext.KindBeginObject {
		return s.vd.decodeObject(s.dec, p.proj, s.buffered)
	}
	return s.decode()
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
